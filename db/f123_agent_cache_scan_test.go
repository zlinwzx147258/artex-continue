package db

import (
	"testing"
)

// F123 probe: how many table scans does the `agents` table actually serve for N
// GetAgentByKey calls?
//
// This file is deliberately a *probe*, not a pinning test: it prints the raw
// counter delta and only asserts the weak invariant (the read still answers
// correctly). That way the very same source compiles and runs both before and
// after the read cache lands, so the red/green numbers come from one
// reproducible measurement instead of two different programs.
//
// The metric is seq_scan + idx_scan, not seq_scan alone: on the fork test DB the
// planner picks a Bitmap Index Scan for `WHERE key=$1` (8 rows, 1 heap page),
// while production — where R66 measured 15.2M sequential scans — picks a Seq
// Scan. Both are "this call went to the table", which is what we are counting.

// agentsTableScans reads the cumulative scan counter of the `agents` table.
// pg_stat_force_next_flush() makes the next stats snapshot include the work done
// so far; it is best-effort because it needs to be applied at the right moment
// and is irrelevant if the counters were already flushed.
func agentsTableScans(t *testing.T, d *DB) int64 {
	t.Helper()
	if _, err := d.Exec(`SELECT pg_stat_force_next_flush()`); err != nil {
		t.Logf("F123 probe: pg_stat_force_next_flush() unavailable (%v) — reading counters as-is", err)
	}
	var n int64
	if err := d.QueryRow(
		`SELECT COALESCE(seq_scan,0)+COALESCE(idx_scan,0) FROM pg_stat_user_tables WHERE relname='agents'`,
	).Scan(&n); err != nil {
		t.Fatalf("F123 probe: read agents scan counters: %v", err)
	}
	return n
}

// resetAgentsTableScans zeroes the agents counters so a delta measures only this
// test's own work. Needs superuser; when unavailable we report the absolute
// counter instead of pretending to have a clean baseline.
func resetAgentsTableScans(t *testing.T, d *DB) bool {
	t.Helper()
	if _, err := d.Exec(`SELECT pg_stat_reset_single_table_counters('agents'::regclass)`); err != nil {
		t.Logf("F123 probe: cannot reset agents counters (%v) — reporting absolute counters", err)
		return false
	}
	return true
}

func TestF123SeqScanProbe(t *testing.T) {
	// Shared handle: see f123SharedDB — Open() queues on a global migration lock
	// that sibling test processes also hold.
	d := f123SharedDB(t)

	const calls = 200

	// Warm the connection pool first: opening a connection is not part of what we
	// are measuring, and a cold pool would otherwise be blamed on the read path.
	if a, err := d.GetAgentByKey("planner"); err != nil || a == nil {
		t.Fatalf("warm read: agent=%v err=%v", a, err)
	}

	reset := resetAgentsTableScans(t, d)
	before := agentsTableScans(t, d)

	for i := 0; i < calls; i++ {
		a, err := d.GetAgentByKey("planner")
		if err != nil {
			t.Fatalf("call %d: %v", i, err)
		}
		if a == nil || a.Key != "planner" {
			t.Fatalf("call %d: got %+v, want the planner agent", i, a)
		}
	}

	after := agentsTableScans(t, d)
	delta := after - before

	if reset {
		t.Logf("F123 probe: %d GetAgentByKey calls -> agents table scans = %d (before=%d after=%d)", calls, delta, before, after)
	} else {
		t.Logf("F123 probe: %d GetAgentByKey calls -> agents table scans moved %d (absolute %d)", calls, delta, after)
	}
	// Same assertion in both runs: the read path must not touch the table once
	// the row is cached. Before the cache this is 1 scan per call (red); after it
	// is 0 (green). Keeping one source for both measurements is the point.
	if delta > 1 {
		t.Fatalf("F123: %d GetAgentByKey calls cost %d table scans — the read cache is not serving these reads", calls, delta)
	}
	t.Logf("F123 probe: GREEN — %d calls cost %d table scans", calls, delta)
}
