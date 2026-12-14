package db

import (
	"bytes"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"sort"
	"strconv"
	"strings"
	"time"
)

// CompleteTaskArchive performs the hot-store compaction only after the external
// package has been fully written and checksummed. The task/exploration rows remain
// as minimal ID stubs; all heavyweight task-owned rows move into the package.
func (d *DB) CompleteTaskArchive(
	archiveID int64,
	snapshot *TaskArchiveSnapshot,
	archivePath, sha256 string,
	originalSize, compressedSize int64,
) error {
	if snapshot == nil || snapshot.FormatVersion != TaskArchiveFormatVersion {
		return ErrTaskArchiveFormatMismatch
	}
	countsRaw, err := json.Marshal(snapshot.DataCounts)
	if err != nil {
		return err
	}
	statsRaw, err := json.Marshal(snapshot.AggregateStats)
	if err != nil {
		return err
	}
	tx, err := d.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback() //nolint:errcheck
	if err := coordinateWithSchemaMigration(tx); err != nil {
		return err
	}
	var taskID, expID int64
	var state string
	if err := tx.QueryRow(`SELECT archive.task_id,task.exploration_id,archive.state
FROM task_archives archive JOIN tasks task ON task.id=archive.task_id
WHERE archive.id=$1 FOR UPDATE OF archive,task`, archiveID).Scan(&taskID, &expID, &state); err != nil {
		return err
	}
	if state != Archiving || taskID != snapshot.TaskID || expID != snapshot.ExplorationID {
		return fmt.Errorf("%w: archive snapshot identity/state mismatch", ErrTaskArchiveState)
	}
	var dependent int64
	err = tx.QueryRow(`SELECT child.id FROM task_relations relation
JOIN tasks child ON child.id=relation.task_id AND child.deleted_at IS NULL
WHERE relation.source_task_id=$1 LIMIT 1`, taskID).Scan(&dependent)
	if err == nil {
		return fmt.Errorf("%w: task %d", ErrTaskArchiveDependent, dependent)
	}
	if !errors.Is(err, sql.ErrNoRows) {
		return err
	}
	// Prevent task/asset ownership from changing while exclusivity is rechecked.
	if _, err := tx.Exec(`LOCK TABLE assets, exploration_anchors IN SHARE ROW EXCLUSIVE MODE`); err != nil {
		return err
	}
	if _, err := tx.Exec(`DELETE FROM intercept_pending WHERE `+taskLedgerTextTaskIDPredicate("task_id"), strconv.FormatInt(taskID, 10)); err != nil {
		return err
	}
	if _, err := tx.Exec(`DELETE FROM llm_records WHERE `+taskLedgerTextTaskIDPredicate("task_id"), strconv.FormatInt(taskID, 10)); err != nil {
		return err
	}
	if _, err := tx.Exec(`DELETE FROM llm_usage WHERE (`+taskLedgerTextTaskIDPredicate("task_id")+` OR exploration_id=$2)`, strconv.FormatInt(taskID, 10), expID); err != nil {
		return err
	}
	for _, table := range []string{"skill_usage", "tool_usage"} {
		if _, err := tx.Exec(`DELETE FROM `+table+` WHERE task_id=$1 OR exploration_id=$2`, taskID, expID); err != nil {
			return err
		}
	}
	if _, err := tx.Exec(`DELETE FROM side_question_sessions WHERE task_id=$1`, taskID); err != nil {
		return err
	}
	if _, err := tx.Exec(`DELETE FROM findings WHERE task_id=$1`, taskID); err != nil {
		return err
	}
	for _, statement := range []struct {
		query string
		args  []any
	}{
		{`DELETE FROM task_relations WHERE task_id=$1 OR source_task_id=$1`, []any{taskID}},
		{`DELETE FROM task_asset_links WHERE task_id=$1`, []any{taskID}},
		{`DELETE FROM task_llm_profiles WHERE task_id=$1`, []any{taskID}},
		{`DELETE FROM task_scope WHERE task_id=$1`, []any{taskID}},
		{`DELETE FROM task_deliverables WHERE task_id=$1`, []any{taskID}},
		{`DELETE FROM task_constraints WHERE exploration_id=$1`, []any{expID}},
		{`DELETE FROM activity WHERE exploration_id=$1`, []any{expID}},
		{`DELETE FROM exploration_nodes WHERE exploration_id=$1`, []any{expID}},
	} {
		if _, err := tx.Exec(statement.query, statement.args...); err != nil {
			return err
		}
	}
	if _, err := tx.Exec(`UPDATE assets SET task_ids=array_remove(task_ids,$1) WHERE $1=ANY(task_ids)`, taskID); err != nil {
		return err
	}
	if len(snapshot.ExclusiveAssetIDs) > 0 {
		// OCR 缺陷 35: 排他性复核此前只看 tasks.task_ids 与 exploration_anchors，
		// 但资产引用还有另外三处来源 —— task_asset_links（溯源行，本文件的恢复逻辑
		// 也会写入）、findings.asset_ids（JSONB 数组）、exploration_nodes.payload
		// 里的 asset_ids。任一存活任务通过这三处仍引用该资产时，这里会把资产删掉
		// （或触发级联删除），造成其他任务的数据丢失：task_asset_links 是
		// ON DELETE CASCADE，findings/节点里的 id 会变成悬空引用。补全所有引用来源。
		if _, err := tx.Exec(`DELETE FROM assets asset
WHERE asset.id=ANY($2::bigint[]) AND asset.company_id IS NULL
AND NOT EXISTS (SELECT 1 FROM tasks task WHERE task.id<>$1 AND task.deleted_at IS NULL AND task.id=ANY(asset.task_ids))
AND NOT EXISTS (
 SELECT 1 FROM exploration_anchors anchor JOIN exploration_nodes node ON node.id=anchor.node_id
 JOIN tasks task ON task.exploration_id=node.exploration_id
 WHERE anchor.asset_id=asset.id AND task.id<>$1 AND task.deleted_at IS NULL
)
AND NOT EXISTS (
 SELECT 1 FROM task_asset_links link
 JOIN tasks task ON task.id=link.task_id
 WHERE link.asset_id=asset.id AND link.task_id<>$1 AND task.deleted_at IS NULL
)
AND NOT EXISTS (
 SELECT 1 FROM findings f
 JOIN tasks task ON task.id=f.task_id
 WHERE task.id<>$1 AND task.deleted_at IS NULL
   AND f.asset_ids @> to_jsonb(ARRAY[asset.id])
)
AND NOT EXISTS (
 SELECT 1 FROM exploration_nodes node
 JOIN tasks task ON task.exploration_id=node.exploration_id
 WHERE task.id<>$1 AND task.deleted_at IS NULL
   AND node.payload -> 'asset_ids' @> to_jsonb(ARRAY[asset.id])
)`, taskID, snapshot.ExclusiveAssetIDs); err != nil {
			return err
		}
	}
	if _, err := tx.Exec(`UPDATE explorations SET description='',goal='',status='open' WHERE id=$1`, expID); err != nil {
		return err
	}
	if _, err := tx.Exec(`UPDATE tasks SET
 name='',category_id=NULL,description='',goal='',paused=true,queued=false,queued_at=NULL,queue_mode='',
 llm_profile_id=NULL,active_llm_profile_id=NULL,llm_chain_revision=llm_chain_revision+1,
 company_id=NULL,parent_ref=NULL,timeout_seconds=0,coverage_enabled=true,pinned_at=NULL,
 first_run_at=NULL,deadline_at=NULL,archived_at=now(),deleted_at=now()
WHERE id=$1`, taskID); err != nil {
		return err
	}
	if _, err := tx.Exec(`UPDATE task_archives SET
	 state=$2,phase='ready',progress=100,error='',archive_path=$3,sha256=$4,
	 original_size=$5,compressed_size=$6,data_counts=$7,aggregate_stats=$8,
	 format_version=$9,archived_at=now(),warnings='[]'
WHERE id=$1`, archiveID, ArchiveReady, archivePath, sha256, originalSize, compressedSize,
		string(countsRaw), string(statsRaw), snapshot.FormatVersion); err != nil {
		return err
	}
	if err := tx.Commit(); err != nil {
		return err
	}
	// 归档完成把这一行首次带进「可见归档集合」，并写入新的 aggregate_stats。
	// 指纹本来就会变（内容与 id 集合同句改变），这里显式失效是冗余的第二重保险：
	// 让写路径自己声明聚合数据已变，而不是指望指纹的完备性。进程内缓存——多实例
	// 下别的实例由指纹校验兜住。
	InvalidateArchivedTaskAggregatesCache()
	return nil
}

