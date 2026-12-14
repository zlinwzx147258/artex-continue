package traffic

import (
	"fmt"
	"testing"
	"time"
)

func freePages(t *testing.T, tr *Traffic) int {
	t.Helper()
	var n int
	if err := tr.DB().QueryRow(`PRAGMA freelist_count`).Scan(&n); err != nil {
		t.Fatal(err)
	}
	return n
}

// TestReclaimPassRunsFullOptimizeWhenGateOpens is the end-to-end half of the gate:
// with the water mark satisfied, the reclamation a host deletion triggers must
// actually run the full optimize, not only the bounded merge. The stamp it leaves
// is the observable.
func TestReclaimPassRunsFullOptimizeWhenGateOpens(t *testing.T) {
	tr, _ := openTraffic(t)
	if !tr.fts {
		t.Skip("驱动未启用 FTS5")
	}
	const host = "optimize.example.com"
	// Sized so the deletion clears reclaimOptimizePages, but with bodies kept
	// UNDER maxInlineBody: a larger body spills to the blob store instead of
	// filling index pages, which would shrink the block this test needs. Measured:
	// 200 × 150KB inline text frees ~17k pages, comfortably past the 8192 water
	// mark, and the trigram index makes those bodies cost several pages each.
	doc := txtDoc(150 * 1024)
	for i := 0; i < 200; i++ {
		tr.record(newFlow(host, "GET", fmt.Sprintf("/p/%d", i), nil, doc))
	}
	// Never optimized, so the gate is open as long as the block is big enough.
	tr.lastOptimize.Store(0)
	if err := tr.deleteRowsForTest(host); err != nil {
		t.Fatal(err)
	}
	if free := freePages(t, tr); free < reclaimOptimizePages {
		t.Fatalf("删除只留下 %d 个空闲页，未达到水位 %d", free, reclaimOptimizePages)
	}

	tr.reclaim()
	tr.reaping.Wait()

	if tr.lastOptimize.Load() == 0 {
		t.Fatal("水位满足时回收没有执行全文索引压实（lastOptimize 未更新）")
	}
	if free := freePages(t, tr); free > 64 {
		t.Fatalf("压实后仍残留 %d 个空闲页", free)
	}
}

// TestReclaimOneArgumentedVacuumFreesBoundedPages pins the measured semantics the
// whole convergence fix rests on: PRAGMA incremental_vacuum(N) releases AT MOST N
// pages per call. It is not "vacuum the database", so a freelist larger than N
// only shrinks if the caller keeps calling it.
//
// Measured on this shape: a 12863-page freelist, one call with (1024) released
// exactly 1024 pages and a second released 1024 more.
func TestReclaimOneArgumentedVacuumFreesBoundedPages(t *testing.T) {
	tr, _ := openTraffic(t)
	if !tr.incrementalVacuum {
		t.Skip("索引库未启用增量回收")
	}
	bulkRecord(tr, "bounded.example.com", 200, 256*1024)

	// Deleted directly, with no reclaim pass, so the freelist is observed whole.
	if err := tr.deleteRowsForTest("bounded.example.com"); err != nil {
		t.Fatal(err)
	}
	before := freePages(t, tr)
	if before <= reclaimVacuumPages {
		t.Fatalf("空闲页只有 %d，样本不足以验证单次调用的上限", before)
	}

	if _, err := tr.DB().Exec(fmt.Sprintf(`PRAGMA incremental_vacuum(%d)`, reclaimVacuumPages)); err != nil {
		t.Fatal(err)
	}
	after := freePages(t, tr)
	if freed := before - after; freed != reclaimVacuumPages {
		t.Fatalf("一次 incremental_vacuum(%d) 释放了 %d 页，应恰好为 %d 页（说明单次调用有上限）",
			reclaimVacuumPages, freed, reclaimVacuumPages)
	}
}

// TestDeleteHostOnlyLeavesUnreclaimablePages is the convergence regression at the
// scale the production measurement hit: deleting 34% of a 3775 MiB index left a
// freelist one bounded pass could not drain. Here one host deletion frees far more
// than a single step's budget, so only a loop that keeps calling incremental_vacuum
// can empty it.
func TestDeleteHostOnlyLeavesUnreclaimablePages(t *testing.T) {
	tr, _ := openTraffic(t)
	if !tr.incrementalVacuum {
		t.Skip("索引库未启用增量回收")
	}
	const host = "drain.example.com"
	bulkRecord(tr, host, 200, 256*1024)

	if err := tr.deleteRowsForTest(host); err != nil {
		t.Fatal(err)
	}
	free := freePages(t, tr)
	if free < 8*reclaimVacuumPages {
		t.Fatalf("删除后空闲页仅 %d，未达到收敛修复针对的量级", free)
	}

	// A single bounded step must NOT be enough — that is the bug being pinned.
	if _, err := tr.DB().Exec(fmt.Sprintf(`PRAGMA incremental_vacuum(%d)`, reclaimVacuumPages)); err != nil {
		t.Fatal(err)
	}
	if after := freePages(t, tr); after == 0 {
		t.Fatal("单步就清空了空闲页，用例无法区分「逐步收敛」与「一次清空」")
	}

	// The real path must drain it.
	if _, err := tr.DeleteHostsExact([]string{host}); err != nil {
		t.Fatal(err)
	}
	tr.reaping.Wait()
	if after := freePages(t, tr); after > 64 {
		t.Fatalf("回收后仍残留 %d 个空闲页：循环没有收敛到 freelist 清空", after)
	}
}

