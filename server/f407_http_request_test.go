package server

import (
	"context"
	"encoding/json"
	"io"
	"math"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Autumn-27/artex/traffic"
)

// f407LiveHTTPRequestExec mirrors the exact live `http_request` custom tool exec
// template stored in production so every regression case exercises the real shape.
var f407LiveHTTPRequestExec = json.RawMessage(`{
	"url": "{url}",
	"body": "{body}",
	"proxy": "{proxy}",
	"method": "{method}",
	"headers": {
		"Cookie": "{cookie}",
		"X-Real-IP": "{real_ip}",
		"User-Agent": "{ua}",
		"Content-Type": "{content_type}",
		"Authorization": "{authorization}",
		"X-Forwarded-For": "{xff}"
	},
	"timeout_ms": 30000,
	"use_recording_proxy": true
}`)

type f407HTTPResp struct {
	Status   int               `json:"status"`
	Body     string            `json:"body"`
	Headers  map[string]string `json:"headers"`
	FinalURL string            `json:"final_url"`
}

func TestF407LiveHTTPRequestMinimalCall(t *testing.T) {
	var gotMethod, gotBody string
	var gotContentLength int64
	var gotHeaders http.Header

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/start" {
			http.Redirect(w, r, "/landed", http.StatusFound)
			return
		}
		gotMethod = r.Method
		gotContentLength = r.ContentLength
		b, _ := io.ReadAll(r.Body)
		gotBody = string(b)
		gotHeaders = r.Header.Clone()
		w.Header().Add("X-Multi", "alpha")
		w.Header().Add("X-Multi", "beta")
		w.Header().Set("X-Server", "f407")
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte("minimal-ok"))
	}))
	defer srv.Close()

	// 1. Minimal call with only {"url": srv.URL}: defaults to GET, nil body,
	// zero empty template headers, rich response JSON.
	s := &Server{}
	res, err := s.runHTTPTool(context.Background(), f407LiveHTTPRequestExec, map[string]any{
		"url": srv.URL,
	}, nil)
	if err != nil {
		t.Fatalf("runHTTPTool err: %v", err)
	}
	if res.IsError {
		t.Fatalf("expected success, got error: %s", res.Flatten())
	}
	if gotMethod != http.MethodGet {
		t.Fatalf("method = %q, want GET", gotMethod)
	}
	if gotBody != "" || gotContentLength != 0 {
		t.Fatalf("GET request must not send body: len=%d body=%q", gotContentLength, gotBody)
	}
	for _, absent := range []string{"Cookie", "Authorization", "Content-Type", "X-Forwarded-For", "X-Real-Ip"} {
		if vals, exists := gotHeaders[absent]; exists {
			t.Errorf("omitted template header %q must be absent, got %v", absent, vals)
		}
	}
	if ua := gotHeaders.Get("User-Agent"); strings.Contains(ua, "{ua}") {
		t.Errorf("User-Agent leaked raw template placeholder: %q", ua)
	}

	var out f407HTTPResp
	if err := json.Unmarshal([]byte(res.Flatten()), &out); err != nil {
		t.Fatalf("unmarshal response JSON: %v (raw=%q)", err, res.Flatten())
	}
	if out.Status != 200 || out.Body != "minimal-ok" {
		t.Fatalf("status/body = %d/%q, want 200/minimal-ok", out.Status, out.Body)
	}
	if out.Headers["X-Server"] != "f407" {
		t.Fatalf("response headers missing X-Server=f407: %+v", out.Headers)
	}
	if out.Headers["X-Multi"] != "alpha, beta" {
		t.Fatalf("multi-value response header = %q, want %q", out.Headers["X-Multi"], "alpha, beta")
	}
	if out.FinalURL != srv.URL {
		t.Fatalf("final_url = %q, want %q", out.FinalURL, srv.URL)
	}

	// 2. Explicit empty string params must also skip headers & body and default to GET.
	resEmpty, err := s.runHTTPTool(context.Background(), f407LiveHTTPRequestExec, map[string]any{
		"url":           srv.URL + "/start",
		"method":        "   ",
		"body":          "",
		"cookie":        "",
		"authorization": " ",
		"content_type":  "",
		"xff":           "",
		"real_ip":       "",
		"ua":            "",
		"proxy":         "",
	}, nil)
	if err != nil || resEmpty.IsError {
		t.Fatalf("empty-string params call failed: err=%v res=%s", err, resEmpty.Flatten())
	}
	if gotMethod != http.MethodGet || gotBody != "" {
		t.Fatalf("empty-string call sent method=%q body=%q", gotMethod, gotBody)
	}
	for _, absent := range []string{"Cookie", "Authorization", "Content-Type", "X-Forwarded-For", "X-Real-Ip"} {
		if vals, exists := gotHeaders[absent]; exists {
			t.Errorf("empty-string template header %q must be absent, got %v", absent, vals)
		}
	}
	var outRedir f407HTTPResp
	if err := json.Unmarshal([]byte(resEmpty.Flatten()), &outRedir); err != nil {
		t.Fatalf("unmarshal redirect response: %v", err)
	}
	if outRedir.FinalURL != srv.URL+"/landed" {
		t.Fatalf("redirect final_url = %q, want %q", outRedir.FinalURL, srv.URL+"/landed")
	}
}

