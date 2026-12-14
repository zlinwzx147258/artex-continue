package llm

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

// F227 · the layered call watchdog (first-byte + resetting idle + optional total).
//
// The defect this fixes: F222 bounded every call with ONE wall clock, so a healthy
// generation that kept producing tokens was cut at 180s regardless. Production:
// 70/22,748 successful calls ran past 180s at avg 19.2 out tok/s — they were
// working the whole way. A resetting idle window tells that shape apart from the
// 645-707s black hole, which produces NOTHING.

// tokenEvery streams one OpenAI text delta every gap, indefinitely, until the
// client goes away. It is the "healthy long generation" shape: no stall, just a
// stream that legitimately outlives any fixed budget.
func tokenEvery(t *testing.T, gap time.Duration) *httptest.Server {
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

// tokensThenStall sends n deltas at gap, then goes silent until the client leaves.
func tokensThenStall(t *testing.T, n int, gap, hold time.Duration) *httptest.Server {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("content-type", "text/event-stream")
		w.WriteHeader(200)
		for i := 0; i < n; i++ {
			if _, err := fmt.Fprint(w, "data: {\"choices\":[{\"delta\":{\"content\":\"x\"}}]}\n\n"); err != nil {
				return
			}
			w.(http.Flusher).Flush()
			select {
			case <-r.Context().Done():
				return
			case <-time.After(gap):
			}
		}
		select {
		case <-r.Context().Done():
		case <-time.After(hold):
		}
	}))
	t.Cleanup(srv.Close)
	return srv
}

// runCredit streams a request and reports how many content deltas arrived, the
// error (if any), and the elapsed wall time.
func runCredit(t *testing.T, p Provider) (deltas int, err error, elapsed time.Duration) {
	t.Helper()
	start := time.Now()
	for ev, e := range p.Stream(context.Background(), CompletionRequest{
		Messages: []Message{{Role: RoleUser, Content: []ContentBlock{TextBlock("hi")}}},
	}) {
		if e != nil {
			return deltas, e, time.Since(start)
		}
		if ev.Type == SETextDelta {
			deltas++
		}
	}
	return deltas, nil, time.Since(start)
}

// SCENARIO ①: the connect black hole. 21 dial attempts × 30s ≈ 645s must still
// collapse into the first-byte layer. This is F222's benefit, and it must survive
// F227 intact.
func TestF227Scenario1BlackHoleStillBounded(t *testing.T) {
	srv := blackholeServer(t, 2*time.Second)
	// 20 retries mirrors profile 3's retry_connect_attempts.
	p := WithTimeouts(testProvider(t, srv, 20), Timeouts{FirstByte: 400 * time.Millisecond})

	_, gotErr, elapsed := runCredit(t, p)
	if gotErr == nil {
		t.Fatal("GREEN: a black-hole endpoint must not complete")
	}
	// 20 retries against a 2s-holding black hole would run ~42s unbounded (the
	// production shape: 21 × 30s ≈ 645s). 1.5s proves the bound is the LAYER, not
	// an arithmetic coincidence.
	if elapsed > 1500*time.Millisecond {
		t.Fatalf("GREEN: first-byte layer must bound the retry loop, took %v (want ~400ms, unbounded ~42s)", elapsed)
	}
	if !strings.Contains(gotErr.Error(), firstByteTimeoutEnv) {
		t.Fatalf("GREEN: the abort must name %s, got: %v", firstByteTimeoutEnv, gotErr)
	}
	if !strings.Contains(gotErr.Error(), "no first token") {
		t.Fatalf("GREEN: the abort must say the failure was the missing first token, got: %v", gotErr)
	}
}

