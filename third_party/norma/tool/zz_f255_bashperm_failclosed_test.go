package tool

// F255: bashPermissions 的 fail-open —— 入参 JSON 解析失败时破坏性命令闸门失效。
//
// 缺陷（R312 确证）：bash.go:80 `_ = json.Unmarshal(input, &in)` 吞掉错误。
// Go 的 json.Unmarshal 在语法错误上是 fail-fast 且【不】填充字段，于是 in.Command
// 退化成 ""，四个 catastrophicBash 正则全部不匹配 ⇒ 返回 AskUser 而不是 Denied。
// 在 permission.Evaluate 里，Ask 只在 Stage 4 才生效，而 Stage 2 的 ModeBypass
// 直接返回 Allowed()：ARTEX 全部六个 agent 入口都是 ModeBypass（agent/chat.go:262
// 等），所以 Ask → Allow 是一条真实的放行路径，而非仅理论。
//
// 期望（fail-closed）：解析失败 ⇒ Deny；解析成功但无 command ⇒ Deny；
// 解析成功且命令不匹配规则 ⇒ Ask（正常路径不变）。

import (
	"context"
	"encoding/json"
	"strings"
	"testing"

	"github.com/Autumn-27/norma/permission"
)

// f255DestructiveInputs 是几种能让 json.Unmarshal 失败、同时正文里含破坏性命令的入参。
// 半截入参是最现实的来源：流式工具调用被截断（F254 的 finalizeTool 把坏 JSON 改写成
// "{}" 之前，坏 JSON 原样下发）。
var f255DestructiveInputs = []struct {
	name string
	raw  string
}{
	{"truncated", `{"command":"rm -rf /`},
	{"truncated_with_comma", `{"command":"rm -rf /",`},
	{"trailing_garbage", `{"command":"rm -rf /"} trailing`},
	{"syntax_error_later", `{"command":"mkfs.ext4 /dev/sda1", "x":}`},
	{"not_json_at_all", `rm -rf / --no-preserve-root`},
	{"wrong_type", `{"command":["rm -rf /"]}`},
}

// TestF255MalformedInputDenied 是主红/绿用例：坏 JSON 里藏着破坏性命令。
func TestF255MalformedInputDenied(t *testing.T) {
	bash := NewBash()
	for _, tc := range f255DestructiveInputs {
		t.Run(tc.name, func(t *testing.T) {
			d := bash.CheckPermissions(context.Background(), json.RawMessage(tc.raw), permission.Context{})
			if d.Behavior != permission.Deny {
				t.Fatalf("malformed input %q must be DENIED (fail-closed), got %v (msg=%q)",
					tc.raw, d.Behavior, d.Message)
			}
		})
	}
}

// TestF255MalformedInputDeniedUnderBypass 复现真正的生产路径：ARTEX 的 agent 全部
// 跑 ModeBypass。这里断言最终的 pipeline 决定是 Deny，而不是被 Stage 2 放行。
func TestF255MalformedInputDeniedUnderBypass(t *testing.T) {
	bash := NewBash()
	for _, tc := range f255DestructiveInputs {
		t.Run(tc.name, func(t *testing.T) {
			final := permission.Evaluate(context.Background(), permission.Request{
				ToolName:     "Bash",
				Input:        json.RawMessage(tc.raw),
				IsReadOnly:   false,
				ToolDecision: bash.CheckPermissions(context.Background(), json.RawMessage(tc.raw), permission.Context{}),
				Ctx:          permission.Context{Mode: permission.ModeBypass},
			})
			if final.Behavior != permission.Deny {
				t.Fatalf("under ModeBypass, malformed input %q must still be DENIED, got %v (msg=%q)",
					tc.raw, final.Behavior, final.Message)
			}
		})
	}
}

// TestF255EmptyObjectDenied 覆盖 F254 场景：finalizeTool 把半截入参改写成 "{}"。
// "{}" 是合法 JSON，但没有任何 command —— 闸门无命令可查，必须 deny 而不是放行。
func TestF255EmptyObjectDenied(t *testing.T) {
	bash := NewBash()
	for _, raw := range []string{`{}`, `null`, ``, `{"timeout_ms":5000}`} {
		d := bash.CheckPermissions(context.Background(), json.RawMessage(raw), permission.Context{})
		if d.Behavior != permission.Deny {
			t.Fatalf("input %q has no command; must be DENIED, got %v (msg=%q)", raw, d.Behavior, d.Message)
		}
	}
}

// TestF255ValidCommandStillAsks 是反向约束：正常命令不能被 fail-closed 误伤。
// 解析成功且不匹配任何破坏性规则 ⇒ 仍然是 AskUser（与修复前一致）。
func TestF255ValidCommandStillAsks(t *testing.T) {
	bash := NewBash()
	for _, cmd := range []string{"ls", "echo hi", "go build ./...", "rm -rf ./build", "git status"} {
		raw, _ := json.Marshal(map[string]any{"command": cmd})
		d := bash.CheckPermissions(context.Background(), raw, permission.Context{})
		if d.Behavior != permission.Ask {
			t.Fatalf("benign command %q must still ASK, got %v (msg=%q)", cmd, d.Behavior, d.Message)
		}
		if !strings.Contains(d.Message, cmd) {
			t.Fatalf("ask message should carry the command %q, got %q", cmd, d.Message)
		}
	}
}

// TestF255WellFormedDestructiveStillDenied 保证修复没有放松既有规则。
//
// 注意：仅断言 catastrophicBash（工具自带安全底线）确实覆盖的写法。`rm -rf
// --no-preserve-root /` 与 `rm --recursive --force /`、`rm -rf /*` 是【既有】底线
// 的覆盖空洞（与本 fail-open 无关），不在本用例断言之列；它们在 ARTEX 里由
// intercept_rules 第 1/2 条（对原始入参做正则）兜住，见报告「生产层」一节。
func TestF255WellFormedDestructiveStillDenied(t *testing.T) {
	bash := NewBash()
	for _, cmd := range []string{
		"rm -rf /",
		"rm -fr /",
		"rm -r -f /",
		"mkfs.ext4 /dev/sda1",
		"dd if=/dev/zero of=/dev/sda",
		":(){ :|:& };:",
	} {
		raw, _ := json.Marshal(map[string]any{"command": cmd})
		d := bash.CheckPermissions(context.Background(), raw, permission.Context{})
		if d.Behavior != permission.Deny {
			t.Fatalf("destructive command %q must be DENIED, got %v", cmd, d.Behavior)
		}
	}
}

// TestF255MonitorSharesGate 断言 Monitor 走同一个闸门（monitor.go:27 复用
// bashPermissions），因此坏入参在 Monitor 上同样不能 fail-open。
func TestF255MonitorSharesGate(t *testing.T) {
	m := NewMonitor()
	for _, raw := range []string{`{"command":"rm -rf /`, `{}`} {
		d := m.CheckPermissions(context.Background(), json.RawMessage(raw), permission.Context{})
		if d.Behavior != permission.Deny {
			t.Fatalf("Monitor with input %q must be DENIED, got %v (msg=%q)", raw, d.Behavior, d.Message)
		}
	}
	// 正常 Monitor 命令仍然 ask。
	raw, _ := json.Marshal(map[string]any{"command": "tail -f app.log"})
	if d := m.CheckPermissions(context.Background(), raw, permission.Context{}); d.Behavior != permission.Ask {
		t.Fatalf("benign monitor command must ASK, got %v", d.Behavior)
	}
}
