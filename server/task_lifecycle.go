package server

// F276 · 任务生命周期的三处失明（R342 实测任务卡死 43.5h）
//
// =====================================================================
// 关键更正：R342 的「43.5 小时卡死」不是「任务停止推进」
// =====================================================================
//
// 本文件存在的第一件事，是把 R342 的诊断口径纠正过来，因为它决定了修哪里。
// R342 的证据是 tasks 行：
//
//	status = running, updated_at = 2026-11-18 23:20, first_run_at = NULL
//	=> idle 43.5h「远超 plan_heartbeat_seconds = 600」
//
// 该推断有一步不成立。生产库上实测（2026-11-20 19:07，只读事务）：
//
//	task 14 的 activity 行：近 90 分钟 1515 条，最后一条 19:07:07
//	planner 心跳日志：     18:42 → 18:52 → 19:03（每 ~600s 一轮，精确命中阈值）
//	llm_usage：            近 3 小时仍在持续记账（19 点这一小时 159 次调用）
//
// 也就是说任务【一直在跑】，心跳【一直在响】。旧证据的时标之所以是 43.5h 前，
// 是因为 tasks.updated_at 由 BEFORE UPDATE 触发器 set_updated_at() 维护（见
// db/schema.sql），它只在**有人 UPDATE 这一行**时才前进。一次正常推进的任务
// 会把进度写进 activity / exploration_nodes，根本不碰 tasks 行 —— 于是
// updated_at 完全不是「心跳」，它停在最后一次**人**改这行的时刻。
//
// ⇒ 缺陷 ① 不是「检测到却没恢复」，而是【根本没有周期恢复检测】。
//   updated_at 被当成心跳读，本身就是一个观测缺陷：运维、脚本、后来的报告
//   都会据此认定一个 100% 健康的活任务「卡死 43.5 小时」。
//   真正的根因是：进程里只有**启动时**一次性的 sintent 清理
//   （restoreTaskRuntimes → ResetRunningIntents，见 server/server.go），
//   没有任何按周期跑的、看「任务级」stale 的巡检。所以「卡住」这个状态在
//   运行期是不可见的，也无法自愈。
//
// =====================================================================
// 缺陷 ② model_error 的「活但不产出」
// =====================================================================
//
// R342 的第二个数字是准的：近 90 分钟 result 事件 96.8% 是 model_error；
// llm_usage 成功率 14 点 58.5% → 17 点 10.0% → 18 点 38.0%。
// 生产日志里对应的实体是上游持续性故障：
//
//	startup-b27.log：status 503 × 814、gateway_concurrency_limit × 13、
//	                 status 429 × 9、status 400/Inappropriate input × 1
//
// 这些【已经】被正确分类了：isRetryableStreamError（server/task_llm.go:949）
// 对 400/401/404/413/422 返回 false；llm_circuit 对限流走 pacing 而不是熔断。
// 真正缺的是第三层：**任务级的失败预算**。
//
// 每一次 model_error 都会：意图退回 frontier → 重领 → 再失败。上游 503 持续
// 5 小时，任务就会以同样的方式重跑 5 小时，而任务状态永远是 running。单次调用
// 的重试（同 provider → 故障转移 → 熔断）都有界，但**"再来一条意图"这一层
// 没有界**：吞吐量照跑、成本照烧、产出为零，没有任何一处会踩刹车。
//
// ⇒ 修法：按任务累计「近期 model_error 占已完成意图的比例」。超过阈值说明
//   这不是抖动而是上游持续坏，任务进入退避（暂停 + 入队），由既有的
//   reconcileConcurrency / 队列机制在配置或上游恢复后自动继续。
//   不改任何生产数据语义，只增加一个「什么时候该停手」的判定。
//
// =====================================================================
// 缺陷 ③ 卡 running 会永久占用并发槽
// =====================================================================
//
// occupiesConcurrencySlotCached（server/goals.go:103）对任何非终态、非暂停、
// 非排队的任务返回 true，**只要它解析得到 LLM**。reconcileConcurrency 只在
// 「LLM 不可用」时把任务泊车释放槽位。于是一个 loop 已经死掉、状态却仍是
// running 的任务（panic 报告失败、极少数 DB 断连写完状态未落库等）会永久
// 占掉一个并发名额，把后来者全部堵在 FIFO 里。
//
// ⇒ 修法：给「任务级活跃度」一个独立于 tasks.updated_at 的证据源 ——
//   Engine 内存里的 lastAct 加上本进程的 started 标记。一个 running 任务
//   若【本进程从未启动过它】或【它的活跃度早已过期】，它不再占槽。
//
// =====================================================================
// 边界与回退
// =====================================================================
//
//	ARTEX_TASK_WATCHDOG=off       关闭周期巡检（回到修前：只有启动时一次性清理）
//	ARTEX_TASK_WATCHDOG_SECS=…    巡检周期，默认 60s（下限 5s）
//	ARTEX_TASK_STALE_SECS=…       任务级 stale 阈值，默认 0=按任务自适应
//	                              （见 staleThresholdFor：max(3×心跳, 900s)）
//	ARTEX_MODEL_ERROR_BUDGET=off  关闭失败预算（model_error 永不导致退避）
//	ARTEX_MODEL_ERROR_BUDGET=…    默认 0.8（窗口内 ≥80% 且样本 ≥12 才触发）
//
// 回退是「关掉新判定」，不是「换一条旧代码路径」：关掉之后本文件的函数要么不
// 被调用，要么恒返回 false，行为与修前逐字一致（staleThreshold 的 off 分支
// 由调用点短路，不会走到这里）。

