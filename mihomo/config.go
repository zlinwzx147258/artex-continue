// Package mihomo manages an isolated Mihomo (Clash.Meta) sidecar process,
// safe runtime YAML compilation, External Controller HTTP API access,
// subscription fetching, and binary discovery/installation.
package mihomo

import (
	"encoding/json"
	"fmt"
	"net/url"
	"strings"
	"time"
)

const (
	DefaultMixedPort      = 17890
	DefaultControllerPort = 19090
	DefaultMode           = "rule"
	DefaultLogLevel       = "warning"
	DefaultConfigSource   = "yaml"
	DefaultTestURL        = "https://www.gstatic.com/generate_204"

	ModeRule   = "rule"
	ModeGlobal = "global"
	ModeDirect = "direct"

	ConfigSourceYAML         = "yaml"
	ConfigSourceSubscription = "subscription"
	ConfigSourceNodes        = "nodes"
)

// Config holds the persistent JSON-serializable Mihomo configuration
// (stored in PostgreSQL settings under "mihomo_config").
// Controller secrets are NEVER stored in Config or marshaled to JSON.
type Config struct {
	Enabled               bool         `json:"enabled"`
	BinaryPath            string       `json:"binary_path"`
	MixedPort             int          `json:"mixed_port"`
	ControllerPort        int          `json:"controller_port"`
	DNSPort               int          `json:"dns_port"`
	Mode                  string       `json:"mode"`
	LogLevel              string       `json:"log_level"`
	AllowLAN              bool         `json:"allow_lan"`
	TunEnabled            bool         `json:"tun_enabled"`
	ConfigSource          string       `json:"config_source"`
	SubscriptionURL       string       `json:"subscription_url,omitempty"`
	SubscriptionUpdatedAt string       `json:"subscription_updated_at,omitempty"`
	CustomRules           []string     `json:"custom_rules,omitempty"`
	SimpleNodes           []SimpleNode `json:"simple_nodes,omitempty"`
	TestURL               string       `json:"test_url"`

	// Traffic takeover toggles.
	ProxyWorkers    bool `json:"proxy_workers"`
	ProxyLLM        bool `json:"proxy_llm"`
	ProxyWebSearch  bool `json:"proxy_web_search"`
	ProxySelfUpdate bool `json:"proxy_self_update"`
	ProxyMCPRemote  bool `json:"proxy_mcp_remote"`
	ProxyNotify     bool `json:"proxy_notify"`
	ProxyEnrichDNS  bool `json:"proxy_enrich_dns"`
}

// RedactedConfig is a safe API response DTO for Config that never exposes
// the raw SubscriptionURL (or any secret).
type RedactedConfig struct {
	Config
	SubscriptionURL       string `json:"subscription_url,omitempty"`
	SubscriptionURLSet    bool   `json:"subscription_url_set"`
	SubscriptionURLMasked string `json:"subscription_url_masked,omitempty"`
}

// SimpleNode defines a standalone proxy node for users without a Clash YAML subscription.
type SimpleNode struct {
	Name           string `json:"name"`
	Type           string `json:"type"` // socks5 | http | ss | trojan | vmess | vless | hysteria2
	Server         string `json:"server"`
	Port           int    `json:"port"`
	Username       string `json:"username,omitempty"`
	Password       string `json:"password,omitempty"`
	Cipher         string `json:"cipher,omitempty"`
	UUID           string `json:"uuid,omitempty"`
	TLS            bool   `json:"tls,omitempty"`
	SNI            string `json:"sni,omitempty"`
	SkipCertVerify bool   `json:"skip_cert_verify,omitempty"`
	UDP            bool   `json:"udp,omitempty"`
}

