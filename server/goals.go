package server

import (
	"context"
	"errors"
	"fmt"
	"log"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/Autumn-27/artex/agent"
	"github.com/Autumn-27/artex/db"
)

type goalSpec struct {
	Text      string
	VulnClass string
}

// launchTask runs the shared post-creation sequence for a task created via ANY
// path (HTTP createTask 或 orchestration spawn_task),避免两处复制粘贴:
//  1. seed 根资产,喂给事件驱动 loop;
//  2. 可选种子意图,worker 免等首轮 planner 直接开跑;
//  3. 后台异步做目标分解(发「第 0 轮目标拆解」round + LLM 分解步骤 + 逐条 goal,页面可见),
//     分解完再 engine.Run —— 引擎在 goal 节点就绪后才启动,避免 planner 抢在 goal 之前跑的竞态。
//
// 异步(goroutine)所以调用方立即返回,两条路径行为一致:秒建任务、后台拆目标。
func (s *Server) launchTask(t *Task, seedText string, seedFirstIntent bool) {
	if !s.engine.beginTaskOperation(t.ID) {
		return
	}
	// General Work Mode skips security target/asset seeding so research URLs
	// (.edu/.gov/docs) are never auto-ingested into the pentest asset library.
	if normalizeTaskModeOrDefault(t.Mode) != db.TaskModeGeneral {
		s.seed(t, seedText)
	}
	if seedFirstIntent {
		s.seedFirstIntent(t)
	}
	s.engine.decInflight(t.ID)
	if _, err := s.admitTask(t, "bootstrap"); err != nil {
		log.Printf("[concurrency] task %s 启动失败: %v", t.ID, err)
	}
}

func (s *Server) startTaskEngine(t *Task) {
	ctx := s.engine.execContextFor(s.ctx, t.ID)
	if ctx.Err() != nil || s.engine.IsDeleting(t.ID) {
		return
	}
	s.engine.emitActivity(t, db.Activity{Worker: "planner", Kind: "round",
		Summary: "第 0 轮目标拆解"})
	goals := s.createGoals(ctx, t, func(r db.Activity) {
		s.engine.emitActivity(t, r)
	})
	if ctx.Err() != nil || s.engine.IsDeleting(t.ID) {
		return
	}
	for _, g := range goals {
		summary := g.Text
		if g.VulnClass != "" {
			summary = fmt.Sprintf("[%s] %s", g.VulnClass, g.Text)
		}
		s.engine.emitActivity(t, db.Activity{Worker: "planner", Kind: "text", Summary: summary})
	}
	if ctx.Err() != nil || s.engine.IsDeleting(t.ID) {
		return
	}
	s.engine.Run(s.ctx, t)
}

// readyCache memoises Engine.ReadyFor for the duration of ONE admission /
// reconcile pass.
//
// perf: ReadyFor resolves the task's planner+worker providers, and each role's
// binding lookup ends in an agent row read (effectiveProfileForAgent →
// GetAgentByKey). A single reconcileConcurrency() pass asked the same question
// two to four times per task (the unready-parking loop, runningTaskCount's slot
// check, then the queued loop) and did so while holding the global s.concMu —
// so the cost was O(tasks × roles) DB reads per 5s tick, serialized against
// every admission. The cache makes it O(tasks × roles) once per pass.
//
// A nil cache means "no memoisation" (ReadyFor straight through). The value is
// intentionally frozen for the pass: readiness is already treated as a pass
// snapshot (limit and slots are), and any later profile edit re-runs reconcile.
type readyCache map[string]bool

func (c readyCache) readyFor(s *Server, t *Task) bool {
	if t == nil {
		return false
	}
	if v, ok := c[t.ID]; ok {
		return v
	}
	v := s.engine.ReadyFor(t)
	if c != nil {
		c[t.ID] = v
	}
	return v
}

func (s *Server) occupiesConcurrencySlot(t *Task) bool {
	return s.occupiesConcurrencySlotCached(t, nil)
}

