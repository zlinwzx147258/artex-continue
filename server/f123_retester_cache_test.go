package server

import (
	"context"
	"testing"

	"github.com/Autumn-27/artex/db"
)

// F123 — the write path that package db cannot see.
//
// seedFindingRetester inserts its agent row with raw SQL inside its own
// transaction, bypassing every helper in package db. F120 flagged exactly this
// as the reason a read cache over GetAgentByKey could not be made safe: the
// invalidation surface was unclean because package db has no way to know about
// this write. The fix is an explicit db.InvalidateAgentCache() call after the
// COMMIT; this test is what keeps it honest.
//
// It drives the real function rather than a copy of its SQL, because a copy
// would keep passing after the original drifted.
//
// State discipline: this test touches a row other tests in the package depend
// on (newRetestServer asserts the retester exists), and seedFindingRetester is a
// ONE-SHOT migration guarded by a settings flag. Deleting the row while leaving
// the flag set would strand the database permanently — the guard can never
// repair it, and every sibling retester test would fail with 409. So cleanup
// re-runs the seed to guarantee "row present, flag true" on exit.
func TestF123SeedFindingRetesterInvalidatesAgentCache(t *testing.T) {
	dsn, _, err := db.DSN()
	if err != nil {
		f169DBUnavailable(t, err)
	}
	pg, err := db.Open(dsn)
	if err != nil {
		f169DBUnavailable(t, err)
	}
	t.Cleanup(func() { pg.Close() })
	d := pg

	s := &Server{ctx: context.Background(), m: &Manager{pg: d, tasks: map[string]*Task{}}}
	const flag = "finding_retester_seed_v1"

	// Use a dedicated connection for the whole test: the seed's ON CONFLICT /
	// advisory-lock work must not be interleaved with anything else on this
	// handle, and it keeps the cleanup independent of pool churn.
	t.Cleanup(func() {
		// Restore the one-shot to a re-runnable state, then let the seed itself
		// recreate the row AND set the flag. This leaves exactly the state the
		// other retester tests expect, and is self-healing if a previous run of
		// this test (or an interrupted one) left the row missing.
		if _, err := d.Exec(`DELETE FROM settings WHERE key=$1`, flag); err != nil {
			t.Logf("F123 cleanup: clear flag: %v", err)
		}
		if err := s.seedFindingRetester(); err != nil {
			t.Logf("F123 cleanup: re-seed retester (sibling tests may need it): %v", err)
		}
		d.InvalidateAgentCache()
	})

	// Arm the one-shot so the raw INSERT actually runs instead of returning at
	// the "already seeded" guard.
	if _, err := d.Exec(`DELETE FROM settings WHERE key=$1`, flag); err != nil {
		t.Fatal(err)
	}
	// And remove the row, since INSERT ... ON CONFLICT DO NOTHING would otherwise
	// be a no-op and the path under test would never execute.
	if _, err := d.Exec(`DELETE FROM agents WHERE key=$1`, db.FindingRetestAgentKey); err != nil {
		t.Fatal(err)
	}

	// Negative-cache the key first: this is the exact state that would hide the
	// bare INSERT. The retester's absence is what the 409 in startFindingRetest
	// reports, so a stale negative is user-visible.
	if a, err := d.GetAgentByKey(db.FindingRetestAgentKey); err != nil || a != nil {
		t.Fatalf("pre-seed read: agent=%+v err=%v, want (nil,nil)", a, err)
	}

	if err := s.seedFindingRetester(); err != nil {
		t.Fatalf("seedFindingRetester: %v", err)
	}

	// Read immediately: no sleep, no TTL wait. If the raw INSERT's invalidation
	// call is removed this returns the cached negative and the test fails.
	got, err := d.GetAgentByKey(db.FindingRetestAgentKey)
	if err != nil {
		t.Fatal(err)
	}
	if got == nil {
		t.Fatalf("GetAgentByKey(%s) still returns nil right after seedFindingRetester INSERTed it — the raw-SQL write did not invalidate the agent cache", db.FindingRetestAgentKey)
	}
	if got.Builtin {
		t.Fatalf("retester should be editable (builtin=false), got builtin=true")
	}
}
