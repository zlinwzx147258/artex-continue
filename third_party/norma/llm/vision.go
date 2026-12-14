package llm

import (
	"context"
	"fmt"
	"log"
	"net/url"
	"regexp"
	"sort"
	"strings"
	"sync"
	"time"
)

// F370 · vision capability gate (closes R361 P0-2).
//
// Before this file the repository had NO vision capability mark anywhere: grep for
// a capability/support/column/field carrying "vision" across db/ and server/ returned
// nothing. Every image block was therefore sent unconditionally to whatever model the
// active profile named, and the only vision signal in the whole system was
// `agent/terminalreason.go:visionSupportHint`, which reads the provider's rejection
// text AFTER a turn has already failed. Production measured the cost: of five
// llm_profiles only two could actually see pictures (p3 openai-responses, p4
// anthropic), so picking any of the other three turned every image turn into a 400.
//
// Why this is NOT a llm_profiles column (the schema option R361 suggested):
//
//   - A column changes the behaviour of the five EXISTING rows. Even a nullable one
//     starts NULL = unknown = today's behaviour, so it buys nothing on the first run;
//     it only pays off after an operator hand-classifies each model. The user
//     explicitly refused configuration changes to llm_profiles, and a column nobody
//     fills in would be dead weight plus a new migration.
//   - Model capability is a fact about the MODEL, not about a row: two profiles
//     pointing at the same model through the same gateway share one answer, and a
//     per-row column would have to be corrected by hand every time a gateway
//     upgrades its vision support.
//   - The classification is cheap to learn from live traffic: a 200 that carried
//     image content proves acceptance, a classified refusal proves rejection. No
//     operator action, no migration, no config edit.
//
// The registry is therefore in-memory and keyed by (BaseURL, Model) — the pair that
// actually determines whether pixels are accepted. Restarting returns every model to
// unknown, which is the safe state (it tries once and learns), so losing the cache
// costs one probe per model and can never produce a wrong verdict. Nothing is
// written to the database, so the user's configuration is untouched by construction.

// VisionState is what this process currently believes about one model's ability to
// accept image content.
type VisionState string

const (
	// VisionUnknown is the reset state: nothing has been proven either way. A turn
	// carrying images is attempted WITH pixels; the outcome decides the next state.
	VisionUnknown VisionState = "unknown"
	// VisionSupported means a request carrying image content was accepted.
	VisionSupported VisionState = "supported"
	// VisionUnsupported means the provider refused image content with a classified
	// vision error. Image blocks are no longer sent to this model; the turn degrades
	// to paths plus an explicit "this model cannot see pictures" notice.
	VisionUnsupported VisionState = "unsupported"
)

// visionRegistry holds the learned states. A package-level registry (rather than a
// field on each provider) is what makes the learning SHARED: production builds a
// separate provider per profile, per agent binding and again on every profile
// switch, so a per-instance flag would forget the verdict at each rebuild — the
// exact "learn it once, lose it on the next applyLLM" bug this must not have.
var visionRegistry = struct {
	sync.RWMutex
	m map[string]VisionState
	// at records WHEN each verdict was recorded (F379). It lives in this struct so
	// state and timestamp are always read and written under ONE lock — two maps and
	// two locks would allow "state says unsupported, timestamp says a minute ago"
	// torn pairs, and nesting locks here would be a deadlock waiting to happen.
	//
	// Zero value (absent) means "recorded before this field existed" and is treated
	// as NOT decayed (see visionStateLocked): a verdict we cannot date must not be
	// thrown away, only a verdict we can prove is old.
	at map[string]time.Time
	// probeAt holds, per key, the moment a decayed verdict was re-opened as a probe
	// (F379). Without it, N concurrent turns on a model whose 24h just expired would
	// EACH fire a 400 at once; with it, the first request opens the probe window and
	// the rest keep the withheld path until either the window lapses or a verdict is
	// learned. See visionProbeWindow.
	probeAt map[string]time.Time
}{m: map[string]VisionState{}, at: map[string]time.Time{}, probeAt: map[string]time.Time{}}

// VisionKey identifies the capability subject of a provider config: the gateway
// plus the model. BaseURL participates because the same model name served by two
// gateways is two different capabilities (a compatibility proxy may drop image
// parts while the upstream model accepts them), and Model participates because one
// gateway routinely serves both vision and text-only models.
//
// The key holds no credential material: BaseURL is operator-visible configuration
// and Model is a model name, so this string is safe to log.
func VisionKey(cfg Config) string { return cfg.BaseURL + "|" + cfg.Model }

