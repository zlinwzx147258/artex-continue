package agent

// F245 (R271): F239 只落到 worker 的两套收尾词，planner 的两套一字未改。
//
// R271 的原话：「F239 部分有效（两套 worker 词已改，但 planner 两套词一字未改，
// 而 PlannerTools 确含 addFinding）」。
//
// 这个缺口不是"无害的遗漏"：planner 是唯一能看到【全部】worker 输出
// (getWorkerOutput / getWorkerTrace / listFindings / listFacts) 并且手里就有
// report_finding 的角色。worker 在收尾里漏判的漏洞，planner 是最后一道能补报的
// 关口 —— 而它的两套收尾词此前只要求 prove_goal / add_intent，从不问那句
// 「这些证据是否已经证明了一个漏洞」。
//
// 所以本文件的第一个断言先钉住【豁免理由不成立】：planner 的工具集必须真的含
// report_finding，否则"补了也调不了"才是正确的决定。这条断言把判断依据写进代码：
// 哪天有人从 PlannerTools 里摘掉 addFinding，这里会先红，提醒 planner 的收尾词
// 也该跟着处理，而不是留一段指向不存在工具的死提示词。

import (
	"strings"
	"testing"

	"github.com/Autumn-27/norma/harness"
)

// plannerHasFindingTool 从真实工具集里查 report_finding，而不是信任注释。
// 用 ToolSet 的零值 + 已导出的 PlannerTools()（它只是构造 actool 列表，不触 DB）。
func plannerHasFindingTool(t *testing.T) bool {
	t.Helper()
	// addFinding() 是 ToolSet 的私有方法，但 PlannerTools() 是公开入口，
	// 正是生产上 planner 真正拿到的那份清单 —— 断言必须打在这个口径上。
	var ts ToolSet
	for _, tool := range ts.PlannerTools() {
		if tool.Name() == "report_finding" {
			return true
		}
	}
	return false
}

// ⭐ 前提：planner 必须能调 report_finding。没有它，F245 的补词就是死提示词。
func TestF245PlannerOwnsReportFindingTool(t *testing.T) {
	if !plannerHasFindingTool(t) {
		t.Fatal("PlannerTools() 不含 report_finding：planner 收尾词要求上报会变成调不了的空话，" +
			"此时正确做法是改注释说明豁免，而不是保留提示词")
	}
}

// ⭐ 缺陷 1 的红/绿：planner 的 per-run 收尾词必须含漏洞判定段，且排在
// add_intent / prove_goal 之前（与 worker 同一不变量；顺序是缓解手段而非已证根因，
// 见 wrapup.go 里的 R277 CORRECTION）。
func TestF245PlannerWrapupAsksFindingVerdictFirst(t *testing.T) {
	text := resolveWrapup("planner")
	if text != plannerWrapUpDefault { // 守卫：resolveWrapup 不能被 DB 覆盖串了目标
		if WrapupOverride == nil {
			t.Fatalf("resolveWrapup(planner) 不是内置默认词：%q", text)
		}
	}
	verdict, at := adjudicationClause(text)
	if at < 0 {
		t.Fatalf("planner per-run 收尾词没有「%s」段 —— R271 的缺陷原样未修", wrapupAdjudicationMarker)
	}
	if !strings.Contains(verdict, "report_finding") {
		t.Fatalf("planner 的判定段没要求用 report_finding 上报，判定等于没做：%q", verdict)
	}
	// 必须是【必答】而不是顺便一提，否则模型可自行判为可选。
	if !strings.Contains(text, "必答") {
		t.Fatalf("planner 的漏洞判定没被标成必答：%q", text)
	}
	for _, later := range []string{"add_intent", "prove_goal"} {
		if j := strings.Index(text, later); j >= 0 && j < at {
			t.Fatalf("planner 收尾词里 %s 排在「%s」之前(j=%d < at=%d)，判定会被挤到后面",
				later, wrapupAdjudicationMarker, j, at)
		}
	}
	// 「0 个漏洞」必须是合法结论，否则强制判定会逼出编造。
	if !strings.Contains(verdict, "0 个已确认漏洞") {
		t.Fatalf("判定段没把「本次 0 个漏洞」写成合法结论，模型会被迫硬凑 finding：%q", verdict)
	}
	// 必须指名证据来源是 worker 的输出 —— planner 自己不开探测，只说"回看"
	// 会让它去臆测。
	for _, must := range []string{"getWorkerOutput", "getWorkerTrace"} {
		if !strings.Contains(verdict, must) {
			t.Fatalf("判定段没指名证据来源 %s，planner 会凭印象判定：%q", must, verdict)
		}
	}
}

