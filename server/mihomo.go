package server

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"

	"github.com/Autumn-27/artex/db"
	"github.com/Autumn-27/artex/mihomo"
	"github.com/Autumn-27/artex/traffic"
)

const (
	maxProxyConfigBodyBytes = 2 << 20  // 2 MiB
	maxProxyYAMLBodyBytes   = 10 << 20 // 10 MiB
	maxProxyLogLimit        = 500
	defaultProxyLogLimit    = 200
)

// ProxyRouteEntry describes how a single subsystem's traffic is currently routed.
type ProxyRouteEntry struct {
	Via    string `json:"via"`
	Target string `json:"target"`
}

// ProxyRoutes summarizes active routing decisions across all ARTEX subsystems.
type ProxyRoutes struct {
	Workers    ProxyRouteEntry `json:"workers"`
	LLMDefault ProxyRouteEntry `json:"llm_default"`
	WebSearch  ProxyRouteEntry `json:"web_search"`
	SelfUpdate ProxyRouteEntry `json:"self_update"`
	MCPRemote  ProxyRouteEntry `json:"mcp_remote"`
	Notify     ProxyRouteEntry `json:"notify"`
	EnrichDNS  ProxyRouteEntry `json:"enrich_dns"`
}

// ProxyConflict represents a detected configuration conflict, override, or
// platform caveat surfaced in GET /api/proxy/status.
type ProxyConflict struct {
	ID          string `json:"id"`
	Severity    string `json:"severity"` // "error" | "warning" | "info"
	Category    string `json:"category"` // "mihomo" | "egress" | "llm" | "web_search" | "mcp" | "system"
	Title       string `json:"title"`
	Detail      string `json:"detail"`
	TargetRoute string `json:"target_route"`
}

// ProxyMihomoStatus is the sanitized live status block for the Mihomo sidecar.
// Controller secrets and plaintext subscription URLs are NEVER included.
type ProxyMihomoStatus struct {
	Enabled          bool   `json:"enabled"`
	Running          bool   `json:"running"`
	PID              int    `json:"pid,omitempty"`
	Version          string `json:"version,omitempty"`
	BinaryVersion    string `json:"binary_version,omitempty"`
	RuntimeVersion   string `json:"runtime_version,omitempty"`
	BinaryPath       string `json:"binary_path,omitempty"`
	BinarySource     string `json:"binary_source,omitempty"`
	BinaryFound      bool   `json:"binary_found"`
	MixedPort        int    `json:"mixed_port"`
	ControllerPort   int    `json:"controller_port"`
	ControllerAddr   string `json:"controller_addr,omitempty"`
	DNSPort          int    `json:"dns_port"`
	DNSAddr          string `json:"dns_addr,omitempty"`
	Mode             string `json:"mode"`
	AllowLAN         bool   `json:"allow_lan"`
	TunEnabled       bool   `json:"tun_enabled"`
	ConfigSource     string `json:"config_source"`
	ProfileBytes     int    `json:"profile_bytes"`
	MixedProxyURL    string `json:"mixed_proxy_url,omitempty"`
	LastError        string `json:"last_error,omitempty"`
	StartedAt        string `json:"started_at,omitempty"`
	UptimeSeconds    int64  `json:"uptime_seconds,omitempty"`
	IntegrityWarning string `json:"integrity_warning,omitempty"`
}

// ProxyStatus is the full response DTO for GET /api/proxy/status and Mihomo
// start/stop/restart actions.
type ProxyStatus struct {
	EgressMode           string            `json:"egress_mode"`
	GlobalProxy          string            `json:"global_proxy"`
	GlobalProxyMasked    string            `json:"global_proxy_masked"`
	NoProxy              string            `json:"no_proxy"`
	TrafficCapture       bool              `json:"traffic_capture"`
	MITMProxyAddr        string            `json:"mitm_proxy_addr"`
	EffectiveWorkerProxy string            `json:"effective_worker_proxy"`
	EffectiveEgressProxy string            `json:"effective_egress_proxy"`
	Mihomo               ProxyMihomoStatus `json:"mihomo"`
	Routes               ProxyRoutes       `json:"routes"`
	Conflicts            []ProxyConflict   `json:"conflicts"`
}

// ProxyConfigResponse is returned by GET /api/proxy/config and PUT /api/proxy/config.
type ProxyConfigResponse struct {
	EgressMode        string                `json:"egress_mode"`
	GlobalProxy       string                `json:"global_proxy"`
	GlobalProxyMasked string                `json:"global_proxy_masked"`
	NoProxy           string                `json:"no_proxy"`
	Mihomo            mihomo.RedactedConfig `json:"mihomo"`
}

type proxyLogItem struct {
	Time    string `json:"time"`
	Level   string `json:"level"`
	Stream  string `json:"stream"`
	Message string `json:"message"`
}

// registerProxyRoutes mounts all /api/proxy/* endpoints on the JWT-authenticated mux.
func (s *Server) registerProxyRoutes(mux *http.ServeMux) {
	mux.HandleFunc("GET /api/proxy/status", s.proxyStatus)
	mux.HandleFunc("GET /api/proxy/config", s.proxyGetConfig)
	mux.HandleFunc("PUT /api/proxy/config", s.proxyPutConfig)
	mux.HandleFunc("GET /api/proxy/mihomo/yaml", s.proxyMihomoGetYAML)
	mux.HandleFunc("PUT /api/proxy/mihomo/yaml", s.proxyMihomoPutYAML)
	mux.HandleFunc("POST /api/proxy/mihomo/subscription/fetch", s.proxyMihomoFetchSubscription)
	mux.HandleFunc("POST /api/proxy/mihomo/nodes/compile", s.proxyMihomoCompileNodes)
	mux.HandleFunc("POST /api/proxy/mihomo/start", s.proxyMihomoStart)
	mux.HandleFunc("POST /api/proxy/mihomo/stop", s.proxyMihomoStop)
	mux.HandleFunc("POST /api/proxy/mihomo/restart", s.proxyMihomoRestart)
	mux.HandleFunc("POST /api/proxy/mihomo/install", s.proxyMihomoInstall)
	mux.HandleFunc("GET /api/proxy/mihomo/proxies", s.proxyMihomoListProxies)
	mux.HandleFunc("PUT /api/proxy/mihomo/proxies/select", s.proxyMihomoSelectProxy)
	mux.HandleFunc("POST /api/proxy/mihomo/proxies/delay", s.proxyMihomoTestDelay)
	mux.HandleFunc("PUT /api/proxy/mihomo/mode", s.proxyMihomoSetMode)
	mux.HandleFunc("GET /api/proxy/mihomo/connections", s.proxyMihomoListConnections)
	mux.HandleFunc("DELETE /api/proxy/mihomo/connections", s.proxyMihomoCloseConnections)
	mux.HandleFunc("GET /api/proxy/mihomo/logs", s.proxyMihomoLogs)
}