import (
	"context"
	"log"
	"os"
	"strconv"
	"strings"
	"sync"
	"time"
)

// =====================================================================
// 环境开关（全部可就地回退）
// =====================================================================

const (
	// envTaskWatchdog 是周期巡检的总闸。"off"/"0"/"false" 关闭。
	envTaskWatchdog = "ARTEX_TASK_WATCHDOG"
	// envTaskWatchdogSecs 是巡检周期（秒）。
	envTaskWatchdogSecs = "ARTEX_TASK_WATCHDOG_SECS"
	// envTaskStaleSecs 覆盖任务级 stale 阈值（秒）。0/空 = 按任务心跳自适应。
	envTaskStaleSecs = "ARTEX_TASK_STALE_SECS"
	// envModelErrorBudget 是失败预算的总闸。设为 "off" 关闭；其余按浮点比例。
	envModelErrorBudget = "ARTEX_MODEL_ERROR_BUDGET"
)

// 默认值。刻意保守：巡检只在「明显不可能正常」时才动状态。
const (
	defaultWatchdogInterval = 60 * time.Second
	minWatchdogInterval     = 5 * time.Second

	// staleFloor 是任务级 stale 阈值的绝对下限。心跳默认 600s，3× 心跳 = 1800s；
	// 下限 900s 保证「心跳刚过、正在规划」的任务绝不会被误判。
	staleFloor   = 900 * time.Second
	staleHbRatio = 3

	// model_error 失败预算：窗口 + 样本下限 + 默认比例。
	//
	// 窗口取 15 分钟：R342 实测上游 503 是持续性的（814 条），15 分钟足以
	// 攒够样本，又短到能在「刚开始坏」时就踩刹车。样本下限 12 防止一个刚启动
	// 的任务因为前两次调用失败就被判死（R296 的教训：阈值必须能被测量证明）。
	// 比例 0.8：R342 实测 96.8% / 成功率 10%，远高于 0.8；而修前正常期的
	// model_error 占比是个位数，不会被误伤。
	modelErrorWindow       = 15 * time.Minute
	modelErrorMinSample    = 12
	defaultModelErrorRatio = 0.8
)

// envFlagOff 判断一个开关式环境变量是否被显式关闭。
func envFlagOff(name string) bool {
	switch strings.ToLower(strings.TrimSpace(os.Getenv(name))) {
	case "off", "0", "false", "no", "disable", "disabled":
		return true
	}
	return false
}

// watchdogEnabled 报告周期巡检是否开启（默认开）。
func watchdogEnabled() bool { return !envFlagOff(envTaskWatchdog) }

