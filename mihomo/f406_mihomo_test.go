package mihomo

import (
	"archive/zip"
	"bytes"
	"compress/gzip"
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"testing"
	"time"

	"gopkg.in/yaml.v3"
)

func TestDefaultAndParseConfigJSON(t *testing.T) {
	def := DefaultConfig()
	if def.MixedPort != 17890 || def.ControllerPort != 19090 {
		t.Fatalf("unexpected default ports: mixed=%d controller=%d", def.MixedPort, def.ControllerPort)
	}
	if def.Mode != "rule" || def.LogLevel != "warning" || def.ConfigSource != "yaml" {
		t.Fatalf("unexpected default strings: mode=%q log=%q src=%q", def.Mode, def.LogLevel, def.ConfigSource)
	}
	if !def.ProxyWorkers || !def.ProxyWebSearch || !def.ProxySelfUpdate {
		t.Fatalf("expected default takeover toggles true for workers/web_search/self_update: %+v", def)
	}
	if def.ProxyLLM || def.ProxyMCPRemote || def.ProxyNotify || def.ProxyEnrichDNS || def.TunEnabled {
		t.Fatalf("expected opt-in toggles false by default: %+v", def)
	}

	// Partial JSON must preserve default booleans for omitted fields while respecting explicit false.
	parsed, err := ParseConfigJSON(`{"enabled": true, "proxy_workers": false, "proxy_llm": true}`)
	if err != nil {
		t.Fatalf("ParseConfigJSON failed: %v", err)
	}
	if !parsed.Enabled || parsed.ProxyWorkers || !parsed.ProxyLLM || !parsed.ProxyWebSearch || !parsed.ProxySelfUpdate {
		t.Fatalf("unexpected parsed config: %+v", parsed)
	}
	if parsed.MixedPort != 17890 || parsed.ControllerPort != 19090 {
		t.Fatalf("expected normalized default ports, got %d / %d", parsed.MixedPort, parsed.ControllerPort)
	}
}

func TestValidateConfigErrors(t *testing.T) {
	base := DefaultConfig()
	if err := ValidateConfig(base); err != nil {
		t.Fatalf("default config should validate: %v", err)
	}

	cases := []struct {
		name   string
		mutate func(*Config)
	}{
		{"same mixed and controller port", func(c *Config) { c.MixedPort = 18000; c.ControllerPort = 18000 }},
		{"dns matches mixed port", func(c *Config) { c.DNSPort = c.MixedPort }},
		{"dns matches controller port", func(c *Config) { c.DNSPort = c.ControllerPort }},
		{"port out of range", func(c *Config) { c.MixedPort = 70000 }},
		{"invalid mode", func(c *Config) { c.Mode = "magic" }},
		{"invalid log level", func(c *Config) { c.LogLevel = "trace" }},
		{"invalid config source", func(c *Config) { c.ConfigSource = "git" }},
		{"invalid subscription scheme", func(c *Config) { c.SubscriptionURL = "file:///etc/passwd" }},
		{"newline in custom rule", func(c *Config) { c.CustomRules = []string{"DOMAIN,a.com,DIRECT\nMATCH,REJECT"} }},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			cfg := DefaultConfig()
			tc.mutate(&cfg)
			if err := ValidateConfig(cfg); err == nil {
				t.Fatalf("expected validation error for %s", tc.name)
			}
		})
	}
}

func TestMaskSubscriptionURLAndRedactedConfig(t *testing.T) {
	rawURL := "https://alice:superpass99@sub.example.com:8443/api/v1/subscribe/secret_path_tok?token=abc123xyz&flag=clash#myfrag"
	masked := MaskSubscriptionURL(rawURL)

	if !strings.HasPrefix(masked, "https://***@sub.example.com:8443") {
		t.Fatalf("unexpected masked URL format: %q", masked)
	}
	for _, secret := range []string{"alice", "superpass99", "secret_path_tok", "abc123xyz", "token=", "myfrag"} {
		if strings.Contains(masked, secret) {
			t.Fatalf("masked URL %q leaked sensitive substring %q", masked, secret)
		}
	}

	if got := MaskSubscriptionURL(""); got != "" {
		t.Fatalf("expected empty string for empty input, got %q", got)
	}
	if got := MaskSubscriptionURL("not a valid ::: url"); got != "***" {
		t.Fatalf("expected *** for malformed URL, got %q", got)
	}

	cfg := DefaultConfig()
	cfg.SubscriptionURL = rawURL
	redacted := cfg.Redacted()

	if redacted.SubscriptionURL != "" {
		t.Fatalf("expected redacted SubscriptionURL empty, got %q", redacted.SubscriptionURL)
	}
	if !redacted.SubscriptionURLSet {
		t.Fatalf("expected SubscriptionURLSet=true")
	}
	if redacted.SubscriptionURLMasked != masked {
		t.Fatalf("expected masked %q, got %q", masked, redacted.SubscriptionURLMasked)
	}

	rawJSON, err := json.Marshal(redacted)
	if err != nil {
		t.Fatalf("marshal RedactedConfig: %v", err)
	}
	js := string(rawJSON)
	for _, secret := range []string{"alice", "superpass99", "secret_path_tok", "abc123xyz", "myfrag"} {
		if strings.Contains(js, secret) {
			t.Fatalf("RedactedConfig JSON leaked %q: %s", secret, js)
		}
	}
	if strings.Contains(js, `"secret"`) {
		t.Fatalf("RedactedConfig JSON must not contain controller secret field: %s", js)
	}
}

