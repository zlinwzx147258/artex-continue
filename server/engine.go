package server

import (
	"context"
	"errors"
	"fmt"
	"log"
	"runtime/debug"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/Autumn-27/artex/agent"
	"github.com/Autumn-27/artex/db"
	"github.com/Autumn-27/artex/intercept"
	"github.com/Autumn-27/artex/stall"
	"github.com/Autumn-27/norma/harness"
	"github.com/Autumn-27/norma/llm"
	"github.com/jackc/pgx/v5/pgconn"
)

// isFKViolation reports whether err is a Postgres foreign-key violation (SQLSTATE
// 23503) — e.g. an activity insert whose exploration_id has no parent row.
func isFKViolation(err error) bool {
	var pgErr *pgconn.PgError
	return errors.As(err, &pgErr) && pgErr.Code == "23503"
}

// errActivityConnSuppressed marks an activity write that failed because PostgreSQL
// was unreachable AND the shared db availability guard already reported it (F281).
//
// Why a sentinel instead of a bool return: appendActivity's signature is part of
// the write path's existing contract, and every caller treats a non-nil error as
// "this record was dropped". The sentinel keeps that meaning (the record WAS
// dropped) while telling emitActivity's logging branch that the guard owns the
// line. errors.Is keeps it working when the caller wraps it.
var errActivityConnSuppressed = errors.New("activity: PostgreSQL 连接不可用（日志已由退避守卫折叠）")

// dropReason classifies why an activity write was dropped, so the log can be
// grouped/analysed by cause rather than by raw error text.
func dropReason(err error) string {
	var pgErr *pgconn.PgError
	if errors.As(err, &pgErr) {
		switch pgErr.Code {
		case "23503":
			return "fk_violation(23503,父exploration不存在)"
		case "23505":
			return "unique_violation(23505)"
		default:
			return "pg_error(" + pgErr.Code + ")"
		}
	}
	return "write_error"
}

// bumpDrop increments and returns the running count of dropped (unpersistable)
// activity records for a task. Concurrent planner + worker emits race here, so the
// counter is an atomic behind sync.Map. The count in the log shows loss scale at a
// glance instead of forcing a grep-and-count.
func (e *Engine) bumpDrop(taskID string) int64 {
	v, _ := e.dropCnt.LoadOrStore(taskID, new(int64))
	return atomic.AddInt64(v.(*int64), 1)
}

// preview collapses newlines and trims s to a short rune-safe snippet for one-line
// log output (avoids dumping a multi-KB summary/detail into the log).
func preview(s string, n int) string {
	s = strings.ReplaceAll(s, "\r", " ")
	s = strings.ReplaceAll(s, "\n", " ")
	r := []rune(s)
	if len(r) > n {
		return string(r[:n]) + "…"
	}
	return string(r)
}

// model_error（provider/API 故障：LLM 层瞬时重试耗尽，或流已开始后中途断流）
// 收场的 work 不是「试过没做完」也不是真失败，而是外部抖动。默认把它当永久
// blocked 会白丢一条意图，所以这里对该终态额外重跑几次，每次之间退避一下，给
// provider 恢复的时间；重试期间若被暂停/终止/取消则立即让位给对应分支处理。
const (
	modelErrorRetries      = 2               // model_error 收场后额外重试的次数
	modelErrorRetryBackoff = 3 * time.Second // 每次重试前的退避
	workControlWaitTimeout = 30 * time.Second
)

var errWorkControlConflict = errors.New("work control conflict")

// shouldReplayModelError is the FULL continue-condition of the model_error replay
// loop, named so the red/green test drives the real decision rather than a copy.
//
// It is exactly the condition the loop used to inline:
//
//	retryableWorkerModelError(reason, err) && workOK && taskOK &&
//	!e.IsPaused(taskID) && !e.isSettling(taskID)
//
// plus nothing else — the upstream gate lives in modelErrorReplayGate and is
// called separately by the loop, so that each knob stays independently testable
// and the two failure explanations stay distinguishable in the log.
func (e *Engine) shouldReplayModelError(taskID string, reason harness.TerminalReason, err error, workOK, taskOK bool) bool {
	if !retryableWorkerModelError(reason, err) {
		return false
	}
	if !workOK || !taskOK {
		return false
	}
	return !e.IsPaused(taskID) && !e.isSettling(taskID)
}

// modelErrorReplayGate decides whether a model_error intent may be replayed on the
// SAME upstream. It is a thin, testable wrapper over the task-level F276 backoff
// state so the replay loop's condition can be pinned without spinning a whole Task.
//
// Returns ok=false (and the remaining backoff) when the task is inside an upstream
// backoff window: the recent completion window says the upstream is broken, and a
// replay would re-pay it. When the budget knob is off, inUpstreamBackoff() is
// always false, so this gate is a no-op and old behaviour is restored exactly.
func (e *Engine) modelErrorReplayGate(taskID string) (ok bool, remaining time.Duration) {
	if inBackoff, rem := e.inUpstreamBackoff(taskID); inBackoff {
		return false, rem
	}
	return true, 0
}

// retryableWorkerModelError excludes errors already handled by the task router.
// In particular, a quota error after partial streaming advances the task cursor
// for the next LLM call but must not replay this whole intent on the backup.
func retryableWorkerModelError(reason harness.TerminalReason, err error) bool {
	return reason == harness.ReasonModelError && !isTaskLLMRuntimeError(err)
}

// Engine drives the event-driven exploration loop with real LLM agents
// (docs §4.3/§4.4): on asset/exploration-graph change (debounced) it wakes the
// planner, which reads the route, queries assets, judges goals and emits intents;
// N concurrent work agents claim intents and execute them. There is no
// simulation mode — an LLM provider is required. The planner/worker can be
// (re)installed at runtime (LLM configured from the UI); the loops always run
// but idle until an LLM is set.
type Engine struct {
	m        *Manager
	debounce time.Duration

	bc *Broadcaster // live activity pub/sub (SSE)

	started  sync.Map // taskID -> bool, so Run is idempotent per task
	lastAct  sync.Map // taskID -> int64 unix, last planner/worker activity (heartbeat)
	llmCalls sync.Map // taskID -> *int64, actual planner/worker/main-agent LLM calls
	paused   sync.Map // taskID -> bool, user-paused (planner + workers idle but loops alive)
	deleting sync.Map // taskID -> bool, delete barrier (no new task-owned writes)
	dropCnt  sync.Map // taskID -> *int64, running count of dropped (unpersistable) activity records

	// deleteMu makes installing the delete barrier atomic with registering a new
	// task operation. Once BeginDelete returns, every admitted writer is reflected
	// in inflight and every later writer is rejected.
	deleteMu sync.RWMutex

	// Every long-lived task goroutine (planner, workers and deadline coordinator)
	// runs under one task-scoped context. Successful deletion cancels that context,
	// waits for all goroutines, then releases every task-level Engine reference.
	runtimeMu sync.Mutex
	runtimes  map[string]*taskRuntime

	// per-task execution context: each planner.Plan / worker.Execute runs under it,
	// so pausing can CANCEL an in-flight run (not just skip the next one). Recreated
	// on resume since cancelling is one-shot. Every cancellation carries a named
	// cause so the activity trace can identify the initiating control path.
	execMu     sync.Mutex
	execCancel map[string]context.CancelCauseFunc
	execCtx    map[string]context.Context

	// Per-work control lets the planner kill a worker and lets the UI pause/cancel
	// one intent without pausing the whole task. The done channel closes only after
	// runWorkerStep has stopped writing and committed its final state.
	workMu sync.Mutex
	work   map[int64]*workExecution

	// steerBox queues planner course-corrections for a running work (keyed by intent
	// id). The worker's PreToolUse hook drains it before its next tool call and hands
	// the message to the model (blocking that call) so it re-plans — no kill needed.
	steerMu  sync.Mutex
	steerBox map[int64][]string

	plannerRound sync.Map // taskID -> int, planner round counter (for UI round separators)

	// 任务级超时(见 docs/任务级超时与收尾设计.md):
	settling     sync.Map // taskID -> bool, 任务已进入收尾时序(停止派/领新意图)
	deadline     sync.Map // taskID -> int64 unix, 绝对截止时刻(首次运行时盖章;0/缺省=不限)
	stamped      sync.Map // taskID -> bool, first_run_at 是否已盖章(本进程内只盖一次)
	inflight     sync.Map // taskID -> *int64, 在跑的 planner.Plan + worker.Execute 计数(用于 drain)
	coordStarted sync.Map // taskID -> bool, deadline 协调器是否已启动(Run/reload 去重)
	// F276: taskID -> *modelErrorBudget, 任务级 model_error 失败预算（见
	// task_lifecycle.go 缺陷②）。单次 LLM 调用的重试（同 provider → 故障转移 →
	// 熔断）都是有界的，但「再来一条意图」这一层没有界：上游 503 持续 5 小时，
	// 任务就以完全相同的方式重跑 5 小时，状态永远是 running、产出为零。这里给
	// 那一层装一个刹车，用滑动窗口的成功率而不是次数，避免抖动误伤。
	modelErrBudget sync.Map
	// F276: taskID -> int64 unix, 「因上游持续失败而退避」的到期时刻。退避期间
	// worker 不再领新意图（planner 照常跑，因为它正是复位的观察者）。到期后自动
	// 解除，不需要人工干预；OOM 级故障（provider 换掉、限流窗口过去）由此自愈。
	upstreamUntil sync.Map
	// upstreamStreak: taskID -> *int64, 连续进入退避的次数（用于 2 倍递增到上限）。
	// 只在一次成功之后复位 —— 因此「反复失败后退避越来越久」是被计数保证的，
	// 而不是靠时间巧合。
	upstreamStreak sync.Map
	// noLLMWarned 记录哪些任务已经报过「解析不到可运行的 Planner/Worker」。
	// 只为诊断日志去重,不参与任何控制流:plannerLoop 的心跳与边沿唤醒都会走到
	// 那个分支,逐个打日志会刷屏。每个任务每进程一行。
	//
	// F168: 「只为诊断去重」不等于「可以永久驻留」——它的作用域是【任务生命周期】,
	// 不是进程级单例,所以必须有与置位配对的删除点。R116 只把它接到了终态回收
	// (clearTaskTimeoutState),那时 StopTask 仍不删它 ⇒ 一个 running 任务置位后被
	// 删除/归档,key 就永久留下。现在两个生命周期出口都删:终态回收 + StopTask。
	noLLMWarned sync.Map // taskID -> bool

	// stallGate is the anti-stall observation gate (F239/R266 建议3). It accumulates
	// terminal intent outcomes and logs findings/100 + done_pct, warning when a full
	// window of completed intents produces ZERO findings — the R266 shape (159 intents,
	// 0 findings, 0% done) that both existing signals missed because neither is an
	// error any single operation can log.
	//
	// It is OBSERVATION ONLY: it participates in no decision, and a nil gate is inert
	// (see stall.Gate.Observe), so tests and alt constructors keep working unchanged.
	//
	// F245 (R271): the gate accumulates PER TASK. A single process-wide counter let one
	// finding from a healthy task mask a task that had produced nothing for hours.
	stallGate *stall.Gate

	// resolve returns a task's dedicated planner/worker (wired by the server as the
	// authoritative task-router). nil,nil means this task is deliberately unavailable
	// (for example an exhausted failover chain) — there is no global-pair fallback.
	resolve              func(t *Task) (*agent.Planner, *agent.Worker)
	resolveAuthoritative bool
	// readiness reports whether a global LLM provider is configured — the signal behind
	// Ready()/the llm_configured indicator. Wired once at startup; nil → not ready.
	readiness func() bool
	// dbAvail is the F271 PostgreSQL availability hook (dbGate.Available). While it
	// reports false the planner/worker loops PARK instead of retrying: the point of
	// the fix is to stop generating new writes that can only fail. nil → available,
	// so every engine built without a server (tests) is unaffected.
	dbAvail func() bool

	// fix F98/R57-6: the three seams behind the LLM-quota block write. They exist so
	// the failure path can be TESTED (the whole point of R57 §4.6 is that it was
	// never exercised): a test injects a failing SetIntentBlockedReason and asserts
	// the intent does not stay silently 'running'. nil ⇒ the production behaviour.
	// Not exported, not settable from outside the package, and never touched by
	// production code paths.
	blockFailForTest        func(id int64, reason string) error
	transitionIntentForTest func(store *db.ExplorationStore, id int64, expected, state string) error
	activitySpyForTest      func(a db.Activity)
	// terminalStatusForTest is the seam for the guarded terminal write used by the
	// panic barrier. It exists so the R103 §7-③ path can be TESTED: a transient
	// failure on the first attempt (the very case the retry was added for) cannot be
	// produced against a real PostgreSQL without breaking the pool for good.
	// nil ⇒ the production behaviour; never set outside tests.
	terminalStatusForTest func(taskID, status string) (bool, error)
}

// setTerminalStatusGuarded is the seam wrapper for Manager.SetTaskStatusGuarded.
func (e *Engine) setTerminalStatusGuarded(taskID, status string) (bool, error) {
	if e.terminalStatusForTest != nil {
		return e.terminalStatusForTest(taskID, status)
	}
	return e.m.SetTaskStatusGuarded(taskID, status)
}

// setIntentBlockedReason is the seam for the quota block write; see the fields above.
func (e *Engine) setIntentBlockedReason(store *db.ExplorationStore, id int64, reason string) error {
	if e.blockFailForTest != nil {
		return e.blockFailForTest(id, reason)
	}
	return store.SetIntentBlockedReason(id, reason)
}

// transitionIntent is the seam for the state CAS; see the fields above.
func (e *Engine) transitionIntent(store *db.ExplorationStore, id int64, expected, state string) error {
	if e.transitionIntentForTest != nil {
		return e.transitionIntentForTest(store, id, expected, state)
	}
	return transitionIntentState(store, id, expected, state)
}

