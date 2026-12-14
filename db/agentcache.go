// F123 — agent read cache.
//
// This is not a latency cache: an indexed lookup on an 8-row table is already
// fast. It exists to stop the *scan count*. R66 measured 1.52e7 sequential
// scans / 1.18e8 rows read on `agents` against a history of 6 UPDATEs and 0
// INSERTs, i.e. a hot read path over a table that never changes. See
// GetAgentByKey for the full motivation.
//
// Three properties are load-bearing, and all of them are about the failure mode
// F120 flagged: a read returning a stale answer.
//
//  1. Invalidation is a full flush, not a per-key delete. The table holds 8
//     builtin rows; refilling costs one small query. Per-key invalidation would
//     need to know which keys a write touched, and writes here are keyed by id
//     as often as by key (SetAgentLLMProfile, SavePrompt), so callers would
//     usually have to flush everything anyway. A full flush also degrades
//     gracefully if an invalidation call is ever missed: the next write of any
//     kind drops the whole cache.
//
//  2. A reader records the invalidation generation BEFORE it queries the table
//     and publishes only if the generation is unchanged afterwards. Without
//     this, a write committing between another goroutine's SELECT and its
//     publish would leave a stale entry cached until the TTL expired — exactly
//     the "silently read stale" bug we must not ship. With it a stale publish is
//     impossible; the racing reader simply re-queries next time.
//
//  3. A refresh never displaces a usable entry. In-flight loads are tracked in a
//     separate set, so readers keep hitting the old-but-valid value while one
//     goroutine updates it in the background. (Marking the entry itself as
//     "loading" would turn every concurrent reader into a miss and reintroduce
//     the scan storm.)
//
// The TTL is a backstop, not the mechanism. Every write path invalidates; the
// TTL bounds damage from a writer that cannot be enumerated from the SQL text.
// 8 rows refill in microseconds, so a short TTL is nearly free.
package db

import (
	"database/sql"
	"sync"
	"sync/atomic"
	"time"

	"github.com/Autumn-27/artex/panicsafe"
)

const (
	// agentCacheTTL bounds how long a *missed* invalidation can persist. Kept
	// short on purpose: invalidations do the real work, this is insurance.
	agentCacheTTL = 5 * time.Second
	// agentCacheRefreshAfter is when a hit starts an async refresh, so a key read
	// continuously stays cached without ever putting a scan back on the hot path.
	agentCacheRefreshAfter = agentCacheTTL / 2
)

// agentCacheEntry is one cached answer. a == nil records "the table has no such
// key" (negative caching): without it, repeated reads of an absent key — the
// state the finding-retester starts in — stay permanent misses that keep
// scanning.
type agentCacheEntry struct {
	a        *Agent
	loadedAt time.Time
}

// agentCacheState holds the cache. It is a separate object rather than fields on
// DB so DB stays composite-literal friendly: existing tests build values like
// `&DB{conn}` and `&DB{}`, and embedding a mutex in DB would make `go vet`
// reject those.
type agentCacheState struct {
	mu sync.Mutex
	// m holds published entries only; a key being loaded simply is not here yet.
	m map[string]*agentCacheEntry
	// inflight coalesces concurrent loads/refreshes of the same key.
	inflight map[string]struct{}
	gen      uint64 // bumped by every invalidation
	hits,
	misses atomic.Int64
}

func newAgentCacheState() *agentCacheState {
	return &agentCacheState{m: map[string]*agentCacheEntry{}, inflight: map[string]struct{}{}}
}

func (c *agentCacheState) invalidate() {
	if c == nil {
		return
	}
	c.mu.Lock()
	// New maps are the flush: this clears positive AND negative entries, since a
	// write is exactly what can turn "no such key" into a real row. Bumping gen
	// is what stops an in-flight reader from re-publishing a pre-write value.
	c.m = map[string]*agentCacheEntry{}
	c.gen++
	c.mu.Unlock()
}

// agentCache is a snapshot of the store plus the generation to re-check after a
// query.
type agentCache struct {
	state *agentCacheState
	gen   uint64
}

// snapshotAgentCache returns the cache plus the current generation. Call it
// BEFORE the query: see publish.
func (d *DB) snapshotAgentCache() agentCache {
	if d == nil || d.agentCache == nil {
		return agentCache{}
	}
	d.agentCache.mu.Lock()
	defer d.agentCache.mu.Unlock()
	return agentCache{state: d.agentCache, gen: d.agentCache.gen}
}

func (c agentCache) entry(key string) (*agentCacheEntry, bool) {
	if c.state == nil {
		return nil, false
	}
	c.state.mu.Lock()
	defer c.state.mu.Unlock()
	e, ok := c.state.m[key]
	if !ok || c.state.gen != c.gen {
		return nil, false
	}
	return e, true
}

// markedStale reports whether a hit on key should trigger a background refresh.
func (c agentCache) markedStale(key string) bool {
	e, ok := c.entry(key)
	return ok && time.Since(e.loadedAt) >= agentCacheRefreshAfter
}