// RestoreTaskArchive restores PostgreSQL rows from a verified manifest. It is
// idempotent for accounting/traffic retry scenarios and returns non-fatal
// warnings for global objects that intentionally are not recreated.
func (d *DB) RestoreTaskArchive(archiveID int64, snapshot *TaskArchiveSnapshot, remainingTimeoutSeconds int64) ([]string, error) {
	return d.restoreTaskArchive(archiveID, snapshot, remainingTimeoutSeconds, nil)
}

// RestoreTaskArchiveWithLLMRecords restores a v2 package whose heavyweight LLM
// record history is stored as a sequence of JSON objects outside manifest.json.
func (d *DB) RestoreTaskArchiveWithLLMRecords(
	archiveID int64,
	snapshot *TaskArchiveSnapshot,
	remainingTimeoutSeconds int64,
	llmRecords io.Reader,
) ([]string, error) {
	if llmRecords == nil {
		return nil, errors.New("nil streamed LLM record reader")
	}
	return d.restoreTaskArchive(archiveID, snapshot, remainingTimeoutSeconds, llmRecords)
}

func (d *DB) restoreTaskArchive(
	archiveID int64,
	snapshot *TaskArchiveSnapshot,
	remainingTimeoutSeconds int64,
	llmRecords io.Reader,
) ([]string, error) {
	if snapshot == nil || !IsTaskArchiveFormatSupported(snapshot.FormatVersion) {
		return nil, ErrTaskArchiveFormatMismatch
	}
	streamedLLMRecords := snapshot.StreamedTables["llm_records"]
	if (len(snapshot.StreamedTables) > 0 && snapshot.FormatVersion < 2) ||
		len(snapshot.StreamedTables) > 1 ||
		(len(snapshot.StreamedTables) == 1 && streamedLLMRecords != TaskArchiveLLMRecordsPath) {
		return nil, fmt.Errorf("%w: unsupported streamed table metadata", ErrTaskArchiveFormatMismatch)
	}
	if streamedLLMRecords != "" && llmRecords == nil {
		return nil, fmt.Errorf("%w: streamed LLM records are missing", ErrTaskArchiveFormatMismatch)
	}
	tx, err := d.Begin()
	if err != nil {
		return nil, err
	}
	defer tx.Rollback() //nolint:errcheck
	if err := coordinateWithSchemaMigration(tx); err != nil {
		return nil, err
	}
	var taskID, expID int64
	var state string
	if err := tx.QueryRow(`SELECT archive.task_id,task.exploration_id,archive.state
FROM task_archives archive JOIN tasks task ON task.id=archive.task_id
WHERE archive.id=$1 FOR UPDATE OF archive,task`, archiveID).Scan(&taskID, &expID, &state); err != nil {
		return nil, err
	}
	if state != Restoring || taskID != snapshot.TaskID || expID != snapshot.ExplorationID {
		return nil, fmt.Errorf("%w: restore snapshot identity/state mismatch", ErrTaskArchiveState)
	}
	warnings := []string{}
	assetMap, assetWarnings, err := restoreArchiveAssets(tx, taskID, snapshot.Tables["assets"])
	if err != nil {
		return nil, err
	}
	warnings = append(warnings, assetWarnings...)

	// The task row exists as an archived stub. Restore its global references only
	// when the current instance still owns them; never recreate categories/profiles.
	taskRows, err := decodeArchiveRows(snapshot.Tables["tasks"])
	if err != nil || len(taskRows) != 1 {
		return nil, fmt.Errorf("restore task row: expected one row: %w", err)
	}
	taskRow := taskRows[0]
	categoryID, _ := jsonInt64(taskRow["category_id"])
	if categoryID > 0 {
		exists, err := rowExists(tx, "task_categories", categoryID)
		if err != nil {
			return nil, fmt.Errorf("restore task category reference: %w", err)
		}
		if !exists {
			taskRow["category_id"] = nil
			warnings = append(warnings, fmt.Sprintf("任务分类 %d 已删除，已恢复为未分类", categoryID))
		}
	}
	companyID, _ := jsonInt64(taskRow["company_id"])
	if companyID > 0 {
		exists, err := rowExists(tx, "companies", companyID)
		if err != nil {
			return nil, fmt.Errorf("restore task company reference: %w", err)
		}
		if !exists {
			taskRow["company_id"] = nil
			warnings = append(warnings, fmt.Sprintf("任务企业 %d 已删除，企业关联已跳过", companyID))
		}
	}
	var deletedActiveProfileID int64
	for _, key := range []string{"llm_profile_id", "active_llm_profile_id"} {
		profileID, _ := jsonInt64(taskRow[key])
		if profileID <= 0 {
			continue
		}
		exists, err := rowExists(tx, "llm_profiles", profileID)
		if err != nil {
			return nil, fmt.Errorf("restore task LLM profile reference: %w", err)
		}
		if !exists {
			if key == "active_llm_profile_id" {
				deletedActiveProfileID = profileID
			}
			taskRow[key] = nil
			warnings = append(warnings, fmt.Sprintf("LLM 配置 %d 已删除，已从任务配置中移除", profileID))
		}
	}
	if err := restoreExplorationStub(tx, snapshot.Tables["explorations"], expID); err != nil {
		return nil, err
	}
	if err := restoreTaskStub(tx, taskRow, taskID, remainingTimeoutSeconds); err != nil {
		return nil, err
	}

	remappedTables, err := remapArchiveAssetReferences(snapshot.Tables, assetMap)
	if err != nil {
		return nil, err
	}
	remappedTables["findings"], err = normalizeArchivedFindingVersions(remappedTables["findings"])
	if err != nil {
		return nil, err
	}
	// Insert graph rows in foreign-key order. The archived stub has no graph rows,
	// so an ID conflict signals external corruption and must stop the restore.
	for _, table := range []string{"exploration_nodes", "exploration_edges", "exploration_anchors", "task_constraints", "activity"} {
		if err := insertArchiveRows(tx, table, remappedTables[table]); err != nil {
			return nil, fmt.Errorf("restore %s: %w", table, err)
		}
	}
	if warning, err := restoreTaskRelations(tx, taskID, remappedTables["task_relations"]); err != nil {
		return nil, err
	} else {
		warnings = append(warnings, warning...)
	}
	for _, table := range []string{"side_question_sessions", "side_question_requests"} {
		if err := insertArchiveRows(tx, table, remappedTables[table]); err != nil {
			return nil, fmt.Errorf("restore %s: %w", table, err)
		}
	}
	if warning, err := restoreTaskScopes(tx, remappedTables["task_scope"]); err != nil {
		return nil, err
	} else {
		warnings = append(warnings, warning...)
	}
	if warning, err := restoreTaskLLMProfiles(tx, taskID, deletedActiveProfileID, remappedTables["task_llm_profiles"]); err != nil {
		return nil, err
	} else {
		warnings = append(warnings, warning...)
	}
	for _, table := range []string{"task_asset_links", "findings", "task_deliverables"} {
		if err := insertArchiveRows(tx, table, remappedTables[table]); err != nil {
			return nil, fmt.Errorf("restore %s: %w", table, err)
		}
	}
	if err := restoreFindingTrafficTx(tx, snapshot); err != nil {
		return nil, fmt.Errorf("restore finding traffic: %w", err)
	}
	if streamedLLMRecords != "" {
		count, err := insertArchiveJSONSequenceRows(tx, "llm_records", llmRecords)
		if err != nil {
			return nil, fmt.Errorf("restore llm_records: %w", err)
		}
		if expected := snapshot.DataCounts["llm_records"]; count != expected {
			return nil, fmt.Errorf("restore llm_records: row count %d does not match manifest %d", count, expected)
		}
	} else if err := insertArchiveRows(tx, "llm_records", remappedTables["llm_records"]); err != nil {
		return nil, fmt.Errorf("restore llm_records: %w", err)
	}
	for _, table := range []string{"llm_usage", "skill_usage", "tool_usage"} {
		if err := insertArchiveRows(tx, table, remappedTables[table]); err != nil {
			return nil, fmt.Errorf("restore %s: %w", table, err)
		}
	}
	if err := restoreInterceptRows(tx, remappedTables["intercept_pending"]); err != nil {
		return nil, err
	}
	warningsRaw, _ := json.Marshal(warnings)
	if _, err := tx.Exec(`UPDATE task_archives SET warnings=$2,phase='database_restored',progress=85,error='' WHERE id=$1`, archiveID, string(warningsRaw)); err != nil {
		return nil, err
	}
	return warnings, tx.Commit()
}

