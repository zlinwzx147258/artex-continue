// Package llmpool implements LLM failover ("轮询"): a Provider decorator that
// walks an ordered chain of LLM profiles and moves to the next one when the
// current one can't serve the request — out of credit, revoked key, rate-limited
// past the SDK's own retries, or down.
//
// The chain is built by the server from llm_profiles (active profile first, then
// by priority), so the whole process shares ONE chain and ONE circuit-breaker
// registry: when a task discovers a profile is out of credit, every other task
// skips it immediately.
package llmpool

import (
	"sync"
	"time"
)

// backoff is the cooling-off ladder, indexed by trip count: the 1st trip cools
// for a minute, the 2nd for five, everything after that for half an hour. A
// profile that is merely rate-limited recovers quickly; one that keeps failing
// stops being probed every round.
var backoff = []time.Duration{time.Minute, 5 * time.Minute, 30 * time.Minute}

// State is one profile's circuit-breaker state.
type State struct {
	Fails     int       // consecutive failures; reset by a success
	Trips     int       // total trips, indexes the backoff ladder
	OpenUntil time.Time // zero / past = closed (usable)
	LastError string
	LastAt    time.Time

	// F260 ── the clocks the stable window needs (see Registry.stable).
	// LastTrippedAt is when the breaker last opened; RecoveredAt is stamped ONCE
	// on the first Pass that closes/recovers a trip (measuring trip-free uptime
	// without shifting on every healthy call); LastSuccess is the last call that
	// actually completed. None is persisted: the DB row has no such columns, and
	// a restored row anchors LastTrippedAt from LastAt, which IS persisted.
	LastTrippedAt time.Time
	RecoveredAt   time.Time
	LastSuccess   time.Time

	// Pacing counts rate-limited failures that the pacing gate deliberately did
	// NOT trip on (F260). It is the counterfactual an operator needs: "N throttles
	// suppressed, M real failures tripped". In memory only — it is a diagnostic,
	// not breaker state.
	Pacing int
}

// tripClock is when the breaker last opened, tolerating state restored from the DB
// (which knows only LastAt). Without the fallback a restored profile would look
// "infinitely stale" and lose its ladder rung on the first failure after a restart.
func (s *State) tripClock() time.Time {
	if !s.LastTrippedAt.IsZero() {
		return s.LastTrippedAt
	}
	return s.LastAt
}

// Open reports whether the breaker is currently open (profile should be skipped).
func (s State) Open() bool { return time.Now().Before(s.OpenUntil) }

// softTripAfter is the DEFAULT number of consecutive TRANSIENT failures (429 /
// 5xx / network) that trip the breaker. Deterministic failures (no credit, bad
// key) trip on the first regardless. Overridable via Registry.SetPolicy.
const softTripAfter = 3

// Registry holds the circuit-breaker state of every profile, keyed by profile id.
// It is process-wide and outlives any single Pool instance, so rebuilding the pool
// (saving an unrelated profile, toggling a setting) never clears what we've learned
// about which backends are broken.
type Registry struct {
	mu sync.Mutex
	m  map[int64]*State

	// persist / forget mirror state to the DB so a cooling-off window survives a
	// restart. Both may be nil (no DB); both are called off the hot path.
	persist func(id int64, st State)
	forget  func(id int64)

	// softTrip / cooldown are the operator-set overrides (0 = use the built-in
	// default / ladder). They live here rather than being read per failure because
	// Trip runs on the failure path of every request.
	softTrip int
	cooldown time.Duration
	// stable is the F260 stable window (0 = off, the pre-F260 behaviour). While it
	// is off, Pass deletes the state row exactly as before, so the ladder can never
	// escalate past its first rung — the R327 defect. While it is on, a success
	// keeps the rung until the profile has been trip-free for `stable`.
	stable time.Duration
	// pacing is the F260 counterfactual: rate-limited failures that were
	// deliberately NOT tripped on (see Pace). Process-lifetime, memory only, and
	// deliberately outside State so it cannot perturb breaker semantics.
	pacing map[int64]int

	// healthFn reports extra persisted-state facts (e.g. how many breaker-state
	// writes were lost) for this registry. It is a package-local hook rather than a
	// Server field because a Server is built by many unrelated paths and tests: the
	// registry is the one object every one of them already carries. Nil = nothing to
	// report, which is the case when there is no database at all.
	healthFn func() map[string]any
}

// SetHealth installs the extra-facts hook returned by Health. Safe to call at any
// time; intended once, right after NewRegistry.
func (r *Registry) SetHealth(fn func() map[string]any) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.healthFn = fn
}

// Health returns the extra persisted-state facts as a copy (never the live map),
// or nil when no hook is installed.
func (r *Registry) Health() map[string]any {
	r.mu.Lock()
	fn := r.healthFn
	r.mu.Unlock()
	if fn == nil {
		return nil
	}
	src := fn()
	out := make(map[string]any, len(src))
	for k, v := range src {
		out[k] = v
	}
	return out
}

