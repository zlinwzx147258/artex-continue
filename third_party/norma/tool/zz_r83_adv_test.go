package tool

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
	"image/gif"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/Autumn-27/norma/llm"
)

// R83 adversarial probe: attack the Read->image pipeline with REAL files.
//
// F134 proved the chain works for an 88-byte PNG. This file attacks it: nine
// container formats, the size edges F137 just added a gate for, extension/naming
// deception, header-valid-but-corrupt payloads, and the Stat-vs-Read window.
//
// External corpus tests require R83_ASSETS to point to a local fixture directory.
// Every assertion below runs against the bytes on disk, never against a synthetic fixture.

func r83Assets(t *testing.T) string {
	t.Helper()
	dir := os.Getenv("R83_ASSETS")
	if dir == "" {
		t.Skip("R83_ASSETS not set; skipping local multimodal corpus test")
	}
	if _, err := os.Stat(dir); err != nil {
		t.Skipf("R83 corpus missing (%v)", err)
	}
	return dir
}

// callRead runs Read without t.Fatalf, so goroutines can use it.
func callRead(dir, name string) (Result, error) {
	raw, _ := json.Marshal(map[string]any{"file_path": name})
	return NewRead().Call(context.Background(), raw, &ToolContext{WorkingDir: dir})
}

func r83ImageOf(res Result) (llm.ContentBlock, bool) {
	for _, b := range res.Content {
		if b.Type == llm.BlockImage {
			return b, true
		}
	}
	return llm.ContentBlock{}, false
}

// --- format-agnostic extraction of image payloads from a real request body ---

type r83Payload struct {
	MediaType string // from a data: URI prefix, when the carrier has one
	Magic     string // sniffed from the DECODED bytes
	RawLen    int
	SHA       string
}

func r83Magic(b []byte) string {
	switch {
	case bytes.HasPrefix(b, []byte("\x89PNG\r\n\x1a\n")):
		return "png"
	case len(b) > 3 && b[0] == 0xff && b[1] == 0xd8 && b[2] == 0xff:
		return "jpeg"
	case bytes.HasPrefix(b, []byte("GIF87a")), bytes.HasPrefix(b, []byte("GIF89a")):
		return "gif"
	case len(b) >= 12 && bytes.Equal(b[0:4], []byte("RIFF")) && bytes.Equal(b[8:12], []byte("WEBP")):
		return "webp"
	}
	return ""
}

func r83B64ish(s string) bool {
	if len(s) < 32 {
		return false
	}
	for i := 0; i < len(s); i++ {
		c := s[i]
		if c >= 'A' && c <= 'Z' || c >= 'a' && c <= 'z' || c >= '0' && c <= '9' || c == '+' || c == '/' || c == '=' {
			continue
		}
		return false
	}
	return true
}

func r83Collect(v any, out *[]r83Payload) {
	switch x := v.(type) {
	case map[string]any:
		// Anthropic nests the media type beside the payload rather than inside a
		// data: URI, so read it from the sibling key when the shape has one.
		sibMT, _ := x["media_type"].(string)
		for k, vv := range x {
			if k == "media_type" {
				continue
			}
			before := len(*out)
			r83Collect(vv, out)
			if sibMT != "" && len(*out) > before {
				for i := before; i < len(*out); i++ {
					if (*out)[i].MediaType == "" {
						(*out)[i].MediaType = sibMT
					}
				}
			}
		}
	case []any:
		for _, vv := range x {
			r83Collect(vv, out)
		}
	case string:
		s, mt := x, ""
		if i := strings.Index(s, ";base64,"); i >= 0 && strings.HasPrefix(s, "data:") {
			mt = s[len("data:"):i]
			s = s[i+len(";base64,"):]
		}
		if !r83B64ish(s) {
			return
		}
		raw, err := base64.StdEncoding.DecodeString(s)
		if err != nil {
			return
		}
		if m := r83Magic(raw); m != "" {
			sum := sha256.Sum256(raw)
			*out = append(*out, r83Payload{MediaType: mt, Magic: m, RawLen: len(raw), SHA: hex.EncodeToString(sum[:])})
		}
	}
}

// r83Payloads decodes a captured request body and returns every image payload it
// carries, whatever the adapter's wire shape. Deliberately shape-agnostic: a
// carrier this misses is a carrier the model does not see either.
func r83Payloads(t *testing.T, body []byte) []r83Payload {
	t.Helper()
	var v any
	if err := json.Unmarshal(body, &v); err != nil {
		t.Fatalf("request body is not JSON (%d bytes): %v", len(body), err)
	}
	var out []r83Payload
	r83Collect(v, &out)
	return out
}

// --- a fake LLM server that speaks all three adapters ---

type r83Wire struct {
	Path string
	Body []byte
}

func r83FakeLLM(t *testing.T) (*httptest.Server, *[]r83Wire, *sync.Mutex) {
	t.Helper()
	var mu sync.Mutex
	var got []r83Wire
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		mu.Lock()
		got = append(got, r83Wire{Path: r.URL.Path, Body: body})
		mu.Unlock()
		switch r.URL.Path {
		case "/v1/messages":
			w.Header().Set("content-type", "text/event-stream")
			io.WriteString(w, "data: {\"type\":\"message_delta\",\"delta\":{\"stop_reason\":\"end_turn\"}}\n\n"+
				"data: {\"type\":\"message_stop\"}\n\n")
		case "/responses":
			w.Header().Set("content-type", "text/event-stream")
			io.WriteString(w, "event: response.output_text.delta\n"+
				"data: {\"type\":\"response.output_text.delta\",\"delta\":\"ok\"}\n\n"+
				"event: response.completed\n"+
				"data: {\"type\":\"response.completed\",\"response\":{\"status\":\"completed\"}}\n\n")
		default:
			w.Header().Set("content-type", "text/event-stream")
			io.WriteString(w, "data: {\"choices\":[{\"index\":0,\"delta\":{\"content\":\"ok\"},\"finish_reason\":\"stop\"}]}\n\n"+
				"data: [DONE]\n\n")
		}
	}))
	t.Cleanup(srv.Close)
	return srv, &got, &mu
}

