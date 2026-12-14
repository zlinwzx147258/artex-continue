package tool

import (
	"bytes"
	"encoding/base64"
	"encoding/binary"
	"image"
	"image/color"
	"image/gif"
	"image/jpeg"
	"image/png"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/Autumn-27/norma/llm"
)

// 1x1 fully transparent PNG — the smallest thing http.DetectContentType still
// recognises as image/png.
const tinyPNGBase64 = "iVBORw0KGgoAAAANSUhEUgAAAAEAAAABCAYAAAAfFcSJAAAADUlEQVR42mNkYPhfDwAChwGA60e6kgAAAABJRU5ErkJggg=="

func tinyPNG(t *testing.T) []byte {
	t.Helper()
	b, err := base64.StdEncoding.DecodeString(tinyPNGBase64)
	if err != nil {
		t.Fatalf("decode reference PNG: %v", err)
	}
	return b
}

// imageBlockOf returns the first image block of a result, or false.
func imageBlockOf(res Result) (llm.ContentBlock, bool) {
	for _, b := range res.Content {
		if b.Type == llm.BlockImage {
			return b, true
		}
	}
	return llm.ContentBlock{}, false
}

func TestReadReturnsImageBlock(t *testing.T) {
	dir := t.TempDir()
	png := tinyPNG(t)
	if err := os.WriteFile(filepath.Join(dir, "dot.png"), png, 0o644); err != nil {
		t.Fatal(err)
	}

	res := run(t, NewRead(), dir, map[string]any{"file_path": "dot.png"})
	if res.IsError {
		t.Fatalf("reading a small PNG should succeed: %q", res.Flatten())
	}
	img, ok := imageBlockOf(res)
	if !ok {
		t.Fatalf("result has no image block: %+v", res.Content)
	}
	if img.MediaType != llm.ImagePNG {
		t.Fatalf("media type = %q, want %q", img.MediaType, llm.ImagePNG)
	}
	if img.Data == "" {
		t.Fatal("image block carries no data")
	}
	// Data must be raw base64 of the file bytes, never a data: URI.
	if strings.HasPrefix(img.Data, "data:") {
		t.Fatalf("Data should be bare base64, got %q", img.Data[:24])
	}
	decoded, err := base64.StdEncoding.DecodeString(img.Data)
	if err != nil {
		t.Fatalf("Data is not valid base64: %v", err)
	}
	if !bytes.Equal(decoded, png) {
		t.Fatal("decoded image data does not match the file on disk")
	}
	// A short caption must accompany the image so the transcript stays readable.
	text := res.Flatten()
	if !strings.Contains(text, "dot.png") || !strings.Contains(text, string(llm.ImagePNG)) {
		t.Fatalf("caption missing path/media type: %q", text)
	}
	if len(text) > 512 {
		t.Fatalf("caption should stay short, got %d bytes", len(text))
	}
}

func TestReadImageMediaTypes(t *testing.T) {
	dir := t.TempDir()
	cases := []struct {
		name string
		want llm.ImageMediaType
	}{
		{"a.png", llm.ImagePNG},
		{"a.jpg", llm.ImageJPEG},
		{"a.gif", llm.ImageGIF},
		{"a.webp", llm.ImageWebP},
	}
	for _, c := range cases {
		if err := os.WriteFile(filepath.Join(dir, c.name), validImageFixture(t, c.name), 0o644); err != nil {
			t.Fatal(err)
		}
		res := run(t, NewRead(), dir, map[string]any{"file_path": c.name})
		img, ok := imageBlockOf(res)
		if !ok {
			t.Fatalf("%s: no image block (flatten=%q)", c.name, res.Flatten())
		}
		if img.MediaType != c.want {
			t.Errorf("%s: media type = %q, want %q", c.name, img.MediaType, c.want)
		}
	}
}

// validImageFixture builds a structurally COMPLETE image of the named type.
//
// The media-type matrix must use files a provider would accept: Read now refuses
// images whose container framing is broken, so the previous header-only stubs
// (a magic number plus padding, no IHDR/IEND) are exactly the truncated input
// that check exists to reject. png/jpeg/gif come from the stdlib encoders, so the
// fixture cannot drift from a real file.
func validImageFixture(t *testing.T, name string) []byte {
	t.Helper()
	if name == "a.webp" {
		return webpFixture()
	}
	img := image.NewRGBA(image.Rect(0, 0, 2, 2))
	img.Set(0, 0, color.RGBA{R: 0xff, A: 0xff})
	var buf bytes.Buffer
	var err error
	switch name {
	case "a.png":
		err = png.Encode(&buf, img)
	case "a.jpg":
		err = jpeg.Encode(&buf, img, nil)
	case "a.gif":
		err = gif.Encode(&buf, img, nil)
	default:
		t.Fatalf("unknown fixture %q", name)
	}
	if err != nil {
		t.Fatalf("encode %s fixture: %v", name, err)
	}
	return buf.Bytes()
}

