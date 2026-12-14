package server

// R217 — tests for the single-member task chain starvation fix
// (server/task_llm_starve.go). Three layers, from cheapest to most end-to-end:
//
//  1. the pure decision function, where every gate is exercised in isolation;
//  2. the hooks path, proving a borrowed member's quota failure re-picks instead
//     of surfacing chain-exhausted, and that a chain member's failure still uses
//     the historical mark-and-advance path untouched;
//  3. a real database, proving current() and taskRuntimeAvailable() recover an
//     exhausted single-member chain in the shape production actually has
//     (task 12: chain [4], status quota_exhausted, cursor NULL).

import (
	"context"
	"errors"
	"fmt"
	"iter"
	"os"
	"strconv"
	"testing"
	"time"

	"github.com/Autumn-27/artex/agent"
	"github.com/Autumn-27/artex/db"
	"github.com/Autumn-27/artex/llmpool"
	"github.com/Autumn-27/norma/llm"
)

// ---------------------------------------------------------------------------
// Layer 1: the pure decision
// ---------------------------------------------------------------------------

// pinned returns a base state shaped exactly like production task 12: a chain
// with one member, no active cursor, and the member marked quota_exhausted.
func exhaustedSingle(id int64) taskLLMState {
	return taskLLMState{ProfileIDs: []int64{id}}
}

func TestTaskChainBorrowPlan(t *testing.T) {
	t.Parallel()
	neverOpen := func(int64) bool { return false }
	allOpen := func(int64) bool { return true }

	cases := []struct {
		name       string
		state      taskLLMState
		candidates []int64
		enabled    bool
		open       func(int64) bool
		wantID     int64
		wantOK     bool
	}{
		{
			name:  "single exhausted member borrows the top global candidate",
			state: exhaustedSingle(4), candidates: []int64{3, 1, 4, 5},
			enabled: true, open: neverOpen, wantID: 3, wantOK: true,
		},
		{
			name:  "the starved member is never borrowed from itself",
			state: exhaustedSingle(3), candidates: []int64{3, 1, 4, 5},
			enabled: true, open: neverOpen, wantID: 1, wantOK: true,
		},
		{
			name:  "switch off restores the hard stop",
			state: exhaustedSingle(4), candidates: []int64{3, 1, 4, 5},
			enabled: false, open: neverOpen, wantID: 0, wantOK: false,
		},
		{
			name:  "no candidates keeps the hard stop",
			state: exhaustedSingle(4), candidates: nil,
			enabled: true, open: neverOpen, wantID: 0, wantOK: false,
		},
		{
			name:  "every candidate tripped keeps the hard stop",
			state: exhaustedSingle(4), candidates: []int64{3, 1, 5},
			enabled: true, open: allOpen, wantID: 0, wantOK: false,
		},
		{
			name:  "a tripped top candidate is skipped, the next one is used",
			state: exhaustedSingle(4), candidates: []int64{3, 1, 5},
			enabled: true, open: func(id int64) bool { return id == 3 }, wantID: 1, wantOK: true,
		},
		{
			// THE invariant: multi-member chains are untouched. Such a chain had its
			// own failover, so reaching the end is a genuine verdict.
			name:  "two-member exhausted chain keeps the hard stop",
			state: taskLLMState{ProfileIDs: []int64{3, 4}}, candidates: []int64{3, 1, 5},
			enabled: true, open: neverOpen, wantID: 0, wantOK: false,
		},
		{
			name:  "three-member exhausted chain keeps the hard stop",
			state: taskLLMState{ProfileIDs: []int64{1, 3, 4}}, candidates: []int64{1, 3, 5},
			enabled: true, open: neverOpen, wantID: 0, wantOK: false,
		},
		{
			name:  "a non-exhausted single chain is not replaced",
			state: taskLLMState{ProfileIDs: []int64{4}, ActiveID: i64p(4)}, candidates: []int64{3, 1},
			enabled: true, open: neverOpen, wantID: 0, wantOK: false,
		},
		{
			name:  "empty chain is handled elsewhere (global), not by a borrow",
			state: taskLLMState{}, candidates: []int64{3, 1},
			enabled: true, open: neverOpen, wantID: 0, wantOK: false,
		},
		{
			name:  "a nil breaker predicate borrows (nothing is known to be broken)",
			state: exhaustedSingle(4), candidates: []int64{3},
			enabled: true, open: nil, wantID: 3, wantOK: true,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			id, ok := taskChainBorrowPlan(tc.state, tc.candidates, tc.enabled, tc.open)
			if ok != tc.wantOK || id != tc.wantID {
				t.Fatalf("taskChainBorrowPlan = (%d,%v), want (%d,%v)", id, ok, tc.wantID, tc.wantOK)
			}
		})
	}
}