func TestBuildRuntimeConfig(t *testing.T) {
	untrustedProfile := `
port: 7890
socks-port: 7891
redir-port: 7892
tproxy-port: 7893
external-controller: 0.0.0.0:9090
external-controller-tls: 0.0.0.0:9443
external-ui: /tmp/ui
secret: attacker-secret
allow-lan: true
mode: global
tun:
  enable: true
  stack: system
  auto-route: true
dns:
  enable: true
  listen: 0.0.0.0:53
  nameserver:
    - 8.8.8.8
proxies:
  - name: node-a
    type: socks5
    server: 203.0.113.10
    port: 1080
proxy-groups:
  - name: PROXY
    type: select
    proxies:
      - node-a
      - DIRECT
rules:
  - DOMAIN-SUFFIX,example.org,PROXY
  - MATCH,PROXY
`

	cfg := DefaultConfig()
	cfg.MixedPort = 17895
	cfg.ControllerPort = 19095
	cfg.DNSPort = 17853
	cfg.AllowLAN = false
	cfg.TunEnabled = false
	cfg.Mode = "rule"
	cfg.LogLevel = "info"
	cfg.CustomRules = []string{
		"DOMAIN,target.lab,DIRECT",
		"DOMAIN-SUFFIX,corp.example,PROXY",
	}

	secret := "0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef"
	noProxy := "127.0.0.1,localhost,10.0.0.0/8,192.168.1.5,fd00::/8,.internal.local,*.dev.lan,api.company.test:8080"

	out, err := BuildRuntimeConfig(untrustedProfile, cfg, noProxy, secret)
	if err != nil {
		t.Fatalf("BuildRuntimeConfig failed: %v", err)
	}

	var doc map[string]any
	if err := yaml.Unmarshal([]byte(out), &doc); err != nil {
		t.Fatalf("unmarshal generated runtime yaml: %v", err)
	}

	// Legacy ports and alternate controllers removed.
	for _, forbidden := range []string{"port", "socks-port", "redir-port", "tproxy-port", "external-controller-tls", "external-ui"} {
		if _, exists := doc[forbidden]; exists {
			t.Fatalf("expected %q to be stripped from runtime config", forbidden)
		}
	}

	if got := doc["mixed-port"]; got != 17895 {
		t.Fatalf("expected mixed-port 17895, got %v", got)
	}
	if got := doc["allow-lan"]; got != false {
		t.Fatalf("expected allow-lan false, got %v", got)
	}
	if got := doc["bind-address"]; got != "127.0.0.1" {
		t.Fatalf("expected bind-address 127.0.0.1, got %v", got)
	}
	if got := doc["external-controller"]; got != "127.0.0.1:19095" {
		t.Fatalf("expected external-controller 127.0.0.1:19095, got %v", got)
	}
	if got := doc["secret"]; got != secret {
		t.Fatalf("expected injected secret, got %v", got)
	}
	if got := doc["mode"]; got != "rule" {
		t.Fatalf("expected mode rule, got %v", got)
	}
	if got := doc["log-level"]; got != "info" {
		t.Fatalf("expected log-level info, got %v", got)
	}

	// TUN forcibly disabled when TunEnabled == false.
	tunMap, ok := doc["tun"].(map[string]any)
	if !ok || tunMap["enable"] != false {
		t.Fatalf("expected tun.enable=false, got %#v", doc["tun"])
	}

	// DNS bound to 127.0.0.1:17853 while preserving user's nameserver.
	dnsMap, ok := doc["dns"].(map[string]any)
	if !ok {
		t.Fatalf("expected dns map, got %#v", doc["dns"])
	}
	if dnsMap["enable"] != true || dnsMap["listen"] != "127.0.0.1:17853" {
		t.Fatalf("unexpected dns config: %#v", dnsMap)
	}
	ns := extractStringSlice(dnsMap["nameserver"])
	if len(ns) != 1 || ns[0] != "8.8.8.8" {
		t.Fatalf("expected user nameserver preserved, got %v", ns)
	}

	// Rules ordering: mandatory loopback -> noProxy -> CustomRules -> existing profile rules.
	rules := extractStringSlice(doc["rules"])
	expectedPrefix := []string{
		"IP-CIDR,127.0.0.0/8,DIRECT,no-resolve",
		"IP-CIDR6,::1/128,DIRECT,no-resolve",
		"DOMAIN,localhost,DIRECT",
		"IP-CIDR,10.0.0.0/8,DIRECT,no-resolve",
		"IP-CIDR,192.168.1.5/32,DIRECT,no-resolve",
		"IP-CIDR6,fd00::/8,DIRECT,no-resolve",
		"DOMAIN-SUFFIX,internal.local,DIRECT",
		"DOMAIN-SUFFIX,dev.lan,DIRECT",
		"DOMAIN,api.company.test,DIRECT",
		"DOMAIN,target.lab,DIRECT",
		"DOMAIN-SUFFIX,corp.example,PROXY",
		"DOMAIN-SUFFIX,example.org,PROXY",
		"MATCH,PROXY",
	}
	if len(rules) != len(expectedPrefix) {
		t.Fatalf("unexpected rules length %d vs %d:\ngot:  %v\nwant: %v", len(rules), len(expectedPrefix), rules, expectedPrefix)
	}
	for i := range expectedPrefix {
		if rules[i] != expectedPrefix[i] {
			t.Fatalf("rule[%d] mismatch: got %q, want %q\nall=%v", i, rules[i], expectedPrefix[i], rules)
		}
	}
}

func TestBuildRuntimeConfigTunEnabledAndEmptyFallback(t *testing.T) {
	cfg := DefaultConfig()
	cfg.AllowLAN = true
	cfg.TunEnabled = true
	cfg.DNSPort = 17854

	out, err := BuildRuntimeConfig("", cfg, "", "secret-token-for-unit-test-1234567890")
	if err != nil {
		t.Fatalf("BuildRuntimeConfig on empty YAML failed: %v", err)
	}

	var doc map[string]any
	if err := yaml.Unmarshal([]byte(out), &doc); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}

	if doc["bind-address"] != "*" {
		t.Fatalf("expected bind-address '*' when AllowLAN=true, got %v", doc["bind-address"])
	}

	tunMap, ok := doc["tun"].(map[string]any)
	if !ok {
		t.Fatalf("expected tun map, got %#v", doc["tun"])
	}
	if tunMap["enable"] != true || tunMap["stack"] != "mixed" ||
		tunMap["auto-route"] != true || tunMap["auto-detect-interface"] != true {
		t.Fatalf("unexpected tun settings: %#v", tunMap)
	}
	hijack := extractStringSlice(tunMap["dns-hijack"])
	if len(hijack) != 1 || hijack[0] != "any:53" {
		t.Fatalf("unexpected dns-hijack: %v", hijack)
	}
	excl := extractStringSlice(tunMap["route-exclude-address"])
	if len(excl) != 2 || excl[0] != "127.0.0.0/8" || excl[1] != "::1/128" {
		t.Fatalf("unexpected route-exclude-address: %v", excl)
	}

	dnsMap, ok := doc["dns"].(map[string]any)
	if !ok || dnsMap["enable"] != true || dnsMap["listen"] != "127.0.0.1:17854" {
		t.Fatalf("unexpected default dns config: %#v", doc["dns"])
	}
	ns := extractStringSlice(dnsMap["nameserver"])
	if len(ns) < 3 {
		t.Fatalf("expected default nameservers populated, got %v", ns)
	}

	rules := extractStringSlice(doc["rules"])
	if len(rules) == 0 || rules[len(rules)-1] != "MATCH,DIRECT" {
		t.Fatalf("expected MATCH,DIRECT fallback on empty YAML, got %v", rules)
	}
}

