package server

// R141 — the upload manifest must classify a picture exactly as Read does.
//
// F182's whole point was that a picture Read cannot return must still be announced
// as a picture; the manifest is the surface that tells the model up front. That
// promise only holds if both surfaces reach the same verdict for the same file, and
// they did not: attachmentKind sniffed 512 bytes while Read passed the whole file,
// and the ICO check validated the ICONDIR directory against whatever bytes it was
// handed. A 32-entry .ico (518 bytes) was therefore a bare path in the manifest —
// the model saw "…/uploads/wide.ico" with no label — while Read called it ICO.
//
// R141 reported that divergence; R145 found it independently; agent-108 fixed it
// under F185 by making the verdict a function of (bytes, declared file size) rather
// than of the caller's read length. The fix is deliberately NOT encoded here.
//
// These tests pin the PROPERTY, not the mechanism: for every ICO layout, the
// manifest's verdict must equal the whole-file verdict. That assertion is what
// R141/R145 actually wanted, and it survives a redesign of the signature checks —
// which is the point of stating it this way.

import (
	"encoding/binary"
	"strings"
	"testing"

	actool "github.com/Autumn-27/norma/tool"
)

// r141RealisticICO builds an ICO that a real encoder could emit: a plausible first
// directory entry (1 plane, 32 bpp, a non-empty payload declared, an offset past
// the directory) plus enough payload bytes for the declared sizes to be coherent.
// Deliberately NOT all-zero: a zero-filled directory is exactly the shape an
// accepted-false-positive argument turns on, so it must not be the only fixture.
func r141RealisticICO(n, payload int) []byte {
	dirEnd := 6 + 16*n
	b := make([]byte, dirEnd+payload)
	b[0], b[1] = 0, 0 // reserved
	b[2], b[3] = 1, 0 // type = 1 (icon)
	binary.LittleEndian.PutUint16(b[4:6], uint16(n))

	// First entry: the one every ICO plausibility check reads.
	off := 6
	b[off+0] = 32                             // width
	b[off+1] = 32                             // height
	b[off+2] = 0                              // palette colours
	b[off+3] = 0                              // reserved
	binary.LittleEndian.PutUint16(b[off+4:], 1)            // planes
	binary.LittleEndian.PutUint16(b[off+6:], 32)           // bit count
	binary.LittleEndian.PutUint32(b[off+8:], uint32(payload)) // bytes in resource
	binary.LittleEndian.PutUint32(b[off+12:], uint32(dirEnd)) // image offset

	// Remaining entries: same shape, offsets spaced through the payload.
	for i := 1; i < n; i++ {
		e := 6 + 16*i
		b[e+0], b[e+1] = 32, 32
		binary.LittleEndian.PutUint16(b[e+4:], 1)
		binary.LittleEndian.PutUint16(b[e+6:], 32)
		binary.LittleEndian.PutUint32(b[e+8:], uint32(payload))
		binary.LittleEndian.PutUint32(b[e+12:], uint32(dirEnd))
	}
	// Payload: a PNG signature so the embedded resource is recognisable, not zeros.
	copy(b[dirEnd:], []byte("\x89PNG\r\n\x1a\n"))
	return b
}

// TestR141ManifestAgreesWithReadOnEveryICOSize — the property R141 reported broken:
// manifest verdict == Read verdict, across counts that straddle the old 512-byte
// window (31 entries = 502 bytes fit it, 32 = 518 bytes did not).
func TestR141ManifestAgreesWithReadOnEveryICOSize(t *testing.T) {
	dir := t.TempDir()
	for _, n := range []int{1, 16, 31, 32, 33, 100, 256} {
		data := r141RealisticICO(n, 64)
		p := writeFixture(t, dir, "wide.ico", data)

		// Read's verdict for this exact file: the whole file, as files.go passes it.
		readVerdict := readVerdictFor(data)

		kind, note := attachmentKind(p)
		manifestVerdict := ""
		if kind == attUnsupportedImage {
			manifestVerdict = "picture"
		}

		if manifestVerdict != boolToVerdict(readVerdict != "") {
			t.Errorf("n=%d (%d bytes): manifest says %q (note %q) but Read says %q — "+
				"the two surfaces must agree or the model gets a bare path for a picture",
				n, len(data), manifestVerdict, note, readVerdict)
		}
		if readVerdict != "" && !strings.Contains(note, "ICO") {
			t.Errorf("n=%d (%d bytes): manifest must name ICO, got %q", n, len(data), note)
		}
	}
}

// TestR141ManifestStillIgnoresMalformedICO — parity must not be bought by labelling
// everything a picture: entries whose declared layout cannot be real stay out.
func TestR141ManifestStillIgnoresMalformedICO(t *testing.T) {
	dir := t.TempDir()
	junk := map[string][]byte{
		// 65535 entries declared in a 6-byte file: impossible directory.
		"absurd.ico": {0x00, 0x00, 0x01, 0x00, 0xFF, 0xFF},
		// Correct header, directory cut short of its declared entries.
		"truncated.ico": append([]byte{0x00, 0x00, 0x01, 0x00, 0x20, 0x00}, make([]byte, 40)...),
		// Not an icon at all.
		"plain.txt": []byte("hello, this is not an icon at all\n"),
	}
	for name, data := range junk {
		p := writeFixture(t, dir, name, data)
		kind, note := attachmentKind(p)
		if kind == attUnsupportedImage {
			t.Errorf("%s: malformed input announced as a picture (note %q)", name, note)
		}
		if v := readVerdictFor(data); v != "" {
			t.Errorf("%s: Read would call this %q — fixtures must stay outside the signature", name, v)
		}
	}
}

// readVerdictFor is what Read concludes for these bytes: files.go hands the whole
// file to the sniff helper (os.ReadFile → len(data) == on-disk size), so passing the
// entire fixture here mirrors that call exactly.
func readVerdictFor(data []byte) string {
	return actool.UnsupportedImageFormatName(data)
}

// boolToVerdict keeps the assertion readable without assuming how the helper reports
// "not a picture" (empty string today, but the test only cares about the dichotomy).
func boolToVerdict(isPicture bool) string {
	if isPicture {
		return "picture"
	}
	return ""
}