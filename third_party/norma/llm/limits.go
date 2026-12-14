package llm

import (
	"fmt"
	"io"
	"net/http"
)

// Bounded response-body reads (F127; closes the F122 OOM).
//
// Every adapter here reads a body that arrives from an operator-configured but
// network-reachable endpoint, so how much comes back is not trustworthy. A bare
// io.ReadAll grows the heap to fit whatever the peer sends: one malfunctioning or
// malicious gateway answering with a multi-GB body takes down the WHOLE process,
// not just the call that received it. F122 proved this path live — a single
// 32 MiB response body on the retry path allocated ~170 MiB.
//
// The two limits differ because the two readers use the body differently.
const (
	// maxErrorBodyBytes bounds a body buffered ONLY to describe a failed
	// response. It becomes an error string, and nothing downstream inspects more
	// than a prefix of it — so 1 MiB is far more than any real gateway needs to
	// state why it refused, while still comfortably containing whatever marker
	// the retry/quota classification looks for. Mirrors the agent-layer cap of the
	// same name.
	maxErrorBodyBytes = 1 << 20 // 1 MiB

	// maxStreamEventBytes bounds ONE buffered SSE event (an event's data lines
	// plus the line being read) on the streaming path.
	//
	// It has to be at least maxCompletionBodyBytes: nothing stops a gateway from
	// delivering the whole answer as a single event instead of incrementally, so
	// a cap below the non-streaming one would reject a reply that the
	// non-streaming path accepts. 2x that allowance is the headroom, and it
	// stays two orders of magnitude above a real answer — an ARTEX task book
	// arrives as the model's output, so it is bounded by the model's own output
	// limit (~256 KB at a 64k window), not by this constant.
	//
	// It is per event, NOT per stream: streaming exists to avoid materializing
	// the whole response, so a total cap here would throw that away. A long
	// stream of ordinary events is therefore unaffected, while one peer sending
	// an enormous event — or one that never terminates a line, as R75 measured at
	// +128 MiB for a 64 MiB line — is rejected by the one goroutine that read it.
	// The bound is per concurrent stream, which is what actually bounds the
	// process.
	maxStreamEventBytes = 64 << 20 // 64 MiB

	// maxCompletionBodyBytes bounds the body of a NON-STREAMING completion, which
	// is the entire answer as a single JSON document. It has to stay generous:
	// cutting a legitimate reply off mid-JSON would be a functional regression,
	// and the caller has already capped the answer itself with max_tokens /
	// max_output_tokens. The document also carries reasoning text, tool-call
	// arguments and usage on top of the visible answer, so 32 MiB is deliberately
	// an order of magnitude above any plausible non-streaming reply while still
	// keeping one response from costing the process unbounded heap.
	maxCompletionBodyBytes = 32 << 20 // 32 MiB
)

// errBodyTooLarge reports a payload body that ran past limit, naming the limit so
// an operator can tell "the peer sent something enormous" from "the peer sent
// garbage". Failing loudly is deliberate here: a silently truncated payload would
// surface as a JSON decode error, which is indistinguishable from a malformed
// response and would send debugging in the wrong direction.
func errBodyTooLarge(what string, limit int64) error {
	return fmt.Errorf("%s: response body exceeds the %d byte (%d MiB) limit", what, limit, limit>>20)
}

// readBoundedBody reads resp.Body up to limit bytes and fails when the peer sent
// more, instead of buffering an unbounded amount. Use it when the body IS the
// payload: a truncated one cannot be salvaged, so an over-long body is an error.
// The caller keeps ownership of closing resp.Body (every call site already does).
//
// The +1 makes the overrun detectable: LimitReader alone stops silently at
// exactly limit, which cannot be told apart from a body that legitimately ends
// there — the same reason the agent layer's F122 fix probes with limit+1.
func readBoundedBody(what string, resp *http.Response, limit int64) ([]byte, error) {
	body, err := io.ReadAll(io.LimitReader(resp.Body, limit+1))
	if err != nil {
		return nil, err
	}
	if int64(len(body)) > limit {
		return nil, errBodyTooLarge(what, limit)
	}
	return body, nil
}

// readBoundedPrefix reads at most limit bytes of resp.Body and reports whether the
// peer sent more. Use it for diagnostics, where losing the whole body would be
// worse than losing its tail: the retry path turns this into an error string that
// downstream quota/retry classification scans for markers, and truncating keeps
// the prefix (where any such marker lives) while still bounding the buffer — the
// behavior of the agent layer's F122 fix.
//
// A read error is deliberately absorbed: this text is best-effort diagnostics for
// an already-failed request, and the original behavior ignored it too.
func readBoundedPrefix(resp *http.Response, limit int64) (body []byte, truncated bool) {
	body, _ = io.ReadAll(io.LimitReader(resp.Body, limit+1))
	if int64(len(body)) > limit {
		return body[:limit], true
	}
	return body, false
}
