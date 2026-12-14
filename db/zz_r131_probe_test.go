package db

import (
	"context"
	"fmt"
	"net"
	"net/http"
	"net/url"
	"sort"
	"strings"
	"testing"
	"time"
	"unicode/utf8"

	"golang.org/x/net/idna"
)

// R131 probe: exhaust the shapes left after the tenth batch (R123 parser-layer IDNA).
//
// Evidence discipline (R89): this host has a TUN/fake-ip proxy, so "a dial
// connected" proves nothing. Every reachability claim below comes from a REAL
// local listener accept, and nothing is sent to a real external target.

// r131Transitional is the resolver-layer profile (same expression as the
// production gateResolverIDNAASCII, duplicated here so the probe can compare
// profiles without calling the code under test as its own oracle).
func r131Transitional(host string) (string, error) {
	return idna.New(idna.MapForLookup(), idna.Transitional(true)).ToASCII(host)
}

// r131AcceptListener binds 127.0.0.1 and reports accepts. Proxy is forced nil on
// every client below: this environment exports HTTP_PROXY, and with it the client
// would dial the proxy instead of the name under test.
func r131AcceptListener(t *testing.T) (port int, drain func(), hits func() int) {
	t.Helper()
	ln, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	t.Cleanup(func() { ln.Close() })
	accepted := make(chan struct{}, 64)
	go func() {
		for {
			c, aerr := ln.Accept()
			if aerr != nil {
				return
			}
			accepted <- struct{}{}
			c.Close()
		}
	}()
	port = ln.Addr().(*net.TCPAddr).Port
	drain = func() {
		for len(accepted) > 0 {
			<-accepted
		}
	}
	hits = func() int {
		time.Sleep(120 * time.Millisecond)
		return len(accepted)
	}
	return port, drain, hits
}

func r131ClientAccept(port int, host string, drain func(), hits func() int) (bool, string) {
	drain()
	cl := &http.Client{Transport: &http.Transport{Proxy: nil}, Timeout: 3 * time.Second}
	resp, err := cl.Get(fmt.Sprintf("http://%s:%d/r131", host, port))
	if resp != nil {
		resp.Body.Close()
	}
	es := ""
	if err != nil {
		es = err.Error()
		if len(es) > 70 {
			es = es[:70]
		}
	}
	return hits() > 0, es
}

// ---------------------------------------------------------------------------
// A1. Every IDNA profile, side by side, plus the gate verdict.
// ---------------------------------------------------------------------------

func TestR131AProfiles(t *testing.T) {
	profiles := []struct {
		name string
		p    *idna.Profile
	}{
		{"Lookup(nontransitional)", idna.Lookup},
		{"Transitional", idna.New(idna.MapForLookup(), idna.Transitional(true))},
		{"Punycode", idna.Punycode},
		{"Registration", idna.Registration},
		{"Display", idna.Display},
	}
	forms := []string{
		"localhost",
		"local\u200dhost", // ZWJ deviation
		"local\u200chost", // ZWNJ deviation
		"local\u200bhost", // ZWSP (F165)
		"local\u00a0host", // NBSP
		"local\u3000host", // ideographic space
		"local\u202ehost", // RTL override
		"local\u0300host", // combining grave
		"loc\u0430lhost",  // cyrillic a
		"\uff2c\uff2f\uff23\uff21\uff2c\uff28\uff2f\uff33\uff34", // fullwidth LOCALHOST
		"\uff11\uff12\uff17\u3002\uff10\uff0e0.1",                // fullwidth digits + U+3002 + U+FF0E
		"127\u30020\u30020\u30021",                               // U+3002 dots
		"127\uff0e0\uff0e0\uff0e1",                               // U+FF0E dots
		"\uff11\uff12\uff17\u200d.\uff10.\uff10.\uff11",          // fullwidth digits + ZWJ
		"localhost\u3002",                                        // trailing U+3002
		"xn--localhost-8bb",                                      // handmade punycode
		"xn--127-9m0b.0.0.1",                                     // handcrafted punycode of fullwidth
		"xn--e1afmkfd.xn--p1ai",                                  // legit IDN
		"\u00ad",                                                 // soft hyphen alone
		"local\u00adhost",                                        // soft hyphen inside
		"\ufeff127.0.0.1",                                        // BOM
		"local\u200dhost.",                                       // ZWJ + FQDN dot
		"local\u200d\u200chost",                                  // ZWJ+ZWNJ stacked
		"\uff11\uff12\uff17\u200d\u200d.0.0.1",                   // doubled ZWJ
	}
	t.Logf("%-30s | %-24s | %-24s | %-24s | %-24s | %-8s %s",
		"form", "Lookup", "Transitional", "Registration", "Display", "gate", "allowed")
	for _, h := range forms {
		var cells []string
		for _, pr := range profiles[0:4] {
			out, err := pr.p.ToASCII(h)
			if err != nil {
				out = "ERR"
			}
			cells = append(cells, fmt.Sprintf("%q", out))
		}
		var allowed bool
		r123Gate(&allowed, AssetGateInput{Domain: h})
		t.Logf("%-30q | %-24s | %-24s | %-24s | %-24s | %-8v %v",
			h, cells[0], cells[1], cells[2], cells[3], allowed, allowed)
		// candidacy: does the production candidate builder surface both layers?
		cands := gateHostFormCandidates(h)
		t.Logf("%-30s   -> gateHostFormCandidates = %q ; canonicalGateHost = %q",
			"", cands, canonicalGateHost(h))
	}
}