// webpFixture is a structurally RIFF-framed WebP. The stdlib ships no WebP
// encoder (golang.org/x/image/webp is not a dependency), and the Read path
// validates WebP by its RIFF framing alone, so a correctly sized container is the
// fixture that exercises WebP detection.
func webpFixture() []byte {
	chunk := []byte("VP8L\x05\x00\x00\x00\x2f\x00\x00\x00\x00\x00")
	b := make([]byte, 0, 12+len(chunk))
	b = append(b, "RIFF"...)
	var sz [4]byte
	// RIFF's size field counts everything after itself: "WEBP" + the chunk.
	binary.LittleEndian.PutUint32(sz[:], uint32(4+len(chunk)))
	b = append(b, sz[:]...)
	return append(append(b, "WEBP"...), chunk...)
}

func TestReadOversizedImageIsClearError(t *testing.T) {
	dir := t.TempDir()
	// A valid PNG header followed by enough padding to blow past the cap.
	big := append([]byte("\x89PNG\r\n\x1a\n"), bytes.Repeat([]byte{0x00}, llm.MaxImageBytes)...)
	if err := os.WriteFile(filepath.Join(dir, "big.png"), big, 0o644); err != nil {
		t.Fatal(err)
	}

	res := run(t, NewRead(), dir, map[string]any{"file_path": "big.png"})
	if _, ok := imageBlockOf(res); ok {
		t.Fatal("oversized image must not be returned as an image block")
	}
	text := res.Flatten()
	if !res.IsError {
		t.Fatalf("oversized image should be an error result: %q", text)
	}
	if !strings.Contains(text, "big.png") || !strings.Contains(text, "limit") {
		t.Fatalf("error should name the file and explain the limit: %q", text)
	}
	// The message is a hint for the model, not a payload — keep it small.
	if len(text) > 1024 {
		t.Fatalf("error text too long: %d bytes", len(text))
	}
}

// Regression guard: a non-image binary keeps the exact old one-line notice.
func TestReadNonImageBinaryUnchanged(t *testing.T) {
	dir := t.TempDir()
	blob := []byte{0x00, 0x01, 0x02, 'h', 'i'}
	if err := os.WriteFile(filepath.Join(dir, "blob.bin"), blob, 0o644); err != nil {
		t.Fatal(err)
	}
	res := run(t, NewRead(), dir, map[string]any{"file_path": "blob.bin"})
	if _, ok := imageBlockOf(res); ok {
		t.Fatal("non-image binary must not produce an image block")
	}
	// Byte-for-byte the previous behaviour, including the em dash.
	want := "[binary file blob.bin not shown — 5 bytes]"
	if got := res.Flatten(); got != want {
		t.Fatalf("binary notice changed:\n got %q\nwant %q", got, want)
	}
}

// offset/limit address lines and are documented as ignored for images: the whole
// image must still come back, or the model would receive truncated pixels.
func TestReadImageIgnoresOffsetLimit(t *testing.T) {
	dir := t.TempDir()
	png := tinyPNG(t)
	if err := os.WriteFile(filepath.Join(dir, "dot.png"), png, 0o644); err != nil {
		t.Fatal(err)
	}
	res := run(t, NewRead(), dir, map[string]any{"file_path": "dot.png", "offset": 3, "limit": 1})
	img, ok := imageBlockOf(res)
	if !ok {
		t.Fatalf("offset/limit must not suppress the image: %q", res.Flatten())
	}
	decoded, err := base64.StdEncoding.DecodeString(img.Data)
	if err != nil || !bytes.Equal(decoded, png) {
		t.Fatalf("image must be returned whole (err=%v)", err)
	}
}

