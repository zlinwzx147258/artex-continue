package server

// F251 — making the retry ladders obey the breaker (R310).
//
// This file does NOT add a second circuit breaker. The process already owns one:
// s.llmHealth is an llmpool.Registry with a 3-consecutive-transient-failure
// threshold, a 1m/5m/30m cooling-off ladder, half-open probes once the window
// expires, PG persistence and a UI panel. llmpool.Pool consults it on every
// failover decision.
//
// The defect R310 confirmed is an ORDERING/integration defect, not a missing
// mechanism. Three retry layers existed and none of the two upper ones talked to
// the breaker for a task chain:
//
//	[ladder B] third_party/norma/llm  replays the establishment attempt
//	                                  `MaxRetries` times per logical request
//	                                  (production: 20 → log lines "attempt N/21");
//	[ladder A] server/task_llm.go     replays ONE provider `retries` times per
//	                                  call (production: 20 → "(N/20)") and only
//	                                  then reaches the failover/exhaust path;
//	[breaker]  llmpool.Registry       fed by llmpool.Pool — which the TASK-CHAIN
//	                                  path never goes through (a chain calls
//	                                  providerForProfile directly), so for task 14
//	                                  the breaker was never tripped at all:
//	                                  production had 0 × "已熔断" in the log.
//
// Production evidence (observed startup outage log):
//
//	09:39:53  [task-llm] task 14 提交前流失败 … 同 provider 重试 (1/20)
//	09:40:14  [llm] attempt 1/21 failed after 20.245s: status 502
//	          … 21 attempts × ~20.4s ≈ 428s burned for ONE logical request
//	            before ladder A would even hand control to failover.
//	09:43:32 … 10:54:24  [task-llm] … 连续失败已达上限(20 次)   (27 occurrences)
//	11:05:27  [compaction] upstream recovered — the first compression to succeed.
//	179 × `status 502` in total, 0 × `已熔断`.
//
// Between 09:41:23 and 11:05:27 the round heartbeat kept firing (so the process
// looked alive) but not one tool_use was produced for 1h24m: every worker, planner
// and compaction round re-entered the same 428s ladder against the same 502ing
// endpoint. That is the whole outage.
//
// The fix adds a four-function GATE over the existing registry, and nothing else:
//
//	noteAttemptFailure  counts ONE failed attempt into Registry.Trip (soft) and
//	                    reports whether the breaker just opened. This is the piece
//	                    that makes a threshold of 3 mean 3 × 502 rather than
//	                    3 × (a fully exhausted 21-attempt ladder).
//	resumeAllowed       consulted by the SDK loop before each re-attempt; once the
//	                    breaker is open the remaining establishment retries are
//	                    dropped immediately, so a logical request costs 3 dials
//	                    instead of 21.
//	circuitOpen         the predicate ladder A uses to stop replaying.
//	circuitFailover     substitutes another usable profile for the call while the
//	                    configured one cools down — in memory only, no row, no
//	                    cursor, no config write.
//	circuitPass         clears the streak on success (exactly llmpool.Pool.Pass),
//	                    so a flaky-but-working provider is not eventually skipped.
//
// Reuse, not rebuild: no new counter, no new clock, no new store, no new table.
// The half-open probe IS the Registry's existing `OpenUntil` expiry, and the
// cooling-off ladder is its existing backoff. Nothing here changes the threshold
// the POOL trips on, the ladder itself, or the DB policy row.
//
// Rollback: ARTEX_LLM_CIRCUIT_FAILS=0 disables every branch below and restores the
// pre-F251 bytes (21-attempt ladder, 20-replay ladder, no breaker consult, no
// failover-on-open).

import (
	"context"
	"fmt"
	"log"
	"os"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/Autumn-27/artex/llmpool"
	"github.com/Autumn-27/norma/llm"
)

