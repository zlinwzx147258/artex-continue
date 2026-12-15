package tool

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"os"
	"regexp"
	"strings"
	"time"

	"github.com/Autumn-27/norma/permission"
	"github.com/Autumn-27/norma/safedial"
	"golang.org/x/net/html"
)

// WebFetchConfig tunes the network behavior of a WebFetch tool.
type WebFetchConfig struct {
	// Proxy, when set, routes requests through this proxy URL
	// (http/https/socks5/socks5h). Empty or "direct" = direct (subject to
	// DisableEnvProxy).
	Proxy string
	// FallbackProxy is used ONLY when CACert != "" (MITM recording mode) and the
	// MITM proxy hits a proxy/TLS/protocol error, degrading to the underlying
	// egress proxy (e.g. Mihomo or manual global_proxy) instead of leaking the
	// host's real IP. Ignored when CACert == "".
	FallbackProxy string
	// NoProxy specifies comma/semicolon/whitespace-separated exclusions honored
	// via golang.org/x/net/http/httpproxy whenever Proxy is active.
	NoProxy string
	// DisableEnvProxy, when true and Proxy is empty (or "direct"), explicitly
	// clears Transport.Proxy = nil so stray host OS HTTP_PROXY/HTTPS_PROXY
	// environment variables cannot hijack explicit direct mode.
	DisableEnvProxy bool
	// CACert, when set, is a path to a PEM CA certificate added to the system
	// trust pool. This lets WebFetch *verify* HTTPS fetched through a MITM/recording
	// proxy that re-signs certificates with its own CA — the proper alternative to
	// InsecureTLS, keeping verification on for every other connection. Preferred
	// over InsecureTLS; ignored when InsecureTLS is set.
	CACert string
	// InsecureTLS skips TLS certificate verification entirely (equivalent to
	// curl -k). A blunt fallback when no CA cert is available; prefer CACert.
	InsecureTLS bool
}

// NewWebFetch builds the WebFetch tool: fetches a URL over HTTP(S) and returns
// its content as Markdown (HTML is parsed and rendered; non-HTML is returned
// as-is). With extract=true it also appends a RECON section that preserves the
// signal HTML→Markdown normally discards — comments, <script> sources, inline
// endpoints, forms/inputs (including hidden) and meta tags — useful for security
// reconnaissance. cfg optionally routes requests through a proxy and/or skips
// TLS verification (see WebFetchConfig). It is network-facing, so it is not part
// of DefaultTools and requires permission to run.
func NewWebFetch(cfg WebFetchConfig) CoreTool {
	return Build(Spec{
		Name:        "WebFetch",
		Description: "Fetches an HTTP(S) HTML page, documentation page, or API response and returns it as Markdown. Do not use this tool for static assets, including JavaScript, CSS, source maps, images, fonts, audio, or video—even if their URLs are found in a fetched page or explicitly requested. Fetch the owning page instead. Set `extract=true` to list comments, scripts, stylesheets, endpoints, forms, links, and meta tags. Listed asset URLs are for inspection only and must not be fetched. Large responses may be truncated. This makes an external network request.",
		Schema: map[string]any{
			"type": "object",
			"properties": map[string]any{
				"url":     map[string]any{"type": "string", "description": "The absolute http(s) URL to fetch. JS/CSS/static-asset suffix URLs are not allowed."},
				"extract": map[string]any{"type": "boolean", "description": "When true, append a RECON section preserving HTML comments, <script src>, inline-script endpoints, forms/inputs (including hidden), links and meta tags. Default false."},
			},
			"required": []any{"url"},
		},
		// Network access is open-world: require approval rather than auto-allow.
		Permissions: func(_ context.Context, input json.RawMessage, _ permission.Context) permission.Decision {
			var in struct {
				URL string `json:"url"`
			}
			_ = json.Unmarshal(input, &in)
			return permission.AskUser("fetch external URL: " + in.URL)
		},
		Run: webFetchRunner(cfg),
	})
}

