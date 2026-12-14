package tool

import (
	"bytes"
	"encoding/binary"
	"fmt"
	"image"
	_ "image/gif"  // registers the GIF decoder for the header-only geometry probe
	_ "image/jpeg" // likewise for JPEG
	_ "image/png"  // likewise for PNG
)

// Dimension gate (F181 · R138 "维度炸弹").
//
// MaxImageBytes bounds one image FILE's size (the bytes of the picture on disk,
// after base64 decoding — see the constant's own doc in llm/types.go), and that
// cap works — 5 MiB exactly in, 5 MiB + 1 out. It says nothing about the
// PIXEL-decoded size, and the two are independent: R138 built a fully legal
// 30000x30000 PNG (correct CRCs, and image.Decode decompresses it) that is
// 0.87 MiB on disk but 3.35 GiB once expanded to RGBA. It passed the byte gate
// and was handed to a provider as a valid image block. Deflate is what makes
// this cheap to build: a constant scanline compresses to almost nothing, so the
// file size tracks the number of scanlines, not the number of pixels.
//
// The fix is a header-only probe (image.DecodeConfig reads the header and stops,
// never allocating the pixel buffer), so a bomb is refused before anything
// decodes it. Refusing is the honest outcome rather than resizing: the stdlib has
// no resampler, this fork may not add a dependency, and silently shrinking would
// hide from the operator that a 900-megapixel file is in the workspace at all.
//
// Two thresholds, because they answer two different bombs:
//
//   - MaxImagePixels is the primary gate: pixel count is what actually costs
//     memory (~4 bytes per pixel for every decoder in play), so it is the
//     quantity a square or rectangular bomb inflates.
//   - MaxImageDim catches the LONG STRIP that a pixel count waves through:
//     1x100000 is a 0.1-megapixel "image" whose decoded copy is trivially small,
//     yet no provider accepts a 100000-px side and no one meant to send a
//     1-px-wide strip. It also keeps w*h inside int32-ish ranges before the
//     multiply.
//
// 64 MP is not a round number, it is 8000x8000 exactly — the largest square that
// Anthropic's documented 8000-px-per-side limit accepts, i.e. the biggest image a
// provider is known to take today, and the exact geometry the R83 corpus
// (flat8000.png) and TestR83SizeEdges already pin as must-pass. Lower would
// reject an image that demonstrably works end to end; higher buys nothing, since
// providers downscale to their own limits (Anthropic to a 1568/2576 px long edge)
// while we would still pay the decode. MaxImageDim is deliberately looser than
// MaxImagePixels' square root (16384) because per-side limits vary by provider and
// mirroring one vendor's policy is not this gate's job.
const (
	// MaxImageDim is the largest accepted width or height, in pixels.
	MaxImageDim = 16384
	// MaxImagePixels is the largest accepted pixel count (width * height).
	MaxImagePixels = 64_000_000
)

// minSafestImageSide is the side length of the largest SQUARE image that passes
// both gates — floor(sqrt(MaxImagePixels)) = 8000.
//
// It exists for the ADVICE in refusals, not for the gate itself (F190 · R150
// finding 3). Quoting MaxImageDim in a "shrink it to this" sentence is what
// produced a documented dead end: 16384 px is the per-SIDE ceiling, and for any
// roughly square image the PIXEL ceiling binds first — 16384x16384 is 268 MP, 4.2x
// over a 64 MP limit. A user (or a model) told "≤16384 px/side" who complied ended
// up with a file this package still refuses. A square side of 8000 passes whatever
// the aspect ratio actually is, because w*h <= 8000*8000 whenever both sides are
// <= 8000, so it is the one number that is safe to name without reasoning about
// aspect ratio. (A long strip could still exceed 64 MP at 8000 px/side, but no
// message can cover every shape; the pixel ceiling is quoted alongside.)
const minSafestImageSide = 8000

// bytesPerPixel is the decoded cost of one pixel for the formats that reach a
// model: RGBA is 4 bytes and every decoder's intermediate buffers are at least
// that. Used only to state the cost in the error message.
const bytesPerPixel = 4

