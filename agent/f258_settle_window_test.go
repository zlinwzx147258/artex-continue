package agent

// F258 回归守卫 —— 「clamped=false 但距 deadline 已不足一个窗口」的真 live 缺口。
//
// F256 修好了 clamped=true 一侧(窗口夹到引擎硬取消点),但 `clamped` 的语义是
// 「任务 deadline 是否比 ownBudget 更紧」,而收尾窗口需要的是「收尾【启动那一刻】
// 距 deadline 还有多久」—— 两个量不同。当 remaining-ownBudget ∈ (0,90s) 时
// clamped=false,收尾照样拿 180s 窗,而引擎在 deadline+90s 硬 cancel:
// 180 - (零头+90) 秒的收尾拿不到工具,checkpoint 可能被切断在途中。
//
// 修法: 构造 settlement 时把 deadline 与「本次 run 实际领到的预算」一起传进
// settleWindow,窗口按左 = 距deadline的raw - 已领预算 复核,夹到硬取消点之前。
// ⚠️ 只传 deadlineUnix 是不够的:构造发生在 run 启动【之前】,那一刻的剩余时间还
// 等于 raw(看起来"任务还早"),必须减去 Granted 才是收尾启动时的剩余。

import (
	"os"
	"testing"
	"time"
)

// f258Clock 给出矩阵测试的时钟锚点(注入 resolveSettleGraceForAt)。
//
// ⚠️ 必须在【每个子测试执行时】取真实当前时间:clampMaxDuration 内部用 time.Until 看
// 真时钟。用固定常量(2023)deadline 会落在过去 ⇒ raw 为负 ⇒ clamped 恒 true,前提
// (clamped=false)永远构造不出来;用包级 var 也会随整个套件的运行时长漂移数十秒,
// 让"零头 15s"这类小 slack 的场景静默翻转成 clamped=true —— 两种都会让测试失效。
var f258Clock = func() time.Time { return time.Now().Truncate(time.Second) }

// f258ProdWindow 是生产 ownBudget(7/8 agents 的 run_seconds)。
const f258ProdWindow = 1200 * time.Second

// TestF258SettleWindowMatrix 钉住五个场景(①②③④⑤)。
func TestF258SettleWindowMatrix(t *testing.T) {
	setGraceEnv(t, "") // 默认配置窗 = 180s
	def := SettleGraceDefault

	cases := []struct {
		name    string
		own     time.Duration // 与真实调用点一致:Granted = clampMaxDuration 的 eff
		ahead   time.Duration // 构造时距 deadline 的 raw(= 我核算里的 raw)
		clamped bool
		check   func(t *testing.T, got time.Duration, left time.Duration)
	}{
		{
			// ① 生产真 live 缺口:ownBudget=1200s, raw=1260s ⇒ 零头 60s。
			name: "① 零头 60s 钳到硬取消点之前", own: f258ProdWindow, ahead: 1260 * time.Second,
			check: func(t *testing.T, got, left time.Duration) {
				hard := left + engineSettleDrainGrace // 收尾启动后多久被硬 cancel = 150s
				if got > hard {
					t.Fatalf("F258 未修:窗口=%v 越过硬取消点(收尾启动后 %v 即 cancel),后段无工具", got, hard)
				}
				if got == def {
					t.Fatalf("F258 未修:窗口仍为默认 %v", def)
				}
				// 容差 2s:deadline 是秒级截断,而 clampMaxDuration 用真时钟算 raw。
				want := left + engineSettleDrainGrace - settleGraceMargin
				if got > want || got < want-2*time.Second {
					t.Fatalf("窗口=%v,期望 %v(硬取消点 %v 减余量 %v,容差 2s)", got, want, hard, settleGraceMargin)
				}
			},
		},
		{
			// ② 很宽裕:raw=3000s(=50min),零头 1800s ≫ 窗口 ⇒ 原样 180s。
			name: "② 宽裕时保持 180s", own: f258ProdWindow, ahead: 3000 * time.Second,
			check: func(t *testing.T, got, _ time.Duration) {
				if got != def {
					t.Fatalf("宽裕时窗口=%v,期望配置默认 %v(不得误钳)", got, def)
				}
			},
		},
		{
			// ③ clamped=true:保持 F256 的修复 min(配置,90s)。
			name: "③ clamped 保持 F256 的 90s", own: f258ProdWindow, ahead: 300 * time.Second, clamped: true,
			check: func(t *testing.T, got, _ time.Duration) {
				if got != engineSettleDrainGrace {
					t.Fatalf("clamped 窗口=%v,期望 %v(F256 修复被破坏)", got, engineSettleDrainGrace)
				}
			},
		},
		{
			// ④ 零头极小(30s,小于配置窗但远小于硬 cancel 前的可用量)⇒ 不得为 0,也不得低于最小值。
			name: "④ 零头极小也不返回 0", own: f258ProdWindow, ahead: f258ProdWindow + 30*time.Second,
			check: func(t *testing.T, got, left time.Duration) {
				if got <= 0 {
					t.Fatalf("窗口=%v ≤0:harness 会读成 90s 默认,是静默错配通道", got)
				}
				if got < settleGraceMin {
					t.Fatalf("窗口=%v < 最小值 %v", got, settleGraceMin)
				}
			},
		},
		{
			// ⑤ 无 deadline ⇒ 180s(退化为旧行为)。
			name: "⑤ 无 deadline 保持 180s", own: f258ProdWindow, ahead: 0,
			check: func(t *testing.T, got, _ time.Duration) {
				if got != def {
					t.Fatalf("无 deadline 时窗口=%v,期望 %v", got, def)
				}
			},
		},
	}

	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			now := f258Clock()
			var deadline int64
			if c.ahead > 0 {
				deadline = now.Add(c.ahead).Unix()
			}
			eff, clamped := clampMaxDuration(deadline, c.own)
			if clamped != c.clamped {
				t.Fatalf("clampMaxDuration clamped=%v,期望 %v(前提失效,需复核矩阵)", clamped, c.clamped)
			}
			w := settleWindow{Clamped: clamped, DeadlineUnix: deadline, Granted: eff}
			got := resolveSettleGraceForAt(w, now)
			// left 必须是【收尾启动那一刻】的剩余,不是构造时的 raw。
			left := time.Duration(deadline-now.Unix()) * time.Second
			if deadline > 0 {
				left -= eff
			}
			c.check(t, got, left)
		})
	}
}