const maxFetchBytes = 2 << 20 // 2 MiB

func isDirectProxySentinel(raw string) bool {
	return strings.EqualFold(strings.TrimSpace(raw), "direct")
}

func maskToolProxyURL(raw string) string {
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
			goto done
		}
	}
done:
	auth := trimmed[authStart:authEnd]
	lastAt := strings.LastIndexByte(auth, '@')
	if lastAt < 0 {
		return trimmed
	}
	return trimmed[:authStart] + "***@" + auth[lastAt+1:] + trimmed[authEnd:]
}

func validateToolProxyURL(raw string) (*url.URL, error) {
	trimmed := strings.TrimSpace(raw)
	masked := maskToolProxyURL(trimmed)
	u, err := url.Parse(trimmed)
	if err != nil {
		return nil, fmt.Errorf("invalid proxy URL %q", masked)
	}
	switch strings.ToLower(u.Scheme) {
	case "http", "https", "socks5", "socks5h":
	case "":
		return nil, fmt.Errorf("proxy %q missing scheme (use http://, https://, socks5:// or socks5h://)", masked)
	default:
		return nil, fmt.Errorf("unsupported proxy scheme %q (use http, https, socks5 or socks5h)", u.Scheme)
	}
	if u.Host == "" || u.Hostname() == "" {
		return nil, fmt.Errorf("proxy %q missing host", masked)
	}
	return u, nil
}

func splitToolNoProxyEntries(raw string) []string {
	fields := strings.FieldsFunc(raw, func(r rune) bool {
		switch r {
		case ',', ';', '\r', '\n', ' ', '\t':
			return true
		}
		return false
	})
	if len(fields) == 0 {
		return nil
	}
	out := make([]string, 0, len(fields))
	seen := make(map[string]struct{}, len(fields))
	for _, f := range fields {
		f = strings.TrimSpace(f)
		if f == "" {
			continue
		}
		k := strings.ToLower(f)
		if _, dup := seen[k]; dup {
			continue
		}
		seen[k] = struct{}{}
		out = append(out, k)
	}
	return out
}

// matchesToolNoProxy evaluates NO_PROXY rules (exact hosts, host:port, domain
// suffixes `.example.com` / `example.com`, wildcard `*.example.com` / `*`,
// IP literals, and CIDRs) using pure stdlib so third_party/norma requires no
// extra go.mod/go.sum dependencies.
func matchesToolNoProxy(u *url.URL, fallbackHost string, entries []string) bool {
	if len(entries) == 0 {
		return false
	}
	rawHost := ""
	scheme := ""
	if u != nil {
		rawHost = u.Host
		scheme = strings.ToLower(u.Scheme)
	}
	if rawHost == "" {
		rawHost = fallbackHost
	}
	if rawHost == "" {
		return false
	}
	host, port, err := net.SplitHostPort(rawHost)
	if err != nil {
		host = rawHost
		switch scheme {
		case "https", "wss":
			port = "443"
		case "http", "ws":
			port = "80"
		}
	}
	host = strings.TrimPrefix(strings.TrimSuffix(strings.TrimSpace(host), "]"), "[")
	hostLower := strings.TrimSuffix(strings.ToLower(host), ".")
	if hostLower == "" {
		return false
	}
	reqAddr, isIP := netip.ParseAddr(host)
	if isIP == nil {
		reqAddr = reqAddr.WithZone("").Unmap()
	}

	for _, entry := range entries {
		if entry == "*" {
			return true
		}
		// CIDR rule (e.g. 127.0.0.0/8, 10.0.0.0/8, fc00::/7)
		if strings.ContainsRune(entry, '/') {
			if pfx, perr := netip.ParsePrefix(entry); perr == nil && isIP == nil {
				if pfx.Contains(reqAddr) {
					return true
				}
			}
			continue
		}
		// Optional literal port on rule (e.g. 127.0.0.1:8080, example.com:8443, [::1]:8080)
		ruleHost := entry
		rulePort := ""
		if rh, rp, serr := net.SplitHostPort(entry); serr == nil {
			ruleHost, rulePort = rh, rp
		} else {
			ruleHost = strings.TrimPrefix(strings.TrimSuffix(entry, "]"), "[")
		}
		if rulePort != "" && rulePort != port {
			continue
		}
		// IP literal rule (e.g. 127.0.0.1, ::1)
		if ruleAddr, aerr := netip.ParseAddr(ruleHost); aerr == nil {
			if isIP == nil && ruleAddr.WithZone("").Unmap() == reqAddr {
				return true
			}
			continue
		}
		// Wildcard prefix (*.example.com) or leading dot (.example.com): subdomains only
		if strings.HasPrefix(ruleHost, "*.") {
			suffix := strings.TrimSuffix(ruleHost[1:], ".") // ".example.com"
			if suffix != "" && strings.HasSuffix(hostLower, suffix) {
				return true
			}
			continue
		}
		if strings.HasPrefix(ruleHost, ".") {
			suffix := strings.TrimSuffix(ruleHost, ".")
			if suffix != "" && strings.HasSuffix(hostLower, suffix) {
				return true
			}
			continue
		}
		// Bare domain rule (example.com): matches exact domain and subdomains (matches httpproxy)
		cleanRule := strings.TrimSuffix(ruleHost, ".")
		if cleanRule == "" {
			continue
		}
		if hostLower == cleanRule || strings.HasSuffix(hostLower, "."+cleanRule) {
			return true
		}
	}
	return false
}

