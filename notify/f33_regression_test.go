package notify

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"unicode/utf8"
)

// 本文件覆盖 F33 组在 notify 包修掉的缺陷（数据正确性 / 崩溃 / 逻辑错误）。
// 编号对应 docs/OCR-BUG-REPORT.md。R19 组正在改的 http.go / markdown.go /
// mask.go / filter.go 不在此文件的覆盖范围内。

// ---- channel.go ----

// PermanentError 是导出类型，包外可以构造出 &notify.PermanentError{}（Err 为 nil）
// 并交给日志或错误处理。此前 Error() 直接解引用 e.Err，在这里 panic——
// 把一个「报告错误」变成「进程崩溃」。
func TestPermanentErrorNilErrDoesNotPanic(t *testing.T) {
	var e *PermanentError
	if got := e.Error(); got == "" {
		t.Error("nil 接收者的 Error() 应返回可读文案而不是空串")
	}
	if got := e.Unwrap(); got != nil {
		t.Errorf("nil 接收者 Unwrap() 应为 nil，得到 %v", got)
	}
	bare := &PermanentError{}
	if got := bare.Error(); got == "" {
		t.Error("Err 为 nil 时 Error() 不应 panic 也不应为空")
	}
	if got := bare.Unwrap(); got != nil {
		t.Errorf("Err 为 nil 时 Unwrap() 应为 nil，得到 %v", got)
	}
	// IsPermanent 仍须认得它，现有语义不能丢。
	if !IsPermanent(bare) {
		t.Error("IsPermanent 应认得 Err 为 nil 的 PermanentError")
	}
	// Permanent(nil) 依旧返回 nil。
	if Permanent(nil) != nil {
		t.Error("Permanent(nil) 应返回 nil")
	}
}

// cfgInt 的 float64 分支此前直接 int(v)：配置里写 port: 587.9 会被静默截断成
// 587（实际连的端口与配置不一致，排查时几乎想不到是这里），超范围值转换更是
// 未定义结果。非法取值应回到 0，交由 Validate 报可见错误。
func TestCfgIntRejectsFractionalAndOutOfRange(t *testing.T) {
	cases := []struct {
		name string
		in   any
		want int
	}{
		{"整数 float64", float64(587), 587},
		{"小数 float64", 587.9, 0},
		{"负数小数", -0.5, 0},
		{"超出 int32 上界", float64(1 << 40), 0},
		{"超出 int32 下界", float64(-1 << 40), 0},
		{"字符串形式", "25", 25},
		{"非法字符串", "25x", 0},
		{"其它类型", true, 0},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := cfgInt(map[string]any{"k": tc.in}, "k"); got != tc.want {
				t.Errorf("cfgInt(%v)=%d，期望 %d", tc.in, got, tc.want)
			}
		})
	}
	// 端到端：小数端口必须被 Validate 拦下，而不是连到相邻端口。
	base := map[string]any{"host": "smtp.example.com", "from": "a@b.c", "to": []any{"d@e.f"}}
	base["port"] = 587.9
	if err := (emailChannel{}).Validate(base); err == nil {
		t.Error("小数端口应被判为无效端口")
	}
}

// 自定义请求头的**值**也要裁空白：注释一直承诺「键值都裁空白」，实现只处理了键。
// UI 里粘贴头值很容易带上首尾空格/换行。
func TestCfgMapTrimsHeaderValues(t *testing.T) {
	got := cfgMap(map[string]any{"headers": map[string]any{
		"  X-Token  ": " s3cret\n",
		"":            "dropped",
	}}, "headers")
	if len(got) != 1 {
		t.Fatalf("空键应被丢弃，得到 %v", got)
	}
	if v, ok := got["X-Token"]; !ok || v != "s3cret" {
		t.Errorf("值未被裁剪，得到 %q (present=%v)", v, ok)
	}
}

// ---- notify.go ----

