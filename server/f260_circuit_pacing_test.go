package server

// F260 · the three defects R327 confirmed, at the layer where they lived.
//
//	① 误熔断   429 / gateway_concurrency_limit tripped the breaker exactly like a
//	            real 502, rerouting work off a provider that was demonstrably still
//	            serving requests (33/33 trips were followed by a success within
//	            1–46s, median 7s). 95% of the 61 production trips were this.
//	② 阶梯失效 Pass deleted the state row, so Trips was always 0 at the next trip
//	            and the 1m/5m/30m ladder was unreachable in practice: 61/61 trips
//	            cooled exactly 1m0s and oscillated every 1–3 minutes.
//	③ 归因丢失 gateContext rebuilt the selection as {profileID: id}, dropping the
//	            task handle, so SDK-driven failures logged `task ?` — 32 of 102
//	            circuit lines in production.
//
// Both new behaviours default to OFF, so every "red" expectation below doubles as
// the rollback assertion: an unset environment must reproduce the pre-F260 bytes.

import (
	"context"
	"errors"
	"log"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Autumn-27/norma/llm"
)

// f260Server builds a bare Server with the gate on, plus the two F260 switches
// exactly as an operator would set them.
func f260Server(t *testing.T, fails int, ttl time.Duration, pacing bool, stable time.Duration) *Server {
	t.Helper()
	s := circuitTestServer(fails, ttl)
	s.llmHealth.SetStableWindow(stable)
	g := s.llmCircuit
	g.pacing, g.stable = pacing, stable
	s.llmCircuit = g
	return s
}

// f260LockWriter captures log output without racing the goroutines the package's
// other tests leave running.
type f260LockWriter struct {
	mu *sync.Mutex
	sb *strings.Builder
}

func (w *f260LockWriter) Write(p []byte) (int, error) {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.sb.Write(p)
}

// f260CaptureLog redirects the standard logger for one test and returns a reader.
func f260CaptureLog(t *testing.T) func() string {
	t.Helper()
	var mu sync.Mutex
	var sb strings.Builder
	prev := log.Writer()
	log.SetOutput(&f260LockWriter{mu: &mu, sb: &sb})
	t.Cleanup(func() { log.SetOutput(prev) })
	return func() string {
		mu.Lock()
		defer mu.Unlock()
		return sb.String()
	}
}

// productionThrottle is the exact upstream line from startup-b25.log (1794 hits).
func productionThrottle() error {
	return errors.New("openai-responses: gateway_concurrency_limit: " +
		"Concurrency limit exceeded for user, please retry later")
}

// ageWindow moves the profile's cooling window into the past, i.e. makes the next
// failure a fresh closed→open transition. This is the same transition the process
// performs when a real window expires, just without waiting out a 1m/5m rung.
func ageWindow(s *Server, id int64) {
	st := s.llmHealth.Get(id)
	st.OpenUntil = time.Now().Add(-time.Second)
	s.llmHealth.Restore(id, st)
}

// =============================================================================
// ① 红/绿：限流类不熔断
// =============================================================================

// RED (pacing off = today's behaviour): three throttles in a row trip the breaker,
// and the call is rerouted to another profile — even though the provider would have
// served the next request seconds later.
func TestF260ThrottleTripsBreakerWhenPacingOff(t *testing.T) {
	s := f260Server(t, 3, time.Minute, false, 0)
	sel := taskLLMSelection{profileID: 3}

	tripped := false
	for i := 0; i < 3; i++ {
		if s.noteAttemptFailure(sel, productionThrottle()) {
			tripped = true
		}
	}
	if !tripped || !s.circuitOpen(3) {
		t.Fatal("pacing off: three throttles must trip (this is the R327 defect shape)")
	}
	if got := s.llmHealth.Paced(3); got != 0 {
		t.Fatalf("pacing off: the pacing counter must stay untouched, got %d", got)
	}
}