func (s *Server) ensureMihomoService() (*mihomo.Service, error) {
	if s == nil || s.m == nil {
		return nil, errors.New("manager unavailable")
	}
	if svc := s.m.MihomoService(); svc != nil {
		return svc, nil
	}
	s.m.mu.Lock()
	if s.m.mihomo != nil {
		svc := s.m.mihomo
		s.m.mu.Unlock()
		return svc, nil
	}
	dir := s.m.mihomoDir
	if dir == "" {
		dir = resolveMihomoDir(s.m.keyDir, s.m.dir)
		s.m.mihomoDir = dir
	}
	cfg := s.m.mihomoConfigLocked()
	noProxy := traffic.NormalizeNoProxy(s.m.noProxy)
	s.m.mu.Unlock()

	svc, err := mihomo.NewService(dir, cfg)
	if err != nil {
		return nil, err
	}
	svc.SetNoProxy(noProxy)
	s.m.mu.Lock()
	if s.m.mihomo == nil {
		s.m.mihomo = svc
	} else {
		svc = s.m.mihomo
	}
	s.m.mu.Unlock()
	s.m.syncEgressRuntime()
	return svc, nil
}

// buildProxyStatus assembles the live unified egress status, subsystem route
// summary, and live conflict diagnostics.
func (s *Server) buildProxyStatus(ctx context.Context) ProxyStatus {
	if s == nil || s.m == nil {
		return ProxyStatus{
			EgressMode: EgressModeDirect,
			NoProxy:    traffic.NormalizeNoProxy(""),
			Conflicts:  []ProxyConflict{},
		}
	}

	m := s.m
	egressMode := m.EgressMode()
	globalProxy := m.GlobalProxy()
	globalProxyMasked := traffic.MaskProxyURL(globalProxy)
	noProxy := m.NoProxy()
	captureOn := m.TrafficEnabled()
	mitmAddr := ""
	if captureOn && m.traffic != nil {
		mitmAddr = m.traffic.ProxyAddr()
	}
	effectiveWorker := traffic.MaskProxyURL(m.ProxyAddr())
	effectiveEgress := traffic.MaskProxyURL(m.EgressProxy())

	cfg := m.MihomoConfig()
	svc := m.MihomoService()
	if svc == nil {
		svc, _ = s.ensureMihomoService()
	}

	var rawSt mihomo.Status
	if svc != nil {
		rawSt = svc.Status(ctx)
	} else {
		rawSt = mihomo.Status{
			Enabled:        cfg.Enabled,
			MixedPort:      cfg.MixedPort,
			ControllerAddr: fmt.Sprintf("127.0.0.1:%d", cfg.ControllerPort),
			DNSPort:        cfg.DNSPort,
			Mode:           cfg.Mode,
			AllowLAN:       cfg.AllowLAN,
			TunEnabled:     cfg.TunEnabled,
			ConfigSource:   cfg.ConfigSource,
		}
	}

	ver := rawSt.RuntimeVersion
	if ver == "" {
		ver = rawSt.BinaryVersion
	}
	startedAt := ""
	if rawSt.StartedAt != nil && !rawSt.StartedAt.IsZero() {
		startedAt = rawSt.StartedAt.UTC().Format(time.RFC3339)
	}
	integrityWarn := processIntegrityWarning()

	mihomoStatus := ProxyMihomoStatus{
		Enabled:          rawSt.Enabled,
		Running:          rawSt.Running,
		PID:              rawSt.PID,
		Version:          ver,
		BinaryVersion:    rawSt.BinaryVersion,
		RuntimeVersion:   rawSt.RuntimeVersion,
		BinaryPath:       rawSt.BinaryPath,
		BinarySource:     rawSt.BinarySource,
		BinaryFound:      rawSt.BinaryFound,
		MixedPort:        rawSt.MixedPort,
		ControllerPort:   cfg.ControllerPort,
		ControllerAddr:   rawSt.ControllerAddr,
		DNSPort:          rawSt.DNSPort,
		DNSAddr:          rawSt.DNSAddr,
		Mode:             rawSt.Mode,
		AllowLAN:         rawSt.AllowLAN,
		TunEnabled:       rawSt.TunEnabled,
		ConfigSource:     rawSt.ConfigSource,
		ProfileBytes:     rawSt.ProfileBytes,
		MixedProxyURL:    rawSt.MixedProxyURL,
		LastError:        rawSt.LastError,
		StartedAt:        startedAt,
		UptimeSeconds:    rawSt.UptimeSeconds,
		IntegrityWarning: integrityWarn,
	}

	routes := s.computeProxyRoutes(egressMode, captureOn, mitmAddr, effectiveEgress)
	conflicts := s.detectProxyConflicts(egressMode, globalProxy, noProxy, cfg, mihomoStatus)

	return ProxyStatus{
		EgressMode:           egressMode,
		GlobalProxy:          globalProxy,
		GlobalProxyMasked:    globalProxyMasked,
		NoProxy:              noProxy,
		TrafficCapture:       captureOn,
		MITMProxyAddr:        mitmAddr,
		EffectiveWorkerProxy: effectiveWorker,
		EffectiveEgressProxy: effectiveEgress,
		Mihomo:               mihomoStatus,
		Routes:               routes,
		Conflicts:            conflicts,
	}
}

