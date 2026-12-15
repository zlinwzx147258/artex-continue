package mcphttp

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
)

func newF406TestMCPServer(t *testing.T, hits *atomic.Int32) *httptest.Server {
	t.Helper()
	return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if hits != nil {
			hits.Add(1)
		}
		var req rpcRequest
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		if req.Method == "notifications/initialized" {
			w.WriteHeader(http.StatusAccepted)
			return
		}
		resp := map[string]any{
			"jsonrpc": "2.0",
			"id":      req.ID,
			"result": map[string]any{
				"protocolVersion": protocolVersion,
				"capabilities":    map[string]any{},
				"serverInfo":      map[string]any{"name": "f406-test", "version": "1.0"},
			},
		}
		_ = json.NewEncoder(w).Encode(resp)
	}))
}

func TestF406MCPHTTPDisableEnvProxyIgnoresHostProxy(t *testing.T) {
	var envProxyHits atomic.Int32
	envProxy := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		envProxyHits.Add(1)
		w.WriteHeader(http.StatusBadGateway)
	}))
	defer envProxy.Close()

	var mcpHits atomic.Int32
	mcpSrv := newF406TestMCPServer(t, &mcpHits)
	defer mcpSrv.Close()

	t.Setenv("HTTP_PROXY", envProxy.URL)
	t.Setenv("HTTPS_PROXY", envProxy.URL)
	t.Setenv("http_proxy", envProxy.URL)
	t.Setenv("https_proxy", envProxy.URL)
	t.Setenv("NO_PROXY", "")
	t.Setenv("no_proxy", "")

	for name, cfg := range map[string]Config{
		"DisableEnvProxy": {Server: "local", URL: mcpSrv.URL, DisableEnvProxy: true},
		"DirectSentinel":  {Server: "local", URL: mcpSrv.URL, Proxy: "direct"},
	} {
		t.Run(name, func(t *testing.T) {
			cl, err := NewWithConfig(context.Background(), cfg)
			if err != nil {
				t.Fatalf("NewWithConfig(%s) failed: %v", name, err)
			}
			_ = cl.Close()
		})
	}
	if envProxyHits.Load() != 0 {
		t.Fatalf("host OS HTTP_PROXY captured %d direct MCP requests", envProxyHits.Load())
	}
	if mcpHits.Load() < 2 {
		t.Fatalf("expected local MCP server hits >= 2, got %d", mcpHits.Load())
	}
}

func TestF406MCPHTTPProxySocks5hNoProxyAndErrorMasking(t *testing.T) {
	tr, err := buildMCPTransport(Config{
		Proxy:   "socks5h://127.0.0.1:17890",
		NoProxy: ".corp.local",
	}, 0)
	if err != nil {
		t.Fatalf("buildMCPTransport(socks5h): %v", err)
	}
	extReq, _ := http.NewRequest(http.MethodPost, "https://remote.mcp.example.com/mcp", nil)
	if pu, err := tr.Proxy(extReq); err != nil || pu == nil || pu.String() != "socks5h://127.0.0.1:17890" {
		t.Fatalf("external MCP proxy = (%v, %v), want socks5h://127.0.0.1:17890", pu, err)
	}
	for _, localURL := range []string{
		"http://127.0.0.1:18788/mcp",
		"http://localhost:18788/mcp",
		"https://internal.corp.local/mcp",
	} {
		req, _ := http.NewRequest(http.MethodPost, localURL, nil)
		if pu, err := tr.Proxy(req); err != nil || pu != nil {
			t.Errorf("local/noProxy MCP %s should bypass proxy, got (%v, %v)", localURL, pu, err)
		}
	}

	// Invalid proxy URL must fail and mask credentials.
	if _, err := buildMCPTransport(Config{Proxy: "ftp://alice:SECRET99@10.0.0.1:21"}, 0); err == nil {
		t.Fatal("expected error for invalid MCP proxy scheme")
	} else if strings.Contains(err.Error(), "SECRET99") {
		t.Fatalf("MCP proxy error leaked password: %v", err)
	}
}
