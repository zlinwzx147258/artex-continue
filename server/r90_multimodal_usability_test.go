package server

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/Autumn-27/artex/agent"
	"github.com/Autumn-27/artex/db"
	"github.com/Autumn-27/norma/llm"
	"github.com/Autumn-27/norma/transcript"
)

// r90TranscriptStore gives the ChatAgent a real transcript store.
//
// This is not incidental: ChatAgent.Chat creates a FRESH session每 turn and
// re-loads history via Session.Resume, so an agent built with a nil store starts
// every turn with an empty history. A probe that omitted it would silently measure
// a single-turn world and wrongly report that an already-read picture does not
// survive into the next turn.
func r90TranscriptStore(t *testing.T, f *r90Fixture) *transcript.Store {
	t.Helper()
	return transcript.NewStore(filepath.Join(f.dir, "transcripts"))
}

// R90 probe — "does the model actually use the image reader?"
//
// F134/R83/R85 all proved the TRANSPORT: bytes on disk -> Read -> image block ->
// adapter -> outbound body. None of them proved the MODEL INVITATION: whether
// anything tells the model a picture is waiting. This probe therefore sits on the
// REAL HTTP surface (POST /api/conversations/{id}/messages with attachments ->
// pgSendConversationMessage -> composeAgentMessage -> ChatAgent.Chat), captures
// what a fake upstream actually receives, and scripts the upstream's REPLY to
// stand in for a model that reads the picture, a model that ignores it, and a
// text-only model that rejects image content.
//
// Nothing here contacts a real LLM endpoint: the upstream is httptest.

// ---------- fake upstream ----------

type r90Wire struct {
	Path string
	Body []byte
}

type r90Upstream struct {
	mu    sync.Mutex
	wires []r90Wire
	// script returns the raw HTTP status + body for request n (0-based).
	script func(n int, body []byte) (int, string, string) // status, contentType, body
}

func (u *r90Upstream) add(path string, body []byte) int {
	u.mu.Lock()
	defer u.mu.Unlock()
	u.wires = append(u.wires, r90Wire{Path: path, Body: body})
	return len(u.wires) - 1
}

func (u *r90Upstream) count() int {
	u.mu.Lock()
	defer u.mu.Unlock()
	return len(u.wires)
}

func (u *r90Upstream) at(i int) r90Wire {
	u.mu.Lock()
	defer u.mu.Unlock()
	return u.wires[i]
}

// r90StartUpstream serves any path; the script decides the answer.
func r90StartUpstream(t *testing.T, script func(n int, body []byte) (int, string, string)) (*r90Upstream, *httptest.Server) {
	t.Helper()
	u := &r90Upstream{script: script}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		n := u.add(r.URL.Path, body)
		status, ct, out := u.script(n, body)
		if ct == "" {
			ct = "application/json"
		}
		w.Header().Set("content-type", ct)
		w.WriteHeader(status)
		_, _ = w.Write([]byte(out))
	}))
	t.Cleanup(srv.Close)
	return u, srv
}

// ---------- payload extraction (adapter-agnostic) ----------

var r90B64 = regexp.MustCompile(`^[A-Za-z0-9+/]+={0,2}$`)