func TestF407LiveHTTPRequestFullPostDynamicHeadersAndTimeout(t *testing.T) {
	var gotMethod, gotBody string
	var gotHeaders http.Header

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/slow" {
			time.Sleep(1500 * time.Millisecond)
			w.WriteHeader(http.StatusOK)
			return
		}
		gotMethod = r.Method
		b, _ := io.ReadAll(r.Body)
		gotBody = string(b)
		gotHeaders = r.Header.Clone()
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusCreated)
		_, _ = w.Write([]byte(`{"created":true}`))
	}))
	defer srv.Close()

	s := &Server{}

	// 1. Full POST with every template header + dynamic map headers + dynamic timeout_ms.
	res, err := s.runHTTPTool(context.Background(), f407LiveHTTPRequestExec, map[string]any{
		"url":           srv.URL + "/api/items",
		"method":        "post",
		"body":          `{"name":"widget","count":3}`,
		"content_type":  "application/json",
		"authorization": "Bearer tok-123",
		"cookie":        "sid=abc; theme=dark",
		"xff":           "203.0.113.9",
		"real_ip":       "203.0.113.9",
		"ua":            "ARTEX-Probe/1.0",
		"headers": map[string]any{
			"X-Extra":       "ok",
			"X-Request-Num": float64(1234567),
			"X-Empty-Val":   "",
			"":              "ignored-empty-key",
			"X-Nil-Val":     nil,
		},
		"timeout_ms": float64(5000),
	}, nil)
	if err != nil || res.IsError {
		t.Fatalf("full POST failed: err=%v res=%s", err, res.Flatten())
	}
	if gotMethod != http.MethodPost {
		t.Fatalf("method = %q, want POST", gotMethod)
	}
	if gotBody != `{"name":"widget","count":3}` {
		t.Fatalf("body = %q", gotBody)
	}
	wantHeaders := map[string]string{
		"Content-Type":    "application/json",
		"Authorization":   "Bearer tok-123",
		"Cookie":          "sid=abc; theme=dark",
		"X-Forwarded-For": "203.0.113.9",
		"X-Real-Ip":       "203.0.113.9",
		"User-Agent":      "ARTEX-Probe/1.0",
		"X-Extra":         "ok",
		"X-Request-Num":   "1234567",
	}
	for k, want := range wantHeaders {
		if got := gotHeaders.Get(k); got != want {
			t.Errorf("header %s = %q, want %q", k, got, want)
		}
	}
	for _, skipped := range []string{"X-Empty-Val", "X-Nil-Val"} {
		if _, exists := gotHeaders[skipped]; exists {
			t.Errorf("empty/nil dynamic header %s must be skipped", skipped)
		}
	}
	var out f407HTTPResp
	if err := json.Unmarshal([]byte(res.Flatten()), &out); err != nil {
		t.Fatalf("unmarshal response: %v", err)
	}
	if out.Status != http.StatusCreated || out.FinalURL != srv.URL+"/api/items" {
		t.Fatalf("unexpected response: %+v", out)
	}

	// 2. Dynamic headers passed as JSON object string override static template headers cleanly.
	resJSONHdr, err := s.runHTTPTool(context.Background(), f407LiveHTTPRequestExec, map[string]any{
		"url":           srv.URL + "/override",
		"method":        "PUT",
		"authorization": "Bearer old",
		"headers":       `{"Authorization": "Bearer override", "X-From-JSON": "yes", "X-Blank": ""}`,
	}, nil)
	if err != nil || resJSONHdr.IsError {
		t.Fatalf("JSON-string dynamic headers failed: err=%v res=%s", err, resJSONHdr.Flatten())
	}
	if gotMethod != http.MethodPut {
		t.Fatalf("method = %q, want PUT", gotMethod)
	}
	if gotHeaders.Get("Authorization") != "Bearer override" || gotHeaders.Get("X-From-Json") != "yes" {
		t.Fatalf("JSON-string headers did not apply/override: %v", gotHeaders)
	}
	if _, exists := gotHeaders["X-Blank"]; exists {
		t.Fatalf("blank JSON-string dynamic header must be skipped")
	}

	// 3. Dynamic timeout_ms clamping helper covers float64, int, int64, json.Number, and bounds.
	timeoutCases := []struct {
		name   string
		in     any
		wantMs int
		wantOK bool
	}{
		{"float64 mid", float64(5000), 5000, true},
		{"float64 clamp low", float64(250), 1000, true},
		{"float64 clamp high", float64(999999), 300000, true},
		{"float64 zero ignored", float64(0), 0, false},
		{"float64 negative ignored", float64(-5), 0, false},
		{"float64 NaN ignored", math.NaN(), 0, false},
		{"float64 +Inf ignored", math.Inf(1), 0, false},
		{"int mid", int(4500), 4500, true},
		{"int clamp low", int(10), 1000, true},
		{"int64 clamp high", int64(500000), 300000, true},
		{"json.Number int", json.Number("8000"), 8000, true},
		{"json.Number float", json.Number("1200.5"), 1200, true},
		{"json.Number zero", json.Number("0"), 0, false},
		{"nil ignored", nil, 0, false},
	}
	for _, tc := range timeoutCases {
		got, ok := parseDynamicTimeoutMs(tc.in)
		if ok != tc.wantOK || got != tc.wantMs {
			t.Errorf("parseDynamicTimeoutMs(%s) = (%d, %v), want (%d, %v)", tc.name, got, ok, tc.wantMs, tc.wantOK)
		}
	}

	// 4. End-to-end dynamic timeout_ms=1000 enforces 1s deadline against 1.5s slow endpoint
	// (even though spec.TimeoutMs is 30000).
	start := time.Now()
	resTimeout, err := s.runHTTPTool(context.Background(), f407LiveHTTPRequestExec, map[string]any{
		"url":        srv.URL + "/slow",
		"timeout_ms": 500, // clamped to 1000ms
	}, nil)
	elapsed := time.Since(start)
	if err != nil {
		t.Fatalf("timeout test err: %v", err)
	}
	if !resTimeout.IsError {
		t.Fatalf("expected timeout error against 1.5s slow server, got %s", resTimeout.Flatten())
	}
	if elapsed < 800*time.Millisecond || elapsed > 4*time.Second {
		t.Fatalf("expected clamped ~1s timeout, elapsed=%v", elapsed)
	}
}