// SCENARIO ② (**the core acceptance point**): a healthy long generation that
// keeps producing a token every gap must NEVER be cut, even when it runs many
// times longer than the first-byte window. This is exactly what F222's wall clock
// got wrong, and it is the user's requirement:
//
//	「有 LLM 数据接收的时候就不应该判断为超时呀」
//
// With the F222 shape (one fixed 800ms budget) this test fails at ~800ms with 16
// deltas; with the resetting idle layer it survives the full 2.5s.
func TestF227Scenario2HealthyLongGenerationNotCut(t *testing.T) {
	const total = 2500 * time.Millisecond
	const gap = 50 * time.Millisecond
	srv := tokenEvery(t, gap)

	p := WithTimeouts(testProvider(t, srv, 0), Timeouts{
		FirstByte: 800 * time.Millisecond, // ~16× shorter than the stream
		Idle:      300 * time.Millisecond, // 6× the inter-token gap
	})

	// The stream never ends on its own, so stop the consumer at `total` — the
	// watchdog under test must not be what ends it.
	ctx, cancel := context.WithTimeout(context.Background(), total)
	defer cancel()

	start := time.Now()
	var deltas int
	var abort error
	for ev, e := range p.Stream(ctx, CompletionRequest{
		Messages: []Message{{Role: RoleUser, Content: []ContentBlock{TextBlock("hi")}}},
	}) {
		if e != nil {
			// The test's own stop deadline may end this. Any abort that arrives
			// while that deadline is still in the future was produced by the
			// watchdog — that is the defect this test exists to catch, whatever
			// layer or knob it names.
			if ctx.Err() == nil {
				abort = e
			}
			break
		}
		if ev.Type == SETextDelta {
			deltas++
		}
	}
	elapsed := time.Since(start)

	if abort != nil {
		t.Fatalf("GREEN(scenario ②): a healthy long generation was cut by the watchdog after %v with %d tokens: %v",
			elapsed, deltas, abort)
	}
	// It must actually have outlived the first-byte window, otherwise the test
	// proves nothing about the reset.
	if elapsed < 2*total/3 {
		t.Fatalf("precondition: the call must run ~%v (well past the %v first-byte window), ran %v",
			total, 800*time.Millisecond, elapsed)
	}
	want := int(total / gap)
	if deltas < want/2 {
		t.Fatalf("GREEN(scenario ②): expected ~%d tokens over %v, got %d", want, elapsed, deltas)
	}
}

// SCENARIO ②b: the reset must be measured from the LAST token, not from the
// first. A slow-but-alive stream (gap close to the idle window) survives only if
// every token restarts the clock — a fixed window from call start would fire.
func TestF227Scenario2bIdleResetsOnEveryToken(t *testing.T) {
	const gap = 200 * time.Millisecond
	const total = 1400 * time.Millisecond // 7× the idle window
	srv := tokenEvery(t, gap)

	p := WithTimeouts(testProvider(t, srv, 0), Timeouts{
		FirstByte: 500 * time.Millisecond, // passes on the first token at 200ms
		Idle:      300 * time.Millisecond, // 1.5× the gap: safe ONLY if resetting
	})

	ctx, cancel := context.WithTimeout(context.Background(), total)
	defer cancel()
	var deltas int
	for ev, e := range p.Stream(ctx, CompletionRequest{
		Messages: []Message{{Role: RoleUser, Content: []ContentBlock{TextBlock("hi")}}},
	}) {
		if e != nil {
			if strings.Contains(e.Error(), idleTimeoutEnv) {
				t.Fatalf("GREEN: idle window must reset on every token; cut after %d tokens: %v", deltas, e)
			}
			break
		}
		if ev.Type == SETextDelta {
			deltas++
		}
	}
	if deltas < 5 {
		t.Fatalf("GREEN: expected ≥5 tokens over %v with a 300ms resetting window, got %d", total, deltas)
	}
}

// SCENARIO ③: a stream that emits some tokens and then goes silent must be cut by
// the idle layer — and in ~idle, not in first-byte.
func TestF227Scenario3MidStreamStallCut(t *testing.T) {
	srv := tokensThenStall(t, 10, 10*time.Millisecond, 5*time.Second)
	p := WithTimeouts(testProvider(t, srv, 0), Timeouts{
		FirstByte: 5 * time.Second, // deliberately generous: the idle layer must fire
		Idle:      300 * time.Millisecond,
	})

	deltas, gotErr, elapsed := runCredit(t, p)
	if gotErr == nil {
		t.Fatal("GREEN: a mid-stream stall must surface an abort")
	}
	if deltas < 10 {
		t.Fatalf("precondition: the 10 pre-stall tokens should have been delivered, got %d", deltas)
	}
	if elapsed > 3*time.Second {
		t.Fatalf("GREEN: idle layer must cut the stall at ~300ms, took %v (first-byte was 5s)", elapsed)
	}
	if !strings.Contains(gotErr.Error(), idleTimeoutEnv) {
		t.Fatalf("GREEN: the abort must name %s, got: %v", idleTimeoutEnv, gotErr)
	}
	if !strings.Contains(gotErr.Error(), "idle") {
		t.Fatalf("GREEN: the abort must say the stream went idle, got: %v", gotErr)
	}
}

