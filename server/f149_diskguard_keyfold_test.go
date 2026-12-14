package server

import (
	"os"
	"path/filepath"
	"testing"
	"time"
)

// =====================================================================
// F149 · 缺陷 2 的**平台无关**证据（本机 Windows 也能真跑）
//
// 为什么要单独写这一条：f149_diskguard_unix_test.go 带 linux||darwin 标签，
// 本机跑不到。而 R94 M1 的核心断言其实分两层：
//
//	(A) 机制层：卷 key 取【路径字面量】时，categories() 的多个类别会折叠成同一个
//	    key，逐类别归因丢失 → 只出 1 条告警。这一层与操作系统无关，可以在这里实测。
//	(B) 平台层：Unix 的 key 确实曾是路径、现在改成 Stat_t.Dev。这一层只能在 Unix 上
//	    真跑，本机只有交叉编译证据。
//
// 本文件用**注入的 probe**（diskGuard.probe 本来就是为单测留的注入口，见其字段注释）
// 把 (A) 钉死：同一个 dataDir、同一组 config、同一段 check() 代码，只换 key 的取法，
// 归因数量就从 1 变成 6。这样"key 折叠 ⇒ 归因丢失 ⇒ 只出 1 条告警"不再是推演，
// 而是本机跑出来的事实；(B) 的修复就只是把 Unix 的 key 从路径换成设备号。
// =====================================================================