// claimLoad marks key in-flight for this goroutine. false means another
// goroutine already owns the load, so this one should not duplicate the query.
func (c agentCache) claimLoad(key string) bool {
	if c.state == nil {
		return false
	}
	c.state.mu.Lock()
	defer c.state.mu.Unlock()
	if c.state.gen != c.gen {
		return false // a write landed; let the caller just do the query
	}
	if _, busy := c.state.inflight[key]; busy {
		return false
	}
	c.state.inflight[key] = struct{}{}
	return true
}

// releaseLoad clears the in-flight marker.
func (c agentCache) releaseLoad(key string) {
	if c.state == nil {
		return
	}
	c.state.mu.Lock()
	delete(c.state.inflight, key)
	c.state.mu.Unlock()
}

// publish stores the row this reader loaded. It refuses to publish when an
// invalidation happened after the snapshot, because the value read from the
// table is then older than the write that caused the flush.
func (c agentCache) publish(key string, a *Agent, loadedAt time.Time) {
	if c.state == nil {
		return
	}
	c.state.mu.Lock()
	if c.state.gen == c.gen {
		c.state.m[key] = &agentCacheEntry{a: a, loadedAt: loadedAt}
	}
	c.state.mu.Unlock()
}

// cloneAgent hands out a private copy. Callers treat the returned value as their
// own (the agent package copies fields off it, the HTTP layer serialises it), so
// sharing one instance across concurrent readers would turn any future write on
// that value into a data race.
func cloneAgent(a *Agent) *Agent {
	if a == nil {
		return nil
	}
	cp := *a
	if a.LLMProfileID != nil {
		id := *a.LLMProfileID
		cp.LLMProfileID = &id
	}
	return &cp
}

// agentCacheLookup returns a private copy of the cached row for key. ok=false
// means the caller must query. A cached negative returns (nil, true) so the
// caller answers "no such agent" without touching the table.
func (d *DB) agentCacheLookup(key string) (*Agent, bool) {
	c := d.snapshotAgentCache()
	if c.state == nil {
		return nil, false
	}
	e, ok := c.entry(key)
	if !ok || time.Since(e.loadedAt) >= agentCacheTTL {
		c.state.misses.Add(1)
		return nil, false
	}
	c.state.hits.Add(1)
	return cloneAgent(e.a), true
}

// cacheAgentRow stores one freshly-read row (or a negative) under the snapshot
// generation, so a racing invalidation wins.
func (c agentCache) cacheAgentRow(key string, a *Agent) {
	c.publish(key, a, time.Now())
}

// touchAgentCache refreshes a key that was just served from cache, so a key read
// continuously never falls out of the cache — and, more importantly, so the
// table stays cold instead of taking one scan per TTL window. Asynchronous:
// the caller already has its answer.
func (d *DB) touchAgentCache(key string) {
	c := d.snapshotAgentCache()
	if c.state == nil || !c.markedStale(key) {
		return
	}
	if !c.claimLoad(key) {
		return // someone else is already refreshing it
	}
	go func() {
		defer c.releaseLoad(key)
		// R218: registered AFTER releaseLoad so it runs BEFORE it (defers are LIFO).
		// Order is load-bearing here: releaseLoad is what clears the in-flight claim,
		// and claimLoad refuses a key that is still claimed — so a panic that skipped
		// it would exempt that key from background refresh for the rest of the process
		// lifetime (permanently stale row, no error to observe). The body also indexes
		// a caller-independent cache map and dereferences the row it just queried.
		// Recover-then-exit: a half-published row is not something to carry on from;
		// the next reader just re-queries.
		defer panicsafe.Recover("agentcache")
		// Re-check under the claim: another goroutine may have refreshed it while
		// this one was being scheduled.
		if !c.markedStale(key) {
			return
		}
		a, err := d.queryAgentRow(key)
		if err != nil {
			return // best-effort: the next read just re-queries
		}
		c.cacheAgentRow(key, a)
	}()
}

// InvalidateAgentCache drops every cached agent row. It is exported because the
// write surface is not confined to this package: server/finding_retests.go's
// seedFindingRetester inserts into `agents` with its own SQL, invisible to every
// helper here. Callers that write agents rows with raw SQL outside package db
// MUST call this, or their change stays invisible for up to agentCacheTTL.
func (d *DB) InvalidateAgentCache() {
	if d == nil || d.agentCache == nil {
		return
	}
	d.agentCache.invalidate()
}

// AgentCacheStats reports the number of cached keys and the hit/miss counters.
// Diagnostics for tests: R66's finding was invisible from inside the process, so
// there has to be a way to state "one table read served N calls".
func (d *DB) AgentCacheStats() (entries int, hits, misses int64) {
	if d == nil || d.agentCache == nil {
		return 0, 0, 0
	}
	c := d.agentCache
	c.mu.Lock()
	entries = len(c.m)
	c.mu.Unlock()
	return entries, c.hits.Load(), c.misses.Load()
}

// queryAgentRow is the single uncached read used by GetAgentByKey.
func (d *DB) queryAgentRow(key string) (*Agent, error) {
	a, err := scanAgent(d.QueryRow(`SELECT `+agentCols+` FROM agents WHERE key=$1`, key))
	if err == sql.ErrNoRows {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return a, nil
}
