package server

// F226 / R224 — tests for the automatic quota-TTL recovery of a task chain
// (server/task_llm_quota_ttl.go + db.ResetExpiredTaskLLMProfileQuota).
//
// Two layers, deliberately separate:
//
//  1. the knob itself, where every accepted/rejected spelling is pinned;
//  2. the end-to-end interaction with R217, which is the actual requirement: the
//     borrow must STOP being taken once the sweep returns the task to its own
//     profile, and must resume if that profile immediately fails again.

import (
	"context"
	"strconv"
	"testing"
	"time"
)

// ---------------------------------------------------------------------------
// Layer 1: the knob
// ---------------------------------------------------------------------------

func TestTaskChainQuotaTTLEnv(t *testing.T) {
	cases := []struct {
		name string
		raw  string
		want time.Duration
	}{
		{name: "unset keeps the 1h default", raw: "", want: time.Hour},
		{name: "explicit duration wins", raw: "30m", want: 30 * time.Minute},
		{name: "zero disables", raw: "0", want: 0},
		{name: "zero seconds disables", raw: "0s", want: 0},
		{name: "unparsable falls back", raw: "one hour", want: time.Hour},
		{name: "bare number has no unit", raw: "3600", want: time.Hour},
		// Negative is a typo, not a request to disable: 0 is the documented off
		// switch, so a negative value must NOT silently disable the recovery.
		{name: "negative falls back to the default", raw: "-5m", want: time.Hour},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv(taskChainQuotaTTLEnv, tc.raw)
			if got := taskChainQuotaTTL(); got != tc.want {
				t.Fatalf("%s=%q → %v, want %v", taskChainQuotaTTLEnv, tc.raw, got, tc.want)
			}
		})
	}
}

func TestTaskChainQuotaSweepInterval(t *testing.T) {
	cases := []struct {
		ttl  time.Duration
		want time.Duration
	}{
		// ttl/4, clamped into [10s, 1m]: the sweep must observe an expiry within
		// one TTL, but must not turn a day-long TTL into a per-second query.
		{ttl: 24 * time.Hour, want: time.Minute},
		{ttl: time.Hour, want: time.Minute},
		{ttl: 8 * time.Minute, want: time.Minute},
		{ttl: 2 * time.Minute, want: 30 * time.Second},  // ttl/4 inside the band
		{ttl: 20 * time.Second, want: 10 * time.Second}, // floor
	}
	for _, tc := range cases {
		if got := taskChainQuotaSweepInterval(tc.ttl); got != tc.want {
			t.Fatalf("ttl=%v → period=%v, want %v", tc.ttl, got, tc.want)
		}
	}
}

// The loop must ACTUALLY be wired: a recovering function nobody calls would leave
// the defect exactly where R224 found it. This drives startTaskChainQuotaSweeper
// end-to-end with a short sweep period, against a real database, and asserts the
// persisted row comes back without any manual sweep call.
func TestQuotaSweeperLoopRecoversByItself(t *testing.T) {
	withBorrowSwitch(t, true)
	m, err := NewManager(t.TempDir(), "")
	if err != nil {
		f169DBUnavailable(t, err)
	}
	t.Cleanup(func() { m.Close() })

	own := borrowTestProfile(t, m, "f226-loop", 0)
	taskID := borrowTestTask(t, m, own)
	// Age the marker past the TTL used below.
	if _, err := m.pg.Exec(`UPDATE task_llm_profiles SET exhausted_at = now() - interval '19 hours'
WHERE task_id=$1 AND profile_id=$2`, taskID, own); err != nil {
		t.Fatalf("age marker: %v", err)
	}

	prevInterval := taskChainQuotaSweepInterval
	taskChainQuotaSweepInterval = func(time.Duration) time.Duration { return 20 * time.Millisecond }
	t.Cleanup(func() { taskChainQuotaSweepInterval = prevInterval })
	t.Setenv(taskChainQuotaTTLEnv, "1h")

	s := newBorrowTestServer(m)
	s.ctx = t.Context()
	s.startTaskChainQuotaSweeper()

	deadline := time.Now().Add(5 * time.Second)
	for {
		pt, err := m.pg.GetTask(taskID)
		if err != nil {
			t.Fatalf("reread task: %v", err)
		}
		if pt != nil && pt.ActiveLLMProfileID != nil && *pt.ActiveLLMProfileID == own {
			var status string
			if err := m.pg.QueryRow(`SELECT status FROM task_llm_profiles WHERE task_id=$1 AND profile_id=$2`,
				taskID, own).Scan(&status); err != nil {
				t.Fatalf("read status: %v", err)
			}
			if status != "ready" {
				t.Fatalf("cursor restored but status=%q, want ready", status)
			}
			return
		}
		if time.Now().After(deadline) {
			t.Fatal("startTaskChainQuotaSweeper did not recover a 19h-old exhaustion within 5s " +
				"(the loop is not wired, or its tick never fires)")
		}
		time.Sleep(20 * time.Millisecond)
	}
}

