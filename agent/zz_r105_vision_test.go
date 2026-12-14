package agent

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/Autumn-27/norma/harness"
)

// R105 — closes the loop between the wire and the operator-visible diagnosis.
//
// F143's test hand-writes the provider refusal string. The harness actually wraps
// it (measured in this round over a real fake upstream: the error is
// `anthropic: status 400: {"error":{...,"message":"Invalid content type. image_url
// is only supported by certain models."}}`). This probe feeds the WRAPPED text, i.e.
// what the product really produces, so the classifier is proven against the real
// shape rather than a convenient simplification.

// r105RealProviderError is the verbatim error text the harness surfaced when a
// text-only model was sent an image-bearing request (captured in this round from
// mcphttp/zz_r105_mcp_wire_test.go).
const r105RealProviderError = `anthropic: status 400: {"error":{"type":"invalid_request_error",` +
	`"message":"Invalid content type. image_url is only supported by certain models."}}`

func TestR105VisionHintFiresOnTheRealWrappedProviderError(t *testing.T) {
	err := errors.New(r105RealProviderError)
	sum, detail := terminalText(context.Background(),
		&harness.Terminal{Reason: harness.ReasonModelError, Err: err}, &runTrace{startedAt: time.Now()})

	if !strings.Contains(detail, "可能是模型不支持视觉") {
		t.Fatalf("the REAL wrapped provider error did not produce the vision hint:\n%s", detail)
	}
	// The pre-existing transport diagnosis must survive: this ADDS a cause.
	if !strings.Contains(detail, "model_error") {
		t.Fatalf("model_error diagnosis displaced:\n%s", detail)
	}
	// The hint must be actionable and must name the image path.
	for _, want := range []string{"切换", "视觉的模型", "Read"} {
		if !strings.Contains(detail, want) {
			t.Errorf("vision hint missing %q:\n%s", want, detail)
		}
	}
	if sum == "" {
		t.Fatal("no summary produced for the operator")
	}
	t.Logf("R105 VISION: real wrapped 400 -> hint present, summary=%q", sum)
}

// The same error text under a reason that does NOT carry a provider failure must
// stay silent, or every completed run mentioning an image would get a diagnosis.
func TestR105VisionHintStaysSilentOnNonProviderReasons(t *testing.T) {
	err := errors.New(r105RealProviderError)
	for _, reason := range []harness.TerminalReason{
		harness.ReasonCompleted, harness.ReasonTimeout, harness.ReasonMaxTurns, harness.ReasonAbortedTools,
	} {
		if got := visionSupportHint(reason, &harness.Terminal{Reason: reason, Err: err}); got != "" {
			t.Errorf("reason %q produced a vision hint it should not: %q", reason, got)
		}
	}
	// And a provider failure that is NOT about images must stay silent too.
	plain := errors.New(`anthropic: status 500: internal server error`)
	if got := visionSupportHint(harness.ReasonModelError, &harness.Terminal{Reason: harness.ReasonModelError, Err: plain}); got != "" {
		t.Errorf("a plain 500 got a vision hint: %q", got)
	}
	t.Logf("R105 VISION: negative controls hold (4 non-provider reasons + a plain 500 -> no hint)")
}