// visionDecayTTL is how long a learned verdict stays authoritative. F379.
//
// Why a decay exists at all (R376: "ResetVisionState has 0 production call sites"):
// before it, ONE wrong verdict meant the model was blind for the rest of the
// process's life — no endpoint, no UI, no retry, only restarting artex. A
// classification that needs a process restart to undo is a classification nobody
// can safely trust, and this file's own promise ("every ambiguity resolves to
// false") was already broken in both directions (see the visionSubjectRe block).
//
// 24h is chosen as the rate at which the underlying fact plausibly CHANGES: model
// capability is stable for months, while a gateway may begin accepting images
// after an upgrade. Decaying faster would re-probe constantly (one wasted 400 per
// probe); decaying slower would keep a misclassified model dark for longer than
// an operator would tolerate. A day = at most one probe per model per day.
var visionDecayTTL = 24 * time.Hour

// visionProbeWindow bounds how long a decayed verdict may be re-probed before the
// probe is considered to have failed open. F379.
//
// The point is the CONCURRENCY question, not the wall clock: a fleet of turns can
// all hit the same model in the same instant the TTL lapses, and each of them
// would otherwise send pixels to a model that was just proven blind. The first
// request after expiry therefore opens the window; every other request keeps the
// withheld path until (a) a verdict is learned — a 200 marks supported, a
// classified refusal re-marks unsupported with a fresh timestamp — or (b) the
// window lapses with no verdict (the probe died on a 500, a timeout, a cancel), in
// which case the next request may probe. The window is wide enough to cover a
// request that carries several large images, and narrow enough that a fleet is not
// dark for long.
//
// KNOWN AND ACCEPTED: if one turn is still uploading its images when the window
// lapses, a second turn may join the probe. That costs one extra refused request
// per window, not one per turn — which is the actual defect being fixed here.
const visionProbeWindow = 2 * time.Minute

// VisionDecayTTL reports the active decay window (tests and /api/health).
func VisionDecayTTL() time.Duration { return visionDecayTTL }

// visionStateLocked resolves key's state AT now, applying the decay. The caller
// holds visionRegistry (read or write).
//
// A verdict we cannot date is returned as recorded: dropping it would needlessly
// re-probe after an upgrade, and "we don't know when this was learned" is not
// evidence that it is stale.
func visionStateLocked(key string, now time.Time) VisionState {
	s, ok := visionRegistry.m[key]
	if !ok {
		return VisionUnknown
	}
	if s != VisionUnsupported {
		// supported is a POSITIVE fact ("this model took pixels"), proven by a
		// request that actually carried them. Decaying it would only invite a
		// gratuitous 400 from a model we already know works.
		return s
	}
	at, dated := visionRegistry.at[key]
	if !dated || now.Sub(at) < visionDecayTTL {
		return s
	}
	// The verdict has aged out: report unknown so the next turn TRIES again. The
	// probe bookkeeping happens in claimVisionProbe (the gate), not here, because
	// only the gate knows whether a request is actually about to carry pixels.
	return VisionUnknown
}

// VisionStateOf reports what is currently believed about key. An unrecorded key is
// VisionUnknown — never "unsupported", because that would silently disable images
// for every model the process has not seen yet.
//
// F379: an unsupported verdict older than visionDecayTTL reads as VisionUnknown, so
// a misclassification heals on its own instead of lasting until the process
// restarts. Callers that are about to SEND pixels must use claimVisionProbe, which
// additionally keeps a fleet from all probing at once.
func VisionStateOf(key string) VisionState {
	visionRegistry.RLock()
	defer visionRegistry.RUnlock()
	return visionStateLocked(key, time.Now())
}

// VisionStateAsOf is VisionStateOf with an injected clock, so the decay can be
// tested without waiting 24 hours or freezing a shared clock.
func VisionStateAsOf(key string, now time.Time) VisionState {
	visionRegistry.RLock()
	defer visionRegistry.RUnlock()
	return visionStateLocked(key, now)
}

// claimVisionProbe decides whether THIS request may carry pixels to key, and opens a
// probe window when it may. F379; it is the gate's entry to the decay.
//
// Returns send=true when pixels may go out: the model is unknown/supported, or its
// unsupported verdict has decayed AND this request won the probe.
//
// Called only from the gate (applyTurnImages), i.e. only when a request is really
// about to carry pictures — a summarizer must not consume the probe window.
func claimVisionProbe(key string) (send bool, probing bool) {
	now := time.Now()
	visionRegistry.Lock()
	defer visionRegistry.Unlock()

	switch visionStateLocked(key, now) {
	case VisionSupported:
		return true, false
	case VisionUnknown:
		// Distinct from a decayed verdict: an unknown key has no probe to conserve.
		if _, ok := visionRegistry.m[key]; !ok {
			return true, false
		}
		// A decayed unsupported verdict: let exactly one request through per window.
		if at, ok := visionRegistry.probeAt[key]; ok && now.Sub(at) < visionProbeWindow {
			return false, true
		}
		visionRegistry.probeAt[key] = now
		return true, true
	}
	return false, false
}

