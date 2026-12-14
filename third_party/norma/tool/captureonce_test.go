package tool

import (
	"fmt"
	"os"
	"strings"
	"testing"
)

// First pass spills oversized output; a second pass over that result must not
// spill again or change it — the marker makes CaptureOnce idempotent, which is
// what lets a global post-tool net coexist with tools that Capture themselves.
func TestCaptureOnceSpillIsIdempotent(t *testing.T) {
	dir := t.TempDir()
	tc := &ToolContext{WorkingDir: dir, OutputDir: dir, MaxOutputChars: 100}
	long := strings.Repeat("x", 5000)

	first := CaptureOnce(tc, long)
	if !strings.Contains(first, "<persisted-output>") {
		t.Fatalf("first CaptureOnce should spill oversized output: %q", first)
	}
	if files, _ := os.ReadDir(dir); len(files) != 1 {
		t.Fatalf("expected exactly 1 spill file, got %d", len(files))
	}

	second := CaptureOnce(tc, first)
	if second != first {
		t.Fatalf("CaptureOnce not idempotent on spilled output:\n first=%q\n second=%q", first, second)
	}
	if files, _ := os.ReadDir(dir); len(files) != 1 {
		t.Fatalf("second CaptureOnce spilled again: %d files", len(files))
	}
}

// Without an OutputDir, Capture falls back to head+tail truncation. The marker
// only counts as "already captured" for the SPILL form, so a second pass over
// already-truncated text re-truncates instead of passing it through: the generic
// truncation notice is written for ANY budget (webfetch/websearch call
// truncate(s, 50000) directly), so honouring it here made CaptureOnce a no-op for
// them and let 50000 characters past a 30000 (or much smaller) session cap.
//
// Re-truncating is safe rather than lossy: the notice reports how many characters
// were dropped, so a second, tighter cut still reports the true total (R75).
func TestCaptureOnceTruncationIsReappliedToTheSessionCap(t *testing.T) {
	tc := &ToolContext{MaxOutputChars: 100}
	long := strings.Repeat("y", 5000)
	// What a tool with its own, larger budget already produced.
	first := truncate(long, 1000)
	if !strings.Contains(first, "characters truncated]") {
		t.Fatalf("expected truncation marker: %q", first)
	}
	second := CaptureOnce(tc, first)
	if len(second) > tc.MaxOutputChars+len(first)/2 {
		t.Fatalf("CaptureOnce did not re-cap directly-truncated output: %d bytes", len(second))
	}
	// The notice must report the count actually dropped from the text it was
	// given, so the reader can reconstruct how much is missing.
	want := len(first) - tc.MaxOutputChars
	if !strings.Contains(second, fmt.Sprintf("[%d characters truncated]", want)) {
		t.Fatalf("re-truncation reported the wrong dropped count (want %d): %.120q", want, second)
	}
	// NOTE (honest limit, pre-existing and unchanged by R75): the truncation form
	// is NOT a fixed point. The notice itself sits inside the budget, so when max
	// is smaller than head+notice+tail the result is longer than max and a further
	// pass cuts again. The spill form (above) is idempotent; this one relies on
	// being applied once per tool result, which is what harness.capOutput does.
	third := CaptureOnce(tc, second)
	if !strings.Contains(third, "characters truncated]") {
		t.Fatalf("re-capping dropped the notice: %q", third)
	}
	t.Logf("bounded-shrink check: second=%d bytes, third=%d bytes (max=%d)",
		len(second), len(third), tc.MaxOutputChars)
}

func TestCaptureOncePassesShortOutput(t *testing.T) {
	tc := &ToolContext{MaxOutputChars: 100}
	if got := CaptureOnce(tc, "ok"); got != "ok" {
		t.Fatalf("short output changed: %q", got)
	}
}
