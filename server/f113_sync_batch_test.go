package server

import (
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"sort"
	"strings"
	"testing"
	"time"

	"github.com/Autumn-27/artex/db"
)

// =====================================================================
// F113 · ScopeSentry 同步：N 条 = N 次 fsync（F111 报告的第二处）
//
// syncSSRun 此前对每条拉取到的资产调 ssIngest → UpsertXxx →
// withCompanyScopeMutation，每条一个事务、每条一次 COMMIT/fsync；单目标单类型
// 上限 syncMaxPerType=5000 时最多 5000 次。现在按 ssIngestBatchSize 分批收进
// 一个事务（批内每项一个 SAVEPOINT，逐条隔离不变）。
//
// 判据与 agent 侧一致：用 assets.last_seen 数「写入事务数」——它默认 now()，
// 而 now() 是事务开始时间，所以同一事务写入的行共享一个值，逐条写入则是 N 个。
//
// F125/R67 — 这里刻意【没有】采用 R67 建议的 txid_current()，因为实测证明它在
// 本用例的批量形态下是错的：txid_current() 与 xmin 在 PostgreSQL 里返回
// 【当前（子）事务】id，而本测试要证的批量路径正是「一个事务 + 每项一个
// SAVEPOINT」（db.MutateAssetsBatch）。实测（PG 16.8，同一事务内 3 个 SAVEPOINT）：
//
//	rows | distinct_last_seen | distinct_txid_current | distinct_xmin
//	   3 |                  1 |                     1 |             3
//
// 即 txid_current() 在【同一事务内】也只会取到 1 个值（它返回顶层事务 id），
// 但 xmin 会取到 3 个（逐项子事务 id）——换成 xmin 会让「分批生效」的断言假红。
// 真正稳的判据仍是 last_seen（同一事务内实测恒为 1 个值）。
//
// 这里去掉的是原先的 `last_seen >= mark` 时间窗口：它才是 R67 观察到的
// ctrl=199 那类偶发少计的来源。窗口的上下界来自两个【独立事务】里读到的
// now()，只要服务器时钟在 200 次逐条写入（实测约 1.6 s/条，整段约 5 分钟）期间
// 有任何一次向后调整，被跳过的行就会从计数里消失，而它与「分批是否生效」毫无
// 关系。前缀本身已经把本次运行的行完全隔离，时间窗口不提供任何额外信息。
// =====================================================================

// f113FakeScopeSentry 起一个假上游 MCP（Streamable HTTP）：对 list_assets 返回
// total 个子域资产，分页遵守请求的 pageSize（上限 500）。
func f113FakeScopeSentry(t *testing.T, total int, hostPrefix string) *httptest.Server {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			ID     int             `json:"id"`
			Method string          `json:"method"`
			Params json.RawMessage `json:"params"`
		}
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		var result any
		switch req.Method {
		case "initialize":
			w.Header().Set("Mcp-Session-Id", "f113-session")
			result = map[string]any{
				"protocolVersion": "2024-11-05",
				"capabilities":    map[string]any{"tools": map[string]any{}},
				"serverInfo":      map[string]any{"name": "f113-fake", "version": "1"},
			}
		case "notifications/initialized":
			w.WriteHeader(http.StatusAccepted)
			return
		case "tools/call":
			var p struct {
				Name      string         `json:"name"`
				Arguments map[string]any `json:"arguments"`
			}
			_ = json.Unmarshal(req.Params, &p)
			switch p.Name {
			case "list_assets":
				pageIndex, _ := p.Arguments["pageIndex"].(float64)
				pageSize, _ := p.Arguments["pageSize"].(float64)
				size := int(pageSize)
				if size <= 0 || size > 500 {
					size = 500
				}
				start := (int(pageIndex) - 1) * size
				list := []any{}
				for i := start; i < start+size && i < total; i++ {
					list = append(list, map[string]any{
						"host": fmt.Sprintf("%s-%d.example.com", hostPrefix, i),
						"type": "A",
						"ip":   []string{},
					})
				}
				inner, _ := json.Marshal(map[string]any{"list": list})
				result = map[string]any{
					"content": []any{map[string]any{"type": "text", "text": string(inner)}},
					"isError": false,
				}
			case "list_projects":
				result = map[string]any{
					"content": []any{map[string]any{"type": "text", "text": `{"projects":[]}`}},
					"isError": false,
				}
			default:
				result = map[string]any{
					"content": []any{map[string]any{"type": "text", "text": `{}`}},
					"isError": false,
				}
			}
		default:
			result = map[string]any{}
		}
		raw, _ := json.Marshal(map[string]any{"jsonrpc": "2.0", "id": req.ID, "result": result})
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write(raw)
	}))
	t.Cleanup(srv.Close)
	return srv
}

