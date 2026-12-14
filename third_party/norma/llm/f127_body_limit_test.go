package llm

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"runtime"
	"strings"
	"testing"
)

// ---- F127: bounded response-body reads ----
//
// F122 measured the unbounded read on the retry path at ~170 MiB allocated for a
// 32 MiB response body. These tests reuse F122's method — runtime.MemStats
// TotalAlloc, which counts every byte ever allocated and is therefore immune to
// when the GC happens to run — instead of trusting a heap sample a collection can
// flatter.
//
// The oversized-body cases drive a synthetic http.RoundTripper rather than an
// httptest server: an in-process server writing N bytes allocates its own N bytes,
// which would land in the same TotalAlloc figure and hide what the CLIENT did. The
// filler body also generates its bytes per Read, so a 256 MiB test costs a 64 KiB
// buffer rather than a 256 MiB array.

const f127BigBody = 32 << 20 // 32 MiB: the size F122 proved the OOM with

// fillerBody is an endless run of one byte; Read never allocates.
type fillerBody struct {
	remaining int64
	b         byte
}

func (f *fillerBody) Read(p []byte) (int, error) {
	if f.remaining <= 0 {
		return 0, io.EOF
	}
	n := len(p)
	if int64(n) > f.remaining {
		n = int(f.remaining)
	}
	for i := 0; i < n; i++ {
		p[i] = f.b
	}
	f.remaining -= int64(n)
	return n, nil
}

// fillerTransport answers every request with a content-type-json response of n
// filler bytes under the given status, allocating nothing per byte written.
type fillerTransport struct {
	n      int64
	status int
}

func (t fillerTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	h := make(http.Header)
	h.Set("content-type", "application/json")
	return &http.Response{
		StatusCode:    t.status,
		Header:        h,
		Body:          io.NopCloser(&fillerBody{remaining: t.n, b: 'x'}),
		ContentLength: -1, // unknown/length-agnostic, the realistic hostile case
		Request:       req,
	}, nil
}

func fillerCfg(url string, tr http.RoundTripper, format Format) Config {
	return Config{
		Format: format, BaseURL: url, APIKey: "k", Model: "m",
		MaxRetries: -1, // no retries: measure one read, not four
		HTTPClient: &http.Client{Transport: tr},
	}
}

// allocDelta reports how many bytes fn allocated in total.
func allocDelta(fn func()) uint64 {
	var before, after runtime.MemStats
	runtime.GC()
	runtime.ReadMemStats(&before)
	fn()
	runtime.ReadMemStats(&after)
	return after.TotalAlloc - before.TotalAlloc
}

func mib(n uint64) string { return fmt.Sprintf("%.1f MiB", float64(n)/(1<<20)) }

// TestF127RetryPathRed is the RED baseline: the pre-F127 code path, verbatim, over
// a 32 MiB non-200 body. This is F122's reproduction.
func TestF127RetryPathRed(t *testing.T) {
	const url = "http://f127.invalid/v1/chat/completions"
	client := &http.Client{Transport: fillerTransport{n: f127BigBody, status: http.StatusInternalServerError}}

	var n int
	got := allocDelta(func() {
		req, err := http.NewRequest(http.MethodPost, url, bytes.NewReader([]byte(`{}`)))
		if err != nil {
			t.Fatalf("NewRequest: %v", err)
		}
		resp, err := client.Do(req)
		if err != nil {
			t.Fatalf("Do: %v", err)
		}
		data, _ := io.ReadAll(resp.Body) // <-- the unbounded line F127 replaces
		resp.Body.Close()
		n = len(data)
	})
	if n != f127BigBody {
		t.Fatalf("control read %d bytes, want %d", n, f127BigBody)
	}
	t.Logf("RED  unbounded io.ReadAll: %d MiB body -> %s allocated (F122 measured ~170 MiB)", f127BigBody>>20, mib(got))
	if got <= 8*maxErrorBodyBytes {
		t.Fatalf("control allocated only %s; the test cannot distinguish bounded from unbounded", mib(got))
	}
}

