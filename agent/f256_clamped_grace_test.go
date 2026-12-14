package agent

// F256 (R309) 回归守卫 —— 任务级收尾 settlement 的 `clamped` 双重失效。
//
// R309 的原话：「wrapup:240/339 (high)：`clamped` 只相对于 `ownBudget`（taskclock.go:49）；
// 当 `remaining-ownBudget<90s` 时，clamped=false 会取得 180s 窗口 → 越过 deadline+90s
// 的硬取消点（比旧的 90s 是回归）。」
//
// 本文件钉住 wrapupSettlementForTask 的两个构造缺陷：
//
//	BUG 1(:339)  GraceBudget: resolveSettleGrace(false) —— 形参 clamped 完全没被使用；
//	BUG 2(:357)  修正语句 `st.GraceBudget = resolveSettleGrace(true)` 嵌在
//	             `if tt := resolveTaskTimeoutWrapup(...); tt != ""` 内 —— 钳制取决于
//	             「有没有配置任务超时收尾词」，没配置就静默保留未钳窗口。
//
// 红/绿：五个场景见 TestF256ClampedGraceMatrix。

import (
	"os"
	"testing"
	"time"
)

// setGraceEnv 设定收尾工具窗配置并恢复。
func setGraceEnv(t *testing.T, v string) {
	t.Helper()
	prev, had := os.LookupEnv(settleGraceEnv)
	t.Cleanup(func() {
		if had {
			os.Setenv(settleGraceEnv, prev)
		} else {
			os.Unsetenv(settleGraceEnv)
		}
	})
	if v == "" {
		os.Unsetenv(settleGraceEnv)
		return
	}
	os.Setenv(settleGraceEnv, v)
}

// TestF256TaskTimeoutPromptAlwaysPresentForProdKeys 记录一个【关键事实】：
// worker / planner 的内置任务超时收尾词都非空 ⇒ 生产上 `tt != ""` 恒成立，
// 因而 BUG 2 的嵌套在【当前两个调用点】是被掩盖的（旧代码仍会走到
// resolveSettleGrace(true)）。这不使 BUG 2 无害：它是一颗雷 —— 任何新增调用点
// 或任何没有任务超时词的 agentKey 都会静默拿到未钳窗口。
// 本断言同时保护"场景②"的测试前提：确实存在 tt=="" 的键。
func TestF256TaskTimeoutPromptAlwaysPresentForProdKeys(t *testing.T) {
	for _, key := range []string{"worker", "planner"} {
		if resolveTaskTimeoutWrapup(key) == "" {
			t.Fatalf("%s 的任务超时收尾词为空；生产上 BUG2 的嵌套将【不再被掩盖】，"+
				"请连带复核本报告的红/绿结论", key)
		}
	}
	// 反向前提：至少存在一个 tt=="" 的键，场景② 才能被构造出来。
	if resolveTaskTimeoutWrapup("mainagent") != "" {
		t.Fatalf("mainagent 突然有了任务超时收尾词，场景② 的构造前提失效，需改用其它键")
	}
}