func (s *Server) computeProxyRoutes(egressMode string, captureOn bool, mitmAddr, effectiveEgress string) ProxyRoutes {
	m := s.m
	var workers ProxyRouteEntry
	if captureOn && mitmAddr != "" {
		if effectiveEgress != "" {
			workers = ProxyRouteEntry{
				Via:    "mitm+" + egressMode,
				Target: mitmAddr + " -> " + effectiveEgress,
			}
		} else {
			workers = ProxyRouteEntry{
				Via:    "mitm",
				Target: mitmAddr,
			}
		}
	} else if effectiveEgress != "" {
		workers = ProxyRouteEntry{
			Via:    egressMode,
			Target: effectiveEgress,
		}
	} else {
		workers = ProxyRouteEntry{Via: "direct", Target: ""}
	}

	llmTarget, llmVia := m.EffectiveLLMProxy("", "")
	_, wsBackend, _, _, _ := m.WebSearch()
	var activeProxy, activeBaseURL string
	if strings.EqualFold(strings.TrimSpace(wsBackend), deepSeekWebSearchBackend) {
		activeBaseURL, _, _, activeProxy = m.deepSeekSearchCredsFull()
	}
	wsTarget, wsVia := m.EffectiveWebSearchProxy(wsBackend, activeProxy, activeBaseURL)
	updTarget, updVia := m.EffectiveSelfUpdateProxy()
	mcpTarget, mcpVia := m.EffectiveRemoteMCPProxy()
	notifyTarget, notifyVia := m.EffectiveNotifyProxy()
	dnsAddr := m.EffectiveEnrichDNS()
	dnsRoute := ProxyRouteEntry{Via: "direct", Target: ""}
	if dnsAddr != "" {
		dnsRoute = ProxyRouteEntry{Via: "mihomo", Target: dnsAddr}
	}

	return ProxyRoutes{
		Workers:    workers,
		LLMDefault: ProxyRouteEntry{Via: llmVia, Target: traffic.MaskProxyURL(llmTarget)},
		WebSearch:  ProxyRouteEntry{Via: wsVia, Target: traffic.MaskProxyURL(wsTarget)},
		SelfUpdate: ProxyRouteEntry{Via: updVia, Target: traffic.MaskProxyURL(updTarget)},
		MCPRemote:  ProxyRouteEntry{Via: mcpVia, Target: traffic.MaskProxyURL(mcpTarget)},
		Notify:     ProxyRouteEntry{Via: notifyVia, Target: traffic.MaskProxyURL(notifyTarget)},
		EnrichDNS:  dnsRoute,
	}
}

// detectProxyConflicts inspects live egress, Mihomo, LLM profiles, web search,
// MCP servers, and platform integrity state for actionable configuration conflicts.
func (s *Server) detectProxyConflicts(
	egressMode, globalProxy, noProxy string,
	cfg mihomo.Config,
	st ProxyMihomoStatus,
) []ProxyConflict {
	var wsProxy string
	var profiles []*db.LLMProfile
	var mcps []*db.MCPServer
	if s.m != nil {
		_, _, _, _, wsProxy = s.m.WebSearch()
		if s.m.pg != nil {
			profiles, _ = s.m.pg.ListProfiles()
			mcps, _ = s.m.pg.ListMCP()
		}
	}
	return detectProxyConflictsWith(egressMode, globalProxy, noProxy, wsProxy, cfg, st, profiles, mcps)
}

func detectProxyConflictsWith(
	egressMode, globalProxy, noProxy, wsProxy string,
	cfg mihomo.Config,
	st ProxyMihomoStatus,
	profiles []*db.LLMProfile,
	mcps []*db.MCPServer,
) []ProxyConflict {
	conflicts := make([]ProxyConflict, 0)

	// 1. Mihomo enabled (or selected) but binary missing.
	if (egressMode == EgressModeMihomo || cfg.Enabled) && !st.BinaryFound {
		conflicts = append(conflicts, ProxyConflict{
			ID:          "mihomo-binary-missing",
			Severity:    "error",
			Category:    "mihomo",
			Title:       "未检测到 Mihomo 内核二进制文件",
			Detail:      "已选择 Mihomo 模式但尚未安装内核。请在「内核与订阅配置」中一键安装内核或指定已有 mihomo 可执行文件路径。",
			TargetRoute: "/system/proxy",
		})
	}

	// 2. Mihomo active while manual global_proxy is still filled -> info that manual proxy is bypassed.
	if egressMode == EgressModeMihomo && strings.TrimSpace(globalProxy) != "" {
		conflicts = append(conflicts, ProxyConflict{
			ID:          "manual-proxy-bypassed",
			Severity:    "info",
			Category:    "egress",
			Title:       "外部手动代理当前未生效",
			Detail:      fmt.Sprintf("当前出口模式为 Mihomo 内核，已保存的外部代理 %s 已被旁路（仅在切回「外部代理」模式时生效）。", traffic.MaskProxyURL(globalProxy)),
			TargetRoute: "/system/proxy",
		})
	}

	// 3 & 4. Inspect LLM profiles for custom proxy overrides and loopback auto-bypass.
	if egressMode == EgressModeMihomo && cfg.ProxyLLM && len(profiles) > 0 {
		var customNames []string
		var loopbackNames []string
		for _, p := range profiles {
			if p == nil {
				continue
			}
			pProxy := strings.TrimSpace(p.Proxy)
			if pProxy != "" && !traffic.IsDirectSentinel(pProxy) {
				customNames = append(customNames, fmt.Sprintf("%s (%s)", p.Name, traffic.MaskProxyURL(pProxy)))
				continue
			}
			if pProxy == "" && strings.TrimSpace(p.BaseURL) != "" && isLoopbackEndpoint(p.BaseURL) {
				loopbackNames = append(loopbackNames, p.Name)
			}
		}
		if len(customNames) > 0 {
			conflicts = append(conflicts, ProxyConflict{
				ID:          "llm-custom-proxy-override",
				Severity:    "warning",
				Category:    "llm",
				Title:       "部分 LLM 配置设置了独立自定义代理",
				Detail:      fmt.Sprintf("已开启 Mihomo 代理 LLM 供应商，但以下配置显式设置了独立代理并将优先生效：%s。如需统一走 Mihomo，请将其改为「跟随全局」。", strings.Join(customNames, "、")),
				TargetRoute: "/system/llm",
			})
		}
		if len(loopbackNames) > 0 {
			conflicts = append(conflicts, ProxyConflict{
				ID:          "llm-loopback-auto-bypass",
				Severity:    "info",
				Category:    "llm",
				Title:       "本地环回 LLM 网关已自动直连绕过",
				Detail:      fmt.Sprintf("以下 LLM 配置指向本机环回地址（127.0.0.1 / localhost），即使开启 Mihomo 代理 LLM 也会自动直连绕过：%s。", strings.Join(loopbackNames, "、")),
				TargetRoute: "/system/llm",
			})
		}
	}

	// 5. web_search_proxy explicit override differing from Mihomo.
	wsProxy = strings.TrimSpace(wsProxy)
	if egressMode == EgressModeMihomo && cfg.ProxyWebSearch && wsProxy != "" {
		mihomoURL := st.MixedProxyURL
		if mihomoURL == "" && cfg.MixedPort > 0 {
			mihomoURL = fmt.Sprintf("http://127.0.0.1:%d", cfg.MixedPort)
		}
		if !strings.EqualFold(wsProxy, mihomoURL) {
			sev := "warning"
			detail := fmt.Sprintf("网络搜索独立代理设置为 %s，将覆盖 Mihomo 出口。如需跟随 Mihomo，请改为「跟随系统出口」。", traffic.MaskProxyURL(wsProxy))
			if traffic.IsDirectSentinel(wsProxy) {
				sev = "info"
				detail = "网络搜索当前设置为「强制直连」，不会走 Mihomo 出口。"
			}
			conflicts = append(conflicts, ProxyConflict{
				ID:          "web-search-proxy-override",
				Severity:    sev,
				Category:    "web_search",
				Title:       "网络搜索存在独立代理覆盖",
				Detail:      detail,
				TargetRoute: "/system/settings",
			})
		}
	}

	// 6. stdio MCP servers whose env manually sets HTTP_PROXY / HTTPS_PROXY / ALL_PROXY.
	if len(mcps) > 0 {
		var overridden []string
		for _, srv := range mcps {
			if srv == nil || srv.Transport != "stdio" {
				continue
			}
			if hasManualProxyEnv(jsonStrMap(srv.Env)) {
				overridden = append(overridden, srv.Name)
			}
		}
		if len(overridden) > 0 {
			conflicts = append(conflicts, ProxyConflict{
				ID:          "mcp-stdio-manual-proxy-env",
				Severity:    "warning",
				Category:    "mcp",
				Title:       "部分 stdio MCP 手动配置了代理环境变量",
				Detail:      fmt.Sprintf("以下 stdio MCP 在 env 中手动设置了 HTTP_PROXY / HTTPS_PROXY / ALL_PROXY，将覆盖系统托管出口：%s。", strings.Join(overridden, "、")),
				TargetRoute: "/system/mcp",
			})
		}
	}

	// 7. global_proxy containing user:pass@ credentials warning for Chromium browser MCP.
	if egressMode == EgressModeManual && hasProxyCredentials(globalProxy) {
		conflicts = append(conflicts, ProxyConflict{
			ID:          "browser-mcp-proxy-auth",
			Severity:    "warning",
			Category:    "mcp",
			Title:       "外部代理含账号密码，Chromium 浏览器 MCP 不直接支持认证参数",
			Detail:      fmt.Sprintf("当前外部代理 %s 包含认证信息，Chromium --proxy-server 不支持内嵌 user:pass@。建议开启流量捕获（经本地 MITM 转发）或改用 Mihomo 托管出口。", traffic.MaskProxyURL(globalProxy)),
			TargetRoute: "/system/proxy",
		})
	}

	// 8. Windows Low integrity warning when TUN enabled or Mihomo running/selected.
	if st.IntegrityWarning != "" && (cfg.TunEnabled || st.Running || egressMode == EgressModeMihomo) {
		conflicts = append(conflicts, ProxyConflict{
			ID:          "windows-low-integrity",
			Severity:    "warning",
			Category:    "system",
			Title:       "Windows 低完整性模式可能限制 Mihomo / TUN",
			Detail:      st.IntegrityWarning,
			TargetRoute: "/system/proxy",
		})
	}

	_ = noProxy
	return conflicts
}