func buildToolProxyFunc(proxyURL, noProxy string) (func(*http.Request) (*url.URL, error), error) {
	trimmed := strings.TrimSpace(proxyURL)
	if trimmed == "" || isDirectProxySentinel(trimmed) {
		return nil, nil
	}
	u, err := validateToolProxyURL(trimmed)
	if err != nil {
		return nil, err
	}
	entries := splitToolNoProxyEntries(noProxy)
	return func(req *http.Request) (*url.URL, error) {
		if req != nil && len(entries) > 0 && matchesToolNoProxy(req.URL, req.Host, entries) {
			return nil, nil
		}
		return u, nil
	}, nil
}

// newFetchClient returns an HTTP client honoring the proxy / TLS config.
//
// F196/R155: this client dialed with a bare &http.Client{} / &http.Transport{},
// i.e. with no egress guard at all — R155 measured a local listener accepting the
// fetch. The transport now always exists and always carries safedial's guard, so
// the fallback branch can no longer hand back an unguarded client.
func newFetchClient(cfg WebFetchConfig) *http.Client {
	// ModeSensitive, not Strict: this client legitimately dials LOOPBACK in normal
	// operation — WebFetchProxy is the recording MITM proxy, which listens on
	// 127.0.0.1 (traffic.ProxyAddr). Refusing loopback here would break traffic
	// capture for every deployment. What the guard does refuse is the segment that
	// makes a fetch dangerous: link-local (169.254.169.254 metadata), 0.0.0.0 and
	// multicast. ARTEX_EGRESS_STRICT=1 upgrades this to loopback-refusing.
	// Order matters: proxy/TLS are configured FIRST, then safedial wraps the result
	// (dial guard + request-level target check). The guard must be the outer layer —
	// assigning tr.Proxy after it would overwrite the request check.
	tr := http.DefaultTransport.(*http.Transport).Clone()
	proxyRaw := strings.TrimSpace(cfg.Proxy)
	switch {
	case proxyRaw == "":
		if cfg.DisableEnvProxy {
			tr.Proxy = nil
		}
	case isDirectProxySentinel(proxyRaw):
		tr.Proxy = nil
	default:
		if pfn, err := buildToolProxyFunc(proxyRaw, cfg.NoProxy); err == nil && pfn != nil {
			tr.Proxy = pfn
		} else {
			proxyErr := err
			if proxyErr == nil {
				proxyErr = fmt.Errorf("invalid proxy URL %q", maskToolProxyURL(proxyRaw))
			}
			tr.Proxy = func(*http.Request) (*url.URL, error) {
				return nil, proxyErr
			}
		}
	}
	switch {
	case cfg.InsecureTLS:
		tr.TLSClientConfig = &tls.Config{InsecureSkipVerify: true}
	case cfg.CACert != "":
		// Trust the proxy's CA in addition to the system roots, so certs it
		// re-signs verify while every other connection stays fully checked.
		if pem, err := os.ReadFile(cfg.CACert); err == nil {
			pool, _ := x509.SystemCertPool()
			if pool == nil {
				pool = x509.NewCertPool()
			}
			if pool.AppendCertsFromPEM(pem) {
				tr.TLSClientConfig = &tls.Config{RootCAs: pool}
			}
		}
	}
	return &http.Client{Transport: safedial.GuardTransport(tr, safedial.Posture())}
}

