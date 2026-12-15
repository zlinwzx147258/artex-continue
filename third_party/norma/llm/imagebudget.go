package llm

import "fmt"

// Per-request image budget (F183; closes the R138 P2 finding).
//
// MaxImageBytes bounds ONE image FILE (5 MiB, base64-decoded — see its own doc
// in types.go for why that is not the pixel-decoded size). Nothing bounded their
// SUM, so...
// R138 measured a single request carrying 16 images = 96 MiB decoded =
// 106.7 MiB of base64 — and the count itself was unbounded (N=20 all arrived).
// The per-image gate therefore multiplied: N x 5 MiB, with N chosen by whoever
// uploaded or read the files. That request body is what every adapter marshals
// and every retry/failover member re-sends, so the cost is per attempt, not per
// turn.
//
// Why the total is 16 MiB decoded (and not the 20 MiB first considered):
//
//   - Base64 expands 4/3, so the wire cost of N decoded MiB is 1.33N MiB. 16 MiB
//     decoded is 21.3 MiB of image payload on the wire.
//   - 16 MiB is 3.2x the per-image cap, so three full-size images always travel
//     together. Real screenshots are 100-500 KiB, so dozens fit: the budget
//     binds on pathological input, not on normal multimodal use.
//   - 16 MiB decoded is deliberately NOT derived from any one provider's body
//     cap (F186, correcting the R144 finding). See the scope note below.
//
// SCOPE — a 16 MiB image budget does NOT guarantee the total request body fits
// the provider's limit. That guarantee is not available here, and pretending it
// was is what R144 measured as wrong: 16 MiB decoded + an 11 MiB system prompt
// produced a 32.33 MiB body, comfortably past the 32 MB the comment used to
// assume. Whether a request fits is `image bytes + system prompt + tool schemas +
// conversation text`, and this package sees only the first term at the point the
// gate runs. A count/byte gate on images cannot bound the other three.
//
// The reason no total-body gate is enforced here is that the cap is not a
// property of the wire format but of the ROUTING, and Format cannot distinguish
// them: FormatAnthropic covers the first-party API, Amazon Bedrock and Claude
// Platform on AWS, whose caps differ by more than 6x. Per provider, per external
// documentation — values worth re-checking, they change:
//
//   - First-party Claude API: 128 MB (raised from 32 MB on 2026-10-28).
//   - Amazon Bedrock: 20 MB. This is the binding one: 21.3 MiB of image payload
//     ALONE already exceeds it, so no image-budget choice could have fit a
//     maximal request; only refusing images outright would.
//   - Claude on Google Cloud (Google-managed): 30 MB; Claude Platform on AWS,
//     Google Cloud (Anthropic-managed) and Microsoft Foundry: 32 MB.
//
// Sources: Anthropic API overview "Request Size Limits" and the 2026-10-28
// release note, as summarized by hidekazu-konishi.com (verified 2026-11-05).
// These are external facts about someone else's service; the code below must not
// encode them as a hard failure.
//
// Chosen consequence: the gate bounds the term it owns and errs LOW (16 MiB, not
// the 20 MiB first considered) so that a pathological image payload is the
// documented, operator-visible limit. A request can still be rejected by a
// provider for its total size; that surfaces as the provider's own error, which
// is honest. Enforcing the strictest cap (Bedrock's 20 MB) locally was rejected
// because it would refuse requests the first-party API accepts — a local limit
// that is wrong for most deployments and cannot be lifted for the one that needs
// it, since Config carries no provider identity to key it on.
//
// Why a count cap exists at all, when bytes already bound the payload:
//
//   - Cost per image to the CONTEXT is independent of its file size. Every
//     composer and compactor in this SDK charges one image
//     ImageVisualTokenUpperBound() = 4784 tokens. 20 images is 95,680 tokens —
//     roughly half a 200k window and nearly all of a 100k one — for 6 MiB of
//     small files that the byte budget alone would happily pass. So the byte
//     gate bounds the WIRE and the count gate bounds the CONTEXT; neither
//     implies the other.
//   - 20 is also the count R138 verified end to end (N=20 arrived, sha256
//     intact). Picking it keeps a measured-working case working instead of
//     inventing a number that would fail a case known to be fine.
//
// Both limits are per REQUEST, which is the point: the same history is re-sent
// every turn, so a session-wide allowance would bound nothing.
const (
	// MaxRequestImages bounds how many image blocks one request may carry.
	MaxRequestImages = 20
	// MaxRequestImageBytes bounds, per request, the total size of the image
	// PAYLOAD in its base64-DECODED form — i.e. the encoded image files' bytes
	// (PNG/JPEG/GIF/WebP as stored), NOT the pixels they expand to. It is the
	// quantity that lands in the request body after base64 re-expands it 4/3.
	// Decoded-to-pixels memory is bounded separately by MaxRequestImagePixels.
	MaxRequestImageBytes = 16 << 20
)