// TestShouldOptimizeFTSRespectsWaterMarks covers the gate that decides when a full
// fts5 optimize is worth its cost. optimize is the only thing that compacts the
// index (the bounded merges cannot discard tombstones), but it rewrites the whole
// index, so it must not run on every small deletion.
func TestShouldOptimizeFTSRespectsWaterMarks(t *testing.T) {
	tr, _ := openTraffic(t)
	if !tr.fts {
		t.Skip("驱动未启用 FTS5")
	}

	// Below the page water mark the answer is no regardless of the stamp: this is
	// what keeps a pass of many small deletions off the expensive path.
	tr.lastOptimize.Store(0)
	if tr.shouldOptimizeFTS(reclaimOptimizePages - 1) {
		t.Fatal("空闲页低于水位时不应压实全文索引")
	}

	// Above the water mark with no stamp at all, it is allowed. A store that has
	// never optimized carries every tombstone it has ever written, so this is the
	// case that recovers an already-fragmented index.
	if !tr.shouldOptimizeFTS(reclaimOptimizePages) {
		t.Fatal("空闲页高于水位且从未压实过时应允许压实全文索引")
	}

	// Once stamped, the interval alone suppresses it: a pass driven by many small
	// deletions must not keep paying the full merge cost.
	tr.lastOptimize.Store(time.Now().UnixNano())
	if tr.shouldOptimizeFTS(reclaimOptimizePages * 10) {
		t.Fatal("同一间隔内不应再次压实全文索引")
	}
	// And an expired stamp re-opens it.
	tr.lastOptimize.Store(time.Now().Add(-2 * reclaimOptimizeMin).UnixNano())
	if !tr.shouldOptimizeFTS(reclaimOptimizePages * 10) {
		t.Fatal("间隔已过且空闲页高于水位时应允许压实")
	}
}

// TestReclaimPassOfManySmallDeletionsStillConverges guards the cost bound: a pass
// whose deletions are each far below the optimize water mark must still drain the
// freelist rather than spending its budget rewriting the full-text index.
func TestReclaimPassOfManySmallDeletionsStillConverges(t *testing.T) {
	tr, _ := openTraffic(t)
	if !tr.incrementalVacuum {
		t.Skip("索引库未启用增量回收")
	}
	for round := 0; round < 15; round++ {
		host := fmt.Sprintf("small%d.example.com", round)
		// Text bodies, so the full-text index is exercised too.
		for i := 0; i < 4; i++ {
			tr.record(newFlow(host, "GET", fmt.Sprintf("/p/%d", i), nil, txtDoc(64*1024)))
		}
		if _, err := tr.DeleteHostsExact([]string{host}); err != nil {
			t.Fatal(err)
		}
		tr.reaping.Wait()
		if free := freePages(t, tr); free > 64 {
			t.Fatalf("第 %d 轮小删除后残留 %d 个空闲页", round, free)
		}
	}
}

// TestStartupReconcilesFreedPages covers the other half of "reclaim never
// converges": reclamation is driven by deletions, so pages freed by a deletion
// that already returned — or by an older version that could not free them at all —
// were never revisited. Reopening the store must pick the block up.
func TestStartupReconcilesFreedPages(t *testing.T) {
	dir := t.TempDir()
	tr, err := Open(dir, "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	if !tr.incrementalVacuum {
		tr.Close()
		t.Skip("索引库未启用增量回收")
	}
	bulkRecord(tr, "startup.example.com", 200, 256*1024)

	// Freed without any reclaim pass, standing in for the earlier process.
	if err := tr.deleteRowsForTest("startup.example.com"); err != nil {
		t.Fatal(err)
	}
	leftover := freePages(t, tr)
	if leftover < 8*reclaimVacuumPages {
		t.Fatalf("关闭前只剩 %d 个空闲页，样本不足", leftover)
	}
	if err := tr.Close(); err != nil {
		t.Fatal(err)
	}

	// Reopening the same directory must reclaim what was left behind.
	reopened, err := Open(dir, "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer reopened.Close()
	reopened.reaping.Wait()

	if free := freePages(t, reopened); free > 64 {
		t.Fatalf("重启后仍残留 %d 个空闲页：启动没有接手未完成的回收", free)
	}
}
