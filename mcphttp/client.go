// Package mcphttp contains remote Streamable HTTP and legacy SSE MCP clients.
//
// The core mcp package only speaks stdio; this adapts an HTTP/JSON-RPC MCP server
// to the same tool.CoreTool shape (mcp__server__tool) WITHOUT touching the SDK.
// It implements the MCP "Streamable HTTP" transport: JSON-RPC over HTTP POST, with
// the server free to answer either as application/json or a text/event-stream (SSE)
// carrying the response. Custom headers (e.g. Authorization) come from the MCP
// row's env map, so a bearer token is configured as {"Authorization":"Bearer …"}.
package mcphttp

import (
	"bufio"
	"bytes"
	"context"
	"crypto/tls"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/Autumn-27/artex/panicsafe"
	"github.com/Autumn-27/artex/traffic"
	"github.com/Autumn-27/norma/llm"
	"github.com/Autumn-27/norma/mcp"
	"github.com/Autumn-27/norma/permission"
	"github.com/Autumn-27/norma/safedial"
	actool "github.com/Autumn-27/norma/tool"
)

const protocolVersion = "2025-06-18"
const legacySSEProtocolVersion = "2024-11-05"

// sseHandshakeTimeout bounds ONLY the "data: <endpoint>" announcement phase of the
// legacy SSE transport. The stream context is deliberately derived from
// context.Background() (the stream must outlive the caller's ctx — see NewSSE), so
// without this bound a server that accepts the GET and then never sends the
// endpoint event left readSSEEndpoint blocked in ReadString forever: the caller
// could neither cancel nor observe it, hanging MCP discovery/sync for good.
// The timer is stopped as soon as the endpoint arrives; the long-lived stream
// itself is intentionally NOT subject to it.
const sseHandshakeTimeout = 30 * time.Second

const (
	maxSSELineBytes  = 16 << 20
	maxSSEEventBytes = 16 << 20
)

var closeDeleteLimit = 5 * time.Second

var errSSEFrameTooLarge = errors.New("mcp sse frame exceeds size limit")

// ToolName mirrors mcp.ToolName so remote tools share the mcp__server__tool scheme.
func ToolName(server, name string) string { return "mcp__" + server + "__" + name }

type rpcRequest struct {
	JSONRPC string `json:"jsonrpc"`
	ID      int    `json:"id,omitempty"`
	Method  string `json:"method"`
	Params  any    `json:"params,omitempty"`
}

type rpcResponse struct {
	JSONRPC string          `json:"jsonrpc"`
	ID      int             `json:"id"`
	Result  json.RawMessage `json:"result"`
	Error   *rpcError       `json:"error"`
}

type rpcError struct {
	Code    int    `json:"code"`
	Message string `json:"message"`
}

func (e *rpcError) Error() string { return fmt.Sprintf("mcp rpc error %d: %s", e.Code, e.Message) }

// Client is a connection to one remote MCP server. New uses Streamable HTTP;
// NewSSE uses the legacy GET /sse + POST /message transport.
type Client struct {
	server  string
	url     string
	headers map[string]string
	http    *http.Client

	mu        sync.Mutex
	nextID    int
	sessionID string

	// legacySSE is the pre-2025 MCP SSE transport used by servers such as GSL5.
	legacySSE  bool
	messageURL string
	// messageHeaders are the headers sent on POST /message. Normally the same as
	// headers, but sensitive ones (Authorization, Cookie, …) are dropped when the
	// server-announced endpoint is not same-origin with the SSE URL.
	messageHeaders map[string]string
	streamBody     io.ReadCloser
	streamCancel   context.CancelFunc
	streamDone     chan struct{}
	legacySem      chan struct{}
	pendingMu      sync.Mutex
	pending        map[int]chan *rpcResponse
	// streamErrMu/streamErr remember why the legacy SSE reader stopped. The reader
	// terminates exactly once, but every later roundTrip must still be able to see
	// that reason: a one-shot channel would be drained by the first waiter and leave
	// all following calls waiting on a stream nobody reads.
	streamErrMu sync.Mutex
	streamErr   error
	protocol    string
}

func normalizeHeaders(headers map[string]string) (map[string]string, error) {
	out := make(map[string]string, len(headers))
	for key, value := range headers {
		clean := strings.TrimSpace(key)
		if clean == "" || strings.ContainsAny(clean, "\r\n") {
			return nil, fmt.Errorf("invalid HTTP header name %q", key)
		}
		out[clean] = value
	}
	return out, nil
}