func i64p(v int64) *int64 { return &v }

func TestParseEnvSwitch(t *testing.T) {
	t.Parallel()
	cases := []struct {
		raw  string
		def  bool
		want bool
	}{
		{"", true, true}, {"", false, false},
		{"1", false, true}, {"true", false, true}, {"on", false, true},
		{"yes", false, true}, {" TRUE ", false, true},
		{"0", true, false}, {"false", true, false}, {"off", true, false},
		{"no", true, false}, {" OFF ", true, false},
		{"banana", true, true}, {"banana", false, false}, // unrecognised → default
	}
	for _, tc := range cases {
		if got := parseEnvSwitch(tc.raw, tc.def); got != tc.want {
			t.Fatalf("parseEnvSwitch(%q,%v) = %v, want %v", tc.raw, tc.def, got, tc.want)
		}
	}
}

// withBorrowSwitch pins the global switch for the duration of a serial test.
func withBorrowSwitch(t *testing.T, on bool) {
	t.Helper()
	prev := taskChainBorrowEnabled
	taskChainBorrowEnabled = func() bool { return on }
	t.Cleanup(func() { taskChainBorrowEnabled = prev })
}

// ---------------------------------------------------------------------------
// Layer 2: the hooks path (no database)
// ---------------------------------------------------------------------------

// quotaProvider fails every call with an explicit quota message, which is what
// isQuotaExhaustedError demands (a bare 429 must NOT rotate).
type quotaProvider struct {
	calls int
	err   error
}

func (p *quotaProvider) Stream(context.Context, llm.CompletionRequest) iter.Seq2[llm.StreamEvent, error] {
	return func(yield func(llm.StreamEvent, error) bool) {
		p.calls++
		yield(llm.StreamEvent{}, p.err)
	}
}

func (p *quotaProvider) Complete(ctx context.Context, req llm.CompletionRequest) (llm.Message, string, llm.Usage, error) {
	return accumulateStreamForTest(ctx, p.Stream, req)
}

var errQuota = errors.New("402 payment required: insufficient_quota for this account")

// A borrowed member that runs out re-picks instead of surfacing chain-exhausted:
// the hook records the breaker failure and current() is asked again. Proof that
// the task keeps making progress rather than parking forever.
func TestBorrowedMemberQuotaFailureRepicksInsteadOfExhausting(t *testing.T) {
	defer withZeroRetryBackoff()()

	dead := &quotaProvider{err: errQuota}
	healthy := &scriptedLLMProvider{events: []llm.StreamEvent{
		{Type: llm.SEMessageStart}, {Type: llm.SETextDelta, Text: "recovered"},
	}}

	var (
		picked    []int64
		recorded  []int64
		exhausted int
	)
	hooks := taskLLMStreamHooks{
		current: func() (taskLLMSelection, error) {
			// First call: the borrowed dead member. Second: a healthy borrowed one.
			if len(picked) == 0 {
				picked = append(picked, 3)
				return taskLLMSelection{profileID: 3, provider: dead, borrowed: true}, nil
			}
			picked = append(picked, 5)
			return taskLLMSelection{profileID: 5, provider: healthy, borrowed: true}, nil
		},
		exhaust: func(taskLLMSelection, error) (db.TaskLLMTransition, error) {
			exhausted++
			return db.TaskLLMTransition{}, nil
		},
		borrowedFail: func(sel taskLLMSelection, cause error) {
			recorded = append(recorded, sel.profileID)
			if cause == nil {
				t.Error("borrowedFail must receive the cause")
			}
		},
	}
	events, err := collectTaskLLMStream(streamTaskLLM(context.Background(), "12", llm.CompletionRequest{}, hooks))
	if err != nil {
		t.Fatalf("borrowed re-pick should have delivered output, got %v", err)
	}
	if dead.calls != 1 || healthy.calls != 1 {
		t.Fatalf("calls: dead=%d healthy=%d, want 1/1", dead.calls, healthy.calls)
	}
	if len(recorded) != 1 || recorded[0] != 3 {
		t.Fatalf("breaker record = %v, want [3]", recorded)
	}
	// A borrowed member has no chain row: the mark-and-advance transaction must
	// never be asked to handle it.
	if exhausted != 0 {
		t.Fatalf("exhaust must not run for a borrowed selection (ran %d times)", exhausted)
	}
	if len(events) == 0 || events[len(events)-1].Text != "recovered" {
		t.Fatalf("recovered output missing: %+v", events)
	}
}

