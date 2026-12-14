package server

// F251/R310 — the breaker gate on the same-provider retry ladder.
//
// These tests cover the seven acceptance scenarios from the task, at the layer
// where the defect actually lived (task_llm.go's ladder + the SDK's attempt loop),
// plus the pure failover planner that decides which profile a cooling call uses.

import (
	"context"
	"errors"
	"iter"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Autumn-27/artex/agent"
	"github.com/Autumn-27/artex/db"
	"github.com/Autumn-27/artex/llmpool"
	"github.com/Autumn-27/norma/llm"
)

// circuitTestServer builds the minimal Server the gate touches: a real registry,
// an enabled gate at threshold `fails` with a short cooldown, and a pre-populated
// provider cache so providerForProfile never needs a database.
func circuitTestServer(fails int, ttl time.Duration) *Server {
	s := &Server{
		llmHealth:     llmpool.NewRegistry(nil, nil),
		provByProfile: map[int64]*provEntry{},
	}
	s.llmHealth.SetPolicy(fails, ttl)
	s.llmCircuit = llmCircuitGate{enabled: true, fails: fails, ttl: ttl}
	return s
}

// circuitTestHooks wires the circuit hookset exactly as streamHooks() does, but on
// a bare server and with a fixed single-member chain.
func circuitTestHooks(s *Server, chain []int64) taskLLMCircuitHooks {
	return taskLLMCircuitHooks{
		note: s.noteAttemptFailure,
		open: func(sel taskLLMSelection) bool { return s.circuitOpen(sel.profileID) },
		pass: s.circuitPass,
		failover: func(sel taskLLMSelection) (taskLLMSelection, bool) {
			// F262/R317: circuitFailover takes the LOOKUP, not its value, so a closed
			// breaker costs no chain read (chainState is a 4-query GetTask).
			return s.circuitFailover(sel, func() taskLLMState { return taskLLMState{ProfileIDs: chain} })
		},
	}
}

// sdk502Provider builds a REAL norma provider over an always-502 server, with the
// production MaxRetries (20 → "attempt N/21"), so the test exercises the actual
// SDK attempt loop and the actual server-side counting together.
func sdk502Provider(t *testing.T, hits *int32) llm.Provider {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		atomic.AddInt32(hits, 1)
		w.WriteHeader(http.StatusBadGateway)
		_, _ = w.Write([]byte(`{"error":{"message":"Upstream service temporarily unavailable"}}`))
	}))
	t.Cleanup(srv.Close)
	p, err := llm.NewProvider(llm.Config{
		Format: llm.FormatOpenAIResponses, BaseURL: srv.URL, APIKey: "k", Model: "m",
		MaxRetries: 20, RetryInterval: time.Millisecond,
	})
	if err != nil {
		t.Fatal(err)
	}
	return llm.WithTimeouts(p, llm.Timeouts{})
}

// ① + ② + the counting semantics: through the FULL stack (server ladder → SDK
// attempt loop → server counter), a 502 storm must cost 3 dials, not 21, before
// the call gives up (there is no substitute here, so it surfaces the error).
func TestF251CircuitStopsAfterThreeAttempts(t *testing.T) {
	var hits int32
	prov := sdk502Provider(t, &hits)
	s := circuitTestServer(3, 50*time.Millisecond)
	s.provByProfile[1] = &provEntry{prov: prov, cfg: agent.Config{}}

	var got taskLLMSelection
	hooks := taskLLMStreamHooks{
		current: func() (taskLLMSelection, error) {
			got = taskLLMSelection{profileID: 1, provider: prov, retry: agent.RetryConfig{StreamAttempts: 20}}
			return got, nil
		},
		exhaust:  func(taskLLMSelection, error) (db.TaskLLMTransition, error) { return db.TaskLLMTransition{}, nil },
		guardKey: taskLLMGuardKey,
		circuit:  circuitTestHooks(s, []int64{1}),
		gateCtx:  func(ctx context.Context, sel taskLLMSelection) context.Context { return s.gateContext(ctx, sel) },
	}
	_, err := collectTaskLLMStream(streamTaskLLM(context.Background(), "14", llm.CompletionRequest{}, hooks))
	if err == nil {
		t.Fatal("an always-502 provider must surface an error")
	}
	if n := atomic.LoadInt32(&hits); n != 3 {
		t.Fatalf("upstream dials=%d, want 3 (R310: threshold 3, not the 21-attempt ladder)", n)
	}
	if !s.llmHealth.IsOpen(1) {
		t.Fatal("the profile must be tripped after the threshold")
	}
}

