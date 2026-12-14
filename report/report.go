// Package report renders a deliverable Markdown report from the exploration
// graph: confirmed findings (with severity/evidence) (docs §15 P5).
package report

import (
	"encoding/json"
	"fmt"
	"sort"
	"strings"
	"time"

	"github.com/Autumn-27/artex/db"
)

// Input bundles what the report needs.
type Input struct {
	Title       string
	Goal        string
	GeneratedAt time.Time
	AssetCounts map[string]int
	Findings    []*db.Node
}

type findingView struct {
	VulnClass string
	Name      string
	Severity  string
	Summary   string
	PoC       string
}

func parseFinding(n *db.Node) findingView {
	if n == nil {
		// Findings 是 []*db.Node，切片里出现 nil 元素时不能让整个 /report 接口 500。
		return findingView{Name: "（空发现节点）", Summary: "⚠️ 该发现节点为空，无法渲染。"}
	}
	var p struct {
		VulnClass string `json:"vulnclass"`
		Name      string `json:"name"`
		Severity  string `json:"severity"`
		Summary   string `json:"summary"`
		Evidence  struct {
			PoC string `json:"poc"`
		} `json:"evidence"`
	}
	if err := json.Unmarshal(n.Payload, &p); err != nil {
		// 审计 198：此前这里把错误直接丢弃。payload 损坏（截断、写入中断）或字段
		// 类型不符（模型把 severity 写成数字）时，parseFinding 会静默返回近乎全空的
		// 视图——报告里该发现变成「未分类」，级别、摘要、PoC 全部消失，读报告的人
		// 完全看不出这是数据异常而不是「这条漏洞本来就没内容」。
		//
		// 现在把异常显式写进正文。注意 json.Unmarshal 按字段顺序解析、已成功解析的
		// 字段会保留，所以 p.Name/p.VulnClass 仍可用于指认是哪一条发现。
		// 错误文本只含 Go 的字段路径与 JSON 取值**类型**（如 "number"），不含 payload 内容。
		return findingView{
			VulnClass: p.VulnClass,
			Name:      nz(p.Name, nz(p.VulnClass, "未命名发现")),
			Summary:   "⚠️ 该发现的载荷（payload）解析失败，严重级别、摘要与 PoC 无法渲染，请回平台核对该发现的数据：" + err.Error(),
		}
	}
	return findingView{p.VulnClass, p.Name, p.Severity, p.Summary, p.Evidence.PoC}
}

// severityOrdinal 把级别映射成排序序数（**越小越严重**）。
//
// 这里刻意用函数而不是 map 查找（审计 195）：普通 map 查找缺失键返回零值 0，
// 而本包约定「越小越严重」，于是未登记的取值（info、中文「严重」、大小写不一致
// 的 "High"）会被排到 critical **之前**——报告第一屏被未分级项占满，真正的高危
// 被挤到后面。未登记值现在排到最后，并兼容大小写与首尾空白。
// ""（完全没有级别）单独排倒数第二：它需要修数据，但不应盖过明确写着 info 的项。
func severityOrdinal(severity string) int {
	switch strings.ToLower(strings.TrimSpace(severity)) {
	case "critical":
		return 0
	case "high":
		return 1
	case "medium":
		return 2
	case "low":
		return 3
	case "info":
		return 4
	case "":
		return 5
	default:
		return 6
	}
}

// Markdown renders the report.
func Markdown(in Input) string {
	var b strings.Builder
	fmt.Fprintf(&b, "# 渗透测试报告 — %s\n\n", nz(in.Title, "未命名任务"))
	fmt.Fprintf(&b, "- **任务目标**：%s\n", nz(in.Goal, "（未指定）"))
	fmt.Fprintf(&b, "- **生成时间**：%s\n\n", in.GeneratedAt.Format("2006-01-02 15:04:05"))

	// summary
	fmt.Fprintf(&b, "## 摘要\n\n")
	fmt.Fprintf(&b, "- 确认发现：**%d** 个\n", len(in.Findings))
	fmt.Fprintf(&b, "- 资产：")
	var types []string
	for t := range in.AssetCounts {
		types = append(types, t)
	}
	sort.Strings(types)
	for i, t := range types {
		if i > 0 {
			b.WriteString("、")
		}
		fmt.Fprintf(&b, "%s %d", t, in.AssetCounts[t])
	}
	b.WriteString("\n\n")

	// findings
	fmt.Fprintf(&b, "## 发现\n\n")
	if len(in.Findings) == 0 {
		b.WriteString("_本次未确认漏洞。_\n\n")
	} else {
		fs := make([]findingView, 0, len(in.Findings))
		for _, n := range in.Findings {
			fs = append(fs, parseFinding(n))
		}
		sort.SliceStable(fs, func(i, j int) bool {
			return severityOrdinal(fs[i].Severity) < severityOrdinal(fs[j].Severity)
		})
		for i, f := range fs {
			// 级别标题走 csvSanitizeSeverity 的白名单归一化：severity 是无写入校验的
			// 枚举列，未登记取值里的换行可以伪造出新的报告章节（F61 复核）。
			fmt.Fprintf(&b, "### %d. [%s] %s\n\n", i+1, strings.ToUpper(csvSanitizeSeverity(f.Severity)), nz(f.Name, nz(f.VulnClass, "未分类")))
			if strings.TrimSpace(f.Summary) != "" {
				fmt.Fprintf(&b, "%s\n\n", f.Summary)
			}
			if f.PoC != "" {
				// 同一个围栏闭合风险，见 report/findings.go 的 fencedCode。
				fmt.Fprintf(&b, "**PoC / 证据：**\n\n%s\n\n", fencedCode(f.PoC))
			}
		}
	}

	return b.String()
}

func nz(s, d string) string {
	if strings.TrimSpace(s) == "" {
		return d
	}
	return s
}
