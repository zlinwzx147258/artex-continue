package llmpool

import (
	"container/list"
	"context"
	"errors"
	"fmt"
	"hash/fnv"
	"iter"
	"log"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/Autumn-27/norma/llm"
	"github.com/Autumn-27/norma/transcript"
)

// Member is one LLM profile in the chain, already built into a provider (wrapped
// with the recorder by the caller, so a failed attempt is still recorded under
// its own profile name).
type Member struct {
	ID       int64  // llm_profiles.id
	Name     string // profile name, for logs / UI
	Model    string
	Format   string // "anthropic" | "openai"
	Priority int    // the profile's configured priority (display only)
	Active   bool   // is_default (display only)
	// Rank is the ordering key the caller assigned: higher goes first, and members
	// sharing a Rank take turns leading (load-spreading across duplicate keys).
	// The caller encodes "active profile heads the chain" as a Rank above every
	// user-settable priority, so this type needs no policy of its own.
	Rank int
	// WindowTokens is the profile's context window in tokens. A member whose
	// window can't hold the request is skipped rather than made to fail on it.
	WindowTokens int
	Prov         llm.Provider
}

// RankActive is the Rank the caller gives the chain head (the active profile, or
// an explicitly bound one) so it always outranks any configured priority.
const RankActive = int(^uint(0)>>1) - 1

// ErrExhausted is returned when every member of the chain failed.
var ErrExhausted = errors.New("LLM 轮询：所有配置均不可用")

const (
	defaultSessionPinCap = 4096
	defaultSessionPinTTL = 30 * time.Minute
)

type sessionPinEntry struct {
	sessionID string
	memberID  int64
	expiresAt time.Time
}

// Pool is an llm.Provider that fails over across an ordered chain of members.
// It is safe for concurrent use: members are immutable after construction,
// health state lives in the shared Registry, and per-session affinity pins are
// protected by pinMu.
type Pool struct {
	members []*Member // in chain order (active first, then priority DESC)
	health  *Registry
	rr      atomic.Uint64 // fallback rotation within an equal-rank group when session ID is empty

	// Bounded LRU + idle-TTL failover stickiness map (sessionID -> memberID).
	// Keeps an active session pinned to the member that already holds its warm
	// KV cache (e.g. a backup reached after primary failover) instead of snapping
	// back mid-session when the primary's cooldown expires.
	pinMu  sync.Mutex
	pinMap map[string]*list.Element
	pinLRU *list.List
	pinCap int
	pinTTL time.Duration
	nowFn  func() time.Time
}

// New builds a Pool over members (already in chain order). Returns nil when the
// chain is empty. A single-member chain is still a valid Pool — it just behaves
// exactly like the bare provider.
func New(members []*Member, health *Registry) *Pool {
	if len(members) == 0 {
		return nil
	}
	if health == nil {
		health = NewRegistry(nil, nil)
	}
	return &Pool{
		members: members,
		health:  health,
		pinCap:  defaultSessionPinCap,
		pinTTL:  defaultSessionPinTTL,
	}
}

func sessionIDFromCtx(ctx context.Context) string {
	if ctx == nil {
		return ""
	}
	return strings.TrimSpace(transcript.SessionIDFrom(ctx))
}

func fnv64a(s string) uint64 {
	h := fnv.New64a()
	_, _ = h.Write([]byte(s))
	return h.Sum64()
}

func (p *Pool) now() time.Time {
	if p.nowFn != nil {
		return p.nowFn()
	}
	return time.Now()
}

func (p *Pool) pinnedMember(sid string) (int64, bool) {
	if sid == "" || len(p.members) <= 1 {
		return 0, false
	}
	p.pinMu.Lock()
	defer p.pinMu.Unlock()
	if p.pinMap == nil {
		return 0, false
	}
	el, ok := p.pinMap[sid]
	if !ok {
		return 0, false
	}
	ent := el.Value.(*sessionPinEntry)
	if !p.now().Before(ent.expiresAt) {
		p.pinLRU.Remove(el)
		delete(p.pinMap, sid)
		return 0, false
	}
	p.pinLRU.MoveToFront(el)
	return ent.memberID, true
}

