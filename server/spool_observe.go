package server

// F290 · spool 的可观测性。
//
// R349 确证的缺陷（本文件修的正是它）：
//
//	① db/spool.go 有 7 个丢弃点，其中 6 个只调 setLastErr、**不打日志**
//	   （392 序列化失败 / 397 单条过大 / 418 内存队列满 / 463 序列化失败 /
//	    499 打开片段失败 / 519 写片段失败），只有 583（超限删最旧片段）打了一行。
//	② SpoolStats 结构一共有 Dir/Enabled/MemOnlyPending/DiskFiles/DiskBytes/
//	   PendingEntries/Deferred/Replayed/Dropped/ReplayErrs/Quarantine/LastError
//	   十几个字段，却没有任何端点暴露它 —— /api/health 的 body 里没有 spool 键。
//	③ 于是「丢了多少条」只在 PG 恢复那一刻的那一行日志里出现过一次；进程在
//	   PG 挂掉期间丢数据，运维在恢复之前**完全无从得知**。
//	④ server/f275_spool_test.go:98 那个名为 SpoolStatsExposed 的断言函数
//	   （注释写着"health 必须能报出积压与丢弃计数"）实际只有 1 个断言，
//	   其余全是 t.Logf —— 与 F280 同一种形状：可观测性的证据不存在。
//
// 本文件的修法：
//
//	A. 后台观察者（spoolObserver）周期性取一次 SpoolStats，缓存成脱敏快照；
//	   /api/health 读缓存（绝不每请求扫盘），新增 spool 键。
//	B. 观察者同时是**丢弃点的日志出口**：Dropped 增长即打一行「spool 丢弃 N 条」，
//	   连同 getLastErr 的文本一起打出来。db/spool.go 归 F289 在改，不能在里面
//	   逐点加日志；而 6 个丢弃点全都只做两件事 —— Add(1) 与 setLastErr ——
//	   所以"计数增长 + 最近错误"就是它们留下的全部痕迹，在这里被翻译成日志。
//	C. 需登录的 /api/spool 给全量（含 dir 与 last_error 原文）。
//
// 为什么 health 不直接调 SpoolStats()：它会 os.ReadDir(spool 目录) 并对**每个
// 片段逐行扫一遍**只为了数出 PendingEntries —— 代价与积压成正比，而 health 会被
// 探针/前端高频轮询。F280 ④ 已经钉住"端点只读内存快照，绝不 ping DB"，同一条
// 纪律对 spool 同样成立（见 TestF290HealthNeverScansSpool）。
//
// 为什么 health 的 spool 对象**不含** dir 与 last_error 原文：两者都会泄露安装
// 布局。dir 是绝对路径；last_error 里的 %v 来自 os 错误（"open C:\\...\\data\\spool\\
// spool-1.jsonl: Access is denied"），同样带绝对路径。/api/health 是**匿名**端点，
// auth.go 只放行 /api/auth/* 与它；dbgate.go（db 对象不给 last_error）与
// diskguard.go（view(false) 不给卷标识/绝对路径）对同一个问题已有定论，这里沿用。
// 全量在需登录的 /api/spool。

import (
	"context"
	"log"
	"net/http"
	"os"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/Autumn-27/artex/db"
	"github.com/Autumn-27/artex/panicsafe"
)

// spoolStatsSource 是观察者唯一需要的能力：取一份 spool 快照。
// 抽成接口是为了测试能注入"数调用次数"的假源，从而证明 health 请求路径
// 不会扫盘（TestF290HealthNeverScansSpool）。*db.DB 直接满足它。
type spoolStatsSource interface {
	SpoolStats() db.SpoolStats
}

// spoolObserveInterval 默认 10s：比 spool 的重放轮询（15s）略密，使"恢复后立刻
// 重放"那一刻的丢弃/积压尽快反映到 health 与日志里；又足够稀，让一次快照里的
// 逐片段行数扫描相对停机时长可忽略。ARTEX_SPOOL_OBSERVE_SEC 可调。
const spoolObserveDefaultInterval = 10 * time.Second

func spoolObserveIntervalFromEnv() time.Duration {
	v := strings.TrimSpace(os.Getenv("ARTEX_SPOOL_OBSERVE_SEC"))
	if v == "" {
		return spoolObserveDefaultInterval
	}
	n, err := strconv.Atoi(v)
	if err != nil || n < 1 {
		log.Printf("[spool] ARTEX_SPOOL_OBSERVE_SEC=%q 无效，按默认 %s", v, spoolObserveDefaultInterval)
		return spoolObserveDefaultInterval
	}
	if n > 3600 {
		n = 3600
	}
	return time.Duration(n) * time.Second
}

