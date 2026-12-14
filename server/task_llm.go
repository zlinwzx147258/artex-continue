package server

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"iter"
	"log"
	"math/rand/v2"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/Autumn-27/artex/agent"
	"github.com/Autumn-27/artex/db"
	"github.com/Autumn-27/artex/llmrec"
	"github.com/Autumn-27/norma/llm"
	"github.com/Autumn-27/norma/transcript"
)

type taskAgentBundle struct {
	runtime        *taskLLMRuntime // goal decomposition runtime
	plannerRuntime *taskLLMRuntime
	workerRuntime  *taskLLMRuntime
	mainRuntime    *taskLLMRuntime
	pl             *agent.Planner
	wk             *agent.Worker
	main           *agent.MainAgent
}

type llmAuditProfile struct {
	ID     int64  `json:"id"`
	Name   string `json:"name"`
	Format string `json:"format"`
	Model  string `json:"model"`
}

type llmTransitionAudit struct {
	Mode     string           `json:"mode"` // automatic | manual | exhausted
	Reason   string           `json:"reason"`
	Previous *llmAuditProfile `json:"previous,omitempty"`
	Next     *llmAuditProfile `json:"next,omitempty"`
}

type llmActivityMetadata struct {
	LLMTransition llmTransitionAudit `json:"llm_transition"`
}

type taskLLMRuntime struct {
	s        *Server
	taskID   string
	agentKey string
}

type taskLLMError struct {
	taskID         string
	chainExhausted bool
	cause          error
}

func (e *taskLLMError) Error() string {
	if e.chainExhausted {
		return fmt.Sprintf("task %s LLM profile chain exhausted: %v", e.taskID, e.cause)
	}
	return e.cause.Error()
}

func (e *taskLLMError) Unwrap() error { return e.cause }

func isTaskLLMRuntimeError(err error) bool {
	var target *taskLLMError
	return errors.As(err, &target)
}

func isTaskLLMChainExhausted(err error) bool {
	var target *taskLLMError
	return errors.As(err, &target) && target.chainExhausted
}

// isQuotaExhaustedError is intentionally strict. A generic 429, auth error,
// network failure, or 5xx does not rotate providers; the response must explicitly
// identify quota, credits, billing balance, or payment exhaustion.
func isQuotaExhaustedError(err error) bool {
	return err != nil && agent.IsQuotaExhaustedMessage(err.Error())
}

type taskLLMSelection struct {
	task      *Task
	profileID int64
	revision  int64
	provider  llm.Provider
	// guardScope is the identity used to key the shared retry streak. Set by
	// current() to the bound profile id (or the global model identity) for paths
	// that leave profileID 0; empty means "derive it in taskLLMGuardKey".
	// R169: without it every binding/global provider shared one %T-derived key.
	guardScope string
	// retry 是这次选中的配置解析出来的重试参数(profile 覆盖 → 全局策略 → 内置默认)。
	// 同 provider 安全窗口重试按它走,所以换了 profile 就换一套重试节奏。
	retry agent.RetryConfig
	// borrowed marks a selection whose profile is NOT a member of the task's
	// persisted chain: an exhausted single-member chain borrowed a global pool
	// member for this call (R217, see task_llm_starve.go). The field exists so the
	// exhaustion path can tell "this failure belongs to a chain row" apart from
	// "this failure belongs to a borrowed profile, which has no chain row at all".
	borrowed bool
}

type taskLLMStreamHooks struct {
	current    func() (taskLLMSelection, error)
	exhaust    func(taskLLMSelection, error) (db.TaskLLMTransition, error)
	transition func(taskLLMSelection, db.TaskLLMTransition, error)
	// borrowedFail records a quota failure of a selection that BORROWED a global
	// pool member rather than running on a chain row (R217, task_llm_starve.go).
	// exhaust cannot handle this case: a borrowed profile has no
	// task_llm_profiles row, so the mark-and-advance transaction finds nothing to
	// advance and writes nothing. The breaker record is what makes the next
	// current() call choose a different member instead of re-borrowing the dead
	// one forever. Nil = no borrowed selections can occur.
	borrowedFail func(taskLLMSelection, error)
	// guard bounds the same-provider retry layer ACROSS calls, and may be nil
	// (unbounded, the historical behaviour). The per-call attempt counter only
	// caps one request; a task with N concurrent workers each burning their own
	// full budget multiplies it by N, which is what turned one dead provider into
	// a 750ms flood (F197/R161). See retryBudget.
	guard retryGuard
	// guardKey names the provider this attempt ran on, so the shared streak is
	// per-provider. Nil = no cross-call bounding.
	guardKey func(taskLLMSelection) string
	// circuit is the F251 breaker gate (llm_circuit.go). Every field may be nil,
	// and a nil hook set is exactly the pre-F251 behaviour: the ladder replays up
	// to `retries` times, never consults the breaker, and surfaces the error.
	circuit taskLLMCircuitHooks
	// gateCtx wraps the request context with the F251 establishment-retry gate. Nil
	// = the original context, i.e. the SDK retries its full budget as before.
	gateCtx func(context.Context, taskLLMSelection) context.Context
}

// gate is the nil-tolerant form of gateCtx. A test harness that builds a bare
// taskLLMStreamHooks keeps the ungated context — the pre-F251 behaviour exactly,
// which is what the F197/F204 cases depend on.
func (h taskLLMStreamHooks) gate(ctx context.Context, sel taskLLMSelection) context.Context {
	if h.gateCtx == nil {
		return ctx
	}
	return h.gateCtx(ctx, sel)
}

// current resolves the provider this role runs on, by precedence:
// Agent 绑定 → 任务 LLM 配置链 → 全局/环境配置。
// 绑定优先于任务链：某个角色被显式指定了模型，就一直跑在那个模型上；绑定不存在或
// 构建失败时才降级到任务链，任务链为空时再降级到全局配置。
// 返回的 profile id 只有走任务链时才非零 —— streamTaskLLM 以此判断额度错误是否
// 应该推进任务的故障转移状态（绑定/全局路径不改任务链状态，沿用既有语义）。
func (r *taskLLMRuntime) current() (taskLLMSelection, error) {
	taskNum, err := parseTaskID(r.taskID)
	if err != nil {
		return taskLLMSelection{}, err
	}
	pt, err := r.s.m.pg.GetTask(taskNum)
	if err != nil {
		return taskLLMSelection{}, err
	}
	if pt == nil {
		return taskLLMSelection{}, fmt.Errorf("task %s not found", r.taskID)
	}
	r.s.syncTaskLLMState(pt)
	t, _ := r.s.m.Task(r.taskID)
	sel := taskLLMSelection{task: t, revision: pt.LLMChainRevision}
	if prov, cfg, ok := r.s.agentBindingProvider(r.agentKey); ok {
		sel.provider, sel.retry = prov, cfg.Retry
		// R169: key by the bound profile, not by the wrapper's concrete type, so a
		// dead binding cannot stop retries for a different healthy binding.
		if id := r.s.effectiveProfileForAgent(r.agentKey, nil); id != nil {
			sel.guardScope = "bound:" + strconv.FormatInt(*id, 10)
		}
		return sel, nil
	}
	if len(pt.LLMProfileIDs) > 0 {
		if pt.ActiveLLMProfileID == nil {
			// R217: the chain is exhausted. For a chain of ONE member the hard stop
			// below is the whole problem — there is no next entry to advance to, so
			// the task idles forever. Borrowing a global pool member is consulted
			// only here, only while disabled chains stay disabled, and it writes
			// nothing: the marker is left in place, so this branch keeps being
			// taken (and keeps being answered the same way) until the configured
			// profile is usable again.
			//
			// For a chain of TWO OR MORE members this returns ok=false and the
			// historical hard stop stands unchanged: such a chain had its own
			// failover and reaching the end really does mean every configured
			// candidate is dead.
			if borrowed, ok := r.s.borrowExhaustedSelection(sel, borrowedStateOf(pt)); ok {
				borrowed.revision = sel.revision
				return borrowed, nil
			}
			return sel, &taskLLMError{taskID: r.taskID, chainExhausted: true, cause: errors.New("all selected profiles are quota exhausted")}
		}
		sel.profileID = *pt.ActiveLLMProfileID
		prov, cfg, ok := r.s.providerForProfile(sel.profileID)
		if !ok {
			return sel, fmt.Errorf("LLM profile #%d is missing or invalid", sel.profileID)
		}
		sel.provider, sel.retry = prov, cfg.Retry
		return sel, nil
	}
	prov, cfg, ok := r.s.globalProvider()
	if !ok {
		return sel, fmt.Errorf("task %s has no available fallback LLM provider", r.taskID)
	}
	sel.provider, sel.retry = prov, cfg.Retry
	// R169: the global path deserves its own key too. Two deployments can run the
	// same wrapper type over different models, so scope by the resolved model.
	if cfg.Model != "" {
		sel.guardScope = "global:" + cfg.Model
	}
	return sel, nil
}