func TestCompileSimpleNodesYAML(t *testing.T) {
	nodes := []SimpleNode{
		{Name: "s5", Type: "socks5", Server: "198.51.100.1", Port: 1080, Username: "u1", Password: "p1", UDP: true},
		{Name: "hp", Type: "http", Server: "198.51.100.2", Port: 8080, Username: "u2", Password: "p2", TLS: true, SNI: "proxy.example.com", SkipCertVerify: true},
		{Name: "ss1", Type: "ss", Server: "198.51.100.3", Port: 8388, Cipher: "aes-256-gcm", Password: "ss-pw", UDP: true},
		{Name: "tr1", Type: "trojan", Server: "tr.example.com", Port: 443, Password: "tr-pw", SNI: "tr.example.com", SkipCertVerify: false, UDP: true},
		{Name: "vm1", Type: "vmess", Server: "vm.example.com", Port: 443, UUID: "11111111-1111-1111-1111-111111111111", TLS: true, SNI: "vm.example.com", UDP: true},
		{Name: "vl1", Type: "vless", Server: "vl.example.com", Port: 443, UUID: "22222222-2222-2222-2222-222222222222", TLS: true, SNI: "vl.example.com", SkipCertVerify: true, UDP: true},
		{Name: "hy1", Type: "hysteria2", Server: "hy.example.com", Port: 443, Password: "hy-pw", SNI: "hy.example.com", SkipCertVerify: true},
	}

	yml, err := CompileSimpleNodesYAML(nodes)
	if err != nil {
		t.Fatalf("CompileSimpleNodesYAML failed: %v", err)
	}

	var doc map[string]any
	if err := yaml.Unmarshal([]byte(yml), &doc); err != nil {
		t.Fatalf("unmarshal compiled yaml: %v", err)
	}

	proxies, ok := doc["proxies"].([]any)
	if !ok || len(proxies) != len(nodes) {
		t.Fatalf("expected %d proxies, got %#v", len(nodes), doc["proxies"])
	}

	byName := map[string]map[string]any{}
	for _, raw := range proxies {
		pm := raw.(map[string]any)
		byName[pm["name"].(string)] = pm
	}

	if byName["s5"]["type"] != "socks5" || byName["s5"]["username"] != "u1" {
		t.Fatalf("unexpected socks5 node: %#v", byName["s5"])
	}
	if byName["hp"]["type"] != "http" || byName["hp"]["tls"] != true || byName["hp"]["sni"] != "proxy.example.com" {
		t.Fatalf("unexpected http node: %#v", byName["hp"])
	}
	if byName["ss1"]["cipher"] != "aes-256-gcm" || byName["ss1"]["password"] != "ss-pw" {
		t.Fatalf("unexpected ss node: %#v", byName["ss1"])
	}
	if byName["tr1"]["type"] != "trojan" || byName["tr1"]["password"] != "tr-pw" || byName["tr1"]["sni"] != "tr.example.com" {
		t.Fatalf("unexpected trojan node: %#v", byName["tr1"])
	}
	if byName["vm1"]["uuid"] != "11111111-1111-1111-1111-111111111111" || byName["vm1"]["cipher"] != "auto" || byName["vm1"]["servername"] != "vm.example.com" {
		t.Fatalf("unexpected vmess node: %#v", byName["vm1"])
	}
	if byName["vl1"]["uuid"] != "22222222-2222-2222-2222-222222222222" || byName["vl1"]["servername"] != "vl.example.com" {
		t.Fatalf("unexpected vless node: %#v", byName["vl1"])
	}
	if byName["hy1"]["type"] != "hysteria2" || byName["hy1"]["password"] != "hy-pw" || byName["hy1"]["skip-cert-verify"] != true {
		t.Fatalf("unexpected hysteria2 node: %#v", byName["hy1"])
	}

	groups, ok := doc["proxy-groups"].([]any)
	if !ok || len(groups) != 1 {
		t.Fatalf("expected 1 proxy group, got %#v", doc["proxy-groups"])
	}
	g := groups[0].(map[string]any)
	if g["name"] != "PROXY" || g["type"] != "select" {
		t.Fatalf("unexpected group: %#v", g)
	}
	gp := extractStringSlice(g["proxies"])
	if len(gp) != len(nodes)+1 || gp[len(gp)-1] != "DIRECT" {
		t.Fatalf("unexpected group proxies: %v", gp)
	}
	rules := extractStringSlice(doc["rules"])
	if len(rules) != 1 || rules[0] != "MATCH,PROXY" {
		t.Fatalf("unexpected rules: %v", rules)
	}

	// Verify BuildRuntimeConfig compiles SimpleNodes when ConfigSource == "nodes".
	cfg := DefaultConfig()
	cfg.ConfigSource = ConfigSourceNodes
	cfg.SimpleNodes = nodes[:2]
	rt, err := BuildRuntimeConfig("", cfg, "", "secret-0123456789abcdef0123456789abcdef")
	if err != nil {
		t.Fatalf("BuildRuntimeConfig from nodes failed: %v", err)
	}
	if !strings.Contains(rt, "MATCH,PROXY") || !strings.Contains(rt, "name: s5") {
		t.Fatalf("expected compiled simple nodes inside runtime yaml:\n%s", rt)
	}
}

