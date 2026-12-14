package server

import (
	"context"
	"encoding/json"
	"fmt"
	"log"
	"strconv"
	"strings"
	"time"

	"github.com/Autumn-27/artex/db"
	"github.com/Autumn-27/artex/panicsafe"
)

// Scheduler drives P3 triggers: on each tick it fires due interval triggers and
// scans for new findings / newly-met goals (any task) to fire event triggers.
// Each fire enqueues a NEW conversation on the agent's per-agent trigger queue
// (StartTriggeredRun): fires for the same agent run one at a time in FIFO order,
// distinct agents still run concurrently. State is persisted (per-trigger last_fire
// + finding watermark + fired-goal set) so a restart resumes without double-firing.
// Triggers only attach to CUSTOM agents.
type Scheduler struct {
	s    *Server
	pg   *db.DB
	tick time.Duration
}

const (
	schedKeyLastFinding    = "last_finding_id"    // watermark: max finding node id fired for
	schedKeyFiredGoals     = "fired_goals"        // JSON array of goal node ids already fired
	schedKeyLastTimeout    = "last_timeout_id"    // tiebreaker task id within last_timeout_at (B-38)
	schedKeyLastTimeoutAt  = "last_timeout_at"    // watermark: timeout time (COALESCE(completed_at,updated_at)) of last fired timeout (B-38)
	schedKeyFiredTimeouts  = "fired_timeouts"     // JSON array of timed-out task ids already fired (B-38)
	schedKeyLastToolCall   = "last_toolcall_id"   // watermark: max activity id fired for tool call
	schedKeyLastTaskCreate = "last_taskcreate_id" // watermark: max task id fired for task create
	// Goals are watermarked on WHEN they were marked met, not on node id: a goal is
	// INSERTed 'open' and flipped to 'met' later, so node id only orders creation
	// (perf: fireGoals 无水位全表扫描).
	schedKeyLastGoalMet = "last_goal_met_at" // watermark: met time (updated_at) of the last goal fired
	schedKeyLastGoalID  = "last_goal_met_id" // tiebreaker within the same met time
)

func newScheduler(s *Server) *Scheduler {
	return &Scheduler{s: s, pg: s.m.pg, tick: 5 * time.Second}
}

// Run loops until ctx is done, ticking the scheduler. Started once from server New.
func (sc *Scheduler) Run(ctx context.Context) {
	if sc.pg == nil {
		return
	}
	sc.init()
	t := time.NewTicker(sc.tick)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
			// F271：PostgreSQL 不可用期间整轮跳过。这里的每次尝试都会失败，
			// 而它每 5s 一次 —— 周期任务的重试就是事故日志里刷屏的主要来源。
			// 跳过不等于停机：dbgate 的轻量探测（单连接 ping）仍在跑，
			// 恢复后下一个 tick 自然继续，无需人工介入。
			if !sc.s.businessWritesAllowed() {
				continue
			}
			sc.s.reconcileConcurrency() // 并发上限:有空位就把排队任务补位启动
			// R218: a tick owns no state across iterations (each step re-reads the
			// trigger table, the watermarks and the goal set), so a panic in one
			// tick is contained to that tick instead of retiring the scheduler —
			// which would silently stop every trigger for the process lifetime
			// with nothing to restart it. Logged with its stack; next tick retries.
			panicsafe.Do("scheduler", sc.step)
		}
	}
}

