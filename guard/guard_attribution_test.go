package guard

import (
	"context"
	"testing"
)

// A successful command whose OUTPUT merely mentions a block word (a grep for
// "denied", a report quoting a 403, a payload echoing "captcha") must not be
// attributed as a WAF interception: that attribution tells the planner to change
// strategy, so false positives derail ordinary successful work. Only an actual
// error result may classify as blocked.
func TestPostToolUseOnlyClassifiesBlockedOnError(t *testing.T) {
	g := New()

	post := func(result string, isError bool) {
		g.Hooks().PostToolUse(context.Background(), "Bash", nil, []byte(result), isError)
	}

	post("grep: 3 matches for denied", false)
	post(`{"status": 403, "blocked": true}`, false)
	post("captcha solved", false)

	if got := g.Attributions(); got["blocked"] != 0 || got["ok"] != 3 {
		t.Fatalf("successful output was misattributed: %+v", got)
	}

	// A genuine WAF/403 leaves an error result and must still be "blocked".
	post("HTTP 403 Forbidden — request blocked by WAF", true)
	if got := g.Attributions(); got["blocked"] != 1 {
		t.Fatalf("failed block-shaped result not attributed as blocked: %+v", got)
	}

	// A plain error without a block word stays a generic error.
	post("connection reset by peer", true)
	if got := g.Attributions(); got["error"] != 1 {
		t.Fatalf("plain error not attributed as error: %+v", got)
	}
}
