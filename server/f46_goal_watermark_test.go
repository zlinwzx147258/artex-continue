package server

import (
	"testing"
	"time"
)

// TestSetGoalWatermarkWritesBothHalves pins the success case of the atomic write:
// the met time and the id are one tuple (MetGoalsSince compares `(updated_at,id) >
// ($1,$2)`), so an advance that lands only one of them is not a valid watermark at
// all. The failure case — what happens when the write does not land — is covered
// by the test below, because that is where a half watermark used to come from.
func TestSetGoalWatermarkWritesBothHalves(t *testing.T) {
	m, err := NewManager(t.TempDir(), "")
	if err != nil {
		f169DBUnavailable(t, err)
	}
	t.Cleanup(func() { _ = m.Close() })
	sc := &Scheduler{pg: m.pg}

	at := time.Date(2026, 11, 13, 12, 30, 45, 123456789, time.UTC)
	sc.setGoalWatermark(at, 42)

	gotAt, gotID := sc.goalWatermark()
	if !gotAt.Equal(at) {
		t.Fatalf("met time = %v, want %v", gotAt, at)
	}
	if gotID != 42 {
		t.Fatalf("goal id = %d, want 42", gotID)
	}

	// The zero time is written as an empty string, never as epoch: epoch is a valid
	// met time in theory, so it would be read back as a real timestamp.
	sc.setGoalWatermark(time.Time{}, 0)
	gotAt, gotID = sc.goalWatermark()
	if !gotAt.IsZero() || gotID != 0 {
		t.Fatalf("zero watermark read back as (%v,%d), want the zero tuple", gotAt, gotID)
	}
}

// TestSetGoalWatermarkFailureLeavesNoHalfState is the regression for the hazard
// this fix closes. The old implementation issued two SetSchedState calls, i.e. two
// implicit transactions, and discarded both errors with `_ =`. An error after the
// first call therefore left the met time advanced while the id still named the
// previously fired goal — a half watermark. MetGoalsSince filters on the tuple, so
// that state silently re-selects goals that were already fired (duplicate trigger)
// or skips ones it never saw, depending on which half survived.
//
// A statement-level failure is injected with a trigger, which is what a dead pool
// or a lock timeout looks like from the caller's side: the write does not land.
// The assertion is that BOTH halves keep their previous values — the pair moves
// together or not at all.
func TestSetGoalWatermarkFailureLeavesNoHalfState(t *testing.T) {
	m, err := NewManager(t.TempDir(), "")
	if err != nil {
		f169DBUnavailable(t, err)
	}
	t.Cleanup(func() { _ = m.Close() })
	sc := &Scheduler{pg: m.pg}

	// A previous, fully valid watermark.
	oldAt := time.Date(2026, 11, 13, 1, 0, 0, 0, time.UTC)
	sc.setGoalWatermark(oldAt, 3)

	const fn = "f46_goal_watermark_fail"
	const trg = "f46_goal_watermark_fail_trg"
	if _, err := m.pg.Exec(`CREATE OR REPLACE FUNCTION ` + fn + `() RETURNS trigger LANGUAGE plpgsql AS $$ BEGIN RAISE EXCEPTION 'f46 injected failure'; END $$`); err != nil {
		t.Fatal(err)
	}
	// Scoped to the two goal keys: an injected failure on every scheduler_state row
	// would also break the watermark writes the manager's own startup makes.
	goalKeys := "'" + schedKeyLastGoalMet + "','" + schedKeyLastGoalID + "'"
	createTrigger := "CREATE TRIGGER " + trg + " BEFORE INSERT OR UPDATE ON scheduler_state FOR EACH ROW WHEN (NEW.key IN (" + goalKeys + ")) EXECUTE FUNCTION " + fn + "()"
	if _, err := m.pg.Exec(createTrigger); err != nil {
		t.Fatal(err)
	}
	// Dropped before reading the watermark back, so the read below cannot itself be
	// blocked by the injected failure.
	drop := func() { _, _ = m.pg.Exec(`DROP TRIGGER IF EXISTS ` + trg + ` ON scheduler_state`) }
	t.Cleanup(func() {
		drop()
		_, _ = m.pg.Exec(`DROP FUNCTION IF EXISTS ` + fn + `() CASCADE`)
	})

	// The advance that must not half-land.
	sc.setGoalWatermark(oldAt.Add(5*time.Minute), 99)
	drop()

	gotAt, gotID := sc.goalWatermark()
	if !gotAt.Equal(oldAt) {
		t.Fatalf("失败写入后 met time = %v，期望仍是旧值 %v（水位被推进了一半）", gotAt, oldAt)
	}
	if gotID != 3 {
		t.Fatalf("失败写入后 goal id = %d，期望仍是旧值 3（水位被推进了一半）", gotID)
	}

	// And the retry still works once the failure is gone: a lost advance is a retry,
	// not a permanently stuck watermark.
	newAt := oldAt.Add(5 * time.Minute)
	sc.setGoalWatermark(newAt, 99)
	gotAt, gotID = sc.goalWatermark()
	if !gotAt.Equal(newAt) || gotID != 99 {
		t.Fatalf("恢复后水位 = (%v,%d)，期望 (%v,99)", gotAt, gotID, newAt)
	}
}
