package db

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// =====================================================================
// F275 · spool（PG 不可用时不再主动丢弃数据）
//
// 红/绿对照见每个测试的注释。核心断言：
//   ① PG 不可用时写入 → 数据进 spool（红：3 次后丢弃、永久消失）
//   ② PG 恢复后 → 自动重放，spool 清空（红：丢弃的数据没了）
//   ③ 进程重启（spool 有数据）→ 重启后仍能重放
//   ④ spool 超上限 → 告警 + 丢弃最旧（可接受）
//   ⑤ 小概率重复写入 → 幂等（不产生重复数据）
// =====================================================================

// f275SpoolDir 给测试一个独立的 spool 目录（/tmp 下，不是 data/：测试不该污染
// 生产数据目录；生产路径由 NewManager 传入 data 目录）。
func f275SpoolDir(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()
	return dir
}

// f275NewDB 打开一个 DB 句柄并挂上临时 spool 目录。数据目录必须是临时目录，
// 否则测试之间互相看到对方的积压。
func f275NewDB(t *testing.T, spoolParent string) *DB {
	t.Helper()
	d, err := Open(testDSN(t))
	if err != nil {
		f178DBUnavailable(t, err)
	}
	t.Cleanup(func() { d.Close() })
	d.SetSpoolDataDir(spoolParent)
	return d
}

// TestF275SpoolDefersOnUnavailable 覆盖场景①：
//
//	红（修前）：AppendActivity 重试 3 次后返回 err，调用方丢弃，数据永久消失；
//	绿（修后）：IsUnavailable 认出的失败被转入 spool 文件，err == nil。
//
// 用「指向一个没人监听的端口」的 DSN 制造真实的连接拒绝，而不是伪造 error：
// R339 现场 PG 停掉时拿到的就是这一类（连 SQLSTATE 都没有）。
func TestF275SpoolDefersOnUnavailable(t *testing.T) {
	if testing.Short() {
		t.Skip("sshort")
	}
	spoolDir := f275SpoolDir(t)
	// 一个确定不会被监听的端口（连接立即被拒）。
	dead, err := Open("postgres://artex:x@127.0.0.1:1/none?sslmode=disable&connect_timeout=1")
	if err != nil {
		// Open 本身可能就失败（ensureDatabase/ping）——那说明连不开，正好：
		// 直接把 spool 挂到一个 nil 之外的可用句柄上做不了，改用下面的构造。
		t.Logf("dead DSN 无法 Open（%v），改用 sql.Open 直接构造死句柄", err)
	}
	if dead != nil {
		t.Cleanup(func() { dead.Close() })
		dead.SetSpoolDataDir(spoolDir)
	}

	// 直接用 sql.Open 构造一个指向死端口的句柄：Open() 会 ping 失败，所以这里
	// 手工复用 DB 结构，只为了得到"连接一定失败"的写入路径。
	d := f275DeadDB(t, spoolDir)

	_, err = d.Exploration(1).AppendActivity(Activity{Worker: "worker", Kind: "tool_use", Tool: "bash", Summary: "S1"})
	if err != nil {
		t.Fatalf("① 红/绿：PG 不可用时 AppendActivity 应把记录转入 spool 并返回 nil，得到 err=%v", err)
	}
	st := d.SpoolStats()
	if !st.Enabled {
		t.Fatalf("spool 未启用：%+v", st)
	}
	if st.Deferred == 0 {
		t.Fatalf("① 红/绿：应至少有 1 条被转存 spool，得到 Deferred=%d（说明仍走了丢弃路径）", st.Deferred)
	}
	// 磁盘上必须真的有东西（场景③的前提）。
	segs, err := filepath.Glob(filepath.Join(spoolDir, spoolSubdir, "spool-*.jsonl"))
	if err != nil {
		t.Fatal(err)
	}
	if len(segs) == 0 {
		t.Fatalf("① 红/绿：spool 目录里没有片段文件（%s）", filepath.Join(spoolDir, spoolSubdir))
	}
	t.Logf("① 绿：PG 不可用时活动记录转入 %d 个 spool 片段（Deferred=%d）", len(segs), st.Deferred)
}

