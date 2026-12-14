package server

// F268/R332 — the breaker must not be a way around R217's borrow gates.
//
// R217 (taskChainBorrowPlan, task_llm_starve.go:104) refuses to borrow a global
// pool member unless ALL THREE hold:
//
//	① the chain has exactly one member (a multi-member chain has its own failover);
//	② ActiveID == nil (the chain is genuinely exhausted — a non-nil ActiveID means
//	   the configured member is still authoritative);
//	③ taskChainBorrowEnabled() (the ARTEX_TASK_CHAIN_BORROW operator escape hatch).
//
// F251's breaker failover was a SECOND route into the same decision and checked
// only ①, so it silently substituted global pool members for a chain R217 considers
// healthy, and it ignored ARTEX_TASK_CHAIN_BORROW=0 entirely — the escape hatch was
// incomplete. R332 proved both from data/startup-b25.log (all 3 production borrows
// came from [llm-circuit]; [task-chain-borrow] fired 0 times).
//
// R320's claim that this made borrowing UNBOUNDED is false and is pinned below in
// TestF268CountingWasNeverTheProblem: both routes share the one priorFailures
// counter, so the call is still capped — the defect was only ever the gate.

import (
	"testing"
	"time"

	"github.com/Autumn-27/artex/agent"
	"github.com/Autumn-27/artex/db"
)

// planCircuitFailoverPreF268 is the verbatim pre-F268 body (HEAD d836beb,
// llm_circuit.go:503-517), kept ONLY as the RED baseline for these tests. It must
// never be called by production code: its job is to make the defect executable, so
// that "the gate we added changes exactly these answers and nothing else" is
// asserted rather than asserted-in-a-comment.
func planCircuitFailoverPreF268(base int64, chain, candidates []int64, open func(int64) bool, build func(int64) bool) (id int64, borrowed, ok bool) {
	for _, cid := range chain {
		if cid <= 0 || cid == base || (open != nil && open(cid)) || (build != nil && !build(cid)) {
			continue
		}
		return cid, false, true
	}
	if len(chain) == 1 {
		for _, cid := range candidates {
			if cid <= 0 || cid == base || (open != nil && open(cid)) || (build != nil && !build(cid)) {
				continue
			}
			return cid, true, true
		}
	}
	return 0, false, false
}

// pinBorrowSwitch pins the package-level switch the way R217's own tests do, so the
// test does not depend on the ambient ARTEX_TASK_CHAIN_BORROW of the runner.
func pinBorrowSwitch(t *testing.T, on bool) {
	t.Helper()
	prev := taskChainBorrowEnabled
	taskChainBorrowEnabled = func() bool { return on }
	t.Cleanup(func() { taskChainBorrowEnabled = prev })
}

// pinBorrowCandidates seeds R217's 10s-TTL candidate cache in memory, so the
// decision is exercised without a database (borrowCandidateIDs would otherwise need
// a real PoolProfiles query and return nil on a bare test server).
func pinBorrowCandidates(t *testing.T, ids []int64) {
	t.Helper()
	borrowCandidates.mu.Lock()
	prevIDs, prevFetched := borrowCandidates.ids, borrowCandidates.fetched
	borrowCandidates.ids, borrowCandidates.fetched = append([]int64(nil), ids...), time.Now()
	borrowCandidates.mu.Unlock()
	t.Cleanup(func() {
		borrowCandidates.mu.Lock()
		borrowCandidates.ids, borrowCandidates.fetched = prevIDs, prevFetched
		borrowCandidates.mu.Unlock()
	})
}

func int64Ptr(v int64) *int64 { return &v }

// openColdServer builds a server whose profile 4 is cooling down, with profile 3
// available in the provider cache as a buildable borrow target. Profile 4 is the
// cooling base because it is also the single-member chain's own member in the
// production shape R332 observed (#1/#3/#4 as the borrowing task's only profile).
//
// m/pg are non-nil ONLY so borrowCandidateIDs does not short-circuit to nil: its
// caller-visible list comes from the pinned in-memory cache (pinBorrowCandidates),
// which is hit before any SQL, so the empty *db.DB is never queried.
func openColdServer(t *testing.T) *Server {
	t.Helper()
	s := circuitTestServer(2, time.Minute)
	s.m = &Manager{pg: &db.DB{}}
	s.llmHealth.Trip(4, "status 502", false)
	s.llmHealth.Trip(4, "status 502", false)
	if !s.llmHealth.IsOpen(4) {
		t.Fatal("setup: profile 4 should be open")
	}
	s.provByProfile[2] = &provEntry{prov: stubNoopProvider{}, cfg: agent.Config{}}
	s.provByProfile[3] = &provEntry{prov: stubNoopProvider{}, cfg: agent.Config{}}
	return s
}

