package agent

import (
	"context"
	"iter"
	"reflect"
	"strings"
	"testing"
	"text/template"
	"text/template/parse"
	"time"

	"github.com/Autumn-27/artex/db"
	"github.com/Autumn-27/norma/llm"
)

// ---- R60: 库内模板在对话渲染路径下渲染失败（静默回退） ----

// templateVarNames returns the distinct top-level {{.X}} field names a template
// references. Mirrors server.templateFields (which is package-private there) so the
// agent-side contract test can extract them without exporting anything.
func templateVarNames(t *testing.T, tmpl string) []string {
	t.Helper()
	parsed, err := template.New("p").Parse(tmpl)
	if err != nil {
		t.Fatalf("内置模板自身语法错误: %v", err)
	}
	seen := map[string]bool{}
	var out []string
	for _, tt := range parsed.Templates() {
		if tt.Tree == nil || tt.Tree.Root == nil {
			continue
		}
		for _, node := range tt.Tree.Root.Nodes {
			walkPipeFields(node, seen, &out)
		}
	}
	return out
}

func walkPipeFields(node parse.Node, seen map[string]bool, out *[]string) {
	switch n := node.(type) {
	case *parse.ActionNode:
		addPipeFields(n.Pipe, seen, out)
	case *parse.IfNode:
		addPipeFields(n.Pipe, seen, out)
		walkListNode(n.List, seen, out)
		walkListNode(n.ElseList, seen, out)
	case *parse.RangeNode:
		addPipeFields(n.Pipe, seen, out)
		walkListNode(n.List, seen, out)
		walkListNode(n.ElseList, seen, out)
	case *parse.WithNode:
		addPipeFields(n.Pipe, seen, out)
		walkListNode(n.List, seen, out)
		walkListNode(n.ElseList, seen, out)
	case *parse.ListNode:
		walkListNode(n, seen, out)
	}
}

func walkListNode(l *parse.ListNode, seen map[string]bool, out *[]string) {
	if l == nil {
		return
	}
	for _, child := range l.Nodes {
		walkPipeFields(child, seen, out)
	}
}

func addPipeFields(p *parse.PipeNode, seen map[string]bool, out *[]string) {
	if p == nil {
		return
	}
	for _, cmd := range p.Cmds {
		for _, arg := range cmd.Args {
			if f, ok := arg.(*parse.FieldNode); ok && len(f.Ident) > 0 && !seen[f.Ident[0]] {
				seen[f.Ident[0]] = true
				*out = append(*out, f.Ident[0])
			}
		}
	}
}

// chatPathVars must be exactly the variable set chatSystem hands to the renderer.
// Kept as a helper so the contract test and the production path cannot drift: it
// builds the same zero-valued struct chatSystem builds.
func chatPathVars(dataDir string) chatVars {
	return chatVars{DataDir: dataDir, Now: nowStr()}
}

// TestChatPathRendersEveryBuiltinSeed is the R60 regression: the conversation
// render path must be able to render every built-in agent's seeded template.
//
// RED (before the fix): chatVars carried only {DataDir, Now}, so planner's and
// mainagent's seeded bodies — both of which reference {{.Goal}} — failed with
// `can't evaluate field Goal in type agent.chatVars` and were silently replaced by
// DefaultAssistantPrompt on every single turn.
// GREEN: the union of the declared catalogs renders them.
func TestChatPathRendersEveryBuiltinSeed(t *testing.T) {
	for key, tmpl := range BuiltinPromptSeeds() {
		t.Run(key, func(t *testing.T) {
			if _, err := renderTmpl(tmpl, chatPathVars("/data")); err != nil {
				t.Fatalf("agent=%s 的库内模板在对话渲染路径下渲染失败（会静默回退内置默认，定制提示词失效）: %v", key, err)
			}
		})
	}
}

// TestChatVarsCoverEveryTemplateField pins the contract behind the fix: every
// {{.X}} any built-in seed references must be a field of chatVars, or the chat path
// will fail that template and silently degrade. Catches a future template that adds
// a variable without the chat-path struct gaining it — the exact regression class
// R60 belongs to.
func TestChatVarsCoverEveryTemplateField(t *testing.T) {
	fields := map[string]bool{}
	rt := reflect.TypeOf(chatVars{})
	for i := 0; i < rt.NumField(); i++ {
		fields[rt.Field(i).Name] = true
	}
	// Global runtime vars the chat path also fills; declared in server.globalPromptVars.
	fields["Now"] = true
	fields["DataDir"] = true

	for key, tmpl := range BuiltinPromptSeeds() {
		for _, name := range templateVarNames(t, tmpl) {
			if !fields[name] {
				t.Errorf("agent=%s 的库内模板引用了 {{.%s}}，但对话渲染路径的变量表(chatVars)没有该字段 —— 该模板会渲染失败并静默回退", key, name)
			}
		}
	}
}

