package server

// F110 磁盘水位监控的测试。重点证明三件事：
//  1. 档位映射正确（80/90/95 三档，边界取「大于等于」）；
//  2. 日志档位真的能被 logsink 分出来（WARN → warn、ERROR → error），否则 UI 上看不见；
//  3. **一轮检查不改动磁盘上任何东西**——用户明确要求「只要告警，不要自动删除」，
//     所以这里逐一比对检查前后的文件树快照，而不是只信注释。

import (
	"bytes"
	"fmt"
	"io/fs"
	"log"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"
)

// captureLog 收集 fn 执行期间写进标准 logger 的文本（无时间前缀，便于断言）。
// 本文件的测试都不调用 t.Parallel：它换的是进程级 log 输出，必须顺序执行。
func captureLog(t *testing.T, fn func()) string {
	t.Helper()
	var buf bytes.Buffer
	oldOut, oldFlags := log.Writer(), log.Flags()
	log.SetOutput(&buf)
	log.SetFlags(0)
	defer func() {
		log.SetOutput(oldOut)
		log.SetFlags(oldFlags)
	}()
	fn()
	return buf.String()
}

// snapshotTree 记录整棵树的路径 + 文件大小 + mtime，用来证明检查前后磁盘内容一致。
func snapshotTree(t *testing.T, root string) map[string]string {
	t.Helper()
	out := map[string]string{}
	err := filepath.WalkDir(root, func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if d.IsDir() {
			out[p] = "dir"
			return nil
		}
		info, err := d.Info()
		if err != nil {
			return err
		}
		out[p] = fmt.Sprintf("file:%d:%d", info.Size(), info.ModTime().UnixNano())
		return nil
	})
	if err != nil {
		t.Fatalf("快照 %s: %v", root, err)
	}
	return out
}

// fakeProbe 模拟一个「固定已用百分比」的卷，用来注入水位。
func fakeProbe(usedPct float64) func(string) (diskProbeResult, error) {
	return func(string) (diskProbeResult, error) {
		const total = uint64(1000)
		free := uint64(float64(total) * (100 - usedPct) / 100)
		return diskProbeResult{volume: "FAKEVOL", free: free, total: total}, nil
	}
}

func testDiskGuard(t *testing.T, dataDir string) *diskGuard {
	t.Helper()
	g := &diskGuard{
		probe: diskProbeVolume,
		now:   time.Now,
		prev:  map[string]diskGuardSample{},
		cachedCfg: diskGuardConfig{
			Enabled: true, WarnPct: 80, ErrorPct: 90, CriticalPct: 95,
			Interval: time.Hour,
		},
	}
	g.dataDir = dataDir
	return g
}

func TestF110DiskLevelBoundaries(t *testing.T) {
	cfg := diskDefaultConfig()
	cases := []struct {
		pct  float64
		want int
	}{
		{0, diskLevelOK}, {79.9, diskLevelOK},
		{80, diskLevelWarn}, {89.9, diskLevelWarn},
		{90, diskLevelError}, {94.9, diskLevelError},
		{95, diskLevelCritical}, {100, diskLevelCritical},
	}
	for _, c := range cases {
		if got := diskLevelFor(c.pct, cfg); got != c.want {
			t.Errorf("diskLevelFor(%.1f) = %d, 期望 %d", c.pct, got, c.want)
		}
	}
}

func TestF110DiskParseConfigRejectsBadValues(t *testing.T) {
	// 非法值必须只回退该项，不能让整块监控失效（一项写错就不告警是最坏结果）。
	cfg, problems := diskParseConfig(map[string]string{
		diskKeyWarnPct:     "abc",
		diskKeyErrorPct:    "150",
		diskKeyIntervalMin: "0",
	})
	if cfg.WarnPct != 80 || cfg.ErrorPct != 90 || cfg.Interval != time.Hour {
		t.Errorf("非法值未回退默认: %+v", cfg)
	}
	if len(problems) != 3 {
		t.Errorf("应记录 3 条配置问题，得到 %d: %v", len(problems), problems)
	}

	// 阈值顺序颠倒会让「多档水位」退化成同一档，必须整体回退。
	cfg, problems = diskParseConfig(map[string]string{
		diskKeyWarnPct: "95", diskKeyErrorPct: "90", diskKeyCriticalPct: "80",
	})
	if cfg.WarnPct != 80 || cfg.ErrorPct != 90 || cfg.CriticalPct != 95 {
		t.Errorf("顺序错误未回退: %+v", cfg)
	}
	if len(problems) == 0 {
		t.Error("顺序错误未记录问题")
	}

	// 合法值按原样生效。
	cfg, problems = diskParseConfig(map[string]string{
		diskKeyWarnPct: "70", diskKeyErrorPct: "85", diskKeyCriticalPct: "92",
		diskKeyIntervalMin: "30", diskKeyExtraPaths: "D:\\pgdata, E:\\other",
	})
	if cfg.WarnPct != 70 || cfg.ErrorPct != 85 || cfg.CriticalPct != 92 ||
		cfg.Interval != 30*time.Minute || len(cfg.ExtraPaths) != 2 {
		t.Errorf("合法值未生效: %+v", cfg)
	}
	if len(problems) != 0 {
		t.Errorf("合法值被误判: %v", problems)
	}
}

