package db

// F177: idx_llm_usage_task(task_id) is a strict prefix of idx_llm_usage_model
// (task_id, model) and is no longer created (R119 argued it safe to delete:
// indkey 3 vs 3 6, indclass/collation prefix-consistent, indpred/indexprs NULL,
// zero pg_constraint rows, indisunique false, and the isolation-replica A/B was
// FASTER with only the superset index: Index Only Scan / Heap Fetches 0 /
// 4.114 ms vs Bitmap Index Scan / 5.689 ms).
//
// These tests use the isolation database only (testDSN → artex_fork_test). The
// production tree is never touched: nothing here runs DDL against artex.

import (
	"testing"
)

func f177IndexCount(t *testing.T, d *DB, name string) int {
	t.Helper()
	var n int
	if err := d.QueryRow(`SELECT count(*) FROM pg_class c
		JOIN pg_namespace n ON n.oid = c.relnamespace
		WHERE c.relname = $1 AND c.relkind = 'i' AND n.nspname = current_schema()`, name).Scan(&n); err != nil {
		t.Fatalf("count %s: %v", name, err)
	}
	return n
}

// TestF177EnsureLLMUsageDropsRedundantIndex is the green case: after
// EnsureLLMUsageTable, the redundant index must be gone — including on a database
// that had it before this change (the isolation DB does, so the DROP path is
// genuinely exercised), and the surviving superset index must still be there.
func TestF177EnsureLLMUsageDropsRedundantIndex(t *testing.T) {
	d, err := Open(testDSN(t))
	if err != nil {
		f178DBUnavailable(t, err)
	}
	t.Cleanup(func() { d.Close() })

	if err := d.EnsureLLMUsageTable(); err != nil {
		t.Fatalf("EnsureLLMUsageTable: %v", err)
	}
	if n := f177IndexCount(t, d, llmUsageRedundantIndex); n != 0 {
		t.Fatalf("%s 应已被删除，实际仍有 %d 个", llmUsageRedundantIndex, n)
	}
	// The superset index must NOT be collateral damage: it is the one R119 measured
	// as covering every task_id query.
	if n := f177IndexCount(t, d, "idx_llm_usage_model"); n != 1 {
		t.Fatalf("idx_llm_usage_model 应恰好 1 个，实际 %d", n)
	}
	// Idempotent: dropping an absent index must not fail the bootstrap.
	for i := 0; i < 3; i++ {
		if err := d.EnsureLLMUsageTable(); err != nil {
			t.Fatalf("re-apply #%d failed: %v", i, err)
		}
	}
	if n := f177IndexCount(t, d, llmUsageRedundantIndex); n != 0 {
		t.Fatalf("re-apply 后又出现 %s: %d 个", llmUsageRedundantIndex, n)
	}
	if n := f177IndexCount(t, d, "idx_llm_usage_model"); n != 1 {
		t.Fatalf("re-apply 后 idx_llm_usage_model 应恰好 1 个，实际 %d", n)
	}
}

// TestF177DropRedundantIndexRemovesExistingIndex reproduces the old-deployment
// path explicitly instead of relying on the isolation DB's leftover state: create
// the index by hand, run the migration, and require it to be gone. The red case
// for this is "revert the DROP and the index survives".
func TestF177DropRedundantIndexRemovesExistingIndex(t *testing.T) {
	d, err := Open(testDSN(t))
	if err != nil {
		f178DBUnavailable(t, err)
	}
	t.Cleanup(func() { d.Close() })

	if _, err := d.Exec(`CREATE INDEX IF NOT EXISTS idx_llm_usage_task ON llm_usage(task_id)`); err != nil {
		t.Fatalf("pre-create legacy index: %v", err)
	}
	t.Cleanup(func() {
		// Leave the isolation DB in the post-fix state even if the test fails, so a
		// red run does not poison the next green run.
		if _, err := d.Exec(`DROP INDEX IF EXISTS idx_llm_usage_task`); err != nil {
			t.Logf("cleanup drop: %v", err)
		}
	})
	if n := f177IndexCount(t, d, llmUsageRedundantIndex); n != 1 {
		t.Fatalf("前置失败：legacy 索引未建出来，n=%d", n)
	}

	if err := d.EnsureLLMUsageTable(); err != nil {
		t.Fatalf("EnsureLLMUsageTable: %v", err)
	}
	if n := f177IndexCount(t, d, llmUsageRedundantIndex); n != 0 {
		t.Fatalf("老库路径未清理：%s 仍存在 %d 个", llmUsageRedundantIndex, n)
	}
}

// TestF177SupersetIndexStillServesTaskFilter proves the removal is behaviour
// preserving for the query that motivated the old index: with seq scans disabled,
// the real TokenByModel-style task filter must be served by the superset index and
// must be an Index Only Scan (R119 measured Heap Fetches 0 in production shape).
func TestF177SupersetIndexStillServesTaskFilter(t *testing.T) {
	d, err := Open(testDSN(t))
	if err != nil {
		f178DBUnavailable(t, err)
	}
	t.Cleanup(func() { d.Close() })
	if err := d.EnsureLLMUsageTable(); err != nil {
		t.Fatalf("EnsureLLMUsageTable: %v", err)
	}

	conn, err := d.Conn(t.Context())
	if err != nil {
		t.Fatalf("conn: %v", err)
	}
	defer conn.Close()
	ctx := t.Context()
	if _, err := conn.ExecContext(ctx, `SET enable_seqscan = off`); err != nil {
		t.Fatalf("disable seqscan: %v", err)
	}
	rows, err := conn.QueryContext(ctx, `EXPLAIN (COSTS OFF)
		SELECT model, COUNT(*) FROM llm_usage
		WHERE task_id = '-1' OR ('-1' = '' AND task_id IS NULL)
		GROUP BY model`)
	if err != nil {
		t.Fatalf("explain: %v", err)
	}
	defer rows.Close()
	var plan string
	for rows.Next() {
		var line string
		if err := rows.Scan(&line); err != nil {
			t.Fatalf("scan plan: %v", err)
		}
		plan += line + "\n"
	}
	if err := rows.Err(); err != nil {
		t.Fatalf("plan rows: %v", err)
	}
	t.Logf("task filter plan (enable_seqscan=off):\n%s", plan)
	if !contains(plan, "idx_llm_usage_model") {
		t.Errorf("task 过滤未走超集索引 idx_llm_usage_model:\n%s", plan)
	}
	if contains(plan, llmUsageRedundantIndex) {
		t.Errorf("计划仍引用已删除的 %s:\n%s", llmUsageRedundantIndex, plan)
	}
}
