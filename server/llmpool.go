package server

import (
	"log"
	"sync"
	"sync/atomic"
	"time"

	"github.com/Autumn-27/artex/agent"
	"github.com/Autumn-27/artex/db"
	"github.com/Autumn-27/artex/llmpool"
	"github.com/Autumn-27/artex/panicsafe"
	"github.com/Autumn-27/norma/llm"
)

// LLM 轮询(故障转移)的服务端接线。设计见 docs/LLM轮询设计.md：
//   - 全局激活配置这条路径(agent 未绑定、任务未 pin)才轮询;
//   - 绑定/pin 的路径默认独占该配置,失败即失败(可由 llm_pool_bind_fallback 打开兜底);
//   - 链序 = 激活配置 → 其余按 priority DESC,排除 pool_exclude 的;
//   - 熔断状态进程级共享(s.llmHealth),重建 pool 不清空。

// newLLMHealthRegistry builds the process-wide circuit-breaker registry, mirroring
// state into PG so a cooling-off window survives a restart. Writes are async and
// retried on failure — the in-memory copy is authoritative, and writes that are
// still lost are counted and logged rather than dropped silently.
//
// The registry's Health() closes over the same queue it writes through, so the
// "how many writes did we lose" answer travels with the registry instead of
// needing a spare field on Server — which would have to be plumbed through for
// every construction path (including the many tests that build one directly).
//
// Every write for the process funnels through one goroutine: per-change goroutines
// could reach PG out of order, so a Clear (profile recovered / "立即恢复") racing the
// Trip that preceded it could land first and resurrect a closed breaker in the DB.
// The queue keeps the DB copy on the same order the registry applied the changes.
func newLLMHealthRegistry(pg *db.DB) *llmpool.Registry {
	if pg == nil {
		return llmpool.NewRegistry(nil, nil)
	}
	// One background writer drains a FIFO queue. The producer only appends under
	// the mutex and nudges a 1-buffered channel, so it never blocks on PG and the
	// applied order is exactly the order persist/forget were called — which is the
	// whole point: unordered per-change goroutines could land ClearLLMHealth before
	// the SaveLLMHealth it undoes, leaving the DB asserting an open breaker.
	writes := newHealthWriteQueue()
	persist := func(id int64, st llmpool.State) {
		h := db.LLMHealth{ProfileID: id, Fails: st.Fails, Trips: st.Trips, LastError: st.LastError, LastAt: st.LastAt}
		if !st.OpenUntil.IsZero() {
			t := st.OpenUntil
			h.OpenUntil = &t
		}
		// The write gets 3 attempts before it is reported as lost. The failure this
		// protects against is not flaky-connectivity noise: a batch of failures all
		// carry the same provider error text, so when one insert is rejected they
		// ALL are, and the persisted breaker state silently freezes at whatever the
		// last successful write said. The in-memory registry stays correct; only the
		// copy that survives a restart goes stale. Retrying absorbs a transient PG
		// blip (the 4 crashes this host already had); the counter and the log make
		// the remaining case visible instead of one quiet line per event.
		//
		// Only the write is retried — never the mapping in persist — so the queue
		// still applies every persist/forget in submission order.
		writes.enqueue(func() {
			if err := saveLLMHealthWithRetry(pg, h); err != nil {
				// F275: 重试 3 次仍失败时不再直接认丢。当失败原因是「PG 此刻不可用」
				// （R339 的 52 分钟停机就是这一类），把这次写入转存到本地 spool，
				// PG 恢复后自动重放。SaveLLMHealth 是带 last_at 守卫的 upsert，
				// 重放任意次结果相同，无需额外幂等键。
				if db.IsUnavailable(err) && pg.DeferSpool(db.SpoolTypeLLMHealth, h) {
					log.Printf("[llmpool] 熔断状态落库失败（已重试 %d 次），已转存本地 spool 待 PG 恢复后重放（配置 #%d）: %v",
						healthWriteAttempts-1, id, err)
					return
				}
				lost := writes.markLost()
				log.Printf("[llmpool] 熔断状态落库失败（已重试 %d 次，累计丢失 %d 次写入，配置 #%d 的冷却窗口重启后会丢失）: %v",
					healthWriteAttempts-1, lost, id, err)
			}
		})
	}
	forget := func(id int64) {
		writes.enqueue(func() {
			if err := pg.ClearLLMHealth(id); err != nil {
				if db.IsUnavailable(err) && pg.DeferSpool(db.SpoolTypeLLMHealthClear, id) {
					log.Printf("[llmpool] 熔断状态清除失败，已转存本地 spool 待 PG 恢复后重放（配置 #%d）: %v", id, err)
					return
				}
				lost := writes.markLost()
				log.Printf("[llmpool] 熔断状态清除失败（累计丢失 %d 次写入，配置 #%d 可能重启后仍显示为已熔断）: %v", lost, id, err)
			}
		})
	}
	reg := llmpool.NewRegistry(persist, forget)
	// Recorded below and read back through Health(), so the *read* side of this
	// table is as visible as the write side. Captured by the closure rather than
	// returned, which is why the hook can be installed before the load runs.
	//
	// The old `if rows, err := ...; err == nil` dropped the error on the floor: a
	// failed load is indistinguishable from "no profile was ever tripped", and both
	// leave the process believing every breaker is closed. A profile that was
	// cooling off when we stopped now gets hammered the moment we start, and the
	// only trace is a missing log line. Same failure class as the dropped writes
	// above (R58 §1.4) — recorded, not just logged.
	var restoreFailed bool
	// Expose the lost-write count on the registry itself: the LLM page's status
	// endpoint can then report "breaker state failed to persist N times" instead of
	// leaving it only in server_logs, where R58 had to grep 74k rows to find 93.
	reg.SetHealth(func() map[string]any {
		return map[string]any{
			"persist_enabled": true,
			"lost_writes":     writes.LostWrites(),
			"restore_failed":  restoreFailed,
		}
	})
	// Restore only windows that haven't expired (LoadLLMHealth filters), so a
	// profile that finished cooling while we were down comes back healthy.
	if rows, err := pg.LoadLLMHealth(); err != nil {
		restoreFailed = true
		log.Printf("[llmpool] 启动时恢复熔断状态失败（内存中的熔断状态视为全部关闭，重启前正在冷却的配置会被立即重试）: %v", err)
	} else {
		for _, h := range rows {
			st := llmpool.State{Fails: h.Fails, Trips: h.Trips, LastError: h.LastError, LastAt: h.LastAt}
			if h.OpenUntil != nil {
				st.OpenUntil = *h.OpenUntil
			}
			reg.Restore(h.ProfileID, st)
			// F198: LoadLLMHealth also returns profiles whose window already expired
			// (trips>0, open_until=nil) so the backoff ladder survives the restart. For
			// those, st.OpenUntil is the zero Time and this line printed
			// "冷却至 0001-01-01T00:00:00Z" — which R156 read as a corrupt timestamp and
			// suspected was letting the first round skip the breaker. It is not: zero
			// means Open()==false, i.e. a closed breaker, which is exactly right. The
			// label was the bug, so say which of the two cases this row is.
			if st.OpenUntil.IsZero() {
				log.Printf("[llmpool] 恢复熔断状态: 配置 #%d 冷却窗口已到期(未熔断，保留退避档位 trips=%d)", h.ProfileID, st.Trips)
				continue
			}
			log.Printf("[llmpool] 恢复熔断状态: 配置 #%d 冷却至 %s", h.ProfileID, st.OpenUntil.Format(time.RFC3339))
		}
	}
	return reg
}

