package llm

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"image/color"
	"image/png"
	"os"
	"os/exec"
	"strconv"
	"strings"
	"testing"
	"time"
)

// F231 / 目标③: the vision path previously had ZERO real-provider coverage.
//
// Every image test in this package builds a body with `buildBody` and asserts on
// the JSON, or points the provider at an httptest server that answers with a
// canned completion. That proves the base64 blob reaches the wire byte-for-byte.
// It does NOT prove that a real vision provider ACCEPTS the request, and it
// certainly does not prove the model actually sees the picture — a fake upstream
// echoes whatever it is told to echo. This file closes that gap and only that
// gap; it does not restate what the httptest suites already pin.
//
// Two tests, with two different jobs:
//
//   - TestVisionBlockSerializationAllProviders — no network, no cost, always
//     runs. Pins the wire shape of all three formats against ONE shared fixture,
//     and proves the fixture really is the 32x32 red PNG the E2E test relies on.
//   - TestVisionE2ERealProvider — a REAL, BILLABLE provider call. Skipped unless
//     ARTEX_VISION_E2E=1. Never make this the default: `go test ./llm/` must not
//     spend money.

// visionRedPNG32B64 is a 32x32 solid pure-red PNG as raw base64 (deliberately
// NOT a data: URI — that is what ContentBlock.Data carries, and each adapter
// builds its own prefix). 101 bytes on the wire, far inside MaxImageBytes.
//
// Generated with the standard library only (image/png), so the fixture has no
// external provenance, no binary blob in the tree, and no dependency. The colour
// is the verifiable content: a model that receives these pixels has exactly one
// defensible answer to "what colour is this?".
const visionRedPNG32B64 = "iVBORw0KGgoAAAANSUhEUgAAACAAAAAgCAIAAAD8GO2jAAAALElEQVR4nOzNsQ0AAAQAQRH7r0xlBInivvruquO23AEAAAAAAAAAAADfgRkAyCQBQoq4IUwAAAAASUVORK5CYII="

// visionFixtureError decodes the fixture and reports why it is unusable, or ""
// when it is exactly a 32x32 image whose every pixel is pure red. Kept separate
// from the assertions so a broken fixture reads as a fixture bug rather than a
// model or adapter bug — the two have completely different meanings in a report.
func visionFixtureError() string {
	raw, err := base64.StdEncoding.DecodeString(visionRedPNG32B64)
	if err != nil {
		return fmt.Sprintf("fixture is not valid base64: %v", err)
	}
	cfg, err := png.DecodeConfig(bytes.NewReader(raw))
	if err != nil {
		return fmt.Sprintf("fixture is not a decodable PNG: %v", err)
	}
	if cfg.Width != 32 || cfg.Height != 32 {
		return fmt.Sprintf("fixture is %dx%d, want 32x32", cfg.Width, cfg.Height)
	}
	img, err := png.Decode(bytes.NewReader(raw))
	if err != nil {
		return fmt.Sprintf("fixture failed full decode: %v", err)
	}
	for y := 0; y < 32; y++ {
		for x := 0; x < 32; x++ {
			if want := (color.RGBA{R: 255, A: 255}); color.RGBAModel.Convert(img.At(x, y)).(color.RGBA) != want {
				return fmt.Sprintf("fixture pixel (%d,%d) = %v, want pure red %v", x, y, img.At(x, y), want)
			}
		}
	}
	return ""
}

// visionQuestion is the prompt both tests send. It asks for a single word so the
// assertion can be an exact-ish match instead of a fuzzy similarity score, and
// it names the colour space so a model cannot answer "a nice warm colour".
const visionQuestion = "What color is this image? Answer with one word."

// visionMaxTokens reads ARTEX_VISION_E2E_MAX_TOKENS, defaulting to 2048. See the
// call site for why the default is deliberately larger than a one-word answer:
// on a reasoning profile the budget is shared with thinking, and a cap sized for
// the answer alone truncates the reasoning and yields an empty response.
func visionMaxTokens(t *testing.T) int {
	t.Helper()
	v := strings.TrimSpace(os.Getenv("ARTEX_VISION_E2E_MAX_TOKENS"))
	if v == "" {
		return 2048
	}
	n, err := strconv.Atoi(v)
	if err != nil || n <= 0 {
		t.Fatalf("ARTEX_VISION_E2E_MAX_TOKENS=%q is not a positive integer", v)
	}
	return n
}

