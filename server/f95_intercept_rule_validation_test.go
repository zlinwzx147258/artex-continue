package server

import (
	"strings"
	"testing"
)

// F95 regression: 拦截规则写入时的 timeout_action 校验与默认值归一化。
//
// OCR Medium `server/intercept.go:503-509`：timeout_action 是唯一一个**完全不校验**
// 就落库的字段，而运行期判定是 `dec.TimeoutAction == "allow"`
// （intercept.handleAsk）。于是任何别的字符串——"ALLOW"、"allow "、"deny " 这类
// 大小写/空白偏差，或前端传错的值——都被静默当成 deny：运维配了「超时自动放行」，
// 规则存得好好的，每次超时却都拦下来，没有任何地方提示配置没生效。
//
// 修复后：非法值在写入前被拒（400 由调用方给出），空值仍沿用 schema 默认 'deny'
// 并被写回调用方的结构体，因此「不传该字段」的客户端行为不变。
func TestF95InterceptRuleRequiresValidTimeoutAction(t *testing.T) {
	base := func() *interceptRuleReq {
		return &interceptRuleReq{
			Name:        "r",
			MatchTarget: "tool_name",
			MatchType:   "string",
			Pattern:     "Bash",
			Action:      "ask",
			// TimeoutAction deliberately unset in most cases below.
		}
	}

	for _, bad := range []string{"ALLOW", "allow ", " deny", "yes", "true", "0"} {
		req := base()
		req.TimeoutAction = bad
		if err := validateInterceptRuleReq(req); err == nil {
			// Pre-fix this returned nil, storing a value the runtime reads as deny
			// no matter what the operator selected.
			t.Fatalf("timeout_action %q was accepted; runtime would silently treat it as deny", bad)
		}
	}

	for _, ok := range []string{"allow", "deny"} {
		req := base()
		req.TimeoutAction = ok
		if err := validateInterceptRuleReq(req); err != nil {
			t.Fatalf("timeout_action %q rejected: %v", ok, err)
		}
		if req.TimeoutAction != ok {
			t.Fatalf("timeout_action mutated to %q, want %q", req.TimeoutAction, ok)
		}
	}
}

// 空值（字段缺失）必须继续被接受，并归一化成 schema 默认值 'deny'：
// 修复不能把原本合法的请求变成 400。
func TestF95InterceptRuleEmptyTimeoutActionDefaultsToDeny(t *testing.T) {
	req := &interceptRuleReq{
		Name:        "r",
		MatchTarget: "tool_input",
		MatchType:   "string",
		Pattern:     "rm -rf",
		Action:      "ask",
	}
	if err := validateInterceptRuleReq(req); err != nil {
		t.Fatalf("omitted timeout_action rejected: %v", err)
	}
	if req.TimeoutAction != "deny" {
		t.Fatalf("omitted timeout_action normalized to %q, want deny (schema default)", req.TimeoutAction)
	}
}

// 既有校验不能被这次改动削弱（回归护栏）。
func TestF95InterceptRuleExistingValidationIntact(t *testing.T) {
	cases := []struct {
		name string
		mut  func(*interceptRuleReq)
		want string
	}{
		{"empty name", func(r *interceptRuleReq) { r.Name = "" }, "name"},
		{"bad match_target", func(r *interceptRuleReq) { r.MatchTarget = "tool_output" }, "match_target"},
		{"bad match_type", func(r *interceptRuleReq) { r.MatchType = "glob" }, "match_type"},
		{"empty pattern", func(r *interceptRuleReq) { r.Pattern = "" }, "pattern"},
		{"bad action", func(r *interceptRuleReq) { r.Action = "block" }, "action"},
		{"bad regex", func(r *interceptRuleReq) { r.MatchType = "regex"; r.Pattern = "(" }, "正则"},
	}
	for _, c := range cases {
		req := &interceptRuleReq{
			Name: "r", MatchTarget: "tool_name", MatchType: "string",
			Pattern: "Bash", Action: "deny", TimeoutAction: "deny",
		}
		c.mut(req)
		err := validateInterceptRuleReq(req)
		if err == nil {
			t.Fatalf("%s: accepted", c.name)
		}
		if !strings.Contains(err.Error(), c.want) {
			t.Fatalf("%s: error %q does not mention %q", c.name, err, c.want)
		}
	}
}
