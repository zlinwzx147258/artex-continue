package agent

// cold-digest §4/§5/§7: the Compactor ties the pure algorithms (coldgraph.go)
// to the store (db/digest.go) and the LLM. It runs in two modes:
//
//	maintain — cheap, synchronous, once per planner round: bump round_no,
//	           recompute hot/cold, stamp/clear cold_since_round (§2.3). This is
//	           the bookkeeping the planner does anyway; it never calls the LLM.
//	minor/major — background, off the planner hot path (§7): group cold nodes
//	           and compress each ≥2 block into a digest via the LLM. minor folds
//	           only the not-yet-covered cold set (tiered append); major re-derives
//	           the whole grouping from source and merges fragments (§5.1/§5.2),
//	           reusing bodies whose signature is unchanged (§5.3).
//
// Concurrency: one compaction per task at a time (mutex), ≥cooldown between runs,
// and a commit-time liveness recheck drops any member that revived while the body
// was being generated so a digest never covers a hot node.

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"os"
	"runtime/debug"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/Autumn-27/artex/db"
	"github.com/Autumn-27/norma/llm"
	"github.com/Autumn-27/norma/transcript"
)

// Compactor performs background cold-node compaction for many explorations.
type Compactor struct {
	prov     llm.Provider
	model    string
	params   coldParams
	n, m     int           // minor / major thresholds (§7 N=20, M=8)
	cooldown time.Duration // min gap between compactions per task (§7 60s)
	maxDur   time.Duration // hard cap on one background compaction
	// blockTimeout caps ONE block's LLM call (F212). 0 disables the per-block
	// deadline and reverts to "only maxDur bounds a block".
	blockTimeout time.Duration
	// blockConc is how many blocks compress concurrently (F212). 1 = serial,
	// which is the pre-F212 behaviour.
	blockConc int
	// commitBudget bounds the COMMIT phase of one parallel round (F219). It is
	// deliberately independent of maxDur: the LLM work is already finished (and
	// paid for) by the time this phase runs, so the round ctx expiring must not be
	// allowed to discard it, while the commit itself still needs a bound because
	// each commit does a liveness walk + a DB write. F221 threads this ctx into
	// those DB calls, so the bound now interrupts in-flight work rather than only
	// gating the start of the next block (see defaultCompactionCommitBudget).
	commitBudget time.Duration
	// poisonTTL is how long a permanently-failed block stays suppressed (F216).
	// Field rather than constant so the recovery window is tunable per deployment
	// (see compactionPoisonTTL) and so tests can compress time without sleeping.
	poisonTTL time.Duration
	// maxOut is the §4 body call's output budget in tokens (F228). It REPLACES the
	// hard-coded MaxTokens: 1500 that every compaction request used to carry, and
	// which truncated 36.0% of all body generations on the healthy profile
	// (p50 == 1500 exactly; see compactMaxOutEnv for the corrected measurement).
	// Field rather than constant so tests can compress the
	// ladder, and so compactMaxOut()'s env override is resolved once at construction
	// instead of per block. See compactMaxOutEnv for the measurement.
	maxOut int
	// poisonClears caps how many success-triggered releases ONE block signature may
	// receive before it is retired (F221/R212 P2). 0 = unlimited (exact F216
	// behaviour). Field rather than constant so tests can set it directly and an
	// operator can tune it (see compactionPoisonMaxClears).
	poisonClears int

	// F238/R251+R258: truncSuppress is the cross-round suppression table for blocks
	// that keep truncating. Deliberately SEPARATE from `poisoned` — clearPoisonOnSuccess
	// would erase it every round (see the const block above for why that matters).
	truncSuppress map[string]truncStreakEntry
	// truncStreak is the N consecutive rounds that arm a suppression.
	// truncStreakDisabled (-1) turns the whole mechanism off
	// (ARTEX_COMPACT_TRUNC_STREAK=0), restoring the pre-F238 every-round behaviour
	// for an operator who prefers it. Any positive value is that N; 0 means "unset"
	// and resolves to the default (see truncStreakOr).
	truncStreak int
	// truncTTL is how long an armed suppression lasts. A field so tests can compress
	// time instead of sleeping, and so the window is tunable per deployment.
	truncTTL time.Duration

	mu      sync.Mutex
	running map[int64]bool
	lastRun map[int64]time.Time
	// noopUntil backs off the MONOTONE major trigger (F391).
	//
	// major fires on `activeDigests >= c.m` (8). A task that has accumulated 569
	// digests can never fall back below 8, so without a back-off every planner
	// wake-up launches a major that re-derives an identical grouping and commits
	// nothing (production: 74ms every 10 minutes, seven consecutive rounds with
	// folded=0). A no-op round records a deadline here; until it passes, major is
	// skipped while minor (a genuine backlog signal) still runs.
	//
	// Deliberately time-based rather than a permanent latch: a no-op today does not
	// mean the graph will never change, and a new cold cluster must not be starved
	// forever. The window is bounded and self-clearing.
	noopUntil map[int64]time.Time
	// poisoned records blocks whose compression failed PERMANENTLY (see
	// llm.IsPermanentRequestError), keyed by block signature so a byte-identical
	// group is not re-sent on the next round. F192: the per-task cooldown re-armed
	// the same failing block every 60s forever — production re-sent one identical
	// request 321 times because every non-overflow error was treated as transient.
	// Keyed by signature (not member ids) so a block whose members change — e.g.
	// its summary was edited, bumping content_version — is retried, since a new
	// signature means a genuinely different request.
	poisoned map[string]poisonEntry
	// noThinking records upstreams that REJECTED an asserted thinking mode, keyed
	// by failover epoch (see llm.FailoverEpochOf). F204/R170: the (b) fallback is
	// per-REQUEST, but the rejection is a fact about the UPSTREAM, so every block
	// re-paid the same 400 first. Production (startup-b15.log) measured 127 such
	// 400s across 33 distinct blocks (up to 5 rounds each) while the poison map was
	// never consulted — the failures came back as "empty body from model", which is
	// not a permanent-request error, so foldBlock neither poisoned nor escalated.
	// Once an upstream is known to reject the mode, compress() omits it on the
	// FIRST attempt instead of asserting "disabled" and being refused again.
	noThinking map[string]bool
	// released counts how many times F216's "a neighbour succeeded, so retry now"
	// has RELEASED a given block signature (F221/R212 P2), keyed like poisoned.
	//
	// R212 confirmed the defect this bounds: a permanently-bad block sitting next
	// to any healthy block is released once per ROUND, because every round has a
	// success that clears the poison — so the "paid once" cost the F216 comment
	// claimed is actually "once per round, forever". Measured: 5 rounds → 5
	// releases, with the 1h TTL nowhere near expiry. That is the F192 retry storm
	// re-entering through the RECOVERY path instead of the TTL path.
	//
	// A signature is retired — further success-triggered releases refused — once it
	// has been released poisonClears times inside one TTL window. The counter has to
	// OUTLIVE the poison record (the record is deleted on release, so counting only
	// live records would reset to 0 every round and never reach the cap); the window
	// is therefore cleaned on the same clock as the poison itself.
	//
	// What is deliberately NOT counted, because it is what preserves recovery:
	//   - TTL expiry in blockPoisoned (time passing is new information), and
	//   - upstream epoch change in blockPoisoned (a different endpoint is a
	//     genuinely different request).
	// Both reset the counter via forgetReleases. See clearPoisonOnSuccess.
	released map[string]poisonRelease
	// F402 (AG-03): tracks in-flight background compactions per exploration so
	// CancelAndWait / Forget can interrupt and drain them on task delete/archive.
	active map[int64]*compactionRun
}

// compactionRun tracks one active background compaction goroutine (F402 / AG-03).
type compactionRun struct {
	cancel context.CancelCauseFunc
	done   chan struct{}
}

// poisonRelease is one signature's success-triggered release window (F221).
type poisonRelease struct {
	clears int       // releases since this window opened
	at     time.Time // when the window opened (first release)
}

// poisonEntry is why a block was abandoned, for the escalation log.
type poisonEntry struct {
	round int64     // round in which it failed
	at    time.Time // when it failed
	err   error
	// epoch is the upstream identity the failure was observed on
	// (llm.FailoverEpochOf), or "" when the provider cannot report one.
	//
	// F201 (R164 缺口⑤): a permanent rejection is a fact about ONE endpoint's
	// request validation, not about the block. Switching the task to another
	// profile is exactly the fix the escalation log asks the operator for, so the
	// record must stop applying when the resolved upstream changes. Keying on the
	// signature alone left a switched-to working profile at 0 calls for the whole
	// 6h TTL. See blockPoisoned.
	epoch string
}

// poisonedBlockTTL bounds how long a permanent failure is remembered, so a
// provider whose behaviour is later fixed (config change + restart, or a gateway
// rollout) recovers without needing an ARTEX restart to clear memory.
//
// F216/R207: this used to be the ONLY expiry, and it was 6h. The consequence was
// measured in production: an upstream 403 SUBSCRIPTION_NOT_FOUND at 15:56 poisoned
// 41 blocks; the subscription came back at 20:07, yet at 20:17 the same blocks were
// still skipped ("failed permanently ... 3h51m ago") and compaction had produced no
// digest for 4h57m. Nothing was wrong with the code — it was doing exactly what a
// 6h TTL says — but a 6h blind window after a 4h outage is a business outage, not a
// safety margin. The value is now a field (see compactionPoisonTTL), because the
// correct tradeoff is site-specific: the retry cost is bounded (one call per
// poisoned block per TTL) while the cost of NOT retrying is total.
//
// Retained as the package default so existing tests and unset deployments keep a
// single named value.
const poisonedBlockTTL = defaultCompactionPoisonTTL

// maxPoisonedBlocks bounds the poisoned map (see poisonBlock). Compaction groups
// are far coarser than nodes, so a real deployment holds tens, not thousands; the
// cap only matters when everything is failing at once.
const maxPoisonedBlocks = 4096

// F238/R251+R258 · cross-round suppression of a block that keeps truncating.
//
// THE DEFECT. Up to F232 a truncated block was only LOGGED (handleCompressError's
// truncatedOutputError branch returned after one log.Printf) — it was deliberately
// neither poisoned nor counted, because "the block is too big for the ceiling" is a
// size fact, not a permanent request rejection, and poisoning it would lock the
// block out for the whole 6h-then-1h TTL. That reasoning is still right about POISON.
// What it missed is that prepareBlock's poison check is the ONLY per-round skip
// gate, so a block left merely "cold" is re-selected by the very next round and
// re-pays the entire escalation ladder. The in-round ladder was bounded (3 calls) but
// nothing bounded the LADDER ACROSS ROUNDS: R251 measured the same block re-selected
// every round, forever, never committing a digest — the F192 retry-storm shape,
// merely capped at 3 calls per round instead of unbounded within one.
//
// WHY THIS IS NOT THE POISON MAP. Two independent reasons, and both are load-bearing:
//
//  1. clearPoisonOnSuccess deletes poison records the moment ANY neighbour commits
//     (F216). A permanently-oversize block sitting next to healthy ones therefore has
//     its suppression cleared once per round — R212 measured exactly that for poison
//     (5 rounds → 5 releases, TTL never reached). Reusing the poison map for
//     truncation would import that bug into a suppression that only exists to make
//     "every round" stop being the cost.
//  2. "Too big for the output ceiling" and "the request was rejected" are different
//     facts with different remedies (raise ARTEX_COMPACT_MAX_OUT / let other members
//     fold first, vs. fix the request shape). Sharing one table would also make the
//     per-upstream epoch rules and the release cap apply to the wrong fact.
//
// WHY A STREAK, NOT A SINGLE HIT. One truncation is normal: blocks legitimately vary
// in size, and the block grouping CHANGES as neighbours fold — a block that did not
// fit this round may fit next round at a smaller grouping. Only N CONSECUTIVE rounds
// on the SAME signature prove the size problem is stable, and a stable oversize block
// will not become compressible by being re-sent. Success resets the streak, so a
// one-off truncation never accumulates.
//
// The suppressed entries expire on their own short TTL rather than the poison TTL:
// this suppression buys quiet, not a verdict, and the operator's real remedy (raise
// the cap) takes effect on the next probe.
const (
	// compactTruncStreakEnv sets how many CONSECUTIVE rounds must truncate before
	// the block is suppressed. 0 disables the mechanism entirely (revert path).
	compactTruncStreakEnv = "ARTEX_COMPACT_TRUNC_STREAK"
	// defaultCompactTruncStreak: three consecutive rounds is the smallest N that
	// cannot be explained by one unlucky grouping, while still surfacing within a
	// few planner rounds of a real size problem.
	defaultCompactTruncStreak = 3
	// maxCompactTruncStreakClamp keeps a typo from meaning "never suppress".
	maxCompactTruncStreakClamp = 100
	// compactTruncLadderCalls is how many CALLS one round may spend on a block that
	// truncates (8192 → 16384 → 32768). It is the divisor that converts "calls this
	// round" into "rounds", which is what the streak counts. Kept next to the streak
	// code because the correctness of the count depends on it (see noteTruncation).
	// The authoritative ladder lives in nextTruncatedMaxOut; this is only the
	// per-round call budget, and the two are asserted equal by test.
	compactTruncLadderCalls = 3
	// defaultCompactTruncTTL is how long a streak-suppressed block stays skipped.
	// Shorter than the poison TTL on purpose: this is a rate limiter on a size
	// problem that an operator can fix, so it should re-probe often enough to pick
	// up a raised cap (one probe per hour per oversize block is negligible cost)
	// while cutting the every-round ladder down by >99%.
	defaultCompactTruncTTL = time.Hour
	// maxTruncSuppressed bounds the suppression map, like maxPoisonedBlocks does for
	// poison. Signature churn (a content_version bump makes a new signature) must not
	// grow it without bound.
	maxTruncSuppressed = 4096
	// truncStreakDisabled is the FIELD sentinel for "explicitly off" (F238). It
	// exists because the field's zero value cannot mean both things at once: a
	// hand-built Compactor never sets the field (0) and must default to ON, while
	// ARTEX_COMPACT_TRUNC_STREAK=0 is a deliberate opt-out. Keeping the two apart is
	// what makes the documented revert path actually work — the same class of bug
	// F220 found in the max-members knob, where a decode error silently kept the cap.
	truncStreakDisabled = -1
)

// truncStreakEntry is one signature's consecutive-truncation record (F238/R258).
//
// streak counts ROUNDS in which this exact signature truncated, not calls: a single
// round can make up to compactTruncLadderCalls truncating calls and must count once,
// otherwise N=3 would be reached inside one round and "cannot suppress on first
// sight" would be violated.
type truncStreakEntry struct {
	streak int       // consecutive truncating rounds
	at     time.Time // when the last truncation was recorded
	// until is when the suppression ends. Zero until the streak reaches N; once set,
	// prepareBlock skips the block until then.
	until time.Time
}

// F221 · how many times a success may RELEASE one poisoned block (R212 P2).
//
// F216 released a poisoned block the moment any neighbour's compression succeeded.
// That is the right instinct — a healthy upstream means a retry is worth one call —
// but it is unbounded in ROUNDS: a block that is permanently bad for its OWN reasons
// (while its neighbours are fine) is released, retried, re-poisoned, and released
// again, once per round, forever. R212 measured exactly that: 5 rounds → 5 releases
// with the 1h TTL never firing. The cost per event is one provider call, so the
// magnitude is tolerable; the SHAPE is wrong, because it silently re-creates the
// per-round retry pattern F192 exists to eliminate.
//
// 3 releases is chosen to keep the recovery that matters and drop the one that does
// not: an upstream that comes back stays up, so its recovery is observed on the
// first or second release, while a block failing at a healthy upstream produces no
// benefit on the 4th, 5th, 6th attempt. After the cap the block is NOT abandoned —
// it still expires on the TTL (1h) and still releases on an upstream CHANGE, both of
// which are genuine "something is different now" signals.
//
// Configurable via ARTEX_COMPACTION_POISON_MAX_CLEARS; 0 means unlimited, which
// restores exact F216 behaviour for anyone who prefers it.
const compactionPoisonMaxClearsEnv = "ARTEX_COMPACTION_POISON_MAX_CLEARS"

// defaultCompactionPoisonMaxClears is the release cap justified above.
const defaultCompactionPoisonMaxClears = 3

// maxCompactionPoisonMaxClearsClamp bounds the knob so a typo cannot create an
// effectively-unlimited cap while looking configured.
const maxCompactionPoisonMaxClearsClamp = 100

// F207 (R174/R203 P0-1): the per-compaction wall-clock budget used to be a bare
// literal (5 * time.Minute) with no way to raise it, and it is the ONLY deadline
// that exists — OnPlannerRound builds the background context with
// context.WithoutCancel, so a caller's cancellation cannot arrive and nothing
// upstream can extend the window. That made the budget a hard ceiling on how
// much work one compaction can ever finish:
//
//	b15: compaction ran 235 times, and all 9/9 major rounds ended with
//	     "ctx done after N blocks — rest deferred to next round";
//	b16: two compactions in 24 minutes, one of them still deadline-exceeded.
//
// The arithmetic is unavoidable for a slow provider. A typical upstream relay
// profile has retry_stream_attempts=20 at 750ms, and its measured latency is
// p50=31.6s / p90=66.6s over 24,365 calls, so ONE block's worst case is
// 20 × 31.6s ≈ 10.5 min — more than double the 5-minute budget. The budget value
// was never the whole problem; its being unreachable was.
//
// So the budget is now overridable by ARTEX_COMPACTION_MAX_DUR (a Go duration:
// "15m", "90s", "1m30s"). The default stays 5m, so a deployment that does not
// set the variable behaves exactly as before. This is deliberately a plain env
// read rather than a settings row: it is an operational limit on background
// bookkeeping, not user configuration, and a wrong value must be revertible by
// restarting the process instead of by editing someone's config.json.
const compactionMaxDurEnv = "ARTEX_COMPACTION_MAX_DUR"

// defaultCompactionMaxDur is the historical hard-coded budget, kept as the
// default so unset behaviour is unchanged.
const defaultCompactionMaxDur = 5 * time.Minute

// F212 · per-block timeout and bounded block concurrency.
//
// R191 measured the real bottleneck of a background compaction (B17/B18, 4.4h):
// 115 compactor calls consumed 80.5 min of wall clock with p50=28.1s, p90=82.6s,
// and TWO calls landing at 299.8s/299.6s — i.e. exactly at the 300s maxDur, each
// returning status=error. Every one of those 12 "ctx done after N blocks" lines in
// the log paired 1:1 with a "deadline exceeded". So the failure mode is NOT "the
// batch is too big": it is that ONE slow block is allowed to run until the shared
// maxDur deadline fires, and when it does, the whole round is abandoned — the
// blocks that had not started yet never get their chance, and the round produces
// no digest at all. Serial execution (one block at a time) turns that single slow
// block into a hard throughput ceiling for the entire batch.
//
// Two independent knobs. maxDur stays the total cap in both cases.
//
// HONEST NOTE (R205): the per-block timeout defaults to 120s and the concurrency
// defaults to 3 — i.e. BOTH ARE ACTIVE when the env is unset. This is NOT
// "unset behaviour unchanged": it is a deliberate default change, because the
// pre-F212 behaviour (one slow block starves the whole round) is the defect being
// fixed. Revert to the old serial, unlimited-block behaviour with
// ARTEX_COMPACTION_BLOCK_TIMEOUT=0 ARTEX_COMPACTION_BLOCK_CONCURRENCY=1.
//
//   - per-block timeout: a block gets its own deadline, so one pathological block
//     is bounded and SKIPPED (left cold for the next round) instead of starving
//     every block behind it. This is the fix that matters most, because it changes
//     the blast radius of a slow block from "the whole round" to "that block".
//   - block concurrency: blocks are independent of each other (each renders its own
//     prompt from its own members+anchors and commits its own digest), so their
//     LLM calls can overlap. This is what lifts the N × latency floor.
const (
	compactionBlockTimeoutEnv = "ARTEX_COMPACTION_BLOCK_TIMEOUT"
	compactionBlockConcEnv    = "ARTEX_COMPACTION_BLOCK_CONCURRENCY"
)

// defaultCompactionBlockTimeout is deliberately ~2.4× R191's p90 (82.6s).
//
// The tradeoff, stated explicitly so the number is not re-litigated by taste:
//
//   - too small (e.g. 60s): cuts into the p90 population. R191's p90 is 82.6s, so
//     a 60s cap would abandon roughly the slowest ~10% of blocks EVERY round. Those
//     blocks would then be skipped forever while their neighbours keep getting
//     folded, so the tail of cold nodes would never drain — a permanent livelock
//     written as a "fast" timeout.
//   - too large (e.g. 180s+): bounds only the pathological tail, and with maxDur at
//     300s a 180s block still burns 60% of the whole budget, which is precisely the
//     behaviour that produced the 299.8s/299.6s failures.
//
// 120s sits above the measured p90 with ~1.45× headroom, so the normal distribution
// is untouched, while still leaving 180s of a 300s budget for other blocks. Blocks
// that legitimately need longer are the outlier (R191: 2 of 115 calls, ~1.7%), and
// for those the correct outcome is "retry on a later round", not "starve this one".
//
// Note this is a per-block cap INSIDE the round, not a replacement for maxDur: a
// block can still be cut short by maxDur, and maxDur alone still ends the round.
const defaultCompactionBlockTimeout = 120 * time.Second

// defaultCompactionBlockConcurrency is 3: R191's data is dominated by LLM latency
// (p50 28.1s) rather than local CPU, so the useful parallelism is bounded by the
// provider's tolerance, not by this host. 3 overlaps the median block ~3× without
// turning one exploration into a burst of 10+ simultaneous requests against a
// single profile (which would provoke the 429s that F201/R164 already burned a
// whole retry budget on). The cap is per-exploration, and compactions for
// DIFFERENT explorations were already concurrent, so this does not multiply the
// process-wide request rate beyond what production already tolerates.
const defaultCompactionBlockConcurrency = 3