// BudgetImages returns msgs with their image blocks brought within the
// per-request budget defined by MaxRequestImages / MaxRequestImageBytes.
//
// Over-budget images are NOT dropped silently: each one is replaced, in place,
// by a text block that names the reason and says the pixels are missing. That is
// the F182 lesson — a request that quietly loses a picture leaves the model
// answering about a file it cannot see while nothing in the transcript explains
// why — and it is why the alternative of sorting the small images first was
// rejected: reordering makes which picture survives depend on file sizes rather
// than on what the user just asked about.
//
// Selection rule: newest first, first fit. Images are visited in reverse
// chronological order (the current turn's uploads are what the user is asking
// about) and each is kept while ALL THREE limits still allow it — count, wire
// bytes and PIXELS. An image that does not fit is omitted rather than deferred,
// so nothing is reordered and the outcome is a pure function of the message
// history.
//
// The pixel sum (F190) is the third limit and the one that bounds DECODE cost:
// wire bytes cannot see it, because deflate makes an 8000x8000 flat PNG 0.4 MiB
// and a 244 MiB decode. See MaxRequestImagePixels for the measurement and why
// the number is 256 MP. An image whose header the probe could not read is priced
// at the per-image pixel ceiling, never at zero.
//
// The input is never mutated: changed messages get a fresh Content slice, which
// matters because the caller's history is the same slice re-sent on the next
// turn. msgs is returned as-is when every image fits.
func BudgetImages(msgs []Message) []Message {
	var all []imgPos
	for i, m := range msgs {
		collectImages(m.Content, i, nil, &all)
	}
	if len(all) == 0 {
		return msgs
	}
	keep := make([]bool, len(all))
	keptCount, keptBytes, keptPixels := 0, 0, int64(0)
	for k := len(all) - 1; k >= 0; k-- { // newest first
		e := all[k]
		px := e.pixels()
		if keptCount+1 > MaxRequestImages ||
			keptBytes+e.size > MaxRequestImageBytes ||
			keptPixels+px > MaxRequestImagePixels {
			continue
		}
		keep[k] = true
		keptCount++
		keptBytes += e.size
		keptPixels += px
	}
	if keptCount == len(all) {
		return msgs
	}
	out := make([]Message, len(msgs))
	copy(out, msgs)
	for k, e := range all {
		if keep[k] {
			continue
		}
		out[e.msg].Content = replaceBlockAt(out[e.msg].Content, e.path,
			TextBlock(omittedImageNotice(e.size, keptCount, keptBytes, e.pixels())))
	}
	return out
}

// imgPos locates one image block: the message index plus the path of block
// indices to reach it (a tool_result nests its content one level down).
type imgPos struct {
	msg  int
	path []int
	size int   // base64-decoded FILE bytes — what MaxRequestImageBytes is expressed in
	px   int64 // pixel count (w*h) when the header probe could read it, else 0
}

