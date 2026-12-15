package mihomo

import (
	"fmt"
	"net"
	"strings"

	"gopkg.in/yaml.v3"
)

var (
	mandatoryLoopbackRules = []string{
		"IP-CIDR,127.0.0.0/8,DIRECT,no-resolve",
		"IP-CIDR6,::1/128,DIRECT,no-resolve",
		"DOMAIN,localhost,DIRECT",
	}

	defaultDNSNameservers = []string{
		"223.5.5.5",
		"119.29.29.29",
		"1.1.1.1",
	}
)

// BuildRuntimeConfig compiles a sanitized, runnable Mihomo YAML configuration from
// user profileYAML (or cfg.SimpleNodes when ConfigSource == "nodes" and profileYAML is empty),
// enforcing safe port bindings, controller authentication, TUN isolation, DNS config,
// mandatory loopback DIRECT rules, noProxy bypass rules, and CustomRules precedence.
func BuildRuntimeConfig(profileYAML string, cfg Config, noProxy string, secret string) (string, error) {
	cfg = NormalizeConfig(cfg)
	if err := ValidateConfig(cfg); err != nil {
		return "", err
	}
	secret = strings.TrimSpace(secret)
	if secret == "" {
		return "", fmt.Errorf("controller secret must not be empty")
	}

	sourceYAML := strings.TrimSpace(profileYAML)
	if sourceYAML == "" && cfg.ConfigSource == ConfigSourceNodes && len(cfg.SimpleNodes) > 0 {
		var err error
		sourceYAML, err = CompileSimpleNodesYAML(cfg.SimpleNodes)
		if err != nil {
			return "", fmt.Errorf("compile simple nodes: %w", err)
		}
	}

	doc := map[string]any{}
	if sourceYAML != "" {
		if err := yaml.Unmarshal([]byte(sourceYAML), &doc); err != nil {
			return "", fmt.Errorf("parse profile yaml: %w", err)
		}
		if doc == nil {
			doc = map[string]any{}
		}
	}

	// Remove conflicting legacy ports and alternate controller listeners.
	delete(doc, "port")
	delete(doc, "socks-port")
	delete(doc, "redir-port")
	delete(doc, "tproxy-port")
	delete(doc, "external-controller-tls")
	delete(doc, "external-controller-unix")
	delete(doc, "external-controller-pipe")
	delete(doc, "external-ui")
	delete(doc, "external-ui-url")

	bindAddr := "127.0.0.1"
	if cfg.AllowLAN {
		bindAddr = "*"
	}

	doc["mixed-port"] = cfg.MixedPort
	doc["allow-lan"] = cfg.AllowLAN
	doc["bind-address"] = bindAddr
	doc["external-controller"] = fmt.Sprintf("127.0.0.1:%d", cfg.ControllerPort)
	doc["secret"] = secret
	doc["mode"] = cfg.Mode
	doc["log-level"] = cfg.LogLevel

	// TUN safety: never let an imported subscription silently hijack the host NIC.
	if !cfg.TunEnabled {
		doc["tun"] = map[string]any{
			"enable": false,
		}
	} else {
		doc["tun"] = map[string]any{
			"enable":                true,
			"stack":                 "mixed",
			"auto-route":            true,
			"auto-detect-interface": true,
			"dns-hijack":            []string{"any:53"},
			"route-exclude-address": []string{"127.0.0.0/8", "::1/128"},
		}
	}

	// DNS safety: bind local DNS listener strictly to 127.0.0.1:<dns_port> when enabled.
	if cfg.DNSPort > 0 {
		dnsMap := map[string]any{}
		if existing, ok := doc["dns"].(map[string]any); ok && existing != nil {
			for k, v := range existing {
				dnsMap[k] = v
			}
		}
		dnsMap["enable"] = true
		dnsMap["listen"] = fmt.Sprintf("127.0.0.1:%d", cfg.DNSPort)
		if !hasNonEmptySlice(dnsMap["nameserver"]) {
			dnsMap["nameserver"] = append([]string(nil), defaultDNSNameservers...)
		}
		doc["dns"] = dnsMap
	} else if existing, ok := doc["dns"].(map[string]any); ok && existing != nil {
		// Prevent imported profiles from binding privileged or conflicting host DNS ports.
		delete(existing, "listen")
		doc["dns"] = existing
	}

	// Ensure minimal runnable structure when no proxies or proxy-providers exist.
	hasProxies := hasNonEmptySlice(doc["proxies"])
	hasProviders := hasNonEmptyMap(doc["proxy-providers"])
	if !hasProxies && !hasProviders {
		doc["proxies"] = []any{}
	}

	// Build final rule list: mandatory loopback -> noProxy -> CustomRules -> existing profile rules.
	existingRules := extractStringSlice(doc["rules"])
	noProxyRules := NoProxyToRules(noProxy)

	finalRules := make([]string, 0, len(mandatoryLoopbackRules)+len(noProxyRules)+len(cfg.CustomRules)+len(existingRules)+1)
	seenPrefix := make(map[string]struct{}, len(mandatoryLoopbackRules)+len(noProxyRules)+len(cfg.CustomRules))

	appendUnique := func(r string) {
		r = strings.TrimSpace(r)
		if r == "" {
			return
		}
		if _, exists := seenPrefix[r]; exists {
			return
		}
		seenPrefix[r] = struct{}{}
		finalRules = append(finalRules, r)
	}

	for _, r := range mandatoryLoopbackRules {
		appendUnique(r)
	}
	for _, r := range noProxyRules {
		appendUnique(r)
	}
	for _, r := range cfg.CustomRules {
		appendUnique(r)
	}

	hasMatchRule := false
	for _, r := range finalRules {
		if isMatchRule(r) {
			hasMatchRule = true
			break
		}
	}

	for _, r := range existingRules {
		r = strings.TrimSpace(r)
		if r == "" {
			continue
		}
		if isMatchRule(r) {
			hasMatchRule = true
		}
		// Avoid repeating identical prepended loopback rules right below.
		if _, dup := seenPrefix[r]; dup {
			continue
		}
		finalRules = append(finalRules, r)
	}

	if len(existingRules) == 0 && !hasMatchRule {
		if hasProxyGroupNamed(doc["proxy-groups"], "PROXY") {
			finalRules = append(finalRules, "MATCH,PROXY")
		} else {
			finalRules = append(finalRules, "MATCH,DIRECT")
		}
	} else if !hasProxies && !hasProviders && !hasMatchRule {
		finalRules = append(finalRules, "MATCH,DIRECT")
	}

	doc["rules"] = finalRules

	out, err := yaml.Marshal(doc)
	if err != nil {
		return "", fmt.Errorf("marshal runtime yaml: %w", err)
	}
	return string(out), nil
}

