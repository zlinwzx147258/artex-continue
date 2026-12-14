package db

import (
	"fmt"
	"net"
	"net/http"
	"strings"
	"testing"
	"time"

	"golang.org/x/net/idna"
)

// r123TransitionalFallback is the candidate fix, evaluated here BEFORE touching
// production code: when the nontransitional profile (what net/http's idnaASCII
// uses) refuses a host, the OS resolver on this host still applies the
// *transitional* mapping. A gate that only knows the nontransitional profile
// therefore cannot see the name the resolver will actually use.
func r123TransitionalFallback(host string) string {
	for i := 0; i < len(host); i++ {
		if host[i] < 0x80 {
			continue
		}
		if a, err := idna.Lookup.ToASCII(host); err == nil {
			return a
		}
		// The client's own IDNA refused it, so net/http passes the raw string to
		// the resolver; fall back to the mapping the resolver applies.
		if a, err := idna.New(idna.MapForLookup(), idna.Transitional(true)).ToASCII(host); err == nil {
			return a
		}
		return host
	}
	return host
}

// TestR123TransitionalFallbackSafety checks the candidate fix on BOTH sides:
// every shape the resolver actually maps to loopback must be caught, and every
// F165 must-allow entry must stay allowed.
func TestR123TransitionalFallbackSafety(t *testing.T) {
	ln, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	defer ln.Close()
	port := ln.Addr().(*net.TCPAddr).Port
	accepted := make(chan string, 32)
	go func() {
		for {
			c, aerr := ln.Accept()
			if aerr != nil {
				return
			}
			accepted <- "hit"
			c.Close()
		}
	}()

	// reachableHere reports whether a REAL local listener accepted a connection
	// for this host (the R89 criterion; cannot be forged by the proxy).
	reachableHere := func(host string) bool {
		for len(accepted) > 0 {
			<-accepted
		}
		tr := &http.Transport{Proxy: nil}
		cl := &http.Client{Transport: tr, Timeout: 3 * time.Second}
		resp, gerr := cl.Get(fmt.Sprintf("http://%s:%d/r123", host, port))
		if resp != nil {
			resp.Body.Close()
		}
		_ = gerr
		time.Sleep(120 * time.Millisecond)
		select {
		case <-accepted:
			return true
		default:
			return false
		}
	}

	// gateVerdict runs the real gate with a candidate mapper swapped in.
	gateVerdict := func(host string, mapper func(string) string) bool {
		mapped := mapper(host)
		domains := []string{host}
		if mapped != host {
			domains = append(domains, mapped)
		}
		ips := assetDomainIPCandidates(mapped)
		return EvaluateAssetGate(r123Builtin(), nil, domains, ips, nil).Allowed
	}
	cur := func(h string) string { return gateIDNAASCII(h) }

	rows := []struct{ name, host string }{
		// residual gap candidates
		{"ZWJ U+200D", "local\u200dhost"},
		{"ZWNJ U+200C", "local\u200chost"},
		{"ZWJ in FQDN-ish", "local\u200dhost."},
		{"ZWJ + fullwidth digits", "\uff11\uff12\uff17\u200d.0.0.1"},
		// F165 must-allow entries (must NOT become blocked)
		{"F165 allow: NBSP", "local\u00a0host"},
		{"F165 allow: arabic-indic digits", "\u0661\u0662\u0667.0.0.1"},
		{"F165 allow: 0x0x1", "0x0x1"},
		{"F165 allow: zone %", "127.0.0.1%"},
		{"F165 allow: localhost..", "localhost.."},
		{"F165 allow: example.com", "example.com"},
		{"F165 allow: 例子.测试", "\u4f8b\u5b50.\u6d4b\u8bd5"},
		{"F165 allow: xn-- punycode", "xn--e1afmkfd.xn--p1ai"},
		{"F165 allow: mylocalhost.com", "mylocalhost.com"},
		{"F165 allow: dead.beef", "dead.beef"},
		{"F165 allow: 10.0.0.1", "10.0.0.1"},
		{"F165 allow: 198.51.100.7", "198.51.100.7"},
		{"F165 allow: 2606:4700::1111", "2606:4700::1111"},
		{"F165 allow: foo.localhost", "foo.localhost"},
		// legitimate IDN with deviation chars (ß / ς): must not change verdict
		{"legit IDN straße.de", "stra\u00dfe.de"},
		{"legit IDN ς", "\u03c2.gr"},
	}
	for _, r := range rows {
		reach := reachableHere(r.host)
		curAllowed := gateVerdict(r.host, cur)
		newAllowed := gateVerdict(r.host, r123TransitionalFallback)
		crit := ""
		if reach && newAllowed {
			crit = "REGRESSION: still allowed but reachable"
		}
		if !reach && curAllowed && !newAllowed {
			crit = "FALSE KILL: now blocked but unreachable here"
		}
		if reach && !newAllowed {
			crit = "now blocked (was gap)"
		}
		t.Logf("%-34s host=%-28q reachable=%-5v cur=%-5v new=%-5v %s",
			r.name, r.host, reach, curAllowed, newAllowed, crit)
	}

	// mapping comparison table for the report
	t.Logf("--- mapping: cur (nontransitional) vs transitional fallback ---")
	for _, r := range rows {
		c := cur(r.host)
		n := r123TransitionalFallback(r.host)
		if c != n {
			t.Logf("DIFF %-28q cur=%-24q new=%q", r.host, c, n)
		}
	}
	_ = strings.TrimSpace
}
