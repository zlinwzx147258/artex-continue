package mcp

import (
	"strings"
	"testing"
)

// =====================================================================
// R114 · cross-review of R103's fixes to third_party/norma/mcp/content.go
//
// R103 fixed decodedSize's padding/prefix arithmetic, but its own contract
// ("the number matches a real decode for every input decodePayload accepts")
// is still violated for one accepted shape, and the silent-drop class it set
// out to end still has one member inside the "resource" branch.
//
//   1. decodePayload delegates to base64.StdEncoding.DecodeString, which
//      SKIPS embedded \r and \n. decodedSize only trims the ends, so CRLF or
//      RFC-2045 76-column folding is measured as data: "AA\nAA" is announced
//      as 0 bytes where the decoder returns 3.
//   2. A "resource" block whose resource object carries neither `text` nor
//      `blob` (URI-only) appends nothing anywhere — the exact silent drop the
//      resource_link case was added to prevent.
//   3. The resource_link notice renders the server's display name twice when
//      there is no URI (label falls back to Name, then linkNameSuffix appends
//      it again).
// =====================================================================

// TestR114DecodedSizeIgnoresEmbeddedNewlines pins defect 1 against a real
// decode, so the two can never drift apart again.
func TestR114DecodedSizeIgnoresEmbeddedNewlines(t *testing.T) {
	cases := []string{
		"AA\nAA",       // len%4==1 as measured before the fix -> reported 0, really 3
		"aGk\n",        // trailing newline is trimmed today, embedded is not
		"SGVs\nbG8s\n", // folded in the middle
		"AA\r\nAA",     // CRLF folding
	}
	for _, s := range cases {
		raw, err := decodePayload(s)
		if err != nil {
			t.Fatalf("decodePayload(%q) unexpectedly failed: %v", s, err)
		}
		if got := decodedSize(s); got != len(raw) {
			t.Errorf("decodedSize(%q)=%d but decodePayload gave %d bytes", s, got, len(raw))
		}
	}
}

// TestR114ResourceWithoutTextOrBlobIsReported pins defect 2: a URI-only
// embedded resource must not vanish from both the text buffer and extra.
func TestR114ResourceWithoutTextOrBlobIsReported(t *testing.T) {
	text, extra := DecodeContent([]Content{{
		Type:     "resource",
		Resource: &ContentResource{URI: "file:///tmp/x", MimeType: "text/plain"},
	}})
	if text != "" {
		t.Fatalf("URI-only resource must not invent text, got %q", text)
	}
	if len(extra) == 0 {
		t.Fatal("URI-only embedded resource was dropped silently: no text and no notice")
	}
	if !strings.Contains(extra[0].Text, "file:///tmp/x") {
		t.Errorf("notice must name the resource URI so the model can act on it: %q", extra[0].Text)
	}
}

// TestR114ResourceLinkNameNotDuplicated pins defect 3.
func TestR114ResourceLinkNameNotDuplicated(t *testing.T) {
	_, extra := DecodeContent([]Content{{Type: "resource_link", Name: "report.txt"}})
	if len(extra) != 1 {
		t.Fatalf("want 1 notice block, got %d", len(extra))
	}
	if n := strings.Count(extra[0].Text, "report.txt"); n != 1 {
		t.Errorf("display name must appear exactly once, got %d: %q", n, extra[0].Text)
	}
}
