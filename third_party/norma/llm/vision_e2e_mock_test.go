package llm

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"
)

// F259 / goal ③ · R326 ③: R326 measured that with three adapters the fork had
// real-provider coverage for exactly ONE of them (anthropic, one manual run).
// openai and openai-responses had only buildBody→JSON shape assertions, so the
// claim "openai/responses work for vision" rested on a marshalling test: nothing
// proved the adapters could complete a round-trip at all, and nothing proved the
// response parsers turned a vision answer back into text.
//
// This file closes that gap WITHOUT a network and WITHOUT a key, so it can run
// on every push (see .github/workflows/vision-e2e.yml).
//
// What it deliberately does NOT duplicate:
//
//   - vision_e2e_test.go:TestVisionBlockSerializationAllProviders pins the wire
//     shape by calling buildBody directly. That test cannot see the URL, the
//     headers, the retry loop, or the response parser.
//   - image_openai_test.go / f119_cleared_image_wire_test.go pin image placement
//     inside buildBody. Same blind spot.
//
// The difference here is the ENTRY POINT: every assertion below runs through
// Provider.Complete, i.e. the same call the agent layer makes in production, and
// the verdict is taken from judgeVisionAnswer — the SAME predicate
// TestVisionE2ERealProvider uses. A mock test that graded itself with its own
// private assertion would prove nothing about the real one.
//
// Honest scope limit, stated so nobody reads this as more than it is: a mock
// upstream cannot prove a model SEES pixels. It proves the three adapters send a
// well-formed vision request to the right endpoint with the right credential,
// accept the provider's response shape, parse the answer back out, and report
// non-zero usage. That is exactly R326 ③ ("real endpoint call count = 0" as a
// statement about the CODE PATH); the "does a real model read the picture"
// question stays with the nightly/manual real test.

// visionMockAPIKey is a placeholder. It must never be a real credential: this
// file runs in CI, and the tree is public. The tests assert this exact string
// reached the wire — that is what proves the Config→header plumbing, not the key.
const visionMockAPIKey = "test-placeholder-not-a-credential"

// Canned provider responses, one per adapter. Each says "Red" — the correct
// answer for the 32x32 pure-red fixture shared with the real E2E test — and
// reports non-zero input tokens, because judgeVisionAnswer fails a billable call
// that reports input_tokens=0 (usage accounting broken).
const (
	visionMockAnthropicReply = `{"id":"msg_mock","type":"message","role":"assistant",` +
		`"model":"vision-mock","content":[{"type":"text","text":"Red"}],` +
		`"stop_reason":"end_turn","stop_sequence":null,` +
		`"usage":{"input_tokens":219,"output_tokens":5}}`

	visionMockOpenAIReply = `{"id":"chatcmpl-mock","object":"chat.completion",` +
		`"model":"vision-mock","choices":[{"index":0,"message":{"role":"assistant",` +
		`"content":"Red"},"finish_reason":"stop"}],` +
		`"usage":{"prompt_tokens":219,"completion_tokens":5}}`

	visionMockResponsesReply = `{"id":"resp_mock","object":"response",` +
		`"status":"completed","model":"vision-mock","output":[{"type":"message",` +
		`"role":"assistant","content":[{"type":"output_text","text":"Red"}]}],` +
		`"usage":{"input_tokens":219,"output_tokens":5}}`
)

// visionMockCall is one request as the fake upstream received it. The body is
// decoded into a generic map so the assertions read the wire document rather
// than a Go struct that could drift from it.
type visionMockCall struct {
	path   string
	header http.Header
	body   map[string]any
	raw    string
}

// visionMockRecorder is an http.Handler that records requests and answers with a
// canned provider body. Recording happens here and asserting happens in the test
// goroutine: t.Fatalf is only legal in the goroutine that owns the test, so a
// handler that failed directly would be an illegal call, not a red test.
type visionMockRecorder struct {
	replies map[string]string

	mu    sync.Mutex
	calls []visionMockCall
	// problems are handler-side faults (unreadable body, wrong path). They are
	// reported by take() so a routing mistake reads as a routing mistake.
	problems []string
}

// newVisionMockRecorder builds a recorder for all three endpoints. When
// overridePath is non-empty its reply replaces the default, which is how the
// negative controls below produce a bad answer without a second mock.
func newVisionMockRecorder(overridePath, overrideReply string) *visionMockRecorder {
	r := &visionMockRecorder{replies: map[string]string{
		"/v1/messages":      visionMockAnthropicReply,
		"/chat/completions": visionMockOpenAIReply,
		"/responses":        visionMockResponsesReply,
	}}
	if overridePath != "" {
		r.replies[overridePath] = overrideReply
	}
	return r
}

