package noa

import "testing"

// R75 probe — Enabled tolerates a nil enabled func, but Run dereferenced a nil
// run func: a node built with only `enabled` (or a zero nodeFunc{}) panicked on
// every request path instead of degrading to a no-op.
func TestR75NodeFuncNilRunIsANoOp(t *testing.T) {
	defer func() {
		if r := recover(); r != nil {
			t.Errorf("RED: nodeFunc.Run panicked on a nil run func: %v — "+
				"Enabled tolerates a nil enabled func, so this asymmetry crashes the run", r)
		}
	}()
	var zero nodeFunc // name/enabled/run all nil
	in := NodeIO{Messages: []CoreMessage{{Role: RoleUser, Text: "keep me"}}}
	out := RunPipeline([]PipelineNode{zero}, in, PipelineContext{})
	t.Log("GREEN: zero nodeFunc is a no-op, no panic")
	if len(out.Messages) != len(in.Messages) || out.Messages[0].Text != in.Messages[0].Text {
		t.Errorf("no-op node altered the IO: %+v", out.Messages)
	}
}