// MarkVisionSupported records that key accepted image content. Callers must only
// write this after a request that actually CARRIED image blocks returned 200 — a
// text-only success proves nothing about vision.
//
// A SUPPORTED model can still reject a later image for a one-off reason (an
// oversized picture, a bad data URI). MarkVisionUnsupported is therefore only
// reached through IsVisionRefusal, which requires the refusal to be about image
// CONTENT being unsupported and excludes auth/rate-limit/5xx statuses — so an
// unrelated failure cannot downgrade a working model.
func MarkVisionSupported(key string) { setVision(key, VisionSupported) }

// MarkVisionUnsupported records that key refused image content.
func MarkVisionUnsupported(key string) { setVision(key, VisionUnsupported) }

func setVision(key string, s VisionState) {
	visionRegistry.Lock()
	prev, had := visionRegistry.m[key]
	visionRegistry.m[key] = s
	// F379: the timestamp is what the decay measures, so it must move on EVERY
	// verdict — including a re-mark of the same value. A model that keeps refusing
	// keeps getting re-dated, which is correct: the refusal was just re-proven.
	visionRegistry.at[key] = time.Now()
	// A learned verdict closes the probe: whatever the probe window was holding
	// open, the question is answered.
	delete(visionRegistry.probeAt, key)
	visionRegistry.Unlock()
	// F378: a verdict CHANGE is the one event that must always leave a trace — it is
	// what explains "why did images stop arriving" after the fact. Re-marking the
	// same value stays silent (the adapters call this on every successful request
	// that carried pixels, so logging unconditionally would flood the log).
	if had && prev == s {
		return
	}
	if !had {
		prev = ""
	}
	visionStatSetState(key, s)
	visionTransitionLine(key, prev, s)
}

// ResetVisionState forgets one key's verdict (empty key = forget everything). Used
// by tests, and available to a host that repoints a profile's endpoint in place.
//
// F379: this is no longer the only way out of a wrong verdict — an unsupported
// verdict now decays on its own after visionDecayTTL, so a misclassified model
// recovers without a restart. This remains the immediate path (the operator knows
// the verdict is wrong right now and does not want to wait a day).
func ResetVisionState(key string) {
	visionRegistry.Lock()
	defer visionRegistry.Unlock()
	if key == "" {
		visionRegistry.m = map[string]VisionState{}
		visionRegistry.at = map[string]time.Time{}
		visionRegistry.probeAt = map[string]time.Time{}
		return
	}
	delete(visionRegistry.m, key)
	delete(visionRegistry.at, key)
	delete(visionRegistry.probeAt, key)
}

// ageVisionVerdict rewrites when key's verdict was recorded, WITHOUT changing the
// verdict itself (tests only). It exists so the decay can be exercised without
// freezing a shared clock or sleeping for 24 hours: what is aged is "how old this
// verdict is", not "what we believe".
func ageVisionVerdict(key string, at time.Time) {
	visionRegistry.Lock()
	defer visionRegistry.Unlock()
	if _, ok := visionRegistry.m[key]; !ok {
		return
	}
	visionRegistry.at[key] = at
	// An aged verdict must be able to probe again, otherwise the test would age the
	// verdict and still be silently blocked by a window opened moments ago.
	delete(visionRegistry.probeAt, key)
}

