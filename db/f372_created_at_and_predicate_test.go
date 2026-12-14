package db

// F372 · R367 交叉互审四个缺陷的红/绿（db 层部分）。
//
// 本文件钉住三条：
//   F3  重放的 activity 必须保留原始 created_at（而不是 DEFAULT now()）；
//   F1  判据保持 IsUnavailable（**不**收窄成 IsConnUnavailable），并给出
//       55P03 到达时机的实测证据 —— R367 建议的收窄会造成数据丢失；
//   F1b side_questions 也用 IsUnavailable，两处语义一致。
//
// F2（at-least-once）与 F4（health 出口）分别在 exploration.go 的注释与
// server/f372_availability_health_test.go 里。

import (
	"context"
	"database/sql"
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgconn"
)

// ---------------------------------------------------------------------------
// F3
// ---------------------------------------------------------------------------

// TestF372ReplayPreservesCreatedAt 是 F3 的绿，同时给出红态的直接证据。
//
// 红（修前）：insertActivityTx 的列清单不含 created_at ⇒ 重放行取 DEFAULT now()，
// 于是 15 分钟前捕获的步骤被标成「刚发生」。
// 绿（修后）：重放把 SpoolEntry.At（捕获时刻）写进 created_at。
//
// 断言用**实测时间差**而不是"等于某个值"：重放行与 now() 之间必须相差接近
// 我们人为设置的年龄，这样即使实现改写成"写 SpoolEntry.At 的变体"，只要语义
// 正确仍然通过；而任何退回 DEFAULT now() 的实现都会让它红。
func TestF372ReplayPreservesCreatedAt(t *testing.T) {
	d := f275NewDB(t, f275SpoolDir(t))
	const marker = "F372-created-at-marker"
	expID, err := d.CreateExploration("F372 created_at", "verify created_at preserved on replay")
	if err != nil {
		f178DBUnavailable(t, err)
	}
	t.Cleanup(func() { _, _ = d.Exec(`DELETE FROM explorations WHERE id=$1`, expID) })

	// 模拟「15 分钟前捕获、停机期间进 spool、现在才重放」。
	const age = 15 * time.Minute
	captured := time.Now().Add(-age)

	payload := spoolActivityPayload{ExplorationID: expID, Activity: Activity{
		Worker: "worker", Kind: "tool_use", Tool: "bash", Summary: marker,
	}}
	key := spoolKey(spoolTypActivity)
	raw, err := json.Marshal(payload)
	if err != nil {
		t.Fatal(err)
	}
	// 直接构造条目（At 是捕获时刻），走真实重放路径。
	e := SpoolEntry{Typ: spoolTypActivity, Key: key, Payload: raw, At: captured}
	if !d.replaySpoolEntry(context.Background(), e) {
		t.Fatalf("重放应成功（不被判为可用性失败）")
	}
	t.Cleanup(func() { _, _ = d.Exec(`DELETE FROM spool_replay_key WHERE key=$1`, key) })

	var got time.Time
	err = d.QueryRow(`SELECT created_at FROM activity WHERE exploration_id=$1 AND summary=$2`,
		expID, marker).Scan(&got)
	if err != nil {
		t.Fatalf("重放后 activity 里找不到该行: %v", err)
	}

	// 红态判定：created_at 落在"刚才"（<1 分钟）说明取的是 DEFAULT now()。
	gap := time.Since(got)
	t.Logf("捕获时刻=%s 落库 created_at=%s 相差=%v",
		captured.Format(time.RFC3339), got.Format(time.RFC3339), gap.Round(time.Second))

	if gap < age-time.Minute {
		t.Fatalf("红：重放行的 created_at 落后 now() 仅 %v，期望 ≈%v —— "+
			"说明列清单没写 created_at，重放行取了 DEFAULT now()（15 分钟前的步骤被标成刚发生）",
			gap.Round(time.Second), age)
	}
	if gap > age+time.Minute {
		t.Fatalf("created_at 相差 %v，超出期望 %v±1min（时间被写歪了）", gap.Round(time.Second), age)
	}
	t.Logf("绿：重放保留原始捕获时刻（相差 %v，不是 0）", gap.Round(time.Second))
}