func isLoopbackEndpoint(rawURL string) bool {
	u, err := url.Parse(strings.TrimSpace(rawURL))
	if err != nil {
		return false
	}
	host := strings.ToLower(strings.TrimSpace(u.Hostname()))
	if host == "" {
		return false
	}
	if host == "localhost" || strings.HasSuffix(host, ".localhost") {
		return true
	}
	if ip := net.ParseIP(host); ip != nil {
		return ip.IsLoopback()
	}
	return false
}

func hasManualProxyEnv(env map[string]string) bool {
	for k, v := range env {
		if strings.TrimSpace(v) == "" {
			continue
		}
		switch strings.ToUpper(strings.TrimSpace(k)) {
		case "HTTP_PROXY", "HTTPS_PROXY", "ALL_PROXY":
			return true
		}
	}
	return false
}

func hasProxyCredentials(raw string) bool {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return false
	}
	u, err := url.Parse(raw)
	if err != nil {
		return strings.Contains(raw, "@")
	}
	return u.User != nil
}

// ---------- GET /api/proxy/status ----------

func (s *Server) proxyStatus(w http.ResponseWriter, r *http.Request) {
	writeJSON(w, http.StatusOK, s.buildProxyStatus(r.Context()))
}

// ---------- GET / PUT /api/proxy/config ----------

func (s *Server) buildProxyConfigResponse() ProxyConfigResponse {
	if s == nil || s.m == nil {
		return ProxyConfigResponse{
			EgressMode: EgressModeDirect,
			NoProxy:    traffic.NormalizeNoProxy(""),
			Mihomo:     mihomo.DefaultConfig().Redacted(),
		}
	}
	gp := s.m.GlobalProxy()
	return ProxyConfigResponse{
		EgressMode:        s.m.EgressMode(),
		GlobalProxy:       gp,
		GlobalProxyMasked: traffic.MaskProxyURL(gp),
		NoProxy:           s.m.NoProxy(),
		Mihomo:            s.m.MihomoConfig().Redacted(),
	}
}

func (s *Server) proxyGetConfig(w http.ResponseWriter, r *http.Request) {
	writeJSON(w, http.StatusOK, s.buildProxyConfigResponse())
}

