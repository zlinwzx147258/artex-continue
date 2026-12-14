package harness

// F243 · 收尾期「纯文本即结束整场」把后续写回全丢掉。
//
// 【机制,R277 在原代码上确证】harness/query.go 的 `len(toolUses) == 0` 分支里:
//
//	if l.settling {
//	    l.finish(l.settleReason, nil, asst.Text())
//	    return          // ← 收尾期模型输出纯文本 = 立即结束整场
//	}
//
// 收尾词是按【顺序】列步骤的(先漏洞判定、再 insert_assets、再 record_fact),而这一
// 分支不看模型停在哪一步:只要这一轮没有工具调用,整场就结束,后面所有步骤一起丢。
//
// 【F239 让这个风险变尖,不是变缓】F239 把必答的漏洞判定提到第 (1) 项。于是模型若在
// (1) 回一句「0 个已确认漏洞,无其他内容」这种【未调工具的纯文本】,run 立即停止,
// (2) 的 assets/facts 全部丢失 —— 比改前更脆(改前 finding 排尾,纯文本只丢 finding)。
// F239 作者已意识到,用了「在心里确认…继续下一步」的措辞,但那只是提示词,不是硬约束。
//
// 【本文件的取向】只测机制与上界,不测"模型是否真的漏了"(无法从纯文本判定):
//   - GREEN: 收尾期首个纯文本回合,若本阶段还没有任何写回落地,给【一次】nudge,
//     模型随后调工具 → 写回落地,整场以原预算 reason 结束;
//   - 上界: 一直只回纯文本的模型也只在【第二次】纯文本回合结束(run 一定终止);
//   - 不变: 已落地写回的收尾、非收尾期的纯文本、未声明 WritebackTools 的调用方,
//     行为与改动前逐字一致(这三条是"不能引入回归"的护栏)。

import (
	"context"
	"encoding/json"
	"iter"
	"strings"
	"testing"
	"time"

	"github.com/Autumn-27/norma/llm"
	"github.com/Autumn-27/norma/permission"
	"github.com/Autumn-27/norma/tool"
)

// f243Model 按预设序列回放,并记录每次请求里模型看到的【最后一条 user 消息】,
// 以便断言 nudge 真的进了对话(而不是只改了内部状态)。
type f243Model struct {
	turns [][]llm.StreamEvent
	calls int
	seen  []string
}

func (m *f243Model) call(_ context.Context, req llm.CompletionRequest) iter.Seq2[llm.StreamEvent, error] {
	last := ""
	if n := len(req.Messages); n > 0 {
		last = req.Messages[n-1].Text()
	}
	m.seen = append(m.seen, last)
	evs := m.turns[m.calls]
	m.calls++
	return func(yield func(llm.StreamEvent, error) bool) {
		for _, ev := range evs {
			if !yield(ev, nil) {
				return
			}
		}
	}
}

// f243Registry 提供两个只在收尾期可调的工具,名字取自 Settlement.WritebackTools。
// 用 Bash 充当"写回"会掩盖问题(它语义上是探测),故用两个自定义只读工具:这里关心的
// 只是 harness 的"这一轮有没有调工具"的判定,不是工具自己写不写库。
func f243Registry() *tool.Registry {
	mk := func(name string) tool.CoreTool {
		return tool.Build(tool.Spec{
			Name:     name,
			Schema:   map[string]any{"type": "object", "properties": map[string]any{}},
			ReadOnly: func(json.RawMessage) bool { return true },
			Run: func(context.Context, json.RawMessage, *tool.ToolContext) (tool.Result, error) {
				return tool.Text(name + " ok"), nil
			},
		})
	}
	return tool.NewRegistry(mk("RecordFact"), mk("ReportFinding"))
}

// f243LongGrace 给收尾一个宽到不会被墙钟干扰的窗:本文件测的是【回合数】语义,
// 不是墙钟语义(墙钟由 F142 覆盖)。用短窗会让"没 nudge"和"nudge 了但工具被拒"
// 混成同一个观测结果,那是假绿。
const f243LongGrace = 30 * time.Second

