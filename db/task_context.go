package db

import (
	"database/sql"
	"fmt"
	"strings"
	"time"
	"unicode/utf8"
)

const IntentBlockedLLMQuota = "llm_quota_exhausted"

// TaskLLMProfile is one ordered entry in a task's explicit failover chain.
type TaskLLMProfile struct {
	ProfileID   int64      `json:"profile_id"`
	Position    int        `json:"position"`
	Status      string     `json:"status"`
	LastError   string     `json:"last_error,omitempty"`
	ExhaustedAt *time.Time `json:"exhausted_at,omitempty"`
}

// TaskSource identifies one directly related task and its exploration.
type TaskSource struct {
	TaskID        int64
	ExplorationID int64
	Description   string
	Goal          string
	Status        string
}

// TaskLLMTransition reports the shared task-level result of marking one profile
// quota-exhausted. NextProfileID is nil when the explicit chain is exhausted.
type TaskLLMTransition struct {
	PreviousProfileID int64
	NextProfileID     *int64
	ChainExhausted    bool
	Advanced          bool
	// Stale means the chain was replaced after the failing call selected its
	// provider. The caller may retry a pre-stream request against the new chain,
	// but must not report or persist a transition for this result.
	Stale bool
}

func (d *DB) hydrateTaskContext(t *Task) error {
	if t == nil {
		return nil
	}
	// A nil cursor on a non-empty chain is a persisted end-of-chain marker. Do not
	// repair it from an earlier ready entry: the user may have manually selected a
	// profile in the middle and legitimately exhausted every candidate after it.
	legacyProfileID, activeProfileID, revision, chain, err := d.taskLLMContext(t.ID)
	if err != nil {
		return err
	}
	sources, err := d.TaskSourceIDs(t.ID)
	if err != nil {
		return err
	}
	t.SourceTaskIDs = sources
	companies, err := d.TaskCompanyIDs(t.ID)
	if err != nil {
		return err
	}
	t.CompanyIDs = companies
	applyTaskLLMContext(t, legacyProfileID, activeProfileID, revision, chain)
	return nil
}

func applyTaskLLMContext(
	t *Task,
	legacyProfileID, activeProfileID *int64,
	revision int64,
	chain []TaskLLMProfile,
) {
	t.LLMProfileID = legacyProfileID
	t.ActiveLLMProfileID = activeProfileID
	t.LLMChainRevision = revision
	t.LLMProfileIDs = make([]int64, 0, len(chain))
	t.LLMFailoverState = "default"
	t.LLMFailoverReason = ""
	var latest *TaskLLMProfile
	activeReady := false
	for i := range chain {
		entry := chain[i]
		t.LLMProfileIDs = append(t.LLMProfileIDs, entry.ProfileID)
		if t.ActiveLLMProfileID != nil && entry.ProfileID == *t.ActiveLLMProfileID && entry.Status == "ready" {
			activeReady = true
		}
		if entry.ExhaustedAt != nil && (latest == nil || entry.ExhaustedAt.After(*latest.ExhaustedAt)) {
			copy := entry
			latest = &copy
		}
	}
	if len(chain) > 0 {
		if activeReady {
			t.LLMFailoverState = "ready"
		} else {
			t.LLMFailoverState = "chain_exhausted"
		}
	}
	if latest != nil {
		t.LLMFailoverReason = latest.LastError
	}
}

type taskBatchContext struct {
	legacyProfileID *int64
	activeProfileID *int64
	revision        int64
	chain           []TaskLLMProfile
	sourceIDs       []int64
	companyIDs      []int64
}

