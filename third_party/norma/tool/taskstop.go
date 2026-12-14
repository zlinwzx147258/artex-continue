package tool

import (
	"context"
	"encoding/json"
	"fmt"
)

// NewTaskStop builds the TaskStop tool: kill a running background task (or all).
func NewTaskStop() CoreTool {
	return Build(Spec{
		Name:        "TaskStop",
		Description: "Stops a running background task, killing its process tree. Pass a task_id, or omit it to stop all running tasks.",
		Prompt:      "Provide task_id to stop one task, or leave it empty to stop all running tasks.",
		Schema: map[string]any{
			"type": "object",
			"properties": map[string]any{
				"task_id": map[string]any{"type": "string", "description": "The id of the task to stop. Empty stops all running tasks."},
			},
		},
		// Stopping a process the agent itself launched is a safe control op.
		Permissions: allowReadOnly,
		Run:         runTaskStop,
	})
}

func runTaskStop(_ context.Context, input json.RawMessage, tc *ToolContext) (Result, error) {
	var in struct {
		TaskID string `json:"task_id"`
	}
	// A parse failure must not be read as "no task_id given": that fall-through
	// selects KillAll, the widest-scope destructive branch, so malformed input
	// (truncated JSON, a wrong-typed task_id, a caller that bypassed the schema
	// check) would stop every background task instead of reporting the error.
	// Peers taskoutput.go / ls.go / monitor.go all return this error (R75).
	if err := json.Unmarshal(input, &in); err != nil {
		return Errorf("Error: invalid input: " + err.Error()), nil
	}
	if tc == nil || tc.Tasks == nil {
		return Errorf("Error: background tasks are not enabled"), nil
	}
	if in.TaskID == "" {
		n := tc.Tasks.KillAll()
		return Text(fmt.Sprintf("Stopped %d running task(s).", n)), nil
	}
	// Manager.Kill reports whether the task EXISTS, not whether anything was
	// stopped: terminate() returns immediately for an already-terminal task and
	// Kill still answers true. Announcing "Stopped X." for a process that had
	// already exited hands the model a false fact, so say what actually happened
	// (R75).
	if info, ok := tc.Tasks.Get(in.TaskID); ok && info.Status.Terminal() {
		return Text(fmt.Sprintf("Task %s is already %s; nothing to stop.", in.TaskID, info.Status)), nil
	}
	if tc.Tasks.Kill(in.TaskID) {
		return Text(fmt.Sprintf("Stopped task %s.", in.TaskID)), nil
	}
	return Errorf(fmt.Sprintf("Error: unknown task %q", in.TaskID)), nil
}
