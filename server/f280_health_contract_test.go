package server

// F280 · /api/health 必须反映数据库状态，且【不得】破坏既有 2xx 契约。
//
// 缺陷（R336 确证 + 生产实测）：
//
//	修前 server.go:992 的 handler 是
//	    out := map[string]any{"ok": true, "service": "artex", "version": BuildVersion}
//	—— ok 是**字面量 true**，全程不看数据库。于是 2026-11-20 17:14:37→18:06:04
//	PG 崩溃 51 分钟期间，18:05:08 实测 /api/health 仍是 200，而 PG 到 18:06:04
//	才 ready。运维、守护脚本、外部监控全部据此认定"一切正常"。这就是 health 说谎。
//
// F271 修了"不看 DB"，但把默认改成了 strict（DB 不可用 ⇒ 503）。那是另一个缺陷：
// 本仓库里存在【只在 2xx 时读 body】的消费者，503 会让它们把"进程活着但 DB 挂了"
// 误判成"进程根本不在"：
//
//	web/src/lib/api.ts:327             api.health() → http() 在 !r.ok 时 throw
//	web/src/.../update-card.tsx:147    换装后轮询 /api/health，只在 r.ok 时读 version
//
// F280 的结论是 K8s 的 liveness/readiness 分离：
//
//	/api/health = liveness：进程活着就 200；真相写在 body（ok / status / db.state）
//	/api/ready  = readiness：真能服务才 200；DB 不可用即 503（探针/负载均衡要的信号）
//
// 本文件钉住五件事：
//  ① DB 正常：health 200 + ok:true + db.state=ok；ready 200
//  ② PG 挂：  health 200 + ok:false + status=degraded + db.state=down；ready 503
//  ③ 2xx 契约：DB 挂掉时 health 仍是 2xx，且 body 里 service/version 仍在
//     （update-card 靠 version 判定"新版本起来了"，http() 靠 2xx 不抛）
//  ④ 性能：health/ready 只读内存快照，绝不 ping DB（50 次调用 0 次探测）
//  ⑤ 回退：ARTEX_HEALTH_DB_AWARE=strict/off 各自恢复预期语义
//
// 红/绿都在进程内用假 pinger 完成：不动生产 PG，也不依赖任何外部进程生死。

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

// f280Parse 把 body 解成 map；失败即 Fatal（health/ready 必须始终是 JSON）。
func f280Parse(t *testing.T, b []byte) map[string]any {
	t.Helper()
	var m map[string]any
	if err := json.Unmarshal(b, &m); err != nil {
		t.Fatalf("响应不是 JSON: %v (body=%q)", err, string(b))
	}
	return m
}

// f280Get 打一次端点并返回状态码 + body（走完整 Handler，覆盖 requireAuth 匿名放行）。
func f280Get(t *testing.T, s *Server, path string) (int, map[string]any) {
	t.Helper()
	rec := httptest.NewRecorder()
	s.Handler().ServeHTTP(rec, httptest.NewRequest(http.MethodGet, path, nil))
	return rec.Code, f280Parse(t, rec.Body.Bytes())
}

// ① DB 正常：liveness 与 readiness 同时为 200，body 字段齐全。
func TestF280HealthAndReadyWhenDBOK(t *testing.T) {
	p := newF271Pinger() // down=false
	g := f271Gate(t, p, dbAwareDegraded, 1)
	s := f271ServerWithGate(g)
	if !g.Observe(context.Background()) {
		t.Fatal("DB 正常时闸门不该判不可用")
	}

	code, body := f280Get(t, s, "/api/health")
	if code != http.StatusOK {
		t.Fatalf("/api/health = %d，want 200（liveness：进程活着）", code)
	}
	if body["ok"] != true {
		t.Errorf("DB 正常时 ok = %v，want true", body["ok"])
	}
	if body["service"] != "artex" {
		t.Errorf("service 契约被改: %v", body["service"])
	}
	if _, has := body["version"]; !has {
		t.Error("version 字段丢失：前端顶栏与换装轮询都依赖它")
	}
	if db, _ := body["db"].(map[string]any); db == nil || db["state"] != dbGateStateOK {
		t.Errorf("DB 正常时 db.state = %v，want ok", body["db"])
	}

	code, rbody := f280Get(t, s, "/api/ready")
	if code != http.StatusOK {
		t.Fatalf("DB 正常时 /api/ready = %d，want 200", code)
	}
	if rbody["ready"] != true {
		t.Errorf("ready = %v，want true", rbody["ready"])
	}
}