// activeCfg resolves the task's currently-active LLM config, mirroring current()'s
// source precedence (agent binding → active chain profile → global). Read-only and
// best-effort: ok=false when nothing resolves, leaving the per-setting fallback to
// the caller. If failover switches profiles, the change takes effect on the next
// agent run (a fresh Session is built per run in captureRun).
func (r *taskLLMRuntime) activeCfg() (agent.Config, bool) {
	taskNum, err := parseTaskID(r.taskID)
	if err != nil {
		return agent.Config{}, false
	}
	pt, err := r.s.m.pg.GetTask(taskNum)
	if err != nil || pt == nil {
		return agent.Config{}, false
	}
	if _, cfg, ok := r.s.agentBindingProvider(r.agentKey); ok {
		return cfg, true
	}
	if len(pt.LLMProfileIDs) > 0 && pt.ActiveLLMProfileID != nil {
		if _, cfg, ok := r.s.providerForProfile(*pt.ActiveLLMProfileID); ok {
			return cfg, true
		}
	}
	if _, cfg, ok := r.s.globalProvider(); ok {
		return cfg, true
	}
	return agent.Config{}, false
}

// nonStreaming reports whether the task's currently-active LLM source is set to
// non-streaming. Unresolvable → streaming (false), the safe default.
func (r *taskLLMRuntime) nonStreaming() bool {
	cfg, ok := r.activeCfg()
	return ok && !cfg.Stream
}

// maxTokens returns the currently-active source's per-reply output cap.
// Unresolvable → 0, i.e. send no cap, matching the pre-setting behaviour.
func (r *taskLLMRuntime) maxTokens() int {
	cfg, _ := r.activeCfg() // 未解析出配置时是零值 0
	return cfg.MaxTokens
}

func parseTaskID(id string) (int64, error) {
	n, err := strconv.ParseInt(id, 10, 64)
	if err != nil || n <= 0 {
		return 0, fmt.Errorf("invalid task id %q", id)
	}
	return n, nil
}

// streamHooks builds the failover/exhaustion callbacks shared by Stream and
// Complete: how to read the current profile selection, how to mark it quota
// exhausted, and how to emit a failover transition.
func (r *taskLLMRuntime) streamHooks() taskLLMStreamHooks {
	return taskLLMStreamHooks{
		current: r.current,
		exhaust: func(selection taskLLMSelection, cause error) (db.TaskLLMTransition, error) {
			taskNum, _ := parseTaskID(r.taskID)
			transition, err := r.s.m.pg.MarkTaskLLMProfileQuotaExhaustedAtRevision(taskNum, selection.profileID, selection.revision, cause.Error())
			if err != nil {
				return transition, err
			}
			if pt, getErr := r.s.m.pg.GetTask(taskNum); getErr == nil && pt != nil {
				r.s.syncTaskLLMState(pt)
			}
			return transition, nil
		},
		transition: func(selection taskLLMSelection, transition db.TaskLLMTransition, cause error) {
			r.s.emitTaskLLMTransition(selection.task, transition, cause)
		},
		// Bound the same-provider retry layer across the task's concurrent agents,
		// so N workers cannot each spend the full per-call budget against the same
		// dead provider (F197/R161: 15 workers × 20 attempts × 750ms of one task
		// flooding an already-refusing account).
		guard:    r.s.retryGuard(),
		guardKey: taskLLMGuardKey,
		// F251/R310: the breaker gate over the existing llmHealth registry. Wiring
		// it here (rather than in each call site) keeps streamTaskLLM and
		// completeTaskLLM on one decision, and leaves the F197/F204 test harnesses
		// (which build a bare taskLLMStreamHooks) on the pre-F251 path exactly.
		circuit: taskLLMCircuitHooks{
			note: func(sel taskLLMSelection, cause error) bool { return r.s.noteAttemptFailure(sel, cause) },
			open: func(sel taskLLMSelection) bool { return r.s.circuitOpen(sel.profileID) },
			pass: func(sel taskLLMSelection) { r.s.circuitPass(sel) },
			failover: func(sel taskLLMSelection) (taskLLMSelection, bool) {
				// F262/R317: pass the LOOKUP, not its value. circuitFailover only
				// consults the chain once the breaker is actually open, so a healthy
				// call costs zero extra SQL; writing `r.chainState()` here made the
				// argument eager and put GetTask (4 round-trips) on every LLM call.
				return r.s.circuitFailover(sel, r.chainState)
			},
			// F260: pacing turns a throttle into "wait and re-dial the SAME
			// provider", so how long to wait is part of the same decision.
			backoff: func(bo func(int) time.Duration, attempt int, cause error) time.Duration {
				return r.s.circuitWait(bo, attempt, cause)
			},
		},
		// The SDK establishment-retry gate rides on the request context, so it is
		// wired on the OUTER hooks (the two loop functions) rather than inside the
		// circuit hook set.
		gateCtx: func(ctx context.Context, sel taskLLMSelection) context.Context {
			return r.s.gateContext(ctx, sel)
		},
		borrowedFail: func(selection taskLLMSelection, cause error) {
			r.s.noteBorrowedFailure(selection.profileID, cause)
		},
	}
}

// chainState reads the task's persisted chain for the breaker failover's
// preference order. Best-effort and read-only: an unreadable task yields the zero
// state, which selects the R217 borrow shape (single-member / no candidates) rather
// than failing the call.
//
// Cost: GetTask is four SQL round-trips (the task row plus hydrateTaskContext's
// three). This is why it is handed to circuitFailover as a FUNCTION and only
// invoked once the breaker is open (F262/R317) — never on a healthy call.
func (r *taskLLMRuntime) chainState() taskLLMState {
	taskNum, err := parseTaskID(r.taskID)
	if err != nil {
		return taskLLMState{}
	}
	pt, err := r.s.m.pg.GetTask(taskNum)
	if err != nil || pt == nil {
		return taskLLMState{}
	}
	return borrowedStateOf(pt)
}

// sameProviderSharedFailures is how many consecutive transient failures one
// provider may accumulate across EVERY caller in the process before the
// same-provider retry layer stops and hands the request to failover. It is
// deliberately the same order as the per-call ceiling (20): a single request
// still gets its full ladder, but a fleet of workers cannot multiply it.
const sameProviderSharedFailures = 20

// retryGuard returns the process-wide streak guard. A nil receiver chain (tests,
// servers built without a manager) yields a zero guard, which never bounds
// retries — preserving the pre-F197 behaviour exactly where no Server exists.
func (s *Server) retryGuard() retryGuard {
	if s == nil || s.retryBreaker == nil {
		return retryGuard{}
	}
	return retryGuard{
		trip: sameProviderSharedFailures,
		fail: s.retryBreaker.fail,
		pass: s.retryBreaker.pass,
	}
}

