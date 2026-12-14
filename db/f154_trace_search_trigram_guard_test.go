package db

import (
	"os"
	"strings"
	"testing"
)

// explorationGoSrc 是 db/exploration.go 的源码文本。守卫是「拼进 SQL 的谓词」，
// 没有可断言的常量，所以这里按源码文本做形状断言（与 f131/f132 对 schemaSQL 的
// 做法同类：把「不许回退的形状」钉成纯 Go 不变量，不需要数据库）。
var explorationGoSrc = func() string {
	b, err := os.ReadFile("exploration.go")
	if err != nil {
		return ""
	}
	return string(b)
}()

// =====================================================================
// F154 · search_task_worker_traces 的 q 最小长度守卫（R97 候选 C）
//
// R97 实测（隔离库，503k 行 / 575 MB）：activity 上的两个 trigram GIN 索引
// （idx_act_summary_trgm 141 MB + idx_act_detail_trgm 511 MB = 652 MB）对
// 2 字符词是**负收益** —— `%ab%` 走 GIN 要 2082 ms / 56,148 buffers，不走索引
// 只要 297 ms / 54,123 buffers，即**慢 7 倍**；长相词则相反（罕见词 297 ms →
// 0.045 ms，6,600×）。原因是 gin_trgm_ops 无法从 <3 字符的词里提取 trigram，
// 于是 GIN 退化成「返回索引里的全部行」。
//
// 本文件把「q 短于 3 字符时不要把 trigram 索引暴露给 planner」钉成不变量。
// =====================================================================

// TestF154TraceMatchSQLGuardsShortQ 钉住 SQL 形状：短词用 (col||”) 把表达式
// 变成列的函数，任何建在 summary/detail 上的索引都不再 sargable，planner 只能
// 退回普通的 idx_act_since 扫描；长词保持原样，trigram 索引照常可用。
func TestF154TraceMatchSQLGuardsShortQ(t *testing.T) {
	// 短词（1-2 rune）：必须两列都加 ||'' 包裹。
	for _, q := range []string{"a", "ab", "  a  ", "中", "中文"} {
		got := traceMatchSQL("", 2, q)
		want := "((summary||'') ILIKE $2 OR (detail||'') ILIKE $2)"
		if got != want {
			t.Errorf("q=%q: 短词应隐藏 trigram 索引，got %q want %q", q, got, want)
		}
	}
	// 长词（>=3 rune）：必须保持原形，否则会把 GIN 的收益一起关掉
	// （实测 3 字符词 0.543 ms → 88.4 ms）。
	for _, q := range []string{"abc", "abcd", "zzqq", "中文测试"} {
		got := traceMatchSQL("", 2, q)
		want := "(summary ILIKE $2 OR detail ILIKE $2)"
		if got != want {
			t.Errorf("q=%q: 长词不得改变谓词形状，got %q want %q", q, got, want)
		}
	}
	// 别名前缀（继承来源的 JOIN 变体走 a.）与列名拼接必须正确。
	if got := traceMatchSQL("a.", 3, "ab"); got != "((a.summary||'') ILIKE $3 OR (a.detail||'') ILIKE $3)" {
		t.Errorf("别名前缀拼装错误: %q", got)
	}
	if got := traceMatchSQL("a.", 3, "abc"); got != "(a.summary ILIKE $3 OR a.detail ILIKE $3)" {
		t.Errorf("别名前缀(长词)拼装错误: %q", got)
	}
	// 阈值必须与 pg_trgm 的 trigram 长度一致，且按 rune（不是 byte）计数：
	// 「中」是 3 byte 但只有 1 个 rune，按 byte 判断会误认为长词而放行。
	if minTrigramRunes != 3 {
		t.Errorf("minTrigramRunes=%d，必须为 3（pg_trgm trigram 长度）", minTrigramRunes)
	}
	if got := traceMatchSQL("", 2, "中"); !strings.Contains(got, "||''") {
		t.Errorf("单字符中文被按 byte 误判为长词（应加守卫）: %q", got)
	}
}

// TestF154TraceSearchQueriesCarryGuard 断言四个 trace-search 查询都用上了守卫，
// 而不是任何一条漏改后仍写着裸 `(summary ILIKE $n OR detail ILIKE $n)`。
// 漏改的后果是静默的：只有传 1-2 字符的调用方才会踩到，而 R97 的 2082 ms 正是
// 这条路径。裸谓词若回到源码里，本用例立刻变红。
func TestF154TraceSearchQueriesCarryGuard(t *testing.T) {
	// 这四条语句在实现里由 traceMatchSQL 拼装，源码中不应再出现裸谓词。
	for _, bare := range []string{
		"(summary ILIKE $2 OR detail ILIKE $2)",
		"(summary ILIKE $3 OR detail ILIKE $3)",
		"(a.summary ILIKE $2 OR a.detail ILIKE $2)",
		"(a.summary ILIKE $3 OR a.detail ILIKE $3)",
	} {
		if i := strings.Index(explorationGoSrc, bare); i >= 0 {
			t.Errorf("源码里仍有裸短词谓词 %q（偏移 %d）：该查询漏了 F154 守卫", bare, i)
		}
	}
	// 守卫必须覆盖全部 4 处调用点（3 个文件级函数 + Excluding）。
	if n := strings.Count(explorationGoSrc, "traceMatchSQL("); n < 4 {
		t.Errorf("traceMatchSQL 只出现 %d 次，应覆盖 4 个 trace-search 查询", n)
	}
}

// TestF154ShortQIsStillAnsweredCorrectly 证明守卫是**行为保持**的：短词不会
// 被拒绝或降级成空结果，仍然按子串匹配（只是不走 trigram 索引）。这里不需要
// 数据库 —— 断言的是「实现没有引入长度拒绝」这一性质，即调用方传 1-2 字符时
// 代码仍然会去查库，而不是提前返回错误。
func TestF154ShortQIsStillAnsweredCorrectly(t *testing.T) {
	// 短词仍然生成可执行的谓词（非空、含 ILIKE），说明未被拒绝。
	for _, q := range []string{"a", "ab", "中"} {
		got := traceMatchSQL("", 2, q)
		if got == "" || !strings.Contains(got, "ILIKE") {
			t.Errorf("q=%q 生成了无效谓词 %q：短词必须仍可查询", q, got)
		}
	}
	// 空 q 由上层（agent 侧 q 必填）拦截，这里只要求不 panic 且仍是合法谓词。
	if got := traceMatchSQL("", 2, ""); !strings.Contains(got, "ILIKE") {
		t.Errorf("空 q 应仍生成合法谓词，got %q", got)
	}
}
