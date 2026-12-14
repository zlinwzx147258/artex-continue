package server

// F271 · PostgreSQL 不可用时的「优雅降级」闸门。
//
// 缺陷（生产实测，2026-11-20 17:14:37 → 18:06:04，PG 崩溃 51 分钟）：
//
//	① 刷了 4123 行重连错误（退避由 F270 负责，不在本文件范围内）；
//	② 更致命的是 /api/health 全程返回 200 —— health 端点根本不检查 DB。
//	   运维/守护脚本/外部监控看到 200 就认定"一切正常"，而实际所有写回都失败。
//	   18:05:08 实测 health=200，PG 到 18:06:04 才 ready。
//
// 本文件修的是②以及"疯狂重试"这一面：进程里只有【一处】判断"PostgreSQL 此刻不可用"，
// 并且这处判断同时驱动三件事：
//
//	(1) /api/health 反映 DB 状态（见 server.go 的 health handler）；
//	(2) 业务层暂停——planner/worker 泊车、scheduler/notifier/archive 跳过本轮，
//	    不再产生新的写回尝试（每个 tick 都失败才是最吵的部分）；
//	(3) 轻量探测——只做【单连接 ping】，不做任何业务查询，默认每 5s 一次，
//	    恢复后一次性唤醒所有任务（无需人工介入、无需重启进程）。
//
// 为什么探测单独一条 goroutine 而不是让业务失败去驱动状态：业务路径在 DB 死掉时
// 会同时有几打 goroutine 卡在连接上，用它们当探针等于把"探测"变成"又一次业务重试"，
// 既是刷屏来源，也让恢复判定取决于谁先拿到连接池槽位。ping 只关心"能不能连上"，
// 是这里唯一需要的事实。
//
// 反悔开关（硬约束：不能破现有契约、必须可回退）：
//
//	ARTEX_HEALTH_DB_AWARE=degraded 默认。DB 不可用时 /api/health 仍返回 200，
//	                               body 里 status=degraded / ok=false / db.state=down。
//	ARTEX_HEALTH_DB_AWARE=strict   DB 不可用时 /api/health 返回 503。
//	ARTEX_HEALTH_DB_AWARE=off     完全回到修前行为：health 不看 DB，业务也不暂停。
//
// 为什么默认 degraded 而不是 strict（F280 修定了 F271 的默认值）：
// 「200 说谎」的修法不能是把 200 换成 503 —— 本仓库里有【已实测存在】的消费者
// 只在 2xx 时才读 body，503 会让它们把"进程活着但 DB 挂了"误判成"进程根本不在"：
//
//	web/src/lib/api.ts:327  api.health() → http() 在 !r.ok 时 throw，顶栏版本号消失；
//	web/src/.../update-card.tsx:147  换装后轮询 /api/health，只在 r.ok 时读 version，
//	                                用来判定"新版本已经起来了"。DB 抖动期间恰好在换装，
//	                                503 会让它一路轮询到 180s 超时并报"服务重启超时"。
//
// 所以采用 K8s 的 liveness/readiness 分离：
//
//	/api/health = liveness：进程活着就 200，真相全写在 body（ok / status / db.state）；
//	/api/ready  = readiness：真能服务才 200，DB 不可用即 503 —— 给需要硬信号、
//	                         且自身容忍 503 的探针（外部监控/负载均衡）用。
//
// 需要"只看状态码"的部署可显式设 strict，把 health 也变成硬信号（回退开关仍在）。

import (
	"context"
	"log"
	"os"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/Autumn-27/artex/config"
	"github.com/Autumn-27/artex/db"
	"github.com/Autumn-27/artex/panicsafe"
)

// 降级闸门的节奏与阈值。默认值取自"PG 崩溃 51 分钟"那次事故的可用性要求：
// 分钟级的抖动不该让 health 翻红（R111 实测 PG 会以秒级粒度拒连，拒绝率 7.7%），
// 但持续不可用必须在一分钟内被看见。
const (
	dbGateDefaultInterval = 5 * time.Second // 轻量探测周期（单连接 ping）
	dbGateDefaultFails    = 2               // 连续失败达到这个数才判"不可用"（抗抖动）
	dbGateDefaultTimeout  = 3 * time.Second // 单次 ping 的硬上限：探测绝不允许挂住

	// 状态取值，同时出现在 /api/health 的 db.state 里。
	dbGateStateUnknown  = "unknown"  // 还没探测过（进程刚起 / 闸门关闭）
	dbGateStateOK       = "ok"       // 最近一次探测成功
	dbGateStateDown     = "down"     // 连续失败达到阈值：业务已暂停
	dbGateStateDisabled = "disabled" // 没有数据库句柄（未配置 PG）
)

