// Package agent wires real LLM-driven planner and work agents (on top of the
// agent-core SDK) to the dual SQLite graph. See docs/ARTEX-架构设计.md
// §4.3 (planner) and §4.4 (work agent).
//
// Provider configuration is read from the environment so the system runs with
// any Anthropic- or OpenAI-format endpoint. If no key is configured, FromEnv
// returns ok=false and the exploration engine stays idle (an LLM is required).
package agent

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	"os"
	"regexp"
	"strings"
	"time"

	"github.com/Autumn-27/artex/llmrec"
	"github.com/Autumn-27/artex/traffic"
	"github.com/Autumn-27/norma/agentcore"
	"github.com/Autumn-27/norma/compaction"
	"github.com/Autumn-27/norma/llm"
	acperm "github.com/Autumn-27/norma/permission"
	"github.com/Autumn-27/norma/safedial"
	"github.com/Autumn-27/norma/transcript"
)

// Config describes the LLM backend resolved from the environment.
type Config struct {
	Format  llm.Format
	BaseURL string
	APIKey  string
	Model   string
	// Proxy routes all LLM requests through the given proxy URL
	// (http/https/socks5/socks5h, optionally with user:pass@ credentials). Empty
	// or "direct" means strict direct — it does NOT fall back to the standard
	// *_PROXY environment variables.
	Proxy string
	// NoProxy carries optional extra NO_PROXY entries honored when Proxy is
	// active. Loopback hosts (127.0.0.1, localhost, ::1) are always bypassed
	// automatically so local LLM gateways never route through an egress proxy.
	NoProxy string
	// RatePerSecond / RatePerMinute cap the shared request rate across ALL agents
	// using the provider (0 = that window unlimited).
	RatePerSecond float64
	RatePerMinute float64
	// ContextWindowK is the model's context window in K tokens (user-configured),
	// used to size compaction thresholds. 0 = default; see CompactionWindow.
	ContextWindowK int
	// ThinkingType 独立控制思考「开关」字段(thinking.type):
	//   "" = 不发送(默认,兼容不支持该字段的模型); "disabled" = 显式关闭;
	//   "enabled" = 开启. 与 ReasoningEffort 完全解耦——有些接口没有 thinking 字段、
	//   只靠强度参数就能激活思考,故两者可各自单独设置.
	ThinkingType string
	// ReasoningEffort 独立控制思考「强度」字段:
	//   "" = 不发送(默认); "low"/"medium"/"high"/"xhigh"/"max" = 对应强度.
	//   OpenAI 映射为顶层 reasoning_effort;Anthropic 映射为 output_config.effort.
	ReasoningEffort string
	// Stream 控制该 profile 是否使用流式(SSE)接口。true(默认)= 流式;false = 真·
	// 非流式(发 stream:false,一次性拿完整 JSON,走 Provider.Complete)。非流式可绕开
	// 某些网关糟糕的 SSE 实现(空帧、思考字段丢帧),代价是失去运行中的实时进度/实时
	// token 计数。映射为 agentcore.Options.NonStreaming = !Stream。
	Stream bool
	// MaxTokens 是单次回复的输出上限(token)。0 = 不发送该字段,由服务端默认值决定
	// (历史行为)。与 ContextWindowK 不同:后者是模型总容量,只在本地用来算压缩阈值,
	// 不出现在请求里;本值随每次请求发出。映射为 agentcore.Options.MaxTokens。
	MaxTokens int
	// MaxTokensField 选择 MaxTokens 用哪个请求字段名,仅对 format=openai 生效:
	//   "" = max_tokens(默认); "max_completion_tokens" = 新字段。
	// OpenAI 推理模型(o 系列/GPT-5)只认后者,收到 max_tokens 会直接报
	// unsupported_parameter;而多数兼容网关只认前者,故不做自动推断,交由用户按端点选。
	MaxTokensField string
	// SessionHeaderKey,非空时,让每次 LLM 请求带上一个自定义 HTTP 头,头名为该值、
	// 头值为【当前会话的 session id】(chat 会话=conv-<id>,worker=exp<x>-worker-i<intent>
	// 等,见 WorkerSessionID)。用于某些按 session-id 头做提示缓存/粘性路由的网关。
	// 空 = 不发送。值由 transcript.WithSessionID 挂在请求 context 上,由 RoundTripper
	// 读取填入,因此同一共享 provider 也能按会话发出不同的头值。
	SessionHeaderKey string
	// Retry 是该配置解析后的重试参数(profile 覆盖 → 全局策略 → 内置默认,由
	// server 侧解析)。三层的含义见 RetryConfig;零值 = 完全沿用内置默认。
	Retry RetryConfig
}