// SetPolicy overrides the breaker's two knobs. softTrip: how many consecutive
// transient failures trip it (0 = default softTripAfter; negative = transient
// failures never trip it, leaving only the deterministic ones). cooldown: a fixed
// cooling-off window (0 = the 1min/5min/30min ladder). Safe to call at any time.
func (r *Registry) SetPolicy(softTrip int, cooldown time.Duration) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.softTrip, r.cooldown = softTrip, cooldown
}

// SetStableWindow installs the F260 stable window: how long a profile must stay
// trip-free before a success is allowed to forget its ladder rung.
//
// 0 = OFF, which is the pre-F260 behaviour byte for byte: Pass deletes the state
// and Trips goes back to zero, so every future trip starts the ladder at its first
// rung again. That is the R327 defect (production: 61/61 trips cooled 1m0s, never
// once 5m or 30m) and it is also the rollback switch — an operator who wants the
// old bytes back sets this to zero rather than editing code.
func (r *Registry) SetStableWindow(d time.Duration) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.stable = max(d, 0)
}

// StableWindow returns the window in force (0 = off).
func (r *Registry) StableWindow() time.Duration {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.stable
}

// stableForget reports whether this success may drop the whole state row.
// Callers hold r.mu.
//
// The rule, and why it is not "keep Trips forever": an unbounded Trips would make
// a profile that had ONE bad afternoon take a 30m cooldown months later, which is
// the mirror-image defect (permanent accumulation). A rung is earned by a failure
// and spent by evidence of health, so the window is measured from the recovery
// anchor (RecoveredAt, stamped ONCE on the first Pass after a trip) or the last
// trip clock, whichever is later:
//
//	first Pass closing/recovering a trip → keep the rung, stamp RecoveredAt = now
//	subsequent healthy Pass < stable     → keep RecoveredAt fixed, no PG write
//	healthy Pass once >= stable elapsed  → forget the row (ladder resets)
//
// Thus cooling down alone never washes away a rung, flapping trips reset
// RecoveredAt on each new trip, and a continuously active healthy profile decays
// its rung cleanly once `stable` of trip-free uptime has elapsed.
func (r *Registry) stableForget(st *State, now time.Time, firstRecovery bool) bool {
	if r.stable <= 0 || st.Trips == 0 {
		return true // F260 off or no ladder rung to retain → drop immediately
	}
	if firstRecovery {
		return false // first Pass after a trip starts the stable window now
	}
	ref := st.RecoveredAt
	if t := st.tripClock(); t.After(ref) {
		ref = t
	}
	return now.Sub(ref) >= r.stable
}

// tripAfter is the effective consecutive-transient-failure threshold. Callers
// hold r.mu. A negative override yields 0, which Trip reads as "never soft-trip".
func (r *Registry) tripAfter() int {
	if r.softTrip == 0 {
		return softTripAfter
	}
	return max(r.softTrip, 0)
}

// coolFor is the cooling-off window for the trips-th trip (1-based): the fixed
// override when set, else the ladder (last rung repeats). Callers hold r.mu.
func (r *Registry) coolFor(trips int) time.Duration {
	if r.cooldown > 0 {
		return r.cooldown
	}
	if trips-1 < len(backoff) {
		return backoff[trips-1]
	}
	return backoff[len(backoff)-1]
}

// NewRegistry builds an empty registry. persist/forget may be nil.
func NewRegistry(persist func(id int64, st State), forget func(id int64)) *Registry {
	return &Registry{m: map[int64]*State{}, persist: persist, forget: forget}
}

// Restore seeds state loaded from the DB at startup (bypasses persistence).
func (r *Registry) Restore(id int64, st State) {
	r.mu.Lock()
	defer r.mu.Unlock()
	cp := st
	// Anchor LastTrippedAt from LastAt on restored rows that carry a ladder rung
	// so later Pace() or non-tripping LastAt updates cannot shift tripClock().
	if cp.Trips > 0 && cp.LastTrippedAt.IsZero() && !cp.LastAt.IsZero() {
		cp.LastTrippedAt = cp.LastAt
	}
	r.m[id] = &cp
}

// Get returns a copy of one profile's state.
func (r *Registry) Get(id int64) State {
	r.mu.Lock()
	defer r.mu.Unlock()
	if st := r.m[id]; st != nil {
		return *st
	}
	return State{}
}

// IsOpen reports whether a profile is in its cooling-off window.
func (r *Registry) IsOpen(id int64) bool { return r.Get(id).Open() }