// CompileSimpleNodesYAML builds a clean Mihomo YAML profile from SimpleNodes,
// generating proxies, a PROXY select group (with DIRECT fallback), and MATCH,PROXY.
func CompileSimpleNodesYAML(nodes []SimpleNode) (string, error) {
	if len(nodes) == 0 {
		doc := map[string]any{
			"proxies": []any{},
			"rules":   []string{"MATCH,DIRECT"},
		}
		b, err := yaml.Marshal(doc)
		if err != nil {
			return "", fmt.Errorf("marshal empty simple nodes yaml: %w", err)
		}
		return string(b), nil
	}

	if err := validateSimpleNodes(nodes); err != nil {
		return "", err
	}

	proxies := make([]map[string]any, 0, len(nodes))
	names := make([]string, 0, len(nodes))

	for _, n := range nodes {
		name := strings.TrimSpace(n.Name)
		typ := strings.ToLower(strings.TrimSpace(n.Type))
		server := strings.TrimSpace(n.Server)
		sni := strings.TrimSpace(n.SNI)

		p := map[string]any{
			"name":   name,
			"type":   typ,
			"server": server,
			"port":   n.Port,
		}

		switch typ {
		case "socks5":
			if u := strings.TrimSpace(n.Username); u != "" {
				p["username"] = u
			}
			if n.Password != "" {
				p["password"] = n.Password
			}
			if n.TLS {
				p["tls"] = true
			}
			if n.SkipCertVerify {
				p["skip-cert-verify"] = true
			}
			if n.UDP {
				p["udp"] = true
			}
		case "http":
			if u := strings.TrimSpace(n.Username); u != "" {
				p["username"] = u
			}
			if n.Password != "" {
				p["password"] = n.Password
			}
			if n.TLS {
				p["tls"] = true
			}
			if sni != "" {
				p["sni"] = sni
			}
			if n.SkipCertVerify {
				p["skip-cert-verify"] = true
			}
		case "ss":
			p["cipher"] = strings.TrimSpace(n.Cipher)
			p["password"] = n.Password
			if n.UDP {
				p["udp"] = true
			}
		case "trojan":
			p["password"] = n.Password
			if sni != "" {
				p["sni"] = sni
			}
			if n.SkipCertVerify {
				p["skip-cert-verify"] = true
			}
			if n.UDP {
				p["udp"] = true
			}
		case "vmess":
			p["uuid"] = strings.TrimSpace(n.UUID)
			p["alterId"] = 0
			cipher := strings.TrimSpace(n.Cipher)
			if cipher == "" {
				cipher = "auto"
			}
			p["cipher"] = cipher
			if n.TLS {
				p["tls"] = true
			}
			if sni != "" {
				p["servername"] = sni
			}
			if n.SkipCertVerify {
				p["skip-cert-verify"] = true
			}
			if n.UDP {
				p["udp"] = true
			}
		case "vless":
			p["uuid"] = strings.TrimSpace(n.UUID)
			if n.TLS {
				p["tls"] = true
			}
			if sni != "" {
				p["servername"] = sni
			}
			if n.SkipCertVerify {
				p["skip-cert-verify"] = true
			}
			if n.UDP {
				p["udp"] = true
			}
		case "hysteria2":
			p["password"] = n.Password
			if sni != "" {
				p["sni"] = sni
			}
			if n.SkipCertVerify {
				p["skip-cert-verify"] = true
			}
		}

		proxies = append(proxies, p)
		names = append(names, name)
	}

	groupProxies := append(append([]string(nil), names...), "DIRECT")
	doc := map[string]any{
		"proxies": proxies,
		"proxy-groups": []map[string]any{
			{
				"name":    "PROXY",
				"type":    "select",
				"proxies": groupProxies,
			},
		},
		"rules": []string{
			"MATCH,PROXY",
		},
	}

	b, err := yaml.Marshal(doc)
	if err != nil {
		return "", fmt.Errorf("marshal simple nodes yaml: %w", err)
	}
	return string(b), nil
}