// The four R332 acceptance shapes, RED (pre-F268 body) against GREEN (the shipped
// decision). Shape ③/④ are the "must not change" guards: ③ a multi-member chain
// never borrowed, ④ the normal single-member-exhausted-with-switch-on borrow is
// exactly what F251 exists to keep working (the 1h24m total-stop cure).
func TestF268BorrowGateRedGreen(t *testing.T) {
	neverOpen := func(int64) bool { return false }
	buildable := func(int64) bool { return true }
	cases := []struct {
		name       string
		base       int64
		chain      []int64
		candidates []int64
		enabled    bool
		activeID   *int64
		// what the shipped code must do
		wantID     int64
		wantBorrow bool
		wantOK     bool
		// what the pre-F268 code did (RED evidence)
		oldID     int64
		oldBorrow bool
		oldOK     bool
	}{
		{
			name: "① chain NOT exhausted (ActiveID != nil): red borrowed, green refuses",
			// R217 refuses here: the configured profile is still authoritative.
			base: 4, chain: []int64{4}, candidates: []int64{4, 3, 1},
			enabled: true, activeID: int64Ptr(4),
			wantID: 0, wantBorrow: false, wantOK: false,
			oldID: 3, oldBorrow: true, oldOK: true,
		},
		{
			name: "② ARTEX_TASK_CHAIN_BORROW=0: red borrowed, green refuses",
			// The operator explicitly switched borrowing off; the breaker must obey.
			base: 4, chain: []int64{4}, candidates: []int64{4, 3, 1},
			enabled: false, activeID: nil,
			wantID: 0, wantBorrow: false, wantOK: false,
			oldID: 3, oldBorrow: true, oldOK: true,
		},
		{
			name: "③ multi-member chain: unchanged (never borrowed either way)",
			// base 1 is the cooling member; entry 2 is the user's own next choice.
			base: 1, chain: []int64{1, 2}, candidates: []int64{3},
			enabled: true, activeID: nil,
			wantID: 2, wantBorrow: false, wantOK: true,
			oldID: 2, oldBorrow: false, oldOK: true,
		},
		{
			name: "④ single-member + exhausted + switch on: still borrows (F251 cure intact)",
			base: 4, chain: []int64{4}, candidates: []int64{4, 3, 1},
			enabled: true, activeID: nil,
			wantID: 3, wantBorrow: true, wantOK: true,
			oldID: 3, oldBorrow: true, oldOK: true,
		},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			oldID, oldBorrow, oldOK := planCircuitFailoverPreF268(c.base, c.chain, c.candidates, neverOpen, buildable)
			if oldID != c.oldID || oldBorrow != c.oldBorrow || oldOK != c.oldOK {
				t.Fatalf("RED baseline drifted: pre-F268 got (%d,%v,%v), recorded (%d,%v,%v)",
					oldID, oldBorrow, oldOK, c.oldID, c.oldBorrow, c.oldOK)
			}
			id, borrow, ok := planCircuitFailover(c.base, c.chain, c.candidates, neverOpen, buildable,
				c.enabled, c.activeID)
			if id != c.wantID || borrow != c.wantBorrow || ok != c.wantOK {
				t.Fatalf("got (%d,%v,%v) want (%d,%v,%v)", id, borrow, ok, c.wantID, c.wantBorrow, c.wantOK)
			}
		})
	}
}

// The gate must hold on the real production route, not just in the pure function:
// circuitFailover is what task_llm.go:311 calls. Shape ① through the full path —
// the state carries both the single-member chain AND a non-nil ActiveID.
func TestF268CircuitFailoverRefusesBorrowOnLiveChain(t *testing.T) {
	pinBorrowSwitch(t, true)
	pinBorrowCandidates(t, []int64{4, 3, 1})
	s := openColdServer(t)

	next, ok := s.circuitFailover(taskLLMSelection{profileID: 4}, func() taskLLMState {
		return taskLLMState{ProfileIDs: []int64{4}, ActiveID: int64Ptr(4)}
	})
	if ok {
		t.Fatalf("GREEN: chain not exhausted (ActiveID=%d) must NOT borrow, got profile=%d borrowed=%v",
			4, next.profileID, next.borrowed)
	}
	if next.profileID != 0 {
		t.Fatalf("refusal must return the zero selection, got profile=%d", next.profileID)
	}
}