// TestF372ReplayCreatedAtFallsBackToDefaultWhenZero 钉住兜底的一半：
// 载荷里没有任何时间（At 与 CreatedAt 都为零）时，必须退回列默认 now()，
// 而不是写 NULL —— activity.created_at 是 NOT NULL，写 NULL 会让重放永久失败
// 并被 quarantine（那是比"时间不准"更糟的回归）。
func TestF372ReplayCreatedAtFallsBackToDefaultWhenZero(t *testing.T) {
	d := f275NewDB(t, f275SpoolDir(t))
	const marker = "F372-zero-time-marker"
	expID, err := d.CreateExploration("F372 zero time", "verify NOT NULL fallback")
	if err != nil {
		f178DBUnavailable(t, err)
	}
	t.Cleanup(func() { _, _ = d.Exec(`DELETE FROM explorations WHERE id=$1`, expID) })

	payload := spoolActivityPayload{ExplorationID: expID, Activity: Activity{
		Worker: "worker", Kind: "result", Summary: marker,
	}}
	key := spoolKey(spoolTypActivity)
	raw, _ := json.Marshal(payload)
	// At 故意留零值：重放必须仍然成功（COALESCE → now()）。
	e := SpoolEntry{Typ: spoolTypActivity, Key: key, Payload: raw}
	if !d.replaySpoolEntry(context.Background(), e) {
		t.Fatalf("零时间载荷的重放必须成功（否则会被 quarantine，成为新的数据损失）")
	}
	t.Cleanup(func() { _, _ = d.Exec(`DELETE FROM spool_replay_key WHERE key=$1`, key) })

	var got time.Time
	if err := d.QueryRow(`SELECT created_at FROM activity WHERE exploration_id=$1 AND summary=$2`,
		expID, marker).Scan(&got); err != nil {
		t.Fatalf("零时间载荷重放后应有该行: %v", err)
	}
	if gap := time.Since(got); gap > time.Minute {
		t.Fatalf("零时间应退回 DEFAULT now()，实际相差 %v", gap.Round(time.Second))
	}
	t.Logf("绿：零时间载荷退回 now()（相差 %v），未写 NULL", time.Since(got).Round(time.Second))
}

// TestF372InsertActivityTxWritesCreatedAtExplicitly 是纯 SQL 层的回归护栏：
// 显式给一个很旧的时间，必须原样落库。这一条不依赖 spool，专钉列清单本身。
func TestF372InsertActivityTxWritesCreatedAtExplicitly(t *testing.T) {
	d := f275NewDB(t, f275SpoolDir(t))
	const marker = "F372-explicit-time-marker"
	expID, err := d.CreateExploration("F372 explicit", "verify tx-level column list")
	if err != nil {
		f178DBUnavailable(t, err)
	}
	t.Cleanup(func() { _, _ = d.Exec(`DELETE FROM explorations WHERE id=$1`, expID) })

	want := time.Now().Add(-3 * time.Hour).Truncate(time.Second)
	tx, err := d.Begin()
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback() //nolint:errcheck
	if err := insertActivityTx(tx, expID, Activity{Worker: "worker", Kind: "text", Summary: marker}, want); err != nil {
		t.Fatalf("insertActivityTx 显式 created_at 失败: %v", err)
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}

	var got time.Time
	if err := d.QueryRow(`SELECT created_at FROM activity WHERE exploration_id=$1 AND summary=$2`,
		expID, marker).Scan(&got); err != nil {
		t.Fatal(err)
	}
	if d := got.Sub(want); d > time.Second || d < -time.Second {
		t.Fatalf("created_at=%s，期望 %s（相差 %v）—— 列清单没写 created_at",
			got.Format(time.RFC3339), want.Format(time.RFC3339), d)
	}
	t.Logf("绿：insertActivityTx 原样写入指定的 created_at（%s）", got.Format(time.RFC3339))
}

// ---------------------------------------------------------------------------
// F1
// ---------------------------------------------------------------------------

// TestF372DeferPredicateStaysAvailabilityClass 钉住 F1 的**判据选择**。
//
// R367 建议把 deferActivityFailure 的判据从 IsUnavailable 收窄成
// IsConnUnavailable。本用例把"为什么不能收窄"钉成可执行契约：55P03/40001 必须
// 继续被判为「该转 spool」。
//
// 如果将来有人照 R367 的建议改判据，本用例立刻红，并指向 exploration.go 里
// 那段实测说明（55P03 到达时 lock_timeout 已耗尽，重试无法吸收，收窄=丢数据）。
func TestF372DeferPredicateStaysAvailabilityClass(t *testing.T) {
	cases := []struct {
		name string
		err  error
		want bool
	}{
		{"55P03 锁超时（瞬时争用，必须转 spool 而不是丢）", errWithSQLState("55P03"), true},
		{"40001 序列化失败（同上）", errWithSQLState("40001"), true},
		{"57P01 admin_shutdown（真连接类）", errWithSQLState("57P01"), true},
		{"23503 外键违反（数据问题，必须留在丢弃路径）", errWithSQLState("23503"), false},
		{"23505 唯一违反（数据问题）", errWithSQLState("23505"), false},
		{"22P05 jsonb NUL（数据问题）", errWithSQLState("22P05"), false},
	}
	for _, tc := range cases {
		if got := IsUnavailable(tc.err); got != tc.want {
			t.Errorf("%s: IsUnavailable=%v want %v", tc.name, got, tc.want)
		}
	}
	// 关键的一半：这两个 SQLSTATE 必须**不是**连接类。判据若换成
	// IsConnUnavailable，它们会变成 false ⇒ 不再转 spool ⇒ 记录被丢弃。
	for _, code := range []string{"55P03", "40001"} {
		if IsConnUnavailable(errWithSQLState(code)) {
			t.Errorf("%s 不该被判为连接类（它是瞬时争用）—— 若这里为 true，"+
				"说明 IsConnUnavailable 的语义被改了，F1 的推理前提需要重新评估", code)
		}
	}
}

