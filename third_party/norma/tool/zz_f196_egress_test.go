package tool

// F196/R155 — the WebFetch egress guard.
//
// R155's judgement standard is a local listener's accept count, so that is what
// these arms measure: pre-fix the fetch reached 127.0.0.1 (accept=1, verified in a
// /tmp copy against HEAD's webfetch.go); post-fix the DEFAULT posture still accepts
// loopback on purpose (a local gateway / recording proxy is legitimate) while the
// metadata-class segments are refused. The posture switch is the arm that shows the
// guard is real on the loopback the probe used.

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/Autumn-27/norma/safedial"
)

// TestF196WebFetchStrictRefusesLoopback is the direct R155 analogue: with the strict
// posture the very fetch that used to succeed is refused by the guard, before the
// listener sees anything.
func TestF196WebFetchStrictRefusesLoopback(t *testing.T) {
	t.Setenv(safedial.AllowSensitiveEnv, "")
	t.Setenv(safedial.StrictEnv, "1")
	var hits int
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		hits++
		w.Header().Set("content-type", "text/html")
		w.Write([]byte("<h1>internal</h1>"))
	}))
	defer srv.Close()

	raw, _ := json.Marshal(map[string]any{"url": srv.URL})
	res, err := NewWebFetch(WebFetchConfig{}).Call(context.Background(), raw, &ToolContext{})
	if err != nil {
		t.Fatalf("webfetch: %v", err)
	}
	out := res.Flatten()
	if hits != 0 {
		t.Errorf("local listener accepted the fetch (hits=%d) under the strict posture; "+
			"R155's probe must be refused", hits)
	}
	if !strings.Contains(out, "safedial:") {
		t.Errorf("refused, but not by the guard: %q", out)
	}
}

// TestF196WebFetchDefaultPostureKeepsLocalGateway — the accept control. Loopback is
// where WebFetch's recording proxy listens, so a default-posture refusal here would
// break traffic capture for every deployment.
func TestF196WebFetchDefaultPostureKeepsLocalGateway(t *testing.T) {
	t.Setenv(safedial.AllowSensitiveEnv, "")
	t.Setenv(safedial.StrictEnv, "")
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("content-type", "text/html")
		w.Write([]byte("<h1>local</h1>"))
	}))
	defer srv.Close()
	raw, _ := json.Marshal(map[string]any{"url": srv.URL})
	res, err := NewWebFetch(WebFetchConfig{}).Call(context.Background(), raw, &ToolContext{})
	if err != nil {
		t.Fatalf("webfetch: %v", err)
	}
	if out := res.Flatten(); !strings.Contains(out, "local") {
		t.Fatalf("default posture lost a legitimate loopback fetch: %q", out)
	}
}

// TestF196WebFetchRefusesMetadataSegment — the segment that actually matters, in the
// default posture: 169.254.169.254 must never be fetched.
func TestF196WebFetchRefusesMetadataSegment(t *testing.T) {
	t.Setenv(safedial.AllowSensitiveEnv, "")
	t.Setenv(safedial.StrictEnv, "")
	raw, _ := json.Marshal(map[string]any{"url": "http://169.254.169.254/latest/meta-data/"})
	res, err := NewWebFetch(WebFetchConfig{}).Call(context.Background(), raw, &ToolContext{})
	if err != nil {
		t.Fatalf("webfetch: %v", err)
	}
	if out := res.Flatten(); !strings.Contains(out, "safedial:") {
		t.Fatalf("metadata fetch not refused by the guard: %q", out)
	}
}
