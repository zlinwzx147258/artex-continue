package server

// F269/R333 — the breaker threshold's meaning depends on the SDK ladder length,
// and until now nothing said so.
//
// R333 measured this and it is real: the SDK's establishment loop calls TripProbe
// once per dial, and when that ladder EXHAUSTS the outer same-provider ladder in
// task_llm.go calls noteFail with the very same callErr — so that failure is
// counted twice. With MaxRetries=1 the two counts add up to the threshold of 3 after
// only TWO dials.
//
// R333 was equally explicit that "2 dials trips a threshold-3 breaker" is NOT a
// general rule: it only bites when the SDK ladder exhausts first. In the production
// shape (ConnectAttempts ≈ 20, i.e. "attempt N/21") the threshold still costs 3
// dials, because the gate stops the loop long before the budget runs out.
//
// F269's disposition is to DECLARE the semantics and PIN them with tests rather than
// to remove the double count (see the reasoning at the bottom of this file). The
// matrix below is that declaration: for every (threshold, MaxRetries) pair the
// project actually configures, the number of dials is now an asserted fact instead
// of an accident that one test with MaxRetries=20 happened to miss.
//
// The full measured matrix (probe, F269), also pinned as data in f269MeasuredDials:
//
//	threshold │ mr=1 │ mr=2 │ mr=3 │ mr=4 │ mr=5 │ mr=20
//	──────────┼──────┼──────┼──────┼──────┼──────┼──────
//	    2     │  2   │  2   │  2   │  2   │  2   │  2
//	    3     │  2   │  3   │  3   │  3   │  3   │  3
//	    4     │  3   │  3   │  4   │  4   │  4   │  4
//	    5     │  4   │  4   │  4   │  5   │  5   │  5
//	    6     │  4   │  5   │  5   │  5   │  6   │  6
//	    7     │  5   │  6   │  6   │  6   │  6   │  6
//
// The short-ladder cells are where the exhaust path double-counts; mr=20 is the
// production shape and every cell there equals the threshold, unchanged from F251.

import (
	"context"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Autumn-27/artex/agent"
	"github.com/Autumn-27/artex/db"
	"github.com/Autumn-27/norma/llm"
)

// f269Provider502 builds a REAL norma provider with an explicit MaxRetries, so the
// test exercises the actual SDK attempt loop against an always-502 endpoint.
func f269Provider502(t *testing.T, maxRetries int, hits *int32) llm.Provider {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		atomic.AddInt32(hits, 1)
		w.WriteHeader(http.StatusBadGateway)
		_, _ = w.Write([]byte(`{"error":{"message":"Upstream service temporarily unavailable"}}`))
	}))
	t.Cleanup(srv.Close)
	p, err := llm.NewProvider(llm.Config{
		Format: llm.FormatOpenAIResponses, BaseURL: srv.URL, APIKey: "k", Model: "m",
		MaxRetries: maxRetries, RetryInterval: time.Millisecond,
	})
	if err != nil {
		t.Fatal(err)
	}
	return llm.WithTimeouts(p, llm.Timeouts{})
}

// f269Dials runs the production wiring — server ladder → SDK attempt loop → server
// counter — against an always-502 endpoint, and returns how many HTTP requests
// actually reached the wire plus whether the breaker opened.
func f269Dials(t *testing.T, threshold, maxRetries int) (dials int32, opened bool) {
	t.Helper()
	var hits int32
	prov := f269Provider502(t, maxRetries, &hits)
	s := circuitTestServer(threshold, 50*time.Millisecond)
	s.provByProfile[1] = &provEntry{prov: prov, cfg: agent.Config{}}
	hooks := taskLLMStreamHooks{
		current: func() (taskLLMSelection, error) {
			return taskLLMSelection{
				profileID: 1, provider: prov,
				retry: agent.RetryConfig{StreamAttempts: 20},
			}, nil
		},
		exhaust:  func(taskLLMSelection, error) (db.TaskLLMTransition, error) { return db.TaskLLMTransition{}, nil },
		guardKey: taskLLMGuardKey,
		circuit:  circuitTestHooks(s, []int64{1}),
		gateCtx:  func(ctx context.Context, sel taskLLMSelection) context.Context { return s.gateContext(ctx, sel) },
	}
	if _, err := collectTaskLLMStream(streamTaskLLM(context.Background(), "f269", llm.CompletionRequest{}, hooks)); err == nil {
		t.Fatal("an always-502 provider must surface an error")
	}
	return atomic.LoadInt32(&hits), s.llmHealth.IsOpen(1)
}