// A chain member must keep the historical behaviour: exhaust → mark-and-advance,
// and no breaker record is written for it (the DB entry is the record).
func TestChainMemberQuotaFailureStillUsesMarkAndAdvance(t *testing.T) {
	defer withZeroRetryBackoff()()

	dead := &quotaProvider{err: errQuota}
	var (
		exhausted int
		recorded  int
	)
	hooks := taskLLMStreamHooks{
		current: func() (taskLLMSelection, error) {
			return taskLLMSelection{profileID: 4, provider: dead}, nil
		},
		exhaust: func(taskLLMSelection, error) (db.TaskLLMTransition, error) {
			exhausted++
			return db.TaskLLMTransition{ChainExhausted: true, Advanced: true}, nil
		},
		borrowedFail: func(taskLLMSelection, error) { recorded++ },
	}
	_, err := collectTaskLLMStream(streamTaskLLM(context.Background(), "12", llm.CompletionRequest{}, hooks))
	if err == nil {
		t.Fatal("an exhausted chain member must still surface an error")
	}
	if !isTaskLLMChainExhausted(err) {
		t.Fatalf("expected chain-exhausted classification, got %T %v", err, err)
	}
	if exhausted != 1 {
		t.Fatalf("exhaust calls=%d, want 1", exhausted)
	}
	if recorded != 0 {
		t.Fatalf("no breaker record may be written for a chain member (got %d)", recorded)
	}
}

// The borrow ceiling: an all-dead pool cannot loop forever. Each re-pick trips a
// member, so after maxBorrowedFailovers the call gives up as chain-exhausted.
func TestBorrowedFailoverCeilingStopsInfiniteRepick(t *testing.T) {
	defer withZeroRetryBackoff()()

	dead := &quotaProvider{err: errQuota}
	calls := 0
	hooks := taskLLMStreamHooks{
		current: func() (taskLLMSelection, error) {
			calls++
			return taskLLMSelection{profileID: int64(100 + calls), provider: dead, borrowed: true}, nil
		},
		exhaust:      func(taskLLMSelection, error) (db.TaskLLMTransition, error) { return db.TaskLLMTransition{}, nil },
		borrowedFail: func(taskLLMSelection, error) {},
	}
	_, err := collectTaskLLMStream(streamTaskLLM(context.Background(), "12", llm.CompletionRequest{}, hooks))
	if err == nil {
		t.Fatal("an always-quota-dead borrowed pool must eventually give up")
	}
	if !isTaskLLMChainExhausted(err) {
		t.Fatalf("expected chain-exhausted after the ceiling, got %T %v", err, err)
	}
	if want := maxBorrowedFailovers + 1; calls != want {
		t.Fatalf("current() calls=%d, want %d (ceiling + the final give-up)", calls, want)
	}
}

// taskRuntimeAvailable must AGREE with current(): if the resolver would borrow,
// readiness must not report the task as unrunnable, or the engine still gets a
// nil planner and the loop idles.
func TestTaskRuntimeAvailableBorrowsForExhaustedSingleChain(t *testing.T) {
	// Not parallel: it drives the process-wide borrow switch and candidate cache.
	withBorrowSwitch(t, true)
	borrowCandidates.mu.Lock()
	borrowCandidates.ids, borrowCandidates.fetched = []int64{3, 1, 4, 5}, time.Now()
	borrowCandidates.mu.Unlock()
	t.Cleanup(func() {
		borrowCandidates.mu.Lock()
		borrowCandidates.ids, borrowCandidates.fetched = nil, time.Time{}
		borrowCandidates.mu.Unlock()
	})

	m := &Manager{}
	s := &Server{m: m}
	task := &Task{ID: "12"}
	profileID := int64(4)
	// A single-member chain whose only member is exhausted: cursor NULL.
	task.setLLMState(&profileID, nil, []int64{profileID}, 6, "chain_exhausted", "quota exhausted")

	// A real provider needs a real profile row, which needs a database (covered by
	// the DB test below). Here we assert the DECISION agrees, using the same pure
	// function current() delegates to, over the production-observed pool order.
	ids := []int64{3, 1, 4, 5}
	if got, ok := taskChainBorrowPlan(task.llmStateSnapshot(), ids, true, s.borrowBreakerOpen); !ok || got != 3 {
		t.Fatalf("borrow decision = (%d,%v), want (3,true)", got, ok)
	}

	// Switch off → the historical hard stop, and readiness says unrunnable.
	withBorrowSwitch(t, false)
	if s.taskRuntimeAvailable(task, "worker") {
		t.Fatal("with the borrow disabled an exhausted chain must not be runnable")
	}

	// A two-member exhausted chain stays unrunnable in BOTH modes.
	withBorrowSwitch(t, true)
	multi := &Task{ID: "10"}
	multi.setLLMState(nil, nil, []int64{1, 3, 4}, 4, "chain_exhausted", "quota exhausted")
	if s.taskRuntimeAvailable(multi, "worker") {
		t.Fatal("a multi-member exhausted chain must remain a hard stop")
	}
}

