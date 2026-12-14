package server

// 磁盘水位监控告警（F110）。
//
// 背景（R12/R42 实测）：生产 data/ 已达 217 GB、约 6.1 GB/天增长，其中
// data/tasks/ 占 96%，而此前既无配额也无告警。用户明确决策：
// 「只要监控告警，不要自动删除」——删除/归档策略由运维人工决定。
//
// 因此本文件（含平台实现 diskguard_windows.go / diskguard_unix.go /
// diskguard_other.go）是**只读**的：只做「这个卷还剩多少」的查询，绝不创建、
// 修改、删除、移动、归档任何文件或目录，也绝不改动任何保留策略。
//
// 为什么不遍历目录算大小：data/ 有数万个文件，整树 walk 在小时间隔下是纯浪费，
// 而且水位告警需要的只是「这个卷还剩多少」——操作系统能 O(1) 回答。所以这里按
// 「路径 → 卷」取用量：data/、data/tasks/ 等只用于确定落在哪个卷上，并作为分组
// 标签出现在告警里（同一卷上的多个类别合并成一条告警，不重复刷）。

import (
	"context"
	"encoding/json"
	"fmt"
	"log"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/Autumn-27/artex/db"
	"github.com/Autumn-27/artex/panicsafe"
)

// 配置键。全部落在 settings 表，运维可改，不需要重新编译（每轮重新读取）。
const (
	diskKeyEnabled      = "diskguard_enabled"
	diskKeyWarnPct      = "diskguard_warn_pct"
	diskKeyErrorPct     = "diskguard_error_pct"
	diskKeyCriticalPct  = "diskguard_critical_pct"
	diskKeyIntervalMin  = "diskguard_interval_min"
	diskKeyInitialDelay = "diskguard_initial_delay_sec"
	diskKeyExtraPaths   = "diskguard_paths"
	diskKeySamples      = "diskguard_samples"
	diskKeyLastCritical = "diskguard_last_critical"
)

// 水位档位。数值越大越严重，用于「升级立刻记日志」的边沿判定。
const (
	diskLevelOK       = 0
	diskLevelWarn     = 1
	diskLevelError    = 2
	diskLevelCritical = 3
)

// 采样与节流参数。这些不是「阈值」（阈值可配），而是本模块自身的节奏下限。
const (
	// 两次采样间隔小于这个值就不算增长率——分钟级抖动放大成「GB/天」没有意义。
	diskMinGrowthWindow = 3 * time.Minute
	// 同一档位的最短重复提醒间隔。默认 1 小时检查一次时，等于每次检查都提醒；
	// 若运维把间隔调到 1 分钟，也只是每小时一条，不会刷屏。
	diskAlertRenotify = time.Hour
	// 正常水位的心跳日志间隔。没有它，运维无法区分「一切正常」和「监控没在跑」。
	diskInfoHeartbeat = 6 * time.Hour
)

// diskProbeResult 是一次卷查询的结果。volume 是平台相关的卷标识（Windows 盘符、
// Unix 设备号），只在日志与需登录的 /api/stats 里出现，绝不进匿名 /api/health。
type diskProbeResult struct {
	volume string
	free   uint64 // 卷上可用字节（totalFree 语义）
	total  uint64
}

type diskCategory struct {
	Name string // 逻辑名（data/tasks/transcripts/...），可安全公开
	Path string // 绝对路径，只用于确定落在哪个卷上
}

type diskGuardConfig struct {
	Enabled      bool
	WarnPct      float64
	ErrorPct     float64
	CriticalPct  float64
	Interval     time.Duration
	InitialDelay time.Duration
	ExtraPaths   []string
}

func diskDefaultConfig() diskGuardConfig {
	return diskGuardConfig{
		Enabled:      true,
		WarnPct:      80,
		ErrorPct:     90,
		CriticalPct:  95,
		Interval:     time.Hour,
		InitialDelay: 5 * time.Minute,
	}
}

// diskVolumeState 是一个卷上一轮检查的结果。
type diskVolumeState struct {
	key        string
	categories []string
	paths      []string
	total      uint64
	free       uint64
	usedPct    float64
	// growthPerDay 为正表示在涨。hasGrowth 为 false 表示样本不足，不是「没增长」。
	growthPerDay float64
	hasGrowth    bool
	level        int
	lastAlert    time.Time
}

type diskGuardSample struct {
	TS   time.Time `json:"ts"`
	Free uint64    `json:"free"`
}

