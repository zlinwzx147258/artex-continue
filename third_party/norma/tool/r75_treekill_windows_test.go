//go:build windows

package tool

import (
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"
)

// R75 probe — task_windows.go treeKill discarded the taskkill error and had no
// fallback. The review claim: when `taskkill` cannot be resolved (not on PATH in
// a slim/restricted image, or blocked by EDR) the process survives while the
// caller records the task as stopped, so reapTasks times out and Cleanup fails to
// remove the session directory.
//
// The failure is constructed deterministically by emptying PATH for the duration
// of the treeKill call, then asking Windows whether the process is still alive.
// This asserts the DESIRED behaviour, so it fails on the pre-fix code and passes
// after the fallback is added.
func TestR75TreeKillWindowsFallsBackWhenTaskkillMissing(t *testing.T) {
	cmd := exec.Command("cmd", "/c", "ping -n 60 127.0.0.1 > nul")
	setDetached(cmd)
	if err := cmd.Start(); err != nil {
		t.Fatalf("start: %v", err)
	}
	pid := cmd.Process.Pid

	sys32 := filepath.Join(os.Getenv("SystemRoot"), "System32")
	// Always reap, using absolute paths so cleanup never depends on PATH.
	defer func() {
		_ = exec.Command(filepath.Join(sys32, "taskkill.exe"), "/T", "/F", "/PID", strconv.Itoa(pid)).Run()
		if p, err := os.FindProcess(pid); err == nil {
			_ = p.Kill()
		}
		_, _ = cmd.Process.Wait()
	}()

	waitR75Alive(t, sys32, pid, 3*time.Second)

	// Make `taskkill` unresolvable, then kill the tree.
	old := os.Getenv("PATH")
	_ = os.Setenv("PATH", "")
	treeKill(cmd.Process)
	_ = os.Setenv("PATH", old)

	if r75Alive(sys32, pid) {
		t.Errorf("GREEN FAIL: treeKill returned with taskkill unresolvable and child %d is STILL RUNNING — "+
			"the task is reported stopped while the process keeps writing its output file", pid)
		return
	}
	t.Logf("GREEN: treeKill terminated child %d even with taskkill unresolvable", pid)
}

func r75Alive(sys32 string, pid int) bool {
	out, err := exec.Command(filepath.Join(sys32, "tasklist.exe"),
		"/FI", "PID eq "+strconv.Itoa(pid), "/NH").Output()
	if err != nil {
		return false
	}
	// Decide by the presence of the PID *number*, not by tasklist's prose. The
	// "No tasks are running..." banner is localized (this host runs zh-CN, where
	// tasklist prints a Chinese banner), so matching the English text made this
	// helper report "alive" even for a PID that never existed — which turned the
	// product's correct degradation into a test failure (R93).
	//
	// /NH prints whitespace-aligned columns ("name  PID  session  mem"), so split
	// on whitespace rather than on any punctuation, and take the PID as the field
	// that parses as an integer equal to pid. Names may contain spaces, so
	// scanning every field is more robust than assuming a fixed column index.
	want := strconv.Itoa(pid)
	for _, f := range strings.Fields(string(out)) {
		if f == want {
			return true
		}
	}
	return false
}

func waitR75Alive(t *testing.T, sys32 string, pid int, d time.Duration) {
	t.Helper()
	deadline := time.Now().Add(d)
	for time.Now().Before(deadline) {
		if r75Alive(sys32, pid) {
			return
		}
		time.Sleep(50 * time.Millisecond)
	}
	t.Fatalf("child %d never appeared in tasklist", pid)
}
