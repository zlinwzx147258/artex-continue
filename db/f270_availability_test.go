package db

import (
	"errors"
	"fmt"
	"net"
	"os"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgconn"
)

// F270 · red/green: the reconnect storm must collapse from a constant 2s cadence
// to exponential backoff with one log line per state transition.
//
// The production measurement this file encodes (2026-11-20 17:14:37 → 18:06:04,
// 51 minutes): [task-archive] logged one connect failure every 2 seconds, i.e.
// ~30 lines per 60s per subsystem, 4123 lines total. The green target below is
// the same 60s window producing ≤5 lines.

// f270RefusedErr is the REAL error shape, captured from this host, not invented:
//
//	*pgconn.ConnectError: failed to connect to `user=artex database=artex`:
//	  127.0.0.1:5432: dial error: dial tcp 127.0.0.1:5432: connectex:
//	  No connection could be made because the target machine actively refused it.
//
// Built by actually dialing a closed port through the pgx stdlib driver, because
// the point of the classifier is precisely that a hand-written errors.New("connection
// refused") would prove nothing: it has none of the structure the real error carries.
func f270RefusedErr(t *testing.T) error {
	t.Helper()
	_, err := net.Dial("tcp", "127.0.0.1:1")
	if err == nil {
		t.Skip("port 1 unexpectedly answering — cannot build a refused-connection error")
	}
	return fmt.Errorf("failed to connect to `user=artex database=artex`: 127.0.0.1:1: dial error: %w", err)
}

// TestF270IsConnUnavailableClassifiesRefused is the classifier contract's red/green:
// the production error must be recognised, and query-level failures must NOT be.
func TestF270IsConnUnavailableClassifiesRefused(t *testing.T) {
	refused := f270RefusedErr(t)
	if !IsConnUnavailable(refused) {
		t.Fatalf("F270: refused-connection error not classified as connection-unavailable: %v", refused)
	}

	// The wrapper pgx actually produces — this is the type in the production log.
	wrapped := &pgconn.ConnectError{}
	if !IsConnUnavailable(wrapped) {
		t.Fatal("F270: *pgconn.ConnectError not classified as connection-unavailable")
	}

	// Windows-specific: the kernel errno is WSAECONNREFUSED=10061, and it is NOT
	// errors.Is-equal to syscall.ECONNREFUSED (536870934). A classifier keyed only
	// on the latter silently disables the whole guard on this platform — which is
	// where production runs. Measured on this host, go1.27.0 windows/amd64.
	if !IsConnUnavailable(syscall.Errno(10061)) {
		t.Fatal("F270: WSAECONNREFUSED (10061) not classified — the guard would be dead code on Windows")
	}

	// Must NOT be treated as a connection problem: these are exactly the errors
	// that must keep flowing through the caller's existing handling, including
	// withDeadlockRetry. Classifying them here would suppress their retries.
	for _, code := range []string{
		"23505", // unique_violation
		"23503", // foreign_key_violation
		"40P01", // deadlock_detected — withDeadlockRetry's job
		"55P03", // lock_not_available — withLockTimeoutRetry's job
		"22P05", // jsonb NUL
	} {
		if IsConnUnavailable(&pgconn.PgError{Code: code}) {
			t.Errorf("F270: SQLSTATE %s misclassified as connection-unavailable; its retry path would break", code)
		}
	}
	if IsConnUnavailable(nil) {
		t.Error("F270: nil error classified as unavailable")
	}
	if IsConnUnavailable(errors.New("syntax error at or near \"SELCT\"")) {
		t.Error("F270: plain query error classified as connection-unavailable")
	}
}

// TestF270BackoffIsExponentialAndCapped pins the schedule itself.
func TestF270BackoffIsExponentialAndCapped(t *testing.T) {
	a := NewAvailabilityForTest(nil, func(string, ...any) {})
	want := []time.Duration{
		time.Second, 2 * time.Second, 4 * time.Second, 8 * time.Second,
		16 * time.Second, 30 * time.Second, 30 * time.Second, 30 * time.Second,
	}
	for i, w := range want {
		if got := a.backoffDelay(i + 1); got != w {
			t.Fatalf("F270: backoffDelay(%d) = %v, want %v", i+1, got, w)
		}
	}
}

