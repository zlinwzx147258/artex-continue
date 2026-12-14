package agent

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/Autumn-27/artex/stall"
	"github.com/Autumn-27/norma/harness"
)

// =============================================================================
// F248② / R275 P0② · F240 的【可判定】观测
//
// R275 的核心批评（本次最重要的发现）：
//
//	| 批次            | 每轮 elapsed                | failed |
//	| b22（无 F240）  | 8 轮 5m0.2–5m0.6s           | 4×8    |
//	| b22（无 F240）  | 2m24s / 28s / 56ms / ...    | 0×6    |
//	| b23（有 F240）  | 18.5s / 49.2s / 2m20s/50ms  | 0×4    |
//
//	b23 没有任何一轮触及 5m 轮预算 ⇒ TOCTOU 窗口从未打开。
//	而 b22 在 F240 根本不存在时，只跑了 2m24s 就已经 failed=0。
//	⇒ failed=0 是「没跑满预算」的结果，不是「已修好」的证据。
//
// 所以这里的红/绿不是「failed 变成 0」（那个 b22 早就做到了），而是：
//  ① 跑满预算 + 0 fail  → exhausted_rounds=1, fails_in_exhausted=0（真修好）
//  ② 跑满预算 + 4 fail  → fails_in_exhausted=4（真回归）
//  ③ 没跑满 + 0 fail    → partial_rounds=1，且【不得】被当成证据
// =============================================================================

// f248NewF240Ledger 造一个独立台账，避免全局单例在并发测试间串味。
func f248NewF240Ledger(t *testing.T, thresh time.Duration) *f240Ledger {
	t.Helper()
	l := newF240Ledger()
	l.enabled = true
	l.thresh = thresh
	l.every = 0 // 每次都要汇总：Windows 计时器粒度 ~15ms，用 1ns 会随机吞掉汇总行
	return l
}

// ① 绿：跑满预算 + 0 fail ⇒ 唯一可判定「这一轮确实证明过 TOCTOU 不白烧」的形态。
func TestF248F240ExhaustedRoundZeroFailIsEvidence(t *testing.T) {
	l := f248NewF240Ledger(t, 290*time.Second)

	budget, failsEx, detail, _, warn := l.record(f240Round{
		expID: 14, mode: "major", folded: 20, failed: 0, elapsed: 5*time.Minute + 400*time.Millisecond,
		blockConc: 3, windowOpen: 1,
	})
	if budget != "exhausted" {
		t.Fatalf("5m0.4s 的轮次必须被判定为 exhausted（门槛 290s），实际 %q", budget)
	}
	if failsEx != 0 {
		t.Fatalf("跑满预算且无失败 ⇒ fails_in_exhausted 应为 0，实际 %d", failsEx)
	}
	if !strings.Contains(detail, "exhausted_rounds:1") {
		t.Errorf("fail_detail 必须报出 exhausted_rounds:1，实际 %s", detail)
	}
	if !strings.Contains(detail, "window_opens:1") {
		t.Errorf("fail_detail 必须报出窗口打开次数（这是 F240 最直接的信号），实际 %s", detail)
	}
	if warn != "" {
		t.Errorf("跑满预算 + 0 fail 不应告警（这正是修好的形态），实际 WARN=%s", warn)
	}
}