// startSpoolObserver 是**唯一**的接线点：生产（server.New）与测试都调它，
// 于是"观察者到底接上了没有"这件事本身也被测试覆盖。返回是否接上。
//
// pg 为 nil 或 spool 未启用（ARTEX_DB_SPOOL=0 / 没有 data 目录）时不接：
// 此时 health 不给 spool 键 —— 一个恒 Enabled=false 的 spool 对象只会让人以为
// "有积压可查，而它恰好是 0"。
func (s *Server) startSpoolObserver(pg *db.DB, ctx context.Context) bool {
	if s == nil || pg == nil || !pg.SpoolEnabledNow() {
		return false
	}
	s.spool = newSpoolObserver(pg)
	panicsafe.Go("spool-observe-loop", func() { s.spool.Run(ctx) })
	return true
}

// spoolObserver 周期性缓存 spool 快照// spoolObserver 周期性缓存 spool 快照，并把 Dropped 的增长翻译成日志。
// 零值不可用，用 newSpoolObserver 构造；nil 接收者的方法全部安全（未配置
// spool 的手工 Server 与测试不必理会它）。
type spoolObserver struct {
	src      spoolStatsSource
	interval time.Duration

	mu sync.Mutex
	// snapshot 是最近一次成功取到的快照（含 dir/last_error，供 /api/spool 用）。
	// 给匿名端点的脱敏视图由 spoolHealthFields 在**读的时候**生成，不缓存两份。
	snapshot db.SpoolStats
	probedAt time.Time

	// lastDropped / lastReplayErrs 是上一轮看到的累计值，只用于算增量。
	// 计数器单调递增，所以增量为正即"这 10s 内又丢了 N 条"。
	lastDropped    int64
	lastReplayErrs int64
	baselineSet    bool
}

func newSpoolObserver(src spoolStatsSource) *spoolObserver {
	return &spoolObserver{src: src, interval: spoolObserveIntervalFromEnv()}
}

// Run 是后台循环（由 server.New 以 panicsafe.Go 启动）。先在启动时取一次基线，
// 让 health 从第一秒起就有值，也让"进程启动前已经丢过的数"被说出来而不是被
// 当成 0 基线吞掉。
func (o *spoolObserver) Run(ctx context.Context) {
	if o == nil {
		return
	}
	panicsafe.Do("spool-observe", o.refresh)
	t := time.NewTicker(o.interval)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
			panicsafe.Do("spool-observe", o.refresh)
		}
	}
}

// refresh 取一次快照并处理计数器增量。SpoolStats 在锁**外**调用：它内部会拿
// spool 自己的锁、且可能读盘，绝不能与 o.mu 形成套锁。
func (o *spoolObserver) refresh() {
	if o == nil || o.src == nil {
		return
	}
	st := o.src.SpoolStats()
	now := time.Now()

	o.mu.Lock()
	first := !o.baselineSet
	dropDelta := st.Dropped - o.lastDropped
	errDelta := st.ReplayErrs - o.lastReplayErrs
	reset := dropDelta < 0 || errDelta < 0 // 计数器倒退 = spool 被重建，重新取基线
	o.snapshot = st
	o.probedAt = now
	o.lastDropped = st.Dropped
	o.lastReplayErrs = st.ReplayErrs
	o.baselineSet = true
	o.mu.Unlock()

	// 日志在锁外打：log.Printf 可能阻塞在文件/管道上，不能占着状态锁。
	if first || reset {
		if st.Dropped > 0 {
			// 这次没看到增量，但累计值本身不为 0 —— 不能装作没发生过。
			log.Printf("[spool] ⚠ 启动/重建时已有累计 %d 条丢弃（本进程从此计数）。历史原因: %s",
				st.Dropped, spoolErrForLog(st))
		}
		return
	}
	if dropDelta > 0 {
		// R349 缺陷①的直接补偿：这 N 条是在 6 个只调 setLastErr 的丢弃点里丢的，
		// 它们自己没有日志，唯一留下的痕迹就是 Dropped 计数器与 LastError 文本。
		log.Printf("[spool] ⚠ spool 丢弃 %d 条（累计 %d 条，本进程）—— 原因: %s",
			dropDelta, st.Dropped, spoolErrForLog(st))
	}
	if errDelta > 0 {
		log.Printf("[spool] ⚠ spool 重放失败 %d 次（累计 %d 次，隔离 %d 条）—— 原因: %s",
			errDelta, st.ReplayErrs, st.Quarantine, spoolErrForLog(st))
	}
}