// proxyLikelyErr reports whether a fetch error is the kind a recording/MITM proxy
// introduces — a closed tunnel (EOF / connection reset), a failed CONNECT, or a
// TLS/HTTP2 mismatch — so a direct (no-proxy) retry may succeed. Name-resolution
// failures and caller cancellation/timeout are target- or caller-side problems a
// direct retry won't fix, so those return false (no retry).
func proxyLikelyErr(err error) bool {
	if err == nil {
		return false
	}
	s := strings.ToLower(err.Error())
	for _, n := range []string{"no such host", "context canceled", "context deadline", "timeout"} {
		if strings.Contains(s, n) {
			return false
		}
	}
	for _, p := range []string{
		"eof", "connection reset", "connection refused", "proxyconnect",
		"broken pipe", "forcibly closed", "malformed", "http2", "http/2",
		"tls:", "protocol error",
	} {
		if strings.Contains(s, p) {
			return true
		}
	}
	return false
}

// staticAssetExts are file extensions WebFetch refuses: linked resources (scripts,
// styles, source maps, images, fonts, media, wasm) that are not page content.
var staticAssetExts = map[string]bool{
	".js": true, ".mjs": true, ".cjs": true, ".css": true, ".map": true,
	".png": true, ".jpg": true, ".jpeg": true, ".gif": true, ".svg": true,
	".webp": true, ".avif": true, ".ico": true, ".bmp": true,
	".woff": true, ".woff2": true, ".ttf": true, ".otf": true, ".eot": true,
	".wasm": true, ".mp4": true, ".webm": true, ".mp3": true, ".wav": true, ".ogg": true,
}

// staticAssetExt returns the offending extension (with dot) if rawURL points at a
// static asset, or "" otherwise. The query string and fragment are ignored, so
// "/app.js?v=3" is still caught.
func staticAssetExt(rawURL string) string {
	path := rawURL
	if u, err := url.Parse(rawURL); err == nil {
		path = u.Path
	}
	if i := strings.LastIndexByte(path, '/'); i >= 0 {
		path = path[i+1:] // last segment only
	}
	dot := strings.LastIndexByte(path, '.')
	if dot < 0 {
		return ""
	}
	if ext := strings.ToLower(path[dot:]); staticAssetExts[ext] {
		return ext
	}
	return ""
}