// Config configures a remote MCP client connection (Streamable HTTP or legacy SSE).
type Config struct {
	Server   string
	URL      string
	Headers  map[string]string
	Insecure bool
	// Proxy routes MCP HTTP/SSE requests through this proxy URL
	// (http/https/socks5/socks5h). Empty or "direct" = direct (subject to
	// DisableEnvProxy).
	Proxy string
	// NoProxy carries optional extra NO_PROXY entries honored alongside mandatory
	// loopback exclusions (127.0.0.1, localhost, ::1) when Proxy is active.
	NoProxy string
	// DisableEnvProxy, when true and Proxy is empty (or "direct"), sets
	// Transport.Proxy = nil so stray host OS HTTP_PROXY/HTTPS_PROXY variables
	// cannot hijack local (e.g. 127.0.0.1) or direct remote MCP servers.
	DisableEnvProxy bool
}

// New connects to a remote MCP endpoint and performs the initialize handshake.
// headers are sent on every request (Authorization, custom API keys, …).
// When insecure is true, TLS certificate verification is skipped so servers that
// present a self-signed certificate can still be reached (issue #108).
func New(ctx context.Context, server, url string, headers map[string]string, insecure bool) (*Client, error) {
	return NewWithConfig(ctx, Config{
		Server:   server,
		URL:      url,
		Headers:  headers,
		Insecure: insecure,
	})
}

// NewWithConfig connects to a remote Streamable HTTP MCP endpoint with optional
// proxy / NO_PROXY / DisableEnvProxy configuration.
func NewWithConfig(ctx context.Context, cfg Config) (*Client, error) {
	cleanHeaders, err := normalizeHeaders(cfg.Headers)
	if err != nil {
		return nil, err
	}
	tr, err := buildMCPTransport(cfg, 120*time.Second)
	if err != nil {
		return nil, err
	}
	// audit: http.Client.Timeout covers the WHOLE request including reading the
	// body, so a Streamable HTTP tools/call that answers as text/event-stream and
	// runs longer than this was killed mid-stream even though the server was
	// healthy. The bound is moved onto the phases that must not hang — dial, TLS
	// and response headers — leaving the body free to stream for as long as the
	// caller's context allows.
	hc := &http.Client{
		Transport:     tr,
		CheckRedirect: checkRedirect,
	}
	c := &Client{
		server:   cfg.Server,
		url:      cfg.URL,
		headers:  cleanHeaders,
		http:     hc,
		protocol: protocolVersion,
	}
	if err := c.initialize(ctx); err != nil {
		closeClientIdle(hc)
		return nil, err
	}
	return c, nil
}

// buildMCPTransport constructs a safedial-guarded *http.Transport for Streamable
// HTTP and legacy SSE MCP clients. Proxy is configured BEFORE GuardTransport so
// GuardRequests wraps the proxy selector without losing target-level checks.
func buildMCPTransport(cfg Config, responseHeaderTimeout time.Duration) (*http.Transport, error) {
	tr := http.DefaultTransport.(*http.Transport).Clone()
	proxyRaw := strings.TrimSpace(cfg.Proxy)
	switch {
	case traffic.IsDirectSentinel(proxyRaw):
		tr.Proxy = nil
	case proxyRaw == "":
		if cfg.DisableEnvProxy {
			tr.Proxy = nil
		}
	default:
		pfn, err := traffic.ProxyFunc(proxyRaw, cfg.NoProxy)
		if err != nil {
			return nil, fmt.Errorf("mcphttp: %w", err)
		}
		tr.Proxy = pfn
	}
	tr = safedial.GuardTransport(tr, safedial.Posture())
	if responseHeaderTimeout > 0 {
		tr.ResponseHeaderTimeout = responseHeaderTimeout
	}
	tr.IdleConnTimeout = 90 * time.Second
	if cfg.Insecure {
		tr.TLSClientConfig = &tls.Config{InsecureSkipVerify: true}
	}
	return tr, nil
}

// streamableTransport builds the transport for the Streamable HTTP client. Both
// timeouts are required: without ResponseHeaderTimeout a peer that accepts the
// socket and never answers is unbounded, and without IdleConnTimeout the pooled
// connections of a closed client are never reaped.
//
// F196/R155: the clone reached the network with no egress guard — R155 measured a
// local listener accepting POST /mcp. safedial now guards the dial. ModeSensitive
// (loopback allowed) is deliberate: an HTTP MCP server legitimately runs locally —
// the live deployment's own MCP row is http://127.0.0.1:18788/mcp. The stdio
// transport spawns a subprocess and never dials at all; this guard covers the HTTP
// transports, which is where a URL is attacker-influenced.
func streamableTransport(insecure bool) *http.Transport {
	tr, _ := buildMCPTransport(Config{Insecure: insecure}, 120*time.Second)
	return tr
}