// ⑥ a SINGLE transient failure must not trip the breaker (avoid friendly fire).
func TestF251SingleFailureDoesNotTrip(t *testing.T) {
	s := circuitTestServer(3, time.Minute)
	sel := taskLLMSelection{profileID: 1}
	if s.noteAttemptFailure(sel, errors.New("openai-responses: status 502: boom")) {
		t.Fatal("one failure tripped the breaker; threshold is 3")
	}
	if s.llmHealth.IsOpen(1) {
		t.Fatal("breaker open after one failure")
	}
	// And it must actually count: 3 in a row DO trip.
	for i := 0; i < 2; i++ {
		s.noteAttemptFailure(sel, errors.New("openai-responses: status 502: boom"))
	}
	if !s.llmHealth.IsOpen(1) {
		t.Fatal("three consecutive failures must trip")
	}
}

// ③ the TTL expires → a half-open probe is allowed (circuitOpen false again).
func TestF251HalfOpenAfterTTL(t *testing.T) {
	s := circuitTestServer(2, 40*time.Millisecond)
	sel := taskLLMSelection{profileID: 7}
	s.noteAttemptFailure(sel, errors.New("status 502"))
	s.noteAttemptFailure(sel, errors.New("status 502"))
	if !s.circuitOpen(7) {
		t.Fatal("breaker should be open right after the threshold")
	}
	time.Sleep(60 * time.Millisecond) // longer than the 40ms cooldown
	if s.circuitOpen(7) {
		t.Fatal("after the TTL the breaker must allow a half-open probe")
	}
}

// ④ a successful probe closes the breaker (streak cleared).
func TestF251ProbeSuccessCloses(t *testing.T) {
	s := circuitTestServer(2, 30*time.Millisecond)
	sel := taskLLMSelection{profileID: 5}
	s.noteAttemptFailure(sel, errors.New("status 502"))
	s.noteAttemptFailure(sel, errors.New("status 502"))
	time.Sleep(45 * time.Millisecond)
	s.circuitPass(sel) // the half-open probe succeeded
	if s.llmHealth.IsOpen(5) {
		t.Fatal("a success must close the breaker")
	}
	if st := s.llmHealth.Get(5); st.Fails != 0 || st.Trips != 0 {
		t.Fatalf("streak not cleared: %+v", st)
	}
}

// ⑤ a probe that fails again re-opens the breaker.
func TestF251ProbeFailureReopens(t *testing.T) {
	s := circuitTestServer(2, 30*time.Millisecond)
	sel := taskLLMSelection{profileID: 5}
	s.noteAttemptFailure(sel, errors.New("status 502"))
	s.noteAttemptFailure(sel, errors.New("status 502"))
	time.Sleep(45 * time.Millisecond) // window expires → half-open
	// The probe fails: because the breaker was open, Trip does not escalate the
	// ladder again but does keep it open for the next window.
	s.noteAttemptFailure(sel, errors.New("status 502"))
	if !s.llmHealth.IsOpen(5) {
		t.Fatal("a failed probe must leave the breaker open")
	}
}

// ② while cooling down, the call is routed to another usable member of the task's
// own chain (multi-member shape) — no DB write, in memory only.
func TestF251FailoverToNextChainMember(t *testing.T) {
	s := circuitTestServer(2, time.Minute)
	// profile 1 is cooling; profile 2 is healthy and its provider is preloaded.
	s.llmHealth.Trip(1, "status 502", false)
	s.llmHealth.Trip(1, "status 502", false)
	if !s.llmHealth.IsOpen(1) {
		t.Fatal("setup: profile 1 should be open")
	}
	prov2 := stubNoopProvider{}
	s.provByProfile[2] = &provEntry{prov: prov2, cfg: agent.Config{}}

	next, ok := s.circuitFailover(taskLLMSelection{profileID: 1}, func() taskLLMState {
		return taskLLMState{ProfileIDs: []int64{1, 2}}
	})
	if !ok {
		t.Fatal("expected failover to the next chain member")
	}
	if next.profileID != 2 || next.borrowed {
		t.Fatalf("got profile=%d borrowed=%v, want 2/false", next.profileID, next.borrowed)
	}
}

