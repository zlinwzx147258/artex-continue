//go:build linux || darwin

package server

// 平台实现：类 Unix 用 syscall.Statfs 查询挂载点用量、用 syscall.Stat 取设备号当卷 key
// （都来自标准库，无新依赖）。
//
// 只对字段名/类型都确认过的 linux 与 darwin 生效；其余平台由
// diskguard_other.go 给出「不支持」的明确日志，而不是编译失败或静默失效。

import (
	"fmt"
	"syscall"
)

const diskProbePlatformSupported = true

// diskProbeVolume 查询 path 所在卷的总量、可用量，并给出稳定的卷 key。
func diskProbeVolume(path string) (diskProbeResult, error) {
	// 卷 key 必须是【设备号】，不是路径字面量 —— 见下方 diskDeviceKey 的长注释
	// （fix R94 M1）。deviceKey 取不到时退回路径，行为等同修复前，不会更糟。
	return diskProbeStatfs(path, diskDeviceKey(path))
}

// diskDeviceKey 把路径所属文件系统的设备号转成卷 key。
//
// fix(R94 M1)：以前卷 key 就是**传入的路径字面量**（`volume: path`，注释自称
// 「Unix 设备号」，代码却没做任何 Dev 换算）。diskguard.go 的 check() 先经
// diskResolveExisting 把不存在的子目录上提到已存在的父目录，再把父目录交给 probe
// —— 于是 categories() 的 5 个内置类别（data / tasks / transcripts / traffic /
// archives）以及任何同父的 extra path，全部解析成【同一个父目录】，key 随之相同：
// 同卷的多个类别被折叠成 1 条记录，逐类别归因丢失（st.categories / st.paths 各只剩
// 1 项，只出 1 条告警）。R73 在 Windows 侧修的正是这类卷分裂/折叠
// （diskguard_windows.go 的 diskVolumeKey 走 filepath.VolumeName），Unix 侧一直没有
// 对应机制；这里补上。
//
// 为什么必须是设备号而不是路径：
//   - 路径取决于哪些子目录【恰好存在】。首次运行时 data/tasks、data/transcripts 等
//     可能都还没建，全部上提到 data/，key 是 ".../data"；目录建起来之后每个类别各
//     自成为 key —— 同一个物理卷在不同时刻得到不同的 key。g.prev 的采样（增长率）
//     因此断掉，prevStates 的边沿判定（档位上升才首次告警）也会误判成新卷。
//   - 设备号只由挂载决定，跨重启、跨「目录刚被创建」都稳定。
//
// Stat_t.Dev 的类型 linux 是 uint64、darwin 是 int32（Go 1.27 syscall 的
// ztypes_linux_*/ztypes_darwin_*），两者都能安全转 uint64，所以这里**不需要**按 GOOS
// 再拆一层文件：`uint64(st.Dev)` 在 linux/{amd64,arm64,386,arm,riscv64,loong64,
// ppc64le,mips64le,s390x} 与 darwin/{amd64,arm64} 上均已实测编译通过。
//
// 返回 "unix:<dev>"：与既有 key 空间（Windows 的 "H:"、旧 Unix 的绝对路径）都不
// 冲突。升级后首次检查会把旧 key 的采样丢掉——只丢一次增长率，水位判定本身不受影响。
func diskDeviceKey(path string) string {
	var st syscall.Stat_t
	if err := syscall.Stat(path, &st); err != nil || st.Dev == 0 {
		return path
	}
	return fmt.Sprintf("unix:%d", uint64(st.Dev))
}

// diskProbeStatfs 做 Statfs 查询本身。volumeKey 由调用方按平台语义算好（Statfs
// 不回设备号，只有 Stat 回）。
func diskProbeStatfs(path, volumeKey string) (diskProbeResult, error) {
	var st syscall.Statfs_t
	if err := syscall.Statfs(path, &st); err != nil {
		return diskProbeResult{}, err
	}
	// 显式转 uint64：Bsiz 在 darwin 是 uint32、在 linux 是 int64，BlockSize
	// 同样有 int32/uint64 两种写法，统一转换才两边都能编译。
	bsize := uint64(st.Bsize)
	if bsize == 0 {
		// 有些伪文件系统（如 /proc 之外的某些挂载）回报 0，除零会 panic。
		return diskProbeResult{volume: volumeKey}, nil
	}
	res := diskProbeResult{
		volume: volumeKey,
		free:   st.Bavail * bsize, // 可用（非 root 视角），与 Windows 的 freeToCaller 对应
		total:  st.Blocks * bsize,
	}
	if st.Bavail == 0 && st.Bfree > 0 {
		// 极少数文件系统 Bavail 报 0：用 Bfree 兜底，避免把「满盘」误报成「已用 100%」。
		res.free = st.Bfree * bsize
	}
	return res, nil
}