// TestF110DiskGuardEscalatesAndThrottles 断言：档位随用量上升而升级、每档的日志等级
// 是 logsink 能认出来的（UI 可见），同一档位不刷屏。
func TestF110DiskGuardEscalatesAndThrottles(t *testing.T) {
	dir := t.TempDir()
	if err := os.MkdirAll(filepath.Join(dir, "tasks"), 0o755); err != nil {
		t.Fatal(err)
	}
	g := testDiskGuard(t, dir)
	cfg := diskDefaultConfig()
	cfg.Interval = time.Hour

	step := func(pct float64) string {
		g.probe = fakeProbe(pct)
		return captureLog(t, func() { g.check(cfg) })
	}

	out := step(81)
	if !strings.Contains(out, "[disk] WARN") {
		t.Errorf("81%% 应出 WARN 日志，得到:\n%s", out)
	}
	if lv := levelOf(strings.TrimSpace(out)); lv != "warn" {
		t.Errorf("81%% 的日志被 logsink 判为 %q，期望 warn（UI 上看不见等于没告警）", lv)
	}

	// 升级到 90%+ 必须立刻可见，不被 renotify 节流压住。
	out = step(91)
	if !strings.Contains(out, "[disk] ERROR") {
		t.Errorf("91%% 应出 ERROR 日志，得到:\n%s", out)
	}
	if lv := levelOf(strings.TrimSpace(out)); lv != "error" {
		t.Errorf("91%% 的日志被 logsink 判为 %q，期望 error", lv)
	}

	// 同一档位重复检查：1 小时静默期内不得重复刷。
	out = step(91.5)
	if strings.Contains(out, "[disk]") {
		t.Errorf("同档位重复检查不应刷日志，得到:\n%s", out)
	}

	// 再升一档：又是新档位，立刻可见（且只出一条，最高档不重复出日志）。
	out = step(96)
	if !strings.Contains(out, "[disk] ERROR") || !strings.Contains(out, "最高档") {
		t.Errorf("96%% 应出最高档日志，得到:\n%s", out)
	}
	if n := strings.Count(out, "[disk]"); n != 1 {
		t.Errorf("最高档应只出一条日志，得到 %d 条:\n%s", n, out)
	}

	// 回落：必须有一条恢复日志，否则运维无法判断已缓解。
	out = step(50)
	if !strings.Contains(out, "恢复正常") {
		t.Errorf("回落到正常应出恢复日志，得到:\n%s", out)
	}

	// 日志里不得出现绝对路径（路径只允许出现在需登录的 /api/stats）。
	if strings.Contains(out, dir) {
		t.Errorf("日志泄露了绝对路径 %s:\n%s", dir, out)
	}
}

