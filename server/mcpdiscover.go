package server

import (
	"context"
	"fmt"
	"log"
	"strings"
	"time"

	"github.com/Autumn-27/artex/db"
	"github.com/Autumn-27/artex/mcphttp"
	"github.com/Autumn-27/norma/mcp"
	actool "github.com/Autumn-27/norma/tool"
)

// mcpClient is the shared surface of a connected MCP server (stdio, Streamable HTTP,
// or legacy SSE),
// so tools/list and cleanup are handled uniformly regardless of transport.
type mcpClient interface {
	Tools(context.Context) ([]actool.CoreTool, error)
	Close() error
}

// connectMCP dials one MCP server per its transport. Callers must Close the client.
func connectMCP(ctx context.Context, m *db.MCPServer) (mcpClient, error) {
	return connectMCPWithManager(ctx, nil, m)
}

// connectMCPWithManager dials one MCP server with unified egress/proxy wiring:
//   - Remote http/sse MCPs use EffectiveRemoteMCPProxy + NoProxy + DisableEnvProxy=true
//     so local 127.0.0.1 MCPs are never hijacked by stray host OS HTTP_PROXY while
//     remote MCPs opt into Mihomo cleanly.
//   - Non-browser stdio MCPs inherit worker proxy env vars (HTTP_PROXY/HTTPS_PROXY/
//     ALL_PROXY/NO_PROXY) only for keys not already defined in the MCP row's env map.
func connectMCPWithManager(ctx context.Context, mgr *Manager, m *db.MCPServer) (mcpClient, error) {
	switch m.Transport {
	case "stdio":
		if m.Command == "" {
			return nil, fmt.Errorf("stdio 传输缺少命令")
		}
		env := injectStdioMCPProxyEnv(mgr, m.Name, jsonStrMap(m.Env))
		return mcp.NewStdioClient(ctx, m.Name, m.Command, env, jsonStrSlice(m.Args)...)
	case "http":
		if m.URL == "" {
			return nil, fmt.Errorf("http 传输缺少 URL")
		}
		// env map doubles as HTTP headers (e.g. Authorization).
		return mcphttp.NewWithConfig(ctx, mcpHTTPConfigFor(mgr, m))
	case "sse":
		if m.URL == "" {
			return nil, fmt.Errorf("sse 传输缺少 URL")
		}
		return mcphttp.NewSSEWithConfig(ctx, mcpHTTPConfigFor(mgr, m))
	default:
		return nil, fmt.Errorf("未知传输方式 %q", m.Transport)
	}
}

func mcpHTTPConfigFor(mgr *Manager, m *db.MCPServer) mcphttp.Config {
	proxyURL, noProxy := "", ""
	if mgr != nil {
		proxyURL, _ = mgr.EffectiveRemoteMCPProxy()
		noProxy = mgr.NoProxy()
	}
	return mcphttp.Config{
		Server:          m.Name,
		URL:             m.URL,
		Headers:         jsonStrMap(m.Env),
		Insecure:        m.Insecure,
		Proxy:           proxyURL,
		NoProxy:         noProxy,
		DisableEnvProxy: true,
	}
}

// injectStdioMCPProxyEnv injects worker proxy env vars into non-browser stdio
// MCP servers when egressMode is "mihomo" (with ProxyWorkers) or "manual", only
// for env keys not already defined in base (case-insensitive check).
func injectStdioMCPProxyEnv(mgr *Manager, serverName string, base map[string]string) map[string]string {
	if mgr == nil || serverName == browserMCPName {
		return base
	}
	mode := mgr.EgressMode()
	if mode != EgressModeMihomo && mode != EgressModeManual {
		return base
	}
	egress := mgr.EgressProxy()
	if egress == "" {
		return base
	}
	out := make(map[string]string, len(base)+4)
	existingUpper := make(map[string]struct{}, len(base))
	for k, v := range base {
		out[k] = v
		existingUpper[strings.ToUpper(strings.TrimSpace(k))] = struct{}{}
	}
	setIfMissing := func(key, val string) {
		if val == "" {
			return
		}
		if _, exists := existingUpper[strings.ToUpper(key)]; exists {
			return
		}
		out[key] = val
	}
	for _, k := range []string{"HTTP_PROXY", "HTTPS_PROXY", "ALL_PROXY"} {
		setIfMissing(k, egress)
	}
	setIfMissing("NO_PROXY", mgr.NoProxy())
	return out
}