// GREEN (pacing on): a throttle is never a fault. No amount of throttling opens the
// breaker, the profile stays usable (so nothing fails over), and the throttle is
// counted where an operator can see it.
func TestF260ThrottleNeverTripsBreakerWhenPacingOn(t *testing.T) {
	s := f260Server(t, 3, time.Minute, true, 0)
	sel := taskLLMSelection{profileID: 3}

	for i := 0; i < 20; i++ {
		if s.noteAttemptFailure(sel, productionThrottle()) {
			t.Fatalf("throttle #%d tripped the breaker with pacing on; a throttle is a "+
				"pacing fact about our own rate, not a provider fault", i+1)
		}
	}
	if s.llmHealth.IsOpen(3) {
		t.Fatal("pacing on: 20 consecutive throttles must never cool the provider down")
	}
	if _, ok := s.circuitFailover(sel, func() taskLLMState { return taskLLMState{ProfileIDs: []int64{3}} }); ok {
		t.Fatal("pacing on: a throttled-but-healthy profile must NOT be replaced by another")
	}
	if got := s.llmHealth.Paced(3); got != 20 {
		t.Fatalf("Paced=%d, want 20 (the suppressed-throttle counterfactual)", got)
	}
	if st := s.llmHealth.Get(3); st.Fails != 0 || st.Trips != 0 {
		t.Fatalf("pacing on: breaker counters moved: %+v", st)
	}
}

// ② 绿（不破坏真故障）：with pacing ON, a real 502 must still trip exactly as
// before. This boundary is what makes the fix safe: the breaker keeps all of its
// authority over actual faults.
func TestF260RealFaultStillTripsWithPacingOn(t *testing.T) {
	s := f260Server(t, 3, time.Minute, true, 0)
	sel := taskLLMSelection{profileID: 3}

	realFault := errors.New("openai-responses: status 502: Upstream service temporarily unavailable")
	for i := 0; i < 2; i++ {
		if s.noteAttemptFailure(sel, realFault) {
			t.Fatalf("tripped after %d faults, threshold is 3", i+1)
		}
	}
	if !s.noteAttemptFailure(sel, realFault) {
		t.Fatal("pacing on: three consecutive 502s must still trip the breaker")
	}
	if !s.circuitOpen(3) {
		t.Fatal("pacing on: the breaker must be open after a 502 storm")
	}
	if got := s.llmHealth.Paced(3); got != 0 {
		t.Fatalf("a 5xx was counted as pacing (Paced=%d)", got)
	}
}

// A 502 whose BODY quotes a 429 must not be excused by the pacing switch: the
// error's own status decides (the F211/R193 caliber).
func TestF260QuotedThrottleInsideRealFaultIsNotExcused(t *testing.T) {
	s := f260Server(t, 2, time.Minute, true, 0)
	sel := taskLLMSelection{profileID: 3}
	trap := errors.New(`gw: status 502: upstream peer said status 429: slow down`)
	s.noteAttemptFailure(sel, trap)
	if !s.noteAttemptFailure(sel, trap) {
		t.Fatal("a 502 that merely quotes a 429 must still trip the breaker")
	}
	if !s.circuitOpen(3) {
		t.Fatal("the breaker must be open: the provider failed, it was not merely busy")
	}
}

// =============================================================================
// ② 红/绿：退避阶梯升级 + 稳定后重置
// =============================================================================

// RED (stable window off = today's behaviour): every trip cools 1m and the ladder
// never leaves its first rung, because the success in between throws the count
// away. This is the production measurement: 61/61 trips, all 1m0s.
func TestF260LadderStuckAtFirstRungWhenStableOff(t *testing.T) {
	s := f260Server(t, 1, 0, false, 0)
	sel := taskLLMSelection{profileID: 3}
	var got []time.Duration
	for i := 0; i < 3; i++ {
		s.noteAttemptFailure(sel, errors.New("status 502"))
		st := s.llmHealth.Get(3)
		got = append(got, st.OpenUntil.Sub(st.LastAt).Round(time.Second))
		s.circuitPass(sel) // the probe succeeds
	}
	for i, d := range got {
		if d != time.Minute {
			t.Fatalf("cooldown #%d = %v; with the stable window off every trip must be 1m "+
				"(the R327 defect), got all: %v", i+1, d, got)
		}
	}
}

