package agent

import (
	"context"
	"fmt"
	"strings"
	"time"

	"github.com/Autumn-27/norma/harness"
	"github.com/Autumn-27/norma/llm"
)

// runTrace retains the latest tool call so an interrupted run can identify the
// operation that was still in flight.
//
// A single "last call" slot is not enough: the harness executes several tool_use
// blocks concurrently (bounded by a semaphore) and emits one tool_result per call,
// so start/done interleave. With one slot, a tool that already returned could be
// reported as "中断时正在执行的工具… 未返回结果" purely because its done() arrived
// after a sibling's start() — i.e. the trace blamed the wrong tool on an interrupt.
// inflight therefore tracks every call that has not returned yet, and the reported
// call is the newest one still running.
type runTrace struct {
	startedAt time.Time
	id        string // newest in-flight call (0 in-flight ⇒ last call that ran)
	name      string
	input     string
	at        time.Time
	pending   bool
	inflight  map[string]toolCall
}

// toolCall is one in-flight tool invocation kept for the interrupt report.
type toolCall struct {
	name  string
	input string
	at    time.Time
}

func (t *runTrace) start(id, name, input string) {
	if t.inflight == nil {
		t.inflight = map[string]toolCall{}
	}
	now := time.Now()
	t.inflight[id] = toolCall{name: name, input: input, at: now}
	t.id, t.name, t.input, t.at, t.pending = id, name, input, now, true
}

func (t *runTrace) done(id string) {
	if t.inflight == nil {
		if id == t.id {
			t.pending = false
		}
		return
	}
	delete(t.inflight, id)
	// Re-point the report at the newest call still running; when none is left the
	// last completed call stays on display (with pending=false).
	var newest string
	var latest toolCall
	for cid, c := range t.inflight {
		if newest == "" || c.at.After(latest.at) {
			newest, latest = cid, c
		}
	}
	t.pending = newest != ""
	if newest != "" {
		t.id, t.name, t.input, t.at = newest, latest.name, latest.input, latest.at
	}
}

var reasonHint = map[harness.TerminalReason]string{
	harness.ReasonCompleted:         "模型正常结束了本轮，但没有留下文字总结；事实和资产以本轮工具调用记录为准",
	harness.ReasonMaxTurns:          "达到步数上限(MaxTurns)：SDK 已执行收尾并写回事实和资产，意图会标记为 exhausted，供规划者换方向继续，而不是作为失败处理",
	harness.ReasonTimeout:           "达到单次运行的墙钟预算(MaxDuration)：到点会打断在跑的工具并就地进收尾，把已识别的事实和资产写回，意图会标记为 exhausted",
	harness.ReasonModelError:        "模型或 API 调用失败（网络、鉴权、限流、供应商 5xx 等），重试用尽后意图标记为 blocked——传输层故障导致这条意图基本没真正探成；查其执行过程（get_worker_trace）后再决定重派或换法",
	harness.ReasonBlockingLimit:     "上下文长度达到硬上限，请求在发出前被拦截；应收窄意图粒度或压缩工具返回",
	harness.ReasonPromptTooLong:     "提示词过长且上下文压缩重试已经用尽，无法继续执行",
	harness.ReasonImageError:        "当前模型不支持本轮多模态内容；请切换支持视觉的模型或避免工具返回图片",
	harness.ReasonStopHookPrevented: "Stop 钩子阻止本轮结束，随后未能继续；请检查任务 Guard 规则是否过严",
	harness.ReasonHookStopped:       "工具或钩子主动停止继续执行，例如越界目标或禁用命令；请检查最后一条 tool_result 的拦截说明",
	harness.ReasonAbortedStreaming:  "运行在模型输出流式生成阶段被取消",
	harness.ReasonAbortedTools:      "运行在工具执行阶段被取消",
}

