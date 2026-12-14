package agent

import (
	"log"
	"os"
	"strconv"
	"strings"
	"time"

	"github.com/Autumn-27/norma/harness"
)

// ---------- F241 (R269): 收尾工具窗 vs 收尾轮数预算的错配 ----------
//
// F239 只修了【顺序】(漏洞判定提到收尾第 (1) 项),没修【窗口】:收尾工具的可执行
// 窗口是一个【整体墙钟】defaultSettleGrace=90s(harness/query.go),而收尾轮数预算是
// wrapupTurnDefaults=10。工具只在宽限窗内可启动 —— streamExec.processQueue 一旦
// toolCtx 结束就拒绝启动任何工具,loop 也不再开启无法约束的后续收尾轮
// (settleToolsExpired)。
//
// 【量化】(生产 b22 的 1421 次 LLM 往返:p50=10.4s p90=28.3s p99=51.5s max=59.7s;
// 每轮再加约 2s 工具时间):
//   · 90s 窗:平均只装得下 7.0 轮,但尾部分布下【最坏只装得下 1 轮】；
//   · 180s 窗:平均 14.6 轮,最坏 2 轮。
// 即 10 轮预算在 90s 窗下根本跑不完。F239 把 finding 提到第 (1) 项后它活下来了,
// 但 insert_assets / record_fact 排在后面,于是【被挤出】——R269 的「资产=0」正是
// 问题从 finding 转移到 asset 的形态。
//
// 修法 = A(把窗口配大) + D(三个强制写回各自显式列出并批量压缩轮数):
//   · A:窗口从 90s 提到 180s(与 ARTEX_INLINE_COMPACT_TIMEOUT 的 180s 同一先例),
//     且经 ARTEX_SETTLE_GRACE 可配;
//   · D:提示词把 report_finding / insert_assets / record_fact 拆成三个显式项,
//     并要求各用【一次批量调用】,让三次写回压缩进更少的轮。
//
// ⚠️ 【不会引入超时】的关键约束:任务到点路径(settleTask)在 settleDrainGrace=90s
// 后【硬 cancel 整个 exec ctx】。那条路径上把窗口配到 >90s 拿不到任何额外工具时间,
// 只会把收尾切断在 checkpoint 中途。故 clamped(被任务 deadline 夹逼)时窗口一律
// 夹到 settleDrainGrace,只有非 clamped 的 per-run 路径(生产主路径)才享受放大。
// 生产证据:b20/b21/b22 的「到达超时上限,进入收尾时序」与「drain 超时」均为 0 次,
// 而 per-run「运行超时(exhausted)，收尾后写回」为 65/43/30 次 —— 放大窗口作用在
// 主路径上,不触碰任务级硬 cancel 的语义。

// settleGraceEnv 覆盖收尾【工具】墙钟窗(秒)。空/非法/越界 → SettleGraceDefault。
const settleGraceEnv = "ARTEX_SETTLE_GRACE"

// SettleGraceDefault 是收尾工具窗的默认值。
//
// 180s 而非 90s:按 b22 的真实往返分布 p90=28.3s + 2s 工具,跑完三个强制写回各一轮
// 至少需要 3×(28.3+2)=90.9s —— 90s 窗连【三个必需写回各一轮】都覆盖不住,这正是
// R269 的错配。180s 给到约 2× 余量,同时让尾部抖动(单轮 60s)仍留有两次重试空间。
var SettleGraceDefault = 180 * time.Second

const (
	settleGraceMin = 5 * time.Second   // 低于此值连一轮都跑不完,视为配置错误
	settleGraceMax = 600 * time.Second // 收尾是"补写回",不该比一次探索 run 还长
	// engineSettleDrainGrace 镜子 server.settleDrainGrace(90s):任务到点后引擎等待
	// 在跑 run 优雅收尾的上限,超过即 cancelExec 硬取消整条 exec ctx。此处必须与
	// server 侧保持一致;agent 包不能 import server(会成环),故以常量镜像 + 注释钉住。
	engineSettleDrainGrace = 90 * time.Second
)

