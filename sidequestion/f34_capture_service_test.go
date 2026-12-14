package sidequestion

import (
	"context"
	"errors"
	"iter"
	"strings"
	"testing"

	"github.com/Autumn-27/norma/llm"
)

// RunID orders snapshots for the consumers that keep only the newest
// (RunID, Version). A wall-clock step backwards must not produce a RunID that is
// <= the previous one, or the newer snapshot is discarded as stale and the
// side-question context silently stops updating.
func TestNextRunIDIsStrictlyIncreasing(t *testing.T) {
	prev := nextRunID()
	for i := 0; i < 1000; i++ {
		got := nextRunID()
		if got <= prev {
			t.Fatalf("RunID went backwards: %d after %d", got, prev)
		}
		prev = got
	}
}

// Invalid UTF-8 in stored tool output used to walk the rune-boundary backoff past
// zero to -1, and the next text[n] panicked. It must refuse the chunk instead.
func TestSummarizeRejectsChunkWithNoRuneBoundary(t *testing.T) {
	// The chunk must be smaller than the text (so a cut is attempted) and above
	// the 1 KiB floor, while every byte up to the cut is a continuation byte, so
	// no valid split point exists and the backoff reaches 0.
	const window = 12000
	var called bool
	p := fakeProvider{complete: func(context.Context, llm.CompletionRequest) (llm.Message, string, llm.Usage, error) {
		called = true
		return assistant("summary"), "end_turn", llm.Usage{}, nil
	}}
	b := &contextBuilder{service: SideQuestionService{Provider: p}, window: window}

	_, err := b.summarize(context.Background(), "prior", strings.Repeat("\x80", 200000))
	if err == nil {
		t.Fatal("chunk with no rune boundary was accepted")
	}
	if called {
		t.Fatal("summarizer was invoked with an unsplittable chunk")
	}
}

// A reply the model truncated at its output limit must not be reported as a
// finished answer: the tail is missing and the caller cannot tell.
func TestAnswerReportsTruncatedStopReason(t *testing.T) {
	for _, streaming := range []bool{false, true} {
		name := map[bool]string{true: "stream", false: "atomic"}[streaming]
		t.Run(name, func(t *testing.T) {
			p := fakeProvider{
				complete: func(context.Context, llm.CompletionRequest) (llm.Message, string, llm.Usage, error) {
					return assistant("cut off here"), "max_tokens", llm.Usage{OutputTokens: 9}, nil
				},
				stream: func(context.Context, llm.CompletionRequest) iter.Seq2[llm.StreamEvent, error] {
					return func(y func(llm.StreamEvent, error) bool) {
						y(llm.StreamEvent{Type: llm.SETextDelta, Text: "cut off here"}, nil)
						y(llm.StreamEvent{Type: llm.SEMessageDelta, StopReason: "max_tokens"}, nil)
						y(llm.StreamEvent{Type: llm.SEMessageStop}, nil)
					}
				},
			}
			out, err := (SideQuestionService{Provider: p}).Answer(context.Background(), fixture(), streaming, nil)
			if !errors.Is(err, ErrTruncated) {
				t.Fatalf("truncated reply reported as complete: out=%+v err=%v", out, err)
			}
			if out.Text == "" {
				t.Fatal("partial text must still be returned for the transcript")
			}
		})
	}
}

// A real provider error must survive a simultaneous context cancellation:
// overwriting it with ctx.Err() hid the actual cause (503,
// context_length_exceeded) behind a generic "context canceled".
func TestAnswerKeepsProviderErrorOverContextError(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	providerErr := errors.New("openai: status 503: upstream unavailable")
	p := fakeProvider{complete: func(context.Context, llm.CompletionRequest) (llm.Message, string, llm.Usage, error) {
		cancel() // cancellation lands before Answer inspects ctx
		return llm.Message{}, "", llm.Usage{}, providerErr
	}}
	_, err := (SideQuestionService{Provider: p}).Answer(ctx, fixture(), false, nil)
	if !errors.Is(err, providerErr) {
		t.Fatalf("provider error was masked by the context error: %v", err)
	}
}