// Status reports live Mihomo service state for API/UI consumption.
// It intentionally excludes the controller secret and raw subscription URL.
type Status struct {
	Enabled        bool       `json:"enabled"`
	Running        bool       `json:"running"`
	PID            int        `json:"pid,omitempty"`
	BinaryPath     string     `json:"binary_path,omitempty"`
	BinarySource   string     `json:"binary_source,omitempty"`
	BinaryFound    bool       `json:"binary_found"`
	BinaryVersion  string     `json:"binary_version,omitempty"`
	RuntimeVersion string     `json:"runtime_version,omitempty"`
	MixedPort      int        `json:"mixed_port"`
	MixedProxyURL  string     `json:"mixed_proxy_url,omitempty"`
	ControllerAddr string     `json:"controller_addr,omitempty"`
	DNSPort        int        `json:"dns_port,omitempty"`
	DNSAddr        string     `json:"dns_addr,omitempty"`
	Mode           string     `json:"mode"`
	AllowLAN       bool       `json:"allow_lan"`
	TunEnabled     bool       `json:"tun_enabled"`
	ConfigSource   string     `json:"config_source"`
	ProfileBytes   int        `json:"profile_bytes"`
	StartedAt      *time.Time `json:"started_at,omitempty"`
	UptimeSeconds  int64      `json:"uptime_seconds,omitempty"`
	LastError      string     `json:"last_error,omitempty"`
}

// LogEntry represents a single captured Mihomo log line (secret-redacted).
type LogEntry struct {
	Time    time.Time `json:"time"`
	Stream  string    `json:"stream"` // stdout | stderr | service
	Message string    `json:"message"`
}

// DefaultConfig returns a Config populated with safe default values.
func DefaultConfig() Config {
	return Config{
		Enabled:         false,
		MixedPort:       DefaultMixedPort,
		ControllerPort:  DefaultControllerPort,
		DNSPort:         0,
		Mode:            DefaultMode,
		LogLevel:        DefaultLogLevel,
		AllowLAN:        false,
		TunEnabled:      false,
		ConfigSource:    DefaultConfigSource,
		TestURL:         DefaultTestURL,
		ProxyWorkers:    true,
		ProxyLLM:        false,
		ProxyWebSearch:  true,
		ProxySelfUpdate: true,
		ProxyMCPRemote:  false,
		ProxyNotify:     false,
		ProxyEnrichDNS:  false,
	}
}

// ParseConfigJSON unmarshals a JSON config string on top of DefaultConfig()
// so omitted boolean fields preserve their safe defaults.
func ParseConfigJSON(raw string) (Config, error) {
	cfg := DefaultConfig()
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return cfg, nil
	}
	if err := json.Unmarshal([]byte(raw), &cfg); err != nil {
		return Config{}, fmt.Errorf("parse mihomo config json: %w", err)
	}
	return NormalizeConfig(cfg), nil
}

// NormalizeConfig trims strings, fills default ports/modes/URLs when empty/zero,
// and returns a deep-copied Config.
func NormalizeConfig(cfg Config) Config {
	out := cfg
	out.BinaryPath = strings.TrimSpace(out.BinaryPath)
	out.SubscriptionURL = strings.TrimSpace(out.SubscriptionURL)
	out.SubscriptionUpdatedAt = strings.TrimSpace(out.SubscriptionUpdatedAt)

	if out.MixedPort == 0 {
		out.MixedPort = DefaultMixedPort
	}
	if out.ControllerPort == 0 {
		out.ControllerPort = DefaultControllerPort
	}
	out.Mode = strings.ToLower(strings.TrimSpace(out.Mode))
	if out.Mode == "" {
		out.Mode = DefaultMode
	}
	out.LogLevel = strings.ToLower(strings.TrimSpace(out.LogLevel))
	if out.LogLevel == "" {
		out.LogLevel = DefaultLogLevel
	}
	out.ConfigSource = strings.ToLower(strings.TrimSpace(out.ConfigSource))
	if out.ConfigSource == "" {
		out.ConfigSource = DefaultConfigSource
	}
	out.TestURL = strings.TrimSpace(out.TestURL)
	if out.TestURL == "" {
		out.TestURL = DefaultTestURL
	}

	if len(cfg.CustomRules) > 0 {
		rules := make([]string, 0, len(cfg.CustomRules))
		for _, r := range cfg.CustomRules {
			r = strings.TrimSpace(r)
			if r != "" {
				rules = append(rules, r)
			}
		}
		out.CustomRules = rules
	} else {
		out.CustomRules = nil
	}

	if len(cfg.SimpleNodes) > 0 {
		nodes := make([]SimpleNode, len(cfg.SimpleNodes))
		for i, n := range cfg.SimpleNodes {
			n.Name = strings.TrimSpace(n.Name)
			n.Type = strings.ToLower(strings.TrimSpace(n.Type))
			n.Server = strings.TrimSpace(n.Server)
			n.Username = strings.TrimSpace(n.Username)
			n.Cipher = strings.TrimSpace(n.Cipher)
			n.UUID = strings.TrimSpace(n.UUID)
			n.SNI = strings.TrimSpace(n.SNI)
			nodes[i] = n
		}
		out.SimpleNodes = nodes
	} else {
		out.SimpleNodes = nil
	}

	return out
}