// configuredSettleGrace 解析 ARTEX_SETTLE_GRACE(秒),非法/越界 → 默认值。
func configuredSettleGrace() time.Duration {
	v := strings.TrimSpace(os.Getenv(settleGraceEnv))
	if v == "" {
		return SettleGraceDefault
	}
	n, err := strconv.Atoi(v)
	if err != nil {
		log.Printf("[wrapup] %s=%q 不是整数,收尾工具窗回落默认 %s", settleGraceEnv, v, SettleGraceDefault)
		return SettleGraceDefault
	}
	d := time.Duration(n) * time.Second
	if d < settleGraceMin || d > settleGraceMax {
		log.Printf("[wrapup] %s=%ds 超出允许范围 [%s,%s],收尾工具窗回落默认 %s",
			settleGraceEnv, n, settleGraceMin, settleGraceMax, SettleGraceDefault)
		return SettleGraceDefault
	}
	return d
}

// resolveSettleGrace 返回某次收尾实际使用的工具窗。
//
// clamped=true(任务 deadline 正在夹逼本 run)时绝不放大到引擎硬 cancel 之上:
// 多出来的时间拿不到工具,只会把收尾切断在 checkpoint 中途 —— 那正是要避免的
// 超时回归。此时窗口 = min(配置值, engineSettleDrainGrace)。
func resolveSettleGrace(clamped bool) time.Duration {
	g := configuredSettleGrace()
	if clamped && g > engineSettleDrainGrace {
		return engineSettleDrainGrace
	}
	return g
}

// settleGraceMargin 是窗口相对引擎硬取消点(deadline+engineSettleDrainGrace)必须留出的
// 余量。窗口若正好顶到硬取消点,最后一个工具会在"结果已返回但还没落库"的瞬间被切断,
// 也就是 F241 想避免的 checkpoint 中途断裂 —— 留一点余量让 harness 合成被中断的工具
// 结果并把 checkpoint 写出去。
const settleGraceMargin = 10 * time.Second

// settleGraceDeadlineEnv 是 F258 回退开关:设成 0/false/off/no 即恢复
// 「只按 clamped 判窗」的旧行为(仍保留 F256 的修复)。
const settleGraceDeadlineEnv = "ARTEX_SETTLE_GRACE_DEADLINE_AWARE"

// settleWindow 描述一次 run 的 deadline 上下文,供窗口判定使用。
//
// ⚠️ 关键: settlement 是在【run 启动之前】构造的,所以此刻 time.Until(DeadlineUnix)
// 拿到的是 raw(距 deadline 的【总】剩余),不是收尾启动那一刻的剩余。收尾启动时的
// 剩余 = raw - 本次 run 实际拿到的预算(Granted) —— 因此 Granted 必须与 deadline
// 一起传进来,只传 deadlineUnix 修不掉 F258 的缺口(它在构造时等于 raw,永远"还早")。
type settleWindow struct {
	Clamped      bool          // clampMaxDuration 的返回值:deadline 是否比 ownBudget 更紧
	DeadlineUnix int64         // 任务 deadline(unix 秒);0 = 无任务级超时
	Granted      time.Duration // 本次 run 已拿到的墙钟预算(=MaxDuration,即 clamp 后的 eff);≤0 = 不限/未知
}

// resolveSettleGraceFor 返回【这次 run 的收尾】该用的工具窗。
//
// F258: `Clamped` 回答的是"任务 deadline 相对 ownBudget 是否更紧",而收尾窗口需要的
// 是"收尾启动这一瞬间距 deadline 还有多久" —— 两个量不同。Clamped=false 的情形里仍有
// 一行会踩坑:remaining-ownBudget ∈ (0,90s)。此时 run 跑满 ownBudget 后距 deadline 只剩
// 那点零头,而 clamped=false 会照发 180s 窗,引擎在 deadline+90s 硬 cancel ⇒ 窗口后段
// 拿不到工具、checkpoint 被切。故这里用 raw-Granted 复核,把窗口夹到硬取消点之前,
// 但不低于 settleGraceMin(0 会被 harness 读成 90s 默认,是静默错配通道)。
//
// Clamped=true(→ 已夹到 engineSettleDrainGrace)、无 deadline、或回退开关打开时,
// 行为与 resolveSettleGrace 完全等价(F256 的修复不被触碰)。
func resolveSettleGraceFor(w settleWindow) time.Duration {
	return resolveSettleGraceForAt(w, time.Now())
}

