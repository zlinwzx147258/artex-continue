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
// F282 · 对已有 F275 spool 实现的缺陷补测（红/绿）
//
// F275 那版实现覆盖了场景①②③④⑤的骨架，但在两个真实停机序列上会失效。
// 这两条都是「只有在 PG 真的长时间挂掉」才会暴露的缺陷 —— 正是 R339 的形状，
// 所以必须由测试锁住，而不是靠人工想。
// =====================================================================

// TestF282ReplaySchemaNotPoisonedByOutage 覆盖 P0 缺陷：
//
// spool 存在的唯一理由是「PG 曾经不可用」，于是**第一次重放尝试必然发生在 PG 仍不可用
// 的时候**（WatchSpool 每 15s 一轮，dbGate 恢复瞬间也会调 ReplaySpoolNow）。
// F275 用进程级 sync.Once 缓存建表结果，把那次必然失败的错误永久记住：
// PG 恢复后 ensureSpoolReplayKey 仍返回旧的连接错误，applyOnce 直接失败，
// 整个 spool 永远排不空 —— 磁盘上的数据一条都进不了库。
//
// 红：失败被 Once 永久缓存，PG 恢复后重放仍失败。
// 绿：建表失败不缓存成功之外的终态；PG 恢复后重放正常工作。
func TestF282ReplaySchemaNotPoisonedByOutage(t *testing.T) {
	dir := t.TempDir()

	// 阶段1 —— 停机期间首轮重放（这就是 15s tick 在 52 分钟里做的事）。
	dead, err := openDeadHandle(t)
	if err != nil {
		t.Fatal(err)
	}
	dead.SetSpoolDataDir(dir)
	e := SpoolEntry{Typ: spoolTypLLMUsage, Key: "f282-poison"}
	e.Payload = json.RawMessage(`{"model":"m","input_tokens":7,"status":"ok"}`)
	if dead.replaySpoolEntry(context.Background(), e) {
		t.Logf("注意：死句柄上的重放被判为已处理（不可用应返回 false，保留条目）")
	}
	dead.Close()

	// 阶段2 —— PG 恢复，新句柄连真实库，重放必须能工作。
	live, err := Open(testDSN(t))
	if err != nil {
		f178DBUnavailable(t, err)
	}
	// 关闭必须**早于**（即注册在前的）DELETE cleanup 之后执行：defer 会在测试函数
	// 返回时立刻关掉句柄，而 t.Cleanup 里的 DELETE 在那之后才跑 —— 那样 DELETE 打在
	// 已关闭的句柄上会静默失败，行留在库里污染下一轮（本次实测踩到过）。
	t.Cleanup(func() { live.Close() })
	live.SetSpoolDataDir(dir)

	const marker = "F282-recovered-marker"
	t.Cleanup(func() {
		_, _ = live.Exec(`DELETE FROM llm_usage WHERE model=$1`, marker)
	})
	// 断言的是「恰好 1 行」，所以必须先清掉上一轮（可能是失败/中断的轮次）留下的
	// 同 marker 行，否则计数会累积成 2、3…，把「产品已经修好」误报成失败。
	if _, err := live.Exec(`DELETE FROM llm_usage WHERE model=$1`, marker); err != nil {
		t.Fatal(err)
	}

	e2 := SpoolEntry{Typ: spoolTypLLMUsage, Key: spoolKey(spoolTypLLMUsage)}
	raw, _ := json.Marshal(LLMUsage{Model: marker, InputTokens: 11, Status: "ok"})
	e2.Payload = raw
	if !live.replaySpoolEntry(context.Background(), e2) {
		t.Fatalf("红：PG 已恢复但重放仍失败（返回 false = 判定为不可用）。"+
			"根因是建表错误被进程级 sync.Once 永久缓存，spool 永远排不空。spoolSchemaErr=%v", live.spoolSchemaErr)
	}

	var cnt int
	if err := live.QueryRow(`SELECT count(*) FROM llm_usage WHERE model=$1`, marker).Scan(&cnt); err != nil {
		t.Fatal(err)
	}
	if cnt != 1 {
		t.Fatalf("绿：PG 恢复后重放应写入 1 行 llm_usage，得到 %d 行（红=0：数据卡在磁盘上）", cnt)
	}
	t.Logf("绿：停机期间的首轮重放失败不再污染后续重放，PG 恢复后 llm_usage 写入成功")
}

