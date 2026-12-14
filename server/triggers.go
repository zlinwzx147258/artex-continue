package server

import (
	"database/sql"
	"errors"
	"net/http"

	"github.com/Autumn-27/artex/db"
)

// ---------- P3 agent triggers (仅自定义 agent) ----------

func (s *Server) pgListTriggers(w http.ResponseWriter, r *http.Request) {
	pg, a, ok := s.agentByKey(w, r)
	if !ok {
		return
	}
	trs, err := pg.ListTriggersFor(a.Key)
	if err != nil {
		writeStoreErr(w, err)
		return
	}
	writeJSON(w, 200, map[string]any{"triggers": trs})
}

type triggerReq struct {
	Enabled            bool     `json:"enabled"`
	IntervalSec        int      `json:"interval_sec"`
	OnFinding          bool     `json:"on_finding"`
	OnGoalMet          bool     `json:"on_goal_met"`
	OnTaskTimeout      bool     `json:"on_task_timeout"`
	OnToolCall         bool     `json:"on_tool_call"`
	OnTaskCreate       bool     `json:"on_task_create"`
	IntervalMessage    string   `json:"interval_message"`
	FindingMessage     string   `json:"finding_message"`
	GoalMessage        string   `json:"goal_message"`
	TaskTimeoutMessage string   `json:"task_timeout_message"`
	ToolCallMessage    string   `json:"tool_call_message"`
	TaskCreateMessage  string   `json:"task_create_message"`
	ToolNames          []string `json:"tool_names"`
}

// validateTrigger enforces the shared trigger rules for create/update:
// at least one condition, and on_tool_call requires a non-empty tool set.
func validateTrigger(req *triggerReq) string {
	if req.IntervalSec == 0 && !req.OnFinding && !req.OnGoalMet && !req.OnTaskTimeout && !req.OnToolCall && !req.OnTaskCreate {
		return "至少选择一种触发条件(定时/发现finding/目标达成/任务超时/工具调用/任务创建)"
	}
	if req.OnToolCall && len(req.ToolNames) == 0 {
		return "工具调用触发至少选择一个工具"
	}
	return ""
}

func (s *Server) pgCreateTrigger(w http.ResponseWriter, r *http.Request) {
	pg, a, ok := s.agentByKey(w, r)
	if !ok {
		return
	}
	if a.Builtin {
		writeErr(w, 400, "触发器仅支持自定义 agent")
		return
	}
	var req triggerReq
	if err := decode(r, &req); err != nil {
		writeErr(w, 400, err.Error())
		return
	}
	if req.IntervalSec < 0 {
		req.IntervalSec = 0
	}
	if msg := validateTrigger(&req); msg != "" {
		writeErr(w, 400, msg)
		return
	}
	tr, err := pg.CreateTrigger(&db.AgentTrigger{
		AgentKey: a.Key, Enabled: req.Enabled, IntervalSec: req.IntervalSec,
		OnFinding: req.OnFinding, OnGoalMet: req.OnGoalMet, OnTaskTimeout: req.OnTaskTimeout, OnToolCall: req.OnToolCall, OnTaskCreate: req.OnTaskCreate,
		IntervalMessage: req.IntervalMessage, FindingMessage: req.FindingMessage,
		GoalMessage: req.GoalMessage, TaskTimeoutMessage: req.TaskTimeoutMessage,
		ToolCallMessage: req.ToolCallMessage, TaskCreateMessage: req.TaskCreateMessage, ToolNames: req.ToolNames,
	})
	if err != nil {
		writeStoreErr(w, err)
		return
	}
	writeJSON(w, 200, tr)
}

// triggerOwnerAgent resolves the agent owning trigger id (found=false when there is
// no such trigger). A nil agent with found=true means the trigger's agent row is
// gone — inert data that still needs to be deletable.
func (s *Server) triggerOwnerAgent(pg *db.DB, id int64) (*db.Agent, bool, error) {
	var agentKey string
	if err := pg.QueryRow(`SELECT agent_key FROM agent_triggers WHERE id=$1`, id).Scan(&agentKey); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil, false, nil
		}
		return nil, false, err
	}
	a, err := pg.GetAgentByKey(agentKey)
	if err != nil {
		return nil, false, err
	}
	return a, true, nil // a == nil → the trigger's agent row is gone (orphan)
}