// visionRefusalMarkers are answers that mean the model did NOT receive usable
// pixels. A provider that 200s with a refusal is the exact failure mode a
// byte-level httptest assertion cannot detect, so it is checked explicitly.
var visionRefusalMarkers = []string{
	"cannot see", "can't see", "can not see", "unable to see",
	"no image", "don't see", "do not see", "not able to see",
	"i'm sorry", "i am sorry", "no picture", "image is not",
}

// TestVisionBlockSerializationAllProviders pins the wire shape of an image block
// for all three formats against a single fixture. It is the structural twin of
// the E2E test below: if this fails the real call was never going to work, and
// if the E2E test fails while this passes the fault is upstream, not here.
func TestVisionBlockSerializationAllProviders(t *testing.T) {
	if why := visionFixtureError(); why != "" {
		t.Fatalf("test fixture is invalid, so no assertion below would mean anything: %s", why)
	}

	wantURI := "data:" + string(ImagePNG) + ";base64," + visionRedPNG32B64
	msgs := []Message{UserImage(ImagePNG, visionRedPNG32B64, visionQuestion)}

	// decode sends the request through the REAL buildBody of the given format and
	// returns the parsed body as a generic map, so the assertions read the wire
	// document rather than a Go struct that could drift from it.
	decode := func(t *testing.T, format Format) map[string]any {
		t.Helper()
		p := providerFor(t, format)
		var raw []byte
		var err error
		switch v := p.(type) {
		case *openaiProvider:
			raw, err = v.buildBody(CompletionRequest{Messages: msgs}, false)
		case *openaiResponsesProvider:
			raw, err = v.buildBody(CompletionRequest{Messages: msgs}, false)
		case *anthropicProvider:
			raw, err = v.buildBody(CompletionRequest{Messages: msgs}, false)
		default:
			t.Fatalf("%s: unexpected provider type %T", format, p)
		}
		if err != nil {
			t.Fatalf("%s: buildBody: %v", format, err)
		}
		var body map[string]any
		if err := json.Unmarshal(raw, &body); err != nil {
			t.Fatalf("%s: body is not JSON: %v (%s)", format, err, raw)
		}
		return body
	}

	// firstUserParts returns the multimodal `content` array of the first user
	// message, for the two formats that spell it "messages".
	firstUserParts := func(t *testing.T, format Format, body map[string]any, key string) []any {
		t.Helper()
		list, ok := body[key].([]any)
		if !ok || len(list) == 0 {
			t.Fatalf("%s: %q is missing or empty: %v", format, key, body[key])
		}
		msg := list[0].(map[string]any)
		parts, ok := msg["content"].([]any)
		if !ok {
			t.Fatalf("%s: message content is not the multimodal array form: %#v", format, msg["content"])
		}
		return parts
	}

	t.Run("openai-chat-completions", func(t *testing.T) {
		parts := firstUserParts(t, FormatOpenAI, decode(t, FormatOpenAI), "messages")
		var sawImage, sawText bool
		for _, p := range parts {
			part := p.(map[string]any)
			switch part["type"] {
			case "text":
				sawText = part["text"] == visionQuestion
			case "image_url":
				// Chat Completions nests the URI in an object; the Responses API
				// does not, and that difference is the point of this assertion.
				obj, ok := part["image_url"].(map[string]any)
				if !ok {
					t.Fatalf("image_url is not an object: %#v", part["image_url"])
				}
				sawImage = obj["url"] == wantURI
			}
		}
		if !sawImage {
			t.Fatalf("no image_url part carrying the exact data URI; parts=%#v", parts)
		}
		if !sawText {
			t.Fatalf("the question text was dropped from the multimodal turn; parts=%#v", parts)
		}
	})

	t.Run("openai-responses", func(t *testing.T) {
		body := decode(t, FormatOpenAIResponses)
		list, ok := body["input"].([]any)
		if !ok || len(list) == 0 {
			t.Fatalf("input is missing or empty: %v", body["input"])
		}
		parts, ok := list[0].(map[string]any)["content"].([]any)
		if !ok {
			t.Fatalf("input content is not the multimodal array form: %#v", list[0])
		}
		var sawImage bool
		for _, p := range parts {
			part := p.(map[string]any)
			if part["type"] != "input_image" {
				continue
			}
			// Responses' image_url is a FLAT string, not {"url": ...}.
			if got, _ := part["image_url"].(string); got != wantURI {
				t.Fatalf("input_image.image_url = %q, want %q", got, wantURI)
			}
			sawImage = true
		}
		if !sawImage {
			t.Fatalf("no input_image part; parts=%#v", parts)
		}
	})

	t.Run("anthropic-messages", func(t *testing.T) {
		parts := firstUserParts(t, FormatAnthropic, decode(t, FormatAnthropic), "messages")
		var sawImage bool
		for _, p := range parts {
			part := p.(map[string]any)
			if part["type"] != "image" {
				continue
			}
			src, ok := part["source"].(map[string]any)
			if !ok {
				t.Fatalf("image block has no nested source object: %#v", part)
			}
			if src["type"] != "base64" {
				t.Fatalf(`source.type = %v, want "base64"`, src["type"])
			}
			if src["media_type"] != string(ImagePNG) {
				t.Fatalf("source.media_type = %v, want %v", src["media_type"], ImagePNG)
			}
			if src["data"] != visionRedPNG32B64 {
				t.Fatalf("source.data does not carry the fixture base64 verbatim")
			}
			sawImage = true
		}
		if !sawImage {
			t.Fatalf("no image block; parts=%#v", parts)
		}
	})
}