// concurrencyLiveness assembles the F276 liveness evidence for one task, shared by
// occupiesConcurrencySlotCached and the watchdog so the two can never disagree
// about what "alive" means. The running-intent count costs one indexed query, so it
// is only read when the cheap in-memory signals cannot already prove the task live.
func (s *Server) concurrencyLiveness(t *Task) taskLiveness {
	lc := t.lifecycleSnapshot()
	live := taskLiveness{
		TaskID:               t.ID,
		Status:               lc.Status,
		Paused:               lc.Paused || s.engine.IsPaused(t.ID),
		Queued:               lc.Queued,
		Deleting:             s.engine.IsDeleting(t.ID),
		StartedInThisProcess: s.engine.Started(t.ID),
		LastActivity:         s.engine.LastActivity(t.ID),
		ActiveLLMCalls:       s.engine.ActiveLLMCalls(t.ID),
	}
	if live.Status == "running" && !live.Paused && !live.Queued && !live.Deleting &&
		live.StartedInThisProcess && live.ActiveLLMCalls == 0 {
		if n, err := t.Store.CountRunningIntents(); err == nil {
			live.InFlightIntents = n
		}
	}
	return live
}

func (s *Server) occupiesConcurrencySlotCached(t *Task, ready readyCache) bool {
	if t == nil {
		return false
	}
	lifecycle := t.lifecycleSnapshot()
	if lifecycle.Queued || lifecycle.Paused || isTerminalStatus(lifecycle.Status) {
		return false
	}
	// Deletion temporarily pauses the Engine but has not committed yet. Preserve
	// the task's slot until PostgreSQL deletion succeeds; otherwise FIFO promotion
	// during the drain window could over-admit if deletion later aborts and the
	// persisted running task is restored.
	if s.engine.IsDeleting(t.ID) {
		return true
	}
	// F276 (R342 缺陷③): a running task that this process never started, or whose
	// liveness has gone cold, must not reserve a concurrency slot forever. Before
	// this check the ONLY reason a slot was released was "no LLM resolvable", so a
	// task whose loops had died — panic path that failed to write `failed`, a
	// crashed goroutine, a status left `running` by a lost write — kept occupying a
	// slot that nothing would ever free. Every later task then waited in the FIFO
	// behind a task that could not progress.
	//
	// The liveness evidence is deliberately the Engine's own (started flag +
	// in-memory activity), never tasks.updated_at: that column is maintained by a
	// BEFORE UPDATE trigger and only moves when someone UPDATEs the row, so a task
	// that progresses normally (writing activity/exploration_nodes, not tasks) looks
	// "idle for days" while being perfectly healthy. R342 read it as a heartbeat and
	// concluded a live task had been stuck for 43.5 hours.
	//
	// Not-started-at-all is unconditional: no loop exists here to ever touch the
	// task, so the slot is dead for certain. The "cold activity" branch requires the
	// same quorum the watchdog uses (no in-flight LLM call AND no running intent),
	// so a task waiting inside a long tool call keeps its slot.
	if lifecycle.Status == "running" && !s.engine.Started(t.ID) {
		return false
	}
	live := s.concurrencyLiveness(t)
	if v := isTaskStale(live, time.Now(), staleThresholdFor(t.PlanHeartbeatSeconds)); v.Stale {
		return false
	}
	return !s.engine.IsPaused(t.ID) && (ready.readyFor(s, t) || s.engine.ActiveLLMCalls(t.ID) > 0)
}

func (s *Server) runningTaskCount(excludeID string, ready readyCache) int {
	count := 0
	for _, task := range s.m.List() {
		if task.ID != excludeID && s.occupiesConcurrencySlotCached(task, ready) {
			count++
		}
	}
	return count
}

// admitTask is the single admission path for new, resumed, rerun and follow-up
// work. It atomically either starts the task or appends it to the persistent FIFO
// queue. mode is bootstrap for a freshly-created task and resume otherwise.
func (s *Server) admitTask(t *Task, mode string) (queued bool, err error) {
	return s.admitTaskWhen(t, mode, false)
}

// admitPausedTask is the task-control resume path. The paused precondition is
// checked under the same scheduler lock as admission so a concurrent pause,
// dequeue or FIFO promotion cannot leave database and Engine state divergent.
func (s *Server) admitPausedTask(t *Task) (queued bool, err error) {
	return s.admitTaskWhen(t, "resume", true)
}

