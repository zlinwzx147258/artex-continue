package tool

import (
	"bytes"
	"compress/zlib"
	"context"
	"encoding/binary"
	"encoding/json"
	"fmt"
	"hash/crc32"
	"image"
	"io"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"github.com/Autumn-27/norma/llm"
)

// F181 · 红/绿：维度炸弹（R138 §"维度炸弹"）。
//
// 缺陷是「字节闸门 ≠ 像素闸门」：MaxImageBytes 限的是【编码后】大小，而解码后的
// 内存只取决于像素数。R138 造了一张 CRC 正确、image.Decode 实测可解的
// 30000x30000 PNG：磁盘上 0.87 MiB（远小于 5 MiB），解码成 RGBA 是 3.35 GiB，
// 它被当成合法 image block 送给了上游。
//
// 本文件用【测试内生成的真炸弹】把这个事实钉住，而不是只断言代码形状：
//   - 炸弹是真 PNG：IDAT 是合法 zlib 流，逐行 inflate 出来的字节数正好是
//     h*(1+w)，所以「解码后 3.35 GiB」是算出来也是测出来的，不是估的；
//   - 红臂：炸弹过得了字节闸门与格式闸门（这两条断言就是「修之前会被接受」），
//     绿臂：加了几何闸门后被拒且文案清晰；
//   - 防误杀：1920x1080 / 3840x2160 / 4096x4096 必须继续通过；
//   - 边界：单边 16384 收 / 16385 拒，像素 64,000,000 收 / 64,000,001 拒；
//   - 收口：mcp 包用同一个 tool.ImageGeometryError，WebP（无 stdlib 解码器）也有闸门。
//
// ⚠️ 测试里【不】对 30000x30000 调 image.Decode：那要 3.35 GiB 常驻内存，会把
// 跑测试的机器打爆。改为流式 inflate 计数（见 inflateBytes），既证明「可解」，
// 又只占几百字节的缓冲。

// f181Chunk appends one PNG chunk (length, type, data, CRC).
func f181Chunk(w *bytes.Buffer, typ string, data []byte) {
	var n [4]byte
	binary.BigEndian.PutUint32(n[:], uint32(len(data)))
	w.Write(n[:])
	w.WriteString(typ)
	w.Write(data)
	crc := crc32.NewIEEE()
	crc.Write([]byte(typ))
	crc.Write(data)
	var c [4]byte
	binary.BigEndian.PutUint32(c[:], crc.Sum32())
	w.Write(c[:])
}

// f181FlatPNG builds a fully decodable 8-bit grayscale PNG of w x h filled with a
// constant. The IDAT is a real zlib stream of h scanlines, so every byte a decoder
// would produce is actually there; constant rows are why a 900-megapixel image
// still fits in under a megabyte on disk — which is the whole point of the bug.
func f181FlatPNG(t *testing.T, w, h int) []byte {
	t.Helper()
	if w <= 0 || h <= 0 || w > 1<<20 || h > 1<<20 {
		t.Fatalf("refusing to build a %dx%d fixture", w, h)
	}
	var out bytes.Buffer
	out.WriteString("\x89PNG\r\n\x1a\n")
	var ihdr [13]byte
	binary.BigEndian.PutUint32(ihdr[0:4], uint32(w))
	binary.BigEndian.PutUint32(ihdr[4:8], uint32(h))
	ihdr[8] = 8 // bit depth
	ihdr[9] = 0 // color type: grayscale
	f181Chunk(&out, "IHDR", ihdr[:])

	var idat bytes.Buffer
	zw, err := zlib.NewWriterLevel(&idat, zlib.BestCompression)
	if err != nil {
		t.Fatal(err)
	}
	row := make([]byte, 1+w) // leading 0 = filter type None
	for y := 0; y < h; y++ {
		if _, err := zw.Write(row); err != nil {
			t.Fatal(err)
		}
	}
	if err := zw.Close(); err != nil {
		t.Fatal(err)
	}
	f181Chunk(&out, "IDAT", idat.Bytes())
	f181Chunk(&out, "IEND", nil)
	return out.Bytes()
}

// f181InflatedBytes streams the PNG's IDAT through zlib and returns how many bytes
// it decompresses to, WITHOUT ever materialising the pixel buffer. A full decode
// of the 30000x30000 bomb would need 3.35 GiB; this needs one 64 KiB window.
func f181InflatedBytes(t *testing.T, png []byte) int64 {
	t.Helper()
	if !bytes.HasPrefix(png, []byte("\x89PNG\r\n\x1a\n")) {
		t.Fatal("not a PNG")
	}
	var total int64
	for off := 8; off+8 <= len(png); {
		n := int(binary.BigEndian.Uint32(png[off : off+4]))
		typ := string(png[off+4 : off+8])
		if off+8+n > len(png) {
			t.Fatalf("truncated chunk %q", typ)
		}
		if typ == "IDAT" {
			zr, err := zlib.NewReader(bytes.NewReader(png[off+8 : off+8+n]))
			if err != nil {
				t.Fatalf("IDAT is not a valid zlib stream: %v", err)
			}
			c, err := io.Copy(io.Discard, zr)
			if err != nil {
				t.Fatalf("inflate failed: %v", err)
			}
			zr.Close()
			total += c
		}
		off += 8 + n + 4 // length + type + data + crc
	}
	return total
}

