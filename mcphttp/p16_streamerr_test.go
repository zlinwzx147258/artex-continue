package mcphttp

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"
)

// TestLegacySSEErrorReachesEveryCaller is the regression guard for the one-shot
// error channel: readLegacySSE used to post its terminal error exactly once into a
// capacity-1 channel, so only the first legacyRoundTrip after the stream died saw
// it — every later call waited on a stream nobody was reading until its context
// expired. Both calls below must fail fast with the real stream error.
func TestLegacySSEErrorReachesEveryCaller(t *testing.T) {
	var mu sync.Mutex
	var stream http.ResponseWriter
	var flusher http.Flusher
	release := make(chan struct{})

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/sse":
			mu.Lock()
			stream, flusher = w, w.(http.Flusher)
			mu.Unlock()
			w.Header().Set("Content-Type", "text/event-stream")
			fmt.Fprintf(w, "event: endpoint\ndata: http://%s/message\n\n", r.Host)
			flusher.Flush()
			<-release // the stream dies when the test lets this handler return
		case "/message":
			var req rpcRequest
			if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
				http.Error(w, err.Error(), http.StatusBadRequest)
				return
			}
			w.WriteHeader(http.StatusAccepted)
			if req.Method != "initialize" {
				// Deliberately silent: the answer could only ever come from the
				// SSE stream, which is what makes a lost error hang the caller.
				return
			}
			payload, _ := json.Marshal(rpcResponse{
				JSONRPC: "2.0", ID: req.ID,
				Result: json.RawMessage(`{"protocolVersion":"2024-11-05","capabilities":{}}`),
			})
			mu.Lock()
			ready := stream != nil
			mu.Unlock()
			if ready {
				fmt.Fprintf(stream, "event: message\ndata: %s\n\n", payload)
				flusher.Flush()
			}
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	c, err := NewSSE(ctx, "test", srv.URL+"/sse", nil, false)
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()

	// Kill the stream and wait for the reader to notice, so the error is recorded
	// before either call runs.
	close(release)
	select {
	case <-c.streamDone:
	case <-time.After(5 * time.Second):
		t.Fatal("SSE reader did not exit after the stream closed")
	}

	for attempt := 1; attempt <= 2; attempt++ {
		callCtx, callCancel := context.WithTimeout(context.Background(), 3*time.Second)
		start := time.Now()
		_, err := c.call(callCtx, "tools/list", map[string]any{})
		elapsed := time.Since(start)
		callCancel()
		if err == nil {
			t.Fatalf("attempt %d: call succeeded on a dead stream", attempt)
		}
		if elapsed > 2*time.Second {
			t.Fatalf("attempt %d: call blocked %v (the stream error was lost)", attempt, elapsed)
		}
		if !strings.Contains(err.Error(), "sse stream") {
			t.Fatalf("attempt %d: err=%v, want the recorded stream error", attempt, err)
		}
		// The generic fallback ("mcp sse stream closed", returned when
		// streamFailure() has nothing to report) also contains the substring
		// asserted above, so on its own that check cannot tell "the recorded
		// reason was observed" from "the reason was lost" — which is precisely
		// the OCR regression this test exists for. Pin the actual reason.
		if strings.Contains(err.Error(), "stream closed") {
			t.Fatalf("attempt %d: err=%v fell back to the generic message — the recorded stream error was not observed", attempt, err)
		}
	}
}
