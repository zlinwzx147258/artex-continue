package db

import (
	"database/sql"
	"errors"
	"fmt"
	"log"
	"math"
	"sort"
	"strconv"
	"time"
)

// LLMUsage is one lightweight LLM-call metering row — the always-on usage ledger,
// distinct from llm_records (which stores full request/response bodies and is a
// gated debug feature). One row per completion call, written on both success and
// error, so token accounting is complete even for interrupted/failed runs. Carries
// only the dimensions needed to slice token spend (model / profile / task / agent),
// never any prompt or response content.
type LLMUsage struct {
	TaskID        string `json:"task_id"`        // task registry id (matches llm_records.task_id)
	ExplorationID int64  `json:"exploration_id"` // exploration id parsed from the session (0 = unknown/non-task)
	Worker        string `json:"worker"`         // agent lane: worker / planner / mainagent / goals
	Model         string `json:"model"`
	ProfileName   string `json:"profile_name"`
	LatencyMs     int    `json:"latency_ms"`
	InputTokens   int    `json:"input_tokens"`
	OutputTokens  int    `json:"output_tokens"`
	CacheRead     int    `json:"cache_read"`
	CacheWrite    int    `json:"cache_write"`
	Status        string `json:"status"` // ok | error
}

const llmUsageSchema = `
CREATE TABLE IF NOT EXISTS llm_usage (
    id             BIGSERIAL PRIMARY KEY,
    ts             TIMESTAMPTZ NOT NULL DEFAULT now(),
    task_id        TEXT,
    exploration_id BIGINT,
    worker         TEXT,
    model          TEXT,
    profile_name   TEXT,
    latency_ms     INTEGER,
    input_tokens   INTEGER NOT NULL DEFAULT 0,
    output_tokens  INTEGER NOT NULL DEFAULT 0,
    cache_read     INTEGER NOT NULL DEFAULT 0,
    cache_write    INTEGER NOT NULL DEFAULT 0,
    status         TEXT
);
-- perf(F177): idx_llm_usage_task(task_id) is deliberately NOT created any more.
-- It was a strict prefix of idx_llm_usage_model(task_id, model) below, so every
-- plan that could use it can use the superset index — and better: R119's A/B on
-- an isolation replica (285,327 rows, production-like ts distribution) measured
-- the (task_id) only plan at Bitmap Index Scan / 5.689 ms versus the surviving
-- (task_id,model) plan at Index Only Scan / Heap Fetches 0 / 4.114 ms, i.e. the
-- prefix index was not merely redundant but strictly slower. Structural proof of
-- the prefix relation (indkey 3 vs 3 6, indclass 3126 vs 3126 3126, indcollation
-- 100 vs 100 100, indpred/indexprs both NULL), zero pg_constraint rows depending
-- on either index, and indisunique false on both. Dropping it saves 2,184 kB and
-- removes one index write from every INSERT into this always-on ledger.
-- Existing deployments are cleaned up by dropRedundantLLMUsageIndex below.
CREATE INDEX IF NOT EXISTS idx_llm_usage_model ON llm_usage(task_id, model);
CREATE INDEX IF NOT EXISTS idx_llm_usage_exp   ON llm_usage(exploration_id);
-- perf(R97): the dashboard's token views scan this ledger by ts — UsageDaily
-- (db/llm_usage.go, ?days= clamped to 1..3650) and JudgeUsageStats' daily
-- series — and neither could use any index, because ts had none: the two
-- indexed lookups above are both covered by secondary indexes with idx_scan=0,
-- while every ts range fell through to a seq scan of the whole ledger.
--
-- Measured on an isolation replica sized to production (artex_fork_test,
-- f154lock schema, 265k rows / 3,534 heap pages / 39 MB — production is 3,544
-- pages / 30 MB): R97's count(*) WHERE ts > now()-'3 min' went 4.416 ms /
-- Parallel Seq Scan -> 0.021 ms / Index Only Scan (this is R97's 92x, whose
-- 4.498 -> 0.049 ms was measured at 90k rows; the ratio grows with the table).
-- The real dashboard query (UsageDaily days=1) went 15.969 ms -> 2.039 ms and
-- switched to a Bitmap Index Scan on this index.
--
-- Deliberately NOT CREATE INDEX CONCURRENTLY, even though the index is
-- created at startup on a live production table:
--   * The startup bootstrap Execs the whole schema as ONE multi-statement
--     simple-protocol statement, which pgx wraps in an implicit transaction.
--     CONCURRENTLY is illegal there — verified on PG 18.7 in the isolation
--     database: a multi-statement run of CREATE INDEX CONCURRENTLY plus a
--     following SELECT => ERROR: CREATE
--     INDEX CONCURRENTLY cannot run inside a transaction block (SQLSTATE
--     25001). F126 reached the same conclusion for schema.sql (§4: "(a) 全部
--     改成 CONCURRENTLY 在当前架构下直接不可行").
--   * The plain form is cheap enough not to need it: building it on the
--     production-sized replica took 154.8 ms (1,952 kB), and on a re-apply the
--     statement is a no-op that still *requests* AccessExclusiveLock but holds
--     it for only ~0.3-0.5 ms (measured), i.e. bounded by the request rather
--     than by a build.
--   * CREATE INDEX IF NOT EXISTS also errors out ("relation ... does not exist")
--     when evaluated before the table exists, which is why this belongs in this
--     table's own bootstrap string and not in db/schema.sql (llm_usage is not
--     part of schema.sql — see llmrec/testmain_test.go).
-- Operators who want a zero-blocking build on an existing large deployment can
-- run CREATE INDEX CONCURRENTLY IF NOT EXISTS idx_llm_usage_ts by hand first,
-- exactly as F126 §5 recommends; the guard below then no-ops.
CREATE INDEX IF NOT EXISTS idx_llm_usage_ts    ON llm_usage(ts DESC);
`

