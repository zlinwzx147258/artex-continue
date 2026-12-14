package llmrec

import (
	"context"
	"fmt"
	"io"
	"strings"
	"sync"
	"unicode/utf8"
)

type captureContextKey struct{}

// Capture collects the untouched wire bodies of one logical LLM call. The
// Recorder creates it and puts it on the context; the HTTP transport that norma
// dials through (agent.quotaAwareTransport) finds it there and fills it in.
//
// This exists because everything the Recorder itself sees is already normalized:
// llm.CompletionRequest is re-serialized rather than the body buildBody() sent,
// and the response arrives as decoded StreamEvents, not the SSE frames. For
// debugging a live provider, the bytes on the wire are the only ground truth.
//
// norma's doStream retries the request-establishment phase, so one Stream can
// issue several HTTP attempts. Each attempt is kept: the discarded ones (see
// norma/llm/retry.go, which closes non-final bodies unread) are exactly what
// makes rate-limit and gateway failures diagnosable.
//
// The transport writes from norma's stream-reading goroutine while the Recorder
// snapshots at stream end, so all state is mutex-guarded.
//
// per perf: capture is bounded. A 200 response is a long-lived SSE stream, so an
// unbounded strings.Builder let one call grow without limit (doubled again by the
// copy RawResponse builds and by the llm_records.raw_response TEXT column). The
// caps below truncate instead of growing, and every truncation is flagged in the
// returned string so a snapshot can never be mistaken for a complete response.
type Capture struct {
	mu       sync.Mutex
	request  string
	attempts []*attempt
	// captured counts the body bytes kept across all attempts, so the total cap is
	// enforced without re-summing every attempt on each read.
	captured int64
	// requestTruncated records that the request body was clipped at
	// maxRequestCaptureBytes. Kept as a flag rather than by appending the marker to
	// c.request so the marker is added exactly once, in RawRequest.
	requestTruncated bool
}

// Capture caps. Chosen well above any real provider response (an SSE stream is
// usually a few hundred KB) while keeping the worst case bounded at ~32MB per
// recorded call, versus unbounded before.
const (
	maxAttemptCaptureBytes = 8 << 20  // one HTTP attempt
	maxTotalCaptureBytes   = 32 << 20 // all attempts of one logical call
	// maxRequestCaptureBytes bounds the retained request body. The request side
	// was left unbounded while the response side was capped: an outgoing body
	// carries the whole conversation context (and, with images, its base64), so
	// the recorder could still hold an arbitrarily large string — and the
	// llm_records.raw_request TEXT column with it.
	//
	// Deliberately ABOVE maxAttemptCaptureBytes: a request body is the entire
	// history, whereas one response attempt is a single stream, so putting the same
	// number on both would clip the side that is routinely larger. Exactly one
	// request body is ever retained (SetRequest keeps the first, since retries
	// re-send identical bytes), so unlike the response side there is no second,
	// call-wide budget to track.
	maxRequestCaptureBytes = 16 << 20
)

// truncationMarker is appended in place of the dropped bytes. It is deliberately
// verbose and in-band: this text ends up in llm_records.raw_response, where the
// reader must be able to tell a complete wire capture from a clipped one.
const truncationMarker = "\n... [raw capture truncated: response exceeded the capture limit] ...\n"

// requestTruncationMarker is the request-side counterpart of truncationMarker. A
// clipped request is NOT the bytes that went on the wire, so raw_request must say
// so in-band; silently keeping a prefix would let a diagnosis conclude the model
// saw a truncated prompt when it did not.
const requestTruncationMarker = "\n... [raw capture truncated: request exceeded the capture limit] ...\n"

type attempt struct {
	status int
	body   strings.Builder
	// truncated records that bytes were dropped, either because this attempt hit
	// its own cap or because the call-wide cap was already exhausted.
	truncated bool
}

// trimIncompleteUTF8Tail drops a trailing incomplete multi-byte UTF-8 sequence
// (1..3 bytes) left behind by raw-byte truncation — including runes split across
// TCP read chunks in appendCapture (AX-07). Complete runes (including U+FFFD)
// and non-UTF-8 byte runs beyond UTFMax-1 are left intact.
func trimIncompleteUTF8Tail(s string) string {
	n := len(s)
	if n == 0 {
		return s
	}
	i := n - 1
	for i > 0 && n-i < utf8.UTFMax && !utf8.RuneStart(s[i]) {
		i--
	}
	if utf8.FullRuneInString(s[i:]) {
		return s
	}
	return s[:i]
}

// text returns the captured bytes for this attempt, trimming any trailing
// incomplete UTF-8 sequence when the attempt was truncated at a raw byte cap.
func (a *attempt) text() string {
	s := a.body.String()
	if a.truncated {
		return trimIncompleteUTF8Tail(s)
	}
	return s
}

// appendCapture mirrors one freshly read chunk into the attempt, bounded by both
// caps. Called with c.mu held.
func (c *Capture) appendCapture(a *attempt, p []byte) {
	if a.truncated {
		return
	}
	left := maxAttemptCaptureBytes - a.body.Len()
	if total := maxTotalCaptureBytes - int(c.captured); total < left {
		left = total
	}
	if left <= 0 {
		a.truncated = true
		return
	}
	written := len(p)
	if written > left {
		written = left
		a.truncated = true
	}
	a.body.Write(p[:written])
	c.captured += int64(written)
}

// NewCapture returns a context carrying a fresh Capture, plus the Capture itself.
func NewCapture(ctx context.Context) (context.Context, *Capture) {
	c := &Capture{}
	return context.WithValue(ctx, captureContextKey{}, c), c
}

