package db

import (
	"encoding/json"
	"fmt"
	"testing"
)

// F288/R353 · 缺陷 1：语义死循环重派（exhausted 掉出去重窗口 ⇒ 同一方向另开新意图）。
//
// R353 的实证是同一 goal 上的同一 NDK/AOSP 面连跑 6 代：
//   26689(blocked)→26807(blocked)→26861(exhausted)→26943(exhausted)→27005(blocked)→27164(exhausted)
// 机制不是"文本重复"（task14 的 326 条 summary 100% 唯一），而是：去重集只含
// open+running+最新 12 条 done/exhausted，而 ReopenIntent 本来就接受 exhausted，
// planner 却总是新建。本文件锁两端：找得到旧行（ReusableSettledIntent）+ 复用有上限
// （ReopenIntentWithNote 的 resume_count 预算），否则"复用"只会把循环换个形状继续。

func f288IntentWithAnchors(t *testing.T, es *ExplorationStore, summary, state string, assetIDs []int64) int64 {
	t.Helper()
	id, err := es.AddNode(KindIntent, map[string]any{"summary": summary}, 5, state, "planner", assetIDs)
	if err != nil {
		t.Fatal(err)
	}
	return id
}

// f288Asset 建一个真实资产（anchors 有 FK 到 assets，不能随手编 id）。
func f288Asset(t *testing.T, d *DB, tag string) int64 {
	t.Helper()
	id, err := d.Assets().UpsertRootDomain(UpsertRootDomainReq{
		Domain: fmt.Sprintf("f288-%s.example.test", tag),
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _, _ = d.Assets().DeleteByIDs([]int64{id}) })
	return id
}

// TestF288ReusableFindsSettledIntentByAsset is the RED/GREEN core of defect 1's
// dedup half: a direction that already went exhausted on an asset must be findable
// by that asset alone.
//
// RED: nothing in the codebase could answer "has this asset already been tried and
// died?" — the planner only had the 12-row recent_done window, so once the row
// scrolled out it was invisible and a fresh identical intent was inserted.
// GREEN: the settled row is returned, so the caller can reopen it.
//
// Deliberately uses a DIFFERENT summary than any dedup-by-text scheme could match:
// the production evidence (326/326 unique summaries) says wording is not the signal.
func TestF288ReusableFindsSettledIntentByAsset(t *testing.T) {
	d, es := f288Store(t)
	assetID := f288Asset(t, d, "asset-match")
	prior := f288IntentWithAnchors(t, es, "枚举 NDK/AOSP ready 队列并找可注入面", "exhausted", []int64{assetID})

	// 同一资产、措辞完全不同的新方向 —— 必须命中旧行。
	got, err := es.ReusableSettledIntent([]int64{assetID}, "从 build.prop 侧再试一条完全不同的描述")
	if err != nil {
		t.Fatalf("ReusableSettledIntent: %v", err)
	}
	if got == nil {
		t.Fatal("同一资产上已 exhausted 的意图没被找到 —— planner 会再开一条新的（R353 的死循环）")
	}
	if got.ID != prior {
		t.Fatalf("命中了 #%d，应命中 #%d（同一资产上的那次尝试）", got.ID, prior)
	}
}

// TestF288ReusableIgnoresDoneAndOtherAssets 守住两个方向：
// ① done 表示该方向已被覆盖，同一资产上的后续意图有权是新的 —— 不能被折进旧行；
// ② 别的资产上的 settled 行与本次请求无关 —— 命中它会把新目标误并入旧意图。
func TestF288ReusableIgnoresDoneAndOtherAssets(t *testing.T) {
	d, es := f288Store(t)
	wanted := f288Asset(t, d, "wanted")
	other := f288Asset(t, d, "other")

	// 同一资产上有 done（已覆盖）和另一资产上有 exhausted（无关）。
	f288IntentWithAnchors(t, es, "已完成的方向", "done", []int64{wanted})
	f288IntentWithAnchors(t, es, "别的资产上死掉的方向", "exhausted", []int64{other})

	got, err := es.ReusableSettledIntent([]int64{wanted}, "同一资产上的新方向")
	if err != nil {
		t.Fatalf("ReusableSettledIntent: %v", err)
	}
	if got != nil {
		t.Fatalf("命中 #%d（state=%s）：done 不该被复用，跨资产不该被复用", got.ID, got.State)
	}
}

// TestF288ReusableExcludesStopped 锁住"stopped 不重开"。
//
// stopped 的语义是「这件事不必再做了」，不是「这条方向失败了」：engine 在任务已判
// done 时取消在跑的 run 并标 stopped（server/engine.go 的 isTerminalStatus 分支），
// 用户手动停掉的 worker 也落到这里。把它纳入复用 ⇒ 任务结束之后可能又拉起一个
// worker，属于意外行为。
//
// 这也与既有约定一致：CountFinishedIntents / recent_done_intents 早就明确
// "Excludes 'stopped' (killed/deleted)"，复用判据不该是唯一的例外。
func TestF288ReusableExcludesStopped(t *testing.T) {
	d, es := f288Store(t)
	assetID := f288Asset(t, d, "stopped")
	prior := f288IntentWithAnchors(t, es, "被 planner/任务结束停掉的方向", "stopped", []int64{assetID})

	got, err := es.ReusableSettledIntent([]int64{assetID}, "")
	if err != nil {
		t.Fatalf("ReusableSettledIntent: %v", err)
	}
	if got != nil {
		t.Fatalf("stopped 的 #%d 被当成可复用 —— 任务已结束后会被重新拉起（want 不复用）", prior)
	}
	// 无资产路径同样不得命中 stopped。
	got, err = es.ReusableSettledIntent(nil, "被 planner/任务结束停掉的方向")
	if err != nil {
		t.Fatalf("ReusableSettledIntent(no-asset): %v", err)
	}
	if got != nil {
		t.Fatalf("无资产路径也命中了 stopped 的 #%d（want 不复用）", prior)
	}
}