// RetryConfig 是随一个 LLM 配置走的重试参数。每层的「次数」统一语义:
// 0 = 用内置默认次数;负数 = 关闭该层重试;>0 = 用该值。每层的「间隔」:
// 0 = 用该层原本的指数退避;>0 = 改用这个固定间隔。
type RetryConfig struct {
	// ConnectAttempts/ConnectInterval:SDK 建连重试(连接重置/超时/429/5xx,流开始前),
	// 直接映射为 llm.Config.MaxRetries / RetryInterval。默认 3 次、0.5s 起指数(封顶 8s)。
	ConnectAttempts int
	ConnectInterval time.Duration
	// EmptyAttempts/EmptyInterval:SDK 空响应重试(完成但无 content block,仅 openai
	// 格式),映射为 llm.Config.EmptyResponseRetries / EmptyResponseInterval。
	// 默认 2 次、同一条指数梯度。
	EmptyAttempts int
	EmptyInterval time.Duration
	// StreamAttempts/StreamInterval:同 provider 安全窗口重试——本项目在 SDK 之上补的
	// 一层,只在「还没向调用方交付任何输出」时重放断流/过载/流内 429。SDK 看不到它,
	// 由 server/task_llm.go 消费。默认 2 次、0.5s 起指数(封顶 4s)。
	StreamAttempts int
	StreamInterval time.Duration
}

// compaction window resolution bounds (in K tokens). Below the floor the
// threshold math (window − summary reserve − buffer) would go non-positive and
// compaction would fire every turn; above the cap it would never fire.
const (
	defaultWindowK = 200  // unset → assume a 200K window (Claude default)
	minWindowK     = 32   // floor so effectiveWindow stays comfortably positive
	maxWindowK     = 1000 // cap at 1M tokens (user request)
)

// CompactionWindow returns the model context window in TOKENS for compaction
// thresholds, resolved from the user-configured size (ContextWindowK). 0/unset →
// a 200K default; otherwise clamped to [32K, 1M] so compaction stays effective.
func (c Config) CompactionWindow() int {
	k := c.ContextWindowK
	if k <= 0 {
		k = defaultWindowK
	}
	if k < minWindowK {
		k = minWindowK
	}
	if k > maxWindowK {
		k = maxWindowK
	}
	return k * 1000
}

// compactionConfig builds the agent-core compaction config for a context window
// in tokens. agentcore.NewSession wires the summarizer (same provider) when this
// is set on Options.Compaction.
func compactionConfig(windowTokens int) *compaction.Config {
	if windowTokens <= 0 {
		windowTokens = defaultWindowK * 1000
	}
	return &compaction.Config{ContextWindow: windowTokens}
}

// FromEnv resolves the LLM provider config:
//
//	ARTEX_LLM_PROVIDER = anthropic|openai (default: inferred from keys)
//	ARTEX_LLM_MODEL    = model id        (default: per provider)
//	ARTEX_LLM_BASE_URL = endpoint        (optional)
//	ARTEX_LLM_PROXY    = proxy URL        (optional; http/https/socks5)
//	ANTHROPIC_API_KEY / OPENAI_API_KEY         = credentials
func FromEnv() (Config, bool) {
	prov := os.Getenv("ARTEX_LLM_PROVIDER")
	anthKey := os.Getenv("ANTHROPIC_API_KEY")
	oaiKey := os.Getenv("OPENAI_API_KEY")

	if prov == "" {
		switch {
		case anthKey != "":
			prov = "anthropic"
		case oaiKey != "":
			prov = "openai"
		default:
			return Config{}, false
		}
	}

	c := Config{
		BaseURL: os.Getenv("ARTEX_LLM_BASE_URL"),
		Model:   os.Getenv("ARTEX_LLM_MODEL"),
		Proxy:   strings.TrimSpace(os.Getenv("ARTEX_LLM_PROXY")),
		// 默认流式;ARTEX_LLM_STREAM=false/0/off 显式关闭走非流式。
		Stream: !isFalsy(os.Getenv("ARTEX_LLM_STREAM")),
	}
	switch prov {
	case "openai":
		c.Format = llm.FormatOpenAI
		c.APIKey = oaiKey
		if c.Model == "" {
			c.Model = "gpt-4o"
		}
	case "openai-responses":
		c.Format = llm.FormatOpenAIResponses
		c.APIKey = oaiKey
		if c.Model == "" {
			c.Model = "gpt-5"
		}
	default:
		c.Format = llm.FormatAnthropic
		c.APIKey = anthKey
		if c.Model == "" {
			c.Model = "claude-opus-4-8"
		}
	}
	if c.APIKey == "" {
		return Config{}, false
	}
	return c, true
}