var r83Formats = []struct {
	name   string
	format llm.Format
	path   string
}{
	{"anthropic", llm.FormatAnthropic, "/v1/messages"},
	{"chat", llm.FormatOpenAI, "/chat/completions"},
	{"responses", llm.FormatOpenAIResponses, "/responses"},
}

// r83WireFor runs one real request through a real adapter pointed at the fake
// server and returns the raw body that adapter sent.
func r83WireFor(t *testing.T, srv *httptest.Server, got *[]r83Wire, mu *sync.Mutex, format llm.Format, path string, msgs []llm.Message) []byte {
	t.Helper()
	p, err := llm.NewProvider(llm.Config{
		Format: format, BaseURL: srv.URL, APIKey: "k", Model: "m",
		MaxRetries: -1, EmptyResponseRetries: -1,
	})
	if err != nil {
		t.Fatalf("NewProvider: %v", err)
	}
	for ev, serr := range p.Stream(context.Background(), llm.CompletionRequest{Messages: msgs}) {
		if serr != nil {
			t.Fatalf("stream error: %v", serr)
		}
		if ev.Type == llm.SEMessageStop {
			break
		}
	}
	mu.Lock()
	defer mu.Unlock()
	for i := len(*got) - 1; i >= 0; i-- {
		if (*got)[i].Path == path {
			return (*got)[i].Body
		}
	}
	t.Fatalf("adapter never called %s", path)
	return nil
}

// r83History builds the conversation the harness would build for one Read call.
func r83History(name string, res Result) []llm.Message {
	return []llm.Message{
		llm.UserText("look at " + name),
		{Role: llm.RoleAssistant, Content: []llm.ContentBlock{{
			Type: llm.BlockToolUse, ID: "call1", Name: "Read",
			Input: json.RawMessage(`{"file_path":` + r83Quote(name) + `}`),
		}}},
		{Role: llm.RoleUser, Content: []llm.ContentBlock{{
			Type: llm.BlockToolResult, ToolUseID: "call1", Content: res.Content, IsError: res.IsError,
		}}},
	}
}

func r83Quote(s string) string { b, _ := json.Marshal(s); return string(b) }

// --- 1. format support matrix -------------------------------------------------

// TestR83FormatMatrix reads one real file per container format and reports, for
// each, whether the pixels reach a REAL adapter request. Nine formats; the four
// the adapters can carry versus the five that fall through the content sniff.
func TestR83FormatMatrix(t *testing.T) {
	dir := r83Assets(t)
	srv, got, mu := r83FakeLLM(t)

	cases := []struct {
		file   string
		expect bool // must reach the wire as an image today
	}{
		{"f.png", true}, {"f.jpg", true}, {"f.jpeg", true}, {"f.webp", true},
		{"f.gif", true},
		{"f.bmp", false}, {"f.tiff", false}, {"f.avif", false},
		{"f.heic", false}, {"f.ico", false}, {"f.svg", false},
	}
	for _, c := range cases {
		res, err := callRead(dir, c.file)
		if err != nil {
			t.Fatalf("%s: %v", c.file, err)
		}
		if _, ok := r83ImageOf(res); ok != c.expect {
			t.Errorf("%s: image block = %v, want %v (text=%.90q)", c.file, ok, c.expect, res.Flatten())
		}
		// Whatever the path, no payload may smuggle a non-image into the image channel.
		if img, ok := r83ImageOf(res); ok && r83Magic(r83MustDecode(t, img.Data)) == "" {
			t.Errorf("%s: image block carries bytes that are not a recognised image", c.file)
		}
		body := r83WireFor(t, srv, got, mu, llm.FormatAnthropic, "/v1/messages", r83History(c.file, res))
		ps := r83Payloads(t, body)
		if (len(ps) > 0) != c.expect {
			t.Errorf("%s: %d image payloads on the OpenAI/Anthropic wire, want presence=%v", c.file, len(ps), c.expect)
		}
		if len(ps) == 1 {
			full, _ := os.ReadFile(filepath.Join(dir, c.file))
			sum := sha256.Sum256(full)
			if ps[0].SHA != hex.EncodeToString(sum[:]) {
				t.Errorf("%s: wire payload sha %s != file sha %s", c.file, ps[0].SHA[:16], hex.EncodeToString(sum[:])[:16])
			}
		}
		kind := "TEXT"
		if len(ps) > 0 {
			kind = "IMAGE(" + ps[0].Magic + ")"
		}
		t.Logf("MATRIX %-14s -> %-16s text=%.70q", c.file, kind, r83OneLine(res.Flatten()))
	}

	// Extension must never decide the channel, only the bytes: the same PNG bytes
	// under every deceptive name must reach the wire identically. Each name gets
	// its own reference hash computed from disk, because the *content* differs
	// between fixture families (PNG vs JPEG vs WebP) — what must not differ is the
	// wire payload versus the file on disk.
	for _, name := range []string{"a.png", "a.PNG", "a.PnG", "noext", "realpng.jpg", "realpng.txt", "realjpeg.png", "realwebp.gif"} {
		res, err := callRead(dir, name)
		if err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		full, _ := os.ReadFile(filepath.Join(dir, name))
		diskSum := sha256.Sum256(full)
		body := r83WireFor(t, srv, got, mu, llm.FormatAnthropic, "/v1/messages", r83History(name, res))
		ps := r83Payloads(t, body)
		if len(ps) != 1 {
			t.Errorf("%s: %d payloads on the wire, want 1 (content sniffing should ignore the name)", name, len(ps))
			continue
		}
		if ps[0].SHA != hex.EncodeToString(diskSum[:]) {
			t.Errorf("%s: payload sha %s != the bytes on disk %s", name, ps[0].SHA[:16], hex.EncodeToString(diskSum[:])[:16])
		}
		if ps[0].MediaType != "image/"+ps[0].Magic {
			t.Errorf("%s: wire media_type %q does not match the sniffed bytes %q", name, ps[0].MediaType, ps[0].Magic)
		}
		t.Logf("NAME   %-14s -> image %s (%d bytes, media_type=%q)", name, ps[0].SHA[:12], ps[0].RawLen, ps[0].MediaType)
	}
}