// discoverAndCacheMCP connects to one MCP, lists its tools, and persists the tool
// names to mcp_tools_cache so the UI shows them without a live connection.
func (s *Server) discoverAndCacheMCP(ctx context.Context, m *db.MCPServer) error {
	cl, err := connectMCPWithManager(ctx, s.m, m)
	if err != nil {
		return err
	}
	return s.cacheDiscoveredMCPTools(ctx, cl, m)
}

// cacheDiscoveredMCPTools is the connect-independent half of discovery, split out so
// the cleanup and persistence contract below is testable without a live MCP server.
//
// The return is NAMED on purpose: the deferred Close error can only reach the caller
// through a named result. With an unnamed one the assignment was silently discarded
// and Close failures stayed invisible — exactly the bug being fixed.
func (s *Server) cacheDiscoveredMCPTools(ctx context.Context, cl mcpClient, m *db.MCPServer) (err error) {
	// Close terminates the stdio child (npx) and reaps its pipes. Its error must be
	// reported rather than dropped: a child that refuses to exit leaves a process and
	// its pipes behind, and repeated discovery/restart accumulates them. A more
	// useful earlier error is never masked (only set when err is still nil).
	defer func() {
		if cerr := cl.Close(); cerr != nil && err == nil {
			err = fmt.Errorf("关闭 MCP 连接失败: %w", cerr)
		}
	}()
	ts, err := cl.Tools(ctx)
	if err != nil {
		return err
	}
	tools := make([]db.MCPTool, 0, len(ts))
	for _, t := range ts {
		tools = append(tools, db.MCPTool{Name: t.Name(), Description: t.Description()})
	}
	// ctx-scoped: the caller's 45s/90s deadline must be able to cancel this write.
	// The previous non-ctx form could not, so a stuck connection or an exhausted
	// pool held the discovery goroutine (and startup) until the driver gave up.
	if err := s.m.pg.SaveMCPToolsContext(ctx, m.ID, tools); err != nil {
		return err
	}
	log.Printf("[mcp] %s 发现 %d 个工具并已缓存", m.Name, len(tools))
	return nil
}

// discoverEmptyMCPsOnStartup fills the tool cache for any enabled MCP that has none
// yet (notably the seeded browser MCP on first run). Runs sequentially in one
// goroutine so we never spawn many stdio servers (npx) at once, and never blocks
// startup. Best-effort: a failure leaves the cache empty to retry next start.
func (s *Server) discoverEmptyMCPsOnStartup() {
	servers, err := s.m.pg.ListMCP()
	if err != nil {
		log.Printf("[mcp] 启动自动发现: 读取列表失败: %v", err)
		return
	}
	for _, m := range servers {
		if !m.Enabled || len(m.Tools) > 0 {
			continue
		}
		// Shutdown must stop the pass promptly: without this the loop kept creating
		// (already-cancelled) child contexts and calling connectMCP for every
		// remaining server, spawning stdio children (npx) during shutdown.
		if err := s.ctx.Err(); err != nil {
			log.Printf("[mcp] 启动自动发现已中止: %v", err)
			return
		}
		ctx, cancel := context.WithTimeout(s.ctx, 90*time.Second)
		if err := s.discoverAndCacheMCP(ctx, m); err != nil {
			log.Printf("[mcp] 启动自动发现 %s 失败: %v", m.Name, err)
		}
		cancel()
	}
}