// TestF282AppendIsAppendNotFilePerEntry 覆盖 P1 缺陷（O(n²) 与文件爆炸）：
//
// F275 的 appendToDisk 每条数据都
//
//	(a) 新建一个 spool-<nanos>-<seq>.jsonl 文件，
//	(b) 立刻 enforceCap() → diskFiles() → 整个目录 ReadDir + 逐文件 Stat + 排序。
//
// 于是写入成本随积压条数线性增长：1500 条实测 3.19s 且产生 1500 个文件。
// 一次 52 分钟停机里 llm_usage/tool_usage/activity 的积压是成千上万条，
// 这会让**正在故障中的进程**持续做无用的全目录扫描，还会把 spool 目录撑成
// 几万个文件的目录（Windows 上目录枚举本身就开始慢）。
//
// 红：n 条 → n 个文件，耗时随 n 超线性增长。
// 绿：同一轮追加共用一个片段（按大小滚动），文件数 << 条数，且成本与积压条数无关。
func TestF282AppendIsAppendNotFilePerEntry(t *testing.T) {
	dir := t.TempDir()
	q := &spoolQueue{dir: filepath.Join(dir, spoolSubdir), on: true, wake: make(chan struct{}, 1)}
	if err := os.MkdirAll(q.dir, 0o755); err != nil {
		t.Fatal(err)
	}
	q.maxBytes, q.noLimit = spoolDefaultMaxBytes, false

	const n = 1500
	start := time.Now()
	for i := 0; i < n; i++ {
		e := SpoolEntry{Typ: spoolTypLLMUsage, Key: "k", At: time.Now().UTC()}
		e.Payload = json.RawMessage(`{"model":"claude","input_tokens":1234,"output_tokens":567}`)
		if !q.appendToDisk(e) {
			t.Fatalf("第 %d 条写盘失败", i)
		}
	}
	elapsed := time.Since(start)
	files, _ := q.diskFiles()
	t.Logf("%d 条 → %d 个片段文件，耗时 %v", n, len(files), elapsed)

	if len(files) >= n/10 {
		t.Fatalf("红：%d 条数据产生了 %d 个文件（每条一个文件）——"+
			"叠加 enforceCap 每次全目录 ReadDir，写入成本 O(n²)", n, len(files))
	}
	// 1500 次 append 的上界。绿实现下每条只追加到已打开的片段，成本约几十微秒。
	if elapsed > 2*time.Second {
		t.Fatalf("红：%d 条 append 耗时 %v（应远低于 2s）", n, elapsed)
	}

	// 积压必须完整：滚动不能吞数据。
	var lines int
	for _, f := range files {
		b, rErr := os.ReadFile(f)
		if rErr != nil {
			t.Fatal(rErr)
		}
		lines += countSpoolLines(t, b)
	}
	if lines != n {
		t.Fatalf("绿：%d 条写入应能在片段里读回 %d 行，得到 %d 行（滚动丢了数据）", n, n, lines)
	}
	t.Logf("绿：%d 条写入只产生 %d 个片段，且 %d 行全部可读回", n, len(files), lines)
}

func countSpoolLines(t *testing.T, b []byte) int {
	t.Helper()
	n := 0
	for _, line := range splitSpoolLines(b) {
		if len(line) > 0 {
			n++
		}
	}
	return n
}

func splitSpoolLines(b []byte) [][]byte {
	var out [][]byte
	start := 0
	for i := 0; i < len(b); i++ {
		if b[i] == '\n' {
			out = append(out, b[start:i])
			start = i + 1
		}
	}
	if start < len(b) {
		out = append(out, b[start:])
	}
	return out
}

// TestF282LLMUsageReplayRoundTrip 覆盖「至少覆盖 llm_usage」这条硬要求，
// 并锁住列对齐：转存 → 重放 → 表里的 token 数与转存前**逐列相同**。
// 红：3 条 llm_usage 静默丢失，账面少计 token；绿：转存后重放回来，token 一致。
func TestF282LLMUsageReplayRoundTrip(t *testing.T) {
	d, err := Open(testDSN(t))
	if err != nil {
		f178DBUnavailable(t, err)
	}
	t.Cleanup(func() { d.Close() })
	d.SetSpoolDataDir(t.TempDir())

	const marker = "F282-usage-roundtrip"
	t.Cleanup(func() { _, _ = d.Exec(`DELETE FROM llm_usage WHERE model=$1`, marker) })
	if _, err := d.Exec(`DELETE FROM llm_usage WHERE model=$1`, marker); err != nil {
		t.Fatal(err)
	}

	want := LLMUsage{
		TaskID: "task-f282", ExplorationID: 0, Worker: "worker",
		Model: marker, ProfileName: "prof-f282", LatencyMs: 4321,
		InputTokens: 12345, OutputTokens: 6789, CacheRead: 111, CacheWrite: 222,
		Status: "ok",
	}
	key := spoolKey(spoolTypLLMUsage)
	handled, _ := d.deferWrite(spoolTypLLMUsage, key, want)
	if !handled {
		t.Fatal("llm_usage 应被 spool 接管")
	}
	d.ReplaySpoolNow(context.Background())

	var (
		taskID, worker, prof, status           string
		latency, inTok, outTok, cacheR, cacheW int
	)
	err = d.QueryRow(`SELECT COALESCE(task_id,''), COALESCE(worker,''), COALESCE(profile_name,''),
       COALESCE(latency_ms,0), input_tokens, output_tokens, cache_read, cache_write, COALESCE(status,'')
FROM llm_usage WHERE model=$1`, marker).
		Scan(&taskID, &worker, &prof, &latency, &inTok, &outTok, &cacheR, &cacheW, &status)
	if err != nil {
		t.Fatalf("红：重放后 llm_usage 表里没有该行（3 条静默丢失的形状）: %v", err)
	}
	if inTok != want.InputTokens || outTok != want.OutputTokens ||
		cacheR != want.CacheRead || cacheW != want.CacheWrite ||
		latency != want.LatencyMs || taskID != want.TaskID || prof != want.ProfileName {
		t.Fatalf("列错位：得到 task=%q prof=%q lat=%d in=%d out=%d cr=%d cw=%d，期望 %+v",
			taskID, prof, latency, inTok, outTok, cacheR, cacheW, want)
	}
	t.Logf("绿：llm_usage 转存→重放后逐列一致（in=%d out=%d cache=%d/%d），账面不再少计 token",
		inTok, outTok, cacheR, cacheW)
}

