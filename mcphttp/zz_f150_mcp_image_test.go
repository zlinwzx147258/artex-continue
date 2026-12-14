package mcphttp

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/Autumn-27/norma/llm"
	actool "github.com/Autumn-27/norma/tool"
)

// F150 — the R100 defect: an MCP image content block was silently discarded.
//
// The wrapper decoded only {type,text}, so a tool answering with an image block
// produced NO image block, and an image-only tool produced a completely empty
// result: the model saw a tool that had apparently done nothing, with no error
// to explain it. These are the green probes for the fix. The fix itself lives in
// the shared decoder (third_party/norma/mcp/content.go) so the stdio client
// cannot drift from this one; the stdio side is proved in that package.
//
// The server is a real MCP Streamable-HTTP server over httptest: initialize /
// tools/list / tools/call is the actual protocol exchange, and each tools/call
// result is the MCP spec's wire shape for the content type being tested.

// f150PNG is a 1x1 PNG. Its decoded size is 70 bytes, so a caption that reports
// 70 bytes proves the base64 was decoded rather than passed through as a string.
const f150PNG = "iVBORw0KGgoAAAANSUhEUgAAAAEAAAABCAYAAAAfFcSJAAAADUlEQVR42mNkYPhfDwAChwGA60e6kgAAAABJRU5ErkJggg=="

// f150Server answers tools/call with the supplied raw result JSON.
func f150Server(t *testing.T, callResult string) *httptest.Server {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req rpcRequest
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		var result string
		switch req.Method {
		case "initialize":
			result = `{"protocolVersion":"2025-06-18","capabilities":{},"serverInfo":{"name":"f150","version":"1"}}`
		case "tools/list":
			result = `{"tools":[{"name":"shot","description":"f150","inputSchema":{"type":"object"}}]}`
		case "tools/call":
			result = callResult
		default:
			result = `{}`
		}
		payload, _ := json.Marshal(rpcResponse{JSONRPC: "2.0", ID: req.ID, Result: json.RawMessage(result)})
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write(payload)
	}))
	t.Cleanup(srv.Close)
	return srv
}

// f150Call runs the server's single tool and returns the tool result.
func f150Call(t *testing.T, srv *httptest.Server) actool.Result {
	t.Helper()
	ctx := context.Background()
	c, err := New(ctx, "f150", srv.URL, nil, false)
	if err != nil {
		t.Fatalf("connect: %v", err)
	}
	tools, err := c.Tools(ctx)
	if err != nil {
		t.Fatalf("tools: %v", err)
	}
	if len(tools) != 1 {
		t.Fatalf("want 1 MCP tool, got %d", len(tools))
	}
	res, err := tools[0].Call(ctx, json.RawMessage(`{}`), nil)
	if err != nil {
		t.Fatalf("execute: %v", err)
	}
	return res
}

// f150FindImage returns the first image block anywhere in the result, including
// nested inside a tool_result.
func f150FindImage(blocks []llm.ContentBlock) (llm.ContentBlock, bool) {
	for _, b := range blocks {
		switch b.Type {
		case llm.BlockImage:
			return b, true
		case llm.BlockToolResult:
			if img, ok := f150FindImage(b.Content); ok {
				return img, true
			}
		}
	}
	return llm.ContentBlock{}, false
}

// TestF150MCPImageReachesTheModelAsPixels — the image must arrive as an llm image
// block carrying the ORIGINAL bytes, not as prose about an image. The payload is
// base64-decoded and compared to the fixture, so a placeholder that merely
// mentions a picture cannot pass.
func TestF150MCPImageReachesTheModelAsPixels(t *testing.T) {
	srv := f150Server(t, `{"content":[{"type":"image","data":"`+f150PNG+`","mimeType":"image/png"},`+
		`{"type":"text","text":"here is the screenshot"}],"isError":false}`)

	res := f150Call(t, srv)

	img, ok := f150FindImage(res.Content)
	if !ok {
		t.Fatalf("no image block survived an image-returning MCP tool: %+v", res.Content)
	}
	if img.MediaType != llm.ImagePNG {
		t.Fatalf("image media type=%q, want %q", img.MediaType, llm.ImagePNG)
	}
	got, err := base64.StdEncoding.DecodeString(img.Data)
	if err != nil {
		t.Fatalf("image payload is not base64: %v", err)
	}
	want, err := base64.StdEncoding.DecodeString(f150PNG)
	if err != nil {
		t.Fatal(err)
	}
	if string(got) != string(want) {
		t.Fatalf("image bytes changed in transit: got %d bytes, want %d", len(got), len(want))
	}
	if !strings.Contains(res.Flatten(), "here is the screenshot") {
		t.Fatalf("the text block was lost when an image was added: %q", res.Flatten())
	}
	t.Logf("F150: image reached the model as %s, %d bytes (byte-identical), text block intact",
		img.MediaType, len(got))
}

// TestF150MCPImageOnlyResultIsNotEmpty — the exact worst case R100 measured:
// before the fix this flattened to "" and the model could not tell that the tool
// had done anything at all.
func TestF150MCPImageOnlyResultIsNotEmpty(t *testing.T) {
	srv := f150Server(t, `{"content":[{"type":"image","data":"`+f150PNG+`","mimeType":"image/png"}],"isError":false}`)

	res := f150Call(t, srv)

	if _, ok := f150FindImage(res.Content); !ok {
		t.Fatalf("image-only MCP result carried no image block: %+v", res.Content)
	}
	flat := res.Flatten()
	if strings.TrimSpace(flat) == "" {
		t.Fatal("image-only MCP result is still empty — the model sees a tool that did nothing")
	}
	if res.IsError {
		t.Fatalf("the conversion must not turn a successful call into an error: %q", flat)
	}
	t.Logf("F150: image-only result now carries pixels + caption %q", flat)
}

