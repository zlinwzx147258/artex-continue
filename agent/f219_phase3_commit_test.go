package agent

import (
	"context"
	"iter"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/Autumn-27/artex/db"
	"github.com/Autumn-27/norma/llm"
)

// F219 · Phase 3 不得丢弃已完成的 bodies。
//
// R206 实测（在最终版 eea1f852 上复现两次）：仅 1 块慢、轮预算 300ms，
//   串行 commit 6 个成员 / 并行 commit 0 个。
//
// 根因不在 LLM 阶段，而在 Phase 3 的首行 `if ctx.Err() != nil { return stopped }`：
// 轮预算在【慢块】耗尽的那一刻，正是【快块】的 body 已经生成、已经计费、
// 正躺在 bodies[] 里等着落库的那一刻。Phase 3 第一次迭代就读 ctx.Err() 直接返回，
// 于是所有已完成 body 一起作废 —— 正是 R191 要消除的失效模式。
//
// 本文件断言的是【结果】而非实现：预算内完成的块必须被 commit。
// 判据用【串行路径作 oracle】：串行分支（`for { if ctx.Err() != nil { return };
// foldBlock }`）本来就能保住预算内已完成的块，并行路径不允许比它更差。
// 因此慢块放在【最后】，复现 R206 的形状：串行先落库前面的快块，再被慢块吃光预算。

// f219Provider 按 prompt 内容给每次调用设定延迟 / 自定义 body。
type f219Provider struct {
	mu       sync.Mutex
	calls    int
	delayFor func(prompt string) time.Duration
	bodyFor  func(prompt string) string
}

func (p *f219Provider) Stream(context.Context, llm.CompletionRequest) iter.Seq2[llm.StreamEvent, error] {
	return func(yield func(llm.StreamEvent, error) bool) {
		yield(llm.StreamEvent{Type: llm.SETextDelta, Text: "digest body"}, nil)
	}
}

func (p *f219Provider) Complete(ctx context.Context, req llm.CompletionRequest) (llm.Message, string, llm.Usage, error) {
	p.mu.Lock()
	p.calls++
	p.mu.Unlock()

	var sb strings.Builder
	for _, m := range req.Messages {
		for _, part := range m.Content {
			sb.WriteString(part.Text)
		}
	}
	prompt := sb.String()

	body := "digest body"
	if p.bodyFor != nil {
		if b := p.bodyFor(prompt); b != "" {
			body = b
		}
	}
	var d time.Duration
	if p.delayFor != nil {
		d = p.delayFor(prompt)
	}
	if d > 0 {
		select {
		case <-time.After(d):
		case <-ctx.Done():
			return llm.Message{}, "", llm.Usage{}, ctx.Err()
		}
	}
	return llm.Message{Content: []llm.ContentBlock{{Type: llm.BlockText, Text: body}}}, "end_turn", llm.Usage{}, nil
}

// f219PromptNames 报告 prompt 里是否点名了某个成员 id（buildCompressionInput 用 "#id"）。
func f219PromptNames(prompt string, id int64) bool {
	return strings.Contains(prompt, "#"+strconv.FormatInt(id, 10))
}

type f219Fixture struct {
	ts       *db.ExplorationStore
	blocks   []block
	g        *coldGraph
	nodeByID map[int64]*db.Node
	cvers    map[int64]int
	hot      map[int64]bool
}

// f219NewFixture 造 n 个互不相连的冷块（每个是 intent→2 facts，K=2 可折叠）。
func f219NewFixture(t *testing.T, tag string, n int) *f219Fixture {
	t.Helper()
	dsn, _, err := db.DSN()
	if err != nil {
		f178DBUnavailable(t, err)
	}
	d, err := db.Open(dsn)
	if err != nil {
		f178DBUnavailable(t, err)
	}
	t.Cleanup(func() { _ = d.Close() })
	task, err := d.CreateTaskWithOptions("f219 "+tag, "f219 "+tag, db.TaskCreateOptions{})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = d.DeleteTask(task.ID) })
	ts := d.Exploration(task.ExplorationID)

	var blocks []block
	for i := 0; i < n; i++ {
		intent, facts := mkColdPair(t, ts, string(rune('A'+i)))
		blocks = append(blocks, block{Members: []int64{facts[0], facts[1]}, Anchors: []int64{intent}})
	}
	g, nodeByID, err := loadColdGraph(ts)
	if err != nil {
		t.Fatal(err)
	}
	cvers, err := ts.ContentVersions()
	if err != nil {
		t.Fatal(err)
	}
	hot := g.hotSet()
	for _, b := range blocks {
		for _, m := range b.Members {
			if hot[m] {
				t.Fatalf("precondition: member %d must be cold", m)
			}
		}
	}
	return &f219Fixture{ts: ts, blocks: blocks, g: g, nodeByID: nodeByID, cvers: cvers, hot: hot}
}