// ---------------------------------------------------------------------------
// A2. Offline exhaustion: for every codepoint, which layer (if either) folds it
// away? Residual = BOTH levels refuse it, yet the name may still be resolved.
// ---------------------------------------------------------------------------

func TestR131AEnumerationOffline(t *testing.T) {
	// Insert each codepoint into a name that must stay a NON-local name if the
	// codepoint survives, so any mapping to "localhost" is visible.
	classify := func(host string) (look, trans string) {
		if out, err := idna.Lookup.ToASCII(host); err == nil {
			look = out
		} else {
			look = "ERR"
		}
		if out, err := r131Transitional(host); err == nil {
			trans = out
		} else {
			trans = "ERR"
		}
		return
	}
	var handled, residual, lookOnly, transOnly, bothOK int
	var residualList []string
	var lookOnlyList []string
	check := func(base, ins string, cp rune) {
		host := strings.Replace(base, "X", ins, 1)
		look, trans := classify(host)
		lookDrops := look != "ERR" && !strings.Contains(look, ins)
		transDrops := trans != "ERR" && !strings.Contains(trans, ins)
		switch {
		case look == "ERR" && trans == "ERR":
			residual++
			if len(residualList) < 60 {
				residualList = append(residualList, fmt.Sprintf("U+%04X", cp))
			}
		case look == "ERR" && trans != "ERR":
			// exactly the class the tenth batch (R123) fixed
			handled++
		case look != "ERR" && !lookDrops:
			bothOK++
		default:
			transOnly++
		}
		_ = transDrops
	}
	for cp := rune(0x80); cp <= 0xFFFF; cp++ {
		if cp >= 0xD800 && cp <= 0xDFFF {
			continue
		}
		if cp == utf8.RuneError {
			continue
		}
		check("localXhost", string(cp), cp)
	}
	t.Logf("codepoints 0x80..0xFFFF inserted into 'localXhost':")
	t.Logf("  Lookup OK & keeps char        = %d", bothOK)
	t.Logf("  Lookup ERR & transitional OK  = %d  (class R123 fixed)", handled)
	t.Logf("  Lookup OK & only it drops     = %d", transOnly)
	t.Logf("  BOTH ERR (residual unknown)   = %d", residual)
	t.Logf("  first 60 residuals: %v", residualList)

	// Same question for the IP shape: which codepoints make "127.0.0.1" out of a
	// separated digit string, under the production gate.
	mapped := 0
	var mappedList []string
	for cp := rune(0x3000); cp <= 0x3002; cp++ {
		_ = cp
	}
	for _, ins := range []rune{0x3002, 0xFF0E, 0x2024, 0xFE52, 0xFF61} {
		host := "127" + string(ins) + "0" + string(ins) + "0" + string(ins) + "1"
		var allowed bool
		r123Gate(&allowed, AssetGateInput{Domain: host})
		if !allowed {
			mapped++
		}
		mappedList = append(mappedList, fmt.Sprintf("U+%04X blocked=%v", ins, !allowed))
	}
	t.Logf("dot-substitute forms -> %v", mappedList)
	_ = lookOnly
	_ = lookOnlyList
}

// ---------------------------------------------------------------------------
// A3. Live accept criterion for the residual class, BOUNDED.
// ---------------------------------------------------------------------------

