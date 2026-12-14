package mcp

import (
	"bytes"
	"compress/zlib"
	"encoding/base64"
	"encoding/binary"
	"hash/crc32"
	"strings"
	"testing"

	"github.com/Autumn-27/norma/llm"
	"github.com/Autumn-27/norma/tool"
)

// F181 · 红/绿（MCP 侧）：维度炸弹的第二个入口。
//
// Read 工具是 image-to-model 的第一条路，MCP 工具结果是第二条：一个 server 可以
// 直接返回 base64 图片。R138 的炸弹（30000x30000 合法 PNG，0.87 MiB 编码 / 3.35 GiB
// 解码）在 mcp 这条路上同样能过 5 MiB 的字节闸门，因为那条闸门只量【编码后】字节。
// 修法：imageBlocks 在把字节变成 image block 之前调用 tool.ImageGeometryError，
// 与 Read 共用一个阈值、一份文案（阈值在 tool 包里，两边不会漂移）。

// f181MCPChunk appends one PNG chunk.
func f181MCPChunk(w *bytes.Buffer, typ string, data []byte) {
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

// f181MCPFlatPNG builds a genuinely decodable constant-colour PNG of w x h, i.e.
// a real bomb rather than a header stub — the whole defect is that such a file is
// legal AND tiny.
func f181MCPFlatPNG(t *testing.T, w, h int) []byte {
	t.Helper()
	var out bytes.Buffer
	out.WriteString("\x89PNG\r\n\x1a\n")
	var ihdr [13]byte
	binary.BigEndian.PutUint32(ihdr[0:4], uint32(w))
	binary.BigEndian.PutUint32(ihdr[4:8], uint32(h))
	ihdr[8] = 8 // bit depth
	f181MCPChunk(&out, "IHDR", ihdr[:])

	var idat bytes.Buffer
	zw, err := zlib.NewWriterLevel(&idat, zlib.BestCompression)
	if err != nil {
		t.Fatal(err)
	}
	row := make([]byte, 1+w)
	for y := 0; y < h; y++ {
		if _, err := zw.Write(row); err != nil {
			t.Fatal(err)
		}
	}
	if err := zw.Close(); err != nil {
		t.Fatal(err)
	}
	f181MCPChunk(&out, "IDAT", idat.Bytes())
	f181MCPChunk(&out, "IEND", nil)
	return out.Bytes()
}

// TestF181MCPDimensionBombIsRefused is the measured red/green on the MCP path.
func TestF181MCPDimensionBombIsRefused(t *testing.T) {
	bomb := f181MCPFlatPNG(t, 30000, 30000)
	// RED precondition: the file is under the byte cap and really is a PNG, so
	// nothing except the geometry gate can stop it.
	if len(bomb) >= llm.MaxImageBytes {
		t.Fatalf("fixture is %d bytes, must be under the %d byte cap", len(bomb), llm.MaxImageBytes)
	}
	if len(bomb) > (llm.MaxImageBytes/3)*4+1024 {
		t.Fatal("fixture would be caught by the base64-size pre-gate; it does not model the bug")
	}
	t.Logf("RED   MCP bomb: %d B on disk -> 30000x30000 = %d px -> %d MiB decoded",
		len(bomb), 900000000, 900000000*4/(1<<20))

	b64 := base64.StdEncoding.EncodeToString(bomb)
	blocks := imageBlocks(b64, "image/png", "MCP image")

	if len(blocks) != 1 || blocks[0].Type != llm.BlockText {
		t.Fatalf("bomb must produce exactly one text notice, got %d blocks: %+v", len(blocks), blocks)
	}
	for _, b := range blocks {
		if b.Type == llm.BlockImage {
			t.Fatal("MCP dimension bomb was handed to the model as an image block")
		}
	}
	text := blocks[0].Text
	for _, want := range []string{"30000x30000", "16384", "decoded"} {
		if !strings.Contains(text, want) {
			t.Errorf("notice must mention %q: %q", want, text)
		}
	}
	t.Logf("GREEN MCP bomb refused: %s", text)
}

// TestF181MCPNormalImageStillPasses is the anti-false-positive arm on this path:
// a 1920x1080 screenshot must still arrive as caption + image block.
func TestF181MCPNormalImageStillPasses(t *testing.T) {
	for _, c := range []struct{ w, h int }{{1920, 1080}, {3840, 2160}, {4096, 4096}} {
		b64 := base64.StdEncoding.EncodeToString(f181MCPFlatPNG(t, c.w, c.h))
		blocks := imageBlocks(b64, "image/png", "MCP image")
		if len(blocks) != 2 || blocks[1].Type != llm.BlockImage {
			t.Fatalf("%dx%d must still be delivered as caption + image, got %+v", c.w, c.h, blocks)
		}
		if blocks[1].MediaType != llm.ImagePNG {
			t.Errorf("%dx%d media type = %q", c.w, c.h, blocks[1].MediaType)
		}
	}
	t.Log("GREEN MCP 1920x1080 / 3840x2160 / 4096x4096 still delivered as images")
}

// TestF181MCPAndReadShareOneThreshold pins the "one gate, one wording" claim: the
// MCP notice must embed exactly the text tool.ImageGeometryError produces, so the
// two entry points cannot disagree about what "too big" means.
func TestF181MCPAndReadShareOneThreshold(t *testing.T) {
	bomb := f181MCPFlatPNG(t, 30000, 30000)
	reason := tool.ImageGeometryError(bomb)
	if reason == "" {
		t.Fatal("tool.ImageGeometryError accepted the bomb")
	}
	blocks := imageBlocks(base64.StdEncoding.EncodeToString(bomb), "image/png", "MCP image")
	if !strings.Contains(blocks[0].Text, reason) {
		t.Fatalf("MCP notice does not reuse the shared geometry wording:\n reason=%q\nnotice=%q",
			reason, blocks[0].Text)
	}
	// A lying media type must not reroute the probe: the same PNG labelled WebP
	// still fails, because the gate sniffs the container itself.
	blocks = imageBlocks(base64.StdEncoding.EncodeToString(bomb), "image/webp", "MCP image")
	for _, b := range blocks {
		if b.Type == llm.BlockImage {
			t.Fatal("a mislabelled PNG bomb slipped past the geometry gate")
		}
	}
	t.Logf("GREEN shared threshold reused verbatim; mislabelled container still refused")
}
