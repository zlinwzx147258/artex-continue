package agent

import (
	"context"
	"errors"
	"iter"
	"sync"
	"testing"
	"time"

	"github.com/Autumn-27/artex/db"
	"github.com/Autumn-27/norma/llm"
)

// =============================================================================
// F207 · P0-1 红/绿:compaction 预算硬编码
//
// 生产实证（R174/R203）：
//   agent/compaction.go:94   maxDur: 5 * time.Minute   ← 字面量，全仓无配置入口
//   agent/compaction.go:124  context.WithTimeout(context.WithoutCancel(ctx), c.maxDur)
//                             ↑ WithoutCancel 剥离上游取消 ⇒ 这 5 分钟是唯一 deadline
//
// 某上游聚合网关 profile retry_stream_attempts=20 / interval=750ms，而该上游
// 单次 p50=31.6s、p90=66.6s ⇒ 单块最坏 20×31.6s≈10.5min ≫ 5min 预算。
// 后果：b15 的 9/9 次 major 全部 "ctx done after N blocks — rest deferred"；
// b16 跑 24 分钟只完成 2 次，其中一次仍 deadline exceeded。
//
// 本组断言「修复语义」，默认行为必须保持不变（仍是 5 分钟）。
// =============================================================================

const f207MaxDurEnv = "ARTEX_COMPACTION_MAX_DUR"

// ① 未设环境变量时，预算必须仍是 5 分钟（不改变现有部署行为）。
func TestF207MaxDurDefaultUnchanged(t *testing.T) {
	t.Setenv(f207MaxDurEnv, "")
	c := NewCompactor(&countingProvider{}, "test-model")
	if c.maxDur != 5*time.Minute {
		t.Fatalf("未设 %s 时 maxDur=%v, want 5m（默认行为必须逐字节不变）", f207MaxDurEnv, c.maxDur)
	}
}

// ② 环境变量被尊重；非法/非正值退回默认值 + 警告，绝不 panic。
func TestF207MaxDurFromEnv(t *testing.T) {
	for _, tc := range []struct {
		raw  string
		want time.Duration
	}{
		{"1m", time.Minute},
		{"15m", 15 * time.Minute},
		{"90s", 90 * time.Second},
		{"1m30s", 90 * time.Second},
		{" 2m ", 2 * time.Minute},           // 前后空白应被裁掉
		{"", 5 * time.Minute},               // 未设 → 默认
		{"not-a-duration", 5 * time.Minute}, // 非法 → 默认 + 警告
		{"0s", 5 * time.Minute},             // 0 会让压缩立即自杀 → 默认 + 警告
		{"-3m", 5 * time.Minute},            // 负数 → 默认 + 警告
	} {
		t.Setenv(f207MaxDurEnv, tc.raw)
		c := NewCompactor(&countingProvider{}, "test-model")
		if c.maxDur != tc.want {
			t.Errorf("%s=%q → maxDur=%v, want %v", f207MaxDurEnv, tc.raw, c.maxDur, tc.want)
		}
	}
}

// -----------------------------------------------------------------------------
// 行为场景（需要测试库）：预算是否**真的**作用到压缩的 ctx 上。
// -----------------------------------------------------------------------------

// f207BlockingProvider 在 Complete 里阻塞到 ctx 结束，用来测「预算到点是否打断」。
type f207BlockingProvider struct {
	mu    sync.Mutex
	calls int
	hold  time.Duration // >0: 睡 hold 后成功返回（测「大预算不打断」）
	body  string
}

func (p *f207BlockingProvider) n() int {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.calls
}

func (p *f207BlockingProvider) Complete(ctx context.Context, _ llm.CompletionRequest) (llm.Message, string, llm.Usage, error) {
	p.mu.Lock()
	p.calls++
	p.mu.Unlock()
	if p.body != "" {
		select {
		case <-ctx.Done():
			return llm.Message{}, "", llm.Usage{}, ctx.Err()
		case <-time.After(p.hold):
		}
		return llm.Message{Role: llm.RoleAssistant, Content: []llm.ContentBlock{llm.TextBlock(p.body)}}, "end_turn", llm.Usage{}, nil
	}
	<-ctx.Done()
	return llm.Message{}, "", llm.Usage{}, errors.Join(ctx.Err(), errors.New("gateway call aborted"))
}

