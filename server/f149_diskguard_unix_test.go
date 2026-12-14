//go:build linux || darwin

package server

import (
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"
)

// =====================================================================
// F149 · 缺陷 2（R94 M1）：Unix 卷 key 折叠
//
// R94 原文：「server/diskguard_unix.go:26,30 卷 key = 原始路径字面量（注释自称
// 「Unix 设备号」，代码未做 Stat_t.Dev 换算）；经 diskguard.go:436 先取父目录后，
// categories()（diskguard.go:354-358）的 5 个类别与同父 extra path 全部折叠成同一个
// key → Unix 上只出 1 条告警、丢失逐类别归因。R73 在 Windows 侧修的正是这类卷分裂，
// Unix 无对应机制。」
//
// ⚠️ 证据强度（诚实声明）：本机是 Windows，无法运行 linux/darwin 的二进制，所以
// 这组用例**没有被真实执行过**，它们只是"一旦在 Unix 上跑就会验证这条不变量"的证明。
// 本文件能拿到的实际证据是三平台交叉编译（必过）+ 逻辑等价性推演（见下）。
// 报告里必须按这个强度陈述，不得说成"已实测通过"。
//
// 断言的核心不变量（与平台无关，可推演）：
//   同一设备上的两个不同路径 ⇒ 卷 key 相同（修复前：不同 ⇒ 折叠失败）
//   不同设备的路径          ⇒ 卷 key 不同
// 修复前的旧实现 key==路径字面量，则同一目录的两次不同写法（路径 vs 其等价形式）
// 都会得到不同 key —— 这正是 Windows 侧 R73 修掉的「同一卷分裂成多条」。
// =====================================================================

// TestF149UnixVolumeKeyUsesDeviceNotPath 钉住「key 不再是路径字面量」。
//
// 修复前：diskProbeVolume(dir).volume == dir（原样返回路径），本断言必挂。
// 修复后：volume == "unix:<dev>"，且与设备号一致。
func TestF149UnixVolumeKeyUsesDeviceNotPath(t *testing.T) {
	dir := t.TempDir()

	var st syscall.Stat_t
	if err := syscall.Stat(dir, &st); err != nil {
		t.Fatalf("stat %s: %v", dir, err)
	}
	res, err := diskProbeVolume(dir)
	if err != nil {
		t.Fatalf("diskProbeVolume(%s): %v", dir, err)
	}
	t.Logf("路径=%s dev=%d key=%q", dir, uint64(st.Dev), res.volume)

	if res.volume == dir {
		t.Fatalf("FAIL-OPEN(R94 M1)：卷 key 仍是路径字面量 %q，未做设备号换算", res.volume)
	}
	want := "unix:" + itoaU64(uint64(st.Dev))
	if res.volume != want {
		t.Fatalf("卷 key 应为设备号形式 %q，得到 %q", want, res.volume)
	}
}