// TestF258OverrunFloorsAtMinimum 覆盖零头已经为负(工具把 run 拖过 MaxDuration)的
// 情形:必须落到 settleGraceMin,绝不返回 ≤0。
func TestF258OverrunFloorsAtMinimum(t *testing.T) {
	setGraceEnv(t, "")
	// run 已领 1200s,却拖到距 deadline 只剩 -100s 才进收尾 ⇒ allowed 为负。
	now := f258Clock()
	deadline := now.Add(f258ProdWindow - 100*time.Second).Unix()
	w := settleWindow{Clamped: false, DeadlineUnix: deadline, Granted: f258ProdWindow}
	got := resolveSettleGraceForAt(w, now)
	if got != settleGraceMin {
		t.Fatalf("窗口=%v,期望回落最小值 %v(不得 ≤0)", got, settleGraceMin)
	}
}

// TestF258EnvRollback 是回退开关:关掉后行为必须与 F256 完全一致(仍按 clamped 判窗)。
func TestF258EnvRollback(t *testing.T) {
	setGraceEnv(t, "")
	prev, had := os.LookupEnv(settleGraceDeadlineEnv)
	os.Setenv(settleGraceDeadlineEnv, "off")
	t.Cleanup(func() {
		if had {
			os.Setenv(settleGraceDeadlineEnv, prev)
		} else {
			os.Unsetenv(settleGraceDeadlineEnv)
		}
	})
	// 零头 60s 的场景在回退后必须重新拿到 180s(旧行为)。
	now := f258Clock()
	deadline := now.Add(1260 * time.Second).Unix()
	w := settleWindow{Clamped: false, DeadlineUnix: deadline, Granted: f258ProdWindow}
	if got := resolveSettleGraceForAt(w, now); got != SettleGraceDefault {
		t.Fatalf("回退开关未生效:窗口=%v,期望旧行为 %v", got, SettleGraceDefault)
	}
}

// TestF258DefaultsNeverZero 是不变量:任何组合都不得返回 ≤0。
func TestF258DefaultsNeverZero(t *testing.T) {
	setGraceEnv(t, "")
	now := f258Clock()
	for _, clamped := range []bool{false, true} {
		for _, ahead := range []time.Duration{0, time.Second, 60 * time.Second, f258ProdWindow, 3000 * time.Second} {
			for _, granted := range []time.Duration{0, time.Second, f258ProdWindow} {
				var deadline int64
				if ahead > 0 {
					deadline = now.Add(ahead).Unix()
				}
				w := settleWindow{Clamped: clamped, DeadlineUnix: deadline, Granted: granted}
				if got := resolveSettleGraceForAt(w, now); got <= 0 {
					t.Fatalf("clamped=%v ahead=%v granted=%v ⇒ 窗口 %v ≤0", clamped, ahead, granted, got)
				}
			}
		}
	}
}
