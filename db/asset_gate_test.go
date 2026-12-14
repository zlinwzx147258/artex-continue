package db

import "testing"

// TestNormalizeURIHostIPShared 断言下沉到 db 的归一化实现与 B1 在 agent 侧加固的
// 语义完全一致（覆盖 OCR 缺陷 6）：整数/八进制/十六进制 host 必须归一化成规范 IP，
// 畸形写法必须 ok 但 ip==nil（拒绝），普通域名必须保持按域名处理。
// 这是「不再有第三份副本」的语义基线。
func TestNormalizeURIHostIPShared(t *testing.T) {
	cases := []struct {
		host    string
		want    string
		wantOK  bool
		wantBad bool
	}{
		{host: "127.0.0.1", want: "127.0.0.1", wantOK: true},
		{host: "2130706433", want: "127.0.0.1", wantOK: true},
		{host: "0x7f.0.0.1", want: "127.0.0.1", wantOK: true},
		{host: "0177.0.0.1", want: "127.0.0.1", wantOK: true},
		{host: "0x7f000001", want: "127.0.0.1", wantOK: true},
		{host: "017700000001", want: "127.0.0.1", wantOK: true},
		{host: "127.1", want: "127.0.0.1", wantOK: true},
		{host: "192.168.1", want: "192.168.0.1", wantOK: true},
		{host: "3232235777", want: "192.168.1.1", wantOK: true},
		{host: "::1", want: "::1", wantOK: true},
		{host: "0:0:0:0:0:0:0:1", want: "::1", wantOK: true},
		{host: "::ffff:127.0.0.1", want: "127.0.0.1", wantOK: true},
		{host: "001.002.003.004", want: "1.2.3.4", wantOK: true},
		{host: "0xffffffff", want: "255.255.255.255", wantOK: true},
		{host: "[::1]", want: "::1", wantOK: true},

		// 域名：必须保持原分类，不能被宽松解析吞掉
		{host: "example.com"},
		{host: "localhost"},
		{host: "0x.test"},
		{host: "a.b.c.d.example"},
		{host: "1..2"},
		{host: "0x0x1"},
		{host: "dead.beef"},

		// 疑似 IP 但越界：必须 ok 且 ip==nil（拒绝），绝不能降级成域名匹配
		{host: "256.0.0.1", wantOK: true, wantBad: true},
		{host: "1.2.3.4.5", wantOK: true, wantBad: true},
		{host: "4294967296", wantOK: true, wantBad: true},
		{host: "0x1fffffff00", wantOK: true, wantBad: true},
	}
	for _, c := range cases {
		ip, lit, ok := NormalizeURIHostIP(c.host)
		if ok != c.wantOK {
			t.Errorf("NormalizeURIHostIP(%q) ok=%v, want %v", c.host, ok, c.wantOK)
			continue
		}
		if !ok {
			continue
		}
		if c.wantBad {
			if ip != nil {
				t.Errorf("NormalizeURIHostIP(%q) = %v, want 拒绝(ip=nil)", c.host, ip)
			}
			continue
		}
		if ip == nil || ip.String() != c.want || lit != c.want {
			t.Errorf("NormalizeURIHostIP(%q) = %v/%q, want %q", c.host, ip, lit, c.want)
		}
	}
}

// TestAssetGateCandidatesLegacyHost 覆盖 db 侧共享提取逻辑。
func TestAssetGateCandidatesLegacyHost(t *testing.T) {
	domains, ips, urls, _ := AssetGateCandidates(AssetGateInput{IP: "127.0.0.1", URL: "http://2130706433/secret"})
	if len(urls) != 1 {
		t.Fatalf("urls=%v, want the raw url", urls)
	}
	if len(domains) != 0 {
		t.Errorf("domains=%v, want empty — 整数写法是 IP，不是域名", domains)
	}
	found := false
	for _, ip := range ips {
		if ip == "127.0.0.1" {
			found = true
		}
	}
	if !found {
		t.Errorf("ips=%v, want to contain 127.0.0.1（归一化后的规范写法）", ips)
	}

	_, ips, _, _ = AssetGateCandidates(AssetGateInput{URL: "http://256.0.0.1:8080/"})
	if len(ips) != 0 {
		t.Errorf("畸形 host 不应进 ips: %v", ips)
	}
}

// TestInterceptCandidatesLegacyHostNotBypassable 是问题 2 的回归测试：
// 已落库资产走 Asset.interceptCandidates 时，整数写法 host 必须同样被归一化，
// 否则 cidr / exact_ip 规则命中不到，等于「已落库资产可绕过拦截」。
func TestInterceptCandidatesLegacyHostNotBypassable(t *testing.T) {
	// 回环地址的整数写法：归一化前会被当成域名 → CIDR 规则完全不命中。
	a := &Asset{Type: "service", URL: "http://2130706433/x"}
	domains, ips, _ := a.interceptCandidates()
	if len(domains) != 0 {
		t.Fatalf("domains=%v, want empty — 2130706433 是 IP 不是域名", domains)
	}
	if r, _, ok := MatchAssetInterceptRules([]AssetInterceptRule{rule("cidr", "127.0.0.0/8", true)}, domains, ips, nil); !ok {
		t.Fatalf("已落库资产的整数写法 host 必须被 CIDR 规则命中（否则可绕过拦截）, ips=%v rule=%+v", ips, r)
	}
	if _, _, ok := MatchAssetInterceptRules([]AssetInterceptRule{rule("exact_ip", "127.0.0.1", true)}, domains, ips, nil); !ok {
		t.Fatalf("已落库资产的整数写法 host 必须被 exact_ip 规则命中, ips=%v", ips)
	}

	// 畸形 host 既不进 ips 也不进 domains：不留降级通道。
	b := &Asset{Type: "service", URL: "http://256.0.0.1:8080/"}
	bd, bi, _ := b.interceptCandidates()
	for _, d := range bd {
		if d == "256.0.0.1" {
			t.Fatalf("畸形 host 被降级成域名放行: %v", bd)
		}
	}
	for _, ip := range bi {
		if ip == "256.0.0.1" {
			t.Fatalf("畸形 host 进了 ips: %v", bi)
		}
	}

	// 正常域名资产不受影响（不能为了加固而破坏正常判定）。
	c := &Asset{Type: "service", URL: "https://portal.beijing.gov.cn:8443/app"}
	cd, _, _ := c.interceptCandidates()
	if _, _, ok := MatchAssetInterceptRules([]AssetInterceptRule{rule("fuzzy_domain", ".gov.cn", true)}, cd, nil, nil); !ok {
		t.Fatalf("正常政府域名资产仍应被 fuzzy_domain 命中, domains=%v", cd)
	}
}