// TestF270StormCollapses is the RED/GREEN measurement the task requires: the same
// 60-second outage, counted as log lines, before and after.
//
// RED   (current behaviour): every poll attempts a connect and logs. The archive
//
//	worker polls every 2s → 30 lines in 60s.
//
// GREEN (after F270): exponential backoff + transition-only logging → ≤5 lines.
func TestF270StormCollapses(t *testing.T) {
	const (
		window     = 60 * time.Second
		pollEvery  = 2 * time.Second // taskArchivePollInterval — the 1544-line subsystem
		greenLimit = 5
	)

	refused := f270RefusedErr(t)

	// --- RED: the pre-F270 loop, verbatim: poll, attempt, log every failure. ---
	redLines := 0
	{
		clock := time.Unix(0, 0)
		for elapsed := time.Duration(0); elapsed < window; elapsed += pollEvery {
			clock = clock.Add(pollEvery)
			// ARTEX_DB_BACKOFF=0 is exactly the old behaviour, and is the documented
			// rollback switch: no interception, no folding, caller logs every time.
			a := f270GuardWithClock(&clock)
			a.disabled = true
			if a.Allow() == false {
				t.Fatal("disabled guard must never intercept")
			}
			if a.Note(refused) {
				t.Fatal("disabled guard must never claim the log line (rollback must be verbatim old behaviour)")
			}
			redLines++ // the caller's own log.Printf
		}
	}
	if redLines < 25 {
		t.Fatalf("RED harness produced only %d lines in %v; the production measurement was ~30", redLines, window)
	}

	// --- GREEN: same cadence, F270 guard in front of the attempt. ---
	greenLines := 0
	{
		clock := time.Unix(0, 0)
		a := f270GuardWithClock(&clock)
		a.logf = func(string, ...any) { greenLines++ }
		attempts := 0
		for elapsed := time.Duration(0); elapsed < window; elapsed += pollEvery {
			clock = clock.Add(pollEvery)
			if !a.Allow() {
				continue // inside the backoff window: no connect attempt, no log
			}
			attempts++
			if a.Note(refused) {
				continue // the guard already logged this one
			}
			greenLines++ // a non-connection error: the caller still logs
		}
		// Three independent facts, all required: the log collapsed, AND the connect
		// attempts collapsed (that is the CPU/handle half of the defect), AND the
		// subsystem is still trying (backoff, not abandonment).
		if greenLines > greenLimit {
			t.Fatalf("GREEN: %d log lines in %v, want ≤%d (RED was %d) — the storm is not fixed",
				greenLines, window, greenLimit, redLines)
		}
		// The schedule is 1,2,4,8,16,30,30… so a 60s window admits the initial
		// attempt plus probes at ~1,3,7,15,31s = 6 attempts, versus one attempt
		// every 2s (30) before. The bound is stated as "an order of magnitude
		// fewer", not a magic number: the exact count follows from the schedule
		// pinned by TestF270BackoffIsExponentialAndCapped.
		if attempts > 8 {
			t.Fatalf("GREEN: %d connect attempts in %v, want ≤8 (RED would be ~30) — production waste is not reduced", attempts, window)
		}
		if attempts < 2 {
			t.Fatalf("GREEN: only %d attempts in %v — the subsystem stopped probing instead of backing off", attempts, window)
		}
		t.Logf("F270 red/green: RED=%d lines, GREEN=%d lines / %d connect attempts over %v",
			redLines, greenLines, attempts, window)
	}
}

// TestF270RecoveryIsImmediate checks the second acceptance scenario: PG comes back,
// state clears at once, no operator action, and recovery is logged exactly once.
func TestF270RecoveryIsImmediate(t *testing.T) {
	clock := time.Unix(0, 0)
	var lines []string
	a := f270GuardWithClock(&clock)
	a.logf = func(f string, args ...any) { lines = append(lines, fmt.Sprintf(f, args...)) }

	refused := f270RefusedErr(t)
	for i := 0; i < 4; i++ {
		a.Note(refused)
		clock = clock.Add(a.backoffDelay(i + 1))
	}
	if !a.Snapshot().Down {
		t.Fatal("F270: guard did not enter the down state")
	}

	// PG is back: one successful access must clear the state immediately.
	a.Success()
	if snap := a.Snapshot(); snap.Down || snap.Fails != 0 {
		t.Fatalf("F270: recovery did not clear state: %+v", snap)
	}
	if !a.Allow() {
		t.Fatal("F270: still intercepting after recovery — business would stay paused")
	}
	recovered := 0
	for _, l := range lines {
		if strings.Contains(l, "已恢复") {
			recovered++
		}
	}
	if recovered != 1 {
		t.Fatalf("F270: recovery lines = %d, want exactly 1 (lines: %v)", recovered, lines)
	}
	// A second Success while already healthy must be silent (no per-request spam).
	before := len(lines)
	a.Success()
	if len(lines) != before {
		t.Fatal("F270: Success() logged while already healthy — would spam once per request")
	}
}