// init seeds the watermarks on first run so pre-existing findings/goals don't all
// fire at once — only events created AFTER the scheduler first starts count.
//
// A watermark that cannot be READ is not a watermark that is missing. Seeding on
// a read error would write 0 (or a max) over a perfectly good persisted value, so
// that key is skipped. Every unreadable key is skipped INDIVIDUALLY (continue, not
// return): Run calls init exactly once, so aborting the pass on the first read
// error would leave every LATER key unseeded forever — and an absent watermark is
// what the per-tick paths read as "since 0", i.e. replay the whole backlog (for
// goals, without the dedupe set either). One bad read must not cost the seeds of
// the keys it happened to precede.
func (sc *Scheduler) init() {
	if v, ok := sc.mustState(schedKeyLastFinding); !ok {
		// skip this key only — see the doc comment above.
	} else if v == "" {
		// Aggregate in the DB: reading every finding row just to take max(id) is
		// unbounded memory on a large DB (perf: init() 用 New*Since(0) 求 max(id)).
		maxID, _ := sc.pg.MaxFindingNodeID()
		_ = sc.pg.SetSchedState(schedKeyLastFinding, strconv.FormatInt(maxID, 10))
	}
	if v, ok := sc.mustState(schedKeyFiredGoals); !ok {
		// skip this key only
	} else if v == "" {
		// Seed the dedupe set with the ids of every already-met goal. The goal
		// WATERMARK below is the primary "don't re-fire history" guard; this set is
		// the independent backstop for the one case a watermark cannot cover — a goal
		// that is already met, whose id is below max(id), and which is written again
		// afterwards. The UPDATE stamps updated_at=now() (trg_expnodes_upd), pushing
		// that old id back above the seeded (met time, id) pair, so the per-tick query
		// legitimately returns a historical goal; only this set refuses it.
		// MetGoalIDs() and not MetGoals(): the seeding reads e.NodeID and discards the
		// event, so loading every historical goal's payload was pure waste
		// (perf: init() 用 MetGoals() 把全部历史 goal 读进内存).
		//
		// Seed ONLY from a successful read. saveFiredGoalSet also CREATES the key, and
		// a present key is never re-seeded — so persisting the empty set after a read
		// failure would permanently discard the dedupe backstop (exactly the "cannot
		// read is not nothing has fired" conflation firedGoalSet guards against).
		// Leaving the key absent makes the next process start retry the seed.
		ids, err := sc.pg.MetGoalIDs()
		if err != nil {
			log.Printf("[scheduler] 初始化去重集失败（fired_goals 未写入，下次启动重试）: %v", err)
		} else {
			set := make(map[int64]bool, len(ids))
			for _, id := range ids {
				set[id] = true
			}
			sc.saveFiredGoalSet(set)
		}
	}
	lastGoalMet, okMet := sc.mustState(schedKeyLastGoalMet)
	lastGoalID, okID := sc.mustState(schedKeyLastGoalID)
	// Both halves must be readable to seed the pair as one tuple; if either read
	// failed, skip the PAIR and fall through to the remaining keys (see init's doc).
	if okMet && okID && (lastGoalMet == "" || lastGoalID == "") {
		// Seed both halves of the goal watermark at once so neither query path can
		// re-fire history after a restart (perf: fireGoals 无水位全表扫描).
		metAt, maxID, _ := sc.pg.MaxMetGoalNodeID()
		sc.setGoalWatermark(metAt, maxID)
	}
	if v, ok := sc.mustState(schedKeyFiredTimeouts); !ok {
		// skip this key only
	} else if v == "" {
		// F402 (B-38): seed the timeout dedupe set alongside the (time, id) watermark
		// so pre-existing timed-out tasks never re-fire after upgrade/restart.
		ids, err := sc.pg.TimedOutTaskIDs()
		if err != nil {
			log.Printf("[scheduler] 初始化超时去重集失败（fired_timeouts 未写入，下次启动重试）: %v", err)
		} else {
			set := make(map[int64]bool, len(ids))
			for _, id := range ids {
				set[id] = true
			}
			sc.saveFiredTimeoutSet(set)
		}
	}
	lastTimeoutAt, okTAt := sc.mustState(schedKeyLastTimeoutAt)
	lastTimeoutID, okTID := sc.mustState(schedKeyLastTimeout)
	if okTAt && okTID && (lastTimeoutAt == "" || lastTimeoutID == "") {
		// F402 (B-38): seed (COALESCE(completed_at, updated_at), id) tuple instead of
		// raw max(id), so an older task timing out after a newer task is never dropped.
		at, maxID, err := sc.pg.MaxTimedOutTaskWatermark()
		if err != nil {
			log.Printf("[scheduler] 初始化超时水位失败（下次启动重试）: %v", err)
		} else {
			sc.setTimeoutWatermark(at, maxID)
		}
	}
	if v, ok := sc.mustState(schedKeyLastToolCall); !ok {
		// skip this key only
	} else if v == "" {
		// NewToolCallsSince(0) would also load every tool_result detail into memory.
		maxID, _ := sc.pg.MaxActivityID()
		_ = sc.pg.SetSchedState(schedKeyLastToolCall, strconv.FormatInt(maxID, 10))
	}
	if v, ok := sc.mustState(schedKeyLastTaskCreate); !ok {
		// skip this key only
	} else if v == "" {
		maxID, _ := sc.pg.MaxTaskID()
		_ = sc.pg.SetSchedState(schedKeyLastTaskCreate, strconv.FormatInt(maxID, 10))
	}
}