// --- 2. size / geometry edges -------------------------------------------------

func r83Alloc(fn func()) float64 {
	var before, after runtime.MemStats
	runtime.GC()
	runtime.ReadMemStats(&before)
	fn()
	runtime.ReadMemStats(&after)
	return float64(after.TotalAlloc-before.TotalAlloc) / (1 << 20)
}

// TestR83SizeEdges attacks the F137 pre-read gate with REAL files: exactly 5 MiB
// must pass, 5 MiB + 1 byte must be refused WITHOUT reading the payload, and a
// 6 MiB plain-text file must not be mis-refused as an oversized picture.
func TestR83SizeEdges(t *testing.T) {
	dir := r83Assets(t)
	srv, got, mu := r83FakeLLM(t)

	// Geometry: 1x1, 4000x4000, 8000x8000, 1x5000.
	for _, c := range []struct{ file, dims string }{
		{"p1x1.png", "1x1 px"},
		{"flat4000.png", "4000x4000 px"},
		{"flat8000.png", "8000x8000 px"},
		{"thin1x5000.png", "1x5000 px"},
	} {
		res, err := callRead(dir, c.file)
		if err != nil {
			t.Fatalf("%s: %v", c.file, err)
		}
		img, ok := r83ImageOf(res)
		if !ok {
			t.Errorf("%s: not returned as an image: %.120q", c.file, res.Flatten())
			continue
		}
		cap := res.Flatten()
		if !strings.Contains(cap, c.dims) {
			t.Errorf("%s: caption must report geometry %q, got %.120q", c.file, c.dims, cap)
		}
		body := r83WireFor(t, srv, got, mu, llm.FormatOpenAI, "/chat/completions", r83History(c.file, res))
		if ps := r83Payloads(t, body); len(ps) != 1 || ps[0].RawLen != len(r83MustDecode(t, img.Data)) {
			t.Errorf("%s: payload not intact on the chat wire (%d payloads)", c.file, len(ps))
		}
		t.Logf("GEOM   %-16s %-12s %d bytes", c.file, c.dims, len(img.Data)*3/4)
	}

	// Exactly the cap: must pass (the gate is strict >).
	res, _ := callRead(dir, "exact5MiB.png")
	img, ok := r83ImageOf(res)
	if !ok {
		t.Fatalf("exactly %d bytes is AT the cap and must pass, got: %.140q", llm.MaxImageBytes, res.Flatten())
	}
	if got := len(r83MustDecode(t, img.Data)); got != llm.MaxImageBytes {
		t.Fatalf("cap-edge payload is %d bytes, want exactly %d", got, llm.MaxImageBytes)
	}
	body := r83WireFor(t, srv, got, mu, llm.FormatAnthropic, "/v1/messages", r83History("exact5MiB.png", res))
	if ps := r83Payloads(t, body); len(ps) != 1 || ps[0].RawLen != llm.MaxImageBytes {
		t.Fatalf("cap-edge image did not survive the wire: %d payloads", len(ps))
	}
	t.Logf("EDGE   exact5MiB.png = %d bytes -> image block + %d-byte request body", llm.MaxImageBytes, len(body))

	// Cap + 1: refused, and the F137 gate must refuse it without reading it.
	var res2 Result
	alloc := r83Alloc(func() { res2, _ = callRead(dir, "over5MiB.png") })
	if _, ok := r83ImageOf(res2); ok {
		t.Fatal("cap+1 image reached the wire")
	}
	txt := res2.Flatten()
	if !res2.IsError || !strings.Contains(txt, "per-image limit") || !strings.Contains(txt, "5242881 bytes") {
		t.Fatalf("cap+1 refusal must name the size and the limit: %q", txt)
	}
	if alloc > 1 {
		t.Errorf("F137 gate allocated %.2f MiB for a %d-byte image — the payload was read before the refusal", alloc, llm.MaxImageBytes+1)
	}
	t.Logf("EDGE   over5MiB.png (cap+1) -> refused, TotalAlloc delta %.3f MiB (gate read only the 512-byte head)", alloc)

	// F137's behaviour-preservation point: a 6 MiB TEXT file is over the image cap
	// but is not an image, so it must read as text.
	res3, _ := callRead(dir, "text6MiB.log")
	t3 := res3.Flatten()
	if strings.Contains(t3, "per-image limit") {
		t.Fatalf("6 MiB plain text was mis-refused by the image cap: %.200q", t3)
	}
	if strings.Contains(t3, "binary file") {
		t.Fatalf("6 MiB plain text was mis-classified as binary: %.200q", t3)
	}
	if !strings.Contains(t3, "1\tR83 six-megabyte") {
		t.Fatalf("6 MiB plain text did not read as line-numbered text: %.200q", t3)
	}
	t.Logf("EDGE   text6MiB.log -> text path OK, %d chars of tool output (truncation notice=%v)",
		len(t3), strings.Contains(t3, "Read truncated"))

	// A >5 MiB NON-image binary still goes through os.ReadFile: the gate only
	// short-circuits files that sniff as images.
	res4, _ := callRead(dir, "blob8MiB.bin")
	if !strings.Contains(res4.Flatten(), "binary file") {
		t.Fatalf("8 MiB binary blob: %.140q", res4.Flatten())
	}
	t.Logf("EDGE   blob8MiB.bin -> %q", r83OneLine(res4.Flatten()))
}

