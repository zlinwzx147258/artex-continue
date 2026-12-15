package server

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Autumn-27/artex/agent"
	"github.com/Autumn-27/artex/db"
	"github.com/Autumn-27/artex/mihomo"
	"github.com/Autumn-27/artex/traffic"
	"github.com/Autumn-27/norma/llm"
	"github.com/Autumn-27/norma/safedial"
)

// buildFakeMihomoBinary compiles a tiny self-contained fake Mihomo executable
// for end-to-end lifecycle & controller tests without relying on a real Mihomo
// binary or external network access.
func buildFakeMihomoBinary(t *testing.T) string {
	t.Helper()
	srcDir := t.TempDir()
	binName := "fake-mihomo"
	if runtime.GOOS == "windows" {
		binName += ".exe"
	}
	binPath := filepath.Join(srcDir, binName)
	srcPath := filepath.Join(srcDir, "main.go")

	src := `package main

import (
	"encoding/json"
	"flag"
	"fmt"
	"net/http"
	"os"
	"strings"
	"sync"
)

func parseRuntimeYAML(path string) (ctrlAddr, secret, mode string) {
	data, _ := os.ReadFile(path)
	for _, line := range strings.Split(string(data), "\n") {
		l := strings.TrimSpace(line)
		switch {
		case strings.HasPrefix(l, "external-controller:"):
			ctrlAddr = strings.Trim(strings.TrimSpace(strings.TrimPrefix(l, "external-controller:")), "\"'")
		case strings.HasPrefix(l, "secret:"):
			secret = strings.Trim(strings.TrimSpace(strings.TrimPrefix(l, "secret:")), "\"'")
		case strings.HasPrefix(l, "mode:"):
			mode = strings.Trim(strings.TrimSpace(strings.TrimPrefix(l, "mode:")), "\"'")
		}
	}
	return
}

func main() {
	showVer := flag.Bool("v", false, "version")
	workDir := flag.String("d", "", "work dir")
	cfgFile := flag.String("f", "", "config file")
	flag.Parse()
	if *showVer {
		fmt.Println("Mihomo Meta v1.19.0-fake windows amd64")
		return
	}
	_ = workDir
	ctrlAddr, secret, mode := parseRuntimeYAML(*cfgFile)
	if ctrlAddr == "" {
		fmt.Fprintln(os.Stderr, "missing external-controller")
		os.Exit(2)
	}

	var mu sync.Mutex
	selected := "HK-01"
	conns := []map[string]any{
		{
			"id": "conn-1",
			"metadata": map[string]any{
				"network":         "tcp",
				"type":            "HTTP",
				"sourceIP":        "127.0.0.1",
				"destinationIP":   "1.1.1.1",
				"sourcePort":      "50000",
				"destinationPort": "443",
				"host":            "example.com",
			},
			"upload":      128,
			"download":    512,
			"start":       "2026-01-01T00:00:00Z",
			"chains":      []string{"PROXY", "HK-01"},
			"rule":        "MATCH",
			"rulePayload": "",
		},
	}

	mux := http.NewServeMux()
	auth := func(next http.HandlerFunc) http.HandlerFunc {
		return func(w http.ResponseWriter, r *http.Request) {
			if secret != "" && r.Header.Get("Authorization") != "Bearer "+secret {
				http.Error(w, "unauthorized", http.StatusUnauthorized)
				return
			}
			next(w, r)
		}
	}

	mux.HandleFunc("/version", auth(func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewEncoder(w).Encode(map[string]any{"version": "v1.19.0-fake", "meta": true})
	}))
	mux.HandleFunc("/configs", auth(func(w http.ResponseWriter, r *http.Request) {
		switch r.Method {
		case http.MethodPatch:
			var body map[string]string
			_ = json.NewDecoder(r.Body).Decode(&body)
			mu.Lock()
			if m := body["mode"]; m != "" {
				mode = m
			}
			mu.Unlock()
			w.WriteHeader(http.StatusNoContent)
		case http.MethodPut:
			w.WriteHeader(http.StatusNoContent)
		default:
			mu.Lock()
			m := mode
			mu.Unlock()
			_ = json.NewEncoder(w).Encode(map[string]any{"mode": m})
		}
	}))
	mux.HandleFunc("/proxies", auth(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		now := selected
		mu.Unlock()
		_ = json.NewEncoder(w).Encode(map[string]any{
			"proxies": map[string]any{
				"PROXY": map[string]any{
					"name": "PROXY", "type": "Selector", "now": now,
					"all": []string{"HK-01", "JP-02", "DIRECT"}, "alive": true, "udp": true,
				},
				"HK-01": map[string]any{
					"name": "HK-01", "type": "Trojan", "alive": true, "udp": true,
					"history": []map[string]any{{"time": "2026-01-01T00:00:00Z", "delay": 42}},
				},
				"JP-02": map[string]any{
					"name": "JP-02", "type": "Shadowsocks", "alive": true, "udp": true,
					"history": []map[string]any{{"time": "2026-01-01T00:00:00Z", "delay": 88}},
				},
			},
		})
	}))
	mux.HandleFunc("/proxies/", auth(func(w http.ResponseWriter, r *http.Request) {
		path := strings.TrimPrefix(r.URL.Path, "/proxies/")
		if strings.HasSuffix(path, "/delay") {
			name := strings.TrimSuffix(path, "/delay")
			delay := 55
			if name == "JP-02" {
				delay = 99
			}
			_ = json.NewEncoder(w).Encode(map[string]any{"delay": delay})
			return
		}
		if r.Method == http.MethodPut {
			var body map[string]string
			_ = json.NewDecoder(r.Body).Decode(&body)
			mu.Lock()
			if n := body["name"]; n != "" {
				selected = n
			}
			mu.Unlock()
			w.WriteHeader(http.StatusNoContent)
			return
		}
		http.NotFound(w, r)
	}))
	mux.HandleFunc("/connections", auth(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		defer mu.Unlock()
		if r.Method == http.MethodDelete {
			conns = []map[string]any{}
			w.WriteHeader(http.StatusNoContent)
			return
		}
		_ = json.NewEncoder(w).Encode(map[string]any{
			"uploadTotal":   128,
			"downloadTotal": 512,
			"connections":   conns,
		})
	}))
	mux.HandleFunc("/connections/", auth(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodDelete {
			id := strings.TrimPrefix(r.URL.Path, "/connections/")
			mu.Lock()
			next := make([]map[string]any, 0, len(conns))
			for _, c := range conns {
				if c["id"] != id {
					next = append(next, c)
				}
			}
			conns = next
			mu.Unlock()
			w.WriteHeader(http.StatusNoContent)
			return
		}
		http.NotFound(w, r)
	}))

	fmt.Println("level=info msg=\"fake mihomo controller listening\"")
	if err := http.ListenAndServe(ctrlAddr, mux); err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
}
`
	if err := os.WriteFile(srcPath, []byte(src), 0o600); err != nil {
		t.Fatalf("write fake mihomo src: %v", err)
	}
	cmd := exec.Command("go", "build", "-o", binPath, srcPath)
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("build fake mihomo binary: %v\n%s", err, string(out))
	}
	return binPath
}

