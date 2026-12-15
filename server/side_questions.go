package server

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"net/http"
	"os"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/Autumn-27/artex/agent"
	"github.com/Autumn-27/artex/db"
	"github.com/Autumn-27/artex/llmrec"
	"github.com/Autumn-27/artex/panicsafe"
	"github.com/Autumn-27/artex/sidequestion"
	"github.com/Autumn-27/norma/llm"
	"github.com/Autumn-27/norma/transcript"
	"github.com/jackc/pgx/v5/pgconn"
)

type sideRun struct {
	key    string
	parent sidequestion.Parent
	cancel context.CancelFunc
	done   chan struct{}
}
type sideQuestionState struct {
	mu           sync.Mutex
	commands     sync.Mutex // short admission / clear operations only, never inference
	flushMu      sync.Mutex // held only around the snapshot write loop; lets a clear wait for writes already in flight
	pending      map[string]sidequestion.Snapshot
	latest       map[string]sidequestion.Snapshot
	seen         map[string][2]int64
	runs         map[string]sideRun
	done         chan struct{}
	outputTokens int
	// failures counts the flush passes already spent on the snapshot currently
	// being retried for a key, so a snapshot the database rejects forever cannot
	// be re-queued at the ticker rate (R112). It is keyed by (run,version): a
	// newer checkpoint gets its own budget, so a live run is never silenced.
	failures map[string]sideSnapFailure
	// abandoned remembers the (run,version) already dropped for a key so a
	// republish of that same snapshot is not attempted (and logged) again.
	abandoned map[string][2]int64
}

// sideSnapFailure is the retry budget state for one snapshot.
type sideSnapFailure struct {
	run      int64
	version  int64
	attempts int
}

// flushSnapRetryLimit bounds how many consecutive flush passes may fail on one
// snapshot before it is dropped. The flush ticker runs every 250 ms, so an
// unbounded re-queue retried a permanently unwritable snapshot ~4x/s forever:
// R112 measured ~44,300 log lines from a single such snapshot, and its Pending()
// entry was never released. Five passes (~1.25 s) still rides out a transient
// failure while bounding both log volume and memory.
const flushSnapRetryLimit = 5

// maxSideTrackedKeys bounds the in-memory bookkeeping maps (seen/failures/abandoned)
// so long-running processes do not retain unbounded session keys in RAM (B-28).
var maxSideTrackedKeys = 4096

// sideOrphanGrace is how long sideEvents waits after seeing a DB 'running' row
// with no active local entry in s.side.runs before finalizing it as failed (B-29).
var sideOrphanGrace = 2 * time.Second

// pruneSideMapsLocked evicts inactive keys from seen/failures/abandoned once any
// map grows past maxSideTrackedKeys. Caller must hold s.side.mu.
func (s *Server) pruneSideMapsLocked() {
	limit := maxSideTrackedKeys
	if limit <= 0 {
		return
	}
	if len(s.side.seen) <= limit && len(s.side.failures) <= limit && len(s.side.abandoned) <= limit {
		return
	}
	active := make(map[string]struct{}, len(s.side.pending)+len(s.side.latest)+len(s.side.runs))
	for k := range s.side.pending {
		active[k] = struct{}{}
	}
	for k := range s.side.latest {
		active[k] = struct{}{}
	}
	for _, r := range s.side.runs {
		active[r.key] = struct{}{}
	}
	target := limit * 3 / 4
	if target >= limit {
		target = limit - 1
	}
	if len(s.side.seen) > limit {
		for k := range s.side.seen {
			if _, keep := active[k]; keep {
				continue
			}
			delete(s.side.seen, k)
			if len(s.side.seen) <= target {
				break
			}
		}
	}
	if len(s.side.failures) > limit {
		for k := range s.side.failures {
			if _, keep := active[k]; keep {
				continue
			}
			delete(s.side.failures, k)
			if len(s.side.failures) <= target {
				break
			}
		}
	}
	if len(s.side.abandoned) > limit {
		for k := range s.side.abandoned {
			if _, keep := active[k]; keep {
				continue
			}
			delete(s.side.abandoned, k)
			if len(s.side.abandoned) <= target {
				break
			}
		}
	}
}

// retryableSideSnapshotErr reports whether persisting the same snapshot could
// succeed on a later attempt. Two failures are deterministic properties of the
// values, not transient conditions, so replaying them is pointless — R112's whole
// defect was replaying exactly such a write:
//   - a CHECK violation (23514): the values cannot satisfy the constraint;
//   - db.ErrSideSessionIdentityConflict: the parent cannot form a legal row at all.
func retryableSideSnapshotErr(err error) bool {
	if err == nil || errors.Is(err, db.ErrSideParentGone) {
		return false
	}
	if errors.Is(err, db.ErrSideSessionIdentityConflict) {
		return false
	}
	return !isCheckViolation(err)
}

// isCheckViolation reports Postgres SQLSTATE 23514 (check_violation).
func isCheckViolation(err error) bool {
	var pgErr *pgconn.PgError
	return errors.As(err, &pgErr) && pgErr.Code == "23514"
}

func sideModel(cfg agent.Config, id int64, name string) sidequestion.Model {
	b, _ := json.Marshal([]any{cfg.Format, cfg.BaseURL, cfg.Model, cfg.ThinkingType, cfg.ReasoningEffort, cfg.Stream, cfg.MaxTokensField, cfg.SessionHeaderKey})
	h := sha256.Sum256(b)
	return sidequestion.Model{ProfileID: id, Name: name, Format: string(cfg.Format), Model: cfg.Model, Identity: hex.EncodeToString(h[:]), Streaming: cfg.Stream, WindowTokens: cfg.CompactionWindow()}
}