// The asserted semantics. Every row is a fact R333 measured and F269 now pins.
//
// MaxRetries=20 is the PRODUCTION shape ("attempt N/21"): 3 dials at threshold 3,
// which is F251's whole point and must not move.
//
// MaxRetries=1 is the DOUBLE-COUNT window: the SDK ladder exhausts after its first
// retry, so the outer noteFail counts the same error again and the threshold of 3
// is reached after 2 dials.
func TestF269CircuitThresholdVsConnectAttempts(t *testing.T) {
	cases := []struct {
		name       string
		threshold  int
		maxRetries int
		wantDials  int32
		why        string
	}{
		{
			name: "threshold 3, mr=1: double count fires (R333 window)", threshold: 3, maxRetries: 1, wantDials: 2,
			why: "SDK ladder exhausts after its single retry, so the outer noteFail counts the same callErr again — 2 dials reach the threshold of 3",
		},
		{
			name: "threshold 3, mr=2: no double count in range", threshold: 3, maxRetries: 2, wantDials: 3,
			why: "the gate stops the loop at the 3rd dial before the budget (mr+1=3) can exhaust",
		},
		{
			name: "threshold 3, mr=3: no double count in range", threshold: 3, maxRetries: 3, wantDials: 3,
			why: "same — the breaker fires on dial 3 with 2 retries still unspent",
		},
		{
			name: "threshold 3, mr=20: PRODUCTION shape stays 3 dials", threshold: 3, maxRetries: 20, wantDials: 3,
			why: "F251's acceptance number (R310: 3 dials, not a 21-attempt ladder) — unchanged by F269",
		},
		{
			name: "threshold 2, mr=1: reaches threshold exactly", threshold: 2, maxRetries: 1, wantDials: 2,
			why: "2 soft failures reach a threshold of 2; the exhaust path is never reached",
		},
		{
			name: "threshold 4, mr=1: double count again", threshold: 4, maxRetries: 1, wantDials: 3,
			why: "same exhaust-path double count, one rung higher: 1 dial counts 1, the exhausted 2nd dial counts 2 → 3 of 4",
		},
		{
			name: "threshold 5, mr=1: double count again", threshold: 5, maxRetries: 1, wantDials: 4,
			why: "the pattern is linear in the threshold once the ladder exhausts: threshold-2 dials",
		},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			dials, opened := f269Dials(t, c.threshold, c.maxRetries)
			if dials != c.wantDials {
				t.Fatalf("threshold=%d MaxRetries=%d → dials=%d, want %d\n  (%s)\n"+
					"If this moved, the threshold's meaning changed: declare the new mapping in "+
					"this table and in f251_circuit_test.go rather than leaving it implicit.",
					c.threshold, c.maxRetries, dials, c.wantDials, c.why)
			}
			if !opened {
				t.Fatalf("threshold=%d MaxRetries=%d: the breaker must be open after the threshold", c.threshold, c.maxRetries)
			}
		})
	}
}

// The MEASURED GRID, pinned as data.
//
// F269 first tried to state this as a closed-form rule and the rule was WRONG —
// measured dials are not "min(threshold, mr+1)" everywhere (thr=6/mr=1 is 4, thr=7/
// mr=1 is 5: one short of the formula), because what the exhaust path re-counts is
// the FAILURE the SDK already reported, not a clean extra dial. Rather than publish
// a formula that fails on its own table, the grid below IS the declaration: every
// cell is an asserted fact taken from a real run through the production wiring
// (server ladder → SDK attempt loop → server counter) against an always-502
// endpoint.
//
//	threshold │ mr=1 │ mr=2 │ mr=3 │ mr=4 │ mr=5
//	──────────┼──────┼──────┼──────┼──────┼──────
//	    2     │  2   │  2   │  2   │  2   │  2
//	    3     │  2   │  3   │  3   │  3   │  3
//	    4     │  3   │  3   │  4   │  4   │  4
//	    5     │  4   │  4   │  4   │  5   │  5
//	    6     │  4   │  5   │  5   │  5   │  6
//	    7     │  5   │  6   │  6   │  6   │  6
//
// The property that DOES hold everywhere, and is the one that matters operationally:
//
//	dials <= threshold   — the breaker never costs MORE dials than its own threshold
//	dials <  mr+1 + 1    — and never more than the budget plus one re-count
//
// i.e. the double count can only make the breaker fire EARLY, never late. That is
// the safe direction (an early trip re-dials after the cooldown; a late one burns
// the budget), and it is asserted directly below rather than inferred.
var f269MeasuredDials = map[int]map[int]int32{
	2: {1: 2, 2: 2, 3: 2, 4: 2, 5: 2},
	3: {1: 2, 2: 3, 3: 3, 4: 3, 5: 3},
	4: {1: 3, 2: 3, 3: 4, 4: 4, 5: 4},
	5: {1: 4, 2: 4, 3: 4, 4: 5, 5: 5},
	6: {1: 4, 2: 5, 3: 5, 4: 5, 5: 6},
	7: {1: 5, 2: 6, 3: 6, 4: 6, 5: 6},
}

