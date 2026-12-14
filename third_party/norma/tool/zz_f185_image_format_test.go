package tool

// F185 — three R145 findings, all in F182's format sniffer.
//
// 1. BMP was "BM" + a known DIB header size and nothing else, so 40 arbitrary bytes
//    with 'B','M' and 0x28 at offset 14 were announced as a picture. The 14-byte
//    BITMAPFILEHEADER carries two fields that make the claim falsifiable — bfSize
//    (offset 2, the file's own length) and bfOffBits (offset 10, where the pixels
//    start) — and both live inside the bytes every caller already holds.
// 2. The ICO verdict depended on how much of the file the caller had read
//    (6+16*count <= len), so Read (whole file) and the upload manifest (512-byte
//    window) disagreed for 32+ entry icons — the exact F182 divergence. The verdict
//    is now a function of the first 22 bytes and the (stat-known) file size only.
// 3. The R78 pre-read allocation guard only fired for the formats
//    http.DetectContentType recognises, so a 128 MiB BMP was read in full just to be
//    answered with one sentence. The guard now recognises the unsupported formats
//    from the same 512-byte window.
//
// The red arms below fail on the pre-F185 code; the green arms and the
// keep-working corpus (real BMP/TIFF/HEIC/AVIF/ICO, real PNG/JPEG/GIF/WebP, BMW text,
// 6 MiB text) run against the bytes on disk, not only against synthetic fixtures.

import (
	"encoding/binary"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"github.com/Autumn-27/norma/llm"
)

// f185BMP builds a BMP with the given DIB header size. bfSize/bfOffBits are written
// verbatim so a test can make the header self-consistent or deliberately not.
func f185BMP(dib uint32, bfSize, bfOffBits uint32, length int) []byte {
	b := make([]byte, length)
	copy(b, "BM")
	binary.LittleEndian.PutUint32(b[2:6], bfSize)
	binary.LittleEndian.PutUint32(b[10:14], bfOffBits)
	if length >= 18 {
		binary.LittleEndian.PutUint32(b[14:18], dib)
	}
	if length >= 30 {
		binary.LittleEndian.PutUint32(b[18:22], 1) // width
		binary.LittleEndian.PutUint32(b[22:26], 1) // height
		binary.LittleEndian.PutUint16(b[26:28], 1) // planes
		binary.LittleEndian.PutUint16(b[28:30], 24)
	}
	return b
}

// f185ICO builds a genuine ICONDIR with n entries: every entry declares the same
// 1-byte payload, which sits immediately after the directory — what a real .ico does.
func f185ICO(n int) []byte {
	b := make([]byte, 6+16*n+1)
	b[2], b[3] = 1, 0
	binary.LittleEndian.PutUint16(b[4:6], uint16(n))
	dirEnd := uint32(6 + 16*n)
	for i := 0; i < n; i++ {
		e := b[6+16*i:]
		e[0], e[1] = 16, 16                          // width, height
		e[2] = 0                                     // colour count
		e[3] = 0                                     // reserved
		binary.LittleEndian.PutUint16(e[4:6], 1)     // planes
		binary.LittleEndian.PutUint16(e[6:8], 32)    // bit count
		binary.LittleEndian.PutUint32(e[8:12], 1)    // bytes in resource
		binary.LittleEndian.PutUint32(e[12:16], dirEnd) // image offset
	}
	return b
}

