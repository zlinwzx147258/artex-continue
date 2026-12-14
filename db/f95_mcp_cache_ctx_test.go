package db

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"
)

// F95 regression（OCR Medium `server/mcpdiscover.go:63` / `db/config.go` 的
// SaveMCPTools）：MCP 工具缓存的写入必须受调用方 ctx 约束。
//
// 旧实现用 d.Begin()/tx.Exec（无 ctx），只能走 context.Background()：发现流程虽然
// 有 45s/90s 的 deadline，却**无法取消这次写入**。DB 连接卡住或连接池被占满时，
// 发现 goroutine（启动路径上就是整个启动发现批次）一直被挂住，直到驱动自己放弃。
//
// 这条断言的是**失败语义**：ctx 已取消时写入必须立刻返回错误，而不是照旧执行。
func TestF95SaveMCPToolsContextHonorsCancellation(t *testing.T) {
	d, err := Open(testDSN(t))
	if err != nil {
		f178DBUnavailable(t, err)
	}
	t.Cleanup(func() { _ = d.Close() })

	name := "f95-mcp-ctx-" + time.Now().Format("150405.000000000")
	id, err := d.SaveMCP(&MCPServer{Name: name, Transport: "http", URL: "http://127.0.0.1:1"})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = d.DeleteMCP(id) })

	// 预置一条旧缓存，用来证明「取消后没被改掉」——不只是「返回了错误」。
	if err := d.SaveMCPToolsContext(context.Background(), id, []MCPTool{{Name: "existing", Description: "old"}}); err != nil {
		t.Fatal(err)
	}

	ctx, cancel := context.WithCancel(context.Background())
	cancel() // 已取消

	err = d.SaveMCPToolsContext(ctx, id, []MCPTool{{Name: "should-not-land", Description: "new"}})
	if err == nil {
		t.Fatal("ctx 已取消时写入必须失败，而不是静默照旧执行")
	}
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("错误应可判定为 context.Canceled，得到 %v", err)
	}

	// 关键：取消的写入不得改动缓存。旧实现（无 ctx）会照常成功，把这条覆盖掉。
	got, err := d.MCPToolsDetailed(id)
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 1 || got[0].Name != "existing" {
		t.Fatalf("已取消的写入改动了缓存：%+v", got)
	}

	// 正常 ctx 仍然工作（修复不得把功能改坏）。
	if err := d.SaveMCPToolsContext(context.Background(), id, []MCPTool{{Name: "fresh", Description: "ok"}}); err != nil {
		t.Fatal(err)
	}
	got, err = d.MCPToolsDetailed(id)
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 1 || got[0].Name != "fresh" {
		t.Fatalf("正常 ctx 的写入应生效，得到 %+v", got)
	}
}

// SaveMCPTools（无 ctx 变体）必须保持原有行为：仍能写入。
func TestF95SaveMCPToolsPlainStillWorks(t *testing.T) {
	d, err := Open(testDSN(t))
	if err != nil {
		f178DBUnavailable(t, err)
	}
	t.Cleanup(func() { _ = d.Close() })

	name := "f95-mcp-plain-" + time.Now().Format("150405.000000000")
	id, err := d.SaveMCP(&MCPServer{Name: name, Transport: "http", URL: "http://127.0.0.1:1"})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = d.DeleteMCP(id) })

	if err := d.SaveMCPTools(id, []MCPTool{{Name: "plain", Description: "d"}}); err != nil {
		t.Fatal(err)
	}
	got, err := d.MCPToolsDetailed(id)
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 1 || !strings.EqualFold(got[0].Name, "plain") {
		t.Fatalf("无 ctx 变体应保持可用，得到 %+v", got)
	}
}
