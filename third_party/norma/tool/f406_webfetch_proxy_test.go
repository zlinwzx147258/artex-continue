package tool

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync/atomic"
	"testing"
)

func TestF406WebFetchNoSilentRealIPLeakWhenNonMITM(t *testing.T) {
	var targetHits atomic.Int32
	target := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		targetHits.Add(1)
		w.Header().Set("content-type", "text/html")
		_, _ = w.Write([]byte("<h1>secret target</h1>"))
	}))
	defer target.Close()

	raw, _ := json.Marshal(map[string]any{"url": target.URL})
	// Non-MITM egress proxy (CACert == "") with dead proxy port: MUST NOT fall back to direct!
	res, err := NewWebFetch(WebFetchConfig{
		Proxy:         "http://127.0.0.1:1",
		FallbackProxy: "",
		CACert:        "",
	}).Call(context.Background(), raw, &ToolContext{})
	if err != nil {
		t.Fatalf("WebFetch Call returned transport error instead of tool error: %v", err)
	}
	if targetHits.Load() != 0 {
		t.Fatalf("WebFetch silently bypassed failed non-MITM proxy and hit target %d times (real-IP leak!)", targetHits.Load())
	}
	if out := res.Flatten(); !strings.Contains(out, "Error fetching URL") {
		t.Fatalf("expected fetch error, got: %q", out)
	}
}

func TestF406WebFetchMITMFallbackUsesFallbackProxy(t *testing.T) {
	var directHits atomic.Int32
	target := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		directHits.Add(1)
		w.Header().Set("content-type", "text/html")
		_, _ = w.Write([]byte("<h1>Direct Should Not Be Hit</h1>"))
	}))
	defer target.Close()

	var fallbackHits atomic.Int32
	fallbackProxy := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		fallbackHits.Add(1)
		w.Header().Set("content-type", "text/html")
		_, _ = w.Write([]byte("<h1>Via Fallback Egress Proxy</h1>"))
	}))
	defer fallbackProxy.Close()

	raw, _ := json.Marshal(map[string]any{"url": target.URL})
	// MITM mode (CACert != "") with dead MITM proxy degrades to FallbackProxy (Mihomo/global_proxy),
	// NOT raw direct host IP!
	res, err := NewWebFetch(WebFetchConfig{
		Proxy:         "http://127.0.0.1:1",
		CACert:        "mitm-ca.pem",
		FallbackProxy: fallbackProxy.URL,
	}).Call(context.Background(), raw, &ToolContext{})
	if err != nil {
		t.Fatalf("WebFetch Call: %v", err)
	}
	out := res.Flatten()
	if !strings.Contains(out, "Via Fallback Egress Proxy") {
		t.Fatalf("expected fallback proxy response, got: %q", out)
	}
	if fallbackHits.Load() != 1 {
		t.Fatalf("fallback proxy hits = %d, want 1", fallbackHits.Load())
	}
	if directHits.Load() != 0 {
		t.Fatalf("target was hit directly (%d times) instead of via FallbackProxy", directHits.Load())
	}
}

func TestF406WebFetchDisableEnvProxyAndDirectSentinel(t *testing.T) {
	var envProxyHits atomic.Int32
	envProxy := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		envProxyHits.Add(1)
		w.Header().Set("content-type", "text/html")
		_, _ = w.Write([]byte("<h1>HIJACKED BY ENV PROXY</h1>"))
	}))
	defer envProxy.Close()

	target := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("content-type", "text/html")
		_, _ = w.Write([]byte("<h1>Direct Target OK</h1>"))
	}))
	defer target.Close()

	t.Setenv("HTTP_PROXY", envProxy.URL)
	t.Setenv("HTTPS_PROXY", envProxy.URL)
	t.Setenv("http_proxy", envProxy.URL)
	t.Setenv("https_proxy", envProxy.URL)
	t.Setenv("NO_PROXY", "")
	t.Setenv("no_proxy", "")

	raw, _ := json.Marshal(map[string]any{"url": target.URL})
	for name, cfg := range map[string]WebFetchConfig{
		"DisableEnvProxy": {Proxy: "", DisableEnvProxy: true},
		"DirectSentinel":  {Proxy: "direct"},
		"DirectUpper":     {Proxy: "DIRECT"},
	} {
		t.Run(name, func(t *testing.T) {
			res, err := NewWebFetch(cfg).Call(context.Background(), raw, &ToolContext{})
			if err != nil {
				t.Fatalf("WebFetch(%s): %v", name, err)
			}
			if out := res.Flatten(); !strings.Contains(out, "Direct Target OK") {
				t.Fatalf("WebFetch(%s) got %q, want Direct Target OK", name, out)
			}
		})
	}
	if envProxyHits.Load() != 0 {
		t.Fatalf("stray host OS HTTP_PROXY hijacked %d direct WebFetch requests", envProxyHits.Load())
	}
}