// providerFor builds a real provider for format. The key is a placeholder: these
// structural tests never dial out, and no real credential may appear in the tree.
func providerFor(t *testing.T, format Format) Provider {
	t.Helper()
	p, err := NewProvider(Config{
		Format:  format,
		BaseURL: "http://127.0.0.1:1/never-dialed",
		APIKey:  "test-placeholder-not-a-credential",
		Model:   "vision-structural",
	})
	if err != nil {
		t.Fatalf("%s: NewProvider: %v", format, err)
	}
	return p
}

// ---------- real-provider E2E ----------

// visionEndpoint is one resolved real provider target. APIKey is read from the
// environment or the database at run time and is never logged; only its LENGTH
// is ever printed, which is enough to prove a credential was present.
type visionEndpoint struct {
	Source  string // human-readable provenance, e.g. "profile 4 (llm_profiles)"
	Format  Format
	BaseURL string
	Model   string
	APIKey  string
}

// redacted renders the endpoint safely for t.Logf.
func (e visionEndpoint) redacted() string {
	return fmt.Sprintf("%s format=%s base_url=%s model=%s api_key=<%d bytes, redacted>",
		e.Source, e.Format, e.BaseURL, e.Model, len(e.APIKey))
}

// resolveVisionEndpoint finds the real provider to call, or skips with a reason
// that names the exact missing variable. Two sources, in order:
//
//  1. Explicit endpoint vars — portable, no database, works for any operator:
//     ARTEX_VISION_E2E_FORMAT / _BASE_URL / _MODEL / _API_KEY.
//  2. A profile id (ARTEX_VISION_E2E_PROFILE) resolved from llm_profiles by
//     shelling out to psql. This is the production-faithful path: it exercises
//     the exact profile row the live deployment uses. It needs psql and a DSN
//     (ARTEX_PG_DSN) on PATH, and skips — never fails — when either is absent.
//
// Neither path hardcodes a credential, and this package deliberately gains no
// database dependency for a test that runs by hand.
func resolveVisionEndpoint(t *testing.T) visionEndpoint {
	t.Helper()

	if format := os.Getenv("ARTEX_VISION_E2E_FORMAT"); format != "" {
		ep := visionEndpoint{
			Source:  "env ARTEX_VISION_E2E_*",
			Format:  Format(format),
			BaseURL: os.Getenv("ARTEX_VISION_E2E_BASE_URL"),
			Model:   os.Getenv("ARTEX_VISION_E2E_MODEL"),
			APIKey:  os.Getenv("ARTEX_VISION_E2E_API_KEY"),
		}
		switch ep.Format {
		case FormatAnthropic, FormatOpenAI, FormatOpenAIResponses:
		default:
			t.Fatalf("ARTEX_VISION_E2E_FORMAT=%q is not one of anthropic|openai|openai-responses", ep.Format)
		}
		if ep.Model == "" || ep.APIKey == "" {
			t.Fatalf("ARTEX_VISION_E2E_FORMAT is set but ARTEX_VISION_E2E_MODEL and/or ARTEX_VISION_E2E_API_KEY is empty")
		}
		return ep
	}

	id := strings.TrimSpace(os.Getenv("ARTEX_VISION_E2E_PROFILE"))
	if id == "" {
		t.Skip("ARTEX_VISION_E2E=1 but neither ARTEX_VISION_E2E_PROFILE nor ARTEX_VISION_E2E_FORMAT is set; " +
			"nothing to call")
	}
	n, err := strconv.ParseInt(id, 10, 64)
	if err != nil || n <= 0 {
		t.Fatalf("ARTEX_VISION_E2E_PROFILE=%q is not a positive integer profile id", id)
	}
	dsn := strings.TrimSpace(os.Getenv("ARTEX_PG_DSN"))
	if dsn == "" {
		t.Skip("ARTEX_VISION_E2E_PROFILE is set but ARTEX_PG_DSN is empty, so the profile row cannot be read")
	}
	psql, err := exec.LookPath("psql")
	if err != nil {
		t.Skipf("ARTEX_VISION_E2E_PROFILE is set but psql is not on PATH, so the profile row cannot be read: %v", err)
	}

	// -A unaligned, -t tuples only, -F unit separator: one row, four fields, no
	// header, no padding. The id is an integer (validated above), so it cannot
	// inject SQL, and the statement is a single SELECT.
	cmd := exec.Command(psql, dsn,
		"-A", "-t", "-F", "\x1f",
		// Read-only by construction: the FIRST statement turns the session
		// read-only, so even a typo in the SELECT cannot write to a database this
		// test does not own. Operators legitimately point this at a live
		// deployment's llm_profiles (that is what makes the call
		// production-faithful), so the harness must not be able to mutate it.
		"-c", "SET default_transaction_read_only=on;",
		"-c", fmt.Sprintf("SET statement_timeout='15s'; SELECT format, coalesce(base_url,''), model, api_key FROM llm_profiles WHERE id = %d;", n),
	)
	cmd.Env = append(os.Environ(), "PGCLIENTENCODING=UTF8")
	out, err := cmd.Output()
	if err != nil {
		// Not t.Fatalf: an unreachable database is an environment fact, not a
		// regression in the vision path, and a red build here would be a lie.
		t.Skipf("could not read profile %d from llm_profiles (psql: %v)", n, err)
	}
	var row string
	for _, line := range strings.Split(string(out), "\n") {
		if strings.TrimSpace(line) != "" && !strings.HasPrefix(strings.TrimSpace(line), "SET") {
			row = strings.TrimRight(line, "\r")
			break
		}
	}
	fields := strings.Split(row, "\x1f")
	if row == "" || len(fields) != 4 {
		t.Skipf("profile %d not found in llm_profiles (got %d fields)", n, len(fields))
	}
	ep := visionEndpoint{
		Source:  fmt.Sprintf("profile %d (llm_profiles)", n),
		Format:  Format(fields[0]),
		BaseURL: fields[1],
		Model:   fields[2],
		APIKey:  fields[3],
	}
	if ep.APIKey == "" {
		t.Skipf("profile %d has no api_key stored, so no real call is possible", n)
	}
	return ep
}