func (r *visionMockRecorder) note(format string, args ...any) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.problems = append(r.problems, fmt.Sprintf(format, args...))
}

func (r *visionMockRecorder) ServeHTTP(w http.ResponseWriter, req *http.Request) {
	if req.Method != http.MethodPost {
		r.note("method %s %s: every adapter must POST", req.Method, req.URL.Path)
		http.Error(w, "mock expects POST", http.StatusMethodNotAllowed)
		return
	}
	// 8 MiB: comfortably above the request size for a 101-byte image and well
	// under the point where a runaway body would matter.
	raw, err := io.ReadAll(io.LimitReader(req.Body, 8<<20))
	if err != nil {
		r.note("read %s body: %v", req.URL.Path, err)
		http.Error(w, "read error", http.StatusInternalServerError)
		return
	}
	var body map[string]any
	if err := json.Unmarshal(raw, &body); err != nil {
		r.note("%s body is not JSON: %v", req.URL.Path, err)
		http.Error(w, "body is not JSON", http.StatusBadRequest)
		return
	}
	reply, ok := r.replies[req.URL.Path]
	if !ok {
		// A path mismatch is the one failure a shared mock must not hide: the
		// adapter posting /v1/messages to /chat/completions would otherwise be
		// answered and every downstream assertion would pass.
		r.note("unexpected path %q: the adapter and this mock disagree on the endpoint", req.URL.Path)
		http.Error(w, "unexpected path "+req.URL.Path, http.StatusNotFound)
		return
	}

	r.mu.Lock()
	r.calls = append(r.calls, visionMockCall{
		path: req.URL.Path, header: req.Header.Clone(), body: body, raw: string(raw),
	})
	r.mu.Unlock()

	w.Header().Set("content-type", "application/json")
	w.WriteHeader(http.StatusOK)
	_, _ = io.WriteString(w, reply)
}

// take returns the single recorded request. More than one means the retry loop
// fired, which would make a "the request worked" claim misleading; zero means
// nothing reached the fake upstream at all.
func (r *visionMockRecorder) take(t *testing.T) visionMockCall {
	t.Helper()
	r.mu.Lock()
	defer r.mu.Unlock()
	for _, p := range r.problems {
		t.Fatalf("mock upstream rejected the request: %s", p)
	}
	switch len(r.calls) {
	case 0:
		t.Fatal("the adapter never called the mock upstream: no request was recorded")
		return visionMockCall{}
	case 1:
		return r.calls[0]
	default:
		t.Fatalf("the adapter sent %d requests, want exactly 1 (a retry would multiply cost "+
			"and hide the first failure)", len(r.calls))
		return visionMockCall{}
	}
}

// newVisionMockProvider builds a provider pointed at the fake upstream. Retries
// are disabled in both axes so "exactly one request" is a property of the code
// under test rather than of the mock's latency.
func newVisionMockProvider(t *testing.T, format Format, baseURL string) Provider {
	t.Helper()
	p, err := NewProvider(Config{
		Format:               format,
		BaseURL:              baseURL,
		APIKey:               visionMockAPIKey,
		Model:                "vision-mock",
		MaxRetries:           -1,
		EmptyResponseRetries: -1,
	})
	if err != nil {
		t.Fatalf("%s: NewProvider: %v", format, err)
	}
	return p
}

// visionMockContentParts returns the multimodal `content` array of the first
// user item. Two formats spell it under "messages"; the Responses API spells the
// same thing under "input".
func visionMockContentParts(t *testing.T, format Format, body map[string]any) []any {
	t.Helper()
	key := "messages"
	if format == FormatOpenAIResponses {
		key = "input"
	}
	list, ok := body[key].([]any)
	if !ok || len(list) == 0 {
		t.Fatalf("%s: %q is missing or empty: %#v", format, key, body[key])
	}
	msg, ok := list[0].(map[string]any)
	if !ok {
		t.Fatalf("%s: %s[0] is not an object: %#v", format, key, list[0])
	}
	parts, ok := msg["content"].([]any)
	if !ok {
		t.Fatalf("%s: content is not the multimodal array form: %#v", format, msg["content"])
	}
	return parts
}

