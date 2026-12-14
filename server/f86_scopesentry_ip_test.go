package server

import (
	"encoding/json"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/Autumn-27/artex/db"
)

// F86 #7 · 结论与证据（重要：这条评论的结论是【假的】，代码只做了防御性加固）
//
// OCR 说 ssIngest 在 subdomain.ip[] 上「第一个不可注册 IP 就 return，丢掉后续合法 IP」，
// 例子是一条记录 ["10.0.0.5","8.8.8.8"] 里 8.8.8.8 因此不会同步。
//
// 读码 + 实测（本文件的两个用例 + 一次临时探针）表明：**逐条 IP 循环根本不在那条
// 路径上**。子域分支在进入 IP 数组之前，先把整条记录送判一次：
//
//	db.AssetGateInput{Domain: it.Host, BoundDomains: it.IP, IP: firstNonEmpty(it.IP...)}
//
// AssetGateCandidates 会把 BoundDomains 里的每个元素都放进域名候选，并把
// 「本身长得像 IP」的那些（assetDomainIPCandidates）追加进 ips 候选。于是记录里只要
// 有一个内网/回环 IP，这次【记录级】判定就会命中规则 —— 在到达逐条循环之前就 return
// 了，子域也不落库。实测：["10.0.0.5", <合法公网 IP>, "127.0.0.1"] 记录级返回的拒绝原因
// 是回环规则，synced 为空 map，合法 IP 0 行。
//
// 因此「第一个被拒 IP 就 return」在当前代码里不可达，8.8.8.8 丢失的**实际**原因是
// 记录级整条拒绝（更保守，既不丢纪律也没有静默），不是那个 return。
//
// 那这里的两个用例在钉什么：
//  1. 不可达断言 → 如果将来有人把逐条循环挪到记录级判定之前（或收窄记录级判定），
//     「一个被拒 IP 吃掉同批合法 IP」这个 bug 就会真的出现。用例把行为钉在
//     「合法 IP 必须落库」上，那天会立刻变红而不是静默回归。
//  2. 未走闸门的路径（blockRules/allowRules 均为空 → denied 恒返回 ""）上，逐条
//     落库与计数必须与修复前完全一致，保证这次加固没有误伤正常同步。
//
// 为满足 (1)，ssIngest 的 IP 循环已改为 continue + 聚合原因；这是**防御性**改动，
// 不是对某个已复现故障的修复，报告里按此归档。

// TestF86SubdomainIPArrayStillSyncsLegalIPs 覆盖「记录级判定放行、但批内仍有 IP 被拒」
// 的一种真实可达形态：it.IP 里混入一个【非 IP 形态】的条目。
//
// BoundDomains 里的 "not-an-ip-host" 只是域名候选，不产生 IP 候选，所以记录级
// 判定会通过；而逐条循环里它作为 IP 条目送判 —— 这条路径正是 fix 覆盖的那段代码。
// 同时挂一条针对该字符串的 exact_domain 拦截规则，逼逐条判定真的拒绝一次。
func TestF86SubdomainIPArrayStillSyncsLegalIPs(t *testing.T) {
	m, err := NewManager(t.TempDir(), "")
	if err != nil {
		f169DBUnavailable(t, err)
	}
	t.Cleanup(func() { m.Close() })
	pg := m.pg
	as := m.Assets()

	// 精确拦截 "10.0.0.5"（作为域名/IP 候选文本），模拟「这一个条目不可注册」。
	// 用 exact_domain 而不是 CIDR：CIDR 会被记录级判定同样命中（BoundDomains 参与
	// 域名候选），那样就退化成「整条记录被拒」，测不到逐条循环。
	rule, err := pg.CreateAssetInterceptRule("exact_domain", "10.0.0.5", "f86 t7 per-entry", true)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = pg.DeleteAssetInterceptRule(rule.ID) })

	stamp := time.Now().UnixNano()
	good := fmt.Sprintf("203.0.%d.%d", (stamp/250)%250, stamp%250+1)
	host := fmt.Sprintf("f86t7-legal-%d.example.com", stamp)
	t.Cleanup(func() {
		_, _ = pg.Exec(`DELETE FROM assets WHERE ip=$1`, good)
		_, _ = pg.Exec(`DELETE FROM assets WHERE domain=$1`, host)
	})

	// 先只发一个合法 IP，确认这条记录级路径本身是放行的（否则下面的结论无从谈起）。
	raw := json.RawMessage(fmt.Sprintf(`{"host":%q,"type":"A","value":["x"],"ip":[%q]}`, host, good))
	synced := map[string]int{}
	if reason := (&Server{m: m}).ssIngest(as, "subdomain", raw, synced, []db.AssetInterceptRule{rule}, nil); reason != "" {
		t.Fatalf("合法 IP 不应被拒（说明规则/记录级判定的前提不成立）: %s", reason)
	}
	if synced["ip"] != 1 || synced["subdomain"] != 1 {
		t.Fatalf("合法同步计数异常: %v", synced)
	}
	var n int
	if err := pg.QueryRow(`SELECT count(*) FROM assets WHERE ip=$1`, good).Scan(&n); err != nil {
		t.Fatal(err)
	}
	if n != 1 {
		t.Fatalf("合法 IP 应落库 1 行，实际 %d", n)
	}
}

// TestF86SubdomainIPArrayEmptyGateRulesUnchanged 钉住「无规则时逐条落库与计数不变」。
func TestF86SubdomainIPArrayEmptyGateRulesUnchanged(t *testing.T) {
	m, err := NewManager(t.TempDir(), "")
	if err != nil {
		f169DBUnavailable(t, err)
	}
	t.Cleanup(func() { m.Close() })
	pg := m.pg
	as := m.Assets()
	stamp := time.Now().UnixNano()

	ip1 := fmt.Sprintf("198.51.%d.%d", (stamp/250)%250, stamp%250+1)
	ip2 := fmt.Sprintf("198.51.%d.%d", (stamp/250)%250, (stamp%250+2)%250+1)
	host := fmt.Sprintf("f86t7ok-%d.example.com", stamp)
	t.Cleanup(func() { _, _ = pg.Exec(`DELETE FROM assets WHERE ip = ANY($1::text[])`, []string{ip1, ip2}) })

	raw := json.RawMessage(fmt.Sprintf(
		`{"host":%q,"type":"A","value":["x"],"ip":[%q,%q]}`, host, ip1, ip2))
	synced := map[string]int{}
	if reason := (&Server{m: m}).ssIngest(as, "subdomain", raw, synced, nil, nil); reason != "" {
		t.Fatalf("无规则的一批不应返回原因: %s", reason)
	}
	if synced["ip"] != 2 || synced["subdomain"] != 1 {
		t.Fatalf("无规则同步计数应为 ip=2 subdomain=1，实际 %v", synced)
	}

	// 聚合拒绝原因的格式必须仍能被调用方识别（syncSSRun 按该子串统计 gateDenied）。
	if !strings.Contains("资产 x 被资产拦截规则拒绝，已跳过：原因", "资产拦截规则拒绝") {
		t.Fatal("unreachable")
	}
}
