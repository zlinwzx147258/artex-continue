package mihomo

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"sort"
	"strconv"
	"strings"
	"time"

	"gopkg.in/yaml.v3"
)

const (
	maxControllerRespBytes = 16 * 1024 * 1024 // 16 MiB
	maxSubscriptionBytes   = 10 * 1024 * 1024 // 10 MiB
	defaultDelayTimeoutMs  = 5000
	maxDelayTimeoutMs      = 30000
)

// Client communicates with Mihomo's local External Controller REST API
// using Bearer token authentication and a dedicated direct HTTP transport
// (never inheriting process or environment proxy settings).
type Client struct {
	baseURL    string
	secret     string
	httpClient *http.Client
}

// NewClient creates a controller client bound to controllerAddr (e.g. "127.0.0.1:19090"
// or "http://127.0.0.1:19090") authenticated with Bearer secret.
func NewClient(controllerAddr, secret string) *Client {
	base := strings.TrimSpace(controllerAddr)
	if base != "" && !strings.Contains(base, "://") {
		base = "http://" + base
	}
	base = strings.TrimRight(base, "/")

	return &Client{
		baseURL: base,
		secret:  secret,
		httpClient: &http.Client{
			Transport: &http.Transport{
				Proxy:               nil,
				IdleConnTimeout:     30 * time.Second,
				TLSHandshakeTimeout: 5 * time.Second,
			},
			Timeout: 10 * time.Second,
		},
	}
}

// ProxyDelayEntry holds one historical latency measurement reported by Mihomo.
type ProxyDelayEntry struct {
	Time  string `json:"time"`
	Delay int    `json:"delay"`
}

// ProxyItem represents a single proxy node or proxy group returned by GET /proxies.
type ProxyItem struct {
	Name    string            `json:"name"`
	Type    string            `json:"type"`
	Now     string            `json:"now,omitempty"`
	All     []string          `json:"all,omitempty"`
	Alive   bool              `json:"alive"`
	UDP     bool              `json:"udp"`
	Delay   int               `json:"delay,omitempty"`
	History []ProxyDelayEntry `json:"history,omitempty"`
}

// ProxiesResponse is the structured output of ListProxies.
type ProxiesResponse struct {
	Proxies map[string]ProxyItem `json:"proxies"`
	Groups  []ProxyItem          `json:"groups"`
	Nodes   []ProxyItem          `json:"nodes"`
}

// ConnectionMetadata describes an active Mihomo connection.
type ConnectionMetadata struct {
	Network         string `json:"network"`
	Type            string `json:"type"`
	SourceIP        string `json:"sourceIP"`
	DestinationIP   string `json:"destinationIP"`
	SourcePort      string `json:"sourcePort"`
	DestinationPort string `json:"destinationPort"`
	Host            string `json:"host"`
	DNSMode         string `json:"dnsMode,omitempty"`
	ProcessPath     string `json:"processPath,omitempty"`
}

// ConnectionItem represents one tracked connection in Mihomo.
type ConnectionItem struct {
	ID          string             `json:"id"`
	Metadata    ConnectionMetadata `json:"metadata"`
	Upload      int64              `json:"upload"`
	Download    int64              `json:"download"`
	Start       string             `json:"start"`
	Chains      []string           `json:"chains"`
	Rule        string             `json:"rule"`
	RulePayload string             `json:"rulePayload"`
}

// ConnectionsResponse is returned by GET /connections.
type ConnectionsResponse struct {
	DownloadTotal int64            `json:"downloadTotal"`
	UploadTotal   int64            `json:"uploadTotal"`
	Memory        int64            `json:"memory,omitempty"`
	Connections   []ConnectionItem `json:"connections"`
}

// Version queries GET /version on the Mihomo External Controller.
func (c *Client) Version(ctx context.Context) (string, error) {
	var resp struct {
		Version string `json:"version"`
		Meta    bool   `json:"meta"`
	}
	if err := c.doJSON(ctx, http.MethodGet, "/version", nil, nil, &resp); err != nil {
		return "", err
	}
	return strings.TrimSpace(resp.Version), nil
}