// ValidateConfig validates a normalized Config.
func ValidateConfig(cfg Config) error {
	cfg = NormalizeConfig(cfg)

	if cfg.MixedPort < 1 || cfg.MixedPort > 65535 {
		return fmt.Errorf("invalid mixed_port %d: must be between 1 and 65535", cfg.MixedPort)
	}
	if cfg.ControllerPort < 1 || cfg.ControllerPort > 65535 {
		return fmt.Errorf("invalid controller_port %d: must be between 1 and 65535", cfg.ControllerPort)
	}
	if cfg.ControllerPort == cfg.MixedPort {
		return fmt.Errorf("controller_port (%d) must differ from mixed_port (%d)", cfg.ControllerPort, cfg.MixedPort)
	}
	if cfg.DNSPort < 0 || cfg.DNSPort > 65535 {
		return fmt.Errorf("invalid dns_port %d: must be 0 or between 1 and 65535", cfg.DNSPort)
	}
	if cfg.DNSPort > 0 && (cfg.DNSPort == cfg.MixedPort || cfg.DNSPort == cfg.ControllerPort) {
		return fmt.Errorf("dns_port (%d) must differ from mixed_port (%d) and controller_port (%d)", cfg.DNSPort, cfg.MixedPort, cfg.ControllerPort)
	}

	if !isValidMode(cfg.Mode) {
		return fmt.Errorf("invalid mode %q: must be one of rule, global, direct", cfg.Mode)
	}
	if !isValidLogLevel(cfg.LogLevel) {
		return fmt.Errorf("invalid log_level %q: must be one of silent, error, warning, info, debug", cfg.LogLevel)
	}
	if !isValidConfigSource(cfg.ConfigSource) {
		return fmt.Errorf("invalid config_source %q: must be one of yaml, subscription, nodes", cfg.ConfigSource)
	}

	if strings.ContainsAny(cfg.BinaryPath, "\x00\r\n") {
		return fmt.Errorf("invalid binary_path: contains control characters")
	}

	if cfg.SubscriptionURL != "" {
		if err := validateHTTPURL(cfg.SubscriptionURL); err != nil {
			return fmt.Errorf("invalid subscription_url: %w", err)
		}
	}
	if cfg.TestURL != "" {
		if err := validateHTTPURL(cfg.TestURL); err != nil {
			return fmt.Errorf("invalid test_url: %w", err)
		}
	}

	for i, r := range cfg.CustomRules {
		if strings.ContainsAny(r, "\r\n\x00") {
			return fmt.Errorf("invalid custom_rules[%d]: contains newline or control characters", i)
		}
	}

	if len(cfg.SimpleNodes) > 0 {
		if err := validateSimpleNodes(cfg.SimpleNodes); err != nil {
			return err
		}
	}

	return nil
}

// Redacted returns a safe copy of Config suitable for API responses, clearing
// SubscriptionURL and populating SubscriptionURLSet / SubscriptionURLMasked.
func (c Config) Redacted() RedactedConfig {
	cp := NormalizeConfig(c)
	rawSub := cp.SubscriptionURL
	cp.SubscriptionURL = ""
	return RedactedConfig{
		Config:                cp,
		SubscriptionURL:       "",
		SubscriptionURLSet:    rawSub != "",
		SubscriptionURLMasked: MaskSubscriptionURL(rawSub),
	}
}

