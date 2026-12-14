package db

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"github.com/Autumn-27/artex/sidequestion"
	"github.com/google/uuid"
)

var ErrSideBusy = errors.New("当前会话已有旁路问题正在回答")
var ErrSideParentGone = errors.New("旁路父会话已删除或归档")

// ErrSideSessionIdentityConflict reports a snapshot whose Parent cannot form a
// legal side_question_sessions row: side_question_sessions_check accepts either
// the conversation identity or the task+exploration identity, never both, and
// the task branch still requires its exploration id. Reported explicitly so the
// flush loop drops the snapshot instead of re-queueing it forever.
var ErrSideSessionIdentityConflict = errors.New("旁路快照的父身份无法构成合法会话键")

// sideSessionParent reduces a parent to the identity its row may carry and
// reports an error when no legal row exists (the task branch still needs its
// exploration id). The reduction itself lives in sidequestion.Parent.RowParent —
// the same rule Key uses — so a key and its row can never disagree (R112).
func sideSessionParent(p sidequestion.Parent) (sidequestion.Parent, error) {
	if reduced := p.RowParent(); reduced.ConversationID > 0 || reduced.TaskID > 0 && reduced.ExplorationID > 0 {
		return reduced, nil
	}
	return p, fmt.Errorf("%w: task_id=%d exploration_id=%d", ErrSideSessionIdentityConflict, p.TaskID, p.ExplorationID)
}

// Lock the real parent before the side session, also covering soft task/intent
// deletion. A delayed checkpoint cannot recreate data after archive cleanup.
func lockSideParent(ctx context.Context, tx *sql.Tx, p sidequestion.Parent) error {
	// Normalise exactly like SaveSideSnapshot/StartSideRequest so the parent we
	// lock is the one the row will reference when a parent carries both
	// identities (R112). The callers already normalise; this keeps the invariant
	// local to the function that acts on it.
	parent, err := sideSessionParent(p)
	if err != nil {
		return err
	}
	p = parent
	var id int64
	if p.ConversationID > 0 {
		err = tx.QueryRowContext(ctx, `SELECT id FROM conversations WHERE id=$1 FOR SHARE`, p.ConversationID).Scan(&id)
	} else {
		err = tx.QueryRowContext(ctx, `SELECT id FROM tasks WHERE id=$1 AND exploration_id=$2 AND deleted_at IS NULL AND archived_at IS NULL FOR SHARE`, p.TaskID, p.ExplorationID).Scan(&id)
		if err == nil && p.IntentID > 0 {
			// audit: 'deleted' must be excluded alongside 'stopped'. SoftDeleteIntent
			// sets state='deleted' and deletes side_question_sessions rows relying on
			// exactly this check to reject delayed checkpoints; with only 'stopped'
			// here, a late snapshot passed validation and SaveSideSnapshot's upsert
			// re-inserted the row, resurrecting data for an intent the user deleted.
			err = tx.QueryRowContext(ctx, `SELECT id FROM exploration_nodes WHERE id=$1 AND exploration_id=$2 AND kind='intent' AND state NOT IN ('stopped','deleted') FOR SHARE`, p.IntentID, p.ExplorationID).Scan(&id)
		}
	}
	if errors.Is(err, sql.ErrNoRows) {
		return ErrSideParentGone
	}
	return err
}

func nullableSideID(id int64) any {
	if id == 0 {
		return nil
	}
	return id
}

func (d *DB) SaveSideSnapshot(ctx context.Context, s sidequestion.Snapshot) error {
	tx, err := d.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if err = saveSideSnapshotTx(ctx, tx, s); err != nil {
		return err
	}
	return tx.Commit()
}