// ② + ③ 是本次的主判据：PG 挂着时 health 必须【说出真相】但【仍是 2xx】，
// 而 ready 必须 503。修前的红（ok 恒 true）与 F271 的红（503 破契约）在这里同时被排除。
func TestF280HealthTellsTruthWithoutBreaking2xx(t *testing.T) {
	p := newF271Pinger()
	p.setDown(true)
	g := f271Gate(t, p, dbAwareDegraded, 1)
	s := f271ServerWithGate(g)
	if g.Observe(context.Background()) {
		t.Fatal("DB 不可用时闸门仍判可用")
	}

	code, body := f280Get(t, s, "/api/health")

	// ③ 契约：必须仍是 2xx。修前是 200 但说谎；F271 的 strict 是 503 破契约。
	// 正确的修法是 200 + 说真话。
	if code != http.StatusOK {
		t.Fatalf("/api/health = %d，want 200 —— 503 会打断 update-card 的重启轮询"+
			"（它只在 r.ok 时读 version）并让 api.health() 抛错", code)
	}

	// ② 真相：ok=false + status=degraded + db.state=down（修前这里 ok 恒 true）。
	if body["ok"] != false {
		t.Errorf("DB 不可用时 ok = %v，want false —— 恒 true 就是 R336 的缺陷本体", body["ok"])
	}
	if body["status"] != "degraded" {
		t.Errorf("status = %v，want degraded", body["status"])
	}
	db, _ := body["db"].(map[string]any)
	if db == nil || db["state"] != dbGateStateDown {
		t.Fatalf("db.state = %v，want down", body["db"])
	}
	if _, leaked := db["last_error"]; leaked {
		t.Errorf("匿名 /api/health 泄露了 last_error: %v", db)
	}

	// ③ 契约续：503/200 都不许丢 service/version。update-card 在 DB 抖动期间换装时
	// 靠 version 变化判定成功，缺了它就会一路轮询到 180s 超时再报"重启超时"。
	if body["service"] != "artex" {
		t.Errorf("DB 不可用时 service 丢失: %v", body["service"])
	}
	if body["version"] == nil {
		t.Error("DB 不可用时 version 丢失：update-card 的重启确认依赖它")
	}

	// ② readiness：这里 503 才是对的 —— 摘流量，而不是杀进程。
	rcode, rbody := f280Get(t, s, "/api/ready")
	if rcode != http.StatusServiceUnavailable {
		t.Fatalf("/api/ready = %d，want 503（readiness 失败）", rcode)
	}
	if rbody["ready"] != false {
		t.Errorf("ready = %v，want false", rbody["ready"])
	}
	if rdb, _ := rbody["db"].(map[string]any); rdb == nil || rdb["state"] != dbGateStateDown {
		t.Errorf("ready 的 db.state = %v，want down", rbody["db"])
	}
}

// ④ 性能：端点只读内存快照。50 次 health + 50 次 ready 不得触发任何一次 DB ping，
// 否则监控每秒一次就会把监控本身变成数据库的压力源，且 DB 挂时端点会自己挂住
// ——"探针超时"与"服务没起来"从此无法区分。
func TestF280HealthAndReadyNeverPingDB(t *testing.T) {
	p := newF271Pinger()
	p.setDown(true)
	g := f271Gate(t, p, dbAwareDegraded, 1)
	s := f271ServerWithGate(g)
	_ = g.Observe(context.Background())

	before := p.calls.Load()
	for i := 0; i < 50; i++ {
		_, _ = f280Get(t, s, "/api/health")
		_, _ = f280Get(t, s, "/api/ready")
	}
	if got := p.calls.Load() - before; got != 0 {
		t.Fatalf("100 次请求触发了 %d 次 DB 探测，want 0（端点必须只读快照）", got)
	}
}