func bindSideProvider(p llm.Provider, cfg agent.Config, id int64, name string) llm.Provider {
	return sidequestion.Bind(p, sideModel(cfg, id, name))
}

func (s *Server) initSideQuestions() {
	s.side = &sideQuestionState{pending: map[string]sidequestion.Snapshot{}, latest: map[string]sidequestion.Snapshot{}, seen: map[string][2]int64{}, runs: map[string]sideRun{}, done: make(chan struct{}), failures: map[string]sideSnapFailure{}, abandoned: map[string][2]int64{}}
	if n, err := strconv.Atoi(os.Getenv("ARTEX_BTW_MAX_OUTPUT_TOKENS")); err == nil && n >= 256 && n <= 32768 {
		s.side.outputTokens = n
	}
	if s.m.pg == nil {
		close(s.side.done)
		return
	}
	if err := s.m.pg.InterruptSideRequests(s.ctx); err != nil {
		log.Printf("[btw] recover: %v", err)
	}
	s.ctx = sidequestion.WithPublisher(s.ctx, func(snap sidequestion.Snapshot) {
		s.side.mu.Lock()
		defer s.side.mu.Unlock()
		key := snap.Parent.Key()
		old, ok := s.side.seen[key]
		if ok && (old[0] > snap.RunID || old[0] == snap.RunID && old[1] >= snap.Version) {
			return
		}
		s.side.latest[key] = snap
		s.side.seen[key] = [2]int64{snap.RunID, snap.Version}
		// R112: a snapshot already dropped for this key (permanent failure or an
		// exhausted retry budget) must not be published back into `pending` — the
		// same unwritable values would just restart the retry storm. A NEWER
		// snapshot is published normally and gets its own retry budget.
		if bad, ok := s.side.abandoned[key]; ok && bad[0] == snap.RunID && bad[1] == snap.Version {
			s.pruneSideMapsLocked()
			return
		}
		s.side.pending[key] = snap
		s.pruneSideMapsLocked()
	})
	go func() {
		defer close(s.side.done)
		// R218: close(done) is registered FIRST so it runs even on the panic path —
		// s.side.done is what shutdown/completion waits on, and leaving it open would
		// hang that wait forever. The barrier is registered LAST so it runs FIRST and
		// catches the body; the goroutine then exits, which is the same end state the
		// ctx.Done() branch produces (one final flush already attempted).
		defer panicsafe.Recover("side-flush")
		tick := time.NewTicker(250 * time.Millisecond)
		defer tick.Stop()
		for {
			select {
			case <-tick.C:
				// One flush pass owns no cross-pass state (it swaps the pending map out
				// under mutexes and re-queues what failed), so a panic costs a pass
				// rather than stopping the 250ms checkpoint flusher for the process
				// lifetime — which would strand every side-question snapshot unpersisted.
				panicsafe.Do("side-flush", s.flushSideSnapshots)
			case <-s.ctx.Done():
				panicsafe.Do("side-flush", s.flushSideSnapshots)
				return
			}
		}
	}()
}

