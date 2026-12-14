package db

import (
	"strings"
	"testing"
)

// F95 regression: DSL 模糊匹配的 LIKE 元字符转义与 NULL 语义。
//
// 覆盖 OCR Medium `db/asset_dsl.go:368`（未转义 LIKE 通配符）与
// `db/asset_dsl.go:372`（`!=` 在 NULL 列上把整行滤掉）。
//
// 这两条都是**纯函数级**可验证的：断言的是生成出来的 SQL 与绑定参数，
// 不需要数据库。修复前它们都会失败（见每个用例的注释）。
func dslWhere(t *testing.T, q string) (string, []any) {
	t.Helper()
	node, err := ParseDSL(q)
	if err != nil {
		t.Fatalf("ParseDSL(%q): %v", q, err)
	}
	where, args, err := buildDSLWhere(node)
	if err != nil {
		t.Fatalf("buildDSLWhere(%q): %v", q, err)
	}
	return where, args
}

// `domain=50%` 里的 % 是**用户数据**，必须作为字面量匹配。
// 修复前：参数是 "%50%%"，用户输入里那个 % 成了通配符，"5060.example" 也会命中。
// 修复后：参数为 "%50\%%" 且 SQL 带 ESCAPE '\'，只匹配真正含 "50%" 的值。
func TestF95DSLLikeWildcardIsEscaped(t *testing.T) {
	where, args := dslWhere(t, `domain=50%`)
	if len(args) != 1 {
		t.Fatalf("args = %v, want 1 bound pattern", args)
	}
	got, _ := args[0].(string)
	if want := `%50\%%`; got != want {
		t.Fatalf("bound pattern = %q, want %q (trailing percent must be escaped)", got, want)
	}
	if !strings.Contains(where, `ESCAPE '\'`) {
		t.Fatalf("where clause lacks ESCAPE: %s", where)
	}
}

// 下划线同理：`domain=a_b` 不应匹配 `axb`。
func TestF95DSLUnderscoreIsEscaped(t *testing.T) {
	_, args := dslWhere(t, `domain=a_b`)
	got, _ := args[0].(string)
	if want := `%a\_b%`; got != want {
		t.Fatalf("bound pattern = %q, want %q", got, want)
	}
}

// 值里含反斜杠时，修复前会让 PostgreSQL 报 "LIKE pattern must not end with
// escape character" 使整个查询失败（`domain=C:\`）。
func TestF95DSLBackslashIsEscaped(t *testing.T) {
	_, args := dslWhere(t, `domain=C:\`)
	got, _ := args[0].(string)
	if want := `%C:\\%`; got != want {
		t.Fatalf("bound pattern = %q, want %q", got, want)
	}
	if strings.HasSuffix(got, `\`) {
		t.Fatalf("pattern still ends with a bare escape character: %q", got)
	}
}

// 裸词全文检索走同一套绑定，同样必须转义（`%` 是用户数据）。
func TestF95DSLBareWordIsEscaped(t *testing.T) {
	where, args := dslWhere(t, `50%`)
	got, _ := args[0].(string)
	if want := `%50\%%`; got != want {
		t.Fatalf("bound pattern = %q, want %q", got, want)
	}
	if !strings.Contains(where, `ESCAPE '\'`) {
		t.Fatalf("bare-word where lacks ESCAPE: %s", where)
	}
}

// 数组字段（technologies 等）的 `=` 分支同样走 likeParam。
func TestF95DSLArrayFieldIsEscaped(t *testing.T) {
	where, args := dslWhere(t, `technology=c%2b`)
	got, _ := args[0].(string)
	if want := `%c\%2b%`; got != want {
		t.Fatalf("bound pattern = %q, want %q", got, want)
	}
	if !strings.Contains(where, `ESCAPE '\'`) {
		t.Fatalf("array where lacks ESCAPE: %s", where)
	}
}

// `icp!=foo` 在 NULL 列上必须仍然命中该行。
//
// 修复前生成的片段是 `icp NOT ILIKE $1 ESCAPE '\'`：icp 为 NULL 时整个表达式
// 求值为 NULL，该行被 WHERE 过滤掉——即「没有 icp 的资产」恰恰是用户想找的那批。
// 修复后为 COALESCE(icp, 空串) NOT ILIKE …，NULL 行参与比较并命中。
func TestF95DSLNotEqualKeepsNullRows(t *testing.T) {
	where, _ := dslWhere(t, `icp!=foo`)
	if !strings.Contains(where, "COALESCE(icp, '')") {
		t.Fatalf("`!=` does not guard NULL: %s (NULL rows would be filtered out)", where)
	}
	if !strings.Contains(where, "NOT ILIKE") {
		t.Fatalf("`!=` lost its NOT ILIKE semantics: %s", where)
	}
}

// 既有的 ILIKE 早就有转义先例（db/findings.go 的检索），这里断言本文件已与之一致，
// 避免将来有人只改一处。
func TestF95DSLNotNullCaseUnaffected(t *testing.T) {
	where, _ := dslWhere(t, `icp==exact`)
	if strings.Contains(where, "COALESCE") {
		t.Fatalf("`==` is an exact equality and must not be rewritten: %s", where)
	}
	if !strings.Contains(where, "icp = ") {
		t.Fatalf("`==` clause malformed: %s", where)
	}
}