// NewSSE connects to the legacy MCP SSE transport: a long-lived GET /sse
// announces a per-session POST /message endpoint, while JSON-RPC responses are
// delivered asynchronously as SSE message events.
func NewSSE(ctx context.Context, server, sseURL string, headers map[string]string, insecure bool) (*Client, error) {
	return NewSSEWithConfig(ctx, Config{
		Server:   server,
		URL:      sseURL,
		Headers:  headers,
		Insecure: insecure,
	})
}

// NewSSEWithConfig connects to the legacy MCP SSE transport with optional
// proxy / NO_PROXY / DisableEnvProxy configuration.
func NewSSEWithConfig(ctx context.Context, cfg Config) (*Client, error) {
	server, sseURL := cfg.Server, cfg.URL
	cleanHeaders, err := normalizeHeaders(cfg.Headers)
	if err != nil {
		return nil, err
	}
	// The transport is built explicitly (rather than left nil so net/http uses
	// DefaultTransport) for two transport-recycling reasons:
	//   - IdleConnTimeout: the SSE GET is long-lived, but the POST /message calls
	//     are short and pooled. A zero-value Transport never evicts idle
	//     connections, so every closed session would strand its POST connection.
	//   - CloseIdleConnections needs a concrete transport to call. A nil
	//     c.http.Transport falls back to DefaultTransport, which is shared with
	//     the whole process and must never be drained from here.
	tr, err := buildMCPTransport(cfg, 0)
	if err != nil {
		return nil, err
	}
	ok := false
	defer func() {
		if !ok {
			tr.CloseIdleConnections()
		}
	}()
	hc := &http.Client{
		Transport:     tr, // no Timeout: the SSE stream is intentionally long-lived.
		CheckRedirect: checkRedirect,
	}
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	streamCtx, cancel := context.WithCancel(context.Background())
	// Bound the ENTIRE handshake phase (TCP/TLS/response headers + endpoint event +
	// initialize) with both sseHandshakeTimeout and caller ctx cancellation so a
	// stalled peer cannot hang NewSSE indefinitely before headers arrive.
	var timedOut atomic.Bool
	handshake := time.AfterFunc(sseHandshakeTimeout, func() {
		timedOut.Store(true)
		cancel()
	})
	stopCtx := context.AfterFunc(ctx, cancel)
	var stopOnce sync.Once
	var handshakeTimedOut bool
	var ctxCancelled bool
	stopHandshake := func() {
		stopOnce.Do(func() {
			if !handshake.Stop() {
				handshakeTimedOut = true
			}
			if !stopCtx() {
				ctxCancelled = true
			}
		})
	}
	req, err := http.NewRequestWithContext(streamCtx, http.MethodGet, sseURL, nil)
	if err != nil {
		stopHandshake()
		cancel()
		return nil, err
	}
	req.Header.Set("Accept", "text/event-stream")
	for k, v := range cleanHeaders {
		req.Header.Set(k, v)
	}
	resp, err := hc.Do(req)
	if err != nil {
		stopHandshake()
		cancel()
		if ctxErr := ctx.Err(); ctxErr != nil {
			return nil, ctxErr
		}
		if timedOut.Load() {
			return nil, fmt.Errorf("mcp sse handshake timeout: %w", context.DeadlineExceeded)
		}
		return nil, err
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		defer resp.Body.Close()
		stopHandshake()
		cancel()
		return nil, fmt.Errorf("mcp sse http %d: %s", resp.StatusCode, readSnippet(resp.Body))
	}
	reader := bufio.NewReader(resp.Body)
	endpoint, err := readSSEEndpoint(reader, sseURL)
	if err != nil {
		stopHandshake()
		resp.Body.Close()
		cancel()
		if ctxErr := ctx.Err(); ctxErr != nil {
			return nil, ctxErr
		}
		if timedOut.Load() {
			return nil, fmt.Errorf("mcp sse handshake timeout: %w", context.DeadlineExceeded)
		}
		return nil, err
	}
	// audit: the endpoint is attacker-controlled (any data: line on the stream).
	// Posting to it with the configured headers would hand Authorization/Cookie to
	// whatever host it names, so the scheme is validated and credentials are dropped
	// when the endpoint is not same-origin with the SSE URL.
	messageHeaders, err := endpointHeaders(sseURL, endpoint, cleanHeaders)
	if err != nil {
		stopHandshake()
		resp.Body.Close()
		cancel()
		return nil, err
	}
	c := &Client{
		server:         server,
		url:            sseURL,
		headers:        cleanHeaders,
		http:           hc,
		legacySSE:      true,
		messageURL:     endpoint,
		messageHeaders: messageHeaders,
		streamBody:     resp.Body,
		streamCancel:   cancel,
		streamDone:     make(chan struct{}),
		legacySem:      make(chan struct{}, 1),
		pending:        make(map[int]chan *rpcResponse),
		protocol:       legacySSEProtocolVersion,
	}
	go func() {
		// R218 + B-46: started with a bare `go`, so no caller's defer can reach a
		// panic raised in this reader. Defer order is LIFO: register
		// `defer close(c.streamDone)` FIRST so it runs LAST — strictly after
		// RecoverThen has called recordStreamErr. That establishes happens-before
		// so waiters woken by <-c.streamDone always observe the recorded panic err.
		defer close(c.streamDone)
		defer panicsafe.RecoverThen("mcphttp-sse", func(r any) {
			c.recordStreamErr(fmt.Errorf("sse reader panicked: %v", r))
		})
		c.readLegacySSE(reader)
	}()
	if err := c.initialize(ctx); err != nil {
		stopHandshake()
		_ = c.Close()
		return nil, err
	}
	stopHandshake()
	if ctxCancelled || ctx.Err() != nil {
		_ = c.Close()
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		return nil, context.Canceled
	}
	if handshakeTimedOut || timedOut.Load() {
		_ = c.Close()
		return nil, fmt.Errorf("mcp sse handshake timeout: %w", context.DeadlineExceeded)
	}
	ok = true
	return c, nil
}