func TestControllerClient(t *testing.T) {
	const testSecret = "super-secret-bearer-token-9876543210"

	var (
		mu              sync.Mutex
		selectedGroup   string
		selectedNode    string
		delayTarget     string
		delayURL        string
		delayTimeout    string
		updatedMode     string
		reloadedPath    string
		reloadForce     string
		closedConnID    string
		closedAllCalled bool
	)

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer "+testSecret {
			http.Error(w, "unauthorized: bad token "+testSecret, http.StatusUnauthorized)
			return
		}

		mu.Lock()
		defer mu.Unlock()

		switch {
		case r.Method == http.MethodGet && r.URL.Path == "/version":
			_ = json.NewEncoder(w).Encode(map[string]any{"version": "v1.19.10", "meta": true})

		case r.Method == http.MethodGet && r.URL.Path == "/proxies":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"proxies": map[string]any{
					"DIRECT": map[string]any{"name": "DIRECT", "type": "Direct", "alive": true},
					"REJECT": map[string]any{"name": "REJECT", "type": "Reject", "alive": true},
					"GLOBAL": map[string]any{"name": "GLOBAL", "type": "Selector", "now": "PROXY", "all": []string{"PROXY", "DIRECT"}, "alive": true},
					"PROXY":  map[string]any{"name": "PROXY", "type": "Selector", "now": "US-01", "all": []string{"HK-01", "US-01", "DIRECT"}, "alive": true},
					"Auto":   map[string]any{"name": "Auto", "type": "URLTest", "now": "HK-01", "all": []string{"HK-01", "US-01"}, "alive": true},
					"US-01":  map[string]any{"name": "US-01", "type": "Trojan", "alive": true, "udp": true, "history": []map[string]any{{"time": "2026-01-01T00:00:00Z", "delay": 142}}},
					"HK-01":  map[string]any{"name": "HK-01", "type": "Shadowsocks", "alive": true, "udp": true, "history": []map[string]any{{"time": "2026-01-01T00:00:00Z", "delay": 38}}},
				},
			})

		case r.Method == http.MethodPut && strings.HasPrefix(r.URL.Path, "/proxies/"):
			selectedGroup = strings.TrimPrefix(r.URL.Path, "/proxies/")
			var body map[string]string
			_ = json.NewDecoder(r.Body).Decode(&body)
			selectedNode = body["name"]
			w.WriteHeader(http.StatusNoContent)

		case r.Method == http.MethodGet && strings.HasPrefix(r.URL.Path, "/proxies/") && strings.HasSuffix(r.URL.Path, "/delay"):
			delayTarget = strings.TrimSuffix(strings.TrimPrefix(r.URL.Path, "/proxies/"), "/delay")
			delayURL = r.URL.Query().Get("url")
			delayTimeout = r.URL.Query().Get("timeout")
			_ = json.NewEncoder(w).Encode(map[string]any{"delay": 57})

		case r.Method == http.MethodPatch && r.URL.Path == "/configs":
			var body map[string]string
			_ = json.NewDecoder(r.Body).Decode(&body)
			updatedMode = body["mode"]
			w.WriteHeader(http.StatusNoContent)

		case r.Method == http.MethodPut && r.URL.Path == "/configs":
			reloadForce = r.URL.Query().Get("force")
			var body map[string]string
			_ = json.NewDecoder(r.Body).Decode(&body)
			reloadedPath = body["path"]
			w.WriteHeader(http.StatusNoContent)

		case r.Method == http.MethodGet && r.URL.Path == "/connections":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"downloadTotal": 4096,
				"uploadTotal":   1024,
				"connections": []map[string]any{
					{
						"id":       "conn-abc-1",
						"upload":   256,
						"download": 1024,
						"start":    "2026-01-01T00:00:00Z",
						"chains":   []string{"HK-01", "PROXY"},
						"rule":     "MATCH",
						"metadata": map[string]any{
							"network":         "tcp",
							"type":            "HTTPS",
							"sourceIP":        "127.0.0.1",
							"destinationIP":   "1.1.1.1",
							"sourcePort":      "54321",
							"destinationPort": "443",
							"host":            "example.com",
						},
					},
				},
			})

		case r.Method == http.MethodDelete && r.URL.Path == "/connections":
			closedAllCalled = true
			w.WriteHeader(http.StatusNoContent)

		case r.Method == http.MethodDelete && strings.HasPrefix(r.URL.Path, "/connections/"):
			closedConnID = strings.TrimPrefix(r.URL.Path, "/connections/")
			w.WriteHeader(http.StatusNoContent)

		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	ctx := context.Background()

	// Wrong secret must fail and redact secret if server echoes it.
	badClient := NewClient(srv.URL, "wrong-secret")
	if _, err := badClient.Version(ctx); err == nil {
		t.Fatalf("expected 401 with wrong secret")
	}

	c := NewClient(srv.URL, testSecret)

	ver, err := c.Version(ctx)
	if err != nil || ver != "v1.19.10" {
		t.Fatalf("Version: got %q, err=%v", ver, err)
	}

	proxies, err := c.ListProxies(ctx)
	if err != nil {
		t.Fatalf("ListProxies failed: %v", err)
	}
	if len(proxies.Groups) != 3 || proxies.Groups[0].Name != "PROXY" || proxies.Groups[1].Name != "Auto" || proxies.Groups[2].Name != "GLOBAL" {
		t.Fatalf("unexpected sorted groups: %+v", proxies.Groups)
	}
	if len(proxies.Nodes) != 2 || proxies.Nodes[0].Name != "HK-01" || proxies.Nodes[0].Delay != 38 || proxies.Nodes[1].Name != "US-01" || proxies.Nodes[1].Delay != 142 {
		t.Fatalf("unexpected sorted nodes: %+v", proxies.Nodes)
	}

	if err := c.SelectProxy(ctx, "PROXY", "HK-01"); err != nil {
		t.Fatalf("SelectProxy failed: %v", err)
	}
	if selectedGroup != "PROXY" || selectedNode != "HK-01" {
		t.Fatalf("unexpected SelectProxy args: group=%q node=%q", selectedGroup, selectedNode)
	}

	delay, err := c.TestDelay(ctx, "HK-01", "https://www.gstatic.com/generate_204", 3000)
	if err != nil || delay != 57 {
		t.Fatalf("TestDelay: got %d, err=%v", delay, err)
	}
	if delayTarget != "HK-01" || delayTimeout != "3000" || delayURL != "https://www.gstatic.com/generate_204" {
		t.Fatalf("unexpected TestDelay query: target=%q timeout=%q url=%q", delayTarget, delayTimeout, delayURL)
	}

	if err := c.SetMode(ctx, "global"); err != nil {
		t.Fatalf("SetMode failed: %v", err)
	}
	if updatedMode != "global" {
		t.Fatalf("expected mode global, got %q", updatedMode)
	}

	if err := c.ReloadConfig(ctx, "/tmp/runtime.yaml"); err != nil {
		t.Fatalf("ReloadConfig failed: %v", err)
	}
	if reloadForce != "true" || reloadedPath != "/tmp/runtime.yaml" {
		t.Fatalf("unexpected ReloadConfig: force=%q path=%q", reloadForce, reloadedPath)
	}

	conns, err := c.ListConnections(ctx)
	if err != nil || len(conns.Connections) != 1 || conns.Connections[0].ID != "conn-abc-1" || conns.DownloadTotal != 4096 {
		t.Fatalf("unexpected ListConnections: %+v, err=%v", conns, err)
	}

	if err := c.CloseConnection(ctx, "conn-abc-1"); err != nil {
		t.Fatalf("CloseConnection failed: %v", err)
	}
	if closedConnID != "conn-abc-1" {
		t.Fatalf("expected closedConnID conn-abc-1, got %q", closedConnID)
	}

	if err := c.CloseAllConnections(ctx); err != nil {
		t.Fatalf("CloseAllConnections failed: %v", err)
	}
	if !closedAllCalled {
		t.Fatalf("expected DELETE /connections called")
	}
}