// GREEN (stable window 10m): the ladder escalates 1m → 5m → 30m, because a success
// inside the window no longer forgets the rung.
func TestF260LadderEscalatesWithStableWindow(t *testing.T) {
	s := f260Server(t, 1, 0, false, 10*time.Minute)
	sel := taskLLMSelection{profileID: 3}
	want := []time.Duration{time.Minute, 5 * time.Minute, 30 * time.Minute}
	var got []time.Duration
	for i := 0; i < 3; i++ {
		s.noteAttemptFailure(sel, errors.New("status 502"))
		st := s.llmHealth.Get(3)
		got = append(got, st.OpenUntil.Sub(st.LastAt).Round(time.Second))
		s.circuitPass(sel) // probe succeeds, rung survives
		ageWindow(s, 3)    // next failure is a fresh closed→open transition
	}
	for i, w := range want {
		if got[i] != w {
			t.Fatalf("cooldown #%d = %v, want %v (ladder 1m→5m→30m); got all: %v", i+1, got[i], w, got)
		}
	}
}

// ④ 稳定后重置：窗口内无失败 ⇒ 档位归零，下一次熔断回到 1m。Without this the fix
// would just move the defect: an unbounded Trips would keep a profile at 30m months
// after one bad afternoon.
func TestF260LadderResetsAfterStableSuccess(t *testing.T) {
	s := f260Server(t, 1, 0, false, 20*time.Millisecond)
	sel := taskLLMSelection{profileID: 3}

	// Climb to rung 2.
	s.noteAttemptFailure(sel, errors.New("status 502"))
	ageWindow(s, 3)
	s.noteAttemptFailure(sel, errors.New("status 502"))
	if st := s.llmHealth.Get(3); st.Trips != 2 {
		t.Fatalf("Trips=%d, want 2 (setup: the ladder should have climbed)", st.Trips)
	}

	// A success, then silence for longer than the window, then another success: the
	// second one observes the expiry and forgets the rung.
	s.circuitPass(sel)
	time.Sleep(30 * time.Millisecond)
	s.circuitPass(sel)
	if n := len(s.llmHealth.Snapshot()); n != 0 {
		t.Fatalf("the ladder rung survived a full stable window (rows=%d)", n)
	}
	// And the next failure really does start over at 1m.
	s.noteAttemptFailure(sel, errors.New("status 502"))
	st := s.llmHealth.Get(3)
	if st.Trips != 1 {
		t.Fatalf("Trips=%d after a stable reset, want 1 (back to the first rung)", st.Trips)
	}
	if d := st.OpenUntil.Sub(st.LastAt).Round(time.Second); d != time.Minute {
		t.Fatalf("cooldown=%v after a stable reset, want 1m again", d)
	}
}

// =============================================================================
// ③ 红/绿：归因带上 task
// =============================================================================

// RED (before): the SDK-path trip line logged `task ?` because gateContext dropped
// the task handle. GREEN: it names the task. Driven through a REAL provider and the
// REAL establishment-retry loop, i.e. the exact production path (the same harness
// F251 uses for its counting test).
func TestF260TripLineCarriesTaskID(t *testing.T) {
	var hits int32
	prov := sdk502Provider(t, &hits)
	s := f260Server(t, 1, time.Minute, false, 0)
	s.provByProfile[3] = &provEntry{prov: prov}
	logs := f260CaptureLog(t)

	sel := taskLLMSelection{profileID: 3, task: &Task{ID: "14"}, provider: prov}
	ctx := s.gateContext(context.Background(), sel)
	if ctx == nil {
		t.Fatal("gateContext must never return nil")
	}
	if _, _, _, err := prov.Complete(ctx, llm.CompletionRequest{}); err == nil {
		t.Fatal("an always-502 provider must surface an error")
	}

	out := logs()
	if !strings.Contains(out, "[llm-circuit] task 14 profile #3") {
		t.Fatalf("the trip line lost its task attribution; want `task 14`, got:\n%s", out)
	}
	if strings.Contains(out, "task ?") {
		t.Fatalf("the trip line still reports `task ?`; got:\n%s", out)
	}
}