// taskLLMGuardKey scopes the shared streak to one provider selection, so a dead
// profile cannot suppress retries on a healthy one. Binding/global selections
// (profileID 0) are keyed by identity resolved in current() — the bound profile
// id, or the global model — because those paths never touch task failover state
// and must not share a budget with a task chain entry.
//
// R169: this used to fall back to fmt.Sprintf("provider:%T"). %T is the CONCRETE
// TYPE, and every provider on the binding/global path is wrapped in the same
// wrapper stack (*llmrec.Recorder over *sidequestion.boundProvider), so two
// DIFFERENT LLM profiles produced the IDENTICAL key. That inverted the F197 fix:
// one dead bound profile tripped the shared streak and stopped the same-provider
// retries for every other bound profile in the process — exactly the "dead
// profile poisons a healthy one" failure this registry exists to prevent.
// guardScope is therefore filled in by current(); the %T/%p fallback below only
// covers selections built outside it (tests), where pointer identity still
// distinguishes instances.
func taskLLMGuardKey(selection taskLLMSelection) string {
	if selection.guardScope != "" {
		return selection.guardScope
	}
	if selection.profileID != 0 {
		return "profile:" + strconv.FormatInt(selection.profileID, 10)
	}
	if selection.provider == nil {
		return ""
	}
	return fmt.Sprintf("provider:%T/%p", selection.provider, selection.provider)
}

func (r *taskLLMRuntime) Stream(ctx context.Context, req llm.CompletionRequest) iter.Seq2[llm.StreamEvent, error] {
	ctx = llmrec.WithTaskID(ctx, r.taskID)
	return streamTaskLLM(ctx, r.taskID, req, r.streamHooks())
}

// Complete is the non-streaming counterpart of Stream. A non-streaming call is
// atomic — it never delivers partial output — so every failure is safe to retry
// on the same provider or fail over to the next profile without risking
// duplicated model output or tool execution (the "committed" bookkeeping the
// streaming path needs is unnecessary here).
func (r *taskLLMRuntime) Complete(ctx context.Context, req llm.CompletionRequest) (llm.Message, string, llm.Usage, error) {
	ctx = llmrec.WithTaskID(ctx, r.taskID)
	return completeTaskLLM(ctx, r.taskID, req, r.streamHooks())
}

func completeTaskLLM(ctx context.Context, taskID string, req llm.CompletionRequest, hooks taskLLMStreamHooks) (llm.Message, string, llm.Usage, error) {
	// F214/R198 缺口 1：成功路径此前完全没有日志。这里只收集记日志需要的三个量
	// （实际 attempt 数、故障转移前失败段数、总耗时），不参与任何重试决策。
	started := time.Now()
	attempts, priorFailures := 0, 0
	var (
		selection     taskLLMSelection
		haveSelection bool
	)
	for {
		if !haveSelection {
			var err error
			selection, err = hooks.current()
			if err != nil {
				return llm.Message{}, "", llm.Usage{}, err
			}
			// F251/R310: 该 profile 正在熔断冷却中 → 本次调用立刻换到另一个可用 profile，
			// 而不是先把它重放 20 次再把错误抛给上层。替换只发生在「本次调用还没向调用方
			// 交付任何东西」时，所以换模型重放不会重复输出或重复工具副作用。
			// 不写任何持久状态（不改 profile 行、不改游标、不改配置），冷却窗口一过
			// 下一次 current() 就会重新选中用户配置的那个 profile —— 半开试探即由此完成。
			if next, ok := hooks.circuit.tryFailover(selection); ok && priorFailures < maxCircuitFailovers {
				priorFailures++
				selection = next
			}
		}
		haveSelection = false
		var (
			msg     llm.Message
			sr      string
			usage   llm.Usage
			callErr error
		)
		// 同 provider 安全窗口重试:非流式调用要么整体成功、要么整体失败,没有
		// 中途已交付输出的问题,所以任何瞬时失败都可原样重试。
		retries, backoffOf := sameProviderRetryPolicy(selection.retry)
		guard := hooks.guard
		guardKey := ""
		if hooks.guardKey != nil {
			guardKey = hooks.guardKey(selection)
		}
		for attempt := 0; ; attempt++ {
			// F251/R310: the context carries the establishment-retry gate, so the SDK
			// loop stops dialing a profile the breaker has already declared dead. A
			// no-op context (gate off / ineligible selection) preserves old behaviour.
			msg, sr, usage, callErr = selection.provider.Complete(hooks.gate(ctx, selection), req)
			attempts = attempt + 1
			// F214/R198 缺口 3：403 被分类时记一行（含分类结果、命中的关键词、provider）。
			// 放在重试条件**之前**，否则重试预算耗尽的那次 403 恰好不会留下分类证据。
			// 非 403 的错误在这里立即返回，热路径代价只是一次状态码解析。
			if callErr != nil {
				logForbiddenClassification(f214ProviderKey(guardKey, selection), callErr)
			}
			if callErr != nil && ctx.Err() == nil &&
				attempt < retries && isRetryableStreamError(callErr) {
				// F251/R310: count this failure in the process-wide breaker and stop
				// replaying the moment it opens (same rationale as the streaming path).
				if hooks.circuit.noteFail(selection, callErr) {
					log.Printf("[task-llm] task %s profile #%d 已熔断，停止同 provider 重试并交给故障转移: %v",
						taskID, selection.profileID, callErr)
					break
				}
				// Shared cross-call budget, same rationale as the streaming path.
				if guardKey != "" && guard.retire(guardKey) {
					log.Printf("[task-llm] task %s 同 provider 连续失败已达上限(%d 次)，停止重试并交给故障转移: %v",
						taskID, guard.trip, callErr)
					break
				}
				backoff := hooks.circuit.retryWait(backoffOf, attempt, callErr)
				log.Printf("[task-llm] task %s 非流式调用失败,%v 后同 provider 重试 (%d/%d): %v",
					taskID, backoff, attempt+1, retries, callErr)
				if sleepCtx(ctx, backoff) {
					break // 退避期间 ctx 取消 → 停止重试
				}
				continue
			}
			if callErr == nil && guardKey != "" {
				guard.recovered(guardKey)
			}
			if callErr == nil {
				hooks.circuit.passed(selection) // F251: clear the breaker streak
			}
			break
		}
		if callErr == nil {
			// F214/R198 缺口 1：成功的 task-llm 调用记一行（含 provider、耗时、attempt 数、
			// 是否故障转移后成功）。防刷屏策略见 server/obs_f214.go 的 logTaskLLMSuccess：
			// 「从失败中恢复」必记，普通成功只记首次 + 每 N 次汇总。
			logTaskLLMSuccess(taskID, f214ProviderKey(guardKey, selection), attempts, priorFailures, time.Since(started))
			return msg, sr, usage, nil
		}
		// F251/R310: 本次调用刚把该 profile 试到熔断（或它本来就冷却中）——若还没向调用方
		// 交付任何东西，立刻换一个可用 profile 重放，而不是把错误抛给上层再去
		// model_error 重规划。非流式调用是原子的，换模型重放不会重复副作用。
		if hooks.circuit.isOpen(selection) {
			if next, ok := hooks.circuit.tryFailover(selection); ok && priorFailures < maxCircuitFailovers {
				priorFailures++
				selection = next
				// F402 (B-23): 保留已选好的 next 进入下一轮，不再被循环顶部的
				// hooks.current() 覆盖回已熔断 profile（避免重复 tryFailover、
				// priorFailures 双倍计数，以及边界轮次重打死 profile）。
				haveSelection = true
				log.Printf("[task-llm] task %s 因熔断改用 profile #%d 重放本次调用 (%d/%d): %v",
					taskID, selection.profileID, priorFailures, maxCircuitFailovers, callErr)
				continue
			}
		}
		// profileID=0: 显式链已被清空;非额度错误:透传。二者都不改任务 failover 状态。
		if selection.profileID == 0 || !isQuotaExhaustedError(callErr) {
			return llm.Message{}, "", llm.Usage{}, callErr
		}
		// R217: a borrowed member has no chain row, so the mark-and-advance
		// transaction below would be a no-op. Record the failure in the shared
		// breaker instead and let the NEXT current() borrow a different member.
		// Classified as a router error: the intent must not be replayed on the
		// same chain, which is exactly what an exhausted chain means here.
		if selection.borrowed {
			if hooks.borrowedFail != nil {
				hooks.borrowedFail(selection, callErr)
			}
			priorFailures++
			if priorFailures > maxBorrowedFailovers {
				return llm.Message{}, "", llm.Usage{}, &taskLLMError{taskID: taskID, chainExhausted: true, cause: callErr}
			}
			log.Printf("[task-chain-borrow] task %s 借用成员 #%d 额度不足，重新挑选借出成员 (%d/%d): %v",
				taskID, selection.profileID, priorFailures, maxBorrowedFailovers, callErr)
			continue
		}
		priorFailures++
		transition, markErr := hooks.exhaust(selection, callErr)
		if markErr != nil {
			return llm.Message{}, "", llm.Usage{}, fmt.Errorf("mark profile quota exhausted after %v: %w", callErr, markErr)
		}
		if transition.Advanced && !transition.Stale && hooks.transition != nil {
			hooks.transition(selection, transition, callErr)
		}
		if !transition.Stale && transition.NextProfileID == nil {
			return llm.Message{}, "", llm.Usage{}, &taskLLMError{taskID: taskID, chainExhausted: transition.ChainExhausted, cause: callErr}
		}
		// 没有任何输出交付给调用方,换下一个 profile 重放同一逻辑请求是安全的。
	}
}

