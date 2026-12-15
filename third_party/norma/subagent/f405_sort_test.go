package subagent

import (
	"testing"
)

// F405: subagent.NewTool must iterate cfg.Agents in deterministic sorted order
// so Go map randomization never changes the Agent tool schema across sessions.
func TestF405NewToolDeterministicAgentOrder(t *testing.T) {
	cfg := Config{
		Provider: fakeProvider{},
		Agents: map[string]Definition{
			"zebra":  {Description: "z desc"},
			"alpha":  {Description: "a desc"},
			"middle": {Description: "m desc"},
			"beta":   {Description: "b desc"},
		},
	}
	want := "Available agent_type values:\n- alpha: a desc\n- beta: b desc\n- middle: m desc\n- zebra: z desc"
	for range 25 {
		got := NewTool(cfg).Prompt()
		if got != want {
			t.Fatalf("non-deterministic Agent tool prompt:\ngot:  %q\nwant: %q", got, want)
		}
	}
}