func sameOrigin(a, b *url.URL) bool {
	if a == nil || b == nil {
		return false
	}
	return strings.EqualFold(a.Scheme, b.Scheme) && strings.EqualFold(a.Host, b.Host)
}

// checkRedirect enforces Go's 10-redirect limit and strips credential headers
// whenever any redirect hop changes scheme or host from the initial origin.
func checkRedirect(req *http.Request, via []*http.Request) error {
	if len(via) >= 10 {
		return errors.New("stopped after 10 redirects")
	}
	if len(via) == 0 {
		return nil
	}
	orig := via[0].URL
	originChanged := !sameOrigin(orig, req.URL)
	if !originChanged {
		for _, prev := range via[1:] {
			if !sameOrigin(orig, prev.URL) {
				originChanged = true
				break
			}
		}
	}
	if originChanged {
		for k := range req.Header {
			if sensitiveHeader(k) {
				req.Header.Del(k)
			}
		}
	}
	return nil
}

func closeClientIdle(hc *http.Client) {
	if hc == nil {
		return
	}
	if tr, ok := hc.Transport.(*http.Transport); ok && tr != nil {
		tr.CloseIdleConnections()
	}
}

func readBoundedLine(r *bufio.Reader, maxBytes int) (string, error) {
	var buf []byte
	for {
		frag, err := r.ReadSlice('\n')
		if len(buf)+len(frag) > maxBytes {
			return "", errSSEFrameTooLarge
		}
		if err == nil {
			if len(buf) == 0 {
				return string(frag), nil
			}
			buf = append(buf, frag...)
			return string(buf), nil
		}
		if errors.Is(err, bufio.ErrBufferFull) {
			buf = append(buf, frag...)
			continue
		}
		if len(buf) > 0 || len(frag) > 0 {
			buf = append(buf, frag...)
			return string(buf), err
		}
		return "", err
	}
}

func readSSEEndpoint(r *bufio.Reader, base string) (string, error) {
	eventName := ""
	for {
		line, err := readBoundedLine(r, maxSSELineBytes)
		if err != nil {
			return "", fmt.Errorf("mcp sse endpoint: %w", err)
		}
		line = strings.TrimRight(line, "\r\n")
		if line == "" {
			eventName = ""
			continue
		}
		if strings.HasPrefix(line, ":") {
			continue
		}
		if strings.HasPrefix(line, "event:") {
			eventName = strings.TrimSpace(strings.TrimPrefix(line, "event:"))
			continue
		}
		if !strings.HasPrefix(line, "data:") {
			continue
		}
		if eventName != "" && eventName != "endpoint" {
			continue
		}
		candidate := strings.TrimSpace(strings.TrimPrefix(line, "data:"))
		if candidate == "" {
			continue
		}
		u, err := url.Parse(candidate)
		if err != nil {
			return "", fmt.Errorf("mcp sse endpoint URL: %w", err)
		}
		if !u.IsAbs() {
			b, err := url.Parse(base)
			if err != nil {
				return "", err
			}
			candidate = b.ResolveReference(u).String()
		}
		return candidate, nil
	}
}

