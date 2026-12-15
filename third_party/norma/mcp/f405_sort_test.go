package mcp

import (
	"bufio"
	"context"
	"encoding/json"
	"io"
	"testing"
)

// F405: Client.Tools must sort remote tools deterministically by name so
// upstream MCP server ordering jitter never busts offset-0 req.Tools cache.
func TestF405ClientToolsDeterministicOrder(t *testing.T) {
	cReader, sWriter := io.Pipe()
	sReader, cWriter := io.Pipe()
	go func() {
		sc := bufio.NewScanner(sReader)
		enc := json.NewEncoder(sWriter)
		for sc.Scan() {
			var req map[string]any
			if json.Unmarshal(sc.Bytes(), &req) != nil {
				continue
			}
			id, ok := req["id"]
			if !ok {
				continue
			}
			switch req["method"] {
			case "initialize":
				_ = enc.Encode(map[string]any{"jsonrpc": "2.0", "id": id, "result": map[string]any{"protocolVersion": "2024-11-05"}})
			case "tools/list":
				_ = enc.Encode(map[string]any{"jsonrpc": "2.0", "id": id, "result": map[string]any{
					"tools": []any{
						map[string]any{"name": "zebra", "description": "z"},
						map[string]any{"name": "alpha", "description": "a"},
						map[string]any{"name": "middle", "description": "m"},
					},
				}})
			}
		}
	}()

	ctx := context.Background()
	client, err := newClientWithConn(ctx, "srv", cReader, cWriter, nil)
	if err != nil {
		t.Fatalf("init: %v", err)
	}
	tools, err := client.Tools(ctx)
	if err != nil {
		t.Fatalf("tools: %v", err)
	}
	want := []string{"mcp__srv__alpha", "mcp__srv__middle", "mcp__srv__zebra"}
	if len(tools) != len(want) {
		t.Fatalf("len(tools)=%d, want %d", len(tools), len(want))
	}
	for i, w := range want {
		if tools[i].Name() != w {
			t.Fatalf("tools[%d]=%q, want %q", i, tools[i].Name(), w)
		}
	}
}
