package server

// F291 · 红/绿：side checkpoint 未纳入 spool（R112 同类缺陷复现）。
//
// R357 受控停机验收实测：
//
//	15 份会话快照永久丢失（task-14-exp-14-worker-i*, v7–17）
//	日志: [btw] checkpoint DROPPED ... after 5 attempts
//	⇒ 不是日志噪音，是数据丢失 —— 一份 side checkpoint 就是整个旁路会话的上下文。
//
// lead 在 R357 之后的第二次意外停机上又实测到 18 条 DROPPED，同一形态。
//
// 红（修前）：db/spool.go 只有 activity / tool_usage / llm_usage / llm_health(_clear)
//          五种类型，side checkpoint 写失败 5 次后进 server/side_questions.go:233
//          的 DROPPED 分支，永久丢弃。
// 绿（修后）：新增 spoolTypSideCheckpoint，连接类失败时 defer 到 spool，
//          PG 恢复后重放写回；永久性失败（CHECK 违反/身份非法）仍然大声丢弃，
//          因为重放它们只会永远失败，而且会让 spool 变成藏坏数据的地方。

import (
	"context"
	"log"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/Autumn-27/artex/db"
	"github.com/Autumn-27/artex/sidequestion"
)

// f291SideSnap builds a snapshot for a real conversation so the replay can actually
// insert it (the FK parent must exist).
func f291SideSnap(t *testing.T, d *db.DB) sidequestion.Snapshot {
	t.Helper()
	c, err := d.CreateConversation("mainagent", "F291 side spool", nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = d.DeleteConversation(c.ID) })
	return sidequestion.Snapshot{
		Parent:     sidequestion.Parent{ConversationID: c.ID},
		RunID:      time.Now().UnixNano(),
		Version:    7,
		CapturedAt: time.Now().UTC(),
	}
}

// TestF291SideCheckpointDeferredThenReplayed is the core green for defect 2:
// a checkpoint that cannot be written because PG is unreachable must land in the
// spool, and a replay must put it in side_question_sessions.
//
// RED: DeferSideCheckpoint did not exist and spoolTypSideCheckpoint was unknown, so
// the only outcome was the DROPPED line and a missing row (R357: 15 snapshots).
func TestF291SideCheckpointDeferredThenReplayed(t *testing.T) {
	pg := f99OpenDB(t)
	if pg == nil {
		t.Skip("无测试库配置，跳过需要真实 PG 的 side checkpoint 重放断言")
	}
	t.Cleanup(func() { pg.Close() })

	snap := f291SideSnap(t, pg)

	// A dead handle writes the deferral to a spool directory that the LIVE handle
	// will then replay — the same shape as "the process kept running while PG was
	// down, then PG came back".
	spoolParent := t.TempDir()
	dead := f275DeadDBForServer(t)
	dead.SetSpoolDataDir(spoolParent)

	if !dead.DeferSideCheckpoint(snap) {
		t.Fatal("红/绿：spool 应接管该 checkpoint（红=无此类型，只能 DROPPED 丢弃）")
	}
	if st := dead.SpoolStats(); st.Deferred < 1 {
		t.Fatalf("spool 未记账：Deferred=%d", st.Deferred)
	}

	// Before replay the row must NOT exist — otherwise the assertion proves nothing.
	if got, err := pg.SideSnapshot(context.Background(), snap.Parent.Key()); err != nil {
		t.Fatal(err)
	} else if got != nil {
		t.Fatal("重放前库里已有该快照，用例失去意义")
	}

	// Live handle replays the same spool directory.
	live := f99OpenDB(t)
	if live == nil {
		t.Skip("无测试库配置")
	}
	t.Cleanup(func() { live.Close() })
	live.SetSpoolDataDir(spoolParent)
	t.Cleanup(func() {
		_, _ = live.Exec(`DELETE FROM spool_replay_key WHERE typ=$1`, "side_checkpoint")
	})
	live.ReplaySpoolNow(context.Background())

	got, err := pg.SideSnapshot(context.Background(), snap.Parent.Key())
	if err != nil {
		t.Fatal(err)
	}
	if got == nil {
		t.Fatal("缺陷 2 红/绿：重放后 side_question_sessions 应出现该快照，得到 nil（红=永久丢失）")
	}
	if got.RunID != snap.RunID || got.Version != snap.Version {
		t.Fatalf("重放写回的快照身份不对：run=%d version=%d，期望 run=%d version=%d",
			got.RunID, got.Version, snap.RunID, snap.Version)
	}
	if st := live.SpoolStats(); st.DiskFiles != 0 || st.MemOnlyPending != 0 {
		t.Fatalf("重放成功后 spool 应清空：files=%d mem=%d", st.DiskFiles, st.MemOnlyPending)
	}
	t.Logf("缺陷 2 绿：checkpoint 转入 spool → 重放后库里出现 run=%d version=%d，spool 已清空（Replayed=%d）",
		got.RunID, got.Version, live.SpoolStats().Replayed)
}

