package report

import (
	"encoding/json"
	"fmt"
	"sort"
	"strings"
	"time"

	"github.com/Autumn-27/artex/db"
)

// GeneralInput bundles the task state rendered by GeneralMarkdown for General Work Mode
// (`mode == "general"`). Security Mode continues to use Input + Markdown in report.go.
type GeneralInput struct {
	Title        string
	Goal         string
	GeneratedAt  time.Time
	Goals        []*db.Node        // KindGoal nodes (met/open/abandoned)
	Deliverables []*db.Deliverable // full deliverables (with ContentMD)
	Facts        []*db.Node        // KindFact nodes (confirmed non-origin facts)
	// Optional execution & token summary fields (zero values are omitted cleanly).
	Tokens       db.TokenUsage
	IntentsTotal int
	IntentsDone  int
}

type generalGoalView struct {
	ID    int64
	State string
	Text  string
	Note  string
}

type generalFactView struct {
	ID            int64
	Summary       string
	Detail        string
	Evidence      string
	Confidence    string
	IsDeliverable bool
}

func parseGeneralGoal(n *db.Node) (generalGoalView, bool) {
	if n == nil {
		return generalGoalView{}, false
	}
	var p struct {
		Text   string `json:"text"`
		Reason string `json:"reason"`
		Note   string `json:"note"`
	}
	if err := json.Unmarshal(n.Payload, &p); err != nil {
		return generalGoalView{
			ID:    n.ID,
			State: nz(n.State, "open"),
			Text:  "⚠️ 里程碑载荷解析失败：" + err.Error(),
		}, true
	}
	note := strings.TrimSpace(p.Reason)
	if note == "" {
		note = strings.TrimSpace(p.Note)
	}
	return generalGoalView{
		ID:    n.ID,
		State: nz(n.State, "open"),
		Text:  nz(p.Text, fmt.Sprintf("里程碑 #%d", n.ID)),
		Note:  note,
	}, true
}

func parseGeneralFact(n *db.Node) (generalFactView, bool) {
	if n == nil || strings.EqualFold(strings.TrimSpace(n.State), db.StateOrigin) {
		return generalFactView{}, false
	}
	var p struct {
		Summary     string `json:"summary"`
		Detail      string `json:"detail"`
		Evidence    string `json:"evidence"`
		Confidence  string `json:"confidence"`
		Deliverable bool   `json:"deliverable"`
	}
	if err := json.Unmarshal(n.Payload, &p); err != nil {
		return generalFactView{
			ID:      n.ID,
			Summary: "⚠️ 结论载荷解析失败：" + err.Error(),
		}, true
	}
	if strings.TrimSpace(p.Summary) == "" && strings.TrimSpace(p.Detail) == "" {
		return generalFactView{}, false
	}
	return generalFactView{
		ID:            n.ID,
		Summary:       nz(p.Summary, p.Detail),
		Detail:        strings.TrimSpace(p.Detail),
		Evidence:      strings.TrimSpace(p.Evidence),
		Confidence:    strings.TrimSpace(p.Confidence),
		IsDeliverable: p.Deliverable,
	}, true
}

func goalStateLabel(state string) string {
	switch strings.ToLower(strings.TrimSpace(state)) {
	case "met":
		return "[x] 已达成 (met)"
	case "abandoned":
		return "[-] 已放弃 (abandoned)"
	default:
		return "[ ] 进行中 (open)"
	}
}

func deliverableKindOrder(kind string) int {
	switch strings.ToLower(strings.TrimSpace(kind)) {
	case db.DeliverableKindReport:
		return 0
	case db.DeliverableKindAnalysis:
		return 1
	case db.DeliverableKindCode:
		return 2
	case db.DeliverableKindDataset:
		return 3
	case db.DeliverableKindDocument:
		return 4
	case db.DeliverableKindMilestone:
		return 5
	case db.DeliverableKindArtifact:
		return 6
	default:
		return 7
	}
}

func deliverableKindLabel(kind string) string {
	switch strings.ToLower(strings.TrimSpace(kind)) {
	case db.DeliverableKindReport:
		return "报告 (report)"
	case db.DeliverableKindAnalysis:
		return "分析结论 (analysis)"
	case db.DeliverableKindCode:
		return "代码与实现 (code)"
	case db.DeliverableKindDataset:
		return "数据集 (dataset)"
	case db.DeliverableKindDocument:
		return "文档 (document)"
	case db.DeliverableKindMilestone:
		return "里程碑成果 (milestone)"
	case db.DeliverableKindArtifact:
		return "产物 / 附件 (artifact)"
	default:
		return sanitizeHeadingText(nz(kind, "其他"))
	}
}