func restoreExplorationStub(tx *sql.Tx, raw json.RawMessage, expID int64) error {
	// OCR 缺陷 36: 这个 UPDATE 此前只返回 err。若 explorations 快照缺失，
	// firstArchiveRow 会给出 "{}"，archived.id 为 NULL，`archived.id=$1` 恒不成立，
	// UPDATE 影响 0 行却仍然返回 nil —— 数据停留在「已归档压缩态」，而整个恢复流程
	// 继续走下去并最终被标记成功，调用方以为任务已还原。行数必须显式校验。
	// （tasks 快照在上面已校验过恰好一行，explorations 此前没有对应校验。）
	rows, err := decodeArchiveRows(raw)
	if err != nil {
		return fmt.Errorf("restore exploration row: %w", err)
	}
	if len(rows) != 1 {
		return fmt.Errorf("restore exploration row: expected exactly one row, got %d", len(rows))
	}
	res, err := tx.Exec(`UPDATE explorations current SET
 description=archived.description,goal=archived.goal,status=archived.status,
 created_at=archived.created_at,updated_at=archived.updated_at
FROM json_populate_record(NULL::explorations,$2::json) archived
WHERE current.id=$1 AND archived.id=$1`, expID, string(firstArchiveRow(raw)))
	if err != nil {
		return err
	}
	if n, err := res.RowsAffected(); err != nil {
		return err
	} else if n != 1 {
		return fmt.Errorf("restore exploration %d: updated %d rows, want 1 (snapshot id mismatch)", expID, n)
	}
	return nil
}

