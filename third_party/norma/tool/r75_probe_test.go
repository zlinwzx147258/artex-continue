package tool

import (
	"context"
	"encoding/json"
	"testing"
	"time"
)

// R75 probe — the sleep tool's schema declares `required: []string{"seconds"}`,
// but ValidateInput's toStrings only accepts []any, so the requirement is
// silently dropped. Every other tool in this package uses []any.
func TestR75SleepRequiredIsEnforced(t *testing.T) {
	spec := NewSleep().InputSchema()
	err := ValidateInput(spec, json.RawMessage(`{}`))
	if err != nil {
		t.Logf("GREEN: missing required rejected: %v", err)
		return
	}
	t.Errorf("RED: ValidateInput accepted {} for a schema declaring seconds required — "+
		"a []string required list is silently ignored (raw=%#v)", spec["required"])
}

// R75 probe — runSleep returns a success result when the context is cancelled,
// while the harness marks interrupted tools as IsError=true. The two disagree, so
// a caller cannot tell "slept the full N seconds" from "was cut short".
func TestR75SleepInterruptIsAnError(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	go func() { time.Sleep(50 * time.Millisecond); cancel() }()
	res, err := runSleep(ctx, json.RawMessage(`{"seconds":30}`), nil)
	if err != nil {
		t.Fatalf("unexpected go error: %v", err)
	}
	if !res.IsError {
		t.Errorf("RED: interrupted sleep returned IsError=false (content=%q) — "+
			"indistinguishable from a completed wait", res.Content[0].Text)
		return
	}
	t.Logf("GREEN: interrupted sleep reported IsError=true: %q", res.Content[0].Text)
}

// R75 probe — runTaskStop discards the json.Unmarshal error, so malformed input
// is treated as "no task_id" and falls through to KillAll(), the widest-scope
// destructive branch. Peers (taskoutput/ls/monitor) all return the error.
func TestR75TaskStopMalformedInputDoesNotKillAll(t *testing.T) {
	m := newTestManager(t)
	tc := &ToolContext{Tasks: m}
	res, err := runTaskStop(context.Background(), json.RawMessage(`{"task_id":{"a":1}}`), tc)
	if err != nil {
		t.Fatalf("go error: %v", err)
	}
	if res.IsError {
		t.Logf("GREEN: malformed input reported as an error: %q", res.Content[0].Text)
		return
	}
	t.Errorf("RED: malformed input treated as an empty task_id and took the KillAll branch: %q",
		res.Content[0].Text)
}

// R75 probe — Manager.Kill reports true for a task that is already terminal,
// although terminate() returns without doing anything. TaskStop then announces
// "Stopped task X." for a process that was never touched.
func TestR75KillReportsTruthfullyForFinishedTask(t *testing.T) {
	m := newTestManager(t)
	cmd := shellCmdFor("true", "Write-Output done")
	task, err := m.Spawn(SpawnSpec{Command: cmd, Kind: "test"})
	if err != nil {
		t.Fatalf("spawn: %v", err)
	}
	info := waitTerminal(t, m, task.ID)
	res, _ := runTaskStop(context.Background(),
		json.RawMessage(`{"task_id":"`+task.ID+`"}`), &ToolContext{Tasks: m})
	t.Logf("status=%v tool said: %q", info.Status, res.Content[0].Text)
	if res.Content[0].Text == "Stopped task "+task.ID+"." {
		t.Errorf("RED: task was already %v, yet TaskStop reported it stopped", info.Status)
	}
}

// R75 probe — the same silent-required bug reached through shell_tools.go's
// obj() helper, which stores its variadic `required ...string` directly, so every
// shell tool's required list is a []string too.
func TestR75ShellToolRequiredIsEnforced(t *testing.T) {
	for _, tc := range []struct {
		name string
		tool CoreTool
	}{
		{"shell_open (command)", NewShellOpen()},
		{"shell_send (session_id)", NewShellSend()},
		{"shell_read (session_id)", NewShellRead()},
		{"shell_close (session_id)", NewShellClose()},
	} {
		s := tc.tool.InputSchema()
		raw, _ := json.Marshal(s["required"])
		err := ValidateInput(s, json.RawMessage(`{}`))
		if err != nil {
			t.Logf("GREEN %s: rejected: %v", tc.name, err)
			continue
		}
		t.Errorf("RED %s: accepted {} although required=%s — required is silently unenforced", tc.name, raw)
	}
}
