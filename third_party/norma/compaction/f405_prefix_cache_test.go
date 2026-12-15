package compaction

import (
	"context"
	"iter"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/Autumn-27/norma/llm"
)

// F405: Hot consecutive turns above microThreshold (60%) must NOT run sliding
// MicroCompact; only once the prompt cache has been idle >= CacheIdleTTL should
// idle-gated MicroCompact clear stale tool results.
func TestF405HotTurnsSkipMicroCompactIdleTurnRunsIt(t *testing.T) {
	now := time.Date(2026, 12, 14, 12, 0, 0, 0, time.UTC)
	c := New(Config{
		ContextWindow:   128000,
		MaxOutputTokens: 8000,
		CacheIdleTTL:    5 * time.Minute,
	}, nil)
	c.nowFn = func() time.Time { return now }

	// eff = 120000, micro = 72000, emergency = 102000.
	msgs := manyReadPairs(microKeepRecent + 4) // 4 eligible old Read results

	// Turn 1..5: hot turns 15s apart at 80,000 tokens (above 60% micro, below 85% emergency).
	for turn := range 5 {
		msgs = append(msgs, toolPair("Read", "hot"+strconv.Itoa(turn), strings.Repeat("a", 200))...)
		out := c.Pre(context.Background(), msgs, 80000)
		if got := countCleared(out); got != 0 {
			t.Fatalf("turn %d (hot): MicroCompact mutated prefix cache, cleared=%d", turn, got)
		}
		msgs = out
		now = now.Add(15 * time.Second)
	}

	// Cache idles for 5m01s -> cache is now cold -> MicroCompact runs cleanly.
	now = now.Add(5*time.Minute + time.Second)
	out := c.Pre(context.Background(), msgs, 80000)
	wantCleared := 4 + 5 // initial 4 extra + 5 hot turns added beyond microKeepRecent
	if got := countCleared(out); got != wantCleared {
		t.Fatalf("idle-expired turn: cleared=%d, want %d", got, wantCleared)
	}

	// Subsequent hot turn (10s later) with another Read must stay 100% cache-identical.
	now = now.Add(10 * time.Second)
	out = append(out, toolPair("Read", "post_idle", strings.Repeat("b", 200))...)
	out2 := c.Pre(context.Background(), out, 80000)
	if got := countCleared(out2); got != wantCleared {
		t.Fatalf("post-idle hot turn slid MicroCompact: cleared=%d, want %d", got, wantCleared)
	}
}

// F405: Near the context ceiling (>= 85% emergencyMicroThreshold), MicroCompact
// clears in one clean batch and stamps cooldown so subsequent hot turns stay
// cache-identical rather than sliding 1 tool result per turn.
func TestF405EmergencyMicroCompactBatchAndCooldown(t *testing.T) {
	now := time.Date(2026, 12, 14, 12, 0, 0, 0, time.UTC)
	c := New(Config{
		ContextWindow:   128000,
		MaxOutputTokens: 8000,
	}, nil) // summarize=nil so only MicroCompact is exercised
	c.nowFn = func() time.Time { return now }

	// eff = 120000, emergency = 102000.
	msgs := manyReadPairs(microKeepRecent + 6) // 6 eligible old Read results

	// Turn 1: hits emergency ceiling (103,000 >= 102,000) -> clears all 6 in one batch.
	out := c.Pre(context.Background(), msgs, 103000)
	if got := countCleared(out); got != 6 {
		t.Fatalf("emergency batch: cleared=%d, want 6", got)
	}

	// Turns 2..6 (5 hot turns during cooldown): each appends a Read, still at 103,000,
	// yet MUST NOT slide 1 result per turn.
	for i := range microEmergencyCooldownTurns {
		now = now.Add(10 * time.Second)
		out = append(out, toolPair("Read", "cd"+strconv.Itoa(i), strings.Repeat("c", 200))...)
		out = c.Pre(context.Background(), out, 103000)
		if got := countCleared(out); got != 6 {
			t.Fatalf("cooldown turn %d: MicroCompact slid during cooldown, cleared=%d want 6", i+1, got)
		}
	}

	// Turn 7 (cooldown elapsed): clears the next batch of 5 at once.
	now = now.Add(10 * time.Second)
	out = c.Pre(context.Background(), out, 103000)
	if got := countCleared(out); got != 6+microEmergencyCooldownTurns {
		t.Fatalf("post-cooldown batch: cleared=%d, want %d", got, 6+microEmergencyCooldownTurns)
	}
}