func (p *Pool) pinSession(sid string, memberID int64) {
	if sid == "" || len(p.members) <= 1 {
		return
	}
	p.pinMu.Lock()
	defer p.pinMu.Unlock()
	if p.pinMap == nil {
		p.pinMap = make(map[string]*list.Element)
		p.pinLRU = list.New()
	}
	capLimit := p.pinCap
	if capLimit <= 0 {
		capLimit = defaultSessionPinCap
	}
	ttl := p.pinTTL
	if ttl <= 0 {
		ttl = defaultSessionPinTTL
	}
	now := p.now()
	exp := now.Add(ttl)
	if el, ok := p.pinMap[sid]; ok {
		ent := el.Value.(*sessionPinEntry)
		ent.memberID = memberID
		ent.expiresAt = exp
		p.pinLRU.MoveToFront(el)
		return
	}
	for p.pinLRU.Len() > 0 {
		back := p.pinLRU.Back()
		old := back.Value.(*sessionPinEntry)
		if !now.Before(old.expiresAt) || p.pinLRU.Len() >= capLimit {
			p.pinLRU.Remove(back)
			delete(p.pinMap, old.sessionID)
			continue
		}
		break
	}
	el := p.pinLRU.PushFront(&sessionPinEntry{
		sessionID: sid,
		memberID:  memberID,
		expiresAt: exp,
	})
	p.pinMap[sid] = el
}

func (p *Pool) unpinSessionIf(sid string, memberID int64) {
	if sid == "" || len(p.members) <= 1 {
		return
	}
	p.pinMu.Lock()
	defer p.pinMu.Unlock()
	if p.pinMap == nil {
		return
	}
	if el, ok := p.pinMap[sid]; ok && el.Value.(*sessionPinEntry).memberID == memberID {
		p.pinLRU.Remove(el)
		delete(p.pinMap, sid)
	}
}

// Members returns the chain in order (read-only).
func (p *Pool) Members() []*Member { return p.members }

// Head returns the first member of the chain.
func (p *Pool) Head() *Member { return p.members[0] }

// Stream implements llm.Provider with failover.
//
// The one hard rule: a member may only be abandoned BEFORE it has yielded any
// event. Once text or a tool_use has reached the caller, re-sending the same
// request to another model would duplicate output and corrupt the conversation
// history — so a mid-stream failure is surfaced as-is and left to the agent
// harness's resume logic. Fortunately the failures this exists for (402 no
// credit, 401 bad key, 429, 5xx) all surface during request establishment,
// before the body is read, so they always land in the safe window.
func (p *Pool) Stream(ctx context.Context, req llm.CompletionRequest) iter.Seq2[llm.StreamEvent, error] {
	sid := sessionIDFromCtx(ctx)
	order := p.orderFor(ctx, req)
	return func(yield func(llm.StreamEvent, error) bool) {
		var lastErr error
		for i, m := range order {
			emitted := false
			var failed error
			for ev, err := range m.Prov.Stream(ctx, req) {
				if err != nil && !emitted && shouldFailover(ctx, err) {
					failed = err
					break // safe window: nothing reached the caller yet
				}
				// audit: a failure after the first event cannot be retried (that
				// would duplicate the turn), but it was ALSO invisible to the
				// breaker — no Pass, no Trip — so a member that reliably died
				// mid-stream was never cooled down and stayed the chain head,
				// failing every request the same way. Record it BEFORE yielding
				// the terminal error: a consumer that returns on the error stops
				// the iterator, so any code placed after the yield never runs.
				// Cancellation is not a provider fault and must not count.
				if err != nil && shouldFailover(ctx, err) {
					p.unpinSessionIf(sid, m.ID)
					if p.health.Trip(m.ID, trimErr(err), isHardFailure(err)) {
						log.Printf("[llmpool] 配置 %q(%s) 已熔断：%s", m.Name, m.Model, trimErr(err))
					}
				}
				emitted = true
				if !yield(ev, err) {
					return // caller stopped consuming (cancel / early exit)
				}
				if err != nil {
					return // terminal error already handed to the caller
				}
			}
			if failed == nil {
				p.health.Pass(m.ID) // completed without error
				p.pinSession(sid, m.ID)
				return
			}
			lastErr = failed
			p.unpinSessionIf(sid, m.ID)
			hard := isHardFailure(failed)
			if p.health.Trip(m.ID, trimErr(failed), hard) {
				log.Printf("[llmpool] 配置 %q(%s) 已熔断：%s", m.Name, m.Model, trimErr(failed))
			}
			if i+1 < len(order) {
				n := order[i+1]
				log.Printf("[llmpool] LLM 故障转移：%q(%s) → %q(%s)，原因：%s",
					m.Name, m.Model, n.Name, n.Model, trimErr(failed))
			}
		}
		if lastErr == nil {
			lastErr = ErrExhausted
		}
		log.Printf("[llmpool] 轮询链已耗尽(%d 个配置全部失败)，最后错误：%s", len(order), trimErr(lastErr))
		yield(llm.StreamEvent{}, fmt.Errorf("%w：%v", ErrExhausted, lastErr))
	}
}

