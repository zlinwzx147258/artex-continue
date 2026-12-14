package agent

// R87 · 工具注册表的名字冲突与并发标记核查。

import (
	"testing"

	actool "github.com/Autumn-27/norma/tool"
)

// countDuplicates reports names registered more than once in a tool list. The
// SDK registry is name-keyed and Add() silently REPLACES on collision, so a
// duplicate means one implementation is unreachable from the model — with no
// error anywhere. This is worth pinning because the agent layer concatenates
// several independently-authored lists (domain tools + DefaultTools + host
// tools + skill/MCP).
func countDuplicates(tools []actool.CoreTool) map[string]int {
	seen := map[string]int{}
	for _, t := range tools {
		seen[t.Name()]++
	}
	dups := map[string]int{}
	for n, c := range seen {
		if c > 1 {
			dups[n] = c
		}
	}
	return dups
}

// Every per-agent tool list must be collision-free as built by the agent layer.
func TestR87AgentToolListsHaveNoNameCollisions(t *testing.T) {
	ts := NewToolSet(nil, "")
	for _, tc := range []struct {
		agent string
		tools []actool.CoreTool
	}{
		{"planner", ts.PlannerTools()},
		{"worker", ts.WorkerTools()},
		{"mainagent", ts.MainAgentTools()},
	} {
		if dups := countDuplicates(tc.tools); len(dups) > 0 {
			t.Fatalf("%s: duplicate tool names %v — the registry silently keeps only the last one, "+
				"so one implementation becomes unreachable with no error", tc.agent, dups)
		}
	}
}

// The SDK default set is concatenated onto every agent's domain tools. A name
// shared between the two lists would shadow one of them.
func TestR87DefaultToolsDoNotCollideWithDomainTools(t *testing.T) {
	ts := NewToolSet(nil, "")
	for _, tc := range []struct {
		agent string
		tools []actool.CoreTool
	}{
		{"planner+default", append(ts.PlannerTools(), actool.DefaultTools()...)},
		{"worker+default", append(ts.WorkerTools(), actool.DefaultTools()...)},
		{"mainagent+default", append(ts.MainAgentTools(), actool.DefaultTools()...)},
	} {
		if dups := countDuplicates(tc.tools); len(dups) > 0 {
			t.Fatalf("%s: %v", tc.agent, dups)
		}
	}
}