func streamTaskLLM(ctx context.Context, taskID string, req llm.CompletionRequest, hooks taskLLMStreamHooks) iter.Seq2[llm.StreamEvent, error] {
	// F214/R198 缺口 1：流式成功路径同样没有日志。这两行只用于记日志，不参与决策。
	started := time.Now()
	attempts, priorFailures := 0, 0
	return func(yield func(llm.StreamEvent, error) bool) {
		var (
			selection     taskLLMSelection
			haveSelection bool
		)
		for {
			if !haveSelection {
				var err error
				selection, err = hooks.current()
				if err != nil {
					yield(llm.StreamEvent{}, err)
					return
				}
				// F251/R310: 与下方非流式路径同一处替换 —— profile 正在冷却时本次调用直接
				// 走另一个可用 profile。生产实测里正是这一条缺失造成了 1h24m 无 tool_use：
				// 每次 502 都要先把 21 次建连重试耗尽（≈428s）才轮到上层故障转移。
				// 此时还没有任何输出交给调用方，所以重放安全。
				if next, ok := hooks.circuit.tryFailover(selection); ok && priorFailures < maxCircuitFailovers {
					priorFailures++
					selection = next
				}
			}
			haveSelection = false
			committed := false
			var pending []llm.StreamEvent
			var streamErr error
			retries, backoffOf := sameProviderRetryPolicy(selection.retry)
			guard := hooks.guard
			guardKey := ""
			if hooks.guardKey != nil {
				guardKey = hooks.guardKey(selection)
			}
			// 同 provider 安全窗口重试:committed 之前(还没向调用方交付任何输出)
			// 的瞬时失败可以原样重放,不会重复模型输出或工具执行。committed 之后、
			// ctx 取消、或确定性/额度错误则跳出,交给下方原有的透传/故障转移逻辑。
			for attempt := 0; ; attempt++ {
				committed = false
				pending = nil
				streamErr = nil
				// F251/R310: same gate as the non-streaming path — one implementation,
				// consulted by the SDK before each re-attempt.
				for event, err := range selection.provider.Stream(hooks.gate(ctx, selection), req) {
					if err != nil {
						streamErr = err
						break
					}
					if !committed && !streamEventCommitsOutput(event) {
						pending = append(pending, event)
						continue
					}
					if !committed {
						for _, buffered := range pending {
							if !yield(buffered, nil) {
								return
							}
						}
						pending = nil
						committed = true
					}
					if !yield(event, nil) {
						return
					}
				}
				attempts = attempt + 1
				// F214/R198 缺口 3：403 被分类时记一行（分类结果 + 命中关键词 + provider）。
				// 放在重试条件之前，重试预算耗尽的那次 403 也会留下证据。
				if streamErr != nil {
					logForbiddenClassification(f214ProviderKey(guardKey, selection), streamErr)
				}
				if streamErr != nil && !committed && ctx.Err() == nil &&
					attempt < retries && isRetryableStreamError(streamErr) {
					// F251/R310: count this failure in the process-wide breaker and
					// stop replaying the moment it opens. This is what turns the
					// threshold into "3 consecutive upstream failures" instead of
					// "3 fully exhausted ladders" (production: ~21 minutes), and it
					// is why the failover path below is reached after 3 dials rather
					// than after 21 × 20.4s ≈ 428s.
					if hooks.circuit.noteFail(selection, streamErr) {
						log.Printf("[task-llm] task %s profile #%d 已熔断，停止同 provider 重试并交给故障转移: %v",
							taskID, selection.profileID, streamErr)
						break
					}
					// Cross-call budget: N workers on one task must not each burn a
					// full ladder against the same dead provider (F197). Count this
					// failure once, then stop if the shared streak is exhausted so
					// the failover path below runs instead of another replay.
					if guardKey != "" && guard.retire(guardKey) {
						log.Printf("[task-llm] task %s 同 provider 连续失败已达上限(%d 次)，停止重试并交给故障转移: %v",
							taskID, guard.trip, streamErr)
						break
					}
					backoff := hooks.circuit.retryWait(backoffOf, attempt, streamErr)
					log.Printf("[task-llm] task %s 提交前流失败,%v 后同 provider 重试 (%d/%d): %v",
						taskID, backoff, attempt+1, retries, streamErr)
					if sleepCtx(ctx, backoff) {
						break // 退避期间 ctx 取消 → 停止重试
					}
					continue
				}
				if streamErr == nil && guardKey != "" {
					guard.recovered(guardKey) // provider is healthy again
				}
				if streamErr == nil {
					hooks.circuit.passed(selection) // F251: clear the breaker streak
				}
				break
			}
			if streamErr == nil {
				// F214/R198 缺口 1：流式成功记一行（provider、耗时、attempt 数、是否故障转移后成功）。
				// 防刷屏策略见 server/obs_f214.go 的 logTaskLLMSuccess。
				logTaskLLMSuccess(taskID, f214ProviderKey(guardKey, selection), attempts, priorFailures, time.Since(started))
				for _, buffered := range pending {
					if !yield(buffered, nil) {
						return
					}
				}
				return
			}
			// F251/R310: 与上面非流式路径同一处 —— 本次调用刚把 profile 试到熔断、或它
			// 本来就在冷却，只要还没向调用方交付任何事件（committed=false），就换一个可用
			// profile 重放整条逻辑请求。已交付则不得重放（会重复输出/重复工具副作用）。
			if !committed && hooks.circuit.isOpen(selection) {
				if next, ok := hooks.circuit.tryFailover(selection); ok && priorFailures < maxCircuitFailovers {
					priorFailures++
					selection = next
					// F402 (B-23): 保留已选好的 next 进入下一轮，避免循环顶部覆写回已熔断 profile。
					haveSelection = true
					log.Printf("[task-llm] task %s 因熔断改用 profile #%d 重放本次调用 (%d/%d): %v",
						taskID, selection.profileID, priorFailures, maxCircuitFailovers, streamErr)
					continue
				}
			}
			// profileID=0 means the explicit chain was cleared while this stable task
			// bundle was still in use. Agent/global fallback errors follow the legacy
			// behavior and never mutate task failover state.
			if selection.profileID == 0 || !isQuotaExhaustedError(streamErr) {
				for _, buffered := range pending {
					if !yield(buffered, nil) {
						return
					}
				}
				yield(llm.StreamEvent{}, streamErr)
				return
			}
			// R217: borrowed member — no chain row exists to advance, so remember the
			// failure in the shared breaker and re-pick. Retried only while nothing
			// has been committed to the caller; once output was delivered the whole
			// intent must not be replayed.
			if selection.borrowed && !committed {
				if hooks.borrowedFail != nil {
					hooks.borrowedFail(selection, streamErr)
				}
				priorFailures++
				if priorFailures > maxBorrowedFailovers {
					yield(llm.StreamEvent{}, &taskLLMError{taskID: taskID, chainExhausted: true, cause: streamErr})
					return
				}
				log.Printf("[task-chain-borrow] task %s 借用成员 #%d 额度不足，重新挑选借出成员 (%d/%d): %v",
					taskID, selection.profileID, priorFailures, maxBorrowedFailovers, streamErr)
				continue
			}
			if selection.borrowed {
				// Output may already have driven tool execution: report, but classify
				// as router-handled so the worker does not replay the intent.
				yield(llm.StreamEvent{}, &taskLLMError{taskID: taskID, chainExhausted: true, cause: streamErr})
				return
			}
			transition, markErr := hooks.exhaust(selection, streamErr)
			if markErr != nil {
				cause := fmt.Errorf("mark profile quota exhausted after %v: %w", streamErr, markErr)
				if committed {
					// Output may already have driven tool execution. Report the persistence
					// failure, but classify it as router-handled so the worker does not
					// replay the entire intent and duplicate those side effects.
					yield(llm.StreamEvent{}, &taskLLMError{taskID: taskID, cause: cause})
				} else {
					yield(llm.StreamEvent{}, cause)
				}
				return
			}
			if transition.Advanced && !transition.Stale && hooks.transition != nil {
				hooks.transition(selection, transition, streamErr)
			}
			if committed || (!transition.Stale && transition.NextProfileID == nil) {
				yield(llm.StreamEvent{}, &taskLLMError{taskID: taskID, chainExhausted: transition.ChainExhausted, cause: streamErr})
				return
			}
			// F214/R198 缺口 1：这一段失败已在上面记过失败日志，这里只需记下「又换了一段」，
			// 成功时会随 logTaskLLMSuccess 的 priorFailures 一起出现在成功行里。
			priorFailures++
			// No event reached the caller, so replaying the same logical request on
			// the next profile cannot duplicate model output or tool execution.
		}
	}
}

