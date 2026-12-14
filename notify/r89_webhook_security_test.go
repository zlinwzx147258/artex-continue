package notify

import (
	"context"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

// ============================================================================
// R89 · notify 安全审查回归（webhook.go 出口面 + 其余未过 ocr 的 5 个渠道文件）
//
// 全部断言都对应一次实测（R89）。
// 本文件只钉「已确证并已修」与「已确证但刻意不改」两类事实。
// ============================================================================

// --- 1. SSRF：IPv4-translated (RFC2765, ::ffff:0:0:0/96) ----------------------

// R89-1 · R82 的自述缺口 ⑥：「::ffff:0:0:0/96 我判定不可达但未实测」。
//
// R82 为 notify 补了三种 IPv4 嵌入形态（::/96、64:ff9b::/96、2002::/16），
// 但 IPv4-**translated**（::ffff:0:a.b.c.d）不在表内，而它既不被 To4() 接走
// （To4 只认 v4-mapped ::ffff:a.b.c.d），也不命中任何 IsLoopback/IsLinkLocal
// 判据 —— 与 R82 修的 ::7f00:1 是**同一个**漏洞形状，只是前缀不同。
//
// 本轮实测（本机 R89 探针）：`validateHTTPURL("http://[::ffff:0:a9fe:a9fe]/…")`
// 返回 **nil**（放行），而同一地址的 v4 直写形式 `http://169.254.169.254/…`
// 被拒。即「保存配置时就能得到提示」这个设计意图（dingtalk.go:154 注释）
// 在该形态下失效。
//
// 诚实限定：本机存在 TUN/fake-ip 代理（Meta 网卡 198.18.0.1/30、
// HTTP_PROXY=127.0.0.1:31077），它把 192.0.2.1:9 / 203.0.113.9:9 这类
// **不存在**的地址也接受成连接，因此本机**无法**用「dial 成功」证明可达性。
// 用监听端 accept 作为唯一判据时，连 R82 报告的 ::7f00:1 也没有 accept
// —— 所以这里只主张「守卫缺一个候选形态」，不主张「已可利用」。
func TestR89TranslatedFormMustBeBlocked(t *testing.T) {
	t.Setenv(AllowLocalTargetsEnv, "")
	mustBlock := []string{
		"::ffff:0:7f00:1",      // IPv4-translated 包 127.0.0.1（本轮缺口）
		"::ffff:0:127.0.0.1",   // 同上，点分写法
		"::ffff:0:0:127.0.0.1", // 同上，写全 8 组
		"::ffff:0:a9fe:a9fe",   // 包 169.254.169.254（云元数据）
		// R82 已覆盖的三种形态，防回归。
		"::7f00:1", "::a9fe:a9fe", "64:ff9b::7f00:1", "2002:7f00:1::",
	}
	for _, s := range mustBlock {
		ip := net.ParseIP(s)
		if ip == nil {
			t.Fatalf("%s 不是 IP 字面量，测试前提失效", s)
		}
		if !isBlockedDialIP(ip) {
			t.Errorf("isBlockedDialIP(%s) = false，应被拒绝（与 ::7f00:1 同形的守卫缺口）", s)
		}
		if err := validateHTTPURL("http://[" + s + "]:80/hook"); err == nil {
			t.Errorf("validateHTTPURL(http://[%s]:80/hook) = nil，保存配置阶段也漏了", s)
		}
	}
}

// R89-2 · 防「修过头」：embeddedIPv4 是**取出嵌入的 v4 再判**，不是把那一段
// 前缀整块封掉。所以 translated 形态里包着**公网** v4 的地址必须照常放行
// （93.184.216.34 是 example.com 的地址），而正常公网 IPv6 一个都不能误杀。
func TestR89TranslatedFormDoesNotOverBlock(t *testing.T) {
	t.Setenv(AllowLocalTargetsEnv, "")
	mustAllow := []string{
		"::ffff:0:5db8:d822",   // 包 93.184.216.34（公网）
		"::ffff:0:808:808",     // 包 8.8.8.8（公网）
		"::ffff:0:a00:1",       // 包 10.0.0.1（RFC1918 刻意放行）
		"::ffff:0:c0a8:101",    // 包 192.168.1.1（RFC1918 同上）
		"2001:db8:1:2::",       // 公网 IPv6，尾 32 位为 0（R82 防误杀用例）
		"2606:4700::1111",      // 公网 IPv6
		"2a00:1450:4001::200e", // 公网 IPv6
		"::ffff:10.0.0.1",      // v4-mapped 的 RFC1918：私网放行口径一致
	}
	for _, s := range mustAllow {
		ip := net.ParseIP(s)
		if ip == nil {
			t.Fatalf("%s 不是 IP 字面量，测试前提失效", s)
		}
		if isBlockedDialIP(ip) {
			t.Errorf("isBlockedDialIP(%s) = true，误伤了合法目标", s)
		}
	}
	// 写入路径同样不能被误杀。
	for _, raw := range []string{"https://oapi.dingtalk.com/robot/send", "http://10.0.0.9/hook"} {
		if err := validateHTTPURL(raw); err != nil {
			t.Errorf("validateHTTPURL(%s) 应通过: %v", raw, err)
		}
	}
}

// --- 2. webhook.go · 自定义请求头的注入面 ------------------------------------

// R89-3 · headers 里的值有 CRLF 校验，但 `content_type`（同一个文件的另一个
// 配置项，最终也变成请求头）**完全没走这道校验**。
//
// 危害不是「多插一个头」（Go 的 HTTP/1.1 写出侧会把 CR/LF 换成空格，
// header.go:139 headerNewlineToSpace），而是**静默丢头**：HTTP/2 侧
// httpguts.ValidHeaderFieldValue 判定为非法后 `continue`（write.go:368），
// Content-Type 被整条丢掉，接收端拿到「有 body、无 Content-Type」的请求，
// 而客户端**报成功**；而 Go 的 transport 按 ALPN 自动选 h1/h2，同一个配置
// 在两次投递里可能得到两种结果。
//
// 这条与 webhook.go:99-102 自己写下的理由（「头名/头值是**配置**错误，
// 应在写入路径报可见错误，而不是伪装成网络抖动」）是同一个口径。
func TestR89WebhookContentTypeMustBeHeaderSafe(t *testing.T) {
	cases := []struct{ name, ct string }{
		{"CRLF 试图注入额外头", "application/json\r\nX-Injected: 1"},
		{"裸 LF", "application/json\nX-Injected: 1"},
		{"裸 CR", "application/json\rX"},
	}
	for _, c := range cases {
		err := (webhookChannel{}).Validate(map[string]any{
			"url": "https://example.com/hook", "content_type": c.ct,
		})
		if err == nil {
			t.Errorf("%s: Validate(content_type=%q) = nil，含控制字符的内容类型应被拒", c.name, c.ct)
			continue
		}
		if !strings.Contains(err.Error(), "content_type") && !strings.Contains(err.Error(), "Content-Type") {
			t.Errorf("%s: 错误信息应指明是 content_type 的问题，得到: %v", c.name, err)
		}
	}
	// 正常值必须照常通过（含参数与 charset，这是最常见的合法写法）。
	for _, ct := range []string{"application/json", "application/json; charset=utf-8", "text/plain"} {
		if err := (webhookChannel{}).Validate(map[string]any{
			"url": "https://example.com/hook", "content_type": ct,
		}); err != nil {
			t.Errorf("合法 content_type %q 被拒: %v", ct, err)
		}
	}
	// 运行时也不能再发出坏头：Send 走同一条 Validate。
	t.Setenv(AllowLocalTargetsEnv, "1")
	var hit bool
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		hit = true
		_, _ = w.Write([]byte(`{"errcode":0}`))
	}))
	defer srv.Close()
	_, err := (webhookChannel{}).Send(context.Background(), map[string]any{
		"url": srv.URL + "/hook", "method": "POST",
		"content_type": "application/json\r\nX-Injected: 1",
	}, Message{Items: []Item{{Severity: "high"}}})
	if err == nil {
		t.Error("Send 带着 CRLF content_type 却成功了")
	}
	if !IsPermanent(err) {
		t.Errorf("坏 content_type 是配置错误，必须判为永久失败（否则会退避重试）；得到: %v", err)
	}
	if hit {
		t.Error("坏配置不该发出任何请求")
	}
}

