package llm

import (
	"bytes"
	"encoding/base64"
	"encoding/binary"
	"errors"
	"image"
	_ "image/gif"  // registers the GIF decoder for the header-only probe
	_ "image/jpeg" // likewise for JPEG
	_ "image/png"  // likewise for PNG
	"io"
	"strings"
)

// Per-request PIXEL budget (F190; closes the R150 finding 2).
//
// MaxRequestImageBytes bounds the request's image payload in wire bytes, and that
// is ALL it bounds. The bytes a picture occupies on the wire and the memory it
// costs once decoded are independent — deflate is why. R150 measured the result:
// twenty 8000x8000 flat-colour PNGs are 433935 B each (8.28 MiB total, so they
// pass the 16 MiB byte budget and are kept by MaxRequestImages) yet each expands
// to 244 MiB of RGBA, i.e. 4.77 GiB of downstream decode demand for a request the
// gate reported as bounded at 16 MiB — an underestimate of roughly 305x.
//
// Neither existing gate catches it, because each is per-IMAGE and this is a SUM:
// tool.MaxImagePixels (64 MP = 8000x8000) admits every one of the twenty
// individually, and MaxRequestImages admits exactly twenty of them.
//
// MaxRequestImagePixels is that missing sum. It is expressed in pixels rather
// than bytes because pixels are what a decoder allocates (4 bytes per pixel for
// every format that reaches a model), so one number bounds the decode cost
// without this package having to guess a format's bytes-per-pixel.
//
// 256 MP is 1 GiB of decoded RGBA — the actual worst case this gate admits. It
// was chosen to bound the pathological case WITHOUT refusing realistic ones:
//
//   - 4 full-size 8000x8000 photos fit exactly (256 MP).
//   - Dozens of screenshots — the normal multimodal workload, 100-500 KiB and a
//     couple of megapixels each — fit with room to spare.
//   - It refuses the 20 x 64 MP case above, which is what it exists for. Lower
//     would start refusing ordinary multi-photo turns; higher would let the
//     decode demand run past a gigabyte per request per retry.
const MaxRequestImagePixels int64 = 256_000_000

// maxImagePixelsPerImage is the per-image pixel ceiling, mirroring
// tool.MaxImagePixels (the gate that actually refuses one oversized image).
//
// It is duplicated here because the dependency runs tool -> llm: this package
// cannot import the constant without a cycle, so it carries the value and the
// tool package's TestF190PixelCeilingsAgree asserts the two agree, so the copy
// cannot silently drift from the gate it mirrors.
const maxImagePixelsPerImage int64 = 64_000_000

// headProbeBytes is how much of an image the probe decodes before giving up.
//
// Every format states its geometry near the front (PNG's IHDR is at byte 16,
// GIF's screen descriptor at byte 6, WebP's canvas in the first chunk). The one
// exception is JPEG, whose SOF marker is found by walking segments, so an EXIF
// block can push it back tens of KB — about 64 KiB is the practical worst case for
// a camera original, and 256 KiB leaves room for a pathological one while keeping
// the probe's allocation trivial (the probe runs per image, per request).
const headProbeBytes = 256 << 10