// The wiring itself, pinned through the real constructor: New() must start the
// sweeper, otherwise the recovery function exists but nothing ever calls it (the
// defect would survive R224 untouched). The sweep period is pinned short so the
// assertion is observable; the row is aged past the TTL.
func TestNewStartsQuotaSweeper(t *testing.T) {
	withBorrowSwitch(t, true)
	m, err := NewManager(t.TempDir(), "")
	if err != nil {
		f169DBUnavailable(t, err)
	}
	t.Cleanup(func() { m.Close() })

	own := borrowTestProfile(t, m, "f226-wiring", 0)
	taskID := borrowTestTask(t, m, own)
	if _, err := m.pg.Exec(`UPDATE task_llm_profiles SET exhausted_at = now() - interval '19 hours'
WHERE task_id=$1 AND profile_id=$2`, taskID, own); err != nil {
		t.Fatalf("age marker: %v", err)
	}

	prevInterval := taskChainQuotaSweepInterval
	taskChainQuotaSweepInterval = func(time.Duration) time.Duration { return 20 * time.Millisecond }
	t.Cleanup(func() { taskChainQuotaSweepInterval = prevInterval })
	t.Setenv(taskChainQuotaTTLEnv, "1h")

	ctxS, cancelS := context.WithCancel(context.Background())
	td := t.TempDir()
	s := New(ctxS, m, td, td, td)
	quiesceServerOnCleanup(t, s, cancelS)

	deadline := time.Now().Add(5 * time.Second)
	for {
		pt, err := m.pg.GetTask(taskID)
		if err != nil {
			t.Fatalf("reread task: %v", err)
		}
		if pt != nil && pt.ActiveLLMProfileID != nil && *pt.ActiveLLMProfileID == own {
			return
		}
		if time.Now().After(deadline) {
			t.Fatal("New() did not start the quota sweeper: a 19h-old exhaustion is still parked after 5s " +
				"(remove startTaskChainQuotaSweeper from New and this is the only test that notices)")
		}
		time.Sleep(20 * time.Millisecond)
	}
}

// ttl=0 must make the sweep a complete no-op (no query at all: the disabled
// deployment must not pay for a SELECT it cannot act on).
func TestQuotaSweepDisabledIsNoOp(t *testing.T) {
	s := &Server{m: &Manager{}}
	if n := s.resetExpiredTaskChainQuota(0); n != 0 {
		t.Fatalf("ttl=0 sweep returned %d resets", n)
	}
	if n := (*Server)(nil).resetExpiredTaskChainQuota(time.Hour); n != 0 {
		t.Fatalf("nil server sweep returned %d resets", n)
	}
}

// ---------------------------------------------------------------------------
// Layer 2: the requirement — recovery must REPLACE the borrow, not fight it
// ---------------------------------------------------------------------------

// The production shape of task 12: a single-member chain whose only member is
// quota_exhausted 19 hours ago, plus a healthy pool member available to borrow.
//
// RED (the defect): the borrow answers every call forever; the task runs on
// someone else's profile and the configured profile never returns.
// GREEN (F226): after the TTL sweep the cursor points at the task's OWN profile,
// the borrow gate no longer matches, and current() selects that profile again —
// R217's promise ("用户 profile 恢复后立即回到原始行为") is finally kept.
func TestQuotaTTLRecoveryEndsTheBorrow(t *testing.T) {
	// Not parallel: it drives the process-wide borrow switch/candidate cache.
	withBorrowSwitch(t, true)

	m, err := NewManager(t.TempDir(), "")
	if err != nil {
		f169DBUnavailable(t, err)
	}
	t.Cleanup(func() { m.Close() })

	own := borrowTestProfile(t, m, "f226-starved", 0)
	donor := borrowTestProfile(t, m, "f226-donor", 50)
	taskID := borrowTestTask(t, m, own) // creates + marks exhausted 402, cursor NULL
	// Age the marker into "exhausted long ago, quota surely restored by now".
	if _, err := m.pg.Exec(`UPDATE task_llm_profiles SET exhausted_at = now() - interval '19 hours'
WHERE task_id=$1 AND profile_id=$2`, taskID, own); err != nil {
		t.Fatalf("age marker: %v", err)
	}

	s := newBorrowTestServer(m)
	borrowCandidates.mu.Lock()
	borrowCandidates.ids, borrowCandidates.fetched = []int64{own, donor}, time.Now()
	borrowCandidates.mu.Unlock()
	t.Cleanup(func() {
		borrowCandidates.mu.Lock()
		borrowCandidates.ids, borrowCandidates.fetched = nil, time.Time{}
		borrowCandidates.mu.Unlock()
	})

	// --- RED: before the sweep, the borrow is the only thing keeping it alive.
	rt := &taskLLMRuntime{s: s, taskID: strconv.FormatInt(taskID, 10), agentKey: "planner"}
	sel, err := rt.current()
	if err != nil {
		t.Fatalf("with borrowing on, an exhausted single-member chain should resolve: %v", err)
	}
	if !sel.borrowed || sel.profileID != donor {
		t.Fatalf("pre-sweep selection = (borrowed=%v, profile=%d), want the borrowed donor %d",
			sel.borrowed, sel.profileID, donor)
	}

	// --- sweep at the default 1h TTL
	if n := s.resetExpiredTaskChainQuota(time.Hour); n < 1 {
		t.Fatalf("sweep recovered %d entries, want at least the one for task %d", n, taskID)
	}

	// --- GREEN: current() now selects the task's OWN profile, not a borrow.
	sel, err = rt.current()
	if err != nil {
		t.Fatalf("after recovery current() failed: %v", err)
	}
	if sel.borrowed {
		t.Fatalf("after recovery the selection is STILL a borrow (profile %d) — R224's defect", sel.profileID)
	}
	if sel.profileID != own {
		t.Fatalf("after recovery selection profile=%d, want the configured %d", sel.profileID, own)
	}
	pt, err := m.pg.GetTask(taskID)
	if err != nil || pt == nil {
		t.Fatalf("reread task: %v", err)
	}
	if pt.ActiveLLMProfileID == nil || *pt.ActiveLLMProfileID != own {
		t.Fatalf("persisted cursor=%v, want %d", pt.ActiveLLMProfileID, own)
	}

	// --- and the borrow resumes if the recovered profile fails again, because the
	// next failure re-marks the row (this is the "one wasted attempt per TTL"
	// price, and it must not break the borrow that keeps the task running).
	if _, err := m.pg.MarkTaskLLMProfileQuotaExhausted(taskID, own, "402 still insufficient_quota"); err != nil {
		t.Fatalf("re-mark: %v", err)
	}
	if n := s.resetExpiredTaskChainQuota(time.Hour); n != 0 {
		t.Fatalf("a just-re-marked entry was recovered immediately (%d resets) — the TTL is not being reset", n)
	}
	sel, err = rt.current()
	if err != nil {
		t.Fatalf("after re-mark current() failed: %v", err)
	}
	if !sel.borrowed {
		t.Fatalf("after re-mark selection profile=%d is not a borrow; the fallback must still work", sel.profileID)
	}
}

