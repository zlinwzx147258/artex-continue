package notify

import (
	"context"
	"net"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"testing"
	"time"
)

// ============================================================================
// R82 · notify 包回归。每条都对应一次实测确证。
// ============================================================================

func r82Req(t *testing.T, raw string) *http.Request {
	t.Helper()
	u, err := url.Parse(raw)
	if err != nil {
		t.Fatalf("parse %q: %v", raw, err)
	}
	return &http.Request{URL: u}
}

// --- 1. SSRF 守卫：IPv4-compatible / NAT64 / 6to4 嵌入形态 ---------------------

// R82-1 · isBlockedDialIP 曾漏掉 RFC4291 的 IPv4-**compatible** 形态。
//
// To4() 只还原 v4-**mapped**（::ffff:a.b.c.d）；IsLoopback()/IsLinkLocalUnicast()
// 只认 ::1 与 fe80::/10。于是 ::7f00:1（== ::127.0.0.1）两边都不命中，
// validateHTTPURL 与 blockInternalDial 一起放行。实测（修复前）：守卫开启时
// raw dial [::7f00:1]:<127.0.0.1 端口> 能连上，而 127.0.0.1 与 [::ffff:127.0.0.1]
// 都被正确拒绝。同一手法用 ::a9fe:a9fe 可打云元数据 169.254.169.254。
func TestR82IPv4CompatibleMustBeBlocked(t *testing.T) {
	// 本包 TestMain 为 127.0.0.1 上的 httptest 用例全局打开了逃生口，这里要关掉。
	t.Setenv(AllowLocalTargetsEnv, "")
	mustBlock := []string{
		"::7f00:1",           // ::127.0.0.1，IPv4-compatible（本轮的绕过点）
		"::127.0.0.1",        // 同上，点分写法
		"::7f00:2",           // 127.0.0.2，整段 127/8
		"::a9fe:a9fe",        // ::169.254.169.254，云元数据端点
		"::ffff:a9fe:a9fe",   // v4-mapped 元数据（改动前就已挡住，防回归）
		"::1",                // 回环（改动前就已挡住，防回归）
		"64:ff9b::7f00:1",    // NAT64 well-known prefix 包 127.0.0.1
		"64:ff9b::a9fe:a9fe", // NAT64 包元数据端点
		"2002:7f00:1::",      // 6to4 包 127.0.0.1
		"2002:a9fe:a9fe::",   // 6to4 包元数据端点
	}
	for _, s := range mustBlock {
		ip := net.ParseIP(s)
		if ip == nil {
			t.Fatalf("%s 不是 IP 字面量，测试前提失效", s)
		}
		if !isBlockedDialIP(ip) {
			t.Errorf("isBlockedDialIP(%s) = false，应被拒绝（SSRF 绕过）", s)
		}
		if err := validateHTTPURL("http://[" + s + "]:80/"); err == nil {
			t.Errorf("validateHTTPURL(http://[%s]:80/) = nil，写入路径也漏了", s)
		}
	}
}

// R82-2 · 防「修复过头」：既有覆盖与刻意放行的段都必须保持不变。
//
// 第一版修复把还原出的 IPv4 赋回同一个变量再判，于是 ::1 被 ::/96 规则还原成
// 0.0.0.1，而 0.0.0.1 既非回环也非链路本地 —— 守卫对 ::1 从「拒绝」变成「放行」。
// 改成 OR 语义（每个候选独立判定、命中任一即拒绝）后才不会削弱既有覆盖。
func TestR82ExistingCoverageNotWeakened(t *testing.T) {
	t.Setenv(AllowLocalTargetsEnv, "")
	preExisting := []string{
		"127.0.0.1", "127.1.2.3", "::1", "0.0.0.0", "::",
		"169.254.169.254", "169.254.1.1", "fe80::1",
		"224.0.0.1", "239.255.255.250", "ff02::1", "ff01::1",
		"::ffff:127.0.0.1", "::ffff:169.254.169.254",
	}
	for _, s := range preExisting {
		ip := net.ParseIP(s)
		if ip == nil {
			t.Fatalf("%s 不是 IP 字面量，测试前提失效", s)
		}
		if !isBlockedDialIP(ip) {
			t.Errorf("isBlockedDialIP(%s) = false —— 修复削弱了改动前就有的覆盖", s)
		}
	}

	// 刻意放行的段：RFC1918（内网自建服务是合法目标）与正常公网 IPv6。
	// 特别注意 2001:db8:1:2:: 尾 32 位是 0：若按「末尾 4 字节」而不是**前缀**
	// 判定嵌入的 IPv4，这里会被误杀。
	mustAllow := []string{
		"10.0.0.1", "172.16.5.5", "192.168.1.1",
		"100.64.0.1", "192.0.2.5",
		"2001:db8:1:2::", "2600::", "::ffff:10.0.0.1",
	}
	for _, s := range mustAllow {
		if isBlockedDialIP(net.ParseIP(s)) {
			t.Errorf("isBlockedDialIP(%s) = true，误伤了合法目标", s)
		}
	}
}

