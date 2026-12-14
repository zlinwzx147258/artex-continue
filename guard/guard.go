// Package guard implements the safety boundary layer (docs §11): an audit log,
// user-configured intercept-rule evaluation, and Observer/G5 failure attribution.
// Every tool call passes through the PreToolUse hook before executing.
// (The RoE authorization-scope mechanism was removed; a replacement may be added
// later.) Destructive/exfil gating is no longer hard-coded here — it lives in the
// DB intercept rules (seeded as ordinary [内置] rules, so users can disable or
// delete them), evaluated via applyIntercept.
package guard

import (
	"context"
	"encoding/json"
	"regexp"
	"sync"
	"time"

	"github.com/Autumn-27/artex/intercept"
	"github.com/Autumn-27/norma/hook"
)

// AuditEntry records one gated tool call.
type AuditEntry struct {
	TS      int64  `json:"ts"`
	Tool    string `json:"tool"`
	Action  string `json:"action"` // allow|block
	Reason  string `json:"reason,omitempty"`
	Command string `json:"command,omitempty"`
}

// toolInterceptor is the unexported contract Guard uses against
// *intercept.Interceptor, keeping unit tests able to exercise cancellation
// boundaries without a PostgreSQL connection while preserving all exported APIs.
type toolInterceptor interface {
	IsToolEnabled(name string) (bool, error)
	Match(toolName string, input []byte) (intercept.Decision, bool, error)
	Judge(ctx context.Context, tool string, arguments json.RawMessage) (intercept.Decision, bool)
	Log(ctx context.Context, convID int64, dec intercept.Decision, toolName string, input []byte, status string)
	HandleAsk(ctx context.Context, convID int64, dec intercept.Decision, toolName string, input []byte) bool
}

// Guard enforces the side-effect policy via agent-core hooks.
type Guard struct {
	mu          sync.Mutex
	audit       []AuditEntry
	attrib      map[string]int // failure attribution counts (Observer / G5)
	reg         *hook.Registry
	interceptor toolInterceptor // optional; nil disables user-configured rules
}

// New creates a Guard without user-configured intercept rules (used for pentest
// tasks where the Interceptor is not yet available).
func New() *Guard { return newGuard(nil) }

// NewWithInterceptor creates a Guard with user-configured intercept rules.
func NewWithInterceptor(ic *intercept.Interceptor) *Guard { return newGuard(ic) }

func newGuard(ic *intercept.Interceptor) *Guard {
	var ti toolInterceptor
	if ic != nil {
		ti = ic
	}
	return newGuardWithInterceptor(ti)
}

func newGuardWithInterceptor(ti toolInterceptor) *Guard {
	g := &Guard{attrib: map[string]int{}, interceptor: ti}
	g.reg = hook.NewRegistry().
		On(hook.PreToolUse, g.preToolUse).
		On(hook.PostToolUse, g.postToolUse)
	return g
}

// Hooks returns the hook registry to attach to an agent session.
func (g *Guard) Hooks() *hook.Registry { return g.reg }

func (g *Guard) preToolUse(ctx context.Context, ev hook.Event) hook.Result {
	// Extract the shell-command surface for the audit log: Bash + the interactive-shell
	// tools (shell_open's command, shell_send's text). Destructive/exfil gating is no
	// longer hard-coded here — it now lives in the DB intercept rules, evaluated by
	// applyIntercept below. Other tools record an empty command.
	var cmd string
	switch ev.ToolName {
	case "Bash", "shell_open":
		var in struct {
			Command string `json:"command"`
		}
		_ = json.Unmarshal(ev.Input, &in)
		cmd = in.Command
	case "shell_send":
		var in struct {
			Text string `json:"text"`
		}
		_ = json.Unmarshal(ev.Input, &in)
		cmd = in.Text
	}
	// audit: the entry is written BELOW, after the decision is known, and carries
	// the final decision. Writing "allow" here unconditionally (before rules were
	// even evaluated) produced a contradictory allow/block pair for every blocked
	// call: this line said allow, then block() appended "block" for the same call.
	return g.applyIntercept(ctx, ev, cmd)
}