func webFetchRunner(cfg WebFetchConfig) func(context.Context, json.RawMessage, *ToolContext) (Result, error) {
	client := newFetchClient(cfg)
	// fallback is ONLY built in MITM recording mode (cfg.CACert != ""): if the
	// local MITM recorder hits a protocol/TLS/H2 hiccup, degrade to FallbackProxy
	// (the underlying Mihomo/manual egress proxy) — or strict direct (with
	// DisableEnvProxy: true) when no egress proxy is active. When cfg.CACert == ""
	// (direct to Mihomo or manual global_proxy), NEVER build a bypass client so a
	// proxy failure can never silently leak the host's real IP.
	var fallback *http.Client
	proxyRaw := strings.TrimSpace(cfg.Proxy)
	if proxyRaw != "" && !isDirectProxySentinel(proxyRaw) && strings.TrimSpace(cfg.CACert) != "" {
		fbProxy := strings.TrimSpace(cfg.FallbackProxy)
		fbDirect := fbProxy == "" || isDirectProxySentinel(fbProxy)
		fallback = newFetchClient(WebFetchConfig{
			Proxy:           fbProxy,
			NoProxy:         cfg.NoProxy,
			DisableEnvProxy: fbDirect,
			InsecureTLS:     cfg.InsecureTLS,
		})
	}
	return func(ctx context.Context, input json.RawMessage, _ *ToolContext) (Result, error) {
		var in struct {
			URL     string `json:"url"`
			Extract bool   `json:"extract"`
		}
		if err := json.Unmarshal(input, &in); err != nil {
			return Result{}, err
		}
		if !strings.HasPrefix(in.URL, "http://") && !strings.HasPrefix(in.URL, "https://") {
			return Errorf("Error: url must start with http:// or https://"), nil
		}
		if ext := staticAssetExt(in.URL); ext != "" {
			return Errorf("Error: WebFetch does not fetch static assets (" + ext + " file). It reads HTML pages, documentation, and API responses — not linked resources like scripts, styles, images, or fonts. Fetch the page that references this asset instead."), nil
		}
		cctx, cancel := context.WithTimeout(ctx, 30*time.Second)
		defer cancel()
		req, err := http.NewRequestWithContext(cctx, http.MethodGet, in.URL, nil)
		if err != nil {
			return Errorf("Error: " + err.Error()), nil
		}
		req.Header.Set("user-agent", "norma/0.4")
		resp, err := client.Do(req)
		// One MITM-degradation retry ONLY when MITM mode (CACert != "") failed for
		// a proxy-caused reason. Non-MITM egress proxies never fall back to direct.
		if err != nil && fallback != nil && proxyLikelyErr(err) {
			if r2, e2 := http.NewRequestWithContext(cctx, http.MethodGet, in.URL, nil); e2 == nil {
				r2.Header.Set("user-agent", "norma/0.4")
				if resp2, err2 := fallback.Do(r2); err2 == nil {
					resp, err = resp2, nil
				} else {
					err = err2 // surface the fallback failure (more representative of the target)
				}
			}
		}
		if err != nil {
			return Errorf("Error fetching URL: " + err.Error()), nil
		}
		defer resp.Body.Close()
		body, _ := io.ReadAll(io.LimitReader(resp.Body, maxFetchBytes))

		header := fmt.Sprintf("[%d %s] %s\n", resp.StatusCode, http.StatusText(resp.StatusCode), in.URL)
		// Cheap fingerprint signal that HTML→Markdown would otherwise hide.
		if sv := resp.Header.Get("Server"); sv != "" {
			header += "Server: " + sv + "\n"
		}
		if xp := resp.Header.Get("X-Powered-By"); xp != "" {
			header += "X-Powered-By: " + xp + "\n"
		}

		var out string
		if strings.Contains(strings.ToLower(resp.Header.Get("content-type")), "html") {
			doc, perr := html.Parse(strings.NewReader(string(body)))
			if perr != nil { // html.Parse is lenient; this is effectively unreachable
				out = string(body)
			} else {
				out = htmlToMarkdown(doc)
				if in.Extract {
					if recon := extractRecon(doc); recon != "" {
						out += "\n\n" + recon
					}
				}
			}
		} else {
			out = string(body)
		}
		return Text(truncate(header+strings.TrimSpace(out), 50000)), nil
	}
}

var (
	reWS         = regexp.MustCompile(`[ \t]+`)
	reLineTrim   = regexp.MustCompile(` *\n *`) // strip spaces hugging a newline
	reBlankLines = regexp.MustCompile(`\n{2,}`) // collapse blank lines → one newline
	// reEndpoint matches quoted absolute URLs and root-relative paths in inline JS.
	reEndpoint = regexp.MustCompile("[\"'`](https?://[^\"'`\\s]+|/[A-Za-z0-9._~$&'()*+,;=:@%/?#\\[\\]-]{2,})[\"'`]")
)

