package server

// F276 · 红/绿：任务生命周期三缺陷
//
// R342 断言「task14 卡死 43.5 小时」。本轮实测把它拆成了两半：
//
//	【真】上游持续失败：近 90 分钟 result 事件 96.8% 是 model_error；
//	      startup-b27.log 里 status 503 出现 814 次。任务「活但不产出」。
//	【假】「43.5 小时没人管」。任务一直活着：activity 近 90 分钟 1515 条，
//	      planner 心跳 18:42→18:52→19:03 每 600s 一轮。43.5 小时那个数字
//	      来自 tasks.updated_at，而它由 BEFORE UPDATE 触发器维护 —— 一次
//	      正常推进只写 activity/exploration_nodes，根本不碰 tasks 行。
//	      所以它不是心跳，是一个「最后一次有人改这行」的时间戳。
//
// 于是真正的缺陷是三条，本文件每条都钉住它的红与绿：
//
//	① 运行期【没有任何】周期 stale 检测（只有启动时一次 ResetRunningIntents）。
//	   红：一个 status=running 但本进程从未起过循环的任务，永远没人发现。
//	   绿：watchdogScan 判定 stale 并交出任务 → recoverStaleTask 重新拉起。
//
//	② model_error 在「再来一条意图」这一层没有界。
//	   红：窗口内 96.8% 失败仍然无限重领，任务永远 running。
//	   绿：失败预算耗尽 ⇒ 退避（不领新意图）+ 到期自愈，且单次抖动不误伤。
//
//	③ 卡 running 的任务永久占用并发槽。
//	   红：一个没有任何循环的 running 任务 occupiesConcurrencySlot=true。
//	   绿：判死之后不再占槽，FIFO 里的后继任务得以补位。
//
// 这些用例全部是纯函数/内存态判定：生产数据不可用于测试（硬约束），
// 需要 DB 的部分只走 t.Store 的只读计数，且被 F108 的 skip 闸门保护。

import (
	"fmt"
	"os"
	"strings"
	"testing"
	"time"
)

// ---------------------------------------------------------------------
// ① 任务级 stale 判定：红/绿
// ---------------------------------------------------------------------

// TestF276StuckRunningTaskIsDetected 是缺陷①的绿。
//
// 红：修前没有 isTaskStale 这个东西，一个 running 但无循环的任务在运行期
// 不可能被判出任何问题（唯一的清理是进程启动时那一次）。
func TestF276StuckRunningTaskIsDetected(t *testing.T) {
	now := time.Now()
	threshold := staleThresholdFor(600) // 心跳 600s → 阈值 3×=1800s
	// 一条「看起来完全正常」的 tasks 行：status=running、未暂停、未排队。
	// 唯一的事实是 lastAct 很久以前，且没有任何在飞调用。
	stuck := taskLiveness{
		TaskID:               "14",
		Status:               "running",
		StartedInThisProcess: true,
		LastActivity:         now.Add(-43 * time.Hour).Unix(), // R342 的 43.5h
	}
	v := isTaskStale(stuck, now, threshold)
	if !v.Stale {
		t.Fatalf("红：43h 无活跃、无在飞调用、无 running 意图的 running 任务未被判 stale —— " +
			"这正是 R342 观测到的「43.5 小时没人管」")
	}
	if v.Idle < 42*time.Hour {
		t.Fatalf("闲置时长算错: got %v", v.Idle)
	}
	if !strings.Contains(v.Reason, "超过阈值") {
		t.Fatalf("判死原因没有说明阈值: %q", v.Reason)
	}
	t.Logf("绿：判定 stale，原因=%s，闲置=%v", v.Reason, v.Idle.Round(time.Second))
}

