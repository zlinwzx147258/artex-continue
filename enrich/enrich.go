// Package enrich is the engine-side (non-AI) asset auto-completion layer described
// in docs/资产模型与自动关联设计.md §5: an async worker pool that resolves domains
// (dnsx) and probes web assets (HTTP, through the recording proxy) and writes the
// results back into the asset graph — creating IP/port nodes, resolves/exposes
// edges, and filling attrs.dns / attrs.http. DNS is ungated; HTTP probing is gated
// by RoE (§5.2).
package enrich

import (
	"context"
	"crypto/tls"
	"html"
	"io"
	"log"
	"net/http"
	"net/url"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/Autumn-27/artex/db"
	"github.com/Autumn-27/artex/panicsafe"
	"github.com/Autumn-27/artex/traffic"
	"github.com/Autumn-27/norma/safedial"

	"github.com/miekg/dns"
	"github.com/projectdiscovery/dnsx/libs/dnsx"
)

type jobKind int

const (
	jobDNS  jobKind = iota // resolve a domain
	jobHTTP                // probe a web asset (site)
)

type job struct {
	kind jobKind
	id   int64  // asset id (domain for DNS, site for HTTP)
	arg  string // host (DNS) or url (HTTP)
}

// Engine owns the resolver, the proxy-routed HTTP client, and the worker pool.
type Engine struct {
	as     *db.AssetStore
	resolv *dnsx.DNSX
	client *http.Client

	noProxyMu       sync.RWMutex
	noProxyFn       func() string
	dnsMu           sync.RWMutex
	dnsResolverFn   func() string
	dnsResolverAddr string
	dnsCustom       *dnsx.DNSX

	jobs   chan job
	cool   sync.Map // dedup/cooldown: "kind:id" -> time.Time (last run)
	once   sync.Once
	closed chan struct{}
	ctx    context.Context
	cancel context.CancelFunc
	wg     sync.WaitGroup
}

const (
	cooldown    = 5 * time.Minute
	httpTimeout = 12 * time.Second
	queueSize   = 1024

	// maxBodyBytes caps how much of a response body we read. probeLimitBytes is how
	// much we ask for: one byte more than the cap, so "we got the cap back" tells us
	// the body was truncated instead of merely ending there (a body of exactly
	// maxBodyBytes length is indistinguishable from a truncated one otherwise).
	maxBodyBytes    = 1 << 20
	probeLimitBytes = maxBodyBytes + 1
)

// New builds the engine. proxy() returns the recording-proxy address to route HTTP
// probes through (so they land in the traffic store), evaluated per request so the
// runtime traffic-capture toggle takes effect live; "" = direct. Returns a usable
// engine even if the resolver fails to init (DNS becomes a no-op).
func New(as *db.AssetStore, proxy func() string, workers int) *Engine {
	if workers <= 0 {
		workers = 4
	}
	resolv, err := dnsx.New(dnsx.Options{
		BaseResolvers: dnsx.DefaultResolvers,
		MaxRetries:    3,
		QuestionTypes: []uint16{dns.TypeA, dns.TypeAAAA, dns.TypeCNAME},
		Timeout:       4 * time.Second,
	})
	if err != nil {
		log.Printf("[enrich] dnsx 初始化失败，DNS 解析停用：%v", err)
		resolv = nil
	}
	ctx, cancel := context.WithCancel(context.Background())
	e := &Engine{
		as:     as,
		resolv: resolv,
		jobs:   make(chan job, queueSize),
		closed: make(chan struct{}),
		ctx:    ctx,
		cancel: cancel,
	}
	e.client = buildClientWithNoProxy(proxy, e.getNoProxy)
	for i := 0; i < workers; i++ {
		// R218: a worker owns a goroutine stack of its own, so no caller's defer can
		// recover a panic raised inside it. The barrier is here as a backstop; the
		// per-job isolation in worker() is what keeps a single bad job from costing
		// the process one of its (few) enrichment workers.
		e.wg.Add(1)
		go func() {
			defer e.wg.Done()
			defer panicsafe.Recover("enrich")
			e.worker()
		}()
	}
	return e
}

// SetNoProxyFunc wires an optional dynamic NO_PROXY provider evaluated per HTTP
// probe request alongside mandatory loopback exclusions (127.0.0.1, localhost, ::1).
func (e *Engine) SetNoProxyFunc(fn func() string) {
	if e == nil {
		return
	}
	e.noProxyMu.Lock()
	e.noProxyFn = fn
	e.noProxyMu.Unlock()
}

func (e *Engine) getNoProxy() string {
	if e == nil {
		return ""
	}
	e.noProxyMu.RLock()
	fn := e.noProxyFn
	e.noProxyMu.RUnlock()
	if fn == nil {
		return ""
	}
	return fn()
}

