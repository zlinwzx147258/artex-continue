package agent

import (
	"context"
	"iter"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Autumn-27/artex/db"
	"github.com/Autumn-27/norma/llm"
)

// =============================================================================
// F218 / R203 · compaction goroutine 的 panic 屏障
//
// R203 核实：agent/compaction.go 的并行压缩 goroutine（原 829 行）与外层后台
// compaction goroutine（原 400 行）都没有 recover()。唯一屏障 runTaskRoutine
// 在 server/engine.go，运行在**另一条 goroutine 栈**上，够不到子 goroutine 的
// panic —— Go 运行时对未被 recover 的 goroutine panic 的处理是**终止整个进程**。
// 即：单个块压缩路径里的任何 panic（provider 适配器、llmrec、store、map 并发写）
// 会杀掉 artex 进程，并波及其它所有在跑的任务。
//
// 本文件用真变异固化修复后的三条性质：
//
//	① 红：把并行 recover 移除（见报告里的变异命令）→ 一个块的 provider panic
//	   直接杀掉测试进程（不是 t.Fatal，是进程死亡）；
//	  绿：panic 被捕获 → 其它块照常提交，进程存活；
//
//	② 红：把 recover 挪到 wg.Done() 之后（注册得更晚 = 执行得更晚）→ panic 在
//	   wg.Done 之前逃逸，wg 计数永不归零，wg.Wait() 死锁；
//	  绿：recover 在最内层 → wg 计数与 sem 槽位都无条件释放；
//
//	③ 绿：panic 的块**不进 poison 表**、**不被提交**（bodies[i] 保持 nil）→
//	   下一轮会重试。panic 是代码路径的缺陷，不是关于请求字节的永久事实。
// =============================================================================

// f218Provider 按 prompt 里的 block 标记决定行为：命中 panicMarker 的调用直接
// panic（模拟 provider 适配器/解码路径的缺陷），其余正常返回 body。
type f218Provider struct {
	panicMarker string
	calls       int32
	panicsFired int32
}

func (p *f218Provider) Stream(_ context.Context, _ llm.CompletionRequest) iter.Seq2[llm.StreamEvent, error] {
	return func(yield func(llm.StreamEvent, error) bool) {
		yield(llm.StreamEvent{Type: llm.SETextDelta, Text: "digest body"}, nil)
	}
}

func (p *f218Provider) Complete(_ context.Context, req llm.CompletionRequest) (llm.Message, string, llm.Usage, error) {
	atomic.AddInt32(&p.calls, 1)
	prompt := f218Prompt(req)
	if p.panicMarker != "" && strings.Contains(prompt, p.panicMarker) {
		atomic.AddInt32(&p.panicsFired, 1)
		// 真实的 panic，不是 error —— 这正是 R203 指出的不可达路径。（延迟 1ms
		// 让并发的健康块有机会先起飞，从而证明 panic 没有连带取消它们。）
		time.Sleep(time.Millisecond)
		panic("f218: injected provider panic while compressing " + p.panicMarker)
	}
	return llm.Message{Content: []llm.ContentBlock{{Type: llm.BlockText, Text: "digest body " + f218FirstMarker(prompt)}}}, "end_turn", llm.Usage{}, nil
}

func f218Prompt(req llm.CompletionRequest) string {
	var sb strings.Builder
	for _, m := range req.Messages {
		for _, part := range m.Content {
			sb.WriteString(part.Text)
		}
	}
	return sb.String()
}

// f218FirstMarker 取渲染后 prompt 里第一个 "#<id>"，仅用于给 body 加区分度。
func f218FirstMarker(prompt string) string {
	i := strings.Index(prompt, "#")
	if i < 0 {
		return "?"
	}
	j := i + 1
	for j < len(prompt) && prompt[j] >= '0' && prompt[j] <= '9' {
		j++
	}
	return prompt[i:j]
}

// f218Members 返回该块在 prompt 里的成员标记（成员以 "#<id>" 出现）。
func f218Members(b block) string {
	return "#" + strconv.FormatInt(b.Members[0], 10)
}

// f218Fixture 建一个 n 块的独立冷块任务，返回 foldBlocksParallel 需要的全部入参。
func f218Fixture(t *testing.T, tag string, n int) (ts *db.ExplorationStore, blocks []block, g *coldGraph, nodeByID map[int64]*db.Node, cvers map[int64]int, hot map[int64]bool) {
	t.Helper()
	ts, _ = f212NewTask(t, "f218 "+tag)
	blocks, g, nodeByID, cvers, hot = f212ColdBlocks(t, ts, n)
	return ts, blocks, g, nodeByID, cvers, hot
}