type taskRuntime struct {
	ctx    context.Context
	cancel context.CancelFunc
	wg     sync.WaitGroup
	// engine/taskID let the routine guard (see runTaskRoutine) attribute a
	// recovered panic to the right task without changing runTaskRoutine's
	// caller-facing shape at every spawn site.
	engine *Engine
	taskID string
}

type workExecution struct {
	cancel context.CancelCauseFunc
	done   chan error
	action string // user action: pause | cancel
	// taskID is the task this work belongs to. It is the ONLY way to reach the
	// entry from StopTask: e.work is keyed by intent id, never by task. Without
	// it a task-scoped teardown cannot find the work its intent left behind.
	taskID string
}

// nextPlannerRound returns the next planner round number for a task (1-based).
func (e *Engine) nextPlannerRound(taskID string) int {
	v, _ := e.plannerRound.LoadOrStore(taskID, 0)
	n := v.(int) + 1
	e.plannerRound.Store(taskID, n)
	return n
}

// Pause stops a task: marks it paused AND cancels any in-flight planner/worker run
// for it (a long worker.Execute would otherwise keep going until it finishes).
func (e *Engine) Pause(taskID string, cause error) {
	e.paused.Store(taskID, true)
	e.cancelExec(taskID, cause)
}

// BeginDelete installs an execution barrier before task data/files are removed.
// The temporary pause is not a user pause. The server serializes this transition
// with lifecycle admission and tells AbortDelete whether the persisted task is
// paused/queued if cleanup fails.
func (e *Engine) BeginDelete(taskID string) bool {
	e.deleteMu.Lock()
	if _, loaded := e.deleting.LoadOrStore(taskID, true); loaded {
		e.deleteMu.Unlock()
		return false
	}
	e.paused.Store(taskID, true)
	e.deleteMu.Unlock()
	e.cancelExec(taskID, agent.AbortTaskDeleted)
	return true
}

func (e *Engine) AbortDelete(taskID string, keepPaused bool) {
	e.deleteMu.Lock()
	if !e.IsDeleting(taskID) {
		e.deleteMu.Unlock()
		return
	}
	e.deleting.Delete(taskID)
	if !keepPaused {
		e.paused.Delete(taskID)
	}
	e.deleteMu.Unlock()
	if !keepPaused && e.m != nil {
		if t, ok := e.m.Task(taskID); ok {
			t.Notify()
		}
	}
}

func (e *Engine) IsDeleting(taskID string) bool {
	_, ok := e.deleting.Load(taskID)
	return ok
}

// registerTaskRoutines reserves count goroutines in the task runtime. Callers
// hold deleteMu for reading so StopTask cannot race WaitGroup.Add with Wait.
func (e *Engine) registerTaskRoutines(parent context.Context, taskID string, count int) *taskRuntime {
	e.runtimeMu.Lock()
	defer e.runtimeMu.Unlock()
	rt := e.runtimes[taskID]
	if rt == nil {
		ctx, cancel := context.WithCancel(parent)
		rt = &taskRuntime{ctx: ctx, cancel: cancel, engine: e, taskID: taskID}
		e.runtimes[taskID] = rt
	}
	rt.wg.Add(count)
	return rt
}

// runTaskRoutine starts one long-lived per-task goroutine (planner, worker pool
// member, or deadline coordinator) under the task runtime's WaitGroup.
//
// R101: this is the top-level panic barrier for the task loops. The planner and
// worker goroutines are started HERE, so nothing above them on their stack can
// recover: an unrecovered panic in any goroutine is process-fatal in Go, which
// would kill the whole artex process — every other task with it. guardPanic
// (agent/assembly.go) only wraps CoreTool.Call, so it cannot see the rest of what
// a loop touches (host emit/record callbacks, activity writes, planner/worker
// construction, the harness's own tool-scheduling and compactor callbacks).
//
// Blast radius is deliberately one task, not the process:
//   - the panic value and FULL stack are logged (debug.Stack preserves the frames
//     from the panic site, so the logic error stays diagnosable);
//   - the affected task is moved to a terminal `failed` status, which is the
//     truthful outcome: its exploration state is no longer trustworthy because the
//     goroutine died mid-write. Other tasks keep running untouched;
//   - a visible activity row records what happened, so the UI/trace shows a
//     diagnosis instead of a task that silently stopped advancing.
//
// No panic loop: the goroutine exits here (its loop is gone) and the task is
// terminal, so the poisoned input is never fed back into the same code path. Run's
// `started` flag keeps the loops from being restarted for a terminal task.
func runTaskRoutine(rt *taskRuntime, fn func(context.Context)) {
	go func() {
		defer rt.wg.Done()
		defer func() {
			if r := recover(); r != nil {
				log.Printf("[engine] task %s 顶层 goroutine panic（本任务已判定失败，其它任务不受影响）: %v\n%s",
					rt.taskID, r, debug.Stack())
				// This is the last line of defence, so it must not itself be able to
				// kill the process: the reporting path writes to the DB, publishes to
				// SSE and calls host hooks, any of which could be the very thing that
				// is broken. A panic raised here would be an unrecovered panic in a
				// self-started goroutine — exactly what this whole barrier exists to
				// prevent. Contain it and say so, loudly.
				func() {
					defer func() {
						if r2 := recover(); r2 != nil {
							log.Printf("[engine] task %s panic 处理路径自身又 panic（已忽略，进程不受影响）: %v\n%s",
								rt.taskID, r2, debug.Stack())
						}
					}()
					if rt.engine != nil {
						rt.engine.failTaskAfterPanic(rt.taskID, r)
					}
				}()
			}
		}()
		fn(rt.ctx)
	}()
}

// failTaskAfterPanic settles a task whose top-level goroutine panicked. Kept
// separate from the recovery itself so the recovery stays minimal (a panic inside
// the deferred func would escape the last line of defence).
//
// Ordering matters: cancel the task's exec context FIRST so any in-flight planner/
// worker run stops writing, then write the terminal status, then record the
// activity. SetTaskStatusGuarded only wins when the task is not already terminal,
// so a task that legitimately finished (or was deleted) is not overwritten.
//
// R103 §7-③ narrowed the terminal write's single-attempt hole: a failed
// SetTaskStatusGuarded was only logged, yet the cause of the panic is often the very
// DB fault that makes the write fail — and there is no second chance afterwards
// (the loop is gone, Run only Notifies while `started` stays set, and only StopTask
// clears it), so the task read "running" until the process was restarted. The write
// is a single-row idempotent UPDATE, and the goroutine that panicked is already
// gone, so bounded in-place retries are safe: they cannot re-feed the poisoned
// input (no panic loop) and cannot double-apply a terminal status (the guard clause
// rejects a second write). A permanently broken DB still leaves the task un-settled,
// which is reported below and in the activity row rather than being silent.
func (e *Engine) failTaskAfterPanic(taskID string, r any) {
	e.cancelExec(taskID, agent.Causef("loop_panic", "任务循环内部错误(panic)",
		"任务 %s 的 planner/worker 循环因未捕获的 panic 而退出（%v）；该任务的探索状态已不可信，已判定为 failed。其它任务不受影响", taskID, r))
	if e.m == nil {
		return
	}
	const attempts = 3
	var won bool
	var err error
	for attempt := 1; attempt <= attempts; attempt++ {
		won, err = e.setTerminalStatusGuarded(taskID, "failed")
		if err == nil {
			if !won && attempt == 1 {
				// Already terminal (finished/deleted/failed concurrently) — nothing
				// to overwrite, but the panic still belongs in the log (done above).
				return
			}
			break
		}
		log.Printf("[engine] task %s panic 后落 failed 失败 (第 %d/%d 次): %v", taskID, attempt, attempts, err)
		if attempt < attempts {
			time.Sleep(time.Duration(attempt) * 50 * time.Millisecond)
		}
	}
	t, ok := e.m.Task(taskID)
	if !ok || t == nil {
		return
	}
	summary := "任务因内部错误(panic)终止，已标记为失败；完整调用栈见后端日志"
	detail := fmt.Sprintf("planner/worker 循环抛出未捕获的 panic：`%v`\n\n"+
		"该任务的探索状态可能停在写入中间，已判定为 failed 而非继续推进。\n"+
		"完整 goroutine 调用栈已写入后端日志（`[engine] task %s 顶层 goroutine panic`）。", r, taskID)
	switch {
	case err != nil:
		// The status write failed on every attempt: say exactly what that means
		// instead of leaving a task that looks alive but has no loop left.
		summary = "任务因内部错误(panic)终止，但写入 failed 状态同样失败（数据库故障？）"
		detail = fmt.Sprintf("循环抛出未捕获的 panic：`%v`\n\n"+
			"落 failed 已重试 %d 次仍失败：`%v`\n\n"+
			"该任务的循环已经退出、不会自行恢复，但状态可能仍显示 running。"+
			"请在数据库恢复后重跑或删除该任务（删除/归档会走 StopTask 并回收其循环状态），必要时重启后端进程。", r, attempts, err)
	case !won:
		// A later attempt found the task already terminal: either a concurrent
		// writer legitimately won, or our first write committed while its response
		// was lost. Both mean "do not touch the status", so only the log states the
		// panic — the activity row must not claim a failed status that is not there.
		return
	}
	e.emitActivity(t, db.Activity{Worker: "system", Kind: "text", IsError: true,
		Summary: summary, Detail: detail})
}

// recoverTaskPanic is the R103 §7-① top-level barrier for task-owned goroutines that
// are spawned directly with `go func()` instead of through runTaskRoutine — today the
// bootstrap goal-decomposition goroutine (goals.go) and any future site.
//
// Those goroutines run on the same host callbacks as the planner/worker loops
// (emitActivity/SSE fan-out, task-owned DB writes, LLM goal decomposition), so an
// unrecovered panic there was still a process-fatal error: the whole backend died
// with every other task — the exact blast radius F151 removed for the loops. The
// recovery deliberately reuses failTaskAfterPanic (task-level policy: full stack in
// the log, terminal `failed`, visible diagnosis row) rather than inventing a second
// policy, and mirrors its self-guard so a panic raised by the reporting path itself
// cannot escape either.
//
// Attribution is unambiguous at both call sites: the goroutine is started for one
// concrete task and the task is its only owner (startTaskEngine's parameter).
//
// Use as `defer e.recoverTaskPanic(taskID, "where")` — recover() only works when
// called directly by the deferred function.
func (e *Engine) recoverTaskPanic(taskID, where string) {
	r := recover()
	if r == nil {
		return
	}
	log.Printf("[engine] task %s %s goroutine panic（已兜底，进程与其它任务不受影响）: %v\n%s",
		taskID, where, r, debug.Stack())
	if e == nil {
		return
	}
	func() {
		defer func() {
			if r2 := recover(); r2 != nil {
				log.Printf("[engine] task %s panic 处理路径自身又 panic（已忽略，进程不受影响）: %v\n%s",
					taskID, r2, debug.Stack())
			}
		}()
		e.failTaskAfterPanic(taskID, r)
	}()
}

// StopTask permanently stops every long-lived goroutine and removes all Engine
// state for a successfully deleted task. The delete barrier remains installed
// until cleanup finishes, so no new task operation can race the teardown.
func (e *Engine) StopTask(taskID string) {
	e.deleteMu.Lock()
	e.deleting.Store(taskID, true)
	e.deleteMu.Unlock()

	e.cancelExec(taskID, agent.AbortTaskDeleted)
	e.runtimeMu.Lock()
	rt := e.runtimes[taskID]
	if rt != nil {
		rt.cancel()
	}
	e.runtimeMu.Unlock()
	if rt != nil {
		rt.wg.Wait()
	}

	e.execMu.Lock()
	if cancel := e.execCancel[taskID]; cancel != nil {
		cancel(agent.AbortTaskDeleted)
	}
	delete(e.execCancel, taskID)
	delete(e.execCtx, taskID)
	e.execMu.Unlock()

	e.runtimeMu.Lock()
	if e.runtimes[taskID] == rt {
		delete(e.runtimes, taskID)
	}
	e.runtimeMu.Unlock()

	e.started.Delete(taskID)
	e.lastAct.Delete(taskID)
	e.modelErrBudget.Delete(taskID)
	e.upstreamUntil.Delete(taskID)
	e.upstreamStreak.Delete(taskID)
	e.llmCalls.Delete(taskID)
	e.paused.Delete(taskID)
	e.dropCnt.Delete(taskID)
	e.plannerRound.Delete(taskID)
	e.settling.Delete(taskID)
	e.deadline.Delete(taskID)
	e.stamped.Delete(taskID)
	e.inflight.Delete(taskID)
	e.coordStarted.Delete(taskID)
	// F168: noLLMWarned is task-scoped (a "warn once per task" latch), so it must
	// be released with the rest of the task's keys. R116 only wired it into the
	// terminal-status reclaim, which never runs on the delete/archive path — a task
	// that latched the warning while running and was then deleted kept its key for
	// the life of the process. Both lifecycle exits now release it.
	e.noLLMWarned.Delete(taskID)
	// F168: e.work / e.steerBox are keyed by INTENT id, so they cannot be cleared
	// by the taskID list above. A work that panicked never reached detachWork and
	// would hold its entry forever; a steer_work message queued for a work that
	// never drained would leak on the same path. Drop them by owner instead.
	e.forgetTaskWork(taskID)
	e.deleteMu.Lock()
	e.deleting.Delete(taskID)
	e.deleteMu.Unlock()
}

// cancelExec cancels a task's current per-task exec context (any in-flight
// planner.Plan / worker.Execute), if present. Shared by Pause and the settle
// sequence's hard-drain backstop.
func (e *Engine) cancelExec(taskID string, cause error) {
	e.execMu.Lock()
	if cancel := e.execCancel[taskID]; cancel != nil {
		cancel(cause)
	}
	e.execMu.Unlock()
}

