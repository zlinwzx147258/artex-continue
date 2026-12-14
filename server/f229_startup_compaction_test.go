package server

import (
	"context"
	"log"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/Autumn-27/artex/agent"
	"github.com/Autumn-27/artex/db"
)

// =============================================================================
// F229 / R244 缺陷 1 · 重启后有长达 600 秒的 compaction 空窗
//
// R244 的精确解释：
//   Run() 仅在 HasActiveIntent()==false 时才 kick 首轮。启动瞬间，17 个 worker 立刻
//   把 open 意图 claim 成 running（实测 exp12:1 + exp14:6）→ kick 被跳过。此后无
//   worker 完成 → 无 t.Notify() → planner 一直睡到 启动+600s 的心跳。而
//   OnPlannerRound 只在 planner.Plan 内调用，所以这 10 分钟里 compaction 根本没有入口。
//
// 关键判断（本文件的第一个用例就是它的证据）：**kick 的条件是有意的**。上游提交
// 4835cb5「种子意图任务误触发首轮 planner(Frontier 只数 open 与 worker claim 竞态)」
// 就是为了修「误 kick 一个多余侦察轮」。所以缺陷不是 kick 条件写错了，而是
// **compaction 的唯一入口挂在 planner.Plan 上**，使「不 kick 首轮」意外等于「不压缩」。
// 修法因此是解耦（plannerLoop 启动即 kick 压缩），不是放宽 kick 条件。
//
//   红：有 active intent 时启动 → 600s 内没有任何 compaction 入口（round_no 不动）
//   绿：plannerLoop 启动即 kick → 5s 内 round_no 推进
// =============================================================================

// f229CaptureLog 抓取 log 输出（仅本包内测试用；日志是「启动即压缩」的唯一可观察痕迹）。
func f229CaptureLog(t *testing.T) func() string {
	t.Helper()
	var mu sync.Mutex
	var sb strings.Builder
	old, oldFlags := log.Writer(), log.Flags()
	log.SetOutput(&f229LogWriter{mu: &mu, sb: &sb})
	log.SetFlags(0)
	t.Cleanup(func() {
		log.SetOutput(old)
		log.SetFlags(oldFlags)
	})
	return func() string {
		mu.Lock()
		defer mu.Unlock()
		return sb.String()
	}
}

type f229LogWriter struct {
	mu *sync.Mutex
	sb *strings.Builder
}

func (w *f229LogWriter) Write(p []byte) (int, error) {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.sb.Write(p)
}

// f229Setup 建任务 + 引擎 + 带 compactor 的 planner（复刻 task_llm.go 的接线：
// pl.SetCompactor(agent.NewCompactor(...))，否则 compaction 永远没有出口）。
func f229Setup(t *testing.T, name string) (*Manager, *Task, *Engine) {
	t.Helper()
	m, err := NewManager(t.TempDir(), "")
	if err != nil {
		f169DBUnavailable(t, err)
	}
	t.Cleanup(func() { _ = m.Close() })

	task, err := m.CreateTask(name, name, nil, 0, 0)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _, _ = m.DeleteTask(task.ID, DeleteTaskOptions{}) })

	// 必须有 open goal：否则 plannerLoop 会走 goalless 分支在 Plan 之前 return，
	// 规划轮根本不会到达 OnPlannerRound —— 那样测的就不是本缺陷了。
	if _, err := task.Store.AddGoal(map[string]any{"summary": "f229 goal"}, "test"); err != nil {
		t.Fatal(err)
	}

	prov := &f107Provider{calls: make(chan struct{}, 8)}
	planner := agent.NewPlanner(prov, "f229-model", m.dir, nil, 10000, 1)
	planner.SetNonStreaming(func() bool { return true })
	planner.SetCompactor(agent.NewCompactor(prov, "f229-model"))

	engine := NewEngine(m)
	engine.SetAuthoritativeAgentResolver(func(*Task) (*agent.Planner, *agent.Worker) { return planner, nil })
	return m, task, engine
}

// f229RoundNo 读「压缩轮次」这个持久事实：它是 compaction 入口被打开的唯一硬证据
// （日志可以被改格式，round_no 不会）。
func f229RoundNo(t *testing.T, task *Task) int64 {
	t.Helper()
	r, err := task.Store.RoundNo()
	if err != nil {
		t.Fatalf("读取 round_no 失败: %v", err)
	}
	return r
}

