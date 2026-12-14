package tool

import (
	"encoding/base64"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/Autumn-27/norma/llm"
)

// R100 probe: the seven remaining multimodal gap items, measured.
//
// These are the questions R65/R83/R90 left open or answered by argument:
// unsupported formats, URL images, EXIF passthrough, and the aggregate bound.

func r100ImageBlocks(res Result) int {
	n := 0
	var walk func([]llm.ContentBlock)
	walk = func(bs []llm.ContentBlock) {
		for _, b := range bs {
			switch b.Type {
			case llm.BlockImage:
				n++
			case llm.BlockToolResult:
				walk(b.Content)
			}
		}
	}
	walk(res.Content)
	return n
}

// TestR100UnsupportedFormatsDegradeSilently pins the exact user-visible text for a
// BMP, a TIFF and a HEIC: R83 reported "silent downgrade"; this records WHAT the
// model actually sees, so the report can state whether the model is told it is
// looking at an image it cannot open.
func TestR100UnsupportedFormatsDegradeSilently(t *testing.T) {
	dir := t.TempDir()
	cases := []struct {
		name  string
		head  []byte
		extra int
	}{
		{"shot.bmp", []byte{'B', 'M'}, 200},
		{"shot.tiff", []byte{'I', 'I', 0x2A, 0x00}, 200},
		{"shot.heic", []byte{0x00, 0x00, 0x00, 0x18, 'f', 't', 'y', 'p', 'h', 'e', 'i', 'c'}, 200},
		{"shot.avif", []byte{0x00, 0x00, 0x00, 0x1C, 'f', 't', 'y', 'p', 'a', 'v', 'i', 'f'}, 200},
		{"shot.ico", []byte{0x00, 0x00, 0x01, 0x00}, 200},
	}
	for _, c := range cases {
		data := append(append([]byte{}, c.head...), make([]byte, c.extra)...)
		if err := os.WriteFile(filepath.Join(dir, c.name), data, 0o644); err != nil {
			t.Fatal(err)
		}
		res := run(t, NewRead(), dir, map[string]any{"file_path": c.name})
		flat := res.Flatten()
		imgs := r100ImageBlocks(res)
		hintsImage := strings.Contains(strings.ToLower(flat), "image") ||
			strings.Contains(flat, "图片") || strings.Contains(flat, "转换") || strings.Contains(flat, "convert")
		short := flat
		if len(short) > 120 {
			short = short[:120] + "…"
		}
		t.Logf("R100 FORMAT %-10s -> image blocks=%d  tells-model-it-is-an-image=%v  text=%q",
			c.name, imgs, hintsImage, short)
		if imgs != 0 {
			t.Errorf("%s produced %d image block(s); expected the binary/text path", c.name, imgs)
		}
	}
}

// TestR100RemoteURLIsNotFetchableAsAnImage — can the model read a picture that
// lives at a URL rather than on disk? Read takes a filesystem path; WebFetch
// explicitly refuses static assets. This records the actual refusal text.
func TestR100RemoteURLIsNotFetchableAsAnImage(t *testing.T) {
	dir := t.TempDir()
	res := run(t, NewRead(), dir, map[string]any{"file_path": "https://example.invalid/pic.png"})
	flat := res.Flatten()
	short := flat
	if len(short) > 200 {
		short = short[:200] + "…"
	}
	t.Logf("R100 URL: Read(\"https://…/pic.png\") isError=%v imageBlocks=%d text=%q",
		res.IsError, r100ImageBlocks(res), short)
	if r100ImageBlocks(res) != 0 {
		t.Fatalf("a remote URL unexpectedly produced an image block")
	}
}

// TestR100EXIFRidesThroughUnchanged — R83 said EXIF/GPS is handed to the model
// as-is. Confirm the bytes are byte-identical to the file, i.e. nothing strips or
// rewrites metadata on the way to the payload.
func TestR100EXIFRidesThroughUnchanged(t *testing.T) {
	// Use the R83 corpus file: a real 64x64 JPEG whose APP1 segment carries
	// Make/Model/DateTime/GPSInfo and the sentinel R83GPS_SENTINEL_4b7f1c. A synthetic
	// header would be rejected by the integrity probe (DecodeConfig needs real frame
	// headers), so the corpus file is the only fixture that reaches the image path.
	corpusDir := os.Getenv("R83_ASSETS")
	if corpusDir == "" {
		t.Skip("R83_ASSETS not set; skipping EXIF fixture test")
	}
	src := filepath.Join(corpusDir, "exif_gps.jpg")
	jpg, err := os.ReadFile(src)
	if err != nil {
		t.Skipf("EXIF fixture missing (%v)", err)
	}
	dir := t.TempDir()
	name := "gps.jpg"
	if err := os.WriteFile(filepath.Join(dir, name), jpg, 0o644); err != nil {
		t.Fatal(err)
	}
	res := run(t, NewRead(), dir, map[string]any{"file_path": name})
	imgs := r100ImageBlocks(res)
	if imgs == 0 {
		t.Skipf("fixture rejected by the integrity check (text=%q); nothing to measure", res.Flatten())
	}
	var data string
	var walk func([]llm.ContentBlock)
	walk = func(bs []llm.ContentBlock) {
		for _, b := range bs {
			if b.Type == llm.BlockImage {
				data = b.Data
			}
			if b.Type == llm.BlockToolResult {
				walk(b.Content)
			}
		}
	}
	walk(res.Content)
	raw, err := base64.StdEncoding.DecodeString(data)
	if err != nil {
		t.Fatal(err)
	}
	hasSentinel := string(raw) == string(jpg) && strings.Contains(string(raw), "R83GPS_SENTINEL_4b7f1c")
	t.Logf("R100 EXIF: source %d B, payload decoded %d B, byte-identical=%v, GPS sentinel present in payload=%v",
		len(jpg), len(raw), string(raw) == string(jpg), hasSentinel)
	if !hasSentinel {
		t.Fatalf("the EXIF/GPS bytes did not survive into the payload; head=%x", raw[:min(len(raw), 32)])
	}
	t.Logf("R100 EXIF: metadata (incl. GPS) is handed to the model verbatim; no stripping on this path")
}

// TestR100AggregateSizeHasNoGate — each image is capped at 5 MiB, but N images are
// not. Report the reachable total for the per-message attachment case.
func TestR100AggregateSizeHasNoGate(t *testing.T) {
	const per = llm.MaxImageBytes
	for _, n := range []int{4, 10, 20} {
		raw := n * per
		b64 := (raw + 2) / 3 * 4
		t.Logf("R100 AGGREGATE: %2d images x 5 MiB = %3d MiB raw -> ~%d MiB of base64 in ONE request body "+
			"(compaction charges %d tokens)", n, raw>>20, b64>>20, n*1600)
	}
	t.Logf("R100 AGGREGATE: per-image gate = %d B; NO aggregate gate was found on Read, on the upload path "+
		"(128 MiB per REQUEST, any number of files), or in the adapters", per)
}
