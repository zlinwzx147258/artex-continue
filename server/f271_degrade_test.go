package server

// F271 · 红/绿：PostgreSQL 不可用时的优雅降级。
//
// 缺陷（生产实测，2026-11-20 17:14:37 → 18:06:04，PG 崩溃 51 分钟）：
//   - /api/health 全程返回 200。18:05:08 实测 health=200，而 PG 到 18:06:04 才 ready
//     ⇒ health 端点根本不检查 DB。运维 / 守护脚本 / 外部监控据此认定"一切正常"，
//     而实际所有写回都在失败 —— 【健康检查说谎】。
//   - 同时刷了 4123 行重连错误：每个周期性 worker 在 DB 死着时仍然每 2~5s 撞一次库。
//
// 本文件钉住四个场景（每个都含它的红）：
//
//	① health：DB 不可用 ⇒ 503（默认 strict）；DB 正常 ⇒ 200，字段与修前兼容。
//	② 业务层：DB 不可用 ⇒ planner/worker 泊车、周期 worker 整轮跳过（不产生新重试）。
//	③ 恢复：DB 回来 ⇒ 自动继续，无需人工 / 重启进程。
//	④ 回退：ARTEX_HEALTH_DB_AWARE=off/degraded ⇒ 契约可完整回退到修前。
//
// 红/绿都在同一进程内证明：用假 pinger 控制"DB 死了/活了"，不真停 PostgreSQL
// ——不允许动生产 PG，也不允许让本文件的通过依赖外部进程的生死。

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// f271Pinger 是可控的假 DB 探针。down=true 表示"PostgreSQL 此刻不可用"，
// 用的错误形状照抄生产实测（pgx 的连接拒绝），让分类逻辑面对真实形态。
type f271Pinger struct {
	mu    sync.Mutex
	down  bool
	err   error
	calls atomic.Int64
}

func newF271Pinger() *f271Pinger {
	return &f271Pinger{err: errors.New(`ping postgres: dial tcp 127.0.0.1:5432: connect: connection refused`)}
}

func (p *f271Pinger) setDown(down bool) {
	p.mu.Lock()
	p.down = down
	p.mu.Unlock()
}

func (p *f271Pinger) PingContext(ctx context.Context) error {
	p.calls.Add(1)
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.down {
		return p.err
	}
	return nil
}

// f271Gate 造一个默认配置、时钟可控的闸门，并把它推到目标状态。
func f271Gate(t *testing.T, p *f271Pinger, mode dbAwareMode, fails int) *dbGate {
	t.Helper()
	g := newDBGate(p)
	g.mode = mode
	g.fails = fails
	now := time.Now()
	g.now = func() time.Time { return now }
	return g
}

// f271ServerWithGate 造一个只带 jwtKey + 闸门的 Server：够 /api/health 用，
// 不需要 Manager/DB（f48/f97 的测试也这么做）。
func f271ServerWithGate(g *dbGate) *Server {
	return &Server{jwtKey: []byte("f271-health-key-000000000000"), dbGate: g}
}

// f271Health 打一次 /api/health 并解析 body。走完整 Handler()，
// 这样连 requireAuth 的匿名放行也一起被覆盖到。
func f271Health(t *testing.T, s *Server) (int, map[string]any) {
	t.Helper()
	rec := httptest.NewRecorder()
	s.Handler().ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/api/health", nil))
	var body map[string]any
	if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
		t.Fatalf("health 不是 JSON: %v (body=%q)", err, rec.Body.String())
	}
	return rec.Code, body
}

// ---------------------------------------------------------------- ① health

