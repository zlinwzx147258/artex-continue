package harness

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"testing"

	"github.com/Autumn-27/norma/llm"
	"github.com/Autumn-27/norma/permission"
	"github.com/Autumn-27/norma/tool"
)

// =====================================================================
// R101 · harness 工具执行 goroutine 的 panic 逃逸（lambda 可 panic 的公共 API）
//
// execOne 的文档契约是「It never panics; failures become error results」，但
// 该契约只覆盖 t.Call 自身的返回路径：schema 校验、权限评估、
// t.IsReadOnly / t.IsConcurrencySafe / t.CheckPermissions、PreToolUse /
// PostToolUse 钩子全部在【执行工具的同一个 goroutine】上直接调用，没有任何
// 恢复点。
//
// 该 goroutine 由 streamExec.processQueue 的 `go e.run(t)` 启动（streaming.go），
// 其栈上没有调用方的 recover：server 侧的 guardPanic 只包 CoreTool.Call
// （agent/assembly.go），plannerLoop/workerLoop 也不恢复进程级 goroutine。
// 于是宿主的回调里一个 panic（nil map / 越界 / 第三方库）就是整进程死亡、
// 所有并行任务一起停摆 —— 正是 guardPanic 注释描述的「replays the same call
// and crashes again」，只是超出了它的覆盖范围。
//
// 本测试把宿主可注入的每一个回调都做成会 panic 的，断言：
//   - 进程不死（测试进程本身就是证据）；
//   - panic 转成该次调用的 tool error，模型能看见并换法；
//   - 同一次运行里【其它】工具照常完成（不是整轮连坐）。
// =====================================================================

// r101PanicTool 是一个会以指定回调 panic 的假工具；callPanics 控制 Call 自身。
type r101PanicTool struct {
	name         string
	callPanics   bool
	readOnlyPnc  bool
	safePnc      bool
	permPnc      bool
	schema       map[string]any
	calledMarker []string
}

func (t *r101PanicTool) Name() string { return t.name }
func (t *r101PanicTool) Description() string {
	return "r101 test tool"
}
func (t *r101PanicTool) Prompt() string { return "" }
func (t *r101PanicTool) InputSchema() map[string]any {
	if t.schema != nil {
		return t.schema
	}
	return map[string]any{"type": "object"}
}
func (t *r101PanicTool) IsReadOnly(json.RawMessage) bool {
	if t.readOnlyPnc {
		panic("r101: IsReadOnly panicked")
	}
	return true
}
func (t *r101PanicTool) IsConcurrencySafe(json.RawMessage) bool {
	if t.safePnc {
		panic("r101: IsConcurrencySafe panicked")
	}
	return true
}
func (t *r101PanicTool) CheckPermissions(context.Context, json.RawMessage, permission.Context) permission.Decision {
	if t.permPnc {
		panic("r101: CheckPermissions panicked")
	}
	return permission.Allowed()
}
func (t *r101PanicTool) Call(context.Context, json.RawMessage, *tool.ToolContext) (tool.Result, error) {
	if t.callPanics {
		var m map[string]int
		m["boom"] = 1 // nil map assignment — the classic nil-deref-class panic
	}
	return tool.Text("ok from " + t.name), nil
}

// r101Hooks panics in the lifecycle hooks the harness calls on the tool goroutine.
// The panic is scoped to panicOn so the sibling tool still exercises the SAME hook
// successfully — that isolates "this call failed" from "the hook is broken for
// everyone" and proves the failure stays per-call.
type r101Hooks struct {
	preOn, postOn string
}

func (h r101Hooks) PreToolUse(_ context.Context, name string, _ []byte) (bool, string, []byte) {
	if h.preOn != "" && h.preOn == name {
		panic("r101: PreToolUse panicked for " + name)
	}
	return false, "", nil
}
func (h r101Hooks) PostToolUse(_ context.Context, name string, _, _ []byte, _ bool) {
	if h.postOn != "" && h.postOn == name {
		panic("r101: PostToolUse panicked for " + name)
	}
}
func (h r101Hooks) Stop(context.Context, []llm.Message) (bool, []string, string) {
	return false, nil, ""
}

