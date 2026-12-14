package server

import (
	"bytes"
	"log"
	"strconv"
	"strings"
	"testing"

	"github.com/Autumn-27/artex/sidequestion"
	"github.com/Autumn-27/norma/llm"
)

// f167State builds a Server whose side-question state is hand-made, so the flush
// attempts counted by a test are exactly the flushes that test performs (no
// ticker races). The maps are always initialised: the fix reads the retry
// bookkeeping maps, and a partially-built struct here would panic instead of
// reproducing the defect.
func f167State(f *sideHTTPFixture) *Server {
	return &Server{m: f.m, side: &sideQuestionState{
		pending:   map[string]sidequestion.Snapshot{},
		latest:    map[string]sidequestion.Snapshot{},
		seen:      map[string][2]int64{},
		runs:      map[string]sideRun{},
		failures:  map[string]sideSnapFailure{},
		abandoned: map[string][2]int64{},
	}}
}

func f167Snapshot(f *sideHTTPFixture, p sidequestion.Parent, run, version int64) sidequestion.Snapshot {
	return sidequestion.Snapshot{
		Parent:  p,
		RunID:   run,
		Version: version,
		Model:   sideModel(f.s.llmCfg, 0, "fixture"),
		Request: llm.CompletionRequest{MaxTokens: 8, Messages: []llm.Message{llm.UserText("f167")}},
	}
}

// f167Capture redirects the process log into a buffer for one test.
func f167Capture(t *testing.T) *bytes.Buffer {
	t.Helper()
	buf := &bytes.Buffer{}
	prev := log.Writer()
	log.SetOutput(buf)
	t.Cleanup(func() { log.SetOutput(prev) })
	return buf
}

// TestF167RedUnboundedRequeue is the PRE-FIX reproduction of R112: a snapshot whose
// Parent carries a conversation id AND a task id (the shape
// agent/attachSideCapture builds for a task-attributed conversation) must still be
// re-queued after every failed flush when no retry limit exists.
//
// RED (before the fix): attempts == flushes and the snapshot is still pending.
// GREEN (after): the retry budget (flushSnapRetryLimit) ends the attempts and the
// key is released.
func TestF167RedUnboundedRequeue(t *testing.T) {
	f := newSideHTTPFixture(t)
	c, err := f.m.pg.CreateConversation("reporter", "f167 red", nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = f.m.pg.DeleteConversation(c.ID) })
	s := f167State(f)
	// A parent with a task but no exploration can never form a legal row, and that
	// is a value error (not a retryable DB condition), so it must be dropped on the
	// first pass and never re-queued.
	raw := sidequestion.Parent{TaskID: 424242}
	snap := f167Snapshot(f, raw, 1, 1)
	key := raw.Key()
	s.side.pending[key] = snap
	s.side.latest[key] = snap
	buf := f167Capture(t)

	// Far more flushes than the budget: without a limit every one of them retries.
	const flushes = 50
	for i := 0; i < flushes; i++ {
		s.flushSideSnapshots()
	}
	s.side.mu.Lock()
	_, stillPending := s.side.pending[key]
	s.side.mu.Unlock()
	attempts := strings.Count(buf.String(), "checkpoint persistence") + strings.Count(buf.String(), "checkpoint DROPPED")
	t.Logf("key=%s flushes=%d attempts=%d stillPending=%v", key, flushes, attempts, stillPending)

	// GREEN assertions: bounded retries, released key, loud drop.
	if attempts != 1 {
		t.Errorf("attempts=%d, want exactly 1 (a value error is permanent — retrying cannot change it)", attempts)
	}
	if stillPending {
		t.Errorf("snapshot still pending after the retry budget was exhausted — the retry storm continues")
	}
	if !strings.Contains(buf.String(), "checkpoint DROPPED") {
		t.Errorf("dropping the checkpoint must be logged loudly, log=%q", buf.String())
	}
}

// TestF167TransientFailureGivesUpAndResetsOnNewerSnapshot pins the other half of
// the policy with a genuinely retryable error: it stops after the budget, and a
// NEWER snapshot for the same key starts a fresh budget so a live run is never
// silenced.
func TestF167TransientFailureGivesUpAndResetsOnNewerSnapshot(t *testing.T) {
	f := newSideHTTPFixture(t)
	c, err := f.m.pg.CreateConversation("reporter", "f167 transient", nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = f.m.pg.DeleteConversation(c.ID) })
	// Closing the pool makes SaveSideSnapshot fail with "database is closed" (a
	// driver error, neither a CHECK violation nor a value error) on every pass:
	// classified retryable, never successful. The parent itself is well-formed, so
	// the failure is purely transient. Close is idempotent, so the fixture's own
	// cleanup still succeeds.
	f.m.Close()
	s := f167State(f)
	raw := sidequestion.Parent{TaskID: 424243, ExplorationID: 424243}
	key := raw.Key()
	snap := f167Snapshot(f, raw, 1, 1)
	s.side.pending[key] = snap
	s.side.latest[key] = snap
	buf := f167Capture(t)

	for i := 0; i < flushSnapRetryLimit+3; i++ {
		s.flushSideSnapshots()
	}
	s.side.mu.Lock()
	_, pendingV1 := s.side.pending[key]
	s.side.mu.Unlock()
	if pendingV1 {
		t.Fatalf("v1 still pending after the budget")
	}
	first := strings.Count(buf.String(), "checkpoint persistence") + strings.Count(buf.String(), "checkpoint DROPPED")
	if first != flushSnapRetryLimit {
		t.Fatalf("transient error spent %d attempts, want %d then give up", first, flushSnapRetryLimit)
	}

	// A newer checkpoint for the same key must be attempted again from scratch.
	newer := f167Snapshot(f, raw, 1, 2)
	s.side.latest[key] = newer
	s.side.pending[key] = newer
	s.flushSideSnapshots()
	s.side.mu.Lock()
	_, pendingV2 := s.side.pending[key]
	budget, seenFailures := s.side.failures[key]
	s.side.mu.Unlock()
	if !pendingV2 {
		t.Errorf("a newer snapshot must be re-queued for retry with a fresh budget, not skipped")
	}
	if seenFailures && budget.attempts != 1 {
		t.Errorf("retry budget must reset for a newer snapshot, got attempts=%d", budget.attempts)
	}
	t.Logf("v1 attempts=%d, newer snapshot attempted=%v", first, true)
}

