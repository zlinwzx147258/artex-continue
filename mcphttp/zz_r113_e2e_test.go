package mcphttp

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"image"
	"image/color"
	"image/png"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"sync"
	"testing"

	"github.com/Autumn-27/norma/harness"
	"github.com/Autumn-27/norma/llm"
	"github.com/Autumn-27/norma/permission"
	actool "github.com/Autumn-27/norma/tool"
)

// R113 — second, deliberately DIFFERENT end-to-end probe of the F150 MCP image
// path. R105's probe drove the Anthropic adapter with an MCP `image` block. This
// one drives the OpenAI Chat Completions adapter (different encoder: nested
// {"image_url":{"url":…}} instead of Anthropic's source object) with an MCP
// `resource` BLOB block (different decoder branch: ContentResource.Blob, not
// Content.Data). If both branches put real pixels on the wire, the claim is not
// an artifact of one adapter or one content type.
//
// Independent of R105: its own fixture generator, its own LCG (no seed reuse),
// its own upstream, its own base64 extractor.

// r113PNG builds a deterministic-but-distinct PNG per call index. A seeded LCG
// fills every pixel, so two images cannot collide by construction.
func r113PNG(t *testing.T, call int) []byte {
	t.Helper()
	img := image.NewRGBA(image.Rect(0, 0, 7+call, 9+call))
	s := uint32(0x9E3779B9) ^ uint32(call*2654435761)
	next := func() uint8 { s = s*1664525 + 1013904223; return uint8(s >> 24) }
	for y := 0; y < img.Bounds().Dy(); y++ {
		for x := 0; x < img.Bounds().Dx(); x++ {
			img.Set(x, y, color.RGBA{R: next(), G: next(), B: next(), A: 255})
		}
	}
	var buf bytes.Buffer
	if err := png.Encode(&buf, img); err != nil {
		t.Fatal(err)
	}
	return buf.Bytes()
}

func r113Sha(b []byte) string { s := sha256.Sum256(b); return hex.EncodeToString(s[:]) }

// r113Server answers tools/call with whatever blob each call supplies, in order.
type r113Server struct {
	mu    sync.Mutex
	calls int
	blobs [][]byte
}

func (s *r113Server) start(t *testing.T) *httptest.Server {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			ID     int    `json:"id"`
			Method string `json:"method"`
		}
		_ = json.NewDecoder(r.Body).Decode(&req)
		var result string
		switch req.Method {
		case "initialize":
			result = `{"protocolVersion":"2025-06-18","capabilities":{},"serverInfo":{"name":"r113","version":"1"}}`
		case "tools/list":
			result = `{"tools":[{"name":"grab","description":"r113 grab","inputSchema":{"type":"object"}}]}`
		case "tools/call":
			s.mu.Lock()
			i := s.calls
			s.calls++
			var blob []byte
			if i < len(s.blobs) {
				blob = s.blobs[i]
			}
			s.mu.Unlock()
			if blob == nil {
				// Text-only result: the negative control.
				result = `{"content":[{"type":"text","text":"R113_TEXT_ONLY_SENTINEL"}]}`
				break
			}
			// An embedded RESOURCE blob: the decoder branch under test.
			result = `{"content":[{"type":"text","text":"here is the shot"},` +
				`{"type":"resource","resource":{"uri":"shot://r113/` + itoa(i) + `",` +
				`"mimeType":"image/png","blob":"` + base64.StdEncoding.EncodeToString(blob) + `"}}]}`
		default:
			result = `{}`
		}
		payload, _ := json.Marshal(map[string]any{"jsonrpc": "2.0", "id": req.ID, "result": json.RawMessage(result)})
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write(payload)
	}))
	t.Cleanup(srv.Close)
	return srv
}

// r113Upstream is an OpenAI Chat Completions upstream that records bodies and
// emits tool_calls for the first `toolTurns` requests.
type r113Upstream struct {
	mu     sync.Mutex
	bodies [][]byte
}

func r113UpstreamStart(t *testing.T, toolTurns int, toolName string) (*r113Upstream, *httptest.Server) {
	t.Helper()
	u := &r113Upstream{}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		u.mu.Lock()
		n := len(u.bodies)
		u.bodies = append(u.bodies, body)
		u.mu.Unlock()
		var out string
		if n < toolTurns {
			out = `{"id":"c","object":"chat.completion","model":"fake","choices":[{"index":0,"finish_reason":"tool_calls",` +
				`"message":{"role":"assistant","content":null,"tool_calls":[{"id":"call` + itoa(n) +
				`","type":"function","function":{"name":"` + toolName + `","arguments":"{}"}}]}}],` +
				`"usage":{"prompt_tokens":9,"completion_tokens":4,"total_tokens":13}}`
		} else {
			out = `{"id":"c2","object":"chat.completion","model":"fake","choices":[{"index":0,"finish_reason":"stop",` +
				`"message":{"role":"assistant","content":"done"}}],"usage":{"prompt_tokens":9,"completion_tokens":2,"total_tokens":11}}`
		}
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(200)
		_, _ = w.Write([]byte(out))
	}))
	t.Cleanup(srv.Close)
	return u, srv
}

