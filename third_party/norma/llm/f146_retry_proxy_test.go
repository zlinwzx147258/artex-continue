package llm

import (
	"context"
	"net/http"
	"strings"
	"testing"
)

// F146: an unusable Config.Proxy must not silently egress through
// http.DefaultClient, which would bypass the proxy the operator configured.

// The regression this replaces: an unparseable proxy fell back to
// http.DefaultClient, whose transport is nil (so requests go direct).
func TestHTTPClientRejectsUnusableProxy(t *testing.T) {
	bad := []struct {
		name  string
		proxy string
	}{
		{"unparseable", "://bad"},
		{"no scheme", "proxy.example:8080"},
		{"unsupported scheme", "ftp://proxy.example:21"},
	}
	for _, tc := range bad {
		t.Run(tc.name, func(t *testing.T) {
			client, err := httpClient(Config{Format: FormatOpenAI, Proxy: tc.proxy})
			if err == nil {
				t.Fatalf("proxy %q produced a client instead of an error", tc.proxy)
			}
			if client != nil {
				t.Fatalf("proxy %q returned both a client and an error", tc.proxy)
			}
			if !strings.Contains(err.Error(), "proxy") && !strings.Contains(err.Error(), "Proxy") {
				t.Fatalf("error should name the proxy, got: %v", err)
			}
		})
	}
}

// A usable proxy still builds a client that routes through it.
func TestHTTPClientUsesConfiguredProxy(t *testing.T) {
	client, err := httpClient(Config{Format: FormatOpenAI, Proxy: "http://127.0.0.1:3128"})
	if err != nil {
		t.Fatalf("a valid proxy must still build a client: %v", err)
	}
	tr, ok := client.Transport.(*http.Transport)
	if !ok || tr.Proxy == nil {
		t.Fatalf("transport does not carry the proxy: %#v", client.Transport)
	}
	req, _ := http.NewRequest(http.MethodGet, "https://api.example.com/v1/x", nil)
	u, err := tr.Proxy(req)
	if err != nil || u == nil || u.Host != "127.0.0.1:3128" {
		t.Fatalf("proxy not applied: u=%v err=%v", u, err)
	}
}

// No proxy configured stays the no-op it always was (falls back to the standard
// *_PROXY environment handling), so this fix does not change that path.
func TestHTTPClientWithoutProxyStillBuilds(t *testing.T) {
	client, err := httpClient(Config{Format: FormatOpenAI})
	if err != nil {
		t.Fatalf("no proxy must not fail: %v", err)
	}
	if client == nil {
		t.Fatal("no proxy must still produce a client")
	}
}

// A caller-supplied client wins outright, including when the Config also carries
// a proxy: the client is the caller's explicit choice.
func TestHTTPClientPrefersConfiguredClient(t *testing.T) {
	custom := &http.Client{}
	client, err := httpClient(Config{Format: FormatOpenAI, HTTPClient: custom, Proxy: "://bad"})
	if err != nil {
		t.Fatalf("a caller-supplied client must not be second-guessed: %v", err)
	}
	if client != custom {
		t.Fatalf("got %p, want the caller's client %p", client, custom)
	}
}

// End to end: an unusable proxy fails the request with a proxy error instead of
// sending it and failing later with a confusing transport error.
func TestDoStreamFailsClosedOnUnusableProxy(t *testing.T) {
	cfg := Config{Format: FormatOpenAI, BaseURL: "https://api.example.com/v1", APIKey: "k", Model: "m", MaxRetries: -1, Proxy: "://bad"}
	_, err := doStream(context.Background(), cfg, cfg.BaseURL+"/chat/completions", []byte(`{}`), func(*http.Request) {}, "openai")
	if err == nil {
		t.Fatal("doStream must fail when the configured proxy is unusable")
	}
	if !strings.Contains(err.Error(), "proxy") {
		t.Fatalf("error should describe the proxy problem, got: %v", err)
	}
}