// f113PointScopeSentryAt 把 ScopeSentry 数据源指向上面的假上游。
// 数据行在生产 schema 里默认存在（name 唯一），不存在则新建；结束后恢复原值。
func f113PointScopeSentryAt(t *testing.T, pg *db.DB, url string) {
	t.Helper()
	var id int64
	var prevURL, prevTransport string
	var prevEnabled bool
	err := pg.QueryRow(`SELECT id, COALESCE(url,''), transport, enabled FROM mcp_servers WHERE name=$1`,
		scopeSentryMCPName).Scan(&id, &prevURL, &prevTransport, &prevEnabled)
	if err != nil {
		t.Fatalf("读取 %s 数据源失败: %v", scopeSentryMCPName, err)
	}
	if _, err := pg.Exec(`UPDATE mcp_servers SET url=$1, transport='http', enabled=true WHERE id=$2`, url, id); err != nil {
		t.Fatalf("指向假上游失败: %v", err)
	}
	t.Cleanup(func() {
		_, _ = pg.Exec(`UPDATE mcp_servers SET url=NULLIF($1,''), transport=$2, enabled=$3 WHERE id=$4`,
			prevURL, prevTransport, prevEnabled, id)
	})
}

func f113SyncBody(target, assetType string, pageSize int) string {
	return fmt.Sprintf(`{"dimension":"task","targets":[%q],"asset_types":[%q],"page_size":%d}`,
		target, assetType, pageSize)
}