// =============================================================================
// F378 · R377 缺口：「直传成功」在生产侧没有独立信号。
//
// R377 原话：「attach 结果只写进给模型的 note，不落 activity/日志 ⇒ 生产侧没有
// 独立的"直传成功"信号，只能间接推断。建议补一行日志。」它的验证困难就是证据：
// startup-b31.log（856 行 / 335 次 llm）里 `image|vision|turnImages|upload` = 0，
// 于是 F370 上线至今，生产无法证明它工作过。
//
// 本段只加「读」的能力，不改任何判定语义（applyTurnImages 的四个分支、正则、
// ResetVisionState 都不是本段写域）：
//
//   - 逐 key 计数器（请求数 / 送出张数 / 扣留张数）——纯内存，供 /api/health；
//   - 状态迁移必然打一行（unknown→supported、unknown→unsupported…）：
//     这是「登记表学到了什么」唯一的外部证据；
//   - 每个 key 的【首次直传】必打一行（证明它工作过），之后每 10 次汇总一次，
//     避免长会话刷屏；
//   - 扣留【每次都打】——「图没到」必须当场看得见，只打一次等于第二次发图
//     仍然不知道为什么没到（R377 缺口的正中间）。
//
// 脱敏：端点只保留 scheme://host，路径/查询串/用户信息一律丢弃（有的网关把
// 密钥放在 query 里）；APIKey 从不进入任何字段。上报在**写入时**就脱敏，因此
// /api/health 的读取是纯内存查表，不做解析、不做 I/O（F290 的教训）。
// =============================================================================

// redactVisionEndpoint reduces an operator-configured BaseURL to the part that is safe on
// an ANONYMOUS endpoint (/api/health is exempt from JWT). Path and query are dropped
// because a gateway may carry its key in the query, and userinfo because a proxy-style
// base URL may legitimately embed user:pass@.
func redactVisionEndpoint(raw string) string {
	if raw == "" {
		return ""
	}
	u, err := url.Parse(raw)
	if err != nil || u.Host == "" {
		return "(unparseable-endpoint)"
	}
	return u.Scheme + "://" + u.Host
}

// VisionScope labels one vision decision so an operator can tell WHICH conversation
// or task the pixels belonged to. The llm package cannot import the host (that would
// be an import cycle), so the host hands the labels over on the run's context — the
// same context F370 already uses to carry the pictures themselves.
type VisionScope struct {
	// Scope is the host's own identifier, e.g. "conv-7" or "task-14".
	Scope string
	// ProfileID is the llm_profiles row the request is going to, when the host
	// knows it. Empty is honest: the harness may resolve a provider per agent
	// binding, and the adapter does not know the row id.
	ProfileID string
}

type visionScopeKey struct{}

// WithVisionScope attaches the host's labels to a run context. Empty labels are a
// no-op so a caller with nothing to add never builds state.
func WithVisionScope(ctx context.Context, scope, profileID string) context.Context {
	if ctx == nil {
		return ctx
	}
	if scope == "" && profileID == "" {
		return ctx
	}
	return context.WithValue(ctx, visionScopeKey{}, VisionScope{Scope: scope, ProfileID: profileID})
}

// VisionScopeFrom returns the labels registered for this run, or the zero value.
func VisionScopeFrom(ctx context.Context) VisionScope {
	if ctx == nil {
		return VisionScope{}
	}
	if v, ok := ctx.Value(visionScopeKey{}).(VisionScope); ok {
		return v
	}
	return VisionScope{}
}

// label renders the scope for a log line. "scope=?" is deliberate when the host did
// not label the run: an absent field would read as "no turn", which is wrong.
func (s VisionScope) label() string {
	var parts []string
	if s.Scope != "" {
		parts = append(parts, "scope="+s.Scope)
	} else {
		parts = append(parts, "scope=?")
	}
	if s.ProfileID != "" {
		parts = append(parts, "profile="+s.ProfileID)
	}
	return strings.Join(parts, " ")
}

// visionKeyStat is what one (BaseURL, Model) subject has done in THIS process. All
// fields are written under visionStats.Mutex; nothing here is persisted, so a
// restart returns to "no evidence yet" — which is the truth, not a claim.
type visionKeyStat struct {
	endpoint  string // already redacted at write time
	model     string
	consulted int64 // requests that actually reached the gate carrying pictures
	attached  int64 // PICTURES whose pixels went on the wire
	withheld  int64 // PICTURES withheld (blind model, oversized, unreadable…)
	// attachedLogged records that the "first direct send" line was already emitted,
	// so the once-per-key evidence is not repeated; attachDecisions drives the
	// every-10th summary.
	attachedLogged  bool
	attachDecisions int64
}

var visionStats = struct {
	sync.Mutex
	m               map[string]*visionKeyStat
	turnsWithImages int64 // requests that carried pictures at all (process lifetime)
	totalAttached   int64
	totalWithheld   int64
}{m: map[string]*visionKeyStat{}}

// visionStatLocked returns the stat for key, creating it on first use. Caller holds
// the mutex. cfg supplies the redacted endpoint/model once, at creation.
func visionStatLocked(key string, cfg Config) *visionKeyStat {
	if st, ok := visionStats.m[key]; ok {
		// A key can be re-created by a host that repoints a profile in place; keep
		// the recorded labels in step without discarding the counters.
		if st.endpoint == "" {
			st.endpoint = redactVisionEndpoint(cfg.BaseURL)
		}
		if st.model == "" {
			st.model = cfg.Model
		}
		return st
	}
	st := &visionKeyStat{endpoint: redactVisionEndpoint(cfg.BaseURL), model: cfg.Model}
	visionStats.m[key] = st
	return st
}

