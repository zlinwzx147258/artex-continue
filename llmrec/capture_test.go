package llmrec

import (
	"context"
	"io"
	"strings"
	"testing"
)

func TestCaptureFromNilAndMissing(t *testing.T) {
	var nilCtx context.Context // the transport reaches here on any unrecorded call
	if CaptureFrom(nilCtx) != nil {
		t.Fatal("nil context should yield no capture")
	}
	if CaptureFrom(context.Background()) != nil {
		t.Fatal("bare context should yield no capture")
	}
}

// A nil *Capture is the "recording off" path: the transport calls these on every
// request, so they must all be no-ops rather than panics.
func TestNilCaptureIsInert(t *testing.T) {
	var c *Capture
	c.SetRequest("body")
	if got := c.RawRequest(); got != "" {
		t.Fatalf("RawRequest()=%q want empty", got)
	}
	if got := c.RawResponse(); got != "" {
		t.Fatalf("RawResponse()=%q want empty", got)
	}
	rc := io.NopCloser(strings.NewReader("x"))
	if c.TeeResponse(200, rc) != rc {
		t.Fatal("nil capture must pass the body through untouched")
	}
}

func TestCaptureSingleAttemptKeepsBytesVerbatim(t *testing.T) {
	ctx, c := NewCapture(context.Background())
	if CaptureFrom(ctx) != c {
		t.Fatal("capture not retrievable from its own context")
	}
	c.SetRequest(`{"model":"x"}`)
	// Retries re-send identical bytes; only the first is kept.
	c.SetRequest(`{"model":"ignored"}`)

	const sse = "event: message_start\ndata: {\"type\":\"message_start\"}\n\nevent: message_stop\ndata: {}\n\n"
	body := c.TeeResponse(200, io.NopCloser(strings.NewReader(sse)))
	got, err := io.ReadAll(body)
	if err != nil {
		t.Fatalf("read: %v", err)
	}
	if string(got) != sse {
		t.Fatal("tee altered the stream delivered to the caller")
	}
	if err := body.Close(); err != nil {
		t.Fatalf("close: %v", err)
	}

	if c.RawRequest() != `{"model":"x"}` {
		t.Fatalf("RawRequest()=%q", c.RawRequest())
	}
	// A lone attempt must stay byte-identical — no headers, no framing added, so
	// it can be replayed as-is.
	if c.RawResponse() != sse {
		t.Fatalf("RawResponse()=%q want verbatim SSE", c.RawResponse())
	}
}

// norma's doStream discards the bodies of retried attempts (retry.go closes them
// unread), so the capture is the only place a 429 body survives.
func TestCaptureRetriedAttemptsAreAllKept(t *testing.T) {
	_, c := NewCapture(context.Background())

	first := c.TeeResponse(429, io.NopCloser(strings.NewReader(`{"error":"rate_limit"}`)))
	if _, err := io.ReadAll(first); err != nil {
		t.Fatalf("read first: %v", err)
	}
	second := c.TeeResponse(200, io.NopCloser(strings.NewReader("data: ok\n")))
	if _, err := io.ReadAll(second); err != nil {
		t.Fatalf("read second: %v", err)
	}

	raw := c.RawResponse()
	if !strings.Contains(raw, `{"error":"rate_limit"}`) {
		t.Fatalf("dropped the retried attempt body: %q", raw)
	}
	if !strings.Contains(raw, "data: ok") {
		t.Fatalf("dropped the final attempt body: %q", raw)
	}
	if !strings.Contains(raw, "attempt 1/2 — HTTP 429") || !strings.Contains(raw, "attempt 2/2 — HTTP 200") {
		t.Fatalf("attempts not delimited: %q", raw)
	}
	if strings.Index(raw, "rate_limit") > strings.Index(raw, "data: ok") {
		t.Fatal("attempts stored out of order")
	}
}

func TestCaptureEmptyWhenNoHTTPHappened(t *testing.T) {
	_, c := NewCapture(context.Background())
	if c.RawRequest() != "" || c.RawResponse() != "" {
		t.Fatal("unused capture should be empty")
	}
}