// diskGuard 周期性检查关键目录所在卷的水位并告警。构造不产生 I/O；所有工作都在
// Run 的 goroutine 里，启动路径上只多了一个 goroutine（见 server.New）。
type diskGuard struct {
	pg      *db.DB
	dataDir string

	// probe / now 可注入，便于单测断言档位与「不删文件」。生产走平台实现。
	probe func(path string) (diskProbeResult, error)
	now   func() time.Time
	// cfgOverride 仅供测试注入固定配置；为 nil 时读 settings。
	cfgOverride *diskGuardConfig

	mu          sync.Mutex
	volumes     []*diskVolumeState
	skipped     []string
	checked     time.Time
	cachedCfg   diskGuardConfig
	lastInfo    time.Time
	cfgSig      string
	cfgProblems []string

	// 以下只在 Run 的 goroutine 里访问。
	prev       map[string]diskGuardSample
	prevLoaded bool
	lastCfgErr string
}

func newDiskGuard(m *Manager) *diskGuard {
	g := &diskGuard{
		probe:     diskProbeVolume,
		now:       time.Now,
		cachedCfg: diskDefaultConfig(),
		prev:      map[string]diskGuardSample{},
	}
	if m != nil {
		g.pg = m.pg
		g.dataDir = m.dir
	}
	return g
}

// Run 循环直到 ctx 结束。由 server.New 以 goroutine 启动一次。
//
// 首次探测刻意延后（默认 5 分钟）：卷查询本身是微秒级的，但这条 goroutine 出现在
// 启动路径上，宁可与启动高峰错开，也不给 R60 记录过的 163s 启动再加一点抖动。
func (g *diskGuard) Run(ctx context.Context) {
	if g.dataDir == "" {
		// 没有数据目录就没有监控对象：不空转，也不去猜路径。
		log.Printf("[disk] 未配置数据目录，磁盘水位监控未启动")
		return
	}
	if !diskProbePlatformSupported {
		log.Printf("[disk] 当前平台不支持卷用量查询，磁盘水位监控未启动")
		return
	}
	cfg := g.loadConfig()
	if d := cfg.InitialDelay; d > 0 {
		select {
		case <-ctx.Done():
			return
		case <-time.After(d):
		}
	}
	for {
		// R218: one probe round owns no cross-round state (config is re-read every
		// round, the volume figures are re-queried, the alert de-dup lives behind its
		// own mutex), so a panic costs the round instead of stopping the disk monitor
		// for the process lifetime — a water-level alarm that silently stopped is
		// worse than one that skipped an hour.
		panicsafe.Do("diskguard", func() {
			cfg = g.loadConfig() // 每轮重读：运维改阈值/间隔无需重启
			if cfg.Enabled {
				g.check(cfg)
			}
		})
		select {
		case <-ctx.Done():
			return
		case <-time.After(cfg.Interval):
		}
	}
}

// loadConfig 读 settings 并校验；同一次配置只记一次问题，避免每小时重复刷日志。
func (g *diskGuard) loadConfig() diskGuardConfig {
	if g.cfgOverride != nil {
		return *g.cfgOverride
	}
	keys := []string{diskKeyEnabled, diskKeyWarnPct, diskKeyErrorPct, diskKeyCriticalPct,
		diskKeyIntervalMin, diskKeyInitialDelay, diskKeyExtraPaths}
	raw := map[string]string{}
	for _, k := range keys {
		raw[k] = g.settingString(k)
	}
	sig := strings.Join([]string{raw[diskKeyEnabled], raw[diskKeyWarnPct], raw[diskKeyErrorPct],
		raw[diskKeyCriticalPct], raw[diskKeyIntervalMin], raw[diskKeyInitialDelay],
		raw[diskKeyExtraPaths]}, "\x00")

	g.mu.Lock()
	if sig == g.cfgSig && g.cfgSig != "" {
		cfg := g.cachedCfg
		g.mu.Unlock()
		return cfg
	}
	g.cfgSig = sig
	g.mu.Unlock()

	cfg, problems := diskParseConfig(raw)
	g.mu.Lock()
	g.cachedCfg = cfg
	g.cfgProblems = problems
	g.mu.Unlock()
	if len(problems) > 0 {
		// ⚠ 让这条落进 warn 档（logsink.levelOf），配置写错必须看得见。
		log.Printf("[disk] ⚠ 配置有问题，该项已回退默认值: %s", strings.Join(problems, "; "))
	}
	return cfg
}