// ImageGeometryError reports why data declares a geometry the pipeline refuses to
// decode, or "" when the geometry is acceptable or cannot be determined.
//
// Exported because the image-to-model pipeline has exactly two byte sources — the
// Read tool (readImageResult) and MCP tool results (mcp/imageBlocks) — and both
// must apply one gate with one wording. A third source should call this rather
// than re-derive the rule.
//
// "Cannot be determined" is still allowed, but it no longer covers the case that
// mattered. F188 (R143) measured the old exception being exploited: a PNG declaring
// 2147483647x2147483647 made stdlib DecodeConfig answer "dimension overflow", so ok
// was false, so this gate returned "" — a PASS — and the MCP path, which has no
// framing check behind this one, handed the provider an image block for a file that
// can never be decoded. The cause was narrow: PNG's IHDR carries 32-BIT dimensions
// and DecodeConfig gives up on values that do not fit its int arithmetic instead of
// reporting them. So the fix is not to refuse every unreadable header — that would
// refuse truncated stubs whose framing check owns the clearer wording, and no file
// with no readable dimension can make a size claim worth bombing with. It is to
// stop depending on stdlib for PNG's geometry: pngGeometry below reads IHDR
// directly, so the number the file declares is the number this gate judges.
//
// What remains "no claim" is a PNG too short or too malformed to carry an IHDR at
// all (no dimension is being asserted), and any container this probe cannot
// identify — AVIF/HEIC/BMP are named and refused by the format gate instead.
//
// The probe takes no media type on purpose. It sniffs the container itself, so a
// server that labels a PNG bomb "image/webp" cannot slip past the WebP branch.
func ImageGeometryError(data []byte) string {
	w, h, ok := imageGeometry(data)
	if !ok {
		return ""
	}
	if w > MaxImageDim || h > MaxImageDim {
		return fmt.Sprintf(
			"its declared size %dx%d has a side longer than the %d px limit, so it cannot be decoded "+
				"reasonably (a decoded copy needs about %d MiB)",
			w, h, MaxImageDim, decodedMiB(w, h))
	}
	if px := int64(w) * int64(h); px > MaxImagePixels {
		return fmt.Sprintf(
			"its declared size %dx%d is %d pixels, over the %d pixel (%d megapixel) limit — a decoded "+
				"copy needs about %d MiB",
			w, h, px, MaxImagePixels, MaxImagePixels/1_000_000, decodedMiB(w, h))
	}
	return ""
}

// decodedMiB is the decoded footprint of a w x h image at bytesPerPixel, rounded
// up so a message never understates the cost it describes.
//
// The multiply is clamped, not just trusted: pngGeometry can legitimately report
// dimensions near 2^31 per side (that is the whole F188 case), and
// 2147483647 * 2147483647 * 4 is about 1.8e19, past int64's 9.2e18 — the naive
// expression silently wrapped and produced the message "needs about -16382 MiB",
// i.e. a refusal that argued against itself. Anything that large is reported as
// the saturation value; the exact figure is meaningless to a reader at that scale.
func decodedMiB(w, h int) int64 {
	const maxMiB = 1 << 40 // 1 TiB in MiB: far past any real limit, still finite
	px := int64(w) * int64(h)
	// px * 4 overflows once px exceeds this; clamp before the multiply.
	const safePx = (1<<62 - 1) / bytesPerPixel
	if px > safePx {
		return maxMiB
	}
	mib := (px*bytesPerPixel + (1 << 20) - 1) / (1 << 20)
	if mib > maxMiB {
		return maxMiB
	}
	return mib
}

// imageGeometry returns the width and height data declares, or ok=false when its
// header cannot be read.
//
// PNG is parsed by hand FIRST, and that order is the whole F188 fix. PNG's IHDR
// carries 32-bit width and height, but stdlib's DecodeConfig converts them through
// int32 arithmetic and, given a value that does not fit, returns the error
// "png: unsupported feature: dimension overflow" with zero dimensions instead of
// the declared size. A PNG declaring 2147483647x2147483647 therefore read as
// "header unreadable" and passed the gate; R143 measured it reaching the model
// through MCP. pngGeometry reads the four-byte fields the way the PNG spec defines
// them, so the number the file declares is the number the gate judges, and the
// overflow case is refused on its actual pixel count instead of slipping through.
//
// JPEG/GIF still go through image.DecodeConfig: their dimensions are 16-bit, so
// there is no equivalent overflow, and the stdlib header probes allocate nothing
// (they stop at the dimensions). WebP has no stdlib decoder (golang.org/x/image is
// not a dependency), so DecodeConfig reports "unknown format" for a perfectly good
// WebP and its canvas size is read out of the RIFF container by hand — otherwise
// WebP would be the one format with no dimension gate at all.
//
// A container this function cannot identify at all keeps ok=false, and the gate
// keeps letting it through: that is the format gate's business (AVIF/HEIC/BMP are
// named and refused elsewhere as unsupported formats), and no unreadable header
// can make a dimension claim worth bombing with.
func imageGeometry(data []byte) (int, int, bool) {
	if len(data) == 0 {
		return 0, 0, false
	}
	if w, h, ok := pngGeometry(data); ok {
		return w, h, true
	}
	if cfg, _, err := image.DecodeConfig(bytes.NewReader(data)); err == nil && cfg.Width > 0 && cfg.Height > 0 {
		return cfg.Width, cfg.Height, true
	}
	return webpGeometry(data)
}

