package db

import (
	"context"
	"strings"
	"testing"
)

// TestF154EnsureLLMUsageCreatesTSIndex 证明 F154 的索引真的由 EnsureLLMUsageTable
// 建出来、重复执行幂等、且对 ts 范围查询可用（索引存在但不可用才是真缺陷）。
// 生产规模下的 92x 已在隔离库实测，见 db/llm_usage.go 里该索引上的注释。
func TestF154EnsureLLMUsageCreatesTSIndex(t *testing.T) {
	d, err := Open(testDSN(t))
	if err != nil {
		f178DBUnavailable(t, err)
	}
	t.Cleanup(func() { d.Close() })
	if err := d.EnsureLLMUsageTable(); err != nil {
		t.Fatal(err)
	}
	var def string
	if err := d.QueryRow(`SELECT pg_get_indexdef(c.oid) FROM pg_class c JOIN pg_namespace n ON n.oid=c.relnamespace
		WHERE c.relname='idx_llm_usage_ts' AND n.nspname=current_schema()`).Scan(&def); err != nil {
		t.Fatalf("idx_llm_usage_ts 未创建: %v", err)
	}
	t.Logf("index def: %s", def)
	if !strings.Contains(def, "(ts DESC)") {
		t.Errorf("索引定义不是 (ts DESC): %s", def)
	}
	// 幂等：重复执行不得报错、不得重复建。
	for i := 0; i < 3; i++ {
		if err := d.EnsureLLMUsageTable(); err != nil {
			t.Fatalf("re-apply #%d failed: %v", i, err)
		}
	}
	var n int
	if err := d.QueryRow(`SELECT count(*) FROM pg_class c JOIN pg_namespace n ON n.oid=c.relnamespace
		WHERE c.relname='idx_llm_usage_ts' AND n.nspname=current_schema()`).Scan(&n); err != nil {
		t.Fatal(err)
	}
	if n != 1 {
		t.Fatalf("idx_llm_usage_ts 应恰好 1 个，实际 %d", n)
	}

	// 计划可用性：共享测试库的 llm_usage 只有几行，planner 选 Seq Scan 是**正确**
	// 决策（小表全扫更便宜），所以这里不断言「生产会选索引」，而是用
	// enable_seqscan=off 证明该索引对 ts 范围查询确实可用。
	conn, err := d.Conn(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	if _, err := conn.ExecContext(context.Background(), `SET enable_seqscan=off`); err != nil {
		t.Fatal(err)
	}
	var forced strings.Builder
	rows, err := conn.QueryContext(context.Background(),
		`EXPLAIN (COSTS OFF) SELECT count(*) FROM llm_usage WHERE ts > now()-interval '3 min'`)
	if err != nil {
		t.Fatal(err)
	}
	for rows.Next() {
		var line string
		if err := rows.Scan(&line); err != nil {
			rows.Close()
			t.Fatal(err)
		}
		forced.WriteString(line)
		forced.WriteString("\n")
	}
	rows.Close()
	t.Logf("plan (enable_seqscan=off):\n%s", forced.String())
	if !strings.Contains(forced.String(), "idx_llm_usage_ts") {
		t.Errorf("ts 范围查询无法使用 idx_llm_usage_ts:\n%s", forced.String())
	}
}