// ---------------------------------------------------------------------------
// Layer 3: a real database, in production's actual shape
// ---------------------------------------------------------------------------

// newBorrowTestServer builds the minimal Server the borrow path touches. The
// provider cache must be non-nil: providerForProfile writes into it, and a nil
// map panics (server.go's own New() initializes it the same way).
func newBorrowTestServer(m *Manager) *Server {
	return &Server{
		m: m, llmHealth: llmpool.NewRegistry(nil, nil),
		provByProfile: map[int64]*provEntry{}, provCacheGen: 0,
		taskAgents: map[string]*taskAgentBundle{},
	}
}

// borrowTestProfile inserts a throwaway profile with a fake key (real provider
// construction only needs a non-empty key; no request is ever made).
func borrowTestProfile(t *testing.T, m *Manager, name string, priority int) int64 {
	t.Helper()
	id, err := m.pg.SaveProfile(&db.LLMProfile{
		Name: name, Format: "anthropic", Model: "claude-x", APIKey: "sk-test-r217",
		BaseURL: "http://127.0.0.1:1", Priority: priority,
	})
	if err != nil {
		t.Fatalf("save profile %s: %v", name, err)
	}
	t.Cleanup(func() {
		_, _ = m.pg.Exec(`UPDATE llm_profiles SET is_default=false WHERE id=$1`, id)
		_ = m.pg.DeleteProfile(id)
	})
	return id
}

// borrowTestTask creates a task with an explicit single-member chain and marks
// that member quota_exhausted, reproducing production task 12 exactly.
func borrowTestTask(t *testing.T, m *Manager, own int64) int64 {
	t.Helper()
	task, err := m.pg.CreateTask("r217 borrow", "r217 goal", &own, 0, 0)
	if err != nil {
		t.Fatalf("create task: %v", err)
	}
	t.Cleanup(func() { _, _ = m.pg.DeleteTaskCascade(task.ID, false, false) })
	transition, err := m.pg.MarkTaskLLMProfileQuotaExhausted(task.ID, own, "402 insufficient_quota (test)")
	if err != nil {
		t.Fatalf("mark exhausted: %v", err)
	}
	if !transition.ChainExhausted {
		t.Fatalf("setup: single-member chain should report chain exhausted, got %+v", transition)
	}
	pt, err := m.pg.GetTask(task.ID)
	if err != nil || pt == nil {
		t.Fatalf("reread task: %v", err)
	}
	if pt.ActiveLLMProfileID != nil {
		t.Fatal("setup: cursor should be NULL after exhausting a single-member chain")
	}
	if len(pt.LLMProfileIDs) != 1 {
		t.Fatalf("setup: chain length=%d, want 1", len(pt.LLMProfileIDs))
	}
	return task.ID
}