// r101RunTool 跑一轮「两个工具调用」的 turn，返回 terminal 与收集到的 tool_result。
// panic 的补充工具刻意调用安全工具（Concurrent=true）以外的第二条 safe 工具，
// 以证明「一个工具炸了，同轮其它工具仍完成」。
func r101RunTool(t *testing.T, bad, good tool.CoreTool, hooks HookRunner) (*Terminal, map[string]llm.ContentBlock) {
	t.Helper()
	// 两次 model turn：先发两个 tool_use，再以纯文本结束。
	m := &scriptedModel{turns: [][]llm.StreamEvent{
		{
			{Type: llm.SEToolUseStart, ToolID: "bad1", ToolName: bad.Name()},
			{Type: llm.SEToolInputJSON, Text: `{}`},
			{Type: llm.SEToolUseStart, ToolID: "good1", ToolName: good.Name()},
			{Type: llm.SEToolInputJSON, Text: `{}`},
			{Type: llm.SEMessageDelta, StopReason: "tool_use"},
			{Type: llm.SEMessageStop},
		},
		textTurn("done"),
	}}
	in := QueryInput{
		Messages:       []llm.Message{llm.UserText("go")},
		Tools:          tool.NewRegistry(bad, good),
		PermissionMode: permission.ModeBypass,
		WorkingDir:     t.TempDir(),
		Hooks:          hooks,
	}
	results := map[string]llm.ContentBlock{}
	var term *Terminal
	for ev, err := range Query(context.Background(), in, QueryDeps{CallModel: m.call}) {
		if err != nil {
			t.Fatalf("event err: %v", err)
		}
		switch ev.Kind {
		case KindToolResult:
			if ev.ToolResult != nil {
				results[ev.ToolResult.ToolUseID] = *ev.ToolResult
			}
		case KindResult:
			term = ev.Terminal
		}
	}
	if term == nil {
		t.Fatal("no terminal event")
	}
	return term, results
}

func r101ResultText(t *testing.T, results map[string]llm.ContentBlock, id string) string {
	t.Helper()
	blk, ok := results[id]
	if !ok {
		t.Fatalf("no tool_result for %s (results=%v)", id, results)
	}
	var b strings.Builder
	for _, c := range blk.Content {
		b.WriteString(c.Text)
	}
	return b.String()
}

// TestR101ToolCallPanicBecomesToolError 是本组主判据之一（Call 路径）。
// 修前：panic 逃出 execOne → 逃出 go e.run(t) → 整进程死（本测试进程直接崩）。
// 修后：转成该次调用的 tool error，同轮另一工具正常完成。
func TestR101ToolCallPanicBecomesToolError(t *testing.T) {
	bad := &r101PanicTool{name: "R101CallBoom", callPanics: true}
	good := &r101PanicTool{name: "R101CallFine"}
	term, results := r101RunTool(t, bad, good, nil)

	if term.Reason != ReasonCompleted {
		t.Fatalf("整轮不该被一个工具 panic 掉：terminal=%+v", term)
	}
	badRes := r101ResultText(t, results, "bad1")
	if !strings.Contains(badRes, "R101CallBoom") {
		t.Fatalf("panic 未转成指明工具名的 error result: %q", badRes)
	}
	if !results["bad1"].IsError {
		t.Fatalf("panic 结果必须带 IsError: %+v", results["bad1"])
	}
	goodRes := r101ResultText(t, results, "good1")
	if !strings.Contains(goodRes, "ok from R101CallFine") {
		t.Fatalf("同轮其它工具被连坐: %q", goodRes)
	}
}

// TestR101ToolMetadataPanicsBecomeToolErrors 覆盖 execOne 里在 Call 之外、但同在
// 工具 goroutine 上的宿主回调：IsConcurrencySafe / IsReadOnly / CheckPermissions。
// 只包 Call 的 guardPanic 完全够不到这四条路径。
func TestR101ToolMetadataPanicsBecomeToolErrors(t *testing.T) {
	cases := []struct {
		name string
		bad  *r101PanicTool
	}{
		{"IsConcurrencySafe", &r101PanicTool{name: "R101SafeBoom", safePnc: true}},
		{"IsReadOnly", &r101PanicTool{name: "R101ReadOnlyBoom", readOnlyPnc: true}},
		{"CheckPermissions", &r101PanicTool{name: "R101PermBoom", permPnc: true}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			good := &r101PanicTool{name: "R101MetaFine"}
			term, results := r101RunTool(t, tc.bad, good, nil)
			if term.Reason != ReasonCompleted {
				t.Fatalf("%s panic 掉了整轮：terminal=%+v", tc.name, term)
			}
			if got := r101ResultText(t, results, "bad1"); !strings.Contains(got, tc.bad.Name()) {
				t.Fatalf("%s panic 未转成 error result: %q", tc.name, got)
			}
			if got := r101ResultText(t, results, "good1"); !strings.Contains(got, "ok from R101MetaFine") {
				t.Fatalf("%s panic 连坐了同轮其它工具: %q", tc.name, got)
			}
		})
	}
}

