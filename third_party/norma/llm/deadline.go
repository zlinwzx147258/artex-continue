package llm

import (
	"context"
	"errors"
	"fmt"
	"iter"
	"log"
	"os"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/Autumn-27/norma/safego"
)

// F227 · the two-layer call watchdog that replaces F222's single wall clock.
//
// F222 bounded every logical call with ONE wall-clock deadline (default 180s) and
// priced the cost in its own comment: over 24h, 86 successful worker calls took
// longer than 180s and 31 of them carried ≥10k output tokens — real, productive
// generations that the cap simply truncated. The user's judgement of that trade
// is exact:
//
//	「180s 会截断 0.33%（72/21813）的真实长生成，有 LLM 数据接收的时候就不应该判断为超时呀」
//
// "Still receiving data" is the signal the old implementation ignored, and it is
// the ONLY signal that separates the two shapes that both take 300+ seconds:
//
//	645-707s black hole  : connection retried 21× / never speaks → NO data, ever
//	healthy 300s answer  : a token every ~50-100ms, until the last one
//
// A wall clock cannot tell them apart; a *resetting* quiet window can. So the
// budget is split into the three questions that actually differ:
//
//	layer 1  ARTEX_LLM_FIRST_BYTE_TIMEOUT (default 180s)
//	    call start → first real token. Covers the connect-retry arithmetic
//	    (21 × 30s dial + 20 × 0.75s backoff ≈ 645s) AND a provider that accepts
//	    the call and then never speaks. This is the layer that still bounds the
//	    black hole, so F222's benefit is fully retained.
//	layer 2  ARTEX_LLM_IDLE_TIMEOUT (default 120s)
//	    previous real token → next real token. A RESETTING window: every event
//	    that carries payload restarts it, so a stream that keeps producing is
//	    never cut no matter how long it runs. This is the layer F222 lacked, and
//	    the one that makes scenario ② (healthy long generation) survive.
//	layer 3  ARTEX_LLM_CALL_TIMEOUT (default 0 = OFF)
//	    total wall clock, for the one shape neither layer covers: a provider that
//	    dribbles a token every 119s forever and never ends. OFF by default,
//	    because "on by default" is precisely F222's defect.
//
// Production measurement that sets the numbers (24h, llm_usage, status='ok'):
//
//	calls >180s          : 70 of 22,748 (0.31%), 16 of them ≥10k output tokens
//	their throughput     : avg 19.2 out tok/s, 33/69 ≥10 tok/s
//	normal calls' rate   : avg 51.0 out tok/s (10-60s band)
//	slowest per-token gap: 2.74s  (worst of the >180s calls, 189 tok in 518.5s)
//
// So the >180s calls are NOT degenerate stutterers: they run at a third of
// normal speed but continuously. A 120s quiet window is ~44× the worst measured
// gap, which leaves the idle layer with huge headroom while still cutting a real
// stall 45× faster than the first-byte layer would.
const (
	firstByteTimeoutEnv = "ARTEX_LLM_FIRST_BYTE_TIMEOUT"
	idleTimeoutEnv      = "ARTEX_LLM_IDLE_TIMEOUT"
	callTimeoutEnv      = "ARTEX_LLM_CALL_TIMEOUT"
)

const (
	// defaultFirstByteTimeout keeps F222's ceiling for the shape F222 measured:
	// no token at all. 180s still turns 645-707s into 180s.
	defaultFirstByteTimeout = 180 * time.Second
	// defaultIdleTimeout is 44× the worst per-token gap measured in production
	// (2.74s). Large enough that no healthy stream can trip it, small enough that
	// a mid-stream stall is surfaced in 2 minutes rather than 3.
	defaultIdleTimeout = 120 * time.Second
	// defaultCallTimeout is OFF. A total cap is the F222 defect; it is available
	// for the "infinite dribble" shape but must be opted into by an operator who
	// has measured that shape, not inherited by everyone.
	defaultCallTimeout time.Duration = 0
)