// TestF282LLMUsageIdempotentReplay 覆盖幂等（R339 的核心要求之一）：
// 重放可能与「PG 恢复后新写入的行」重复，也可能因「提交成功、删片段前崩溃」整段重放。
// 红：2 条重复 → 计费翻倍。绿：ON CONFLICT 等效的幂等键挡住第二次。
func TestF282LLMUsageIdempotentReplay(t *testing.T) {
	d, err := Open(testDSN(t))
	if err != nil {
		f178DBUnavailable(t, err)
	}
	t.Cleanup(func() { d.Close() })
	d.SetSpoolDataDir(t.TempDir())

	const marker = "F282-usage-idem"
	t.Cleanup(func() {
		_, _ = d.Exec(`DELETE FROM llm_usage WHERE model=$1`, marker)
		_, _ = d.Exec(`DELETE FROM spool_replay_key WHERE typ='llm_usage'`)
	})
	// 同上：幂等断言「恰好 1 行」，必须先清掉上一轮的残留。
	if _, err := d.Exec(`DELETE FROM llm_usage WHERE model=$1`, marker); err != nil {
		t.Fatal(err)
	}
	if _, err := d.Exec(`DELETE FROM spool_replay_key WHERE typ='llm_usage'`); err != nil {
		t.Fatal(err)
	}

	key := spoolKey(spoolTypLLMUsage)
	raw, _ := json.Marshal(LLMUsage{Model: marker, InputTokens: 999, Status: "ok"})
	for i := 0; i < 5; i++ {
		e := SpoolEntry{Typ: spoolTypLLMUsage, Key: key, Payload: raw}
		if !d.replaySpoolEntry(context.Background(), e) {
			t.Fatalf("第 %d 次重放返回 false（不应受可用性影响）", i+1)
		}
	}
	var cnt, tokens int
	if err := d.QueryRow(`SELECT count(*), COALESCE(SUM(input_tokens),0) FROM llm_usage WHERE model=$1`, marker).
		Scan(&cnt, &tokens); err != nil {
		t.Fatal(err)
	}
	if cnt != 1 || tokens != 999 {
		t.Fatalf("⑤ 幂等：同一 spool 条目重放 5 次应只有 1 行/999 token，得到 %d 行/%d token"+
			"（红=5 行，计费翻 5 倍）", cnt, tokens)
	}
	t.Logf("⑤ 绿：同一条目重放 5 次仍是 1 行 999 token，计费不翻倍")
}