// GREEN: 收尾期首个纯文本回合 → nudge 一次 → 模型改为调写回工具 → 整场正常结束。
//
// 这是 R277 §4 描述的真实失败形态:模型在 (1) 用纯文本回了「0 个漏洞」,若 run 就此
// 结束,(2) 的 assets/facts 永远没机会执行。
func TestF243ProseInWrapUpGetsOneNudgeThenWritesBack(t *testing.T) {
	m := &f243Model{turns: [][]llm.StreamEvent{
		toolTurn("m1", "RecordFact", `{}`), // 主阶段:一个工具回合 → 撞 MaxTurns=1
		textTurn("0 个已确认漏洞,无其他内容"),         // 收尾第 1 回合:纯文本(旧行为:整场结束)
		toolTurn("w1", "RecordFact", `{}`), // 收尾第 2 回合:nudge 后补上写回
		textTurn("已写回并总结"),                 // 收尾第 3 回合:纯文本收尾
	}}
	in := QueryInput{
		Messages:       []llm.Message{llm.UserText("go")},
		Tools:          f243Registry(),
		PermissionMode: permission.ModeBypass,
		WorkingDir:     t.TempDir(),
		MaxTurns:       1,
		Settlement: &Settlement{
			Prompt:         "SETTLE",
			MaxTurns:       5,
			WritebackTools: []string{"RecordFact", "ReportFinding"},
			GraceBudget:    f243LongGrace,
		},
	}
	term := drain(t, in, QueryDeps{CallModel: m.call})

	if term.Reason != ReasonMaxTurns {
		t.Fatalf("reason=%v, want %v(收尾期结束仍报原预算 reason)", term.Reason, ReasonMaxTurns)
	}
	// 关键:纯文本之后 run 必须【继续】—— 模型被调用了 4 次而不是 3 次。
	if m.calls != 4 {
		t.Fatalf("model calls=%d, want 4(纯文本收尾必须被 nudge 后继续,否则 (2) 的写回全丢)", m.calls)
	}
	// nudge 必须是【真的进了对话】的 user 回合,而不是内部标记。
	if !strings.Contains(m.seen[2], "写回") {
		t.Fatalf("第 3 次请求前没看到 nudge 文本,nudge 未真正注入:%q", m.seen[2])
	}
	// 写回工具确实被执行过(它的 tool_result 在终态里)。
	found := false
	for _, msg := range term.Messages {
		for _, b := range msg.Content {
			if b.Type == llm.BlockToolResult && strings.Contains(b.Content[0].Text, "RecordFact ok") {
				found = true
			}
		}
	}
	if !found {
		t.Fatal("收尾期写回工具从未执行;nudge 给了机会但没落地")
	}
}

// 上界:模型【一直只回纯文本】时,run 必须仍然终止,且只多花【一个】模型回合。
// 这条是"防无限循环"的证明:nudge 有硬上限 maxSettleProseNudges=1。
func TestF243ProseNudgeIsCappedAtOne(t *testing.T) {
	// 第 2、3 回合都是纯文本;若上限失效,模型调用次数会超过 3。
	m := &f243Model{turns: [][]llm.StreamEvent{
		toolTurn("m1", "RecordFact", `{}`), // 主阶段 → 撞 MaxTurns=1
		textTurn("prose-1"),                // 收尾:纯文本 → nudge
		textTurn("prose-2"),                // 收尾:又纯文本 → 必须结束
		textTurn("NEVER_REACHED"),
	}}
	in := QueryInput{
		Messages:       []llm.Message{llm.UserText("go")},
		Tools:          f243Registry(),
		PermissionMode: permission.ModeBypass,
		WorkingDir:     t.TempDir(),
		MaxTurns:       1,
		Settlement: &Settlement{
			Prompt:         "SETTLE",
			MaxTurns:       5,
			WritebackTools: []string{"RecordFact"},
			GraceBudget:    f243LongGrace,
		},
	}
	term := drain(t, in, QueryDeps{CallModel: m.call})

	if m.calls != 3 {
		t.Fatalf("model calls=%d, want 3(主 1 + 收尾 2);nudge 上限失效会无限循环", m.calls)
	}
	if term.Reason != ReasonMaxTurns {
		t.Fatalf("reason=%v, want %v", term.Reason, ReasonMaxTurns)
	}
	// 第二次纯文本必须照旧成为 run 的最终文本(与改动前同一出口)。
	if term.Text != "prose-2" {
		t.Fatalf("terminal text=%q, want %q(第二次纯文本应正常收尾)", term.Text, "prose-2")
	}
}

