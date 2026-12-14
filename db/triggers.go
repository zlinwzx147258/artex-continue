package db

import (
	"database/sql"
	"encoding/json"
	"time"
)

// AgentTrigger is one P3 trigger attached to a custom agent. Six trigger
// conditions can be on at once: interval / on_finding / on_goal_met /
// on_task_timeout / on_tool_call / on_task_create. ToolNames scopes the tool-call
// trigger to a non-empty set of tool keys (empty is rejected at the API layer for
// on_tool_call).
type AgentTrigger struct {
	ID                 int64      `json:"id"`
	AgentKey           string     `json:"agent_key"`
	Enabled            bool       `json:"enabled"`
	IntervalSec        int        `json:"interval_sec"`
	OnFinding          bool       `json:"on_finding"`
	OnGoalMet          bool       `json:"on_goal_met"`
	OnTaskTimeout      bool       `json:"on_task_timeout"`
	OnToolCall         bool       `json:"on_tool_call"`
	OnTaskCreate       bool       `json:"on_task_create"`
	IntervalMessage    string     `json:"interval_message"` // 各触发条件的独立用户消息
	FindingMessage     string     `json:"finding_message"`
	GoalMessage        string     `json:"goal_message"`
	TaskTimeoutMessage string     `json:"task_timeout_message"`
	ToolCallMessage    string     `json:"tool_call_message"`
	TaskCreateMessage  string     `json:"task_create_message"`
	ToolNames          []string   `json:"tool_names"` // 选中的工具 key 列表(DB 存 JSON 文本)
	LastFire           *time.Time `json:"last_fire,omitempty"`
}

const triggerCols = `id, agent_key, enabled, interval_sec, on_finding, on_goal_met, on_task_timeout, on_tool_call, on_task_create, interval_message, finding_message, goal_message, task_timeout_message, tool_call_message, task_create_message, tool_names, last_fire`

// marshalToolNames encodes the tool-key list as JSON text for the tool_names column.
// A nil/empty list stores "" (not "null"/"[]") so the column default stays clean.
func marshalToolNames(names []string) string {
	if len(names) == 0 {
		return ""
	}
	b, err := json.Marshal(names)
	if err != nil {
		return ""
	}
	return string(b)
}

func scanTrigger(sc interface{ Scan(...any) error }) (*AgentTrigger, error) {
	var t AgentTrigger
	var lf sql.NullTime
	var toolNames string
	if err := sc.Scan(&t.ID, &t.AgentKey, &t.Enabled, &t.IntervalSec, &t.OnFinding, &t.OnGoalMet, &t.OnTaskTimeout, &t.OnToolCall, &t.OnTaskCreate,
		&t.IntervalMessage, &t.FindingMessage, &t.GoalMessage, &t.TaskTimeoutMessage, &t.ToolCallMessage, &t.TaskCreateMessage, &toolNames, &lf); err != nil {
		return nil, err
	}
	t.ToolNames = []string{}
	if toolNames != "" {
		_ = json.Unmarshal([]byte(toolNames), &t.ToolNames)
	}
	if lf.Valid {
		t.LastFire = &lf.Time
	}
	return &t, nil
}

// CreateTrigger inserts a trigger for agentKey and returns it.
func (d *DB) CreateTrigger(t *AgentTrigger) (*AgentTrigger, error) {
	row := d.QueryRow(`
INSERT INTO agent_triggers(agent_key, enabled, interval_sec, on_finding, on_goal_met, on_task_timeout, on_tool_call, on_task_create, interval_message, finding_message, goal_message, task_timeout_message, tool_call_message, task_create_message, tool_names)
VALUES ($1,$2,$3,$4,$5,$6,$7,$8,$9,$10,$11,$12,$13,$14,$15) RETURNING `+triggerCols,
		t.AgentKey, t.Enabled, t.IntervalSec, t.OnFinding, t.OnGoalMet, t.OnTaskTimeout, t.OnToolCall, t.OnTaskCreate,
		t.IntervalMessage, t.FindingMessage, t.GoalMessage, t.TaskTimeoutMessage, t.ToolCallMessage, t.TaskCreateMessage, marshalToolNames(t.ToolNames))
	return scanTrigger(row)
}

