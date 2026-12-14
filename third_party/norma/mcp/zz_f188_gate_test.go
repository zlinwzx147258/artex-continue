package mcp

import (
	"bytes"
	"encoding/base64"
	"encoding/binary"
	"strings"
	"testing"

	"github.com/Autumn-27/norma/llm"
	"github.com/Autumn-27/norma/tool"
)

// F188 · R143 的缺口：几何闸门在「header 读不出」时放行。
//
// Read 路径有两道防线——imageIntegrityError（完整性/框架）在前，ImageGeometryError
// （几何）在后。MCP 路径只调了第二道。于是任何让 imageGeometry 返回 ok=false 的
// 文件，在 MCP 这条路上就等于「没有闸门」。
//
// 两个实测触发点：
//   1. 极值头 PNG 2147483647x2147483647 —— PNG 的 IHDR 是 32 位宽高，stdlib
//      DecodeConfig 直接报 "dimension overflow"，ok=false；
//   2. IHDR CRC 坏掉但声明的宽高极大 —— DecodeConfig 报 "invalid checksum"，ok=false。
//
// 两者的危害都不是内存放大（文件只有几十字节），而是「声明了不可能解码的尺寸却当成
// 正常图片发给 provider」。修复后两条路径都必须拒绝。

// f188PNGExtremeHeader builds a PNG whose IHDR is structurally valid but declares
// w x h. Writes the chunk with a correct CRC so that the only thing wrong with the
// file is the declared geometry (that is R143's fixture).
func f188PNGExtremeHeader(t *testing.T, w, h uint32) []byte {
	t.Helper()
	// f181MCPFlatPNG refuses absurd dimensions, so assemble the header by hand
	// and reuse its chunk writer.
	var out []byte
	out = append(out, []byte("\x89PNG\r\n\x1a\n")...)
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
	ihdr[9] = 0 // grayscale
	var buf bytes.Buffer
	f181MCPChunk(&buf, "IHDR", ihdr)
	f181MCPChunk(&buf, "IDAT", []byte{0x78, 0x9c, 0x63, 0x00, 0x00, 0x00, 0x01, 0x00, 0x01})
	f181MCPChunk(&buf, "IEND", nil)
	return append(out, buf.Bytes()...)
}

// TestF188MCPExtremeHeaderIsRefused is the RED/green for R143's exact fixture.
func TestF188MCPExtremeHeaderIsRefused(t *testing.T) {
	data := f188PNGExtremeHeader(t, 2147483647, 2147483647)
	// Preconditions: under the byte caps, so ONLY a header/geometry gate can stop it.
	if len(data) >= llm.MaxImageBytes {
		t.Fatalf("fixture %d bytes is over the byte cap; it would not model the bug", len(data))
	}
	if len(data) > (llm.MaxImageBytes/3)*4+1024 {
		t.Fatal("fixture would be caught by the base64-size pre-gate; it does not model the bug")
	}
	t.Logf("RED   MCP fixture: %d B declaring 2147483647x2147483647 (%.1f YiB decoded)",
		len(data), float64(2147483647)*2147483647*4/(1<<40)/(1<<10))

	blocks := imageBlocks(base64.StdEncoding.EncodeToString(data), "image/png", "MCP image")
	for _, b := range blocks {
		if b.Type == llm.BlockImage {
			t.Fatalf("F188 RED/GAP: an image whose declared geometry is unreadable was handed to the "+
				"model as an image block (%d B payload); blocks=%d", len(data), len(blocks))
		}
	}
	if len(blocks) != 1 || blocks[0].Type != llm.BlockText {
		t.Fatalf("want exactly one text notice, got %d blocks: %+v", len(blocks), blocks)
	}
	if !strings.Contains(blocks[0].Text, "not shown") {
		t.Errorf("notice should say the image is not shown: %q", blocks[0].Text)
	}
	t.Logf("GREEN MCP refused the extreme header: %s", blocks[0].Text)
}

// TestF188MCPCorruptHeaderIsRefused covers the second trigger: a header the stdlib
// cannot parse at all (bad IHDR CRC) but which declares a huge canvas.
func TestF188MCPCorruptHeaderIsRefused(t *testing.T) {
	data := f188PNGExtremeHeader(t, 60000, 60000)
	// Corrupt the IHDR CRC: the file still *claims* 60000x60000.
	i := strings.Index(string(data), "IHDR")
	if i < 0 {
		t.Fatal("fixture has no IHDR")
	}
	data[i+17] ^= 0xFF
	blocks := imageBlocks(base64.StdEncoding.EncodeToString(data), "image/png", "MCP image")
	for _, b := range blocks {
		if b.Type == llm.BlockImage {
			t.Fatalf("a PNG whose header cannot be parsed was handed to the model as an image block")
		}
	}
	t.Logf("GREEN MCP refused the unparseable header: %s", blocks[0].Text)
}