// TestVisionE2ERealProvider is the one test in this package that spends money.
//
// It is gated behind ARTEX_VISION_E2E=1 on purpose. The whole point of the
// gate is that `go test ./llm/` — which CI and every developer runs — must stay
// free, so this test can never be the reason a build is expensive. Exactly ONE
// provider call is made per run; there is no retry loop here, because a retry
// would multiply the bill to hide a failure the operator needs to see.
//
// What it proves that no httptest can: a real vision model, over a real network,
// receiving the real serialized block, returns the colour of the picture. A 200
// with a refusal ("I cannot see any image") is treated as a failure — that is
// precisely the "the wire was fine but the model saw nothing" mode that the
// byte-level suites are blind to.
func TestVisionE2ERealProvider(t *testing.T) {
	if os.Getenv("ARTEX_VISION_E2E") == "" {
		t.Skip("ARTEX_VISION_E2E not set — real provider call skipped (costs money)")
	}

	// Fixture integrity first. If this is wrong, every assertion below is
	// meaningless and the report would blame the wrong component.
	if why := visionFixtureError(); why != "" {
		t.Fatalf("test fixture is invalid: %s", why)
	}

	ep := resolveVisionEndpoint(t)
	t.Logf("F231 real vision E2E: %s", ep.redacted())

	provider, err := NewProvider(Config{
		Format:               ep.Format,
		BaseURL:              ep.BaseURL,
		APIKey:               ep.APIKey,
		Model:                ep.Model,
		MaxRetries:           -1, // no dial retries: one call, one bill
		EmptyResponseRetries: -1,
	})
	if err != nil {
		t.Fatalf("NewProvider(%s): %v", ep.Format, err)
	}

	// 60s: a real vision call legitimately takes seconds, and a cold gateway
	// longer. Bounded so a hung endpoint fails the test instead of the suite.
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()

	started := time.Now()
	msg, stop, usage, err := provider.Complete(ctx, CompletionRequest{
		Messages: []Message{UserImage(ImagePNG, visionRedPNG32B64, visionQuestion)},
		// ARTEX_VISION_E2E_MAX_TOKENS, default 2048.
		//
		// The cap is bigger than a one-word answer needs ON PURPOSE, and the reason
		// is measured, not guessed. First attempt: max_tokens=32, and the real call
		// (profile 4, anthropic format) returned HTTP 200 with input_tokens=219, an
		// answer of "" and stop_reason="max_tokens". The image was accepted; the
		// model simply spent the entire budget before emitting any text block,
		// because the profile runs reasoning_effort=max. A budget sized for the
		// ANSWER alone therefore measures nothing about vision — it just truncates
		// the reasoning. Reasoning depth is the profile's setting, not this test's,
		// so the test must not starve it; it only needs to stay cheap, and a few
		// hundred output tokens is.
		MaxTokens: visionMaxTokens(t),
	})
	elapsed := time.Since(started)

	if err != nil {
		t.Fatalf("real vision call failed after %s (%s): %v", elapsed.Round(time.Millisecond), ep.redacted(), err)
	}

	answer := strings.TrimSpace(msg.Text())
	t.Logf("F231 answer=%q stop_reason=%q elapsed=%s usage={in:%d out:%d cache_read:%d cache_write:%d}",
		answer, stop, elapsed.Round(time.Millisecond),
		usage.InputTokens, usage.OutputTokens, usage.CacheReadTokens, usage.CacheWriteTokens)

	// Block types, not block contents: enough to tell "the model only emitted
	// thinking" apart from "the model emitted nothing at all", without dumping a
	// reasoning trace into a report.
	blockTypes := make([]string, 0, len(msg.Content))
	for _, b := range msg.Content {
		blockTypes = append(blockTypes, string(b.Type))
	}
	t.Logf("F231 response block types: %v", blockTypes)

	// The judgement is a pure function so it can be pinned by a zero-cost test
	// below. An assertion that only ever runs against a live provider is itself
	// untested — if it were wrong (always passing), nothing here would say so.
	verdict := judgeVisionAnswer(msg, usage, stop, blockTypes)
	if verdict != "" {
		t.Fatalf("%s", verdict)
	}
}