// TestF185BMPHeaderOnlyBlobIsNotAPicture — red arm for finding 1. R145's case: 40
// bytes, "BM" in front, 40 at offset 14. Pre-fix that is announced as a BMP picture;
// post-fix it is an anonymous binary, because a 40-byte file cannot contain a 14-byte
// file header plus the 40-byte DIB header it claims.
func TestF185BMPHeaderOnlyBlobIsNotAPicture(t *testing.T) {
	blobs := map[string][]byte{
		// R145's exact shape: 40 bytes, DIB size 40, bfSize claiming the same 40.
		"r145-40byte-bm": f185BMP(40, 40, 0, 40),
		// Same blob with an unstated bfSize (0) — still not a picture.
		"bm-bfsize-zero": f185BMP(40, 0, 0, 40),
		// A 54-byte blob that declares a 54 KiB file: the declared length is not the
		// file the caller is holding.
		"bm-size-lie": f185BMP(40, 54*1000, 54, 54),
		// Header-only file whose bfSize is bigger than its headers but leaves
		// bfOffBits at 0 — the pixel offset contradicts the declared payload.
		"bm-offbits-zero-with-payload": f185BMP(40, 4000, 0, 54),
		// Reserved-too-few: bfOffBits lands inside the DIB header.
		"bm-offbits-inside-header": f185BMP(40, 4000, 30, 54),
	}
	for name, blob := range blobs {
		if got := UnsupportedImageFormatNameOf(blob, int64(len(blob))); got != "" {
			t.Errorf("%s: a %d-byte blob was announced as %q; it is not a picture",
				name, len(blob), got)
		}
		// The prefix-only caller (upload manifest shape) must agree.
		head := blob
		if len(head) > UnsupportedImageSniffBytes {
			head = head[:UnsupportedImageSniffBytes]
		}
		if got := UnsupportedImageFormatNameOf(head, int64(len(blob))); got != "" {
			t.Errorf("%s: prefix caller announced %q for the same file", name, got)
		}
	}

	// End to end: Read must fall through to the ordinary binary notice, not the
	// picture notice, and must not claim the blob is an image.
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "blob.bin"), f185BMP(40, 40, 0, 40), 0o644); err != nil {
		t.Fatal(err)
	}
	got := run(t, NewRead(), dir, map[string]any{"file_path": "blob.bin"}).Flatten()
	t.Logf("F185 40-byte BM blob -> %q", got)
	if strings.Contains(strings.ToLower(got), "not one of the image formats") {
		t.Errorf("40-byte BM blob still announced as an unsupported image: %q", got)
	}
	if !strings.Contains(got, "[binary file") {
		t.Errorf("40-byte BM blob lost the binary notice: %q", got)
	}
}

// TestF185BMPConsistentHeadersStillDetected — the guard must not eat real BMPs:
// all four DIB variants, a palette bitmap, and the corpus bitmap on disk.
func TestF185BMPConsistentHeadersStillDetected(t *testing.T) {
	cases := map[string][]byte{
		"core-12":     f185BMP(12, 26, 26, 26),
		"info-40":     f185BMP(40, 54, 54, 54),
		"v4-108":      f185BMP(108, 122, 122, 122),
		"v5-124":      f185BMP(124, 138, 138, 138),
		"palette-1078": f185BMP(40, 1078, 1078, 1078),
		"header-only": f185BMP(40, 54, 0, 54), // bfOffBits 0 in a header-only file
	}
	for name, b := range cases {
		if got := UnsupportedImageFormatNameOf(b, int64(len(b))); got != imgFmtBMP {
			t.Errorf("%s: real BMP not detected, got %q", name, got)
		}
	}
	// Both caller shapes on a file that is bigger than the sniff window.
	big := f185BMP(40, 512+1024, 54, 512+1024)
	if got := UnsupportedImageFormatNameOf(big, int64(len(big))); got != imgFmtBMP {
		t.Errorf("whole-file caller lost the BMP: %q", got)
	}
	if got := UnsupportedImageFormatNameOf(big[:512], int64(len(big))); got != imgFmtBMP {
		t.Errorf("window caller lost the BMP: %q", got)
	}

	assets := r83Assets(t)
	real := filepath.Join(assets, "f.bmp")
	data, err := os.ReadFile(real)
	if err != nil {
		t.Fatal(err)
	}
	if got := UnsupportedImageFormatNameOf(data, int64(len(data))); got != imgFmtBMP {
		t.Errorf("corpus f.bmp (%d bytes) not detected: %q", len(data), got)
	}
	if got := UnsupportedImageFormatNameOf(data[:512], int64(len(data))); got != imgFmtBMP {
		t.Errorf("corpus f.bmp through a 512-byte window not detected: %q", got)
	}
}