// Timeouts is the per-call budget of one logical LLM call, in three independent
// layers. A zero value for a layer disables that layer.
type Timeouts struct {
	// FirstByte bounds "call start → first real token" (retries included).
	FirstByte time.Duration
	// Idle bounds "previous real token → next real token". Resetting.
	Idle time.Duration
	// Total bounds the whole call. Off by default.
	Total time.Duration
}

// any reports whether at least one layer is armed. With no layer armed the
// wrapper is not installed at all, which is the documented revert path.
func (t Timeouts) any() bool { return t.FirstByte > 0 || t.Idle > 0 || t.Total > 0 }

// envWindow reads one layer's window from the environment.
//
// Semantics, chosen so a bad value can never silently weaken the fix in a way
// that looks intentional:
//   - unset              → def (the fix is ON by default; the defect is the default)
//   - "0" / negative     → 0, layer OFF. The explicit, documented revert.
//   - unparseable        → def + a log line (a typo must not disarm the layer)
//
// A plain env read, not a settings row: this is an operational limit on the
// request path, and a wrong value must be revertible by restarting the process
// rather than by editing someone's config.json.
func envWindow(name string, def time.Duration) time.Duration {
	raw := strings.TrimSpace(os.Getenv(name))
	if raw == "" {
		return def
	}
	d, err := time.ParseDuration(raw)
	if err != nil {
		log.Printf("[llm] ignore invalid %s=%q (%v) — using default %v", name, raw, err, def)
		return def
	}
	if d <= 0 {
		// Explicit off. Log it: an operator debugging a stall needs to know the
		// layer was deliberately removed, not merely absent.
		log.Printf("[llm] %s DISABLED by %q", name, raw)
		return 0
	}
	return d
}

// TimeoutsFromEnv resolves all three layers from the environment.
func TimeoutsFromEnv() Timeouts {
	return Timeouts{
		FirstByte: envWindow(firstByteTimeoutEnv, defaultFirstByteTimeout),
		Idle:      envWindow(idleTimeoutEnv, defaultIdleTimeout),
		Total:     envWindow(callTimeoutEnv, defaultCallTimeout),
	}
}

// CallTimeout is layer 3 alone (ARTEX_LLM_CALL_TIMEOUT), kept for callers that
// only care about the total cap. Default is OFF.
func CallTimeout() time.Duration { return envWindow(callTimeoutEnv, defaultCallTimeout) }

// The three abort reasons. Each carries its own knob name so the log and the
// surfaced error are actionable, and each wraps context.DeadlineExceeded so the
// upper layers' `errors.Is(err, context.DeadlineExceeded)` classification keeps
// working exactly as it did under F222's context.WithTimeout.
//
// The wording deliberately avoids every substring IsOverflow and
// IsPermanentRequestError look for (no "too long", no "context length", no
// "maximum context", no "status 4xx"), so a watchdog abort is neither mistaken
// for a prompt-too-long (which would burn a force-compaction) nor for a malformed
// request (which would surface without retry).
// layerErr marks an abort as OURS. Only an error carrying this type is allowed
// to replace the transport error and to fabricate a terminal error on a stream
// that otherwise ended cleanly: a caller cancel that races a clean end must not
// be reported as a watchdog hit (that inversion of cause and symptom is what sent
// F222's operators to the wrong knob).
type layerErr struct{ msg string }

func (e *layerErr) Error() string { return e.msg }

// Unwrap keeps errors.Is(err, context.DeadlineExceeded) true, so every upper
// layer that classified F222's context.WithTimeout expiry keeps working.
func (e *layerErr) Unwrap() error { return context.DeadlineExceeded }

func firstByteReason(d time.Duration) error {
	return &layerErr{fmt.Sprintf("llm: no first token within %v (%s=%v)", d, firstByteTimeoutEnv, d)}
}

func idleReason(d time.Duration) error {
	return &layerErr{fmt.Sprintf("llm: stream idle %v with no new token (%s=%v)", d, idleTimeoutEnv, d)}
}

func totalReason(d time.Duration) error {
	return &layerErr{fmt.Sprintf("llm: per-call deadline %s=%v reached after %v", callTimeoutEnv, d, d)}
}