// Complete implements llm.Provider with failover for non-streaming calls. A
// non-streaming request is atomic — it never delivers partial output — so every
// failover-eligible failure lands in the safe window and the next member can be
// tried without risk of duplicated output. Mirrors Stream's health-tripping and
// chain-exhaustion behavior.
func (p *Pool) Complete(ctx context.Context, req llm.CompletionRequest) (llm.Message, string, llm.Usage, error) {
	sid := sessionIDFromCtx(ctx)
	order := p.orderFor(ctx, req)
	var lastErr error
	for i, m := range order {
		msg, sr, usage, err := m.Prov.Complete(ctx, req)
		if err == nil {
			p.health.Pass(m.ID)
			p.pinSession(sid, m.ID)
			return msg, sr, usage, nil
		}
		if !shouldFailover(ctx, err) {
			// Non-failover error (e.g. ctx cancel, deterministic 4xx): surface as-is
			// without tripping or clearing health, matching Stream's non-failover path.
			return llm.Message{}, "", llm.Usage{}, err
		}
		lastErr = err
		p.unpinSessionIf(sid, m.ID)
		hard := isHardFailure(err)
		if p.health.Trip(m.ID, trimErr(err), hard) {
			log.Printf("[llmpool] 配置 %q(%s) 已熔断：%s", m.Name, m.Model, trimErr(err))
		}
		if i+1 < len(order) {
			n := order[i+1]
			log.Printf("[llmpool] LLM 故障转移：%q(%s) → %q(%s)，原因：%s",
				m.Name, m.Model, n.Name, n.Model, trimErr(err))
		}
	}
	if lastErr == nil {
		lastErr = ErrExhausted
	}
	log.Printf("[llmpool] 轮询链已耗尽(%d 个配置全部失败)，最后错误：%s", len(order), trimErr(lastErr))
	return llm.Message{}, "", llm.Usage{}, fmt.Errorf("%w：%v", ErrExhausted, lastErr)
}

// order picks the members to try for a sessionless request.
func (p *Pool) order(req llm.CompletionRequest) []*Member {
	return p.orderFor(context.Background(), req)
}

// orderFor picks the members to try, in order: skip those in a cooling-off
// window and those whose context window can't hold this request, then pick a
// session-sticky starting offset within each equal-priority group via FNV-1a
// of transcript.SessionIDFrom(ctx) (falling back to round-robin ONLY when no
// session ID is present). If this session is already pinned to a healthy,
// fitting member (e.g. after a primary failover), move that member to the front
// so the session retains its warm KV cache instead of snapping back mid-session.
func (p *Pool) orderFor(ctx context.Context, req llm.CompletionRequest) []*Member {
	est := estimateTokens(req)
	var open []*Member
	for _, m := range p.members {
		if p.health.IsOpen(m.ID) {
			continue
		}
		if m.WindowTokens > 0 && est > m.WindowTokens {
			continue // would 400 on length — not a useful failover target
		}
		open = append(open, m)
	}
	if len(open) == 0 {
		// audit: the head was probed unconditionally, but "filtered out" has two
		// different causes: a cooling-off window (probing is the point — the
		// breaker must be able to close again) and a context window too small for
		// this request (a guaranteed 400 that also trips the breaker on a
		// deterministic failure). Prefer a member that was only cooling down;
		// only if every member is too small fall back to the widest window, so
		// the request still has a chance of fitting.
		for _, m := range p.members {
			if m.WindowTokens <= 0 || est <= m.WindowTokens {
				return []*Member{m}
			}
		}
		best := p.members[0]
		for _, m := range p.members {
			if m.WindowTokens > best.WindowTokens {
				best = m
			}
		}
		return []*Member{best}
	}
	sid := sessionIDFromCtx(ctx)
	var off uint64
	if sid != "" {
		off = fnv64a(sid)
	} else {
		off = p.rr.Add(1) - 1
	}
	ordered := rotateGroups(open, off)
	if sid != "" {
		if pinnedID, ok := p.pinnedMember(sid); ok {
			for i, m := range ordered {
				if m.ID == pinnedID {
					if i > 0 {
						copy(ordered[1:i+1], ordered[0:i])
						ordered[0] = m
					}
					break
				}
			}
		}
	}
	return ordered
}