// TestF291SideCheckpointReplayIsIdempotent covers the idempotency requirement:
// replaying the same entry twice (the real "committed but crashed before deleting
// the segment" case) must leave exactly one row and must not regress the version.
func TestF291SideCheckpointReplayIsIdempotent(t *testing.T) {
	pg := f99OpenDB(t)
	if pg == nil {
		t.Skip("无测试库配置")
	}
	t.Cleanup(func() { pg.Close() })
	t.Cleanup(func() {
		_, _ = pg.Exec(`DELETE FROM spool_replay_key WHERE typ=$1`, "side_checkpoint")
	})

	snap := f291SideSnap(t, pg)
	spoolParent := t.TempDir()
	live := f99OpenDB(t)
	if live == nil {
		t.Skip("无测试库配置")
	}
	t.Cleanup(func() { live.Close() })
	live.SetSpoolDataDir(spoolParent)
	live.ReplaySpoolNow(context.Background())

	// Defer + replay twice through the public path, and additionally a NEWER version
	// after the replay, to prove the monotonic guard keeps the newest row.
	if !live.DeferSideCheckpoint(snap) {
		t.Fatal("spool 未接管")
	}
	live.ReplaySpoolNow(context.Background())
	live.ReplaySpoolNow(context.Background()) // second round: must be a no-op

	var rows int
	if err := pg.QueryRow(`SELECT count(*) FROM side_question_sessions WHERE session_key=$1`,
		snap.Parent.Key()).Scan(&rows); err != nil {
		t.Fatal(err)
	}
	if rows != 1 {
		t.Fatalf("幂等：同一 key 应只有 1 行，得到 %d 行", rows)
	}
	got, err := pg.SideSnapshot(context.Background(), snap.Parent.Key())
	if err != nil || got == nil {
		t.Fatalf("读取快照失败: %v", err)
	}
	if got.Version != snap.Version {
		t.Fatalf("重复重放改动了版本：%d，期望 %d", got.Version, snap.Version)
	}

	// A stale replay must not overwrite a newer checkpoint.
	newer := snap
	newer.Version = snap.Version + 5
	if err := pg.SaveSideSnapshot(context.Background(), newer); err != nil {
		t.Fatal(err)
	}
	if !live.DeferSideCheckpoint(snap) { // replay the OLDER one again
		t.Fatal("spool 未接管")
	}
	live.ReplaySpoolNow(context.Background())
	after, err := pg.SideSnapshot(context.Background(), snap.Parent.Key())
	if err != nil || after == nil {
		t.Fatalf("读取快照失败: %v", err)
	}
	if after.Version != newer.Version {
		t.Fatalf("单调性被破坏：重放旧版本后版次变成 %d，期望保持 %d（新快照不能被旧重放覆盖）",
			after.Version, newer.Version)
	}
	t.Logf("缺陷 2 绿（幂等）：重放 2 次仍 1 行、版本 %d；重放旧版本不回退新快照 %d",
		snap.Version, after.Version)
}

// TestF291SideCheckpointPermanentFailureStillDrops pins the classification boundary:
// a deterministic failure must NOT be deferred, because replaying it would fail
// identically forever and the spool would become a hiding place for bad data.
func TestF291SideCheckpointPermanentFailureStillDrops(t *testing.T) {
	// CHECK violation (23514) is the documented permanent class.
	if db.IsUnavailable(errWithSQLStateForServer("23514")) {
		t.Fatal("23514（CHECK 违反）不应被归类为可转存 —— 重放只会永远失败")
	}
	if db.IsUnavailable(errWithSQLStateForServer("23503")) {
		t.Fatal("23503（外键违反）不应被归类为可转存")
	}
	// And the connection class must be deferrable.
	if !db.IsUnavailable(f281ConnErr(t)) {
		t.Fatal("连接类错误必须可转存，否则缺陷 2 的修法永远不触发")
	}
	t.Log("缺陷 2 绿（分类边界）：连接类可转存；23514/23503 仍然丢弃")
}

