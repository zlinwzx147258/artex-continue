package traffic

import (
	"fmt"
	"net/http"
	"net/url"
	"strings"

	"golang.org/x/net/http/httpproxy"
)

// DirectProxySentinel is the explicit configuration sentinel meaning "force
// direct connection and do NOT inherit environment or global proxies".
const DirectProxySentinel = "direct"

// mandatoryNoProxy lists loopback hosts that must always bypass egress proxies
// to prevent local proxy loops and keep local gateways/controllers direct.
var mandatoryNoProxy = []string{"127.0.0.1", "localhost", "::1"}

// IsDirectSentinel reports whether raw is the explicit "direct" sentinel
// (case-insensitive, surrounding whitespace ignored).
func IsDirectSentinel(raw string) bool {
	return strings.EqualFold(strings.TrimSpace(raw), DirectProxySentinel)
}

// MaskProxyURL redacts credentials embedded in proxy URL userinfo
// (`user:pass@` or `user@` -> `***@`) so error messages and logs never expose
// proxy passwords. Works even on malformed URLs that url.Parse would reject.
func MaskProxyURL(raw string) string {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" || !strings.ContainsRune(trimmed, '@') {
		return trimmed
	}
	schemeEnd := strings.Index(trimmed, "://")
	authStart := 0
	if schemeEnd >= 0 {
		authStart = schemeEnd + 3
	}
	authEnd := len(trimmed)
	for i := authStart; i < len(trimmed); i++ {
		switch trimmed[i] {
		case '/', '?', '#':
			authEnd = i
			goto foundAuthEnd
		}
	}
foundAuthEnd:
	auth := trimmed[authStart:authEnd]
	lastAt := strings.LastIndexByte(auth, '@')
	if lastAt < 0 {
		return trimmed
	}
	return trimmed[:authStart] + "***@" + auth[lastAt+1:] + trimmed[authEnd:]
}

// ValidateProxyURL parses and validates a proxy URL (http, https, socks5, or
// socks5h, with optional user:pass@ credentials) and returns the parsed URL.
// Returned errors always mask any embedded credentials.
func ValidateProxyURL(raw string) (*url.URL, error) {
	trimmed := strings.TrimSpace(raw)
	masked := MaskProxyURL(trimmed)
	u, err := url.Parse(trimmed)
	if err != nil {
		return nil, fmt.Errorf("解析代理地址 %q 失败", masked)
	}
	switch strings.ToLower(u.Scheme) {
	case "http", "https", "socks5", "socks5h":
	case "":
		return nil, fmt.Errorf("代理 %q 缺少协议(用 http://、https://、socks5:// 或 socks5h://)", masked)
	default:
		return nil, fmt.Errorf("不支持的代理协议 %q(用 http、https、socks5 或 socks5h)", u.Scheme)
	}
	if u.Host == "" || u.Hostname() == "" {
		return nil, fmt.Errorf("代理 %q 缺少主机地址", masked)
	}
	return u, nil
}

// ValidateProxySetting validates a user-facing proxy setting value: empty (""),
// "direct" (case-insensitive), or a valid http/https/socks5/socks5h URL.
func ValidateProxySetting(raw string) error {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" || IsDirectSentinel(trimmed) {
		return nil
	}
	_, err := ValidateProxyURL(trimmed)
	return err
}

// NormalizeNoProxy returns a canonical comma-separated NO_PROXY list that always
// begins with mandatory loopback entries ("127.0.0.1,localhost,::1") followed by
// trimmed, deduplicated entries from extra (comma, semicolon, newline, or
// whitespace separated).
func NormalizeNoProxy(extra string) string {
	out := make([]string, 0, len(mandatoryNoProxy)+4)
	seen := make(map[string]struct{}, len(mandatoryNoProxy)+4)
	add := func(tok string) {
		tok = strings.TrimSpace(tok)
		if tok == "" {
			return
		}
		key := strings.ToLower(tok)
		if _, dup := seen[key]; dup {
			return
		}
		seen[key] = struct{}{}
		out = append(out, tok)
	}
	for _, base := range mandatoryNoProxy {
		add(base)
	}
	fields := strings.FieldsFunc(extra, func(r rune) bool {
		switch r {
		case ',', ';', '\r', '\n', ' ', '\t':
			return true
		}
		return false
	})
	for _, f := range fields {
		add(f)
	}
	return strings.Join(out, ",")
}

// normalizeTargetURLForProxy converts a request target URL into a canonical
// http/https URL so golang.org/x/net/http/httpproxy evaluates NoProxy accurately
// across HTTP, HTTPS, WebSocket, and bare host:port CONNECT targets.
func normalizeTargetURLForProxy(u *url.URL, fallbackHost string) *url.URL {
	if u == nil {
		if fallbackHost == "" {
			return nil
		}
		return &url.URL{Scheme: "http", Host: fallbackHost}
	}
	scheme := strings.ToLower(u.Scheme)
	host := u.Host
	if host == "" {
		host = fallbackHost
	}
	switch scheme {
	case "http", "https":
		if host == u.Host {
			return u
		}
	case "wss":
		scheme = "https"
	default:
		scheme = "http"
	}
	cp := *u
	cp.Scheme = scheme
	cp.Host = host
	return &cp
}

// MatchesNoProxy reports whether rawURL (a full URL or bare host[:port]) matches
// the normalized NO_PROXY rules (always including 127.0.0.1, localhost, ::1 plus
// any entries in noProxy — supporting exact hosts, suffixes, wildcards, and CIDRs).
func MatchesNoProxy(rawURL, noProxy string) bool {
	trimmed := strings.TrimSpace(rawURL)
	if trimmed == "" {
		return false
	}
	candidate := trimmed
	if !strings.Contains(candidate, "://") {
		candidate = "http://" + candidate
	}
	u, err := url.Parse(candidate)
	if err != nil || u.Host == "" {
		return false
	}
	target := normalizeTargetURLForProxy(u, "")
	cfg := &httpproxy.Config{
		HTTPProxy:  "http://127.0.0.1:1",
		HTTPSProxy: "http://127.0.0.1:1",
		NoProxy:    NormalizeNoProxy(noProxy),
	}
	p, err := cfg.ProxyFunc()(target)
	return err == nil && p == nil
}

// ProxyFunc builds an http.Transport-compatible proxy selector for proxyURL and
// noProxy. Empty proxyURL or "direct" returns (nil, nil) for strict direct dials.
// Otherwise proxyURL is validated (http/https/socks5/socks5h) and wrapped in
// golang.org/x/net/http/httpproxy using NormalizeNoProxy(noProxy).
func ProxyFunc(proxyURL, noProxy string) (func(*http.Request) (*url.URL, error), error) {
	trimmed := strings.TrimSpace(proxyURL)
	if trimmed == "" || IsDirectSentinel(trimmed) {
		return nil, nil
	}
	u, err := ValidateProxyURL(trimmed)
	if err != nil {
		return nil, err
	}
	proxyStr := u.String()
	cfg := &httpproxy.Config{
		HTTPProxy:  proxyStr,
		HTTPSProxy: proxyStr,
		NoProxy:    NormalizeNoProxy(noProxy),
	}
	fn := cfg.ProxyFunc()
	return func(req *http.Request) (*url.URL, error) {
		if req == nil {
			return u, nil
		}
		target := normalizeTargetURLForProxy(req.URL, req.Host)
		if target == nil || target.Host == "" {
			return u, nil
		}
		return fn(target)
	}, nil
}