// errTaskBeingDeleted 是「任务已被删除屏障挡住」的哨兵。
//
// 这些分支以前是裸 fmt.Errorf：文案是刻意写给用户看的（不是驱动原文），但调用方
// 无法用 errors.Is 区分「你操作的东西正在被删除」（409/重复状态）与「数据库故障」
// （500）。rerunIntent / rerunBlocked / deepenFinding 因此把两者都当 500 并原样回显，
// 一旦 err 来自 ApplyTaskAdmission 的 QueryRow 就会连同 pgx 原文一起漏出去（F121 同类）。
// 文案逐字保持，只让它可被判定。
var errTaskBeingDeleted = errors.New("task is being deleted")

func (s *Server) admitTaskWhen(t *Task, mode string, requirePaused bool) (queued bool, err error) {
	if t == nil {
		return false, fmt.Errorf("task not found")
	}
	if mode != "bootstrap" {
		mode = "resume"
	}
	// perf: one readiness probe per task for this admission decision instead of one
	// per branch (hasReadyQueuedTask ∋ runningTaskCount ∋ ReadyFor).
	readiness := readyCache{}
	s.concMu.Lock()
	defer s.concMu.Unlock()
	// Delete installs its barrier under concMu as well. Re-resolve after acquiring
	// the lock so a request that captured a task pointer before successful deletion
	// cannot revive that stale handle after StopTask clears its Engine maps.
	current, exists := s.m.Task(t.ID)
	if !exists || current != t || s.engine.IsDeleting(t.ID) {
		return false, errTaskBeingDeleted
	}
	if !s.engine.beginTaskOperation(t.ID) {
		return false, errTaskBeingDeleted
	}
	defer s.engine.decInflight(t.ID)
	lifecycle := t.lifecycleSnapshot()
	if requirePaused {
		if isTerminalStatus(lifecycle.Status) {
			return false, fmt.Errorf("终态任务不能执行继续")
		}
		if !lifecycle.Paused {
			return false, fmt.Errorf("仅已暂停的任务可以继续")
		}
		mode = s.resumeAdmissionMode(t)
	}
	wasTerminal := isTerminalStatus(lifecycle.Status)
	wasPaused := lifecycle.Paused || s.engine.IsPaused(t.ID)
	wasQueued := lifecycle.Queued
	engineWasPaused := s.engine.IsPaused(t.ID)
	enabled, limit := s.m.ConcurrencyLimit()
	ready := readiness.readyFor(s, t)
	// Work added to a task that is already admitted only needs a wake-up. This
	// matters when the configured limit was lowered below the current running
	// count: an existing task must not suddenly mark itself queued while its
	// planner/workers are still live. Still compare-and-commit the persisted
	// status: a concurrent terminal transition must win instead of being silently
	// reported as a successful follow-up admission.
	if !wasTerminal && !wasPaused && !wasQueued && s.engine.Started(t.ID) && (!enabled || ready) {
		if err := s.m.ApplyTaskAdmission(t.ID, lifecycle.Status, lifecycle.Status, false, "resume", false); err != nil {
			return false, err
		}
		s.startAdmittedTask(t, "resume")
		return false, nil
	}

	// Preserve the original first-run mode across repeated admissions. Legacy
	// queued rows have an empty queue_mode, so infer bootstrap from their graph.
	if wasQueued {
		switch lifecycle.QueueMode {
		case "bootstrap":
			mode = "bootstrap"
		case "":
			mode = s.resumeAdmissionMode(t)
		}
	}

	readyBacklog := enabled && s.hasReadyQueuedTask(t.ID, readiness)
	atCapacity := enabled && s.runningTaskCount(t.ID, readiness) >= limit
	shouldQueue := enabled && (!ready || readyBacklog || atCapacity)

	// Install the execution barrier before reviving a terminal/paused task. Without
	// this ordering, its already-running worker loops can claim the newly-opened
	// intent in the gap between status=running and queued=true.
	if shouldQueue || wasTerminal || wasPaused || wasQueued {
		s.engine.Pause(t.ID, agent.Causef("queued_for_admission", "任务等待运行准入",
			"任务正在等待并发队列或准入状态提交，本次执行已停止；只有获得运行槽后才会重新领取意图"))
	}

	status := lifecycle.Status
	if wasTerminal {
		status = "running"
	}
	if err := s.m.ApplyTaskAdmission(t.ID, lifecycle.Status, status, shouldQueue, mode, wasQueued); err != nil {
		if !engineWasPaused && !wasPaused && !wasQueued {
			s.engine.Resume(t)
		}
		return false, err
	}
	if lifecycle.Status == "timeout" && status == "running" {
		// ApplyTaskAdmission reset this timed-out run's persisted clock. Clear the
		// matching Engine gates before either parking it in FIFO or starting work;
		// otherwise the old settling flag would make every worker skip forever.
		s.engine.resetTimeoutRevival(t.ID)
	}
	if shouldQueue {
		if !wasQueued {
			summary := fmt.Sprintf("已排队：达到并发上限 %d，等待空位后自动开始", limit)
			switch {
			case !ready:
				summary = "已排队：当前没有可运行的 LLM 配置，配置恢复后自动开始"
			case readyBacklog:
				summary = "已排队：已有更早的任务等待运行，将按 FIFO 顺序自动开始"
			}
			s.engine.emitActivity(t, db.Activity{Worker: "system", Kind: "text", Summary: summary})
		}
		return true, nil
	}
	s.startAdmittedTask(t, mode)
	return false, nil
}

