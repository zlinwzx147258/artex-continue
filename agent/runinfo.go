package agent

import (
	"context"
	"strings"

	"github.com/Autumn-27/artex/db"
)

// RunInfo identifies WHICH run a tool call belongs to. Tool assembly only receives
// (ctx, agentKey) — the task/exploration ids live in the caller's arguments, not the
// ctx — so anything wired at assembly time (currently the Skill ledger in
// server/assembly.go) has no way to attribute a call to a task. Each run attaches
// its own RunInfo before calling AugmentTools; the wiring closure reads it once and
// captures it, so per-run attribution stays correct without threading parameters
// through the tool layer. Same pattern as TaskClock (see taskclock.go).
//
// Zero value = attribution unknown; every consumer must treat it as optional.
type RunInfo struct {
	TaskID        int64  // task registry id; 0 for non-task runs (chat sessions)
	ExplorationID int64  // exploration id; 0 when unknown
	IntentID      int64  // worker's intent node; 0 for planner/mainagent/chat
	SessionID     string // chat conversation id; empty for task runs
	TaskMode      string // "security" | "general"; empty = "security"
}

// IsGeneralMode reports whether mode selects General Work Mode ("general"),
// case-insensitive and trimmed. Empty or any other value means Security Mode.
func IsGeneralMode(mode string) bool {
	return strings.EqualFold(strings.TrimSpace(mode), db.TaskModeGeneral)
}

func isGeneralMode(mode string) bool { return IsGeneralMode(mode) }

func normalizeAgentMode(mode string) string {
	if IsGeneralMode(mode) {
		return db.TaskModeGeneral
	}
	return db.TaskModeSecurity
}

// AgentKeyForMode maps a base orchestration key ("goals"|"planner"|"worker"|"mainagent")
// to its mode-specific built-in agent key: returns baseKey for "security" (or ""),
// and "general_" + baseKey for "general". Already-prefixed keys are returned unchanged.
func AgentKeyForMode(baseKey, mode string) string {
	baseKey = strings.TrimSpace(baseKey)
	if baseKey == "" || !IsGeneralMode(mode) {
		return baseKey
	}
	if strings.HasPrefix(baseKey, "general_") {
		return baseKey
	}
	return "general_" + baseKey
}

func agentKeyForMode(baseKey, mode string) string { return AgentKeyForMode(baseKey, mode) }

// explorationID reads a store's exploration id, tolerating a nil store (planner and
// worker runs can be driven without one in tests).
func explorationID(ts *db.ExplorationStore) int64 {
	if ts == nil {
		return 0
	}
	return ts.ID()
}

type runInfoKey struct{}

// WithRunInfo attaches run attribution to ctx.
func WithRunInfo(ctx context.Context, ri RunInfo) context.Context {
	return context.WithValue(ctx, runInfoKey{}, ri)
}

// RunInfoFrom reads the RunInfo (zero value if none attached).
func RunInfoFrom(ctx context.Context) RunInfo {
	if v, ok := ctx.Value(runInfoKey{}).(RunInfo); ok {
		return v
	}
	return RunInfo{}
}
