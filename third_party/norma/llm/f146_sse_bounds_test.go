package llm

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"runtime"
	"strings"
	"testing"
)

// F146: bounds and line-terminator handling for the streaming SSE reader.

// f146DripReader serves pattern repeatedly, one byte per Read. A byte-at-a-time
// reader bounds how many bytes the scanner can pull regardless of the event
// size, so a "did it read more than N bytes" assertion is a property of the
// scanner rather than of a particular buffering strategy.
type f146DripReader struct {
	pattern string
	served  int
}

func (r *f146DripReader) Read(p []byte) (int, error) {
	if r.served >= len(r.pattern) {
		return 0, io.EOF
	}
	p[0] = r.pattern[r.served]
	r.served++
	return 1, nil
}

// f146Collect drains a scanner into "event|data" strings.
func f146Collect(t *testing.T, s *sseScanner) []string {
	t.Helper()
	var got []string
	for {
		ev, data, err := s.next()
		if err == io.EOF {
			return got
		}
		if err != nil {
			t.Fatalf("unexpected scanner error: %v", err)
		}
		got = append(got, ev+"|"+data)
	}
}

func f146Equal(got, want []string) bool {
	if len(got) != len(want) {
		return false
	}
	for i := range got {
		if got[i] != want[i] {
			return false
		}
	}
	return true
}

// The SSE spec allows CRLF, LF and CR line terminators. Reading up to '\n' only
// made a CR-only stream a single never-ending line, so every frame was dropped.
func TestSSEScannerLineTerminators(t *testing.T) {
	const wantEvents = 2
	terms := map[string]string{
		"LF":   "\n",
		"CRLF": "\r\n",
		"CR":   "\r",
	}
	events := []string{
		"event: message_start" + "\n" + "data: {\"a\":1}" + "\n" + "\n",
		"event: content_block_delta" + "\n" + "data: {\"b\":2}" + "\n" + "\n",
	}
	want := []string{"message_start|{\"a\":1}", "content_block_delta|{\"b\":2}"}

	for name, term := range terms {
		t.Run(name, func(t *testing.T) {
			stream := strings.ReplaceAll(strings.Join(events, ""), "\n", term)
			got := f146Collect(t, newSSEScanner(strings.NewReader(stream)))
			if !f146Equal(got, want) {
				t.Fatalf("parsed %v, want %v", got, want)
			}
			if len(got) != wantEvents {
				t.Fatalf("parsed %d events, want %d", len(got), wantEvents)
			}
		})
	}
}

// A stream that mixes terminators, and one whose last event has no trailing
// blank line, must parse the same way (r75sse_scratch_test.go measured the
// pre-fix behavior here as "the event name swallowed the data lines").
func TestSSEScannerMixedTerminatorsAndNoTrailingBlank(t *testing.T) {
	stream := "event: a\rdata: 1\n\r" + "event: b\r\ndata: 2\r\r" + "event: c\rdata: 3"
	got := f146Collect(t, newSSEScanner(strings.NewReader(stream)))
	want := []string{"a|1", "b|2", "c|3"}
	if !f146Equal(got, want) {
		t.Fatalf("parsed %v, want %v", got, want)
	}
}

// Bare-data streams (OpenAI) must keep working, including "[DONE]".
func TestSSEScannerBareDataAndDone(t *testing.T) {
	stream := "data: {\"choices\":[]}\n\ndata: [DONE]\n\n"
	got := f146Collect(t, newSSEScanner(strings.NewReader(stream)))
	want := []string{"|{\"choices\":[]}", "|[DONE]"}
	if !f146Equal(got, want) {
		t.Fatalf("parsed %v, want %v", got, want)
	}
}