// R89-4 · headers 值里的 CRLF 注入在**配置阶段**就被挡住（记录型断言：
// 这是 R82 之前就有的正确行为，本轮只钉边界，不修改）。
func TestR89HeaderValueCRLFRejected(t *testing.T) {
	for _, v := range []string{"a\rb", "a\nb", "v\r\nX-Evil: 1", "v\nX-Evil: 1", "a\x00b", "a\x7fb", "a\x0bb"} {
		if err := validateHeaderValue("X-Test", v); err == nil {
			t.Errorf("validateHeaderValue(%q) = nil，控制字符应被拒", v)
		}
	}
	if err := validateHeaderValue("X-Test", "a\tb"); err != nil {
		t.Errorf("制表符是合法折叠空白，不应被拒: %v", err)
	}
	if err := validateHeaderName("X-测试"); err == nil {
		t.Error("非 ASCII 头名应被拒")
	}
}

// R89-5 · 记录型断言（**刻意不改**，只报告）：`validateHeaderValue` 只遍历
// **字节**，所以 U+0085(NEL) / U+2028(LS) 这类「编码后不含 ASCII 控制字节、
// 但被 Unicode 定义为换行」的字符会通过校验。实测后果：HTTP/1.1 侧照常发出
// （obs-text 合法），HTTP/2 侧被 Go 整条丢弃。收紧它会拒掉一个按 RFC 7230
// 合法的配置，属于口径取舍而非漏洞，故只钉现状。
func TestR89NonASCIILineBreaksCurrentlyPassValidator(t *testing.T) {
	for _, v := range []string{"a\u0085b", "a\u2028b", "a\u2029b"} {
		if err := validateHeaderValue("X-Test", v); err != nil {
			t.Errorf("现状已变：validateHeaderValue(%q) 现在返回 %v；"+
				"若这是有意的收紧，请同步更新报告 R89-5 与「不改」的理由", v, err)
		}
	}
}