func (s *Server) flushSideSnapshots() {
	if s.side == nil || s.m.pg == nil {
		return
	}
	// perf: only the swap below needs `commands` (short admission state); the DB
	// writes now run under flushMu instead, so the side-question POST/DELETE paths
	// and every task drain stop queueing behind up to N×3s of snapshot
	// persistence. flushMu is still acquired BEFORE the swap so a concurrent clear
	// — which also waits on flushMu — cannot slip in between the capture and its
	// writes, nor have its delete undone by a batch captured just before it.
	s.side.flushMu.Lock()
	defer s.side.flushMu.Unlock()
	s.side.commands.Lock()
	s.side.mu.Lock()
	pending := s.side.pending
	s.side.pending = map[string]sidequestion.Snapshot{}
	s.side.mu.Unlock()
	s.side.commands.Unlock()
	for key, snap := range pending {
		// F368: 退避窗口内不发起写入。
		//
		// 生产实测（22:02:47→22:04:23，PG 拒连）[btw] 打了 95 行 = 19 个快照 ×
		// (attempt 1/5…4/5 + 1 行 DEFERRED)。关键点：那 19 个快照注定写不进去
		// （TCP 握手就失败），5 次重试换不来任何成功概率，只把 ticker 频率变成
		// 日志频率。F291 已经把"最终失败"正确转成 spool，本处只是把同一判定
		// **提前到发起连接之前**，于是在窗口内第一次就直接 DEFERRED。
		//
		// 业务语义不变：快照仍然转 spool（不丢、恢复后重放）；spool 不可用时
		// 退回 pending 等下一轮，绝不因为"跳过重试"而丢掉 checkpoints。
		if !db.ConnAvailable() {
			// 锁只包住 map 的改动，DeferSideCheckpoint（要写本地磁盘）在锁外调用 ——
			// 与下面既有的 DEFERRED 分支同一个次序。锁内做磁盘 IO 会卡住 publisher
			// 与新快照入队，正是本仓库 P2 那一类缺陷。
			// B-28: only delete pending[key] when it still holds the SAME (RunID, Version),
			// never a newer checkpoint published concurrently while flush runs.
			s.side.mu.Lock()
			if cur, ok := s.side.pending[key]; ok && cur.RunID == snap.RunID && cur.Version == snap.Version {
				delete(s.side.pending, key)
			}
			if bad, ok := s.side.abandoned[key]; !ok || bad[0] < snap.RunID || (bad[0] == snap.RunID && bad[1] <= snap.Version) {
				s.side.abandoned[key] = [2]int64{snap.RunID, snap.Version}
			}
			s.side.mu.Unlock()

			taken := s.m.pg.DeferSideCheckpoint(snap)
			if !taken {
				// spool 没接管 ⇒ 必须把快照放回去（仅当没有更新版本时），否则这次跳过就成了数据丢失。
				s.side.mu.Lock()
				if bad, ok := s.side.abandoned[key]; ok && bad[0] == snap.RunID && bad[1] == snap.Version {
					delete(s.side.abandoned, key)
				}
				if cur, ok := s.side.pending[key]; !ok || cur.RunID < snap.RunID || (cur.RunID == snap.RunID && cur.Version < snap.Version) {
					s.side.pending[key] = snap
				}
				s.side.mu.Unlock()
				continue
			}
			s.side.mu.Lock()
			if cur, ok := s.side.latest[key]; ok && cur.RunID == snap.RunID && cur.Version == snap.Version {
				delete(s.side.latest, key)
			}
			if f, ok := s.side.failures[key]; ok && f.run == snap.RunID && f.version == snap.Version {
				delete(s.side.failures, key)
			}
			s.pruneSideMapsLocked()
			s.side.mu.Unlock()
			log.Printf("[btw] checkpoint DEFERRED to spool key=%s run=%d version=%d (PG 退避窗口内，未发起写入；恢复后自动重放，未丢失)",
				key, snap.RunID, snap.Version)
			continue
		}
		ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
		err := s.m.pg.SaveSideSnapshot(ctx, snap)
		cancel()
		// Re-queue under s.side.mu only: the version comparison below is the same
		// one used before, so a newer snapshot already queued is never overwritten
		// by the stale one we just failed to persist.
		//
		// audit/R112: the re-queue used to be unconditional, so a snapshot the
		// database can never accept was rewritten at the ticker rate (250 ms) with
		// no limit, no backoff and no way out — ~44,300 log lines from one bad
		// checkpoint in production. Persistence failure is now classified:
		//   - permanent (a CHECK violation: the values cannot satisfy the
		//     constraint) is dropped immediately, since a retry can only produce
		//     the same error;
		//   - transient errors get flushSnapRetryLimit passes, then the snapshot is
		//     dropped as well — keeping it forever would only grow memory.
		// Either way the retry budget resets when a NEWER snapshot arrives, so a
		// live run is never silenced: each new checkpoint gets its own attempts.
		// Dropping is never silent (see the log lines below).
		fatal := !retryableSideSnapshotErr(err)
		s.side.mu.Lock()
		if err == nil || errors.Is(err, db.ErrSideParentGone) {
			if f, ok := s.side.failures[key]; ok && (f.run < snap.RunID || (f.run == snap.RunID && f.version <= snap.Version)) {
				delete(s.side.failures, key)
			}
			if bad, ok := s.side.abandoned[key]; ok && (bad[0] < snap.RunID || (bad[0] == snap.RunID && bad[1] <= snap.Version)) {
				delete(s.side.abandoned, key)
			}
			if cur, ok := s.side.latest[key]; ok && cur.RunID == snap.RunID && cur.Version == snap.Version {
				delete(s.side.latest, key)
			}
			s.pruneSideMapsLocked()
			s.side.mu.Unlock()
			continue
		}
		// Count the attempts of THIS snapshot: a different (run,version) is a new
		// snapshot that supersedes the one being retried, so its budget starts over.
		budget := s.side.failures[key]
		if budget.run != snap.RunID || budget.version != snap.Version {
			budget = sideSnapFailure{run: snap.RunID, version: snap.Version}
		}
		budget.attempts++
		attempts := budget.attempts
		s.side.failures[key] = budget
		// Do not re-queue a snapshot that is doomed, or one that already burned its
		// budget: this is what ends the retry storm.
		// B-28: guard delete(pending) and latest/failures cleanup with version equality
		// so a newer snapshot published during DB I/O is never dropped.
		if fatal || attempts >= flushSnapRetryLimit {
			if cur, ok := s.side.pending[key]; ok && cur.RunID == snap.RunID && cur.Version == snap.Version {
				delete(s.side.pending, key)
			}
			if cur, ok := s.side.latest[key]; ok && cur.RunID == snap.RunID && cur.Version == snap.Version {
				delete(s.side.latest, key)
			}
			if f, ok := s.side.failures[key]; ok && f.run == snap.RunID && f.version == snap.Version {
				delete(s.side.failures, key)
			}
			if bad, ok := s.side.abandoned[key]; !ok || bad[0] < snap.RunID || (bad[0] == snap.RunID && bad[1] <= snap.Version) {
				s.side.abandoned[key] = [2]int64{snap.RunID, snap.Version}
			}
			s.pruneSideMapsLocked()
		} else if newer, ok := s.side.pending[key]; !ok || newer.RunID < snap.RunID || (newer.RunID == snap.RunID && newer.Version < snap.Version) {
			s.side.pending[key] = snap
		}
		s.side.mu.Unlock()
		if err == nil || errors.Is(err, db.ErrSideParentGone) {
			continue
		}
		if fatal || attempts >= flushSnapRetryLimit {
			// F291: before declaring a checkpoint lost, offer it to the F275 spool when
			// the failure is a connection failure. R357 measured 15 snapshots
			// (task-14-exp-14-worker-i*, v7–17) permanently dropped in a single 90s PG
			// outage: they were not bad data, they were unreachable-database data, and
			// the spool (which already covered activity/tool_usage/llm_usage/llm_health)
			// simply had no entry type for them. A dropped checkpoint is the entire side
			// conversation's context, so it outranks everything else in the batch.
			//
			// Classification matters: only availability-class failures are deferred
			// (db.IsUnavailable). A CHECK violation or an illegal parent identity is
			// deterministic — replaying it would fail identically forever and turn the
			// spool into a hiding place for bad data, so those still drop here.
			if db.IsUnavailable(err) && s.m.pg.DeferSideCheckpoint(snap) {
				// Taken over by the spool: the record will be replayed once PostgreSQL
				// is back. The key stays in `abandoned` on purpose — that is what stops
				// the publisher from re-queueing the same (run,version) into `pending`
				// and writing it a second time alongside the spooled copy. A NEWER
				// snapshot for this key is published normally and gets its own budget.
				// The log line says "deferred", never "DROPPED" — an operator must not
				// read a recovered write as a loss.
				log.Printf("[btw] checkpoint DEFERRED to spool key=%s run=%d version=%d after %d attempts (PG 不可达；恢复后自动重放，未丢失): %v",
					key, snap.RunID, snap.Version, attempts, err)
				continue
			}
			// Dropping a checkpoint is a data-loss event for this session, so it is
			// logged unconditionally and loudly: otherwise the failure is invisible
			// beyond the per-attempt line (R112: the loss was only detectable by
			// diffing rows against conversations).
			log.Printf("[btw] checkpoint DROPPED key=%s run=%d version=%d after %d attempts: %v", key, snap.RunID, snap.Version, attempts, err)
			continue
		}
		// F368: 逐次打印的重试行是本缺陷的主体（生产 95 行里的 76 行）。连接类失败
		// 已经由共享守卫记账（它打迁移行 + 每 5 分钟汇总行），这里不再重复；但
		// **非连接类必须照旧逐次打印** —— 那是真正的查询/数据缺陷信号，不能被退避
		// 掩盖。DROPPED / DEFERRED 两行仍然无条件打印：它们是数据丢失/移交的事实。
		if !db.NotePGError(err) {
			log.Printf("[btw] checkpoint persistence (attempt %d/%d): %v", attempts, flushSnapRetryLimit, err)
		}
	}
}