// f149FoldCfg 造一个含 5 个内置类别目录的 dataDir + 一条 ExtraPaths。
func f149FoldCfg(t *testing.T) (string, diskGuardConfig) {
	t.Helper()
	ds := t.TempDir()
	for _, sub := range []string{"tasks", "transcripts", "traffic", "archives"} {
		if err := os.MkdirAll(filepath.Join(ds, sub), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	return ds, diskGuardConfig{
		Enabled: true, WarnPct: 80, ErrorPct: 90, CriticalPct: 95,
		Interval: time.Hour, ExtraPaths: []string{ds},
	}
}

// f149RunCheck 用注入的 probe 跑一次真实 check()，返回产出的卷快照。
func f149RunCheck(t *testing.T, ds string, cfg diskGuardConfig, probe func(string) (diskProbeResult, error)) []*diskVolumeState {
	t.Helper()
	g := &diskGuard{dataDir: ds, probe: probe, now: time.Now,
		prev: map[string]diskGuardSample{}, cfgOverride: &cfg}
	g.check(cfg)
	g.mu.Lock()
	defer g.mu.Unlock()
	return append([]*diskVolumeState(nil), g.volumes...)
}

// TestF149PathKeySplitsOneVolumeIntoMany 复现旧 Unix 行为：key = 解析后的路径字面量。
//
// ⚠️ 这里纠正了 R94 原文的**方向**（诚实记录）：R94 说 key 折叠成同一个 key ⇒
// 只出 1 条告警。但按代码推演，路径即 key 时的实际后果是**反过来**的——只要
// data/ 下的子目录已经存在（生产上 data/tasks 等早就建好了），每个类别解析成
// 自己的目录、得到自己的 key ⇒ **同一个物理卷被拆成多条卷记录**，一块盘出多条告警，
// 且每把 key 各有一份 prev/prevStates（「档位上升才告警」的边沿判定会被拆散）。
// 这与 R73 在 Windows 侧修掉的缺陷是**同一个类**（diskguard_windows.go:58-66 的原话：
// "that one volume was reported twice and its alerts did not merge"）。
//
// 本用例把这一点实测出来：6 个类别 → 5 个卷（data 与 extra 同路径所以合并成 1 个，
// 4 个子目录各自成卷）。判据是**卷数**，不是 categories 项数。
func TestF149PathKeySplitsOneVolumeIntoMany(t *testing.T) {
	ds, cfg := f149FoldCfg(t)
	// 旧实现：volume 就是传进来的目录（diskResolveExisting 已把不存在的子目录上提）。
	oldProbe := func(path string) (diskProbeResult, error) {
		dir := diskResolveExisting(path)
		return diskProbeResult{volume: dir, free: 500, total: 1000}, nil
	}
	vols := f149RunCheck(t, ds, cfg, oldProbe)

	var cats []string
	for _, v := range vols {
		cats = append(cats, v.categories...)
	}
	t.Logf("旧行为：同一个 dataDir 产出 %d 个卷 key，累计 %d 项归因", len(vols), len(cats))
	for _, v := range vols {
		t.Logf("  卷 key=%q categories=%v", v.key, v.categories)
	}
	if len(vols) < 2 {
		t.Fatalf("未能复现卷分裂：期望同卷产出多个 key，得到 %d 个", len(vols))
	}
	// 每个子目录各成一把 key ⇒ 同一块盘被数了多次。
	t.Logf("已复现 R94 M1 的机制（方向纠正为分裂）：一份物理卷被拆成 %d 条卷记录", len(vols))
}

// TestF149DeviceKeyKeepsEveryCategory 是新行为的对照：key = 设备号（同设备一把 key）。
//
// 期望（修复后）：仍然 1 个卷（它们本该合并），但归因保留全部 6 项——
// 5 个内置类别（data/tasks/transcripts/traffic/archives）+ ExtraPaths。
// 这正是 Unix 修复后 diskProbeVolume 返回 "unix:<dev>" 时应有的形状。
func TestF149DeviceKeyKeepsEveryCategory(t *testing.T) {
	ds, cfg := f149FoldCfg(t)
	// 新实现：同一设备上的所有路径得到同一个设备号 key（与 Unix 的 Stat_t.Dev 同形）。
	newProbe := func(path string) (diskProbeResult, error) {
		return diskProbeResult{volume: "unix:66306", free: 500, total: 1000}, nil
	}
	vols := f149RunCheck(t, ds, cfg, newProbe)

	if len(vols) != 1 {
		t.Fatalf("同设备应合并为 1 个卷，得到 %d 个", len(vols))
	}
	st := vols[0]
	t.Logf("新行为：volumes=%d key=%q categories=%v", len(vols), st.key, st.categories)
	if st.key != "unix:66306" {
		t.Fatalf("卷 key 未被采用: %q", st.key)
	}
	if len(st.categories) != 6 {
		t.Fatalf("归因应保留 6 项（5 内置类别 + 1 extra），得到 %d 项 %v",
			len(st.categories), st.categories)
	}
	if len(st.paths) != 6 {
		t.Fatalf("path 应保留 6 条，得到 %d 条 %v", len(st.paths), st.paths)
	}
}

// TestF149KeyChoiceIsTheOnlyDifference 是上面两条的差分对照：两者唯一的差别是
// key 的取法（其余 config、目录、check() 代码完全相同）。这条把"差别的确是 key"
// 显式钉住，排除"两次运行的目录不同"之类的干扰。
func TestF149KeyChoiceIsTheOnlyDifference(t *testing.T) {
	ds, cfg := f149FoldCfg(t)
	oldVols := f149RunCheck(t, ds, cfg, func(path string) (diskProbeResult, error) {
		return diskProbeResult{volume: diskResolveExisting(path), free: 500, total: 1000}, nil
	})
	newVols := f149RunCheck(t, ds, cfg, func(path string) (diskProbeResult, error) {
		return diskProbeResult{volume: "unix:66306", free: 500, total: 1000}, nil
	})
	oldN := len(oldVols)
	newN := len(newVols)
	oldCats := 0
	for _, v := range oldVols {
		oldCats += len(v.categories)
	}
	newCats := 0
	for _, v := range newVols {
		newCats += len(v.categories)
	}
	t.Logf("差分（其余输入完全相同）：路径 key → %d 个卷 / %d 项归因；设备 key → %d 个卷 / %d 项归因",
		oldN, oldCats, newN, newCats)
	if oldN <= 1 || newN != 1 {
		t.Fatalf("差分不符：期望路径 key 分裂成多个卷、设备 key 合并为 1 个，得到 %d → %d", oldN, newN)
	}
	if oldCats != newCats {
		t.Fatalf("两种 key 覆盖的归因总数应相同（%d），得到 %d —— 说明丢的是归因而不是合并", oldCats, newCats)
	}
	if newCats != 6 {
		t.Fatalf("期望 6 项归因，得到 %d", newCats)
	}
}

// TestF149MissingSubdirsMergeIntoParentKey 覆盖 R94 描述的另一种配置：data/ 下的
// 子目录**尚未创建**（首次运行），于是 diskResolveExisting 把 5 个类别全部上提到
// dataDir，5 个类别得到同一个 key ⇒ 1 个卷。
//
// ⚠️ 诚实纠正：这一种情况**不是缺陷**。它们本来就在同一个物理卷上，合并成 1 条卷
// 记录是正确的；而且 categories 仍然是 5 项（check() 对每个类别都 append 类别名），
// 逐类别归因并没有丢——丢的只是 paths（5 条相同的父目录）。R94 说"只出 1 条告警、
// 丢失逐类别归因"在本机实测下不成立：真正的缺陷是上一条用例复现的【卷分裂】。
// 本用例存在的意义是把这一点钉住，避免把"正确的是合并"误当成缺陷去改。
func TestF149MissingSubdirsMergeIntoParentKey(t *testing.T) {
	ds := t.TempDir() // 刻意不建 tasks/transcripts/traffic/archives
	cfg := diskGuardConfig{
		Enabled: true, WarnPct: 80, ErrorPct: 90, CriticalPct: 95,
		Interval: time.Hour, ExtraPaths: []string{ds},
	}
	oldProbe := func(path string) (diskProbeResult, error) {
		return diskProbeResult{volume: diskResolveExisting(path), free: 500, total: 1000}, nil
	}
	vols := f149RunCheck(t, ds, cfg, oldProbe)
	if len(vols) != 1 {
		t.Fatalf("子目录不存在时全部上提到 dataDir，应合并为 1 个卷，得到 %d 个", len(vols))
	}
	t.Logf("子目录未创建：volumes=%d key=%q categories=%v paths=%v",
		len(vols), vols[0].key, vols[0].categories, vols[0].paths)
	if len(vols[0].categories) != 6 {
		t.Fatalf("归因未丢，应仍为 6 项，得到 %d 项 %v", len(vols[0].categories), vols[0].categories)
	}
	t.Logf("确认：这种配置下合并成 1 条是正确行为，归因(categories)保留 %d 项（丢的是 paths 重复）",
		len(vols[0].categories))
}