func (s *Server) proxyPutConfig(w http.ResponseWriter, r *http.Request) {
	if s.m == nil {
		writeErr(w, http.StatusServiceUnavailable, "manager unavailable")
		return
	}
	var req struct {
		EgressMode           *string          `json:"egress_mode"`
		GlobalProxy          *string          `json:"global_proxy"`
		NoProxy              *string          `json:"no_proxy"`
		ClearSubscriptionURL bool             `json:"clear_subscription_url"`
		Mihomo               *json.RawMessage `json:"mihomo"`
	}
	if err := decodeLimited(w, r, &req, maxProxyConfigBodyBytes); err != nil {
		var mbe *http.MaxBytesError
		if errors.As(err, &mbe) {
			writeErr(w, http.StatusRequestEntityTooLarge, "请求体过大")
			return
		}
		writeErr(w, http.StatusBadRequest, err.Error())
		return
	}

	// Pre-validate all fields before committing any partial change.
	if req.EgressMode != nil {
		if _, err := normalizeEgressMode(*req.EgressMode); err != nil {
			writeErr(w, http.StatusBadRequest, err.Error())
			return
		}
	}
	if req.GlobalProxy != nil {
		gp := strings.TrimSpace(*req.GlobalProxy)
		if gp != "" {
			if _, err := traffic.ValidateProxyURL(gp); err != nil {
				writeErr(w, http.StatusBadRequest, err.Error())
				return
			}
		}
	}

	oldCfg := s.m.MihomoConfig()
	nextCfg := oldCfg
	mihomoChanged := false

	if req.Mihomo != nil && len(bytesTrimSpace(*req.Mihomo)) > 0 {
		// Detect optional nested clear_subscription_url and subscription_url presence.
		var rawFields map[string]json.RawMessage
		if err := json.Unmarshal(*req.Mihomo, &rawFields); err != nil {
			writeErr(w, http.StatusBadRequest, "解析 mihomo 配置失败: "+err.Error())
			return
		}
		if v, ok := rawFields["clear_subscription_url"]; ok {
			var clr bool
			if err := json.Unmarshal(v, &clr); err == nil && clr {
				req.ClearSubscriptionURL = true
			}
		}
		preservedSub := oldCfg.SubscriptionURL
		preservedSubAt := oldCfg.SubscriptionUpdatedAt
		// Unmarshal patch onto a copy of current config so omitted fields stay intact.
		if err := json.Unmarshal(*req.Mihomo, &nextCfg); err != nil {
			writeErr(w, http.StatusBadRequest, "解析 mihomo 配置失败: "+err.Error())
			return
		}
		if req.ClearSubscriptionURL {
			nextCfg.SubscriptionURL = ""
			nextCfg.SubscriptionUpdatedAt = ""
		} else if strings.TrimSpace(nextCfg.SubscriptionURL) == "" {
			// GET /api/proxy/config redacts subscription_url to ""; preserve stored value
			// unless explicitly replaced or cleared.
			nextCfg.SubscriptionURL = preservedSub
			if strings.TrimSpace(nextCfg.SubscriptionUpdatedAt) == "" {
				nextCfg.SubscriptionUpdatedAt = preservedSubAt
			}
		}
		nextCfg = mihomo.NormalizeConfig(nextCfg)
		if err := mihomo.ValidateConfig(nextCfg); err != nil {
			writeErr(w, http.StatusBadRequest, err.Error())
			return
		}
		mihomoChanged = true
	} else if req.ClearSubscriptionURL {
		nextCfg.SubscriptionURL = ""
		nextCfg.SubscriptionUpdatedAt = ""
		mihomoChanged = true
	}

	if req.GlobalProxy != nil {
		if err := s.m.SetGlobalProxy(*req.GlobalProxy); err != nil {
			writeErr(w, http.StatusBadRequest, err.Error())
			return
		}
	}
	if req.NoProxy != nil {
		if err := s.m.SetNoProxy(*req.NoProxy); err != nil {
			writeStoreErr(w, err)
			return
		}
	}
	if req.EgressMode != nil {
		if err := s.m.SetEgressMode(*req.EgressMode); err != nil {
			writeErr(w, http.StatusBadRequest, err.Error())
			return
		}
	}
	if mihomoChanged {
		if err := s.m.SaveMihomoConfig(nextCfg); err != nil {
			writeStoreErr(w, err)
			return
		}
	}

	// If Mihomo is currently running and its config or NO_PROXY changed, hot-reload
	// or restart it so runtime.yaml reflects the saved settings immediately.
	if svc := s.m.MihomoService(); svc != nil && svc.Running() && (mihomoChanged || req.NoProxy != nil) {
		needRestart := mihomoChanged && (oldCfg.MixedPort != nextCfg.MixedPort ||
			oldCfg.ControllerPort != nextCfg.ControllerPort ||
			oldCfg.DNSPort != nextCfg.DNSPort ||
			oldCfg.AllowLAN != nextCfg.AllowLAN ||
			oldCfg.TunEnabled != nextCfg.TunEnabled ||
			oldCfg.BinaryPath != nextCfg.BinaryPath)
		var rerr error
		if needRestart {
			rerr = svc.Restart(r.Context())
		} else {
			rerr = svc.Reload(r.Context())
		}
		if rerr != nil {
			log.Printf("[mihomo] 配置更新后重载失败: %v", rerr)
		}
	}

	s.refreshEgressAndAgents()
	writeJSON(w, http.StatusOK, s.buildProxyConfigResponse())
}

func bytesTrimSpace(b []byte) []byte {
	return []byte(strings.TrimSpace(string(b)))
}

// ---------- GET / PUT /api/proxy/mihomo/yaml ----------

func (s *Server) proxyMihomoGetYAML(w http.ResponseWriter, r *http.Request) {
	svc, err := s.ensureMihomoService()
	if err != nil {
		writeStoreErrMsg(w, err, "Mihomo 服务不可用")
		return
	}
	content, err := svc.ReadProfile()
	if err != nil {
		writeStoreErrMsg(w, err, "读取 Mihomo 配置失败")
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"yaml":          content,
		"config_source": s.m.MihomoConfig().ConfigSource,
	})
}

func (s *Server) proxyMihomoPutYAML(w http.ResponseWriter, r *http.Request) {
	svc, err := s.ensureMihomoService()
	if err != nil {
		writeStoreErrMsg(w, err, "Mihomo 服务不可用")
		return
	}
	var req struct {
		YAML string `json:"yaml"`
	}
	if err := decodeLimited(w, r, &req, maxProxyYAMLBodyBytes); err != nil {
		var mbe *http.MaxBytesError
		if errors.As(err, &mbe) {
			writeErr(w, http.StatusRequestEntityTooLarge, "YAML 配置过大（上限 10 MiB）")
			return
		}
		writeErr(w, http.StatusBadRequest, err.Error())
		return
	}
	// Validate profile YAML syntax and full runtime compilation before persisting.
	cfg := s.m.MihomoConfig()
	if _, err := mihomo.BuildRuntimeConfig(req.YAML, cfg, s.m.NoProxy(), "validation-placeholder-secret-0123456789"); err != nil {
		writeErr(w, http.StatusBadRequest, "YAML 配置校验失败: "+err.Error())
		return
	}
	if err := svc.WriteProfile(req.YAML); err != nil {
		writeErr(w, http.StatusBadRequest, err.Error())
		return
	}
	cfg.ConfigSource = mihomo.ConfigSourceYAML
	if err := s.m.SaveMihomoConfig(cfg); err != nil {
		writeStoreErr(w, err)
		return
	}
	reloaded := false
	if svc.Running() {
		if err := svc.Reload(r.Context()); err != nil {
			writeErr(w, http.StatusBadGateway, "YAML 已保存但热重载失败: "+err.Error())
			return
		}
		reloaded = true
		s.refreshEgressAndAgents()
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"ok":       true,
		"reloaded": reloaded,
	})
}