// forgetSideKey drops the in-memory checkpoints for a cleared side-question key
// so nothing already queued is written back after ClearSideHistory — which would
// resurrect history the user just deleted. The caller must hold flushMu: that is
// what excludes a flush pass that captured this key but has not written it yet.
// Note the increment path (the publisher) takes only side.mu, so a snapshot
// published after this returns is still persisted — correct, it is new data.
func (s *Server) forgetSideKey(key string) {
	s.side.mu.Lock()
	delete(s.side.pending, key)
	delete(s.side.latest, key)
	delete(s.side.seen, key)
	// R112: a cleared key starts from a clean retry budget, so a later genuine
	// checkpoint for it is not blocked by the state of the deleted history.
	delete(s.side.failures, key)
	delete(s.side.abandoned, key)
	s.side.mu.Unlock()
}

// forgetSideWhere evicts in-memory side-question state for every session key
// matching match (used on conversation delete and task drain/archive/delete, B-28).
func (s *Server) forgetSideWhere(match func(key string) bool) {
	if s.side == nil || match == nil {
		return
	}
	s.side.mu.Lock()
	defer s.side.mu.Unlock()
	for k := range s.side.pending {
		if match(k) {
			delete(s.side.pending, k)
		}
	}
	for k := range s.side.latest {
		if match(k) {
			delete(s.side.latest, k)
		}
	}
	for k := range s.side.seen {
		if match(k) {
			delete(s.side.seen, k)
		}
	}
	for k := range s.side.failures {
		if match(k) {
			delete(s.side.failures, k)
		}
	}
	for k := range s.side.abandoned {
		if match(k) {
			delete(s.side.abandoned, k)
		}
	}
}

func (s *Server) sideSnapshot(ctx context.Context, p sidequestion.Parent) (*sidequestion.Snapshot, error) {
	s.side.mu.Lock()
	snap, ok := s.side.latest[p.Key()]
	s.side.mu.Unlock()
	if ok {
		return &snap, nil
	}
	return s.m.pg.SideSnapshot(ctx, p.Key())
}

func (s *Server) cancelSideWhere(match func(sidequestion.Parent) bool) []<-chan struct{} {
	if s.side == nil {
		return nil
	}
	s.side.mu.Lock()
	defer s.side.mu.Unlock()
	var done []<-chan struct{}
	for _, run := range s.side.runs {
		if match(run.parent) {
			run.cancel()
			done = append(done, run.done)
		}
	}
	return done
}