// TestF110DiskGuardNeverTouchesDisk 是「只告警，不删除」的硬证据：检查前后整棵树的
// 路径/大小/mtime 完全一致。
func TestF110DiskGuardNeverTouchesDisk(t *testing.T) {
	if !diskProbePlatformSupported {
		t.Skip("当前平台无卷用量查询实现")
	}
	dir := t.TempDir()
	// 造出与生产同构的目录：data/tasks/<id>/... 含多层文件。
	nested := filepath.Join(dir, "tasks", "task-1", "sub", "deep")
	if err := os.MkdirAll(nested, 0o755); err != nil {
		t.Fatal(err)
	}
	for _, p := range []string{
		filepath.Join(dir, "tasks", "task-1", "evidence.txt"),
		filepath.Join(nested, "artifact.bin"),
		filepath.Join(dir, "keep.txt"),
	} {
		if err := os.WriteFile(p, []byte("evidence-must-survive"), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	before := snapshotTree(t, dir)

	g := testDiskGuard(t, dir)
	// 真实平台探测（不是假探针）：证明真实实现本身也不写盘。
	captureLog(t, func() { g.check(diskDefaultConfig()) })

	if after := snapshotTree(t, dir); !reflect.DeepEqual(before, after) {
		t.Errorf("检查改动了磁盘内容\nbefore=%v\nafter=%v", before, after)
	}
}

// TestF110DiskGuardDoesNotCreateDirectories 断言监控不会因为子目录缺失就把它建出来。
func TestF110DiskGuardDoesNotCreateDirectories(t *testing.T) {
	parent := t.TempDir()
	missing := filepath.Join(parent, "data-not-yet-created")
	g := testDiskGuard(t, missing)
	g.probe = fakeProbe(85)
	captureLog(t, func() { g.check(diskDefaultConfig()) })

	if _, err := os.Stat(missing); !os.IsNotExist(err) {
		t.Errorf("监控不应创建目录 %s（stat err=%v）", missing, err)
	}
	entries, err := os.ReadDir(parent)
	if err != nil {
		t.Fatal(err)
	}
	if len(entries) != 0 {
		t.Errorf("监控不应在父目录留下任何东西，得到 %d 项", len(entries))
	}
}

// TestF110DiskViewHidesPathsFromAnonymousHealth 断言匿名 /api/health 用的视图不含卷标识
// 与绝对路径，而未检查过时不得谎报 ok。
func TestF110DiskViewHidesPathsFromAnonymousHealth(t *testing.T) {
	dir := t.TempDir()
	g := testDiskGuard(t, dir)

	v := g.view(false)
	if v["level"] != "unknown" {
		t.Errorf("尚未检查时 level 应为 unknown，得到 %v", v["level"])
	}
	if _, ok := v["volumes"].([]map[string]any); !ok {
		t.Fatalf("volumes 类型不对: %T", v["volumes"])
	}

	g.probe = fakeProbe(96)
	captureLog(t, func() { g.check(diskDefaultConfig()) })

	pub := g.view(false)
	if pub["level"] != "critical" {
		t.Errorf("96%% 时 level 应为 critical，得到 %v", pub["level"])
	}
	if _, ok := pub["volume"]; ok {
		t.Error("匿名视图不应含 volume 字段")
	}
	for _, vol := range pub["volumes"].([]map[string]any) {
		if _, ok := vol["volume"]; ok {
			t.Error("匿名视图的卷条目不应含 volume")
		}
		if _, ok := vol["paths"]; ok {
			t.Error("匿名视图的卷条目不应含 paths")
		}
	}
	// 公开部分仍需有可用于告警展示的信息。
	if _, ok := pub["used_pct"]; !ok {
		t.Error("匿名视图应给出 used_pct")
	}

	priv := g.view(true)
	vols := priv["volumes"].([]map[string]any)
	if len(vols) != 1 {
		t.Fatalf("期望 1 个卷，得到 %d", len(vols))
	}
	if vols[0]["volume"] != "FAKEVOL" {
		t.Errorf("需登录视图应含卷标识，得到 %v", vols[0]["volume"])
	}
	if paths, ok := vols[0]["paths"].([]string); !ok || len(paths) == 0 {
		t.Errorf("需登录视图应含路径，得到 %v", vols[0]["paths"])
	}
}

// TestF110DiskViewWithoutDataDir 断言没有数据目录时视图仍然可用（空卷列表），不 panic。
func TestF110DiskViewWithoutDataDir(t *testing.T) {
	g := &diskGuard{probe: diskProbeVolume, now: time.Now, prev: map[string]diskGuardSample{},
		cachedCfg: diskDefaultConfig()}
	v := g.view(true)
	if v["level"] != "unknown" {
		t.Errorf("无数据目录时应为 unknown，得到 %v", v["level"])
	}
	if n := len(v["volumes"].([]map[string]any)); n != 0 {
		t.Errorf("无数据目录时不应有卷，得到 %d", n)
	}
}

// TestF110DiskLabelRedaction 断言探测失败时日志只出现逻辑类别名，不出现路径。
func TestF110DiskLabelRedaction(t *testing.T) {
	dir := t.TempDir()
	g := testDiskGuard(t, dir)
	g.probe = func(string) (diskProbeResult, error) {
		return diskProbeResult{}, os.ErrPermission
	}
	out := captureLog(t, func() { g.check(diskDefaultConfig()) })
	if !strings.Contains(out, "探测类别") {
		t.Errorf("探测失败应有日志，得到:\n%s", out)
	}
	if strings.Contains(out, dir) {
		t.Errorf("探测失败日志泄露路径 %s:\n%s", dir, out)
	}
}
