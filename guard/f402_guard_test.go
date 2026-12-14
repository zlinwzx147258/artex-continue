package guard

import (
	"context"
	"encoding/json"
	"strings"
	"testing"

	"github.com/Autumn-27/artex/intercept"
)

type fakeToolInterceptor struct {
	enabled    bool
	enabledErr error
	matchFn    func(toolName string, input []byte) (intercept.Decision, bool, error)
	judgeFn    func(ctx context.Context, tool string, args json.RawMessage) (intercept.Decision, bool)
	logCalls   []string
	judgeCalls int
	matchCalls int
}

func (f *fakeToolInterceptor) IsToolEnabled(string) (bool, error) {
	return f.enabled, f.enabledErr
}

func (f *fakeToolInterceptor) Match(toolName string, input []byte) (intercept.Decision, bool, error) {
	f.matchCalls++
	if f.matchFn != nil {
		return f.matchFn(toolName, input)
	}
	return intercept.Decision{}, false, nil
}

func (f *fakeToolInterceptor) Judge(ctx context.Context, tool string, args json.RawMessage) (intercept.Decision, bool) {
	f.judgeCalls++
	if f.judgeFn != nil {
		return f.judgeFn(ctx, tool, args)
	}
	// Mirrors intercept.Interceptor.Judge default FailAction="allow" on error.
	if ctx.Err() != nil {
		return intercept.Decision{Action: "allow", ModelFallback: true, Message: "模型审批失败: " + ctx.Err().Error()}, true
	}
	return intercept.Decision{Action: "allow", Message: "ok"}, true
}

func (f *fakeToolInterceptor) Log(_ context.Context, _ int64, _ intercept.Decision, _ string, _ []byte, status string) {
	f.logCalls = append(f.logCalls, status)
}

func (f *fakeToolInterceptor) HandleAsk(context.Context, int64, intercept.Decision, string, []byte) bool {
	return false
}

// AX-14: Pre-cancelled contexts must short-circuit before calling Judge (and
// before DB lookups) so cancelled calls are blocked rather than converted into
// "allowed" by Judge's default FailAction and persisted as bogus audit rows.
func TestF402AX14CancelledContextShortCircuitsBeforeJudge(t *testing.T) {
	input := json.RawMessage(`{"command":"echo hi"}`)

	t.Run("real interceptor short-circuits before DB or Judge on cancelled ctx", func(t *testing.T) {
		ctx, cancel := context.WithCancel(context.Background())
		cancel()

		g := NewWithInterceptor(intercept.New(nil))
		blocked, msg, err := g.Hooks().PreToolUse(ctx, "Bash", input)
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if !blocked {
			t.Fatal("AX-14 regression: cancelled context was allowed instead of blocked")
		}
		if !strings.Contains(msg, "工作已取消") {
			t.Fatalf("unexpected block message: %q", msg)
		}
		audit := g.Audit()
		if len(audit) != 1 || audit[0].Action != "block" {
			t.Fatalf("expected single block audit entry, got %+v", audit)
		}
	})

	t.Run("pre-cancelled ctx never calls Judge or Log", func(t *testing.T) {
		ctx, cancel := context.WithCancel(context.Background())
		cancel()

		fi := &fakeToolInterceptor{enabled: true}
		g := newGuardWithInterceptor(fi)
		blocked, msg, _ := g.Hooks().PreToolUse(ctx, "Bash", input)
		if !blocked || !strings.Contains(msg, "工作已取消") {
			t.Fatalf("blocked=%v msg=%q, want blocked with 工作已取消", blocked, msg)
		}
		if fi.judgeCalls != 0 {
			t.Fatalf("Judge called %d times on cancelled ctx, want 0", fi.judgeCalls)
		}
		if len(fi.logCalls) != 0 {
			t.Fatalf("Log called with %v on cancelled ctx, want none", fi.logCalls)
		}
	})

	t.Run("ctx cancelled during Match never calls Judge or Log", func(t *testing.T) {
		ctx, cancel := context.WithCancel(context.Background())
		fi := &fakeToolInterceptor{
			enabled: true,
			matchFn: func(string, []byte) (intercept.Decision, bool, error) {
				cancel()
				return intercept.Decision{}, false, nil
			},
		}
		g := newGuardWithInterceptor(fi)
		blocked, msg, _ := g.Hooks().PreToolUse(ctx, "Bash", input)
		if !blocked || !strings.Contains(msg, "工作已取消") {
			t.Fatalf("blocked=%v msg=%q, want blocked with 工作已取消", blocked, msg)
		}
		if fi.judgeCalls != 0 {
			t.Fatalf("Judge called %d times after cancel, want 0", fi.judgeCalls)
		}
		if len(fi.logCalls) != 0 {
			t.Fatalf("Log called with %v after cancel, want none", fi.logCalls)
		}
	})

	t.Run("ctx cancelled mid-Judge does not persist FailAction allow", func(t *testing.T) {
		ctx, cancel := context.WithCancel(context.Background())
		fi := &fakeToolInterceptor{
			enabled: true,
			judgeFn: func(context.Context, string, json.RawMessage) (intercept.Decision, bool) {
				cancel()
				return intercept.Decision{Action: "allow", ModelFallback: true, Message: "模型审批失败"}, true
			},
		}
		g := newGuardWithInterceptor(fi)
		blocked, msg, _ := g.Hooks().PreToolUse(ctx, "Bash", input)
		if !blocked || !strings.Contains(msg, "工作已取消") {
			t.Fatalf("blocked=%v msg=%q, want blocked with 工作已取消", blocked, msg)
		}
		if len(fi.logCalls) != 0 {
			t.Fatalf("AX-14 regression: mid-Judge cancel persisted %v audit row", fi.logCalls)
		}
	})

	t.Run("live ctx still allows and logs model approval", func(t *testing.T) {
		fi := &fakeToolInterceptor{enabled: true}
		g := newGuardWithInterceptor(fi)
		blocked, _, _ := g.Hooks().PreToolUse(context.Background(), "Bash", input)
		if blocked {
			t.Fatal("live ctx with model allow should not be blocked")
		}
		if fi.judgeCalls != 1 {
			t.Fatalf("judgeCalls=%d, want 1", fi.judgeCalls)
		}
		if len(fi.logCalls) != 1 || fi.logCalls[0] != "allowed" {
			t.Fatalf("logCalls=%v, want [allowed]", fi.logCalls)
		}
	})
}
