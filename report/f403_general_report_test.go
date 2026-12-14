package report

import (
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/Autumn-27/artex/db"
)

func TestF403GeneralMarkdownRendersAllSectionsAndDedupsMirrorFacts(t *testing.T) {
	nodeID10 := int64(10)
	now := time.Date(2026, 12, 14, 10, 30, 0, 0, time.UTC)

	goals := []*db.Node{
		{ID: 1, Kind: db.KindGoal, State: "met", Payload: json.RawMessage(`{"text":"完成技术选型调研 | 对比 3 套方案","reason":"已输出完整对比表"}`)},
		{ID: 2, Kind: db.KindGoal, State: "open", Payload: json.RawMessage(`{"text":"补充基准压测脚本"}`)},
		{ID: 3, Kind: db.KindGoal, State: "abandoned", Payload: json.RawMessage(`{"text":"旧方案兼容层","note":"不再需要"}`)},
		nil,
	}
	deliverables := []*db.Deliverable{
		{
			ID:           101,
			TaskID:       7,
			NodeID:       &nodeID10,
			Kind:         db.DeliverableKindReport,
			Title:        "框架对比报告",
			Summary:      "从吞吐、生态和运维成本对比了 A/B/C 三套方案。",
			ContentMD:    "### 核心结论\n\n方案 B 综合最优。",
			ArtifactPath: "reports/framework-comparison.md",
			Status:       db.DeliverableStatusVerified,
			Worker:       "general-w1",
			CreatedAt:    now,
		},
		{
			ID:           102,
			TaskID:       7,
			Kind:         db.DeliverableKindCode,
			Title:        "压测工具原型",
			Summary:      "并发压测 CLI 原型。",
			ArtifactPath: "src/bench/main.go",
			Status:       db.DeliverableStatusFinal,
			Worker:       "general-w2",
			CreatedAt:    now,
		},
		nil,
	}
	facts := []*db.Node{
		{ID: 9, Kind: db.KindFact, State: db.StateOrigin, Payload: json.RawMessage(`{"summary":"origin root"}`)},
		{ID: 10, Kind: db.KindFact, State: "confirmed", Payload: json.RawMessage(`{"summary":"交付物镜像节点（按 NodeID 去重）"}`)},
		{ID: 11, Kind: db.KindFact, State: "confirmed", Payload: json.RawMessage(`{"summary":"交付物镜像节点（按 payload.deliverable 去重）","deliverable":true}`)},
		{ID: 12, Kind: db.KindFact, State: "confirmed", Payload: json.RawMessage(`{"summary":"方案 B 内存占用低 42%","detail":"8 核压测下 RSS 峰值 310MB","evidence":"bench -n 10000 -> 310MB","confidence":"observed"}`)},
	}

	md := GeneralMarkdown(GeneralInput{
		Title:        "架构技术选型",
		Goal:         "调研并交付可落地选型报告与原型",
		GeneratedAt:  now,
		Goals:        goals,
		Deliverables: deliverables,
		Facts:        facts,
		Tokens:       db.TokenUsage{InputTokens: 12000, OutputTokens: 3400, CacheReadTokens: 5000},
		IntentsTotal: 6,
		IntentsDone:  5,
	})

	mustContain := []string{
		"# 任务执行总结报告 — 架构技术选型",
		"## 目标与里程碑达成情况",
		"[x] 已达成 (met)",
		"[ ] 进行中 (open)",
		"[-] 已放弃 (abandoned)",
		`完成技术选型调研 \| 对比 3 套方案`,
		"## 交付物与产物",
		"### 报告 (report)（1 项）",
		"### 代码与实现 (code)（1 项）",
		"`reports/framework-comparison.md`",
		"`src/bench/main.go`",
		"方案 B 综合最优。",
		"## 关键已确认结论",
		"方案 B 内存占用低 42%",
		"工作流完成 5/6",
		"输入 12000 / 输出 3400",
	}
	for _, want := range mustContain {
		if !strings.Contains(md, want) {
			t.Errorf("GeneralMarkdown missing %q\n--- full output ---\n%s", want, md)
		}
	}

	mustOmit := []string{
		"origin root",
		"按 NodeID 去重",
		"按 payload.deliverable 去重",
		"渗透测试报告",
		"漏洞",
	}
	for _, bad := range mustOmit {
		if strings.Contains(md, bad) {
			t.Errorf("GeneralMarkdown should not contain %q\n--- full output ---\n%s", bad, md)
		}
	}

	// Verify report group comes before code group.
	if strings.Index(md, "### 报告 (report)") > strings.Index(md, "### 代码与实现 (code)") {
		t.Errorf("expected report group before code group")
	}
}

func TestF403GeneralMarkdownEmptyTaskGraceful(t *testing.T) {
	md := GeneralMarkdown(GeneralInput{})
	for _, want := range []string{
		"# 任务执行总结报告 — 未命名任务",
		"暂未拆解里程碑目标",
		"本次尚未登记交付物",
		"暂无额外已确认结论",
	} {
		if !strings.Contains(md, want) {
			t.Errorf("empty GeneralMarkdown missing %q", want)
		}
	}
}