// terminalText renders a terminal event with no final text into a compact summary
// and a Markdown detail block.
func terminalText(ctx context.Context, term *harness.Terminal, tr *runTrace) (string, string) {
	reason := term.Reason
	aborted := reason == harness.ReasonAbortedStreaming || reason == harness.ReasonAbortedTools
	// Prompt may return ctx.Err directly without a terminal event. Preserve the
	// cancellation cause instead of falling back to an empty/unknown terminal reason.
	if reason == "" && ctx.Err() != nil {
		aborted = true
	}

	var sum string
	if aborted {
		_, short, _, ok := AbortReason(ctx)
		if !ok {
			short = "未能取得取消原因"
		}
		stage := "执行过程中"
		switch reason {
		case harness.ReasonAbortedStreaming:
			stage = "模型输出阶段"
		case harness.ReasonAbortedTools:
			stage = "工具执行阶段"
		}
		sum = "（运行被中断：" + short + "；停在" + stage + progressSuffix(term, tr) + "，未完成）"
	} else if reason == harness.ReasonMaxTurns || reason == harness.ReasonTimeout {
		sum = "（达到运行预算上限(" + string(reason) + ")，已收尾写回事实" + progressSuffix(term, tr) + "；本次无文字总结）"
	} else {
		// R400 · 摘要里**不再**内联 hint。
		//
		// 生产截图（2026-11-24 20:49）显示 model_error 的 74 字提示被完整打印两次：
		// 一次在这里的 `sum`，一次在下面 `- **终态**: ... - <hint>` 那行。
		// 阅读体验上像故障复读，而且把「摘要」撑成两段几乎相同的长文本。
		//
		// 结构上摘要只该说「谁、什么终态」，细节交给下面的字段列表 —— 那里 hint
		// 本来就有完整位置，且与 `底层错误` / `可能是模型不支持视觉` 并列排版。
		sum = "（无文字总结，终态 " + terminalReasonLabel(reason, ctx) + "）"
	}

	var b strings.Builder
	b.WriteString(sum)
	b.WriteString("\n\n")
	displayReason := terminalReasonLabel(reason, ctx)
	fmt.Fprintf(&b, "- **终态**: `%s` - %s\n", displayReason, terminalReasonHint(reason, ctx))
	if sym := visionSupportHint(reason, term); sym != "" {
		fmt.Fprintf(&b, "- **可能是模型不支持视觉**: %s\n", sym)
	}
	if aborted {
		code, _, why, ok := AbortReason(ctx)
		if ok {
			fmt.Fprintf(&b, "- **中断原因** (`%s`): %s\n", code, why)
		} else {
			b.WriteString("- **中断原因**: 无法取得；取消方可能没有通过 context.WithCancelCause 附加具名原因\n")
		}
	}
	if term.Err != nil {
		fmt.Fprintf(&b, "- **底层错误**: `%v`\n", term.Err)
	}
	if aborted && strings.TrimSpace(term.Text) != "" {
		b.WriteString("- **取消前已生成的部分输出**:\n\n")
		b.WriteString(term.Text)
		b.WriteString("\n\n")
	}
	if term.Turns > 0 {
		fmt.Fprintf(&b, "- **已执行**: %d 轮模型回合\n", term.Turns)
	}
	if !tr.startedAt.IsZero() {
		fmt.Fprintf(&b, "- **本次运行耗时**: %s\n", roundDur(time.Since(tr.startedAt)))
	}
	if u := term.Usage; u.InputTokens+u.OutputTokens+u.CacheReadTokens+u.CacheWriteTokens > 0 {
		fmt.Fprintf(&b, "- **累计 token**: 输入 %d / 输出 %d / 缓存读 %d / 缓存写 %d\n",
			u.InputTokens, u.OutputTokens, u.CacheReadTokens, u.CacheWriteTokens)
	}
	if tr.name == "" {
		b.WriteString("- **工具调用**: 本次运行还没有发出工具调用就结束了\n")
	} else if tr.pending {
		fmt.Fprintf(&b, "- **中断时正在执行的工具**: `%s`（已运行 %s，**未返回结果**）\n\n  ```json\n  %s\n  ```\n",
			tr.name, roundDur(time.Since(tr.at)), firstLine(tr.input, 300))
	} else {
		fmt.Fprintf(&b, "- **中断前最后一个工具**: `%s`（已正常返回）\n", tr.name)
	}
	return sum, b.String()
}