// An oversized request body must be bounded too, and the snapshot must say it was
// clipped — a silently shortened raw_request reads as the prompt the model got.
func TestCaptureTruncatesOversizedRequest(t *testing.T) {
	_, c := NewCapture(context.Background())
	c.SetRequest(strings.Repeat("z", maxRequestCaptureBytes+4096))

	got := c.RawRequest()
	if len(got) > maxRequestCaptureBytes+len(requestTruncationMarker) {
		t.Fatalf("request capture not bounded: %d bytes", len(got))
	}
	if !strings.Contains(got, "request exceeded the capture limit") {
		t.Fatal("clipped request must be flagged, not silently shortened")
	}
	// The marker names the REQUEST, not the response: raw_request and raw_response
	// are stored side by side, so a reader must be able to tell which was clipped.
	if strings.Contains(got, "response exceeded") {
		t.Fatal("request truncation must not borrow the response marker")
	}
}

// The request cap sits above the response cap: a request carries the whole
// conversation, so equal limits would clip the larger of the two.
func TestRequestCapExceedsResponseCap(t *testing.T) {
	if maxRequestCaptureBytes <= maxAttemptCaptureBytes {
		t.Fatalf("request cap %d must exceed the per-attempt response cap %d",
			maxRequestCaptureBytes, maxAttemptCaptureBytes)
	}
}

// A request under the cap stays byte-identical — truncation must cost nothing
// until it actually triggers.
func TestCaptureRequestUnderCapIsVerbatim(t *testing.T) {
	_, c := NewCapture(context.Background())
	body := strings.Repeat("q", maxRequestCaptureBytes)
	c.SetRequest(body)
	if got := c.RawRequest(); got != body {
		t.Fatalf("a request exactly at the cap must pass through verbatim (len=%d)", len(got))
	}
	if strings.Contains(c.RawRequest(), "truncated") {
		t.Fatal("an unclipped request must not carry a truncation marker")
	}
}

// A stream longer than the per-attempt cap must stop being retained, and the
// snapshot must say so instead of looking like a complete wire capture.
func TestCaptureTruncatesOversizedAttempt(t *testing.T) {
	_, c := NewCapture(context.Background())
	chunk := strings.Repeat("x", 1<<20)
	chunks := (maxAttemptCaptureBytes >> 20) + 4
	body := c.TeeResponse(200, io.NopCloser(strings.NewReader(strings.Repeat(chunk, chunks))))
	got, err := io.ReadAll(body)
	if err != nil {
		t.Fatalf("read: %v", err)
	}
	if len(got) != chunks*len(chunk) {
		t.Fatalf("tee dropped bytes the caller needed: %d", len(got))
	}

	raw := c.RawResponse()
	if len(raw) > maxAttemptCaptureBytes+len(truncationMarker) {
		t.Fatalf("capture not bounded: %d bytes", len(raw))
	}
	if !strings.Contains(raw, "truncated") {
		t.Fatal("clipped capture must be flagged, not silently shortened")
	}
	atts := c.Attempts()
	if len(atts) != 1 || !atts[0].Truncated {
		t.Fatalf("Attempts() must report truncation: %+v", atts)
	}
}

// A second attempt must not push the call-wide total past its cap.
func TestCaptureTruncatesTotalAcrossAttempts(t *testing.T) {
	_, c := NewCapture(context.Background())
	chunk := strings.Repeat("y", 1<<20)
	for i := 0; i < (maxTotalCaptureBytes>>20)+2; i++ {
		b := c.TeeResponse(200, io.NopCloser(strings.NewReader(chunk)))
		if _, err := io.ReadAll(b); err != nil {
			t.Fatalf("read attempt %d: %v", i, err)
		}
	}
	total := int64(0)
	for _, a := range c.Attempts() {
		total += int64(len(a.Body))
	}
	if total > maxTotalCaptureBytes {
		t.Fatalf("total capture not bounded: %d", total)
	}
	if !strings.Contains(c.RawResponse(), "truncated") {
		t.Fatal("multi-attempt snapshot must be flagged as truncated")
	}
}