// planCircuitFailover is the pure decision; pin every shape the production paths
// rely on, including the R217 single-member borrow (scenario ⑦ shape) and the
// deliberate refusal for an all-dead multi-member chain.
//
// F268/R332 added the two R217 operator gates to the borrow arm, so every case now
// states borrowEnabled/activeID explicitly. The F251 shapes all assume the normal
// borrow conditions (switch on, chain exhausted) and must keep their old answers —
// that is what proves the gate did not break the 1h24m cure.
func TestF251PlanCircuitFailover(t *testing.T) {
	neverOpen := func(int64) bool { return false }
	buildable := func(int64) bool { return true }
	cases := []struct {
		name       string
		base       int64
		chain      []int64
		candidates []int64
		open       func(int64) bool
		enabled    bool
		activeID   *int64
		wantID     int64
		wantBorrow bool
		wantOK     bool
	}{
		{"multi-member: next healthy entry", 1, []int64{1, 2, 3}, nil, neverOpen, true, nil, 2, false, true},
		{"multi-member: skip open entries", 1, []int64{1, 2, 3}, nil, func(id int64) bool { return id == 2 }, true, nil, 3, false, true},
		{"multi-member all dead: hard stop kept", 1, []int64{1, 2}, nil, func(int64) bool { return true }, true, nil, 0, false, false},
		{"single-member: borrow a global candidate", 4, []int64{4}, []int64{4, 3, 1}, neverOpen, true, nil, 3, true, true},
		{"single-member: no candidates → keep hard stop", 4, []int64{4}, nil, neverOpen, true, nil, 0, false, false},
		{"single-member: borrow skips open candidates", 4, []int64{4}, []int64{3, 1}, func(id int64) bool { return id == 3 }, true, nil, 1, true, true},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			id, borrow, ok := planCircuitFailover(c.base, c.chain, c.candidates, c.open, buildable,
				c.enabled, c.activeID)
			if id != c.wantID || borrow != c.wantBorrow || ok != c.wantOK {
				t.Fatalf("got (%d,%v,%v) want (%d,%v,%v)", id, borrow, ok, c.wantID, c.wantBorrow, c.wantOK)
			}
		})
	}
}

// ⑦ the gate must not fire for a selection that is already pool-managed (the pool
// counts those itself) nor for a binding/global selection (profileID 0). This is
// what keeps the F217/F226 borrow and the global path untouched.
func TestF251EligibilityGuards(t *testing.T) {
	s := circuitTestServer(3, time.Minute)
	if s.circuitEligible(taskLLMSelection{profileID: 0}) {
		t.Fatal("binding/global selection (profileID 0) must not be eligible")
	}
	pool := llmpool.New([]*llmpool.Member{
		{ID: 1, Name: "p1", Prov: stubNoopProvider{}},
		{ID: 2, Name: "p2", Prov: stubNoopProvider{}},
	}, nil)
	if s.circuitEligible(taskLLMSelection{profileID: 1, provider: pool}) {
		t.Fatal("a pool-managed provider must not be double-counted by the gate")
	}
	if !s.circuitEligible(taskLLMSelection{profileID: 1, provider: stubNoopProvider{}}) {
		t.Fatal("a plain profile-backed selection must be eligible")
	}
}

// A disabled gate (ARTEX_LLM_CIRCUIT_FAILS=0) is a complete no-op — the rollback.
func TestF251DisabledGateIsNoop(t *testing.T) {
	s := circuitTestServer(3, time.Minute)
	s.llmCircuit = llmCircuitGate{enabled: false}
	sel := taskLLMSelection{profileID: 1}
	for i := 0; i < 10; i++ {
		if s.noteAttemptFailure(sel, errors.New("status 502")) {
			t.Fatal("a disabled gate must never report the breaker open")
		}
	}
	if s.llmHealth.IsOpen(1) {
		t.Fatal("a disabled gate must not trip the breaker")
	}
	if got := s.gateContext(context.Background(), sel); got == nil {
		t.Fatal("gateContext must never return nil")
	}
}

// stubNoopProvider is a do-nothing llm.Provider for cache/preload tests.
type stubNoopProvider struct{}

func (stubNoopProvider) Stream(context.Context, llm.CompletionRequest) iter.Seq2[llm.StreamEvent, error] {
	return func(func(llm.StreamEvent, error) bool) {}
}
func (stubNoopProvider) Complete(context.Context, llm.CompletionRequest) (llm.Message, string, llm.Usage, error) {
	return llm.Message{}, "", llm.Usage{}, nil
}