// recordVisionConsulted marks that one request reached the vision gate carrying
// pictures. Called from applyTurnImages only after the turn-scope gate matched, so a
// summarizer request that never named a picture does not inflate the count.
func recordVisionConsulted(cfg Config) {
	visionStats.Lock()
	defer visionStats.Unlock()
	visionStatLocked(VisionKey(cfg), cfg).consulted++
	visionStats.turnsWithImages++
}

// recordVisionAttached books n delivered pictures and reports whether this decision
// should be LOGGED: the first delivery for a key always is (that is R377's "prove it
// worked"), then every 10th one (ongoing evidence without flooding a long chat).
func recordVisionAttached(cfg Config, n int) bool {
	visionStats.Lock()
	defer visionStats.Unlock()
	st := visionStatLocked(VisionKey(cfg), cfg)
	st.attached += int64(n)
	st.attachDecisions++
	visionStats.totalAttached += int64(n)
	if !st.attachedLogged {
		st.attachedLogged = true
		return true
	}
	return st.attachDecisions%10 == 0
}

// recordVisionWithheld books n withheld pictures. It always returns true: a withheld
// picture is "the model did not receive it", and an operator who cannot see that on
// every occurrence is exactly where R377 found the gap.
func recordVisionWithheld(cfg Config, n int) bool {
	if n <= 0 {
		return false
	}
	visionStats.Lock()
	defer visionStats.Unlock()
	visionStatLocked(VisionKey(cfg), cfg).withheld += int64(n)
	visionStats.totalWithheld += int64(n)
	return true
}

// visionStatSetState mirrors a verdict into the stats table. Called from setVision so
// the health view never has to take two locks.
func visionStatSetState(key string, s VisionState) {
	visionStats.Lock()
	defer visionStats.Unlock()
	st, ok := visionStats.m[key]
	if !ok {
		return // never consulted yet: a verdict with no traffic needs no row
	}
	if s == VisionUnsupported {
		// A downgrade invalidates the "proved it works" evidence: if this model is
		// later re-marked supported (F379's recovery path), the next delivery is
		// worth logging again.
		st.attachedLogged = false
	}
}

// VisionModelStat is one row of the health view: what this process knows about one
// (endpoint, model) pair and what it has actually delivered. Endpoint is redacted.
type VisionModelStat struct {
	Endpoint string      `json:"endpoint"`
	Model    string      `json:"model"`
	State    VisionState `json:"state"`
	Requests int64       `json:"requests"`
	Attached int64       `json:"attached"`
	Withheld int64       `json:"withheld"`
}

// VisionSnapshot returns the registry as of now: the learned states joined with the
// counters, ordered deterministically. Pure memory — safe for an anonymous endpoint.
func VisionSnapshot() []VisionModelStat {
	// Two separate short critical sections rather than nested locks: the registry is
	// the source of truth for STATE, the stats table for COUNTERS.
	states := map[string]VisionState{}
	visionRegistry.RLock()
	for k, v := range visionRegistry.m {
		states[k] = v
	}
	visionRegistry.RUnlock()

	visionStats.Lock()
	rows := make([]VisionModelStat, 0, len(visionStats.m))
	for k, st := range visionStats.m {
		s, ok := states[k]
		if !ok {
			s = VisionUnknown
		}
		rows = append(rows, VisionModelStat{
			Endpoint: st.endpoint,
			Model:    st.model,
			State:    s,
			Requests: st.consulted,
			Attached: st.attached,
			Withheld: st.withheld,
		})
	}
	for k, s := range states {
		if _, ok := visionStats.m[k]; ok {
			continue
		}
		// A verdict recorded without traffic (a test, or a host marking a model by
		// hand) still belongs in the view: hiding it would make the table a lie.
		basURL, model, _ := strings.Cut(k, "|")
		rows = append(rows, VisionModelStat{Endpoint: redactVisionEndpoint(basURL), Model: model, State: s})
	}
	visionStats.Unlock()

	sort.Slice(rows, func(i, j int) bool {
		if rows[i].Endpoint != rows[j].Endpoint {
			return rows[i].Endpoint < rows[j].Endpoint
		}
		return rows[i].Model < rows[j].Model
	})
	return rows
}