const (
	// llmCircuitFailsEnv overrides the consecutive-transient-failure threshold.
	// Unset = keep the process policy (db.LLMRetryPolicy.Breaker, default 3).
	// 0 or negative = OFF (the rollback switch). A separate knob from the policy
	// row on purpose: the policy lives in the database, and an operator facing an
	// outage needs a rollback that needs no settings change.
	llmCircuitFailsEnv = "ARTEX_LLM_CIRCUIT_FAILS"
	// llmCircuitTTLEnv pins a FIXED cooling-off window. Unset = keep the existing
	// 1m/5m/30m ladder, whose first rung is already 60s — matching the observed
	// upstream recovery time. Later trips back off further on purpose: a profile
	// that keeps failing should be probed less often, not more.
	llmCircuitTTLEnv = "ARTEX_LLM_CIRCUIT_TTL"
	// llmCircuitPacingEnv (F260, defect 1) makes a RATE-LIMITED failure stop
	// tripping the breaker: it is recorded as pacing only, and the call backs off on
	// the F204 concurrency ladder and re-dials the SAME provider.
	//
	// Unset/OFF by default, deliberately: R327 proved the current behaviour is wrong
	// for throttles, but switching the breaker's reaction on is a behavioural change
	// on the failure path of every request, and a fork that changes production
	// semantics by being silent is exactly what this project's rollout rule forbids.
	// Opt in with `ARTEX_LLM_CIRCUIT_PACING=1`.
	llmCircuitPacingEnv = "ARTEX_LLM_CIRCUIT_PACING"
	// llmCircuitStableEnv (F260, defect 2) is the stable window: how long a profile
	// must stay trip-free before a success may forget its ladder rung. Unset/0 = the
	// historical behaviour, where Pass deletes the row and Trips is always zero at
	// the next trip — i.e. the ladder never leaves its first rung (R327: 61/61 trips
	// cooled exactly 1m0s). Opt in with e.g. `ARTEX_LLM_CIRCUIT_STABLE=10m`.
	llmCircuitStableEnv = "ARTEX_LLM_CIRCUIT_STABLE"
)

// llmCircuitGate is the resolved gate. The zero value (enabled=false) makes every
// method below a no-op — that is the pre-F251 code path, byte for byte.
//
// F260 adds two independent switches, and BOTH default to off so that an unset
// environment is byte-for-byte the pre-F260 behaviour:
//
//	pacing  throttle → not a fault (see noteAttemptFailure)
//	stable  success → keeps the ladder rung for this long (see Registry.Pass)
type llmCircuitGate struct {
	enabled bool
	fails   int           // threshold in force (informational; counting is Registry.Trip's)
	ttl     time.Duration // cooling-off in force (informational)
	pacing  bool          // F260 defect 1
	stable  time.Duration // F260 defect 2
}

// resolveLLMCircuitGate layers the two environment knobs over the configured
// policy and returns the gate plus the effective threshold/cooldown.
//
// An UNSET environment keeps the fix enabled: this defect cost 84 minutes of a
// stopped deployment, so silence must not mean "off". The escape hatch is an
// explicit 0. Invalid values log and fall back to the policy rather than guess.
func resolveLLMCircuitGate(failsRaw, ttlRaw string, policyFails int, policyTTL time.Duration) (gate llmCircuitGate, fails int, ttl time.Duration) {
	gate.enabled = true
	fails, ttl = policyFails, policyTTL

	if raw := strings.TrimSpace(failsRaw); raw != "" {
		n, err := strconv.Atoi(raw)
		switch {
		case err != nil:
			log.Printf("[llm-circuit] 忽略非法 %s=%q: %v —— 沿用熔断策略(阈值=%d)", llmCircuitFailsEnv, raw, err, fails)
		case n <= 0:
			// 0/negative = rollback. The POOL keeps its own breaker; only this gate
			// (count-from-attempt + stop-replay + failover-on-open) is switched off.
			gate.enabled = false
		default:
			fails = n
		}
	}
	if raw := strings.TrimSpace(ttlRaw); raw != "" {
		d, err := time.ParseDuration(raw)
		switch {
		case err != nil:
			log.Printf("[llm-circuit] 忽略非法 %s=%q: %v —— 沿用冷却梯度", llmCircuitTTLEnv, raw, err)
		case d < 0:
			log.Printf("[llm-circuit] 忽略负值 %s=%q —— 沿用冷却梯度(用 %s=0 关闭整个闸门)",
				llmCircuitTTLEnv, raw, llmCircuitFailsEnv)
		case d > 0:
			ttl = d
		}
	}
	gate.fails, gate.ttl = fails, ttl
	return gate, fails, ttl
}