func (s *Server) hasReadyQueuedTask(excludeID string, ready readyCache) bool {
	for _, task := range s.m.List() {
		lifecycle := task.lifecycleSnapshot()
		if task.ID != excludeID && lifecycle.Queued && !lifecycle.Paused && !isTerminalStatus(lifecycle.Status) && ready.readyFor(s, task) {
			return true
		}
	}
	return false
}

func (s *Server) startAdmittedTask(t *Task, mode string) {
	if mode == "bootstrap" {
		if !s.engine.beginTaskOperation(t.ID) {
			return
		}
		// A first-run task may have kept the Engine pause barrier while waiting
		// in the concurrency queue. Clear it only after operation admission, or
		// startTaskEngine's first execContextFor call would return a cancelled
		// context and silently strand the dequeued task.
		if s.engine.IsPaused(t.ID) {
			s.engine.Resume(t)
		}
		// R103 §7-①: this goroutine is spawned directly (`go func`), so nothing above it
		// on the stack could recover — yet it drives the same host callbacks as the task
		// loops (emitActivity/SSE fan-out, task-owned DB writes, LLM goal decomposition),
		// where F151 already established that an unrecovered panic is process-fatal. The
		// task is unambiguous here (it is the only argument), so the panic is settled
		// through the same task-level barrier the loops use.
		go func() {
			defer s.engine.decInflight(t.ID)
			defer s.engine.recoverTaskPanic(t.ID, "startTaskEngine")
			s.startTaskEngine(t)
		}()
		return
	}
	s.engine.Run(s.ctx, t)
	s.engine.Resume(t)
	// Run returns early for an already-started task. Explicitly ensure a timeout
	// coordinator exists after resume; resetTimeoutRevival cleared the completed
	// coordinator's marker and the next real call will stamp a fresh deadline.
	s.engine.startDeadlineCoordinator(s.ctx, t)
}

