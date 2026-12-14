package agent

import (
	"strings"
	"testing"
)

// R90 A/B (agent side): what a model actually receives as its STANDING role
// prompt. The companion probe in package server renders the per-turn upload
// manifest; together they are the full invitation the model gets.
//
// Identical in both trees, so the pre-fix (HEAD) and post-fix (working tree,
// F143) renders can be diffed without git stash — the working tree carries other
// groups' in-flight edits, so HEAD is materialised into a separate tree instead.
func TestR90ABRenderSystemPrompts(t *testing.T) {
	prev := PromptOverride
	PromptOverride = nil // built-in bodies only: no DB row can mask a code change
	defer func() { PromptOverride = prev }()

	const dir = `C:\r90\work`
	chatBody, _ := chatSystemReport("mainagent", dir, dir)
	mainBody := mainAgentSystem("goal", dir, dir)

	t.Logf("R90-AB-CHATSYSTEM-START\n%s\nR90-AB-CHATSYSTEM-END", chatBody)
	t.Logf("R90-AB-MAINAGENT-START\n%s\nR90-AB-MAINAGENT-END", mainBody)

	report := func(name, body string) {
		t.Logf("R90-AB %s: len=%d 附件=%v 图片附件=%v 必须调用 Read=%v 不含像素=%v",
			name, len(body),
			strings.Contains(body, "附件"),
			strings.Contains(body, "图片附件"),
			strings.Contains(body, "必须调用 Read"),
			strings.Contains(body, "不含像素"))
	}
	report("chatSystem", chatBody)
	report("mainAgentSystem", mainBody)

	// Pixels must never be in a prompt: the picture travels only through Read. If a
	// future change inlines the image here, this fires on both trees.
	for _, probe := range []string{"data:image/", "iVBORw0KGgo", ";base64,"} {
		if strings.Contains(chatBody+mainBody, probe) {
			t.Errorf("system prompt carries %q — pixels must not be in the prompt", probe)
		}
	}
}
