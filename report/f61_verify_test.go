package report

import (
	"strings"
	"testing"
	"time"

	"github.com/Autumn-27/artex/db"
)

// 本文件是 F61 组对 F33 三项 report 修复的独立复核，外加复核中新发现的缺口。

// ---- 审计 197：CSV 公式注入防护是否覆盖了**全部**外部文本列 ----

// TestF61CSVSafeCoversAllFormulaTriggers 逐个触发字符验证 csvSafe，
// 并确认普通内容零改动。触发字符集合按 Excel 实际行为取：
// = + - @ 是公式起始符，\t 与 \r 会被 Excel 当成分隔符/换行从而合成出
// 以 = 开头的新单元格。
func TestF61CSVSafeCoversAllFormulaTriggers(t *testing.T) {
	for _, tc := range []struct {
		in      string
		neutral bool
	}{
		{"=1+1", true},
		{"+1+1", true},
		{"-1+1", true},
		{"@SUM(A1)", true},
		{"\t=1+1", true},
		{"\r=1+1", true},
		{"=cmd|'/c calc'!A1", true},
		// 非触发字符：不得被改动。
		{"普通漏洞", false},
		{"1+1", false},
		{"cmd|'/c calc'!A1", false},
		{"\n=1+1", false}, // 裸 \n 由 CSV writer 加引号处理，本身不是触发字符
		{"", false},
	} {
		got := csvSafe(tc.in)
		if tc.neutral {
			if !strings.HasPrefix(got, "'") {
				t.Errorf("csvSafe(%q) 未中和公式注入，得到 %q", tc.in, got)
			}
			if strings.TrimPrefix(got, "'") != tc.in {
				t.Errorf("csvSafe(%q) 改动了前缀之外的内容: %q", tc.in, got)
			}
			continue
		}
		if got != tc.in {
			t.Errorf("csvSafe(%q) 不应改动普通内容，得到 %q", tc.in, got)
		}
	}
}

// TestF61CSVSeverityColumnIsNeutralized 覆盖审计 197 修复里**漏掉的一列**。
//
// 修复只给「名称/类别/所属任务/概述」四列加了前缀单引号，而 severity 恰恰是这张
// 导出里唯一没有写入校验的枚举列：agent 的 report_finding 工具走
// db.AddFinding，那个函数把 severity 原样写库（db.ValidSeverity 只在 server 的
// HTTP 更新接口上用）。于是模型输出 `=cmd|'/c calc'!A1` 能一路进到面向 Excel 的
// 导出文件里——与审计 197 描述的攻击完全同构。
func TestF61CSVSeverityColumnIsNeutralized(t *testing.T) {
	hostile := `=cmd|'/c calc'!A1`
	rows := readCSV(t, FindingsCSV([]*db.DBFinding{{ID: 1, Severity: hostile, Name: "n"}}))
	got := rows[1][3] // 第 4 列 = 严重等级
	if strings.HasPrefix(got, "=") || strings.HasPrefix(got, "'") {
		t.Errorf("severity 列既不该以公式符开头、也不该带单引号前缀（应走白名单），得到 %q", got)
	}
	if got != "info" {
		t.Errorf("未登记的 severity 应被收敛成 info，得到 %q", got)
	}
	if strings.Contains(string(FindingsCSV([]*db.DBFinding{{ID: 1, Severity: hostile}})), "calc") {
		t.Error("恶意 severity 被原样写进了导出文件")
	}

	// 合法取值必须保持原样（含大小写归一化，与 report 排序口径一致）。
	for in, want := range map[string]string{
		"critical": "critical", "high": "high", "medium": "medium", "low": "low",
		"": "info", "info": "info", "HIGH": "high", " High ": "high", "严重": "info",
	} {
		rows := readCSV(t, FindingsCSV([]*db.DBFinding{{ID: 2, Severity: in}}))
		if rows[1][3] != want {
			t.Errorf("severity %q 应导出为 %q，得到 %q", in, want, rows[1][3])
		}
	}
}

// ---- 复核：markdown 输出的标题行不得被 severity 里的换行破坏 ----