func r90Magic(b []byte) string {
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

// r90Images walks the request body as JSON and returns sha256:len for every field
// whose value decodes from base64 into a recognised image container. This is
// deliberately carrier-agnostic: the same function covers Anthropic's
// tool_result image source, Chat Completions' data: URI and Responses' flat
// input_image, so a change in any one adapter cannot hide behind a shape matcher.
func r90Images(t *testing.T, body []byte) []string {
	t.Helper()
	var v any
	if err := json.Unmarshal(body, &v); err != nil {
		return nil
	}
	var out []string
	var walk func(any)
	walk = func(x any) {
		switch n := x.(type) {
		case map[string]any:
			for _, c := range n {
				walk(c)
			}
		case []any:
			for _, c := range n {
				walk(c)
			}
		case string:
			s := n
			if i := strings.Index(s, ";base64,"); i >= 0 {
				s = s[i+len(";base64,"):]
			}
			if len(s) < 64 || !r90B64.MatchString(s) {
				return
			}
			raw, err := base64.StdEncoding.DecodeString(s)
			if err != nil || r90Magic(raw) == "" {
				return
			}
			sum := sha256.Sum256(raw)
			out = append(out, fmt.Sprintf("%s:%d", hex.EncodeToString(sum[:])[:16], len(raw)))
		}
	}
	walk(v)
	return out
}

// r90FindStrings collects every JSON string value, so a test can assert on the
// literal prompt text the upstream actually received.
func r90FindStrings(body []byte) []string {
	var v any
	if err := json.Unmarshal(body, &v); err != nil {
		return nil
	}
	var out []string
	var walk func(any)
	walk = func(x any) {
		switch n := x.(type) {
		case map[string]any:
			for _, c := range n {
				walk(c)
			}
		case []any:
			for _, c := range n {
				walk(c)
			}
		case string:
			out = append(out, n)
		}
	}
	walk(v)
	return out
}

func r90Hash(t *testing.T, path string) string {
	t.Helper()
	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	s := sha256.Sum256(b)
	return fmt.Sprintf("%s:%d", hex.EncodeToString(s[:])[:16], len(b))
}

// ---------- fixtures ----------

func r90Assets(t *testing.T) string {
	t.Helper()
	dir := os.Getenv("R90_ASSETS")
	if dir == "" {
		t.Skip("R90_ASSETS not set; skipping local multimodal corpus test")
	}
	if _, err := os.Stat(filepath.Join(dir, "f.png")); err != nil {
		t.Skipf("R90 corpus missing (%v)", err)
	}
	return dir
}

// ---------- upstream answer scripts ----------

const r90TextOnlyRejection = `Invalid content type. image_url is only supported by certain models.`

// r90AnthropicNonStreamToolRead asks for Read on turn 0, then ends the turn.
func r90AnthropicScript(readPath string, rejectImage bool) func(int, []byte) (int, string, string) {
	return func(n int, body []byte) (int, string, string) {
		if rejectImage && n >= 1 {
			return 400, "application/json",
				`{"type":"error","error":{"type":"invalid_request_error","message":"` + r90TextOnlyRejection + `"}}`
		}
		if n == 0 && readPath != "" {
			raw, _ := json.Marshal(map[string]any{"file_path": readPath})
			return 200, "application/json", `{"id":"m1","type":"message","role":"assistant","model":"fake",` +
				`"content":[{"type":"tool_use","id":"call1","name":"Read","input":` + string(raw) + `}],` +
				`"stop_reason":"tool_use","usage":{"input_tokens":10,"output_tokens":5}}`
		}
		return 200, "application/json", `{"id":"m2","type":"message","role":"assistant","model":"fake",` +
			`"content":[{"type":"text","text":"看完了"}],"stop_reason":"end_turn",` +
			`"usage":{"input_tokens":11,"output_tokens":6}}`
	}
}

// r90OpenAIScript answers the Chat Completions wire in the shape the AGENT asked
// for: the fixture runs non-streaming (SetNonStreaming(true)), so the upstream must
// reply with one JSON completion object. Returning SSE frames here would make the
// adapter fail to parse the body and the probe would measure a parse error instead
// of an image rejection — which is exactly what the first version of this probe did.
func r90OpenAIScript(readPath string, rejectImage bool) func(int, []byte) (int, string, string) {
	return func(n int, body []byte) (int, string, string) {
		if rejectImage && n >= 1 {
			return 400, "application/json", `{"error":{"message":"` + r90TextOnlyRejection + `","type":"invalid_request_error"}}`
		}
		if n == 0 && readPath != "" {
			raw, _ := json.Marshal(map[string]any{"file_path": readPath})
			args, _ := json.Marshal(string(raw))
			return 200, "application/json", `{"id":"c1","object":"chat.completion","model":"fake",` +
				`"choices":[{"index":0,"message":{"role":"assistant","content":null,` +
				`"tool_calls":[{"id":"call1","type":"function","function":{"name":"Read","arguments":` + string(args) + `}}]},` +
				`"finish_reason":"tool_calls"}],"usage":{"prompt_tokens":10,"completion_tokens":5}}`
		}
		return 200, "application/json", `{"id":"c2","object":"chat.completion","model":"fake",` +
			`"choices":[{"index":0,"message":{"role":"assistant","content":"看完了"},"finish_reason":"stop"}],` +
			`"usage":{"prompt_tokens":11,"completion_tokens":6}}`
	}
}

// ---------- harness ----------

type r90Fixture struct {
	s    *Server
	pg   *db.DB
	dir  string
	conv *db.Conversation
}

// r90NewFixture builds the smallest real server: real PG, real Manager, real
// handler, real ChatAgent, with agent.ToolAugment/ToolResolve pinned nil so the
// tool surface is exactly actool.DefaultTools() (the pure-assistant contract) and
// no DB-bound domain tool leaks into the probe.
func r90NewFixture(t *testing.T, format llm.Format) *r90Fixture {
	t.Helper()
	if _, _, err := db.DSN(); err != nil {
		f169DBUnavailable(t, err)
	}
	dir := t.TempDir()
	m, err := NewManager(dir, "")
	if err != nil {
		f169DBUnavailable(t, err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	s := &Server{m: m, engine: NewEngine(m), ctx: ctx,
		jwtKey:    []byte("r90-probe-signing-key"),
		chatBusy:  map[string]bool{},
		chatCancel: map[string]context.CancelCauseFunc{}}
	s.initSideQuestions()

	prevAug, prevRes := agent.ToolAugment, agent.ToolResolve
	agent.ToolAugment, agent.ToolResolve = nil, nil

	c, err := m.pg.CreateConversation("mainagent", "R90 probe", nil)
	if err != nil {
		t.Fatal(err)
	}
	f := &r90Fixture{s: s, pg: m.pg, dir: dir, conv: c}
	t.Cleanup(func() {
		agent.ToolAugment, agent.ToolResolve = prevAug, prevRes
		_ = m.pg.DeleteConversation(c.ID)
		cancel()
		<-s.side.done
		m.Close()
	})
	_ = format
	return f
}

// r90UploadPNG writes a real image through the REAL upload handler, so the whole
// "bytes land on disk under sessions/conv-<id>/uploads/" contract is exercised.
func (f *r90Fixture) r90Upload(t *testing.T, src, name string) chatAttachment {
	t.Helper()
	raw, err := os.ReadFile(src)
	if err != nil {
		t.Fatal(err)
	}
	var buf bytes.Buffer
	mw := newMultipart(&buf, "file", name, raw)
	req := httptest.NewRequest(http.MethodPost,
		"/api/chat/upload?scope=session&id="+convSessionID(f.conv.ID), &buf)
	req.Header.Set("Content-Type", mw)
	w := httptest.NewRecorder()
	f.s.chatUpload(w, req)
	if w.Code != 200 {
		t.Fatalf("upload: %d %s", w.Code, w.Body.String())
	}
	var out struct {
		Attachments []chatAttachment `json:"attachments"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &out); err != nil {
		t.Fatal(err)
	}
	if len(out.Attachments) != 1 {
		t.Fatalf("expected 1 attachment, got %+v", out.Attachments)
	}
	return out.Attachments[0]
}

func newMultipart(buf *bytes.Buffer, field, name string, data []byte) string {
	const boundary = "r90probeBoundary"
	buf.WriteString("--" + boundary + "\r\n")
	buf.WriteString(`Content-Disposition: form-data; name="` + field + `"; filename="` + name + `"` + "\r\n")
	buf.WriteString("Content-Type: application/octet-stream\r\n\r\n")
	buf.Write(data)
	buf.WriteString("\r\n--" + boundary + "--\r\n")
	return "multipart/form-data; boundary=" + boundary
}

// r90Send posts one human turn with the attachment and waits for the background
// turn to finish (busyKey is cleared by runConversationTurn's defer).
func (f *r90Fixture) r90Send(t *testing.T, msg string, atts []chatAttachment) {
	t.Helper()
	body, _ := json.Marshal(map[string]any{"message": msg, "attachments": atts})
	req := httptest.NewRequest(http.MethodPost,
		fmt.Sprintf("/api/conversations/%d/messages", f.conv.ID), bytes.NewReader(body))
	req.SetPathValue("id", fmt.Sprint(f.conv.ID))
	w := httptest.NewRecorder()
	f.s.pgSendConversationMessage(w, req)
	if w.Code != 202 {
		t.Fatalf("send: %d %s", w.Code, w.Body.String())
	}
	deadline := time.Now().Add(20 * time.Second)
	for time.Now().Before(deadline) {
		f.s.chatMu.Lock()
		busy := f.s.chatBusy[convSessionID(f.conv.ID)]
		f.s.chatMu.Unlock()
		if !busy {
			// The defer clears the busy key before the final activity write settles
			// in some paths; give the appender a moment.
			time.Sleep(80 * time.Millisecond)
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatal("turn never finished")
}

// r90Activities returns the conversation's steps with Detail filled in.
//
// ConvActivityList deliberately omits the detail column (it is lazy-loaded via
// ConvActivityDetail), so a probe that read only that list would see empty Detail
// on every step and wrongly conclude that nothing was explained to the user. The
// hydration below is what the transcript UI does when it opens a step.
func (f *r90Fixture) r90Activities(t *testing.T) []db.Activity {
	t.Helper()
	ws, _, err := f.pg.ConvActivityList(f.conv.ID, 0, 500)
	if err != nil {
		t.Fatal(err)
	}
	for i := range ws {
		if d, err := f.pg.ConvActivityDetail(f.conv.ID, ws[i].ID); err == nil {
			ws[i].Detail = d
		}
	}
	return ws
}

// ---------------------------------------------------------------------------
// 1. HARD EVIDENCE: the manifest AND the system prompt reach the real upstream
// ---------------------------------------------------------------------------

func TestR90ManifestAndSystemPromptReachTheUpstream(t *testing.T) {
	assets := r90Assets(t)
	f := r90NewFixture(t, llm.FormatAnthropic)

	// The upstream answers Read (turn 0) then ends. Capture everything.
	up, srv := r90StartUpstream(t, r90AnthropicScript("uploads/pic.png", false))
	prov, err := (agent.Config{Format: llm.FormatAnthropic, BaseURL: srv.URL, APIKey: "fake-key",
		Model: "fake-model", Stream: false}).NewProvider()
	if err != nil {
		t.Fatal(err)
	}
	f.s.chatAgent = agent.NewChatAgent(prov, "fake-model", f.dir, nil, 200000)
	f.s.chatAgent.SetNonStreaming(func() bool { return true })

	att := f.r90Upload(t, filepath.Join(assets, "f.png"), "pic.png")
	want := r90Hash(t, filepath.Join(f.dir, "sessions", convSessionID(f.conv.ID), "uploads", "pic.png"))

	f.r90Send(t, "帮我看看这张图", []chatAttachment{att})
	if up.count() < 2 {
		t.Fatalf("upstream saw %d requests, want >= 2 (Read turn + final turn)", up.count())
	}

	// --- (a) the SYSTEM prompt, as the upstream really received it ---
	first := r90FindStrings(up.at(0).Body)
	var sysText string
	var msgs []any
	var root map[string]any
	if err := json.Unmarshal(up.at(0).Body, &root); err == nil {
		if s, ok := root["system"].([]any); ok {
			var b strings.Builder
			for _, blk := range s {
				if mm, ok := blk.(map[string]any); ok {
					if tx, ok := mm["text"].(string); ok {
						b.WriteString(tx)
					}
				}
			}
			sysText = b.String()
		}
		if mm, ok := root["messages"].([]any); ok {
			msgs = mm
		}
	}
	_ = msgs
	_ = first

	var msgTexts []string
	for _, s := range r90FindStrings(up.at(0).Body) {
		msgTexts = append(msgTexts, s)
	}
	joined := strings.Join(msgTexts, "\n")

	t.Logf("=== R90 SYSTEM PROMPT as received by the fake upstream (%d bytes) ===", len(sysText))
	t.Logf("%s", sysText)
	t.Logf("=== R90 USER TURN (message strings) as received ===")

	// The user turn must carry the manifest with the must-Read label.
	manifestIdx := strings.Index(joined, "【用户上传的附件】")
	if manifestIdx < 0 {
		t.Fatalf("upload manifest never reached the upstream body")
	}
	manifest := joined[manifestIdx:]
	if cut := strings.Index(manifest, "\n（除图片附件外"); cut >= 0 {
		manifest = manifest[:cut+len("\n（除图片附件外，其它附件需要时用 Read/Bash 查看。）")]
	}
	t.Logf("%s", manifest)
	// F370 (R361 P0-1) inverted this pair. The manifest used to say "必须调用 Read" and
	// "不含像素", because the picture could only arrive through a Read the model chose
	// to make. It now says the picture travels with the message, and the pixels are
	// asserted below to be on the FIRST request — that is the whole point of the fix.
	if !strings.Contains(manifest, "图片附件") {
		t.Errorf("manifest lost the picture label: %q", manifest)
	}
	if !strings.Contains(manifest, "已随本条消息") {
		t.Errorf("manifest does not say the picture is delivered with the message: %q", manifest)
	}
	// The manifest TEXT itself must stay path-only: pixels travel as image blocks,
	// never smuggled through the user's string (that would be a data-URI in a prompt).
	if got := r90Images(t, []byte(manifest)); len(got) != 0 {
		t.Errorf("manifest text carries %d image payload(s) — pixels belong in image blocks", len(got))
	}

	// The manifest must name the ABSOLUTE path under the session CWD.
	sessDir := filepath.Join(f.dir, "sessions", convSessionID(f.conv.ID))
	if !strings.Contains(manifest, filepath.Join(sessDir, "uploads", "pic.png")) {
		t.Errorf("manifest does not carry the session-absolute path; got %q", manifest)
	}

	// --- (b) the picture arrives ONLY through Read, byte-exact ---
	last := r90Images(t, up.at(up.count()-1).Body)
	if len(last) != 1 || last[0] != want {
		t.Fatalf("final request payloads=%v, want exactly [%s]", last, want)
	}
	t.Logf("R90 WIRE: final request carries 1 image payload, decoded sha256:len = %s (== source PNG on disk)", want)

	// F370 (R361 P0-1): the FIRST request must already carry the picture. Waiting for
	// the model to call Read is exactly the dependency the fix removes, so this now
	// asserts the opposite of what it did before — and that opposite is the fix.
	if got := r90Images(t, up.at(0).Body); len(got) != 1 {
		t.Errorf("first request carried %d image payload(s), want 1 (pixels must ride the message)", len(got))
	}
}

// ---------------------------------------------------------------------------
// 2. FORMER FAILURE MODE: the model ignores the manifest and never calls Read
//
// F370 made this scenario PASS BY CONSTRUCTION: the pixels ride the message, so a
// run with no Read still delivers the picture. The test is kept (renamed) because it
// is the direct regression guard for R361's P0-1 — it fails the moment the direct
// attach path stops running.
// ---------------------------------------------------------------------------

func TestR90ModelSkipsReadPixelsStillReachTheModel(t *testing.T) {
	assets := r90Assets(t)
	f := r90NewFixture(t, llm.FormatAnthropic)

	// readPath "" => the upstream never asks for Read; it just answers.
	up, srv := r90StartUpstream(t, r90AnthropicScript("", false))
	prov, err := (agent.Config{Format: llm.FormatAnthropic, BaseURL: srv.URL, APIKey: "fake-key",
		Model: "fake-model", Stream: false}).NewProvider()
	if err != nil {
		t.Fatal(err)
	}
	f.s.chatAgent = agent.NewChatAgent(prov, "fake-model", f.dir, nil, 200000)
	f.s.chatAgent.SetNonStreaming(func() bool { return true })

	att := f.r90Upload(t, filepath.Join(assets, "f.png"), "pic.png")
	f.r90Send(t, "帮我看看这张图", []chatAttachment{att})

	if up.count() != 1 {
		t.Fatalf("upstream saw %d requests; the skip-Read scenario is exactly 1", up.count())
	}
	// THE FIX (F370 / R361 P0-1): a run where the model never called Read still
	// delivered the pixels. Before the fix this assertion was the exact opposite —
	// ZERO payloads — which is the defect: the picture depended on the model choosing
	// to Read it, and a model that judged it unnecessary never did.
	got := r90Images(t, up.at(0).Body)
	if len(got) != 1 {
		t.Fatalf("a run that never called Read carried %d image payload(s), want 1 — " +
			"the picture must not depend on the model choosing to Read it", len(got))
	}

	// The manifest is still present: it is the path list, and the Read fallback for a
	// model the vision gate has proven blind.
	joined := strings.Join(r90FindStrings(up.at(0).Body), "\n")
	if !strings.Contains(joined, "【用户上传的附件】") || !strings.Contains(joined, "图片附件") {
		t.Fatalf("skip-Read run did not even receive the manifest")
	}

	// User-visible result: what did the conversation actually record?
	acts := f.r90Activities(t)
	var kinds []string
	reads := 0
	for _, a := range acts {
		kinds = append(kinds, a.Kind+"/"+a.Tool)
		if a.Tool == "Read" {
			reads++
		}
	}
	t.Logf("R90 SKIP-READ: upstream requests=%d, image payloads=%d, Read calls=%d", up.count(), len(got), reads)
	t.Logf("R90 SKIP-READ: recorded steps = %v", kinds)

	if reads != 0 {
		t.Errorf("expected zero Read calls, got %d", reads)
	}
	// FALLBACK CHECK: is there any step that tells the user the picture was never
	// looked at? Every recorded step is searched, not just the final one.
	var fallback []string
	for _, a := range acts {
		txt := a.Summary + "\n" + a.Detail
		for _, mark := range []string{"未读", "没读", "没有读", "图片附件", "未查看", "没有查看", "图片未被", "不含像素"} {
			if strings.Contains(txt, mark) {
				fallback = append(fallback, a.Kind+"/"+a.Tool+" contains "+mark)
			}
		}
	}
	if len(fallback) == 0 {
		t.Logf("R90 SKIP-READ: NO fallback notice anywhere in the conversation's steps — " +
			"the user sees a normal answer and cannot tell the picture was never opened")
	} else {
		t.Logf("R90 SKIP-READ: fallback notices found: %v", fallback)
	}
}

// ---------------------------------------------------------------------------
// 3. TEXT-ONLY MODEL: what does the user/operator actually see?
// ---------------------------------------------------------------------------

func TestR90TextOnlyModelRejectsImageUserVisibleResult(t *testing.T) {
	assets := r90Assets(t)
	f := r90NewFixture(t, llm.FormatAnthropic)

	// Turn 0: Read the picture. From turn 1 on: the upstream rejects image content
	// exactly the way a text-only OpenAI-compatible model does.
	up, srv := r90StartUpstream(t, r90AnthropicScript("uploads/pic.png", true))
	prov, err := (agent.Config{Format: llm.FormatAnthropic, BaseURL: srv.URL, APIKey: "fake-key",
		Model: "text-only-fake", Stream: false}).NewProvider()
	if err != nil {
		t.Fatal(err)
	}
	f.s.chatAgent = agent.NewChatAgent(prov, "text-only-fake", f.dir, nil, 200000)
	f.s.chatAgent.SetNonStreaming(func() bool { return true })
	// No retry churn: one attempt per call is all this probe needs.
	f.s.chatAgent.SetNonStreaming(func() bool { return true })

	att := f.r90Upload(t, filepath.Join(assets, "f.png"), "pic.png")
	f.r90Send(t, "帮我看看这张图", []chatAttachment{att})

	if up.count() < 2 {
		t.Fatalf("expected the image-bearing retry to reach the upstream, requests=%d", up.count())
	}
	rejected := r90Images(t, up.at(1).Body)
	if len(rejected) != 1 {
		t.Fatalf("the request the model rejected carried %d payloads, want 1 (that is the point)", len(rejected))
	}

	acts := f.r90Activities(t)
	var resultSteps []db.Activity
	for _, a := range acts {
		if a.Kind == "result" {
			resultSteps = append(resultSteps, a)
		}
	}
	if len(resultSteps) == 0 {
		t.Fatalf("no result step recorded; steps=%v", acts)
	}
	for _, a := range resultSteps {
		t.Logf("R90 TEXT-ONLY result step: isError=%v summary=%q", a.IsError, a.Summary)
		t.Logf("R90 TEXT-ONLY result detail:\n%s", a.Detail)
	}
	visible := strings.Join([]string{resultSteps[len(resultSteps)-1].Summary, resultSteps[len(resultSteps)-1].Detail}, "\n")

	// What the user/operator sees. The probe reports, it does not prescribe: it
	// records whether the vision cause is named at all.
	namesVision := strings.Contains(visible, "视觉") || strings.Contains(visible, "image_error") ||
		strings.Contains(visible, "不支持本轮多模态")
	blamesTransport := strings.Contains(visible, "网络") || strings.Contains(visible, "鉴权") || strings.Contains(visible, "限流")
	t.Logf("R90 TEXT-ONLY: names the vision cause=%v; also offers a transport explanation=%v", namesVision, blamesTransport)
	if !namesVision {
		t.Logf("R90 TEXT-ONLY FINDING: the operator is NOT told the model lacks vision")
	}
	if !strings.Contains(visible, r90TextOnlyRejection) && !strings.Contains(visible, "Invalid content type") {
		t.Logf("R90 TEXT-ONLY FINDING: the raw provider 400 text is not surfaced verbatim in the result step")
	}
}

// TestR90OpenAIAndResponsesCarriersAndVisionHint closes the two adapter gaps: R88
// claimed all three adapters terminalise an image rejection as model_error with a
// misleading transport hint. The Anthropic path is measured above; this covers the
// default profile format (Chat Completions) and Responses, so the report's claim is
// per-adapter evidence rather than one adapter generalised.
func TestR90OpenAIAndResponsesCarriersAndVisionHint(t *testing.T) {
	assets := r90Assets(t)

	for _, tc := range []struct {
		name   string
		path   string // path the adapter must POST to
		format llm.Format
		script func(int, []byte) (int, string, string)
	}{
		{"openai-chat", "/chat/completions", llm.FormatOpenAI, r90OpenAIScript("uploads/pic.png", true)},
		{"openai-responses", "/responses", llm.FormatOpenAIResponses, r90ResponsesScript("uploads/pic.png", true)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := r90NewFixture(t, tc.format)
			up, srv := r90StartUpstream(t, tc.script)
			prov, err := (agent.Config{Format: tc.format, BaseURL: srv.URL, APIKey: "fake-key",
				Model: "text-only-fake", Stream: false}).NewProvider()
			if err != nil {
				t.Fatal(err)
			}
			f.s.chatAgent = agent.NewChatAgent(prov, "text-only-fake", f.dir, r90TranscriptStore(t, f), 200000)
			f.s.chatAgent.SetNonStreaming(func() bool { return true })

			att := f.r90Upload(t, filepath.Join(assets, "f.png"), "pic.png")
			want := r90Hash(t, filepath.Join(f.dir, "sessions", convSessionID(f.conv.ID), "uploads", "pic.png"))
			f.r90Send(t, "看图", []chatAttachment{att})

			if got := up.at(0).Path; got != tc.path {
				t.Errorf("adapter posted to %q, want %q", got, tc.path)
			}
			// The image must actually be in the request the model rejected — that is
			// what makes this a vision failure rather than a transport one.
			last := up.at(up.count() - 1)
			imgs := r90Images(t, last.Body)
			t.Logf("R90 %s: %d requests; the rejected request carried %d image payload(s)", tc.name, up.count(), len(imgs))
			if len(imgs) == 0 {
				t.Fatalf("no image payload reached the upstream — the rejection was not about an image")
			}
			if imgs[0] != want {
				t.Errorf("payload %s != source %s", imgs[0], want)
			}

			acts := f.r90Activities(t)
			var visible string
			for _, a := range acts {
				if a.Kind == "result" {
					visible = a.Summary + "\n" + a.Detail
				}
			}
			namesVision := strings.Contains(visible, "可能是模型不支持视觉")
			t.Logf("R90 %s: terminal step names the vision cause=%v", tc.name, namesVision)
			if !namesVision {
				t.Errorf("text-only rejection on %s is still explained as a transport fault:\n%s", tc.name, visible)
			}
		})
	}
}

// r90ResponsesScript is the Responses API shape (POST /v1/responses, non-streaming).
func r90ResponsesScript(readPath string, rejectImage bool) func(int, []byte) (int, string, string) {
	return func(n int, body []byte) (int, string, string) {
		if rejectImage && n >= 1 {
			return 400, "application/json", `{"error":{"message":"` + r90TextOnlyRejection + `"}}`
		}
		if n == 0 && readPath != "" {
			return 200, "application/json", `{"id":"r1","status":"completed","output":[` +
				`{"type":"function_call","call_id":"call1","name":"Read","arguments":"{\"file_path\":\"` + readPath + `\"}"}],` +
				`"usage":{"input_tokens":10,"output_tokens":5}}`
		}
		return 200, "application/json", `{"id":"r2","status":"completed","output":[` +
			`{"type":"message","role":"assistant","content":[{"type":"output_text","text":"看完了"}]}],` +
			`"usage":{"input_tokens":11,"output_tokens":6}}`
	}
}