// sensitiveHeader reports whether a header carries a credential that must never be
// sent to a host the operator did not configure.
func sensitiveHeader(name string) bool {
	n := strings.ToLower(strings.TrimSpace(name))
	switch n {
	case "authorization", "proxy-authorization", "cookie", "cookie2",
		"x-api-key", "api-key", "apikey", "x-auth-token", "x-access-token":
		return true
	}
	// Token-shaped custom headers (X-*-Token, *-Secret) are credentials too.
	return strings.HasSuffix(n, "-token") || strings.HasSuffix(n, "-secret") ||
		strings.HasSuffix(n, "-password") || strings.HasSuffix(n, "-api-key")
}

// endpointHeaders decides which configured headers may be sent to the POST endpoint
// announced over the SSE stream.
//
// audit: messageURL comes verbatim from a server-controlled `data:` line, so a
// malicious or hijacked MCP server could point it at an internal address or a
// third-party domain. Posting the configured Authorization/Cookie there leaked
// credentials and turned the client into an SSRF gadget. The scheme must be
// http/https (no file:/gopher:), and when the endpoint host differs from the SSE
// host the credential-bearing headers are dropped — the request still goes out
// (some servers legitimately announce a different host) but without secrets.
func endpointHeaders(sseURL, endpoint string, headers map[string]string) (map[string]string, error) {
	eu, err := url.Parse(endpoint)
	if err != nil {
		return nil, fmt.Errorf("mcp sse endpoint URL: %w", err)
	}
	switch strings.ToLower(eu.Scheme) {
	case "http", "https":
	default:
		return nil, fmt.Errorf("mcp sse endpoint: unsupported scheme %q", eu.Scheme)
	}
	su, err := url.Parse(sseURL)
	if err != nil {
		// The SSE URL was already fetched successfully, so this is unexpected; be
		// conservative and send no credentials rather than guessing an origin.
		return stripSensitiveHeaders(headers), nil
	}
	if strings.EqualFold(eu.Host, su.Host) && strings.EqualFold(eu.Scheme, su.Scheme) {
		return headers, nil
	}
	return stripSensitiveHeaders(headers), nil
}

func stripSensitiveHeaders(headers map[string]string) map[string]string {
	out := make(map[string]string, len(headers))
	for k, v := range headers {
		if sensitiveHeader(k) {
			continue
		}
		out[k] = v
	}
	return out
}

func (c *Client) readLegacySSE(r *bufio.Reader) {
	// SSE frames one event from one or more `data:` lines joined by newlines; the
	// spec permits a JSON-RPC payload to be split across them. Unmarshalling each
	// line separately (as this used to) turned any server that wrapped its JSON
	// into a parse failure, so those responses were silently dropped and the
	// caller waited out its whole timeout.
	var dataBuf strings.Builder
	flush := func() {
		if dataBuf.Len() == 0 {
			return
		}
		payload := dataBuf.String()
		dataBuf.Reset()
		var response rpcResponse
		if err := json.Unmarshal([]byte(payload), &response); err != nil || response.ID == 0 {
			return
		}
		c.pendingMu.Lock()
		ch := c.pending[response.ID]
		delete(c.pending, response.ID)
		c.pendingMu.Unlock()
		if ch != nil {
			ch <- &response
		}
	}
	for {
		line, err := readBoundedLine(r, maxSSELineBytes)
		if err != nil {
			if !errors.Is(err, context.Canceled) {
				c.recordStreamErr(err)
			}
			return
		}
		line = strings.TrimRight(line, "\r\n")
		if line == "" { // event boundary: dispatch the accumulated data lines
			flush()
			continue
		}
		if strings.HasPrefix(line, "data:") {
			chunk := strings.TrimPrefix(line[len("data:"):], " ")
			extra := len(chunk)
			if dataBuf.Len() > 0 {
				extra++
			}
			if dataBuf.Len()+extra > maxSSEEventBytes {
				c.recordStreamErr(errSSEFrameTooLarge)
				return
			}
			if dataBuf.Len() > 0 {
				dataBuf.WriteByte('\n')
			}
			dataBuf.WriteString(chunk)
		}
	}
}

// streamFailure returns the reason the legacy SSE stream died, if it has. The
// stored error is read under a mutex rather than through a channel so that every
// roundTrip observes it — not just whichever one happened to receive it first.
func (c *Client) streamFailure() error {
	c.streamErrMu.Lock()
	defer c.streamErrMu.Unlock()
	return c.streamErr
}

// recordStreamErr stores the terminal stream error exactly once.
func (c *Client) recordStreamErr(err error) {
	c.streamErrMu.Lock()
	if c.streamErr == nil {
		c.streamErr = err
	}
	c.streamErrMu.Unlock()
}