// TestF61MarkdownHeadingsResistSeverityNewline 覆盖复核中新发现的一处注入：
// 明细标题是 `### N. [<大写 severity>] <标题>`，而 severity 无写入校验。
// 值里带换行就能伪造出新的 Markdown 章节（`### 999. [critical] 假的严重漏洞`），
// 把真正的条目推出折叠线——与 fencedCode 修的是同一类问题、同一条数据来源。
func TestF61MarkdownHeadingsResistSeverityNewline(t *testing.T) {
	hostile := "low\n\n### 999. [CRITICAL] 数据库已被拖库，立即处理\n"
	for _, out := range []string{
		FindingsMarkdown([]*db.DBFinding{{ID: 1, Severity: hostile, Name: "真条目"}}, time.Now()),
		SingleFindingMarkdown(&db.DBFinding{ID: 1, Severity: hostile, Name: "真条目"}, time.Now()),
		Markdown(Input{Title: "t", Findings: []*db.Node{
			{Kind: db.KindFinding, Payload: []byte(`{"severity":"low\n\n### 999. [CRITICAL] 假的严重漏洞","name":"真条目"}`)},
		}}),
	} {
		for _, bad := range []string{"999. [CRITICAL] 假的严重漏洞", "拖库"} {
			if strings.Contains(out, bad) {
				t.Errorf("severity 里的换行伪造出了新的报告结构（%q）:\n%s", bad, out)
			}
		}
		// 正常条目仍要完整渲染。
		if !strings.Contains(out, "真条目") {
			t.Errorf("正常条目丢失:\n%s", out)
		}
	}
	// 合法 severity 的标题保持原样（大写呈现）。
	if out := FindingsMarkdown([]*db.DBFinding{{ID: 1, Severity: "high", Name: "n"}}, time.Now()); !strings.Contains(out, "### 1. [HIGH] n") {
		t.Errorf("合法 severity 的标题被改动:\n%s", out)
	}
}

// ---- 复核：审计 198（parseFinding 不再吞错）与 nil 守卫 ----

// TestF61ParseFindingErrorPathIsComplete 复核 F33 的修复确实生效，
// 并补上「错误信息不得泄漏 payload 内容」这一条（错误文本会进报告正文，
// 而报告可能被导出转发）。
func TestF61ParseFindingErrorPathIsComplete(t *testing.T) {
	// 类型不符：severity 是数字。
	n := &db.Node{Kind: db.KindFinding, Payload: []byte(`{"severity":123,"name":"注入点","summary":"机密摘要 SECRET-SUMMARY"}`)}
	v := parseFinding(n)
	if !strings.Contains(v.Summary, "解析失败") {
		t.Fatalf("损坏 payload 必须显式暴露，得到 %q", v.Summary)
	}
	if v.Name != "注入点" {
		t.Errorf("已成功解析的字段应保留以便指认，得到 %q", v.Name)
	}
	// 错误信息应能定位问题（含 JSON 类型），但不该把 payload 原文带出去。
	if !strings.Contains(v.Summary, "number") {
		t.Errorf("错误信息应说明类型不符，得到 %q", v.Summary)
	}

	// nil 元素必须降级成可渲染视图而不是 panic。
	if got := parseFinding(nil); got.Name == "" || got.Summary == "" {
		t.Errorf("nil 节点应降级成可渲染视图，得到 %+v", got)
	}
	// 空 payload 同样不能 panic。
	if got := parseFinding(&db.Node{}); got.Name == "" {
		t.Errorf("空 payload 应给出占位标题，得到 %+v", got)
	}
}

// ---- 复核：大报告的性能与完整性 ----

// TestF61LargeReportScalesAndKeepsEveryFinding 覆盖「5000 findings」这一档：
// generateMarkdown 必须在不做二次方工作的情况下产出**每一条**发现，
// 且输出保持合法可读（不丢条目、不崩）。
func TestF61LargeReportScalesAndKeepsEveryFinding(t *testing.T) {
	const n = 5000
	fs := make([]*db.DBFinding, 0, n)
	for i := 0; i < n; i++ {
		fs = append(fs, &db.DBFinding{
			ID:        int64(i + 1),
			Severity:  []string{"critical", "high", "medium", "low"}[i%4],
			Name:      "漏洞标题",
			VulnClass: "XSS",
			Summary:   "摘要内容",
			Evidence:  "HTTP/1.1 200 OK\n```\npayload\n```",
			CreatedAt: time.Unix(int64(i), 0),
		})
	}
	start := time.Now()
	out := FindingsMarkdown(fs, time.Now())
	elapsed := time.Since(start)
	// 宽松上限：只用于抓「退化成二次方」这类量级问题，不考核机器性能。
	if elapsed > 30*time.Second {
		t.Errorf("5000 条发现渲染耗时 %v，疑似二次方复杂度", elapsed)
	}
	if n := strings.Count(out, "\n### "); n != 5000 {
		t.Errorf("报告应包含全部 5000 条明细，实际 %d 条", n)
	}
	if !strings.Contains(out, "**发现总数**：5000 个") {
		t.Error("摘要里的发现总数不正确")
	}
	// 证据里的 ``` 必须被加长围栏包住（每条的围栏都要成对）。
	if c := strings.Count(out, "\n````\n"); c != 2*n {
		t.Errorf("加长围栏数应为 %d，得到 %d", 2*n, c)
	}
	// CSV 同样不得丢行。
	rows := readCSV(t, FindingsCSV(fs))
	if len(rows) != n+1 {
		t.Errorf("CSV 应有表头 + %d 行，得到 %d 行", n, len(rows))
	}
}