// TestF185ICOVerdictIsWindowIndependent — red arm for finding 2. Every legal entry
// count must give the same verdict through the whole file and through a 512-byte
// window; pre-fix count>=32 disagreed, which is how the manifest came to hand the
// model a bare path for an icon Read had already labelled.
func TestF185ICOVerdictIsWindowIndependent(t *testing.T) {
	for _, n := range []int{1, 16, 31, 32, 40, 64, 100, 255} {
		full := f185ICO(n)
		want := UnsupportedImageFormatNameOf(full, int64(len(full)))
		if want != imgFmtICO {
			t.Fatalf("ICO with %d entries (%d bytes) not detected whole-file: %q", n, len(full), want)
		}
		for _, window := range []int{22, 512, UnsupportedImageSniffBytes} {
			head := full
			if len(head) > window {
				head = head[:window]
			}
			if got := UnsupportedImageFormatNameOf(head, int64(len(full))); got != want {
				t.Errorf("ICO with %d entries: %d-byte window says %q, whole file says %q",
					n, window, got, want)
			}
		}
		// The whole-file entry point must agree when the whole file really is the whole
		// file.
		if got := UnsupportedImageFormatName(full); got != imgFmtICO {
			t.Errorf("ICO with %d entries: whole-file call says %q", n, got)
		}
	}
}

// TestF185ICOJunkStillRejected — dropping the directory-fit requirement must not turn
// every 00 00 01 00 into an icon. The guards that do the work are the entry count, the
// declared directory fitting the file on disk, and the first entry's fixed fields.
//
// Known and accepted tolerance (documented in isICO): an all-zero first entry is not
// rejected, because an ICONDIR carries no file-length field to cross-check against and
// requiring a live payload would call a truncated icon "not a picture". The junk below
// is rejected by the checks that remain.
func TestF185ICOJunkStillRejected(t *testing.T) {
	junk := map[string][]byte{
		"count-65535":      {0x00, 0x00, 0x01, 0x00, 0xFF, 0xFF},
		"count-zero":       f185ICOPatch(func(b []byte) { b[4], b[5] = 0, 0 }),
		"header-only-32":   {0x00, 0x00, 0x01, 0x00, 0x20, 0x00},
		"directory-too-big": f185ICOPatch(func(b []byte) { b[4], b[5] = 100, 0 }), // 100 entries in a 23-byte file
		"reserved-nonzero": f185ICOPatch(func(b []byte) { b[9] = 7 }),
		"planes-7":         f185ICOPatch(func(b []byte) { binary.LittleEndian.PutUint16(b[10:12], 7) }),
		"bitcount-3":       f185ICOPatch(func(b []byte) { binary.LittleEndian.PutUint16(b[12:14], 3) }),
		"not-type-1":       f185ICOPatch(func(b []byte) { b[2] = 2 }),
		"reserved-word":    f185ICOPatch(func(b []byte) { b[0] = 1 }),
	}
	for name, b := range junk {
		if got := UnsupportedImageFormatNameOf(b, int64(len(b))); got != "" {
			t.Errorf("%s: junk announced as %q", name, got)
		}
	}
}

func f185ICOPatch(patch func([]byte)) []byte {
	b := f185ICO(1)
	patch(b)
	return b
}