func freeLoopbackPort(t *testing.T) int {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("allocate free port: %v", err)
	}
	port := ln.Addr().(*net.TCPAddr).Port
	_ = ln.Close()
	return port
}

func newTestMihomoManager(t *testing.T, binPath string) *Manager {
	t.Helper()
	root := t.TempDir()
	dataDir := filepath.Join(root, "data")
	keyDir := filepath.Join(root, "keys")
	if err := os.MkdirAll(dataDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(keyDir, 0o700); err != nil {
		t.Fatal(err)
	}

	cfg := mihomo.DefaultConfig()
	cfg.BinaryPath = binPath
	cfg.MixedPort = freeLoopbackPort(t)
	cfg.ControllerPort = freeLoopbackPort(t)
	for cfg.ControllerPort == cfg.MixedPort {
		cfg.ControllerPort = freeLoopbackPort(t)
	}

	mihomoDir := resolveMihomoDir(keyDir, dataDir)
	svc, err := mihomo.NewService(mihomoDir, cfg)
	if err != nil {
		t.Fatalf("mihomo.NewService: %v", err)
	}
	m := &Manager{
		dir:           dataDir,
		keyDir:        keyDir,
		mihomoDir:     mihomoDir,
		mihomo:        svc,
		tasks:         map[string]*Task{},
		egressMode:    EgressModeMihomo,
		noProxy:       traffic.NormalizeNoProxy(""),
		mihomoCfg:     cfg,
		mihomoCfgInit: true,
	}
	svc.SetNoProxy(m.noProxy)
	t.Cleanup(func() {
		_ = m.Close()
		safedial.SetManagedProxyAddrs(nil)
		safedial.SetBlockedLoopbackAddrs(nil)
	})
	return m
}

// =============================================================================
// 1. Auth enforcement on ALL 18 /api/proxy/* routes
// =============================================================================

func TestF406ProxyRoutesRequireAuth(t *testing.T) {
	s := &Server{jwtKey: []byte("f406-auth-probe-key-0123456789ab")}
	h := s.Handler()

	routes := []struct {
		method string
		path   string
	}{
		{http.MethodGet, "/api/proxy/status"},
		{http.MethodGet, "/api/proxy/config"},
		{http.MethodPut, "/api/proxy/config"},
		{http.MethodGet, "/api/proxy/mihomo/yaml"},
		{http.MethodPut, "/api/proxy/mihomo/yaml"},
		{http.MethodPost, "/api/proxy/mihomo/subscription/fetch"},
		{http.MethodPost, "/api/proxy/mihomo/nodes/compile"},
		{http.MethodPost, "/api/proxy/mihomo/start"},
		{http.MethodPost, "/api/proxy/mihomo/stop"},
		{http.MethodPost, "/api/proxy/mihomo/restart"},
		{http.MethodPost, "/api/proxy/mihomo/install"},
		{http.MethodGet, "/api/proxy/mihomo/proxies"},
		{http.MethodPut, "/api/proxy/mihomo/proxies/select"},
		{http.MethodPost, "/api/proxy/mihomo/proxies/delay"},
		{http.MethodPut, "/api/proxy/mihomo/mode"},
		{http.MethodGet, "/api/proxy/mihomo/connections"},
		{http.MethodDelete, "/api/proxy/mihomo/connections"},
		{http.MethodGet, "/api/proxy/mihomo/logs"},
	}

	for _, rt := range routes {
		req := httptest.NewRequest(rt.method, rt.path, strings.NewReader(`{}`))
		req.Header.Set("Content-Type", "application/json")
		rec := httptest.NewRecorder()
		func() {
			defer func() {
				if p := recover(); p != nil {
					t.Fatalf("AUTH BYPASS: %s %s panicked inside handler without token: %v", rt.method, rt.path, p)
				}
			}()
			h.ServeHTTP(rec, req)
		}()
		if rec.Code != http.StatusUnauthorized {
			t.Errorf("%s %s without token = %d (body=%q), want 401", rt.method, rt.path, rec.Code, rec.Body.String())
		}
	}
}

// =============================================================================
// 2. keyDir isolation (Mihomo files MUST NEVER live inside dataDir)
// =============================================================================

func TestF406KeyDirIsolationOutsideDataDir(t *testing.T) {
	root := t.TempDir()
	dataDir := filepath.Join(root, "data")
	keyDir := filepath.Join(root, "keys")

	// Normal keyDir outside dataDir -> <keyDir>/mihomo
	got := resolveMihomoDir(keyDir, dataDir)
	want := filepath.Join(keyDir, "mihomo")
	if got != want {
		t.Fatalf("resolveMihomoDir(%q, %q) = %q, want %q", keyDir, dataDir, got, want)
	}
	if pathWithinOrEqual(got, dataDir) {
		t.Fatalf("mihomo dir %q must never be inside dataDir %q", got, dataDir)
	}

	// Even if caller mistakenly passes keyDir == dataDir or subdir of dataDir,
	// resolveMihomoDir must refuse to place Mihomo inside dataDir.
	gotSame := resolveMihomoDir(dataDir, dataDir)
	if pathWithinOrEqual(gotSame, dataDir) {
		t.Fatalf("keyDir==dataDir placed mihomo inside dataDir: %q", gotSame)
	}
	gotSub := resolveMihomoDir(filepath.Join(dataDir, "nested"), dataDir)
	if pathWithinOrEqual(gotSub, dataDir) {
		t.Fatalf("keyDir inside dataDir placed mihomo inside dataDir: %q", gotSub)
	}

	// Empty keyDir defaults outside dataDir.
	gotEmpty := resolveMihomoDir("", dataDir)
	if pathWithinOrEqual(gotEmpty, dataDir) {
		t.Fatalf("empty keyDir placed mihomo inside dataDir: %q", gotEmpty)
	}
}

// =============================================================================
// 3. EffectiveLLMProxy 3-state precedence + loopback & custom NO_PROXY bypass
// =============================================================================

func TestF406EffectiveLLMProxyPrecedence(t *testing.T) {
	bin := buildFakeMihomoBinary(t)
	m := newTestMihomoManager(t, bin)
	cfg := m.MihomoConfig()
	cfg.ProxyLLM = true
	if err := m.SaveMihomoConfig(cfg); err != nil {
		t.Fatalf("SaveMihomoConfig: %v", err)
	}
	if err := m.SetNoProxy("*.corp.internal"); err != nil {
		t.Fatalf("SetNoProxy: %v", err)
	}
	if err := m.mihomo.Start(context.Background()); err != nil {
		t.Fatalf("start fake mihomo: %v", err)
	}
	mihomoURL := m.mihomo.MixedProxyURL()
	if mihomoURL == "" {
		t.Fatal("expected non-empty MixedProxyURL after Start")
	}

	cases := []struct {
		name         string
		profileProxy string
		baseURL      string
		proxyLLM     bool
		wantProxy    string
		wantRoute    string
	}{
		{"direct sentinel lowercase", "direct", "https://api.openai.com/v1", true, "", "direct"},
		{"direct sentinel uppercase", " DIRECT ", "https://api.openai.com/v1", true, "", "direct"},
		{"custom proxy overrides mihomo", "socks5h://10.0.0.5:1080", "https://api.openai.com/v1", true, "socks5h://10.0.0.5:1080", "custom"},
		{"inherit + proxy_llm ON + public URL", "", "https://api.openai.com/v1", true, mihomoURL, "mihomo"},
		{"inherit + proxy_llm ON + empty baseURL", "", "", true, mihomoURL, "mihomo"},
		{"inherit + proxy_llm OFF", "", "https://api.openai.com/v1", false, "", "direct"},
		{"inherit + loopback 127.0.0.1 auto-bypass", "", "http://127.0.0.1:11434/v1", true, "", "direct"},
		{"inherit + localhost auto-bypass", "", "http://localhost:8000/v1", true, "", "direct"},
		{"inherit + custom NO_PROXY auto-bypass", "", "https://llm.corp.internal/v1", true, "", "direct"},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			c := m.MihomoConfig()
			c.ProxyLLM = tc.proxyLLM
			if err := m.SaveMihomoConfig(c); err != nil {
				t.Fatal(err)
			}
			gotProxy, gotRoute := m.EffectiveLLMProxy(tc.profileProxy, tc.baseURL)
			if gotProxy != tc.wantProxy || gotRoute != tc.wantRoute {
				t.Fatalf("EffectiveLLMProxy(%q, %q) = (%q, %q), want (%q, %q)",
					tc.profileProxy, tc.baseURL, gotProxy, gotRoute, tc.wantProxy, tc.wantRoute)
			}
		})
	}
}