// EnsureLLMUsageTable creates the llm_usage metering table if it does not exist.
func (d *DB) EnsureLLMUsageTable() error {
	tx, err := d.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback() //nolint:errcheck
	if err := coordinateWithSchemaMigration(tx); err != nil {
		return err
	}
	if _, err := tx.Exec(llmUsageSchema); err != nil {
		return err
	}
	// After the CREATEs, never before: a fresh database simply never gets the
	// redundant index, and an existing one loses it here.
	if err := dropRedundantLLMUsageIndex(tx); err != nil {
		return err
	}
	return tx.Commit()
}

// llmUsageRedundantIndex is the (task_id) index superseded by idx_llm_usage_model
// (task_id, model); see the reasoning on llmUsageSchema. Kept as a named constant
// so the removal path and its test cannot drift apart.
const llmUsageRedundantIndex = "idx_llm_usage_task"

// dropRedundantLLMUsageIndex removes llmUsageRedundantIndex from pre-existing
// deployments, where a previous bootstrap created it. New databases never have
// it, so this is a no-op there.
//
// Deliberately a plain DROP INDEX, not CONCURRENTLY: EnsureLLMUsageTable Execs the
// whole schema as one multi-statement simple-protocol statement that pgx wraps in
// an implicit transaction, and DROP INDEX CONCURRENTLY is illegal there (SQLSTATE
// 25001 — the same constraint F154 hit for CREATE INDEX). The blocking cost is
// bounded by the request, not by a build: production llm_usage is ~28 万 rows with
// a ~2.1 MB index, so the AccessExclusiveLock is held for a few hundred ms at most
// — acceptable, and it happens once, at startup, before serving traffic.
//
// Safety gate: an index that backs a UNIQUE/PRIMARY KEY constraint, or that is the
// table's REPLICA IDENTITY, cannot be dropped, and blindly trying would abort the
// whole bootstrap instead of failing this one cleanup. Production was verified to
// have zero pg_constraint rows pointing at this index, indisunique=false and
// indisreplident=false, but the filter below keeps that assumption honest on any
// other deployment rather than turning it into a startup failure.
//
// F191/R146: "keeps that assumption honest on any other deployment" was not true
// of the earlier filter, which matched on relname + current_schema() only. R146
// created three same-named indexes — on a different table, UNIQUE without a
// constraint, and partial (WHERE status='error') — and all three were dropped.
// Identity is now four catalog facts (this table, non-unique, non-partial, not a
// constraint/replident index), and the DROP targets the schema-qualified name of
// the row that passed them.
func dropRedundantLLMUsageIndex(tx *sql.Tx) error {
	var (
		sizeBytes int64
		// targetName is the schema-qualified name of the ONE object this call
		// inspected, quoted by format('%I.%I') from the catalogs. The DROP below
		// uses it instead of the bare constant so "the index I judged safe" and
		// "the index I drop" are provably the same object, even if some other
		// schema holds a same-named index reachable through a different
		// search_path.
		targetName string
	)
	// F191 (R146): the name alone was never a sufficient identity for a destructive
	// statement — R146 built three same-named indexes and all three were dropped:
	// one hanging off a different table, one UNIQUE (no backing constraint), one
	// partial. Each of those is a real object with different semantics, so the gate
	// now also pins the three pg_index properties that make the constant name mean
	// what F177 assumed:
	//   i.indrelid = llm_usage   — it must index THIS table, not a namesake index
	//                              on some other table in the same schema;
	//   NOT i.indisunique        — a UNIQUE index has uniqueness semantics of its
	//                              own; DROP would silently allow duplicates;
	//   i.indpred IS NULL        — a partial index covers a different row set.
	// llm_usage is resolved through to_regclass rather than 'llm_usage'::regclass:
	// this runs right after the CREATEs in EnsureLLMUsageTable, so the table does
	// exist, but ::regclass would raise "relation does not exist" (aborting the
	// whole bootstrap) if that ever stopped holding, whereas to_regclass returns
	// NULL — the comparison then matches nothing and the call no-ops, which is
	// exactly the "nothing we recognize, change nothing" behaviour this cleanup
	// wants. The schema is spelled out from current_schema() so the comparison
	// cannot be redirected by a search_path that differs from the one used for the
	// index's namespace filter below.
	err := tx.QueryRow(`
SELECT pg_relation_size(i.indexrelid), format('%I.%I', n.nspname, c.relname)
FROM pg_index i
JOIN pg_class c ON c.oid = i.indexrelid
JOIN pg_namespace n ON n.oid = c.relnamespace
WHERE c.relname = $1 AND n.nspname = current_schema()
  AND i.indrelid = to_regclass(quote_ident(current_schema()) || '.llm_usage')
  AND NOT i.indisunique
  AND i.indpred IS NULL
  AND NOT i.indisreplident
  AND NOT EXISTS (SELECT 1 FROM pg_constraint k WHERE k.conindid = i.indexrelid)`,
		llmUsageRedundantIndex).Scan(&sizeBytes, &targetName)
	if errors.Is(err, sql.ErrNoRows) {
		// Fresh database, or already cleaned up by an earlier start.
		return nil
	}
	if err != nil {
		return fmt.Errorf("inspect redundant index %s: %w", llmUsageRedundantIndex, err)
	}
	// Log before dropping so the change is traceable in the server log even if the
	// subsequent statement fails and the transaction rolls back.
	log.Printf("[db] 删除冗余索引 %s（%s）：它是 idx_llm_usage_model(task_id,model) 的严格前缀，"+
		"R119 隔离库 A/B 证明超集索引覆盖且更快（4.114 ms vs 5.689 ms）",
		targetName, pgSizePretty(sizeBytes))
	// targetName came from the catalog row that just passed every gate above and is
	// quoted by format('%I.%I'), so this drops precisely the inspected index and
	// nothing that merely shares its name.
	if _, err := tx.Exec(`DROP INDEX IF EXISTS ` + targetName); err != nil {
		return fmt.Errorf("drop redundant index %s: %w", llmUsageRedundantIndex, err)
	}
	return nil
}