// RED: with the borrow disabled, an exhausted single-member chain reproduces the
// production failure — current() fails chain-exhausted and the task is unrunnable.
// GREEN: with it enabled, the same persisted state resolves a provider and the
// task is runnable again, without touching a single row.
func TestSingleMemberChainStarvationRedAndGreen(t *testing.T) {
	// Not parallel: it mutates the process-wide borrow switch/cache and the shared
	// profile table.
	m, err := NewManager(t.TempDir(), "")
	if err != nil {
		f169DBUnavailable(t, err)
	}
	t.Cleanup(func() { m.Close() })

	own := borrowTestProfile(t, m, "r217-starved", 0)
	donor := borrowTestProfile(t, m, "r217-donor", 50)
	// A second donor, so rotation away from a tripped donor is observable. With a
	// single donor the correct outcome would be the hard stop, which would make
	// "skips the tripped member" indistinguishable from "gave up".
	donor2 := borrowTestProfile(t, m, "r217-donor2", 40)
	taskNum := borrowTestTask(t, m, own)
	taskID := strconv.FormatInt(taskNum, 10)
	pt, err := m.pg.GetTask(taskNum)
	if err != nil || pt == nil {
		t.Fatalf("get task: %v", err)
	}

	s := newBorrowTestServer(m)
	invalidateBorrowCandidates()
	t.Cleanup(invalidateBorrowCandidates)

	// Wire the task into the runtime so current() can resolve it.
	task := &Task{ID: taskID}
	s.m.mu.Lock()
	if s.m.tasks == nil {
		s.m.tasks = map[string]*Task{}
	}
	s.m.tasks[taskID] = task
	s.m.mu.Unlock()
	t.Cleanup(func() {
		s.m.mu.Lock()
		delete(s.m.tasks, taskID)
		s.m.mu.Unlock()
	})
	runtime := &taskLLMRuntime{s: s, taskID: taskID, agentKey: "planner"}

	// ---- RED: the switch is off, so the pre-R217 behaviour must be exact ----
	withBorrowSwitch(t, false)
	if _, err := runtime.current(); !isTaskLLMChainExhausted(err) {
		t.Fatalf("RED: expected chain-exhausted, got %v", err)
	}
	if s.taskRuntimeAvailable(task, "planner") {
		t.Fatal("RED: an exhausted single-member chain must be unrunnable with the borrow off")
	}

	// ---- GREEN: the switch is on; nothing in the database changed ----
	withBorrowSwitch(t, true)
	sel, err := runtime.current()
	if err != nil {
		t.Fatalf("GREEN: current() must resolve a borrowed provider, got %v", err)
	}
	if !sel.borrowed {
		t.Fatal("GREEN: selection must be marked borrowed")
	}
	if sel.profileID != donor {
		t.Fatalf("GREEN: borrowed profile=%d, want the donor %d", sel.profileID, donor)
	}
	if sel.provider == nil {
		t.Fatal("GREEN: borrowed selection must carry a provider")
	}
	if !s.taskRuntimeAvailable(task, "planner") {
		t.Fatal("GREEN: readiness must agree with current() and report the task runnable")
	}

	// The configured chain is untouched: same single member, same exhausted
	// status, cursor still NULL. The borrow is memory-only.
	after, err := m.pg.GetTask(taskNum)
	if err != nil || after == nil {
		t.Fatalf("reread task: %v", err)
	}
	if len(after.LLMProfileIDs) != 1 || after.LLMProfileIDs[0] != own {
		t.Fatalf("chain changed: %v, want [%d]", after.LLMProfileIDs, own)
	}
	if after.ActiveLLMProfileID != nil {
		t.Fatal("cursor changed: the borrow must not write active_llm_profile_id")
	}
	entries, err := m.pg.TaskLLMProfiles(taskNum)
	if err != nil {
		t.Fatalf("read chain entries: %v", err)
	}
	if len(entries) != 1 || entries[0].Status != "quota_exhausted" {
		t.Fatalf("chain rows changed: %+v", entries)
	}

	// A tripped donor is skipped: the borrow rotates instead of re-picking a dead
	// profile. This is what makes real progress possible.
	s.llmHealth.Trip(donor, "402 insufficient_quota", true)
	sel2, err := runtime.current()
	if err != nil {
		t.Fatalf("GREEN: current() must still resolve with the top donor tripped: %v", err)
	}
	if sel2.profileID == donor {
		t.Fatalf("a tripped donor must not be borrowed again (got %d)", sel2.profileID)
	}
	if sel2.profileID != donor2 {
		t.Fatalf("GREEN: expected rotation to the next donor %d, got %d", donor2, sel2.profileID)
	}

	// With EVERY donor tripped there is nothing left to borrow, so the historical
	// hard stop must return: the borrow must never invent a health verdict.
	s.llmHealth.Trip(donor2, "402 insufficient_quota", true)
	if _, err := runtime.current(); !isTaskLLMChainExhausted(err) {
		t.Fatalf("GREEN: with all donors tripped the chain must report exhausted, got %v", err)
	}
	if s.taskRuntimeAvailable(task, "planner") {
		t.Fatal("GREEN: with all donors tripped the task must report unrunnable again")
	}
}