// SCENARIO ④: a normal fast call is untouched and pays nothing.
func TestF227Scenario4NormalCallUnchanged(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("content-type", "text/event-stream")
		w.WriteHeader(200)
		fmt.Fprint(w, "data: {\"choices\":[{\"delta\":{\"content\":\"hel\"}}]}\n\n")
		fmt.Fprint(w, "data: {\"choices\":[{\"delta\":{\"content\":\"lo\"},\"finish_reason\":\"stop\"}]}\n\n")
		fmt.Fprint(w, "data: [DONE]\n\n")
		w.(http.Flusher).Flush()
	}))
	t.Cleanup(srv.Close)

	p := WithTimeouts(testProvider(t, srv, 0), Timeouts{
		FirstByte: 5 * time.Second, Idle: 2 * time.Second,
	})
	acc := NewAccumulator()
	for ev, err := range p.Stream(context.Background(), CompletionRequest{
		Messages: []Message{{Role: RoleUser, Content: []ContentBlock{TextBlock("hi")}}},
	}) {
		if err != nil {
			t.Fatalf("normal call must succeed: %v", err)
		}
		acc.Add(ev)
	}
	if got := acc.Message().Text(); got != "hello" {
		t.Fatalf("normal call content changed: %q", got)
	}
}

// The content rule is the correctness hinge, so it is pinned directly: protocol
// bookkeeping (message_start / message_delta / message_stop) must NOT count as
// progress — otherwise message_start ends the first-byte phase before any token
// exists and the long-thinking case loses its guard. Empty deltas must not count
// either: they are flush frames, not payload.
func TestF227HasContentRule(t *testing.T) {
	for _, tc := range []struct {
		name string
		ev   StreamEvent
		want bool
	}{
		{"text delta", StreamEvent{Type: SETextDelta, Text: "x"}, true},
		{"thinking delta", StreamEvent{Type: SEThinkingDelta, Text: "x"}, true},
		{"tool input json", StreamEvent{Type: SEToolInputJSON, Text: "{\"a\":"}, true},
		{"thinking signature", StreamEvent{Type: SEThinkingSignature, Text: "sig"}, true},
		{"tool use start", StreamEvent{Type: SEToolUseStart, ToolID: "t1", ToolName: "bash"}, true},
		{"empty text delta", StreamEvent{Type: SETextDelta}, false},
		{"message_start", StreamEvent{Type: SEMessageStart, Usage: Usage{InputTokens: 5}}, false},
		{"message_delta", StreamEvent{Type: SEMessageDelta, StopReason: "end_turn"}, false},
		{"message_stop", StreamEvent{Type: SEMessageStop}, false},
		{"empty event", StreamEvent{}, false},
	} {
		if got := hasContent(tc.ev); got != tc.want {
			t.Errorf("%s: hasContent = %v, want %v", tc.name, got, tc.want)
		}
	}
}

// Bookkeeping events must not keep a dead stream alive: a provider that sends
// message_start then nothing must still be cut by the first-byte layer.
func TestF227BookkeepingDoesNotMaskStall(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("content-type", "text/event-stream")
		w.WriteHeader(200)
		// message_start carries usage only; then silence.
		fmt.Fprint(w, "data: {\"choices\":[{\"delta\":{\"role\":\"assistant\"}}]}\n\n")
		w.(http.Flusher).Flush()
		select {
		case <-r.Context().Done():
		case <-time.After(5 * time.Second):
		}
	}))
	t.Cleanup(srv.Close)

	p := WithTimeouts(testProvider(t, srv, 0), Timeouts{FirstByte: 300 * time.Millisecond})
	_, gotErr, elapsed := runCredit(t, p)
	if gotErr == nil {
		t.Fatal("GREEN: a role-only frame is not a token; the call must abort")
	}
	if elapsed > 3*time.Second {
		t.Fatalf("GREEN: first-byte layer must fire at ~300ms, took %v", elapsed)
	}
}

// Layer 3 is the documented opt-in total cap, and it is OFF by default (F222's
// defect was precisely "on by default").
func TestF227Layer3DefaultOffAndOptIn(t *testing.T) {
	for _, k := range []string{firstByteTimeoutEnv, idleTimeoutEnv, callTimeoutEnv} {
		t.Setenv(k, "")
	}
	if got := TimeoutsFromEnv(); got.FirstByte != 180*time.Second || got.Idle != 120*time.Second || got.Total != 0 {
		t.Fatalf("defaults must be 180s/120s/off, got %+v", got)
	}
	t.Setenv(callTimeoutEnv, "1800s")
	if got := TimeoutsFromEnv().Total; got != 1800*time.Second {
		t.Fatalf("layer 3 must be opt-in, got %v", got)
	}
	// A dribbling stream (token every 50ms, forever) is cut by layer 3 alone.
	srv := tokenEvery(t, 50*time.Millisecond)
	p := WithTimeouts(testProvider(t, srv, 0), Timeouts{Total: 500 * time.Millisecond})
	_, gotErr, elapsed := runCredit(t, p)
	if gotErr == nil {
		t.Fatal("GREEN: layer 3 must end the infinite dribble")
	}
	if !strings.Contains(gotErr.Error(), callTimeoutEnv) {
		t.Fatalf("GREEN: the abort must name %s, got: %v", callTimeoutEnv, gotErr)
	}
	if elapsed > 3*time.Second {
		t.Fatalf("GREEN: layer 3 must fire at ~500ms, took %v", elapsed)
	}
}