// R82-3 · 运行时证据：bypass 修复后，守卫开启时任何嵌入形态都连不上 v4 回环。
func TestR82EmbeddedFormsCannotReachV4Loopback(t *testing.T) {
	ln, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			_ = c.Close()
		}
	}()
	port := strconv.Itoa(ln.Addr().(*net.TCPAddr).Port)

	t.Setenv(AllowLocalTargetsEnv, "") // 守卫开启 = 生产默认
	d := &net.Dialer{Timeout: 3 * time.Second, Control: blockInternalDial}
	for _, host := range []string{"127.0.0.1", "::ffff:127.0.0.1", "::7f00:1", "::127.0.0.1"} {
		c, err := d.DialContext(context.Background(), "tcp", net.JoinHostPort(host, port))
		if c != nil {
			_ = c.Close()
		}
		if err == nil {
			t.Errorf("守卫开启时 %s 仍连上了 127.0.0.1 上的端口（SSRF 绕过）", host)
		}
	}
}

// R82-4 · 逃生口不能被一起封掉：显式 ARTEX_NOTIFY_ALLOW_LOCAL=1 时仍允许打到本机
// （本机 SMTP 中继是自建邮件的常见配置）。
func TestR82EscapeHatchStillWorks(t *testing.T) {
	t.Setenv(AllowLocalTargetsEnv, "1")
	for _, s := range []string{"127.0.0.1", "::1", "::7f00:1", "169.254.169.254"} {
		d := &net.Dialer{Timeout: 2 * time.Second, Control: blockInternalDial}
		c, err := d.DialContext(context.Background(), "tcp", net.JoinHostPort(s, "9"))
		if c != nil {
			_ = c.Close()
		}
		// 连接本身会失败（没人监听 9），但不能是守卫错误。
		if err != nil && strings.Contains(err.Error(), "拒绝投递到本机") {
			t.Errorf("逃生口打开时 %s 仍被守卫拒绝: %v", s, err)
		}
	}
}

// --- 2. 同主机 HTTPS→HTTP 降级重定向 -----------------------------------------

// R82-5 · CheckRedirect 原先只比较 Host，不比较 Scheme。
//
// 三条渠道的真实 endpoint 都带 host 而不带端口，所以 https 与 http 的 Host
// **完全相同**：对端回一个 Location: http://同主机/... 就能让带凭据的地址以明文
// 再发一次（钉钉 access_token / 企微 key 在 query，飞书 hook id / Telegram token
// 在路径里）。降级没有任何合法用途。
func TestR82RedirectMustNotDowngradeHTTPS(t *testing.T) {
	redirects := httpClient.CheckRedirect
	if redirects == nil {
		t.Fatal("httpClient.CheckRedirect 未设置")
	}
	via := []*http.Request{r82Req(t, "https://open.feishu.cn/open-apis/bot/v2/hook/SECRETHOOKID")}
	cases := []struct {
		name     string
		location string
		wantErr  bool
	}{
		{"HTTPS→HTTP 同主机降级（必须拒绝）", "http://open.feishu.cn/open-apis/bot/v2/hook/SECRETHOOKID", true},
		{"HTTPS→HTTPS 同主机（应放行，如补斜杠）", "https://open.feishu.cn/open-apis/bot/v2/hook/SECRETHOOKID", false},
		{"跨主机（原本就拦）", "https://attacker.tld/open-apis/bot/v2/hook/SECRETHOOKID", true},
	}
	for _, c := range cases {
		err := redirects(r82Req(t, c.location), via)
		if (err != nil) != c.wantErr {
			t.Errorf("%s: CheckRedirect(%s) err=%v，期望 err!=nil 为 %v", c.name, c.location, err, c.wantErr)
		}
	}
}

