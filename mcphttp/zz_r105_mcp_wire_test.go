package mcphttp

import (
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
	"strings"
	"sync"
	"testing"

	"github.com/Autumn-27/norma/harness"
	"github.com/Autumn-27/norma/llm"
	"github.com/Autumn-27/norma/permission"
	actool "github.com/Autumn-27/norma/tool"
)

// R105 — independent end-to-end verification of the F150 MCP image fix.
//
// F150's own tests (`zz_f150_mcp_image_test.go`) stop at the tool result: they
// prove an image block survives the MCP client. That is necessary but NOT the
// claim under test. The claim is "an image returned by an MCP TOOL reaches the
// MODEL", which needs three more hops: tool.Result -> harness tool_result block ->
// provider adapter -> HTTP request body. This probe runs the real harness agent
// loop against a fake upstream over real HTTP and hashes what the upstream
// received, exactly as F134/R83/R100 did for Read. Nothing here trusts F150's
// probe: the fixture, the server, the loop and the extraction are all re-derived.

// r105PNG builds a DISTINCT real PNG per seed, so "N images on the wire" cannot be
// one picture sent N times (R100's multi-image requirement).
func r105PNG(t *testing.T, seed int) []byte {
	t.Helper()
	img := image.NewRGBA(image.Rect(0, 0, 8+seed, 8+seed))
	for y := 0; y < img.Bounds().Dy(); y++ {
		for x := 0; x < img.Bounds().Dx(); x++ {
			img.Set(x, y, color.RGBA{R: uint8(seed*37 + x), G: uint8(seed*11 + y), B: uint8(seed * 53), A: 255})
		}
	}
	var buf strings.Builder
	enc := base64.NewEncoder(base64.StdEncoding, &buf)
	if err := png.Encode(enc, img); err != nil {
		t.Fatal(err)
	}
	if err := enc.Close(); err != nil {
		t.Fatal(err)
	}
	raw, err := base64.StdEncoding.DecodeString(buf.String())
	if err != nil {
		t.Fatal(err)
	}
	return raw
}

func r105Sha(b []byte) string { s := sha256.Sum256(b); return hex.EncodeToString(s[:]) }

// r105MCPServer speaks Streamable-HTTP MCP and answers tools/call with callResult.
func r105MCPServer(t *testing.T, callResult string) *httptest.Server {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req rpcRequest
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		var result string
		switch req.Method {
		case "initialize":
			result = `{"protocolVersion":"2025-06-18","capabilities":{},"serverInfo":{"name":"r105","version":"1"}}`
		case "tools/list":
			result = `{"tools":[{"name":"shot","description":"r105 screenshot","inputSchema":{"type":"object"}}]}`
		case "tools/call":
			result = callResult
		default:
			result = `{}`
		}
		payload, _ := json.Marshal(rpcResponse{JSONRPC: "2.0", ID: req.ID, Result: json.RawMessage(result)})
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write(payload)
	}))
	t.Cleanup(srv.Close)
	return srv
}

// r105Upstream records every request body the provider sends.
type r105Upstream struct {
	mu     sync.Mutex
	bodies [][]byte
}

func (u *r105Upstream) record(b []byte) {
	u.mu.Lock()
	defer u.mu.Unlock()
	u.bodies = append(u.bodies, b)
}

func (u *r105Upstream) all() [][]byte {
	u.mu.Lock()
	defer u.mu.Unlock()
	return append([][]byte{}, u.bodies...)
}

// r105StartUpstream serves an Anthropic-shaped reply, switching to tool_use while
// n < toolTurns so the loop calls the MCP tool toolTurns times. When status >= 400
// the error is returned starting at request index failFrom, so the failure lands on
// the request that actually carries the tool result rather than the first one.
func r105StartUpstream(t *testing.T, toolTurns, failFrom int, status int, errBody string) (*r105Upstream, *httptest.Server) {
	t.Helper()
	u := &r105Upstream{}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		u.mu.Lock()
		n := len(u.bodies)
		u.mu.Unlock()
		u.record(body)
		if status >= 400 && n >= failFrom {
			w.WriteHeader(status)
			_, _ = w.Write([]byte(errBody))
			return
		}
		var out string
		if n < toolTurns {
			out = `{"id":"m","type":"message","role":"assistant","model":"fake","content":[{"type":"tool_use","id":"call` +
				itoa(n) + `","name":"mcp__r105__shot","input":{}}],"stop_reason":"tool_use",` +
				`"usage":{"input_tokens":10,"output_tokens":5}}`
		} else {
			out = `{"id":"m2","type":"message","role":"assistant","model":"fake","content":[{"type":"text","text":"done"}],` +
				`"stop_reason":"end_turn","usage":{"input_tokens":11,"output_tokens":6}}`
		}
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(200)
		_, _ = w.Write([]byte(out))
	}))
	t.Cleanup(srv.Close)
	return u, srv
}

