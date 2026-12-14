package llmpool

// F260 · the stable window (R327 defect 2).
//
// RED before: Pass deleted the state row, so Trips went back to 0 and every future
// trip started the ladder at its first rung. R327 measured the consequence in
// production: 61/61 trips cooled exactly 1m0s — not one ever reached 5m or 30m —
// so a provider that kept being throttled oscillated every 1–3 minutes forever
// instead of backing off 1m → 5m → 30m.
//
// GREEN after: a success keeps the rung until the profile has been trip-free for
// the stable window. Both halves are asserted here: the ladder must escalate, and
// it must not escalate forever (an unbounded Trips is the mirror-image defect).
//
// The tests age breaker state with Restore rather than sleeping out a real 1m/5m
// rung: Restore is the existing startup path (server/llmpool.go uses it for exactly
// this "window already expired, keep the rung" shape), so ageing a state with it is
// the same transition the process performs after a restart, not a test-only shortcut.

import (
	"testing"
	"time"
)

// agedState returns a copy of the profile's current state whose cooling window is
// already past — i.e. the half-open shape.
func agedState(reg *Registry, id int64) State {
	st := reg.Get(id)
	st.OpenUntil = time.Now().Add(-time.Second)
	return st
}

// GREEN (R327 ③): with a stable window in force, a success between trips does NOT
// reset the ladder, so the rungs go 1m → 5m → 30m. RED before this fix: the first
// success dropped the row, Trips went to 0, and every cooldown stayed 1m0s.
func TestF260StableWindowKeepsLadderAcrossSuccesses(t *testing.T) {
	reg := NewRegistry(nil, nil)
	reg.SetPolicy(1, 0) // 1 failure trips; cooldown 0 = keep the built-in ladder
	reg.SetStableWindow(time.Hour)

	want := []time.Duration{time.Minute, 5 * time.Minute, 30 * time.Minute}
	for i, w := range want {
		if !reg.Trip(1, "status 502", false) {
			t.Fatalf("trip #%d did not open the breaker (threshold is 1)", i+1)
		}
		st := reg.Get(1)
		if got := st.OpenUntil.Sub(st.LastAt).Round(time.Second); got != w {
			t.Fatalf("cooldown #%d = %v, want %v (ladder 1m→5m→30m)", i+1, got, w)
		}
		if st.Trips != i+1 {
			t.Fatalf("Trips=%d after trip #%d, want %d", st.Trips, i+1, i+1)
		}
		// The half-open probe SUCCEEDS — the profile is working, but only just. Under
		// the old rule this is exactly the event that threw the rung away.
		reg.Pass(1)
		if n := len(reg.Snapshot()); n != 1 {
			t.Fatalf("the success after trip #%d dropped the state row: the ladder rung "+
				"was forgotten, which is the R327 defect", i+1)
		}
		if got := reg.Get(1).Trips; got != i+1 {
			t.Fatalf("Trips=%d after a success inside the stable window, want %d", got, i+1)
		}
		// Age the window so the next failure is a fresh closed→open transition.
		reg.Restore(1, agedState(reg, 1))
	}
}

// 🟢 RED-equivalent guard: with the window OFF (the default), the R327 defect still
// reproduces exactly — every trip cools 1m0s and the row is dropped on success.
// This is the rollback switch, and it must be byte-for-byte the pre-F260 shape.
func TestF260NoStableWindowReproducesR327Defect(t *testing.T) {
	reg := NewRegistry(nil, nil)
	reg.SetPolicy(1, 0)
	reg.SetStableWindow(0) // explicit off = the default

	for i := 0; i < 4; i++ {
		if !reg.Trip(1, "status 429", false) {
			t.Fatalf("trip #%d did not open", i+1)
		}
		st := reg.Get(1)
		if d := st.OpenUntil.Sub(st.LastAt).Round(time.Second); d != time.Minute {
			t.Fatalf("trip #%d cooldown=%v, want 1m (the R327 defect shape)", i+1, d)
		}
		reg.Pass(1)
		if n := len(reg.Snapshot()); n != 0 {
			t.Fatalf("Pass did not drop the row with the window off (rows=%d)", n)
		}
	}
}