// judgeVisionAnswer returns "" when the model demonstrably read the red fixture,
// or a sentence naming exactly what went wrong. Split out of the E2E test so
// TestVisionE2EAssertionRejectsBadAnswers can exercise it without a provider —
// the assertion is the part that has to be trustworthy, and trusting it on the
// strength of one green run would be circular.
func judgeVisionAnswer(msg Message, usage Usage, stop string, blockTypes []string) string {
	answer := strings.TrimSpace(msg.Text())
	if answer == "" {
		return fmt.Sprintf("provider returned 200 with no TEXT blocks: the image was accepted (input_tokens=%d) but "+
			"nothing was said about it (blocks=%v, stop_reason=%q). If stop_reason=max_tokens the budget was consumed "+
			"before any answer — a budget problem, not a vision problem.", usage.InputTokens, blockTypes, stop)
	}

	lower := strings.ToLower(answer)
	for _, marker := range visionRefusalMarkers {
		if strings.Contains(lower, marker) {
			return fmt.Sprintf("model refused to describe the image (%q): the request was ACCEPTED at the wire level "+
				"but the model did not receive usable pixels — this is the failure mode byte-level tests cannot see", answer)
		}
	}

	if !strings.Contains(lower, "red") {
		return fmt.Sprintf("model did not identify the image as red: answer=%q. The request succeeded, so the pixels "+
			"reached the provider; this means the model did not interpret them as a 32x32 pure-red PNG", answer)
	}

	// A zero token count on a billable call would mean the usage parser silently
	// dropped the accounting — worth failing on, since this test exists to make
	// real-cost runs trustworthy.
	if usage.InputTokens <= 0 {
		return fmt.Sprintf("provider reported input_tokens=%d for a real image request; usage accounting is broken",
			usage.InputTokens)
	}
	return ""
}

