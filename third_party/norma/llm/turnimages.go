package llm

import (
	"context"
	"fmt"
	"strings"
)

// F370 · P0-1: carry the pixels WITH the message instead of depending on the model
// choosing to call Read.
//
// R361's confirmation: server/chatupload.go composed a manifest that names each
// uploaded picture and says "必须调用 Read 打开" — the manifest is TEXT, so the
// picture reaches the model only if the model decides to call Read. R65's negative
// control measured the failure mode exactly (manifest present, Read skipped, ZERO
// `data:image/` in the outbound body) while the user, having seen an attachment
// chip, believed the picture had been sent. The user's mental model and the wire
// disagreed, and nothing in the system could tell them apart.
//
// Why the pixels are injected HERE and not where the manifest is composed: the
// harness's user turn is a plain string (agent.Chat → Session.Prompt → UserText), so
// a server-side composer has no way to put a content block on that turn. The
// provider is the first place that holds an llm.Message tree, and it is also the last
// place where the decision is still correct — it is the only code that knows which
// model the request is going to, which is what P0-2 needs. So the host registers the
// turn's pixels on the run's context, and every adapter attaches them at buildBody
// time.
//
// Attaching on every request of a run (not only the first) is deliberate: the wire
// is stateless, so a picture that is not re-sent on turn 2 is a picture the model no
// longer has — which is exactly the "it saw the image once, then described it from
// memory" failure. This mirrors what Read's own image block does, since that block
// lives in the session history and is re-sent verbatim on every request.

// TurnImage is one picture the host wants carried with the current run's messages.
// Data is standard base64 (already encoded, the currency every adapter sends), and
// Path is the absolute path the manifest names — it is also the identity used to
// avoid attaching the same picture twice when the model Read it as well.
type TurnImage struct {
	// Path is the absolute path as it appears in the user turn's manifest.
	Path string
	// MediaType must be one of the four formats the adapters can carry; anything
	// else is skipped with a note rather than serialized into a 400.
	MediaType ImageMediaType
	// Data is the base64-encoded file bytes (no data: prefix).
	Data string
	// Size is the decoded byte count, for the note and for the per-image gate.
	Size int64
	// Note carries an up-front refusal from the host (over the per-image cap, a
	// format Read cannot return). Non-empty means "do not attach this one, say this
	// instead" — the same contract attachmentKind already gives the manifest.
	Note string
}

// turnImagesKey is the context key for one run's pictures. A private struct type
// keeps the key collision-free without exporting anything a host could misuse.
type turnImagesKey struct{}

// WithTurnImages returns a context carrying images for this run. An empty/nil slice
// is a no-op, so a caller that has nothing to attach never builds state.
//
// The slice is copied: the host may reuse its buffer for the next turn, and a
// provider request can outlive the caller's stack frame.
func WithTurnImages(ctx context.Context, imgs []TurnImage) context.Context {
	if len(imgs) == 0 {
		return ctx
	}
	cp := make([]TurnImage, len(imgs))
	copy(cp, imgs)
	return context.WithValue(ctx, turnImagesKey{}, cp)
}

// TurnImagesFrom returns the run's pictures, or nil. Exported so a host can assert
// what it registered (and so tests can prove the seam without a provider).
func TurnImagesFrom(ctx context.Context) []TurnImage {
	if ctx == nil {
		return nil
	}
	if v, ok := ctx.Value(turnImagesKey{}).([]TurnImage); ok {
		return v
	}
	return nil
}

// attachOutcome reports what applyTurnImages did, so an adapter can tell the model
// the truth and the host can log one line.
type attachOutcome struct {
	Attached int // pictures whose bytes went into the request
	// Withheld explains, in the model's words, why a picture is NOT in the request.
	// Empty when every registered picture was attached.
	Withheld string
}