func (p *f207BlockingProvider) Stream(context.Context, llm.CompletionRequest) iter.Seq2[llm.StreamEvent, error] {
	return func(yield func(llm.StreamEvent, error) bool) {
		yield(llm.StreamEvent{}, errors.New("compaction uses Complete, not Stream"))
	}
}

// f207ColdFixture 造一个「已真正变冷」的 intent+2 facts（K=2 可折叠），并把 round
// 推过 R 轮，使 minor 确实有可压缩的 block。
func f207ColdFixture(t *testing.T, prov llm.Provider) (*Compactor, *db.ExplorationStore) {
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
	task, err := d.CreateTaskWithOptions("f207 maxdur", "f207", db.TaskCreateOptions{})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = d.DeleteTask(task.ID) })
	ts := d.Exploration(task.ExplorationID)
	mkColdPair(t, ts, "F207")

	c := NewCompactor(prov, "test-model")
	c.n, c.m = 1, 1<<30                  // 允许 minor，永不进 major
	for i := 0; i <= c.params.R+1; i++ { // maintain 打冷时间戳，R 轮后才「够冷」
		if _, _, _, err := c.maintain(ts); err != nil {
			t.Fatal(err)
		}
	}
	return c, ts
}

// ③ 预算 = 1m 时，压缩确实被这 1 分钟打断（不是永不返回、也不是立刻返回）。
// 为了不真跑 1 分钟，这里用 300ms 的等效小预算；断言的是「deadline 由配置决定」。
func TestF207CompactionInterruptedAtSmallBudget(t *testing.T) {
	t.Setenv(f207MaxDurEnv, "300ms")
	prov := &f207BlockingProvider{}
	c, ts := f207ColdFixture(t, prov)
	if c.maxDur != 300*time.Millisecond {
		t.Fatalf("maxDur=%v, want 300ms（环境变量未生效）", c.maxDur)
	}
	bg, cancel := c.bgContext(context.Background())
	defer cancel()

	start := time.Now()
	c.minor(bg, ts)
	elapsed := time.Since(start)

	if elapsed < 250*time.Millisecond {
		t.Fatalf("压缩 %v 就返回——早于预算，deadline 没按配置生效", elapsed)
	}
	if elapsed > 5*time.Second {
		t.Fatalf("压缩跑了 %v——小预算没有打断慢 provider", elapsed)
	}
	if prov.n() == 0 {
		t.Fatal("预算内应至少发起过一次压缩调用（否则测的不是打断）")
	}
	ad, err := ts.ActiveDigests()
	if err != nil {
		t.Fatal(err)
	}
	if len(ad) != 0 {
		t.Fatalf("被打断的压缩不得写出 digest，got %d", len(ad))
	}
}

// ④ 预算 = 15m 时不打断：工作能在预算内完成时必须完成。
func TestF207LargeBudgetDoesNotInterrupt(t *testing.T) {
	t.Setenv(f207MaxDurEnv, "15m")
	prov := &f207BlockingProvider{hold: 400 * time.Millisecond, body: "f207 digest body"}
	c, ts := f207ColdFixture(t, prov)
	if c.maxDur != 15*time.Minute {
		t.Fatalf("maxDur=%v, want 15m", c.maxDur)
	}
	bg, cancel := c.bgContext(context.Background())
	defer cancel()
	if dl, ok := bg.Deadline(); !ok || time.Until(dl) < 14*time.Minute {
		t.Fatalf("15m 预算的 deadline 不对（ok=%v）", ok)
	}
	c.minor(bg, ts)
	ad, err := ts.ActiveDigests()
	if err != nil {
		t.Fatal(err)
	}
	if len(ad) == 0 {
		t.Fatal("预算充足时压缩必须完成（digest 未写出）")
	}
}