// 环境变量。沿用 ARTEX_* 约定。
const (
	dbGateAwareEnv    = "ARTEX_HEALTH_DB_AWARE"
	dbGateIntervalEnv = "ARTEX_DB_PROBE_SECONDS"
	dbGateFailsEnv    = "ARTEX_DB_PROBE_FAILS"
)

// dbAwareMode 决定 health 端点如何表达"DB 不可用"。
type dbAwareMode int

const (
	dbAwareDegraded dbAwareMode = iota // 200 + status=degraded（默认，保 liveness 契约）
	dbAwareStrict                      // 503
	dbAwareOff                         // 完全旧行为
)

func parseDBAwareMode(raw string) dbAwareMode {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case "off", "0", "false", "no":
		return dbAwareOff
	case "strict", "hard", "503":
		return dbAwareStrict
	case "", "degraded", "soft", "legacy", "1", "true", "yes":
		return dbAwareDegraded
	default:
		// 无法识别的值不改变默认：宁可走默认（degraded，200 + body 明示 degradation），
		// 也不要因为一个笔误让 health 突然开始对 2xx-only 消费者返 503。
		return dbAwareDegraded
	}
}

// dbPinger 是本模块唯一需要的 DB 能力：单连接往返一次。
// 抽成接口是为了让状态机能用假实现做红/绿，而不必真去停一个 PostgreSQL。
type dbPinger interface {
	PingContext(ctx context.Context) error
}

// dbGateView 是给端点的快照：纯内存读取，绝不在这里做 I/O。
// 这一点是硬要求 —— health 端点若去 ping 数据库，DB 挂掉时 health 自己会挂住，
// 那比说谎更糟（监控超时与"服务没起来"无法区分）。
type dbGateView struct {
	State    string
	Since    time.Time // down 起点（State==down 时有意义）
	LastOK   time.Time // 最近一次成功探测
	LastErr  string    // 最近一次失败（仅日志用，绝不进匿名 /api/health）
	Fails    int       // 连续失败次数
	Episodes int       // 本进程内"进入不可用"的次数
	ProbedAt time.Time // 最近一次探测的时刻
}

type dbGate struct {
	pg    dbPinger
	mode  dbAwareMode
	gap   time.Duration
	fails int // 连续失败达到这个数判 down

	pingTimeout time.Duration
	now         func() time.Time
	onRecover   func() // 恢复时唤醒业务（Server 注入；可为 nil）

	mu   sync.Mutex
	view dbGateView
	down bool
}

// newDBGate 构造闸门。pg 为 nil 表示"没有数据库句柄"：闸门恒为 unknown/可用，
// health 里给 state=disabled，业务侧行为与修前完全一致（无 PG 的部署本来就不写库）。
func newDBGate(pg dbPinger) *dbGate {
	g := &dbGate{
		pg:          pg,
		mode:        parseDBAwareMode(os.Getenv(dbGateAwareEnv)),
		gap:         dbGateDefaultInterval,
		fails:       dbGateDefaultFails,
		pingTimeout: dbGateDefaultTimeout,
		now:         time.Now,
	}
	if v := strings.TrimSpace(os.Getenv(dbGateIntervalEnv)); v != "" {
		if n, err := strconv.Atoi(v); err == nil && n > 0 && n <= 300 {
			g.gap = time.Duration(n) * time.Second
		}
	}
	if v := strings.TrimSpace(os.Getenv(dbGateFailsEnv)); v != "" {
		if n, err := strconv.Atoi(v); err == nil && n >= 1 && n <= 100 {
			g.fails = n
		}
	}
	if pg == nil {
		g.view.State = dbGateStateDisabled
	} else {
		g.view.State = dbGateStateUnknown
	}
	return g
}

