package main

import (
	"fmt"
	"net"
	"net/http"
	"syscall"
	"testing"
)

// TestFatalListenError 钉住退出码协议的判定：注定失败的监听错误必须走 ExitStartup
// （守护脚本停止重启），临时错误必须保持普通非 0 退出码（继续退避重启）。
//
// The cases are built from the platform's own named errno constants, not from
// literal numbers: this test must assert the same thing on Linux, macOS and
// Windows, and a literal table is precisely the bug it is guarding against
// (Darwin numbers EADDRINUSE 48, Linux 98, Windows 10048).
func TestFatalListenError(t *testing.T) {
	fatal := []struct {
		name string
		err  error
	}{
		{"端口被占用", listenErrno(platformAddrInUse())},
		{"地址不可用", listenErrno(platformAddrNotAvail())},
		{"权限不足", listenErrno(platformAccessDenied())},
		{"操作不被允许", listenErrno(platformOpNotPermitted())},
		{"地址族不支持", listenErrno(platformAFNoSupport())},
		{"地址非法", &net.AddrError{Err: "invalid port", Addr: ":1x"}},
		{"非法地址字符串", &net.OpError{Op: "listen", Err: &net.AddrError{Err: "missing port in address", Addr: "127.0.0.1"}}},
		{"进一步 %w 包装后仍能识别", fmt.Errorf("bind: %w", listenErrno(platformAddrInUse()))},
	}
	for _, c := range fatal {
		if !fatalListenError(c.err) {
			t.Errorf("%s: fatalListenError(%v) = false，应当判为不可恢复", c.name, c.err)
		}
	}

	transient := []struct {
		name string
		err  error
	}{
		{"连接被重置", syscall.ECONNRESET},
		{"文件描述符耗尽", syscall.EMFILE},
		{"网络不可达", syscall.ENETUNREACH},
		// http.ErrServerClosed is the ordinary "another goroutine is shutting the
		// server down" sentinel and must never be treated as a fatal bind failure.
		{"服务已关闭", http.ErrServerClosed},
		{"空错误", nil},
	}
	for _, c := range transient {
		if fatalListenError(c.err) {
			t.Errorf("%s: fatalListenError(%v) = true，不应判为不可恢复", c.name, c.err)
		}
	}
}

// listenErrno wraps an errno the way net.Listen reports it, so the tests exercise
// errors.Is through the real *net.OpError chain rather than a bare Errno.
func listenErrno(errno syscall.Errno) error {
	return &net.OpError{Op: "listen", Net: "tcp",
		Addr: &net.TCPAddr{IP: net.IPv4(127, 0, 0, 1), Port: 8787},
		Err:  errno}
}

// TestListenErrnoTableIsPlatformCorrect is the regression for the macOS hole: the
// old table held only Linux (98) and Winsock (10048) values, so on Darwin "port
// already in use" (48) fell through to the transient verdict and start.sh
// restarted it 1→2→4…60s forever. Rather than asserting magic numbers, this pins
// the fact that actually matters and holds on every platform: the table is built
// from the named constant for "address in use", so it cannot drift from what the
// runtime reports on this GOOS.
func TestListenErrnoTableIsPlatformCorrect(t *testing.T) {
	var sawAddrInUse bool
	for _, e := range fatalListenErrnos {
		if e == platformAddrInUse() {
			sawAddrInUse = true
		}
	}
	if !sawAddrInUse {
		t.Fatalf("fatalListenErrnos 不含本平台的「地址已被占用」errno(%d)：该平台上「端口被占用」会被判为瞬时故障，"+
			"守护脚本将无限退避重启（正是 ExitStartup 想消灭的场景）", uintptr(platformAddrInUse()))
	}
}

// TestExitStartupMatchesSelfupdate pins the alias: start.sh and start.bat hardcode
// 74 as STARTUP_FAIL_CODE, so the value the Go side emits and the value the
// scripts switch on must be the same one — a drift here silences the whole split
// (74 would be read as an ordinary crash) and no compiler would flag it.
func TestExitStartupMatchesSelfupdate(t *testing.T) {
	if ExitStartup != 74 {
		t.Fatalf("ExitStartup = %d，start.sh/start.bat 的 STARTUP_FAIL_CODE 是 74", ExitStartup)
	}
}