// TestF271HealthReflectsDBOutage 是本次修复的主判据。
//
// 红（修前）：pg 死了 health 仍 200 —— 运维看 200 就以为一切正常，
// 而 18:05:08 的实测正是在 PG 尚未恢复（18:06:04 才 ready）时拿到的 200。
// 绿（修后）：503 + ok=false + status=unhealthy + db.state=down。
func TestF271HealthReflectsDBOutage(t *testing.T) {
	p := newF271Pinger()
	g := f271Gate(t, p, dbAwareStrict, 1)
	s := f271ServerWithGate(g)

	// --- 健在：与修前一致（200 + ok=true + service/version 字段不变）---
	if !g.Observe(context.Background()) {
		t.Fatal("DB 正常时闸门不该判不可用")
	}
	code, body := f271Health(t, s)
	if code != http.StatusOK {
		t.Fatalf("DB 正常时 /api/health = %d，want 200", code)
	}
	if body["ok"] != true {
		t.Errorf("DB 正常时 ok = %v，want true", body["ok"])
	}
	if body["service"] != "artex" {
		t.Errorf("service 字段契约被改：%v", body["service"])
	}
	if _, has := body["version"]; !has {
		t.Error("version 字段丢失：前端顶栏与更新轮询都依赖它")
	}
	db, _ := body["db"].(map[string]any)
	if db == nil || db["state"] != dbGateStateOK {
		t.Errorf("DB 正常时 db.state = %v，want ok", db)
	}

	// --- 死掉：修前的假绿就在这里 ---
	p.setDown(true)
	if g.Observe(context.Background()) {
		t.Fatal("DB 不可用时闸门仍判可用")
	}
	code, body = f271Health(t, s)
	if code != http.StatusServiceUnavailable {
		t.Fatalf("DB 不可用时 /api/health = %d，want 503 —— 200 就是本缺陷（health 说谎）", code)
	}
	if body["ok"] != false {
		t.Errorf("DB 不可用时 ok = %v，want false", body["ok"])
	}
	if body["status"] != "unhealthy" {
		t.Errorf("status = %v，want unhealthy", body["status"])
	}
	db, _ = body["db"].(map[string]any)
	if db == nil || db["state"] != dbGateStateDown {
		t.Fatalf("db.state = %v，want down", db)
	}
	// 匿名端点不得泄露安装布局：ping 的错误文本带 host/port/user/dbname。
	if _, leaked := db["last_error"]; leaked {
		t.Errorf("匿名 /api/health 泄露了 last_error: %v", db)
	}
	if strings.Contains(string(mustJSONString(body)), "5432") {
		t.Errorf("匿名 /api/health 泄露了数据库端口: %s", mustJSONString(body))
	}
	// version/service 仍必须在 503 的 body 里：更新轮询靠它判断"新版本起来了"。
	if body["service"] != "artex" || body["version"] == nil {
		t.Errorf("503 body 丢了 service/version: %v", body)
	}
}

// f271FileContains 读同包源文件并判断是否含 marker。用来钉住"三个周期 worker 的
// DB 门没有被重排 select 时丢掉"——丢掉的后果正是本次刷屏复发，而这类改动
// 在 code review 里极难被看见（一行 continue 而已）。
func f271FileContains(name, marker string) bool {
	b, err := os.ReadFile(name)
	if err != nil {
		return false
	}
	return strings.Contains(string(b), marker)
}

func mustJSONString(v any) string {
	b, _ := json.Marshal(v)
	return string(b)
}

// f271LegacyHealth 是【修前】health handler 的逐字副本（git show HEAD:server/server.go）。
// 把它放进测试而不是只写注释，是为了让"红"成为本套件里可执行的事实：
// 同一个 DB 状态、同一台假 pinger 下，旧实现必须返回 200、新实现必须返回 503。
// 只用注释描述红，等于让下一个人靠信任而不是靠运行来判断。
func (s *Server) f271LegacyHealth(w http.ResponseWriter, r *http.Request) {
	out := map[string]any{"ok": true, "service": "artex", "version": BuildVersion}
	writeJSON(w, 200, out)
}