func (u *r113Upstream) all() [][]byte {
	u.mu.Lock()
	defer u.mu.Unlock()
	return append([][]byte{}, u.bodies...)
}

func r113Run(t *testing.T, blobs [][]byte, toolTurns int) (*harness.Terminal, *r113Upstream) {
	t.Helper()
	s := &r113Server{blobs: blobs}
	mcpSrv := s.start(t)
	ctx := context.Background()
	c, err := New(ctx, "r113", mcpSrv.URL, nil, false)
	if err != nil {
		t.Fatalf("mcp connect: %v", err)
	}
	t.Cleanup(func() { _ = c.Close() })
	tools, err := c.Tools(ctx)
	if err != nil {
		t.Fatalf("mcp tools: %v", err)
	}
	if len(tools) != 1 {
		t.Fatalf("want 1 MCP tool, got %d", len(tools))
	}
	up, srv := r113UpstreamStart(t, toolTurns, "mcp__r113__grab")
	prov, err := llm.NewProvider(llm.Config{
		Format: llm.FormatOpenAI, BaseURL: srv.URL, APIKey: "fake-key", Model: "fake-model",
	})
	if err != nil {
		t.Fatalf("provider: %v", err)
	}
	in := harness.QueryInput{
		Provider:       prov,
		Messages:       []llm.Message{llm.UserText("grab the screen")},
		Tools:          actool.NewRegistry(tools...),
		PermissionMode: permission.ModeBypass,
		WorkingDir:     t.TempDir(),
		NonStreaming:   true,
	}
	var term *harness.Terminal
	for ev, err := range harness.Query(ctx, in, harness.QueryDeps{}) {
		if err != nil {
			t.Fatalf("loop err: %v", err)
		}
		if ev.Kind == harness.KindResult {
			term = ev.Terminal
		}
	}
	if term == nil {
		t.Fatal("no terminal event")
	}
	return term, up
}