func (sc *Scheduler) step() {
	triggers, err := sc.pg.ListEnabledTriggers()
	if err != nil {
		return
	}
	if len(triggers) == 0 {
		return
	}
	sc.fireIntervals(triggers)
	sc.fireFindings(triggers)
	sc.fireGoals(triggers)
	sc.fireTaskTimeouts(triggers)
	sc.fireToolCalls(triggers)
	sc.fireTaskCreates(triggers)
}

// fireIntervals fires triggers whose interval has elapsed since last_fire.
func (sc *Scheduler) fireIntervals(triggers []*db.AgentTrigger) {
	now := time.Now()
	for _, tr := range triggers {
		if tr.IntervalSec <= 0 {
			continue
		}
		due := tr.LastFire == nil || now.Sub(*tr.LastFire) >= time.Duration(tr.IntervalSec)*time.Second
		if !due {
			continue
		}
		if err := sc.pg.TouchTriggerFire(tr.ID); err != nil {
			log.Printf("[scheduler] 记录定时触发 #%d last_fire 失败，本轮跳过（避免重复触发）: %v", tr.ID, err)
			continue
		}
		ctx := "\n\n【本次为定时触发】" + now.Format(" 2006-01-02 15:04:05 MST")
		sc.s.StartTriggeredRun(tr.AgentKey, fmt.Sprintf("定时触发 · %s", now.Format("15:04")), tr.IntervalMessage+ctx, 0, false, "", "")
	}
}

// fireFindings fires on_finding triggers for findings above the persisted
// watermark (monotonic node id → no double-fire across restarts).
func (sc *Scheduler) fireFindings(triggers []*db.AgentTrigger) {
	var want []*db.AgentTrigger
	for _, tr := range triggers {
		if tr.OnFinding {
			want = append(want, tr)
		}
	}
	raw, ok := sc.mustState(schedKeyLastFinding)
	if !ok {
		return // unreadable watermark: skipping one tick beats replaying every finding
	}
	last, _ := strconv.ParseInt(raw, 10, 64)
	events, err := sc.pg.NewFindingsSince(last)
	if err != nil || len(events) == 0 {
		return
	}
	// Advance the watermark whether or not any on_finding trigger is active: a
	// finding fires only for triggers live at the moment it appears. Otherwise a
	// trigger enabled later would replay the entire historical backlog at once.
	maxID := last
	for _, e := range events {
		if e.NodeID > maxID {
			maxID = e.NodeID
		}
		if len(want) == 0 {
			continue
		}
		msgCtx := fmt.Sprintf("\n\n【本次由任务发现 finding 触发】\n发现: [%s/%s] %s",
			e.VulnClass, e.Severity, e.Summary)
		for _, tr := range want {
			sc.s.StartTriggeredRun(tr.AgentKey, fmt.Sprintf("finding 触发 · task#%d", e.TaskID), tr.FindingMessage+msgCtx, e.TaskID, true, e.TaskDesc, e.TaskGoal)
		}
	}
	_ = sc.pg.SetSchedState(schedKeyLastFinding, strconv.FormatInt(maxID, 10))
}

// fireGoals fires on_goal_met triggers for goals marked met above the persisted
// watermark (met time + node id → no double-fire across restarts). Only goals met
// since the last tick are read; the fired set stays as a belt-and-braces dedupe.
func (sc *Scheduler) fireGoals(triggers []*db.AgentTrigger) {
	var want []*db.AgentTrigger
	for _, tr := range triggers {
		if tr.OnGoalMet {
			want = append(want, tr)
		}
	}
	metAt, lastID, ok := sc.goalWatermarkChecked()
	if !ok {
		return
	}
	events, err := sc.pg.MetGoalsSince(metAt, lastID)
	if err != nil || len(events) == 0 {
		return
	}
	// Mark goals as consumed whether or not a trigger is active, so enabling an
	// on_goal_met trigger later doesn't replay every already-met goal.
	fired := sc.firedGoalSet()
	if fired == nil {
		// The dedupe set could not be read. Firing now would risk a duplicate push,
		// and the goal watermark has not moved, so this round is a safe no-op.
		return
	}
	changed := false
	maxAt, maxID := metAt, lastID
	for _, e := range events {
		// Advance the watermark past everything seen this round whether or not it is
		// new to the fired set — see fireFindings.
		if e.MetTime.After(maxAt) || (e.MetTime.Equal(maxAt) && e.NodeID > maxID) {
			maxAt, maxID = e.MetTime, e.NodeID
		}
		if fired[e.NodeID] {
			continue
		}
		fired[e.NodeID] = true
		changed = true
		if len(want) == 0 {
			continue
		}
		msgCtx := fmt.Sprintf("\n\n【本次由任务完成目标触发】\n达成目标: %s", e.Summary)
		for _, tr := range want {
			sc.s.StartTriggeredRun(tr.AgentKey, fmt.Sprintf("目标触发 · task#%d", e.TaskID), tr.GoalMessage+msgCtx, e.TaskID, true, e.TaskDesc, e.TaskGoal)
		}
	}
	if changed {
		sc.saveFiredGoalSet(fired)
	}
	// Persist after firing so a crash mid-loop only re-fires, never loses, a goal.
	sc.setGoalWatermark(maxAt, maxID)
}