// ---------- POST /api/proxy/mihomo/subscription/fetch ----------

func (s *Server) proxyMihomoFetchSubscription(w http.ResponseWriter, r *http.Request) {
	svc, err := s.ensureMihomoService()
	if err != nil {
		writeStoreErrMsg(w, err, "Mihomo 服务不可用")
		return
	}
	var req struct {
		URL        string `json:"url"`
		FetchProxy string `json:"fetch_proxy"`
		SaveURL    *bool  `json:"save_url"`
	}
	if err := decodeLimited(w, r, &req, 64<<10); err != nil && !errors.Is(err, io.EOF) {
		writeErr(w, http.StatusBadRequest, err.Error())
		return
	}

	cfg := s.m.MihomoConfig()
	subURL := strings.TrimSpace(req.URL)
	if subURL == "" {
		subURL = strings.TrimSpace(cfg.SubscriptionURL)
	}
	if subURL == "" {
		writeErr(w, http.StatusBadRequest, "请提供订阅链接")
		return
	}

	fetchProxy := strings.TrimSpace(req.FetchProxy)
	if err := traffic.ValidateProxySetting(fetchProxy); err != nil {
		writeErr(w, http.StatusBadRequest, err.Error())
		return
	}
	if traffic.IsDirectSentinel(fetchProxy) {
		fetchProxy = ""
	}

	fetchCtx, cancel := context.WithTimeout(r.Context(), 30*time.Second)
	defer cancel()
	yamlText, err := mihomo.FetchSubscription(fetchCtx, subURL, fetchProxy)
	if err != nil {
		writeErr(w, http.StatusBadGateway, "拉取订阅失败: "+err.Error())
		return
	}

	if err := svc.WriteProfile(yamlText); err != nil {
		writeErr(w, http.StatusBadRequest, "订阅内容写入失败: "+err.Error())
		return
	}

	now := time.Now().UTC().Format(time.RFC3339)
	cfg.ConfigSource = mihomo.ConfigSourceSubscription
	cfg.SubscriptionUpdatedAt = now
	if req.SaveURL == nil || *req.SaveURL {
		cfg.SubscriptionURL = subURL
	}
	if err := s.m.SaveMihomoConfig(cfg); err != nil {
		writeStoreErr(w, err)
		return
	}

	reloaded := false
	if svc.Running() {
		if err := svc.Reload(r.Context()); err != nil {
			log.Printf("[mihomo] 订阅拉取后热重载失败: %v", err)
		} else {
			reloaded = true
			s.refreshEgressAndAgents()
		}
	}

	writeJSON(w, http.StatusOK, map[string]any{
		"ok":                      true,
		"bytes":                   len(yamlText),
		"reloaded":                reloaded,
		"subscription_url_masked": mihomo.MaskSubscriptionURL(cfg.SubscriptionURL),
		"subscription_updated_at": now,
	})
}

// ---------- POST /api/proxy/mihomo/nodes/compile ----------

func (s *Server) proxyMihomoCompileNodes(w http.ResponseWriter, r *http.Request) {
	svc, err := s.ensureMihomoService()
	if err != nil {
		writeStoreErrMsg(w, err, "Mihomo 服务不可用")
		return
	}
	var req struct {
		Nodes []mihomo.SimpleNode `json:"nodes"`
		Apply bool                `json:"apply"`
	}
	if err := decodeLimited(w, r, &req, maxProxyConfigBodyBytes); err != nil {
		writeErr(w, http.StatusBadRequest, err.Error())
		return
	}

	compiledYAML, err := mihomo.CompileSimpleNodesYAML(req.Nodes)
	if err != nil {
		writeErr(w, http.StatusBadRequest, err.Error())
		return
	}

	reloaded := false
	if req.Apply {
		if err := svc.WriteProfile(compiledYAML); err != nil {
			writeErr(w, http.StatusBadRequest, err.Error())
			return
		}
		cfg := s.m.MihomoConfig()
		cfg.SimpleNodes = req.Nodes
		cfg.ConfigSource = mihomo.ConfigSourceNodes
		if err := s.m.SaveMihomoConfig(cfg); err != nil {
			writeStoreErr(w, err)
			return
		}
		if svc.Running() {
			if err := svc.Reload(r.Context()); err != nil {
				writeErr(w, http.StatusBadGateway, "节点配置已保存但热重载失败: "+err.Error())
				return
			}
			reloaded = true
			s.refreshEgressAndAgents()
		}
	}

	writeJSON(w, http.StatusOK, map[string]any{
		"ok":       true,
		"yaml":     compiledYAML,
		"reloaded": reloaded,
	})
}

// ---------- POST /api/proxy/mihomo/{start|stop|restart} ----------

func (s *Server) proxyMihomoStart(w http.ResponseWriter, r *http.Request) {
	svc, err := s.ensureMihomoService()
	if err != nil {
		writeStoreErrMsg(w, err, "Mihomo 服务不可用")
		return
	}
	if err := svc.Start(r.Context()); err != nil {
		writeErr(w, http.StatusBadGateway, "启动 Mihomo 失败: "+err.Error())
		return
	}
	cfg := s.m.MihomoConfig()
	cfg.Enabled = true
	if err := s.m.SaveMihomoConfig(cfg); err != nil {
		writeStoreErr(w, err)
		return
	}
	if s.m.EgressMode() != EgressModeMihomo {
		if err := s.m.SetEgressMode(EgressModeMihomo); err != nil {
			writeStoreErr(w, err)
			return
		}
	}
	s.refreshEgressAndAgents()
	writeJSON(w, http.StatusOK, s.buildProxyStatus(r.Context()))
}