// applyTurnImages injects the run's pictures into msgs and returns the new slice
// plus an outcome. It is the single place pixels enter a request, so the capability
// gate (P0-2) cannot be bypassed by one adapter and not another.
//
// Rules, in order:
//
//  1. Nothing registered → msgs unchanged (byte-identical requests for text-only
//     turns, which is what every existing test asserts).
//  2. The model is KNOWN to refuse image content (VisionUnsupported) → attach
//     nothing and inject a notice saying so. This is R361 scenario ⑤: the turn still
//     carries the paths (the host's manifest) but the user is told, in the
//     conversation, that the current model cannot see pictures and which action
//     fixes it. Silence was the defect; a clear refusal is not.
//  3. Otherwise (unknown or supported) → attach. Unknown is the safe default
//     because it costs one probe and then learns; assuming unsupported would
//     silently disable vision for every model the process has not met yet.
//  4. A picture that is malformed, oversized or already present in the history is
//     skipped, and the skip is stated rather than left to be inferred.
func applyTurnImages(ctx context.Context, cfg Config, msgs []Message) ([]Message, attachOutcome) {
	imgs := TurnImagesFrom(ctx)
	if len(imgs) == 0 {
		return msgs, attachOutcome{}
	}
	// Scope the injection to the turn the pictures belong to. The run's context is
	// shared by EVERY model call in the run, including the compactor's summary
	// request and side questions — those build their own message lists, and
	// attaching 20 pictures to a summarizer prompt would be pure cost with no
	// reader. The manifest the host composed always names each attachment's
	// absolute path in the user turn, so "the turn's text names this picture" is a
	// precise, host-independent test for "this request is that turn".
	//
	// Nothing is attached AND nothing is announced when the gate does not match:
	// a summarizer that was told "pixels withheld" would spend tokens on a caveat
	// about a conversation it is only summarizing.
	//
	// ⚠️ F379 · 这条闸门是**文本启发式**，不是归属证明。R376 实测：`nodeSummary`
	// 会把含附件清单（即含绝对路径）的用户原话带进压缩输入，压缩请求形状里因此
	// **确实注入过 1 张图（769B）** —— 也就是说，只要有一个把图片登记到 run ctx 的
	// ctx 流到了压缩器，这条闸门就会「匹配成功」并真的把像素发给摘要器。
	//
	// 今天它不可达，靠的是两条**接线事实**，而不是这条闸门本身：
	//   ① chat 侧 `WithTurnImages` 只挂在 HTTP 请求 ctx 上
	//      (server/conversations.go:536、server/server.go:4197)，请求返回后即结束；
	//   ② 压缩走的是进程级 ctx —— `engine.Run(s.ctx, t)`(server/server.go:399/
	//      :1317、server/goals.go:67/:350、server/task_watchdog.go:73) 之后的
	//      `Compactor.bgContext` 用 `context.WithoutCancel` 只保留 values，
	//      而 s.ctx 从头就没有图片。
	// ⇒ 差一次接线就成现实：任何人把 `WithTurnImages` 加到 s.ctx、agent run ctx
	// 或 planner 轮 ctx 上，压缩器就会开始收像素（纯成本，无读者）。
	//
	// 因此：不要给任何**长生命周期**（跨请求）的 ctx 挂图片。图片只属于产生它的
	// 那一次用户对话轮。真正需要结构性隔离时，应给压缩请求打一个显式的
	// 「本条请求不携带像素」标记，而不是依赖这里对文本的猜测。
	targetIdx := findTurnImageTarget(msgs, imgs)
	if targetIdx < 0 {
		return msgs, attachOutcome{}
	}
	key := VisionKey(cfg)
	var out attachOutcome
	// F378 (R377): the gate itself is observable now. Consulted counts requests that
	// actually reached it WITH pictures (the turn-scope match above already filtered
	// summarizer calls), so /api/health can answer "are images flowing at all".
	recordVisionConsulted(cfg)
	scope := VisionScopeFrom(ctx)
	// F379: the gate asks the DECAYING registry, not the raw map, and it asks for a
	// probe claim rather than a plain read. Two consequences, both deliberate:
	//
	//  ① a misclassified unsupported verdict stops withholding pixels after
	//     visionDecayTTL — before this, only a process restart could undo it
	//     (R376: "ResetVisionState has 0 production call sites"). The pixels come
	//     back on their own;
	//  ② the recovery is single-flight: exactly one request per visionProbeWindow
	//     may carry pixels to a model whose verdict just expired, so a fleet of
	//     concurrent turns does not each fire its own 400. Everyone else keeps the
	//     withheld path until a verdict is learned or the window lapses.
	//
	// Not probing (probing==true, send==false) is NOT the same claim as
	// "unsupported": the model's verdict is unknown, so the notice must not assert
	// that it cannot see pictures.
	send, probing := claimVisionProbe(key)
	if !send {
		if probing {
			out.Withheld = fmt.Sprintf(
				"【图片未能随本条消息送达：模型（%s）的视觉能力正在复测中，本次不发图。】"+
					"本清单里的图片对你是不可见的——不要描述或猜测画面内容。请稍后重发；"+
					"若复测确认支持视觉，之后的图片会正常送达。", cfg.Model)
			if recordVisionWithheld(cfg, len(imgs)) {
				visionLogWithheld(scope, cfg, len(imgs), VisionUnknown, "状态=unknown，复测窗口内（不重复发图）")
			}
			return appendNoticeAt(msgs, targetIdx, out.Withheld), out
		}
		out.Withheld = fmt.Sprintf(
			"【图片未能随本条消息送达：当前模型（%s）已确认不支持图片输入。】"+
				"本清单里的图片对你是不可见的——不要描述或猜测画面内容。请让用户切换到支持视觉的模型后重发；"+
				"在此之前可用 Read 尝试打开（同样可能失败）。", cfg.Model)
		// Withheld is logged on EVERY occurrence, never sampled: "the picture did not
		// arrive" is the fact an operator must be able to see at the moment it happens.
		if recordVisionWithheld(cfg, len(imgs)) {
			visionLogWithheld(scope, cfg, len(imgs), VisionUnsupported, "该模型已被判定不支持图片输入，已告知用户换模型")
		}
		return appendNoticeAt(msgs, targetIdx, out.Withheld), out
	}
	if probing {
		// One line, once per window: this is the only externally visible evidence that
		// a decayed verdict is being re-probed (an operator seeing a lone 400 after a
		// day of silence needs to be able to attribute it).
		visionLogProbe(scope, cfg)
	}

	// Images already in the history (the model Read the file, or a previous turn
	// attached it) must not be sent twice: the duplicate costs the same tokens and
	// lets a model treat one picture as two.
	present := map[string]bool{}
	walkBlocks(msgs, func(b ContentBlock) bool {
		if b.Type == BlockImage && b.Data != "" {
			present[b.Data] = true
		}
		return false
	})

	var blocks []ContentBlock
	var skipped []string
	seen := 0
	for _, img := range imgs {
		if img.Data == "" {
			// F387/R387 · this was a bare `continue`, i.e. the ONE silent drop in this
			// file: a picture with neither payload nor note vanished without appearing in
			// `skipped`, so neither the model's notice nor the [vision] log mentioned it.
			//
			// Currently unreachable in production (chatupload.go's three append sites all
			// carry a Note), which is exactly why it survived: a defensive branch nobody
			// exercised. But "unreachable today" is not a reason to make a future caller
			// debug a picture that silently disappeared — every other refusal here names
			// itself, so this one does too.
			//
			// A Note, when present, is the more specific explanation ("over the upload
			// limit"), so it wins over the generic wording — the same precedence the
			// Note branch below would have applied had Data not been empty.
			reason := "图片内容为空，未随消息送达"
			if img.Note != "" {
				reason = img.Note
			}
			skipped = append(skipped, fmt.Sprintf("%s（%s）", img.Path, reason))
			continue
		}
		if img.Note != "" {
			skipped = append(skipped, fmt.Sprintf("%s（%s）", img.Path, img.Note))
			continue
		}
		if !IsValidImageMediaType(img.MediaType) {
			skipped = append(skipped, fmt.Sprintf("%s（格式 %q 无法随消息传输）", img.Path, img.MediaType))
			continue
		}
		if int64(base64DecodedBytes(img.Data)) > MaxImageBytes {
			skipped = append(skipped, fmt.Sprintf("%s（超过单图上限 %d MiB）", img.Path, MaxImageBytes>>20))
			continue
		}
		// Pixel cost, not file size: a 0.87 MiB 30000x30000 PNG is 3.35 GiB decoded.
		// Same ceiling Read enforces, so a picture that would be refused there is not
		// smuggled in here — and an unmeasurable header is left to the byte gate
		// rather than refused, matching imagebudget.go's pricing rule.
		if px, ok := imageHeadPixels(img.Data); ok && px > maxImagePixelsPerImage {
			skipped = append(skipped, fmt.Sprintf("%s（%d 万像素，超过单图像素上限 %d 万）", img.Path, px/10_000, maxImagePixelsPerImage/10_000))
			continue
		}
		if present[img.Data] {
			continue // already visible to the model — no second copy
		}
		if seen >= MaxRequestImages {
			skipped = append(skipped, fmt.Sprintf("%s（本条消息图片数已达上限 %d）", img.Path, MaxRequestImages))
			continue
		}
		seen++
		blocks = append(blocks, TextBlock(fmt.Sprintf("[图片随本条消息直接送达 · %s]", img.Path)))
		blocks = append(blocks, ImageBlock(img.MediaType, img.Data))
		out.Attached++
	}

	if out.Attached > 0 {
		caption := fmt.Sprintf("【以上 %d 张图片已随本条消息直接送达，像素在消息中，无需调用 Read 即可看到画面。】", out.Attached)
		if len(skipped) > 0 {
			caption += "\n【未随消息送达的图片：" + strings.Join(skipped, "；") + "】"
		}
		// F378 (R377): the independent "direct send worked" signal. The FIRST delivery
		// for a model always logs (that is the proof R377 could not find in 856 lines
		// of production log), then every 10th; a text-only turn logs nothing at all.
		if recordVisionAttached(cfg, out.Attached) {
			visionLogAttached(scope, cfg, out.Attached, len(skipped))
		}
		return appendNoticeAt(msgs, targetIdx, blocks, caption), out
	}
	if len(skipped) > 0 {
		out.Withheld = "【图片未能随本条消息送达：" + strings.Join(skipped, "；") + "。请让用户按提示处理后重发，或用 Read 打开（同样可能失败）。】"
		// Nothing was deliverable while the model itself is not marked blind: the
		// reason is per-picture (oversized, malformed, over the count cap), so it is
		// named instead of being summarized as "unsupported".
		if recordVisionWithheld(cfg, len(skipped)) {
			visionLogWithheld(scope, cfg, len(skipped), VisionStateOf(key), "本张/批图片不可直传（"+firstSkipReason(skipped)+"）")
		}
		return appendNoticeAt(msgs, targetIdx, out.Withheld), out
	}
	return msgs, out
}

