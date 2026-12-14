package llm

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"iter"
	"log"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

// F222 (R226/R230) · per-call deadline for EVERY logical LLM call.
//
// RED (before the fix): no deadline existed on the worker/planner/main inference
// path. MaxDuration is checked only at the turn boundary ("never mid-stream"), so
// a call stuck in the transport was bounded solely by the retry stack's own
// arithmetic. With retry_connect_attempts=20 at a 30s dial timeout that is
//
//	21 × 30s + 20 × 0.75s ≈ 645s
//
// which production measured as 638.7 … 706.6s, with ZERO log output in between
// because doStream logged nothing per attempt.
//
// GREEN: one total budget per logical call, covering establishment AND streaming.

// blackholeListener accepts TCP connections and never speaks. A dial to it
// succeeds (the socket is accepted), so the failure mode exercised is the
// RESPONSE-header phase and the read loop — the same shape as the production
// gateway that accepted and then sat silent.
func blackholeServer(t *testing.T, hold time.Duration) *httptest.Server {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		// Never send headers/body. Return as soon as the CLIENT goes away, so a
		// cancelled budget releases the handler immediately (fast teardown) and so
		// the test also demonstrates that cancellation propagates to the server.
		select {
		case <-r.Context().Done():
		case <-time.After(hold):
		}
	}))
	t.Cleanup(srv.Close)
	return srv
}

func testProvider(t *testing.T, srv *httptest.Server, retries int) Provider {
	t.Helper()
	p, err := NewProvider(Config{ // unwrapped: this test proves the wrapper itself
		Format:        FormatOpenAI,
		BaseURL:       srv.URL,
		APIKey:        "test-key-not-real",
		Model:         "test-model",
		MaxRetries:    retries,
		HTTPClient:    srv.Client(),
		RetryInterval: 10 * time.Millisecond,
	})
	if err != nil {
		t.Fatalf("provider: %v", err)
	}
	return p
}

// RED→GREEN 1: the connect/header-retry loop is bound by ONE budget, not by
// attempts × dial_timeout. This is the 645-707s defect.
func TestF222CallDeadlineBoundsConnectRetries(t *testing.T) {
	srv := blackholeServer(t, 1500*time.Millisecond)
	// 20 retries mirrors profile 3's retry_connect_attempts.
	p := WithDeadline(testProvider(t, srv, 20), 300*time.Millisecond)

	start := time.Now()
	var gotErr error
	for ev, err := range p.Stream(context.Background(), CompletionRequest{
		Messages: []Message{{Role: RoleUser, Content: []ContentBlock{TextBlock("hi")}}},
	}) {
		_ = ev
		if err != nil {
			gotErr = err
			break
		}
	}
	elapsed := time.Since(start)

	if gotErr == nil {
		t.Fatal("GREEN: a black-hole endpoint must not yield a clean completion")
	}
	// Unbounded, 20 retries × 5s of header wait would run ~100s. The budget must
	// cut it at ~300ms regardless of the retry count.
	if elapsed > 3*time.Second {
		t.Fatalf("GREEN: budget must bound the retry loop, took %v (want ~300ms)", elapsed)
	}
	if !strings.Contains(gotErr.Error(), "per-call deadline") {
		t.Fatalf("GREEN: error must name the per-call deadline, got: %v", gotErr)
	}
	if !strings.Contains(gotErr.Error(), callTimeoutEnv) {
		t.Fatalf("GREEN: error must name %s so it is actionable, got: %v", callTimeoutEnv, gotErr)
	}
}

// RED→GREEN 2: a stream that sends headers and some data then STALLS forever is
// also bound. "Never mid-stream" was the documented reason no deadline existed;
// this is the case that reason was protecting, and it must now be interruptible.
func TestF222CallDeadlineInterruptsStalledStream(t *testing.T) {
	release := make(chan struct{})
	var closed atomic.Bool
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		defer func() { closed.Store(true) }()
		w.Header().Set("content-type", "text/event-stream")
		w.WriteHeader(200)
		// One real frame, then silence until the client goes away.
		fmt.Fprint(w, "data: {\"choices\":[{\"delta\":{\"content\":\"partial\"}}]}\n\n")
		w.(http.Flusher).Flush()
		select {
		case <-release:
		case <-time.After(10 * time.Second):
		}
	}))
	t.Cleanup(func() { close(release); srv.Close() })

	p := WithDeadline(testProvider(t, srv, 0), 300*time.Millisecond)
	start := time.Now()
	var sawPartial, gotErr bool
	for ev, err := range p.Stream(context.Background(), CompletionRequest{
		Messages: []Message{{Role: RoleUser, Content: []ContentBlock{TextBlock("hi")}}},
	}) {
		if ev.Type == SETextDelta {
			sawPartial = true
		}
		if err != nil {
			gotErr = true
			if !strings.Contains(err.Error(), "per-call deadline") {
				t.Fatalf("GREEN: stalled-stream error must name the deadline, got: %v", err)
			}
			break
		}
	}
	elapsed := time.Since(start)
	if !sawPartial {
		t.Fatal("precondition: the partial frame should have been delivered before the stall")
	}
	if !gotErr {
		t.Fatal("GREEN: a mid-stream stall must surface a deadline error")
	}
	if elapsed > 3*time.Second {
		t.Fatalf("GREEN: mid-stream stall must be interrupted at the budget, took %v", elapsed)
	}
}