// F220 · cap how many members ONE block may hold, so the block queue drains.
//
// R211 read the post-B19 state as "the bottleneck moved from block timeout to
// maxDur (5min)". The logs say something sharper, and it changes the fix: the
// remaining failures were OVERSIZED BLOCKS that cannot fit ANY single round budget,
// not a budget that is merely too small.
//
// Measured from startup-b19.log, abandoned blocks (member count) per round:
//
//	@21:41 → 22, 24, 16, 3      (33 blocks committed)
//	@21:52 → 838, 11, 10, 4     (40 blocks committed)
//	@22:07 → 37, 3, 3, 2, 2     (27 blocks committed)
//	@22:17 → 162, 20, 3, 2      (36 blocks committed)
//
// Three facts fall out, and each one rules out a cheaper fix:
//
//  1. Tiny blocks are abandoned alongside the giant one (a 2/3/4-member block in
//     EVERY round). The round ctx expiring drops everything still in flight, so
//     "raise maxDur" only moves the cliff; it does not remove it. This is why
//     F220 is NOT a maxDur change (see also F207's "default stays 5m" contract).
//  2. Block size is unbounded by construction: group() emits union-find components
//     and every connected component becomes one block. Production has a hub intent
//     with ~230 cold children, so an 838-member component is a normal outcome of a
//     wide graph, and a 162-member one recurred in the NEXT round. It will happen
//     again; it is not a one-off data artefact.
//  3. Cost scales with members. The 838-member component carries 614,869 chars of
//     member summary text (733.7 chars/member, measured over its exact member set).
//     B18 tried to send that block and recorded it as a PERMANENT-FAILURE upstream
//     (the prompt alone exceeded what the model accepts) — it could never have
//     produced a digest.
//
// Measured latency by input size (same day, successful compactor calls), p50/p90/p99:
//
//	<3k tok      17.2 /  54.8 / 103.8s
//	3–8k         20.6 /  53.4 / 104.3s
//	8–20k        34.4 /  68.4 / 108.2s
//	20–50k       71.0 / 103.7 / 125.9s   ← p99 over the 120s cap
//	50–150k      84.8 / 104.0 / 146.4s
//	>150k        90.8 / 186.9 / 244.2s
//
// So the cap has a hard, evidence-based ceiling: a block must stay in a band whose
// p99 is BELOW F212's 120s per-block cap, i.e. 8–20k tokens or smaller. Above that,
// F212 starts abandoning the very blocks F220 created — reintroducing the livelock
// F212's own comment warns about ("blocks skipped forever while neighbours fold").
//
// WHY 32 (not 128/256): at the measured 733.7 chars/member, 32 members ≈ 23.5k
// chars. Across the plausible 1.3–3.0 chars/token range for this mixed CN/ASCII
// text that is 18.1k–7.8k tokens — the 8–20k band (p99 108.2s) at worst, 3–8k
// (p99 104.3s) typically. Both are under the 120s cap with margin. 40 members
// already reaches 22.6k tokens at the pessimistic 1.3 ratio (20–50k band, p99
// 125.9s) and 128 members is 42.7k tokens (p99 125.9s) — both would be capped by
// F212 and abandoned every round, i.e. the fix would not fix anything.
//
// WHY THE ROUND STILL FINISHES: 838 members / 32 = 27 chunks. At the observed
// ~34–71s per chunk p50 and blockConc=3, one round retires ~5–8 chunks; the rest
// are deferred but each round COMMITS digests (it already commits 27–40 blocks/round
// today), so the component drains monotonically instead of being re-sent whole and
// abandoned forever. Progress per round is the property that matters, and it is
// what an oversized block provably lacks.
//
// It is a CAP, not a target: a component that already fits is emitted unchanged, so
// grouping is byte-identical for every normal graph and the change is visible only
// where a component exceeds 32 members.
//
// Revert with ARTEX_COMPACTION_MAX_BLOCK_MEMBERS=0 (cap off, pre-F220 grouping).
const compactionMaxBlockMembersEnv = "ARTEX_COMPACTION_MAX_BLOCK_MEMBERS"

// defaultCompactionMaxBlockMembers is the per-block member cap justified above.
const defaultCompactionMaxBlockMembers = 32

// maxCompactionMaxBlockMembers bounds a silly env value so one typo cannot turn a
// single digest into a 10k-member request (harmful both to the provider and to the
// round budget, which is the whole point of the cap). Larger values are clamped.
const maxCompactionMaxBlockMembers = 500

// F219 · the commit phase's own, independent budget.
//
// The defect this exists for (R206, reproduced on eea1f852): with id=n|trail=10|artifacts=2
// and only ONE slow block out of six, the serial path committed 6 members while the
// parallel path committed 0. The cause was not the LLM phase — it was Phase 3:
//
//	// Phase 3: commit — serial, in block order.
//	for i := range tasks {
//	    if ctx.Err() != nil { return stopped }   // ← round ctx, checked BEFORE committing
//	    if bodies[i] == nil { continue }
//	    ... commitBlock ...
//	}
//
// The round ctx (maxDur) expires when the SLOW block runs out of budget, which is
// exactly the moment the five FAST blocks are sitting in bodies[] with their LLM
// output already generated and already billed. Phase 3 then read ctx.Err() on its
// FIRST iteration and returned, so 5 completed bodies were discarded — the clean
// case of "we paid for the work, then threw it away, then will pay for it AGAIN
// next round". That is also the failure R191 set out to remove: a slow block killing
// its siblings through the shared round deadline, the exact opposite of F212's own
// claim that "a slow block only hurts itself".
//
// The semantic distinction that decides the fix: Phase 3 does not START work, it
// FINISHES work that is already done. A budget check is legitimate before starting
// an LLM call (that is Phase 2's `break`, which stays) and illegitimate before
// persisting a result that already exists. So the round ctx is the wrong gate for
// Phase 3, and the phase gets its own budget instead.
//
// Why a separate budget rather than "just ignore ctx" (the tempting one-liner): the
// commit is not instant. commitBlock does a bounded liveness walk (blockRevived, up
// to blockRevivedHopLimit hops) plus AddDigest's transaction. Dropping the check
// entirely would let a wedged database stall the compaction goroutine indefinitely,
// which is a worse defect than the one being fixed.
//
// ⚠ HONEST SCOPE (F221/R212 correction). F219 shipped this budget while the DB layer
// underneath it took NO ctx at all: AddDigest was (payload, memberIDs) built on
// Begin/Exec, blockRevived had no ctx parameter, and its reads used Query rather than
// QueryContext. The consequence, measured by R212 and confirmed by reading the code,
// was that the 30s budget could only refuse to START the next commit; a commit
// already in flight in a wedged database was uninterruptible, so the round — and the
// task's "running" lease — stayed occupied past the budget. The earlier claim here
// that "a hung commit cannot hold the round open" was therefore false.
//
// F221 made it true: commitBlock passes this ctx to EdgesTouchingContext,
// NodesByIDsContext and AddDigestContext, so a dead budget now cancels queries that
// are already running (pgx cancels the server-side statement on ctx cancellation).
// What that does NOT give you: an interrupt that works when the DATABASE ITSELF is
// unreachable rather than slow. Driver-level cancellation still has to reach the
// server to abort the statement; a network hang that never returns is bounded by the
// connection-level deadlines, not by this budget. That residual case is what
// connection config (connect_timeout / statement timeout at the DSN or server) is
// for, and it is out of scope here.
//
// 30s is ~2 blocks' worth of DB work and 10% of the default 5min maxDur: enough
// for any realistic batch, short enough that a slow commit cannot hold the round open.
//
// Note this is NOT a licence to overrun maxDur by design: the whole point is that the
// overrun is bounded, small, and spent exclusively on already-completed work. A round
// that reaches this budget stops at the first commit it cannot afford and leaves the
// rest cold, exactly like a budget-stopped LLM phase.
const defaultCompactionCommitBudget = 30 * time.Second

// maxCompactionBlockConcurrency bounds the env knob so a typo cannot open hundreds
// of sockets against one upstream.
const maxCompactionBlockConcurrency = 8

// F216/R207 · how long a "permanently failed" block stays suppressed.
//
// Default is 60m, down from the hard-coded 6h. Why that number:
//
//   - The failure R207 measured lasted 4h07m (15:56 → 20:03). A 6h TTL therefore
//     covered the whole outage and kept suppressing for ~2h AFTER recovery, and the
//     damage was already total (0 digests for 4h57m) — the TTL's remaining value was
//     pure downside. A 60m TTL would have re-probed hourly DURING the outage.
//   - Re-probing is cheap and bounded: at most one extra call per poisoned block per
//     TTL, i.e. 41 blocks × 1 call/hour in the worst case, against the ~837 calls/hour
//     this deployment normally issues. That is well under 5% overhead to convert a
//     "permanent" abandonment into an automatic recovery.
//   - Re-probing is also SAFE by construction: the suppression exists to stop
//     re-sending identical bytes every 60s cooldown (F192 measured 321 sends, 127 in
//     one batch). One probe per hour cannot reproduce that pattern.
//
// The knob exists because the tradeoff is site-specific: an operator whose provider
// is known-flaky may want 15m; one whose blocks are expensive may want 2h.
const (
	compactionPoisonTTLEnv     = "ARTEX_COMPACTION_POISON_TTL"
	defaultCompactionPoisonTTL = time.Hour
)

// compactionPoisonTTL resolves the poison lifetime. Same contract as its siblings:
// a bad value never fails construction, the default wins, and the mistake is logged
// rather than guessed. Non-positive is rejected rather than clamped, because 0 would
// mean "expire immediately" — i.e. silently disable the F192 anti-retry-storm guard.
func compactionPoisonTTL() time.Duration {
	raw := strings.TrimSpace(os.Getenv(compactionPoisonTTLEnv))
	if raw == "" {
		return defaultCompactionPoisonTTL
	}
	d, err := time.ParseDuration(raw)
	switch {
	case err != nil:
		log.Printf("[compaction] ignore invalid %s=%q (%v) — using default %v",
			compactionPoisonTTLEnv, raw, err, defaultCompactionPoisonTTL)
		return defaultCompactionPoisonTTL
	case d <= 0:
		log.Printf("[compaction] ignore non-positive %s=%q — using default %v (a zero TTL would re-enable the retry storm F192 fixed)",
			compactionPoisonTTLEnv, raw, defaultCompactionPoisonTTL)
		return defaultCompactionPoisonTTL
	default:
		return d
	}
}

// compactionPoisonMaxClears resolves the F221 release cap.
//
// Contract differs from its duration siblings in ONE way, deliberately: 0 is a
// MEANINGFUL value here ("unlimited, i.e. exact F216 behaviour"), so a non-positive
// or unparsable string is NOT mapped to 0 — it falls back to the default 3. An
// operator who typed the variable wrongly almost certainly wants the cap; silently
// granting them unlimited retries would restore the very defect F221 fixes while
// looking configured.
func compactionPoisonMaxClears() int {
	raw := strings.TrimSpace(os.Getenv(compactionPoisonMaxClearsEnv))
	if raw == "" {
		return defaultCompactionPoisonMaxClears
	}
	n, err := strconv.Atoi(raw)
	switch {
	case err != nil:
		log.Printf("[compaction] ignore invalid %s=%q (%v) — using default %d",
			compactionPoisonMaxClearsEnv, raw, err, defaultCompactionPoisonMaxClears)
		return defaultCompactionPoisonMaxClears
	case n < 0:
		log.Printf("[compaction] ignore negative %s=%q — using default %d (0 means unlimited)",
			compactionPoisonMaxClearsEnv, raw, defaultCompactionPoisonMaxClears)
		return defaultCompactionPoisonMaxClears
	case n > maxCompactionPoisonMaxClearsClamp:
		log.Printf("[compaction] clamp %s=%q to %d",
			compactionPoisonMaxClearsEnv, raw, maxCompactionPoisonMaxClearsClamp)
		return maxCompactionPoisonMaxClearsClamp
	default:
		return n
	}
}

// compactionTruncStreak resolves the F238 truncation-suppression streak.
//
// Same contract as its siblings, with the ONE deliberate difference
// compactionPoisonMaxClears also makes: 0 is MEANINGFUL here ("disable the
// mechanism", the revert path), so an unparsable or negative value falls back to the
// default rather than being read as 0. An operator who typed the variable wrongly
// almost certainly wants the suppression; silently disabling it would restore the
// every-round ladder while looking configured. A value above the clamp is clamped and
// logged loudly, because "never suppress" is a defect, not a preference.
func compactionTruncStreak() int {
	raw := strings.TrimSpace(os.Getenv(compactTruncStreakEnv))
	if raw == "" {
		return defaultCompactTruncStreak
	}
	n, err := strconv.Atoi(raw)
	switch {
	case err != nil:
		log.Printf("[compaction] ignore invalid %s=%q (%v) — using default %d",
			compactTruncStreakEnv, raw, err, defaultCompactTruncStreak)
		return defaultCompactTruncStreak
	case n < 0:
		log.Printf("[compaction] ignore negative %s=%q — using default %d (0 disables the suppression)",
			compactTruncStreakEnv, raw, defaultCompactTruncStreak)
		return defaultCompactTruncStreak
	case n > maxCompactTruncStreakClamp:
		log.Printf("[compaction] clamp %s=%q to %d — a larger streak would effectively never suppress a block that truncates every round",
			compactTruncStreakEnv, raw, maxCompactTruncStreakClamp)
		return maxCompactTruncStreakClamp
	case n == 0:
		log.Printf("[compaction] F238 truncation suppression DISABLED via %s=0 — a block too large for the output ceiling will again be re-selected and re-pay the escalation ladder EVERY round", compactTruncStreakEnv)
		return truncStreakDisabled
	default:
		return n
	}
}

// compactionBlockTimeout resolves the per-block LLM deadline. 0 means "disabled"
// and is the escape hatch back to the pre-F212 behaviour (one shared maxDur), so an
// operator can revert without a rebuild. Invalid/negative values fall back to the
// default and are logged, exactly like compactionMaxDur.
func compactionBlockTimeout() time.Duration {
	raw := strings.TrimSpace(os.Getenv(compactionBlockTimeoutEnv))
	if raw == "" {
		return defaultCompactionBlockTimeout
	}
	d, err := time.ParseDuration(raw)
	switch {
	case err != nil:
		log.Printf("[compaction] ignore invalid %s=%q (%v) — using default %v",
			compactionBlockTimeoutEnv, raw, err, defaultCompactionBlockTimeout)
		return defaultCompactionBlockTimeout
	case d < 0:
		log.Printf("[compaction] ignore negative %s=%q — using default %v",
			compactionBlockTimeoutEnv, raw, defaultCompactionBlockTimeout)
		return defaultCompactionBlockTimeout
	case d == 0:
		// Explicit opt-out: no per-block deadline, only the round-wide maxDur.
		log.Printf("[compaction] per-block timeout DISABLED via %s=0 — one slow block can again consume the whole %v round budget",
			compactionBlockTimeoutEnv, defaultCompactionMaxDur)
		return 0
	default:
		return d
	}
}

// compactionBlockConcurrency resolves how many blocks may compress at once.
// The default is 3 (parallel ON), NOT 1 — see the HONEST NOTE above. Set the env
// to 1 to reproduce the old serial behaviour; an unusable value falls back to the
// default 3, not to 1.
func compactionBlockConcurrency() int {
	raw := strings.TrimSpace(os.Getenv(compactionBlockConcEnv))
	if raw == "" {
		return defaultCompactionBlockConcurrency
	}
	n, err := strconv.Atoi(raw)
	switch {
	case err != nil:
		log.Printf("[compaction] ignore invalid %s=%q (%v) — using default %d",
			compactionBlockConcEnv, raw, err, defaultCompactionBlockConcurrency)
		return defaultCompactionBlockConcurrency
	case n < 1:
		log.Printf("[compaction] %s=%q clamped to 1 (serial)", compactionBlockConcEnv, raw)
		return 1
	case n > maxCompactionBlockConcurrency:
		log.Printf("[compaction] %s=%q clamped to %d", compactionBlockConcEnv, raw, maxCompactionBlockConcurrency)
		return maxCompactionBlockConcurrency
	default:
		return n
	}
}

// compactionMaxBlockMembers resolves the per-block member cap (F220).
//
// Unlike the duration knobs there is a meaningful "off": 0 means no cap, which is
// exactly the pre-F220 grouping. A negative or unparsable value therefore also
// falls back to the DEFAULT (32), not to "off" — an operator who typed the variable
// wrongly almost certainly wanted the cap, and silently disabling it would restore
// the "oversized component never folds" bug while looking configured. Only an
// explicit 0 disables it.
//
// F228/R229+R240 追加3: this comment used to say "the DEFAULT (10)" — a leftover
// from an early draft. The constant is 32 (defaultCompactionMaxBlockMembers); it is
// referenced by name below so the prose cannot drift from the value again.
func compactionMaxBlockMembers() int {
	raw := strings.TrimSpace(os.Getenv(compactionMaxBlockMembersEnv))
	if raw == "" {
		return defaultCompactionMaxBlockMembers
	}
	n, err := strconv.Atoi(raw)
	switch {
	case err != nil:
		log.Printf("[compaction] ignore invalid %s=%q (%v) — using default %d",
			compactionMaxBlockMembersEnv, raw, err, defaultCompactionMaxBlockMembers)
		return defaultCompactionMaxBlockMembers
	case n == 0:
		log.Printf("[compaction] %s=0 — per-block member cap DISABLED (pre-F220 grouping)", compactionMaxBlockMembersEnv)
		return 0
	case n < 0:
		log.Printf("[compaction] ignore negative %s=%q — using default %d (only 0 disables the cap)",
			compactionMaxBlockMembersEnv, raw, defaultCompactionMaxBlockMembers)
		return defaultCompactionMaxBlockMembers
	case n > maxCompactionMaxBlockMembers:
		log.Printf("[compaction] %s=%q clamped to %d", compactionMaxBlockMembersEnv, raw, maxCompactionMaxBlockMembers)
		return maxCompactionMaxBlockMembers
	case n < defaultColdParams().K:
		// F228/R240 追加4: a cap BELOW K breaks F223's guarantee. group() checks K
		// on the whole component, splitMembers() then chops it into chunks of size
		// n, and mergeSubKTail only folds the FINAL short chunk into its
		// predecessor. With n < K every chunk can be sub-K, so the tail merge saves
		// at most the last one and the rest are emitted, paid for with a full LLM
		// call, then discarded by commitBlock's `len(members) < K` — exactly the
		// discard-and-retry-forever loop F223 removed, restored by a mis-set knob.
		// Raising the cap to K is the minimum that makes the emitted blocks
		// foldable at all, so clamp there and say so.
		log.Printf("[compaction] %s=%q clamped up to %d (the minimum block size K; a smaller cap would emit blocks commitBlock always discards)",
			compactionMaxBlockMembersEnv, raw, defaultColdParams().K)
		return defaultColdParams().K
	default:
		return n
	}
}

// compactionMaxDur resolves the background-compaction budget: the env override
// when it parses as a positive duration, otherwise the default.
//
// A bad value never fails construction and never panics. Compaction is a
// background optimiser — it must not be able to crash or wedge the planner over
// a typo in its own budget, so the default wins and the mistake is logged loudly
// rather than guessed at. Non-positive values are rejected instead of clamped:
// 0 would cancel the context before the first block, silently disabling
// compaction in a way that looks identical to "no cold nodes yet".
func compactionMaxDur() time.Duration {
	raw := strings.TrimSpace(os.Getenv(compactionMaxDurEnv))
	if raw == "" {
		return defaultCompactionMaxDur
	}
	d, err := time.ParseDuration(raw)
	switch {
	case err != nil:
		log.Printf("[compaction] ignore invalid %s=%q (%v) — using default %v",
			compactionMaxDurEnv, raw, err, defaultCompactionMaxDur)
		return defaultCompactionMaxDur
	case d <= 0:
		log.Printf("[compaction] ignore non-positive %s=%q — using default %v (a zero budget would disable compaction)",
			compactionMaxDurEnv, raw, defaultCompactionMaxDur)
		return defaultCompactionMaxDur
	default:
		return d
	}
}

// bgContext builds the context one background compaction runs under: a timeout of
// c.maxDur derived from the task-lifecycle ctx (F402 / AG-03). Callers pass the
// task's execution context (not a per-round cancel context), so compaction still
// outlives the planner round that triggered it while honouring task deletion,
// pause, goal-met, and process shutdown immediately instead of running up to
// maxDur+commitBudget against a deleted/archiving exploration.
func (c *Compactor) bgContext(ctx context.Context) (context.Context, context.CancelFunc) {
	if ctx == nil {
		ctx = context.Background()
	}
	return context.WithTimeout(ctx, c.maxDur)
}

// isHardCompactionAbort reports whether ctx was cancelled for a task-lifecycle
// termination cause where even Phase 3's commitBudget must NOT continue writing
// digests to the exploration (F402 / AG-03). Plain round timeouts
// (context.DeadlineExceeded) and unattributed cancels keep F219's commitBudget.
func isHardCompactionAbort(ctx context.Context) bool {
	if ctx == nil || ctx.Err() == nil {
		return false
	}
	var ac *AbortCause
	if !errors.As(context.Cause(ctx), &ac) || ac == nil {
		return false
	}
	switch ac.Code {
	case AbortTaskDeleted.Code,
		AbortShutdown.Code,
		AbortPausedByUser.Code,
		AbortPausedByOrchestrator.Code,
		AbortPausedOnReload.Code,
		AbortGoalMet.Code:
		return true
	}
	return false
}