// ConfigFrom builds a Config from UI-provided strings (provider defaults to
// anthropic; model defaults per provider). Inputs are trimmed and the base URL
// is normalized to the API base the provider expects (the provider appends the
// endpoint path itself), so a full endpoint URL is tolerated.
func ConfigFrom(provider, model, baseURL, apiKey, proxy string) Config {
	c := Config{
		Model:   strings.TrimSpace(model),
		BaseURL: strings.TrimRight(strings.TrimSpace(baseURL), "/"),
		APIKey:  strings.TrimSpace(apiKey),
		Proxy:   strings.TrimSpace(proxy),
		Stream:  true, // 默认流式;调用方按 profile 覆盖
	}
	switch strings.TrimSpace(provider) {
	case "openai":
		c.Format = llm.FormatOpenAI
		// provider appends "/chat/completions"; tolerate a full endpoint URL.
		c.BaseURL = strings.TrimRight(strings.TrimSuffix(c.BaseURL, "/chat/completions"), "/")
		if c.Model == "" {
			c.Model = "gpt-4o"
		}
	case "openai-responses":
		c.Format = llm.FormatOpenAIResponses
		// provider appends "/responses"; tolerate a full endpoint URL.
		c.BaseURL = strings.TrimRight(strings.TrimSuffix(c.BaseURL, "/responses"), "/")
		if c.Model == "" {
			c.Model = "gpt-5"
		}
	default:
		c.Format = llm.FormatAnthropic
		// provider appends "/v1/messages".
		c.BaseURL = strings.TrimRight(strings.TrimSuffix(c.BaseURL, "/v1/messages"), "/")
		if c.Model == "" {
			c.Model = "claude-opus-4-8"
		}
	}
	return c
}

// isFalsy reports whether an env-var string explicitly requests "off". Empty or
// unrecognized → false (so an unset var keeps the streaming default).
func isFalsy(s string) bool {
	switch strings.ToLower(strings.TrimSpace(s)) {
	case "0", "false", "off", "no":
		return true
	}
	return false
}

// Provider returns the short provider name ("anthropic"/"openai").
func (c Config) Provider() string {
	switch c.Format {
	case llm.FormatOpenAI:
		return "openai"
	case llm.FormatOpenAIResponses:
		return "openai-responses"
	}
	return "anthropic"
}

// NewProvider builds an llm.Provider from the config. When a rate is set, the
// limiter lives on the single provider instance — so planner + all workers +
// main agent (which share this provider) are bounded by one shared rate limit.
func (c Config) NewProvider() (llm.Provider, error) {
	client, err := quotaAwareHTTPClientWithNoProxy(c.Proxy, c.SessionHeaderKey, c.NoProxy)
	if err != nil {
		return nil, err
	}
	lc := llm.Config{
		Format:     c.Format,
		BaseURL:    c.BaseURL,
		APIKey:     c.APIKey,
		Model:      c.Model,
		HTTPClient: client,
	}
	// 思考开关与强度两个字段各自透传(空 = 该字段不发送)。二者解耦:
	// 可只发 thinking.type、只发 effort、都发、或都不发。
	lc.ThinkingType = c.ThinkingType
	lc.ReasoningEffort = c.ReasoningEffort
	// 输出上限的字段名选择(空 = 用 max_tokens)。上限的「值」不在这里:它每轮随
	// agentcore.Options.MaxTokens 走,provider 只决定把它塞进哪个键。
	lc.MaxTokensField = c.MaxTokensField
	// 重试参数与 SDK 同语义(次数 0=默认/负=关闭,间隔 0=指数退避/>0=固定),原样透传。
	lc.MaxRetries = c.Retry.ConnectAttempts
	lc.RetryInterval = c.Retry.ConnectInterval
	lc.EmptyResponseRetries = c.Retry.EmptyAttempts
	lc.EmptyResponseInterval = c.Retry.EmptyInterval
	if c.RatePerSecond > 0 || c.RatePerMinute > 0 {
		lc.RateLimit = &llm.RateLimit{PerSecond: c.RatePerSecond, PerMinute: c.RatePerMinute}
	}
	prov, err := llm.NewProvider(lc)
	if err != nil {
		return nil, err
	}
	// F227 · layered per-call watchdog for EVERY logical LLM call.
	//
	// F222 first bounded this path with ONE wall-clock deadline (180s) and closed
	// the unbounded-call defect, but it cut real work: 70 of 22,748 successful
	// calls in 24h ran past 180s, 16 of them with ≥10k output tokens, and they were
	// generating the whole time (avg 19.2 out tok/s). A wall clock cannot tell a
	// healthy long answer from a dead connection — a resetting quiet window can.
	//
	//   layer 1 ARTEX_LLM_FIRST_BYTE_TIMEOUT (180s): call start → first token.
	//           Still collapses 21 × 30s dials + backoff ≈ 645s into 180s, which
	//           is the F222 benefit, retained.
	//   layer 2 ARTEX_LLM_IDLE_TIMEOUT (120s): token → token, RESET on each one.
	//           Healthy long generations are never cut; a mid-stream stall dies in
	//           120s instead of 180s.
	//   layer 3 ARTEX_LLM_CALL_TIMEOUT (0 = OFF): total cap, opt-in only.
	//
	// Applied HERE rather than inside llm.NewProvider because that constructor's
	// contract is to return the concrete per-format provider (callers assert
	// `p.(*anthropicProvider)` to reach buildBody); wrapping there breaks that
	// contract. At this layer every host path (worker, planner, main agent, side
	// questions, and the compactor's summarizer — all built from this Config) gets
	// the same budget through one instance.
	return llm.WithTimeouts(prov, llm.TimeoutsFromEnv()), nil
}