// NoProxyToRules converts a NO_PROXY-style string (comma/semicolon/whitespace separated
// hosts, suffixes, IPs, or CIDRs) into safe Clash DIRECT rules.
func NoProxyToRules(noProxy string) []string {
	if strings.TrimSpace(noProxy) == "" {
		return nil
	}
	fields := strings.FieldsFunc(noProxy, func(r rune) bool {
		return r == ',' || r == ';' || r == ' ' || r == '\t' || r == '\r' || r == '\n'
	})

	rules := make([]string, 0, len(fields))
	seen := make(map[string]struct{}, len(fields))

	add := func(rule string) {
		if _, ok := seen[rule]; ok {
			return
		}
		seen[rule] = struct{}{}
		rules = append(rules, rule)
	}

	for _, raw := range fields {
		entry := strings.TrimSpace(raw)
		if entry == "" || entry == "*" {
			continue
		}
		// Reject unsafe characters that could inject extra Clash rule segments.
		if strings.ContainsAny(entry, ",\r\n\x00") {
			continue
		}

		// Handle CIDR directly before port-stripping.
		if strings.Contains(entry, "/") {
			if ip, ipNet, err := net.ParseCIDR(entry); err == nil {
				if ip.To4() != nil {
					if ipNet.String() == "127.0.0.0/8" {
						continue
					}
					add(fmt.Sprintf("IP-CIDR,%s,DIRECT,no-resolve", ipNet.String()))
				} else {
					if ipNet.String() == "::1/128" {
						continue
					}
					add(fmt.Sprintf("IP-CIDR6,%s,DIRECT,no-resolve", ipNet.String()))
				}
			}
			continue
		}

		// Strip optional port (e.g., "example.com:8080", "[::1]:8080", "10.0.0.1:80").
		if host, _, err := net.SplitHostPort(entry); err == nil && host != "" {
			entry = host
		}
		entry = strings.TrimPrefix(entry, "[")
		entry = strings.TrimSuffix(entry, "]")
		entry = strings.TrimSpace(entry)
		if entry == "" {
			continue
		}

		// Check literal IP address.
		if ip := net.ParseIP(entry); ip != nil {
			if ip4 := ip.To4(); ip4 != nil {
				if ip4.IsLoopback() {
					continue
				}
				add(fmt.Sprintf("IP-CIDR,%s/32,DIRECT,no-resolve", ip4.String()))
			} else {
				if ip.IsLoopback() {
					continue
				}
				add(fmt.Sprintf("IP-CIDR6,%s/128,DIRECT,no-resolve", ip.String()))
			}
			continue
		}

		// Wildcard or leading-dot suffix -> DOMAIN-SUFFIX.
		isSuffix := false
		if strings.HasPrefix(entry, "*.") {
			isSuffix = true
			entry = strings.TrimPrefix(entry, "*.")
		} else if strings.HasPrefix(entry, ".") {
			isSuffix = true
			entry = strings.TrimPrefix(entry, ".")
		}

		entry = strings.ToLower(strings.Trim(entry, "."))
		if entry == "" || entry == "localhost" {
			continue
		}
		if !isSafeDomainToken(entry) {
			continue
		}

		if isSuffix {
			add(fmt.Sprintf("DOMAIN-SUFFIX,%s,DIRECT", entry))
		} else {
			add(fmt.Sprintf("DOMAIN,%s,DIRECT", entry))
		}
	}

	return rules
}

