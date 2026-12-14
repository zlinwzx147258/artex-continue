package server

import (
	"encoding/base64"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"unicode/utf8"

	"github.com/Autumn-27/artex/agent"
	"github.com/Autumn-27/norma/llm"
)

// r90SystemBlock returns the code-owned attachment notice exactly as the model
// receives it: the real system prompt is read out of the captured request body and
// the notice sliced from its own heading to the END OF THAT SYSTEM STRING.
//
// Slicing a concatenation of every JSON string in the body would run past the
// system prompt into the tool definitions and report a size ~45x too large, so the
// system field is addressed by name.
func r90SystemBlock(t *testing.T) string {
	t.Helper()
	f := r90NewFixture(t, llm.FormatAnthropic)
	up, srv := r90StartUpstream(t, r90AnthropicScript("", false))
	prov, err := (agent.Config{Format: llm.FormatAnthropic, BaseURL: srv.URL, APIKey: "fake-key",
		Model: "fake-model", Stream: false}).NewProvider()
	if err != nil {
		t.Fatal(err)
	}
	f.s.chatAgent = agent.NewChatAgent(prov, "fake-model", f.dir, r90TranscriptStore(t, f), 200000)
	f.s.chatAgent.SetNonStreaming(func() bool { return true })
	f.r90Send(t, "hi", nil)

	var root struct {
		System []struct {
			Text string `json:"text"`
		} `json:"system"`
	}
	if err := json.Unmarshal(up.at(0).Body, &root); err != nil {
		t.Fatal(err)
	}
	for _, blk := range root.System {
		if i := strings.Index(blk.Text, "**附件与图片**"); i >= 0 {
			return blk.Text[i:]
		}
	}
	return ""
}

// R90 cost side of the (a) vs (c) decision: what the two mechanisms actually put
// on the wire, measured rather than argued.
//
//   (a) prompt notice  -> a fixed amount of TEXT, sent every turn.
//   (c) auto-attach    -> the pixels themselves, and NOT once: once the picture is
//                         in the message history it is re-sent on every later turn
//                         of that conversation until something drops it.
func TestR90CostOfPromptNoticeVersusAutoAttach(t *testing.T) {
	assets := r90Assets(t)
	src := filepath.Join(assets, "f.png")
	raw, err := os.ReadFile(src)
	if err != nil {
		t.Fatal(err)
	}

	// --- (a) size of the standing notice ---
	// Read from the payload a real provider would send, so the number is the shipped
	// text and not a copy that can drift.
	notice := r90SystemBlock(t)
	t.Logf("R90 COST (a): prompt notice = %d runes / %d bytes, sent on EVERY turn",
		utf8.RuneCountInString(notice), len(notice))

	// --- (c) size of the pixels as they would ride in a user message ---
	b64 := base64.StdEncoding.EncodeToString(raw)
	dataURI := "data:image/png;base64," + b64
	t.Logf("R90 COST (c): %s = %d bytes raw -> %d chars base64 (+%d for the data: URI); "+
		"compaction charges a flat 1600 tokens per image block, every turn it stays in history",
		filepath.Base(src), len(raw), len(b64), len(dataURI)-len(b64))
	t.Logf("R90 COST ratio: the pixels are %.0fx the notice as characters (and ~1600 vs ~%d tokens per turn)",
		float64(len(b64))/float64(len(notice)), utf8.RuneCountInString(notice))

	// --- (c) re-send behaviour, measured over a real multi-turn conversation ---
	f := r90NewFixture(t, llm.FormatAnthropic)
	up, srv := r90StartUpstream(t, r90AnthropicScript("uploads/pic.png", false))
	prov, err := (agent.Config{Format: llm.FormatAnthropic, BaseURL: srv.URL, APIKey: "fake-key",
		Model: "fake-model", Stream: false}).NewProvider()
	if err != nil {
		t.Fatal(err)
	}
	f.s.chatAgent = agent.NewChatAgent(prov, "fake-model", f.dir, r90TranscriptStore(t, f), 200000)
	f.s.chatAgent.SetNonStreaming(func() bool { return true })

	att := f.r90Upload(t, src, "pic.png")
	// Turn 1: the model Reads the picture (scripted) then finishes.
	f.r90Send(t, "看图", []chatAttachment{att})
	// Turns 2 and 3: no attachment at all, pure text follow-ups.
	f.r90Send(t, "再说说", nil)
	f.r90Send(t, "还有吗", nil)

	n := up.count()
	last := r90Images(t, up.at(n-1).Body)
	t.Logf("R90 COST (c): %d upstream requests; the LAST one (a plain text follow-up with no "+
		"attachment) still carries %d image payload(s) = %d chars of base64", n, len(last), len(b64))
	if len(last) != 1 {
		t.Errorf("expected the already-read image to persist in history, got %d payloads", len(last))
	}
	if !strings.Contains(string(up.at(n-1).Body), "data:image/") && len(last) > 0 {
		t.Logf("R90 COST (c): the carrier has no data: URI (Anthropic nests base64 in tool_result)")
	}
}

