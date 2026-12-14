package server

import (
	"log"
	"sync"
	"time"

	"github.com/Autumn-27/norma/llm"
)

// =============================================================================
// F214 / R198 · 任务层可观测性缺口
//
// R198 核实（ARTEX/data/startup-b18.log）：
//	task-llm 126 行，全部含「失败」，成功/完成 0 行
//	→ 成功的 task-llm 调用完全不记日志，无法从日志判断「到底成功了多少」；
//	  只有 llm_usage 表是单次调用级，不是 task 链级。
//
// 这个文件只负责**记日志**，不改任何重试/分类语义。防刷屏是这里的首要约束：
// 成功次数远大于失败次数（b18 的 126 次失败对应的是上千次成功），所以成功日志
// 采用三级策略（见 logTaskLLMSuccess），且所有去重表都有硬上限。
// =============================================================================

const (
	// f214MaxLedgerKeys 给两张去重表共同的硬上限，防止长期运行时无界增长
	// （provider 集合实际只有个位数，这个上限只是防御）。
	f214MaxLedgerKeys = 4096
)

// f214SuccessSampleEvery 是普通成功的汇总采样间隔：既非首次成功、也非重试/
// 故障转移后成功的那些成功，每 N 次汇总记一行。取值依据：b18 一次运行约两次
// 成功/秒的峰值，500 次约合每几分钟一行，足以回答「还在成功吗」，又不会淹没
// 失败行。以变量形式暴露，便于测试把间隔缩小到可枚举的范围（与
// sameProviderRetryBackoff 的做法一致）。
var f214SuccessSampleEvery = 500

// taskLLMSuccessLedger 是成功日志的防刷屏账本。
//
// 只记录「已经为这个 (task, provider) 记过首次成功」以及其后被抑制的成功次数，
// 因此内存占用是 task×provider 的数量级，而不是调用次数。
type taskLLMSuccessLedger struct {
	mu          sync.Mutex
	firstLogged map[string]bool
	suppressed  map[string]int64
}

var f214Success = &taskLLMSuccessLedger{
	firstLogged: map[string]bool{},
	suppressed:  map[string]int64{},
}

// f214ProviderKey 取这次调用落在哪个上游上，用于日志与去重。
//
// 优先用 guardScope（bound:<id> / global:<model> / profile:<id>），它就是进程内
// 重试 streak 的键，语义上正好是「同一个上游」。它为空时退回 guardKey 的计算结果
// 或类型名，保证日志里永远有可辨认的 provider。
func f214ProviderKey(guardKey string, selection taskLLMSelection) string {
	if guardKey != "" {
		return guardKey
	}
	if selection.guardScope != "" {
		return selection.guardScope
	}
	if selection.profileID != 0 {
		return "profile:" + f214Itoa(selection.profileID)
	}
	return "unknown"
}

// f214Itoa 是 strconv 的极简替代，避免在本文件引入额外 import。
//
// ⚠️ 名字必须带 f214 前缀：package server 的 _test.go 文件与本文件共享同一个
// 命名空间，server/f111_assets_batch_test.go 已经定义了 `itoa(int)`。
// 用裸名字会让 `go test ./server/` 直接 build failed（go build 仍然通过，
// 因为冲突只发生在 test 构建里）—— F214 第一版正是这么炸的。
func f214Itoa(v int64) string {
	if v == 0 {
		return "0"
	}
	var buf [20]byte
	i := len(buf)
	neg := v < 0
	if neg {
		v = -v
	}
	for v > 0 {
		i--
		buf[i] = byte('0' + v%10)
		v /= 10
	}
	if neg {
		i--
		buf[i] = '-'
	}
	return string(buf[i:])
}