// ourAbort reports whether ctx was cancelled by one of this call's own layers.
func ourAbort(ctx context.Context) error {
	cause := context.Cause(ctx)
	if cause == nil {
		return nil
	}
	var le *layerErr
	if errors.As(cause, &le) {
		return cause
	}
	return nil
}

// hasContent reports whether ev is evidence that the model is still producing.
//
// This is the whole correctness hinge of the idle layer, so the rule is strict:
// only events that carry payload or start a tool call count as progress.
//
//   - SETextDelta / SEThinkingDelta / SEToolInputJSON / SEThinkingSignature with a
//     non-empty Text → payload bytes. Counted.
//   - SEToolUseStart with an ID or name → the model committed to a tool call.
//     Counted (there are no bytes yet, but it is model progress).
//   - SEMessageStart / SEMessageDelta / SEMessageStop → protocol bookkeeping
//     (usage, stop reason). NOT counted: message_start arrives before the first
//     token, so counting it would end the first-byte phase early and shorten the
//     guard on exactly the long-thinking case that F222's cap was hurting.
//
// Keepalives never reach here at all: the adapters drop non-JSON and unknown SSE
// frames (anthropic.go / openai_responses.go return `StreamEvent{}, false, nil`),
// so a ping cannot mask a stall — which is the right verdict, since a ping is
// transport liveness, not model progress.
func hasContent(ev StreamEvent) bool {
	switch ev.Type {
	case SETextDelta, SEThinkingDelta, SEToolInputJSON, SEThinkingSignature:
		return ev.Text != ""
	case SEToolUseStart:
		return ev.ToolID != "" || ev.ToolName != ""
	}
	return false
}

// stallWatchdog enforces layers 1 and 2 for ONE call.
//
// It is a goroutine with a plain timer, NOT a context deadline: a context
// deadline cannot be reset, and "reset on every token" is the entire point. The
// design keeps the timer single-owner (this goroutine is the only thing that
// creates or stops a timer), so there is no Reset race to get wrong.
//
// progress() is the hot path — a token can arrive 100+ times a second — and it is
// one atomic swap. It wakes the goroutine ONLY when the first token arrives
// (the phase change), so ordinary token flow costs the watchdog nothing. Later
// tokens move the deadline forward implicitly: the goroutine, when it wakes,
// re-reads `last` and re-arms for the remainder instead of firing.
type stallWatchdog struct {
	cancel    context.CancelCauseFunc
	start     time.Time
	firstByte time.Duration
	idle      time.Duration
	last      atomic.Int64  // unix nanos of the last progress event; 0 = none yet
	wake      chan struct{} // buffered 1: phase change (first token)
	stop      chan struct{} // closed once, by close()
	done      chan struct{} // closed on the SPAWN frame in newStallWatchdog (outside the panic barrier), NOT by run(): observability for leak tests
	stopped   sync.Once
}

// watchdogPanicHook is a TEST-ONLY seam for the F228/R235 追加1 barrier proof.
//
// It is nil in production, so the cost is one nil comparison per watchdog spawn (one
// per logical call) and the behaviour is byte-identical. The barrier it exercises
// cannot otherwise be tested: run() has no panic-able input, and asserting "a panic
// in this goroutine does not kill the process" requires actually raising one inside
// the guarded frame. Not exported, so no host can arm it by accident.
var watchdogPanicHook func()

func newStallWatchdog(cancel context.CancelCauseFunc, t Timeouts) *stallWatchdog {
	w := &stallWatchdog{
		cancel:    cancel,
		start:     time.Now(),
		firstByte: t.FirstByte,
		idle:      t.Idle,
		wake:      make(chan struct{}, 1),
		stop:      make(chan struct{}),
		done:      make(chan struct{}),
	}
	// F228/R235 追加1: the spawn goes through safego, and `done` is closed by a defer
	// that is registered OUTSIDE the barrier.
	//
	// Why the barrier: an unrecovered panic in any goroutine is process-fatal in Go,
	// and this goroutine is one-per-logical-call, so a panic here would take down the
	// whole host (every task in it) rather than one call. run() only does Load /
	// NewTimer / select / cancel, so the panic surface is narrow — but "narrow" is a
	// property of today's code, not a guarantee, and it was the one norma spawn
	// without a barrier (R235: 29 spawns, 28 guarded, this was the 29th).
	//
	// Why the close is outside safego: safego.Go recovers the panic and returns
	// NORMALLY, so a `defer close(w.done)` INSIDE run() is skipped on the panic path
	// (the panic unwinds run's own frame before safego's recover sees it). Any waiter
	// on w.done — the leak tests, and any future shutdown join — would then block
	// forever on a goroutine that is already dead. Registering the close here, on the
	// spawn frame that is not unwound, makes it unconditional: normal return, panic,
	// or safego itself misbehaving.
	safego.Go("llm-stall-watchdog", func() {
		defer close(w.done)
		if watchdogPanicHook != nil {
			watchdogPanicHook()
		}
		w.run()
	})
	return w
}