// pgSizePretty renders a byte count the way pg_size_pretty does, so the startup
// log reads like the psql output operators compare it against. Only the units this
// index can plausibly land in are handled.
func pgSizePretty(bytes int64) string {
	const unit = 1024
	if bytes < unit {
		return strconv.FormatInt(bytes, 10) + " bytes"
	}
	div, exp := int64(unit), 0
	for n := bytes / unit; n >= unit && exp < 3; n /= unit {
		div *= unit
		exp++
	}
	return fmt.Sprintf("%.0f %cB", float64(bytes)/float64(div), "kMGTPE"[exp])
}

// InsertLLMUsage appends one metering row. Best-effort: callers log and continue on
// error (a lost metering row must never break the LLM call).
//
// F275: "best-effort" now means "spooled when PostgreSQL is unreachable", not
// "lost". R339 measured 3 lost llm_usage rows in one 52-minute outage; this is the
// billing ledger, so a silent gap is the one thing it must not have.
func (d *DB) InsertLLMUsage(u *LLMUsage) error {
	var expID any
	if u.ExplorationID > 0 {
		expID = u.ExplorationID
	}
	_, err := d.Exec(`
INSERT INTO llm_usage(task_id, exploration_id, worker, model, profile_name, latency_ms, input_tokens, output_tokens, cache_read, cache_write, status)
VALUES (NULLIF($1,''),$2,NULLIF($3,''),NULLIF($4,''),NULLIF($5,''),$6,$7,$8,$9,$10,$11)`,
		u.TaskID, expID, u.Worker, u.Model, u.ProfileName,
		u.LatencyMs, u.InputTokens, u.OutputTokens, u.CacheRead, u.CacheWrite, u.Status)
	if err != nil && IsUnavailable(err) {
		if handled, _ := d.deferWrite(spoolTypLLMUsage, spoolKey(spoolTypLLMUsage), u); handled {
			return nil // 已转存 spool，PG 恢复后重放
		}
	}
	return err
}