// TestF127RetryPathGreen is the GREEN half: the same 32 MiB non-200 body through
// the fixed retry path must stay bounded while keeping the status and an explicit
// truncation marker. F122's exact reproduction, now defused.
func TestF127RetryPathGreen(t *testing.T) {
	const url = "http://f127.invalid/v1/chat/completions"
	cfg := fillerCfg(url, fillerTransport{n: f127BigBody, status: http.StatusInternalServerError}, FormatOpenAI)

	var err error
	got := allocDelta(func() {
		_, err = doStream(context.Background(), cfg, url, []byte(`{}`), func(*http.Request) {}, "openai")
	})
	if err == nil {
		t.Fatal("want an error for a 500 response")
	}
	msg := err.Error()
	if !strings.Contains(msg, "status 500") {
		t.Fatalf("status must survive truncation, got %q", tail(msg, 120))
	}
	if !strings.Contains(msg, fmt.Sprintf("[truncated at %d bytes]", maxErrorBodyBytes)) {
		t.Fatalf("error text must state the truncation, got %d bytes ending %q", len(msg), tail(msg, 80))
	}
	if len(msg) > maxErrorBodyBytes+4096 {
		t.Fatalf("error text is %d bytes, want <= %d: the body was not bounded", len(msg), maxErrorBodyBytes+4096)
	}
	t.Logf("GREEN retry path: %d MiB body -> %s allocated, error text %d bytes", f127BigBody>>20, mib(got), len(msg))
	if got > 8*maxErrorBodyBytes {
		t.Fatalf("retry path allocated %s for a 32 MiB body, want <= %s", mib(got), mib(8*maxErrorBodyBytes))
	}
}

// TestF127CompletionPathsRejectOversizedBody covers the three Complete() readers.
// The body is 256 MiB — 8x the cap — so a passing allocation figure proves the read
// is bounded by the CAP and not merely by the response size.
func TestF127CompletionPathsRejectOversizedBody(t *testing.T) {
	const huge = 8 * maxCompletionBodyBytes // 256 MiB
	for _, tc := range []struct {
		name   string
		format Format
	}{
		{"anthropic", FormatAnthropic},
		{"openai", FormatOpenAI},
		{"openai-responses", FormatOpenAIResponses},
	} {
		t.Run(tc.name, func(t *testing.T) {
			const url = "http://f127.invalid/v1/complete"
			cfg := fillerCfg(url, fillerTransport{n: huge, status: http.StatusOK}, tc.format)
			p, err := NewProvider(cfg)
			if err != nil {
				t.Fatalf("NewProvider: %v", err)
			}
			var cerr error
			got := allocDelta(func() {
				_, _, _, cerr = p.Complete(context.Background(), CompletionRequest{Messages: []Message{UserText("go")}})
			})
			if cerr == nil {
				t.Fatal("want an error for a body over the completion cap")
			}
			if !strings.Contains(cerr.Error(), "exceeds") || !strings.Contains(cerr.Error(), "32 MiB") {
				t.Fatalf("error must name the limit, got %q", cerr.Error())
			}
			t.Logf("%s: %d MiB body -> %s allocated (cap %s), err=%q",
				tc.name, huge>>20, mib(got), mib(maxCompletionBodyBytes), cerr.Error())
			// The body is 8x the cap; anything near the body size means the read
			// was not bounded. Allow generous slack for the probe byte, the error
			// string and transport bookkeeping.
			if got > 3*uint64(maxCompletionBodyBytes) {
				t.Fatalf("%s allocated %s for a %d MiB body, want <= %s (cap-bounded)",
					tc.name, mib(got), huge>>20, mib(3*uint64(maxCompletionBodyBytes)))
			}
		})
	}
}

// TestF127CompletionBodyPassthrough proves the cap does not damage legitimate
// traffic: a realistic 64 KiB answer — with a marker at the very end — must arrive
// byte-for-byte, tail included, on all three adapters, over a real HTTP server.
func TestF127CompletionBodyPassthrough(t *testing.T) {
	const head, tailMarker = "HEAD-", "TAIL-MARKER-END"
	text := head + strings.Repeat("x", 64<<10) + tailMarker
	quoted, err := json.Marshal(text)
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}
	q := string(quoted) // a JSON string literal, escaping already applied

	for _, tc := range []struct {
		name string
		body string
		fmt_ Format
	}{
		{"anthropic", `{"type":"message","content":[{"type":"text","text":` + q + `}],"stop_reason":"end_turn","usage":{"input_tokens":3,"output_tokens":4}}`, FormatAnthropic},
		{"openai", `{"choices":[{"message":{"content":` + q + `},"finish_reason":"stop"}],"usage":{"prompt_tokens":3,"completion_tokens":4}}`, FormatOpenAI},
		{"openai-responses", `{"status":"completed","output":[{"type":"message","role":"assistant","content":[{"type":"output_text","text":` + q + `}]}],"usage":{"input_tokens":3,"output_tokens":4}}`, FormatOpenAIResponses},
	} {
		t.Run(tc.name, func(t *testing.T) {
			payload := tc.body
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("content-type", "application/json")
				w.Write([]byte(payload))
			}))
			defer srv.Close()

			p, err := NewProvider(Config{Format: tc.fmt_, BaseURL: srv.URL, APIKey: "k", Model: "m"})
			if err != nil {
				t.Fatalf("NewProvider: %v", err)
			}
			msg, stop, usage, err := p.Complete(context.Background(), CompletionRequest{Messages: []Message{UserText("go")}})
			if err != nil {
				t.Fatalf("Complete: %v", err)
			}
			if got := msg.Text(); got != text {
				t.Fatalf("text differs: len=%d want %d, head=%q tail=%q", len(got), len(text), headOf(got, 8), tail(got, 24))
			}
			if !strings.HasPrefix(msg.Text(), head) || !strings.HasSuffix(msg.Text(), tailMarker) {
				t.Fatalf("payload was cut: head=%q tail=%q", headOf(msg.Text(), 8), tail(msg.Text(), 24))
			}
			if usage.InputTokens != 3 || usage.OutputTokens != 4 {
				t.Fatalf("usage=%+v", usage)
			}
			if stop == "" {
				t.Fatal("stop reason lost")
			}
		})
	}
}