// TestF150MCPResourceBlocksAreNotDropped — the MCP spec's fourth content type.
// R100 noted the wrapper only understood {type,text}; a resource (either flavour)
// had the same silent fate as an image.
func TestF150MCPResourceBlocksAreNotDropped(t *testing.T) {
	t.Run("text resource", func(t *testing.T) {
		srv := f150Server(t, `{"content":[{"type":"resource","resource":`+
			`{"uri":"file:///notes.txt","mimeType":"text/plain","text":"RESOURCE_TEXT_SENTINEL"}}],"isError":false}`)
		res := f150Call(t, srv)
		if !strings.Contains(res.Flatten(), "RESOURCE_TEXT_SENTINEL") {
			t.Fatalf("a text resource was dropped: %q", res.Flatten())
		}
	})

	t.Run("blob resource", func(t *testing.T) {
		srv := f150Server(t, `{"content":[{"type":"resource","resource":`+
			`{"uri":"file:///shot.png","mimeType":"image/png","blob":"`+f150PNG+`"}}],"isError":false}`)
		res := f150Call(t, srv)

		img, ok := f150FindImage(res.Content)
		if !ok {
			t.Fatalf("an image blob resource produced no image block: %+v", res.Content)
		}
		got, err := base64.StdEncoding.DecodeString(img.Data)
		if err != nil {
			t.Fatal(err)
		}
		if len(got) != 70 {
			t.Fatalf("blob resource decoded to %d bytes, want 70", len(got))
		}
		if !strings.Contains(res.Flatten(), "file:///shot.png") {
			t.Logf("F150: blob caption does not name the URI: %q", res.Flatten())
		}
		t.Logf("F150: blob resource became an %s image block (%d bytes)", img.MediaType, len(got))
	})
}

// TestF150MCPUnsupportedContentIsDisclosedNotDropped — audio (and anything else
// ARTEX cannot render) must not vanish. A notice keeps the "silently empty
// result" defect from reappearing through a different content type.
func TestF150MCPUnsupportedContentIsDisclosedNotDropped(t *testing.T) {
	srv := f150Server(t, `{"content":[{"type":"audio","data":"`+f150PNG+`","mimeType":"audio/wav"}],"isError":false}`)

	res := f150Call(t, srv)

	flat := res.Flatten()
	if strings.TrimSpace(flat) == "" {
		t.Fatal("an audio-only MCP result is empty; the drop is silent again")
	}
	if !strings.Contains(flat, "audio/wav") {
		t.Fatalf("the notice does not say what was returned: %q", flat)
	}
	// The audio bytes must NOT be smuggled in as text: base64 billed as text is
	// the opposite failure (it would blow the context budget).
	if strings.Contains(flat, f150PNG) {
		t.Fatal("audio base64 leaked into the text result")
	}
	t.Logf("F150: audio content is disclosed, not dropped: %q", flat)
}

// TestF150MCPImageFailureModesAreLoud — a malformed or oversized image must
// produce a readable notice, because the alternative (an empty result) is
// exactly the defect under repair.
func TestF150MCPImageFailureModesAreLoud(t *testing.T) {
	t.Run("malformed base64", func(t *testing.T) {
		srv := f150Server(t, `{"content":[{"type":"image","data":"!!!not base64!!!","mimeType":"image/png"}],"isError":false}`)
		res := f150Call(t, srv)
		if _, ok := f150FindImage(res.Content); ok {
			t.Fatal("malformed base64 must not yield an image block")
		}
		if !strings.Contains(res.Flatten(), "malformed") {
			t.Fatalf("no diagnostic for malformed image data: %q", res.Flatten())
		}
	})

	t.Run("not an image", func(t *testing.T) {
		junk := base64.StdEncoding.EncodeToString([]byte("this is plain text, not a picture at all"))
		srv := f150Server(t, `{"content":[{"type":"image","data":"`+junk+`"}],"isError":false}`)
		res := f150Call(t, srv)
		if _, ok := f150FindImage(res.Content); ok {
			t.Fatal("non-image bytes must not be presented to the model as an image")
		}
		if strings.TrimSpace(res.Flatten()) == "" {
			t.Fatal("non-image payload produced an empty result")
		}
		t.Logf("F150: non-image payload reported instead of silently dropped: %q", res.Flatten())
	})

	t.Run("declared mime type is not trusted over the bytes", func(t *testing.T) {
		// A server that labels a PNG as image/tiff would otherwise hand the
		// adapters a media type they cannot serialize.
		srv := f150Server(t, `{"content":[{"type":"image","data":"`+f150PNG+`","mimeType":"image/tiff"}],"isError":false}`)
		res := f150Call(t, srv)
		img, ok := f150FindImage(res.Content)
		if !ok {
			t.Fatalf("a mislabelled image was dropped entirely: %q", res.Flatten())
		}
		if img.MediaType != llm.ImagePNG {
			t.Fatalf("media type=%q, want the sniffed %q", img.MediaType, llm.ImagePNG)
		}
	})
}

// TestF150MCPTextOnlyResultIsUnchanged — the fix must not alter the text path.
func TestF150MCPTextOnlyResultIsUnchanged(t *testing.T) {
	srv := f150Server(t, `{"content":[{"type":"text","text":"alpha"},{"type":"text","text":"beta"}],"isError":false}`)

	res := f150Call(t, srv)

	if got := res.Flatten(); got != "alphabeta" {
		t.Fatalf("text-only result changed: %q, want %q", got, "alphabeta")
	}
	if len(res.Content) != 1 || res.Content[0].Type != llm.BlockText {
		t.Fatalf("text-only result changed shape: %+v", res.Content)
	}
	if res.IsError {
		t.Fatal("text-only result marked as an error")
	}
}
