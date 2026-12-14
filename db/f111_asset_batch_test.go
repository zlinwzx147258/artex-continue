package db

import (
	"fmt"
	"testing"
	"time"
)

// F111 regression tests for MutateAssetsBatch: one transaction + one savepoint
// per item, with the batch-wide company-scope advisory lock still held on the
// failure path.

// advisoryLockHeld reports whether ANY session currently holds the company
// scope mutation advisory lock, read from pg_locks rather than guessed from a
// concurrent try-lock.
//
// A single int8 key K is stored as classid = K>>32, objid = K&0xffffffff,
// objsubid = 1.
func advisoryLockHeld(t *testing.T, d *DB, key int64) int {
	t.Helper()
	var n int
	const q = `SELECT count(*) FROM pg_locks
 WHERE locktype = 'advisory' AND objsubid = 1
   AND classid::bigint = ($1::bigint >> 32)
   AND objid::bigint   = ($1::bigint & 4294967295)`
	if err := d.QueryRow(q, key).Scan(&n); err != nil {
		t.Fatalf("pg_locks query: %v", err)
	}
	return n
}

// countAssetsByIPTail counts ip assets whose address starts with prefix.
func countAssetsByIPTail(t *testing.T, d *DB, prefix string) int {
	t.Helper()
	var n int
	if err := d.QueryRow(`SELECT count(*) FROM assets WHERE type='ip' AND ip LIKE $1`, prefix+"%").Scan(&n); err != nil {
		t.Fatalf("count assets: %v", err)
	}
	return n
}

// TestMutateAssetsBatchKeepsLockWhenItemFails is the security-critical case.
//
// A transaction-level advisory lock is released when the subtransaction that
// acquired it rolls back, but NOT when an outer transaction rolls back to a
// savepoint taken after the lock. The batch relies on the second form: the lock
// comes from withCompanyScopeMutation, before any per-item savepoint. If that
// ordering ever inverts, a single failed asset would silently drop the
// company-scope mutex for the remaining items and the endpoint would stop
// serializing scope resolution.
func TestMutateAssetsBatchKeepsLockWhenItemFails(t *testing.T) {
	d, assets, _ := testSetup(t)
	defer d.Close()

	stamp := time.Now().UnixNano()
	prefix := fmt.Sprintf("10.199.%d.", stamp%250)
	t.Cleanup(func() {
		_, _ = d.Exec(`DELETE FROM assets WHERE type='ip' AND ip LIKE $1`, prefix+"%")
	})

	held := make([]int, 0, 4)
	_, err := assets.MutateAssetsBatch(4, func(scoped *AssetStore, i int) (AssetBatchResult, error) {
		held = append(held, advisoryLockHeld(t, d, companyScopeMutationLock))
		if i == 1 {
			return AssetBatchResult{}, fmt.Errorf("synthetic item failure")
		}
		id, err := scoped.UpsertIP(UpsertIPReq{IP: fmt.Sprintf("%s%d", prefix, i)})
		return AssetBatchResult{ID: id}, err
	})
	if err != nil {
		t.Fatalf("batch: %v", err)
	}

	// Every item, including the three after the failure, must observe the lock held.
	for i, h := range held {
		if h == 0 {
			t.Fatalf("company-scope advisory lock NOT held while item %d ran (held sequence %v) — a failed item dropped the batch mutex", i, held)
		}
	}
	t.Logf("lock held (per item, from pg_locks): %v", held)

	// And once the batch transaction is gone the lock is released again.
	if after := advisoryLockHeld(t, d, companyScopeMutationLock); after != 0 {
		t.Fatalf("lock still held after batch returned: %d", after)
	}
}

