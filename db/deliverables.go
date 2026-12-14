package db

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"
)

const (
	TaskModeSecurity = "security"
	TaskModeGeneral  = "general"
)

var (
	ErrTaskModeInvalid     = errors.New("invalid task mode")
	ErrDeliverableInvalid  = errors.New("invalid deliverable")
	ErrDeliverableNotFound = errors.New("deliverable not found")
)

// NormalizeTaskMode maps "" -> "security", accepts "security"|"general"
// (case-insensitive, trimmed). Invalid non-empty values return ErrTaskModeInvalid.
func NormalizeTaskMode(raw string) (string, error) {
	s := strings.ToLower(strings.TrimSpace(raw))
	if s == "" || s == TaskModeSecurity {
		return TaskModeSecurity, nil
	}
	if s == TaskModeGeneral {
		return TaskModeGeneral, nil
	}
	return "", fmt.Errorf("%w: %q", ErrTaskModeInvalid, raw)
}

// ValidTaskMode reports whether s is "security" or "general".
func ValidTaskMode(s string) bool {
	return s == TaskModeSecurity || s == TaskModeGeneral
}

const (
	DeliverableKindReport    = "report"
	DeliverableKindCode      = "code"
	DeliverableKindDataset   = "dataset"
	DeliverableKindAnalysis  = "analysis"
	DeliverableKindDocument  = "document"
	DeliverableKindArtifact  = "artifact"
	DeliverableKindMilestone = "milestone"
)

const (
	DeliverableStatusDraft    = "draft"
	DeliverableStatusFinal    = "final"
	DeliverableStatusVerified = "verified"
	DeliverableStatusArchived = "archived"
)

// ValidDeliverableKind reports whether s is one of the allowed deliverable kinds.
func ValidDeliverableKind(s string) bool {
	switch s {
	case DeliverableKindReport,
		DeliverableKindCode,
		DeliverableKindDataset,
		DeliverableKindAnalysis,
		DeliverableKindDocument,
		DeliverableKindArtifact,
		DeliverableKindMilestone:
		return true
	default:
		return false
	}
}

// ValidDeliverableStatus reports whether s is one of the allowed deliverable statuses.
func ValidDeliverableStatus(s string) bool {
	switch s {
	case DeliverableStatusDraft,
		DeliverableStatusFinal,
		DeliverableStatusVerified,
		DeliverableStatusArchived:
		return true
	default:
		return false
	}
}

// Deliverable represents one persisted deliverable/artifact row produced by a task.
type Deliverable struct {
	ID              int64           `json:"id"`
	TaskID          int64           `json:"task_id"`
	TaskName        string          `json:"task_name,omitempty"`
	TaskDescription string          `json:"task_description,omitempty"`
	NodeID          *int64          `json:"node_id,omitempty"`
	IntentID        *int64          `json:"intent_id,omitempty"`
	Kind            string          `json:"kind"`
	Title           string          `json:"title"`
	Summary         string          `json:"summary"`
	ContentMD       string          `json:"content_md,omitempty"`
	ArtifactPath    string          `json:"artifact_path"`
	Status          string          `json:"status"`
	Worker          string          `json:"worker"`
	Metadata        json.RawMessage `json:"metadata"`
	CreatedAt       time.Time       `json:"created_at"`
	UpdatedAt       time.Time       `json:"updated_at"`
}

// CreateDeliverableInput holds fields for creating one task_deliverables row.
type CreateDeliverableInput struct {
	TaskID       int64
	NodeID       *int64
	IntentID     *int64
	Kind         string // "" defaults to DeliverableKindArtifact
	Title        string // required (trimmed, non-empty)
	Summary      string
	ContentMD    string
	ArtifactPath string
	Status       string // "" defaults to DeliverableStatusFinal
	Worker       string
	Metadata     json.RawMessage // nil/empty defaults to "{}" (sanitized with jsonbClean)
}

// UpdateDeliverablePatch updates only non-nil / non-empty fields on an existing deliverable.
type UpdateDeliverablePatch struct {
	Title        *string
	Summary      *string
	ContentMD    *string
	ArtifactPath *string
	Kind         *string
	Status       *string
	Metadata     json.RawMessage // non-empty replaces metadata (sanitized with jsonbClean)
}

// DeliverableFilter scopes ListDeliverables queries.
type DeliverableFilter struct {
	TaskID         int64  // 0 = all alive tasks
	Kind           string // "" = all kinds
	Status         string // "" = all statuses
	Query          string // optional case-insensitive substring on title/summary
	Limit          int    // <=0 defaults to 200; capped at 500
	Offset         int    // <0 clamped to 0
	IncludeContent bool   // false = leave ContentMD empty in list queries to keep payloads small
}

