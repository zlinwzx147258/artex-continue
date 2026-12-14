package tool

// F196 — R155's two new shapes in F185's BMP sniffer.
//
// ① fileSize <= 0 (Stat failed / caller passed no size) made isBMP SKIP the
//    bfSize==fileSize cross-check, so a 54-byte blob that merely spelled a
//    self-consistent header was announced as a BMP again — R145's false positive
//    came back through the "unknown size" side door. A verdict that cannot be
//    cross-checked must degrade to "not a picture", not to "picture".
//
// ② A real BMP whose bfSize is 0 (old encoders leave the field unset) failed the
//    `bfSize < headers` test, so the file was not recognised BEFORE the read and
//    os.ReadFile allocated the whole thing. R155 measured TotalAlloc +128.1 MiB on
//    a 128 MiB BMP (vs +0.0 MiB for an equivalent bfSize-consistent file): the
//    R78/F185 pre-read guard was bypassed by a legal field value. Such a file IS a
//    picture — it must still be named, and the payload must never be allocated.

import (
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
)

// f196BMPZeroSize builds a BMP with bfSize (offset 2) left at 0 — what an old
// encoder emits — and a DIB header a real encoder could produce.
func f196BMPZeroSize(dib, length int, width, height int32, bits uint16) []byte {
	b := make([]byte, length)
	copy(b, "BM")
	if length >= 18 {
		putU32 := func(off int, v uint32) {
			b[off] = byte(v)
			b[off+1] = byte(v >> 8)
			b[off+2] = byte(v >> 16)
			b[off+3] = byte(v >> 24)
		}
		putU32(14, uint32(dib))
		putU32(18, uint32(width))
		putU32(22, uint32(height))
		b[26], b[27] = 1, 0 // planes = 1
		b[28], b[29] = byte(bits), byte(bits>>8)
	}
	return b
}

// TestF196UnknownFileSizeIsNotAPicture — red arm for ①. R145's 40-byte blob and a
// 54-byte header-only blob are both announced as BMP when the caller passes no size;
// neither is a picture, because nothing can confirm the header against a file.
func TestF196UnknownFileSizeIsNotAPicture(t *testing.T) {
	blobs := map[string][]byte{
		// Header-only 54-byte blob: self-consistent (bfSize == the 54 bytes on disk),
		// so it IS a picture when the size is known — and must not be when it is not.
		"header-only-54": f185BMP(40, 54, 54, 54),
		// The corpus bitmap, i.e. the 128 MiB shape R155 used: with a known size it is
		// a BMP no matter how much of it the caller holds.
		"corpus-window-54b": f196CorpusBMPWindow(t),
	}
	for name, blob := range blobs {
		// Control: with the real size (or, for the window fixture, the file's own size)
		// these bytes ARE a BMP — so the arm below cannot be "fixed" by rejecting BMPs.
		full := int64(len(blob))
		if name == "corpus-window-54b" {
			full = f196CorpusSize(t)
		}
		if got := UnsupportedImageFormatNameOf(blob, full); got != imgFmtBMP {
			t.Fatalf("%s: fixture is not a BMP even with a known size (%q); fixture is wrong", name, got)
		}
		for _, size := range []int64{0, -1} {
			if got := UnsupportedImageFormatNameOf(blob, size); got != "" {
				t.Errorf("%s: fileSize=%d (unknown, e.g. Stat failed) was announced as %q; "+
					"the bfSize cross-check cannot run, so the honest verdict is \"not a picture\"",
					name, size, got)
			}
		}
	}
}

// f196CorpusBMPWindow returns the first 54 bytes of the corpus bitmap: enough to
// spell a complete BITMAPFILEHEADER + BITMAPINFOHEADER, i.e. the shape a caller with
// a sniff window holds (and the shape the manifest hands over).
func f196CorpusBMPWindow(t *testing.T) []byte {
	t.Helper()
	b := f196CorpusBytes(t)
	return b[:min(54, len(b))]
}

func f196CorpusSize(t *testing.T) int64 {
	t.Helper()
	return int64(len(f196CorpusBytes(t)))
}

func f196CorpusBytes(t *testing.T) []byte {
	t.Helper()
	b, err := os.ReadFile(filepath.Join(r83Assets(t), "f.bmp"))
	if err != nil {
		t.Fatal(err)
	}
	return b
}

