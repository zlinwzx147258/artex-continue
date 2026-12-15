package safedial

import (
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

func TestF406ManagedProxyAllowedUnderModeStrict(t *testing.T) {
	t.Setenv(AllowSensitiveEnv, "")
	t.Setenv(StrictEnv, "")
	t.Cleanup(func() {
		SetManagedProxyAddrs(nil)
		SetBlockedLoopbackAddrs(nil)
	})

	_, managedAddr, managedAccepted := r196Listener(t, "tcp", "127.0.0.1:0")
	_, otherAddr, _ := r196Listener(t, "tcp", "127.0.0.1:0")

	SetManagedProxyAddrs([]string{managedAddr, "169.254.169.254:80"})

	if !IsManagedProxyAddr(managedAddr) {
		t.Fatalf("IsManagedProxyAddr(%q) = false, want true", managedAddr)
	}
	if IsManagedProxyAddr(otherAddr) {
		t.Fatalf("IsManagedProxyAddr(%q) = true, want false", otherAddr)
	}

	// Under ModeStrict, dialing the registered local managed proxy MUST succeed.
	if err := r196DialTo(t, GuardedDialer(ModeStrict), managedAddr); err != nil {
		t.Fatalf("ModeStrict refused registered managed proxy %s: %v", managedAddr, err)
	}
	select {
	case <-managedAccepted:
	case <-time.After(2 * time.Second):
		t.Fatal("managed proxy listener did not accept ModeStrict dial")
	}

	// Non-managed loopback MUST still be refused under ModeStrict.
	if err := r196DialTo(t, GuardedDialer(ModeStrict), otherAddr); err == nil || !strings.Contains(err.Error(), "safedial:") {
		t.Fatalf("ModeStrict did not refuse non-managed loopback %s: %v", otherAddr, err)
	}

	// Non-loopback sensitive segments (metadata 169.254.169.254) MUST NEVER be
	// exempted even if erroneously placed in managedProxyAddrs.
	ctrl := Control(ModeStrict)
	if err := ctrl("tcp", "169.254.169.254:80", nil); err == nil || !strings.Contains(err.Error(), "safedial:") {
		t.Fatalf("Control(ModeStrict) failed to refuse 169.254.169.254:80: %v", err)
	}

	// GuardRequests MUST still enforce CheckTarget on destination URLs under
	// ModeStrict — even when the destination is the managed proxy address itself!
	var proxyHits atomic.Int32
	proxySrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		proxyHits.Add(1)
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte("proxied:" + r.URL.Host))
	}))
	defer proxySrv.Close()
	proxyURL, err := url.Parse(proxySrv.URL)
	if err != nil {
		t.Fatal(err)
	}
	SetManagedProxyAddrs([]string{proxyURL.Host})

	tr := http.DefaultTransport.(*http.Transport).Clone()
	tr.Proxy = http.ProxyURL(proxyURL)
	client := &http.Client{Transport: GuardTransport(tr, ModeStrict), Timeout: 3 * time.Second}

	// Public host via managed proxy succeeds under ModeStrict!
	resp, err := client.Get("http://example.com/health")
	if err != nil {
		t.Fatalf("ModeStrict proxied request to example.com failed: %v", err)
	}
	resp.Body.Close()
	if proxyHits.Load() != 1 {
		t.Fatalf("expected managed proxy to handle example.com once, got %d", proxyHits.Load())
	}

	// Loopback destination MUST be refused at GuardRequests before touching the proxy.
	for _, blockedURL := range []string{"http://" + otherAddr + "/secret", "http://" + proxyURL.Host + "/self"} {
		resp, err := client.Get(blockedURL)
		if err == nil {
			resp.Body.Close()
			t.Fatalf("ModeStrict GuardRequests allowed loopback destination %s", blockedURL)
		}
		if !strings.Contains(err.Error(), "safedial:") {
			t.Fatalf("ModeStrict refusal for %s was not from safedial: %v", blockedURL, err)
		}
	}
	if proxyHits.Load() != 1 {
		t.Fatalf("refused loopback destinations still reached managed proxy (hits=%d)", proxyHits.Load())
	}
}