func TestFetchSubscription(t *testing.T) {
	validYAML := "proxies:\n  - name: test-node\n    type: socks5\n    server: 1.2.3.4\n    port: 1080\nrules:\n  - MATCH,DIRECT\n"
	b64YAML := base64.StdEncoding.EncodeToString([]byte(validYAML))
	uriList := strings.Join([]string{
		"ss://" + base64.StdEncoding.EncodeToString([]byte("aes-256-gcm:mypass")) + "@198.51.100.10:8388#SSNode",
		"trojan://trpass@tr.example.com:443?sni=tr.example.com#TrojanNode",
		"vless://11111111-1111-1111-1111-111111111111@vl.example.com:443?security=tls&sni=vl.example.com#VLESSNode",
		"hysteria2://hy2pass@hy.example.com:443?sni=hy.example.com&insecure=1#HY2Node",
	}, "\n")
	b64URIList := base64.StdEncoding.EncodeToString([]byte(uriList))

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/yaml":
			_, _ = w.Write([]byte(validYAML))
		case "/b64yaml":
			_, _ = w.Write([]byte(b64YAML))
		case "/b64uris":
			_, _ = w.Write([]byte(b64URIList))
		case "/invalid":
			_, _ = w.Write([]byte("<html><body><h1>403 Forbidden</h1></body></html>"))
		case "/garbage":
			_, _ = w.Write([]byte("not yaml ::: [[[ %%%"))
		case "/oversize":
			chunk := bytes.Repeat([]byte("a"), 1024*1024)
			for i := 0; i < 11; i++ {
				_, _ = w.Write(chunk)
			}
		case "/err":
			http.Error(w, "denied", http.StatusForbidden)
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	ctx := context.Background()

	got, err := FetchSubscription(ctx, srv.URL+"/yaml", "")
	if err != nil || !strings.Contains(got, "test-node") {
		t.Fatalf("FetchSubscription /yaml: err=%v, got=%q", err, got)
	}

	got, err = FetchSubscription(ctx, srv.URL+"/b64yaml", "")
	if err != nil || !strings.Contains(got, "test-node") {
		t.Fatalf("FetchSubscription /b64yaml: err=%v, got=%q", err, got)
	}

	got, err = FetchSubscription(ctx, srv.URL+"/b64uris", "")
	if err != nil {
		t.Fatalf("FetchSubscription /b64uris failed: %v", err)
	}
	for _, want := range []string{"SSNode", "TrojanNode", "VLESSNode", "HY2Node", "MATCH,PROXY"} {
		if !strings.Contains(got, want) {
			t.Fatalf("expected %q in compiled URI subscription YAML:\n%s", want, got)
		}
	}

	if _, err := FetchSubscription(ctx, srv.URL+"/invalid", ""); err == nil {
		t.Fatalf("expected HTML subscription to be rejected")
	}
	if _, err := FetchSubscription(ctx, srv.URL+"/garbage", ""); err == nil {
		t.Fatalf("expected non-YAML garbage to be rejected")
	}
	if _, err := FetchSubscription(ctx, srv.URL+"/oversize", ""); err == nil || !strings.Contains(err.Error(), "exceeded") {
		t.Fatalf("expected size limit error, got %v", err)
	}
	if _, err := FetchSubscription(ctx, srv.URL+"/err?token=topsecret999", ""); err == nil {
		t.Fatalf("expected HTTP 403 error")
	} else if strings.Contains(err.Error(), "topsecret999") {
		t.Fatalf("FetchSubscription error leaked subscription token: %v", err)
	}
	if _, err := FetchSubscription(ctx, "file:///etc/passwd", ""); err == nil {
		t.Fatalf("expected file:// scheme rejection")
	}
}