// ListProxies queries GET /proxies and classifies entries into sorted Groups and Nodes.
func (c *Client) ListProxies(ctx context.Context) (*ProxiesResponse, error) {
	var raw struct {
		Proxies map[string]ProxyItem `json:"proxies"`
	}
	if err := c.doJSON(ctx, http.MethodGet, "/proxies", nil, nil, &raw); err != nil {
		return nil, err
	}

	out := &ProxiesResponse{
		Proxies: make(map[string]ProxyItem, len(raw.Proxies)),
		Groups:  make([]ProxyItem, 0),
		Nodes:   make([]ProxyItem, 0),
	}

	for key, item := range raw.Proxies {
		if item.Name == "" {
			item.Name = key
		}
		if len(item.History) > 0 {
			item.Delay = item.History[len(item.History)-1].Delay
		}
		out.Proxies[key] = item

		if isBuiltinProxy(key, item.Type) {
			continue
		}
		if isProxyGroup(item) {
			out.Groups = append(out.Groups, item)
		} else {
			out.Nodes = append(out.Nodes, item)
		}
	}

	sort.Slice(out.Groups, func(i, j int) bool {
		pi := groupSortPriority(out.Groups[i].Name)
		pj := groupSortPriority(out.Groups[j].Name)
		if pi != pj {
			return pi < pj
		}
		return out.Groups[i].Name < out.Groups[j].Name
	})
	sort.Slice(out.Nodes, func(i, j int) bool {
		return out.Nodes[i].Name < out.Nodes[j].Name
	})

	return out, nil
}

// SelectProxy switches the active proxy node inside a Selector group (PUT /proxies/{group}).
func (c *Client) SelectProxy(ctx context.Context, group, node string) error {
	group = strings.TrimSpace(group)
	node = strings.TrimSpace(node)
	if group == "" {
		return fmt.Errorf("group name is required")
	}
	if node == "" {
		return fmt.Errorf("node name is required")
	}
	path := "/proxies/" + url.PathEscape(group)
	return c.doJSON(ctx, http.MethodPut, path, nil, map[string]string{"name": node}, nil)
}

// TestDelay measures proxy latency via GET /proxies/{name}/delay?timeout=...&url=...
func (c *Client) TestDelay(ctx context.Context, name, testURL string, timeoutMs int) (int, error) {
	name = strings.TrimSpace(name)
	if name == "" {
		return 0, fmt.Errorf("proxy name is required")
	}
	testURL = strings.TrimSpace(testURL)
	if testURL == "" {
		testURL = DefaultTestURL
	}
	if timeoutMs <= 0 {
		timeoutMs = defaultDelayTimeoutMs
	}
	if timeoutMs > maxDelayTimeoutMs {
		timeoutMs = maxDelayTimeoutMs
	}

	q := url.Values{}
	q.Set("timeout", strconv.Itoa(timeoutMs))
	q.Set("url", testURL)

	var resp struct {
		Delay int `json:"delay"`
	}
	path := "/proxies/" + url.PathEscape(name) + "/delay"
	if err := c.doJSON(ctx, http.MethodGet, path, q, nil, &resp); err != nil {
		return 0, err
	}
	return resp.Delay, nil
}

// SetMode changes Mihomo's routing mode via PATCH /configs.
func (c *Client) SetMode(ctx context.Context, mode string) error {
	mode = strings.ToLower(strings.TrimSpace(mode))
	if !isValidMode(mode) {
		return fmt.Errorf("invalid mode %q: must be one of rule, global, direct", mode)
	}
	return c.doJSON(ctx, http.MethodPatch, "/configs", nil, map[string]string{"mode": mode}, nil)
}

// ReloadConfig triggers a hot config reload via PUT /configs?force=true.
func (c *Client) ReloadConfig(ctx context.Context, runtimeYAMLPath string) error {
	runtimeYAMLPath = strings.TrimSpace(runtimeYAMLPath)
	if runtimeYAMLPath == "" {
		return fmt.Errorf("runtime yaml path is required")
	}
	q := url.Values{}
	q.Set("force", "true")
	return c.doJSON(ctx, http.MethodPut, "/configs", q, map[string]string{"path": runtimeYAMLPath}, nil)
}

// ListConnections returns active connections via GET /connections.
func (c *Client) ListConnections(ctx context.Context) (*ConnectionsResponse, error) {
	var resp ConnectionsResponse
	if err := c.doJSON(ctx, http.MethodGet, "/connections", nil, nil, &resp); err != nil {
		return nil, err
	}
	if resp.Connections == nil {
		resp.Connections = []ConnectionItem{}
	}
	return &resp, nil
}

// CloseConnection terminates a single connection via DELETE /connections/{id}.
func (c *Client) CloseConnection(ctx context.Context, id string) error {
	id = strings.TrimSpace(id)
	if id == "" {
		return fmt.Errorf("connection id is required")
	}
	path := "/connections/" + url.PathEscape(id)
	return c.doJSON(ctx, http.MethodDelete, path, nil, nil, nil)
}