func restoreTaskStub(tx *sql.Tx, row map[string]any, taskID, remaining int64) error {
	if rawMode, _ := row["mode"].(string); rawMode == "" {
		row["mode"] = TaskModeSecurity
	} else if normMode, err := NormalizeTaskMode(rawMode); err == nil {
		row["mode"] = normMode
	} else {
		row["mode"] = TaskModeSecurity
	}
	raw, err := json.Marshal(row)
	if err != nil {
		return err
	}
	res, err := tx.Exec(`UPDATE tasks current SET
 name=archived.name,category_id=archived.category_id,description=archived.description,goal=archived.goal,
 status=archived.status,paused=archived.paused,queued=false,queued_at=NULL,queue_mode='',
 llm_profile_id=archived.llm_profile_id,active_llm_profile_id=archived.active_llm_profile_id,
 llm_chain_revision=archived.llm_chain_revision,company_id=archived.company_id,parent_ref=archived.parent_ref,
 timeout_seconds=archived.timeout_seconds,plan_heartbeat_seconds=archived.plan_heartbeat_seconds,
 coverage_enabled=archived.coverage_enabled,mode=COALESCE(NULLIF(archived.mode,''),'security'),
 pinned_at=archived.pinned_at,first_run_at=archived.first_run_at,
 deadline_at=CASE WHEN archived.paused AND $3>0 THEN now()+make_interval(secs=>$3::double precision)
                  ELSE archived.deadline_at END,
 deleted_at=NULL,archived_at=NULL,completed_at=archived.completed_at,
 created_at=archived.created_at,updated_at=archived.updated_at
FROM json_populate_record(NULL::tasks,$2::json) archived
WHERE current.id=$1 AND archived.id=$1`, taskID, string(raw), remaining)
	if err != nil {
		return err
	}
	// 同 restoreExplorationStub：0 行意味着快照里的 id 与目标不一致，任务仍停在
	// 归档压缩态，不能当作恢复成功继续往下走。
	if n, err := res.RowsAffected(); err != nil {
		return err
	} else if n != 1 {
		return fmt.Errorf("restore task %d: updated %d rows, want 1 (snapshot id mismatch)", taskID, n)
	}
	return nil
}

func firstArchiveRow(raw json.RawMessage) json.RawMessage {
	var rows []json.RawMessage
	if json.Unmarshal(raw, &rows) != nil || len(rows) == 0 {
		return json.RawMessage("{}")
	}
	return rows[0]
}

func decodeArchiveRows(raw json.RawMessage) ([]map[string]any, error) {
	if len(raw) == 0 {
		return nil, nil
	}
	decoder := json.NewDecoder(bytes.NewReader(raw))
	decoder.UseNumber()
	var rows []map[string]any
	if err := decoder.Decode(&rows); err != nil {
		return nil, err
	}
	// A `null` element (hand-edited or corrupted manifest: `[null]`) decodes to a
	// nil map, not an empty one. Several callers assign into those maps — asset id
	// remapping, company_id clearing, evidence_version defaults — and a write to a
	// nil map panics the whole process rather than failing the restore. Reject the
	// payload here, where the report can still name the offending row.
	for i, row := range rows {
		if row == nil {
			return nil, fmt.Errorf("archive row %d is null", i)
		}
	}
	return rows, nil
}

// rowExists reports whether the referenced global row still exists.
//
// The error is returned rather than collapsed into false: every caller treats
// "false" as "the referenced row was deleted", and acts on that by dropping the
// reference — clearing the task's category/company/LLM profile, skipping a scope
// row, or clearing asset company_id. Folding a failed query (connection reset,
// cancelled statement, permission error) into false therefore silently *destroys*
// live associations, and the only trace was a warning that blamed a user deletion
// that never happened. Callers now abort the restore instead.
func rowExists(tx *sql.Tx, table string, id int64) (bool, error) {
	if table != "task_categories" && table != "llm_profiles" && table != "companies" && table != "tasks" && table != "assets" {
		return false, nil
	}
	var exists bool
	if err := tx.QueryRow(`SELECT EXISTS(SELECT 1 FROM `+table+` WHERE id=$1)`, id).Scan(&exists); err != nil {
		return false, err
	}
	return exists, nil
}

func insertArchiveRows(tx *sql.Tx, table string, raw json.RawMessage) error {
	// json_populate_recordset inserts NULL for absent columns, bypassing SQL
	// defaults. Preserve compatibility with v3 archives predating side memory.
	if (table == "side_question_sessions" || table == "side_question_requests" || table == "task_deliverables") && len(raw) > 0 {
		var rows []map[string]json.RawMessage
		if err := json.Unmarshal(raw, &rows); err != nil {
			return err
		}
		field := "memory"
		switch table {
		case "side_question_requests":
			field = "context_info"
		case "task_deliverables":
			field = "metadata"
		}
		for _, row := range rows {
			if len(row[field]) == 0 || string(row[field]) == "null" {
				row[field] = json.RawMessage(`{}`)
			}
		}
		var err error
		raw, err = json.Marshal(rows)
		if err != nil {
			return err
		}
	}
	allowed := map[string]bool{
		"exploration_nodes": true, "exploration_edges": true, "exploration_anchors": true,
		"task_constraints": true, "activity": true, "task_asset_links": true, "findings": true,
		"task_deliverables": true, "llm_records": true, "llm_usage": true, "skill_usage": true,
		"tool_usage": true, "side_question_sessions": true, "side_question_requests": true,
	}
	if !allowed[table] {
		return fmt.Errorf("archive restore table %q is not allowed", table)
	}
	if rawRowCount(raw) == 0 {
		return nil
	}
	_, err := tx.Exec(`INSERT INTO `+table+` SELECT * FROM json_populate_recordset(NULL::`+table+`,$1::json)`, string(raw))
	return err
}

func insertArchiveJSONSequenceRows(tx *sql.Tx, table string, reader io.Reader) (int64, error) {
	if table != "llm_records" {
		return 0, fmt.Errorf("archive streamed restore table %q is not allowed", table)
	}
	statement, err := tx.Prepare(`INSERT INTO llm_records SELECT * FROM json_populate_record(NULL::llm_records,$1::json)`)
	if err != nil {
		return 0, err
	}
	defer statement.Close()
	decoder := json.NewDecoder(reader)
	var count int64
	for {
		var raw json.RawMessage
		if err := decoder.Decode(&raw); errors.Is(err, io.EOF) {
			break
		} else if err != nil {
			return 0, err
		}
		trimmed := bytes.TrimSpace(raw)
		if len(trimmed) == 0 || trimmed[0] != '{' {
			return 0, errors.New("streamed archive row must be a JSON object")
		}
		if _, err := statement.Exec(string(trimmed)); err != nil {
			return 0, err
		}
		count++
	}
	return count, nil
}