// ①b 端到端：真正的那行日志必须能被人用 grep 判读。
// 台账内部字段对了不够 —— 可判定性体现在【日志形如】R275 建议的那一行。
func TestF248F240LogLineIsDecidable(t *testing.T) {
	logs := f214CaptureLog(t)

	// 两个轮次：一个跑满预算且无失败（真修好），一个没跑满（不算证据）。
	exhausted := newRoundStats("major")
	exhausted.setBlocks(20)
	exhausted.setBlockConc(3)
	for i := 0; i < 20; i++ {
		exhausted.fold()
	}
	exhausted.openWindow()
	exhausted.start = time.Now().Add(-5*time.Minute - 400*time.Millisecond) // 5m0.4s
	exhausted.logRound(14)

	partial := newRoundStats("major")
	partial.setBlocks(20)
	partial.setBlockConc(3)
	for i := 0; i < 20; i++ {
		partial.fold()
	}
	partial.start = time.Now().Add(-50 * time.Millisecond) // b23 量到的 50ms
	partial.logRound(14)

	out := logs()
	lines := []string{}
	for _, l := range strings.Split(out, "\n") {
		if strings.Contains(l, "round done") {
			lines = append(lines, l)
		}
	}
	if len(lines) != 2 {
		t.Fatalf("应恰好 2 行 round done，实际 %d 行：\n%s", len(lines), out)
	}

	// 把两行原样打出来：这是运维在日志里 grep 到的形状，测试即文档。
	for _, l := range lines {
		t.Logf("[%s]", l)
	}

	// 绿①：跑满预算的轮 —— 唯一可判定形态。必须同时出现 budget、elapsed、
	// 以及 R275 点名的那个指标名。
	first := lines[0]
	for _, want := range []string{"budget=exhausted", "fails_in_exhausted_rounds=0", "fail_detail={", "exhausted_rounds:1", "window_opens:1"} {
		if !strings.Contains(first, want) {
			t.Errorf("跑满预算的轮缺 %q —— 这行不可判定：%s", want, first)
		}
	}
	// 绿②：b23 的 50ms 形态必须被标 partial，且不能带一个像样的 fails_in_exhausted 数值。
	second := lines[1]
	if !strings.Contains(second, "budget=partial") {
		t.Errorf("50ms 的轮必须标 budget=partial，实际：%s", second)
	}
	if strings.Contains(second, "fails_in_exhausted_rounds=0") {
		t.Errorf("partial 轮绝不能报 fails_in_exhausted_rounds=0 —— 那正是 R275 说的「把没跑满当已修好」：%s", second)
	}
	if !strings.Contains(second, "partial_rounds:1") {
		t.Errorf("partial 轮必须记进 partial 桶：%s", second)
	}
}

// ② 红：跑满预算 + 4 fail ⇒ 真回归，必须 WARN，并且数字必须落在 exhausted 桶里。
// 这也钉住 R268 量到的形态：failed 恒为 blockConc+1=4。
func TestF248F240ExhaustedRoundWithFailsIsRegression(t *testing.T) {
	l := f248NewF240Ledger(t, 290*time.Second)

	_, failsEx, detail, _, warn := l.record(f240Round{
		expID: 14, mode: "major", folded: 16, failed: 4, elapsed: 5 * time.Minute,
		blockConc: 3, windowOpen: 1,
	})
	if failsEx != 4 {
		t.Fatalf("跑满预算 + 4 fail ⇒ fails_in_exhausted 必须是 4，实际 %d", failsEx)
	}
	if !strings.Contains(detail, "fails_in_exhausted:4") {
		t.Errorf("fail_detail 必须把 4 记进 exhausted 桶，实际 %s", detail)
	}
	if warn == "" || !strings.Contains(warn, "回归") {
		t.Fatalf("跑满预算且 failed>0 必须告警为回归，实际 WARN=%q", warn)
	}
}

// ③ 最关键的一条：没跑满预算 + 0 fail 必须被标成 partial，且【永远】不能算证据。
// 这正是 b22 07:01 之后 / b23 全部轮次所处的形态 —— 旧观测把它们当成了「已修好」。
func TestF248F240PartialRoundZeroFailIsNotEvidence(t *testing.T) {
	l := f248NewF240Ledger(t, 290*time.Second)

	// b23 量到的四种真实 elapsed 全部走这条：50ms / 18.5s / 49.2s / 2m20s。
	for _, elapsed := range []time.Duration{50 * time.Millisecond, 18500 * time.Millisecond, 49200 * time.Millisecond, 140 * time.Second} {
		budget, failsEx, detail, _, warn := l.record(f240Round{
			expID: 14, mode: "major", folded: 20, failed: 0, elapsed: elapsed, blockConc: 3,
		})
		if budget != "partial" {
			t.Fatalf("elapsed=%v 必须被判为 partial（门槛 290s），实际 %q", elapsed, budget)
		}
		// -1 是刻意的哨兵：partial 轮的 failed 不能报成「0 个证明性失败」，
		// 那会与 ① 的 0 混淆。
		if failsEx != -1 {
			t.Fatalf("partial 轮不得给出 fails_in_exhausted 的数值（必须为哨兵 -1），实际 %d", failsEx)
		}
		if !strings.Contains(detail, "exhausted_rounds:0") || !strings.Contains(detail, "partial_rounds:") {
			t.Errorf("partial 轮必须把轮次记进 partial 桶，实际 %s", detail)
		}
		if warn != "" {
			t.Errorf("partial 轮 + 0 fail 不是告警条件，实际 WARN=%q", warn)
		}
	}
}

