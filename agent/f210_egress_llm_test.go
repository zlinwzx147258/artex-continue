package agent

import (
	"fmt"
	"io"
	"net"
	"net/http"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Autumn-27/norma/llm"
)

// F210/R186: the PRODUCTION LLM path bypassed the safedial egress guard.
//
// Config.NewProvider builds its own client through quotaAwareHTTPClient and
// injects it as llm.Config.HTTPClient; llm.NewProvider only reaches the guarded
// defaultHTTPClient when cfg.HTTPClient == nil. So F196's guard — which every
// other egress path installs — never ran on the one path a model base URL takes.
//
// The criterion is R186's: a real TCP listener counts ACCEPTS. A refused dial
// never reaches accept(), so accept==0 is the only non-forgeable "the guard
// stopped it" signal. Error strings are not used, because a timeout or a closed
// port also produces an error while proving nothing.

// e650Listener is a listener that only counts connections; it never answers, so a
// permitted request shows up purely as an accept.
type e650Listener struct {
	ln   net.Listener
	addr string
	hits atomic.Int64
}

func newE650Listener(t *testing.T) *e650Listener {
	t.Helper()
	// 0.0.0.0 is deliberate: it is refused in BOTH postures (unspecified address
	// reaches whatever listens on loopback, which is why net/http does not skip it
	// the way it skips localhost), so the same target can demonstrate the fix in
	// both modes without touching 169.254.169.254.
	ln, err := net.Listen("tcp", "0.0.0.0:0")
	if err != nil {
		t.Fatalf("listen 0.0.0.0: %v", err)
	}
	l := &e650Listener{ln: ln, addr: ln.Addr().String()}
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			l.hits.Add(1)
			_ = c.Close()
		}
	}()
	t.Cleanup(func() { _ = ln.Close() })
	return l
}

func (l *e650Listener) port() string {
	_, p, _ := net.SplitHostPort(l.addr)
	return p
}

// preFixClient reproduces the EXACT client shape production built before F210:
// a cloned default transport with the proxy disabled and the header timeout set,
// wrapped only in quotaAwareTransport — no safedial guard anywhere. It exists so
// the RED arm measures the defect rather than trusting the report.
func preFixClient() *http.Client {
	tr := http.DefaultTransport.(*http.Transport).Clone()
	tr.Proxy = nil
	tr.ResponseHeaderTimeout = llmResponseHeaderTimeout
	return &http.Client{Transport: quotaAwareTransport{base: tr}}
}

// TestF210RedPreFixClientReachesLocalListener is the RED arm: the pre-fix
// construction (identical to the shipped code before this fix) is accepted by a
// local listener, proving the accept was never the network's doing.
func TestF210RedPreFixClientReachesLocalListener(t *testing.T) {
	ln := newE650Listener(t)
	client := preFixClient()
	req, err := http.NewRequest(http.MethodPost, "http://0.0.0.0:"+ln.port()+"/v1/chat/completions", strings.NewReader(`{}`))
	if err != nil {
		t.Fatal(err)
	}
	resp, err := client.Do(req)
	if err == nil {
		_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 1))
		_ = resp.Body.Close()
	}

	// Give the accept loop a moment to record the connection the dial established.
	deadline := time.Now().Add(2 * time.Second)
	for ln.hits.Load() == 0 && time.Now().Before(deadline) {
		time.Sleep(10 * time.Millisecond)
	}
	got := ln.hits.Load()
	t.Logf("F210 RED (pre-fix client, no guard) target 0.0.0.0:%s -> accept=%v (err=%v)", ln.port(), got > 0, err)
	if got == 0 {
		t.Fatalf("RED arm did not reproduce: pre-fix client made no connection, so this harness cannot measure the defect")
	}
}