func normalizeDeliverableKind(raw, defaultKind string) (string, error) {
	s := strings.ToLower(strings.TrimSpace(raw))
	if s == "" {
		return defaultKind, nil
	}
	if !ValidDeliverableKind(s) {
		return "", fmt.Errorf("%w: unsupported kind %q", ErrDeliverableInvalid, raw)
	}
	return s, nil
}

func normalizeDeliverableStatus(raw, defaultStatus string) (string, error) {
	s := strings.ToLower(strings.TrimSpace(raw))
	if s == "" {
		return defaultStatus, nil
	}
	if !ValidDeliverableStatus(s) {
		return "", fmt.Errorf("%w: unsupported status %q", ErrDeliverableInvalid, raw)
	}
	return s, nil
}

func normalizeDeliverableMetadata(raw json.RawMessage) (json.RawMessage, error) {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 {
		return json.RawMessage(`{}`), nil
	}
	if !json.Valid(trimmed) {
		return nil, fmt.Errorf("%w: metadata must be valid JSON", ErrDeliverableInvalid)
	}
	cleaned := jsonbClean(trimmed)
	if !json.Valid(cleaned) {
		return nil, fmt.Errorf("%w: metadata must be valid JSON", ErrDeliverableInvalid)
	}
	return json.RawMessage(cleaned), nil
}

func positiveOptionalID(p *int64) *int64 {
	if p == nil || *p <= 0 {
		return nil
	}
	v := *p
	return &v
}

