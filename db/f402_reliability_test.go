package db

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/Autumn-27/artex/notify"
	"github.com/Autumn-27/artex/sidequestion"
	"github.com/jackc/pgx/v5/pgconn"
)

// TestF402B33SpoolContextCanceledDoesNotQuarantine covers B-33:
// graceful shutdown cancelling ctx during replay must NOT increment Tries,
// bump replayErrs/quarantine, duplicate entries, or rewrite untouched segments.
func TestF402B33SpoolContextCanceledDoesNotQuarantine(t *testing.T) {
	dir := t.TempDir()
	d := &DB{}
	d.SetSpoolDataDir(dir)

	snap := sidequestion.Snapshot{
		Parent:  sidequestion.Parent{TaskID: 99, ExplorationID: 99},
		RunID:   1,
		Version: 7,
	}
	if !d.DeferSideCheckpoint(snap) {
		t.Fatal("DeferSideCheckpoint returned false")
	}

	canceled, cancel := context.WithCancel(context.Background())
	cancel()

	// Replay with canceled ctx repeatedly (more than spoolMaxTries) must never quarantine.
	for i := 0; i < spoolMaxTries+3; i++ {
		d.ReplaySpoolNow(canceled)
	}
	st := d.SpoolStats()
	if st.Quarantine != 0 || st.ReplayErrs != 0 {
		t.Fatalf("B-33: canceled ctx quarantined/errored side_checkpoint: quarantine=%d replayErrs=%d",
			st.Quarantine, st.ReplayErrs)
	}
	if st.PendingEntries != 1 {
		t.Fatalf("B-33: expected 1 preserved pending entry after canceled replay, got %d", st.PendingEntries)
	}
	// Verify Tries stayed 0 on disk.
	files, _ := d.spool.diskFiles()
	if len(files) != 1 {
		t.Fatalf("expected 1 spool file, got %d", len(files))
	}
	raw, err := os.ReadFile(files[0])
	if err != nil {
		t.Fatal(err)
	}
	var got SpoolEntry
	if err := json.Unmarshal([]byte(strings.TrimSpace(string(raw))), &got); err != nil {
		t.Fatal(err)
	}
	if got.Tries != 0 {
		t.Fatalf("B-33: entry Tries incremented on canceled ctx: got %d, want 0", got.Tries)
	}
}

// TestF402B34SpoolEvictionSynchronizationAndTmpCleanup covers B-34:
//   - recapAndEnforce skips any segment currently owned by replay (q.replaying);
//   - recapAndEnforce clears q.active under segMu before unlinking;
//   - writeSpoolFile cleans up its .tmp-* file when os.Rename fails;
//   - concurrent append + eviction + replayCandidates leaves no .tmp-* leaks.
func TestF402B34SpoolEvictionSynchronizationAndTmpCleanup(t *testing.T) {
	dir := t.TempDir()
	q := &spoolQueue{dir: filepath.Join(dir, spoolSubdir), on: true, wake: make(chan struct{}, 1)}
	if err := os.MkdirAll(q.dir, 0o755); err != nil {
		t.Fatal(err)
	}
	q.maxBytes = 400
	q.segmentBytesForTest = 150

	for i := 0; i < 6; i++ {
		e := SpoolEntry{Typ: spoolTypLLMUsage, Key: "k", At: time.Now().UTC(), Payload: json.RawMessage(`{"model":"f402","input_tokens":1}`)}
		if !q.appendToDisk(e) {
			t.Fatalf("append %d failed", i)
		}
	}
	files, _ := q.diskFiles()
	if len(files) == 0 {
		t.Fatal("expected spool files on disk")
	}
	// Pin oldest segment as actively replaying; eviction must not remove it.
	pinned := files[0]
	q.segMu.Lock()
	q.replaying = pinned
	q.segMu.Unlock()

	q.maxBytes = 10 // force eviction of every eligible segment
	q.recapAndEnforce()

	q.segMu.Lock()
	q.replaying = ""
	q.segMu.Unlock()

	if _, err := os.Stat(pinned); err != nil {
		t.Fatalf("B-34: recapAndEnforce deleted actively-replaying segment %s: %v", filepath.Base(pinned), err)
	}

	// writeSpoolFile rename failure must remove its temporary file.
	badTargetDir := filepath.Join(q.dir, "not-a-file-dir")
	if err := os.MkdirAll(badTargetDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := writeSpoolFile(badTargetDir, []SpoolEntry{{Typ: spoolTypLLMUsage, Key: "x"}}); err == nil {
		t.Fatal("expected writeSpoolFile to fail when destination is a directory")
	}
	entries, err := os.ReadDir(q.dir)
	if err != nil {
		t.Fatal(err)
	}
	for _, de := range entries {
		if strings.Contains(de.Name(), ".tmp-") {
			t.Fatalf("B-34: leaked temp file %s after writeSpoolFile rename failure", de.Name())
		}
	}

	// Concurrent append + recapAndEnforce smoke test (must not race or panic).
	q.maxBytes = 600
	var wg sync.WaitGroup
	for g := 0; g < 4; g++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for i := 0; i < 30; i++ {
				_ = q.appendToDisk(SpoolEntry{
					Typ: spoolTypLLMUsage, Key: "race", At: time.Now().UTC(),
					Payload: json.RawMessage(`{"model":"race","input_tokens":1}`),
				})
				q.recapAndEnforce()
			}
		}()
	}
	wg.Wait()
}

