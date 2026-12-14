package server

import (
	"context"
	"iter"
	"testing"

	"github.com/Autumn-27/norma/llm"
)

// R169: taskLLMGuardKey collapsed every binding/global provider to ONE key.
//
// For profileID==0 it returned fmt.Sprintf("provider:%T", provider). %T is the
// CONCRETE TYPE, and every provider that reaches that path is wrapped in the same
// wrapper (*llmrec.Recorder, then *sidequestion.boundProvider), so two DIFFERENT
// LLM profiles produced the IDENTICAL key. The result was the mirror image of the
// F197 bug: a dead bound profile tripped the shared streak and stopped the
// same-provider retry layer for every OTHER bound profile in the process — the
// isolation the registry comment promises ("a broken profile does not poison a
// healthy one") did not exist on that path.
type r169StubProvider struct{ id string }

func (p *r169StubProvider) Stream(context.Context, llm.CompletionRequest) iter.Seq2[llm.StreamEvent, error] {
	return func(yield func(llm.StreamEvent, error) bool) {}
}

func (p *r169StubProvider) Complete(context.Context, llm.CompletionRequest) (llm.Message, string, llm.Usage, error) {
	return llm.Message{}, "", llm.Usage{}, nil
}

func TestR169GuardKeyDistinguishesSameTypeProviders(t *testing.T) {
	// Two distinct providers with the same concrete type, as the wrappers produce.
	a := &r169StubProvider{id: "dead"}
	b := &r169StubProvider{id: "healthy"}

	ka := taskLLMGuardKey(taskLLMSelection{provider: a})
	kb := taskLLMGuardKey(taskLLMSelection{provider: b})
	if ka == kb {
		t.Fatalf("two distinct providers share guard key %q: one dead provider would stop retries on the other", ka)
	}

	// The chain path is already keyed by profile id and must stay that way.
	if got := taskLLMGuardKey(taskLLMSelection{profileID: 7}); got != "profile:7" {
		t.Fatalf("chain guard key = %q, want profile:7", got)
	}
	// A nil provider still yields no key (guard disabled), not a bogus shared one.
	if got := taskLLMGuardKey(taskLLMSelection{}); got != "" {
		t.Fatalf("nil provider guard key = %q, want empty", got)
	}
}