// resolveSettleGraceForAt 是 resolveSettleGraceFor 的可注入时钟版本(供测试复现
// "收尾启动那一刻"的剩余时间)。
func resolveSettleGraceForAt(w settleWindow, now time.Time) time.Duration {
	g := resolveSettleGrace(w.Clamped)
	if w.Clamped || w.DeadlineUnix <= 0 || isFalsy(os.Getenv(settleGraceDeadlineEnv)) {
		return g
	}
	raw := w.DeadlineUnix - now.Unix()
	left := time.Duration(raw)*time.Second - w.Granted // 收尾启动时距 deadline 的剩余
	// 收尾最晚也只能拿到「到硬取消点之前」的时间。
	allowed := left + engineSettleDrainGrace - settleGraceMargin
	if allowed >= g {
		return g // 任务还早,配置值原样生效(180s 默认不受影响)
	}
	if allowed < settleGraceMin {
		allowed = settleGraceMin // 绝不给 ≤0(harness 会把 0 读成 90s)
	}
	log.Printf("[wrapup] 收尾工具窗按剩余时间钳制:本次 run 已领 %s,距 deadline 剩 %s ⇒ "+
		"收尾启动时约剩 %s;配置窗 %s → %s(引擎在 deadline+%s 硬取消,留 %s 余量)。"+
		"未钳制会让窗口后段拿不到工具、checkpoint 被切断",
		w.Granted, time.Duration(raw)*time.Second, left, g, allowed, engineSettleDrainGrace, settleGraceMargin)
	return allowed
}

// 收尾提示词(wrap-up / settlement prompt):当 agent 因【步数耗尽(MaxTurns)】或
// 【超时(run_seconds/MaxDuration)】被终止时,SDK 的 settlement 阶段会注入这段提示,
// 让 agent 先把已识别但未写回的内容落库、再输出一句总结,避免烂尾。
//
// 每个 agent 的收尾提示词可在后台按需覆盖(存 agents.wrapup_prompt),留空则用这里的
// 内置默认。仅【提示词正文】可编辑;禁用哪些工具、收尾自身给几轮预算属代码固定策略。

// WrapupOverride, if set, returns the stored wrap-up prompt for an agent key and
// whether a non-empty one exists. Wired by the server to the agents table (like
// PromptOverride for system prompts). nil / empty → the built-in default is used.
var WrapupOverride func(agentKey string) (string, bool)

// WrapupMaxTurnsOverride, if set, returns the admin-configured turn budget for the
// wrap-up phase of an agent and whether a positive one exists. Wired to the agents
// table. nil / ≤0 → the built-in per-agent default (wrapupTurnDefaults) is used.
var WrapupMaxTurnsOverride func(agentKey string) (int, bool)

// 内置默认收尾提示词,按 agent key 索引。worker 复用历史上硬编码的 settleWrapUpPrompt
// (定义在 worker.go),planner/mainagent 各有一版;未命中的(自定义 agent)走通用兜底。
var wrapupDefaults = map[string]string{
	"worker":            settleWrapUpPrompt,
	"planner":           plannerWrapUpDefault,
	"mainagent":         mainAgentWrapUpDefault,
	"general_worker":    generalWorkerWrapUpDefault,
	"general_planner":   generalPlannerWrapUpDefault,
	"general_mainagent": generalMainAgentWrapUpDefault,
}

// wrapupTurnDefaults: 各 agent 收尾阶段【自身】的轮数预算内置默认(可被后台 >0 覆盖)。
// 均给 10 轮,保证收尾阶段有足够步数落库。未命中走 genericWrapupTurns。
var wrapupTurnDefaults = map[string]int{
	"worker":            10,
	"planner":           10,
	"mainagent":         10,
	"general_worker":    10,
	"general_planner":   10,
	"general_mainagent": 10,
}

const genericWrapupTurns = 10

