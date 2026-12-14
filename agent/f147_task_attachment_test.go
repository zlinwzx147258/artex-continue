package agent

import (
	"strings"
	"testing"
)

// F147 closes F143's reported residual gap: the planner/worker prompts never said
// that a task-description attachment path may be a PICTURE.
//
// Path truth this test pins (verified by reading the code, not assumed):
//   - The task-creation UI folds uploaded files' ABSOLUTE paths into the task
//     DESCRIPTION (web .../function/tasks/page.tsx appendUploads).
//   - That description reaches BOTH agents through graphOverviewData's
//     "task".description (agent/tools.go), which is injected into the planner's
//     situational user input and into the worker's launch overview.
//   - So a picture in that description is reachable only via Read, and nothing in
//     either prompt said so. "可用 Read/Bash 按路径打开" reads as optional — R65's
//     negative control (manifest present, Read skipped, zero data:image/ outbound).
//
// The notice is a code-owned tail (like artifactSpec), deliberately NOT baked into
// plannerDefaultTmpl/workerDefaultTmpl: those are seeded into agent_prompts, and
// SeedPromptIfEmpty only inserts on first boot, so editing a seed would have no
// effect on any existing deployment while still breaking seed-content tests.
func TestF147PlannerAndWorkerCarryTheAttachmentNotice(t *testing.T) {
	prev := PromptOverride
	defer func() { PromptOverride = prev }()
	PromptOverride = nil // built-in bodies only: no DB row can mask a code change

	planner := plannerSystem("拿下X", "/data", "/data/tasks/1")
	for _, want := range []string{"中间产物输出规约", "附件与图片", "图片附件", "已随"} {
		if !strings.Contains(planner, want) {
			t.Errorf("plannerSystem lost %q — a described upload path that is a picture would go unread: %q", want, planner)
		}
	}

	// Both worker variants (recording on/off) append the same tail; the traffic block
	// is orthogonal and must stay gated on the CA.
	recording := workerSystem("127.0.0.1:8080", "/ca.pem", "/data", "/data/tasks/1/i7")
	noRecording := workerSystem("127.0.0.1:8080", "", "/data", "/data/tasks/1/i7")
	for name, body := range map[string]string{"recording": recording, "no-recording": noRecording} {
		for _, want := range []string{"中间产物输出规约", "附件与图片", "图片附件", "已随"} {
			if !strings.Contains(body, want) {
				t.Errorf("workerSystem (%s) lost %q: %q", name, want, body)
			}
		}
	}
	if !strings.Contains(recording, "traffic_search") || strings.Contains(noRecording, "traffic_search") {
		t.Error("the attachment tail must not disturb the CA-gated traffic block")
	}

	// The goals (decomposition) agent must NOT get this tail: DecomposeGoals wires
	// only set_goals/set_constraints/add_task_scope, so it has no Read tool and the
	// notice would name a call it cannot make. The description it does receive rides
	// in the USER message, which is why its tools — not its prompt — are the boundary.
	if strings.Contains(goalsDefaultTmpl, "taskAttachmentSpec") || strings.Contains(goalsScopeTail, "taskAttachmentSpec") {
		t.Error("goals prompt must not reference the task attachment tail")
	}
}

// The fix must not have touched the seeded bodies. F143's lesson: a `strings.Contains`
// assertion pins the seed content (f105's render contract), and SeedPromptIfEmpty
// makes seed edits inert for existing deployments anyway — so the notice lives in the
// code tail, never in the template.
func TestF147NoticeLivesInTheTailNotTheSeededBodies(t *testing.T) {
	for _, tmpl := range []string{plannerDefaultTmpl, workerDefaultTmpl, goalsDefaultTmpl} {
		if strings.Contains(tmpl, "图片附件") || strings.Contains(tmpl, "不含像素") {
			t.Fatal("a seeded prompt template was modified — use the code-owned tail instead")
		}
	}
	for key, seed := range BuiltinPromptSeeds() {
		if strings.Contains(seed, "图片附件") {
			t.Fatalf("BuiltinPromptSeeds[%q] was modified — use the code-owned tail instead", key)
		}
	}
}

// The tail must be small: it rides on EVERY planner round and EVERY worker run, so
// the token cost is per-turn, not one-off. This pins the cost so a future expansion
// is a conscious decision rather than drift.
func TestF147AttachmentTailStaysSmall(t *testing.T) {
	spec := taskAttachmentSpec()
	if n := len([]rune(spec)); n > 220 {
		t.Fatalf("taskAttachmentSpec grew to %d runes; it is sent on every round/run — justify the cost", n)
	}
	// It quotes the label appendUploads actually emits, so the two cannot drift.
	if !strings.Contains(spec, "【图片附件") {
		t.Fatalf("notice must quote the manifest's 图片附件 label: %q", spec)
	}
	// Pixels must never ride in a prompt: the picture travels only through Read.
	for _, probe := range []string{"data:image/", "iVBORw0KGgo", ";base64,"} {
		if strings.Contains(spec, probe) {
			t.Fatalf("notice carries %q — pixels must not be in the prompt", probe)
		}
	}
}