func itoa(n int) string {
	if n == 0 {
		return "0"
	}
	var b []byte
	for n > 0 {
		b = append([]byte{byte('0' + n%10)}, b...)
		n /= 10
	}
	return string(b)
}

// r105RunMCP drives one real harness loop whose only tool is the MCP tool, and
// returns the terminal plus every body the fake upstream received.
func r105RunMCP(t *testing.T, callResult string, toolTurns, status int, errBody string) (*harness.Terminal, *r105Upstream) {
	t.Helper()
	mcpSrv := r105MCPServer(t, callResult)
	ctx := context.Background()
	c, err := New(ctx, "r105", mcpSrv.URL, nil, false)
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

	// An error must land on the request that carries the tool result (index 1),
	// not on the first request, or the scenario under test is not the one running.
	up, srv := r105StartUpstream(t, toolTurns, 1, status, errBody)
	prov, err := llm.NewProvider(llm.Config{
		Format: llm.FormatAnthropic, BaseURL: srv.URL, APIKey: "fake-key", Model: "fake-model",
	})
	if err != nil {
		t.Fatalf("provider: %v", err)
	}

	in := harness.QueryInput{
		Provider:       prov,
		Messages:       []llm.Message{llm.UserText("show me the screen")},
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

// r105BlobShas walks a request body and returns the sha256 of every DECODED
// base64 image payload it can find, in encounter order. Independent of any one
// adapter's exact JSON shape: it looks at every "data"/"image_url"/"url" value and
// every string starting with "data:".
func r105BlobShas(body []byte) []string {
	var out []string
	var walk func(v any)
	walk = func(v any) {
		switch x := v.(type) {
		case map[string]any:
			for k, val := range x {
				if s, ok := val.(string); ok && (k == "data" || k == "image_url" || k == "url") {
					out = append(out, r105DecodeBlob(s)...)
					continue
				}
				walk(val)
			}
		case []any:
			for _, e := range x {
				walk(e)
			}
		case string:
			if strings.HasPrefix(x, "data:") {
				out = append(out, r105DecodeBlob(x)...)
			}
		}
	}
	var doc any
	if err := json.NewDecoder(strings.NewReader(string(body))).Decode(&doc); err != nil {
		return nil
	}
	walk(doc)
	return out
}

func r105DecodeBlob(s string) []string {
	if i := strings.Index(s, ";base64,"); i >= 0 {
		s = s[i+len(";base64,"):]
	}
	raw, err := base64.StdEncoding.DecodeString(s)
	if err != nil {
		return nil
	}
	return []string{r105Sha(raw)}
}

// TestR105MCPImageReachesTheModelOverTheWire — THE decisive test for F150. The
// image exists only inside the MCP server's tools/call JSON; if any hop drops it,
// no blob with the source hash can be in the upstream body.
func TestR105MCPImageReachesTheModelOverTheWire(t *testing.T) {
	src := r105PNG(t, 1)
	srcSha := r105Sha(src)
	t.Logf("R105 EVIDENCE: source PNG %d bytes sha256=%s", len(src), srcSha)

	callResult := `{"content":[{"type":"image","data":"` + base64.StdEncoding.EncodeToString(src) +
		`","mimeType":"image/png"},{"type":"text","text":"here is the screenshot"}],"isError":false}`

	term, up := r105RunMCP(t, callResult, 1, 200, "")
	if term.Reason != harness.ReasonCompleted {
		t.Fatalf("loop did not complete: %v (%v)", term.Reason, term.Err)
	}
	bodies := up.all()
	t.Logf("R105 EVIDENCE: fake upstream received %d request(s)", len(bodies))

	// The MCP image must be in the request AFTER the tool result, i.e. the second
	// request carries the picture. Scan all of them and require at least one match.
	matched := 0
	for i, b := range bodies {
		shas := r105BlobShas(b)
		t.Logf("R105 EVIDENCE: body %d = %d bytes, %d decoded blob(s)", i, len(b), len(shas))
		for _, s := range shas {
			if s == srcSha {
				matched++
			}
		}
		if len(shas) > 0 {
			t.Logf("R105 EVIDENCE:   RAW BODY %d: %s", i, string(b))
		}
	}
	if matched == 0 {
		t.Fatalf("MCP image did NOT reach the model: sha256 %s absent from all %d upstream bodies",
			srcSha, len(bodies))
	}
	t.Logf("R105 EVIDENCE: MATCH — upstream payload sha256 == MCP-served source sha256 (%d occurrence(s))", matched)

	// The text sibling must survive too: an image must not displace the caption.
	joined := ""
	for _, b := range bodies {
		joined += string(b)
	}
	if !strings.Contains(joined, "here is the screenshot") {
		t.Fatal("the MCP text block was lost while the image was added")
	}
}

// TestR105TwoDistinctMCPImagesBothReachTheModel — multi-image, not one image resent.
func TestR105TwoDistinctMCPImagesBothReachTheModel(t *testing.T) {
	// Each tools/call returns a DIFFERENT picture; the server alternates so the two
	// tool turns cannot share a payload.
	a := r105PNG(t, 2)
	b := r105PNG(t, 3)
	if r105Sha(a) == r105Sha(b) {
		t.Fatal("fixtures are identical — the test would prove nothing")
	}
	shaA, shaB := r105Sha(a), r105Sha(b)
	t.Logf("R105 EVIDENCE: fixture A %d bytes sha256=%s", len(a), shaA)
	t.Logf("R105 EVIDENCE: fixture B %d bytes sha256=%s", len(b), shaB)

	b64A := base64.StdEncoding.EncodeToString(a)
	b64B := base64.StdEncoding.EncodeToString(b)
	var turn int
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req rpcRequest
		_ = json.NewDecoder(r.Body).Decode(&req)
		var result string
		switch req.Method {
		case "initialize":
			result = `{"protocolVersion":"2025-06-18","capabilities":{},"serverInfo":{"name":"r105","version":"1"}}`
		case "tools/list":
			result = `{"tools":[{"name":"shot","description":"d","inputSchema":{"type":"object"}}]}`
		case "tools/call":
			d := b64A
			if turn%2 == 1 {
				d = b64B
			}
			turn++
			result = `{"content":[{"type":"image","data":"` + d + `","mimeType":"image/png"}],"isError":false}`
		default:
			result = `{}`
		}
		p, _ := json.Marshal(rpcResponse{JSONRPC: "2.0", ID: req.ID, Result: json.RawMessage(result)})
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write(p)
	}))
	t.Cleanup(srv.Close)

	ctx := context.Background()
	c, err := New(ctx, "r105", srv.URL, nil, false)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = c.Close() })
	tools, err := c.Tools(ctx)
	if err != nil {
		t.Fatal(err)
	}
	up, llmSrv := r105StartUpstream(t, 2, 0, 200, "")
	prov, err := llm.NewProvider(llm.Config{
		Format: llm.FormatAnthropic, BaseURL: llmSrv.URL, APIKey: "fake-key", Model: "fake-model",
	})
	if err != nil {
		t.Fatal(err)
	}
	in := harness.QueryInput{
		Provider:       prov,
		Messages:       []llm.Message{llm.UserText("two screens")},
		Tools:          actool.NewRegistry(tools...),
		PermissionMode: permission.ModeBypass,
		WorkingDir:     t.TempDir(),
		NonStreaming:   true,
	}
	var term *harness.Terminal
	for ev, err := range harness.Query(ctx, in, harness.QueryDeps{}) {
		if err != nil {
			t.Fatal(err)
		}
		if ev.Kind == harness.KindResult {
			term = ev.Terminal
		}
	}
	if term == nil || term.Reason != harness.ReasonCompleted {
		t.Fatalf("loop: %+v", term)
	}

	last := up.all()
	if len(last) == 0 {
		t.Fatal("no upstream request")
	}
	final := last[len(last)-1]
	shas := r105BlobShas(final)
	t.Logf("R105 EVIDENCE: final body %d bytes carries %d blob(s)", len(final), len(shas))
	seen := map[string]bool{}
	for _, s := range shas {
		seen[s] = true
	}
	if !seen[shaA] || !seen[shaB] {
		t.Fatalf("expected BOTH distinct MCP images in the final request; got A=%v B=%v (blobs=%v)",
			seen[shaA], seen[shaB], shas)
	}
	t.Logf("R105 EVIDENCE: MATCH — 2/2 distinct MCP images present in the final upstream body")
}