// F245 (R271): F239 only ever landed on the WORKER's two prompt sets. The planner
// has report_finding too (PlannerTools 里有 t.addFinding()，工具名 report_finding），
// 所以「planner 调不了 → 补了也没用」这个豁免理由不成立。此前 planner 的收尾词
// 完全没有漏洞判定：worker 撞墙超时后一条 finding 都判定不出来，而 planner 作为
// 唯一能看到【全部】worker 输出并直接登记 finding 的角色，在收尾时同样不问那句
// 「这些证据是否已经证明了一个漏洞」。于是 R266 的 0 finding 在 planner 这一层
// 也没有任何兜底。判定必须排在第 (1) 项，理由与 worker 完全一致：收尾工具窗有限，
// 排在后面的写回最容易被 "tool execution interrupted" 挤掉。
const plannerWrapUpDefault = "你本轮规划的步数即将用尽——注意只是【这一轮】结束,系统之后仍会随态势变化再次唤醒你继续规划,并非任务终止,你无需在此收束整个规划。请把本轮已经想清楚的结论落地、别让这一轮白跑,但也【不要为了收尾硬凑意图】(本轮 0 个意图仍是完全正常的结果)：" +
	"(1) **先做漏洞判定（必答，不能跳过）**：回看你本轮经 getWorkerOutput / getWorkerTrace / listFindings / listFacts 真实看到、有可复现证据的东西（worker 的请求/响应、命令输出、日志），逐条问「这条证据是否已经证明了一个漏洞？」。**已证明的立即用 report_finding 上报**（带 evidence/PoC；多个就一次调完）；**没有就明确在心里确认「本次 0 个已确认漏洞」，继续下一步**。⚠️ 只报 worker 真实触发过、拿到可复现证据的漏洞；仅凭版本/CVE 匹配、\"看起来可注入\"、外部漏洞库推断的，严禁上报，也不要把存疑写成漏洞 —— 判定为无就不报，这是正常结果。" +
	"(2) 若已判断出【当前就该派发】的探索方向,用一次 add_intent 批量提交(想好的别憋着不发);(3) 对已被某发现/事实证明达成的目标,调 prove_goal 标记 met(别漏判);(4) 若识别出需要分步的串行利用链,用 TodoWrite 记下,便于下次唤醒接着派。做完直接结束本轮,无需输出总结文本。"

const mainAgentWrapUpDefault = "你的步数即将用尽,本次交互就要结束。不要再发起新的探索/操作。请**单独用一句话纯文本**向用户总结当前进展、关键结论,以及建议的下一步。"

const genericWrapUpDefault = "你即将因预算耗尽被终止。请先把已完成但未落库的结果写回,再**单独用一句话纯文本**总结你做了什么、得到哪些关键结论(这句会作为本次运行的结果展示)。"

// WrapupDefault returns the built-in default wrap-up prompt for an agent key —
// used by the admin UI as the "restore default" value and empty-field placeholder.
func WrapupDefault(agentKey string) string {
	if d, ok := wrapupDefaults[agentKey]; ok {
		return d
	}
	return genericWrapUpDefault
}

// WrapupTurnsDefault returns the built-in wrap-up turn budget for an agent key —
// used by the admin UI as the "0 = default N" hint.
func WrapupTurnsDefault(agentKey string) int {
	if n, ok := wrapupTurnDefaults[agentKey]; ok {
		return n
	}
	return genericWrapupTurns
}

// resolveWrapup returns the effective wrap-up prompt: the DB override (if set and
// non-empty) over the built-in default.
func resolveWrapup(agentKey string) string {
	if WrapupOverride != nil {
		if t, ok := WrapupOverride(agentKey); ok && strings.TrimSpace(t) != "" {
			return t
		}
	}
	return WrapupDefault(agentKey)
}

// resolveWrapupTurns returns the effective wrap-up turn budget: a positive DB
// override over the built-in per-agent default.
func resolveWrapupTurns(agentKey string) int {
	if WrapupMaxTurnsOverride != nil {
		if v, ok := WrapupMaxTurnsOverride(agentKey); ok && v > 0 {
			return v
		}
	}
	return WrapupTurnsDefault(agentKey)
}