// hydrateTasksContext loads every task's LLM chain, source tasks, and company
// scopes with three bulk queries. ListTasks used to issue these queries once per
// task, making startup and task-list hydration grow as 3N+1 database round trips.
func (d *DB) hydrateTasksContext(tasks []*Task) error {
	if len(tasks) == 0 {
		return nil
	}

	ids := make([]int64, 0, len(tasks))
	contexts := make(map[int64]*taskBatchContext, len(tasks))
	byID := make(map[int64]*Task, len(tasks))
	for _, task := range tasks {
		if task == nil {
			continue
		}
		ids = append(ids, task.ID)
		contexts[task.ID] = &taskBatchContext{}
		byID[task.ID] = task
	}
	if len(ids) == 0 {
		return nil
	}

	rows, err := d.Query(`
SELECT t.id, t.llm_profile_id, t.active_llm_profile_id, t.llm_chain_revision,
       p.profile_id, p.position, p.status, COALESCE(p.last_error,''), p.exhausted_at
FROM tasks t
LEFT JOIN task_llm_profiles p ON p.task_id=t.id
WHERE t.id=ANY($1::bigint[])
ORDER BY t.id, p.position NULLS LAST`, ids)
	if err != nil {
		return err
	}
	for rows.Next() {
		var taskID, revision int64
		var legacy, active, profileID, position sql.NullInt64
		var status, lastError sql.NullString
		var exhaustedAt sql.NullTime
		if err := rows.Scan(
			&taskID, &legacy, &active, &revision,
			&profileID, &position, &status, &lastError, &exhaustedAt,
		); err != nil {
			rows.Close()
			return err
		}
		context := contexts[taskID]
		if context == nil {
			continue
		}
		context.revision = revision
		if legacy.Valid {
			id := legacy.Int64
			context.legacyProfileID = &id
		}
		if active.Valid {
			id := active.Int64
			context.activeProfileID = &id
		}
		if profileID.Valid {
			entry := TaskLLMProfile{
				ProfileID: profileID.Int64,
				Position:  int(position.Int64),
				Status:    status.String,
				LastError: lastError.String,
			}
			if exhaustedAt.Valid {
				ts := exhaustedAt.Time
				entry.ExhaustedAt = &ts
			}
			context.chain = append(context.chain, entry)
		}
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		return err
	}
	rows.Close()

	rows, err = d.Query(`
SELECT task_id, source_task_id
FROM task_relations
WHERE task_id=ANY($1::bigint[])
ORDER BY task_id, created_at, source_task_id`, ids)
	if err != nil {
		return err
	}
	for rows.Next() {
		var taskID, sourceID int64
		if err := rows.Scan(&taskID, &sourceID); err != nil {
			rows.Close()
			return err
		}
		if context := contexts[taskID]; context != nil {
			context.sourceIDs = append(context.sourceIDs, sourceID)
		}
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		return err
	}
	rows.Close()

	rows, err = d.Query(`
SELECT task_id, company_id
FROM task_scope
WHERE task_id=ANY($1::bigint[]) AND kind='company' AND company_id IS NOT NULL
ORDER BY task_id, id`, ids)
	if err != nil {
		return err
	}
	for rows.Next() {
		var taskID, companyID int64
		if err := rows.Scan(&taskID, &companyID); err != nil {
			rows.Close()
			return err
		}
		if context := contexts[taskID]; context != nil {
			context.companyIDs = append(context.companyIDs, companyID)
		}
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		return err
	}
	rows.Close()

	for id, context := range contexts {
		task := byID[id]
		task.SourceTaskIDs = context.sourceIDs
		task.CompanyIDs = context.companyIDs
		applyTaskLLMContext(
			task,
			context.legacyProfileID,
			context.activeProfileID,
			context.revision,
			context.chain,
		)
	}
	return nil
}