// visionSupportHint returns an operator note when the terminal failure looks like
// the model refusing image content, else "". Keyed on the ERROR TEXT and only for
// reason values that carry a provider failure: an unrelated "not supported" in a
// completed run's error must not produce a vision diagnosis.
//
// Why this exists (R88): images reach the model only through Read returning an
// image content block, so a text-only model answers the NEXT request with a 400
// like "Invalid content type. image_url is only supported by certain models."
// Nothing classified that, so the run terminalised as ReasonModelError and the
// operator read model_error's own hint — "网络、鉴权、限流、供应商 5xx…" — which
// points at the transport and says nothing about vision. The single model-friendly
// sentence for this case (reasonHint[harness.ReasonImageError]) is unreachable:
// grep shows no producer for ReasonImageError anywhere in the repo, and
// harness/query.go's only finish() calls that can carry a stream error use
// ReasonModelError / ReasonPromptTooLong. Recognising the text here is what makes
// the existing operator-facing explanation actually appear.
//
// F380 · 本函数此前自带一份 subject/reject 正则副本，与 llm.IsVisionRefusal 各自
// 演化。F379 修掉那两处双向缺陷（`content type`/`image type` 是 FORMAT 词，却被当成
// 模态证据 ⇒ 一句话同时满足两半；而 `image not supported` 这类最典型的措辞反而一个都
// 匹配不上）时，这里被明确留在写域之外 —— 于是同一个报错在「模型是否真的不支持视觉」
// 上会有两个不同答案：wire 层学会了不支持，而运维看到的诊断说不是视觉问题（或反之）。
// 现在只有一份实现：本函数把判定整体委托给 llm.IsVisionRefusal，自己只负责
// ①门控终态（只有携带供应商失败的 reason 才谈视觉）②组织给人看的中文说明。
// 两个词表不再各自维护，也就不可能再分叉。
func visionSupportHint(reason harness.TerminalReason, term *harness.Terminal) string {
	if term == nil || term.Err == nil {
		return ""
	}
	switch reason {
	case harness.ReasonModelError, harness.ReasonImageError:
	default:
		return ""
	}
	if !llm.IsVisionRefusal(term.Err) {
		return ""
	}
	// R384 P2-2 · 只举**真正决定判定**的措辞。
	//
	// 旧文案写「如 image_url / content type 不被支持」，但 llm/vision.go 的
	// visionRejectRe 刻意**不含** `content type`：它是 FORMAT 词，把它当证据会让
	// 「一句话同时满足两半」（F379 修掉的假阳性）。于是文案与判据分叉 —— 运维照着
	// grep `content type`，命中的恰恰是判据明确判为**非视觉**的那些报错
	// （`invalid content type for tool_result block`、`application/json`）。
	// 诊断说明必须与它自己的判据用同一套词，否则它就是在制造新的错误方向。
	return "本轮把图片发给了模型，而该模型的报错正是拒绝图片内容（如 image_url 不被支持、" +
		"image not supported、this model does not support images）。" +
		"这通常意味着当前模型不具备视觉能力——请切换到支持视觉的模型，或在该任务上避免让 Read 打开图片。" +
		"（原始报错见下方「底层错误」）"
}

// terminalReasonLabel names the terminal state. An empty reason only means
// "cancelled" when the context really was cancelled; otherwise no terminal event
// arrived at all, and labelling that "context_canceled" sends whoever reads the
// trace hunting for a cancellation that never happened.
func terminalReasonLabel(reason harness.TerminalReason, ctx context.Context) string {
	if reason != "" {
		return string(reason)
	}
	if ctx != nil && ctx.Err() != nil {
		return "context_canceled"
	}
	return "no_terminal_event"
}

func terminalReasonHint(reason harness.TerminalReason, ctx context.Context) string {
	if hint := reasonHint[reason]; hint != "" {
		return hint
	}
	if reason == "" {
		if ctx != nil && ctx.Err() != nil {
			return "运行的 context 已取消，但底层没有产生 Terminal 事件"
		}
		return "底层没有产生 Terminal 事件，且运行的 context 未被取消；请检查 harness 是否吞掉了本次运行的终态"
	}
	return "未知终态；harness 可能新增了 TerminalReason，请补充 reasonHint"
}

func progressSuffix(term *harness.Terminal, tr *runTrace) string {
	var parts []string
	if term.Turns > 0 {
		parts = append(parts, fmt.Sprintf("%d 轮", term.Turns))
	}
	if !tr.startedAt.IsZero() {
		parts = append(parts, roundDur(time.Since(tr.startedAt)))
	}
	if len(parts) == 0 {
		return ""
	}
	return "，已运行 " + strings.Join(parts, " / ")
}

func roundDur(d time.Duration) string {
	switch {
	case d < time.Minute:
		return d.Round(100 * time.Millisecond).String()
	case d < time.Hour:
		return d.Round(time.Second).String()
	default:
		return d.Round(time.Minute).String()
	}
}