// firstSkipReason condenses the per-picture skip notes for one log line: the operator
// needs the KIND of refusal (over the cap / bad format / over the count), not every
// path spelled out — the paths are already in the model's notice.
func firstSkipReason(skipped []string) string {
	if len(skipped) == 0 {
		return "未说明"
	}
	s := skipped[0]
	if i := strings.Index(s, "（"); i >= 0 {
		if j := strings.Index(s[i:], "）"); j > 0 {
			return s[i+len("（") : i+j]
		}
	}
	return "未说明"
}

// appendNoticeAt adds blocks (and/or a caption string) to the user message at
// targetIdx (the message carrying this turn's attachment manifest). Mutating a
// copy keeps the caller's history intact — the same history is re-sent on the
// next request.
//
// When targetIdx is out of range, it falls back to the last RoleUser message or
// appends a new user message so callers never silently drop pixels/notices.
func appendNoticeAt(msgs []Message, targetIdx int, items ...any) []Message {
	var blocks []ContentBlock
	for _, it := range items {
		switch v := it.(type) {
		case string:
			if v != "" {
				blocks = append(blocks, TextBlock(v))
			}
		case []ContentBlock:
			blocks = append(blocks, v...)
		case ContentBlock:
			blocks = append(blocks, v)
		}
	}
	if len(blocks) == 0 {
		return msgs
	}
	out := make([]Message, len(msgs))
	copy(out, msgs)
	if targetIdx >= 0 && targetIdx < len(out) && out[targetIdx].Role == RoleUser {
		content := make([]ContentBlock, 0, len(out[targetIdx].Content)+len(blocks))
		content = append(content, out[targetIdx].Content...)
		content = append(content, blocks...)
		m := out[targetIdx]
		m.Content = content
		out[targetIdx] = m
		return out
	}
	for i := len(out) - 1; i >= 0; i-- {
		if out[i].Role != RoleUser {
			continue
		}
		content := make([]ContentBlock, 0, len(out[i].Content)+len(blocks))
		content = append(content, out[i].Content...)
		content = append(content, blocks...)
		m := out[i]
		m.Content = content
		out[i] = m
		return out
	}
	return append(out, Message{Role: RoleUser, Content: blocks})
}

