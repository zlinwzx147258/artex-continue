package server

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	actool "github.com/Autumn-27/norma/tool"

	"github.com/Autumn-27/artex/db"
)

// f95MCPServerName 生成一个本次运行唯一的 MCP 名字。mcp_servers.name 有唯一约束，
// 用一个固定名字会让第二次运行（或同一进程内的多个用例）撞 23505，把用例失败
// 伪装成产品缺陷——所以名字必须带进程内唯一的后缀。
func f95MCPServerName(prefix string) string {
	return fmt.Sprintf("%s-%d", prefix, time.Now().UnixNano())
}

// fakeMCPClient 是最小的 mcpClient 实现，用来在不启动真实 MCP 子进程的前提下
// 钉住 cacheDiscoveredMCPTools 的清理与持久化契约。
type fakeMCPClient struct {
	tools    []actool.CoreTool
	toolsErr error
	closeErr error
	closed   bool
}

func (f *fakeMCPClient) Tools(context.Context) ([]actool.CoreTool, error) {
	return f.tools, f.toolsErr
}

func (f *fakeMCPClient) Close() error {
	f.closed = true
	return f.closeErr
}

// F95 regression（OCR Low `server/mcpdiscover.go:54`）：
// cl.Close() 的错误必须真的传出去，而不是被丢弃。
//
// 对 stdio 传输来说 Close 负责终止子进程（npx）并回收管道。失败时（进程拒绝退出、
// 管道写失败）泄漏的是一个**操作系统进程**，反复发现/重启会持续累积。
// 旧实现是 `defer cl.Close()`，返回值直接丢弃。
//
// 这条断言考的是**函数返回值**（失败语义），不是日志：把 defer 里的赋值删掉，
// 本用例立刻失败。
func TestF95MCPDiscoverySurfacesCloseError(t *testing.T) {
	m, err := NewManager(t.TempDir(), "")
	if err != nil {
		f169DBUnavailable(t, err)
	}
	defer m.Close()

	name := f95MCPServerName("f95-close-probe")
	srvID, err := m.pg.SaveMCP(&db.MCPServer{Name: name, Transport: "http", URL: "http://127.0.0.1:1"})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = m.pg.DeleteMCP(srvID) })

	s := &Server{m: m}
	cl := &fakeMCPClient{closeErr: errors.New("child refused to exit")}

	err = s.cacheDiscoveredMCPTools(context.Background(), cl, &db.MCPServer{ID: srvID, Name: name})
	if err == nil {
		t.Fatal("Close 失败必须作为错误返回，而不是被丢弃")
	}
	if !strings.Contains(err.Error(), "child refused to exit") {
		t.Fatalf("返回的 error 应携带 Close 的根因，得到 %v", err)
	}
	if !cl.closed {
		t.Fatal("Close 未被调用")
	}
}

// 反向契约：Tools 已经失败时，Close 的错误**不得覆盖**更有用的原始错误，
// 但 Close 仍必须被调用（否则子进程泄漏）。这条不需要数据库：Tools 在持久化
// 之前就返回了。
func TestF95MCPDiscoveryKeepsPrimaryErrorButStillCloses(t *testing.T) {
	primary := errors.New("tools/list failed")
	cl := &fakeMCPClient{toolsErr: primary, closeErr: errors.New("close also failed")}

	s := &Server{m: &Manager{tasks: map[string]*Task{}}}
	err := s.cacheDiscoveredMCPTools(context.Background(), cl, &db.MCPServer{ID: 1, Name: "probe"})
	if !errors.Is(err, primary) {
		t.Fatalf("应返回原始的 Tools 错误，得到 %v", err)
	}
	if !cl.closed {
		t.Fatal("即使 Tools 失败也必须 Close，否则子进程泄漏")
	}
}

// 成功路径也必须 Close（正常返回不能漏掉清理）。
func TestF95MCPDiscoveryClosesOnSuccess(t *testing.T) {
	m, err := NewManager(t.TempDir(), "")
	if err != nil {
		f169DBUnavailable(t, err)
	}
	defer m.Close()

	name := f95MCPServerName("f95-close-ok")
	srvID, err := m.pg.SaveMCP(&db.MCPServer{Name: name, Transport: "http", URL: "http://127.0.0.1:1"})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = m.pg.DeleteMCP(srvID) })

	s := &Server{m: m}
	cl := &fakeMCPClient{tools: nil}
	if err := s.cacheDiscoveredMCPTools(context.Background(), cl, &db.MCPServer{ID: srvID, Name: name}); err != nil {
		t.Fatalf("成功路径不应报错: %v", err)
	}
	if !cl.closed {
		t.Fatal("成功路径也必须 Close")
	}
	// 工具确实落库（空列表 = 清空缓存），确认没走「只 Close 不写」的岔路。
	got, err := m.pg.MCPToolsDetailed(srvID)
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 0 {
		t.Fatalf("应写入空工具列表，得到 %d 条", len(got))
	}
}