// Resume un-pauses a task and nudges a fresh planning round. The next exec under
// it gets a fresh (uncancelled) context.
func (e *Engine) Resume(t *Task) {
	// BeginDelete owns the pause barrier once deletion starts. A concurrent
	// resume must never clear it and let a planner/worker re-enter while cleanup
	// is waiting for task operations to drain.
	if t == nil {
		return
	}
	e.deleteMu.RLock()
	defer e.deleteMu.RUnlock()
	if e.IsDeleting(t.ID) {
		return
	}
	e.paused.Delete(t.ID)
	t.Notify()
}

// execContextFor returns a live per-task context derived from parent, recreating
// it if a prior pause cancelled it.
func (e *Engine) execContextFor(parent context.Context, taskID string) context.Context {
	e.execMu.Lock()
	defer e.execMu.Unlock()
	if e.IsPaused(taskID) {
		// never hand out a live context while paused (guards the claim→Execute race)
		c, cancel := context.WithCancelCause(parent)
		cancel(agent.AbortPausedRaceGuard)
		return c
	}
	if c := e.execCtx[taskID]; c != nil && c.Err() == nil {
		return c
	}
	c, cancel := context.WithCancelCause(parent)
	e.execCtx[taskID] = c
	e.execCancel[taskID] = cancel
	return c
}

// IsPaused reports whether a task is user-paused.
func (e *Engine) IsPaused(taskID string) bool {
	v, ok := e.paused.Load(taskID)
	return ok && v.(bool)
}

// Started reports whether the engine loops are running for a task.
func (e *Engine) Started(taskID string) bool {
	_, ok := e.started.Load(taskID)
	return ok
}

// LastActivity returns the unix time of the last planner/worker activity for a
// task (0 if none yet).
func (e *Engine) LastActivity(taskID string) int64 {
	if v, ok := e.lastAct.Load(taskID); ok {
		return v.(int64)
	}
	return 0
}

// BeginLLMCall/EndLLMCall track actual provider calls separately from the
// scheduler's task-operation counter. A task can have live loops while all of
// them are waiting for a trigger; that state must remain idle in the UI.
func (e *Engine) BeginLLMCall(taskID string) {
	v, _ := e.llmCalls.LoadOrStore(taskID, new(int64))
	atomic.AddInt64(v.(*int64), 1)
}

func (e *Engine) EndLLMCall(taskID string) {
	if v, ok := e.llmCalls.Load(taskID); ok {
		p := v.(*int64)
		if atomic.AddInt64(p, -1) <= 0 {
			atomic.StoreInt64(p, 0)
		}
	}
}

func (e *Engine) ActiveLLMCalls(taskID string) int64 {
	if v, ok := e.llmCalls.Load(taskID); ok {
		return atomic.LoadInt64(v.(*int64))
	}
	return 0
}

func (e *Engine) touch(taskID string) { e.lastAct.Store(taskID, time.Now().Unix()) }

// =====================================================================
// F276 · 上游持续失败 ⇒ 退避（缺陷②的控制面）
// =====================================================================

// upstreamBackoff 是退避时长。取心跳间隔量级：足够让一个 5xx/限流窗口过去
// （R327 实测同一 provider 在 1~46s 内、中位数 7s 恢复正常，但 R342 的 503
// 风暴持续了数小时），又短到不会把一个只是抖了一下的任务晾太久。被 model_error
// 反复触发的任务会一级级抬到上限，这是唯一「按次数退避」的地方 —— 每次退避
// 之前都要求窗口内成功率再次跌破阈值，所以它不是无限重试，而是逐步放弃。
const (
	upstreamBackoffFirst = 2 * time.Minute
	upstreamBackoffMax   = 20 * time.Minute
)

// upstreamBackoffFor 计算下一次退避时长。streak 是该任务连续进入退避的次数。
func upstreamBackoffFor(streak int) time.Duration {
	d := upstreamBackoffFirst
	for i := 1; i < streak && d < upstreamBackoffMax; i++ {
		d *= 2
	}
	if d > upstreamBackoffMax {
		d = upstreamBackoffMax
	}
	return d
}

// inUpstreamBackoff 报告该任务此刻是否处于「上游持续失败」的退避窗口内。
// worker 领取前查询：退避期间不领新意图，任务状态仍是 running（它不是失败，
// 只是暂停消耗），planner 心跳照常，因此上游恢复后任务会自己继续。
func (e *Engine) inUpstreamBackoff(taskID string) (bool, time.Duration) {
	if e == nil || !modelErrorBudgetEnabled() {
		return false, 0
	}
	v, ok := e.upstreamUntil.Load(taskID)
	if !ok {
		return false, 0
	}
	until, _ := v.(int64)
	rem := time.Until(time.Unix(until, 0))
	if rem <= 0 {
		e.upstreamUntil.Delete(taskID)
		return false, 0
	}
	return true, rem
}

// noteUpstreamBackoff 在失败预算耗尽后装一次退避窗口，并把 streak 抬一级。
// 与 stall 门禁不同，这里**会**记录一条 activity —— 任务看上去还在 running
// 却不再领活，运维必须在 trace 里看得到原因，否则就退回 R342 那种「活但不产出
// 且没人知道为什么」。
func (e *Engine) noteUpstreamBackoff(t *Task) {
	if e == nil || t == nil {
		return
	}
	v, _ := e.upstreamStreak.LoadOrStore(t.ID, new(int64))
	p := v.(*int64)
	streak := int(atomic.AddInt64(p, 1))
	d := upstreamBackoffFor(streak)
	e.upstreamUntil.Store(t.ID, time.Now().Add(d).Unix())
	e.modelErrorBudgetFor(t.ID).reset()
	log.Printf("[watchdog] task %s 进入上游退避 %v（连续第 %d 次）；到点自动恢复领取", t.ID, d, streak)
	e.emitActivity(t, db.Activity{Worker: "system", Kind: "text",
		Summary: "上游持续失败，任务短暂退避",
		Detail: fmt.Sprintf("近 %v 内已完成意图的 model_error 比例超过阈值，判定为上游持续故障而非瞬时抖动。\n"+
			"已退避 %v（连续第 %d 次，上限 %v），期间不再领取新意图以免空转烧钱；"+
			"任务状态保持 running，退避到期自动恢复。若上游长时间不恢复，请在 LLM 配置中切换 provider 或降低并发。",
			modelErrorWindow, d, streak, upstreamBackoffMax)})
}

// clearUpstreamBackoff 复位退避状态（任务被人工恢复/重新准入时调用）。
func (e *Engine) clearUpstreamBackoff(taskID string) {
	if e == nil {
		return
	}
	e.upstreamUntil.Delete(taskID)
	e.upstreamStreak.Delete(taskID)
	e.modelErrBudget.Delete(taskID)
}

func NewEngine(m *Manager) *Engine {
	// stallEveryN is the INFO cadence for a HEALTHY trend; the WARN fires regardless
	// of it (see stall.Gate.report), so a stall is reported on the very next completion
	// after the sample floor rather than waiting for a round number.
	const stallEveryN = 25
	// F250 (R296): the gate judges silence against a MEASURED distribution, not the
	// hardcoded 4.17 rate R296 falsified. Attaching the pool here is the only wiring
	// it needs: the measurement runs once in the background at startup and then at
	// most hourly, so engine construction never blocks on a DB round trip and no
	// per-intent query is added to the hot path. A nil pool (tests, no DB) leaves the
	// gate on its fallback baseline, flagged as unmeasured in every log line.
	if m != nil && m.PG() != nil {
		stall.AttachSource(m.PG().DB)
	}
	return &Engine{m: m, debounce: 800 * time.Millisecond, bc: NewBroadcaster(),
		execCancel: map[string]context.CancelCauseFunc{}, execCtx: map[string]context.Context{},
		work: map[int64]*workExecution{}, steerBox: map[int64][]string{},
		runtimes:  map[string]*taskRuntime{},
		stallGate: stall.New(stallEveryN, log.Printf)}
}

// registerWork records the cancel for the work currently running intentID.
//
// F168: taskID is carried inside the handle so a task-scoped teardown (StopTask)
// can find and release this entry — the map is keyed by intent id, so nothing else
// in the engine can go from a task to its unfinished works.
func (e *Engine) registerWork(taskID string, intentID int64, cancel context.CancelCauseFunc) {
	e.workMu.Lock()
	e.work[intentID] = &workExecution{cancel: cancel, done: make(chan error, 1), taskID: taskID}
	e.workMu.Unlock()
}

// forgetWork releases the control handle for one intent exactly once.
//
// F168: detachWork used to be the ONLY delete site for e.work, and runIntent calls
// it as a plain statement — not a defer — so any panic on the worker path skipped
// both it and its abort classification. runIntent is now deferred through here, which
// both closes that leak (the entry is released even when the run panics) and keeps
// the previous "no control was requested" semantics via an empty action.
func (e *Engine) forgetWork(intentID int64) {
	e.workMu.Lock()
	if _, ok := e.work[intentID]; ok {
		delete(e.work, intentID)
	}
	e.workMu.Unlock()
	e.steerMu.Lock()
	delete(e.steerBox, intentID) // drop any undelivered steering for a finished (or abandoned) work
	e.steerMu.Unlock()
}

// forgetTaskWork releases every work handle (and its queued steering) owned by one
// task, for the teardown paths where the worker itself never got to detach: a panic
// that killed its loop, or a watcher that gave up waiting. Keyed by intent id, so it
// scans e.work; both maps only ever hold LIVE works, so this is bounded by the number
// of concurrently running intents of that one task.
//
// The two maps are always locked separately (never nested), and a steerBox entry can
// only exist for an intent that has a live work entry — SteerWork refuses when there
// is none, and detachWork drops it on completion. So the intents collected under
// workMu are exactly the steer keys to drop; no cross-lock read is needed, and no
// other task's queued message can be touched.
func (e *Engine) forgetTaskWork(taskID string) {
	var owned []int64
	e.workMu.Lock()
	for intentID, run := range e.work {
		if run != nil && run.taskID == taskID {
			delete(e.work, intentID)
			owned = append(owned, intentID)
		}
	}
	e.workMu.Unlock()
	if len(owned) == 0 {
		return
	}
	e.steerMu.Lock()
	for _, intentID := range owned {
		delete(e.steerBox, intentID)
	}
	e.steerMu.Unlock()
}

// detachWork removes the live control handle once Execute has returned. complete
// must be called after the final intent state write so a waiting cancel handler can
// safely delete the worker's blackboard output without racing a late write.
func (e *Engine) detachWork(intentID int64) (action string, complete func(error)) {
	e.workMu.Lock()
	run := e.work[intentID]
	if run != nil {
		delete(e.work, intentID)
		action = run.action
		run.cancel(agent.AbortWorkFinished) // release resources (no-op if already cancelled)
	}
	e.workMu.Unlock()
	// F168: drop the handle here as well as from the deferred forgetWork on the
	// worker goroutine. KillWork/ControlWork/SteerWork read a non-nil e.work as
	// "this intent has a live work", so the entry must go as soon as Execute has
	// returned; releasing it from the defer alone would leave a window where a
	// finished work still looks steerable. Both sites are idempotent (delete of an
	// absent key is a no-op), so whichever runs first wins.
	e.forgetWork(intentID)
	if run == nil {
		return action, func(error) {}
	}
	return action, func(err error) { run.done <- err }
}

// ControlWork requests a user-visible pause or cancellation and waits until the
// worker has fully stopped writing. Cancellation cleanup is performed by the API
// handler after this returns; pause state is committed by runWorkerStep itself.
func (e *Engine) ControlWork(ctx context.Context, intentID int64, action string) error {
	if action != "pause" && action != "cancel" {
		return fmt.Errorf("unsupported work action %q", action)
	}
	if ctx == nil {
		ctx = context.Background()
	}
	e.workMu.Lock()
	run := e.work[intentID]
	if run == nil {
		e.workMu.Unlock()
		return fmt.Errorf("%w: 意图 %d 当前没有运行中的 work（可能已结束或未被领取）", errWorkControlConflict, intentID)
	}
	if run.action != "" {
		e.workMu.Unlock()
		return fmt.Errorf("%w: 意图 %d 正在执行 %s 操作", errWorkControlConflict, intentID, run.action)
	}
	run.action = action
	done := run.done
	cause := error(agent.AbortWorkPausedByUser)
	if action == "cancel" {
		cause = agent.AbortWorkCancelledByUser
	}
	run.cancel(cause)
	e.workMu.Unlock()

	timer := time.NewTimer(workControlWaitTimeout)
	defer timer.Stop()
	select {
	case err := <-done:
		return err
	case <-ctx.Done():
		e.releaseWorkControl(intentID, run, action)
		return fmt.Errorf("等待意图 %d %s 收尾: %w", intentID, action, ctx.Err())
	case <-timer.C:
		e.releaseWorkControl(intentID, run, action)
		return fmt.Errorf("等待意图 %d %s 收尾: %w", intentID, action, context.DeadlineExceeded)
	}
}

// releaseWorkControl drops only this caller's reservation after its wait is
// cancelled. The work context stays cancelled; runWorkerStep recognizes the
// named cancellation cause and settles the intent into the recoverable paused
// state even if the HTTP caller has gone away.
func (e *Engine) releaseWorkControl(intentID int64, run *workExecution, action string) {
	e.workMu.Lock()
	if current := e.work[intentID]; current == run && current.action == action {
		current.action = ""
	}
	e.workMu.Unlock()
}

// runBudgetLabel renders a worker's configured wall-clock budget for the settlement
// reason string ("1200s" / "unlimited"). A nil worker or a zero budget is
// "unlimited" — the same meaning SetRunTimeout documents.
func runBudgetLabel(w *agent.Worker) string {
	if w == nil || w.RunTimeout() <= 0 {
		return "unlimited"
	}
	return fmt.Sprintf("%ds", int(w.RunTimeout().Seconds()))
}

func transitionIntentState(store *db.ExplorationStore, intentID int64, expected, state string) error {
	changed, err := store.CompareAndSetIntentState(intentID, expected, state)
	if err != nil {
		return err
	}
	if !changed {
		return fmt.Errorf("%w: 意图 %d 不再是 %s 状态", db.ErrIntentStateConflict, intentID, expected)
	}
	return nil
}