// Pass records a successful call: clears the failure streak so a profile that
// recovers is not eventually skipped.
//
// F260 · Pass no longer deletes the row unconditionally. Deleting it also zeroed
// Trips, the ladder index, which made the 1m/5m/30m ladder unreachable: R327
// measured 61/61 production trips cooling exactly 1m0s, so a provider that is
// merely being throttled oscillated every 1–3 minutes forever instead of backing
// off 1m → 5m → 30m. Now the rung survives until the profile has been trip-free
// for the stable window (SetStableWindow); once it has, the row is dropped and the
// next trip starts the ladder over. With the window set to 0 — the default until
// an operator opts in — this is the old `delete` byte for byte.
func (r *Registry) Pass(id int64) {
	now := time.Now()
	r.mu.Lock()
	st := r.m[id]
	if st == nil {
		r.mu.Unlock()
		return
	}
	if st.Fails == 0 && st.Trips == 0 && st.OpenUntil.IsZero() {
		r.mu.Unlock()
		return // already clean — nothing to write
	}
	hadFails := st.Fails > 0
	wasOpenOrHalfOpen := !st.OpenUntil.IsZero()
	st.Fails = 0
	// F402 (AX-03): clear OpenUntil even when the F260 stable window retains the
	// row for st.Trips, so a successful probe immediately closes the breaker in
	// memory and in PG — and distinguishes closed-with-history (OpenUntil.IsZero)
	// from an expired half-open breaker (!OpenUntil.IsZero) in TripProbe (AX-01).
	st.OpenUntil = time.Time{}

	tripAt := st.tripClock()
	firstRecovery := wasOpenOrHalfOpen || st.RecoveredAt.IsZero() || st.RecoveredAt.Before(tripAt)
	// Decide the window BEFORE recording this success. Ordering matters and is
	// load-bearing: on the first recovery Pass after a trip, stamp RecoveredAt
	// once and keep the rung; on subsequent healthy Passes keep RecoveredAt fixed
	// so active traffic decays once `stable` elapses and avoids per-call PG writes.
	forget := r.stableForget(st, now, firstRecovery)
	st.LastSuccess = now
	if !forget {
		if firstRecovery {
			st.RecoveredAt = now
		}
		if !hadFails && !wasOpenOrHalfOpen && !firstRecovery {
			// Steady-state healthy Pass inside the stable window: no persisted
			// breaker state changed, so skip the hot-path PG UPSERT (AX-02).
			r.mu.Unlock()
			return
		}
		// Keep the rung, and mirror the state transition (cleared Fails/OpenUntil
		// or first recovery stamp) to the DB.
		st.LastAt = now
		snap := *st
		persist := r.persist
		r.mu.Unlock()
		if persist != nil {
			persist(id, snap)
		}
		return
	}
	delete(r.m, id)
	forgetFn := r.forget
	r.mu.Unlock()
	if forgetFn != nil {
		forgetFn(id)
	}
}

// Pace records a RATE-LIMITED failure that deliberately did NOT trip the breaker
// (F260) and returns the profile's running total, so the caller can sample its
// logging instead of emitting one line per throttle.
//
// It is the pacing gate's bookkeeping: the failure is remembered for
// observability and for the stable window's evidence, but Fails/Trips/OpenUntil are
// untouched, so the profile stays usable and the next call re-dials it after a
// short backoff instead of being rerouted to a different provider.
//
// Why this is not Trip(false): soft counting is still counting. Three throttles in
// a row under the old rule opened the breaker for a full minute, and R327 proved
// the provider was serving requests again within 1–46s (median 7s) of every one of
// those 33 trips — a cooling window that outlives the condition it reacts to. A
// throttle is a pacing fact about the caller's own rate, not a fault of the
// provider, so it must not move the breaker at all.
func (r *Registry) Pace(id int64, errMsg string) int {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.pacing == nil {
		r.pacing = map[int64]int{}
	}
	r.pacing[id]++
	if st := r.m[id]; st != nil {
		st.Pacing++
		st.LastError = errMsg
		st.LastAt = time.Now()
	}
	return r.pacing[id]
}

// Paced returns how many rate-limited failures were suppressed for this profile.
func (r *Registry) Paced(id int64) int {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.pacing[id]
}

// PacedSnapshot returns a copy of the suppressed-throttle counts (status API).
func (r *Registry) PacedSnapshot() map[int64]int {
	r.mu.Lock()
	defer r.mu.Unlock()
	out := make(map[int64]int, len(r.pacing))
	for id, n := range r.pacing {
		out[id] = n
	}
	return out
}