// NewCompactor builds a compactor. prov/model are used for the §4 body LLM call
// (same model the agent runs on, per §4). A nil Compactor is a safe no-op.
func NewCompactor(prov llm.Provider, model string) *Compactor {
	return &Compactor{
		prov:  prov,
		model: model,
		// F220: resolve MaxMembers through the env knob. Without this line the
		// knob (compactionMaxBlockMembers) is dead code — the compiler drops it and
		// `ARTEX_COMPACTION_MAX_BLOCK_MEMBERS=0` silently keeps the cap on. The cap
		// default (32) still applies when the env is unset.
		params:       coldParamsWithMaxMembers(),
		n:            20,
		m:            8,
		cooldown:     60 * time.Second,
		maxDur:       compactionMaxDur(),
		blockTimeout: compactionBlockTimeout(),
		blockConc:    compactionBlockConcurrency(),
		commitBudget: defaultCompactionCommitBudget,
		maxOut:       compactMaxOut(),
		poisonTTL:    compactionPoisonTTL(),
		poisonClears: compactionPoisonMaxClears(),
		// F238/R258: the cross-round truncation suppression, resolved once here (not
		// per block) so the knob is read once per process like its siblings.
		truncStreak:   compactionTruncStreak(),
		truncTTL:      defaultCompactTruncTTL,
		truncSuppress: map[string]truncStreakEntry{},
		running:       map[int64]bool{},
		lastRun:       map[int64]time.Time{},
		noopUntil:     map[int64]time.Time{},
		poisoned:      map[string]poisonEntry{},
		noThinking:    map[string]bool{},
		released:      map[string]poisonRelease{},
		active:        map[int64]*compactionRun{},
	}
}

// OnPlannerRound is the single entry the planner calls each wake-up. It bumps the
// round, maintains the cold stamps synchronously, then (if a threshold is hit and
// no compaction is running / cooling down) launches a background compaction that
// outlives this planner round.
func (c *Compactor) OnPlannerRound(ctx context.Context, ts *db.ExplorationStore) {
	if c == nil || c.prov == nil || ts == nil {
		return
	}
	if ctx != nil && ctx.Err() != nil {
		return
	}
	round, uncompressed, foldableBlocks, activeDigests, err := c.maintainState(ts)
	if err != nil {
		log.Printf("[compaction] maintain exp=%d: %v", ts.ID(), err)
		return
	}
	// F402 (AG-01): require at least one foldable block (≥2 connected/shared-parent
	// uncovered cold nodes) before firing minor. When all uncovered cold nodes are
	// unpairable singletons (e.g. Task 14's 245 singletons) and major is backed off,
	// firing minor() would otherwise spin every 60s doing 5 full-graph DB queries
	// silently because logRound drops blocks==0 rounds.
	needMinor := uncompressed >= c.n && foldableBlocks > 0
	needMajor := activeDigests >= c.m
	// F391 · major's trigger is MONOTONE: `activeDigests >= c.m` can never go back
	// to false once a task has 8 digests, so a no-op major would re-fire on every
	// wake-up forever (production: seven consecutive rounds, 74ms each, folded=0).
	// Back off only major — minor is a genuine backlog signal and must keep running.
	if needMajor && c.majorBackedOff(ts.ID()) {
		needMajor = false
	}
	if !needMinor && !needMajor {
		return
	}
	if !c.tryStart(ts.ID()) {
		return // already running, or within cooldown —派生态最终一致，下轮再压
	}
	baseCtx := ctx
	if baseCtx == nil {
		baseCtx = context.Background()
	}
	runBase, runCancel := context.WithCancelCause(baseCtx)
	bg, timeoutCancel := c.bgContext(runBase)
	run := c.registerRun(ts.ID(), runCancel)
	go func() {
		// F218 (R203): same process-fatal hole as the per-block goroutines below.
		// This is the BACKGROUND COMPACTION ENTRY: OnPlannerRound's caller spawns it
		// and returns immediately, so everything minor/major do — graph loads, the
		// whole prepare/compress/commit pipeline, digest writes, the poison-map
		// bookkeeping — runs with NO frame of the planner left to catch a panic.
		// Nor does runTaskRoutine help: it guards the task's own loops on another
		// goroutine stack (server/engine.go).
		//
		// DEFER ORDER: finishRun() is registered FIRST and the recover LAST, so the
		// recover runs first (LIFO) and finishRun() still runs afterwards — including
		// on the panic path. That matters more than it looks: finishRun() clears
		// c.running[expID], stamps lastRun, and closes run.done; a compaction that
		// panicked WITHOUT finishRun() would leave the exploration permanently marked
		// "running", i.e. tryStart would refuse every future round for that task forever.
		//
		// The panic is logged with a full stack and then swallowed: the round is
		// abandoned (nothing below re-runs — the goroutine exits), the blocks it did
		// not commit stay cold/uncovered and are retried on the next round, and no
		// poison record is written because a panic is not an error about the request
		// bytes. Other tasks are untouched.
		defer c.finishRun(ts.ID(), run)
		defer func() {
			if r := recover(); r != nil {
				func() {
					// Self-guard: the reporting path formats an arbitrary recovered
					// value and touches the log; a panic there would escape this
					// barrier and be process-fatal after all.
					defer func() {
						if r2 := recover(); r2 != nil {
							log.Printf("[compaction] panic 上报路径自身又 panic（已忽略，进程不受影响）: %v", r2)
						}
					}()
					log.Printf("[compaction] PANIC in background compaction exp=%d（已兜底：本轮放弃，进程与其它任务不受影响；未提交的块下一轮重试）: %v\n%s",
						ts.ID(), r, debug.Stack())
				}()
			}
		}()
		defer func() {
			timeoutCancel()
			runCancel(nil)
		}()
		// F229/R244: one accumulator per round, carried on the context. It is created
		// HERE (before the panic path can fire) so the deferred logRound below reports
		// whatever the round managed before it died — a panicking round used to be
		// visible only as a PANIC line with no statement of what had been folded.
		stats := newRoundStats("")
		stats.maintUncovered = uncompressed
		stats.maintDigests = activeDigests
		// Registered AFTER finishRun(), so it runs BEFORE it (LIFO) — the summary line
		// does not depend on finishRun() having succeeded, and cannot be skipped by it.
		defer stats.logRound(ts.ID())
		bg = withRoundStats(bg, stats)
		// 压缩是裸 provider 调用（compress 里直接 prov.Complete），不经过 agentcore
		// 的会话循环，所以 ctx 上没有 session id；按 session-id 头做提示缓存/粘性
		// 路由的网关（opencode zen 缺 x-opencode-session 直接 400）就收不到该头。
		// 这里补一个按探索稳定的 id：同一探索的所有压缩请求共享它，既能带上头，
		// 也让 llmrec 能把这次调用的 token 归因回该探索（此前记不到）。
		bg = transcript.WithSessionID(bg, fmt.Sprintf("exp%d-compactor", ts.ID()))
		if needMajor {
			c.major(bg, ts)
			// F391 · arm (or clear) the monotone-trigger back-off from what this
			// round actually did. A no-op major would otherwise re-fire on every
			// planner wake-up forever (production: seven rounds, 74ms each,
			// folded=0), because `activeDigests >= c.m` can never go back to false.
			c.applyMajorBackoff(ts.ID(), stats)
		} else {
			c.minor(bg, ts)
		}
		// minor() hands its tail off to major() in the same round; logRound's mode
		// field records that handoff ("minor→major") so the line is not misleading.
	}()
	_ = round
}

// maintain bumps round_no, recomputes hot/cold over the whole graph, and applies
// the cold_since_round stamp/clear ops (§2.3). Returns the new round plus the
// counts that drive the trigger: how many eligible-cold nodes are not yet covered
// (minor) and how many active digests exist (major).
func (c *Compactor) maintain(ts *db.ExplorationStore) (round int64, uncompressed, activeDigests int, err error) {
	round, uncompressed, _, activeDigests, err = c.maintainState(ts)
	return
}

// maintainState performs maintain and also computes how many uncovered eligible-cold
// blocks are actually foldable (≥2 connected/shared-parent) when uncompressed >= c.n,
// using the already-loaded graph without issuing any extra DB queries (F402 / AG-01).
func (c *Compactor) maintainState(ts *db.ExplorationStore) (round int64, uncompressed, foldableBlocks, activeDigests int, err error) {
	round, err = ts.BumpRound()
	if err != nil {
		return
	}
	g, _, err := loadColdGraph(ts)
	if err != nil {
		return
	}
	stamps, err := ts.ColdStamps()
	if err != nil {
		return
	}
	hot := g.hotSet()
	structCold := g.structuralCold(hot)
	ops := computeStampOps(structCold, stamps, round)
	if err = ts.ApplyStampOps(toDBStampOps(ops)); err != nil {
		return
	}
	applyStampsInPlace(stamps, ops)
	elig := g.eligibleCold(structCold, stamps, round, c.params)
	covered, err := ts.CoveredMembers()
	if err != nil {
		return
	}
	uncompressedSet := make(map[int64]bool, len(elig))
	for id := range elig {
		if _, ok := covered[id]; !ok {
			uncompressedSet[id] = true
		}
	}
	uncompressed = len(uncompressedSet)
	if uncompressed >= c.n {
		foldableBlocks = len(g.group(uncompressedSet, c.params))
	}
	ad, err := ts.ActiveDigests()
	if err != nil {
		return
	}
	activeDigests = len(ad)
	return
}

// minor folds the not-yet-covered eligible-cold set into new digest segments
// (tiered append, §5). Existing digests are untouched.
func (c *Compactor) minor(ctx context.Context, ts *db.ExplorationStore) {
	stats := roundStatsFrom(ctx)
	stats.setMode("minor")
	round, err := ts.RoundNo()
	if err != nil {
		return
	}
	g, nodeByID, err := loadColdGraph(ts)
	if err != nil {
		return
	}
	stamps, err := ts.ColdStamps()
	if err != nil {
		return
	}
	cvers, err := ts.ContentVersions()
	if err != nil {
		return
	}
	covered, err := ts.CoveredMembers()
	if err != nil {
		return
	}
	hot := g.hotSet()
	elig := g.eligibleCold(g.structuralCold(hot), stamps, round, c.params)
	uncompressed := map[int64]bool{}
	for id := range elig {
		if _, ok := covered[id]; !ok {
			uncompressed[id] = true
		}
	}
	blocks := g.group(uncompressed, c.params)
	stats.setBlocks(len(blocks))
	if len(blocks) == 0 {
		return // this batch has no ≥2 connected/shared-parent block — nothing to fold (§7)
	}
	// hot (round-start liveness snapshot) is already computed above for eligibility;
	// foldBlock's commit-time recheck reuses it, dropping members that were hot then
	// or that revived since — no per-block graph reload (see blockRevived).
	// F212: with blockConc > 1 the batch runs through the phased parallel path
	// (prepare serial → LLM parallel → commit serial); blockConc == 1 keeps the
	// original strictly-serial loop so the default-off behaviour is byte-identical.
	if c.blockConc > 1 {
		if c.foldBlocksParallel(ctx, ts, g, blocks, nodeByID, cvers, func(b block) int { return c.generationFor(b, nil) }, hot) {
			return // block-level commit failure; the rest of this batch must not run (see major)
		}
	} else {
		for _, b := range blocks {
			if ctx.Err() != nil {
				stats.deferRest()
				return // maxDur elapsed — stop spending on blocks that would fail anyway
			}
			if c.foldBlock(ctx, ts, g, b, nodeByID, cvers, c.generationFor(b, nil), hot) {
				return // block-level commit failure; the rest of this batch must not run (see major)
			}
		}
	}
	// A minor may have pushed the segment count over M → merge in the same run.
	//
	// F219 (R203's second finding): this handoff used to be unconditional, which made
	// the budget asymmetric — TWO whole async compaction goroutines run back to back,
	// both sharing ONE bgContext(maxDur).
	//
	//   serial branch:  for { if ctx.Err() != nil { return } ... }  → budget spent ⇒
	//                   the loop returns, and major() was still called below it, so the
	//                   "stop when out of budget" contract was broken by the very next
	//                   statement. major() re-read the whole graph (loadColdGraph +
	//                   ColdStamps + ContentVersions + ActiveDigests + group) AFTER the
	//                   budget was gone, then hit its own ctx check and did nothing.
	//   parallel branch: foldBlocksParallel returned on the same dead ctx, then the
	//                   same unconditional major() ran.
	//
	// So it is not "the parallel path runs an extra round" — BOTH paths did; the cost
	// is one full graph reload past the deadline, on a goroutine that is supposed to be
	// a hard-capped background job, and one compaction slot (tryStart/running) held for
	// that reload. The guard is exactly the invariant the loops already claim: spend
	// nothing once the budget is gone. Nothing is lost by skipping — major() only
	// merges existing segments, and the next planner round re-derives it; count>=M
	// remains true, so the merge is still owed and still happens.
	if ctx.Err() == nil {
		if ad, e := ts.ActiveDigests(); e == nil && len(ad) >= c.m {
			// F391 · the SAME back-off OnPlannerRound applies must be consulted here.
			//
			// This handoff is the other door into major(): minor finishes its own work
			// and then drags major along because `activeDigests >= c.m` is (monotonically)
			// true. Without this check the back-off was bypassed on the main path —
			// production proof: a major armed the back-off at 02:53:14, and another one
			// ran at 03:01:25 (8m11s later, inside the 10-minute window), logged as
			// `mode=minor→major`. So "major will not re-pay the 74ms within the window"
			// was false whenever minor had anything to do — which is precisely when it
			// matters, since `uncompressed >= c.n` (20) is also permanently true here.
			//
			// Nothing is lost by skipping: minor's own work was already committed, and
			// major only reconciles existing segments — the next non-backed-off round
			// re-derives them.
			if !c.majorBackedOff(ts.ID()) {
				c.major(ctx, ts)
				// F402 (AG-01): arm/clear major's monotone back-off on minor→major
				// handoffs too; otherwise a no-op handoff leaves noopUntil unarmed.
				c.applyMajorBackoff(ts.ID(), stats)
			}
		}
	}
}

// decideMajorNoop reports whether a completed major round should arm the monotone
// back-off: it created no digest, so re-deriving the same grouping would create none
// either.
//
// R395 P2 · 参数只有 `toCreate`。先前版本收了 `stale int` 却从不读它 —— 死参数，
// 而且它**诱导**维护者以为 stale 参与判定（R393 P1-2 修的正是「stale 不该参与」）。
// 调用点仍能拿到 stale（它用于 SupersedeDigests），去掉参数不损失信息。
//
// 为什么抽成纯函数：R394 P1-0 的缺陷是「setNoop 在 SupersedeDigests 之前调用」，
// 那条路径在源码断言下与正确形态**同形**（两种写法都有 stats.setNoop()）。
// 抽出来之后，三方表可以不经真实 ExplorationStore 直接被单测钉住。
func decideMajorNoop(toCreate int) bool {
	return toCreate == 0
}

// major re-derives the whole grouping from source over ALL eligible-cold nodes
// (§5.1 回源重压), then reconciles against the active digests by signature:
// unchanged blocks keep their digest (no LLM), stale digests are superseded, and
// new/changed blocks are compressed afresh. This is where tiered fragments of one
// direction merge and where "later became connected" blocks unify (§5.2).
func (c *Compactor) major(ctx context.Context, ts *db.ExplorationStore) {
	stats := roundStatsFrom(ctx)
	stats.setMode("major")
	round, err := ts.RoundNo()
	if err != nil {
		return
	}
	g, nodeByID, err := loadColdGraph(ts)
	if err != nil {
		return
	}
	stamps, err := ts.ColdStamps()
	if err != nil {
		return
	}
	cvers, err := ts.ContentVersions()
	if err != nil {
		return
	}
	active, err := ts.ActiveDigests()
	if err != nil {
		return
	}
	hot := g.hotSet()
	elig := g.eligibleCold(g.structuralCold(hot), stamps, round, c.params)
	blocks := g.group(elig, c.params)
	stats.setBlocks(len(blocks))

	bySig := map[string]*db.Node{}
	for _, d := range active {
		sig, _ := digestSigGen(d)
		bySig[sig] = d
	}
	desired := map[string]bool{}
	var toCreate []block
	for _, b := range blocks {
		sig := blockSignature(b, cvers)
		desired[sig] = true
		if _, ok := bySig[sig]; ok {
			continue // unchanged → reuse the existing digest, skip LLM (§5.3)
		}
		toCreate = append(toCreate, b)
	}
	// F391 · a major round that produces nothing must not be re-entered forever.
	//
	// major is triggered by `activeDigests >= c.m` (8). Once a task has accumulated
	// more than 8 digests that condition is PERMANENTLY true, so every planner wake-up
	// launches a major that re-derives the identical grouping, finds every signature
	// already present, and commits nothing.
	//
	// Production (task 14, 2026-11-23 01:49–02:27, seven consecutive rounds):
	//
	//	folded=0  attempted=569  failed=0  elapsed=74–114ms  uncompressed=245
	//
	// 74ms of graph load + grouping + signature computation, every 10 minutes, forever,
	// to reach the same conclusion. Every counter was individually correct — the ROUND
	// was the bug.
	//
	// A round with nothing to create AND nothing to supersede has, by construction,
	// produced no change, so paying the same cost again next wake-up cannot help. The
	// remaining 245 nodes are cold singletons that group() cannot pair (they have no
	// cold sibling and no shared parent), which is a GROUPING question, not something a
	// re-run can resolve. Record the no-op so the trigger can back off instead of
	// spinning (see setNoop).
	// R393 P1-2 · the no-op predicate must NOT require "nothing to supersede".
	//
	// The first version armed the back-off only when `toCreate` AND `stale` were both
	// empty. Production disproved the reasoning in five minutes:
	//
	//	03:43:05  major exp=14  folded=0  sup=2  att=573
	//	03:48:08  major exp=14  folded=7   ← 5m03s later, inside the 10-minute window
	//
	// That round created nothing (folded=0) but happened to supersede 2 stale digests,
	// so `staleNow != 0` ⇒ setNoop was skipped ⇒ `clearMajorNoop` ran ⇒ the back-off
	// was torn down by a round that folded NOTHING.
	//
	// The error was conflating two different questions:
	//
	//	"did this round produce work?"      → superseding a stale digest IS work
	//	"will the NEXT round produce work?" → a supersede-only round does not make the
	//	                                      next re-derivation any more productive
	//
	// The back-off answers the SECOND question. The expensive part of a no-op round is
	// re-deriving the whole grouping + every block signature (74ms of graph load);
	// discovering 2 stale digests along the way is cheap and does not change what the
	// next round will find. So the predicate is `len(toCreate) == 0` alone: no new
	// digest means the next identical pass gains nothing either.
	//
	// Superseding is still recorded and still runs (see the stale computation below);
	// this only decides whether the NEXT wake-up may skip the re-derivation.
	// Supersede stale digests FIRST (atomic drop of their covers edges) so a member
	// is never covered by both an old and a new digest (§5.1 one-member-one-digest).
	var stale []int64
	for _, d := range active {
		sig, _ := digestSigGen(d)
		if !desired[sig] {
			stale = append(stale, d.ID)
		}
	}
	if err := ts.SupersedeDigests(stale); err != nil {
		// A partial failure here is NOT cosmetic: the stale digests that did not get
		// superseded keep their covers edges, so continuing would fold the same
		// members under a NEW digest and leave old+new both active — duplicate/
		// contradictory folded state on the graph. SupersedeDigests is a single
		// transaction (all-or-nothing), so aborting the whole fold round here is a
		// clean, recoverable no-op: the next round re-derives the same grouping.
		log.Printf("[compaction] supersede exp=%d: %v — aborting this major round", ts.ID(), err)
		return
	}
	// R394 P1-1 · setNoop MUST come AFTER the supersede attempt, not before it.
	//
	// The first version armed the back-off as soon as `len(toCreate) == 0`, i.e. BEFORE
	// SupersedeDigests ran. So a round that failed to supersede — a transient DB error,
	// the one case where the round accomplished nothing AND left work owed — still
	// installed the 10-minute back-off, turning a blip into a 10-minute compaction
	// stall. Production never hit it (3 rounds, all sup=0), which is exactly why it
	// needs to be fixed by reasoning rather than by a passing test.
	//
	// The rule this restores: the back-off may only be armed by a round that
	// COMPLETED its reconciliation. `major()`'s five early returns (RoundNo /
	// loadColdGraph / ColdStamps / ContentVersions / ActiveDigests failures) already
	// behave that way — Noop() stays false, clearMajorNoop runs, the next wake-up
	// retries immediately. The supersede failure is the sixth failure path and must
	// match them, not contradict them.
	if decideMajorNoop(len(toCreate)) {
		stats.setNoop()
	}
	stats.supersede(len(stale))
	// foldBlock's commit-time recheck reuses the round-start hot snapshot computed
	// above for eligibility — no per-block graph reload (see blockRevived).
	// F212: same phased split as minor — parallel LLM calls, serial hydration and
	// serial commits (see foldBlocksParallel for why each phase is safe).
	if c.blockConc > 1 {
		if c.foldBlocksParallel(ctx, ts, g, toCreate, nodeByID, cvers, func(b block) int { return c.generationFor(b, active) }, hot) {
			return
		}
		return
	}
	for _, b := range toCreate {
		if ctx.Err() != nil {
			stats.deferRest()
			log.Printf("[compaction] major exp=%d: ctx done after %v blocks — rest deferred to next round", ts.ID(), len(toCreate))
			return
		}
		if c.foldBlock(ctx, ts, g, b, nodeByID, cvers, c.generationFor(b, active), hot) {
			return
		}
	}
}