// saveSideSnapshotTx is the body of SaveSideSnapshot, shared with the F291 spool
// replay so the normal write and the replayed write can never drift apart in
// either the identity reduction or the monotonic version guard.
//
// The `WHERE (run_id,version) < (EXCLUDED...)` clause is what makes replay safe:
// it is a monotonic upsert, so a checkpoint replayed after PostgreSQL came back
// cannot overwrite a newer checkpoint that was written in the meantime.
func saveSideSnapshotTx(ctx context.Context, tx *sql.Tx, s sidequestion.Snapshot) error {
	// audit/R112: write the identity the CHECK accepts instead of the raw parent,
	// which may carry both conversation_id and task_id and can therefore NEVER be
	// inserted. Without this the flush loop re-queued the snapshot forever and the
	// session checkpoint was silently lost.
	parent, err := sideSessionParent(s.Parent)
	if err != nil {
		return err
	}
	s.Parent = parent
	b, err := json.Marshal(s)
	if err != nil {
		return err
	}
	if err = lockSideParent(ctx, tx, s.Parent); err != nil {
		return err
	}
	// F402 (B-42): Avoid rewriting identical TOASTed snapshot values when only
	// run_id/version advanced with unchanged content.
	_, err = tx.ExecContext(ctx, `INSERT INTO side_question_sessions(session_key,conversation_id,task_id,exploration_id,intent_id,run_id,version,snapshot)
VALUES($1,$2,$3,$4,$5,$6,$7,$8) ON CONFLICT(session_key) DO UPDATE SET
  run_id=EXCLUDED.run_id,
  version=EXCLUDED.version,
  snapshot=CASE WHEN side_question_sessions.snapshot = EXCLUDED.snapshot
                THEN side_question_sessions.snapshot
                ELSE EXCLUDED.snapshot END
WHERE (side_question_sessions.run_id,side_question_sessions.version)<(EXCLUDED.run_id,EXCLUDED.version)`,
		s.Parent.Key(), nullableSideID(s.Parent.ConversationID), nullableSideID(s.Parent.TaskID), nullableSideID(s.Parent.ExplorationID), nullableSideID(s.Parent.IntentID), s.RunID, s.Version, string(jsonbClean(b)))
	return err
}

// PruneSideQuestionSessions deletes aged side_question_sessions belonging to
// finished, deleted, or archived tasks (with no active running requests) in
// bounded batches to mitigate unbounded 24h TOAST storage growth (F402 / B-42).
func (d *DB) PruneSideQuestionSessions(ctx context.Context, olderThan time.Duration, batchLimit int) (int64, error) {
	if olderThan <= 0 || batchLimit <= 0 {
		return 0, nil
	}
	res, err := d.ExecContext(ctx, `
DELETE FROM side_question_sessions
WHERE session_key IN (
    SELECT s.session_key
    FROM side_question_sessions s
    JOIN tasks t ON t.id = s.task_id
    WHERE (t.status IN ('done','failed','timeout') OR t.deleted_at IS NOT NULL OR t.archived_at IS NOT NULL)
      AND COALESCE(t.completed_at, t.deleted_at, t.archived_at, t.updated_at) < now() - make_interval(secs => $1)
      AND NOT EXISTS (
          SELECT 1 FROM side_question_requests r
          WHERE r.session_key = s.session_key AND r.status = 'running'
      )
    ORDER BY s.session_key
    LIMIT $2
)`, int64(olderThan.Seconds()), batchLimit)
	if err != nil {
		return 0, err
	}
	n, _ := res.RowsAffected()
	return n, nil
}

func (d *DB) SideSnapshot(ctx context.Context, key string) (*sidequestion.Snapshot, error) {
	var b []byte
	err := d.QueryRowContext(ctx, `SELECT snapshot FROM side_question_sessions WHERE session_key=$1`, key).Scan(&b)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var s sidequestion.Snapshot
	err = json.Unmarshal(b, &s)
	return &s, err
}

const sideCols = `id,ordinal,session_key,generation,client_id,question,answer,status,error,model,snapshot_at,created_at,sequence,usage,context_info`

func (d *DB) ExistingSideRequest(ctx context.Context, key, client string) (*sidequestion.Exchange, error) {
	e, err := scanSide(d.QueryRowContext(ctx, `SELECT `+sideCols+` FROM side_question_requests WHERE session_key=$1 AND client_id=$2 AND generation=(SELECT generation FROM side_question_sessions WHERE session_key=$1)`, key, client))
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	return &e, err
}

func scanSide(row interface{ Scan(...any) error }) (sidequestion.Exchange, error) {
	var e sidequestion.Exchange
	var model, usage, info []byte
	err := row.Scan(&e.ID, &e.Ordinal, &e.SessionKey, &e.Generation, &e.ClientID, &e.Question, &e.Answer, &e.Status, &e.Error, &model, &e.SnapshotAt, &e.CreatedAt, &e.Sequence, &usage, &info)
	if err != nil {
		return e, err
	}
	if err = json.Unmarshal(model, &e.Model); err != nil {
		return e, err
	}
	if err = json.Unmarshal(info, &e.Context); err != nil {
		return e, err
	}
	err = json.Unmarshal(usage, &e.Usage)
	return e, err
}