// TestR105NegativeControlNoMCPCallNoPixels — with the tool never invoked, the
// upstream must receive zero image payloads. Without this, the positive result
// could be an artifact of the extraction.
func TestR105NegativeControlNoMCPCallNoPixels(t *testing.T) {
	src := r105PNG(t, 4)
	callResult := `{"content":[{"type":"image","data":"` + base64.StdEncoding.EncodeToString(src) +
		`","mimeType":"image/png"}],"isError":false}`

	// toolTurns=0: the model answers with text immediately and never calls the tool.
	_, up := r105RunMCP(t, callResult, 0, 200, "")
	bodies := up.all()
	total := 0
	for _, b := range bodies {
		total += len(r105BlobShas(b))
	}
	t.Logf("R105 EVIDENCE: negative control — %d upstream body(ies), %d image blob(s), %d data:image/ occurrence(s)",
		len(bodies), total, strings.Count(strings.Join(r105Strings(bodies), ""), "data:image/"))
	if total != 0 {
		t.Fatalf("negative control leaked %d image blob(s)", total)
	}
}

// TestR105MCPTextOnlyResultCarriesNoPixels — the text path must be unchanged.
func TestR105MCPTextOnlyResultCarriesNoPixels(t *testing.T) {
	_, up := r105RunMCP(t, `{"content":[{"type":"text","text":"TEXT_ONLY_SENTINEL"}],"isError":false}`, 1, 200, "")
	bodies := up.all()
	total := 0
	joined := strings.Join(r105Strings(bodies), "")
	for _, b := range bodies {
		total += len(r105BlobShas(b))
	}
	if total != 0 {
		t.Fatalf("text-only MCP result produced %d image blob(s)", total)
	}
	if !strings.Contains(joined, "TEXT_ONLY_SENTINEL") {
		t.Fatal("text-only MCP result did not reach the upstream at all")
	}
	t.Logf("R105 EVIDENCE: text-only MCP result -> 0 blobs, text preserved")
}