// IsQuotaExhaustedMessage deliberately recognizes only explicit balance,
// billing, credit, or quota-exhaustion signals. Generic 429/rate-limit text,
// authentication failures, network errors, and server failures are excluded.
//
// F217/R209 · 判定点 C（口径审计第 4 处）：这条正则问的是「这段文本里有没有提到
// 一个不该故障转移的状态类别」，不是「这条错误自己的状态码是几」——所以它刻意
// 比 norma/llm 的 `status (\d{3})\b` 更宽：`status=503`、`HTTP 403`、
// `status code 401`、任意 5xx 这些 SDK 自己不会生成的写法也必须被否决。口径
// 不同是设计，不是漂移；把它「统一」成 HTTPStatus 会漏判（见
// TestF217QuotaVetoStaysWide）。
//
// (?i) 是 F217 加的：本函数自己就会 ToLower，但把大小写不敏感寄托在调用方身上，
// 正是 P1「一处 ToLower、一处没有」的同一类隐患。加上 (?i) 后这条正则自带口径，
// 挪到别处也不会分裂（同函数另外三条正则早已各自带 (?i)）。
var nonFailoverHTTPStatus = regexp.MustCompile(`(?i)(?:status(?:\s+code)?|http(?:\s+status)?)\s*[=:]?\s*(?:401|403|5\d\d)\b`)
var transientQuotaLimit = regexp.MustCompile(`(?i)(?:\b(?:rpm|tpm|rpd|qps)\b|quota[_\s-]*metric|rate[_\s-]*limit|too many requests|(?:requests?|tokens?)\s+(?:per|/)\s*(?:second|minute)|(?:per|/)\s*(?:second|minute)\s+(?:requests?|tokens?)|generate[_\s-]*requests[_\s-]*per[_\s-]*(?:minute|second)|tokens?[_\s-]*per[_\s-]*(?:minute|second))`)