// TestF188RealImagesStillPass is the anti-false-kill arm (围堵误杀). WebP is the
// sensitive one: there is no stdlib WebP decoder, so a DecodeConfig-based
// "integrity" check would reject every perfectly good WebP. HEIC/AVIF are not
// accepted media types at all, so they must not be misread as "corrupt images".
func TestF188RealImagesStillPass(t *testing.T) {
	// A real, well-formed 1x1 WebP (VP8L), from the R83 corpus.
	const realWebP = "UklGRoQAAABXRUJQVlA4IHgAAADQAQCdASoBAAEAAUAmJQBOgCHwAP7/1wH//4Q//9kD//+yA//+yA//+wAA"
	raw, err := base64.StdEncoding.DecodeString(realWebP)
	if err != nil {
		t.Fatalf("fixture: %v", err)
	}
	cases := []struct {
		name string
		data []byte
		mt   llm.ImageMediaType
	}{
		{"real WebP 1x1", raw, llm.ImageWebP},
		{"real WebP VP8X 64x48", f188VP8X(64, 48), llm.ImageWebP},
		{"real PNG 64x64", f181MCPFlatPNG(t, 64, 64), llm.ImagePNG},
		{"real PNG 1920x1080", f181MCPFlatPNG(t, 1920, 1080), llm.ImagePNG},
		{"real PNG 4096x4096", f181MCPFlatPNG(t, 4096, 4096), llm.ImagePNG},
	}
	for _, c := range cases {
		blocks := imageBlocks(base64.StdEncoding.EncodeToString(c.data), string(c.mt), "MCP image")
		if len(blocks) != 2 || blocks[1].Type != llm.BlockImage {
			t.Fatalf("%s was falsely refused (误杀): %q", c.name, blocks[0].Text)
		}
		if blocks[1].MediaType != c.mt {
			t.Errorf("%s: media type = %q, want %q", c.name, blocks[1].MediaType, c.mt)
		}
		t.Logf("PASS  %-22s -> %d B image block", c.name, len(c.data))
	}

	// A real small JPEG and GIF must keep working too.
	for _, c := range []struct {
		name string
		raw  []byte
		mt   llm.ImageMediaType
	}{
		{"real GIF 1x1", []byte("GIF89a\x01\x00\x01\x00\x80\x00\x00\x00\x00\x00\xff\xff\xff" +
			"!\xf9\x04\x01\x00\x00\x00\x00,\x00\x00\x00\x00\x01\x00\x01\x00\x00\x02\x02D\x01\x00;"), llm.ImageGIF},
	} {
		blocks := imageBlocks(base64.StdEncoding.EncodeToString(c.raw), string(c.mt), "MCP image")
		if len(blocks) != 2 || blocks[1].Type != llm.BlockImage {
			t.Fatalf("%s was falsely refused: %q", c.name, blocks[0].Text)
		}
	}

	// HEIC/AVIF are not accepted media types: they must produce the "not an image
	// format" notice, never a "corrupt image" refusal.
	for _, c := range []struct{ name string; data []byte }{
		{"AVIF", []byte("\x00\x00\x00\x20ftypavif\x00\x00\x00\x00avifmif1miaf\x00\x00\x00\x00")},
		{"HEIC", []byte("\x00\x00\x00\x18ftypheic\x00\x00\x00\x00heicmif1\x00\x00\x00\x00")},
	} {
		blocks := imageBlocks(base64.StdEncoding.EncodeToString(c.data), "image/heic", "MCP image")
		if len(blocks) != 1 || blocks[0].Type != llm.BlockText {
			t.Fatalf("%s: want one text notice, got %+v", c.name, blocks)
		}
		if strings.Contains(blocks[0].Text, "corrupt") || strings.Contains(blocks[0].Text, "truncated") {
			t.Errorf("%s must not be misdiagnosed as a damaged image: %q", c.name, blocks[0].Text)
		}
		t.Logf("PASS  %-22s -> %s", c.name, blocks[0].Text)
	}
}

// TestF188WebPBombStillRefused keeps the R143 result: a WebP bomb must stay out.
func TestF188WebPBombStillRefused(t *testing.T) {
	bomb := f188VP8X(16384, 16384)
	if reason := tool.ImageGeometryError(bomb); reason == "" {
		t.Fatal("a 16384x16384 WebP (268 MP) must be refused")
	}
	blocks := imageBlocks(base64.StdEncoding.EncodeToString(bomb), "image/webp", "MCP image")
	for _, b := range blocks {
		if b.Type == llm.BlockImage {
			t.Fatal("WebP bomb reached the model as an image block")
		}
	}
	t.Logf("GREEN WebP bomb refused: %s", blocks[0].Text)
}
// f188VP8X builds a WebP extended-format container declaring a w x h canvas
// (the same layout F181 probes: 24-bit LE width-1 / height-1 at payload offset 4).
func f188VP8X(w, h int) []byte {
	body := make([]byte, 10)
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
	payload := chunk.Bytes()
	var out bytes.Buffer
	out.WriteString("RIFF")
	var rs [4]byte
	binary.LittleEndian.PutUint32(rs[:], uint32(4+len(payload)))
	out.Write(rs[:])
	out.WriteString("WEBP")
	out.Write(payload)
	return out.Bytes()
}