// A structurally broken image must be refused locally, with a message that names
// the file and says what is wrong — never base64'd at the provider, where
// Anthropic's own integrity check turns it into an opaque 400.
func TestReadCorruptImageIsRefusedLocally(t *testing.T) {
	dir := t.TempDir()
	full := tinyPNG(t)
	// A complete GIF with only its trailer removed: the header still parses, so
	// this isolates the trailer check from the header probe.
	gifBytes := pixGIF(t)
	cases := []struct {
		name string
		data []byte
		want string
	}{
		{
			// The exact scenario M2/F9 flagged: an intact header (so the 512-byte
			// DetectContentType probe still says image/png) with the body cut short.
			"truncated.png",
			full[:len(full)-12],
			"IEND",
		},
		{
			"header-only.png",
			[]byte("\x89PNG\r\n\x1a\n"),
			"header is truncated or malformed",
		},
		{
			"truncated.jpg",
			[]byte("\xff\xd8\xff\xe0\x00\x10JFIF\x00" + strings.Repeat("\x00\x41", 64)),
			"header is truncated or malformed",
		},
		{
			"trailerless.gif",
			gifBytes[:len(gifBytes)-1],
			"GIF trailer",
		},
	}

	for _, c := range cases {
		if err := os.WriteFile(filepath.Join(dir, c.name), c.data, 0o644); err != nil {
			t.Fatal(err)
		}
		res := run(t, NewRead(), dir, map[string]any{"file_path": c.name})
		if _, ok := imageBlockOf(res); ok {
			t.Fatalf("%s: a corrupt image must not reach the provider as an image block", c.name)
		}
		if !res.IsError {
			t.Fatalf("%s: corrupt image should be an error result: %q", c.name, res.Flatten())
		}
		text := res.Flatten()
		if !strings.Contains(text, c.name) {
			t.Errorf("%s: error must name the file: %q", c.name, text)
		}
		if !strings.Contains(text, c.want) {
			t.Errorf("%s: error should explain the cause (%q): %q", c.name, c.want, text)
		}
		// A hint for the model, not a payload.
		if len(text) > 1024 {
			t.Errorf("%s: error text too long: %d bytes", c.name, len(text))
		}
	}
}

// pixGIF returns a complete 2x2 GIF (trailer included).
func pixGIF(t *testing.T) []byte {
	t.Helper()
	var buf bytes.Buffer
	if err := gif.Encode(&buf, image.NewRGBA(image.Rect(0, 0, 2, 2)), nil); err != nil {
		t.Fatalf("encode gif: %v", err)
	}
	return buf.Bytes()
}

// A truncated WebP is caught by RIFF framing, even though no stdlib decoder can
// parse one — the check must not depend on a WebP decoder existing.
func TestReadTruncatedWebPIsRefused(t *testing.T) {
	dir := t.TempDir()
	full := webpFixture()
	// Drop the last payload byte: DetectContentType still sees "RIFF….WEBPVP8L" and
	// reports image/webp, but the RIFF size field now overstates the file length —
	// the one signal available for a format no stdlib decoder can parse.
	cut := full[:len(full)-1]
	if err := os.WriteFile(filepath.Join(dir, "cut.webp"), cut, 0o644); err != nil {
		t.Fatal(err)
	}
	res := run(t, NewRead(), dir, map[string]any{"file_path": "cut.webp"})
	if _, ok := imageBlockOf(res); ok {
		t.Fatalf("truncated WebP must not be sent: %q", res.Flatten())
	}
	if text := res.Flatten(); !res.IsError || !strings.Contains(text, "cut.webp") || !strings.Contains(text, "RIFF") {
		t.Fatalf("truncated WebP needs a clear error: %q", text)
	}
}

// A valid WebP must still pass: the RIFF check has to accept a well-formed
// container precisely when the file length matches what the header declares.
func TestReadValidWebpStillPasses(t *testing.T) {
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "ok.webp"), webpFixture(), 0o644); err != nil {
		t.Fatal(err)
	}
	res := run(t, NewRead(), dir, map[string]any{"file_path": "ok.webp"})
	img, ok := imageBlockOf(res)
	if !ok {
		t.Fatalf("a well-formed WebP must still be returned as an image: %q", res.Flatten())
	}
	if img.MediaType != llm.ImageWebP {
		t.Fatalf("media type = %q, want %q", img.MediaType, llm.ImageWebP)
	}
}

// Pixel count and file size are independent, so a small file can still blow past
// a provider's per-side limit. The caption carries the geometry so the model can
// decide to crop; the read itself must still succeed.
func TestReadImageCaptionReportsDimensions(t *testing.T) {
	dir := t.TempDir()
	// 600x400 flat PNG: well under MaxImageBytes, so the read must not be refused.
	img := image.NewRGBA(image.Rect(0, 0, 600, 400))
	var buf bytes.Buffer
	if err := png.Encode(&buf, img); err != nil {
		t.Fatal(err)
	}
	if buf.Len() >= llm.MaxImageBytes {
		t.Fatalf("fixture unexpectedly exceeds the byte cap: %d", buf.Len())
	}
	if err := os.WriteFile(filepath.Join(dir, "wide.png"), buf.Bytes(), 0o644); err != nil {
		t.Fatal(err)
	}
	res := run(t, NewRead(), dir, map[string]any{"file_path": "wide.png"})
	if _, ok := imageBlockOf(res); !ok {
		t.Fatalf("valid image must be returned: %q", res.Flatten())
	}
	if text := res.Flatten(); !strings.Contains(text, "600x400 px") {
		t.Fatalf("caption should report pixel dimensions: %q", text)
	}
}