func (s *Server) reconcileConcurrency() {
	s.concMu.Lock()
	defer s.concMu.Unlock()
	enabled, limit := s.m.ConcurrencyLimit()
	// perf: one readiness probe per task for this whole pass. ReadyFor reaches a DB
	// agent-row read per role, and this function previously asked it three times per
	// task (parking loop, runningTaskCount, queued loop) — all of it under concMu.
	ready := readyCache{}

	// A task whose provider chain becomes unavailable cannot do useful work and
	// must not reserve a limited running slot forever. Park it persistently so a
	// later profile edit/recovery can re-enter through the same FIFO path.
	if enabled {
		for _, task := range s.m.List() {
			lifecycle := task.lifecycleSnapshot()
			if lifecycle.Queued || lifecycle.Paused || s.engine.IsPaused(task.ID) || s.engine.IsDeleting(task.ID) ||
				isTerminalStatus(lifecycle.Status) || ready.readyFor(s, task) || s.engine.ActiveLLMCalls(task.ID) > 0 {
				continue
			}
			mode := s.resumeAdmissionMode(task)
			s.engine.Pause(task.ID, agent.Causef("llm_unavailable_queued", "LLM 不可用，任务进入等待队列",
				"任务当前无法解析可运行的 Planner/Worker LLM，已释放并发槽；配置恢复后按队列顺序继续"))
			if err := s.m.EnqueueTask(task.ID, mode); err != nil {
				s.engine.Resume(task)
				log.Printf("[concurrency] task %s 因 LLM 不可用入队失败: %v", task.ID, err)
				continue
			}
			s.engine.emitActivity(task, db.Activity{Worker: "system", Kind: "text",
				Summary: "已排队：当前没有可运行的 LLM 配置，配置恢复后自动开始"})
		}
	}

	type queuedTask struct {
		task      *Task
		lifecycle taskLifecycleState
	}
	queued := []queuedTask{}
	for _, task := range s.m.List() {
		lifecycle := task.lifecycleSnapshot()
		if lifecycle.Queued && !isTerminalStatus(lifecycle.Status) {
			queued = append(queued, queuedTask{task: task, lifecycle: lifecycle})
		}
	}
	sort.SliceStable(queued, func(i, j int) bool {
		left, right := queued[i].lifecycle.QueuedAt, queued[j].lifecycle.QueuedAt
		if left == 0 {
			left = queued[i].task.CreatedAt * int64(1e9)
		}
		if right == 0 {
			right = queued[j].task.CreatedAt * int64(1e9)
		}
		if left != right {
			return left < right
		}
		// Old rows may not have queued_at and task creation timestamps are only
		// kept to second precision in memory. Task ids are monotonic, providing a
		// deterministic oldest-first fallback for those ties.
		leftID, leftErr := strconv.ParseInt(queued[i].task.ID, 10, 64)
		rightID, rightErr := strconv.ParseInt(queued[j].task.ID, 10, 64)
		if leftErr == nil && rightErr == nil {
			return leftID < rightID
		}
		return queued[i].task.ID < queued[j].task.ID
	})
	slots := len(queued)
	if enabled {
		slots = limit - s.runningTaskCount("", ready)
	}
	for _, entry := range queued {
		if slots <= 0 {
			break
		}
		task := entry.task
		lifecycle := task.lifecycleSnapshot()
		// Keep FIFO order, but do not consume a concurrency slot for a task
		// whose explicit chain/global provider is unavailable. It will be retried
		// after the user configures or resets its LLM chain.
		if lifecycle.Paused || (enabled && !ready.readyFor(s, task)) {
			continue
		}
		mode := lifecycle.QueueMode
		if mode != "bootstrap" && mode != "resume" {
			mode = s.resumeAdmissionMode(task)
		}
		if mode != "bootstrap" {
			mode = "resume"
		}
		if !s.engine.beginTaskOperation(task.ID) {
			continue
		}
		if err := s.m.ApplyTaskAdmission(task.ID, lifecycle.Status, lifecycle.Status, false, mode, false); err != nil {
			s.engine.decInflight(task.ID)
			continue
		}
		s.startAdmittedTask(task, mode)
		s.engine.decInflight(task.ID)
		slots--
	}
}

// reviveTask 让一个已停下的任务重新跑起来:把终态(done/failed/timeout)拉回 running、
// 解除暂停,并(重)启动引擎循环 + 唤醒。已在 running 且未暂停的任务:只剩 Run 里的一次
// Notify,近乎无副作用。用于「主 agent set_goals 新增目标」和「重跑 blocked 意图」两处。
//
// 为什么必须显式复活:planner/worker 循环的终态门(engine.go)会吞掉普通 notify——光改
// 图 + Notify 唤不醒已判完成的任务;重启后终态任务的 goroutine 也可能已不在,故还要 Run。
func (s *Server) reviveTask(t *Task) {
	if t == nil {
		return
	}
	if _, err := s.admitTask(t, "resume"); err != nil {
		log.Printf("[revive] task %s 恢复失败: %v", t.ID, err)
	}
}

