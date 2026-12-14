package server

import (
	"strconv"

	"github.com/Autumn-27/norma/llm"
)

// FailoverEpoch implements llm.FailoverEpoch for the per-task runtime, so the
// compactor can tell "the same upstream" from "a different one" (F201 / R164 缺口⑤).
//
// The value mirrors current()'s source precedence — agent binding → the task
// chain's ACTIVE profile → global — and is read from the manager's in-memory task
// state, which syncTaskLLMState keeps equal to what current() resolves from the
// DB. It is therefore cheap enough to call on every block lookup.
//
// The chain revision is part of the string on purpose: a failover advances
// ActiveLLMProfileID through MarkTaskLLMProfileQuotaExhaustedAtRevision, and the
// revision (not just the id) distinguishes two failures recorded against
// genuinely different chain states. An operator switching the active profile in
// the UI lands here too, since that path updates the same fields.
//
// "" (unknown) makes the compactor fall back to plain TTL expiry, which is the
// pre-F201 behaviour — never worse than before.
func (r *taskLLMRuntime) FailoverEpoch() string {
	if r == nil || r.s == nil {
		return ""
	}
	// Agent binding wins over the task chain in current(), so it must win here.
	if id := r.s.effectiveProfileForAgent(r.agentKey, nil); id != nil {
		return "binding:" + r.agentKey + ":" + strconv.FormatInt(*id, 10)
	}
	t, ok := r.s.m.Task(r.taskID)
	if !ok || t == nil {
		return ""
	}
	st := t.llmStateSnapshot()
	if len(st.ProfileIDs) > 0 {
		active := "exhausted"
		if st.ActiveID != nil {
			active = strconv.FormatInt(*st.ActiveID, 10)
		}
		return "chain:" + active + ":rev" + strconv.FormatInt(st.ChainRevision, 10)
	}
	return "global"
}

// Compile-time proof that the runtime satisfies the optional interface the
// compactor type-asserts on. A rename that broke the method shape would otherwise
// silently disable epoch-based poison invalidation (the assert would just fail)
// and bring back the 6h blind spot.
var _ llm.FailoverEpoch = (*taskLLMRuntime)(nil)