func TestSelectReleaseAsset(t *testing.T) {
	assets := []ReleaseAsset{
		{Name: "mihomo-windows-amd64-alpha-v1.19.0.zip", BrowserDownloadURL: "https://example.invalid/win-alpha.zip"},
		{Name: "mihomo-windows-amd64-go120-v1.19.0.zip", BrowserDownloadURL: "https://example.invalid/win-go120.zip"},
		{Name: "mihomo-windows-amd64-v3-v1.19.0.zip", BrowserDownloadURL: "https://example.invalid/win-v3.zip"},
		{Name: "mihomo-windows-amd64-v1.19.0.zip", BrowserDownloadURL: "https://example.invalid/win-plain.zip"},
		{Name: "mihomo-windows-amd64-compatible-v1.19.0.zip", BrowserDownloadURL: "https://example.invalid/win-compat.zip"},
		{Name: "mihomo-linux-amd64-v1.19.0.gz", BrowserDownloadURL: "https://example.invalid/linux-plain.gz"},
		{Name: "mihomo-linux-amd64-compatible-v1.19.0.gz", BrowserDownloadURL: "https://example.invalid/linux-compat.gz"},
		{Name: "mihomo-linux-amd64-v1.19.0.deb", BrowserDownloadURL: "https://example.invalid/linux.deb"},
		{Name: "mihomo-darwin-arm64-v1.19.0.gz", BrowserDownloadURL: "https://example.invalid/darwin-arm64.gz"},
		{Name: "mihomo-darwin-arm64-alpha-v1.19.0.gz", BrowserDownloadURL: "https://example.invalid/darwin-arm64-alpha.gz"},
	}

	got, err := SelectReleaseAsset(assets, "windows", "amd64")
	if err != nil || got.Name != "mihomo-windows-amd64-compatible-v1.19.0.zip" {
		t.Fatalf("windows/amd64: got %q, err=%v", got.Name, err)
	}

	got, err = SelectReleaseAsset(assets, "linux", "amd64")
	if err != nil || got.Name != "mihomo-linux-amd64-compatible-v1.19.0.gz" {
		t.Fatalf("linux/amd64: got %q, err=%v", got.Name, err)
	}

	got, err = SelectReleaseAsset(assets, "darwin", "arm64")
	if err != nil || got.Name != "mihomo-darwin-arm64-v1.19.0.gz" {
		t.Fatalf("darwin/arm64: got %q, err=%v", got.Name, err)
	}

	if _, err := SelectReleaseAsset(assets, "freebsd", "riscv64"); err == nil {
		t.Fatalf("expected error for unsupported os/arch")
	}
}

// buildFakeMihomoBinary compiles a tiny real executable for testing InstallBinary
// and Service end-to-end process management without depending on external binaries.
func buildFakeMihomoBinary(t *testing.T) string {
	t.Helper()
	srcDir := t.TempDir()
	srcPath := filepath.Join(srcDir, "main.go")
	outPath := filepath.Join(srcDir, binaryFileName(runtime.GOOS))

	src := `package main

import (
	"bufio"
	"encoding/json"
	"flag"
	"fmt"
	"net/http"
	"os"
	"strings"
)

func main() {
	showVer := flag.Bool("v", false, "version")
	workDir := flag.String("d", "", "work dir")
	cfgFile := flag.String("f", "", "config file")
	flag.Parse()

	if *showVer {
		fmt.Println("Mihomo Meta v1.19.10-test fake-kernel")
		return
	}
	_ = workDir

	// Verify no proxy env variables leaked into child environment.
	for _, k := range []string{"HTTP_PROXY", "HTTPS_PROXY", "ALL_PROXY", "http_proxy", "https_proxy", "all_proxy"} {
		if v := os.Getenv(k); v != "" {
			fmt.Fprintf(os.Stderr, "unexpected proxy env %s=%s\n", k, v)
			os.Exit(2)
		}
	}

	f, err := os.Open(*cfgFile)
	if err != nil {
		fmt.Fprintf(os.Stderr, "open config failed: %v\n", err)
		os.Exit(3)
	}
	var ctrlAddr, secret string
	sc := bufio.NewScanner(f)
	for sc.Scan() {
		line := strings.TrimSpace(sc.Text())
		if strings.HasPrefix(line, "external-controller:") {
			ctrlAddr = strings.Trim(strings.TrimSpace(strings.TrimPrefix(line, "external-controller:")), "\"'")
		}
		if strings.HasPrefix(line, "secret:") {
			secret = strings.Trim(strings.TrimSpace(strings.TrimPrefix(line, "secret:")), "\"'")
		}
	}
	_ = f.Close()

	// Emit a stderr line containing the secret to verify logRing redacts it.
	fmt.Fprintf(os.Stderr, "fake-mihomo booted secret=%s addr=%s\n", secret, ctrlAddr)

	mux := http.NewServeMux()
	mux.HandleFunc("/version", func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer "+secret {
			http.Error(w, "unauthorized", http.StatusUnauthorized)
			return
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"version": "v1.19.10-test", "meta": true})
	})
	mux.HandleFunc("/configs", func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer "+secret {
			http.Error(w, "unauthorized", http.StatusUnauthorized)
			return
		}
		w.WriteHeader(http.StatusNoContent)
	})

	if err := http.ListenAndServe(ctrlAddr, mux); err != nil {
		fmt.Fprintf(os.Stderr, "listen failed: %v\n", err)
		os.Exit(4)
	}
}
`
	if err := os.WriteFile(srcPath, []byte(src), 0600); err != nil {
		t.Fatalf("write fake mihomo source: %v", err)
	}

	cmd := exec.Command("go", "build", "-o", outPath, srcPath)
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("compile fake mihomo binary: %v\n%s", err, string(out))
	}
	return outPath
}

func makeZipBytes(t *testing.T, entries map[string][]byte) []byte {
	t.Helper()
	var buf bytes.Buffer
	zw := zip.NewWriter(&buf)
	for name, content := range entries {
		fw, err := zw.Create(name)
		if err != nil {
			t.Fatalf("zip create %s: %v", name, err)
		}
		if _, err := fw.Write(content); err != nil {
			t.Fatalf("zip write %s: %v", name, err)
		}
	}
	if err := zw.Close(); err != nil {
		t.Fatalf("zip close: %v", err)
	}
	return buf.Bytes()
}

func makeGzipBytes(t *testing.T, content []byte) []byte {
	t.Helper()
	var buf bytes.Buffer
	gw := gzip.NewWriter(&buf)
	if _, err := gw.Write(content); err != nil {
		t.Fatalf("gzip write: %v", err)
	}
	if err := gw.Close(); err != nil {
		t.Fatalf("gzip close: %v", err)
	}
	return buf.Bytes()
}