// ---------- F243 (R277): 收尾期纯文本即结束整场 ⇒ 后续写回全丢 ----------
//
// 【机制】harness/query.go 的 `len(toolUses) == 0` 分支里，收尾期（settling）一律
//
//	l.finish(l.settleReason, nil, asst.Text()); return
//
// —— 只要求这一轮【没有工具调用】，不看模型停在哪一步。收尾词是按顺序列步骤的，
// 于是模型若在第 (1) 项回一句纯文本，第 (2)(3) 项的写回一起作废。
//
// 【F239 让这个风险变尖】F239 把必答的漏洞判定提到第 (1) 项。模型在 (1) 回
// 「0 个已确认漏洞，无其他内容」这种【未调工具的纯文本】时，run 立即停止，
// (2) 的 insert_assets / record_fact 全部丢失 —— 比改前更脆（改前 finding 排尾，
// 纯文本收尾只丢 finding）。F239 用「在心里确认…继续下一步」的措辞已意识到这一点，
// 但那是提示词，不是硬约束。
//
// 【修法】把"哪些工具算强制写回"交给 harness，由它在收尾期遇到"一次写回都没落地
// 的纯文本"时注入【一次】nudge 并继续（hard cap = maxSettleProseNudges，防无限
// 循环；一旦有写回成功落地，行为与改动前完全一致）。
//
// worker 的三件写回对应 F239 两套收尾词的第 (1)-(3) 项；planner 收尾词要求的
// 落库动作是 prove_goal / add_intent / TodoWrite，其中只有 prove_goal 是真正的
// 图谱写回，其余是登记簿；mainagent 收尾词**唯一期望的出口就是纯文本总结**，
// 故它必须留空 —— 否则会给它加一次毫无意义的 nudge 回合。
//
// F245 (R271) — 这里【故意不加】report_finding，尽管 planner 的收尾词现在也要求它：
// nudge 的语义是「一次写回都没落地才补一次」，一旦有任何清单内工具成功落地就
// settleWroteBack=true、不再 nudge。若把 report_finding 列进来，模型报完一条漏洞
// 就回纯文本时会被当成"已经写过"，于是 prove_goal / add_intent 那几项【不再被
// nudge 推一把】—— 那是拿 F243 的守卫去换 F245 的收益，两头都不划算。planner 的
// 收尾词在 (1) 报完 finding 后仍要求往下做 prove_goal，F243 的 nudge 正好在
// "只报了 finding 就停" 时触发。F239/F245 修的是【有没有问】，不是这个清单。
var wrapupWritebackToolsByAgent = map[string][]string{
	"worker": {"report_finding", "insert_assets", "record_fact"},
	"planner": {"prove_goal",
		"add_intent"},
	"general_worker":  {"record_deliverable", "record_fact"},
	"general_planner": {"prove_goal", "add_intent"},
}

// wrapupWritebackTools 返回某 agent 收尾期的强制写回工具清单；未配置返回 nil
// （= 关闭 nudge，行为与改动前逐字一致 —— mainagent / chat / 自定义 agent 走这条）。
func wrapupWritebackTools(agentKey string) []string {
	return wrapupWritebackToolsByAgent[agentKey]
}

// wrapupSettlement builds the settlement config for an agent's run. Prompt and the
// turn budget are admin-editable per agent; disabled tools are code-owned policy so
// a user can't edit away the "stop probing" guardrail. Resolved fresh each run
// (reads DB live), so edits apply on the next run without a restart.
func wrapupSettlement(agentKey string, disabledTools []string) *harness.Settlement {
	return &harness.Settlement{
		Prompt:        resolveWrapup(agentKey),
		DisabledTools: disabledTools,
		MaxTurns:      resolveWrapupTurns(agentKey),
		// F241: 收尾工具窗必须与轮数预算一起交给 harness，否则 harness 用
		// defaultSettleGrace=90s 而这里是 10 轮的旧错配原样保留。
		//
		// F256/R309: 此处恒传 false 是对的 —— 本函数【没有任务 deadline 上下文】。
		// 它的调用者是 chat/mainagent(无任务 deadline),以及 worker/planner 在
		// tc.DeadlineUnix<=0 时(即【没有】任务 deadline)的回落分支;一旦有 deadline,
		// 调用方必改用 wrapupSettlementForTask。故本函数永不 clamp,按非 clamped 取配置值。
		GraceBudget:    resolveSettleGrace(false),
		WritebackTools: wrapupWritebackTools(agentKey),
	}
}

// ---------- 任务级超时收尾词（见 docs/任务级超时与收尾设计.md）----------
//
// 与 per-run 收尾词是【两套】：per-run 是"你这一次 run 的预算用完了"；任务超时是
// "整个任务到点、即将结束"。语义常相反（尤其 planner：per-run 说"别停继续规划"，
// 任务超时说"到点停止规划、做最后判定"）。只给 worker/planner 配置。

// WrapupTaskTimeoutOverride / …TurnsOverride：任务超时收尾词与轮数的 DB 覆盖
// （wire 到 agents.task_timeout_wrapup_prompt / _max_turns，仅 worker/planner）。
var (
	WrapupTaskTimeoutOverride      func(agentKey string) (string, bool)
	WrapupTaskTimeoutTurnsOverride func(agentKey string) (int, bool)
)