// =============================================================================
// 4. EffectiveWebSearchProxy (deepseek follows LLM, inherit, custom, "direct")
// =============================================================================

func TestF406EffectiveWebSearchProxy(t *testing.T) {
	bin := buildFakeMihomoBinary(t)
	m := newTestMihomoManager(t, bin)
	cfg := m.MihomoConfig()
	cfg.ProxyLLM = true
	cfg.ProxyWebSearch = true
	if err := m.SaveMihomoConfig(cfg); err != nil {
		t.Fatal(err)
	}
	if err := m.mihomo.Start(context.Background()); err != nil {
		t.Fatalf("start fake mihomo: %v", err)
	}
	mihomoURL := m.mihomo.MixedProxyURL()

	// 1. Inherit ("") on ddgs follows Mihomo when ProxyWebSearch=true.
	if p, r := m.EffectiveWebSearchProxy("ddgs", "", ""); p != mihomoURL || r != "mihomo" {
		t.Fatalf("ddgs inherit = (%q, %q), want (%q, mihomo)", p, r, mihomoURL)
	}

	// 2. deepseek follows active LLM profile policy:
	//    - active LLM inherits + ProxyLLM=true -> mihomo
	if p, r := m.EffectiveWebSearchProxy("deepseek", "", "https://api.deepseek.com/anthropic"); p != mihomoURL || r != "mihomo" {
		t.Fatalf("deepseek inherit LLM = (%q, %q), want (%q, mihomo)", p, r, mihomoURL)
	}
	//    - active LLM is "direct" -> direct (even though ProxyWebSearch=true!)
	if p, r := m.EffectiveWebSearchProxy("deepseek", "direct", "https://api.deepseek.com/anthropic"); p != "" || r != "direct" {
		t.Fatalf("deepseek with direct LLM = (%q, %q), want ('', direct)", p, r)
	}
	//    - active LLM has custom proxy -> custom
	if p, r := m.EffectiveWebSearchProxy("deepseek", "http://10.1.1.1:8080", "https://api.deepseek.com/anthropic"); p != "http://10.1.1.1:8080" || r != "custom" {
		t.Fatalf("deepseek with custom LLM = (%q, %q), want (custom)", p, r)
	}

	// 3. Explicit web_search_proxy="direct" forces direct for all backends.
	m.mu.Lock()
	m.webSearchProxy = "direct"
	m.mu.Unlock()
	if p, r := m.EffectiveWebSearchProxy("ddgs", "", ""); p != "" || r != "direct" {
		t.Fatalf("web_search_proxy=direct = (%q, %q), want ('', direct)", p, r)
	}

	// 4. Explicit custom web_search_proxy overrides Mihomo.
	m.mu.Lock()
	m.webSearchProxy = "socks5h://127.0.0.1:1080"
	m.mu.Unlock()
	if p, r := m.EffectiveWebSearchProxy("brave-free", "", ""); p != "socks5h://127.0.0.1:1080" || r != "custom" {
		t.Fatalf("custom web_search_proxy = (%q, %q), want (socks5h, custom)", p, r)
	}

	// 5. Manual mode fallback when web_search_proxy="" and non-deepseek.
	m.mu.Lock()
	m.webSearchProxy = ""
	m.egressMode = EgressModeManual
	m.globalProxy = "http://127.0.0.1:8080"
	m.mu.Unlock()
	if p, r := m.EffectiveWebSearchProxy("tavily", "", ""); p != "http://127.0.0.1:8080" || r != "manual" {
		t.Fatalf("manual fallback = (%q, %q), want (http://127.0.0.1:8080, manual)", p, r)
	}
}

// =============================================================================
// 5. AgentProxyConfig (Security+Capture, Security-NoCapture, General Mode) +
//    safedial controller blocking + Chromium bypass + stdio MCP env injection
// =============================================================================

