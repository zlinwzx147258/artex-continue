package agent

// F239 回归守卫 —— R266 的 P0：「intent 撞墙超时后从不进入 finding 判定」。
//
// R266 的决定性时序证据：最近 10 个完成 intent 里 9 个是 exhausted，时长紧聚在
// 21.1–22.2min(≈1200s 墙 + 收尾)；done_pct 在 01:00/05:00/06:00 三个时点均为 0%；
// 本进程 9 次写回全部「漏洞0」；历史占比递减 b18 16/107 → b19 6/149 → b20 2/139 →
// b22 0/9。自 00:47:16 起完成 159 个 intent，findings 增量 0(基线 4.17/100)。
//
// 【根因的代码确证】——这不是「收尾阶段禁止了 report_finding」，而是【顺序】问题：
//   · report_finding 在收尾期【可调】。worker 收尾只隐藏 Bash
//     (wrapupSettlement("worker", []string{"Bash"}))；DB 里 report_finding 的
//     agents 包含 worker 且 enabled=true(只读核实过 fork 测试库与生产库)。
//   · 收尾期的工具墙钟窗只有 defaultSettleGrace=90s，而收尾轮数预算是 10
//     (wrapupTurnDefaults["worker"])。工具只在宽限窗内可【开始】:streamExec.processQueue
//     一旦 toolCtx 结束就拒绝启动任何工具，loop 也不再开启无法约束的后续收尾轮
//     (settleToolsExpired)。10 轮模型在 90 秒内跑不完 ⇒ **先做的写回活下来，后做的被
//     拒成 "tool execution interrupted"**。
//   · 旧收尾词把「确认漏洞用 report_finding」放在【最后】，排在 insert_assets /
//     record_fact 之后 —— 正好是 R266 日志里落地的那批(「事实1 资产25 漏洞0」)。
//     于是漏洞判定在结构上【最容易被挤出宽限窗】，而它偏偏发生在 100% 的 intent
//     都走的那条路径(超时)上。
//
// 修法：把【必答的漏洞判定】提到收尾第 (1) 项，并显式给出判定问句，而不是留成一个
// 需要模型自己想起来可选写回项。同时保留「不得编造」的硬约束。
//
// 诚实边界(沿用 R266 §7)：超时前模型是否【已经】识别出可报漏洞，未证实(调查时
// transcripts 属禁读)。本提示词只能【移除顺序障碍并强制提问】，不能凭空造出 finding。
// 正因如此，下面的守卫同时钉住「必答判定」与「不得编造」两侧 —— 强制判定若诱发了
// 编造，那是比停滞更坏的缺陷。
//
// 本文件为纯 Go 测试：不读 DB(agent 包 TestMain 需要数据库，但这些常量不依赖它)。

import (
	"strings"
	"testing"

	"github.com/Autumn-27/norma/harness"
)

// wrapupAdjudicationMarker 是收尾词里「漏洞判定」这一段的可识别锚点。
// 只在断言里用，不参与运行期逻辑。
const wrapupAdjudicationMarker = "漏洞判定"

// adjudicationClause 抽出 text 中「漏洞判定」锚点之后的一段，用于顺序断言。
func adjudicationClause(text string) (clause string, at int) {
	at = strings.Index(text, wrapupAdjudicationMarker)
	if at < 0 {
		return "", -1
	}
	rest := text[at:]
	// 判定段一直到「再写回其余内容」或下一个编号项为止。
	for _, stop := range []string{"(2)", "（2）", "再写回其余内容"} {
		if j := strings.Index(rest, stop); j > 0 {
			rest = rest[:j]
			break
		}
	}
	return rest, at
}

// 收尾词必须【先问漏洞判定】，再写回其他内容 —— 这是 F239 的核心不变量。
//
// 为什么顺序是可测的缺陷而非文风：收尾工具窗只有 90s(defaultSettleGrace)、而收尾
// 轮数预算 10 轮，工具只能在该窗内启动。把判定排在资产/事实之后，就等于把它排到
// 最可能被 "tool execution interrupted" 拒掉的位置上。R266 的「漏洞0」正是这么来的。
func TestF239WorkerWrapupAsksFindingVerdictFirst(t *testing.T) {
	verdict, at := adjudicationClause(settleWrapUpPrompt)
	if at < 0 {
		t.Fatalf("worker 收尾词里没有「%s」段；超时路径的 finding 判定会再次被跳过", wrapupAdjudicationMarker)
	}
	// 必须真的要求上报(出现 report_finding)，而不是只提一句「回看」。
	if !strings.Contains(verdict, "report_finding") {
		t.Fatalf("「%s」段没要求用 report_finding 上报，判定等于没做：%q", wrapupAdjudicationMarker, verdict)
	}
	// 必须把「判定」排在资产/事实写回【之前】，否则宽限窗被前置写回吃掉。
	for _, later := range []string{"insert_assets", "record_fact"} {
		if j := strings.Index(settleWrapUpPrompt, later); j >= 0 && j < at {
			t.Fatalf("%s 出现在「%s」之前(j=%d < at=%d)；判定会再次被挤出 90s 收尾工具窗",
				later, wrapupAdjudicationMarker, j, at)
		}
	}
	// 「0 个漏洞」必须是合法结论，否则模型会为满足判定而硬凑一个。
	if !strings.Contains(verdict, "0 个已确认漏洞") {
		t.Fatalf("「%s」段没有把「本次 0 个漏洞」写成合法结论；模型会被迫硬凑 finding：%q",
			wrapupAdjudicationMarker, verdict)
	}
}