// skipMarkdown are elements whose subtree carries no readable prose.
var skipMarkdown = map[string]bool{"script": true, "style": true, "noscript": true, "svg": true, "template": true}

// htmlToMarkdown renders the visible content of a parsed document as Markdown.
// Text nodes are already entity-decoded by the parser, so no unescaping is needed.
func htmlToMarkdown(doc *html.Node) string {
	var b strings.Builder
	renderNode(&b, doc)
	s := reWS.ReplaceAllString(b.String(), " ")
	s = reLineTrim.ReplaceAllString(s, "\n")   // drop indentation / trailing spaces per line
	s = reBlankLines.ReplaceAllString(s, "\n") // no blank lines — compact, token-lean output
	return strings.TrimSpace(s)
}

func renderNode(b *strings.Builder, n *html.Node) {
	switch n.Type {
	case html.TextNode:
		b.WriteString(strings.ReplaceAll(n.Data, "\n", " "))
		return
	case html.ElementNode:
		if skipMarkdown[n.Data] {
			return
		}
	default:
		if n.Type != html.DocumentNode {
			return
		}
	}
	tag := ""
	if n.Type == html.ElementNode {
		tag = n.Data
	}
	switch tag {
	case "h1", "h2", "h3", "h4", "h5", "h6":
		b.WriteString("\n\n" + strings.Repeat("#", int(tag[1]-'0')) + " ")
		renderChildren(b, n)
		b.WriteString("\n\n")
	case "title":
		b.WriteString("\n\n# ")
		renderChildren(b, n)
		b.WriteString("\n\n")
	case "p", "div", "section", "article", "header", "footer", "main", "ul", "ol", "table", "tr", "blockquote":
		b.WriteString("\n\n")
		renderChildren(b, n)
		b.WriteString("\n\n")
	case "br":
		b.WriteString("\n")
	case "hr":
		b.WriteString("\n\n---\n\n")
	case "li":
		b.WriteString("\n- ")
		renderChildren(b, n)
	case "a":
		var inner strings.Builder
		renderChildren(&inner, n)
		text := strings.TrimSpace(inner.String())
		if href := attr(n, "href"); href != "" && text != "" {
			fmt.Fprintf(b, "[%s](%s)", text, href)
		} else {
			b.WriteString(text)
		}
	case "img":
		if src := attr(n, "src"); src != "" {
			fmt.Fprintf(b, "![%s](%s)", attr(n, "alt"), src)
		}
	case "strong", "b":
		b.WriteString("**")
		renderChildren(b, n)
		b.WriteString("**")
	case "em", "i":
		b.WriteString("*")
		renderChildren(b, n)
		b.WriteString("*")
	case "code":
		b.WriteString("`")
		renderChildren(b, n)
		b.WriteString("`")
	case "pre":
		var inner strings.Builder
		textOnly(&inner, n)
		b.WriteString("\n\n```\n" + strings.TrimSpace(inner.String()) + "\n```\n\n")
	default:
		renderChildren(b, n)
	}
}

func renderChildren(b *strings.Builder, n *html.Node) {
	for c := n.FirstChild; c != nil; c = c.NextSibling {
		renderNode(b, c)
	}
}