// ④ 只有 partial 轮时，台账必须【主动声明】failed=0 不是证据。
// 这是 R275 那句「杜绝再把没跑满当已修好」的可执行形态，而不是一句注释。
func TestF248F240PartialOnlySaysZeroFailIsNotEvidence(t *testing.T) {
	l := f248NewF240Ledger(t, 290*time.Second)

	var summary string
	for i := 0; i < 8; i++ { // 8 轮 = b22 07:01 之后的真实轮数
		_, _, _, s, _ := l.record(f240Round{
			expID: 14, mode: "minor", folded: 2, failed: 0, elapsed: 56 * time.Millisecond, blockConc: 3,
		})
		if s != "" {
			summary = s
		}
	}
	if summary == "" {
		t.Fatal("汇总行没有打出来（cadence 已设为 1ns）")
	}
	if !strings.Contains(summary, "exhausted_rounds=0") {
		t.Fatalf("汇总必须报出 exhausted_rounds=0，实际 %s", summary)
	}
	if !strings.Contains(summary, "不是") {
		t.Fatalf("0 个跑满预算的轮次时，汇总必须明确声明 failed=0 不是证据（R275 的核心要求），实际 %s", summary)
	}
}

// ⑤ 有历史 partial 轮 + 之后出现一次跑满预算的轮 ⇒ 汇总必须【同时】保留两者，
// 不允许把两个桶相加成一个数（那正是旧观测的错）。
func TestF248F240BucketsAreNeverSummed(t *testing.T) {
	l := f248NewF240Ledger(t, 290*time.Second)

	for i := 0; i < 3; i++ { // 3 个 partial 轮，各 1 fail（budget 之外的失败）
		l.record(f240Round{expID: 1, mode: "minor", failed: 1, elapsed: 30 * time.Second, blockConc: 3})
	}
	_, _, detail, _, warn := l.record(f240Round{ // 1 个 exhausted 轮，0 fail
		expID: 1, mode: "major", folded: 20, failed: 0, elapsed: 5 * time.Minute, blockConc: 3,
	})

	if !strings.Contains(detail, "fails_in_exhausted:0") {
		t.Errorf("exhausted 桶必须保持 0，不能被 partial 桶的 3 污染：%s", detail)
	}
	if !strings.Contains(detail, "fails_in_partial:3") {
		t.Errorf("partial 桶必须保留自己的 3：%s", detail)
	}
	if warn != "" {
		t.Errorf("真实形状是「partial 轮有失败、跑满预算的轮没有失败」，此时不应报 F240 回归（否则就是旧观测的归因错误）：%q", warn)
	}
}

