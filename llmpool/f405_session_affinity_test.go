package llmpool

import (
	"context"
	"fmt"
	"sync"
	"testing"
	"time"

	"github.com/Autumn-27/norma/llm"
	"github.com/Autumn-27/norma/transcript"
)

func TestF405EqualRankSessionAffinity(t *testing.T) {
	a, b, c := okProv("a", "A"), okProv("b", "B"), okProv("c", "C")
	head := member(1, "head", RankActive, failProv("head", 402))
	reg := NewRegistry(nil, nil)
	p := New([]*Member{
		head,
		member(2, "a", 5, a),
		member(3, "b", 5, b),
		member(4, "c", 5, c),
	}, reg)

	// Trip head once so requests route to the 3 equal-rank backups.
	ctx1 := transcript.WithSessionID(context.Background(), "exp1-worker-i42")
	firstChoice, err := drain(p.Stream(ctx1, llm.CompletionRequest{}))
	if err != nil {
		t.Fatalf("initial failover failed: %v", err)
	}

	// Subsequent turns of the SAME session must always stay on the exact same
	// equal-rank member (both Stream and Complete), never rotating per turn.
	for turn := 2; turn <= 10; turn++ {
		got, err := drain(p.Stream(ctx1, llm.CompletionRequest{}))
		if err != nil {
			t.Fatalf("turn %d stream error: %v", turn, err)
		}
		if got != firstChoice {
			t.Fatalf("turn %d drifted to %q (want sticky %q)", turn, got, firstChoice)
		}
		msg, _, _, err := p.Complete(ctx1, llm.CompletionRequest{})
		if err != nil {
			t.Fatalf("turn %d complete error: %v", turn, err)
		}
		if msg.Text() != firstChoice {
			t.Fatalf("turn %d complete drifted to %q (want sticky %q)", turn, msg.Text(), firstChoice)
		}
	}

	// Distinct sessions still spread across the equal-rank group via FNV-1a.
	seen := map[string]int{}
	for i := 0; i < 32; i++ {
		sctx := transcript.WithSessionID(context.Background(), fmt.Sprintf("exp1-worker-i%d", i+100))
		got, err := drain(p.Stream(sctx, llm.CompletionRequest{}))
		if err != nil {
			t.Fatalf("session %d failed: %v", i, err)
		}
		seen[got]++
	}
	if len(seen) < 2 {
		t.Fatalf("expected FNV-1a to distribute distinct sessions across equal-rank members, got %v", seen)
	}
}

func TestF405FailoverStickinessNoMidSessionSnapBack(t *testing.T) {
	// Primary A fails on its first call (402), then becomes healthy again.
	primary := &fakeProv{
		name: "primary",
		events: [][]llm.StreamEvent{
			nil,
			{{Type: llm.SETextDelta, Text: "A"}},
		},
		errs: []error{
			fmt.Errorf("openai: status 402: quota exhausted"),
			nil,
		},
	}
	backup := okProv("backup", "B")
	reg := NewRegistry(nil, nil)
	p := New([]*Member{
		member(1, "primary", RankActive, primary),
		member(2, "backup", 5, backup),
	}, reg)

	sess1 := transcript.WithSessionID(context.Background(), "exp9-worker-i1")
	got, err := drain(p.Stream(sess1, llm.CompletionRequest{}))
	if err != nil || got != "B" {
		t.Fatalf("turn 1 failover = (%q, %v), want (\"B\", nil)", got, err)
	}
	if !reg.IsOpen(1) {
		t.Fatal("setup: primary should have tripped after 402")
	}

	// Simulate primary's cooldown expiring mid-session.
	reg.Reset(1)
	if reg.IsOpen(1) {
		t.Fatal("setup: primary should be closed after reset")
	}

	// Existing session sess1 must stay pinned to warm backup B instead of snapping
	// back to cold primary A (both Stream and Complete).
	for i := 0; i < 4; i++ {
		got, err := drain(p.Stream(sess1, llm.CompletionRequest{}))
		if err != nil || got != "B" {
			t.Fatalf("sess1 post-recovery stream #%d = (%q, %v), want sticky \"B\"", i+1, got, err)
		}
		msg, _, _, err := p.Complete(sess1, llm.CompletionRequest{})
		if err != nil || msg.Text() != "B" {
			t.Fatalf("sess1 post-recovery complete #%d = (%q, %v), want sticky \"B\"", i+1, msg.Text(), err)
		}
	}
	if primary.calls != 1 {
		t.Fatalf("sess1 snapped back to primary after cooldown expired (primary.calls=%d, want 1)", primary.calls)
	}

	// A brand-new session with no pin uses the recovered primary A cleanly.
	sess2 := transcript.WithSessionID(context.Background(), "exp9-worker-i2")
	got2, err := drain(p.Stream(sess2, llm.CompletionRequest{}))
	if err != nil || got2 != "A" {
		t.Fatalf("new session sess2 = (%q, %v), want recovered primary \"A\"", got2, err)
	}
	if primary.calls != 2 {
		t.Fatalf("primary.calls=%d, want 2", primary.calls)
	}

	// If pinned backup B subsequently trips, sess1 fails over cleanly to primary A
	// and updates its pin to A.
	reg.Trip(2, "status 402: backup down", true)
	gotAfterBackupTrip, err := drain(p.Stream(sess1, llm.CompletionRequest{}))
	if err != nil || gotAfterBackupTrip != "A" {
		t.Fatalf("sess1 failover off tripped backup = (%q, %v), want \"A\"", gotAfterBackupTrip, err)
	}
}