// settleIntentStateWithReason is the reason-carrying variant of transitionIntentState.
// It is the ONLY way an intent should enter exhausted/blocked/done from the worker
// path: the plain CAS nulls blocked_reason, so any terminal write that goes through
// it lands with a NULL cause (R353: 6338/6338 exhausted rows had NULL delete_reason,
// forcing operators to grep stderr for a reason the row should have carried).
//
// Falls back to the plain CAS when the settle write fails or is refused (the row is
// no longer in `expected`): an intent wedged in 'running' never returns to the
// frontier and never frees its slot, which is strictly worse than losing one reason.
func settleIntentStateWithReason(store *db.ExplorationStore, intentID int64, expected, state, reason string) error {
	settled, err := store.SettleIntentState(intentID, expected, state, reason)
	if err == nil && settled {
		return nil
	}
	if err == nil {
		// Row was not in `expected` — someone else已经收尾. Report the conflict instead
		// of silently overwriting their verdict.
		return fmt.Errorf("%w: 意图 %d 不再是 %s 状态", db.ErrIntentStateConflict, intentID, expected)
	}
	fallback := transitionIntentState(store, intentID, expected, state)
	if fallback == nil {
		log.Printf("[worker] 意图 #%d 终态 %s 的 reason 落库失败(已回退为无 reason): %v", intentID, state, err)
		return nil
	}
	return err
}

// SteerWork queues a mid-run course-correction for the work running intentID (the
// planner's steer_work tool). The worker delivers it before its next tool call and
// re-plans — no kill. Errors if no work is currently running that intent.
func (e *Engine) SteerWork(intentID int64, msg string) error {
	if strings.TrimSpace(msg) == "" {
		return fmt.Errorf("纠偏消息不能为空")
	}
	e.workMu.Lock()
	running := e.work[intentID] != nil
	e.workMu.Unlock()
	if !running {
		return fmt.Errorf("意图 %d 当前没有运行中的 work（可能已结束或未被领取）", intentID)
	}
	e.steerMu.Lock()
	e.steerBox[intentID] = append(e.steerBox[intentID], msg)
	e.steerMu.Unlock()
	return nil
}

// drainSteer pops the oldest queued steering message for intentID (FIFO), if any.
func (e *Engine) drainSteer(intentID int64) (string, bool) {
	e.steerMu.Lock()
	defer e.steerMu.Unlock()
	q := e.steerBox[intentID]
	if len(q) == 0 {
		return "", false
	}
	msg := q[0]
	if len(q) == 1 {
		delete(e.steerBox, intentID)
	} else {
		e.steerBox[intentID] = q[1:]
	}
	return msg, true
}

// steerHooks wraps the guard's hook runner so the planner can steer a running work:
// before each tool call it drains a queued course-correction (if any) and blocks the
// call, handing the message back to the model — which re-plans its next step instead
// of running the tool. No queued message → the guard behaves exactly as before.
// 它同时负责「空转回合」的续跑，见 Stop。
type steerHooks struct {
	inner harness.HookRunner
	drain func() (string, bool)
	// nudges 是本条意图已注入的空转续跑次数，上限 limit。指针:harness 持有的是
	// steerHooks 的值拷贝，计数必须共享同一份。
	nudges *atomic.Int64
	// limit 是空转续跑的次数上限，由 Engine.emptyTurnNudgeLimit() 从「空响应重试
	// 次数」解析而来。<=0 = 不介入(用户显式关掉了这层)。
	limit int
	// label 形如 "worker-1 · #42"，只用于日志。
	label string
}

// 空转回合(只有思考、既无正文也无工具调用)续跑次数的默认值，与 SDK 空响应重试的
// 内置默认(norma/llm/openai.go 的 emptyResponseRetries)保持一致——两层共用同一个
// 旋钮，不配置时的行为也该对齐。解析见 Engine.emptyTurnNudgeLimit。
//
// 注意这个数是「一条意图的总量」，不是「连续几次」:harness 自身的 stopHookActive
// 已经限死了连续空转只推一次——推完那一轮若还是空转，Stop 钩子不会再被调到，run 直接
// 收场;只有真正发生过一次工具回合，配额才刷新(norma/harness/query.go:534)。所以这个
// 闸挡的是「工具 → 空转 → 推 → 工具 → 空转」这种病态循环，别让它把意图预算耗光。
const defaultEmptyTurnNudges = 2

// emptyTurnNudge 是空转回合注入的续跑指令。
//
// 这种回合在 harness 眼里是一次自然结束(stop_reason=end_turn 且无 tool_use)，五层
// LLM 重试一层都不适用——它不是错误，是模型「想完了但没动手」。SDK 的空响应重试也
// 够不着:它以「有没有 yield 过事件」判空，而思考增量本身就是事件(norma/llm/openai.go
// 的 SEThinkingDelta)，所以 thinking-only 不算空。何况那层是原样重发整个 prompt，
// 对这种由上下文形状决定的空转，重发只会让模型再想一遍。这里换成追加一条指令，让它
// 带着已经产出的思考继续，输入变了才有理由给出不同的行为。
const emptyTurnNudge = "【空转提醒】你上一轮只输出了思考过程，既没有给出正文回复，也没有调用任何工具，" +
	"这一轮等于没有产出。请直接执行你刚才想好的下一步：要么调用工具，要么给出结论文字。不要重复思考。"

// isThinkingOnlyTurn reports whether the latest assistant turn produced neither
// text nor a tool call — i.e. the model spent the whole round thinking.
func isThinkingOnlyTurn(messages []llm.Message) bool {
	for i := len(messages) - 1; i >= 0; i-- {
		m := messages[i]
		if m.Role != llm.RoleAssistant {
			continue
		}
		return strings.TrimSpace(m.Text()) == "" && len(m.ToolUses()) == 0
	}
	return false
}

func (h steerHooks) PreToolUse(ctx context.Context, name string, input []byte) (bool, string, []byte) {
	if msg, ok := h.drain(); ok {
		return true, "【规划者实时纠偏】" + msg +
			"\n（这是规划者对本意图的即时指令；本次工具调用未执行，请据此调整下一步。若与你当前打算冲突，以此为准。）", nil
	}
	if h.inner != nil {
		return h.inner.PreToolUse(ctx, name, input)
	}
	return false, "", nil
}

func (h steerHooks) PostToolUse(ctx context.Context, name string, input, result []byte, isErr bool) {
	if h.inner != nil {
		h.inner.PostToolUse(ctx, name, input, result, isErr)
	}
}

// Stop 在 guard 原有语义之上补一层「空转回合」续跑:模型只输出了思考、既没给正文
// 也没调工具时，harness 会把它当成自然结束并以空 summary 收场(query.go 的
// ReasonCompleted + asst.Text())，一条本来还没做完的意图就这样断在半路。此时注入
// 一条续跑指令，让模型带着已有思考接着走。
func (h steerHooks) Stop(ctx context.Context, messages []llm.Message) (bool, []string, string) {
	var (
		prevent  bool
		blocking []string
		msg      string
	)
	if h.inner != nil {
		prevent, blocking, msg = h.inner.Stop(ctx, messages)
	}
	// inner 已经决定硬停、或已经要注入自己的续跑消息 → 尊重它，不再叠加。
	// limit<=0 = 用户把「空响应重试次数」配成了 -1，即显式关掉这层。
	if prevent || len(blocking) > 0 || h.nudges == nil || h.limit <= 0 || !isThinkingOnlyTurn(messages) {
		return prevent, blocking, msg
	}
	n := h.nudges.Add(1)
	if n > int64(h.limit) {
		log.Printf("[work %s] 空转回合(仅思考、无正文无工具)已达续跑上限 %d，放行收场", h.label, h.limit)
		return prevent, blocking, msg
	}
	log.Printf("[work %s] 空转回合(仅思考、无正文无工具)，注入续跑指令 (%d/%d)", h.label, n, h.limit)
	return false, []string{emptyTurnNudge}, ""
}

// KillWork cancels the in-flight work running intentID (planner's kill_work tool).
// The work's agent-core session honors ctx cancellation and aborts promptly.
func (e *Engine) KillWork(intentID int64) error {
	e.workMu.Lock()
	run := e.work[intentID]
	e.workMu.Unlock()
	if run == nil {
		return fmt.Errorf("意图 %d 当前没有运行中的 work（可能已结束或未被领取）", intentID)
	}
	run.cancel(agent.AbortKilledByPlanner)
	return nil
}

// Broadcaster exposes the engine's live activity pub/sub (used by the SSE handler).
func (e *Engine) Broadcaster() *Broadcaster { return e.bc }

// emitActivity persists one captured step AND fans it out to live subscribers,
// from a single point so storage and the SSE stream never diverge.
func (e *Engine) emitActivity(t *Task, r db.Activity) db.Activity {
	id, err := e.appendActivity(t, r)
	if err != nil {
		// F281: a connection-level failure was already reported ONCE by the shared
		// db availability guard (it owns the transition line, the 60s summary and the
		// recovery line). Printing the per-record drop line as well re-creates the
		// storm from the other end: during an outage every captured step would add a
		// line whose text is a duplicate of the guard's. So the tally is kept (an
		// operator still sees how many records were affected, via dbDropCount /
		// the recovery tally) but the line is not repeated.
		if errors.Is(err, errActivityConnSuppressed) {
			e.bumpDrop(t.ID)
			e.touch(t.ID)
			return r
		}
		// NO LONGER SILENT: dropping a record breaks command↔result pairing in the
		// trace — a tool_use whose tool_result was lost shows as "执行中" forever, and
		// a lost 'result'/'round' record leaves the session with no summary ("无总结").
		// Everything needed to分析根因 goes into ONE error-level line: reason class,
		// summary preview, running drop count for this task, and — on the FK case — a
		// live probe of WHY the parent exploration is unreachable.
		n := e.bumpDrop(t.ID)
		diag := ""
		// On the FK-parent failure (23503) probe the live DB so the log records WHY the
		// exploration is unreachable (row gone / wrong expID) instead of just that it is.
		if isFKViolation(err) {
			storeID := t.Store.ID()
			if exists, refs, maxID, dErr := e.m.pg.ExplorationDiag(storeID); dErr != nil {
				diag = fmt.Sprintf(" | FK诊断查询失败(store.expID=%d task.ExpID=%d): %v", storeID, t.ExpID, dErr)
			} else {
				diag = fmt.Sprintf(" | FK诊断: store.expID=%d task.ExpID=%d exploration存在=%v 引用它的task数=%d MAX(exploration.id)=%d",
					storeID, t.ExpID, exists, refs, maxID)
			}
		}
		log.Printf("[activity] task %s 丢弃活动记录(该任务累计第 %d 条) worker=%s kind=%s tool=%s tuid=%s reason=%s summary=%q: %v%s",
			t.ID, n, r.Worker, r.Kind, r.Tool, r.ToolUseID, dropReason(err), preview(r.Summary, 80), err, diag)
		e.touch(t.ID)
		return r
	}
	r.ID = id
	if r.CreatedAt.IsZero() {
		r.CreatedAt = time.Now()
	}
	if e.activitySpyForTest != nil {
		e.activitySpyForTest(r)
	}
	e.bc.Publish(t.ID, r)
	e.touch(t.ID)
	return r
}