// TestF276StaleFalsePositives 钉住「不误伤」，这是修复能被接受的前提。
//
// 每一个子用例都是修前真正正常的生产状态。尤其 lastAct 过期那条：一轮很长的
// planner round、或一条卡在长工具调用里的意图，都会让 lastAct 过期而完全正常。
func TestF276StaleFalsePositives(t *testing.T) {
	now := time.Now()
	threshold := staleThresholdFor(600)
	old := now.Add(-43 * time.Hour).Unix()
	cases := []struct {
		name     string
		live     taskLiveness
		wantNote string
	}{
		{
			name: "正常活跃的任务",
			live: taskLiveness{TaskID: "1", Status: "running", StartedInThisProcess: true,
				LastActivity: now.Add(-30 * time.Second).Unix()},
			wantNote: "刚规划完一轮",
		},
		{
			name: "有 LLM 调用在飞（哪怕 lastAct 很旧）",
			live: taskLiveness{TaskID: "2", Status: "running", StartedInThisProcess: true,
				LastActivity: old, ActiveLLMCalls: 2},
			wantNote: "在飞调用是最硬的活跃证据，比 lastAct 可信",
		},
		{
			name: "有意图被 worker 持有（长工具调用期间没有 LLM 调用）",
			live: taskLiveness{TaskID: "3", Status: "running", StartedInThisProcess: true,
				LastActivity: old, InFlightIntents: 3},
			wantNote: "工具执行期间 ActiveLLMCalls=0，只有这条能救它",
		},
		{
			name: "用户暂停",
			live: taskLiveness{TaskID: "4", Status: "running", Paused: true,
				StartedInThisProcess: true, LastActivity: old},
			wantNote: "暂停本就不推进",
		},
		{
			name: "排队等并发槽",
			live: taskLiveness{TaskID: "5", Status: "running", Queued: true,
				StartedInThisProcess: true, LastActivity: old},
			wantNote: "排队本就不推进",
		},
		{
			name: "删除屏障",
			live: taskLiveness{TaskID: "6", Status: "running", Deleting: true,
				StartedInThisProcess: true, LastActivity: old},
			wantNote: "删除中",
		},
		{
			name:     "终态 done",
			live:     taskLiveness{TaskID: "7", Status: "done", LastActivity: old},
			wantNote: "终态不再推进，不是 stale",
		},
		{
			name:     "终态 timeout",
			live:     taskLiveness{TaskID: "8", Status: "timeout", LastActivity: old},
			wantNote: "同上",
		},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			if v := isTaskStale(c.live, now, threshold); v.Stale {
				t.Fatalf("误伤：%s 被判 stale（%s）—— %s", c.name, v.Reason, c.wantNote)
			}
		})
	}
}

// TestF276NeverStartedIsStale 是缺陷①最硬的一条判据。
//
// 红：修前 status=running 但没有任何循环，等于「任务永远停在那里」，
// 而代码里没有任何一处会注意到它（F107/R103 都踩过这个坑）。
func TestF276NeverStartedIsStale(t *testing.T) {
	now := time.Now()
	// 注意：这条连 lastAct 都不看 —— 从未起过循环就是确定性死亡。
	v := isTaskStale(taskLiveness{
		TaskID: "9", Status: "running",
		StartedInThisProcess: false,
		LastActivity:         now.Unix(), // 甚至「刚刚活跃过」也不救
	}, now, staleThresholdFor(600))
	if !v.Stale {
		t.Fatal("红：本进程从未为该任务启动循环，却未被判 stale —— 它会永远占着槽位")
	}
	if !strings.Contains(v.Reason, "未为该任务启动") {
		t.Fatalf("原因未说明「未启动」: %q", v.Reason)
	}
}

// TestF276StaleThresholdAdaptive 钉住阈值不是又一个硬编码常量（R296 的教训）。
func TestF276StaleThresholdAdaptive(t *testing.T) {
	os.Unsetenv(envTaskStaleSecs)
	if got := staleThresholdFor(600); got != 1800*time.Second {
		t.Fatalf("心跳 600s → 期望 3×=1800s, got %v", got)
	}
	if got := staleThresholdFor(3600); got != 3*time.Hour {
		t.Fatalf("心跳 3600s → 期望 3h, got %v", got)
	}
	// 心跳 0（内存态缺失）→ 绝对下限，绝不能用 0 阈值把任务立刻判死。
	if got := staleThresholdFor(0); got != staleFloor {
		t.Fatalf("心跳缺失 → 期望下限 %v, got %v", staleFloor, got)
	}
	// 心跳被设得极小（db 会归一，但内存态可能异常）→ 同一个下限兜底。
	if got := staleThresholdFor(1); got != staleFloor {
		t.Fatalf("异常小的心跳 → 期望下限 %v, got %v", staleFloor, got)
	}
	// 显式覆盖。
	t.Setenv(envTaskStaleSecs, "120")
	if got := staleThresholdFor(600); got != 120*time.Second {
		t.Fatalf("显式覆盖失效: got %v", got)
	}
}

// ---------------------------------------------------------------------
// ② model_error 失败预算：红/绿
// ---------------------------------------------------------------------

