package agent

// F241 (R269) 回归守卫 —— 收尾【工具窗】与收尾【轮数预算】的错配。
//
// R269 的原话：「但 wrapupTurnDefaults=10 轮 vs settleGrace 90s 的窗口错配仍然存在
// —— F239 只改了顺序，没改窗口，所以即使顺序修好，后续写回仍可能被挤出 90s」。
//
// 【机制确证】(harness/query.go)
//   · 收尾工具窗是一个【整体墙钟】：boundSettleTools 用 context.WithTimeout 把
//     settleGrace() 一次性套在整个收尾阶段的 toolCtx 上，不是每轮一份；
//   · 工具只在窗内可【启动】：streamExec.processQueue 一旦 toolCtx 结束就拒绝启动
//     任何工具(streaming.go:151)；loop 也不开启无法约束的后续收尾轮
//     (settleToolsExpired)；
//   · 而收尾轮数预算是另一套：Settlement.MaxTurns = resolveWrapupTurns = 10。
//
// 【量化】生产 b22 的 1421 次 LLM 往返 p50=10.4s / p90=28.3s / p99=51.5s / max=59.7s，
// 每轮再加约 2s 工具时间 ⇒ 90s 窗平均只装得下 ~7 轮、尾部最坏 1 轮；10 轮预算根本
// 跑不完。三个强制写回各占一轮时，至少需要 3×(28.3+2)≈91s > 90s —— 连"各做一次"
// 都覆盖不住，这就是错配的算术根源。
//
// 本文件同时守住两侧：窗口被真正交付给 harness(GraceBudget 非零)、且【不会引入
// 超时】(任务 deadline 夹逼时窗口绝不越过引擎的硬 cancel 上限)。

import (
	"os"
	"testing"
	"time"
)

// SettleGraceDefault 必须【大于】90s 这个旧值，否则 R269 的错配原样保留。
// 180s 取与 ARTEX_INLINE_COMPACT_TIMEOUT 同一先例。
func TestF241SettleGraceDefaultExceedsOldWindow(t *testing.T) {
	if SettleGraceDefault <= 90*time.Second {
		t.Fatalf("SettleGraceDefault=%v ≤ 90s；10 轮预算仍然装不进窗口，R269 错配未修",
			SettleGraceDefault)
	}
	if SettleGraceDefault != 180*time.Second {
		t.Logf("SettleGraceDefault=%v（预期 180s；改值需同步更新本守卫与报告）", SettleGraceDefault)
	}
}

// 窗口必须【真正交给 harness】。GraceBudget==0 会让 harness 回落 defaultSettleGrace
// (90s) —— 即 F239 之后那条错配路径原样复活，且没有任何编译期或运行期迹象。
func TestF241SettlementCarriesGraceBudget(t *testing.T) {
	// 生产路径(非 clamped，绝大多数 intent 走这条)。
	st := wrapupSettlement("worker", []string{"Bash"})
	if st.GraceBudget <= 0 {
		t.Fatalf("wrapupSettlement 未设置 GraceBudget(=0)，harness 会回落 90s 默认窗")
	}
	if st.GraceBudget < 90*time.Second {
		t.Fatalf("GraceBudget=%v 小于旧窗 90s，收尾只会更短", st.GraceBudget)
	}
	// 同一份配置必须覆盖到 planner / mainagent / chat 的所有构造点。
	for _, key := range []string{"planner", "mainagent"} {
		if g := wrapupSettlement(key, nil).GraceBudget; g != st.GraceBudget {
			t.Fatalf("%s 的 GraceBudget=%v 与 worker 的 %v 不一致", key, g, st.GraceBudget)
		}
	}
}

// ⚠️ 核心安全不变量：clamped(被任务 deadline 夹逼)时，窗口【绝不能】超过引擎的
// settleDrainGrace(90s)。任务到点后 settleTask 在 90s 就 cancelExec 硬取消整条
// exec ctx；配更大的窗拿不到任何额外工具时间，只会把收尾切断在 checkpoint 中途
// —— 那正是"修窗口反而引入超时"的失败形态。
func TestF241ClampedGraceNeverExceedsEngineDrain(t *testing.T) {
	if engineSettleDrainGrace != 90*time.Second {
		t.Fatalf("engineSettleDrainGrace=%v 与 server.settleDrainGrace(90s) 不一致(镜像已漂移)",
			engineSettleDrainGrace)
	}
	for _, clamped := range []bool{false, true} {
		g := resolveSettleGrace(clamped)
		if clamped && g > engineSettleDrainGrace {
			t.Fatalf("clamped 时收尾窗=%v > 引擎硬 cancel 90s：收尾会被硬切断", g)
		}
		if g <= 0 {
			t.Fatalf("clamped=%v 时收尾窗=%v，非法", clamped, g)
		}
	}
	// 任务级 settlement 构造器也必须夹住(它才是任务到点路径真正用的那份)。
	st := wrapupSettlementForTask("worker", []string{"Bash"}, settleWindow{Clamped: true})
	if st == nil || st.GraceBudget <= 0 {
		t.Fatalf("clamped settlement 未设置 GraceBudget")
	}
	if st.GraceBudget > engineSettleDrainGrace {
		t.Fatalf("clamped settlement GraceBudget=%v > 90s 引擎上限", st.GraceBudget)
	}
}