// appendActivity persists one activity row, retrying briefly on write failure.
// Concurrent planner + worker inserts into the same exploration's activity log
// occasionally fail; a couple of quick retries recover most. Crucially, every
// failure is now LOGGED (it used to be swallowed by an `if err == nil`), so the
// underlying DB error is finally visible for diagnosis.
//
// F281: connection-level failures are handed to the shared db availability guard
// instead of being retried here.
//
// The production measurement (2026-11-20 17:14:37 → 18:14:48, 7619 lines, 7609 of
// them "dial tcp … actively refused") shows what the three fixed sleeps below cost
// when PostgreSQL is simply GONE: each activity insert failed three times in 75ms,
// logged all three lines, and the next step 25ms later started over. A connection
// that is refused is not a transient write conflict — retrying it in-process at
// 25ms granularity cannot succeed, it only manufactures log lines and connections.
//
// So the split is by error CLASS, not by attempt count:
//
//	query-level (constraint/deadlock/…) → unchanged: 3 attempts, 25/50ms, log each.
//	connection-level (PG unreachable)   → one attempt; the guard owns the logging
//	                                      and the backoff, and the record is
//	                                      deferred to the F275 spool when it is on.
//
// This preserves the documented behaviour that made this loop necessary in the
// first place: a *concurrent* insert collision still recovers in a couple of quick
// retries, and its failures are still visible line by line.
func (e *Engine) appendActivity(t *Task, r db.Activity) (int64, error) {
	var id int64
	var err error
	for attempt := 1; attempt <= 3; attempt++ {
		// F291 — the defect this branch exists to prevent: AppendActivity returns
		// (0, nil) when the F275 spool takes the row over, i.e. when PostgreSQL is
		// UNREACHABLE. Reading that nil as "the database is healthy" made every
		// single captured step call NotePGSuccess, which reset down/fails and pinned
		// the backoff window at its 1s floor for as long as the task kept working.
		// Measured on production (R357, 90s of PG downtime, one busy task): 448 log
		// lines, 59 "PostgreSQL 已恢复: 不可用 0s" false recoveries, and the window
		// never reached its 30s cap. The fix is the deferred out-parameter: ONLY a
		// row that actually landed in PostgreSQL counts as a success.
		var deferred error
		if id, deferred, err = t.Store.AppendActivityDeferred(r); err == nil {
			if deferred != nil {
				// Persisted to the local spool, NOT to PostgreSQL. The record is safe
				// (it will be replayed), so this is not a drop — but it is emphatically
				// not a recovery either, so the availability state machine must be left
				// exactly as it is (down, with its failure count intact) and the
				// in-process retries must stop: they cannot succeed while PG is gone.
				return 0, nil
			}
			if attempt > 1 {
				log.Printf("[activity] task %s 写入第 %d 次重试成功 (worker=%s kind=%s tool=%s)",
					t.ID, attempt, r.Worker, r.Kind, r.Tool)
			}
			// F373-SQL-OK: err==nil 且 deferred==nil 是**唯一**可当恢复的三态之一
			// （契约见 db/exploration.go:AppendActivityDeferred 注释）：
			//   deferred==nil, err==nil → 这行 INSERT ... RETURNING id 真的落进了 PG；
			//   deferred!=nil, err==nil → 落进本地 spool ⇒ 上面已 return，绝不能到这里；
			//   err!=nil               → 走失败分支。
			// 所以这行 NotePGSuccess 之所以合法，靠的是**上一个 if 把 spool 接管
			// 那条路挡住了** —— 不是靠 err==nil 本身。任何人删掉那个 deferred 判定，
			// 都会把 F291 原样引回（448 行/90s、59 次误判恢复）。
			db.NotePGSuccess()
			return id, nil
		}
		// The connection is down: in-process retries are guaranteed to fail and each
		// one costs a fresh connect attempt. Hand the failure to the shared guard
		// exactly once — it backoffs, it folds the log line, and when the spool is
		// enabled the write has already been deferred to disk by AppendActivity, so
		// dropping the remaining attempts loses nothing.
		if db.IsConnUnavailable(err) {
			if db.NotePGError(err) {
				// Guard logged the transition/summary — do not print a second line.
				// The sentinel tells emitActivity the same thing, so the drop line is
				// not emitted on top of the guard's line either.
				// BOTH wrapped with %w: the sentinel for the "guard already logged"
				// signal, and the ORIGINAL error so its structure survives. Wrapping
				// with %v (text only) would strip *pgconn.ConnectError / net.OpError
				// out of the chain, and every downstream db.IsConnUnavailable(err)
				// would then report "not a connection problem" — the exact
				// misclassification this fix exists to prevent, reintroduced through
				// the error value. Go allows multiple %w since 1.20.
				return 0, fmt.Errorf("%w: %w", errActivityConnSuppressed, err)
			}
			// Guard disabled (ARTEX_DB_BACKOFF=0): fall through to the old behaviour
			// verbatim, so the rollback switch is a true rollback.
		}
		log.Printf("[activity] task %s 写入失败 (第 %d/3 次, worker=%s kind=%s tool=%s expID=%d): %v",
			t.ID, attempt, r.Worker, r.Kind, r.Tool, t.Store.ID(), err)
		time.Sleep(time.Duration(attempt) * 25 * time.Millisecond)
	}
	return 0, err
}

// SetReadiness wires the global "an LLM provider is configured" predicate (read by
// Ready() / the llm_configured indicator). Called once at startup.
func (e *Engine) SetReadiness(fn func() bool) { e.readiness = fn }

// SetAgentResolver installs a per-task planner/worker resolver (wired by the server).
// Called once at startup before any task loop runs, so no lock is needed on reads.
func (e *Engine) SetAgentResolver(fn func(t *Task) (*agent.Planner, *agent.Worker)) {
	e.resolve = fn
	e.resolveAuthoritative = false
}

// SetAuthoritativeAgentResolver installs a resolver whose nil result must not
// fall through to the global provider. Task-level failover chains use this so a
// fully exhausted chain cannot silently bypass its configured boundary.
func (e *Engine) SetAuthoritativeAgentResolver(fn func(t *Task) (*agent.Planner, *agent.Worker)) {
	e.resolve = fn
	e.resolveAuthoritative = true
}

// snapshotFor returns the planner/worker a task should run on, from the task-router
// resolver. nil,nil means the task is deliberately unavailable (e.g. an exhausted
// failover chain); there is no global-pair fallback.
func (e *Engine) snapshotFor(t *Task) (*agent.Planner, *agent.Worker) {
	if e.resolve != nil {
		p, w := e.resolve(t)
		if (p != nil && w != nil) || e.resolveAuthoritative {
			return p, w
		}
	}
	return nil, nil
}

// Ready reports whether a global LLM provider is configured (via the readiness
// predicate wired at startup).
func (e *Engine) Ready() bool {
	return e.readiness != nil && e.readiness()
}

// ReadyFor reports whether a specific task can resolve a planner/worker pair.
// An explicit task profile chain can be runnable even when no global default
// provider is configured, so task status must not rely on Ready alone.
func (e *Engine) ReadyFor(t *Task) bool {
	p, w := e.snapshotFor(t)
	return p != nil && w != nil
}

// barrierParkCause reports why a planner/worker loop must PARK (wait) instead of
// returning, or "" when nothing is holding it back. A delete barrier and a
// task-timeout settle sequence are both *pauses*, not terminal states: each is
// transient — AbortDelete removes the barrier when a delete fails (409 "task still
// has a running agent", archive failure) and the settle sequence ends by writing a
// terminal status (a timeout revival also clears it). Returning on either one
// destroyed the task's loops for the rest of the process's life: Run's `started`
// idempotency flag stays set (only StopTask clears it), so every later Run just
// Notified a channel with no reader. The task then reported running while nothing
// could ever advance it and there was no self-healing path (F107, confirmed by
// F104). Only the task-level context ending is a real exit.
func (e *Engine) barrierParkCause(taskID string) string {
	switch {
	case !e.dbAvailable():
		// F271：PostgreSQL 不可用期间的暂停。它和删除屏障、超时收尾一样是
		// 【暂停】而非终止语义：dbGate 恢复后这里立刻回到 ""，同一个循环继续领活。
		// 绝不能在循环里 return —— 那正是 F107 记录过的"任务静默变砖"，
		// 而 DB 抖动是比删除失败高得多的概率事件。
		return "PostgreSQL 不可用(降级暂停,恢复后自动继续)"
	case e.IsDeleting(taskID):
		return "删除屏障(删除进行中)"
	case e.isSettling(taskID):
		return "任务超时收尾中"
	default:
		return ""
	}
}

// dbAvailable reports whether business writes may proceed right now (F271).
// nil hook = available, so every engine built without a server (tests) keeps the
// pre-F271 behaviour exactly.
func (e *Engine) dbAvailable() bool {
	if e == nil || e.dbAvail == nil {
		return true
	}
	return e.dbAvail()
}

// SetDBAvailability installs the F271 gate. Called once from server.New with the
// dbGate's verdict; the engine owns no separate idea of "is the DB up".
func (e *Engine) SetDBAvailability(fn func() bool) {
	if e == nil {
		return
	}
	e.dbAvail = fn
}

// noteBarrierPark records that a task's loop parked, so "the task stopped advancing"
// finally has a visible cause instead of only a symptom. Callers must pass a per-loop
// `reported` pointer: a parked loop re-checks the barrier about once a second, and the
// flag makes it one line per park episode rather than one per tick.
func (e *Engine) noteBarrierPark(loopName, taskID, cause string, reported *atomic.Bool) {
	if reported.Swap(true) {
		return
	}
	if cause == "" {
		// The barrier that rejected admission can already be gone by the time this line
		// runs (a failed delete aborting right after it rejected). Name that instead of
		// printing an empty cause — the caller only reaches here because something did
		// block admission.
		cause = "屏障刚拒绝准入即被撤销(并发竞态)"
	}
	// Deliberately NOT emitActivity: the delete barrier exists to stop task-owned DB
	// writes (server_mgmt waits for inflight==0 before removing rows/files), and an
	// activity insert is exactly such a write. The standard logger is the right sink —
	// logsink persists it, so it still reaches the UI's log page.
	log.Printf("[engine] %s task %s 暂停推进: %s(泊车等待,不领新活;屏障/收尾结束后自动恢复;若删除已完成该任务会被回收)", loopName, taskID, cause)
}

// Run starts the planner loop + N worker loops for a task. The loops always run
// but no-op until an LLM is configured (so a task created while idle picks up
// automatically once LLM is set from the UI).
func (e *Engine) Run(ctx context.Context, t *Task) {
	workers := e.m.Workers()
	e.deleteMu.RLock()
	if e.IsDeleting(t.ID) {
		e.deleteMu.RUnlock()
		return
	}
	if _, loaded := e.started.LoadOrStore(t.ID, true); loaded {
		e.deleteMu.RUnlock()
		t.Notify() // already running — just nudge a planning round
		return
	}
	rt := e.registerTaskRoutines(ctx, t.ID, 1+workers)
	e.deleteMu.RUnlock()
	e.touch(t.ID)
	// 观测:此前「任务开始推进」没有任何日志 —— 排查「任务卡住不推进」时分不清
	// 引擎到底有没有为它起过 planner/worker 循环(与「起来了但在等 LLM/等意图」
	// 是两种完全不同的故障)。每次任务首次启动一行,不是热路径。
	log.Printf("[engine] task %s 启动: planner + %d 个 worker 循环", t.ID, workers)
	runTaskRoutine(rt, func(loopCtx context.Context) { e.plannerLoop(loopCtx, t) })
	for i := 0; i < workers; i++ {
		name := fmt.Sprintf("work#%d", i+1)
		runTaskRoutine(rt, func(loopCtx context.Context) { e.workerLoop(loopCtx, t, name) })
	}
	e.startDeadlineCoordinator(ctx, t) // 任务级超时定时器(仅 timeout>0;去重)
	// 仅在「完全没有活动意图(open+running)」时才 kick 首轮规划。带种子意图的任务:种子已
	// 是 open,或已被上面刚起的 worker 抢先 claim 成 running——两种都算「有活干」,一律跳过
	// 首轮 planner,worker 直接领种子意图开跑,跑完由 NotifyDone/心跳唤醒 planner。
	// ⚠️ 不能用 Frontier(只数 open):worker 领取(open→running)与本检查存在竞态,会误 kick。
	// 重启自动恢复时也可能只剩 running 意图,同样应跳过。
	if has, _ := t.Store.HasActiveIntent(); !has {
		t.Notify() // kick the first planning round (acted on once LLM is ready)
	}
}

// kickStartupCompaction gives compaction its own entry at task start (F229/R244).
//
// The defect this fixes is a COUPLING, not a bad kick condition. Run() deliberately
// skips its first-round kick when an active intent already exists — that skip is
// itself a fix (commit 4835cb5 "种子意图任务误触发首轮 planner(Frontier 只数 open 与
// worker claim 竞态)"): a seeded task's intent is either still open or was just claimed
// by a worker, so kicking a round would burn a redundant LLM call against work already
// in flight; counting only 'open' would race the claim. What
// was never intended is the CONSEQUENCE: compaction is reachable only through
// Planner.Plan → Compactor.OnPlannerRound, so "no planning round" silently means "no
// compaction". On a restart that claims its whole frontier in the first instant, no
// worker finishes, nothing calls t.Notify(), and the planner sleeps until the 600s
// heartbeat — so compaction has NO ENTRY for ten minutes. R244 measured exactly that
// (04:26:05 start → 04:36:08 first round); b21 escaped only because a task-quota-ttl
// release happened to Notify() at +1s.
//
// So the first-round skip stays, and compaction is decoupled from it instead: this is
// called once per task at planner-loop start, i.e. immediately after Run() starts the
// workers. Safety does not depend on timing: the compactor serialises per task
// (tryStart's running flag) and rate-limits (cooldown), so racing a worker's claim —
// or a planner round that starts concurrently — can only ever produce one compaction,
// and a redundant call is refused rather than duplicated. Do NOT route this through
// Plan(): paying for a planning round is precisely what the skip avoids.
func (e *Engine) kickStartupCompaction(ctx context.Context, t *Task) {
	if t == nil || t.Store == nil {
		return
	}
	planner, _ := e.snapshotFor(t)
	if planner == nil {
		return // no runnable planner (unconfigured/removed LLM) — nothing to compact with
	}
	// 观测:这一行把「启动即尝试压缩」与「规划轮驱动的压缩」区分开。启动时首轮 planner
	// 可能被 HasActiveIntent 跳过(见 Run),日志里若不点明,同样一行 compaction 就分不清来路。
	//
	// ⚠️ F235/R257:这里只能说「尝试」。KickCompaction→OnPlannerRound 后面还有两道门禁:
	// ① needMinor/needMajor(未压缩节点数与活跃 digest 数未达阈值就直接 return,什么都不做);
	// ② tryStart(该 exp 已在压 / 冷却期内 → 拒绝)。原文本「启动即触发压缩」在门禁之前无条件
	// 打印,一旦被拒就成了假话 —— R261 曾据此误判「compaction 已停止」的方向反过来也成立。
	// 真开跑的唯一硬证据是随后那行 `round done`(agent/compaction.go 的 logRound);若本轮被
	// 门禁拒绝,这行之后不会有 round done。故放在 kick 之前、并把语义收窄为「尝试」。
	// (真正后移到 tryStart 成功之后需要 KickCompaction 回传 bool,那是行为改动,本批不做。)
	log.Printf("[compaction] task %s 启动即尝试压缩(不等首轮规划/不等 %v 心跳;是否真开跑由 needMinor/needMajor 与 cooldown 门禁决定,见其后的 round done)", t.ID, plannerHeartbeatInterval(t))
	planner.KickCompaction(ctx, t.Store)
}

// plannerHeartbeatInterval 解析任务的 planner 心跳间隔。db.CreateTask 已归一
// (低于 600 一律抬到 600);这里再兜一次底,防内存态异常值。
func plannerHeartbeatInterval(t *Task) time.Duration {
	sec := t.PlanHeartbeatSeconds
	if sec < db.MinPlanHeartbeatSeconds { // 下限=默认=600(10min)
		sec = db.MinPlanHeartbeatSeconds
	}
	return time.Duration(sec) * time.Second
}

// resetPlannerTimer 安全重臂一个可能已触发的 Timer(标准 Stop→drain→Reset 模式)。
func resetPlannerTimer(timer *time.Timer, d time.Duration) {
	if !timer.Stop() {
		select {
		case <-timer.C:
		default:
		}
	}
	timer.Reset(d)
}

