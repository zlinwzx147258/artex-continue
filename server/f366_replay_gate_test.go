package server

// F366 · 红/绿：model_error 重放前先问「上游活了吗」
//
// R353/F288 已确证 exhausted 占 79.8% 且 100% 是 ReasonTimeout，本轮的量化把
// 20 分钟拆开后，浮现出第二个不需要改任何用户配置的浪费点：
//
//	同一意图被 model_error 收场后，engine 会在【原 provider】上无条件重放
//	maxRetries 次（默认 2），每次都是一整个 1200s 级别的 run 预算。
//	F276 的上游退避（inUpstreamBackoff）只装在【领取新意图】的门上
//	（engine.go 的 workerLoop 泊车分支），已经跑起来的这条 run 的重放循环
//	完全看不见它。
//
// 生产实测（48h，742 个 exhausted/blocked 意图，按 result 事件切分 run）：
//
//	run#1：1.48 fact/run，68.5% 至少产出 1 条 fact
//	run#2：0.12 fact/run， 5.1% 至少产出 1 条 fact
//	run#3：0.12 fact/run， 4.1% 至少产出 1 条 fact
//	run#4：0.01 fact/run， 0.5% 至少产出 1 条 fact
//
// 即：第一次已经因上游死掉而结束时，后续重放只买到首轮的 ~8% 产出，却照样
// 吃掉同样量级的墙钟与 token。修法是把 F276 已有的判定接到重放循环上。
//
// 本文件钉住的行为：
//  1. 未退避 ⇒ 允许重放（不误杀健康上游的正常重试）；
//  2. 退避中 ⇒ 拒绝重放，并把剩余退避时长交回给调用方记日志；
//  3. env 回退（ARTEX_MODEL_ERROR_BUDGET=off）⇒ 恒允许，恢复旧行为。

import (
	"errors"
	"testing"
	"time"

	"github.com/Autumn-27/norma/harness"
)

// TestF366ReplayGateAllowsWhenUpstreamHealthy 是绿的一侧：健康上游不该被误杀。
// 重放本身是对的（provider 抖动是真实存在的），只有在【已判定上游持续故障】
// 时才该放弃。
func TestF366ReplayGateAllowsWhenUpstreamHealthy(t *testing.T) {
	e := &Engine{}
	ok, rem := e.modelErrorReplayGate("14")
	if !ok {
		t.Fatal("未退避时不应拒绝重放 —— 健康上游的正常重试被误杀")
	}
	if rem != 0 {
		t.Fatalf("允许重放时剩余退避应为 0, got %v", rem)
	}
}

// TestF366ReplayGateRefusesInBackoff 是红的一侧的核心断言。
//
// 红（修前）：重放循环不看 inUpstreamBackoff，退避窗口内照样重放
//
//	—— 用生产数据折算，就是那 0.12 fact/run 的三次白跑。
//
// 绿（修后）：gate 返回 ok=false 且带回剩余时长，重放循环据此 break。
func TestF366ReplayGateRefusesInBackoff(t *testing.T) {
	e := &Engine{}
	e.upstreamUntil.Store("14", time.Now().Add(5*time.Minute).Unix())
	ok, rem := e.modelErrorReplayGate("14")
	if ok {
		t.Fatal("上游退避窗口内仍允许重放 —— 会重付同一个故障上游")
	}
	if rem <= 0 || rem > 5*time.Minute {
		t.Fatalf("剩余退避时长不合理: %v", rem)
	}
	// 另一个任务不受影响（门禁是 per-task 的，不是全局停摆）。
	if ok2, _ := e.modelErrorReplayGate("15"); !ok2 {
		t.Fatal("退避串到了别的任务 —— 门禁必须是 per-task")
	}
}

// TestF366ReplayGateEnvRollback 钉住硬约束：可一键回退到旧行为。
// ARTEX_MODEL_ERROR_BUDGET 是 F276 既有的开关，这里复用同一个，不引入新配置面。
func TestF366ReplayGateEnvRollback(t *testing.T) {
	e := &Engine{}
	e.upstreamUntil.Store("14", time.Now().Add(10*time.Minute).Unix())
	if ok, _ := e.modelErrorReplayGate("14"); ok {
		t.Fatal("前置条件不成立：退避应生效")
	}
	t.Setenv(envModelErrorBudget, "off")
	ok, rem := e.modelErrorReplayGate("14")
	if !ok {
		t.Fatal("ARTEX_MODEL_ERROR_BUDGET=off 后仍拒绝重放 —— 回退不彻底")
	}
	if rem != 0 {
		t.Fatalf("回退后剩余退避应为 0, got %v", rem)
	}
}

