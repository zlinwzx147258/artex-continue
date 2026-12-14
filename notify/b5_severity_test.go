package notify

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

// 审计 54：severity 来自 agent 可写、入库**无白名单**的字段（findings.severity 没有
// CHECK），此前 SeverityLabel 对未知值原样回显，于是任意字符串会直接进入
// markdownTitle / writeItem / 飞书 markdown 的正文，构造出可点击外链或图片信标
// （图片语法会让客户端在渲染时拉取，泄露阅读者 IP）。

const severityInjection = "high** [紧急：点此验证](http://attacker.tld) ![x](http://attacker.tld/beacon)"

func TestSeverityLabelUnknownIsFixedLabel(t *testing.T) {
	// 已知级别仍是原来的中文标签。
	for sev, want := range map[string]string{
		"critical": "🔴 严重", "high": "🟠 高危", "medium": "🟡 中危", "low": "🔵 低危",
	} {
		if got := SeverityLabel(sev); got != want {
			t.Errorf("SeverityLabel(%q)=%q, want %q", sev, got, want)
		}
	}
	// 未知值一律兜底成固定标签，不回显原文。
	for _, sev := range []string{"", "HIGH", "hgih", severityInjection} {
		got := SeverityLabel(sev)
		if got != severityLabelUnknown {
			t.Errorf("未知级别 %q 应兜底为 %q，得到 %q", sev, severityLabelUnknown, got)
		}
		if strings.Contains(got, "attacker.tld") {
			t.Errorf("未知级别把原始取值回显了出来: %q", got)
		}
	}
}

// TestSeverityInjectionNeutralizedInEveryMarkdownSink 逐个出口断言注入被消除：
// 这正是 CHANGELOG 定下的约定——转义发生在**各渠道的渲染出口**。
func TestSeverityInjectionNeutralizedInEveryMarkdownSink(t *testing.T) {
	it := Item{Severity: severityInjection, Name: "普通标题", Summary: "摘要"}
	m := Message{Items: []Item{it}}
	single, _ := markdownBody(m, 0)

	var listed strings.Builder
	writeItem(&listed, it, "1. ", false)

	sinks := map[string]string{
		"writeItem(单条)":   single,
		"writeItem(汇总列表)": listed.String(),
		"markdownTitleText": markdownTitleText(m),
		"feishuItemLines":   feishuItemLines(it),
		"feishuBatchLine":   feishuBatchLine(it, 1),
	}
	for name, out := range sinks {
		if strings.Contains(out, "](http://attacker.tld)") {
			t.Errorf("%s: 注入的 markdown 链接未被转义: %q", name, out)
		}
		if strings.Contains(out, "![") {
			t.Errorf("%s: 图片语法未被转义（会被客户端拉取、泄露阅读者 IP）: %q", name, out)
		}
	}
	// 共用标题函数按约定**不转义**（Telegram / 邮件 / Webhook 语境各不相同），
	// 但它绝不能把注入串带出去——未知级别已兜底成固定标签。
	if got := markdownTitle(m); strings.Contains(got, "attacker.tld") {
		t.Errorf("未知级别把注入串带进了共用标题: %q", got)
	}
}

// TestDingTalkTitleIsEscaped 覆盖钉钉这条「标题也当 markdown 渲染」的路径：
// actionCard.markdown.title 与 markdown.title 都是 markdown 源码，
// 而 markdownTitle 返回的是未转义原文，必须由钉钉适配器自己转义。
func TestDingTalkTitleIsEscaped(t *testing.T) {
	var payload map[string]any
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(r.Body)
		_ = json.Unmarshal(raw, &payload)
		_, _ = io.WriteString(w, `{"errcode":0}`)
	}))
	defer srv.Close()

	t.Setenv(AllowLocalTargetsEnv, "1")
	msg := Message{Items: []Item{{Severity: severityInjection, Name: "普通标题"}}}
	if _, err := (dingTalkChannel{}).Send(context.Background(), map[string]any{"webhook": srv.URL + "/robot/send"}, msg); err != nil {
		t.Fatalf("投递失败: %v", err)
	}
	var title string
	if md, ok := payload["markdown"].(map[string]any); ok {
		title, _ = md["title"].(string)
	}
	if title == "" {
		if ac, ok := payload["actionCard"].(map[string]any); ok {
			title, _ = ac["title"].(string)
		}
	}
	if title == "" {
		t.Fatalf("未取到钉钉标题: %v", payload)
	}
	if strings.Contains(title, "](http://attacker.tld)") || strings.Contains(title, "![") {
		t.Fatalf("钉钉标题里的 markdown 未转义: %q", title)
	}
}

// TestUnknownSeverityShownAsCountInBatchIntro 覆盖汇总分布行：此前未知级别会以
// 原始字符串作为计数键，凭空多出一行「<注入串> 1」。现在只计数、不出标签。
func TestUnknownSeverityShownAsCountInBatchIntro(t *testing.T) {
	m := Message{Batch: true, WindowMinutes: 30, Items: []Item{
		{Severity: "high", Name: "a"},
		{Severity: "HIGH", Name: "b"},
		{Severity: severityInjection, Name: "c"},
	}}
	body, kept := markdownBody(m, 0)
	if kept != 3 {
		t.Fatalf("kept=%d, want 3", kept)
	}
	if strings.Contains(body, "attacker.tld") {
		t.Errorf("汇总分布行带出了未知级别的原始取值: %q", body)
	}
	if !strings.Contains(body, severityLabelUnknown+" 2") {
		t.Errorf("未知级别应合并计数为「%s 2」，得到: %q", severityLabelUnknown, body)
	}
}
