package server

import "testing"

// TestRenderTemplateJSONBodyRenders 钉住一个真实回归：单趟扫描器在遇到未知
// key 时必须只前进一个字节，否则 JSON body 模板 {"flag":"{flag}"} 的首个 '{'
// 会与内层 {flag} 的 '}' 配成假 key，真正的 {flag} 永不匹配、body 原样发出。
func TestRenderTemplateJSONBodyRenders(t *testing.T) {
	params := map[string]any{"flag": "SECRET", "a": "{b}", "b": "INJECT"}
	// body / url / header 路径用 identity（无 shell 风险），必须精确替换。
	identityCases := []struct{ name, tmpl, want string }{
		{"json body", `{"flag":"{flag}"}`, `{"flag":"SECRET"}`},
		{"json nested obj", `{"o":{"k":"{flag}"}}`, `{"o":{"k":"SECRET"}}`},
		{"array of obj", `[{"a":"{flag}","b":"{flag}"}]`, `[{"a":"SECRET","b":"SECRET"}]`},
		{"url query", `/x?a={flag}`, `/x?a=SECRET`},
		{"unknown key", `x{unknown}y`, `x{unknown}y`},
		{"unterminated", `x{flag`, `x{flag`},
	}
	for _, tc := range identityCases {
		t.Run("identity/"+tc.name, func(t *testing.T) {
			if got := renderTemplate(tc.tmpl, params, identity); got != tc.want {
				t.Errorf("got %q want %q", got, tc.want)
			}
		})
	}
	// shell 路径：值经 shellQuote；且插入值绝不被重扫（{a}->"{b}" 不能继续被替换）。
	t.Run("shell/no rescan", func(t *testing.T) {
		if got, want := renderTemplate(`{a}`, params, shellQuote), `'{b}'`; got != want {
			t.Errorf("got %q want %q", got, want)
		}
	})
	t.Run("shell/quotes value", func(t *testing.T) {
		if got, want := renderTemplate(`run {flag}`, params, shellQuote), `run 'SECRET'`; got != want {
			t.Errorf("got %q want %q", got, want)
		}
	})
}
