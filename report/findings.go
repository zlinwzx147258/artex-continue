package report

import (
	"bytes"
	"encoding/csv"
	"fmt"
	"path"
	"regexp"
	"sort"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/Autumn-27/artex/db"
)

// 发现页「导出」用的渲染:把一批 findings 表行渲染成汇总 Markdown、单条 Markdown、
// 或 CSV。JSON 由 server 层直接用 DTO 序列化,不在此处。

// sortFindingsForExport 按严重等级降序、再按时间倒序排,与汇总报告的分组一致。
func sortFindingsForExport(fs []*db.DBFinding) {
	sort.SliceStable(fs, func(i, j int) bool {
		ri, rj := severityOrdinal(fs[i].Severity), severityOrdinal(fs[j].Severity)
		if ri != rj {
			return ri < rj // severityOrdinal 越小越严重
		}
		return fs[i].CreatedAt.After(fs[j].CreatedAt)
	})
}

// findingTitle 取漏洞可读标题:名称 → 类别 → 「未分类」。
func findingTitle(f *db.DBFinding) string {
	return nz(f.Name, nz(f.VulnClass, "未分类"))
}

// fencedCode 把不可信文本放进 Markdown 围栏代码块。
//
// 为什么不能用固定三反引号（审计 low-tail findings.go:80）：Evidence / Summary /
// PoC 全是外部可控内容——HTTP 报文、工具输出、模型输出。正文里只要出现 ``` 就会
// **提前闭合围栏**，后面被回显的 payload 就被当成 Markdown 正文渲染：可以伪造出
// 标题、假链接、甚至把真正的漏洞条目推出折叠线。改用比正文中最长反引号串更长的
// 围栏（CommonMark 允许任意长度的围栏），内容就不可能闭合它。
//
// 围栏至少 3 个反引号；若内容含 ``` 则取「最长串 + 1」。
func fencedCode(content string) string {
	fence := "```"
	for _, run := range backtickRuns(content) {
		if run >= len(fence) {
			fence = strings.Repeat("`", run+1)
		}
	}
	return fence + "\n" + content + "\n" + fence
}

// backtickRuns 返回文本里每段连续反引号的长度。
func backtickRuns(s string) []int {
	var runs []int
	n := 0
	for i := 0; i < len(s); i++ {
		if s[i] == '`' {
			n++
			continue
		}
		if n > 0 {
			runs = append(runs, n)
			n = 0
		}
	}
	if n > 0 {
		runs = append(runs, n)
	}
	return runs
}

// FindingsMarkdown 把一批 findings 整合成一份汇总报告(摘要 + 按严重等级分组,
// 每条含类别/状态/所属任务/证据/详细报告)。
func FindingsMarkdown(fs []*db.DBFinding, generatedAt time.Time) string {
	items := append([]*db.DBFinding(nil), fs...)
	sortFindingsForExport(items)

	var b strings.Builder
	b.WriteString("# 漏洞发现汇总报告\n\n")
	fmt.Fprintf(&b, "- **生成时间**：%s\n", generatedAt.Format("2006-01-02 15:04:05"))
	fmt.Fprintf(&b, "- **发现总数**：%d 个\n\n", len(items))

	// 摘要:各严重等级计数。
	counts := map[string]int{}
	for _, f := range items {
		counts[f.Severity]++
	}
	b.WriteString("## 摘要\n\n")
	b.WriteString("| 严重等级 | 数量 |\n| --- | --- |\n")
	for _, s := range []struct{ key, label string }{
		{"critical", "严重"}, {"high", "高危"}, {"medium", "中危"}, {"low", "低危"},
	} {
		fmt.Fprintf(&b, "| %s | %d |\n", s.label, counts[s.key])
	}
	b.WriteString("\n")

	if len(items) == 0 {
		b.WriteString("_无匹配的漏洞。_\n")
		return b.String()
	}

	b.WriteString("## 漏洞明细\n\n")
	for i, f := range items {
		fmt.Fprintf(&b, "### %d. [%s] %s\n\n", i+1, strings.ToUpper(csvSanitizeSeverity(f.Severity)), findingTitle(f))
		if f.VulnClass != "" {
			fmt.Fprintf(&b, "- **类别**：%s\n", f.VulnClass)
		}
		fmt.Fprintf(&b, "- **状态**：%s\n", nz(f.Status, "pending"))
		if desc := strings.TrimSpace(f.TaskDescription); desc != "" {
			fmt.Fprintf(&b, "- **所属任务**：%s\n", desc)
		}
		fmt.Fprintf(&b, "- **发现时间**：%s\n\n", f.CreatedAt.Format("2006-01-02 15:04:05"))
		if s := strings.TrimSpace(f.Summary); s != "" {
			fmt.Fprintf(&b, "%s\n\n", s)
		}
		if e := strings.TrimSpace(f.Evidence); e != "" {
			fmt.Fprintf(&b, "**证据：**\n\n%s\n\n", fencedCode(e))
		}
		if rep := strings.TrimSpace(f.Report); rep != "" {
			b.WriteString("**详细报告：**\n\n")
			b.WriteString(rep)
			b.WriteString("\n\n")
		}
		b.WriteString(findingTrafficMarkdown(f, false))
		b.WriteString("---\n\n")
	}
	return b.String()
}

