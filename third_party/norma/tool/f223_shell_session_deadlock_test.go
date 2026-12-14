package tool

import (
	"context"
	"os"
	"testing"
	"time"

	"github.com/hinshun/vt10x"
)

// F223 / R229：shell_session.go 的残留死锁。
//
// ptySession.append 的 `s.mu.Lock() ... s.mu.Unlock()` 不是 defer（shell_session.go:88/98），
// readLoop 的 settle 块同理（:369/378）。R229 的后果链：
//   panic 落在持锁区间 ⇒ readLoop 的 settle 回调（:348 s.mu.Lock()）永久阻塞
//   ⇒ close(s.done)（:379）永不执行 ⇒ waitComplete 挂死。
// 这正是 R218 在 readLoop 顶部注释里声称"已经避免"的失效模式，task.go 已修，此处遗漏。
//
// 注入点：panicWriteTerminal 在 s.emu.Write(p)（正好落在锁区间内）抛 panic。
// 这不是假想路径 —— append 注释本身就写着它 drive 的 vt10x 是普通 panic 点。

// panicWriteTerminal 借 vt10x.Terminal 的接口嵌入只覆盖 Write：append 只调 Write，
// 其它方法不会被触达。
type panicWriteTerminal struct{ vt10x.Terminal }

func (panicWriteTerminal) Write(p []byte) (int, error) {
	panic("F223 injected panic: vt10x Write inside ptySession.append lock region")
}

// TestF223AppendPanicReleasesMutex 只隔离 append 这一处：
// panic 之后 s.mu 必须仍然可用，否则任何 settle/read 路径都会永久阻塞。
func TestF223AppendPanicReleasesMutex(t *testing.T) {
	s := &ptySession{notifyCh: make(chan struct{}, 1), emu: panicWriteTerminal{}}

	// 先证明注入真的 panic（否则本测试是假绿）。
	panicked := false
	func() {
		defer func() {
			if r := recover(); r != nil {
				panicked = true
			}
		}()
		s.append([]byte("boom\n"))
	}()
	if !panicked {
		t.Fatal("precondition: 注入的 panic 没有触发，测试无意义")
	}

	// GREEN：锁已释放。RED：这里超时 —— append 把 s.mu 永久留在加锁状态。
	locked := make(chan struct{})
	go func() {
		s.mu.Lock()
		s.mu.Unlock()
		close(locked)
	}()
	select {
	case <-locked:
		// 数据本身也必须保持一致（panic 前的写入已完成，不是半个状态）。
		if got := s.tailStr(64); got != "boom\n" {
			t.Fatalf("panic 前的 buf 写入丢失: %q", got)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("RED: append 的 panic 落在持锁区间且 Unlock 未 defer —— s.mu 永久被持有，" +
			"settle 回调与所有 read/append 路径都会永久阻塞")
	}
}

// TestF223ReadLoopPanicDoesNotStrandDone 是 R229 后果链的端到端复现：
// readLoop 自己的 goroutine 在 append 里 panic ⇒ 检查 done 是否最终关闭
// （waitComplete 是否解阻塞）。
//
// RED：settle 回调在 s.mu.Lock() 上永久阻塞 ⇒ done 永不关闭 ⇒ waitComplete 返回 timeout。
// GREEN：append 的 defer 释放锁 ⇒ settle 完成 ⇒ close(done) ⇒ waitComplete 返回 "exited"。
//
// 不需要真实 PTY（Windows 上 ptySupported()=false）：ptmx 用 os.Pipe 顶替，
// Read 返回数据后 EOF，正好走 append → 下一步即 panic。
func TestF223ReadLoopPanicDoesNotStrandDone(t *testing.T) {
	pr, pw, err := os.Pipe()
	if err != nil {
		t.Fatalf("os.Pipe: %v", err)
	}
	defer pr.Close()

	s := &ptySession{
		id:       "f223-deadlock",
		command:  "injected",
		state:    "running",
		ptmx:     pr,
		notifyCh: make(chan struct{}, 1),
		done:     make(chan struct{}),
		emu:      panicWriteTerminal{},
	}
	m := &Manager{}
	go m.readLoop(s)

	if _, err := pw.Write([]byte("boom\n")); err != nil {
		t.Fatalf("write pipe: %v", err)
	}
	_ = pw.Close()

	// 先查锁：RED 时这一步直接暴露"settle 回调被锁死"。
	locked := make(chan struct{})
	go func() {
		s.mu.Lock()
		s.mu.Unlock()
		close(locked)
	}()
	select {
	case <-locked:
	case <-time.After(3 * time.Second):
		t.Fatal("RED: readLoop 的 settle 回调（shell_session.go:348）在 append 遗留的锁上永久阻塞")
	}

	// 再查后果链：done 是否关闭 —— 这是 waitComplete / monitorWaiter 的解阻塞条件。
	verdict := s.waitComplete(context.Background(), time.Hour, time.Hour, 5*time.Second, nil, "")
	if verdict != "exited" {
		t.Fatalf("RED: waitComplete=%q（期望 exited）—— close(s.done) 没有执行，"+
			"工具调用会挂到超时", verdict)
	}

	// settle 的语义也必须落地：panic 后会话状态要诚实（不是 running）。
	if s.running() {
		t.Fatal("panic 之后 session 仍报 running —— settle 没有生效")
	}
	if s.exitedAt.IsZero() {
		t.Fatal("panic 之后 exitedAt 未打点 —— settle 没有生效")
	}
}
