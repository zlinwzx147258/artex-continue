// Package llm defines a vendor-neutral message model and a pluggable Provider
// interface, with adapters that speak the Anthropic Messages API and the OpenAI
// Chat Completions API. The internal model mirrors Anthropic's content-block
// shape (the richer superset, including thinking and structured tool results);
// the OpenAI adapter translates at its boundary. This lets the harness be
// written once against a single representation while remaining compatible with
// any model reachable through either wire format.
package llm

import (
	"encoding/json"
	"strings"
)

// Role identifies the author of a message.
type Role string

const (
	RoleUser      Role = "user"
	RoleAssistant Role = "assistant"
)

// BlockType enumerates the kinds of content a message block may carry.
type BlockType string

const (
	BlockText       BlockType = "text"
	BlockThinking   BlockType = "thinking"
	BlockToolUse    BlockType = "tool_use"
	BlockToolResult BlockType = "tool_result"
	BlockImage      BlockType = "image"
)

// ImageMediaType enumerates the image formats every supported provider accepts.
// All three wire formats (Anthropic Messages, OpenAI Chat Completions, OpenAI
// Responses) share this set, so the value is passed through unchanged.
type ImageMediaType string

const (
	ImagePNG  ImageMediaType = "image/png"
	ImageJPEG ImageMediaType = "image/jpeg"
	ImageGIF  ImageMediaType = "image/gif"
	ImageWebP ImageMediaType = "image/webp"
)

// MaxImageBytes bounds one image FILE's size after base64 decoding — i.e. the
// bytes of the picture on disk, NOT the memory its pixels occupy once a decoder
// expands it (that is ImagePixels' job; see tool/image_geometry.go for why the
// two are independent: a 0.87 MiB 30000x30000 PNG decodes to 3.35 GiB).
//
// "decoded" in this comment therefore means "base64-decoded", and the bound is
// checked in exactly that currency: mcp/content.go compares the still-encoded
// string against MaxImageBytes/3*4, and the Read tool compares len(file).
// Providers enforce their own limits (Anthropic ~5MB, OpenAI 20MB) but the
// payload also travels through JSON request bodies and the transcript store, so
// the SDK caps it well before any provider would reject it — a clear local
// error beats an opaque 400.
const MaxImageBytes = 5 << 20

// ImageVisualTokenUpperBound is the most an image block can cost, in tokens, on
// the model families ARTEX's adapters actually talk to. It is the number
// compaction, llmpool and noaadapter must charge one image; all three call this
// function so they cannot drift apart by value.
//
// There is no single model-independent token count for an image, which is why a
// flat "1600" could not be a bound (R100). The providers' published rules:
//
//   - Anthropic counts 28x28-pixel patches — ceil(w/28) * ceil(h/28) visual
//     tokens — and resizes per model TIER: the standard tier caps the long edge
//     at 1568 px and the cost at 1568 tokens; the high-resolution tier (Claude
//     4.7 and later) caps them at 2576 px and 4784 tokens.
//   - OpenAI's tile-based models count 512 px tiles (85 + 170 * tiles, shortest
//     side capped at 768 px): at most 85 + 170*8 = 1445. Its patch-based models
//     count 32x32 patches times a model multiplier, bounded by their own
//     resolution and patch budgets.
//
// 4784 is Anthropic's high-resolution ceiling, and it covers the first two
// families. The distinction the old value missed is the tier: 1600 sat exactly on
// the standard tier's cap, so a pre-4.7 model never exceeded it, but the
// high-resolution tier does not resize a 1568x1568 image and bills it 3136 — a
// 2x under-count on the model tiers this SDK can already be pointed at.
//
// Known residual gap, deliberately NOT papered over: OpenAI's patch-based models
// at `high`/`original` detail can exceed this — 2048x2048 at high detail is 3000
// tokens, and a 6000 px image at `original` can reach tens of thousands. Bounding
// those would mean charging every image ~16,000 tokens, which would compact
// image-light sessions early for the sake of a model family this estimate cannot
// even identify. The estimate is size- and model-blind by construction
// (ImageBlock carries an opaque base64 string, not dimensions, and the compactor
// does not know the target model), so anything higher is a trade, not a bound.
func ImageVisualTokenUpperBound() int { return 4784 }

// ImageTokenStandardTierBound is Anthropic's standard-tier image ceiling, the
// number the pre-R100 code happened to sit on. It is exported so a caller that
// knows its session runs on a pre-4.7 model can size for it; the shared estimate
// must NOT use it, because guessing the tier low is the unsafe direction.
func ImageTokenStandardTierBound() int { return 1568 }

