package llm

import (
	"bytes"
	"encoding/base64"
	"image"
	"image/png"
	"strings"
	"testing"
)

// F190 — the SUM of decode demand, across both gates (R150 finding 2 & 4).
//
// R150's measurement: twenty 8000x8000 flat-colour PNGs are 433935 B each on the
// wire — 8.28 MiB, comfortably inside MaxRequestImageBytes, and exactly
// MaxRequestImages of them — yet each expands to 244 MiB of RGBA, so the request's
// downstream decode demand is 4.77 GiB while the gate reported it as bounded at
// 16 MiB. Nothing in the pipeline bounded that sum: MaxImagePixels is per-IMAGE
// (each of the twenty passes) and MaxRequestImageBytes is wire BYTES (8.28 MiB
// passes). R150 also found the structural gap that let this survive: no test ever
// put the two gates in the same room. `grep MaxImagePixels.*MaxRequestImageBytes`
// over every _test.go returned zero hits, and F183's fixtures are random base64
// bytes, which are not decodable images at all.
//
// These tests use REAL PNGs, so the pixel probe sees real geometry and the byte
// gate sees the real wire cost of the artifact R150 measured.

// flatPNG builds a real w x h PNG of one colour. A flat image is what makes the
// bomb cheap on the wire and expensive in memory, which is the entire finding:
// deflate compresses a constant scanline to almost nothing, so the FILE size
// tracks scanlines, not pixels.
func flatPNG(t *testing.T, w, h int) []byte {
	t.Helper()
	// Gray, not RGBA: this fixture is built at 8000x8000 in several tests and RGBA
	// would allocate 256 MiB per call for pixels the encoder immediately discards.
	// A zero-padded Gray Pix slice is one flat black image, which is exactly the
	// pathological shape (deflate reduces each scanline to a few bytes).
	img := image.NewGray(image.Rect(0, 0, w, h))
	var buf bytes.Buffer
	if err := png.Encode(&buf, img); err != nil {
		t.Fatalf("encode %dx%d png: %v", w, h, err)
	}
	return buf.Bytes()
}

// pngImagesMsg is one user turn carrying n copies of one real PNG, each as its own
// image block — the shape of a request that uploaded the same bomb repeatedly.
func pngImagesMsg(t *testing.T, n int, pngBytes []byte) Message {
	t.Helper()
	blocks := make([]ContentBlock, 0, n+1)
	blocks = append(blocks, TextBlock("看图"))
	for i := 0; i < n; i++ {
		blocks = append(blocks, ImageBlock(ImagePNG, base64.StdEncoding.EncodeToString(pngBytes)))
	}
	return Message{Role: RoleUser, Content: blocks}
}

// The fixture must reproduce R150's numbers, or the test below proves nothing about
// the case R150 reported. Encoded size inside the byte budget is the load-bearing
// part: if a future encoder change pushed it over 16 MiB the count would be capped
// by the BYTE gate and the pixel gate would never be exercised.
func TestF190Twenty8000x8000PassesByteGateButNotPixelGate(t *testing.T) {
	one := flatPNG(t, 8000, 8000)
	px := int64(8000) * 8000
	if px != maxImagePixelsPerImage {
		t.Fatalf("fixture: 8000x8000 must be exactly the per-image pixel ceiling, got %d", px)
	}
	// The per-IMAGE byte estimate for this fixture: 8000x8000 flat colour is a few
	// hundred KB, which is why the per-request byte gate waves twenty of them through.
	if got := base64DecodedBytes(base64.StdEncoding.EncodeToString(one)); got != len(one) {
		t.Fatalf("fixture: byte estimate %d disagrees with the real encoded size %d", got, len(one))
	}
	twenty := int64(len(one)) * MaxRequestImages
	if twenty > MaxRequestImageBytes {
		t.Fatalf("fixture no longer reaches the pixel gate: %d x %d B = %d B exceeds the %d B byte budget",
			MaxRequestImages, len(one), twenty, MaxRequestImageBytes)
	}

	msgs := []Message{pngImagesMsg(t, MaxRequestImages, one)}
	out := BudgetImages(msgs)

	// The whole point: R150 measured 20 of these being KEPT. The pixel sum must now
	// refuse most of them, and the count kept must equal exactly what 256 MP allows.
	want := MaxRequestImages
	if allowed := int(MaxRequestImagePixels / px); allowed < want {
		want = allowed
	}
	got := countImages(out)
	if got != want {
		t.Fatalf("twenty 8000x8000 PNGs: the pixel budget (%d MP) allows %d image(s), kept %d "+
			"(decode demand kept = %d MiB)", MaxRequestImagePixels/1_000_000, want, got, int64(got)*px*4/(1<<20))
	}
	// And they are not lost silently: the omitted ones say so.
	notice := flattenAllText(out)
	if !strings.Contains(notice, "image not sent") {
		t.Fatalf("pixel-budget omissions were silent: %q", notice)
	}
	// The notice must name the pixel budget so the operator can act on it.
	if !strings.Contains(notice, "MP") {
		t.Fatalf("pixel-budget notice does not name the pixel budget: %q", notice)
	}
}

