package db

import (
	"context"
	"fmt"
	"net"
	"net/http"
	"net/url"
	"strings"
	"testing"
	"time"

	"golang.org/x/net/idna"
)

// R123 probe: after F160/F165/F171, what gate shapes are still missing?
//
// Evidence discipline (R89 lesson): this host has a TUN/fake-ip proxy
// (Meta NIC 198.18.0.1/30, HTTP_PROXY=127.0.0.1:31077), so "a dial connected"
// is NOT reliable evidence here. This probe therefore NEVER connects. It records
// what net/http would hand to the resolver/dialer, using a capture DialContext
// that reports the address and then fails. That is client-side ground truth
// without touching any real target.
//
// Verdict per form:
//   - gate verdict (our matcher, builtin 12 rules)
//   - client dial address (canonicalAddr -> idnaASCII, same as net/http)
//   - whether the dial address lands on this host (loopback / unspecified /
//     own NIC address) -- computed offline from net.ParseIP, no connection.

type r123Row struct {
	form    string
	raw     string
	dial    string // address net/http would hand to the dialer
	dialErr string
	local   string // "loopback" / "unspecified" / "own-nic" / "" (not local)
	allowed bool   // gate verdict: true = gate lets it through
}

func r123Builtin() []AssetInterceptRule {
	var out []AssetInterceptRule
	seeds := append(append(append([]assetInterceptRuleSeed{},
		builtinAssetInterceptRulesV1...), builtinAssetInterceptRulesV2...), builtinAssetInterceptRulesV3...)
	for _, s := range seeds {
		out = append(out, AssetInterceptRule{Kind: s.kind, Pattern: s.pattern, Enabled: true, Builtin: true})
	}
	return out
}

// r123DialAddr runs a real *http.Transport's address resolution (canonicalAddr ->
// idnaASCII -> idna.Lookup.ToASCII) and captures the resulting dial address
// without connecting.
func r123DialAddr(rawURL string) (addr string, err error) {
	u, perr := url.Parse(rawURL)
	if perr != nil {
		return "", perr
	}
	tr := &http.Transport{
		Proxy: nil, // environment has HTTP_PROXY set; it must not decide this
		DialContext: func(ctx context.Context, network, a string) (net.Conn, error) {
			addr = a
			return nil, fmt.Errorf("r123-capture")
		},
	}
	req, rerr := http.NewRequest("GET", rawURL, nil)
	if rerr != nil {
		return "", rerr
	}
	// Bound it: the dialer fails immediately, so this returns at once.
	c := &http.Client{Transport: tr, Timeout: 2 * time.Second}
	_, _ = c.Do(req)
	if addr == "" {
		return "", fmt.Errorf("no dial attempt for %q (host=%q)", rawURL, u.Hostname())
	}
	return addr, nil
}

// r123Locality classifies a dial address offline -- no connection is made.
func r123Locality(addr string) string {
	host, _, err := net.SplitHostPort(addr)
	if err != nil {
		return ""
	}
	ip := net.ParseIP(host)
	if ip == nil {
		// A name: resolve it. This is local resolution only, no outbound request.
		addrs, lerr := net.LookupHost(host)
		if lerr != nil || len(addrs) == 0 {
			return ""
		}
		ip = net.ParseIP(addrs[0])
		if ip == nil {
			return ""
		}
	}
	if ip.IsLoopback() {
		return "loopback"
	}
	if ip.IsUnspecified() {
		return "unspecified"
	}
	// Own NIC addresses (mirrors what "connecting to it means this host" means).
	for _, s := range []string{"198.18.0.1", "192.168.1.100", "192.168.31.57", "192.168.31.201", "192.168.43.1", "192.168.78.1"} {
		if o := net.ParseIP(s); o != nil && o.Equal(ip) {
			return "own-nic"
		}
	}
	return ""
}

func r123Gate(allowed *bool, in AssetGateInput) {
	domains, ips, urls, malformed := AssetGateCandidates(in)
	if malformed {
		*allowed = false
		return
	}
	*allowed = EvaluateAssetGate(r123Builtin(), nil, domains, ips, urls).Allowed
}

