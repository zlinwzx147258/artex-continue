package agent

import (
	"bytes"
	"context"
	"io"
	"net/http"
	"runtime"
	"strings"
	"testing"
	"time"
)

// noiseReader yields n bytes that never match the quota/rate-limit patterns, so
// classification has to actually read the bytes rather than short-circuit.
type noiseReader struct{ left int64 }

func (r *noiseReader) Read(p []byte) (int, error) {
	if r.left <= 0 {
		return 0, io.EOF
	}
	if int64(len(p)) > r.left {
		p = p[:r.left]
	}
	for i := range p {
		p[i] = 'x'
	}
	r.left -= int64(len(p))
	return len(p), nil
}

// quotaPrefixReader emits a real quota message first (so the classification path
// is exercised for real) and then pads out to total bytes.
type quotaPrefixReader struct {
	prefix io.Reader
	padv   *noiseReader
}

func (r *quotaPrefixReader) Read(p []byte) (int, error) {
	if r.prefix != nil {
		n, err := r.prefix.Read(p)
		if n > 0 {
			return n, nil
		}
		if err == io.EOF {
			r.prefix = nil
		} else {
			return n, err
		}
	}
	return r.padv.Read(p)
}

func heapAlloc() uint64 {
	runtime.GC()
	var ms runtime.MemStats
	runtime.ReadMemStats(&ms)
	return ms.HeapAlloc
}

// totalAlloc is cumulative bytes ever allocated and never decreases, so unlike
// HeapAlloc it is immune to GC timing. It is the honest metric for "how much
// memory did this read hand to the allocator" — i.e. exactly the OOM risk.
func totalAlloc() uint64 {
	var ms runtime.MemStats
	runtime.ReadMemStats(&ms)
	return ms.TotalAlloc
}

// TestF122QuotaErrorBodyIsBounded is the red/green evidence for the F116 OOM:
// the same oversized 429 body is read through the pre-fix pattern (unbounded
// io.ReadAll) and the shipped RoundTrip, and bytes allocated are compared. The
// baseline proves the hazard is real; the fixed path proves the buffer is
// bounded while the quota verdict is still reached.
func TestF122QuotaErrorBodyIsBounded(t *testing.T) {
	const bodyBytes = 64 << 20 // 64 MiB "malicious gateway" 429 body

	// --- baseline: the exact pre-fix expression, io.ReadAll over the raw body ---
	baseBefore := totalAlloc()
	baseBody, err := io.ReadAll(io.LimitReader(&noiseReader{left: bodyBytes}, bodyBytes))
	if err != nil {
		t.Fatalf("baseline read: %v", err)
	}
	baselineAlloc := int64(totalAlloc() - baseBefore)
	baselineBytes := len(baseBody)

	// --- fixed path: the shipped transport ---
	transport := quotaAwareTransport{base: roundTripperFunc(func(*http.Request) (*http.Response, error) {
		return &http.Response{
			StatusCode: http.StatusTooManyRequests,
			Status:     "429 Too Many Requests",
			Body: io.NopCloser(&quotaPrefixReader{
				prefix: strings.NewReader(`{"error":{"code":"insufficient_quota","message":"You exceeded your current quota"}}`),
				padv:   &noiseReader{left: bodyBytes},
			}),
			Header: make(http.Header),
		}, nil
	})}
	req, err := http.NewRequestWithContext(context.Background(), http.MethodPost, "https://example.invalid", nil)
	if err != nil {
		t.Fatal(err)
	}

	before := totalAlloc()
	resp, err := transport.RoundTrip(req)
	if err != nil {
		t.Fatalf("round trip: %v", err)
	}
	fixedAlloc := int64(totalAlloc() - before)

	got, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatalf("read normalized body: %v", err)
	}
	resp.Body.Close()

	t.Logf("F122 evidence: gateway 429 body=%d MiB | PRE-FIX io.ReadAll: allocated=%d MiB, read=%d bytes | POST-FIX RoundTrip: allocated=%d MiB, read=%d bytes",
		bodyBytes>>20, baselineAlloc>>20, baselineBytes, fixedAlloc>>20, len(got))

	// Baseline must demonstrate the hazard: the whole 64 MiB is handed to the heap.
	if baselineBytes != bodyBytes {
		t.Fatalf("baseline read %d bytes, want %d (test setup broken)", baselineBytes, bodyBytes)
	}
	if baselineAlloc < int64(bodyBytes) {
		t.Fatalf("baseline allocated only %d bytes for a %d-byte body; hazard not reproduced", baselineAlloc, bodyBytes)
	}

	// The fix: bounded allocation, whatever the gateway sends.
	if len(got) > maxErrorBodyBytes {
		t.Fatalf("normalized body is %d bytes, exceeds cap %d", len(got), maxErrorBodyBytes)
	}
	if fixedAlloc >= int64(8<<20) {
		t.Fatalf("post-fix allocation %d bytes is still unbounded (want < 8 MiB)", fixedAlloc)
	}
	// The decisive ratio: the fix must cut allocation by more than an order of
	// magnitude for the same hostile input.
	if fixedAlloc*10 >= baselineAlloc {
		t.Fatalf("post-fix allocation %d is not an order of magnitude below baseline %d", fixedAlloc, baselineAlloc)
	}

	// Behaviour preserved: the oversize body was still classified as
	// quota-exhausted and normalized to 402.
	if resp.StatusCode != http.StatusPaymentRequired {
		t.Fatalf("status=%d, want 402 (quota prefix must still be classified)", resp.StatusCode)
	}
	if !IsQuotaExhaustedMessage(string(got)) {
		t.Fatalf("quota message lost from normalized body")
	}
}

