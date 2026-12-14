package compaction

import (
	"context"
	"errors"
	"iter"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Autumn-27/norma/llm"
)

// F222 (R230) · in-session compaction must have a total budget.
//
// RED (before the fix): compaction.go contained ZERO `context.With` calls, and
// ProviderSummarizer accepted a per-call ctx that carried no deadline. The retry
// stack multiplied without bound: maxPTLRetries(3)+1 outer rounds ×
// maxStreamingRetries(2) inner attempts = up to 8 provider calls, each of which
// could itself run the provider's 20-dial establishment loop (20 × 30s ≈ 645s,
// measured 706.6s in production). Nothing above interrupted it: MaxDuration is
// checked only at the turn boundary.
//
// GREEN: every retry shares ONE budget, so a stalled provider is cut at the
// budget and the summarizer fails fast with a typed, logged error.

// slowProvider blocks every call until the test context ends, counting attempts.
type slowProvider struct {
	mu       atomic.Int32
	blockFor time.Duration
}

func (p *slowProvider) n() int { return int(p.mu.Load()) }

func (p *slowProvider) wait(ctx context.Context) error {
	p.mu.Add(1)
	d := p.blockFor
	if d <= 0 {
		// Default to a bounded but budget-exceeding block. Bounded (not hours)
		// so a RED run against mutated/unfixed code terminates in seconds and can
		// be observed; still far above every budget used here, so the only thing
		// that can end it early is the budget itself.
		d = 3 * time.Second
	}
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-t.C:
		return nil
	}
}

func (p *slowProvider) Stream(ctx context.Context, _ llm.CompletionRequest) iter.Seq2[llm.StreamEvent, error] {
	return func(yield func(llm.StreamEvent, error) bool) {
		if err := p.wait(ctx); err != nil {
			yield(llm.StreamEvent{}, err)
			return
		}
		yield(llm.StreamEvent{Type: llm.SETextDelta, Text: "<summary>x</summary>"}, nil)
	}
}

func (p *slowProvider) Complete(ctx context.Context, _ llm.CompletionRequest) (llm.Message, string, llm.Usage, error) {
	if err := p.wait(ctx); err != nil {
		return llm.Message{}, "", llm.Usage{}, err
	}
	return llm.UserText("<summary>x</summary>"), "end_turn", llm.Usage{}, nil
}

// RED→GREEN 1: an unbounded provider is cut at the budget, not at the retry
// stack's 645-707s product.
func TestF222InlineCompactBudgetIsEnforced(t *testing.T) {
	t.Setenv(inlineCompactTimeoutEnv, "150ms")
	p := &slowProvider{}
	sum := ProviderSummarizer(p, 0, false)

	start := time.Now()
	_, err := sum(context.Background(), []llm.Message{llm.UserText("hi")})
	elapsed := time.Since(start)

	if err == nil {
		t.Fatal("GREEN: a provider that never answers must not produce a summary")
	}
	// Total budget, not per attempt: with 8 possible attempts a per-attempt cap
	// would allow ~8×150ms. Anything beyond a small multiple of the budget means
	// the budget is not shared.
	if elapsed > 1500*time.Millisecond {
		t.Fatalf("GREEN: budget must be ONE total, got %v for a 150ms budget (attempts=%d)", elapsed, p.n())
	}
	var timeoutErr *SummaryTimeoutError
	if !errors.As(err, &timeoutErr) {
		t.Fatalf("GREEN: error should be a typed budget expiry, got %T: %v", err, err)
	}
	if p.n() >= 8 {
		t.Fatalf("GREEN: retries must not each get a fresh budget; provider was called %d times", p.n())
	}
}

// RED→GREEN 2: the budget expiry must be reported as a TIMEOUT, never re-read as
// prompt-too-long or as a malformed request. Misclassification would either spend
// a forced compaction on it (IsOverflow) or surface without any retry
// (IsPermanentRequestError).
func TestF222TimeoutIsNotMisclassified(t *testing.T) {
	t.Setenv(inlineCompactTimeoutEnv, "100ms")
	sum := ProviderSummarizer(&slowProvider{}, 0, false)
	_, err := sum(context.Background(), []llm.Message{llm.UserText("hi")})
	if err == nil {
		t.Fatal("expected budget expiry")
	}
	if IsOverflow(err) {
		t.Fatalf("timeout must NOT classify as prompt-too-long: %v", err)
	}
	if llm.IsPermanentRequestError(err) {
		t.Fatalf("timeout must NOT classify as a permanent request error: %v", err)
	}
}

// RED→GREEN 3: a normal (fast) provider is completely unaffected — no behaviour
// change for the overwhelming majority of calls.
func TestF222FastProviderUnchanged(t *testing.T) {
	t.Setenv(inlineCompactTimeoutEnv, "5s")
	p := &countingSummarizerProvider{}
	sum := ProviderSummarizer(p, 0, false)
	got, err := sum(context.Background(), []llm.Message{llm.UserText("hi")})
	if err != nil {
		t.Fatalf("fast provider must succeed: %v", err)
	}
	if !strings.Contains(got, "ok") {
		t.Fatalf("summary text lost: %q", got)
	}
	if p.n() != 1 {
		t.Fatalf("fast provider should be called exactly once, got %d", p.n())
	}
}