// assertVisionImageOnWire finds the image part in the recorded body and checks
// it carries the fixture verbatim, in the nesting each provider requires.
func assertVisionImageOnWire(t *testing.T, format Format, body map[string]any, wantURI string) {
	t.Helper()
	parts := visionMockContentParts(t, format, body)
	switch format {
	case FormatAnthropic:
		for _, p := range parts {
			part, ok := p.(map[string]any)
			if !ok || part["type"] != "image" {
				continue
			}
			src, ok := part["source"].(map[string]any)
			if !ok {
				t.Fatalf("anthropic: image block has no nested source object: %#v", part)
			}
			if src["type"] != "base64" {
				t.Fatalf(`anthropic: source.type = %v, want "base64"`, src["type"])
			}
			if src["media_type"] != string(ImagePNG) {
				t.Fatalf("anthropic: source.media_type = %v, want %v", src["media_type"], ImagePNG)
			}
			if src["data"] != visionRedPNG32B64 {
				t.Fatalf("anthropic: the fixture base64 did not reach the wire verbatim")
			}
			return
		}
		t.Fatalf("anthropic: no image block on the wire; parts=%#v", parts)
		return

	case FormatOpenAI:
		for _, p := range parts {
			part, ok := p.(map[string]any)
			if !ok || part["type"] != "image_url" {
				continue
			}
			obj, ok := part["image_url"].(map[string]any)
			if !ok {
				t.Fatalf("openai: image_url is not an object (Chat Completions nests it): %#v", part["image_url"])
			}
			if obj["url"] != wantURI {
				t.Fatalf("openai: image_url.url = %v, want %q", obj["url"], wantURI)
			}
			return
		}
		t.Fatalf("openai: no image_url part on the wire; parts=%#v", parts)
		return

	case FormatOpenAIResponses:
		for _, p := range parts {
			part, ok := p.(map[string]any)
			if !ok || part["type"] != "input_image" {
				continue
			}
			// Responses' image_url is a FLAT string. Asserting the shape here is
			// what stops a "fixed" regression that nests it and silently breaks
			// only against the real endpoint.
			flat, ok := part["image_url"].(string)
			if !ok {
				t.Fatalf("openai-responses: input_image.image_url is not a flat string: %#v", part["image_url"])
			}
			if flat != wantURI {
				t.Fatalf("openai-responses: input_image.image_url = %q, want %q", flat, wantURI)
			}
			return
		}
		t.Fatalf("openai-responses: no input_image part on the wire; parts=%#v", parts)
		return

	default:
		t.Fatalf("%s: no wire assertion defined for this format", format)
	}
}

// TestVisionE2EMockProviders drives all three adapters through
// Provider.Complete against a fake upstream. Zero cost, no key, runs in CI.
//
// Per format it asserts: the endpoint path, the credential header, stream:false,
// the model, the image carried verbatim in that provider's nesting, and finally
// that judgeVisionAnswer — the real test's predicate — accepts the parsed
// answer. The last step is what makes this a round-trip test rather than a shape
// test: buildBody's output is parsed by the provider's real response parser and
// graded by the real assertion.
func TestVisionE2EMockProviders(t *testing.T) {
	if why := visionFixtureError(); why != "" {
		t.Fatalf("test fixture is invalid, so no assertion below would mean anything: %s", why)
	}
	wantURI := "data:" + string(ImagePNG) + ";base64," + visionRedPNG32B64

	cases := []struct {
		format Format
		path   string
		// header/headerValue prove the Config credential reached the wire without
		// any of it being printed.
		header      string
		headerValue string
	}{
		{FormatAnthropic, "/v1/messages", "x-api-key", visionMockAPIKey},
		{FormatOpenAI, "/chat/completions", "authorization", "Bearer " + visionMockAPIKey},
		{FormatOpenAIResponses, "/responses", "authorization", "Bearer " + visionMockAPIKey},
	}

	for _, tc := range cases {
		t.Run(string(tc.format), func(t *testing.T) {
			rec := newVisionMockRecorder("", "")
			srv := httptest.NewServer(rec)
			defer srv.Close()

			p := newVisionMockProvider(t, tc.format, srv.URL)

			ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
			defer cancel()

			started := time.Now()
			msg, stop, usage, err := p.Complete(ctx, CompletionRequest{
				Messages:  []Message{UserImage(ImagePNG, visionRedPNG32B64, visionQuestion)},
				MaxTokens: 2048,
			})
			elapsed := time.Since(started)
			if err != nil {
				t.Fatalf("%s: Complete against the mock upstream failed after %s: %v",
					tc.format, elapsed.Round(time.Millisecond), err)
			}

			call := rec.take(t)

			if call.path != tc.path {
				t.Fatalf("%s posted to %q, want %q (wrong endpoint = a 404 in production)",
					tc.format, call.path, tc.path)
			}
			if got := call.header.Get(tc.header); got != tc.headerValue {
				t.Fatalf("%s: header %s = %q, want %q — the Config credential did not reach the wire",
					tc.format, tc.header, got, tc.headerValue)
			}
			if tc.format == FormatAnthropic {
				if got := call.header.Get("anthropic-version"); got != "2023-06-01" {
					t.Fatalf("anthropic: anthropic-version = %q, want \"2023-06-01\"", got)
				}
			}

			// Complete() is the non-streaming path: stream must be explicitly false.
			// A body still asking for SSE here would make the parser read an event
			// stream as one JSON document.
			if stream, ok := call.body["stream"].(bool); !ok || stream {
				t.Fatalf("%s: stream is %#v, want false on the Complete path", tc.format, call.body["stream"])
			}
			if got, _ := call.body["model"].(string); got != "vision-mock" {
				t.Fatalf("%s: model = %q, want %q", tc.format, got, "vision-mock")
			}

			assertVisionImageOnWire(t, tc.format, call.body, wantURI)

			if got := strings.TrimSpace(msg.Text()); got != "Red" {
				t.Fatalf("%s: the response parser produced %q, want \"Red\" — the answer did not "+
					"survive the round-trip", tc.format, got)
			}
			if usage.InputTokens <= 0 {
				t.Fatalf("%s: usage reported input_tokens=%d, want > 0 — usage accounting is broken "+
					"for the %s response shape", tc.format, usage.InputTokens, tc.format)
			}

			blockTypes := make([]string, 0, len(msg.Content))
			for _, b := range msg.Content {
				blockTypes = append(blockTypes, string(b.Type))
			}
			if verdict := judgeVisionAnswer(msg, usage, stop, blockTypes); verdict != "" {
				t.Fatalf("%s: the real E2E predicate rejected a mock round-trip: %s", tc.format, verdict)
			}
		})
	}
}

