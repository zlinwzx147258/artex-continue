package notify

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/Autumn-27/norma/safedial"
)

func TestF406NotifySetProxyProviderAndDirectDefault(t *testing.T) {
	t.Cleanup(func() {
		SetProxyProvider(nil)
		safedial.SetBlockedLoopbackAddrs(nil)
	})

	// Default (nil provider) keeps notifyTransport.Proxy == nil and returns httpClient.
	SetProxyProvider(nil)
	cl, err := notifyClientForRequest()
	if err != nil || cl != httpClient {
		t.Fatalf("default notifyClientForRequest = (%v, %v), want httpClient", cl, err)
	}
	if notifyTransport.Proxy != nil {
		t.Fatal("notifyTransport.Proxy must remain nil")
	}

	// "direct" sentinel also resolves to direct httpClient.
	SetProxyProvider(func() (string, string) { return "direct", "" })
	cl, err = notifyClientForRequest()
	if err != nil || cl != httpClient {
		t.Fatalf("direct sentinel notifyClientForRequest = (%v, %v), want httpClient", cl, err)
	}

	// When proxy provider points to a local proxy (e.g. Mihomo on 127.0.0.1:<port>)
	// and ARTEX_NOTIFY_ALLOW_LOCAL is OFF, public webhook requests route through
	// that proxy while loopback/link-local targets are STILL blocked!
	t.Setenv(AllowLocalTargetsEnv, "")
	var proxyHits atomic.Int32
	var seenHost atomic.Value
	proxySrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		proxyHits.Add(1)
		seenHost.Store(r.Host)
		w.WriteHeader(http.StatusOK)
		_, _ = io.WriteString(w, `{"ok":true}`)
	}))
	defer proxySrv.Close()

	SetProxyProvider(func() (string, string) { return proxySrv.URL, ".internal.local" })

	body, err := doJSON(context.Background(), http.MethodPost, "http://api.telegram.example/bot123/sendMessage", nil, map[string]any{"text": "hi"})
	if err != nil {
		t.Fatalf("proxied public notification failed: %v", err)
	}
	if !strings.Contains(string(body), `"ok":true`) {
		t.Fatalf("unexpected proxied response: %q", string(body))
	}
	if proxyHits.Load() != 1 || seenHost.Load() != "api.telegram.example" {
		t.Fatalf("proxyHits=%d seenHost=%v, want 1 and api.telegram.example", proxyHits.Load(), seenHost.Load())
	}

	// SSRF check MUST still reject loopback, localhost, and cloud metadata targets
	// BEFORE ever touching the configured proxy!
	for _, blocked := range []string{
		"http://169.254.169.254/latest/meta-data/",
		"http://127.0.0.1:8080/hook",
		"http://[::1]:8080/hook",
		"http://localhost:9000/hook",
		"http://0.0.0.0:9000/hook",
	} {
		if _, err := doJSON(context.Background(), http.MethodPost, blocked, nil, map[string]any{"x": 1}); err == nil {
			t.Errorf("proxied notify allowed SSRF target %s", blocked)
		}
	}
	if proxyHits.Load() != 1 {
		t.Fatalf("SSRF targets reached configured proxy (proxyHits=%d)", proxyHits.Load())
	}

	// Blocked loopback controller (e.g. Mihomo External Controller) MUST be
	// refused EVEN when ARTEX_NOTIFY_ALLOW_LOCAL=1!
	safedial.SetBlockedLoopbackAddrs([]string{"127.0.0.1:19090"})
	t.Setenv(AllowLocalTargetsEnv, "1")
	if _, err := doJSON(context.Background(), http.MethodGet, "http://127.0.0.1:19090/proxies", nil, nil); err == nil {
		t.Fatal("notify allowed blocked loopback controller 127.0.0.1:19090")
	}
	if proxyHits.Load() != 1 {
		t.Fatalf("blocked controller reached proxy (proxyHits=%d)", proxyHits.Load())
	}
}

func TestF406NotifyProxySocks5hAndCredentialMasking(t *testing.T) {
	t.Cleanup(func() { SetProxyProvider(nil) })

	SetProxyProvider(func() (string, string) { return "socks5h://127.0.0.1:17890", ".corp.local" })
	cl, err := notifyClientForRequest()
	if err != nil {
		t.Fatalf("notifyClientForRequest(socks5h): %v", err)
	}
	tr := cl.Transport.(*http.Transport)
	pubReq, _ := http.NewRequest(http.MethodPost, "https://api.telegram.org/bot123/sendMessage", nil)
	if pu, err := tr.Proxy(pubReq); err != nil || pu == nil || pu.String() != "socks5h://127.0.0.1:17890" {
		t.Fatalf("public telegram proxy = (%v, %v), want socks5h://127.0.0.1:17890", pu, err)
	}
	corpReq, _ := http.NewRequest(http.MethodPost, "https://hook.corp.local/notify", nil)
	if pu, err := tr.Proxy(corpReq); err != nil || pu != nil {
		t.Fatalf("noProxy corp host should bypass proxy, got (%v, %v)", pu, err)
	}

	// Invalid proxy URL must fail without leaking credentials.
	SetProxyProvider(func() (string, string) { return "ftp://bot:TOPSECRET@10.0.0.1:21", "" })
	if _, err := notifyClientForRequest(); err == nil {
		t.Fatal("expected error for invalid notify proxy")
	} else if strings.Contains(err.Error(), "TOPSECRET") {
		t.Fatalf("notify proxy error leaked password: %v", err)
	}
}
