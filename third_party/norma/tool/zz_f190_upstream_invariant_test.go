package tool

import (
	"strings"
	"testing"

	"github.com/Autumn-27/norma/llm"
)

type importImageMediaType = llm.ImageMediaType

const (
	imagePNGRef  = llm.ImagePNG
	imageJPEGRef = llm.ImageJPEG
	imageGIFRef  = llm.ImageGIF
	imageWebPRef = llm.ImageWebP
)

// F190 — the invariants that make the per-request pixel budget's "unknown price is
// charged 0" safe (R150 finding 2 & 4, and the tool-side half of the fix).
//
// llm.BudgetImages charges an image 0 px when the header probe cannot read its
// geometry, because pricing the unmeasured at the per-image ceiling charged a 1 KB
// screenshot the same 64 MP as a bomb and cut ordinary turns from 20 images to 4.
// That is only defensible while an unreadable header cannot REACH an image block in
// the first place. These tests pin that, so if it ever regresses llm's price of 0
// becomes a real hole and this fails.

// An accepted container whose header will not parse is refused before it can become
// an image block — but by the FRAMING gate, not the geometry gate.
//
// That distinction is load-bearing and was measured, not assumed. F188's redesign
// deliberately stopped ImageGeometryError from refusing every unreadable header (it
// parses PNG's IHDR by hand instead, so a 2^31 dimension is JUDGED rather than waved
// through), because refusing a truncated stub would duplicate a clearer refusal that
// already owns that case. So the invariant is not "geometry refuses unreadable
// headers" — it is "SOME upstream gate refuses them, and for a size claim the
// geometry gate does not pass either".
func TestF190UnreadableHeadersAreRefusedUpstream(t *testing.T) {
	// The 2^31 PNG, which F188 is specifically about: a legal-looking chunk with a
	// dimension stdlib cannot represent. The geometry gate must judge it, not pass it.
	overflow := f181FlatPNG(t, 1, 1)
	copy(overflow[16:20], []byte{0x7f, 0xff, 0xff, 0xff})
	copy(overflow[20:24], []byte{0x7f, 0xff, 0xff, 0xff})
	if reason := ImageGeometryError(overflow); reason == "" {
		t.Fatal("a PNG declaring a 2^31 dimension must be judged by the geometry gate, not passed")
	} else {
		t.Logf("2^31 PNG refused by geometry: %s", reason)
	}

	// Truncated headers of every accepted container: the framing gate owns these.
	truncated := []struct {
		name string
		data []byte
		mt   importImageMediaType
	}{
		{"PNG", append([]byte{0x89, 'P', 'N', 'G', 0x0d, 0x0a, 0x1a, 0x0a}, 0, 0, 0, 0x0d, 'I', 'H', 'D', 'R'), imagePNGRef},
		{"JPEG", []byte{0xFF, 0xD8, 0xFF, 0xE0, 0x00}, imageJPEGRef},
		{"GIF", []byte("GIF89a"), imageGIFRef},
		{"WebP", []byte("RIFF\x00\x00\x00\x00WEBP"), imageWebPRef},
	}
	for _, c := range truncated {
		geo := ImageGeometryError(c.data)
		integ := imageIntegrityError(c.mt, c.data)
		if geo == "" && integ == "" {
			t.Errorf("%s with an unreadable header passed BOTH upstream gates "+
				"(geometry %q, integrity %q) — llm's charge-0 would become a hole", c.name, geo, integ)
			continue
		}
		t.Logf("%-5s geometry=%q integrity=%q", c.name, geo, integ)
	}

	// The complement that keeps this honest: a container this gate was never able to
	// read is NOT refused by the geometry gate, because refusing a foreign format is
	// the format gate's job and this one is a bomb net.
	if reason := ImageGeometryError([]byte{0x00, 0x01, 0x02, 0x03, 0x04, 0x05, 0x06, 0x07, 0x08, 0x09}); reason != "" {
		t.Errorf("an unidentifiable container must not be refused by the geometry gate: %s", reason)
	}
}