// Called after the task admission barrier closes and the main loops drain.
// Wait for final answer/usage writes before taking the archive snapshot.
func (s *Server) drainTaskSideQuestions(ctx context.Context, taskID string) error {
	if s.side == nil {
		return nil
	}
	id, _ := strconv.ParseInt(taskID, 10, 64)
	// audit: the old code took the commands lock with a bare Lock(), which ignores
	// ctx — a flush pass holding it for up to N×3s pinned the caller with no way
	// to give up (the drain callers pass a timeout ctx expecting to honour it).
	// commands is short-held now, so the wait is bounded in practice; this select
	// nonetheless makes the ctx contract hold.
	if err := s.lockCommandsCtx(ctx); err != nil {
		return err
	}
	done := s.cancelSideWhere(func(p sidequestion.Parent) bool { return p.TaskID == id })
	s.side.commands.Unlock()
	for _, ch := range done {
		select {
		case <-ch:
		case <-ctx.Done():
			return ctx.Err()
		}
	}
	// Flush without the commands lock (flushSideSnapshots takes it itself) so the
	// drain ctx bounds the wait instead of deadlocking on re-entry.
	s.flushSideSnapshots()
	// A failed flush must not silently leave the latest checkpoint out of archive.
	s.side.mu.Lock()
	defer s.side.mu.Unlock()
	for _, snap := range s.side.pending {
		if snap.Parent.TaskID == id {
			return errors.New("旁路上下文尚未保存，请重试")
		}
	}
	// Task is drained for archive/delete: evict in-memory bookkeeping for all keys
	// belonging to this task so snapshots/seen/abandoned do not leak in RAM (B-28).
	prefix := fmt.Sprintf("task-%d-", id)
	for k := range s.side.latest {
		if strings.HasPrefix(k, prefix) {
			delete(s.side.latest, k)
		}
	}
	for k := range s.side.seen {
		if strings.HasPrefix(k, prefix) {
			delete(s.side.seen, k)
		}
	}
	for k := range s.side.failures {
		if strings.HasPrefix(k, prefix) {
			delete(s.side.failures, k)
		}
	}
	for k := range s.side.abandoned {
		if strings.HasPrefix(k, prefix) {
			delete(s.side.abandoned, k)
		}
	}
	return nil
}

// lockCommandsCtx acquires the commands mutex but gives up when ctx is done, so
// callers holding a deadline cannot be pinned by a long admission/clear section.
// It returns ctx.Err() on abandonment (the lock is NOT held in that case).
func (s *Server) lockCommandsCtx(ctx context.Context) error {
	if ctx == nil || ctx.Done() == nil {
		s.side.commands.Lock()
		return nil
	}
	select {
	case <-ctx.Done():
		return ctx.Err()
	default:
	}
	// One reusable timer instead of time.After per attempt: the retry period is
	// 2ms, so a contended section used to allocate a new *Timer (one runtime
	// timer each) for every poll. The drain-then-Reset dance is the standard
	// pattern for a timer that may already have fired.
	timer := time.NewTimer(2 * time.Millisecond)
	defer timer.Stop()
	for {
		if s.side.commands.TryLock() {
			return nil
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-timer.C:
		}
		if !timer.Stop() {
			select {
			case <-timer.C:
			default:
			}
		}
		timer.Reset(2 * time.Millisecond)
	}
}

func (s *Server) cancelWorkerSide(taskID string, expID, iid int64) {
	if s.side == nil {
		return
	}
	id, _ := strconv.ParseInt(taskID, 10, 64)
	p := sidequestion.Parent{TaskID: id, ExplorationID: expID, IntentID: iid}
	s.side.commands.Lock()
	defer s.side.commands.Unlock()
	s.cancelSideWhere(func(parent sidequestion.Parent) bool { return parent == p })
}

func (s *Server) sideProvider(model sidequestion.Model) (llm.Provider, error) {
	var p llm.Provider
	var cfg agent.Config
	var ok bool
	if model.ProfileID > 0 {
		// Validate the persisted reference even if a previous provider is cached.
		current, exists := s.loadProfileConfig(model.ProfileID)
		if !exists || sideModel(current, model.ProfileID, model.Name).Identity != model.Identity {
			return nil, errors.New("模型配置已删除或变化，请先运行主 Agent 更新上下文")
		}
		p, cfg, ok = s.providerForProfile(model.ProfileID)
	} else {
		s.cfgMu.Lock()
		p, cfg, ok = s.llmDirect, s.llmCfg, s.llmOn
		s.cfgMu.Unlock()
	}
	if !ok || p == nil || sideModel(cfg, model.ProfileID, model.Name).Identity != model.Identity {
		return nil, errors.New("模型配置已删除或变化，请先运行主 Agent 更新上下文")
	}
	return p, nil
}

func (s *Server) sideParent(w http.ResponseWriter, r *http.Request, kind string) (sidequestion.Parent, bool) {
	p := sidequestion.Parent{}
	if s.side == nil || s.m.pg == nil {
		writeErr(w, 503, "旁路服务不可用")
		return p, false
	}
	id, err := strconv.ParseInt(r.PathValue("id"), 10, 64)
	if err != nil || id <= 0 {
		writeErr(w, 400, "bad id")
		return p, false
	}
	if kind == "conversation" {
		c, err := s.m.pg.GetConversation(id)
		if err != nil {
			writeStoreErr(w, err)
			return p, false
		}
		if c == nil {
			writeErr(w, 404, "conversation not found")
			return p, false
		}
		p.ConversationID = id
		return p, true
	}
	t, ok := s.m.Task(r.PathValue("id"))
	if !ok {
		writeErr(w, 404, "task not found")
		return p, false
	}
	pt, err := s.m.pg.GetTask(id)
	if err != nil {
		writeStoreErr(w, err)
		return p, false
	}
	if pt == nil || s.engine.IsDeleting(t.ID) {
		writeErr(w, 409, "任务已归档或正在删除")
		return p, false
	}
	p.TaskID, p.ExplorationID = id, t.ExpID
	if kind == "worker" {
		iid, err := strconv.ParseInt(r.PathValue("iid"), 10, 64)
		if err != nil || iid <= 0 {
			writeErr(w, 400, "bad intent id")
			return p, false
		}
		n, err := t.Store.GetNode(iid)
		if err != nil {
			writeStoreErr(w, err)
			return p, false
		}
		if n == nil || n.Kind != db.KindIntent {
			writeErr(w, 404, "intent not found")
			return p, false
		}
		if n.State == "stopped" {
			writeErr(w, 409, "Worker 已删除")
			return p, false
		}
		p.IntentID = iid
	}
	return p, true
}