// ⑤ 回退开关：strict 让 health 变成硬信号（只给确认没有 2xx-only 消费者的部署），
// off 完整回到修前行为（health 不看 DB）。degraded 是默认，即上面的 ②③。
func TestF280StrictModeMakesHealthHardSignal(t *testing.T) {
	p := newF271Pinger()
	p.setDown(true)
	g := f271Gate(t, p, dbAwareStrict, 1)
	s := f271ServerWithGate(g)
	_ = g.Observe(context.Background())

	code, body := f280Get(t, s, "/api/health")
	if code != http.StatusServiceUnavailable {
		t.Fatalf("strict 模式下 /api/health = %d，want 503", code)
	}
	if body["ok"] != false || body["status"] != "unhealthy" {
		t.Errorf("strict 模式必须给出硬信号: ok=%v status=%v", body["ok"], body["status"])
	}
	// 即便 503，body 仍要给 version（同一份合约）。
	if body["version"] == nil || body["service"] != "artex" {
		t.Errorf("strict 的 503 body 丢了 service/version: %v", body)
	}
}

func TestF280OffModeIsLegacy(t *testing.T) {
	p := newF271Pinger()
	p.setDown(true)
	g := f271Gate(t, p, dbAwareOff, 1)
	s := f271ServerWithGate(g)
	_ = g.Observe(context.Background())

	code, body := f280Get(t, s, "/api/health")
	if code != http.StatusOK {
		t.Fatalf("off 模式下 /api/health = %d，want 200（修前行为）", code)
	}
	if body["ok"] != true {
		t.Errorf("off 模式下 ok = %v，want true（修前行为）", body["ok"])
	}
	// off 模式下 ready 也不该报 503：运维显式关掉了这个信号。
	if rc, _ := f280Get(t, s, "/api/ready"); rc != http.StatusOK {
		t.Errorf("off 模式下 /api/ready = %d，want 200", rc)
	}
}

// ⑥ 匿名放行：ready 与 health 一样必须免鉴权（探针没有 JWT），
// 且都不得泄露安装布局（不含 last_error / 端口）。
func TestF280ReadyIsAnonymousAndDoesNotLeak(t *testing.T) {
	p := newF271Pinger()
	p.setDown(true)
	g := f271Gate(t, p, dbAwareDegraded, 1)
	s := f271ServerWithGate(g) // 无 JWT，所以任何鉴权拦截都会体现为 401
	_ = g.Observe(context.Background())

	if code, _ := f280Get(t, s, "/api/ready"); code == http.StatusUnauthorized {
		t.Fatal("/api/ready 被鉴权拦住了：探针/负载均衡没有 JWT，这会让 readiness 永远失败")
	}
	_, body := f280Get(t, s, "/api/ready")
	if leaked := mustJSONString(body); strings.Contains(leaked, "5432") {
		t.Errorf("匿名 /api/ready 泄露了数据库端口: %s", leaked)
	}
}

// ⑦ nil 闸门：无 PG 部署 / 大量既存测试构造的 Server 不得受影响。
func TestF280NilGateEndpointsStay200(t *testing.T) {
	s := &Server{jwtKey: []byte("f280-nil-gate-000000000000")}
	for _, path := range []string{"/api/health", "/api/ready"} {
		code, body := f280Get(t, s, path)
		if code != http.StatusOK {
			t.Fatalf("%s = %d，want 200（无数据库部署）", path, code)
		}
		if body["ok"] == false || body["ready"] == false {
			t.Errorf("%s 在无 DB 部署下报了不可用: %v", path, body)
		}
	}
}

// ---------------------------------------------------------------- 红/绿 + 性能

