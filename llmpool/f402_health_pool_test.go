package llmpool

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"testing"
	"time"

	"github.com/Autumn-27/norma/llm"
)

// AX-03: With ARTEX_LLM_CIRCUIT_STABLE > 0, Pass must immediately clear
// OpenUntil both in memory and in the persisted State snapshot so an open
// breaker never stays stuck open after a successful probe.
func TestF402AX03PassClearsOpenUntilWithStableWindow(t *testing.T) {
	var mu sync.Mutex
	var persisted []State
	reg := NewRegistry(func(_ int64, st State) {
		mu.Lock()
		persisted = append(persisted, st)
		mu.Unlock()
	}, nil)
	reg.SetPolicy(3, 0)
	reg.SetStableWindow(10 * time.Minute)

	if !reg.Trip(1, "status 502", true) {
		t.Fatal("setup: hard trip must open breaker")
	}
	if !reg.IsOpen(1) {
		t.Fatal("setup: breaker should be open")
	}

	reg.Pass(1)
	if reg.IsOpen(1) {
		t.Fatal("Pass did not close open breaker when stable window is active")
	}
	st := reg.Get(1)
	if !st.OpenUntil.IsZero() {
		t.Fatalf("OpenUntil=%v after Pass, want zero", st.OpenUntil)
	}
	if st.Trips != 1 {
		t.Fatalf("Trips=%d after Pass inside stable window, want 1", st.Trips)
	}
	if st.Fails != 0 {
		t.Fatalf("Fails=%d after Pass, want 0", st.Fails)
	}

	mu.Lock()
	defer mu.Unlock()
	if len(persisted) < 2 {
		t.Fatalf("persisted=%d writes, want at least 2 (trip + recovery pass)", len(persisted))
	}
	last := persisted[len(persisted)-1]
	if !last.OpenUntil.IsZero() {
		t.Fatalf("persisted OpenUntil=%v after Pass, want zero (PG must not stay stuck open)", last.OpenUntil)
	}
	if last.Trips != 1 {
		t.Fatalf("persisted Trips=%d, want 1", last.Trips)
	}
}

// AX-01: With ARTEX_LLM_CIRCUIT_STABLE > 0, a recovered CLOSED profile that
// still retains Trips > 0 must require softTripAfter consecutive failures in
// TripProbe (not 1 isolated transient failure), while a genuinely HALF-OPEN
// expired breaker (!OpenUntil.IsZero()) still re-opens on 1 failed probe.
func TestF402AX01TripProbeRequiresSoftThresholdAfterPassRecovery(t *testing.T) {
	reg := NewRegistry(nil, nil)
	reg.SetPolicy(3, 25*time.Millisecond)
	reg.SetStableWindow(10 * time.Minute)

	// Initial trip via 3 transient failures.
	for i := 0; i < 2; i++ {
		if reg.TripProbe(1, "status 502") {
			t.Fatalf("unexpected trip on failure #%d", i+1)
		}
	}
	if !reg.TripProbe(1, "status 502") {
		t.Fatal("3rd failure must open breaker")
	}
	if got := reg.Get(1).Trips; got != 1 {
		t.Fatalf("Trips=%d, want 1", got)
	}

	// Wait for cooldown to expire (half-open), then succeed -> breaker closes.
	time.Sleep(35 * time.Millisecond)
	reg.Pass(1)
	if reg.IsOpen(1) {
		t.Fatal("breaker must be closed after successful probe")
	}
	if st := reg.Get(1); st.Trips != 1 || !st.OpenUntil.IsZero() {
		t.Fatalf("unexpected state after Pass: %+v", st)
	}

	// One isolated transient error on the recovered closed profile must NOT trip.
	if reg.TripProbe(1, "status 502") {
		t.Fatal("AX-01 regression: single isolated transient failure tripped a recovered closed profile")
	}
	if reg.IsOpen(1) {
		t.Fatal("breaker opened on 1 isolated error after recovery")
	}
	if st := reg.Get(1); st.Fails != 1 || st.Trips != 1 {
		t.Fatalf("after 1 isolated fail: Fails=%d Trips=%d, want 1/1", st.Fails, st.Trips)
	}

	// A healthy call clears the isolated failure streak while keeping Trips=1.
	reg.Pass(1)
	if st := reg.Get(1); st.Fails != 0 || st.Trips != 1 {
		t.Fatalf("after Pass clearing isolated fail: Fails=%d Trips=%d, want 0/1", st.Fails, st.Trips)
	}

	// Three consecutive transient failures must still trip and climb to rung 2.
	for i := 0; i < 2; i++ {
		if reg.TripProbe(1, "status 502") {
			t.Fatalf("recovered closed profile tripped on failure #%d, want 3", i+1)
		}
	}
	if !reg.TripProbe(1, "status 502") {
		t.Fatal("3rd consecutive failure on recovered profile must trip")
	}
	if st := reg.Get(1); !st.Open() || st.Trips != 2 {
		t.Fatalf("after 2nd trip: open=%v Trips=%d, want true/2", st.Open(), st.Trips)
	}

	// Wait for cooldown to expire WITHOUT Pass -> genuinely half-open -> 1 fail re-opens.
	time.Sleep(35 * time.Millisecond)
	if reg.IsOpen(1) {
		t.Fatal("setup: cooldown should have expired")
	}
	if !reg.TripProbe(1, "status 502") {
		t.Fatal("genuinely half-open failed probe must re-open immediately in 1 failure")
	}
	if st := reg.Get(1); !st.Open() || st.Trips != 3 {
		t.Fatalf("after failed half-open probe: open=%v Trips=%d, want true/3", st.Open(), st.Trips)
	}
}