// f219SlowLastProvider 让「最后一个块」慢到超出轮预算，其余块立即完成。
func f219SlowLastProvider(f *f219Fixture) *f219Provider {
	last := f.blocks[len(f.blocks)-1].Members[0]
	return &f219Provider{delayFor: func(p string) time.Duration {
		if f219PromptNames(p, last) {
			return 3 * time.Second
		}
		return 0
	}}
}

// f219SerialOracle 是【生产串行分支】本身（minor/major 的 blockConc==1 循环）：
// 逐个 foldBlock，预算到期时 return。它是既有行为，本次修改不得改变它。
func f219SerialOracle(ctx context.Context, c *Compactor, f *f219Fixture) {
	for _, b := range f.blocks {
		if ctx.Err() != nil {
			return
		}
		if c.foldBlock(ctx, f.ts, f.g, b, f.nodeByID, f.cvers, 1, f.hot) {
			return
		}
	}
}

// f219Covered 返回被 covers 的成员数与其所属的「整块已提交」块数。
func f219Covered(t *testing.T, f *f219Fixture) (members int, wholeBlocks int) {
	t.Helper()
	cv, err := f.ts.CoveredMembers()
	if err != nil {
		t.Fatal(err)
	}
	for _, b := range f.blocks {
		ok := 0
		for _, m := range b.Members {
			if _, got := cv[m]; got {
				ok++
			}
		}
		if ok == len(b.Members) {
			wholeBlocks++
		}
	}
	return len(cv), wholeBlocks
}

// --- 场景① ★ R206 实测复现：1 块慢、300ms 轮预算、串行 oracle vs 并行 ---
func TestF219ParallelPhase3DoesNotDropCompletedBodies(t *testing.T) {
	const nBlocks = 3 // 3 块 × 2 成员 = 6 成员，对应 R206 的 "6 个成员"
	const roundBudget = 300 * time.Millisecond
	const wantFastBlocks = nBlocks - 1 // 慢块之外、预算内必定完成的块

	// --- oracle：生产串行分支 ---
	fS := f219NewFixture(t, "f219-serial", nBlocks)
	cS := NewCompactor(f219SlowLastProvider(fS), "test-model")
	cS.blockConc = 1
	cS.blockTimeout = 0 // 关掉 per-block cap，让慢块真正吃掉整个轮预算（R206 场景）
	ctxS, cancelS := context.WithTimeout(context.Background(), roundBudget)
	defer cancelS()
	f219SerialOracle(ctxS, cS, fS)
	serialMembers, serialWhole := f219Covered(t, fS)

	// --- 被测：并行分阶段路径 ---
	fP := f219NewFixture(t, "f219-parallel", nBlocks)
	cP := NewCompactor(f219SlowLastProvider(fP), "test-model")
	cP.blockConc = 3
	cP.blockTimeout = 0
	cP.commitBudget = 5 * time.Second // 独立 commit 预算【不得】成为瓶颈
	ctxP, cancelP := context.WithTimeout(context.Background(), roundBudget)
	defer cancelP()
	cP.foldBlocksParallel(ctxP, fP.ts, fP.g, fP.blocks, fP.nodeByID, fP.cvers,
		func(b block) int { return 1 }, fP.hot)
	parMembers, parWhole := f219Covered(t, fP)

	t.Logf("R206 场景: serial covered=%d (whole blocks=%d) / parallel covered=%d (whole blocks=%d)",
		serialMembers, serialWhole, parMembers, parWhole)

	// 前提校验：oracle 必须真的保住了预算内完成的块，否则本测试证明不了任何事。
	if serialWhole < wantFastBlocks {
		t.Fatalf("前提失败: 串行 oracle 只 commit 了 %d/%d 个快块（covered=%d）—— 慢块没有按预期吃掉预算，测试无意义",
			serialWhole, wantFastBlocks, serialMembers)
	}

	// ★ GREEN：并行路径必须 commit 掉那些在预算内已完成的块（慢块除外）。
	if parWhole < wantFastBlocks {
		t.Fatalf("F219 未修复: 并行路径只 commit 了 %d/%d 个快块（串行 oracle 是 %d 个）——"+
			"1 个慢块仍然连坐了已完成、已计费的兄弟块，正是 R206 的现象",
			parWhole, wantFastBlocks, serialWhole)
	}
	// 并行不得比串行差（串行多出来的只可能是慢块自己，这里给足容差）。
	if parMembers < serialMembers-len(fP.blocks[nBlocks-1].Members) {
		t.Fatalf("F219 未修复: 并行 commit 成员数 %d < 串行 %d − 慢块成员数 %d",
			parMembers, serialMembers, len(fP.blocks[nBlocks-1].Members))
	}
}