// f280LegacyHealth 是【修前】health handler 的逐字副本（git show HEAD:server/server.go
// 第 992 行起）：out := map[string]any{"ok": true, ...}，完全不看数据库。
// 把它写成可执行代码而不是注释，是为了让"红"成为本套件里能被运行的事实：
// 同一个 DB 死亡状态下，旧实现必须返回 200+ok:true（说谎），新实现必须 ok:false。
func (s *Server) f280LegacyHealth(w http.ResponseWriter, r *http.Request) {
	out := map[string]any{"ok": true, "service": "artex", "version": BuildVersion}
	writeJSON(w, 200, out)
}

func TestF280RedLegacyLiesGreenCurrentTellsTruth(t *testing.T) {
	p := newF271Pinger()
	p.setDown(true) // PG 已死 —— 复刻 11-20 18:05:08 的现场
	g := f271Gate(t, p, dbAwareDegraded, 1)
	s := f271ServerWithGate(g)
	if g.Observe(context.Background()) {
		t.Fatal("DB 已死，闸门必须判不可用")
	}

	// 红（修前逐字副本）：PG 死着，健康检查仍说 ok:true。
	rec := httptest.NewRecorder()
	s.f280LegacyHealth(rec, httptest.NewRequest(http.MethodGet, "/api/health", nil))
	legacy := f280Parse(t, rec.Body.Bytes())
	if rec.Code != http.StatusOK || legacy["ok"] != true {
		t.Fatalf("红样本前提已变（code=%d ok=%v）", rec.Code, legacy["ok"])
	}
	if _, hasDB := legacy["db"]; hasDB {
		t.Fatal("红样本不该含 db 字段：修前的 handler 根本不查数据库")
	}
	t.Logf("红（修前副本，PG 已死）= HTTP %d ok=%v（无 db 字段）", rec.Code, legacy["ok"])

	// 绿（现行实现）：同一状态下必须说真话，且仍是 2xx 以免打断前端消费者。
	code, body := f280Get(t, s, "/api/health")
	if body["ok"] != false {
		t.Fatalf("绿样本 ok = %v，want false（修前恒 true）", body["ok"])
	}
	if code != http.StatusOK {
		t.Fatalf("绿样本 /api/health = %d，want 200（保 2xx 契约）", code)
	}
	t.Logf("绿（现行，同一 PG 死亡状态）= HTTP %d ok=%v status=%v db=%v",
		code, body["ok"], body["status"], body["db"])

	// ready 在同一状态下给 503 —— 需要硬信号的探针用这个端点。
	rrec := httptest.NewRecorder()
	s.Handler().ServeHTTP(rrec, httptest.NewRequest(http.MethodGet, "/api/ready", nil))
	if rrec.Code != http.StatusServiceUnavailable {
		t.Fatalf("/api/ready = %d，want 503", rrec.Code)
	}
	t.Logf("绿 readiness（同一 PG 死亡状态）= HTTP %d", rrec.Code)
}

// TestF280EndpointsAreFast 证端点没有把 DB 探测搬到请求路径上。
// 监控可能每秒调用一次；一旦 handler 自己 ping，DB 将死未死时端点会被拖到
// 秒级甚至挂住。这里断言 50 次 health 的总耗时远低于一次 DB ping 超时（默认 3s）。
func TestF280EndpointsAreFast(t *testing.T) {
	p := newF271Pinger()
	p.setDown(true)
	g := f271Gate(t, p, dbAwareDegraded, 1)
	s := f271ServerWithGate(g)
	_ = g.Observe(context.Background())

	const n = 50
	start := time.Now()
	for i := 0; i < n; i++ {
		_, _ = f280Get(t, s, "/api/health")
		_, _ = f280Get(t, s, "/api/ready")
	}
	elapsed := time.Since(start)
	perCall := elapsed / (2 * n)
	if perCall > 10*time.Millisecond {
		t.Fatalf("单次请求均耗 %v，want <10ms（必须只读内存快照）", perCall)
	}
	t.Logf("性能：%d 次 health + %d 次 ready 共 %v，均耗 %v", n, n, elapsed.Round(time.Microsecond), perCall.Round(time.Microsecond))
}
