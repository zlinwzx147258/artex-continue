package server

// F290 · R349 确证的「可观测性证据不存在」的红/绿。
//
// R349 的原话：
//
//	「6 of 7 spool drop sites only call setLastErr with no log; SpoolStats has
//	 zero HTTP routes and /api/health carries no spool key — so loss counts
//	 surface only in the one line printed at PG-recovery. And
//	 server/f275_spool_test.go:98 — named SpoolStatsExposed, commenting "health
//	 must report backlog and drops" — makes zero assertions; it just calls
//	 SpoolStats() and t.Logf. Same shape as F280: the evidence of observability
//	 doesn't exist.」
//
// 本文件把每一句都变成可执行的断言：
//
//	① health 的 body 有 spool 键，且字段来自真实的 SpoolStats（不是常量）
//	② 无积压 → pending_entries = 0；有积压 → pending_entries > 0
//	③ 丢弃发生时 → 有一行日志（修前：只有 setLastErr，没有任何日志）
//	④ 匿名 health 不泄露安装布局（dir/绝对路径），需登录的 /api/spool 才给全量
//	⑤ health 绝不每请求扫盘（观察者缓存；否则 O(积压) 落在探针路径上）
//
// 断言全部落在**真实** db 句柄上（f275DeadPG 用 127.0.0.1:1 制造连接拒绝，
// 绝不触碰生产 PG，也绝不停止任何进程）。

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/Autumn-27/artex/db"
)

// f290CountingSource 是一个借来的"假 spool"：它数自己被打了几次 SpoolStats()。
// 用来证明 /api/health 走的是观察者缓存而不是每请求现扫一遍盘。
type f290CountingSource struct {
	calls int
	st    db.SpoolStats
}

func (f *f290CountingSource) SpoolStats() db.SpoolStats {
	f.calls++
	return f.st
}

func (f *f290CountingSource) SpoolEnabledNow() bool { return f.st.Enabled }

// f290Server 造一个带指明 spool 来源的 Server（无 Manager，够打 health/spool 用）。
func f290Server(t *testing.T, src spoolStatsSource) *Server {
	t.Helper()
	g := f271Gate(t, newF271Pinger(), dbAwareDegraded, 1) // DB 正常，隔离 spool 这一维
	s := f271ServerWithGate(g)
	s.spool = newSpoolObserver(src)
	return s
}

// f290ServerWired 走**生产接线**（startSpoolObserver）构造 Server，而不是手工塞
// 一个观察者。丢弃日志与 health 的 spool 键都必须在这条路径上被证明存在 ——
// 否则"接线漏了"这个缺陷本身会让测试变绿（R349 判定的正是这种假绿）。
func f290ServerWired(t *testing.T, d *db.DB) (*Server, bool) {
	t.Helper()
	g := f271Gate(t, newF271Pinger(), dbAwareDegraded, 1)
	s := f271ServerWithGate(g)
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	wired := s.startSpoolObserver(d, ctx)
	return s, wired
}

// f290HealthSpool 打 /api/health 并取出 spool 对象。
func f290HealthSpool(t *testing.T, s *Server) (map[string]any, map[string]any) {
	t.Helper()
	code, body := f280Get(t, s, "/api/health")
	if code != http.StatusOK {
		t.Fatalf("/api/health = %d，want 200", code)
	}
	sp, _ := body["spool"].(map[string]any)
	return body, sp
}

// ---------------------------------------------------------------- ① spool 键存在