// Task F9 / M4's claim was "Capture only touches BlockText, so images pass
// through". Capture is a *string* function, so the claim is really about its CALL
// SITES: it is safe only while none of them is handed an image's base64. That is
// an invariant of this package's own source, and a future tool that spelled
// Capture(tc, img.Data) would reintroduce the exact bug M4 ruled out. Pin it.
func TestCaptureIsNeverCalledWithAnImagePayload(t *testing.T) {
	files, err := filepath.Glob("*.go")
	if err != nil {
		t.Fatal(err)
	}
	// Verified by inspection: each one captures plain text produced by a shell
	// command, a filtered listing, a match set, or a line-numbered file read.
	// files.go's only use is readCapture, which the image path skips (see the test
	// below). If a new call site appears, confirm its argument can never be an
	// image block's Data before trusting it.
	imagePayload := []string{"b.Data", "img.Data", "block.Data", ".MediaType", "base64"}

	for _, f := range files {
		if strings.HasSuffix(f, "_test.go") {
			continue
		}
		src, err := os.ReadFile(f)
		if err != nil {
			t.Fatal(err)
		}
		for i, line := range strings.Split(string(src), "\n") {
			if !strings.Contains(line, "Capture(") && !strings.Contains(line, "CaptureOnce(") {
				continue
			}
			for _, bad := range imagePayload {
				if strings.Contains(line, bad) {
					t.Errorf("%s:%d Capture called with an image payload (%q): %s",
						f, i+1, bad, strings.TrimSpace(line))
				}
			}
		}
	}
}

// The image path must bypass readCapture entirely: that function cuts at a line
// boundary, which for base64 means a half-encoded payload.
func TestReadImagePathDoesNotCallReadCapture(t *testing.T) {
	src, err := os.ReadFile("files.go")
	if err != nil {
		t.Fatal(err)
	}
	body := string(src)
	start := strings.Index(body, "func readImageResult(")
	if start < 0 {
		t.Fatal("readImageResult not found")
	}
	end := strings.Index(body[start:], "\nfunc ")
	if end < 0 {
		end = len(body) - start
	}
	imgFn := body[start : start+end]
	// Code only: the function's own comments legitimately NAME readCapture while
	// explaining why it is skipped.
	var code []string
	for _, line := range strings.Split(imgFn, "\n") {
		if t := strings.TrimSpace(line); strings.HasPrefix(t, "//") {
			continue
		} else {
			code = append(code, t)
		}
	}
	joined := strings.Join(code, "\n")
	if strings.Contains(joined, "readCapture") || strings.Contains(joined, "Capture(") {
		t.Fatal("readImageResult must not run the image through the text output cap")
	}
	// It must, however, still emit the bytes as a real image block.
	if !strings.Contains(joined, "llm.ImageBlock(") {
		t.Fatal("readImageResult should build an image block")
	}
}

// The image block must survive the global post-tool output cap untouched. The
// cap lives in the harness (it rewrites only BlockText); this mirrors that loop
// so the guarantee is pinned here, next to the code that builds the blocks.
func TestReadImageSurvivesOutputCap(t *testing.T) {
	dir := t.TempDir()
	png := tinyPNG(t)
	if err := os.WriteFile(filepath.Join(dir, "dot.png"), png, 0o644); err != nil {
		t.Fatal(err)
	}
	res := run(t, NewRead(), dir, map[string]any{"file_path": "dot.png"})
	tc := &ToolContext{WorkingDir: dir, MaxOutputChars: 10}
	for i, b := range res.Content {
		if b.Type == llm.BlockText {
			res.Content[i].Text = CaptureOnce(tc, b.Text)
		}
	}
	img, ok := imageBlockOf(res)
	if !ok {
		t.Fatal("output cap dropped the image block")
	}
	decoded, err := base64.StdEncoding.DecodeString(img.Data)
	if err != nil || !bytes.Equal(decoded, png) {
		t.Fatalf("output cap corrupted the image payload (err=%v)", err)
	}
}