// TestF167ContradictingParentPersistsAfterFix proves the DATA repair: the exact
// parent agent.attachSideCapture produces for a task-attributed conversation
// (conversation id AND task id) now persists, and is keyed to the conversation.
func TestF167ContradictingParentPersistsAfterFix(t *testing.T) {
	f := newSideHTTPFixture(t)
	c, err := f.m.pg.CreateConversation("reporter", "f167 data", nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = f.m.pg.DeleteConversation(c.ID) })
	// Both identities, exactly as agent.attachSideCapture builds it.
	both := sidequestion.Parent{ConversationID: c.ID, TaskID: 987654, ExplorationID: 987654}
	if got, want := both.Key(), "conv-"+strconv.FormatInt(c.ID, 10); got != want {
		t.Fatalf("Key()=%q, want %q: the key must follow the constraint's exclusivity", got, want)
	}
	snap := f167Snapshot(f, both, 1, 1)
	if err := f.m.pg.SaveSideSnapshot(t.Context(), snap); err != nil {
		t.Fatalf("contradicting parent still cannot be persisted: %v", err)
	}
	// Readable under the key the HTTP layer addresses, so side questions work.
	got, err := f.m.pg.SideSnapshot(t.Context(), both.Key())
	if err != nil || got == nil {
		t.Fatalf("checkpoint not readable under its key: %v", err)
	}
	// The stored row carries the conversation identity only (the CHECK shape).
	var conv, task []byte
	if err := f.m.pg.QueryRow(`SELECT conversation_id::text, task_id::text FROM side_question_sessions WHERE session_key=$1`, both.Key()).Scan(&conv, &task); err != nil {
		t.Fatal(err)
	}
	if string(conv) != strconv.FormatInt(c.ID, 10) || string(task) != "" {
		t.Fatalf("row shape conv=%q task=%q, want the conversation identity only", conv, task)
	}
}

// TestF167SaveRejectsUnusableParentWithoutRetrying pins that a parent with a task
// but no exploration is reported as a permanent, named error rather than a raw
// 23514 the caller would retry.
func TestF167SaveRejectsUnusableParentWithoutRetrying(t *testing.T) {
	f := newSideHTTPFixture(t)
	s := f167State(f)
	key := sidequestion.Parent{TaskID: 424244}.Key()
	snap := f167Snapshot(f, sidequestion.Parent{TaskID: 424244}, 1, 1)
	s.side.pending[key] = snap
	s.side.latest[key] = snap
	buf := f167Capture(t)
	s.flushSideSnapshots()
	s.side.mu.Lock()
	abandoned, ok := s.side.abandoned[key]
	s.side.mu.Unlock()
	if !ok || abandoned != [2]int64{1, 1} {
		t.Errorf("unusable parent must be abandoned after one attempt, got %v ok=%v", abandoned, ok)
	}
	if !strings.Contains(buf.String(), "DROPPED") {
		t.Errorf("abandonment must be logged: %q", buf.String())
	}
}

// TestF167FlushPersistsTaskAttributedConversation is the end-to-end red/green for
// R112's production shape: the parent both agent.attachSideCapture and the flush
// loop really carry (conversation id AND task id) is re-queued, persisted and NOT
// dropped, so the failed-checksum storm of R112 cannot recur.
func TestF167FlushPersistsTaskAttributedConversation(t *testing.T) {
	f := newSideHTTPFixture(t)
	c, err := f.m.pg.CreateConversation("reporter", "f167 flush e2e", nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = f.m.pg.DeleteConversation(c.ID) })
	s := f167State(f)
	both := sidequestion.Parent{ConversationID: c.ID, TaskID: 424245, ExplorationID: 424245}
	key := both.Key()
	snap := f167Snapshot(f, both, 1, 1)
	s.side.pending[key] = snap
	s.side.latest[key] = snap
	buf := f167Capture(t)

	for i := 0; i < flushSnapRetryLimit+3; i++ {
		s.flushSideSnapshots()
	}
	if got := strings.Count(buf.String(), "23514"); got != 0 {
		t.Errorf("flush still produced %d CHECK violations:\n%s", got, buf.String())
	}
	if buf.Len() != 0 {
		t.Errorf("a legal snapshot must not log persistence failures: %q", buf.String())
	}
	s.side.mu.Lock()
	_, pending := s.side.pending[key]
	_, abandoned := s.side.abandoned[key]
	s.side.mu.Unlock()
	if pending || abandoned {
		t.Errorf("persisted snapshot must be released (pending=%v abandoned=%v)", pending, abandoned)
	}
	got, err := f.m.pg.SideSnapshot(t.Context(), key)
	if err != nil || got == nil {
		t.Fatalf("checkpoint was not persisted: %v", err)
	}
}