// imageHeadPixels reports the pixel count (width*height) the base64 image
// declares, or ok=false when its header cannot be read from a bounded prefix.
//
// Header-only: image.DecodeConfig parses the header and stops, so probing a
// 64-megapixel image costs the same as probing a thumbnail. Nothing here
// allocates a pixel buffer, and nothing here decodes the picture — this is the
// probe that makes the budget's pixel sum cheap enough to run on every request.
//
// The base64 wrapper is decoded only far enough to see the header. That is the
// one place this gate touches the payload, and it is bounded by headProbeBytes
// rather than by the image's size, so a request carrying twenty 5 MiB images
// costs twenty 256 KiB reads instead of a hundred megabytes of decoding.
//
// ok=false means "this probe cannot price the image", NOT "the image is free of
// charge". Two separate facts keep that from being a fail-open, and both are
// covered below and in the tests:
//
//   - For the four containers a model accepts, an unreadable header is refused
//     UPSTREAM, before any block exists: tool.ImageGeometryError (F188) refuses a
//     PNG/JPEG/GIF/WebP whose header will not parse, on both byte sources (Read
//     and MCP). So a block that reaches this package with an unreadable header is
//     either corrupt data (refused earlier) or a format this probe never claims to
//     read.
//   - The cheap-to-forge bombs are exactly the ones whose geometry is always
//     readable: a flat-colour PNG/WebP states its canvas in the first few bytes, so
//     deflate cannot hide it. The single format that can legitimately bury its
//     header is JPEG (EXIF), and a JPEG's WIRE size tracks its content — a
//     64-megapixel photo is megabytes, not 400 KB — so MaxRequestImageBytes already
//     bounds the decode demand of anything this probe misses.
//
// Pricing an unreadable image at the per-image ceiling instead was tried and
// rejected: it charged a 1 KB screenshot the same 64 MP as a bomb, so twenty
// ordinary small images were refused for a sum they could never reach. The gate
// must not invent cost it cannot measure.
func imageHeadPixels(b64 string) (px int64, ok bool) {
	head := decodeBase64Head(b64, headProbeBytes)
	if len(head) == 0 {
		return 0, false
	}
	// JPEG first, and by segment walk rather than DecodeConfig (R159 P1): a
	// legal APPn padding can push the SOF past any fixed prefix.
	//
	// R162: the walk itself is bounded by the prefix it is handed, so "the SOF
	// was past the prefix" must NOT be answered the same way as "this file states
	// no geometry" — that collapse left the R159 attack alive (a decodable 64 MP
	// JPEG with 256 KiB of APP15 still priced 0 px). On that signal only, the
	// walk is repeated over the FULL payload, which is bounded by MaxImageBytes
	// and only ever allocated when a JPEG's own SOF was not in the first 256 KiB.
	if w, h, ok := jpegHeadPixels(head); ok {
		return int64(w) * int64(h), true
	} else if w, h, ok := jpegFullPayloadPixels(b64, head); ok {
		return int64(w) * int64(h), true
	}
	if cfg, _, err := image.DecodeConfig(bytes.NewReader(head)); err == nil && cfg.Width > 0 && cfg.Height > 0 {
		return int64(cfg.Width) * int64(cfg.Height), true
	}
	if w, h, ok := webpHeadPixels(head); ok {
		return int64(w) * int64(h), true
	}
	return 0, false
}

// decodeBase64Head decodes at most limit bytes from the front of a base64 string,
// accepting the same variants the rest of the pipeline does: padded, unpadded, and
// the URL-safe alphabet (mirroring mcp/content.go decodePayload).
//
// It streams rather than slicing the string into a group-aligned prefix, because
// base64.DecodeString rejects a prefix that ends mid-group and a 4-char-aligned
// cut is easy to get wrong for the unpadded case. Reading stops at limit, so the
// cost is the limit, not the payload.
func decodeBase64Head(s string, limit int) []byte {
	s = strings.TrimSpace(s)
	// A data URI is not the block's shape, but hand-built blocks carry one often
	// enough that failing to see it would silently disable the pixel gate.
	if i := strings.Index(s, ";base64,"); i >= 0 {
		s = s[i+len(";base64,"):]
	}
	enc := base64.StdEncoding
	if strings.ContainsAny(s, "-_") {
		enc = base64.URLEncoding
	}
	if len(s)%4 != 0 {
		enc = enc.WithPadding(base64.NoPadding)
	}
	head, err := io.ReadAll(io.LimitReader(base64.NewDecoder(enc, strings.NewReader(s)), int64(limit)))
	if len(head) == 0 {
		_ = err // a short or malformed tail is expected: only the front matters here
		return nil
	}
	return head
}

