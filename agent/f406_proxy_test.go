package agent

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
)

func TestF406ProxyEnvNoProxyAndExplicitDirect(t *testing.T) {
	// Active proxy: MUST set HTTP(S)_PROXY, ALL_PROXY, NO_PROXY/no_proxy with
	// mandatory loopback entries + custom entries, NODE_USE_ENV_PROXY=1.
	env := proxyEnv("http://127.0.0.1:17890", "", ".corp.local;10.0.0.0/8", false)
	asMap := make(map[string]string, len(env))
	for _, kv := range env {
		k, v, ok := strings.Cut(kv, "=")
		if ok {
			asMap[k] = v
		}
	}
	wantNoProxy := "127.0.0.1,localhost,::1,.corp.local,10.0.0.0/8"
	if asMap["NO_PROXY"] != wantNoProxy || asMap["no_proxy"] != wantNoProxy {
		t.Fatalf("NO_PROXY=%q no_proxy=%q, want %q", asMap["NO_PROXY"], asMap["no_proxy"], wantNoProxy)
	}
	if asMap["HTTP_PROXY"] != "http://127.0.0.1:17890" || asMap["ALL_PROXY"] != "http://127.0.0.1:17890" {
		t.Fatalf("unexpected proxy vars: %v", asMap)
	}
	if asMap["NODE_USE_ENV_PROXY"] != "1" {
		t.Fatalf("NODE_USE_ENV_PROXY = %q, want 1", asMap["NODE_USE_ENV_PROXY"])
	}

	// Explicit direct mode (empty + explicitDirect=true OR "direct" sentinel):
	// MUST explicitly clear all 6 proxy env vars AND set NO_PROXY=*/no_proxy=*
	// so neither host OS env proxies nor Windows Registry system proxies (e.g.
	// Python requests/urllib fallback) can hijack children.
	for name, directEnv := range map[string][]string{
		"explicitDirect": proxyEnv("", "", "", true),
		"directSentinel": proxyEnv("direct", "/ca.pem", "", false),
	} {
		m := make(map[string]string, len(directEnv))
		for _, kv := range directEnv {
			k, v, ok := strings.Cut(kv, "=")
			if ok {
				m[k] = v
			}
		}
		for _, k := range []string{"HTTP_PROXY", "HTTPS_PROXY", "ALL_PROXY", "http_proxy", "https_proxy", "all_proxy"} {
			v, exists := m[k]
			if !exists || v != "" {
				t.Errorf("%s: expected %s=\"\" (exists=%v, val=%q)", name, k, exists, v)
			}
		}
		for _, k := range []string{"NO_PROXY", "no_proxy"} {
			v, exists := m[k]
			if !exists || v != "*" {
				t.Errorf("%s: expected %s=\"*\" (exists=%v, val=%q)", name, k, exists, v)
			}
		}
	}
}

func TestF406ResolveAgentProxyPreservesEgressInGeneralMode(t *testing.T) {
	cfg := ProxyConfig{
		ProxyAddr:       "http://127.0.0.1:8788",
		ProxyCACert:     "/data/traffic/_ca/mitmproxy-ca-cert.pem",
		EgressProxyAddr: "http://127.0.0.1:17890",
		NoProxy:         ".corp.local",
		DisableEnvProxy: false,
	}

	// Security Mode: keeps MITM proxy + CA + FallbackProxy=EgressProxyAddr.
	secProxy, secCA, secFB, secNP, secDis := resolveAgentProxy(cfg, false)
	if secProxy != cfg.ProxyAddr || secCA != cfg.ProxyCACert || secFB != cfg.EgressProxyAddr || secNP != ".corp.local" || secDis {
		t.Fatalf("security resolve = (%q, %q, %q, %q, %v)", secProxy, secCA, secFB, secNP, secDis)
	}

	// General Mode (e.g. general_assistant chat or General task): skips MITM CA
	// while PRESERVING EgressProxyAddr (Mihomo / global_proxy) instead of wiping!
	genProxy, genCA, genFB, genNP, genDis := resolveAgentProxy(cfg, true)
	if genProxy != "http://127.0.0.1:17890" {
		t.Fatalf("general mode wiped EgressProxyAddr: got %q, want http://127.0.0.1:17890", genProxy)
	}
	if genCA != "" {
		t.Fatalf("general mode must clear MITM CA cert, got %q", genCA)
	}
	if genFB != "" {
		t.Fatalf("general mode (non-MITM) must not set MITM FallbackProxy, got %q", genFB)
	}
	if genNP != "127.0.0.1,localhost,::1,.corp.local" {
		t.Fatalf("general mode NoProxy = %q, want normalized loopback + .corp.local", genNP)
	}
	if genDis {
		t.Fatal("general mode with active egress should not set DisableEnvProxy")
	}

	// Verify SetProxyConfig stores all fields on ChatAgent, Worker, MainAgent, Planner.
	ca := NewChatAgent(nil, "m", t.TempDir(), nil, 1000)
	ca.SetProxyConfig(cfg)
	if ca.proxyConfig() != cfg {
		t.Fatalf("ChatAgent.SetProxyConfig mismatch: %+v", ca.proxyConfig())
	}
	wk := NewWorker(nil, "m", t.TempDir(), nil, 1000, 1)
	wk.SetProxyConfig(cfg)
	if wk.proxyConfig() != cfg {
		t.Fatalf("Worker.SetProxyConfig mismatch: %+v", wk.proxyConfig())
	}
	ma := NewMainAgent(nil, "m", t.TempDir(), nil, 1000, 1)
	ma.SetProxyConfig(cfg)
	if ma.proxyConfig() != cfg {
		t.Fatalf("MainAgent.SetProxyConfig mismatch: %+v", ma.proxyConfig())
	}
	pl := NewPlanner(nil, "m", t.TempDir(), nil, 1000, 1)
	pl.SetProxyConfig(cfg)
	if pl.proxyConfig() != cfg {
		t.Fatalf("Planner.SetProxyConfig mismatch: %+v", pl.proxyConfig())
	}
}

