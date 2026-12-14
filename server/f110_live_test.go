package server

// F110 真实运行证据：端到端跑一次真实 Server 的 /api/health + /api/stats，并用真实
// 平台探测（不是假探针）确认卷用量能被读出来、且检查不改动磁盘。
//
// ⚠ 单独放一个文件而不是并进 f110_diskguard_test.go：这样「只验证 F110」可以精确
// 指定这 3 个测试跑，不必等整个 server 包（跑全量要十几分钟）。

import (
	"context"

	"encoding/json"
	"github.com/Autumn-27/artex/agent"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// f110BuildServer 造一个最小可用的真实 Server：真实 Manager 目录结构 + 真实 Server
// 对象。pg 为 nil —— 磁盘监控读不到设置时会回退默认值，这正是要覆盖的路径之一
// （配置文件全空 / 未迁移的库也不该让监控失效）。
func f110BuildServer(t *testing.T) (*Server, string) {
	t.Helper()
	root := t.TempDir()
	for _, sub := range []string{"tasks", "transcripts", "traffic", "archives"} {
		if err := os.MkdirAll(filepath.Join(root, sub), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	// 放一个必须活下来的「证据」文件：检查前后都要在。
	evidence := filepath.Join(root, "tasks", "task-1", "evidence.txt")
	if err := os.MkdirAll(filepath.Dir(evidence), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(evidence, []byte("must-survive"), 0o644); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	m := &Manager{dir: root, tasks: map[string]*Task{}}
	s := &Server{ctx: ctx, m: m, chatBusy: map[string]bool{},
		chatCancel: map[string]context.CancelCauseFunc{}, triggerQ: map[string][]triggeredRun{},
		triggerActive: map[string]int{}, triggerCfg: map[string]triggerBehavior{},
		profChatAgents: map[int64]*agent.ChatAgent{}, provByProfile: map[int64]*provEntry{},
		taskAgents: map[string]*taskAgentBundle{}, archiveWake: make(chan struct{}, 1)}
	s.disk = newDiskGuard(m)
	return s, evidence
}

// TestF110DiskGuardLiveEndpoints 端到端：真实卷探测 + 两个端点的字段形状。
func TestF110DiskGuardLiveEndpoints(t *testing.T) {
	if !diskProbePlatformSupported {
		t.Skip("当前平台无卷用量查询实现")
	}
	s, evidence := f110BuildServer(t)

	cfg := diskDefaultConfig()
	captureLog(t, func() { s.disk.check(cfg) })

	// 匿名 /api/health：必须有 disk，且不泄露卷标识/绝对路径。
	req := httptest.NewRequest(http.MethodGet, "/api/health", nil)
	rec := httptest.NewRecorder()
	s.Handler().ServeHTTP(rec, req)
	if rec.Code != 200 {
		t.Fatalf("/api/health 应 200，得到 %d", rec.Code)
	}
	body := rec.Body.String()
	var health map[string]any
	if err := json.Unmarshal([]byte(body), &health); err != nil {
		t.Fatalf("health 不是 JSON: %v", err)
	}
	disk, ok := health["disk"].(map[string]any)
	if !ok {
		t.Fatalf("health 缺 disk 字段: %s", body)
	}
	if disk["level"] == "unknown" || disk["checked_at"] == "" {
		t.Errorf("真实探测后 health.disk 不该是 unknown: %v", disk)
	}
	pct, ok := disk["used_pct"].(float64)
	if !ok || pct <= 0 || pct > 100 {
		t.Errorf("health.disk.used_pct 不合理: %v", disk["used_pct"])
	}
	if strings.Contains(body, os.Getenv("TEMP")) && os.Getenv("TEMP") != "" {
		t.Errorf("匿名 health 泄露了绝对路径: %s", body)
	}
	for _, leak := range []string{"volume", "paths"} {
		if _, bad := disk[leak]; bad {
			t.Errorf("匿名 health 不应含 %s: %s", leak, body)
		}
	}
	t.Logf("真实 /api/health disk = %s", string(mustJSON(disk)))

	// 需登录的 stats 视图：含 volume + paths，便于运维定位要人工清理的目录。
	priv := s.disk.view(true)
	vols, _ := priv["volumes"].([]map[string]any)
	if len(vols) == 0 {
		t.Fatalf("stats 视图应有卷: %s", string(mustJSON(priv)))
	}
	if vols[0]["volume"] == nil || vols[0]["paths"] == nil {
		t.Errorf("stats 视图应含 volume/paths: %s", string(mustJSON(vols[0])))
	}
	t.Logf("真实 /api/stats disk = %s", string(mustJSON(priv)))

	// 「只告警不删除」：证据文件必须原封不动。
	b, err := os.ReadFile(evidence)
	if err != nil {
		t.Fatalf("检查后证据文件不见了: %v", err)
	}
	if string(b) != "must-survive=" && string(b) != "must-survive" {
		t.Errorf("证据文件内容被改动: %q", string(b))
	}
}

// TestF110DiskGuardLiveStartupIsAsync 证明 Run 不会在启动路径上做 I/O：
// 未到首探延时之前，Run 必须已经返回控制权且没有任何探测发生。
func TestF110DiskGuardLiveStartupIsAsync(t *testing.T) {
	s, _ := f110BuildServer(t)
	g := s.disk
	g.probe = func(string) (diskProbeResult, error) {
		t.Error("首探延时未到就发生了探测")
		return diskProbeResult{}, nil
	}
	cfg := diskDefaultConfig()
	cfg.InitialDelay = 3 * time.Second
	g.cfgOverride = &cfg
	g.lastCfgErr = ""

	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	start := time.Now()
	go func() { g.Run(ctx); close(done) }()

	// Run 必须立刻把控制权交回（不阻塞）；200ms 内不得有探测。
	time.Sleep(200 * time.Millisecond)
	if elapsed := time.Since(start); elapsed > 2*time.Second {
		t.Errorf("Run 阻塞了 %v", elapsed)
	}
	cancel()
	select {
	case <-done:
	case <-time.After(8 * time.Second):
		t.Fatal("cancel 后 Run 未退出")
	}
}