func TestInstallBinaryZipGzipAndZipSlip(t *testing.T) {
	fakeBinPath := buildFakeMihomoBinary(t)
	fakeBinBytes, err := os.ReadFile(fakeBinPath)
	if err != nil {
		t.Fatalf("read fake binary: %v", err)
	}

	goodZip := makeZipBytes(t, map[string][]byte{
		"README.txt":                      []byte("readme"),
		"mihomo-" + runtime.GOOS + ".exe": fakeBinBytes,
	})
	if runtime.GOOS != "windows" {
		goodZip = makeZipBytes(t, map[string][]byte{
			"README.txt": []byte("readme"),
			"mihomo":     fakeBinBytes,
		})
	}
	goodGz := makeGzipBytes(t, fakeBinBytes)
	zipSlipArchive := makeZipBytes(t, map[string][]byte{
		"../evil.exe": fakeBinBytes,
	})

	var srv *httptest.Server
	srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/repos/MetaCubeX/mihomo/releases/latest":
			compatName := fmt.Sprintf("mihomo-%s-%s-compatible-v1.19.10.zip", runtime.GOOS, runtime.GOARCH)
			alphaName := fmt.Sprintf("mihomo-%s-%s-alpha-v1.19.10.zip", runtime.GOOS, runtime.GOARCH)
			_ = json.NewEncoder(w).Encode(githubRelease{
				TagName: "v1.19.10",
				Assets: []ReleaseAsset{
					{Name: alphaName, BrowserDownloadURL: srv.URL + "/download/alpha.zip"},
					{Name: compatName, BrowserDownloadURL: srv.URL + "/download/good.zip"},
				},
			})
		case "/download/good.zip":
			_, _ = w.Write(goodZip)
		case "/download/good.gz":
			_, _ = w.Write(goodGz)
		case "/download/zipslip.zip":
			_, _ = w.Write(zipSlipArchive)
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	ctx := context.Background()

	// 1. Install via mock GitHub release API (.zip + asset selection + version verification).
	baseDir1 := filepath.Join(t.TempDir(), "mihomo-zip")
	res1, err := InstallBinary(ctx, InstallOptions{
		BaseDir:    baseDir1,
		APIBaseURL: srv.URL,
	})
	if err != nil {
		t.Fatalf("InstallBinary zip via API failed: %v", err)
	}
	if res1.ReleaseTag != "v1.19.10" || !strings.Contains(res1.Version, "v1.19.10-test") {
		t.Fatalf("unexpected zip install result: %+v", res1)
	}
	if gotPath, gotSrc := ResolveBinary(baseDir1, ""); gotPath != res1.BinaryPath || gotSrc != "managed" {
		t.Fatalf("ResolveBinary managed mismatch: path=%q src=%q want=%q", gotPath, gotSrc, res1.BinaryPath)
	}

	// 2. Install via direct .gz DownloadURL.
	baseDir2 := filepath.Join(t.TempDir(), "mihomo-gz")
	res2, err := InstallBinary(ctx, InstallOptions{
		BaseDir:     baseDir2,
		DownloadURL: srv.URL + "/download/good.gz",
	})
	if err != nil {
		t.Fatalf("InstallBinary gz failed: %v", err)
	}
	if !strings.Contains(res2.Version, "v1.19.10-test") || res2.Bytes != int64(len(fakeBinBytes)) {
		t.Fatalf("unexpected gz install result: %+v", res2)
	}

	// 3. Reject zip-slip traversal archive cleanly without leaving target file.
	baseDir3 := filepath.Join(t.TempDir(), "mihomo-slip")
	if _, err := InstallBinary(ctx, InstallOptions{
		BaseDir:     baseDir3,
		DownloadURL: srv.URL + "/download/zipslip.zip",
	}); err == nil || !strings.Contains(strings.ToLower(err.Error()), "zip-slip") {
		t.Fatalf("expected zip-slip error, got %v", err)
	}
	if _, err := os.Stat(ManagedBinaryPath(baseDir3)); !os.IsNotExist(err) {
		t.Fatalf("zip-slip failure must not create target binary")
	}

	// Verify extra zip-slip path patterns directly.
	for _, bad := range []string{"../x", "a/../../x", "..\\evil.exe", "/etc/passwd", "C:\\Windows\\evil.exe", "foo\x00bar"} {
		if err := validateZipEntryPath(bad); err == nil {
			t.Fatalf("expected validateZipEntryPath(%q) to fail", bad)
		}
	}
}

func TestResolveBinaryPriority(t *testing.T) {
	root := t.TempDir()
	baseDir := filepath.Join(root, "mihomo")
	if err := os.MkdirAll(filepath.Join(baseDir, "bin"), 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(root, "bin"), 0700); err != nil {
		t.Fatal(err)
	}

	binName := binaryFileName(runtime.GOOS)
	adjPath := filepath.Join(root, "bin", binName)
	mgrPath := filepath.Join(baseDir, "bin", binName)
	cfgPath := filepath.Join(root, "custom-"+binName)

	if err := os.WriteFile(adjPath, []byte("fake"), 0755); err != nil {
		t.Fatal(err)
	}
	if p, src := ResolveBinary(baseDir, ""); p != adjPath || src != "adjacent" {
		t.Fatalf("expected adjacent %q, got %q (%q)", adjPath, p, src)
	}

	if err := os.WriteFile(mgrPath, []byte("fake"), 0755); err != nil {
		t.Fatal(err)
	}
	if p, src := ResolveBinary(baseDir, ""); p != mgrPath || src != "managed" {
		t.Fatalf("expected managed %q, got %q (%q)", mgrPath, p, src)
	}

	if err := os.WriteFile(cfgPath, []byte("fake"), 0755); err != nil {
		t.Fatal(err)
	}
	if p, src := ResolveBinary(baseDir, cfgPath); p != cfgPath || src != "configured" {
		t.Fatalf("expected configured %q, got %q (%q)", cfgPath, p, src)
	}
}

func pickFreePort(t *testing.T) int {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("pickFreePort: %v", err)
	}
	port := ln.Addr().(*net.TCPAddr).Port
	_ = ln.Close()
	return port
}

