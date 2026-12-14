package server

import (
	"context"
	"errors"
	"fmt"
	"log"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/Autumn-27/norma/transcript"
)

// Conversation transcripts were the unbounded leak R12/F20 flagged: agent/chat.go
// persists the raw session log to transcripts/conv-<id>.jsonl plus one sidechain per
// subagent under transcripts/conv-<id>/subagents/agent-*.jsonl, and the conversation
// delete path removed only the database rows — never the files. The log is
// append-only, so a single long-lived thread reached 187 MB in production.
//
// The file is the session's resume cache (agentcore.Resume reads it on the next
// turn); once the conversation row is gone nothing reads or archives it, so it is a
// leftover rather than an audit record. Deleting a conversation therefore deletes
// its transcript too — but only after its agent turn has stopped writing. The
// window matters because transcript.Store.Append opens with O_CREATE: a writer that
// is still alive simply re-creates the file we just removed, and on Windows
// renaming/removing the session directory can fail outright with a sharing
// violation while a write is in flight.

// conversationDeleteDrainTimeout bounds how long a conversation delete waits for its
// in-flight turn to unwind before giving up on the transcript. It is a var (not a
// const) only so tests can shorten the wait; the budget matches task deletion.
var conversationDeleteDrainTimeout = taskDeleteDrainTimeout

// convSessionID is the session id a conversation's agent runs under. It is also the
// transcript session id and the chatBusy key, so all three stay one value.
func convSessionID(id int64) string { return "conv-" + strconv.FormatInt(id, 10) }

// convTranscriptTargets returns the on-disk artifacts a conversation session owns:
// the append-only main log (transcript.Store.MainPath) and the "<sessionID>/"
// directory holding its subagent sidechains.
//
// The names are derived verbatim from the session id, so deletion is EXACT-NAME.
// That is why no trailing-delimiter dance is needed here: unlike the exp<id>-*
// prefix scan in stageTaskFiles (whose trailing dash keeps exp12 out of exp123),
// an id cannot bleed into a longer one — "conv-12.jsonl" is simply not
// "conv-123.jsonl", and "conv-12/" is not "conv-123/".
func convTranscriptTargets(dataDir, sessionID string) []string {
	dir := filepath.Join(dataDir, "transcripts")
	return []string{
		transcript.NewStore(dir).MainPath(sessionID),
		filepath.Join(dir, sessionID),
	}
}

type stagedConvPath struct{ source, staged string }

// conversationTranscriptStage mirrors taskFileDeleteStage: the transcript artifacts
// are RENAMED into a same-filesystem staging directory before the row is deleted and
// purged only after that delete commits. Renaming (instead of removing) keeps the
// operation reversible, so a failed DELETE cannot leave a conversation whose next
// turn would resume from a log we already destroyed.
type conversationTranscriptStage struct {
	stageDir string
	moves    []stagedConvPath
	removed  bool
	done     bool
}

func stageConversationTranscripts(dataDir, sessionID string) (*conversationTranscriptStage, error) {
	stage := &conversationTranscriptStage{}
	var targets []string
	for _, target := range convTranscriptTargets(dataDir, sessionID) {
		if _, err := os.Lstat(target); err == nil {
			targets = append(targets, target)
		} else if !os.IsNotExist(err) {
			return nil, err
		}
	}
	if len(targets) == 0 {
		stage.done = true // nothing on disk: a conversation that never ran a turn
		return stage, nil
	}
	parent := filepath.Join(dataDir, ".delete-staging")
	if err := os.MkdirAll(parent, 0o700); err != nil {
		return nil, err
	}
	var err error
	stage.stageDir, err = os.MkdirTemp(parent, sessionID+"-")
	if err != nil {
		return nil, err
	}
	for _, source := range targets {
		staged := filepath.Join(stage.stageDir, fmt.Sprintf("%d-%s", len(stage.moves), filepath.Base(source)))
		if err := os.Rename(source, staged); err != nil {
			cause := fmt.Errorf("stage conversation transcript %s: %w", source, err)
			if restoreErr := stage.rollback(); restoreErr != nil {
				return nil, errors.Join(cause, fmt.Errorf("restore partially staged conversation transcript: %w", restoreErr))
			}
			return nil, cause
		}
		stage.moves = append(stage.moves, stagedConvPath{source: source, staged: staged})
	}
	stage.removed = true
	return stage, nil
}