// 强制判定绝不能变成编造的理由 —— 与 worker 同一铁律，planner 侧同样钉住。
func TestF245PlannerVerdictKeepsNoFabricationRule(t *testing.T) {
	verdict, at := adjudicationClause(plannerWrapUpDefault)
	if at < 0 {
		t.Fatal("缺少 planner 漏洞判定段")
	}
	for _, must := range []string{"真实触发", "可复现证据", "严禁上报"} {
		if !strings.Contains(verdict, must) {
			t.Fatalf("planner 判定段缺少防编造约束 %q（判定段：%q）", must, verdict)
		}
	}
}

// ⭐ planner 的【另一套】词：任务级超时。R271 说的"两套词"就是这两套，
// 只修 per-run 等于把任务到点这条路径原样留空。
func TestF245PlannerTaskTimeoutAsksFindingVerdictFirst(t *testing.T) {
	want := TaskTimeoutWrapupDefault("planner")
	if strings.TrimSpace(want) == "" {
		t.Fatalf("planner 没有任务超时收尾词；任务到点时会回退 per-run 词，语义相反")
	}
	verdict, at := adjudicationClause(want)
	if at < 0 {
		t.Fatalf("planner 任务超时收尾词缺「%s」段：任务级超时路径仍会跳过 finding 判定", wrapupAdjudicationMarker)
	}
	if !strings.Contains(verdict, "report_finding") {
		t.Fatalf("planner 任务超时词的判定段没要求 report_finding：%q", verdict)
	}
	if j := strings.Index(want, "prove_goal"); j >= 0 && j < at {
		t.Fatalf("prove_goal 排在「%s」之前(j=%d < at=%d)，顺序缺陷未修", wrapupAdjudicationMarker, j, at)
	}
}

// planner 的写入清单【故意不含】report_finding（见 wrapup.go 的 F245 注释）。
// 这里把它钉成有意的选择而不是漏改：若有人顺手加进去，F243 的 nudge 会在
// "只报了 finding 就停" 时失效，prove_goal/add_intent 就没人再推一把。
func TestF245PlannerWritebackListStaysF243Compatible(t *testing.T) {
	tools := wrapupWritebackTools("planner")
	if len(tools) == 0 {
		t.Fatal("planner 没有 WritebackTools，F243 的纯文本 nudge 会整个关闭")
	}
	var hasProve, hasFinding bool
	for _, n := range tools {
		if n == "prove_goal" {
			hasProve = true
		}
		if n == "report_finding" {
			hasFinding = true
		}
	}
	if !hasProve {
		t.Fatal("planner 的 WritebackTools 丢了 prove_goal：只报 finding 就停时不再被 nudge")
	}
	if hasFinding {
		t.Fatal("planner 的 WritebackTools 不该含 report_finding：任一清单内工具落地即 settleWroteBack=true，" +
			"报完 finding 就回纯文本时 prove_goal/add_intent 不再被 nudge（拿 F243 换 F245）")
	}
	// mainagent 必须仍然留空：它唯一的期望出口就是纯文本。
	if got := wrapupWritebackTools("mainagent"); got != nil {
		t.Fatalf("mainagent 的 WritebackTools 必须为空，否则会给终结性总结加一次无意义 nudge：%v", got)
	}
}

// 两套 planner 词都必须真的被结算路径用上：per-run 走 wrapupSettlement，
// 任务到点走 wrapupSettlementForTask(clamped=true)+Timeout。
func TestF245PlannerSettlementsCarryTheFixedPrompts(t *testing.T) {
	perRun := wrapupSettlement("planner", nil)
	if perRun.Prompt != plannerWrapUpDefault {
		t.Fatalf("planner per-run settlement 没拿到修好的词")
	}
	prevT := WrapupTaskTimeoutOverride
	t.Cleanup(func() { WrapupTaskTimeoutOverride = prevT })
	WrapupTaskTimeoutOverride = nil
	st := wrapupSettlementForTask("planner", nil, settleWindow{Clamped: true})
	got, ok := st.PromptByReason[harness.ReasonTimeout]
	if !ok {
		t.Fatalf("planner clamped settlement 没有 ReasonTimeout 分支：%v", st.PromptByReason)
	}
	if got != plannerTaskTimeoutDefault {
		t.Fatalf("planner clamped+Timeout 没用修好的任务超时词")
	}
	if g := st.PromptByReason[harness.ReasonMaxTurns]; g != plannerWrapUpDefault {
		t.Fatalf("planner clamped+MaxTurns 应回落 per-run 词")
	}
}
