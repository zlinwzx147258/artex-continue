package db

import (
	"database/sql"
	"errors"
	"fmt"
	"net"
	"strings"
	"unicode/utf8"
)

const (
	MaxTaskAssetMutationCount = 100
	MaxTaskAssetSummaryRunes  = 500
	defaultTaskAssetSource    = "system"
	manualTaskScopeSummary    = "用户在测试资产页手工新增"
)

var (
	ErrTaskAssetInvalid       = errors.New("invalid task asset association")
	ErrTaskAssetTaskNotFound  = errors.New("task not found")
	ErrTaskAssetAssetNotFound = errors.New("asset not found")
	// ErrAssetGateUnavailable 表示「闸门规则读不到」，即服务端故障（DB 抖动/超时/
	// 权限错误），【不是】用户输入非法。OCR/R29：它此前被包成 ErrTaskAssetInvalid，
	// 于是 HTTP 层回 400，前端提示「输入有误」、运维以为是用错了参数——真实的 DB
	// 故障被掩盖，且调用方无法区分「我输入非法」与「服务器暂时读不到规则」。
	// 语义仍是 fail-closed：调用方必须拒绝本次写入，只是状态码应为 5xx。
	ErrAssetGateUnavailable = errors.New("asset gate rules unavailable")
)

// TaskAssetMutation summarizes one attach request. Attached counts newly added
// associations; Existing counts requested assets that were already on the task.
type TaskAssetMutation struct {
	Requested int `json:"requested"`
	Attached  int `json:"attached"`
	Existing  int `json:"existing"`
}

// TaskAssetScopeMutation summarizes one free-form scope registration. Domain
// and IP entries create or reuse global assets; every entry also becomes an
// idempotent task_scope row.
type TaskAssetScopeMutation struct {
	Requested      int `json:"requested"`
	AssetsLinked   int `json:"assets_linked"`
	AssetsExisting int `json:"assets_existing"`
	ScopesAdded    int `json:"scopes_added"`
	ScopesExisting int `json:"scopes_existing"`
}

// IntentAsset describes an asset explicitly anchored to a worker intent.
type IntentAsset struct {
	IntentID      int64  `json:"intent_id"`
	AssetID       int64  `json:"asset_id"`
	Type          string `json:"type"`
	Label         string `json:"label"`
	Source        string `json:"source"`
	SourceSummary string `json:"source_summary"`
	SourceNodeID  *int64 `json:"source_node_id,omitempty"`
	SourceTaskID  int64  `json:"source_task_id"`
	Inherited     bool   `json:"inherited"`
}

func normalizeTaskAssetIDs(ids []int64) ([]int64, error) {
	if len(ids) == 0 {
		return nil, fmt.Errorf("%w: asset_ids is required", ErrTaskAssetInvalid)
	}
	seen := make(map[int64]struct{}, len(ids))
	normalized := make([]int64, 0, len(ids))
	for _, id := range ids {
		if id <= 0 {
			return nil, fmt.Errorf("%w: asset id must be positive", ErrTaskAssetInvalid)
		}
		if _, ok := seen[id]; ok {
			continue
		}
		seen[id] = struct{}{}
		normalized = append(normalized, id)
		if len(normalized) > MaxTaskAssetMutationCount {
			return nil, fmt.Errorf("%w: at most %d assets per request", ErrTaskAssetInvalid, MaxTaskAssetMutationCount)
		}
	}
	return normalized, nil
}

func normalizeTaskAssetSource(source, summary string) (string, string, error) {
	source = strings.TrimSpace(strings.ToLower(source))
	if source == "" {
		source = defaultTaskAssetSource
	}
	summary = strings.TrimSpace(summary)
	if utf8.RuneCountInString(summary) > MaxTaskAssetSummaryRunes {
		return "", "", fmt.Errorf("%w: source summary exceeds %d characters", ErrTaskAssetInvalid, MaxTaskAssetSummaryRunes)
	}
	return source, summary, nil
}