func TestR131AAcceptResidual(t *testing.T) {
	port, drain, hits := r131AcceptListener(t)

	// Controls first: if the harness cannot reproduce a KNOWN reachable row, its
	// "unreachable" verdicts are worthless (R89 instrument-error lesson).
	controls := []struct {
		name, host string
		want       bool
	}{
		{"CTRL plain localhost", "localhost", true},
		{"CTRL ZWJ (R123 fixed)", "local\u200dhost", true},
		{"CTRL ZWNJ (R123 fixed)", "local\u200chost", true},
		{"CTRL ZWSP (F165)", "local\u200bhost", true},
		{"CTRL fullwidth digits", "\uff11\uff12\uff17.\uff10.\uff10.\uff11", true},
		{"CTRL does-not-exist", "r131-nope-zzz.invalid", false},
	}
	for _, c := range controls {
		ok, es := r131ClientAccept(port, c.host, drain, hits)
		verdict := "ok"
		if ok != c.want {
			verdict = "HARNESS-MISMATCH"
		}
		t.Logf("%-34s host=%-30q accept=%-5v err=%q %s", c.name, c.host, ok, es, verdict)
	}

	// Residual candidates: characters UTS#46 (either profile) refuses, so the
	// gate's two levels both give up and keep the raw name. Does the OS resolver
	// still fold them away? Bounded list, each with a hard 3s client timeout.
	residuals := []struct{ name, host string }{
		{"NBSP U+00A0", "local\u00a0host"},
		{"ideographic space U+3000", "local\u3000host"},
		{"RTL override U+202E", "local\u202ehost"},
		{"combining grave U+0300", "local\u0300host"},
		{"cyrillic a U+0430", "loc\u0430lhost"},
		{"cyrillic in 127 U+0457", "\u045727.0.0.1"},
		{"soft hyphen U+00AD", "local\u00adhost"},
		{"BOM U+FEFF", "\ufeff127.0.0.1"},
		{"modifier apostrophe U+02BC", "local\u02bchost"},
		{"word joiner U+2060", "local\u2060host"},
		{"U+180E mongolian vowel sep", "local\u180ehost"},
		{"U+FE00 vs1", "local\ufe00host"},
		{"U+034F combining grapheme joiner", "local\u034fhost"},
		{"U+115F hangul filler", "local\u115fhost"},
		{"U+1160 hangul jungseong filler", "local\u1160host"},
		{"U+FFF9 interlinear annot", "local\ufff9host"},
		{"U+1D173 musical symbol", "local\U0001d173host"},
		{"U+E0001 tag", "local\U000e0001host"},
		{"U+E0020 tag space", "local\U000e0020host"},
		{"trailing NBSP on IP", "127.0.0.1\u00a0"},
		{"leading NBSP on IP", "\u00a0127.0.0.1"},
		{"ZWJ at label boundary", "local\u200d.host"},
		{"ZWNJ at label boundary", "local\u200c.host"},
	}
	for _, r := range residuals {
		ok, es := r131ClientAccept(port, r.host, drain, hits)
		var allowed bool
		r123Gate(&allowed, AssetGateInput{Domain: r.host})
		verdict := "unreachable here"
		if ok && allowed {
			verdict = "** LIVE GAP **"
		} else if ok && !allowed {
			verdict = "blocked (fine)"
		}
		t.Logf("%-34s host=%-30q gate.allowed=%-5v accept=%-5v err=%q -> %s",
			r.name, r.host, allowed, ok, es, verdict)
	}
}

// ---------------------------------------------------------------------------
// B. Self-audit of gateHostFormCandidates / gateResolverIDNAASCII.
// ---------------------------------------------------------------------------