// rotateGroups rotates each run of equal-ranked members by n, so profiles sharing
// a priority take turns going first (free load-spreading across duplicate keys).
// The chain head has its own Rank and always stays at the front.
func rotateGroups(in []*Member, n uint64) []*Member {
	out := make([]*Member, 0, len(in))
	for i := 0; i < len(in); {
		j := i + 1
		for j < len(in) && in[j].Rank == in[i].Rank {
			j++
		}
		g := in[i:j]
		if len(g) > 1 {
			off := int(n % uint64(len(g)))
			for k := range g {
				out = append(out, g[(k+off)%len(g)])
			}
		} else {
			out = append(out, g...)
		}
		i = j
	}
	return out
}

// statusRe pulls the HTTP status out of the SDK's error text, which is formatted
// as "<prefix>: status <code>: <body>" (norma/llm/retry.go). The SDK exposes no
// typed error, so the string is what we have.
//
// F211/R193: the `\b` is load-bearing and must stay in exact step with
// norma/llm's status403Re. Without it "status 40301:" matches as 403 here while
// ClassifyForbidden reads it as no 403 — so llmpool.isHardFailure could trip the
// breaker on an error whose own status the llm layer had explicitly ruled not to
// be 403. Change one, change both.
var statusRe = regexp.MustCompile(`status (\d{3})\b`)

// statusOf returns the HTTP status carried by err, or 0 if it isn't one.
//
// F217/R209: the text is lowercased before matching, exactly as llm.HTTPStatus
// does. After F211 the two regular expressions were byte-identical, but this site
// matched the RAW text while the llm layer matched the lowercased text — so
// "STATUS 403: SUBSCRIPTION_NOT_FOUND" was a permanent 403 up there
// (ClassifyForbidden == ForbiddenPermanent) and "carries no status at all" = 0
// down here (soft failure: isHardFailure false). One error, two opposite verdicts
// — the same defect class F211/R193 fixed for the `\b`. Case folding is part of
// the shared caliber: keep it on both sides.
func statusOf(err error) int {
	m := statusRe.FindStringSubmatch(strings.ToLower(err.Error()))
	if m == nil {
		return 0
	}
	code, _ := strconv.Atoi(m[1])
	return code
}

// shouldFailover reports whether err justifies trying the next profile.
//
// Never fails over on context cancellation — that's the user stopping a task or a
// task-level timeout, and burning a backup key on it would both waste credit and
// pollute the run's termination diagnosis. Never on 400 either: a malformed or
// over-long request fails identically everywhere.
func shouldFailover(ctx context.Context, err error) bool {
	if err == nil {
		return false
	}
	if ctx.Err() != nil || errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
		return false
	}
	switch code := statusOf(err); {
	case code == 0:
		return true // no status → transport-level failure (reset / DNS / timeout)
	case code == 400:
		return false // bad or over-long request: identical everywhere
	case code == 401, code == 402, code == 403, code == 404, code == 408, code == 429:
		return true
	case code >= 500:
		return true
	}
	return false
}