// taskLLMContext reads the compatibility profile, current cursor, and ordered
// chain in one statement. Runtime chain edits commit atomically, and one SQL
// statement gives hydration one matching snapshot instead of a transient mix of
// an old task cursor and a newly replaced chain (or vice versa).
func (d *DB) taskLLMContext(taskID int64) (*int64, *int64, int64, []TaskLLMProfile, error) {
	rows, err := d.Query(`
SELECT t.llm_profile_id, t.active_llm_profile_id, t.llm_chain_revision,
       p.profile_id, p.position, p.status, COALESCE(p.last_error,''), p.exhausted_at
FROM tasks t
LEFT JOIN task_llm_profiles p ON p.task_id=t.id
WHERE t.id=$1
ORDER BY p.position NULLS LAST`, taskID)
	if err != nil {
		return nil, nil, 0, nil, err
	}
	defer rows.Close()
	var (
		legacyProfileID *int64
		activeProfileID *int64
		revision        int64
		chain           []TaskLLMProfile
		found           bool
	)
	for rows.Next() {
		var legacy, active, profileID, position sql.NullInt64
		var rowRevision int64
		var status, lastError sql.NullString
		var exhaustedAt sql.NullTime
		if err := rows.Scan(&legacy, &active, &rowRevision, &profileID, &position, &status, &lastError, &exhaustedAt); err != nil {
			return nil, nil, 0, nil, err
		}
		if !found {
			found = true
			revision = rowRevision
			if legacy.Valid {
				id := legacy.Int64
				legacyProfileID = &id
			}
			if active.Valid {
				id := active.Int64
				activeProfileID = &id
			}
		}
		if !profileID.Valid {
			continue
		}
		entry := TaskLLMProfile{
			ProfileID: profileID.Int64,
			Position:  int(position.Int64),
			Status:    status.String,
			LastError: lastError.String,
		}
		if exhaustedAt.Valid {
			ts := exhaustedAt.Time
			entry.ExhaustedAt = &ts
		}
		chain = append(chain, entry)
	}
	if err := rows.Err(); err != nil {
		return nil, nil, 0, nil, err
	}
	if !found {
		return nil, nil, 0, nil, sql.ErrNoRows
	}
	return legacyProfileID, activeProfileID, revision, chain, nil
}