// F405: On Turn 1 of a resumed session (lastInputTokens == 0), MicroCompact must
// NOT inflate EstimateTokens by 4/3 to trigger prematurely when actual estimated
// tokens are below microThreshold (or below emergency ceiling on a fresh compactor).
func TestF405ResumeTurn1DoesNotFalseTriggerMicroCompact(t *testing.T) {
	c := New(Config{
		ContextWindow:   128000,
		MaxOutputTokens: 8000,
	}, nil)
	// eff = 120000, micro = 72000, emergency = 102000.
	// Build 10 Read pairs totaling ~60,000 estimated tokens (240,000 chars):
	// old count = 60,000 * 4/3 = 80,000 > 72,000 (used to falsely trigger!).
	var msgs []llm.Message
	for i := range 10 {
		msgs = append(msgs, toolPair("Read", "r"+strconv.Itoa(i), strings.Repeat("x", 24000))...)
	}
	// Even if cache looks idle, EstimateTokens (~60K) < microThreshold (72K) -> must NOT clear!
	c.RecordAPICall(time.Now().Add(-10 * time.Minute))
	out := c.Pre(context.Background(), msgs, 0)
	if got := countCleared(out); got != 0 {
		t.Fatalf("Resume Turn-1 falsely triggered MicroCompact via 4/3 overestimate: cleared=%d", got)
	}
}

// F405: predictiveOver must not fire prematurely at 51% on 64K or 75% on 128K
// when ample headroom remains, while keeping 200K+ boundaries intact.
func TestF405PredictiveOverHeadroomOn64KAnd128K(t *testing.T) {
	c64 := New(Config{ContextWindow: 64000, MaxOutputTokens: 8000}, nil)
	// eff=56000; 51.6% of 64K is 33024, 65% is 41600 — neither should fire predictiveOver.
	if c64.predictiveOver(33600) {
		t.Fatalf("64K window fired predictiveOver prematurely at 33600 (52.5%% of 64K)")
	}
	if c64.predictiveOver(42000) {
		t.Fatalf("64K window fired predictiveOver prematurely at 42000 (65.6%% of 64K)")
	}
	if !c64.predictiveOver(50000) {
		t.Fatalf("64K window should fire predictiveOver near ceiling (50000 / 56000 eff)")
	}

	c128 := New(Config{ContextWindow: 128000, MaxOutputTokens: 8000}, nil)
	// eff=120000; 75.8% of 128K is 97024, emergency is 102000 — neither should fire predictiveOver.
	if c128.predictiveOver(97500) {
		t.Fatalf("128K window fired predictiveOver prematurely at 97500 (76.2%% of 128K)")
	}
	if c128.predictiveOver(102000) {
		t.Fatalf("128K window fired predictiveOver at emergency threshold 102000")
	}
	if !c128.predictiveOver(106000) {
		t.Fatalf("128K window should fire predictiveOver near ceiling (106000 / 120000 eff)")
	}
}

