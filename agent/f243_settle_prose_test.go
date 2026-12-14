package agent

// F243 (R277 §4) 回归守卫 —— 收尾期【纯文本即结束整场】导致的后续写回全丢。
//
// 【机制】(harness/query.go 的 `len(toolUses) == 0` 分支)：
//
//	if l.settling {
//	    l.finish(l.settleReason, nil, asst.Text())
//	    return          // ← 收尾期模型输出纯文本 = 立即结束整场
//	}
//
// 它只看「这一轮没有工具调用」，不看模型停在哪一步。F239 把必答漏洞判定提到
// 收尾第 (1) 项后，模型若在 (1) 回「0 个已确认漏洞，无其他内容」这类未调工具的
// 纯文本，run 立即停止，(2) 的 insert_assets / record_fact 全部丢失 —— 比改前更脆。
// F239 的「在心里…继续下一步」只是提示词，不是硬约束（R277 原话）。
//
// 修法在 harness：`Settlement.WritebackTools` + 一次上限 nudge。本文件守的是
// 【接线】这一侧 —— 清单必须真的被声明出去，且 mainagent 必须留空，否则它的
// "纯文本总结"这一唯一期望出口会被一次多余的 nudge 延迟。
//
// 本文件为纯 Go 测试：不读 DB，只断常量与 settlement 构造。

import (
	"testing"
)

// worker 的三件强制写回必须全部声明 —— 它们正是 F239 两套词的第 (1)-(3) 项。
// 少一个，那个写回就仍然可能在"纯文本收尾"时被整轮丢掉。
func TestF243WorkerDeclaresAllWritebackTools(t *testing.T) {
	got := wrapupWritebackTools("worker")
	want := []string{"report_finding", "insert_assets", "record_fact"}
	if len(got) != len(want) {
		t.Fatalf("worker 写回清单=%v，want %v（漏一个就漏一条写回）", got, want)
	}
	for i, w := range want {
		if got[i] != w {
			t.Fatalf("worker 写回清单[%d]=%q，want %q（顺序即收尾词顺序）", i, got[i], w)
		}
	}
}

// 清单必须真的被交给 harness，而不只是存在于一张表里 —— 这是"接线没被架空"的守卫。
// F241 的教训：常量改了但没传进 Settlement 等于没改。
func TestF243SettlementCarriesWritebackTools(t *testing.T) {
	st := wrapupSettlement("worker", []string{"Bash"})
	if st == nil {
		t.Fatal("worker settlement is nil")
	}
	if len(st.WritebackTools) == 0 {
		t.Fatalf("wrapupSettlement 没把 writeback 清单交给 harness：收尾期纯文本仍会立即结束整场")
	}
	// 非 clamped 的任务感知版本同样要带上（worker 生产主路径走这条）。
	st2 := wrapupSettlementForTask("worker", []string{"Bash"}, settleWindow{Clamped: false})
	if len(st2.WritebackTools) == 0 {
		t.Fatal("wrapupSettlementForTask(clamped=false) 丢了 writeback 清单")
	}
	// clamped=true 时清单与窗口无关，不应因为换了收尾词就被清掉。
	st3 := wrapupSettlementForTask("worker", []string{"Bash"}, settleWindow{Clamped: true})
	if len(st3.WritebackTools) == 0 {
		t.Fatal("wrapupSettlementForTask(clamped=true) 丢了 writeback 清单")
	}
}

// mainagent 的收尾词【唯一期望的出口就是纯文本总结】
// ("请**单独用一句话纯文本**向用户总结当前进展")。
// 给它声明写回清单 = 给它的正常收尾强加一次多余的 nudge 回合，是净损失。
func TestF243MainAgentHasNoWritebackNudge(t *testing.T) {
	if got := wrapupWritebackTools("mainagent"); len(got) != 0 {
		t.Fatalf("mainagent 写回清单=%v，want 空（它的收尾出口本来就是纯文本）", got)
	}
	st := wrapupSettlement("mainagent", nil)
	if len(st.WritebackTools) != 0 {
		t.Fatalf("mainagent settlement 带了写回清单=%v；正常纯文本收尾会被多 delay 一轮",
			st.WritebackTools)
	}
}

// 自定义 / 未知 agent 必须回退到「关闭」而不是某个猜测的默认值 —— 未声明的调用方
// 行为必须与改动前逐字一致（这是不引入回归的兜底）。
func TestF243UnknownAgentDisablesNudge(t *testing.T) {
	for _, k := range []string{"", "chat", "custom-agent", "WORKER"} {
		if got := wrapupWritebackTools(k); len(got) != 0 {
			t.Fatalf("未知 agent %q 拿到了写回清单 %v；默认必须是关闭", k, got)
		}
	}
}

// planner 的收尾词要求 prove_goal / add_intent；两者都是"不落地就白跑"的写回。
func TestF243PlannerDeclaresGraphWritebacks(t *testing.T) {
	got := wrapupWritebackTools("planner")
	has := func(n string) bool {
		for _, g := range got {
			if g == n {
				return true
			}
		}
		return false
	}
	if !has("prove_goal") {
		t.Fatalf("planner 写回清单=%v，缺 prove_goal（目标判定不落地 = 整轮规划白跑）", got)
	}
}