// resolveLLMCircuitF260 layers the two F260 switches (pacing, stable window) over
// the resolved gate. Split from resolveLLMCircuitGate so the F251 gate keeps its
// existing signature and tests, and so "the gate is enabled" and "the F260
// behaviours are on" stay independently readable.
//
// Both default to OFF: an unset environment reproduces the pre-F260 behaviour
// exactly, which is what lets this ship without changing production semantics
// until an operator turns it on. An ENABLED gate is required for either — a
// disabled gate returns early everywhere, so honouring them there would be a lie.
//
// Invalid values log and fall back to off rather than guess: a typo in a
// behavioural switch must fail conservative, not silently enable something.
func (g llmCircuitGate) withF260(pacingRaw, stableRaw string) llmCircuitGate {
	if !g.enabled {
		return g
	}
	if raw := strings.TrimSpace(pacingRaw); raw != "" {
		switch strings.ToLower(raw) {
		case "1", "true", "on", "yes":
			g.pacing = true
		case "0", "false", "off", "no":
			g.pacing = false
		default:
			log.Printf("[llm-circuit] 忽略非法 %s=%q —— 保持关闭(限流仍按失败计)", llmCircuitPacingEnv, raw)
		}
	}
	if raw := strings.TrimSpace(stableRaw); raw != "" {
		d, err := time.ParseDuration(raw)
		switch {
		case err != nil:
			log.Printf("[llm-circuit] 忽略非法 %s=%q: %v —— 保持关闭(成功即清零退避档位)", llmCircuitStableEnv, raw, err)
		case d <= 0:
			g.stable = 0 // explicit 0 = off, same as unset
		default:
			g.stable = d
		}
	}
	return g
}

// applyLLMCircuitGate resolves the gate and pushes the effective threshold and
// cooldown into the existing registry. This is the ONLY caller of SetPolicy, so the
// gate and the pool can never disagree about either knob.
//
// With both environment knobs unset it passes the policy's own values through —
// exactly what applyRetryPolicy used to do — so the default path is unchanged and
// an operator's database policy keeps working untouched.
func (s *Server) applyLLMCircuitGate() {
	if s == nil || s.llmHealth == nil {
		return
	}
	bc := s.retryPolicy().Breaker
	gate, fails, ttl := resolveLLMCircuitGate(
		os.Getenv(llmCircuitFailsEnv), os.Getenv(llmCircuitTTLEnv), bc.Attempts, bc.Interval())
	gate = gate.withF260(os.Getenv(llmCircuitPacingEnv), os.Getenv(llmCircuitStableEnv))

	// 0 keeps the registry's built-in default/ladder; a negative Attempts (-1 =
	// "transient failures never trip") passes through unchanged, so an operator's
	// explicit policy is never widened.
	s.llmHealth.SetPolicy(fails, ttl)
	// F260 · defect 2. The stable window lives on the REGISTRY, not the gate: Pass is
	// called by llmpool.Pool too, and a rung must not be forgotten or remembered
	// differently depending on which layer observed the success.
	s.llmHealth.SetStableWindow(gate.stable)

	gate.fails = fails
	if gate.fails == 0 {
		// 0 means "use the registry's built-in default", which is this many
		// consecutive transient failures. Kept in step with llmpool.softTripAfter;
		// informational only (the counting is Registry.Trip's).
		gate.fails = 3
	}
	s.circuitMu.Lock()
	s.llmCircuit = gate
	s.circuitMu.Unlock()

	if !gate.enabled {
		// Announced, because a silently disabled fix is indistinguishable from a
		// fix that does not work.
		log.Printf("[llm-circuit] 已按 %s=0 关闭同 provider 熔断闸门(回退到 F251 之前的行为)", llmCircuitFailsEnv)
		return
	}
	if strings.TrimSpace(os.Getenv(llmCircuitFailsEnv)) != "" || strings.TrimSpace(os.Getenv(llmCircuitTTLEnv)) != "" {
		log.Printf("[llm-circuit] 同 provider 熔断闸门已启用：连续失败阈值=%d，冷却=%s（%s / %s 覆盖）",
			gate.fails, orLadder(ttl), llmCircuitFailsEnv, llmCircuitTTLEnv)
	}
	// F260: announce BOTH F260 behaviours in one line every time the gate is
	// (re)applied, in their resolved state — including "off". A behavioural switch
	// whose current value can only be inferred from its absence is the same
	// silent-defect class this file was written to end: an operator must be able to
	// read from the log which semantics the running process actually has.
	log.Printf("[llm-circuit] F260 开关：限流不熔断(pacing)=%s，退避档位稳定窗口(stable)=%s（%s / %s；留空=旧行为）",
		onOff(gate.pacing), orOff(gate.stable), llmCircuitPacingEnv, llmCircuitStableEnv)
}