// TestF185CorpusVerdictsUnchanged — the whole keep-working matrix in one place: real
// BMP/TIFF/HEIC/AVIF/ICO keep their notice, the four supported formats keep their
// image block, and BMW text stays text.
func TestF185CorpusVerdictsUnchanged(t *testing.T) {
	assets := r83Assets(t)
	dir := t.TempDir()
	want := map[string]string{
		"f.bmp": imgFmtBMP, "f.tiff": imgFmtTIFF, "f.heic": imgFmtHEIC,
		"f.avif": imgFmtAVIF, "f.ico": imgFmtICO,
	}
	for name, format := range want {
		data, err := os.ReadFile(filepath.Join(assets, name))
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dir, name), data, 0o644); err != nil {
			t.Fatal(err)
		}
		if got := UnsupportedImageFormatNameOf(data, int64(len(data))); got != format {
			t.Errorf("%s: verdict %q, want %q", name, got, format)
		}
		if got := UnsupportedImageFormatNameOf(data[:512], int64(len(data))); got != format {
			t.Errorf("%s: window verdict %q, want %q", name, got, format)
		}
		res := run(t, NewRead(), dir, map[string]any{"file_path": name})
		msg := res.Flatten()
		if !strings.Contains(msg, format) || !strings.Contains(msg, "cannot see") {
			t.Errorf("%s: Read notice lost the format/refusal: %q", name, msg)
		}
		if _, ok := imageBlockOf(res); ok {
			t.Errorf("%s: unsupported image produced an image block", name)
		}
	}
	for _, name := range []string{"f.png", "f.jpeg", "f.gif", "f.webp"} {
		data, err := os.ReadFile(filepath.Join(assets, name))
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dir, name), data, 0o644); err != nil {
			t.Fatal(err)
		}
		res := run(t, NewRead(), dir, map[string]any{"file_path": name})
		if _, ok := imageBlockOf(res); !ok {
			t.Errorf("%s: supported image lost its image block: %q", name, res.Flatten())
		}
		if got := UnsupportedImageFormatNameOf(data, int64(len(data))); got != "" {
			t.Errorf("%s: supported image announced as unsupported %q", name, got)
		}
	}
	// BMW text: two letters that used to be half a signature.
	bmw := "BMW 3-series service notes\nBMW part numbers: 11 42 7 566 327\n"
	if err := os.WriteFile(filepath.Join(dir, "bmw.txt"), []byte(bmw), 0o644); err != nil {
		t.Fatal(err)
	}
	got := run(t, NewRead(), dir, map[string]any{"file_path": "bmw.txt"}).Flatten()
	if !strings.Contains(got, "1\tBMW 3-series service notes") {
		t.Errorf("BMW text did not come back as text: %q", got)
	}
	if strings.Contains(strings.ToLower(got), "image") {
		t.Errorf("BMW text announced as a picture: %q", got)
	}
}

// TestF185OversizedBMPAnsweredFromHeader — red arm for finding 3. A 128 MiB BMP over
// the 5 MiB per-image cap must be refused from its 512-byte header: the notice has to
// be the one the whole-file path produces, and the payload must never be allocated.
func TestF185OversizedBMPAnsweredFromHeader(t *testing.T) {
	const size = 128 << 20
	dir := t.TempDir()
	p := filepath.Join(dir, "huge.bmp")
	hdr := f185BMP(40, size, 54, 54)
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
	res := run(t, NewRead(), dir, map[string]any{"file_path": "huge.bmp"})
	runtime.ReadMemStats(&after)
	alloc := after.TotalAlloc - before.TotalAlloc
	t.Logf("F185 128 MiB BMP: TotalAlloc +%.1f MiB", float64(alloc)/(1<<20))

	got := res.Flatten()
	if got != UnsupportedImageNotice("huge.bmp", size, imgFmtBMP) {
		t.Errorf("oversized BMP notice differs from the whole-file notice:\n got %q\nwant %q",
			got, UnsupportedImageNotice("huge.bmp", size, imgFmtBMP))
	}
	if alloc > 16<<20 {
		t.Errorf("reading a 128 MiB BMP to refuse it allocated %.1f MiB (want <16 MiB); "+
			"the pre-read guard does not recognise BMP/TIFF/HEIC/AVIF/ICO",
			float64(alloc)/(1<<20))
	}
	if _, err := os.Stat(p); err != nil {
		t.Fatal(err)
	}
}

// TestF185OversizedGateKeepsPNGAndText — the widened guard must not change what
// happens to the files it already handled: an oversized supported image keeps the
// size refusal wording, and a large text file is still read as text.
func TestF185OversizedGateKeepsPNGAndText(t *testing.T) {
	assets := r83Assets(t)
	dir := t.TempDir()
	for _, name := range []string{"over5MiB.png", "text6MiB.log"} {
		data, err := os.ReadFile(filepath.Join(assets, name))
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dir, name), data, 0o644); err != nil {
			t.Fatal(err)
		}
	}
	png := run(t, NewRead(), dir, map[string]any{"file_path": "over5MiB.png"}).Flatten()
	if !strings.Contains(png, "per-image limit") {
		t.Errorf("oversized PNG lost its size refusal: %q", png)
	}
	txt := run(t, NewRead(), dir, map[string]any{"file_path": "text6MiB.log"}).Flatten()
	if !strings.Contains(txt, "1\tR83 six-megabyte") {
		t.Errorf("6 MiB text file was not read as text: %q", txt[:min(len(txt), 120)])
	}
	if strings.Contains(strings.ToLower(txt), "not one of the image formats") {
		t.Errorf("6 MiB text file announced as a picture")
	}
	_ = llm.MaxImageBytes
}