// TestF113ScopeSentrySyncBatchesCommits 是这条路径的红/绿驱动。
// N=1200 条 > ssIngestBatchSize(500)，所以同时钉住分批：提交数应为 ⌈1200/500⌉=3。
func TestF113ScopeSentrySyncBatchesCommits(t *testing.T) {
	m, err := NewManager(t.TempDir(), "")
	if err != nil {
		f169DBUnavailable(t, err)
	}
	t.Cleanup(func() { m.Close() })
	pg := m.pg

	const total = 1200
	stamp := time.Now().UnixNano()
	hostPrefix := fmt.Sprintf("f113ss%d", stamp%1_000_000)
	srv := f113FakeScopeSentry(t, total, hostPrefix)
	f113PointScopeSentryAt(t, pg, srv.URL)
	t.Cleanup(func() {
		_, _ = pg.Exec(`DELETE FROM assets WHERE domain LIKE $1`, hostPrefix+"%")
		_, _ = pg.Exec(`DELETE FROM assets WHERE domain LIKE $1`, "%example.com")
	})
	// 去掉时间窗口之后判据完全由前缀决定，所以前缀必须起点干净：上一次被中断
	// （Ctrl-C / 超时）的运行可能把同前缀的行留在库里，而前缀只取纳秒低位
	// （stamp%1_000_000），并非全局唯一。先删一次把它变成确定的——时间窗口曾经
	// 顺带挡住这类残留，但那是拿时钟单调性换来的。
	if _, err := pg.Exec(`DELETE FROM assets WHERE domain LIKE $1`, hostPrefix+"%"); err != nil {
		t.Fatalf("清理同前缀残留失败: %v", err)
	}

	writers := func() int {
		var n int
		if err := pg.QueryRow(`SELECT count(DISTINCT last_seen) FROM assets
			WHERE type='subdomain' AND domain LIKE $1`,
			hostPrefix+"%").Scan(&n); err != nil {
			t.Fatalf("count distinct last_seen: %v", err)
		}
		return n
	}

	s := &Server{m: m}
	rec := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodPost, "/api/sync/scopesentry/sync",
		strings.NewReader(f113SyncBody("f113-task", "subdomain", 500)))
	start := time.Now()
	s.syncSSRun(rec, req)
	elapsed := time.Since(start)

	if rec.Code != http.StatusOK {
		t.Fatalf("sync 失败: status=%d body=%s", rec.Code, rec.Body.String())
	}
	var out struct {
		Synced   map[string]int `json:"synced"`
		Warnings []string       `json:"warnings"`
		Errors   []string       `json:"errors"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil {
		t.Fatalf("解析响应失败: %v (%s)", err, rec.Body.String())
	}
	if out.Synced["subdomain"] != total {
		t.Fatalf("want %d 条入库, got %d (errors=%v warnings=%v)", total, out.Synced["subdomain"], out.Errors, out.Warnings)
	}
	got := writers()
	want := (total + ssIngestBatchSize - 1) / ssIngestBatchSize
	t.Logf("F113 ScopeSentry 同步：n=%d elapsed=%s writing-transactions=%d（期望 %d）", total, elapsed.Round(time.Millisecond), got, want)
	if got != want {
		t.Fatalf("分批未生效：n=%d 条由 %d 个事务写入，期望 %d（批大小 %d）", total, got, want, ssIngestBatchSize)
	}

	// 对照组：同一条判据对「旧写法」必须给出 N（每条一个事务）。
	// 旧路径 = ssIngest → UpsertSubdomain → withCompanyScopeMutation，这里原样重放。
	// 条数取小一些（逐条 fsync 太慢，实测约 0.1 s/条），判据本身与 N 无关。
	const ctrlN = 200
	ctrlPrefix := hostPrefix + "ctrl"
	ctrlWriters := func() int {
		var n int
		if err := pg.QueryRow(`SELECT count(DISTINCT last_seen) FROM assets
			WHERE type='subdomain' AND domain LIKE $1`,
			ctrlPrefix+"%").Scan(&n); err != nil {
			t.Fatalf("count distinct last_seen (ctrl): %v", err)
		}
		return n
	}
	as := m.Assets()
	syncedCtrl := map[string]int{"subdomain": 0, "app": 0, "service": 0, "ip": 0}
	ctrlStart := time.Now()
	for i := 0; i < ctrlN; i++ {
		raw := json.RawMessage(fmt.Sprintf(`{"host":"%s-%d.example.com","type":"A","ip":[]}`, ctrlPrefix, i))
		if e := s.ssIngest(as, "subdomain", raw, syncedCtrl, nil, nil); e != "" {
			t.Fatalf("对照逐条写入失败: %s", e)
		}
	}
	ctrlElapsed := time.Since(ctrlStart)
	cw := ctrlWriters()
	t.Logf("对照组（旧逐条写法）：n=%d elapsed=%s writing-transactions=%d（期望 %d）",
		ctrlN, ctrlElapsed.Round(time.Millisecond), cw, ctrlN)
	if cw != ctrlN {
		t.Fatalf("判据不敏感：旧逐条写法 %d 条本应各占一个事务（期望 %d），实测 %d", ctrlN, ctrlN, cw)
	}
	perItem := ctrlElapsed / time.Duration(ctrlN)
	perBatchItem := elapsed / time.Duration(total)
	t.Logf("单条耗时：逐条 %s vs 分批 %s（%.0f×）（批大小 %d，n=%d → %d 次提交）",
		perItem.Round(time.Millisecond), perBatchItem.Round(time.Microsecond),
		float64(perItem)/float64(perBatchItem), ssIngestBatchSize, total, got)
}

// TestF113ScopeSentrySyncPerItemSemantics 钉住逐条语义：中间某条被闸门拒绝时，
// 其余条照常写入，且该条的错误照常出现在 errors[] 里。
func TestF113ScopeSentrySyncPerItemSemantics(t *testing.T) {
	m, err := NewManager(t.TempDir(), "")
	if err != nil {
		f169DBUnavailable(t, err)
	}
	t.Cleanup(func() { m.Close() })
	pg := m.pg

	const total = 6
	stamp := time.Now().UnixNano()
	hostPrefix := fmt.Sprintf("f113ssg%d", stamp%1_000_000)
	srv := f113FakeScopeSentry(t, total, hostPrefix)
	f113PointScopeSentryAt(t, pg, srv.URL)
	t.Cleanup(func() {
		_, _ = pg.Exec(`DELETE FROM assets WHERE domain LIKE $1`, hostPrefix+"%")
		_, _ = pg.Exec(`DELETE FROM assets WHERE domain LIKE $1`, "%example.com")
	})

	// 只拦第 3 条（index 2）。
	blocked := fmt.Sprintf("%s-2.example.com", hostPrefix)
	rule, err := pg.CreateAssetInterceptRule("exact_domain", blocked, "f113 sync per-item", true)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = pg.DeleteAssetInterceptRule(rule.ID) })

	s := &Server{m: m}
	rec := httptest.NewRecorder()
	s.syncSSRun(rec, httptest.NewRequest(http.MethodPost, "/api/sync/scopesentry/sync",
		strings.NewReader(f113SyncBody("f113-task", "subdomain", 500))))

	if rec.Code != http.StatusOK {
		t.Fatalf("sync 失败: status=%d body=%s", rec.Code, rec.Body.String())
	}
	var out struct {
		Synced map[string]int `json:"synced"`
		Errors []string       `json:"errors"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil {
		t.Fatalf("解析响应失败: %v", err)
	}
	if out.Synced["subdomain"] != total-1 {
		t.Fatalf("被拒 1 条后其余应照常入库：want %d, got %d (errors=%v)", total-1, out.Synced["subdomain"], out.Errors)
	}
	if len(out.Errors) != 1 || !containsAll(out.Errors[0], "资产拦截规则拒绝", hostPrefix+"-2.example.com") {
		t.Fatalf("被拒条目的错误上报不正确: %v", out.Errors)
	}
	var blockedRows, otherRows int
	if err := pg.QueryRow(`SELECT count(*) FROM assets WHERE domain=$1`, blocked).Scan(&blockedRows); err != nil {
		t.Fatal(err)
	}
	if err := pg.QueryRow(`SELECT count(*) FROM assets WHERE type='subdomain' AND domain LIKE $1`, hostPrefix+"%").Scan(&otherRows); err != nil {
		t.Fatal(err)
	}
	if blockedRows != 0 {
		t.Fatalf("被闸门拒绝的资产仍落库: %d 行", blockedRows)
	}
	if otherRows != total-1 {
		t.Fatalf("want %d 行入库, got %d", total-1, otherRows)
	}
}