// TestF122NormalErrorBodyUnchanged pins the no-regression contract: ordinary
// 429 bodies pass through byte-identical, and the quota/rate-limit split is
// unaffected by the cap.
func TestF122NormalErrorBodyUnchanged(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name       string
		body       string
		wantStatus int
	}{
		{"quota", `{"error":{"code":"insufficient_quota"}}`, http.StatusPaymentRequired},
		{"auth in body stays 429", `status 401: insufficient_quota`, http.StatusTooManyRequests},
		{"plain rate limit", `{"message":"rate limit exceeded"}`, http.StatusTooManyRequests},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			transport := quotaAwareTransport{base: roundTripperFunc(func(*http.Request) (*http.Response, error) {
				return &http.Response{
					StatusCode: http.StatusTooManyRequests,
					Status:     "429 Too Many Requests",
					Body:       io.NopCloser(strings.NewReader(tc.body)),
					Header:     make(http.Header),
				}, nil
			})}
			req, _ := http.NewRequestWithContext(context.Background(), http.MethodPost, "https://example.invalid", nil)
			resp, err := transport.RoundTrip(req)
			if err != nil {
				t.Fatal(err)
			}
			defer resp.Body.Close()
			if resp.StatusCode != tc.wantStatus {
				t.Fatalf("status=%d, want %d", resp.StatusCode, tc.wantStatus)
			}
			got, err := io.ReadAll(resp.Body)
			if err != nil {
				t.Fatal(err)
			}
			if string(got) != tc.body {
				t.Fatalf("body=%q, want byte-identical %q", got, tc.body)
			}
			if resp.ContentLength != int64(len(tc.body)) {
				t.Fatalf("ContentLength=%d, want %d", resp.ContentLength, len(tc.body))
			}
		})
	}
}