// SetDNSResolverFunc wires an optional dynamic DNS resolver address provider
// (e.g. "127.0.0.1:17853" for Mihomo's DNS listener). When fn returns a
// non-empty host:port, doDNS queries that resolver via dnsx BaseResolvers
// instead of dnsx.DefaultResolvers; empty string falls back to default resolvers.
func (e *Engine) SetDNSResolverFunc(fn func() string) {
	if e == nil {
		return
	}
	e.dnsMu.Lock()
	e.dnsResolverFn = fn
	e.dnsResolverAddr = ""
	e.dnsCustom = nil
	e.dnsMu.Unlock()
}

func (e *Engine) activeResolver() *dnsx.DNSX {
	if e == nil {
		return nil
	}
	e.dnsMu.RLock()
	fn := e.dnsResolverFn
	e.dnsMu.RUnlock()
	if fn == nil {
		return e.resolv
	}
	addr := strings.TrimSpace(fn())
	if addr == "" {
		return e.resolv
	}
	e.dnsMu.RLock()
	if e.dnsCustom != nil && e.dnsResolverAddr == addr {
		r := e.dnsCustom
		e.dnsMu.RUnlock()
		return r
	}
	e.dnsMu.RUnlock()

	custom, err := dnsx.New(dnsx.Options{
		BaseResolvers: []string{addr},
		MaxRetries:    3,
		QuestionTypes: []uint16{dns.TypeA, dns.TypeAAAA, dns.TypeCNAME},
		Timeout:       4 * time.Second,
	})
	if err != nil {
		log.Printf("[enrich] 自定义 DNS 解析器 %q 初始化失败，回退默认解析器：%v", addr, err)
		return e.resolv
	}
	e.dnsMu.Lock()
	e.dnsResolverAddr = addr
	e.dnsCustom = custom
	e.dnsMu.Unlock()
	return custom
}

// buildClient returns an HTTP client that dials via the recording proxy (resolved
// per-request via proxy(), so the traffic-capture toggle applies live) and skips
// TLS verification (the proxy re-signs with its MITM CA; targets are often
// self-signed — this is a pentest probe).
func buildClient(proxy func() string) *http.Client {
	return buildClientWithNoProxy(proxy, nil)
}

func buildClientWithNoProxy(proxy, noProxy func() string) *http.Client {
	tr := &http.Transport{
		TLSClientConfig:     &tls.Config{InsecureSkipVerify: true},
		DisableKeepAlives:   true,
		TLSHandshakeTimeout: httpTimeout,
	}
	tr.Proxy = func(req *http.Request) (*url.URL, error) {
		if proxy == nil {
			return nil, nil
		}
		p := strings.TrimSpace(proxy())
		if p == "" || traffic.IsDirectSentinel(p) {
			return nil, nil // direct
		}
		np := ""
		if noProxy != nil {
			np = noProxy()
		}
		pfn, err := traffic.ProxyFunc(p, np)
		if err != nil || pfn == nil {
			return nil, err
		}
		return pfn(req)
	}
	// Install tr.Proxy BEFORE GuardTransport so GuardRequests wraps the dynamic
	// proxy selector as well as guarding direct dials under safedial.Posture().
	tr = safedial.GuardTransport(tr, safedial.Posture())
	return &http.Client{
		Transport: tr,
		Timeout:   httpTimeout,
		// cap redirects; keep them within scope by re-checking at probe time
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
	}
}

// ResolveDomain enqueues a DNS resolution for a domain asset (ungated). host is the
// FQDN. No-op for an empty engine, a closed engine, or a non-positive id.
func (e *Engine) ResolveDomain(id int64, host string) { e.enqueue(job{jobDNS, id, host}) }

// ProbeSite enqueues an HTTP probe for a web-asset (site). rawURL is the site URL.
func (e *Engine) ProbeSite(id int64, rawURL string) { e.enqueue(job{jobHTTP, id, rawURL}) }

func (e *Engine) enqueue(j job) {
	if e == nil || id0(j.id) || j.arg == "" {
		return
	}
	// Reject after Close: the workers are gone, so a buffered job would only be
	// dropped later — with the accept silently reported as success. Refusing here
	// makes the loss observable at the call site instead of 1024 jobs deep.
	select {
	case <-e.closed:
		log.Printf("[enrich] 引擎已关闭，拒绝入队 kind=%d id=%d", j.kind, j.id)
		return
	default:
	}
	select {
	case e.jobs <- j:
	default: // queue full → drop (best-effort enrichment)
		log.Printf("[enrich] 队列已满，丢弃任务 kind=%d id=%d", j.kind, j.id)
	}
}

func id0(id int64) bool { return id <= 0 }