// watchdogInterval 解析巡检周期。
//
// 注意：本函数【不】参考 ARTEX_TASK_WATCHDOG 开关。开关由 watchdogRun 在入口处
// 判定（关闭 = 整个 goroutine 不启动），而周期解析必须与开关正交 —— 否则
// 「关掉巡检」和「周期解析回落到默认值」两件事会被同一个测试误判成互相矛盾
// （见 f276 用例的注释）。
func watchdogInterval() time.Duration {
	if v := strings.TrimSpace(os.Getenv(envTaskWatchdogSecs)); v != "" {
		if n, err := strconv.Atoi(v); err == nil && n > 0 {
			d := time.Duration(n) * time.Second
			if d < minWatchdogInterval {
				return minWatchdogInterval
			}
			return d
		}
	}
	return defaultWatchdogInterval
}

// modelErrorBudgetEnabled 报告失败预算是否开启（默认开）。
func modelErrorBudgetEnabled() bool { return !envFlagOff(envModelErrorBudget) }

// modelErrorBudgetRatio 解析失败预算比例。非法值回落默认 0.8。
func modelErrorBudgetRatio() float64 {
	v := strings.TrimSpace(os.Getenv(envModelErrorBudget))
	if v == "" || strings.EqualFold(v, "on") || strings.EqualFold(v, "true") {
		return defaultModelErrorRatio
	}
	f, err := strconv.ParseFloat(v, 64)
	if err != nil || f <= 0 || f > 1 {
		return defaultModelErrorRatio
	}
	return f
}

// =====================================================================
// 缺陷 ① 任务级 stale 判定
// =====================================================================

// staleThresholdFor 返回某任务的 stale 阈值。
//
// 自适应而不是常量，理由与 stall 包（F250/R296）同一个：任务的规划节奏由它
// 自己的 plan_heartbeat_seconds 决定，硬编码一个全局阈值会在「心跳被刻意调慢」
// 的任务上误判。3× 心跳给足两个完整心跳周期的余量（一个周期可能因为一轮很长的
// planner round 而被跳过），900s 绝对下限兜住心跳被设得很小的情况。
func staleThresholdFor(hbSeconds int) time.Duration {
	if v := strings.TrimSpace(os.Getenv(envTaskStaleSecs)); v != "" {
		if n, err := strconv.Atoi(v); err == nil && n > 0 {
			return time.Duration(n) * time.Second
		}
	}
	if hbSeconds <= 0 {
		// 内存态没有心跳值（半初始化/异常路径）：不要用它算出 0 阈值 —— 那会让
		// 任何任务在下一个巡检周期立刻判死。回落到下限。
		return staleFloor
	}
	d := time.Duration(hbSeconds) * time.Second * staleHbRatio
	if d < staleFloor {
		// 心跳被设得很小（db 会归一，但内存态可能异常）时的绝对下限：900s 保证
		// 「心跳刚过、正在规划」的任务绝不会被误判。
		d = staleFloor
	}
	return d
}

// taskLiveness 是一次 stale 判定的输入。把「事实」与「判定」分开，是为了让
// 判定本身成为可单测的纯函数（生产数据不可用于测试，这是硬约束）。
type taskLiveness struct {
	TaskID string
	Status string
	// Paused/Queued/Deleting：三者任一为真都不算 stale（它们本就是「不在推进」）。
	Paused   bool
	Queued   bool
	Deleting bool
	// StartedInThisProcess：本进程是否为该任务起过 planner/worker 循环。
	StartedInThisProcess bool
	// LastActivity：Engine 内存里的最后活跃时刻（unix 秒，0=无记录）。
	LastActivity int64
	// InFlightIntents：仍被 worker 持有（state=running）的意图数量。
	InFlightIntents int
	// ActiveLLMCalls：此刻真实在飞的 LLM 调用数。
	ActiveLLMCalls int64
}

// staleVerdict 是判定结果。Reason 只用于日志/活动行，驱动分支用 Stale。
type staleVerdict struct {
	Stale  bool
	Reason string
	// Idle 是已闲置时长（判定时刻 - 最后活跃），用于日志。
	Idle time.Duration
}