// --- 场景② ⊖ 独立提交预算的单元语义 ---
//
// 输入 1ns 的 ctx 下有竞态（runtime timer 未必已触发），所以「预算耗尽 ⇒ 0 提交」
// 不能靠时间断言。这里直接钉 commitContext 的语义：预算真的生效、且上游的取消
// 不会被继承（继承就等于回到「轮预算决定提交预算」的旧缺陷）。
func TestF219CommitContextIsIndependentOfRoundCtx(t *testing.T) {
	c := NewCompactor(&f219Provider{}, "test-model")
	c.commitBudget = 2 * time.Second

	// 轮 ctx 已经死透 —— 提交 ctx 必须仍然活着，并且有自己的预算。
	dead, cancelDead := context.WithCancel(context.Background())
	cancelDead()
	dead = context.WithoutCancel(dead) // 保留一个「已被取消」的父语义用例见下
	ccb, ccancel := c.commitContext(dead)
	defer ccancel()
	if ccb.Err() != nil {
		t.Fatalf("commitContext 继承了死掉的轮 ctx（Err=%v）—— 这正是 F219 的缺陷语义", ccb.Err())
	}
	dl, ok := ccb.Deadline()
	if !ok {
		t.Fatal("commitContext 没有给出自己的 deadline —— 提交阶段将无界")
	}
	if d := time.Until(dl); d < time.Second || d > 3*time.Second {
		t.Fatalf("commit 预算 = %v, want ~2s", d)
	}

	// 上游取消也必须不被继承。
	live, cancelLive := context.WithCancel(context.Background())
	c2 := NewCompactor(&f219Provider{}, "test-model")
	c2.commitBudget = time.Second
	ccb2, ccancel2 := c2.commitContext(live)
	defer ccancel2()
	cancelLive()
	time.Sleep(10 * time.Millisecond)
	if ccb2.Err() != nil {
		t.Fatalf("commitContext 继承了上游取消（Err=%v）—— 提交阶段必须能扛过调用方取消", ccb2.Err())
	}

	// 0 ⇒ 无提交预算（明确的退出阀），不是「立即过期」。
	c3 := NewCompactor(&f219Provider{}, "test-model")
	c3.commitBudget = 0
	ccb3, ccancel3 := c3.commitContext(context.Background())
	defer ccancel3()
	if _, ok := ccb3.Deadline(); ok {
		t.Fatal("commitBudget=0 应当表示「无提交预算」，却给出了 deadline")
	}
}

// --- 场景③ ★ 保留真实失败：commit 失败必须仍然停止整轮 ---
//
// 旧代码里的 `stopped = true; break` 是【真实失败】，不是预算耗尽，必须保留。
// 用 AddDigest 的真实失败注入（不带 jsonbClean，\u0000 转义被 jsonb 以 22P05 拒绝）。
func TestF219CommitFailureStillStopsTheRound(t *testing.T) {
	const n = 3
	f := f219NewFixture(t, "f219-commitfail", n)

	bad := f.blocks[1].Members[0] // 第 2 块失败：前一块已提交，后一块必须不提交
	prov := &f219Provider{bodyFor: func(p string) string {
		if f219PromptNames(p, bad) {
			return "bad\x00body"
		}
		return "good body"
	}}
	c := NewCompactor(prov, "test-model")
	c.blockConc = 3
	c.blockTimeout = 5 * time.Second
	c.commitBudget = 5 * time.Second

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	stop := c.foldBlocksParallel(ctx, f.ts, f.g, f.blocks, f.nodeByID, f.cvers,
		func(b block) int { return 1 }, f.hot)

	if !stop {
		t.Fatal("commit 失败没有让 foldBlocksParallel 返回 true —— 真实失败必须仍然停止整轮（否则会继续向刚失败的库写）")
	}
	cv, err := f.ts.CoveredMembers()
	if err != nil {
		t.Fatal(err)
	}
	for _, m := range f.blocks[0].Members {
		if _, got := cv[m]; !got {
			t.Fatalf("失败块之前的块 %d 没有被提交 —— 已完成的成果仍然丢失", m)
		}
	}
	for _, m := range f.blocks[2].Members {
		if _, got := cv[m]; got {
			t.Fatalf("commit 失败后仍然提交了后续块成员 %d —— break 语义丢失", m)
		}
	}
}