// planCapExhausted matches wording that means the account's plan / spending
// allowance is used up — a state no amount of waiting clears, only a human
// (upgrade / top-up) does.
//
// Two deliberate constraints keep it from swallowing ordinary rate limits, the
// mistake it exists to fix in the other direction:
//   - It requires a PLAN noun (套餐 / plan / allowance / …) near the exhaustion
//     word, so a bare "用量已达上限" does not match on its own — "每分钟用量已达上限"
//     is a pacing limit that recovers, not a dead account.
//   - explicitPacing is checked first (see IsQuotaExhaustedMessage) and vetoes any
//     message that names a time window (per minute / rpm / quota metric …). F198's
//     first draft matched `用量已达` bare and would have rotated the chain away from
//     a provider that was merely rate-limiting — the same "burn a healthy provider"
//     failure as the bug itself, mirrored.
//
// It is checked BEFORE transientQuotaLimit because providers serialize the HTTP
// class into machine tags that say nothing about the *reason*. F198: the
// production 429 body was {"type":"rate_limit_error","message":"已达到 Token Plan
// 用量上限：请升级"} — `rate_limit_error` is the JSON type tag (all 429s carry
// one), and it matched rate[_\s-]*limit, vetoing the human-readable reason. The
// result was an exhausted plan being treated as a resendable rate limit: no
// quota failover, no breaker, and every compaction retry re-burned the same dead
// account until the whole chain gave up.
// R169: two corrections to the noun/vocabulary split.
//   - "exceed" is now part of the exhaustion vocabulary. It was missing, so the
//     commonest English spelling of a dead allowance ("Token plan allowance
//     exceeded") classified as neither — the F198 bug left open for English.
//   - A bare "plan" no longer qualifies with the bare noun 上限. "Plan B 的服务上限"
//     is ordinary prose about a cap, and rotating the chain away from a healthy
//     provider is the mirrored harm this comment block warns about. Strong plan
//     nouns (套餐 / token plan / plan quota / allowance / subscription) keep the
//     bare-上限 form; a bare "plan" must be followed by a real exhaustion word.
//     F202: the bare-"plan" branch also excludes 上限/已達/reached/exceed, because
//     those are words ordinary prose uses about SCHEDULES and BUDGETS too ("the
//     migration plan exceeded the timebox", "Plan A exceeded the host budget").
//     Only the unmistakable exhaustion verbs remain there; the strong nouns above
//     still carry "exceeded" for the case R169 was actually fixing.
var planCapExhausted = regexp.MustCompile(`(?i)(?:(?:套餐|token[_\s-]*plan|tokenplan|plan[_\s-]*(?:quota|allowance|subscription|cap)\b|usage[_\s-]*allowance|subscription)[^\n]{0,40}(?:用量上限|用量已达|上限|用尽|耗尽|用完|exhaust|exceed|reached|used[_\s-]*up)|plan[^\n]{0,40}(?:用量上限|用量已达|用尽|耗尽|用完|exhaust|used[_\s-]*up)|请升级(?:套餐|您的套餐)|用量上限\s*[：:]\s*请升级)`)

// explicitPacing matches wording that identifies a request/token PACING window.
// Such a limit recovers by waiting, so it must stay on the current provider no
// matter what other quota-looking words the same body carries.
var explicitPacing = regexp.MustCompile(`(?i)(?:\b(?:rpm|tpm|rpd|qps)\b|per[_\s-]*(?:second|minute|hour|day)|(?:每秒|每分钟|每小时|每天)|quota[_\s-]*metric|too many requests|requests?[_\s-]*per|tokens?[_\s-]*per)`)

func IsQuotaExhaustedMessage(message string) bool {
	message = strings.ToLower(message)
	// Authentication/authorization and provider-side 5xx failures never rotate,
	// even when a gateway happens to echo a quota-looking phrase in the body.
	if nonFailoverHTTPStatus.MatchString(message) {
		return false
	}
	// A named pacing window outranks every exhaustion signal: it is a limit that
	// clears on its own, and rotating away from it would burn a healthy provider.
	if explicitPacing.MatchString(message) {
		return false
	}
	// A used-up plan allowance outranks the rate-limit veto: see planCapExhausted.
	if planCapExhausted.MatchString(message) {
		return true
	}
	// Provider APIs frequently describe an ordinary rate limit as "quota
	// exceeded", especially Google-style responses containing a quota metric.
	// These limits recover with time and must stay on the current provider.
	if transientQuotaLimit.MatchString(message) {
		return false
	}
	markers := []string{
		"insufficient_quota", "quota_exceeded", "quota exceeded", "quota exhausted",
		"exceeded your current quota", "billing_hard_limit_reached",
		"billing hard limit", "billing_not_active", "credit balance", "insufficient credit",
		"insufficient balance", "balance is too low", "payment required",
		"余额不足", "额度不足", "额度已用尽", "欠费",
	}
	for _, marker := range markers {
		if strings.Contains(message, marker) {
			return true
		}
	}
	// F217/R209 · 判定点 D（口径审计第 5 处）：原来这里是裸子串标记 "status 402"。
	// 子串匹配没有 `\b` 锚，于是 "status 4021" 会被读成 402 —— 与 R193/F211 修掉的
	// 四位数假阳性是同一个错，只是换了一层。改为走 norma/llm 共享的
	// `status (\d{3})\b` 口径（HTTPStatus），读这条错误**自己的**状态码。
	// 语义差异只在一处，且是刻意的：正文里先出现别的状态码、后面才引用 "status 402"
	// 时，不再算 402 —— 这正是 ClassifyForbidden 早已采用的「只认这条错误自己的
	// 状态码」原则（R171/F211）；429 正文回显上游 402 不得被重新归类。
	// message 已被 ToLower，且 HTTPStatus 自己再 ToLower 一次，大小写不敏感。
	if llm.HTTPStatus(errors.New(message)) == 402 {
		return true
	}
	// gRPC RESOURCE_EXHAUSTED is overloaded for both account quota and ordinary
	// request-rate limiting. Preserve it as an explicit exhaustion signal only
	// when the same error does not identify a transient rate limit.
	return strings.Contains(message, "resource_exhausted") &&
		!strings.Contains(message, "rate limit") &&
		!strings.Contains(message, "too many requests")
}

