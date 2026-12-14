package db

import (
	"database/sql"
	"errors"
	"time"
)

// ErrAssetInterceptRuleNotFound 表示目标规则不存在（含并发删除、id 写错）。
//
// 以前这三处（更新/删除/启停）都返回 fmt.Errorf 裸字符串：update 走 QueryRow
// 拿到 pgx.ErrNoRows，delete/toggle 拿到 RowsAffected()==0。调用方只能把错误文本
// 当字符串看，于是「规则不存在」和「数据库故障」被一起映射成 500 —— 一个本该 404
// 的请求被报成服务端故障，前端也拿不到可判定的语义。sentinel 让调用方用 errors.Is
// 分开这两类，与 ErrNotificationChannelNotFound / ErrLLMProfileNotFound 一致。
var ErrAssetInterceptRuleNotFound = errors.New("资产拦截规则不存在")

// AssetInterceptRule is one row of asset_intercept_rules — a global asset
// blocklist entry. Unlike intercept_rules (which matches tool name / input),
// these match the *target asset*: an exact/fuzzy domain·ip·url, or a CIDR range.
// This layer only stores rules; the matching/enforcement logic lives elsewhere.
type AssetInterceptRule struct {
	ID        int64     `json:"id"`
	Enabled   bool      `json:"enabled"`
	Kind      string    `json:"kind"` // exact_domain|exact_ip|exact_url|fuzzy_domain|fuzzy_ip|fuzzy_url|cidr
	Pattern   string    `json:"pattern"`
	Note      string    `json:"note"`
	Builtin   bool      `json:"builtin"`
	// Action 仅用于任务级规则：'block'=拦截 'allow'=允许(白名单)。
	// 全局规则(asset_intercept_rules)不带此列，恒为空，视为拦截。
	Action    string    `json:"action,omitempty"`
	CreatedAt time.Time `json:"created_at"`
	UpdatedAt time.Time `json:"updated_at"`
}

const assetInterceptRuleCols = `id, enabled, kind, pattern, note, builtin, created_at, updated_at`

func scanAssetInterceptRule(row interface{ Scan(...any) error }) (AssetInterceptRule, error) {
	var r AssetInterceptRule
	err := row.Scan(&r.ID, &r.Enabled, &r.Kind, &r.Pattern, &r.Note, &r.Builtin, &r.CreatedAt, &r.UpdatedAt)
	return r, err
}

// ListAssetInterceptRules returns all rules, built-ins first then newest first.
func (d *DB) ListAssetInterceptRules() ([]AssetInterceptRule, error) {
	rows, err := d.Query(`SELECT ` + assetInterceptRuleCols + ` FROM asset_intercept_rules ORDER BY builtin DESC, id DESC`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []AssetInterceptRule
	for rows.Next() {
		r, err := scanAssetInterceptRule(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, r)
	}
	return out, rows.Err()
}

// CreateAssetInterceptRule inserts a new user rule (builtin is always false here).
func (d *DB) CreateAssetInterceptRule(kind, pattern, note string, enabled bool) (AssetInterceptRule, error) {
	row := d.QueryRow(`
INSERT INTO asset_intercept_rules(enabled, kind, pattern, note, builtin)
VALUES ($1, $2, $3, $4, false)
RETURNING `+assetInterceptRuleCols,
		enabled, kind, pattern, note)
	return scanAssetInterceptRule(row)
}

// UpdateAssetInterceptRule replaces the editable fields of an existing rule.
// A missing id reports ErrAssetInterceptRuleNotFound (the UPDATE...RETURNING yields
// pgx.ErrNoRows) so the handler can answer 404 instead of 500 "no rows in result set".
func (d *DB) UpdateAssetInterceptRule(id int64, kind, pattern, note string, enabled bool) (AssetInterceptRule, error) {
	row := d.QueryRow(`
UPDATE asset_intercept_rules
   SET enabled=$2, kind=$3, pattern=$4, note=$5
WHERE id=$1
RETURNING `+assetInterceptRuleCols,
		id, enabled, kind, pattern, note)
	r, err := scanAssetInterceptRule(row)
	if errors.Is(err, sql.ErrNoRows) {
		return AssetInterceptRule{}, ErrAssetInterceptRuleNotFound
	}
	return r, err
}

// DeleteAssetInterceptRule removes a rule (built-in rules are deletable too).
// Deleting a nonexistent id is reported as an error rather than a silent success:
// the handler answers {"deleted": id} either way, so the UI would show a rule as
// gone while nothing was removed (stale row reappears on the next refresh).
func (d *DB) DeleteAssetInterceptRule(id int64) error {
	res, err := d.Exec(`DELETE FROM asset_intercept_rules WHERE id=$1`, id)
	if err != nil {
		return err
	}
	n, err := res.RowsAffected()
	if err != nil {
		return err
	}
	if n == 0 {
		return ErrAssetInterceptRuleNotFound
	}
	return nil
}

// ToggleAssetInterceptRule flips the enabled state of a rule. As above, an
// unmatched id must not be reported as {"ok":true,"enabled":…} — the caller would
// display a state the server never persisted.
func (d *DB) ToggleAssetInterceptRule(id int64, enabled bool) error {
	res, err := d.Exec(`UPDATE asset_intercept_rules SET enabled=$2 WHERE id=$1`, id, enabled)
	if err != nil {
		return err
	}
	n, err := res.RowsAffected()
	if err != nil {
		return err
	}
	if n == 0 {
		return ErrAssetInterceptRuleNotFound
	}
	return nil
}