// ⑥ 端到端：真正的 foldBlocksParallel 在预算已死时【必须】把窗口计数出来。
// 这是「窗口打开过几次」的唯一确定性来源 —— 不是从 failed 反推。
func TestF248F240RealPathCountsWindowOpen(t *testing.T) {
	ts, _ := f212NewTask(t, "f248-window")
	blocks, g, nodeByID, cvers, hot := f212ColdBlocks(t, ts, 4)

	c := NewCompactor(&f212Provider{}, "test-model")

	stats := newRoundStats("major")
	stats.setBlocks(len(blocks))
	// 必须让 ctx 在【压缩进行中】死掉，而不是在进入并行阶段前就死：
	// 若 prepare 阶段就看到 ctx 已死，整轮直接 deferRest 返回，根本走不到 sem<-。
	// 这才是 F240 的真实形态 —— 预算在块还排着队时耗尽：
	//   · blockConc=2，前 2 块各占一个槽并在 LLM 里等 200ms；
	//   · 50ms 时预算被取消；
	//   · 前两块返回后，第 3、4 块拿到槽 → 复检命中 → 窗口计数。
	c.prov = &f212Provider{delayFor: func(string) time.Duration { return 200 * time.Millisecond }}
	c.blockConc = 2
	c.blockTimeout = 30 * time.Second

	ctx, cancel := context.WithCancel(context.Background())
	ctx = withRoundStats(ctx, stats)
	go func() {
		time.Sleep(50 * time.Millisecond)
		cancel()
	}()
	defer cancel()

	c.foldBlocksParallel(ctx, ts, g, blocks, nodeByID, cvers, func(b block) int { return 1 }, hot)

	stats.mu.Lock()
	opens := stats.windowOpens
	conc := stats.blockConc
	stats.mu.Unlock()
	if opens == 0 {
		t.Fatal("预算已死的轮次里，F240 的复检窗口一次都没被计数 —— 「窗口打开过几次」这个问题仍然无法回答")
	}
	if conc != 2 {
		t.Errorf("blockConc 未记录，读者无法判断竞态宽度：%d", conc)
	}
}

// ⑦ 串味防护：不同探索的台账必须互不影响（F245/R271 的同类错误）。
func TestF248F240LedgerIsPerExploration(t *testing.T) {
	l := f248NewF240Ledger(t, 290*time.Second)

	// exp7 一直在跑满预算且失败；exp14 全是 partial 且无失败。
	for i := 0; i < 2; i++ {
		l.record(f240Round{expID: 7, mode: "major", failed: 4, elapsed: 5 * time.Minute, blockConc: 3})
		l.record(f240Round{expID: 14, mode: "major", failed: 0, elapsed: 50 * time.Millisecond, blockConc: 3})
	}
	e7, _ := l.snapshot(7)
	e14, _ := l.snapshot(14)
	if e7.exhaustedRounds != 2 || e7.failsExhausted != 8 {
		t.Errorf("exp7 的证据被稀释了：%+v", e7)
	}
	if e14.exhaustedRounds != 0 || e14.partialRounds != 2 {
		t.Errorf("exp14 的 partial 轮次被算进了 exhausted 桶：%+v", e14)
	}
}

// ⑧ 纯观测自证：台账被禁用时 record 必须完全空转（不写日志、不改任何状态）。
func TestF248F240LedgerDisabledIsInert(t *testing.T) {
	l := f248NewF240Ledger(t, 290*time.Second)
	l.enabled = false
	budget, failsEx, detail, summary, warn := l.record(f240Round{expID: 1, failed: 4, elapsed: 5 * time.Minute})
	if budget != "" || failsEx != 0 || detail != "" || summary != "" || warn != "" {
		t.Fatalf("禁用后仍产出观测：%q %d %q %q %q", budget, failsEx, detail, summary, warn)
	}
	if _, ok := l.snapshot(1); ok {
		t.Error("禁用后不应记录任何台账条目")
	}
}

// =============================================================================
// F248② / R275 P0② · F239 的【可判定】观测
//
// findings=0 有三种可能，旧观测区分不了：
//   (a) 修好了但确实没漏洞
//   (b) 修了但模型没识别（没想到）
//   (c) 根本没跑（无 intent 完成）
//
// 关键区分是「没想到」vs「被拒」vs「落库」。
// =============================================================================

func f248NewF239Ledger(t *testing.T) *f239Ledger {
	t.Helper()
	l := newF239Ledger()
	l.enabled = true
	l.every = 0 // 每次都要汇总（见 f240 侧的同一说明）
	return l
}