func (c *Client) initialize(ctx context.Context) error {
	version := c.protocol
	if version == "" {
		version = protocolVersion
	}
	if _, err := c.call(ctx, "initialize", map[string]any{
		"protocolVersion": version,
		"capabilities":    map[string]any{},
		"clientInfo":      map[string]any{"name": "artex", "version": "0.2"},
	}); err != nil {
		return err
	}
	return c.notify(ctx, "notifications/initialized", map[string]any{})
}

// Tools lists the server's tools and adapts them to CoreTools.
//
// audit: tools/list is paginated (the server returns nextCursor while more pages
// exist), but only the first page was read and nextCursor was never sent. Servers
// with many tools therefore exposed just the first page — the remaining tools
// were invisible to the model with no error anywhere. Follow the cursor to the
// end, with a hard page cap so a server that echoes the same cursor forever
// cannot spin this loop.
func (c *Client) Tools(ctx context.Context) ([]actool.CoreTool, error) {
	const maxPages = 100
	var out []actool.CoreTool
	cursor := ""
	for page := 0; page < maxPages; page++ {
		params := map[string]any{}
		if cursor != "" {
			params["cursor"] = cursor
		}
		raw, err := c.call(ctx, "tools/list", params)
		if err != nil {
			return nil, err
		}
		var res struct {
			Tools      []remoteTool `json:"tools"`
			NextCursor string       `json:"nextCursor"`
		}
		if err := json.Unmarshal(raw, &res); err != nil {
			return nil, err
		}
		for _, rt := range res.Tools {
			out = append(out, c.wrap(rt))
		}
		if res.NextCursor == "" || res.NextCursor == cursor {
			break
		}
		cursor = res.NextCursor
	}
	// Deterministic tool order across calls/restarts so remote MCP servers that
	// return unstable tools/list ordering never invalidate offset-0 KV caches.
	sort.SliceStable(out, func(i, j int) bool {
		return out[i].Name() < out[j].Name()
	})
	return out, nil
}

type remoteTool struct {
	Name        string         `json:"name"`
	Description string         `json:"description"`
	InputSchema map[string]any `json:"inputSchema"`
}

func (c *Client) wrap(rt remoteTool) actool.CoreTool {
	schema := rt.InputSchema
	if schema == nil {
		schema = map[string]any{"type": "object"}
	}
	full := ToolName(c.server, rt.Name)
	return actool.Build(actool.Spec{
		Name:        full,
		Description: rt.Description,
		Schema:      schema,
		Permissions: func(context.Context, json.RawMessage, permission.Context) permission.Decision {
			return permission.AskUser("call MCP tool " + full + "?")
		},
		Run: func(ctx context.Context, in json.RawMessage, tc *actool.ToolContext) (actool.Result, error) {
			var args any
			if len(in) > 0 {
				// audit: a decode failure used to be swallowed, leaving args nil
				// and still issuing tools/call. An illegal model call then looked
				// like a successful empty-argument call, hiding the upstream
				// schema error. Report it to the model instead of sending it.
				if err := json.Unmarshal(in, &args); err != nil {
					return actool.Errorf("Error: invalid tool arguments: " + err.Error()), nil
				}
			}
			raw, err := c.call(ctx, "tools/call", map[string]any{"name": rt.Name, "arguments": args})
			if err != nil {
				return actool.Errorf("Error: " + err.Error()), nil
			}
			var res struct {
				Content []mcp.Content `json:"content"`
				IsError bool          `json:"isError"`
			}
			if err := json.Unmarshal(raw, &res); err != nil {
				return actool.Errorf("Error: bad MCP response: " + err.Error()), nil
			}
			// R100: this decoder used to read only {type,text}, so an image block
			// was discarded without a trace — an image-only tool result came back
			// completely empty and the model concluded the tool had done nothing.
			// image/resource are now converted; text is unchanged.
			text, extra := mcp.DecodeContent(res.Content)
			// 与内置/自定义工具一致：超长输出走 Capture——按会话 MaxOutputChars（默认
			// 30000）截断，配了 ToolOutputDir 时全量溢写到磁盘只留 head + 指针，避免大
			// MCP 结果整段灌爆上下文。
			content := append([]llm.ContentBlock{llm.TextBlock(actool.Capture(tc, text))}, extra...)
			return actool.Result{Content: content, IsError: res.IsError}, nil
		},
	})
}