func (s *Server) registerSideRoutes(mux *http.ServeMux) {
	for _, route := range []struct{ path, kind string }{{"/api/conversations/{id}", "conversation"}, {"/api/tasks/{id}/chat", "main"}, {"/api/tasks/{id}/intents/{iid}", "worker"}} {
		for _, method := range []string{"GET", "POST", "DELETE"} {
			mux.HandleFunc(method+" "+route.path+"/side-questions", func(w http.ResponseWriter, r *http.Request) {
				p, ok := s.sideParent(w, r, route.kind)
				if ok {
					s.handleSideQuestions(w, r, p)
				}
			})
		}
	}
	mux.HandleFunc("GET /api/side-questions/{requestID}/events", s.sideEvents)
	mux.HandleFunc("POST /api/side-questions/{requestID}/cancel", s.cancelSideRequest)
}

func (s *Server) handleSideQuestions(w http.ResponseWriter, r *http.Request, p sidequestion.Parent) {
	key := p.Key()
	if r.Method == "DELETE" {
		// perf: the DB delete used to run with the commands lock held, so a slow
		// ClearSideHistory blocked every side-question admission and every task
		// drain. Only the admission state needs the lock; the delete does not.
		s.side.commands.Lock()
		s.side.mu.Lock()
		for _, run := range s.side.runs {
			if run.key == key {
				run.cancel()
			}
		}
		s.side.mu.Unlock()
		s.side.commands.Unlock()
		// Wait for an in-flight write loop, then drop the queued/latest snapshots so
		// a batch captured just before this delete cannot write the history back.
		s.side.flushMu.Lock()
		s.side.commands.Lock()
		s.forgetSideKey(key)
		s.side.commands.Unlock()
		err := s.m.pg.ClearSideHistory(r.Context(), key)
		s.side.flushMu.Unlock()
		if err != nil {
			writeStoreErr(w, err)
			return
		}
		writeJSON(w, 200, map[string]bool{"cleared": true})
		return
	}
	snap, err := s.sideSnapshot(r.Context(), p)
	if err != nil {
		writeStoreErr(w, err)
		return
	}
	if r.Method == "GET" {
		before, _ := strconv.ParseInt(r.URL.Query().Get("before"), 10, 64)
		items, err := s.m.pg.SideHistory(r.Context(), key, before, 21)
		if err != nil {
			writeStoreErr(w, err)
			return
		}
		var next int64
		if len(items) > 20 {
			items = items[:20]
			next = items[len(items)-1].Ordinal
		}
		current, err := s.m.pg.CurrentSideRequest(r.Context(), key)
		if err != nil {
			writeStoreErr(w, err)
			return
		}
		var meta any
		if snap != nil {
			_, modelErr := s.sideProvider(snap.Model)
			reason := ""
			if modelErr != nil {
				reason = modelErr.Error()
			}
			meta = map[string]any{"captured_at": snap.CapturedAt, "model": snap.Model, "available": modelErr == nil, "reason": reason}
		}
		writeJSON(w, 200, map[string]any{"items": items, "current": current, "next_cursor": next, "snapshot": meta})
		return
	}
	r.Body = http.MaxBytesReader(w, r.Body, 32<<10)
	var in struct {
		Question string `json:"question"`
		ClientID string `json:"client_request_id"`
	}
	if json.NewDecoder(r.Body).Decode(&in) != nil {
		writeErr(w, 400, "bad json")
		return
	}
	in.Question = strings.TrimSpace(in.Question)
	if in.Question == "" || len([]rune(in.Question)) > 4000 || !validWorkerMessageRequestID(in.ClientID) {
		writeErr(w, 400, "问题须为 1–4000 字符，并提供有效请求 ID")
		return
	}
	s.side.commands.Lock()
	defer s.side.commands.Unlock()
	if p.TaskID > 0 && s.engine.IsDeleting(strconv.FormatInt(p.TaskID, 10)) {
		writeErr(w, 409, "任务正在归档或删除")
		return
	}
	if existing, err := s.m.pg.ExistingSideRequest(r.Context(), key, in.ClientID); err != nil {
		writeStoreErr(w, err)
		return
	} else if existing != nil {
		if existing.Question != in.Question {
			writeErr(w, 409, "同一请求 ID 不能用于不同问题")
			return
		}
		writeJSON(w, 200, existing)
		return
	}
	if snap == nil {
		writeErr(w, 409, "尚无上下文快照，请先运行主 Agent")
		return
	}
	provider, err := s.sideProvider(snap.Model)
	if err != nil {
		writeErr(w, 409, err.Error())
		return
	}
	s.side.mu.Lock()
	full := len(s.side.runs) >= 4
	busy := false
	for _, run := range s.side.runs {
		if run.key == key {
			busy = true
		}
	}
	s.side.mu.Unlock()
	if busy {
		writeErr(w, 409, db.ErrSideBusy.Error())
		return
	}
	if full {
		writeErr(w, 429, "旁路请求已达并发上限，请稍后重试")
		return
	}
	agentQuestion, ok := s.prepareChatMentionMessage(r.Context(), w, in.Question)
	if !ok {
		return
	}
	if err = s.m.pg.SaveSideSnapshot(r.Context(), *snap); err != nil {
		writeStoreErr(w, err)
		return
	}
	e, created, err := s.m.pg.StartSideRequest(r.Context(), *snap, in.ClientID, in.Question)
	if err != nil {
		writeErr(w, 409, err.Error())
		return
	}
	if created {
		ctx, cancel := context.WithTimeout(s.ctx, 120*time.Second)
		s.side.mu.Lock()
		s.side.runs[e.ID] = sideRun{key: key, parent: p, cancel: cancel, done: make(chan struct{})}
		s.side.mu.Unlock()
		go s.runSide(ctx, cancel, *e, p, provider, *snap, agentQuestion)
	}
	writeJSON(w, 202, e)
}

