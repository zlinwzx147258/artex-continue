package transcript

import (
	"context"

	"github.com/Autumn-27/norma/llm"
)

type ctxKey int

const sessionIDKey ctxKey = 0

// WithSessionID carries the active session id on the context so subagents can
// write their sidechain under the parent session's directory and OpenAI /
// OpenAI Responses providers can derive a sticky prompt_cache_key (F409).
func WithSessionID(ctx context.Context, sessionID string) context.Context {
	ctx = context.WithValue(ctx, sessionIDKey, sessionID)
	if sessionID != "" {
		ctx = llm.WithPromptCacheKey(ctx, sessionID)
	}
	return ctx
}

// SessionIDFrom returns the session id carried on ctx, or "" if none.
func SessionIDFrom(ctx context.Context) string {
	v, _ := ctx.Value(sessionIDKey).(string)
	return v
}