// SetTaskAssetSource improves the generic trigger-created provenance for one
// existing task association. It never creates or deletes an asset.
func (s *AssetStore) SetTaskAssetSource(taskID, assetID int64, source, summary string, sourceNodeID *int64) error {
	if taskID <= 0 || assetID <= 0 {
		return fmt.Errorf("%w: task and asset ids must be positive", ErrTaskAssetInvalid)
	}
	source, summary, err := normalizeTaskAssetSource(source, summary)
	if err != nil {
		return err
	}
	query := `
INSERT INTO task_asset_links(task_id, asset_id, source, source_summary, source_node_id)
SELECT task.id, asset.id, $3, $4, $5
FROM tasks task
JOIN assets asset ON asset.id=$2 AND task.id=ANY(asset.task_ids)
WHERE task.id=$1 AND task.deleted_at IS NULL
ON CONFLICT (task_id, asset_id) DO UPDATE
SET source=EXCLUDED.source,
    source_summary=EXCLUDED.source_summary,
    source_node_id=COALESCE(EXCLUDED.source_node_id, task_asset_links.source_node_id)`
	var result sql.Result
	if s.tx != nil {
		result, err = s.tx.Exec(query, taskID, assetID, source, summary, sourceNodeID)
	} else {
		result, err = s.db.Exec(query, taskID, assetID, source, summary, sourceNodeID)
	}
	if err != nil {
		return err
	}
	rows, err := result.RowsAffected()
	if err != nil {
		return err
	}
	if rows == 0 {
		return fmt.Errorf("%w: task or asset association does not exist", ErrTaskAssetInvalid)
	}
	return nil
}

// scopeGateInputFor 把一个已解析的范围规则映射成闸门输入项。
//
// 为什么用 ParsedScope 而不是原始 ScopeInput：ParseScopeInput 会把输入归一化
// （domain→根域、ip→/32 的规范 net、URL→host 等），拿归一化后的值判定才能覆盖
// 「整数/八进制/十六进制写法 host」这类变体，与写入时真正落库的目标一致。
//   - domain: 域名进 Domain。注意这里【不】把域名归类成 IP：若该值其实是 IP 字面量
//     （kind=domain 传 127.0.0.1、或 ParseScopeLine 把变体 host 归成 domain），
//     AssetGateCandidates 的 host 拆解会把它归到 IP 候选参与 cidr/exact_ip 判定，
//     语义与「URL host 归一化」完全同源，不在这里做第二套解释；
//   - ip/cidr: 必须把规范 CIDR（如 198.51.100.7/32、198.18.7.0/24）拆成【地址】再进
//     IP 候选。CIDR 不是 Domain/IP/URL 三种候选形态中的任何一种，而判定侧的
//     cidr/exact_ip 规则都走 net.ParseIP(candidate) —— 直接把 "198.51.100.7/32"
//     当候选串会让 ParseIP 返回 nil，网段级拦截（任务白名单只允许某个 /24 时越界
//     CIDR 必须被拒、任务 block 的 cidr 规则必须命中）全部落空。原始 CIDR 文本同时
//     放进 ServiceIP，让 fuzzy_ip 这类子串规则仍能看到用户实际输入的写法；
//   - icp/keyword/company: 不是网络目标，不参与闸门判定（返回零值输入项）。
func scopeGateInputFor(p ParsedScope) AssetGateInput {
	switch p.Kind {
	case "domain":
		return AssetGateInput{Domain: p.Domain}
	case "ip", "cidr":
		addr := ""
		if ip, _, err := net.ParseCIDR(p.Net); err == nil {
			// ParseCIDR 返回的是输入里写的那个地址（保留主机位），/32 时即单 IP 本身。
			addr = ip.String()
		}
		if addr == "" {
			addr = p.Net
		}
		return AssetGateInput{IP: addr, ServiceIP: p.Net}
	}
	return AssetGateInput{}
}