// ⑨ (b) 没想到：收尾跑了，report_finding 一次都没被调用。
func TestF248F239SettlementNoFindingAttempt(t *testing.T) {
	l := f248NewF239Ledger(t)
	tally := &f239Tally{} // 只有 insert_assets / record_fact

	tally.observeToolUse("insert_assets")
	tally.observeToolResult("insert_assets", false, "ok")
	tally.observeToolUse("record_fact")
	tally.observeToolResult("record_fact", false, "ok")

	line, _, warn := l.observeRun(f239Run{expID: 1, intentID: 9, reason: harness.ReasonTimeout}, tally)
	if !strings.Contains(line, "settlement_no_finding_attempt") {
		t.Fatalf("收尾期零 report_finding 调用必须判为 settlement_no_finding_attempt，实际 %s", line)
	}
	if warn == "" || !strings.Contains(warn, "没想到") {
		t.Errorf("必须明确点名这是「没想到」（而不是被拒/预算不足），实际 %q", warn)
	}
}

// ⑩ 被拒：调用了但每次都报错 ⇒ 必须与「没想到」区分开。
func TestF248F239SettlementFindingRejected(t *testing.T) {
	l := f248NewF239Ledger(t)
	tally := &f239Tally{}
	tally.observeToolUse("report_finding")
	tally.observeToolResult("report_finding", true, "tool execution interrupted")

	line, _, warn := l.observeRun(f239Run{expID: 1, intentID: 9, reason: harness.ReasonTimeout}, tally)
	if !strings.Contains(line, "settlement_finding_rejected") {
		t.Fatalf("调用被拒必须判为 settlement_finding_rejected，实际 %s", line)
	}
	if warn == "" || !strings.Contains(warn, "被拒") {
		t.Errorf("必须明确点名这是「被拒」，实际 %q", warn)
	}
	// 与 ⑨ 反向：被拒这条告警必须能被执行者直接拿去区分原因。
	// 断言的是【可区分性】，不是措辞：被拒的 WARN 必须点名工具/参数（可行动的那一侧），
	// 而不能只是笼统复述「没有被拒」。
	if !strings.Contains(warn, "工具") {
		t.Errorf("被拒告警必须点名「工具/参数」这一侧，否则执行者无法与 prompt 问题区分：%q", warn)
	}
}

// ⑪ 落库：调用成功且返回带 finding recorded ⇒ finding_created。
func TestF248F239FindingCreated(t *testing.T) {
	l := f248NewF239Ledger(t)
	tally := &f239Tally{}
	tally.observeToolUse("report_finding")
	tally.observeToolResult("report_finding", false, "finding recorded: 42\n{\"finding_id\":7}")

	line, _, warn := l.observeRun(f239Run{expID: 1, intentID: 9, reason: harness.ReasonTimeout}, tally)
	if !strings.Contains(line, "finding_created") {
		t.Fatalf("成功上报必须判为 finding_created，实际 %s", line)
	}
	if warn != "" {
		t.Errorf("成功落库不应告警，实际 %q", warn)
	}
	w, _ := l.snapshot(1)
	if w.created != 1 || w.noAttempt != 0 || w.rejected != 0 {
		t.Errorf("落库必须只进 created 桶：%+v", w)
	}
}

// ⑫ 正常完成（未撞预算）的 run 不得混进收尾人口，否则 (b) 的分母失真。
func TestF248F239CompletedRunIsNotASettlement(t *testing.T) {
	l := f248NewF239Ledger(t)
	_, _, warn := l.observeRun(f239Run{expID: 1, intentID: 9, reason: harness.ReasonCompleted}, &f239Tally{})
	if warn != "" {
		t.Fatalf("正常完成不应产生收尾告警，实际 %q", warn)
	}
	w, _ := l.snapshot(1)
	if w.budgetHits != 0 {
		t.Errorf("未撞预算的 run 不得计入 settlement_total：%+v", w)
	}
	if w.runs != 1 {
		t.Errorf("但它必须计入 R266 的分母 intents_completed：%+v", w)
	}
}