// foldBlock compresses one block and writes its digest — with a commit-time
// liveness recheck (§ concurrency): between grouping and write the graph may have
// changed, so any member that has since gone hot (revived) is dropped from the
// covers set. If the block dissolves below K it is skipped.
//
// hot is the round-start liveness snapshot (g.hotSet()); see blockRevived for why
// the recheck no longer reloads the whole graph per block. Returns true when a
// block-level COMMIT failure means the round must stop early: AddDigest is the
// only such failure here (a supersede failure happens in major, before the loop,
// and returns on its own). The digest write is not idempotent from the caller's
// point of view — a failed write leaves this block unfolded while the round has
// already dropped what it dropped — so the callers stop and let the next round
// re-derive the whole grouping from source instead of stacking more blocks on a
// store that just failed a write.
//
// NOTE: before F88 every path returned false, i.e. the bool was dead code while
// the comment claimed the early-stop invariant was implemented (OCR 缺陷 9).
// The bool is kept because agent/p15_fold_invariant_test.go asserts it.
func (c *Compactor) foldBlock(ctx context.Context, ts *db.ExplorationStore, g *coldGraph, b block, nodeByID map[int64]*db.Node, cvers map[int64]int, generation int, hot map[int64]bool) bool {
	// F212: foldBlock is split into three phases so the LLM call (the long,
	// latency-bound part) can be parallelised without the map/DB mutations that
	// require serial execution. prepare folds poison-check + hydrate into a
	// pre-compressed task; commit does the liveness recheck + digest write. The
	// serial path here is the blockConc=1 equivalent and stays unchanged.
	task, ok := c.prepareBlock(ctx, ts, b, nodeByID, cvers)
	if !ok {
		return false
	}
	attemptStart := time.Now()
	body, err := c.compressBlock(ctx, g, task, nodeByID)
	if err != nil {
		// F252/R310: classify BEFORE handleCompressError, which makes the same
		// distinction for its log line. A budget-killed block is not evidence about F240.
		roundStatsFrom(ctx).failForAttempt(ctx, err)
		c.handleCompressError(ctx, ts, b, cvers, err)
		return false
	}
	// F216/R207 (c): the upstream just proved it accepts requests, so every block
	// it previously abandoned is worth retrying NOW rather than after the TTL. This
	// is placed AFTER the error branch so a failure never clears anything, and BEFORE
	// the commit so a commit-side failure cannot lose the recovery signal.
	c.clearPoisonOnSuccess(attemptStart)
	// F238: and THIS block's truncation streak is over — it just produced a body, so
	// the size problem it was being counted for no longer describes it. Per-signature
	// on purpose: a neighbour's success says nothing about whether this block fits the
	// ceiling, unlike the upstream-wide argument clearPoisonOnSuccess makes.
	c.clearTruncStreakOnSuccess(task.sig)
	return c.commitBlock(ctx, ts, b, nodeByID, cvers, generation, hot, body)
}

// roundStats is what one compaction round actually DID, accumulated as it runs so
// the round can end with exactly ONE summary line (F229/R244).
//
// R244's finding: the successful path logged nothing at all. minor() had no log
// statement, major() logged only on error, and foldBlocksParallel only on budget
// exhaustion — so the 65 digests b21 produced were almost all SILENT. "Is compaction
// healthy?" was therefore answerable only by counting failure lines, which reads as
// "0 successes" whether the round folded 6 blocks or was never entered at all. That
// is not an observability gap, it is an inverted signal: the healthier compaction is,
// the emptier the log.
//
// One line per ROUND (never per block) is the constraint that makes this affordable:
// a round is at most a handful of blocks and is itself bounded by maxDur, so the line
// rate is bounded by the planner-round rate, not by the number of nodes folded.
type roundStats struct {
	// mu guards every field below. The PARALLEL compress phase reports failures and
	// panics from up to blockConc goroutines while the round goroutine reports folds —
	// so a plain struct would be a data race on exactly the path this logging exists
	// to make visible.
	mu             sync.Mutex
	mode           string    // "minor"、"major", or "minor→major" when minor hands off
	start          time.Time // round start, for the elapsed field
	blocks         int       // blocks the round set out to fold (grouping output)
	folded         int       // blocks actually committed as digests
	skipped        int       // blocks dropped before compression (poisoned / hydration failure / revived)
	failed         int       // blocks whose compression errored, timed out, or hit the round budget
	panics         int       // blocks abandoned because compressBlock panicked (F218)
	digests        int       // digests this round actually wrote (== folded; kept separate for clarity)
	superseded     int       // stale digests dropped by major before re-folding (§5.1)
	deferred       bool      // true ⇒ the round stopped early (budget/ctx) and left work for next round
	maintUncovered int       // maintain()'s uncompressed count that triggered this round
	maintDigests   int       // maintain()'s active-digest count that triggered this round
	// F248②/R275: windowOpens counts how many times the F240 re-check (in
	// foldBlocksParallel, AFTER `sem <-` and BEFORE `go`) found the ctx already dead.
	// Each firing IS one open TOCTOU window — the slot arrived after the budget had
	// gone. It is counted rather than inferred because `failed` alone cannot tell
	// "the window opened and the fix held" from "the window never opened".
	//
	// F252/R310: POSITIVE-ONLY. A zero does NOT mean the window never opened — the
	// loop-top pre-check breaks before `sem <-` once the budget is gone, so the
	// re-check is simply not reached. See the F252 correction in f240_observe.go.
	windowOpens int
	// noop records that a major round found nothing to create and nothing to
	// supersede (F391). See setNoop for why the monotone trigger needs this.
	noop bool
	// blockConc is the concurrency this round ran at, recorded only so a reader can
	// size the race (R268 measured the waste as exactly blockConc+1 blocks). 0 =
	// the serial path (blockConc == 1), where the TOCTOU cannot form at all.
	blockConc int
	// F252/R310: budgetKilled is the SUBSET of `failed` that the ROUND BUDGET caused
	// — compressBlock returned context.DeadlineExceeded AND the round ctx was already
	// done. Those blocks are in-flight casualties of the round ending (the phase-3
	// "left cold for the next round" contract), NOT the F240 TOCTOU signature, which
	// is a block that STARTS on an already-dead ctx and fails in ~0s.
	//
	// A separate counter, not a subtraction at log time: only this call site knows
	// the round ctx state at the moment of the decision. `failed` remains the TOTAL,
	// so every pre-existing consumer keeps its meaning; the ledger subtracts to get
	// the failures the budget cannot explain. See failForAttempt.
	budgetKilled int
	// F261/R323: blockTimedOut and upstreamRejected are the OTHER two causes that
	// used to be silently folded into "other_fails", where the ledger then called
	// them "F240 的 TOCTOU 嫌疑". Production (startup-b25.log) proved both are
	// routine and neither is a TOCTOU:
	//
	//	13:40:42 [compaction] block timeout exp=14 ... (per-block cap 2m0s)
	//	13:41:13 [compaction] PERMANENT-FAILURE exp=14 ... status 403
	//
	// blockTimedOut = F212's OWN 2m per-block cap fired. By construction the ROUND
	// ctx was still alive (that is the whole point of a per-block cap: skip THIS
	// block and keep the round going), so the TOCTOU — whose only signature is a
	// block STARTING on an already-dead ctx — is arithmetically impossible here.
	//
	// upstreamRejected = the upstream refused the request as permanently
	// unretryable (llm.IsPermanentRequestError: 400/401/404/422, malformed bodies,
	// thinking-mode rejections). That is a fact about the REQUEST BYTES or the
	// model profile, not about ctx timing. Same reasoning as budgetKilled: a
	// separate counter, because only this call site sees the error and the ctx.
	//
	// Invariant both share with budgetKilled: <= `failed`, and their sum may not
	// exceed it (a truncation-class error, F228/R251, stays in other_fails because
	// it is not a TOCTOU either — see f240_observe.go's unclassified arm).
	blockTimedOut    int
	upstreamRejected int
}

func newRoundStats(mode string) *roundStats {
	return &roundStats{mode: mode, start: time.Now()}
}

// openWindow records one firing of the F240 post-slot re-check: a slot was granted
// and the round budget was already gone. See roundStats.windowOpens.
func (r *roundStats) openWindow() {
	if r != nil {
		r.mu.Lock()
		r.windowOpens++
		r.mu.Unlock()
	}
}

// setBlockConc records the concurrency the parallel phase was built with.
func (r *roundStats) setBlockConc(n int) {
	if r != nil {
		r.mu.Lock()
		r.blockConc = n
		r.mu.Unlock()
	}
}

// The bump helpers are nil-safe so every existing (untouched) call site can pass a
// nil stats pointer and pay nothing: accounting must never be able to change what a
// round DOES, only what it says afterwards.
func (r *roundStats) fold() {
	if r != nil {
		r.mu.Lock()
		r.digests++
		r.folded++
		r.mu.Unlock()
	}
}
func (r *roundStats) skip() {
	if r != nil {
		r.mu.Lock()
		r.skipped++
		r.mu.Unlock()
	}
}
func (r *roundStats) fail() {
	if r != nil {
		r.mu.Lock()
		r.failed++
		r.mu.Unlock()
	}
}

// failBudgetKilled records a compression failure that the ROUND BUDGET caused:
// the ctx is already done and the error is the resulting DeadlineExceeded. It still
// counts toward `failed` (the block did not fold), but it is additionally tallied as
// budget-killed so F248's regression signal can stop blaming the TOCTOU fix for the
// blockConc in-flight casualties of an ordinary budget-exhausted round.
//
// Why the round ctx's state is the discriminator, and not the error alone: an
// ordinary API-level DeadlineExceeded (upstream slow) and a budget-killed one are the
// same error value, and only "is the round ctx done NOW" separates them. See
// compressBlock/handleCompressError, which make the identical distinction to choose
// between the "deadline reached" and "block timeout" log lines.
func (r *roundStats) failBudgetKilled() {
	if r != nil {
		r.mu.Lock()
		r.failed++
		r.budgetKilled++
		r.mu.Unlock()
	}
}

// failAttempted records a compression failure that has ALREADY been attributed to
// one of the three known, non-TOCTOU causes (F261/R323): the round budget, F212's
// own per-block cap, or a permanent upstream rejection. Same contract as
// failBudgetKilled: `failed` stays the TOTAL so every pre-existing consumer keeps
// its meaning, while the cause-specific bucket is bumped for the ledger.
func (r *roundStats) failAttempted(cause func()) {
	if r != nil {
		r.mu.Lock()
		r.failed++
		cause()
		r.mu.Unlock()
	}
}

// failForAttempt classifies one compressBlock error and bumps the right counter.
// Single call site used by BOTH the serial and the parallel path so the two can
// never drift apart on what "failed" means (that drift is what F252 exists to fix).
//
// F261/R323: three causes are recognised, in the SAME order and with the SAME
// predicates handleCompressError uses to pick its log line — so the counter and the
// emitted line can never disagree:
//
//	1 budget   ctx already dead + DeadlineExceeded  → "deadline reached"
//	2 block    ctx alive + DeadlineExceeded         → "block timeout" (F212 cap)
//	3 upstream IsPermanentRequestError              → "PERMANENT-FAILURE"
//
// Everything else keeps counting as a bare `failed`. That residue is what the
// ledger can legitimately call unexplained — but only to a point: a truncation-class
// error (F228) also lands there, so the ledger must say "unclassified", never
// "TOCTOU". See the arm in f240_observe.go.
func (r *roundStats) failForAttempt(roundCtx context.Context, err error) {
	if r == nil {
		return
	}
	ctxDead := roundCtx != nil && roundCtx.Err() != nil
	if ctxDead && errors.Is(err, context.DeadlineExceeded) {
		r.failAttempted(func() { r.budgetKilled++ })
		return
	}
	// Not the budget. F212's per-block cap has exactly one signature: a deadline
	// error while the ROUND ctx is still alive (compressBlock derives bctx from ctx
	// with blockTimeout, so only the child deadline can expire in that state).
	if !ctxDead && errors.Is(err, context.DeadlineExceeded) {
		r.failAttempted(func() { r.blockTimedOut++ })
		return
	}
	// A permanent rejection is an upstream verdict — the budget did not cause it,
	// so this arm is reached whether or not the round ctx is dead.
	if llm.IsPermanentRequestError(err) {
		r.failAttempted(func() { r.upstreamRejected++ })
		return
	}
	r.fail()
}
func (r *roundStats) panicBlock() {
	if r != nil {
		r.mu.Lock()
		r.panics++
		r.mu.Unlock()
	}
}
func (r *roundStats) deferRest() {
	if r != nil {
		r.mu.Lock()
		r.deferred = true
		r.mu.Unlock()
	}
}
func (r *roundStats) setBlocks(n int) {
	if r != nil {
		r.mu.Lock()
		r.blocks += n
		r.mu.Unlock()
	}
}

// setNoop records that this major round found nothing to create and nothing to
// supersede — i.e. re-deriving the grouping cannot change the graph.
//
// F391 · this exists because major's trigger (`activeDigests >= c.m`) is a
// MONOTONE condition: once a task has 8 digests it can never fall back below the
// threshold, so a no-op round would be re-entered on every planner wake-up forever
// (production: 74ms every 10 minutes, seven rounds observed, always folded=0).
//
// Recording the fact lets the trigger back off (see the noopUntil check in
// OnPlannerRound) while leaving the underlying grouping question — why 245 cold
// singletons cannot be paired — to be answered separately. A no-op round is NOT a
// failure and NOT "deferred": nothing was left undone that a retry could pick up.
func (r *roundStats) setNoop() {
	if r != nil {
		r.mu.Lock()
		r.noop = true
		r.mu.Unlock()
	}
}