func (e *Engine) plannerLoop(ctx context.Context, t *Task) {
	// F229/R244: kick cold-node compaction AT TASK START, independently of the planner
	// round. See kickStartupCompaction for why the two are otherwise inseparable.
	e.kickStartupCompaction(ctx, t)
	// plannerBarrierParked 去重「因删除屏障跳过规划轮」的日志(屏障态可能连续多轮)。
	var plannerBarrierParked atomic.Bool
	interval := plannerHeartbeatInterval(t)
	// 心跳定时器在 loop 入口臂 = 从任务 start 计时:即使是跳过首轮 planner 的 seed 任务
	// (Run 里 frontier 非空不 kick 首轮)、这里一直阻塞,心跳也会在「任务 start + interval」
	// 触发第一轮规划。之后每次唤醒(边沿/心跳)都重臂 = 距上次任意规划触发的时长。
	heartbeat := time.NewTimer(interval)
	defer heartbeat.Stop()

	// runRound 跑一轮规划(含 debounce 合并 + 各 guard)。src 仅用于日志区分触发来源。
	runRound := func(src string) {
		// debounce: coalesce a burst of changes into one planning round
		timer := time.NewTimer(e.debounce)
	drain:
		for {
			select {
			case <-t.notify:
			case <-timer.C:
				break drain
			}
		}
		planner, _ := e.snapshotFor(t)
		if planner == nil {
			// R116: 只在任务仍可能被推进时才记「无可用 LLM」。终态任务(panic 置 failed、
			// 已 done/超时)的循环之所以还活着，只是为了等 StopTask 收尾(见下面的终态门)，
			// 此时把 LLM 配置清空并不构成「任务卡住」，不该再报这条告警 —— 它描述的是
			// running 任务会停摆。附带收益:它曾以 [planner] 前缀污染 E2E 的 stderr
			// 错误扫描(任务落 failed 后清配置，心跳醒来把 noLLMWarned 置位并告警)。
			if !isTerminalStatus(t.lifecycleSnapshot().Status) {
				// 观测:「任务卡住不推进」最常见的原因之一:任务解析不到可运行的
				// Planner/Worker(未配 LLM / 轮询链耗尽 / 绑定的 profile 被删),而
				// 这里以前是静默 return —— 心跳依旧在响、任务状态仍是 running,日志
				// 里却看不出它其实一轮都没规划过。每任务每进程只报一次(见 noLLMWarned)。
				if _, reported := e.noLLMWarned.LoadOrStore(t.ID, true); !reported {
					log.Printf("[planner] task %s 无可用 LLM(解析不到 Planner/Worker)，规划循环空转;任务不会推进，直到配置恢复", t.ID)
				}
			}
			return // idle until LLM configured
		}
		if e.IsPaused(t.ID) {
			return // user-paused: don't plan
		}
		if cause := e.barrierParkCause(t.ID); cause != "" {
			// 这个 return 只结束【本轮】规划(它在 runRound 闭包里,for{} 还在等下一次
			// 唤醒),所以它本身不会让任务变砖 —— 但它是「任务看起来 running、其实一轮
			// 都不规划」的一个静默来源,和上面 noLLM 分支同一类。泊车日志补上因果。
			// F402 (B-22): 必须检查完整的 barrierParkCause（含 !e.dbAvailable()），
			// 与 workerLoop 对齐；PG 不可用时规划循环立即泊车，避免对着死库空转并烧 LLM。
			e.noteBarrierPark("planner", t.ID, cause, &plannerBarrierParked)
			return
		}
		plannerBarrierParked.Store(false) // 屏障已撤销:下一个泊车连续段重新计一次日志
		// terminal task (goals all met → done, or failed): the run is over. A
		// resume/nudge — e.g. auto-resume of the active task on restart — must NOT
		// re-plan (it would burn an LLM round and re-confirm a settled result).
		if isTerminalStatus(t.lifecycleSnapshot().Status) {
			return
		}
		// 任务级超时收尾中:丢弃普通唤醒——worker 收尾写回、Resume 的 Notify 都不再
		// 触发常规规划轮;终局那一轮由协调器(settleTask)直接驱动,不走这里。
		if e.isSettling(t.ID) {
			return
		}
		// goalless（人工直投）分支：任务已无 open 目标时 planner 不跑——跑了会重判
		// met→cancelExec 杀掉用户经主 agent 直投的意图。是否结束改由 frontier 决定：
		// 还有 open/running 意图 → 保持 running、静默等待；意图已全部跑干 → 落 done。
		// 整段纯 Go、不触发任何 LLM 调用，也不打规划轮 marker。
		if open, err := t.Store.HasOpenGoal(); err == nil && !open {
			t.drainTriggers() // 丢弃累积的 done/finding 触发，避免 goalless 长会话里无界增长
			if active, err := t.Store.HasActiveIntent(); err == nil && !active {
				// frontier 抽干且无在跑意图 → 收尾。用 Guarded 版做 CAS，避免踩到并发的
				// pause/delete/超时收尾的状态转换。
				if won, err := e.m.SetTaskStatusGuarded(t.ID, "done"); err != nil {
					log.Printf("[goalless] task %s 收尾落 done 失败: %v", t.ID, err)
				} else if won {
					e.emitActivity(t, db.Activity{Worker: "system", Kind: "text",
						Summary: "目标已全部达成，直投意图已执行完毕，任务结束"})
				}
			}
			return // goalless 分支永不进入 planner.Plan
		}
		if !e.beginTaskOperation(t.ID) {
			return
		}
		defer e.decInflight(t.ID)
		e.stampFirstRun(t) // 首次真正规划 → 盖 first_run_at + 算 deadline(仅带 timeout 的任务)
		e.touch(t.ID)
		emit := func(r db.Activity) { e.emitActivity(t, r) }
		ectx := e.clockCtx(e.execContextFor(ctx, t.ID), t, false) // cancellable by Pause; 带任务 deadline
		if ectx.Err() != nil || e.IsDeleting(t.ID) {
			return
		}
		log.Printf("[planner] task %s 规划中…(%s 触发)", t.ID, src)
		// round marker: each Plan() is one planner round; emit a boundary so the
		// UI can separate rounds in the transcript (kind='round').
		e.emitActivity(t, db.Activity{Worker: "planner", Kind: "round",
			Summary: fmt.Sprintf("第 %d 轮规划", e.nextPlannerRound(t.ID))})
		// what fired this round (worker done / finding; may be several — debounce
		// coalesces a burst; empty for time/heartbeat wakes).
		triggers := t.drainTriggers()
		taskIDInt, _ := strconv.ParseInt(t.ID, 10, 64)
		e.BeginLLMCall(t.ID)
		met, reason, err := e.runPlannerRound(ectx, planner, taskIDInt, t, triggers, emit)
		switch {
		case err != nil && ectx.Err() == nil:
			log.Printf("[planner] task %s 规划出错: %v", t.ID, err)
		case met:
			log.Printf("[planner] task %s 判定目标达成: %s", t.ID, reason)
			// 所有目标达成 → 持久化任务状态为 done（前端 DTO 会优先展示该终态）。
			if err := e.m.SetTaskStatus(t.ID, "done"); err != nil {
				log.Printf("[planner] task %s 标记完成落库失败: %v", t.ID, err)
			}
			// 任务已判完成 → 立刻取消在跑的 worker：它们手头的意图跑出来也没意义了。
			// 下一轮 worker 循环撞终态门就不再领新意图;被取消的这批走下方"任务已完成"分支
			// 归为 stopped(而非 blocked)。
			e.cancelExec(t.ID, agent.AbortGoalMet)
		default:
			log.Printf("[planner] task %s 规划完成", t.ID)
		}
		e.touch(t.ID)
	}

	for {
		select {
		case <-ctx.Done():
			return
		case <-t.notify:
			runRound("edge") // worker 结束 / finding / kill / resume / seed 首轮
		case <-heartbeat.C:
			// 周期兜底:死锁兜底 + 唤醒去监督飞行中的 worker(steer/kill) + 周期复查。
			runRound("heartbeat")
		}
		// 每次唤醒(边沿或心跳)后重臂心跳:任意规划触发都重算这段静置计时。
		resetPlannerTimer(heartbeat, interval)
	}
}

// runPlannerRound invokes one planner round with the task's LLM-call counter
// balanced on every exit path.
//
// The counter used to be incremented/derived inline around planner.Plan. A panic
// inside the round skipped EndLLMCall, leaving ActiveLLMCalls permanently > 0 for
// the task — which is read as "this task has a live LLM call" by the readiness/
// admission path (server.go's engine_mode/stalled logic and goals.go's
// readyFor checks). Pairing it in a defer makes the counter truthful even on the
// abnormal path; the top-level goroutine guard (runTaskRoutine) then decides the
// task's fate.
func (e *Engine) runPlannerRound(ectx context.Context, planner *agent.Planner, taskIDInt int64, t *Task, triggers []agent.TriggerEvent, emit func(db.Activity)) (bool, string, error) {
	defer e.EndLLMCall(t.ID)
	return planner.Plan(ectx, taskIDInt, e.m.assets, t.Store, t.Goal, triggers, emit)
}

func (e *Engine) workerLoop(ctx context.Context, t *Task, name string) {
	// barrierParked 去重「因删除屏障泊车」的日志:泊车态每 ~1s 复查一次屏障,
	// 不去重会按秒刷屏。一个泊车连续段只报一行(解除屏障后复位)。
	var barrierParked atomic.Bool
	for {
		select {
		case <-ctx.Done():
			return
		default:
		}
		_, worker := e.snapshotFor(t)
		if worker == nil {
			if sleepCtx(ctx, 1500*time.Millisecond) {
				return
			}
			continue
		}
		if e.IsPaused(t.ID) {
			if sleepCtx(ctx, 1000*time.Millisecond) {
				return
			}
			continue // user-paused: don't claim/execute intents
		}
		// 删除屏障与任务超时收尾都是【暂停】语义,不是终止语义:两者都只保证
		// 「不领新活」,而且都可以结束 —— AbortDelete 在删除失败回滚时撤屏障
		// (409「任务仍有运行中的 Agent」、归档失败),settleTask 写完终态、超时复活
		// (ApplyTaskAdmission timeout→running)也会清掉 settling。所以这里绝不能
		// return:那会让整个 worker 池永久消失,而 Run 的 started 幂等标记仍置位
		// (只有 StopTask 才复位),后续任何 Run 都只 Notify 不重启循环 → 任务状态
		// running 却永不推进,且无自愈路径(必须重启进程)。F107 实测确认。
		// 只有任务级 ctx 结束(StopTask / 引擎关停)才是真正的退出条件。
		if cause := e.barrierParkCause(t.ID); cause != "" {
			e.noteBarrierPark("worker "+name, t.ID, cause, &barrierParked)
			if sleepCtx(ctx, 1000*time.Millisecond) {
				return
			}
			continue // 删除屏障/收尾中:泊车等待,不领新意图
		}
		barrierParked.Store(false) // 屏障已撤销:下一个泊车连续段重新计一次日志
		// F276: 上游持续失败期间不领新意图。与上面的删除屏障/终态门不同，这里
		// **不是** return —— 退避有到期时刻，且上游恢复后任务必须自己继续。所以
		// 只是泊车等待，和 paused 分支同样的形状。
		if inBackoff, rem := e.inUpstreamBackoff(t.ID); inBackoff {
			if sleepCtx(ctx, 1000*time.Millisecond) {
				return
			}
			_ = rem
			continue // 上游退避中：不领活，planner 心跳继续跑
		}
		if isTerminalStatus(e.m.TaskStatus(t.ID)) {
			if sleepCtx(ctx, 1000*time.Millisecond) {
				return
			}
			continue // 任务已终态(done/failed/timeout):停止领取遗留意图,别在完成后空跑 frontier
		}
		// 准入与「领取」必须原子:beginTaskOperation 在 deleteMu 读锁下检查屏障,
		// 所以这里不能分成「先 begin、后检查屏障」两步 —— 那样屏障会在两步之间插进来,
		// 让一次领取在删除已经安装屏障之后发生。
		if !e.beginTaskOperation(t.ID) {
			e.noteBarrierPark("worker "+name, t.ID, e.barrierParkCause(t.ID), &barrierParked)
			if sleepCtx(ctx, 500*time.Millisecond) {
				return
			}
			continue // 屏障在准入瞬间装上:泊车等待(与上面同一语义,只是竞态路径)
		}
		claimed := e.runWorkerStepTracked(ctx, t, name, worker)
		if !claimed && sleepCtx(ctx, 800*time.Millisecond) {
			return
		}
	}
}

// runWorkerStepTracked runs one claim+execute step and releases the admission it
// was granted, for EVERY exit path including panic.
//
// decInflight used to be called inline right after runWorkerStep returned. That is
// an honest accounting only while the step returns normally: a panic in
// runWorkerStep skipped it, leaving the task's inflight counter permanently > 0, so
// waitTaskQuiescent never sees 0 and every later delete/archive of the task fails
// with 409 "仍有运行中的 Agent" — the task becomes undeletable on top of whatever
// the panic already broke. Pairing the two in one function makes the counter
// balanced by construction.
func (e *Engine) runWorkerStepTracked(ctx context.Context, t *Task, name string, worker *agent.Worker) bool {
	defer e.decInflight(t.ID)
	return e.runWorkerStep(ctx, t, name, worker)
}

// runWorkerStep claims one intent from the frontier and fully settles it via
// runIntent. Returns false when nothing was claimable. The pool worker loop is its
// only caller.
func (e *Engine) runWorkerStep(ctx context.Context, t *Task, name string, worker *agent.Worker) bool {
	intent := e.claimNext(t, name)
	if intent == nil {
		return false
	}
	log.Printf("[worker %s] task %s 领取意图 #%d", name, t.ID, intent.ID)
	return e.runIntent(ctx, t, name, worker, intent, "", "")
}

