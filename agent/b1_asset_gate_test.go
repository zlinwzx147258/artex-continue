package agent

import (
	"encoding/json"
	"strings"
	"testing"
)

// TestNormalizeURIHostIP 覆盖 OCR 缺陷 6：net.ParseIP 只认规范字面量，
// 整数/八进制/十六进制写法必须被归一化成规范 IP，否则会被当域名放行，
// 使 cidr / exact_ip / fuzzy_ip 等拦截规则全部匹配不到（回环/内网拦截绕过）。
func TestNormalizeURIHostIP(t *testing.T) {
	cases := []struct {
		host    string
		want    string // 期望的规范 IP；"" = 期望按域名处理(false)
		wantOK  bool
		wantBad bool // ok 但 ip==nil：畸形写法，必须拒绝而非降级成域名
	}{
		{host: "127.0.0.1", want: "127.0.0.1", wantOK: true},
		{host: "2130706433", want: "127.0.0.1", wantOK: true},   // 十进制整体写法
		{host: "0x7f.0.0.1", want: "127.0.0.1", wantOK: true},   // 十六进制首段
		{host: "0177.0.0.1", want: "127.0.0.1", wantOK: true},   // 八进制首段
		{host: "0x7f000001", want: "127.0.0.1", wantOK: true},   // 十六进制整体
		{host: "017700000001", want: "127.0.0.1", wantOK: true}, // 八进制整体
		{host: "127.1", want: "127.0.0.1", wantOK: true},        // 省略段
		{host: "192.168.1", want: "192.168.0.1", wantOK: true},  // 尾段吃掉剩余字节
		{host: "3232235777", want: "192.168.1.1", wantOK: true},
		{host: "::1", want: "::1", wantOK: true},
		{host: "0:0:0:0:0:0:0:1", want: "::1", wantOK: true},
		{host: "::ffff:127.0.0.1", want: "127.0.0.1", wantOK: true},
		{host: "001.002.003.004", want: "1.2.3.4", wantOK: true}, // 八进制段
		{host: "0xffffffff", want: "255.255.255.255", wantOK: true},

		// 域名：必须保持原分类，不能被宽松解析吞掉
		{host: "example.com"},
		{host: "localhost"},
		{host: "0x.test"},
		{host: "a.b.c.d.example"},
		// 以下两个 inet_aton 本身就拒绝(illegal IP address string)，故同样按域名处理
		{host: "1..2"},
		{host: "0x0x1"},
		{host: "dead.beef"}, // 十六进制字母域名，段外形检查必须放它过关

		// 疑似 IP 但越界：必须 ok 且 ip==nil（拒绝），绝不能降级成域名匹配
		{host: "256.0.0.1", wantOK: true, wantBad: true},
		{host: "1.2.3.4.5", wantOK: true, wantBad: true},
		{host: "4294967296", wantOK: true, wantBad: true}, // 2^32，越界
		{host: "0x1fffffff00", wantOK: true, wantBad: true},
	}

	for _, c := range cases {
		ip, lit, ok := normalizeURIHostIP(c.host)
		if ok != c.wantOK {
			t.Errorf("normalizeURIHostIP(%q) ok=%v, want %v", c.host, ok, c.wantOK)
			continue
		}
		if !ok {
			continue
		}
		if c.wantBad {
			if ip != nil {
				t.Errorf("normalizeURIHostIP(%q) = %v, want 拒绝(ip=nil)", c.host, ip)
			}
			continue
		}
		if ip == nil || ip.String() != c.want || lit != c.want {
			t.Errorf("normalizeURIHostIP(%q) = %v/%q, want %q", c.host, ip, lit, c.want)
		}
	}
}

