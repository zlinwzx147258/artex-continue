//go:build !windows && !linux && !darwin

package server

// 兜底平台实现：既没有 syscall.Statfs（非 Unix），也不是 Windows。
//
// 明确报「不支持」，让 /api/health 里的状态是 unknown、日志里有一行可查的原因；
// 静默返回零值会被读成「磁盘已用 100%」，那是最糟的误报。

import (
	"errors"
	"runtime"
)

const diskProbePlatformSupported = false

var errDiskProbeUnsupported = errors.New("当前平台没有可用的卷用量查询实现（需要 Windows 的 GetDiskFreeSpaceEx 或类 Unix 的 statfs）")

func diskProbeVolume(path string) (diskProbeResult, error) {
	_ = runtime.GOOS
	return diskProbeResult{}, errDiskProbeUnsupported
}