// RED guard: before F190 the gate kept all twenty (that WAS the bug). This asserts
// the old outcome is unreachable, in the direction that matters — not that some
// images are dropped, but that the total pixels kept is under the ceiling.
func TestF190KeptPixelsStayUnderTheCeiling(t *testing.T) {
	one := flatPNG(t, 8000, 8000)
	out := BudgetImages([]Message{pngImagesMsg(t, MaxRequestImages, one)})
	var kept int64
	for _, m := range out {
		for _, b := range m.Content {
			if b.Type != BlockImage {
				continue
			}
			px, ok := imageHeadPixels(b.Data)
			if !ok {
				t.Fatalf("the probe must read its own fixture's header")
			}
			kept += px
		}
	}
	if kept > MaxRequestImagePixels {
		t.Fatalf("kept %d px exceeds the %d px per-request ceiling (%d MiB of RGBA)",
			kept, MaxRequestImagePixels, kept*4/(1<<20))
	}
	if kept == 0 {
		t.Fatal("the pixel gate refused every image, including one that fits — 防误杀")
	}
}

// 防误杀 (must not refuse a realistic multimodal turn): four full-size 8000x8000
// photos are exactly 256 MP and must ALL travel, and an ordinary screenshot-sized
// batch (2 MP each) must travel untouched. A pixel gate that refuses either of
// these is worse than the bug it fixes.
func TestF190PixelGateKeepsRealisticTurns(t *testing.T) {
	big := flatPNG(t, 8000, 8000)
	four := []Message{pngImagesMsg(t, 4, big)}
	if got := countImages(BudgetImages(four)); got != 4 {
		t.Fatalf("4 x 8000x8000 = exactly the %d MP ceiling: all 4 must be kept, kept %d",
			MaxRequestImagePixels/1_000_000, got)
	}

	shot := flatPNG(t, 1600, 1250) // 2 MP, a full-screen screenshot at 1.25x
	eight := []Message{pngImagesMsg(t, 8, shot)}
	out := BudgetImages(eight)
	if got := countImages(out); got != 8 {
		t.Fatalf("8 x 2 MP screenshots = 16 MP, far inside the ceiling: all 8 must be kept, kept %d", got)
	}
	// Untouched means the SAME slice: no rebuild, no loss.
	if &out[0] != &eight[0] {
		t.Fatal("a turn inside every budget must not be rebuilt")
	}

	// A normal 2-image turn of small files stays identical, byte for byte.
	small := []Message{pngImagesMsg(t, 2, flatPNG(t, 400, 300))}
	before := small[0].Content[1].Data
	after := BudgetImages(small)
	if after[0].Content[1].Data != before {
		t.Fatal("the pixel gate re-encoded an image that fits")
	}
}