// AX-02: Under continuous healthy traffic (Pass every few ms), the stable window
// must still decay once trip-free uptime reaches `stable`, and steady-state
// healthy Pass calls must NOT trigger PG persist UPSERTs on every call.
func TestF402AX02StableWindowDecaysUnderActiveTrafficWithoutHotPathPersist(t *testing.T) {
	var mu sync.Mutex
	persists, forgets := 0, 0
	reg := NewRegistry(
		func(int64, State) {
			mu.Lock()
			persists++
			mu.Unlock()
		},
		func(int64) {
			mu.Lock()
			forgets++
			mu.Unlock()
		},
	)
	reg.SetPolicy(3, 0)
	reg.SetStableWindow(50 * time.Millisecond)

	// Trip once -> 1 persist.
	if !reg.Trip(1, "status 502", true) {
		t.Fatal("setup: trip failed")
	}
	// First Pass closes the breaker and stamps RecoveredAt -> 2nd persist.
	reg.Pass(1)

	mu.Lock()
	afterRecoveryPersists := persists
	mu.Unlock()
	if afterRecoveryPersists != 2 {
		t.Fatalf("persists after trip + recovery Pass = %d, want 2", afterRecoveryPersists)
	}

	// Simulate an active healthy profile calling Pass every 5ms for up to 150ms.
	// With the old LastSuccess-shifting bug, now-LastSuccess was always 5ms < 50ms
	// so the row NEVER decayed and every call called persist().
	decayed := false
	deadline := time.Now().Add(200 * time.Millisecond)
	for time.Now().Before(deadline) {
		time.Sleep(5 * time.Millisecond)
		reg.Pass(1)
		if len(reg.Snapshot()) == 0 {
			decayed = true
			break
		}
	}
	if !decayed {
		t.Fatal("AX-02 regression: active healthy profile never decayed its ladder rung")
	}

	mu.Lock()
	gotPersists, gotForgets := persists, forgets
	mu.Unlock()
	if gotPersists != afterRecoveryPersists {
		t.Fatalf("steady-state healthy Pass calls wrote to persist %d extra times (total=%d, want %d)",
			gotPersists-afterRecoveryPersists, gotPersists, afterRecoveryPersists)
	}
	if gotForgets != 1 {
		t.Fatalf("forgets=%d, want 1", gotForgets)
	}

	// Cooling down longer than `stable` without a recovery Pass must NOT drop the
	// rung on the very first probe success: the stable window measures healthy
	// uptime after recovery, not dead cooldown time.
	reg.Trip(2, "status 502", true)
	st := reg.Get(2)
	st.LastTrippedAt = time.Now().Add(-time.Hour)
	st.LastAt = st.LastTrippedAt
	st.OpenUntil = time.Now().Add(-time.Minute)
	reg.Restore(2, st)

	reg.Pass(2)
	if got := reg.Get(2).Trips; got != 1 {
		t.Fatalf("first Pass after long cooldown dropped rung immediately (Trips=%d, want 1)", got)
	}
	if reg.IsOpen(2) {
		t.Fatal("first Pass after long cooldown must close breaker")
	}

	// A non-tripped profile (Trips==0, Fails==1) must be dropped cleanly on Pass
	// even when stable > 0 (no zombie clean row).
	reg.Trip(3, "status 502", false)
	if reg.Get(3).Trips != 0 || reg.Get(3).Fails != 1 {
		t.Fatalf("setup: unexpected profile 3 state %+v", reg.Get(3))
	}
	reg.Pass(3)
	if _, exists := reg.Snapshot()[3]; exists {
		t.Fatal("Pass left zombie row for profile with Trips==0")
	}
}