// VisionHealthFields builds the /api/health "vision" object. Shaped like the spool
// and disk objects already there: counts first (machine-readable), then the per-model
// rows so an operator can answer "is the ACTIVE profile supported, and how many
// pictures did it actually take".
//
// Reads memory only — it must never touch the filesystem or the network, because
// /api/health is polled by the update card and by external monitors.
func VisionHealthFields() map[string]any {
	rows := VisionSnapshot()
	counts := map[string]int{"known": 0, "supported": 0, "unsupported": 0, "unknown": 0}
	out := make([]map[string]any, 0, len(rows))
	for _, r := range rows {
		counts[string(r.State)]++
		if r.State != VisionUnknown {
			counts["known"]++
		}
		out = append(out, map[string]any{
			"endpoint": r.Endpoint,
			"model":    r.Model,
			"state":    string(r.State),
			"requests": r.Requests,
			"attached": r.Attached,
			"withheld": r.Withheld,
		})
	}
	visionStats.Lock()
	turns, attached, withheld := visionStats.turnsWithImages, visionStats.totalAttached, visionStats.totalWithheld
	visionStats.Unlock()

	return map[string]any{
		"known":       counts["known"],
		"supported":   counts["supported"],
		"unsupported": counts["unsupported"],
		"unknown":     counts["unknown"],
		// Process-lifetime totals: the "did direct send ever work HERE" answer.
		"turns_with_images": turns,
		"attached":          attached,
		"withheld":          withheld,
		"models":            out,
	}
}

// ResetVisionStats clears the counters (tests). The learned verdicts live in
// visionRegistry and are reset by ResetVisionState — deliberately a separate call so
// this observability layer needs no change to a function outside its write domain.
func ResetVisionStats() {
	visionStats.Lock()
	defer visionStats.Unlock()
	visionStats.m = map[string]*visionKeyStat{}
	visionStats.turnsWithImages = 0
	visionStats.totalAttached = 0
	visionStats.totalWithheld = 0
}

// visionTransitionLine is the log line for a verdict change. A transition is the one
// event that MUST be visible: it is what turns "images stopped arriving" into "this
// model was downgraded at 14:07".
func visionTransitionLine(key string, prev, next VisionState) {
	endpoint, model, hasSep := strings.Cut(key, "|")
	redactedEndpoint := redactVisionEndpoint(endpoint)
	redactedKey := redactedEndpoint
	if hasSep {
		redactedKey = redactedEndpoint + "|" + model
	}
	if prev == "" {
		prev = VisionUnknown
	}
	detail := ""
	if next == VisionUnsupported {
		detail = " —— 图片将不再发给该模型，改由路径+换模型提示替代"
	} else if next == VisionSupported {
		detail = " —— 带像素的请求已被接受，后续图片照常直传"
	}
	log.Printf("[vision] 能力登记变更：%s（模型=%s 端点=%s）%s → %s%s",
		redactedKey, model, redactedEndpoint, prev, next, detail)
}

// visionLogAttached emits the "direct send worked" line.
func visionLogAttached(scope VisionScope, cfg Config, n, skipped int) {
	suffix := ""
	if skipped > 0 {
		suffix = fmt.Sprintf("，另有 %d 张未随消息送出", skipped)
	}
	log.Printf("[vision] %s 直传 %d 张图（模型=%s 端点=%s 状态=%s）%s",
		scope.label(), n, cfg.Model, redactVisionEndpoint(cfg.BaseURL), VisionStateOf(VisionKey(cfg)), suffix)
}

// visionLogWithheld emits the "pixels were withheld, and why" line.
func visionLogWithheld(scope VisionScope, cfg Config, n int, state VisionState, reason string) {
	log.Printf("[vision] %s 扣留 %d 张图（模型=%s 端点=%s 状态=%s，模型看不到像素；%s）",
		scope.label(), n, cfg.Model, redactVisionEndpoint(cfg.BaseURL), state, reason)
}

// visionLogProbe emits the "a decayed verdict is being re-probed" line. F379.
//
// It is the ONLY externally visible evidence that the decay fired. Without it, the
// first image turn after a day of silence would look like a spontaneous 400 from a
// model the operator believed was deliberately disabled — an unexplainable event in
// exactly the place this file exists to keep explainable.
func visionLogProbe(scope VisionScope, cfg Config) {
	log.Printf("[vision] %s 复测视觉能力（模型=%s 端点=%s，上次判定已超过 %v，本次重新带图试一次；%v 内其余请求沿用扣留）",
		scope.label(), cfg.Model, redactVisionEndpoint(cfg.BaseURL), visionDecayTTL.Round(time.Hour), visionProbeWindow)
}