func streamEventCommitsOutput(event llm.StreamEvent) bool {
	switch event.Type {
	case llm.SETextDelta, llm.SEThinkingDelta, llm.SEToolInputJSON:
		return event.Text != ""
	case llm.SEToolUseStart, llm.SEMessageDelta, llm.SEMessageStop:
		return true
	default:
		return false
	}
}

// 提交前安全窗口内、对同一 provider 的【默认】重试次数。SDK 的 doStream 只重试建连
// 阶段(拿到 200 之前);流一旦开始,中途断流 / overloaded / 流内 429 等瞬时故障会直接
// 冒泡成 model_error,零重试。只要一个 token 都还没交给调用方(!committed),重放
// 完全相同的请求就不会重复模型输出或工具副作用,因此这里补一层同 provider 退避重试,
// 把这类抖动挡在意图整体重跑之前。可被 LLM 配置的重试覆盖/全局重试策略改写。
const sameProviderStreamRetries = 2

// sameProviderRetryBackoff 是第 attempt 次重试前的【默认】退避(0.5s、1s…,上限 4s),
// 与 SDK 的指数梯度同风格但封顶更小,避免拖住 worker 的收尾/取消响应。
// 以变量形式暴露,便于测试将退避置零。
//
// F211/R193: attempt 在移位之前夹到 3。500ms<<34 是 2386092h,<<35 已溢出成**负数**;
// 而 min(d, 4s) 对负数不生效(负数小于 4s,原样返回),于是调用方拿到一个负的等待,
// backoffSleep 立刻返回,重试退化成一秒钟几十次的密集重放 —— 不是 panic,是更糟的
// 静默降级。夹在 3 使 500ms<<3=4s 正好触顶,3..∞ 的取值逐个相同,行为不变。
// 与 retry.go 的 expBackoff、本文件的 concurrencyLimitBackoff 使用同一种夹取形状。
var sameProviderRetryBackoff = func(attempt int) time.Duration {
	if attempt > 3 {
		attempt = 3
	}
	return min(500*time.Millisecond*(1<<attempt), 4*time.Second)
}

// sameProviderRetryPolicy 解析这次调用用哪套同 provider 重试参数:配置里设了次数就
// 用配置的(负数 = 关掉这层重试),设了间隔就把指数退避换成固定间隔,两者都没设时
// 与改可配之前逐字节一致。
func sameProviderRetryPolicy(r agent.RetryConfig) (retries int, backoff func(int) time.Duration) {
	retries, backoff = sameProviderStreamRetries, sameProviderRetryBackoff
	if r.StreamAttempts != 0 {
		retries = max(r.StreamAttempts, 0)
	}
	if r.StreamInterval > 0 {
		d := r.StreamInterval
		backoff = func(int) time.Duration { return d }
	}
	return retries, backoff
}

// concurrencyLimitBackoff 是「网关并发限流」专用的退避梯度。
//
// F204/R170：生产实测 gateway_concurrency_limit 145 次，来自
// 某上游 openai-responses 聚合网关，而该 profile 配的是
// retry_stream_interval_ms=750 的**固定**间隔。并发窗口的正文明说
// "please retry later"，含义是「等一会儿」，但 15 个并发 worker 于是以约 20 次/秒
// 反复撞击同一个刚被填满的窗口 —— R176 测到的吞吐下降（23.8 次/分 vs 41.3）正是它。
//
// 与传输类瞬时错误（reset/EOF）不同，并发窗口的恢复时间是秒级的，所以这里用更大的
// 指数梯度（1.5s 起、封顶 30s）并加抖动：抖动是必需的，否则 N 个同步启动的 worker
// 会在同一毫秒一起回来，把限流窗口再次打满 —— 退避本身反而变成新的同步脉冲。
//
// 与 operator 配置的关系（R179 校正注释）：本梯度按**错误种类**生效，因此它对并发
// 限流这一类错误**覆盖** operator 显式配置的固定间隔（TaskLLMRetryBackoff 先判
// IsConcurrencyLimited，命中就不再调用策略给出的 backoff）。这仍是有意的 ——
// 配置的 750ms 是为传输类抖动设的，对一个明说 "please retry later" 的并发窗口太短
// —— 但旧注释写的「operator 显式配置的固定间隔仍然优先」与实现相反，已删除；
// 非并发类错误仍然逐字节使用 operator 配置的节奏（TestF204NormalTransientKeeps-
// ConfiguredInterval 断言的就是这一点）。
func concurrencyLimitBackoff(attempt int) time.Duration {
	// 1.5s 起、每次翻倍、封顶 30s。下限刻意取 1.5s（配置里那个 750ms 的两倍）：
	// 并发窗口是按「秒」恢复的，间隔太短的重试只是在别人的窗口上继续排队。
	//
	// R179: 先把 attempt 夹到 5 —— 1.5s<<5 = 48s 已经超过 30s 封顶，所以夹取对
	// attempt 5..32 的取值**逐个相同**，行为不变；但 `1.5s<<attempt` 在 attempt=33
	// 及以后会溢出成负数，`rand.Int64N(base/2+1)` 随即 panic（invalid argument to
	// Int64N），而这是 task 顶层 goroutine 里的裸 panic：虽然 engine 会兜住并把任务
	// 判失败，一个「退避预算」算错不该能把任务打死。Retry 次数可由
	// llm_profiles.retry_stream_attempts 配置（schema 的 CHECK 只有 >= -1，没有上界），
	// 所以 attempt 能到 33 以上是可达的配置面，不是理论值。
	if attempt > 5 {
		attempt = 5
	}
	base := min(1500*time.Millisecond<<attempt, 30*time.Second)
	// 抖动只向上加（0 ~ +50%），保证下限是确定的 1.5s，同时让多个 worker 错开相位。
	// 若做双向抖动，下限会掉回 1.1s 左右，与 750ms 的差距就不足以说明问题了。
	return base + time.Duration(rand.Int64N(int64(base/2)+1))
}