// R89-6 · 记录型断言（**刻意不改**）：保留头名（Host / Content-Length /
// Transfer-Encoding）不被本包拒绝，但**实测无效**——接收端看到的是真实
// Host、真实 Content-Length，TE 被忽略。Go 已经在写出侧接管了这三个，
// 所以「自定义头能改协议元数据」在本栈上不成立，不构成漏洞。
func TestR89ReservedHeaderNamesAreIneffective(t *testing.T) {
	t.Setenv(AllowLocalTargetsEnv, "1")
	var gotHost, gotCL, gotTE string
	var bodyLen int
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotHost, gotCL, gotTE = r.Host, r.Header.Get("Content-Length"), r.Header.Get("Transfer-Encoding")
		bodyLen = int(r.ContentLength)
		_, _ = w.Write([]byte(`{"errcode":0}`))
	}))
	defer srv.Close()
	_, err := (webhookChannel{}).Send(context.Background(), map[string]any{
		"url": srv.URL + "/hook", "method": "POST",
		"headers": map[string]any{
			"Host": "evil.internal", "Content-Length": "999", "Transfer-Encoding": "chunked",
		},
	}, Message{Items: []Item{{Severity: "high"}}})
	if err != nil {
		t.Fatalf("投递失败（与头伪造无关）: %v", err)
	}
	if gotHost == "evil.internal" {
		t.Error("Host 被自定义头覆盖了 —— 这**是**一个真实缺陷，请重新评估")
	}
	if gotCL == "999" || bodyLen == 999 {
		t.Error("Content-Length 被自定义头覆盖了 —— 这**是**一个真实缺陷")
	}
	if gotTE != "" {
		t.Error("Transfer-Encoding 被自定义头注入了 —— 这**是**一个真实缺陷")
	}
	t.Logf("接收端看到 Host=%q CL=%q TE=%q ContentLength=%d（均为 Go 侧的真实值）", gotHost, gotCL, gotTE, bodyLen)
}

// --- 3. 凭据不回显（webhook.go 错误路径） -----------------------------------

