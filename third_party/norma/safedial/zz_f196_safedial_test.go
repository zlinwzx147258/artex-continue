package safedial

// F196/R155 — the shared egress guard. R155's judgement standard is the one used
// here: a guard is real when a listener on the local machine either accepts the
// connection (no guard) or does not (guard). Every refusal arm below is paired with
// an accept arm so a guard cannot look effective merely by refusing everything.

import (
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

// r196DialTo attempts a real TCP connect through a guarded dialer and reports
// whether the local listener saw it.
func r196DialTo(t *testing.T, d *net.Dialer, addr string) error {
	t.Helper()
	c, err := d.Dial("tcp", addr)
	if err == nil {
		c.Close()
	}
	return err
}

func r196Listener(t *testing.T, network, addr string) (net.Listener, string, chan struct{}) {
	t.Helper()
	ln, err := net.Listen(network, addr)
	if err != nil {
		t.Skipf("cannot listen on %s %s: %v", network, addr, err)
	}
	accepted := make(chan struct{}, 8)
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			select {
			case accepted <- struct{}{}:
			default:
			}
			c.Close()
		}
	}()
	t.Cleanup(func() { ln.Close() })
	return ln, ln.Addr().String(), accepted
}

// TestF196GuardRefusesUnspecifiedDial — R155's loopback listener also answers on
// 0.0.0.0 (the unspecified address means "this host"). Measured behaviour, which
// this arm pins because it is easy to reason about wrongly:
//
//	Windows: the dialer REWRITES 0.0.0.0 → 127.0.0.1 before Control runs, so the
//	hook never sees the unspecified literal. That is exactly why the pure judgement
//	Blocked(0.0.0.0) must still refuse it (TestF196LinkLocalAlwaysRefused) and why
//	ModeStrict catches the rewritten dial as loopback — the two layers together are
//	what makes the wildcard spelling safe. Under ModeSensitive the rewritten target
//	is loopback, which that posture deliberately allows, so an allow here is the
//	posture working, not the guard failing.
func TestF196GuardRefusesUnspecifiedDial(t *testing.T) {
	t.Setenv(AllowSensitiveEnv, "")
	_, loopback, accepted := r196Listener(t, "tcp", "127.0.0.1:0")
	_, port, err := net.SplitHostPort(loopback)
	if err != nil {
		t.Fatal(err)
	}
	addr := net.JoinHostPort("0.0.0.0", port)

	// The pure judgement refuses the literal regardless of what the kernel does.
	if !Blocked(net.IPv4zero, ModeSensitive) || !Blocked(net.IPv4zero, ModeStrict) {
		t.Fatal("Blocked(0.0.0.0) must refuse in both modes")
	}

	// The unguarded dialer reaches the listener, so a refusal below cannot be the
	// network's doing.
	if derr := r196DialTo(t, &net.Dialer{Timeout: 2 * time.Second}, addr); derr != nil {
		t.Skipf("unguarded dial to %s failed (%v); this environment cannot host the arm", addr, derr)
	}
	select {
	case <-accepted:
	case <-time.After(2 * time.Second):
	}

	// ModeStrict must refuse it: either Control sees the literal (POSIX) or the
	// dialer rewrote it to loopback (Windows) and loopback is refused.
	gerr := r196DialTo(t, GuardedDialer(ModeStrict), addr)
	if gerr == nil {
		t.Fatal("ModeStrict accepted 0.0.0.0 (unspecified address = this host)")
	}
	if !strings.Contains(gerr.Error(), "safedial:") {
		t.Fatalf("refused, but not by the guard: %v", gerr)
	}
}