// TestF290HealthCarriesSpoolKey 是 R349「/api/health carries no spool key」的正面判据。
//
// 红（修前）：body 里**没有** spool 键 —— 本断言在 body["spool"] == nil 处失败。
// 绿（修后）：有 spool 键，且 enabled/pending_entries/dropped/replayed 都来自
// 真实快照。
func TestF290HealthCarriesSpoolKey(t *testing.T) {
	src := &f290CountingSource{st: db.SpoolStats{
		Enabled: true, Dir: `C:\secret\install\data\spool`,
		PendingEntries: 0, Deferred: 7, Replayed: 123, Dropped: 5, ReplayErrs: 2,
		Quarantine: 1, LastError: `open C:\secret\install\data\spool\spool-1.jsonl: denied`,
	}}
	s := f290Server(t, src)
	s.spool.refreshNow()

	body, sp := f290HealthSpool(t, s)
	if sp == nil {
		t.Fatal("① /api/health 的 body 里没有 spool 键 —— 这正是 R349 的缺陷本体：" +
			"SpoolStats 有 12 个可观测字段，却零个端点暴露它")
	}

	// 字段必须与快照一致 —— 不是常量、不是零值占位。
	if sp["enabled"] != true {
		t.Errorf("① spool.enabled = %v，want true", sp["enabled"])
	}
	if got := sp["pending_entries"]; got != float64(0) {
		t.Errorf("① spool.pending_entries = %v，want 0", got)
	}
	if got := sp["dropped"]; got != float64(5) {
		t.Errorf("① spool.dropped = %v，want 5（必须取自 SpoolStats，不是常量）", got)
	}
	if got := sp["replayed"]; got != float64(123) {
		t.Errorf("① spool.replayed = %v，want 123", got)
	}
	if sp["last_error_present"] != true {
		t.Error("① spool.last_error_present = false，want true（有 last_error 时必须报出来）")
	}

	// 匿名端点不得泄露安装布局。
	raw := mustJSONString(body)
	if strings.Contains(raw, "secret") || strings.Contains(raw, `C:\`) || strings.Contains(raw, "spool-1.jsonl") {
		t.Errorf("① 匿名 /api/health 泄露了安装布局（目录或错误路径）: %s", raw)
	}

	// 既有契约必须原样还在（web/src/lib/api.ts:327 读 ok/service/version）。
	for _, k := range []string{"ok", "service", "version", "db"} {
		if _, has := body[k]; !has {
			t.Errorf("① 加 spool 字段时破坏了既有契约：body 缺少 %q", k)
		}
	}
}

// ---------------------------------------------------------------- ② 积压语义

// TestF290HealthReflectsBacklog 用**真实** db 句柄证明 pending_entries 是真数字：
// 空 spool 报 0，写进两条待重放条目后报 2。
//
// 红（修前）：health 没有 spool 键，两者都无从读起。
// 绿（修后）：0 → 2，跟着磁盘上的行数走。
func TestF290HealthReflectsBacklog(t *testing.T) {
	d := f275DeadPG(t) // 真 spool 目录 + PG 连接被拒（条目写得进去、重放不成功）

	// ② 无积压：新目录，pending_entries 必须是 0。
	s := f290Server(t, d)
	s.spool.refreshNow()
	if _, sp := f290HealthSpool(t, s); sp == nil {
		t.Fatal("② health 缺 spool 键")
	} else if got := sp["pending_entries"]; got != float64(0) {
		t.Fatalf("② 空 spool 的 pending_entries = %v，want 0", got)
	}

	// ③ 构造积压：直接转存两条（dead PG ⇒ 不会被重放走，留在盘上）。
	for i := 0; i < 2; i++ {
		if !d.DeferSpool(db.SpoolTypeLLMHealth, db.LLMHealth{ProfileID: int64(i + 1), Fails: 1}) {
			t.Fatal("③ 无法构造积压：DeferSpool 返回 false")
		}
	}
	if want := int64(2); d.SpoolStats().PendingEntries != want {
		t.Fatalf("③ 前提不成立：真实 SpoolStats 的 PendingEntries = %d，want %d",
			d.SpoolStats().PendingEntries, want)
	}

	s.spool.refreshNow()
	_, sp := f290HealthSpool(t, s)
	if got := sp["pending_entries"]; got != float64(2) {
		t.Errorf("③ 有积压时 pending_entries = %v，want 2（health 必须跟着真实积压走）", got)
	}
	if got := sp["deferred"]; got != float64(2) {
		t.Errorf("③ deferred = %v，want 2", got)
	}
	t.Logf("③ 无积压=0，两条积压后=%v", sp["pending_entries"])
}

// ---------------------------------------------------------------- ⑤ 只读快照

// TestF290HealthNeverScansSpool 钉住性能纪律：health 只读观察者缓存。
//
// 为什么这条重要：db.SpoolStats() 会 ReadDir spool 目录，并对**每个片段逐行
// 扫描**只为数出 PendingEntries —— 代价与积压成正比。探针/前端高频轮询 health，
// 若在请求路径上现扫，PG 停机期间积压上千条时 health 自己会变成负担。
// F280 ④ 对 DB 已钉住同一条（"端点只读快照，绝不 ping"）。
func TestF290HealthNeverScansSpool(t *testing.T) {
	src := &f290CountingSource{st: db.SpoolStats{Enabled: true, PendingEntries: 3}}
	s := f290Server(t, src)
	s.spool.refreshNow()

	before := src.calls
	for i := 0; i < 50; i++ {
		f280Get(t, s, "/api/health")
	}
	if got := src.calls - before; got != 0 {
		t.Fatalf("⑤ 50 次 /api/health 触发了 %d 次 SpoolStats（会 ReadDir+逐行扫盘），want 0", got)
	}
	t.Logf("⑤ 50 次 health 请求 → 0 次扫盘（观察者缓存生效）")
}

// ---------------------------------------------------------------- ③ 丢弃点日志

// TestF290DropSiteLogsTheDrop 是 R349「6 of 7 drop sites only call setLastErr with
// no log」的核心判据。
//
// 用**真实** db 走一条只调 setLastErr 的丢弃点（db/spool.go:397 单条过大），
// 然后让观察者跑一轮：
//
//	红（修前）：日志里没有任何关于"丢了 N 条"的行 —— 只有内存里的计数器。
//	绿（修后）：一行 "[spool] ⚠ spool 丢弃 1 条 … 原因: 单条待重放数据过大 …"。
func TestF290DropSiteLogsTheDrop(t *testing.T) {
	d := f275DeadPG(t)
	logs := f214CaptureLog(t)

	// 观察者**先**跑一轮取基线 —— 生产里它跟着进程启动，此后一直看着计数器。
	// 先建基线再丢，才能把"运行期间发生的丢弃"与"启动前就有的累计"区分开。
	//
	// 这里走 startSpoolObserver（生产接线）：若接线缺失，wired=false 直接失败，
	// 而不是让测试自己的注入把缺陷掩盖过去。
	s, wired := f290ServerWired(t, d)
	if !wired {
		t.Fatal("③ 生产接线缺失：startSpoolObserver 没有接上观察者 —— " +
			"那么丢弃点的日志在真实进程里不会存在")
	}
	s.spool.refreshNow()
	if base := d.SpoolStats().Dropped; base != 0 {
		t.Fatalf("③ 前提不成立：新句柄 Dropped=%d，want 0", base)
	}
	if pre := logs(); strings.Contains(pre, "spool 丢弃") {
		t.Fatalf("③ 基线轮不该打丢弃日志: %s", pre)
	}

	// 9MB 的单条 payload → 越过 spoolMaxEntryBytes(8MB) → 走 deferWrite 里
	// 「单条待重放数据过大」这个**只 setLastErr、无日志**的分支。
	huge := strings.Repeat("x", 9<<20)
	if d.DeferSpool(db.SpoolTypeLLMHealth, map[string]string{"blob": huge}) {
		t.Fatal("③ 前提不成立：超大条目不该被接管")
	}
	if st := d.SpoolStats(); st.Dropped != 1 {
		t.Fatalf("③ 前提不成立：Dropped = %d，want 1", st.Dropped)
	}

	// 红：此刻（观察者尚未跑下一轮）日志里**没有**丢弃行 —— 这正是 R349 描述的
	// 状态：计数器在涨、日志是空的，运维只能等到 PG 恢复那一刻的那一行。
	if mid := logs(); strings.Contains(mid, "spool 丢弃") {
		t.Fatalf("③ 前置观察不成立：未跑观察者时就出现了丢弃日志: %s", mid)
	}

	// 绿：观察者一轮之后，丢弃被翻译成一行日志（含原因）。
	s.spool.refreshNow()
	out := logs()
	if !strings.Contains(out, "spool 丢弃 1 条") {
		t.Fatalf("③ 丢弃点没有日志 —— R349 的缺陷仍在。观察者输出:"+
			"\n%s", out)
	}
	if !strings.Contains(out, "单条待重放数据过大") {
		t.Errorf("③ 丢弃日志没带出原因（setLastErr 的文本必须被读出来）:"+
			"\n%s", out)
	}
	if !strings.Contains(out, "累计 1 条") {
		t.Errorf("③ 丢弃日志没给出累计值:"+
			"\n%s", out)
	}
	// 防刷屏：下一轮没有新丢弃，就不该再打一行。
	prev := logs()
	s.spool.refreshNow()
	if again := logs(); strings.Contains(again[len(prev):], "spool 丢弃") {
		t.Errorf("③ 无新丢弃时不应重复打日志（刷屏）:"+
			"\n%s", again[len(prev):])
	}
	t.Logf("③ 丢弃日志已出现且只出现一次")
}

// TestF290DropSinceStartupIsReported 覆盖「进程启动前已经丢过」的情形：
// 基线第一轮看到非零累计值时必须说出来，而不是把它当成 0 基线吞掉。
func TestF290DropSinceStartupIsReported(t *testing.T) {
	logs := f214CaptureLog(t)
	src := &f290CountingSource{st: db.SpoolStats{Enabled: true, Dropped: 4, LastError: "写 spool 文件失败（x 丢 1 条）"}}
	s := f290Server(t, src)
	s.spool.refreshNow()
	if out := logs(); !strings.Contains(out, "已有累计 4 条丢弃") {
		t.Errorf("启动时已有的丢弃没有被说出来:"+
			"\n%s", out)
	}
}

// ---------------------------------------------------------------- ④ 需登录的全量端点

// TestF290SpoolDetailRequiresAuth 钉住双向边界：
// 匿名拿 /api/health 的脱敏 spool 对象；dir/last_error 原文只在需登录的
// /api/spool 出现（与 dbgate/diskguard 对匿名端点的同一取舍）。
func TestF290SpoolDetailRequiresAuth(t *testing.T) {
	src := &f290CountingSource{st: db.SpoolStats{
		Enabled: true, Dir: `C:\install\data\spool`, PendingEntries: 2,
		Dropped: 1, LastError: `open C:\install\data\spool\spool-1.jsonl: denied`,
	}}
	s := f290Server(t, src)
	s.spool.refreshNow()

	// 无 token → 401（/api/spool 不在 auth.go 的免鉴权白名单里）。
	rec := httptest.NewRecorder()
	s.Handler().ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/api/spool", nil))
	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("④ 匿名 /api/spool = %d，want 401（它含绝对路径，不能匿名）", rec.Code)
	}

	// 有 token → 200 + 全量（含 dir 与 last_error 原文）。
	tok, err := signJWT(s.jwtKey)
	if err != nil {
		t.Fatal(err)
	}
	req := httptest.NewRequest(http.MethodGet, "/api/spool", nil)
	req.Header.Set("Authorization", "Bearer "+tok)
	rec2 := httptest.NewRecorder()
	s.Handler().ServeHTTP(rec2, req)
	if rec2.Code != http.StatusOK {
		t.Fatalf("④ 已登录 /api/spool = %d，want 200 (body=%s)", rec2.Code, rec2.Body.String())
	}
	var body map[string]any
	if err := json.Unmarshal(rec2.Body.Bytes(), &body); err != nil {
		t.Fatalf("④ /api/spool 不是 JSON: %v", err)
	}
	st, _ := body["stats"].(map[string]any)
	if st == nil {
		t.Fatalf("④ /api/spool 没有 stats 对象: %v", body)
	}
	if st["dir"] != `C:\install\data\spool` {
		t.Errorf("④ 需登录端点必须给出 dir（运维要靠它定位该清哪个目录），得到 %v", st["dir"])
	}
	if !strings.Contains(mustJSONString(st), "spool-1.jsonl") {
		t.Errorf("④ 需登录端点必须给出 last_error 原文，得到 %v", st["last_error"])
	}
	if body["observed"] != true {
		t.Errorf("④ observed = %v，want true", body["observed"])
	}
}

// TestF290SpoolDetailWithoutSpool 覆盖无 spool 的进程（无 PG / ARTEX_DB_SPOOL=0）：
// health 不凭空给 spool 键，既有契约也不受影响。
func TestF290SpoolDetailWithoutSpool(t *testing.T) {
	s := &Server{jwtKey: []byte("f290-no-spool-0000000000000")}
	rec := httptest.NewRecorder()
	s.Handler().ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/api/health", nil))
	body := f280Parse(t, rec.Body.Bytes())
	if _, has := body["spool"]; has {
		t.Errorf("无 spool 的进程不该凭空给 spool 键（会让人以为有积压可查）: %v", body["spool"])
	}
	// health 仍必须 200 且契约完整。
	if rec.Code != http.StatusOK || body["ok"] != true || body["service"] != "artex" {
		t.Errorf("无 spool 时 health 契约被破坏: code=%d body=%v", rec.Code, body)
	}
}

// TestF290ObserverNotYetRunDoesNotLie 覆盖"观察者还没跑完第一轮"：
// 键要在，但**不能**报 pending_entries=0（那是把"还没测"说成"没有积压"）。
func TestF290ObserverNotYetRunDoesNotLie(t *testing.T) {
	src := &f290CountingSource{st: db.SpoolStats{Enabled: true, PendingEntries: 9}}
	s := f290Server(t, src) // 刻意不调 refreshNow

	_, sp := f290HealthSpool(t, s)
	if sp == nil {
		t.Fatal("① 观察者未跑时也应给出 spool 键（否则消费者读不到这个维度）")
	}
	if sp["observed"] != false {
		t.Errorf("observed = %v，want false（还没测）", sp["observed"])
	}
	if v, has := sp["pending_entries"]; has {
		t.Errorf("未测时报出了 pending_entries=%v —— 把'还没测'说成'没有积压'就是 F290 要消灭的谎", v)
	}
}

// ---------------------------------------------------------------- ⑤ 改写假绿测试

// TestF275SpoolStatsExposed 原样只有 1 个断言（!st.Enabled），其余全是 t.Logf，
// 注释却写着"health 必须能报出积压与丢弃计数" —— R349 判定它与 F280 同形状：
// 可观测性的证据不存在。这里把它改成真断言（≥5 条），并且断言的是**端点**，
// 不是内存结构体本身（后者从来不是缺的东西）。
func TestF275SpoolStatsExposed(t *testing.T) {
	d := f275DeadPG(t)

	// 断言 1：spool 默认启用。
	st := d.SpoolStats()
	if !st.Enabled {
		t.Fatalf("① 默认应启用 spool，得到 %+v", st)
	}

	// 断言 2：目录必须落在 <data>/spool 且非空（可观测的定位信息）。
	if st.Dir == "" || !strings.HasSuffix(st.Dir, "spool") {
		t.Fatalf("② spool 目录不可观测: %q", st.Dir)
	}

	// 断言 3：**端点**必须真的暴露这个结构 —— 这是原版缺失的那条。
	// 走生产接线，顺带断言"观察者真的被接上了"。
	s, wired := f290ServerWired(t, d)
	if !wired {
		t.Fatalf("③ 生产接线缺失：startSpoolObserver 返回 false")
	}
	s.spool.refreshNow()
	body, sp := f290HealthSpool(t, s)
	if sp == nil {
		t.Fatalf("③ /api/health 没有 spool 键 —— 原版注释声称的'health 必须能报出积压'从未成立")
	}

	// 断言 4：Dropped 的语义（计数而非布尔），并且 health 读到的就是它。
	before := sp["dropped"]
	if before != float64(0) {
		t.Fatalf("④ 新句柄 dropped 应为 0，得到 %v", before)
	}
	huge := strings.Repeat("x", 9<<20)
	if d.DeferSpool(db.SpoolTypeLLMHealth, map[string]string{"blob": huge}) {
		t.Fatal("④ 前提不成立：超大条目不该被接管")
	}
	s.spool.refreshNow()
	_, sp2 := f290HealthSpool(t, s)
	if got := sp2["dropped"]; got != float64(1) {
		t.Errorf("④ 丢弃后 health 的 dropped = %v，want 1（必须跟着真实计数器走）", got)
	}
	if sp2["last_error_present"] != true {
		t.Error("④ 丢弃后 last_error_present 应为 true")
	}

	// 断言 5：既有契约字段仍在（加 spool 不得破坏 ok/service/version）。
	for _, k := range []string{"ok", "service", "version"} {
		if _, has := body[k]; !has {
			t.Errorf("⑤ 契约破坏：health 缺 %q", k)
		}
	}
	t.Logf("⑤ 端点暴露: spool=%v", sp2)
}