// r113Blobs finds every data URI in the raw request text and returns the sha256 of
// the decoded bytes. Operates on the BYTES, not on a decoded JSON tree, so it
// cannot be fooled by which JSON keys a given adapter happens to use.
func r113Blobs(body []byte) []string {
	var out []string
	const marker = "data:image/"
	s := string(body)
	for {
		i := strings.Index(s, marker)
		if i < 0 {
			break
		}
		s = s[i+len(marker):]
		j := strings.Index(s, ";base64,")
		if j < 0 {
			break
		}
		s = s[j+len(";base64,"):]
		end := strings.IndexAny(s, `"'\`)
		if end < 0 {
			break
		}
		raw, err := base64.StdEncoding.DecodeString(s[:end])
		if err != nil {
			// Tolerate padding/escapes; ReportEncoding gives a loud failure instead.
			raw = nil
		}
		out = append(out, r113Sha(raw))
		s = s[end:]
	}
	return out
}

// TestR113MCPResourceBlobReachesOpenAIUpstream is the core claim: an MCP resource
// BLOB survives the decoder AND the OpenAI encoder, byte for byte.
func TestR113MCPResourceBlobReachesOpenAIUpstream(t *testing.T) {
	src := r113PNG(t, 0)
	t.Logf("source png %d bytes sha256=%s", len(src), r113Sha(src))
	_, up := r113Run(t, [][]byte{src}, 1)
	bodies := up.all()
	if len(bodies) < 2 {
		t.Fatalf("want >=2 upstream requests, got %d", len(bodies))
	}
	if got := len(r113Blobs(bodies[0])); got != 0 {
		t.Fatalf("first request must carry no image (tool not yet called), got %d", got)
	}
	blobs := r113Blobs(bodies[len(bodies)-1])
	if len(blobs) != 1 {
		t.Fatalf("want exactly 1 image blob on the wire, got %d (body %s)", len(blobs), bodies[len(bodies)-1])
	}
	if blobs[0] != r113Sha(src) {
		t.Fatalf("pixel mismatch: wire=%s source=%s", blobs[0], r113Sha(src))
	}
	t.Logf("MATCH: wire blob sha256 == source sha256 (%s)", blobs[0])
}

// TestR113MCPMultiResourceBlobsAreDistinct requires N distinct images to arrive N
// times: "N blobs" must not be one picture duplicated.
func TestR113MCPMultiResourceBlobsAreDistinct(t *testing.T) {
	a, b := r113PNG(t, 0), r113PNG(t, 1)
	if r113Sha(a) == r113Sha(b) {
		t.Fatal("fixture bug: two seeds produced identical bytes")
	}
	_, up := r113Run(t, [][]byte{a, b}, 2)
	bodies := up.all()
	blobs := r113Blobs(bodies[len(bodies)-1])
	if len(blobs) != 2 {
		t.Fatalf("want 2 distinct blobs on the wire, got %d", len(blobs))
	}
	want := map[string]bool{r113Sha(a): true, r113Sha(b): true}
	for _, got := range blobs {
		if !want[got] {
			t.Fatalf("wire blob %s matches neither source image", got)
		}
		delete(want, got)
	}
	if len(want) != 0 {
		t.Fatalf("a source image never reached the wire: %v", want)
	}
	t.Logf("MATCH: 2/2 distinct source images on the wire")
}

// TestR113MCPTextOnlyNegativeControl proves the extractor is not matching noise:
// with no image produced, the wire must carry zero blobs and the sentinel text
// must be intact.
func TestR113MCPTextOnlyNegativeControl(t *testing.T) {
	_, up := r113Run(t, nil, 1)
	bodies := up.all()
	joined := string(bytes.Join(bodies, []byte("\n")))
	if n := len(r113Blobs(bodies[len(bodies)-1])); n != 0 {
		t.Fatalf("negative control leaked %d blobs", n)
	}
	if strings.Contains(joined, "data:image/") {
		t.Fatal("negative control body contains a data:image/ uri")
	}
	if !strings.Contains(joined, "R113_TEXT_ONLY_SENTINEL") {
		t.Fatal("text-only tool result was not passed through")
	}
	t.Log("negative control clean: 0 blobs, sentinel intact")
}

// TestR113MCPResourceLinkIsDisclosedNotDropped covers the other R103 branch: a
// resource_link carries no pixels but must still be visible to the model.
func TestR113MCPResourceLinkIsDisclosedNotDropped(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			ID     int    `json:"id"`
			Method string `json:"method"`
		}
		_ = json.NewDecoder(r.Body).Decode(&req)
		var result string
		switch req.Method {
		case "initialize":
			result = `{"protocolVersion":"2025-06-18","capabilities":{},"serverInfo":{"name":"r113b","version":"1"}}`
		case "tools/list":
			result = `{"tools":[{"name":"grab","description":"d","inputSchema":{"type":"object"}}]}`
		case "tools/call":
			result = `{"content":[{"type":"resource_link","uri":"file:///C:/shot.png","name":"shot.png"}]}`
		default:
			result = `{}`
		}
		payload, _ := json.Marshal(map[string]any{"jsonrpc": "2.0", "id": req.ID, "result": json.RawMessage(result)})
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write(payload)
	}))
	defer srv.Close()

	ctx := context.Background()
	c, err := New(ctx, "r113b", srv.URL, nil, false)
	if err != nil {
		t.Fatalf("mcp connect: %v", err)
	}
	defer func() { _ = c.Close() }()
	tools, err := c.Tools(ctx)
	if err != nil {
		t.Fatalf("mcp tools: %v", err)
	}
	up, usrv := r113UpstreamStart(t, 1, "mcp__r113b__grab")
	prov, err := llm.NewProvider(llm.Config{
		Format: llm.FormatOpenAI, BaseURL: usrv.URL, APIKey: "fake-key", Model: "fake-model",
	})
	if err != nil {
		t.Fatalf("provider: %v", err)
	}
	in := harness.QueryInput{
		Provider:       prov,
		Messages:       []llm.Message{llm.UserText("grab")},
		Tools:          actool.NewRegistry(tools...),
		PermissionMode: permission.ModeBypass,
		WorkingDir:     t.TempDir(),
		NonStreaming:   true,
	}
	for ev, err := range harness.Query(ctx, in, harness.QueryDeps{}) {
		if err != nil {
			t.Fatalf("loop err: %v", err)
		}
		if ev.Kind == harness.KindResult && ev.Terminal != nil {
			t.Logf("terminal reason=%v err=%v", ev.Terminal.Reason, ev.Terminal.Err)
		}
	}
	bodies := up.all()
	t.Logf("upstream requests=%d", len(bodies))
	for i, b := range bodies {
		_ = os.WriteFile("/tmp/r113_body_"+itoa(i)+".json", b, 0o644)
	}
	// Guard against a false pass: if the tool was never called the notice cannot
	// appear for the right reason, so require the round trip to have happened.
	if len(bodies) < 2 {
		t.Fatalf("tool was never called (only %d upstream request); wire=%s", len(bodies), bodies)
	}
	joined := string(bytes.Join(bodies, []byte("\n")))
	if !strings.Contains(joined, "resource link") {
		t.Fatalf("resource_link was silently dropped; wire=%s", joined)
	}
	if n := len(r113Blobs(bodies[len(bodies)-1])); n != 0 {
		t.Fatalf("resource_link must not fabricate pixels, got %d blobs", n)
	}
	t.Log("resource_link disclosed as text, 0 fabricated blobs")
}

// TestR113OpenAIAdapterWrapsImageURLCorrectly pins the exact nesting the OpenAI
// Chat Completions API requires, so a future refactor cannot silently switch to
// the Responses API's flat string shape.
func TestR113OpenAIAdapterWrapsImageURLCorrectly(t *testing.T) {
	src := r113PNG(t, 3)
	_, up := r113Run(t, [][]byte{src}, 1)
	last := string(up.all()[len(up.all())-1])
	if !strings.Contains(last, `"image_url":{"url":"data:image/png;base64,`) {
		t.Fatal("openai adapter did not emit the nested image_url object shape")
	}
	t.Log("openai nested image_url shape confirmed")
}