func TestR131BSelfAudit(t *testing.T) {
	// B1: can it ever emit an empty-string candidate?
	empties := 0
	probe := []string{
		"\u00ad", "\u200b", "\u200c", "\u200d", "\ufeff", "\u3000", "\u00a0",
		" ", ".", "..", "\u3002", "\uff0e", "-", "\u200d\u200c\u200b",
		strings.Repeat("\u200d", 63), strings.Repeat("a", 63) + "\u200d",
	}
	for _, h := range probe {
		cands := gateHostFormCandidates(h)
		for _, c := range cands {
			if c == "" {
				empties++
				t.Errorf("B1: empty candidate emitted for host %q", h)
			}
		}
		t.Logf("B1 host=%-30q -> cands=%q canonical=%q idna=%q resolver=%q",
			h, cands, canonicalGateHost(h), gateIDNAASCII(h), gateResolverIDNAASCII(h))
	}
	if empties == 0 {
		t.Logf("B1: no empty candidate in %d hosts (OK)", len(probe))
	}

	// B2: does the candidate builder change verdicts for legitimate IDNs? These
	// MUST stay allowed (防误杀). If any of these flips to blocked, the tenth
	// batch over-blocked.
	legit := []string{
		"example.com", "example.com.", "www.example.com",
		"mylocalhost.com", "localhost.com", "notlocalhost.org",
		"xn--e1afmkfd.xn--p1ai", "xn--fsqu00a.xn--0zwm56d",
		"stra\u00dfe.de",            // ß (deviation under transitional)
		"\u03c2.gr",                 // final sigma
		"\u4f8b\u5b50.\u6d4b\u8bd5", // 例子.测试
		"dead.beef", "8.8.8.8", "1.1.1.1",
		"10.0.0.1", "192.168.1.1", "172.16.0.1",
		"198.51.100.7", "203.0.113.9",
		"2001:db8::1", "2606:4700::1111", "fe00::1", "fec0::1",
		// R131 修正：内置规则里有 fuzzy_domain ".gov" / ".gov.cn" / ".edu" / ".edu.cn"
		// （刻意拦政府部门与教育机构），所以 "mysite.gov" / "school.edu" 命中是**规则预期**，
		// 不是误杀。原先把它们列进 legit 是探针自身的清单错误。改用不在内置规则里的 TLD。
		"gov.example.com", "mysite.example.org", "school.example.net",
		"a.b.c.d.example", strings.Repeat("a", 60) + ".com",
		"example.com.", "ex-ample.com", "example.co.uk",
		"under_score.example.com", "127.0.0.1.example.com",
		"sub.localhost.example.com",
	}
	var killed []string
	for _, h := range legit {
		var allowed bool
		r123Gate(&allowed, AssetGateInput{Domain: h})
		if !allowed {
			killed = append(killed, h)
			t.Errorf("B2 FALSE KILL: legitimate %q is now blocked", h)
		}
	}
	t.Logf("B2: %d legitimate hosts checked, false kills = %d %v", len(legit), len(killed), killed)

	// B3: `seen` dedup fidelity. It is a byte-exact map, so case/Unicode variants
	// are NOT deduped -- verify that cannot hide a form (only extra work).
	dupCases := []string{"localhost", "LOCALHOST", "LocalHost", "local\u200dhost", "LOCAL\u200dHOST"}
	for _, h := range dupCases {
		cands := gateHostFormCandidates(h)
		seen := map[string]int{}
		for _, c := range cands {
			seen[c]++
		}
		for c, n := range seen {
			if n > 1 {
				t.Errorf("B3: duplicate candidate %q x%d for host %q", c, n, h)
			}
		}
		// idempotency: feeding a candidate back must not grow the set unboundedly
		second := gateHostFormCandidates(canonicalGateHost(h))
		t.Logf("B3 host=%-30q cands=%q | canonical->cands=%q", h, cands, second)
	}

	// B4: does the resolver layer ever fire for a pure-ASCII host (it must not:
	// that would change every existing ASCII verdict)?
	for _, h := range []string{"localhost", "127.0.0.1", "example.com", "0x0x1", "256.0.0.1"} {
		if got := gateResolverIDNAASCII(h); got != "" {
			t.Errorf("B4: resolver layer fired for ASCII host %q -> %q", h, got)
		}
	}

	// B5: order sensitivity -- canonicalGateHost must be stable under repeated
	// application (else gateHostEqual could compare two different normal forms).
	for _, h := range append(append([]string{}, legit...), probe...) {
		one := canonicalGateHost(h)
		two := canonicalGateHost(one)
		if one != two {
			t.Logf("B5 NOT-IDEMPOTENT %q: once=%q twice=%q", h, one, two)
		}
	}
}

// ---------------------------------------------------------------------------
// D. Other obfuscation dimensions: port, userinfo, fragment, backslash, CRLF,
// over-long host. Gate verdict + what the client would dial (capture only).
// ---------------------------------------------------------------------------

func r131DialCapture(rawURL string) (string, string) {
	var addr string
	tr := &http.Transport{
		Proxy: nil,
		DialContext: func(ctx context.Context, network, a string) (net.Conn, error) {
			addr = a
			return nil, fmt.Errorf("r131-capture")
		},
	}
	req, err := http.NewRequest("GET", rawURL, nil)
	if err != nil {
		return "", "newrequest: " + err.Error()
	}
	cl := &http.Client{Transport: tr, Timeout: 2 * time.Second}
	_, _ = cl.Do(req)
	if addr == "" {
		return "", "no dial attempt"
	}
	return addr, ""
}