// pngSignature is the 8-byte magic every PNG starts with.
var pngSignature = []byte{0x89, 'P', 'N', 'G', '\r', '\n', 0x1a, '\n'}

// pngGeometry reads the width and height out of a PNG's IHDR chunk without
// decoding anything.
//
// This deliberately trusts the four-byte BIG-ENDIAN fields rather than fixing
// stdlib's int32 limitation through it, because the question the gate asks is
// "what does this file claim to be", and 2147483647 is a perfectly well-formed
// claim that the gate must be able to see in order to refuse it.
//
// The IHDR CRC is deliberately NOT required. The gate's question is "how big does
// this file claim to be", and a damaged checksum does not make a 60000x60000 claim
// any less of a claim: the file is corrupt either way, and judging it on its pixel
// count costs nothing because a corrupt IHDR never appears in a picture a provider
// would have shown. Requiring the CRC would instead reopen the exact hole this
// function exists to close — a bomb writer that corrupts the checksum to make the
// dimension unreadable. Truncation, the common real-world damage, cannot reach the
// dimension fields at all: a file cut before byte 24 has zeros or garbage there,
// and a zero dimension is rejected below.
//
// ok=false therefore means "not a PNG, or too short to carry a dimension" — a
// signature we do not match, a length field that is not the 13 the spec requires,
// a first chunk that is not IHDR, fewer than 33 bytes, or a zero dimension (which
// no decoder accepts). The geometry gate treats all of those as "no claim", and
// the Read path's framing probe refuses a truncated header with its own wording.
func pngGeometry(data []byte) (int, int, bool) {
	const ihdrLen = 13
	if len(data) < 8+8+ihdrLen+4 || !bytes.Equal(data[0:8], pngSignature) {
		return 0, 0, false
	}
	if binary.BigEndian.Uint32(data[8:12]) != ihdrLen || string(data[12:16]) != "IHDR" {
		return 0, 0, false
	}
	w := binary.BigEndian.Uint32(data[16:20])
	h := binary.BigEndian.Uint32(data[20:24])
	if w == 0 || h == 0 {
		return 0, 0, false
	}
	// The fields are u32, but MaxImageDim is far below math.MaxInt32 on every
	// platform this runs on, so clamp before converting: a 32-bit int build would
	// otherwise wrap a value like 4294967295 into a small positive number and let
	// the bomb through. Clamping keeps the verdict "too big", which is correct.
	const maxRelevant = 1 << 31
	toInt := func(v uint32) int {
		if v >= maxRelevant {
			return maxRelevant
		}
		return int(v)
	}
	return toInt(w), toInt(h), true
}

// webpGeometry reads the canvas size a WebP declares, without decoding it.
//
// A WebP is RIFF-framed: "RIFF" + size + "WEBP", then a chunk list. The first
// chunk a real encoder writes carries the bitstream and the geometry in one of
// three layouts:
//
//	VP8X  extended format — 24-bit little-endian canvas width-1 and height-1 at
//	      payload offsets 4..9 (0..3 are flags + reserved)
//	VP8   lossy bitstream — 3-byte frame tag, the start code 9d 01 2a, then
//	      14-bit width and height (each padded with 2 scaling-hint bits)
//	VP8L  lossless bitstream — 0x2f signature, then 14-bit width-1 and 14-bit
//	      height-1 packed little-endian into one uint32
//
// Every branch validates its own signature and length and reports ok=false on
// anything unexpected: a mis-parse here would reject a valid image, which is a
// worse failure than letting an unusual container through to the provider.
func webpGeometry(data []byte) (int, int, bool) {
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
			// A truncated chunk is not this gate's business (the RIFF size check
			// reports it), but its declared length must not steer the walk past
			// the buffer.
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