// sideStickySessionID returns the parent session's deterministic transcript
// session ID so providers configured with SessionHeaderKey route /btw to the
// same backend shard holding the parent's warm prefix KV cache. Falls back
// cleanly when no parent session ID is present.
func (s *Server) sideStickySessionID(parent sidequestion.Parent, exchangeID string) string {
	row := parent.RowParent()
	if row.ConversationID > 0 {
		return convSessionID(row.ConversationID)
	}
	if row.ExplorationID > 0 {
		if row.IntentID > 0 {
			return agent.WorkerSessionID(row.ExplorationID, row.IntentID)
		}
		if s != nil && s.m != nil && row.TaskID > 0 {
			if t, ok := s.m.Task(strconv.FormatInt(row.TaskID, 10)); ok && t != nil && t.Store != nil {
				if seg, err := t.Store.CurrentMainSeg(); err == nil && seg > 0 {
					return fmt.Sprintf("exp%d-main-s%d", row.ExplorationID, seg)
				}
			}
		}
		return fmt.Sprintf("exp%d-main", row.ExplorationID)
	}
	if exchangeID != "" {
		return fmt.Sprintf("exp%d-btw-%s", parent.ExplorationID, exchangeID)
	}
	return "btw"
}

func (s *Server) runSide(ctx context.Context, cancel context.CancelFunc, e sidequestion.Exchange, parent sidequestion.Parent, provider llm.Provider, snapshot sidequestion.Snapshot, agentQuestion string) {
	defer cancel()
	defer func() {
		s.side.mu.Lock()
		if run, ok := s.side.runs[e.ID]; ok {
			close(run.done)
		}
		delete(s.side.runs, e.ID)
		s.side.mu.Unlock()
	}()
	// B-29: registered BEFORE panicsafe.Recover (so in LIFO it runs right AFTER
	// panicsafe.Recover catches a panic, and BEFORE run.done/runs cleanup). If
	// runSide panicked or its normal final persist failed, ensure the DB row leaves
	// 'running' so future side-questions are not permanently wedged on ErrSideBusy.
	finalized := false
	defer func() {
		if finalized || s.m == nil || s.m.pg == nil {
			return
		}
		if e.Status == "" || e.Running() {
			e.Status = "failed"
		}
		if e.Error == "" {
			e.Error = "旁路回答异常中止，请重试"
		}
		for attempt := 0; attempt < 3; attempt++ {
			e.Sequence++
			writeCtx, stop := context.WithTimeout(context.Background(), 3*time.Second)
			_, err := s.m.pg.UpdateSideRequest(writeCtx, e)
			stop()
			if err == nil {
				return
			}
			log.Printf("[btw] fallback finalize persistence (attempt %d/3): %v", attempt+1, err)
			if attempt < 2 {
				time.Sleep(100 * time.Millisecond)
			}
		}
	}()
	// R218: registered LAST, so it runs FIRST (LIFO) — before the defers above.
	// All of those must still run on the panic path, and for good reason:
	//   - fallback finalize transitions the DB row out of 'running' (B-29);
	//   - close(run.done) is what an SSE waiter selects on; leaving it unclosed would
	//     hang that stream until its own timeout;
	//   - delete(s.side.runs, ...) is what stops cancelSideRequest from finding a run
	//     that is already dead, and what keeps the map from leaking one entry per
	//     panicked answer;
	//   - cancel() releases the 120s timeout context either way.
	// This goroutine is started with `go s.runSide(...)`, so no caller frame can
	// recover for it: without this, one bad provider answer took down the backend.
	defer panicsafe.Recover("btw-run")
	// F405: reuse the parent session's deterministic SessionID so gateways routing
	// on SessionHeaderKey send /btw to the same backend replica holding the parent's
	// warm KV cache, while keeping worker="btw" in llm_usage via llmrec.WithWorker.
	ctx = transcript.WithSessionID(ctx, s.sideStickySessionID(parent, e.ID))
	ctx = llmrec.WithWorker(ctx, "btw")
	if parent.TaskID > 0 {
		ctx = llmrec.WithTaskID(ctx, strconv.FormatInt(parent.TaskID, 10))
	}
	// Deletions can race between request insertion and registration. Observe the
	// persisted lifecycle even while a provider is blocked without emitting text.
	go func() {
		// R218: its own stack, so runSide's barrier above does not cover it. Recover-
		// then-exit is the right shape: this watcher only polls the row and calls
		// cancel(), and runSide's own ctx/timeout still terminates the answer.
		defer panicsafe.Recover("btw-watch")
		tick := time.NewTicker(500 * time.Millisecond)
		defer tick.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-tick.C:
				row, err := s.m.pg.SideRequest(ctx, e.ID)
				if err == nil && (row == nil || !row.Running()) {
					cancel()
					return
				}
			}
		}
	}()
	lastSave := time.Now()
	persist := func() (bool, error) {
		e.Sequence++
		writeCtx, stop := context.WithTimeout(context.Background(), 3*time.Second)
		defer stop()
		ok, err := s.m.pg.UpdateSideRequest(writeCtx, e)
		if err != nil {
			log.Printf("[btw] answer persistence: %v", err)
			return true, err
		}
		return ok, nil
	}
	memory, runErr := s.m.pg.SideMemory(ctx, e)
	var answer sidequestion.Answer
	if runErr == nil {
		answer, e.Context, runErr = (sidequestion.SideQuestionService{Provider: provider}).Respond(ctx, snapshot, agentQuestion, sidequestion.Replay{
			Memory: memory,
			Load: func(ctx context.Context, after int64) ([]sidequestion.Exchange, error) {
				return s.m.pg.SideReplayPage(ctx, e, after)
			},
			Save: func(ctx context.Context, memory sidequestion.Memory) error {
				return s.m.pg.SaveSideMemory(ctx, e, memory)
			},
		}, sidequestion.ContextOptions{OutputTokens: s.side.outputTokens}, func(a sidequestion.Answer, info sidequestion.ContextInfo) {
			phaseChanged := e.Context.Phase != info.Phase
			e.Answer, e.Usage, e.Context = a.Text, a.Usage, info
			if phaseChanged || time.Since(lastSave) >= 250*time.Millisecond {
				lastSave = time.Now()
				if ok, _ := persist(); !ok {
					cancel()
				}
			}
		})
	}
	e.Answer, e.Usage = answer.Text, answer.Usage
	e.Status = "completed"
	if ctx.Err() != nil {
		e.Status = "cancelled"
		e.Error = "回答已停止"
		if errors.Is(ctx.Err(), context.DeadlineExceeded) {
			e.Status = "failed"
			e.Error = "旁路回答超过 120 秒，已停止"
		}
	} else if runErr != nil {
		e.Status = "failed"
		e.Error = runErr.Error()
	}
	for attempt := 0; attempt < 3; attempt++ {
		if _, err := persist(); err == nil {
			finalized = true
			break
		}
		if attempt < 2 {
			time.Sleep(100 * time.Millisecond)
		}
	}
}