// 审计 192：severity 入库无白名单校验，"High"/" HIGH " 这类取值此前查不到
// severityRank（序数 0），会被任何非空 min_severity 挡掉——按「高危及以上」
// 配的渠道会静默漏掉全部大小写不规范的高危漏洞。
func TestSeverityRankNormalizesCaseAndSpace(t *testing.T) {
	for _, in := range []string{"critical", "Critical", "CRITICAL", "  critical  "} {
		if got := SeverityRank(in); got != SeverityRank("critical") {
			t.Errorf("SeverityRank(%q)=%d，应等同 critical 的序数", in, got)
		}
	}
	if !AtLeast(" High ", "high") {
		t.Error("「 High 」应被判定达到 high 门槛（否则静默漏推）")
	}
	if !AtLeast("HIGH", "low") {
		t.Error("HIGH 应被判定达到 low 门槛")
	}
	// 真正的未知值仍被门槛挡在外面：存疑时不推。
	if AtLeast("weird", "low") {
		t.Error("未登记取值仍应被门槛挡住")
	}
	if AtLeast("", "low") {
		t.Error("空级别仍应被门槛挡住")
	}
	// 归一化不得放宽「未知值不达 localhost 门槛」这条底线。
	if AtLeast("严重", "low") {
		t.Error("中文取值不应被猜成某一档")
	}
}

// ---- event.go ----

// 审计 182：字段注释写明「两项均非空时渲染成『待处理 → 已修复』」，
// 而实现用 ||，只有一侧也被算成状态变更。
func TestIsStatusChangeRequiresBothSides(t *testing.T) {
	cases := []struct {
		from, to string
		want     bool
	}{
		{"pending", "fixed", true},
		{"pending", "", false},
		{"", "fixed", false},
		{"", "", false},
	}
	for _, tc := range cases {
		it := Item{FromStatus: tc.from, ToStatus: tc.to}
		if got := it.IsStatusChange(); got != tc.want {
			t.Errorf("IsStatusChange(%q→%q)=%v，期望 %v", tc.from, tc.to, got, tc.want)
		}
	}
}

// ---- html.go ----

// 审计 187：非 Batch 分支只渲染 m.Items[0]，第 2 条起被静默丢弃。
// 目前 server 侧确实只放 1 条，但该不变量一旦被破坏就是静默丢消息
// （邮件里看不到，投递记录却显示全部送达）。
func TestHTMLBodyRendersEveryItemOutsideBatch(t *testing.T) {
	m := Message{Items: []Item{
		{Name: "第一条", Severity: "high", Summary: "s1"},
		{Name: "第二条", Severity: "low", Summary: "s2"},
		{Name: "第三条", Severity: "medium", Summary: "s3"},
	}}
	body := htmlBody(m, 0)
	for _, want := range []string{"第一条", "第二条", "第三条"} {
		if !strings.Contains(body, want) {
			t.Errorf("非 Batch 正文漏掉了 %s:\n%s", want, body)
		}
	}
	// 单条时行为必须与改动前完全一致（仍是完整版渲染：含摘要）。
	one := htmlBody(Message{Items: []Item{{Name: "唯一", Severity: "high", Summary: "只有这一条"}}}, 0)
	if !strings.Contains(one, "唯一") || !strings.Contains(one, "只有这一条") {
		t.Errorf("单条渲染行为被改动:\n%s", one)
	}
	// 空消息不得产出条目块。
	if got := htmlBody(Message{}, 0); strings.Contains(got, "border-left") {
		t.Errorf("空消息不应渲染条目:\n%s", got)
	}
}

// ---- wecom.go ----

// 审计 194：errcode 用零值 int 判断时，响应里**没有** errcode 字段与
// 「errcode 显式为 0」无法区分。webhook 被误填成、或被中间代理转发到任意
// 返回 200 + {} 的端点时会被判成投递成功——消息没进任何群，投递历史却显示已送达。
func TestWeComRejectsResponseWithoutErrCode(t *testing.T) {
	empty := capturePost(t, `{}`, nil)
	_, err := (weComChannel{}).Send(context.Background(), map[string]any{"webhook": empty.URL}, singleMsg())
	if err == nil {
		t.Fatal("缺少 errcode 字段的 200 响应不能算投递成功")
	}
	if IsPermanent(err) {
		t.Error("地址配错可能是暂时的（对端返回错误页），应可重试而不是终结投递")
	}

	// 显式 errcode:0 仍必须算成功——不能把正常路径一起改坏。
	ok := capturePost(t, `{"errcode":0,"errmsg":"ok"}`, nil)
	if _, err := (weComChannel{}).Send(context.Background(), map[string]any{"webhook": ok.URL}, singleMsg()); err != nil {
		t.Fatalf("errcode 显式为 0 应算成功，得到 %v", err)
	}
}

// ---- feishu.go ----

