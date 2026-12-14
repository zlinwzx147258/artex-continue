package llmpool

// F251/R310 — the half-open re-open rule (Registry.TripProbe).
//
// TripProbe exists so a FAILED half-open probe re-opens the breaker at once
// instead of paying a fresh soft-trip threshold, while a profile with no history
// still needs the ordinary number of consecutive failures to trip.

import (
	"testing"
	"time"
)

func TestF251TripProbeNoHistoryNeedsThreshold(t *testing.T) {
	reg := NewRegistry(nil, nil)
	reg.SetPolicy(3, time.Minute)
	for i := 0; i < 2; i++ {
		if reg.TripProbe(1, "status 502") {
			t.Fatalf("tripped after %d failures with no history, want 3", i+1)
		}
	}
	if !reg.TripProbe(1, "status 502") {
		t.Fatal("the 3rd consecutive failure with no history must trip")
	}
	if !reg.IsOpen(1) {
		t.Fatal("breaker should be open")
	}
}

func TestF251TripProbeReopensFailedProbeImmediately(t *testing.T) {
	reg := NewRegistry(nil, nil)
	reg.SetPolicy(3, 20*time.Millisecond)
	// Bring it to a first trip via the ordinary path.
	for i := 0; i < 3; i++ {
		reg.TripProbe(1, "status 502")
	}
	if !reg.IsOpen(1) {
		t.Fatal("setup: should be open")
	}
	trips1 := reg.Get(1).Trips
	time.Sleep(30 * time.Millisecond) // half-open
	if reg.IsOpen(1) {
		t.Fatal("setup: window should have expired")
	}
	// A single failed probe must re-open it and climb the ladder by one rung.
	if !reg.TripProbe(1, "status 502") {
		t.Fatal("a failed half-open probe must re-open the breaker at once")
	}
	st := reg.Get(1)
	if !st.Open() {
		t.Fatal("breaker must be open again")
	}
	if st.Trips != trips1+1 {
		t.Fatalf("Trips=%d, want %d (one rung up the ladder)", st.Trips, trips1+1)
	}
}

// A parallel in-flight failure during an already-open window must not escalate the
// ladder (the same guard Trip already applies).
func TestF251TripProbeDoesNotEscalateWhileOpen(t *testing.T) {
	reg := NewRegistry(nil, nil)
	reg.SetPolicy(2, time.Minute)
	reg.TripProbe(1, "x")
	reg.TripProbe(1, "x") // opens, Trips=1
	if reg.TripProbe(1, "x") {
		t.Fatal("an in-flight failure during an open window must not report a new trip")
	}
	if got := reg.Get(1).Trips; got != 1 {
		t.Fatalf("Trips=%d, want 1 (no escalation while open)", got)
	}
}