// RegisterTaskAssetScopes accepts the same structured scope rules as enterprise
// assets. The entire request is atomic: invalid input or any storage failure
// leaves both global assets and task scope unchanged. Assets rejected by the
// asset gate (global blocklist ∪ task block rules, or outside the task's allow
// rules) additionally abort the whole request before any write.
func (s *AssetStore) RegisterTaskAssetScopes(taskID int64, inputs []ScopeInput) (TaskAssetScopeMutation, error) {
	mutation := TaskAssetScopeMutation{Requested: len(inputs)}
	if taskID <= 0 {
		return mutation, fmt.Errorf("%w: task id must be positive", ErrTaskAssetInvalid)
	}
	if len(inputs) == 0 {
		return mutation, fmt.Errorf("%w: scope is required", ErrTaskAssetInvalid)
	}
	if err := ValidateCompanyScopeInputBounds(inputs); err != nil {
		return mutation, fmt.Errorf("%w: %v", ErrTaskAssetInvalid, err)
	}
	parsed := make([]ParsedScope, 0, len(inputs))
	for index, input := range inputs {
		rule, err := ParseScopeInput(input)
		if err != nil {
			return mutation, fmt.Errorf("%w: 第 %d 条范围无效: %v", ErrTaskAssetInvalid, index+1, err)
		}
		parsed = append(parsed, rule)
	}
	if err := validateParsedScopeBounds(parsed); err != nil {
		return mutation, fmt.Errorf("%w: %v", ErrTaskAssetInvalid, err)
	}
	// 规则读取不依赖事务，所以在真实事务开始前就判定完并直接返回 —— 写入前的
	// 闸门拒绝就像一次参数校验失败，不会被误记成「存储失败」。
	blockRules, allowRules, err := s.AssetGateRules(taskID)
	if err != nil {
		// OCR/R29：规则读不到是【服务端故障】，用 ErrAssetGateUnavailable 而不是
		// ErrTaskAssetInvalid（后者会让 HTTP 层回 400，把 DB 故障伪装成用户输入
		// 非法）。fail-closed 语义不变：仍然一条都不写。
		return mutation, fmt.Errorf("%w: [资产闸门] 加载资产拦截规则失败，为安全起见未写入任何范围: %v", ErrAssetGateUnavailable, err)
	}
	// 整批判定：任一条被拒 → 整批不写（与 POST /api/assets 一致）。
	// 规则集为空（无拦截规则、白名单也未启用）时跳过求值，避免无谓开销。
	if len(blockRules) > 0 || hasEnabledRule(allowRules) {
		parsedScopeInputs := make([]AssetGateInput, 0, len(parsed))
		for _, p := range parsed {
			parsedScopeInputs = append(parsedScopeInputs, scopeGateInputFor(p))
		}
		if d, index := EvaluateAssetGateInputs(blockRules, allowRules, parsedScopeInputs); !d.Allowed {
			label := parsed[index].Raw
			if label == "" && index < len(inputs) {
				label = inputs[index].Value
			}
			return mutation, fmt.Errorf("%w: 第 %d 条范围 %q %s，已拒绝写入", ErrTaskAssetInvalid, index+1, label, d.Reason)
		}
	}

	tx, err := s.db.Begin()
	if err != nil {
		return mutation, err
	}
	defer tx.Rollback() //nolint:errcheck
	if err := lockCompanyScopeMutation(tx); err != nil {
		return mutation, err
	}
	var taskExists bool
	if err := tx.QueryRow(`SELECT EXISTS(SELECT 1 FROM tasks WHERE id=$1 AND deleted_at IS NULL)`, taskID).Scan(&taskExists); err != nil {
		return mutation, err
	}
	if !taskExists {
		return mutation, ErrTaskAssetTaskNotFound
	}

	scoped := &AssetStore{db: s.db, company: s.company, tx: tx}
	for _, rule := range parsed {
		taskScope := TaskScope{
			TaskID: taskID,
			Source: "manual",
			Reason: manualTaskScopeSummary,
		}
		var assetID int64
		switch rule.Kind {
		case "domain":
			taskScope.Kind = "root_domain"
			taskScope.Domain = rule.Domain
			// Normalize exactly like UpsertRootDomain does before comparing: the
			// probe below is only trustworthy if it looks up the same key the
			// upsert will use.
			domainKey := DomainKey(rule.Domain)
			var alreadyLinked bool
			// Every failure here must propagate. This loop shares the caller's
			// transaction (scoped above), and PostgreSQL puts a transaction into
			// the aborted state on the first failed statement — every later
			// statement then fails too. Treating "asset not found" as
			// alreadyLinked left the counter claiming an existing link while the
			// real reason (already aborted, or a domain-less row) was never
			// surfaced; the caller then commits and the whole mutation silently
			// rolls back.
			if err := tx.QueryRow(`
SELECT COALESCE((SELECT id FROM assets WHERE type='root_domain' AND domain=$1),0),
       EXISTS(SELECT 1 FROM assets WHERE type='root_domain' AND domain=$1 AND $2=ANY(task_ids))`,
				domainKey, taskID).Scan(&assetID, &alreadyLinked); err != nil {
				return mutation, err
			}
			linkedID, err := scoped.UpsertRootDomain(UpsertRootDomainReq{Domain: rule.Domain, TaskID: taskID})
			if err != nil {
				return mutation, err
			}
			// The probe and the upsert must resolve to the same asset row: a
			// mismatch means the row was rewritten underneath us (retyped or
			// re-domained), so the alreadyLinked answer belongs to a different
			// asset and the counters would be wrong.
			if assetID != 0 && assetID != linkedID {
				return mutation, fmt.Errorf("%w: root domain %q changed identity during registration", ErrTaskAssetInvalid, rule.Domain)
			}
			// assetID drives the SetTaskAssetSource call after the switch (and the
			// task_scope row's asset anchor), so it must carry the row the upsert
			// actually wrote — including the id it just created.
			assetID = linkedID
			if alreadyLinked {
				mutation.AssetsExisting++
			} else {
				mutation.AssetsLinked++
			}
		case "ip":
			taskScope.Kind = "ip"
			taskScope.Net = rule.Net
			ip, _, parseErr := net.ParseCIDR(rule.Net)
			if parseErr != nil {
				return mutation, fmt.Errorf("%w: 无效 IP: %s", ErrTaskAssetInvalid, rule.Raw)
			}
			ipValue := ip.String()
			var alreadyLinked bool
			// Same shape as the domain case above, and the same reasoning: a
			// missing row is a normal answer here (the upsert then creates it),
			// so folding it into alreadyLinked would report a link that does not
			// exist yet. COALESCE keeps the "no row" case as id 0, which is what
			// the SetTaskAssetSource guard below expects.
			if err := tx.QueryRow(`
SELECT COALESCE((SELECT id FROM assets WHERE type='ip' AND ip=$1),0),
       EXISTS(SELECT 1 FROM assets WHERE type='ip' AND ip=$1 AND $2=ANY(task_ids))`,
				ipValue, taskID).Scan(&assetID, &alreadyLinked); err != nil {
				return mutation, err
			}
			linkedID, err := scoped.UpsertIP(UpsertIPReq{IP: ipValue, TaskID: taskID})
			if err != nil {
				return mutation, err
			}
			if assetID != 0 && assetID != linkedID {
				return mutation, fmt.Errorf("%w: IP %q changed identity during registration", ErrTaskAssetInvalid, ipValue)
			}
			// See the domain case: assetID is read after the switch.
			assetID = linkedID
			if alreadyLinked {
				mutation.AssetsExisting++
			} else {
				mutation.AssetsLinked++
			}
		case "cidr":
			taskScope.Kind = "cidr"
			taskScope.Net = rule.Net
		case "icp", "keyword":
			taskScope.Kind = rule.Kind
			taskScope.Value = rule.Value
		default:
			return mutation, fmt.Errorf("%w: unsupported scope kind %q", ErrTaskAssetInvalid, rule.Kind)
		}

		if assetID > 0 {
			if err := scoped.SetTaskAssetSource(taskID, assetID, "manual", manualTaskScopeSummary, nil); err != nil {
				return mutation, err
			}
		}
		inserted, err := scoped.upsertTaskScopeResult(taskScope)
		if err != nil {
			return mutation, err
		}
		if inserted {
			mutation.ScopesAdded++
		} else {
			mutation.ScopesExisting++
		}
	}
	if err := tx.Commit(); err != nil {
		return mutation, err
	}
	return mutation, nil
}