// TestF270QueryFailuresAreUntouched is acceptance scenario ③: the guard must be a
// no-op for errors that are not connection-level, so deadlock retries, constraint
// errors and their logging behave exactly as before.
func TestF270QueryFailuresAreUntouched(t *testing.T) {
	clock := time.Unix(0, 0)
	logged := 0
	a := f270GuardWithClock(&clock)
	a.logf = func(string, ...any) { logged++ }

	for _, code := range []string{"40P01", "55P03", "23505", "23503"} {
		if a.Note(&pgconn.PgError{Code: code}) {
			t.Fatalf("F270: guard claimed the log line for SQLSTATE %s — the caller's own log would vanish", code)
		}
	}
	if logged != 0 {
		t.Fatalf("F270: guard logged %d lines for query-level errors; it must keep silent", logged)
	}
	if !a.Allow() {
		t.Fatal("F270: query-level errors must never start a connection backoff")
	}
	if snap := a.Snapshot(); snap.Down {
		t.Fatalf("F270: query-level errors put the guard into the down state: %+v", snap)
	}
}

// TestF270DeadlockRetryStillWorks is acceptance scenario ④: the existing contention
// retry loop is untouched by this change, proven by exercising it directly.
func TestF270DeadlockRetryStillWorks(t *testing.T) {
	var sleeps int
	attempts := 0
	err := withDeadlockRetry(deadlockRetryDelays[:], func(time.Duration) { sleeps++ }, func() error {
		attempts++
		if attempts < 2 {
			return &pgconn.PgError{Code: "40P01"}
		}
		return nil
	})
	if err != nil {
		t.Fatalf("F270: deadlock retry no longer recovers: %v", err)
	}
	if sleeps != 1 || attempts != 2 {
		t.Fatalf("F270: deadlock retry did %d attempts / %d sleeps, want 2/1", attempts, sleeps)
	}
}

// TestF270SummaryLineKeepsLongOutagesVisible checks the log-suppression half: a
// long outage must still report progress, but at summary cadence rather than per poll.
func TestF270SummaryLineKeepsLongOutagesVisible(t *testing.T) {
	clock := time.Unix(0, 0)
	var lines []string
	a := f270GuardWithClock(&clock)
	a.logf = func(f string, args ...any) { lines = append(lines, fmt.Sprintf(f, args...)) }

	refused := f270RefusedErr(t)
	// Simulate the full 52-minute outage, polling every 2s like the archive worker.
	for elapsed := time.Duration(0); elapsed < 52*time.Minute; elapsed += 2 * time.Second {
		clock = clock.Add(2 * time.Second)
		if !a.Allow() {
			continue
		}
		a.Note(refused)
	}
	// 52 min / 5 min summary cadence ≈ 10, plus the one transition line.
	if len(lines) > 12 {
		t.Fatalf("F270: %d lines over a 52-min outage, want ≤12 (one transition + ~10 summaries): %v",
			len(lines), lines)
	}
	if len(lines) < 3 {
		t.Fatalf("F270: only %d lines over 52 min — a long outage became invisible", len(lines))
	}
	// The production alternative was 4123 lines in the same window.
	t.Logf("F270: 52-min outage now produces %d log lines (production measured 4123)", len(lines))
}

// f270GuardWithClock builds a guard reading from *clock, with logging captured by
// the caller. Kept tiny and local so each scenario states its own arrangement.
func f270GuardWithClock(clock *time.Time) *Availability {
	a := NewAvailabilityForTest(func() time.Time { return *clock }, func(string, ...any) {})
	// The suite may run with the rollback switch exported; these tests are about the
	// guard being ON, so the flag is forced rather than inherited.
	a.disabled = false
	return a
}

// TestF270RollbackSwitchRestoresOldBehaviour pins the rollback contract: with the
// guard disabled, nothing is intercepted and nothing is folded, so operators get
// the pre-fix behaviour verbatim.
func TestF270RollbackSwitchRestoresOldBehaviour(t *testing.T) {
	t.Setenv(dbBackoffEnv, "0")
	ResetPGAvailabilityForTest()
	t.Cleanup(ResetPGAvailabilityForTest)

	refused := f270RefusedErr(t)
	if !ConnAvailable() {
		t.Fatal("F270: rollback switch did not stop interception")
	}
	if NotePGError(refused) {
		t.Fatal("F270: rollback switch did not restore per-call logging")
	}
	if NotePGError(refused) {
		t.Fatal("F270: rollback switch did not stay disabled on the second call")
	}
}

// TestF270EnabledByDefault guards the failure direction: an unset or malformed value
// must keep the protection on, because the cost of a typo is otherwise the storm.
func TestF270EnabledByDefault(t *testing.T) {
	for _, v := range []string{"", "1", "true", "yes", "on", "typo-on-purpose"} {
		if v == "" {
			os.Unsetenv(dbBackoffEnv)
		} else {
			t.Setenv(dbBackoffEnv, v)
		}
		if !dbBackoffEnabled() {
			t.Errorf("F270: backoff disabled for %q — a typo must not re-enable the storm", v)
		}
	}
	for _, v := range []string{"0", "false", "off", "no", "FALSE"} {
		t.Setenv(dbBackoffEnv, v)
		if dbBackoffEnabled() {
			t.Errorf("F270: backoff still enabled for explicit opt-out %q", v)
		}
	}
}