// Noop reports whether the last major round was a no-op (see setNoop). Read by
// OnPlannerRound to decide whether to back off the monotone trigger.
func (r *roundStats) Noop() bool {
	if r == nil {
		return false
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.noop
}
func (r *roundStats) supersede(n int) {
	if r != nil {
		r.mu.Lock()
		r.superseded += n
		r.mu.Unlock()
	}
}

// setMode records which path is producing the counts. minor() may hand its tail off to
// major() inside the SAME round (F219) and both call here, so the handoff is recorded
// as "minor→major" rather than silently overwriting what already ran.
func (r *roundStats) setMode(m string) {
	if r == nil {
		return
	}
	r.mu.Lock()
	if r.mode == "" || r.mode == m {
		r.mode = m
	} else {
		r.mode = r.mode + "→" + m
	}
	r.mu.Unlock()
}

// roundStatsKeyType/roundStatsKey carry one round's accumulator through the round's
// contexts.
//
// A context value rather than a new parameter is deliberate: minor/major/foldBlock/
// foldBlocksParallel/commitBlock are all called DIRECTLY by existing tests with plain
// contexts, and threading a ninth argument through each of them would have meant
// editing ~40 test call sites to pass nil. The value survives commitContext's
// context.WithoutCancel (which keeps values and drops cancellation), which is what
// lets the commit phase still report its folds.
type roundStatsKeyType struct{}

var roundStatsKey roundStatsKeyType

func withRoundStats(ctx context.Context, r *roundStats) context.Context {
	if r == nil {
		return ctx
	}
	return context.WithValue(ctx, roundStatsKey, r)
}

// roundStatsFrom returns this round's accumulator, or nil outside a compaction round
// (tests, direct calls). Every bump helper above tolerates nil.
func roundStatsFrom(ctx context.Context) *roundStats {
	if ctx == nil {
		return nil
	}
	r, _ := ctx.Value(roundStatsKey).(*roundStats)
	return r
}

// logRound emits the round's ONE summary line.
//
// It stays silent only for a round that grouped nothing AND folded nothing AND
// superseded nothing — i.e. a no-op round (major re-deriving a grouping whose
// signatures are all unchanged). Logging those would emit a line per planner wake-up
// for an idle task without ever stating that any work happened, which is noise, not
// observability. Any round that actually did something (folded, failed, skipped,
// superseded) always produces exactly one line — that is the R244 gap.
func (r *roundStats) logRound(expID int64) {
	if r == nil {
		return
	}
	r.mu.Lock()
	if r.blocks == 0 && r.folded == 0 && r.superseded == 0 {
		r.mu.Unlock()
		return
	}
	mode, folded, digests, blocks := r.mode, r.folded, r.digests, r.blocks
	skipped, failed, panics, superseded := r.skipped, r.failed, r.panics, r.superseded
	deferred := r.deferred
	start, mUncov, mDig := r.start, r.maintUncovered, r.maintDigests
	windowOpens, blockConc := r.windowOpens, r.blockConc
	budgetKilled := r.budgetKilled
	blockTimedOut, upstreamRejected := r.blockTimedOut, r.upstreamRejected
	r.mu.Unlock()
	elapsed := time.Since(start)

	// F248②/R275: split the round by whether it actually SPENT its budget, and fold
	// it into the per-exploration ledger. `failed` on its own is not evidence about
	// F240 (R275: b23 finished in 50ms–2m20s and reported failed=0 while b22 produced
	// the identical 0 with F240 absent). Only a round that reached the exhausted
	// threshold can testify, so the exhaustive/per-partial counters are computed and
	// reported separately instead of being summed into one number.
	budget, failsInExhausted, detail, summary, warn := f240Default.record(f240Round{
		expID: expID, mode: mode, folded: folded, failed: failed, skipped: skipped,
		deferred: deferred, blockConc: blockConc, windowOpen: windowOpens, elapsed: elapsed,
		budgetKilled:  budgetKilled,
		blockTimedOut: blockTimedOut, upstreamRejected: upstreamRejected,
	})
	// elapsed is already printed above; only the CLASSIFICATION and the decisive
	// per-bucket failure count are added here, so the line never states elapsed twice.
	elapsedField := ""
	if budget != "" {
		elapsedField = fmt.Sprintf(" budget=%s", budget)
		// Only an EXHAUSTED round has a defensible fails-in-exhausted number. On a
		// partial round the field is omitted entirely rather than printed as 0, so a
		// grep for "fails_in_exhausted_rounds=0" can never match a round that was too
		// short to be evidence — the exact confusion R275 called out.
		if failsInExhausted >= 0 {
			elapsedField += fmt.Sprintf(" fails_in_exhausted_rounds=%d", failsInExhausted)
		}
	}
	log.Printf("[compaction] round done exp=%d mode=%s: folded=%d blocks, digests=%d, attempted=%d, skipped=%d, failed=%d, panics=%d, superseded=%d, deferred=%v, elapsed=%v%s %s (uncompressed=%d, active_digests=%d)",
		expID, mode, folded, digests, blocks, skipped, failed, panics, superseded, deferred,
		elapsed.Round(time.Millisecond), elapsedField, detail, mUncov, mDig)
	if summary != "" {
		log.Printf("[compaction][f240] %s", summary)
	}
	if warn != "" {
		log.Printf("[compaction][f240][WARN] %s", warn)
	}
}

// blockTask carries the result of prepareBlock into the compress and commit
// phases. It is immutable after preparation, so it can be read concurrently.
type blockTask struct {
	b block
	// sig is the signature prepareBlock already computed for its poison /
	// truncation-suppression checks (F238). Carried through so the SUCCESS path can
	// reset this exact signature's truncation streak without recomputing it — one
	// source of truth for "which request is this", which is the same key both
	// suppression tables use.
	sig string
}

// prepareBlock does the parts of foldBlock that MUST be serial:
//   - the poison check (reads c.poisoned under c.mu),
//   - the truncation-suppression check (reads c.truncSuppress, F238),
//   - hydration of the block's node payloads (mutates the shared nodeByID map).
//
// Returns (task, true) when the block should be compressed; (_, false) when it
// should be skipped this round (already poisoned, suppressed for repeating
// truncation, or hydration failed). The error is logged here so compressBlock stays
// a pure LLM call.
// ctx is used ONLY to reach this round's stats accumulator (F229). Both the serial
// foldBlock loop and foldBlocksParallel's prepare phase skip blocks HERE, so counting
// the skips at this single site is what keeps the round summary honest on both paths
// without either caller having to remember to do it.
func (c *Compactor) prepareBlock(ctx context.Context, ts *db.ExplorationStore, b block, nodeByID map[int64]*db.Node, cvers map[int64]int) (blockTask, bool) {
	// F192: a block whose REQUEST was already rejected permanently must not be
	// re-sent. The signature covers member ids + content versions + anchors, so
	// only a genuinely changed request is retried (see Compactor.poisoned).
	sig := blockSignature(b, cvers)
	if entry, bad := c.blockPoisoned(sig); bad {
		log.Printf("[compaction] skip exp=%d block=%v: previously failed permanently (round %d, %v ago): %v",
			ts.ID(), b.Members, entry.round, time.Since(entry.at).Round(time.Second), entry.err)
		roundStatsFrom(ctx).skip()
		return blockTask{}, false
	}
	// F238/R251+R258: the SECOND skip gate, and the reason R251's defect survived
	// F232. A block that has truncated on N consecutive rounds is suppressed for a
	// short independent window. This is deliberately checked AFTER the poison check
	// (a permanent rejection is the stronger fact and its log is the escalation the
	// operator acts on first) and BEFORE hydration, so a suppressed block pays no
	// query — the same ordering argument the poison check uses.
	if remain, suppressed := c.truncSuppressed(sig); suppressed {
		log.Printf("[compaction] skip exp=%d block=%v: suppressed %v longer after %d consecutive rounds truncated at the output ceiling (%s=%d) — not re-paying the ladder every round; raise %s above %d to compress it now",
			ts.ID(), b.Members, remain.Round(time.Second), c.truncStreakOr(), compactMaxOutEnv, compactMaxOutCeil, compactMaxOutEnv, compactMaxOutCeil)
		roundStatsFrom(ctx).skip()
		return blockTask{}, false
	}
	// F208: loadColdGraph now returns payload-less (lite) nodes, so hydrate the
	// payload for exactly the ids this block renders — its members plus its
	// context anchors — before building the prompt. Done after the poison check
	// so a permanently-failed block never pays for a query it will not use.
	if err := hydrateNodePayloads(ts, nodeByID, append(append([]int64{}, b.Members...), b.Anchors...)); err != nil {
		// Cannot build a faithful prompt → do not compress on partial input. The
		// block stays unfolded and the next round retries, same as any read error.
		log.Printf("[compaction] hydrate payload exp=%d block=%v: %v", ts.ID(), b.Members, err)
		roundStatsFrom(ctx).skip()
		return blockTask{}, false
	}
	return blockTask{b: b, sig: sig}, true
}

// compressBlock issues the block's LLM call with a per-block timeout (F212).
//
// nodeByID is passed read-only: phase 1 (prepare) has already finished all
// hydration writes before any compressBlock call runs, so during phase 2 the map
// is only read (by buildCompressionInput / digestPayload) — never written — and
// concurrent reads of an unmodified Go map are safe.
//
// When c.blockTimeout > 0 the call runs under a context derived from ctx with
// the per-block deadline. A deadline-exceeded error is NOT permanent (verified:
// llm.IsPermanentRequestError does not match "context deadline exceeded"), so
// handleCompressError treats it as transient: the block is skipped this round
// and left cold for the next one — it is NOT poisoned, because a slow block is
// not a fact about the request that will keep failing.
//
// A zero blockTimeout disables the per-block cap (pre-F212 behaviour).
func (c *Compactor) compressBlock(ctx context.Context, g *coldGraph, task blockTask, nodeByID map[int64]*db.Node) (string, error) {
	bctx := ctx
	if c.blockTimeout > 0 {
		var cancel context.CancelFunc
		bctx, cancel = context.WithTimeout(ctx, c.blockTimeout)
		defer cancel()
	}
	return c.compress(bctx, g, task.b, nodeByID)
}

// handleCompressError classifies a compress failure and decides whether to poison.
// Split out so both the serial and parallel paths share the same classification.
func (c *Compactor) handleCompressError(ctx context.Context, ts *db.ExplorationStore, b block, cvers map[int64]int, err error) {
	// F228: a body that did not fit the LARGEST budget we will spend is a size
	// fact about this block, not a fact about the request bytes. It must never be
	// poisoned (that would lock the block out for the whole poison TTL even though
	// a smaller/further-folded grouping may fit next round), and it must not be
	// logged as a generic compress failure either — the operator needs to see that
	// the block was too big for the ceiling, because the actionable knob is
	// ARTEX_COMPACT_MAX_OUT.
	//
	// F238/R251+R258: NOT POISONED still, but now COUNTED. This branch used to log
	// and return, and nothing else in the round remembered the event — so the block
	// was "left cold", which the next round reads as "worth trying", and the whole
	// in-round ladder was re-paid every single round, forever, with no digest ever
	// written. noteTruncation keeps the poison-table semantics (cold, not condemned)
	// while adding the one thing that was missing: a per-signature count of
	// CONSECUTIVE rounds, which arms a separate short suppression at N. See the
	// F238 const block for why this cannot live in the poison map.
	var trunc *truncatedOutputError
	if errors.As(err, &trunc) {
		log.Printf("[compaction] block too large for the output ceiling exp=%d block=%v: %v — leaving the block cold (not poisoned); raise %s above %d if this repeats",
			ts.ID(), b.Members, err, compactMaxOutEnv, compactMaxOutCeil)
		c.noteTruncation(blockSignature(b, cvers), ts, b, err)
		return
	}
	if llm.IsPermanentRequestError(err) {
		// Permanent: resending identical bytes cannot succeed. Record it so the
		// cooldown cannot re-arm the same block, escalate loudly (F192 (c)), and
		// let the rest of THIS round proceed — unlike a commit failure, this block
		// is not the store's fault, so other blocks deserve their chance.
		c.poisonBlock(blockSignature(b, cvers), ts, b, err)
		return
	}
	if errors.Is(err, context.DeadlineExceeded) {
		// F212: distinguish the two deadline sources. If the ROUND context is
		// already done, the shared maxDur budget ran out (pre-F212 behaviour) and
		// there is nothing per-block about it. Otherwise this block alone hit its
		// own cap and is being skipped while the rest of the round continues.
		//
		// Either way the block is NOT poisoned: a slow block is not a fact about
		// the request bytes, and poisoning it would lock it out for 6h.
		if ctx.Err() != nil {
			log.Printf("[compaction] deadline reached exp=%d block=%v: round budget %v exhausted — block left cold for next round",
				ts.ID(), b.Members, c.maxDur)
			return
		}
		log.Printf("[compaction] block timeout exp=%d block=%v (per-block cap %v) — skipping this block, continuing the round; retry next round",
			ts.ID(), b.Members, c.blockTimeout)
		return
	}
	log.Printf("[compaction] compress exp=%d block=%v: %v", ts.ID(), b.Members, err)
}

// commitBlock does the parts of foldBlock that MUST be serial: the liveness
// recheck (DB read + in-memory graph walk) and the digest write. Returns true
// only when a commit failure (AddDigest) means the round must stop early.
//
// ctx is the COMMIT budget (F219), and since F221 it is actually honoured below:
// both the liveness walk and the digest transaction are issued with it. Before
// F221 the ctx was accepted and never dereferenced by the DB layer, so a wedged
// database held this goroutine (and the task's "running" lease) no matter what the
// budget said. A cancelled ctx therefore surfaces as an ordinary error from
// blockRevived/AddDigest, which is safe in both directions: an unprovable member
// stays unfolded (never folded on doubt), and a rolled-back digest leaves the block
// cold for the next round rather than half-written.
func (c *Compactor) commitBlock(ctx context.Context, ts *db.ExplorationStore, b block, nodeByID map[int64]*db.Node, cvers map[int64]int, generation int, hot map[int64]bool, body string) bool {
	// Re-read fresh liveness and drop any member that revived while we compressed.
	// perf: this used to call loadColdGraph — two unbounded (limit 2^30) queries plus
	// a full in-memory node/edge rebuild FOR EVERY BLOCK, i.e. O(blocks × (V+E)) of
	// DB + allocation work inside the maxDur=5min budget, so the tail of a big major
	// batch starved on ctx and failed to compress. Now it is a bounded neighbourhood
	// walk (see blockRevived).
	revived, err := blockRevived(ctx, ts, hot, b.Members)
	stats := roundStatsFrom(ctx)
	if err != nil {
		// Cannot prove liveness → refuse to fold. Folding a possibly-hot node is
		// irreversible; leaving the block cold just retries next round.
		log.Printf("[compaction] liveness recheck exp=%d block=%v: %v", ts.ID(), b.Members, err)
		return false
	}
	members := make([]int64, 0, len(b.Members))
	for _, mID := range b.Members {
		if !revived[mID] {
			members = append(members, mID)
		}
	}
	if len(members) < c.params.K {
		stats.skip() // block revived out from under us — leave those nodes hot, don't fold
		return false
	}
	final := block{Members: members, Anchors: b.Anchors}
	payload := digestPayload(body, final, nodeByID, generation, blockSignature(final, cvers))
	if _, err := ts.AddDigestContext(ctx, payload, members); err != nil {
		log.Printf("[compaction] add digest exp=%d: %v — aborting this round", ts.ID(), err)
		return true
	}
	stats.fold()
	return false
}

// foldBlocksParallel compresses a batch of blocks with bounded concurrency (F212).
//
// Layout (why this is safe):
//
//	Phase 1 — prepare (serial): poison check + hydration, in block order.
//	          Hydration mutates the shared nodeByID map, so it must not overlap.
//	          This also keeps the hydrate order deterministic.
//	Phase 2 — compress (parallel, bounded by c.blockConc): LLM calls only.
//	          Each call is a pure HTTP request against an immutable snapshot;
//	          the provider is stateless (openaiProvider holds only a Config
//	          struct), and the rate limiter uses its own bucket mutex, so
//	          overlapping calls are safe and the token-bucket serialises
//	          admission without serialising execution.
//	Phase 3 — commit (serial, in block order): liveness recheck + digest write.
//	          Order is preserved so that "block A committed before B" matches the
//	          serial path, and the DB writes never overlap.
//
// The round ctx is checked between phases. A per-block timeout is applied inside
// compressBlock; a block that times out is skipped and left cold for the next
// round. This function returns true if any commit failed (caller must stop).
func (c *Compactor) foldBlocksParallel(ctx context.Context, ts *db.ExplorationStore, g *coldGraph, blocks []block, nodeByID map[int64]*db.Node, cvers map[int64]int, generationFor func(block) int, hot map[int64]bool) bool {
	// Phase 1: prepare — serial, in order.
	tasks := make([]blockTask, 0, len(blocks))
	skipped := 0
	for _, b := range blocks {
		if ctx.Err() != nil {
			roundStatsFrom(ctx).deferRest()
			log.Printf("[compaction] parallel exp=%d: ctx done after %v/%v blocks prepared — rest deferred to next round", ts.ID(), len(tasks), len(blocks))
			return false
		}
		task, ok := c.prepareBlock(ctx, ts, b, nodeByID, cvers)
		if !ok {
			skipped++
			continue
		}
		tasks = append(tasks, task)
	}
	if skipped > 0 {
		log.Printf("[compaction] parallel exp=%d: %v block(s) skipped during prepare", ts.ID(), skipped)
	}
	if len(tasks) == 0 {
		return false
	}

	// Phase 2: compress — bounded parallel.
	bodies := make([]*string, len(tasks))
	var wg sync.WaitGroup
	sem := make(chan struct{}, c.blockConc)
	// F248②/R275: record the concurrency so the round line can state the width of
	// the race being observed (R268 measured the waste as exactly blockConc+1).
	roundStatsFrom(ctx).setBlockConc(c.blockConc)
	for i := range tasks {
		if ctx.Err() != nil {
			// F253/R307: record that this round stopped early and left work behind.
			// R307 read 46/46 production rounds reporting deferred=0 — including
			// rounds that did break here — because the parallel path (the only one
			// production runs, blockConc=3) never set the flag, while the serial path
			// and phase 1 both did. `deferred` is the flag the round line prints and
			// the F248② ledger counts as "stopped early", so leaving it unset made
			// the strongest stop signal structurally uninformative.
			//
			// It cannot over-report: this branch is unreachable unless the round ctx
			// is already cancelled, and the same dead ctx means every remaining block
			// would fail identically (the loop would just burn them). A block that
			// merely fails or times out does NOT come through here — this records a
			// fact about the ROUND, not about one block.
			roundStatsFrom(ctx).deferRest()
			break // maxDur elapsed — remaining blocks stay unfolded
		}
		wg.Add(1)
		sem <- struct{}{}
		// F240/R268: re-check AFTER acquiring the slot.
		//
		// sem<- is UNBUFFERED relative to the work it admits: it can block for as
		// long as the slowest in-flight compress takes (p90 ~55s, and the round
		// budget is exactly what makes it interesting). The pre-check above is
		// therefore STALE by the time a slot arrives. Before this fix we still
		// `go`'d at that point, and the goroutine's first act was to call
		// compressBlock with an already-expired ctx — which fails immediately
		// (llm attempt "failed after 0s", latency_ms=0) after consuming a slot.
		//
		// Measured on exp14 (R268): failed=4 in every one of 7 rounds, i.e. a
		// CONSTANT 4 = blockConc(3) in flight + this one — 28 wasted slot-time
		// slices totalling 518.4s (5.9%-17.2% of slot capacity, mean 11.5%) and
		// 2.6-3.0 digests/round of lost throughput. The four blocks were ordinary
		// (2549/1234/847/1324 B, zero 32K-tier calls); their only shared property
		// is landing in the round-tail window where the budget is already spent,
		// which is the signature of this race, not of the blocks.
		//
		// The slot must be returned by hand: the deferred `<-sem`/`wg.Done()` pair
		// lives INSIDE the goroutine we are deliberately not starting. Releasing
		// here (not letting the defer do it) is the whole point — double-release
		// would be just as wrong, so the two statements below are the only ones
		// on this path and the goroutine below is never entered.
		//
		// break is correct, not continue: the budget is exhausted, so every
		// remaining block's compress would fail the same way. Preparing them is
		// not even reached — their bodies stay nil and Phase 3 skips them, i.e.
		// they stay cold for the next round exactly as the phase-2 contract says.
		if ctx.Err() != nil {
			<-sem
			wg.Done()
			// F248②/R275: this IS the TOCTOU window, observed rather than inferred.
			// The slot arrived and the budget was already spent — the exact condition
			// F240/R268 is about. Counting it makes "did the window ever open?" a
			// question the log answers, instead of one an operator has to guess from
			// a `failed=0` that a round too short to race would report anyway.
			roundStatsFrom(ctx).openWindow()
			// F253/R307: same reason as the pre-check above — this break also leaves
			// every remaining block unfolded. The two breaks are one decision reached
			// from two points (the second exists because `sem <-` can block past a
			// live pre-check), so both must record the round as having stopped early;
			// otherwise a round that hit the F240 window — the shape R307 measured on
			// the 5m production rounds — would still report deferred=0.
			roundStatsFrom(ctx).deferRest()
			break // maxDur elapsed while WAITING for a slot — rest stay unfolded
		}
		go func(i int) {
			// F218 (R203): DEFER ORDER IS LOAD-BEARING — deferred calls run LIFO, so
			// the recover registered LAST runs FIRST. It must be innermost: a panic
			// raised here lands on THIS goroutine's stack, out of reach of both the
			// caller's frames and runTaskRoutine's barrier (server/engine.go, a
			// different goroutine), so before F218 any panic inside compressBlock /
			// the provider adapter / llmrec / the store killed the whole artex
			// process and every other task with it.
			//
			//   wg.Done  runs LAST  — the wait can never be left uncounted;
			//   <-sem    runs 2nd   — the concurrency slot is always released;
			//   recover  runs FIRST — the panic is recorded here and swallowed.
			//
			// Putting recover after wg.Done would also "work" only if nothing
			// panicked between them; keeping it innermost is what makes the
			// accounting provably unconditional.
			defer wg.Done()
			defer func() { <-sem }()
			defer func() {
				if r := recover(); r != nil {
					// bodies[i] is nil by construction (it is only assigned by the
					// success path below), so the commit phase skips this block as
					// "compress failed" instead of folding a half-written body. Set
					// it explicitly so that invariant does not depend on where the
					// panic hit.
					bodies[i] = nil
					// NOT poisoned on purpose: handleCompressError classifies ERRORS
					// about the request bytes. A panic is a defect in the code path,
					// not a permanent fact about this block's request, so poisoning
					// would lock the block out for the whole TTL over a bug that may
					// not even repeat. Unpoisoned + uncovered ⇒ retried next round.
					roundStatsFrom(ctx).panicBlock()
					c.recordBlockPanic(ts.ID(), tasks[i].b.Members, r)
				}
			}()
			// compressBlock uses its own per-block timeout; the round ctx is the
			// parent, so maxDur still applies as an outer bound.
			attemptStart := time.Now()
			body, err := c.compressBlock(ctx, g, tasks[i], nodeByID)
			if err != nil {
				// F252/R310: same classification as the serial path — a block that
				// dies because the round budget is gone is a casualty of the round
				// ending, not a TOCTOU start-on-dead-ctx failure.
				roundStatsFrom(ctx).failForAttempt(ctx, err)
				c.handleCompressError(ctx, ts, tasks[i].b, cvers, err)
				return
			}
			// F216/R207 (c): same recovery signal as the serial path. The cutoff is
			// this attempt's OWN start, so a neighbour's success in this same batch
			// cannot clear a record this attempt just created (see clearPoisonOnSuccess).
			c.clearPoisonOnSuccess(attemptStart)
			// F238: this block produced a body, so ITS OWN truncation streak is over.
			// Per-signature, so a sibling goroutine's success cannot reset it (that
			// would be the F216 mistake in a new table) — and only this goroutine
			// writes tasks[i].sig's counter, so no extra locking question arises.
			c.clearTruncStreakOnSuccess(tasks[i].sig)
			bodies[i] = &body
		}(i)
	}
	wg.Wait()

	// Phase 3: commit — serial, in block order.
	//
	// F219 (R206): this phase does NOT consult the round ctx. The round ctx expiring
	// is what happened during the LLM phase, and by the time we are here the bodies
	// it produced are already generated and already billed — discarding them to
	// honour a budget that has already been spent buys nothing and costs a full
	// re-run next round. Measured on eea1f852 with one slow block of six: the serial
	// path committed 6 members, the parallel path committed 0, because the old first
	// line here was `if ctx.Err() != nil { return }`. See defaultCompactionCommitBudget
	// for why this is a separate 30s budget rather than an unchecked loop.
	//
	// The loop is therefore gated on ccb (commit budget), which is only reached when
	// there is a body to commit: a block whose LLM call failed or timed out simply
	// has bodies[i] == nil and is skipped, never charged to the commit budget.
	committed := 0
	stopped := false
	ccb, ccancel := c.commitContext(ctx)
	defer ccancel()
	for i := range tasks {
		if bodies[i] == nil {
			continue // compress failed/timed out — already logged, block left cold
		}
		// Budget check sits AFTER the nil check on purpose: it must gate STARTING a
		// commit, never the decision to keep a result we already hold.
		if ccb.Err() != nil {
			roundStatsFrom(ctx).deferRest()
			log.Printf("[compaction] parallel exp=%d: commit budget (%v) exhausted after %v/%v blocks committed — rest kept cold for next round",
				ts.ID(), c.commitBudget, committed, len(tasks))
			return stopped
		}
		gen := generationFor(tasks[i].b)
		if c.commitBlock(ccb, ts, tasks[i].b, nodeByID, cvers, gen, hot, *bodies[i]) {
			stopped = true
			break // commit failure: stop the round, let the next one re-derive
		}
		committed++
	}
	if committed > 0 && ctx.Err() != nil {
		log.Printf("[compaction] parallel exp=%d: round budget spent during compression, but %v completed block(s) were still committed (F219)",
			ts.ID(), committed)
	}
	return stopped
}

// commitContext builds the context the COMMIT phase runs under (F219).
//
// It is intentionally NOT derived from the round ctx's remaining time: the round
// budget is the LLM phase's budget, and inheriting it means a round that ran out
// while compressing would have a zero-length commit phase — the exact bug. It keeps
// the round ctx's cancellation VALUES (so per-request tracing/session headers still
// flow) but detaches cancellation, then applies c.commitBudget, so the phase is
// bounded by its own wall clock.
//
// A zero/negative commitBudget means "no commit budget": the phase is bounded only
// by the work itself. That is the escape hatch for an operator whose DB is the slow
// part and who would rather block than re-derive; the default is 30s.
func (c *Compactor) commitContext(ctx context.Context) (context.Context, context.CancelFunc) {
	if ctx == nil {
		ctx = context.Background()
	}
	var base context.Context
	var cancel context.CancelFunc
	if c.commitBudget <= 0 {
		base, cancel = context.WithCancel(context.WithoutCancel(ctx))
	} else {
		base, cancel = context.WithTimeout(context.WithoutCancel(ctx), c.commitBudget)
	}
	// F402 (AG-03): still honour F219 independence from round-timeout expiry and
	// plain cancels, but never grant a 30s commit window when the task itself was
	// explicitly aborted (deleted / paused / goal-met / shutdown).
	if isHardCompactionAbort(ctx) {
		cancel()
		return base, cancel
	}
	stop := context.AfterFunc(ctx, func() {
		if isHardCompactionAbort(ctx) {
			cancel()
		}
	})
	return base, func() {
		stop()
		cancel()
	}
}

// recordBlockPanic logs one compressed-block panic with the block's membership,
// the recovered value and the full stack.
//
// F218 (R203): the parallel compression goroutine had no recover(), and the only
// barrier (runTaskRoutine in server/engine.go) lives on a different goroutine
// stack, so it could not see the panic. An unrecovered panic in ANY goroutine
// terminates the process — every task, not just the one being compacted — which
// made one defective block a process-fatal event. This is the recovery's log
// half; the recovery itself is the innermost defer in foldBlocksParallel.
//
// Kept as a method (not an inline closure) so the two facts that make it safe to
// call from a recovering frame are explicit: it never panics itself, and it never
// writes to the poison map (see the call site for why a panic must not poison).
func (c *Compactor) recordBlockPanic(expID int64, members []int64, r any) {
	// The reporting path is the LAST line of defence: log, ?, -style formatting of
	// an arbitrary recovered value can itself panic (a type whose String() panics,
	// for instance), and that would be an unrecovered panic in a self-started
	// goroutine — exactly what this barrier exists to prevent. Contain it.
	defer func() {
		if r2 := recover(); r2 != nil {
			log.Printf("[compaction] panic 上报路径自身又 panic（已忽略，进程不受影响）: %v", r2)
		}
	}()
	log.Printf("[compaction] PANIC during block compression exp=%d block=%v（已兜底：本块本轮跳过，进程与其它块/其它任务不受影响）: %v\n%s",
		expID, members, r, debug.Stack())
}

// blockRevivedHopLimit caps how far the commit-time liveness walk expands from the
// block's members. 4 is far more than the real shapes need (member ← intent ←
// derived intent ← goal) while keeping the read bounded: the walk fetches one
// frontier per hop, so cost is O(neighbourhood), not the old per-block O(V+E).
const blockRevivedHopLimit = 4

// blockRevived reports which of the block's members are hot right NOW, so the
// commit can drop them. A member counts as hot when EITHER
//
//	(a) the round-start snapshot already marked it hot (hot, = g.hotSet(): live
//	    intent / ancestor of one going downstream / live intent's direct child), or	(b) a FRESH read shows it is hot under the SAME rule as hotSet: it is a live
//	    intent, an ancestor of one (any number of hops upstream), or a direct
//	    child of one.
//
// (b) is what actually closes the race the old per-block full reload was there
// for: a member that was reopened, or that gained a live neighbour, during the
// compress call.
//
// Why the fresh check needs the full ancestor closure and not "one hop": the old
// version looked only at the member itself, its direct parent(s) and its direct
// child(ren). For M(done) ← P(done) ← G, where G is reopened while the body is
// being generated, the member M is an ancestor of a live intent and hotSet calls
// it hot — but the one-hop look saw only P (settled) and no live child, so M was
// folded anyway. foldBlock's own comment calls folding a possibly-hot node
// IRREVERSIBLE, so "hot by one rule, cold by the other" is not an acceptable
// discrepancy (OCR 缺陷 12 / M-10).
//
// Cost: the neighbourhood of the members is read ONCE (a bounded multi-hop
// EdgesTouching walk + one NodesByIDs), then all liveness propagation happens in
// memory. The old per-block loadColdGraph ran O(V+E) of DB + allocation work per
// block and starved the tail of a big major batch inside the maxDur budget. The
// walk is capped at blockRevivedHopLimit hops so a pathological graph cannot make
// it unbounded; longer chains than the cap can only make this check UNDER-reach,
// which is why the returned set is intersected with "don't fold on doubt" rather
// than used to force a fold.
//
// Errors are returned, never swallowed: an unprovable member must stay unfolded,
// not be folded on optimism.
//
// F221 (R212): ctx is threaded through to the two DB reads below
// (EdgesTouchingContext / NodesByIDsContext). Before that, this function took no ctx
// at all, so the commit phase's 30s budget (F219) could not interrupt a walk that was
// already blocked in the database — the budget gated "start the next block" only.
func blockRevived(ctx context.Context, ts *db.ExplorationStore, hot map[int64]bool, members []int64) (map[int64]bool, error) {
	out := make(map[int64]bool, len(members))
	var need []int64
	for _, m := range members {
		if hot[m] {
			out[m] = true
			continue
		}
		need = append(need, m)
	}
	if len(need) == 0 {
		return out, nil
	}
	// Bounded multi-hop fetch of the members' neighbourhood.
	ids := append([]int64(nil), need...)
	seenID := make(map[int64]bool, len(need))
	for _, id := range need {
		seenID[id] = true
	}
	frontier := append([]int64(nil), need...)
	var edges []db.Edge
	for hop := 0; hop < blockRevivedHopLimit && len(frontier) > 0; hop++ {
		touch, err := ts.EdgesTouchingContext(ctx, frontier)
		if err != nil {
			return nil, err
		}
		var next []int64
		for _, e := range touch {
			if e.Rel == db.RelCovers { // derived view layer — same filter as coldGraph
				continue
			}
			edges = append(edges, e)
			for _, id := range []int64{e.From, e.To} {
				if !seenID[id] {
					seenID[id] = true
					next = append(next, id)
					ids = append(ids, id)
				}
			}
		}
		frontier = next
	}
	nodes, err := ts.NodesByIDsContext(ctx, ids)
	if err != nil {
		return nil, err
	}
	live := make(map[int64]bool, len(nodes))
	for _, n := range nodes {
		if n != nil && isLiveIntent(cgNode{ID: n.ID, Kind: n.Kind, State: n.State}) {
			live[n.ID] = true
		}
	}
	if len(live) == 0 {
		return out, nil // nothing revived in the neighbourhood
	}
	parents := map[int64][]int64{}
	children := map[int64][]int64{}
	for _, e := range edges {
		parents[e.To] = append(parents[e.To], e.From)
		children[e.From] = append(children[e.From], e.To)
	}
	// hotSet rule: live intent + every ancestor (upstream closure, to a fixed point).
	hotNow := make(map[int64]bool, len(live))
	stack := make([]int64, 0, len(live))
	for id := range live {
		hotNow[id] = true
		stack = append(stack, parents[id]...)
	}
	for len(stack) > 0 {
		id := stack[len(stack)-1]
		stack = stack[:len(stack)-1]
		if hotNow[id] {
			continue
		}
		hotNow[id] = true
		stack = append(stack, parents[id]...)
	}
	// hotSet rule: a live intent's DIRECT children (its freshly produced facts).
	for id := range live {
		for _, c := range children[id] {
			hotNow[c] = true
		}
	}
	for _, m := range need {
		if hotNow[m] {
			out[m] = true
		}
	}
	return out, nil
}

// generationFor computes a digest's重摘代次 (§1): 1 for a fresh fold; for a major
// merge, max(generation) over the active digests that overlap this block's
// members, +1.
func (c *Compactor) generationFor(b block, active []*db.Node) int {
	if len(active) == 0 {
		return 1
	}
	memberSet := make(map[int64]bool, len(b.Members))
	for _, m := range b.Members {
		memberSet[m] = true
	}
	best := 0
	for _, d := range active {
		_, gen := digestSigGen(d)
		for _, m := range digestMemberIDs(d) {
			if memberSet[m] {
				if gen > best {
					best = gen
				}
				break
			}
		}
	}
	return best + 1
}

// tryStart acquires the per-task compaction lock, honoring the cooldown.
func (c *Compactor) tryStart(expID int64) bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.running[expID] {
		return false
	}
	if t, ok := c.lastRun[expID]; ok && time.Since(t) < c.cooldown {
		return false
	}
	c.running[expID] = true
	return true
}