// progress records one delivered event. Non-content events are ignored on
// purpose (see hasContent).
func (w *stallWatchdog) progress(ev StreamEvent) {
	if !hasContent(ev) {
		return
	}
	if w.last.Swap(time.Now().UnixNano()) == 0 {
		// First real token: leave the first-byte phase. Tell the goroutine so it
		// re-arms on the idle window instead of waiting out the first-byte timer.
		select {
		case w.wake <- struct{}{}:
		default:
		}
	}
}

func (w *stallWatchdog) close() { w.stopped.Do(func() { close(w.stop) }) }

// window returns the deadline currently in force and the reason to report if it
// expires. armed is false when no layer is active (nothing to wait for).
func (w *stallWatchdog) window() (deadline time.Time, reason error, armed bool) {
	last := w.last.Load()
	switch {
	case last == 0:
		// Layer 1: no token yet.
		if w.firstByte <= 0 {
			return time.Time{}, nil, false
		}
		return w.start.Add(w.firstByte), firstByteReason(w.firstByte), true
	case w.idle > 0:
		// Layer 2: resetting window measured from the LAST token.
		return time.Unix(0, last).Add(w.idle), idleReason(w.idle), true
	default:
		return time.Time{}, nil, false
	}
}

func (w *stallWatchdog) run() {
	// F228/R235 追加1: `close(w.done)` is NOT here. It is registered on the spawn
	// frame in newStallWatchdog, outside the panic barrier, because a defer inside
	// this function is skipped when a panic unwinds the frame — and a waiter on
	// done would then block forever. Closing it in both places would panic on the
	// double close, so this is the single owner.
	for {
		deadline, reason, armed := w.window()
		if !armed {
			// Nothing armed: only a phase change (first token, which arms layer 2)
			// or teardown can matter now.
			select {
			case <-w.wake:
				continue
			case <-w.stop:
				return
			}
		}
		wait := time.Until(deadline)
		if wait <= 0 {
			// Re-checked against the CURRENT `last`: if a token arrived since the
			// window was computed, window() would have returned a later deadline
			// and we would not be here. Firing is therefore never based on a stale
			// reading, which is what makes the reset exact.
			w.cancel(reason)
			return
		}
		t := time.NewTimer(wait)
		select {
		case <-t.C:
			// Loop and re-evaluate: progress may have moved the deadline.
		case <-w.wake:
			t.Stop()
		case <-w.stop:
			t.Stop()
			return
		}
	}
}

// deadlineProvider applies the layered budget to every logical call.
type deadlineProvider struct {
	inner Provider
	lim   Timeouts
}

// WithTimeouts wraps a Provider with the layered watchdog. A Timeouts with no
// layer armed returns the provider unchanged (the documented off switch).
func WithTimeouts(p Provider, t Timeouts) Provider {
	if p == nil || !t.any() {
		return p
	}
	return &deadlineProvider{inner: p, lim: t}
}

// WithDeadline wraps a Provider so each call is bounded by one total wall clock.
// Kept for callers (and F222's tests) that want layer 3 alone; the product wiring
// uses WithTimeouts(TimeoutsFromEnv()) instead, where layer 3 is off by default.
func WithDeadline(p Provider, d time.Duration) Provider {
	if p == nil || d <= 0 {
		return p
	}
	return &deadlineProvider{inner: p, lim: Timeouts{Total: d}}
}