// Available 报告"业务是否可以继续". nil 接收者视为可用：所有测试与无 DB 的路径
// 都不显式构造闸门，这条 nil 语义让它们完全不受影响。
func (g *dbGate) Available() bool {
	if g == nil {
		return true
	}
	g.mu.Lock()
	defer g.mu.Unlock()
	return !g.down
}

// Mode 返回 health 的表达方式。nil 接收者当作 off（旧行为）。
func (g *dbGate) Mode() dbAwareMode {
	if g == nil {
		return dbAwareOff
	}
	return g.mode
}

// Now 是闸门内部时钟（测试可替换）。nil 接收者回落到 time.Now。
func (g *dbGate) Now() time.Time {
	if g == nil || g.now == nil {
		return time.Now()
	}
	return g.now()
}

// Snapshot 返回纯内存快照，可安全地每请求调用。
func (g *dbGate) Snapshot() dbGateView {
	if g == nil {
		return dbGateView{State: dbGateStateDisabled}
	}
	g.mu.Lock()
	defer g.mu.Unlock()
	return g.view
}

// probeOnce 做一次"单连接 ping"。绝不做业务查询：pg_stat 之类在 DB 将死未死时
// 本身就是慢查询，把它放进探针等于让探针先卡住。
func (g *dbGate) probeOnce(ctx context.Context) error {
	if g == nil || g.pg == nil {
		return nil
	}
	pctx, cancel := context.WithTimeout(ctx, g.pingTimeout)
	defer cancel()
	return g.pg.PingContext(pctx)
}

// Observe 跑一次探测并按结果推进状态机。返回"本轮之后是否可用"。
// 推进只在【边沿】打日志：不可用开始时一行、恢复时一行。每 5s 一行会变成
// 新的刷屏源 —— 那正是本次要修的症状之一。
func (g *dbGate) Observe(ctx context.Context) bool {
	if g == nil || g.pg == nil {
		return true
	}
	err := g.probeOnce(ctx)
	now := g.now()

	g.mu.Lock()
	g.view.ProbedAt = now
	if err != nil {
		g.view.Fails++
		g.view.LastErr = config.Redact(err.Error()) // 脱敏后才能进日志：DSN 里带口令
		if g.down {
			g.view.State = dbGateStateDown
		} else if g.view.LastOK.IsZero() {
			// 起手就没连上：还没有一次成功过，诚实报 unknown 而不是 ok，
			// 但还没到阈值，不判 down（抗秒级抖动，见 R111 实测的 7.7% 拒连率）。
			g.view.State = dbGateStateUnknown
		}
		became := false
		if !g.down && g.view.Fails >= g.fails {
			g.down = true
			g.view.State = dbGateStateDown
			g.view.Since = now
			g.view.Episodes++
			became = true
		}
		fails, lastErr, episodes := g.view.Fails, g.view.LastErr, g.view.Episodes
		gap := g.gap
		g.mu.Unlock()
		if became {
			// 文案要对齐"接下来会发生什么"，否则运维只知道 DB 死了，不知道
			// 进程是继续每 tick 撞墙还是已经安静下来。
			log.Printf("[db] PostgreSQL 不可用（连续 %d 次探测失败，本进程第 %d 次中断，失败原因: %v）："+
				"已暂停业务写入 —— planner/worker 泊车，scheduler/notify/archive 跳过本轮，不再产生新的重试。"+
				"每 %v 做一次单连接探测，恢复后自动继续（无需重启）", fails, episodes, lastErr, gap)
		}
		return false
	}

	// 探测成功。
	wasDown := g.down
	outage := time.Duration(0)
	if wasDown {
		if !g.view.Since.IsZero() {
			outage = now.Sub(g.view.Since)
		}
		g.down = false
	}
	g.view.Fails = 0
	g.view.LastErr = ""
	g.view.LastOK = now
	g.view.State = dbGateStateOK
	g.view.Since = time.Time{}
	g.mu.Unlock()

	if wasDown {
		// F373-SQL-OK: 本分支仅在上面 probeOnce 刚执行完真实 g.pg.PingContext 且 err==nil 时进入，
		// 确为真实 PG 连通恢复边沿（无缓存/无 spool 假绿）。
		// F402 (B-24): 同步通知进程级 db.Availability 闸门已恢复，必须早于
		// onRecover()（重放 spool + 唤醒所有任务），消除 dbGate 与 db.Availability
		// 之间最长 30s 的脑裂窗口（避免唤醒后 ToolAugment 跳过 skills/MCPs、
		// ToolResolve 退回未过滤工具列表）。
		db.NotePGSuccess()
		log.Printf("[db] PostgreSQL 已恢复（中断 %v）：业务自动继续，planner/worker 自动唤醒，无需人工介入", outage.Round(time.Second))
		if g.onRecover != nil {
			g.onRecover()
		}
	}
	return true
}