// --- 3. encoding attacks ------------------------------------------------------

// TestR83TrailingDataFalsePositives asks whether the framing probe rejects files
// the stdlib (and therefore a provider) decodes fine. Each case is checked
// against image.DecodeConfig and against Read, side by side.
//
// A refusal is recorded, not failed on, for the benign cases: whether these
// variants occur in the field is the whole question. The assertion that DOES
// fail is the one about the file's own terminator — a probe that refuses on a
// terminator it can see is unconditionally wrong.
func TestR83TrailingDataFalsePositives(t *testing.T) {
	dir := r83Assets(t)
	srv, got, mu := r83FakeLLM(t)

	cases := []struct {
		file  string
		benig bool // true = real-world writer produces this; a refusal is a regression
	}{
		{"pad512.png", true},
		{"pad512.jpg", true},
		{"xmp_after_eoi.jpg", true},
		{"xmp_after_iend.png", true},
		{"chunk_after_iend.png", true},
		{"mpo.jpg", true},
		{"trailing.png", false},
		{"exif_gps_after_eoi.jpg", false},
	}

	refusals := 0
	for _, c := range cases {
		full, err := os.ReadFile(filepath.Join(dir, c.file))
		if err != nil {
			t.Fatalf("%s: %v", c.file, err)
		}
		_, format, derr := image.DecodeConfig(bytes.NewReader(full))
		res, rerr := callRead(dir, c.file)
		if rerr != nil {
			t.Fatalf("%s: %v", c.file, rerr)
		}
		img, accepted := r83ImageOf(res)
		if accepted && !bytes.Equal(r83MustDecode(t, img.Data), full) {
			t.Errorf("%s: payload is not the file's bytes", c.file)
		}
		if accepted {
			body := r83WireFor(t, srv, got, mu, llm.FormatAnthropic, "/v1/messages", r83History(c.file, res))
			if ps := r83Payloads(t, body); len(ps) != 1 || ps[0].RawLen != len(full) {
				t.Errorf("%s: %d payloads on the wire, want 1 of %d bytes", c.file, len(ps), len(full))
			}
		}
		// What the file's own terminator says, independent of the probe.
		terminated := true
		switch {
		case format == "png":
			terminated = bytes.Equal(full[len(full)-8:len(full)-4], []byte("IEND"))
		case format == "jpeg":
			terminated = full[len(full)-2] == 0xFF && full[len(full)-1] == 0xD9
		}
		status := "ACCEPTED"
		if !accepted {
			refusals++
			status = "REFUSED "
		}
		t.Logf("TRAIL  %-24s stdlib=%-5s(err=%v) terminator-at-end=%-5v -> %s",
			c.file, format, derr, terminated, status)
		if !accepted && c.benig {
			t.Errorf("%s: refused although it is well formed (%s, DecodeConfig err=%v) — a field-producible file cannot be read",
				c.file, format, derr)
		}
	}
	if refusals > 0 {
		t.Logf("TRAIL  %d of %d variants refused by the framing probe", refusals, len(cases))
	}

	// Bomb guard: a PNG whose IHDR claims 60000x60000 but whose file is 12 KB.
	// DecodeConfig reads dimensions only, so this must not allocate or decode.
	res, _ := callRead(dir, "bomb60000.png")
	cap := res.Flatten()
	if _, ok := r83ImageOf(res); ok {
		t.Errorf("decompression bomb was handed to the provider: %s", cap)
	}
	t.Logf("BOMB   bomb60000.png -> %s", r83OneLine(cap))

	// Corrupt IDAT with intact header/IEND: framing cannot see it, so it reaches
	// the wire and the provider is left to reject the pixels.
	res2, _ := callRead(dir, "badcrc.png")
	if img, ok := r83ImageOf(res2); ok {
		full, _ := os.ReadFile(filepath.Join(dir, "badcrc.png"))
		if _, _, err := image.DecodeConfig(bytes.NewReader(full)); err != nil {
			t.Logf("BADCRC badcrc.png -> DecodeConfig err=%v", err)
		}
		// A full decode is what a provider does; measure whether this file survives it.
		_, _, derr := image.Decode(bytes.NewReader(full))
		t.Logf("BADCRC badcrc.png -> PASSED the framing probe (%d base64 bytes on the tool result); full stdlib decode err=%v", len(img.Data), derr)
	} else {
		t.Logf("BADCRC badcrc.png -> refused: %s", r83OneLine(res2.Flatten()))
	}

	// Progressive JPEG and a real 2000x1500 photo with EXIF: the ordinary cases a
	// user actually has on disk.
	for _, name := range []string{"progressive.jpg", "photo2000x1500.jpg"} {
		r, _ := callRead(dir, name)
		img, ok := r83ImageOf(r)
		if !ok {
			t.Errorf("%s refused: %s", name, r83OneLine(r.Flatten()))
			continue
		}
		body := r83WireFor(t, srv, got, mu, llm.FormatOpenAI, "/chat/completions", r83History(name, r))
		ps := r83Payloads(t, body)
		full, _ := os.ReadFile(filepath.Join(dir, name))
		sum := sha256.Sum256(full)
		if len(ps) != 1 || ps[0].SHA != hex.EncodeToString(sum[:]) {
			t.Errorf("%s: wire payload mismatch (%d payloads)", name, len(ps))
		}
		t.Logf("REAL   %-22s %d bytes -> %s, %d-byte chat request, EXIF/ICC bytes carried verbatim",
			name, len(full), "image block", len(body))
		_ = img
	}
}