// maxErrorBodyBytes bounds how much of a 429 response body RoundTrip buffers.
// The upstream is operator-configured but network-reachable, so the size of what
// it returns is not trustworthy: a malicious or malfunctioning gateway answering
// with a multi-GB body would otherwise make io.ReadAll grow the heap until the
// whole process dies — one bad response takes down every in-flight task, not just
// this call. 1 MiB is far more than any real gateway needs to state a quota or
// rate-limit reason, and the classification below only inspects the prefix.
const maxErrorBodyBytes = 1 << 20 // 1 MiB

// maxRequestSnapshotBytes bounds the outgoing-request copy taken for recording.
// The body is built locally so it is already bounded by the model context window;
// this caps the peak, because the snapshot is a second full copy of it.
const maxRequestSnapshotBytes = 32 << 20 // 32 MiB

// llmResponseHeaderTimeout caps how long the LLM client waits for response
// headers. There is deliberately NO whole-request Client.Timeout: a streaming
// completion legitimately runs for minutes, and a request-wide deadline would cut
// real answers off mid-stream. This bounds only the pre-header phase, which stays
// short even for a long answer. Without it a peer that accepts the connection and
// never answers holds the call until the caller's context ends — and doStream
// retries establishment failures, so that peer can pin a worker slot per retry.
const llmResponseHeaderTimeout = 120 * time.Second

// quotaAwareTransport preserves Norma's normal retry behavior except for a 429
// whose body explicitly says the account quota/balance is exhausted. Norma's
// retry loop treats every 429 as transient; normalizing only that response to
// 402 lets a task router fail over immediately while retaining the original
// response body for provider-specific classification and audit logs.
type quotaAwareTransport struct {
	base http.RoundTripper
	// sessionHeaderKey, when non-empty, is the HTTP header name each request
	// carries; its value is the session id read from the request context. Empty
	// disables it. See Config.SessionHeaderKey.
	sessionHeaderKey string
}

func (t quotaAwareTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	// Custom session-id header: name is user-configured, value is THIS run's
	// session id (norma stashes it on the context via transcript.WithSessionID).
	// Stable across a session's turns and distinct across sessions — exactly what
	// a session-keyed prompt cache wants. Skipped when no session id is present.
	if t.sessionHeaderKey != "" {
		if sid := transcript.SessionIDFrom(req.Context()); sid != "" {
			req.Header.Set(t.sessionHeaderKey, sid)
		}
	}
	// When LLM recording is on, the Recorder puts a Capture on the context so the
	// raw wire bodies can be persisted. This is the only layer that still sees
	// them: norma builds the request body internally and decodes the SSE response
	// before either reaches the recorder.
	// perf: the nil check must come BEFORE the argument is built — Go evaluates
	// arguments first, so `capt.SetRequest(requestBodySnapshot(req))` would read and
	// copy the whole request body (MBs for a long context) on every LLM call even
	// when recording is off. Capture.SetRequest tolerating a nil receiver does not
	// save that copy.
	capt := llmrec.CaptureFrom(req.Context())
	if capt != nil {
		capt.SetRequest(requestBodySnapshot(req))
	}

	resp, err := t.base.RoundTrip(req)
	if err != nil || resp == nil {
		return resp, err
	}
	// Tee rather than read: a 200 is an SSE stream that must keep streaming. The
	// 429 branch below reads through this wrapper, so its body lands in the
	// capture before being replaced. Skipped entirely when capture is off (the
	// early-return is deliberately NOT taken here: quota normalization below must
	// run for every request, recorded or not).
	if capt != nil {
		resp.Body = capt.TeeResponse(resp.StatusCode, resp.Body)
	}

	if resp.StatusCode != http.StatusTooManyRequests {
		return resp, nil
	}
	// Read one byte past the cap so a clipped body is distinguishable from a
	// complete one: LimitReader truncates SILENTLY, and a truncated quota message
	// must not be misread as "not exhausted" without the operator being told.
	body, readErr := io.ReadAll(io.LimitReader(resp.Body, maxErrorBodyBytes+1))
	_ = resp.Body.Close()
	if len(body) > maxErrorBodyBytes {
		log.Printf("[llm] 429 响应体超过 %d 字节上限，已截断；额度分类只看到前 %d 字节",
			maxErrorBodyBytes, maxErrorBodyBytes)
		body = body[:maxErrorBodyBytes]
	}
	resp.Body = io.NopCloser(bytes.NewReader(body))
	resp.ContentLength = int64(len(body))
	if readErr != nil {
		return resp, nil
	}
	if IsQuotaExhaustedMessage(string(body)) {
		resp.StatusCode = http.StatusPaymentRequired
		resp.Status = "402 Payment Required"
	}
	return resp, nil
}