// Env semantics per layer: unset → default, "0" → off, typo → default (a typo must
// never silently disarm a layer).
func TestF227EnvWindowSemantics(t *testing.T) {
	t.Setenv(idleTimeoutEnv, "")
	if got := TimeoutsFromEnv().Idle; got != defaultIdleTimeout {
		t.Fatalf("unset idle must default to %v, got %v", defaultIdleTimeout, got)
	}
	t.Setenv(idleTimeoutEnv, "0")
	if got := TimeoutsFromEnv().Idle; got != 0 {
		t.Fatalf(`"0" must disable the idle layer, got %v`, got)
	}
	t.Setenv(idleTimeoutEnv, "45s")
	if got := TimeoutsFromEnv().Idle; got != 45*time.Second {
		t.Fatalf("valid value must be honoured, got %v", got)
	}
	t.Setenv(idleTimeoutEnv, "banana")
	if got := TimeoutsFromEnv().Idle; got != defaultIdleTimeout {
		t.Fatalf("invalid must fall back to %v, got %v", defaultIdleTimeout, got)
	}
	// All layers off ⇒ the provider is returned unwrapped: the revert is real.
	t.Setenv(firstByteTimeoutEnv, "0")
	t.Setenv(idleTimeoutEnv, "0")
	t.Setenv(callTimeoutEnv, "0")
	base := &fakeProvider{}
	if got := WithTimeouts(base, TimeoutsFromEnv()); got != Provider(base) {
		t.Fatal("all layers off must return the provider unchanged")
	}
}

// A caller cancellation must keep its own cause and must NOT be relabelled as a
// watchdog hit (F222 reported "per-call deadline" for a plain caller cancel, which
// sent operators looking at the wrong knob).
func TestF227CallerCancelNotRelabelled(t *testing.T) {
	srv := tokenEvery(t, 50*time.Millisecond)
	p := WithTimeouts(testProvider(t, srv, 0), Timeouts{
		FirstByte: 5 * time.Second, Idle: 5 * time.Second,
	})
	ctx, cancel := context.WithCancel(context.Background())
	go func() { time.Sleep(200 * time.Millisecond); cancel() }()
	var gotErr error
	for _, e := range p.Stream(ctx, CompletionRequest{
		Messages: []Message{{Role: RoleUser, Content: []ContentBlock{TextBlock("hi")}}},
	}) {
		if e != nil {
			gotErr = e
			break
		}
	}
	if gotErr == nil {
		t.Fatal("a cancelled call must not report success")
	}
	for _, knob := range []string{firstByteTimeoutEnv, idleTimeoutEnv, callTimeoutEnv} {
		if strings.Contains(gotErr.Error(), knob) {
			t.Fatalf("a caller cancel must not be blamed on %s: %v", knob, gotErr)
		}
	}
}

// A watchdog abort must stay unclassifiable by the recovery classifiers, exactly
// as F222 required: not a prompt-too-long (which spends a forced compaction), not
// a malformed request (which forgoes retry), and it must still read as a deadline.
func TestF227AbortNotMisclassified(t *testing.T) {
	srv := blackholeServer(t, 2*time.Second)
	p := WithTimeouts(testProvider(t, srv, 0), Timeouts{FirstByte: 250 * time.Millisecond})
	var gotErr error
	for _, e := range p.Stream(context.Background(), CompletionRequest{
		Messages: []Message{{Role: RoleUser, Content: []ContentBlock{TextBlock("hi")}}},
	}) {
		if e != nil {
			gotErr = e
			break
		}
	}
	if gotErr == nil {
		t.Fatal("expected an abort")
	}
	if !errors.Is(gotErr, context.DeadlineExceeded) {
		t.Fatalf("an abort must remain context.DeadlineExceeded-shaped for upper layers: %v", gotErr)
	}
	if IsPermanentRequestError(gotErr) {
		t.Fatalf("an abort must not classify as a permanent request error: %v", gotErr)
	}
	if HTTPStatus(gotErr) != 0 {
		t.Fatalf("an abort must not carry an HTTP status: %v", gotErr)
	}
	low := strings.ToLower(gotErr.Error())
	for _, marker := range []string{"too long", "context length", "maximum context"} {
		if strings.Contains(low, marker) {
			t.Fatalf("an abort must not read as prompt-too-long (%q): %v", marker, gotErr)
		}
	}
}