// Close stops the workers, cancels in-flight HTTP probes, and waits for all
// workers to exit (idempotent).
func (e *Engine) Close() {
	if e == nil {
		return
	}
	e.once.Do(func() {
		if e.cancel != nil {
			e.cancel()
		}
		if e.closed != nil {
			close(e.closed)
		}
	})
	e.wg.Wait()
	if e.client != nil {
		if tr, ok := e.client.Transport.(*http.Transport); ok && tr != nil {
			tr.CloseIdleConnections()
		}
	}
}

func (e *Engine) worker() {
	for {
		select {
		case <-e.closed:
			return
		default:
		}
		select {
		case <-e.closed:
			return
		case j := <-e.jobs:
			e.runJobIsolated(j)
		}
	}
}

// runJobIsolated runs ONE job under a panic barrier (R218).
//
// Scope is deliberately the job, not the worker loop: a panic inside doDNS/doHTTP
// is a defect in the code path for one asset (a nil row, an index into a slice the
// remote answer did not fill), and every job re-reads its own inputs — no state
// carries over from one job to the next. So the honest behaviour is to abandon
// THIS job, log it with its stack, and keep the worker draining the queue: letting
// the panic reach the goroutine barrier instead would permanently retire one of
// the (few) enrichment workers on the first bad asset, and enrichment would silently
// degrade for the rest of the process lifetime with nothing to restart it.
func (e *Engine) runJobIsolated(j job) {
	panicsafe.Do("enrich", func() { e.run(j) })
}

// run executes one job after the cooldown/dedup check.
func (e *Engine) run(j job) {
	if e.onCooldown(j) {
		return
	}
	switch j.kind {
	case jobDNS:
		e.doDNS(j.id, j.arg)
	case jobHTTP:
		e.doHTTP(j.id, j.arg)
	}
}

// onCooldown returns true (skip) if this (kind,id) ran within the cooldown window.
func (e *Engine) onCooldown(j job) bool {
	key := string(rune(j.kind)) + ":" + itoa(j.id)
	if v, ok := e.cool.Load(key); ok {
		if t, ok := v.(time.Time); ok && time.Since(t) < cooldown {
			return true
		}
	}
	e.cool.Store(key, time.Now())
	return false
}

func itoa(n int64) string { return strconv.FormatInt(n, 10) }

// ---- DNS ----

// logUpsertErr keeps "best-effort" observable: enrichment deliberately never
// aborts the caller's flow on a write failure, but silently swallowing the error
// made a dead pool or a constraint conflict invisible (the completion result just
// vanished). Every write goes through here so the failure is at least in the log.
func logUpsertErr(what, id string, err error) {
	if err != nil {
		log.Printf("[enrich] %s 写入失败（补全结果丢失）target=%s: %v", what, id, err)
	}
}

// logURL renders a probed target for the log with its query string dropped.
//
// A pentest target URL routinely carries its credential in the query
// (`?token=…`, `?api_key=…`), and the standard logger's output is captured by
// the server log sink — which persists every line to `server_logs` and streams
// it to the /logs page. scheme://host/path is everything needed to tell which
// asset the probe was about; the query is not worth the leak.
//
// Only the query is dropped: the fragment is kept (it never reaches the server)
// and an unparseable URL falls back to a manual split, so no diagnostic
// information is lost for the normal `https://host/path` case.
func logURL(raw string) string {
	u, err := url.Parse(raw)
	if err != nil || u.Scheme == "" {
		if i := strings.IndexByte(raw, '?'); i >= 0 {
			return raw[:i] + "?<redacted>"
		}
		return raw
	}
	if u.RawQuery == "" {
		return u.String()
	}
	u.RawQuery = ""
	return u.String()
}

func (e *Engine) doDNS(id int64, host string) {
	resolv := e.activeResolver()
	if resolv == nil || (e.ctx != nil && e.ctx.Err() != nil) {
		return
	}
	data, err := resolv.QueryMultiple(host)
	if err != nil || data == nil {
		return
	}
	ips := uniq(append(append([]string{}, data.A...), data.AAAA...))
	// Upsert resolved IPs into the asset store.
	for _, ip := range ips {
		if _, err := e.as.UpsertIP(db.UpsertIPReq{
			IP:           ip,
			BoundDomains: []string{host},
		}); err != nil {
			logUpsertErr("UpsertIP", ip+"<-"+host, err)
		}
	}
	// A/AAAA/CNAME answers are only written to the subdomain table when host really
	// is a subdomain. The old comment claimed that but the code did it for every
	// host, so a root domain delivered here collided with the root_domain asset's
	// own row. Matching RootDomain's edge rules (IP literal or unclassifiable host
	// counts as apex) keeps nested domains from being duplicated.
	_, isApex := db.RootDomain(host)
	if !isApex {
		for _, a := range data.A {
			if _, err := e.as.UpsertSubdomain(db.UpsertSubdomainReq{
				Domain:      host,
				RecordType:  "A",
				RecordValue: []string{a},
			}); err != nil {
				logUpsertErr("UpsertSubdomain(A)", host+" "+a, err)
			}
		}
		for _, aaaa := range data.AAAA {
			if _, err := e.as.UpsertSubdomain(db.UpsertSubdomainReq{
				Domain:      host,
				RecordType:  "AAAA",
				RecordValue: []string{aaaa},
			}); err != nil {
				logUpsertErr("UpsertSubdomain(AAAA)", host+" "+aaaa, err)
			}
		}
	}
	// CNAME is always worth recording: an apex CNAME is a real DNS fact and a
	// subdomain record is what the asset graph expects.
	for _, cname := range data.CNAME {
		if _, err := e.as.UpsertSubdomain(db.UpsertSubdomainReq{
			Domain:      host,
			RecordType:  "CNAME",
			RecordValue: []string{cname},
		}); err != nil {
			logUpsertErr("UpsertSubdomain(CNAME)", host+" "+cname, err)
		}
	}
}