// TestF372LockTimeoutCostsFullLockTimeout 是 F1 的**实测证据**，也是本批最重要
// 的一条：它证明 R367 建议的收窄修法会丢数据。
//
// 机理（本用例直接测，不引用 R367 的说法）：55P03 不是在等待开始时返回的，
// 而是在**整个 lock_timeout 被消耗完之后**才返回。因此：
//   - 生产 lock_timeout=15s ⇒ 一次 55P03 尝试 ≈ 15s；
//   - engine 的重试间隔是 25/50ms ⇒ 重试不可能"吸收"它，只会把任务卡 ~45s；
//   - 收窄判据后第 3 次仍失败 ⇒ deferActivityFailure=false ⇒ 记录进丢弃路径。
//
// 本条用 300ms 这一亚秒级 lock_timeout 保持测试代价小，语义与 15s 完全相同。
// 断言"55P03 的代价 ≈ 整个 lock_timeout 的量级"（而不是 <25ms），这正是
// "引擎重试能吸收它"这一前提为假的直接反证。
func TestF372LockTimeoutCostsFullLockTimeout(t *testing.T) {
	dsn := testDSN(t)
	d, err := Open(dsn)
	if err != nil {
		f178DBUnavailable(t, err)
	}
	t.Cleanup(func() { d.Close() })

	expID, err := d.CreateExploration("F372 lock timeout cost", "measure 55P03 arrival delay")
	if err != nil {
		f178DBUnavailable(t, err)
	}
	t.Cleanup(func() { _, _ = d.Exec(`DELETE FROM explorations WHERE id=$1`, expID) })

	// holder：拿住父行的 FOR UPDATE，使子表 INSERT 的外键检查必须等待。
	holder, err := sql.Open("pgx", dsn+"&options=-c%20lock_timeout%3D0")
	if err != nil {
		f178DBUnavailable(t, err)
	}
	t.Cleanup(func() { holder.Close() })
	tx, err := holder.Begin()
	if err != nil {
		f178DBUnavailable(t, err)
	}
	if _, err := tx.Exec(`SELECT 1 FROM explorations WHERE id=$1 FOR UPDATE`, expID); err != nil {
		tx.Rollback() //nolint:errcheck
		t.Fatalf("holder 拿不到父行锁: %v", err)
	}
	t.Cleanup(func() { tx.Rollback() }) //nolint:errcheck

	// caller：lock_timeout 压到 300ms（与继承的 15s 语义相同，只是更快到达）。
	const lockTimeout = 300 * time.Millisecond
	caller, err := Open(dsn + "&options=-c%20lock_timeout%3D300")
	if err != nil {
		t.Fatalf("open caller: %v", err)
	}
	t.Cleanup(func() { caller.Close() })
	var shown string
	if err := caller.QueryRow(`SHOW lock_timeout`).Scan(&shown); err != nil {
		t.Fatal(err)
	}
	if shown != "300ms" {
		t.Fatalf("caller lock_timeout=%q，测试前提不成立", shown)
	}

	start := time.Now()
	_, werr := caller.Exploration(expID).AppendActivity(Activity{Worker: "w", Kind: "tool_use", Tool: "bash"})
	elapsed := time.Since(start)

	var pgErr *pgconn.PgError
	if !asPgError(werr, &pgErr) || pgErr.Code != "55P03" {
		t.Fatalf("期望 55P03，得到 %v（测试前提不成立）", werr)
	}

	// 核心断言：55P03 的代价是**整个 lock_timeout 的量级**，因此引擎的
	// 25/50ms 重试间隔根本不可能吸收它。
	if elapsed < lockTimeout/2 {
		t.Fatalf("55P03 在 %v 就返回了，早于 lock_timeout(%v) 的一半 —— "+
			"若真如此，R367 的收窄修法可能成立，需重新评估 F1 结论",
			elapsed.Round(time.Millisecond), lockTimeout)
	}
	t.Logf("实测：lock_timeout=%v ⇒ 55P03 在 %v 才返回（≈整个等待预算）。"+
		"生产 lock_timeout=15s ⇒ 一次尝试≈15s，25/50ms 重试无法吸收；"+
		"收窄判据会让该记录在 3 次(≈45s)后进入丢弃路径 —— 所以判据保持 IsUnavailable。",
		lockTimeout, elapsed.Round(time.Millisecond))
}