// 审计 183：兼容分支用零值 int 判断 StatusCode，无法区分「显式为 0」与
// 「字段不存在」。标准响应用的是 code，改用指针后语义才明确。
func TestFeishuStatusCodeFieldPresenceSemantics(t *testing.T) {
	// 标准成功响应（没有 StatusCode 字段）必须成功。
	std := capturePost(t, `{"code":0,"msg":"success"}`, nil)
	if _, err := (feishuChannel{}).Send(context.Background(), map[string]any{"webhook": std.URL}, singleMsg()); err != nil {
		t.Fatalf("标准成功响应被判失败: %v", err)
	}
	// 旧版 hook 的成功响应 StatusCode 显式为 0，也必须成功。
	legacy := capturePost(t, `{"StatusCode":0,"StatusMessage":"success"}`, nil)
	if _, err := (feishuChannel{}).Send(context.Background(), map[string]any{"webhook": legacy.URL}, singleMsg()); err != nil {
		t.Fatalf("旧版成功响应被判失败: %v", err)
	}
	// 旧版非 0 仍必须报永久失败。
	bad := capturePost(t, `{"StatusCode":19021,"StatusMessage":"sign match fail"}`, nil)
	_, err := (feishuChannel{}).Send(context.Background(), map[string]any{"webhook": bad.URL}, singleMsg())
	if err == nil || !IsPermanent(err) {
		t.Fatalf("旧版非 0 StatusCode 应报永久失败，得到 %v", err)
	}
}

// 审计 186：header 配色取自 m.Items[0].Severity，但 kept 可能为 0
// （批量首条就超预算时整批被丢弃）。此时卡片标题说「无条目」，
// 配色却来自一条根本没进卡片的条目。
func TestFeishuHeaderTemplateOmittedWhenNothingKept(t *testing.T) {
	// 一张卡片装不下任何条目：每条都远超卡片上限。
	m := Message{Batch: true, Items: []Item{
		{Name: strings.Repeat("超长标题", 5000), Severity: "critical"},
	}}
	// packItemCount 保证至少返回 1，所以这里用 Items 为空的情形验证另一侧：
	if _, kept := feishuCard(Message{}); kept != 0 {
		t.Fatalf("空消息的 kept 应为 0，得到 %d", kept)
	}
	card, _ := feishuCard(Message{})
	header, _ := card["header"].(map[string]any)
	if _, hasTemplate := header["template"]; hasTemplate {
		t.Error("无条目时不该给出配色")
	}
	// 有条目时配色照旧来自首条。
	card, kept := feishuCard(m)
	if kept < 1 {
		t.Fatalf("至少应保留 1 条，得到 %d", kept)
	}
	header, _ = card["header"].(map[string]any)
	if header["template"] != "red" {
		t.Errorf("critical 应给 red 配色，得到 %v", header["template"])
	}
}

// ---- dingtalk.go / feishu.go：瞬时故障的错误分类 ----

// 审计 180：把服务商返回的所有非 0 业务码一律判 Permanent 过于激进。
// 钉钉 -1 是官方「系统繁忙，建议稍后再重试」，130101 是「send too fast」；
// 飞书 11232 是 IM 系统维度限流——都是瞬时故障，判死会永久丢消息。
func TestTransientBusinessCodesAreRetryable(t *testing.T) {
	cases := []struct {
		name string
		body string
		send func(t *testing.T, url string) error
	}{
		{"钉钉系统繁忙 -1", `{"errcode":-1,"errmsg":"系统繁忙"}`,
			func(t *testing.T, u string) error {
				_, err := (dingTalkChannel{}).Send(context.Background(), map[string]any{"webhook": u}, singleMsg())
				return err
			}},
		{"钉钉流控 130101", `{"errcode":130101,"errmsg":"send too fast"}`,
			func(t *testing.T, u string) error {
				_, err := (dingTalkChannel{}).Send(context.Background(), map[string]any{"webhook": u}, singleMsg())
				return err
			}},
		{"飞书频控 11232", `{"code":11232,"msg":"frequency limited"}`,
			func(t *testing.T, u string) error {
				_, err := (feishuChannel{}).Send(context.Background(), map[string]any{"webhook": u}, singleMsg())
				return err
			}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			srv := capturePost(t, tc.body, nil)
			err := tc.send(t, srv.URL)
			if err == nil {
				t.Fatal("非 0 业务码必须报错，否则投递失败被记成成功")
			}
			if IsPermanent(err) {
				t.Errorf("瞬时故障不该判永久失败（会终结这条投递）: %v", err)
			}
		})
	}
	// 配置类错误仍必须是永久失败，否则会无限重试一个改不好的配置。
	perm := capturePost(t, `{"errcode":310000,"errmsg":"sign not match"}`, nil)
	_, err := (dingTalkChannel{}).Send(context.Background(), map[string]any{"webhook": perm.URL}, singleMsg())
	if err == nil || !IsPermanent(err) {
		t.Fatalf("310000（签名/关键词不匹配）应为永久失败，得到 %v", err)
	}
}