// TestF218ParallelBlockPanicIsContainedAndTheRestStillCommit 是 ①/③ 的红绿。
//
// 绿（当前实现）：一个块的 provider panic 被并行 goroutine 最内层的 recover 兜住，
// 该块本轮不提交、不 poison，其余块全部正常提交，进程存活。
//
// 红（变异）：注释/删除该 recover —— 本测试会以 "panic: f218: injected provider
// panic" 结束并让整个 go test 进程退出（不是 t.Fatal，是进程死亡），这正是生产
// 上 artex.exe 死亡的形态。
func TestF218ParallelBlockPanicIsContainedAndTheRestStillCommit(t *testing.T) {
	const n = 3
	ts, blocks, g, nodeByID, cvers, hot := f218Fixture(t, "contain", n)

	logs := f214CaptureLog(t)
	victim := blocks[0]
	prov := &f218Provider{panicMarker: f218Members(victim)}
	c := NewCompactor(prov, "test-model")
	c.blockConc = 3 // 三块并发：panic 块与健康块同时在飞
	c.blockTimeout = 30 * time.Second

	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()

	done := make(chan struct{})
	go func() {
		defer close(done)
		c.foldBlocksParallel(ctx, ts, g, blocks, nodeByID, cvers,
			func(b block) int { return 1 }, hot)
	}()
	select {
	case <-done:
	case <-time.After(20 * time.Second):
		t.Fatal("foldBlocksParallel 未返回：panic 之后 waitgroup 未归零（defer 顺序错误的形态）")
	}

	// ① panic 块本轮不得被提交（bodies[i] 必须停在 nil，绝不能是半写内容）。
	covered, err := ts.CoveredMembers()
	if err != nil {
		t.Fatal(err)
	}
	for _, m := range victim.Members {
		if _, ok := covered[m]; ok {
			t.Fatalf("panic 的块成员 %d 被提交了：panic 后 bodies[i] 必须保持 nil，不得折叠半写内容", m)
		}
	}
	// ② 其余块必须照常提交 —— 一个块的 panic 不能吞掉同批其它块的工作。
	for i := 1; i < len(blocks); i++ {
		for _, m := range blocks[i].Members {
			if _, ok := covered[m]; !ok {
				t.Fatalf("块 %d 的成员 %d 没有提交：一个块的 panic 拖垮了同批其它块", i, m)
			}
		}
	}
	// ③ panic 不得 poison：panic 不是「关于请求字节的永久事实」，下一轮必须重试。
	c.mu.Lock()
	npoison := len(c.poisoned)
	c.mu.Unlock()
	if npoison != 0 {
		t.Fatalf("panic 的块被 poison 了（%d 条记录）：panic 是代码路径缺陷，不是请求字节的永久事实，下一轮必须重试", npoison)
	}
	// ④ 必须留下可 grep 的 panic 记录，含 block 成员、panic 值与 stack trace。
	got := logs()
	for _, want := range []string{"PANIC during block compression", f218Members(victim), "f218: injected provider panic"} {
		if !strings.Contains(got, want) {
			t.Fatalf("panic 记录缺少 %q，实际日志：\n%s", want, got)
		}
	}
	if !strings.Contains(got, "goroutine") || !strings.Contains(got, "compaction.go") {
		t.Fatalf("panic 记录必须带 stack trace（含 goroutine 头与 compaction.go 帧），实际日志：\n%s", got)
	}
	// ⑤ 同批健康块的 LLM 调用确实发生过（panic 块没有阻断它们）。
	if got := atomic.LoadInt32(&prov.calls); got < int32(n) {
		t.Fatalf("期望至少 %d 次 provider 调用（panic 块 1 次 + 健康块各 1 次），got %d", n, got)
	}
}