func (d *DB) TaskSourceIDs(taskID int64) ([]int64, error) {
	rows, err := d.Query(`SELECT source_task_id FROM task_relations WHERE task_id=$1 ORDER BY created_at, source_task_id`, taskID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []int64
	for rows.Next() {
		var id int64
		if err := rows.Scan(&id); err != nil {
			return nil, err
		}
		out = append(out, id)
	}
	return out, rows.Err()
}

// TaskCompanyIDs returns the companies whose asset scopes are available to the
// task. The task_scope rows remain the single source of truth.
func (d *DB) TaskCompanyIDs(taskID int64) ([]int64, error) {
	rows, err := d.Query(`
SELECT company_id FROM task_scope
WHERE task_id=$1 AND kind='company' AND company_id IS NOT NULL
ORDER BY id`, taskID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []int64
	for rows.Next() {
		var id int64
		if err := rows.Scan(&id); err != nil {
			return nil, err
		}
		out = append(out, id)
	}
	return out, rows.Err()
}

func (d *DB) TaskSources(taskID int64) ([]TaskSource, error) {
	rows, err := d.Query(`
SELECT t.id, t.exploration_id, t.description, t.goal, t.status
FROM task_relations r
JOIN tasks t ON t.id=r.source_task_id AND t.deleted_at IS NULL
WHERE r.task_id=$1
ORDER BY r.created_at, r.source_task_id`, taskID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []TaskSource
	for rows.Next() {
		var source TaskSource
		if err := rows.Scan(&source.TaskID, &source.ExplorationID, &source.Description, &source.Goal, &source.Status); err != nil {
			return nil, err
		}
		out = append(out, source)
	}
	return out, rows.Err()
}

func (d *DB) TaskLLMProfiles(taskID int64) ([]TaskLLMProfile, error) {
	rows, err := d.Query(`SELECT profile_id, position, status, COALESCE(last_error,''), exhausted_at
FROM task_llm_profiles WHERE task_id=$1 ORDER BY position`, taskID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []TaskLLMProfile
	for rows.Next() {
		var entry TaskLLMProfile
		if err := rows.Scan(&entry.ProfileID, &entry.Position, &entry.Status, &entry.LastError, &entry.ExhaustedAt); err != nil {
			return nil, err
		}
		out = append(out, entry)
	}
	return out, rows.Err()
}

// ReplaceTaskLLMProfiles atomically replaces and resets the explicit task chain.
// activeProfileID=0 selects the first entry. An empty list restores the existing
// agent-binding/global fallback behavior.
// 终态(done/failed/timeout)任务同样允许改链:任务结束后主 Agent 对话仍会走这条链,
// 链上模型不可用时必须能换,否则已完成任务就再也没法交互了。
func (d *DB) ReplaceTaskLLMProfiles(taskID int64, profileIDs []int64, activeProfileID int64) error {
	tx, err := d.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	// Keep the task -> profile lock order shared by all task LLM mutations and
	// DeleteProfile. Inserts below may take KEY SHARE locks on llm_profiles for
	// their foreign keys, so the task row must be locked before any of them.
	var lockedID int64
	if err := tx.QueryRow(`SELECT id FROM tasks WHERE id=$1 AND deleted_at IS NULL FOR UPDATE`, taskID).Scan(&lockedID); err != nil {
		if err == sql.ErrNoRows {
			return fmt.Errorf("task %d not found", taskID)
		}
		return err
	}
	if _, err := tx.Exec(`DELETE FROM task_llm_profiles WHERE task_id=$1`, taskID); err != nil {
		return err
	}
	if err := insertTaskLLMProfiles(tx, taskID, profileIDs); err != nil {
		return err
	}
	if len(profileIDs) == 0 {
		activeProfileID = 0
	} else if activeProfileID == 0 {
		activeProfileID = profileIDs[0]
	}
	// Reject a negative id before the `> 0` tests below. They only special-case 0
	// ("pick the first entry"), so -1 used to slip past the membership check, leave
	// `active` nil, and clear active_llm_profile_id/llm_profile_id in the UPDATE —
	// the caller got a success response while the task silently lost its active
	// profile. A bad id must be an error, never a silent unset.
	if activeProfileID < 0 {
		return fmt.Errorf("active LLM profile %d is invalid", activeProfileID)
	}
	if activeProfileID > 0 {
		found := false
		for _, id := range profileIDs {
			found = found || id == activeProfileID
		}
		if !found {
			return fmt.Errorf("active LLM profile %d is not in the task chain", activeProfileID)
		}
	}
	var active any
	if activeProfileID > 0 {
		active = activeProfileID
	}
	if _, err := tx.Exec(`UPDATE tasks
SET active_llm_profile_id=$2, llm_profile_id=$2, llm_chain_revision=llm_chain_revision+1
WHERE id=$1`, taskID, active); err != nil {
		return err
	}
	return tx.Commit()
}

// MarkTaskLLMProfileQuotaExhausted advances the shared task cursor once. A late
// in-flight error from an older profile records that entry as exhausted but does
// not advance past the profile another call already selected.
func (d *DB) MarkTaskLLMProfileQuotaExhausted(taskID, profileID int64, reason string) (TaskLLMTransition, error) {
	return d.markTaskLLMProfileQuotaExhausted(taskID, profileID, 0, false, reason)
}

// MarkTaskLLMProfileQuotaExhaustedAtRevision applies a provider failure only
// when it belongs to the chain snapshot used to start that call.
func (d *DB) MarkTaskLLMProfileQuotaExhaustedAtRevision(taskID, profileID, revision int64, reason string) (TaskLLMTransition, error) {
	return d.markTaskLLMProfileQuotaExhausted(taskID, profileID, revision, true, reason)
}

// TaskLLMQuotaReset reports one chain entry the TTL sweep returned to ready.
//
// ExhaustedAt is the timestamp the row carried BEFORE the sweep (the sweep clears
// it so the next failure starts a fresh TTL), which is what makes the log line
// able to name how long the entry was parked.
type TaskLLMQuotaReset struct {
	TaskID         int64
	ProfileID      int64
	ExhaustedAt    time.Time
	Reason         string
	CursorRestored bool
}

// ResetExpiredTaskLLMProfileQuota returns quota-exhausted chain entries to ready
// once they are older than ttl (F226 / R224).
//
// Why this exists: markTaskLLMProfileQuotaExhausted is the ONLY writer of
// status='quota_exhausted' and it only ever SETS it (db/task_context.go, one
// UPDATE: status='quota_exhausted', exhausted_at=now()). Nothing in the tree ever
// cleared it, so a chain entry — and therefore the task cursor that points at it —
// stayed parked until the user edited the chain or archived the task. R217's
// borrow keeps such a task RUNNING (on a pool member), but the configured profile
// never came back even after its quota fully recovered (production task 12,
// profile 4: exhausted 19h with the quota long since restored).
//
// Design (deliberately the least clever option, mirroring the F216 poison TTL):
//
//   - TIME is the signal. Probing a profile would cost a real LLM call and needs
//     an owner goroutine per profile; the global llm_profile_health registry
//     describes the POOL breaker, not one task's chain, so it cannot answer this
//     question. A timestamp that already exists is the only self-contained fact.
//   - The re-probe cost is bounded: at most one extra call per entry per ttl, and
//     only for entries that are actually parked. If the quota is still gone the
//     very next call re-marks the row (status + a fresh exhausted_at), so the
//     entry returns to exactly the state it is in today — one wasted attempt per
//     ttl is the whole price of automatic recovery.
//   - ttl <= 0 is "off" and reproduces the historical behaviour byte for byte.
//
// Scope of the two mutations is NOT the same, on purpose:
//
//   - EVERY expired entry goes back to 'ready' (last_error is kept: it is still
//     the last error seen, and clearing the status must not erase the diagnosis).
//   - The task CURSOR is restored only for a single-member chain whose cursor is
//     NULL. For such a chain the end-of-chain marker can only mean "this one entry
//     is exhausted", so restoring it is unambiguous — and it is exactly the
//     production shape (tasks 10/12/13/14/15: 4 of 5 are single-member). For a
//     chain of two or more members the NULL marker carries information this sweep
//     does not have: hydrateTaskContext documents that the user may have selected
//     a profile mid-chain on purpose, so re-pointing at an EARLIER entry would run
//     the task on a profile the user deliberately skipped. Those chains keep the
//     documented hard stop (and R217's borrow gate keeps them untouched anyway).
//
// Lock order is the one every other task-chain mutation uses (task row first, then
// profile rows) so this sweep cannot deadlock against markTaskLLMProfileQuotaExhausted
// or ReplaceTaskLLMProfiles.
func (d *DB) ResetExpiredTaskLLMProfileQuota(ttl time.Duration) ([]TaskLLMQuotaReset, error) {
	if ttl <= 0 {
		return nil, nil
	}
	// F270: the quota sweeper polls this on its period, and during the 51-minute
	// outage each poll produced a connect attempt. Inside the backoff window there
	// is nothing useful to do: the rows that expired stay flagged and this sweep
	// picks them up once PG answers again, so skipping loses no recovery.
	if !ConnAvailable() {
		return nil, nil
	}
	tx, err := d.Begin()
	if err != nil {
		if NotePGError(err) {
			return nil, nil
		}
		return nil, err
	}
	defer tx.Rollback()

	// Lock the owning task rows first (in id order, which is the order every
	// caller takes them), so a concurrent mark-and-advance cannot interleave
	// between "which rows expired" and "what the cursor should become".
	rows, err := tx.Query(`SELECT id FROM tasks
WHERE deleted_at IS NULL
  AND id IN (SELECT task_id FROM task_llm_profiles
              WHERE status='quota_exhausted' AND exhausted_at IS NOT NULL
                AND exhausted_at <= now() - make_interval(secs => $1::double precision))
ORDER BY id
FOR UPDATE`, ttl.Seconds())
	if err != nil {
		if NotePGError(err) {
			return nil, nil
		}
		return nil, err
	}
	var taskIDs []int64
	for rows.Next() {
		var id int64
		if err := rows.Scan(&id); err != nil {
			rows.Close()
			return nil, err
		}
		taskIDs = append(taskIDs, id)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return nil, err
	}
	if len(taskIDs) == 0 {
		return nil, tx.Commit()
	}

	// Read the expired rows (locking them, ordered by the chain position so two
	// sweeps cannot take the same pair in opposite order) and the values the
	// UPDATE is about to overwrite.
	type expiredRow struct {
		taskID      int64
		profileID   int64
		position    int
		exhaustedAt time.Time
		reason      string
	}
	var expired []expiredRow
	for _, taskID := range taskIDs {
		entries, err := tx.Query(`SELECT profile_id, position, exhausted_at, COALESCE(last_error,'')
FROM task_llm_profiles
WHERE task_id=$1 AND status='quota_exhausted' AND exhausted_at IS NOT NULL
  AND exhausted_at <= now() - make_interval(secs => $2::double precision)
ORDER BY position
FOR UPDATE`, taskID, ttl.Seconds())
		if err != nil {
			return nil, err
		}
		for entries.Next() {
			var row expiredRow
			row.taskID = taskID
			if err := entries.Scan(&row.profileID, &row.position, &row.exhaustedAt, &row.reason); err != nil {
				entries.Close()
				return nil, err
			}
			expired = append(expired, row)
		}
		entries.Close()
		if err := entries.Err(); err != nil {
			return nil, err
		}
	}
	if len(expired) == 0 {
		return nil, tx.Commit()
	}

	if _, err := tx.Exec(`UPDATE task_llm_profiles
SET status='ready', exhausted_at=NULL
WHERE task_id=$1 AND profile_id=$2 AND status='quota_exhausted'`, expired[0].taskID, expired[0].profileID); err != nil {
		return nil, err
	}
	out := make([]TaskLLMQuotaReset, 0, len(expired))
	out = append(out, TaskLLMQuotaReset{
		TaskID: expired[0].taskID, ProfileID: expired[0].profileID,
		ExhaustedAt: expired[0].exhaustedAt, Reason: expired[0].reason,
	})
	for _, row := range expired[1:] {
		// Each statement carries its own parameters; issuing one UPDATE per row
		// keeps the "(task, profile)" predicate explicit instead of interpolating
		// a value list, and the sweep touches a handful of rows at most.
		if _, err := tx.Exec(`UPDATE task_llm_profiles
SET status='ready', exhausted_at=NULL
WHERE task_id=$1 AND profile_id=$2 AND status='quota_exhausted'`, row.taskID, row.profileID); err != nil {
			return nil, err
		}
		out = append(out, TaskLLMQuotaReset{
			TaskID: row.taskID, ProfileID: row.profileID,
			ExhaustedAt: row.exhaustedAt, Reason: row.reason,
		})
	}

	// Cursor restoration: only the unambiguous single-member shape, and only while
	// the marker is still NULL (a concurrent edit keeps its own cursor).
	restoredAt := make(map[string]bool, len(out))
	for i := range out {
		entry := &out[i]
		key := fmt.Sprintf("%d/%d", entry.TaskID, entry.ProfileID)
		if restoredAt[key] {
			continue
		}
		restoredAt[key] = true
		var (
			members    int
			readyCount int
			readyID    int64
		)
		if err := tx.QueryRow(`SELECT count(*),
       count(*) FILTER (WHERE status='ready'),
       COALESCE(max(profile_id) FILTER (WHERE status='ready'), 0)
FROM task_llm_profiles WHERE task_id=$1`, entry.TaskID).Scan(&members, &readyCount, &readyID); err != nil {
			return nil, err
		}
		if members != 1 || readyCount != 1 || readyID <= 0 {
			continue
		}
		res, err := tx.Exec(`UPDATE tasks
SET active_llm_profile_id=$2, llm_profile_id=$2, llm_chain_revision=llm_chain_revision+1
WHERE id=$1 AND active_llm_profile_id IS NULL AND deleted_at IS NULL`, entry.TaskID, readyID)
		if err != nil {
			return nil, err
		}
		if n, _ := res.RowsAffected(); n == 1 {
			entry.CursorRestored = true
		}
	}
	return out, tx.Commit()
}

func (d *DB) markTaskLLMProfileQuotaExhausted(taskID, profileID, revision int64, checkRevision bool, reason string) (TaskLLMTransition, error) {
	var out TaskLLMTransition
	tx, err := d.Begin()
	if err != nil {
		return out, err
	}
	defer tx.Rollback()
	var (
		active          sql.NullInt64
		currentRevision int64
	)
	if err := tx.QueryRow(`SELECT active_llm_profile_id, llm_chain_revision FROM tasks WHERE id=$1 FOR UPDATE`, taskID).Scan(&active, &currentRevision); err != nil {
		return out, err
	}
	out.PreviousProfileID = profileID
	if checkRevision && revision != currentRevision {
		out.Stale = true
		return out, tx.Commit()
	}
	var (
		position    int
		entryStatus string
	)
	if err := tx.QueryRow(`SELECT position, status FROM task_llm_profiles WHERE task_id=$1 AND profile_id=$2`, taskID, profileID).
		Scan(&position, &entryStatus); err != nil {
		if err == sql.ErrNoRows {
			// The chain was edited while this request was in flight. Its provider
			// error remains valid for the caller, but it must not mutate the new chain.
			return out, tx.Commit()
		}
		return out, err
	}
	// Once the cursor reached the end, late failures must be idempotent. This also
	// prevents an older in-flight request from reviving a ready entry before a
	// manually selected starting position.
	if !active.Valid {
		out.ChainExhausted = true
		return out, tx.Commit()
	}
	reason = truncateUTF8(strings.TrimSpace(reason), 1000)
	if entryStatus != "quota_exhausted" {
		if _, err := tx.Exec(`UPDATE task_llm_profiles
SET status='quota_exhausted', last_error=$3, exhausted_at=now()
WHERE task_id=$1 AND profile_id=$2`, taskID, profileID, reason); err != nil {
			return out, err
		}
	}
	if active.Valid && active.Int64 != profileID {
		next := active.Int64
		out.NextProfileID = &next
		return out, tx.Commit()
	}
	var next int64
	err = tx.QueryRow(`SELECT profile_id FROM task_llm_profiles
WHERE task_id=$1 AND position>$2 AND status='ready'
ORDER BY position LIMIT 1`, taskID, position).Scan(&next)
	switch err {
	case nil:
		out.Advanced = true
		out.NextProfileID = &next
		if _, err := tx.Exec(`UPDATE tasks
				SET active_llm_profile_id=$2, llm_profile_id=$2, llm_chain_revision=llm_chain_revision+1
				WHERE id=$1`, taskID, next); err != nil {
			return out, err
		}
	case sql.ErrNoRows:
		out.Advanced = true
		out.ChainExhausted = true
		if _, err := tx.Exec(`UPDATE tasks
				SET active_llm_profile_id=NULL, llm_profile_id=NULL, llm_chain_revision=llm_chain_revision+1
				WHERE id=$1`, taskID); err != nil {
			return out, err
		}
	default:
		return out, err
	}
	return out, tx.Commit()
}

func truncateUTF8(value string, maxBytes int) string {
	value = strings.ToValidUTF8(value, "\uFFFD")
	if maxBytes <= 0 {
		return ""
	}
	if len(value) <= maxBytes {
		return value
	}
	end := maxBytes
	for end > 0 && !utf8.ValidString(value[:end]) {
		end--
	}
	return value[:end]
}

func (s *ExplorationStore) SetIntentBlockedReason(id int64, reason string) error {
	_, err := s.db.Exec(`UPDATE exploration_nodes
SET state='blocked', blocked_reason=NULLIF($1,''), completed_at=now()
WHERE id=$2 AND exploration_id=$3 AND kind='intent'`, reason, id, s.expID)
	return err
}

func (s *ExplorationStore) ReopenIntentsByBlockedReason(reason string) (int64, error) {
	res, err := s.db.Exec(`UPDATE exploration_nodes
SET state='open', blocked_reason=NULL, completed_at=NULL
WHERE exploration_id=$1 AND kind='intent' AND state='blocked' AND blocked_reason=$2`, s.expID, reason)
	if err != nil {
		return 0, err
	}
	n, _ := res.RowsAffected()
	return n, nil
}