func TestR131DObfuscation(t *testing.T) {
	type row struct{ name, url string }
	rows := []row{
		{"port 0", "http://127.0.0.1:0/"},
		{"port 65536", "http://127.0.0.1:65536/"},
		{"port 99999999", "http://127.0.0.1:99999999/"},
		{"port negative", "http://127.0.0.1:-1/"},
		{"port empty colon", "http://127.0.0.1:/"},
		{"userinfo then loopback", "http://127.0.0.1@evil.com/"},
		{"loopback as userinfo", "http://evil.com@127.0.0.1/"},
		{"empty userinfo", "http://@127.0.0.1/"},
		{"multi @", "http://a@b@127.0.0.1/"},
		{"multi @ reversed", "http://127.0.0.1@a@evil.com/"},
		{"fragment then host", "http://evil.com#@127.0.0.1/"},
		{"fragment after host", "http://127.0.0.1#@evil.com/"},
		{"query then host", "http://evil.com?@127.0.0.1/"},
		{"backslash host", "http://evil.com\\@127.0.0.1/"},
		{"backslash path", "http://127.0.0.1\\/"},
		{"backslash scheme", "http:\\\\127.0.0.1\\"},
		{"CRLF in host", "http://127.0.0.1%0d%0aX/"},
		{"CRLF raw", "http://127.0.0.1\r\nX/"},
		{"tab in host", "http://127.0.0.1\t/"},
		{"space in host", "http://127.0.0.1 /"},
		{"overlong host 254", "http://" + strings.Repeat("a", 250) + ".com/"},
		{"overlong host 4096", "http://" + strings.Repeat("a", 4090) + ".com/"},
		{"overlong label 64", "http://" + strings.Repeat("a", 64) + ".localhost/"},
		{"overlong + localhost tail", "http://" + strings.Repeat("a", 250) + ".localhost/"},
		{"scheme-relative", "//127.0.0.1/"},
		{"no authority", "http:/127.0.0.1/"},
		{"triple slash", "http:///127.0.0.1/"},
		{"empty host with port", "http://:80/"},
		{"bracket v4", "http://[127.0.0.1]/"},
		{"bracket v6 zone", "http://[::1%25eth0]/"},
		{"ipv6 upper", "http://[FE80::1]/"},
		{"userinfo with colon", "http://u:p@127.0.0.1/"},
		{"userinfo percent", "http://u%40x@127.0.0.1/"},
		{"NFD localhost", "http://local\u0068ost./"},
		{"ideographic full stop join", "http://127\uff0e0\uff0e0\uff0e1:0/"},
	}
	for _, r := range rows {
		var allowed bool
		r123Gate(&allowed, AssetGateInput{URL: r.url})
		addr, derr := r131DialCapture(r.url)
		t.Logf("%-26s allowed=%-5v dial=%-30q err=%q url=%q", r.name, allowed, addr, derr, r.url)
	}

	// Input-level: the same shapes via the Domain field instead of URL.
	domainRows := []string{
		"127.0.0.1:0", "127.0.0.1:65536", "127.0.0.1:", "127.0.0.1:",
		"[::1]:0", "localhost:0", "127.0.0.1 ", " 127.0.0.1",
		"127.0.0.1\x00", "127.0.0.1%00",
	}
	for _, d := range domainRows {
		var allowed bool
		r123Gate(&allowed, AssetGateInput{Domain: d})
		t.Logf("Domain %-20q allowed=%-5v canonical=%q", d, allowed, canonicalGateHost(d))
	}
}

// ---------------------------------------------------------------------------
// A4. IPv6-shaped residuals: does the IDNA layer interact with the address
// rules (the tenth batch touched NormalizeURIHostIP's entry)?
// ---------------------------------------------------------------------------

func TestR131AIPv6Interaction(t *testing.T) {
	forms := []string{
		"::", "::1", "0:0:0:0:0:0:0:0", "0:0:0:0:0:0:0:1", "::0.0.0.0",
		"::ffff:127.0.0.1", "::ffff:0:0", "::127.0.0.1", "::7f00:1",
		"fe80::1", "fe80::1%eth0", "febf::1", "fec0::1", "fe00::1",
		"ff01::1", "ff02::1", "224.0.0.1", "0.0.0.0", "0.0.0.0%", "%.0.0.0.0",
		"127.0.0.1\u200d", "\u200d127.0.0.1",
		"[\uff1a\uff1a1]", // fullwidth colons
		"\uff1a\uff1a1",
	}
	for _, h := range forms {
		var allowed bool
		r123Gate(&allowed, AssetGateInput{Domain: h})
		ip, lit, ok := NormalizeURIHostIP(h)
		ipStr := "nil"
		if ip != nil {
			ipStr = ip.String()
		}
		t.Logf("IPv6 /* %-26q allowed=%-5v normalize=(ip=%s lit=%q ok=%v) canonical=%q",
			h, allowed, ipStr, lit, ok, canonicalGateHost(h))
	}
}

var _ = sort.Strings
var _ = url.Parse