func (g *diskGuard) settingString(key string) string {
	if g.pg == nil {
		return ""
	}
	v, _, err := g.pg.GetSetting(key)
	if err != nil {
		// 读不到配置不等于配置为空：用默认值继续，但记一次日志（去重，避免每轮刷屏）。
		msg := err.Error()
		if msg != g.lastCfgErr {
			g.lastCfgErr = msg
			log.Printf("[disk] 读取配置 %s 失败，本轮用默认值: %v", key, err)
		}
		return ""
	}
	return v
}

// diskParseConfig 把 settings 的原始文本解析成配置。任何一项不合法都只影响该项
// （回退默认并记问题），不会让整个监控失效——写错一个百分号就不告警是最坏的结果。
func diskParseConfig(raw map[string]string) (diskGuardConfig, []string) {
	cfg := diskDefaultConfig()
	var problems []string

	if v := strings.TrimSpace(raw[diskKeyEnabled]); v != "" {
		cfg.Enabled = diskParseBool(v, cfg.Enabled)
	}
	pcts := []struct {
		key  string
		def  float64
		dest *float64
	}{
		{diskKeyWarnPct, cfg.WarnPct, &cfg.WarnPct},
		{diskKeyErrorPct, cfg.ErrorPct, &cfg.ErrorPct},
		{diskKeyCriticalPct, cfg.CriticalPct, &cfg.CriticalPct},
	}
	for _, p := range pcts {
		v := strings.TrimSpace(raw[p.key])
		if v == "" {
			continue
		}
		f, err := strconv.ParseFloat(v, 64)
		if err != nil || f <= 0 || f > 100 {
			problems = append(problems, fmt.Sprintf("%s=%q 不是 (0,100] 的数，用默认 %.0f", p.key, v, p.def))
			continue
		}
		*p.dest = f
	}
	// 顺序必须 warn < error < critical，否则「多档水位」退化成同一档。
	if !(cfg.WarnPct < cfg.ErrorPct && cfg.ErrorPct < cfg.CriticalPct) {
		problems = append(problems, fmt.Sprintf(
			"阈值顺序应为 warn<error<critical，得到 %.0f/%.0f/%.0f，三项全部回退默认 80/90/95",
			cfg.WarnPct, cfg.ErrorPct, cfg.CriticalPct))
		cfg.WarnPct, cfg.ErrorPct, cfg.CriticalPct = 80, 90, 95
	}
	if v := strings.TrimSpace(raw[diskKeyIntervalMin]); v != "" {
		if n, err := strconv.Atoi(v); err != nil || n < 1 || n > 1440 {
			problems = append(problems, fmt.Sprintf("%s=%q 不是 1..1440 的整数，用默认 60", diskKeyIntervalMin, v))
		} else {
			cfg.Interval = time.Duration(n) * time.Minute
		}
	}
	if v := strings.TrimSpace(raw[diskKeyInitialDelay]); v != "" {
		if n, err := strconv.Atoi(v); err != nil || n < 0 || n > 3600 {
			problems = append(problems, fmt.Sprintf("%s=%q 不是 0..3600 的整数，用默认 300", diskKeyInitialDelay, v))
		} else {
			cfg.InitialDelay = time.Duration(n) * time.Second
		}
	}
	if v := strings.TrimSpace(raw[diskKeyExtraPaths]); v != "" {
		for _, p := range strings.Split(v, ",") {
			if p = strings.TrimSpace(p); p != "" {
				cfg.ExtraPaths = append(cfg.ExtraPaths, p)
			}
		}
	}
	return cfg, problems
}

func diskParseBool(v string, def bool) bool {
	switch strings.ToLower(strings.TrimSpace(v)) {
	case "true", "1", "yes", "on", "t":
		return true
	case "false", "0", "no", "off", "f":
		return false
	}
	return def
}

// diskLevelFor 把一个已用百分比映射到档位。边界取「大于等于」：85% 配 80 阈值就该告警。
func diskLevelFor(pct float64, cfg diskGuardConfig) int {
	switch {
	case pct >= cfg.CriticalPct:
		return diskLevelCritical
	case pct >= cfg.ErrorPct:
		return diskLevelError
	case pct >= cfg.WarnPct:
		return diskLevelWarn
	}
	return diskLevelOK
}

func diskLevelName(l int) string {
	switch l {
	case diskLevelOK:
		return "ok"
	case diskLevelWarn:
		return "warn"
	case diskLevelError:
		return "error"
	case diskLevelCritical:
		return "critical"
	}
	return "unknown"
}