// TestChatVarsIdenticalForAnyAgentKey guards the reason the union exists: a
// conversation row may carry ANY agent key (server.runConversationSync passes
// c.AgentKey straight through), so the chat path cannot assume "conversational
// agent" and must expose one variable set that covers them all.
func TestChatVarsIdenticalForAnyAgentKey(t *testing.T) {
	prev := PromptOverride
	defer func() { PromptOverride = prev }()

	for key, tmpl := range BuiltinPromptSeeds() {
		// A conversation bound to this key must render ITS OWN seeded template, not
		// a fallback: assert the rendered body actually is that template's output.
		PromptOverride = func(k string) (string, bool) {
			if k == key {
				return tmpl, true
			}
			return "", false
		}
		out, info := chatSystemReport(key, "/data", "/work")
		if info.Degraded() {
			t.Fatalf("agent=%s 的库内模板被判为降级（定制提示词未生效）: dbErr=%v defErr=%v", key, info.DBErr, info.DefErr)
		}
		if !strings.HasPrefix(out, strings.SplitN(tmpl, "{{", 2)[0]) {
			t.Fatalf("agent=%s 的对话系统提示词不是其库内模板渲染结果（疑似回退到 DefaultAssistantPrompt）", key)
		}
		if strings.Contains(out, DefaultAssistantPrompt) {
			t.Fatalf("agent=%s 回退到了 DefaultAssistantPrompt，定制提示词失效", key)
		}
	}
}

// ---- 让失败可见：渲染降级必须有可消费的可见信号 ----

// TestChatSystemReportFlagsDegradeClass verifies the three outcomes are
// distinguishable, so a caller can report the right one (and a plain chat turn
// with a healthy template reports nothing at all).
func TestChatSystemReportFlagsDegradeClass(t *testing.T) {
	prev := PromptOverride
	defer func() { PromptOverride = prev }()

	// 1) healthy stored template → not degraded, used verbatim.
	PromptOverride = func(string) (string, bool) { return "健康 {{.DataDir}}", true }
	if out, info := chatSystemReport("whatever", "/data", "/w"); info.Degraded() {
		t.Fatalf("健康模板不应判降级: %+v", info)
	} else if !strings.HasPrefix(out, "健康 /data") {
		t.Fatalf("健康模板未被采用: %q", out)
	}

	// 2) broken stored template → degraded, fallback used, reason retained.
	PromptOverride = func(string) (string, bool) { return "引用了不存在的变量：{{.Bogus}}", true }
	out, info := chatSystemReport("whatever", "/data", "/w")
	if !info.FromDB || !info.DBBroken || info.DBErr == nil {
		t.Fatalf("库内模板渲染失败未被标记: %+v", info)
	}
	if info.DefBroken {
		t.Fatalf("内置默认模板本身可渲染，不应标记为 DefBroken: %+v", info)
	}
	if !strings.Contains(out, DefaultAssistantPrompt) {
		t.Fatalf("渲染失败后应回退 DefaultAssistantPrompt: %q", out)
	}

	// 3) no stored template → not degraded (nothing was lost).
	PromptOverride = nil
	if _, info := chatSystemReport("whatever", "/data", "/w"); info.Degraded() {
		t.Fatalf("无库内模板时不存在降级: %+v", info)
	}
}

// TestPromptDegradeNoticeIsActionable verifies the user-facing notice names the
// agent, the concrete template error, and where to fix it — a bare "回退内置默认"
// leaves the operator unable to act.
func TestPromptDegradeNoticeIsActionable(t *testing.T) {
	prev := PromptOverride
	defer func() { PromptOverride = prev }()
	PromptOverride = func(string) (string, bool) { return "坏模板 {{.Bogus}}", true }

	_, info := chatSystemReport("planner", "/data", "/w")
	summary, detail := PromptDegradeNotice(info)
	if summary == "" || detail == "" {
		t.Fatalf("降级必须产出可见提示，得到 %q / %q", summary, detail)
	}
	for _, want := range []string{"planner", "Bogus", "系统 → Agent"} {
		if !strings.Contains(detail, want) {
			t.Errorf("降级详情应包含 %q 以便定位修复，实际: %q", want, detail)
		}
	}
	if !strings.Contains(summary, "定制提示词未生效") {
		t.Errorf("摘要应点明定制提示词未生效，实际: %q", summary)
	}

	// A healthy render must NOT produce a notice (no false alarms).
	PromptOverride = func(string) (string, bool) { return "健康 {{.Now}}", true }
	if s, d := PromptDegradeNotice(RenderInfo{AgentKey: "planner"}); s != "" || d != "" {
		t.Fatalf("未降级不应产出提示: %q / %q", s, d)
	}
}

