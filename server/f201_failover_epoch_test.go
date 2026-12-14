package server

import (
	"strings"
	"testing"

	"github.com/Autumn-27/norma/llm"
)

// =============================================================================
// F201 · R164 缺口⑤ 的接线侧：taskLLMRuntime 必须能报告「当前解析到哪个上游」。
//
// compactor 用 llm.FailoverEpochOf 判断 poison 是否仍然适用。若这里返回 ""，
// 换 profile 后 poison 就永远不解除（正是 R164 实测的 6h 失明）；若返回值在
// profile 切换时不变，修复就形同虚设。所以两个方向都要断言。
// =============================================================================

// 编译期已由 failover_epoch.go 的 var _ 断言保证；这里再显式确认一次，让
// 「有人删掉该方法」变成一条测试失败而不是静默退化。
func TestF201TaskRuntimeExposesFailoverEpoch(t *testing.T) {
	var p llm.Provider = &taskLLMRuntime{}
	if _, ok := p.(llm.FailoverEpoch); !ok {
		t.Fatal("taskLLMRuntime 必须实现 llm.FailoverEpoch，否则 ext-⑤ 的 poison 失效机制永远不触发")
	}
}

// 链状态不同（active profile / revision 变）→ epoch 必须变。
// 这条用纯内存 Task 驱动，不碰 DB。
func TestF201EpochChangesWhenActiveProfileChanges(t *testing.T) {
	probe := func(active int64, rev int64) string {
		m := &Manager{tasks: map[string]*Task{}}
		tk := &Task{ID: "7", ExpID: 7, LLMProfileIDs: []int64{4, 9}}
		activeID := active
		tk.ActiveLLMProfileID = &activeID
		tk.LLMChainRevision = rev
		m.tasks["7"] = tk
		s := &Server{m: m}
		// agentKey 为空 → 不走 binding 分支，直接看任务链。
		r := &taskLLMRuntime{s: s, taskID: "7", agentKey: ""}
		return r.FailoverEpoch()
	}

	a := probe(4, 1) // 生产 profile #4 (MiniMax)
	b := probe(9, 2) // 故障转移到另一个 profile
	if a == "" || b == "" {
		t.Fatalf("任务链已完整解析时必须返回非空 epoch，got %q / %q", a, b)
	}
	if a == b {
		t.Fatalf("换 profile 后 epoch 必须变化，否则 poison 不会解除（got %q 两次）", a)
	}
	// 同一 profile + 同一 revision 必须稳定，否则每轮都会误清 poison 记录。
	if again := probe(4, 1); again != a {
		t.Fatalf("同一上游的 epoch 必须稳定，got %q then %q", a, again)
	}
	// 同一 profile 但链 revision 变了（另一次故障转移又转回）也要区分。
	if rev := probe(4, 2); rev == a {
		t.Fatalf("revision 变化也必须改变 epoch，got %q", rev)
	}
}

// 无法解析（任务不在内存里）→ 返回 ""，调用方回落到 TTL 语义（安全兜底）。
func TestF201EpochUnknownWhenTaskMissing(t *testing.T) {
	m := &Manager{tasks: map[string]*Task{}}
	s := &Server{m: m}
	r := &taskLLMRuntime{s: s, taskID: "999", agentKey: ""}
	if got := r.FailoverEpoch(); got != "" {
		t.Fatalf("解析不出上游时必须返回空串（→ 沿用 TTL），got %q", got)
	}
	if !strings.EqualFold(llm.FailoverEpochOf(r), "") {
		t.Fatalf("FailoverEpochOf 应透传空串，got %q", llm.FailoverEpochOf(r))
	}
}