// 不变 ①:收尾期【已落地写回】后的纯文本,必须与改动前完全一致 —— 立即结束、无 nudge。
// 这保证健康的收尾不为这个守卫多付一个模型回合。
func TestF243ProseAfterWritebackEndsImmediately(t *testing.T) {
	m := &f243Model{turns: [][]llm.StreamEvent{
		toolTurn("m1", "RecordFact", `{}`), // 主阶段 → 撞 MaxTurns=1
		toolTurn("w1", "RecordFact", `{}`), // 收尾第 1 回合:写回落地
		textTurn("已写回并总结"),                 // 收尾第 2 回合:纯文本 → 应立即结束
		textTurn("NEVER_REACHED"),
	}}
	in := QueryInput{
		Messages:       []llm.Message{llm.UserText("go")},
		Tools:          f243Registry(),
		PermissionMode: permission.ModeBypass,
		WorkingDir:     t.TempDir(),
		MaxTurns:       1,
		Settlement: &Settlement{
			Prompt:         "SETTLE",
			MaxTurns:       5,
			WritebackTools: []string{"RecordFact"},
			GraceBudget:    f243LongGrace,
		},
	}
	term := drain(t, in, QueryDeps{CallModel: m.call})

	if m.calls != 3 {
		t.Fatalf("model calls=%d, want 3(写回已落地 ⇒ 纯文本照旧结束)", m.calls)
	}
	if term.Text != "已写回并总结" {
		t.Fatalf("terminal text=%q", term.Text)
	}
}

// 不变 ②:未声明 WritebackTools 的调用方(既有全部调用方的默认)行为逐字不变 ——
// 收尾期纯文本仍然立即结束整场。这是"不引入回归"的核心护栏。
func TestF243NoWritebackToolsKeepsOldBehavior(t *testing.T) {
	m := &f243Model{turns: [][]llm.StreamEvent{
		toolTurn("m1", "RecordFact", `{}`),
		textTurn("old-behavior"), // 无 WritebackTools ⇒ 不 nudge
		textTurn("NEVER_REACHED"),
	}}
	in := QueryInput{
		Messages:       []llm.Message{llm.UserText("go")},
		Tools:          f243Registry(),
		PermissionMode: permission.ModeBypass,
		WorkingDir:     t.TempDir(),
		MaxTurns:       1,
		Settlement:     &Settlement{Prompt: "SETTLE", MaxTurns: 5, GraceBudget: f243LongGrace},
	}
	term := drain(t, in, QueryDeps{CallModel: m.call})

	if m.calls != 2 {
		t.Fatalf("model calls=%d, want 2(未声明写回工具时纯文本必须立即结束)", m.calls)
	}
	if term.Text != "old-behavior" || term.Reason != ReasonMaxTurns {
		t.Fatalf("terminal=%q/%v", term.Text, term.Reason)
	}
}