// f275DeadDB builds a *DB whose writes always fail with a connection error,
// without going through Open (which pings and would fail).
func f275DeadDB(t *testing.T, spoolParent string) *DB {
	t.Helper()
	d, err := openDeadHandle(t)
	if err != nil {
		t.Fatalf("构造死连接句柄失败: %v", err)
	}
	t.Cleanup(func() { d.Close() })
	d.SetSpoolDataDir(spoolParent)
	return d
}

// TestF275SpoolParallelWritesNotLost 覆盖「21 条 activity」这个量级：
// 每条都要进 spool，不能有丢失。
func TestF275SpoolParallelWritesNotLost(t *testing.T) {
	spoolDir := f275SpoolDir(t)
	d := f275DeadDB(t, spoolDir)
	const n = 21 // R339 实测的 activity 丢弃条数
	store := d.Exploration(1)
	for i := 0; i < n; i++ {
		if _, err := store.AppendActivity(Activity{
			Worker: "worker", Kind: "tool_use", Tool: "bash",
			Summary: "S" + strings.Repeat("x", i%3),
		}); err != nil {
			t.Fatalf("第 %d 条写入返回 err=%v（应转存 spool）", i, err)
		}
	}
	st := d.SpoolStats()
	if int(st.Deferred) < n {
		t.Fatalf("② 应有 %d 条转存，得到 %d（丢失 %d 条）", n, st.Deferred, n-int(st.Deferred))
	}
	t.Logf("② 绿：%d 条 activity 全部转入 spool（Deferred=%d，DiskFiles=%d）", n, st.Deferred, st.DiskFiles)
}

// TestF275SpoolReplaysAfterRecovery 覆盖场景②：
//
//	红（修前）：丢弃的数据没了；
//	绿（修后）：PG 恢复后自动重放，行真的出现在 activity 表里。
//
// 用真实测试库：先制造 spool 积压（死句柄写），再用会连上的句柄重放同一批数据，
// 断言落到 activity 表。
func TestF275SpoolReplaysAfterRecovery(t *testing.T) {
	d := f275NewDB(t, f275SpoolDir(t))

	const marker = "F275-replay-marker"
	expID, err := d.CreateExploration("F275 spool replay", "verify replay")
	if err != nil {
		f178DBUnavailable(t, err)
	}
	t.Cleanup(func() { _, _ = d.Exec(`DELETE FROM explorations WHERE id=$1`, expID) })

	// 构造"积压"：直接写一个 spool 条目（等价于 PG 停机期间转存的那条）。
	payload := spoolActivityPayload{ExplorationID: expID, Activity: Activity{
		Worker: "worker", Kind: "result", Summary: marker,
	}}
	key := spoolKey(spoolTypActivity)
	handled, _ := d.deferWrite(spoolTypActivity, key, payload)
	if !handled {
		t.Fatalf("② 红/绿：deferWrite 应接管该条目（handled=true）")
	}

	// PG 可用 → 重放。
	d.ReplaySpoolNow(context.Background())

	var cnt int
	if err := d.QueryRow(`SELECT count(*) FROM activity WHERE exploration_id=$1 AND summary=$2`,
		expID, marker).Scan(&cnt); err != nil {
		t.Fatal(err)
	}
	if cnt != 1 {
		t.Fatalf("② 红/绿：重放后 activity 表应有 1 行，得到 %d 行（红=0：数据永久丢失）", cnt)
	}
	// spool 应清空。
	if st := d.SpoolStats(); st.MemOnlyPending != 0 || st.DiskFiles != 0 {
		t.Fatalf("② 重放成功后 spool 应清空，得到 mem=%d disk=%d", st.MemOnlyPending, st.DiskFiles)
	}
	t.Logf("② 绿：重放后 activity 表出现该行，spool 已清空（Replayed=%d）", d.SpoolStats().Replayed)
}