func (s *Server) cancelSideRequest(w http.ResponseWriter, r *http.Request) {
	if s.side == nil || s.m.pg == nil {
		// Same guard as sideParent: initSideQuestions tolerates a deployment with no
		// side-question store (side==nil) and no PostgreSQL. Reaching pg here would
		// nil-dereference on the HTTP path and only surface as a dropped connection.
		writeErr(w, 503, "旁路服务不可用")
		return
	}
	e, err := s.m.pg.SideRequest(r.Context(), r.PathValue("requestID"))
	if err != nil {
		writeStoreErr(w, err)
		return
	}
	if e == nil {
		writeErr(w, 404, "side question not found")
		return
	}
	s.side.mu.Lock()
	if run, ok := s.side.runs[e.ID]; ok {
		run.cancel()
	}
	s.side.mu.Unlock()
	writeJSON(w, 200, map[string]bool{"cancelled": true})
}

func (s *Server) sideEvents(w http.ResponseWriter, r *http.Request) {
	if s.side == nil || s.m.pg == nil {
		// See cancelSideRequest: without this the SSE path panics on a nil pg/side.
		writeErr(w, 503, "旁路服务不可用")
		return
	}
	flusher, ok := w.(http.Flusher)
	if !ok {
		writeErr(w, 500, "streaming unavailable")
		return
	}
	id := r.PathValue("requestID")
	first, err := s.m.pg.SideRequest(r.Context(), id)
	if err != nil {
		writeStoreErr(w, err)
		return
	}
	if first == nil {
		writeErr(w, 404, "side question not found")
		return
	}
	w.Header().Set("Content-Type", "text/event-stream")
	w.Header().Set("Cache-Control", "no-cache")
	w.Header().Set("X-Accel-Buffering", "no")
	seq := int64(-1)
	var orphanSince time.Time
	tick := time.NewTicker(250 * time.Millisecond)
	defer tick.Stop()
	heartbeat := time.NewTicker(15 * time.Second)
	defer heartbeat.Stop()
	for {
		e := first
		first = nil
		if e == nil {
			e, err = s.m.pg.SideRequest(r.Context(), id)
		}
		if err != nil {
			return
		}
		if e == nil {
			fmt.Fprint(w, "event: cleared\ndata: {}\n\n")
			flusher.Flush()
			return
		}
		if e.Sequence > seq {
			b, _ := json.Marshal(e)
			fmt.Fprintf(w, "id: %d\nevent: snapshot\ndata: %s\n\n", e.Sequence, b)
			flusher.Flush()
			seq = e.Sequence
		}
		if !e.Running() {
			return
		}
		// B-29: if DB still shows 'running' but no local runSide owns this request
		// after a brief grace period, finalize the orphaned request and close SSE.
		s.side.mu.Lock()
		_, hasLocalRun := s.side.runs[id]
		s.side.mu.Unlock()
		if hasLocalRun {
			orphanSince = time.Time{}
		} else if orphanSince.IsZero() {
			orphanSince = time.Now()
		} else if time.Since(orphanSince) >= sideOrphanGrace {
			stale := *e
			stale.Status = "failed"
			if stale.Error == "" {
				stale.Error = "旁路回答已中止（后台运行已结束）"
			}
			stale.Sequence++
			writeCtx, stop := context.WithTimeout(context.Background(), 3*time.Second)
			_, _ = s.m.pg.UpdateSideRequest(writeCtx, stale)
			stop()
			if fresh, ferr := s.m.pg.SideRequest(r.Context(), id); ferr == nil && fresh != nil {
				stale = *fresh
			}
			b, _ := json.Marshal(&stale)
			fmt.Fprintf(w, "id: %d\nevent: snapshot\ndata: %s\n\n", stale.Sequence, b)
			flusher.Flush()
			return
		}
		select {
		case <-r.Context().Done():
			return
		case <-s.ctx.Done():
			return
		case <-tick.C:
		case <-heartbeat.C:
			fmt.Fprint(w, ": keepalive\n\n")
			flusher.Flush()
		}
	}
}