// guardTriggerMutation refuses update/delete of a BUILT-IN agent's trigger.
// pgCreateTrigger already rejects built-in agents ("触发器仅支持自定义 agent"), but
// update/delete keyed on the id alone, so that rule was bypassable: rewriting a
// built-in agent's trigger message silently changes system default behaviour.
//
// The routes carry no agent key (the UI patches /api/triggers/{id}) and every
// logged-in user shares the same rights here (single admin + JWT), so ownership is
// proven from the trigger's own agent row instead of a caller-supplied key.
// A trigger whose agent row is gone is inert and stays mutable/deletable.
//
// fix(F124 D): 被拒绝时**必须**说清是 404 还是 400，并且只能写一次响应。
// 原实现自己在出错分支 writeErr(500) 之后返回 (found=false, ok=false)，调用方看到
// !ok 且 !found 又 writeErr(404) —— 同一响应被写两次（WriteHeader 二次调用被
// net/http 记一条 superfluous 日志并被忽略，但正文两个 JSON 拼在一起：
// `{"error":"..."}{"error":"触发器不存在"}`），状态码与原因都对不上。
// 现在重新定义为：ok=true 放行；ok=false 时响应**已经写好**、调用方直接 return。
func (s *Server) guardTriggerMutation(w http.ResponseWriter, pg *db.DB, id int64) bool {
	owner, found, err := s.triggerOwnerAgent(pg, id)
	if err != nil {
		writeStoreErr(w, err)
		return false
	}
	if !found {
		// 未知 id 是 404：更新/删除契约都点名了一个必须存在的触发器。此前这里返回
		// found=false 让调用方去写 404，但 update 的调用方把 404 放进了「守卫已被
		// 拒绝」的分支里、delete 更是直接忽略 found —— 结果是未知 id 走到
		// UpdateTrigger/DeleteTrigger 的 `UPDATE/DELETE ... WHERE id=$1`（影响 0 行）
		// 后返回 200 {"ok":true}，即**幻影成功**。
		writeErr(w, 404, "触发器不存在")
		return false
	}
	if owner != nil && owner.Builtin {
		writeErr(w, 400, "内置 agent 的触发器不可修改或删除（触发器仅支持自定义 agent）")
		return false
	}
	return true
}

func (s *Server) pgUpdateTrigger(w http.ResponseWriter, r *http.Request) {
	pg := s.pg(w)
	if pg == nil {
		return
	}
	id, ok := pathInt(r, "id")
	if !ok {
		writeErr(w, 400, "bad trigger id")
		return
	}
	if !s.guardTriggerMutation(w, pg, id) {
		return // 守卫已写好响应（404 未知 id / 400 内置 agent / 5xx 查询失败）
	}
	var req triggerReq
	if err := decode(r, &req); err != nil {
		writeErr(w, 400, err.Error())
		return
	}
	if req.IntervalSec < 0 {
		req.IntervalSec = 0
	}
	if msg := validateTrigger(&req); msg != "" {
		writeErr(w, 400, msg)
		return
	}
	// fix(F124 D): 未知 id 的幻影成功已在守卫处收敛为 404（triggerOwnerAgent 的
	// SELECT 确认了行是否存在，不再依赖 UpdateTrigger 的 RowsAffected —— 那是 db 层
	// 签名，改它会牵动 orchestration.go 的另一个调用方）。这里不再有「只 Exec 不查
	// 影响行数 → 200 {"ok":true}」的路径。
	if err := pg.UpdateTrigger(&db.AgentTrigger{
		ID: id, Enabled: req.Enabled, IntervalSec: req.IntervalSec,
		OnFinding: req.OnFinding, OnGoalMet: req.OnGoalMet, OnTaskTimeout: req.OnTaskTimeout, OnToolCall: req.OnToolCall, OnTaskCreate: req.OnTaskCreate,
		IntervalMessage: req.IntervalMessage, FindingMessage: req.FindingMessage,
		GoalMessage: req.GoalMessage, TaskTimeoutMessage: req.TaskTimeoutMessage,
		ToolCallMessage: req.ToolCallMessage, TaskCreateMessage: req.TaskCreateMessage, ToolNames: req.ToolNames,
	}); err != nil {
		writeStoreErr(w, err)
		return
	}
	writeJSON(w, 200, map[string]any{"ok": true})
}

func (s *Server) pgDeleteTrigger(w http.ResponseWriter, r *http.Request) {
	pg := s.pg(w)
	if pg == nil {
		return
	}
	id, ok := pathInt(r, "id")
	if !ok {
		writeErr(w, 400, "bad trigger id")
		return
	}
	if !s.guardTriggerMutation(w, pg, id) {
		return // 守卫已写好响应（404 未知 id / 400 内置 agent / 5xx 查询失败）
	}
	// fix(F124 D): 同 update —— 未知 id 此前返回 200 {"deleted":id}，删除一个不存在
	// 的触发器却报成功。守卫的 404 已覆盖该情形。
	if err := pg.DeleteTrigger(id); err != nil {
		writeStoreErr(w, err)
		return
	}
	writeJSON(w, 200, map[string]any{"deleted": id})
}