// The per-image pixel ceiling must agree with llm's copy of the same number.
// The dependency runs tool -> llm, so llm cannot import MaxImagePixels; it carries
// the value instead. This test is what stops the two from drifting, which matters
// because llm's copy mirrors the gate that refuses one oversized image.
func TestF190PixelCeilingsAgree(t *testing.T) {
	const llmMirror = 64_000_000
	if MaxImagePixels != llmMirror {
		t.Fatalf("tool.MaxImagePixels = %d but llm's mirror is %d — update llm.imagehead's copy",
			MaxImagePixels, llmMirror)
	}
	// The advice number must be exactly the square root of the pixel ceiling: the
	// whole point of F190 finding 3 is that advising MaxImageDim (16384) led the
	// operator into a second refusal at 16384*16384 = 268 MP.
	if got := int64(minSafestImageSide) * int64(minSafestImageSide); got != MaxImagePixels {
		t.Fatalf("advice constant %d squares to %d px, want the ceiling %d — advice should name "+
			"the largest square that passes, with no slack", minSafestImageSide, got, MaxImagePixels)
	}
	if minSafestImageSide > MaxImageDim {
		t.Fatalf("advice constant %d exceeds the per-side limit %d", minSafestImageSide, MaxImageDim)
	}
}

// The refusals must not send the operator into each other. R150 measured a two-hop
// dead end: a 30000x30000 BMP refused with "convert to PNG/JPEG", whose converted
// file the pixel gate refused again; and a 30000x30000 PNG refused on BYTES with
// "-resize 50%" advice, which yields 15000x15000 = 225 MP — still over the ceiling.
// Every refusal that suggests an edit must suggest one that passes the OTHER gate too.
func TestF190RefusalAdviceDoesNotLeadToADeadEnd(t *testing.T) {
	// F182 (unsupported format) must state the destination's limits, not just the
	// destination format.
	bmp := UnsupportedImageNotice("shot.bmp", 128<<20, "BMP")
	if !strings.Contains(bmp, "8000") {
		t.Errorf("the BMP conversion advice does not state the per-side limit: %q", bmp)
	}
	if !strings.Contains(bmp, "MP") {
		t.Errorf("the BMP conversion advice does not state the pixel limit: %q", bmp)
	}
	// And it must not send the operator to MaxImageDim, which the pixel gate refuses.
	if strings.Contains(bmp, "16384") {
		t.Errorf("the BMP advice names the per-side ceiling that the pixel gate refuses: %q", bmp)
	}

	// The byte-gate advice must state the pixel limit too, so one resize reaches a
	// file both gates accept.
	bytesMsg := oversizedImageResult("big.png", 6<<20).Flatten()
	if !strings.Contains(bytesMsg, "8000") || !strings.Contains(bytesMsg, "MP") {
		t.Errorf("the byte-limit advice omits the pixel limit it must also satisfy: %q", bytesMsg)
	}
	if strings.Contains(bytesMsg, "50%") {
		t.Errorf("the byte-limit advice still suggests a 50%% resize, which leaves a "+
			"30000x30000 image at 225 MP: %q", bytesMsg)
	}

	// The geometry refusal must not advise a side that its own pixel gate refuses.
	geoMsg := oversizedGeometryResult("bomb.png",
		ImageGeometryError(f181FlatPNG(t, 8000, 8001))).Flatten()
	if strings.Contains(geoMsg, "16384") {
		t.Errorf("the geometry advice names MaxImageDim (16384), which the pixel gate refuses: %q", geoMsg)
	}
	if !strings.Contains(geoMsg, "8000") {
		t.Errorf("the geometry advice does not name the safe side length: %q", geoMsg)
	}

	// The advice must be TRUE: 8000x8000 passes, 8000x8001 does not. Those are the two
	// calls the messages are telling the operator to land between.
	if reason := ImageGeometryError(f181FlatPNG(t, minSafestImageSide, minSafestImageSide)); reason != "" {
		t.Fatalf("the advised geometry %dx%d is itself refused: %s",
			minSafestImageSide, minSafestImageSide, reason)
	}
	if reason := ImageGeometryError(f181FlatPNG(t, minSafestImageSide, minSafestImageSide+1)); reason == "" {
		t.Fatalf("the advised geometry boundary is loose: %dx%d should be refused",
			minSafestImageSide, minSafestImageSide+1)
	}
}
