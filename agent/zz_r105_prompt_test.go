package agent

import (
	"strings"
	"testing"
	"unicode/utf8"
)

// R105 — independent verification that the attachment notice reaches ALL FOUR
// agent paths in the shipped code, and that the goals path (which has no Read
// tool) still does not carry it. F143's own test covers chat+mainagent and F147's
// covers planner+worker; this probe renders all four in ONE run against a stored
// (operator-editable) prompt body so the code-owned tail is what is being measured,
// prints the exact tail text for the report, and re-checks the F147 negative case.
func TestR105FourPathsCarryTheAttachmentNotice(t *testing.T) {
	prev := PromptOverride
	defer func() { PromptOverride = prev }()
	// A stored body that says nothing about attachments: proves the notice is a code
	// tail that survives any DB-edited prompt, not a seeded body.
	PromptOverride = func(string) (string, bool) { return "R105_自定义正文", true }

	type path struct {
		name string
		text string
		tool string
	}
	paths := []path{
		{"chat (chatSystem)", chatSystem("chat", "/data", "/w"), "Read"},
		{"mainagent (mainAgentSystem)", mainAgentSystem("拿下X", "/data", "/w"), "Read"},
		{"planner (plannerSystem)", plannerSystem("拿下X", "/data", "/w"), "Read"},
		{"worker (workerSystem)", workerSystem("127.0.0.1:8080", "", "/data", "/w/i1"), "Read"},
	}

	for _, p := range paths {
		hasBody := strings.Contains(p.text, "R105_自定义正文")
		hasNotice := strings.Contains(p.text, "附件与图片")
		hasLabel := strings.Contains(p.text, "图片附件")
		// F370 (R361 P0-1): the pixels now travel WITH the message, so the notice
		// says "已随本条消息送达" and names the withheld case; the old
		// "必须调用 Read"/"不含像素" pair became false and was replaced.
		delivered := strings.Contains(p.text, "已随")
		withheld := strings.Contains(p.text, "未能随本条消息送达")
		t.Logf("R105 PATH %-28s body=%v notice=%v label=%v delivered=%v withheld=%v runes=%d",
			p.name, hasBody, hasNotice, hasLabel, delivered, withheld, utf8.RuneCountInString(p.text))
		if !hasBody {
			t.Errorf("%s: stored body not honored — the render path changed", p.name)
		}
		for _, want := range []string{"附件与图片", "图片附件", "已随", "未能随本条消息送达"} {
			if !strings.Contains(p.text, want) {
				t.Errorf("%s: missing %q", p.name, want)
			}
		}
		// Pixels must never ride in a system prompt.
		for _, probe := range []string{"data:image/", "iVBORw0KGgo", ";base64,"} {
			if strings.Contains(p.text, probe) {
				t.Errorf("%s: system prompt carries %q", p.name, probe)
			}
		}
	}

	// The exact tail text shipped on the two families, for the report.
	t.Logf("R105 SPEC chatAttachmentSpec (%d runes): %s",
		utf8.RuneCountInString(chatAttachmentSpec()), chatAttachmentSpec())
	t.Logf("R105 SPEC taskAttachmentSpec (%d runes): %s",
		utf8.RuneCountInString(taskAttachmentSpec()), taskAttachmentSpec())

	// The goals (decomposition) path: DecomposeGoals wires only
	// set_goals/set_constraints/add_task_scope, so it has no Read tool and must NOT
	// promise one. Verified structurally: the tail is not referenced from either the
	// editable body or the scope tail.
	if strings.Contains(goalsDefaultTmpl, "taskAttachmentSpec") ||
		strings.Contains(goalsScopeTail, "taskAttachmentSpec") ||
		strings.Contains(goalsDefaultTmpl, "图片附件") ||
		strings.Contains(goalsScopeTail, "图片附件") {
		t.Error("goals prompt names an attachment notice although it has no Read tool")
	}
	t.Logf("R105 PATH goals: no attachment notice (no Read tool wired) — F147 counter-example holds")

	// The seeds must stay clean: the notice lives in the code tail, so a DB edit
	// cannot remove it and a seed edit cannot silently disable it either.
	for key, seed := range BuiltinPromptSeeds() {
		if strings.Contains(seed, "图片附件") {
			t.Errorf("BuiltinPromptSeeds[%q] carries the notice in the BODY — a seeded row would then be editable away", key)
		}
	}
}