// --- 场景④ ◎ R203 第二发现：预算耗尽后不得再跑一整轮 major ---
//
// 旧行为：minor 的块循环在 ctx 到期后停下，但紧随其后的
// `if len(ad) >= c.m { c.major(ctx, ts) }` 无条件执行 —— major 会重新 loadColdGraph
// + ColdStamps + ContentVersions + ActiveDigests + group，且它的 SupersedeDigests
// 发生在一个 ctx 检查【之前】，所以一个预算已死的 round 仍会真的改库。
//
// 断言：过期 ctx 下 minor() 之后，那个 stale digest 必须仍是 active。
// 前置条件（否则本测试是假绿，见 F219 报告「未验证/存疑」）：
// 必须先把冷块推到真正「够冷」（stamps 过 R 轮），minor 才会走进块循环之后的
// major 交接；否则 minor 在 len(blocks)==0 处就返回了，测不到不对称本身。
func TestF219MajorNotRunAfterBudgetExhausted(t *testing.T) {
	dsn, _, err := db.DSN()
	if err != nil {
		f178DBUnavailable(t, err)
	}
	d, err := db.Open(dsn)
	if err != nil {
		f178DBUnavailable(t, err)
	}
	t.Cleanup(func() { _ = d.Close() })
	task, err := d.CreateTaskWithOptions("f219 maxdur asym", "f219 asym", db.TaskCreateOptions{})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = d.DeleteTask(task.ID) })
	ts := d.Exploration(task.ExplorationID)

	mkColdPair(t, ts, "ASY")

	c := NewCompactor(&f219Provider{}, "test-model")
	c.blockConc = 3
	c.blockTimeout = 0
	c.commitBudget = 100 * time.Millisecond
	c.m = 1 // active digest 数 >= 1 ⇒ 旧代码会进 major
	// 先打冷：R 轮之后 cold stamps 才让该块 eligible。
	for i := 0; i <= c.params.R+1; i++ {
		if _, _, _, err := c.maintain(ts); err != nil {
			t.Fatal(err)
		}
	}

	// 一个签名不匹配任何现有 block 的 active digest ⇒ major 一定会把它判为 stale。
	payload := digestPayload("stale body", block{}, nil, 1, "stale-signature-not-in-graph")
	staleID, err := ts.AddDigest(payload, nil)
	if err != nil {
		t.Fatal(err)
	}

	// 先证明「预算充足时确实会进 major」——否则下面的绿断言无意义。
	// 用同一 ts 的活性对照会改库，所以这里只做一次 dry check：major 若跑过，
	// stale digest 必被 supersede。因此用【全新 exploration】跑正向对照。
	{
		task2, err := d.CreateTaskWithOptions("f219 asym control", "f219 asym control", db.TaskCreateOptions{})
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = d.DeleteTask(task2.ID) })
		ts2 := d.Exploration(task2.ExplorationID)
		mkColdPair(t, ts2, "ASY2")
		c2 := NewCompactor(&f219Provider{}, "test-model")
		c2.blockConc = 3
		c2.blockTimeout = 0
		c2.m = 1
		for i := 0; i <= c2.params.R+1; i++ {
			if _, _, _, err := c2.maintain(ts2); err != nil {
				t.Fatal(err)
			}
		}
		stale2ID, err := ts2.AddDigest(digestPayload("stale2", block{}, nil, 1, "stale-sig-2"), nil)
		if err != nil {
			t.Fatal(err)
		}
		// 预算充足的 ctx：必须真的进 major 并 supersede 掉这个 stale digest。
		live, cancelLive := context.WithTimeout(context.Background(), 30*time.Second)
		c2.minor(live, ts2)
		cancelLive()
		ad2, err := ts2.ActiveDigests()
		if err != nil {
			t.Fatal(err)
		}
		stillActive := false
		for _, dn := range ad2 {
			if dn.ID == stale2ID {
				stillActive = true
			}
		}
		if stillActive {
			t.Fatalf("前提失败: 预算充足时也没有进 major（stale digest %d 仍 active，active 共 %d 个）——本测试测不到不对称",
				stale2ID, len(ad2))
		}
	}

	// 被测：预算已死的 ctx。
	ctx, cancel := context.WithTimeout(context.Background(), time.Nanosecond)
	defer cancel()
	time.Sleep(5 * time.Millisecond) // 确保 ctx 真的过期

	c.minor(ctx, ts)

	ad, err := ts.ActiveDigests()
	if err != nil {
		t.Fatal(err)
	}
	// 修复后：major 不得运行 ⇒ stale digest 必须【仍然 active】。
	for _, dn := range ad {
		if dn.ID == staleID {
			return // 正确：stale digest 原封不动，说明 major 没跑
		}
	}
	t.Fatalf("预算耗尽后仍然进入了 major：stale digest %d 已被 supersede（active 共 %d 个）——"+
		"预算已死的 round 仍在做整轮回源重压（R203 语义不对称）", staleID, len(ad))
}