// RED→GREEN 4: F192's thinking fallback MUST still work. The fallback is the one
// allowed retry for a model that rejects thinking.type=disabled; a budget must
// not disable it, and the retry must happen inside the same budget.
func TestF222ThinkingFallbackStillWorks(t *testing.T) {
	t.Setenv(inlineCompactTimeoutEnv, "5s")
	p := &countingSummarizerProvider{fail: func(call int, _ llm.CompletionRequest) error {
		if call == 1 {
			return errF192Production() // rejected thinking mode → one fallback
		}
		return nil
	}}
	sum := ProviderSummarizer(p, 0, false)
	got, err := sum(context.Background(), []llm.Message{llm.UserText("hi")})
	if err != nil {
		t.Fatalf("F192 thinking fallback must still recover: %v", err)
	}
	if !strings.Contains(got, "ok") {
		t.Fatalf("fallback produced no summary: %q", got)
	}
	if p.n() != 2 {
		t.Fatalf("expected exactly 2 calls (1 rejected + 1 fallback), got %d", p.n())
	}
}

// RED→GREEN 5: the permanent breaker must NOT be tripped by a timeout.
//
// c.tripped is a one-way latch (nothing ever resets it), so tripping it on a
// timeout would disable AutoCompact for the rest of the session — turning one
// transient stall into permanent un-compacted growth and a prompt-too-long death.
func TestF222TimeoutDoesNotTripBreaker(t *testing.T) {
	t.Setenv(inlineCompactTimeoutEnv, "80ms")
	c := New(smallWindow(), ProviderSummarizer(&slowProvider{}, 0, false))
	msgs := []llm.Message{bigMsg(llm.RoleUser, 4000), bigMsg(llm.RoleUser, 4000), bigMsg(llm.RoleUser, 4000)}

	for i := 0; i < maxAutoCompactFails+2; i++ {
		c.skippedUntil = time.Time{} // bypass the cooldown for this assertion
		if _, ok := c.autoCompact(context.Background(), msgs, 100, "auto"); ok {
			t.Fatal("a timed-out summary must not produce a boundary")
		}
	}
	if c.tripped {
		t.Fatal("GREEN: a budget expiry must NOT trip the permanent breaker (it never resets)")
	}
	if c.failures != 0 {
		t.Fatalf("GREEN: a budget expiry must not increment failures, got %d", c.failures)
	}
}

// RED→GREEN 6: on budget expiry the history is returned UNCHANGED — no boundary,
// no lost messages. This is the degradation contract query.go relies on: Pre
// returns the same slice, so the turn proceeds with the full history.
func TestF222TimeoutPreservesMessages(t *testing.T) {
	t.Setenv(inlineCompactTimeoutEnv, "80ms")
	c := New(smallWindow(), ProviderSummarizer(&slowProvider{}, 0, false))
	msgs := []llm.Message{bigMsg(llm.RoleUser, 4000), bigMsg(llm.RoleUser, 4000), bigMsg(llm.RoleUser, 4000)}
	out := c.Pre(context.Background(), msgs, 200000) // force the auto threshold
	if len(out) != len(msgs) {
		t.Fatalf("GREEN: history must be unchanged on timeout, got %d messages, want %d", len(out), len(msgs))
	}
	if boundaryCount(out) != 0 {
		t.Fatal("GREEN: a timed-out summary must not insert a boundary marker")
	}
	for i := range msgs {
		if &out[i] != &msgs[i] {
			t.Fatalf("GREEN: message %d must be the original value, history must not be rewritten", i)
		}
	}
}

// RED→GREEN 7: the cooldown prevents re-paying the full budget on every turn,
// while still allowing compaction to resume once it expires.
func TestF222CooldownSuppressesRepeatedAttempts(t *testing.T) {
	t.Setenv(inlineCompactTimeoutEnv, "60ms")
	p := &slowProvider{}
	c := New(smallWindow(), ProviderSummarizer(p, 0, false))
	msgs := []llm.Message{bigMsg(llm.RoleUser, 4000), bigMsg(llm.RoleUser, 4000), bigMsg(llm.RoleUser, 4000)}

	c.autoCompact(context.Background(), msgs, 100, "auto")
	after := p.n()
	if after == 0 {
		t.Fatal("first attempt should reach the provider")
	}
	// Immediate retries must be suppressed by the cooldown, not re-hit the provider.
	for i := 0; i < 5; i++ {
		if _, ok := c.autoCompact(context.Background(), msgs, 100, "auto"); ok {
			t.Fatal("cooled-down attempt must not compact")
		}
	}
	if p.n() != after {
		t.Fatalf("GREEN: cooldown must suppress provider calls, went %d → %d", after, p.n())
	}

	// After the cooldown it must try again (a recovered provider resumes).
	c.skippedUntil = time.Now().Add(-time.Second)
	c.autoCompact(context.Background(), msgs, 100, "auto")
	if p.n() <= after {
		t.Fatal("GREEN: after the cooldown AutoCompact must resume")
	}
}

// RED→GREEN 8: env parsing semantics — the knob must default ON, allow an
// explicit off, and never let a typo silently unbind the ceiling.
func TestF222BudgetEnvSemantics(t *testing.T) {
	t.Setenv(inlineCompactTimeoutEnv, "")
	if got := InlineCompactTimeout(); got != defaultInlineCompactTimeout {
		t.Fatalf("unset must default to %v, got %v", defaultInlineCompactTimeout, got)
	}
	t.Setenv(inlineCompactTimeoutEnv, "0")
	if got := InlineCompactTimeout(); got != 0 {
		t.Fatalf(`"0" must disable the budget, got %v`, got)
	}
	t.Setenv(inlineCompactTimeoutEnv, "not-a-duration")
	if got := InlineCompactTimeout(); got != defaultInlineCompactTimeout {
		t.Fatalf("invalid value must fall back to %v, got %v", defaultInlineCompactTimeout, got)
	}
	t.Setenv(inlineCompactTimeoutEnv, "90s")
	if got := InlineCompactTimeout(); got != 90*time.Second {
		t.Fatalf("valid value must be honoured, got %v", got)
	}
}
