package agent

// =============================================================================
// F214 / R198 缺口 2 · noThinking 学习事件
//
// R198 原文：
//	「remembering、noThinking、thinking、safedial、quota 全为 0，因此
//	  『首次被拒即记住』是否生效不可验证」
//
// F214 核实结论（诚实口径）：
//   1. `rememberThinkingRejected` 在 HEAD 651f60c（第十七批）**已经有日志**了。
//   2. b18 里 remembering=0，原因是那次运行的 compaction 失败是
//      `status 400: Inappropriate input/output rejected for security reasons`
//      —— 不是 thinking 模式被拒 —— 所以根本没触发这个分支。属于「没有事件」，
//      不属于「有事件没日志」。
//   3. 但原来那行日志**只说了记住了谁，没说什么被拒**：没有 provider 被拒的原因
//      与错误形状，排障时无法判断这次「学习」是否学对了。这才是真实的缺口。
//
// 因此修复方式是把被拒的**理由**补进那一行（而不是再加一行），保持「同一个上游
// 只记一次」的天然幂等 —— 幂等由 compaction.go 里 `if !c.noThinking[key]` 在
// c.mu 内的既有守卫保证，本文件不再引入第二份账本。
// =============================================================================

// truncateForLog 把 provider 正文压到上限，避免一行日志被长 body 撑爆。
func truncateForLog(s string, max int) string {
	if max <= 0 {
		return s
	}
	if len(s) <= max {
		return s
	}
	return s[:max] + "…"
}