// 不变 ③:非收尾期的纯文本行为完全不变(settling=false 根本不进这个分支)。
func TestF243MainPhaseProseUnchanged(t *testing.T) {
	m := &f243Model{turns: [][]llm.StreamEvent{
		toolTurn("m1", "RecordFact", `{}`),
		textTurn("done"), // 非收尾期:走原 ReasonCompleted 出口
	}}
	in := QueryInput{
		Messages:       []llm.Message{llm.UserText("go")},
		Tools:          f243Registry(),
		PermissionMode: permission.ModeBypass,
		WorkingDir:     t.TempDir(),
		MaxTurns:       5, // 不撞预算 ⇒ 永不进入收尾
		Settlement: &Settlement{
			Prompt:         "SETTLE",
			WritebackTools: []string{"RecordFact"},
			GraceBudget:    f243LongGrace,
		},
	}
	term := drain(t, in, QueryDeps{CallModel: m.call})

	if term.Reason != ReasonCompleted || term.Text != "done" {
		t.Fatalf("terminal=%q/%v;非收尾期纯文本必须仍以 completed 结束", term.Text, term.Reason)
	}
	if m.calls != 2 {
		t.Fatalf("model calls=%d, want 2(非收尾期不得触发收尾 nudge)", m.calls)
	}
}

// markSettleWritebacks 只认【成功】的写回结果:被拒绝/中断(error result)的写回不能
// 让守卫闭嘴 —— 那正是 F243 要救的场景("tool execution interrupted")。
func TestF243InterruptedWritebackDoesNotCount(t *testing.T) {
	uses := []llm.ContentBlock{{Type: llm.BlockToolUse, ID: "w1", Name: "RecordFact"}}
	errResult := []llm.ContentBlock{llm.ToolResultText("w1", "tool execution interrupted", true)}
	okResult := []llm.ContentBlock{llm.ToolResultText("w1", "ok", false)}

	l := &loop{in: QueryInput{Settlement: &Settlement{WritebackTools: []string{"RecordFact"}}}}
	l.markSettleWritebacks(errResult, uses)
	if l.settleWroteBack {
		t.Fatal("被中断的写回被计为已落地;守卫会在这唯一该救的场景里失效")
	}
	l.markSettleWritebacks(okResult, uses)
	if !l.settleWroteBack {
		t.Fatal("成功的写回未被记录;健康收尾会被多余 nudge")
	}
	// 非 WritebackTools 里的工具不算写回。
	l2 := &loop{in: QueryInput{Settlement: &Settlement{WritebackTools: []string{"RecordFact"}}}}
	l2.markSettleWritebacks([]llm.ContentBlock{llm.ToolResultText("b1", "ok", false)},
		[]llm.ContentBlock{{Type: llm.BlockToolUse, ID: "b1", Name: "Bash"}})
	if l2.settleWroteBack {
		t.Fatal("非写回工具被计为写回")
	}
}

// nudge 文本必须【不声称有工作未完成】—— harness 无法从纯文本区分「模型说完了」
// 与「模型漏了」。断言这一点，避免将来有人把措辞改成命令式而诱发编造（那会比
// 停滞更坏：报告是给客户看的）。
func TestF243NudgeTextStaysConditional(t *testing.T) {
	l := &loop{in: QueryInput{Settlement: &Settlement{
		WritebackTools: []string{"report_finding", "insert_assets", "record_fact"},
	}}}
	txt := l.settleProseNudgeText()
	// 必须给"我确实写完了"留出口，否则模型会为满足提示而硬凑。
	for _, must := range []string{"如果", "漏洞判定为 0 是合法结论", "report_finding"} {
		if !strings.Contains(txt, must) {
			t.Fatalf("nudge 文本缺 %q；措辞必须给「说完了」留出口：%q", must, txt)
		}
	}
	// 工具名必须来自调用方声明，而不是 harness 里第二份硬编码清单。
	for _, n := range []string{"insert_assets", "record_fact"} {
		if !strings.Contains(txt, n) {
			t.Fatalf("nudge 文本没带上声明的写回工具 %q：%q", n, txt)
		}
	}
}