func (s *conversationTranscriptStage) commit() error {
	if s == nil || s.done {
		return nil
	}
	err := os.RemoveAll(s.stageDir)
	s.done = true
	return err
}

func (s *conversationTranscriptStage) rollback() error {
	if s == nil || s.done {
		return nil
	}
	var errs []error
	for i := len(s.moves) - 1; i >= 0; i-- {
		move := s.moves[i]
		if _, err := os.Lstat(move.source); err == nil {
			errs = append(errs, fmt.Errorf("restore destination already exists: %s", move.source))
			continue
		} else if !os.IsNotExist(err) {
			errs = append(errs, fmt.Errorf("inspect restore destination %s: %w", move.source, err))
			continue
		}
		if err := os.MkdirAll(filepath.Dir(move.source), 0o755); err != nil {
			errs = append(errs, fmt.Errorf("create restore parent for %s: %w", move.source, err))
			continue
		}
		if err := os.Rename(move.staged, move.source); err != nil {
			errs = append(errs, fmt.Errorf("restore %s: %w", move.source, err))
		}
	}
	if len(errs) == 0 && s.stageDir != "" {
		if err := os.RemoveAll(s.stageDir); err != nil {
			errs = append(errs, fmt.Errorf("remove conversation transcript stage: %w", err))
		}
	}
	s.done = true
	return errors.Join(errs...)
}

// reserveConversationTurnForDelete waits for the session's agent turn to settle and
// then ATOMICALLY takes its turn slot, so no new turn can start while the transcript
// is being removed. Waiting alone would not be enough: between observing "idle" and
// renaming the files, a message arriving on the still-existing row would start a run
// whose first Append re-creates conv-<id>.jsonl, leaving exactly the orphan this
// change is meant to prevent. Taking the slot publishes the same chatBusy flag
// pgSendConversationMessage checks, so that message is refused (409) instead.
//
// Returns false when ctx expires with the turn still running.
func (s *Server) reserveConversationTurnForDelete(ctx context.Context, sessionID string) bool {
	ticker := time.NewTicker(5 * time.Millisecond)
	defer ticker.Stop()
	for {
		s.chatMu.Lock()
		if !s.chatBusy[sessionID] {
			s.chatBusy[sessionID] = true
			s.chatMu.Unlock()
			return true
		}
		s.chatMu.Unlock()
		select {
		case <-ctx.Done():
			return false
		case <-ticker.C:
		}
	}
}

// releaseConversationTurnForDelete drops the reservation taken above. It must always
// run: a leaked reservation would both wedge the conversation (every later send
// 409s) and retain a chatBusy entry forever. Only chatBusy is touched — the cancel
// entry belongs to the run itself and is already gone once the slot was free.
func (s *Server) releaseConversationTurnForDelete(sessionID string) {
	s.chatMu.Lock()
	delete(s.chatBusy, sessionID)
	s.chatMu.Unlock()
}

// conversationTranscriptPurge owns the two things a conversation delete has to undo
// or finalize: the turn reservation that froze new runs, and the staged (renamed)
// transcript artifacts. A nil *conversationTranscriptPurge is valid and means
// "nothing was touched", which is what a caller gets when the turn did not settle.
type conversationTranscriptPurge struct {
	server    *Server
	sessionID string
	stage     *conversationTranscriptStage
}

// beginConversationTranscriptPurge stages the conversation's transcript out of the
// live path. It returns nil (after logging why) when the turn did not settle within
// conversationDeleteDrainTimeout or staging failed; the caller then still deletes
// the row but leaves the files alone, because removing a transcript under a live
// writer only produces a truncated log.
func (s *Server) beginConversationTranscriptPurge(ctx context.Context, id int64) *conversationTranscriptPurge {
	sessionID := s.convBusyKey(id)
	drainCtx, cancel := context.WithTimeout(ctx, conversationDeleteDrainTimeout)
	defer cancel()
	if !s.reserveConversationTurnForDelete(drainCtx, sessionID) {
		log.Printf("[conv %d] agent turn did not settle within %s: deleting the row but keeping the transcript",
			id, conversationDeleteDrainTimeout)
		return nil
	}
	stage, err := stageConversationTranscripts(s.m.dir, sessionID)
	if err != nil {
		log.Printf("[conv %d] stage transcript failed: %v", id, err)
		s.releaseConversationTurnForDelete(sessionID)
		return nil
	}
	return &conversationTranscriptPurge{server: s, sessionID: sessionID, stage: stage}
}

