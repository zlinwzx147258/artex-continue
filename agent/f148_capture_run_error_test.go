package agent

// F148 · goals 拆解路径不再吞掉 captureRun 的失败信号（OCR #15 / R87 ⑤）。
//
// 修复前：`captureRun(...)` 被当作裸语句调用，三个返回值（最终文本、终止原因、error）
// 全部丢弃，调用点这一层不留任何痕迹。
//
// **不要把危害说过重**：captureRun 失败时仍会 emit 一条 IsError 的 result 活动，
// 所以 emit != nil 时 UI 的活动流看得见失败。真正缺的是：
//   - emit == nil（DecomposeGoals 的导出用法）时整条 run 零记录；
//   - 服务端日志里没有一行，运维无法 grep 到「这次拆解 LLM 挂了」；
//   - max_turns 耗尽那条活动 IsError=false，看着像正常收尾（下面单独用例锁定它）。
//
// 修复后：非正常终止（runErr != nil，或 terminal != completed）在 agent 日志里留一条
// 可查的线。控制流**不变** —— 下游 createGoals 对「LLM 无产出」仍走原始目标兜底。
//
// 关键对照：两个用例的 provider 逐字相同，唯一差别是**是否硬失败**，因此断言的是
// 「日志确实由失败触发」，而不是无条件打印。

import (
	"bytes"
	"context"
	"log"
	"strings"
	"testing"

	"github.com/Autumn-27/artex/db"
	"github.com/Autumn-27/norma/llm"
)

// f148CaptureGoalsLog runs the real decomposer over a scripted provider and
// returns everything the agent logger emitted.
//
// ts/as are nil on purpose: the goals toolset then returns "未启用" for
// set_goals, and DecomposeGoalsWithProvider returns right after the LLM run.
// That keeps this an observable-behaviour test of the captureRun call site with
// no database and no real upstream.
func f148CaptureGoalsLog(t *testing.T, prov llm.Provider) string {
	t.Helper()
	var buf bytes.Buffer
	prevOut := log.Writer()
	prevFlags := log.Flags()
	log.SetOutput(&buf)
	log.SetFlags(0)
	defer func() {
		log.SetOutput(prevOut)
		log.SetFlags(prevFlags)
	}()

	if _, err := DecomposeGoalsWithProvider(context.Background(), prov, t.TempDir(),
		"拿下目标站点", "背景描述", nil, nil, 0, false, 0, nil); err != nil {
		// 兜底路径仍是 (nil, nil)：拆解失败不该在这里变成函数级 error，
		// 否则调用方会跳过「原始目标」兜底，任务连一个 goal 节点都没有。
		t.Fatalf("拆解路径不应向外抛 error（兜底写入依赖这一点）: %v", err)
	}
	return buf.String()
}

// 失败路径必须在**日志**里留下可查的记录（修复前这里是空日志；Activity 走的是 DB，不是日志流）。
func TestF148GoalsDecomposeLogsProviderFailure(t *testing.T) {
	p := &r87FakeProvider{fn: func(_ int, _ context.Context, yield func(llm.StreamEvent, error) bool) {
		// 与 R87 的网关故障同形：provider 在任何输出前就报错。
		yield(llm.StreamEvent{}, errR87("gateway 500 MissingSessionID"))
	}}

	out := f148CaptureGoalsLog(t, p)
	if !strings.Contains(out, "目标拆解 LLM 未正常结束") {
		t.Fatalf("provider 硬失败未在日志留下记录（调用点丢弃 error 的直接后果）:\n%s", out)
	}
	if !strings.Contains(out, "gateway 500 MissingSessionID") {
		t.Fatalf("日志丢了底层错误文本，运维无法定位根因:\n%s", out)
	}
	if !strings.Contains(out, "model_error") {
		t.Fatalf("日志应带上终止原因(terminal)，否则「超时」与「网关拒绝」不可区分:\n%s", out)
	}
}

// OCR #15 原文点名的「达到 MaxTurns」是一条**不带 error** 的失败路径：
// harness 在回合预算耗尽时 finish(ReasonMaxTurns, nil, "")，所以只判断 runErr != nil
// 会漏掉它。这里让 provider 每回合都请求工具调用（永远不会 end_turn），把 8 个回合烧光。
func TestF148GoalsDecomposeLogsMaxTurnsExhaustion(t *testing.T) {
	p := &r87FakeProvider{fn: func(_ int, _ context.Context, yield func(llm.StreamEvent, error) bool) {
		r87ToolCall("tu-1", "set_goals", `{"goals":[{"text":"唯一目标"}]}`)(yield)
	}}

	out := f148CaptureGoalsLog(t, p)
	if !strings.Contains(out, "目标拆解 LLM 未正常结束") {
		t.Fatalf("MaxTurns 耗尽未被记录（此路径 err == nil，只看 error 会整条漏掉）:\n%s", out)
	}
	if !strings.Contains(out, "max_turns") {
		t.Fatalf("日志应带 terminal=max_turns 以便区分「回合用尽」与「provider 硬失败」:\n%s", out)
	}
}

// 这条用例把「危害到底有多大」钉死，防止后续有人（或我自己）把它说过重：
// captureRun 失败时**仍会** emit 一条 IsError 的 result 活动，Detail 里带底层错误。
// 也就是说 emit != nil 时 UI 活动流看得见；缺的是日志（本文件上面两条）与
// emit == nil 的零记录场景。
func TestF148GoalsDecomposeStillEmitsResultActivityOnFailure(t *testing.T) {
	var acts []db.Activity
	p := &r87FakeProvider{fn: func(_ int, _ context.Context, yield func(llm.StreamEvent, error) bool) {
		yield(llm.StreamEvent{}, errR87("gateway 500 MissingSessionID"))
	}}
	if _, err := DecomposeGoalsWithProvider(context.Background(), p, t.TempDir(),
		"拿下目标站点", "背景描述", nil, nil, 0, false, 0,
		func(a db.Activity) { acts = append(acts, a) }); err != nil {
		t.Fatalf("拆解失败不应变成函数级 error: %v", err)
	}

	var failed int
	for _, a := range acts {
		if a.Kind == "result" && a.IsError {
			failed++
			if !strings.Contains(a.Detail, "gateway 500 MissingSessionID") {
				t.Fatalf("result 活动应带上底层错误文本，供 UI 定位:\n%s", a.Detail)
			}
		}
	}
	if failed != 1 {
		t.Fatalf("期望恰好 1 条 IsError 的 result 活动（危害被夸大的话这条会挂）, got %d", failed)
	}
}

// 反向对照：正常收尾不得触发这条日志，否则它就是个只会刷屏的噪声源。
func TestF148GoalsDecomposeQuietOnNormalCompletion(t *testing.T) {
	p := &r87FakeProvider{fn: func(_ int, _ context.Context, yield func(llm.StreamEvent, error) bool) {
		r87Text("我先看看目标。(未调用 set_goals)", "end_turn")(yield)
	}}

	out := f148CaptureGoalsLog(t, p)
	if strings.Contains(out, "目标拆解 LLM 未正常结束") {
		t.Fatalf("正常收尾被误报为失败（日志会变成噪声）:\n%s", out)
	}
}