// appendNotice adds blocks (and/or a caption string) to the LAST user message.
func appendNotice(msgs []Message, items ...any) []Message {
	return appendNoticeAt(msgs, -1, items...)
}

// noteVisionOutcome records what a failed request proved about cfg's model, and
// returns true when the failure was a vision refusal (so the adapter can also decide
// to retry without pixels — it does not, deliberately: see below).
//
// R361 scenario ②: "第一次: 试直传 ⇒ 400 ⇒ 记住；第二次: 只给路径 + 告知". The retry
// is NOT done inside one request: the turn already died, and silently re-running the
// same turn without the picture would hand the user an answer about an image the
// model never saw. The next turn is what benefits — VisionUnsupported makes
// applyTurnImages withhold pixels AND say why, so the model stops guessing.
func noteVisionOutcome(cfg Config, err error, attached int) bool {
	if err == nil {
		if attached > 0 {
			// Only a request that actually carried pixels proves vision support.
			MarkVisionSupported(VisionKey(cfg))
		}
		return false
	}
	if attached == 0 || !IsVisionRefusal(err) {
		return false
	}
	MarkVisionUnsupported(VisionKey(cfg))
	return true
}

// findTurnImageTarget scans backwards for the most recent RoleUser message whose
// BlockText content names any img.Path, returning its index or -1 if none matches.
//
// Tool-result text is not consulted: a picture named only inside a tool result was
// already returned by that tool. Scanning past tool_result/reminder user messages
// keeps TurnImages attached on Turn 2+ while preserving summarizer isolation (-1
// when no user message names any image path) (NC-02).
func findTurnImageTarget(msgs []Message, imgs []TurnImage) int {
	for i := len(msgs) - 1; i >= 0; i-- {
		if msgs[i].Role != RoleUser {
			continue
		}
		var b strings.Builder
		for _, blk := range msgs[i].Content {
			if blk.Type == BlockText {
				b.WriteString(blk.Text)
				b.WriteString("\n")
			}
		}
		text := b.String()
		if text == "" {
			continue
		}
		for _, img := range imgs {
			if img.Path != "" && strings.Contains(text, img.Path) {
				return i
			}
		}
	}
	return -1
}

// lastUserText returns the concatenated text of the LAST user message — the turn
// the host's manifest was appended to. Tool-result text is not consulted: a picture
// named only inside a tool result was already returned by that tool.
//
// It returns "" when there is no user message, which makes the "does this request
// name the picture" test fail closed (nothing attached).
func lastUserText(msgs []Message) string {
	for i := len(msgs) - 1; i >= 0; i-- {
		if msgs[i].Role != RoleUser {
			continue
		}
		var b strings.Builder
		for _, blk := range msgs[i].Content {
			if blk.Type == BlockText {
				b.WriteString(blk.Text)
				b.WriteString("\n")
			}
		}
		return b.String()
	}
	return ""
}

// VisionWithheldNotice is the sentence a host can show the operator when a turn's
// pixels could not be delivered. Exported so the 400 path and the pre-flight path
// explain the failure the same way instead of drifting.
func VisionWithheldNotice(model string) string {
	return fmt.Sprintf("当前模型（%s）不支持图片输入：本次消息里的图片没能送达模型。"+
		"请切换到支持视觉的模型后重发，或让模型用 Read 打开附件路径。", model)
}