// taskLLMRetryBackoff 是本次调用实际使用的退避函数：在策略给出的梯度之上，
// 把「网关并发限流」这一类瞬时错误推到更慢、带抖动的梯度上（F204）。
//
// 为什么按错误而不是按 attempt 决定：同一个 worker 的第一次失败可能是并发限流，
// 第二次可能是连接被重置，两者需要的等待完全不同。分类只看当前这个错误。
//
// F260 · pacing：当熔断闸门开启「限流不熔断」(ARTEX_LLM_CIRCUIT_PACING=1) 时，
// 限流类失败不再被计成故障，于是「退避后重试同一个 provider」成了唯一还活着的
// 兜底动作 —— 此时把整个 429 / gateway_concurrency_limit / gateway_queue_full
// 族一起推到这个梯度上（判据与闸门共用 llm.IsRateLimitedFailure，避免两处对同一个
// 错误给出不同结论 —— F211/R193 的老毛病）。
//
// pacing 关闭时判据**逐字节**等同于旧代码（只有 IsConcurrencyLimited），所以默认
// 路径的退避节奏没有任何变化。
func taskLLMRetryBackoff(backoff func(int) time.Duration, attempt int, err error) time.Duration {
	if llm.IsConcurrencyLimited(err) {
		return concurrencyLimitBackoff(attempt)
	}
	return backoff(attempt)
}

// taskLLMRetryBackoffPaced 是 pacing 开启时的退避：限流族一律走并发梯度。
// 与 taskLLMRetryBackoff 分开是为了让「旧判据」保持可调用、可断言（回退路径与
// F204 的既有测试都依赖它）。
func taskLLMRetryBackoffPaced(backoff func(int) time.Duration, attempt int, err error) time.Duration {
	if llm.IsConcurrencyLimited(err) || llm.IsRateLimitedFailure(err.Error()) {
		return concurrencyLimitBackoff(attempt)
	}
	return backoff(attempt)
}

// circuitWait picks the same-provider backoff the retry loop must use: the
// pacing-aware one when F260 pacing is on, else the historical one.
//
// Read per failure rather than per call on purpose: the gate snapshot is already
// taken on this very path by noteFail, so it costs nothing extra, and a policy
// saved mid-call takes effect on the next failure instead of the next call.
func (s *Server) circuitWait(backoff func(int) time.Duration, attempt int, err error) time.Duration {
	if s.gateSnapshot().pacing {
		return taskLLMRetryBackoffPaced(backoff, attempt, err)
	}
	return taskLLMRetryBackoff(backoff, attempt, err)
}

// retryGuard bounds same-provider retries ACROSS calls for one provider, so the
// per-request attempt budget cannot be multiplied by a task's worker count.
//
// F197/R161: 15 concurrent workers on one task each ran the FULL per-call budget
// (stream=20 in that deployment) against the same dead openai-responses profile.
// Every worker's counter started its own 1/20 ladder, so the log spent 20+
// minutes showing "(1/20)…(2/20)" while the aggregate was in the hundreds — not
// a resetting counter, just N independent ones, none of which could ever see the
// others. Each attempt also re-sent a full request to an account that was
// already refusing them.
//
// The fix is to make the budget a property of the PROFILE rather than the call:
// consecutive transient failures on the same provider are counted once for the
// whole process, and when they exceed the cap the layer stops retrying and
// surfaces the error so the caller's normal quota/failover path can run. A
// success clears it, so a genuinely flaky-but-working provider is unaffected.
type retryGuard struct {
	// trip is the number of consecutive transient failures after which retrying
	// stops. 0 = unbounded (historical behaviour, preserved when no guard is
	// wired, e.g. in tests and for callers that predate it).
	trip int
	// fail records one transient failure against the provider key and reports
	// how many have accumulated without an intervening success.
	fail func(key string) int
	// pass clears the streak for the provider key.
	pass func(key string)
}

// retire reports whether the provider has now failed too many times in a row to
// be worth retrying. A zero guard never retires.
func (g retryGuard) retire(key string) bool {
	if g.trip <= 0 || g.fail == nil {
		return false
	}
	return g.fail(key) >= g.trip
}

// recovered clears the streak after a successful attempt.
func (g retryGuard) recovered(key string) {
	if g.pass != nil {
		g.pass(key)
	}
}

// retryGuardRegistry is the process-wide streak counter behind retryGuard. It is
// keyed by provider selection so a broken profile does not poison a healthy one.
type retryGuardRegistry struct {
	mu      sync.Mutex
	streaks map[string]int
}

func newRetryGuardRegistry() *retryGuardRegistry {
	return &retryGuardRegistry{streaks: map[string]int{}}
}

func (r *retryGuardRegistry) fail(key string) int {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.streaks[key]++
	return r.streaks[key]
}

func (r *retryGuardRegistry) pass(key string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	delete(r.streaks, key)
}

// isRetryableStreamError 判断「提交前的流失败」是否值得在同一 provider 上重放。
// 瞬时的传输中断 / 供应商过载 / 限流会自行恢复,可安全重试;而以下三类不重试:
//   - 额度耗尽:交给 profile 故障转移处理,别在这里白烧重试
//   - 上下文过长:相同请求重放也没用,交给 harness 的 reactive 压缩兜底
//   - 4xx 确定性拒绝(400/401/404/422):到哪个 provider 都一样会失败
//
// 403 不在上面那一组里(F202)。它曾经整族列在确定性拒绝里,而 norma/llm 的
// IsPermanentRequestError 已被 F201 把 403 移出永久清单 —— 同一个 403,分类器说
// 「可重试」、这里说「不重试」,两处结论相反。现在两层共用 llm.ClassifyForbidden,
// 只按正文语义决定:临时封禁/WAF/限流转为可重试,鉴权/订阅失败继续不重试,
// 裸 403(无任何措辞证据)沿用 F201 的保守姿态,即不 poison、允许重试。
// 注意顺序:403 必须先于下面的 status 列表判断,否则 "status 403" 又会被整体拒绝。
func isRetryableStreamError(err error) bool {
	if err == nil {
		return false
	}
	if isQuotaExhaustedError(err) {
		return false
	}
	switch llm.ClassifyForbidden(err) {
	case llm.ForbiddenTransient:
		return true
	case llm.ForbiddenPermanent:
		return false
	}
	s := strings.ToLower(err.Error())
	if strings.Contains(s, "too long") || strings.Contains(s, "context length") ||
		strings.Contains(s, "context_length") || strings.Contains(s, "maximum context") {
		return false
	}
	// F211/R193: the 4xx refusals are decided by THIS error's own status, read the
	// same way the llm layer reads it (llm.HTTPStatus, first "status <code>" with a
	// trailing word boundary). R171 fixed that caliber here's sibling
	// (llm/ClassifyForbidden) but never back-filled this loop, which still used bare
	// `strings.Contains(s, "status 404")`: that matches a nested upstream
	// "status 404" quoted in the body, so an error whose own status was 429 could be
	// refused here while the llm layer called it transient. One status, two verdicts.
	switch llm.HTTPStatus(err) {
	case 400, 401, 404, 413, 422:
		return false
	}
	// 其余(传输 reset/EOF/timeout、408/429/5xx、流内 error 事件如 anthropic
	// overloaded_error 等)一律视为瞬时,允许重试。
	return true
}

// CompactionWindow mirrors current()'s precedence so the context window always
// matches the provider the role will actually stream on.
//
// perf: resolving each chain entry used to cost one ProfileByID round-trip per
// entry inside this loop (N+1), and CompactionWindow runs once per runtime — i.e.
// up to four times per buildTaskAgentBundle. One ListProfiles query now serves the
// whole chain. Only ContextWindowK is needed here, and it is part of that listing.
func (r *taskLLMRuntime) CompactionWindow() int {
	if r == nil || r.s == nil {
		return (agent.Config{}).CompactionWindow()
	}
	if _, cfg, ok := r.s.agentBindingProvider(r.agentKey); ok {
		return cfg.CompactionWindow()
	}
	if r.s.m == nil || r.s.m.pg == nil {
		if _, cfg, ok := r.s.globalProvider(); ok {
			return cfg.CompactionWindow()
		}
		return (agent.Config{}).CompactionWindow()
	}
	taskNum, err := parseTaskID(r.taskID)
	if err != nil {
		return (agent.Config{}).CompactionWindow()
	}
	chain, err := r.s.m.pg.TaskLLMProfiles(taskNum)
	if err != nil {
		return (agent.Config{}).CompactionWindow()
	}
	if len(chain) == 0 {
		if _, cfg, ok := r.s.globalProvider(); ok {
			return cfg.CompactionWindow()
		}
		return (agent.Config{}).CompactionWindow()
	}
	profiles, err := r.s.m.pg.ListProfiles()
	if err != nil {
		return (agent.Config{}).CompactionWindow()
	}
	windows := make(map[int64]int, len(profiles))
	keyed := make(map[int64]bool, len(profiles))
	for _, p := range profiles {
		if p == nil {
			continue
		}
		windows[p.ID] = agent.Config{ContextWindowK: p.ContextWindowK}.CompactionWindow()
		// The replaced per-profile load went through loadProfileConfig, which
		// reports ok=false for a profile without an API key. APIKeyHint mirrors key
		// presence, so an entry that would have been skipped still is.
		keyed[p.ID] = p.APIKeyHint != ""
	}
	minimum := 0
	for _, entry := range chain {
		window, ok := windows[entry.ProfileID]
		if !ok || !keyed[entry.ProfileID] {
			continue
		}
		if minimum == 0 || window < minimum {
			minimum = window
		}
	}
	if minimum == 0 {
		return (agent.Config{}).CompactionWindow()
	}
	return minimum
}

