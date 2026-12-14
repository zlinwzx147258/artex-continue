package db

import (
	"fmt"
	"sync/atomic"
	"testing"
)

// R62 audit probe: does a DISCARDED statement error inside a batch item poison the
// enclosing batch transaction?
//
// Context (db/assets.go MutateAssetsBatch): each item runs inside its own
// SAVEPOINT and the batch commits once. The documented contract is per-item
// isolation — "a failed item rolls back only its own savepoint instead of
// poisoning the whole transaction".
//
// server/sync_scopesentry.go:662 discards UpsertIP's error:
//
//	if _, err := scoped.UpsertIP(...); err == nil { synced["ip"]++ }
//
// If that UpsertIP fails with a *statement* error (not a pre-SQL validation
// error), PostgreSQL marks the transaction aborted. MutateAssetsBatch then runs
// RELEASE SAVEPOINT on its "success" path, which fails too, and the function
// returns a batch-wide error — so every other item in the 500-item window is
// rolled back even though their writes were fine.
//
// This test proves the mechanism with the production helper itself, using an
// item-1 statement error that ValidateAssetIP cannot catch up front. It uses a
// real savepoint round-trip, so it needs a database; it skips without one.

// TestR62DiscardedStatementErrorPoisonsBatch demonstrates the blast radius.
func TestR62DiscardedStatementErrorPoisonsBatch(t *testing.T) {
	d := openR62DB(t)
	if d == nil {
		// R185: openR62DB reports "no database" as a nil return, so the strict
		// switch has to be applied here or this probe stays green with no DB.
		f178DBUnavailableNoErr(t, "no database configured")
	}
	as := d.Assets()

	const probes = 3
	wanted := fmt.Sprintf("r62-probe-%d.example", r62nonce())

	var outsideWrites int
	results, err := as.MutateAssetsBatch(probes, func(scoped *AssetStore, i int) (AssetBatchResult, error) {
		if i == 1 {
			// Simulate exactly what sync_scopesentry.go:662 does when UpsertIP's
			// SQL itself errors: the error value is DISCARDED and the item reports
			// success, so MutateAssetsBatch takes its RELEASE SAVEPOINT path.
			_, _ = scoped.tx.Exec(`SELECT 1/0`) // statement error, error thrown away
			return AssetBatchResult{ID: int64(i)}, nil
		}
		// A perfectly good item.
		id, uerr := scoped.UpsertRootDomain(UpsertRootDomainReq{Domain: fmt.Sprintf("%s-%d", wanted, i)})
		if uerr != nil {
			return AssetBatchResult{}, uerr
		}
		outsideWrites++
		return AssetBatchResult{ID: id}, nil
	})

	t.Logf("batch err = %v", err)
	t.Logf("good items attempted = %d, results = %d", outsideWrites, len(results))

	// The mechanism claim: the discarded error is NOT contained by the savepoint;
	// it aborts the whole batch, so the peer items are lost.
	if err == nil {
		t.Logf("NO blast radius: batch committed despite the discarded statement error")
		// Clean up anything we wrote.
		for i := 1; i < probes; i++ {
			_, _ = as.db.Exec(`DELETE FROM assets WHERE domain LIKE $1`, fmt.Sprintf("%s-%%", wanted))
		}
		return
	}
	t.Logf("CONFIRMED: a discarded statement error aborts the entire %d-item batch "+
		"(err=%v); the sibling items that succeeded are rolled back too", probes, err)

	// Verify the siblings really did not land.
	var n int
	if serr := as.db.QueryRow(`SELECT count(*) FROM assets WHERE domain LIKE $1`,
		fmt.Sprintf("%s-%%", wanted)).Scan(&n); serr == nil {
		if n != 0 {
			t.Errorf("expected 0 sibling rows after an aborted batch, found %d", n)
		} else {
			t.Logf("verified: 0 sibling rows persisted — they were rolled back with the batch")
		}
	}
}

// TestR62SavepointContainsPreSQLValidationError is the contrast case: an error
// raised BEFORE any SQL runs (ValidateAssetIP) is returned normally and IS
// contained per item, which is why the batch design is otherwise sound.
func TestR62SavepointContainsPreSQLValidationError(t *testing.T) {
	d := openR62DB(t)
	if d == nil {
		// R185: openR62DB reports "no database" as a nil return, so the strict
		// switch has to be applied here or this probe stays green with no DB.
		f178DBUnavailableNoErr(t, "no database configured")
	}
	as := d.Assets()
	wanted := fmt.Sprintf("r62-ok-%d.example", r62nonce())

	results, err := as.MutateAssetsBatch(3, func(scoped *AssetStore, i int) (AssetBatchResult, error) {
		if i == 1 {
			// "bad host name" is rejected by ValidateAssetIP before the INSERT, so
			// no statement error reaches PostgreSQL and no savepoint is poisoned.
			if _, uerr := scoped.UpsertIP(UpsertIPReq{IP: "not-an-ip"}); uerr != nil {
				return AssetBatchResult{}, uerr // reported properly -> savepoint rollback
			}
			return AssetBatchResult{}, nil
		}
		id, uerr := scoped.UpsertRootDomain(UpsertRootDomainReq{Domain: fmt.Sprintf("%s-%d", wanted, i)})
		if uerr != nil {
			return AssetBatchResult{}, uerr
		}
		return AssetBatchResult{ID: id}, nil
	})
	if err != nil {
		t.Fatalf("batch should survive a normal per-item error, got: %v", err)
	}
	if results[1].Err == nil {
		t.Errorf("item 1 should carry its error")
	}
	var n int
	if serr := as.db.QueryRow(`SELECT count(*) FROM assets WHERE domain LIKE $1`,
		fmt.Sprintf("%s-%%", wanted)).Scan(&n); serr == nil {
		if n != 2 {
			t.Errorf("expected the 2 good siblings to persist, found %d", n)
		} else {
			t.Logf("verified: 2 good siblings survived the failed item (per-item isolation holds)")
		}
	}
	_, _ = as.db.Exec(`DELETE FROM assets WHERE domain LIKE $1`, fmt.Sprintf("%s-%%", wanted))
}

func r62nonce() int64 { return r62seq.Add(1)*7919 + 104729 }

// r62seq / openR62DB: minimal local helpers so this probe does not depend on
// whatever scaffolding other F-numbered test files happen to define.
var r62seq atomic.Int64

func openR62DB(t *testing.T) *DB {
	t.Helper()
	dsn, _, err := DSN()
	if err != nil {
		return nil
	}
	d, err := Open(dsn)
	if err != nil {
		t.Logf("OpenDB failed (%v) — skipping", err)
		return nil
	}
	t.Cleanup(func() { d.Close() })
	return d
}