func TestF406AgentProxyConfigSafedialAndMCPHelpers(t *testing.T) {
	bin := buildFakeMihomoBinary(t)
	m := newTestMihomoManager(t, bin)
	tr, err := traffic.Open(filepath.Join(m.dir, "traffic"), fmt.Sprintf("127.0.0.1:%d", freeLoopbackPort(t)))
	if err != nil {
		t.Fatalf("traffic.Open: %v", err)
	}
	m.traffic = tr
	m.trafficOn = true

	if err := m.mihomo.Start(context.Background()); err != nil {
		t.Fatalf("start fake mihomo: %v", err)
	}
	if err := m.SetNoProxy(".internal.local, 10.0.0.0/8"); err != nil {
		t.Fatal(err)
	}
	mihomoURL := m.mihomo.MixedProxyURL()

	// Security + Capture ON -> MITM primary, Mihomo egress, CA present, DisableEnvProxy=true.
	secCap := m.AgentProxyConfig(true)
	if secCap.ProxyAddr != tr.ProxyAddr() || secCap.ProxyCACert == "" || secCap.EgressProxyAddr != mihomoURL || !secCap.DisableEnvProxy {
		t.Fatalf("Security+Capture AgentProxyConfig = %+v, want MITM->Mihomo with CA", secCap)
	}
	if !strings.Contains(secCap.NoProxy, "127.0.0.1,localhost,::1") || !strings.Contains(secCap.NoProxy, ".internal.local") {
		t.Fatalf("unexpected NoProxy: %q", secCap.NoProxy)
	}

	// General Mode (captureAllowed=false) EVEN with trafficOn=true -> Mihomo directly, NO MITM CA!
	genCfg := m.AgentProxyConfig(false)
	if genCfg.ProxyAddr != mihomoURL || genCfg.ProxyCACert != "" || genCfg.EgressProxyAddr != mihomoURL || !genCfg.DisableEnvProxy {
		t.Fatalf("General Mode AgentProxyConfig = %+v, want Mihomo without CA", genCfg)
	}

	// Security + Capture OFF -> Mihomo directly, NO MITM CA.
	m.mu.Lock()
	m.trafficOn = false
	m.mu.Unlock()
	secNoCap := m.AgentProxyConfig(true)
	if secNoCap.ProxyAddr != mihomoURL || secNoCap.ProxyCACert != "" || secNoCap.EgressProxyAddr != mihomoURL {
		t.Fatalf("Security-NoCapture AgentProxyConfig = %+v, want Mihomo without CA", secNoCap)
	}

	// safedial security: Mihomo controller port MUST be blocked; MITM & Mihomo mixed MUST be managed.
	ctrlAddr := m.mihomo.ControllerAddr()
	if !safedial.IsBlockedLoopbackAddr(ctrlAddr) {
		t.Fatalf("Mihomo controller %q must be registered in safedial blocked loopback addrs", ctrlAddr)
	}
	if !safedial.IsManagedProxyAddr(proxyHostPort(mihomoURL)) {
		t.Fatalf("Mihomo mixed %q must be registered in safedial managed proxy addrs", mihomoURL)
	}
	if !safedial.IsManagedProxyAddr(proxyHostPort(tr.ProxyAddr())) {
		t.Fatalf("MITM proxy %q must be registered in safedial managed proxy addrs", tr.ProxyAddr())
	}

	// Chromium bypass list & stripProxyArgs.
	bypass := chromiumProxyBypassList(m.NoProxy())
	for _, want := range []string{"127.0.0.1", "localhost", "::1", "*.internal.local", "10.0.0.0/8"} {
		if !strings.Contains(bypass, want) {
			t.Fatalf("chromiumProxyBypassList(%q) = %q, missing %q", m.NoProxy(), bypass, want)
		}
	}
	stripped := stripProxyArgs([]string{
		"@playwright/mcp", "--headless",
		"--proxy-server", "http://old:1",
		"--proxy-bypass=old",
		"--proxy-bypass-list=127.0.0.1",
		"--proxy-server=http://old2:2",
	})
	if len(stripped) != 2 || stripped[0] != "@playwright/mcp" || stripped[1] != "--headless" {
		t.Fatalf("stripProxyArgs unexpected result: %v", stripped)
	}

	// stdio MCP proxy env injection: non-browser inherits missing vars, preserves existing (case-insensitive), skips browser.
	envInjected := injectStdioMCPProxyEnv(m, "custom-tool-mcp", map[string]string{
		"API_TOKEN":  "tok",
		"http_proxy": "http://user-override:9999",
	})
	if envInjected["http_proxy"] != "http://user-override:9999" {
		t.Fatalf("existing lowercase http_proxy was overwritten: %v", envInjected)
	}
	if _, dup := envInjected["HTTP_PROXY"]; dup {
		t.Fatalf("HTTP_PROXY must not be injected when lowercase http_proxy already exists: %v", envInjected)
	}
	if envInjected["HTTPS_PROXY"] != mihomoURL || envInjected["ALL_PROXY"] != mihomoURL {
		t.Fatalf("missing HTTPS_PROXY/ALL_PROXY injection: %v", envInjected)
	}
	if !strings.Contains(envInjected["NO_PROXY"], "127.0.0.1") {
		t.Fatalf("missing NO_PROXY injection: %v", envInjected)
	}
	browserEnv := injectStdioMCPProxyEnv(m, browserMCPName, map[string]string{"A": "1"})
	if _, has := browserEnv["HTTP_PROXY"]; has {
		t.Fatalf("browser MCP should not receive stdio proxy env injection: %v", browserEnv)
	}
}

// =============================================================================
// 6. C1: customtool.go no double http://, socks5h, direct, NO_PROXY
// =============================================================================

func TestF406C1CustomToolProxyAndNoDoubleScheme(t *testing.T) {
	m := &Manager{
		egressMode:  EgressModeManual,
		globalProxy: "http://127.0.0.1:17890",
		noProxy:     traffic.NormalizeNoProxy(".internal.corp"),
	}
	s := &Server{m: m}

	// 1. UseRecordingProxy when ProxyAddr() already has "http://" must NOT double-prepend "http://".
	tr, err := s.httpProxyTransport(httpExec{UseRecordingProxy: true})
	if err != nil {
		t.Fatalf("httpProxyTransport(UseRecordingProxy=true) failed: %v", err)
	}
	if tr == nil || tr.Proxy == nil {
		t.Fatalf("expected non-nil transport & proxy func")
	}
	reqPub, _ := http.NewRequest(http.MethodGet, "https://example.com/", nil)
	pu, err := tr.Proxy(reqPub)
	if err != nil || pu == nil || pu.String() != "http://127.0.0.1:17890" {
		t.Fatalf("public request proxy = (%v, %v), want http://127.0.0.1:17890", pu, err)
	}
	// Loopback target must bypass via NO_PROXY.
	reqLocal, _ := http.NewRequest(http.MethodGet, "http://127.0.0.1:8080/health", nil)
	if puLocal, err := tr.Proxy(reqLocal); err != nil || puLocal != nil {
		t.Fatalf("loopback target should bypass proxy, got (%v, %v)", puLocal, err)
	}

	// 2. socks5h scheme works cleanly without double scheme.
	m.globalProxy = "socks5h://127.0.0.1:1080"
	trSocks, err := s.httpProxyTransport(httpExec{UseRecordingProxy: true})
	if err != nil || trSocks == nil || trSocks.Proxy == nil {
		t.Fatalf("socks5h httpProxyTransport failed: (%v, %v)", trSocks, err)
	}
	if puSocks, err := trSocks.Proxy(reqPub); err != nil || puSocks == nil || puSocks.String() != "socks5h://127.0.0.1:1080" {
		t.Fatalf("socks5h proxy = (%v, %v), want socks5h://127.0.0.1:1080", puSocks, err)
	}

	// 3. Explicit "direct" sentinel returns explicit direct transport (Proxy: nil).
	trDirect, err := s.httpProxyTransport(httpExec{Proxy: "direct"})
	if err != nil || trDirect == nil || trDirect.Proxy != nil {
		t.Fatalf("direct sentinel transport = (%v, %v), want &http.Transport{Proxy:nil}", trDirect, err)
	}

	// 4. Invalid proxy still fails closed (B-32).
	if trBad, err := s.httpProxyTransport(httpExec{Proxy: "ftp://bad:21"}); err == nil || trBad != nil {
		t.Fatalf("invalid proxy must fail closed, got (%v, %v)", trBad, err)
	}
}

// =============================================================================
// 7. C5: refreshEgressAndAgents invalidates profChatAgents, provByProfile, taskAgents
// =============================================================================