// TestF122QuotaMarkerBeyondCapIsUnclassifiable documents the boundary honestly:
// when the entire quota signal sits past the cap the body is clipped before it,
// so the response keeps its 429 and is treated as a transient rate limit. This
// is a downgrade of classification, never a wrong failover.
func TestF122QuotaMarkerBeyondCapIsUnclassifiable(t *testing.T) {
	pad := strings.Repeat("x", maxErrorBodyBytes+1024)
	transport := quotaAwareTransport{base: roundTripperFunc(func(*http.Request) (*http.Response, error) {
		return &http.Response{
			StatusCode: http.StatusTooManyRequests,
			Status:     "429 Too Many Requests",
			Body:       io.NopCloser(strings.NewReader(pad + `insufficient_quota`)),
			Header:     make(http.Header),
		}, nil
	})}
	req, _ := http.NewRequestWithContext(context.Background(), http.MethodPost, "https://example.invalid", nil)
	resp, err := transport.RoundTrip(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	got, _ := io.ReadAll(resp.Body)
	if len(got) != maxErrorBodyBytes {
		t.Fatalf("clipped body %d bytes, want exactly %d", len(got), maxErrorBodyBytes)
	}
	if resp.StatusCode != http.StatusTooManyRequests {
		t.Fatalf("status=%d, want 429 (signal is past the cap, so classification must not fire)", resp.StatusCode)
	}
}

// TestF122LLMClientHeaderTimeoutOnly asserts the timeout policy: the LLM client
// gets a pre-header deadline but deliberately no whole-request timeout, because
// streaming answers legitimately outlive any fixed wall clock.
func TestF122LLMClientHeaderTimeoutOnly(t *testing.T) {
	t.Parallel()
	client, err := quotaAwareHTTPClient("", "")
	if err != nil {
		t.Fatal(err)
	}
	if client.Timeout != 0 {
		t.Fatalf("Client.Timeout=%v, must stay 0 so long streams are not cut off", client.Timeout)
	}
	qt, ok := client.Transport.(quotaAwareTransport)
	if !ok {
		t.Fatalf("transport is %T, want quotaAwareTransport", client.Transport)
	}
	tr, ok := qt.base.(*http.Transport)
	if !ok {
		t.Fatalf("base transport is %T, want *http.Transport", qt.base)
	}
	if tr.ResponseHeaderTimeout != llmResponseHeaderTimeout {
		t.Fatalf("ResponseHeaderTimeout=%v, want %v", tr.ResponseHeaderTimeout, llmResponseHeaderTimeout)
	}
	if tr.ResponseHeaderTimeout <= 0 || tr.ResponseHeaderTimeout > 5*time.Minute {
		t.Fatalf("ResponseHeaderTimeout=%v is outside a sane pre-header range", tr.ResponseHeaderTimeout)
	}
	if tr.IdleConnTimeout <= 0 || tr.TLSHandshakeTimeout <= 0 {
		t.Fatalf("stdlib transport timeouts were lost: idle=%v tls=%v", tr.IdleConnTimeout, tr.TLSHandshakeTimeout)
	}
}

// TestF122RequestSnapshotIsBounded covers the second unbounded read on the same
// path: the outgoing-request copy taken for LLM recording.
func TestF122RequestSnapshotIsBounded(t *testing.T) {
	const bodyBytes = 48 << 20
	// bytes.Reader is what norma builds every model request from, so this mirrors
	// the real path (and is the reason net/http populates GetBody at all).
	req, err := http.NewRequest(http.MethodPost, "https://example.invalid", bytes.NewReader(make([]byte, bodyBytes)))
	if err != nil {
		t.Fatal(err)
	}
	if req.GetBody == nil {
		t.Skip("net/http did not populate GetBody for this body type")
	}
	before := totalAlloc()
	got := requestBodySnapshot(req)
	alloc := int64(totalAlloc() - before)
	t.Logf("F122 request snapshot: source=%d MiB snapshot=%d bytes allocated=%d MiB",
		bodyBytes>>20, len(got), alloc>>20)
	if len(got) > maxRequestSnapshotBytes {
		t.Fatalf("snapshot is %d bytes, exceeds cap %d", len(got), maxRequestSnapshotBytes)
	}
}