// CloseAllConnections terminates all active connections via DELETE /connections.
func (c *Client) CloseAllConnections(ctx context.Context) error {
	return c.doJSON(ctx, http.MethodDelete, "/connections", nil, nil, nil)
}

func (c *Client) doJSON(ctx context.Context, method, path string, query url.Values, reqBody any, respOut any) error {
	if c.baseURL == "" {
		return fmt.Errorf("mihomo controller address is not configured")
	}
	target := c.baseURL + path
	if len(query) > 0 {
		target += "?" + query.Encode()
	}

	var bodyReader io.Reader
	if reqBody != nil {
		b, err := json.Marshal(reqBody)
		if err != nil {
			return fmt.Errorf("marshal controller request: %w", err)
		}
		bodyReader = bytes.NewReader(b)
	}

	req, err := http.NewRequestWithContext(ctx, method, target, bodyReader)
	if err != nil {
		return fmt.Errorf("build controller request: %w", err)
	}
	if c.secret != "" {
		req.Header.Set("Authorization", "Bearer "+c.secret)
	}
	if reqBody != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	req.Header.Set("Accept", "application/json")

	resp, err := c.httpClient.Do(req)
	if err != nil {
		return fmt.Errorf("mihomo controller %s %s: %w", method, path, err)
	}
	defer resp.Body.Close()

	data, err := io.ReadAll(io.LimitReader(resp.Body, maxControllerRespBytes+1))
	if err != nil {
		return fmt.Errorf("read controller response: %w", err)
	}
	if int64(len(data)) > maxControllerRespBytes {
		return fmt.Errorf("controller response exceeded %d bytes", maxControllerRespBytes)
	}

	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		msg := strings.TrimSpace(string(data))
		if c.secret != "" {
			msg = strings.ReplaceAll(msg, c.secret, "[REDACTED]")
		}
		if len(msg) > 256 {
			msg = msg[:256] + "..."
		}
		if msg == "" {
			return fmt.Errorf("mihomo controller %s %s returned HTTP %d", method, path, resp.StatusCode)
		}
		return fmt.Errorf("mihomo controller %s %s returned HTTP %d: %s", method, path, resp.StatusCode, msg)
	}

	if respOut != nil && len(bytes.TrimSpace(data)) > 0 {
		if err := json.Unmarshal(data, respOut); err != nil {
			return fmt.Errorf("decode controller response for %s %s: %w", method, path, err)
		}
	}
	return nil
}

func isBuiltinProxy(name, typ string) bool {
	switch strings.ToUpper(name) {
	case "DIRECT", "REJECT", "REJECT-DROP", "PASS", "COMPATIBLE":
		return true
	}
	switch strings.ToLower(typ) {
	case "direct", "reject", "rejectdrop", "pass", "compatible":
		return true
	}
	return false
}

func isProxyGroup(item ProxyItem) bool {
	if len(item.All) > 0 {
		return true
	}
	switch strings.ToLower(item.Type) {
	case "selector", "urltest", "fallback", "loadbalance", "relay":
		return true
	default:
		return false
	}
}

func groupSortPriority(name string) int {
	switch strings.ToUpper(name) {
	case "PROXY":
		return 0
	case "GLOBAL":
		return 2
	default:
		return 1
	}
}

