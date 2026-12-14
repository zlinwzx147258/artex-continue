package tool

import (
	"bytes"
	"image"
	_ "image/gif"
	_ "image/jpeg"
	_ "image/png"
	"testing"
)

// F188 · Read 侧的确认：几何闸门现在自己就能拒绝极值头。
//
// Read 路径本来就有 imageIntegrityError 兜底，所以 R143 的缺口只在 MCP 暴露。但这
// 两条防线「一条挡住、另一条漏」本身就是错的：将来任何新入口只调用
// ImageGeometryError（就像 MCP 当初那样）都会重新打开这个洞。修法做在共享闸门上，
// 所以 Read 侧也必须能独立拒绝——这个测试证明它不依赖前面的框架检查。

// f188PNGHeader declares w x h in a structurally complete PNG (chunk framing
// only; the IDAT is a stub because nothing in this gate decodes pixels).
func f188PNGHeader(t *testing.T, w, h uint32) []byte {
	t.Helper()
	var out bytes.Buffer
	out.WriteString("\x89PNG\r\n\x1a\n")
	ihdr := make([]byte, 13)
	put := func(dst []byte, v uint32) {
		dst[0] = byte(v >> 24)
		dst[1] = byte(v >> 16)
		dst[2] = byte(v >> 8)
		dst[3] = byte(v)
	}
	put(ihdr[0:4], w)
	put(ihdr[4:8], h)
	ihdr[8] = 8 // bit depth
	f181Chunk(&out, "IHDR", ihdr)
	f181Chunk(&out, "IDAT", []byte{0x78, 0x9c, 0x63, 0x00, 0x00, 0x00, 0x01, 0x00, 0x01})
	f181Chunk(&out, "IEND", nil)
	return out.Bytes()
}

// TestF188ReadExtremeHeaderRefusedByGeometryAlone is the red/green on the Read
// side, stated as a fact about the geometry gate rather than about the tool:
// ImageGeometryError must carry the verdict for the extreme header itself.
func TestF188ReadExtremeHeaderRefusedByGeometryAlone(t *testing.T) {
	for _, c := range []struct {
		name string
		w, h uint32
	}{
		{"R143 extreme", 2147483647, 2147483647},
		{"60000 square", 60000, 60000},
		{"20000x5000 rect", 20000, 5000},
		{"16385 wide", 16385, 1},
	} {
		data := f188PNGHeader(t, c.w, c.h)
		// RED precondition: the file is under the byte cap, so no size gate helps.
		if len(data) > 1<<20 {
			t.Fatalf("%s fixture is %d bytes; it must be tiny to model the bug", c.name, len(data))
		}
		if reason := ImageGeometryError(data); reason == "" {
			t.Errorf("%s (%dx%d): the geometry gate must refuse this on its own, not rely on the "+
				"framing check in front of it", c.name, c.w, c.h)
		}
		// End to end through the real Read tool.
		dir, name := f181Write(t, "f188.png", data)
		res, err := callRead(dir, name)
		if err != nil {
			t.Fatalf("%s: %v", c.name, err)
		}
		if img, ok := imageBlockOf(res); ok {
			t.Errorf("%s: reached the provider as an image block (%d b64 bytes)", c.name, len(img.Data))
		}
		if !res.IsError {
			t.Errorf("%s: want an error result, got %q", c.name, res.Flatten())
		}
		t.Logf("GREEN Read refused %-16s %10dx%-10d -> %s", c.name, c.w, c.h, r83OneLine(res.Flatten()))
	}
}

// TestF188ReadNormalImagesStillPass is the anti-false-kill arm on this path. The
// hand-parse must agree with stdlib on every real file, so the corpus geometries
// that must work keep working through the real Read tool.
func TestF188ReadNormalImagesStillPass(t *testing.T) {
	for _, c := range []struct{ w, h int }{
		{1, 1},       // thumbnail
		{64, 64},     // corpus default
		{1920, 1080}, // 1080p screenshot
		{3840, 2160}, // 4K screenshot
		{4096, 4096}, // square render
		{8000, 8000}, // exact pixel-ceiling square (R83 flat8000.png)
		{1, 5000},    // long thin strip
		{16384, 3906},
	} {
		data := f181FlatPNG(t, c.w, c.h)
		if reason := ImageGeometryError(data); reason != "" {
			t.Errorf("%dx%d must pass the geometry gate: %s", c.w, c.h, reason)
		}
		dir, name := f181Write(t, "f188ok.png", data)
		res, err := callRead(dir, name)
		if err != nil {
			t.Fatalf("%dx%d: %v", c.w, c.h, err)
		}
		if _, ok := imageBlockOf(res); !ok {
			t.Fatalf("%dx%d was falsely refused by Read: %q", c.w, c.h, r83OneLine(res.Flatten()))
		}
		t.Logf("PASS  Read still delivers %dx%d as an image", c.w, c.h)
	}
}

// TestF188PNGGeometryAgreesWithStdlib pins the invariant the hand-parse rests on:
// on every PNG stdlib CAN read, pngGeometry returns the same numbers. A divergence
// here is how a "fix" turns into a false refusal.
func TestF188PNGGeometryAgreesWithStdlib(t *testing.T) {
	for _, c := range []struct{ w, h int }{
		{1, 1}, {3, 7}, {64, 64}, {1920, 1080}, {4096, 4096}, {8000, 8000}, {1, 5000},
	} {
		data := f181FlatPNG(t, c.w, c.h)
		cfg, format, err := image.DecodeConfig(bytes.NewReader(data))
		if err != nil || format != "png" {
			t.Fatalf("%dx%d: stdlib cannot read its own fixture (%s, %v)", c.w, c.h, format, err)
		}
		w, h, ok := pngGeometry(data)
		if !ok {
			t.Fatalf("%dx%d: pngGeometry refused a file stdlib reads", c.w, c.h)
		}
		if w != cfg.Width || h != cfg.Height {
			t.Errorf("%dx%d: pngGeometry says %dx%d, stdlib says %dx%d", c.w, c.h, w, h, cfg.Width, cfg.Height)
		}
	}
	t.Log("GREEN pngGeometry agrees with stdlib on every readable PNG")
}