func deliverableStatusLabel(status string) string {
	switch strings.ToLower(strings.TrimSpace(status)) {
	case db.DeliverableStatusVerified:
		return "verified"
	case db.DeliverableStatusFinal:
		return "final"
	case db.DeliverableStatusDraft:
		return "draft"
	case db.DeliverableStatusArchived:
		return "archived"
	default:
		return sanitizeInlineText(nz(status, "final"))
	}
}

func sanitizeHeadingText(s string) string {
	s = strings.ReplaceAll(s, "\r\n", " ")
	s = strings.ReplaceAll(s, "\n", " ")
	s = strings.ReplaceAll(s, "\r", " ")
	return strings.TrimSpace(s)
}

func sanitizeInlineText(s string) string {
	return sanitizeHeadingText(s)
}

func escapeMDTableCell(s string) string {
	s = sanitizeHeadingText(s)
	s = strings.ReplaceAll(s, "|", "\\|")
	return s
}

func inlineCode(s string) string {
	s = sanitizeInlineText(s)
	ticks := "`"
	for _, run := range backtickRuns(s) {
		if run >= len(ticks) {
			ticks = strings.Repeat("`", run+1)
		}
	}
	if strings.HasPrefix(s, "`") || strings.HasSuffix(s, "`") {
		return ticks + " " + s + " " + ticks
	}
	return ticks + s + ticks
}