// One event must not be able to grow the buffer without end. Verified at a
// small scale so the test stays cheap: the real limit is 64 MiB, but the
// property under test (bounded read, loud failure) does not depend on its value.
func TestSSEScannerBoundsOneEvent(t *testing.T) {
	const limit = 4096
	cases := map[string]string{
		// One endless line, as R75 measured (64 MiB -> +128 MiB allocated).
		"unterminated line": strings.Repeat("a", limit*8),
		// Many lines in a single event: the whole event is buffered, so the
		// bound cannot be per line.
		"many data lines": strings.Repeat("data: "+strings.Repeat("a", 64)+"\n", limit),
	}
	for name, body := range cases {
		t.Run(name, func(t *testing.T) {
			src := &f146DripReader{pattern: body}
			s := &sseScanner{r: newSSEScanner(src).r, limit: limit}
			_, _, err := s.next()
			if err == nil {
				t.Fatalf("want an error for a %d byte event over a %d byte limit", len(body), limit)
			}
			if err == io.EOF {
				t.Fatal("an over-long event must not be reported as io.EOF")
			}
			if !strings.Contains(err.Error(), "exceeds") {
				t.Fatalf("error should name the limit, got: %v", err)
			}
			if want := 2 * limit; src.served > want {
				t.Fatalf("scanner pulled %d bytes from a %d byte pattern; want <= %d",
					src.served, len(body), want)
			}
		})
	}
}

// An event at the limit is accepted, one byte past it is rejected: the bound is
// inclusive of exactly limit bytes.
func TestSSEScannerEventAtLimit(t *testing.T) {
	const limit = 512
	// "data: " is 6 bytes, so the payload line holds limit-6 bytes to land on
	// exactly limit bytes of line text.
	atLimit := "data: " + strings.Repeat("a", limit-6)
	s := &sseScanner{r: newSSEScanner(strings.NewReader(atLimit + "\n\n")).r, limit: limit}
	got := f146Collect(t, s)
	if len(got) != 1 || len(got[0]) != 1+limit-6 {
		t.Fatalf("at-limit event rejected or altered: %v", got)
	}

	over := "data: " + strings.Repeat("a", limit-5)
	s = &sseScanner{r: newSSEScanner(strings.NewReader(over + "\n\n")).r, limit: limit}
	if _, _, err := s.next(); err == nil {
		t.Fatal("limit+1 bytes must be rejected")
	}
}

// A long stream of ordinary events must not trip the per-event bound: streaming
// exists to avoid materializing the whole response.
func TestSSEScannerLongStreamOfNormalEvents(t *testing.T) {
	const events = 2000
	const one = "data: {\"choices\":[{\"delta\":{\"content\":\"x\"}}]}\n\n"
	s := &sseScanner{r: newSSEScanner(strings.NewReader(strings.Repeat(one, events))).r, limit: 1024}
	count := 0
	for {
		_, data, err := s.next()
		if err == io.EOF {
			break
		}
		if err != nil {
			t.Fatalf("event %d: %v", count, err)
		}
		if data == "" {
			t.Fatalf("event %d parsed empty", count)
		}
		count++
	}
	if count != events {
		t.Fatalf("parsed %d events, want %d", count, events)
	}
}

// End to end: an OpenAI gateway that terminates lines with CR only. Pre-fix
// this yielded no content at all.
func TestOpenAIStreamCROnlyGateway(t *testing.T) {
	body := strings.ReplaceAll(
		"data: {\"choices\":[{\"delta\":{\"content\":\"Hi\"}}]}\n\n"+
			"data: {\"choices\":[{\"delta\":{\"content\":\" there\"}}]}\n\n"+
			"data: [DONE]\n\n", "\n", "\r")
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("content-type", "text/event-stream")
		_, _ = io.WriteString(w, body)
	}))
	defer srv.Close()

	p, err := NewProvider(Config{Format: FormatOpenAI, BaseURL: srv.URL, APIKey: "k", Model: "m", MaxRetries: -1})
	if err != nil {
		t.Fatalf("NewProvider: %v", err)
	}
	msg := collect(t, p, CompletionRequest{Messages: []Message{UserText("go")}})
	if got := msg.Text(); got != "Hi there" {
		t.Fatalf("CR-only stream lost its content: text=%q", got)
	}
}