func restoreArchiveAssets(tx *sql.Tx, taskID int64, raw json.RawMessage) (map[int64]int64, []string, error) {
	rows, err := decodeArchiveRows(raw)
	if err != nil {
		return nil, nil, err
	}
	mapping := make(map[int64]int64, len(rows))
	warnings := []string{}
	for _, row := range rows {
		oldID, ok := jsonInt64(row["id"])
		if !ok || oldID <= 0 {
			return nil, nil, errors.New("archived asset has invalid id")
		}
		if companyID, ok := jsonInt64(row["company_id"]); ok && companyID > 0 {
			exists, err := rowExists(tx, "companies", companyID)
			if err != nil {
				return nil, nil, fmt.Errorf("restore asset company reference: %w", err)
			}
			if !exists {
				row["company_id"] = nil
				row["company_source"] = "explicit"
				warnings = append(warnings, fmt.Sprintf("资产 %d 的企业 %d 已删除，已恢复为未归属", oldID, companyID))
			}
		}
		if existing, found, err := findArchiveAssetNaturalID(tx, row); err != nil {
			return nil, nil, err
		} else if found {
			mapping[oldID] = existing
			if _, err := tx.Exec(`UPDATE assets SET task_ids=CASE WHEN $1=ANY(task_ids) THEN task_ids ELSE array_append(task_ids,$1) END WHERE id=$2`, taskID, existing); err != nil {
				return nil, nil, err
			}
			continue
		}
		candidate := oldID
		taken, err := rowExists(tx, "assets", oldID)
		if err != nil {
			return nil, nil, fmt.Errorf("restore asset id conflict check: %w", err)
		}
		if taken {
			if err := tx.QueryRow(`SELECT nextval(pg_get_serial_sequence('assets','id'))`).Scan(&candidate); err != nil {
				return nil, nil, err
			}
			row["id"] = candidate
			warnings = append(warnings, fmt.Sprintf("资产 ID %d 已被占用，恢复为 %d", oldID, candidate))
		}
		row["task_ids"] = mergeJSONTaskID(row["task_ids"], taskID)
		assetRaw, _ := json.Marshal(row)
		res, err := tx.Exec(`INSERT INTO assets SELECT * FROM json_populate_record(NULL::assets,$1::json) ON CONFLICT DO NOTHING`, string(assetRaw))
		if err != nil {
			return nil, nil, err
		}
		inserted, _ := res.RowsAffected()
		if inserted == 0 {
			existing, found, findErr := findArchiveAssetNaturalID(tx, row)
			if findErr != nil || !found {
				return nil, nil, errors.Join(findErr, fmt.Errorf("could not restore asset %d", oldID))
			}
			candidate = existing
			if _, err := tx.Exec(`UPDATE assets SET task_ids=CASE WHEN $1=ANY(task_ids) THEN task_ids ELSE array_append(task_ids,$1) END WHERE id=$2`, taskID, existing); err != nil {
				return nil, nil, err
			}
		}
		mapping[oldID] = candidate
	}
	return mapping, warnings, nil
}

func mergeJSONTaskID(value any, taskID int64) []int64 {
	out := []int64{}
	seen := map[int64]bool{}
	if values, ok := value.([]any); ok {
		for _, item := range values {
			if id, ok := jsonInt64(item); ok && id > 0 && !seen[id] {
				seen[id] = true
				out = append(out, id)
			}
		}
	}
	if !seen[taskID] {
		out = append(out, taskID)
	}
	return out
}

// archiveEdgeSpaceClassSQL is the anchored whitespace class of Go's
// strings.TrimSpace. regexp_replace(v, class, ”, 'g') would strip *inner*
// whitespace too ('C M A' is not a record type); anchoring to ^ or $ removes only
// the ends, which is what TrimSpace does.
//
// Every member is an explicit escape on purpose: PostgreSQL classes the high-byte
// characters as alnum under a non-C locale where Go does not, and the quoted \s
// is not a valid escape inside a class.
const archiveEdgeSpaceClassSQL = `(^[\t\n\v\f\r \u0085\u00a0\u1680\u2000-\u200a\u2028\u2029\u202f\u205f\u3000]+|[\t\n\v\f\r \u0085\u00a0\u1680\u2000-\u200a\u2028\u2029\u202f\u205f\u3000]+$)`

// archiveTextKeySQL folds one text argument the way the asset writers fold the
// values they key on: Go's strings.ToUpper(strings.TrimSpace(v)), with a missing
// value folded to the ” the writers get from COALESCE(col,”).
func archiveTextKeySQL(column string) string {
	return `upper(regexp_replace(COALESCE(` + column + `,''), '` + archiveEdgeSpaceClassSQL + `', '', 'g'))`
}

// archiveDomainKeySQL is archiveTextKeySQL plus Go DomainKey's trailing-dot strip.
// It is applied to BOTH sides, so the comparison is case-insensitive as well — the
// writers fold domains with DomainKey (ToLower), not with upper(), and reusing one
// expression on both sides is what keeps the two ends identical.
func archiveDomainKeySQL(column string) string {
	return `rtrim(` + archiveTextKeySQL(column) + `, '.')`
}

// archiveIPKeySQL canonicalizes one ip argument with host(...::inet), the SQL twin
// of canonicalAssetIP (net.IP.String()). try_inet returns NULL for anything
// PostgreSQL cannot parse and COALESCE then leaves the original text in place —
// exactly canonicalAssetIP's "a value ParseIP rejects is returned unchanged". An
// unparseable ip therefore still compares equal to itself instead of collapsing to
// NULL and matching nothing.
//
// host() is required: inet::text appends "/32" and would never match the stored
// text — the false positive that made an earlier audit read 92/92.
func archiveIPKeySQL(column string) string {
	return `COALESCE(host(try_inet(` + column + `)), ` + column + `)`
}