var taskTimeoutWrapupDefaults = map[string]string{
	"worker":          workerTaskTimeoutDefault,
	"planner":         plannerTaskTimeoutDefault,
	"general_worker":  generalWorkerTaskTimeoutDefault,
	"general_planner": generalPlannerTaskTimeoutDefault,
}

// F239/R266: the adjudication is listed FIRST for the same reason as the per-run
// worker prompt (see settleWrapUpPrompt in worker.go). The no-fabrication rule is
// restated because a forced adjudication must not become a reason to invent findings.
//
// CORRECTION (R277) — the original attribution printed in the F239 report ("finding
// was structurally squeezed out of the 90s window") is NOT supported by production
// data and is retracted here. report_finding was called ZERO times after 00:47:16,
// and appears only 6 times among all "tool execution interrupted" events, against
// record_fact 755 and insert_assets 53 (whole DB: 324 / 10704 / 1346). A writeback
// that is never called was never refused: the old prompt listed it as one optional
// item among three siblings, so the defect was that nobody was ASKING the question.
// Ordering is a mitigation, not the proven root cause. What the grace mismatch did
// demonstrably squeeze was facts/assets — the opposite of the claim (R277 §4).
//
// F243 (R277 §4) — the hardening this prompt CANNOT do itself: a wrap-up turn that
// ends in PROSE ends the whole run (harness/query.go's len(toolUses)==0 && settling
// branch), so a model that answers item (1) with "0 个已确认漏洞" and no tool call
// kills items (2)(3) before they run — strictly worse than before F239, which only
// risked the finding. That is why Settlement.WritebackTools exists: the harness now
// grants ONE nudge when a wrap-up turn ends in prose without any writeback landing.
const workerTaskTimeoutDefault = "**整个任务已到达超时上限，即将结束**（不是你这次 run 的预算，是整场探索到点了）。这是最后机会，请按顺序做：" +
	"(1) **先做漏洞判定（必答）**：回看本次真实执行过、有可复现证据的东西，逐条问「是否已经证明了一个漏洞？」——已证明的立即用 report_finding 上报（带 evidence/PoC；多个就一次调完）；没有就确认「0 个已确认漏洞」。只报真实触发过、有可复现证据的；仅凭版本/CVE 匹配或\"看起来可注入\"推断的严禁上报，存疑不写成漏洞。" +
	"(2) **资产写回（必答）**：把本次已识别但还没写回的资产【用一次 insert_assets 批量提交】，不要一个资产一轮；没有就跳过。" +
	"(3) **事实写回（必答）**：把本次已识别的探索结论/事实【用一次 record_fact 批量提交】，不要分多轮；没有就跳过。" +
	"(4) 不要再启动任何新命令/探测。若 (2)(3) 的调用报错，最多重试一次就继续下一项（别把窗口耗在重试上）。(5) **最后单独用一句话纯文本**总结你在本意图上的关键结论。"

// F245 (R271): the planner's task-timeout prompt has the same gap as its per-run
// one — it demanded a goal adjudication and never asked the finding question, even
// though the planner owns report_finding. At task timeout this is the LAST chance
// to register a finding the planner (the only role that sees every worker's
// output) has evidence for but never wrote back. Listed first for the same
// mitigation reason as the worker's, and NOT because ordering is the proven root
// cause — see the CORRECTION (R277) note above: the defect is that nobody asked.
const plannerTaskTimeoutDefault = "**整个任务已到达超时上限，即将结束**（不是本轮，是整个任务终止）。这是最后机会，请按顺序做：" +
	"(1) **先做漏洞判定（必答）**：基于当前【全部】事实与发现（worker 的请求/响应、命令输出、日志），逐条问「这些证据是否已经证明了一个漏洞？」——已证明的立即用 report_finding 上报（带 evidence/PoC；多个就一次调完）；没有就确认「0 个已确认漏洞」。只报真实触发过、有可复现证据的；仅凭版本/CVE 匹配或\"看起来可注入\"推断的严禁上报，存疑不写成漏洞。" +
	"(2) 对已被证据证明达成的目标调 prove_goal 标记 met（别漏判）。**不要再生成任何新意图**（此时派意图也不会再被执行）。判定完即收束，无需输出总结文本。"

