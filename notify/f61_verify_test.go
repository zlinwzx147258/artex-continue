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

// 本文件是 F61 组对 F33 修复的**独立复核**，以及新发现的缺陷的回归用例。
// 与 f33_regression_test.go 分开，避免与其它组正在改的测试文件冲突。

// ---- 复核：审计 54 的「未知级别收敛」口径 ----

// TestF61UnknownSeverityContractIsConsistent 复核 F33 定下的展示层契约：
// **不**归一化大小写，任何非精确匹配的取值统一收敛成「未知级别」，绝不回显原文。
//
// 这条契约是刻意的（见 notify.go 的 normalizeSeverity 说明与 b5_severity_test.go），
// F61 确认它没被改坏。但它与 SeverityRank/AtLeast（路由判定）以及
// report.severityOrdinal（导出排序）的口径**不一致**：同一个 "HIGH" 会被判定为
// 「达到 high 门槛、应当推送」，却在消息里显示成「未知级别」，而且不计入任何
// 级别分布档。本用例把两边的实际行为都钉住，避免任何一侧被悄悄改动。
func TestF61UnknownSeverityContractIsConsistent(t *testing.T) {
	m := Message{Batch: true, WindowMinutes: 30, Items: []Item{
		{Severity: "high", Name: "a"},
		{Severity: "HIGH", Name: "b"},
		{Severity: " High ", Name: "c"},
		{Severity: "weird", Name: "d"},
	}}
	body, kept := markdownBody(m, 0)
	if kept != 4 {
		t.Fatalf("kept=%d, want 4", kept)
	}
	// 只有精确的 "high" 计入高危档；三个变体都进「未知级别」。
	if !strings.Contains(body, "🟠 高危 1") {
		t.Errorf("分布应只有 1 条精确匹配的 high，得到:\n%s", body)
	}
	if !strings.Contains(body, severityLabelUnknown+" 3") {
		t.Errorf("大小写/空白变体按既定契约收敛为未知级别，得到:\n%s", body)
	}
	// 未知取值绝不回显原文（审计 54 的注入面）。
	for _, leak := range []string{"HIGH", "weird", "High"} {
		if strings.Contains(body, leak) {
			t.Errorf("未知取值 %q 被回显进消息，构成注入面:\n%s", leak, body)
		}
	}
	// 邮件 HTML 必须与 markdown 系同口径。
	html := htmlBody(m, 0)
	if !strings.Contains(html, "🟠 高危 1") || !strings.Contains(html, severityLabelUnknown+" 3") {
		t.Errorf("邮件 HTML 的分布口径与 markdown 系不一致:\n%s", html)
	}
	// 展示层不归一化 → 配色也不归一化，保持同一口径。
	if got := feishuSeverityTemplate("HIGH"); got != "grey" {
		t.Errorf("飞书配色应与展示层同口径（未知 → grey），得到 %q", got)
	}
	// 中文/同义词永远不被推断成某一档。
	if got := SeverityLabel("严重"); got != severityLabelUnknown {
		t.Errorf("中文取值不该被推断成某一档，得到 %q", got)
	}

	// 另一侧：路由判定**是**归一化的，所以 "HIGH" 会被推送。
	// 两者并存正是 F61 上报的不一致，改动任一侧都会让这里失败。
	if !AtLeast("HIGH", "high") {
		t.Error("路由判定应把 HIGH 视为达到 high 门槛（审计 192 的修复）")
	}
	if SeverityLabel("HIGH") == SeverityLabel("high") {
		t.Error("展示层按契约不归一化——若这里相等，说明契约被改动，需同步更新 F33 的用例")
	}
}

// ---- 新发现：飞书 9499 是限流码，却被判为永久失败 ----

// TestF61FeishuRateLimitCodeIsRetryable 覆盖 F33 修复的一处**漏网**。
//
// feishu.go 的注释把 9499 归为「配置问题，重试不会自愈」，但它是飞书的
// 「too many request」频控码（阿里云 SLS 告警通知错误码表亦收录：
// 9499 / too many request / 飞书限制每个机器人每分钟最多发送 20 条消息）。
// 判成 Permanent 后 server/notifier.go 直接 FailDeliveries 终结这条投递，
// 一次限流就永久丢消息——正是审计 180 要修的那类失败。
func TestF61FeishuRateLimitCodeIsRetryable(t *testing.T) {
	for _, body := range []string{
		`{"code":9499,"msg":"too many request"}`,
		`{"code":11232,"msg":"frequency limited"}`,
	} {
		srv := capturePost(t, body, nil)
		_, err := (feishuChannel{}).Send(context.Background(), map[string]any{"webhook": srv.URL}, singleMsg())
		if err == nil {
			t.Fatalf("%s: 非 0 业务码必须报错", body)
		}
		if IsPermanent(err) {
			t.Errorf("%s: 限流是瞬时故障，判永久失败会终结投递: %v", body, err)
		}
	}
	// 配置类错误仍必须是永久失败，不能被上一行的放宽带偏。
	srv := capturePost(t, `{"code":19021,"msg":"sign match fail"}`, nil)
	_, err := (feishuChannel{}).Send(context.Background(), map[string]any{"webhook": srv.URL}, singleMsg())
	if err == nil || !IsPermanent(err) {
		t.Fatalf("19021（签名不匹配）应为永久失败，得到 %v", err)
	}
}