// isLogPow2 reports whether n is 1, 2, 4, 8, … — the throttle log's sampling
// schedule. Pure and branch-free enough to sit on a failure path.
func isLogPow2(n int) bool { return n > 0 && n&(n-1) == 0 }

// onOff renders a boolean switch for the log above.
func onOff(b bool) string {
	if b {
		return "开启"
	}
	return "关闭"
}

// orOff renders a zero duration (i.e. "off") readably.
func orOff(d time.Duration) string {
	if d <= 0 {
		return "关闭"
	}
	return d.String()
}

// orLadder renders a zero (i.e. "use the built-in ladder") cooldown readably.
func orLadder(d time.Duration) string {
	if d <= 0 {
		return "1m/5m/30m 梯度"
	}
	return d.String()
}

// gateSnapshot reads the resolved gate under the lock.
func (s *Server) gateSnapshot() llmCircuitGate {
	if s == nil {
		return llmCircuitGate{}
	}
	s.circuitMu.Lock()
	defer s.circuitMu.Unlock()
	return s.llmCircuit
}

// providerIsPool reports whether this provider already owns breaker bookkeeping.
// When it does the gate must NOT count the same failure again: llmpool.Pool already
// calls Trip/Pass for every member, so double counting would halve the effective
// threshold (3 → 2 real failures) and make the conservative default less
// conservative than documented.
func providerIsPool(prov llm.Provider) bool {
	_, ok := prov.(*llmpool.Pool)
	return ok
}

// circuitEligible reports whether this gate may consult/count the breaker for a
// selection. profileID <= 0 (agent-binding and global selections) have no
// task-chain breaker row to own, and a pool-managed provider already counts.
func (s *Server) circuitEligible(sel taskLLMSelection) bool {
	if s == nil || s.llmHealth == nil || sel.profileID <= 0 || providerIsPool(sel.provider) {
		return false
	}
	return s.gateSnapshot().enabled
}

// circuitOpen reports whether this profile is inside a cooling-off window. A
// disabled gate, a nil registry or a non-profile selection answers false, i.e.
// "keep going" — the historical behaviour.
func (s *Server) circuitOpen(profileID int64) bool {
	if s == nil || s.llmHealth == nil || profileID <= 0 || !s.gateSnapshot().enabled {
		return false
	}
	return s.llmHealth.IsOpen(profileID)
}

