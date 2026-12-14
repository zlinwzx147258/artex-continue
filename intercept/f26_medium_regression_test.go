package intercept

// F26 regression guards (intercept package). Each test names the OCR finding it pins.

import (
	"encoding/json"
	"strings"
	"testing"
)

// TestParseVerdictToleratesLeadingProseBeforeFence pins OCR 38: stripCodeFence
// only unwrapped a reply that was EXACTLY a fence, so the common
// "Here is the verdict:\n```json\n{...}\n```" shape stayed unparseable. Judge()
// then falls back to cfg.FailAction, whose default is "allow" — a DENY silently
// became an allow.
func TestParseVerdictToleratesLeadingProseBeforeFence(t *testing.T) {
	deny := `{"decision":"deny","comment":"实际操作：删除生产文件；成功后的后果：业务数据丢失；命中规则：D4"}`
	for _, reply := range []string{
		"Here is the verdict:\n```json\n" + deny + "\n```",
		"裁决如下：\n\n```\n" + deny + "\n```",
		"基于策略，我的判断是：\n```json\n" + deny + "\n```\n",
	} {
		got := ParseVerdict(reply)
		if got.Action != "deny" {
			t.Errorf("leading prose downgraded a deny to %q (reply %q)", got.Action, reply)
		}
	}
}

// TestStripCodeFenceLeavesUnclosedFenceAlone keeps the deliberate non-repair
// behavior: a reply cut off at MaxTokens has no closing fence and must stay
// unparseable rather than have a verdict invented for it.
func TestStripCodeFenceLeavesUnclosedFenceAlone(t *testing.T) {
	unclosed := "Here is the verdict:\n```json\n{\"decision\":\"deny\",\"comment\":\"实际操作：x"
	if got := ParseVerdict(unclosed); got.Action != "" {
		t.Errorf("an unclosed fence produced a verdict %q; it must stay unparseable", got.Action)
	}
}

// TestBuildReviewInputRejectsOversizedArguments pins OCR 39: Arguments were
// forwarded unbounded, so a huge tool argument blew the judge model's context
// window, the judge call errored, and Judge() fail-opened to the default allow.
// It also wrote a giant JSON blob into the approval record.
func TestBuildReviewInputRejectsOversizedArguments(t *testing.T) {
	huge := json.RawMessage(`{"body":"` + strings.Repeat("A", reviewArgumentsLimit+16) + `"}`)
	if _, err := BuildReviewInput(t.Context(), "Bash", huge); err == nil {
		t.Fatal("oversized arguments were accepted; the judge would fail open")
	}

	// Just under the limit still passes, and is copied rather than aliased.
	ok := json.RawMessage(`{"body":"` + strings.Repeat("A", reviewArgumentsLimit-64) + `"}`)
	in, err := BuildReviewInput(t.Context(), "Bash", ok)
	if err != nil {
		t.Fatalf("in-limit arguments were refused: %v", err)
	}
	if string(in.Arguments) != string(ok) {
		t.Error("in-limit arguments were altered")
	}
}