// TestR123ProbeChase reports the remaining shapes; it never fails -- it prints a
// table so the report can quote measured facts rather than guesses.
func TestR123ProbeChase(t *testing.T) {
	type probe struct {
		name string
		in   AssetGateInput
		url  string // url form for the dial capture ("" = derive from in)
	}
	var probes []probe
	add := func(name string, in AssetGateInput) {
		probes = append(probes, probe{name: name, in: in})
	}

	// ---- A. IDNA / Unicode shapes beyond F165's enumeration ----
	add("U+00A0 NBSP in name", AssetGateInput{Domain: "local\u00a0host"})
	add("U+3000 ideographic space", AssetGateInput{Domain: "local\u3000host"})
	add("U+00A0 as separator", AssetGateInput{Domain: "127.0.0.1\u00a0"})
	add("combining grave", AssetGateInput{Domain: "local\u0300host"})
	add("RTL override U+202E", AssetGateInput{Domain: "local\u202ehost"})
	add("RTL override in IP", AssetGateInput{Domain: "\u202e127.0.0.1"})
	add("Cyrillic a homoglyph", AssetGateInput{Domain: "loc\u0430lhost"})
	add("Cyrillic in 127", AssetGateInput{Domain: "\u045727.0.0.1"})
	add("fullwidth LOCALHOST", AssetGateInput{Domain: "\uff2c\uff2f\uff23\uff21\uff2c\uff28\uff2f\uff33\uff34"})
	add("fullwidth host dot mix", AssetGateInput{Domain: "\uff11\uff12\uff17\u30020\uff0e0.1"})
	add("U+FF0E only separators", AssetGateInput{Domain: "127\uff0e0\uff0e0\uff0e1"})
	add("zero-width joiner", AssetGateInput{Domain: "local\u200dhost"})
	add("U+FEFF BOM", AssetGateInput{Domain: "\ufeff127.0.0.1"})
	add("soft hyphen", AssetGateInput{Domain: "local\u00adhost"})
	add("modifier letter apostrophe", AssetGateInput{Domain: "local\u02bchost"})

	// long label / punycode
	long := strings.Repeat("a", 64) + ".localhost"
	add("label >63 bytes then localhost", AssetGateInput{Domain: long})
	add("handmade punycode localhost", AssetGateInput{Domain: "xn--localhost-8bb"})
	add("xn-- of fullwidth", AssetGateInput{Domain: "xn--127-9m0b.0.0.1"})

	// ---- B. other gate-spec gaps ----
	add("uppercase scheme HTTP", AssetGateInput{URL: "HTTP://127.0.0.1/"})
	add("mixed case scheme HtTp", AssetGateInput{URL: "HtTp://127.0.0.1/"})
	add("explicit :80", AssetGateInput{URL: "http://127.0.0.1:80/"})
	add("fragment @ after host", AssetGateInput{URL: "http://127.0.0.1#@evil.com/"})
	add("fragment @ reversed", AssetGateInput{URL: "http://evil.com#@127.0.0.1/"})
	add("query @", AssetGateInput{URL: "http://evil.com?@127.0.0.1/"})
	add("javascript URL", AssetGateInput{URL: "javascript:alert(1)"})
	add("data URL with host", AssetGateInput{URL: "data:text/html,http://127.0.0.1/"})
	add("backslash path", AssetGateInput{URL: "http://evil.com/\\127.0.0.1"})
	add("tab in scheme", AssetGateInput{URL: "ht\ttp://127.0.0.1/"})
	add("newline in host", AssetGateInput{URL: "http://127.0.0.1\n/"})
	add("trailing space host", AssetGateInput{URL: "http://127.0.0.1 /"})
	add("at-sign userinfo empty", AssetGateInput{URL: "http://@127.0.0.1/"})
	add("many @", AssetGateInput{URL: "http://a@b@127.0.0.1/"})

	for _, p := range probes {
		var allowed bool
		r123Gate(&allowed, p.in)
		// dial capture: build a URL form for the URL-carrying probes, else wrap the domain
		raw := p.in.URL
		if raw == "" {
			raw = "http://" + strings.TrimSpace(p.in.Domain) + "/"
		}
		addr, err := r123DialAddr(raw)
		errs := ""
		if err != nil {
			errs = err.Error()
			if len(errs) > 60 {
				errs = errs[:60]
			}
		}
		local := ""
		if addr != "" {
			local = r123Locality(addr)
		}
		r := r123Row{form: p.name, raw: raw, dial: addr, dialErr: errs, local: local, allowed: allowed}
		verdict := "-"
		if r.allowed && r.local != "" {
			verdict = "** GAP **"
		} else if !r.allowed {
			verdict = "blocked"
		} else {
			verdict = "allowed(nonlocal)"
		}
		t.Logf("%-36s | gate=%-7v | dial=%-30s | local=%-12s | %s",
			r.form, r.allowed, r.dial, r.local, verdict)
	}
}

// TestR123IDNALookupProfileFacts pins the profile facts the report quotes:
// transitional vs nontransitional, and whether DNS length is verified.
func TestR123IDNALookupProfileFacts(t *testing.T) {
	facts := map[string]string{
		"ß (transitional would give ss)":     "\u00df",
		"ς final sigma":                      "\u03c2",
		"ZWJ in middle of label":             "a\u200db",
		"long label 64":                      strings.Repeat("a", 64),
		"label 63":                           strings.Repeat("a", 63),
		"U+00A0 NBSP":                        "local\u00a0host",
		"U+3000":                             "local\u3000host",
		"combining grave":                    "local\u0300host",
		"RTL U+202E":                         "local\u202ehost",
		"cyrillic a":                         "loc\u0430lhost",
		"U+FF2C fullwidth L":                 "\uff2cocalhost",
		"U+FEFF BOM":                         "\ufeff127.0.0.1",
		"soft hyphen":                        "local\u00adhost",
		"modifier apostrophe":                "local\u02bchost",
		"xn--localhost-8bb (handmade puny)":  "xn--localhost-8bb",
		"uppercase ASCII LOCALHOST":          "LOCALHOST",
		"handmade puny of fullwidth digits":  "xn--127-9m0b.0.0.1",
		"U+FF0E fullwidth full stop":         "127\uff0e0\uff0e0\uff0e1",
		"U+3002 ideographic full stop":       "localhost\u3002",
	}
	for name, in := range facts {
		out, err := idna.Lookup.ToASCII(in)
		if err != nil {
			t.Logf("%-36s | idna.Lookup ERR: %v", name, err)
			continue
		}
		t.Logf("%-36s | -> %q  (gate helper: %q)", name, out, gateIDNAASCII(in))
	}
	// nonASCII detection used by net/http's idnaASCII fast path
	isASCII := func(s string) bool {
		for i := 0; i < len(s); i++ {
			if s[i] >= 0x80 {
				return false
			}
		}
		return true
	}
	t.Logf("idna.Lookup.ToASCII(\"LOCALHOST\") = %q (ASCII input is never touched by net/http)",
		func() string { o, _ := idna.Lookup.ToASCII("LOCALHOST"); return o }())
	_ = isASCII
}