// TestF271RedIsLegacyHandlerGreenIsCurrent 是红/绿的可执行对照。
//
// 红（修前 health，逐字复刻）：DB 已死 ⇒ 200 + ok=true。这正是 18:05:08 那次实测：
// health=200，而 PG 到 18:06:04 才 ready ⇒ 端点不检查 DB ⇒ 运维被 200 骗了 51 分钟。
// 绿（修后 health）：同一时刻 ⇒ 503 + ok=false + db.state=down。
func TestF271RedIsLegacyHandlerGreenIsCurrent(t *testing.T) {
	p := newF271Pinger()
	p.setDown(true)
	g := f271Gate(t, p, dbAwareStrict, 1)
	s := f271ServerWithGate(g)
	if g.Observe(context.Background()) {
		t.Fatal("DB 已死，闸门必须判不可用")
	}

	// 红：旧实现的 200 就是缺陷本体。
	rec := httptest.NewRecorder()
	s.f271LegacyHealth(rec, httptest.NewRequest(http.MethodGet, "/api/health", nil))
	var legacy map[string]any
	if err := json.Unmarshal(rec.Body.Bytes(), &legacy); err != nil {
		t.Fatalf("legacy health 非 JSON: %v", err)
	}
	if rec.Code != http.StatusOK || legacy["ok"] != true || legacy["db"] != nil {
		t.Fatalf("红样本行为已变（code=%d ok=%v db=%v）：本测试的前提是旧实现返回 200 且不含 db 字段",
			rec.Code, legacy["ok"], legacy["db"])
	}
	t.Logf("红（修前副本，DB 已死）= HTTP %d body=%s", rec.Code, strings.TrimSpace(rec.Body.String()))

	// 绿：同一 DB 状态下，现行 handler 必须翻红。
	code, body := f271Health(t, s)
	if code != http.StatusServiceUnavailable {
		t.Fatalf("绿样本 /api/health = %d，want 503；旧实现在同一状态下返回 200", code)
	}
	t.Logf("绿（修后现行，同一 DB 死亡状态）= HTTP %d ok=%v db=%v", code, body["ok"], body["db"])

	// DB 回来之后两者都 200 —— 证明修后实现不是"永远 503"。
	p.setDown(false)
	if !g.Observe(context.Background()) {
		t.Fatal("DB 恢复后闸门必须判可用")
	}
	if code, body := f271Health(t, s); code != http.StatusOK || body["ok"] != true {
		t.Fatalf("DB 恢复后 /api/health = %d ok=%v，want 200/true", code, body["ok"])
	}
}

// TestF271HealthProbeDoesNotTouchDB 钉住"health 端点绝不 ping"。
//
// 若 handler 自己去 ping，DB 挂掉时 /api/health 会挂住 —— 监控超时与
// "服务根本没起来"从此不可区分，比说谎更糟。修法是让探测独立成 goroutine，
// 端点只读内存快照。
func TestF271HealthProbeDoesNotTouchDB(t *testing.T) {
	p := newF271Pinger()
	p.setDown(true)
	g := f271Gate(t, p, dbAwareStrict, 1)
	s := f271ServerWithGate(g)

	before := p.calls.Load()
	for i := 0; i < 50; i++ {
		_, _ = f271Health(t, s)
	}
	if got := p.calls.Load() - before; got != 0 {
		t.Fatalf("50 次 /api/health 触发了 %d 次 DB 探测，want 0（端点只读内存快照）", got)
	}
	// 但端点必须真实反映探测结果，不是永远说 ok。
	if g.Observe(context.Background()) {
		t.Fatal("探测本身必须能发现 DB 已死")
	}
	if code, _ := f271Health(t, s); code != http.StatusServiceUnavailable {
		t.Fatalf("探测到 DB 不可用后 /api/health = %d，want 503", code)
	}
}

// TestF271TransientBlipDoesNotFlap 钉住抗抖动：R111 实测这台机器上的 PG 会以
// 秒级粒度拒连（7.7% 拒绝率，服务未重启）。单次失败就让 health 翻红，
// 等于把监控变成噪声源，运维会很快学会忽略它 —— 那是比假绿更坏的结局。
func TestF271TransientBlipDoesNotFlap(t *testing.T) {
	p := newF271Pinger()
	g := f271Gate(t, p, dbAwareStrict, 2) // 阈值 2
	s := f271ServerWithGate(g)

	if !g.Observe(context.Background()) {
		t.Fatal("首次探测应成功")
	}
	p.setDown(true)
	if g.Observe(context.Background()) {
		t.Error("单次失败后仍应判可用（阈值 2），否则秒级拒连会让 health 抖动")
	}
	if code, _ := f271Health(t, s); code != http.StatusOK {
		t.Errorf("单次失败后 /api/health = %d，want 200（未到阈值）", code)
	}
	if g.Observe(context.Background()) {
		t.Error("连续第二次失败必须判不可用")
	}
	if code, _ := f271Health(t, s); code != http.StatusServiceUnavailable {
		t.Errorf("连续失败达阈值后 /api/health = %d，want 503", code)
	}
}

