package db

import (
	"context"
	"fmt"
	"net"
	"net/http"
	"net/url"
	"testing"
	"time"

	"golang.org/x/net/idna"
)

// R123 focused probe: identical-looking rows must be told apart, so every value
// is printed with %q (invisible code points become \uXXXX). A row that *looks*
// like "localhost" may actually carry a zero-width joiner, and that difference
// decides whether the dialer's name is resolvable at all.
func TestR123EscapedDialTruth(t *testing.T) {
	forms := []struct{ name, host string }{
		{"ZWJ U+200D", "local\u200dhost"},
		{"ZWSP U+200B (F165 covered)", "local\u200bhost"},
		{"NBSP U+00A0", "local\u00a0host"},
		{"U+3000", "local\u3000host"},
		{"plain localhost (control)", "localhost"},
		{"RTL U+202E", "local\u202ehost"},
		{"combining grave", "local\u0300host"},
		{"cyrillic a", "loc\u0430lhost"},
	}
	for _, f := range forms {
		raw := "http://" + f.host + "/"
		// What the client actually hands the resolver (canonicalAddr -> idnaASCII).
		dial, derr := r123DialAddrEscaped(raw)
		// What the gate does with the same host string.
		c := gateIDNAASCII(f.host)
		// Would the resolver resolve the name the dialer received?
		dialHost := ""
		if dial != "" {
			if h, _, err := net.SplitHostPort(dial); err == nil {
				dialHost = h
			}
		}
		var resolved []string
		var rerr string
		if dialHost != "" {
			addrs, err := net.LookupHost(dialHost)
			if err != nil {
				rerr = err.Error()
			} else {
				resolved = addrs
			}
		}
		var allowed bool
		r123Gate(&allowed, AssetGateInput{Domain: f.host})

		t.Logf("%-28s host=%q", f.name, f.host)
		t.Logf("%-28s   gate.mapped=%q gate.allowed=%v", "", c, allowed)
		t.Logf("%-28s   dial=%q dialerr=%q", "", dial, derr)
		t.Logf("%-28s   resolver(%q) -> %v err=%q", "", dialHost, resolved, rerr)
	}
}

func r123DialAddrEscaped(rawURL string) (addr string, err error) {
	u, perr := url.Parse(rawURL)
	if perr != nil {
		return "", perr
	}
	_ = u
	tr := &http.Transport{
		Proxy: nil,
		DialContext: func(ctx context.Context, network, a string) (net.Conn, error) {
			addr = a
			return nil, fmt.Errorf("r123-capture")
		},
	}
	req, rerr := http.NewRequest("GET", rawURL, nil)
	if rerr != nil {
		return "", rerr
	}
	c := &http.Client{Transport: tr, Timeout: 2 * time.Second}
	_, _ = c.Do(req)
	if addr == "" {
		return "", fmt.Errorf("no dial attempt")
	}
	return addr, nil
}

// TestR123ResolverNameShapes checks, per candidate name, whether the *resolver*
// turns it into a loopback address. No outbound request is made: LookupHost is
// local name resolution only, and the environment's proxy cannot be reached
// through it (Go's resolver does not use HTTP proxies).
func TestR123ResolverNameShapes(t *testing.T) {
	names := []string{
		"localhost", "LOCALHOST", "localhost.",
		"local\u200dhost", "local\u200bhost", "local\u00a0host",
		"local\u3000host", "local\u202ehost", "local\u0300host",
		"loc\u0430lhost", "localhost\u3002",
		"foo.localhost", "localhost..",
	}
	for _, n := range names {
		addrs, err := net.LookupHost(n)
		es := ""
		if err != nil {
			es = err.Error()
			if len(es) > 70 {
				es = es[:70]
			}
		}
		t.Logf("LookupHost(%q) -> %v  err=%q", n, addrs, es)
	}
	// idna.Lookup verdict per name, to separate "the gate maps it" from
	// "the resolver happens to accept it".
	for _, n := range names {
		out, err := idna.Lookup.ToASCII(n)
		es := ""
		if err != nil {
			es = err.Error()
		}
		t.Logf("idna.Lookup(%q) -> %q err=%q", n, out, es)
	}
}
