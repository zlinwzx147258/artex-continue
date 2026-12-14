package tool

import (
	"context"
	"encoding/json"
	"strconv"
	"strings"
	"testing"
	"time"
)

// R75 probe — Registry's fields are unexported, so a host that wants an empty
// registry to fill in later has only `&tool.Registry{}`. That zero value has a nil
// byName map: Add panics while Get/List work, so the fault surfaces far from its
// cause. Either Add inits lazily or the type docs must forbid the zero value.
func TestR75RegistryZeroValueIsUsable(t *testing.T) {
	defer func() {
		if r := recover(); r != nil {
			t.Errorf("RED: (&Registry{}).Add panicked on the zero value: %v "+
				"(Get/List work, so the failure is far from its cause)", r)
		}
	}()
	r := &Registry{}
	r.Add(NewSleep())
	if _, ok := r.Get("sleep"); !ok {
		t.Error("tool not registered")
	}
	t.Log("GREEN: zero-value Registry accepted Add")
}

// R75 probe — Monitor does not pass tc.Env to SpawnSpec, while bash.go does
// (runBashManaged: `Env: tc.Env`). ToolContext.Env carries the egress-proxy and
// MITM-CA variables, so a monitored command (tail -f of a log a probe writes,
// `watch curl`, a dev server) runs OUTSIDE the capture path: its traffic is not
// recorded and TLS to the proxy fails.
func TestR75MonitorPassesEnv(t *testing.T) {
	m := newTestManager(t)
	tc := &ToolContext{
		Tasks: m,
		// A marker the child will echo into its output file.
		Env: []string{"R75_MARKER=env-reached-the-child"},
	}
	cmd := shellCmdFor(`echo "$R75_MARKER"`, `Write-Output $env:R75_MARKER`)
	res, err := runMonitor(context.Background(),
		json.RawMessage(`{"command":`+strconv.Quote(cmd)+`}`), tc)
	if err != nil || res.IsError {
		t.Fatalf("monitor: %v %v", res.Flatten(), err)
	}
	// Read the task's output file.
	tasks := m.List()
	if len(tasks) != 1 {
		t.Fatalf("want 1 task, got %d", len(tasks))
	}
	waitTerminal(t, m, tasks[0].ID)
	// The child may still be flushing; poll the output file briefly.
	var out string
	deadline := time.Now().Add(10 * time.Second)
	for time.Now().Before(deadline) {
		out, _ = m.Output(tasks[0].ID, 4096)
		if out != "" {
			break
		}
		time.Sleep(100 * time.Millisecond)
	}
	t.Logf("monitor output=%q status=%v", out, m.List()[0].Status)
	if out == "" || !strings.Contains(out, "env-reached-the-child") {
		t.Errorf("RED: Monitor did not pass tc.Env to the child (output=%q) — "+
			"bash.go passes it, so a monitored command escapes the egress proxy", out)
		return
	}
	t.Log("GREEN: Monitor passed tc.Env through")
}