// TestF196ZeroBfSizeBMPStillRecognisedFromHeader — red arm for ②, format half: a
// real BMP with an unset bfSize must still be named (with its geometry checked), and
// junk with the same shape must not be.
func TestF196ZeroBfSizeBMPStillRecognisedFromHeader(t *testing.T) {
	good := map[string][]byte{
		// 1x1 24-bit, header-only, bfOffBits unset: the F182 fixture shape.
		"zero-size-1x1-24": f196BMPZeroSize(40, 54, 1, 1, 24),
		// A palette bitmap: 40-byte DIB + 256*4 palette, bfOffBits unset.
		"zero-size-palette": f196BMPZeroSize(40, 1078, 100, 100, 8),
		// V5 DIB (124) with a top-down (negative) height, which is legal.
		"zero-size-v5-topdown": f196BMPZeroSize(124, 138, 10, -10, 32),
	}
	for name, b := range good {
		if got := UnsupportedImageFormatNameOf(b, int64(len(b))); got != imgFmtBMP {
			t.Errorf("%s: real BMP with bfSize=0 not recognised (%q) — an old encoder's "+
				"file must still be named as a picture", name, got)
		}
		if got := UnsupportedImageFormatNameOf(b[:min(512, len(b))], int64(len(b))); got != imgFmtBMP {
			t.Errorf("%s: not recognised through a 512-byte window (%q)", name, got)
		}
	}

	junk := map[string][]byte{
		"zero-width":              f196BMPZeroSize(40, 54, 0, 1, 24),
		"zero-height":             f196BMPZeroSize(40, 54, 1, 0, 24),
		"planes-3":                f196BMPZeroSize(40, 54, 1, 1, 24),
		"bitcount-0":              f196BMPZeroSize(40, 54, 1, 1, 0),
		"bitcount-7":              f196BMPZeroSize(40, 54, 1, 1, 7),
		"dib-unknown":             f196BMPZeroSize(41, 55, 1, 1, 24),
		"truncated-below-headers": f196BMPZeroSize(40, 30, 1, 1, 24),
	}
	junk["planes-3"][26] = 3 // planes != 1 must be rejected on the geometry branch
	for name, b := range junk {
		if got := UnsupportedImageFormatNameOf(b, int64(len(b))); got != "" {
			t.Errorf("%s: junk with bfSize=0 announced as %q", name, got)
		}
	}

	// bfOffBits present but pointing past the file: the payload cannot be inside it.
	past := f196BMPZeroSize(40, 54, 1, 1, 24)
	past[10], past[11] = 200, 0
	if got := UnsupportedImageFormatNameOf(past, int64(len(past))); got != "" {
		t.Errorf("bfOffBits past EOF announced as %q", got)
	}
}

// TestF196ZeroBfSizeOversizedBMPAnsweredFromHeader — red arm for ②, allocation half.
// R155: a 128 MiB BMP with bfSize=0 was read in full (TotalAlloc +128.1 MiB) and then
// answered with the generic binary notice. Post-fix the header decides: the notice is
// the same one the whole-file path produces and the payload is never allocated.
func TestF196ZeroBfSizeOversizedBMPAnsweredFromHeader(t *testing.T) {
	const size = 128 << 20
	dir := t.TempDir()
	p := filepath.Join(dir, "huge-old.bmp")
	hdr := f196BMPZeroSize(40, 54, 8000, 8000, 24)
	hdr[10], hdr[11] = 54, 0 // bfOffBits = 54: pixels start right after the headers
	f, err := os.Create(p)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.Write(hdr); err != nil {
		t.Fatal(err)
	}
	if err := f.Truncate(size); err != nil {
		t.Fatal(err)
	}
	if err := f.Close(); err != nil {
		t.Fatal(err)
	}

	var before, after runtime.MemStats
	runtime.GC()
	runtime.ReadMemStats(&before)
	res := run(t, NewRead(), dir, map[string]any{"file_path": "huge-old.bmp"})
	runtime.ReadMemStats(&after)
	alloc := after.TotalAlloc - before.TotalAlloc
	t.Logf("F196 128 MiB BMP with bfSize=0: TotalAlloc +%.1f MiB", float64(alloc)/(1<<20))

	got := res.Flatten()
	if got != UnsupportedImageNotice("huge-old.bmp", size, imgFmtBMP) {
		t.Errorf("oversized bfSize=0 BMP notice differs from the whole-file notice:\n got %q\nwant %q",
			got, UnsupportedImageNotice("huge-old.bmp", size, imgFmtBMP))
	}
	if alloc > 16<<20 {
		t.Errorf("reading a 128 MiB bfSize=0 BMP to refuse it allocated %.1f MiB (want <16 MiB); "+
			"an unset bfSize must not disable the pre-read guard",
			float64(alloc)/(1<<20))
	}
	if strings.Contains(got, "[binary file") {
		t.Errorf("a real BMP was announced as an opaque binary: %q", got)
	}
}