// f181Write writes the fixture into a temp dir and returns (dir, name).
func f181Write(t *testing.T, name string, data []byte) (string, string) {
	t.Helper()
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, name), data, 0o644); err != nil {
		t.Fatal(err)
	}
	return dir, name
}

// f181Read runs the real Read tool (no t.Fatalf inside, so callers can assert).
func f181Read(t *testing.T, dir, name string) (Result, error) {
	t.Helper()
	raw, _ := json.Marshal(map[string]any{"file_path": name})
	return NewRead().Call(context.Background(), raw, &ToolContext{WorkingDir: dir})
}

// TestF181BombIsGenuinelyLegalAndDecodable is the RED half, stated as facts about
// the fixture itself: if any of these failed, the file would be a corrupt image
// that some OTHER check already refuses, and the bomb claim would be bogus.
func TestF181BombIsGenuinelyLegalAndDecodable(t *testing.T) {
	const w, h = 30000, 30000
	bomb := f181FlatPNG(t, w, h)

	// 1. Small on disk — under the 5 MiB byte gate, i.e. the existing cap cannot help.
	if len(bomb) >= llm.MaxImageBytes {
		t.Fatalf("fixture is %d bytes, must be under %d to model the bug", len(bomb), llm.MaxImageBytes)
	}
	// 2. The header probe the fix uses sees the real geometry.
	cfg, format, err := image.DecodeConfig(bytes.NewReader(bomb))
	if err != nil {
		t.Fatalf("DecodeConfig on the bomb: %v", err)
	}
	if cfg.Width != w || cfg.Height != h || format != "png" {
		t.Fatalf("DecodeConfig = %dx%d %s, want %dx%d png", cfg.Width, cfg.Height, format, w, h)
	}
	// 3. It passes BOTH pre-existing gates — this is precisely why R138 found it.
	if len(bomb) > llm.MaxImageBytes {
		t.Fatal("byte gate would have caught it; fixture does not model the bug")
	}
	if reason := imageIntegrityError(llm.ImagePNG, bomb); reason != "" {
		t.Fatalf("framing gate rejects the bomb (%s); fixture is not a legal image", reason)
	}
	// 4. The pixels really are there: streaming inflate yields exactly h*(1+w).
	if got, want := f181InflatedBytes(t, bomb), int64(h)*(int64(w)+1); got != want {
		t.Fatalf("IDAT inflates to %d bytes, want %d — the bomb would not decode", got, want)
	}
	decodedMiB := int64(w) * int64(h) * bytesPerPixel / (1 << 20)
	t.Logf("RED   bomb: %d B on disk (%.2f MiB) -> %dx%d = %d px -> %d MiB decoded; "+
		"passes the %d-byte gate and the framing gate",
		len(bomb), float64(len(bomb))/(1<<20), w, h, w*h, decodedMiB, llm.MaxImageBytes)
}

// TestF181DimensionBombIsRefused is the GREEN half: the same fixture through the
// real Read tool must be refused, with no image block, and without decoding it.
func TestF181DimensionBombIsRefused(t *testing.T) {
	bomb := f181FlatPNG(t, 30000, 30000)
	dir, name := f181Write(t, "bomb30000.png", bomb)

	var res Result
	var before, after runtime.MemStats
	runtime.GC()
	runtime.ReadMemStats(&before)
	res, err := f181Read(t, dir, name)
	runtime.ReadMemStats(&after)
	if err != nil {
		t.Fatalf("Read returned a transport error: %v", err)
	}
	allocMiB := float64(after.TotalAlloc-before.TotalAlloc) / (1 << 20)

	if img, ok := imageBlockOf(res); ok {
		t.Fatalf("dimension bomb was handed to the provider as a %s block (%d base64 bytes)",
			img.MediaType, len(img.Data))
	}
	if !res.IsError {
		t.Fatalf("refusal must be an error result, got %q", res.Flatten())
	}
	text := res.Flatten()
	for _, want := range []string{name, "30000x30000", "16384", "decoded"} {
		if !strings.Contains(text, want) {
			t.Errorf("refusal must mention %q: %q", want, text)
		}
	}
	// The probe must stay header-only. A full decode of this file allocates 3.35 GiB,
	// so even a 64 MiB budget proves nothing decoded the pixels.
	if allocMiB > 64 {
		t.Errorf("Read allocated %.1f MiB on the bomb — the geometry probe must not decode "+
			"(a full decode would be ~%d MiB)", allocMiB, 30000*30000*4/(1<<20))
	}
	t.Logf("GREEN bomb refused, TotalAlloc=%.1f MiB; %s", allocMiB, text)
}