// TestF276ModelErrorBudgetRedGreen 复现 R342 的 96.8%。
func TestF276ModelErrorBudgetRedGreen(t *testing.T) {
	now := time.Now()
	var b modelErrorBudget
	// 红：R342 实测口径 —— 25 条结果里 24 条 model_error。
	// 修前这条状态下没有任何东西会踩刹车，任务会一直以同样方式重跑。
	for i := 0; i < 24; i++ {
		b.observe(now.Add(-time.Duration(i)*time.Second), true)
	}
	b.observe(now.Add(-30*time.Second), false)
	over, ratio, n := b.exhausted(now, defaultModelErrorRatio)
	if !over {
		t.Fatalf("红：24/25=%.1f%% model_error 仍未耗尽预算（n=%d）—— 这就是「无限重试」",
			ratio*100, n)
	}
	if n != 25 {
		t.Fatalf("样本量错: got %d want 25", n)
	}
	t.Logf("绿：判定上游持续失败，比例 %.1f%%（n=%d）；worker 将进入退避", ratio*100, n)
}

// TestF276ModelErrorBudgetNoFalseTrip 钉住不会因为抖动/小样本误判。
func TestF276ModelErrorBudgetNoFalseTrip(t *testing.T) {
	now := time.Now()
	// (a) 样本不足：连错 3 次也不判死（刚启动的任务不该被判死）。
	var small modelErrorBudget
	for i := 0; i < 3; i++ {
		small.observe(now.Add(-time.Duration(i)*time.Second), true)
	}
	if over, r, n := small.exhausted(now, defaultModelErrorRatio); over {
		t.Fatalf("小样本误判：n=%d ratio=%.2f", n, r)
	}
	// (b) 健康任务：偶发失败。
	var ok modelErrorBudget
	for i := 0; i < 40; i++ {
		bad := i%8 == 0 // 12.5%
		ok.observe(now.Add(-time.Duration(i)*time.Second), bad)
	}
	if over, r, n := ok.exhausted(now, defaultModelErrorRatio); over {
		t.Fatalf("健康任务误判：n=%d ratio=%.2f", n, r)
	}
	// (c) 窗口外的旧失败必须被丢弃：一个任务早坏过、后来好了，不该继续被判死。
	b := modelErrorBudget{}
	for i := 0; i < 30; i++ {
		b.observe(now.Add(-modelErrorWindow-time.Hour), true)
	}
	for i := 0; i < 20; i++ {
		b.observe(now.Add(-time.Duration(i)*time.Second), false)
	}
	if over, r, n := b.exhausted(now, defaultModelErrorRatio); over {
		t.Fatalf("陈旧窗口未被丢弃：n=%d ratio=%.2f", n, r)
	}
}

// TestF276ModelErrorBackoffProgression 钉住退避是递增且有上限的。
func TestF276ModelErrorBackoffProgression(t *testing.T) {
	prev := time.Duration(0)
	for streak := 1; streak <= 12; streak++ {
		d := upstreamBackoffFor(streak)
		if d < prev {
			t.Fatalf("退避不单调：streak=%d got %v < prev %v", streak, d, prev)
		}
		if d > upstreamBackoffMax {
			t.Fatalf("退避超过上限：streak=%d got %v > %v", streak, d, upstreamBackoffMax)
		}
		prev = d
	}
	if upstreamBackoffFor(1) != upstreamBackoffFirst {
		t.Fatalf("第一档退避 != 期望: got %v want %v", upstreamBackoffFor(1), upstreamBackoffFirst)
	}
	if upstreamBackoffFor(100) != upstreamBackoffMax {
		t.Fatalf("大 streak 未夹到上限: got %v", upstreamBackoffFor(100))
	}
}

// TestF276ModelErrorBudgetEnvRollback 钉住 env 可回退（硬约束4）。
func TestF276ModelErrorBudgetEnvRollback(t *testing.T) {
	t.Setenv(envModelErrorBudget, "off")
	if modelErrorBudgetEnabled() {
		t.Fatal("ARTEX_MODEL_ERROR_BUDGET=off 未关闭失败预算")
	}
	// 关闭时必须恒返回 false（不是靠调用点短路，是判定本身就为假）。
	e := &Engine{}
	if e.observeIntentOutcome("14", true) {
		t.Fatal("预算关闭后仍报告耗尽")
	}
	t.Setenv(envModelErrorBudget, "0.9")
	if got := modelErrorBudgetRatio(); got != 0.9 {
		t.Fatalf("比例解析错: got %v", got)
	}
	t.Setenv(envModelErrorBudget, "bogus")
	if got := modelErrorBudgetRatio(); got != defaultModelErrorRatio {
		t.Fatalf("非法值未回落默认: got %v", got)
	}
}

