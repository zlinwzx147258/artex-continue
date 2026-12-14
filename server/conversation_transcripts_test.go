package server

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	pgdb "github.com/Autumn-27/artex/db"
)

// convTranscriptFixture is a conversation whose agent session has already produced
// a transcript: the main log plus one sidechain directory for a subagent, exactly
// the two shapes transcript.Store writes.
type convTranscriptFixture struct {
	server    *Server
	manager   *Manager
	conv      *pgdb.Conversation
	sessionID string
	mainPath  string
	dirPath   string
}

func newConvTranscriptFixture(t *testing.T) *convTranscriptFixture {
	t.Helper()
	dataDir := t.TempDir()
	m, err := NewManager(dataDir, "")
	if err != nil {
		f169DBUnavailable(t, err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	s := New(ctx, m, t.TempDir(), t.TempDir(), t.TempDir())
	quiesceServerOnCleanup(t, s, cancel)
	t.Cleanup(func() { _ = m.Close() })

	c, err := m.pg.CreateConversation("mainagent", "transcript ownership", nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_, _ = m.pg.Exec(`DELETE FROM conversations WHERE id=$1`, c.ID)
	})

	f := &convTranscriptFixture{server: s, manager: m, conv: c, sessionID: convSessionID(c.ID)}
	targets := convTranscriptTargets(dataDir, f.sessionID)
	f.mainPath, f.dirPath = targets[0], targets[1]
	if err := os.MkdirAll(filepath.Join(f.dirPath, "subagents"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(f.mainPath, []byte(`{"type":"message"}`+"\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(f.dirPath, "subagents", "agent-x.jsonl"), []byte("sidechain"), 0o644); err != nil {
		t.Fatal(err)
	}
	return f
}

func (f *convTranscriptFixture) call(t *testing.T, method, path string, body any) *httptest.ResponseRecorder {
	t.Helper()
	token, err := signJWT(f.server.jwtKey)
	if err != nil {
		t.Fatal(err)
	}
	raw, _ := json.Marshal(body)
	req := httptest.NewRequest(method, path, bytes.NewReader(raw))
	req.Header.Set("Authorization", "Bearer "+token)
	w := httptest.NewRecorder()
	f.server.Handler().ServeHTTP(w, req)
	return w
}

// TestDeleteConversationRemovesOwnedTranscripts is the R12/F20 regression: deleting
// a conversation used to remove only its database row, leaving an append-only
// transcript (plus subagent sidechains) on disk forever.
func TestDeleteConversationRemovesOwnedTranscripts(t *testing.T) {
	f := newConvTranscriptFixture(t)

	// A neighbouring session whose id has this one as a decimal PREFIX
	// (conv-12 vs conv-123). Any prefix-matching implementation would delete it;
	// exact session names must not.
	decoy := convSessionID(f.conv.ID*10 + 1)
	decoyMain := filepath.Join(f.manager.dir, "transcripts", decoy+".jsonl")
	decoyDir := filepath.Join(f.manager.dir, "transcripts", decoy)
	if err := os.MkdirAll(decoyDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(decoyMain, []byte("decoy"), 0o644); err != nil {
		t.Fatal(err)
	}

	w := f.call(t, http.MethodDelete, fmt.Sprintf("/api/conversations/%d", f.conv.ID), nil)
	if w.Code != http.StatusOK {
		t.Fatalf("delete status=%d body=%s", w.Code, w.Body.String())
	}

	if _, err := os.Lstat(f.mainPath); !os.IsNotExist(err) {
		t.Fatalf("main transcript survived the delete: stat err=%v", err)
	}
	if _, err := os.Lstat(f.dirPath); !os.IsNotExist(err) {
		t.Fatalf("sidechain directory survived the delete: stat err=%v", err)
	}
	// The prefix neighbour must be untouched.
	for _, path := range []string{decoyMain, decoyDir} {
		if _, err := os.Lstat(path); err != nil {
			t.Fatalf("neighbouring session %s was removed: %v", path, err)
		}
	}
	if c, err := f.manager.pg.GetConversation(f.conv.ID); err != nil || c != nil {
		t.Fatalf("conversation row still present: %+v err=%v", c, err)
	}
	// The turn reservation taken for the purge must not survive it.
	f.server.chatMu.Lock()
	busy := f.server.chatBusy[f.sessionID]
	f.server.chatMu.Unlock()
	if busy {
		t.Fatal("delete left the conversation reserved as busy")
	}
}

// TestDeleteConversationKeepsTranscriptWhileTurnIsRunning pins the barrier: a
// conversation whose agent turn has not settled keeps its files (the row still goes,
// matching the previous behaviour). Removing a log under a live writer is how a
// truncated or immediately re-created transcript appears.
func TestDeleteConversationKeepsTranscriptWhileTurnIsRunning(t *testing.T) {
	f := newConvTranscriptFixture(t)

	restore := conversationDeleteDrainTimeout
	conversationDeleteDrainTimeout = 50 * time.Millisecond
	t.Cleanup(func() { conversationDeleteDrainTimeout = restore })

	// Stand in for an in-flight turn: this is the same flag pgSendConversationMessage
	// publishes and the delete barrier waits on.
	f.server.chatMu.Lock()
	f.server.chatBusy[f.sessionID] = true
	f.server.chatMu.Unlock()
	t.Cleanup(func() {
		f.server.chatMu.Lock()
		delete(f.server.chatBusy, f.sessionID)
		f.server.chatMu.Unlock()
	})

	w := f.call(t, http.MethodDelete, fmt.Sprintf("/api/conversations/%d", f.conv.ID), nil)
	if w.Code != http.StatusOK {
		t.Fatalf("delete status=%d body=%s", w.Code, w.Body.String())
	}
	if _, err := os.Lstat(f.mainPath); err != nil {
		t.Fatalf("transcript of a running conversation was removed: %v", err)
	}
	if fromDir, err := os.ReadDir(f.dirPath); err != nil || len(fromDir) == 0 {
		t.Fatalf("sidechain directory of a running conversation was disturbed: %v", err)
	}
	if c, err := f.manager.pg.GetConversation(f.conv.ID); err != nil || c != nil {
		t.Fatalf("row must still be deleted when only the turn was busy: %+v err=%v", c, err)
	}
}

// TestDeleteConversationRestoresTranscriptWhenRowDeleteFails keeps the row and the
// log coupled: the file is renamed aside, not removed, so a failed DELETE restores it.
func TestDeleteConversationRestoresTranscriptWhenRowDeleteFails(t *testing.T) {
	f := newConvTranscriptFixture(t)

	trigger := fmt.Sprintf("test_conv_delete_fail_%d", f.conv.ID)
	fn := trigger + "_fn"
	if _, err := f.manager.pg.Exec(fmt.Sprintf(`CREATE FUNCTION %s() RETURNS trigger LANGUAGE plpgsql AS $body$
BEGIN RAISE EXCEPTION 'forced conversation delete failure'; END $body$`, fn)); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_, _ = f.manager.pg.Exec(fmt.Sprintf(`DROP TRIGGER IF EXISTS %s ON conversations`, trigger))
		_, _ = f.manager.pg.Exec(fmt.Sprintf(`DROP FUNCTION IF EXISTS %s()`, fn))
	})
	if _, err := f.manager.pg.Exec(fmt.Sprintf(`CREATE TRIGGER %s BEFORE DELETE ON conversations
FOR EACH ROW WHEN (OLD.id = %d) EXECUTE FUNCTION %s()`, trigger, f.conv.ID, fn)); err != nil {
		t.Fatal(err)
	}

	w := f.call(t, http.MethodDelete, fmt.Sprintf("/api/conversations/%d", f.conv.ID), nil)
	if w.Code != http.StatusInternalServerError {
		t.Fatalf("delete status=%d want 500, body=%s", w.Code, w.Body.String())
	}
	if _, err := os.Lstat(f.mainPath); err != nil {
		t.Fatalf("transcript was not restored after the failed delete: %v", err)
	}
	if _, err := os.Lstat(filepath.Join(f.dirPath, "subagents", "agent-x.jsonl")); err != nil {
		t.Fatalf("sidechain was not restored after the failed delete: %v", err)
	}
	if c, err := f.manager.pg.GetConversation(f.conv.ID); err != nil || c == nil {
		t.Fatalf("row vanished on a failed delete: %+v err=%v", c, err)
	}
	// The reservation must be released even on the failure path, otherwise the
	// conversation is wedged: every later send would be refused as busy.
	f.server.chatMu.Lock()
	busy := f.server.chatBusy[f.sessionID]
	f.server.chatMu.Unlock()
	if busy {
		t.Fatal("failed delete left the conversation reserved as busy")
	}
}

// TestDeleteConversationsBatchRemovesTranscripts covers the bulk path, which must
// purge every id it actually deleted and nothing else.
func TestDeleteConversationsBatchRemovesTranscripts(t *testing.T) {
	f := newConvTranscriptFixture(t)
	other, err := f.manager.pg.CreateConversation("mainagent", "batch sibling", nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _, _ = f.manager.pg.Exec(`DELETE FROM conversations WHERE id=$1`, other.ID) })

	otherSession := convSessionID(other.ID)
	otherMain := convTranscriptTargets(f.manager.dir, otherSession)[0]
	untouched := f.mainPath
	if err := os.WriteFile(otherMain, []byte("sibling"), 0o644); err != nil {
		t.Fatal(err)
	}
	missing := int64(1<<62 - 1)
	body, _ := json.Marshal(map[string]any{"ids": []int64{f.conv.ID, missing, other.ID}})
	w := f.call(t, http.MethodPost, "/api/conversations/delete/batch", json.RawMessage(body))
	if w.Code != http.StatusOK {
		t.Fatalf("batch delete status=%d body=%s", w.Code, w.Body.String())
	}
	for _, path := range []string{untouched, otherMain, f.dirPath} {
		if _, err := os.Lstat(path); !os.IsNotExist(err) {
			t.Fatalf("batch delete left %s behind: stat err=%v", path, err)
		}
	}
}

// TestTaskDeleteLeavesConversationTranscriptsAlone preserves the intent of the kept
// list in manager_delete_files_test.go: a task deletion owns exp<id>-* artifacts and
// must never reach into a conversation's session files. The two id spaces overlap
// ("exp1-" and "conv-1" are unrelated), and a task delete is not a conversation delete.
func TestTaskDeleteLeavesConversationTranscriptsAlone(t *testing.T) {
	dataDir := t.TempDir()
	convPath := filepath.Join("transcripts", "conv-12.jsonl")
	convDir := filepath.Join("transcripts", "conv-12")
	createDeleteFixture(t, dataDir, convPath, false)
	createDeleteFixture(t, dataDir, convDir, true)

	// Exploration 12 also owns an exp12 transcript, which IS deleted.
	expPath := filepath.Join("transcripts", "exp12-main.jsonl")
	createDeleteFixture(t, dataDir, expPath, false)

	deleted, err := deleteTaskFiles(dataDir, "77", 12)
	if err != nil {
		t.Fatalf("delete task files: %v", err)
	}
	if !deleted {
		t.Fatal("expected the exp12 transcript to be reported as deleted")
	}
	assertPathMissing(t, filepath.Join(dataDir, expPath))
	assertPathExists(t, filepath.Join(dataDir, convPath))
	assertPathExists(t, filepath.Join(dataDir, convDir))
}

// TestConversationTranscriptStageRollbackAndPrefixMatch checks the staging primitive
// directly, including the filename shapes it must NOT claim.
func TestConversationTranscriptStageRollbackAndPrefixMatch(t *testing.T) {
	dataDir := t.TempDir()
	dir := filepath.Join(dataDir, "transcripts")
	for _, name := range []string{"conv-12.jsonl", "conv-123.jsonl", "conv-12-main.jsonl", "conv-12.jsonl.bak", "conv-1.jsonl"} {
		if err := os.MkdirAll(dir, 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dir, name), []byte("x"), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.MkdirAll(filepath.Join(dir, "conv-12", "subagents"), 0o755); err != nil {
		t.Fatal(err)
	}

	stage, err := stageConversationTranscripts(dataDir, "conv-12")
	if err != nil {
		t.Fatal(err)
	}
	if !stage.removed {
		t.Fatal("expected conv-12 artifacts to be staged")
	}
	for _, gone := range []string{"conv-12.jsonl", "conv-12"} {
		assertPathMissing(t, filepath.Join(dir, gone))
	}
	for _, kept := range []string{"conv-123.jsonl", "conv-12-main.jsonl", "conv-12.jsonl.bak", "conv-1.jsonl"} {
		assertPathExists(t, filepath.Join(dir, kept))
	}
	if err := stage.rollback(); err != nil {
		t.Fatal(err)
	}
	for _, back := range []string{"conv-12.jsonl", filepath.Join("conv-12", "subagents")} {
		assertPathExists(t, filepath.Join(dir, back))
	}

	// A session that never ran a turn has nothing to stage and must not error.
	empty, err := stageConversationTranscripts(dataDir, "conv-99999")
	if err != nil {
		t.Fatal(err)
	}
	if empty.removed {
		t.Fatal("nothing existed to stage")
	}
	if err := empty.commit(); err != nil {
		t.Fatal(err)
	}
}

// TestSweepOrphanConversationTranscripts covers the offline cleaner for logs whose
// conversation row is already gone. It is deliberately not scheduled anywhere; this
// test is the only caller.
func TestSweepOrphanConversationTranscripts(t *testing.T) {
	dataDir := t.TempDir()
	dir := filepath.Join(dataDir, "transcripts")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	write := func(name string) {
		if err := os.WriteFile(filepath.Join(dir, name), []byte("x"), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	write("conv-7.jsonl")      // orphan -> removed
	write("conv-8.jsonl")      // live -> kept
	write("conv-9.jsonl")      // live but running -> kept
	write("conv-10.jsonl")     // too fresh -> kept by minAge
	write("conv-7-main.jsonl") // not a session log name -> kept
	write("conv-7.jsonl.bak")  // not a session log name -> kept
	write("exp7-main.jsonl")   // task transcript -> never touched
	if err := os.MkdirAll(filepath.Join(dir, "conv-11", "subagents"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(dir, "conv-12backup"), 0o755); err != nil {
		t.Fatal(err)
	}

	now := time.Now()
	old := now.Add(-48 * time.Hour)
	for _, name := range []string{"conv-7.jsonl", "conv-8.jsonl", "conv-9.jsonl", "conv-7-main.jsonl", "conv-7.jsonl.bak", "exp7-main.jsonl"} {
		if err := os.Chtimes(filepath.Join(dir, name), old, old); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.Chtimes(filepath.Join(dir, "conv-11"), old, old); err != nil {
		t.Fatal(err)
	}
	if err := os.Chtimes(filepath.Join(dir, "conv-12backup"), old, old); err != nil {
		t.Fatal(err)
	}

	removed, err := sweepOrphanConversationTranscripts(dataDir, map[int64]bool{8: true, 9: true}, time.Hour, now)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Join(removed, ",") != "conv-11,conv-7.jsonl" {
		t.Fatalf("removed=%v, want the conv-7 log and the conv-11 sidechain directory", removed)
	}
	for _, kept := range []string{"conv-8.jsonl", "conv-9.jsonl", "conv-10.jsonl", "conv-7-main.jsonl", "conv-7.jsonl.bak", "exp7-main.jsonl", "conv-12backup"} {
		assertPathExists(t, filepath.Join(dir, kept))
	}
	assertPathMissing(t, filepath.Join(dir, "conv-7.jsonl"))
	assertPathMissing(t, filepath.Join(dir, "conv-11"))

	// A missing transcripts directory is a clean no-op, not an error.
	if got, err := sweepOrphanConversationTranscripts(t.TempDir(), nil, 0, now); err != nil || len(got) != 0 {
		t.Fatalf("empty data dir: removed=%v err=%v", got, err)
	}
}

// TestSweepOrphanConversationTranscriptsKeepsLiveRows is the end-to-end guard for the
// cleaner: with the real database consulted, nothing that still has a row is removed.
func TestSweepOrphanConversationTranscriptsKeepsLiveRows(t *testing.T) {
	f := newConvTranscriptFixture(t)

	removed, err := f.server.SweepOrphanConversationTranscripts(0)
	if err != nil {
		t.Fatal(err)
	}
	if removed != 0 {
		t.Fatalf("swept %d artifacts belonging to a live conversation", removed)
	}
	assertPathExists(t, f.mainPath)
	assertPathExists(t, f.dirPath)

	// Now that the row is gone the same call reclaims the leftovers.
	if _, err := f.manager.pg.Exec(`DELETE FROM conversations WHERE id=$1`, f.conv.ID); err != nil {
		t.Fatal(err)
	}
	removed, err = f.server.SweepOrphanConversationTranscripts(0)
	if err != nil {
		t.Fatal(err)
	}
	if removed != 2 {
		t.Fatalf("sweep removed %d artifacts, want the log and the sidechain directory", removed)
	}
	assertPathMissing(t, f.mainPath)
	assertPathMissing(t, f.dirPath)
}

// TestReserveConversationTurnForDeleteSerializesWithSends proves the barrier is the
// same slot a new message must take, so no turn can start between "idle" and staging.
func TestReserveConversationTurnForDeleteSerializesWithSends(t *testing.T) {
	s := &Server{chatBusy: map[string]bool{}, chatCancel: map[string]context.CancelCauseFunc{}}
	sessionID := convSessionID(42)

	if !s.reserveConversationTurnForDelete(t.Context(), sessionID) {
		t.Fatal("reservation on an idle session must succeed")
	}
	if !s.chatBusy[sessionID] {
		t.Fatal("reservation must publish the busy flag the send handler checks")
	}
	// While reserved, a second reservation must not win: the void deadline is the
	// difference between "waited" and "took the slot".
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Millisecond)
	defer cancel()
	if s.reserveConversationTurnForDelete(ctx, sessionID) {
		t.Fatal("a reserved session must not be reservable twice")
	}
	s.releaseConversationTurnForDelete(sessionID)
	if s.chatBusy[sessionID] {
		t.Fatal("release must clear the busy flag")
	}
	if !s.reserveConversationTurnForDelete(t.Context(), sessionID) {
		t.Fatal("a released session must be reservable again")
	}
	s.releaseConversationTurnForDelete(sessionID)
}

// TestReserveConversationTurnForDeleteWaitsForRunningTurn is the positive half: a
// turn that finishes inside the budget is waited for, not raced.
func TestReserveConversationTurnForDeleteWaitsForRunningTurn(t *testing.T) {
	s := &Server{chatBusy: map[string]bool{}, chatCancel: map[string]context.CancelCauseFunc{}}
	sessionID := convSessionID(7)
	s.chatBusy[sessionID] = true
	go func() {
		time.Sleep(30 * time.Millisecond)
		s.chatMu.Lock()
		delete(s.chatBusy, sessionID)
		s.chatMu.Unlock()
	}()
	if !s.reserveConversationTurnForDelete(t.Context(), sessionID) {
		t.Fatal("reservation must wait for a turn that settles")
	}
	s.releaseConversationTurnForDelete(sessionID)
}

// TestConvTranscriptTargetsMatchTheWriterPaths ties the deletion paths to the exact
// names agent/chat.go writes, so a future naming change cannot silently resurrect
// the leak (the delete would then match nothing and report success).
func TestConvTranscriptTargetsMatchTheWriterPaths(t *testing.T) {
	dataDir := t.TempDir()
	sessionID := convSessionID(1234)
	targets := convTranscriptTargets(dataDir, sessionID)
	want := []string{
		filepath.Join(dataDir, "transcripts", "conv-1234.jsonl"),
		filepath.Join(dataDir, "transcripts", "conv-1234"),
	}
	if len(targets) != len(want) {
		t.Fatalf("targets=%v want=%v", targets, want)
	}
	for i := range want {
		if targets[i] != want[i] {
			t.Fatalf("targets[%d]=%s want=%s", i, targets[i], want[i])
		}
	}
	if subs := filepath.Join(dataDir, "transcripts", "conv-1234", "subagents", "agent-abc.jsonl"); !strings.HasPrefix(subs, targets[1]+string(os.PathSeparator)) {
		t.Fatalf("subagent sidechain %s is not inside the removed subtree %s", subs, targets[1])
	}
}