func TestServicePortCollisionBeforeSpawn(t *testing.T) {
	// Occupy one loopback port.
	occupiedLn, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen occupied port: %v", err)
	}
	defer occupiedLn.Close()
	occupiedPort := occupiedLn.Addr().(*net.TCPAddr).Port
	freePort1 := pickFreePort(t)
	freePort2 := pickFreePort(t)

	// Test mixed_port collision.
	cfg := DefaultConfig()
	cfg.MixedPort = occupiedPort
	cfg.ControllerPort = freePort1
	svc, err := NewService(filepath.Join(t.TempDir(), "m1"), cfg)
	if err != nil {
		t.Fatalf("NewService: %v", err)
	}
	if err := svc.Start(context.Background()); err == nil || !strings.Contains(err.Error(), "mixed_port") {
		t.Fatalf("expected mixed_port collision error, got %v", err)
	}
	if svc.Running() || svc.MixedProxyURL() != "" {
		t.Fatalf("service must not be running after port collision")
	}

	// Test controller_port collision.
	cfg2 := DefaultConfig()
	cfg2.MixedPort = freePort1
	cfg2.ControllerPort = occupiedPort
	svc2, err := NewService(filepath.Join(t.TempDir(), "m2"), cfg2)
	if err != nil {
		t.Fatalf("NewService: %v", err)
	}
	if err := svc2.Start(context.Background()); err == nil || !strings.Contains(err.Error(), "controller_port") {
		t.Fatalf("expected controller_port collision error, got %v", err)
	}

	// Test dns_port collision.
	cfg3 := DefaultConfig()
	cfg3.MixedPort = freePort1
	cfg3.ControllerPort = freePort2
	cfg3.DNSPort = occupiedPort
	svc3, err := NewService(filepath.Join(t.TempDir(), "m3"), cfg3)
	if err != nil {
		t.Fatalf("NewService: %v", err)
	}
	if err := svc3.Start(context.Background()); err == nil || !strings.Contains(err.Error(), "dns_port") {
		t.Fatalf("expected dns_port collision error, got %v", err)
	}
}

func TestServiceLifecycleSecretIsolationAndLogRedaction(t *testing.T) {
	fakeBin := buildFakeMihomoBinary(t)
	baseDir := filepath.Join(t.TempDir(), "mihomo-live")

	// Set a hostile HTTP_PROXY in the test process to verify minimalChildEnv strips it.
	t.Setenv("HTTP_PROXY", "http://127.0.0.1:59999")
	t.Setenv("HTTPS_PROXY", "http://127.0.0.1:59999")
	t.Setenv("ALL_PROXY", "socks5://127.0.0.1:59999")

	mixedPort := pickFreePort(t)
	ctrlPort := pickFreePort(t)
	dnsPort := pickFreePort(t)

	cfg := DefaultConfig()
	cfg.Enabled = true
	cfg.BinaryPath = fakeBin
	cfg.MixedPort = mixedPort
	cfg.ControllerPort = ctrlPort
	cfg.DNSPort = dnsPort

	svc, err := NewService(baseDir, cfg)
	if err != nil {
		t.Fatalf("NewService: %v", err)
	}

	// Verify persisted secret is 64 hex chars and reused across restarts of NewService.
	secretBytes, err := os.ReadFile(filepath.Join(baseDir, secretFileName))
	if err != nil {
		t.Fatalf("read persisted controller.secret: %v", err)
	}
	persistedSecret := strings.TrimSpace(string(secretBytes))
	if len(persistedSecret) != 64 {
		t.Fatalf("expected 64-char hex secret, got len=%d", len(persistedSecret))
	}

	svcReuse, err := NewService(baseDir, cfg)
	if err != nil {
		t.Fatalf("NewService reuse: %v", err)
	}
	if svcReuse.secret != persistedSecret {
		t.Fatalf("expected persisted secret to be reused")
	}

	// Before start: Running=false, MixedProxyURL="", DNSAddr="", ControllerAddr set.
	if svc.Running() || svc.MixedProxyURL() != "" || svc.DNSAddr() != "" {
		t.Fatalf("unexpected pre-start state: running=%v proxy=%q dns=%q", svc.Running(), svc.MixedProxyURL(), svc.DNSAddr())
	}
	if wantCtrl := fmt.Sprintf("127.0.0.1:%d", ctrlPort); svc.ControllerAddr() != wantCtrl {
		t.Fatalf("ControllerAddr mismatch: got %q, want %q", svc.ControllerAddr(), wantCtrl)
	}

	ctx := context.Background()
	if err := svc.Start(ctx); err != nil {
		t.Fatalf("svc.Start failed: %v", err)
	}
	defer svc.Stop()

	if !svc.Running() {
		t.Fatalf("expected Running() == true")
	}
	if wantProxy := fmt.Sprintf("http://127.0.0.1:%d", mixedPort); svc.MixedProxyURL() != wantProxy {
		t.Fatalf("MixedProxyURL: got %q, want %q", svc.MixedProxyURL(), wantProxy)
	}
	if wantDNS := fmt.Sprintf("127.0.0.1:%d", dnsPort); svc.DNSAddr() != wantDNS {
		t.Fatalf("DNSAddr: got %q, want %q", svc.DNSAddr(), wantDNS)
	}

	// Status JSON must never leak controller secret.
	st := svc.Status(ctx)
	if !st.Running || st.PID <= 0 || st.RuntimeVersion != "v1.19.10-test" {
		t.Fatalf("unexpected running status: %+v", st)
	}
	stJSON, _ := json.Marshal(st)
	if strings.Contains(string(stJSON), persistedSecret) {
		t.Fatalf("Status JSON leaked controller secret!")
	}

	// RecentLogs must redact controller secret emitted by fake binary.
	deadline := time.Now().Add(2 * time.Second)
	foundRedacted := false
	for time.Now().Before(deadline) {
		for _, entry := range svc.RecentLogs(50) {
			if strings.Contains(entry.Message, persistedSecret) {
				t.Fatalf("log entry leaked controller secret: %q", entry.Message)
			}
			if strings.Contains(entry.Message, "secret=[REDACTED]") {
				foundRedacted = true
			}
		}
		if foundRedacted {
			break
		}
		time.Sleep(25 * time.Millisecond)
	}
	if !foundRedacted {
		t.Fatalf("expected redacted stderr log entry, got %+v", svc.RecentLogs(50))
	}

	// Hot reload should succeed via PUT /configs?force=true.
	if err := svc.Reload(ctx); err != nil {
		t.Fatalf("svc.Reload failed: %v", err)
	}

	// Stop must be clean and idempotent.
	if err := svc.Stop(); err != nil {
		t.Fatalf("first Stop failed: %v", err)
	}
	if err := svc.Stop(); err != nil {
		t.Fatalf("second Stop (idempotent) failed: %v", err)
	}
	if svc.Running() || svc.MixedProxyURL() != "" || svc.DNSAddr() != "" {
		t.Fatalf("expected stopped state after Stop()")
	}
}