// TestF275SpoolIdempotentReplay 覆盖场景⑤：
//
//	重放跑两遍（=「提交成功但删除片段前崩溃」的真实情形）必须只产生一行。
//	红（没有幂等）：2 行重复数据。
//	绿：spool_replay_key 挡住第二次，仍是 1 行。
func TestF275SpoolIdempotentReplay(t *testing.T) {
	d := f275NewDB(t, f275SpoolDir(t))
	const marker = "F275-idem-marker"
	expID, err := d.CreateExploration("F275 idempotent", "verify idempotency")
	if err != nil {
		f178DBUnavailable(t, err)
	}
	t.Cleanup(func() { _, _ = d.Exec(`DELETE FROM explorations WHERE id=$1`, expID) })
	t.Cleanup(func() {
		_, _ = d.Exec(`DELETE FROM spool_replay_key WHERE key LIKE 'activity:%' AND typ='activity' AND applied_at > now() - interval '1 hour'`)
	})

	payload := spoolActivityPayload{ExplorationID: expID, Activity: Activity{
		Worker: "worker", Kind: "tool_result", Summary: marker,
	}}
	key := spoolKey(spoolTypActivity)

	// 手动跑两遍同一个条目（同一 key）。
	for i := 0; i < 2; i++ {
		e := SpoolEntry{Typ: spoolTypActivity, Key: key}
		raw, _ := json.Marshal(payload)
		e.Payload = raw
		if !d.replaySpoolEntry(context.Background(), e) {
			t.Fatalf("第 %d 次重放返回 false（不应受可用性影响）", i+1)
		}
	}

	var cnt int
	if err := d.QueryRow(`SELECT count(*) FROM activity WHERE exploration_id=$1 AND summary=$2`,
		expID, marker).Scan(&cnt); err != nil {
		t.Fatal(err)
	}
	if cnt != 1 {
		t.Fatalf("⑤ 幂等：重放两遍后应只有 1 行，得到 %d 行（红=2 行重复数据）", cnt)
	}
	t.Logf("⑤ 绿：同一 spool 条目重放 2 次，activity 表仍只有 1 行")
}

// TestF275SpoolSurvivesRestart 覆盖场景③：
//
//	spool 里的数据必须能被**另一个进程/句柄**读到并重放（进程重启后仍在）。
//	红：内存队列 → 重启即丢。
//	绿：JSONL 文件 → 重开句柄后重放成功。
func TestF275SpoolSurvivesRestart(t *testing.T) {
	spoolParent := f275SpoolDir(t)

	d2 := f275NewDB(t, spoolParent)
	const marker = "F275-restart-marker"
	expID, err := d2.CreateExploration("F275 restart", "verify replay after restart")
	if err != nil {
		f178DBUnavailable(t, err)
	}
	t.Cleanup(func() { _, _ = d2.Exec(`DELETE FROM explorations WHERE id=$1`, expID) })

	// 用死句柄把条目写到磁盘（模拟「PG 停机期间进程还在跑」）。
	dead := f275DeadDB(t, spoolParent)
	store := dead.Exploration(expID)
	if _, err := store.AppendActivity(Activity{Worker: "worker", Kind: "result", Summary: marker}); err != nil {
		t.Fatalf("写 spool 失败: %v", err)
	}
	dead.Close() // 进程"结束"

	// 新句柄（= 重启后的进程）只挂同一个目录，不做任何额外动作。
	fresh := f275NewDB(t, spoolParent)
	fresh.ReplaySpoolNow(context.Background())

	var cnt int
	if err := fresh.QueryRow(`SELECT count(*) FROM activity WHERE exploration_id=$1 AND summary=$2`,
		expID, marker).Scan(&cnt); err != nil {
		t.Fatal(err)
	}
	if cnt != 1 {
		t.Fatalf("③ 重启后仍应能重放：activity 表应有 1 行，得到 %d 行（红=0：内存队列重启即丢）", cnt)
	}
	t.Logf("③ 绿：另一个句柄读磁盘 spool 并重放成功")
}