// requestBodySnapshot copies an outgoing request body without consuming it.
// norma builds every model request from a *bytes.Reader, so net/http populates
// GetBody and the copy has no effect on what gets sent.
func requestBodySnapshot(req *http.Request) string {
	if req.GetBody == nil {
		return ""
	}
	rc, err := req.GetBody()
	if err != nil {
		return ""
	}
	defer rc.Close()
	// Bounded so a pathological body cannot balloon the heap while being copied.
	// SetRequest still applies its own (smaller) cap and flags the clip, so the
	// recorded-content semantics are unchanged — this only bounds the transient
	// buffer, since the snapshot is a second full copy of a body already in memory.
	b, err := io.ReadAll(io.LimitReader(rc, maxRequestSnapshotBytes))
	if err != nil {
		return ""
	}
	return string(b)
}

func quotaAwareHTTPClient(proxy, sessionHeaderKey string) (*http.Client, error) {
	return quotaAwareHTTPClientWithNoProxy(proxy, sessionHeaderKey, "")
}

func quotaAwareHTTPClientWithNoProxy(proxy, sessionHeaderKey, noProxy string) (*http.Client, error) {
	transport := http.DefaultTransport.(*http.Transport).Clone()
	// F409: Go's http.DefaultTransport leaves MaxIdleConnsPerHost at 2, which
	// causes high-concurrency agent fleets (e.g. 20–50 parallel workers hitting
	// one LLM gateway) to tear down and re-dial fresh TCP/TLS connections on
	// almost every turn — breaking L4/proxy keep-alive affinity and scattering
	// turns across cold KV-cache replicas.
	transport.MaxIdleConns = 256
	transport.MaxIdleConnsPerHost = 128
	transport.IdleConnTimeout = 90 * time.Second
	proxy = strings.TrimSpace(proxy)
	if proxy == "" || traffic.IsDirectSentinel(proxy) {
		transport.Proxy = nil // 留空或 "direct"=严格直连,不回退 HTTP_PROXY/HTTPS_PROXY 环境变量
	} else {
		pfn, err := traffic.ProxyFunc(proxy, noProxy)
		if err != nil {
			// traffic.ValidateProxyURL already masks any user:pass@ credentials.
			return nil, fmt.Errorf("llm: %w", err)
		}
		transport.Proxy = pfn
	}
	// Bound only the pre-header phase (see llmResponseHeaderTimeout): successful
	// streams must be free to run as long as the answer takes.
	transport.ResponseHeaderTimeout = llmResponseHeaderTimeout
	// F210/R186: this is the PRODUCTION LLM path. llm.NewProvider only reaches the
	// guarded defaultHTTPClient when cfg.HTTPClient == nil, and Config.NewProvider
	// injects a client explicitly, so F196's guard never ran here — R186 measured a
	// listener accepting this path's request. The guard is therefore installed on
	// the transport this package builds.
	//
	// Composition order (outermost first): quotaAwareTransport (session header,
	// capture, 429→402 normalization) -> *http.Transport (request-target check via
	// the wrapped Proxy, then the guarded dial) -> network. The guard sits on the
	// DIAL+REQUEST layer: a refused target never opens a connection and never
	// produces a response, so quota normalization has nothing to act on — the two
	// layers cannot contradict each other. (The llm.RateLimit limiter is separate
	// and higher still: norma waits in doStream before the request exists, so a
	// refused target does consume one limiter token when a rate is configured.
	// Pre-existing behaviour, unchanged here, and only active with RatePerSecond/
	// RatePerMinute set. The concrete *http.Transport type is preserved (safedial
	// leaves it intact) so the proxy field stays inspectable.
	//
	// Contract: the proxy is configured FIRST (above), then the guard wraps
	// Transport.Proxy. ModeSensitive, not Strict: the live deployment's model
	// profile is http://127.0.0.1:8787/api/v1, so loopback must stay open by
	// default; ARTEX_EGRESS_STRICT=1 refuses it. Refused in both modes: link-local
	// (169.254.169.254 metadata), unspecified (0.0.0.0), multicast.
	transport = safedial.GuardTransport(transport, safedial.Posture())
	return &http.Client{Transport: quotaAwareTransport{base: transport, sessionHeaderKey: strings.TrimSpace(sessionHeaderKey)}}, nil
}