// AX-04: Pool.Complete must NOT call health.Pass on non-failover errors
// (context.Canceled, context.DeadlineExceeded, HTTP 400), matching Pool.Stream.
func TestF402AX04CompleteNonFailoverErrorDoesNotCallPass(t *testing.T) {
	t.Run("preserves failure streak on cancel, deadline, and 400", func(t *testing.T) {
		for _, tc := range []struct {
			name string
			ctx  func() context.Context
			err  error
		}{
			{
				name: "canceled",
				ctx: func() context.Context {
					ctx, cancel := context.WithCancel(context.Background())
					cancel()
					return ctx
				},
				err: context.Canceled,
			},
			{
				name: "deadline_exceeded",
				ctx:  context.Background,
				err:  context.DeadlineExceeded,
			},
			{
				name: "http_400",
				ctx:  context.Background,
				err:  fmt.Errorf("openai: status 400: bad request"),
			},
		} {
			t.Run(tc.name, func(t *testing.T) {
				reg := NewRegistry(nil, nil)
				reg.SetPolicy(3, time.Minute)
				// Seed Fails=2 (one failure away from tripping).
				reg.Trip(1, "status 502", false)
				reg.Trip(1, "status 502", false)
				if got := reg.Get(1).Fails; got != 2 {
					t.Fatalf("setup: Fails=%d, want 2", got)
				}

				a := &fakeProv{name: "a", errs: []error{tc.err}}
				b := okProv("b", "backup")
				p := New([]*Member{member(1, "a", 10, a), member(2, "b", 5, b)}, reg)

				_, _, _, err := p.Complete(tc.ctx(), llm.CompletionRequest{})
				if !errors.Is(err, tc.err) {
					t.Fatalf("err=%v, want %v", err, tc.err)
				}
				if b.calls != 0 {
					t.Fatalf("non-failover error failed over to backup (calls=%d)", b.calls)
				}
				if got := reg.Get(1).Fails; got != 2 {
					t.Fatalf("AX-04 regression: Complete wiped failure streak on %s (Fails=%d, want 2)", tc.name, got)
				}
			})
		}
	})

	t.Run("does not close open breaker probed as last resort on cancel", func(t *testing.T) {
		forgets := 0
		reg := NewRegistry(nil, func(int64) { forgets++ })
		reg.Trip(1, "status 402: no credit", true)
		if !reg.IsOpen(1) {
			t.Fatal("setup: member 1 should be open")
		}

		ctx, cancel := context.WithCancel(context.Background())
		cancel()
		a := &fakeProv{name: "a", errs: []error{context.Canceled}}
		p := New([]*Member{member(1, "a", 10, a)}, reg)

		_, _, _, err := p.Complete(ctx, llm.CompletionRequest{})
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("err=%v, want context.Canceled", err)
		}
		if !reg.IsOpen(1) {
			t.Fatal("AX-04 regression: cancelled Complete closed an open breaker")
		}
		if forgets != 0 {
			t.Fatalf("forgets=%d, want 0 (cancelled probe must not clear PG breaker state)", forgets)
		}
	})
}
