package agent

import (
	"context"
	"log"
	"strconv"
	"strings"

	"github.com/Autumn-27/artex/sidequestion"
	"github.com/Autumn-27/norma/agentcore"
	"github.com/Autumn-27/norma/harness"
)

// conversationIDFromSession extracts the numeric id from a "conv-<n>" session id.
// A session that does not use the conversation prefix reports ok=false, and so
// does a malformed one: the caller must not silently continue with 0, which used
// to disable side-question capture entirely with no trace ("conv-", "conv-abc",
// "conv-1x", or a value beyond int64 all collapsed to 0).
func conversationIDFromSession(sessionID string) (int64, bool) {
	rest, ok := strings.CutPrefix(sessionID, "conv-")
	if !ok {
		return 0, false
	}
	id, err := strconv.ParseInt(rest, 10, 64)
	if err != nil || id <= 0 {
		log.Printf("[sidequestion] 会话 ID %q 不是合法的 conv-<数字>，本会话的旁路问答捕获已关闭", sessionID)
		return 0, false
	}
	return id, true
}

func attachSideCapture(ctx context.Context, opts *agentcore.Options) context.Context {
	ri := RunInfoFrom(ctx)
	p := sidequestion.Parent{TaskID: ri.TaskID, ExplorationID: ri.ExplorationID, IntentID: ri.IntentID}
	if id, ok := conversationIDFromSession(ri.SessionID); ok {
		p.ConversationID = id
	}
	if p.ConversationID == 0 && (p.TaskID == 0 || p.ExplorationID == 0) {
		return ctx
	}
	ctx, opts.Deps = sidequestion.Attach(ctx, p, opts.Deps, opts.Provider)
	if _, ok := opts.Compactor.(harness.ContextView); ok {
		sidequestion.MarkProjected(ctx)
	}
	return ctx
}