// isTaskStale 判断一个 running 任务是否已经停止推进。
//
// 判据刻意是「独立证据」，不碰 tasks.updated_at（见文件头：它不是心跳）：
//
//	① 本进程从未启动它 —— 一个 status=running 却没有任何 planner/worker 循环
//	   在本进程里跑着的任务，不可能自己推进。这是最强的一条，也是 F107/R103
//	   反复踩到的那一类（loops 消失但 started 还在、或根本没起来）。
//	② 活跃度过期 —— 起过循环、但 Engine 里的 lastAct 早于阈值，且此刻既没有
//	   在飞的 LLM 调用也没有在跑的意图。三者同时成立才判 stale：一轮很长的
//	   planner round、或排队等 provider 的意图，都会让 lastAct 过期却完全正常。
func isTaskStale(l taskLiveness, now time.Time, threshold time.Duration) staleVerdict {
	if l.Status != "running" || l.Paused || l.Queued || l.Deleting {
		return staleVerdict{} // 不在「应当推进」的状态里，nothing to judge
	}
	if !l.StartedInThisProcess {
		// 从未启动：不管 lastAct，它绝对不可能推进。
		return staleVerdict{Stale: true, Reason: "本进程未为该任务启动 planner/worker 循环"}
	}
	if l.ActiveLLMCalls > 0 {
		// 有真实在飞的调用 ⇒ 活着。这是最硬的活跃证据，比 lastAct 更可信。
		return staleVerdict{}
	}
	if l.InFlightIntents > 0 {
		// 有 worker 持有的意图 ⇒ 正在跑（可能卡在一条长工具调用里）。
		// 与 ActiveLLMCalls 分开判，是因为工具执行期间没有 LLM 调用在飞。
		return staleVerdict{}
	}
	if l.LastActivity <= 0 {
		// 起过循环但没有任何活跃记录：交给默认阈值，按「从启动算起」处理。
		return staleVerdict{Stale: true, Reason: "任务循环已启动但从未记录任何活跃"}
	}
	idle := now.Sub(time.Unix(l.LastActivity, 0))
	if idle <= threshold {
		return staleVerdict{Idle: idle}
	}
	return staleVerdict{
		Stale:  true,
		Idle:   idle,
		Reason: "最后活跃距今 " + idle.Round(time.Second).String() + "，超过阈值 " + threshold.Round(time.Second).String(),
	}
}

// =====================================================================
// 缺陷 ② 任务级失败预算
// =====================================================================

// modelErrorSample 是一次已完成意图的结果样本。
type modelErrorSample struct {
	At       time.Time
	ModelErr bool // 该意图以 model_error 收场
}

// modelErrorBudget 是每任务的滑动窗口失败率。
//
// 只累计**已完成**的意图（done/exhausted/blocked 三类终态），与 stall.Gate
// 的口径一致：暂停/取消/停止的 run 不是「跑完了」，混进分母会放大或缩小比例。
// 用环形切片而不是 map+定时清理，是为了让「窗口」这件事在单测里可精确断言。
// F402 (B-21): 同一任务的多个并发 worker 与 detached intent goroutine 会同时
// 读写 samples，必须用 mu 串行化，避免数据竞争/切片头损坏 panic。
type modelErrorBudget struct {
	mu      sync.Mutex
	samples []modelErrorSample
}

// observe 记一条样本并丢弃窗口外的旧样本。
func (b *modelErrorBudget) observe(now time.Time, modelErr bool) {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.samples = append(b.samples, modelErrorSample{At: now, ModelErr: modelErr})
	b.trimLocked(now)
}

func (b *modelErrorBudget) trimLocked(now time.Time) {
	cut := now.Add(-modelErrorWindow)
	i := 0
	for i < len(b.samples) && b.samples[i].At.Before(cut) {
		i++
	}
	if i > 0 {
		b.samples = append(b.samples[:0], b.samples[i:]...)
	}
}

// reset 丢弃整个窗口。退避装好之后旧窗口不再是对「当前状态」的证据：里面的
// 失败都发生在退避之前的上游状态下，留着会让退避到期的第一次重试立刻再次触发
// 预算（那会让退避变成一次性的死亡判决，而不是自愈）。
func (b *modelErrorBudget) reset() {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.samples = b.samples[:0]
}

// ratio 返回窗口内的失败比例与样本量。
func (b *modelErrorBudget) ratio(now time.Time) (ratio float64, n int) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.ratioLocked(now)
}

func (b *modelErrorBudget) ratioLocked(now time.Time) (ratio float64, n int) {
	b.trimLocked(now)
	if len(b.samples) == 0 {
		return 0, 0
	}
	bad := 0
	for _, s := range b.samples {
		if s.ModelErr {
			bad++
		}
	}
	return float64(bad) / float64(len(b.samples)), len(b.samples)
}