// noteAttemptFailure counts ONE transient attempt failure into the shared registry
// and reports whether the breaker is now open (i.e. the ladder must stop replaying).
//
// hard=false is correct: every failure reaching this point is transient by
// definition (the caller has already classified it — 429/5xx/reset/watchdog).
// Deterministic failures (401/402/404) never reach the retry branches at all and
// trip on their own hard path inside llmpool.
//
// The threshold therefore means "N consecutive upstream failures", which is exactly
// what R310 asked for, instead of "N fully exhausted 21-attempt ladders".
func (s *Server) noteAttemptFailure(sel taskLLMSelection, cause error) bool {
	if cause == nil || !s.circuitEligible(sel) {
		return false
	}
	// F260 · defect 1 (false trips): a THROTTLE is not a fault. R327 measured 95% of
	// production trips caused by `gateway_concurrency_limit` (69%) or `status 429`
	// (26%), and — decisively — the same profile served a request successfully
	// within 1–46s (median 7s) after 33/33 of them. Cooling a provider for a minute
	// because it asked us to slow down is the wrong remedy, and it rerouted work off
	// a healthy profile. So when pacing is enabled, a rate-limited failure is
	// recorded as pacing ONLY: no Fails, no Trips, no OpenUntil, and no failover.
	// The caller then backs off on F204's concurrency ladder and re-dials the SAME
	// provider, which is the correct answer to "please retry later".
	//
	// When pacing is OFF this branch is skipped entirely, so the old counting is
	// untouched — that is the rollback switch, not a fallback.
	if s.gateSnapshot().pacing && llm.IsRateLimitedFailure(cause.Error()) {
		n := s.llmHealth.Pace(sel.profileID, cause.Error())
		// Logged on a 1/2/4/8… schedule, not per event. A throttle is the COMMON
		// case (production: 1794 hits of this exact wording), so one line each would
		// bury the log — the reason the R327 evidence had to be counted rather than
		// read. Powers of two keep the first few visible (an operator sees the very
		// first throttle) while a storm costs ~20 lines instead of thousands.
		if isLogPow2(n) {
			log.Printf("[llm-circuit] task %s profile #%d 限流（非故障）→ 不熔断，退避后重试同一 provider（累计限流 %d 次）: %v",
				sel.taskID(), sel.profileID, n, cause)
		}
		return false
	}
	// TripProbe, not Trip: it keeps ordinary soft counting for a profile with no
	// history (so one transient failure still cannot trip) but re-opens at once
	// when a half-open probe fails, which is the classic breaker contract and
	// what stops every TTL from costing a fresh threshold of dials.
	if s.llmHealth.TripProbe(sel.profileID, cause.Error()) {
		// Logged only on the closed→open transition, exactly like Pool does.
		st := s.llmHealth.Get(sel.profileID)
		log.Printf("[llm-circuit] task %s profile #%d 连续失败达阈值 %d → 熔断，冷却 %v（第 %d 档）；立即停止重试并交故障转移: %v",
			sel.taskID(), sel.profileID, s.gateSnapshot().fails,
			st.OpenUntil.Sub(time.Now()).Round(time.Second), st.Trips, cause)
	}
	return s.llmHealth.IsOpen(sel.profileID)
}

// circuitPass clears the streak after a success, mirroring llmpool.Pool.Pass.
func (s *Server) circuitPass(sel taskLLMSelection) {
	if !s.circuitEligible(sel) {
		return
	}
	s.llmHealth.Pass(sel.profileID)
}