// TestR101HookPanicsBecomeToolErrors 覆盖 PreToolUse / PostToolUse —— 宿主 Guard
// 的钩子在工具 goroutine 上直接调用，失控的 Guard 规则同样能打死整个进程。
// 钩子只对 bad 工具 panic（见 r101Hooks），所以 good 工具走的是同一条钩子代码但
// 不 panic —— 「同轮其它工具不受影响」由此成为有效判据。
func TestR101HookPanicsBecomeToolErrors(t *testing.T) {
	t.Run("PreToolUse", func(t *testing.T) {
		bad := &r101PanicTool{name: "R101PreBoom"}
		good := &r101PanicTool{name: "R101PreFine"}
		term, results := r101RunTool(t, bad, good, r101Hooks{preOn: bad.Name()})
		if term.Reason != ReasonCompleted {
			t.Fatalf("PreToolUse panic 掉了整轮：terminal=%+v", term)
		}
		if got := r101ResultText(t, results, "bad1"); !strings.Contains(got, bad.Name()) || !results["bad1"].IsError {
			t.Fatalf("PreToolUse panic 未转成指明工具名的 error result: %q", got)
		}
		if got := r101ResultText(t, results, "good1"); !strings.Contains(got, "ok from R101PreFine") {
			t.Fatalf("PreToolUse panic 连坐了同轮其它工具: %q", got)
		}
	})
	t.Run("PostToolUse", func(t *testing.T) {
		// PostToolUse 在工具返回后调用；panic 必须变成该工具的结果错误，而不是把
		// 整个 run 的 drain 打断（后者会让 loop 在 finish 里永久等一个不会来的结果）。
		bad := &r101PanicTool{name: "R101PostBoom"}
		good := &r101PanicTool{name: "R101PostFine"}
		term, results := r101RunTool(t, bad, good, r101Hooks{postOn: bad.Name()})
		if term.Reason != ReasonCompleted {
			t.Fatalf("PostToolUse panic 掉了整轮：terminal=%+v", term)
		}
		if got := r101ResultText(t, results, "bad1"); !strings.Contains(got, bad.Name()) || !results["bad1"].IsError {
			t.Fatalf("PostToolUse panic 未转成指明工具名的 error result: %q", got)
		}
		if got := r101ResultText(t, results, "good1"); !strings.Contains(got, "ok from R101PostFine") {
			t.Fatalf("PostToolUse panic 让同轮工具结果丢失或连坐: %q", got)
		}
	})
}

// ---------------------------------------------------------------------
// 顶层屏障：panic 发生在【循环自身的 goroutine】上（不是工具 goroutine），
// 即宿主注入的 Compactor 回调。宿主的 plannerLoop/workerLoop 就是这样调用
// harness.Query 的：迭代器体跑在【宿主自建 goroutine】上，其栈上没有任何
// recover —— 所以这里逃出去就是整进程死、所有并行任务一起停摆。
//
// 修后要求：Query 必须仍然交付一个终态事件（KindResult），让宿主走已有的
// 「运行失败」路径（意图 blocked / 任务可重试），而不是进程消失。
// ---------------------------------------------------------------------

// r101PanicCompactor 在 Pre 里 panic，模拟宿主侧上下文管理器/记录器的逻辑错误。
// panic 值取一个显式字符串（而非 runtime 生成的 nil-map 文案）：这样才能区分
// 「终态错误里带着真正的 panic 值」和「只是套了一句固定话术」。
type r101PanicCompactor struct{}

func (r101PanicCompactor) Pre(context.Context, []llm.Message, int) []llm.Message {
	panic("r101: compactor Pre panicked")
}
func (r101PanicCompactor) Reactive(context.Context, []llm.Message) ([]llm.Message, bool) {
	return nil, false
}
func (r101PanicCompactor) IsOverflow(error) bool { return false }