// categories 是监控对象清单：data/ 及其关键子目录（R12/R42 指出 data/tasks/ 占 96%），
// 加上运维在 diskguard_paths 里补的路径（PG 数据目录若不在同一卷，就补在这里——
// 应用配置里没有 PG 数据目录的位置，无法自动推断）。
func (g *diskGuard) categories(cfg diskGuardConfig) []diskCategory {
	var out []diskCategory
	if g.dataDir != "" {
		out = append(out,
			diskCategory{Name: "data", Path: g.dataDir},
			diskCategory{Name: "tasks", Path: filepath.Join(g.dataDir, "tasks")},
			diskCategory{Name: "transcripts", Path: filepath.Join(g.dataDir, "transcripts")},
			diskCategory{Name: "traffic", Path: filepath.Join(g.dataDir, "traffic")},
			diskCategory{Name: "archives", Path: filepath.Join(g.dataDir, "archives")},
		)
	}
	for _, p := range cfg.ExtraPaths {
		out = append(out, diskCategory{Name: diskCategoryNameFor(p), Path: p})
	}
	return out
}

func diskCategoryNameFor(p string) string {
	base := filepath.Base(filepath.Clean(p))
	if base == "" || base == "." || base == string(filepath.Separator) {
		return "extra"
	}
	return base
}

// diskResolveExisting 向上找到第一个存在的目录。子目录在首次运行时可能还不存在，
// 而卷查询要求路径真实存在——不存在就报错，不能让整个监控因此静默失效。
func diskResolveExisting(p string) string {
	for {
		if p == "" {
			return ""
		}
		if st, err := os.Stat(p); err == nil && st.IsDir() {
			return p
		}
		parent := filepath.Dir(p)
		if parent == p {
			return ""
		}
		p = parent
	}
}

// loadPrevSamples 在每个进程的第一次检查前，把上次进程留下的采样读回来，
// 这样重启后仍能算出「GB/天」增长率。失败就只丢增长率，不影响水位告警本身。
func (g *diskGuard) loadPrevSamples() {
	if g.prevLoaded || g.pg == nil {
		return
	}
	g.prevLoaded = true
	raw, ok, err := g.pg.GetSetting(diskKeySamples)
	if err != nil || !ok || raw == "" {
		return
	}
	var m map[string]diskGuardSample
	if err := json.Unmarshal([]byte(raw), &m); err != nil {
		return
	}
	for k, v := range m {
		g.prev[k] = v
	}
}