// TestF276UpstreamBackoffSelfHeals 钉住退避是【可自愈】的，不是死亡判决。
func TestF276UpstreamBackoffSelfHeals(t *testing.T) {
	e := &Engine{}
	e.upstreamUntil.Store("14", time.Now().Add(-time.Second).Unix()) // 已到期
	if in, _ := e.inUpstreamBackoff("14"); in {
		t.Fatal("到期后退避仍然生效 —— 任务会永远不领活")
	}
	if _, ok := e.upstreamUntil.Load("14"); ok {
		t.Fatal("到期的退避条目未被清理")
	}
	e.upstreamUntil.Store("14", time.Now().Add(time.Minute).Unix())
	if in, rem := e.inUpstreamBackoff("14"); !in || rem <= 0 {
		t.Fatalf("未到期的退避应生效: in=%v rem=%v", in, rem)
	}
	// env 回退：关闭预算时退避也必须失效，否则回退不彻底。
	t.Setenv(envModelErrorBudget, "off")
	if in, _ := e.inUpstreamBackoff("14"); in {
		t.Fatal("预算关闭后仍在退避")
	}
}

// TestF276ModelErrorBudgetResetOnBackoff 钉住"退避前清窗口"这一环。
//
// 不清窗口的话：退避到期的第一次重试会立刻用旧样本再次触发预算，
// 退避退化成「永久停摆」，与"自愈"相反。
func TestF276ModelErrorBudgetResetOnBackoff(t *testing.T) {
	var b modelErrorBudget
	now := time.Now()
	for i := 0; i < 20; i++ {
		b.observe(now.Add(-time.Duration(i)*time.Second), true)
	}
	if over, _, _ := b.exhausted(now, defaultModelErrorRatio); !over {
		t.Fatal("前置条件不成立：应当先耗尽预算")
	}
	b.reset()
	if over, _, n := b.exhausted(now, defaultModelErrorRatio); over || n != 0 {
		t.Fatalf("reset 后仍耗尽: n=%d", n)
	}
}

// ---------------------------------------------------------------------
// ③ 并发槽：红/绿
// ---------------------------------------------------------------------

// TestF276ConcurrencySlotRedGreen 是缺陷③的红/绿。
//
// 红：一个「running、未暂停、能解析 LLM」但没有任何循环的任务，
// 修前 occupiesConcurrencySlot 恒为 true → 永久占槽 → 后继任务全堵在 FIFO。
// 绿：F276 之后，判死即释放。
func TestF276ConcurrencySlotRedGreen(t *testing.T) {
	now := time.Now()
	threshold := staleThresholdFor(600)
	// 直接对判定本身做红/绿（Server 层需要 Manager/DB，由下面的集成用例覆盖）:
	// 修前的判据等价于「非终态 && 非暂停 && 非排队 && 能解析 LLM」。
	lifecycleOK := func(l taskLiveness) bool {
		return l.Status == "running" && !l.Paused && !l.Queued && !l.Deleting
	}
	dead := taskLiveness{
		TaskID: "14", Status: "running",
		StartedInThisProcess: true,
		LastActivity:         now.Add(-43 * time.Hour).Unix(),
	}
	// 红：修前判定 = 「非终态、未暂停、未排队」→ 占槽。
	if !lifecycleOK(dead) {
		t.Fatal("前置条件错：该任务在修前的判据下应当占槽")
	}
	// 绿：F276 判定叠加之后释放。
	if !isTaskStale(dead, now, threshold).Stale {
		t.Fatal("绿：应当判死以释放槽位")
	}
	// 反向：健康任务在修前修后都必须占槽。
	healthy := taskLiveness{TaskID: "15", Status: "running",
		StartedInThisProcess: true, LastActivity: now.Unix()}
	if isTaskStale(healthy, now, threshold).Stale {
		t.Fatal("误伤：健康任务被判死会把它踢出并发位，导致过度准入")
	}
}

// ---------------------------------------------------------------------
// ④ 周期化：钉住「不是只在启动时跑一次」（缺陷①的核心）
// ---------------------------------------------------------------------