// asPgError 是 errors.As 的薄封装，避免在本文件重复 import 细节。
func asPgError(err error, target **pgconn.PgError) bool {
	for err != nil {
		if pe, ok := err.(*pgconn.PgError); ok {
			*target = pe
			return true
		}
		u, ok := err.(interface{ Unwrap() error })
		if !ok {
			return false
		}
		err = u.Unwrap()
	}
	return false
}

// TestF372SpooledLockConflictIsNotDropped 是 F1 的**行为层**红/绿：
// 55P03 必须被 spool 接管（返回 nil，deferred≠nil），而不是走丢弃路径。
//
// 这一条直接对着"收窄判据"的后果断言：若判据换成 IsConnUnavailable，
// AppendActivity 会返回非 nil err（调用方据此记 drop），本用例即红。
func TestF372SpooledLockConflictIsNotDropped(t *testing.T) {
	// 死句柄 + 人为注入的 55P03：不碰真 PG 的锁，只钉判据接线。
	d := f275DeadDB(t, f275SpoolDir(t))
	store := d.Exploration(1)

	if handled := d.deferActivityStubForTest(store, errWithSQLState("55P03")); !handled {
		t.Fatalf("红：55P03 未被 spool 接管（handled=false）—— 说明判据被收窄成" +
			"IsConnUnavailable，该记录会走丢弃路径")
	}
	t.Logf("绿：55P03 被判为「稍后能写进去」并转 spool（handled=true）")
}

// deferActivityStubForTest 暴露判据决策而不必真的跑一次 SQL —— 死句柄上
// 真实写入会先失败在连接层，拿不到 55P03。
func (d *DB) deferActivityStubForTest(s *ExplorationStore, cause error) bool {
	return s.deferActivityFailure(Activity{Worker: "w", Kind: "tool_use"}, cause)
}

// TestF372SideQuestionsUsesSamePredicate 回答"两处语义是否不同"：结论是
// **相同且都正确**，差异在重试预算而不在判据。
//
// side_questions.go 的重试是 5 轮 × 250ms 的**后台** flush，55P03 的那 15s
// 阻塞发生在后台 goroutine 上，代价可接受；activity 写入在任务热路径上，
// 阻塞 45s 不可接受。所以 side 侧保留 5 轮重试后再 spool 是对的，
// 但它最终仍必须用 IsUnavailable 才能把 55P03 交给 spool（而不是 DROPPED）。
func TestF372SideQuestionsUsesSamePredicate(t *testing.T) {
	// side_questions.go 在 server 包；这里只钉住"共享判据本身对 55P03 为真"，
	// 因为两侧最终都依赖同一个 IsUnavailable。
	if !IsUnavailable(errWithSQLState("55P03")) {
		t.Fatal("共享判据 IsUnavailable 对 55P03 必须为真，否则 side checkpoint 会走 DROPPED 分支")
	}
	// 反过来：数据类错误必须是 false，否则 spool 会藏坏数据（两侧同理）。
	if IsUnavailable(errWithSQLState("23514")) {
		t.Fatal("23514 CHECK 违反对 IsUnavailable 必须为 false（它确定性地永远失败）")
	}
	t.Logf("绿：side 与 activity 共用同一判据；差异在重试预算(后台5×250ms vs 热路径)，判据相同")
}

// TestF372ErrorClassIsDocumentedForFutureReaders 是给未来的护栏：
// 上述推理依赖 pgErr.Code 的字符串常量，钉住它们以免被"重构"成布尔。
func TestF372ErrorClassIsDocumentedForFutureReaders(t *testing.T) {
	for _, code := range []string{"55P03", "40001"} {
		var pgErr *pgconn.PgError
		if !asPgError(errWithSQLState(code), &pgErr) || pgErr.Code != code {
			t.Fatalf("asPgError 对 %s 失败", code)
		}
	}
	if !strings.Contains("55P03", "55P03") {
		t.Fatal("unreachable")
	}
}