// AttachAssetsToTask associates existing global assets with one live task and
// records an operator-authored source summary. Global asset rows are retained.
func (s *AssetStore) AttachAssetsToTask(taskID int64, assetIDs []int64, sourceSummary string) (TaskAssetMutation, error) {
	var mutation TaskAssetMutation
	assetIDs, err := normalizeTaskAssetIDs(assetIDs)
	if err != nil {
		return mutation, err
	}
	_, sourceSummary, err = normalizeTaskAssetSource("manual", sourceSummary)
	if err != nil {
		return mutation, err
	}
	if sourceSummary == "" {
		return mutation, fmt.Errorf("%w: source_summary is required", ErrTaskAssetInvalid)
	}
	mutation.Requested = len(assetIDs)
	tx, err := s.db.Begin()
	if err != nil {
		return mutation, err
	}
	defer tx.Rollback() //nolint:errcheck

	var taskExists bool
	if err := tx.QueryRow(`SELECT EXISTS(SELECT 1 FROM tasks WHERE id=$1 AND deleted_at IS NULL)`, taskID).Scan(&taskExists); err != nil {
		return mutation, err
	}
	if !taskExists {
		return mutation, ErrTaskAssetTaskNotFound
	}
	var found, existing int
	if err := tx.QueryRow(`
SELECT count(*), count(*) FILTER (WHERE $1=ANY(task_ids))
FROM assets WHERE id=ANY($2::bigint[])`, taskID, assetIDs).Scan(&found, &existing); err != nil {
		return mutation, err
	}
	if found != len(assetIDs) {
		return mutation, ErrTaskAssetAssetNotFound
	}
	// F402 (B-14): Enforce AssetGateRules (global blocklist ∪ task block + task allow)
	// inside the transaction before associating existing global assets with taskID.
	blockRules, allowRules, err := assetGateRulesWithQuerier(tx, taskID)
	if err != nil {
		return mutation, fmt.Errorf("%w: [资产闸门] 加载资产拦截规则失败，为安全起见未关联任何资产: %v", ErrAssetGateUnavailable, err)
	}
	if len(blockRules) > 0 || hasEnabledRule(allowRules) {
		rows, err := tx.Query(assetSelectCols+` WHERE id=ANY($1::bigint[]) ORDER BY id`, assetIDs)
		if err != nil {
			return mutation, err
		}
		targetAssets, scanErr := scanAssets(rows)
		rows.Close()
		if scanErr != nil {
			return mutation, scanErr
		}
		if len(targetAssets) != len(assetIDs) {
			return mutation, ErrTaskAssetAssetNotFound
		}
		for _, a := range targetAssets {
			if a.URL != "" {
				if _, _, malformed := extractURLHostCandidates(a.URL); malformed {
					return mutation, fmt.Errorf("%w: %s %s，已拒绝关联", ErrTaskAssetInvalid, a.InterceptLabel(), MalformedAssetTargetReason)
				}
			}
			if d := EvaluateAssetGateForAsset(blockRules, allowRules, a); !d.Allowed {
				return mutation, fmt.Errorf("%w: %s %s，已拒绝关联", ErrTaskAssetInvalid, a.InterceptLabel(), d.Reason)
			}
		}
	}
	// Order matters: this UPDATE fires trg_assets_task_links, which creates the
	// link rows with the generic source='system'. The INSERT below must stay
	// after it so the operator-authored 'manual' provenance wins; swapping the
	// two statements silently degrades every manual attach back to 'system'.
	if _, err := tx.Exec(`
UPDATE assets
SET task_ids=CASE WHEN $1=ANY(task_ids) THEN task_ids ELSE array_append(task_ids,$1) END
WHERE id=ANY($2::bigint[])`, taskID, assetIDs); err != nil {
		return mutation, err
	}
	if _, err := tx.Exec(`
INSERT INTO task_asset_links(task_id, asset_id, source, source_summary)
SELECT $1, id, 'manual', $3 FROM assets WHERE id=ANY($2::bigint[])
ON CONFLICT (task_id, asset_id) DO UPDATE
SET source='manual', source_summary=EXCLUDED.source_summary, source_node_id=NULL`,
		taskID, assetIDs, sourceSummary); err != nil {
		return mutation, err
	}
	mutation.Existing = existing
	mutation.Attached = len(assetIDs) - existing
	return mutation, tx.Commit()
}