// TestF196ModeStrictRefusesLoopbackAndSensitiveAllows — the two postures differ
// exactly on loopback, which is the segment producible as a red arm on this host.
func TestF196ModeStrictRefusesLoopbackAndSensitiveAllows(t *testing.T) {
	t.Setenv(AllowSensitiveEnv, "")
	t.Setenv(StrictEnv, "")
	_, addr, accepted := r196Listener(t, "tcp", "127.0.0.1:0")

	// ModeSensitive: loopback is a legitimate endpoint for LLM/MCP/WebFetch-proxy,
	// so it must be ALLOWED (this is the accept control).
	if err := r196DialTo(t, GuardedDialer(ModeSensitive), addr); err != nil {
		t.Fatalf("ModeSensitive refused loopback (%v); a local model gateway / MCP server "+
			"would stop working — both exist in the live deployment", err)
	}
	select {
	case <-accepted:
	case <-time.After(2 * time.Second):
		t.Fatalf("listener did not accept the ModeSensitive dial")
	}

	// ModeStrict: the same dial is refused, which is what notify needs.
	err := r196DialTo(t, GuardedDialer(ModeStrict), addr)
	if err == nil {
		t.Fatal("ModeStrict accepted loopback; notify's SSRF posture would be lost")
	}
	if !strings.Contains(err.Error(), "safedial:") {
		t.Fatalf("ModeStrict refused, but not by the guard: %v", err)
	}

	// Posture() honours the global override.
	t.Setenv(StrictEnv, "1")
	if Posture() != ModeStrict {
		t.Fatalf("ARTEX_EGRESS_STRICT=1 did not upgrade the posture")
	}
	t.Setenv(StrictEnv, "")
	if Posture() != ModeSensitive {
		t.Fatalf("default posture must be ModeSensitive")
	}
}

// TestF196LinkLocalAlwaysRefused — every form of the metadata address is refused in
// BOTH modes, including the IPv6 embeddings R82/R89 enumerated. No listener is
// needed: Blocked is the pure judgement, and the dial layer calls exactly it.
func TestF196LinkLocalAlwaysRefused(t *testing.T) {
	t.Setenv(AllowSensitiveEnv, "")
	cases := []string{
		"169.254.169.254",        // AWS/GCP/Azure metadata
		"169.254.170.2",          // ECS task metadata
		"fe80::1",                // IPv6 link-local
		"0.0.0.0",                // unspecified v4 = this host
		"::",                     // unspecified v6
		"224.0.0.1",              // multicast
		"ff02::1",                // IPv6 multicast
		"::ffff:169.254.169.254", // v4-mapped, via To4
		"::169.254.169.254",      // IPv4-compatible (also caught as ::/96 embedded)
		"64:ff9b::a9fe:a9fe",     // NAT64 carrying 169.254.169.254
		"2002:a9fe:a9fe::",       // 6to4 carrying 169.254.169.254
	}
	for _, s := range cases {
		ip := net.ParseIP(s)
		if ip == nil {
			t.Fatalf("bad fixture %q", s)
		}
		for _, m := range []Mode{ModeSensitive, ModeStrict} {
			if !Blocked(ip, m) {
				t.Errorf("%s (%s) NOT blocked in %v — the metadata/unspecified/multicast "+
					"segment must be refused in every mode", s, m, m)
			}
		}
	}
	// Public and private targets are not over-blocked: refusal must not cost the
	// deployments that make these paths useful.
	for _, s := range []string{"8.8.8.8", "198.51.100.7", "2001:db8:1:2::", "10.1.2.3", "192.168.1.10"} {
		ip := net.ParseIP(s)
		if Blocked(ip, ModeSensitive) {
			t.Errorf("%s blocked in ModeSensitive; RFC1918 and global unicast must stay open", s)
		}
	}
	// And loopback only in strict mode.
	for _, s := range []string{"127.0.0.1", "::1", "::7f00:1", "127.1.2.3"} {
		ip := net.ParseIP(s)
		if ip == nil {
			t.Fatalf("bad fixture %q", s)
		}
		if Blocked(ip, ModeStrict) != true {
			t.Errorf("%s not blocked in ModeStrict", s)
		}
	}
}

// TestF196EscapeHatchRestoresOldBehaviour — the operator switch must actually work;
// a guard with no way out gets disabled in the field instead of configured.
func TestF196EscapeHatchRestoresOldBehaviour(t *testing.T) {
	t.Setenv(AllowSensitiveEnv, "1")
	_, addr, accepted := r196Listener(t, "tcp", "127.0.0.1:0")
	if err := r196DialTo(t, GuardedDialer(ModeStrict), addr); err != nil {
		t.Fatalf("escape hatch did not reopen the dial: %v", err)
	}
	select {
	case <-accepted:
	case <-time.After(2 * time.Second):
		t.Fatalf("listener did not accept with the escape hatch open")
	}
}