// f264LazyWire is an allocation-free endless SSE wire: "data: " followed by 'a'
// for `total` bytes, with never a line terminator, so the event never ends.
//
// It exists because the original version of this test measured the process's
// live heap (runtime.GC + HeapAlloc) around a real HTTP server. That measured
// the wrong quantity and was flaky (R319): the httptest handler's own
// strings.Repeat buffers, the transport's per-connection buffers/goroutines and
// the exact point at which GC ran all live in the same process and moved the
// number by tens of KiB — 36 KiB on one run, 117 KiB on the next, against a
// 64 KiB threshold. A lazy wire allocates nothing at all, so what is measured
// belongs to the code under test.
type f264LazyWire struct {
	head   string // bytes served before the endless run (e.g. "data: ")
	headN  int    // how much of head is served
	total  int    // wire length; the check below must stop far short of it
	served int    // bytes handed to the reader so far
}

func (w *f264LazyWire) Read(p []byte) (int, error) {
	if w.served >= w.total {
		return 0, io.EOF
	}
	if n := w.total - w.served; len(p) > n {
		p = p[:n]
	}
	i := 0
	for i < len(p) && w.headN < len(w.head) {
		p[i] = w.head[w.headN]
		w.headN++
		i++
	}
	for ; i < len(p); i++ {
		p[i] = 'a'
	}
	w.served += len(p)
	return len(p), nil
}

// f264Transport serves a lazy wire as a 200 text/event-stream response, so the
// check still travels the real streaming path (doStream -> newSSEScanner ->
// yielded error) without a socket or a server-side allocator in between.
type f264Transport struct{ wire *f264LazyWire }

func (tr f264Transport) RoundTrip(req *http.Request) (*http.Response, error) {
	h := make(http.Header)
	h.Set("content-type", "text/event-stream")
	return &http.Response{
		Status:     "200 OK",
		StatusCode: http.StatusOK,
		Header:     h,
		Body:       io.NopCloser(tr.wire),
		Request:    req,
	}, nil
}