// FetchSubscription downloads a remote Mihomo/Clash subscription over HTTP(S),
// optionally via fetchProxy (http/https/socks5/socks5h), enforces a 10 MiB cap,
// decodes raw YAML or base64-wrapped YAML/proxy-URI lists, and verifies the result
// parses cleanly as valid Mihomo YAML before returning.
func FetchSubscription(ctx context.Context, subURL, fetchProxy string) (string, error) {
	subURL = strings.TrimSpace(subURL)
	if err := validateHTTPURL(subURL); err != nil {
		return "", fmt.Errorf("invalid subscription URL: %w", err)
	}

	proxyURL, err := validateProxyURL(fetchProxy)
	if err != nil {
		return "", fmt.Errorf("invalid fetch proxy: %w", err)
	}

	tr := &http.Transport{
		Proxy:                 nil,
		ForceAttemptHTTP2:     true,
		TLSHandshakeTimeout:   15 * time.Second,
		ResponseHeaderTimeout: 20 * time.Second,
		IdleConnTimeout:       30 * time.Second,
	}
	if proxyURL != nil {
		tr.Proxy = http.ProxyURL(proxyURL)
	}

	hc := &http.Client{
		Transport: tr,
		Timeout:   30 * time.Second,
	}

	req, err := http.NewRequestWithContext(ctx, http.MethodGet, subURL, nil)
	if err != nil {
		return "", fmt.Errorf("build subscription request (%s): %w", MaskSubscriptionURL(subURL), err)
	}
	req.Header.Set("User-Agent", "clash.meta/mihomo")
	req.Header.Set("Accept", "application/yaml, text/yaml, text/plain, */*")

	resp, err := hc.Do(req)
	if err != nil {
		return "", fmt.Errorf("fetch subscription (%s): %w", MaskSubscriptionURL(subURL), err)
	}
	defer resp.Body.Close()

	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return "", fmt.Errorf("fetch subscription (%s) failed with HTTP %d", MaskSubscriptionURL(subURL), resp.StatusCode)
	}

	data, err := io.ReadAll(io.LimitReader(resp.Body, maxSubscriptionBytes+1))
	if err != nil {
		return "", fmt.Errorf("read subscription (%s): %w", MaskSubscriptionURL(subURL), err)
	}
	if int64(len(data)) > maxSubscriptionBytes {
		return "", fmt.Errorf("subscription payload exceeded %d bytes limit", maxSubscriptionBytes)
	}

	return DecodeSubscriptionPayload(data)
}

// DecodeSubscriptionPayload decodes a subscription payload (plain Clash YAML,
// base64-wrapped YAML, or plain/base64 proxy URI list) into verified Mihomo YAML.
func DecodeSubscriptionPayload(data []byte) (string, error) {
	// Strip UTF-8 BOM if present.
	data = bytes.TrimPrefix(data, []byte{0xEF, 0xBB, 0xBF})
	raw := strings.TrimSpace(string(data))
	if raw == "" {
		return "", fmt.Errorf("subscription payload is empty")
	}

	if looksLikeHTML(raw) {
		return "", fmt.Errorf("subscription returned HTML instead of YAML")
	}

	// 1. Direct Mihomo/Clash YAML document.
	if isValidClashYAML(raw) {
		return raw, nil
	}

	// 2. Plain-text proxy URI list (e.g. ss://..., trojan://..., vless://...).
	if nodes := parseProxyURIList(raw); len(nodes) > 0 {
		compiled, err := CompileSimpleNodesYAML(nodes)
		if err == nil && isValidClashYAML(compiled) {
			return compiled, nil
		}
	}

	// 3. Base64-wrapped YAML or proxy URI list.
	if decoded, ok := tryDecodeBase64(raw); ok {
		decodedStr := strings.TrimSpace(string(bytes.TrimPrefix(decoded, []byte{0xEF, 0xBB, 0xBF})))
		if decodedStr != "" && !looksLikeHTML(decodedStr) {
			if isValidClashYAML(decodedStr) {
				return decodedStr, nil
			}
			if nodes := parseProxyURIList(decodedStr); len(nodes) > 0 {
				compiled, err := CompileSimpleNodesYAML(nodes)
				if err == nil && isValidClashYAML(compiled) {
					return compiled, nil
				}
			}
		}
	}

	return "", fmt.Errorf("subscription payload is not valid Mihomo YAML or supported proxy list")
}

func looksLikeHTML(s string) bool {
	head := strings.ToLower(strings.TrimSpace(s))
	if len(head) > 64 {
		head = head[:64]
	}
	return strings.HasPrefix(head, "<!doctype html") || strings.HasPrefix(head, "<html")
}

var recognizedClashKeys = map[string]struct{}{
	"proxies":             {},
	"proxy-groups":        {},
	"proxy-providers":     {},
	"rules":               {},
	"rule-providers":      {},
	"mixed-port":          {},
	"port":                {},
	"socks-port":          {},
	"mode":                {},
	"dns":                 {},
	"tun":                 {},
	"hosts":               {},
	"allow-lan":           {},
	"log-level":           {},
	"external-controller": {},
}

func isValidClashYAML(raw string) bool {
	var doc map[string]any
	if err := yaml.Unmarshal([]byte(raw), &doc); err != nil || len(doc) == 0 {
		return false
	}
	for k := range doc {
		if _, ok := recognizedClashKeys[strings.ToLower(strings.TrimSpace(k))]; ok {
			return true
		}
	}
	return false
}