// TestF288ReusableSummaryFallbackForAssetlessRecon 覆盖纯侦察方向（没有资产可锚）：
// 这类方向只能靠措辞判断，且必须容忍"换标点/换词序"这种改写。
// 同时守住精度：风马牛不相及的方向不得被判为同一个。
func TestF288ReusableSummaryFallbackForAssetlessRecon(t *testing.T) {
	_, es := f288Store(t)
	base := "全量搜索 AOSP 源码里的默认凭据与硬编码密钥"
	prior := f288IntentWithAnchors(t, es, base, "exhausted", nil)

	// 改写（标点/顺序/填充词不同，实质相同）→ 必须命中。
	for _, variant := range []string{
		"继续:全量搜索 AOSP 源码里的默认凭据与硬编码密钥",
		"全量搜索 AOSP 源码里的硬编码密钥与默认凭据",
	} {
		got, err := es.ReusableSettledIntent(nil, variant)
		if err != nil {
			t.Fatalf("ReusableSettledIntent(%q): %v", variant, err)
		}
		if got == nil || got.ID != prior {
			t.Fatalf("改写 %q 未命中 #%d（got=%+v）", variant, prior, got)
		}
	}
	// 不同方向 → 不得命中，否则会把真新方向折进旧行、丢掉覆盖。
	for _, unrelated := range []string{
		"对 CDN 边缘节点做 Host 头注入",
		"审计 JWT 签发服务的时间戳校验",
	} {
		got, err := es.ReusableSettledIntent(nil, unrelated)
		if err != nil {
			t.Fatalf("ReusableSettledIntent(%q): %v", unrelated, err)
		}
		if got != nil {
			t.Fatalf("无关方向 %q 命中了 #%d（相似度阈值失效）", unrelated, got.ID)
		}
	}
}

// TestF288ReopenBudgetTerminatesTheLoop 是缺陷 1 的终止性证明。
//
// 只做"复用旧行"是不够的：如果同一行可以被无限重开，死循环只是换了形状
// （一次插入 6 行 → 一行被重开 6 次），语义上仍然是"同一步永远在重试"。
// resume_count 到达上限后必须拒绝重开，逼 planner 换打法或上报。
func TestF288ReopenBudgetTerminatesTheLoop(t *testing.T) {
	_, es := f288Store(t)
	id := f288IntentWithAnchors(t, es, "会被反复重开的方向", "exhausted", nil)

	for i := 1; i <= MaxIntentResumes; i++ {
		if err := es.SetIntentState(id, "exhausted"); err != nil {
			t.Fatalf("re-arm attempt %d: %v", i, err)
		}
		ok, err := es.ReopenIntentWithNote(id, fmt.Sprintf("第 %d 次续派", i))
		if err != nil {
			t.Fatalf("reopen %d: %v", i, err)
		}
		if !ok {
			t.Fatalf("第 %d 次重开应在预算内（上限 %d）", i, MaxIntentResumes)
		}
		n, err := es.GetNode(id)
		if err != nil || n == nil {
			t.Fatalf("read back %d: n=%+v err=%v", i, n, err)
		}
		if n.State != "open" {
			t.Fatalf("第 %d 次重开后 state=%q, want open", i, n.State)
		}
	}

	// 预算用尽：再重开必须被拒，且行保持不变（不能半改）。
	if err := es.SetIntentState(id, "exhausted"); err != nil {
		t.Fatal(err)
	}
	ok, err := es.ReopenIntentWithNote(id, "第 N 次")
	if err != nil {
		t.Fatalf("超预算重开不该报 DB 错误: %v", err)
	}
	if ok {
		t.Fatalf("resume_count 已到下上限 %d 仍被重开 —— 死循环没有终止条件", MaxIntentResumes)
	}
	if n, _ := es.GetNode(id); n == nil || n.State != "exhausted" {
		t.Fatalf("被拒的重开改动了行：%+v", n)
	}
}

// TestF288ReopenNoteReachesTheWorker：续派必须把上次的教训带过去，否则 worker 又从零
// 重derive 一遍（这正是"重派"和"续派"的实质差别）。note 落在 payload 里，而
// renderIntentTask 会把 payload 原样打印给 worker。
func TestF288ReopenNoteReachesTheWorker(t *testing.T) {
	_, es := f288Store(t)
	id := f288IntentWithAnchors(t, es, "带教训续派的方向", "exhausted", nil)

	if ok, err := es.ReopenIntentWithNote(id, "上次卡在 ready 队列为空，先确认盘上是否有成件"); err != nil || !ok {
		t.Fatalf("reopen: ok=%v err=%v", ok, err)
	}
	n, err := es.GetNode(id)
	if err != nil || n == nil {
		t.Fatalf("read back: n=%+v err=%v", n, err)
	}
	var p map[string]any
	if err := json.Unmarshal(n.Payload, &p); err != nil {
		t.Fatalf("payload: %v", err)
	}
	note, _ := p["resume_note"].(string)
	if note == "" {
		t.Fatal("resume_note 没写进 payload —— worker 拿不到上次的教训，等于重派")
	}
	if resumed, _ := p["resume_count"].(float64); int(resumed) != 1 {
		t.Fatalf("resume_count=%v, want 1", p["resume_count"])
	}
	// 原有 summary 不能被续派写坏（它是去重与展示的主键）。
	if s, _ := p["summary"].(string); s != "带教训续派的方向" {
		t.Fatalf("summary 被改成了 %q", s)
	}
}
