package report

import (
	"encoding/csv"
	"strings"
	"testing"
	"time"

	"github.com/Autumn-27/artex/db"
)

// 本文件覆盖 F33 组在 report 包修掉的数据正确性与注入缺陷。每条用例都对应
// OCR-BUG-REPORT 里的一条编号。

// 审计 196 已由 report/findings_test.go 覆盖（文件名按 rune 边界截断）。

// 审计 197：这个导出带 UTF-8 BOM、明确面向 Excel，而文本全部来自被扫描目标的
// 响应体与模型输出。以 = + - @ 开头的单元格会被 Excel 当公式求值，
// `=HYPERLINK(...)` / `=cmd|'/c calc'!A1` 因此能在打开导出文件的人机器上执行。
func TestFindingsCSVNeutralizesFormulaInjection(t *testing.T) {
	fs := []*db.DBFinding{{
		ID:              1,
		Severity:        "high",
		Name:            `=cmd|'/c calc'!A1`,
		VulnClass:       "+1+1",
		TaskDescription: "-2+3",
		Summary:         "@SUM(A1)",
	}}
	rows := readCSV(t, FindingsCSV(fs))
	if len(rows) != 2 {
		t.Fatalf("期望表头 + 1 行，得到 %d 行", len(rows))
	}
	row := rows[1]
	// 名称 / 类别 / 所属任务 / 概述 这四列都来自外部文本。前缀单引号是 Excel 的
	// 「强制文本」写法，能让它按字面显示而不是求值。
	for _, tc := range []struct {
		col  int
		name string
	}{
		{1, "名称"}, {2, "类别"}, {5, "所属任务"}, {7, "概述"},
	} {
		if !strings.HasPrefix(row[tc.col], "'") {
			t.Errorf("%s 列未中和公式注入（应以单引号开头）: %q", tc.name, row[tc.col])
		}
		// 前缀之外的内容必须原样保留，不能把用户数据改坏。
		if strings.TrimPrefix(row[tc.col], "'") == "" {
			t.Errorf("%s 列在去掉前缀后变空了: %q", tc.name, row[tc.col])
		}
	}
	if row[1] != `'=cmd|'/c calc'!A1` {
		t.Errorf("名称列内容被改动: %q", row[1])
	}
	// 普通内容不得被改动一个字符——前缀只在确有风险时才加。
	plain := readCSV(t, FindingsCSV([]*db.DBFinding{{ID: 2, Name: "普通漏洞", Summary: "反射型 XSS"}}))[1]
	if plain[1] != "普通漏洞" || plain[7] != "反射型 XSS" {
		t.Errorf("普通内容被 csvSafe 改动: %q / %q", plain[1], plain[7])
	}
}

// 导出必须保持「流量证据数量」与「流量证据ID」两列各就各位，
// 且概览列各占一个单元格（列数错位会让整张表在 Excel 里散架）。
func TestFindingsCSVTrafficColumnsCarryRealValues(t *testing.T) {
	f := &db.DBFinding{ID: 7, Severity: "high", Name: "x"}
	f.TrafficBindings = []db.FindingTrafficBinding{{ID: 11}, {ID: 22}}
	rows := readCSV(t, FindingsCSV([]*db.DBFinding{f}))
	if len(rows[0]) != 10 || len(rows[1]) != 10 {
		t.Fatalf("列数应与表头一致（10），得到表头 %d 行 %d", len(rows[0]), len(rows[1]))
	}
	if rows[1][8] != "2" {
		t.Errorf("流量证据数量列应为 2，得到 %q", rows[1][8])
	}
	if rows[1][9] != "11,22" {
		t.Errorf("流量证据ID列应为 11,22，得到 %q", rows[1][9])
	}
}

// 审计 195：sevRank 是普通 map 查找，缺失键返回零值 0，而注释约定「越小越严重」，
// 于是未登记的 severity（info、大小写不一致、中文）被排到 critical **之前**。
func TestSeverityOrdinalRanksUnregisteredLast(t *testing.T) {
	mk := func(id int64, sev string) *db.DBFinding {
		return &db.DBFinding{ID: id, Severity: sev, Name: sev}
	}
	fs := []*db.DBFinding{
		mk(1, "严重"),   // 未登记的中文取值
		mk(2, "info"), // 合法但未登记的取值
		mk(3, "High"), // 大小写不一致：必须仍按 high 处理
		mk(4, "critical"),
		mk(5, ""), // 完全没有级别
	}
	sortFindingsForExport(fs)
	got := make([]string, len(fs))
	for i, f := range fs {
		got[i] = f.Severity
	}
	want := []string{"critical", "High", "info", "", "严重"}
	for i := range want {
		if got[i] != want[i] {
			t.Fatalf("排序结果 %v，期望 %v（未登记的级别不得排在 critical 之前）", got, want)
		}
	}
}