func (s *Server) proxyMihomoStop(w http.ResponseWriter, r *http.Request) {
	svc, err := s.ensureMihomoService()
	if err != nil {
		writeStoreErrMsg(w, err, "Mihomo 服务不可用")
		return
	}
	if err := svc.Stop(); err != nil {
		writeErr(w, http.StatusInternalServerError, "停止 Mihomo 失败: "+err.Error())
		return
	}
	cfg := s.m.MihomoConfig()
	cfg.Enabled = false
	if err := s.m.SaveMihomoConfig(cfg); err != nil {
		writeStoreErr(w, err)
		return
	}
	s.refreshEgressAndAgents()
	writeJSON(w, http.StatusOK, s.buildProxyStatus(r.Context()))
}

func (s *Server) proxyMihomoRestart(w http.ResponseWriter, r *http.Request) {
	svc, err := s.ensureMihomoService()
	if err != nil {
		writeStoreErrMsg(w, err, "Mihomo 服务不可用")
		return
	}
	if err := svc.Restart(r.Context()); err != nil {
		writeErr(w, http.StatusBadGateway, "重启 Mihomo 失败: "+err.Error())
		return
	}
	cfg := s.m.MihomoConfig()
	cfg.Enabled = true
	if err := s.m.SaveMihomoConfig(cfg); err != nil {
		writeStoreErr(w, err)
		return
	}
	s.refreshEgressAndAgents()
	writeJSON(w, http.StatusOK, s.buildProxyStatus(r.Context()))
}

// ---------- POST /api/proxy/mihomo/install ----------

func (s *Server) proxyMihomoInstall(w http.ResponseWriter, r *http.Request) {
	svc, err := s.ensureMihomoService()
	if err != nil {
		writeStoreErrMsg(w, err, "Mihomo 服务不可用")
		return
	}
	var req struct {
		DownloadURL string `json:"download_url"`
		ProxyURL    string `json:"proxy_url"`
	}
	if err := decodeLimited(w, r, &req, 64<<10); err != nil && !errors.Is(err, io.EOF) {
		writeErr(w, http.StatusBadRequest, err.Error())
		return
	}
	proxyURL := strings.TrimSpace(req.ProxyURL)
	if err := traffic.ValidateProxySetting(proxyURL); err != nil {
		writeErr(w, http.StatusBadRequest, err.Error())
		return
	}
	if traffic.IsDirectSentinel(proxyURL) {
		proxyURL = ""
	} else if proxyURL == "" {
		proxyURL, _ = s.m.EffectiveSelfUpdateProxy()
	}

	installCtx, cancel := context.WithTimeout(r.Context(), 5*time.Minute)
	defer cancel()
	res, err := mihomo.InstallBinary(installCtx, mihomo.InstallOptions{
		BaseDir:     svc.BaseDir(),
		DownloadURL: strings.TrimSpace(req.DownloadURL),
		ProxyURL:    proxyURL,
	})
	if err != nil {
		writeErr(w, http.StatusBadGateway, "安装 Mihomo 内核失败: "+err.Error())
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"ok":          true,
		"path":        res.BinaryPath,
		"version":     res.Version,
		"asset":       res.AssetName,
		"release_tag": res.ReleaseTag,
		"bytes":       res.Bytes,
	})
}

// ---------- GET /api/proxy/mihomo/proxies ----------

func (s *Server) proxyMihomoListProxies(w http.ResponseWriter, r *http.Request) {
	svc, err := s.ensureMihomoService()
	if err != nil {
		writeStoreErrMsg(w, err, "Mihomo 服务不可用")
		return
	}
	if !svc.Running() {
		writeJSON(w, http.StatusOK, &mihomo.ProxiesResponse{
			Proxies: map[string]mihomo.ProxyItem{},
			Groups:  []mihomo.ProxyItem{},
			Nodes:   []mihomo.ProxyItem{},
		})
		return
	}
	resp, err := svc.Client().ListProxies(r.Context())
	if err != nil {
		writeErr(w, http.StatusBadGateway, "查询节点列表失败: "+err.Error())
		return
	}
	writeJSON(w, http.StatusOK, resp)
}

// ---------- PUT /api/proxy/mihomo/proxies/select ----------

func (s *Server) proxyMihomoSelectProxy(w http.ResponseWriter, r *http.Request) {
	svc, err := s.ensureMihomoService()
	if err != nil {
		writeStoreErrMsg(w, err, "Mihomo 服务不可用")
		return
	}
	var req struct {
		Group string `json:"group"`
		Node  string `json:"node"`
	}
	if err := decodeLimited(w, r, &req, 64<<10); err != nil {
		writeErr(w, http.StatusBadRequest, err.Error())
		return
	}
	req.Group = strings.TrimSpace(req.Group)
	req.Node = strings.TrimSpace(req.Node)
	if req.Group == "" || req.Node == "" {
		writeErr(w, http.StatusBadRequest, "group 与 node 不能为空")
		return
	}
	if !svc.Running() {
		writeErr(w, http.StatusConflict, "Mihomo 内核未运行")
		return
	}
	if err := svc.Client().SelectProxy(r.Context(), req.Group, req.Node); err != nil {
		writeErr(w, http.StatusBadGateway, "切换节点失败: "+err.Error())
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true})
}

// ---------- POST /api/proxy/mihomo/proxies/delay ----------

