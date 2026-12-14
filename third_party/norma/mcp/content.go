package mcp

import (
	"encoding/base64"
	"fmt"
	"net/http"
	"strings"

	"github.com/Autumn-27/norma/llm"
	"github.com/Autumn-27/norma/tool"
)

// Content is one entry of an MCP tool result's `content` list.
//
// The MCP spec (2025-06-18, and 2024-11-05 before it) allows four block types in
// a tool result: text, image, audio, and resource. Both clients in this repo used
// to decode only {type,text}, which silently discarded everything else — an
// image-only MCP tool (a browser/screenshot server) returned a completely empty
// result and the model saw a tool that had apparently done nothing, with no
// error anywhere to explain it. This type decodes every field the spec defines so
// the drop cannot recur by omission; DecodeContent decides what to do with each.
type Content struct {
	Type string `json:"type"`

	// text
	Text string `json:"text"`

	// image and audio: base64 payload plus its media type.
	Data     string `json:"data"`
	MimeType string `json:"mimeType"`

	// resource_link: a link to a resource the client may fetch, rather than an
	// inlined copy of it. R103: the spec's FIFTH tool-result content type, and
	// the one this struct had no field for — it carries no `text`, so it fell
	// into the default branch and contributed nothing, which is the exact silent
	// drop this decoder exists to prevent.
	URI         string `json:"uri"`
	Name        string `json:"name"`
	Description string `json:"description"`

	// resource: an embedded resource. The spec's text resource carries `text`;
	// a blob resource carries base64 `blob` plus `mimeType`.
	Resource *ContentResource `json:"resource"`
}

// ContentResource is the `resource` field of an embedded-resource content block.
type ContentResource struct {
	URI      string `json:"uri"`
	MimeType string `json:"mimeType"`
	Text     string `json:"text"`
	Blob     string `json:"blob"`
}

// DecodeContent converts an MCP tool result's content list into ARTEX content.
//
// It returns the concatenated text, uncapped — each client applies its own
// output cap (tool.Capture / actool.Capture), so the cap semantics stay exactly
// where they were — plus the extra non-text blocks the result must also carry
// (an image and its caption, or an honest notice for content ARTEX cannot hand to
// a model). Callers append `extra` after the text block; a caller that can only
// return a string renders each extra block as a placeholder instead.
//
// Text-only results are converted exactly as before, byte for byte.
func DecodeContent(blocks []Content) (string, []llm.ContentBlock) {
	var text string
	var extra []llm.ContentBlock
	for _, blk := range blocks {
		switch blk.Type {
		case "image":
			extra = append(extra, imageBlocks(blk.Data, blk.MimeType, "MCP image")...)
		case "resource":
			if blk.Resource == nil {
				extra = append(extra, llm.TextBlock(
					"[MCP tool returned an embedded resource with no resource object; nothing to show]"))
				continue
			}
			// A text resource is ordinary tool text: it joins the same buffer so
			// the text path is unchanged for it.
			text += blk.Resource.Text
			if blk.Resource.Blob != "" {
				label := "MCP resource"
				if blk.Resource.URI != "" {
					label = "MCP resource " + blk.Resource.URI
				}
				extra = append(extra, imageBlocks(blk.Resource.Blob, blk.Resource.MimeType, label)...)
				continue
			}
			// R114: neither `text` nor `blob` — a URI-only resource object, which
			// is a shape real servers emit. `text += ""` plus no extra branch
			// dropped the block from BOTH outputs, which is the same silent-drop
			// class the resource_link case above was added to end, reappearing one
			// branch over. The bytes are not inlined, so report the reference.
			if strings.TrimSpace(blk.Resource.Text) == "" {
				uri := strings.TrimSpace(blk.Resource.URI)
				extra = append(extra, llm.TextBlock(fmt.Sprintf(
					"[MCP tool returned an embedded resource with no inline data%s; ARTEX cannot fetch it, "+
						"so open it directly if the URI is a path you can read]",
					embeddedResourceSuffix(uri, blk.Resource.MimeType))))
			}
		case "resource_link":
			// The resource is referenced, not inlined: ARTEX has no fetcher for
			// an arbitrary URI here, so the bytes cannot travel. Report the link
			// instead of dropping the block (R103) — the model then knows the tool
			// produced a resource rather than nothing, and can Read it if the URI
			// is a local file path.
			label := blk.URI
			if label == "" {
				label = orDefault(blk.Name, "(no uri)")
			}
			// R114: the name may only be appended when `label` did NOT already
			// fall back to it, otherwise the notice renders the same name twice
			// ("resource link (report.txt): report.txt").
			nameSuffix := ""
			if blk.URI != "" {
				nameSuffix = linkNameSuffix(blk.Name)
			}
			extra = append(extra, llm.TextBlock(fmt.Sprintf(
				"[MCP tool returned a resource link%s: %s — ARTEX does not fetch resource links, "+
					"so open it directly if the URI is a path you can read]",
				nameSuffix, label)))
		case "audio":
			// ARTEX's content model has no audio block and no adapter can render
			// one, so the bytes cannot travel. Say so instead of dropping the
			// block: the model then knows the tool produced audio rather than
			// nothing, and the operator learns why it is absent.
			extra = append(extra, llm.TextBlock(fmt.Sprintf(
				"[MCP tool returned %s audio (%d bytes). ARTEX cannot pass audio to the model, so only this "+
					"notice is shown.]",
				orDefault(blk.MimeType, "unspecified"), decodedSize(blk.Data))))
		default:
			// text, and any type a future spec adds (an unknown type still has a
			// `text` field far more often than not, and the original decoder
			// treated every block as text).
			text += blk.Text
		}
	}
	return text, extra
}