// ---- 新发现：邮件头 CRLF 注入 ----

// buildEmailMessage 把配置里的 from / to 原样拼进邮件头。这两个值来自渠道配置
// （管理员可写），却没有任何 CRLF 校验：发件人填
//
//	a@b.c\r\nBcc: attacker@evil.tld
//
// 就会在出站邮件里**多插一个头**。SMTP 本身不做头转义，接收端会照单全收。
func TestF61EmailRejectsHeaderInjection(t *testing.T) {
	msg := Message{Items: []Item{{Name: "x", Severity: "high"}}}

	if _, err := buildEmailMessage("a@b.c\r\nBcc: attacker@evil.tld", []string{"x@y.z"}, msg); err == nil {
		t.Error("from 里的 CRLF 必须被拒（否则注入出站邮件头）")
	}
	if _, err := buildEmailMessage("a@b.c", []string{"x@y.z\r\nBcc: attacker@evil.tld"}, msg); err == nil {
		t.Error("to 里的 CRLF 必须被拒（否则注入出站邮件头）")
	}
	// 正常值不能受影响。
	if _, err := buildEmailMessage("a@b.c", []string{"x@y.z", "p@q.r"}, msg); err != nil {
		t.Fatalf("正常地址被拒: %v", err)
	}

	// 写入路径也要拦得住：配置错误应在保存时报可见错误，而不是每次投递都失败。
	cfg := map[string]any{
		"host": "smtp.example.com", "port": float64(25),
		"from": "a@b.c\r\nBcc: attacker@evil.tld",
		"to":   []any{"x@y.z"},
	}
	if err := (emailChannel{}).Validate(cfg); err == nil {
		t.Error("Validate 应拦下带 CRLF 的发件人地址")
	}
	if _, err := (emailChannel{}).Send(context.Background(), cfg, msg); err == nil || !IsPermanent(err) {
		t.Errorf("带 CRLF 的配置应报永久失败（不是可重试的网络错误），得到 %v", err)
	}
}

// ---- 复核：doJSON 的 HTTP 状态分类（端到端，用假服务器） ----

// TestF61DoJSONStatusClassification 端到端固定 F33 与 R19 共同依赖的契约：
// 2xx 成功、429/408/5xx 可重试、其余 4xx 永久失败；且错误文本不得带出地址。
func TestF61DoJSONStatusClassification(t *testing.T) {
	cases := []struct {
		code      int
		permanent bool
	}{
		{200, false}, {204, false},
		{400, true}, {401, true}, {403, true}, {404, true},
		{408, false}, {429, false},
		{500, false}, {502, false}, {503, false},
	}
	for _, tc := range cases {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.WriteHeader(tc.code)
			_, _ = io.WriteString(w, `{"secret":"tok_abc"}`)
		}))
		url := srv.URL + "/robot/send?access_token=tok_abc"
		_, err := doJSON(context.Background(), "POST", url, nil, map[string]any{"a": 1})
		srv.Close()
		if tc.code < 300 {
			if err != nil {
				t.Errorf("HTTP %d 应成功，得到 %v", tc.code, err)
			}
			continue
		}
		if err == nil {
			t.Errorf("HTTP %d 应报错", tc.code)
			continue
		}
		if got := IsPermanent(err); got != tc.permanent {
			t.Errorf("HTTP %d: IsPermanent=%v，期望 %v（错误: %v）", tc.code, got, tc.permanent, err)
		}
		// 请求地址本身（含 query 里的凭据）绝不能出现在错误文本里。
		if strings.Contains(err.Error(), "access_token=") {
			t.Errorf("HTTP %d 的错误文本带出了请求地址: %v", tc.code, err)
		}
	}
}

// TestF61DoJSONTransportErrorRedactsCredentials 连接失败的路径同样不能带出凭据。
func TestF61DoJSONTransportErrorRedactsCredentials(t *testing.T) {
	// 127.0.0.1 上必然无监听的高位端口。
	_, err := doJSON(context.Background(), "POST",
		"http://127.0.0.1:1/robot/send?access_token=supertoken", nil, map[string]any{"a": 1})
	if err == nil {
		t.Skip("本机 1 端口意外可连，跳过")
	}
	if strings.Contains(err.Error(), "supertoken") {
		t.Errorf("传输层错误泄露了 URL 凭据: %v", err)
	}
}

// ---- 复核：错误文本不得经由响应体泄露 URL 凭据 ----

