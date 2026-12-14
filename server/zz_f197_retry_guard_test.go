package server

import (
	"context"
	"errors"
	"iter"
	"sync"
	"testing"
	"time"

	"github.com/Autumn-27/artex/agent"
	"github.com/Autumn-27/artex/db"
	"github.com/Autumn-27/norma/llm"
)

// countingFailProvider always fails pre-commit with the same transient error and
// counts attempts atomically, so concurrent workers can share it.
type countingFailProvider struct {
	failErr error
	mu      sync.Mutex
	calls   int
}

func (p *countingFailProvider) count() int {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.calls
}

func (p *countingFailProvider) Stream(context.Context, llm.CompletionRequest) iter.Seq2[llm.StreamEvent, error] {
	return func(yield func(llm.StreamEvent, error) bool) {
		p.mu.Lock()
		p.calls++
		p.mu.Unlock()
		// A non-committing event then the failure: mirrors a gateway that returns
		// 200, opens the stream, then drops before any content (the F197 shape).
		if !yield(llm.StreamEvent{Type: llm.SEMessageStart}, nil) {
			return
		}
		yield(llm.StreamEvent{}, p.failErr)
	}
}

func (p *countingFailProvider) Complete(context.Context, llm.CompletionRequest) (llm.Message, string, llm.Usage, error) {
	return llm.Message{}, "", llm.Usage{}, p.failErr
}

// guardTestHooks wires a selection with a fixed retry budget plus the shared
// guard, so the cross-call ceiling — not the per-request one — is what bounds it.
func guardTestHooks(prov llm.Provider, retries int, guard retryGuard) taskLLMStreamHooks {
	return taskLLMStreamHooks{
		current: func() (taskLLMSelection, error) {
			return taskLLMSelection{
				profileID: 11,
				provider:  prov,
				retry:     agent.RetryConfig{StreamAttempts: retries},
			}, nil
		},
		exhaust: func(taskLLMSelection, error) (db.TaskLLMTransition, error) {
			return db.TaskLLMTransition{}, nil
		},
		guard:    guard,
		guardKey: taskLLMGuardKey,
	}
}

// TestRetryGuardBoundsConcurrentWorkers is the F197 red test.
//
// Production (R161) ran 15 workers on one task, each spending the full per-call
// ladder of 20 attempts against the same failing openai-responses profile: the
// log spent 20+ minutes printing "(1/20)" because every worker counted its own
// attempts and none could see the others. The aggregate was the bug, so the
// assertion is on the TOTAL number of provider calls across all workers.
func TestRetryGuardBoundsConcurrentWorkers(t *testing.T) {
	defer withZeroRetryBackoff()()
	const (
		workers = 15
		retries = 20
	)
	prov := &countingFailProvider{failErr: errors.New("openai-responses: stream error")}
	reg := newRetryGuardRegistry()
	guard := retryGuard{trip: sameProviderSharedFailures, fail: reg.fail, pass: reg.pass}

	var wg sync.WaitGroup
	for i := 0; i < workers; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			hooks := guardTestHooks(prov, retries, guard)
			_, err := collectTaskLLMStream(streamTaskLLM(context.Background(), "14", llm.CompletionRequest{}, hooks))
			if err == nil {
				t.Error("a provider that never recovers must surface an error")
			}
		}()
	}
	wg.Wait()

	// Without the shared guard this is workers*(retries+1) = 315 calls.
	// With it, the process-wide streak stops at the cap: the first worker may
	// spend up to the cap, and each concurrently-started worker adds at most one
	// probe before seeing the exhausted streak.
	if got, limit := prov.count(), workers+sameProviderSharedFailures+workers; got > limit {
		t.Fatalf("provider calls=%d, want <= %d (workers=%d retries=%d): the shared budget did not bound the fleet",
			got, limit, workers, retries)
	}
	if got := prov.count(); got < 2 {
		t.Fatalf("provider calls=%d, want retries to still happen before giving up", got)
	}
	t.Logf("bounded: %d provider calls for %d workers (unbounded would be %d)", prov.count(), workers, workers*(retries+1))
}

// The shared guard must NOT suppress ordinary retries: one worker with a
// transient failure that clears still recovers, which is the pre-F197 behaviour.
func TestRetryGuardDoesNotBreakNormalRetry(t *testing.T) {
	defer withZeroRetryBackoff()()
	prov := &flakyThenOKProvider{
		failCount: 2,
		failErr:   errors.New("dial tcp: connection reset by peer"),
		okEvents:  []llm.StreamEvent{{Type: llm.SETextDelta, Text: "ok"}},
	}
	reg := newRetryGuardRegistry()
	guard := retryGuard{trip: sameProviderSharedFailures, fail: reg.fail, pass: reg.pass}

	events, err := collectTaskLLMStream(streamTaskLLM(context.Background(), "7", llm.CompletionRequest{}, guardTestHooks(prov, 20, guard)))
	if err != nil {
		t.Fatalf("a transient failure that clears must still be retried to success: %v", err)
	}
	if prov.calls != 3 {
		t.Fatalf("provider calls=%d, want 3 (1 initial + 2 retries)", prov.calls)
	}
	if len(events) == 0 || events[len(events)-1].Text != "ok" {
		t.Fatalf("recovered stream missing its output: %+v", events)
	}
	// A success must clear the streak, so the next failure gets a fresh budget.
	if n := reg.fail("profile:11"); n != 1 {
		t.Fatalf("streak after recovery=%d, want 1 (recovery must reset it)", n)
	}
}

// A zero guard (no Server wired, e.g. plain unit tests / legacy callers) keeps
// the historical unbounded behaviour rather than silently capping retries.
func TestRetryGuardZeroIsUnbounded(t *testing.T) {
	var g retryGuard
	if g.retire("profile:11") {
		t.Fatal("a zero guard must never retire a provider")
	}
	g.recovered("profile:11") // must not panic with nil funcs
}

// The streak is per provider: a dead profile must not suppress retries destined
// for a healthy one.
func TestRetryGuardKeyIsPerProvider(t *testing.T) {
	reg := newRetryGuardRegistry()
	for i := 0; i < sameProviderSharedFailures; i++ {
		reg.fail("profile:11")
	}
	guard := retryGuard{trip: sameProviderSharedFailures, fail: reg.fail, pass: reg.pass}
	if !guard.retire("profile:11") {
		t.Fatal("profile 11 should be retired after the cap")
	}
	if guard.retire("profile:22") {
		t.Fatal("profile 22 must keep its own independent budget")
	}
}

// A permanently failing profile past the cap surfaces the error promptly instead
// of burning the whole ladder — the "N attempts then a clear error" requirement.
func TestRetryGuardStopsEarlyAndSurfacesError(t *testing.T) {
	defer withZeroRetryBackoff()()
	prov := &countingFailProvider{failErr: errors.New("openai-responses: stream error")}
	reg := newRetryGuardRegistry()
	guard := retryGuard{trip: 3, fail: reg.fail, pass: reg.pass}

	start := time.Now()
	_, err := collectTaskLLMStream(streamTaskLLM(context.Background(), "7", llm.CompletionRequest{}, guardTestHooks(prov, 20, guard)))
	if err == nil {
		t.Fatal("persistent failure must surface an error")
	}
	if prov.count() > 3 {
		t.Fatalf("provider calls=%d, want <= 3: the guard should stop the replay loop", prov.count())
	}
	if elapsed := time.Since(start); elapsed > 5*time.Second {
		t.Fatalf("gave up after %v, expected promptly", elapsed)
	}
}