func TestF405SessionPinTTLAndBoundedLRUCap(t *testing.T) {
	now := time.Date(2026, 12, 14, 18, 0, 0, 0, time.UTC)
	primary := okProv("primary", "A")
	backup := okProv("backup", "B")
	reg := NewRegistry(nil, nil)
	p := New([]*Member{
		member(1, "primary", RankActive, primary),
		member(2, "backup", 5, backup),
	}, reg)
	p.pinCap = 3
	p.pinTTL = 30 * time.Minute
	p.nowFn = func() time.Time { return now }

	// Pin s1 to backup B (ID 2).
	p.pinSession("s1", 2)
	ctx1 := transcript.WithSessionID(context.Background(), "s1")
	if got, err := drain(p.Stream(ctx1, llm.CompletionRequest{})); err != nil || got != "B" {
		t.Fatalf("before TTL expiry: got (%q, %v), want B", got, err)
	}

	// Advance clock past TTL (31m): pin must expire and s1 returns to primary A.
	now = now.Add(31 * time.Minute)
	if got, err := drain(p.Stream(ctx1, llm.CompletionRequest{})); err != nil || got != "A" {
		t.Fatalf("after TTL expiry: got (%q, %v), want A", got, err)
	}

	// Verify bounded LRU eviction respects pinCap = 3.
	p.pinSession("k1", 2)
	p.pinSession("k2", 2)
	p.pinSession("k3", 2)
	// Touch k1 so k2 becomes the least-recently-used entry.
	if id, ok := p.pinnedMember("k1"); !ok || id != 2 {
		t.Fatalf("k1 should still be pinned: (%d, %v)", id, ok)
	}
	p.pinSession("k4", 2)
	p.pinMu.Lock()
	mapLen := len(p.pinMap)
	lruLen := p.pinLRU.Len()
	p.pinMu.Unlock()
	if mapLen != 3 || lruLen != 3 {
		t.Fatalf("bounded pin cache size = (%d, %d), want (3, 3)", mapLen, lruLen)
	}
	if _, ok := p.pinnedMember("k2"); ok {
		t.Fatal("least-recently-used entry k2 should have been evicted")
	}
	for _, kept := range []string{"k1", "k3", "k4"} {
		if id, ok := p.pinnedMember(kept); !ok || id != 2 {
			t.Fatalf("expected %s to remain pinned, got (%d, %v)", kept, id, ok)
		}
	}
}

func TestF405SessionPinConcurrencySafety(t *testing.T) {
	a, b := okProv("a", "A"), okProv("b", "B")
	p := New([]*Member{
		member(1, "a", 5, a),
		member(2, "b", 5, b),
	}, NewRegistry(nil, nil))
	p.pinCap = 16

	var wg sync.WaitGroup
	for g := 0; g < 8; g++ {
		wg.Add(1)
		go func(id int) {
			defer wg.Done()
			for i := 0; i < 20; i++ {
				ctx := transcript.WithSessionID(context.Background(), fmt.Sprintf("sess-%d-%d", id, i%4))
				if _, err := drain(p.Stream(ctx, llm.CompletionRequest{})); err != nil {
					t.Errorf("stream err: %v", err)
				}
				if _, _, _, err := p.Complete(ctx, llm.CompletionRequest{}); err != nil {
					t.Errorf("complete err: %v", err)
				}
			}
		}(g)
	}
	wg.Wait()
}