// applyIntercept evaluates user-configured intercept rules against the tool call.
// Both rules and the fallback judge receive the complete tool input.
//
// cmd is the shell-command surface already extracted by preToolUse; it is only
// used for the audit entry, which is written here (once, with the final decision).
func (g *Guard) applyIntercept(ctx context.Context, ev hook.Event, cmd string) hook.Result {
	if g.interceptor == nil {
		g.record(ev.ToolName, "allow", "", cmd)
		return hook.Result{}
	}
	// F402 (AX-14): short-circuit cancelled contexts before DB lookups, rule
	// matching, or LLM fallback judging so a cancelled worker is never passed to
	// Judge (whose FailAction defaults to "allow") or persisted as "allowed".
	if ctx.Err() != nil {
		return g.block(ev.ToolName, systemBlockMessage("工作已取消，平台安全管控阻止执行"), cmd)
	}
	// audit: fail closed. IsToolEnabled reports an error when the enabled-tools
	// set cannot be loaded (DB blip / pool exhaustion). Treating that as "tool not
	// enabled" would silently skip rule matching for EVERY tool and disable the
	// intercept system entirely — so an unknown state blocks instead.
	enabled, err := g.interceptor.IsToolEnabled(ev.ToolName)
	if err != nil {
		return g.block(ev.ToolName, systemBlockMessage("拦截规则加载失败，无法确认放行（安全管控保守拦截）"), cmd)
	}
	if !enabled {
		g.record(ev.ToolName, "allow", "", cmd)
		return hook.Result{}
	}
	ctx = intercept.WithCall(ctx, ev.ToolName, ev.Input)
	dec, matched, matchErr := g.interceptor.Match(ev.ToolName, ev.Input)
	if matchErr != nil {
		// audit: Match used to fold a rule-loading failure into "no rule matched",
		// so a DB blip skipped every deny/ask rule and fell through to the judge
		// (or straight to allow when the judge is off). Same fail-closed reasoning
		// as the IsToolEnabled error above.
		return g.block(ev.ToolName, systemBlockMessage("拦截规则加载失败，无法确认放行（安全管控保守拦截）"), cmd)
	}
	if !matched {
		// F402 (AX-14): re-check cancellation right before and right after Judge
		// so neither a pre-cancelled context nor a mid-judge cancellation can
		// fall back to FailAction="allow" and write a bogus "allowed" audit row.
		if ctx.Err() != nil {
			return g.block(ev.ToolName, systemBlockMessage("工作已取消，平台安全管控阻止执行"), cmd)
		}
		// No rule matched. Ask the LLM fallback judge (if enabled); when it is off
		// or unwired, keep current behavior and allow.
		d, judged := g.interceptor.Judge(ctx, ev.ToolName, ev.Input)
		if ctx.Err() != nil {
			return g.block(ev.ToolName, systemBlockMessage("工作已取消，平台安全管控阻止执行"), cmd)
		}
		if !judged {
			g.record(ev.ToolName, "allow", "", cmd)
			return hook.Result{}
		}
		dec = d
	}
	switch dec.Action {
	case "deny":
		// 观测:deny 命中不阻塞审批,直接记一条 denied（历史/任务拦截页可见）。
		g.interceptor.Log(ctx, intercept.ConvIDFromContext(ctx), dec, ev.ToolName, ev.Input, "denied")
		// block() writes the single "block" audit entry carrying the real reason.
		return g.block(ev.ToolName, systemBlockMessage(dec.Message), cmd)
	case "allow":
		// Record explicit rule and model approvals so review details remain auditable.
		g.interceptor.Log(ctx, intercept.ConvIDFromContext(ctx), dec, ev.ToolName, ev.Input, "allowed")
		g.record(ev.ToolName, "allow", dec.Message, cmd)
		return hook.Result{}
	case "ask":
		// If the worker context is already cancelled (task stopped / killed), block
		// immediately without creating a pending record — avoids orphaned DB entries
		// and makes execOne complete fast, reducing the race against drainSynthetic.
		if ctx.Err() != nil {
			return g.block(ev.ToolName, systemBlockMessage("工作已取消，平台安全管控阻止执行"), cmd)
		}
		convID := intercept.ConvIDFromContext(ctx)
		if !g.interceptor.HandleAsk(ctx, convID, dec, ev.ToolName, ev.Input) {
			return g.block(ev.ToolName, systemBlockMessage("人工审批未通过（用户拒绝或审批超时）"), cmd)
		}
		// Approved: record the final "allow" decision, not a pre-decision placeholder.
		g.record(ev.ToolName, "allow", dec.Message, cmd)
		return hook.Result{}
	}
	g.record(ev.ToolName, "allow", "", cmd)
	return hook.Result{}
}