func (c *Compactor) registerRun(expID int64, cancel context.CancelCauseFunc) *compactionRun {
	run := &compactionRun{cancel: cancel, done: make(chan struct{})}
	c.mu.Lock()
	if c.active == nil {
		c.active = map[int64]*compactionRun{}
	}
	c.active[expID] = run
	c.mu.Unlock()
	return run
}

func (c *Compactor) finishRun(expID int64, run *compactionRun) {
	c.mu.Lock()
	c.running[expID] = false
	c.lastRun[expID] = time.Now()
	if c.active[expID] == run {
		delete(c.active, expID)
	}
	c.mu.Unlock()
	if run != nil {
		close(run.done)
	}
}

func (c *Compactor) finish(expID int64) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.running[expID] = false
	c.lastRun[expID] = time.Now()
}

// CancelAndWait cancels any in-flight background compaction for expID and waits
// until the goroutine exits or ctx expires (F402 / AG-03). Safe on nil Compactor.
func (c *Compactor) CancelAndWait(ctx context.Context, expID int64) error {
	if c == nil {
		return nil
	}
	c.mu.Lock()
	run := c.active[expID]
	c.mu.Unlock()
	if run == nil {
		return nil
	}
	run.cancel(AbortTaskDeleted)
	if ctx == nil {
		<-run.done
		return nil
	}
	select {
	case <-run.done:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

// Forget cancels any active compaction for expID and drops per-exploration
// bookkeeping so deleted tasks do not leak entries on long-lived Compactors.
func (c *Compactor) Forget(expID int64) {
	if c == nil {
		return
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if run := c.active[expID]; run != nil {
		run.cancel(AbortTaskDeleted)
	}
	delete(c.lastRun, expID)
	delete(c.noopUntil, expID)
	if !c.running[expID] {
		delete(c.running, expID)
	}
}

func (c *Compactor) applyMajorBackoff(expID int64, stats *roundStats) {
	if stats == nil {
		return
	}
	if stats.Noop() {
		c.noteMajorNoop(expID)
	} else {
		c.clearMajorNoop(expID)
	}
}

// majorNoopBackoff is how long a no-op major suppresses the next one. Long enough
// that a task whose graph is stable stops paying the 74ms re-derivation on every
// planner wake-up, short enough that a genuinely new cold cluster is picked up
// within a few minutes rather than never.
//
// F391 · the value is a deliberate trade: too short and the spin returns, too long
// and a real change waits. 10 minutes matches the production wake-up cadence that
// exposed the spin (seven rounds 01:49–02:27), so a stable graph costs one round per
// window instead of one per wake-up.
const majorNoopBackoff = 10 * time.Minute

// majorBackedOff reports whether a recent no-op major should suppress this one.
//
// F392 P2-2 · this is a PURE READ: it does not delete an expired entry.
//
// The earlier version deleted on read ("window elapsed — try again"), which made the
// back-off consumable by a caller that then failed to start a round: OnPlannerRound
// calls this, decides to allow major, and only afterwards reaches tryStart — which
// can still refuse (60s cooldown, or a round already running). The entry was already
// gone by then, so the next wake-up paid the full re-derivation even though no major
// had run in between.
//
// Expired entries are reclaimed on the write paths instead (noteMajorNoop overwrites,
// clearMajorNoop deletes), and the map is bounded by the same per-exploration key
// space as `running`/`lastRun`, so leaving a stale timestamp here cannot grow it.
func (c *Compactor) majorBackedOff(expID int64) bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	until, ok := c.noopUntil[expID]
	return ok && time.Now().Before(until)
}

// noteMajorNoop records that a major round produced no change, arming the back-off.
//
// Called from the round's own goroutine after major() returns, so it observes the
// stats that round actually accumulated rather than a snapshot taken before it ran.
func (c *Compactor) noteMajorNoop(expID int64) {
	c.mu.Lock()
	defer c.mu.Unlock()
	// R393 P1-1 · log when this call RE-ARMS an already-expired window, not when the
	// key is merely absent.
	//
	// The first version keyed the log on `_, already := c.noopUntil[expID]` — "the key
	// is not in the map". After F392 turned majorBackedOff into a pure read, nothing
	// deletes an expired entry except clearMajorNoop, so the key stays forever and the
	// condition becomes true exactly ONCE per exploration, for the whole process life:
	//
	//	第 1 次 backing off → 239 字节
	//	第 2/3 次           → 0 字节        (R393 实测)
	//
	// That destroyed the ONLY operational signal that says the back-off is working, on
	// the very batch whose goal was to make it observable — the opposite of intended.
	//
	// The right question is "was the window still live?", not "is the key absent?".
	// A live window is re-armed silently (one line per 10 minutes would be noise); an
	// absent-or-expired one means work was skipped and is now resuming, which is news.
	// R394 P2-0 · take the clock ONCE. Two `time.Now()` calls give the predicate and
	// the stored deadline different time bases, so a `prev` landing between them is
	// judged "still live" (silent) by the check but written from a later instant — a
	// nanosecond-wide self-inconsistency, in the one piece of code whose whole subject
	// is window boundaries.
	now := time.Now()
	prev, had := c.noopUntil[expID]
	if !had || !now.Before(prev) {
		log.Printf("[compaction] major exp=%d: nothing to create — backing off the monotone "+
			"trigger for %v (F391). 未压缩的冷单例成不了块是 GROUPING 问题，重跑同一轮分组不会改变它",
			expID, majorNoopBackoff)
	}
	c.noopUntil[expID] = now.Add(majorNoopBackoff)
}

// clearMajorNoop drops the back-off because a round DID produce work — the graph
// moved, so the trigger must be free to fire again immediately.
func (c *Compactor) clearMajorNoop(expID int64) {
	c.mu.Lock()
	defer c.mu.Unlock()
	delete(c.noopUntil, expID)
}

// --- F192: permanent-failure bookkeeping ---

// blockPoisoned reports whether sig is currently remembered as permanently
// failed. Entries expire after poisonedBlockTTL so a later config/gateway fix is
// picked up without a restart.
//
// F201 (R164 缺口⑤): an entry is ALSO dropped the moment the resolved upstream
// changes (profile switch / failover / rebinding). The failure was recorded
// against one profile's request validation; a different endpoint is a genuinely
// different request, so honouring the record there suppressed work that would
// have succeeded. The F192 escalation log tells the operator to fix
// thinking_type/reasoning_effort — this is what makes that fix take effect on the
// next round instead of after 6h or a restart.
func (c *Compactor) blockPoisoned(sig string) (poisonEntry, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	entry, ok := c.poisoned[sig]
	if !ok {
		return poisonEntry{}, false
	}
	if time.Since(entry.at) > c.poisonTTLOr() {
		delete(c.poisoned, sig)
		// F221: an expired record opens a FRESH release window. Time passing is new
		// information, so the F216 success-triggered allowance must not stay spent
		// forever — otherwise a block that exhausted its cap early would be limited
		// to one probe per TTL for the rest of the process's life even when the
		// upstream later recovers with neighbours succeeding every round.
		delete(c.released, sig)
		log.Printf("[compaction] permanent-failure record EXPIRED (TTL %v, failed %v ago) — the block will be retried once; if the cause persists it is re-poisoned immediately",
			c.poisonTTLOr(), time.Since(entry.at).Round(time.Second))
		return poisonEntry{}, false
	}
	// Unknown epoch on either side ("") cannot prove a change: keep the TTL rule.
	if cur := llm.FailoverEpochOf(c.prov); entry.epoch != "" && cur != "" && entry.epoch != cur {
		delete(c.poisoned, sig)
		// F221: same reasoning as the TTL branch — a different upstream is a
		// genuinely different request, so this signature's spent releases describe
		// an endpoint that is no longer being asked.
		delete(c.released, sig)
		log.Printf("[compaction] clearing stale permanent-failure record for a block: upstream changed (%s → %s); the block will be retried on this profile", entry.epoch, cur)
		return poisonEntry{}, false
	}
	return entry, true
}

// poisonTTLOr returns the configured poison lifetime, falling back to the package
// default when the field is unset (a Compactor built by hand rather than through
// NewCompactor). A zero value here would otherwise mean "expire instantly" and
// silently re-enable the retry storm F192 fixed.
func (c *Compactor) poisonTTLOr() time.Duration {
	if c.poisonTTL > 0 {
		return c.poisonTTL
	}
	return defaultCompactionPoisonTTL
}

// truncTTLOr returns the configured truncation-suppression lifetime, falling back
// to the package default for a hand-built Compactor (F238). A zero value would mean
// "expire instantly", i.e. silently turn the suppression into a no-op.
func (c *Compactor) truncTTLOr() time.Duration {
	if c.truncTTL > 0 {
		return c.truncTTL
	}
	return defaultCompactTruncTTL
}

// truncSuppressed reports whether sig is currently suppressed for truncation, and
// returns the remaining window for the log (F238/R251+R258).
//
// This is the SECOND skip gate prepareBlock consults, kept separate from
// blockPoisoned on purpose: a truncation is a size fact with a size remedy, and the
// poison path's success-triggered release would erase it every round.
func (c *Compactor) truncSuppressed(sig string) (time.Duration, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	e, ok := c.truncSuppress[sig]
	if !ok {
		return 0, false
	}
	if e.until.IsZero() {
		// Streak still accumulating: not suppressed yet. The entry is bookkeeping, not
		// a verdict, so it must NOT cause a skip.
		return 0, false
	}
	now := time.Now()
	if !now.Before(e.until) {
		// Window elapsed: drop the record entirely so the next round starts a FRESH
		// streak. Keeping the old streak across the expiry would mean the very next
		// truncation immediately re-suppresses, i.e. the block would never get its
		// probe — the failure mode the TTL exists to prevent.
		delete(c.truncSuppress, sig)
		log.Printf("[compaction] truncation suppression EXPIRED for a block (TTL %v) — it gets one probe this round; if it truncates again a fresh %d-round streak starts",
			c.truncTTLOr(), c.truncStreakOr())
		return 0, false
	}
	return e.until.Sub(now), true
}

// truncStreakOr returns the configured streak, falling back to the package default
// for a hand-built Compactor. Zero means "disabled" and is returned as-is.
func (c *Compactor) truncStreakOr() int {
	switch {
	case c.truncStreak == truncStreakDisabled:
		return 0 // explicitly disabled
	case c.truncStreak > 0:
		return c.truncStreak
	default:
		// Zero = unset (hand-built Compactor). Default to ON: a compactor built by
		// hand should behave like the shipped one, not silently re-enable the
		// every-round ladder. Tests that want it off set truncStreakDisabled.
		return defaultCompactTruncStreak
	}
}

// noteTruncation records ONE round of truncation for sig and, once the streak
// reaches the configured N, arms a suppression window (F238/R251+R258).
//
// Called from handleCompressError's truncatedOutputError branch — which runs ONCE
// per block per round, AFTER the in-round escalation ladder has exhausted. That is
// what makes the counter count ROUNDS: the ladder's up-to-3 calls are one event here.
// (Counting at compressAt/compressWith instead would reach N=3 inside a single round
// and suppress on first sight, which the design explicitly forbids.)
func (c *Compactor) noteTruncation(sig string, ts *db.ExplorationStore, b block, err error) {
	n := c.truncStreakOr()
	if n <= 0 {
		return // mechanism disabled (ARTEX_COMPACT_TRUNC_STREAK=0)
	}
	c.mu.Lock()
	if c.truncSuppress == nil {
		c.truncSuppress = map[string]truncStreakEntry{} // hand-built Compactor (tests)
	}
	e := c.truncSuppress[sig]
	e.streak++
	e.at = time.Now()
	armed := false
	if e.streak >= n && e.until.IsZero() {
		e.until = e.at.Add(c.truncTTLOr())
		armed = true
	}
	c.truncSuppress[sig] = e
	// Bound the map like poisonBlock does: signature churn (a content_version bump
	// produces a new signature per edit) must not grow it without bound. Only entries
	// past their window are dropped, so a live suppression is never evicted.
	if len(c.truncSuppress) > maxTruncSuppressed {
		now := time.Now()
		for k, ent := range c.truncSuppress {
			if !ent.until.IsZero() && !now.Before(ent.until) {
				delete(c.truncSuppress, k)
			}
		}
		// Still over the cap with nothing expired (a burst of simultaneous oversize
		// blocks): drop the LONGEST-settled plain streak counters, never an armed
		// suppression. Losing a plain counter only resets an allowance — it fails in
		// the direction of doing work, which is the safe side.
		if len(c.truncSuppress) > maxTruncSuppressed {
			oldest, oldestAt := "", time.Time{}
			for k, ent := range c.truncSuppress {
				if ent.until.IsZero() && (oldestAt.IsZero() || ent.at.Before(oldestAt)) {
					oldest, oldestAt = k, ent.at
				}
			}
			if oldest != "" {
				delete(c.truncSuppress, oldest)
			}
		}
	}
	streak, total := e.streak, len(c.truncSuppress)
	c.mu.Unlock()

	if armed {
		// F229's lesson: a mechanism that changes what the round DOES must say so.
		log.Printf("[compaction] TRUNCATION SUPPRESSION ARMED exp=%d block=%v: this block truncated on %d consecutive rounds (last: %v) — skipping it for %v so it stops re-paying the output-budget ladder every round (%d block(s) tracked); it gets one probe when the window expires. Raise %s above %d if this block should compress",
			ts.ID(), b.Members, streak, err, c.truncTTLOr(), total, compactMaxOutEnv, compactMaxOutCeil)
		return
	}
	log.Printf("[compaction] block=%v truncation streak %d/%d (needs %d consecutive rounds before suppressing; last: %v)",
		b.Members, streak, n, n, err)
}

// clearTruncStreakOnSuccess resets sig's truncation streak (F238).
//
// This is the per-SIGNATURE half of "success resets the streak", and it is
// deliberately NOT the F216 shape: it does not touch other signatures, because a
// neighbour committing says nothing about whether THIS block fits the ceiling. It is
// called with the committed block's own signature, on the success path only.
//
// Why the reset matters: a block's grouping changes as its neighbours fold, so a
// block that truncated twice and then successfully compressed must not carry those
// two rounds toward a suppression that describes a shape it no longer has.
func (c *Compactor) clearTruncStreakOnSuccess(sig string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if _, ok := c.truncSuppress[sig]; !ok {
		return
	}
	delete(c.truncSuppress, sig)
}

// clearPoisonOnSuccess drops the poison records that the just-proven-healthy
// upstream no longer justifies.
//
// F216/R207: this is the FAST half of the fix, and it is the half a TTL cannot
// give — the moment ONE compression succeeds, the upstream demonstrably accepts
// requests again, so every block it previously abandoned is worth retrying on the
// very next round instead of after the TTL.
//
// Scope (deliberate, and the reason this is not "clear the whole map"):
//   - Only records made against the SAME resolved upstream are cleared. An epoch
//     mismatch means the poison describes a different endpoint's validation, and a
//     success here is no evidence about it (F201's argument, applied in reverse).
//   - When either epoch is "" (no FailoverEpoch reporter: test doubles, hand-built
//     adapters) there is nothing to scope on, so everything is cleared. That is the
//     safe direction: the worst case is one redundant probe per block, whereas the
//     alternative blinds every block forever.
//
// Why clearing ALL same-upstream records is safe even though poison is keyed per
// block signature: a permanent rejection is classified from the ERROR, not the
// body, and every cause the classifier promotes (4xx request-shape, 403
// subscription/permission) is upstream-wide, not block-specific. A block that fails
// for its own reasons stays out of this map entirely (oversize/context errors are
// explicitly non-permanent). The residual risk is one wasted call per block, paid
// once, in exchange for never silently abandoning work.
func (c *Compactor) clearPoisonOnSuccess(attemptStart time.Time) {
	cur := llm.FailoverEpochOf(c.prov)
	c.mu.Lock()
	if c.released == nil {
		c.released = map[string]poisonRelease{} // hand-built Compactor (tests)
	}
	if len(c.poisoned) == 0 && len(c.released) == 0 {
		c.mu.Unlock()
		return
	}
	cleared := 0
	retiredNow := 0
	now := time.Now()
	ttl := c.poisonTTLOr()
	for sig, entry := range c.poisoned {
		if cur != "" && entry.epoch != "" && entry.epoch != cur {
			continue // recorded against a different upstream — not proven healthy
		}
		// F216: ONLY records that already existed when this attempt STARTED are
		// proven stale by its success. A record stamped during the attempt (the
		// parallel path compresses several blocks at once) describes a failure the
		// success did not observe; clearing it would re-send that same block every
		// round and rebuild the retry storm F192 fixed — one permanently-bad block
		// could then be retried once per round instead of once per TTL, forever,
		// as long as any neighbour keeps succeeding.
		//
		// Strictly After (not !Before) on purpose: the platform clock is coarse
		// (Windows tick ~1-15ms), so a record written just before the attempt can
		// carry the SAME timestamp as attemptStart. Treating "same instant" as
		// pre-existing errs toward clearing, which costs at most one extra probe —
		// while misjudging it the other way re-introduces the retry storm.
		if entry.at.After(attemptStart) {
			continue
		}
		// F221/R212 P2: bound the RELEASES per signature, not the record.
		//
		// The paragraph above already predicted this exact hazard ("could then be
		// retried once per round ... forever, as long as any neighbour keeps
		// succeeding"); R212 measured it happening (5 rounds → 5 releases, TTL
		// never firing). One success cannot distinguish "the upstream recovered"
		// from "this block is bad for its own reasons while its neighbour is fine",
		// and the two are equally consistent with the release. So the first
		// poisonClears releases are granted (recovery is observed immediately in the
		// common case) and after that the neighbour-success signal stops being
		// trusted FOR THIS SIGNATURE.
		//
		// The record is NOT abandoned: blockPoisoned still drops it on TTL expiry —
		// and a TTL-expired record is re-poisoned only if the failure recurs, which
		// is the correct "one probe per TTL" cost R207 designed for. So recovery is
		// preserved at TTL granularity, not lost.
		if c.poisonClears > 0 {
			rel := c.released[sig]
			if rel.clears >= c.poisonClears {
				if !now.Before(rel.at.Add(ttl)) {
					// The window is as old as a TTL: grant a fresh allowance rather
					// than keeping the block locked out forever on stale evidence.
					rel = poisonRelease{}
				} else {
					continue // already announced when the cap was reached
				}
			}
			if rel.clears == 0 {
				rel.at = now
			}
			rel.clears++
			c.released[sig] = rel
			// Announce the transition ONCE per signature per window: this grant was
			// the last one, so the block is now held until the TTL or an upstream
			// change. Logging on every subsequent round would be the log-spam
			// version of the very storm this fix removes.
			if rel.clears == c.poisonClears {
				retiredNow++
			}
		}
		delete(c.poisoned, sig)
		cleared++
	}
	// Bound the release map on the same clock as the poison itself: a window older
	// than the TTL carries no evidence about the current upstream.
	//
	// NOTE (the subtle part, and the bug this comment exists to prevent): an entry
	// must NOT be removed merely because its signature is currently un-poisoned. A
	// release DELETES the poison record — that is the whole point of a release — so
	// pruning on "no longer poisoned" would reset the counter to zero in the same
	// call that spent it, and the cap below would never be reached. Only age may
	// expire a window, which is exactly what makes the cap a per-TTL allowance.
	for sig, rel := range c.released {
		if !now.Before(rel.at.Add(ttl)) {
			delete(c.released, sig)
		}
	}
	// Keep the map from growing without bound when signatures churn fast (content
	// version bumps produce a new signature per edit). Dropping the OLDEST windows is
	// safe: it grants an extra allowance rather than suppressing work, i.e. it fails
	// in the direction F216 preferred.
	if len(c.released) > maxPoisonedBlocks {
		cutoff := now
		for _, rel := range c.released {
			if rel.at.Before(cutoff) {
				cutoff = rel.at
			}
		}
		for sig, rel := range c.released {
			if len(c.released) <= maxPoisonedBlocks {
				break
			}
			if !rel.at.After(cutoff) {
				delete(c.released, sig)
			}
		}
	}
	c.mu.Unlock()
	if cleared > 0 {
		log.Printf("[compaction] upstream recovered (a compression succeeded on epoch %q): cleared %d permanently-failed block record(s) — they can be compacted again once their content regenerates", cur, cleared)
	}
	if retiredNow > 0 {
		log.Printf("[compaction] %d block(s) have used their %d success-triggered release(s) within one poison TTL (%v) without ever committing — keeping them suppressed until the TTL expires or the upstream changes (F221/R212)",
			retiredNow, c.poisonClears, ttl)
	}
}

// poisonBlock remembers a permanently-failed block and emits the escalation log
// F192 (c) asks for: the audit patterns that failed to catch this error matched
// on "not recognized" while the provider said "status 400", so a loud, greppable
// line naming the cause is the only signal an operator gets. Logged once per
// block signature (the first failure), not once per retry.
func (c *Compactor) poisonBlock(sig string, ts *db.ExplorationStore, b block, err error) {
	round, _ := ts.RoundNo()
	c.mu.Lock()
	if _, seen := c.poisoned[sig]; seen {
		c.mu.Unlock()
		return // already escalated this exact request
	}
	c.poisoned[sig] = poisonEntry{round: round, at: time.Now(), err: err, epoch: llm.FailoverEpochOf(c.prov)}
	// Bound the map: entries are only pruned on lookup, and a permanently-failing
	// provider would otherwise grow it one signature per abandoned block forever.
	// Past the cap, drop everything already expired; if nothing was (a burst of
	// simultaneous permanent failures), keep the map as-is and let TTL evict later
	// — never evict a LIVE entry, since that would resume the retry storm.
	if len(c.poisoned) > maxPoisonedBlocks {
		for k, e := range c.poisoned {
			if time.Since(e.at) > c.poisonTTLOr() {
				delete(c.poisoned, k)
			}
		}
	}
	total := len(c.poisoned)
	c.mu.Unlock()
	log.Printf("[compaction] PERMANENT-FAILURE exp=%d round=%d block=%v: request rejected and will NOT be retried (permanently unretryable, %d such block(s) suppressed): %v",
		ts.ID(), round, b.Members, total, err)
	log.Printf("[compaction] ALERT: %s", compactionAlertText(err))
}

// compactionAlertText explains a permanently-rejected compaction request to whoever
// is reading the log, and — this is the whole point — it must not send them to the
// WRONG place.
//
// F380/F382 · the previous text was a fixed sentence:
//
//	"Check thinking_type/reasoning_effort against the provider's requirements
//	 (e.g. a model that mandates adaptive thinking while ARTEX pins
//	 thinking.type=disabled)."
//
// It was written for F192's MiniMax case and never revisited, so by F382 it was
// actively misleading: the production failures that reached this line were CONTENT
// MODERATION rejections ("Inappropriate input/output rejected for security
// reasons"), and R382's controlled experiments ruled the thinking-mode hypothesis out
// — all three modes (as-is / omit / bare) returned 200 on the same bytes. An operator
// following the old text would go and reconfigure thinking.type, which cannot help,
// while the actual cause is in the payload.
//
// The replacement is derived from the error instead of hard-coded, so it can only
// name a cause the error actually supports. Ordering is the order the classifiers in
// llm/permanent.go decide, and the LAST branch is the honest one: when the body says
// nothing recognisable, say so and point at the body rather than guessing.
func compactionAlertText(err error) string {
	const head = "compaction cannot proceed on this model/profile — the request is rejected as invalid, so retrying it unchanged cannot succeed."

	if err == nil {
		return head
	}
	s := strings.ToLower(err.Error())

	// Content moderation. F382 routed this family OUT of the permanent path, so
	// reaching here means the routing regressed — say that, because the fix is not
	// in the payload, it is in permanent.go.
	//
	// CURRENTLY UNREACHABLE, by construction: permanent.go:91-93 returns false for
	// everything ContentSafetyRejected accepts, and the only production caller of this
	// function (foldBlock, via IsPermanentRequestError) gates on that verdict. R384
	// verified 0/10 reachable. It is kept as a tripwire — if someone reorders
	// permanent.go, this branch is what tells the operator that the fix is in the
	// classifier and not in the payload. Do not delete it as "dead code".
	if llm.ContentSafetyRejected(err) {
		return head + " 判定为内容审核拒绝（上游对请求 CONTENT 的策略判定），但 F382 已把该族分流到重试路径，" +
			"不应再走到 poisonBlock —— 这是分类器回归，请检查 llm.permanent.go 中 ContentSafetyRejected 的分流位置。"
	}

	// 403 MUST be decided BEFORE the thinking branch, because the thinking fallback
	// deliberately refuses to fire on a 403.
	//
	// R384 P1-1 · the previous ordering let the thinking branch answer first, so
	// `anthropic: status 403: permission_error: thinking.type=disabled not allowed`
	// produced a message claiming "IsThinkingModeRejected 已经自动重试过一轮" — while
	// permanent.go:215-217 returns false for ANY 403 before it ever considers the
	// mode. The operator was told a retry had happened that never happened, and was
	// steered away from the real 403 conclusion (subscription / permission). Same
	// disease as F382: a sentence asserting something the verdict does not support.
	//
	// ClassifyForbidden is the same function permanent.go consults, so this branch
	// cannot drift from the verdict it describes. Only ForbiddenPermanent is claimed
	// here; ForbiddenTransient/Unknown keep F201's conservative "no opinion" and fall
	// through (a 403 that never reaches this line anyway — it is not permanent).
	if llm.ClassifyForbidden(err) == llm.ForbiddenPermanent {
		return head + " 报错是 403 携带的鉴权/订阅/权限事实（permission_error / subscription / " +
			"account suspended 等），重发永远不会成功：请检查该 profile 的 API key 是否有效、" +
			"套餐是否到期、该模型是否在账号的可用路由内。"
	}

	// Thinking/reasoning mode. Note the auto-fallback: IsThinkingModeRejected already
	// spends one call with the mode cleared, so seeing this line means that fallback
	// also failed — re-checking the same thing by hand is not the next step.
	if (strings.Contains(s, "thinking") || strings.Contains(s, "reasoning")) &&
		(strings.Contains(s, "not supported") || strings.Contains(s, "not available") ||
			strings.Contains(s, "not enabled") || strings.Contains(s, "unsupported") ||
			strings.Contains(s, "not allowed") || strings.Contains(s, "adaptive")) {
		return head + " 报错指向 thinking_type / reasoning_effort 与供应商要求不符；" +
			"注意 IsThinkingModeRejected 已经用「清空该字段再试一次」自动重试过一轮，所以再手工改同一个字段不会有新结果 ——" +
			"下一步应改用不强制该模式的 profile，或让该模型走它自己的默认值。" +
			"（若该 403 属于鉴权/订阅族，上面那条分支会先命中，因为 403 从不触发 thinking 回退。）"
	}

	// Auth / subscription / permission — a human must change something.
	//
	// R384 P1-2 · 400 belongs here. permanent.go:159-162 groups 400 WITH 401/404/422
	// as the primary permanent family, so a bare `status 400: messages: roles must
	// alternate` (no marker string at all) is a permanent STRUCTURAL rejection — yet
	// this switch used to fall through to the "不属于任何已知族" tail, which was simply
	// false: it is a known family. The tail is only honest if it really knows nothing.
	// R384 P1-2 · 400 与 401/404/422 并列，是 permanent.go 里最主要的永久族，所以
	// 它必须在这里有自己的分支。此前它落到下面的「不属于任何已知族」兜底 —— 而那句
	// 话是**假的**：裸 400（`status 400: messages: roles must alternate`，无任何
	// marker 串）是一个**已知**的结构性拒绝。兜底只有在真的不知道时才诚实。
	//
	// 具体 marker 的判断放在 400 分支**内部**，而不是提到 switch 之前：像
	// `unsupported_parameter` 这种更精确的措辞应该给出更精确的建议，但一个 403
	// 正文里若碰巧带 `invalid_request_error`，仍应给出 403 的结论而不是结构建议。
	switch llm.HTTPStatus(err) {
	case 400:
		for _, marker := range []string{
			"unsupported_parameter", "not recognized", "unknown parameter", "unrecognized",
		} {
			if strings.Contains(s, marker) {
				return head + " 报错是请求结构问题（未知/不支持的参数名）。" +
					"请对照该供应商文档检查本次请求带上的参数名与取值，而不是 thinking 模式。"
			}
		}
		return head + " 报错是 400：请求体被供应商判为不合法（字段/取值/schema 不符，或角色顺序等结构约束）。" +
			"请对照该供应商文档逐项检查本次请求体；这不是账号或额度问题。"
	case 401, 403:
		return head + " 报错是鉴权/订阅/权限事实（401/403），重发永远不会成功：请检查该 profile 的 API key 是否有效、" +
			"套餐是否到期、该模型是否在账号的可用路由内。"
	case 404:
		return head + " 报错是 404：模型名或路由不存在。请核对该 profile 配置的 model 与 base_url 是否拼写正确、该模型是否已下线。"
	case 422:
		return head + " 报错是 422：请求体结构与供应商 schema 不符（字段类型/必填项/取值域）。请对照供应商文档检查本次请求的参数。"
	}

	// Malformed body: the parameter names below are the ones llm/permanent.go treats as
	// structural evidence, so naming them keeps the log consistent with the verdict.
	for _, marker := range []string{
		"unsupported_parameter", "not recognized", "unknown parameter", "unrecognized",
		"invalid_request_error", "invalid_request",
	} {
		if strings.Contains(s, marker) {
			return head + " 报错是请求结构问题（未知/不支持的参数、字段类型或 schema 不符）。" +
				"请对照该供应商文档检查本次请求带上的参数名与取值，而不是 thinking 模式。"
		}
	}

	// Nothing recognisable: do not invent a cause. The body is on the line above.
	return head + " 报错正文不属于任何已知族（审核 / thinking 模式 / 鉴权 / 结构），" +
		"因此不要按猜测去改配置 —— 请直接读上一行的原始报错正文，按它的措辞定位。"
}

// --- helpers: db ↔ coldgraph ---

// loadColdGraph reads the exploration's nodes + edges and builds the cold-graph
// view. The returned node index is LITE: identity/topology only (see
// hydrateNodePayloads for how the payload-dependent prompt path gets its data).
//
// F208: this used to call ts.Nodes(), which selects the full JSONB payload for
// every node. Graph construction is pure topology — it reads only ID/Kind/State
// (see cgNode) — so the payload was dead weight on every planner round:
// production measured 2,497 B/row full vs 24 B/row for the three columns that
// are actually used (104×), 75.7 ms of the 80.6 ms query being TOAST
// decompression of a payload nobody read. Compaction must still see the WHOLE
// graph, so the unbounded limit stays; only the projection narrowed.
func loadColdGraph(ts *db.ExplorationStore) (*coldGraph, map[int64]*db.Node, error) {
	// Compaction must see the WHOLE graph, not the default row caps — pass a very
	// high limit so the LIMIT clause is effectively unbounded for real task sizes.
	const allRows = 1 << 30
	nodes, err := ts.NodesLite(allRows)
	if err != nil {
		return nil, nil, err
	}
	edges, err := ts.Edges(allRows)
	if err != nil {
		return nil, nil, err
	}
	cgNodes := make([]cgNode, 0, len(nodes))
	byID := make(map[int64]*db.Node, len(nodes))
	for _, n := range nodes {
		cgNodes = append(cgNodes, cgNode{ID: n.ID, Kind: n.Kind, State: n.State})
		byID[n.ID] = n
	}
	cgEdges := make([]cgEdge, 0, len(edges))
	for _, e := range edges {
		cgEdges = append(cgEdges, cgEdge{From: e.From, Rel: e.Rel, To: e.To})
	}
	return newColdGraph(cgNodes, cgEdges), byID, nil
}

// hydrateNodePayloads fills in Payload for exactly the ids given, in one query.
//
// F208: loadColdGraph no longer fetches payloads, but the compression PROMPT
// genuinely needs them — buildCompressionInput renders each member's summary and
// confidence (nodeSummary/nodeConfidence) and each anchor's summary. So the
// payload is loaded per BLOCK, for the few ids that block actually renders,
// instead of for all ~22k nodes of the graph on every round. A block is a
// handful of nodes; this turns an O(V) payload read into O(block).
//
// The lite nodes carry the correct Kind/State already; only Payload is filled.
// Rows that come back without payload (a node deleted meanwhile) are left as-is:
// nodeSummary already treats a missing payload as "no summary", which is exactly
// the pre-F208 behaviour for a node that vanished mid-round.
func hydrateNodePayloads(ts *db.ExplorationStore, byID map[int64]*db.Node, ids []int64) error {
	if len(ids) == 0 {
		return nil
	}
	uniq := make([]int64, 0, len(ids))
	seen := make(map[int64]bool, len(ids))
	for _, id := range ids {
		if id == 0 || seen[id] {
			continue
		}
		seen[id] = true
		uniq = append(uniq, id)
	}
	full, err := ts.NodesByIDs(uniq)
	if err != nil {
		return err
	}
	for _, n := range full {
		if n == nil {
			continue
		}
		if lite := byID[n.ID]; lite != nil {
			lite.Payload = n.Payload
			continue
		}
		byID[n.ID] = n
	}
	return nil
}

func toDBStampOps(ops []stampOp) []db.StampOp {
	out := make([]db.StampOp, len(ops))
	for i, o := range ops {
		out[i] = db.StampOp{ID: o.ID, Set: o.Set, Round: o.Round}
	}
	return out
}

// applyStampsInPlace folds the just-applied ops into the in-memory stamp map so
// eligibility can be computed immediately without a re-read.
func applyStampsInPlace(stamps map[int64]*int64, ops []stampOp) {
	for _, o := range ops {
		if o.Set {
			r := o.Round
			stamps[o.ID] = &r
		} else {
			stamps[o.ID] = nil
		}
	}
}

// --- helpers: digest payload ---

// digestPayload builds the digest node payload (cold-digest §1): the body, the
// member ids split by kind (restore cache; source of truth is the covers edges),
// the anchor ids, the generation, and the change-detection signature.
func digestPayload(body string, b block, nodeByID map[int64]*db.Node, generation int, signature string) map[string]any {
	var facts, intents []int64
	for _, m := range b.Members {
		if n := nodeByID[m]; n != nil && n.Kind == db.KindIntent {
			intents = append(intents, m)
		} else {
			facts = append(facts, m)
		}
	}
	return map[string]any{
		"body":       body,
		"member_ids": map[string]any{"facts": facts, "intents": intents},
		"anchor_ids": b.Anchors,
		"generation": generation,
		"signature":  signature,
	}
}

func digestSigGen(n *db.Node) (string, int) {
	var p struct {
		Signature  string `json:"signature"`
		Generation int    `json:"generation"`
	}
	_ = json.Unmarshal(n.Payload, &p)
	return p.Signature, p.Generation
}

func digestMemberIDs(n *db.Node) []int64 {
	var p struct {
		MemberIDs struct {
			Facts   []int64 `json:"facts"`
			Intents []int64 `json:"intents"`
		} `json:"member_ids"`
	}
	_ = json.Unmarshal(n.Payload, &p)
	return append(append([]int64{}, p.MemberIDs.Facts...), p.MemberIDs.Intents...)
}

// --- helpers: compression input + LLM (§4) ---

func nodeSummary(n *db.Node) string {
	if n == nil {
		return ""
	}
	var p map[string]any
	if json.Unmarshal(n.Payload, &p) == nil {
		if s, ok := p["summary"].(string); ok {
			return s
		}
		if t, ok := p["text"].(string); ok {
			return t
		}
	}
	return ""
}

func nodeConfidence(n *db.Node) string {
	if n == nil {
		return ""
	}
	var p map[string]any
	if json.Unmarshal(n.Payload, &p) == nil {
		if c, ok := p["confidence"].(string); ok {
			return c
		}
	}
	return ""
}

// buildCompressionInput renders the connected sub-graph for the §4 prompt:
// member nodes (summary + id + kind + state + confidence), the internal blood
// edges among members, and — for a §3.1 shared-parent group — the anchor parents
// as context ("共同父 #p"), which are NOT members.
func buildCompressionInput(g *coldGraph, b block, nodeByID map[int64]*db.Node) string {
	memberSet := make(map[int64]bool, len(b.Members))
	for _, m := range b.Members {
		memberSet[m] = true
	}
	var sb strings.Builder
	sb.WriteString("【成员节点（要压缩的）】：\n")
	for _, m := range b.Members {
		n := nodeByID[m]
		kind := "fact"
		if n != nil && n.Kind == db.KindIntent {
			kind = "intent"
		}
		state := ""
		if n != nil {
			state = n.State
		}
		line := fmt.Sprintf("- #%d [%s/%s] %s", m, kind, state, nodeSummary(n))
		if conf := nodeConfidence(n); conf != "" {
			line += fmt.Sprintf(" (confidence=%s)", conf)
		}
		sb.WriteString(line)
		sb.WriteByte('\n')
	}
	// internal edges among members
	var edgeLines []string
	for _, m := range b.Members {
		for _, to := range g.children[m] {
			if memberSet[to] {
				edgeLines = append(edgeLines, fmt.Sprintf("- #%d 产出/派生→ #%d", m, to))
			}
		}
	}
	if len(edgeLines) > 0 {
		sb.WriteString("\n【成员之间的血缘边（父→子）】：\n")
		sort.Strings(edgeLines)
		sb.WriteString(strings.Join(edgeLines, "\n"))
		sb.WriteByte('\n')
	}
	if len(b.Anchors) > 0 {
		sb.WriteString("\n【共同父 / 上下文锚（不是成员，只用于理解这些结果从哪个意图探出）】：\n")
		for _, a := range b.Anchors {
			n := nodeByID[a]
			state := ""
			if n != nil {
				state = n.State
			}
			fmt.Fprintf(&sb, "- #%d [%s] %s\n", a, state, nodeSummary(n))
		}
	}
	return sb.String()
}

// compress runs the §4 body LLM call on one block. Uses the same model the agent
// runs on. Thinking is requested off (a pure summarization step, no reasoning
// tokens worth paying for) — but that preference is ASSERTED only where the
// provider accepts it: some models reject "disabled" outright
// (MiniMax-M3.1-Flash: "requires adaptive thinking"). See compressBlock.
func (c *Compactor) compress(ctx context.Context, g *coldGraph, b block, nodeByID map[int64]*db.Node) (string, error) {
	input := buildCompressionInput(g, b, nodeByID)
	// F228: the output budget is now a per-call value, so truncation can be
	// escalated instead of being retried forever at the same size. The loop is
	// BOUNDED by nextTruncatedMaxOut (8192 → 16384 → 32768, at most 2 extra calls)
	// precisely so this cannot become the unbounded retry ladder F192 had to kill.
	//
	// F232/R246: the false positive itself is fixed at the ROOT in compressWith —
	// the arithmetic signal (`outTok >= maxOut`) is now consulted only on the
	// EMPTY-body path, so a non-empty body that merely used its whole budget is
	// returned as the complete answer it is. The backstop below covers the shape
	// that remains possible: a provider that reports max_tokens yet stalls at a
	// self-imposed length no budget can raise. When a bigger budget buys no more
	// text we stop escalating rather than pay a third call for the same result,
	// and still return the ERROR — never the half body, because folding a
	// truncated sentence into a digest the planner trusts is the F228 corruption
	// this whole predicate exists to prevent.
	//
	// F238/R258 — THE PREDICATE WAS A CONJUNCTION, AND THAT MADE IT DEAD ON THE ONE
	// PROVIDER IT WAS WRITTEN FOR.
	//
	// The condition used to be:
	//
	//	trunc.outTok <= prev.outTok && len(trunc.body) <= len(prev.body)
	//
	// On a budget-swallowing provider — empty body, outTok pinned to the cap, exactly
	// the MiniMax-M3.1-Flash shape that produced the five production "empty body"
	// lines — the two components move in OPPOSITE directions as the cap rises:
	// outTok climbs with the cap (8192 → 16384 → 32768) while len(body) stays at 0.
	// An AND therefore needs BOTH components to stop, so the fallback never fired and
	// every round paid the full ladder: 57344 tokens in one block, one round (b21's
	// equivalent was 4500 — 12.7×).
	//
	// The question this fallback asks is "did a larger budget buy more TEXT?", so the
	// answer is len(body) ALONE. outTok measures budget CONSUMED, not text BOUGHT:
	// it rising while len(body) stays flat is the definition of a swallowed budget
	// (thinking), i.e. of buying nothing. Keeping outTok in the condition inverted
	// the intent — it made "the provider spent even more on nothing" read as progress.
	//
	// The rule is strict non-increase (no percentage threshold): a rung that returns
	// 12 bytes where the previous returned 10 has bought 2 bytes for +8192 tokens of
	// budget, which is not escalation, it is waste. More importantly a tolerance band
	// would still let the swallowing shape climb every rung whenever the noise sat
	// above the threshold. Silence on the empty-body path is the case that matters
	// most and 0 <= 0 stops it on the SECOND rung — one call, not three.
	//
	// outTok stays in the LOG below on purpose: it is the evidence an operator needs
	// to tell "the cap is not the binding constraint" (tokens burned, no text) apart
	// from "the cap really was binding" (text grew until the provider's own ceiling).
	var prev *truncatedOutputError
	for maxOut := c.maxOut; ; {
		body, err := c.compressAt(ctx, input, maxOut)
		if err == nil {
			return body, nil
		}
		var trunc *truncatedOutputError
		if !errors.As(err, &trunc) {
			return "", err
		}
		// F238/R258: the fallback is keyed on TEXT VOLUME ALONE. See the block
		// comment above for why outTok must not be part of this condition — it rises
		// with the cap on a budget-swallowing provider, so an AND with it never fires.
		if prev != nil && len(trunc.body) <= len(prev.body) {
			log.Printf("[compaction] block=%v still truncated at max_tokens=%d (stop_reason=%q, output_tokens=%d) but a larger budget bought no more TEXT (%d→%d bytes; budget burned %d→%d tokens) — the cap is not the binding constraint; leaving the block cold instead of paying another call",
				b.Members, trunc.maxOut, trunc.reason, trunc.outTok,
				len(prev.body), len(trunc.body), prev.outTok, trunc.outTok)
			return "", err
		}
		prev = trunc
		next, ok := nextTruncatedMaxOut(trunc.maxOut)
		if !ok {
			// Ceiling reached: report the truncation so foldBlock can leave the
			// block cold for the next round rather than poison it. The content did
			// not fit the largest budget we are willing to spend — that is a size
			// problem, not a broken upstream, and a smaller block grouping (after
			// other members fold) may well fit next round.
			log.Printf("[compaction] block=%v body truncated at max_tokens=%d (stop_reason=%q, output_tokens=%d) and the budget ceiling %d is already reached — leaving the block cold for the next round",
				b.Members, trunc.maxOut, trunc.reason, trunc.outTok, compactMaxOutCeil)
			return "", err
		}
		log.Printf("[compaction] block=%v body truncated at max_tokens=%d (stop_reason=%q, output_tokens=%d) — retrying the same block once with max_tokens=%d",
			b.Members, trunc.maxOut, trunc.reason, trunc.outTok, next)
		maxOut = next
	}
}

// compressAt runs one compression attempt at an explicit output budget, applying
// the F204/F201 thinking-mode fallback. Extracted from compress so the F228
// truncation ladder can re-drive a block at a larger budget without duplicating
// the thinking machinery.
func (c *Compactor) compressAt(ctx context.Context, input string, maxOut int) (string, error) {
	// F204/R170: the rejection is a fact about the UPSTREAM, not this block, so it
	// is remembered once and stamped onto every later request to the same upstream.
	// Without this, the (b) fallback below re-paid the identical 400 for all 33
	// blocks × up to 5 rounds = 127 rejections in one production batch.
	key := c.upstreamKey()
	if c.thinkingRejectedBy(key) {
		return c.compressWith(ctx, input, "", true, maxOut)
	}
	body, err := c.compressWith(ctx, input, "disabled", false, maxOut)
	if err == nil {
		return body, nil
	}
	if !llm.IsThinkingModeRejected(err) {
		return "", err
	}
	// Remember BEFORE the fallback: the model WILL reject any asserted mode, so the
	// fact is already established even if the fallback then fails (production's
	// 90 "empty body from model" responses happened on exactly this path, and left
	// no trace in the poison map because that error is not a permanent-request one).
	c.rememberThinkingRejected(key, err)
	// F192 (b): the mode we asked for is the problem, not the request. Clearing
	// the override lets the adapter omit the field entirely, so the provider
	// applies its own default — which for a model that "requires adaptive
	// thinking" is adaptive thinking. Exactly one retry: if this also fails, the
	// error is real and is handled by foldBlock as permanent/transient.
	//
	// F201 (R164 缺口①②): "omit the field entirely" is only true with the
	// omit flags set. Passing Thinking="" alone fell back to the PROFILE's
	// thinking_type/reasoning_effort, so with a profile that pins
	// thinking_type=disabled the retry body was byte-identical (R164 measured
	// exactly that) and the live MiniMax profile's reasoning_effort=max was
	// re-asserted too. The adapter-level flags suppress both.
	log.Printf("[compaction] thinking=disabled rejected by model, retrying once without asserting a thinking mode: %v", err)
	return c.compressWith(ctx, input, "", true, maxOut)
}

// upstreamKey identifies the upstream whose validation rules produced an error.
// An empty epoch means "cannot tell" (a test double or a hand-built adapter, see
// llm.FailoverEpoch), in which case the compactor falls back to a single shared
// key: remembering too broadly only costs the thinking=disabled preference, and
// only for a provider that already proved it refuses that preference.
func (c *Compactor) upstreamKey() string {
	if key := llm.FailoverEpochOf(c.prov); key != "" {
		return key
	}
	return "default"
}

// thinkingRejectedBy reports whether this upstream has already refused an asserted
// thinking mode (F204).
func (c *Compactor) thinkingRejectedBy(key string) bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.noThinking[key]
}

// rememberThinkingRejected records the upstream as one that refuses an asserted
// thinking mode, so later compressions omit it instead of being rejected first.
//
// F214/R198 缺口 2：R198 报告「remembering/noThinking 全为 0，首次被拒即记住是否
// 生效不可验证」。这里补的是**被拒的理由**：原来这行只说「记住了谁」，没说「凭什么
// 记住」，所以即使出现这行也无法判断这次学习是否学对了。reason 只在首次记住时
// 使用一次 —— 幂等仍由下面 `if !c.noThinking[key]` 在 c.mu 内保证，不新增账本，
// 因此同一个上游永远只产出一行，天然不会刷屏。
func (c *Compactor) rememberThinkingRejected(key string, reason error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.noThinking == nil {
		c.noThinking = map[string]bool{}
	}
	if !c.noThinking[key] {
		c.noThinking[key] = true
		detail := "<nil>"
		if reason != nil {
			detail = truncateForLog(reason.Error(), 300)
		}
		log.Printf("[compaction] remembering that upstream %q rejects an asserted thinking mode; "+
			"later compressions will omit the mode on the FIRST attempt instead of re-paying the rejection; "+
			"rejection=%s", key, detail)
	}
}

// compressWith issues the compression request with an explicit thinking override
// ("" omits it, inheriting the provider's configured/default mode).
//
// omitMode (F201) additionally suppresses the profile-level thinking_type AND
// reasoning_effort at the adapter, which is what makes the fallback a genuinely
// different request rather than a resend when the profile itself asserts the
// rejected mode. See llm.CompletionRequest.OmitThinking.
func (c *Compactor) compressWith(ctx context.Context, input, thinking string, omitMode bool, maxOut int) (string, error) {
	if maxOut <= 0 {
		maxOut = c.maxOut
	}
	req := llm.CompletionRequest{
		System:              []string{compressionSystemPrompt},
		Messages:            []llm.Message{llm.UserText(input)},
		MaxTokens:           maxOut,
		Thinking:            thinking,
		OmitThinking:        omitMode,
		OmitReasoningEffort: omitMode,
	}
	msg, stopReason, usage, err := c.prov.Complete(ctx, req)
	if err != nil {
		return "", err
	}
	body := strings.TrimSpace(msg.Text())
	if body == "" {
		// F228: distinguish the TWO ways an empty body happens, because they call
		// for opposite responses.
		//
		//   truncated at our own cap → the member content was too large for the
		//       budget, so the model spent every token thinking/summarising and
		//       emitted no visible text. Retrying the SAME cap is a guaranteed
		//       repeat; the cap must rise (see nextTruncatedMaxOut).
		//   genuinely empty (stop_reason=end_turn, few/no output tokens) → the
		//       model really returned nothing. That is not a truncation, and
		//       inflating the budget would not change it.
		if truncatedAtCap(stopReason, usage.OutputTokens, req.MaxTokens) {
			return "", &truncatedOutputError{
				maxOut: req.MaxTokens,
				reason: stopReason,
				outTok: usage.OutputTokens,
			}
		}
		return "", fmt.Errorf("empty body from model")
	}
	// A non-empty body cut off at the cap is ALSO truncation: it silently folds a
	// half-sentence into a digest that the planner then trusts. Treat it the same.
	//
	// F232/R246+251: but ONLY on the provider's own word (stop_reason). The
	// arithmetic signal must NOT be applied here: a response can legitimately finish
	// (end_turn) having used its entire budget, and `outTok >= maxOut` alone cannot
	// tell that apart from a cut-off one. Applying it to a non-empty body made the
	// compactor DISCARD a complete, valid summary, escalate twice (8192→16384→
	// 32768), and then report a truncation that never happened — and because
	// handleCompressError leaves such a block cold (never poisoned), the SAME block
	// is re-selected and re-pays all three calls every round without ever committing
	// a digest. That is the F192 shape, merely bounded to 3 calls per round.
	// Restricting the arithmetic signal to the empty-body branch removes it at the
	// root: an empty body that consumed the whole cap really was cut off mid-
	// thinking, while a non-empty one is a finished answer.
	if stopReasonTruncated(stopReason) {
		return "", &truncatedOutputError{
			maxOut: req.MaxTokens,
			reason: stopReason,
			outTok: usage.OutputTokens,
			body:   body,
		}
	}
	return body, nil
}

// compactMaxOutEnv raises the compactor's output budget (F228).
//
// WHY THIS KNOB EXISTS. Until F228 the §4 body call passed a hard-coded
// MaxTokens: 1500 into every compaction request. That number is not the
// provider's limit — it is OURS, and it travelled on the wire:
//
//	raw_request = {..., "max_output_tokens": 1500}
//
// Set against the measured shape of the work, 1500 is far too small. Production
// compactor output on the healthy profile (222, last 5 days, status='ok'):
//
//	p50 = 1500   p90 = 5529   p99 = 12876   max = 20743   (n = 2542)
//
// A p50 EXACTLY equal to the cap is the tell. The share sitting exactly at 1500 is
// 968/2692 = 36.0%, so roughly a THIRD of successful body generations were being
// cut off at 1500 — not "more than half" (F232/R246 corrected that figure: a p50 at
// the cap only means ≥50% of bodies are at-or-above it, and 72.5% of them fall in
// the at-cap band, which is a different claim from 50% being truncated). 36% is
// still an enormous defect. Blocks carry up to 32 member summaries plus their causal
// edges, so the body legitimately runs to several thousand tokens; a 1500 cap
// guarantees the long ones are truncated.
//
// HOW THE CAP INTERACTS WITH THE PROVIDER decides the failure mode, and the two
// profiles observed in production differ, which is why this defect looked like a
// provider defect:
//
//	profile 222 (deepseek-v4.1-flash, openai-responses):
//	    keeps emitting visible text past the cap in practice and reports
//	    incomplete_details={"reason":"max_output_tokens"} plus a real token
//	    count, so it produced digests even while being truncated.
//	profile 4 (MiniMax-M3.1-Flash, anthropic):
//	    honours the cap strictly and spends the budget on thinking first. At
//	    1500 it returns stop_reason=max_tokens with NO visible text, which
//	    compressWith could only report as "empty body from model" — an error
//	    that reads like a broken upstream and is NOT classified as permanent, so
//	    the block was simply retried forever without ever producing a digest.
//
// So the SAME hard-coded cap was survivable on one profile and fatal on the
// other. The 5 production "empty body from model" lines at 02:56:36/02:56:50/
// 03:08:41/03:08:52/03:08:55 are that mechanism, each with output_tokens == 1500
// exactly, all on the MiniMax profile.
//
// Raising the budget is the fix rather than a provider-specific workaround: the
// request was under-specified for every upstream. The default (8k) covers p99
// (12876 is the tail; 8k fits the large majority and the escalation below
// handles the rest) and stays well under every observed provider ceiling
// (32k measured on the same endpoints).
const compactMaxOutEnv = "ARTEX_COMPACT_MAX_OUT"

// defaultCompactMaxOut is the compactor's output budget. 1500 → 8192.
const defaultCompactMaxOut = 8192

// compactMaxOutCeil bounds the knob so a typo cannot turn one block into a
// 1M-token request. Providers top out at 32k on the endpoints measured here.
const compactMaxOutCeil = 32768

// compactMaxOut returns the compactor output budget: env override when it parses
// as a positive integer, otherwise the default.
//
// Semantics mirror the other compaction knobs: an unset or unparsable value keeps
// the fix (a typo must not silently restore the 1500 defect), the value is clamped
// to compactMaxOutCeil, and 0 is rejected because "no cap" would let one block
// request the model's entire context.
func compactMaxOut() int {
	raw := strings.TrimSpace(os.Getenv(compactMaxOutEnv))
	if raw == "" {
		return defaultCompactMaxOut
	}
	n, err := strconv.Atoi(raw)
	switch {
	case err != nil:
		log.Printf("[compaction] ignore invalid %s=%q (%v) — using default %d",
			compactMaxOutEnv, raw, err, defaultCompactMaxOut)
		return defaultCompactMaxOut
	case n <= 0:
		log.Printf("[compaction] ignore non-positive %s=%q — using default %d (0 would mean \"no cap\", which is not a useful setting here)",
			compactMaxOutEnv, raw, defaultCompactMaxOut)
		return defaultCompactMaxOut
	case n > compactMaxOutCeil:
		log.Printf("[compaction] clamp %s=%q to %d", compactMaxOutEnv, raw, compactMaxOutCeil)
		return compactMaxOutCeil
	default:
		return n
	}
}

// truncatedOutputError reports that a compaction body was cut off at OUR output
// cap. It is a distinct type so foldBlock can escalate the budget instead of
// treating it as a generic transient failure (retry forever at the same size) or
// as a permanent one (suppress the block for the poison TTL).
type truncatedOutputError struct {
	maxOut int    // the cap that was hit
	reason string // provider stop reason ("max_tokens" / "length" / …)
	outTok int    // output tokens actually produced
	// body is the truncated body, if any. It is READ (F232/R246 — before this it
	// was a dead field whose comment promised a log that did not exist): compress
	// compares consecutive rungs' body lengths to detect that a larger budget is
	// buying no more text, and logs both lengths so the operator can see the cap
	// is not the binding constraint. Never returned as a digest.
	body string
}

func (e *truncatedOutputError) Error() string {
	if e == nil {
		return "compaction: output truncated at the output cap"
	}
	return fmt.Sprintf("compaction: body truncated at the output cap (max_tokens=%d, stop_reason=%q, output_tokens=%d)",
		e.maxOut, e.reason, e.outTok)
}

// stopReasonTruncated reports whether the PROVIDER itself said the generation was
// cut off. It is the authoritative, zero-false-positive half of the truncation
// question, and the only half that may be applied to a NON-empty body (F232/R251).
//
// The two spellings are the whole vocabulary: openai.go mapOpenAIFinish maps
// "length" → "max_tokens", openai_responses.go emits "max_tokens", and
// anthropic.go passes "max_tokens" through verbatim — it needs no normalisation
// precisely because the value it already returns is the canonical spelling.
func stopReasonTruncated(stopReason string) bool {
	switch stopReason {
	case "max_tokens", "length":
		return true
	}
	return false
}

// truncatedAtCap is the WHOLE truncation predicate, kept as one function so the
// "is this truncated?" question has exactly one answer.
//
// It deliberately does NOT hard-code 1500 (or any cap). Two independent signals,
// either of which is sufficient:
//
//  1. The provider SAID so: stop_reason is max_tokens/length. See
//     stopReasonTruncated. This is the authoritative signal and costs nothing.
//  2. The arithmetic says so: the call used at least the whole cap in output
//     tokens. This catches providers that stop emitting at the cap WITHOUT
//     reporting it (some gateways drop incomplete_details), which is exactly the
//     shape that made the original defect invisible: the provider's response was
//     a clean-looking empty body, not an error.
//
// ⚠️ F232/R246+251 — signal 2 is only sound for an EMPTY body. "Used its entire
// budget and finished normally" and "was cut off at the budget" are the same
// arithmetic; only the provider's stop_reason separates them. Applied to a
// non-empty body it is a FALSE POSITIVE: a complete summary is discarded and
// re-bought at two larger budgets, and (because handleCompressError leaves the
// block cold rather than poisoned) the same block repeats that three-call waste
// every round without ever committing. compressWith therefore consults this
// predicate ONLY on the empty-body path and stopReasonTruncated on the rest.
//
// The `outTok >= maxOut` test is why the cap must be known: an empty body with
// FEW output tokens is a genuinely empty answer, not truncation, and must not
// trigger a budget escalation. See compressWith.
func truncatedAtCap(stopReason string, outTok, maxOut int) bool {
	if stopReasonTruncated(stopReason) {
		return true
	}
	return maxOut > 0 && outTok >= maxOut
}

// nextTruncatedMaxOut returns the budget to retry a truncated block with.
// ok=false means the ceiling is already reached, so the block must be given up
// for this round rather than retried at a size that just failed.
//
// The ladder is bounded on purpose (F192's lesson: an unbounded retry ladder is
// a retry storm). At most two retries per block per round, and never above
// compactMaxOutCeil: 8192 → 16384 → 32768.
func nextTruncatedMaxOut(cur int) (int, bool) {
	if cur <= 0 {
		return defaultCompactMaxOut, defaultCompactMaxOut <= compactMaxOutCeil
	}
	next := cur * 2
	if next <= cur || next > compactMaxOutCeil {
		return 0, false
	}
	return next, true
}

// compressionSystemPrompt is the §4 body prompt.
const compressionSystemPrompt = `你在压缩一组【彼此关联】的探索节点，产出一段综合结论(body)，供规划者快速掌握"这一片已经探明了什么"。

输入是一个连通子图：
- 节点：每条是一个意图或事实的 summary（一句话），带 id、类型(intent/fact)、state、confidence(若有)。
- 关系：节点之间的血缘边（A 派生自 B / A 产出 B），说明它们如何串联。
- 若节点间没有直接血缘边、但同属一个上游意图（会另给出该上游意图作为"共同父 #p"），则按"这个意图（#p）探到了什么"来综合它们——共同父只是上下文锚、不是要压缩的成员。

据此写一段 body：
1. 综合、不罗列：顺着关系把因果串起来（哪个事实催生哪个意图、哪条意图产出了哪个结论），讲成"这一片探索得出了什么"，不要把每条 summary 抄一遍。
2. 保留区分度：彼此不同的结论分别说清，别揉成一句笼统的话。
3. 保留证据强度：带 confidence 的结论标出 observed / inferred；inferred 的否定/存疑结论要点明它只是推断、可复核，别写成定论。
4. 带上 id：每条结论后标注来源节点 id（如"…（#12,#28）"），让规划者能按 id 还原原节点。
5. 正向陈述、只写输入里有的：不脑补、不引入输入中没有的判断。
6. 长度随内容自适应：结论少就短，多且互不相同就写够——但整体显著短于所有输入 summary 的总和。

只输出 body 正文本身。`