// check 跑一轮：探测 → 分档 → 记日志。只读，不碰任何文件。
func (g *diskGuard) check(cfg diskGuardConfig) {
	if g.probe == nil {
		g.probe = diskProbeVolume
	}
	now := g.now()
	g.loadPrevSamples()

	// 上一轮状态先取出来（用于边沿判定）。锁只包住取快照，探测与 DB 写入都不持锁：
	// /api/health 读同一把锁，不能被这轮检查卡住。
	g.mu.Lock()
	prevStates := make(map[string]*diskVolumeState, len(g.volumes))
	for _, st := range g.volumes {
		prevStates[st.key] = st
	}
	g.mu.Unlock()

	states := map[string]*diskVolumeState{}
	var order []string
	var skipped []string
	for _, cat := range g.categories(cfg) {
		dir := diskResolveExisting(cat.Path)
		if dir == "" {
			skipped = append(skipped, cat.Name)
			continue
		}
		res, err := g.probe(dir)
		if err != nil {
			// 只记逻辑类别名，不把绝对路径写进日志。
			log.Printf("[disk] ⚠ 探测类别 %s 失败（本轮跳过）: %v", cat.Name, err)
			skipped = append(skipped, cat.Name)
			continue
		}
		if res.total == 0 {
			skipped = append(skipped, cat.Name)
			continue
		}
		st := states[res.volume]
		if st == nil {
			// 必须带上首次查询到的 free：只写 total 会让 free 停在零值，而下面的
			// diskMinU64 取最小——零值会被当成「可用 0 字节」，把每个卷都报成 100%。
			st = &diskVolumeState{key: res.volume, total: res.total, free: res.free}
			if prevStates[res.volume] != nil {
				st.lastAlert = prevStates[res.volume].lastAlert
			}
			states[res.volume] = st
			order = append(order, res.volume)
		} else {
			// 同一卷被多个类别命中时取最保守（最小）的可用量：配额/限额等场景下
			// 各次查询理论上一致，但真出现差异时宁可报更紧的那个。
			st.free = diskMinU64(st.free, res.free)
		}
		st.categories = append(st.categories, cat.Name)
		st.paths = append(st.paths, dir)
	}
	sort.Strings(order)

	out := make([]*diskVolumeState, 0, len(order))
	var critical []*diskVolumeState
	for _, key := range order {
		st := states[key]
		st.usedPct = diskUsedPctOf(st.total, st.free)
		st.level = diskLevelFor(st.usedPct, cfg)
		if s, ok := g.prev[key]; ok {
			if el := now.Sub(s.TS).Hours(); el >= diskMinGrowthWindow.Hours() {
				st.growthPerDay = (float64(s.Free) - float64(st.free)) / el * 24
				st.hasGrowth = true
			}
		}
		prevLevel := diskLevelOK
		if p := prevStates[key]; p != nil {
			prevLevel = p.level
		}
		g.logVolume(st, cfg, prevLevel, now)
		if st.level >= diskLevelCritical && prevLevel < diskLevelCritical {
			critical = append(critical, st)
		}
		g.prev[key] = diskGuardSample{TS: now, Free: st.free}
		out = append(out, st)
	}

	g.mu.Lock()
	g.volumes = out
	g.skipped = skipped
	g.checked = now
	g.mu.Unlock()

	// 采样落地（进程重启后增长率仍可算）。放在锁外：DB 抖动不该阻塞健康端点。
	if g.pg != nil {
		if payload, err := json.Marshal(g.prev); err == nil {
			if err := g.pg.SetSetting(diskKeySamples, string(payload)); err != nil {
				log.Printf("[disk] 保存采样失败（下次检查重试）: %v", err)
			}
		}
	}
	// 最高档额外留一条可跨重启查的痕迹（只落 settings，不再重复出日志——上面
	// logVolume 已经出过一条同样内容的 critical 告警，重复出会让 UI/SSE 收到两条）。
	// 仅告警：这里不做任何清理动作。
	for _, st := range critical {
		if g.pg == nil {
			continue
		}
		payload, err := json.Marshal(map[string]any{
			"at": now.Format(time.RFC3339), "volume": st.key, "used_pct": st.usedPct,
			"free_bytes": st.free, "total_bytes": st.total, "categories": st.categories,
		})
		if err == nil {
			if err := g.pg.SetSetting(diskKeyLastCritical, string(payload)); err != nil {
				log.Printf("[disk] 记录最高档事件失败: %v", err)
			}
		}
	}
}

// logVolume 决定这一轮为该卷记什么日志：档位上升立刻记；同一档位按最短提醒间隔重记；
// 回落到正常时记一条恢复。文案里的 WARN/ERROR 是给 logsink.levelOf 分档用的，别删。
func (g *diskGuard) logVolume(st *diskVolumeState, cfg diskGuardConfig, prevLevel int, now time.Time) {
	detail := fmt.Sprintf("卷 %s 已用 %.1f%%（阈值 %.0f/%.0f/%.0f），剩余 %s / %s，涉及类别 %s",
		st.key, st.usedPct, cfg.WarnPct, cfg.ErrorPct, cfg.CriticalPct,
		diskHumanBytes(st.free), diskHumanBytes(st.total), strings.Join(st.categories, "/"))
	if st.hasGrowth {
		detail += fmt.Sprintf("，增长 %s/天", diskHumanBytesSigned(st.growthPerDay))
		if st.growthPerDay > 0 {
			if days := (cfg.WarnPct/100*float64(st.total) - float64(st.total-st.free)) / st.growthPerDay; days > 0 && days < 3650 {
				detail += fmt.Sprintf("，约 %.0f 天后达 %.0f%%", days, cfg.WarnPct)
			}
		}
	}

	switch st.level {
	case diskLevelOK:
		if prevLevel > diskLevelOK {
			log.Printf("[disk] 水位恢复正常：%s", detail)
			return
		}
		if now.Sub(g.lastInfo) >= diskInfoHeartbeat {
			g.lastInfo = now
			log.Printf("[disk] 水位正常：%s", detail)
		}
	default:
		renotify := cfg.Interval
		if renotify < diskAlertRenotify {
			renotify = diskAlertRenotify
		}
		if st.level == prevLevel && !st.lastAlert.IsZero() && now.Sub(st.lastAlert) < renotify {
			return
		}
		st.lastAlert = now
		switch st.level {
		case diskLevelCritical:
			// 最高档的额外痕迹在 check 里统一落库，这里只出日志。
			log.Printf("[disk] ERROR 磁盘水位最高档（%.0f%%+）：%s。仅告警，不自动删除；请人工清理 data/tasks 下过期任务。",
				cfg.CriticalPct, detail)
		case diskLevelError:
			log.Printf("[disk] ERROR 磁盘水位告警（%.0f%%+）：%s。仅告警，不自动删除；请人工清理。",
				cfg.ErrorPct, detail)
		default:
			log.Printf("[disk] WARN 磁盘水位提醒（%.0f%%+）：%s。仅告警，不自动删除。",
				cfg.WarnPct, detail)
		}
	}
}