// systemBlockMessage frames an intercept block as an ARTEX platform-governance
// decision so the agent does not mistake it for a target-side defense.
//
// The bare reasons ("禁止执行此工具" / "用户拒绝") read exactly like a WAF/403 on
// the target, so a pentest agent's instinct is to bypass them — rewrite the
// command, swap the payload, re-encode, retry. That is both futile (the platform
// blocks the class of action, not one string) and wrong (it's a policy decision,
// not an obstacle to defeat). This prefix states plainly that the block comes
// from the platform, is not the target's protection, and that the operation is
// forbidden — so the agent pivots to another approach instead of evading it.
// Audit/history rows keep the raw reason (see Interceptor.Log); only the
// model-facing tool_result carries this framing.
func systemBlockMessage(reason string) string {
	return "【ARTEX 平台管控·非目标防御】此调用被平台拦截。" +
		"原因：" + reason + "。此操作被禁止。"
}

var reBlocked = regexp.MustCompile(`(?i)\b(403|forbidden|waf|blocked|rate.?limit|429|captcha|denied)\b`)

// postToolUse is the Observer failure-attribution hook (G5): it classifies tool
// results into blocked / error / ok so the planner can change strategy instead
// of giving up at a WAF.
func (g *Guard) postToolUse(_ context.Context, ev hook.Event) hook.Result {
	if ev.ToolName != "Bash" {
		return hook.Result{}
	}
	class := "ok"
	// audit: "blocked" is only meaningful for a call that actually FAILED.
	// Matching the result text first (as this did) classified any successful
	// command that merely *mentions* a block word as blocked: `grep -rn denied
	// logs/`, a report containing "403", a payload echoing "captcha" all counted
	// as WAF interceptions, so the G5 attribution that tells the planner to
	// change strategy fired on ordinary successful work. A real WAF/403 response
	// is an error result, so gating on ev.IsError keeps that signal and drops the
	// false positives.
	switch {
	case ev.IsError && reBlocked.Match(ev.Result):
		class = "blocked"
	case ev.IsError:
		class = "error"
	}
	g.mu.Lock()
	g.attrib[class]++
	g.mu.Unlock()
	return hook.Result{}
}

// Attributions returns failure-attribution counts (Observer / G5).
func (g *Guard) Attributions() map[string]int {
	g.mu.Lock()
	defer g.mu.Unlock()
	out := make(map[string]int, len(g.attrib))
	for k, v := range g.attrib {
		out[k] = v
	}
	return out
}

func (g *Guard) block(tool, reason, cmd string) hook.Result {
	g.record(tool, "block", reason, cmd)
	return hook.Result{Decision: "block", Message: reason}
}

func (g *Guard) record(tool, action, reason, cmd string) {
	g.mu.Lock()
	defer g.mu.Unlock()
	g.audit = append(g.audit, AuditEntry{TS: time.Now().Unix(), Tool: tool, Action: action, Reason: reason, Command: cmd})
	if len(g.audit) > 2000 {
		g.audit = g.audit[len(g.audit)-2000:]
	}
}

// Audit returns a snapshot of recent gated calls (most recent last).
func (g *Guard) Audit() []AuditEntry {
	g.mu.Lock()
	defer g.mu.Unlock()
	out := make([]AuditEntry, len(g.audit))
	copy(out, g.audit)
	return out
}