// TestF61SnippetRedactsCredentialsEchoedByPeer 覆盖 doJSON 的 4xx/5xx 分支：
// snippet 把对端响应体原样写进 last_error，而 last_error 会明文落库并由投递历史
// 接口回显（**绕过渠道配置的掩码**）。对端在错误信息里回显请求地址很常见，
// 凭据就在地址里。redactTransportError 只处理了 *url.Error，这条路径漏了。
func TestF61SnippetRedactsCredentialsEchoedByPeer(t *testing.T) {
	const token = "SNIPPETPROBE0123456789abcd"
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(400)
		_, _ = io.WriteString(w, `{"error":"invalid hook: https://oapi.dingtalk.com/robot/send?access_token=`+token+`"}`)
	}))
	defer srv.Close()

	_, err := doJSON(context.Background(), "POST", srv.URL+"/robot/send?access_token="+token, nil, map[string]any{"a": 1})
	if err == nil {
		t.Fatal("HTTP 400 应报错")
	}
	// 本机地址（host 里没有凭据）必须原样保留，否则会把有价值的排查信息抹掉；
	// 这里同时证明「有问题的只是对端回显的公网地址」。
	if !strings.Contains(err.Error(), "invalid hook") {
		t.Errorf("对端的错误说明应保留，得到 %v", err)
	}
	// 对端回显的第三方地址必须脱敏——直接断言 snippet 的行为，避免被本机
	// 地址恰好不含凭据这一巧合掩盖。
	got := snippet([]byte(`{"error":"invalid hook: https://oapi.dingtalk.com/robot/send?access_token=` + token + `"}`))
	if strings.Contains(got, token) {
		t.Errorf("对端回显的地址把凭据带进了 last_error: %s", got)
	}
	if !strings.Contains(got, "https://oapi.dingtalk.com/…") {
		t.Errorf("应保留 host 以便排查，得到 %s", got)
	}
	// 不带地址的响应体必须原样保留（否则会把有价值的排查信息一起抹掉）。
	srv2 := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(400)
		_, _ = io.WriteString(w, `{"error":"invalid webhook token"}`)
	}))
	defer srv2.Close()
	_, err2 := doJSON(context.Background(), "POST", srv2.URL, nil, nil)
	if err2 == nil || !strings.Contains(err2.Error(), "invalid webhook token") {
		t.Errorf("普通错误说明不该被改动，得到 %v", err2)
	}
}

// ---- 复核：渠道禁用 / 缺配置时的行为 ----

// TestF61ValidateErrorsArePermanent 所有渠道的 Validate 失败都必须判永久失败，
// 否则一个永远改不好的配置会被反复退避重试（伪造成网络抖动）。
func TestF61ValidateErrorsArePermanent(t *testing.T) {
	msg := Message{Items: []Item{{Name: "x", Severity: "high"}}}
	for kind, cfg := range map[string]map[string]any{
		KindDingTalk: {"webhook": "ftp://x"},
		KindFeishu:   {"webhook": "not a url"},
		KindWeCom:    {},
		KindWebhook:  {"url": ""},
		KindTelegram: {"bot_token": "t"},
	} {
		ch, ok := Get(kind)
		if !ok {
			t.Fatalf("渠道 %s 未注册", kind)
		}
		_, err := ch.Send(context.Background(), cfg, msg)
		if err == nil {
			t.Errorf("%s: 缺配置/非法地址必须报错", kind)
			continue
		}
		if !IsPermanent(err) {
			t.Errorf("%s: 配置类错误应为永久失败，得到 %v", kind, err)
		}
	}
}

// TestF61MessagePayloadsAreValidJSON 固定「请求体永远是合法 JSON」这条契约：
// 标题/摘要里的引号与换行是最容易打破它的输入。
func TestF61MessagePayloadsAreValidJSON(t *testing.T) {
	var got map[string]any
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(r.Body)
		if err := json.Unmarshal(raw, &got); err != nil {
			t.Errorf("请求体不是合法 JSON: %v\n原文: %s", err, raw)
		}
		_, _ = io.WriteString(w, `{"errcode":0,"code":0,"ok":true}`)
	}))
	defer srv.Close()

	if _, err := (dingTalkChannel{}).Send(context.Background(), map[string]any{"webhook": srv.URL}, singleMsg()); err != nil {
		t.Fatalf("钉钉投递失败: %v", err)
	}
	if _, err := (feishuChannel{}).Send(context.Background(), map[string]any{"webhook": srv.URL}, singleMsg()); err != nil {
		t.Fatalf("飞书投递失败: %v", err)
	}
	if _, err := (weComChannel{}).Send(context.Background(), map[string]any{"webhook": srv.URL}, singleMsg()); err != nil {
		t.Fatalf("企微投递失败: %v", err)
	}
	if _, err := (telegramChannel{}).Send(context.Background(), map[string]any{
		"bot_token": "1:abc", "chat_id": "1", "base_url": srv.URL,
	}, singleMsg()); err != nil {
		t.Fatalf("Telegram 投递失败: %v", err)
	}
}