// TokenByModel aggregates a task's LLM token usage grouped by model, most-used
// first, from the always-on llm_usage ledger. taskID is the task registry id.
// Accurate even with per-agent model bindings, pool rotation/failover, and
// interrupted runs, since every call (success or error) is metered.
func (d *DB) TokenByModel(taskID string) ([]ModelTokenStat, error) {
	// perf: the task filter must stay sargable. Wrapping the column —
	// COALESCE(task_id,'') = $1 — cannot use idx_llm_usage_model and forces a seq
	// scan of the append-only ledger, which only gets slower as it grows.
	// InsertLLMUsage stores an empty task id as NULL (NULLIF($1,'')), so
	// `task_id = $1` already matches every row that carries a non-empty id; the
	// empty-string arm only covers rows written by a caller that skips that helper.
	rows, err := d.Query(`
SELECT COALESCE(NULLIF(model,''),'(unknown)') AS model, COUNT(*) AS calls,
       COALESCE(SUM(input_tokens),0), COALESCE(SUM(output_tokens),0),
       COALESCE(SUM(cache_read),0), COALESCE(SUM(cache_write),0)
FROM llm_usage
WHERE task_id = $1 OR ($1 = '' AND task_id IS NULL)
GROUP BY COALESCE(NULLIF(model,''),'(unknown)')
ORDER BY SUM(input_tokens) + SUM(output_tokens) DESC, model`, taskID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []ModelTokenStat{}
	for rows.Next() {
		var m ModelTokenStat
		if err := rows.Scan(&m.Model, &m.Calls, &m.InputTokens, &m.OutputTokens,
			&m.CacheReadTokens, &m.CacheWriteTokens); err != nil {
			return nil, err
		}
		out = append(out, m)
	}
	return out, rows.Err()
}

// WorkerUsage aggregates LLM token spend and cache hit rate for one agent lane
// (e.g. worker, planner, mainagent, goals, compactor, judge, btw).
// CacheHitRate is expressed as a percentage in [0, 100] rounded to 1 decimal
// place (cache_read_tokens / input_tokens * 100, or 0 when input_tokens <= 0).
type WorkerUsage struct {
	Worker           string  `json:"worker"`
	Calls            int     `json:"calls"`
	InputTokens      int     `json:"input_tokens"`
	OutputTokens     int     `json:"output_tokens"`
	CacheReadTokens  int     `json:"cache_read_tokens"`
	CacheWriteTokens int     `json:"cache_write_tokens"`
	CacheHitRate     float64 `json:"cache_hit_rate"`
}

// CacheHitRatePct computes cache hit rate as a percentage in [0, 100] rounded
// to 1 decimal place (e.g. 98.6 for 98.6%). Returns 0 when inputTokens <= 0.
func CacheHitRatePct(cacheReadTokens, inputTokens int) float64 {
	if inputTokens <= 0 || cacheReadTokens <= 0 {
		return 0
	}
	pct := (float64(cacheReadTokens) / float64(inputTokens)) * 100
	if pct > 100 {
		pct = 100
	}
	return math.Round(pct*10) / 10
}

// TokenByWorker aggregates a task's LLM token usage and cache hit rate grouped
// by agent lane (worker), most-used first, from the always-on llm_usage ledger.
// Uses the same sargable task_id predicate as TokenByModel so idx_llm_usage_model
// serves the task lookup without a full ledger scan.
func (d *DB) TokenByWorker(taskID string) ([]WorkerUsage, error) {
	rows, err := d.Query(`
SELECT COALESCE(NULLIF(worker,''),'(unknown)') AS lane, COUNT(*) AS calls,
       COALESCE(SUM(input_tokens),0), COALESCE(SUM(output_tokens),0),
       COALESCE(SUM(cache_read),0), COALESCE(SUM(cache_write),0)
FROM llm_usage
WHERE task_id = $1 OR ($1 = '' AND task_id IS NULL)
GROUP BY COALESCE(NULLIF(worker,''),'(unknown)')
ORDER BY SUM(input_tokens) + SUM(output_tokens) DESC, lane ASC`, taskID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	return scanWorkerUsageRows(rows)
}

// UsageByWorker returns global token spend and cache hit rate grouped by agent
// lane (worker), most-used first, from the live llm_usage ledger.
func (d *DB) UsageByWorker() ([]WorkerUsage, error) {
	rows, err := d.Query(`
SELECT COALESCE(NULLIF(worker,''),'(unknown)') AS lane, COUNT(*) AS calls,
       COALESCE(SUM(input_tokens),0), COALESCE(SUM(output_tokens),0),
       COALESCE(SUM(cache_read),0), COALESCE(SUM(cache_write),0)
FROM llm_usage
GROUP BY COALESCE(NULLIF(worker,''),'(unknown)')
ORDER BY SUM(input_tokens) + SUM(output_tokens) DESC, lane ASC`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	return scanWorkerUsageRows(rows)
}

func scanWorkerUsageRows(rows *sql.Rows) ([]WorkerUsage, error) {
	out := []WorkerUsage{}
	for rows.Next() {
		var w WorkerUsage
		if err := rows.Scan(&w.Worker, &w.Calls, &w.InputTokens, &w.OutputTokens,
			&w.CacheReadTokens, &w.CacheWriteTokens); err != nil {
			return nil, err
		}
		w.CacheHitRate = CacheHitRatePct(w.CacheReadTokens, w.InputTokens)
		out = append(out, w)
	}
	return out, rows.Err()
}

// ProfileUsage aggregates the whole ledger's token spend for one LLM profile
// (global, all tasks). Powers the dashboard's per-profile token card (new source).
type ProfileUsage struct {
	ProfileName      string `json:"profile_name"`
	Calls            int    `json:"calls"`
	Tasks            int    `json:"tasks"`
	InputTokens      int    `json:"input_tokens"`
	OutputTokens     int    `json:"output_tokens"`
	CacheReadTokens  int    `json:"cache_read_tokens"`
	CacheWriteTokens int    `json:"cache_write_tokens"`
}

// UsageByProfile returns global token spend grouped by profile name, most-used
// first. profile_name may be empty for calls made on env/non-persisted configs.
func (d *DB) UsageByProfile() ([]ProfileUsage, error) {
	rows, err := d.Query(`
SELECT COALESCE(profile_name,'') AS profile_name, COUNT(*) AS calls,
       COUNT(DISTINCT task_id) AS tasks,
       COALESCE(SUM(input_tokens),0), COALESCE(SUM(output_tokens),0),
       COALESCE(SUM(cache_read),0), COALESCE(SUM(cache_write),0)
FROM llm_usage
GROUP BY profile_name
ORDER BY SUM(input_tokens) + SUM(output_tokens) DESC`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []ProfileUsage{}
	for rows.Next() {
		var p ProfileUsage
		if err := rows.Scan(&p.ProfileName, &p.Calls, &p.Tasks,
			&p.InputTokens, &p.OutputTokens, &p.CacheReadTokens, &p.CacheWriteTokens); err != nil {
			return nil, err
		}
		out = append(out, p)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	archived, err := d.archivedTaskAggregates()
	if err != nil {
		return nil, err
	}
	byName := make(map[string]ProfileUsage, len(out))
	for _, current := range out {
		byName[current.ProfileName] = current
	}
	for _, aggregate := range archived {
		for _, cold := range aggregate.TokenProfiles {
			current := byName[cold.ProfileName]
			current.ProfileName = cold.ProfileName
			current.Calls += cold.Calls
			current.Tasks += cold.Tasks
			current.InputTokens += cold.InputTokens
			current.OutputTokens += cold.OutputTokens
			current.CacheReadTokens += cold.CacheReadTokens
			current.CacheWriteTokens += cold.CacheWriteTokens
			byName[cold.ProfileName] = current
		}
	}
	out = out[:0]
	for _, current := range byName {
		out = append(out, current)
	}
	sort.Slice(out, func(i, j int) bool {
		left := out[i].InputTokens + out[i].OutputTokens
		right := out[j].InputTokens + out[j].OutputTokens
		if left != right {
			return left > right
		}
		return out[i].ProfileName < out[j].ProfileName
	})
	return out, nil
}

// ProfileDayUsage is one (profile, UTC calendar day) token bucket for the daily
// chart. Unlike the activity-based chart, ts is the real call time, so this is
// actual per-day consumption rather than tokens bucketed by task creation date.
type ProfileDayUsage struct {
	ProfileName     string `json:"profile_name"`
	Date            string `json:"date"` // YYYY-MM-DD (UTC)
	InputTokens     int    `json:"input_tokens"`
	OutputTokens    int    `json:"output_tokens"`
	CacheReadTokens int    `json:"cache_read_tokens"`
}

// UsageDaily returns per-(profile, day) token buckets for the past `days` days
// (default 365 when days<=0), so the dashboard can slice by profile + range.
func (d *DB) UsageDaily(days int) ([]ProfileDayUsage, error) {
	if days <= 0 {
		days = 365
	}
	rows, err := d.Query(`
SELECT COALESCE(profile_name,'') AS profile_name,
       to_char(ts AT TIME ZONE 'UTC', 'YYYY-MM-DD') AS day,
       COALESCE(SUM(input_tokens),0), COALESCE(SUM(output_tokens),0), COALESCE(SUM(cache_read),0)
FROM llm_usage
WHERE ts >= now() - ($1 * interval '1 day')
GROUP BY profile_name, day
ORDER BY day`, days)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []ProfileDayUsage{}
	for rows.Next() {
		var p ProfileDayUsage
		if err := rows.Scan(&p.ProfileName, &p.Date, &p.InputTokens, &p.OutputTokens, &p.CacheReadTokens); err != nil {
			return nil, err
		}
		out = append(out, p)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	archived, err := d.archivedTaskAggregates()
	if err != nil {
		return nil, err
	}
	cutoff := time.Now().UTC().AddDate(0, 0, -days).Format("2006-01-02")
	byKey := make(map[string]ProfileDayUsage, len(out))
	for _, current := range out {
		byKey[current.ProfileName+"\x00"+current.Date] = current
	}
	for _, aggregate := range archived {
		for _, cold := range aggregate.TokenDaily {
			if cold.Date < cutoff {
				continue
			}
			key := cold.ProfileName + "\x00" + cold.Date
			current := byKey[key]
			current.ProfileName = cold.ProfileName
			current.Date = cold.Date
			current.InputTokens += cold.InputTokens
			current.OutputTokens += cold.OutputTokens
			current.CacheReadTokens += cold.CacheReadTokens
			byKey[key] = current
		}
	}
	out = out[:0]
	for _, current := range byKey {
		out = append(out, current)
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].Date != out[j].Date {
			return out[i].Date < out[j].Date
		}
		return out[i].ProfileName < out[j].ProfileName
	})
	return out, nil
}

// JudgeDayUsage is one UTC-day token bucket for the intercept fallback judge,
// for the config page's recent-spend sparkline.
type JudgeDayUsage struct {
	Date         string `json:"date"` // YYYY-MM-DD (UTC)
	Calls        int    `json:"calls"`
	InputTokens  int    `json:"input_tokens"`
	OutputTokens int    `json:"output_tokens"`
}

// JudgeUsage is the cumulative token spend of the intercept fallback judge
// (worker='judge' rows in the always-on ledger), plus a recent daily series.
type JudgeUsage struct {
	Calls            int             `json:"calls"`
	InputTokens      int             `json:"input_tokens"`
	OutputTokens     int             `json:"output_tokens"`
	CacheReadTokens  int             `json:"cache_read_tokens"`
	CacheWriteTokens int             `json:"cache_write_tokens"`
	Daily            []JudgeDayUsage `json:"daily"`
}

// JudgeUsageStats returns the fallback judge's all-time token totals and a
// per-day series over the past `days` days (default 30). Sourced from the
// always-on llm_usage ledger, so it is accurate across pool rotation and
// interrupted/failed judge calls. days only bounds the daily series; totals are
// all-time.
func (d *DB) JudgeUsageStats(days int) (JudgeUsage, error) {
	if days <= 0 {
		days = 30
	}
	var u JudgeUsage
	err := d.QueryRow(`
SELECT COUNT(*), COALESCE(SUM(input_tokens),0), COALESCE(SUM(output_tokens),0),
       COALESCE(SUM(cache_read),0), COALESCE(SUM(cache_write),0)
FROM llm_usage
WHERE worker = 'judge'`).Scan(&u.Calls, &u.InputTokens, &u.OutputTokens,
		&u.CacheReadTokens, &u.CacheWriteTokens)
	if err != nil {
		return JudgeUsage{}, err
	}
	rows, err := d.Query(`
SELECT to_char(ts AT TIME ZONE 'UTC', 'YYYY-MM-DD') AS day,
       COUNT(*), COALESCE(SUM(input_tokens),0), COALESCE(SUM(output_tokens),0)
FROM llm_usage
WHERE worker = 'judge' AND ts >= now() - ($1 * interval '1 day')
GROUP BY day
ORDER BY day`, days)
	if err != nil {
		return JudgeUsage{}, err
	}
	defer rows.Close()
	u.Daily = []JudgeDayUsage{}
	for rows.Next() {
		var day JudgeDayUsage
		if err := rows.Scan(&day.Date, &day.Calls, &day.InputTokens, &day.OutputTokens); err != nil {
			return JudgeUsage{}, err
		}
		u.Daily = append(u.Daily, day)
	}
	if err := rows.Err(); err != nil {
		return JudgeUsage{}, err
	}
	return u, nil
}

// ParseExpID turns the exploration-id segment parsed from a session string into an
// int64 (0 when empty/non-numeric, e.g. chat sessions keyed by conversation id).
func ParseExpID(s string) int64 {
	n, err := strconv.ParseInt(s, 10, 64)
	if err != nil || n < 0 {
		return 0
	}
	return n
}
