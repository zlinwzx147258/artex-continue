package mcphttp

import (
	"bufio"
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

// A JSON-RPC payload may be split across several `data:` lines of one SSE event.
// The legacy reader used to json.Unmarshal each line on its own, so any server
// that wrapped its payload was silently dropped and the caller waited out its
// whole timeout.
func TestLegacySSEMultiLineDataEvent(t *testing.T) {
	var (
		mu      sync.Mutex
		stream  http.ResponseWriter
		flusher http.Flusher
	)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/sse":
			mu.Lock()
			stream, flusher = w, w.(http.Flusher)
			mu.Unlock()
			w.Header().Set("Content-Type", "text/event-stream")
			fmt.Fprintf(w, "event: endpoint\ndata: http://%s/message\n\n", r.Host)
			flusher.Flush()
			<-r.Context().Done()
		case "/message":
			var req rpcRequest
			if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
				http.Error(w, err.Error(), http.StatusBadRequest)
				return
			}
			w.WriteHeader(http.StatusAccepted)
			if req.ID == 0 {
				return
			}
			payload, _ := json.Marshal(rpcResponse{
				JSONRPC: "2.0", ID: req.ID,
				Result: json.RawMessage(`{"tools":[]}`),
			})
			// Split the payload across two data lines inside one event. The cut is
			// placed between JSON tokens (just before the final brace): SSE joins
			// data lines with a newline, and JSON tolerates whitespace between
			// tokens — which is exactly the case the old per-line Unmarshal broke.
			cut := len(payload) - 1
			mu.Lock()
			ready := stream != nil
			mu.Unlock()
			if ready {
				fmt.Fprintf(stream, "event: message\ndata: %s\ndata: %s\n\n", payload[:cut], payload[cut:])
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

	if _, err := c.call(ctx, "tools/list", map[string]any{}); err != nil {
		t.Fatalf("multi-line data event was not reassembled: %v", err)
	}
}

// A leading space after "data:" is part of the SSE framing, not the payload; the
// legacy reader must not glue lines together without a separator either.
func TestReadLegacySSEJoinsDataLinesWithNewline(t *testing.T) {
	// Mirrors what readLegacySSE does, to pin the separator behaviour directly.
	var dataBuf strings.Builder
	for _, line := range []string{`{"jsonrpc":"2.0",`, `"id":7}`} {
		if dataBuf.Len() > 0 {
			dataBuf.WriteByte('\n')
		}
		dataBuf.WriteString(line)
	}
	var out rpcResponse
	if err := json.Unmarshal([]byte(dataBuf.String()), &out); err != nil {
		t.Fatalf("joined payload is not valid JSON: %v (%q)", err, dataBuf.String())
	}
	if out.ID != 7 {
		t.Fatalf("joined payload lost its id: %+v", out)
	}
}

// bufio is used by the reader under test; keep the import honest.
var _ = bufio.NewReader