// TestF181PixelsGateCatchesTheSquareBomb pins the PIXEL branch specifically: 12000
// is under the 16384 per-side limit, so only the pixel total can refuse this one.
// Without it, a 72-megapixel square would be the untested half of the rule.
func TestF181PixelsGateCatchesTheSquareBomb(t *testing.T) {
	bomb := f181FlatPNG(t, 12000, 6000)
	if reason := imageIntegrityError(llm.ImagePNG, bomb); reason != "" {
		t.Fatalf("fixture must pass the framing gate: %s", reason)
	}
	dir, name := f181Write(t, "square_bomb.png", bomb)
	res, _ := f181Read(t, dir, name)
	if _, ok := imageBlockOf(res); ok {
		t.Fatal("72-megapixel square bomb was accepted")
	}
	text := res.Flatten()
	if !res.IsError || !strings.Contains(text, "72000000 pixels") || !strings.Contains(text, "64000000 pixel") {
		t.Fatalf("pixel-total refusal must state both the count and the limit: %q", text)
	}
	t.Logf("GREEN square bomb (12000x6000 = 72 MP, side under limit) refused by the pixel gate")
}

// TestF181StripBombIsRefused pins the per-side branch: a 1x100000 strip is only
// 0.1 megapixels, so the pixel total waves it through; only MaxImageDim stops it.
func TestF181StripBombIsRefused(t *testing.T) {
	strip := f181FlatPNG(t, 1, 100000)
	dir, name := f181Write(t, "strip.png", strip)
	res, _ := f181Read(t, dir, name)
	if _, ok := imageBlockOf(res); ok {
		t.Fatal("1x100000 strip bomb was accepted")
	}
	if text := res.Flatten(); !res.IsError || !strings.Contains(text, "1x100000") || !strings.Contains(text, "16384") {
		t.Fatalf("strip refusal must state the geometry and the side limit: %q", text)
	}
	t.Logf("GREEN strip bomb (1x100000 = 0.1 MP) refused by the per-side limit")
}

// TestF181GeometryBoundaries pins both thresholds at exactly ±1, so neither can be
// loosened or tightened by accident: 16384 accepts / 16385 refuses per side, and
// 64,000,000 accepts / 64,000,001 refuses in total.
func TestF181GeometryBoundaries(t *testing.T) {
	cases := []struct {
		w, h int
		ok   bool
		why  string
	}{
		{16384, 3906, true, "side exactly at MaxImageDim (63,995,904 px)"},
		{16385, 3906, false, "side at MaxImageDim+1"},
		{8000, 8000, true, "pixels exactly at MaxImagePixels"},
		{8000, 8001, false, "pixels at MaxImagePixels+1"},
	}
	for _, c := range cases {
		data := f181FlatPNG(t, c.w, c.h)
		reason := ImageGeometryError(data)
		if c.ok && reason != "" {
			t.Errorf("%dx%d must pass (%s), refused: %s", c.w, c.h, c.why, reason)
		}
		if !c.ok && reason == "" {
			t.Errorf("%dx%d must be refused (%s)", c.w, c.h, c.why)
		}
		t.Logf("EDGE  %5dx%-5d (%9d px) ok=%-5v %s", c.w, c.h, c.w*c.h, reason == "", c.why)
	}
}

// TestF181NormalScreenshotsStillPass is the anti-false-positive arm: the geometries
// people actually send must keep working end to end (real Read tool, real image
// block on the result), not merely pass the arithmetic.
func TestF181NormalScreenshotsStillPass(t *testing.T) {
	for _, c := range []struct{ w, h int }{
		{1920, 1080}, // 1080p screenshot
		{3840, 2160}, // 4K screenshot
		{4096, 4096}, // square render
		{2000, 1500}, // R83 corpus photo geometry
	} {
		data := f181FlatPNG(t, c.w, c.h)
		dir, name := f181Write(t, fmt.Sprintf("shot_%dx%d.png", c.w, c.h), data)
		res, err := f181Read(t, dir, name)
		if err != nil {
			t.Fatalf("%dx%d: %v", c.w, c.h, err)
		}
		if _, ok := imageBlockOf(res); !ok {
			t.Fatalf("%dx%d screenshot must still be returned as an image: %q", c.w, c.h, res.Flatten())
		}
		if res.IsError {
			t.Errorf("%dx%d: unexpected error result %q", c.w, c.h, res.Flatten())
		}
	}
	t.Log("GREEN 1920x1080 / 3840x2160 / 4096x4096 / 2000x1500 all still accepted")
}