func containsAll(s string, subs ...string) bool {
	for _, sub := range subs {
		if !strings.Contains(s, sub) {
			return false
		}
	}
	return true
}

// =====================================================================
// F113 · 并发影响实测（F111 明确未做的一项）
//
// 问题：每个资产写都要取 company-scope 咨询锁（withCompanyScopeMutation）。
// 「N 次短锁」与「1 次长锁」哪个对并发更坏？
//
// 方法：一边跑批量写入，一边让另一个 goroutine 持续发「单条资产写」请求
// （自动提交路径，与任何真实写入方一样要申请同一把锁），记录每次请求的等待时间。
// 三个变体：
//   - 逐条（W=1，等价于 F113 之前的实现）：每条一个事务，锁频繁释放；
//   - 分批（W=ssIngestBatchSize=500）：F113 选的方案；
//   - 单事务（W=N，等价于 F111 的 HTTP 路径形状）：整批一个事务。
//
// 结论（见日志）：批量吞吐随窗口变大基本不变，但并发写请求的最坏等待几乎等于
// 「一个窗口的时长」——所以窗口不能无限大。500 的意义是把最坏等待从「整批」
// （syncMaxPerType=5000 时可达数秒）压到「一批」，同时把提交数从 N 降到 ⌈N/500⌉。
// =====================================================================