// createGoals materializes the goal node(s) under the task root (rel objective).
// Decomposition is done ENTIRELY by the LLM (the project requires an LLM). There is
// no rule-based fallback splitter — it only ever produced garbage (shredded URLs,
// meaningless 2-way splits). If the LLM yields nothing (an error), the raw task goal
// is used verbatim as a single goal so the task still has something to judge against.
// Returns the seeded specs so callers can emit activity records for them.
// emit, when non-nil, is forwarded to DecomposeGoals so LLM steps are visible in the UI.
func (s *Server) createGoals(ctx context.Context, t *Task, emit func(db.Activity)) []goalSpec {
	if t == nil {
		return nil
	}
	// Use the SAME LLM the task runs on (its pinned profile, else the active profile),
	// NOT agent.FromEnv() — the LLM is configured via the UI (DB profile), not env vars,
	// so FromEnv returned empty and every task silently fell back to the crude rule
	// splitter (which shredded URLs / made meaningless 2-way splits).
	var specs []goalSpec
	mode := normalizeTaskModeOrDefault(t.Mode)
	var as *db.AssetStore
	if s.m != nil && mode != db.TaskModeGeneral {
		as = s.m.Assets()
	}
	// taskID only gates the optional add_task_scope tool (and the set_goals provenance)
	// inside the decomposition run. A non-numeric ID silently became 0, which drops that
	// tool without a trace. Every Task the manager builds uses strconv.FormatInt(pt.ID,10)
	// (manager.go:833), so this cannot trigger in production — hence log-only here rather
	// than a control-flow change: there is no correct id to substitute, and aborting the
	// decomposition would cost the task its goals for a case that cannot occur.
	// (Low-risk report item; NOT the fail-open defect — that one is the write path below.)
	taskID, idErr := strconv.ParseInt(t.ID, 10, 64)
	if idErr != nil {
		log.Printf("[goals] task %s: 任务 id 不是十进制数字（%v），拆解将不挂 add_task_scope 工具", t.ID, idErr)
	}
	ctx = agent.WithRunInfo(ctx, agent.RunInfo{
		TaskID:        taskID,
		ExplorationID: t.ExpID,
		TaskMode:      mode,
	})
	decomposed, decErr := func() ([]agent.GoalSpec, error) {
		s.engine.BeginLLMCall(t.ID)
		// F402 (B-26): defer EndLLMCall，避免 agentsForTask / DecomposeGoalsWithProvider
		// panic 时永久泄漏 activeLLMCalls（占住并发槽位并致盲 stale watchdog）。
		defer s.engine.EndLLMCall(t.ID)
		goalRuntime := s.agentsForTask(t).runtime
		return agent.DecomposeGoalsWithProvider(ctx, goalRuntime, s.m.dir, t.Goal, t.Description, as, t.Store, taskID, goalRuntime.nonStreaming(), goalRuntime.maxTokens(), emit)
	}()
	if decErr != nil {
		// 回读失败 ≠ LLM 没产出：set_goals 可能已经把真实目标落库了，只是这次枚举
		// 不到。若照旧落进下面的「原始目标兜底写入」，DB 读抖动就会凭空多写一个目标
		// 节点，与已落库的拆解结果重复——这正是 OCR 缺陷 goals.go:169 点名的 fail-open。
		// 只加日志不算修复：调用方拿到的仍是无法区分的空切片，所以这里按错误分支直接
		// 返回、不兜底（本轮无目标可展示，下一轮会重新读）。
		log.Printf("[goals] task %s: 目标拆解回读失败，本次不做「原始目标」兜底写入: %v", t.ID, decErr)
		return nil
	}
	for _, g := range decomposed {
		if strings.TrimSpace(g.Text) != "" {
			specs = append(specs, goalSpec{Text: g.Text, VulnClass: g.VulnClass})
		}
	}
	if len(specs) == 0 {
		// No decomposed goals (LLM error / no provider): use the raw task goal verbatim
		// as a single goal so the task still has something to judge against. This is the
		// only path that writes here — decomposed goals are already persisted by the tool.
		// A read-back failure does NOT reach this branch: createGoals returns early on
		// decErr, so "DB 读挂了" can never be mistaken for "LLM 没产出".
		if g := strings.TrimSpace(t.Goal); g != "" {
			log.Printf("[goals] task %s: LLM 目标拆解无产出，回退为「原始目标作为单目标」", t.ID)
			// fix(F149, OCR goals.go:451-454): the three errors here used to be discarded
			// (`origin, _ :=` / `id, _ :=` / `_ = Link`). A failed AddNode therefore still
			// filled specs, and startTaskEngine — the ONLY consumer of the return value —
			// turns each spec into a "目标已建立" activity. The result was a task that
			// ANNOUNCES a goal in the UI while the graph holds none: a fail-open variant of
			// the same defect class fixed above, and it degrades differently from decErr
			// because the graph read that follows (HasOpenGoal) contradicts the activity.
			//
			// fail-closed on the WRITE, but never on a node that already landed:
			//  1. AddNode failed/id<=0 ⇒ do NOT return the spec. Announcing a goal that was
			//     never persisted is exactly the defect; and unlike the decErr branch the
			//     caller still gets a usable answer (nil), not an error.
			//  2. The edge (Link) failing must NOT drop the node. The node is already in the
			//     graph, so suppressing the spec would hide a goal that really exists — the
			//     opposite lie. It is unreachable from the root until something links it, but
			//     set_goals (agent/tools.go addOneGoal) can still attach it later, and the
			//     graph overview reads are unscoped by edges.
			//
			// Why fail-closed is safe here — the task does NOT end up goalless:
			//  · the planner's rounds are fed from the GRAPH, not from this slice (the
			//    contract agent/goals.go:202-205 states this for the whole decomposition
			//    path: "set_goals persisted the goals directly; read them back so the caller
			//    sees what was written");
			//  · a task whose set_goals succeeded never reaches this branch (len(specs) > 0),
			//    so this branch only runs when the LLM produced nothing at all;
			//  · the human can still add a goal through the UI (POST /api/tasks/{id}/goals,
			//    server/goals_api.go) — the same path the manager uses at creation time.
			// So the worst case is "one round runs with no goal node, and the task reads as
			// goalless until a goal appears", versus "the UI claims a goal the database does
			// not have" — the smaller lie, and the graph stays self-consistent.
			//
			// NOT claimed here: that the planner agent can create goals itself. It cannot —
			// set_goals is bound only to the "goals" (decomposition) and "mainagent" tool
			// sets (agent/toolcatalog.go:42, agent/tools_insert.go:822), not to planner.
			// An earlier draft of this comment asserted otherwise; that was wrong.
			//
			// Why not "return the spec but mark it": the caller has no field to mark and no
			// use for one — it only emits activity text. Either the goal exists or it does not.
			origin, oerr := t.Store.OriginFactID()
			id, aerr := t.Store.AddNode(db.KindGoal, map[string]any{"text": g}, 0, "open", "system", nil)
			if aerr != nil {
				log.Printf("[goals] task %s: 「原始目标」兜底写入失败，本次不返回该目标（不向 UI 宣称一个没落库的目标）: %v", t.ID, aerr)
				return nil
			}
			if id <= 0 {
				log.Printf("[goals] task %s: 「原始目标」兜底写入未返回节点 id，本次不返回该目标", t.ID)
				return nil
			}
			// The node is persisted from here on: report the edge problem, keep the spec.
			switch {
			case oerr != nil:
				log.Printf("[goals] task %s: 目标 #%d 已写入，但读取任务根节点失败，未建立 spawns 边: %v", t.ID, id, oerr)
			case origin <= 0:
				log.Printf("[goals] task %s: 目标 #%d 已写入，但本探索没有 origin 根节点，未建立 spawns 边", t.ID, id)
			default:
				if lerr := t.Store.Link(origin, db.RelSpawns, id); lerr != nil { // goal descends from the task root (origin fact)
					log.Printf("[goals] task %s: 目标 #%d 已写入但关联任务根节点失败（节点保留）: %v", t.ID, id, lerr)
				}
			}
			specs = []goalSpec{{Text: g}}
		}
	}
	return specs
}