func TestF406LLMQuotaAwareClientDirectSocks5hAndLoopbackNoProxy(t *testing.T) {
	// 1. "direct" sentinel forces strict direct (ignores host HTTP_PROXY env!).
	t.Setenv("HTTP_PROXY", "http://127.0.0.1:1")
	t.Setenv("HTTPS_PROXY", "http://127.0.0.1:1")
	for _, directVal := range []string{"", "direct", "DIRECT"} {
		cl, err := quotaAwareHTTPClientWithNoProxy(directVal, "", "")
		if err != nil {
			t.Fatalf("quotaAwareHTTPClient(%q): %v", directVal, err)
		}
		tr := cl.Transport.(quotaAwareTransport).base.(*http.Transport)
		req, _ := http.NewRequest(http.MethodPost, "https://api.openai.com/v1/chat/completions", nil)
		if pu, err := tr.Proxy(req); err != nil || pu != nil {
			t.Fatalf("direct(%q) expected nil proxy, got (%v, %v)", directVal, pu, err)
		}
	}

	// 2. socks5h is accepted and honors NoProxy + automatic loopback bypass!
	cl, err := quotaAwareHTTPClientWithNoProxy("socks5h://127.0.0.1:17890", "", ".internal.llm")
	if err != nil {
		t.Fatalf("quotaAwareHTTPClient(socks5h): %v", err)
	}
	tr := cl.Transport.(quotaAwareTransport).base.(*http.Transport)
	extReq, _ := http.NewRequest(http.MethodPost, "https://api.anthropic.com/v1/messages", nil)
	if pu, err := tr.Proxy(extReq); err != nil || pu == nil || pu.String() != "socks5h://127.0.0.1:17890" {
		t.Fatalf("external LLM request proxy = (%v, %v), want socks5h://127.0.0.1:17890", pu, err)
	}
	for _, localURL := range []string{
		"http://127.0.0.1:8787/api/v1/chat/completions",
		"http://localhost:11434/v1/chat/completions",
		"http://[::1]:8000/v1/chat/completions",
		"https://gateway.internal.llm/v1/messages",
	} {
		req, _ := http.NewRequest(http.MethodPost, localURL, nil)
		if pu, err := tr.Proxy(req); err != nil || pu != nil {
			t.Errorf("local/noProxy LLM %s should bypass proxy, got (%v, %v)", localURL, pu, err)
		}
	}

	// 3. End-to-end: local loopback LLM gateway reaches server directly even
	// when Config.Proxy points at a dead proxy port (auto loopback NO_PROXY).
	var hits atomic.Int32
	gw := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		hits.Add(1)
		w.WriteHeader(http.StatusOK)
	}))
	defer gw.Close()

	clDeadProxy, err := quotaAwareHTTPClientWithNoProxy("http://127.0.0.1:1", "", "")
	if err != nil {
		t.Fatalf("quotaAwareHTTPClient(dead proxy): %v", err)
	}
	resp, err := clDeadProxy.Get(gw.URL + "/v1/models")
	if err != nil {
		t.Fatalf("loopback LLM gateway failed to bypass proxy: %v", err)
	}
	resp.Body.Close()
	if hits.Load() != 1 {
		t.Fatalf("expected loopback LLM gateway hit=1, got %d", hits.Load())
	}

	// 4. Invalid proxy URL error must NOT leak credentials.
	if _, err := quotaAwareHTTPClientWithNoProxy("ftp://alice:SUPERSECRET@10.0.0.1:21", "", ""); err == nil {
		t.Fatal("expected error for ftp:// proxy")
	} else if strings.Contains(err.Error(), "SUPERSECRET") {
		t.Fatalf("LLM proxy error leaked password: %v", err)
	}
}