// RED→GREEN 3: a normal fast call is completely unaffected — this is the 99%+
// case and must not pay for the fix.
func TestF222CallDeadlineLeavesNormalCallsIntact(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("content-type", "text/event-stream")
		w.WriteHeader(200)
		fmt.Fprint(w, "data: {\"choices\":[{\"delta\":{\"content\":\"hello\"},\"finish_reason\":\"stop\"}]}\n\n")
		fmt.Fprint(w, "data: [DONE]\n\n")
		w.(http.Flusher).Flush()
	}))
	t.Cleanup(srv.Close)

	p := WithDeadline(testProvider(t, srv, 0), 5*time.Second)
	var text strings.Builder
	var gotErr error
	for ev, err := range p.Stream(context.Background(), CompletionRequest{
		Messages: []Message{{Role: RoleUser, Content: []ContentBlock{TextBlock("hi")}}},
	}) {
		if err != nil {
			gotErr = err
			break
		}
		if ev.Type == SETextDelta {
			text.WriteString(ev.Text)
		}
	}
	if gotErr != nil {
		t.Fatalf("normal call must succeed: %v", gotErr)
	}
	if text.String() != "hello" {
		t.Fatalf("normal call content changed: %q", text.String())
	}
}

// RED→GREEN 4: the deadline must NOT be misread by the classifiers that steer
// recovery. A timeout is neither a prompt-too-long (which spends a forced
// compaction) nor a malformed request (which forgoes all retry).
func TestF222DeadlineErrorIsNotMisclassified(t *testing.T) {
	srv := blackholeServer(t, 1500*time.Millisecond)
	p := WithDeadline(testProvider(t, srv, 0), 200*time.Millisecond)
	var gotErr error
	for _, err := range p.Stream(context.Background(), CompletionRequest{
		Messages: []Message{{Role: RoleUser, Content: []ContentBlock{TextBlock("hi")}}},
	}) {
		if err != nil {
			gotErr = err
			break
		}
	}
	if gotErr == nil {
		t.Fatal("expected a deadline error")
	}
	if IsPermanentRequestError(gotErr) {
		t.Fatalf("a deadline must not classify as a permanent request error: %v", gotErr)
	}
	if HTTPStatus(gotErr) != 0 {
		t.Fatalf("a deadline must not carry an HTTP status (would be read as a 4xx/5xx): %v", gotErr)
	}
	// IsOverflow lives in compaction (which imports llm); its rule is these
	// substrings plus status 413. Assert the error avoids that wording.
	low := strings.ToLower(gotErr.Error())
	for _, marker := range []string{"too long", "context length", "maximum context"} {
		if strings.Contains(low, marker) {
			t.Fatalf("a deadline must not read as prompt-too-long (%q): %v", marker, gotErr)
		}
	}
}

// RED→GREEN 5: the dial black-hole case — every dial fails after the dialer's own
// timeout. Production's arithmetic (20 × 30s) must collapse to the budget.
func TestF222CallDeadlineBoundsDialFailures(t *testing.T) {
	// A listener that immediately closes every accepted connection makes each
	// attempt fail fast at the DIAL/TLS layer rather than waiting for headers.
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			c.Close()
		}
	}()
	t.Cleanup(func() { ln.Close() })

	p, perr := NewProvider(Config{
		Format:        FormatOpenAI,
		BaseURL:       "http://" + ln.Addr().String(),
		APIKey:        "test-key-not-real",
		Model:         "test-model",
		MaxRetries:    20,
		RetryInterval: 10 * time.Millisecond,
	})
	if perr != nil {
		t.Fatalf("provider: %v", perr)
	}
	start := time.Now()
	var gotErr error
	for _, err := range WithDeadline(p, 400*time.Millisecond).Stream(context.Background(), CompletionRequest{
		Messages: []Message{{Role: RoleUser, Content: []ContentBlock{TextBlock("hi")}}},
	}) {
		if err != nil {
			gotErr = err
			break
		}
	}
	if gotErr == nil {
		t.Fatal("GREEN: all-dials-fail must not complete")
	}
	if elapsed := time.Since(start); elapsed > 2*time.Second {
		t.Fatalf("GREEN: 20 failing dials must collapse into the budget, took %v", elapsed)
	}
}

// RED→GREEN 6: d <= 0 is the documented OFF switch and must bypass the wrapper
// entirely (the revert path must be real, not cosmetic).
func TestF222DeadlineOffReturnsProviderUnchanged(t *testing.T) {
	base := &fakeProvider{}
	if got := WithDeadline(base, 0); got != Provider(base) {
		t.Fatal(`WithDeadline(p, 0) must return p unchanged (ARTEX_LLM_CALL_TIMEOUT=0)`)
	}
	if got := WithDeadline(nil, time.Second); got != nil {
		t.Fatal("WithDeadline(nil, …) must stay nil")
	}
}