// TestF210StrictRefusesLLMPath is the GREEN arm for the refusal: the shipped
// production client, under ARTEX_EGRESS_STRICT=1, must never reach the listener.
func TestF210StrictRefusesLLMPath(t *testing.T) {
	t.Setenv("ARTEX_EGRESS_STRICT", "1")
	t.Setenv("ARTEX_EGRESS_ALLOW_SENSITIVE", "")

	ln := newE650Listener(t)
	client, err := quotaAwareHTTPClient("", "")
	if err != nil {
		t.Fatalf("quotaAwareHTTPClient: %v", err)
	}
	req, err := http.NewRequest(http.MethodPost, "http://0.0.0.0:"+ln.port()+"/v1/chat/completions", strings.NewReader(`{}`))
	if err != nil {
		t.Fatal(err)
	}
	resp, refuseErr := client.Do(req)
	if refuseErr == nil {
		_ = resp.Body.Close()
	}

	// Also cover the loopback form, which Strict refuses and Sensitive allows.
	loopLn := newE650Listener(t)
	loopReq, err := http.NewRequest(http.MethodPost, "http://127.0.0.1:"+loopLn.port()+"/v1/chat/completions", strings.NewReader(`{}`))
	if err != nil {
		t.Fatal(err)
	}
	if r2, err2 := client.Do(loopReq); err2 == nil {
		_ = r2.Body.Close()
	}
	time.Sleep(200 * time.Millisecond)

	unspec, loop := ln.hits.Load(), loopLn.hits.Load()
	// The refusal must also be a guard error, not merely a silent drop: since the
	// target is never dialed, net/http's proxy hook is where the decision surfaces.
	t.Logf("F210 GREEN strict: 0.0.0.0:%s accept=%v | 127.0.0.1:%s accept=%v | err=%v",
		ln.port(), unspec > 0, loopLn.port(), loop > 0, refuseErr)
	if unspec != 0 {
		t.Fatalf("strict posture let the production LLM client reach 0.0.0.0 (accept=%d)", unspec)
	}
	if loop != 0 {
		t.Fatalf("strict posture let the production LLM client reach loopback (accept=%d)", loop)
	}
	if refuseErr == nil {
		t.Fatalf("expected the guard to refuse the 0.0.0.0 target with an error")
	}
	if !strings.Contains(refuseErr.Error(), "safedial") {
		t.Fatalf("expected a safedial refusal, got: %v", refuseErr)
	}
}

// TestF210DefaultPostureAllowsLoopback is the arm that protects PRODUCTION: the
// live deployment's model profile is http://127.0.0.1:8787/api/v1, so the default
// posture must keep dialing loopback, and must still refuse 0.0.0.0.
func TestF210DefaultPostureAllowsLoopback(t *testing.T) {
	t.Setenv("ARTEX_EGRESS_STRICT", "")
	t.Setenv("ARTEX_EGRESS_ALLOW_SENSITIVE", "")

	upstream := &http.Server{}
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen loopback: %v", err)
	}
	var hits atomic.Int64
	mux := http.NewServeMux()
	mux.HandleFunc("/api/v1/chat/completions", func(w http.ResponseWriter, _ *http.Request) {
		hits.Add(1)
		w.Header().Set("content-type", "application/json")
		_, _ = w.Write([]byte(`{"id":"x","choices":[{"index":0,"message":{"role":"assistant","content":"ok"},"finish_reason":"stop"}]}`))
	})
	upstream.Handler = mux
	go func() { _ = upstream.Serve(ln) }()
	t.Cleanup(func() { _ = upstream.Close() })

	client, err := quotaAwareHTTPClient("", "")
	if err != nil {
		t.Fatalf("quotaAwareHTTPClient: %v", err)
	}
	base := "http://" + ln.Addr().String() + "/api/v1/chat/completions"
	resp, err := client.Post(base, "application/json", strings.NewReader(`{"model":"m","messages":[]}`))
	if err != nil {
		t.Fatalf("default posture must allow loopback (production LLM is 127.0.0.1:8787): %v", err)
	}
	body, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))
	_ = resp.Body.Close()
	t.Logf("F210 default posture: loopback POST %s -> HTTP %d, %d bytes, server hits=%d",
		ln.Addr(), resp.StatusCode, len(body), hits.Load())
	if resp.StatusCode != http.StatusOK || hits.Load() == 0 {
		t.Fatalf("default posture did not deliver the loopback request: status=%d hits=%d", resp.StatusCode, hits.Load())
	}

	// And the segment that is refused in BOTH postures stays refused by default.
	unspec := newE650Listener(t)
	req, err := http.NewRequest(http.MethodPost, "http://0.0.0.0:"+unspec.port()+"/api/v1/chat/completions", strings.NewReader(`{}`))
	if err != nil {
		t.Fatal(err)
	}
	if r, e := client.Do(req); e == nil {
		_ = r.Body.Close()
	}
	time.Sleep(200 * time.Millisecond)
	if got := unspec.hits.Load(); got != 0 {
		t.Fatalf("default posture let the LLM client reach 0.0.0.0 (accept=%d)", got)
	}
}