// TestF127RetryClassificationStillWorks pins the property the retry path's body
// read exists for: a quota marker arriving late in a large-but-legal body must
// still be visible in the error text, so downstream retry/quota classification
// keeps making the same decision.
func TestF127RetryClassificationStillWorks(t *testing.T) {
	// 900 KiB of padding, then the marker — inside the 1 MiB cap, so nothing is
	// truncated away from the part that matters.
	pad := strings.Repeat("p", 900<<10)
	payload := `{"error":{"message":"` + pad + ` insufficient_quota: account balance is too low"}}`
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusInternalServerError)
		w.Write([]byte(payload))
	}))
	defer srv.Close()

	cfg := Config{Format: FormatOpenAI, BaseURL: srv.URL, APIKey: "k", Model: "m", MaxRetries: -1}
	_, err := doStream(context.Background(), cfg, srv.URL, []byte(`{}`), func(*http.Request) {}, "openai")
	if err == nil {
		t.Fatal("want an error")
	}
	if !strings.Contains(err.Error(), "insufficient_quota") {
		t.Fatalf("quota marker lost from a %d-byte body: %q", len(payload), tail(err.Error(), 200))
	}
	if strings.Contains(err.Error(), "[truncated") {
		t.Fatal("a body under the cap must not be reported as truncated")
	}
}

// TestF127RetryStatusAlwaysSurvives is the worst case for the retry path: nothing
// useful is inside the cap. The status must still be reported, and the truncation
// must be explicit rather than a silent cut.
func TestF127RetryStatusAlwaysSurvives(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusBadGateway)
		w.Write([]byte(strings.Repeat("z", int(maxErrorBodyBytes)+(1<<20))))
	}))
	defer srv.Close()

	cfg := Config{Format: FormatOpenAI, BaseURL: srv.URL, APIKey: "k", Model: "m", MaxRetries: -1}
	_, err := doStream(context.Background(), cfg, srv.URL, []byte(`{}`), func(*http.Request) {}, "openai")
	if err == nil {
		t.Fatal("want an error")
	}
	if !strings.Contains(err.Error(), "status 502") {
		t.Fatalf("status lost: %q", tail(err.Error(), 120))
	}
	if !strings.Contains(err.Error(), "[truncated") {
		t.Fatalf("silent truncation: %q", tail(err.Error(), 120))
	}
}

// TestF127HelperBoundaries pins the off-by-one at the cap: exactly limit bytes is
// legal, limit+1 is not. LimitReader alone cannot tell those apart, which is why
// both helpers probe with limit+1.
func TestF127HelperBoundaries(t *testing.T) {
	const limit = 1024
	resp := func(s string) *http.Response {
		return &http.Response{Body: io.NopCloser(strings.NewReader(s))}
	}

	got, err := readBoundedBody("test", resp(strings.Repeat("a", limit)), limit)
	if err != nil || len(got) != limit {
		t.Fatalf("exactly limit: len=%d err=%v, want %d/nil", len(got), err, limit)
	}

	if _, err := readBoundedBody("test", resp(strings.Repeat("a", limit+1)), limit); err == nil {
		t.Fatal("limit+1 must be rejected")
	} else if !strings.Contains(err.Error(), "exceeds") {
		t.Fatalf("unexpected error: %v", err)
	}

	prefix, truncated := readBoundedPrefix(resp(strings.Repeat("a", limit)), limit)
	if truncated || len(prefix) != limit {
		t.Fatalf("exactly limit: truncated=%v len=%d", truncated, len(prefix))
	}
	prefix, truncated = readBoundedPrefix(resp(strings.Repeat("a", limit+1)), limit)
	if !truncated || len(prefix) != limit {
		t.Fatalf("limit+1: truncated=%v len=%d, want true/%d", truncated, len(prefix), limit)
	}
	// The prefix is what is kept, so it must be the START of the body.
	if string(prefix) != strings.Repeat("a", limit) {
		t.Fatal("kept bytes are not the body prefix")
	}
}

func headOf(s string, n int) string {
	if len(s) < n {
		return s
	}
	return s[:n]
}

func tail(s string, n int) string {
	if len(s) < n {
		return s
	}
	return s[len(s)-n:]
}