// TaskTimeoutWrapupDefault 返回某 agent 的任务超时内置默认收尾词（供后台占位/恢复默认）。
func TaskTimeoutWrapupDefault(agentKey string) string {
	return taskTimeoutWrapupDefaults[agentKey] // 未配置(mainagent/chat)返回空串
}

// resolveTaskTimeoutWrapup：DB 覆盖(非空) > 内置默认。空串表示该 agent 无任务超时词
// （非 worker/planner），此时调用方应回退 per-run 词。
func resolveTaskTimeoutWrapup(agentKey string) string {
	if WrapupTaskTimeoutOverride != nil {
		if t, ok := WrapupTaskTimeoutOverride(agentKey); ok && strings.TrimSpace(t) != "" {
			return t
		}
	}
	return TaskTimeoutWrapupDefault(agentKey)
}

func resolveTaskTimeoutTurns(agentKey string) int {
	if WrapupTaskTimeoutTurnsOverride != nil {
		if v, ok := WrapupTaskTimeoutTurnsOverride(agentKey); ok && v > 0 {
			return v
		}
	}
	return resolveWrapupTurns(agentKey) // 默认沿用 per-run 轮数
}

// wrapupSettlementForTask builds settlement for a worker/planner run that is aware
// of the task deadline. See §5 of the design doc:
//   - clamped=true  → 本次 run 被任务 deadline 夹逼：因 Timeout 收尾=任务到点→任务超时词；
//     因 MaxTurns 收尾=夹逼窗口内步数先耗尽、任务还剩几分钟→回落 per-run 词。
//   - clamped=false → 任务还早：两种 reason 都用 per-run 词（即退化为 wrapupSettlement）。
//
// F258: w 携带任务 deadline 与本次 run 实际领到的预算,让窗口按【收尾启动那一刻】的
// 剩余时间复核,补上 clamped=false 但 deadline 已近的缺口。无 deadline 时与旧行为一致;
// clamped=true 时与 F256 的 resolveSettleGrace(true) 完全等价。
//
// 交给 harness 的 PromptByReason 在收尾时按【实际】reason 现场挑，无 build 时错配。
func wrapupSettlementForTask(agentKey string, disabledTools []string, w settleWindow) *harness.Settlement {
	perRun := resolveWrapup(agentKey)
	clamped := w.Clamped
	st := &harness.Settlement{
		Prompt:        perRun, // 兜底(也是非 clamped 时两种 reason 的取值)
		DisabledTools: disabledTools,
		MaxTurns:      resolveWrapupTurns(agentKey),
		// F256/R309: 传 clamped,不是字面量 false。任务 deadline 夹逼本 run 时引擎在
		// deadline+90s 硬 cancel 整条 exec ctx,给 180s 会让后半段拿不到工具 —— 收尾被
		// 切断在 checkpoint 中途,正是 F241 想避免的超时回归。旧代码只在【配置了】
		// task_timeout_wrapup_prompt 时才于下方修正,于是没配置的 agent 静默保留未钳窗口。
		// F258: 再用 settleWindow 复核【收尾启动那一刻】的剩余时间(见 resolveSettleGraceFor)。
		GraceBudget: resolveSettleGraceFor(w),
		// F243: 收尾词按顺序列写回，但 harness 的"纯文本即结束"不看停在哪一步。
		// 声明本 agent 的强制写回工具，让 harness 在"一次写回都没落地就纯文本"
		// 时给一次 nudge（上限 1 次，见 harness/query.go maxSettleProseNudges）。
		WritebackTools: wrapupWritebackTools(agentKey),
	}
	if clamped {
		if tt := resolveTaskTimeoutWrapup(agentKey); tt != "" {
			st.PromptByReason = map[harness.TerminalReason]string{
				harness.ReasonTimeout:  tt,     // 任务到点
				harness.ReasonMaxTurns: perRun, // 步数先耗尽、任务还剩时间
			}
			st.MaxTurns = resolveTaskTimeoutTurns(agentKey)
			// F256/R309: GraceBudget 已在上面按 clamped 无条件钳好,这里【不再】重设。
			// 原来那句赋值嵌在 if tt != "" 内,使钳制取决于"有没有配置任务超时词" ——
			// 没配置的 agent(clamped=true)因此拿到未钳的 180s 窗,越过 deadline+90s
			// 的硬取消点。
		}
	}
	return st
}