// Placeholder describes a non-text block produced by DecodeContent without
// exposing its payload, for callers whose API can only return a string (the
// backend batch path, Client.Call). Without it those callers would report an
// image-returning tool as having returned nothing.
func Placeholder(b llm.ContentBlock) string {
	switch b.Type {
	case llm.BlockImage:
		mt := b.MediaType
		if mt == "" {
			mt = "image"
		}
		return fmt.Sprintf("[image %s %d bytes]", mt, decodedSize(b.Data))
	case llm.BlockText:
		return b.Text
	}
	return ""
}

// imageBlocks converts one base64 MCP image payload into a caption plus an
// llm image block, mirroring the Read tool's readImageResult: that is the path
// R100 verified end to end (source bytes -> adapter -> wire), so an MCP image
// rides the same, already-proven pipeline.
//
// Every failure mode returns a text notice rather than dropping the block: a
// silent empty result is the defect being fixed, and a notice costs the model
// nothing while telling it (and the operator) what happened. Sizes are checked
// against the decoded payload, not the base64 length, because that is what
// providers bound and what MaxImageBytes documents.
func imageBlocks(data, mimeType, label string) []llm.ContentBlock {
	if strings.TrimSpace(data) == "" {
		return []llm.ContentBlock{llm.TextBlock(fmt.Sprintf("[%s: empty image data, nothing to show]", label))}
	}
	// Cheap pre-decode gate (R103): the authoritative check below compares the
	// DECODED length, but it used to run only after decodePayload had already
	// materialised the whole payload — a server declaring a 40 MiB image made the
	// process allocate the ~54 MiB base64-decoded copy before the limit was
	// consulted. Everything over the limit is rejected either way with the same
	// notice, so consulting the size first is behaviour-preserving and removes the
	// allocation amplification. The bound is deliberately generous (+1024) to
	// absorb padding, whitespace and a data-URI prefix; a payload that slips past
	// it is still caught by the exact check on the decoded bytes below.
	if len(data) > (llm.MaxImageBytes/3)*4+1024 {
		return []llm.ContentBlock{llm.TextBlock(fmt.Sprintf(
			"[%s not shown — %d bytes of base64 exceeds the %d byte (%d MiB) per-image limit]",
			label, len(data), llm.MaxImageBytes, llm.MaxImageBytes>>20))}
	}
	raw, err := decodePayload(data)
	if err != nil {
		return []llm.ContentBlock{llm.TextBlock(fmt.Sprintf(
			"[%s not shown — its base64 data is malformed: %v]", label, err))}
	}
	if len(raw) > llm.MaxImageBytes {
		return []llm.ContentBlock{llm.TextBlock(fmt.Sprintf(
			"[%s not shown — %d bytes exceeds the %d byte (%d MiB) per-image limit]",
			label, len(raw), llm.MaxImageBytes, llm.MaxImageBytes>>20))}
	}
	// The declared media type is advisory: a server may omit it, or label a JPEG
	// as image/jpg, or lie. Trust it only when it is one of the four formats every
	// adapter can serialize, otherwise sniff the bytes (http.DetectContentType
	// reads at most 512 bytes and allocates nothing extra).
	mt := llm.ImageMediaType(strings.ToLower(strings.TrimSpace(mimeType)))
	if mt == "image/jpg" {
		mt = llm.ImageJPEG
	}
	if !llm.IsValidImageMediaType(mt) {
		mt = llm.ImageMediaType(http.DetectContentType(raw))
	}
	if !llm.IsValidImageMediaType(mt) {
		return []llm.ContentBlock{llm.TextBlock(fmt.Sprintf(
			"[%s not shown — %d bytes of %q are not one of the image formats the model providers accept "+
				"(png/jpeg/gif/webp); convert it first]",
			label, len(raw), orDefault(mimeType, "unknown type")))}
	}
	// F181 (R138): the byte caps above bound the ENCODED payload, which is
	// independent of the decoded size — a legal 30000x30000 PNG is 0.87 MiB and
	// decodes to 3.35 GiB. An MCP server is the least trusted source of bytes in
	// the pipeline, so it gets the same header-only geometry gate the Read tool
	// applies; tool.ImageGeometryError owns the thresholds so the two cannot
	// drift on what "too big" means.
	if reason := tool.ImageGeometryError(raw); reason != "" {
		return []llm.ContentBlock{llm.TextBlock(fmt.Sprintf(
			"[%s not shown — %s. The per-image limit bounds the encoded size, not the decoded one, so "+
				"this image is refused before it can be handed to a model]", label, reason))}
	}
	caption := fmt.Sprintf("[%s · %s · %d bytes]", label, mt, len(raw))
	return []llm.ContentBlock{llm.TextBlock(caption), llm.ImageBlock(mt, base64.StdEncoding.EncodeToString(raw))}
}

