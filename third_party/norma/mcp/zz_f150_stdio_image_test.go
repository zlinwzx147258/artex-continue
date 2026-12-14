package mcp

import (
	"bufio"
	"context"
	"encoding/base64"
	"encoding/json"
	"io"
	"strings"
	"testing"

	"github.com/Autumn-27/norma/llm"
	"github.com/Autumn-27/norma/tool"
)

// F150 — the same silent-drop defect existed in the stdio client, which decoded
// only {type,text} as well. R100 reported the HTTP path; fixing one and leaving
// the other would have left stdio MCP servers (the common case) unable to return
// an image. Both now share DecodeContent, and this proves the stdio side over
// real pipes with a real JSON-RPC exchange.

// f150PNG is a 1x1 PNG (70 bytes decoded).
const f150PNG = "iVBORw0KGgoAAAANSUhEUgAAAAEAAAABCAYAAAAfFcSJAAAADUlEQVR42mNkYPhfDwAChwGA60e6kgAAAABJRU5ErkJggg=="

// f150StdioServer speaks just enough MCP JSON-RPC to answer initialize,
// tools/list and tools/call, returning callContent for the tool call.
func f150StdioServer(in io.Reader, out io.Writer, callContent string) {
	sc := bufio.NewScanner(in)
	sc.Buffer(make([]byte, 0, 64*1024), 4<<20)
	enc := json.NewEncoder(out)
	for sc.Scan() {
		var req map[string]any
		if json.Unmarshal(sc.Bytes(), &req) != nil {
			continue
		}
		id, hasID := req["id"]
		method, _ := req["method"].(string)
		if !hasID {
			continue // notification
		}
		var result any
		switch method {
		case "initialize":
			result = map[string]any{"protocolVersion": "2024-11-05"}
		case "tools/list":
			result = map[string]any{"tools": []any{map[string]any{
				"name": "shot", "description": "f150", "inputSchema": map[string]any{"type": "object"},
			}}}
		case "tools/call":
			result = json.RawMessage(callContent)
		}
		_ = enc.Encode(map[string]any{"jsonrpc": "2.0", "id": id, "result": result})
	}
}

// f150StdioCall runs one tool over pipes and returns its result.
func f150StdioCall(t *testing.T, callContent string) tool.Result {
	t.Helper()
	cReader, sWriter := io.Pipe() // server -> client
	sReader, cWriter := io.Pipe() // client -> server
	go f150StdioServer(sReader, sWriter, callContent)

	client, err := newClientWithConn(context.Background(), "srv", cReader, cWriter, nil)
	if err != nil {
		t.Fatalf("init: %v", err)
	}
	tools, err := client.Tools(context.Background())
	if err != nil {
		t.Fatalf("tools: %v", err)
	}
	if len(tools) != 1 {
		t.Fatalf("want 1 tool, got %d", len(tools))
	}
	res, err := tools[0].Call(context.Background(), []byte(`{}`), nil)
	if err != nil {
		t.Fatalf("call: %v", err)
	}
	return res
}

// TestF150StdioMCPImageReachesTheModelAsPixels — the stdio transport must deliver
// an MCP image as pixels exactly as the HTTP one does.
func TestF150StdioMCPImageReachesTheModelAsPixels(t *testing.T) {
	res := f150StdioCall(t, `{"content":[{"type":"image","data":"`+f150PNG+`","mimeType":"image/png"},`+
		`{"type":"text","text":"screenshot attached"}],"isError":false}`)

	var img *llm.ContentBlock
	for i := range res.Content {
		if res.Content[i].Type == llm.BlockImage {
			img = &res.Content[i]
		}
	}
	if img == nil {
		t.Fatalf("stdio MCP image was dropped: %+v", res.Content)
	}
	got, err := base64.StdEncoding.DecodeString(img.Data)
	if err != nil {
		t.Fatalf("payload is not base64: %v", err)
	}
	if len(got) != 70 {
		t.Fatalf("image decoded to %d bytes, want 70", len(got))
	}
	if !strings.Contains(res.Flatten(), "screenshot attached") {
		t.Fatalf("text block lost: %q", res.Flatten())
	}
}

// TestF150StdioMCPImageOnlyResultIsNotEmpty — the stdio twin of the worst case.
func TestF150StdioMCPImageOnlyResultIsNotEmpty(t *testing.T) {
	res := f150StdioCall(t, `{"content":[{"type":"image","data":"`+f150PNG+`","mimeType":"image/png"}],"isError":false}`)

	if len(res.Content) < 2 {
		t.Fatalf("image-only result has %d block(s): %+v", len(res.Content), res.Content)
	}
	if strings.TrimSpace(res.Flatten()) == "" {
		t.Fatal("image-only stdio result is empty — the model sees a no-op tool")
	}
}

// TestF150StdioMCPTextOnlyResultIsUnchanged — the text path must be untouched.
func TestF150StdioMCPTextOnlyResultIsUnchanged(t *testing.T) {
	res := f150StdioCall(t, `{"content":[{"type":"text","text":"plain answer"}],"isError":false}`)

	if got := res.Flatten(); got != "plain answer" {
		t.Fatalf("text result=%q, want %q", got, "plain answer")
	}
	if len(res.Content) != 1 || res.Content[0].Type != llm.BlockText {
		t.Fatalf("text-only result changed shape: %+v", res.Content)
	}
}

// TestF150DecodeContentTextOnlyIsUnchanged — the shared decoder's contract for
// text: same concatenation order, no extra blocks, no reordering.
func TestF150DecodeContentTextOnlyIsUnchanged(t *testing.T) {
	text, extra := DecodeContent([]Content{
		{Type: "text", Text: "alpha"},
		{Type: "text", Text: "beta"},
	})
	if text != "alphabeta" {
		t.Fatalf("text=%q, want %q", text, "alphabeta")
	}
	if len(extra) != 0 {
		t.Fatalf("text-only decode produced %d extra block(s): %+v", len(extra), extra)
	}
}
