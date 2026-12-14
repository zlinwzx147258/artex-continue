package tool

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
)

// F152 — two tool-execution defects found in production transcripts.
//
// Bug 1: exec.Cmd.Dir was set to the agent's task working directory, and that
// subtree is removed when the task is deleted (server.stageTaskFiles renames
// <workDir>/tasks/<taskID> away) while a planner/worker turn can still be in
// flight. The child then died at chdir and the model was handed a bare
// `[failed to run: chdir <path>: The system cannot find the file specified.]`
// with no hint that the engine, not the command, was at fault.
//
// Bug 2: on Windows shellCmd() runs commands through PowerShell, which treats
// `2>/dev/null` as a redirect to the FILE <drive>:\dev\null. The model writes
// POSIX redirects by habit, so every such call failed with an error that reads
// like a missing directory on disk.
//
// Both fixes refuse the command and explain it, rather than silently running it
// somewhere else or rewriting the text — see workingDirForExec and
// windowsDevNullNotice for why.

func bashCall(t *testing.T, tc *ToolContext, command string) Result {
	t.Helper()
	raw, _ := json.Marshal(map[string]any{"command": command})
	res, err := NewBash().Call(context.Background(), raw, tc)
	if err != nil {
		t.Fatalf("Bash.Call returned a transport error: %v", err)
	}
	return res
}

