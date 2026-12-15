package mcphttp

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"reflect"
	"sync/atomic"
	"testing"
	"time"
)

func TestF405ToolsDeterministicOrderAcrossPagesAndShuffledResponses(t *testing.T) {
	var listRound atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req rpcRequest
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		if req.Method == "notifications/initialized" {
			w.WriteHeader(http.StatusAccepted)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		switch req.Method {
		case "initialize":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"jsonrpc": "2.0",
				"id":      req.ID,
				"result": map[string]any{
					"protocolVersion": protocolVersion,
					"capabilities":    map[string]any{},
				},
			})
		case "tools/list":
			params, _ := req.Params.(map[string]any)
			cursor, _ := params["cursor"].(string)
			round := listRound.Load()
			var res map[string]any
			if round == 0 {
				if cursor == "" {
					res = map[string]any{
						"tools": []map[string]any{
							{"name": "z_tool", "description": "z"},
							{"name": "m_tool", "description": "m"},
							{"name": "b_tool", "description": "b"},
						},
						"nextCursor": "p2",
					}
				} else {
					res = map[string]any{
						"tools": []map[string]any{
							{"name": "y_tool", "description": "y"},
							{"name": "a_tool", "description": "a"},
						},
					}
				}
			} else {
				// Second listing returns a completely different order in one page.
				res = map[string]any{
					"tools": []map[string]any{
						{"name": "b_tool", "description": "b"},
						{"name": "y_tool", "description": "y"},
						{"name": "a_tool", "description": "a"},
						{"name": "z_tool", "description": "z"},
						{"name": "m_tool", "description": "m"},
					},
				}
			}
			_ = json.NewEncoder(w).Encode(map[string]any{
				"jsonrpc": "2.0",
				"id":      req.ID,
				"result":  res,
			})
		default:
			http.Error(w, "unexpected method: "+req.Method, http.StatusBadRequest)
		}
	}))
	defer srv.Close()

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	c, err := New(ctx, "srv", srv.URL+"/mcp", nil, false)
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	defer c.Close()

	want := []string{
		"mcp__srv__a_tool",
		"mcp__srv__b_tool",
		"mcp__srv__m_tool",
		"mcp__srv__y_tool",
		"mcp__srv__z_tool",
	}

	got1, err := c.Tools(ctx)
	if err != nil {
		t.Fatalf("Tools round 1: %v", err)
	}
	names1 := make([]string, len(got1))
	for i, tool := range got1 {
		names1[i] = tool.Name()
	}
	if !reflect.DeepEqual(names1, want) {
		t.Fatalf("round 1 order = %v, want %v", names1, want)
	}

	listRound.Store(1)
	got2, err := c.Tools(ctx)
	if err != nil {
		t.Fatalf("Tools round 2: %v", err)
	}
	names2 := make([]string, len(got2))
	for i, tool := range got2 {
		names2[i] = tool.Name()
	}
	if !reflect.DeepEqual(names2, want) {
		t.Fatalf("round 2 order = %v, want %v", names2, want)
	}
}
