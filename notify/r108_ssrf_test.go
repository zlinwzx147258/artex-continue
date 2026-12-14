package notify

import (
	"net"
	"strings"
	"testing"
)

// R108 probes. These only *report* the guard matrix (via t.Log) so the auditor can
// read the full table; a failure means a form that should be blocked is not, or a
// public address was over-blocked. No real external target is ever dialed.

// r108Forms is the candidate matrix for isBlockedDialIP / validateHTTPURL.
var r108Forms = []struct {
	literal string // as accepted by isBlockedDialIP
	url     string // as it would appear in a channel config
	blocked bool   // expected: true = must be rejected
	note    string
}{
	{"127.0.0.1", "http://127.0.0.1/hook", true, "基线 v4 回环"},
	{"127.0.0.1", "http://127.0.0.1./hook", true, "尾点"},
	{"::1", "http://[::1]/hook", true, "v6 回环"},
	{"::7f00:1", "http://[::7f00:1]/hook", true, "R82 v4-compatible 十六进制"},
	{"::127.0.0.1", "http://[::127.0.0.1]/hook", true, "R82 v4-compatible 点分"},
	{"::a9fe:a9fe", "http://[::a9fe:a9fe]/hook", true, "R82 元数据 compatible"},
	{"::ffff:0:7f00:1", "http://[::ffff:0:7f00:1]/hook", true, "R89 IPv4-translated 写全"},
	{"::ffff:0:a9fe:a9fe", "http://[::ffff:0:a9fe:a9fe]/hook", true, "R89 translated 元数据"},
	{"::ffff:127.0.0.1", "http://[::ffff:127.0.0.1]/hook", true, "v4-mapped（To4 路径）"},
	{"::ffff:0:0:0:0:7f00:1", "http://[::ffff:0:0:0:0:7f00:1]/hook", true, "R89 结构性覆盖：多零组"},
	{"169.254.169.254", "http://169.254.169.254/latest/meta-data/", true, "云元数据 v4"},
	{"::", "http://[::]/hook", true, "未指定 v6"},
	{"0.0.0.0", "http://0.0.0.0/hook", true, "未指定 v4"},
	{"224.0.0.1", "http://224.0.0.1/hook", true, "组播 v4"},
	{"ff02::1", "http://[ff02::1]/hook", true, "组播 v6"},
	{"fe80::1", "http://[fe80::1]/hook", true, "链路本地 v6"},
	{"fe80::1%eth0", "http://[fe80::1%25eth0]/hook", true, "v6 zone id"},
	{"64:ff9b::7f00:1", "http://[64:ff9b::7f00:1]/hook", true, "NAT64 回环"},
	{"2002:7f00:1::1", "http://[2002:7f00:1::1]/hook", true, "6to4 回环（v4 在第2..5字节）"},
	{"", "http://localhost/hook", true, "localhost 名（配置期非字面 IP）"},
	{"", "http://localhost./hook", true, "localhost 尾点"},
	{"", "http://LOCALHOST/hook", true, "localhost 大写"},
	{"", "http://l0calh0st/hook", true, "形近字（DNS 名，守卫不负责）"},
	{"", "http://2130706433/hook", true, "inet_aton 整数"},
	{"", "http://0x7f000001/hook", true, "inet_aton 十六进制"},
	{"", "http://017700000001/hook", true, "inet_aton 八进制"},
	{"", "http://127.1/hook", true, "inet_aton 短式"},
	{"", "http://evil.com@127.0.0.1/hook", true, "@ 混淆"},
	{"", "http://metadata.google.internal/hook", true, "云元数据别名（DNS）"},
	{"", "http://169.254.169.254.nip.io/hook", true, "nip.io 元数据（DNS）"},
	{"", "http://[::]:80/hook", true, "未指定 v6 带端口"},
	// 不得误杀
	{"93.184.216.34", "http://93.184.216.34/hook", false, "公网 v4"},
	{"2606:4700::1111", "http://[2606:4700::1111]/hook", false, "公网 v6"},
	{"", "https://open.feishu.cn/hook", false, "飞书真实 endpoint"},
	{"", "https://example.com/hook", false, "普通域名"},
	{"::ffff:0:5db8:d822", "http://[::ffff:0:5db8:d822]/hook", false, "R89 已钉：translated 公网"},
}

func TestR108SSRFGuardMatrix(t *testing.T) {
	t.Setenv(AllowLocalTargetsEnv, "") // 生产默认：守卫开启
	for _, f := range r108Forms {
		var litRes, urlRes string
		if f.literal != "" {
			ip := net.ParseIP(f.literal)
			if ip == nil {
				litRes = "PARSE-FAIL"
			} else if isBlockedDialIP(ip) {
				litRes = "BLOCK"
			} else {
				litRes = "allow"
			}
		} else {
			litRes = "n/a"
		}
		err := validateHTTPURL(f.url)
		if err != nil {
			urlRes = "BLOCK"
		} else {
			urlRes = "allow"
		}
		verdict := "OK"
		if f.blocked && (litRes == "allow" || urlRes == "allow") {
			verdict = "!! 配置期放行"
		}
		if !f.blocked && (litRes == "BLOCK" || urlRes == "BLOCK") {
			verdict = "!! 误杀"
		}
		t.Logf("%-24s lit=%-10s validateHTTPURL=%-6s %-14s %s",
			f.url, litRes, urlRes, f.note, verdict)
	}
}

// TestR108DialControlOnResolvedAddress records what blockInternalDial does with the
// address shapes Control actually receives. Control is invoked with the *resolved*
// target, so any name that resolves to a blocked IP is rejected there (DNS
// rebinding defence) — this test pins that shape without doing any DNS lookup.
func TestR108DialControlOnResolvedAddress(t *testing.T) {
	t.Setenv(AllowLocalTargetsEnv, "")
	cases := []struct {
		addr string
		want string // "block" | "allow" | "err"
	}{
		{"127.0.0.1:80", "block"},
		{"[::1]:80", "block"},
		{"[::ffff:127.0.0.1]:80", "block"},
		{"169.254.169.254:80", "block"},
		{"[fe80::1]:80", "block"},
		{"[fe80::1%eth0]:80", "block"},
		{"93.184.216.34:443", "allow"},
		{"10.0.0.5:25", "allow"}, // RFC1918 刻意放行（本机 SMTP 中继）
		{"0x7f000001:80", "err"}, // 非字面 IP → ParseIP nil → fail-closed
		{"[::7f00:1]:80", "block"},
	}
	for _, c := range cases {
		err := blockInternalDial("tcp", c.addr, nil)
		got := "allow"
		if err != nil {
			if strings.Contains(err.Error(), "无法解析") {
				got = "err"
			} else {
				got = "block"
			}
		}
		mark := "OK"
		if got != c.want {
			mark = "!! 与预期不符"
		}
		t.Logf("Control(%s) -> %-6s want=%-6s %s (%v)", c.addr, got, c.want, mark, err)
		if got == "allow" && c.want != "allow" {
			t.Errorf("blockInternalDial(%s) 放行了守卫目标", c.addr)
		}
	}
}