// Call invokes one tool and returns the concatenated text of its content blocks
// (ScopeSentry answers with a single JSON text block). Unlike the CoreTool wrapper
// from Tools(), this bypasses the agent permission (AskUser) layer — it is meant
// for backend batch jobs (e.g. asset sync) that call MCP tools programmatically.
func (c *Client) Call(ctx context.Context, tool string, args any) (string, error) {
	raw, err := c.call(ctx, "tools/call", map[string]any{"name": tool, "arguments": args})
	if err != nil {
		return "", err
	}
	var res struct {
		Content []mcp.Content `json:"content"`
		IsError bool          `json:"isError"`
	}
	if err := json.Unmarshal(raw, &res); err != nil {
		return "", fmt.Errorf("bad MCP response: %w", err)
	}
	// This path returns a string, so an image cannot be delivered as pixels; it
	// must still not vanish. Render the non-text blocks as placeholders (R100:
	// an image-only result used to come back as "" and looked like a no-op).
	text, extra := mcp.DecodeContent(res.Content)
	var out strings.Builder
	out.WriteString(text)
	for _, b := range extra {
		out.WriteString("\n")
		out.WriteString(mcp.Placeholder(b))
	}
	if res.IsError {
		return out.String(), fmt.Errorf("mcp tool %q error: %s", tool, out.String())
	}
	return out.String(), nil
}

// Close terminates the MCP session best-effort (DELETE with the session id, per the
// Streamable HTTP spec). Servers that don't track sessions simply ignore it.
func (c *Client) Close() error {
	defer closeClientIdle(c.http)
	if c.legacySSE {
		if c.streamCancel != nil {
			c.streamCancel()
		}
		if c.streamBody != nil {
			_ = c.streamBody.Close()
		}
		select {
		case <-c.streamDone:
		case <-time.After(time.Second):
		}
		return nil
	}
	c.mu.Lock()
	sid := c.sessionID
	c.mu.Unlock()
	if sid == "" {
		return nil
	}
	delCtx, delCancel := context.WithTimeout(context.Background(), closeDeleteLimit)
	defer delCancel()
	req, err := http.NewRequestWithContext(delCtx, http.MethodDelete, c.url, nil)
	if err != nil {
		return nil
	}
	req.Header.Set("Mcp-Session-Id", sid)
	for k, v := range c.headers {
		req.Header.Set(k, v)
	}
	if resp, err := c.http.Do(req); err == nil {
		_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 4096))
		resp.Body.Close()
	}
	return nil
}

// --- JSON-RPC over Streamable HTTP ---

func (c *Client) call(ctx context.Context, method string, params any) (json.RawMessage, error) {
	c.mu.Lock()
	c.nextID++
	id := c.nextID
	c.mu.Unlock()
	resp, err := c.roundTrip(ctx, rpcRequest{JSONRPC: "2.0", ID: id, Method: method, Params: params}, true)
	if err != nil {
		return nil, err
	}
	if resp == nil {
		return nil, fmt.Errorf("mcp: empty response for %s", method)
	}
	if resp.Error != nil {
		return nil, resp.Error
	}
	return resp.Result, nil
}

func (c *Client) notify(ctx context.Context, method string, params any) error {
	_, err := c.roundTrip(ctx, rpcRequest{JSONRPC: "2.0", Method: method, Params: params}, false)
	return err
}

// roundTrip POSTs one JSON-RPC frame. When expectResp is false (a notification) the
// server replies 202 Accepted with no body. Otherwise the reply is parsed from JSON
// or from an SSE stream, whichever the server chose.
func (c *Client) roundTrip(ctx context.Context, body rpcRequest, expectResp bool) (*rpcResponse, error) {
	if c.legacySSE {
		return c.legacyRoundTrip(ctx, body, expectResp)
	}
	data, err := json.Marshal(body)
	if err != nil {
		return nil, err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, c.url, bytes.NewReader(data))
	if err != nil {
		return nil, err
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json, text/event-stream")
	version := c.protocol
	if version == "" {
		version = protocolVersion
	}
	req.Header.Set("MCP-Protocol-Version", version)
	for k, v := range c.headers {
		req.Header.Set(k, v)
	}
	c.mu.Lock()
	sid := c.sessionID
	c.mu.Unlock()
	if sid != "" {
		req.Header.Set("Mcp-Session-Id", sid)
	}

	resp, err := c.http.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()

	// Capture the session id the server assigns on initialize.
	if sid == "" {
		if got := resp.Header.Get("Mcp-Session-Id"); got != "" {
			c.mu.Lock()
			c.sessionID = got
			c.mu.Unlock()
		}
	}

	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return nil, fmt.Errorf("mcp http %d: %s", resp.StatusCode, readSnippet(resp.Body))
	}
	if !expectResp {
		return nil, nil // notification — no JSON-RPC body to parse
	}
	if strings.HasPrefix(resp.Header.Get("Content-Type"), "text/event-stream") {
		return parseSSE(resp.Body, body.ID)
	}
	var out rpcResponse
	if err := json.NewDecoder(resp.Body).Decode(&out); err != nil {
		return nil, fmt.Errorf("mcp: decode json response: %w", err)
	}
	return &out, nil
}

