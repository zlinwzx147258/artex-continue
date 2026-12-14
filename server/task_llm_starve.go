package server

// R217 — single-member task chain starvation: runtime borrow of a global pool
// member.
//
// The problem this file addresses is NOT a missing failover step inside a chain;
// it is that a chain of exactly one member has no failover step at all.
//
//  * A task's LLM chain lives in task_llm_profiles (ordered by position) and is
//    resolved by taskLLMRuntime.current(), which reads the persisted cursor
//    tasks.active_llm_profile_id and calls providerForProfile directly. Task
//    chains never go through poolChain (R192): poolChain only serves
//    poolForActive / poolForBinding, and it returns nil below two members
//    anyway, so a single-member task chain can never acquire breaker management
//    or a fallback of its own.
//  * When the last member is marked quota_exhausted,
//    markTaskLLMProfileQuotaExhausted looks for a ready entry after that
//    position, finds none, and writes active_llm_profile_id = NULL. That NULL is
//    the persisted end-of-chain marker (hydrateTaskContext documents it).
//  * current() turns that NULL into taskLLMError{chainExhausted: true}, and
//    taskRuntimeAvailable() reports the unbound roles as unrunnable, so the
//    planner resolver hands the engine a nil planner and the planning loop idles:
//    "[planner] task <id> 无可用 LLM … 规划循环空转". Nothing ever clears the
//    marker, so the task stays parked until a restart or a manual chain edit.
//
// Production measurement (R217, read-only): 4 of the 5 tasks that own a chain
// have a single member (task 10 is the only multi-member one). Single-member
// chains are the common shape, not an edge case.
//
// The hard stop is deliberate and this file does not remove it. The documented
// reason is that an exhausted chain must not silently fall through to the
// global provider, because that would let a task quietly run on a profile the
// user did not choose for it. Borrowing keeps that guarantee:
//
//   - it is consulted ONLY at the exhausted marker (non-empty chain, nil cursor,
//     exactly one member) — every other shape is untouched, and a chain with two
//     or more members keeps its current hard stop;
//   - it never writes to the database: the configured chain, its statuses and
//     its cursor stay exactly as they are, so the moment the user's own profile
//     becomes ready again the marker clears and the borrow path stops being
//     taken;
//   - it is announced: one log line per (task, borrowed profile) pair, naming
//     the task, the starved profile and the borrowed one;
//   - it is switchable: ARTEX_TASK_CHAIN_BORROW=0|false|off|no turns it off and
//     restores the pre-R217 behaviour byte for byte.
//
// The borrowed member comes from PoolProfiles() — the same ordered, keyed,
// non-excluded list the global pool itself builds from — so a borrowed run uses
// a profile the deployment already considers a legitimate global backend.

import (
	"log"
	"os"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/Autumn-27/artex/db"
)

// taskChainBorrowEnv switches the runtime borrow. Default on; any of
// 0/false/off/no disables it. It is an operator escape hatch, never a
// configuration the task itself needs, so an unset environment keeps the fix.
const taskChainBorrowEnv = "ARTEX_TASK_CHAIN_BORROW"

// parseEnvSwitch interprets a boolean environment value with an explicit
// default for the unset and unrecognised cases. Split out from the lookup so the
// accepted spellings are testable without touching the process environment.
func parseEnvSwitch(raw string, def bool) bool {
	switch strings.TrimSpace(strings.ToLower(raw)) {
	case "1", "true", "on", "yes", "y":
		return true
	case "0", "false", "off", "no", "n":
		return false
	default:
		return def
	}
}

// taskChainBorrowEnabled is a variable so a test can pin the decision instead of
// depending on the environment it happens to run in.
var taskChainBorrowEnabled = func() bool {
	return parseEnvSwitch(os.Getenv(taskChainBorrowEnv), true)
}