// TestVisionE2EAssertionRejectsBadAnswers is the negative control for the E2E
// assertion above, and it costs nothing.
//
// Rationale: the E2E test's value depends entirely on its assertion being able
// to FAIL. A predicate that says "ok" for an empty answer, a refusal, a wrong
// colour or a zero token count would make a green E2E run meaningless while
// looking like proof. These are the answers a real provider plausibly returns
// when the image never reached it, so each one is pinned here as must-reject.
//
// The accepting case is deliberately narrow: one word, either case.
func TestVisionE2EAssertionRejectsBadAnswers(t *testing.T) {
	good := Usage{InputTokens: 219, OutputTokens: 42}

	cases := []struct {
		name    string
		answer  string
		usage   Usage
		stop    string
		accepts bool
	}{
		{name: "one-word lower", answer: "red", usage: good, stop: "end_turn", accepts: true},
		{name: "one-word capitalised", answer: "Red", usage: good, stop: "end_turn", accepts: true},
		{name: "inside a short sentence", answer: "The image is red.", usage: good, stop: "end_turn", accepts: true},

		// Empty: the measured F231 failure when max_tokens was too small.
		{name: "empty answer truncates", answer: "", usage: good, stop: "max_tokens", accepts: false},
		{name: "whitespace only", answer: "   \n\t", usage: good, stop: "end_turn", accepts: false},

		// Refusals: HTTP 200, but the model saw no pixels.
		{name: "cannot see", answer: "I cannot see any image.", usage: good, stop: "end_turn", accepts: false},
		{name: "can not see", answer: "I can not see any image.", usage: good, stop: "end_turn", accepts: false},
		{name: "did not receive", answer: "I don't see an image here.", usage: good, stop: "end_turn", accepts: false},
		{name: "apology", answer: "I'm sorry, but there is nothing attached.", usage: good, stop: "end_turn", accepts: false},
		{name: "no image", answer: "There is no image in this request.", usage: good, stop: "end_turn", accepts: false},

		// Wrong colour: pixels arrived, the model did not read them as red.
		{name: "wrong colour blue", answer: "Blue", usage: good, stop: "end_turn", accepts: false},
		{name: "wrong colour green", answer: "Green", usage: good, stop: "end_turn", accepts: false},
		{name: "hedge with no colour", answer: "It is difficult to say.", usage: good, stop: "end_turn", accepts: false},

		// Accounting: a real billable call must not report zero input tokens.
		{name: "zero input tokens", answer: "Red", usage: Usage{}, stop: "end_turn", accepts: false},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var msg Message
			if a := strings.TrimSpace(tc.answer); a != "" {
				msg = Message{Role: RoleAssistant, Content: []ContentBlock{TextBlock(tc.answer)}}
			}
			verdict := judgeVisionAnswer(msg, tc.usage, tc.stop, []string{"text"})
			if tc.accepts && verdict != "" {
				t.Fatalf("answer %q was rejected but is a correct answer: %s", tc.answer, verdict)
			}
			if !tc.accepts && verdict == "" {
				t.Fatalf("answer %q was ACCEPTED, so the E2E assertion cannot detect this failure", tc.answer)
			}
		})
	}

	// A thinking-only response (no text block) is exactly the shape the first
	// real run produced; it must not be mistaken for a vision success.
	thinkingOnly := Message{Role: RoleAssistant, Content: []ContentBlock{
		{Type: BlockThinking, Thinking: "The image appears to be a solid red square."},
	}}
	if verdict := judgeVisionAnswer(thinkingOnly, good, "end_turn", []string{"thinking"}); verdict == "" {
		t.Fatal("a thinking-only response was accepted as an answer; reasoning is not an answer to 'answer with one word'")
	}
}