// logTestConnection prints the raw HTTP status code(s) and response body of a
// connection test to the server log, so "点击测试" leaves a diagnosable trail of
// exactly what the gateway returned — 401 bodies, quota text, empty frames — not
// just the collapsed ok/err the UI shows. Bodies are clipped to keep a chatty
// SSE stream from flooding the log.
func logTestConnection(c Config, capt *llmrec.Capture) {
	attempts := capt.Attempts()
	if len(attempts) == 0 {
		log.Printf("[llm-test] %s / %s @ %s — 未发出任何 HTTP 请求(配置解析或建连即失败)",
			c.Provider(), c.Model, c.BaseURL)
		return
	}
	for i, a := range attempts {
		log.Printf("[llm-test] %s / %s @ %s — 尝试 %d/%d HTTP %d\n响应体: %s",
			c.Provider(), c.Model, c.BaseURL, i+1, len(attempts), a.Status, clipBody(a.Body))
	}
}

// clipBody trims a wire body for logging. 4K is plenty to show an error JSON or
// the head of an SSE stream while bounding a runaway response.
func clipBody(s string) string {
	s = strings.TrimSpace(s)
	if s == "" {
		return "(空)"
	}
	const max = 4096
	if len(s) > max {
		return s[:max] + fmt.Sprintf("…(截断,共 %d 字节)", len(s))
	}
	return s
}

// TestConnection makes a minimal real completion to verify the provider/model/
// endpoint/key actually work. Returns the round-trip latency and the model's
// reply text.
func TestConnection(ctx context.Context, c Config) (time.Duration, string, error) {
	prov, err := c.NewProvider()
	if err != nil {
		return 0, "", err
	}
	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	// 抓取原始 wire 报文:连接测试最需要看到的就是网关到底回了什么(状态码+响应体),
	// 而 norma 把响应解码成 StreamEvent 后这些就没了。quotaAwareTransport 会在
	// context 里找到这个 Capture 并填入每次 HTTP 尝试的状态码与 body。
	ctx, capt := llmrec.NewCapture(ctx)
	defer logTestConnection(c, capt)
	// 连接测试是一条单发路径,不经过 agentcore 的会话循环,因此没人往 context 上挂
	// session id。对配了 SessionHeaderKey 的端点(如 opencode zen 强制要求
	// x-opencode-session 头,缺了直接 400 MissingSessionID),这会导致"对话正常、
	// 点击测试却 400"的落差。这里补挂一个一次性随机 session id,让测试与真实对话走同
	// 一套发头逻辑;未配 SessionHeaderKey 的端点不读它,无副作用。
	ctx = transcript.WithSessionID(ctx, "conntest-"+transcript.NewSessionID())
	start := time.Now()
	// MaxTokens 要给足：推理模型(如 deepseek-v4-pro)在给出答案前会先产出一大段
	// 思考(实测对一句 "ping" 也能烧 ~2900 token)。若只给 32,模型会一直卡在"思考阶段"
	// 就撞到输出上限(finish=length)、被截断,连接测试虽仍算通(err=nil)但显示成
	// "已中断/length/resume" 一团糟。给足预算让它把 OK 干净吐完(finish=stop)。
	// EscalateMaxTokens 保持 false:不因截断而抬额重试,避免 resume 循环空烧。
	reply, err := agentcore.Run(ctx, agentcore.Options{
		Provider:       prov,
		SystemPrompt:   []string{"你是连接测试。直接输出两个字符 OK 即可，不要思考、不要解释、不要别的。"},
		PermissionMode: acperm.ModeBypass,
		MaxTurns:       1,
		MaxTokens:      8192,
		NonStreaming:   !c.Stream, // 用该 profile 的真实收发模式做连接测试
	}, "ping")
	lat := time.Since(start)
	if err != nil {
		return lat, "", err
	}
	// err==nil 还不够：请求通了但模型一个字都不吐的情况真实存在(思考把预算烧光、
	// 正文被安全策略吞掉、兼容层把 content 丢了)。这种配置在会话里就是"不回话",
	// 测试却报成功——正是本项要消除的落差。没有可见正文一律判失败。
	reply = strings.TrimSpace(reply)
	if reply == "" {
		return lat, "", fmt.Errorf("模型无回复内容（请求已通，但未返回任何文本）")
	}
	return lat, reply, nil
}