// TestR101LoopPanicStillYieldsTerminal 断言 panic 逃不出 Query：迭代器正常
// 结束并给出带错误的终态。修前：进程直接死于未恢复的 panic，本测试连 FAIL
// 都打印不出来。
func TestR101LoopPanicStillYieldsTerminal(t *testing.T) {
	m := &scriptedModel{turns: [][]llm.StreamEvent{textTurn("done")}}
	in := QueryInput{
		Messages:   []llm.Message{llm.UserText("go")},
		Compactor:  r101PanicCompactor{},
		WorkingDir: t.TempDir(),
	}
	var term *Terminal
	n := 0
	for ev, err := range Query(context.Background(), in, QueryDeps{CallModel: m.call}) {
		if err != nil {
			t.Fatalf("Query 不应把 panic 变成迭代器 error（宿主看到的是 error 而非终态）: %v", err)
		}
		n++
		if ev.Kind == KindResult {
			term = ev.Terminal
		}
	}
	if term == nil {
		t.Fatalf("panic 逃出 Query：没有交付终态事件（宿主将无从判断本次运行的结果），事件数=%d", n)
	}
	if term.Err == nil {
		t.Fatalf("终态必须携带错误，否则宿主会把一次崩溃当成正常完成: %+v", term)
	}
	if !strings.Contains(term.Err.Error(), "r101: compactor Pre panicked") {
		t.Fatalf("终态错误必须带上真正的 panic 值（否则等于把崩溃伪装成一句固定话术）: %v", term.Err)
	}
	if term.Reason != ReasonModelError {
		t.Fatalf("终态 reason 必须是宿主已分类的取值，得到 %q", term.Reason)
	}
}

// ---------------------------------------------------------------------
// 消费方循环体 panic 必须【原样重新抛出】。
//
// Go 的 range-over-func 契约：迭代器函数吞掉「消费方循环体」的 panic 会被运行时
// 判定为违规（"range function recovered a loop body panic and did not resume
// panicking"），原始 panic 值和栈都会被销毁。顶层的 recover 必须区分两种来源：
//   - 循环自身 panic → 转成终态事件（宿主要的是可诊断的终态，不是进程死）；
//   - 消费方循环体 panic → 重新抛出（不是我们的，不许吞）。
// 二者在 recover 处长得一样，靠 loop.inYield 区分。
// ---------------------------------------------------------------------

// TestR101ConsumerBodyPanicIsRepanicked 断言消费方自己的 panic 不被改写。
func TestR101ConsumerBodyPanicIsRepanicked(t *testing.T) {
	m := &scriptedModel{turns: [][]llm.StreamEvent{textTurn("done")}}
	in := QueryInput{
		Messages:   []llm.Message{llm.UserText("go")},
		WorkingDir: t.TempDir(),
	}
	sentinel := errors.New("r101: consumer body panic")
	var escaped any
	func() {
		defer func() { escaped = recover() }()
		for ev := range Query(context.Background(), in, QueryDeps{CallModel: m.call}) {
			_ = ev
			panic(sentinel) // 消费方循环体自己炸了
		}
	}()
	if escaped == nil {
		t.Fatal("消费方循环体的 panic 被吞掉了：迭代器违反了 range-over-func 契约")
	}
	if escaped != sentinel {
		t.Fatalf("panic 值必须原样传回（不得被替换成运行时违规错误）: %v", escaped)
	}
	if s, ok := escaped.(string); ok {
		t.Fatalf("panic 被运行时改写（说明 recover 后没有重新抛出）: %q", s)
	}
}

// TestR101InternalPanicIsConvertedNotRepanicked 是对照：循环自身的 panic 必须
// 被转成终态，绝不逃出去。两条测试一起把 inYield 的两种取值都钉住。
func TestR101InternalPanicIsConvertedNotRepanicked(t *testing.T) {
	m := &scriptedModel{turns: [][]llm.StreamEvent{textTurn("done")}}
	in := QueryInput{
		Messages:   []llm.Message{llm.UserText("go")},
		Compactor:  r101PanicCompactor{},
		WorkingDir: t.TempDir(),
	}
	escaped := false
	func() {
		defer func() {
			if recover() != nil {
				escaped = true
			}
		}()
		for range Query(context.Background(), in, QueryDeps{CallModel: m.call}) {
		}
	}()
	if escaped {
		t.Fatal("循环自身的 panic 逃到了消费方：宿主的每个循环 goroutine 都会因此打死整个进程")
	}
}