// DetachAssetFromTask removes only the task association. The global asset and
// exploration anchors remain available for historical blackboard auditing.
func (s *AssetStore) DetachAssetFromTask(taskID, assetID int64) (bool, error) {
	if taskID <= 0 || assetID <= 0 {
		return false, fmt.Errorf("%w: task and asset ids must be positive", ErrTaskAssetInvalid)
	}
	var detachedID int64
	err := s.db.QueryRow(`
UPDATE assets SET task_ids=array_remove(task_ids,$1)
WHERE id=$2 AND $1=ANY(task_ids)
RETURNING id`, taskID, assetID).Scan(&detachedID)
	if err == sql.ErrNoRows {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	return detachedID == assetID, nil
}

func (s *AssetStore) hydrateTaskAssetSources(taskID int64, assets []*Asset) error {
	if len(assets) == 0 {
		return nil
	}
	ids := make([]int64, 0, len(assets))
	byID := make(map[int64]*Asset, len(assets))
	for _, asset := range assets {
		ids = append(ids, asset.ID)
		byID[asset.ID] = asset
	}
	rows, err := s.db.Query(`
SELECT asset_id, source, source_summary, source_node_id
FROM task_asset_links
WHERE task_id=$1 AND asset_id=ANY($2::bigint[])`, taskID, ids)
	if err != nil {
		return err
	}
	defer rows.Close()
	for rows.Next() {
		var assetID int64
		var source, summary string
		var sourceNodeID sql.NullInt64
		if err := rows.Scan(&assetID, &source, &summary, &sourceNodeID); err != nil {
			return err
		}
		if asset := byID[assetID]; asset != nil {
			asset.TaskSource = source
			asset.TaskSourceSummary = summary
			if sourceNodeID.Valid {
				id := sourceNodeID.Int64
				asset.TaskSourceNodeID = &id
			}
		}
	}
	return rows.Err()
}

// IntentAssets returns all local worker targets plus immutable targets from the
// task's direct sources. Inherited non-terminal intents remain hidden, matching
// the existing source-aware session contract.
func (s *AssetStore) IntentAssets(taskID int64) ([]IntentAsset, error) {
	rows, err := s.db.Query(`
WITH context AS (
    SELECT task.id AS task_id, task.exploration_id, false AS inherited
    FROM tasks task
    WHERE task.id=$1 AND task.deleted_at IS NULL
    UNION ALL
    SELECT source.id, source.exploration_id, true
    FROM task_relations relation
    JOIN tasks source ON source.id=relation.source_task_id AND source.deleted_at IS NULL
    WHERE relation.task_id=$1
)
SELECT intent.id, asset.id, asset.type,
       CASE asset.type
         WHEN 'root_domain' THEN COALESCE(asset.domain,'')
         WHEN 'subdomain' THEN COALESCE(asset.domain,'')
         WHEN 'ip' THEN COALESCE(asset.ip,'')
         WHEN 'app' THEN COALESCE(asset.app_name,'')
		 WHEN 'service' THEN COALESCE(NULLIF(asset.url,''), NULLIF(concat_ws(':', COALESCE(NULLIF(asset.domain,''), NULLIF(asset.ip,'')), asset.port::text),''), NULLIF(asset.service_name,''), '#' || asset.id::text)
         WHEN 'endpoint' THEN COALESCE(NULLIF(asset.url,''), '#' || asset.id::text)
         ELSE '#' || asset.id::text
       END,
       COALESCE(link.source,'anchor'),
       COALESCE(NULLIF(link.source_summary,''), '意图在黑板中锚定该资产'),
       link.source_node_id, context.task_id, context.inherited
FROM context
JOIN exploration_nodes intent ON intent.exploration_id=context.exploration_id AND intent.kind='intent'
JOIN exploration_anchors anchor ON anchor.node_id=intent.id
JOIN assets asset ON asset.id=anchor.asset_id
LEFT JOIN task_asset_links link ON link.task_id=context.task_id AND link.asset_id=asset.id
WHERE NOT context.inherited OR intent.state IN ('done','blocked','exhausted','stopped')
ORDER BY context.inherited, intent.id DESC, asset.id`, taskID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []IntentAsset{}
	for rows.Next() {
		var asset IntentAsset
		var sourceNodeID sql.NullInt64
		if err := rows.Scan(&asset.IntentID, &asset.AssetID, &asset.Type, &asset.Label,
			&asset.Source, &asset.SourceSummary, &sourceNodeID, &asset.SourceTaskID, &asset.Inherited); err != nil {
			return nil, err
		}
		if sourceNodeID.Valid {
			id := sourceNodeID.Int64
			asset.SourceNodeID = &id
		}
		out = append(out, asset)
	}
	return out, rows.Err()
}