// 强制判定【绝不能】变成编造漏洞的理由。R266 的修复若以「多报」为代价，那是比停滞
// 更坏的缺陷 —— 报告是给客户看的。故「不得编造」的证据须与判定段同处一段。
func TestF239WorkerWrapupVerdictKeepsNoFabricationRule(t *testing.T) {
	verdict, at := adjudicationClause(settleWrapUpPrompt)
	if at < 0 {
		t.Fatal("缺少漏洞判定段")
	}
	// 这三条是「不编造」的最小可执行表述，缺一条都留出把推断当确认的口子。
	for _, must := range []string{"真实触发", "可复现证据", "严禁上报"} {
		if !strings.Contains(verdict, must) {
			t.Fatalf("判定段缺少防编造约束 %q（判定段：%q）", must, verdict)
		}
	}
}

// 任务超时收尾词是【另一套】词(整场结束)，同样把判定排在最前。
// 它走的是 task_timeout_wrapup_prompt（DB 可覆盖；生产实测为空 → 用内置默认），
// 若只修 per-run 词而漏这里，任务级超时仍会天然 0 finding。
func TestF239TaskTimeoutWrapupAsksVerdictFirst(t *testing.T) {
	const key = "worker"
	want := TaskTimeoutWrapupDefault(key)
	if strings.TrimSpace(want) == "" {
		t.Fatalf("worker 没有任务超时收尾词；任务到点时会回退到 per-run 词，语义相反")
	}
	verdict, at := adjudicationClause(want)
	if at < 0 {
		t.Fatalf("任务超时收尾词缺「%s」段：任务级超时路径仍会跳过 finding 判定", wrapupAdjudicationMarker)
	}
	if !strings.Contains(verdict, "report_finding") {
		t.Fatalf("任务超时收尾词的判定段没要求 report_finding：%q", verdict)
	}
	for _, later := range []string{"insert_assets", "record_fact"} {
		if j := strings.Index(want, later); j >= 0 && j < at {
			t.Fatalf("任务超时词里 %s 排在「%s」之前，顺序缺陷未修", later, wrapupAdjudicationMarker)
		}
	}
}

// resolveWrapup / resolveTaskTimeoutWrapup 的覆盖链必须仍然优先 DB 值：
// 提示词是运维可编辑项，代码修复不能把 DB 覆盖架掉(否则后台改的收尾词全部失效)。
func TestF239WrapupOverrideStillWins(t *testing.T) {
	prevW, prevT := WrapupOverride, WrapupTaskTimeoutOverride
	t.Cleanup(func() { WrapupOverride, WrapupTaskTimeoutOverride = prevW, prevT })

	WrapupOverride = func(k string) (string, bool) {
		if k == "worker" {
			return "DB_OVERRIDE_PER_RUN", true
		}
		return "", false
	}
	WrapupTaskTimeoutOverride = func(k string) (string, bool) {
		if k == "worker" {
			return "DB_OVERRIDE_TASK_TIMEOUT", true
		}
		return "", false
	}
	if got := resolveWrapup("worker"); got != "DB_OVERRIDE_PER_RUN" {
		t.Fatalf("resolveWrapup=%q，DB 覆盖未生效", got)
	}
	if got := resolveTaskTimeoutWrapup("worker"); got != "DB_OVERRIDE_TASK_TIMEOUT" {
		t.Fatalf("resolveTaskTimeoutWrapup=%q，DB 覆盖未生效", got)
	}

	// 空覆盖必须【回退到内置默认】(=修好的那份)，而不是空串把收尾关掉。
	WrapupOverride = func(string) (string, bool) { return "   ", true }
	WrapupTaskTimeoutOverride = func(string) (string, bool) { return "", true }
	if got := resolveWrapup("worker"); got != settleWrapUpPrompt {
		t.Fatalf("空 DB 覆盖未回退到内置默认；收尾词会被清空")
	}
	if got := resolveTaskTimeoutWrapup("worker"); got != TaskTimeoutWrapupDefault("worker") {
		t.Fatalf("空任务超时覆盖未回退到内置默认")
	}
}

// wrapupSettlementForTask 的 clamped 语义不能因为改词而退化：
// clamped 时 Timeout→任务超时词、MaxTurns→per-run 词(R266 §5 的设计)。
func TestF239ClampedSettlementStillPicksByReason(t *testing.T) {
	prevT := WrapupTaskTimeoutOverride
	t.Cleanup(func() { WrapupTaskTimeoutOverride = prevT })
	WrapupTaskTimeoutOverride = nil

	st := wrapupSettlementForTask("worker", []string{"Bash"}, settleWindow{Clamped: true})
	if st == nil {
		t.Fatal("clamped settlement is nil")
	}
	got, ok := st.PromptByReason[harness.ReasonTimeout]
	if !ok {
		t.Fatalf("clamped settlement 没有 ReasonTimeout 分支：%v", st.PromptByReason)
	}
	if got != TaskTimeoutWrapupDefault("worker") {
		t.Fatalf("clamped + Timeout 未用任务超时词(语义相反会误伤整场收尾)")
	}
	if got := st.PromptByReason[harness.ReasonMaxTurns]; got != resolveWrapup("worker") {
		t.Fatalf("clamped + MaxTurns 应回落 per-run 词，得到 %q", got)
	}
	// clamped=false → 退化为纯 per-run(两种 reason 都用 per-run 词)。
	st2 := wrapupSettlementForTask("worker", []string{"Bash"}, settleWindow{Clamped: false})
	if st2.PromptByReason != nil {
		t.Fatalf("未 clamped 时不应设置 PromptByReason：%v", st2.PromptByReason)
	}
}