// Run 循环探测，直到 ctx 结束。由 server.New 以 goroutine 启动一次。
//
// 首次探测【立刻】做，不等第一个 tick：进程启动时 DB 就是死的这一种情况，
// 修前会给出最长一个探测周期的 health=200 假绿。
func (g *dbGate) Run(ctx context.Context) {
	if g == nil || g.pg == nil {
		return
	}
	if g.mode == dbAwareOff {
		// 回退开关的语义必须完整：既不探测，也不暂停业务 —— 否则"关掉告警"会
		// 变成"关掉告警但仍然停业务"，运维会以为回到修前行为而其实没有。
		log.Printf("[db] %s=off：数据库降级闸门已关闭（health 不反映 DB、业务不暂停），回到修前行为", dbGateAwareEnv)
		return
	}
	g.Observe(ctx)
	t := time.NewTicker(g.gap)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
			panicsafe.Do("dbgate", func() { g.Observe(ctx) })
		}
	}
}

// dbGateHealthFields 生成 /api/health 里的 db 对象。
// 刻意不含 last_error：/api/health 是**匿名**端点（auth.go 只放行 /api/auth/* 与
// /api/health），而 ping 失败文本里带 host/user/database，属于安装布局。
// diskguard 对同一个问题已有先例（匿名端点只给档位，不给卷标识/绝对路径）。
// 详细原因在日志里，需登录的 /api/stats 才给全量。
func dbGateHealthFields(v dbGateView, now time.Time) map[string]any {
	out := map[string]any{"state": v.State}
	if v.State == "" {
		out["state"] = dbGateStateUnknown
	}
	if v.Fails > 0 {
		out["consecutive_failures"] = v.Fails
	}
	if v.Episodes > 0 {
		out["outages"] = v.Episodes
	}
	if !v.Since.IsZero() {
		out["since"] = v.Since.Format(time.RFC3339)
		// now 由闸门注入（与探测用同一个时钟），而不是在这里 time.Now()：
		// 否则同一个响应里 since 与 down_seconds 会来自两个时钟。
		if d := now.Sub(v.Since); d > 0 {
			out["down_seconds"] = int(d.Round(time.Second).Seconds())
		}
	}
	if !v.LastOK.IsZero() {
		out["last_ok_at"] = v.LastOK.Format(time.RFC3339)
	}
	if !v.ProbedAt.IsZero() {
		out["probed_at"] = v.ProbedAt.Format(time.RFC3339)
	}
	// F372: 退避状态机的出口。挂在这里而不是在 health handler 里另加一个键，
	// 是为了让 /api/health 与 /api/ready 天然一致 —— 两处都调用本函数，若在其中
	// 一处单独加 availability，两个端点又会各自演化成"看不出分歧"的样子。
	out["availability"] = availabilityHealthFields()
	return out
}