// CaptureFrom returns the Capture attached to ctx, or nil when raw capture is
// off. Callers must tolerate nil — recording is a toggle, and non-recorded
// providers dial through the same transport.
func CaptureFrom(ctx context.Context) *Capture {
	if ctx == nil {
		return nil
	}
	c, _ := ctx.Value(captureContextKey{}).(*Capture)
	return c
}

// SetRequest stores the outgoing request body, bounded by maxRequestCaptureBytes.
// Retries re-send identical bytes, so only the first attempt's body is kept.
// A body over the cap is stored clipped and flagged (see RawRequest) — the caller
// only ever passes a snapshot, so dropping the tail here loses nothing the request
// itself needed.
func (c *Capture) SetRequest(body string) {
	if c == nil || body == "" {
		return
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.request != "" {
		return
	}
	if len(body) > maxRequestCaptureBytes {
		cut := maxRequestCaptureBytes
		for cut > 0 && maxRequestCaptureBytes-cut < utf8.UTFMax && !utf8.RuneStart(body[cut]) {
			cut--
		}
		// Clone the truncated prefix so the caller's oversized backing buffer
		// (up to 32 MiB) is not pinned for the stream lifetime (AX-07).
		c.request = strings.Clone(trimIncompleteUTF8Tail(body[:cut]))
		c.requestTruncated = true
		return
	}
	c.request = body
}

// TeeResponse opens a new attempt and wraps rc so everything read from it is
// mirrored into that attempt. It tees rather than reads because a successful
// response is an SSE stream that must keep streaming to the caller.
func (c *Capture) TeeResponse(status int, rc io.ReadCloser) io.ReadCloser {
	if c == nil || rc == nil {
		return rc
	}
	a := &attempt{status: status}
	c.mu.Lock()
	c.attempts = append(c.attempts, a)
	c.mu.Unlock()
	return &teeBody{rc: rc, c: c, a: a}
}

// RawRequest returns the request body as sent, or "" if nothing was captured.
// An oversized request is NOT byte-identical: it is clipped at
// maxRequestCaptureBytes and carries requestTruncationMarker so the clip can never
// be mistaken for the prompt the model actually received. Under the cap the output
// is exactly what it always was.
func (c *Capture) RawRequest() string {
	if c == nil {
		return ""
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.requestTruncated {
		return c.request + requestTruncationMarker
	}
	return c.request
}

// RawResponse returns the response bytes as received. A single attempt yields
// the untouched original (copy-pasteable straight into a replay); multiple
// attempts are concatenated behind per-attempt header lines so a retry sequence
// stays readable.
//
// A truncated capture (see maxAttemptCaptureBytes / maxTotalCaptureBytes) is NOT
// byte-identical: the clipped attempt carries truncationMarker so the clipped
// bytes can never be replayed or diagnosed as a complete response. Under the caps
// the output is exactly what it always was.
func (c *Capture) RawResponse() string {
	if c == nil {
		return ""
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	switch len(c.attempts) {
	case 0:
		return ""
	case 1:
		a := c.attempts[0]
		if !a.truncated {
			return a.body.String()
		}
		return a.text() + truncationMarker
	}
	var b strings.Builder
	if c.truncatedLocked() {
		// One extra upfront hint so a multi-attempt snapshot is flagged even when
		// the reader only skims the first header line.
		b.WriteString("[raw capture truncated: at least one attempt exceeded the capture limit]\n")
	}
	for i, a := range c.attempts {
		fmt.Fprintf(&b, "===== attempt %d/%d — HTTP %d =====\n", i+1, len(c.attempts), a.status)
		body := a.text()
		b.WriteString(body)
		if a.truncated {
			b.WriteString(truncationMarker)
			if !strings.HasSuffix(body, "\n") {
				b.WriteByte('\n')
			}
			continue
		}
		if !strings.HasSuffix(body, "\n") {
			b.WriteByte('\n')
		}
	}
	return b.String()
}

// truncatedLocked reports whether any attempt was clipped. Called with c.mu held.
func (c *Capture) truncatedLocked() bool {
	for _, a := range c.attempts {
		if a.truncated {
			return true
		}
	}
	return false
}

// Attempt is one HTTP round trip's status code and response bytes.
type Attempt struct {
	Status int
	Body   string
	// Truncated reports that Body is a prefix of the bytes on the wire — the
	// attempt hit the per-attempt or call-wide capture cap. Callers that render a
	// status+body (e.g. the connection test log) can say so instead of implying
	// the gateway really returned a body that just stops mid-frame.
	Truncated bool
}

// Attempts returns every round trip in order. Unlike RawResponse — which drops
// the header line for a lone attempt so the bytes stay replayable — this always
// carries the status code, for callers that must report "HTTP 401 + body".
func (c *Capture) Attempts() []Attempt {
	if c == nil {
		return nil
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	out := make([]Attempt, 0, len(c.attempts))
	for _, a := range c.attempts {
		out = append(out, Attempt{Status: a.status, Body: a.text(), Truncated: a.truncated})
	}
	return out
}

// teeBody mirrors reads into a Capture attempt, guarded by the Capture's mutex
// so a snapshot taken mid-stream never races the writer.
type teeBody struct {
	rc io.ReadCloser
	c  *Capture
	a  *attempt
}

func (t *teeBody) Read(p []byte) (int, error) {
	n, err := t.rc.Read(p)
	if n > 0 {
		t.c.mu.Lock()
		t.c.appendCapture(t.a, p[:n])
		t.c.mu.Unlock()
	}
	return n, err
}

func (t *teeBody) Close() error { return t.rc.Close() }
