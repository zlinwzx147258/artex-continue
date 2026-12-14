package main

import (
	"io"
	"io/fs"
	"runtime"
	"syscall"
	"testing"
)

func goosName() string { return runtime.GOOS }

// R82 · ocr B3 发现的「Windows 上确定性判定从未生效」缺陷的回归。
//
// 背景：fatalStartupError 的确定性文件系统表原本只有
// fs.ErrPermission / syscall.ENOTDIR / syscall.ENOSPC / syscall.EROFS。
// 在 Windows 上 syscall.ENOSPC(0x20000054) 与 syscall.EROFS(0x20000070) 是 CRT
// 「虚构值」（APPLICATION_ERROR+n），真实 os.MkdirAll 失败携带的是 GetLastError
// 码（ERROR_DISK_FULL=112 等），所以那两个分支是**死代码**：磁盘满 / 只读卷会
// 落到「未知按瞬时」兜底退出 1，start.bat 于是 1→2→4…60s 无限重启——正是这套
// ExitStartup 拆分要消灭的重启风暴。本用例钉住修复后的行为。
//
// 注意 ENOTDIR 不在下方「必须判死」列表里按平台断言：R82 实测 Windows 上
// syscall.ENOTDIR == 3 且 errors.Is 能命中真实错误，所以它留在共享表里即可；
// 而 ENOSPC/EROFS 的数值各平台不同，故这里只断言「平台相关表项起作用」。
func TestR82FatalFilesystemErrnosTakeEffect(t *testing.T) {
	// 无论哪个平台，空表意味着这条加固在这个平台上完全没生效——那本身就是缺陷。
	if len(fatalFilesystemErrnos) == 0 {
		t.Skipf("本平台 (%s) 无额外文件系统表项：POSIX 侧已有真实的 ENOSPC/EROFS", goosName())
	}

	for _, target := range fatalFilesystemErrnos {
		if !fatalStartupError(target) {
			t.Errorf("fatalStartupError(%v) = false —— 该平台的文件系统确定性表项没生效，"+
				"「磁盘满 / 只读卷」会被当成瞬时故障无限退避重启", target)
		}
	}
}

// TestR82DiskFullErrnoIsFatalOnWindows 直接钉住 Windows 的 GetLastError 码：
// 112 = ERROR_DISK_FULL、39 = ERROR_HANDLE_DISK_FULL、19 = ERROR_WRITE_PROTECT。
// 修复前这三个都返回 false（死代码分支），修复后必须为 true。
func TestR82DiskFullErrnoIsFatalOnWindows(t *testing.T) {
	if goosName() != "windows" {
		t.Skip("Windows 专属断言")
	}
	for _, tc := range []struct {
		code uintptr
		name string
	}{
		{112, "ERROR_DISK_FULL"},
		{39, "ERROR_HANDLE_DISK_FULL"},
		{19, "ERROR_WRITE_PROTECT"},
	} {
		if !fatalStartupError(syscall.Errno(tc.code)) {
			t.Errorf("%s (%d) 应判为确定性启动失败（exit 74），实际判成瞬时", tc.name, tc.code)
		}
	}
}

// TestR82TransientStillWinsOverFilesystemTable 是防回归护栏：新加的平台表项
// 不能把真正的瞬时故障（PostgreSQL 还没起来 / 连接抖动）吃掉。
func TestR82TransientStillWinsOverFilesystemTable(t *testing.T) {
	transient := []error{
		syscall.ECONNREFUSED,
		syscall.ECONNRESET,
		syscall.ETIMEDOUT,
		syscall.ENETUNREACH,
		io.EOF,
		fs.ErrNotExist, // MkdirAll 会创建目录，ENOENT 属可自愈
	}
	for _, err := range transient {
		if fatalStartupError(err) {
			t.Errorf("fatalStartupError(%v) = true —— 瞬时故障被误判为永久失败", err)
		}
	}
}
