package mcphttp

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/Autumn-27/norma/llm"
)

// R100 probe: can an image returned by an MCP tool reach the model?
//
// R65/F134/R83 proved the LOCAL-FILE path (Read -> image block -> adapter). MCP is
// a second, independent producer of image content: the MCP spec's tool result
// content list allows {"type":"image","data":<base64>,"mimeType":...}. The wrapper
// in Client.Tools decodes only {type,text}, so this probe establishes whether an
// image survives the hop or is silently discarded.

// r100MCPServer answers initialize + tools/list + tools/call, where tools/call
// returns an image content block followed by a text block.
func r100MCPServer(t *testing.T) *httptest.Server {
	t.Helper()
	const png = "iVBORw0KGgoAAAANSUhEUgAAAAEAAAABCAYAAAAfFcSJAAAADUlEQVR42mNkYPhfDwAChwGA60e6kgAAAABJRU5ErkJggg=="
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req rpcRequest
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		var result string
		switch req.Method {
		case "initialize":
			result = `{"protocolVersion":"2024-11-05","capabilities":{},"serverInfo":{"name":"r100","version":"1"}}`
		case "tools/list":
			result = `{"tools":[{"name":"shot","description":"returns a picture","inputSchema":{"type":"object"}}]}`
		case "tools/call":
			// The MCP wire shape for an image result.
			result = `{"content":[{"type":"image","data":"` + png + `","mimeType":"image/png"},` +
				`{"type":"text","text":"here is the screenshot"}],"isError":false}`
		default:
			result = `{}`
		}
		payload, _ := json.Marshal(rpcResponse{JSONRPC: "2.0", ID: req.ID, Result: json.RawMessage(result)})
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write(payload)
	}))
	t.Cleanup(srv.Close)
	return srv
}

// TestR100MCPImageContentBlockReachesTheModel — the question R65/F134 left open.
func TestR100MCPImageContentBlockReachesTheModel(t *testing.T) {
	srv := r100MCPServer(t)
	ctx := context.Background()

	c, err := New(ctx, "r100", srv.URL, nil, false)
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

	var images, texts int
	var walk func([]llm.ContentBlock)
	walk = func(bs []llm.ContentBlock) {
		for _, b := range bs {
			switch b.Type {
			case llm.BlockImage:
				images++
			case llm.BlockText:
				texts++
				if strings.Contains(b.Text, "here is the screenshot") {
					t.Logf("R100 MCP: the TEXT block survived: %q", b.Text)
				}
			case llm.BlockToolResult:
				walk(b.Content)
			}
		}
	}
	walk(res.Content)

	flat := res.Flatten()
	t.Logf("R100 MCP: tool result has %d text block(s), %d IMAGE block(s)", texts, images)
	t.Logf("R100 MCP: flattened result = %q", flat)

	// FINDING (reported, not fixed): the wrapper decodes only {type,text}, so an MCP
	// image block is dropped. Logged rather than failed so the shared suite stays
	// green while the report is under review (R100).
	if images == 0 {
		t.Logf("R100 FINDING: MCP image content block produced NO image block — an image-returning "+
			"MCP tool is invisible to the model (got %d image blocks, %d text)", images, texts)
	}
	if strings.Contains(flat, "iVBORw0KGgo") {
		t.Logf("R100 MCP: base64 leaked into the TEXT result (would be charged as text tokens)")
	}
}

// TestR100MCPImageOnlyResultIsSilent proves the worst case: a tool that returns
// ONLY an image yields no model-visible content at all.
func TestR100MCPImageOnlyResultIsSilent(t *testing.T) {
	const png = "iVBORw0KGgoAAAANSUhEUgAAAAEAAAABCAYAAAAfFcSJAAAADUlEQVR42mNkYPhfDwAChwGA60e6kgAAAABJRU5ErkJggg=="
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req rpcRequest
		_ = json.NewDecoder(r.Body).Decode(&req)
		var result string
		switch req.Method {
		case "initialize":
			result = `{"protocolVersion":"2024-11-05","capabilities":{},"serverInfo":{"name":"r100","version":"1"}}`
		case "tools/list":
			result = `{"tools":[{"name":"screenshot","description":"returns only a picture","inputSchema":{"type":"object"}}]}`
		case "tools/call":
			result = `{"content":[{"type":"image","data":"` + png + `","mimeType":"image/png"}],"isError":false}`
		default:
			result = `{}`
		}
		payload, _ := json.Marshal(rpcResponse{JSONRPC: "2.0", ID: req.ID, Result: json.RawMessage(result)})
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write(payload)
	}))
	t.Cleanup(srv.Close)

	ctx := context.Background()
	c, err := New(ctx, "r100", srv.URL, nil, false)
	if err != nil {
		t.Fatalf("connect: %v", err)
	}
	tools, err := c.Tools(ctx)
	if err != nil {
		t.Fatalf("tools: %v", err)
	}
	res, err := tools[0].Call(ctx, json.RawMessage(`{}`), nil)
	if err != nil {
		t.Fatalf("execute: %v", err)
	}
	flat := res.Flatten()
	t.Logf("R100 MCP: image-ONLY tool result flattens to %q (len=%d)", flat, len(flat))
	// FINDING (reported, not fixed): an image-only MCP tool yields a totally empty
	// result, so the model sees a tool that apparently did nothing.
	if strings.TrimSpace(flat) == "" {
		t.Logf("R100 FINDING: SILENT DROP — an image-only MCP tool returns an empty result: "+
			"the model sees a tool that apparently did nothing (result=%+v)", res)
	}
}

var _ = fmt.Sprintf