func escapeDeliverableLike(s string) string {
	s = strings.ReplaceAll(s, `\`, `\\`)
	s = strings.ReplaceAll(s, `%`, `\%`)
	s = strings.ReplaceAll(s, `_`, `\_`)
	return s
}

func scanDeliverable(row interface{ Scan(...any) error }) (*Deliverable, error) {
	var out Deliverable
	var nodeID, intentID sql.NullInt64
	var metaRaw []byte
	if err := row.Scan(
		&out.ID, &out.TaskID, &out.TaskName, &out.TaskDescription,
		&nodeID, &intentID, &out.Kind, &out.Title, &out.Summary,
		&out.ContentMD, &out.ArtifactPath, &out.Status, &out.Worker,
		&metaRaw, &out.CreatedAt, &out.UpdatedAt,
	); err != nil {
		return nil, err
	}
	if nodeID.Valid {
		v := nodeID.Int64
		out.NodeID = &v
	}
	if intentID.Valid {
		v := intentID.Int64
		out.IntentID = &v
	}
	if len(metaRaw) == 0 {
		out.Metadata = json.RawMessage(`{}`)
	} else {
		out.Metadata = json.RawMessage(append([]byte(nil), metaRaw...))
	}
	return &out, nil
}

// CreateDeliverable inserts one deliverable row and returns the persisted record.
func (d *DB) CreateDeliverable(ctx context.Context, in CreateDeliverableInput) (*Deliverable, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if in.TaskID <= 0 {
		return nil, fmt.Errorf("%w: task_id must be positive", ErrDeliverableInvalid)
	}
	title := strings.TrimSpace(utf8Clean(in.Title))
	if title == "" {
		return nil, fmt.Errorf("%w: title is required", ErrDeliverableInvalid)
	}
	kind, err := normalizeDeliverableKind(in.Kind, DeliverableKindArtifact)
	if err != nil {
		return nil, err
	}
	status, err := normalizeDeliverableStatus(in.Status, DeliverableStatusFinal)
	if err != nil {
		return nil, err
	}
	meta, err := normalizeDeliverableMetadata(in.Metadata)
	if err != nil {
		return nil, err
	}
	summary := utf8Clean(in.Summary)
	contentMD := utf8Clean(in.ContentMD)
	artifactPath := strings.TrimSpace(utf8Clean(in.ArtifactPath))
	worker := strings.TrimSpace(utf8Clean(in.Worker))
	nodeID := positiveOptionalID(in.NodeID)
	intentID := positiveOptionalID(in.IntentID)

	out, err := scanDeliverable(d.QueryRowContext(ctx, `
WITH ins AS (
    INSERT INTO task_deliverables(
        task_id, node_id, intent_id, kind, title, summary,
        content_md, artifact_path, status, worker, metadata
    )
    VALUES ($1,$2,$3,$4,$5,$6,$7,$8,$9,$10,$11::jsonb)
    RETURNING id, task_id, node_id, intent_id, kind, title, summary,
              content_md, artifact_path, status, worker, metadata, created_at, updated_at
)
SELECT ins.id, ins.task_id, COALESCE(t.name,''), COALESCE(t.description,''),
       ins.node_id, ins.intent_id, ins.kind, ins.title, ins.summary,
       ins.content_md, ins.artifact_path, ins.status, ins.worker,
       ins.metadata, ins.created_at, ins.updated_at
FROM ins
LEFT JOIN tasks t ON t.id = ins.task_id`,
		in.TaskID, nodeID, intentID, kind, title, summary,
		contentMD, artifactPath, status, worker, string(meta),
	))
	if err != nil {
		return nil, err
	}
	return out, nil
}

func buildDeliverableWhere(filter DeliverableFilter) (string, []any, error) {
	var kind string
	if strings.TrimSpace(filter.Kind) != "" {
		var err error
		kind, err = normalizeDeliverableKind(filter.Kind, "")
		if err != nil {
			return "", nil, err
		}
	}
	var status string
	if strings.TrimSpace(filter.Status) != "" {
		var err error
		status, err = normalizeDeliverableStatus(filter.Status, "")
		if err != nil {
			return "", nil, err
		}
	}
	conds := []string{`t.deleted_at IS NULL`}
	args := make([]any, 0, 6)
	nextArg := func(v any) string {
		args = append(args, v)
		return fmt.Sprintf("$%d", len(args))
	}
	if filter.TaskID > 0 {
		conds = append(conds, `d.task_id = `+nextArg(filter.TaskID))
	}
	if kind != "" {
		conds = append(conds, `d.kind = `+nextArg(kind))
	}
	if status != "" {
		conds = append(conds, `d.status = `+nextArg(status))
	}
	if q := strings.TrimSpace(utf8Clean(filter.Query)); q != "" {
		p := nextArg(`%` + escapeDeliverableLike(q) + `%`)
		conds = append(conds, `(d.title ILIKE `+p+` ESCAPE '\' OR d.summary ILIKE `+p+` ESCAPE '\')`)
	}
	return strings.Join(conds, ` AND `), args, nil
}

// ListDeliverables returns deliverables matching filter ordered newest-first.
func (d *DB) ListDeliverables(ctx context.Context, filter DeliverableFilter) ([]*Deliverable, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	where, args, err := buildDeliverableWhere(filter)
	if err != nil {
		return nil, err
	}
	limit := filter.Limit
	if limit <= 0 {
		limit = 200
	} else if limit > 500 {
		limit = 500
	}
	offset := filter.Offset
	if offset < 0 {
		offset = 0
	}
	contentExpr := `''`
	if filter.IncludeContent {
		contentExpr = `d.content_md`
	}

	args = append(args, limit, offset)
	limitP := fmt.Sprintf("$%d", len(args)-1)
	offsetP := fmt.Sprintf("$%d", len(args))

	query := `
SELECT d.id, d.task_id, COALESCE(t.name,''), COALESCE(t.description,''),
       d.node_id, d.intent_id, d.kind, d.title, d.summary,
       ` + contentExpr + `, d.artifact_path, d.status, d.worker,
       d.metadata, d.created_at, d.updated_at
FROM task_deliverables d
JOIN tasks t ON t.id = d.task_id
WHERE ` + where + `
ORDER BY d.created_at DESC, d.id DESC
LIMIT ` + limitP + ` OFFSET ` + offsetP

	rows, err := d.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []*Deliverable{}
	for rows.Next() {
		item, err := scanDeliverable(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, item)
	}
	return out, rows.Err()
}

// CountDeliverables returns the total number of deliverables matching filter
// (ignoring Limit/Offset), useful for cross-task pagination metadata.
func (d *DB) CountDeliverables(ctx context.Context, filter DeliverableFilter) (int, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	where, args, err := buildDeliverableWhere(filter)
	if err != nil {
		return 0, err
	}
	var total int
	err = d.QueryRowContext(ctx, `
SELECT count(*)
FROM task_deliverables d
JOIN tasks t ON t.id = d.task_id
WHERE `+where, args...).Scan(&total)
	return total, err
}

// GetDeliverable fetches one deliverable (with full ContentMD) by id.
func (d *DB) GetDeliverable(ctx context.Context, id int64) (*Deliverable, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if id <= 0 {
		return nil, ErrDeliverableNotFound
	}
	out, err := scanDeliverable(d.QueryRowContext(ctx, `
SELECT d.id, d.task_id, COALESCE(t.name,''), COALESCE(t.description,''),
       d.node_id, d.intent_id, d.kind, d.title, d.summary,
       d.content_md, d.artifact_path, d.status, d.worker,
       d.metadata, d.created_at, d.updated_at
FROM task_deliverables d
JOIN tasks t ON t.id = d.task_id AND t.deleted_at IS NULL
WHERE d.id = $1`, id))
	if errors.Is(err, sql.ErrNoRows) {
		return nil, ErrDeliverableNotFound
	}
	if err != nil {
		return nil, err
	}
	return out, nil
}

// UpdateDeliverable applies a partial update to one deliverable and returns the updated row.
func (d *DB) UpdateDeliverable(ctx context.Context, id int64, patch UpdateDeliverablePatch) (*Deliverable, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if id <= 0 {
		return nil, ErrDeliverableNotFound
	}
	hasMeta := len(bytes.TrimSpace(patch.Metadata)) > 0
	if patch.Title == nil && patch.Summary == nil && patch.ContentMD == nil &&
		patch.ArtifactPath == nil && patch.Kind == nil && patch.Status == nil && !hasMeta {
		return nil, fmt.Errorf("%w: no fields supplied", ErrDeliverableInvalid)
	}

	sets := make([]string, 0, 7)
	args := []any{id}
	nextArg := func(v any) string {
		args = append(args, v)
		return fmt.Sprintf("$%d", len(args))
	}

	if patch.Title != nil {
		title := strings.TrimSpace(utf8Clean(*patch.Title))
		if title == "" {
			return nil, fmt.Errorf("%w: title is required", ErrDeliverableInvalid)
		}
		sets = append(sets, `title = `+nextArg(title))
	}
	if patch.Summary != nil {
		sets = append(sets, `summary = `+nextArg(utf8Clean(*patch.Summary)))
	}
	if patch.ContentMD != nil {
		sets = append(sets, `content_md = `+nextArg(utf8Clean(*patch.ContentMD)))
	}
	if patch.ArtifactPath != nil {
		sets = append(sets, `artifact_path = `+nextArg(strings.TrimSpace(utf8Clean(*patch.ArtifactPath))))
	}
	if patch.Kind != nil {
		kind, err := normalizeDeliverableKind(*patch.Kind, "")
		if err != nil || kind == "" {
			return nil, fmt.Errorf("%w: unsupported kind %q", ErrDeliverableInvalid, *patch.Kind)
		}
		sets = append(sets, `kind = `+nextArg(kind))
	}
	if patch.Status != nil {
		status, err := normalizeDeliverableStatus(*patch.Status, "")
		if err != nil || status == "" {
			return nil, fmt.Errorf("%w: unsupported status %q", ErrDeliverableInvalid, *patch.Status)
		}
		sets = append(sets, `status = `+nextArg(status))
	}
	if hasMeta {
		meta, err := normalizeDeliverableMetadata(patch.Metadata)
		if err != nil {
			return nil, err
		}
		sets = append(sets, `metadata = `+nextArg(string(meta))+`::jsonb`)
	}

	query := `
UPDATE task_deliverables d
SET ` + strings.Join(sets, `, `) + `
FROM tasks t
WHERE d.id = $1 AND t.id = d.task_id AND t.deleted_at IS NULL
RETURNING d.id, d.task_id, COALESCE(t.name,''), COALESCE(t.description,''),
          d.node_id, d.intent_id, d.kind, d.title, d.summary,
          d.content_md, d.artifact_path, d.status, d.worker,
          d.metadata, d.created_at, d.updated_at`

	out, err := scanDeliverable(d.QueryRowContext(ctx, query, args...))
	if errors.Is(err, sql.ErrNoRows) {
		return nil, ErrDeliverableNotFound
	}
	if err != nil {
		return nil, err
	}
	return out, nil
}

// DeleteDeliverable removes one deliverable by id.
func (d *DB) DeleteDeliverable(ctx context.Context, id int64) error {
	if ctx == nil {
		ctx = context.Background()
	}
	if id <= 0 {
		return ErrDeliverableNotFound
	}
	res, err := d.ExecContext(ctx, `DELETE FROM task_deliverables WHERE id = $1`, id)
	if err != nil {
		return err
	}
	n, err := res.RowsAffected()
	if err != nil {
		return err
	}
	if n == 0 {
		return ErrDeliverableNotFound
	}
	return nil
}

// CountDeliverablesByTask returns the number of deliverables for one alive task.
func (d *DB) CountDeliverablesByTask(ctx context.Context, taskID int64) (int, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if taskID <= 0 {
		return 0, nil
	}
	var count int
	err := d.QueryRowContext(ctx, `
SELECT count(*)
FROM task_deliverables d
JOIN tasks t ON t.id = d.task_id AND t.deleted_at IS NULL
WHERE d.task_id = $1`, taskID).Scan(&count)
	return count, err
}

// CountDeliverablesAll returns per-task deliverable counts across all alive tasks.
func (d *DB) CountDeliverablesAll(ctx context.Context) (map[int64]int, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	rows, err := d.QueryContext(ctx, `
SELECT d.task_id, count(*)
FROM task_deliverables d
JOIN tasks t ON t.id = d.task_id AND t.deleted_at IS NULL
GROUP BY d.task_id`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := map[int64]int{}
	for rows.Next() {
		var taskID int64
		var count int
		if err := rows.Scan(&taskID, &count); err != nil {
			return nil, err
		}
		out[taskID] = count
	}
	return out, rows.Err()
}
