package traffic

import (
	"net/http"
	"net/url"
	"strings"
	"testing"

	"github.com/Autumn-27/norma/safedial"
)

func TestF406DirectSentinelAndMaskProxyURL(t *testing.T) {
	for _, s := range []string{"direct", "DIRECT", "  Direct \t"} {
		if !IsDirectSentinel(s) {
			t.Errorf("IsDirectSentinel(%q) = false, want true", s)
		}
	}
	for _, s := range []string{"", "http://127.0.0.1:17890", "direct://host", "proxy"} {
		if IsDirectSentinel(s) {
			t.Errorf("IsDirectSentinel(%q) = true, want false", s)
		}
	}

	maskCases := []struct {
		in, want string
	}{
		{"", ""},
		{"direct", "direct"},
		{"http://127.0.0.1:17890", "http://127.0.0.1:17890"},
		{"http://alice:s3cr3t@10.0.0.1:8080", "http://***@10.0.0.1:8080"},
		{"socks5h://user:p@ssword@proxy.local:1080/path", "socks5h://***@proxy.local:1080/path"},
		{"http://tokenonly@proxy.local:8080", "http://***@proxy.local:8080"},
		{"http://user:bad%zzpass@10.0.0.1:8080", "http://***@10.0.0.1:8080"},
		{"http://10.0.0.1:8080/foo@bar", "http://10.0.0.1:8080/foo@bar"},
	}
	for _, tc := range maskCases {
		if got := MaskProxyURL(tc.in); got != tc.want {
			t.Errorf("MaskProxyURL(%q) = %q, want %q", tc.in, got, tc.want)
		}
	}
}

func TestF406ValidateProxyURLAndSetting(t *testing.T) {
	validURLs := []string{
		"http://127.0.0.1:17890",
		"https://proxy.example.com:8443",
		"socks5://127.0.0.1:17890",
		"socks5h://127.0.0.1:17890",
		"socks5h://alice:pass@127.0.0.1:17890",
	}
	for _, raw := range validURLs {
		u, err := ValidateProxyURL(raw)
		if err != nil {
			t.Errorf("ValidateProxyURL(%q) unexpected error: %v", raw, err)
			continue
		}
		if u == nil || u.Host == "" {
			t.Errorf("ValidateProxyURL(%q) returned empty URL", raw)
		}
		if err := ValidateProxySetting(raw); err != nil {
			t.Errorf("ValidateProxySetting(%q) unexpected error: %v", raw, err)
		}
	}
	for _, settingOK := range []string{"", "  ", "direct", "DIRECT"} {
		if err := ValidateProxySetting(settingOK); err != nil {
			t.Errorf("ValidateProxySetting(%q) unexpected error: %v", settingOK, err)
		}
	}

	// Bad proxy URLs must fail AND never leak embedded credentials.
	bad := []string{
		"ftp://alice:TOPSECRET@10.0.0.1:21",
		"alice:TOPSECRET@10.0.0.1:8080",
		"http://alice:TOPSECRET@",
		"http://:8080",
		"http://alice:TOPSECRET%zz@10.0.0.1:8080",
	}
	for _, raw := range bad {
		if _, err := ValidateProxyURL(raw); err == nil {
			t.Errorf("ValidateProxyURL(%q) expected error", raw)
		} else if strings.Contains(err.Error(), "TOPSECRET") {
			t.Errorf("ValidateProxyURL(%q) leaked password in error: %v", raw, err)
		}
		if err := ValidateProxySetting(raw); err == nil {
			t.Errorf("ValidateProxySetting(%q) expected error", raw)
		}
	}
}