// f105Provider is a minimal always-succeeding provider, so Chat can run a full
// turn and we can observe the activities it emits.
type f105Provider struct{}

func (f105Provider) Stream(_ context.Context, _ llm.CompletionRequest) iter.Seq2[llm.StreamEvent, error] {
	return func(yield func(llm.StreamEvent, error) bool) {
		if !yield(llm.StreamEvent{Type: llm.SEMessageStart}, nil) {
			return
		}
		if !yield(llm.StreamEvent{Type: llm.SETextDelta, Text: "ok"}, nil) {
			return
		}
		if !yield(llm.StreamEvent{Type: llm.SEMessageDelta, StopReason: "end_turn"}, nil) {
			return
		}
		yield(llm.StreamEvent{Type: llm.SEMessageStop}, nil)
	}
}

func (p f105Provider) Complete(ctx context.Context, req llm.CompletionRequest) (llm.Message, string, llm.Usage, error) {
	acc := llm.NewAccumulator()
	for ev, err := range p.Stream(ctx, req) {
		if err != nil {
			return llm.Message{}, "", llm.Usage{}, err
		}
		acc.Add(ev)
	}
	return acc.Message(), acc.StopReason, acc.Usage, nil
}

// TestChatEmitsPromptDegradeNoticeToActivity is the "make the failure visible"
// half of the fix: a render degradation must reach the conversation's own activity
// stream — the surface the user actually reads — not just the backend log.
func TestChatEmitsPromptDegradeNoticeToActivity(t *testing.T) {
	prev := PromptOverride
	defer func() { PromptOverride = prev }()
	PromptOverride = func(string) (string, bool) { return "坏模板 {{.Bogus}}", true }

	dir := t.TempDir()
	ca := NewChatAgent(f105Provider{}, "fixture", dir, nil, 1000)
	ca.SetNonStreaming(func() bool { return true })

	var acts []db.Activity
	if _, err := ca.Chat(context.Background(), "planner", "conv-1", "hi", 4, 2*time.Minute, false,
		func(a db.Activity) { acts = append(acts, a) }); err != nil {
		t.Fatalf("Chat 失败: %v", err)
	}

	found := false
	for _, a := range acts {
		if a.IsError && strings.Contains(a.Summary, "定制提示词未生效") {
			found = true
			if !strings.Contains(a.Detail, "Bogus") {
				t.Errorf("可见提示应带上具体模板错误，实际: %q", a.Detail)
			}
			if a.Worker != "planner" {
				t.Errorf("提示应归属触发它的 agent，实际 worker=%q", a.Worker)
			}
		}
	}
	if !found {
		t.Fatalf("库内模板渲染失败未在活动流中暴露（用户无从得知定制提示词没生效），activities=%+v", acts)
	}
}

// TestChatEmitsNoNoticeWhenPromptHealthy is the negative control: a healthy turn
// must not emit an error notice, or the signal becomes noise users learn to ignore.
func TestChatEmitsNoNoticeWhenPromptHealthy(t *testing.T) {
	prev := PromptOverride
	defer func() { PromptOverride = prev }()
	PromptOverride = func(string) (string, bool) { return "健康模板 {{.DataDir}}", true }

	dir := t.TempDir()
	ca := NewChatAgent(f105Provider{}, "fixture", dir, nil, 1000)
	ca.SetNonStreaming(func() bool { return true })

	var acts []db.Activity
	if _, err := ca.Chat(context.Background(), "whatever", "conv-2", "hi", 4, 2*time.Minute, false,
		func(a db.Activity) { acts = append(acts, a) }); err != nil {
		t.Fatalf("Chat 失败: %v", err)
	}
	for _, a := range acts {
		if strings.Contains(a.Summary, "定制提示词未生效") {
			t.Fatalf("健康模板不应报降级，实际: %+v", a)
		}
	}
}