// TestF210QuotaAwarenessSurvivesGuard proves the composition kept the quota
// behavior: the 429-with-explicit-quota-body normalization to 402 still runs
// through the shipped client (i.e. above the guard, on a permitted connection).
func TestF210QuotaAwarenessSurvivesGuard(t *testing.T) {
	t.Setenv("ARTEX_EGRESS_STRICT", "")

	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	srv := &http.Server{Handler: http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("content-type", "application/json")
		w.WriteHeader(http.StatusTooManyRequests)
		_, _ = fmt.Fprint(w, `{"error":{"code":"insufficient_quota","message":"You exceeded your current quota."}}`)
	})}
	go func() { _ = srv.Serve(ln) }()
	t.Cleanup(func() { _ = srv.Close() })

	client, err := quotaAwareHTTPClient("", "")
	if err != nil {
		t.Fatalf("quotaAwareHTTPClient: %v", err)
	}
	resp, err := client.Post("http://"+ln.Addr().String()+"/v1/chat/completions", "application/json", strings.NewReader(`{}`))
	if err != nil {
		t.Fatalf("post: %v", err)
	}
	defer func() { _ = resp.Body.Close() }()
	t.Logf("F210 quota layer: 429 + explicit quota body -> HTTP %d (want 402)", resp.StatusCode)
	if resp.StatusCode != http.StatusPaymentRequired {
		t.Fatalf("quota normalization lost: status=%d, want 402", resp.StatusCode)
	}
}

// TestF210ProductionPathEndToEnd is R186's ARM-A reproduced through the real
// entry points — agent.ConfigFrom -> Config.NewProvider -> llm.NewProvider ->
// the injected client — rather than the internal constructor. It is the arm the
// report's "all four ConfigFrom call sites" claim rests on.
func TestF210ProductionPathEndToEnd(t *testing.T) {
	t.Setenv("ARTEX_EGRESS_STRICT", "1")

	ln := newE650Listener(t)
	cfg := ConfigFrom("openai", "test-model", "http://0.0.0.0:"+ln.port()+"/v1", "test-key", "")
	prov, err := cfg.NewProvider()
	if err != nil {
		t.Fatalf("NewProvider: %v", err)
	}
	var streamErr error
	for _, e := range prov.Stream(t.Context(), llm.CompletionRequest{}) {
		if e != nil {
			streamErr = e
		}
	}
	time.Sleep(200 * time.Millisecond)
	got := ln.hits.Load()
	t.Logf("F210 e2e production path STRICT: ConfigFrom->NewProvider->Stream target 0.0.0.0:%s accept=%v err=%v",
		ln.port(), got > 0, streamErr)
	if got != 0 {
		t.Fatalf("production LLM path reached the listener under strict posture (accept=%d)", got)
	}
}

// TestF210GuardSurvivesConfiguredProxy closes F196's second hook on this path:
// with a proxy configured, the dial guard only ever sees the PROXY's address, so
// the request-target check inside the wrapped Transport.Proxy is what must judge
// 0.0.0.0. The proxy here is a listener that must never be asked to connect.
func TestF210GuardSurvivesConfiguredProxy(t *testing.T) {
	t.Setenv("ARTEX_EGRESS_STRICT", "")

	proxyLn := newE650Listener(t)
	client, err := quotaAwareHTTPClient("http://127.0.0.1:"+proxyLn.port(), "")
	if err != nil {
		t.Fatalf("quotaAwareHTTPClient with proxy: %v", err)
	}
	// Confirm the proxy function survived: the concrete type is still inspectable
	// and it is the guard's wrapper that governs the request target.
	qt, ok := client.Transport.(quotaAwareTransport)
	if !ok {
		t.Fatalf("transport is %T, want quotaAwareTransport", client.Transport)
	}
	tr, ok := qt.base.(*http.Transport)
	if !ok {
		t.Fatalf("base transport is %T, want *http.Transport (guard must keep the concrete type)", qt.base)
	}
	if tr.Proxy == nil {
		t.Fatalf("proxy function lost: guard must WRAP the configured proxy, not drop it")
	}
	req, err := http.NewRequest(http.MethodPost, "http://0.0.0.0:9/v1/chat/completions", strings.NewReader(`{}`))
	if err != nil {
		t.Fatal(err)
	}
	resp, doErr := client.Do(req)
	if doErr == nil {
		_ = resp.Body.Close()
	}
	time.Sleep(200 * time.Millisecond)
	t.Logf("F210 proxy mode: target 0.0.0.0:9 via proxy 127.0.0.1:%s -> proxyAccept=%v err=%v",
		proxyLn.port(), proxyLn.hits.Load() > 0, doErr)
	if proxyLn.hits.Load() != 0 {
		t.Fatalf("request to a refused target still reached the proxy (proxyAccept=%d)", proxyLn.hits.Load())
	}
	if doErr == nil || !strings.Contains(doErr.Error(), "safedial") {
		t.Fatalf("expected safedial to refuse at the request layer, got: %v", doErr)
	}
}