// ④ The window must decay, not accumulate forever: a profile that has been trip-free
// for longer than the window forgets its rung on the next success, and the ladder
// starts over at 1m. Decay is lazy — evaluated on Pass — so it costs no timer and
// no goroutine.
func TestF260StableWindowDecaysTheLadder(t *testing.T) {
	reg := NewRegistry(nil, nil)
	reg.SetPolicy(1, 0)
	reg.SetStableWindow(10 * time.Millisecond)

	reg.Trip(1, "status 502", false) // rung 1
	reg.Pass(1)                      // inside the window → keep the rung
	if n := len(reg.Snapshot()); n != 1 {
		t.Fatalf("a success inside the window forgot the rung (rows=%d)", n)
	}
	time.Sleep(15 * time.Millisecond) // now trip-free for longer than the window
	reg.Pass(1)                       // → forget
	if n := len(reg.Snapshot()); n != 0 {
		t.Fatalf("stable window expired but the rung survived (rows=%d)", n)
	}
	if !reg.Trip(1, "status 502", false) {
		t.Fatal("setup: should trip again")
	}
	st := reg.Get(1)
	if st.Trips != 1 {
		t.Fatalf("Trips=%d after a decayed ladder, want 1 (back to the first rung)", st.Trips)
	}
	if d := st.OpenUntil.Sub(st.LastAt).Round(time.Second); d != time.Minute {
		t.Fatalf("cooldown=%v after decay, want 1m again", d)
	}
}

// A profile that keeps failing must not wash its rung away by occasionally
// succeeding: the window is measured from the LATEST evidence, so each success only
// restarts the clock. Otherwise a flapping provider would oscillate at rung 1
// forever — the very production shape being fixed.
func TestF260StableWindowCannotBeWashedAwayByFlapping(t *testing.T) {
	reg := NewRegistry(nil, nil)
	reg.SetPolicy(1, 0)
	reg.SetStableWindow(40 * time.Millisecond)

	reg.Trip(1, "status 429", false) // rung 1
	time.Sleep(15 * time.Millisecond)
	reg.Pass(1) // success #1 at t=15ms, clock → 15ms
	time.Sleep(15 * time.Millisecond)
	reg.Pass(1) // success #2 at t=30ms: 30-15 < 40ms → still keeps the rung
	if got := reg.Get(1).Trips; got != 1 {
		t.Fatalf("Trips=%d, want 1 (a success 15ms into a 40ms window must not forget)", got)
	}
	// The next real failure therefore climbs to rung 2 rather than restarting.
	reg.Restore(1, agedState(reg, 1))
	if !reg.Trip(1, "status 429", false) {
		t.Fatal("should open")
	}
	if got := reg.Get(1).Trips; got != 2 {
		t.Fatalf("Trips=%d after flapping, want 2 (the ladder must keep climbing)", got)
	}
}

// TripProbe must stamp the trip clock too, otherwise a failed half-open probe would
// look infinitely old and lose the rung it just earned on the next success.
func TestF260TripProbeStampsLadderClock(t *testing.T) {
	reg := NewRegistry(nil, nil)
	reg.SetPolicy(1, 0)
	reg.SetStableWindow(time.Hour)

	reg.TripProbe(1, "status 502") // opens, Trips=1
	if st := reg.Get(1); st.LastTrippedAt.IsZero() {
		t.Fatal("TripProbe did not stamp LastTrippedAt; the stable window cannot measure from the trip")
	}
	reg.Pass(1)
	if st := reg.Get(1); st.Trips != 1 {
		t.Fatalf("Trips=%d after a probe success inside the window, want 1", st.Trips)
	}
}

// The pacing counter is the counterfactual an operator needs, and Pace must not
// touch any breaker field — a throttle is not a fault.
func TestF260PaceDoesNotMoveTheBreaker(t *testing.T) {
	reg := NewRegistry(nil, nil)
	reg.SetPolicy(3, 0)
	for i := 0; i < 10; i++ {
		reg.Pace(1, "gateway_concurrency_limit: please retry later")
	}
	if reg.IsOpen(1) {
		t.Fatal("pacing opened the breaker; a throttle must never cool a provider down")
	}
	if st := reg.Get(1); st.Fails != 0 || st.Trips != 0 {
		t.Fatalf("pacing moved breaker counters: %+v", st)
	}
	if got := reg.Paced(1); got != 10 {
		t.Fatalf("Paced=%d, want 10", got)
	}
	// And it is still a normal profile: three real failures trip it.
	for i := 0; i < 3; i++ {
		reg.Trip(1, "status 502", false)
	}
	if !reg.IsOpen(1) {
		t.Fatal("real failures after a burst of throttles failed to trip the breaker")
	}
}