func TestF407ProxyPrecedenceAndRecordingProxyBypass(t *testing.T) {
	// Isolate from any host OS proxy env variables.
	t.Setenv("HTTP_PROXY", "")
	t.Setenv("HTTPS_PROXY", "")
	t.Setenv("ALL_PROXY", "")
	t.Setenv("http_proxy", "")
	t.Setenv("https_proxy", "")
	t.Setenv("all_proxy", "")
	t.Setenv("NO_PROXY", "")
	t.Setenv("no_proxy", "")

	var recordingHits, customHits, directHits atomic.Int32

	recordingProxy := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		recordingHits.Add(1)
		w.Header().Set("X-Via", "recording-proxy")
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte("via-recording:" + r.Host))
	}))
	defer recordingProxy.Close()

	customProxy := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		customHits.Add(1)
		w.Header().Set("X-Via", "custom-proxy")
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte("via-custom:" + r.Host))
	}))
	defer customProxy.Close()

	directTarget := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		directHits.Add(1)
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte("direct-ok"))
	}))
	defer directTarget.Close()

	m := &Manager{
		egressMode:  EgressModeManual,
		globalProxy: recordingProxy.URL,
		noProxy:     traffic.NormalizeNoProxy(""),
	}
	s := &Server{m: m}

	const remoteURL = "http://probe-target.example.invalid/check"

	// 1. Empty proxy + use_recording_proxy:true (from spec) -> routes through platform recording proxy.
	resRec, err := s.runHTTPTool(context.Background(), f407LiveHTTPRequestExec, map[string]any{
		"url": remoteURL,
	}, nil)
	if err != nil || resRec.IsError {
		t.Fatalf("recording proxy route failed: err=%v res=%s", err, resRec.Flatten())
	}
	if recordingHits.Load() != 1 || customHits.Load() != 0 {
		t.Fatalf("expected recordingHits=1 customHits=0, got %d/%d", recordingHits.Load(), customHits.Load())
	}
	var outRec f407HTTPResp
	_ = json.Unmarshal([]byte(resRec.Flatten()), &outRec)
	if outRec.Body != "via-recording:probe-target.example.invalid" || outRec.Headers["X-Via"] != "recording-proxy" {
		t.Fatalf("unexpected recording proxy response: %+v", outRec)
	}

	// 2. Explicit proxy param routes through customProxy EVEN WHEN use_recording_proxy:true!
	resCustom, err := s.runHTTPTool(context.Background(), f407LiveHTTPRequestExec, map[string]any{
		"url":   remoteURL,
		"proxy": customProxy.URL,
	}, nil)
	if err != nil || resCustom.IsError {
		t.Fatalf("custom proxy route failed: err=%v res=%s", err, resCustom.Flatten())
	}
	if customHits.Load() != 1 || recordingHits.Load() != 1 {
		t.Fatalf("expected customHits=1 recordingHits=1, got custom=%d recording=%d", customHits.Load(), recordingHits.Load())
	}
	var outCustom f407HTTPResp
	_ = json.Unmarshal([]byte(resCustom.Flatten()), &outCustom)
	if outCustom.Body != "via-custom:probe-target.example.invalid" || outCustom.Headers["X-Via"] != "custom-proxy" {
		t.Fatalf("unexpected custom proxy response: %+v", outCustom)
	}

	// 3. Static spec without "{proxy}" template also honors dynamic params["proxy"].
	noProxyTmplExec := json.RawMessage(`{"method":"GET","url":"{url}","use_recording_proxy":true}`)
	resFallbackParam, err := s.runHTTPTool(context.Background(), noProxyTmplExec, map[string]any{
		"url":   remoteURL,
		"proxy": customProxy.URL,
	}, nil)
	if err != nil || resFallbackParam.IsError {
		t.Fatalf("fallback params[proxy] route failed: err=%v res=%s", err, resFallbackParam.Flatten())
	}
	if customHits.Load() != 2 || recordingHits.Load() != 1 {
		t.Fatalf("expected customHits=2 recordingHits=1, got custom=%d recording=%d", customHits.Load(), recordingHits.Load())
	}

	// 4. proxy: "direct" bypasses BOTH recording proxy AND stray HTTP_PROXY env var!
	trDirect, err := s.httpProxyTransport(httpExec{Proxy: "direct", UseRecordingProxy: true})
	if err != nil || trDirect == nil || trDirect.Proxy != nil {
		t.Fatalf("proxy=direct with UseRecordingProxy=true must return explicit direct transport, got (%v, %v)", trDirect, err)
	}
	t.Setenv("HTTP_PROXY", recordingProxy.URL)
	t.Setenv("http_proxy", recordingProxy.URL)
	resDirect, err := s.runHTTPTool(context.Background(), f407LiveHTTPRequestExec, map[string]any{
		"url":   directTarget.URL,
		"proxy": "direct",
	}, nil)
	if err != nil || resDirect.IsError {
		t.Fatalf("proxy=direct call failed: err=%v res=%s", err, resDirect.Flatten())
	}
	if directHits.Load() != 1 || recordingHits.Load() != 1 {
		t.Fatalf("proxy=direct expected directHits=1 recordingHits=1, got direct=%d recording=%d", directHits.Load(), recordingHits.Load())
	}

	// 5. use_recording_proxy: false (bool and "false" string) bypasses recording proxy.
	t.Setenv("HTTP_PROXY", "")
	t.Setenv("http_proxy", "")
	for _, rawFlag := range []any{false, "false", "FALSE"} {
		resBypass, err := s.runHTTPTool(context.Background(), f407LiveHTTPRequestExec, map[string]any{
			"url":                 directTarget.URL,
			"use_recording_proxy": rawFlag,
		}, nil)
		if err != nil || resBypass.IsError {
			t.Fatalf("use_recording_proxy=%v failed: err=%v res=%s", rawFlag, err, resBypass.Flatten())
		}
	}
	if directHits.Load() != 4 || recordingHits.Load() != 1 {
		t.Fatalf("use_recording_proxy=false must bypass recording proxy: direct=%d recording=%d", directHits.Load(), recordingHits.Load())
	}
	// Verify via transport directly that UseRecordingProxy=false does NOT pick up m.ProxyAddr().
	trNoRec, err := s.httpProxyTransport(httpExec{UseRecordingProxy: false})
	if err != nil {
		t.Fatalf("httpProxyTransport(UseRecordingProxy=false): %v", err)
	}
	if trNoRec != nil && trNoRec.Proxy != nil {
		reqPub, _ := http.NewRequest(http.MethodGet, remoteURL, nil)
		if pu, _ := trNoRec.Proxy(reqPub); pu != nil {
			t.Fatalf("UseRecordingProxy=false unexpectedly selected proxy %v", pu)
		}
	}

	// 6. Dynamic use_recording_proxy: true / "true" overrides spec use_recording_proxy: false.
	noRecSpec := json.RawMessage(`{"method":"GET","url":"{url}","proxy":"{proxy}","use_recording_proxy":false}`)
	for _, rawFlag := range []any{true, "true"} {
		resEnableRec, err := s.runHTTPTool(context.Background(), noRecSpec, map[string]any{
			"url":                 remoteURL,
			"use_recording_proxy": rawFlag,
		}, nil)
		if err != nil || resEnableRec.IsError {
			t.Fatalf("dynamic use_recording_proxy=%v failed: err=%v res=%s", rawFlag, err, resEnableRec.Flatten())
		}
	}
	if recordingHits.Load() != 3 {
		t.Fatalf("expected recordingHits=3 after dynamic enable, got %d", recordingHits.Load())
	}
}

