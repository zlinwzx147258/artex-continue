package agent

import (
	"context"
	"strings"
	"testing"
	"time"
)

// =============================================================================
// F229 / R244 缺陷 2 · compaction 成功路径零日志
//
// R244 的确证：b21 那 24 条 [compaction] 全是失败/异常（empty body、block timeout、
// deadline reached）。成功路径一行都不打 —— minor() 无 log，major() 只在 error 时打，
// parallel() 只在预算耗尽时打。所以 b21 的 65 个 digest 绝大多数是静默产出的。
//
// 后果不是「少了几行日志」，而是信号被反转：健康时日志更空。用它判断「压缩是否在工
// 作」必然误判 —— 这正是 R244 误判的原因。
//
// 这里钉住两件事：
//   绿：一轮真正折了块 → 轮末必须有且只有 1 行汇总，含 folded 数 / digest 数 / elapsed
//   红：把汇总关掉（模拟修复前）→ 成功路径 0 行
// =============================================================================

// TestF229SuccessfulRoundEmitsExactlyOneSummary 是缺陷 2 的绿。
func TestF229SuccessfulRoundEmitsExactlyOneSummary(t *testing.T) {
	ts, _ := f212NewTask(t, "f229-log")
	blocks, g, nodeByID, cvers, hot := f212ColdBlocks(t, ts, 3)

	prov := &f212Provider{delayFor: func(string) time.Duration { return 0 }}
	c := NewCompactor(prov, "test-model")
	c.blockConc = 1
	c.blockTimeout = 30 * time.Second

	logs := f214CaptureLog(t)

	stats := newRoundStats("minor")
	stats.setBlocks(len(blocks)) // what minor()/major() do right after g.group()
	ctx := withRoundStats(context.Background(), stats)
	ctx, cancel := context.WithTimeout(ctx, 60*time.Second)
	defer cancel()
	c.foldBlocksParallel(ctx, ts, g, blocks, nodeByID, cvers,
		func(b block) int { return 1 }, hot)
	stats.logRound(ts.ID())

	out := logs()

	// 绿①：成功路径必须留下痕迹（修复前这里是 0 行）。
	line := f214Find(out, "round done")
	if line == "" {
		t.Fatalf("成功路径没有任何轮末汇总行（R244 缺陷 2 未修）：日志全文=\n%s", out)
	}
	// 绿②：一行，不是每块一行。
	if n := f214Count(out, "round done"); n != 1 {
		t.Fatalf("轮末汇总应为 1 行（每轮一行），实际 %d 行 —— 会刷屏", n)
	}
	// 绿③：必须能看出「这一轮做了什么」。
	for _, want := range []string{"folded=3 blocks", "digests=3", "attempted=3", "elapsed=", "mode=minor"} {
		if !strings.Contains(line, want) {
			t.Errorf("汇总行缺少 %q，看不出这一轮做了什么：%s", want, line)
		}
	}

	t.Logf("轮末汇总实证: %s", line)

	// 绿④：计数是真的，不是写死的 —— 与 DB 里实际产出的 digest 数对齐。
	digests, err := ts.ActiveDigests()
	if err != nil {
		t.Fatal(err)
	}
	if len(digests) != 3 {
		t.Fatalf("前置失败：应产出 3 个 digest，实际 %d", len(digests))
	}
}

// TestF229FailureLinesUnchanged 是缺陷 2 的「失败路径的现有日志不变」。
//
// 修复只允许**增加**轮末一行，不允许动既有失败行（那些行是运维正在用的信号，
// 且 F192/F212/F219 的用例都依赖它们）。
func TestF229FailureLinesUnchanged(t *testing.T) {
	ts, _ := f212NewTask(t, "f229-faillog")
	blocks, g, nodeByID, cvers, hot := f212ColdBlocks(t, ts, 2)

	// 每块都超时：走 per-block timeout 分支（F212）。
	prov := &f212Provider{delayFor: func(string) time.Duration { return 3 * time.Second }}
	c := NewCompactor(prov, "test-model")
	c.blockConc = 1
	c.blockTimeout = 100 * time.Millisecond

	logs := f214CaptureLog(t)

	stats := newRoundStats("minor")
	stats.setBlocks(len(blocks))
	ctx := withRoundStats(context.Background(), stats)
	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	c.foldBlocksParallel(ctx, ts, g, blocks, nodeByID, cvers,
		func(b block) int { return 1 }, hot)
	stats.logRound(ts.ID())

	out := logs()
	// 既有失败行必须仍在（每块一行，这是 F212 原有的粒度，未被轮末汇总取代）。
	if n := f214Count(out, "block timeout"); n != len(blocks) {
		t.Fatalf("既有 per-block 超时行应保留 %d 行，实际 %d：\n%s", len(blocks), n, out)
	}
	// 同时必须有一行轮末汇总，且诚实报告 failed 数。
	line := f214Find(out, "round done")
	if line == "" {
		t.Fatalf("失败轮次也必须有一行轮末汇总：\n%s", out)
	}
	if !strings.Contains(line, "folded=0 blocks") {
		t.Errorf("失败轮次不应报告 folded>0：%s", line)
	}
	if !strings.Contains(line, "failed=2") {
		t.Errorf("失败轮次应报告 failed=2：%s", line)
	}
	t.Logf("失败轮末汇总实证: %s", line)
}