// SingleFindingMarkdown 渲染单条漏洞为一份独立 Markdown(用于「一漏洞一文件」打包)。
func SingleFindingMarkdown(f *db.DBFinding, generatedAt time.Time) string {
	var b strings.Builder
	// 级别标题走同一套白名单归一化：severity 是枚举列却无写入校验，
	// 未登记取值里的换行能伪造出新的 Markdown 章节（F61）。标题/摘要/正文
	// 仍按原样渲染——那份内容本来就是 Markdown，转义会毁掉可读性。
	fmt.Fprintf(&b, "# [%s] %s\n\n", strings.ToUpper(csvSanitizeSeverity(f.Severity)), findingTitle(f))
	if f.VulnClass != "" {
		fmt.Fprintf(&b, "- **类别**：%s\n", f.VulnClass)
	}
	// 与标题同口径：severity 无写入校验，原样输出会让换行伪造出新的结构（F61）。
	fmt.Fprintf(&b, "- **严重等级**：%s\n", csvSanitizeSeverity(f.Severity))
	fmt.Fprintf(&b, "- **状态**：%s\n", nz(f.Status, "pending"))
	if desc := strings.TrimSpace(f.TaskDescription); desc != "" {
		fmt.Fprintf(&b, "- **所属任务**：%s\n", desc)
	}
	fmt.Fprintf(&b, "- **发现时间**：%s\n", f.CreatedAt.Format("2006-01-02 15:04:05"))
	fmt.Fprintf(&b, "- **生成时间**：%s\n\n", generatedAt.Format("2006-01-02 15:04:05"))
	if s := strings.TrimSpace(f.Summary); s != "" {
		fmt.Fprintf(&b, "## 概述\n\n%s\n\n", s)
	}
	if e := strings.TrimSpace(f.Evidence); e != "" {
		fmt.Fprintf(&b, "## 证据\n\n%s\n\n", fencedCode(e))
	}
	if rep := strings.TrimSpace(f.Report); rep != "" {
		b.WriteString("## 详细报告\n\n")
		b.WriteString(rep)
		b.WriteString("\n")
	}
	b.WriteString(findingTrafficMarkdown(f, true))
	return b.String()
}

var unsafeFilenameChars = regexp.MustCompile(`[^\p{Han}\p{L}\p{N}._-]+`)

const (
	// findingFilenameBytes 是生成文件名的字节预算(含扩展名),沿用修复前的 120。
	// 为什么按「字节」而不是「字符」:文件名长度上限本来就是按字节算的
	// (NAME_MAX=255 字节),而 Windows 的 MAX_PATH=260 是整个**路径**的长度,导出包
	// 又常被解到用户自选的深目录下,所以要给目录部分留余量。中文标题一个字 3 字节,
	// 只按 rune 截断不保证字节数,仍可能超限。
	// 为什么不能直接切字节:切点常落在汉字中间(111 不是 3 的倍数),产出非法 UTF-8
	// 文件名——zip 里就是乱码,解压工具可能直接报错。
	findingFilenameBytes = 120
	findingFilenameExt   = ".md"
)