// Complete has no token-level progress, so layer 1 legitimately spans the whole
// call. A black-hole non-streaming call must still be bounded.
func TestF227CompleteFirstByteBound(t *testing.T) {
	srv := blackholeServer(t, 3*time.Second)
	p := WithTimeouts(testProvider(t, srv, 0), Timeouts{FirstByte: 300 * time.Millisecond})
	start := time.Now()
	_, _, _, err := p.Complete(context.Background(), CompletionRequest{
		Messages: []Message{{Role: RoleUser, Content: []ContentBlock{TextBlock("hi")}}},
	})
	if err == nil {
		t.Fatal("GREEN: a non-streaming black hole must be bounded")
	}
	if elapsed := time.Since(start); elapsed > 3*time.Second {
		t.Fatalf("GREEN: Complete must be cut at ~300ms, took %v", elapsed)
	}
	if !strings.Contains(err.Error(), firstByteTimeoutEnv) {
		t.Fatalf("GREEN: the abort must name %s, got: %v", firstByteTimeoutEnv, err)
	}
}

// The watchdog goroutine must exit on EVERY way a call can end: cleanly, by
// abort, and by caller cancel. Goroutine COUNTS are deliberately not used here —
// the HTTP transport's own keep-alive readers are goroutines too, and counting
// them made the earlier version of this test fail for reasons that had nothing to
// do with the watchdog. The watchdog instead reports its own exit through an
// unexported channel, so the assertion is exact rather than statistical.
func TestF227WatchdogGoroutineExitsOnCallEnd(t *testing.T) {
	const okBody = "data: {\"choices\":[{\"delta\":{\"content\":\"hi\"},\"finish_reason\":\"stop\"}]}\n\n" +
		"data: [DONE]\n\n"
	okSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("content-type", "text/event-stream")
		w.WriteHeader(200)
		fmt.Fprint(w, okBody)
		w.(http.Flusher).Flush()
	}))
	t.Cleanup(okSrv.Close)

	// 1) a closed watchdog exits its goroutine.
	w := newStallWatchdog(func(error) {}, Timeouts{FirstByte: 2 * time.Second, Idle: time.Second})
	w.progress(StreamEvent{Type: SETextDelta, Text: "x"})
	w.close()
	select {
	case <-w.done:
	case <-time.After(2 * time.Second):
		t.Fatal("watchdog goroutine did not exit after close()")
	}

	// 2) a watchdog that actually FIRED has also exited: it cancels and returns,
	// so no goroutine is left holding a timer.
	fired := make(chan struct{})
	w2 := newStallWatchdog(func(error) { close(fired) }, Timeouts{FirstByte: 50 * time.Millisecond})
	select {
	case <-fired:
	case <-time.After(2 * time.Second):
		t.Fatal("first-byte watchdog never fired")
	}
	select {
	case <-w2.done:
	case <-time.After(2 * time.Second):
		t.Fatal("a watchdog that fired must still exit its goroutine")
	}
	w2.close() // idempotent: must not panic against the already-exited goroutine

	// 3) through the provider: 20 completed calls, then a pause longer than the
	// idle window, then one more call. A stale timer left by a previous call would
	// cancel during the pause or during the following call.
	p := WithTimeouts(testProvider(t, okSrv, 0), Timeouts{FirstByte: 2 * time.Second, Idle: 100 * time.Millisecond})
	for i := 0; i < 20; i++ {
		acc := NewAccumulator()
		for ev, err := range p.Stream(context.Background(), CompletionRequest{
			Messages: []Message{{Role: RoleUser, Content: []ContentBlock{TextBlock("hi")}}},
		}) {
			if err != nil {
				t.Fatalf("call %d failed: %v", i, err)
			}
			acc.Add(ev)
		}
	}
	time.Sleep(250 * time.Millisecond)
	acc := NewAccumulator()
	for ev, err := range p.Stream(context.Background(), CompletionRequest{
		Messages: []Message{{Role: RoleUser, Content: []ContentBlock{TextBlock("hi")}}},
	}) {
		if err != nil {
			t.Fatalf("post-pause call failed (a stale timer may have cancelled it): %v", err)
		}
		acc.Add(ev)
	}
	if got := acc.Message().Text(); got != "hi" {
		t.Fatalf("post-pause call content: %q", got)
	}
}