func isSafeDomainToken(s string) bool {
	if len(s) == 0 || len(s) > 253 {
		return false
	}
	for i := 0; i < len(s); i++ {
		c := s[i]
		if (c >= 'a' && c <= 'z') || (c >= '0' && c <= '9') || c == '-' || c == '.' || c == '_' {
			continue
		}
		return false
	}
	return true
}

func extractStringSlice(v any) []string {
	switch s := v.(type) {
	case []string:
		return append([]string(nil), s...)
	case []any:
		out := make([]string, 0, len(s))
		for _, item := range s {
			if str, ok := item.(string); ok {
				out = append(out, str)
			}
		}
		return out
	default:
		return nil
	}
}

func hasNonEmptySlice(v any) bool {
	switch s := v.(type) {
	case []any:
		return len(s) > 0
	case []string:
		return len(s) > 0
	case []map[string]any:
		return len(s) > 0
	default:
		return false
	}
}

func hasNonEmptyMap(v any) bool {
	switch m := v.(type) {
	case map[string]any:
		return len(m) > 0
	default:
		return false
	}
}

func hasProxyGroupNamed(v any, target string) bool {
	list, ok := v.([]any)
	if !ok {
		if mlist, ok2 := v.([]map[string]any); ok2 {
			for _, g := range mlist {
				if name, _ := g["name"].(string); name == target {
					return true
				}
			}
		}
		return false
	}
	for _, item := range list {
		if g, ok := item.(map[string]any); ok {
			if name, _ := g["name"].(string); name == target {
				return true
			}
		}
	}
	return false
}

func isMatchRule(rule string) bool {
	up := strings.ToUpper(strings.TrimSpace(rule))
	return strings.HasPrefix(up, "MATCH,") || strings.HasPrefix(up, "FINAL,")
}