func TestF407InvalidRenderedProxyFailsClosed(t *testing.T) {
	var targetHits atomic.Int32
	target := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		targetHits.Add(1)
		w.WriteHeader(http.StatusOK)
	}))
	defer target.Close()

	// Even when Manager has an active recording proxy and spec sets use_recording_proxy:true,
	// an invalid caller-provided proxy must fail closed rather than falling back to recording or direct.
	m := &Manager{
		egressMode:  EgressModeManual,
		globalProxy: "http://127.0.0.1:17890",
		noProxy:     traffic.NormalizeNoProxy(""),
	}
	s := &Server{m: m}

	for _, badProxy := range []string{
		"ftp://127.0.0.1:21",
		"://malformed",
		"http://",
		"127.0.0.1:8080",
	} {
		res, err := s.runHTTPTool(context.Background(), f407LiveHTTPRequestExec, map[string]any{
			"url":   target.URL,
			"proxy": badProxy,
		}, nil)
		if err != nil {
			t.Fatalf("runHTTPTool(%q) returned Go error: %v", badProxy, err)
		}
		if !res.IsError {
			t.Errorf("invalid rendered proxy %q must fail closed (IsError=true), got %s", badProxy, res.Flatten())
		}
	}
	if targetHits.Load() != 0 {
		t.Fatalf("invalid rendered proxy failed open and hit target %d times", targetHits.Load())
	}
}