// TestAssetInterceptCandidatesNormalizesURLHost 断言整数写法 host 会进 ips（规范写法），
// 域名会小写进 domains，畸形 host 既不进 ips 也不进 domains。
func TestAssetInterceptCandidatesNormalizesURLHost(t *testing.T) {
	domains, ips, urls := assetInterceptCandidates(assetInputItem{
		Type: "service",
		URL:  "http://2130706433/secret",
	})
	if len(urls) != 1 {
		t.Fatalf("urls=%v, want the raw url", urls)
	}
	if len(domains) != 0 {
		t.Errorf("domains=%v, want empty — 整数写法是 IP，不是域名", domains)
	}
	if len(ips) != 1 || ips[0] != "127.0.0.1" {
		t.Errorf("ips=%v, want [127.0.0.1]", ips)
	}

	domains, ips, _ = assetInterceptCandidates(assetInputItem{Type: "service", URL: "https://Evil.Example.COM/x"})
	if len(ips) != 0 {
		t.Errorf("ips=%v, want empty", ips)
	}
	found := false
	for _, d := range domains {
		if d == "evil.example.com" {
			found = true
		}
		if strings.ToLower(d) != d {
			t.Errorf("domain %q 未小写归一", d)
		}
	}
	if !found {
		t.Errorf("domains=%v, want to contain evil.example.com", domains)
	}

	domains, ips, _ = assetInterceptCandidates(assetInputItem{Type: "service", URL: "http://256.0.0.1:8080/"})
	if len(domains) != 0 || len(ips) != 0 {
		t.Errorf("畸形 host 不应进候选: domains=%v ips=%v", domains, ips)
	}
}

// TestInjectDefaultsNullInput 覆盖 OCR 缺陷 5：入参是 JSON 字面量 null 时，
// json.Unmarshal 会把目标 map 置成 nil 且不报错，随后补默认值会 panic:
// assignment to entry in nil map。
func TestInjectDefaultsNullInput(t *testing.T) {
	schema := map[string]any{
		"type": "object",
		"properties": map[string]any{
			"mode": map[string]any{"type": "string", "default": "fast"},
		},
	}
	got := injectDefaults([]byte("null"), schema)
	var m map[string]any
	if err := json.Unmarshal(got, &m); err != nil {
		t.Fatalf("null 输入应被补成对象，得到 %q: %v", got, err)
	}
	if m["mode"] != "fast" {
		t.Fatalf("got %v, want mode=fast (默认值必须补上，而不是静默跳过)", m)
	}
	// 其它非对象字面量保持原样，不 panic。
	for _, in := range []string{`"str"`, `123`, `[1,2]`} {
		if got := injectDefaults([]byte(in), schema); string(got) != in {
			t.Errorf("injectDefaults(%q) = %q, want 原样返回", in, got)
		}
	}
	// 空入参本身是合法 JSON(null)，且缺全部参数 → 应当补出默认值对象（既有行为）。
	if got := injectDefaults(nil, schema); string(got) != `{"mode":"fast"}` {
		t.Errorf("injectDefaults(nil) = %q, want 补齐默认值", got)
	}
}

// TestInsertAssetsListAssetInterceptRulesMustNotFailOpen 用一条命中全局拦截规则的
// 资产验证闸门确实生效（修复不能把闸门改成永真）。失败加载路径由代码审查保证：
// 失败直接 return actool.Errorf，Upsert 不可达。
func TestInsertAssetsListAssetInterceptRulesMustNotFailOpen(t *testing.T) {
	d := testDB(t)
	defer d.Close()

	ts := NewToolSet(nil, "")
	ts.SetAssetStore(d.Assets(), d.Companies())

	const pat = "b1-gate-cii.example.gov.cn"
	rule, err := d.CreateAssetInterceptRule("fuzzy_domain", pat, "b1 gate test", true)
	if err != nil {
		t.Fatalf("create rule: %v", err)
	}
	defer d.Exec(`DELETE FROM asset_intercept_rules WHERE id=$1`, rule.ID)
	defer d.Exec(`DELETE FROM assets WHERE domain=$1`, pat)

	out := callInsertAssets(t, ts, map[string]any{
		"assets": []any{
			map[string]any{"type": "root_domain", "domain": pat},
		},
	})
	if results, _ := out["results"].([]any); len(results) != 0 {
		t.Fatalf("被拦截的资产仍被插入: %v", out["results"])
	}
	errsRaw, _ := out["errors"].([]any)
	if len(errsRaw) != 1 {
		t.Fatalf("errors=%v, want the intercept reason", out["errors"])
	}

	var stored int
	if err := d.QueryRow(`SELECT count(*) FROM assets WHERE domain=$1`, pat).Scan(&stored); err != nil {
		t.Fatal(err)
	}
	if stored != 0 {
		t.Fatalf("被拦截的资产仍落库 (%d 行)", stored)
	}
}
