package db

import (
	"errors"
	"fmt"
	"strings"
	"time"
	"unicode/utf8"
)

// MaxConstraintTextRunes bounds one constraint's text.
//
// A constraint is injected verbatim into the planner/worker system prompt on every
// round, so its length is a prompt-budget lever, not just a DB column width. There
// was no cap at all: a human via the UI, or the model itself via set_constraints,
// could store a multi-megabyte "constraint" that every subsequent round had to carry
// — and (because an over-long value also blows up the block that is supposed to
// constrain behaviour) silently degrade the very guard rail it was meant to be.
// The limit matches MaxTaskTemplateTextRunes so one text field behaves like another.
const MaxConstraintTextRunes = 16000

// ValidateConstraintText trims text and rejects empty/oversized values. Both write
// paths (human UI, agent tool) go through here so the two cannot disagree.
func ValidateConstraintText(text string) (string, error) {
	text = strings.TrimSpace(text)
	if text == "" {
		return "", fmt.Errorf("约束内容不能为空")
	}
	if utf8.RuneCountInString(text) > MaxConstraintTextRunes {
		return "", fmt.Errorf("约束内容最多 %d 个字符（当前 %d）", MaxConstraintTextRunes, utf8.RuneCountInString(text))
	}
	return text, nil
}

// Constraint is one operator-authored operation constraint for a task: kind=allow
// (permitted operations) or kind=deny (forbidden operations), free-text. Stored in
// task_constraints, keyed by exploration_id (cascades with the exploration).
type Constraint struct {
	ID        int64     `json:"id"`
	Kind      string    `json:"kind"` // allow | deny
	Text      string    `json:"text"`
	Origin    string    `json:"origin,omitempty"` // goals | human | system
	CreatedAt time.Time `json:"created_at"`
}

// ListConstraints returns this exploration's constraints, allow before deny, oldest
// first within each group (stable render order for the prompt block + UI).
func (s *ExplorationStore) ListConstraints() ([]Constraint, error) {
	rows, err := s.db.Query(`
SELECT id, kind, text, COALESCE(origin,''), created_at
FROM task_constraints WHERE exploration_id=$1
ORDER BY (kind='deny'), id`, s.expID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []Constraint
	for rows.Next() {
		var c Constraint
		if err := rows.Scan(&c.ID, &c.Kind, &c.Text, &c.Origin, &c.CreatedAt); err != nil {
			return nil, err
		}
		out = append(out, c)
	}
	return out, rows.Err()
}

// AddConstraint inserts one constraint (kind must be allow|deny) and returns its id.
func (s *ExplorationStore) AddConstraint(kind, text, origin string) (int64, error) {
	if kind != "allow" && kind != "deny" {
		return 0, fmt.Errorf("kind 必须是 allow 或 deny")
	}
	if origin == "" {
		origin = "system"
	}
	// 内容校验放在 db 层，而不是只放在某一个调用方：UI 与 agent 工具是两条独立
	// 写入口，只有在这里校验才能保证两者口径一致（此前两条入口都没有长度上限）。
	text, err := ValidateConstraintText(text)
	if err != nil {
		return 0, err
	}
	var id int64
	err = s.db.QueryRow(`
INSERT INTO task_constraints(exploration_id, kind, text, origin)
VALUES ($1, $2, $3, $4) RETURNING id`, s.expID, kind, text, origin).Scan(&id)
	return id, err
}

// ErrConstraintNotFound 表示目标约束不存在（id 写错、不属于本任务、或已被删）。
//
// Update/Delete 以前用 fmt.Errorf("约束不存在") 表示这一情形：调用方只能拿错误文本
// 做字符串比较，于是「约束不存在」和「数据库故障」在 handler 里被统一映射为 500 —
// 一个本该 404 的请求报成服务端故障，前端也拿不到可判定语义。sentinel 让调用方用
// errors.Is 分开这两类。
var ErrConstraintNotFound = errors.New("约束不存在")

// UpdateConstraint rewrites a constraint's kind + text; scoped to this exploration.
// Returns ErrConstraintNotFound if no such constraint exists.
func (s *ExplorationStore) UpdateConstraint(id int64, kind, text string) error {
	if kind != "allow" && kind != "deny" {
		return fmt.Errorf("kind 必须是 allow 或 deny")
	}
	// Same content check as AddConstraint: an update must not be able to smuggle in
	// what an insert rejects (the UI edit path goes through here, not through Add).
	text, err := ValidateConstraintText(text)
	if err != nil {
		return err
	}
	res, err := s.db.Exec(`
UPDATE task_constraints SET kind=$1, text=$2, updated_at=now()
WHERE id=$3 AND exploration_id=$4`, kind, text, id, s.expID)
	if err != nil {
		return err
	}
	// Report a driver-level RowsAffected failure as itself: collapsing it into
	// n==0 makes a connection/driver fault look like "约束不存在" and hides the
	// real cause from the caller (the update handler turns it into a 404/500).
	n, err := res.RowsAffected()
	if err != nil {
		return err
	}
	if n == 0 {
		return ErrConstraintNotFound
	}
	return nil
}

// DeleteConstraint removes a constraint; scoped to this exploration. Returns
// ErrConstraintNotFound if no such constraint exists.
func (s *ExplorationStore) DeleteConstraint(id int64) error {
	res, err := s.db.Exec(`DELETE FROM task_constraints WHERE id=$1 AND exploration_id=$2`, id, s.expID)
	if err != nil {
		return err
	}
	// Same reason as UpdateConstraint: don't turn a driver error into "不存在".
	n, err := res.RowsAffected()
	if err != nil {
		return err
	}
	if n == 0 {
		return ErrConstraintNotFound
	}
	return nil
}