// ⑬ 汇总必须能回答 R275 的四个问题，并且带 R266 基线对照。
func TestF248F239SummaryAnswersR275Questions(t *testing.T) {
	l := f248NewF239Ledger(t)

	// 10 次收尾，其中 8 次没想到、1 次被拒、1 次落库；另加 20 个正常完成。
	for i := 0; i < 8; i++ {
		l.observeRun(f239Run{expID: 3, intentID: int64(i), reason: harness.ReasonTimeout}, &f239Tally{})
	}
	l.observeRun(f239Run{expID: 3, reason: harness.ReasonTimeout},
		&f239Tally{findingCall: 2, findingErr: 2})
	l.observeRun(f239Run{expID: 3, reason: harness.ReasonMaxTurns},
		&f239Tally{findingCall: 1, created: 1})
	for i := 0; i < 20; i++ {
		l.observeRun(f239Run{expID: 3, reason: harness.ReasonCompleted}, &f239Tally{})
	}

	w, _ := l.snapshot(3)
	if w.budgetHits != 10 {
		t.Errorf("settlement_total 应为 10，实际 %d", w.budgetHits)
	}
	if w.noAttempt != 8 {
		t.Errorf("settlement_no_finding_attempt 应为 8，实际 %d", w.noAttempt)
	}
	if w.rejected != 1 {
		t.Errorf("settlement_finding_rejected 应为 1，实际 %d", w.rejected)
	}
	if w.created != 1 {
		t.Errorf("findings_created 应为 1，实际 %d", w.created)
	}
	if w.runs != 30 {
		t.Errorf("intents_completed 应为 30（10 收尾 + 20 完成），实际 %d", w.runs)
	}
	// 1/30*100 = 3.33 over the window's 30 runs. F250/R296: the old assertion compared
	// this to the hardcoded 4.17; the constant was falsified (task 14 measures 1.71),
	// so the summary now prints the MEASURED baseline beside this ratio instead.
	if got := w.FindingsPer100(); got < 3.33 || got > 3.34 {
		t.Errorf("findings_per_100_intents 应为 3.33，实际 %.4f", got)
	}
	if got := w.NoAttemptRatePct(); got < 79.9 || got > 80.1 {
		t.Errorf("no_attempt_rate 应为 80%%，实际 %.2f", got)
	}

	// 汇总行必须把这几个数一起打出来。
	_, summary, warn := l.observeRun(f239Run{expID: 3, reason: harness.ReasonCompleted}, &f239Tally{})
	t.Logf("收尾台账行：%s", summary)
	_ = warn
	for _, want := range []string{
		"settlement_total=10", "settlement_no_finding_attempt=8", "settlement_finding_rejected=1",
		"findings_created=1", "intents_completed=31", "findings_per_100_intents=",
		// The baseline slot must exist and must not resurrect a constant: with nothing
		// measured it says 未测量. Asserting "4.17" here is what let the falsified
		// constant survive a full test suite.
		"vs 实测基线=",
	} {
		if !strings.Contains(summary, want) {
			t.Errorf("汇总缺少 %q：%s", want, summary)
		}
	}
	// The negative assertion: no unmeasured summary may carry a hardcoded rate.
	if strings.Contains(summary, "4.17") {
		t.Errorf("汇总仍在引用已被证伪的硬编码基线 4.17：%s", summary)
	}
	if !strings.Contains(summary, "vs 实测基线=未测量") {
		t.Errorf("未测量时应显式写「未测量」而不是填常数：%s", summary)
	}
}

// ⑭ (c) 根本没跑：0 次收尾时，汇总必须主动声明 findings=0 不是证据。
func TestF248F239NoSettlementSaysZeroFindingsIsNotEvidence(t *testing.T) {
	l := f248NewF239Ledger(t)
	var summary string
	for i := 0; i < 8; i++ {
		_, s, _ := l.observeRun(f239Run{expID: 5, reason: harness.ReasonCompleted}, &f239Tally{})
		if s != "" {
			summary = s
		}
	}
	if !strings.Contains(summary, "settlement_total=0") {
		t.Fatalf("汇总必须报出 settlement_total=0，实际 %s", summary)
	}
	if !strings.Contains(summary, "不是") {
		t.Fatalf("0 次收尾时必须声明 findings=0 不是证据（(c) 形态），实际 %s", summary)
	}
}