// gateContext attaches the SDK-side retry gate for this selection. A no-op (the
// original ctx) when the gate is off, which keeps the pre-F251 behaviour exact.
func (s *Server) gateContext(ctx context.Context, sel taskLLMSelection) context.Context {
	if !s.circuitEligible(sel) {
		return ctx
	}
	// One closure per logical call, bound to the profile it is actually dialing.
	// Each failed attempt is counted; once the breaker opens the remaining attempts
	// of the budget are dropped, so a 502 storm costs 3 dials instead of 21.
	//
	// F260 · defect 3 (attribution): the closure used to rebuild the selection as
	// `taskLLMSelection{profileID: profileID}`, which dropped the task handle — so
	// the trip line logged `task ?` for every failure reported through the SDK loop.
	// R327 read 32 of 102 circuit lines that way, i.e. a third of the breaker's
	// decisions could not be attributed to any task. The whole sel is captured now
	// (the closure closes over the parameter itself, which is already a copy and is
	// never mutated afterwards), so the task handle survives to the trip line.
	profileID := sel.profileID
	pacing := s.gateSnapshot().pacing
	throttles := 0 // this loop's own throttle count; see pacingBudget below
	return llm.WithRetryGate(ctx, func(failure string) bool {
		if profileID <= 0 {
			return true // selection changed under us; never break the loop on a stale id
		}
		cause := fmt.Errorf("%s", failure)
		// F260: pacing takes throttles OUT of the breaker, which would otherwise hand
		// the loop back its full budget — undoing F251's whole point (3 dials instead
		// of 21). So the pacing gate carries its OWN per-loop ceiling: past it, the
		// loop stops and the caller's failover layer takes over, exactly as a trip
		// would have done. The breaker stays closed (the provider is not broken), but
		// one logical request still cannot spend an unbounded budget on a busy one.
		if pacing && llm.IsRateLimitedFailure(failure) {
			throttles++
			if throttles > maxPacedRetries {
				log.Printf("[llm-circuit] task %s profile #%d 本次调用限流已重试 %d 次 → 停止重试交故障转移（熔断器保持关闭）",
					sel.taskID(), profileID, maxPacedRetries)
				return false
			}
		}
		return !s.noteAttemptFailure(sel, cause)
	})
}

// maxPacedRetries bounds how many THROTTLE re-attempts one logical call may spend
// while F260 pacing keeps the breaker out of the decision. Deliberately the same
// small number as the breaker threshold that used to stop this loop: a throttle
// clears in seconds, so three paced retries — each on F204's 1.5s-and-up ladder —
// covers the observed recovery time (median 7s) without letting one request grind.
const maxPacedRetries = 3

// circuitFailover answers "the configured profile is cooling down — what should
// this call run on instead?". ok=false keeps the historical behaviour (surface the
// error), which is what an empty pool or an all-cooling pool must do.
//
// Preference order, both read-only:
//  1. another member of the task's OWN chain that is not cooling down — a
//     multi-member chain already had this order chosen by the user;
//  2. otherwise, for a chain of exactly ONE member (which has no next entry of its
//     own), a global pool member that is not cooling down — the R217 borrow shape.
//     F268/R332: this arm additionally requires R217's two operator gates to pass
//     (borrow switch on AND the chain exhausted, i.e. ActiveID == nil); see
//     planCircuitFailover.
//
// Nothing is written: no task_llm_profiles row, no cursor, no config, and no DB
// call on the decision path when the breaker is CLOSED. The chain is read through
// chainFn, which callers supply lazily (F262/R317): the earlier signature took an
// already-evaluated taskLLMState, so the argument was computed on EVERY call —
// r.chainState() is a GetTask, i.e. four SQL round-trips (tasks + the three
// hydrateTaskContext queries) per LLM call, against a 0.17% hit rate. F251 wired it
// as a plain argument, so that cost was paid whether or not a breaker ever opened;
// the "no DB call on the decision path" sentence above was therefore not true.
// Evaluating chainFn AFTER the IsOpen check keeps the claim honest and leaves the
// cold path at exactly one registry lookup. The candidate list for the borrow shape
// is still the 10s-TTL cache R217 already maintains.
//
// A chain of two or more members whose every member is cooling down returns
// ok=false: R217 deliberately treats that as a genuine "every configured candidate
// is dead" verdict, and this file does not weaken that rule.
//
// F268/R332: a borrow the gates refuse also returns ok=false, which routes the call
// back to the historical hard stop (the error surfaces) instead of silently moving
// the work to a profile the user did not configure.
func (s *Server) circuitFailover(base taskLLMSelection, chainFn func() taskLLMState) (taskLLMSelection, bool) {
	if !s.gateSnapshot().enabled || base.profileID <= 0 || s.llmHealth == nil {
		return taskLLMSelection{}, false
	}
	if !s.llmHealth.IsOpen(base.profileID) {
		return taskLLMSelection{}, false // healthy, or the window just expired → probe it
	}
	// Cooling down: only NOW is the task's persisted chain worth a DB read, because
	// only now can it change the answer.
	state := taskLLMState{}
	if chainFn != nil {
		state = chainFn()
	}
	var candidates []int64
	if len(state.ProfileIDs) == 1 {
		candidates = s.borrowCandidateIDs() // borrowed pool members (R217's list)
	}
	// F268/R332: pass R217's two operator gates alongside the chain. state was read
	// above, so ActiveID is free; taskChainBorrowEnabled() is the same package-level
	// switch task_llm_starve.go:83 reads (an env read, never SQL), so a test can pin
	// it exactly the way R217's own tests do.
	id, borrowed, ok := planCircuitFailover(base.profileID, state.ProfileIDs, candidates,
		s.llmHealth.IsOpen, func(cid int64) bool {
			_, _, built := s.providerForProfile(cid)
			return built
		}, taskChainBorrowEnabled(), state.ActiveID)
	if !ok {
		return taskLLMSelection{}, false
	}
	return s.circuitSelectionFor(base, id, borrowed)
}