func tryDecodeBase64(s string) ([]byte, bool) {
	compact := strings.Map(func(r rune) rune {
		if r == ' ' || r == '\t' || r == '\r' || r == '\n' {
			return -1
		}
		return r
	}, s)
	if len(compact) < 8 {
		return nil, false
	}
	encodings := []*base64.Encoding{
		base64.StdEncoding,
		base64.RawStdEncoding,
		base64.URLEncoding,
		base64.RawURLEncoding,
	}
	for _, enc := range encodings {
		if b, err := enc.DecodeString(compact); err == nil && len(b) > 0 {
			return b, true
		}
	}
	return nil, false
}

func parseProxyURIList(raw string) []SimpleNode {
	lines := strings.Split(raw, "\n")
	nodes := make([]SimpleNode, 0, len(lines))
	usedNames := make(map[string]int)

	for _, line := range lines {
		line = strings.TrimSpace(line)
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		node, ok := parseSingleProxyURI(line, len(nodes)+1)
		if !ok {
			continue
		}
		// Sanitize and deduplicate node names.
		baseName := sanitizeNodeName(node.Name, fmt.Sprintf("%s-%d", node.Type, len(nodes)+1))
		if count := usedNames[baseName]; count > 0 {
			node.Name = fmt.Sprintf("%s-%d", baseName, count+1)
		} else {
			node.Name = baseName
		}
		usedNames[baseName]++
		nodes = append(nodes, node)
	}
	return nodes
}

func sanitizeNodeName(name, fallback string) string {
	name = strings.TrimSpace(name)
	name = strings.Map(func(r rune) rune {
		if r == ',' || r == '\r' || r == '\n' || r == 0 {
			return '_'
		}
		return r
	}, name)
	if name == "" {
		return fallback
	}
	return name
}

func parseSingleProxyURI(line string, idx int) (SimpleNode, bool) {
	lower := strings.ToLower(line)
	switch {
	case strings.HasPrefix(lower, "vmess://"):
		return parseVMessURI(line, idx)
	case strings.HasPrefix(lower, "ss://"):
		return parseSSURI(line, idx)
	case strings.HasPrefix(lower, "trojan://"):
		return parseStandardProxyURI(line, "trojan", idx)
	case strings.HasPrefix(lower, "vless://"):
		return parseStandardProxyURI(line, "vless", idx)
	case strings.HasPrefix(lower, "hysteria2://"), strings.HasPrefix(lower, "hy2://"):
		return parseStandardProxyURI(line, "hysteria2", idx)
	case strings.HasPrefix(lower, "socks5://"), strings.HasPrefix(lower, "socks://"):
		return parseStandardProxyURI(line, "socks5", idx)
	case strings.HasPrefix(lower, "http://"), strings.HasPrefix(lower, "https://"):
		return parseStandardProxyURI(line, "http", idx)
	default:
		return SimpleNode{}, false
	}
}

func parseVMessURI(line string, idx int) (SimpleNode, bool) {
	payload := strings.TrimSpace(line[len("vmess://"):])
	b, ok := tryDecodeBase64(payload)
	if !ok {
		return SimpleNode{}, false
	}
	var m map[string]any
	if err := json.Unmarshal(b, &m); err != nil {
		return SimpleNode{}, false
	}
	server := stringField(m["add"])
	uuid := stringField(m["id"])
	port := intField(m["port"])
	if server == "" || uuid == "" || port < 1 || port > 65535 {
		return SimpleNode{}, false
	}
	name := stringField(m["ps"])
	if name == "" {
		name = fmt.Sprintf("vmess-%d", idx)
	}
	cipher := stringField(m["scy"])
	if cipher == "" {
		cipher = "auto"
	}
	tlsVal := strings.ToLower(stringField(m["tls"]))
	return SimpleNode{
		Name:   name,
		Type:   "vmess",
		Server: server,
		Port:   port,
		UUID:   uuid,
		Cipher: cipher,
		TLS:    tlsVal == "tls" || tlsVal == "true" || tlsVal == "1",
		SNI:    stringField(m["sni"]),
		UDP:    true,
	}, true
}