// Trip records a failed call. hard=true marks a deterministic failure (no credit,
// invalid key, missing model) which opens the breaker immediately; hard=false is a
// transient one (429 / 5xx / network) that needs softTripAfter in a row. Returns
// true when this call is what opened the breaker, so the caller can log it once.
func (r *Registry) Trip(id int64, errMsg string, hard bool) (tripped bool) {
	r.mu.Lock()
	st := r.m[id]
	if st == nil {
		st = &State{}
		r.m[id] = st
	}
	st.Fails++
	st.LastError = errMsg
	st.LastAt = time.Now()
	softTrip := r.tripAfter()
	if hard || (softTrip > 0 && st.Fails >= softTrip) {
		if st.Open() {
			// Already inside a cooling-off window. Concurrent in-flight requests of
			// the same profile can all fail together, and escalating on each one
			// burned the whole backoff ladder (1m → 5m → 30m) within seconds, so the
			// profile then got one probe per 30m for the rest of the process life —
			// and every caller saw tripped=true and logged "已熔断" again. Only a
			// genuine closed→open transition advances the ladder.
			st.Fails = 0 // still start fresh for the half-open probe
		} else {
			st.Trips++
			st.OpenUntil = time.Now().Add(r.coolFor(st.Trips))
			st.LastTrippedAt = st.LastAt // F260: the stable window's other reference point
			st.RecoveredAt = time.Time{} // F402: new trip clears prior recovery anchor
			st.Fails = 0                 // counted into this trip; start fresh for the half-open probe
			tripped = true
		}
	}
	snap := *st
	persist := r.persist
	r.mu.Unlock()
	if persist != nil {
		persist(id, snap)
	}
	return tripped
}

// TripProbe records a failure of a HALF-OPEN probe (F251/R310).
//
// The classic circuit-breaker contract is that once the cooling-off window
// expires and the single probe it allows fails, the breaker re-opens AT ONCE —
// otherwise every TTL would pay the full soft-trip threshold in extra dials
// (3 × 20s against a dead upstream), which is the very cost this breaker exists
// to avoid.
//
// Trip's own counting cannot express that: it starts a fresh `Fails` streak after
// a trip (so the half-open probe it allows is not pre-poisoned), which means the
// first failed probe counts as failure 1 of 3 again. This method adds the missing
// half-open rule WITHOUT changing Trip: a profile with no trip history is counted
// exactly as Trip would count it (so one ordinary failure still cannot trip), and
// a profile whose window just expired re-opens on that single failure and climbs
// the same cooldown ladder.
//
// A concurrent in-flight failure during an already-open window still does not
// escalate the ladder — the same guard Trip applies, for the same reason.
func (r *Registry) TripProbe(id int64, errMsg string) (tripped bool) {
	r.mu.Lock()
	st := r.m[id]
	if st == nil {
		st = &State{}
		r.m[id] = st
	}
	st.LastError = errMsg
	st.LastAt = time.Now()
	switch {
	case st.Open():
		// Already inside the cooling-off window: a parallel caller failed too.
		// Do not escalate the ladder (Trip documents the same rule).
		st.Fails = 0
	case st.Trips > 0 && !st.OpenUntil.IsZero():
		// Half-open probe failed (cooling window expired and Pass has not closed
		// the breaker yet) → re-open immediately, next rung of the ladder.
		st.Trips++
		st.OpenUntil = time.Now().Add(r.coolFor(st.Trips))
		st.LastTrippedAt = st.LastAt // F260
		st.RecoveredAt = time.Time{} // F402: new trip clears prior recovery anchor
		st.Fails = 0
		tripped = true
	default:
		// No history, or a closed profile whose ladder rung is retained across
		// the F260 stable window (Pass zeroed OpenUntil): ordinary soft counting
		// so one isolated transient failure does not re-trip immediately (AX-01).
		st.Fails++
		if softTrip := r.tripAfter(); softTrip > 0 && st.Fails >= softTrip {
			st.Trips++
			st.OpenUntil = time.Now().Add(r.coolFor(st.Trips))
			st.LastTrippedAt = st.LastAt // F260
			st.RecoveredAt = time.Time{} // F402: new trip clears prior recovery anchor
			st.Fails = 0
			tripped = true
		}
	}
	snap := *st
	persist := r.persist
	r.mu.Unlock()
	if persist != nil {
		persist(id, snap)
	}
	return tripped
}

// Reset clears one profile's state — the UI's "立即恢复" action. F260 also drops
// the suppressed-throttle count: "recover now" means forget the profile's history,
// and leaving a stale pacing counter would misreport it as still throttled.
func (r *Registry) Reset(id int64) {
	r.mu.Lock()
	delete(r.m, id)
	delete(r.pacing, id)
	forget := r.forget
	r.mu.Unlock()
	if forget != nil {
		forget(id)
	}
}

// Snapshot returns a copy of all tracked state, for the status API.
func (r *Registry) Snapshot() map[int64]State {
	r.mu.Lock()
	defer r.mu.Unlock()
	out := make(map[int64]State, len(r.m))
	for id, st := range r.m {
		out[id] = *st
	}
	return out
}
