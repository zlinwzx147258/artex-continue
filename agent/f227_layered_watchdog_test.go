package agent

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/Autumn-27/norma/llm"
)

// F227 · the host wiring test for the layered watchdog.
//
// The llm package proves the wrapper; THIS proves the production path actually
// applies it — every inference call in the product is built from agent.Config via
// Config.NewProvider, so the layers must be live on the object it returns.
//
// The defect being repaired: F222 put ONE 180s wall clock on every call, which
// cut healthy long generations (production: 70 successful calls/24h ran past
// 180s at avg 19.2 out tok/s — they were producing the whole time). The layered
// budget keeps the 645s black hole bounded and stops truncating real answers.

// slowButAlive streams a token every gap until the client leaves: the "healthy
// long generation" shape that a fixed wall clock cannot distinguish from a stall.
func slowButAlive(t *testing.T, gap time.Duration) *httptest.Server {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("content-type", "text/event-stream")
		w.WriteHeader(200)
		w.(http.Flusher).Flush()
		for {
			select {
			case <-r.Context().Done():
				return
			case <-time.After(gap):
			}
			if _, err := fmt.Fprint(w, "data: {\"choices\":[{\"delta\":{\"content\":\"x\"}}]}\n\n"); err != nil {
				return
			}
			w.(http.Flusher).Flush()
		}
	}))
	t.Cleanup(srv.Close)
	return srv
}

// RED→GREEN (**core**): through the real host wiring, a stream that keeps
// producing past the first-byte window is NOT cut. Under F222 this fails at the
// wall clock with a "per-call deadline" error.
func TestF227AgentProviderKeepsHealthyLongGeneration(t *testing.T) {
	t.Setenv("ARTEX_LLM_FIRST_BYTE_TIMEOUT", "700ms")
	t.Setenv("ARTEX_LLM_IDLE_TIMEOUT", "400ms")
	t.Setenv("ARTEX_LLM_CALL_TIMEOUT", "")

	srv := slowButAlive(t, 40*time.Millisecond)
	c := ConfigFrom("openai", "m", srv.URL, "sk-test-not-real", "")
	p, err := c.NewProvider()
	if err != nil {
		t.Fatalf("NewProvider: %v", err)
	}

	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	var deltas int
	for ev, e := range p.Stream(ctx, llm.CompletionRequest{
		Messages: []llm.Message{llm.UserText("ping")},
	}) {
		if e != nil {
			if ctx.Err() == nil {
				t.Fatalf("GREEN: host wiring cut a healthy stream after %d tokens: %v", deltas, e)
			}
			break
		}
		if ev.Type == llm.SETextDelta {
			deltas++
		}
	}
	if deltas < 20 {
		t.Fatalf("GREEN: expected ~50 tokens over 2s (first-byte window was 700ms), got %d", deltas)
	}
}

// The 645s black hole must STILL be bounded through the host wiring: this is the
// F222 benefit that must survive F227.
func TestF227AgentProviderStillBoundsBlackHole(t *testing.T) {
	t.Setenv("ARTEX_LLM_FIRST_BYTE_TIMEOUT", "400ms")
	t.Setenv("ARTEX_LLM_IDLE_TIMEOUT", "")
	t.Setenv("ARTEX_LLM_CALL_TIMEOUT", "")

	srv := blackholeEndpoint(t)
	c := ConfigFrom("openai", "m", srv.URL, "sk-test-not-real", "")
	c.Retry = RetryConfig{ConnectAttempts: 20, ConnectInterval: 10 * time.Millisecond}
	p, err := c.NewProvider()
	if err != nil {
		t.Fatalf("NewProvider: %v", err)
	}

	start := time.Now()
	_, callErr := runStream(t, p)
	elapsed := time.Since(start)
	if callErr == nil {
		t.Fatal("GREEN: a black-hole endpoint must not complete")
	}
	if elapsed > 3*time.Second {
		t.Fatalf("GREEN: 20 dials must still collapse into the first-byte layer, took %v", elapsed)
	}
	if !strings.Contains(callErr.Error(), "ARTEX_LLM_FIRST_BYTE_TIMEOUT") {
		t.Fatalf("GREEN: the error must name the layer that fired, got: %v", callErr)
	}
}

// A normal call through the host wiring is unchanged.
func TestF227AgentProviderNormalCallUnchanged(t *testing.T) {
	t.Setenv("ARTEX_LLM_FIRST_BYTE_TIMEOUT", "")
	t.Setenv("ARTEX_LLM_IDLE_TIMEOUT", "")
	t.Setenv("ARTEX_LLM_CALL_TIMEOUT", "")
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
		t.Fatalf("content changed through the watchdog: %q", got)
	}
}