// TestF181CorruptHeaderStillReportsTheFramingError guards the ordering: a file
// whose header cannot be parsed must keep failing through imageIntegrityError with
// its existing wording, not be re-labelled as a geometry problem.
func TestF181CorruptHeaderStillReportsTheFramingError(t *testing.T) {
	// A PNG stripped of its IEND: DecodeConfig still reads IHDR, but framing fails.
	full := f181FlatPNG(t, 64, 64)
	trunc := full[:len(full)-12]
	dir, name := f181Write(t, "trunc.png", trunc)
	res, _ := f181Read(t, dir, name)
	text := res.Flatten()
	if !res.IsError || !strings.Contains(text, "IEND") {
		t.Fatalf("a truncated PNG must keep reporting the framing problem: %q", text)
	}
	// And a header we cannot parse at all reports no geometry (never a false claim).
	if reason := ImageGeometryError([]byte{0x89, 'P', 'N', 'G', '\r', '\n', 0x1a, '\n'}); reason != "" {
		t.Fatalf("unparseable header must not produce a geometry verdict: %q", reason)
	}
}

// f181VP8X builds a WebP extended-format container declaring a w x h canvas.
func f181VP8X(w, h int) []byte {
	body := make([]byte, 10)
	// body[0..3] flags + reserved: all zero is a legal "no features" canvas.
	put24 := func(dst []byte, v int) {
		dst[0] = byte(v)
		dst[1] = byte(v >> 8)
		dst[2] = byte(v >> 16)
	}
	put24(body[4:7], w-1)
	put24(body[7:10], h-1)
	var chunk bytes.Buffer
	chunk.WriteString("VP8X")
	var sz [4]byte
	binary.LittleEndian.PutUint32(sz[:], uint32(len(body)))
	chunk.Write(sz[:])
	chunk.Write(body)

	var out bytes.Buffer
	out.WriteString("RIFF")
	binary.LittleEndian.PutUint32(sz[:], uint32(4+chunk.Len()))
	out.Write(sz[:])
	out.WriteString("WEBP")
	out.Write(chunk.Bytes())
	return out.Bytes()
}

// f181VP8L builds a WebP lossless container declaring a w x h canvas.
func f181VP8L(w, h int) []byte {
	body := []byte{0x2f, 0, 0, 0, 0}
	bits := uint32(w-1) | uint32(h-1)<<14
	binary.LittleEndian.PutUint32(body[1:5], bits)
	var chunk bytes.Buffer
	chunk.WriteString("VP8L")
	var sz [4]byte
	binary.LittleEndian.PutUint32(sz[:], uint32(len(body)))
	chunk.Write(sz[:])
	chunk.Write(body)

	var out bytes.Buffer
	out.WriteString("RIFF")
	binary.LittleEndian.PutUint32(sz[:], uint32(4+chunk.Len()))
	out.Write(sz[:])
	out.WriteString("WEBP")
	out.Write(chunk.Bytes())
	return out.Bytes()
}

// TestF181WebPGeometryIsProbed covers the format with no stdlib decoder: the gate
// must read VP8X/VP8L canvas sizes, refuse a WebP bomb, and still accept a normal
// WebP (a false refusal here would be a capability regression for every WebP).
func TestF181WebPGeometryIsProbed(t *testing.T) {
	if w, h, ok := webpGeometry(f181VP8X(4000, 3000)); !ok || w != 4000 || h != 3000 {
		t.Fatalf("VP8X geometry = %dx%d ok=%v, want 4000x3000", w, h, ok)
	}
	if w, h, ok := webpGeometry(f181VP8L(1920, 1080)); !ok || w != 1920 || h != 1080 {
		t.Fatalf("VP8L geometry = %dx%d ok=%v, want 1920x1080", w, h, ok)
	}
	if reason := ImageGeometryError(f181VP8X(4000, 3000)); reason != "" {
		t.Fatalf("a normal WebP must pass: %s", reason)
	}
	bomb := f181VP8X(30000, 30000)
	if reason := ImageGeometryError(bomb); reason == "" {
		t.Fatal("a 30000x30000 WebP bomb must be refused (WebP is not a hole in the gate)")
	}
	// End to end: the bomb must not reach the model as an image block.
	dir, name := f181Write(t, "bomb.webp", bomb)
	res, _ := f181Read(t, dir, name)
	if _, ok := imageBlockOf(res); ok {
		t.Fatal("WebP dimension bomb was accepted by Read")
	}
	t.Logf("GREEN WebP bomb refused: %s", res.Flatten())
}
