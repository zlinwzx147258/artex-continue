package llmrec

import (
	"context"
	"io"
	"strings"
	"testing"
	"unicode/utf8"
	"unsafe"
)

// chunkedReader yields at most step bytes per Read, forcing multi-byte UTF-8
// runes to straddle both TCP chunk boundaries and the capture byte caps.
type chunkedReader struct {
	data []byte
	pos  int
	step int
}

func (r *chunkedReader) Read(p []byte) (int, error) {
	if r.pos >= len(r.data) {
		return 0, io.EOF
	}
	n := len(r.data) - r.pos
	if n > r.step {
		n = r.step
	}
	if n > len(p) {
		n = len(p)
	}
	copy(p[:n], r.data[r.pos:r.pos+n])
	r.pos += n
	return n, nil
}

func (r *chunkedReader) Close() error { return nil }

// AX-07: SetRequest must cut on a valid UTF-8 rune boundary and clone the
// truncated prefix so an oversized caller buffer (up to 32 MiB) is not pinned.
func TestF402AX07SetRequestTruncatesOnUTF8BoundaryAndClones(t *testing.T) {
	cases := []struct {
		name string
		body string
	}{
		{
			// maxRequestCaptureBytes = 16 MiB (16777216); 16777216 % 3 == 1, so raw
			// byte slicing cuts right after byte 1 of a 3-byte Chinese rune "中".
			name: "3-byte CJK split at byte 1",
			body: strings.Repeat("中", maxRequestCaptureBytes/3+1024),
		},
		{
			// Pad 1 ASCII byte so raw byte slicing cuts after byte 2 of "中".
			name: "3-byte CJK split at byte 2",
			body: "a" + strings.Repeat("中", maxRequestCaptureBytes/3+1024),
		},
		{
			// Pad 1 ASCII byte before 4-byte emoji so raw byte slicing cuts after byte 3.
			name: "4-byte emoji split at byte 3",
			body: "a" + strings.Repeat("😀", maxRequestCaptureBytes/4+1024),
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			_, c := NewCapture(context.Background())
			c.SetRequest(tc.body)

			raw := c.RawRequest()
			if !strings.HasSuffix(raw, requestTruncationMarker) {
				t.Fatal("oversized request missing truncation marker")
			}
			if !utf8.ValidString(raw) {
				t.Fatal("AX-07 regression: truncated RawRequest is invalid UTF-8")
			}
			prefix := strings.TrimSuffix(raw, requestTruncationMarker)
			if len(prefix) > maxRequestCaptureBytes || len(prefix) < maxRequestCaptureBytes-utf8.UTFMax {
				t.Fatalf("unexpected truncated prefix len=%d (cap=%d)", len(prefix), maxRequestCaptureBytes)
			}
			// Verify strings.Clone detached the backing array from tc.body.
			if unsafe.StringData(c.request) == unsafe.StringData(tc.body) {
				t.Fatal("AX-07 regression: truncated request still pins the caller's oversized backing buffer")
			}
		})
	}
}

// AX-07: appendCapture / RawResponse / Attempts must stay valid UTF-8 when
// truncated even when a multi-byte rune is split across TCP read chunks.
func TestF402AX07ResponseTruncatesOnUTF8BoundaryAcrossTCPChunks(t *testing.T) {
	// maxAttemptCaptureBytes = 8 MiB (8388608); 8388608 % 3 == 2, so the cap
	// lands inside a 3-byte Chinese rune "中" (after 2 bytes).
	// Using a 7-byte chunk step forces the boundary rune itself to straddle two
	// Read calls (7 is coprime with 3 and does not divide 8388608).
	payload := []byte(strings.Repeat("中", maxAttemptCaptureBytes/3+256))
	_, c := NewCapture(context.Background())
	// Use a 4099-byte prime chunk size so Read calls stay fast while still
	// splitting multi-byte UTF-8 runes across chunk and cap boundaries.
	body := c.TeeResponse(200, &chunkedReader{data: payload, step: 4099})
	got, err := io.ReadAll(body)
	if err != nil {
		t.Fatalf("read: %v", err)
	}
	if len(got) != len(payload) {
		t.Fatalf("tee altered caller stream length: got %d want %d", len(got), len(payload))
	}

	raw := c.RawResponse()
	if !strings.HasSuffix(raw, truncationMarker) {
		t.Fatal("oversized response missing truncation marker")
	}
	if !utf8.ValidString(raw) {
		t.Fatal("AX-07 regression: truncated RawResponse is invalid UTF-8 across chunk boundary")
	}
	atts := c.Attempts()
	if len(atts) != 1 || !atts[0].Truncated {
		t.Fatalf("Attempts() did not mark truncation: %+v", atts)
	}
	if !utf8.ValidString(atts[0].Body) {
		t.Fatal("AX-07 regression: Attempts()[0].Body is invalid UTF-8")
	}
}

// AX-07 unit coverage for trimIncompleteUTF8Tail across 1-, 2-, 3-, and 4-byte
// runes, exact split across chunk boundaries, and literal U+FFFD preservation.
func TestF402AX07TrimIncompleteUTF8TailEdgeCases(t *testing.T) {
	cases := []struct {
		name string
		in   string
		want string
	}{
		{"empty", "", ""},
		{"ascii", "hello", "hello"},
		{"complete 2-byte", "aé", "aé"},
		{"split 2-byte 1/2", "a\xc3", "a"},
		{"complete 3-byte", "abc中", "abc中"},
		{"split 3-byte 1/3", "abc\xe4", "abc"},
		{"split 3-byte 2/3", "abc\xe4\xb8", "abc"},
		{"complete 4-byte", "abc😀", "abc😀"},
		{"split 4-byte 1/4", "abc\xf0", "abc"},
		{"split 4-byte 2/4", "abc\xf0\x9f", "abc"},
		{"split 4-byte 3/4", "abc\xf0\x9f\x98", "abc"},
		{"only incomplete rune", "\xe4\xb8", ""},
		{"complete U+FFFD kept", "abc\xef\xbf\xbd", "abc\xef\xbf\xbd"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := trimIncompleteUTF8Tail(tc.in); got != tc.want {
				t.Fatalf("trimIncompleteUTF8Tail(%x) = %x, want %x", tc.in, got, tc.want)
			}
		})
	}
}