// fireTaskTimeouts fires on_task_timeout triggers for tasks that newly reached
// status='timeout' above the persisted (timeout time, task id) watermark (B-38).
// Using timestamp+id instead of raw task id ensures an older task timing out
// after a newer task is never skipped, while fired_timeouts guards against
// duplicate firing if a timed-out task's updated_at is touched later.
func (sc *Scheduler) fireTaskTimeouts(triggers []*db.AgentTrigger) {
	var want []*db.AgentTrigger
	for _, tr := range triggers {
		if tr.OnTaskTimeout {
			want = append(want, tr)
		}
	}
	lastAt, lastID, ok := sc.timeoutWatermark()
	if !ok {
		return
	}
	events, err := sc.pg.TimedOutTasksSinceAt(lastAt, lastID)
	if err != nil || len(events) == 0 {
		return
	}
	fired := sc.firedTimeoutSet()
	if fired == nil {
		return
	}
	// Advance the watermark even with no active trigger — see fireFindings.
	changed := false
	maxAt, maxID := lastAt, lastID
	for _, e := range events {
		if e.TimedOutAt.After(maxAt) || (e.TimedOutAt.Equal(maxAt) && e.NodeID > maxID) {
			maxAt, maxID = e.TimedOutAt, e.NodeID
		}
		if fired[e.NodeID] {
			continue
		}
		fired[e.NodeID] = true
		changed = true
		if len(want) == 0 {
			continue
		}
		msgCtx := "\n\n【本次由任务超时触发】"
		for _, tr := range want {
			sc.s.StartTriggeredRun(tr.AgentKey, fmt.Sprintf("超时触发 · task#%d", e.TaskID), tr.TaskTimeoutMessage+msgCtx, e.TaskID, true, e.TaskDesc, e.TaskGoal)
		}
	}
	if changed {
		sc.saveFiredTimeoutSet(fired)
	}
	sc.setTimeoutWatermark(maxAt, maxID)
}

// fireTaskCreates fires on_task_create triggers for tasks newly created above the
// persisted watermark (task id → no double-fire across restarts).
func (sc *Scheduler) fireTaskCreates(triggers []*db.AgentTrigger) {
	var want []*db.AgentTrigger
	for _, tr := range triggers {
		if tr.OnTaskCreate {
			want = append(want, tr)
		}
	}
	raw, ok := sc.mustState(schedKeyLastTaskCreate)
	if !ok {
		return
	}
	last, _ := strconv.ParseInt(raw, 10, 64)
	events, err := sc.pg.NewTasksSince(last)
	if err != nil || len(events) == 0 {
		return
	}
	// Advance the watermark even with no active trigger — see fireFindings.
	maxID := last
	for _, e := range events {
		if e.NodeID > maxID {
			maxID = e.NodeID
		}
		if len(want) == 0 {
			continue
		}
		msgCtx := "\n\n【本次由任务创建触发】"
		for _, tr := range want {
			sc.s.StartTriggeredRun(tr.AgentKey, fmt.Sprintf("任务创建触发 · task#%d", e.TaskID), tr.TaskCreateMessage+msgCtx, e.TaskID, true, e.TaskDesc, e.TaskGoal)
		}
	}
	_ = sc.pg.SetSchedState(schedKeyLastTaskCreate, strconv.FormatInt(maxID, 10))
}