func TestF406C5RefreshEgressInvalidatesAllAgentCaches(t *testing.T) {
	s := &Server{
		m: &Manager{
			egressMode: EgressModeDirect,
			noProxy:    traffic.NormalizeNoProxy(""),
		},
		profChatAgents: map[int64]*agent.ChatAgent{
			42: agent.NewChatAgent(nil, "m", t.TempDir(), nil, 0),
		},
		provByProfile: map[int64]*provEntry{
			42: {cfg: agent.Config{Model: "m"}},
		},
		taskAgents: map[string]*taskAgentBundle{
			"task-1": {},
		},
	}

	beforeProvGen := s.provCacheGen
	beforeTaskGen := s.taskAgentGen

	s.refreshEgressAndAgents()

	if len(s.profChatAgents) != 0 {
		t.Fatalf("profChatAgents not invalidated: %d entries remain", len(s.profChatAgents))
	}
	if len(s.provByProfile) != 0 || s.provCacheGen <= beforeProvGen {
		t.Fatalf("provByProfile not invalidated: len=%d gen=%d (before=%d)", len(s.provByProfile), s.provCacheGen, beforeProvGen)
	}
	if len(s.taskAgents) != 0 || s.taskAgentGen <= beforeTaskGen {
		t.Fatalf("taskAgents not invalidated: len=%d gen=%d (before=%d)", len(s.taskAgents), s.taskAgentGen, beforeTaskGen)
	}
}

// =============================================================================
// 8. C6: B-01 still blocks caller proxy override on stored key while allowing
//        trusted Mihomo inherit routing
// =============================================================================

func TestF406C6B01GuardWithTrustedMihomoInherit(t *testing.T) {
	// Spin up a local fake HTTP proxy that records requests and serves a mock
	// Anthropic /v1/messages & /v1/models response directly.
	var proxyHits int64
	mockProxy := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		atomic.AddInt64(&proxyHits, 1)
		w.Header().Set("content-type", "application/json")
		if strings.Contains(r.URL.Path, "/models") {
			_, _ = w.Write([]byte(`{"data":[{"id":"claude-via-mihomo"}]}`))
			return
		}
		_, _ = w.Write([]byte(`{"id":"msg","type":"message","role":"assistant","model":"m","content":[{"type":"text","text":"OK"}],"stop_reason":"end_turn","usage":{"input_tokens":1,"output_tokens":1}}`))
	}))
	defer mockProxy.Close()

	// Parse mockProxy's port so we can simulate Mihomo running on that mixed_port.
	u, err := http.NewRequest(http.MethodGet, mockProxy.URL, nil)
	if err != nil {
		t.Fatal(err)
	}
	_, portStr, _ := net.SplitHostPort(u.URL.Host)
	var mockMixedPort int
	_, _ = fmt.Sscanf(portStr, "%d", &mockMixedPort)

	bin := buildFakeMihomoBinary(t)
	m := newTestMihomoManager(t, bin)
	cfg := m.MihomoConfig()
	cfg.ProxyLLM = true
	// Start fake Mihomo with its own controller port, then update MixedPort to mockProxy
	// only to verify transport routing through EffectiveLLMProxy.
	if err := m.SaveMihomoConfig(cfg); err != nil {
		t.Fatal(err)
	}
	if err := m.mihomo.Start(context.Background()); err != nil {
		t.Fatalf("start fake mihomo: %v", err)
	}
	// Point Mihomo's MixedPort at our mockProxy listener so MixedProxyURL() hits mockProxy.
	cfg.MixedPort = mockMixedPort
	if err := m.SaveMihomoConfig(cfg); err != nil {
		t.Fatal(err)
	}
	m.syncEgressRuntime()

	// Use an external-looking HTTP base URL (not loopback, so NO_PROXY doesn't bypass it).
	const remoteBase = "http://llm-provider.example.invalid/v1"
	llmCfg := agent.ConfigFrom("anthropic", "m", remoteBase, "sk-stored-f406-key", "")
	llmCfg.Format = llm.FormatAnthropic
	llmCfg.Stream = false

	s := &Server{
		m:           m,
		ctx:         context.Background(),
		llmCfg:      llmCfg,
		llmRawProxy: "",
	}

	// 1. B-01 MUST still reject caller-injected proxy when using stored key!
	badReqBody, _ := json.Marshal(map[string]any{
		"provider": "anthropic", "model": "m",
		"base_url": remoteBase, "api_key": "",
		"proxy": "http://127.0.0.1:8888", "streaming": false,
	})
	recBad := httptest.NewRecorder()
	s.testLLM(recBad, httptest.NewRequest(http.MethodPost, "/api/llm/test", bytes.NewReader(badReqBody)))
	if recBad.Code != http.StatusBadRequest {
		t.Fatalf("B-01 stored key + caller proxy override expected 400, got %d body=%s", recBad.Code, recBad.Body.String())
	}
	if atomic.LoadInt64(&proxyHits) != 0 {
		t.Fatalf("rejected B-01 request must not hit proxy")
	}

	// 2. Stored key with inherit proxy ("") MUST transparently route via Mihomo!
	okReqBody, _ := json.Marshal(map[string]any{
		"provider": "anthropic", "model": "m",
		"base_url": remoteBase, "api_key": "",
		"proxy": "", "streaming": false,
	})
	recOK := httptest.NewRecorder()
	s.testLLM(recOK, httptest.NewRequest(http.MethodPost, "/api/llm/test", bytes.NewReader(okReqBody)))
	if recOK.Code != http.StatusOK || !strings.Contains(recOK.Body.String(), `"ok":true`) {
		t.Fatalf("stored key inherit via Mihomo expected ok:true, got %d body=%s", recOK.Code, recOK.Body.String())
	}
	if atomic.LoadInt64(&proxyHits) < 1 {
		t.Fatalf("expected testLLM inherit to route through Mihomo mixed proxy, hits=%d", atomic.LoadInt64(&proxyHits))
	}

	// 3. pgListModels with own key and inherit proxy ("") also routes through Mihomo!
	before := atomic.LoadInt64(&proxyHits)
	modelsBody, _ := json.Marshal(map[string]any{
		"provider": "anthropic",
		"base_url": remoteBase,
		"api_key":  "sk-own-models-key",
		"proxy":    "",
	})
	recModels := httptest.NewRecorder()
	s.pgListModels(recModels, httptest.NewRequest(http.MethodPost, "/api/llm/models", bytes.NewReader(modelsBody)))
	if recModels.Code != http.StatusOK || !strings.Contains(recModels.Body.String(), `"claude-via-mihomo"`) {
		t.Fatalf("pgListModels inherit via Mihomo expected claude-via-mihomo, got %d body=%s", recModels.Code, recModels.Body.String())
	}
	if atomic.LoadInt64(&proxyHits) <= before {
		t.Fatalf("expected pgListModels to route through Mihomo mixed proxy")
	}
}

// =============================================================================
// 9. C10: validateLLMProfile, web_search_proxy validation, brave-free B-01 fix
// =============================================================================