// logTaskLLMSuccess 记一行「task-llm 成功」。
//
// R198 缺口 1：成功的 task-llm 调用此前**完全没有日志**，日志里只能看到失败，
// 于是「成功率」这个最基本的健康指标在生产上不可得。
//
// 防刷屏（这是本修复的最大风险）——三级策略，按信息价值从高到低：
//  1. priorFailures > 0：故障转移后成功。**必记**。这是「换 profile 真的救回来了」
//     的唯一证据，而且它天然被失败次数限流（一次成功最多一行）。
//  2. attempt > 0：同 provider 重试后成功。**必记**。它把「瞬时抖动」和「真死了」
//     区分开，同样被重试次数限流。
//  3. 其余普通成功：只记该 (task, provider) 的**首次**，之后每 f214SuccessSampleEvery
//     次汇总记一行，其余静默计数。
//
// 因此正常稳定运行时日志量 = 每 (task,provider) 一行首成功 + 每 500 次一行汇总，
// 而任何一次「从失败中恢复」都不会被采样丢掉。
func logTaskLLMSuccess(taskID, provider string, attempts, priorFailures int, elapsed time.Duration) {
	key := taskID + "|" + provider

	var reason string
	switch {
	case priorFailures > 0:
		reason = "故障转移后成功"
	case attempts > 1:
		reason = "同 provider 重试后成功"
	}

	f214Success.mu.Lock()
	var sampled int64
	var emit bool
	switch {
	case reason != "":
		emit = true
		f214Success.firstLogged[key] = true
	default:
		if !f214Success.firstLogged[key] {
			f214Success.firstLogged[key] = true
			emit = true
			reason = "首次成功"
		} else {
			f214Success.suppressed[key]++
			sampled = f214Success.suppressed[key]
			// every 在这里取一次快照：测试可以把它调小，但绝不可能是 0
			// （0 会让取模恒为真，等于关掉采样）。
			every := int64(f214SuccessSampleEvery)
			if every <= 0 {
				every = 1
			}
			emit = sampled%every == 0
		}
	}
	// 硬上限：只在超限时清理，避免热路径每次都判断容量。
	if len(f214Success.firstLogged) > f214MaxLedgerKeys {
		f214Success.firstLogged = map[string]bool{}
		f214Success.suppressed = map[string]int64{}
	}
	f214Success.mu.Unlock()

	if !emit {
		return
	}
	if reason == "" {
		log.Printf("[task-llm] task %s 成功(汇总) provider=%s 本次调用 attempt=%d 耗时=%v 累计已抑制成功=%d 次(每 %d 次汇总一行)",
			taskID, provider, attempts, elapsed.Round(time.Millisecond), sampled, f214SuccessSampleEvery)
		return
	}
	log.Printf("[task-llm] task %s 成功【%s】provider=%s attempt=%d 故障转移前失败段数=%d 耗时=%v",
		taskID, reason, provider, attempts, priorFailures, elapsed.Round(time.Millisecond))
}

// forbiddenLedger 是 403 分类日志的去重账本（R198 缺口 3）。
//
// R198：「status 403 只记录上游状态码，未记录触发请求与正文分类；ClassifyForbidden
// 在 B18 出现 0 行」。也就是说日志里能看到 403，但看不到**它被判成什么**，因此
// 「403 到底有没有被误判成永久」在生产上不可复核。
//
// 去重口径按任务要求：同一个 provider+分类组合只记一次。裸 403（unknown）也算一个
// 组合，因为「保守不判永久」这条路径同样需要证据。
type forbiddenLedger struct {
	mu   sync.Mutex
	seen map[string]bool
}

var f214Forbidden = &forbiddenLedger{seen: map[string]bool{}}

// logForbiddenClassification 在 403 被分类时记一行（每个 provider+分类组合只一次）。
//
// 非 403 的错误（包括 429/5xx）在这里直接返回：它们不走三分类，记下来只会制造噪音。
func logForbiddenClassification(provider string, err error) {
	if err == nil || provider == "" {
		provider = "unknown"
	}
	if err == nil {
		return
	}
	detail := llm.ClassifyForbiddenDetail(err)
	if detail.Status != 403 {
		return
	}
	key := provider + "|" + detail.Kind.String()

	f214Forbidden.mu.Lock()
	if f214Forbidden.seen[key] {
		f214Forbidden.mu.Unlock()
		return
	}
	f214Forbidden.seen[key] = true
	if len(f214Forbidden.seen) > f214MaxLedgerKeys {
		f214Forbidden.seen = map[string]bool{key: true}
	}
	f214Forbidden.mu.Unlock()

	matched := detail.Matched
	if matched == "" {
		matched = "-"
	}
	log.Printf("[403-classify] provider=%s status=403 classified=%s matched_keyword=%q "+
		"(transient=可重试/permanent=不重试并可能熔断/conservative=裸403不判永久)",
		provider, detail.Kind.String(), matched)
}
