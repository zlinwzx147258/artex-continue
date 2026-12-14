package agent

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/Autumn-27/norma/harness"
)

// R88's 目标③ gap: the multimodal chain was proven good three times over
// (F134 hard evidence / R83 adversarial / R85 end-to-end), yet the SYSTEM prompt
// never said an attachment could be a picture. `grep -rn "附件" agent/ | grep -v _test`
// was 0 hits before this change, so a model reading the system prompt had no reason
// to believe a picture was waiting for it — the manifest in the user turn said
// "必须调用 Read", but nothing in the standing role prompt corroborated it, and
// R65's negative control showed the failure mode: manifest present, Read skipped,
// zero `data:image/` in the outbound body while the user believed the image was sent.
//
// The notice is a CODE-OWNED tail (appended after rendering), for the same two
// reasons artifactSpec/chatWorkDirSpec are: the prompt BODY is DB-editable and
// seeded only on first boot (SeedPromptIfEmpty), so editing the seed would neither
// reach existing rows nor be safe from being edited away.
func TestChatAttachmentSpecIsPresentInEveryChatSystemPrompt(t *testing.T) {
	prev := PromptOverride
	defer func() { PromptOverride = prev }()

	// A stored (operator-editable) body that says nothing about attachments: the
	// code-owned tail must still be there, exactly like the work-dir notice.
	PromptOverride = func(string) (string, bool) { return "自定义正文", true }

	out := chatSystem("whatever", "/data", "/w")
	if !strings.HasPrefix(out, "自定义正文") {
		t.Fatalf("stored body not honored: %q", out)
	}
	for _, want := range []string{"附件与图片", "图片附件", "Read"} {
		if !strings.Contains(out, want) {
			t.Fatalf("system prompt lost the attachment notice (%q missing): %q", want, out)
		}
	}
}

// The wording has to be imperative, and it has to name the label the upload
// manifest actually emits, or the two drift apart. "需要时用 Read/Bash 查看" is
// precisely the phrasing R65's negative control identified as the cause — it reads
// as optional to a model that judged the picture unnecessary, so the picture was
// never looked at.
func TestChatAttachmentSpecNamesTheManifestLabelAndIsImperative(t *testing.T) {
	spec := chatAttachmentSpec()
	// The label set by server/chatupload.go composeAgentMessage. Kept in sync by
	// this assertion: if that manifest is reworded, this fails loudly instead of
	// the prompt pointing at a label the model never sees.
	if !strings.Contains(spec, "图片附件") {
		t.Fatalf("notice must quote the manifest's 图片附件 label: %q", spec)
	}
	// F370 (R361 P0-1): the pixels now travel WITH the message, so the load-bearing
	// fact flipped. The old notice ("必须调用 Read", "不含像素") had become false —
	// it would make the model spend a call reading a picture it already holds. The
	// new one must say the picture arrived, and must keep the one case where it did
	// not (the vision gate withheld it) explicit instead of silent.
	if !strings.Contains(spec, "已随") {
		t.Fatalf("notice must state the picture travels with the message: %q", spec)
	}
	if !strings.Contains(spec, "未能随本条消息送达") {
		t.Fatalf("notice must name the withheld case (a blind model), or the model guesses: %q", spec)
	}
	if !strings.Contains(spec, "不要猜测") {
		t.Fatalf("notice must forbid inventing picture content when it was withheld: %q", spec)
	}
	// The prompt ships on EVERY turn, so the notice stays one short block. F370
	// added the withheld case, so the budget moved from 200 to 320 runes — still
	// one paragraph, still far below the artifactSpec it sits beside.
	if n := utf8.RuneCountInString(spec); n > 320 {
		t.Fatalf("attachment notice is %d runes — too long for a per-turn prompt block", n)
	}
}

// An empty/absent workDir must not swallow the attachment notice: both tails are
// appended unconditionally, so a caller that passes "" still ships the notice.
func TestChatSystemReportKeepsBothCodeOwnedTails(t *testing.T) {
	prev := PromptOverride
	defer func() { PromptOverride = prev }()
	PromptOverride = nil

	body, _ := chatSystemReport("whatever", "/data", "")
	for _, want := range []string{"文件输出规约", "附件与图片"} {
		if !strings.Contains(body, want) {
			t.Fatalf("code-owned tail %q missing from the rendered prompt", want)
		}
	}
}

// The fix must NOT have touched the in-library seed/fallback: f105's render
// contract (and prompt_now_test) assert strings.Contains(out, DefaultAssistantPrompt),
// and the seed is inserted with SeedPromptIfEmpty (first boot only), so editing it
// would break those tests AND have no effect on existing deployments. This pins
// that the notice lives in the tail, not in the body.
func TestDefaultAssistantPromptStillHasNoAttachmentNotice(t *testing.T) {
	if strings.Contains(DefaultAssistantPrompt, "附件") || strings.Contains(DefaultAssistantPrompt, "图片附件") {
		t.Fatal("DefaultAssistantPrompt was modified — the notice must live in the code tail, not the seeded body")
	}
	if m := BuiltinPromptSeeds()["mainagent"]; strings.Contains(m, "图片附件") {
		t.Fatal("mainagent seed template was modified — use the code tail instead")
	}
}

