package traffic

import (
	"strings"
	"testing"
)

// TestReclaimConvergesOnLargeFreelist pins the shape of PRAGMA
// incremental_vacuum(N): it frees AT MOST N pages per call, so a freelist much
// larger than the per-step budget only shrinks if the reclamation loop keeps
// calling it until it stops yielding.
//
// The regression this covers is the production measurement: deleting 34% of a
// busy index left tens of thousands of free pages, one bounded reclamation did
// not converge inside its budget, and index.sqlite ended up LARGER than before
// the deletion (3775 MiB → 5678 MiB, still 461 MiB up after a reclaim pass).
func TestReclaimConvergesOnLargeFreelist(t *testing.T) {
	tr, _ := openTraffic(t)
	if !tr.incrementalVacuum {
		t.Skip("索引库未启用增量回收")
	}

	// Deliberately staged so that deleting one host frees far more than one
	// step's budget (reclaimVacuumPages, 1024 pages): 120 × 256KB bodies is ~30MB
	// of inline bodies → roughly 7500 pages, plus the b-tree and index pages they
	// leave. Measured, one argumented call releases exactly 1024 of them.
	const host = "converge.example.com"
	bulkRecord(tr, host, 120, 256*1024)

	var pagesBefore int
	if err := tr.DB().QueryRow(`PRAGMA page_count`).Scan(&pagesBefore); err != nil {
		t.Fatal(err)
	}
	grown := tr.indexBytes()
	if grown < 20<<20 {
		t.Fatalf("索引只有 %d 字节，样本不足以覆盖大 freelist", grown)
	}

	if _, err := tr.DeleteHostsExact([]string{host}); err != nil {
		t.Fatal(err)
	}
	tr.reaping.Wait() // 回收在后台分块进行；必须收敛

	// The freelist is the real assertion. File size alone is not: in WAL mode the
	// file only shrinks at a checkpoint, whereas the freelist must be empty (or
	// hold only pages the vacuum could not relocate).
	var free int
	if err := tr.DB().QueryRow(`PRAGMA freelist_count`).Scan(&free); err != nil {
		t.Fatal(err)
	}
	if free > 64 {
		t.Fatalf("回收后仍残留 %d 个空闲页：循环没有收敛到 freelist 清空", free)
	}

	after := tr.indexBytes()
	if after > grown/4 {
		t.Fatalf("删除后索引仍占 %d 字节（删除前 %d）", after, grown)
	}
	// Every body is gone, so the file must also be far smaller than the payload
	// that was written — this is the disk-space outcome the leak was about.
	if after > 8<<20 {
		t.Fatalf("清除 30MB 正文后索引仍有 %d 字节", after)
	}
}

// TestReclaimConvergesOnManyHostsDeletion repeats the deletion against several
// hosts so the freed pages accumulate between calls: the second and third
// deletions must keep reclaiming on their own, not only the first one.
func TestReclaimConvergesOnManyHostsDeletion(t *testing.T) {
	tr, _ := openTraffic(t)
	if !tr.incrementalVacuum {
		t.Skip("索引库未启用增量回收")
	}
	for round := 0; round < 3; round++ {
		host := "repeat" + string(rune('a'+round)) + ".example.com"
		bulkRecord(tr, host, 80, 256*1024)
		if _, err := tr.DeleteHostsExact([]string{host}); err != nil {
			t.Fatal(err)
		}
		tr.reaping.Wait()
		var free int
		if err := tr.DB().QueryRow(`PRAGMA freelist_count`).Scan(&free); err != nil {
			t.Fatal(err)
		}
		if free > 64 {
			t.Fatalf("第 %d 轮删除后残留 %d 个空闲页", round+1, free)
		}
	}
}

// TestReclaimKeepsRecordingDuringBackgroundPass is the non-blocking contract:
// reclamation drops the write lock between chunks, so recording must succeed
// while a reclamation is in flight. A body large enough to leave tens of
// thousands of free pages makes the pass long enough to overlap.
func TestReclaimKeepsRecordingDuringBackgroundPass(t *testing.T) {
	tr, _ := openTraffic(t)
	if !tr.incrementalVacuum {
		t.Skip("索引库未启用增量回收")
	}
	const host = "busy.example.com"
	bulkRecord(tr, host, 120, 256*1024)
	if _, err := tr.DeleteHostsExact([]string{host}); err != nil {
		t.Fatal(err)
	}
	// No reaping.Wait(): record() must interleave with the background pass.
	for i := 0; i < 20; i++ {
		tr.record(newFlow("live.example.com", "GET", "/live", nil,
			[]byte(strings.Repeat("live traffic ", 200))))
	}
	tr.reaping.Wait()
	if n, err := tr.Count(); err != nil || n != 20 {
		t.Fatalf("回收期间录制 Count=(%d,%v)，应为 (20,nil)", n, err)
	}
}

// txtDoc is indexable text of roughly the given size: the production index is
// dominated by the full-text part (72% of a 3.9GB file), so a test that only
// writes binary bodies would never exercise the side of the leak that matters.
func txtDoc(size int) []byte {
	const unit = "the quick brown fox jumps over the lazy dog 中文正文填充 "
	return []byte(strings.Repeat(unit, size/len(unit)+1))[:size]
}

// deleteRowsForTest removes a host's rows with the same statements the real
// deletion uses, but WITHOUT the reclamation it triggers. That separation is what
// lets a test observe the freelist a deletion leaves behind — the state every
// convergence assertion above and in reclaim_optimize_test.go is about.
func (tr *Traffic) deleteRowsForTest(host string) error {
	tr.wmu.Lock()
	defer tr.wmu.Unlock()
	tx, err := tr.db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback() //nolint:errcheck // no-op once committed
	if _, err := tr.deleteWhere(tx, `host=?`, host); err != nil {
		return err
	}
	return tx.Commit()
}