// An image whose header cannot be read is charged 0 px, NOT the per-image ceiling.
//
// This is the deliberate direction, and it is the opposite of what a first cut did:
// pricing the unmeasured at 64 MP charged a 1 KB screenshot the same as a bomb, so
// F183's twenty-small-image fixture was cut from 20 to 4 and ordinary turns were
// refused for a sum they could never reach. The compensating control is upstream,
// and it is asserted from the tool side (TestF190UnreadableHeadersAreRefusedUpstream)
// rather than here, because the refusal lives in tool.ImageGeometryError.
func TestF190UnreadableHeaderIsChargedZeroNotTheCeiling(t *testing.T) {
	opaque := imgB64(t, 4096) // random bytes: no PNG/JPEG/GIF/WebP header
	if _, ok := imageHeadPixels(opaque); ok {
		t.Fatal("fixture: random bytes must not parse as an image header")
	}
	e := imgPos{size: 4096, px: 0}
	if got := e.pixels(); got != 0 {
		t.Fatalf("an unreadable header must be charged 0 px (not invented cost), charged %d", got)
	}
	// Consequence, and the 防误杀 that pins the bug above: twenty 1 KB images whose
	// headers are unreadable are bounded by COUNT, exactly as before F190.
	msgs := []Message{imagesMsg(t, MaxRequestImages, 1024)}
	if got := countImages(BudgetImages(msgs)); got != MaxRequestImages {
		t.Fatalf("%d small images with unreadable headers must all be kept (count gate only), kept %d",
			MaxRequestImages, got)
	}
}

// The probe must not decode the picture: reading the header of a 64 MP image is
// cheap, and the whole gate depends on that. This pins the observable consequence —
// the probe succeeds on a real bomb without allocating its pixels, which is why the
// gate can run on every request.
func TestF190HeaderProbeReadsRealGeometry(t *testing.T) {
	for _, c := range []struct{ w, h int }{{8000, 8000}, {1, 125000}, {1600, 1250}, {16384, 1024}} {
		data := flatPNG(t, c.w, c.h)
		px, ok := imageHeadPixels(base64.StdEncoding.EncodeToString(data))
		if !ok {
			t.Fatalf("%dx%d: the header probe could not read its own fixture", c.w, c.h)
		}
		if want := int64(c.w) * int64(c.h); px != want {
			t.Fatalf("%dx%d: probe reported %d px, want %d", c.w, c.h, px, want)
		}
	}
}

// WebP has no stdlib decoder, so the probe carries its own RIFF parser. If that path
// stops working the pixel gate silently stops seeing WebP geometry — a fail-open in
// the exact format R150/Task R138 flagged as the easiest bomb container.
func TestF190WebPGeometryIsProbed(t *testing.T) {
	// VP8X canvas: "RIFF"+size+"WEBP"+"VP8X"+size+flags(4)+w-1(3 LE)+h-1(3 LE).
	vp8x := []byte{
		'R', 'I', 'F', 'F', 0, 0, 0, 0, 'W', 'E', 'B', 'P',
		'V', 'P', '8', 'X', 10, 0, 0, 0,
		0, 0, 0, 0,
		0xff, 0x1f, 0x00, // 8191 -> 8192
		0xff, 0x1f, 0x00, // 8191 -> 8192
	}
	px, ok := imageHeadPixels(base64.StdEncoding.EncodeToString(vp8x))
	if !ok {
		t.Fatal("VP8X geometry was not probed — the WebP path is fail-open")
	}
	if want := int64(8192) * 8192; px != want {
		t.Fatalf("VP8X probe reported %d px, want %d", px, want)
	}
	// And it agrees with the price the sum gate charges: one 8192x8192 WebP is more
	// than the 256 MP ceiling only in aggregate, so this one alone is kept.
	if px > MaxRequestImagePixels {
		t.Logf("note: fixture is larger than the per-request ceiling (%d px)", px)
	}
}
