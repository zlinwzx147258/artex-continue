package llm

import (
	"bufio"
	"bytes"
	"io"
	"strings"
)

// sseScanner reads Server-Sent Events from a response body, yielding the
// (event, data) pair of each message. Anthropic uses named events; OpenAI uses
// bare data lines. Both are handled.
type sseScanner struct {
	r *bufio.Reader
	// limit is the per-event allowance; 0 means maxStreamEventBytes. It is a
	// field rather than the constant directly so the bound can be exercised at
	// a small scale in tests (the real one costs tens of MiB of heap to reach).
	limit int
}

// testStreamEventLimit lowers the streaming event allowance so a test can prove
// the bound end to end on a body of a few KiB; 0 (always, in production) means
// maxStreamEventBytes. It is package-level rather than plumbed through Config so
// the limit stays out of the wire-visible configuration surface; no test in this
// package runs in parallel, so one knob is enough.
var testStreamEventLimit int

func newSSEScanner(body io.Reader) *sseScanner {
	return &sseScanner{r: bufio.NewReaderSize(body, 64*1024), limit: testStreamEventLimit}
}

// next returns the next event's (type, data). event is "" for bare-data streams.
// It returns io.EOF at end of stream, and a non-nil error (never io.EOF) when an
// event runs past maxStreamEventBytes.
//
// Lines may end with CRLF, a lone LF or a lone CR: the SSE spec permits all
// three ("Each line ... terminated by a line feed ... a carriage return ... or a
// carriage return followed by a line feed"), and reading up to '\n' alone made a
// CR-only stream one line that never ended — such a stream parsed as ZERO events
// and silently discarded every frame. Consuming the stream one byte at a time
// keeps that decision local to this call: nothing beyond the event being
// returned is read, so no bytes of the following events can be lost.
//
// An event's text is buffered here, so it is bounded (maxStreamEventBytes).
// Without that bound one peer emitting a single enormous event — or simply
// never ending a line — grows the buffer to fit whatever it sends, taking the
// whole process down instead of failing the one request (F146; R75 measured
// +128 MiB for a 64 MiB line). Failing loudly is deliberate: a stream cut
// mid-JSON would surface as a decode error, indistinguishable from a malformed
// response. The limit is per event, so a long stream of normal events is not
// affected. Truncating instead would be worse than useless here — an
// unterminated line means the bytes are not known to be complete.
func (s *sseScanner) next() (event, data string, err error) {
	var payload bytes.Buffer // the data: lines of the event being read
	var line []byte          // the line being read, without its terminator
	pendingCR := false       // last byte read was CR, so a following LF ends nothing
	limit := s.limit
	if limit <= 0 {
		limit = maxStreamEventBytes
	}
	// budget is what the current line may still take without pushing the event
	// past limit. Line and payload share it, so neither many lines nor one huge
	// line can exceed the allowance.
	budget := limit

	// endLine processes the line just read; done reports that a blank line ended
	// the event (a blank line with nothing before it is just a separator).
	endLine := func() (done bool, err error) {
		if payload.Len() > limit {
			return false, errBodyTooLarge("stream event", int64(limit))
		}
		text := string(line)
		line = line[:0]
		if text == "" {
			return payload.Len() > 0 || event != "", nil
		}
		switch {
		case strings.HasPrefix(text, "event:"):
			event = strings.TrimSpace(text[len("event:"):])
		case strings.HasPrefix(text, "data:"):
			payload.WriteString(strings.TrimPrefix(text[len("data:"):], " "))
			payload.WriteByte('\n')
			budget = limit - payload.Len()
		default:
			// comment / unknown field — ignore
		}
		return false, nil
	}

	for {
		c, rerr := s.r.ReadByte()
		if rerr != nil {
			if rerr != io.EOF {
				return "", "", rerr
			}
			// The stream ended. A complete last line still counts as a line —
			// the spec ends every event with a blank one, but not every peer
			// sends it — while a line cut off mid-way (already over budget) was
			// rejected above rather than silently dropped.
			if len(line) > 0 {
				done, lerr := endLine()
				if lerr != nil {
					return "", "", lerr
				}
				if done {
					return event, strings.TrimRight(payload.String(), "\n"), nil
				}
			}
			if payload.Len() > 0 || event != "" {
				return event, strings.TrimRight(payload.String(), "\n"), nil
			}
			return "", "", io.EOF
		}
		if pendingCR {
			pendingCR = false
			if c == '\n' {
				continue // CRLF: the CR already ended the line
			}
		}
		switch c {
		case '\n', '\r':
			if c == '\r' {
				pendingCR = true
			}
			done, lerr := endLine()
			if lerr != nil {
				return "", "", lerr
			}
			if done {
				return event, strings.TrimRight(payload.String(), "\n"), nil
			}
		default:
			if len(line) >= budget {
				return "", "", errBodyTooLarge("stream event", int64(limit))
			}
			line = append(line, c)
		}
	}
}