// webpHeadPixels reads the canvas size a WebP declares, without decoding it.
//
// A WebP is RIFF-framed: "RIFF" + size + "WEBP", then a chunk list. The first
// chunk a real encoder writes carries the geometry in one of three layouts:
//
//	VP8X  extended format — 24-bit little-endian canvas width-1 and height-1 at
//	      payload offsets 4..9 (0..3 are flags + reserved)
//	VP8   lossy bitstream — 3-byte frame tag, the start code 9d 01 2a, then
//	      14-bit width and height (each padded with 2 scaling-hint bits)
//	VP8L  lossless bitstream — 0x2f signature, then 14-bit width-1 and 14-bit
//	      height-1 packed little-endian into one uint32
//
// This mirrors tool's webpGeometry rather than sharing it: the dependency runs
// tool -> llm, so there is no import that would let the two share one copy without
// either a cycle or moving the file tool owns today. Both copies are pinned to the
// same three layouts by their own tests — tool's TestF181* feeds webpGeometry the
// VP8X/VP8/VP8L headers, and TestF190WebPGeometryIsProbed feeds the same VP8X layout
// to this one — so neither can be edited into disagreeing with the format without a
// test failing. What the two parsers do with a disagreement differs on purpose:
// tool's is a REFUSAL gate and this one is a CHARGE, so a miss here under-charges a
// single image while a miss there lets a bomb through.
//
// Every branch validates its own signature and length and reports ok=false on
// anything unexpected: a mis-parse here would charge an image the wrong price,
// and under-pricing is what this gate must never do.
func webpHeadPixels(data []byte) (int, int, bool) {
	if len(data) < 20 || !bytes.Equal(data[0:4], []byte("RIFF")) || !bytes.Equal(data[8:12], []byte("WEBP")) {
		return 0, 0, false
	}
	off := 12
	for off+8 <= len(data) {
		fourCC := string(data[off : off+4])
		size := int(binary.LittleEndian.Uint32(data[off+4 : off+8]))
		body := data[off+8:]
		truncated := false
		if size < 0 || size > len(body) {
			// A truncated chunk is not this probe's business (framing reports it),
			// but its declared length must not steer the walk past the buffer.
			size = len(body)
			truncated = true
		}
		body = body[:size]
		switch fourCC {
		case "VP8X":
			if len(body) < 10 {
				return 0, 0, false
			}
			w := int(body[4]) | int(body[5])<<8 | int(body[6])<<16
			h := int(body[7]) | int(body[8])<<8 | int(body[9])<<16
			return w + 1, h + 1, true
		case "VP8 ":
			if len(body) < 10 || body[3] != 0x9d || body[4] != 0x01 || body[5] != 0x2a {
				return 0, 0, false
			}
			w := (int(body[6]) | int(body[7])<<8) & 0x3fff
			h := (int(body[8]) | int(body[9])<<8) & 0x3fff
			if w == 0 || h == 0 {
				return 0, 0, false
			}
			return w, h, true
		case "VP8L":
			if len(body) < 5 || body[0] != 0x2f {
				return 0, 0, false
			}
			bits := binary.LittleEndian.Uint32(body[1:5])
			return int(bits&0x3fff) + 1, int((bits>>14)&0x3fff) + 1, true
		}
		if truncated {
			return 0, 0, false
		}
		off += 8 + size
		if size%2 == 1 {
			off++ // RIFF chunks are padded to an even length
		}
	}
	return 0, 0, false
}

// jpegFullPayloadPixels re-walks a JPEG whose SOF was not inside headProbeBytes.
//
// This is the R162 completion of the R159 fix. The segment walk is O(segments)
// in step count but O(bytes) in the offsets it must reach, so an APPn pad larger
// than the probe window still ends the walk on index bounds. Measured (R162, own
// fixture): 8000x8000 flat JPEG = 1,000,591 B -> charged 64,000,000 px; the same
// picture with 4x APP15 (256 KiB) of padding -> charged 0 px, so 13 of 16 copies
// survived a 256 MP budget at 12,000,000 px each. Padding is legal, so this is
// not a malformed-input edge case.
//
// The cost is bounded by construction: the full base64 payload of ONE image is at
// most MaxImageBytes (5 MiB) by the gate upstream, so this allocates <=5 MiB and
// only for a JPEG that already failed the prefix probe. Ordinary images (SOF at
// byte ~600) never reach it.
func jpegFullPayloadPixels(b64 string, head []byte) (int, int, bool) {
	if _, _, _, err := jpegHeadPixelsX(head); err != errJPEGHeadTruncated {
		return 0, 0, false // not a JPEG, or a JPEG that does state geometry: no re-probe
	}
	full := decodeBase64Head(b64, MaxImageBytes)
	if len(full) <= len(head) {
		return 0, 0, false // payload no larger than the prefix: nothing new to read
	}
	w, h, ok, _ := jpegHeadPixelsX(full)
	return w, h, ok
}

