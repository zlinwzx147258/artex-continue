// Package safedial is the one place that decides whether an outbound connection
// may leave the process, and the one place every egress path hooks that decision
// into its dialer.
//
// Why a shared package (F196/R155): notify had the only dial guard in the tree
// (blockInternalDial). Every other outbound path — WebFetch, the HTTP MCP
// transports, the LLM providers, the custom "http" tool — dialed with
// http.DefaultTransport or a bare clone of it, i.e. with no guard at all. R155
// measured exactly that against a local listener: loopback accept=1 and the
// server-side endpoints (POST /mcp, /v1/messages, /chat/completions) were in fact
// reached. A guard that only lives in the package that happened to need it first
// cannot protect the others; the classification has to be shared, or every new
// egress path silently starts unguarded.
//
// R155's own limitation is respected: this is a guard on the DIAL, and the
// judgement of whether a guard exists is "does the local listener accept the
// connection" (R89) — not a claim that any particular path is exploitable. The
// classification is address-property based, so a future segment is covered by
// being of a refused kind rather than by being added to a list of literals.
package safedial

import (
	"fmt"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"os"
	"strings"
	"syscall"
	"time"
)

// Escape hatches / posture switches. Two, because the two questions are different:
// "which segments does this deployment legitimately need" and "does this path
// tolerate loopback at all".
const (
	// AllowSensitiveEnv turns the guard OFF entirely (every segment allowed).
	AllowSensitiveEnv = "ARTEX_EGRESS_ALLOW_SENSITIVE"
	// StrictEnv upgrades every guarded path from ModeSensitive to ModeStrict,
	// i.e. loopback is refused too. See ModeStrict for why it is not the default.
	StrictEnv = "ARTEX_EGRESS_STRICT"
)

// Mode selects how much of the local address space a dialer refuses.
type Mode int

const (
	// ModeSensitive refuses only the segments that no legitimate endpoint of
	// these paths occupies: link-local unicast (where every cloud metadata
	// service lives — 169.254.169.254 mints instance credentials), the
	// unspecified address (0.0.0.0/:: means "this host", so it reaches whatever
	// listens on loopback, and net/http's proxy handling does NOT skip it the way
	// it skips localhost), interface-local/unscoped multicast, and multicast.
	// Loopback and RFC1918 stay OPEN.
	//
	// That asymmetry is deliberate, and it is not laxity. F196 checked the live
	// deployment before choosing it: the model profile in use is
	// http://127.0.0.1:8787/api/v1 and the MCP row in use is
	// http://127.0.0.1:18788/mcp — both loopback, both intentional. A local model
	// gateway (ollama, vLLM, an in-house gateway) and a local MCP server are the
	// normal shape of those two paths, and RFC1918 is where a company gateway
	// naturally lives. Refusing them by default would take a working deployment
	// offline to close a hole that has nothing to do with them: the
	// credential-theft target is the metadata address, and that is link-local.
	//
	// Consequence, stated plainly because it is the honest limit of this fix:
	// R155's loopback probe still accepts under the default mode. What changed is
	// that the link-local/metadata/unspecified/multicast probe now refuses, and
	// that the decision is finally shared by all five paths instead of one.
	ModeSensitive Mode = iota

	// ModeStrict additionally refuses loopback, i.e. R155's exact probe target.
	// This is what notify keeps using for its OWN path, and it is right THERE: a
	// notification endpoint is one fixed public IM/webhook URL, never a local
	// service, and a delivery's failure text is echoed back through the
	// delivery-history API, which makes a loopback target a half-blind read
	// primitive (R82). The posture is per path, not global, because the two path
	// classes have different legitimate targets.
	ModeStrict
)

// Blocked reports whether ip must be refused in mode m.
//
// Each candidate form is judged and ANY hit refuses (OR semantics). This matters:
// an earlier notify implementation replaced the address with its recovered IPv4
// and judged only that, so every recovery DISCARDED the verdict on the original
// address — ::1 recovered to 0.0.0.1, which is neither loopback nor link-local,
// and the guard went from "refuse" to "allow". OR semantics can only tighten.
func Blocked(ip net.IP, m Mode) bool {
	if ip == nil {
		return true // unparseable target: refuse rather than guess
	}
	if blockedSegment(ip, m) {
		return true
	}
	if v4 := ip.To4(); v4 != nil {
		return blockedSegment(v4, m)
	}
	if embedded, ok := embeddedIPv4(ip); ok {
		return blockedSegment(embedded, m)
	}
	return false
}

