package llm

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"iter"
	"strings"
	"testing"
)

// R100 wire-cost probe: what an AutoCompact boundary does to the OUTBOUND BODY,
// byte for byte, on each of the three adapters.
//
// F134/R83 counted image BLOCKS in the built request. A block count does not tell
// the operator what a turn costs: base64 in the body is re-sent on every turn, and
// the whole point of a boundary is that the bytes leave. This probe serializes the
// real adapter bodies with and without a boundary and reports the byte delta.

// r100BigImage builds a large, valid base64 payload (no decoding needed — the
// adapters only pass data through). The first 9 raw bytes encode a unique tag, so
// the payload's leading base64 characters are unique and can be counted reliably:
// the filler repeats by construction, so counting a filler substring overcounts.
func r100BigImage(tag int, n int) (b64, marker string) {
	head := []byte(fmt.Sprintf("R100%05d", tag))
	raw := make([]byte, n)
	copy(raw, head)
	for i := len(head); i < n; i++ {
		raw[i] = byte(i * 7 % 251)
	}
	enc := base64.StdEncoding.EncodeToString(raw)
	return enc, base64.StdEncoding.EncodeToString(head)[:12]
}

func r100ReadPair(id, b64 string) []Message {
	return []Message{
		{Role: RoleAssistant, Content: []ContentBlock{
			{Type: BlockToolUse, ID: id, Name: "Read", Input: []byte(`{"file_path":"shot.png"}`)},
		}},
		{Role: RoleUser, Content: []ContentBlock{
			ToolResultBlocks(id, []ContentBlock{
				TextBlock("[image shot.png · image/png · 900000 bytes · 1200x900 px]"),
				ImageBlock(ImagePNG, b64),
			}, false),
		}},
	}
}

// r100Body renders one adapter body for msgs.
func r100Body(t *testing.T, format Format, msgs []Message) []byte {
	t.Helper()
	cfg := Config{Model: "m", Format: format}
	p, err := NewProvider(cfg)
	if err != nil {
		t.Fatalf("provider %s: %v", format, err)
	}
	switch format {
	case FormatAnthropic:
		raw, err := p.(*anthropicProvider).buildBody(CompletionRequest{Messages: msgs}, false)
		return mustBody(t, raw, err)
	case FormatOpenAI:
		raw, err := p.(*openaiProvider).buildBody(CompletionRequest{Messages: msgs}, false)
		return mustBody(t, raw, err)
	case FormatOpenAIResponses:
		raw, err := p.(*openaiResponsesProvider).buildBody(CompletionRequest{Messages: msgs}, false)
		return mustBody(t, raw, err)
	}
	t.Fatalf("unhandled format %v", format)
	return nil
}

func mustBody(t *testing.T, raw []byte, err error) []byte {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
	return raw
}

// TestR100BoundaryRemovesPixelsFromEveryAdapterBody — the cost side of the
// AutoCompact trade. Six big images inside the working set, then the same history
// behind a boundary: the body must shrink by roughly the base64 payload.
func TestR100BoundaryRemovesPixelsFromEveryAdapterBody(t *testing.T) {
	const n = 6
	const imgBytes = 300 * 1024 // 300 KiB raw each -> 400 KB base64
	var msgs []Message
	msgs = append(msgs, UserText("look at my 6 screenshots"))
	payloads := make([]string, n)
	for i := range n {
		payloads[i], _ = r100BigImage(i, imgBytes)
		msgs = append(msgs, r100ReadPair(fmt.Sprintf("call%d", i), payloads[i])...)
	}
	msgs = append(msgs, UserText("now summarize"))

	for _, f := range []Format{FormatAnthropic, FormatOpenAI, FormatOpenAIResponses} {
		before := r100Body(t, f, msgs)

		// A boundary hides everything before the preserved tail. Keep only the final
		// user turn, so ALL six read pairs fall behind the boundary.
		bounded := []Message{
			BoundaryMessage(BoundaryMeta{Trigger: "auto", PreTokens: 99999, MessagesSummarized: 12}),
			{Role: RoleUser, Content: []ContentBlock{TextBlock("summary text")}},
			msgs[len(msgs)-1],
		}
		bounded = MessagesForAPI(bounded)
		after := r100Body(t, f, bounded)

		found := 0
		for _, pl := range payloads {
			found += strings.Count(string(before), pl)
		}
		delta := len(before) - len(after)
		t.Logf("R100 WIRE %-18s: working-set body %8d B (%d image payloads) -> post-boundary %7d B; "+
			"boundary reclaims %8d B (%.1f%%)",
			f, len(before), found, len(after), delta, 100*float64(delta)/float64(len(before)))

		if found != n {
			t.Fatalf("%s: working-set body carried %d payloads, want %d — the fixture is wrong", f, found, n)
		}
		if delta < n*len(payloads[0])*99/100 {
			t.Fatalf("%s: boundary reclaimed only %d of ~%d bytes — pixels did not leave", f, delta, n*len(payloads[0]))
		}
		for _, pl := range payloads {
			if strings.Contains(string(after), pl) {
				t.Fatalf("%s: a payload is STILL in the post-boundary body", f)
			}
		}
	}
}

// TestR100PixelsResendEveryTurn — the OTHER half of the cost: while no boundary
// fires, the pixels ride again on every single turn. This is what makes AutoCompact
// a net win rather than a pure loss, and what makes (c) auto-attach expensive.
func TestR100PixelsResendEveryTurn(t *testing.T) {
	const imgBytes = 12420 // the R90 fixture size, for comparability
	b64, _ := r100BigImage(0, imgBytes)
	const turns = 8

	msgs := []Message{UserText("look at this")}
	msgs = append(msgs, r100ReadPair("call0", b64)...)

	var cumulative int
	var last int
	for i := range turns {
		last = len(r100Body(t, FormatAnthropic, msgs))
		cumulative += last
		msgs = append(msgs,
			Message{Role: RoleAssistant, Content: []ContentBlock{TextBlock("ok")}},
			UserText(fmt.Sprintf("follow-up %d", i)),
		)
	}
	t.Logf("R100 RESEND: 1 image of %d B raw -> per-turn body %d B held flat across %d turns; "+
		"cumulative bytes over %d turns = %d (%.1f MB)",
		imgBytes, last, turns, turns, cumulative, float64(cumulative)/1e6)
	t.Logf("R100 RESEND: the same image costs %d B of upload and %d B of RE-SEND per subsequent turn",
		len(b64), last)
}

// r100StubProvider is only here so the file compiles standalone if the adapter
// shape changes.
type r100StubProvider struct{}

func (r100StubProvider) Name() string { return "stub" }
func (r100StubProvider) Complete(context.Context, CompletionRequest) (Message, string, Usage, error) {
	return Message{}, "", Usage{}, nil
}
func (r100StubProvider) Stream(context.Context, CompletionRequest) iter.Seq2[StreamEvent, error] {
	return func(yield func(StreamEvent, error) bool) {}
}

var _ = json.Marshal