// healthWriteAttempts is how many times one breaker-state write is tried before it
// is counted as lost. 1 would be the old behaviour (a single attempt, logged and
// discarded); the point of a retry here is that the realistic failure — a batch of
// failures all carrying the same provider error text — is deterministic, so a
// second attempt through a fresh connection can genuinely succeed.
const healthWriteAttempts = 3

// healthWriteRetry runs one breaker-state write with the shared retry budget.
// Split out from saveLLMHealthWithRetry so the retry semantics can be tested
// without a real *db.DB — a test must be able to reproduce "the first attempt was
// rejected, the next one worked" exactly, since that is the whole difference from
// the single-attempt code that lost 93 writes.
func healthWriteRetry(write func() error) error {
	var err error
	for attempt := 0; attempt < healthWriteAttempts; attempt++ {
		if err = write(); err == nil {
			return nil
		}
		if attempt+1 < healthWriteAttempts {
			// Runs on the queue's single writer goroutine, so it delays only
			// breaker-state persistence — never a request (producers never block).
			time.Sleep(time.Duration(attempt+1) * 50 * time.Millisecond)
		}
	}
	return err
}

// saveLLMHealthWithRetry retries the upsert. db.SaveLLMHealth is a single upsert
// with an idempotent ON CONFLICT, so replaying it cannot double-apply anything.
func saveLLMHealthWithRetry(pg *db.DB, h db.LLMHealth) error {
	return healthWriteRetry(func() error { return pg.SaveLLMHealth(h) })
}

// healthWriteQueue serializes the circuit-breaker DB writes onto one goroutine.
// persist/forget run on the failure path of every request and must not block on PG,
// so producers only append to the queue; the order they append in is the order the
// writes are applied, which is what keeps a Clear from overtaking the Save it undoes.
//
// lost counts writes that were given up on. It is the answer to "did any breaker
// state fail to persist?" without grepping server_logs: the old code emitted one
// log line per event and nothing else, which is exactly how 93 dropped writes went
// unnoticed for two days (R58 §1.4 — unrecoverable, they can only be reprocessed).
type healthWriteQueue struct {
	mu     sync.Mutex
	queue  []func()
	notify chan struct{}
	lost   atomic.Int64
}