// fireToolCalls fires on_tool_call triggers for tool calls (tool_result rows) above
// the persisted watermark whose tool name is in the trigger's selected set. The fire
// message carries the task id/desc/goal + tool name + (truncated) input & output.
func (sc *Scheduler) fireToolCalls(triggers []*db.AgentTrigger) {
	var want []*db.AgentTrigger
	for _, tr := range triggers {
		if tr.OnToolCall && len(tr.ToolNames) > 0 {
			want = append(want, tr)
		}
	}
	raw, ok := sc.mustState(schedKeyLastToolCall)
	if !ok {
		return
	}
	last, _ := strconv.ParseInt(raw, 10, 64)
	events, err := sc.pg.NewToolCallsSince(last)
	if err != nil || len(events) == 0 {
		return
	}
	// Advance the watermark even with no active trigger — see fireFindings.
	maxID := last
	for _, e := range events {
		if e.NodeID > maxID {
			maxID = e.NodeID
		}
		if len(want) == 0 {
			continue
		}
		// A failed finding write has no committed finding to report. Keep other
		// tool-error triggers available for user-defined automation.
		if e.ToolIsErr && e.Tool == "report_finding" {
			continue
		}
		errTag := ""
		if e.ToolIsErr {
			errTag = "[error] "
		}
		msgCtx := fmt.Sprintf("\n\n【本次由工具调用触发】\n工具: %s\n入参: %s\n返回: %s%s",
			e.Tool, trunc(e.ToolInput, 1500), errTag, trunc(e.ToolOutput, 1500))
		for _, tr := range want {
			if !containsFold(tr.ToolNames, e.Tool) {
				continue
			}
			sc.s.StartTriggeredRun(tr.AgentKey, fmt.Sprintf("工具触发 · %s · task#%d", e.Tool, e.TaskID), tr.ToolCallMessage+msgCtx, e.TaskID, true, e.TaskDesc, e.TaskGoal)
		}
	}
	_ = sc.pg.SetSchedState(schedKeyLastToolCall, strconv.FormatInt(maxID, 10))
}

// containsFold reports whether name is in set (case-insensitive).
func containsFold(set []string, name string) bool {
	for _, s := range set {
		if strings.EqualFold(s, name) {
			return true
		}
	}
	return false
}

// trunc caps s to max runes, appending an ellipsis + original length when cut.
func trunc(s string, max int) string {
	r := []rune(s)
	if len(r) <= max {
		return s
	}
	return string(r[:max]) + fmt.Sprintf("…(已截断,共 %d 字)", len(r))
}

// mustState reads a persisted scheduler watermark.
//
// The ok flag is the whole point: a DB read failure used to be indistinguishable
// from "no watermark yet", and every caller turned the empty string into 0 via
// ParseInt — one transient read error then replayed the ENTIRE historical backlog
// of that event kind (findings, goals, timeouts, tool calls, task creations) or
// re-fired every goal. Callers must skip the current tick and retry instead.
func (sc *Scheduler) mustState(key string) (string, bool) {
	v, err := sc.pg.GetSchedState(key)
	if err != nil {
		log.Printf("[scheduler] 读取水位 %s 失败，本轮跳过该类触发: %v", key, err)
		return "", false
	}
	return v, true
}

// goalWatermark reads the persisted (met time, node id) goal watermark.
// Legacy 2-value wrapper kept for existing test callers; production callers
// use goalWatermarkChecked so transient DB read failures skip the tick instead
// of re-scanning from the zero watermark (B-38).
func (sc *Scheduler) goalWatermark() (time.Time, int64) {
	metAt, id, _ := sc.goalWatermarkChecked()
	return metAt, id
}

// goalWatermarkChecked reads the persisted (met time, node id) goal watermark
// and reports ok=false on DB read errors so fireGoals skips the tick rather
// than re-scanning every historical goal.
func (sc *Scheduler) goalWatermarkChecked() (time.Time, int64, bool) {
	rawMet, okMet := sc.mustState(schedKeyLastGoalMet)
	rawID, okID := sc.mustState(schedKeyLastGoalID)
	if !okMet || !okID {
		return time.Time{}, 0, false
	}
	metAt, err := time.Parse(time.RFC3339Nano, rawMet)
	if err != nil {
		metAt = time.Time{}
	}
	id, err := strconv.ParseInt(rawID, 10, 64)
	if err != nil {
		id = 0
	}
	return metAt, id, true
}

