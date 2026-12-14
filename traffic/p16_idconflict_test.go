package traffic

import (
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"
)

// exchangeIDs returns every recorded id, ascending.
func exchangeIDs(t *testing.T, tr *Traffic) []string {
	t.Helper()
	rows, err := tr.DB().Query(`SELECT id FROM exchanges ORDER BY id`)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	var out []string
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			t.Fatal(err)
		}
		out = append(out, id)
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
	return out
}

// TestRecordIDsSurviveSequenceWrap is the deterministic guard for the evidence-loss
// bug. The old id was "unix-second + seq%10000", so two captures whose sequence
// numbers differ by exactly 10000 — a process restart within one second, or a busy
// second — produced the SAME id, and record's INSERT OR REPLACE silently replaced
// the first exchange. Forcing the sequence here reproduces that wrap without
// needing a real 10k/s burst.
func TestRecordIDsSurviveSequenceWrap(t *testing.T) {
	tr, _ := openTraffic(t)
	startMS := time.Now().UnixMilli()

	tr.seq.Store(9999) // next Add(1) = 10000 -> "%10000" == 0 under the old scheme
	tr.record(newFlow("wrap.example.com", "GET", "/first", nil, []byte("first")))
	tr.seq.Store(19999) // next Add(1) = 20000 -> also 0 under the old scheme
	tr.record(newFlow("wrap.example.com", "GET", "/second", nil, []byte("second")))

	ids := exchangeIDs(t, tr)
	if len(ids) != 2 {
		t.Fatalf("ids=%v, want 2 rows (the second capture overwrote the first)", ids)
	}
	if ids[0] == ids[1] {
		t.Fatalf("colliding ids %q", ids[0])
	}
	// The first field is the capture millisecond; a second-granularity id (the old
	// format) would sit far below the millisecond clock and could not order against
	// the rows this version writes.
	for _, id := range ids {
		field, _, ok := strings.Cut(id, "-")
		if !ok {
			t.Fatalf("id %q lost the timestamp-sequence shape", id)
		}
		ms, err := strconv.ParseInt(field, 10, 64)
		if err != nil {
			t.Fatalf("id %q timestamp: %v", id, err)
		}
		if ms < startMS {
			t.Fatalf("id %q timestamp %d is not millisecond-granular (start %d)", id, ms, startMS)
		}
	}
}

// TestRecordIDsUniqueUnderVolume keeps a volume check alongside the wrap guard: a
// real burst must never shrink the row count.
func TestRecordIDsUniqueUnderVolume(t *testing.T) {
	tr, _ := openTraffic(t)
	const captures = 4000
	for i := 0; i < captures; i++ {
		tr.record(newFlow("burst.example.com", "GET", fmt.Sprintf("/item/%d", i), nil, []byte("ok")))
	}
	var rows, distinct int
	if err := tr.DB().QueryRow(`SELECT COUNT(*), COUNT(DISTINCT id) FROM exchanges`).Scan(&rows, &distinct); err != nil {
		t.Fatal(err)
	}
	if rows != captures || distinct != captures {
		t.Fatalf("rows=%d distinct=%d, want %d unique rows", rows, distinct, captures)
	}
}

// TestRecordIDsUniqueAcrossConcurrentRecords covers the shared sequence: ids must
// stay unique however the sequence numbers and clock readings interleave.
func TestRecordIDsUniqueAcrossConcurrentRecords(t *testing.T) {
	tr, _ := openTraffic(t)
	const writers, each = 8, 250
	var wg sync.WaitGroup
	for w := 0; w < writers; w++ {
		wg.Add(1)
		go func(w int) {
			defer wg.Done()
			for i := 0; i < each; i++ {
				tr.record(newFlow("conc.example.com", "GET", fmt.Sprintf("/w%d/%d", w, i), nil, []byte("ok")))
			}
		}(w)
	}
	wg.Wait()
	var rows, distinct int
	if err := tr.DB().QueryRow(`SELECT COUNT(*), COUNT(DISTINCT id) FROM exchanges`).Scan(&rows, &distinct); err != nil {
		t.Fatal(err)
	}
	if rows != writers*each || distinct != rows {
		t.Fatalf("rows=%d distinct=%d, want %d unique rows", rows, distinct, writers*each)
	}
}

// TestExportHostsAllBlankHosts checks the empty-IN-list fix: whitespace-only hosts
// used to build "host IN ()", which SQLite rejects as a syntax error.
func TestExportHostsAllBlankHosts(t *testing.T) {
	tr, _ := openTraffic(t)
	tr.record(newFlow("blank.example.com", "GET", "/x", nil, []byte("ok")))
	count, err := tr.ExportHosts([]string{"   ", "\t", ""}, t.TempDir())
	if err != nil {
		t.Fatalf("ExportHosts with blank hosts: %v", err)
	}
	if count != 0 {
		t.Fatalf("ExportHosts count=%d, want 0 (blank hosts must not export)", count)
	}
}

// TestExportHostsBlankHostsMixedWithReal keeps the non-empty case honest: a blank
// entry must be ignored, not turned into a match on every host.
func TestExportHostsBlankHostsMixedWithReal(t *testing.T) {
	tr, _ := openTraffic(t)
	tr.record(newFlow("real.example.com", "GET", "/x", nil, []byte("ok")))
	tr.record(newFlow("other.example.com", "GET", "/y", nil, []byte("ok")))
	dir := t.TempDir()
	count, err := tr.ExportHosts([]string{"  ", "real.example.com"}, dir)
	if err != nil || count != 1 {
		t.Fatalf("ExportHosts count=%d err=%v, want 1", count, err)
	}
	raw, err := os.ReadFile(filepath.Join(dir, "traffic.json"))
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(raw), "real.example.com") || strings.Contains(string(raw), "other.example.com") {
		t.Fatalf("archive hosts wrong: %s", raw)
	}
}