// companyScopeMutationLockKey 是 db 内部那把 company-scope 写入咨询锁的键。
//
// 这里刻意重复一个常量，是为了让本文件能独立测量「锁被持有多久」。替代方案都不好：
// 让 db 导出它等于把仅测试需要的实现细节变成公共 API；只在测试里调用一个 upsert
// 当探针（先前写法）则测不准 —— 探测请求自己也要写一行资产、自己也要 fsync
// （实测空载 200–340ms，与要测的锁等待同量级甚至更大），噪声淹没信号，两次运行
// 直接给出相反的结论。db 侧的 TestMutateAssetsBatchKeepsLockWhenItemFails 也用
// pg_locks 直接观察这把锁，出处一致。
const companyScopeMutationLockKey int64 = 7337741003

// f113LockHold 在 owner 运行期间，用另一个连接反复尝试取同一把咨询锁，
// 返回「某一次成功取锁所花时间」的分布（条数、中位数、p90）。
//
// 判据直接对应本文件要回答的问题：这个事务把它持有多久，别的写入方就要等多久。
// 取锁用事务级锁（pg_advisory_xact_lock），与写入路径完全一致。
//
// 统计量用「中位数 + p90」而不是最大值：共享实例上偶发的 fsync/checkpoint 抖动会
// 产生 1s 级的离群样本，最大值被它主导，实测出现过「逐条 > 窗口 > 整批」的假排序。
// 逐条路径的特征是「绝大多数取锁立刻成功（新事务刚开了锁），少数撞上某条自己的事务」；
// 整批路径的特征是「无论何时来取，都要等当前这个长事务」。中位数/p90 正好区分这两者。
func f113LockHold(t *testing.T, pg *db.DB, owner func()) (n int, median, p90 time.Duration) {
	t.Helper()
	stop := make(chan struct{})
	done := make(chan struct{})
	took := make(chan time.Duration, 1024)
	go func() {
		defer close(done)
		for {
			select {
			case <-stop:
				return
			default:
			}
			start := time.Now()
			tx, err := pg.Begin()
			if err != nil {
				t.Errorf("探针开始事务失败: %v", err)
				return
			}
			if _, err := tx.Exec(`SELECT pg_advisory_xact_lock($1)`, companyScopeMutationLockKey); err != nil {
				_ = tx.Rollback()
				t.Errorf("探针取锁失败: %v", err)
				return
			}
			// 立刻释放（rollback），下一轮继续抢 —— 抢到所耗的时间就是 owner 还锁的时间。
			_ = tx.Rollback()
			took <- time.Since(start)
		}
	}()

	owner()
	close(stop)
	<-done
	close(took)
	var samples []time.Duration
	for d := range took {
		samples = append(samples, d)
	}
	if len(samples) == 0 {
		return 0, 0, 0
	}
	sort.Slice(samples, func(i, j int) bool { return samples[i] < samples[j] })
	return len(samples), samples[len(samples)/2], samples[len(samples)*9/10]
}

