package mcphttp

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"
)

func TestF402B18CheckRedirectStripsSensitiveHeadersCrossOrigin(t *testing.T) {
	var targetHeaders http.Header
	target := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		targetHeaders = r.Header.Clone()
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"jsonrpc":"2.0","id":1,"result":{"protocolVersion":"2025-06-18","capabilities":{}}}`))
	}))
	defer target.Close()

	// Cross-origin redirect target has a different port (distinct origin).
	redirector := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, target.URL+"/mcp", http.StatusTemporaryRedirect)
	}))
	defer redirector.Close()

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	c, err := New(ctx, "redir", redirector.URL+"/mcp", map[string]string{
		"Authorization":  "Bearer secret-auth",
		"X-API-Key":      "secret-api-key",
		"X-Custom-Token": "secret-token",
		"X-My-Secret":    "secret-val",
		"X-Trace-Id":     "keep-me",
	}, false)
	if err != nil {
		t.Fatalf("New failed: %v", err)
	}
	defer c.Close()

	for _, hdr := range []string{"Authorization", "X-API-Key", "X-Custom-Token", "X-My-Secret"} {
		if got := targetHeaders.Get(hdr); got != "" {
			t.Fatalf("cross-origin redirect leaked sensitive header %s=%q", hdr, got)
		}
	}
	if got := targetHeaders.Get("X-Trace-Id"); got != "keep-me" {
		t.Fatalf("non-sensitive header should survive redirect, got %q", got)
	}
}

func TestF402B18CheckRedirectLimit(t *testing.T) {
	var srv *httptest.Server
	srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, srv.URL+"/loop", http.StatusFound)
	}))
	defer srv.Close()

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if _, err := New(ctx, "loop", srv.URL+"/loop", nil, false); err == nil || !strings.Contains(err.Error(), "10 redirects") {
		t.Fatalf("expected 10 redirects error, got %v", err)
	}
}

func TestF402B45NewSSEHonorsCtxBeforeHeaders(t *testing.T) {
	unblock := make(chan struct{})
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		// Stall BEFORE writing any HTTP response headers.
		select {
		case <-unblock:
		case <-r.Context().Done():
		}
	}))
	defer func() {
		close(unblock)
		srv.Close()
	}()

	ctx, cancel := context.WithTimeout(context.Background(), 150*time.Millisecond)
	defer cancel()
	start := time.Now()
	_, err := NewSSE(ctx, "stalled", srv.URL+"/sse", nil, false)
	elapsed := time.Since(start)
	if err == nil {
		t.Fatal("expected NewSSE to fail when headers stall")
	}
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("expected DeadlineExceeded, got %v", err)
	}
	if elapsed > 2*time.Second {
		t.Fatalf("NewSSE blocked %v ignoring caller ctx", elapsed)
	}
}

func TestF402B45ReadSSEEndpointIgnoresPingAndCapsLine(t *testing.T) {
	stream := strings.Join([]string{
		": keepalive comment",
		"event: ping",
		"data: heartbeat-payload",
		"",
		"event: heartbeat",
		"data: https://evil.example/wrong",
		"",
		"event: endpoint",
		"data: /message?sessionId=real-42",
		"",
	}, "\n")
	ep, err := readSSEEndpoint(bufio.NewReader(strings.NewReader(stream)), "http://127.0.0.1:8080/sse")
	if err != nil {
		t.Fatalf("readSSEEndpoint failed: %v", err)
	}
	if ep != "http://127.0.0.1:8080/message?sessionId=real-42" {
		t.Fatalf("unexpected endpoint: %q", ep)
	}

	// Unnamed default event should still be accepted.
	ep2, err := readSSEEndpoint(bufio.NewReader(strings.NewReader("data: /msg\n\n")), "http://127.0.0.1:8080/sse")
	if err != nil || ep2 != "http://127.0.0.1:8080/msg" {
		t.Fatalf("default unnamed event failed: %q, %v", ep2, err)
	}

	// Line exceeding bound fails cleanly with errSSEFrameTooLarge.
	huge := strings.Repeat("a", 1024)
	if _, err := readBoundedLine(bufio.NewReader(strings.NewReader(huge)), 128); !errors.Is(err, errSSEFrameTooLarge) {
		t.Fatalf("expected errSSEFrameTooLarge, got %v", err)
	}
}

func TestF402B46LegacySemCtxCancelAndPanicStreamDoneOrdering(t *testing.T) {
	// 1. Verify legacyRoundTrip respects ctx cancellation while another call holds legacySem.
	c := &Client{
		legacySSE:  true,
		messageURL: "http://127.0.0.1:1/message",
		http:       &http.Client{},
		streamDone: make(chan struct{}),
		legacySem:  make(chan struct{}, 1),
		pending:    make(map[int]chan *rpcResponse),
	}
	c.legacySem <- struct{}{} // occupy slot
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Millisecond)
	defer cancel()
	start := time.Now()
	_, err := c.legacyRoundTrip(ctx, rpcRequest{JSONRPC: "2.0", ID: 1, Method: "tools/list"}, true)
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("expected context.DeadlineExceeded waiting on legacySem, got %v", err)
	}
	if time.Since(start) > time.Second {
		t.Fatalf("legacyRoundTrip blocked past ctx deadline")
	}
	<-c.legacySem

	// 2. Verify outer defer close(streamDone) happens-after RecoverThen records panic error.
	for i := 0; i < 20; i++ {
		c2 := &Client{
			legacySSE:  true,
			streamDone: make(chan struct{}),
			legacySem:  make(chan struct{}, 1),
			pending:    make(map[int]chan *rpcResponse),
		}
		// Seed a closed response channel to trigger a real panic inside readLegacySSE's ch <- &response.
		closedCh := make(chan *rpcResponse)
		close(closedCh)
		c2.pending[99] = closedCh
		reader := bufio.NewReader(strings.NewReader("data: {\"jsonrpc\":\"2.0\",\"id\":99,\"result\":{}}\n\n"))
		go func() {
			defer close(c2.streamDone)
			defer func() {
				if r := recover(); r != nil {
					c2.recordStreamErr(fmt.Errorf("sse reader panicked: %v", r))
				}
			}()
			c2.readLegacySSE(reader)
		}()
		<-c2.streamDone
		if got := c2.streamFailure(); got == nil || !strings.Contains(got.Error(), "sse reader panicked") {
			t.Fatalf("iter %d: streamFailure not visible after <-streamDone: %v", i, got)
		}
	}
}

func TestF402B46CloseBoundsDeleteTimeout(t *testing.T) {
	oldLimit := closeDeleteLimit
	closeDeleteLimit = 120 * time.Millisecond
	t.Cleanup(func() { closeDeleteLimit = oldLimit })

	var mu sync.Mutex
	deleteSaw := make(chan struct{}, 1)
	unblock := make(chan struct{})
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodDelete {
			mu.Lock()
			select {
			case deleteSaw <- struct{}{}:
			default:
			}
			mu.Unlock()
			select {
			case <-unblock:
			case <-r.Context().Done():
			}
			return
		}
		w.Header().Set("Content-Type", "application/json")
		w.Header().Set("Mcp-Session-Id", "sess-f402")
		var req rpcRequest
		_ = json.NewDecoder(r.Body).Decode(&req)
		if req.ID == 0 {
			w.WriteHeader(http.StatusAccepted)
			return
		}
		_, _ = fmt.Fprintf(w, `{"jsonrpc":"2.0","id":%d,"result":{"protocolVersion":"2025-06-18","capabilities":{}}}`, req.ID)
	}))
	defer func() {
		close(unblock)
		srv.Close()
	}()

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	c, err := New(ctx, "deltest", srv.URL+"/mcp", nil, false)
	if err != nil {
		t.Fatalf("New failed: %v", err)
	}
	start := time.Now()
	_ = c.Close()
	elapsed := time.Since(start)
	select {
	case <-deleteSaw:
	default:
		t.Fatal("expected Close() to send DELETE")
	}
	if elapsed > 2*time.Second {
		t.Fatalf("Close() stalled %v on hanging DELETE (limit %v)", elapsed, closeDeleteLimit)
	}
}