// RED→GREEN 7: env semantics — ON by default, explicit off, typo-safe.
func TestF222CallTimeoutEnvSemantics(t *testing.T) {
	t.Setenv(callTimeoutEnv, "")
	if got := CallTimeout(); got != defaultCallTimeout {
		t.Fatalf("unset must default to %v, got %v", defaultCallTimeout, got)
	}
	t.Setenv(callTimeoutEnv, "0")
	if got := CallTimeout(); got != 0 {
		t.Fatalf(`"0" must disable, got %v`, got)
	}
	t.Setenv(callTimeoutEnv, "30s")
	if got := CallTimeout(); got != 30*time.Second {
		t.Fatalf("valid value must be honoured, got %v", got)
	}
	t.Setenv(callTimeoutEnv, "banana")
	if got := CallTimeout(); got != defaultCallTimeout {
		t.Fatalf("invalid must fall back to %v, got %v", defaultCallTimeout, got)
	}
}

// RED→GREEN 8: credentials must never reach the log. The URL may carry
// user:pass@ for a proxy-style gateway and a key may ride the query string.
func TestF222RetryLogRedactsCredentials(t *testing.T) {
	got := redactURL("http://user:secretpass@gateway.local:8080/v1?api_key=sk-secret#frag")
	if strings.Contains(got, "secretpass") {
		t.Fatalf("password leaked into log: %s", got)
	}
	if strings.Contains(got, "sk-secret") {
		t.Fatalf("query-string key leaked into log: %s", got)
	}
	if !strings.Contains(got, "gateway.local:8080") {
		t.Fatalf("host must survive redaction for diagnosis: %s", got)
	}
}

// RED→GREEN 9: every establishment attempt must leave a log line.
//
// This is what removes the production blind spot: a 9-minute gap in the log
// (23:54:31 → 00:02:22) while 20 dials of 30s each ground away in silence, with
// the DB recording zero completed calls per minute. An operator could not tell a
// stalled network from a crashed worker. Attempts are logged once they retry or
// take longer than slowAttemptLog; the credentials in the URL never are.
func TestF222RetryAttemptsAreLogged(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			c.Close()
		}
	}()
	t.Cleanup(func() { ln.Close() })

	var buf bytes.Buffer
	prevOut, prevFlags := log.Writer(), log.Flags()
	log.SetOutput(&buf)
	log.SetFlags(0)
	t.Cleanup(func() { log.SetOutput(prevOut); log.SetFlags(prevFlags) })

	p, perr := NewProvider(Config{
		Format:        FormatOpenAI,
		BaseURL:       "http://" + ln.Addr().String(),
		APIKey:        "sk-must-not-appear",
		Model:         "m",
		MaxRetries:    3,
		RetryInterval: 5 * time.Millisecond,
	})
	if perr != nil {
		t.Fatalf("provider: %v", perr)
	}
	for _, e := range WithDeadline(p, 2*time.Second).Stream(context.Background(), CompletionRequest{
		Messages: []Message{{Role: RoleUser, Content: []ContentBlock{TextBlock("hi")}}},
	}) {
		if e != nil {
			break
		}
	}
	out := buf.String()
	if n := strings.Count(out, "[llm] attempt "); n < 3 {
		t.Fatalf("every retried attempt must be logged; got %d lines:\n%s", n, out)
	}
	if strings.Contains(out, "sk-must-not-appear") {
		t.Fatalf("API key leaked into the retry log:\n%s", out)
	}
}

// TestF222FirstAttemptIsLoggedWhenSlow covers the specific production shape: the
// FIRST dial is the one that hangs for 30s, so the very first attempt must also
// produce a line (it retries nothing, so the retry counter alone would stay silent).
func TestF222FirstAttemptIsLoggedWhenSlow(t *testing.T) {
	srv := blackholeServer(t, 2*time.Second)
	var buf bytes.Buffer
	prevOut, prevFlags := log.Writer(), log.Flags()
	log.SetOutput(&buf)
	log.SetFlags(0)
	t.Cleanup(func() { log.SetOutput(prevOut); log.SetFlags(prevFlags) })

	p := WithDeadline(testProvider(t, srv, 0), 600*time.Millisecond)
	for _, e := range p.Stream(context.Background(), CompletionRequest{
		Messages: []Message{{Role: RoleUser, Content: []ContentBlock{TextBlock("hi")}}},
	}) {
		if e != nil {
			break
		}
	}
	out := buf.String()
	if !strings.Contains(out, "attempt 1/") {
		t.Fatalf("a slow FIRST attempt must be logged even though nothing retried:\n%s", out)
	}
}

// fakeProvider is an inert Provider for the off-switch assertion.
type fakeProvider struct{}

func (f *fakeProvider) Stream(context.Context, CompletionRequest) iter.Seq2[StreamEvent, error] {
	return func(func(StreamEvent, error) bool) {}
}

func (f *fakeProvider) Complete(context.Context, CompletionRequest) (Message, string, Usage, error) {
	return Message{}, "", Usage{}, errors.New("unused")
}