func TestF407RenderHTTPTemplateEdgeCases(t *testing.T) {
	cases := []struct {
		name   string
		tmpl   string
		params map[string]any
		want   string
	}{
		{"omitted placeholder collapses", "{method}", map[string]any{"url": "http://x"}, ""},
		{"present placeholder renders", "{method}", map[string]any{"method": "POST"}, "POST"},
		{"json literal preserved", `{"flag":"{flag}"}`, map[string]any{"flag": "CTF{ok}"}, `{"flag":"CTF{ok}"}`},
		{"json literal with omitted opt", `{"a":"{a}","b":"{b}"}`, map[string]any{"a": "1"}, `{"a":"1","b":""}`},
		{"empty json object preserved", `{}`, nil, `{}`},
		{"no nested rescan", `{a}`, map[string]any{"a": "{b}", "b": "INJECT"}, `{b}`},
		{"unterminated brace kept", `abc{unterminated`, nil, `abc{unterminated`},
	}
	for _, tc := range cases {
		if got := renderHTTPTemplate(tc.tmpl, tc.params); got != tc.want {
			t.Errorf("%s: renderHTTPTemplate(%q) = %q, want %q", tc.name, tc.tmpl, got, tc.want)
		}
	}

	// Missing URL placeholder must yield explicit empty URL error rather than sending literal "{url}".
	res, err := (&Server{}).runHTTPTool(context.Background(), f407LiveHTTPRequestExec, map[string]any{}, nil)
	if err != nil || !res.IsError || !strings.Contains(res.Flatten(), "http url 为空") {
		t.Fatalf("missing {url} expected empty url error, got err=%v res=%+v", err, res)
	}
}