// decodePayload accepts the base64 variants a server may emit: padded or
// unpadded, and the URL-safe alphabet. Each MCP server's SDK encodes its own
// way, and refusing a valid image over a missing "=" would be a needless
// capability gap.
func decodePayload(data string) ([]byte, error) {
	data = strings.TrimSpace(data)
	// A data URI is not the spec's shape, but it is a common server quirk, and
	// base64.StdEncoding would choke on the "data:…;base64," prefix.
	if i := strings.Index(data, ";base64,"); i >= 0 {
		data = data[i+len(";base64,"):]
	}
	enc := base64.StdEncoding
	if strings.ContainsAny(data, "-_") {
		enc = base64.URLEncoding
	}
	if len(data)%4 != 0 {
		enc = enc.WithPadding(base64.NoPadding)
	}
	return enc.DecodeString(data)
}

// decodedSize reports a base64 payload's decoded size without allocating a
// decoded copy, for placeholders and notices that only need the number.
//
// R103: the arithmetic has to agree with decodePayload, which accepts three
// shapes this function used to ignore — surrounding whitespace, a data-URI
// prefix, and unpadded base64. Ignoring them made the reported sizes wrong: an
// audio block whose payload is "aGk" (really 2 bytes) was announced as "0 bytes",
// and "data:audio/wav;base64,AAAA" (really 3) as 18. The same normalisation is
// applied first, then the remainder groups are counted, so the number matches a
// real decode for every input decodePayload accepts. A length of %4 == 1 is not
// decodable at all and reports 0, as before.
//
// R114: trimming the ENDS is not enough — base64.StdEncoding.DecodeString SKIPS
// embedded '\r' and '\n', so any folded payload (RFC 2045 wraps at 76 columns,
// and CRLF is the common spelling) was still measured wrong: "AA\nAA" reported 0
// bytes where the decoder returns 3, and "AA\r\nAA" reported 4. Every CR/LF is
// therefore removed, not just the surrounding ones, which is exactly the set the
// decoder discards. Other interior bytes (a stray space, say) are left alone:
// the decoder rejects them too, so decodePayload errors there and the size is
// never consulted.
func decodedSize(data string) int {
	data = strings.TrimSpace(data)
	if i := strings.Index(data, ";base64,"); i >= 0 {
		data = data[i+len(";base64,"):]
	}
	if strings.ContainsAny(data, "\r\n") {
		data = strings.NewReplacer("\r", "", "\n", "").Replace(data)
	}
	// Padding carries no payload, so it is stripped before measuring; counting the
	// '=' characters as data is what made the padded forms report 3 for a 2-byte
	// payload (aGk=) and 15 for a 13-byte one.
	data = strings.TrimRight(data, "=")
	n := len(data) / 4 * 3
	switch len(data) % 4 {
	case 1:
		return 0 // not a valid base64 length; nothing was decodable
	case 2:
		n++
	case 3:
		n += 2
	}
	return n
}

func orDefault(s, def string) string {
	if strings.TrimSpace(s) == "" {
		return def
	}
	return s
}

// linkNameSuffix renders the optional display name of a resource_link block so
// the notice reads naturally whether or not the server supplied one.
func linkNameSuffix(name string) string {
	if strings.TrimSpace(name) == "" {
		return ""
	}
	return " (" + name + ")"
}

// embeddedResourceSuffix names the identifying fields of an embedded resource
// that carried no inline data, so the notice says WHICH resource vanished
// instead of just announcing that one did. Empty when the server supplied
// neither, in which case there is nothing useful to add.
func embeddedResourceSuffix(uri, mimeType string) string {
	switch {
	case uri != "" && strings.TrimSpace(mimeType) != "":
		return fmt.Sprintf(" (%s, %s)", uri, mimeType)
	case uri != "":
		return " (" + uri + ")"
	case strings.TrimSpace(mimeType) != "":
		return " (" + mimeType + ")"
	}
	return ""
}