// IsValidImageMediaType reports whether mt is one of the formats the adapters
// can serialize to every supported provider.
func IsValidImageMediaType(mt ImageMediaType) bool {
	switch mt {
	case ImagePNG, ImageJPEG, ImageGIF, ImageWebP:
		return true
	}
	return false
}

// ContentBlock is one piece of message content. Which fields are populated
// depends on Type. This is the Anthropic content-block union.
type ContentBlock struct {
	Type BlockType `json:"type"`

	// Text block.
	Text string `json:"text,omitempty"`

	// Thinking block (extended thinking). Anthropic requires the field to be
	// named "thinking" (not "text") and requires "signature" when replaying
	// the block in multi-turn history.
	Thinking  string `json:"thinking,omitempty"`
	Signature string `json:"signature,omitempty"`

	// ToolUse: a model request to invoke a tool.
	ID    string          `json:"id,omitempty"`
	Name  string          `json:"name,omitempty"`
	Input json.RawMessage `json:"input,omitempty"`

	// ToolResult: the outcome of a tool, fed back to the model.
	ToolUseID string         `json:"tool_use_id,omitempty"`
	Content   []ContentBlock `json:"content,omitempty"`
	IsError   bool           `json:"is_error,omitempty"`

	// Image block: base64-encoded pixels plus their media type. Only Data and
	// MediaType are carried here; each adapter renders them into its own wire
	// shape (Anthropic "source", OpenAI "image_url" data URI). Data is raw
	// base64 — never a data: URI — so the same block serializes everywhere.
	MediaType ImageMediaType `json:"media_type,omitempty"`
	Data      string         `json:"data,omitempty"`
}

// TextBlock builds a text content block.
func TextBlock(s string) ContentBlock { return ContentBlock{Type: BlockText, Text: s} }

// ToolResultText builds a tool_result block carrying a single text block.
func ToolResultText(toolUseID, text string, isError bool) ContentBlock {
	return ContentBlock{
		Type:      BlockToolResult,
		ToolUseID: toolUseID,
		Content:   []ContentBlock{TextBlock(text)},
		IsError:   isError,
	}
}

// ToolResultBlocks builds a tool_result block from arbitrary content blocks.
// Used when a tool returns non-text material (an image, or text plus an image)
// and the caller wants it delivered as structured content rather than flattened
// text. c may be empty, which yields a text-free result block.
func ToolResultBlocks(toolUseID string, blocks []ContentBlock, isError bool) ContentBlock {
	return ContentBlock{
		Type:      BlockToolResult,
		ToolUseID: toolUseID,
		Content:   blocks,
		IsError:   isError,
	}
}

// ImageBlock builds an image content block from raw base64 data. The caller is
// responsible for validating MediaType (see IsValidImageMediaType) and for
// keeping Data within MaxImageBytes; ImageBlock does not re-encode or verify.
func ImageBlock(mediaType ImageMediaType, base64Data string) ContentBlock {
	return ContentBlock{Type: BlockImage, MediaType: mediaType, Data: base64Data}
}

// UserImage builds a user message containing one image, optionally preceded by
// a text caption.
func UserImage(mediaType ImageMediaType, base64Data, caption string) Message {
	var blocks []ContentBlock
	if caption != "" {
		blocks = append(blocks, TextBlock(caption))
	}
	blocks = append(blocks, ImageBlock(mediaType, base64Data))
	return Message{Role: RoleUser, Content: blocks}
}

// Message is a single conversation turn.
type Message struct {
	Role    Role           `json:"role"`
	Content []ContentBlock `json:"content"`
	// HarnessInjected marks a synthetic mid-loop RoleUser message emitted by the
	// harness (todo reminders, skill invocations, task notifications, settlement
	// prompts) rather than a real human turn (F405). OpenAI/DeepSeek adapters may
	// fold pure-text HarnessInjected messages into an immediately preceding
	// role:"tool" message so DeepSeek's drop_thinking=True does not invalidate
	// prior <think> KV-cache prefixes.
	HarnessInjected bool `json:"harness_injected,omitempty"`
}

// UserText builds a user message with one text block.
func UserText(s string) Message {
	return Message{Role: RoleUser, Content: []ContentBlock{TextBlock(s)}}
}

