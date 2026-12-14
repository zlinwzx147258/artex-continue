package tool

import (
	"context"
	"encoding/json"
	"strings"
	"testing"
	"time"
)

// R75 probe — the LS error message quotes the raw input instead of the directory
// actually listed, so the default (path omitted) case says "Error listing : ...".
func TestR75LSErrorNamesTheDirectory(t *testing.T) {
	dir := t.TempDir()
	// Relative to a working dir that does NOT contain it, so ReadDir fails.
	tc := &ToolContext{WorkingDir: dir}
	res, err := runLS(context.Background(), json.RawMessage(`{"path":"no-such-subdir"}`), tc)
	if err != nil {
		t.Fatalf("ls: %v", err)
	}
	t.Logf("with path: %q", res.Flatten())
	// Now the default-path case.
	bad := &ToolContext{WorkingDir: dir + string(pathSep()) + "definitely-missing"}
	res2, _ := runLS(context.Background(), json.RawMessage(`{}`), bad)
	msg := res2.Flatten()
	t.Logf("default path: %q", msg)
	if strings.Contains(msg, "listing :") || strings.HasSuffix(strings.TrimSpace(msg), "listing :") {
		t.Errorf("RED: error message has an empty path (quotes in.Path, not dir): %q", msg)
	}
}

// R75 probe — timeout_ms is unbounded model input multiplied into a Duration;
// values past ~9.22e12 ms wrap negative and make time.NewTimer fire at once, so
// block=true silently stops waiting.
func TestR75TaskOutputTimeoutDoesNotWrap(t *testing.T) {
	m := newTestManager(t)
	tc := &ToolContext{Tasks: m}
	task, err := m.Spawn(SpawnSpec{Command: shellCmdFor("sleep 5", "Start-Sleep -Seconds 5")})
	if err != nil {
		t.Fatalf("spawn: %v", err)
	}
	defer m.Kill(task.ID)
	start := time.Now()
	// 1e13 ms overflows int64 nanoseconds when multiplied by time.Millisecond.
	res, err := runTaskOutput(context.Background(),
		json.RawMessage(`{"task_id":"`+task.ID+`","block":true,"timeout_ms":10000000000000}`), tc)
	elapsed := time.Since(start)
	if err != nil {
		t.Fatalf("taskoutput: %v", err)
	}
	t.Logf("elapsed=%v res=%q", elapsed, firstLine(res.Flatten()))
	if elapsed < 300*time.Millisecond {
		t.Errorf("RED: block=true returned after %v with an overflowed timeout — "+
			"the caller cannot tell this from a completed task", elapsed)
		return
	}
	t.Log("GREEN: the oversized timeout did not collapse into an immediate return")
}

// R75 probe — Wait's terminal flag is discarded, so a timed-out block=true is
// returned as an unqualified success and the header does not mark it.
func TestR75TaskOutputMarksIncompleteWait(t *testing.T) {
	m := newTestManager(t)
	tc := &ToolContext{Tasks: m}
	task, err := m.Spawn(SpawnSpec{Command: shellCmdFor("sleep 5", "Start-Sleep -Seconds 5")})
	if err != nil {
		t.Fatalf("spawn: %v", err)
	}
	defer m.Kill(task.ID)
	res, err := runTaskOutput(context.Background(),
		json.RawMessage(`{"task_id":"`+task.ID+`","block":true,"timeout_ms":300}`), tc)
	if err != nil {
		t.Fatalf("taskoutput: %v", err)
	}
	out := res.Flatten()
	t.Logf("result=%q", firstLine(out))
	if !res.IsError && !strings.Contains(out, "timed out") {
		t.Errorf("RED: the wait timed out but the result is an unmarked success — "+
			"a partial tail is presented as a complete read: %q", firstLine(out))
		return
	}
	t.Logf("GREEN: incomplete wait is signalled: %q", firstLine(out))
}

func quote(s string) string { b, _ := json.Marshal(s); return string(b) }
func pathSep() string       { return "/" }

func firstLine(s string) string {
	if i := strings.IndexByte(s, '\n'); i >= 0 {
		return s[:i]
	}
	return s
}