// findArchiveAssetNaturalID resolves an archived asset to the row already present
// in assets, so a restore merges into it instead of inserting a second row.
//
// Both sides are folded with the SAME normalization the write path applies, and
// that symmetry is the point. Archives are snapshots taken by older builds: before
// F81/F94 the writers stored the caller's spelling verbatim, so an archive row can
// carry "cname" where the table now holds "CNAME", or "2001:0DB8:..." where
// UpsertIP stored "2001:db8::1". The probe here used to be raw equality, so those
// rows were missed; and because the unique indexes sit on the text columns
// (uq_av2_subdomain on domain + COALESCE(record_type,”), uq_av2_ip on ip) the two
// spellings do NOT collide, so the restore's INSERT ... ON CONFLICT DO NOTHING
// succeeded and one host became two asset rows, double-counted everywhere.
//
// R58 measured today's exposure as 0 (3 archives; no lowercase record_type in the
// table) and called it latent. This is that latent half, fixed on the read side
// only — the writers are untouched.
//
// Each key is folded by replaying the writer's own rule: DomainKey for domains,
// canonicalAssetIP for ip (via the SQL twin below), ToUpper(TrimSpace(...)) for
// record_type/service_name, normalizeURL + ToUpper for url/method. A key no writer
// normalizes gets no folding here, so the read side can never manufacture a match
// the write path would not make. That is also why agent_name/bundle_id stay raw
// (F99 test TestF99ArchiveNaturalIDLeavesUnfoldedTypesRaw pins it).
func findArchiveAssetNaturalID(tx *sql.Tx, row map[string]any) (int64, bool, error) {
	typeName, _ := row["type"].(string)
	stringValue := func(key string) string {
		value, _ := row[key].(string)
		return value
	}
	var query string
	var args []any
	switch typeName {
	case "root_domain":
		query = `SELECT id FROM assets WHERE type='root_domain' AND ` + archiveDomainKeySQL("domain") + ` = ` + archiveDomainKeySQL("$1")
		args = []any{stringValue("domain")}
	case "ip":
		// No trimming on the argument: canonicalAssetIP deliberately leaves a value
		// net.ParseIP rejects untouched, so a padded ip is stored padded and must
		// keep matching only itself.
		query = `SELECT id FROM assets WHERE type='ip' AND ` + archiveIPKeySQL("ip") + ` = ` + archiveIPKeySQL("$1")
		args = []any{stringValue("ip")}
	case "subdomain":
		query = `SELECT id FROM assets WHERE type='subdomain' AND ` + archiveDomainKeySQL("domain") + ` = ` + archiveDomainKeySQL("$1") +
			` AND ` + archiveTextKeySQL("record_type") + ` = ` + archiveTextKeySQL("$2")
		args = []any{stringValue("domain"), stringValue("record_type")}
	case "app":
		if bundle := stringValue("bundle_id"); bundle != "" {
			query = `SELECT id FROM assets WHERE type='app' AND bundle_id=$1`
			args = []any{bundle}
		} else {
			query = `SELECT id FROM assets WHERE type='app' AND bundle_id IS NULL AND app_name=$1`
			args = []any{stringValue("app_name")}
		}
	case "service":
		if stringValue("service_type") == "http" {
			// normalizeURL has always run on the write path (it predates F81/F94),
			// so assets.url holds its output and no legacy spelling can be on the
			// stored side — folding only the archive value with the very same
			// helper is the exact symmetric counterpart. Re-normalizing an already
			// normalized url is a no-op, and path case survives (RFC 3986), which
			// is why this must not be an upper()/lower() of the whole url.
			query = `SELECT id FROM assets WHERE type='service' AND service_type='http' AND url=$1`
			args = []any{normalizeURL(stringValue("url"))}
		} else {
			// UpsertOtherService folds service_name to lower and the ip column to
			// canonicalAssetIP, and folds the domain with DomainKey; mirror all three.
			port, _ := jsonInt64(row["port"])
			query = `SELECT id FROM assets WHERE type='service' AND service_type='other' AND ` + archiveDomainKeySQL("domain") + ` = ` + archiveDomainKeySQL("$1") +
				` AND ` + archiveIPKeySQL("COALESCE(ip,'')") + ` = ` + archiveIPKeySQL("$2") +
				` AND COALESCE(port,0)=$3 AND ` + archiveTextKeySQL("service_name") + ` = ` + archiveTextKeySQL("$4")
			args = []any{stringValue("domain"), stringValue("ip"), port, stringValue("service_name")}
		}
	case "endpoint":
		// Same reasoning as service(http): url via normalizeURL, method via the
		// ToUpper UpsertEndpoint applies (it uses no TrimSpace, so neither does this).
		query = `SELECT id FROM assets WHERE type='endpoint' AND url=$1 AND method=$2`
		args = []any{normalizeURL(stringValue("url")), strings.ToUpper(stringValue("method"))}
	default:
		return 0, false, fmt.Errorf("unsupported archived asset type %q", typeName)
	}
	var id int64
	// ORDER BY id + LIMIT 1 only matters for a table that ALREADY holds two
	// spellings of one key (the rows the write-side fix stopped producing): without
	// it PostgreSQL may hand back either row on successive calls and the restore
	// would be nondeterministic. With it the oldest row is always reused.
	err := tx.QueryRow(query+` ORDER BY id LIMIT 1`, args...).Scan(&id)
	if errors.Is(err, sql.ErrNoRows) {
		return 0, false, nil
	}
	return id, err == nil, err
}

func remapArchiveAssetReferences(tables map[string]json.RawMessage, mapping map[int64]int64) (map[string]json.RawMessage, error) {
	out := make(map[string]json.RawMessage, len(tables))
	for name, raw := range tables {
		out[name] = raw
	}
	for _, table := range []string{"exploration_anchors", "task_asset_links"} {
		rows, err := decodeArchiveRows(tables[table])
		if err != nil {
			return nil, err
		}
		for _, row := range rows {
			if old, ok := jsonInt64(row["asset_id"]); ok {
				if replacement, exists := mapping[old]; exists {
					row["asset_id"] = replacement
				}
			}
		}
		out[table], _ = json.Marshal(rows)
	}
	for _, table := range []string{"exploration_nodes", "findings"} {
		rows, err := decodeArchiveRows(tables[table])
		if err != nil {
			return nil, err
		}
		for _, row := range rows {
			key := "asset_ids"
			container := row
			if table == "exploration_nodes" {
				payload, ok := row["payload"].(map[string]any)
				if !ok {
					continue
				}
				container = payload
			}
			if values, ok := container[key].([]any); ok {
				for i, value := range values {
					if old, ok := jsonInt64(value); ok {
						if replacement, exists := mapping[old]; exists {
							values[i] = replacement
						}
					}
				}
				container[key] = values
			}
		}
		out[table], _ = json.Marshal(rows)
	}
	return out, nil
}