// truncateFilenameBytes 把 s 截到不超过 maxBytes 字节,且只在 rune 边界下刀:
// 切点落在多字节字符中间时向前回退到最近的 rune 起始字节(utf8.RuneStart 判定续
// 字节 0b10xxxxxx)。与 notify.TruncateBytes 同思路,但这里不复用那个包——文件名
// 只是路径的一段,不该引入 report → notify 的依赖,也不需要省略号。
func truncateFilenameBytes(s string, maxBytes int) string {
	if maxBytes <= 0 {
		return ""
	}
	if len(s) <= maxBytes {
		return s
	}
	cut := maxBytes
	for cut > 0 && !utf8.RuneStart(s[cut]) {
		cut--
	}
	return s[:cut]
}

// FindingFilename 为「一漏洞一文件」生成安全的 .md 文件名,形如
// `critical_SQL注入_#123.md`。去掉路径分隔符与控制字符,避免 zip 内非法路径。
//
// 截断顺序即优先级:`_#<id>` 后缀与 .md 扩展名必须保留(id 是文件名唯一性的来源,
// 扩展名是打包/解压侧识别的前提),只有「严重等级_标题」这一段吃字节预算。先拼回
// 后缀再交出去,所以结果既不会缺 id,也不会超出预算。
func FindingFilename(f *db.DBFinding) string {
	sev := strings.Trim(unsafeFilenameChars.ReplaceAllString(nz(f.Severity, "info"), "_"), "._")
	title := strings.Trim(unsafeFilenameChars.ReplaceAllString(findingTitle(f), "_"), "._")
	suffix := fmt.Sprintf("_#%d", f.ID)
	head := truncateFilenameBytes(strings.Trim(sev+"_"+title, "._"), findingFilenameBytes-len(findingFilenameExt)-len(suffix))
	head = strings.Trim(head, "._")
	if head == "" {
		head = "finding"
	}
	name := head + suffix
	// 防御性:再剥一层路径,杜绝 zip slip。
	name = path.Base(name)
	return name + findingFilenameExt
}

// csvSafe 中和 CSV 公式注入（审计 197）。
//
// 这个导出带 UTF-8 BOM、明确是给 Excel 打开的，而其中的文本全部来自外部：
// 被扫描目标的响应体（回显的 payload）、工具输出与模型输出。以 = + - @ 开头的
// 单元格会被 Excel 当成公式求值，`=HYPERLINK(...)`、`=cmd|'/c calc'!A1`
// 这类内容因此能在**打开导出文件的人**的机器上执行命令或外带数据——
// 导出方本身没有恶意，恶意内容是从扫描目标回显进来的。
//
// 处理方式是最小干预的前缀单引号（Excel 的「强制文本」写法）：只在确有风险时
// 才加，普通内容一个字符都不动，表格里的可读性不受影响。
//
// 制表符与回车也在触发字符之列：Excel 会把 \t 当成下一格、\r 当成新行，
// 两者都能合成出以 = 开头的单元格。
func csvSafe(s string) string {
	if s == "" {
		return s
	}
	switch s[0] {
	case '=', '+', '-', '@', '\t', '\r':
		return "'" + s
	}
	return s
}

// csvSanitizeSeverity 是 severity 列的出口防护（F61 复核补上的缺口）。
//
// 审计 197 只给「名称/类别/所属任务/概述」四列加了前缀单引号，**漏掉了
// severity 列**——而 severity 恰恰是这张表里唯一没有写入校验的枚举列：
// db.AddFinding（agent 的 report_finding 工具走的路径）把它原样写库，
// db.ValidSeverity 只在 server 的 HTTP 更新接口上用。于是模型输出
// `=cmd|'/c calc'!A1` 能一路进到这份面向 Excel 的导出里，与 197 描述的攻击
// 完全同构（差别只是注入点从「摘要」挪到了「严重等级」）。
//
// 这里用**白名单**而不是加单引号，理由与 report.severityOrdinal 把未登记值
// 排到最后一致：severity 的合法取值只有四档，别的取值都是脏数据，出现在报表里
// 只会让人误判严重程度。顺带把大小写归一化，让 CSV 与排序、平台归档三处口径
// 一致（此前同一个 "HIGH" 在平台里是高危、在 CSV 里是 "HIGH"）。
func csvSanitizeSeverity(severity string) string {
	switch strings.ToLower(strings.TrimSpace(severity)) {
	case "critical":
		return "critical"
	case "high":
		return "high"
	case "medium":
		return "medium"
	case "low":
		return "low"
	default:
		return "info"
	}
}