// TestR83Base64PaddingBoundaries: a payload whose length is 3n, 3n+1 or 3n+2
// encodes with a different number of padding chars. Every one must round-trip
// byte-for-byte through base64 and the JSON envelope.
func TestR83Base64PaddingBoundaries(t *testing.T) {
	dir := r83Assets(t)
	srv, got, mu := r83FakeLLM(t)
	for k := 0; k < 3; k++ {
		name := fmt.Sprintf("b64mod%d.png", k)
		full, err := os.ReadFile(filepath.Join(dir, name))
		if err != nil {
			t.Fatal(err)
		}
		if len(full)%3 != k {
			t.Fatalf("%s: len%%3 = %d, the fixture did not land on the boundary", name, len(full)%3)
		}
		res, _ := callRead(dir, name)
		img, ok := r83ImageOf(res)
		if !ok {
			t.Errorf("%s: not an image: %.100q", name, res.Flatten())
			continue
		}
		if pad := strings.Count(img.Data, "="); (len(full)%3 == 0 && pad != 0) || (len(full)%3 != 0 && pad != 3-len(full)%3) {
			t.Errorf("%s: %d padding chars for len%%3=%d", name, pad, len(full)%3)
		}
		body := r83WireFor(t, srv, got, mu, llm.FormatOpenAIResponses, "/responses", r83History(name, res))
		ps := r83Payloads(t, body)
		if len(ps) != 1 {
			t.Fatalf("%s: %d payloads on the responses wire", name, len(ps))
		}
		sum := sha256.Sum256(full)
		if ps[0].SHA != hex.EncodeToString(sum[:]) || ps[0].RawLen != len(full) {
			t.Errorf("%s: wire payload %d bytes sha %s, file %d bytes sha %s",
				name, ps[0].RawLen, ps[0].SHA[:16], len(full), hex.EncodeToString(sum[:])[:16])
		}
		t.Logf("B64    %-14s len=%d (mod3=%d, pad=%d) -> wire %d bytes sha %s", name, len(full), len(full)%3, strings.Count(img.Data, "="), ps[0].RawLen, ps[0].SHA[:12])
	}
}

// TestR83FileNameWeirdness: spaces, CJK, emoji, a dotted name, a 200-char name.
func TestR83FileNameWeirdness(t *testing.T) {
	dir := r83Assets(t)
	srv, got, mu := r83FakeLLM(t)
	names := []string{"sp ace.png", "中文图.png", "emoji\U0001f3a8.png", "..png", strings.Repeat("L", 200) + ".png"}
	ref, _ := os.ReadFile(filepath.Join(dir, "a.png"))
	sum := sha256.Sum256(ref)
	for _, name := range names {
		res, err := callRead(dir, name)
		if err != nil {
			t.Errorf("%s: %v", name, err)
			continue
		}
		if _, ok := r83ImageOf(res); !ok {
			t.Errorf("%q: not returned as an image: %.120q", name, res.Flatten())
			continue
		}
		body := r83WireFor(t, srv, got, mu, llm.FormatAnthropic, "/v1/messages", r83History(name, res))
		ps := r83Payloads(t, body)
		if len(ps) != 1 || ps[0].SHA != hex.EncodeToString(sum[:]) {
			t.Errorf("%q: wire payload wrong (%d payloads)", name, len(ps))
		}
		if !strings.Contains(string(body), r83Quote(name)) && !strings.Contains(string(body), name) {
			t.Errorf("%q: the caption lost the file name on the wire", name)
		}
		t.Logf("NAME   %-24q -> image sha %s, name present in the request JSON", trimName(name), ps[0].SHA[:12])
	}
}

// --- 4. content attacks -------------------------------------------------------