func TestF406C10ValidationAndBraveFreeGuard(t *testing.T) {
	// 1. validateLLMProfile accepts "", "direct", "http/https/socks5/socks5h", rejects invalid.
	for _, good := range []string{"", "direct", "DIRECT", "http://127.0.0.1:7890", "socks5h://user:pass@127.0.0.1:1080"} {
		p := &db.LLMProfile{Name: "p", Format: "openai", Model: "gpt-4o", Proxy: good}
		if bad := validateLLMProfile(p); bad != "" {
			t.Errorf("validateLLMProfile(proxy=%q) unexpectedly failed: %s", good, bad)
		}
	}
	for _, badProxy := range []string{"ftp://127.0.0.1:21", "127.0.0.1:8080", "http://", "file:///etc/passwd"} {
		p := &db.LLMProfile{Name: "p", Format: "openai", Model: "gpt-4o", Proxy: badProxy}
		if bad := validateLLMProfile(p); bad == "" {
			t.Errorf("validateLLMProfile(proxy=%q) should have been rejected", badProxy)
		}
	}

	// 2. putSettings validates web_search_proxy (returns 400 before touching PG).
	s := &Server{m: &Manager{
		webSearchBackend: "brave-free",
		braveKey:         "stored-brave-secret-key",
		webSearchProxy:   "",
	}}
	recBadWS := httptest.NewRecorder()
	s.putSettings(recBadWS, httptest.NewRequest(http.MethodPut, "/api/settings",
		bytes.NewBufferString(`{"web_search_proxy":"ftp://bad:21"}`)))
	if recBadWS.Code != http.StatusBadRequest {
		t.Fatalf("putSettings invalid web_search_proxy expected 400, got %d body=%s", recBadWS.Code, recBadWS.Body.String())
	}

	// 3. testWebSearch B-01 guard for "brave-free" (was mistakenly "brave" before F406!).
	recBraveOverride := httptest.NewRecorder()
	s.testWebSearch(recBraveOverride, httptest.NewRequest(http.MethodPost, "/api/settings/web-search/test",
		bytes.NewBufferString(`{"web_search_backend":"brave-free","web_search_proxy":"http://attacker.invalid:8888"}`)))
	if recBraveOverride.Code != http.StatusBadRequest {
		t.Fatalf("testWebSearch brave-free with stored key + caller proxy override expected 400, got %d body=%s",
			recBraveOverride.Code, recBraveOverride.Body.String())
	}
}

// =============================================================================
// 10. C11 & C12: GET /api/traffic empty when capture off + LLMProfile masking
// =============================================================================

