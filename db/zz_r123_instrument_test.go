package db

import (
	"net"
	"testing"

	"golang.org/x/net/idna"
)

// R123 instrument validation + ZWJ determination.
//
// Before claiming "the client reaches loopback through an unmapped name", two
// instrument hazards must be ruled out (R89 lesson -- this host has a TUN /
// fake-ip proxy, so a name that "resolves" may be the proxy answering):
//  1. Is DNS hijacked here (fake-ip: every name -> 198.18.x.x)? A control name
//     that must NOT resolve proves the resolver is answering honestly.
//  2. Is the OS resolver applying its own UTS#46 mapping (transitional) on top of
//     Go's nontransitional idna.Lookup? A global strip test on a *different* name
//     separates "localhost-specific quirk" from "resolver strips the character".
func TestR123InstrumentValidation(t *testing.T) {
	// --- hazard 1: fake-ip DNS hijack control ---
	controls := []string{
		"r123-does-not-exist-zzz.invalid",
		"this-name-must-fail-r123.example",
	}
	for _, c := range controls {
		addrs, err := net.LookupHost(c)
		t.Logf("CONTROL LookupHost(%q) -> %v err=%v", c, addrs, err)
	}

	// --- hazard 2: does the resolver strip the joiner globally? ---
	// If "<zwj> removed" is a global property of the resolver, then inserting the
	// joiner into a real, unrelated domain must yield that domain's real answers.
	pairs := []struct{ name, host string }{
		{"baseline example.com", "example.com"},
		{"with ZWJ inserted", "exa\u200dmple.com"},
		{"with ZWNJ inserted", "exa\u200cmple.com"},
		{"with ZWSP inserted", "exa\u200bmple.com"},
		{"control different name", "exaXmple.com"},
		{"baseline localhost", "localhost"},
		{"localhost with ZWJ", "local\u200dhost"},
		{"localhost with ZWNJ", "local\u200chost"},
		{"localhost with ZWSP", "local\u200bhost"},
		{"localhost with NBSP", "local\u00a0host"},
	}
	for _, p := range pairs {
		addrs, err := net.LookupHost(p.host)
		msg := ""
		if err != nil {
			msg = err.Error()
		}
		t.Logf("RESOLVE %-24s host=%q -> %v err=%s", p.name, p.host, addrs, msg)
	}

	// --- idna verdicts for the two deviation joiners vs the F165-covered ZWSP ---
	for _, h := range []string{"local\u200bhost", "local\u200chost", "local\u200dhost", "exa\u200dmple.com"} {
		out, err := idna.Lookup.ToASCII(h)
		t.Logf("IDNA host=%q -> %q err=%v", h, out, err)
	}
	// transitional comparison (Go's Lookup is nontransitional; transitional would
	// drop the deviation joiners to nothing).
	for _, h := range []string{"local\u200chost", "local\u200dhost", "exa\u200dmple.com"} {
		out, err := idna.New(idna.MapForLookup(), idna.Transitional(true)).ToASCII(h)
		t.Logf("IDNA-transitional host=%q -> %q err=%v", h, out, err)
	}
}