// TestF291FlushDefersInsteadOfDropping drives the real flush loop: with a dead
// handle the checkpoint must be logged as DEFERRED and appear in the spool, never as
// DROPPED.
//
// This is the production code path itself (flushSideSnapshots), so it is the closest
// thing to R357's observed "[btw] checkpoint DROPPED" line that can be reproduced
// without stopping PostgreSQL.
func TestF291FlushDefersInsteadOfDropping(t *testing.T) {
	var mu sync.Mutex
	var buf strings.Builder
	log.SetOutput(f291LogWriter(func(p []byte) (int, error) {
		mu.Lock()
		buf.Write(p)
		mu.Unlock()
		return len(p), nil
	}))
	t.Cleanup(func() { log.SetOutput(log.Writer()) })

	dead := f275DeadDBForServer(t)
	dead.SetSpoolDataDir(t.TempDir())
	pg := dead
	_ = pg

	// Side state must be initialised by hand: we only exercise the flush loop.
	s := &Server{}
	s.side = newF291SideState(t, dead)
	s.m = &Manager{pg: dead}

	snap := sidequestion.Snapshot{
		// Task identity (no DB round-trip needed for a dead handle): the flush loop
		// never touches the DB before SaveSideSnapshot.
		Parent:     sidequestion.Parent{TaskID: 14, ExplorationID: 14, IntentID: 1},
		RunID:      time.Now().UnixNano(),
		Version:    7,
		CapturedAt: time.Now().UTC(),
	}
	s.side.pending[snap.Parent.Key()] = snap

	for i := 0; i < flushSnapRetryLimit+1; i++ {
		s.flushSideSnapshots()
	}

	mu.Lock()
	out := buf.String()
	mu.Unlock()

	if strings.Contains(out, "checkpoint DROPPED") {
		t.Fatalf("缺陷 2 红/绿：连接类失败仍走了 DROPPED 分支（红=R357 的 15 份快照永久丢失）:\n%s", out)
	}
	if !strings.Contains(out, "checkpoint DEFERRED to spool") {
		t.Fatalf("缺陷 2 红/绿：应打印 DEFERRED 行，实际日志:\n%s", out)
	}
	if st := dead.SpoolStats(); st.Deferred < 1 {
		t.Fatalf("缺陷 2 红/绿：spool 未接管该 checkpoint（Deferred=%d），红=丢弃", st.Deferred)
	}
	// A deferred checkpoint must not be re-queued into `pending`: the spool already
	// owns the write, and re-queueing the same (run,version) would write it twice.
	// The `abandoned` marker is what enforces that, so it must still be present.
	if _, exists := s.side.abandoned[snap.Parent.Key()]; !exists {
		t.Fatal("被 spool 接管的 checkpoint 应留在 abandoned —— 否则 publisher 会把同一 (run,version) 重新排进 pending 并重复写入")
	}
	if _, queued := s.side.pending[snap.Parent.Key()]; queued {
		t.Fatal("被 spool 接管的 checkpoint 不应留在 pending（会与 spool 重放形成重复写入）")
	}
	t.Logf("缺陷 2 绿：flush 走 DEFERRED 路径，spool Deferred=%d，无 DROPPED 行",
		dead.SpoolStats().Deferred)
}

// newF291SideState builds just enough sideQuestionState for flushSideSnapshots.
func newF291SideState(t *testing.T, d *db.DB) *sideQuestionState {
	t.Helper()
	return &sideQuestionState{
		pending:   map[string]sidequestion.Snapshot{},
		latest:    map[string]sidequestion.Snapshot{},
		seen:      map[string][2]int64{},
		runs:      map[string]sideRun{},
		done:      make(chan struct{}),
		failures:  map[string]sideSnapFailure{},
		abandoned: map[string][2]int64{},
	}
}