// TestVisionE2EMockHarnessCanFail is the negative control for the test above.
//
// Without it, "the mock E2E is green" would be worth nothing: a harness that
// answers its own fake upstream by construction may be green for reasons that do
// not involve the code under test. These two cases send a bad answer through the
// SAME path — real adapters, real parsers — and require the real predicate to
// reject it. If a future refactor makes the round-trip path swallow a refusal or
// a wrong colour, this fails while the positive test stays green.
func TestVisionE2EMockHarnessCanFail(t *testing.T) {
	if why := visionFixtureError(); why != "" {
		t.Fatalf("test fixture is invalid: %s", why)
	}

	cases := []struct {
		name  string
		reply string
	}{
		{
			// The measured real-world shape: HTTP 200, refusal text. This is the
			// failure a byte-level assertion cannot see.
			name: "refusal",
			reply: `{"id":"chatcmpl-mock","object":"chat.completion","model":"vision-mock",` +
				`"choices":[{"index":0,"message":{"role":"assistant",` +
				`"content":"I cannot see any image."},"finish_reason":"stop"}],` +
				`"usage":{"prompt_tokens":219,"completion_tokens":5}}`,
		},
		{
			// Pixels arrived, model answered about something else: the request was
			// accepted, so nothing in the request path is at fault.
			name: "wrong-colour",
			reply: `{"id":"chatcmpl-mock","object":"chat.completion","model":"vision-mock",` +
				`"choices":[{"index":0,"message":{"role":"assistant",` +
				`"content":"Blue"},"finish_reason":"stop"}],` +
				`"usage":{"prompt_tokens":219,"completion_tokens":5}}`,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			rec := newVisionMockRecorder("/chat/completions", tc.reply)
			srv := httptest.NewServer(rec)
			defer srv.Close()

			p := newVisionMockProvider(t, FormatOpenAI, srv.URL)

			ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
			defer cancel()

			msg, stop, usage, err := p.Complete(ctx, CompletionRequest{
				Messages:  []Message{UserImage(ImagePNG, visionRedPNG32B64, visionQuestion)},
				MaxTokens: 2048,
			})
			if err != nil {
				// A refusal/wrong answer is a successful HTTP turn, not an error;
				// an error here means the harness itself is misbehaving.
				t.Fatalf("Complete failed; this control is meant to reach the parser: %v", err)
			}
			if len(rec.take(t).raw) == 0 {
				t.Fatal("no request body was recorded")
			}

			blockTypes := make([]string, 0, len(msg.Content))
			for _, b := range msg.Content {
				blockTypes = append(blockTypes, string(b.Type))
			}
			if verdict := judgeVisionAnswer(msg, usage, stop, blockTypes); verdict == "" {
				t.Fatalf("%s: the round-trip accepted a bad answer, so the mock E2E cannot detect "+
					"this failure mode", tc.name)
			}
		})
	}
}