func TestF406C11C12TrafficAndProfileMasking(t *testing.T) {
	tr, err := traffic.Open(filepath.Join(t.TempDir(), "traffic"), fmt.Sprintf("127.0.0.1:%d", freeLoopbackPort(t)))
	if err != nil {
		t.Fatalf("traffic.Open: %v", err)
	}
	defer tr.Close()

	m := &Manager{
		traffic:     tr,
		trafficOn:   false,
		egressMode:  EgressModeManual,
		globalProxy: "http://alice:supersecret@proxy.corp:8080",
	}
	s := &Server{m: m}

	// Capture OFF -> GET /api/traffic MUST return proxy: "" (never leak global_proxy!).
	rec := httptest.NewRecorder()
	s.getTraffic(rec, httptest.NewRequest(http.MethodGet, "/api/traffic", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("getTraffic status = %d", rec.Code)
	}
	var payload map[string]any
	if err := json.Unmarshal(rec.Body.Bytes(), &payload); err != nil {
		t.Fatal(err)
	}
	if payload["enabled"] != false || payload["proxy"] != "" {
		t.Fatalf("getTraffic with capture OFF = (enabled=%v, proxy=%q), want (false, '')", payload["enabled"], payload["proxy"])
	}
	if strings.Contains(rec.Body.String(), "supersecret") {
		t.Fatalf("getTraffic leaked global proxy credentials: %s", rec.Body.String())
	}

	// Capture ON -> GET /api/traffic returns MITM proxy addr.
	m.trafficOn = true
	recOn := httptest.NewRecorder()
	s.getTraffic(recOn, httptest.NewRequest(http.MethodGet, "/api/traffic", nil))
	var payloadOn map[string]any
	_ = json.Unmarshal(recOn.Body.Bytes(), &payloadOn)
	if payloadOn["enabled"] != true || payloadOn["proxy"] != tr.ProxyAddr() {
		t.Fatalf("getTraffic with capture ON = (enabled=%v, proxy=%q), want (true, %q)", payloadOn["enabled"], payloadOn["proxy"], tr.ProxyAddr())
	}

	// LLMProfileDTO masking & effective_proxy_route.
	dtos := llmProfileDTOsWithManager([]*db.LLMProfile{
		{ID: 1, Name: "custom", Proxy: "http://bob:hunter2@proxy.corp:3128", BaseURL: "https://api.openai.com/v1"},
		{ID: 2, Name: "direct", Proxy: "direct", BaseURL: "https://api.deepseek.com"},
		{ID: 3, Name: "inherit", Proxy: "", BaseURL: "https://api.anthropic.com"},
	}, m)
	if dtos[0].ProxyMasked != "http://***@proxy.corp:3128" || dtos[0].EffectiveProxyRoute != "custom" {
		t.Fatalf("dto[0] = (masked=%q, route=%q), want (http://***@proxy.corp:3128, custom)", dtos[0].ProxyMasked, dtos[0].EffectiveProxyRoute)
	}
	if dtos[1].EffectiveProxyRoute != "direct" {
		t.Fatalf("dto[1] route = %q, want direct", dtos[1].EffectiveProxyRoute)
	}
	if dtos[2].EffectiveProxyRoute != "direct" {
		t.Fatalf("dto[2] route = %q, want direct (mihomo off)", dtos[2].EffectiveProxyRoute)
	}
}

// =============================================================================
// 11. /api/proxy/* REST endpoints, secret redaction, fake sidecar E2E &
//     all 8 live conflict detectors
// =============================================================================

func TestF406ProxyRESTEndpointsAndConflictDetector(t *testing.T) {
	bin := buildFakeMihomoBinary(t)
	m := newTestMihomoManager(t, bin)
	s := &Server{
		m:              m,
		ctx:            context.Background(),
		profChatAgents: map[int64]*agent.ChatAgent{},
		provByProfile:  map[int64]*provEntry{},
		taskAgents:     map[string]*taskAgentBundle{},
	}

	// 1. PUT /api/proxy/config with subscription_url -> GET must redact it,
	//    subsequent unrelated PUT must preserve it, clear_subscription_url must wipe it.
	const rawSub = "https://sub.example.com/api/v1/client/subscribe?token=topsecret999"
	putBody := fmt.Sprintf(`{"egress_mode":"mihomo","global_proxy":"http://user:pw@127.0.0.1:7890","no_proxy":"*.corp.local","mihomo":{"subscription_url":%q,"proxy_llm":true}}`, rawSub)
	rec := httptest.NewRecorder()
	s.proxyPutConfig(rec, httptest.NewRequest(http.MethodPut, "/api/proxy/config", strings.NewReader(putBody)))
	if rec.Code != http.StatusOK {
		t.Fatalf("PUT /api/proxy/config status=%d body=%s", rec.Code, rec.Body.String())
	}
	if strings.Contains(rec.Body.String(), "topsecret999") {
		t.Fatalf("PUT /api/proxy/config leaked raw subscription_url: %s", rec.Body.String())
	}

	recGet := httptest.NewRecorder()
	s.proxyGetConfig(recGet, httptest.NewRequest(http.MethodGet, "/api/proxy/config", nil))
	if recGet.Code != http.StatusOK {
		t.Fatalf("GET /api/proxy/config status=%d", recGet.Code)
	}
	if strings.Contains(recGet.Body.String(), "topsecret999") {
		t.Fatalf("GET /api/proxy/config leaked raw subscription_url: %s", recGet.Body.String())
	}
	var cfgResp ProxyConfigResponse
	if err := json.Unmarshal(recGet.Body.Bytes(), &cfgResp); err != nil {
		t.Fatal(err)
	}
	if !cfgResp.Mihomo.SubscriptionURLSet || cfgResp.Mihomo.SubscriptionURL != "" || cfgResp.Mihomo.SubscriptionURLMasked == "" {
		t.Fatalf("unexpected redacted subscription fields: %+v", cfgResp.Mihomo)
	}
	if cfgResp.GlobalProxyMasked != "http://***@127.0.0.1:7890" {
		t.Fatalf("global_proxy_masked = %q", cfgResp.GlobalProxyMasked)
	}

	// Unrelated PUT without subscription_url must preserve stored subscription_url.
	recPreserve := httptest.NewRecorder()
	s.proxyPutConfig(recPreserve, httptest.NewRequest(http.MethodPut, "/api/proxy/config",
		strings.NewReader(`{"mihomo":{"log_level":"info"}}`)))
	if recPreserve.Code != http.StatusOK {
		t.Fatalf("unrelated PUT status=%d body=%s", recPreserve.Code, recPreserve.Body.String())
	}
	if m.MihomoConfig().SubscriptionURL != rawSub {
		t.Fatalf("unrelated PUT wiped stored subscription_url: got %q", m.MihomoConfig().SubscriptionURL)
	}

	// clear_subscription_url must wipe it.
	recClear := httptest.NewRecorder()
	s.proxyPutConfig(recClear, httptest.NewRequest(http.MethodPut, "/api/proxy/config",
		strings.NewReader(`{"clear_subscription_url":true}`)))
	if recClear.Code != http.StatusOK {
		t.Fatalf("clear PUT status=%d body=%s", recClear.Code, recClear.Body.String())
	}
	if m.MihomoConfig().SubscriptionURL != "" {
		t.Fatalf("clear_subscription_url did not clear stored URL")
	}

	// 2. PUT & GET /api/proxy/mihomo/yaml (valid & invalid).
	recBadYAML := httptest.NewRecorder()
	s.proxyMihomoPutYAML(recBadYAML, httptest.NewRequest(http.MethodPut, "/api/proxy/mihomo/yaml",
		strings.NewReader(`{"yaml":":::not:valid:yaml: ["}`)))
	if recBadYAML.Code != http.StatusBadRequest {
		t.Fatalf("invalid YAML expected 400, got %d body=%s", recBadYAML.Code, recBadYAML.Body.String())
	}

	validYAML := "proxies: []\nrules:\n  - MATCH,DIRECT\n"
	yamlBody, _ := json.Marshal(map[string]string{"yaml": validYAML})
	recYAML := httptest.NewRecorder()
	s.proxyMihomoPutYAML(recYAML, httptest.NewRequest(http.MethodPut, "/api/proxy/mihomo/yaml", bytes.NewReader(yamlBody)))
	if recYAML.Code != http.StatusOK {
		t.Fatalf("valid YAML PUT status=%d body=%s", recYAML.Code, recYAML.Body.String())
	}
	recGetYAML := httptest.NewRecorder()
	s.proxyMihomoGetYAML(recGetYAML, httptest.NewRequest(http.MethodGet, "/api/proxy/mihomo/yaml", nil))
	if recGetYAML.Code != http.StatusOK || !strings.Contains(recGetYAML.Body.String(), "MATCH,DIRECT") {
		t.Fatalf("GET yaml unexpected: %d %s", recGetYAML.Code, recGetYAML.Body.String())
	}

	// 3. POST /api/proxy/mihomo/nodes/compile (preview + apply).
	nodesBody := `{"apply":true,"nodes":[{"name":"Office-Socks","type":"socks5","server":"10.2.3.4","port":1080}]}`
	recNodes := httptest.NewRecorder()
	s.proxyMihomoCompileNodes(recNodes, httptest.NewRequest(http.MethodPost, "/api/proxy/mihomo/nodes/compile", strings.NewReader(nodesBody)))
	if recNodes.Code != http.StatusOK || !strings.Contains(recNodes.Body.String(), "Office-Socks") {
		t.Fatalf("compile nodes failed: %d %s", recNodes.Code, recNodes.Body.String())
	}
	if m.MihomoConfig().ConfigSource != mihomo.ConfigSourceNodes {
		t.Fatalf("apply=true should set config_source=nodes, got %q", m.MihomoConfig().ConfigSource)
	}

	// 4. POST /api/proxy/mihomo/subscription/fetch against mock httptest.Server.
	subSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte("proxies:\n  - name: SubNode\n    type: socks5\n    server: 1.2.3.4\n    port: 1080\nrules:\n  - MATCH,DIRECT\n"))
	}))
	defer subSrv.Close()
	fetchBody, _ := json.Marshal(map[string]any{"url": subSrv.URL + "/sub?token=secret777", "save_url": true})
	recFetch := httptest.NewRecorder()
	s.proxyMihomoFetchSubscription(recFetch, httptest.NewRequest(http.MethodPost, "/api/proxy/mihomo/subscription/fetch", bytes.NewReader(fetchBody)))
	if recFetch.Code != http.StatusOK {
		t.Fatalf("subscription fetch failed: %d %s", recFetch.Code, recFetch.Body.String())
	}
	if strings.Contains(recFetch.Body.String(), "secret777") {
		t.Fatalf("subscription fetch response leaked raw token: %s", recFetch.Body.String())
	}

	// 5. Full fake Mihomo sidecar E2E via REST: start -> status -> proxies -> select -> delay -> mode -> connections -> logs -> stop.
	recStart := httptest.NewRecorder()
	s.proxyMihomoStart(recStart, httptest.NewRequest(http.MethodPost, "/api/proxy/mihomo/start", nil))
	if recStart.Code != http.StatusOK {
		t.Fatalf("start failed: %d %s", recStart.Code, recStart.Body.String())
	}
	var st ProxyStatus
	if err := json.Unmarshal(recStart.Body.Bytes(), &st); err != nil {
		t.Fatal(err)
	}
	if !st.Mihomo.Running || st.Mihomo.Version != "v1.19.0-fake" {
		t.Fatalf("expected running fake mihomo, got %+v", st.Mihomo)
	}
	// Verify controller secret NEVER appears in status or logs.
	secretBytes, err := os.ReadFile(filepath.Join(m.mihomoDir, "controller.secret"))
	if err != nil {
		t.Fatalf("read controller.secret: %v", err)
	}
	secretStr := strings.TrimSpace(string(secretBytes))
	if strings.Contains(recStart.Body.String(), secretStr) {
		t.Fatalf("GET/start status leaked controller secret!")
	}

	// List proxies.
	recProxies := httptest.NewRecorder()
	s.proxyMihomoListProxies(recProxies, httptest.NewRequest(http.MethodGet, "/api/proxy/mihomo/proxies", nil))
	if recProxies.Code != http.StatusOK || !strings.Contains(recProxies.Body.String(), `"HK-01"`) {
		t.Fatalf("list proxies failed: %d %s", recProxies.Code, recProxies.Body.String())
	}

	// Select proxy.
	recSel := httptest.NewRecorder()
	s.proxyMihomoSelectProxy(recSel, httptest.NewRequest(http.MethodPut, "/api/proxy/mihomo/proxies/select",
		strings.NewReader(`{"group":"PROXY","node":"JP-02"}`)))
	if recSel.Code != http.StatusOK {
		t.Fatalf("select proxy failed: %d %s", recSel.Code, recSel.Body.String())
	}

	// Delay test (single & batch group).
	recDelay1 := httptest.NewRecorder()
	s.proxyMihomoTestDelay(recDelay1, httptest.NewRequest(http.MethodPost, "/api/proxy/mihomo/proxies/delay",
		strings.NewReader(`{"name":"JP-02"}`)))
	if recDelay1.Code != http.StatusOK || !strings.Contains(recDelay1.Body.String(), `"delay_ms":99`) {
		t.Fatalf("single delay test failed: %d %s", recDelay1.Code, recDelay1.Body.String())
	}
	recDelayGroup := httptest.NewRecorder()
	s.proxyMihomoTestDelay(recDelayGroup, httptest.NewRequest(http.MethodPost, "/api/proxy/mihomo/proxies/delay",
		strings.NewReader(`{"group":"PROXY"}`)))
	if recDelayGroup.Code != http.StatusOK || !strings.Contains(recDelayGroup.Body.String(), `"HK-01":55`) || !strings.Contains(recDelayGroup.Body.String(), `"JP-02":99`) {
		t.Fatalf("group delay test failed: %d %s", recDelayGroup.Code, recDelayGroup.Body.String())
	}

	// Switch mode.
	recMode := httptest.NewRecorder()
	s.proxyMihomoSetMode(recMode, httptest.NewRequest(http.MethodPut, "/api/proxy/mihomo/mode",
		strings.NewReader(`{"mode":"global"}`)))
	if recMode.Code != http.StatusOK || m.MihomoConfig().Mode != mihomo.ModeGlobal {
		t.Fatalf("set mode failed: %d %s", recMode.Code, recMode.Body.String())
	}

	// List & close connections.
	recConns := httptest.NewRecorder()
	s.proxyMihomoListConnections(recConns, httptest.NewRequest(http.MethodGet, "/api/proxy/mihomo/connections", nil))
	if recConns.Code != http.StatusOK || !strings.Contains(recConns.Body.String(), `"conn-1"`) {
		t.Fatalf("list connections failed: %d %s", recConns.Code, recConns.Body.String())
	}
	recDelConn := httptest.NewRecorder()
	s.proxyMihomoCloseConnections(recDelConn, httptest.NewRequest(http.MethodDelete, "/api/proxy/mihomo/connections?id=conn-1", nil))
	if recDelConn.Code != http.StatusOK {
		t.Fatalf("close single connection failed: %d %s", recDelConn.Code, recDelConn.Body.String())
	}

	// Logs (must not leak secret).
	recLogs := httptest.NewRecorder()
	s.proxyMihomoLogs(recLogs, httptest.NewRequest(http.MethodGet, "/api/proxy/mihomo/logs?limit=50", nil))
	if recLogs.Code != http.StatusOK || strings.Contains(recLogs.Body.String(), secretStr) {
		t.Fatalf("logs check failed: %d body=%s", recLogs.Code, recLogs.Body.String())
	}

	// Stop Mihomo cleanly.
	recStop := httptest.NewRecorder()
	s.proxyMihomoStop(recStop, httptest.NewRequest(http.MethodPost, "/api/proxy/mihomo/stop", nil))
	if recStop.Code != http.StatusOK {
		t.Fatalf("stop failed: %d %s", recStop.Code, recStop.Body.String())
	}
	var stStopped ProxyStatus
	_ = json.Unmarshal(recStop.Body.Bytes(), &stStopped)
	if stStopped.Mihomo.Running {
		t.Fatalf("expected Mihomo stopped, got running=true")
	}

	// 6. Test ALL 8 conflict detection rules in detectProxyConflictsWith!
	cfgAll := mihomo.DefaultConfig()
	cfgAll.Enabled = true
	cfgAll.ProxyLLM = true
	cfgAll.ProxyWebSearch = true
	cfgAll.TunEnabled = true

	stAll := ProxyMihomoStatus{
		Enabled:          true,
		Running:          false,
		BinaryFound:      false,
		MixedPort:        17890,
		IntegrityWarning: "Windows Low integrity test warning",
	}
	profiles := []*db.LLMProfile{
		{ID: 1, Name: "CorpOpenAI", Proxy: "http://u:secretpass@10.0.0.2:8080", BaseURL: "https://api.openai.com/v1"},
		{ID: 2, Name: "LocalOllama", Proxy: "", BaseURL: "http://127.0.0.1:11434/v1"},
	}
	mcps := []*db.MCPServer{
		{ID: 1, Name: "custom-stdio", Transport: "stdio", Env: json.RawMessage(`{"http_proxy":"http://127.0.0.1:9999"}`)},
	}

	conflicts := detectProxyConflictsWith(
		EgressModeMihomo,
		"http://alice:pw@127.0.0.1:7890",
		traffic.NormalizeNoProxy(""),
		"http://10.9.9.9:8080",
		cfgAll,
		stAll,
		profiles,
		mcps,
	)
	gotIDs := map[string]ProxyConflict{}
	for _, c := range conflicts {
		gotIDs[c.ID] = c
		if strings.Contains(c.Detail, "secretpass") || strings.Contains(c.Detail, "alice:pw") {
			t.Fatalf("conflict %q leaked plaintext proxy credentials: %s", c.ID, c.Detail)
		}
	}
	for _, wantID := range []string{
		"mihomo-binary-missing",
		"manual-proxy-bypassed",
		"llm-custom-proxy-override",
		"llm-loopback-auto-bypass",
		"web-search-proxy-override",
		"mcp-stdio-manual-proxy-env",
		"windows-low-integrity",
	} {
		if _, ok := gotIDs[wantID]; !ok {
			t.Errorf("expected conflict %q not detected; got %v", wantID, gotIDs)
		}
	}

	// Check conflict #7 (browser-mcp-proxy-auth) in manual mode with credentials.
	manualConflicts := detectProxyConflictsWith(
		EgressModeManual,
		"http://alice:pw@proxy.corp:8080",
		traffic.NormalizeNoProxy(""),
		"",
		mihomo.DefaultConfig(),
		ProxyMihomoStatus{BinaryFound: true},
		nil,
		nil,
	)
	foundAuthWarn := false
	for _, c := range manualConflicts {
		if c.ID == "browser-mcp-proxy-auth" {
			foundAuthWarn = true
			if strings.Contains(c.Detail, "alice:pw") {
				t.Fatalf("browser-mcp-proxy-auth leaked credentials: %s", c.Detail)
			}
		}
	}
	if !foundAuthWarn {
		t.Fatalf("expected browser-mcp-proxy-auth conflict in manual mode with credentials, got %+v", manualConflicts)
	}

	// Verify Windows integrity_warning reacts to ARTEX_INTEGRITY=low on Windows.
	if runtime.GOOS == "windows" {
		t.Setenv("ARTEX_INTEGRITY", "low")
		if w := processIntegrityWarning(); w == "" {
			t.Fatalf("expected non-empty integrity_warning on Windows with ARTEX_INTEGRITY=low")
		}
	}

	// Ensure deadline helper doesn't linger.
	_ = time.Second
}