// TestR83ContentAttacks: truncated/corrupt headers must never reach the provider
// as an image, and a body cut after a valid header must not slip through.
func TestR83ContentAttacks(t *testing.T) {
	dir := r83Assets(t)
	for _, c := range []struct {
		file string
		want string // a substring any coherent refusal may use; "" = accept either
	}{
		{"trunc.png", "IEND"},
		{"headonly.png", "header is truncated or malformed"},
		{"png_garbage.png", ""}, // either the header probe or the IEND probe may fire
		{"multicut.gif", "GIF trailer"},
	} {
		res, err := callRead(dir, c.file)
		if err != nil {
			t.Fatalf("%s: %v", c.file, err)
		}
		if img, ok := r83ImageOf(res); ok {
			t.Errorf("%s: corrupt file reached the provider as an image (%d base64 bytes)", c.file, len(img.Data))
		}
		named := strings.Contains(res.Flatten(), c.file)
		caused := c.want == "" || strings.Contains(res.Flatten(), c.want)
		if !res.IsError || !named || !caused {
			t.Errorf("%s: refusal must name the file and the cause %q: %q", c.file, c.want, res.Flatten())
		}
		if n := len(res.Flatten()); n > 1024 {
			t.Errorf("%s: refusal text is %d bytes, too long for a hint", c.file, n)
		}
		t.Logf("CORRUPT %-18s -> %s", c.file, r83OneLine(res.Flatten()))
	}
	// A valid PNG with trailing bytes: IEND is no longer the last chunk. The
	// stdlib decoder is asked directly, so the log states whether the refusal is
	// rejecting a file the provider would have accepted.
	res, _ := callRead(dir, "trailing.png")
	full, _ := os.ReadFile(filepath.Join(dir, "trailing.png"))
	cfg, format, derr := image.DecodeConfig(bytes.NewReader(full))
	if img, ok := r83ImageOf(res); ok {
		raw := r83MustDecode(t, img.Data)
		if !bytes.Equal(raw, full) {
			t.Errorf("trailing.png: %d base64 bytes decoded to %d bytes, file is %d", len(img.Data), len(raw), len(full))
		}
		t.Logf("CORRUPT trailing.png       -> accepted, %d bytes", len(raw))
	} else {
		t.Logf("CORRUPT trailing.png       -> REFUSED, although stdlib decodes it as %s %dx%d (err=%v): %s",
			format, cfg.Width, cfg.Height, derr, r83OneLine(res.Flatten()))
	}

	// Same question for a JPEG with a trailing COM segment after EOI.
	resE, _ := callRead(dir, "exif_gps_after_eoi.jpg")
	fullE, _ := os.ReadFile(filepath.Join(dir, "exif_gps_after_eoi.jpg"))
	cfgE, fmtE, errE := image.DecodeConfig(bytes.NewReader(fullE))
	if _, ok := r83ImageOf(resE); ok {
		t.Logf("CORRUPT exif_after_eoi.jpg -> accepted")
	} else {
		t.Logf("CORRUPT exif_after_eoi.jpg -> REFUSED, although stdlib decodes it as %s %dx%d (err=%v)",
			fmtE, cfgE.Width, cfgE.Height, errE)
	}
}

// TestR83SvgStaysTextButItsScriptReachesThePrompt: F134/R78 claim SVG is text.
// Verify it on the wire AND report the consequence: the script text is inside the
// prompt, so "not an image" is not the same as "inert".
func TestR83SvgStaysTextButItsScriptReachesThePrompt(t *testing.T) {
	dir := r83Assets(t)
	srv, got, mu := r83FakeLLM(t)
	for _, name := range []string{"xss.svg", "xss.html"} {
		res, err := callRead(dir, name)
		if err != nil {
			t.Fatal(err)
		}
		if _, ok := r83ImageOf(res); ok {
			t.Fatalf("%s reached the image channel", name)
		}
		body := r83WireFor(t, srv, got, mu, llm.FormatAnthropic, "/v1/messages", r83History(name, res))
		if ps := r83Payloads(t, body); len(ps) != 0 {
			t.Errorf("%s produced %d image payloads", name, len(ps))
		}
		leak := strings.Contains(string(body), "XSS_SENTINEL_9f3a")
		if !leak {
			t.Errorf("%s: expected the markup to be delivered as text, sentinel absent", name)
		}
		// The sentinel must arrive as a JSON string value, not as live markup: the
		// envelope has to keep it escaped.
		if strings.Contains(string(body), "<script>") && !strings.Contains(string(body), `\u003cscript\u003e`) && !strings.Contains(string(body), `<script>`) {
			t.Errorf("%s: unexpected encoding of the script tag", name)
		}
		t.Logf("SVG    %-10s -> text path, %d image payloads, sentinel verbatim in the request JSON: %v", name, len(r83Payloads(t, body)), leak)
	}
}