// HarnessUserText builds a synthetic mid-loop harness RoleUser message (e.g.
// task notifications, settlement wrap-up prompts) marked with HarnessInjected
// so OpenAI/DeepSeek adapters can fold it onto a preceding role:"tool" message
// without moving last_user_idx (F405).
func HarnessUserText(s string) Message {
	return Message{Role: RoleUser, Content: []ContentBlock{TextBlock(s)}, HarnessInjected: true}
}

// IsHarnessInjected reports whether m is a pure-text harness-injected RoleUser
// message eligible for folding into an immediately preceding role:"tool" message
// on wire formats that strip reasoning across role:"user" boundaries (F405).
// Real human turns and any message carrying images or tool blocks return false.
func IsHarnessInjected(m Message) bool {
	if m.Role != RoleUser || len(m.Content) == 0 {
		return false
	}
	for _, b := range m.Content {
		if b.Type != BlockText {
			return false
		}
	}
	if m.HarnessInjected || IsTodoReminder(m) {
		return true
	}
	if _, ok := SkillInvocationName(m); ok {
		return true
	}
	if len(m.Content) == 1 {
		t := strings.TrimSpace(m.Content[0].Text)
		if strings.HasPrefix(t, "<task-notification>") && strings.HasSuffix(t, "</task-notification>") {
			return true
		}
	}
	return false
}

// ToolUses returns the tool_use blocks of a message.
func (m Message) ToolUses() []ContentBlock {
	var out []ContentBlock
	for _, b := range m.Content {
		if b.Type == BlockToolUse {
			out = append(out, b)
		}
	}
	return out
}

// Text concatenates all text blocks of a message.
func (m Message) Text() string {
	var s string
	for _, b := range m.Content {
		if b.Type == BlockText {
			s += b.Text
		}
	}
	return s
}

// Usage reports token accounting, including prompt-cache tokens (FR-03.8).
type Usage struct {
	InputTokens      int `json:"input_tokens"`
	OutputTokens     int `json:"output_tokens"`
	CacheReadTokens  int `json:"cache_read_tokens"`
	CacheWriteTokens int `json:"cache_write_tokens"`
}

// Add accumulates token counts from another Usage.
func (u *Usage) Add(o Usage) {
	u.InputTokens += o.InputTokens
	u.OutputTokens += o.OutputTokens
	u.CacheReadTokens += o.CacheReadTokens
	u.CacheWriteTokens += o.CacheWriteTokens
}

// ToolSchema is a tool definition exposed to the model.
type ToolSchema struct {
	Name        string         `json:"name"`
	Description string         `json:"description"`
	InputSchema map[string]any `json:"input_schema"`
}

// CompletionRequest is a single, provider-neutral model invocation.
type CompletionRequest struct {
	// System is the host-controlled system prompt, in segments. The SDK injects
	// no presets (design decision 1). Segments are joined with blank lines.
	System []string
	// DynamicBoundary is the index in System separating cacheable static prefix
	// from per-request dynamic content; providers may set a cache breakpoint
	// there (FR-02.2). 0 disables.
	DynamicBoundary int
	Messages        []Message
	Tools           []ToolSchema
	MaxTokens       int
	Temperature     *float64
	Stop            []string
	// Thinking overrides the provider's thinking mode for THIS request only:
	// "" inherits Config.ThinkingType; "enabled"/"disabled" force that mode.
	// Compaction's summary call sets "disabled" so the summarizer never spends
	// tokens on reasoning and never replays thinking blocks (which Anthropic
	// rejects when thinking is off).
	Thinking string
	// OmitThinking, when true, suppresses the thinking field ENTIRELY for this
	// request even when Config.ThinkingType is set (F201, R164 缺口①).
	//
	// Clearing Thinking ("") is NOT enough on its own: the adapter then falls
	// back to the profile's configured ThinkingType, so a profile with
	// thinking_type="disabled" produced a byte-identical retry. R164 measured
	// exactly that — two identical bodies, a second 400, and the block locked for
	// six hours. The F192 fallback sets this together with Thinking="" so the
	// retry is genuinely a different request rather than a resend.
	OmitThinking bool
	// OmitReasoningEffort, when true, suppresses reasoning_effort /
	// output_config.effort / responses.reasoning for this request even when
	// Config.ReasoningEffort is set (F201, R164 缺口②).
	//
	// The production rejection names the effort too: "thinking.type=\"disabled\"
	// (including reasoning.effort=none) is not allowed". Clearing only Thinking
	// therefore still asserts part of what the model refused, and the live
	// MiniMax profile carries reasoning_effort=max, so the fallback could fail for
	// a reason the fallback itself reintroduced.
	OmitReasoningEffort bool
}