// TestF271DowngradeModeKeeps200 钉住 (4) 回退能力：外部消费者若只按 200/非 200
// 判断，degraded 模式必须让它继续看到 200，同时 body 里明确说降级了。
func TestF271DowngradeModeKeeps200(t *testing.T) {
	p := newF271Pinger()
	p.setDown(true)
	g := f271Gate(t, p, dbAwareDegraded, 1)
	s := f271ServerWithGate(g)
	_ = g.Observe(context.Background())

	code, body := f271Health(t, s)
	if code != http.StatusOK {
		t.Fatalf("degraded 模式下 /api/health = %d，want 200", code)
	}
	if body["ok"] != false || body["status"] != "degraded" {
		t.Errorf("degraded 模式下必须仍标出降级: ok=%v status=%v", body["ok"], body["status"])
	}
}

// TestF271OffModeRestoresLegacyBehaviour 钉住最彻底的退路：
// ARTEX_HEALTH_DB_AWARE=off ⇒ health 不看 DB（修前行为），业务也不暂停。
// 关闭告警却仍然停业务是最容易犯的错，所以两件事一起断言。
func TestF271OffModeRestoresLegacyBehaviour(t *testing.T) {
	p := newF271Pinger()
	p.setDown(true)
	g := f271Gate(t, p, dbAwareOff, 1)
	s := f271ServerWithGate(g)
	_ = g.Observe(context.Background())

	code, body := f271Health(t, s)
	if code != http.StatusOK {
		t.Fatalf("off 模式下 /api/health = %d，want 200（回到修前行为）", code)
	}
	if body["ok"] != true {
		t.Errorf("off 模式下 ok = %v，want true（回到修前行为）", body["ok"])
	}
	if s.businessWritesAllowed() != true {
		t.Error("off 模式下业务必须继续跑，否则'关掉告警'变成了'关掉告警但仍停业务'")
	}
}

// TestF271ModeParser 钉住开关解析：无法识别的值必须回到默认 strict，
// 而不是悄悄变成 off（一次笔误就让 health 重新说谎）。
func TestF271ModeParser(t *testing.T) {
	cases := []struct {
		raw  string
		want dbAwareMode
	}{
		{"", dbAwareDegraded}, // F280: 默认不再是 strict（见 dbgate.go 顶部注释）
		{"degraded", dbAwareDegraded},
		{"1", dbAwareDegraded},
		{"true", dbAwareDegraded},
		{"off", dbAwareOff},
		{"FALSE", dbAwareOff},
		{"strict", dbAwareStrict},
		{"  STRICT  ", dbAwareStrict},
		{"typo", dbAwareDegraded}, // 无法识别 ⇒ 不改变默认（默认已不会对 2xx-only 消费者返 503）
	}
	for _, c := range cases {
		if got := parseDBAwareMode(c.raw); got != c.want {
			t.Errorf("parseDBAwareMode(%q) = %v, want %v", c.raw, got, c.want)
		}
	}
}

// ---------------------------------------------------------------- ② 业务暂停

// TestF271PlannerWorkerParkWhileDBDown 是 (2) 的主判据：DB 不可用时
// planner/worker 必须【泊车】而不是继续尝试。
//
// 红（修前）：barrierParkCause 只看删除屏障/超时收尾，DB 死了返回 ""，
// 循环照常领取意图、调用 planner → 每轮都撞一次库，这就是刷屏的直接机制。
// 绿（修后）：DB 不可用返回暂停原因；恢复后立刻回到 ""（同一个循环继续）。
//
// 只测这条纯函数而非整个 plannerLoop，是因为它正是循环判定的唯一入口
// （workerLoop 与 plannerLoop 都只问它），而完整循环需要真实 LLM + DB。
func TestF271PlannerWorkerParkWhileDBDown(t *testing.T) {
	e := NewEngine(&Manager{})
	var down atomic.Bool
	e.SetDBAvailability(func() bool { return !down.Load() })

	// 红：修前的引擎没有这个钩子 ⇒ 永远 ""，即"DB 死了照样领活"。
	if !down.Load() && e.barrierParkCause("1") != "" {
		t.Fatalf("DB 正常时不该泊车: %q", e.barrierParkCause("1"))
	}
	down.Store(true)
	cause := e.barrierParkCause("1")
	if cause == "" {
		t.Fatal("DB 不可用时 barrierParkCause 仍返回空：planner/worker 会照常领取意图，" +
			"每一轮都以一次失败的写库结束 —— 这就是 51 分钟里刷 4123 行错误的机制")
	}
	if !strings.Contains(cause, "PostgreSQL") {
		t.Errorf("暂停原因必须点明是 DB 不可用（运维要靠它和删除屏障/超时收尾区分）: %q", cause)
	}

	// ③ 恢复：同一个引擎、同一个任务，立刻回到可推进。
	down.Store(false)
	if got := e.barrierParkCause("1"); got != "" {
		t.Fatalf("DB 恢复后仍泊车(%q)：业务没有自动继续，等于把停摆变成人为事故", got)
	}
}