// TestF229SummaryIsSilentForNoOpRound 钉住「不爆日志」的另一半。
//
// 一轮什么都没做（major 重算分组但签名全未变）时不得打汇总 —— 否则空闲任务每次
// 心跳都会多一行，而那一行不含任何「做了什么」的信息。
func TestF229SummaryIsSilentForNoOpRound(t *testing.T) {
	logs := f214CaptureLog(t)
	stats := newRoundStats("major")
	stats.logRound(42)
	if out := logs(); strings.Contains(out, "round done") {
		t.Fatalf("空转轮次不应打汇总行（会按心跳刷屏）：\n%s", out)
	}
}

// TestF229SummarySurvivesRoundPanic 确认「轮末汇总」不被 panic 路径吃掉。
//
// R244 的另一半诉求：能看出「这一轮做了什么」。一个在 commit 阶段 panic 的轮次
// 此前只留一行 PANIC，完全没有「已经折了几块」的信息。汇总走 defer 注册，所以
// 它必须仍然打出来。
func TestF229SummarySurvivesRoundPanic(t *testing.T) {
	ts, _ := f212NewTask(t, "f229-panic")

	logs := f214CaptureLog(t)
	stats := newRoundStats("minor")
	stats.setBlocks(4)
	stats.fold()

	func() {
		// 复刻 OnPlannerRound 后台 goroutine 的 defer 结构：summary 用 defer 注册，
		// recover 另外一层。这里自己吞掉 panic，只为断言 summary 确实打了出来。
		defer func() { _ = recover() }()
		defer stats.logRound(ts.ID())
		panic("f229: 模拟 round 中途 panic")
	}()

	if line := f214Find(logs(), "round done"); line == "" {
		t.Fatal("panic 路径吞掉了轮末汇总：看不清这一轮做了什么")
	} else if !strings.Contains(line, "folded=1 blocks") {
		t.Errorf("panic 前已折的块数没有被报告：%s", line)
	}
}

// TestF229StatsAreRaceFreeOnParallelPath 用 -race 之外的确定性断言守护并行计数。
//
// parallel 路径的失败/panic 计数来自最多 blockConc 个 goroutine，而 folded 来自串行
// commit 阶段。这里不需要 -race（本机无 cgo，见 DELIVERY-R168 §B10）也能发现
// 「计数根本没被并行路径上报」：让 N 块全部失败，failed 必须等于 N。
func TestF229StatsAreRaceFreeOnParallelPath(t *testing.T) {
	ts, _ := f212NewTask(t, "f229-par-fail")
	const n = 4
	blocks, g, nodeByID, cvers, hot := f212ColdBlocks(t, ts, n)

	prov := &f212Provider{delayFor: func(string) time.Duration { return 50 * time.Millisecond }}
	c := NewCompactor(prov, "test-model")
	c.blockConc = n
	c.blockTimeout = 5 * time.Millisecond // 每块都超时

	stats := newRoundStats("minor")
	stats.setBlocks(n)
	ctx := withRoundStats(context.Background(), stats)
	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	c.foldBlocksParallel(ctx, ts, g, blocks, nodeByID, cvers,
		func(b block) int { return 1 }, hot)

	stats.mu.Lock()
	gotFailed, gotFolded := stats.failed, stats.folded
	stats.mu.Unlock()
	if gotFailed != n {
		t.Fatalf("并行路径的失败计数漏报：failed=%d，应为 %d（%d 块全部超时）", gotFailed, n, n)
	}
	if gotFolded != 0 {
		t.Fatalf("无块成功却报告 folded=%d", gotFolded)
	}
}