// exhausted 报告该任务是否已经用完失败预算（应当退避）。
//
// 样本不足 minSample 一律 false：一个刚起来的任务连错两次不该被判死。
func (b *modelErrorBudget) exhausted(now time.Time, limit float64) (bool, float64, int) {
	b.mu.Lock()
	defer b.mu.Unlock()
	ratio, n := b.ratioLocked(now)
	if n < modelErrorMinSample {
		return false, ratio, n
	}
	return ratio >= limit, ratio, n
}

// =====================================================================
// 周期巡检的驱动体（真正的 goroutine 见 engine_lifecycle.go）
// =====================================================================

// logStaleTask 记录一次 stale 判定。刻意不写 DB：巡检本身必须是只读的观察
// + 至多一次状态转移，不能因为日志写库失败而放大故障。
func logStaleTask(taskID, reason string, idle time.Duration) {
	if idle > 0 {
		log.Printf("[watchdog] task %s 判定 stale: %s（闲置 %s）", taskID, reason, idle.Round(time.Second))
		return
	}
	log.Printf("[watchdog] task %s 判定 stale: %s", taskID, reason)
}

// watchdogOnce 是一个可单测的巡检周期体：它只负责「判定 + 交出需要处理的
// 任务」，真正的状态转移由调用方（Server 层）完成，因为那需要 Manager/DB。
//
// 返回需要恢复的任务 ID（可能为空）。
func (e *Engine) watchdogScan(now time.Time) []string {
	if e == nil || e.m == nil {
		return nil
	}
	out := make([]string, 0, 1)
	for _, t := range e.m.List() {
		lc := t.lifecycleSnapshot()
		live := taskLiveness{
			TaskID:               t.ID,
			Status:               lc.Status,
			Paused:               lc.Paused || e.IsPaused(t.ID),
			Queued:               lc.Queued,
			Deleting:             e.IsDeleting(t.ID),
			StartedInThisProcess: e.Started(t.ID),
			LastActivity:         e.LastActivity(t.ID),
			ActiveLLMCalls:       e.ActiveLLMCalls(t.ID),
		}
		// InFlightIntents 要查库：只在「起过循环、没有在飞调用」时才需要，
		// 避免对每个健康任务每周期都打一次 exploration_nodes。
		if live.Status == "running" && !live.Paused && !live.Queued && !live.Deleting &&
			live.StartedInThisProcess && live.ActiveLLMCalls == 0 {
			if n, err := t.Store.CountRunningIntents(); err == nil {
				live.InFlightIntents = n
			}
		}
		v := isTaskStale(live, now, staleThresholdFor(t.PlanHeartbeatSeconds))
		if !v.Stale {
			continue
		}
		logStaleTask(t.ID, v.Reason, v.Idle)
		out = append(out, t.ID)
	}
	return out
}

// watchdogRun 是周期巡检的 goroutine 体。它只做判定与日志，状态转移委托给
// 注入的回调（Server 层），保持 Engine 不依赖 HTTP 层的语义。
func (e *Engine) watchdogRun(ctx context.Context, recoverFn func(taskID, reason string)) {
	if !watchdogEnabled() {
		log.Printf("[watchdog] 已由 %s=off 关闭周期巡检；卡死任务只能靠重启进程清理", envTaskWatchdog)
		return
	}
	interval := watchdogInterval()
	t := time.NewTicker(interval)
	defer t.Stop()
	log.Printf("[watchdog] 任务生命周期巡检已启动：周期 %v，stale 阈值 %v（或按任务心跳 3× 自适应）",
		interval, staleThresholdFor(0))
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
			func() {
				// 一个 panic 不能退掉巡检 goroutine —— 它与 R218 的其它常驻
				// 服务同理：坏一次判定不该让「自愈」这个能力整场消失。
				defer func() {
					if r := recover(); r != nil {
						log.Printf("[watchdog] 巡检周期 panic（已隔离，下一周期继续）: %v", r)
					}
				}()
				for _, id := range e.watchdogScan(time.Now()) {
					if recoverFn != nil {
						recoverFn(id, "watchdog")
					}
				}
			}()
		}
	}
}
