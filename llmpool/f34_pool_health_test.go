package llmpool

import (
	"context"
	"fmt"
	"strings"
	"testing"

	"github.com/Autumn-27/norma/llm"
)

// A member that dies AFTER emitting output cannot be retried (that would
// duplicate the turn), but the failure must still be visible to the breaker.
// Before, the mid-stream error path returned without Trip or Pass, so a member
// that reliably died mid-stream was never cooled down and stayed the chain head,
// failing every request the same way.
func TestMidStreamFailureTripsBreaker(t *testing.T) {
	a := &fakeProv{
		name:   "a",
		events: [][]llm.StreamEvent{{{Type: llm.SETextDelta, Text: "partial"}}},
		errs:   []error{fmt.Errorf("anthropic: status 500: mid-stream drop")},
	}
	reg := NewRegistry(nil, nil)
	p := New([]*Member{member(1, "a", 10, a), member(2, "b", 5, okProv("b", "full"))}, reg)

	// One mid-stream failure is transient, so it must be COUNTED (Fails) even
	// though it does not yet open the breaker.
	if _, err := drain(p.Stream(context.Background(), llm.CompletionRequest{})); err == nil {
		t.Fatal("mid-stream error should surface")
	}
	if got := reg.Get(1).Fails; got != 1 {
		t.Fatalf("mid-stream failure not recorded by the breaker: Fails=%d after 1 failure", got)
	}

	// Repeated mid-stream failures must eventually cool the member down.
	for range softTripAfter {
		_, _ = drain(p.Stream(context.Background(), llm.CompletionRequest{}))
	}
	if !reg.IsOpen(1) {
		t.Fatal("a member that keeps dying mid-stream was never cooled down")
	}
}

// The last-resort probe must respect WHY every member was filtered. If the head
// is excluded because its context window cannot hold the request, probing it is a
// guaranteed 400 that also trips the breaker on a deterministic failure — prefer
// a member that was only cooling down.
func TestLastResortPrefersCoolingMemberOverTooSmallHead(t *testing.T) {
	small, big := okProv("small", "s"), okProv("big", "b")
	ms := member(1, "small", RankActive, small)
	ms.WindowTokens = 10 // far too small for the request below
	mb := member(2, "big", 5, big)
	reg := NewRegistry(nil, nil)
	reg.Trip(2, "402", true) // big is cooling, but its window fits
	p := New([]*Member{ms, mb}, reg)

	req := llm.CompletionRequest{Messages: []llm.Message{llm.UserText(strings.Repeat("x", 5000))}}
	order := p.order(req)
	if len(order) != 1 || order[0] != mb {
		t.Fatalf("last resort chose the too-small head instead of the cooling member: %+v", order)
	}
}