// collectImages appends every image block that would actually reach the wire.
// Blocks with no data or an unsupported media type are skipped: every adapter
// drops those, so they cost no bytes on the wire and must not consume budget an
// image that does travel could have used.
// pixels is the pixel price this image is charged against MaxRequestImagePixels, or
// 0 when the header probe could not read a geometry.
//
// Pricing an unmeasured image at the per-image ceiling was tried and is WRONG: it
// charged a 1 KB screenshot the same 64 MP as a bomb, so F183's twenty-small-image
// fixture was cut to four and ordinary multimodal turns started being refused for a
// sum they could never reach. A budget must not invent cost it cannot measure.
//
// Leaving it at 0 is not the fail-open it looks like, because this gate is not the
// only one: for every container a model accepts (PNG/JPEG/GIF/WebP), an unreadable
// header is refused UPSTREAM by tool.ImageGeometryError before an image block can
// exist at all (F188), on both byte sources — the Read tool and MCP. And the
// geometry of a cheap bomb is always readable: a flat-colour PNG/WebP states its
// canvas in its first bytes, and the one format that can bury its header (JPEG,
// behind EXIF) is a format whose wire size tracks its pixels, so a 64 MP JPEG is
// megabytes and MaxRequestImageBytes bounds it. tool's TestF190UnreadableHeaders
// AreRefusedUpstream pins that invariant; if it is ever removed, this price of 0
// becomes a real hole and that test fails.
// pixels is the pixel price this image is charged against MaxRequestImagePixels.
//
// An unreadable header is charged 0, and R159 measured that this is exploitable
// unless the probe itself is fixed: a JPEG can legally bury its SOF past the old
// 256 KiB probe window by padding an APP segment, staying a fully decodable
// 62-64 MP picture at ~1 MiB on the wire, so sixteen of them reached 1024 MP
// (3.81 GiB decode) against a 256 MP budget. Pricing the unmeasured at the ceiling
// instead was tried and reverted — it made twenty legitimate 1 KB images look
// like 1280 MP and cut them to four. Both extremes are wrong.
//
// The fix therefore lives in imageHeadPixels: it now walks JPEG segments to the
// real SOF instead of giving up at a fixed prefix, so an adversarial JPEG is
// *readable* and pays its true price. What is still unreadable after that is
// genuinely headerless garbage, which is bounded by COUNT (MaxRequestImages) and
// by BYTES (MaxRequestImageBytes); TestF190UnreadableHeadersAreRefusedUpstream
// pins the upstream refusal that keeps such a block out of a request at all.
func (e imgPos) pixels() int64 {
	if e.px > 0 {
		return e.px
	}
	return 0
}

func collectImages(blocks []ContentBlock, msg int, path []int, out *[]imgPos) {
	for i, b := range blocks {
		p := make([]int, len(path)+1)
		copy(p, path)
		p[len(path)] = i
		switch b.Type {
		case BlockImage:
			if b.Data == "" || !IsValidImageMediaType(b.MediaType) {
				continue
			}
			px, _ := imageHeadPixels(b.Data)
			*out = append(*out, imgPos{msg: msg, path: p, size: base64DecodedBytes(b.Data), px: px})
		case BlockToolResult:
			collectImages(b.Content, msg, p, out)
		}
	}
}