// observeStall records one TERMINAL intent outcome for the anti-stall gate
// (F239/R266 建议3). Call it exactly once per intent, at the point its state is
// final — never on a non-terminal path (pause/cancel leave the intent re-claimable,
// so counting them would inflate completed and skew done_pct).
//
// This is observation only: it cannot influence the run, and a nil engine/gate is a
// no-op. done_pct and findings/100 were the two signals that BOTH went quiet during
// R266, so they are accumulated together here rather than in separate call sites.
//
// F245 (R271): taskID is now part of the key. A stall is a property of ONE task
// ("this task completed N intents and produced nothing"), but the gate used to hold a
// single process-wide counter — so one finding from a healthy task reset the whole
// window and masked a stalled task indefinitely under concurrency. The engine knows
// the task here, so it must hand it over.
func (e *Engine) observeStall(taskID, mode, state string, wrote agent.WriteCounts) {
	if e == nil {
		return
	}
	if normalizeTaskModeOrDefault(mode) == db.TaskModeGeneral {
		e.stallGate.ObserveGeneral(taskID, state, wrote.Deliverables+wrote.Facts)
		return
	}
	e.stallGate.Observe(taskID, state, wrote.Findings)
}

// modelErrorBudgetFor returns the per-task failure budget, creating it on first use.
// A nil engine (pure-function tests, alt constructors) is a no-op holder so callers
// never need a nil check of their own.
func (e *Engine) modelErrorBudgetFor(taskID string) *modelErrorBudget {
	if e == nil {
		return &modelErrorBudget{}
	}
	v, _ := e.modelErrBudget.LoadOrStore(taskID, &modelErrorBudget{})
	b, _ := v.(*modelErrorBudget)
	if b == nil {
		b = &modelErrorBudget{}
		e.modelErrBudget.Store(taskID, b)
	}
	return b
}

// observeIntentOutcome feeds one COMPLETED intent into the F276 failure budget and
// reports whether the task has now burned through it.
//
// modelErr is "this run ended in model_error" — the external-jitter terminal reason
// R342 measured at 96.8% of results. It is deliberately NOT "err != nil": a tool
// failure, a max-turns stop or a quota block are ordinary work outcomes, and letting
// them count would make the budget fire on a task that is merely having a hard time
// rather than one whose upstream is broken.
//
// Call it exactly once per intent, at its terminal point, next to observeStall — the
// two gates share the same "completed" caliber on purpose (F245/F250's lesson: a
// per-process counter is masked by a neighbour, so both are keyed per task).
func (e *Engine) observeIntentOutcome(taskID string, modelErr bool) bool {
	if e == nil || !modelErrorBudgetEnabled() {
		return false
	}
	now := time.Now()
	b := e.modelErrorBudgetFor(taskID)
	b.observe(now, modelErr)
	over, ratio, n := b.exhausted(now, modelErrorBudgetRatio())
	if !over {
		return false
	}
	log.Printf("[watchdog] task %s 上游持续失败：近 %v 内 %d 个已完成意图中 %.0f%% 以 model_error 收场（阈值 %.0f%%）→ 进入退避",
		taskID, modelErrorWindow, n, ratio*100, modelErrorBudgetRatio()*100)
	return true
}

// resetModelErrorBudget clears a task's window (called when the task is admitted /
// resumed: the operator or the queue has just changed the conditions the budget was
// measuring, so the old window is no longer evidence about the new state).
func (e *Engine) resetModelErrorBudget(taskID string) {
	if e == nil {
		return
	}
	e.modelErrBudget.Delete(taskID)
}

// runIntent executes and fully settles one already-claimed (state=running) intent.
// Both the pool worker loop (via runWorkerStep) and the human-message handler (via
// runDetachedIntent, a dedicated goroutine outside the worker pool) call it, so the
// execute/retry/state-write logic lives in exactly one place. A non-empty message
// is injected as this turn's input through ExecuteWithMessage; requestID keys the
// transcript marker that dedups re-injection across model_error retries. The caller
// must already hold one task-operation admission for the whole sequence so a delete
// cannot observe quiescence between the LLM return and the final DB writes.
func (e *Engine) runIntent(ctx context.Context, t *Task, name string, worker *agent.Worker, intent *db.Node, requestID, message string) bool {
	hasChatMessage := message != ""
	e.stampFirstRun(t) // 首次真正执行 → 盖 first_run_at + 算 deadline(仅带 timeout 的任务)
	e.touch(t.ID)
	emit := func(r db.Activity) { e.emitActivity(t, r) }
	ectx := e.clockCtx(e.execContextFor(ctx, t.ID), t, false) // cancellable by Pause; 带任务 deadline
	if ectx.Err() != nil || e.IsDeleting(t.ID) {
		if err := transitionIntentState(t.Store, intent.ID, "running", "open"); err != nil {
			log.Printf("[worker %s] task %s 意图 #%d 领取后回退失败: %v", name, t.ID, intent.ID, err)
		}
		return true
	}
	// per-work child context so the planner's kill_work can stop just this work.
	workCtx, workCancel := context.WithCancelCause(ectx)
	e.registerWork(t.ID, intent.ID, workCancel)
	// F168: release the work handle on EVERY exit of this function, not only on the
	// detachWork statement below. A panic anywhere between here and there (host
	// callbacks, activity writes, the agent core) skipped detachWork, and e.work is
	// keyed by intent id so StopTask's taskID list could not reach it either: the
	// entry stayed for the life of the process. The deferred release also keeps the
	// previous classification when the body panics: the handle is gone and the
	// deferred completeWork never runs, so no controller is left waiting.
	defer e.forgetWork(intent.ID)
	// wrap the guard hooks so steer_work can inject a mid-run course-correction
	// for THIS intent (drained before the worker's next tool call).
	iid := intent.ID
	taskEmit := func(a db.Activity) {
		nid := iid
		a.NodeID, a.Worker = &nid, name
		emit(a)
	}
	label := fmt.Sprintf("%s · #%d", name, iid)
	workCtx = intercept.WithTaskContext(workCtx, t.ID, label, taskEmit)
	// nudges 有意建在 model_error 重跑循环之外:空转续跑的上限是「这条意图」的总量，
	// 重跑一轮不该把额度清零重来。
	hooks := steerHooks{
		inner:  t.Guard.Hooks(),
		drain:  func() (string, bool) { return e.drainSteer(iid) },
		nudges: &atomic.Int64{},
		limit:  e.emptyTurnNudgeLimit(),
		label:  label,
	}
	wTaskID, _ := strconv.ParseInt(t.ID, 10, 64)
	var reason harness.TerminalReason
	var wrote agent.WriteCounts
	var err error
	// F366/R361: a model_error replay is only worth its wall-clock when the upstream
	// is plausibly back. The task-level F276 budget already parks the worker LOOP
	// (claim gate) once the recent completion ratio says "upstream is broken", but
	// that gate sits in front of CLAIMING — a run that has already started replays
	// its own retries inside this loop without consulting it. Measured cost of that
	// hole (48h, prod): retry runs (run#2..) produce 0.12/0.12/0.01 facts and reach
	// a fact in only 5.1%/4.1%/0.5% of cases, vs 1.48 facts and 68.5% on run#1 —
	// i.e. once the first attempt died on the upstream, the replays buy ~8% of the
	// output for the same 1200s-class budget. modelErrorReplayGate makes the
	// second and later attempts conditional on the task still NOT being in an
	// upstream backoff window, so a dead upstream ends the intent here (blocked,
	// with the reason recorded) instead of burning the window it shares with
	// healthy intents.
	// Env rollback: ARTEX_MODEL_ERROR_BUDGET=off (same knob as F276) restores the
	// old unconditional replay, because inUpstreamBackoff() then always returns false.
	runWorker := func() {
		defer e.EndLLMCall(t.ID) // 与下面的 BeginLLMCall 配对:panic 路径也必须递减
		if hasChatMessage {
			reason, wrote, err = worker.ExecuteWithMessage(workCtx, name, wTaskID, e.m.assets, t.Store, intent, hooks, emit, e.m.enrich, t.NotifyFinding, requestID, message)
		} else {
			reason, wrote, err = worker.Execute(workCtx, name, wTaskID, e.m.assets, t.Store, intent, hooks, emit, e.m.enrich, t.NotifyFinding)
		}
	}
	e.BeginLLMCall(t.ID)
	runWorker()
	// model_error 收场 → 额外重跑几次（退避后再试）。仅在意图仍属本 work、任务
	// 未暂停/未终止/未取消【且未进入收尾】时重试；否则让位给对应分支处理(收尾期不
	// 再重试,避免退避挤占其他 worker 的优雅收尾窗口)。
	maxRetries, retryBackoff := e.modelErrorRetryPolicy()
	for attempt := 1; attempt <= maxRetries; attempt++ {
		// F366: the continue-condition is a named function so the red/green test
		// can drive the REAL loop decision instead of a re-typed copy of it. The
		// upstream gate is folded in here (not as a separate `if`) precisely so
		// there is one place that decides "replay now?" and it is the one tested.
		if ok, rem := e.modelErrorReplayGate(t.ID); !ok {
			log.Printf("[worker %s] task %s 意图 #%d model_error 重试放弃：任务处于上游退避(%v)，不再重放同一故障上游（已跑 %d/%d）",
				name, t.ID, intent.ID, rem.Round(time.Second), attempt-1, maxRetries)
			break
		}
		if !e.shouldReplayModelError(t.ID, reason, err, workCtx.Err() == nil, ectx.Err() == nil) {
			break
		}
		log.Printf("[worker %s] task %s 意图 #%d model_error 收场，%v 后重试 (%d/%d)",
			name, t.ID, intent.ID, retryBackoff, attempt, maxRetries)
		if sleepCtx(workCtx, retryBackoff) {
			break // 退避期间被取消（终止/暂停）→ 交给下方分支处理
		}
		e.BeginLLMCall(t.ID)
		runWorker()
	}
	// Capture kill state before detachWork cancels workCtx. kill = this work's
	// ctx was cancelled (planner kill_work) while the TASK ctx kept running; a
	// pause cancels the task ctx (ectx) instead. Checking workCtx.Err() AFTER
	// unregister would always be true (unregister cancels it) → every completed
	// work would be wrongly marked stopped.
	workCause := context.Cause(workCtx)
	killed := workCtx.Err() != nil && ectx.Err() == nil
	action, completeWork := e.detachWork(intent.ID)
	// A caller may stop waiting and release its in-memory reservation before the
	// agent honors cancellation. The named context cause remains authoritative and
	// still settles the stopped run into a recoverable state.
	if action == "" {
		switch {
		case errors.Is(workCause, agent.AbortWorkPausedByUser):
			action = "pause"
		case errors.Is(workCause, agent.AbortWorkCancelledByUser):
			action = "cancel"
		}
	}
	var controlErr error
	defer func() { completeWork(controlErr) }()
	if action == "pause" {
		controlErr = transitionIntentState(t.Store, intent.ID, "running", "paused")
		if controlErr != nil {
			log.Printf("[worker %s] task %s 意图 #%d 暂停状态落库失败: %v", name, t.ID, intent.ID, controlErr)
			return true
		}
		log.Printf("[worker %s] task %s 意图 #%d 已暂停", name, t.ID, intent.ID)
		e.touch(t.ID)
		return true
	}
	if action == "cancel" {
		// Park the stopped run in paused before handing cleanup to the API. If the
		// request disconnects after cancellation, the intent remains recoverable and
		// a later cancel can finish cleanup instead of leaving a phantom running row.
		controlErr = transitionIntentState(t.Store, intent.ID, "running", "paused")
		if controlErr != nil {
			log.Printf("[worker %s] task %s 意图 #%d 取消栅栏落库失败: %v", name, t.ID, intent.ID, controlErr)
			return true
		}
		log.Printf("[worker %s] task %s 意图 #%d 已停止，等待取消清理", name, t.ID, intent.ID)
		e.touch(t.ID)
		return true
	}
	// if a pause cancelled this run mid-flight, return the intent to the frontier
	// so it is re-claimed on resume — the worker will resume the prior LLM
	// conversation from its transcript instead of restarting from scratch.
	if ectx.Err() != nil && taskExecutionPaused(context.Cause(ectx)) {
		if err := transitionIntentState(t.Store, intent.ID, "running", "open"); err != nil {
			log.Printf("[worker %s] task %s 意图 #%d 任务暂停回退失败: %v", name, t.ID, intent.ID, err)
		}
		return true
	}
	// 任务超时收尾的硬兜底 cancel(非 pause、非 kill)取消了本 run → 归为 exhausted(已收尾),
	// 不要误标 blocked。此时 worker 通常已在 settlement 阶段把结果写回。
	if ectx.Err() != nil && e.isSettling(t.ID) {
		// F288/R353: this is the SECOND writer that reaches 'exhausted' (the other is
		// the settlement switch below). It used to call the plain CAS, which nulls
		// blocked_reason and writes no delete_reason — so this branch alone reproduced
		// the 100%-NULL symptom even after the settlement path was fixed.
		if err := settleIntentStateWithReason(t.Store, intent.ID, "running", "exhausted",
			fmt.Sprintf("task_timeout: 任务收尾窗口取消本 run，已写回 %s", wrote)); err != nil {
			log.Printf("[worker %s] task %s 意图 #%d 超时收尾状态落库失败: %v", name, t.ID, intent.ID, err)
		}
		log.Printf("[worker %s] task %s 意图 #%d 因任务超时收尾结束(exhausted)，写回 %s", name, t.ID, intent.ID, wrote)
		e.observeStall(t.ID, t.Mode, "exhausted", wrote)
		e.touch(t.ID)
		return true
	}
	// 任务已判完成(done via 常规路径)→ 上面 cancelExec 取消了本 run。意图结果已无意义,
	// 标 stopped(不是 blocked),别污染已完成任务的意图状态。
	if ectx.Err() != nil && isTerminalStatus(e.m.TaskStatus(t.ID)) {
		if err := transitionIntentState(t.Store, intent.ID, "running", "stopped"); err != nil {
			log.Printf("[worker %s] task %s 意图 #%d 终态停止落库失败: %v", name, t.ID, intent.ID, err)
		}
		log.Printf("[worker %s] task %s 意图 #%d 因任务已完成而取消(stopped)", name, t.ID, intent.ID)
		e.touch(t.ID)
		return true
	}
	// killed by the planner: mark stopped (don't write back results, don't auto-reclaim).
	if killed {
		if err := transitionIntentState(t.Store, intent.ID, "running", "stopped"); err != nil {
			log.Printf("[worker %s] task %s 意图 #%d planner 停止落库失败: %v", name, t.ID, intent.ID, err)
		}
		log.Printf("[worker %s] task %s 意图 #%d 被终止(stopped)", name, t.ID, intent.ID)
		e.touch(t.ID)
		t.Notify()
		return true
	}
	if err != nil {
		log.Printf("[worker %s] intent %d: %v", name, intent.ID, err)
	}
	// terminal分流：撞步数上限 ≠ 完成。max_turns→exhausted（规划者据此知道这个方向
	// 试过但没真正做完、需换角度，而非当成已覆盖永久跳过）；出错→blocked；正常→done。
	state := "done"
	// F288/R353 fix: every terminal outcome must leave its cause in the row.
	// Before this, production had 6339/6339 exhausted and 227/227 blocked intents
	// with blocked_reason/delete_reason = NULL — diagnosing "why did this direction
	// die" required tailing stderr. settleReason is the durable answer the planner
	// reads back (and ReopenIntentsByBlockedReason keys on it, so an empty reason
	// for the quota case genuinely breaks recovery).
	settleReason := ""
	switch {
	case err != nil:
		state = "blocked"
		settleReason = fmt.Sprintf("model_error: %v", err)
	case reason == harness.ReasonMaxTurns:
		state = "exhausted"
		settleReason = "max_turns: 达到步数上限，收尾已写回，方向未做完"
		log.Printf("[worker %s] intent %d 撞步数上限(exhausted)，本次写回 %s", name, intent.ID, wrote)
	case reason == harness.ReasonTimeout:
		state = "exhausted"
		// The budget value belongs in the reason: R353's other finding is that the
		// 1200s budget is what cuts these runs in half, and "timeout" alone cannot
		// tell an operator which budget to change.
		settleReason = fmt.Sprintf("timeout: run_seconds=%s budget exhausted",
			runBudgetLabel(worker))
		log.Printf("[worker %s] intent %d 运行超时(exhausted)，收尾后写回 %s", name, intent.ID, wrote)
	}
	if state == "blocked" && isTaskLLMChainExhausted(err) {
		e.blockIntentForLLMQuota(t, name, intent)
	} else {
		settled, stateErr := t.Store.SettleIntentState(intent.ID, "running", state, settleReason)
		if stateErr != nil {
			// SettleIntentState is one statement, so a failure here means the row was
			// NOT moved: fall back to the old CAS write so the intent still leaves the
			// running state (an intent stuck in 'running' is the worse outcome — it
			// never returns to the frontier and never frees its slot). The reason is
			// lost in that case and the log line says so explicitly.
			log.Printf("[worker %s] task %s 意图 #%d 终态 %s + reason 落库失败(回退为无 reason): %v", name, t.ID, intent.ID, state, stateErr)
			if casErr := transitionIntentState(t.Store, intent.ID, "running", state); casErr != nil {
				log.Printf("[worker %s] task %s 意图 #%d 终态 %s 落库失败: %v", name, t.ID, intent.ID, state, casErr)
			}
		} else if !settled {
			log.Printf("[worker %s] task %s 意图 #%d 终态 %s 未落库(状态已不是 running，可能被并发收尾)", name, t.ID, intent.ID, state)
		}
	}
	log.Printf("[worker %s] task %s 意图 #%d 结束: %s (写回 %s)", name, t.ID, intent.ID, state, wrote)
	// R266 建议3:反停滞门禁的唯一入口。这里 state 恰是 done/exhausted/blocked——
	// 与 R266 计算基线 4.17/100 时用的「completed」口径一致(7459 个)。刻意不含
	// stopped(planner kill / 任务已完成而取消):那些中断不是「跑完」，混进分母会把
	// done_pct 往下拉、让本门禁与历史基线不可比。
	e.observeStall(t.ID, t.Mode, state, wrote)
	// F276: feed the same completion into the task-level failure budget. R342
	// measured 96.8% of this task's results ending in model_error while the task
	// stayed "running" for 43.5h and produced nothing; this is the only place that
	// sees every finished intent, so it is where "the upstream is persistently
	// broken" becomes visible. A true verdict asks the caller to back off instead of
	// re-claiming the same work into the same broken upstream.
	if e.observeIntentOutcome(t.ID, reason == harness.ReasonModelError) {
		e.noteUpstreamBackoff(t)
	}
	e.touch(t.ID)
	t.NotifyDone(intent.ID) // results changed the graph -> wake the planner (with the just-finished intent id)
	return true
}

