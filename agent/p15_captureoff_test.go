package agent

import (
	"bytes"
	"context"
	"io"
	"net/http"
	"sync/atomic"
	"testing"

	"github.com/Autumn-27/artex/llmrec"
)

type rtFunc func(*http.Request) (*http.Response, error)

func (f rtFunc) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

// TestP15RecordingOffSkipsRequestBodySnapshot pins the Go evaluation-order trap:
// Capture.SetRequest tolerates a nil receiver, but `capt.SetRequest(snapshot(req))`
// still evaluates snapshot BEFORE the call, so with recording off every LLM request
// body (MBs for a long context) was read and copied for nothing. GetBody must not be
// called at all on the non-recording path — and must still be called when recording
// is on, so the assertion cannot pass vacuously.
func TestP15RecordingOffSkipsRequestBodySnapshot(t *testing.T) {
	const body = `{"model":"m","messages":[]}`
	newReq := func(hits *atomic.Int64) *http.Request {
		req, err := http.NewRequest(http.MethodPost, "https://example.invalid/v1/messages", io.NopCloser(bytes.NewReader([]byte(body))))
		if err != nil {
			t.Fatal(err)
		}
		req.GetBody = func() (io.ReadCloser, error) {
			hits.Add(1)
			return io.NopCloser(bytes.NewReader([]byte(body))), nil
		}
		return req
	}
	sent := func(t *testing.T, r *http.Request) (*http.Response, error) {
		t.Helper()
		got, err := io.ReadAll(r.Body)
		if err != nil {
			t.Fatalf("read forwarded body: %v", err)
		}
		if string(got) != body {
			t.Fatalf("forwarded body=%q, want %q", got, body)
		}
		return &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(bytes.NewReader([]byte("ok"))), Header: http.Header{}}, nil
	}

	// recording OFF: the snapshot must not happen.
	var offHits atomic.Int64
	tr := quotaAwareTransport{base: rtFunc(func(r *http.Request) (*http.Response, error) { return sent(t, r) })}
	resp, err := tr.RoundTrip(newReq(&offHits))
	if err != nil {
		t.Fatal(err)
	}
	_ = resp.Body.Close()
	if n := offHits.Load(); n != 0 {
		t.Fatalf("GetBody called %d time(s) with recording off; request body was copied for nothing", n)
	}

	// recording ON: same wiring must call it exactly once, so the check above is real.
	var onHits atomic.Int64
	ctx, capt := llmrec.NewCapture(context.Background())
	recReq := newReq(&onHits).WithContext(ctx)
	resp2, err := tr.RoundTrip(recReq)
	if err != nil {
		t.Fatal(err)
	}
	_, _ = io.Copy(io.Discard, resp2.Body)
	_ = resp2.Body.Close()
	if n := onHits.Load(); n != 1 {
		t.Fatalf("GetBody called %d time(s) with recording on, want exactly 1", n)
	}
	if got := capt.RawRequest(); got != body {
		t.Fatalf("captured request=%q, want %q", got, body)
	}
}