// isHardFailure reports whether the failure is deterministic (the profile will
// keep failing until a human fixes it) rather than transient. Hard failures open
// the breaker on the first occurrence.
//
// 403 is not decided by its status here either (F202). The breaker is the third
// place that used to rule on 403 by status alone: norma/llm's classifier (F201)
// had already stopped calling 403 permanent, and server.isRetryableStreamError now
// splits it by body wording — but this function still tripped the breaker on the
// FIRST 403 of any kind, so a "temporarily banned" response cooled the profile for
// 1 minute before the retry layer's verdict could matter. A hard trip skips the
// member (see Pool.order), which makes the retry decision moot. So 403 is hard only
// when its body states a fact a human must change; a bare 403 stays soft
// (softTripAfter), matching F201's conservative reading.
// 401/402/404 remain status-only facts: a bad key, no credit and a missing model
// do not fix themselves.
func isHardFailure(err error) bool {
	// F217/R209 · P2：statusOf 会无条件下解引用 err（pool.go:statusRe 那一行），
	// so a nil error panicked here. Every sibling predicate in this tree already
	// opens with this guard (norma/llm: isPermanentRequestError, IsThinkingModeRejected,
	// IsConcurrencyLimited, ClassifyForbidden, ClassifyForbiddenDetail; llmpool:
	// shouldFailover, f214LogForbidden). Today's three callers happen to sit behind
	// shouldFailover's own nil check, which is exactly why this was a silent mine:
	// the safety lived in the callers, not in the function. nil carries no status,
	// so it is not a hard failure.
	if err == nil {
		return false
	}
	if code := statusOf(err); code == 403 {
		// F214/R198 缺口 3：熔断层是 403 分类的第三个决策点（另外两个是
		// server.isRetryableStreamError 与 norma/llm.ClassifyForbidden）。
		// R198 报告「status 403 只记录上游状态码，未记录触发请求与正文分类」，
		// 所以在判定前记一行：分类结果 + 命中的关键词 + provider。
		// 去重口径为「同一 provider+分类组合只记一次」，见 f214LogForbidden。
		f214LogForbidden(err)
		return llm.ClassifyForbidden(err) == llm.ForbiddenPermanent
	}
	switch statusOf(err) {
	case 401, 402, 404:
		return true
	}
	return false
}

// trimErr shortens an error for logs/UI — provider bodies can be long.
func trimErr(err error) string {
	s := strings.TrimSpace(strings.ReplaceAll(err.Error(), "\n", " "))
	if len(s) > 300 {
		s = s[:300] + "…"
	}
	return s
}

// estimateTokens roughly sizes a request so members whose context window clearly
// can't hold it are skipped. Deliberately crude (~3.5 chars/token) and biased to
// over-estimate slightly; it only needs to tell "fits" from "nowhere near".
func estimateTokens(req llm.CompletionRequest) int {
	n := 0
	for _, s := range req.System {
		n += len(s)
	}
	for _, m := range req.Messages {
		n += blocksLen(m.Content)
	}
	for _, t := range req.Tools {
		// InputSchema is a decoded map, so its serialized size isn't available
		// cheaply — charge a flat ~120 chars per top-level property instead.
		n += len(t.Name) + len(t.Description) + len(t.InputSchema)*120
	}
	return n * 2 / 7 // ≈ len/3.5
}

// imageTokenCost is what one image block is charged, in tokens. It is the
// library-wide upper bound (llm.ImageVisualTokenUpperBound), which the compactor
// (third_party/norma/compaction) and the noa projection (noaadapter) charge too,
// so the pool's fit check and the compactor's budget agree on what an image
// costs. The three sites used to hold hand-synced `1600` literals; R100 showed
// that value was Anthropic's standard-tier ceiling, under-counting the
// high-resolution tier by 2x, so they now share one function instead.
//
// An image carries neither Text nor Thinking, so the size heuristic below
// charges it zero — a request made mostly of screenshots would look small and
// members without the context window for it would still be selected. Its base64
// length is NOT a usable proxy: at ~1.4 chars per token it would overstate one
// image by ~1000x and skip every member.
var imageTokenCost = llm.ImageVisualTokenUpperBound()

func blocksLen(bs []llm.ContentBlock) int {
	n := 0
	for _, b := range bs {
		n += len(b.Text) + len(b.Thinking) + len(b.Input) + len(b.Name)
		if b.Type == llm.BlockImage {
			// estimateTokens converts chars to tokens as len*2/7 (~3.5 chars per
			// token), so charging imageTokenCost*4 chars lands slightly above the
			// image's token cost — the same slightly-high bias the function
			// already documents, which is the safe direction for a fit check.
			n += imageTokenCost * 4
		}
		if len(b.Content) > 0 {
			n += blocksLen(b.Content)
		}
	}
	return n
}