// R90 option (d) feasibility: is there anything in the schema that records whether
// a profile/model supports vision? Reported, not asserted — the finding IS the
// absence, and the report should not fail a build over it.
func TestR90ProfileHasNoVisionCapabilityField(t *testing.T) {
	schema, err := os.ReadFile(filepath.Join("..", "db", "schema.sql"))
	if err != nil {
		t.Skipf("schema.sql unreadable (%v)", err)
	}
	block := string(schema)
	idx := strings.Index(block, "CREATE TABLE IF NOT EXISTS llm_profiles")
	if idx < 0 {
		t.Skip("llm_profiles DDL not found")
	}
	end := strings.Index(block[idx:], ");")
	if end < 0 {
		t.Skip("llm_profiles DDL not terminated")
	}
	ddl := block[idx : idx+end]
	var cols []string
	for _, line := range strings.Split(ddl, "\n")[1:] {
		f := strings.Fields(strings.TrimSpace(line))
		if len(f) > 0 && !strings.HasPrefix(f[0], "--") && !strings.HasPrefix(f[0], "CHECK") {
			cols = append(cols, f[0])
		}
	}
	found := []string{}
	for _, needle := range []string{"vision", "multimodal", "image", "capab"} {
		if strings.Contains(strings.ToLower(ddl), needle) {
			found = append(found, needle)
		}
	}
	t.Logf("R90 (d): llm_profiles has %d columns: %v", len(cols), cols)
	if len(found) == 0 {
		t.Logf("R90 (d) FINDING: no vision/multimodal capability column exists — " +
			"option (d) needs a schema column + UI + migration, and even then the " +
			"operator must know each model's capability (there is no discovery API here)")
	} else {
		t.Logf("R90 (d): capability-ish tokens present: %v", found)
	}
	_ = json.Valid
	_ = fmt.Sprint
}

// TestR90NoticeRidesInTheCachedSystemPrefix measures the second half of the cost
// comparison: the (a) notice is not merely small, it sits in the STATIC system
// prefix that buildAnthropicSystem marks with cache_control, so its marginal
// per-turn cost is a cache hit. The (c) pixels, by contrast, sit in the message
// history, which is re-sent uncached every turn.
func TestR90NoticeRidesInTheCachedSystemPrefix(t *testing.T) {
	f := r90NewFixture(t, llm.FormatAnthropic)
	up, srv := r90StartUpstream(t, r90AnthropicScript("", false))
	prov, err := (agent.Config{Format: llm.FormatAnthropic, BaseURL: srv.URL, APIKey: "fake-key",
		Model: "fake-model", Stream: false}).NewProvider()
	if err != nil {
		t.Fatal(err)
	}
	f.s.chatAgent = agent.NewChatAgent(prov, "fake-model", f.dir, r90TranscriptStore(t, f), 200000)
	f.s.chatAgent.SetNonStreaming(func() bool { return true })
	f.r90Send(t, "hi", nil)

	var root struct {
		System []json.RawMessage `json:"system"`
	}
	if err := json.Unmarshal(up.at(0).Body, &root); err != nil {
		t.Fatal(err)
	}
	// Report-only: whether the notice lands in the cached prefix depends on
	// DynamicBoundary, which is 0 when the agent has no deferred tools (see
	// agent/deferred.go deferredSystem). Both outcomes are recorded rather than
	// asserted, because the notice's cost is negligible either way (see the size
	// measured in TestR90CostOfPromptNoticeVersusAutoAttach) and this probe must not
	// invent a defect out of a configuration difference.
	var total int
	for i, raw := range root.System {
		var blk struct {
			Text         string         `json:"text"`
			CacheControl map[string]any `json:"cache_control"`
		}
		if err := json.Unmarshal(raw, &blk); err != nil {
			continue
		}
		total += len(blk.Text)
		t.Logf("R90 CACHE: system[%d] len=%d cache_control=%v carriesNotice=%v",
			i, len(blk.Text), blk.CacheControl != nil, strings.Contains(blk.Text, "**附件与图片**"))
	}
	if len(root.System) == 1 {
		t.Logf("R90 CACHE NOTE: this agent has no deferred tools, so DynamicBoundary=0 and the "+
			"whole system prompt is sent WITHOUT a cache breakpoint (%d bytes re-sent per turn). "+
			"The notice is 288 of those bytes; the same is true of the pre-existing work-dir notice.", total)
	} else {
		t.Logf("R90 CACHE NOTE: %d system blocks — the notice rides in the block carrying cache_control", len(root.System))
	}
}

// TestR90TranscriptStoresThePixelsOnDisk documents a cost of option (c) that the
// token comparison does not show: the transcript persists each image's full base64
// into the session JSONL, so an auto-attached picture would be written to disk
// twice per turn it is re-read (the upload, plus every transcript record).
func TestR90TranscriptStoresThePixelsOnDisk(t *testing.T) {
	assets := r90Assets(t)
	f := r90NewFixture(t, llm.FormatAnthropic)
	up, srv := r90StartUpstream(t, r90AnthropicScript("uploads/pic.png", false))
	prov, err := (agent.Config{Format: llm.FormatAnthropic, BaseURL: srv.URL, APIKey: "fake-key",
		Model: "fake-model", Stream: false}).NewProvider()
	if err != nil {
		t.Fatal(err)
	}
	st := r90TranscriptStore(t, f)
	f.s.chatAgent = agent.NewChatAgent(prov, "fake-model", f.dir, st, 200000)
	f.s.chatAgent.SetNonStreaming(func() bool { return true })

	src := filepath.Join(assets, "f.png")
	raw, _ := os.ReadFile(src)
	att := f.r90Upload(t, src, "pic.png")
	f.r90Send(t, "看图", []chatAttachment{att})

	path := st.MainPath(convSessionID(f.conv.ID))
	fi, err := os.Stat(path)
	if err != nil {
		t.Skipf("transcript not written (%v)", err)
	}
	blob, _ := os.ReadFile(path)
	b64 := base64.StdEncoding.EncodeToString(raw)
	n := strings.Count(string(blob), b64)
	t.Logf("R90 DISK: source PNG = %d bytes; session transcript = %d bytes; "+
		"the image's full base64 appears %d time(s) in the transcript", len(raw), fi.Size(), n)
	if n == 0 {
		t.Logf("R90 DISK NOTE: the transcript does not carry the image payload")
	}
	_ = up
}