// ---- webhook.go ----

// low-tail webhook.go:84：Validate 校验了 url/method/body_template，却没校验
// 自定义请求头，于是配置类错误在每次投递时才由 http.NewRequest 抛出，
// 被当成可重试的瞬时故障反复退避——一个永远改不好的配置伪装成了网络抖动。
func TestWebhookValidateRejectsBadHeaders(t *testing.T) {
	base := map[string]any{"url": "https://example.com/hook"}
	withHeaders := func(h map[string]any) map[string]any {
		cfg := map[string]any{"url": base["url"], "headers": h}
		return cfg
	}
	if err := (webhookChannel{}).Validate(withHeaders(map[string]any{"X-Token": "ok"})); err != nil {
		t.Fatalf("合法请求头被拒: %v", err)
	}
	for _, bad := range []map[string]any{
		{"X-Token:": "v"},             // 冒号不是 token 字符
		{"X Token": "v"},              // 空格不是 token 字符
		{"X-Token": "v\r\nX-Evil: 1"}, // 头值注入：换行会插出新头
		{"X-Token": "v\x00"},          // 控制字符
	} {
		if err := (webhookChannel{}).Validate(withHeaders(bad)); err == nil {
			t.Errorf("非法请求头 %v 应被 Validate 拦下（否则会被误判成可重试错误）", bad)
		}
	}
	// Send 路径也必须把这类配置判为**永久**失败（Validate 的错误已走 Permanent）。
	var captured http.Header
	srv := capturePost(t, `{"ok":true}`, func(t *testing.T, _ map[string]any, r *http.Request) {
		captured = r.Header.Clone()
	})
	cfg := map[string]any{
		"url":          srv.URL,
		"headers":      map[string]any{"content-type": "text/plain"},
		"content_type": "application/json",
	}
	if _, err := (webhookChannel{}).Send(context.Background(), cfg, batchMsg(1)); err != nil {
		t.Fatalf("投递失败: %v", err)
	}
	if captured == nil {
		t.Fatal("未取到请求头")
	}
	// low-tail webhook.go:130：content_type 与自定义头的合并存在大小写冲突，
	// 两个键同时存在时 Header.Set 的最终结果取决于 map 的随机遍历顺序。
	if got := captured.Values("Content-Type"); len(got) != 1 || got[0] != "application/json" {
		t.Errorf("Content-Type 应被显式配置唯一确定为 application/json，得到 %v", got)
	}
}

// 兜底防线：即使经由别的路径构造出非法头，doJSON 也不该把带换行的值发出去。
func TestDoJSONRejectsInjectedHeaderValue(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(200)
		_, _ = io.WriteString(w, `{"ok":true}`)
	}))
	defer srv.Close()
	_, err := doJSON(context.Background(), "POST", srv.URL,
		map[string]string{"X-Token": "v\r\nX-Evil: 1"}, map[string]any{"a": 1})
	if err == nil {
		t.Fatal("带换行的头值必须被拒（否则构成头注入）")
	}
}

// ---- render.go：预算是各渠道自己传的，这里只锁语义不回归 ----

// 审计 193 的修复点在 telegram.go（把条目分隔符算进计量）。这里端到端确认
// 汇总消息既不超过字符上限，kept 也不至于虚高到「声称送达却已被截掉」。
func TestTelegramPackingAccountsForSeparators(t *testing.T) {
	m := batchMsg(400)
	text, kept := telegramHTML(m)
	if kept <= 0 || kept > len(m.Items) {
		t.Fatalf("kept=%d 越界", kept)
	}
	// 每条至少占一行，kept 条必须都能在正文里找到编号。
	for i := 0; i < kept; i++ {
		if !strings.Contains(text, itoa(i+1)+". ") {
			t.Fatalf("第 %d 条被声明送达但正文里找不到:\n%.300s", i+1, text)
		}
	}
	if got := utf8.RuneCountInString(text); got > telegramTextLimit {
		t.Errorf("正文 %d 字符超过 Telegram 上限 %d", got, telegramTextLimit)
	}
}