// UpdateTrigger updates a trigger's fields (not last_fire).
func (d *DB) UpdateTrigger(t *AgentTrigger) error {
	_, err := d.Exec(`UPDATE agent_triggers SET enabled=$2, interval_sec=$3, on_finding=$4, on_goal_met=$5, on_task_timeout=$6, on_tool_call=$7, on_task_create=$8, interval_message=$9, finding_message=$10, goal_message=$11, task_timeout_message=$12, tool_call_message=$13, task_create_message=$14, tool_names=$15 WHERE id=$1`,
		t.ID, t.Enabled, t.IntervalSec, t.OnFinding, t.OnGoalMet, t.OnTaskTimeout, t.OnToolCall, t.OnTaskCreate,
		t.IntervalMessage, t.FindingMessage, t.GoalMessage, t.TaskTimeoutMessage, t.ToolCallMessage, t.TaskCreateMessage, marshalToolNames(t.ToolNames))
	return err
}

// DeleteTrigger removes a trigger.
func (d *DB) DeleteTrigger(id int64) error {
	_, err := d.Exec(`DELETE FROM agent_triggers WHERE id=$1`, id)
	return err
}

// ListTriggersFor returns an agent's triggers.
func (d *DB) ListTriggersFor(agentKey string) ([]*AgentTrigger, error) {
	return d.queryTriggers(`SELECT `+triggerCols+` FROM agent_triggers WHERE agent_key=$1 ORDER BY id`, agentKey)
}

// ListEnabledTriggers returns all enabled triggers (for the scheduler).
func (d *DB) ListEnabledTriggers() ([]*AgentTrigger, error) {
	return d.queryTriggers(`SELECT ` + triggerCols + ` FROM agent_triggers WHERE enabled ORDER BY id`)
}