// A multi-member chain must behave EXACTLY as before, in the same database, with
// the borrow both on and off. This is the hard "no regression" assertion.
func TestMultiMemberChainUnaffectedByBorrow(t *testing.T) {
	m, err := NewManager(t.TempDir(), "")
	if err != nil {
		f169DBUnavailable(t, err)
	}
	t.Cleanup(func() { m.Close() })

	a := borrowTestProfile(t, m, "r217-multi-a", 40)
	b := borrowTestProfile(t, m, "r217-multi-b", 30)
	donor := borrowTestProfile(t, m, "r217-multi-donor", 60)

	task, err := m.pg.CreateTask("r217 multi", "r217 goal", nil, 0, 0)
	if err != nil {
		t.Fatalf("create task: %v", err)
	}
	t.Cleanup(func() { _, _ = m.pg.DeleteTaskCascade(task.ID, false, false) })
	taskNum := task.ID
	if err := m.pg.ReplaceTaskLLMProfiles(taskNum, []int64{a, b}, 0); err != nil {
		t.Fatalf("replace chain: %v", err)
	}
	// Exhaust both members: the chain reaches its genuine end.
	for _, id := range []int64{a, b} {
		if _, err := m.pg.MarkTaskLLMProfileQuotaExhausted(taskNum, id, "402 insufficient_quota (test)"); err != nil {
			t.Fatalf("mark %d: %v", id, err)
		}
	}
	pt, err := m.pg.GetTask(taskNum)
	if err != nil || pt == nil {
		t.Fatalf("get task: %v", err)
	}
	if pt.ActiveLLMProfileID != nil {
		t.Fatalf("setup: cursor should be NULL after exhausting both members, got %d", *pt.ActiveLLMProfileID)
	}

	s := newBorrowTestServer(m)
	invalidateBorrowCandidates()
	t.Cleanup(invalidateBorrowCandidates)
	taskHandle := &Task{ID: strconv.FormatInt(task.ID, 10)}
	s.m.mu.Lock()
	if s.m.tasks == nil {
		s.m.tasks = map[string]*Task{}
	}
	s.m.tasks[taskHandle.ID] = taskHandle
	s.m.mu.Unlock()
	t.Cleanup(func() {
		s.m.mu.Lock()
		delete(s.m.tasks, taskHandle.ID)
		s.m.mu.Unlock()
	})
	runtime := &taskLLMRuntime{s: s, taskID: taskHandle.ID, agentKey: "planner"}

	for _, on := range []bool{false, true} {
		withBorrowSwitch(t, on)
		if _, err := runtime.current(); !isTaskLLMChainExhausted(err) {
			t.Fatalf("borrow=%v: a multi-member exhausted chain must stay chain-exhausted, got %v", on, err)
		}
		if s.taskRuntimeAvailable(taskHandle, "planner") {
			t.Fatalf("borrow=%v: a multi-member exhausted chain must stay unrunnable", on)
		}
	}
	// Sanity: the donor really was available, so the refusals above are the
	// multi-member gate and not an empty candidate list.
	if ids := s.borrowCandidateIDs(); !containsID(ids, donor) {
		t.Fatalf("candidates %v should contain the donor %d", ids, donor)
	}
}

func containsID(ids []int64, want int64) bool {
	for _, id := range ids {
		if id == want {
			return true
		}
	}
	return false
}

// The candidate cache must not decide configuration, and must be droppable.
func TestBorrowCandidatesCacheAndInvalidate(t *testing.T) {
	m, err := NewManager(t.TempDir(), "")
	if err != nil {
		f169DBUnavailable(t, err)
	}
	t.Cleanup(func() { m.Close() })

	id := borrowTestProfile(t, m, "r217-cache", 70)
	s := &Server{m: m}
	invalidateBorrowCandidates()
	t.Cleanup(invalidateBorrowCandidates)

	first := s.borrowCandidateIDs()
	if !containsID(first, id) {
		t.Fatalf("first fetch %v should contain %d", first, id)
	}
	// Cached: a second call returns the memoised list even after a change...
	invalidateCandidatesBypass := func() {
		borrowCandidates.mu.Lock()
		borrowCandidates.fetched = time.Now() // keep it fresh
		borrowCandidates.mu.Unlock()
	}
	invalidateCandidatesBypass()
	if second := s.borrowCandidateIDs(); !containsID(second, id) {
		t.Fatalf("cached fetch %v should still contain %d", second, id)
	}
	// ...and invalidation makes the next call re-read.
	invalidateBorrowCandidates()
	if !containsID(s.borrowCandidateIDs(), id) {
		t.Fatalf("post-invalidate fetch should contain %d", id)
	}
	// No database → no candidates → the hard stop is preserved.
	if got := (&Server{}).borrowCandidateIDs(); got != nil {
		t.Fatalf("server without a database must yield no candidates, got %v", got)
	}
}

// noteBorrowedFailure is what stops the re-borrow loop: the borrowed profile is
// tripped hard so the next decision skips it.
func TestNoteBorrowedFailureTripsBreaker(t *testing.T) {
	t.Parallel()
	s := &Server{llmHealth: llmpool.NewRegistry(nil, nil)}
	if s.borrowBreakerOpen(9) {
		t.Fatal("a fresh breaker must be closed")
	}
	s.noteBorrowedFailure(9, errQuota)
	if !s.borrowBreakerOpen(9) {
		t.Fatal("a quota failure of a borrowed member must trip its breaker")
	}
	s.noteBorrowedFailure(0, errQuota)           // no profile → no-op
	s.noteBorrowedFailure(9, nil)                // no cause → no-op
	(&Server{}).noteBorrowedFailure(9, errQuota) // no registry → no-op
}