func newHealthWriteQueue() *healthWriteQueue {
	q := &healthWriteQueue{notify: make(chan struct{}, 1)}
	// R218: this goroutine is the process's only breaker-state writer, and it is
	// started with a bare `go` — no caller's defer can reach it. Without a barrier a
	// panic here was process-fatal; the body is reached on the failure path of every
	// LLM request and touches caller-supplied closures plus a queue index.
	//
	// Recover-then-exit: the queue's head index is the loop's own state, so a panic
	// mid-drain leaves it untrustworthy. The senders are non-blocking
	// (`enqueue` uses select/default on notify), so a dead consumer cannot wedge
	// anyone; the queue is left as garbage and LostWrites reports the backlog.
	go func() {
		defer panicsafe.Recover("llmpool-health")
		q.run()
	}()
	return q
}

// markLost records one abandoned write and returns the running total.
func (q *healthWriteQueue) markLost() int64 { return q.lost.Add(1) }

// LostWrites reports how many breaker-state writes this process gave up on.
func (q *healthWriteQueue) LostWrites() int64 { return q.lost.Load() }

func (q *healthWriteQueue) enqueue(write func()) {
	q.mu.Lock()
	q.queue = append(q.queue, write)
	q.mu.Unlock()
	select {
	case q.notify <- struct{}{}:
	default: // a wake-up is already pending
	}
}

func (q *healthWriteQueue) run() {
	for range q.notify {
		for {
			q.mu.Lock()
			if len(q.queue) == 0 {
				q.mu.Unlock()
				break
			}
			write := q.queue[0]
			q.queue = q.queue[1:]
			q.mu.Unlock()
			write()
		}
	}
}

// poolMember builds one chain member from a profile, reusing the per-profile
// provider cache so every agent pointing at the same profile shares one provider
// (hence one rate limiter). Returns nil when the profile can't be built.
func (s *Server) poolMember(p *db.LLMProfile, rank int) *llmpool.Member {
	prov, cfg, ok := s.providerForProfile(p.ID)
	if !ok {
		return nil
	}
	return &llmpool.Member{
		ID: p.ID, Name: p.Name, Model: p.Model, Format: p.Format,
		Priority: p.Priority, Active: p.IsDefault, Rank: rank,
		WindowTokens: cfg.CompactionWindow(), Prov: prov,
	}
}

// poolChain reads the failover chain from the DB. headID/headProv/headCfg describe
// the member that must lead the chain — the globally active profile on the normal
// path, or an explicitly bound one when bound-profile fallback is on. The head is
// passed in (rather than resolved through the cache) so applyLLM's already-built
// provider is reused instead of duplicated.
//
// Returns nil when failover is off or the chain has fewer than two usable members
// — callers then use the bare provider, which is byte-for-byte the old behavior.
func (s *Server) poolChain(headID int64, headProv llm.Provider, headCfg agent.Config) *llmpool.Pool {
	if s.m == nil || s.m.pg == nil || !s.m.LLMPoolEnabled() {
		return nil
	}
	profs, err := s.m.pg.PoolProfiles()
	if err != nil {
		log.Printf("[llmpool] 读取轮询链失败: %v", err)
		return nil
	}
	var head *db.LLMProfile
	for _, p := range profs {
		if p.ID == headID {
			head = p
			break
		}
	}
	if head == nil { // head excluded from the chain (bound + pool_exclude) — still leads
		if p, err := s.m.pg.ProfileByID(headID); err == nil && p != nil {
			head = p
		} else {
			return nil
		}
	}
	members := []*llmpool.Member{{
		ID: head.ID, Name: head.Name, Model: head.Model, Format: head.Format,
		Priority: head.Priority, Active: head.IsDefault, Rank: llmpool.RankActive,
		WindowTokens: headCfg.CompactionWindow(), Prov: headProv,
	}}
	for _, p := range profs {
		if p.ID == headID {
			continue
		}
		// The globally active profile outranks the others when it isn't the head
		// (bound-fallback chains), so it stays the first fallback tried.
		rank := p.Priority
		if p.IsDefault {
			rank = llmpool.RankActive - 1
		}
		if m := s.poolMember(p, rank); m != nil {
			members = append(members, m)
		}
	}
	if len(members) < 2 {
		return nil // nothing to fail over to
	}
	return llmpool.New(members, s.llmHealth)
}