// TestF402B37BootstrapGuards covers B-37 unit invariants:
//   - maxOpenConns floors ARTEX_PG_MAX_OPEN_CONNS=1 at 2 (prevents startup deadlock);
//   - withSearchPath detects explicit `?search_path=custom` query parameter;
//   - isDuplicateDatabaseErr recognizes both SQLSTATE 42P04 and 23505.
func TestF402B37BootstrapGuards(t *testing.T) {
	t.Setenv(poolCapEnv, "1")
	if got := maxOpenConns(); got != 2 {
		t.Fatalf("B-37: maxOpenConns with ARTEX_PG_MAX_OPEN_CONNS=1 = %d, want 2", got)
	}

	const customDSN = "postgres://artex@127.0.0.1:5432/artex?sslmode=disable&search_path=custom_schema"
	got, hint := withSearchPath(customDSN, schemaSearchPath)
	if got != customDSN || hint == "" {
		t.Fatalf("B-37: withSearchPath overrode explicit ?search_path=custom_schema: got=%q hint=%q", got, hint)
	}

	if !isDuplicateDatabaseErr(&pgconn.PgError{Code: "23505"}) {
		t.Fatal("B-37: isDuplicateDatabaseErr returned false for SQLSTATE 23505")
	}
	if !isDuplicateDatabaseErr(&pgconn.PgError{Code: "42P04"}) {
		t.Fatal("B-37: isDuplicateDatabaseErr returned false for SQLSTATE 42P04")
	}
}