// TestF271NilGateIsAvailable 钉住 nil 语义：所有没接闸门的路径（大量既存测试
// 与无 DB 部署）必须完全不受影响。
func TestF271NilGateIsAvailable(t *testing.T) {
	var g *dbGate
	if !g.Available() {
		t.Error("nil 闸门必须视为可用")
	}
	if g.Mode() != dbAwareOff {
		t.Error("nil 闸门的 mode 必须是 off（旧行为）")
	}
	if !(&Server{}).businessWritesAllowed() {
		t.Error("无闸门的 Server 必须允许业务写入")
	}
	e := NewEngine(&Manager{})
	if got := e.barrierParkCause("1"); got != "" {
		t.Errorf("没有闸门的引擎必须不泊车，得到 %q", got)
	}
}

// TestF271BackgroundLoopsSkipWhileDBDown 钉住 (2) 的后台面：
// scheduler / notifier / archive 三个周期性 worker 在 DB 不可用期间必须整轮跳过。
// 它们各自的 tick 是 5s / 3s / 2s —— 这正是事故里 4123 行的主要产能。
func TestF271BackgroundLoopsSkipWhileDBDown(t *testing.T) {
	p := newF271Pinger()
	p.setDown(true)
	g := f271Gate(t, p, dbAwareStrict, 1)
	s := f271ServerWithGate(g)
	_ = g.Observe(context.Background())

	if s.businessWritesAllowed() {
		t.Fatal("DB 不可用时 businessWritesAllowed 必须为 false（三个周期 worker 都问它）")
	}
	// source-level guard：三个循环各自的门都在。这不是"测实现细节"，
	// 而是防止有人在重排 select 时把门丢掉 —— 丢掉的后果正是本次刷屏复发。
	for _, f := range []struct{ path, marker string }{
		{"scheduler.go", "if !sc.s.businessWritesAllowed() {"},
		{"notifier.go", "if !n.s.businessWritesAllowed() {"},
		{"task_archives.go", "if !s.businessWritesAllowed() {"},
	} {
		if !f271FileContains(f.path, f.marker) {
			t.Errorf("%s 缺少 DB 可用性门（%q）：DB 死时该 worker 会重新每秒撞库", f.path, f.marker)
		}
	}

	// 恢复后立刻允许，无需人工。
	p.setDown(false)
	_ = g.Observe(context.Background())
	if !s.businessWritesAllowed() {
		t.Fatal("DB 恢复后 businessWritesAllowed 必须立刻为 true")
	}
}

// ---------------------------------------------------------------- ③ 恢复唤醒

// TestF271RecoveryWakesWithoutRestart 钉住 (3)：恢复后自动继续。
// 断言的是 onRecover 钩子被调用且只被调用一次（边沿），因为唤醒动作
// 本身依赖 Manager，这里只验证"恢复被识别且业务被通知"。
func TestF271RecoveryWakesWithoutRestart(t *testing.T) {
	p := newF271Pinger()
	g := f271Gate(t, p, dbAwareStrict, 1)
	var wakes atomic.Int64
	g.onRecover = func() { wakes.Add(1) }

	if !g.Observe(context.Background()) {
		t.Fatal("起手探测应成功")
	}
	if wakes.Load() != 0 {
		t.Fatal("正常状态不该触发恢复钩子")
	}

	p.setDown(true)
	_ = g.Observe(context.Background()) // 进入 down
	p.setDown(false)
	if !g.Observe(context.Background()) {
		t.Fatal("DB 回来时探测应成功")
	}
	if wakes.Load() != 1 {
		t.Fatalf("恢复钩子调用 %d 次，want 1（边沿触发，不能每 5s 唤醒一次）", wakes.Load())
	}
	// 之后再探测成功不能重复唤醒：那会变成新的刷屏源/无谓负载。
	_ = g.Observe(context.Background())
	_ = g.Observe(context.Background())
	if wakes.Load() != 1 {
		t.Errorf("持续健康时恢复钩子被重复调用 %d 次，want 1", wakes.Load())
	}
	// 第二次中断、第二次恢复：仍然要唤醒（这不是一次性开关）。
	p.setDown(true)
	_ = g.Observe(context.Background())
	p.setDown(false)
	_ = g.Observe(context.Background())
	if wakes.Load() != 2 {
		t.Errorf("第二次恢复后钩子累计 %d 次，want 2", wakes.Load())
	}
	if snap := g.Snapshot(); snap.Episodes != 2 {
		t.Errorf("outages 计数 = %d，want 2（health 里靠它说明中断发生过几次）", snap.Episodes)
	}
}

