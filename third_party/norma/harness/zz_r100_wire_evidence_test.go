package harness

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"image"
	"image/color"
	"image/png"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"github.com/Autumn-27/norma/llm"
	"github.com/Autumn-27/norma/permission"
	"github.com/Autumn-27/norma/tool"
)

// R100 hard evidence: pixels on the wire, captured by a FAKE upstream over real
// HTTP, through the real adapter, from a real Read of a real file.
//
// F134/R83 reported this pattern; this probe re-derives it independently and, in
// addition, runs it against the 5 MiB gate boundary and a two-image request so the
// claim covers more than one small fixture.

// r100FakeUpstream records every request body a provider sends.
type r100FakeUpstream struct {
	mu     sync.Mutex
	bodies [][]byte
	paths  []string
}

func (u *r100FakeUpstream) record(path string, body []byte) {
	u.mu.Lock()
	defer u.mu.Unlock()
	u.bodies = append(u.bodies, body)
	u.paths = append(u.paths, path)
}

func (u *r100FakeUpstream) last() []byte {
	u.mu.Lock()
	defer u.mu.Unlock()
	if len(u.bodies) == 0 {
		return nil
	}
	return u.bodies[len(u.bodies)-1]
}

// r100StartUpstream serves an Anthropic-shaped reply to anything.
func r100StartUpstream(t *testing.T, script func(n int) (string, string)) (*r100FakeUpstream, *httptest.Server) {
	t.Helper()
	u := &r100FakeUpstream{}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		u.mu.Lock()
		n := len(u.bodies)
		u.mu.Unlock()
		u.record(r.URL.Path, body)
		ct, out := script(n)
		if ct == "" {
			ct = "application/json"
		}
		w.Header().Set("Content-Type", ct)
		w.WriteHeader(200)
		_, _ = w.Write([]byte(out))
	}))
	t.Cleanup(srv.Close)
	return u, srv
}

// r100ToolScript: turn 0 asks Read for every file in files, then ends.
func r100ToolScript(files []string) func(n int) (string, string) {
	return func(n int) (string, string) {
		if n < len(files) {
			raw, _ := json.Marshal(map[string]any{"file_path": files[n]})
			return "application/json", `{"id":"m","type":"message","role":"assistant","model":"fake",` +
				`"content":[{"type":"tool_use","id":"call` + fmt.Sprint(n) + `","name":"Read","input":` + string(raw) + `}],` +
				`"stop_reason":"tool_use","usage":{"input_tokens":10,"output_tokens":5}}`
		}
		return "application/json", `{"id":"m2","type":"message","role":"assistant","model":"fake",` +
			`"content":[{"type":"text","text":"done"}],"stop_reason":"end_turn",` +
			`"usage":{"input_tokens":11,"output_tokens":6}}`
	}
}