// R88's gap was reported against the SYSTEM prompt generally, and the task-chat
// upload UI posts to POST /api/chat → MainAgent.Chat, which builds its prompt with
// mainAgentSystem (artifactSpec tail), NOT chatSystem. Covering only chatSystem
// would have left the exact surface R85 exercised end-to-end still silent about
// pictures, so the notice is appended on both tails.
func TestMainAgentSystemCarriesTheAttachmentNotice(t *testing.T) {
	prev := PromptOverride
	defer func() { PromptOverride = prev }()
	PromptOverride = nil // built-in mainagent body

	out := mainAgentSystem("拿下X", "/data", "/data/tasks/1")
	for _, want := range []string{"中间产物输出规约", "附件与图片", "图片附件"} {
		if !strings.Contains(out, want) {
			t.Fatalf("mainAgentSystem lost %q: %q", want, out)
		}
	}
}

// R88's second finding: ReasonImageError has no producer anywhere in the repo
// (only event.go's declaration, reasonHint's text, and the coverage test), so the
// model-friendly sentence "当前模型不支持本轮多模态内容…" could never be shown. A
// text-only model made every image-bearing Read terminalise as model_error, whose
// hint blames the transport instead. The display-side fix below recognises the
// provider's refusal in the error text and states the vision possibility.
func TestVisionSupportHintOnRealProviderRejection(t *testing.T) {
	// Verbatim shape of the 400 a text-only OpenAI-compatible model returns.
	err := errors.New(`POST https://api.example.com/v1/chat/completions: 400 Invalid content type. image_url is only supported by certain models.`)
	sum, detail := terminalText(context.Background(), &harness.Terminal{Reason: harness.ReasonModelError, Err: err}, &runTrace{startedAt: time.Now()})
	if !strings.Contains(detail, "可能是模型不支持视觉") {
		t.Fatalf("image rejection not explained as a vision problem:\n%s", detail)
	}
	if !strings.Contains(detail, "切换") || !strings.Contains(detail, "视觉的模型") {
		t.Fatalf("vision hint is not actionable:\n%s", detail)
	}
	// The transport-oriented model_error hint must still be there — this ADDS a
	// possible cause, it does not replace the existing diagnosis.
	if !strings.Contains(detail, "model_error") {
		t.Fatalf("model_error diagnosis was displaced:\n%s", detail)
	}
	if sum == "" {
		t.Fatal("summary must still be produced")
	}
}

// The hint is keyed on the error TEXT, so it must not fire on unrelated failures.
// A false "switch models" on an ordinary 5xx would send operators down the wrong
// path — exactly the misdirection R88 objected to in the original wording.
func TestVisionSupportHintDoesNotFireOnUnrelatedErrors(t *testing.T) {
	cases := []struct {
		name   string
		reason harness.TerminalReason
		msg    string
	}{
		{"plain 500", harness.ReasonModelError, "500 Internal Server Error"},
		{"rate limit", harness.ReasonModelError, "429 rate limited: too many requests"},
		{"auth", harness.ReasonModelError, "401 Unauthorized: invalid api key"},
		{"network", harness.ReasonModelError, "dial tcp 10.0.0.1:443: connect: connection refused"},
		{"timeout reason", harness.ReasonTimeout, "context deadline exceeded (image_url)"},
		{"completed with odd err", harness.ReasonCompleted, "Invalid content type. image_url not supported"},
		{"vision words but unsupported marker absent", harness.ReasonModelError, "image_url sent in request"},
		{"unsupported but no image", harness.ReasonModelError, "model not supported for this endpoint"},
	}
	for _, c := range cases {
		term := &harness.Terminal{Reason: c.reason, Err: errors.New(c.msg)}
		_, detail := terminalText(context.Background(), term, &runTrace{startedAt: time.Now()})
		if strings.Contains(detail, "可能是模型不支持视觉") {
			t.Errorf("%s: false vision diagnosis for %q:\n%s", c.name, c.msg, detail)
		}
	}
	// nil terminal / nil err must not panic.
	if got := visionSupportHint(harness.ReasonModelError, nil); got != "" {
		t.Fatalf("nil terminal should yield no hint, got %q", got)
	}
	if got := visionSupportHint(harness.ReasonModelError, &harness.Terminal{Err: nil}); got != "" {
		t.Fatalf("nil err should yield no hint, got %q", got)
	}
}

// The unreachable文案 for ReasonImageError must stay reachable BY TEXT: if the
// harness ever grows a producer, the operator explanation is already correct.
func TestReasonImageErrorTextStillPresent(t *testing.T) {
	if strings.TrimSpace(reasonHint[harness.ReasonImageError]) == "" {
		t.Fatal("ReasonImageError lost its operator explanation")
	}
	if !strings.Contains(reasonHint[harness.ReasonImageError], "视觉") {
		t.Fatalf("ReasonImageError text no longer names the vision cause: %q", reasonHint[harness.ReasonImageError])
	}
}