func (s *Server) proxyMihomoTestDelay(w http.ResponseWriter, r *http.Request) {
	svc, err := s.ensureMihomoService()
	if err != nil {
		writeStoreErrMsg(w, err, "Mihomo 服务不可用")
		return
	}
	var req struct {
		Name      string `json:"name"`
		Group     string `json:"group"`
		URL       string `json:"url"`
		TimeoutMs int    `json:"timeout_ms"`
	}
	if err := decodeLimited(w, r, &req, 64<<10); err != nil {
		writeErr(w, http.StatusBadRequest, err.Error())
		return
	}
	req.Name = strings.TrimSpace(req.Name)
	req.Group = strings.TrimSpace(req.Group)
	if req.Name == "" && req.Group == "" {
		writeErr(w, http.StatusBadRequest, "name 或 group 至少提供一个")
		return
	}
	if !svc.Running() {
		writeErr(w, http.StatusConflict, "Mihomo 内核未运行")
		return
	}
	testURL := strings.TrimSpace(req.URL)
	if testURL == "" {
		testURL = s.m.MihomoConfig().TestURL
	}
	timeoutMs := req.TimeoutMs
	if timeoutMs <= 0 {
		timeoutMs = 5000
	}
	if timeoutMs > 30000 {
		timeoutMs = 30000
	}

	client := svc.Client()
	if req.Name != "" {
		delay, derr := client.TestDelay(r.Context(), req.Name, testURL, timeoutMs)
		if derr != nil {
			writeJSON(w, http.StatusOK, map[string]any{
				"name":     req.Name,
				"delay_ms": 0,
				"error":    derr.Error(),
			})
			return
		}
		writeJSON(w, http.StatusOK, map[string]any{
			"name":     req.Name,
			"delay_ms": delay,
		})
		return
	}

	// Batch delay test for every member of req.Group with bounded concurrency.
	proxies, err := client.ListProxies(r.Context())
	if err != nil {
		writeErr(w, http.StatusBadGateway, "查询策略组失败: "+err.Error())
		return
	}
	groupItem, ok := proxies.Proxies[req.Group]
	if !ok {
		writeErr(w, http.StatusNotFound, "策略组不存在: "+req.Group)
		return
	}

	delays := make(map[string]int, len(groupItem.All))
	var mu sync.Mutex
	var wg sync.WaitGroup
	sem := make(chan struct{}, 8)
	for _, member := range groupItem.All {
		name := strings.TrimSpace(member)
		if name == "" {
			continue
		}
		upper := strings.ToUpper(name)
		if upper == "DIRECT" || upper == "REJECT" || upper == "REJECT-DROP" || upper == "PASS" {
			continue
		}
		wg.Add(1)
		sem <- struct{}{}
		go func(nodeName string) {
			defer wg.Done()
			defer func() { <-sem }()
			d, derr := client.TestDelay(r.Context(), nodeName, testURL, timeoutMs)
			if derr != nil {
				d = 0
			}
			mu.Lock()
			delays[nodeName] = d
			mu.Unlock()
		}(name)
	}
	wg.Wait()

	writeJSON(w, http.StatusOK, map[string]any{
		"group":  req.Group,
		"delays": delays,
	})
}

// ---------- PUT /api/proxy/mihomo/mode ----------

func (s *Server) proxyMihomoSetMode(w http.ResponseWriter, r *http.Request) {
	if s.m == nil {
		writeErr(w, http.StatusServiceUnavailable, "manager unavailable")
		return
	}
	var req struct {
		Mode string `json:"mode"`
	}
	if err := decodeLimited(w, r, &req, 16<<10); err != nil {
		writeErr(w, http.StatusBadRequest, err.Error())
		return
	}
	mode := strings.ToLower(strings.TrimSpace(req.Mode))
	switch mode {
	case mihomo.ModeRule, mihomo.ModeGlobal, mihomo.ModeDirect:
	default:
		writeErr(w, http.StatusBadRequest, "mode 仅支持 rule / global / direct")
		return
	}

	cfg := s.m.MihomoConfig()
	cfg.Mode = mode
	if err := s.m.SaveMihomoConfig(cfg); err != nil {
		writeStoreErr(w, err)
		return
	}
	if svc := s.m.MihomoService(); svc != nil && svc.Running() {
		if err := svc.Client().SetMode(r.Context(), mode); err != nil {
			writeErr(w, http.StatusBadGateway, "切换运行模式失败: "+err.Error())
			return
		}
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"ok":   true,
		"mode": mode,
	})
}

// ---------- GET / DELETE /api/proxy/mihomo/connections ----------

func (s *Server) proxyMihomoListConnections(w http.ResponseWriter, r *http.Request) {
	svc, err := s.ensureMihomoService()
	if err != nil {
		writeStoreErrMsg(w, err, "Mihomo 服务不可用")
		return
	}
	if !svc.Running() {
		writeJSON(w, http.StatusOK, &mihomo.ConnectionsResponse{
			Connections: []mihomo.ConnectionItem{},
		})
		return
	}
	resp, err := svc.Client().ListConnections(r.Context())
	if err != nil {
		writeErr(w, http.StatusBadGateway, "查询实时连接失败: "+err.Error())
		return
	}
	writeJSON(w, http.StatusOK, resp)
}

func (s *Server) proxyMihomoCloseConnections(w http.ResponseWriter, r *http.Request) {
	svc, err := s.ensureMihomoService()
	if err != nil {
		writeStoreErrMsg(w, err, "Mihomo 服务不可用")
		return
	}
	if !svc.Running() {
		writeJSON(w, http.StatusOK, map[string]any{"ok": true})
		return
	}
	id := strings.TrimSpace(r.URL.Query().Get("id"))
	if id != "" {
		if err := svc.Client().CloseConnection(r.Context(), id); err != nil {
			writeErr(w, http.StatusBadGateway, "关闭连接失败: "+err.Error())
			return
		}
	} else {
		if err := svc.Client().CloseAllConnections(r.Context()); err != nil {
			writeErr(w, http.StatusBadGateway, "断开全部连接失败: "+err.Error())
			return
		}
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true})
}

// ---------- GET /api/proxy/mihomo/logs ----------

func (s *Server) proxyMihomoLogs(w http.ResponseWriter, r *http.Request) {
	svc, err := s.ensureMihomoService()
	if err != nil {
		writeStoreErrMsg(w, err, "Mihomo 服务不可用")
		return
	}
	limit := atoiDefault(r.URL.Query().Get("limit"), defaultProxyLogLimit)
	if limit <= 0 {
		limit = defaultProxyLogLimit
	}
	if limit > maxProxyLogLimit {
		limit = maxProxyLogLimit
	}
	entries := svc.RecentLogs(limit)
	out := make([]proxyLogItem, 0, len(entries))
	for _, e := range entries {
		out = append(out, proxyLogItem{
			Time:    e.Time.UTC().Format(time.RFC3339),
			Level:   inferMihomoLogLevel(e.Stream, e.Message),
			Stream:  e.Stream,
			Message: e.Message,
		})
	}
	writeJSON(w, http.StatusOK, map[string]any{"logs": out})
}

func inferMihomoLogLevel(stream, msg string) string {
	lower := strings.ToLower(msg)
	switch {
	case strings.Contains(lower, "level=error") || strings.Contains(lower, "level=fatal") || strings.Contains(lower, "[err"):
		return "error"
	case strings.Contains(lower, "level=warning") || strings.Contains(lower, "level=warn") || strings.Contains(lower, "[warn"):
		return "warning"
	case strings.Contains(lower, "level=debug"):
		return "debug"
	case strings.Contains(lower, "level=info"):
		return "info"
	case stream == "stderr":
		return "error"
	default:
		return "info"
	}
}