// extractRecon walks the document for security-relevant signal that Markdown
// rendering drops: comments, script sources, inline endpoints, forms, meta, links.
func extractRecon(doc *html.Node) string {
	var comments, scriptSrcs, inlineEndpoints, forms, metas, links []string
	seenLink := map[string]bool{}

	var walk func(n *html.Node)
	walk = func(n *html.Node) {
		switch n.Type {
		case html.CommentNode:
			if c := oneLine(n.Data, 300); c != "" {
				comments = append(comments, c)
			}
		case html.ElementNode:
			switch n.Data {
			case "script":
				if src := attr(n, "src"); src != "" {
					scriptSrcs = append(scriptSrcs, src)
				} else {
					var body strings.Builder
					textOnly(&body, n)
					for _, m := range reEndpoint.FindAllStringSubmatch(body.String(), 40) {
						inlineEndpoints = append(inlineEndpoints, m[1])
					}
				}
			case "form":
				forms = append(forms, describeForm(n))
			case "meta":
				name := attr(n, "name")
				if name == "" {
					name = attr(n, "property")
				}
				if content := attr(n, "content"); name != "" && content != "" {
					metas = append(metas, name+"="+oneLine(content, 120))
				}
			case "a", "link":
				if h := attr(n, "href"); h != "" && !seenLink[h] {
					seenLink[h] = true
					links = append(links, h)
				}
			}
		}
		for c := n.FirstChild; c != nil; c = c.NextSibling {
			walk(c)
		}
	}
	walk(doc)

	var b strings.Builder
	b.WriteString("=== RECON ===")
	reconSection(&b, "COMMENTS", comments)
	reconSection(&b, "SCRIPTS (src)", dedup(scriptSrcs))
	reconSection(&b, "INLINE ENDPOINTS", dedup(inlineEndpoints))
	reconSection(&b, "FORMS", forms)
	reconSection(&b, "META", metas)
	reconSection(&b, "LINKS", capSlice(links, 100))
	if b.Len() == len("=== RECON ===") {
		return "" // nothing worth reporting
	}
	return b.String()
}

// describeForm summarizes a <form> as "METHOD action → name(type[=value]) …".
// Hidden inputs keep their value (CSRF tokens, parameter defaults matter in recon).
func describeForm(form *html.Node) string {
	method := strings.ToUpper(attr(form, "method"))
	if method == "" {
		method = "GET"
	}
	var inputs []string
	var walk func(n *html.Node)
	walk = func(n *html.Node) {
		if n.Type == html.ElementNode {
			switch n.Data {
			case "input", "textarea", "select":
				typ := attr(n, "type")
				if typ == "" {
					typ = n.Data
				}
				desc := attr(n, "name") + "(" + typ
				if typ == "hidden" {
					if v := attr(n, "value"); v != "" {
						desc += "=" + oneLine(v, 60)
					}
				}
				inputs = append(inputs, desc+")")
			}
		}
		for c := n.FirstChild; c != nil; c = c.NextSibling {
			walk(c)
		}
	}
	walk(form)
	return fmt.Sprintf("%s %s → %s", method, attr(form, "action"), strings.Join(inputs, " "))
}

// --- small helpers ---

func attr(n *html.Node, key string) string {
	for _, a := range n.Attr {
		if a.Key == key {
			return a.Val
		}
	}
	return ""
}

func textOnly(b *strings.Builder, n *html.Node) {
	if n.Type == html.TextNode {
		b.WriteString(n.Data)
		return
	}
	for c := n.FirstChild; c != nil; c = c.NextSibling {
		textOnly(b, c)
	}
}

func oneLine(s string, max int) string {
	s = strings.Join(strings.Fields(s), " ")
	if max < 0 {
		max = 0
	}
	if len(s) > max {
		return s[:runeFloor(s, max)] + "…"
	}
	return s
}

func reconSection(b *strings.Builder, title string, items []string) {
	if len(items) == 0 {
		return
	}
	b.WriteString("\n\n## " + title + "\n")
	for _, it := range items {
		b.WriteString("- " + it + "\n")
	}
}

func dedup(in []string) []string {
	seen := map[string]bool{}
	out := in[:0:0]
	for _, s := range in {
		if s == "" || seen[s] {
			continue
		}
		seen[s] = true
		out = append(out, s)
	}
	return out
}

func capSlice(in []string, n int) []string {
	if len(in) <= n {
		return in
	}
	return append(in[:n:n], fmt.Sprintf("… (%d more)", len(in)-n))
}