// TestF256ClampedGraceMatrix 是 F256 的核心红/绿矩阵（对应报告的 5 个场景）。
//
// 不变量：只要 clamped=true，交付给 harness 的 GraceBudget 必须 ≤
// engineSettleDrainGrace（= 引擎在 deadline+90s 的硬 cancel 点），且不得放大到
// 配置值之上；clamped=false 时必须原样等于配置值（不得被误钳）。
func TestF256ClampedGraceMatrix(t *testing.T) {
	// keys: "worker" 有任务超时词（场景①④⑤）；"mainagent" 无（场景②）。
	// mainagent 走 wrapupSettlementForTask 只为构造 tt=="" 的路径，形态与本函数一致。
	cases := []struct {
		name     string
		env      string
		agentKey string
		clamped  bool
		want     time.Duration
		why      string
	}{
		{
			name: "① 默认配置 + clamped + 有超时词",
			env:  "", agentKey: "worker", clamped: true,
			want: engineSettleDrainGrace,
			why:  "min(180s,90s)=90s；钳到引擎硬 cancel 点",
		},
		{
			name: "② 默认配置 + clamped + 【无】超时词",
			env:  "", agentKey: "mainagent", clamped: true,
			want: engineSettleDrainGrace,
			why:  "BUG2 嵌套的直接受害者：旧代码在此给出 180s，越过 deadline+90s 硬取消点",
		},
		{
			name: "③ 默认配置 + 未 clamped",
			env:  "", agentKey: "worker", clamped: false,
			want: SettleGraceDefault,
			why:  "任务还早：必须原样 180s，不得被误钳（否则 R269 错配复活）",
		},
		{
			name: "④ 配置 30s + clamped + 有超时词",
			env:  "30", agentKey: "worker", clamped: true,
			want: 30 * time.Second,
			why:  "min(30s,90s)=30s：小于引擎上限的配置不得被【放大】",
		},
		{
			name: "⑤ 配置 200s + clamped + 有超时词",
			env:  "200", agentKey: "worker", clamped: true,
			want: engineSettleDrainGrace,
			why:  "min(200s,90s)=90s：钳到引擎上限",
		},
		{
			name: "⑥ 配置 200s + 未 clamped",
			env:  "200", agentKey: "worker", clamped: false,
			want: 200 * time.Second,
			why:  "未 clamped 时配置值原样生效（180s 默认只是默认，不是硬上限）",
		},
	}

	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			setGraceEnv(t, c.env)
			st := wrapupSettlementForTask(c.agentKey, nil, settleWindow{Clamped: c.clamped})
			if st == nil {
				t.Fatal("wrapupSettlementForTask 返回 nil")
			}
			if got := st.GraceBudget; got != c.want {
				t.Fatalf("%s: GraceBudget=%v，期望 %v（%s）", c.name, got, c.want, c.why)
			}
			// 全局不变量：clamped 时绝不越过引擎硬 cancel 点。
			if c.clamped && st.GraceBudget > engineSettleDrainGrace {
				t.Fatalf("%s: clamped 时 GraceBudget=%v > 引擎硬 cancel %v，"+
					"收尾会被硬切断在 checkpoint 中途", c.name, st.GraceBudget, engineSettleDrainGrace)
			}
			if st.GraceBudget <= 0 {
				t.Fatalf("%s: GraceBudget=%v ≤ 0，harness 会静默回落 90s 默认", c.name, st.GraceBudget)
			}
		})
	}
}

// TestF256ClampedIgnoresTaskTimeoutPromptPresence 直接针对 BUG2 的【因果】：
// 钳制不得取决于"有没有配置任务超时收尾词"。同一 clamped 值下，两个键（一个有
// 超时词、一个没有）必须给出相同的已钳窗口。
func TestF256ClampedIgnoresTaskTimeoutPromptPresence(t *testing.T) {
	setGraceEnv(t, "")
	withPrompt := wrapupSettlementForTask("worker", nil, settleWindow{Clamped: true})  // tt != ""
	noPrompt := wrapupSettlementForTask("mainagent", nil, settleWindow{Clamped: true}) // tt == ""
	if withPrompt.GraceBudget != noPrompt.GraceBudget {
		t.Fatalf("clamped=true 时 GraceBudget 取决于是否有任务超时词："+
			"worker(有词)=%v vs mainagent(无词)=%v —— BUG2 的嵌套未修",
			withPrompt.GraceBudget, noPrompt.GraceBudget)
	}
	if noPrompt.GraceBudget != engineSettleDrainGrace {
		t.Fatalf("无任务超时词且 clamped=true 时 GraceBudget=%v，期望 %v（引擎硬 cancel 点）",
			noPrompt.GraceBudget, engineSettleDrainGrace)
	}
}

