package noaadapter

import (
	"context"

	"github.com/Autumn-27/norma/compaction"
	"github.com/Autumn-27/norma/llm"
)

// Compactor adapts a Session to the harness's context-manager interfaces.
//
// It satisfies harness.Compactor and harness.ContextView. Implementing the
// latter is what takes over request construction from llm.MessagesForAPI.
type Compactor struct {
	sess *Session
	// overflow tracks what a prompt-too-long error taught us.
	overflow overflowState
}

// Pre is a no-op on the history.
//
// The built-in compaction rewrites messages here; noa must not. Message
// identity is a content hash over the stored text, and a rewrite would change
// every id derived from it, invalidating every ref the model holds.
func (c *Compactor) Pre(_ context.Context, msgs []llm.Message, lastInputTokens int) []llm.Message {
	if lastInputTokens > 0 {
		c.sess.noteProviderTokens(lastInputTokens)
	}
	return msgs
}

// View builds the request's message array.
func (c *Compactor) View(_ context.Context, msgs []llm.Message) []llm.Message {
	return c.sess.View(msgs)
}

// IsOverflow reports whether err is a context-overflow rejection. The built-in
// compaction already recognises every provider's phrasing, so the detection is
// borrowed rather than duplicated.
//
// This is also the only place the error itself is visible: the harness passes
// Reactive just the message array, so an overflow rejection reaches the
// Compactor here and nowhere else. That makes it the one chance to mine the
// provider's real window out of the message. Without this, arm() can only fall
// back to the CONFIGURED limit — the very number the provider just rejected —
// and the recovered request is rebuilt to a ceiling already known to be too
// high. The parse is a no-op when the message names no window.
func (c *Compactor) IsOverflow(err error) bool {
	if !compaction.New(compaction.Config{}, nil).IsOverflow(err) {
		return false
	}
	if err != nil {
		c.overflow.learn(ParseOverflowWindow(err.Error()))
	}
	return true
}

// Reactive recovers from a prompt-too-long error.
//
// noa cannot ask the model to compress here — the model is not in the loop at
// this point. What it can do is arm the mechanical valve and VERIFY the result:
// returning true without actually shrinking the view would produce a
// 413 → retry → 413 loop, which is worse than a clean failure. So the view is
// rebuilt and measured, and false is returned if it did not shrink.
func (c *Compactor) Reactive(ctx context.Context, msgs []llm.Message) ([]llm.Message, bool) {
	// Compare against the array the provider actually rejected, not the raw
	// projection. The projection is always larger than the sent view, so
	// measuring against it would show progress on every attempt and never admit
	// that arming changed nothing.
	before := c.sess.sentTokens()

	c.overflow.arm(c.sess.Config().ModelContextLimit)
	floor := c.overflow.armedFloor()
	c.sess.setEmergencyFloor(floor)

	after := estimateMessages(c.View(ctx, msgs))

	shrank := before == 0 || after < before
	fits := floor == 0 || after <= floor
	if !shrank || !fits {
		// Nothing more to give. Returning true here would promise a smaller
		// request that is not smaller, and the loop would retry into the same
		// rejection indefinitely; a clean prompt-too-long is the better outcome.
		c.sess.setEmergencyFloor(0)
		c.overflow.disarm()
		return msgs, false
	}
	return msgs, true
}

// imageTokenCost is what one image block is charged, in tokens. It is the
// library-wide upper bound (llm.ImageVisualTokenUpperBound) — R100 showed the old
// flat 1600 was Anthropic's standard-tier ceiling and under-counts the
// high-resolution tier by 2x — and it is the SAME function all three estimation
// sites call, which replaced the previous arrangement of three hand-synced
// literals.
//
// In this package it is applied on THREE paths that must agree, or a screenshot
// is free on one of them: estimateMessages (the sent array), Project →
// CoreMessage.ImageTokens (the ladder's projected view), and blocksLen over in
// llmpool (member selection).
//
// Charging an image its base64 length would be wrong by ~1000x: base64 is ~1.4
// chars per token, so a 9000-byte screenshot would be billed as hundreds of
// thousands of tokens and the compactor would fire on nearly every turn. An
// image has no text to measure, so it needs this explicit fixed cost — leaving
// it at zero is the opposite failure: the view looks small while the provider
// counts thousands of tokens for it, and the request overflows before
// compression.
var imageTokenCost = llm.ImageVisualTokenUpperBound()

// estimateMessages sizes a rebuilt request.
//
// This is the primary budget path once noa takes over context: View's output is
// what the provider actually receives, and session.go / Reactive read the
// estimate to decide whether anything still needs compressing. Charges for
// text-only content are byte-for-byte the previous values; the image charge
// exists only for blocks that were previously counted as zero.
func estimateMessages(msgs []llm.Message) int {
	total := 0
	for _, m := range msgs {
		for _, b := range m.Content {
			total += len(b.Text) / 4
			total += len(b.Thinking) / 4
			total += len(b.Input) / 4
			if b.Type == llm.BlockImage {
				total += imageTokenCost
			}
			for _, inner := range b.Content {
				total += len(inner.Text) / 4
				// A tool result can now carry an image (the Read tool returns
				// image files as pixels), so the nested level needs the same
				// charge; otherwise a screenshot would be free again.
				if inner.Type == llm.BlockImage {
					total += imageTokenCost
				}
			}
		}
	}
	return total
}