// ---- HTTP probe ----

var reTitle = regexp.MustCompile(`(?is)<title[^>]*>(.*?)</title>`)

func (e *Engine) doHTTP(id int64, rawURL string) {
	host := hostOf(rawURL)
	if host == "" {
		return
	}
	reqCtx := e.ctx
	if reqCtx == nil {
		reqCtx = context.Background()
	}
	if reqCtx.Err() != nil {
		return
	}
	req, err := http.NewRequestWithContext(reqCtx, "GET", rawURL, nil)
	if err != nil {
		return
	}
	req.Header.Set("User-Agent", "artex-enrich/1.0")
	resp, err := e.client.Do(req)
	if err != nil {
		return
	}
	defer resp.Body.Close()
	// Read one byte past the cap so a body that exactly fills it is not mistaken for
	// a complete one, and keep the read error: a mid-body reset/timeout used to be
	// written back as a "successful" Content-Length and PageTitle taken from a
	// half-read page.
	body, truncated, readErr := readProbeBody(resp.Body)
	statusCode := resp.StatusCode
	// Only a complete read may claim a length. On a partial or truncated read we
	// leave it nil: reporting the partial/capped byte count as the content length
	// made truncated responses indistinguishable from complete pages (and the title
	// could be scraped from a half-read document).
	bodyLen, title := probeBodyMetadata(body, truncated, readErr, rawURL)
	// ContentLength/PageTitle are COALESCEd on conflict, so leaving them NULL keeps
	// the last complete value instead of overwriting it with a partial one. The
	// probe result itself (status code) is still recorded.
	if _, err := e.as.UpsertHTTPService(db.UpsertHTTPServiceReq{
		URL:           rawURL,
		StatusCode:    &statusCode,
		ContentLength: bodyLen,
		PageTitle:     title,
	}); err != nil {
		logUpsertErr("UpsertHTTPService", logURL(rawURL), err)
	}
}

func probeBodyMetadata(body []byte, truncated bool, readErr error, rawURL string) (bodyLen *int64, title string) {
	if readErr != nil || truncated {
		if readErr != nil {
			log.Printf("[enrich] 响应体读取失败（不写入内容长度/标题）url=%s: %v", logURL(rawURL), readErr)
		} else {
			log.Printf("[enrich] 响应体超过 %d 字节，已截断，不写入内容长度 url=%s", maxBodyBytes, logURL(rawURL))
		}
		return nil, ""
	}
	n := int64(len(body))
	return &n, extractTitle(body)
}

// readProbeBody reads at most maxBodyBytes of r and reports whether the response
// was cut off. The second return is true both when r held more than the cap and
// when the read failed part-way (a reset/timeout mid-body): in either case the
// bytes we hold are not the whole page, so the caller must not publish them as a
// content length or scrape a title out of them.
func readProbeBody(r io.Reader) (body []byte, truncated bool, err error) {
	body, err = io.ReadAll(io.LimitReader(r, probeLimitBytes))
	if len(body) > maxBodyBytes {
		return body[:maxBodyBytes], true, err
	}
	return body, err != nil, err
}

func extractTitle(body []byte) string {
	m := reTitle.FindSubmatch(body)
	if m == nil {
		return ""
	}
	return strings.TrimSpace(html.UnescapeString(string(m[1])))
}

func hostOf(rawURL string) string {
	u, err := url.Parse(rawURL)
	if err != nil {
		return ""
	}
	return u.Hostname()
}

func isBlank(v any) bool {
	switch x := v.(type) {
	case nil:
		return true
	case string:
		return x == ""
	case float64:
		return x == 0
	case int:
		return x == 0
	}
	return false
}

func uniq(in []string) []string {
	seen := map[string]struct{}{}
	out := in[:0]
	for _, s := range in {
		if _, ok := seen[s]; ok {
			continue
		}
		seen[s] = struct{}{}
		out = append(out, s)
	}
	return out
}