// TestF218PanickedBlockIsRetriedNextRoundNotPoisoned 是 ③ 的独立绿证：同一块跨轮
// 保持同一 signature，第一轮 panic，第二轮必须被真正重跑并折叠 —— 证明 panic
// 没有把它写成永久失败。
func TestF218PanickedBlockIsRetriedNextRoundNotPoisoned(t *testing.T) {
	ts, blocks, g, nodeByID, cvers, hot := f218Fixture(t, "retry", 2)
	f214CaptureLog(t)

	victim := blocks[0]
	prov := &f218Provider{panicMarker: f218Members(victim)}
	c := NewCompactor(prov, "test-model")
	c.blockConc = 2
	c.blockTimeout = 30 * time.Second

	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()
	run := func() {
		c.foldBlocksParallel(ctx, ts, g, blocks, nodeByID, cvers, func(b block) int { return 1 }, hot)
	}

	run()
	if got := atomic.LoadInt32(&prov.panicsFired); got != 1 {
		t.Fatalf("第一轮应恰好触发 1 次注入 panic，got %d", got)
	}
	covered, err := ts.CoveredMembers()
	if err != nil {
		t.Fatal(err)
	}
	for _, m := range victim.Members {
		if _, ok := covered[m]; ok {
			t.Fatalf("第一轮：panic 块的成员 %d 不该被折叠", m)
		}
	}

	// 第二轮：panic 源消失（provider 仍会 panic，但该块未被 poison 就会被重试；
	// 这里直接换掉 provider 的 marker 来表达"缺陷已修"）。
	prov.panicMarker = "never-matches-this-block"
	before := atomic.LoadInt32(&prov.calls)
	run()
	if after := atomic.LoadInt32(&prov.calls); after <= before {
		t.Fatalf("第二轮对该块 0 次 LLM 调用（%d → %d）：panic 被误记成永久失败，块被永久封存", before, after)
	}
	covered, err = ts.CoveredMembers()
	if err != nil {
		t.Fatal(err)
	}
	for _, m := range victim.Members {
		if _, ok := covered[m]; !ok {
			t.Fatalf("第二轮：panic 块的成员 %d 仍未折叠 —— panic 不该阻止重试", m)
		}
	}
}

// TestF218OuterBackgroundCompactionPanicIsContained 覆盖外层 goroutine（原 400 行）。
//
// 该 goroutine 是 compaction 的后台入口：OnPlannerRound 启动它后立刻返回，所以
// minor/major 全过程中的 panic 没有任何上层栈帧可接住。这里走**真实生产入口**
// （OnPlannerRound），用 blockConc=1 把 provider 的 panic 抬到那条 goroutine 上。
//
// 绿：panic 被兜住 → 进程存活，且 finish() 仍然执行（running 标记被清掉，
// lastRun 被盖章）→ 下一次 tryStart 仍然可以启动，该探索不会被永久卡死。
// 红（变异）：移除该 recover → 测试进程死亡。
func TestF218OuterBackgroundCompactionPanicIsContained(t *testing.T) {
	logs := f214CaptureLog(t)

	// 先建任务并让节点变"冷"，使 maintain 之后确实有可压缩块。
	ts, _ := f212NewTask(t, "f218-outer")
	_, _, _, _, _ = f212ColdBlocks(t, ts, 2)

	prov := &f218Provider{panicMarker: "#"}
	c := NewCompactor(prov, "test-model")
	c.n, c.m = 1, 1 // 立刻越过阈值，保证后台 compaction 一定启动
	c.cooldown = 0  // 冷却不作为屏障
	c.maxDur = 30 * time.Second
	c.blockTimeout = 30 * time.Second
	c.blockConc = 1 // 串行：panic 落在后台 goroutine 上
	c.params.R = 0  // 首轮 stamp 后即可选（R=6 需要 6 轮才够）

	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()
	c.OnPlannerRound(ctx, ts)

	// 后台 goroutine 结束后 running 必须被 finish() 清掉；panic 若逃逸则进程已死。
	deadline := time.Now().Add(30 * time.Second)
	for {
		c.mu.Lock()
		running := c.running[ts.ID()]
		c.mu.Unlock()
		if !running {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("后台 compaction 未结束（running 仍为 true）")
		}
		time.Sleep(20 * time.Millisecond)
	}

	// finish() 必须真的执行过：lastRun 被盖章。
	c.mu.Lock()
	_, stamped := c.lastRun[ts.ID()]
	c.mu.Unlock()
	if !stamped {
		t.Fatal("panic 之后 finish() 没有执行：running/lastRun 未更新，tryStart 的记账被跳过")
	}
	// 必须留下可 grep 的 panic 记录 + stack。
	got := logs()
	if !strings.Contains(got, "PANIC in background compaction") {
		t.Fatalf("外层 goroutine 的 panic 必须被记录，实际日志：\n%s", got)
	}
	if !strings.Contains(got, "f218: injected provider panic") || !strings.Contains(got, "compaction.go") {
		t.Fatalf("外层 panic 记录必须含 panic 值与 stack trace，实际日志：\n%s", got)
	}
}
