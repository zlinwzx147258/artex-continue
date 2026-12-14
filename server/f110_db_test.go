package server

// F110 隔离库真实运行：用真实 PG（artex_f110_test，schema 自动迁移）+ 真实卷探测
// 起一个 Server，把磁盘监控的完整链路跑通（settings 读配置 → 探测 → 分档 → 日志 →
// 端点字段 → 采样落库）。
//
// 本文件只在 ARTEX_PG_DSN 指向隔离库时做实际工作；DSN 未设置时整组跳过（与既有
// 测试的约定一致，见 f2_testsupport_test.go）。
//
// 运行：
//   ARTEX_PG_DSN="postgres://artex:<PGPASSWORD>@127.0.0.1:5432/artex_f110_test?sslmode=disable" \
//     go test ./server/ -run TestF110WithDB -count=1 -v

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/Autumn-27/artex/agent"
	pgdb "github.com/Autumn-27/artex/db"
)

// f110OpenDB 连到隔离库；DSN 未设或连不上就跳过（不改动既有测试的成败）。
func f110OpenDB(t *testing.T) *pgdb.DB {
	t.Helper()
	dsn := os.Getenv("ARTEX_PG_DSN")
	if dsn == "" {
		t.Skip("ARTEX_PG_DSN 未设置（隔离库 artex_f110_test），跳过")
	}
	if !strings.Contains(dsn, "artex_f110") {
		// 刻意用 Skip 而不是 Fatal：协作约定里全组共用 artex_fork_test，别人跑全量套件时
		// 这里的 DSN 不是本组的隔离库。本组测试会往 settings 写阈值/采样，绝不能污染
		// 共用库，但也不该因此把别人的测试判失败。
		t.Skipf("DSN 未指向本组专用隔离库 artex_f110_test（现在是 %s），跳过以免污染共用测试库",
			f110DSNMask(dsn))
	}
	d, err := pgdb.Open(dsn)
	if err != nil {
		f169DBUnavailable(t, err)
	}
	t.Cleanup(func() { d.Close() })
	return d
}

// f110DSNMask 把 DSN 里的口令替换掉再用于日志/报错——口令绝不进测试输出。
func f110DSNMask(dsn string) string {
	if i := strings.Index(dsn, "://"); i >= 0 {
		rest := dsn[i+3:]
		if at := strings.Index(rest, "@"); at >= 0 {
			if colon := strings.Index(rest[:at], ":"); colon >= 0 {
				return dsn[:i+3] + rest[:colon] + ":<PGPASSWORD>" + rest[at:]
			}
		}
	}
	return dsn
}