// TestF149UnixCategoriesDoNotCollapseIntoOneVolume 是 R94 M1 的端到端复现，
// 直接驱动**真实**的 diskGuard.check()（不是把 check 的逻辑抄一遍）：
//
// 修复前：categories() 的 5 个内置类别经 diskResolveExisting 全部上提到同一个
// dataDir、key 又是路径字面量 ⇒ 只剩 1 个卷、categories 只有 1 项、只出 1 条告警。
// 修复后：key 是设备号 ⇒ 仍然只有 1 个卷（它们确实同设备，本就不该拆成多条），
// 但 categories/paths 必须保留全部类别，逐类别归因不丢。
//
// 注意这个用例**不能**用"卷数==1"当判据：修复前后卷数都是 1。真正的判据是
// categories 的项数（修复前=1，修复后=6）。R94 说的"只出 1 条告警"来自 key 折叠，
// 而这里 6 个类别本来就同设备、应当合并为 1 条——被丢掉的是**归因**。
func TestF149UnixCategoriesDoNotCollapseIntoOneVolume(t *testing.T) {
	ds := t.TempDir()
	for _, sub := range []string{"tasks", "transcripts", "traffic", "archives"} {
		if err := os.MkdirAll(filepath.Join(ds, sub), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	cfg := diskGuardConfig{
		Enabled: true, WarnPct: 80, ErrorPct: 90, CriticalPct: 95,
		Interval: time.Hour, ExtraPaths: []string{ds},
	}
	// pg 为 nil：check() 里落库那段有 g.pg != nil 守卫，纯内存运行。
	g := &diskGuard{dataDir: ds, probe: diskProbeVolume, now: time.Now,
		prev: map[string]diskGuardSample{}, cfgOverride: &cfg}

	g.check(cfg)

	g.mu.Lock()
	vols := append([]*diskVolumeState(nil), g.volumes...)
	g.mu.Unlock()
	if len(vols) == 0 {
		t.Fatalf("check() 没有产出任何卷（探测全被跳过）")
	}
	if len(vols) != 1 {
		t.Fatalf("同一 dataDir 下的类别应合并为 1 个卷，得到 %d 个: %+v", len(vols), vols)
	}
	st := vols[0]
	t.Logf("卷 key=%q categories=%v paths=%v", st.key, st.categories, st.paths)

	// 修复前 key 是路径字面量（== dataDir），这里会直接把缺陷钉出来。
	if st.key == ds || st.key == diskResolveExisting(ds) {
		t.Fatalf("FAIL(R94 M1)：卷 key 仍是路径字面量 %q", st.key)
	}
	if !strings.HasPrefix(st.key, "unix:") {
		t.Fatalf("卷 key 应为设备号形式 unix:<dev>，得到 %q", st.key)
	}
	// 5 个内置类别 + 1 个 ExtraPaths（就是 dataDir 本身）=> 6 项归因，一项都不能丢。
	if len(st.categories) != 6 {
		t.Fatalf("逐类别归因丢失：期望 6 个类别，得到 %d 个 %v（R94 M1 的折叠）",
			len(st.categories), st.categories)
	}
	if len(st.paths) != 6 {
		t.Fatalf("逐类别 path 丢失：期望 6 条，得到 %d 条 %v", len(st.paths), st.paths)
	}
	for _, want := range []string{"data", "tasks", "transcripts", "traffic", "archives"} {
		found := false
		for _, got := range st.categories {
			if got == want {
				found = true
			}
		}
		if !found {
			t.Fatalf("类别 %q 在归因里丢失: %v", want, st.categories)
		}
	}
}

// TestF149UnixDistinctDevicesKeepDistinctKeys 反向：不同设备必须仍分属不同卷，
// 不能被"一把 key 全糊上"的过度修复掩盖。
func TestF149UnixDistinctDevicesKeepDistinctKeys(t *testing.T) {
	// / 与 t.TempDir() 在多数容器/CI 里同设备，这时用例无意义（跳过而非假失败）。
	tmp := t.TempDir()
	var a, b syscall.Stat_t
	if err := syscall.Stat("/", &a); err != nil {
		t.Skipf("stat / 失败: %v", err)
	}
	if err := syscall.Stat(tmp, &b); err != nil {
		t.Fatalf("stat %s: %v", tmp, err)
	}
	if a.Dev == b.Dev {
		t.Skipf("本机 / 与 %s 同设备（dev=%d），无法验证「不同设备不同 key」", tmp, uint64(a.Dev))
	}
	ra, err := diskProbeVolume("/")
	if err != nil {
		t.Fatalf("diskProbeVolume(/): %v", err)
	}
	rb, err := diskProbeVolume(tmp)
	if err != nil {
		t.Fatalf("diskProbeVolume(%s): %v", tmp, err)
	}
	if ra.volume == rb.volume {
		t.Fatalf("不同设备得到同一卷 key %q（dev %d vs %d）", ra.volume, uint64(a.Dev), uint64(b.Dev))
	}
	t.Logf("不同设备分别得到 %q / %q", ra.volume, rb.volume)
}

// TestF149UnixVolumeKeyStableAcrossDirectoryCreation 钉住"为什么必须是设备号"：
// 同一个物理卷上，子目录从"不存在"变为"存在"不得改变卷 key。
// 旧实现（key=路径字面量）在这里必挂：不存在时上提到父目录、存在后是子目录本身。
func TestF149UnixVolumeKeyStableAcrossDirectoryCreation(t *testing.T) {
	root := t.TempDir()
	sub := filepath.Join(root, "archives")

	before, err := diskProbeVolume(diskResolveExisting(sub))
	if err != nil {
		t.Fatalf("before: %v", err)
	}
	if err := os.MkdirAll(sub, 0o755); err != nil {
		t.Fatal(err)
	}
	after, err := diskProbeVolume(diskResolveExisting(sub))
	if err != nil {
		t.Fatalf("after: %v", err)
	}
	if before.volume != after.volume {
		t.Fatalf("同一卷的 key 因目录被创建而改变：%q → %q（旧实现的卷分裂）", before.volume, after.volume)
	}
	t.Logf("目录创建前后 key 稳定: %q", after.volume)
}

// itoaU64 避免为一个断言引入 strconv 的额外可读性负担（测试专用小工具）。
func itoaU64(v uint64) string {
	if v == 0 {
		return "0"
	}
	var buf [20]byte
	i := len(buf)
	for v > 0 {
		i--
		buf[i] = byte('0' + v%10)
		v /= 10
	}
	return string(buf[i:])
}
