package db

// F226 / R224 — a quota-exhausted chain entry must come back by itself.
//
// The defect: markTaskLLMProfileQuotaExhausted is the ONLY writer of
// status='quota_exhausted' and it only ever SETS it. Every test below therefore
// starts from the real mutation (not from a hand-written INSERT), so a change that
// broke the marker would break these tests too.

import (
	"fmt"
	"testing"
	"time"
)

// f226Fixture creates a task with the given ordered chain, exhausts EVERY member
// through the production mutation (so the cursor reaches the real end-of-chain
// marker the same way production task 12 did), and rewinds all of those rows'
// exhausted_at by age.
func f226Fixture(t *testing.T, d *DB, age time.Duration, members int) (*Task, []int64) {
	t.Helper()
	suffix := time.Now().UnixNano()
	ids := make([]int64, 0, members)
	for i := 0; i < members; i++ {
		id, err := d.SaveProfile(&LLMProfile{
			Name:   fmt.Sprintf("f226-chain-%d-%d", suffix, i),
			Format: "openai", Model: "m", APIKey: "sk-test-f226",
		})
		if err != nil {
			t.Fatalf("save profile %d: %v", i, err)
		}
		ids = append(ids, id)
	}
	task, err := d.CreateTaskWithOptions("f226 quota ttl", "verify automatic recovery", TaskCreateOptions{LLMProfileIDs: ids})
	if err != nil {
		t.Fatalf("create task: %v", err)
	}
	t.Cleanup(func() {
		_ = d.DeleteTask(task.ID)
		for _, id := range ids {
			_ = d.DeleteProfile(id)
		}
	})
	// Position order matters: each call marks the CURRENT member, advances the
	// cursor, so the last call leaves the persisted NULL end-of-chain marker.
	for _, id := range ids {
		if _, err := d.MarkTaskLLMProfileQuotaExhausted(task.ID, id, "402 insufficient_quota (f226)"); err != nil {
			t.Fatalf("mark exhausted %d: %v", id, err)
		}
	}
	if _, err := d.Exec(`UPDATE task_llm_profiles SET exhausted_at = now() - make_interval(secs => $2::double precision)
WHERE task_id=$1`, task.ID, age.Seconds()); err != nil {
		t.Fatalf("rewind exhausted_at: %v", err)
	}
	return task, ids
}

// f226Entry reads the persisted status/exhausted_at of one chain row.
func f226Entry(t *testing.T, d *DB, taskID, profileID int64) (string, bool) {
	t.Helper()
	var (
		status string
		hasTS  bool
	)
	if err := d.QueryRow(`SELECT status, exhausted_at IS NOT NULL FROM task_llm_profiles
WHERE task_id=$1 AND profile_id=$2`, taskID, profileID).Scan(&status, &hasTS); err != nil {
		t.Fatalf("read chain row: %v", err)
	}
	return status, hasTS
}

// f226Cursor reads the persisted task cursor.
func f226Cursor(t *testing.T, d *DB, taskID int64) *int64 {
	t.Helper()
	var active *int64
	if err := d.QueryRow(`SELECT active_llm_profile_id FROM tasks WHERE id=$1`, taskID).Scan(&active); err != nil {
		t.Fatalf("read cursor: %v", err)
	}
	return active
}

// RED (today's behaviour, still the behaviour when the knob is off): an entry
// exhausted 19 hours ago stays exhausted and the cursor stays NULL forever.
func TestF226DisabledKeepsExhaustedEntryParked(t *testing.T) {
	d, err := Open(testDSN(t))
	if err != nil {
		f178DBUnavailable(t, err)
	}
	t.Cleanup(func() { d.Close() })

	task, ids := f226Fixture(t, d, 19*time.Hour, 1)
	last := ids[0]

	// ttl<=0 is the documented "off" switch, i.e. the pre-F226 behaviour.
	resets, err := d.ResetExpiredTaskLLMProfileQuota(0)
	if err != nil {
		t.Fatalf("reset with ttl=0: %v", err)
	}
	if len(resets) != 0 {
		t.Fatalf("ttl=0 must be a no-op, got %d resets", len(resets))
	}
	if status, _ := f226Entry(t, d, task.ID, last); status != "quota_exhausted" {
		t.Fatalf("ttl=0 changed the status to %q, want quota_exhausted (R224's defect)", status)
	}
	if cur := f226Cursor(t, d, task.ID); cur != nil {
		t.Fatalf("ttl=0 restored the cursor to %v", *cur)
	}
}

