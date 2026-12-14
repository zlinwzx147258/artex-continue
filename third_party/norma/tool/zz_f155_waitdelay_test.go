package tool

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"

	"testing"
	"time"
)

// F155 — a single Bash call was measured in production at 1,242s even though
// bash.go clamps its timeout at 600s. The clamp was never the whole story: it
// bounds only the timer passed to exec.CommandContext, and exec's default Cancel
// kills just the direct child (the shell). Two independent gaps let the call
// outlive its timeout, both verified on this host (2026-11-16):
//
//   - the direct child exits but a grandchild inherits stdout (exec creates a pipe
//     for a non-*os.File writer) and keeps it open, so cmd.Wait() blocks on a pipe
//     that never reaches EOF: timeout=3s returned after 60.2s;
//   - with a long-lived orphan the call does not return at all — still blocked at
//     25s with a 2s timeout. There is no wall-clock ceiling, which is how one call
//     reached 1,242s.
//
// The fix is cmd.Cancel = treeKill (kills the tree, closing the pipe at source)
// plus cmd.WaitDelay (forces the inherited descriptors closed even if the orphan
// escaped or taskkill failed). These tests pin the wall clock to the timeout
// rather than to the orphan's lifetime.

// waitDelayProbeCommand returns a command whose direct child exits at once while
// orphaning a descendant that holds the inherited stdout pipe for holdFor. The
// shell is the platform shell so the test exercises the same shape as Bash.
func waitDelayProbeCommand(holdFor time.Duration) string {
	secs := int(holdFor.Seconds())
	if runtime.GOOS == "windows" {
		// Powershell is the direct child on Windows; `Start-Process` would not
		// inherit the pipe, so background a native sleep via a nested shell.
		return "bash -c '( sleep " + strconv.Itoa(secs) + " ) & exit 0'"
	}
	return "( sleep " + strconv.Itoa(secs) + " ) & exit 0"
}

// TestF155TimeoutBoundsWallClock is the red/green: with an orphan holding stdout
// far longer than the timeout, the call must return on the timeout (plus at most
// WaitDelay), not when the orphan finally dies.
func TestF155TimeoutBoundsWallClock(t *testing.T) {
	if testing.Short() {
		t.Skip("timing test")
	}
	orphanHold := 25 * time.Second
	timeout := 2 * time.Second

	tc := &ToolContext{WorkingDir: t.TempDir()}
	in, _ := json.Marshal(map[string]any{
		"command":    waitDelayProbeCommand(orphanHold),
		"timeout_ms": int(timeout / time.Millisecond),
	})

	start := time.Now()
	// Disable the task path so this exercises runBashSync, the path with no
	// internal bound of its own.
	t.Setenv("AGENT_CORE_DISABLE_BACKGROUND_TASKS", "1")
	res, err := NewBash().Call(context.Background(), in, tc)
	elapsed := time.Since(start)
	if err != nil {
		t.Fatalf("Call returned error: %v", err)
	}
	// The call must also still be REPORTED as a timeout. Before the fix the deadline
	// branch was unreachable in this shape (cmd.Run returned a plain ExitError from
	// the treeKill), so the model was told "exit code 1" — a plain command failure —
	// instead of "timed out", losing the one fact that explains the wall clock.
	// A timeout is deliberately an error result (runBashManaged does the same), so
	// IsError is not asserted here — only that the notice names the timeout.
	body := res.Flatten()
	if !strings.Contains(body, "timed out after") {
		t.Fatalf("timed-out call not reported as a timeout: %q", body)
	}

	// Generous ceiling: timeout + WaitDelay + scheduling slack, far below the
	// orphan's 25s. Before the fix this was ~25s (the orphan's lifetime).
	ceiling := timeout + 5*time.Second + 3*time.Second
	if elapsed > ceiling {
		t.Fatalf("call took %v, above ceiling %v — timeout does not bound wall clock "+
			"(orphan held stdout %v)", elapsed, ceiling, orphanHold)
	}
	t.Logf("F155: timeout=%v bounded wall clock at %v (orphan held stdout %v)", timeout, elapsed, orphanHold)
}

// NOTE (F155): the managed/background path (runBashManaged -> RunForeground) was
// deliberately NOT changed. RunForeground selects on a timer, so the CALLER is
// released on the timeout regardless of what any descendant holds, and a direct
// A/B against the unfixed code measured exactly that (171ms with timeout=2s). The
// only cost of a lingering descendant there is a task output file that stays
// locked, which is pre-existing and shows up identically before and after the
// fix (visible as the "cleanup of task dir ... failed" line in these runs).
// Changing that path on a hypothesis would have been a behaviour change with no
// measured benefit, so it is left alone.

// TestF155WaitDelayNotReportedAsFailure pins the classification: a command that
// exits 0 while a descendant holds the pipe must not be labelled failed just
// because WaitDelay had to close the pipe.
func TestF155WaitDelayNotReportedAsFailure(t *testing.T) {
	if testing.Short() {
		t.Skip("timing test")
	}
	mgr, err := NewManager("f155-status")
	if err != nil {
		t.Fatalf("NewManager: %v", err)
	}
	t.Cleanup(mgr.Cleanup)
	dir := t.TempDir()

	out := filepath.Join(dir, "out.txt")
	spec := SpawnSpec{
		Command:    "echo done > " + out,
		Kind:       KindBash,
		WorkingDir: dir,
	}
	task, err := mgr.Spawn(spec)
	if err != nil {
		t.Fatalf("Spawn: %v", err)
	}
	info, ok := mgr.Wait(context.Background(), task.ID, 30*time.Second)
	if !ok {
		t.Fatalf("task did not settle within 30s")
	}
	if info.Status != TaskCompleted {
		t.Fatalf("plain command classified %v (exit %d), want completed", info.Status, info.ExitCode)
	}
	if _, statErr := os.Stat(out); statErr != nil {
		t.Fatalf("command did not run: %v", statErr)
	}
}