// TestF110WithDBConfigFromSettings 断言阈值/间隔真的从 settings 表读、改了立刻生效。
func TestF110WithDBConfigFromSettings(t *testing.T) {
	d := f110OpenDB(t)
	ctx := context.Background()
	// 库里可能残留上一次运行的值，先清成已知状态。
	for _, k := range []string{diskKeyEnabled, diskKeyWarnPct, diskKeyErrorPct,
		diskKeyCriticalPct, diskKeyIntervalMin, diskKeyInitialDelay, diskKeySamples} {
		if _, err := d.Exec(`DELETE FROM settings WHERE key=$1`, k); err != nil {
			t.Fatalf("清理 %s: %v", k, err)
		}
	}
	_ = ctx

	root := t.TempDir()
	for _, sub := range []string{"tasks", "transcripts"} {
		if err := os.MkdirAll(filepath.Join(root, sub), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	evidence := filepath.Join(root, "tasks", "keep.txt")
	if err := os.WriteFile(evidence, []byte("must-survive"), 0o644); err != nil {
		t.Fatal(err)
	}

	g := &diskGuard{pg: d, dataDir: root, probe: diskProbeVolume, now: time.Now,
		prev: map[string]diskGuardSample{}}

	// 默认（settings 无键）：80/90/95、1 小时。
	cfg := g.loadConfig()
	if !cfg.Enabled || cfg.WarnPct != 80 || cfg.ErrorPct != 90 || cfg.CriticalPct != 95 ||
		cfg.Interval != time.Hour {
		t.Fatalf("默认配置不符: %+v", cfg)
	}

	// 写入自定义阈值 → 必须立刻生效（无需重启）。
	for k, v := range map[string]string{
		diskKeyWarnPct: "50", diskKeyErrorPct: "60", diskKeyCriticalPct: "70",
		diskKeyIntervalMin: "15", diskKeyExtraPaths: "C:\\",
	} {
		if err := d.SetSetting(k, v); err != nil {
			t.Fatalf("写设置 %s: %v", k, err)
		}
	}
	cfg = g.loadConfig()
	if cfg.WarnPct != 50 || cfg.ErrorPct != 60 || cfg.CriticalPct != 70 ||
		cfg.Interval != 15*time.Minute || len(cfg.ExtraPaths) != 1 {
		t.Fatalf("settings 未生效: %+v", cfg)
	}
	t.Logf("settings 生效: 阈值 %.0f/%.0f/%.0f，间隔 %v，额外路径 %v",
		cfg.WarnPct, cfg.ErrorPct, cfg.CriticalPct, cfg.Interval, cfg.ExtraPaths)

	// 用 50% 这一档跑一轮：本机 C: 已用远高于 50%，必然进告警档 → 日志与端点都要有。
	out := captureLog(t, func() { g.check(cfg) })
	if !strings.Contains(out, "[disk]") {
		t.Fatalf("真实探测未产生磁盘日志:\n%s", out)
	}
	t.Logf("真实运行日志:\n%s", strings.TrimRight(out, "\n"))

	view := g.view(true)
	if view["level"] == "unknown" {
		t.Errorf("跑过一轮后 level 不该是 unknown: %v", view)
	}
	t.Logf("真实 /api/stats disk 字段 = %s", string(mustJSON(view)))

	// 采样必须落库（重启后仍能算增长率）。
	raw, ok, err := d.GetSetting(diskKeySamples)
	if err != nil || !ok || raw == "" {
		t.Errorf("采样未落库: ok=%v err=%v raw=%q", ok, err, raw)
	} else {
		var m map[string]diskGuardSample
		if err := json.Unmarshal([]byte(raw), &m); err != nil {
			t.Errorf("采样不是合法 JSON: %v (%q)", err, raw)
		} else if len(m) == 0 {
			t.Errorf("采样为空: %q", raw)
		} else {
			t.Logf("采样落库: %s", raw)
		}
	}

	// 「只告警，不删除」：证据文件必须还在、内容不变。
	b, err := os.ReadFile(evidence)
	if err != nil {
		t.Fatalf("证据文件被删了: %v", err)
	}
	if string(b) != "must-survive" {
		t.Errorf("证据文件被改: %q", string(b))
	}
}

// TestF110WithDBStartupCost 用真实 Server 测量「挂载磁盘监控」的启动开销：
// 计时的是 server.New 的同步部分（磁盘监控的 goroutine 启动 + 构造），
// 断言它远小于 1 秒 —— 证明它没有给启动路径加可观测的成本。
func TestF110WithDBStartupCost(t *testing.T) {
	d := f110OpenDB(t)
	root := t.TempDir()
	if err := os.MkdirAll(filepath.Join(root, "tasks"), 0o755); err != nil {
		t.Fatal(err)
	}

	// 仅构造 diskGuard + 启动 goroutine，模拟 server.New 里那一行 go s.disk.Run()。
	start := time.Now()
	m := &Manager{pg: d, dir: root, tasks: map[string]*Task{}}
	g := newDiskGuard(m)
	ctx, cancel := context.WithCancel(context.Background())
	go g.Run(ctx)
	elapsed := time.Since(start)
	cancel()

	if elapsed > 500*time.Millisecond {
		t.Fatalf("挂载磁盘监控耗时 %v，过慢（启动路径必须近乎零成本）", elapsed)
	}
	t.Logf("挂载磁盘监控（构造 + 启动 goroutine，不含首探延时）耗时 %v", elapsed)
}

// TestF110WithDBRealServerHealth 用真实 PG 起一个完整 Server，确认 /api/health
// 在真实服务里带出 disk 字段且不泄露路径。
func TestF110WithDBRealServerHealth(t *testing.T) {
	d := f110OpenDB(t)
	root := t.TempDir()
	for _, sub := range []string{"tasks", "transcripts"} {
		if err := os.MkdirAll(filepath.Join(root, sub), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	m := &Manager{pg: d, dir: root, tasks: map[string]*Task{}}
	s := &Server{ctx: ctx, m: m, chatBusy: map[string]bool{},
		chatCancel: map[string]context.CancelCauseFunc{}, triggerQ: map[string][]triggeredRun{},
		triggerActive: map[string]int{}, triggerCfg: map[string]triggerBehavior{},
		profChatAgents: map[int64]*agent.ChatAgent{}, provByProfile: map[int64]*provEntry{},
		taskAgents: map[string]*taskAgentBundle{}, archiveWake: make(chan struct{}, 1)}
	s.disk = newDiskGuard(m)

	cfg := s.disk.loadConfig()
	captureLog(t, func() { s.disk.check(cfg) })

	rec := httptest.NewRecorder()
	s.Handler().ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/api/health", nil))
	if rec.Code != 200 {
		t.Fatalf("/api/health = %d", rec.Code)
	}
	var v map[string]any
	if err := json.Unmarshal(rec.Body.Bytes(), &v); err != nil {
		t.Fatalf("health 非 JSON: %v", err)
	}
	dk, ok := v["disk"].(map[string]any)
	if !ok {
		t.Fatalf("health 缺 disk: %s", rec.Body.String())
	}
	if dk["level"] == "unknown" {
		t.Errorf("真实跑过一轮后 level 不该 unknown: %v", dk)
	}
	if _, bad := dk["volume"]; bad {
		t.Error("匿名 health 泄露 volume")
	}
	if strings.Contains(rec.Body.String(), root) {
		t.Errorf("匿名 health 泄露绝对路径: %s", rec.Body.String())
	}
	t.Logf("真实 Server 的 /api/health = %s", rec.Body.String())

	fmt.Fprintln(os.Stderr, "[f110] 真实 Server health disk 字段:", string(mustJSON(dk)))
}