// A selection with no task handle (agent-binding / global paths build one) still
// degrades to `?` rather than a fabricated id — the one case where `?` is correct.
func TestF260TripLineWithoutTaskStillTolerated(t *testing.T) {
	var hits int32
	prov := sdk502Provider(t, &hits)
	s := f260Server(t, 1, time.Minute, false, 0)
	logs := f260CaptureLog(t)

	sel := taskLLMSelection{profileID: 3, provider: prov}
	if _, _, _, err := prov.Complete(s.gateContext(context.Background(), sel), llm.CompletionRequest{}); err == nil {
		t.Fatal("always-502 must surface an error")
	}
	if out := logs(); !strings.Contains(out, "task ?") {
		t.Fatalf("a taskless selection must degrade to `?`, got:\n%s", out)
	}
}

// =============================================================================
// ⑤ the switches themselves: defaults, opt-in, and what the log announces
// =============================================================================

// Both F260 behaviours must DEFAULT OFF: an unset environment has to reproduce the
// pre-F260 bytes, or shipping this would change production semantics silently.
func TestF260SwitchesDefaultOff(t *testing.T) {
	g, _, _ := resolveLLMCircuitGate("", "", 3, 0)
	g = g.withF260("", "")
	if g.pacing {
		t.Fatal("pacing must default to off")
	}
	if g.stable != 0 {
		t.Fatalf("stable window must default to 0, got %v", g.stable)
	}
}

// Explicit opt-in, plus every spelling an operator might reasonably use.
func TestF260SwitchesParseOptIn(t *testing.T) {
	g, _, _ := resolveLLMCircuitGate("", "", 3, 0)
	on := g.withF260("1", "10m")
	if !on.pacing {
		t.Fatal("ARTEX_LLM_CIRCUIT_PACING=1 must enable pacing")
	}
	if on.stable != 10*time.Minute {
		t.Fatalf("stable=%v, want 10m", on.stable)
	}
	for _, v := range []string{"true", "TRUE", "on", "yes"} {
		if !g.withF260(v, "").pacing {
			t.Fatalf("%q should enable pacing", v)
		}
	}
	// An invalid value must fail CONSERVATIVE (stay off), never silently enable.
	bad := g.withF260("maybe", "nonsense")
	if bad.pacing || bad.stable != 0 {
		t.Fatalf("invalid values must leave both off, got pacing=%v stable=%v", bad.pacing, bad.stable)
	}
	// A disabled gate ignores both: honouring them would be a lie, since every
	// method returns early when the gate is off.
	off, _, _ := resolveLLMCircuitGate("0", "", 3, 0)
	if got := off.withF260("1", "10m"); got.pacing || got.stable != 0 {
		t.Fatalf("a disabled gate must ignore the F260 switches, got %+v", got)
	}
}

// The pacing-aware backoff must engage only when pacing is on, and must then push
// the whole throttle family onto F204's slow, jittered ladder.
func TestF260PacingWidensTheBackoffLadder(t *testing.T) {
	configured := func(int) time.Duration { return 750 * time.Millisecond }
	throttle := productionThrottle()
	// A bare 429: F204's IsConcurrencyLimited does NOT match it, so it is the one
	// error whose treatment the pacing switch actually changes.
	plain := errors.New("anthropic: status 429: rate_limit_error")
	fault := errors.New("openai-responses: status 502: boom")

	off := f260Server(t, 3, 0, false, 0)
	if d := off.circuitWait(configured, 0, throttle); d <= 750*time.Millisecond {
		t.Fatalf("gateway_concurrency_limit must still use the slow ladder (F204), got %v", d)
	}
	if d := off.circuitWait(configured, 0, plain); d != 750*time.Millisecond {
		t.Fatalf("pacing off: a plain 429 must keep the configured interval, got %v", d)
	}

	on := f260Server(t, 3, 0, true, 0)
	if d := on.circuitWait(configured, 0, plain); d <= 750*time.Millisecond {
		t.Fatalf("pacing on: a plain 429 must back off on the slow ladder, got %v", d)
	}
	if d := on.circuitWait(configured, 0, fault); d != 750*time.Millisecond {
		t.Fatalf("a 502 must keep the configured retry interval (it trips, it does not wait), got %v", d)
	}
}

