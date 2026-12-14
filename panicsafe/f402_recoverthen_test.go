package panicsafe

import (
	"strings"
	"testing"
)

// AX-13: RecoverThen must report the original panic BEFORE invoking then(r),
// so if then(r) itself panics, BOTH the root-cause panic (with stack) and the
// settle-callback panic are logged rather than losing the original panic.
func TestF402AX13RecoverThenReportsOriginalPanicBeforeSettling(t *testing.T) {
	sink := captureLog(t, func() {
		func() {
			defer RecoverThen("ax13-comp", func(r any) {
				panic("settle-callback-boom")
			})
			panic("original-root-cause-boom")
		}()
	})

	out := sink.String()
	origIdx := strings.Index(out, "original-root-cause-boom")
	settleIdx := strings.Index(out, "settle-callback-boom")
	if origIdx < 0 {
		t.Fatalf("AX-13 regression: original panic was lost when then(r) panicked; log=%q", out)
	}
	if settleIdx < 0 {
		t.Fatalf("settle-callback panic was not logged; log=%q", out)
	}
	if !strings.Contains(out, "[ax13-comp]") || !strings.Contains(out, "[ax13-comp-settle]") {
		t.Fatalf("expected both component and component-settle tags; log=%q", out)
	}
	if origIdx > settleIdx {
		t.Fatalf("expected original panic to be logged before settle panic; log=%q", out)
	}
}

func TestF402AX13RecoverThenWithNilCallbackStillReports(t *testing.T) {
	sink := captureLog(t, func() {
		func() {
			defer RecoverThen("ax13-nil", nil)
			panic("nil-then-boom")
		}()
	})
	if !strings.Contains(sink.String(), "nil-then-boom") {
		t.Fatalf("panic not logged with nil then callback; log=%q", sink.String())
	}
}
