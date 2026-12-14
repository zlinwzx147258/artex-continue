package server

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"
	"time"

	"github.com/Autumn-27/artex/mcphttp"
)

// f58PageAllUpstream 起一个假上游 MCP (legacy SSE) 服务：它把请求的 pageSize
// 截断到 upstreamCap（模拟上游有更小的硬性上限），并把 total 条资产分页返回。
func f58PageAllUpstream(t *testing.T, total, upstreamCap int) (*httptest.Server, func()) {
	t.Helper()
	var mu sync.Mutex
	var flusher http.Flusher
	messages := make(chan []byte, 16)
	const sid = "f58-session"

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/sse":
			mu.Lock()
			flusher = w.(http.Flusher)
			mu.Unlock()
			w.Header().Set("Content-Type", "text/event-stream")
			fmt.Fprintf(w, "event: endpoint\ndata: %s/message?sessionId=%s\n\n", "http://"+r.Host, sid)
			flusher.Flush()
			for {
				select {
				case payload := <-messages:
					fmt.Fprintf(w, "event: message\ndata: %s\n\n", payload)
					flusher.Flush()
				case <-r.Context().Done():
					return
				}
			}
		case "/message":
			var req struct {
				ID     int             `json:"id"`
				Method string          `json:"method"`
				Params json.RawMessage `json:"params"`
			}
			if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
				http.Error(w, err.Error(), http.StatusBadRequest)
				return
			}
			w.WriteHeader(http.StatusAccepted)
			if req.ID == 0 {
				return // notification: no response
			}
			var result any
			switch req.Method {
			case "initialize":
				result = map[string]any{
					"protocolVersion": "2024-11-05",
					"capabilities":    map[string]any{"tools": map[string]any{}},
					"serverInfo":      map[string]any{"name": "f58-fake", "version": "1"},
				}
			case "tools/list":
				result = map[string]any{"tools": []any{}}
			case "tools/call":
				var p struct {
					Name      string         `json:"name"`
					Arguments map[string]any `json:"arguments"`
				}
				_ = json.Unmarshal(req.Params, &p)
				pageIndex, _ := p.Arguments["pageIndex"].(float64)
				pageSize, _ := p.Arguments["pageSize"].(float64)
				size := int(pageSize)
				// 上游把 pageSize 截断到自己的硬上限：请求 500 实际最多回 100。
				if size > upstreamCap {
					size = upstreamCap
				}
				start := (int(pageIndex) - 1) * size
				list := []any{}
				for i := start; i < start+size && i < total; i++ {
					list = append(list, map[string]any{"id": i, "host": fmt.Sprintf("h%d.example", i)})
				}
				inner, _ := json.Marshal(map[string]any{"list": list})
				result = map[string]any{
					"content": []any{map[string]any{"type": "text", "text": string(inner)}},
					"isError": false,
				}
			default:
				result = map[string]any{}
			}
			raw, _ := json.Marshal(map[string]any{"jsonrpc": "2.0", "id": req.ID, "result": result})
			messages <- raw
		default:
			http.NotFound(w, r)
		}
	}))
	cleanup := func() {
		srv.Close()
	}
	return srv, cleanup
}

// TestF58SSPageAllDoesNotStopOnShortPage 锁住 OCR 缺陷 86：分页不能以「本页条数 <
// 请求的 pageSize」判定末页。上游若把 pageSize 截断到更小的上限（这里请求 500、
// 实际上限 100），第一页就会被误判成最后一页，只同步到 100/250 条，且 truncated
// 仍为 false —— 调用方完全无法感知漏同步。
func TestF58SSPageAllDoesNotStopOnShortPage(t *testing.T) {
	const total = 250
	const upstreamCap = 100
	srv, cleanup := f58PageAllUpstream(t, total, upstreamCap)
	defer cleanup()

	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	cl, err := mcphttp.NewSSE(ctx, "f58", srv.URL+"/sse", nil, false)
	if err != nil {
		t.Fatalf("connect fake upstream: %v", err)
	}
	defer cl.Close()

	// s 只作为方法接收者，ssPageAll 不读它的字段。
	s := &Server{}
	items, truncated, err := s.ssPageAll(ctx, cl, "domain", nil, 500)
	if err != nil {
		t.Fatalf("ssPageAll: %v", err)
	}
	if truncated {
		t.Fatalf("truncated=true: 250 条远未达到 syncMaxPerType，不该截断")
	}
	if len(items) != total {
		t.Fatalf("分页提前终止：want %d 条，got %d（短页被误判为末页）", total, len(items))
	}
}

// TestF58SSPageAllStopsOnEmptyPage 保证放宽终止条件后不会退化成无界循环：
// 上游返回空页必须立刻结束。
func TestF58SSPageAllStopsOnEmptyPage(t *testing.T) {
	srv, cleanup := f58PageAllUpstream(t, 0, 100)
	defer cleanup()

	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	cl, err := mcphttp.NewSSE(ctx, "f58", srv.URL+"/sse", nil, false)
	if err != nil {
		t.Fatalf("connect fake upstream: %v", err)
	}
	defer cl.Close()

	done := make(chan struct{})
	var items int
	go func() {
		defer close(done)
		s := &Server{}
		got, _, err := s.ssPageAll(ctx, cl, "domain", nil, 500)
		if err != nil {
			t.Errorf("ssPageAll: %v", err)
		}
		items = len(got)
	}()
	select {
	case <-done:
	case <-time.After(20 * time.Second):
		t.Fatalf("空页未终止分页：疑似无界循环")
	}
	if items != 0 {
		t.Fatalf("want 0 items, got %d", items)
	}
}