// F405: Forked-prefix AutoCompact preserves parent System, DynamicBoundary,
// Tools, and leading SystemReminder, while standalone callers without parent
// prefix fall back cleanly to summarySystemPrompt with Tools == nil.
func TestF405ForkedPrefixAutoCompactSummarizer(t *testing.T) {
	parentSys := []string{"You are ARTEX worker.", "Dynamic project context."}
	parentTools := []llm.ToolSchema{
		{Name: "Bash", Description: "run shell", InputSchema: map[string]any{"type": "object"}},
		{Name: "Read", Description: "read file", InputSchema: map[string]any{"type": "object"}},
	}
	parentReminder := "<system-reminder>\nToday's date is 2026-12-14.\n</system-reminder>"

	t.Run("compactor_SetSummaryPrefix_forks_parent_prefix", func(t *testing.T) {
		p := &captureProvider{reply: "<summary>FORKED DIGEST</summary>"}
		c := New(Config{ContextWindow: 200000, MaxOutputTokens: 8000, KeepRecent: 2}, ProviderSummarizer(p, 8000, false))
		c.SetSummaryPrefix(parentSys, 1, parentTools, parentReminder)

		var msgs []llm.Message
		for i := range 6 {
			msgs = append(msgs, llm.UserText("msg-"+strconv.Itoa(i)))
		}
		out := c.Pre(context.Background(), msgs, 190000)
		if boundaryCount(out) != 1 {
			t.Fatalf("expected AutoCompact boundary, got %d", boundaryCount(out))
		}
		if len(p.reqs) != 1 {
			t.Fatalf("provider calls=%d, want 1", len(p.reqs))
		}
		req := p.reqs[0]
		if len(req.System) != 2 || req.System[0] != parentSys[0] || req.System[1] != parentSys[1] {
			t.Fatalf("forked summary lost parent System: got %v, want %v", req.System, parentSys)
		}
		if req.DynamicBoundary != 1 {
			t.Fatalf("forked summary DynamicBoundary=%d, want 1", req.DynamicBoundary)
		}
		if len(req.Tools) != 2 || req.Tools[0].Name != "Bash" || req.Tools[1].Name != "Read" {
			t.Fatalf("forked summary lost parent Tools: %+v", req.Tools)
		}
		if len(req.Messages) != 1+4+1 { // SystemReminder + 4 head msgs + compactPrompt
			t.Fatalf("len(req.Messages)=%d, want 6", len(req.Messages))
		}
		if req.Messages[0].Text() != parentReminder {
			t.Fatalf("leading SystemReminder mismatch: got %q", req.Messages[0].Text())
		}
		if !strings.Contains(req.Messages[len(req.Messages)-1].Text(), "CRITICAL: Respond with TEXT ONLY") {
			t.Fatalf("trailing compactPrompt missing")
		}
	})

	t.Run("standalone_without_prefix_uses_summarySystemPrompt", func(t *testing.T) {
		p := &captureProvider{reply: "<summary>STANDALONE</summary>"}
		sum := ProviderSummarizer(p, 8000, false)
		got, err := sum(context.Background(), []llm.Message{llm.UserText("hello")})
		if err != nil {
			t.Fatalf("standalone summarizer failed: %v", err)
		}
		if got != "Summary:\nSTANDALONE" {
			t.Fatalf("got %q", got)
		}
		req := p.reqs[0]
		if len(req.System) != 1 || req.System[0] != summarySystemPrompt {
			t.Fatalf("standalone should fall back to summarySystemPrompt, got %v", req.System)
		}
		if len(req.Tools) != 0 {
			t.Fatalf("standalone should send nil Tools, got %+v", req.Tools)
		}
	})

	t.Run("forked_empty_text_with_tools_retries_without_tools", func(t *testing.T) {
		calls := 0
		p := &captureProvider{}
		ctx := WithSummaryPrefix(context.Background(), SummaryPrefix{
			System: parentSys,
			Tools:  parentTools,
		})
		// Custom provider: returns empty text when Tools is set, summary when Tools is nil.
		prov := &emptyWithToolsProvider{onCall: func(req llm.CompletionRequest) string {
			calls++
			p.reqs = append(p.reqs, req)
			if len(req.Tools) > 0 {
				return "" // simulated tool-only output
			}
			return "<summary>RECOVERED</summary>"
		}}
		got, err := ProviderSummarizer(prov, 8000, true)(ctx, []llm.Message{llm.UserText("hello")})
		if err != nil {
			t.Fatalf("expected recovery retry without tools, got %v", err)
		}
		if got != "Summary:\nRECOVERED" {
			t.Fatalf("got %q, want Summary:\\nRECOVERED", got)
		}
		if calls != 2 || len(p.reqs[0].Tools) != 2 || len(p.reqs[1].Tools) != 0 {
			t.Fatalf("expected 2 calls (with tools -> without tools), got calls=%d", calls)
		}
	})
}

type emptyWithToolsProvider struct {
	onCall func(req llm.CompletionRequest) string
}

func (p *emptyWithToolsProvider) Stream(ctx context.Context, req llm.CompletionRequest) iter.Seq2[llm.StreamEvent, error] {
	panic("unused in nonStreaming test")
}

func (p *emptyWithToolsProvider) Complete(_ context.Context, req llm.CompletionRequest) (llm.Message, string, llm.Usage, error) {
	txt := p.onCall(req)
	var content []llm.ContentBlock
	if txt != "" {
		content = []llm.ContentBlock{llm.TextBlock(txt)}
	}
	return llm.Message{Role: llm.RoleAssistant, Content: content}, "end_turn", llm.Usage{}, nil
}