// TestMutateAssetsBatchPerItemSemantics pins the response-level contract the
// endpoint depends on: a failing item is isolated, every other item is written.
func TestMutateAssetsBatchPerItemSemantics(t *testing.T) {
	d, assets, _ := testSetup(t)
	defer d.Close()

	stamp := time.Now().UnixNano()
	prefix := fmt.Sprintf("10.198.%d.", stamp%250)
	t.Cleanup(func() {
		_, _ = d.Exec(`DELETE FROM assets WHERE type='ip' AND ip LIKE $1`, prefix+"%")
	})

	const n = 6
	const bad = 2
	out, err := assets.MutateAssetsBatch(n, func(scoped *AssetStore, i int) (AssetBatchResult, error) {
		if i == bad {
			return AssetBatchResult{}, fmt.Errorf("synthetic item failure")
		}
		id, err := scoped.UpsertIP(UpsertIPReq{IP: fmt.Sprintf("%s%d", prefix, i)})
		return AssetBatchResult{ID: id}, err
	})
	if err != nil {
		t.Fatalf("batch: %v", err)
	}
	if len(out) != n {
		t.Fatalf("want %d results, got %d", n, len(out))
	}

	written := 0
	for i, r := range out {
		if i == bad {
			if r.Err == nil || r.ID != 0 {
				t.Fatalf("item %d: want hard error with id 0, got err=%v id=%d", i, r.Err, r.ID)
			}
			continue
		}
		if r.Err != nil {
			t.Fatalf("item %d: unexpected error %v", i, r.Err)
		}
		if r.ID <= 0 {
			t.Fatalf("item %d: id must be positive, got %d", i, r.ID)
		}
		written++
	}
	if written != n-1 {
		t.Fatalf("want %d written items, got %d", n-1, written)
	}
	// The whole point: the good rows are COMMITTED even though item 2 failed.
	if got := countAssetsByIPTail(t, d, prefix); got != n-1 {
		t.Fatalf("want %d rows committed for prefix %s, got %d", n-1, prefix, got)
	}
	t.Logf("committed %d rows, item %d reported as error, batch returned nil error", n-1, bad)
}

// TestInSavepointKeepsPriorRow is the F98/R57-10 provenance-link case: the link
// write may fail after the asset row was written, and that must not discard the
// asset nor poison the batch transaction.
func TestInSavepointKeepsPriorRow(t *testing.T) {
	d, assets, _ := testSetup(t)
	defer d.Close()

	stamp := time.Now().UnixNano()
	prefix := fmt.Sprintf("10.197.%d.", stamp%250)
	t.Cleanup(func() {
		_, _ = d.Exec(`DELETE FROM assets WHERE type='ip' AND ip LIKE $1`, prefix+"%")
	})

	out, err := assets.MutateAssetsBatch(2, func(scoped *AssetStore, i int) (AssetBatchResult, error) {
		id, err := scoped.UpsertIP(UpsertIPReq{IP: fmt.Sprintf("%s%d", prefix, i)})
		if err != nil {
			return AssetBatchResult{}, err
		}
		res := AssetBatchResult{ID: id}
		// Fails inside its savepoint: the asset row must survive.
		if serr := scoped.InSavepoint(func() error {
			return fmt.Errorf("synthetic link failure")
		}); serr != nil {
			res.SoftErr = serr
		}
		return res, nil
	})
	if err != nil {
		t.Fatalf("batch: %v", err)
	}
	for i, r := range out {
		if r.Err != nil {
			t.Fatalf("item %d: hard error %v (link failure must stay soft)", i, r.Err)
		}
		if r.SoftErr == nil {
			t.Fatalf("item %d: want SoftErr set", i)
		}
		if r.ID <= 0 {
			t.Fatalf("item %d: asset id lost by link failure", i)
		}
	}
	if got := countAssetsByIPTail(t, d, prefix); got != 2 {
		t.Fatalf("want 2 committed assets, got %d — link failure rolled back the asset", got)
	}
	t.Log("link failure kept the asset rows and the batch transaction usable")
}

// TestMutateAssetsBatchEmptyIsNoop guards the zero-item request: it must not open
// a transaction at all and must return an empty slice.
func TestMutateAssetsBatchEmptyIsNoop(t *testing.T) {
	d, assets, _ := testSetup(t)
	defer d.Close()

	called := false
	out, err := assets.MutateAssetsBatch(0, func(*AssetStore, int) (AssetBatchResult, error) {
		called = true
		return AssetBatchResult{}, nil
	})
	if err != nil {
		t.Fatalf("batch: %v", err)
	}
	if called {
		t.Fatal("fn must not be called for an empty batch")
	}
	if len(out) != 0 {
		t.Fatalf("want empty result, got %d", len(out))
	}
	if n := advisoryLockHeld(t, d, companyScopeMutationLock); n != 0 {
		t.Fatalf("empty batch must not leave the lock held (held=%d)", n)
	}
}