// The sweep must never touch a fresh exhaustion, so a task that just failed does
// not get one free LLM call per sweep tick against a dead upstream.
func TestQuotaSweepLeavesFreshFailuresAlone(t *testing.T) {
	withBorrowSwitch(t, true)
	m, err := NewManager(t.TempDir(), "")
	if err != nil {
		f169DBUnavailable(t, err)
	}
	t.Cleanup(func() { m.Close() })

	own := borrowTestProfile(t, m, "f226-fresh", 0)
	// A donor must exist, otherwise R217's borrow has nothing to fall back to and
	// readiness would legitimately report the task unrunnable.
	donor := borrowTestProfile(t, m, "f226-fresh-donor", 50)
	taskID := borrowTestTask(t, m, own) // exhausted just now
	s := newBorrowTestServer(m)
	borrowCandidates.mu.Lock()
	borrowCandidates.ids, borrowCandidates.fetched = []int64{own, donor}, time.Now()
	borrowCandidates.mu.Unlock()
	t.Cleanup(func() {
		borrowCandidates.mu.Lock()
		borrowCandidates.ids, borrowCandidates.fetched = nil, time.Time{}
		borrowCandidates.mu.Unlock()
	})

	if n := s.resetExpiredTaskChainQuota(time.Hour); n != 0 {
		t.Fatalf("sweep recovered %d fresh entries, want 0", n)
	}
	pt, err := m.pg.GetTask(taskID)
	if err != nil || pt == nil {
		t.Fatalf("reread task: %v", err)
	}
	if pt.ActiveLLMProfileID != nil {
		t.Fatalf("fresh entry's cursor was restored to %v", pt.ActiveLLMProfileID)
	}
	if len(pt.LLMProfileIDs) != 1 || pt.LLMProfileIDs[0] != own {
		t.Fatalf("chain shape changed: %v", pt.LLMProfileIDs)
	}
	var status string
	if err := m.pg.QueryRow(`SELECT status FROM task_llm_profiles WHERE task_id=$1 AND profile_id=$2`,
		taskID, own).Scan(&status); err != nil {
		t.Fatalf("read status: %v", err)
	}
	if status != "quota_exhausted" {
		t.Fatalf("fresh entry status=%q, want quota_exhausted", status)
	}
	// Readiness must still reflect the borrow (R217) rather than claim the task is
	// runnable on its own profile: the sweep has not touched this chain.
	live := &Task{ID: strconv.FormatInt(taskID, 10)}
	live.setLLMState(pt.LLMProfileID, pt.ActiveLLMProfileID, pt.LLMProfileIDs, pt.LLMChainRevision,
		pt.LLMFailoverState, pt.LLMFailoverReason)
	if !s.taskRuntimeAvailable(live, "worker") {
		t.Fatal("readiness lost the borrow fallback for a fresh exhaustion")
	}
}