// TestF271RunIsOneGoroutineOneProbe 钉住 (3) 的"轻量探测"性质：
// 探测只做单连接 ping，绝不做业务查询 —— 用假 pinger 的调用计数即可证明
// 每个周期恰好一次，且间隔可控。
func TestF271RunIsOneGoroutineOneProbe(t *testing.T) {
	p := newF271Pinger()
	p.setDown(true)
	g := f271Gate(t, p, dbAwareStrict, 1)
	g.gap = 10 * time.Millisecond
	g.pingTimeout = 50 * time.Millisecond

	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { defer close(done); g.Run(ctx) }()

	// 首次探测在 Run 入口立刻发生（不等第一个 tick）：进程起来时 DB 就是死的
	// 这一情形，修前会给出最长一个周期的假绿。
	deadline := time.Now().Add(500 * time.Millisecond)
	for p.calls.Load() == 0 && time.Now().Before(deadline) {
		time.Sleep(5 * time.Millisecond)
	}
	if p.calls.Load() == 0 {
		t.Fatal("Run 入口没有立刻探测：进程启动时 DB 已死会先假绿最多一个周期")
	}
	time.Sleep(80 * time.Millisecond)
	cancel()
	<-done

	// ~80ms / 10ms ≈ 8 次，加首次。给宽松上下界：只证明"按周期在爬"，
	// 不把调度抖动写成断言。
	n := p.calls.Load()
	if n < 3 || n > 30 {
		t.Errorf("80ms 内探测 %d 次（间隔 10ms），不在合理范围 —— 探针成了刷屏源或被卡住", n)
	}
	if got := g.Snapshot().State; got != dbGateStateDown {
		t.Errorf("探测持续失败后 state = %q，want down", got)
	}
}

// TestF271DownStatePersistsAcrossFailures 钉住状态机的稳定性：
// 已判 down 后继续失败，state 必须仍是 down、since 不得被刷新
// （否则 health 里的 down_seconds 会永远从 0 开始，运维看不到真实停摆时长）。
func TestF271DownStatePersistsAcrossFailures(t *testing.T) {
	p := newF271Pinger()
	p.setDown(true)
	g := f271Gate(t, p, dbAwareStrict, 1)
	now := time.Now()
	g.now = func() time.Time { return now }

	if g.Observe(context.Background()) {
		t.Fatal("应判不可用")
	}
	first := g.Snapshot().Since
	if first.IsZero() {
		t.Fatal("down 时 since 必须被记录")
	}
	now = now.Add(30 * time.Second)
	_ = g.Observe(context.Background())
	_ = g.Observe(context.Background())
	snap := g.Snapshot()
	if snap.State != dbGateStateDown {
		t.Errorf("持续失败后 state = %q，want down", snap.State)
	}
	if !snap.Since.Equal(first) {
		t.Errorf("since 被失败刷新了（%v → %v）：down_seconds 将永远从 0 起算", first, snap.Since)
	}
	view := dbGateHealthFields(snap, now)
	if view["down_seconds"] == nil || view["down_seconds"].(int) < 30 {
		t.Errorf("down_seconds = %v，want ≥30（停摆时长必须可读）", view["down_seconds"])
	}
	// 错误文本必须脱敏后才能进日志/快照。
	if strings.Contains(snap.LastErr, "password") {
		t.Errorf("LastErr 未脱敏: %q", snap.LastErr)
	}
}