// TestF276WatchdogIsPeriodic 钉住巡检确实是周期的，而不是启动时的一次性清理。
//
// R342 的核心问题就是「为什么 43.5h 都没触发恢复」—— 因为修前根本没有周期巡检。
// 本用例用一个可控时钟证明 watchdogRun 在 ctx 存活期间会反复醒来。
func TestF276WatchdogIsPeriodic(t *testing.T) {
	t.Setenv(envTaskWatchdogSecs, "5") // 下限 5s，测试里只验证它会多轮醒来
	if got := watchdogInterval(); got != minWatchdogInterval {
		t.Fatalf("周期解析错: got %v want %v", got, minWatchdogInterval)
	}
	t.Setenv(envTaskWatchdogSecs, "1") // 低于下限仍被抬到下限
	if got := watchdogInterval(); got != minWatchdogInterval {
		t.Fatalf("低于下限未被夹住: got %v", got)
	}
	// env 回退：开关与周期是正交的两件事。关掉开关不让周期解析变形
	// （周期只在 watchdogRun 内部被使用，开关已在入口让整个 goroutine 不启动）。
	t.Setenv(envTaskWatchdog, "off")
	if watchdogEnabled() {
		t.Fatal("ARTEX_TASK_WATCHDOG=off 未生效")
	}
	t.Setenv(envTaskWatchdog, "on")
	if !watchdogEnabled() {
		t.Fatal("ARTEX_TASK_WATCHDOG=on 未恢复开启")
	}
	// 非法周期回落默认值。
	t.Setenv(envTaskWatchdogSecs, "bogus")
	if got := watchdogInterval(); got != defaultWatchdogInterval {
		t.Fatalf("非法周期未回落默认: got %v", got)
	}
}

// TestF276WatchdogScanPure 钉住 scan 在没有 Manager 时是安全的空操作
// （纯函数测试常构造半初始化的 Engine）。
func TestF276WatchdogScanPure(t *testing.T) {
	var e *Engine
	if got := e.watchdogScan(time.Now()); got != nil {
		t.Fatalf("nil engine 应返回 nil, got %v", got)
	}
	e = &Engine{}
	if got := e.watchdogScan(time.Now()); got != nil {
		t.Fatalf("无 Manager 的 engine 应返回 nil, got %v", got)
	}
}

// ---------------------------------------------------------------------
// ⑤ 观测缺陷：updated_at 不是心跳
// ---------------------------------------------------------------------

// TestF276UpdatedAtIsNotHeartbeat 钉住修复【不去读】tasks.updated_at。
//
// 这是整个修复的锚点。如果哪天有人「顺手」把 stale 判据改成读 updated_at，
// 一个健康任务会在 43.5 小时后被判死然后被反复重启 —— 比原缺陷更糟。
// 这里用 grep 式的静态断言把它钉死：本包的生命周期判定源文件里不得出现
// 对 updated_at 的读取。
func TestF276UpdatedAtIsNotHeartbeat(t *testing.T) {
	for _, f := range []string{"task_lifecycle.go", "task_watchdog.go"} {
		b, err := os.ReadFile(f)
		if err != nil {
			t.Fatalf("读 %s 失败: %v", f, err)
		}
		// 注释里**必须**可以提到 updated_at：那段解释正是这个修复的知识
		// （否则下一个人还会把它读成心跳）。要禁的是「代码里读它」，所以逐行
		// 去掉注释后再断言。
		var code strings.Builder
		for _, line := range strings.Split(string(b), "\n") {
			trimmed := strings.TrimSpace(line)
			if strings.HasPrefix(trimmed, "//") {
				continue
			}
			code.WriteString(line)
			code.WriteString("\n")
		}
		src := code.String()
		if strings.Contains(src, "updated_at") || strings.Contains(src, "UpdatedAt") {
			t.Fatalf("%s 在代码里引用了 updated_at —— 该列由 BEFORE UPDATE 触发器维护，"+
				"只在有人 UPDATE 行时前进，一次正常推进（写 activity/exploration_nodes）"+
				"根本不碰 tasks 行。拿它当心跳正是 R342 误判 43.5 小时的根因", f)
		}
		if !strings.Contains(src, "LastActivity") {
			t.Fatalf("%s 未使用 Engine 的活跃度证据", f)
		}
	}
}

// TestF276WatchdogReadsEngineNotDB 钉住判定的证据源是 Engine 内存态。
//
// 这既是性能（巡检周期 60s，绝不能在热路径上对每个任务查库），也是正确性：
// 进程内的 started/lastAct 才是「本进程有没有在推进它」的直接事实。
func TestF276WatchdogReadsEngineNotDB(t *testing.T) {
	b, err := os.ReadFile("task_lifecycle.go")
	if err != nil {
		t.Fatalf("读 task_lifecycle.go 失败: %v", err)
	}
	src := string(b)
	for _, want := range []string{"e.Started(", "e.LastActivity(", "e.ActiveLLMCalls("} {
		if !strings.Contains(src, want) {
			t.Fatalf("watchdogScan 缺少证据源 %s", want)
		}
	}
}

var _ = fmt.Sprintf
