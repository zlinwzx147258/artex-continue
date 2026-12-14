package server

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
)

// F38: chat uploads used to Stat a candidate name and only then os.Create it, so two
// concurrent uploads of the same filename both picked the same destination and the
// second create truncated the first file (interleaved bodies, corrupted attachment).
// claimUploadPath must make check-and-claim a single O_EXCL syscall: every concurrent
// caller gets its OWN path and the bytes it wrote are exactly the bytes on disk.
func TestClaimUploadPathIsAtomicUnderConcurrency(t *testing.T) {
	dir := t.TempDir()
	const n = 24

	paths := make([]string, n)
	bodies := make([]string, n)
	errs := make([]error, n)

	var wg sync.WaitGroup
	for i := range n {
		wg.Add(1)
		go func() {
			defer wg.Done()
			f, err := claimUploadPath(dir, "same.txt")
			if err != nil {
				errs[i] = err
				return
			}
			paths[i] = f.Name()
			// Distinct, self-identifying payload: any truncation or interleaving
			// shows up as a mismatching file body below.
			bodies[i] = strings.Repeat(fmt.Sprintf("[%02d]", i), 4096)
			_, werr := f.WriteString(bodies[i])
			if cerr := f.Close(); werr == nil {
				werr = cerr
			}
			errs[i] = werr
		}()
	}
	wg.Wait()

	seen := map[string]int{}
	for i := range n {
		if errs[i] != nil {
			t.Fatalf("claim %d failed: %v", i, errs[i])
		}
		if prev, dup := seen[paths[i]]; dup {
			t.Fatalf("claims %d and %d share the path %s — TOCTOU not closed", prev, i, paths[i])
		}
		seen[paths[i]] = i
		got, err := os.ReadFile(paths[i])
		if err != nil {
			t.Fatalf("read %s: %v", paths[i], err)
		}
		if string(got) != bodies[i] {
			t.Fatalf("content of %s was clobbered: got %d bytes, want %d", paths[i], len(got), len(bodies[i]))
		}
	}
	// The claims must cover exactly the plain name plus same-1..same-(n-1); any
	// other distribution means a candidate was reused or skipped.
	want := map[string]bool{filepath.Join(dir, "same.txt"): true}
	for i := 1; i < n; i++ {
		want[filepath.Join(dir, fmt.Sprintf("same-%d.txt", i))] = true
	}
	for p := range seen {
		if !want[p] {
			t.Fatalf("unexpected claim path %s", p)
		}
		delete(want, p)
	}
	if len(want) != 0 {
		t.Fatalf("names never claimed: %v", want)
	}
}

// Over-long names can never be created, so the claim must fail fast instead of
// probing forever (the caller holds a task-delete barrier while it runs).
func TestClaimUploadPathRejectsOverlongName(t *testing.T) {
	dir := t.TempDir()
	long := strings.Repeat("a", maxUploadNameBytes+1)
	if _, err := claimUploadPath(dir, long); err == nil {
		t.Fatal("accepted an over-long filename")
	}
	if _, err := uniqueUploadPath(dir, long); err == nil {
		t.Fatal("uniqueUploadPath accepted an over-long filename")
	}
}

// A real error (here: the directory does not exist) must be returned as-is, not
// mistaken for "name taken" and retried 10000 times.
func TestClaimUploadPathReturnsRealErrors(t *testing.T) {
	if _, err := claimUploadPath(filepath.Join(t.TempDir(), "missing-dir"), "a.txt"); err == nil {
		t.Fatal("expected an error for a missing directory")
	}
}