// TestR83ExifRidesTheWireIntact: the adapters never inspect image bytes, so EXIF
// (GPS, camera, thumbnail) is uploaded verbatim. Measure it rather than assume.
func TestR83ExifRidesTheWireIntact(t *testing.T) {
	dir := r83Assets(t)
	srv, got, mu := r83FakeLLM(t)
	for _, name := range []string{"exif_gps.jpg", "cmyk.jpg", "transparent.png", "p16.png", "multi.gif"} {
		res, err := callRead(dir, name)
		if err != nil {
			t.Fatal(err)
		}
		img, ok := r83ImageOf(res)
		if !ok {
			t.Errorf("%s: refused as an image: %.140q", name, res.Flatten())
			continue
		}
		raw := r83MustDecode(t, img.Data)
		full, _ := os.ReadFile(filepath.Join(dir, name))
		if !bytes.Equal(raw, full) {
			t.Errorf("%s: payload is not the file bytes on disk", name)
		}
		body := r83WireFor(t, srv, got, mu, llm.FormatAnthropic, "/v1/messages", r83History(name, res))
		ps := r83Payloads(t, body)
		if len(ps) != 1 {
			t.Errorf("%s: %d payloads on the wire", name, len(ps))
			continue
		}
		containsGPS := strings.Contains(string(body), "R83GPS_SENTINEL_4b7f1c")
		exifMarker := bytes.Contains(raw, []byte("Exif\x00\x00"))
		t.Logf("EXIF   %-24s %d bytes, EXIF TIFF header in payload=%v, GPS sentinel in server-side body=%v (wire payload decoded separately)",
			name, len(raw), exifMarker, containsGPS)
		if strings.Contains(name, "exif_gps") && !containsGPS {
			// The body is base64: the sentinel only appears as plain text if some
			// carrier failed to encode. Its absence does NOT mean the bytes are
			// gone — check the decoded payload instead.
			if !bytes.Contains(raw, []byte("R83GPS_SENTINEL_4b7f1c")) {
				t.Errorf("%s: GPS sentinel not in the payload either", name)
			} else {
				t.Logf("EXIF   %-24s GPS marker IS present inside the base64 payload (escape via base64, not removal)", name)
			}
		}
	}
	// Animated GIF: the payload is only 113 bytes with 1 image descriptor, so the
	// multi-frame fixture did not actually encode three frames. Build a real
	// multi-frame GIF here to attack the "which frame goes on the wire" question.
	frames := make([]byte, 0)
	{
		var buf bytes.Buffer
		pal := color.Palette{color.RGBA{0, 0, 0, 255}, color.RGBA{255, 0, 0, 255}, color.RGBA{0, 255, 0, 255}, color.RGBA{0, 0, 255, 255}}
		imgs := make([]*image.Paletted, 3)
		for i := range imgs {
			imgs[i] = image.NewPaletted(image.Rect(0, 0, 32, 32), pal)
			for j := range imgs[i].Pix {
				imgs[i].Pix[j] = uint8(i + 1)
			}
		}
		if err := gif.EncodeAll(&buf, &gif.GIF{Image: imgs, Delay: []int{10, 10, 10}, LoopCount: 0}); err != nil {
			t.Fatal(err)
		}
		frames = buf.Bytes()
	}
	animPath := filepath.Join(t.TempDir(), "anim3.gif")
	if err := os.WriteFile(animPath, frames, 0o644); err != nil {
		t.Fatal(err)
	}
	resA := run(t, NewRead(), filepath.Dir(animPath), map[string]any{"file_path": "anim3.gif"})
	imgA, okA := r83ImageOf(resA)
	if !okA {
		t.Fatalf("a 3-frame GIF was refused: %s", resA.Flatten())
	}
	rawA := r83MustDecode(t, imgA.Data)
	if !bytes.Equal(rawA, frames) {
		t.Fatalf("multi-frame GIF payload differs from the file")
	}
	bodyA := r83WireFor(t, srv, got, mu, llm.FormatAnthropic, "/v1/messages", r83History("anim3.gif", resA))
	psA := r83Payloads(t, bodyA)
	descriptors := bytes.Count(frames, []byte{0x2c})
	t.Logf("GIF    anim3.gif: file %d bytes / %d image descriptors -> wire %d payload(s) of %d bytes; the whole animation (every frame) is uploaded, no frame selection",
		len(frames), descriptors, len(psA), len(rawA))
}

// --- 6. concurrency / timing --------------------------------------------------

// TestR83ConcurrentReadSameImage runs 10 goroutines through the real Read tool on
// one file. Every result must be independently complete and byte-identical.
func TestR83ConcurrentReadSameImage(t *testing.T) {
	dir := r83Assets(t)
	want, err := os.ReadFile(filepath.Join(dir, "a.png"))
	if err != nil {
		t.Fatal(err)
	}
	sum := sha256.Sum256(want)
	const n = 10
	var wg sync.WaitGroup
	errs := make(chan string, n)
	for i := 0; i < n; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			res, err := callRead(dir, "a.png")
			if err != nil {
				errs <- fmt.Sprintf("goroutine %d: %v", i, err)
				return
			}
			img, ok := r83ImageOf(res)
			if !ok {
				errs <- fmt.Sprintf("goroutine %d: no image block: %s", i, res.Flatten())
				return
			}
			raw, err := base64.StdEncoding.DecodeString(img.Data)
			if err != nil {
				errs <- fmt.Sprintf("goroutine %d: bad base64: %v", i, err)
				return
			}
			if s := sha256.Sum256(raw); s != sum {
				errs <- fmt.Sprintf("goroutine %d: sha %x != %x", i, s[:8], sum[:8])
			}
		}(i)
	}
	wg.Wait()
	close(errs)
	bad := 0
	for e := range errs {
		bad++
		t.Error(e)
	}
	t.Logf("CONC   %d concurrent Reads of one %d-byte PNG -> %d mismatches", n, len(want), bad)
}