// The gate must announce both F260 switches in their resolved state, including
// "off" — a behavioural switch readable only from its absence is the defect class
// this file exists to end.
func TestF260GateAnnouncesSwitchState(t *testing.T) {
	logs := f260CaptureLog(t)
	s := circuitTestServer(3, 0)
	s.applyLLMCircuitGate()
	out := logs()
	if !strings.Contains(out, "F260 开关") {
		t.Fatalf("the gate did not announce its F260 state:\n%s", out)
	}
	if !strings.Contains(out, "关闭") {
		t.Fatalf("with no environment set both switches must report 关闭:\n%s", out)
	}
}

// A throttle must not buy the SDK loop an unbounded budget. F251's whole point was
// that one logical request costs 3 dials against a failing endpoint; pacing takes
// throttles out of the breaker, so without its own ceiling it would hand those 21
// dials back. Driven through a REAL provider and the REAL establishment loop, so the
// dial count below is the production number, not a simulated one.
func TestF260PacingBoundsThrottleRetriesPerCall(t *testing.T) {
	var hits int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		atomic.AddInt32(&hits, 1)
		w.WriteHeader(http.StatusTooManyRequests)
		_, _ = w.Write([]byte(`{"error":{"code":"rate_limit_exceeded",` +
			`"message":"gateway_concurrency_limit: Concurrency limit exceeded for user, please retry later"}}`))
	}))
	t.Cleanup(srv.Close)
	prov, err := llm.NewProvider(llm.Config{
		Format: llm.FormatOpenAIResponses, BaseURL: srv.URL, APIKey: "k", Model: "m",
		MaxRetries: 20, RetryInterval: time.Millisecond, // production's 21-attempt ladder
	})
	if err != nil {
		t.Fatal(err)
	}

	s := f260Server(t, 3, time.Minute, true, 0)
	logs := f260CaptureLog(t)
	sel := taskLLMSelection{profileID: 3, task: &Task{ID: "14"}, provider: prov}

	if _, _, _, err := prov.Complete(s.gateContext(context.Background(), sel), llm.CompletionRequest{}); err == nil {
		t.Fatal("an always-429 provider must surface an error")
	}
	// 1 first attempt + maxPacedRetries re-attempts, NOT the 21-attempt budget.
	if n := atomic.LoadInt32(&hits); n != maxPacedRetries+1 {
		t.Fatalf("upstream dials=%d, want %d (pacing must not hand back the 21-attempt budget)",
			n, maxPacedRetries+1)
	}
	if s.llmHealth.IsOpen(3) {
		t.Fatal("the breaker must stay CLOSED: a throttle is not a fault")
	}
	if out := logs(); !strings.Contains(out, "停止重试交故障转移") {
		t.Fatalf("the pacing ceiling was not announced: %s", out)
	}
	// Exactly maxPacedRetries throttles reached the breaker: the one that tripped the
	// ceiling was refused BEFORE being counted, which is the right order (the ceiling
	// is the loop's own budget, not a fact about the provider).
	if got := s.llmHealth.Paced(3); got != maxPacedRetries {
		t.Fatalf("Paced=%d, want %d", got, maxPacedRetries)
	}
}

// The same call, but the endpoint fails for real: the breaker must still open, so
// the pacing ceiling cannot mask a provider outage.
func TestF260PacingCeilingDoesNotMaskRealFaults(t *testing.T) {
	s := f260Server(t, 2, time.Minute, true, 0)
	sel := taskLLMSelection{profileID: 3, task: &Task{ID: "14"}}
	s.noteAttemptFailure(sel, productionThrottle())
	s.noteAttemptFailure(sel, productionThrottle())
	if s.llmHealth.IsOpen(3) {
		t.Fatal("setup: throttles must not open the breaker")
	}
	s.noteAttemptFailure(sel, errors.New("openai-responses: status 502: boom"))
	if !s.noteAttemptFailure(sel, errors.New("openai-responses: status 502: boom")) {
		t.Fatal("two real faults after a burst of throttles must still trip the breaker")
	}
	if !s.llmHealth.IsOpen(3) {
		t.Fatal("the breaker must be open: a 502 is a fault regardless of earlier throttles")
	}
}