// view 生成给端点的快照。includePaths=false 时（匿名 /api/health）只给档位、百分比与
// 字节数，卷标识和绝对路径都不出现：匿名端点不该泄露安装布局。
func (g *diskGuard) view(includePaths bool) map[string]any {
	g.mu.Lock()
	defer g.mu.Unlock()

	cfg := g.cachedCfg
	vols := make([]map[string]any, 0, len(g.volumes))
	worst := -1
	worstPct := 0.0
	for _, st := range g.volumes {
		if st.level > worst {
			worst = st.level
		}
		if st.usedPct > worstPct {
			worstPct = st.usedPct
		}
		// growth_known 必须与 growth_bytes_per_day 一起给：0 既可能是「没涨」也可能是
		// 「样本不足」，只给数字会让读的人把后者当成前者。
		v := map[string]any{
			"level":                diskLevelName(st.level),
			"used_pct":             diskRound1(st.usedPct),
			"free_bytes":           st.free,
			"total_bytes":          st.total,
			"growth_bytes_per_day": 0,
			"growth_known":         st.hasGrowth,
			"categories":           append([]string(nil), st.categories...),
		}
		if st.hasGrowth {
			v["growth_bytes_per_day"] = int64(st.growthPerDay)
		}
		if includePaths {
			v["volume"] = st.key
			v["paths"] = append([]string(nil), st.paths...)
		}
		vols = append(vols, v)
	}
	out := map[string]any{
		"enabled":            cfg.Enabled,
		"platform_supported": diskProbePlatformSupported,
		"warn_pct":           cfg.WarnPct,
		"error_pct":          cfg.ErrorPct,
		"critical_pct":       cfg.CriticalPct,
		"level":              "unknown", // 尚未检查过；不谎报 ok
		"checked_at":         "",
		"volumes":            vols,
		"used_pct":           0.0, // 最紧张的那个卷的已用百分比，供页面/告警直接取用
	}
	if !g.checked.IsZero() {
		out["checked_at"] = g.checked.Format(time.RFC3339)
		out["level"] = diskLevelName(worst)
		out["used_pct"] = diskRound1(worstPct)
	}
	if len(g.skipped) > 0 {
		out["skipped_categories"] = append([]string(nil), g.skipped...)
	}
	if len(g.cfgProblems) > 0 {
		out["config_problems"] = append([]string(nil), g.cfgProblems...)
	}
	return out
}

func diskMinU64(a, b uint64) uint64 {
	if a < b {
		return a
	}
	return b
}

// diskUsedPctOf 返回已用百分比。total 为 0（探测失败的卷）时返回 0 而不是 NaN：
// NaN 会污染比较（NaN >= x 恒 false），把「不知道」误判成「正常」。
func diskUsedPctOf(total, free uint64) float64 {
	if total == 0 {
		return 0
	}
	return float64(total-free) / float64(total) * 100
}

func diskRound1(f float64) float64 {
	return float64(int64(f*10+0.5)) / 10
}

// diskHumanBytes 自行格式化，不引入 go-humanize（它只是 go.mod 里的间接依赖，
// 直接 import 会要求改 go.mod）。
func diskHumanBytes(n uint64) string {
	const unit = 1024
	if n < unit {
		return fmt.Sprintf("%d B", n)
	}
	units := []string{"KiB", "MiB", "GiB", "TiB", "PiB"}
	v := float64(n)
	i := -1
	for v >= unit && i < len(units)-1 {
		v /= unit
		i++
	}
	return fmt.Sprintf("%.1f %s", v, units[i])
}

func diskHumanBytesSigned(v float64) string {
	if v < 0 {
		return "-" + diskHumanBytes(uint64(-v))
	}
	return "+" + diskHumanBytes(uint64(v))
}