func restoreTaskRelations(tx *sql.Tx, taskID int64, raw json.RawMessage) ([]string, error) {
	rows, err := decodeArchiveRows(raw)
	if err != nil {
		return nil, err
	}
	warnings := []string{}
	for _, row := range rows {
		sourceID, ok := jsonInt64(row["source_task_id"])
		if !ok || !liveTaskExists(tx, sourceID) {
			warnings = append(warnings, fmt.Sprintf("来源任务 %d 不可用，继承关系已跳过", sourceID))
			continue
		}
		created, _ := row["created_at"].(string)
		if _, err := tx.Exec(`INSERT INTO task_relations(task_id,source_task_id,created_at) VALUES($1,$2,COALESCE($3::timestamptz,now())) ON CONFLICT DO NOTHING`, taskID, sourceID, nilIfEmptyString(created)); err != nil {
			return nil, err
		}
	}
	return warnings, nil
}

func restoreTaskScopes(tx *sql.Tx, raw json.RawMessage) ([]string, error) {
	rows, err := decodeArchiveRows(raw)
	if err != nil {
		return nil, err
	}
	warnings := []string{}
	kept := make([]map[string]any, 0, len(rows))
	for _, row := range rows {
		if companyID, ok := jsonInt64(row["company_id"]); ok && companyID > 0 {
			exists, err := rowExists(tx, "companies", companyID)
			if err != nil {
				return nil, fmt.Errorf("restore task scope company reference: %w", err)
			}
			if !exists {
				warnings = append(warnings, fmt.Sprintf("企业 %d 已删除，关联范围已跳过", companyID))
				continue
			}
		}
		kept = append(kept, row)
	}
	if len(kept) == 0 {
		return warnings, nil
	}
	encoded, _ := json.Marshal(kept)
	_, err = tx.Exec(`INSERT INTO task_scope SELECT * FROM json_populate_recordset(NULL::task_scope,$1::json) ON CONFLICT DO NOTHING`, string(encoded))
	return warnings, err
}

func restoreTaskLLMProfiles(tx *sql.Tx, taskID, deletedActiveProfileID int64, raw json.RawMessage) ([]string, error) {
	rows, err := decodeArchiveRows(raw)
	if err != nil {
		return nil, err
	}
	// Preserve deterministic original chain order even if snapshot JSON is unordered.
	sort.SliceStable(rows, func(i, j int) bool {
		pi, _ := jsonInt64(rows[i]["position"])
		pj, _ := jsonInt64(rows[j]["position"])
		return pi < pj
	})
	warnings := []string{}
	type survivingEntry struct {
		origPos   int64
		profileID int64
		status    string
	}
	deletedActiveOrigPos := int64(-1)
	var surviving []survivingEntry
	position := 0
	for idx, row := range rows {
		origPos, okPos := jsonInt64(row["position"])
		if !okPos {
			origPos = int64(idx)
		}
		profileID, ok := jsonInt64(row["profile_id"])
		if !ok {
			warnings = append(warnings, fmt.Sprintf("LLM 配置 %d 已删除，配置链项已跳过", profileID))
			continue
		}
		exists, err := rowExists(tx, "llm_profiles", profileID)
		if err != nil {
			return nil, fmt.Errorf("restore LLM profile chain reference: %w", err)
		}
		if !exists {
			if deletedActiveProfileID > 0 && profileID == deletedActiveProfileID && deletedActiveOrigPos < 0 {
				deletedActiveOrigPos = origPos
			}
			warnings = append(warnings, fmt.Sprintf("LLM 配置 %d 已删除，配置链项已跳过", profileID))
			continue
		}
		rowTaskID, _ := jsonInt64(row["task_id"])
		if rowTaskID <= 0 {
			rowTaskID = taskID
		}
		status, _ := row["status"].(string)
		lastError, _ := row["last_error"].(string)
		exhaustedAt, _ := row["exhausted_at"].(string)
		createdAt, _ := row["created_at"].(string)
		updatedAt, _ := row["updated_at"].(string)
		if _, err := tx.Exec(`INSERT INTO task_llm_profiles(task_id,profile_id,position,status,last_error,exhausted_at,created_at,updated_at)
	VALUES($1,$2,$3,$4,NULLIF($5,''),$6::timestamptz,COALESCE($7::timestamptz,now()),COALESCE($8::timestamptz,now()))
	ON CONFLICT DO NOTHING`, rowTaskID, profileID, position, status, lastError,
			nilIfEmptyString(exhaustedAt), nilIfEmptyString(createdAt), nilIfEmptyString(updatedAt)); err != nil {
			return nil, err
		}
		surviving = append(surviving, survivingEntry{
			origPos:   origPos,
			profileID: profileID,
			status:    status,
		})
		position++
	}

	// F402 (B-35): Mirror DeleteProfile (db/config.go:367-391). If the task's
	// active_llm_profile_id was deleted while archived, leaving it NULL alongside
	// surviving task_llm_profiles rows bricks the task permanently as chain_exhausted.
	// Promote the first surviving ready successor after deletedActiveOrigPos, or
	// clear the explicit chain so the task falls back to its Agent/global provider.
	if deletedActiveProfileID > 0 && len(surviving) > 0 {
		var promoted int64
		for _, s := range surviving {
			if s.status != "ready" {
				continue
			}
			if deletedActiveOrigPos >= 0 && s.origPos <= deletedActiveOrigPos {
				continue
			}
			promoted = s.profileID
			break
		}
		if promoted > 0 {
			if _, err := tx.Exec(`UPDATE tasks
SET active_llm_profile_id=$2, llm_profile_id=$2, llm_chain_revision=llm_chain_revision+1
WHERE id=$1`, taskID, promoted); err != nil {
				return nil, fmt.Errorf("promote surviving LLM profile on restore: %w", err)
			}
			warnings = append(warnings, fmt.Sprintf("原活跃 LLM 配置 %d 已删除，已自动切换至配置链中可用配置 %d", deletedActiveProfileID, promoted))
		} else {
			if _, err := tx.Exec(`DELETE FROM task_llm_profiles WHERE task_id=$1`, taskID); err != nil {
				return nil, fmt.Errorf("clear orphaned LLM profile chain on restore: %w", err)
			}
			if _, err := tx.Exec(`UPDATE tasks
SET active_llm_profile_id=NULL, llm_profile_id=NULL, llm_chain_revision=llm_chain_revision+1
WHERE id=$1`, taskID); err != nil {
				return nil, fmt.Errorf("reset task LLM profile on restore: %w", err)
			}
		}
	}
	return warnings, nil
}

