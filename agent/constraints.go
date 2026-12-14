package agent

import (
	"errors"
	"fmt"
	"strings"

	"github.com/Autumn-27/artex/db"
)

// errConstraintReadAccounted 表示这次约束读【没有成功，但失败已由共享守卫记账】，
// 调用方仍然必须注入 constraintUnavailableNotice（业务语义不变：读不到约束 ≠ 没有
// 约束，模型必须被告知），但**不必再打一行 [constraints]**。
//
// F368 的两条来源都归到这里：
//   - 前置拦截：退避窗口内干脆不发起查询（省一次握手，且结果必然失败）；
//   - 后置归类：确实查了、失败是连接类，db.NotePGError 已把这次失败计入状态机。
//
// 非连接类失败（语法/权限/死锁…）**不**归到这里：它们必须逐次可见，否则一个真实
// 的查询缺陷会被"退避"这个词掩盖 —— 那正是 F270 刻意不碰的边界。
var errConstraintReadAccounted = errors.New("constraint read unavailable (已由 DB 退避守卫记账)")

// constraintReadAlreadyAccounted 报告这次约束读失败是否已由守卫记账、调用方应否
// 跳过自己那行日志。
func constraintReadAlreadyAccounted(err error) bool {
	return errors.Is(err, errConstraintReadAccounted)
}

// constraintBlock renders this task's operation constraints (task_constraints) as a
// high-priority block appended to the planner/worker system prompt. allow/deny are
// grouped; empty string when there are no constraints (or ts is nil). The framing
// deliberately puts these ABOVE the exploration/expansion heuristics so a declared
// boundary wins the tug-of-war against "chase another entry surface".
//
// It returns an error alongside the block so a store failure is never silently
// indistinguishable from "this task declares no constraints" — for an allow/deny
// boundary, silently dropping the block would let the model act unbounded. Callers
// must degrade LOUDLY: log the failure and inject constraintUnavailableNotice
// instead of nothing (see planner.Plan / Worker.Run).
func constraintBlock(ts *db.ExplorationStore) (string, error) {
	if ts == nil {
		return "", nil
	}
	// F368: 前置拦截。退避窗口内这次读必然失败；失败的处理（注入告警块而不是约束
	// 清单）与"跳过不读"完全相同，所以尝试连接是纯成本：一次握手 + 一行日志。
	// 生产实测 90 秒停机里 [constraints] 打了 49 行（48 worker + 1 planner 每轮各一）。
	if !db.ConnAvailable() {
		return "", errConstraintReadAccounted
	}
	rows, err := ts.ListConstraints()
	if err != nil {
		// F368: 连接类失败由守卫归类并计数，调用方不再逐次打印；非连接类照旧必打。
		if db.NotePGError(err) {
			return "", errConstraintReadAccounted
		}
		return "", fmt.Errorf("list constraints: %w", err)
	}
	// F373-SQL-OK: 这行 NotePGSuccess 只有在【真发起了 SQL】之后才可能到达。
	// 判据（三段，缺一不可）：
	//   ① 上面的前置拦截 `if !db.ConnAvailable()` 已排除"跳过不读"的短路 ——
	//      那条路径直接 return，永远走不到这里；
	//   ② ts.ListConstraints() 是无缓存直查（db/constraints.go:48，函数体只有
	//      一次 s.db.Query，没有 sync.Map / snapshot / memo 快路径）—— 所以
	//      err==nil 当且仅当这次 Query 在 PG 上成功了；
	//   ③ 返回 nil 的那个错误分支已经在上面 return 掉了。
	// ⇒ 此处 err==nil 等价于"真的连上了 PG"，是合法的恢复信号。
	// 反面（F291 的形状）：若有人将来给 ListConstraints 加进程内缓存，①仍成立、
	// ②会被破坏，这行就变成"缓存命中被读成 PG 恢复"。db.TestF373ReadPathsStillUncached
	// 钉住②：给这三个读函数加缓存会让那个用例变红，而不是让生产悄悄退避失灵。
	db.NotePGSuccess()
	if len(rows) == 0 {
		return "", nil
	}
	var allow, deny []string
	for _, c := range rows {
		text := strings.TrimSpace(c.Text)
		if text == "" {
			continue
		}
		if c.Kind == "allow" {
			allow = append(allow, "- "+text)
		} else {
			deny = append(deny, "- "+text)
		}
	}
	if len(allow) == 0 && len(deny) == 0 {
		return "", nil
	}
	var b strings.Builder
	b.WriteString("\n\n【操作约束（最高优先级，凌驾于下方一切探索/拓面启发式；每生成一条意图、每执行一个动作前都必须先自检是否违反，违反即不得进行）】：")
	if len(allow) > 0 {
		b.WriteString("\n允许的操作：\n")
		b.WriteString(strings.Join(allow, "\n"))
	}
	if len(deny) > 0 {
		b.WriteString("\n禁止的操作：\n")
		b.WriteString(strings.Join(deny, "\n"))
	}
	b.WriteString("\n（发现约束之外的新目标/新端口/新主机，不等于获得授权：除非它落在上述允许范围内，否则记为 out-of-scope 事实并跳过，不得为其派生意图或执行动作。）")
	return b.String(), nil
}

// constraintUnavailableNotice replaces the constraint block when the store read
// FAILED. It is deliberately in-prompt and alarming: with the allow/deny boundary
// unreadable we cannot prove any operation is permitted, so the model must treat
// itself as unbounded-and-unauthorized rather than silently unconstrained. The
// round is not aborted — a transient DB error should not stall a running task —
// but the failure is now visible to both the model and the log.
const constraintUnavailableNotice = "\n\n【⚠️ 操作约束读取失败（本轮未注入约束清单）】：系统未能从数据库读到本任务的操作约束（allow/deny 规则），因此本轮**无法确认哪些操作被允许**。在约束可读之前：①停止发起任何【可能越界】的动作（新目标/新端口/新主机、破坏性操作、凭据外发）；②只做已在图中有明确授权依据、且不扩大影响面的动作；③若本轮无需越界动作，可继续既有范围内的推进；④在结论里显式说明\"约束读取失败\"，不要假定\"没有约束\"。"
