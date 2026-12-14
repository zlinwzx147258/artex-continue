//go:build windows

package server

import (
	"os"
	"path/filepath"
	"testing"
)

// R73 — red/green for the two Windows disk-probe defects ocr reported (E-2, E-3) and
// that I confirmed verbatim against the reviewed commit 638dfbd.

// E-2: the volume key must be a VOLUME identifier, not a directory path, so that
// every category on one physical volume maps to the same key (diskGuard merges by
// it). The old fallback returned filepath.Clean(path) for a relative path.
//
// RED (old behaviour): diskVolumeKey("pgdata") == "pgdata" while an absolute sibling
// on the same volume yields "H:" (or "C:" here) → two keys for one volume.
func TestR73VolumeKeyIsVolumeNotDirectory(t *testing.T) {
	root := t.TempDir() // absolute, on a real volume
	absKey := diskVolumeKey(root)
	t.Logf("absolute path %q -> key %q", root, absKey)

	// A relative entry is exactly what diskguard_paths allows (diskParseConfig only
	// trims; diskResolveExisting returns it as-is when it exists).
	//
	// Compare like with like: "." must resolve to whatever volume the CWD is on, so
	// the expectation is the volume of the CWD's absolute form (the temp dir may sit
	// on a different drive, so it is NOT the reference here).
	cwd, err := os.Getwd()
	if err != nil {
		t.Fatalf("getwd: %v", err)
	}
	wantKey := diskVolumeKey(cwd)
	relKey := diskVolumeKey(".")
	t.Logf("relative path %q -> key %q ; cwd %q -> key %q", ".", relKey, cwd, wantKey)

	if relKey == "." || relKey == "" {
		t.Errorf("RED->GREEN FAIL: relative path still yields the directory-ish key %q", relKey)
	}
	if relKey != wantKey {
		t.Errorf("GREEN FAIL: relative path key %q != cwd key %q for the same volume",
			relKey, wantKey)
	}

	// The reported failure mode, stated directly: a relative entry must not produce a
	// bare directory name as its key.
	bad := filepath.Clean("pgdata")
	if diskVolumeKey("pgdata") == bad {
		t.Errorf("GREEN FAIL: diskVolumeKey(%q) still returns the directory path %q", "pgdata", bad)
	} else {
		t.Logf("GREEN: diskVolumeKey(%q)=%q (not the directory path %q)",
			"pgdata", diskVolumeKey("pgdata"), bad)
	}
}

// E-2 integration check: the assertion must exercise diskProbeVolume itself, not just
// the helper — otherwise restoring the old code would not turn the test red (a green
// test that cannot fail proves nothing).
func TestR73ProbeVolumeKeyIsVolumeNotDirectory(t *testing.T) {
	cwd, err := os.Getwd()
	if err != nil {
		t.Fatalf("getwd: %v", err)
	}
	resAbs, err := diskProbeVolume(cwd)
	if err != nil {
		t.Skipf("diskProbeVolume unsupported here: %v", err)
	}
	resRel, err := diskProbeVolume(".")
	if err != nil {
		t.Skipf("diskProbeVolume(\".\") unsupported here: %v", err)
	}
	t.Logf("diskProbeVolume(%q).volume = %q", cwd, resAbs.volume)
	t.Logf("diskProbeVolume(%q).volume = %q", ".", resRel.volume)

	if resRel.volume == "." || resRel.volume == "" {
		t.Errorf("GREEN FAIL: diskProbeVolume(\".\") returned directory-ish key %q", resRel.volume)
	}
	if resRel.volume != resAbs.volume {
		t.Errorf("GREEN FAIL: same volume, two keys: %q (abs) vs %q (rel)",
			resAbs.volume, resRel.volume)
	}
	t.Logf("GREEN: both probes of one volume report the single key %q", resAbs.volume)
}

// E-3: free bytes must not be reported as 0 when the volume still has space and the
// per-caller figure is the one that is zero (exhausted thread/user disk quota) —
// otherwise diskUsedPctOf computes 100% and trips critical. Unix already guards this.
//
// RED (old behaviour): free was always freeToCaller, so (0, totalFree>0) -> free=0.
func TestR73FreeFallsBackWhenCallerQuotaExhausted(t *testing.T) {
	const totalFree = 5 << 30 // volume still has 5 GiB free

	// The quota-exhausted case ocr named.
	got := diskPickFree(0, totalFree)
	if got == 0 {
		t.Errorf("RED->GREEN FAIL: free=0 reported although the volume has %d bytes free", totalFree)
	} else {
		t.Logf("GREEN: (freeToCaller=0, totalFree=%d) -> free=%d (no false 100%% full)", totalFree, got)
	}
	if pct := diskUsedPctOf(100<<30, got); pct >= 100 {
		t.Errorf("GREEN FAIL: used pct %.1f would still trip critical", pct)
	} else {
		t.Logf("GREEN: used_pct=%.1f (not 100) for a non-full volume", diskUsedPctOf(100<<30, got))
	}

	// A real per-caller value must NOT be overridden by the volume-wide figure:
	// the Unix guard only replaces a zero, and so must this one.
	if got := diskPickFree(1<<30, totalFree); got != 1<<30 {
		t.Errorf("REGRESSION: real freeToCaller=1GiB was overridden by totalFree: got %d", got)
	} else {
		t.Logf("GREEN: a real freeToCaller value is preserved (no over-relaxation)")
	}

	// Genuinely full volume stays 0/full.
	if got := diskPickFree(0, 0); got != 0 {
		t.Errorf("REGRESSION: a genuinely full volume must report free=0, got %d", got)
	} else {
		t.Logf("GREEN: a genuinely full volume still reports free=0")
	}
}