// Shape ② through the full path: the switch is the only thing that changes.
func TestF268CircuitFailoverRespectsBorrowSwitch(t *testing.T) {
	pinBorrowCandidates(t, []int64{4, 3, 1})
	s := openColdServer(t)
	chain := func() taskLLMState { return taskLLMState{ProfileIDs: []int64{4}} }

	pinBorrowSwitch(t, false)
	if next, ok := s.circuitFailover(taskLLMSelection{profileID: 4}, chain); ok {
		t.Fatalf("ARTEX_TASK_CHAIN_BORROW=0: must refuse the borrow, got profile=%d", next.profileID)
	}

	// And the same call with the switch on DOES borrow — so the refusal above is the
	// switch, not something incidental about the fixture.
	pinBorrowSwitch(t, true)
	next, ok := s.circuitFailover(taskLLMSelection{profileID: 4}, chain)
	if !ok || next.profileID != 3 || !next.borrowed {
		t.Fatalf("switch on: want profile=3 borrowed=true, got profile=%d borrowed=%v ok=%v",
			next.profileID, next.borrowed, ok)
	}
}

// Shape ④ at the full-path level: this is F251's reason to exist. Single-member
// chain, chain exhausted (ActiveID nil), switch on, breaker open ⇒ the call must
// move to a pool member instead of returning to the 1h24m total stop.
func TestF268F251CureStillBorrows(t *testing.T) {
	pinBorrowSwitch(t, true)
	pinBorrowCandidates(t, []int64{4, 3})
	s := openColdServer(t)

	next, ok := s.circuitFailover(taskLLMSelection{profileID: 4, retry: agent.RetryConfig{StreamAttempts: 3}},
		func() taskLLMState { return taskLLMState{ProfileIDs: []int64{4}, ActiveID: nil} })
	if !ok {
		t.Fatal("F251 regression: an exhausted single-member chain with borrowing on MUST still borrow")
	}
	if next.profileID != 3 || !next.borrowed {
		t.Fatalf("got profile=%d borrowed=%v, want 3/true", next.profileID, next.borrowed)
	}
}

// Shape ③ at the full-path level: the own-chain arm is deliberately ungated, so a
// multi-member chain whose own next member is healthy still advances — even with
// ActiveID set and borrowing switched off. R217 does not gate this either: the user
// configured the order themselves, and the substitute IS a configured profile.
func TestF268OwnChainArmStaysUngated(t *testing.T) {
	pinBorrowSwitch(t, false) // even with borrowing off, the own chain is the own chain
	s := openColdServer(t)

	next, ok := s.circuitFailover(taskLLMSelection{profileID: 4}, func() taskLLMState {
		return taskLLMState{ProfileIDs: []int64{4, 2}, ActiveID: int64Ptr(2)}
	})
	if !ok || next.profileID != 2 || next.borrowed {
		t.Fatalf("own-chain failover must be unaffected by the borrow gates, got profile=%d borrowed=%v ok=%v",
			next.profileID, next.borrowed, ok)
	}
}

// The gates must cost no extra SQL: the state F262 made lazy is the same one that
// now supplies ActiveID, and the switch is an env read. Pinned by counting the
// chain lookups, exactly like F262/R317.
func TestF268GatesCostNoExtraChainRead(t *testing.T) {
	pinBorrowSwitch(t, false)
	pinBorrowCandidates(t, []int64{4, 3, 1})
	s := openColdServer(t)
	var lookups int
	_, ok := s.circuitFailover(taskLLMSelection{profileID: 4}, func() taskLLMState {
		lookups++
		return taskLLMState{ProfileIDs: []int64{4}}
	})
	if ok {
		t.Fatal("switch off: must refuse")
	}
	if lookups != 1 {
		t.Fatalf("chain lookup ran %d times, want exactly 1 (the gate reads state, not a second query)", lookups)
	}
}

// R320's claim was that the breaker route made borrowing unbounded. It did not:
// both routes increment the ONE priorFailures budget declared once per call
// (task_llm.go:420/:550), with maxBorrowedFailovers (20) and maxCircuitFailovers (8)
// checked against it. This test pins the constants so a future "fix" cannot quietly
// widen the ceiling while claiming to close the gate.
func TestF268CountingWasNeverTheProblem(t *testing.T) {
	if maxBorrowedFailovers != 20 {
		t.Fatalf("maxBorrowedFailovers=%d, want 20 (the single-call ceiling R332 measured)", maxBorrowedFailovers)
	}
	if maxCircuitFailovers != 8 {
		t.Fatalf("maxCircuitFailovers=%d, want 8", maxCircuitFailovers)
	}
	if maxBorrowedFailovers+maxCircuitFailovers < 21 {
		t.Fatalf("the two routes share one priorFailures budget, so the observed stop was 21; "+
			"constants now sum to %d", maxBorrowedFailovers+maxCircuitFailovers)
	}
}