// abortErr turns a cancelled call into an error that names the knob that fired.
// The cause carries its own wording (see the three reason builders), so this is
// only a wrapper. A parent cancellation that is not ours (the caller cancelled,
// or an upstream deadline) keeps its own cause and is NOT relabelled as a
// watchdog hit — F222 relabelled every cancellation with the deadline text,
// which told an operator the budget fired when in fact the caller had given up.
func (p *deadlineProvider) abortErr(ctx context.Context, err error) error {
	if cause := ourAbort(ctx); cause != nil {
		// One of our layers fired. Its cause already names the knob, the value and
		// the shape of the failure; returning it directly avoids the duplicated
		// wording F222 produced ("...deadline... : ...deadline...").
		//
		// It also REPLACES the transport error on purpose: when a watchdog fires,
		// the adapter's read error is always a downstream symptom of our own
		// cancellation ("context canceled", "use of closed connection"), which
		// would read as a provider fault and send recovery down the wrong path.
		return cause
	}
	// Not our abort (a caller cancel, an upstream deadline, a transport failure):
	// keep the error the layer below produced rather than relabelling it.
	if err != nil {
		return err
	}
	return ctx.Err()
}

// callCtx builds the per-call context: layer 3 as a real deadline (a total cap
// needs no resetting), plus the cancel handle the watchdog uses for layers 1-2.
func (p *deadlineProvider) callCtx(parent context.Context) (context.Context, func(), context.CancelCauseFunc) {
	if p.lim.Total > 0 {
		var stopTotal context.CancelFunc
		parent, stopTotal = context.WithTimeoutCause(parent, p.lim.Total, totalReason(p.lim.Total))
		ctx, cancel := context.WithCancelCause(parent)
		return ctx, func() { cancel(nil); stopTotal() }, cancel
	}
	ctx, cancel := context.WithCancelCause(parent)
	return ctx, func() { cancel(nil) }, cancel
}

func (p *deadlineProvider) Stream(ctx context.Context, req CompletionRequest) iter.Seq2[StreamEvent, error] {
	return func(yield func(StreamEvent, error) bool) {
		callCtx, release, cancel := p.callCtx(ctx)
		defer release()

		var w *stallWatchdog
		if p.lim.FirstByte > 0 || p.lim.Idle > 0 {
			w = newStallWatchdog(cancel, p.lim)
			defer w.close()
		}

		for ev, err := range p.inner.Stream(callCtx, req) {
			if w != nil && err == nil {
				w.progress(ev)
			}
			if err != nil && callCtx.Err() != nil {
				err = p.abortErr(callCtx, err)
			}
			if !yield(ev, err) {
				return
			}
			if err != nil {
				return
			}
		}
		// A stream that ends without an error but after a layer fired is still an
		// abort: the consumer must not treat a truncated answer as final. Gated on
		// ourAbort, so an ordinary caller cancel that happens to race a clean end
		// does not turn a complete answer into an error.
		if cause := ourAbort(callCtx); cause != nil {
			yield(StreamEvent{}, cause)
		}
	}
}

// Complete applies the same budget to a non-streaming call. There are no
// intermediate events there — nothing is delivered until the whole body is read —
// so layer 1 ("no data yet") legitimately spans the entire call, and layer 2
// cannot apply: a non-streaming response carries no token-level progress signal.
// Layer 3 still applies when an operator enables it.
func (p *deadlineProvider) Complete(ctx context.Context, req CompletionRequest) (Message, string, Usage, error) {
	callCtx, release, cancel := p.callCtx(ctx)
	defer release()
	_ = cancel // no watchdog: layers 1-2 are stream-shaped

	if p.lim.FirstByte > 0 {
		var stop context.CancelFunc
		callCtx, stop = context.WithTimeoutCause(callCtx, p.lim.FirstByte, firstByteReason(p.lim.FirstByte))
		defer stop()
	}
	msg, stopReason, usage, err := p.inner.Complete(callCtx, req)
	if cause := ourAbort(callCtx); cause != nil {
		return Message{}, "", Usage{}, cause
	}
	return msg, stopReason, usage, err
}