func (d *DB) queryTriggers(q string, args ...any) ([]*AgentTrigger, error) {
	rows, err := d.Query(q, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []*AgentTrigger{}
	for rows.Next() {
		t, err := scanTrigger(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, t)
	}
	return out, rows.Err()
}

// TouchTriggerFire records an interval trigger's fire time (now).
func (d *DB) TouchTriggerFire(id int64) error {
	_, err := d.Exec(`UPDATE agent_triggers SET last_fire=now() WHERE id=$1`, id)
	return err
}

// DeleteTriggersForAgent removes all triggers of an agent (custom agent delete).
func (d *DB) DeleteTriggersForAgent(agentKey string) error {
	_, err := d.Exec(`DELETE FROM agent_triggers WHERE agent_key=$1`, agentKey)
	return err
}

// ---------- scheduler_state (kv watermarks) ----------

func (d *DB) GetSchedState(key string) (string, error) {
	var v string
	err := d.QueryRow(`SELECT value FROM scheduler_state WHERE key=$1`, key).Scan(&v)
	if err == sql.ErrNoRows {
		return "", nil
	}
	return v, err
}

func (d *DB) SetSchedState(key, value string) error {
	_, err := d.Exec(`INSERT INTO scheduler_state(key,value) VALUES ($1,$2)
ON CONFLICT (key) DO UPDATE SET value=EXCLUDED.value`, key, value)
	return err
}

// ---------- event queries (cross-exploration, for the scheduler) ----------

// TaskEvent is a finding/goal event carrying the owning task's info, used to
// compose the trigger message context.
type TaskEvent struct {
	NodeID     int64  `json:"node_id"`
	TaskID     int64  `json:"task_id"`
	TaskDesc   string `json:"task_description"`
	TaskGoal   string `json:"task_goal"`
	Summary    string `json:"summary"`     // finding summary / goal text
	VulnClass  string `json:"vulnclass"`   // finding only
	Severity   string `json:"severity"`    // finding only
	Tool       string `json:"tool"`        // tool-call only: tool name
	ToolInput  string `json:"tool_input"`  // tool-call only: 入参(JSON 文本)
	ToolOutput string `json:"tool_output"` // tool-call only: 返回内容
	ToolIsErr  bool   `json:"tool_is_err"` // tool-call only: 工具返回是否为错误
	// MetTime is goal-only: the node's updated_at, i.e. when the goal was marked
	// met. The scheduler watermarks on it because a goal is inserted 'open' and
	// flipped to 'met' in place, so NodeID only orders creation (perf: fireGoals 无水位).
	MetTime time.Time `json:"-"`
	// TimedOutAt is timeout-only: the task's COALESCE(completed_at, updated_at)
	// when it reached status='timeout' (F402 / B-38).
	TimedOutAt time.Time `json:"-"`
}

const (
	triggerEventBatchLimit    = 200
	triggerToolDetailMaxChars = 8192
)

// NewFindingsSince returns findings with node id > lastID across all live tasks,
// ordered by id (monotonic watermark → no double-fire).
func (d *DB) NewFindingsSince(lastID int64) ([]TaskEvent, error) {
	rows, err := d.Query(`
SELECT n.id, t.id, t.description, t.goal, n.payload
FROM exploration_nodes n JOIN tasks t ON t.exploration_id = n.exploration_id
WHERE n.kind='finding' AND n.id > $1 AND t.deleted_at IS NULL
ORDER BY n.id`, lastID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []TaskEvent{}
	for rows.Next() {
		var e TaskEvent
		var payload []byte
		if err := rows.Scan(&e.NodeID, &e.TaskID, &e.TaskDesc, &e.TaskGoal, &payload); err != nil {
			return nil, err
		}
		var p struct{ Summary, Vulnclass, Severity string }
		_ = json.Unmarshal(payload, &p)
		e.Summary, e.VulnClass, e.Severity = p.Summary, p.Vulnclass, p.Severity
		out = append(out, e)
	}
	return out, rows.Err()
}

// TimedOutTasksSince returns tasks that reached status='timeout' with id > lastID,
// ordered by id (legacy creation-ordered watermark kept for caller compatibility;
// prefer TimedOutTasksSinceAt to avoid dropping out-of-order timeouts on older tasks).
func (d *DB) TimedOutTasksSince(lastID int64) ([]TaskEvent, error) {
	rows, err := d.Query(`
SELECT id, description, goal, COALESCE(completed_at, updated_at) FROM tasks
WHERE status='timeout' AND deleted_at IS NULL AND id > $1
ORDER BY id
LIMIT $2`, lastID, triggerEventBatchLimit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []TaskEvent{}
	for rows.Next() {
		var e TaskEvent
		if err := rows.Scan(&e.NodeID, &e.TaskDesc, &e.TaskGoal, &e.TimedOutAt); err != nil {
			return nil, err
		}
		e.TaskID = e.NodeID // task id doubles as NodeID for the watermark
		e.Summary = e.TaskGoal
		out = append(out, e)
	}
	return out, rows.Err()
}

// TimedOutTasksSinceAt returns tasks that reached status='timeout' after the
// (timedOutAt, afterID) watermark, ordered by (COALESCE(completed_at, updated_at), id)
// (F402 / B-38). Mirroring MetGoalsSince, this prevents a newer task timing out
// earlier from advancing the watermark past an older task that times out later.
func (d *DB) TimedOutTasksSinceAt(timedOutAt time.Time, afterID int64) ([]TaskEvent, error) {
	rows, err := d.Query(`
SELECT id, description, goal, COALESCE(completed_at, updated_at)
FROM tasks
WHERE status='timeout' AND deleted_at IS NULL
  AND (COALESCE(completed_at, updated_at), id) > ($1, $2)
ORDER BY COALESCE(completed_at, updated_at), id
LIMIT $3`, timedOutAt, afterID, triggerEventBatchLimit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []TaskEvent{}
	for rows.Next() {
		var e TaskEvent
		if err := rows.Scan(&e.NodeID, &e.TaskDesc, &e.TaskGoal, &e.TimedOutAt); err != nil {
			return nil, err
		}
		e.TaskID = e.NodeID
		e.Summary = e.TaskGoal
		out = append(out, e)
	}
	return out, rows.Err()
}

// TimedOutTaskIDs returns the ids of every live task currently in status='timeout'
// for seeding the scheduler's timeout dedupe set (mirroring MetGoalIDs).
func (d *DB) TimedOutTaskIDs() ([]int64, error) {
	rows, err := d.Query(`SELECT id FROM tasks WHERE status='timeout' AND deleted_at IS NULL`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []int64{}
	for rows.Next() {
		var id int64
		if err := rows.Scan(&id); err != nil {
			return nil, err
		}
		out = append(out, id)
	}
	return out, rows.Err()
}

// MaxTimedOutTaskWatermark returns the latest (COALESCE(completed_at, updated_at), id)
// tuple among live timed-out tasks for seeding the scheduler's timeout watermark
// (F402 / B-38). Returns (epoch, 0, nil) when no timed-out tasks exist.
func (d *DB) MaxTimedOutTaskWatermark() (time.Time, int64, error) {
	var at time.Time
	var id int64
	err := d.QueryRow(`
SELECT COALESCE(completed_at, updated_at), id
FROM tasks
WHERE status='timeout' AND deleted_at IS NULL
ORDER BY COALESCE(completed_at, updated_at) DESC, id DESC
LIMIT 1`).Scan(&at, &id)
	if err == sql.ErrNoRows {
		return time.Unix(0, 0).UTC(), 0, nil
	}
	return at, id, err
}

// NewTasksSince returns tasks created with id > lastID (excluding deleted),
// ordered by id (monotonic watermark → no double-fire across restarts). Triggered
// agent runs are conversations, not tasks, so this never fires on its own output.
func (d *DB) NewTasksSince(lastID int64) ([]TaskEvent, error) {
	rows, err := d.Query(`
SELECT id, description, goal FROM tasks
WHERE deleted_at IS NULL AND id > $1
ORDER BY id`, lastID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []TaskEvent{}
	for rows.Next() {
		var e TaskEvent
		if err := rows.Scan(&e.NodeID, &e.TaskDesc, &e.TaskGoal); err != nil {
			return nil, err
		}
		e.TaskID = e.NodeID // task id doubles as NodeID for the watermark
		e.Summary = e.TaskGoal
		out = append(out, e)
	}
	return out, rows.Err()
}

// NewToolCallsSince returns completed tool calls (a tool_result row) with activity
// id > lastID across all live tasks, ordered by id (monotonic watermark → no
// double-fire). It is driven by tool_result rows (the tool finished, so both input
// and output are available) and joins back to the paired tool_use row for the input.
// Only task-execution activity is scanned — triggered agent runs are conversations
// (conversation_activities), so a tool-call trigger never fires on its own output.
//
// F402 (B-41): Uses LEFT JOIN LATERAL (... ORDER BY u.id DESC LIMIT 1) to prevent
// row multiplication on repeated tool_use_id, bounds detail strings with left(..., 8192)
// in SQL, and caps batch size with LIMIT 200 to prevent OOM on multi-GB activity tables.
func (d *DB) NewToolCallsSince(lastID int64) ([]TaskEvent, error) {
	rows, err := d.Query(`
SELECT r.id, t.id, t.description, t.goal, r.tool,
       COALESCE(left(u.detail, $2), ''), COALESCE(left(r.detail, $2), ''), r.is_error
FROM activity r
JOIN tasks t ON t.exploration_id = r.exploration_id
LEFT JOIN LATERAL (
    SELECT detail FROM activity u
    WHERE u.exploration_id = r.exploration_id
      AND u.tool_use_id = r.tool_use_id
      AND u.kind = 'tool_use'
    ORDER BY u.id DESC
    LIMIT 1
) u ON r.tool_use_id IS NOT NULL AND r.tool_use_id <> ''
WHERE r.kind='tool_result' AND r.id > $1 AND r.tool <> '' AND t.deleted_at IS NULL
ORDER BY r.id
LIMIT $3`, lastID, triggerToolDetailMaxChars, triggerEventBatchLimit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []TaskEvent{}
	for rows.Next() {
		var e TaskEvent
		if err := rows.Scan(&e.NodeID, &e.TaskID, &e.TaskDesc, &e.TaskGoal, &e.Tool, &e.ToolInput, &e.ToolOutput, &e.ToolIsErr); err != nil {
			return nil, err
		}
		out = append(out, e)
	}
	return out, rows.Err()
}

// MetGoalsSince returns the goals marked met after the (metAt, afterID) watermark,
// ordered by the same (updated_at, id) tuple the caller advances its watermark to,
// so nothing is skipped between ticks. Goals are INSERTed 'open' and flipped to
// 'met' in place (SetNodeState), so the node id alone only orders creation — a goal
// created long before the watermark but met after it would be lost by an id-only
// filter. updated_at is bumped by trg_expnodes_upd, i.e. it is the met time.
// perf: MetGoals used to full-scan every historical met goal on each 5s tick.
func (d *DB) MetGoalsSince(metAt time.Time, afterID int64) ([]TaskEvent, error) {
	rows, err := d.Query(`
SELECT n.id, t.id, t.description, t.goal, n.payload, n.updated_at
FROM exploration_nodes n JOIN tasks t ON t.exploration_id = n.exploration_id
WHERE n.kind='goal' AND n.state='met' AND t.deleted_at IS NULL
  AND (n.updated_at, n.id) > ($1, $2)
ORDER BY n.updated_at, n.id`, metAt, afterID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []TaskEvent{}
	for rows.Next() {
		var e TaskEvent
		var payload []byte
		if err := rows.Scan(&e.NodeID, &e.TaskID, &e.TaskDesc, &e.TaskGoal, &payload, &e.MetTime); err != nil {
			return nil, err
		}
		var p struct{ Text, Summary string }
		_ = json.Unmarshal(payload, &p)
		if p.Text != "" {
			e.Summary = p.Text
		} else {
			e.Summary = p.Summary
		}
		out = append(out, e)
	}
	return out, rows.Err()
}

// MetGoals returns all met goals across live tasks, ignoring the watermark. Kept
// for callers that genuinely want the full history (the scheduler no longer does —
// it uses MetGoalsSince so each 5s tick only reads newly met goals, and MetGoalIDs
// to seed its dedupe set).
func (d *DB) MetGoals() ([]TaskEvent, error) {
	return d.MetGoalsSince(time.Time{}, 0)
}

// MetGoalIDs returns the node ids of every met goal across live tasks: exactly the
// row set MetGoalsSince(time.Time{}, 0) selects, without materialising the events.
//
// Only the scheduler's fired-goal seeding wants this, and it wants nothing but the
// ids. Going through MetGoals() decoded a full TaskEvent (payload included) for each
// historical goal just to read e.NodeID off it — thousands of throwaway structs and
// allocations on every first start after the key is missing, which is the same
// unbounded-memory shape the neighbouring seeders were fixed for (perf: init() 用
// New*Since(0) 求 max(id)). Measured on the F47 fixture (60k exploration_nodes,
// 40k met goals): the MetGoalsSince(zero,0) shape ran 13.7ms / 2041 buffers, this one
// 8.5ms / 1645 buffers, and it drops the per-row JSON decode entirely.
//
// The JOIN + tasks.deleted_at IS NULL filter is kept identical to MetGoalsSince on
// purpose: the seeded set must describe exactly the population the per-tick query
// can return, or the two would disagree about goals on soft-deleted tasks.
func (d *DB) MetGoalIDs() ([]int64, error) {
	rows, err := d.Query(`
SELECT n.id
FROM exploration_nodes n JOIN tasks t ON t.exploration_id = n.exploration_id
WHERE n.kind='goal' AND n.state='met' AND t.deleted_at IS NULL`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []int64{}
	for rows.Next() {
		var id int64
		if err := rows.Scan(&id); err != nil {
			return nil, err
		}
		out = append(out, id)
	}
	return out, rows.Err()
}

// ---------- watermark helpers (aggregate on the DB side) ----------

// schedMaxID returns COALESCE(MAX(id),0) of a scheduler-relevant table. The
// scheduler seeds its watermarks on first run; materialising whole history
// (NewToolCallsSince(0) also loads every tool_result detail) just to take max(id)
// is unbounded memory on a large DB (perf: init() 用 New*Since(0) 求 max(id)).
// table is a compile-time constant from this file, never user input.
func (d *DB) schedMaxID(table string) (int64, error) {
	var maxID int64
	err := d.QueryRow(`SELECT COALESCE(MAX(id),0) FROM ` + table).Scan(&maxID)
	return maxID, err
}

// MaxFindingNodeID returns the newest exploration_nodes id; findings live in that
// table and no id is ever reused, so it is a valid (conservative) seed for the
// finding watermark — NewFindingsSince filters by kind='finding'.
func (d *DB) MaxFindingNodeID() (int64, error) { return d.schedMaxID("exploration_nodes") }

// MaxActivityID is the exact seed for NewToolCallsSince, which filters r.kind=
// 'tool_result' on activity.id.
func (d *DB) MaxActivityID() (int64, error) { return d.schedMaxID("activity") }

// MaxTaskID is the seed for NewTasksSince (on_task_create): that watermark is
// creation-ordered, and every future task gets a higher id.
func (d *DB) MaxTaskID() (int64, error) { return d.schedMaxID("tasks") }

// MaxTimedOutTaskID is the seed for TimedOutTasksSince (on_task_timeout). The
// event there is the state FLIP to 'timeout', not the task's creation, so the
// seed must be max(id) among tasks ALREADY timed out (exactly what
// TimedOutTasksSince(0) returned). Seeding with MaxTaskID instead moves the
// watermark past every live task, so a task that is alive at the scheduler's
// first start and times out afterwards is never reported — its id is already
// below the watermark. Measured: with tasks 9101..9120 live and 9105 timed out,
// the old seed 9105 reports 9107's later timeout, MaxTaskID's 9120 reports none.
func (d *DB) MaxTimedOutTaskID() (int64, error) {
	var maxID int64
	err := d.QueryRow(`SELECT COALESCE(MAX(id),0) FROM tasks WHERE status='timeout' AND deleted_at IS NULL`).Scan(&maxID)
	return maxID, err
}

// MaxMetGoalNodeID seeds the goal watermark on a DB that predates it. metAt is
// aggregated server-side so init() never materialises the historical goals;
// max(id) over state='met' is the exact watermark for a zero seed time.
func (d *DB) MaxMetGoalNodeID() (time.Time, int64, error) {
	var metAt time.Time
	var maxID int64
	err := d.QueryRow(`SELECT COALESCE(MAX(updated_at),'epoch'::timestamptz), COALESCE(MAX(id),0)
FROM exploration_nodes WHERE kind='goal' AND state='met'`).Scan(&metAt, &maxID)
	return metAt, maxID, err
}