// Commit finalizes a purge after the database delete succeeded. The row is already
// gone and the transcript already out of the live path, so a purge failure is logged
// rather than returned: it must not turn a completed delete into an HTTP error.
func (p *conversationTranscriptPurge) Commit() {
	if p == nil {
		return
	}
	if p.stage != nil {
		if err := p.stage.commit(); err != nil {
			log.Printf("[conv %s] purge staged transcript: %v", p.sessionID, err)
		}
	}
	p.release()
}

// Rollback restores the staged transcript after a FAILED database delete, so the row
// and the file that row resumes from stay together.
func (p *conversationTranscriptPurge) Rollback() {
	if p == nil {
		return
	}
	if p.stage != nil {
		if err := p.stage.rollback(); err != nil {
			log.Printf("[conv %s] restore transcript after failed delete: %v", p.sessionID, err)
		}
	}
	p.release()
}

func (p *conversationTranscriptPurge) release() {
	if p == nil || p.server == nil {
		return
	}
	p.server.releaseConversationTurnForDelete(p.sessionID)
}

// SweepOrphanConversationTranscripts removes transcript artifacts whose conversation
// row no longer exists — historical leftovers from before this fix, a delete
// interrupted mid-flight, or a log re-created by a run that outlived its row. There
// is deliberately NO scheduled or automatic caller: the database is the authority on
// what a conversation is, and a destructive sweep should be an explicit operator (or
// startup) decision rather than a background job added by this change.
//
// minAge protects a session that was created after the caller snapshotted live ids;
// it is a lower bound on the file's age, not a guarantee, so callers should keep it
// comfortably above a single agent turn.
func (s *Server) SweepOrphanConversationTranscripts(minAge time.Duration) (int, error) {
	if s.m == nil || s.m.pg == nil || s.m.dir == "" {
		return 0, errors.New("conversation transcript sweep: no data source")
	}
	convs, err := s.m.pg.ListConversations()
	if err != nil {
		return 0, err
	}
	live := make(map[int64]bool, len(convs))
	for _, c := range convs {
		if c != nil {
			live[c.ID] = true
		}
	}
	// A session whose turn is running right now is live too: its row normally
	// exists, but the busy marker also keeps a just-deleted row's file out of the
	// sweep while its writer is still unwinding.
	s.chatMu.Lock()
	for key := range s.chatBusy {
		if !strings.HasPrefix(key, "conv-") {
			continue
		}
		if id, err := strconv.ParseInt(strings.TrimPrefix(key, "conv-"), 10, 64); err == nil {
			live[id] = true
		}
	}
	s.chatMu.Unlock()
	removed, err := sweepOrphanConversationTranscripts(s.m.dir, live, minAge, time.Now())
	return len(removed), err
}

// sweepOrphanConversationTranscripts is the pure part of the sweep (a data dir, the
// live id set, and a clock), so it is testable without a database.
func sweepOrphanConversationTranscripts(dataDir string, live map[int64]bool, minAge time.Duration, now time.Time) ([]string, error) {
	dir := filepath.Join(dataDir, "transcripts")
	entries, err := os.ReadDir(dir)
	if err != nil {
		if os.IsNotExist(err) {
			return nil, nil
		}
		return nil, err
	}
	var removed []string
	for _, entry := range entries {
		name := entry.Name()
		if !strings.HasPrefix(name, "conv-") {
			continue
		}
		// Only the two shapes this code writes are candidates: "<sessionID>.jsonl"
		// and "<sessionID>/". Anything else (conv-12-main.jsonl, conv-12.jsonl.bak,
		// conv-12backup/) parses to something we did not write, so it is skipped
		// rather than guessed at.
		stem := name
		if !entry.IsDir() {
			if !strings.HasSuffix(name, ".jsonl") {
				continue
			}
			stem = strings.TrimSuffix(name, ".jsonl")
		}
		id, err := strconv.ParseInt(strings.TrimPrefix(stem, "conv-"), 10, 64)
		if err != nil || convSessionID(id) != stem {
			continue
		}
		if live[id] {
			continue
		}
		info, err := entry.Info()
		if err != nil {
			continue
		}
		if now.Sub(info.ModTime()) < minAge {
			continue
		}
		if err := os.RemoveAll(filepath.Join(dir, name)); err != nil {
			return removed, fmt.Errorf("remove orphan conversation transcript %s: %w", name, err)
		}
		removed = append(removed, name)
	}
	return removed, nil
}