func r105Strings(bs [][]byte) []string {
	out := make([]string, 0, len(bs))
	for _, b := range bs {
		out = append(out, string(b))
	}
	return out
}

// TestR105TextOnlyModelRejectionProducesModelError — the raw half of the
// text-only-model story: a request that carries an image, answered by a provider
// that refuses image content, must terminalise as model_error with the provider's
// refusal text intact (the agent layer then classifies that text as a vision
// problem — see agent/f143: TestVisionSupportHintOnRealProviderRejection).
func TestR105TextOnlyModelRejectionProducesModelError(t *testing.T) {
	src := r105PNG(t, 5)
	callResult := `{"content":[{"type":"image","data":"` + base64.StdEncoding.EncodeToString(src) +
		`","mimeType":"image/png"}],"isError":false}`

	term, up := r105RunMCP(t, callResult, 1, 400,
		`{"error":{"type":"invalid_request_error","message":"Invalid content type. image_url is only supported by certain models."}}`)

	// The refusal happens on the request that carries the picture, so an image must
	// have been in flight for this scenario to be the one under test.
	sawImage := false
	for _, b := range up.all() {
		if len(r105BlobShas(b)) > 0 {
			sawImage = true
		}
	}
	if !sawImage {
		t.Fatal("no image was in flight — this is not the text-only-model scenario")
	}
	if term.Reason != harness.ReasonModelError {
		t.Fatalf("reason=%v, want model_error (err=%v)", term.Reason, term.Err)
	}
	t.Logf("R105 EVIDENCE: reason=%v err=%v", term.Reason, term.Err)
	if term.Err == nil {
		t.Fatal("model_error carried no error, so no text classifier can act on it")
	}
	if !strings.Contains(term.Err.Error(), "image_url") {
		t.Fatalf("the provider's vision refusal text was lost: %v", term.Err)
	}
}