// availabilityHealthFields 生成 /api/health 里 db.availability 子对象（F372）。
//
// 缺陷：进程里有**两个**判断「PostgreSQL 可用吗」的状态机，而 health 只暴露了
// 其中一个。dbGate 管探测（state/last_ok_at/probed_at/outages），
// db.Availability 管退避与日志折叠（正是把 448 行折成 2 行的那个）。R359 验收时
// 只能靠数日志行才知道 fails=152 —— 一个 448→2 行的状态机在 API 上完全不可观测。
// 更实际的风险是两者可以**一个 down 一个 up**（闸门 5s 探测已恢复，退避窗口仍在
// 计 30s），而没有任何响应能看出这个分歧。
//
// 为什么可以直接查而不是像 F290 的 spool 那样走后台观察者：Availability.Snapshot()
// 是纯内存读（一把 mutex + 几个字段，见 db/availability.go），**不做任何 I/O**，
// 不会像 SpoolStats() 那样去 stat 磁盘。这里的硬约束是「health 绝不 ping 数据库，
// 否则 DB 挂掉时 health 自己挂住」，纯内存读满足它。
//
// 为什么单独一个子对象而不是平铺进 db.*：db.* 的语义是「闸门的看法」，availability
// 是「退避状态机的看法」，两者来源不同。平铺会让读的人以为 consecutive_failures 与
// fails 是同一个计数器（它们不是：前者是探测失败数，后者是连接失败数）。
//
// 脱敏：只给数值与布尔，不给 lastErr —— 匿名端点的既有约束（见本函数上方注释）。
func availabilityHealthFields() map[string]any {
	s := db.AvailabilitySnapshotNow()
	out := map[string]any{
		"down":  s.Down,
		"fails": s.Fails,
	}
	// next_probe_in_s 只在 down 时有意义（up 时 probeAt 是零值，算出来会是负数）。
	// down 且仍在窗口内才给正数；已过窗口则给 0 —— "现在就可以试"。
	if s.Down {
		secs := int(s.NextProbeIn.Round(time.Second).Seconds())
		if secs < 0 {
			secs = 0
		}
		out["next_probe_in_s"] = secs
		out["down_seconds"] = int(s.SinceDown.Round(time.Second).Seconds())
	}
	if s.Folded > 0 {
		// 折叠行数就是 F270 的收益本身，直接可读比"数日志"可靠。
		out["folded_log_lines"] = s.Folded
	}
	if s.Disabled {
		// 运维现场必须知道保护被关了（ARTEX_DB_BACKOFF=0）：此时 down 恒为 false
		// 且 fails 停在 0，不说明"数据库没问题"，只说明"没人记账"。
		out["disabled"] = true
	}
	return out
}

// businessWritesAllowed 是业务层暂停的唯一查询入口（F271）。
// 所有"会写库的周期性工作"都必须先问它：DB 不可用期间它们各自失败一次，
// 就是本次事故里 4123 行重连错误的来源。s 或 s.dbGate 为 nil ⇒ 允许，
// 因此手工构造的测试 Server 行为不变。
func (s *Server) businessWritesAllowed() bool {
	if s == nil || s.dbGate == nil {
		return true
	}
	// off 模式必须【同时】关掉暂停，否则 ARTEX_HEALTH_DB_AWARE=off 会变成
	// "不再告警，但业务照旧停摆" —— 运维以为回到了修前行为，实际没有，而且
	// 从此没有任何信号告诉他们。这一条是被 TestF271OffModeRestoresLegacyBehaviour
	// 抓出来的：Available() 只看 down，不看 mode。
	if s.dbGate.Mode() == dbAwareOff {
		return true
	}
	return s.dbGate.Available()
}

// wakeTasksAfterDBRecovery 在 PostgreSQL 恢复的那一刻把所有任务的循环唤醒一次。
//
// 不做这件事也能恢复 —— worker 800ms 轮询、planner 心跳最长 600s —— 但"恢复后
// 业务自己慢慢动起来"意味着最坏要等 10 分钟。刚修完一次 51 分钟的静默停摆，
// 让恢复延迟取决于心跳周期是不合理的。
//
// 唤醒是幂等且无锁的：Notify 只是向每个任务的 channel 投一个信号（非阻塞），
// 重复唤醒只会让 planner 多合并一轮 debounce。终态任务跳过，避免白白跑一轮 Plan
// 去重新确认一个已经settled 的结果。
func (s *Server) wakeTasksAfterDBRecovery() {
	if s == nil || s.m == nil {
		return
	}
	woke := 0
	for _, t := range s.m.List() {
		if t == nil || isTerminalStatus(t.lifecycleSnapshot().Status) {
			continue
		}
		if s.engine != nil && s.engine.IsPaused(t.ID) {
			continue // 用户显式暂停的任务不因 DB 恢复而自行恢复
		}
		t.Notify()
		woke++
	}
	s.notifyTaskArchiveWorker()
	if woke > 0 {
		log.Printf("[db] 已唤醒 %d 个任务的循环，业务继续", woke)
	}
}
