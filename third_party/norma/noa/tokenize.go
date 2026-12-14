package noa

import "math"

// TokenCountFn estimates a text's token cost. Injected so the host can supply a
// real tokenizer; DefaultCountTokens is the built-in approximation.
//
// It sizes TEXT only. Anything a core carries besides Text — an image's projected
// cost in CoreMessage.ImageTokens, which by construction has no text to measure —
// is added by the caller, so an injected tokenizer cannot be silently bypassed.
type TokenCountFn func(string) int

// CoreTokens is the full projected cost of one core: its text by the estimator,
// plus any non-text cost the core carries.
//
// Every caller that sums a message list must use this rather than count(m.Text):
// an image block projected without its base64 has no text to measure, so
// counting Text alone prices it at the length of its placeholder (single-digit
// tokens) instead of ImageTokenCost. That is the whole failure this exists to
// prevent — see noaadapter.imageTokenCost for the value and its rationale.
func CoreTokens(m CoreMessage, count TokenCountFn) int {
	if count == nil {
		count = DefaultCountTokens
	}
	return count(m.Text) + m.ImageTokens
}

// DefaultCountTokens approximates tokens as one per CJK rune plus one per four
// other runes.
//
// Deviation from upstream (deliberate): counting is by RUNE, not UTF-16 code
// unit. Upstream mirrors JavaScript's String.length so its numbers match the
// reference implementation byte for byte; noa has no such requirement, and rune
// semantics are the natural Go reading. The only visible difference is that
// astral-plane characters (emoji) count once instead of twice.
func DefaultCountTokens(text string) int {
	if text == "" {
		return 0
	}
	cjk, other := 0, 0
	for _, r := range text {
		if isCJK(r) {
			cjk++
		} else {
			other++
		}
	}
	return cjk + ceilDiv(other, 4)
}

// EstimateTokensFast skips the CJK scan; used where a rough figure suffices.
func EstimateTokensFast(text string) int { return ceilDiv(len([]rune(text)), 4) }

// CountMessageTokens is the per-message cost under a given counter.
//
// It is CoreTokens, not count(m.Text): this is exactly the "sums a message list"
// case CoreTokens' doc describes, and pricing an image core by its placeholder
// text alone reports it as free. Kept as a named wrapper because the callers
// (compress/recommend) read as "per message" and the distinction from raw
// DefaultCountTokens(m.Text) is the whole point of this file.
func CountMessageTokens(m CoreMessage, count TokenCountFn) int {
	return CoreTokens(m, count)
}

func isCJK(r rune) bool {
	switch {
	case r >= 0x4E00 && r <= 0x9FFF: // CJK Unified Ideographs
		return true
	case r >= 0x3040 && r <= 0x30FF: // Hiragana + Katakana
		return true
	case r >= 0xAC00 && r <= 0xD7AF: // Hangul Syllables
		return true
	}
	return false
}

func ceilDiv(n, d int) int {
	if n <= 0 {
		return 0
	}
	return (n + d - 1) / d
}

// roundHalfUp matches JavaScript's Math.round for the non-negative values used
// here (Go's math.Round is half-away-from-zero, which agrees on positives).
func roundHalfUp(f float64) int { return int(math.Round(f)) }
