package llm

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"net/http"
	"strings"
	"sync"
)

// F409: OpenAI Responses API (/v1/responses) and Chat Completions API
// (/v1/chat/completions) accept a top-level `prompt_cache_key` string (<=64
// chars) so multi-replica inference clusters (OpenAI, vLLM, SGLang, proxy
// routers) deterministically route consecutive turns of the same session to the
// same KV-cache replica instead of scattering turns across cold shards.
//
// Some strict OpenAI-compatible gateways reject unknown top-level request
// parameters with HTTP 400/422. Mirroring F370's per-endpoint vision registry,
// promptCacheKeyRegistry remembers endpoints that rejected `prompt_cache_key`
// so a rejection costs at most one transparent fallback retry per process.

type promptCacheKeyCtxKey struct{}

const maxPromptCacheKeyLen = 64

// WithPromptCacheKey attaches a session-derived prompt_cache_key to ctx so
// OpenAI / OpenAI Responses adapters can include it for sticky KV-cache shard
// routing. Empty/whitespace keys are ignored (clearing is not needed).
func WithPromptCacheKey(ctx context.Context, key string) context.Context {
	norm := normalizePromptCacheKey(key)
	if norm == "" {
		return ctx
	}
	return context.WithValue(ctx, promptCacheKeyCtxKey{}, norm)
}

// PromptCacheKeyFrom returns the normalized prompt_cache_key carried on ctx,
// or "" when none is set.
func PromptCacheKeyFrom(ctx context.Context) string {
	if ctx == nil {
		return ""
	}
	v, _ := ctx.Value(promptCacheKeyCtxKey{}).(string)
	return v
}

// normalizePromptCacheKey trims key, restricts it to printable ASCII safe for
// JSON/routing hashes, and caps its length at OpenAI's 64-byte limit while
// preserving uniqueness via a SHA-256 suffix when truncating.
func normalizePromptCacheKey(raw string) string {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return ""
	}
	var b strings.Builder
	b.Grow(len(raw))
	for i := 0; i < len(raw); i++ {
		c := raw[i]
		if c >= 0x21 && c <= 0x7e {
			b.WriteByte(c)
		} else {
			b.WriteByte('_')
		}
	}
	s := b.String()
	if len(s) <= maxPromptCacheKeyLen {
		return s
	}
	sum := sha256.Sum256([]byte(raw))
	suffix := "-" + hex.EncodeToString(sum[:8]) // 17 chars
	return s[:maxPromptCacheKeyLen-len(suffix)] + suffix
}

var promptCacheKeyRegistry = struct {
	sync.RWMutex
	unsupported map[string]bool
}{unsupported: map[string]bool{}}

func promptCacheKeyEndpoint(cfg Config) string {
	return string(cfg.Format) + "|" + cfg.BaseURL + "|" + cfg.Model
}

func promptCacheKeyUnsupported(cfg Config) bool {
	promptCacheKeyRegistry.RLock()
	bad := promptCacheKeyRegistry.unsupported[promptCacheKeyEndpoint(cfg)]
	promptCacheKeyRegistry.RUnlock()
	return bad
}

func markPromptCacheKeyUnsupported(cfg Config) {
	promptCacheKeyRegistry.Lock()
	promptCacheKeyRegistry.unsupported[promptCacheKeyEndpoint(cfg)] = true
	promptCacheKeyRegistry.Unlock()
}

// ResetPromptCacheKeySupport clears the learned prompt_cache_key rejection
// cache. Intended for unit tests.
func ResetPromptCacheKeySupport() {
	promptCacheKeyRegistry.Lock()
	promptCacheKeyRegistry.unsupported = map[string]bool{}
	promptCacheKeyRegistry.Unlock()
}

// resolvePromptCacheKey returns the prompt_cache_key to send for this request,
// or "" when omitted, absent from ctx, or known-unsupported on this endpoint.
func resolvePromptCacheKey(ctx context.Context, cfg Config, omit bool) string {
	if omit || promptCacheKeyUnsupported(cfg) {
		return ""
	}
	return PromptCacheKeyFrom(ctx)
}

// classifyPromptCacheKeyRejection decides whether an HTTP 400/422 error from a
// request carrying `prompt_cache_key` warrants a transparent retry without it.
//
//   - explicit: the error body explicitly names "prompt_cache_key".
//   - maybe:    the error body reports a generic unknown/extra/unsupported
//               parameter without blaming an unrelated field.
func classifyPromptCacheKeyRejection(err error) (explicit, maybe bool) {
	if err == nil {
		return false, false
	}
	status := HTTPStatus(err)
	if status != 400 && status != 422 {
		return false, false
	}
	lower := strings.ToLower(err.Error())
	if strings.Contains(lower, "prompt_cache_key") {
		return true, true
	}
	genericMarkers := []string{
		"unknown parameter",
		"unrecognized request argument",
		"additional properties are not allowed",
		"extra_forbidden",
		"extra inputs are not permitted",
		"unexpected keyword argument",
		"unsupported_parameter",
	}
	matchedGeneric := false
	for _, m := range genericMarkers {
		if strings.Contains(lower, m) {
			matchedGeneric = true
			break
		}
	}
	if !matchedGeneric {
		return false, false
	}
	// Avoid retrying for rejections clearly naming a different known field.
	unrelatedFields := []string{
		"max_tokens", "max_completion_tokens", "max_output_tokens",
		"reasoning_effort", "reasoning", "thinking", "temperature",
		"stream_options", "tools", "messages", "input", "model", "image",
	}
	for _, f := range unrelatedFields {
		if strings.Contains(lower, f) {
			return false, false
		}
	}
	return false, true
}

// sendWithPromptCacheKeyFallback executes doStream and, if a request carrying
// prompt_cache_key is rejected with HTTP 400/422 as an unknown/unsupported
// parameter, rebuilds the body without prompt_cache_key and retries once.
// Returns the winning HTTP response and the body bytes that succeeded (so
// callers with empty-response retry loops reuse the stripped body).
func sendWithPromptCacheKeyFallback(
	ctx context.Context,
	cfg Config,
	url string,
	body []byte,
	sentCacheKey bool,
	rebuildWithoutKey func() ([]byte, error),
	setHeaders func(*http.Request),
	errPrefix string,
) (*http.Response, []byte, error) {
	resp, err := doStream(ctx, cfg, url, body, setHeaders, errPrefix)
	if err == nil || !sentCacheKey {
		return resp, body, err
	}
	explicit, maybe := classifyPromptCacheKeyRejection(err)
	if !explicit && !maybe {
		return nil, body, err
	}
	if explicit {
		markPromptCacheKeyUnsupported(cfg)
	}
	stripped, berr := rebuildWithoutKey()
	if berr != nil {
		return nil, body, err
	}
	resp2, err2 := doStream(ctx, cfg, url, stripped, setHeaders, errPrefix)
	if err2 == nil {
		markPromptCacheKeyUnsupported(cfg)
		return resp2, stripped, nil
	}
	if explicit {
		return nil, stripped, err2
	}
	// Generic 400/422 that still failed without prompt_cache_key: keep the
	// endpoint eligible for prompt_cache_key and return the original error.
	return nil, body, err
}