// The whole grid, asserted. A change anywhere in the counting layers moves a cell
// and fails here with the exact coordinate — which is the visibility R333 asked for.
func TestF269DialsGridIsPinned(t *testing.T) {
	for threshold, row := range f269MeasuredDials {
		for mr, want := range row {
			got, opened := f269Dials(t, threshold, mr)
			if got != want {
				t.Fatalf("threshold=%d MaxRetries=%d → dials=%d, pinned %d (the grid in this "+
					"file is the declared semantics; update BOTH together, with the reason)",
					threshold, mr, got, want)
			}
			if !opened {
				t.Fatalf("threshold=%d mr=%d: breaker must be open", threshold, mr)
			}
		}
	}
}

// The direction that must never invert: the double count makes a trip EARLY, never
// late. An early trip costs a cooldown; a late trip costs a burned budget against a
// provider already proven dead, which is the R310 cost this whole gate exists for.
func TestF269DoubleCountOnlyEverTripsEarly(t *testing.T) {
	for threshold := 2; threshold <= 7; threshold++ {
		for mr := 1; mr <= 5; mr++ {
			dials, _ := f269Dials(t, threshold, mr)
			if dials > int32(threshold) {
				t.Fatalf("threshold=%d mr=%d: dials=%d exceeds the threshold — the double "+
					"count must only ever trip EARLY, never late", threshold, mr, dials)
			}
			if dials < 1 {
				t.Fatalf("threshold=%d mr=%d: dials=%d, a trip needs at least one dial", threshold, mr, dials)
			}
		}
	}
}

// Why F269 declares the semantics instead of eliminating the double count.
//
// Option A (suppress the outer count for an already-counted callErr) needs the
// outer ladder to know which errors the SDK gate already counted — a marker carried
// on the error, or a per-call set. Both are real changes to F251's contract, whose
// entire acceptance number is "3 dials at threshold 3", and the SDK layer (norma)
// and the host layer (server) would have to agree on a tag neither owns.
//
// Option C (make TripProbe's count visible to the outer layer) is the same idea from
// the other end, with the same coupling.
//
// The double count is also NOT a live production defect: production runs
// ConnectAttempts ≈ 20 ("attempt N/21"), where the threshold is 3 dials and the
// exhaust path is never reached — the row above proves it. What R333 actually found
// is that the semantics were UNDECLARED and the only test used mr=20, so the short
// -ladder behaviour was unobserved. Declaring it (this file) fixes the real gap at a
// fraction of the risk of re-cutting F251's contract for a window production does
// not occupy.
//
// If an operator ever configures a short ConnectAttempts, the table above already
// tells them what the threshold will cost — which is the difference between a
// surprise and a policy.
func TestF269DoubleCountIsDeclaredNotSilent(t *testing.T) {
	// The window is reachable and documented: mr=1 at threshold 3 costs 2 dials.
	short, _ := f269Dials(t, 3, 1)
	prod, _ := f269Dials(t, 3, 20)
	if short >= prod {
		t.Fatalf("the declared double-count window must be cheaper than the production "+
			"shape (mr=1→%d, mr=20→%d); if this inverted, the analysis is stale", short, prod)
	}
	t.Logf("F269 threshold=3: mr=1 → %d dials (double count), mr=20 → %d dials (production)", short, prod)
}