// blockIntentForLLMQuota moves an intent that exhausted the task's LLM profile chain
// out of 'running' and records why. It returns true when the intent is durably
// terminal (blocked + reason).
//
// fix F98/R57-6 — this used to be a single `_ = t.Store.SetIntentBlockedReason(...)`,
// and it is the silent path behind "任务卡住不推进". SetIntentBlockedReason does BOTH
// jobs in one statement (`SET state='blocked', blocked_reason=...`, see
// db/task_context.go); discarding its error meant a failed write left the intent in
// 'running' forever, with no blocked_reason and no log — the neighbouring else branch
// (which only has to write ONE column pair through a CAS) does log on failure, so the
// more consequential call was the quieter one.
//
// Consequences of the old behaviour, and why the response is a retry plus a visible
// fallback rather than just a log line:
//   - 'running' with no blocked_reason is worse than 'blocked': ReopenIntentsByBlockedReason
//     matches on the reason, so the intent can never be auto-reopened when the profile
//     chain is repaired. It is stuck until a human intervenes, and nothing says so.
//   - The path is retryable: the statement is a single-row idempotent UPDATE (no
//     checkpoint, no side effect to double-apply), so replaying it after a transient
//     connection/deadlock error is safe.
//   - If every retry fails we do NOT leave it running: the fallback CAS writes
//     state='blocked' without the reason, so the intent still leaves the frontier and
//     the planner keeps moving. The missing reason costs the auto-reopen, which is a
//     degraded outcome — but it is recorded, counted and announced, not silent.
//
// Either way one activity row is written, and it is the only signal that reaches the
// operator's UI without tailing stderr: the log line goes to stderr+ring, and the row
// goes into the task's trace. Both carry the DB error text.
func (e *Engine) blockIntentForLLMQuota(t *Task, name string, intent *db.Node) bool {
	const attempts = 3
	var err error
	for attempt := 1; attempt <= attempts; attempt++ {
		if err = e.setIntentBlockedReason(t.Store, intent.ID, db.IntentBlockedLLMQuota); err == nil {
			if attempt > 1 {
				log.Printf("[worker %s] task %s 意图 #%d LLM 配额阻断第 %d 次重试成功", name, t.ID, intent.ID, attempt)
			}
			return true
		}
		log.Printf("[worker %s] task %s 意图 #%d LLM 配额阻断落库失败 (第 %d/%d 次, expID=%d): %v",
			name, t.ID, intent.ID, attempt, attempts, t.Store.ID(), err)
		if attempt < attempts {
			time.Sleep(time.Duration(attempt) * 25 * time.Millisecond)
		}
	}

	// Retries exhausted. Leave 'running' by the one path that does not need the
	// blocked_reason column to succeed.
	fallbackErr := e.transitionIntent(t.Store, intent.ID, "running", "blocked")
	visible := fmt.Sprintf("意图 #%d 因 LLM 配额耗尽被阻断，但 blocked_reason 写入失败", intent.ID)
	detail := fmt.Sprintf("blocked_reason(%s) 写入失败（已重试 %d 次）：%v", db.IntentBlockedLLMQuota, attempts, err)
	switch {
	case fallbackErr == nil:
		detail += "；已回退为 state=blocked（无 blocked_reason），该意图在配额恢复后【不会】自动重开，需人工重试"
		log.Printf("[worker %s] task %s 意图 #%d 已回退为 blocked（无 blocked_reason，配额恢复后不会自动重开）: %v",
			name, t.ID, intent.ID, err)
	default:
		// Both writes failed — the intent really is stuck in 'running'. Say so
		// loudly: this is the exact state that used to be created in silence.
		detail += fmt.Sprintf("；回退 state=blocked 亦失败：%v；意图仍为 running，必须人工处理", fallbackErr)
		log.Printf("[worker %s] task %s 意图 #%d 卡在 running：blocked_reason 与回退 state 都写入失败: %v / %v",
			name, t.ID, intent.ID, err, fallbackErr)
	}
	// Emit through the SAME funnel as every other activity (emitActivity): it
	// persists the row AND fans it out to the task's live subscribers, so the
	// failure is visible in the task trace, not just on stderr. A failure to emit
	// it is itself logged — but the log above already carries the DB error, so the
	// signal survives even then.
	e.emitActivity(t, db.Activity{
		NodeID:  &intent.ID,
		Worker:  name,
		Kind:    "text",
		IsError: true,
		Summary: visible,
		Detail:  detail,
	})
	return false
}

// runDetachedIntent runs one paused intent OUTSIDE the worker pool in its own
// goroutine — the human-message path. It transitions the intent paused->running
// itself (never through 'open'), so the pool, which only claims 'open', can never
// race it; the "at most one run per intent" invariant still holds because winning
// the CAS is the sole entry and work[intentID] was cleared when the pause settled.
// Because it does not compete for a frontier slot, a user message continues the
// worker immediately even when all pool slots are busy (mirroring how the
// main-agent chat handler starts its run directly). The spawned goroutine owns one
// task-operation admission for the whole run and roots its context at ctx (pass the
// server root, never the HTTP request, so a disconnect cannot strand the run while
// task pause/delete/shutdown still stops it). Returns an error if the run could not
// be started; the intent is left untouched in that case.
func (e *Engine) runDetachedIntent(ctx context.Context, t *Task, intentID int64, requestID, message, agentMessage string) error {
	if !e.beginTaskOperation(t.ID) {
		return fmt.Errorf("task is being deleted")
	}
	release := true
	defer func() {
		if release {
			e.decInflight(t.ID)
		}
	}()
	_, worker := e.snapshotFor(t)
	if worker == nil {
		return fmt.Errorf("worker 尚未就绪")
	}
	node, err := t.Store.GetNode(intentID)
	if err != nil {
		return err
	}
	if node == nil || node.Kind != db.KindIntent {
		return fmt.Errorf("intent not found")
	}
	changed, err := t.Store.CompareAndSetIntentState(intentID, "paused", "running")
	if err != nil {
		return err
	}
	if !changed {
		return fmt.Errorf("%w: 意图不再是 paused 状态", db.ErrIntentStateConflict)
	}
	node.State, node.Owner = "running", "chat"
	// Record the human turn as a visible activity BEFORE the run starts, so it is
	// ordered ahead of any worker step and never appears without the run happening.
	// Keep the UI copy concise; ExecuteWithMessage writes the server-resolved
	// reference snapshot into the intent transcript as the LLM input.
	uid := intentID
	e.emitActivity(t, db.Activity{NodeID: &uid, Worker: "user", Kind: "user", Summary: message, Detail: message})
	release = false // ownership of the admission passes to the goroutine
	// Still a dedicated goroutine (outside the pool): a user message must continue
	// the worker immediately even when every pool slot is busy.
	go e.runDetachedIntentRoutine(ctx, t, worker, node, requestID, agentMessage)
	return nil
}

// runDetachedIntentRoutine runs the human-message intent under the two barriers the
// pool path already had (F151 for the loops, R103 §7-④ for the admission):
//
//   - the recovered barrier. This goroutine is spawned directly with `go func()`, so
//     nothing above it on the stack could recover: an unrecovered panic here was a
//     process-fatal error even though F151 had already made the pool loops safe. The
//     panic is attributed to the task that owns the intent (its admission, store and
//     loops are all task-scoped, and the goroutine holds no other task).
//   - the paired admission release, in the same function as the admission itself
//     (`release = false` above hands it here), so a panic between the two can no
//     longer leave the task's inflight counter permanently >0. That leak made
//     waitTaskQuiescent never see 0, so every later delete/archive of the task
//     returned 409 "仍有运行中的 Agent" — the task became undeletable on top of
//     whatever the panic broke (same defect runWorkerStepTracked fixes for the pool).
func (e *Engine) runDetachedIntentRoutine(ctx context.Context, t *Task, worker *agent.Worker, node *db.Node, requestID, agentMessage string) {
	defer e.decInflight(t.ID)
	defer e.recoverTaskPanic(t.ID, "runDetachedIntent")
	e.runIntent(ctx, t, "chat", worker, node, requestID, agentMessage)
}

func taskExecutionPaused(cause error) bool {
	var abort *agent.AbortCause
	if !errors.As(cause, &abort) {
		return false
	}
	switch abort.Code {
	case "paused_by_user", "paused_by_orchestrator", "paused_on_reload", "paused_race_guard",
		"queued_for_admission", "llm_unavailable_queued", "task_deleted":
		return true
	default:
		return false
	}
}

func sleepCtx(ctx context.Context, d time.Duration) (done bool) {
	select {
	case <-ctx.Done():
		return true
	case <-time.After(d):
		return false
	}
}

func (e *Engine) claimNext(t *Task, name string) *db.Node {
	fr, _ := t.Store.Frontier(20)
	for _, in := range fr {
		if ok, _ := t.Store.ClaimIntent(in.ID, name); ok {
			return in
		}
	}
	return nil
}