// env 可配：ARTEX_SETTLE_GRACE 合法值生效；空/非法/越界一律回落到默认值(而不是 0
// —— 0 会被 harness 读成"用 90s 默认"，是静默的错配回归通道)。
func TestF241SettleGraceEnvIsHonoredAndSafe(t *testing.T) {
	prev := os.Getenv(settleGraceEnv)
	t.Cleanup(func() { os.Setenv(settleGraceEnv, prev) })

	cases := []struct {
		val  string
		want time.Duration
		why  string
	}{
		{"", SettleGraceDefault, "空 → 默认"},
		{"240", 240 * time.Second, "合法整数生效"},
		{"abc", SettleGraceDefault, "非整数 → 默认(不得变 0)"},
		{"0", SettleGraceDefault, "0 → 默认(0 会让 harness 回落 90s，是静默错配)"},
		{"-5", SettleGraceDefault, "负数 → 默认"},
		{"1", SettleGraceDefault, "低于下限 5s → 默认(连一轮都跑不完)"},
		{"99999", SettleGraceDefault, "超上限 600s → 默认"},
	}
	for _, c := range cases {
		os.Setenv(settleGraceEnv, c.val)
		if got := configuredSettleGrace(); got != c.want {
			t.Fatalf("%s=%q 得到 %v，期望 %v（%s）", settleGraceEnv, c.val, got, c.want, c.why)
		}
		if got := configuredSettleGrace(); got <= 0 {
			t.Fatalf("%s=%q 返回非正值 %v；0 会让 harness 静默回落 90s", settleGraceEnv, c.val, got)
		}
	}
}

// F239 的成果【不得被破坏】：漏洞判定仍是收尾第 (1) 项，且排在资产/事实之前。
// F241 重写了这段提示词(把 (2) 拆成资产/事实两项)，这里守住顺序不回退。
func TestF241OrderingKeepsF239VerdictFirst(t *testing.T) {
	for name, text := range map[string]string{
		"worker/per-run":      settleWrapUpPrompt,
		"worker/task-timeout": TaskTimeoutWrapupDefault("worker"),
	} {
		_, at := adjudicationClause(text)
		if at < 0 {
			t.Fatalf("%s: 收尾词里没有「%s」段，F239 成果被破坏", name, wrapupAdjudicationMarker)
		}
		for _, later := range []string{"insert_assets", "record_fact"} {
			if j := indexOf(text, later); j >= 0 && j < at {
				t.Fatalf("%s: %s 排在「%s」之前(j=%d < at=%d)，F239 顺序被破坏",
					name, later, wrapupAdjudicationMarker, j, at)
			}
		}
	}
}

// ⭐ F241 的核心新不变量：三个强制写回【都要明确列出】，不能只保 finding。
// R269 的形态是"问题从 finding 转移到 asset"——finding 活下来、asset 被挤出。
// 若提示词又把资产/事实并成一句笼统的"其余内容"，模型就可以用零轮或任意多轮处理，
// 错配便重新变成不可测的。
func TestF241AllThreeMandatoryWritebacksAreExplicit(t *testing.T) {
	for name, text := range map[string]string{
		"worker/per-run":      settleWrapUpPrompt,
		"worker/task-timeout": TaskTimeoutWrapupDefault("worker"),
	} {
		for _, tool := range []string{"report_finding", "insert_assets", "record_fact"} {
			if indexOf(text, tool) < 0 {
				t.Fatalf("%s: 收尾词没有显式列出强制写回 %s（R269 会被挤出）", name, tool)
			}
		}
		// 每一项都要被标成"必答/必做"，否则模型可自行判定为可选。
		if !containsAny(text, "必答") {
			t.Fatalf("%s: 三个强制写回没有被标为必答", name)
		}
		// 批量提交是压缩轮数的手段(3 次写回 ~3 轮，而不是各占多轮)。
		if indexOf(text, "批量") < 0 {
			t.Fatalf("%s: 没有要求批量提交写回，轮数会被放大到装不进窗口", name)
		}
	}
}

// 防编造约束在 F241 改写后必须仍然存在 —— 强制判定/强制写回绝不能变成"硬凑"的理由。
func TestF241NoFabricationRuleSurvives(t *testing.T) {
	verdict, at := adjudicationClause(settleWrapUpPrompt)
	if at < 0 {
		t.Fatal("缺少漏洞判定段")
	}
	for _, must := range []string{"真实触发", "可复现证据", "严禁上报"} {
		if indexOf(verdict, must) < 0 {
			t.Fatalf("判定段缺少防编造约束 %q", must)
		}
	}
	// 重试上限必须写明：无上限的重试会把窗口耗光，把别的写回挤出去。
	if indexOf(settleWrapUpPrompt, "最多重试一次") < 0 {
		t.Fatalf("收尾词没有给写回调用设重试上限，重试会吃掉窗口")
	}
}

// ---- 小工具(避免依赖 strings 的额外导入语义混淆) ----

func indexOf(s, sub string) int {
	for i := 0; i+len(sub) <= len(s); i++ {
		if s[i:i+len(sub)] == sub {
			return i
		}
	}
	return -1
}

func containsAny(s string, subs ...string) bool {
	for _, sub := range subs {
		if indexOf(s, sub) >= 0 {
			return true
		}
	}
	return false
}