func TestF406NoProxyNormalizeMatchAndProxyFunc(t *testing.T) {
	if got := NormalizeNoProxy(""); got != "127.0.0.1,localhost,::1" {
		t.Fatalf("NormalizeNoProxy(\"\") = %q, want 127.0.0.1,localhost,::1", got)
	}
	got := NormalizeNoProxy(" localhost ; 10.0.0.0/8\n.corp.local, 127.0.0.1\t::1  .CORP.LOCAL ")
	want := "127.0.0.1,localhost,::1,10.0.0.0/8,.corp.local"
	if got != want {
		t.Fatalf("NormalizeNoProxy = %q, want %q", got, want)
	}

	noProxy := "10.0.0.0/8, .corp.local"
	for _, bypass := range []string{
		"http://127.0.0.1:8787/api/v1",
		"http://localhost:11434/api/chat",
		"http://[::1]:8080/health",
		"http://10.1.2.3:8080/",
		"https://svc.corp.local:443/v1",
		"127.0.0.1:9000",
	} {
		if !MatchesNoProxy(bypass, noProxy) {
			t.Errorf("MatchesNoProxy(%q, %q) = false, want true", bypass, noProxy)
		}
	}
	for _, proxied := range []string{
		"https://api.openai.com/v1/chat/completions",
		"https://corp.local/",
		"http://11.0.0.1:80/",
	} {
		if MatchesNoProxy(proxied, noProxy) {
			t.Errorf("MatchesNoProxy(%q, %q) = true, want false", proxied, noProxy)
		}
	}
	if !MatchesNoProxy("https://example.com/", "*") {
		t.Error("MatchesNoProxy with wildcard * should match everything")
	}

	// ProxyFunc for "" and "direct" returns (nil, nil).
	for _, direct := range []string{"", "direct", "DIRECT"} {
		fn, err := ProxyFunc(direct, "")
		if err != nil || fn != nil {
			t.Fatalf("ProxyFunc(%q) = (nonNil=%v, %v), want (false, nil)", direct, fn != nil, err)
		}
	}

	// ProxyFunc with socks5h routes external URLs and bypasses loopback + custom noProxy.
	fn, err := ProxyFunc("socks5h://127.0.0.1:17890", ".corp.local")
	if err != nil || fn == nil {
		t.Fatalf("ProxyFunc(socks5h) failed: (nonNil=%v, %v)", fn != nil, err)
	}
	extReq, _ := http.NewRequest(http.MethodGet, "https://example.com/test", nil)
	pu, err := fn(extReq)
	if err != nil || pu == nil || pu.String() != "socks5h://127.0.0.1:17890" {
		t.Fatalf("ProxyFunc(external) = (%v, %v), want socks5h://127.0.0.1:17890", pu, err)
	}
	for _, bypassURL := range []string{"http://127.0.0.1:8787/v1", "http://localhost:11434/", "https://api.corp.local/"} {
		req, _ := http.NewRequest(http.MethodGet, bypassURL, nil)
		if got, err := fn(req); err != nil || got != nil {
			t.Errorf("ProxyFunc(%s) = (%v, %v), want (nil, nil)", bypassURL, got, err)
		}
	}
}

func TestF406TrafficNoProxyAndBlockedController(t *testing.T) {
	t.Cleanup(func() { safedial.SetBlockedLoopbackAddrs(nil) })

	tr := &Traffic{}
	if err := tr.SetUpstreamProxy("socks5h://127.0.0.1:17890"); err != nil {
		t.Fatalf("SetUpstreamProxy(socks5h): %v", err)
	}
	if u := tr.upstream.Load(); u == nil || u.Scheme != "socks5h" {
		t.Fatalf("stored upstream = %v, want socks5h", u)
	}
	tr.SetNoProxy(".internal.lab")
	loopReq, _ := http.NewRequest(http.MethodGet, "http://127.0.0.1:8080/", nil)
	if !tr.matchesUpstreamNoProxy(loopReq) {
		t.Fatal("expected loopback request to match traffic upstream noProxy")
	}
	labReq, _ := http.NewRequest(http.MethodGet, "https://git.internal.lab/", nil)
	if !tr.matchesUpstreamNoProxy(labReq) {
		t.Fatal("expected .internal.lab request to match traffic upstream noProxy")
	}
	pubReq, _ := http.NewRequest(http.MethodGet, "https://example.com/", nil)
	if tr.matchesUpstreamNoProxy(pubReq) {
		t.Fatal("public request should not match traffic upstream noProxy")
	}

	// "direct" sentinel clears upstream.
	if err := tr.SetUpstreamProxy("direct"); err != nil {
		t.Fatalf("SetUpstreamProxy(direct): %v", err)
	}
	if tr.upstream.Load() != nil {
		t.Fatal("SetUpstreamProxy(direct) did not clear upstream")
	}

	// Blocked loopback controller (e.g. Mihomo External Controller) MUST be
	// refused by checkUpstreamTarget — even under AllowSensitiveEnv=1!
	safedial.SetBlockedLoopbackAddrs([]string{"127.0.0.1:19090"})
	t.Setenv(safedial.AllowSensitiveEnv, "1")
	for _, req := range []*http.Request{
		{URL: &url.URL{Scheme: "http", Host: "127.0.0.1:19090"}, Host: "127.0.0.1:19090"},
		{URL: &url.URL{Scheme: "http", Host: "localhost:19090"}, Host: "localhost:19090"},
		{Method: http.MethodConnect, URL: &url.URL{Host: "127.0.0.1:19090"}, Host: "127.0.0.1:19090"},
	} {
		if err := tr.checkUpstreamTarget(req); err == nil || !strings.Contains(err.Error(), "safedial:") {
			t.Errorf("checkUpstreamTarget(%v) = %v, want safedial refusal", req.Host, err)
		}
	}
}