// spoolErrForLog 把 LastError 变成一句可读的原因。
func spoolErrForLog(st db.SpoolStats) string {
	if strings.TrimSpace(st.LastError) == "" {
		return "（spool 未记录具体原因）"
	}
	return st.LastError
}

// refreshNow 是同步版（测试与"PG 恢复后立刻重放"这条路径用）。生产 tick 之外的
// 任何一次性刷新都走它，保证 health 不会在重放之后继续展示旧数字。
func (o *spoolObserver) refreshNow() { o.refresh() }

// enabledNow 报告 spool 当前是否真的在接管写入。观察者尚未取到快照时用它填
// /api/health 的 spool.enabled —— 那是配置事实（SpoolEnabledNow 只读内存），
// 与"积压多少"这种必须实测的数字不同，可以直接给。
func (o *spoolObserver) enabledNow() bool {
	if o == nil || o.src == nil {
		return false
	}
	if en, ok := o.src.(interface{ SpoolEnabledNow() bool }); ok {
		return en.SpoolEnabledNow()
	}
	return false
}

// view 返回最近一次快照与探测时刻（纯内存，可安全地每请求调用）。
func (o *spoolObserver) view() (db.SpoolStats, time.Time, bool) {
	if o == nil {
		return db.SpoolStats{}, time.Time{}, false
	}
	o.mu.Lock()
	defer o.mu.Unlock()
	if o.probedAt.IsZero() {
		return db.SpoolStats{}, time.Time{}, false
	}
	return o.snapshot, o.probedAt, true
}

// spoolHealthFields 生成 /api/health 里的 spool 对象（匿名端点视角）。
//
// 刻意**不含** dir 与 last_error 原文（安装布局），只给 last_error_present 这个
// 布尔量：运维需要知道"有没有问题"，而"具体路径/文本"只在需登录的 /api/spool 给。
// 这正是 dbgate.go 对 db.last_error、diskguard.go 对卷标识的同一取舍。
func spoolHealthFields(st db.SpoolStats, probedAt time.Time) map[string]any {
	out := map[string]any{
		"enabled":            st.Enabled,
		"pending_entries":    st.PendingEntries,
		"mem_only_pending":   st.MemOnlyPending,
		"disk_files":         st.DiskFiles,
		"disk_bytes":         st.DiskBytes,
		"deferred":           st.Deferred,
		"replayed":           st.Replayed,
		"dropped":            st.Dropped,
		"replay_errs":        st.ReplayErrs,
		"quarantined":        st.Quarantine,
		"last_error_present": st.LastError != "",
	}
	if st.NoLimit {
		out["no_limit"] = true
	}
	if !probedAt.IsZero() {
		// probed_at / age_seconds 必须一起给：没有它，读的人会把 10s 前的快照
		// 当成"此刻的真相"—— 一份会过期的可观测性比没有更容易误导。
		out["probed_at"] = probedAt.Format(time.RFC3339)
		out["age_seconds"] = int(time.Since(probedAt).Round(time.Second).Seconds())
	}
	return out
}

// spoolDetailed 是需登录的 /api/spool 的 body：全量，含 dir 与 last_error 原文。
func spoolDetailed(st db.SpoolStats, probedAt time.Time) map[string]any {
	out := map[string]any{"stats": st}
	if !probedAt.IsZero() {
		out["probed_at"] = probedAt.Format(time.RFC3339)
		out["age_seconds"] = int(time.Since(probedAt).Round(time.Second).Seconds())
	}
	return out
}

// spoolDetail 是 GET /api/spool。需登录（不在 auth.go 的白名单里），因此可以
// 给出 dir 与 last_error 原文 —— 运维要定位"哪个目录快满/哪个文件打不开"必须有它们。
//
// 未配置 spool（无 PG 的进程）时给 enabled=false 而不是 404：一个稳定的
// "现在没有 spool" 比"端点不存在"更好排查，也与 health 不出现 spool 键的语义一致。
func (s *Server) spoolDetail(w http.ResponseWriter, r *http.Request) {
	st, at, ok := s.spool.view()
	if !ok {
		// 观察者还没取到第一份快照，或本进程根本没有 spool。
		out := map[string]any{"stats": db.SpoolStats{Enabled: false}, "observed": false}
		writeJSON(w, http.StatusOK, out)
		return
	}
	out := spoolDetailed(st, at)
	out["observed"] = true
	writeJSON(w, http.StatusOK, out)
}