// GeneralMarkdown renders a structured executive work summary in Markdown for
// General Work Mode tasks:
//
//	# 任务执行总结报告 — <Title>
//	## 目标与里程碑达成情况
//	## 交付物与产物
//	## 关键已确认结论
func GeneralMarkdown(in GeneralInput) string {
	var b strings.Builder
	genAt := in.GeneratedAt
	if genAt.IsZero() {
		genAt = time.Now()
	}

	// Collect goals + stats first for the executive header.
	goals := make([]generalGoalView, 0, len(in.Goals))
	goalsMet, goalsOpen, goalsAbandoned := 0, 0, 0
	for _, n := range in.Goals {
		gv, ok := parseGeneralGoal(n)
		if !ok {
			continue
		}
		goals = append(goals, gv)
		switch strings.ToLower(strings.TrimSpace(gv.State)) {
		case "met":
			goalsMet++
		case "abandoned":
			goalsAbandoned++
		default:
			goalsOpen++
		}
	}

	// Filter non-nil deliverables and track their mirror KindFact node IDs so the
	// confirmed-facts section does not repeat deliverables verbatim.
	deliverables := make([]*db.Deliverable, 0, len(in.Deliverables))
	deliverableNodeIDs := make(map[int64]bool, len(in.Deliverables))
	for _, d := range in.Deliverables {
		if d == nil {
			continue
		}
		deliverables = append(deliverables, d)
		if d.NodeID != nil && *d.NodeID > 0 {
			deliverableNodeIDs[*d.NodeID] = true
		}
	}

	// Filter non-origin, non-deliverable facts.
	facts := make([]generalFactView, 0, len(in.Facts))
	for _, n := range in.Facts {
		if n != nil && deliverableNodeIDs[n.ID] {
			continue
		}
		fv, ok := parseGeneralFact(n)
		if !ok || fv.IsDeliverable {
			continue
		}
		facts = append(facts, fv)
	}

	fmt.Fprintf(&b, "# 任务执行总结报告 — %s\n\n", sanitizeHeadingText(nz(in.Title, "未命名任务")))
	fmt.Fprintf(&b, "- **任务目标**：%s\n", sanitizeInlineText(nz(in.Goal, "（未指定）")))
	fmt.Fprintf(&b, "- **生成时间**：%s\n", genAt.Format("2006-01-02 15:04:05"))
	fmt.Fprintf(&b, "- **里程碑进展**：已达成 **%d** / 总计 **%d**（进行中 %d，已放弃 %d）\n",
		goalsMet, len(goals), goalsOpen, goalsAbandoned)
	fmt.Fprintf(&b, "- **交付物产出**：**%d** 项；已确认结论：**%d** 条\n", len(deliverables), len(facts))
	totalTokens := in.Tokens.InputTokens + in.Tokens.OutputTokens
	if in.IntentsTotal > 0 || totalTokens > 0 {
		var parts []string
		if in.IntentsTotal > 0 {
			parts = append(parts, fmt.Sprintf("工作流完成 %d/%d", in.IntentsDone, in.IntentsTotal))
		}
		if totalTokens > 0 {
			parts = append(parts, fmt.Sprintf("Token 消耗 输入 %d / 输出 %d（缓存读 %d / 写 %d）",
				in.Tokens.InputTokens, in.Tokens.OutputTokens, in.Tokens.CacheReadTokens, in.Tokens.CacheWriteTokens))
		}
		fmt.Fprintf(&b, "- **执行与资源**：%s\n", strings.Join(parts, "；"))
	}
	b.WriteString("\n")

	// Section 1: Milestones / Goals
	b.WriteString("## 目标与里程碑达成情况\n\n")
	if len(goals) == 0 {
		b.WriteString("_暂未拆解里程碑目标。_\n\n")
	} else {
		b.WriteString("| # | 状态 | 里程碑目标 | 备注 |\n")
		b.WriteString("| --- | --- | --- | --- |\n")
		for i, g := range goals {
			note := escapeMDTableCell(g.Note)
			if note == "" {
				note = "—"
			}
			fmt.Fprintf(&b, "| %d | %s | %s | %s |\n",
				i+1, goalStateLabel(g.State), escapeMDTableCell(g.Text), note)
		}
		b.WriteString("\n")
	}

	// Section 2: Deliverables & Artifacts grouped by kind
	b.WriteString("## 交付物与产物\n\n")
	if len(deliverables) == 0 {
		b.WriteString("_本次尚未登记交付物。_\n\n")
	} else {
		grouped := make(map[string][]*db.Deliverable)
		var kinds []string
		for _, d := range deliverables {
			k := strings.ToLower(strings.TrimSpace(d.Kind))
			if k == "" {
				k = db.DeliverableKindArtifact
			}
			if _, exists := grouped[k]; !exists {
				kinds = append(kinds, k)
			}
			grouped[k] = append(grouped[k], d)
		}
		sort.SliceStable(kinds, func(i, j int) bool {
			oi, oj := deliverableKindOrder(kinds[i]), deliverableKindOrder(kinds[j])
			if oi != oj {
				return oi < oj
			}
			return kinds[i] < kinds[j]
		})
		for _, k := range kinds {
			items := grouped[k]
			fmt.Fprintf(&b, "### %s（%d 项）\n\n", deliverableKindLabel(k), len(items))
			for idx, d := range items {
				fmt.Fprintf(&b, "#### %d. [%s] %s\n\n",
					idx+1, deliverableStatusLabel(d.Status), sanitizeHeadingText(nz(d.Title, "未命名交付物")))
				if p := strings.TrimSpace(d.ArtifactPath); p != "" {
					fmt.Fprintf(&b, "- **工作区产物路径**：%s\n", inlineCode(p))
				}
				if w := strings.TrimSpace(d.Worker); w != "" {
					fmt.Fprintf(&b, "- **产出者**：%s\n", sanitizeInlineText(w))
				}
				if !d.CreatedAt.IsZero() {
					fmt.Fprintf(&b, "- **记录时间**：%s\n", d.CreatedAt.Format("2006-01-02 15:04:05"))
				}
				b.WriteString("\n")
				if s := strings.TrimSpace(d.Summary); s != "" {
					fmt.Fprintf(&b, "%s\n\n", s)
				}
				if c := strings.TrimSpace(d.ContentMD); c != "" {
					fmt.Fprintf(&b, "**详细内容：**\n\n%s\n\n", c)
				}
			}
		}
	}

	// Section 3: Key confirmed facts (excluding deliverable mirror nodes)
	b.WriteString("## 关键已确认结论\n\n")
	if len(facts) == 0 {
		b.WriteString("_暂无额外已确认结论。_\n\n")
	} else {
		const maxFactsInReport = 50
		shown := facts
		if len(shown) > maxFactsInReport {
			shown = shown[:maxFactsInReport]
		}
		for i, f := range shown {
			conf := ""
			if f.Confidence != "" {
				conf = fmt.Sprintf(" `%s`", sanitizeInlineText(f.Confidence))
			}
			fmt.Fprintf(&b, "%d. **%s**%s\n", i+1, sanitizeHeadingText(f.Summary), conf)
			if f.Detail != "" && f.Detail != f.Summary {
				fmt.Fprintf(&b, "   - 细节：%s\n", sanitizeInlineText(f.Detail))
			}
			if f.Evidence != "" {
				fmt.Fprintf(&b, "   - 依据：%s\n", inlineCode(f.Evidence))
			}
		}
		if len(facts) > maxFactsInReport {
			fmt.Fprintf(&b, "\n_（仅展示最近 %d 条，共 %d 条已确认结论。）_\n", maxFactsInReport, len(facts))
		}
		b.WriteString("\n")
	}

	return b.String()
}