// R89-7 · 自定义 URL 与自定义头是 webhook 的 SecretKeys，错误路径必须脱敏。
// 覆盖：传输失败（凭据在 path/query/userinfo）、对端 4xx **回显请求地址**、
// 以及 header 里的 Authorization。
//
// userinfo 之所以安全：redactRequestTarget 是白名单口径——只保留
// scheme+host，`u.User`（含账号密码）根本不在输出里。实测确认。
func TestR89WebhookErrorsNeverLeakCredentials(t *testing.T) {
	const secret = "SUPERSECRETTOKEN123"
	t.Setenv(AllowLocalTargetsEnv, "1")
	for _, raw := range []string{
		"http://127.0.0.1:1/hook/" + secret + "?access_token=" + secret,
		"http://user:" + secret + "@127.0.0.1:1/hook",
		"http://127.0.0.1:1/hook?key=" + secret,
	} {
		_, err := (webhookChannel{}).Send(context.Background(),
			map[string]any{"url": raw, "method": "POST"}, Message{Items: []Item{{Severity: "high"}}})
		if err == nil {
			t.Fatalf("%s 应投递失败", raw)
		}
		if strings.Contains(err.Error(), secret) {
			t.Errorf("传输失败错误里泄露了凭据: %v", err)
		}
	}
	// 对端在 4xx 正文里回显完整请求地址 —— last_error 会明文落库并由投递历史回显。
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(400)
		fmt.Fprintf(w, `{"error":"invalid hook: https://user:%s@%s%s"}`, secret, r.Host, r.URL.String())
	}))
	defer srv.Close()
	_, err := (webhookChannel{}).Send(context.Background(),
		map[string]any{"url": srv.URL + "/hook/" + secret + "?key=" + secret, "method": "POST"},
		Message{Items: []Item{{Severity: "high"}}})
	if err == nil {
		t.Fatal("对端 400 应返回错误")
	}
	if strings.Contains(err.Error(), secret) {
		t.Errorf("对端回显地址时泄露了凭据: %v", err)
	}
	// 自定义头里的 Authorization 也不能出现在错误里。
	_, err = (webhookChannel{}).Send(context.Background(), map[string]any{
		"url": "http://127.0.0.1:1/hook", "method": "POST",
		"headers": map[string]any{"Authorization": "Bearer " + secret},
	}, Message{Items: []Item{{Severity: "high"}}})
	if err == nil || strings.Contains(err.Error(), secret) {
		t.Errorf("自定义头凭据泄露: %v", err)
	}
	// 裸地址（不可解析）路径也不能回显。
	if got := validateHTTPURL("http://user:" + secret + "@127.0.0.1/%zz"); got == nil ||
		strings.Contains(got.Error(), secret) {
		t.Errorf("validateHTTPURL 泄露或未报错: %v", got)
	}
}

// --- 4. 模板（webhook.go 的注入面本体） --------------------------------------

// R89-8 · 模板引擎是 text/template，**不是**用户可控的 format string。
//
// 实测：模板里的 `%s` / `%v` / `%!s(MISSING)` 全部原样输出（无格式化求值），
// 所以不存在 fmt.Sprintf 那类越界读。同时 missingkey=zero 只在 map 上生效，
// 上下文是结构体，所以未知字段是硬错误。这两条都是**正确**的现状，钉住防退化。
func TestR89TemplateIsNotAFormatString(t *testing.T) {
	body, err := renderWebhookBody(`{"t":"{{.Title}} %s %v %n %!s(MISSING)"}`,
		Message{Items: []Item{{Severity: "high", Name: "pwn"}}})
	if err != nil {
		t.Fatalf("模板应渲染成功: %v", err)
	}
	for _, verb := range []string{"%s", "%v", "%n", "%!s(MISSING)"} {
		if !strings.Contains(body, verb) {
			t.Errorf("格式串谓词 %s 被求值了，说明渲染走了 fmt 路径: %s", verb, body)
		}
	}
	// 未知字段必须是硬错误（不能静默变空）。
	if _, err := renderWebhookBody(`{"x":{{.NoSuchField}}}`, Message{}); err == nil {
		t.Error("未知字段应报错")
	}
	// 模板不能调用数据里的方法/函数（call 对非函数报错）。
	if _, err := renderWebhookBody(`{"x":{{call .Title}}}`, Message{}); err == nil {
		t.Error("call 非函数应报错")
	}
	// 模板自带的 define/template 只影响渲染结果，拿不到进程里的任何东西。
	if b, err := renderWebhookBody(`{"x":{{define "y"}}1{{end}}{{template "y"}}}`, Message{}); err != nil || !strings.Contains(b, "1") {
		t.Errorf("define/template 行为异常: %q %v", b, err)
	}
}

// R89-9 · 渲染结果必须是合法 JSON 才能发出：这挡住了「标题里一个引号让整段
// body 失去 JSON 合法性」被静默发出去的情形（配置错误 -> 永久失败）。
func TestR89RenderedBodyMustBeValidJSON(t *testing.T) {
	_, err := (webhookChannel{}).Send(context.Background(), map[string]any{
		"url": "https://example.com/hook", "method": "POST",
		// 未用 json 函数转义，标题里的引号会破坏 JSON —— 必须报配置错误且不发出。
		"body_template": `{"name":"{{.Title}}"}`,
	}, Message{Items: []Item{{Severity: "high", Name: `he said "hi"`}}})
	if err == nil {
		t.Fatal("非法 JSON 的渲染结果不应被发出")
	}
	if !IsPermanent(err) {
		t.Errorf("模板渲染出非法 JSON 是配置错误，应永久失败: %v", err)
	}
}