// End to end: an endless event on the wire must fail the request instead of
// buffering until the process dies.
//
// F264 (was flaky, R319-confirmed): the bound used to be asserted as a
// HeapAlloc delta after a forced GC. HeapAlloc is *live* heap, so that number
// is decided by which objects happen to still be reachable at the sampling
// instant — pooled connection buffers, the handler goroutine's stack, the
// server's own copy of the payload — and by whether a GC ran between the two
// samples. It therefore reported 36 KiB on one run and 117 KiB on the next for
// the exact same input and could not be distinguished from real buffering.
// Two GC-immune observations replace it, both of which the unbounded
// (pre-F146) scanner necessarily fails:
//
//   - bytes pulled from the wire — the peer offers 32x the limit, so an
//     unbounded read pulls all of it;
//   - TotalAlloc delta — monotonic, so it counts bytes ALLOCATED rather than
//     bytes still alive, and is unaffected by GC timing.
func TestOpenAIStreamRejectsEndlessEvent(t *testing.T) {
	// The limit is lowered for the test, as before: the property (bounded
	// buffer, loud failure) does not depend on the production value, and a
	// smaller limit keeps the signal far above background allocation noise.
	const limit = 256 << 10
	const wireBytes = 32 * limit // what an unbounded read would consume
	old := testStreamEventLimit
	testStreamEventLimit = limit
	defer func() { testStreamEventLimit = old }()

	w := &f264LazyWire{head: "data: ", total: wireBytes}
	p, err := NewProvider(Config{
		Format: FormatOpenAI, BaseURL: "http://sse.test", APIKey: "k", Model: "m",
		MaxRetries: -1, HTTPClient: &http.Client{Transport: f264Transport{wire: w}},
	})
	if err != nil {
		t.Fatalf("NewProvider: %v", err)
	}

	var streamErr error
	var before, after runtime.MemStats
	runtime.ReadMemStats(&before)
	for _, serr := range p.Stream(context.Background(), CompletionRequest{Messages: []Message{UserText("go")}}) {
		if serr != nil {
			streamErr = serr
			break
		}
	}
	runtime.ReadMemStats(&after)
	alloc := after.TotalAlloc - before.TotalAlloc

	if streamErr == nil {
		t.Fatal("an endless event must surface as a stream error")
	}
	if !strings.Contains(streamErr.Error(), "exceeds") {
		t.Fatalf("unexpected stream error: %v", streamErr)
	}
	// Pulled: the scanner gives up at the limit; the slack is one bufio
	// refill (64 KiB), which it must read before it can see the byte that
	// crosses the bound.
	if int64(w.served) > 2*limit {
		t.Fatalf("pulled %d bytes from the wire for a %d byte limit (peer offered %d): the event was buffered",
			w.served, limit, wireBytes)
	}
	// Allocated: bounded by a small constant factor of the limit (~5x
	// measured, from the line/payload growth copies), not by the wire.
	t.Logf("endless event: pulled %d of %d offered bytes, TotalAlloc +%d (%.1fx limit %d)",
		w.served, wireBytes, alloc, float64(alloc)/float64(limit), limit)
	if alloc > 8*limit {
		t.Fatalf("allocated %d bytes for a %d byte limit (peer offered %d): the event was buffered",
			alloc, limit, wireBytes)
	}

	// Same property over a real socket, so a wiring regression in the HTTP
	// layer (not just in the scanner) is still caught. No memory assertion
	// here: the server side allocates the payload itself, which is exactly the
	// contamination the measurement above avoids.
	t.Run("real socket", func(t *testing.T) {
		chunk := []byte("data: " + strings.Repeat("a", limit))
		srv := httptest.NewServer(http.HandlerFunc(func(rw http.ResponseWriter, r *http.Request) {
			rw.Header().Set("content-type", "text/event-stream")
			// Never a line terminator, so the event never ends.
			for i := 0; i < 4; i++ {
				if _, err := rw.Write(chunk); err != nil {
					return
				}
			}
		}))
		defer srv.Close()

		sp, err := NewProvider(Config{Format: FormatOpenAI, BaseURL: srv.URL, APIKey: "k", Model: "m", MaxRetries: -1})
		if err != nil {
			t.Fatalf("NewProvider: %v", err)
		}
		var serr error
		for _, e := range sp.Stream(context.Background(), CompletionRequest{Messages: []Message{UserText("go")}}) {
			if e != nil {
				serr = e
				break
			}
		}
		if serr == nil {
			t.Fatal("an endless event over a socket must surface as a stream error")
		}
		if !strings.Contains(serr.Error(), "exceeds") {
			t.Fatalf("unexpected stream error: %v", serr)
		}
	})
}

// The cap must be derived from, not below, the non-streaming one: a gateway may
// deliver the whole answer as a single event, and a reply the non-streaming path
// accepts must not be rejected on the streaming path.
func TestStreamEventLimitAtLeastCompletionLimit(t *testing.T) {
	if maxStreamEventBytes < maxCompletionBodyBytes {
		t.Fatalf("maxStreamEventBytes (%d) < maxCompletionBodyBytes (%d): a single-event reply would be rejected",
			int64(maxStreamEventBytes), maxCompletionBodyBytes)
	}
}

// A realistic large-but-legitimate single event (a whole non-streaming-sized
// answer delivered in one event) must be accepted in full.
func TestSSEScannerAcceptsLargeSingleEvent(t *testing.T) {
	payload, err := json.Marshal(map[string]any{
		"choices": []any{map[string]any{"delta": map[string]any{"content": strings.Repeat("x", 1<<20)}}},
	})
	if err != nil {
		t.Fatal(err)
	}
	stream := "data: " + string(payload) + "\n\n"
	s := &sseScanner{r: newSSEScanner(strings.NewReader(stream)).r, limit: 4 << 20}
	got := f146Collect(t, s)
	if len(got) != 1 || got[0] != "|"+string(payload) {
		t.Fatalf("large single event not preserved: %d event(s)", len(got))
	}
}