func restoreInterceptRows(tx *sql.Tx, raw json.RawMessage) error {
	rows, err := decodeArchiveRows(raw)
	if err != nil {
		return err
	}
	for _, row := range rows {
		// Archives predating approval snapshots lack this NOT NULL column.
		if source, _ := row["decision_source"].(string); source == "" {
			source = "unknown"
			if row["rule_id"] != nil {
				source = "rule"
			} else if reason, _ := row["reason"].(string); strings.HasPrefix(reason, "[模型]") {
				source = "model"
			}
			row["decision_source"] = source
		}
		if status, _ := row["status"].(string); status == "pending" {
			row["status"] = "timeout"
			row["reason"] = "任务归档期间审批已超时"
			row["decided_at"] = time.Now().UTC()
			if audit, ok := row["audit"].(map[string]any); ok {
				audit["effective_action"] = "deny"
				audit["decision_reason"] = "任务归档期间审批已超时"
				audit["execution_status"] = "not_executed"
			}
		} else if audit, ok := row["audit"].(map[string]any); ok && audit["execution_status"] == "awaiting_result" {
			// An archived run cannot resume its former result callback.
			audit["execution_status"] = "unknown"
		}
	}
	if len(rows) == 0 {
		return nil
	}
	encoded, _ := json.Marshal(rows)
	_, err = tx.Exec(`INSERT INTO intercept_pending SELECT * FROM json_populate_recordset(NULL::intercept_pending,$1::json)`, string(encoded))
	return err
}

func liveTaskExists(tx *sql.Tx, id int64) bool {
	var exists bool
	_ = tx.QueryRow(`SELECT EXISTS(SELECT 1 FROM tasks WHERE id=$1 AND deleted_at IS NULL)`, id).Scan(&exists)
	return exists
}

func nilIfEmptyString(value string) any {
	if strings.TrimSpace(value) == "" {
		return nil
	}
	return value
}

// CompleteTaskArchiveRestore removes compact metadata after every external
// component has been verified and the package has been consumed.
func (d *DB) CompleteTaskArchiveRestore(archiveID int64) error {
	res, err := d.Exec(`DELETE FROM task_archives archive USING tasks task
WHERE archive.id=$1 AND archive.task_id=task.id AND task.deleted_at IS NULL AND task.archived_at IS NULL`, archiveID)
	if err != nil {
		return err
	}
	n, _ := res.RowsAffected()
	if n != 1 {
		return ErrTaskArchiveState
	}
	// 恢复把归档行移出可见集合。指纹同样会变，显式失效是冗余的第二重保险
	// （进程内；多实例下其他实例靠指纹兜住）。
	InvalidateArchivedTaskAggregatesCache()
	return nil
}

// DeleteTaskArchiveStub permanently removes the cold task after its package has
// been staged for deletion. Dependency protection is rechecked transactionally.
func (d *DB) DeleteTaskArchiveStub(archiveID int64) error {
	tx, err := d.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback() //nolint:errcheck
	if err := coordinateWithSchemaMigration(tx); err != nil {
		return err
	}
	var taskID, expID int64
	var state string
	if err := tx.QueryRow(`SELECT archive.task_id,task.exploration_id,archive.state
FROM task_archives archive JOIN tasks task ON task.id=archive.task_id
WHERE archive.id=$1 FOR UPDATE OF archive,task`, archiveID).Scan(&taskID, &expID, &state); err != nil {
		return err
	}
	if state != Deleting {
		return ErrTaskArchiveState
	}
	var dependent int64
	err = tx.QueryRow(`SELECT task_id FROM task_archives WHERE id<>$1 AND $2=ANY(source_task_ids) LIMIT 1`, archiveID, taskID).Scan(&dependent)
	if err == nil {
		return fmt.Errorf("%w: task %d", ErrTaskArchiveDeleteBlocked, dependent)
	}
	if !errors.Is(err, sql.ErrNoRows) {
		return err
	}
	// OCR 缺陷 36: 删除路径此前同样不校验影响行数。任务行已被 FOR UPDATE 锁住，
	// archived_at 若与归档状态不一致（例如并发的恢复已把它清空），DELETE 会命中 0 行，
	// 但下面仍无条件删除 exploration 并提交 —— 既可能删掉仍存活任务的探索数据，
	// 又向调用方返回成功。0 行说明状态不是预期的「已归档」，按状态错误拒绝。
	res, err := tx.Exec(`DELETE FROM tasks WHERE id=$1 AND archived_at IS NOT NULL`, taskID)
	if err != nil {
		return err
	}
	if n, err := res.RowsAffected(); err != nil {
		return err
	} else if n != 1 {
		return fmt.Errorf("%w: task %d is not in an archived state (deleted %d rows)", ErrTaskArchiveState, taskID, n)
	}
	// exploration_id 取自上一步的 tasks 行；若对应探索有在途引用（异常数据），
	// 这里删 0 行同样不该被当成删除成功。
	res, err = tx.Exec(`DELETE FROM explorations WHERE id=$1`, expID)
	if err != nil {
		return err
	}
	if n, err := res.RowsAffected(); err != nil {
		return err
	} else if n != 1 {
		return fmt.Errorf("%w: exploration %d for task %d not deleted (%d rows)", ErrTaskArchiveState, expID, taskID, n)
	}
	if err := tx.Commit(); err != nil {
		return err
	}
	// 删除把归档行与冷任务一起从可见集合移除。指纹同样会变，显式失效是冗余的
	// 第二重保险（进程内；多实例下其他实例靠指纹兜住）。
	InvalidateArchivedTaskAggregatesCache()
	return nil
}

// ArchivedAggregateStats returns compact summaries used by global dashboards so
// cold data does not disappear from historical totals.
func (d *DB) ArchivedAggregateStats() ([]json.RawMessage, error) {
	rows, err := d.Query(`SELECT archive.aggregate_stats
FROM task_archives archive
JOIN tasks task ON task.id=archive.task_id
WHERE task.archived_at IS NOT NULL`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []json.RawMessage
	for rows.Next() {
		var raw json.RawMessage
		if err := rows.Scan(&raw); err != nil {
			return nil, err
		}
		out = append(out, raw)
	}
	return out, rows.Err()
}
