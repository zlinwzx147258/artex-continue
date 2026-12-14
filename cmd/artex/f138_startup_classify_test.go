package main

import (
	"fmt"
	"testing"

	"github.com/Autumn-27/artex/db"
)

// F138 · the new schema-migration timeout must be classified EXPLICITLY.
//
// Context: F138 replaced the blocking pg_advisory_lock wait with a bounded
// non-blocking poll. The new failure mode is "the budget expired while another
// process was still initializing the database", reported as
// db.ErrSchemaMigrationTimeout. The wait is already spent by that point, but the
// condition is self-clearing — the sibling process will finish and release the
// lock — so this must be transient (exit 1, supervisor retries), never
// deterministic (exit 74, supervisor gives up for good).
//
// The distinction from the default matters: fatalStartupError already returns
// false for anything it does not recognise ("unknown → transient"), so this
// sentinel would reach the right outcome by luck. R78's finding about 55P03 was
// exactly that pattern — a correct outcome resting on an unrelated fallback, with
// the explicit policy elsewhere in the tree saying the opposite. The assertion
// below is therefore on isTransientStartupError directly, not on fatalStartupError.
func TestF138SchemaMigrationTimeoutIsExplicitlyTransient(t *testing.T) {
	if !isTransientStartupError(db.ErrSchemaMigrationTimeout) {
		t.Fatalf("db.ErrSchemaMigrationTimeout is not explicitly transient — a process that "+
			"lost the bootstrap race would be classified by the unknown-error fallback "+
			"rather than by policy (err=%v)", db.ErrSchemaMigrationTimeout)
	}
	if fatalStartupError(db.ErrSchemaMigrationTimeout) {
		t.Fatalf("db.ErrSchemaMigrationTimeout is treated as a permanent startup failure "+
			"(exit 74) — a second instance starting at the same time would park the service "+
			"until an operator intervened, which is the failure this fix removes")
	}
}

// TestF138SchemaMigrationTimeoutSurvivesWrapping: the error crosses a
// fmt.Errorf("...: %w") boundary in pgdb.Open and again in server.NewManager
// before the classifier sees it, so the match must be errors.Is-based, not an
// equality check that only works on the bare sentinel.
func TestF138SchemaMigrationTimeoutSurvivesWrapping(t *testing.T) {
	cases := []struct {
		name string
		err  error
	}{
		{"bare", db.ErrSchemaMigrationTimeout},
		{"one wrap", fmt.Errorf("apply schema: %w", db.ErrSchemaMigrationTimeout)},
		{"two wraps", fmt.Errorf("start manager: %w", fmt.Errorf("pgdb.Open: %w", db.ErrSchemaMigrationTimeout))},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if !isTransientStartupError(tc.err) {
				t.Errorf("isTransientStartupError(%v) = false, want true", tc.err)
			}
			if fatalStartupError(tc.err) {
				t.Errorf("fatalStartupError(%v) = true, want false", tc.err)
			}
		})
	}
}