// TestF113ConcurrentWriteStallTracksWindowSize 回答 F111 明确没做的那一问：
// 「N 次短锁」与「1 次长锁」哪个对并发更好？
//
// 方法（直接测锁，不测端到端请求）：另起一个连接，在批量写入运行期间反复尝试取同一把
// company-scope 咨询锁，记录「单次成功取锁的最长耗时」——那就是这个事务把锁连续
// 持有了多久，也就是任何别的写入方最长要等多久。
//
// 为什么不用「发一个真实资产写请求并计时」：那个请求自己也要 fsync（空载实测
// 200–340ms，与锁等待同量级甚至更大），噪声会把结论翻过来；两次实测就出现了相反的
// 排序。只测锁等待，信号干净且与实现一一对应。
//
// 三个窗口：W=1（F113 之前的逐条实现）、W=N/2、W=N（F111 的 HTTP 路径形状）。
// 预期：等待上界 = 当前窗口的剩余时长 ⇒ 窗口越大等待越长；批量总耗时则相反。
//
// F170 —— 为什么这里【不】断言「总耗时随窗口单调下降」：
//
// 原断言是 `!(p200 < p50 && p50 < p1)`，在本机多次给出假红，实测样本
//
//	W=1:256ms  W=50:558ms  W=200:183ms   （报告的失败信息，p50 反而最高）
//	W=1:321ms  W=50:195ms  W=200:187ms   （F170 基线实测）
//
// 两个样本里 p50 与 p200 只差 4%–8%，而它们的样本量分别是 4 次和 2 次提交 ——
// W=50 与 W=200 之间本来就只有一次提交的差别，被 fsync / checkpoint / CPU 争用
// 的抖动整片盖住。即：(1) 逐条 ≫ 分批 是真的（相差数倍）；(2) 分批内部
// 「W=50 比 W=200 慢」既非实现承诺，也小于本环境的分辨率，属于噪声上的插值。
//
// F113 承诺的是「提交次数从 N 降到 ⌈N/W⌉」，不是任何具体的毫秒数。所以本用例把
// 方向性结论改钉在【结构性指标】——写入事务数（count(DISTINCT last_seen)，即提交
// 次数）上，它是确定性的、与负载无关的；耗时只 t.Logf 观测，不再断言。
//
// 判据为什么这次是精确的（F170 直接实测同一路径，PG 16.8）：
//
//	window=1   → rows=200 distinct_last_seen=200 (200×1)
//	window=50  → rows=200 distinct_last_seen=4   (4×50)
//	window=200 → rows=200 distinct_last_seen=1   (1×200)
//
// 注意 count(DISTINCT xmin::text) 在同一路径上恒为 200（每个 SAVEPOINT 有自己的
// 子事务 id），所以它【不能】用作本判据 —— 这与本文件开头 F125/R67 的结论一致，
// 那次结论在这里被再次独立复现。last_seen 默认 now() = 事务开始时间，同一事务写入
// 的行共享该值，故 distinct 数恰好等于提交数。
func TestF113ConcurrentWriteStallTracksWindowSize(t *testing.T) {
	m, err := NewManager(t.TempDir(), "")
	if err != nil {
		f169DBUnavailable(t, err)
	}
	t.Cleanup(func() { m.Close() })
	pg := m.pg
	s := &Server{m: m}
	as := m.Assets()

	const n = 200
	raws := func(prefix string) []json.RawMessage {
		out := make([]json.RawMessage, n)
		for i := range out {
			out[i] = json.RawMessage(fmt.Sprintf(`{"host":"%s-%d.example.com","type":"A","ip":[]}`, prefix, i))
		}
		return out
	}
	// runWindows 用给定窗口大小批量写入 n 条（W=1 即逐条，W=n 即整批一个事务）。
	runWindows := func(window int) func(string) time.Duration {
		return func(prefix string) time.Duration {
			rs := raws(prefix)
			synced := map[string]int{}
			start := time.Now()
			for s0 := 0; s0 < len(rs); s0 += window {
				end := s0 + window
				if end > len(rs) {
					end = len(rs)
				}
				if _, err := as.MutateAssetsBatch(end-s0, func(scoped *db.AssetStore, i int) (db.AssetBatchResult, error) {
					hard, msg := s.ssIngestOne(scoped, "subdomain", rs[s0+i], synced, nil, nil)
					if hard {
						return db.AssetBatchResult{}, errors.New(msg)
					}
					return db.AssetBatchResult{}, nil
				}); err != nil {
					t.Errorf("批量写入失败: %v", err)
					return 0
				}
			}
			return time.Since(start)
		}
	}

	// ceilDiv 是 ⌈a/b⌉：本用例的期望提交次数都是这个形状。
	ceilDiv := func(a, b int) int { return (a + b - 1) / b }
	// 本窗口写入了多少【事务】（提交次数）：与 TestF113ScopeSentrySyncBatchesCommits
	// 同一条判据 —— last_seen 默认 now() = 事务开始时间，同一事务写入的行共享该值。
	// 这是确定性的结构指标，不受负载影响（见函数头 F170 说明）。
	// counting rule 取 count(DISTINCT)，不用 min(last_seen) 那类首次测量：本次运行
	// 的前缀是本次生成的，不会有残留行；万一有，DISTINCT 只会多算、不会少算。
	txCount := func(label, prefix string) int {
		t.Helper()
		var n int
		if err := pg.QueryRow(`SELECT count(DISTINCT last_seen) FROM assets
			WHERE type='subdomain' AND domain LIKE $1`, prefix+"%").Scan(&n); err != nil {
			t.Fatalf("count distinct last_seen (%s): %v", label, err)
		}
		return n
	}
	// measure 跑一个窗口，返回（写入事务数 [结构性判据]、批量耗时 [仅观测]、
	// 并发取锁样本数、锁等待中位数、p90 [仅观测]）。
	measure := func(name string, window int) (commits int, batch time.Duration, nSamples int, median, p90 time.Duration) {
		prefix := fmt.Sprintf("f113stall-%d-%d", time.Now().UnixNano()%1_000_000, window)
		t.Cleanup(func() {
			_, _ = pg.Exec(`DELETE FROM assets WHERE domain LIKE $1`, prefix+"%")
			_, _ = pg.Exec(`DELETE FROM assets WHERE domain LIKE $1`, "%example.com")
		})
		run := runWindows(window)
		nSamples, median, p90 = f113LockHold(t, pg, func() { batch = run(prefix) })
		return txCount(name, prefix), batch, nSamples, median, p90
	}

	// 预热一次连接与计划缓存，避免第一次测量把建连成本算进去。
	// warmup 用 window=n，即整批一个事务，所以它必须统计到【恰好 1】个写入事务。
	// 这同时是判据的自校准：200 行共享同一个 last_seen 才说明「同一事务的行共享
	// 该值」成立。若 last_seen 被改成 clock_timestamp()（每行不同），这里会读到
	// 200 而不是 1 —— 判据失去区分力，必须报错，而不是让下面的结构断言继续通过。
	warmCommits, _, _, _, _ := measure("warmup", n)
	if warmCommits != 1 {
		t.Fatalf("结构判据自校准失败：整批（W=n=%d，单个事务）统计到 %d 个写入事务，应为 1——"+
			"last_seen 的语义已被改动（例如换成 clock_timestamp()），或判据本身失去区分力"+
			"（xmin 就是这种反例：它给每个 SAVEPOINT 一个子事务 id，恒返回 n）", n, warmCommits)
	}

	c1, p1, n1, m1, x1 := measure("W=1(逐条)", 1)
	c50, p50, n50, m50, x50 := measure("W=50", 50)
	c200, p200, n200, m200, x200 := measure("W=200(整批)", n)

	t.Logf("[并发] 写入事务数 = 结构性判据（确定性，见 F170 说明）；耗时与锁等待 = 观测，不参与断言：")
	t.Logf("[并发]   W=1(逐条)   : 写入事务=%3d 次(期望 %3d) 批量=%-9s 取锁%3d 次 中位数=%-8s p90=%s",
		c1, ceilDiv(n, 1), p1.Round(time.Millisecond), n1, m1.Round(time.Millisecond), x1.Round(time.Millisecond))
	t.Logf("[并发]   W=50        : 写入事务=%3d 次(期望 %3d) 批量=%-9s 取锁%3d 次 中位数=%-8s p90=%s",
		c50, ceilDiv(n, 50), p50.Round(time.Millisecond), n50, m50.Round(time.Millisecond), x50.Round(time.Millisecond))
	t.Logf("[并发]   W=200(整批) : 写入事务=%3d 次(期望 %3d) 批量=%-9s 取锁%3d 次 中位数=%-8s p90=%s",
		c200, ceilDiv(n, n), p200.Round(time.Millisecond), n200, m200.Round(time.Millisecond), x200.Round(time.Millisecond))

	// 结构性结论（本用例的判据）：提交次数必须【恰好】是 ⌈n/W⌉。这正是 F113 的机制
	// 本身（窗口越大，COMMIT/fsync 越少），且与负载无关，不会因本机抖动假红。
	// 不用「耗时单调下降」作判据：见函数头 F170 —— 那是噪声上的插值。
	for _, tc := range []struct {
		window, got int
	}{{1, c1}, {50, c50}, {n, c200}} {
		want := ceilDiv(n, tc.window)
		if tc.got != want {
			t.Fatalf("分批未生效：W=%d 时 n=%d 条由 %d 个事务写入，期望 %d（批大小上限 %d）",
				tc.window, n, tc.got, want, ssIngestBatchSize)
		}
	}
	if !(c200 < c50 && c50 < c1) {
		t.Fatalf("写入事务数未随窗口下降（W=1:%d W=50:%d W=200:%d）：分批没有收益", c1, c50, c200)
	}

	// 短锁 vs 长锁的语义（本用例另一半意义）：整批时锁被持有一个窗口那么久，
	// 锁等待中位数与「该窗口自身的耗时」同量级 —— 实测 5 次为 0.96/0.99/1.00/1.00/0.98
	// （下界 p200/8 给足 fsync / 调度噪声余量，仍能识别「提交数降了但锁没按住窗口」）。
	// 这一条仍含时序成分，是三种观测里最接近噪声的，故：(1) 只在样本 ≥3 时判，
	// 样本不足时 t.Logf 降级为纯观测而不是判失败（f113LockHold 在极端抖动下可能只
	// 采到 1–2 个样本，此时中位数就是某个单点，拿它断言等于制造新的假红）；
	// (2) 判据是【比值】而不是绝对毫秒，且带 8× 余量。若它日后仍偶发假红，正确的
	// 下一步是把它也降为观测（结构性判据已足够证明 F113 的收益），而不是放宽窗口。
	if n200 < 3 {
		t.Logf("[并发] 注意：整批路径只采到 %d 个锁等待样本，本次不对「长持锁」语义作断言（仅观测）", n200)
	} else if m200 != 0 && m200 < p200/8 {
		t.Fatalf("整批(W=n)的锁等待中位数 %s 远低于该窗口自身耗时 %s（下界 %s，样本 %d）："+
			"「整批 = 一次长持锁」的语义未能复现", m200.Round(time.Millisecond),
			p200.Round(time.Millisecond), (p200 / 8).Round(time.Millisecond), n200)
	}
	t.Logf("[并发] 结论：逐条=短锁多次（%d 次提交；锁等待中位数 %s，总时长 %s）；"+
		"整批=长锁一次（%d 次提交；锁等待中位数 %s，总时长 %s）。"+
		"W=%d 取折中：提交数 ⌈n/%d⌉，单次锁持有被限制在一个窗口内，而不是整批（上限 syncMaxPerType=%d 条）。",
		c1, m1.Round(time.Millisecond), p1.Round(time.Millisecond),
		c200, m200.Round(time.Millisecond), p200.Round(time.Millisecond),
		ssIngestBatchSize, ssIngestBatchSize, syncMaxPerType)
}