// GREEN: the same row, one hour of TTL, comes back to ready and — for the
// single-member chain, production's shape — the cursor is restored so the task
// runs on its OWN profile again instead of borrowing a pool member forever.
func TestF226ExpiredEntryReturnsToReadyAndRestoresCursor(t *testing.T) {
	d, err := Open(testDSN(t))
	if err != nil {
		f178DBUnavailable(t, err)
	}
	t.Cleanup(func() { d.Close() })

	task, ids := f226Fixture(t, d, 19*time.Hour, 1)
	last := ids[0]
	if len(ids) != 1 {
		t.Fatalf("fixture chain length=%d, want 1", len(ids))
	}

	resets, err := d.ResetExpiredTaskLLMProfileQuota(time.Hour)
	if err != nil {
		t.Fatalf("reset: %v", err)
	}
	var mine *TaskLLMQuotaReset
	for i := range resets {
		if resets[i].TaskID == task.ID && resets[i].ProfileID == last {
			mine = &resets[i]
		}
	}
	if mine == nil {
		t.Fatalf("sweep did not report task %d/profile %d: %+v", task.ID, last, resets)
	}
	if !mine.CursorRestored {
		t.Fatalf("single-member chain should have its cursor restored: %+v", *mine)
	}
	if mine.ExhaustedAt.IsZero() || time.Since(mine.ExhaustedAt) < 18*time.Hour {
		t.Fatalf("reported exhausted_at=%v, want the rewound ~19h-old timestamp", mine.ExhaustedAt)
	}
	if mine.Reason == "" {
		t.Fatal("reported reason is empty — the log line would not be able to name the last error")
	}

	status, hasTS := f226Entry(t, d, task.ID, last)
	if status != "ready" {
		t.Fatalf("status=%q, want ready", status)
	}
	if hasTS {
		t.Fatal("exhausted_at must be cleared, otherwise the next failure's TTL starts from the old stamp")
	}
	cur := f226Cursor(t, d, task.ID)
	if cur == nil || *cur != last {
		t.Fatalf("cursor=%v, want restored to %d", cur, last)
	}

	// The mutation must not break the schema's own bookkeeping: the row is still
	// the only member of the chain, at its original position.
	var members int
	if err := d.QueryRow(`SELECT count(*) FROM task_llm_profiles WHERE task_id=$1`, task.ID).Scan(&members); err != nil {
		t.Fatal(err)
	}
	if members != 1 {
		t.Fatalf("sweep changed the chain shape: %d members, want 1", members)
	}

	// A second sweep is a no-op: nothing is left exhausted.
	if again, err := d.ResetExpiredTaskLLMProfileQuota(time.Hour); err != nil {
		t.Fatalf("second reset: %v", err)
	} else {
		for _, entry := range again {
			if entry.TaskID == task.ID {
				t.Fatalf("second sweep re-reported an already-ready entry: %+v", entry)
			}
		}
	}
}

// Guard: an entry exhausted FIVE MINUTES ago is not expired and must stay parked
// — recovering it early would just re-mark it on the next call.
func TestF226FreshExhaustionStaysParked(t *testing.T) {
	d, err := Open(testDSN(t))
	if err != nil {
		f178DBUnavailable(t, err)
	}
	t.Cleanup(func() { d.Close() })

	task, ids := f226Fixture(t, d, 5*time.Minute, 1)
	last := ids[0]

	if resets, err := d.ResetExpiredTaskLLMProfileQuota(time.Hour); err != nil {
		t.Fatalf("reset: %v", err)
	} else {
		for _, entry := range resets {
			if entry.TaskID == task.ID {
				t.Fatalf("a 5-minute-old exhaustion was recovered under a 1h TTL: %+v", entry)
			}
		}
	}
	if status, hasTS := f226Entry(t, d, task.ID, last); status != "quota_exhausted" || !hasTS {
		t.Fatalf("fresh entry = (%q, ts=%v), want (quota_exhausted, true)", status, hasTS)
	}
	if cur := f226Cursor(t, d, task.ID); cur != nil {
		t.Fatalf("fresh entry's cursor was restored to %v", *cur)
	}
}

// A multi-member chain keeps the documented end-of-chain marker: the expired row
// returns to ready, but the cursor is NOT re-pointed at an earlier member. The
// user may have selected a profile mid-chain on purpose (hydrateTaskContext), so
// guessing here would silently run the task on a profile they skipped.
func TestF226MultiMemberChainKeepsCursorMarker(t *testing.T) {
	d, err := Open(testDSN(t))
	if err != nil {
		f178DBUnavailable(t, err)
	}
	t.Cleanup(func() { d.Close() })

	task, ids := f226Fixture(t, d, 19*time.Hour, 2)
	last := ids[len(ids)-1]

	resets, err := d.ResetExpiredTaskLLMProfileQuota(time.Hour)
	if err != nil {
		t.Fatalf("reset: %v", err)
	}
	var found bool
	for _, entry := range resets {
		if entry.TaskID == task.ID && entry.ProfileID == last {
			found = true
			if entry.CursorRestored {
				t.Fatalf("a multi-member chain must keep its cursor marker: %+v", entry)
			}
		}
	}
	if !found {
		t.Fatalf("sweep did not report the expired member of task %d", task.ID)
	}
	// Every expired row goes back to ready (that is the actual defect).
	for _, id := range ids {
		status, hasTS := f226Entry(t, d, task.ID, id)
		if status != "ready" || hasTS {
			t.Fatalf("member %d = (%q, ts=%v), want (ready, false)", id, status, hasTS)
		}
	}
	if cur := f226Cursor(t, d, task.ID); cur != nil {
		t.Fatalf("multi-member cursor=%v, want NULL (end-of-chain marker preserved)", *cur)
	}
}