func parseSSURI(line string, idx int) (SimpleNode, bool) {
	rest := strings.TrimSpace(line[len("ss://"):])
	var name string
	if hash := strings.Index(rest, "#"); hash >= 0 {
		if unesc, err := url.QueryUnescape(rest[hash+1:]); err == nil {
			name = unesc
		} else {
			name = rest[hash+1:]
		}
		rest = rest[:hash]
	}
	// Strip plugin query if present.
	if q := strings.Index(rest, "?"); q >= 0 {
		rest = rest[:q]
	}

	var method, password, server string
	var port int

	if at := strings.LastIndex(rest, "@"); at >= 0 {
		// SIP002: base64(method:password)@host:port or plain method:password@host:port
		userPart := rest[:at]
		hostPort := rest[at+1:]
		if decoded, ok := tryDecodeBase64(userPart); ok && strings.Contains(string(decoded), ":") {
			userPart = string(decoded)
		}
		colon := strings.Index(userPart, ":")
		if colon < 0 {
			return SimpleNode{}, false
		}
		method = userPart[:colon]
		password = userPart[colon+1:]
		u, err := url.Parse("ss://" + hostPort)
		if err != nil {
			return SimpleNode{}, false
		}
		server = u.Hostname()
		port, _ = strconv.Atoi(u.Port())
	} else {
		// Legacy base64(method:password@host:port)
		decoded, ok := tryDecodeBase64(rest)
		if !ok {
			return SimpleNode{}, false
		}
		s := string(decoded)
		at2 := strings.LastIndex(s, "@")
		if at2 < 0 {
			return SimpleNode{}, false
		}
		userPart := s[:at2]
		hostPort := s[at2+1:]
		colon := strings.Index(userPart, ":")
		if colon < 0 {
			return SimpleNode{}, false
		}
		method = userPart[:colon]
		password = userPart[colon+1:]
		u, err := url.Parse("ss://" + hostPort)
		if err != nil {
			return SimpleNode{}, false
		}
		server = u.Hostname()
		port, _ = strconv.Atoi(u.Port())
	}

	if method == "" || password == "" || server == "" || port < 1 || port > 65535 {
		return SimpleNode{}, false
	}
	if name == "" {
		name = fmt.Sprintf("ss-%d", idx)
	}
	return SimpleNode{
		Name:     name,
		Type:     "ss",
		Server:   server,
		Port:     port,
		Cipher:   method,
		Password: password,
		UDP:      true,
	}, true
}

func parseStandardProxyURI(line, nodeType string, idx int) (SimpleNode, bool) {
	u, err := url.Parse(line)
	if err != nil {
		return SimpleNode{}, false
	}
	server := u.Hostname()
	port, _ := strconv.Atoi(u.Port())
	if server == "" || port < 1 || port > 65535 {
		return SimpleNode{}, false
	}
	name := u.Fragment
	if unesc, err := url.QueryUnescape(name); err == nil && unesc != "" {
		name = unesc
	}
	if name == "" {
		name = fmt.Sprintf("%s-%d", nodeType, idx)
	}

	q := u.Query()
	sni := q.Get("sni")
	if sni == "" {
		sni = q.Get("peer")
	}
	insecure := q.Get("insecure") == "1" || strings.EqualFold(q.Get("insecure"), "true") ||
		q.Get("allowInsecure") == "1" || strings.EqualFold(q.Get("allowInsecure"), "true")

	n := SimpleNode{
		Name:           name,
		Type:           nodeType,
		Server:         server,
		Port:           port,
		SNI:            sni,
		SkipCertVerify: insecure,
		UDP:            true,
	}

	switch nodeType {
	case "trojan", "hysteria2":
		if u.User == nil {
			return SimpleNode{}, false
		}
		n.Password = u.User.Username()
		if n.Password == "" {
			return SimpleNode{}, false
		}
	case "vless":
		if u.User == nil {
			return SimpleNode{}, false
		}
		n.UUID = u.User.Username()
		if n.UUID == "" {
			return SimpleNode{}, false
		}
		sec := strings.ToLower(q.Get("security"))
		n.TLS = sec == "tls" || sec == "reality"
	case "socks5", "http":
		if u.User != nil {
			n.Username = u.User.Username()
			n.Password, _ = u.User.Password()
		}
		if strings.EqualFold(u.Scheme, "https") {
			n.TLS = true
		}
	}

	return n, true
}

func stringField(v any) string {
	switch x := v.(type) {
	case string:
		return strings.TrimSpace(x)
	case float64:
		return strconv.FormatInt(int64(x), 10)
	case int:
		return strconv.Itoa(x)
	default:
		return ""
	}
}

func intField(v any) int {
	switch x := v.(type) {
	case float64:
		return int(x)
	case int:
		return x
	case string:
		n, _ := strconv.Atoi(strings.TrimSpace(x))
		return n
	default:
		return 0
	}
}