// visionSubjectRe / visionRejectRe are the same two-part test
// agent/terminalreason.go's visionSupportHint uses: a marker naming image content
// AND a marker saying the model does not take it. Keying on one part alone is what
// makes the test unsafe in both directions.
//
// F379 (R376 R1) — the original pair was wrong in BOTH directions, and both came
// from one design error: `content type`/`image type` were treated as evidence
// that the message talks about images. They are FORMAT words, not modality words.
//
//	False positive: subject held `content type`/`image type` while reject held
//	  `invalid content type`/`unsupported` — the same phrase as a substring of
//	  itself — so one sentence satisfied both halves. Measured:
//	  `status 400: invalid content type for tool_result block` was classified as a
//	  vision refusal although it is a tool_result FORMAT error with no image in it.
//	  Consequence: an unrelated 400 permanently blinded a model that can see.
//
//	False negative (worse, and missed by R376): because subject was a
//	  PRECONDITION, the most typical refusal wordings never matched it at all.
//	  `image not supported` and `this model does not support images` contain none
//	  of image_url / input_image / image content / image type / content type, so
//	  subject=false and neither was ever classified. Consequence: a real vision
//	  refusal looked like an unknown error, so unsupported was NEVER learned and
//	  every image turn burned another 400 while the user never got told to switch
//	  models.
//
// The fix is structural, not a longer word list:
//
//  1. FORMAT words (`content type`, `image type`) are removed from BOTH patterns.
//     "One sentence satisfies both halves" is therefore impossible by
//     construction, not merely filtered afterwards by a blacklist.
//  2. subject now holds MODALITY nouns only (image_url / input_image / image
//     content / image block / image input / image token / image(s) / vision /
//     visual / multimodal / 图像 / 图片 / 视觉 / 多模态). `does not support
//     images` matches, so the false negative is gone.
//  3. reject still has to co-occur with a modality word — otherwise `unsupported
//     content type` would qualify again — but the two vocabularies no longer
//     overlap. TestF379CriteriaVocabularyIsDisjoint pins that.
//  4. Two extra exclusions, both biased toward "rather miss than misfire":
//     generation/output wording (`image generation is not supported` is about
//     making pictures, not seeing them) and the weak-subject case in a tool
//     context (`tool_result: field "image" is not supported`, where bare `image`
//     is a parameter name). Strong subjects (`image content`, `vision`) are
//     still refusals even inside tool_result.
//
// The copy lives in this package because the LLM layer must decide for itself
// before a turn dies: the host layer's classifier only explains a failure after the
// fact. Both read the same provider wording, so they cannot disagree about what a
// vision refusal looks like.
var (
	// visionStrongSubjectRe — unambiguous modality nouns. A refusal next to one of
	// these is a vision refusal regardless of context, including inside tool_result.
	visionStrongSubjectRe = regexp.MustCompile(`(?i)(image_url|input_image|image[_ ]?(content|input|block|token|support)s?|multimodal|multi-modal|\bvision\b|\bvisual\b|图像|图片|视觉|多模态)`)
	// visionWeakSubjectRe — bare `image(s)`. Matches real refusals such as
	// "image not supported", but can also be a tool parameter name, so a format
	// context (below) downgrades it.
	visionWeakSubjectRe = regexp.MustCompile(`(?i)(\bimages?\b|\bimg\b)`)
	// visionSubjectRe is the union: "does this text talk about image/vision input
	// at all". Kept as one pattern so callers and the disjointness test read the
	// same definition.
	visionSubjectRe = regexp.MustCompile(`(?i)(image_url|input_image|image[_ ]?(content|input|block|token|support)s?|multimodal|multi-modal|\bvision\b|\bvisual\b|\bimages?\b|\bimg\b|图像|图片|视觉|多模态)`)
	// visionRejectRe — the denial. Deliberately does NOT contain `content type`.
	visionRejectRe = regexp.MustCompile(`(?i)(only supported by certain models|not supported|unsupported|does not support|doesn't support|not capable|cannot accept|不支持|不可用)`)
	// visionFormatContextRe — format/tool framing that makes a WEAK subject mean
	// "a field named image", not "image input". Only consulted for weak subjects.
	visionFormatContextRe = regexp.MustCompile(`(?i)(tool_result|tool_use|tool call|for tool|block type|text/plain|application/json|text/event-stream)`)
	// visionOutputOnlyRe — the model can't MAKE pictures (generation/output) versus
	// can't SEE them. ARTEX only ever asks the latter, so treating the former as a
	// vision refusal would permanently blind a model for no reason.
	visionOutputOnlyRe = regexp.MustCompile(`(?i)(image[_ ]?(generation|output|edit)|generat(e|ion|ing)|text-to-image|文生图|生成图片|图片生成)`)
)

