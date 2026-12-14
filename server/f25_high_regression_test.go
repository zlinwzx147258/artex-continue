package server

import (
	"runtime"
	"strings"
	"testing"
)

// TestProfileBaseURLHostGuard 钉住 OCR 缺陷 83 的修复：使用「配置里已保存的
// API Key」时，请求体里的 base_url 不得把该 Key 指向另一个主机（SSRF + 密钥外泄）。
func TestProfileBaseURLHostGuard(t *testing.T) {
	const profileBase = "https://api.example.com/v1"
	cases := []struct {
		name      string
		requested string
		wantErr   bool
	}{
		{"empty falls back to profile", "", false},
		{"same host with extra path", "https://api.example.com/other/v1", false},
		{"same host different case", "https://API.EXAMPLE.COM/v1", false},
		{"other host", "http://169.254.169.254/latest/meta-data", true},
		{"subdomain of profile host", "https://evil.api.example.com/v1", true},
		{"non http scheme", "file:///etc/passwd", true},
		{"hostless", "https://", true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			err := checkProfileBaseURLHost(tc.requested, profileBase)
			if tc.wantErr && err == nil {
				t.Fatalf("expected refusal for %q, got nil", tc.requested)
			}
			if !tc.wantErr && err != nil {
				t.Fatalf("expected acceptance for %q, got %v", tc.requested, err)
			}
			if err != nil && strings.Contains(err.Error(), profileBase) {
				t.Fatalf("error must not echo the full profile URL: %v", err)
			}
		})
	}
	// A profile with no base_url of its own gives nothing to pin to: fail closed
	// rather than letting the stored key follow an arbitrary host.
	if err := checkProfileBaseURLHost("https://evil.test/v1", ""); err == nil {
		t.Fatal("profile without base_url must refuse a caller-supplied host")
	}
}

// TestRenderTemplateNoNestedRescan 钉住 OCR 缺陷 68：替换结果不得参与后续匹配，
// 否则参数值里的 "{other}" 会按 map 随机顺序被二次替换，在 shell 路径上把
// shellQuote 已引号包裹的值重新拼进命令行（命令注入）。
func TestRenderTemplateNoNestedRescan(t *testing.T) {
	// 模板先替换 {a}；a 的值是 "{b}"，b 的值带引号逃逸。单趟扫描下 b 永远不参与。
	params := map[string]any{"a": "{b}", "b": "'; id; '"}
	for i := 0; i < 200; i++ { // 覆盖 map 迭代顺序的随机性
		got := renderTemplate("python3 tool.py {a}", params, shellQuote)
		if want := `python3 tool.py '{b}'`; got != want {
			t.Fatalf("iteration %d: got %q want %q (nested placeholder was rescanned)", i, got, want)
		}
	}
	// 直接出现在模板里的占位符仍必须被替换。
	// 期望的拼写随平台而定：Bash 底层在 POSIX 走 bash -c、在 Windows 走
	// powershell -Command(third_party/norma/tool shellCmd)，PowerShell 没有反斜杠
	// 转义，只能用 '' 表示一个单引号。安全性质(值被完整包在一个引号串里)一致。
	wantB := `run ''\''; id; '\'''`
	if runtime.GOOS == "windows" {
		wantB = `run '''; id; '''`
	}
	if got := renderTemplate("run {b}", params, shellQuote); got != wantB {
		t.Fatalf("top-level placeholder: got %q want %q", got, wantB)
	}
}