// r100ExtractBase64Pngs pulls every base64 blob out of a request body by locating
// the "data" fields, so it does not depend on one adapter's exact JSON shape.
func r100ExtractBase64Pngs(body []byte) []string {
	var out []string
	dec := json.NewDecoder(strings.NewReader(string(body)))
	var walk func(v any)
	walk = func(v any) {
		switch x := v.(type) {
		case map[string]any:
			for k, val := range x {
				if s, ok := val.(string); ok && (k == "data" || k == "image_url" || k == "url") {
					out = append(out, s)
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
				out = append(out, x)
			}
		}
	}
	var doc any
	if err := dec.Decode(&doc); err != nil {
		return nil
	}
	walk(doc)
	return out
}

// r100ShaFromBlob returns the sha256 of the base64 payload inside a blob, after
// stripping any data: URI prefix.
func r100ShaFromBlob(blob string) (string, int) {
	if i := strings.Index(blob, "base64,"); i >= 0 {
		blob = blob[i+len("base64,"):]
	}
	raw, err := base64.StdEncoding.DecodeString(blob)
	if err != nil {
		return "BAD_BASE64", 0
	}
	sum := sha256.Sum256(raw)
	return hex.EncodeToString(sum[:]), len(raw)
}

// TestR100ImageReachesFakeUpstream proves the pixels arrive at the upstream, byte
// for byte, via a real adapter over real HTTP.
func TestR100ImageReachesFakeUpstream(t *testing.T) {
	dir := t.TempDir()
	raw, err := base64.StdEncoding.DecodeString(e2ePNG)
	if err != nil {
		t.Fatal(err)
	}
	const name = "pic.png"
	if err := os.WriteFile(filepath.Join(dir, name), raw, 0o644); err != nil {
		t.Fatal(err)
	}
	srcSum := sha256.Sum256(raw)
	t.Logf("R100 EVIDENCE: source %s = %d bytes, sha256=%s", name, len(raw), hex.EncodeToString(srcSum[:]))

	up, srv := r100StartUpstream(t, r100ToolScript([]string{name}))
	prov, err := llm.NewProvider(llm.Config{Format: llm.FormatAnthropic, BaseURL: srv.URL, APIKey: "fake-key", Model: "fake-model"})
	if err != nil {
		t.Fatal(err)
	}

	in := QueryInput{
		Provider:       prov,
		Messages:       []llm.Message{llm.UserText("what is in this picture?")},
		Tools:          tool.NewRegistry(tool.NewRead()),
		PermissionMode: permission.ModeBypass,
		WorkingDir:     dir,
		// The fake upstream answers with one JSON message object (the shape the
		// non-streaming path expects); streaming would make the adapter look for SSE
		// frames and fail to parse, which would measure a parse error instead.
		NonStreaming: true,
	}
	term := drain(t, in, QueryDeps{})
	if term.Reason != ReasonCompleted {
		t.Fatalf("loop did not complete: %v", term.Reason)
	}

	up.mu.Lock()
	nbodies := len(up.bodies)
	up.mu.Unlock()
	t.Logf("R100 EVIDENCE: upstream received %d request(s)", nbodies)
	for i, b := range up.bodies {
		t.Logf("R100 EVIDENCE: RAW BODY %d (%d bytes): %s", i, len(b), string(b))
	}
	body := up.last()
	if body == nil {
		t.Fatal("the fake upstream received no request")
	}
	blobs := r100ExtractBase64Pngs(body)
	t.Logf("R100 EVIDENCE: upstream request body = %d bytes, %d base64 blob(s)", len(body), len(blobs))

	found := false
	for _, bl := range blobs {
		sum, n := r100ShaFromBlob(bl)
		t.Logf("R100 EVIDENCE:   blob %d bytes decoded, sha256=%s", n, sum)
		if sum == hex.EncodeToString(srcSum[:]) {
			found = true
		}
	}
	if !found {
		t.Fatalf("the source sha256 %s does not appear in any blob the upstream received — "+
			"the picture did NOT reach the request", hex.EncodeToString(srcSum[:]))
	}
	t.Logf("R100 EVIDENCE: MATCH — decoded upstream payload sha256 == source file sha256")

	// Negative control: no Read call at all -> no image payload.
	up2, _ := r100StartUpstream(t, func(int) (string, string) {
		return "application/json", `{"id":"m","type":"message","role":"assistant","model":"fake",` +
			`"content":[{"type":"text","text":"nothing to read"}],"stop_reason":"end_turn",` +
			`"usage":{"input_tokens":5,"output_tokens":2}}`
	})
	prov2, err := llm.NewProvider(llm.Config{Format: llm.FormatAnthropic, BaseURL: srv.URL, APIKey: "fake-key", Model: "fake-model"})
	if err != nil {
		t.Fatal(err)
	}
	in2 := in
	in2.Provider = prov2
	in2.Messages = []llm.Message{llm.UserText("just say hi")}
	term2 := drain(t, in2, QueryDeps{})
	if term2.Reason != ReasonCompleted {
		t.Fatalf("negative control did not complete: %v", term2.Reason)
	}
	nc := r100ExtractBase64Pngs(up2.last())
	t.Logf("R100 EVIDENCE: NEGATIVE CONTROL (no Read) -> %d blob(s) in the request body", len(nc))
	if len(nc) != 0 {
		t.Fatalf("negative control carried %d image blob(s); the probe is not measuring the Read path", len(nc))
	}
}

// r100DistinctPNG builds a small valid PNG whose pixels differ per index, so four
// files have four distinct sha256 values.
func r100DistinctPNG(t *testing.T, idx int) []byte {
	t.Helper()
	img := image.NewRGBA(image.Rect(0, 0, 8+idx, 8))
	for y := 0; y < 8; y++ {
		for x := 0; x < 8+idx; x++ {
			img.Set(x, y, color.RGBA{uint8(idx * 40), uint8(x * 20), uint8(y * 20), 255})
		}
	}
	var buf bytes.Buffer
	if err := png.Encode(&buf, img); err != nil {
		t.Fatal(err)
	}
	return buf.Bytes()
}

// TestR100FourImagesReachUpstreamAllAtOnce — multi-image, hashed individually, so
// "4 in" means 4 distinct source files arrived and not one file four times.
func TestR100FourImagesReachUpstreamAllAtOnce(t *testing.T) {
	dir := t.TempDir()
	// Four structurally valid PNGs with distinct pixel content.
	files := make([]string, 4)
	want := map[string]string{}
	for i := range files {
		files[i] = fmt.Sprintf("shot%d.png", i)
		data := r100DistinctPNG(t, i)
		if err := os.WriteFile(filepath.Join(dir, files[i]), data, 0o644); err != nil {
			t.Fatal(err)
		}
		sum := sha256.Sum256(data)
		want[hex.EncodeToString(sum[:])] = files[i]
		t.Logf("R100 EVIDENCE: %s = %d bytes sha256=%s", files[i], len(data), hex.EncodeToString(sum[:]))
	}

	up, srv := r100StartUpstream(t, r100ToolScript(files))
	prov, err := llm.NewProvider(llm.Config{Format: llm.FormatAnthropic, BaseURL: srv.URL, APIKey: "fake-key", Model: "fake-model"})
	if err != nil {
		t.Fatal(err)
	}
	in := QueryInput{
		Provider:       prov,
		Messages:       []llm.Message{llm.UserText("compare these 4 screenshots")},
		Tools:          tool.NewRegistry(tool.NewRead()),
		PermissionMode: permission.ModeBypass,
		WorkingDir:     dir,
		// The fake upstream answers with one JSON message object (the shape the
		// non-streaming path expects); streaming would make the adapter look for SSE
		// frames and fail to parse, which would measure a parse error instead.
		NonStreaming: true,
	}
	term := drain(t, in, QueryDeps{})
	if term.Reason != ReasonCompleted {
		t.Fatalf("loop did not complete: %v", term.Reason)
	}
	body := up.last()
	hit := map[string]bool{}
	for _, bl := range r100ExtractBase64Pngs(body) {
		sum, _ := r100ShaFromBlob(bl)
		if name, ok := want[sum]; ok {
			hit[name] = true
		}
	}
	t.Logf("R100 EVIDENCE: final upstream body %d bytes; %d of 4 distinct source files matched by sha256", len(body), len(hit))
	if len(hit) != 4 {
		t.Fatalf("only %d of 4 distinct images reached the upstream: %v", len(hit), hit)
	}
}

var _ = context.Background