// taskChainBorrowPlan is the whole decision, as a pure function: given the
// task's persisted chain state, the ordered global candidates, the switch, and
// the breaker predicate, it returns the profile to borrow (ok=false = keep the
// historical hard stop).
//
// Every gate here is load-bearing:
//
//   - enabled=false reproduces the old behaviour exactly;
//   - len(ProfileIDs) != 1 is the core restriction: a chain with two or more
//     members already has its own failover, so its exhaustion is a genuine
//     "every configured candidate is dead" verdict and must stay a hard stop.
//     An empty chain never reaches here (current() uses the global provider);
//   - ActiveID != nil means the chain is NOT exhausted, so the configured
//     profile is still authoritative and must not be replaced;
//   - own is excluded so a borrow can never be the starved member itself;
//   - open filters members the process-wide breaker already considers dead, so
//     the borrow rotates instead of re-picking a profile that just failed.
func taskChainBorrowPlan(state taskLLMState, candidates []int64, enabled bool, open func(int64) bool) (int64, bool) {
	if !enabled || len(state.ProfileIDs) != 1 || state.ActiveID != nil {
		return 0, false
	}
	own := state.ProfileIDs[0]
	for _, id := range candidates {
		if id <= 0 || id == own {
			continue
		}
		if open != nil && open(id) {
			continue
		}
		return id, true
	}
	return 0, false
}

// borrowCandidateTTL bounds how long the ordered candidate list is reused.
//
// The list comes from a database query, and the borrow decision is consulted on
// every planner wake-up (taskRuntimeAvailable → the authoritative agent
// resolver), so re-querying per call would put a SELECT in front of the planner
// loop. The cache only decides WHICH fallback is offered: the configured chain
// is still read from the database on every current() call, so a stale entry here
// can never override the user's configuration.
const borrowCandidateTTL = 10 * time.Second

// borrowCandidates caches the ordered pid list of PoolProfiles(). Process-wide
// like s.llmHealth: it describes the global pool, not one task.
var borrowCandidates struct {
	mu      sync.Mutex
	ids     []int64
	fetched time.Time
}

// borrowCandidateIDs returns the ordered global candidate ids, newest fetch wins.
// nil when no database is wired (tests, early startup) — no candidates means the
// hard stop is preserved untouched.
func (s *Server) borrowCandidateIDs() []int64 {
	if s == nil || s.m == nil || s.m.pg == nil {
		return nil
	}
	borrowCandidates.mu.Lock()
	defer borrowCandidates.mu.Unlock()
	if !borrowCandidates.fetched.IsZero() && time.Since(borrowCandidates.fetched) < borrowCandidateTTL {
		return append([]int64(nil), borrowCandidates.ids...)
	}
	profs, err := s.m.pg.PoolProfiles()
	if err != nil {
		log.Printf("[task-chain-borrow] 读取全局可用链失败: %v", err)
		return nil
	}
	ids := make([]int64, 0, len(profs))
	for _, p := range profs {
		ids = append(ids, p.ID)
	}
	borrowCandidates.ids, borrowCandidates.fetched = ids, time.Now()
	return append([]int64(nil), ids...)
}

// invalidateBorrowCandidates drops the cached list. Called wherever the global
// chain changed shape (profile saved/deleted, pool toggled) so the very next
// borrow decision sees the new order instead of waiting out the TTL.
func invalidateBorrowCandidates() {
	borrowCandidates.mu.Lock()
	borrowCandidates.ids, borrowCandidates.fetched = nil, time.Time{}
	borrowCandidates.mu.Unlock()
}

// borrowBreakerOpen reports whether the process-wide breaker considers this
// profile dead. nil registry (tests) means "nothing is known to be broken".
func (s *Server) borrowBreakerOpen(id int64) bool {
	if s == nil || s.llmHealth == nil {
		return false
	}
	return s.llmHealth.IsOpen(id)
}

// borrowLogged dedupes the announcement: one line per (task, borrowed profile).
// A borrow is re-decided on every LLM call, so logging each one would flood the
// log with the same fact; logging each distinct pair keeps a rotation visible.
var borrowLogged sync.Map // "taskID/profileID" -> struct{}