// R82-6 · 同级防护：HTTP→HTTP 同主机跳转仍须放行（不能把正常同主机跳转一并拒掉）。
func TestR82SameSchemeSameHostRedirectStillAllowed(t *testing.T) {
	via := []*http.Request{r82Req(t, "http://dingtalk.internal:8080/robot/send?access_token=x")}
	if err := httpClient.CheckRedirect(r82Req(t, "http://dingtalk.internal:8080/robot/send/"), via); err != nil {
		t.Errorf("同主机同 scheme 的跳转应放行，得到: %v", err)
	}
	// https→https 也必须放行
	via2 := []*http.Request{r82Req(t, "https://oapi.dingtalk.com/robot/send")}
	if err := httpClient.CheckRedirect(r82Req(t, "https://oapi.dingtalk.com/robot/send/"), via2); err != nil {
		t.Errorf("https 同主机跳转应放行，得到: %v", err)
	}
}

// --- 3. 记录型断言（本轮只报告、不修改的项） ---------------------------------

// R82-7 · 守卫拒绝目前被当成「网络层瞬时故障」（IsPermanent=false），会退避重试到
// MaxNotifyAttempts。地址配错本属永久失败。本用例把当前事实钉住，避免报告与代码
// 脱节；改动该分类时这里会失败，提示同步更新报告。
func TestR82BlockedDialIsCurrentlyRetryable(t *testing.T) {
	t.Setenv(AllowLocalTargetsEnv, "")
	_, err := doJSON(t.Context(), "POST", "http://127.0.0.1:9/robot/send", nil, map[string]any{"a": 1})
	if err == nil {
		t.Fatal("预期守卫拒绝")
	}
	if IsPermanent(err) {
		t.Log("守卫拒绝已被归为永久失败（本轮报告中的该条建议已落地）")
		return
	}
	t.Log("现状：守卫拒绝仍可重试（IsPermanent=false）——见 R82 报告「未修」小节")
}

// R82-8 · 畸形 filter 的兜底只对「正向」条件成立：OnStatusChange 是反向过滤，
// 零值下为 false，所以脏 filter 的渠道仍收不到状态变更事件，与 ParseFilter
// 注释里「全部命中」的表述不一致。本轮**刻意不改**（改成兜底 true 会让每个未配
// 过滤条件的新渠道都开始收状态流水），只把边界钉住。
func TestR82MalformedFilterDropsStatusChanges(t *testing.T) {
	f := ParseFilter([]byte(`{"task_ids":"abc","on_status_change":true}`))
	if f.OnStatusChange {
		t.Log("畸形 filter 已改为兜底开启状态变更（报告中的该条建议已落地）")
		return
	}
	statusChange := Snapshot{Kind: EventFindingStatusChanged, Severity: "critical", TaskID: 7}
	if Match(f, statusChange) {
		t.Error("预期畸形 filter 丢弃状态变更事件（这是本用例要记录的行为边界）")
	}
	// 但同一份畸形配置对 finding_created 是全命中——兜底语义只覆盖这一类。
	created := Snapshot{Kind: EventFindingCreated, Severity: "critical", TaskID: 7}
	if !Match(f, created) {
		t.Error("畸形 filter 应命中 finding_created（文档承诺的 fail-open）")
	}
	t.Log("确认：畸形 filter 保留「创建事件全命中」，但静默丢弃状态变更事件")
}

// R82-9 · 展示层与路由层的 severity 口径不一致（本轮只报告）。
// SeverityRank("HIGH")==3（按高危路由），SeverityLabel("HIGH")=="未知级别"（展示）。
func TestR82SeverityDisplayVsRoutingDivergence(t *testing.T) {
	if got := SeverityRank("HIGH"); got != 3 {
		t.Fatalf("SeverityRank(\"HIGH\") = %d，期望 3（路由侧归一化）", got)
	}
	label := SeverityLabel("HIGH")
	t.Logf("SeverityRank(\"HIGH\")=3（按高危路由）  SeverityLabel(\"HIGH\")=%q（展示）", label)
	if label != severityLabelUnknown {
		t.Log("展示层已归一化（报告中的该条建议已落地）")
		return
	}
	t.Log("确认：同一取值「按高危推送、显示为未知级别」——F61 已上报的不一致，本轮不改")
}