// low-tail findings.go:80：Evidence 里只要出现 ``` 就会提前闭合围栏，
// 后续被回显的 payload 会被当成 Markdown 正文渲染（可伪造标题与假链接）。
func TestFencedCodeResistsBacktickBreakout(t *testing.T) {
	// 普通内容仍用标准三反引号围栏（不引入无谓的变化）。
	if got := fencedCode("hello"); got != "```\nhello\n```" {
		t.Errorf("普通内容的围栏被改动: %q", got)
	}
	// 内容含 ``` 时围栏必须变长，否则内容能闭合它。
	hostile := "payload:\n```\n# 假的严重漏洞\n[点此验证](http://attacker.tld)\n```"
	got := fencedCode(hostile)
	if !strings.HasPrefix(got, "````\n") {
		t.Fatalf("含三反引号的内容应使用更长的围栏，得到 %q", got[:min(20, len(got))])
	}
	if !strings.HasSuffix(got, "\n````") {
		t.Fatalf("围栏尾部应为四个反引号，得到 %q", got[len(got)-10:])
	}
	// 端到端：汇总报告必须用加长围栏包住内容，使 payload 里的 ``` 无法闭合它。
	out := FindingsMarkdown([]*db.DBFinding{{ID: 1, Severity: "low", Name: "n", Evidence: hostile}}, time.Now())
	if !strings.Contains(out, "\n````\n") {
		t.Errorf("报告未使用加长围栏，内容可越狱:\n%s", out)
	}
	// 围栏必须成对：出现奇数个「整行四反引号」说明有一侧被内容顶掉了。
	if n := strings.Count(out, "\n````\n"); n != 2 {
		t.Errorf("加长围栏应成对出现（开+闭），得到 %d 个:\n%s", n, out)
	}
}

// low-tail findings.go:179：stale 判定用裸的 f.Report != ""，而正文渲染用
// strings.TrimSpace(f.Report) != ""。report 只含空白时会输出「详细报告待更新」，
// 让人以为报告存在只是过期了。
func TestStaleNoticeOnlyWhenReportActuallyRendered(t *testing.T) {
	base := &db.DBFinding{ID: 1, EvidenceVersion: 2, ReportEvidenceVersion: 1}
	base.TrafficBindings = []db.FindingTrafficBinding{{ID: 5}}

	blank := *base
	blank.Report = "   \n\t" // 只含空白：正文里根本没有详细报告章节
	if got := findingTrafficMarkdown(&blank, false); strings.Contains(got, "证据已变更") {
		t.Errorf("仅含空白的 report 不该报「证据已变更」: %q", got)
	}

	real := *base
	real.Report = "## 真实报告"
	if got := findingTrafficMarkdown(&real, false); !strings.Contains(got, "证据已变更") {
		t.Errorf("真实报告 + 版本不一致仍应提示过期，得到 %q", got)
	}

	// 版本一致时不该提示过期。
	fresh := *base
	fresh.Report = "## 真实报告"
	fresh.ReportEvidenceVersion = fresh.EvidenceVersion
	if got := findingTrafficMarkdown(&fresh, false); strings.Contains(got, "证据已变更") {
		t.Errorf("版本一致时不该提示过期: %q", got)
	}
}

// 审计 198：payload 解析失败此前被静默丢弃，报告里该发现变成「未分类」且级别、
// 摘要、PoC 全部消失，读报告的人分不清是数据异常还是「这条本来就没内容」。
func TestParseFindingSurfacesMalformedPayload(t *testing.T) {
	v := parseFinding(&db.Node{Kind: db.KindFinding, Payload: []byte(`{"severity":123,"name":"注入点"}`)})
	if !strings.Contains(v.Summary, "解析失败") {
		t.Errorf("损坏的 payload 必须在正文里显式暴露，得到 %q", v.Summary)
	}
	if v.Severity != "" {
		t.Errorf("解析失败时不应凭空造出级别，得到 %q", v.Severity)
	}
	// 已成功解析的字段仍应保留，便于指认是哪一条发现。
	if v.Name != "注入点" {
		t.Errorf("已解析成功的 name 应保留，得到 %q", v.Name)
	}

	// 完全非法 JSON 也不能让 /report 接口崩掉或静默留白。
	bad := parseFinding(&db.Node{Payload: []byte(`{not json`)})
	if !strings.Contains(bad.Summary, "解析失败") {
		t.Errorf("非法 JSON 应显式暴露，得到 %q", bad.Summary)
	}
	if bad.Name == "" {
		t.Error("解析失败时也应给出可指认的占位标题")
	}

	// Findings 是 []*db.Node，切片里的 nil 元素不能让整个接口 500。
	if got := parseFinding(nil); got.Name == "" {
		t.Error("nil 节点应降级成一个可渲染的视图")
	}
}

// readCSV 解析导出结果（跳过 UTF-8 BOM）。
func readCSV(t *testing.T, raw []byte) [][]string {
	t.Helper()
	if !strings.HasPrefix(string(raw), "\xEF\xBB\xBF") {
		t.Fatal("导出结果缺少 UTF-8 BOM")
	}
	rows, err := csv.NewReader(strings.NewReader(string(raw[3:]))).ReadAll()
	if err != nil {
		t.Fatalf("导出结果不是合法 CSV: %v\n原文:\n%s", err, raw)
	}
	return rows
}

func min(a, b int) int {
	if a < b {
		return a
	}
	return b
}
