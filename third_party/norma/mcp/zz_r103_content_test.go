package mcp

import (
	"encoding/base64"
	"runtime"
	"strings"
	"testing"

	"github.com/Autumn-27/norma/llm"
)

// =====================================================================
// R103 · cross-review of F150's new third_party/norma/mcp/content.go
//
// Three defects in the NEW decoder, each red before its fix:
//   1. decodedSize's arithmetic contradicts decodePayload's accepted inputs,
//      so the byte counts it reports are wrong (a "0 bytes" audio notice for a
//      payload that really decodes to 2, an 18-byte count for a 3-byte one
//      behind a data URI).
//   2. resource_link — one of the FIVE content types the MCP 2025-06-18 spec
//      defines for a tool result — has no field mapping, so it falls into the
//      default branch with an empty Text and vanishes. That is precisely the
//      silent-drop class this file was written to end, and its own doc comment
//      claims the drop "cannot recur by omission".
//   3. MaxImageBytes was enforced only AFTER decodePayload, so a server that
//      declares a huge image made the process allocate the whole decoded copy
//      before the limit was consulted.
// =====================================================================

// TestR103DecodedSizeMatchesDecodePayload pins defect 1: whatever decodePayload
// accepts, decodedSize must report the same length. It is compared against a
// real decode rather than a hard-coded number, so the two can never drift again.
func TestR103DecodedSizeMatchesDecodePayload(t *testing.T) {
	cases := []string{
		"aGk",                        // unpadded, 2 bytes
		"aGk=",                       // padded, 2 bytes
		"aGkM",                       // unpadded, 3 bytes
		"AAAA",                       // 3 bytes
		"  aGk  ",                    // surrounding whitespace
		"aGk\n",                      // trailing newline
		"data:audio/wav;base64,AAAA", // data URI prefix
		"data:image/png;base64,aGk",  // unpadded + prefix
		"SGVsbG8sIFdvcmxkIQ",         // 13 bytes, unpadded
		"SGVsbG8sIFdvcmxkIQ==",       // 13 bytes, padded
		"_-w",                        // URL-safe alphabet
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

// TestR103AudioNoticeReportsTheRealSize is the observable consequence of defect
// 1: the notice the model reads must not claim a wrong size.
func TestR103AudioNoticeReportsTheRealSize(t *testing.T) {
	// "aGkM" decodes to 3 bytes and is unpadded; the old arithmetic reported 3
	// here, so use the cases it got wrong: 3-char and data-URI payloads.
	_, extra := DecodeContent([]Content{{Type: "audio", MimeType: "audio/wav", Data: "aGk"}})
	if len(extra) != 1 {
		t.Fatalf("want 1 notice block, got %d", len(extra))
	}
	if !strings.Contains(extra[0].Text, "(2 bytes)") {
		t.Errorf("audio notice must report the real decoded size 2: %q", extra[0].Text)
	}

	_, extra = DecodeContent([]Content{{Type: "audio", MimeType: "audio/wav", Data: "data:audio/wav;base64,AAAA"}})
	if !strings.Contains(extra[0].Text, "(3 bytes)") {
		t.Errorf("audio notice must not count the data-URI prefix: %q", extra[0].Text)
	}
}

// TestR103ResourceLinkIsNotSilentlyDropped pins defect 2. The block carries no
// `text` field, so the default branch contributed nothing at all: the caller got
// "" plus no extra, i.e. exactly the "the model sees a no-op tool" shape F150 set
// out to remove.
func TestR103ResourceLinkIsNotSilentlyDropped(t *testing.T) {
	text, extra := DecodeContent([]Content{{
		Type:     "resource_link",
		URI:      "file:///project/src/main.rs",
		Name:     "main.rs",
		MimeType: "text/x-rust",
	}})

	if text == "" && len(extra) == 0 {
		t.Fatal("resource_link vanished: empty text and no extra blocks")
	}
	all := text
	for _, b := range extra {
		all += b.Text
	}
	if !strings.Contains(all, "file:///project/src/main.rs") {
		t.Errorf("the URI must survive: %q", all)
	}
}

// TestR103OversizedImageIsRejectedBeforeDecoding is defect 3, measured rather
// than asserted structurally: the decoded copy of a 48 MiB base64 payload is
// ~36 MiB and dominates TotalAlloc, so a gate that runs BEFORE the decode is
// visible as a large drop. (The threshold is deliberately far below the decode
// size so ordinary allocation noise cannot make this flaky.)
func TestR103OversizedImageIsRejectedBeforeDecoding(t *testing.T) {
	// ~48 MiB of base64 => ~36 MiB decoded, far over the 5 MiB limit.
	payload := base64.StdEncoding.EncodeToString(make([]byte, 36<<20))

	var before, after runtime.MemStats
	runtime.GC()
	runtime.ReadMemStats(&before)
	blocks := imageBlocks(payload, "image/png", "MCP image")
	runtime.ReadMemStats(&after)

	// Still an honest text notice, not a dropped block.
	if len(blocks) != 1 || blocks[0].Type != llm.BlockText {
		t.Fatalf("oversized image must produce one text notice, got %+v", blocks)
	}
	if !strings.Contains(blocks[0].Text, "per-image limit") {
		t.Errorf("notice should name the limit: %q", blocks[0].Text)
	}
	allocated := after.TotalAlloc - before.TotalAlloc
	if allocated > 8<<20 {
		t.Errorf("allocated %d bytes rejecting an oversized image — the payload was decoded before the size check", allocated)
	}
}

// Boundary: an image whose decoded size is exactly MaxImageBytes must still pass
// the cheap pre-decode gate and be delivered as pixels.
func TestR103BoundaryExactLimitStillAccepted(t *testing.T) {
	raw := make([]byte, llm.MaxImageBytes)
	copy(raw, []byte("\x89PNG\r\n\x1a\n"))
	b64 := base64.StdEncoding.EncodeToString(raw)
	t.Logf("decoded=%d b64len=%d gate=%d", len(raw), len(b64), (llm.MaxImageBytes/3)*4+1024)
	blocks := imageBlocks(b64, "image/png", "MCP image")
	if len(blocks) != 2 {
		t.Fatalf("at-limit image must be accepted (2 blocks), got %d: %q", len(blocks), blocks[0].Text)
	}
	if blocks[1].Type != llm.BlockImage {
		t.Fatalf("want image block, got %v", blocks[1].Type)
	}
	if got := len(blocks[1].Data); got != len(b64) {
		t.Fatalf("payload changed: %d vs %d", got, len(b64))
	}

	// One byte over must be refused with the limit notice.
	b64over := base64.StdEncoding.EncodeToString(make([]byte, llm.MaxImageBytes+1))
	over := imageBlocks(b64over, "image/png", "MCP image")
	if len(over) != 1 || over[0].Type != llm.BlockText {
		t.Fatalf("over-limit image must be refused, got %+v", over)
	}
	t.Logf("over-limit notice: %s", over[0].Text)
}