// TestF229KickConditionIsIntentionalNotAccidental 确证「kick 是有意的」。
//
// 两个方向都必须成立，否则本缺陷的修法要重新评估：
//
//	① 无 active intent → Run() 确实 kick 首轮（日志出现「规划中」）；
//	② 有 active intent（= 重启瞬间被 claim 成 running）→ Run() 确实**跳过**首轮。
//
// 用 running 而不是 open：worker 只领 open 意图，所以 running 的种子意图不会被
// worker 执行，也就不会产生「worker 完成 → Notify」的偶然唤醒 —— 这样观察到的
// 规划轮只可能来自 Run() 的 kick。
func TestF229KickConditionIsIntentionalNotAccidental(t *testing.T) {
	t.Run("no_active_intent_kicks_first_round", func(t *testing.T) {
		_, task, engine := f229Setup(t, "f229 kick empty")
		if has, err := task.Store.HasActiveIntent(); err != nil || has {
			t.Fatalf("前置失败：新任务 HasActiveIntent 应为 false (has=%v err=%v)", has, err)
		}
		logs := f229CaptureLog(t)
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		engine.Run(ctx, task)
		if !f229WaitLog(logs, "规划中", 10*time.Second) {
			t.Fatalf("无 active intent 时 Run 没有 kick 首轮规划 —— 上游 kick 语义已变，本缺陷修法需重新评估：\n%s", logs())
		}
		engine.StopTask(task.ID)
	})

	t.Run("active_intent_skips_first_round", func(t *testing.T) {
		_, task, engine := f229Setup(t, "f229 kick seeded")
		intentID, err := task.Store.AddIntent(map[string]any{"action": "f229 seed"}, 1, nil, "test")
		if err != nil {
			t.Fatal(err)
		}
		f229MarkRunning(t, task.Store, intentID)
		if has, err := task.Store.HasActiveIntent(); err != nil || !has {
			t.Fatalf("前置失败：应检测到 active intent (has=%v err=%v)", has, err)
		}

		logs := f229CaptureLog(t)
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		before := f229RoundNo(t, task)
		engine.Run(ctx, task)

		// debounce(800ms) + 规划轮启动开销；给足 3s 仍不见「规划中」才说明被跳过。
		time.Sleep(3 * time.Second)
		if out := logs(); strings.Contains(out, "规划中") {
			t.Fatalf("有 active intent 时 Run 仍 kick 了首轮 —— 前提不成立（这不是缺陷 1 的现状）：\n%s", out)
		}
		// 而 compaction 必须已经有入口（这就是修法；红态下这里 before==after）。
		if after := f229RoundNo(t, task); after <= before {
			t.Fatalf("启动未触发压缩：round_no 未推进（%d → %d）—— 首轮 planner 被跳过时 compaction 无入口，正是 R244 的 600s 空窗", before, after)
		}
		engine.StopTask(task.ID)
	})
}

// TestF229StartupCompactionFiresWithoutPlannerRound 是缺陷 1 的绿。
//
// 直接跑 plannerLoop（它的第一句就是 kickStartupCompaction），在**没有任何 Notify、
// 也不等 600s 心跳**的前提下，断言压缩轮在 5s 内被打开。
func TestF229StartupCompactionFiresWithoutPlannerRound(t *testing.T) {
	_, task, engine := f229Setup(t, "f229 startup")

	intentID, err := task.Store.AddIntent(map[string]any{"action": "f229 startup seed"}, 1, nil, "test")
	if err != nil {
		t.Fatal(err)
	}
	f229MarkRunning(t, task.Store, intentID)

	// 心跳 600s：若修法无效，「启动后立刻压缩」这条断言不可能靠心跳侥幸通过。
	if got := plannerHeartbeatInterval(task); got < 600*time.Second {
		t.Fatalf("前置失败：心跳应为 600s（否则本用例无法区分「启动即压缩」与「心跳唤醒」），实际 %v", got)
	}

	logs := f229CaptureLog(t)
	before := f229RoundNo(t, task)

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := make(chan struct{})
	go func() {
		defer close(done)
		engine.plannerLoop(ctx, task)
	}()

	start := time.Now()
	ok := false
	for time.Since(start) < 5*time.Second {
		if f229RoundNo(t, task) > before {
			ok = true
			break
		}
		time.Sleep(20 * time.Millisecond)
	}
	elapsed := time.Since(start)
	cancel()
	<-done

	if !ok {
		t.Fatalf("plannerLoop 启动 5s 内没有打开压缩入口（round_no 仍为 %d）—— 600s 空窗未修：\n%s", before, logs())
	}
	out := logs()
	// F235/R257: 措辞从「启动即触发压缩」改为「启动即尝试压缩」—— 该行打在 OnPlannerRound
	// 的门禁(needMinor/needMajor、cooldown)之前，说「触发」就是过度宣称。这里跟着改 needle；
	// 真开跑的硬证据另有断言：round_no 推进 + (后续用例) `round done`。
	if !strings.Contains(out, "启动即尝试压缩") {
		t.Errorf("缺少「启动即尝试压缩」的因果日志，无法与规划轮驱动的压缩区分开：\n%s", out)
	}
	t.Logf("启动即压缩实证: round_no %d → %d，耗时 %v（心跳 %v）", before, f229RoundNo(t, task), elapsed, plannerHeartbeatInterval(task))
}

// f229MarkRunning 把意图从 open 推到 running，模拟「重启瞬间 worker 抢先 claim」。
func f229MarkRunning(t *testing.T, store *db.ExplorationStore, intentID int64) {
	t.Helper()
	if err := transitionIntentState(store, intentID, "open", "running"); err != nil {
		t.Fatalf("把意图 #%d 置为 running 失败: %v", intentID, err)
	}
}

// f229WaitLog 轮询等待日志里出现 needle。
func f229WaitLog(logs func() string, needle string, timeout time.Duration) bool {
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		if strings.Contains(logs(), needle) {
			return true
		}
		time.Sleep(50 * time.Millisecond)
	}
	return false
}