// legacyRoundTrip posts to the endpoint announced by GET /sse. The HTTP POST
// only acknowledges receipt; the JSON-RPC response arrives on the SSE stream.
func (c *Client) legacyRoundTrip(ctx context.Context, body rpcRequest, expectResp bool) (*rpcResponse, error) {
	// Serializing calls keeps the first implementation deterministic while the
	// shared SSE reader still handles asynchronous delivery; using a semaphore
	// channel ensures waiting callers honor ctx cancellation.
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if c.legacySem != nil {
		select {
		case c.legacySem <- struct{}{}:
			defer func() { <-c.legacySem }()
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	}

	data, err := json.Marshal(body)
	if err != nil {
		return nil, err
	}
	var responseCh chan *rpcResponse
	if expectResp {
		responseCh = make(chan *rpcResponse, 1)
		c.pendingMu.Lock()
		c.pending[body.ID] = responseCh
		c.pendingMu.Unlock()
		defer func() {
			c.pendingMu.Lock()
			delete(c.pending, body.ID)
			c.pendingMu.Unlock()
		}()
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, c.messageURL, bytes.NewReader(data))
	if err != nil {
		return nil, err
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json")
	// messageHeaders, not headers: credentials are dropped when the announced
	// endpoint turned out to be cross-origin (see endpointHeaders).
	for k, v := range c.messageHeaders {
		req.Header.Set(k, v)
	}
	resp, err := c.http.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return nil, fmt.Errorf("mcp sse http %d: %s", resp.StatusCode, readSnippet(resp.Body))
	}
	if !expectResp {
		return nil, nil
	}
	select {
	case response := <-responseCh:
		return response, nil
	case <-c.streamDone:
		// The reader is gone, so the response for this id can never arrive. Fail
		// with the recorded reason instead of blocking until ctx expires. The
		// non-blocking re-read keeps a response that raced the reader's exit (both
		// channels ready at once) from being reported as a stream failure.
		select {
		case response := <-responseCh:
			return response, nil
		default:
		}
		if err := c.streamFailure(); err != nil {
			return nil, fmt.Errorf("mcp sse stream: %w", err)
		}
		return nil, errors.New("mcp sse stream closed")
	case <-ctx.Done():
		return nil, ctx.Err()
	}
}

// parseSSE reads an SSE stream and returns the first data frame that is a JSON-RPC
// response matching wantID (server-to-client requests/notifications are skipped).
func parseSSE(r io.Reader, wantID int) (*rpcResponse, error) {
	sc := bufio.NewScanner(r)
	sc.Buffer(make([]byte, 0, 64*1024), 8*1024*1024)
	var dataBuf strings.Builder
	flush := func() (*rpcResponse, bool) {
		if dataBuf.Len() == 0 {
			return nil, false
		}
		payload := dataBuf.String()
		dataBuf.Reset()
		var out rpcResponse
		if err := json.Unmarshal([]byte(payload), &out); err != nil {
			return nil, false
		}
		if out.ID != wantID {
			return nil, false
		}
		return &out, true
	}
	for sc.Scan() {
		line := sc.Text()
		if line == "" { // event boundary
			if resp, ok := flush(); ok {
				return resp, nil
			}
			continue
		}
		if strings.HasPrefix(line, "data:") {
			// audit: the multi-line join must not lose the separator. This used to
			// concatenate with no delimiter at all, so a payload split over two
			// `data:` lines ("{\"jsonrpc\":\"2.0\"," + "\"id\":1}") was glued into
			// invalid JSON. SSE joins data lines with a newline; JSON tolerates
			// whitespace between tokens, so the parse succeeds.
			chunk := strings.TrimSpace(line[len("data:"):])
			if dataBuf.Len()+len(chunk)+1 > maxSSEEventBytes {
				return nil, errSSEFrameTooLarge
			}
			dataBuf.WriteString(chunk)
			dataBuf.WriteByte('\n')
		}
	}
	if resp, ok := flush(); ok {
		return resp, nil
	}
	if err := sc.Err(); err != nil {
		return nil, err
	}
	return nil, fmt.Errorf("mcp: no matching response in event stream")
}

func readSnippet(r io.Reader) string {
	b, _ := io.ReadAll(io.LimitReader(r, 2048))
	return strings.TrimSpace(string(b))
}
