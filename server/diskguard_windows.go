//go:build windows

package server

// 平台实现：Windows 用 GetDiskFreeSpaceExW 查询卷用量。
//
// 走 syscall.NewLazyDLL + SyscallN（stdlib）而不是 golang.org/x/sys/windows：
// x/sys 虽然已经在 go.mod 里，但只是**间接**依赖（indirect），直接 import 会把它
// 提升为直接依赖、需要改 go.mod——F110 的约束是「不许加新依赖」，所以这里只用标准库，
// 效果与 x/sys 完全相同（x/sys 的 windows.GetDiskFreeSpaceEx 也只是同一层薄封装）。
// 之所以不用 syscall.Statfs：Windows 上根本没有这个调用。

import (
	"fmt"
	"path/filepath"
	"syscall"
	"unsafe"
)

const diskProbePlatformSupported = true

var (
	diskKernel32            = syscall.NewLazyDLL("kernel32.dll")
	diskGetDiskFreeSpaceExW = diskKernel32.NewProc("GetDiskFreeSpaceExW")
)

// diskProbeVolume 查询 path 所在卷的总量与可用量。
//
// 只查询、只读，不创建也不修改任何东西。三个出参里我们取「总字节数」和
// 「可用给调用方的字节数」——后者比 totalNumberOfFreeBytes 更保守正确：配额
// （磁盘配额的场景下）会把两者区分开。
func diskProbeVolume(path string) (diskProbeResult, error) {
	p, err := syscall.UTF16PtrFromString(path)
	if err != nil {
		return diskProbeResult{}, err
	}
	var freeToCaller, total, totalFree uint64
	r, _, callErr := diskGetDiskFreeSpaceExW.Call(
		uintptr(unsafe.Pointer(p)),
		uintptr(unsafe.Pointer(&freeToCaller)),
		uintptr(unsafe.Pointer(&total)),
		uintptr(unsafe.Pointer(&totalFree)),
	)
	if r == 0 {
		if callErr == nil || callErr == syscall.Errno(0) {
			// LazyProc.Call 只有在拿不到 syscall.Errno 时才返回 nil；这种情况下
			// 不要报一个假的「成功」，给个说得清的错。
			return diskProbeResult{}, fmt.Errorf("GetDiskFreeSpaceExW 调用失败且无系统错误码")
		}
		return diskProbeResult{}, callErr
	}
	key := diskVolumeKey(path)
	return diskProbeResult{volume: key, free: diskPickFree(freeToCaller, totalFree), total: total}, nil
}

// diskVolumeKey returns the volume identifier for a probed path.
//
// fix(R73): the previous fallback returned filepath.Clean(path) — a DIRECTORY path —
// whenever filepath.VolumeName came back empty, which breaks this field's contract
// ("volume 是平台相关的卷标识"). VolumeName only recognises paths that carry their
// volume, so a RELATIVE entry in diskguard_paths (e.g. "pgdata") produced the key
// "pgdata" while the rest of the same physical volume produced "H:" — diskGuard merges
// by this key (states[res.volume] / prev[key]), so that one volume was reported twice
// and its alerts did not merge. Resolving to an absolute path first makes the volume
// name readable, so every category on one volume maps to one key, exactly as it
// already does for the absolute categories.
func diskVolumeKey(path string) string {
	p := path
	if abs, err := filepath.Abs(p); err == nil {
		p = abs
	}
	if key := filepath.VolumeName(p); key != "" {
		return key
	}
	// Still no volume (a UNC-less path on a platform oddity): fall back to the cleaned
	// absolute path so the key at least stays stable across calls, rather than
	// degrading to a bare relative directory name.
	return filepath.Clean(p)
}

// diskPickFree chooses the available-bytes figure to report.
//
// fix(R73): GetDiskFreeSpaceExW documents that lpFreeBytesAvailableToCaller can be 0
// while the volume still has space — when the calling thread/user has exhausted its
// disk quota. Reporting that 0 verbatim made diskUsedPctOf compute 100% and trip the
// critical level (and persist diskguard_last_critical) for a volume that is not full.
// diskguard_unix.go already guards exactly this case with its Bfree fallback
// ("避免把「满盘」误报成「已用 100%」"); this mirrors that policy so one physical
// volume no longer reports a different level depending on the platform.
//
// The conservative direction is preserved: totalFree is the volume-wide figure, so it
// is used only to replace a zero, never to override a real per-caller value.
func diskPickFree(freeToCaller, totalFree uint64) uint64 {
	if freeToCaller == 0 && totalFree > 0 {
		return totalFree
	}
	return freeToCaller
}
