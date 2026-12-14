//go:build windows

package server

import (
	"os"
	"path/filepath"
	"testing"
)

// R73 — verify the R62-reported platform inconsistency in the disk-guard volume
// key empirically rather than by reading.
//
// R62 (OCR-REVIEW-R62 §3 b1-0) reported: diskguard_unix.go uses the *directory
// path* as the volume key (`volume: path`), while diskguard_windows.go derives a
// real volume identifier (`filepath.VolumeName`). Since diskGuard merges state by
// `states[res.volume]`, the same physical volume reached through several category
// paths becomes several entries on Unix (alerts not merged) and one entry on
// Windows. R62 marked it CONFIRMED but it was never fixed.
//
// This probe asserts only what is checkable on the current platform (Windows):
// the Windows probe must collapse different paths on one volume to a single key.
// On Unix the same assertion is expected to FAIL, which is the point.
func TestR73ProbeDiskVolumeKeyCollapsesPerVolume(t *testing.T) {
	root := t.TempDir()
	// Several distinct directory paths, all on the same volume.
	paths := []string{
		root,
		filepath.Join(root, "tasks"),
		filepath.Join(root, "transcripts"),
		filepath.Join(root, "traffic"),
	}
	for _, p := range paths {
		if err := os.MkdirAll(p, 0o755); err != nil {
			t.Fatalf("mkdir %s: %v", p, err)
		}
	}

	keys := map[string]int{}
	for _, p := range paths {
		res, err := diskProbeVolume(p)
		if err != nil {
			t.Skipf("diskProbeVolume(%s) unsupported here: %v", p, err)
		}
		keys[res.volume]++
		t.Logf("path=%-45s -> volume key=%q", p, res.volume)
	}

	t.Logf("distinct volume keys for 4 paths on ONE volume: %d", len(keys))
	if len(keys) != 1 {
		t.Errorf("PLATFORM INCONSISTENCY CONFIRMED on this platform: %d distinct volume keys "+
			"for paths on one volume %v — diskGuard merges by this key, so one volume is "+
			"reported as %d entries and its alerts do not merge", len(keys), keys, len(keys))
	} else {
		key := ""
		for k := range keys {
			key = k
		}
		t.Logf("GREEN on this platform: all paths collapsed to key %q (alerts merge)", key)
	}
}
