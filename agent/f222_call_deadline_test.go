package agent

import (
	"context"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/Autumn-27/norma/llm"
)

// F222 (R226/R230) · the host wiring test.
//
// The llm package proves the wrapper; THIS proves the production path actually
// applies it. Every inference call in the product (worker, planner, main agent,
// side questions, and the compactor's summarizer) is built from agent.Config via
// Config.NewProvider, so the deadline must be live on the object that method
// returns. It is applied here rather than in llm.NewProvider because that
// constructor must keep returning the concrete per-format provider.

// blackholeEndpoint accepts connections and never answers, so a call can only end
// by way of a deadline.
func blackholeEndpoint(t *testing.T) *httptest.Server {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
		select {
		case <-r.Context().Done():
		case <-time.After(3 * time.Second):
		}
	}))
	t.Cleanup(srv.Close)
	return srv
}

func runStream(t *testing.T, p llm.Provider) (elapsed time.Duration, err error) {
	t.Helper()
	start := time.Now()
	for _, e := range p.Stream(context.Background(), llm.CompletionRequest{
		Messages: []llm.Message{llm.UserText("ping")},
	}) {
		if e != nil {
			return time.Since(start), e
		}
	}
	return time.Since(start), nil
}

// RED→GREEN: Config.NewProvider's provider carries the per-call deadline, so a
// stalled call is cut at the budget instead of running the retry stack's
// 21 × dial-timeout arithmetic (production: 638.7 … 706.6s).
func TestF222AgentProviderHasCallDeadline(t *testing.T) {
	t.Setenv("ARTEX_LLM_CALL_TIMEOUT", "300ms")
	srv := blackholeEndpoint(t)
	c := ConfigFrom("openai", "m", srv.URL, "sk-test-not-real", "")

	c.Retry = RetryConfig{ConnectAttempts: 20, ConnectInterval: 10 * time.Millisecond}

	p, err := c.NewProvider()
	if err != nil {
		t.Fatalf("NewProvider: %v", err)
	}
	if p == nil {
		t.Fatal("NewProvider returned nil")
	}

	elapsed, callErr := runStream(t, p)
	if callErr == nil {
		t.Fatal("GREEN: a black-hole endpoint must not complete")
	}
	if elapsed > 3*time.Second {
		t.Fatalf("GREEN: the call must be cut at the 300ms budget despite 20 retries, took %v", elapsed)
	}
	if !strings.Contains(callErr.Error(), "per-call deadline") {
		t.Fatalf("GREEN: the error must name the per-call deadline, got: %v", callErr)
	}
}

// RED→GREEN: the off switch. With ARTEX_LLM_CALL_TIMEOUT=0 the provider is
// returned unwrapped, so the revert is real rather than nominal.
func TestF222AgentProviderDeadlineOffIsRevert(t *testing.T) {
	t.Setenv("ARTEX_LLM_CALL_TIMEOUT", "0")
	srv := blackholeEndpoint(t)
	c := ConfigFrom("openai", "m", srv.URL, "sk-test-not-real", "")
	c.Retry = RetryConfig{ConnectAttempts: 1, ConnectInterval: 10 * time.Millisecond}

	p, err := c.NewProvider()
	if err != nil {
		t.Fatalf("NewProvider: %v", err)
	}
	// With the switch off, the call must run to the endpoint's own 3s hold
	// rather than being cut early: that proves no deadline was applied. The
	// stream may legitimately end in either a completion or an error (the handler
	// answers 200 with an empty body, which the provider retries), so only the
	// TIMING is asserted here.
	elapsed, callErr := runStream(t, p)
	if elapsed < 2500*time.Millisecond {
		t.Fatalf("GREEN: with the deadline OFF the call must not be cut (got %v, want ~3s)", elapsed)
	}
	if callErr != nil && strings.Contains(callErr.Error(), "per-call deadline") {
		t.Fatalf("GREEN: ARTEX_LLM_CALL_TIMEOUT=0 must bypass the wrapper entirely, got: %v", callErr)
	}
}

// RED→GREEN: a normal fast call through the host wiring still works.
func TestF222AgentProviderNormalCallStillWorks(t *testing.T) {
	t.Setenv("ARTEX_LLM_CALL_TIMEOUT", "5s")
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("content-type", "text/event-stream")
		w.WriteHeader(200)
		fmt.Fprint(w, "data: {\"choices\":[{\"delta\":{\"content\":\"pong\"},\"finish_reason\":\"stop\"}]}\n\n")
		fmt.Fprint(w, "data: [DONE]\n\n")
		w.(http.Flusher).Flush()
	}))
	t.Cleanup(srv.Close)

	c := ConfigFrom("openai", "m", srv.URL, "sk-test-not-real", "")
	p, err := c.NewProvider()
	if err != nil {
		t.Fatalf("NewProvider: %v", err)
	}
	acc := llm.NewAccumulator()
	for ev, e := range p.Stream(context.Background(), llm.CompletionRequest{
		Messages: []llm.Message{llm.UserText("ping")},
	}) {
		if e != nil {
			t.Fatalf("normal call must succeed: %v", e)
		}
		acc.Add(ev)
	}
	if got := acc.Message().Text(); got != "pong" {
		t.Fatalf("content changed through the deadline wrapper: %q", got)
	}
}

// A dial that fails fast on every attempt must also collapse into the budget.
func TestF222AgentProviderFailedDialsCollapse(t *testing.T) {
	t.Setenv("ARTEX_LLM_CALL_TIMEOUT", "400ms")
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	go func() {
		for {
			conn, err := ln.Accept()
			if err != nil {
				return
			}
			conn.Close()
		}
	}()
	t.Cleanup(func() { ln.Close() })

	c := ConfigFrom("openai", "m", "http://"+ln.Addr().String(), "sk-test-not-real", "")
	c.Retry = RetryConfig{ConnectAttempts: 20, ConnectInterval: 10 * time.Millisecond}
	p, err := c.NewProvider()
	if err != nil {
		t.Fatalf("NewProvider: %v", err)
	}
	elapsed, callErr := runStream(t, p)
	if callErr == nil {
		t.Fatal("all dials failing must not complete")
	}
	if elapsed > 2*time.Second {
		t.Fatalf("GREEN: 20 failing dials must collapse into the budget, took %v", elapsed)
	}
}