// poolForActive wraps the globally-active provider in the failover chain. Returns
// prov unchanged when failover is off or there's nothing to fall back to.
func (s *Server) poolForActive(activeID int64, prov llm.Provider, cfg agent.Config) llm.Provider {
	pool := s.poolChain(activeID, prov, cfg)
	if pool == nil {
		return prov
	}
	names := make([]string, 0, len(pool.Members()))
	for _, m := range pool.Members() {
		names = append(names, m.Name+"/"+m.Model)
	}
	log.Printf("[llmpool] LLM 轮询已启用，链路(%d): %v", len(names), names)
	return pool
}

// poolForBinding wraps a BOUND profile's provider so it falls back to the chain.
// Only active when both the failover master switch and the bound-fallback switch
// are on; otherwise a bound profile stays exclusive (fails hard), which is the
// default and the documented precedence.
func (s *Server) poolForBinding(id int64, prov llm.Provider, cfg agent.Config) llm.Provider {
	if s.m == nil || !s.m.LLMPoolEnabled() || !s.m.LLMPoolBindFallback() {
		return prov
	}
	if pool := s.poolChain(id, prov, cfg); pool != nil {
		return pool
	}
	return prov
}

// LLMPoolMemberStatus is one chain entry as shown in the UI.
type LLMPoolMemberStatus struct {
	ProfileID string `json:"profile_id"`
	Name      string `json:"name"`
	Model     string `json:"model"`
	Format    string `json:"format"`
	Priority  int    `json:"priority"`
	Active    bool   `json:"active"`   // is the globally-activated profile
	Excluded  bool   `json:"excluded"` // pool_exclude — not a failover target
	// Health: state is "ok" | "degraded" (failing but not tripped) | "tripped".
	State        string `json:"state"`
	Fails        int    `json:"fails"`
	Trips        int    `json:"trips"`
	CooldownSecs int    `json:"cooldown_secs"` // remaining cooling-off seconds; 0 = none
	LastError    string `json:"last_error,omitempty"`
	LastAt       string `json:"last_at,omitempty"`
}

// llmPoolStatus reports the whole picture for the LLM page: whether failover is
// on, the resolved chain order, and each profile's breaker state. Excluded
// profiles are listed too (flagged), so the user can see why one isn't in line.
func (s *Server) llmPoolStatus() map[string]any {
	out := map[string]any{
		"enabled":       false,
		"bind_fallback": false,
		"chain":         []LLMPoolMemberStatus{},
	}
	// Breaker-state persistence facts. Without these the endpoint answers every
	// question about the *live* breakers but nothing about whether their persisted
	// copy is keeping up — the blind spot R58 found only by grepping server_logs.
	// Set before the nil-manager return so the count is still reported when the DB
	// handle is gone.
	if s.llmHealth != nil {
		for k, v := range s.llmHealth.Health() {
			out[k] = v
		}
	}
	if s.m == nil || s.m.pg == nil {
		return out
	}
	out["enabled"] = s.m.LLMPoolEnabled()
	out["bind_fallback"] = s.m.LLMPoolBindFallback()

	all, err := s.m.pg.ListProfiles()
	if err != nil {
		return out
	}
	health := s.llmHealth.Snapshot()
	now := time.Now()
	// Chain order: active first, then priority DESC / id ASC — the same ordering
	// PoolProfiles applies, recomputed here so excluded ones can be shown in place.
	chain := make([]LLMPoolMemberStatus, 0, len(all))
	for _, p := range all {
		st := health[p.ID]
		m := LLMPoolMemberStatus{
			ProfileID: i64s(p.ID), Name: p.Name, Model: p.Model, Format: p.Format,
			Priority: p.Priority, Active: p.IsDefault, Excluded: p.PoolExclude,
			State: "ok", Fails: st.Fails, Trips: st.Trips,
			LastError: st.LastError,
		}
		if st.Open() {
			m.State = "tripped"
			m.CooldownSecs = int(st.OpenUntil.Sub(now).Seconds()) + 1
		} else if st.Fails > 0 {
			m.State = "degraded"
		}
		if !st.LastAt.IsZero() {
			m.LastAt = st.LastAt.Format(time.RFC3339)
		}
		chain = append(chain, m)
	}
	sortPoolStatus(chain)
	out["chain"] = chain
	return out
}

// sortPoolStatus orders the status rows exactly like the live chain: active first,
// then priority DESC, then id ASC (the incoming slice is already id-ordered, so a
// stable insertion sort on the first two keys is enough).
func sortPoolStatus(in []LLMPoolMemberStatus) {
	for i := 1; i < len(in); i++ {
		for j := i; j > 0 && poolLess(in[j], in[j-1]); j-- {
			in[j], in[j-1] = in[j-1], in[j]
		}
	}
}

func poolLess(a, b LLMPoolMemberStatus) bool {
	if a.Active != b.Active {
		return a.Active
	}
	return a.Priority > b.Priority
}