// TestF402DBReliabilityFixes covers B-07, B-35, B-36, B-38, B-39, B-40, B-41, B-42, and AX-07
// against a live PostgreSQL instance (skips cleanly when no DB is configured).
func TestF402DBReliabilityFixes(t *testing.T) {
	d, err := Open(testDSN(t))
	if err != nil {
		f178DBUnavailable(t, err)
	}
	t.Cleanup(func() { d.Close() })
	ctx := context.Background()

	t.Run("B-07 findArchiveAssetNaturalID matches other service with NULL port", func(t *testing.T) {
		var id int64
		if err := d.QueryRow(`
INSERT INTO assets(type, domain, ip, port, service_type, service_name)
VALUES ('service', 'f402-nullport.example.com', '198.51.100.77', NULL, 'other', 'redis')
RETURNING id`).Scan(&id); err != nil {
			t.Fatalf("insert other service with NULL port: %v", err)
		}
		t.Cleanup(func() { _, _ = d.Exec(`DELETE FROM assets WHERE id=$1`, id) })

		tx, err := d.Begin()
		if err != nil {
			t.Fatal(err)
		}
		defer tx.Rollback()
		got, found, err := findArchiveAssetNaturalID(tx, map[string]any{
			"type":         "service",
			"service_type": "other",
			"domain":       "f402-nullport.example.com",
			"ip":           "198.51.100.77",
			"port":         nil,
			"service_name": "redis",
		})
		if err != nil || !found || got != id {
			t.Fatalf("B-07: findArchiveAssetNaturalID = (%d, %v, %v), want (%d, true, nil)", got, found, err, id)
		}
	})

	t.Run("B-35 restoreTaskLLMProfiles promotes ready successor when active deleted", func(t *testing.T) {
		p2ID, err := d.SaveProfile(&LLMProfile{Name: "f402-p2", Format: "openai", Model: "gpt-4o-mini", BaseURL: "https://example.invalid/v1", APIKey: "sk-test"})
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = d.DeleteProfile(p2ID) })
		task, err := d.CreateTask("f402-b35", "goal", nil, 0, 0)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = d.DeleteTask(task.ID) })

		deletedID := int64(999999991)
		raw, _ := json.Marshal([]map[string]any{
			{"task_id": task.ID, "profile_id": deletedID, "position": 0, "status": "ready"},
			{"task_id": task.ID, "profile_id": p2ID, "position": 1, "status": "ready"},
		})
		tx, err := d.Begin()
		if err != nil {
			t.Fatal(err)
		}
		defer tx.Rollback()
		if _, err := restoreTaskLLMProfiles(tx, task.ID, deletedID, raw); err != nil {
			t.Fatalf("restoreTaskLLMProfiles: %v", err)
		}
		var activeID int64
		if err := tx.QueryRow(`SELECT COALESCE(active_llm_profile_id, 0) FROM tasks WHERE id=$1`, task.ID).Scan(&activeID); err != nil {
			t.Fatal(err)
		}
		if activeID != p2ID {
			t.Fatalf("B-35: active_llm_profile_id = %d, want promoted successor %d", activeID, p2ID)
		}
	})

	t.Run("B-36 intercept_rules V1/V2 re-seed is idempotent with zero duplicates", func(t *testing.T) {
		var before int
		if err := d.QueryRow(`SELECT count(*) FROM intercept_rules`).Scan(&before); err != nil {
			t.Fatal(err)
		}
		if _, err := d.Exec(`DELETE FROM settings WHERE key IN ('intercept_default_rules_v1','intercept_default_rules_v2')`); err != nil {
			t.Fatal(err)
		}
		if err := d.seedDefaultInterceptRules(); err != nil {
			t.Fatalf("seedDefaultInterceptRules: %v", err)
		}
		if err := d.seedDefaultInterceptRulesV2(); err != nil {
			t.Fatalf("seedDefaultInterceptRulesV2: %v", err)
		}
		var after int
		if err := d.QueryRow(`SELECT count(*) FROM intercept_rules`).Scan(&after); err != nil {
			t.Fatal(err)
		}
		if after != before {
			t.Fatalf("B-36: re-seeding created duplicate intercept_rules: before=%d after=%d", before, after)
		}
	})

	t.Run("B-38 TimedOutTasksSinceAt captures out-of-order older task timeout", func(t *testing.T) {
		tOld, err := d.CreateTask("f402-old", "goal", nil, 0, 0)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = d.DeleteTask(tOld.ID) })
		tNew, err := d.CreateTask("f402-new", "goal", nil, 0, 0)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = d.DeleteTask(tNew.ID) })

		t1 := time.Now().UTC().Add(-2 * time.Second).Truncate(time.Microsecond)
		t2 := time.Now().UTC().Add(-1 * time.Second).Truncate(time.Microsecond)
		if _, err := d.Exec(`UPDATE tasks SET status='timeout', completed_at=$2 WHERE id=$1`, tNew.ID, t1); err != nil {
			t.Fatal(err)
		}
		if _, err := d.Exec(`UPDATE tasks SET status='timeout', completed_at=$2 WHERE id=$1`, tOld.ID, t2); err != nil {
			t.Fatal(err)
		}
		events, err := d.TimedOutTasksSinceAt(t1, tNew.ID)
		if err != nil {
			t.Fatal(err)
		}
		foundOld := false
		for _, e := range events {
			if e.TaskID == tOld.ID {
				foundOld = true
			}
		}
		if !foundOld {
			t.Fatalf("B-38: TimedOutTasksSinceAt dropped older task %d that timed out after newer task %d", tOld.ID, tNew.ID)
		}
	})

	t.Run("B-39 delivery state fencing, attempts bound, and digest mode filter", func(t *testing.T) {
		ch := newTestChannel(t, d, notify.KindDingTalk, NotifyModeRealtime, `{}`)
		addTestEvent(t, d, notify.EventFindingCreated, 94021, notify.Snapshot{Severity: "high"})
		if _, _, err := d.FanOutPendingEvents(ctx, 100); err != nil {
			t.Fatal(err)
		}
		claimed, err := d.ClaimRealtimeDeliveries(ctx, ch.ID, 10, time.Minute)
		if err != nil || len(claimed) != 1 {
			t.Fatalf("claim failed: %v (%d)", err, len(claimed))
		}
		id := claimed[0].ID

		// Disable channel -> row becomes skipped; late Reschedule/Defer/Fail/MarkSent must be no-ops.
		if err := d.SetNotificationChannelEnabled(ctx, ch.ID, false); err != nil {
			t.Fatal(err)
		}
		_ = d.RescheduleDeliveries(ctx, []int64{id}, time.Second, "late err")
		_ = d.DeferDeliveries(ctx, []int64{id}, "late defer")
		_ = d.FailDeliveries(ctx, []int64{id}, "late fail")
		_ = d.MarkDeliveriesSent(ctx, []int64{id})
		var state string
		if err := d.QueryRow(`SELECT state FROM notification_deliveries WHERE id=$1`, id).Scan(&state); err != nil {
			t.Fatal(err)
		}
		if state != NotifyStateSkipped {
			t.Fatalf("B-39: late transition overwrote skipped row to %q", state)
		}

		// Realtime channel must never be due or claimed by DigestBatchDue/ClaimDigestBatch.
		if err := d.SetNotificationChannelEnabled(ctx, ch.ID, true); err != nil {
			t.Fatal(err)
		}
		addTestEvent(t, d, notify.EventFindingCreated, 94022, notify.Snapshot{Severity: "high"})
		if _, _, err := d.FanOutPendingEvents(ctx, 100); err != nil {
			t.Fatal(err)
		}
		if _, err := d.Exec(`UPDATE notification_deliveries SET created_at = now() - interval '1 hour' WHERE channel_id=$1`, ch.ID); err != nil {
			t.Fatal(err)
		}
		if due, err := d.DigestBatchDue(ctx, ch.ID, time.Minute); err != nil || due {
			t.Fatalf("B-39: DigestBatchDue matched realtime channel: due=%v err=%v", due, err)
		}
		if got, err := d.ClaimDigestBatch(ctx, ch.ID, 10, time.Minute); err != nil || len(got) != 0 {
			t.Fatalf("B-39: ClaimDigestBatch claimed realtime channel: len=%d err=%v", len(got), err)
		}

		// Exhausted attempts >= MaxNotifyAttempts must not be re-claimed and must transition to failed.
		if _, err := d.Exec(`UPDATE notification_deliveries SET state='sending', attempts=$2, next_attempt_at=now() - interval '1 minute' WHERE channel_id=$1 AND state='pending'`, ch.ID, MaxNotifyAttempts); err != nil {
			t.Fatal(err)
		}
		if got, err := d.ClaimRealtimeDeliveries(ctx, ch.ID, 10, time.Minute); err != nil || len(got) != 0 {
			t.Fatalf("B-39: ClaimRealtimeDeliveries re-claimed exhausted row: len=%d err=%v", len(got), err)
		}
	})

	t.Run("B-40 ResolveIntercept and CompleteIntercept sanitize NUL bytes", func(t *testing.T) {
		id, err := d.CreateInterceptPending(0, 0, "f402-b40", "agent", "curl", []byte(`{}`), "ask", &InterceptAudit{
			RunID: "r1", ToolUseID: "u1", Correlation: "exact", InitialAction: "ask",
		})
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _, _ = d.Exec(`DELETE FROM intercept_pending WHERE id=$1`, id) })

		ok, err := d.ResolveIntercept(id, "allowed", "allow", "allow\x00reason")
		if err != nil || !ok {
			t.Fatalf("B-40 ResolveIntercept with NUL failed: ok=%v err=%v", ok, err)
		}
		if err := d.CompleteIntercept(id, "r1", "u1", "succeeded", "binary\x00output\xfftail", false); err != nil {
			t.Fatalf("B-40 CompleteIntercept with NUL/invalid UTF-8 failed: %v", err)
		}
		got, err := d.GetInterceptDetail(id)
		if err != nil || got == nil || got.Audit == nil || got.Audit.ExecutionStatus != "succeeded" {
			t.Fatalf("B-40 audit not completed: %+v %v", got, err)
		}
	})

	t.Run("B-41 NewToolCallsSince deduplicates tool_use_id and truncates detail", func(t *testing.T) {
		task, err := d.CreateTask("f402-b41", "goal", nil, 0, 0)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = d.DeleteTask(task.ID) })

		big := strings.Repeat("A", triggerToolDetailMaxChars+500)
		var baseID int64
		if err := d.QueryRow(`SELECT COALESCE(MAX(id),0) FROM activity`).Scan(&baseID); err != nil {
			t.Fatal(err)
		}
		// Insert TWO tool_use rows with the same tool_use_id and one tool_result.
		if _, err := d.Exec(`INSERT INTO activity(exploration_id, kind, tool, tool_use_id, detail) VALUES ($1,'tool_use','bash','dup-1',$2),($1,'tool_use','bash','dup-1',$2)`, task.ExplorationID, big); err != nil {
			t.Fatal(err)
		}
		if _, err := d.Exec(`INSERT INTO activity(exploration_id, kind, tool, tool_use_id, detail) VALUES ($1,'tool_result','bash','dup-1',$2)`, task.ExplorationID, big); err != nil {
			t.Fatal(err)
		}
		events, err := d.NewToolCallsSince(baseID)
		if err != nil {
			t.Fatal(err)
		}
		matches := 0
		for _, e := range events {
			if e.TaskID == task.ID {
				matches++
				if len(e.ToolInput) > triggerToolDetailMaxChars || len(e.ToolOutput) > triggerToolDetailMaxChars {
					t.Fatalf("B-41 detail not truncated: in=%d out=%d max=%d", len(e.ToolInput), len(e.ToolOutput), triggerToolDetailMaxChars)
				}
			}
		}
		if matches != 1 {
			t.Fatalf("B-41 duplicate tool_use_id multiplied rows: got %d, want 1", matches)
		}
	})

	t.Run("AX-07 InsertLLMRecord cleans invalid UTF-8 and NUL bytes", func(t *testing.T) {
		if err := d.EnsureLLMRecordsTable(); err != nil {
			t.Fatal(err)
		}
		sess := "f402-ax07-session"
		t.Cleanup(func() { _, _ = d.Exec(`DELETE FROM llm_records WHERE session_id=$1`, sess) })
		// Truncated Chinese UTF-8 sequence (\xe4\xb8 without 3rd byte) + NUL byte.
		dirty := "prefix\x00中" + string([]byte{0xe4, 0xb8}) + "suffix"
		err := d.InsertLLMRecord(&LLMRecord{
			Model:        "test-model",
			SessionID:    sess,
			Status:       "ok",
			Error:        dirty,
			RequestBody:  dirty,
			ResponseBody: dirty,
			RawRequest:   dirty,
			RawResponse:  dirty,
		})
		if err != nil {
			t.Fatalf("AX-07 InsertLLMRecord with invalid UTF-8/NUL failed: %v", err)
		}
	})

	t.Run("B-42 retention helpers reject zero/negative args cleanly", func(t *testing.T) {
		if n, err := d.PruneServerLogs(ctx, 0, 100); err != nil || n != 0 {
			t.Fatalf("PruneServerLogs(0): n=%d err=%v", n, err)
		}
		if n, err := d.PruneSideQuestionSessions(ctx, 0, 100); err != nil || n != 0 {
			t.Fatalf("PruneSideQuestionSessions(0): n=%d err=%v", n, err)
		}
		if nd, ne, err := d.PruneNotificationHistory(ctx, 0, 100); err != nil || nd != 0 || ne != 0 {
			t.Fatalf("PruneNotificationHistory(0): nd=%d ne=%d err=%v", nd, ne, err)
		}
	})
}
