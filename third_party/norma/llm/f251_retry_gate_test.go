package llm

// F251/R310 — the establishment-retry gate.
//
// Production (startup-b24b.log) spent 21 attempts × ~20.4s ≈ 428s on ONE logical
// request against an endpoint returning 502 for minutes, because every attempt in
// the budget was spent whether or not the endpoint was already known dead. These
// tests pin the two halves of the fix:
//
//   - a gate that denies stops the ladder at the denial (3 dials, not 21);
//   - with NO gate the full ladder still runs (this file changes nothing for the
//     callers and tests that predate it).

import (
	"context"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"
)

// always502 counts every request and answers 502, the production shape.
func always502(t *testing.T) (*httptest.Server, *int32) {
	t.Helper()
	var hits int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		atomic.AddInt32(&hits, 1)
		w.WriteHeader(http.StatusBadGateway)
		_, _ = w.Write([]byte(`{"error":{"message":"Upstream service temporarily unavailable"}}`))
	}))
	t.Cleanup(srv.Close)
	return srv, &hits
}

func gateTestProvider(srv *httptest.Server, maxRetries int) Provider {
	p, err := NewProvider(Config{
		Format: FormatOpenAIResponses, BaseURL: srv.URL, APIKey: "k", Model: "m",
		MaxRetries: maxRetries, RetryInterval: time.Millisecond,
	})
	if err != nil {
		panic(err)
	}
	return p
}

// RED before F251: the ladder ignored the breaker and dialed all 21 attempts.
// GREEN after: the gate counts 3 failures, denies the 4th re-attempt, and the one
// logical request costs 3 dials.
func TestF251GateStopsLadderAfterThreshold(t *testing.T) {
	srv, hits := always502(t)
	p := gateTestProvider(srv, 20) // production MaxRetries=20 → "attempt N/21"

	var seen int
	ctx := WithRetryGate(context.Background(), func(string) bool {
		seen++
		return seen < 3 // allow 2 re-attempts after the first failure → 3 dials total
	})
	_, _, _, err := p.Complete(ctx, CompletionRequest{Messages: []Message{{Role: RoleUser, Content: []ContentBlock{{Type: BlockText, Text: "hi"}}}}})
	if err == nil {
		t.Fatal("a provider that always 502s must return an error")
	}
	if got := atomic.LoadInt32(hits); got != 3 {
		t.Fatalf("requests=%d, want 3 (gate must stop the 21-attempt ladder at the threshold)", got)
	}
	if seen != 3 {
		t.Fatalf("gate called %d times, want 3 (once per failed attempt)", seen)
	}
}

// No gate on the context → the full ladder runs, byte-for-byte the old behaviour.
func TestF251WithoutGateKeepsFullLadder(t *testing.T) {
	srv, hits := always502(t)
	p := gateTestProvider(srv, 20)
	_, _, _, err := p.Complete(context.Background(), CompletionRequest{Messages: []Message{{Role: RoleUser, Content: []ContentBlock{{Type: BlockText, Text: "hi"}}}}})
	if err == nil {
		t.Fatal("a provider that always 502s must return an error")
	}
	if got := atomic.LoadInt32(hits); got != 21 {
		t.Fatalf("requests=%d, want 21 (no gate = historical full ladder)", got)
	}
}

// The gate is never consulted for the FIRST attempt: a half-open probe (the only
// case where the breaker has just expired) must be allowed to run once. A gate that
// always denies therefore still produces exactly one dial.
func TestF251GateNeverBlocksFirstAttempt(t *testing.T) {
	srv, hits := always502(t)
	p := gateTestProvider(srv, 20)
	ctx := WithRetryGate(context.Background(), func(string) bool { return false })
	if _, _, _, err := p.Complete(ctx, CompletionRequest{Messages: []Message{{Role: RoleUser, Content: []ContentBlock{{Type: BlockText, Text: "hi"}}}}}); err == nil {
		t.Fatal("want error")
	}
	if got := atomic.LoadInt32(hits); got != 1 {
		t.Fatalf("requests=%d, want 1 (first attempt always runs; gate only blocks re-attempts)", got)
	}
}

// The error a gated stop returns must still be the classified form the caller's
// quota/failover classifiers parse ("<prefix>: status 502: ..."), not a bare
// context error — otherwise a status-dependent branch downstream would misfire.
func TestF251GatedStopKeepsClassifiedError(t *testing.T) {
	srv, _ := always502(t)
	p := gateTestProvider(srv, 20)
	ctx := WithRetryGate(context.Background(), func(string) bool { return false })
	_, _, _, err := p.Complete(ctx, CompletionRequest{Messages: []Message{{Role: RoleUser, Content: []ContentBlock{{Type: BlockText, Text: "hi"}}}}})
	if err == nil {
		t.Fatal("want error")
	}
	if s := HTTPStatus(err); s != 502 {
		t.Fatalf("gate stop lost the status: err=%v (status=%d)", err, s)
	}
}