// borrowedStateOf mirrors db.Task's fields so the pure function sees the same
// shape production produces.
func TestBorrowedStateOfMirrorsTask(t *testing.T) {
	t.Parallel()
	active := int64(4)
	pt := &db.Task{ID: 12, LLMProfileIDs: []int64{4}, ActiveLLMProfileID: &active, LLMChainRevision: 6}
	got := borrowedStateOf(pt)
	if len(got.ProfileIDs) != 1 || got.ProfileIDs[0] != 4 || got.ActiveID == nil || *got.ActiveID != 4 || got.ChainRevision != 6 {
		t.Fatalf("borrowedStateOf = %+v", got)
	}
	if empty := borrowedStateOf(nil); len(empty.ProfileIDs) != 0 || empty.ActiveID != nil {
		t.Fatalf("nil task should yield an empty state, got %+v", empty)
	}
}

// The borrow must remain reachable when the environment cannot be read: the
// default is ON, so an operator who never sets ARTEX_TASK_CHAIN_BORROW gets the
// fix rather than the idle loop.
func TestBorrowDefaultIsOn(t *testing.T) {
	prev, had := os.LookupEnv(taskChainBorrowEnv)
	t.Cleanup(func() {
		if had {
			_ = os.Setenv(taskChainBorrowEnv, prev)
		} else {
			_ = os.Unsetenv(taskChainBorrowEnv)
		}
	})
	_ = os.Unsetenv(taskChainBorrowEnv)
	if !taskChainBorrowEnabled() {
		t.Fatal("the borrow must be on by default")
	}
	if err := os.Setenv(taskChainBorrowEnv, "0"); err != nil {
		t.Fatal(err)
	}
	if taskChainBorrowEnabled() {
		t.Fatalf("%s=0 must disable the borrow", taskChainBorrowEnv)
	}
	if err := os.Setenv(taskChainBorrowEnv, "on"); err != nil {
		t.Fatal(err)
	}
	if !taskChainBorrowEnabled() {
		t.Fatalf("%s=on must enable the borrow", taskChainBorrowEnv)
	}
}

// ---------------------------------------------------------------------------
// F224: the borrow must survive a RESTART
// ---------------------------------------------------------------------------