// MaskSubscriptionURL masks userinfo, path tokens, query parameters, and fragments
// in a subscription URL while keeping the scheme and host recognizable.
func MaskSubscriptionURL(raw string) string {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return ""
	}
	u, err := url.Parse(raw)
	if err != nil || u.Scheme == "" || u.Host == "" {
		return "***"
	}
	var b strings.Builder
	b.WriteString(strings.ToLower(u.Scheme))
	b.WriteString("://")
	if u.User != nil {
		b.WriteString("***@")
	}
	b.WriteString(u.Host)
	if u.Path != "" && u.Path != "/" {
		b.WriteString("/***")
	}
	if u.RawQuery != "" {
		b.WriteString("?***")
	}
	return b.String()
}

func isValidMode(m string) bool {
	switch m {
	case ModeRule, ModeGlobal, ModeDirect:
		return true
	default:
		return false
	}
}

func isValidLogLevel(l string) bool {
	switch l {
	case "silent", "error", "warning", "info", "debug":
		return true
	default:
		return false
	}
}

func isValidConfigSource(s string) bool {
	switch s {
	case ConfigSourceYAML, ConfigSourceSubscription, ConfigSourceNodes:
		return true
	default:
		return false
	}
}

func validateHTTPURL(raw string) error {
	u, err := url.Parse(strings.TrimSpace(raw))
	if err != nil {
		return fmt.Errorf("malformed URL: %w", err)
	}
	scheme := strings.ToLower(u.Scheme)
	if scheme != "http" && scheme != "https" {
		return fmt.Errorf("unsupported scheme %q (expected http or https)", u.Scheme)
	}
	if u.Hostname() == "" {
		return fmt.Errorf("missing host")
	}
	return nil
}

func validateProxyURL(raw string) (*url.URL, error) {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return nil, nil
	}
	u, err := url.Parse(raw)
	if err != nil {
		return nil, fmt.Errorf("invalid proxy URL: %w", err)
	}
	switch strings.ToLower(u.Scheme) {
	case "http", "https", "socks5", "socks5h":
	default:
		return nil, fmt.Errorf("unsupported proxy scheme %q (expected http, https, socks5, or socks5h)", u.Scheme)
	}
	if u.Hostname() == "" {
		return nil, fmt.Errorf("proxy URL missing host")
	}
	return u, nil
}

func validateSimpleNodes(nodes []SimpleNode) error {
	seen := make(map[string]struct{}, len(nodes))
	for i, n := range nodes {
		name := strings.TrimSpace(n.Name)
		if name == "" {
			return fmt.Errorf("simple_nodes[%d]: name is required", i)
		}
		if strings.ContainsAny(name, "\r\n\x00,") {
			return fmt.Errorf("simple_nodes[%d]: invalid characters in name %q", i, name)
		}
		if _, dup := seen[name]; dup {
			return fmt.Errorf("simple_nodes[%d]: duplicate node name %q", i, name)
		}
		seen[name] = struct{}{}

		server := strings.TrimSpace(n.Server)
		if server == "" || strings.ContainsAny(server, "\r\n\x00 ") {
			return fmt.Errorf("simple_nodes[%d] (%s): invalid server", i, name)
		}
		if n.Port < 1 || n.Port > 65535 {
			return fmt.Errorf("simple_nodes[%d] (%s): invalid port %d", i, name, n.Port)
		}

		typ := strings.ToLower(strings.TrimSpace(n.Type))
		switch typ {
		case "socks5", "http":
		case "ss":
			if strings.TrimSpace(n.Cipher) == "" {
				return fmt.Errorf("simple_nodes[%d] (%s): ss requires cipher", i, name)
			}
			if n.Password == "" {
				return fmt.Errorf("simple_nodes[%d] (%s): ss requires password", i, name)
			}
		case "trojan":
			if n.Password == "" {
				return fmt.Errorf("simple_nodes[%d] (%s): trojan requires password", i, name)
			}
		case "vmess", "vless":
			if strings.TrimSpace(n.UUID) == "" {
				return fmt.Errorf("simple_nodes[%d] (%s): %s requires uuid", i, name, typ)
			}
		case "hysteria2":
			if n.Password == "" {
				return fmt.Errorf("simple_nodes[%d] (%s): hysteria2 requires password", i, name)
			}
		default:
			return fmt.Errorf("simple_nodes[%d] (%s): unsupported type %q", i, name, n.Type)
		}
	}
	return nil
}