// TestF282CapCountsEntriesNotFiles 覆盖「丢弃计数必须诚实」：
// 滚动片段后一个片段里有多条数据，丢弃时若按片段计，就会把「丢了 N 条」报成
// 「丢了 1 条」。R339 之后最不能接受的正是这种不诚实的账。
//
// 红：Dropped 只加 1（把 1 个含多条的片段当成 1 条）。
// 绿：Dropped 等于被删片段里的实际条目数。
func TestF282CapCountsEntriesNotFiles(t *testing.T) {
	dir := t.TempDir()
	q := &spoolQueue{dir: filepath.Join(dir, spoolSubdir), on: true, wake: make(chan struct{}, 1)}
	if err := os.MkdirAll(q.dir, 0o755); err != nil {
		t.Fatal(err)
	}
	// 上限很小、滚动阈值很小 → 强制产生多个含多条数据的片段。
	q.maxBytes = 900
	q.noLimit = false
	q.segmentBytesForTest = 300

	const total = 40
	for i := 0; i < total; i++ {
		e := SpoolEntry{Typ: spoolTypLLMUsage, Key: "k", At: time.Now().UTC()}
		e.Payload = json.RawMessage(`{"model":"m","input_tokens":1}`)
		if !q.appendToDisk(e) {
			t.Fatalf("第 %d 条写盘失败", i)
		}
	}
	dropped := q.dropped.Load()
	_, remainBytes := q.diskFiles()
	t.Logf("写入 %d 条后：丢弃计数 %d 条，盘上剩余 %d 字节（上限 %d）", total, dropped, remainBytes, q.maxBytes)

	if dropped == 0 {
		t.Fatalf("④ 超限应发生丢弃")
	}
	// 下限：至少丢了 total - 剩余可容纳条数。剩余字节上限 900，每条约 50 字节 →
	// 至少能留 ~10 条，所以丢弃数必须明显大于「片段数」这种量级。
	if dropped < 3 {
		t.Fatalf("红：丢弃计数只有 %d —— 按片段计而不是按条目计（每片段含多条数据），"+
			"把实际丢弃数低报成了片段数", dropped)
	}
	if remainBytes > q.maxBytes*2 {
		t.Fatalf("④ 超限后应压回上限附近，得到 %d 字节（上限 %d）", remainBytes, q.maxBytes)
	}
	if !strings.Contains(q.lastError(), "条") {
		t.Fatalf("④ 告警应报出丢弃的条目数，得到 %q", q.lastError())
	}
	t.Logf("④ 绿：丢弃计数按条目计 = %d 条（非片段数），告警=%q", dropped, q.lastError())
}

// TestF282RolledSegmentsAllReplay 覆盖场景③与滚动片段的交叉点：
// 多个片段（而不是每片段一条）都要能被**另一个进程**完整重放，且顺序不倒挂。
// 红：只重放第一个片段；绿：全部条目落库。
func TestF282RolledSegmentsAllReplay(t *testing.T) {
	d, err := Open(testDSN(t))
	if err != nil {
		f178DBUnavailable(t, err)
	}
	t.Cleanup(func() { d.Close() })

	spoolParent := t.TempDir()
	const marker = "F282-rolled-marker"
	const n = 60
	t.Cleanup(func() { _, _ = d.Exec(`DELETE FROM llm_usage WHERE model=$1`, marker) })
	t.Cleanup(func() { _, _ = d.Exec(`DELETE FROM spool_replay_key WHERE typ='llm_usage'`) })
	// 先清一次再测：本测试断言的是「恰好 n 行」，上一轮中断留下的同 marker 行会
	// 让计数翻倍，把「产品对了」误报成失败（本次实测踩到过）。
	if _, err := d.Exec(`DELETE FROM llm_usage WHERE model=$1`, marker); err != nil {
		t.Fatal(err)
	}

	// 用死句柄写积压（模拟停机期间的进程），并故意用很小的滚动阈值制造多片段。
	dead, err := openDeadHandle(t)
	if err != nil {
		t.Fatal(err)
	}
	dead.SetSpoolDataDir(spoolParent)
	dead.spool.segmentBytesForTest = 4000 // 每 ~40 条滚一个片段 → 至少 2 个片段
	for i := 0; i < n; i++ {
		if err := dead.InsertLLMUsage(&LLMUsage{Model: marker, InputTokens: 1, Status: "ok"}); err != nil {
			t.Fatalf("第 %d 条应转存 spool，得到 err=%v", i, err)
		}
	}
	files, _ := dead.spool.diskFiles()
	dead.Close()
	if len(files) < 2 {
		t.Fatalf("测试前置：应产生 ≥2 个片段，得到 %d", len(files))
	}

	// "重启"：新句柄只挂同一个目录。
	fresh, err := Open(testDSN(t))
	if err != nil {
		f178DBUnavailable(t, err)
	}
	t.Cleanup(func() { fresh.Close() })
	fresh.SetSpoolDataDir(spoolParent)
	fresh.ReplaySpoolNow(context.Background())

	var cnt int
	if err := fresh.QueryRow(`SELECT count(*) FROM llm_usage WHERE model=$1`, marker).Scan(&cnt); err != nil {
		t.Fatal(err)
	}
	if cnt != n {
		t.Fatalf("③ 重启后 %d 个片段里的 %d 条应全部重放，得到 %d 条（红=只重放了一部分）", len(files), n, cnt)
	}
	if st := fresh.SpoolStats(); st.PendingEntries != 0 || st.DiskFiles != 0 {
		t.Fatalf("③ 重放完成后积压应清空，得到 pending=%d files=%d", st.PendingEntries, st.DiskFiles)
	}
	t.Logf("③ 绿：%d 个滚动片段里的 %d 条 llm_usage 在新进程中全部重放，积压清零", len(files), n)
}
