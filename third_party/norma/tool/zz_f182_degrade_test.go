package tool

// F182 — R138's silent degradation. BMP/TIFF/HEIC/AVIF/ICO land on the opaque
// "[binary file … not shown]" notice: the model is never told that the file IS a
// picture, that its format is NOT supported, or what to do about it. These tests
// pin the replacement contract: name the format, say it is unsupported, say the
// model cannot see it, and name the way out (convert to PNG/JPEG).
//
// The generic binary notice must stay byte-identical for real binaries — that is
// covered by TestReadNonImageBinaryUnchanged, which is why the unsupported-image
// check sits BEFORE isBinary but only fires on an exact magic number.

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// f182BMP is a minimal 1x1 24-bit BMP: file header (14) + BITMAPINFOHEADER (40).
func f182BMP() []byte {
	b := make([]byte, 54)
	copy(b, "BM")
	b[2] = 54 // pixel data offset == header size, i.e. zero pixels
	b[14] = 40
	b[18] = 1 // width 1
	b[22] = 1 // height 1
	b[26] = 1 // planes
	b[28] = 24
	return b
}

// f182TIFF is a minimal little-endian TIFF header (II*\0, IFD at offset 8).
func f182TIFF() []byte {
	b := make([]byte, 16)
	copy(b, "II")
	b[2], b[3] = 0x2A, 0x00
	b[4] = 8
	return b
}

// f182ISOBMFF builds a minimal ISO-BMFF ftyp box for the given major brand —
// the shape both HEIC and AVIF use.
func f182ISOBMFF(brand string) []byte {
	b := make([]byte, 24)
	b[3] = 20 // box size
	copy(b[4:], "ftyp")
	copy(b[8:], brand)
	copy(b[16:], brand) // minor brand, mirrors the major brand
	return b
}

// f182ICO is a minimal single-image ICO directory (type 1, one entry).
func f182ICO() []byte {
	b := make([]byte, 22)
	b[2], b[3] = 1, 0 // type 1 == icon
	b[4], b[5] = 1, 0 // one entry
	b[6], b[7] = 16, 16
	b[8] = 0  // palette
	b[9] = 0  // reserved
	b[10] = 1 // planes
	b[12] = 32
	return b
}

// TestReadUnsupportedImageSaysSo — the core regression. Each unsupported-but-real
// image format must produce a notice that (a) calls it an image, (b) names the
// format, (c) states it is unsupported / the model cannot see it, (d) says how to
// fix it. Before F182 all four were absent.
func TestReadUnsupportedImageSaysSo(t *testing.T) {
	cases := []struct {
		name   string
		file   string
		data   []byte
		format string
	}{
		{"bmp", "pic.bmp", f182BMP(), "BMP"},
		{"tiff", "pic.tiff", f182TIFF(), "TIFF"},
		{"heic", "pic.heic", f182ISOBMFF("heic"), "HEIC"},
		{"avif", "pic.avif", f182ISOBMFF("avif"), "AVIF"},
		{"ico", "pic.ico", f182ICO(), "ICO"},
	}
	dir := t.TempDir()
	for _, c := range cases {
		if err := os.WriteFile(filepath.Join(dir, c.file), c.data, 0o644); err != nil {
			t.Fatal(err)
		}
		res := run(t, NewRead(), dir, map[string]any{"file_path": c.file})
		got := res.Flatten()
		t.Logf("F182 %-5s -> %q", c.name, got)

		if _, ok := imageBlockOf(res); ok {
			t.Fatalf("%s: unsupported image must not produce an image block", c.name)
		}
		// (a) it is a picture, not an anonymous blob
		if !strings.Contains(strings.ToLower(got), "image") {
			t.Errorf("%s: notice does not say this is an image: %q", c.name, got)
		}
		// (b) the format is named
		if !strings.Contains(got, c.format) {
			t.Errorf("%s: notice does not name the format %s: %q", c.name, c.format, got)
		}
		// (c) unsupported, and the model cannot see it
		low := strings.ToLower(got)
		if !strings.Contains(low, "not one of the image formats") && !strings.Contains(low, "not supported") {
			t.Errorf("%s: notice does not say the format is unsupported: %q", c.name, got)
		}
		if !strings.Contains(low, "cannot see") {
			t.Errorf("%s: notice does not warn that the model cannot see the picture: %q", c.name, got)
		}
		// (d) the way out
		if !strings.Contains(low, "png") || !strings.Contains(low, "jpeg") {
			t.Errorf("%s: notice does not suggest converting to PNG/JPEG: %q", c.name, got)
		}
		// Never pretend the bytes were read.
		if strings.Contains(got, "1\t") {
			t.Errorf("%s: notice looks like file content: %q", c.name, got)
		}
	}
}

// TestReadUnsupportedImageKeepsBinaryNotice — the new branch must not swallow
// real binaries. A blob that merely starts with a near-miss ("B" / "II" without
// the rest of the signature) still takes the old opaque notice byte-for-byte.
func TestReadUnsupportedImageKeepsBinaryNotice(t *testing.T) {
	dir := t.TempDir()
	near := map[string][]byte{
		"notbmp.bin":  []byte("BZ\x00\x00\x00\x00\x00\x00\x00\x00\x00\x00\x00\x00\x00\x00\x00\x00\x00\x00"),
		"nottif.bin":  []byte("II\x00\x00\x00\x00\x00\x00\x00\x00"),
		"notico.bin":  []byte{0x00, 0x00, 0x01, 0x00, 0xFF, 0xFF}, // entry count absurd
		"typelie.mp4": append([]byte{0x00, 0x00, 0x00, 0x18}, append([]byte("ftypisom"), make([]byte, 12)...)...),
	}
	for name, data := range near {
		if err := os.WriteFile(filepath.Join(dir, name), data, 0o644); err != nil {
			t.Fatal(err)
		}
		got := run(t, NewRead(), dir, map[string]any{"file_path": name}).Flatten()
		if strings.Contains(strings.ToLower(got), "not one of the image formats") {
			t.Errorf("%s: a non-image was announced as an unsupported image: %q", name, got)
		}
	}
}
