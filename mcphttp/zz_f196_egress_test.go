package mcphttp

// F196/R155 — the MCP HTTP transport's egress guard.
//
// R155 measured POST /mcp reaching a local listener with accept=1. The transport
// now carries safedial's guard. Loopback stays legitimate in the default posture
// (the live deployment's own MCP row is http://127.0.0.1:18788/mcp), so the red arm
// uses the strict posture — the same fetch, refused by the guard instead of accepted
// — plus the metadata segment, which is refused in every posture.

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/Autumn-27/norma/safedial"
)

// f196MCPResponder is a minimal Streamable-HTTP MCP server that records every hit.
func f196MCPResponder(t *testing.T, hits *int) *httptest.Server {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		*hits++
		t.Logf("LOCAL MCP LISTENER ACCEPTED: %s %s", r.Method, r.URL.Path)
		w.Header().Set("content-type", "application/json")
		w.Write([]byte(`{"jsonrpc":"2.0","id":1,"result":{"protocolVersion":"2025-06-18","capabilities":{},"serverInfo":{"name":"t","version":"1"},"tools":[]}}`))
	}))
	t.Cleanup(srv.Close)
	return srv
}

// TestF196MCPStrictRefusesLoopback — R155's exact shape: under the strict posture the
// connection is refused and the listener never sees it. Pre-fix this succeeded.
func TestF196MCPStrictRefusesLoopback(t *testing.T) {
	t.Setenv(safedial.AllowSensitiveEnv, "")
	t.Setenv(safedial.StrictEnv, "1")
	var hits int
	srv := f196MCPResponder(t, &hits)

	c, err := New(context.Background(), "probe", srv.URL, nil, false)
	if err == nil {
		c.Close()
		t.Fatalf("MCP client connected to loopback under the strict posture (hits=%d)", hits)
	}
	if hits != 0 {
		t.Errorf("listener accepted %d request(s); the guard must refuse before the dial", hits)
	}
	if !strings.Contains(err.Error(), "safedial:") {
		t.Fatalf("refused, but not by the guard: %v", err)
	}
}

// TestF196MCPDefaultPostureKeepsLocalServer — the accept control, i.e. the live
// deployment's loopback MCP row keeps working.
func TestF196MCPDefaultPostureKeepsLocalServer(t *testing.T) {
	t.Setenv(safedial.AllowSensitiveEnv, "")
	t.Setenv(safedial.StrictEnv, "")
	var hits int
	srv := f196MCPResponder(t, &hits)
	c, err := New(context.Background(), "probe", srv.URL, nil, false)
	if err != nil {
		t.Fatalf("default posture refused a legitimate loopback MCP server (%v); "+
			"the deployment's own MCP row is 127.0.0.1", err)
	}
	c.Close()
	if hits == 0 {
		t.Fatal("handshake did not reach the server")
	}
}

// TestF196MCPRefusesMetadataSegment — the segment refused in every posture, for both
// the Streamable-HTTP and the legacy SSE transport (the SSE GET is a second egress
// point that a transport-only fix would have missed).
func TestF196MCPRefusesMetadataSegment(t *testing.T) {
	t.Setenv(safedial.AllowSensitiveEnv, "")
	t.Setenv(safedial.StrictEnv, "")
	const meta = "http://169.254.169.254/latest/meta-data/"
	if c, err := New(context.Background(), "probe", meta, nil, false); err == nil {
		c.Close()
		t.Fatal("Streamable HTTP MCP reached the metadata address")
	} else if !strings.Contains(err.Error(), "safedial:") {
		t.Fatalf("refused, but not by the guard: %v", err)
	}
	if c, err := NewSSE(context.Background(), "probe", meta, nil, false); err == nil {
		c.Close()
		t.Fatal("legacy SSE MCP reached the metadata address")
	} else if !strings.Contains(err.Error(), "safedial:") {
		t.Fatalf("SSE refused, but not by the guard: %v", err)
	}
}