// agentBindingProvider resolves the profile a role is explicitly bound to
// (agents.llm_profile_id) — the highest-precedence level for task agents. ok=false
// when the role has no binding or the bound profile no longer builds, so callers
// fall through to the task chain. A bound profile stays exclusive unless
// llm_pool_bind_fallback is on, which is what poolForBinding encodes.
func (s *Server) agentBindingProvider(agentKey string) (llm.Provider, agent.Config, bool) {
	id := s.effectiveProfileForAgent(agentKey, nil)
	if id == nil {
		return nil, agent.Config{}, false
	}
	prov, cfg, ok := s.providerForProfile(*id)
	if !ok {
		return nil, agent.Config{}, false
	}
	return s.poolForBinding(*id, prov, cfg), cfg, true
}

// globalProvider returns the process-wide provider (persisted active profile or
// environment config) — the last resort once a role has neither a binding nor a
// task chain.
func (s *Server) globalProvider() (llm.Provider, agent.Config, bool) {
	s.cfgMu.Lock()
	defer s.cfgMu.Unlock()
	if !s.llmOn || s.llmProv == nil {
		return nil, agent.Config{}, false
	}
	return s.llmProv, s.llmCfg, true
}

// maxBorrowedFailovers bounds how many times one call may abandon a borrowed
// global member and re-pick. Each attempt trips that member's breaker, so the
// candidate set shrinks monotonically; this ceiling only stops a pathological
// pool (every candidate dead) from looping. It is deliberately the same order as
// the same-provider ladder so one call cannot outlive a normal failover.
const maxBorrowedFailovers = 20

// taskRuntimeAvailable reports whether every listed role can resolve a provider
// under the runtime precedence in current(): the role's own binding first, then
// the task chain, then global. An exhausted chain is a hard stop for unbound
// roles rather than a silent fall through to global — same as current().
//
// R217: the one exception is the exhausted SINGLE-member chain, which current()
// may answer by borrowing a global pool member. Readiness must agree with that
// resolver, otherwise the engine still gets a nil planner and the task idles
// even though every LLM call would have worked.
func (s *Server) taskRuntimeAvailable(t *Task, agentKeys ...string) bool {
	if t == nil || len(agentKeys) == 0 {
		return false
	}
	state := t.llmStateSnapshot()
	unboundReady := false
	if len(state.ProfileIDs) > 0 {
		if state.ActiveID != nil {
			_, _, unboundReady = s.providerForProfile(*state.ActiveID)
		} else if _, ok := s.borrowExhaustedSelection(taskLLMSelection{task: t}, state); ok {
			unboundReady = true // current() will borrow for this call
		}
	} else {
		_, _, unboundReady = s.globalProvider()
	}
	for _, key := range agentKeys {
		resolvedKey := agent.AgentKeyForMode(key, t.Mode)
		if _, _, ok := s.agentBindingProvider(resolvedKey); ok {
			continue
		}
		if !unboundReady {
			return false
		}
	}
	return true
}

func (s *Server) invalidateTaskAgents() {
	s.taskAgentMu.Lock()
	s.taskAgents = map[string]*taskAgentBundle{}
	// Bump the generation so a bundle whose build straddled this invalidation is
	// discarded instead of published (see agentsForTask).
	s.taskAgentGen++
	s.taskAgentMu.Unlock()
	// R217: the global pool's membership/order may have changed too (profile
	// saved, deleted, excluded, or a different active profile), and the borrow
	// fallback picks from that list. Drop its cached copy so the next exhausted
	// single-member chain borrows from the CURRENT pool instead of one that may
	// already contain a deleted profile.
	invalidateBorrowCandidates()
}

// agentsForTask returns the task's agent bundle, building it on first use.
//
// perf: double-checked locking. The build below is heavy and blocks on the DB
// (CompactionWindow → TaskLLMProfiles/loadProfileConfig, agentMaxTurns, webSearchFor,
// GetAgentByKey) plus filesystem work (transcript store, evidence store). Holding
// taskAgentMu across it made ANY slow task serialize bundle acquisition for EVERY
// task (server.go / goals.go are on request and engine paths). The lock now covers
// only the cache lookup and the publish, so a slow builder delays itself alone.
//
// Two concurrent first callers for the SAME task may both build; the loser's copy is
// discarded. That is safe because the bundle is pure per-call state: transcript.NewStore,
// agent.NewWorker/NewPlanner/NewMainAgent/NewCompactor and evidence.New only allocate
// (guard.NewWithInterceptor builds a fresh hook registry), so no build step registers
// anything process-global and no partial bundle is ever published.
func (s *Server) agentsForTask(t *Task) *taskAgentBundle {
	for {
		s.taskAgentMu.Lock()
		if bundle := s.taskAgents[t.ID]; bundle != nil {
			s.taskAgentMu.Unlock()
			return bundle
		}
		generation := s.taskAgentGen
		s.taskAgentMu.Unlock()

		bundle := s.buildTaskAgentBundle(t)

		s.taskAgentMu.Lock()
		// An invalidateTaskAgents that landed while we built must discard our bundle:
		// the build captured the pre-change settings (turn/time budgets, tools, web
		// search, agent bindings), and invalidateTaskAgents *empties* the map, so the
		// existing!=nil re-check below cannot catch this case — we would publish the
		// stale bundle right after the invalidation that was meant to retire it.
		// Same generation guard providerForProfile uses for its own cache.
		if generation != s.taskAgentGen {
			s.taskAgentMu.Unlock()
			continue
		}
		// A concurrent builder may have won the race while we built: keep the
		// published bundle and drop ours.
		if existing := s.taskAgents[t.ID]; existing != nil {
			s.taskAgentMu.Unlock()
			return existing
		}
		s.taskAgents[t.ID] = bundle
		s.taskAgentMu.Unlock()
		return bundle
	}
}