// setGoalWatermark persists both halves of the goal watermark. The zero time is
// written as a literal empty string so it can never be mistaken for a real
// timestamp; epoch is not used because it is a valid met time in theory.
//
// The two halves are one tuple and must land together. scheduler_state is a plain
// key/value table, so the only way to make the pair atomic is to write both rows
// in a SINGLE INSERT ... ON CONFLICT: two SetSchedState calls are two implicit
// transactions, and an error after the first leaves a half watermark — the met
// time advanced while the id still names the previously fired goal. MetGoalsSince
// compares `(updated_at, id) > (metAt, id)`, so which half survived decides
// whether the next tick re-selects goals that were already fired (a duplicate
// trigger) or silently skips ones it never saw. The upsert below is exactly what
// SetSchedState issues, inlined because the db package exposes no multi-key form;
// if a SetSchedStates is ever added, this should call it instead.
//
// The error is logged rather than returned: every caller is a best-effort tick,
// the PREVIOUS watermark is still a valid one, and the durable fired-goal set is
// the dedupe of record — losing one round's advance is a retry, not a loss.
func (sc *Scheduler) setGoalWatermark(metAt time.Time, id int64) {
	at := ""
	if !metAt.IsZero() {
		at = metAt.UTC().Format(time.RFC3339Nano)
	}
	if _, err := sc.pg.Exec(`INSERT INTO scheduler_state(key,value) VALUES ($1,$2),($3,$4)
ON CONFLICT (key) DO UPDATE SET value=EXCLUDED.value`,
		schedKeyLastGoalMet, at, schedKeyLastGoalID, strconv.FormatInt(id, 10)); err != nil {
		log.Printf("[scheduler] 写入目标水位失败（本轮水位未推进，下轮重试）met=%q id=%d: %v", at, id, err)
	}
}

// firedGoalSet reads the persisted fired-goal dedupe set. A nil return means the
// (value, error) distinction was lost — "cannot read" must not be conflated with
// "nothing has fired", because an empty set lets every historical goal re-fire.
// fireGoals aborts the round on nil and retries on the next tick.
func (sc *Scheduler) firedGoalSet() map[int64]bool {
	out := map[int64]bool{}
	raw, ok := sc.mustState(schedKeyFiredGoals)
	if !ok {
		return nil
	}
	if raw == "" {
		return out
	}
	var ids []int64
	if json.Unmarshal([]byte(raw), &ids) == nil {
		for _, id := range ids {
			out[id] = true
		}
	}
	return out
}

func (sc *Scheduler) saveFiredGoalSet(set map[int64]bool) {
	ids := make([]int64, 0, len(set))
	for id := range set {
		ids = append(ids, id)
	}
	b, _ := json.Marshal(ids)
	if err := sc.pg.SetSchedState(schedKeyFiredGoals, string(b)); err != nil {
		log.Printf("[scheduler] save fired goals failed: %v", err)
	}
}

func (sc *Scheduler) timeoutWatermark() (time.Time, int64, bool) {
	rawAt, okAt := sc.mustState(schedKeyLastTimeoutAt)
	rawID, okID := sc.mustState(schedKeyLastTimeout)
	if !okAt || !okID {
		return time.Time{}, 0, false
	}
	var at time.Time
	if rawAt != "" {
		if parsed, err := time.Parse(time.RFC3339Nano, rawAt); err == nil {
			at = parsed
		}
	}
	id, err := strconv.ParseInt(rawID, 10, 64)
	if err != nil {
		id = 0
	}
	return at, id, true
}

func (sc *Scheduler) setTimeoutWatermark(at time.Time, id int64) {
	sAt := ""
	if !at.IsZero() {
		sAt = at.UTC().Format(time.RFC3339Nano)
	}
	if _, err := sc.pg.Exec(`INSERT INTO scheduler_state(key,value) VALUES ($1,$2),($3,$4)
ON CONFLICT (key) DO UPDATE SET value=EXCLUDED.value`,
		schedKeyLastTimeoutAt, sAt, schedKeyLastTimeout, strconv.FormatInt(id, 10)); err != nil {
		log.Printf("[scheduler] 写入超时水位失败（本轮水位未推进，下轮重试）at=%q id=%d: %v", sAt, id, err)
	}
}

func (sc *Scheduler) firedTimeoutSet() map[int64]bool {
	out := map[int64]bool{}
	raw, ok := sc.mustState(schedKeyFiredTimeouts)
	if !ok {
		return nil
	}
	if raw == "" {
		return out
	}
	var ids []int64
	if json.Unmarshal([]byte(raw), &ids) == nil {
		for _, id := range ids {
			out[id] = true
		}
	}
	return out
}

func (sc *Scheduler) saveFiredTimeoutSet(set map[int64]bool) {
	ids := make([]int64, 0, len(set))
	for id := range set {
		ids = append(ids, id)
	}
	b, _ := json.Marshal(ids)
	if err := sc.pg.SetSchedState(schedKeyFiredTimeouts, string(b)); err != nil {
		log.Printf("[scheduler] save fired timeouts failed: %v", err)
	}
}