// borrowExhaustedSelection resolves the borrow for an exhausted single-member
// chain. base carries the task handle and chain revision current() already
// resolved, so the returned selection keeps the same audit identity.
//
// Returns ok=false (and the caller keeps the hard stop) when the borrow is off,
// the chain is not a single-member exhausted one, no candidate is eligible, or
// the candidate's provider cannot be built.
func (s *Server) borrowExhaustedSelection(base taskLLMSelection, state taskLLMState) (taskLLMSelection, bool) {
	if !taskChainBorrowEnabled() {
		return taskLLMSelection{}, false
	}
	ids := s.borrowCandidateIDs()
	id, ok := taskChainBorrowPlan(state, ids, true, s.borrowBreakerOpen)
	if !ok {
		return taskLLMSelection{}, false
	}
	prov, cfg, built := s.providerForProfile(id)
	if !built {
		// The profile resolved from the pool but its provider could not be built
		// (missing key, bad format). Do not borrow it; the hard stop stands.
		log.Printf("[task-chain-borrow] task %s: 候选 profile #%d 无法构建 provider，放弃借用", base.taskID(), id)
		return taskLLMSelection{}, false
	}
	sel := base
	sel.profileID = id
	sel.provider = prov
	sel.retry = cfg.Retry
	sel.borrowed = true
	// Guard scope stays "profile:<id>": the borrowed member is a real profile and
	// the shared same-provider retry streak (F197) must bound it exactly like any
	// other profile-backed selection.
	sel.guardScope = ""
	if key := borrowLogKey(base, id); key != "" {
		if _, already := borrowLogged.LoadOrStore(key, struct{}{}); !already {
			log.Printf("[task-chain-borrow] task %s: 单成员链已耗尽(profile #%d)，临时借用全局链成员 #%d，仅内存生效、不改配置；%s=0 可关闭",
				base.taskID(), state.ProfileIDs[0], id, taskChainBorrowEnv)
		}
	}
	return sel, true
}

// borrowLogKey names the (task, borrowed profile) pair, or "" when the base
// selection has no task to name (then the caller logs nothing rather than a line
// nobody can attribute).
func borrowLogKey(base taskLLMSelection, borrowed int64) string {
	if base.task == nil || base.task.ID == "" {
		return ""
	}
	return base.task.ID + "/" + strconv.FormatInt(borrowed, 10)
}

// taskID returns the selection's task id, tolerating a nil task so callers can
// log before the handle is attached.
func (sel taskLLMSelection) taskID() string {
	if sel.task == nil {
		return "?"
	}
	return sel.task.ID
}

// noteBorrowedFailure records a quota failure of a BORROWED member in the
// process-wide breaker.
//
// It matters because the borrowed profile is not a row in task_llm_profiles:
// markTaskLLMProfileQuotaExhausted finds no entry, treats it as "the chain was
// edited while the request was in flight", and returns without changing any
// cursor. Without a breaker record the next current() call would borrow the same
// dead profile again, so the task would burn one LLM call per turn forever
// instead of failing over. Tripping here makes the next borrow skip it, exactly
// as the pool does for its own members (quota/401/402/404 are hard failures →
// immediate trip with the 1m/5m/30m ladder).
func (s *Server) noteBorrowedFailure(profileID int64, cause error) {
	if s == nil || s.llmHealth == nil || profileID <= 0 || cause == nil {
		return
	}
	if s.llmHealth.Trip(profileID, cause.Error(), true) {
		log.Printf("[task-chain-borrow] 借用成员 #%d 额度耗尽已熔断，后续借用将跳过它: %v", profileID, cause)
	}
}

// borrowedStateOf is a small helper for diagnostics/tests: the persisted chain
// state of a db.Task, in the shape the pure plan function takes.
func borrowedStateOf(pt *db.Task) taskLLMState {
	if pt == nil {
		return taskLLMState{}
	}
	return taskLLMState{
		ProfileID:     pt.LLMProfileID,
		ProfileIDs:    append([]int64(nil), pt.LLMProfileIDs...),
		ActiveID:      pt.ActiveLLMProfileID,
		ChainRevision: pt.LLMChainRevision,
	}
}