// buildTaskAgentBundle constructs one task's agent bundle and returns it fully wired.
// It never touches taskAgentMu; publication is the caller's job.
func (s *Server) buildTaskAgentBundle(t *Task) *taskAgentBundle {
	mode := normalizeTaskModeOrDefault(t.Mode)
	goalsKey := agent.AgentKeyForMode("goals", mode)
	plannerKey := agent.AgentKeyForMode("planner", mode)
	workerKey := agent.AgentKeyForMode("worker", mode)
	mainKey := agent.AgentKeyForMode("mainagent", mode)

	goalRuntime := &taskLLMRuntime{s: s, taskID: t.ID, agentKey: goalsKey}
	plannerRuntime := &taskLLMRuntime{s: s, taskID: t.ID, agentKey: plannerKey}
	workerRuntime := &taskLLMRuntime{s: s, taskID: t.ID, agentKey: workerKey}
	mainRuntime := &taskLLMRuntime{s: s, taskID: t.ID, agentKey: mainKey}
	tx := transcript.NewStore(filepath.Join(s.m.dir, "transcripts"))

	// Proxy rule (F403): General Work Mode uses plain egress proxy (if any) without
	// the MITM traffic-recording proxy or CA cert, keeping traffic recording and
	// workerTrafficBlock completely off for non-security tasks.
	proxyAddr, proxyCACert := s.m.ProxyAddr(), s.m.ProxyCACert()
	if mode == db.TaskModeGeneral {
		proxyAddr, proxyCACert = s.m.GlobalProxy(), ""
	}

	window := workerRuntime.CompactionWindow()
	wk := agent.NewWorker(workerRuntime, "task-router", s.m.dir, tx, window, s.agentMaxTurns(workerKey))
	wk.SetMode(mode)
	wk.SetDeliverableStore(s.m.pg)
	wk.SetFindingRecorder(s.evidenceStore())
	wk.SetCompactionWindowResolver(workerRuntime.CompactionWindow)
	wk.SetNonStreaming(workerRuntime.nonStreaming) // 按任务当前激活 profile 的流式开关(每轮读)
	wk.SetMaxTokens(workerRuntime.maxTokens)       // 同上,输出上限也跟随当前激活 profile
	wk.SetNoaEnabled(s.m.NoaCompactionEnabled)     // 实验功能:noa 上下文压缩(平台级开关,每 run 读)
	wk.SetRunTimeout(time.Duration(s.agentRunSeconds(workerKey)) * time.Second)
	wk.SetProxy(proxyAddr, proxyCACert)
	wk.SetWebSearch(s.webSearchFor(workerKey))
	wk.SetConstraintInject(s.constraintInjectWorker) // 操作约束注入 worker(可配置,默认开)
	pl := agent.NewPlanner(plannerRuntime, "task-router", s.m.dir, tx, plannerRuntime.CompactionWindow(), s.agentMaxTurns(plannerKey))
	pl.SetMode(mode)
	pl.SetDeliverableStore(s.m.pg)
	pl.SetFindingRecorder(s.evidenceStore())
	pl.SetCompactionWindowResolver(plannerRuntime.CompactionWindow)
	pl.SetNonStreaming(plannerRuntime.nonStreaming)
	pl.SetMaxTokens(plannerRuntime.maxTokens)
	pl.SetNoaEnabled(s.m.NoaCompactionEnabled) // 实验功能:noa 上下文压缩(平台级开关,每 run 读)
	pl.SetKillWork(s.engine.KillWork)
	pl.SetSteerWork(s.engine.SteerWork)
	pl.SetProxy(proxyAddr, proxyCACert)
	pl.SetWebSearch(s.webSearchFor(plannerKey))
	pl.SetConstraintInject(s.constraintInjectPlanner) // 操作约束注入 planner(可配置,默认开)
	// cold-digest §7: 冷节点后台压缩。引擎经权威解析器实际驱动的就是这套 per-task planner
	// (agentsForTask),Compactor 必须接在这里。走任务路由的 planner provider(§4:与 agent
	// 同模型,随任务 LLM 链解析),压缩用 Complete 一次性生成 body。
	pl.SetCompactor(agent.NewCompactor(plannerRuntime, "task-router"))
	main := agent.NewMainAgent(mainRuntime, "task-router", s.m.dir, tx, mainRuntime.CompactionWindow(), s.agentMaxTurns(mainKey))
	main.SetMode(mode)
	main.SetDeliverableStore(s.m.pg)
	main.SetFindingRecorder(s.evidenceStore())
	main.SetCompactionWindowResolver(mainRuntime.CompactionWindow)
	main.SetNonStreaming(mainRuntime.nonStreaming)
	main.SetMaxTokens(mainRuntime.maxTokens)
	main.SetNoaEnabled(s.m.NoaCompactionEnabled) // 实验功能:noa 上下文压缩(平台级开关,每 run 读)
	main.SetProxy(proxyAddr, proxyCACert)
	main.SetWebSearch(s.webSearchFor(mainKey))
	main.SetSteerWork(s.engine.SteerWork) // steer_work：人对运行中 work 实时纠偏
	bundle := &taskAgentBundle{
		runtime: goalRuntime, plannerRuntime: plannerRuntime, workerRuntime: workerRuntime,
		mainRuntime: mainRuntime, pl: pl, wk: wk, main: main,
	}
	return bundle
}

func (s *Server) syncTaskLLMState(pt *db.Task) {
	if pt == nil {
		return
	}
	id := fmt.Sprintf("%d", pt.ID)
	s.m.mu.Lock()
	if task := s.m.tasks[id]; task != nil {
		task.setLLMState(pt.LLMProfileID, pt.ActiveLLMProfileID, pt.LLMProfileIDs, pt.LLMChainRevision, pt.LLMFailoverState, pt.LLMFailoverReason)
	}
	s.m.mu.Unlock()
}

func (s *Server) emitTaskLLMTransition(t *Task, transition db.TaskLLMTransition, cause error) {
	if t == nil {
		return
	}
	previous := s.llmAuditProfile(transition.PreviousProfileID)
	var next *llmAuditProfile
	if transition.NextProfileID != nil {
		next = s.llmAuditProfile(*transition.NextProfileID)
	}
	mode := "automatic"
	kind := "llm_switch"
	summary := fmt.Sprintf("%s 额度不足", llmAuditProfileLabel(previous))
	if transition.NextProfileID != nil {
		summary += fmt.Sprintf("，后续调用切换到 %s", llmAuditProfileLabel(next))
	} else {
		mode = "exhausted"
		kind = "llm_failover"
		summary += "，配置链已耗尽"
	}
	metadata, _ := json.Marshal(llmActivityMetadata{LLMTransition: llmTransitionAudit{
		Mode: mode, Reason: cause.Error(), Previous: previous, Next: next,
	}})
	s.engine.emitActivity(t, db.Activity{Worker: "system", Kind: kind, IsError: transition.ChainExhausted, Summary: summary, Detail: cause.Error(), Metadata: metadata})
	log.Printf("[llm-failover] task %s: %s", t.ID, summary)
}

func (s *Server) llmAuditProfile(id int64) *llmAuditProfile {
	if id <= 0 || s.m == nil || s.m.pg == nil {
		return nil
	}
	p, err := s.m.pg.ProfileByID(id)
	if err != nil || p == nil {
		return &llmAuditProfile{ID: id, Name: fmt.Sprintf("配置 #%d", id)}
	}
	return &llmAuditProfile{ID: p.ID, Name: p.Name, Format: p.Format, Model: p.Model}
}

func llmAuditProfileLabel(profile *llmAuditProfile) string {
	if profile == nil {
		return "默认配置"
	}
	name := profile.Name
	if name == "" {
		name = fmt.Sprintf("配置 #%d", profile.ID)
	}
	detail := []string{}
	if profile.Format != "" {
		detail = append(detail, profile.Format)
	}
	if profile.Model != "" {
		detail = append(detail, profile.Model)
	}
	if len(detail) == 0 {
		return name
	}
	return fmt.Sprintf("%s（%s）", name, strings.Join(detail, " / "))
}

func sameOptionalID(a, b *int64) bool {
	if a == nil || b == nil {
		return a == nil && b == nil
	}
	return *a == *b
}

func (s *Server) emitManualTaskLLMSwitch(t *Task, previousID, nextID *int64) db.Activity {
	previous := (*llmAuditProfile)(nil)
	next := (*llmAuditProfile)(nil)
	if previousID != nil {
		previous = s.llmAuditProfile(*previousID)
	}
	if nextID != nil {
		next = s.llmAuditProfile(*nextID)
	}
	summary := fmt.Sprintf("用户手动将任务 LLM 从 %s 切换到 %s", llmAuditProfileLabel(previous), llmAuditProfileLabel(next))
	metadata, _ := json.Marshal(llmActivityMetadata{LLMTransition: llmTransitionAudit{
		Mode: "manual", Reason: "用户手动切换任务 LLM", Previous: previous, Next: next,
	}})
	return s.engine.emitActivity(t, db.Activity{Worker: "system", Kind: "llm_switch", Summary: summary, Detail: summary, Metadata: metadata})
}