// visionRefusalStatusOK reports whether a status can represent a vision refusal.
// A 401/403/429/5xx whose body happens to mention images is an auth/quota/transport
// problem, and downgrading the model on it would disable a working multimodal
// profile for the rest of the process's life.
func visionRefusalStatusOK(code int) bool {
	switch code {
	case 400, 404, 422: // 404: the gateway says this model has no image input at all
		return true
	case 0: // provider-shaped error with no status: the text is all the evidence there is
		return true
	}
	return false
}

// IsVisionRefusal reports whether err is a provider refusing image content, as
// opposed to a broken picture, an oversized payload, an auth failure or a transient
// transport error.
//
// Kept narrow on purpose: the ONLY consequence of a true answer is
// MarkVisionUnsupported, which stops pixels reaching that model until the process
// restarts. A false positive therefore silently degrades a working model, so every
// ambiguity resolves to false.
func IsVisionRefusal(err error) bool {
	if err == nil {
		return false
	}
	// A payload-size refusal is repairable, not a capability fact: the caller can
	// shrink the image and the model may accept a smaller one. These are checked
	// first, before the subject/reject markers, so that a 400 reading "request too
	// large for image content" cannot be promoted. permanent.go draws the same line
	// for its own classifier.
	s := strings.ToLower(err.Error())
	for _, marker := range []string{
		"too large", "payload_too_large", "payload too large",
		"maximum context", "context length", "context_length", "too long",
	} {
		if strings.Contains(s, marker) {
			return false
		}
	}
	if !visionRefusalStatusOK(HTTPStatus(err)) {
		return false
	}
	return isVisionRefusalText(s)
}

// isVisionRefusalText is the text-level half of IsVisionRefusal, split out so the
// decay/probe paths can reason about wording without inventing an error first.
//
// F379: reject must co-occur with a modality word (subject), but the two
// vocabularies are disjoint, so a sentence can no longer satisfy both halves by
// accident. See the visionSubjectRe block for the measured FP/FN pairs.
func isVisionRefusalText(s string) bool {
	if !visionRejectRe.MatchString(s) {
		return false
	}
	if visionOutputOnlyRe.MatchString(s) {
		// "image generation is not supported" — the model cannot create pictures.
		// ARTEX never asks it to, and marking it blind would be a pure loss.
		return false
	}
	if visionStrongSubjectRe.MatchString(s) {
		return true
	}
	if !visionWeakSubjectRe.MatchString(s) {
		return false
	}
	// Bare `image` next to tool/format framing is a field name, not image input:
	// `tool_result: field "image" is not supported` must not blind the model.
	return !visionFormatContextRe.MatchString(s)
}

// HasImageContent reports whether msgs carry at least one image block that an
// adapter would actually serialize. It mirrors imagebudget.go's collectImages rule
// (real media type, non-empty payload) so the "did this request carry pixels"
// question is answered the same way the wire build answers it — a turn whose only
// image block is malformed was NOT a proof of vision, and must not mark a model
// supported.
func HasImageContent(msgs []Message) bool {
	var found bool
	walkBlocks(msgs, func(b ContentBlock) bool {
		if b.Type == BlockImage && b.Data != "" && IsValidImageMediaType(b.MediaType) {
			found = true
			return true
		}
		return false
	})
	return found
}

// CountImageContent counts serializable image blocks across msgs (0 = none). Used by
// tests and by a host that wants to report the pixel cost of one turn.
func CountImageContent(msgs []Message) int {
	n := 0
	walkBlocks(msgs, func(b ContentBlock) bool {
		if b.Type == BlockImage && b.Data != "" && IsValidImageMediaType(b.MediaType) {
			n++
		}
		return false
	})
	return n
}

// walkBlocks visits every content block, descending into tool_result content (where
// Read's images live), and stops when visit returns true.
func walkBlocks(msgs []Message, visit func(ContentBlock) bool) {
	var walk func([]ContentBlock) bool
	walk = func(blocks []ContentBlock) bool {
		for _, b := range blocks {
			if visit(b) {
				return true
			}
			if b.Type == BlockToolResult && walk(b.Content) {
				return true
			}
		}
		return false
	}
	for _, m := range msgs {
		if walk(m.Content) {
			return
		}
	}
}