// TestF256UnclampedSettlementNeverClamps 守住 wrapupSettlement(:240) 的 false 实参：
// 该函数【没有任务 deadline 上下文】—— 调用者是 chat/mainagent（无任务 deadline），
// 以及 worker/planner 在 tc.DeadlineUnix<=0 时的回落分支。既然永远不会被任务
// deadline 夹逼，它就必须按非 clamped 取配置值；给它加钳制反而是错的。
func TestF256UnclampedSettlementNeverClamps(t *testing.T) {
	setGraceEnv(t, "")
	for _, key := range []string{"worker", "planner", "mainagent"} {
		if got := wrapupSettlement(key, nil).GraceBudget; got != SettleGraceDefault {
			t.Fatalf("wrapupSettlement(%s).GraceBudget=%v，期望 %v（非 clamped 路径，"+
				"该函数无任务 deadline 上下文，永不钳制）", key, got, SettleGraceDefault)
		}
	}
	// 配置值 > 引擎上限时同样不得被钳：这条路径上不存在 deadline+90s 的硬 cancel。
	setGraceEnv(t, "200")
	if got := wrapupSettlement("worker", nil).GraceBudget; got != 200*time.Second {
		t.Fatalf("配置 200s 时 wrapupSettlement.GraceBudget=%v，期望 200s", got)
	}
}

// TestF256ClampedFalseIsNotEquivalentToNoDeadline 记录 R309 指出的【残留缺口】：
// taskclock.clampMaxDuration 的 clamped 只表示"任务 deadline 相对于 ownBudget 是否
// 是更紧的约束"，不表示"deadline 不会在收尾期内到来"。当
// remaining-ownBudget ∈ (0,90s) 时 clamped=false，但仍会拿到 180s 窗口，收尾照样
// 会在 deadline+90s 处被硬 cancel 截断。彻底修复需要把"距 deadline 的剩余时间"传进
// settlement 构造（worker.go/planner.go 的调用点），超出 F256 的写入范围。
//
// 本测试只【钉住语义】，不修缺口：证明 clamped=false 确实是这个区间的取值。
func TestF256ClampedFalseIsNotEquivalentToNoDeadline(t *testing.T) {
	ownBudget := 600 * time.Second
	// 距 deadline 还剩 ownBudget+30s：任务 deadline 不紧 ⇒ clamped=false。
	deadline := time.Now().Add(ownBudget + 30*time.Second)
	eff, clamped := clampMaxDuration(deadline.Unix(), ownBudget)
	if clamped {
		t.Fatalf("remaining-ownBudget=30s 时 clamped=true，与 taskclock.go:49 语义不符")
	}
	if eff != ownBudget {
		t.Fatalf("eff=%v，期望 ownBudget=%v", eff, ownBudget)
	}
	// 该 run 用满 ownBudget 后，距 deadline 只剩 30s；旧构造会照发 180s 窗。
	// F258 已修：Granted(本次领到的预算) 与 deadline 一起传进构造，窗口被夹到
	// 硬取消点(deadline+90s)之前。这里断言【已修】，不再用 t.Logf 放任假绿。
	st := wrapupSettlementForTask("worker", nil, settleWindow{
		Clamped:      clamped,
		DeadlineUnix: deadline.Unix(),
		Granted:      eff, // 收尾启动时 run 已用掉的预算
	})
	if st.GraceBudget > engineSettleDrainGrace+30*time.Second {
		t.Fatalf("F258 未修：clamped=false、收尾启动时距 deadline 仅 30s，却拿到 "+
			"%v 窗口 > 30s+%v(引擎硬取消点)；窗口后段将无工具、checkpoint 被切断",
			st.GraceBudget, engineSettleDrainGrace)
	}
	if st.GraceBudget <= 0 {
		t.Fatalf("F258 修过头：GraceBudget=%v ≤0 会被 harness 读成 90s 默认", st.GraceBudget)
	}
	t.Logf("F258 已修：clamped=false、收尾启动时距 deadline 30s ⇒ 窗口夹到 %v", st.GraceBudget)
}