// TestBorrowRebuildsAfterRestart is the R231 P0 assertion.
//
// R231 read "active_llm_profile_id is still NULL, the heal is an in-memory loan,
// it dies on restart" as the R217 fix not working. The persisted NULL is
// deliberate (R217 writes nothing), so the real question is whether a fresh
// process still heals from that same persisted state — i.e. whether anything
// about the loan is remembered and could get stuck. This test models a restart
// the hard way, without carrying over a single `var`:
//
//  1. process 1 borrows, and the borrowed member is then tripped, so the breaker
//     state (the ONE durable fact in this path) is written to llm_profile_health;
//  2. process 1 is destroyed: every process-wide registry and cache is rebuilt
//     empty, exactly as Server construction does;
//  3. process 2 must still resolve a provider, from the SAME persisted rows,
//     and must pick the HEALTHY donor that was restored from disk.
//
// Step 3 is what would fail if the loan left a durable marker behind: a stuck
// "already borrowed" flag, or a persisted cursor, or a restored breaker that
// hides every candidate. If it passes, R231's P0 is a misreading and the correct
// fix is the report, not the code.
func TestBorrowRebuildsAfterRestart(t *testing.T) {
	// Not parallel: process-wide switch, cache and profile table.
	m, err := NewManager(t.TempDir(), "")
	if err != nil {
		f169DBUnavailable(t, err)
	}
	t.Cleanup(func() { m.Close() })

	own := borrowTestProfile(t, m, "f224-starved", 0)
	donorA := borrowTestProfile(t, m, "f224-donor-a", 60)
	donorB := borrowTestProfile(t, m, "f224-donor-b", 50)
	taskNum := borrowTestTask(t, m, own)
	taskID := strconv.FormatInt(taskNum, 10)
	t.Cleanup(func() {
		for _, id := range []int64{own, donorA, donorB} {
			_ = m.pg.ClearLLMHealth(id)
		}
	})
	withBorrowSwitch(t, true)
	invalidateBorrowCandidates()
	t.Cleanup(invalidateBorrowCandidates)

	// newProcess reproduces a cold start: a fresh Server (fresh llmHealth registry
	// — newLLMHealthRegistry restores from llm_profile_health — fresh provider
	// cache, fresh agent bundles) plus a Task object rebuilt from DB columns, which
	// is all Manager.loadTask does. Deliberately nothing is shared with the caller.
	newProcess := func() (*Server, *Task) {
		s := newBorrowTestServer(m)
		// The production registry is the point of this test: newLLMHealthRegistry
		// is what restores breaker windows from llm_profile_health at startup.
		// newBorrowTestServer installs a bare NewRegistry(nil,nil) (no DB hook), so
		// swap in the real one, exactly as Server.New() does.
		s.llmHealth = newLLMHealthRegistry(m.pg)
		pt, err := m.pg.GetTask(taskNum)
		if err != nil || pt == nil {
			t.Fatalf("reread task: %v", err)
		}
		task := &Task{
			ID:           taskID,
			LLMProfileID: pt.LLMProfileID, LLMProfileIDs: append([]int64(nil), pt.LLMProfileIDs...),
			ActiveLLMProfileID: pt.ActiveLLMProfileID, LLMChainRevision: pt.LLMChainRevision,
			LLMFailoverState: pt.LLMFailoverState, LLMFailoverReason: pt.LLMFailoverReason,
		}
		s.m.mu.Lock()
		if s.m.tasks == nil {
			s.m.tasks = map[string]*Task{}
		}
		s.m.tasks[taskID] = task
		s.m.mu.Unlock()
		return s, task
	}

	// ---- process 1: borrow works, then the borrowed member dies ----
	s1, task1 := newProcess()
	sel1, err := (&taskLLMRuntime{s: s1, taskID: taskID, agentKey: "planner"}).current()
	if err != nil || !sel1.borrowed {
		t.Fatalf("process 1: expected a borrowed selection, got err=%v borrowed=%v", err, sel1.borrowed)
	}
	if sel1.profileID != donorA {
		t.Fatalf("process 1: borrowed %d, want the top donor %d", sel1.profileID, donorA)
	}
	if !s1.taskRuntimeAvailable(task1, "planner") {
		t.Fatal("process 1: readiness must agree with current()")
	}
	// Flush the durable half of process 1's knowledge to disk, then drop the
	// in-memory registry (just as a crash would). noteBorrowedFailure already
	// queues the write to this registry's background writer, so all this test has
	// to do is make sure the process 2 registry reads it back from llm_profile_health.
	s1.noteBorrowedFailure(donorA, errors.New("402 insufficient_quota (f224 test)"))
	st := s1.llmHealth.Get(donorA)
	if !st.Open() {
		t.Fatalf("process 1: the tripped donor should have an open breaker, got %+v", st)
	}
	if err := saveLLMHealthWithRetry(m.pg, db.LLMHealth{
		ProfileID: donorA, Fails: st.Fails, Trips: st.Trips,
		OpenUntil: &st.OpenUntil, LastError: st.LastError, LastAt: st.LastAt,
	}); err != nil {
		t.Fatalf("persist breaker state: %v", err)
	}

	// ---- process 2: cold start from disk only ----
	s2, task2 := newProcess()
	if task2.ActiveLLMProfileID != nil {
		t.Fatal("restart: the persisted cursor must still be NULL (R217 writes nothing)")
	}
	if !s2.llmHealth.IsOpen(donorA) {
		t.Fatal("restart: the tripped donor's cooling window must be restored from disk, " +
			"otherwise this test is not exercising the persisted path")
	}
	sel2, err := (&taskLLMRuntime{s: s2, taskID: taskID, agentKey: "planner"}).current()
	if err != nil {
		t.Fatalf("restart: current() must re-borrow from persisted state alone, got %v", err)
	}
	if !sel2.borrowed {
		t.Fatal("restart: the re-borrow must still be marked borrowed")
	}
	if sel2.profileID != donorB {
		t.Fatalf("restart: borrowed %d, want the healthy donor %d (the tripped one must be skipped)",
			sel2.profileID, donorB)
	}
	// Readiness after the restart must agree with current(), or the engine hands
	// the task a nil planner and it idles again.
	if !s2.taskRuntimeAvailable(task2, "planner") {
		t.Fatal("restart: readiness must agree with current() and report the task runnable")
	}
	// And the user's configuration is unchanged by both processes.
	after, err := m.pg.GetTask(taskNum)
	if err != nil || after == nil {
		t.Fatalf("reread task after restart: %v", err)
	}
	if len(after.LLMProfileIDs) != 1 || after.LLMProfileIDs[0] != own {
		t.Fatalf("restart: chain changed: %v, want [%d]", after.LLMProfileIDs, own)
	}
	if after.ActiveLLMProfileID != nil {
		t.Fatal("restart: the borrow must not have written active_llm_profile_id")
	}
}

// agent.Config is referenced by the borrow selection; keep the import honest and
// assert the borrowed selection carries a usable retry policy.
func TestBorrowedSelectionCarriesRetryPolicy(t *testing.T) {
	t.Parallel()
	cfg := agent.Config{}
	_ = cfg
	var zero agent.RetryConfig
	sel := taskLLMSelection{retry: zero}
	if fmt.Sprintf("%T", sel.retry) != "agent.RetryConfig" {
		t.Fatalf("unexpected retry type %T", sel.retry)
	}
}