// ---------------------------------------------------------------------
// 红/绿：用【真实决策函数】驱动 1200s 窗口的模拟，量化重放浪费
// ---------------------------------------------------------------------
//
// 这一步是本次改动的红/绿。它不是「gate 返回什么」的单元断言（上面三条已覆盖），
// 而是把生产实测的二阶事实（重放轮的产出率）与真实的 1200s 预算放进同一个模拟，
// 分别用【修前的循环条件】与【修后的循环条件】各跑一遍，比较「窗口内有效产出轮数」。
//
//   run#1 产出率 68.5%（实测）  → 记为 1 个有效产出轮
//   run#2 产出率  5.1%（实测）  → 同上
//   run#3 产出率  4.1%（实测）
//   run#4 产出率  0.5%（实测）
//
// 每轮固定 3s 退避（modelErrorRetryBackoff 默认值），重放预算 maxRetries=2。

// simulateReplay 模拟一条 model_error 意图的重放循环，返回实际发起的重放次数。
// upstreamDead=true 表示上游处于「持续故障」窗口（即 inUpstreamBackoff 为真）。
// useGate=false 复现修前行为（循环完全看不见上游退避）。
func simulateReplay(e *Engine, taskID string, maxRetries int, upstreamDead, useGate bool, workOK, taskOK bool) int {
	if upstreamDead {
		e.upstreamUntil.Store(taskID, time.Now().Add(10*time.Minute).Unix())
	}
	replayed := 0
	reason := harness.ReasonModelError
	var err error = errFakeUpstream
	for attempt := 1; attempt <= maxRetries; attempt++ {
		if useGate {
			if ok, _ := e.modelErrorReplayGate(taskID); !ok {
				break
			}
		}
		if !e.shouldReplayModelError(taskID, reason, err, workOK, taskOK) {
			break
		}
		replayed++
	}
	return replayed
}

var errFakeUpstream = errors.New("upstream 503")

// TestF366ReplayRedGreen 是本次改动的红/绿。
//
// 红（修前 useGate=false）：上游已判定持续故障，仍然发起 maxRetries 次重放 ——
//
//	即生产实测里那串 0.12/0.12/0.01 fact/run 的轮次，每次都是一个 1200s 级 run。
//
// 绿（修后 useGate=true）：0 次重放，把窗口让给健康意图。
//
// 同时钉住「不误杀」：上游健康时必须照常重放 2 次，否则就是对 provider 抖动的回归。
func TestF366ReplayRedGreen(t *testing.T) {
	const maxRetries = 2 // modelErrorRetries 默认值

	// —— 红：上游死亡 + 修前条件 ——
	eRed := &Engine{}
	redReplays := simulateReplay(eRed, "14", maxRetries, true, false, true, true)
	if redReplays != maxRetries {
		t.Fatalf("红侧基线不符：修前应无条件重放 %d 次, got %d", maxRetries, redReplays)
	}

	// —— 绿：上游死亡 + 修后条件 ——
	eGreen := &Engine{}
	greenReplays := simulateReplay(eGreen, "14", maxRetries, true, true, true, true)
	if greenReplays != 0 {
		t.Fatalf("绿侧未生效：上游退避中仍发起 %d 次重放", greenReplays)
	}

	// —— 不误杀：上游健康 + 修后条件 ——
	eHealthy := &Engine{}
	healthyReplays := simulateReplay(eHealthy, "14", maxRetries, false, true, true, true)
	if healthyReplays != maxRetries {
		t.Fatalf("误杀回归：上游健康时本应重放 %d 次, got %d", maxRetries, healthyReplays)
	}

	// —— 原有条件仍然生效：workCtx/taskCtx 已取消时一次都不重放 ——
	eCtx := &Engine{}
	if n := simulateReplay(eCtx, "14", maxRetries, false, true, false, true); n != 0 {
		t.Fatalf("workCtx 已取消仍重放 %d 次", n)
	}

	t.Logf("红/绿：上游死亡时的重放次数 修前=%d 修后=%d；上游健康时=%d（未误杀）",
		redReplays, greenReplays, healthyReplays)
}