// ⑮ 会话 ID 归属：只认 worker，planner/mainagent/chat 不得混入台账。
func TestF248F239SessionIDScoping(t *testing.T) {
	cases := []struct {
		sid     string
		exp     int64
		tracked bool
		intent  int64
	}{
		{"exp14-worker-i823", 14, true, 823},
		{"exp7-worker-i1", 7, true, 1},
		{"exp14-planner", 0, false, 0},
		{"exp14-main", 0, false, 0},
		{"exp14-main-s2", 0, false, 0},
		{"", 0, false, 0},
		{"t1-sess", 0, false, 0},
	}
	for _, c := range cases {
		gotExp, gotTracked := f239ExpFromSessionID(c.sid)
		if gotExp != c.exp || gotTracked != c.tracked {
			t.Errorf("f239ExpFromSessionID(%q) = (%d,%v)，期望 (%d,%v)", c.sid, gotExp, gotTracked, c.exp, c.tracked)
		}
		if c.tracked && f239IntentFromSessionID(c.sid) != c.intent {
			t.Errorf("f239IntentFromSessionID(%q) = %d，期望 %d", c.sid, f239IntentFromSessionID(c.sid), c.intent)
		}
	}
}

// ⑯ 纯观测：禁用即空转。
func TestF248F239LedgerDisabledIsInert(t *testing.T) {
	l := newF239Ledger()
	l.enabled = false
	line, summary, warn := l.observeRun(f239Run{expID: 1, reason: harness.ReasonTimeout}, &f239Tally{})
	if line != "" || summary != "" || warn != "" {
		t.Fatalf("禁用后仍产出观测：%q %q %q", line, summary, warn)
	}
}

// ---------- F250 (R296): the summary must print a MEASURED baseline ----------

// TestF250SummaryPrintsMeasuredBaseline pins both branches of the baseline slot: a
// measured baseline is printed WITH its value, and the falsified 4.17 can never
// reappear in the line. The red direction matters most — if this passes with 4.17
// present, the sum of the whole fix is a comment.
func TestF250SummaryPrintsMeasuredBaseline(t *testing.T) {
	prev := f239BaselineFn
	t.Cleanup(func() { f239BaselineFn = prev })

	// Measured: the production numbers R296 re-derived (63 findings / 4640 intents).
	f239BaselineFn = func() (stall.Baseline, bool) {
		return stall.Baseline{GapP90: 15 * time.Hour, GapMax: 38 * time.Hour,
			Gaps: 44, Intents: 4640, Findings: 63, PooledRate: 63 * 100.0 / 4640.0, Measured: true}, true
	}
	l := f248NewF239Ledger(t)
	_, summary, _ := l.observeRun(f239Run{expID: 9, reason: harness.ReasonCompleted}, &f239Tally{created: 1})
	if summary == "" {
		t.Fatal("no summary line emitted")
	}
	if !strings.Contains(summary, "vs 实测基线=1.36/100") {
		t.Fatalf("measured baseline not rendered with its value: %s", summary)
	}
	if strings.Contains(summary, "4.17") {
		t.Fatalf("summary still quotes the falsified 4.17 baseline: %s", summary)
	}
	// Unmeasured: it must say so, not substitute a plausible number.
	f239BaselineFn = func() (stall.Baseline, bool) { return stall.Baseline{}, false }
	l2 := f248NewF239Ledger(t)
	_, summary2, _ := l2.observeRun(f239Run{expID: 9, reason: harness.ReasonCompleted}, &f239Tally{created: 1})
	if !strings.Contains(summary2, "vs 实测基线=未测量") {
		t.Fatalf("unmeasured baseline not labelled: %s", summary2)
	}
}