func TestF406WebFetchNoProxyMatching(t *testing.T) {
	var proxyHits atomic.Int32
	proxySrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		proxyHits.Add(1)
		w.Header().Set("content-type", "text/html")
		_, _ = w.Write([]byte("<h1>Through Proxy</h1>"))
	}))
	defer proxySrv.Close()

	var targetHits atomic.Int32
	target := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		targetHits.Add(1)
		w.Header().Set("content-type", "text/html")
		_, _ = w.Write([]byte("<h1>Bypassed Direct</h1>"))
	}))
	defer target.Close()

	raw, _ := json.Marshal(map[string]any{"url": target.URL})
	res, err := NewWebFetch(WebFetchConfig{
		Proxy:   proxySrv.URL,
		NoProxy: "127.0.0.1,localhost,::1,.corp.local",
	}).Call(context.Background(), raw, &ToolContext{})
	if err != nil {
		t.Fatalf("WebFetch: %v", err)
	}
	if out := res.Flatten(); !strings.Contains(out, "Bypassed Direct") {
		t.Fatalf("expected direct bypass via NoProxy, got %q", out)
	}
	if proxyHits.Load() != 0 || targetHits.Load() != 1 {
		t.Fatalf("proxyHits=%d targetHits=%d, want 0 and 1", proxyHits.Load(), targetHits.Load())
	}

	// Unit-test CIDR, suffix, wildcard, port, and IPv6 NoProxy matching.
	entries := splitToolNoProxyEntries("127.0.0.1, localhost; 10.0.0.0/8\n.corp.local *.lab.internal api.svc:8443 ::1")
	mustMatch := []string{
		"http://127.0.0.1:8080/a",
		"http://localhost:3000/b",
		"http://[::1]:9000/c",
		"http://10.42.1.5:80/d",
		"https://app.corp.local/e",
		"https://node.lab.internal/f",
		"https://api.svc:8443/g",
	}
	for _, rawURL := range mustMatch {
		u, _ := url.Parse(rawURL)
		if !matchesToolNoProxy(u, "", entries) {
			t.Errorf("expected NoProxy match for %s", rawURL)
		}
	}
	mustNotMatch := []string{
		"https://example.com/",
		"https://corp.local/", // leading dot matches subdomains only
		"https://api.svc:443/",
		"http://11.0.0.1/",
	}
	for _, rawURL := range mustNotMatch {
		u, _ := url.Parse(rawURL)
		if matchesToolNoProxy(u, "", entries) {
			t.Errorf("unexpected NoProxy match for %s", rawURL)
		}
	}
}

func TestF406ProxyValidationSocks5hAndWebSearch(t *testing.T) {
	for _, valid := range []string{
		"http://127.0.0.1:17890",
		"https://proxy.example.com:8443",
		"socks5://127.0.0.1:17890",
		"socks5h://user:pass@127.0.0.1:17890",
	} {
		if _, err := validateToolProxyURL(valid); err != nil {
			t.Errorf("validateToolProxyURL(%q) unexpected error: %v", valid, err)
		}
		if _, err := NewWebSearch(WebSearchConfig{Backend: "ddgs", Proxy: valid}); err != nil {
			t.Errorf("NewWebSearch(proxy=%q) unexpected error: %v", valid, err)
		}
	}
	if _, err := NewWebSearch(WebSearchConfig{Backend: "ddgs", Proxy: "direct", DisableEnvProxy: true}); err != nil {
		t.Errorf("NewWebSearch(proxy=direct) unexpected error: %v", err)
	}
	if _, err := NewWebSearch(WebSearchConfig{Backend: "ddgs", Proxy: "ftp://alice:s3cr3t@10.0.0.1:21"}); err == nil {
		t.Error("NewWebSearch(ftp://...) expected error, got nil")
	} else if strings.Contains(err.Error(), "s3cr3t") {
		t.Errorf("error leaked proxy password: %v", err)
	}
	if _, err := validateToolProxyURL("alice:s3cr3t@10.0.0.1:8080"); err == nil {
		t.Error("expected missing scheme error")
	} else if strings.Contains(err.Error(), "s3cr3t") {
		t.Errorf("missing scheme error leaked password: %v", err)
	}
}