// TestF196GuardTransportAlwaysGuards — the defect was a client that silently had no
// guard. GuardTransport(nil) must produce a guarded, fully tuned transport rather
// than an empty one, and must keep the tuning of the transport it is given.
func TestF196GuardTransportAlwaysGuards(t *testing.T) {
	t.Setenv(AllowSensitiveEnv, "")
	tr := GuardTransport(nil, ModeSensitive)
	if tr == nil || tr.DialContext == nil {
		t.Fatal("GuardTransport(nil) produced an unguarded transport")
	}
	if tr.ResponseHeaderTimeout == 0 && tr.IdleConnTimeout == 0 {
		t.Error("GuardTransport(nil) dropped DefaultTransport's tuning (zero-value Transport)")
	}
	src := http.DefaultTransport.(*http.Transport).Clone()
	src.ResponseHeaderTimeout = 77 * time.Second
	got := GuardTransport(src, ModeSensitive)
	if got.ResponseHeaderTimeout != 77*time.Second {
		t.Error("GuardTransport overwrote a caller's tuning")
	}
	if got.DialContext == nil {
		t.Error("GuardTransport removed the guard")
	}
}

// TestF196HTTPClientReachesLoopbackButMetadataIsRefused — the end-to-end shape of
// R155's probe. The loopback arm is the accept control (a local gateway/MCP/recording
// proxy must keep working); the refusal arm is 169.254.169.254.
//
// This arm is the one that exposed the proxy bypass: with HTTP_PROXY set in the
// environment, the dial guard alone let the metadata request through, because
// Control only ever saw the PROXY's address. GuardTransport also installs the
// request-level check (through Transport.Proxy) that closes it, so the test
// deliberately leaves the environment proxy alone rather than deleting it — the
// deployed environment is what the guard has to survive.
func TestF196HTTPClientReachesLoopbackButMetadataIsRefused(t *testing.T) {
	t.Setenv(AllowSensitiveEnv, "")
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("content-type", "text/html")
		w.Write([]byte("<h1>reached</h1>"))
	}))
	defer srv.Close()

	client := &http.Client{Transport: GuardTransport(nil, ModeSensitive), Timeout: 5 * time.Second}
	resp, err := client.Get(srv.URL)
	if err != nil {
		t.Fatalf("guard broke a legitimate loopback fetch (%v): a local gateway / MCP "+
			"server / recording-proxy target would stop working", err)
	}
	resp.Body.Close()

	if resp, err := client.Get("http://169.254.169.254/latest/meta-data/"); err == nil {
		resp.Body.Close()
		t.Fatal("guarded client reached 169.254.169.254 (cloud metadata)")
	} else if !strings.Contains(err.Error(), "safedial:") {
		t.Fatalf("target refused, but not by the guard: %v", err)
	}
}

// TestF196RequestGuardSurvivesEnvProxy — the measured hole, pinned as a regression:
// with an environment proxy configured, a dial-guard-only client reaches the metadata
// address, which is why the request-level hook exists.
func TestF196RequestGuardSurvivesEnvProxy(t *testing.T) {
	t.Setenv(AllowSensitiveEnv, "")
	t.Setenv("HTTP_PROXY", "http://127.0.0.1:31077")
	t.Setenv("http_proxy", "http://127.0.0.1:31077")
	t.Setenv("NO_PROXY", "")
	t.Setenv("no_proxy", "")

	plain := &http.Client{Transport: GuardRequests(nil, ModeSensitive), Timeout: 4 * time.Second}
	if _, err := plain.Get("http://169.254.169.254/latest/meta-data/"); err == nil {
		t.Fatal("request-level guard did not refuse the metadata address")
	} else if !strings.Contains(err.Error(), "safedial:") {
		t.Fatalf("refused, but not by the guard: %v", err)
	}

	// The bare dial guard is the weaker of the two: it looks at the PROXY address,
	// so it cannot see this target at all. Asserting the weakness keeps the reason
	// for the request hook on the record instead of leaving it as folklore.
	dialOnly := &http.Client{Transport: GuardTransport(nil, ModeSensitive), Timeout: 4 * time.Second}
	if resp, err := dialOnly.Get("http://169.254.169.254/latest/meta-data/"); err == nil {
		resp.Body.Close()
		t.Log("CONFIRMED: dial guard alone is bypassed by the environment proxy — " +
			"this is why GuardRequests/CheckTarget exist (the deployed env sets HTTP_PROXY)")
	} else if !strings.Contains(err.Error(), "safedial:") {
		t.Logf("dial guard alone also failed, but at the network layer: %v", err)
	}
}