// planCircuitFailover is the whole failover DECISION, dependency-free so it is
// testable without a database or a provider cache: given the cooling profile, the
// task's own chain, the global borrow candidates and two predicates, return the
// profile to substitute.
//
// Order: the task's own chain first (the user's configured order), then — ONLY for
// a single-member chain, which has no next entry — the global borrow candidates. A
// chain of two or more members whose every entry is open returns ok=false: R217
// deliberately treats that as "every configured candidate is dead".
//
// F268/R332: the BORROW arm carries R217's two operator gates, because the breaker
// is a second route into the same decision and it may not be a way around them.
// taskChainBorrowPlan (task_llm_starve.go) refuses to borrow unless
//   - borrowEnabled (the ARTEX_TASK_CHAIN_BORROW escape hatch is on), and
//   - activeID == nil (the chain is genuinely exhausted; a non-nil ActiveID means
//     the configured member is still authoritative and must not be replaced).
//
// Both are passed in from the already-read state, so this stays a pure function
// and costs no extra SQL. Without them the breaker silently substituted global
// pool members for chains that R217 considers healthy or that the operator
// explicitly switched off — R332 proved both from the production log.
//
// The own-chain arm is NOT gated: choosing the user's own next configured member is
// what a multi-member chain is for, and R217 does not gate it either.
func planCircuitFailover(base int64, chain, candidates []int64, open func(int64) bool, build func(int64) bool,
	borrowEnabled bool, activeID *int64) (id int64, borrowed, ok bool) {
	for _, cid := range chain {
		if cid <= 0 || cid == base || (open != nil && open(cid)) || (build != nil && !build(cid)) {
			continue
		}
		return cid, false, true
	}
	if len(chain) == 1 && borrowEnabled && activeID == nil {
		for _, cid := range candidates {
			if cid <= 0 || cid == base || (open != nil && open(cid)) || (build != nil && !build(cid)) {
				continue
			}
			return cid, true, true
		}
	}
	return 0, false, false
}

