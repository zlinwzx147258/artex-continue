package agent

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/Autumn-27/artex/db"
	"github.com/Autumn-27/norma/harness"
)

// TestF60RunTraceTracksConcurrentToolCalls pins the fix for runTrace's single-slot
// state. The harness executes tool_use blocks concurrently and emits one
// tool_result per call, so start/done interleave across siblings. The old code held
// ONE slot and cleared pending only when the returning id matched that slot, so
// either done() of an older sibling silently cleared pending for a newer running
// call, or a call that had already returned stayed flagged as "未返回结果".
func TestF60RunTraceTracksConcurrentToolCalls(t *testing.T) {
	// Case 1: the NEWEST call returns first while an older one is still running.
	// Under the single slot this cleared pending and the trace blamed the wrong tool.
	tr := &runTrace{startedAt: time.Now()}
	tr.start("tu_a", "Bash", `{"command":"nmap"}`)
	tr.start("tu_b", "Read", `{"path":"/etc/hosts"}`)
	if !tr.pending {
		t.Fatal("two in-flight calls must report pending")
	}
	tr.done("tu_b") // the newest returns while tu_a is still running
	if !tr.pending {
		t.Fatal("pending cleared while tu_a was still in flight (out-of-order done)")
	}
	if tr.id != "tu_a" || tr.name != "Bash" {
		t.Fatalf("report = %q/%q, want the still-running tu_a/Bash", tr.id, tr.name)
	}
	_, detail := terminalText(context.Background(), &harness.Terminal{Reason: harness.ReasonAbortedTools}, tr)
	if !strings.Contains(detail, "Bash") || !strings.Contains(detail, "未返回结果") {
		t.Fatalf("interrupt report must blame the still-running Bash tool:\n%s", detail)
	}

	// Every call returned → nothing to blame, and the last call stays on display.
	tr.done("tu_a")
	if tr.pending {
		t.Fatal("pending must clear once every call returned")
	}
	_, detail = terminalText(context.Background(), &harness.Terminal{Reason: harness.ReasonAbortedStreaming}, tr)
	if strings.Contains(detail, "未返回结果") {
		t.Fatalf("no call was in flight, nothing may be blamed as interrupted:\n%s", detail)
	}
	if !strings.Contains(detail, "已正常返回") {
		t.Fatalf("a completed tool should be reported as returned:\n%s", detail)
	}

	// Case 2: the OLDER call returns first; the newest is still running, so the
	// report must follow the newest and still say pending.
	tr2 := &runTrace{startedAt: time.Now()}
	tr2.start("tu_a", "Bash", `{"command":"nmap"}`)
	tr2.start("tu_b", "Read", `{"path":"/etc/hosts"}`)
	tr2.done("tu_a")
	if !tr2.pending || tr2.id != "tu_b" {
		t.Fatalf("report = pending=%v id=%q, want pending at tu_b", tr2.pending, tr2.id)
	}
}

// TestF60FinalRoundSuspendsHardFloor pins the final-round prompt contradiction fix:
// the task-timeout wrap-up says "不要再生成任何新意图" while the standing 硬底线 says
// "本轮就必须产出至少一个意图" whenever nothing is open/running. Both text blocks
// reach the model in one input, so the final round must explicitly suspend the floor.
func TestF60FinalRoundSuspendsHardFloor(t *testing.T) {
	body := "situational"
	if got := finalRoundOverride(body, false); strings.Contains(got, "任务终局轮") {
		t.Fatalf("a normal round must not carry the final-round override: %q", got)
	}
	got := finalRoundOverride(body, true)
	if !strings.Contains(got, finalRoundSolveText) {
		t.Fatal("the final round must still carry the goal-judgement instruction")
	}
	if !strings.Contains(got, "任务终局轮") || !strings.Contains(got, "不要") {
		t.Fatalf("final round must suspend the hard floor explicitly: %q", got)
	}
	// The override has to come AFTER the floor it suspends, or the model reads the
	// floor as the last/strongest word.
	floor := strings.Index(got, "硬底线")
	override := strings.Index(got, "任务终局轮")
	if floor < 0 || override < 0 || override < floor {
		t.Fatalf("override must follow the hard floor (floor=%d override=%d)", floor, override)
	}
}

// TestF60CoverageSwitchMirrorsStoreAvailability pins the as==nil semantics: with no
// AssetStore the coverage block is not emitted and list_untested_assets can only
// answer "未初始化", so reporting coverage as enabled left a dead tool in the list.
func TestF60CoverageSwitchMirrorsStoreAvailability(t *testing.T) {
	ts := NewToolSet(nil, "planner")
	if ts.coverageDisabled {
		t.Fatal("zero-value ToolSet defaults to coverage enabled")
	}
	// Mirror the exact caller expression with a nil AssetStore: as != nil is false.
	var as *db.AssetStore // nil: no AssetStore wired
	ts.SetCoverageEnabled(as != nil && as.CoverageEnabled(1))
	if !ts.coverageDisabled {
		t.Fatal("no AssetStore must report coverage as off")
	}
}