// TestF275SpoolCap 覆盖场景④：
//
//	超上限时丢弃最旧的片段（可接受），并留下告警。最新数据必须保留。
func TestF275SpoolCap(t *testing.T) {
	dir := f275SpoolDir(t)
	q := &spoolQueue{dir: filepath.Join(dir, spoolSubdir), on: true, wake: make(chan struct{}, 1)}
	if err := os.MkdirAll(q.dir, 0o755); err != nil {
		t.Fatal(err)
	}
	// 上限设成很小，强制触发丢弃。
	q.maxBytes = 400

	// 写 5 条，每条 >100 字节。
	for i := 0; i < 5; i++ {
		e := SpoolEntry{Typ: spoolTypActivity, Key: "k" + strings.Repeat("0", i), At: time.Now().UTC()}
		e.Payload = json.RawMessage(`"` + strings.Repeat("p", 200) + `"`)
		if !q.appendToDisk(e) {
			t.Fatalf("第 %d 条写盘失败", i)
		}
		// 保证每个文件有独立的 mtime（排序依据）。
		time.Sleep(2 * time.Millisecond)
	}
	// 目录不能超过上限太多（fsync/文件元数据开销之外）。
	_, total := q.diskFiles()
	if total > q.maxBytes*2 {
		t.Fatalf("④ 超限后应丢弃最旧片段把体量压回上限附近，得到 %d 字节（上限 %d）", total, q.maxBytes)
	}
	if q.dropped.Load() == 0 {
		t.Fatalf("④ 应有丢弃计数（场景④要求「告警 + 丢弃最旧的」）")
	}
	if !strings.Contains(q.lastError(), "容量上限") {
		t.Fatalf("④ 应留下超限告警，得到 %q", q.lastError())
	}
	t.Logf("④ 绿：超限后丢弃 %d 条，残留 %d 字节，告警=%q", q.dropped.Load(), total, q.lastError())
}

// TestF275SpoolDisabledReverts 覆盖「env 可回退」这条要求：
// ARTEX_DB_SPOOL=0 必须回到旧行为（写回失败原样返回错误，不转存）。
func TestF275SpoolDisabledReverts(t *testing.T) {
	t.Setenv("ARTEX_DB_SPOOL", "0")
	if SpoolEnabled() {
		t.Fatal("ARTEX_DB_SPOOL=0 时 SpoolEnabled 应为 false")
	}
	dir := f275SpoolDir(t)
	dead, err := openDeadHandle(t)
	if err != nil {
		t.Fatal(err)
	}
	defer dead.Close()
	dead.SetSpoolDataDir(dir)

	_, wErr := dead.Exploration(1).AppendActivity(Activity{Kind: "tool_use", Worker: "worker"})
	if wErr == nil {
		t.Fatal("回退开关：ARTEX_DB_SPOOL=0 时写回失败必须原样返回错误（旧行为）")
	}
	if !IsUnavailable(wErr) {
		t.Logf("注意：返回的 err 未被判为不可用: %v", wErr)
	}
	t.Logf("回退开关生效：错误原样返回 %v", wErr)
}

// TestF275IsUnavailableClassification 锁定「哪些错误该转存、哪些必须继续丢」。
// 这条断言是分级策略的守门人：如果哪天把 23503 也算作不可用，坏数据就会藏进 spool。
func TestF275IsUnavailableClassification(t *testing.T) {
	cases := []struct {
		name string
		err  error
		want bool
	}{
		{"nil", nil, false},
		{"fk violation 23503（数据问题，必须继续丢弃+告警）", errWithSQLState("23503"), false},
		{"unique violation 23505（数据问题）", errWithSQLState("23505"), false},
		{"jsonb NUL 22P05（数据问题）", errWithSQLState("22P05"), false},
		{"admin_shutdown 57P01（PG 被停）", errWithSQLState("57P01"), true},
		{"cannot_connect_now 57P03", errWithSQLState("57P03"), true},
		{"connection_exception 08006", errWithSQLState("08006"), true},
		{"serialization 40001（重放安全）", errWithSQLState("40001"), true},
		{"lock timeout 55P03（瞬时争用）", errWithSQLState("55P03"), true},
	}
	for _, tc := range cases {
		if got := IsUnavailable(tc.err); got != tc.want {
			t.Errorf("%s: IsUnavailable=%v want %v", tc.name, got, tc.want)
		}
	}
	t.Log("分级判定正确：数据问题(false) 与 可用性问题(true) 不混淆")
}