// FindingsCSV 把一批 findings 渲染成 CSV(带 UTF-8 BOM,便于 Excel 正确识别中文)。
// 不含大段 report/evidence 全文,只放摘要类字段;需要全文用 Markdown/JSON 导出。
func FindingsCSV(fs []*db.DBFinding) []byte {
	items := append([]*db.DBFinding(nil), fs...)
	sortFindingsForExport(items)

	var buf bytes.Buffer
	buf.WriteString("\xEF\xBB\xBF") // UTF-8 BOM
	w := csv.NewWriter(&buf)
	_ = w.Write([]string{"ID", "名称", "类别", "严重等级", "状态", "所属任务", "发现时间", "概述", "流量证据数量", "流量证据ID"})
	for _, f := range items {
		// 全部从外部文本派生的列都过 csvSafe；ID 与时间由本包格式化，无需处理。
		_ = w.Write([]string{
			fmt.Sprintf("%d", f.ID),
			csvSafe(findingTitle(f)),
			csvSafe(f.VulnClass),
			// severity 是唯一无写入校验的枚举列，必须走白名单收敛（F61）。
			csvSanitizeSeverity(f.Severity),
			nz(f.Status, "pending"),
			csvSafe(f.TaskDescription),
			f.CreatedAt.Format("2006-01-02 15:04:05"),
			csvSafe(strings.TrimSpace(f.Summary)),
			fmt.Sprint(len(f.TrafficBindings)), findingTrafficIDs(f),
		})
	}
	w.Flush()
	return buf.Bytes()
}

func findingTrafficIDs(f *db.DBFinding) string {
	ids := make([]string, 0, len(f.TrafficBindings))
	for _, b := range f.TrafficBindings {
		ids = append(ids, fmt.Sprint(b.ID))
	}
	return strings.Join(ids, ",")
}

func findingTrafficMarkdown(f *db.DBFinding, attachments bool) string {
	// stale 判定必须与正文渲染用同一口径（审计 low-tail findings.go:179）：正文用
	// strings.TrimSpace(f.Report) != "" 判断「有没有详细报告」，这里却用裸的
	// f.Report != ""。report 只含空白字符（换行/空格，模型偶尔会这么输出）时，
	// 正文里根本没有详细报告章节，却会附上「证据已变更，详细报告待更新」这句
	// 提示，让人以为报告存在只是过期了。
	stale := strings.TrimSpace(f.Report) != "" && f.EvidenceVersion != f.ReportEvidenceVersion
	if len(f.TrafficBindings) == 0 && !stale {
		return ""
	}
	var out strings.Builder
	out.WriteString("\n## 关联流量证据\n\n")
	fmt.Fprintf(&out, "证据版本：%d；绑定数量：%d。\n\n", f.EvidenceVersion, len(f.TrafficBindings))
	if stale {
		out.WriteString("证据已变更，详细报告待更新。\n\n")
	}
	for i, b := range f.TrafficBindings {
		fmt.Fprintf(&out, "%d. **证据 #%d · %s** — `%s %s`，状态码 %d\n", i+1, b.ID, b.Role, b.Snapshot.Method, strings.ReplaceAll(b.Snapshot.URL, "`", "%60"), b.Snapshot.Status)
		if b.Note != "" {
			fmt.Fprintf(&out, "   %s\n", strings.ReplaceAll(b.Note, "\n", "\n   "))
		}
		if attachments {
			fmt.Fprintf(&out, "   [请求报文](evidence/%d/%d/request.http) · [响应报文](evidence/%d/%d/response.http)\n", f.ID, b.ID, f.ID, b.ID)
		}
	}
	out.WriteString("\n")
	return out.String()
}