// F152 red/green: before the fix this returned "failed to run: chdir ..." and
// the command never executed; now it is refused with the cause named.
func TestF152MissingWorkingDirIsExplainedNotChdirFailed(t *testing.T) {
	gone := filepath.Join(t.TempDir(), "task-42-cleaned-up")
	if err := os.MkdirAll(gone, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.RemoveAll(gone); err != nil {
		t.Fatal(err)
	}

	for _, name := range []string{"sync", "managed"} {
		t.Run(name, func(t *testing.T) {
			tc := &ToolContext{WorkingDir: gone}
			if name == "managed" {
				tc.Tasks = newTestManager(t)
			}
			res := bashCall(t, tc, "echo SHOULD_NOT_RUN")
			out := res.Flatten()

			if !res.IsError {
				t.Fatalf("expected an error result, got success: %q", out)
			}
			if strings.Contains(out, "failed to run") || strings.Contains(out, "chdir") {
				t.Errorf("still leaking the raw exec chdir error: %q", out)
			}
			if !strings.Contains(out, gone) {
				t.Errorf("error does not name the missing directory %q: %q", gone, out)
			}
			if !strings.Contains(out, "不存在") {
				t.Errorf("error does not state the directory is gone: %q", out)
			}
			// The command must not have run anywhere: no fallback execution.
			if strings.Contains(out, "SHOULD_NOT_RUN") {
				t.Errorf("command output present, so it ran despite the missing dir: %q", out)
			}
		})
	}
}

// The refusal must not be a bare "no": the model needs a directory it can
// actually retry in. For a per-task working dir that is the surviving task
// workspace; elsewhere there is nothing to offer but the instruction.
func TestF152MissingWorkingDirNamesAUsableRetry(t *testing.T) {
	root := t.TempDir()
	workspace := filepath.Join(root, "tasks", "42")
	if err := os.MkdirAll(workspace, 0o755); err != nil {
		t.Fatal(err)
	}
	// A worker's per-intent dir under the workspace — deleted, as the task delete
	// renames the whole <tasks>/<taskID> subtree.
	intentDir := filepath.Join(workspace, "i7")
	if err := os.MkdirAll(intentDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.RemoveAll(intentDir); err != nil {
		t.Fatal(err)
	}

	out := bashCall(t, &ToolContext{WorkingDir: intentDir}, "echo hi").Flatten()
	if !strings.Contains(out, workspace) {
		t.Errorf("error should point at the surviving task workspace %q, got: %q", workspace, out)
	}

	// No task-shaped parent: the hint must not invent one.
	plain := filepath.Join(root, "not-a-task-dir")
	if err := os.MkdirAll(plain, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.RemoveAll(plain); err != nil {
		t.Fatal(err)
	}
	out = bashCall(t, &ToolContext{WorkingDir: plain}, "echo hi").Flatten()
	if strings.Contains(out, "tasks") {
		t.Errorf("error invented a task workspace that does not exist: %q", out)
	}
	if !strings.Contains(out, "重试") {
		t.Errorf("error gives no usable retry instruction: %q", out)
	}
}

// The happy path must be untouched by the new guard: a command in a real dir
// still runs, and relative paths still resolve against it.
func TestF152ExistingWorkingDirStillRuns(t *testing.T) {
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "marker.txt"), []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}
	res := bashCall(t, &ToolContext{WorkingDir: dir}, "echo RAN")
	if res.IsError || !strings.Contains(res.Flatten(), "RAN") {
		t.Fatalf("command in an existing dir should still run: isErr=%v out=%q", res.IsError, res.Flatten())
	}
	// WorkingDir empty means "inherit the process CWD", as before.
	res = bashCall(t, &ToolContext{}, "echo INHERITED")
	if res.IsError || !strings.Contains(res.Flatten(), "INHERITED") {
		t.Fatalf("empty WorkingDir should inherit the process CWD: isErr=%v out=%q", res.IsError, res.Flatten())
	}
}

// A path that exists but is a file is a distinct, real error — it must not be
// reported as the "cleaned up task directory" condition.
func TestF152WorkingDirIsAFileIsNotMisreported(t *testing.T) {
	dir := t.TempDir()
	file := filepath.Join(dir, "not-a-dir")
	if err := os.WriteFile(file, []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}
	out := bashCall(t, &ToolContext{WorkingDir: file}, "echo hi").Flatten()
	if !strings.Contains(out, "不是目录") {
		t.Errorf("expected a not-a-directory error, got: %q", out)
	}
	if strings.Contains(out, "已被删除或清理") {
		t.Errorf("a file must not be reported as a cleaned-up task directory: %q", out)
	}
}

// The background/Monitor chdir path is the same defect (task.go Spawn): it must
// fail closed too, not hand back a task that instantly dies.
func TestF152SpawnRefusesMissingWorkingDir(t *testing.T) {
	m := newTestManager(t)
	gone := filepath.Join(t.TempDir(), "gone")
	if err := os.MkdirAll(gone, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.RemoveAll(gone); err != nil {
		t.Fatal(err)
	}
	_, err := m.Spawn(SpawnSpec{Command: "echo hi", Kind: KindBash, WorkingDir: gone})
	if err == nil {
		t.Fatal("Spawn should refuse a missing working dir")
	}
	if !strings.Contains(err.Error(), "不存在") {
		t.Errorf("Spawn error should explain the missing dir, got: %v", err)
	}
	// No half-created task may be left behind for the model to read.
	if list := m.List(); len(list) != 0 {
		t.Errorf("refused Spawn left %d task(s) registered: %+v", len(list), list)
	}
}

// Bug 2 detector: only a real redirect INTO /dev/null counts. Literal uses are
// legitimate commands and must stay runnable.
func TestF152DevNullRedirectDetection(t *testing.T) {
	redirects := []string{
		"ls -la /d/srv 2>/dev/null || echo x", // the production shape
		"ls -la /d/srv 2>/dev/null",
		"cmd >/dev/null",
		"cmd >>/dev/null",
		"cmd &>/dev/null",
		"python x.py 2>/dev/null",
		"cmd 2>&1 >/dev/null",
		"cmd 2> /dev/null",
		"echo a2>/dev/null",
	}
	for _, c := range redirects {
		if !hasDevNullRedirect(c) {
			t.Errorf("should be detected as a /dev/null redirect: %q", c)
		}
	}

	notRedirects := []string{
		`echo "/dev/null"`,
		`grep -n '/dev/null' notes.txt`,
		"cat /dev/null",
		"ls /dev/null",
		"cmd >/dev/nullx",
		"echo done",
		`echo "quoted 2>/dev/null here"`,
		`echo 'it''s 2>/dev/null'`,
		`echo \">/dev/null\"`,
	}
	for _, c := range notRedirects {
		if hasDevNullRedirect(c) {
			t.Errorf("false positive — this must stay runnable: %q", c)
		}
	}
}

// On Windows the notice must be actionable (name $null / NUL / the `||`
// problem); off Windows the same command is perfectly valid and must be left
// alone, since the platform wrapper is the only platform-specific part.
func TestF152DevNullNoticePerPlatform(t *testing.T) {
	const posix = "ls -la /d/srv 2>/dev/null || echo FALLBACK"
	notice := windowsDevNullNotice(posix)

	if runtime.GOOS != "windows" {
		if notice != "" {
			t.Fatalf("non-Windows must not refuse a valid /dev/null redirect: %q", notice)
		}
		return
	}
	for _, want := range []string{"$null", "NUL", "未被运行", "&&"} {
		if !strings.Contains(notice, want) {
			t.Errorf("notice should mention %q, got: %q", want, notice)
		}
	}
	// The literal use is not a redirect, so it must not be refused even here.
	if got := windowsDevNullNotice(`echo "/dev/null"`); got != "" {
		t.Errorf("literal /dev/null must not be refused: %q", got)
	}
}

// End-to-end on Windows: the command is refused before execution instead of
// failing with PowerShell's "Could not find a part of the path". On POSIX the
// identical command must still run and reach the fallback.
func TestF152DevNullCommandEndToEnd(t *testing.T) {
	dir := t.TempDir()
	command := "ls -la /definitely-not-here 2>/dev/null || echo FALLBACK_RAN"
	res := bashCall(t, &ToolContext{WorkingDir: dir}, command)
	out := res.Flatten()

	if runtime.GOOS != "windows" {
		if res.IsError {
			t.Fatalf("POSIX should run this command: %q", out)
		}
		if !strings.Contains(out, "FALLBACK_RAN") {
			t.Errorf("POSIX should reach the fallback, got: %q", out)
		}
		return
	}
	if !res.IsError {
		t.Fatalf("Windows should refuse /dev/null rather than run it: %q", out)
	}
	// The notice quotes PowerShell's own message on purpose, so the model can
	// recognise the error it kept seeing; what must not happen is the engine
	// RUNNING the command and relaying that error as the real outcome.
	if !strings.Contains(out, "$null") {
		t.Errorf("refusal should name the PowerShell equivalent: %q", out)
	}
	if strings.Contains(out, "FALLBACK_RAN") {
		t.Errorf("command ran despite the refusal: %q", out)
	}
	if strings.Contains(out, "exit code") {
		t.Errorf("refusal should not carry an exit code (the command never ran): %q", out)
	}
}

// The model is told which shell it actually has (F152): on Windows the prompt
// must warn about /dev/null and about &&/||, which PowerShell 5.1 rejects.
func TestF152BashPromptNamesWindowsShell(t *testing.T) {
	p := NewBash().Prompt()
	if runtime.GOOS != "windows" {
		return
	}
	for _, want := range []string{"PowerShell", "$null", "&&"} {
		if !strings.Contains(p, want) {
			t.Errorf("Windows Bash prompt should mention %q; prompt=%q", want, p)
		}
	}
}
