package llmpool

import (
	"context"
	"errors"
	"iter"
	"testing"

	"github.com/Autumn-27/norma/llm"
)

// F198: the breaker's hard-failure set is HTTP 401/402/403/404 only. A plan-cap
// 429 is normalized to 402 upstream by agent.quotaAwareTransport, so the breaker
// does trip — but only if the normalization actually ran. These tests pin both
// ends of that contract so a future refactor cannot silently drop it.
func TestF198_402FromQuotaNormalizationIsHard(t *testing.T) {
	if !isHardFailure(errors.New(`anthropic: status 402: {"message":"已达到 Token Plan 用量上限：请升级"}`)) {
		t.Fatal("normalized plan-cap 402 must be a hard failure (trip breaker immediately)")
	}
	// A bare 429 is pacing, not exhaustion: it must stay soft (softTripAfter).
	if isHardFailure(errors.New(`status 429: rate limit exceeded`)) {
		t.Fatal("plain 429 must stay a soft failure, not trip the breaker on the first hit")
	}
}

// A hard trip on the first failure must skip the profile for the next request,
// which is what stops the "burn 6 retries on a dead account" loop R161 measured.
func TestF198_HardTripCoolsProfileImmediately(t *testing.T) {
	reg := NewRegistry(nil, nil)
	p := New([]*Member{
		{ID: 1, Name: "dead-plan", Prov: stubProvider{err: errors.New(`status 402: 已达到 Token Plan 用量上限`)}},
		{ID: 2, Name: "backup", Prov: stubProvider{}},
	}, reg)

	_, _, _, err := p.Complete(context.Background(), llm.CompletionRequest{})
	if err != nil {
		t.Fatalf("failover to backup should succeed, got %v", err)
	}
	if !reg.IsOpen(1) {
		t.Fatal("dead plan-cap profile was not tripped after the first failure")
	}
	order := p.order(llm.CompletionRequest{})
	for _, m := range order {
		if m.ID == 1 {
			t.Fatal("tripped profile still in the failover order")
		}
	}
}

type stubProvider struct{ err error }

func (s stubProvider) Stream(context.Context, llm.CompletionRequest) iter.Seq2[llm.StreamEvent, error] {
	return func(yield func(llm.StreamEvent, error) bool) {}
}

func (s stubProvider) Complete(context.Context, llm.CompletionRequest) (llm.Message, string, llm.Usage, error) {
	if s.err != nil {
		return llm.Message{}, "", llm.Usage{}, s.err
	}
	return llm.Message{}, "", llm.Usage{}, nil
}