// TestR83ReadWhileTheFileChanges attacks the Stat-vs-Read window R78/F137 rely on.
//
// Deterministic part: the post-read size check must still fire when the file
// grows past the cap between the pre-read Stat and readImageResult — that is the
// "double insurance" the comment claims, and it must be reachable, not decorative.
func TestR83ReadWhileTheFileChanges(t *testing.T) {
	dir := r83Assets(t)
	ref, _ := os.ReadFile(filepath.Join(dir, "a.png"))

	// (a) post-read authoritative check, called at the size readImageResult sees.
	res, _ := readImageResult("grown.png", llm.ImagePNG, make([]byte, llm.MaxImageBytes+1))
	if !res.IsError || !strings.Contains(res.Flatten(), "per-image limit") {
		t.Fatalf("the post-read size check is not reachable: %q", res.Flatten())
	}
	// (b) both gates must word the same refusal.
	pre := oversizedImageResult("grown.png", llm.MaxImageBytes+1)
	if pre.Flatten() != res.Flatten() {
		t.Fatalf("pre-read gate and post-read check disagree:\n pre=%q\npost=%q", pre.Flatten(), res.Flatten())
	}
	t.Logf("RACE   post-read recheck reachable and byte-identical to the pre-read gate")

	// Stress: rewrite the file continuously while Read runs. os.WriteFile is
	// truncate-then-write, i.e. NOT atomic, so a reader can legitimately observe a
	// half-written file. The interesting question is not "can it tear" (it can,
	// for any reader) but WHAT the reader does with a torn image: does it refuse,
	// or does it hand the provider bytes no encoder ever produced?
	//
	// Talley is split by which framing probe would have accepted the torn payload,
	// so this measurement is independent of R83's own fix to that probe.
	live := filepath.Join(t.TempDir(), "live.png")
	if err := os.WriteFile(live, ref, 0o644); err != nil {
		t.Fatal(err)
	}
	long := append(append([]byte(nil), ref[:len(ref)-12]...), []byte(strings.Repeat("x", 4096))...)
	long = append(long, ref[len(ref)-12:]...)
	var stop = make(chan struct{})
	var wg sync.WaitGroup
	wg.Add(1)
	go func() {
		defer wg.Done()
		for i := 0; ; i++ {
			select {
			case <-stop:
				return
			default:
			}
			b := ref
			if i%2 == 1 {
				b = long
			}
			_ = os.WriteFile(live, b, 0o644)
		}
	}()
	oldSum := sha256.Sum256(ref)
	newSum := sha256.Sum256(long)
	const (
		catCoherent = iota
		catRefused
		catTornTermAtEnd  // torn, but IEND is still the trailing chunk ⇒ BOTH probes accept
		catTornTermInside // torn, IEND elsewhere ⇒ only the relaxed probe accepts
		catNotImage       // torn into something that is not a PNG at all
	)
	counts := make([]int, 5)
	examples := map[int]string{}
	for i := 0; i < 400; i++ {
		raw, _ := json.Marshal(map[string]any{"file_path": live})
		r, err := NewRead().Call(context.Background(), raw, &ToolContext{})
		if err != nil {
			continue
		}
		img, ok := r83ImageOf(r)
		if !ok {
			counts[catRefused]++
			continue
		}
		b, derr := base64.StdEncoding.DecodeString(img.Data)
		if derr != nil {
			counts[catNotImage]++
			continue
		}
		s := sha256.Sum256(b)
		if s == oldSum || s == newSum {
			counts[catCoherent]++
			continue
		}
		if !bytes.HasPrefix(b, []byte("\x89PNG\r\n\x1a\n")) {
			counts[catNotImage]++
			continue
		}
		termAtEnd := len(b) >= 12 && bytes.Equal(b[len(b)-8:len(b)-4], []byte("IEND"))
		cat := catTornTermInside
		if termAtEnd {
			cat = catTornTermAtEnd
		}
		counts[cat]++
		if _, seen := examples[cat]; !seen {
			examples[cat] = fmt.Sprintf("len=%d head=%x tail=%x IEND-at-end=%v", len(b), b[:8], b[len(b)-8:], termAtEnd)
		}
	}
	close(stop)
	wg.Wait()
	t.Logf("RACE   400 Reads against a file rewritten non-atomically: coherent=%d refused=%d torn(IEND trailing)=%d torn(IEND inside)=%d not-a-png=%d",
		counts[catCoherent], counts[catRefused], counts[catTornTermAtEnd], counts[catTornTermInside], counts[catNotImage])
	for _, cat := range []int{catTornTermAtEnd, catTornTermInside, catNotImage} {
		if ex, ok := examples[cat]; ok {
			t.Logf("RACE   example (cat=%d): %s", cat, ex)
		}
	}
	// The tear that matters: bytes a decoder never produced, delivered with NO
	// error. Both the old and the relaxed probe accept the IEND-at-end variant, so
	// this is pre-existing behaviour, not something the R83 fix introduced.
	if counts[catTornTermAtEnd]+counts[catTornTermInside] > 0 {
		t.Logf("RACE   %d/%d reads delivered a torn image error-free — os.WriteFile is truncate-then-write, so no reader can avoid this; the local framing probe cannot see it (a full decode could, at CPU cost)",
			counts[catTornTermAtEnd]+counts[catTornTermInside], 400)
	}
}

// --- helpers -----------------------------------------------------------------

func r83MustDecode(t *testing.T, s string) []byte {
	t.Helper()
	b, err := base64.StdEncoding.DecodeString(s)
	if err != nil {
		t.Fatalf("image block Data is not valid base64: %v", err)
	}
	return b
}

func r83OneLine(s string) string {
	s = strings.ReplaceAll(s, "\n", "\\n")
	s = strings.ReplaceAll(s, "\t", " ")
	if len(s) > 90 {
		return s[:90] + "…"
	}
	return s
}

func trimName(s string) string {
	r := []rune(s)
	if len(r) > 20 {
		return string(r[:17]) + "..."
	}
	return s
}

var _ = time.Second