// blockedSegment is the judgement for one concrete address.
func blockedSegment(ip net.IP, m Mode) bool {
	if ip.IsLinkLocalUnicast() || ip.IsLinkLocalMulticast() ||
		ip.IsInterfaceLocalMulticast() || ip.IsUnspecified() || ip.IsMulticast() {
		return true
	}
	if m == ModeStrict && ip.IsLoopback() {
		return true
	}
	return false
}

// embeddedIPv4 recovers an IPv4 address carried inside an IPv6 one.
//
// The test is a PREFIX condition, not "the last 4 bytes look like IPv4" — the
// latter rejects real global addresses such as 2001:db8:1:2:: (R82 pins that
// with a regression case). Recognised forms:
//
//	::/96            IPv4-compatible (RFC4291 deprecated, kernels still route it)
//	::ffff:0:0/96    IPv4-translated (RFC2765)
//	::ffff:0:0:0/96  the written-out form of the above
//	64:ff9b::/96     NAT64 well-known prefix (RFC6052)
//	2002::/16        6to4 (RFC3056; the embedded v4 is the relay's)
//
// ::ffff:a.b.c.d (v4-mapped) is absent because To4() already retires it.
func embeddedIPv4(ip net.IP) (net.IP, bool) {
	ip16 := ip.To16()
	if ip16 == nil || len(ip16) != 16 || ip.To4() != nil {
		return nil, false
	}
	group := func(i int) uint16 { return uint16(ip16[2*i])<<8 | uint16(ip16[2*i+1]) }
	switch {
	case group(0) == 0x0064 && group(1) == 0xff9b && isZeroPrefix(ip16[4:12], 8):
		return net.IPv4(ip16[12], ip16[13], ip16[14], ip16[15]), true
	case group(0) == 0x2002:
		return net.IPv4(ip16[2], ip16[3], ip16[4], ip16[5]), true
	case v4InLow32Prefix(ip16):
		return net.IPv4(ip16[12], ip16[13], ip16[14], ip16[15]), true
	}
	return nil, false
}

// v4InLow32Prefix reports whether the first 12 bytes are zeros plus at most one
// 0xffff group — i.e. a ::/32 reserved address whose low 32 bits are an IPv4.
func v4InLow32Prefix(ip16 []byte) bool {
	seenFFFF := false
	for i := 0; i < 12; i += 2 {
		hi, lo := ip16[i], ip16[i+1]
		switch {
		case hi == 0 && lo == 0: // any number of zero groups
		case hi == 0xff && lo == 0xff && !seenFFFF:
			seenFFFF = true
		default:
			return false
		}
	}
	return true
}

func isZeroPrefix(b []byte, n int) bool {
	if len(b) < n {
		return false
	}
	for _, c := range b[:n] {
		if c != 0 {
			return false
		}
	}
	return true
}

// AllowSensitive reports whether the operator disabled the guard.
func AllowSensitive() bool {
	return envBool(AllowSensitiveEnv)
}

// Posture returns ModeSensitive, upgraded to ModeStrict when the operator asked
// for it. Callers pass the mode their path's legitimate targets justify; this is
// the single place the global override applies.
func Posture() Mode {
	if envBool(StrictEnv) {
		return ModeStrict
	}
	return ModeSensitive
}

func envBool(key string) bool {
	v := strings.TrimSpace(os.Getenv(key))
	return v == "1" || strings.EqualFold(v, "true")
}

// Control returns a dialer Control hook that refuses target addresses per mode.
//
// Why the dial and not only the configured URL: this is where the decision is
// final. It covers DNS rebinding (a public name validated at config time that
// resolves to an internal address at connect time) and redirects (the client
// follows a 30x to a host the configuration never mentioned).
func Control(m Mode) func(network, address string, c syscall.RawConn) error {
	return func(_, address string, _ syscall.RawConn) error {
		if AllowSensitive() {
			return nil
		}
		host, _, err := net.SplitHostPort(address)
		if err != nil {
			return err
		}
		ip := net.ParseIP(host)
		if ip == nil {
			return fmt.Errorf("safedial: cannot resolve target address %q", host)
		}
		if Blocked(ip, m) {
			return fmt.Errorf("safedial: refusing %s target %s (set %s=1 to allow)", m, ip, AllowSensitiveEnv)
		}
		return nil
	}
}

