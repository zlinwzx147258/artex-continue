package stall

import (
	"strings"
	"testing"
	"time"
)

// TestF403ObserveGeneralNoFalseSilenceAlerts verifies that General Mode tasks
// accumulate completed/done counts and emit cadence info lines without ever
// raising vulnerability-silence WARN/ALERT lines when findings == 0.
func TestF403ObserveGeneralNoFalseSilenceAlerts(t *testing.T) {
	now := time.Date(2026, 12, 14, 0, 0, 0, 0, time.UTC)
	var logs []string
	g := New(10, func(format string, args ...any) {
		logs = append(logs, format)
	})
	g.now = func() time.Time { return now }
	g.baseline = func(string) Baseline {
		return Baseline{
			Scope:    "test",
			Measured: true,
			GapP90:   time.Hour,
			GapMax:   2 * time.Hour,
			Gaps:     10,
		}
	}

	// Simulate 30 completed intents across 30 hours with 0 findings and periodic
	// deliverable/fact progress writes. Even well beyond GapMax (2h), ObserveGeneral
	// must NEVER emit [stall][WARN] or [stall][ALERT].
	for i := 1; i <= 30; i++ {
		now = now.Add(time.Hour)
		state := "done"
		if i%5 == 0 {
			state = "exhausted"
		}
		writes := 0
		if i == 15 {
			writes = 2
		}
		g.ObserveGeneral("42", state, writes)
	}

	snap := g.TaskSnapshot("42")
	if snap.Completed != 30 || snap.Done != 24 || snap.Findings != 0 {
		t.Fatalf("unexpected general task snapshot: %+v", snap)
	}
	// Progress write at i=15 reset silentSince, so silence after i=30 is 15h.
	if got := g.TaskSilence("42"); got != 15*time.Hour {
		t.Fatalf("TaskSilence = %v, want 15h", got)
	}

	if len(logs) != 2 { // i=20 and i=30 (minSample=20, everyN=10)
		t.Fatalf("expected 2 cadence INFO logs, got %d: %v", len(logs), logs)
	}
	for _, line := range logs {
		if strings.Contains(line, "[WARN]") || strings.Contains(line, "[ALERT]") {
			t.Fatalf("ObserveGeneral must never emit WARN/ALERT silence lines, got %q", line)
		}
	}

	// Nil gate must remain a safe no-op.
	var nilGate *Gate
	nilGate.ObserveGeneral("42", "done", 1)
}

// TestF403ObserveSecurityUnchanged verifies Security Mode Observe still alerts
// past GapMax when findings == 0, unaffected by ObserveGeneral additions.
func TestF403ObserveSecurityUnchanged(t *testing.T) {
	now := time.Date(2026, 12, 14, 0, 0, 0, 0, time.UTC)
	var logs []string
	g := New(10, func(format string, args ...any) {
		logs = append(logs, format)
	})
	g.now = func() time.Time { return now }
	g.baseline = func(string) Baseline {
		return Baseline{
			Scope:    "test",
			Measured: true,
			GapP90:   time.Hour,
			GapMax:   2 * time.Hour,
			Gaps:     10,
		}
	}

	for i := 1; i <= minSample; i++ {
		now = now.Add(30 * time.Minute)
		g.Observe("99", "done", 0)
	}
	sawAlert := false
	for _, line := range logs {
		if strings.Contains(line, "[ALERT]") {
			sawAlert = true
		}
	}
	if !sawAlert {
		t.Fatalf("expected Security Mode Observe to still emit [ALERT], got logs=%v", logs)
	}
}