// jpegHeadPixels walks JPEG marker segments to the SOF header and reads the
// declared geometry, without decoding any scan data.
//
// Why this exists (R159 P1, independently reproduced by R155): the generic
// image.DecodeConfig path needs the SOF marker inside headProbeBytes. A JPEG may
// legally pad an APPn segment arbitrarily, so an attacker can push the real SOF
// past any fixed prefix while the picture stays fully decodable — R159 built
// 62-64 MP files at ~1 MiB that way, and sixteen of them charged 0 px against a
// 256 MP budget (1024 MP / 3.81 GiB decoded, a 4x overshoot). Raising the prefix
// only moves the boundary; walking the segment chain removes it, because the
// walk cost is O(segments), not O(bytes), and every segment states its own
// length.
//
// The comment this replaces claimed "a JPEG's wire size tracks its pixels, so a
// 64 MP JPEG is megabytes and MaxRequestImageBytes bounds it". Measured false: a
// flat-colour 64 MP JPEG is ~988 KiB, comfortably inside the 5 MiB per-image cap.
//
// Every branch validates its own signature and length and reports ok=false on
// anything unexpected: a mis-parse here would charge an image the wrong price,
// and under-pricing is what this gate must never do.
// errJPEGHeadTruncated is jpegHeadPixels' third, distinct answer (R162).
//
// ok=false alone cannot distinguish "this file states no geometry" from "this
// prefix ended before the SOF did", and those two want OPPOSITE treatment at the
// pricing layer: the first is a caller error, the second is exactly the attack
// R159 built. Collapsing them was the R162 finding — the segment walk is O(bytes)
// over the prefix it is given, so a FILE whose SOF sits past headProbeBytes ended
// the walk on index bounds and reported "no geometry", which priced a decodable
// 64 MP JPEG at 0 px (measured: 11 of 16 kept = 704 MP against a 256 MP budget).
var errJPEGHeadTruncated = errors.New("jpeg: SOF beyond the probe prefix")

func jpegHeadPixels(data []byte) (int, int, bool) {
	w, h, ok, _ := jpegHeadPixelsX(data)
	return w, h, ok
}

// jpegHeadPixelsX is jpegHeadPixels plus the truncation signal described above.
// ok=true means the geometry was read; ok=false with a nil error means the data
// is not a JPEG or states no usable geometry; a non-nil error means the prefix
// ran out before the answer, so the caller must re-probe from the FULL payload.
func jpegHeadPixelsX(data []byte) (int, int, bool, error) {
	// SOI (FF D8), then a chain of markers.
	if len(data) < 4 || data[0] != 0xFF || data[1] != 0xD8 {
		return 0, 0, false, nil
	}
	off := 2
	for off+1 < len(data) {
		if data[off] != 0xFF {
			return 0, 0, false, nil // not a marker boundary: stop, do not guess
		}
		// Skip fill bytes (0xFF may be repeated before a marker).
		for off+1 < len(data) && data[off+1] == 0xFF {
			off++
		}
		if off+1 >= len(data) {
			return 0, 0, false, errJPEGHeadTruncated
		}
		marker := data[off+1]
		off += 2
		switch {
		case marker == 0xD8 || marker == 0x01 || (marker >= 0xD0 && marker <= 0xD7):
			// Standalone markers: no length field.
			continue
		case marker == 0xD9: // EOI before any SOF
			return 0, 0, false, nil
		case marker == 0xDA: // SOS: scan data starts, SOF should have come first
			return 0, 0, false, nil
		}
		if off+2 > len(data) {
			return 0, 0, false, errJPEGHeadTruncated
		}
		segLen := int(binary.BigEndian.Uint16(data[off : off+2]))
		if segLen < 2 {
			return 0, 0, false, nil
		}
		// SOF0..SOF15 except DHT(C4), JPG(C8) and DAC(CC).
		if marker >= 0xC0 && marker <= 0xCF &&
			marker != 0xC4 && marker != 0xC8 && marker != 0xCC {
			// SOF payload: precision(1) height(2) width(2) ...
			if off+7 > len(data) {
				return 0, 0, false, errJPEGHeadTruncated // do not invent geometry
			}
			h := int(binary.BigEndian.Uint16(data[off+3 : off+5]))
			w := int(binary.BigEndian.Uint16(data[off+5 : off+7]))
			if w == 0 || h == 0 {
				return 0, 0, false, nil
			}
			// The segment length is never trusted below 8 here: a declared length
			// too short to hold the SOF fields is a lie, not a header.
			if segLen < 8 {
				return 0, 0, false, nil
			}
			return w, h, true, nil
		}
		off += segLen
		if off > len(data) {
			return 0, 0, false, errJPEGHeadTruncated
		}
	}
	return 0, 0, false, errJPEGHeadTruncated
}