// circuitSelectionFor builds a selection on another profile, announcing the switch
// once per (task, from, to). The borrowed flag keeps R217's borrowed-failure path
// working for the substitute — it has no chain row to advance, so its failures go
// to the breaker, which is exactly what this file is about.
func (s *Server) circuitSelectionFor(base taskLLMSelection, id int64, borrowed bool) (taskLLMSelection, bool) {
	prov, cfg, ok := s.providerForProfile(id)
	if !ok {
		return taskLLMSelection{}, false // cannot build → not a usable substitute
	}
	sel := base
	sel.profileID, sel.provider, sel.retry = id, prov, cfg.Retry
	sel.borrowed = borrowed
	// Guard scope stays "profile:<id>": the substitute is a real profile and the
	// shared same-provider streak (F197) must bound it like any other.
	sel.guardScope = ""
	if base.task != nil && base.task.ID != "" {
		key := base.task.ID + "/" + strconv.FormatInt(base.profileID, 10) + ">" + strconv.FormatInt(id, 10)
		if _, seen := circuitSwitched.LoadOrStore(key, struct{}{}); !seen {
			kind := "本任务链"
			if borrowed {
				kind = "全局池成员(借用，仅内存生效、不改配置)"
			}
			log.Printf("[llm-circuit] task %s: profile #%d 冷却中，本次调用改用%s profile #%d",
				base.task.ID, base.profileID, kind, id)
		}
	}
	return sel, true
}

// circuitSwitched dedupes the announcement: one line per (task, from, to). The
// switch is re-decided on every call, so logging each one would flood the log with
// the same fact; logging each distinct pair keeps a rotation visible.
var circuitSwitched sync.Map

// resetCircuitSwitched clears the dedupe set (tests only).
func resetCircuitSwitched() { circuitSwitched = sync.Map{} }

// taskLLMCircuitHooks lets the free ladder functions (streamTaskLLM /
// completeTaskLLM) reach the gate. Every field may be nil, and a nil hook set is
// exactly the pre-F251 behaviour — which is also what the F197/F204 tests that
// build a bare taskLLMStreamHooks keep getting.
type taskLLMCircuitHooks struct {
	// note counts one attempt failure; true = breaker is open, stop replaying.
	note func(taskLLMSelection, error) bool
	// open reports whether the selection's profile is cooling down.
	open func(taskLLMSelection) bool
	// failover substitutes another profile while the current one cools down.
	failover func(taskLLMSelection) (taskLLMSelection, bool)
	// pass clears the streak after a success.
	pass func(taskLLMSelection)
	// backoff resolves the same-provider retry wait (F260). nil = the historical
	// ladder selection, byte for byte; a non-nil hook lets the pacing switch widen
	// which failures run on the slow, jittered concurrency ladder.
	backoff func(func(int) time.Duration, int, error) time.Duration
}

// retryWait is the nil-tolerant form of backoff. It returns the wait before the
// next same-provider attempt, preserving the pre-F260 selection when unwired.
func (h taskLLMCircuitHooks) retryWait(backoff func(int) time.Duration, attempt int, cause error) time.Duration {
	if h.backoff == nil {
		return taskLLMRetryBackoff(backoff, attempt, cause)
	}
	return h.backoff(backoff, attempt, cause)
}

// note is the nil-tolerant form of note.
func (h taskLLMCircuitHooks) noteFail(sel taskLLMSelection, cause error) bool {
	return h.note != nil && h.note(sel, cause)
}

// isOpen is the nil-tolerant form of open.
func (h taskLLMCircuitHooks) isOpen(sel taskLLMSelection) bool {
	return h.open != nil && h.open(sel)
}

// tryFailover is the nil-tolerant form of failover.
func (h taskLLMCircuitHooks) tryFailover(sel taskLLMSelection) (taskLLMSelection, bool) {
	if h.failover == nil {
		return taskLLMSelection{}, false
	}
	return h.failover(sel)
}

// passed is the nil-tolerant form of pass.
func (h taskLLMCircuitHooks) passed(sel taskLLMSelection) {
	if h.pass != nil {
		h.pass(sel)
	}
}

// maxCircuitFailovers bounds how many times ONE call may be re-routed because its
// profile is cooling down. Failover is only offered for a profile that is already
// open, and each substitute is a different profile, so the set shrinks
// monotonically; this ceiling only stops a pathological pool from looping. It is
// deliberately the same order as the R217 borrow ceiling.
const maxCircuitFailovers = 8