func TestF406BlockedLoopbackAlwaysRefused(t *testing.T) {
	t.Setenv(AllowSensitiveEnv, "")
	t.Setenv(StrictEnv, "")
	t.Cleanup(func() {
		SetManagedProxyAddrs(nil)
		SetBlockedLoopbackAddrs(nil)
	})

	var ctrlHits atomic.Int32
	ctrlSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		ctrlHits.Add(1)
		w.WriteHeader(http.StatusOK)
	}))
	defer ctrlSrv.Close()
	ctrlURL, err := url.Parse(ctrlSrv.URL)
	if err != nil {
		t.Fatal(err)
	}
	_, ctrlPort, err := net.SplitHostPort(ctrlURL.Host)
	if err != nil {
		t.Fatal(err)
	}

	okSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusOK)
	}))
	defer okSrv.Close()

	// Register controller as blocked AND attempt to register it as managed:
	// blocked MUST ALWAYS win.
	SetBlockedLoopbackAddrs([]string{ctrlURL.Host})
	SetManagedProxyAddrs([]string{ctrlURL.Host})

	if IsManagedProxyAddr(ctrlURL.Host) {
		t.Fatalf("blocked loopback addr %q must never report IsManagedProxyAddr=true", ctrlURL.Host)
	}
	for _, variant := range []string{
		ctrlURL.Host,
		"localhost:" + ctrlPort,
		"LOCALHOST.:" + ctrlPort,
		"[::ffff:127.0.0.1]:" + ctrlPort,
		"http://" + ctrlURL.Host + "/proxies",
	} {
		if !IsBlockedLoopbackAddr(variant) {
			t.Errorf("IsBlockedLoopbackAddr(%q) = false, want true", variant)
		}
	}

	// Even in default ModeSensitive AND with AllowSensitiveEnv=1, Control and
	// GuardTransport MUST refuse the blocked loopback endpoint.
	for _, allowEnv := range []string{"", "1"} {
		t.Setenv(AllowSensitiveEnv, allowEnv)
		if err := r196DialTo(t, GuardedDialer(ModeSensitive), ctrlURL.Host); err == nil || !strings.Contains(err.Error(), "safedial:") {
			t.Fatalf("Control(ModeSensitive, allow=%q) allowed blocked loopback %s: %v", allowEnv, ctrlURL.Host, err)
		}
		if err := CheckTarget(ctrlURL.Host, ModeSensitive); err == nil || !strings.Contains(err.Error(), "safedial:") {
			t.Fatalf("CheckTarget(ModeSensitive, allow=%q) allowed %s: %v", allowEnv, ctrlURL.Host, err)
		}
		if err := CheckTarget("localhost:"+ctrlPort, ModeSensitive); err == nil || !strings.Contains(err.Error(), "safedial:") {
			t.Fatalf("CheckTarget(ModeSensitive, allow=%q) allowed localhost:%s: %v", allowEnv, ctrlPort, err)
		}

		cl := &http.Client{Transport: GuardNewTransport(ModeSensitive), Timeout: 2 * time.Second}
		for _, target := range []string{ctrlSrv.URL + "/proxies", "http://localhost:" + ctrlPort + "/proxies"} {
			if resp, err := cl.Get(target); err == nil {
				resp.Body.Close()
				t.Fatalf("GuardNewTransport(ModeSensitive, allow=%q) reached blocked controller %s", allowEnv, target)
			} else if !strings.Contains(err.Error(), "safedial:") {
				t.Fatalf("unexpected non-safedial error for %s: %v", target, err)
			}
		}
	}
	if ctrlHits.Load() != 0 {
		t.Fatalf("blocked loopback controller accepted %d requests", ctrlHits.Load())
	}

	// Non-blocked loopback service remains reachable under ModeSensitive.
	t.Setenv(AllowSensitiveEnv, "")
	cl := &http.Client{Transport: GuardNewTransport(ModeSensitive), Timeout: 2 * time.Second}
	resp, err := cl.Get(okSrv.URL)
	if err != nil {
		t.Fatalf("ModeSensitive refused non-blocked loopback server: %v", err)
	}
	resp.Body.Close()
}