func (m Mode) String() string {
	if m == ModeStrict {
		return "loopback/link-local/unspecified/multicast"
	}
	return "link-local/unspecified/multicast"
}

// GuardedDialer is a net.Dialer carrying the guard. Timeouts mirror the standard
// library's DefaultTransport dialer so installing the guard changes nothing else.
func GuardedDialer(m Mode) *net.Dialer {
	return &net.Dialer{Timeout: 30 * time.Second, KeepAlive: 30 * time.Second, Control: Control(m)}
}

// GuardTransport installs both hooks on a transport and returns it, leaving every
// other tuning (timeouts, pool, TLS, Proxy) untouched, and KEEPING the concrete
// *http.Transport type — callers and tests type-assert on it (F146 checks
// client.Transport.(*http.Transport).Proxy), so wrapping the client instead would
// break them for no gain.
func GuardTransport(tr *http.Transport, m Mode) *http.Transport {
	if tr == nil {
		base, ok := http.DefaultTransport.(*http.Transport)
		if !ok {
			tr = &http.Transport{}
		} else {
			tr = base.Clone()
		}
	}
	d := GuardedDialer(m)
	tr.DialContext = d.DialContext
	return GuardRequests(tr, m)
}

// GuardNewTransport is GuardTransport for the "I need a fresh Transport" case.
func GuardNewTransport(m Mode) *http.Transport { return GuardTransport(nil, m) }

// GuardRequests wraps the transport's Proxy function so every request target is
// judged before it is sent, then delegates to the proxy function that was already
// configured.
//
// Why this second hook exists at all (F196, measured): the dial guard alone is
// defeated by an HTTP proxy. This host has HTTP_PROXY=127.0.0.1:31077 set, and
// http.ProxyFromEnvironment — which DefaultTransport keeps, and which the LLM
// client sets explicitly — then dials the PROXY, so Control only ever sees
// 127.0.0.1 and the real target 169.254.169.254 is never judged. The e2e arm of
// this package produced exactly that: the guarded client still reached the metadata
// address. notify hit the same hole and answered it by disabling the proxy; that is
// not available here, because a proxy is a supported, tested feature of these paths
// (F146). So the decision is taken twice — at the request (catches a literal-IP
// target regardless of any proxy) and at the dial (catches DNS rebinding when the
// dial is ours). Every redirect is a new request, so a 30x toward an internal host
// is judged too.
//
// A hostname is deliberately NOT resolved here: that would add a DNS lookup to every
// request and would itself be the rebinding window. Named targets rely on the dial
// guard when the connection is direct; behind a proxy the target is the proxy's
// business, which is the irreducible residue of using a proxy at all.
func GuardRequests(tr *http.Transport, m Mode) *http.Transport {
	if tr == nil {
		tr = &http.Transport{}
	}
	// Contract: install the proxy function BEFORE calling this. The transport has a
	// single Proxy field, so the guard must wrap whatever is configured and cannot
	// see a later assignment. Call sites that set a proxy were reordered to match
	// (llm.defaultHTTPClient, tool.newFetchClient, server model probe); a caller that
	// assigns tr.Proxy afterwards would silently lose one of the two behaviours, so
	// the order is stated at each of them.
	prev := tr.Proxy
	tr.Proxy = func(r *http.Request) (*url.URL, error) {
		if r != nil && r.URL != nil {
			if err := CheckTarget(r.URL.Host, m); err != nil {
				return nil, err
			}
		}
		if prev == nil {
			return nil, nil
		}
		return prev(r)
	}
	return tr
}

// CheckTarget judges the host of a request target before it is sent.
func CheckTarget(hostport string, m Mode) error {
	if AllowSensitive() {
		return nil
	}
	host := hostport
	if h, _, err := net.SplitHostPort(hostport); err == nil {
		host = h
	} else if strings.HasPrefix(host, "[") && strings.HasSuffix(host, "]") {
		host = host[1 : len(host)-1]
	}
	addr, err := netip.ParseAddr(host)
	if err != nil {
		return nil // a name: the dial guard judges it if the dial is ours
	}
	ip := net.IP(addr.WithZone("").AsSlice())
	if Blocked(ip, m) {
		return fmt.Errorf("safedial: refusing %s target %s (set %s=1 to allow)", m, ip, AllowSensitiveEnv)
	}
	return nil
}