func (d *DB) SideRequest(ctx context.Context, id string) (*sidequestion.Exchange, error) {
	e, err := scanSide(d.QueryRowContext(ctx, `SELECT `+sideCols+` FROM side_question_requests WHERE id=$1`, id))
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	return &e, err
}

func (d *DB) CurrentSideRequest(ctx context.Context, key string) (*sidequestion.Exchange, error) {
	e, err := scanSide(d.QueryRowContext(ctx, `SELECT `+sideCols+` FROM side_question_requests WHERE session_key=$1 AND status='running'`, key))
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	return &e, err
}

func (d *DB) SideHistory(ctx context.Context, key string, before int64, limit int) ([]sidequestion.Exchange, error) {
	rows, err := d.QueryContext(ctx, `SELECT `+sideCols+` FROM side_question_requests WHERE session_key=$1 AND ($2::bigint=0 OR ordinal<$2) ORDER BY ordinal DESC LIMIT $3`, key, before, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []sidequestion.Exchange{}
	for rows.Next() {
		e, err := scanSide(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, e)
	}
	return out, rows.Err()
}

func (d *DB) SideReplay(ctx context.Context, key string) ([]sidequestion.Exchange, error) {
	rows, err := d.QueryContext(ctx, `SELECT `+sideCols+` FROM side_question_requests WHERE session_key=$1 AND status='completed' ORDER BY ordinal DESC LIMIT 20`, key)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []sidequestion.Exchange{}
	for rows.Next() {
		e, err := scanSide(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, e)
	}
	for i, j := 0, len(out)-1; i < j; i, j = i+1, j-1 {
		out[i], out[j] = out[j], out[i]
	}
	return out, rows.Err()
}

func (d *DB) StartSideRequest(ctx context.Context, s sidequestion.Snapshot, clientID, question string) (*sidequestion.Exchange, bool, error) {
	// Same normalisation as SaveSideSnapshot: the session key handed out by the
	// HTTP layer must resolve to the row this call locks and reads (R112).
	parent, err := sideSessionParent(s.Parent)
	if err != nil {
		return nil, false, err
	}
	s.Parent = parent
	tx, err := d.BeginTx(ctx, nil)
	if err != nil {
		return nil, false, err
	}
	defer tx.Rollback()
	if err = lockSideParent(ctx, tx, s.Parent); err != nil {
		return nil, false, err
	}
	var generation int64
	err = tx.QueryRowContext(ctx, `SELECT generation FROM side_question_sessions WHERE session_key=$1 FOR UPDATE`, s.Parent.Key()).Scan(&generation)
	if errors.Is(err, sql.ErrNoRows) {
		// The parent row is alive (lockSideParent took its FOR SHARE above) but the
		// side session vanished: ClearSideHistory, an intent soft-delete, or archive
		// cleanup ran between the caller's snapshot and this transaction. This is the
		// same condition SaveSideSnapshot already reports as ErrSideParentGone, so
		// collapsing it here keeps the contract consistent and stops the HTTP layer
		// from returning the raw "sql: no rows in result set" as a 409 body.
		return nil, false, ErrSideParentGone
	}
	if err != nil {
		return nil, false, err
	}
	e, err := scanSide(tx.QueryRowContext(ctx, `SELECT `+sideCols+` FROM side_question_requests WHERE session_key=$1 AND generation=$2 AND client_id=$3`, s.Parent.Key(), generation, clientID))
	if err == nil {
		if e.Question != question {
			return nil, false, fmt.Errorf("同一请求 ID 不能用于不同问题")
		}
		return &e, false, tx.Commit()
	}
	if !errors.Is(err, sql.ErrNoRows) {
		return nil, false, err
	}
	var busy bool
	if err = tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM side_question_requests WHERE session_key=$1 AND status='running')`, s.Parent.Key()).Scan(&busy); err != nil {
		return nil, false, err
	}
	if busy {
		return nil, false, ErrSideBusy
	}
	model, err := json.Marshal(s.Model)
	if err != nil {
		return nil, false, err
	}
	e, err = scanSide(tx.QueryRowContext(ctx, `INSERT INTO side_question_requests(id,session_key,generation,client_id,question,status,model,snapshot_at) VALUES($1,$2,$3,$4,$5,'running',$6,$7) RETURNING `+sideCols, uuid.NewString(), s.Parent.Key(), generation, clientID, question, string(model), s.CapturedAt))
	if err != nil {
		return nil, false, err
	}
	return &e, true, tx.Commit()
}

// Conditional updates cannot resurrect deleted history or overwrite a terminal
// cancellation with a late provider callback.
func (d *DB) UpdateSideRequest(ctx context.Context, e sidequestion.Exchange) (bool, error) {
	usage, err := json.Marshal(e.Usage)
	if err != nil {
		return false, err
	}
	info, err := json.Marshal(e.Context)
	if err != nil {
		return false, err
	}
	r, err := d.ExecContext(ctx, `UPDATE side_question_requests r SET answer=$2,status=$3,error=$4,sequence=$5,usage=$6,context_info=$7
WHERE r.id=$1 AND r.status='running' AND r.sequence<$5 AND EXISTS(SELECT 1 FROM side_question_sessions s WHERE s.session_key=r.session_key AND s.generation=r.generation)`, e.ID, e.Answer, e.Status, e.Error, e.Sequence, string(usage), string(info))
	if err != nil {
		return false, err
	}
	n, err := r.RowsAffected()
	return n == 1, err
}

func (d *DB) ClearSideHistory(ctx context.Context, key string) error {
	tx, err := d.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if _, err = tx.ExecContext(ctx, `UPDATE side_question_sessions SET generation=generation+1,memory='{}' WHERE session_key=$1`, key); err != nil {
		return err
	}
	if _, err = tx.ExecContext(ctx, `DELETE FROM side_question_requests WHERE session_key=$1`, key); err != nil {
		return err
	}
	return tx.Commit()
}

func (d *DB) SideMemory(ctx context.Context, e sidequestion.Exchange) (sidequestion.Memory, error) {
	var memory sidequestion.Memory
	var raw []byte
	err := d.QueryRowContext(ctx, `SELECT s.memory FROM side_question_sessions s JOIN side_question_requests r ON r.session_key=s.session_key
WHERE r.id=$1 AND r.generation=s.generation AND s.generation=$2 AND r.status='running'`, e.ID, e.Generation).Scan(&raw)
	if err != nil {
		return memory, err
	}
	err = json.Unmarshal(raw, &memory)
	return memory, err
}

// Unlike SideReplay's UI-era 20-row window, this cursor visits all unsummarized
// successful exchanges, in bounded pages and only before the admitted request.
func (d *DB) SideReplayPage(ctx context.Context, e sidequestion.Exchange, after int64) ([]sidequestion.Exchange, error) {
	rows, err := d.QueryContext(ctx, `SELECT `+sideCols+` FROM side_question_requests WHERE session_key=$1 AND generation=$2
AND status='completed' AND ordinal>$3 AND ordinal<$4 ORDER BY ordinal LIMIT 20`, e.SessionKey, e.Generation, after, e.Ordinal)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []sidequestion.Exchange
	for rows.Next() {
		item, err := scanSide(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, item)
	}
	return out, rows.Err()
}

func (d *DB) SaveSideMemory(ctx context.Context, e sidequestion.Exchange, memory sidequestion.Memory) error {
	raw, err := json.Marshal(memory)
	if err != nil {
		return err
	}
	result, err := d.ExecContext(ctx, `UPDATE side_question_sessions s SET memory=$3 WHERE s.session_key=$1 AND s.generation=$2
AND EXISTS(SELECT 1 FROM side_question_requests r WHERE r.id=$4 AND r.session_key=s.session_key AND r.generation=s.generation AND r.status='running')`, e.SessionKey, e.Generation, string(raw), e.ID)
	if err != nil {
		return err
	}
	n, err := result.RowsAffected()
	if err == nil && n == 0 {
		return ErrSideParentGone
	}
	return err
}

func (d *DB) InterruptSideRequests(ctx context.Context) error {
	_, err := d.ExecContext(ctx, `UPDATE side_question_requests SET status='interrupted',error='服务重启，回答已中断',sequence=sequence+1 WHERE status='running'`)
	return err
}