// base64DecodedBytes converts a base64 string back to the byte count it encodes.
// Base64 is 4 chars per 3 bytes, so the length alone is enough — this gate runs
// on every model request and must not allocate or decode megabytes just to learn
// a size the length already states.
//
// NAMING (F190 · R150 finding 1). The size it returns is the size of the ENCODED
// image FILE once the base64 wrapper is removed — a PNG's own bytes. It is not the
// PIXEL-decoded size and it involves no decode of any kind: nothing here calls
// image.DecodeConfig, opens the container, or knows the dimensions. The old name
// `decodedImageBytes` said otherwise and was read by two later documents as a
// claim about pixel memory, which is how one constant ended up described as both
// "decoded" and "ENCODED". The gate's unit is wire bytes; pixel memory is
// MaxRequestImagePixels, a separate budget in a separate unit.
//
// The arithmetic mirrors mcp/content.go decodedSize but skips its whitespace
// stripping, which allocates a copy. Left in, those characters would only make
// the estimate LARGER than the real payload (they carry no data), so the gate
// errs toward refusing an image that would have fit — never toward letting one
// through that does not.
func base64DecodedBytes(s string) int {
	n, pad := len(s), 0
	// Padded form: len%4==0 and 1 or 2 trailing '=' carry no payload.
	if n > 0 && s[n-1] == '=' {
		pad = 1
		if n > 1 && s[n-2] == '=' {
			pad = 2
		}
	}
	base := (n - pad) / 4 * 3
	// Unpadded form (URL-safe payloads and hand-built strings): the partial group
	// of 2 or 3 chars encodes 1 or 2 bytes.
	switch (n - pad) % 4 {
	case 2:
		return base + 1
	case 3:
		return base + 2
	}
	return base
}

// replaceBlockAt returns a copy of blocks with the block at path replaced. It
// rebuilds rather than mutates so the caller's history (the next turn re-sends
// it) keeps its original bytes; only the request-local copy is rewritten.
func replaceBlockAt(blocks []ContentBlock, path []int, repl ContentBlock) []ContentBlock {
	if len(path) == 0 || path[0] < 0 || path[0] >= len(blocks) {
		return blocks
	}
	out := make([]ContentBlock, len(blocks))
	copy(out, blocks)
	if len(path) == 1 {
		out[path[0]] = repl
		return out
	}
	out[path[0]].Content = replaceBlockAt(blocks[path[0]].Content, path[1:], repl)
	return out
}

// omittedImageNotice is the text standing in for an image the budget could not
// carry. It states three things the model cannot otherwise infer: that pixels
// are missing (so it must not describe the picture), that this is a request-size
// decision rather than a broken file, and what would actually help.
//
// keptCount == 0 gets its own wording (F186; R144 found the wording defect): the
// general sentence "this request already carries 0 image(s)" describes a request
// that has images while saying it carries none, and a model reading it can
// conclude that some OTHER image is visible and answer about that instead.
// Nothing visual arrived at all in that case, so the notice says so outright.
// px is the omitted image's pixel price (F190). It is variadic so the notice stays
// callable without a geometry — the value is only ever used to explain WHY the
// image was refused, and the budget sentence is written to be true either way.
func omittedImageNotice(size, keptCount, keptBytes int, px ...int64) string {
	pixels := int64(0)
	if len(px) > 0 {
		pixels = px[0]
	}
	budget := fmt.Sprintf("%d images / %d MiB", MaxRequestImages, MaxRequestImageBytes>>20)
	if pixels > 0 {
		budget += fmt.Sprintf(" / %d MP", MaxRequestImagePixels/1_000_000)
	}
	if keptCount == 0 {
		return fmt.Sprintf(
			"[image not sent — NO image from this request was included: every image here was over the "+
				"per-request image budget (%s), including this %s one. Do not assume any "+
				"attachment is visible. Its pixels are NOT in this request: do not describe or guess at its "+
				"content. Read the file again if you still need it, or shrink it.]",
			budget, imageMiBText(size))
	}
	// F405: Do not embed volatile request-wide keptCount/keptBytes into the
	// omitted-image placeholder. Embedding them mutates every previously omitted
	// earlier turn whenever later turns add/change images, invalidating the KV
	// prefix cache from the oldest omitted image onward.
	_ = keptBytes
	return fmt.Sprintf(
		"[image not sent — this %s image was omitted to stay within the per-request image budget (%s). "+
			"Its pixels are NOT in this request: do not describe or guess at its content. "+
			"Read the file again if you still need it (shed older images first), or shrink it.]",
		imageMiBText(size), budget)
}

// mib renders a byte count as MiB with one decimal — enough to tell a 300 KiB
// screenshot from a 5 MiB photo in the notice above.
func imageMiBText(n int) string { return fmt.Sprintf("%.1f MiB", float64(n)/(1<<20)) }
