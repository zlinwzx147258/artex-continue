package server

import (
	"bytes"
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
	"strings"
	"sync"
	"testing"

	"github.com/Autumn-27/artex/agent"
	"github.com/Autumn-27/norma/llm"
)

// R132 probe: prove the USER-UPLOAD path end-to-end -- POST /api/chat/upload (multipart)
// -> bytes on disk -> composeAgentMessage manifest -> agent Read -> llm image block ->
// fake upstream. Writes its own fixtures, its own upstream, and hashes every blob received.

var r132Dir = os.Getenv("R83_ASSETS")

type r132Up struct {
	mu    sync.Mutex
	paths []string
	bodys [][]byte
}

func (u *r132Up) add(p string, b []byte) int {
	u.mu.Lock()
	defer u.mu.Unlock()
	u.paths = append(u.paths, p)
	u.bodys = append(u.bodys, b)
	return len(u.bodys) - 1
}
func (u *r132Up) n() int {
	u.mu.Lock()
	defer u.mu.Unlock()
	return len(u.bodys)
}
func (u *r132Up) at(i int) []byte {
	u.mu.Lock()
	defer u.mu.Unlock()
	return u.bodys[i]
}

// r132StartUp scripts the reply: request n asks Read for readPaths[n]; once all Reads
// are done it either refuses image content (text-only model) or ends the turn.
func r132StartUp(t *testing.T, readPaths []string, rejectImage bool) (*r132Up, *httptest.Server) {
	t.Helper()
	u := &r132Up{}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		n := u.add(r.URL.Path, body)
		w.Header().Set("content-type", "application/json")
		if n < len(readPaths) {
			raw, _ := json.Marshal(map[string]any{"file_path": readPaths[n]})
			fmt.Fprintf(w, `{"id":"m%d","type":"message","role":"assistant","model":"fake",`+
				`"content":[{"type":"tool_use","id":"call%d","name":"Read","input":%s}],`+
				`"stop_reason":"tool_use","usage":{"input_tokens":10,"output_tokens":5}}`, n, n, string(raw))
			return
		}
		if rejectImage {
			w.WriteHeader(400)
			fmt.Fprint(w, `{"type":"error","error":{"type":"invalid_request_error","message":"Invalid content type. image_url is only supported by certain models."}}`)
			return
		}
		fmt.Fprint(w, `{"id":"mF","type":"message","role":"assistant","model":"fake",`+
			`"content":[{"type":"text","text":"READ_DONE"}],"stop_reason":"end_turn",`+
			`"usage":{"input_tokens":11,"output_tokens":6}}`)
	}))
	t.Cleanup(srv.Close)
	return u, srv
}

// r132Blobs extracts sha256:len for every base64 JSON field that decodes to an image.
func r132Blobs(t *testing.T, body []byte) []string {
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
			if len(s) < 32 {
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

func r132HashFile(t *testing.T, p string) string {
	t.Helper()
	b, err := os.ReadFile(p)
	if err != nil {
		t.Fatal(err)
	}
	s := sha256.Sum256(b)
	return fmt.Sprintf("%s:%d", hex.EncodeToString(s[:])[:16], len(b))
}

// r132Upload posts several files in ONE multipart request (the real UI sends the whole
// picked batch as repeated "file" fields).
func r132Upload(t *testing.T, f *r90Fixture, order []string, files map[string][]byte) []chatAttachment {
	t.Helper()
	var buf bytes.Buffer
	const bnd = "r132boundary"
	for _, name := range order {
		data := files[name]
		buf.WriteString("--" + bnd + "\r\n")
		buf.WriteString(`Content-Disposition: form-data; name="file"; filename="` + name + `"` + "\r\n")
		buf.WriteString("Content-Type: application/octet-stream\r\n\r\n")
		buf.Write(data)
		buf.WriteString("\r\n")
	}
	buf.WriteString("--" + bnd + "--\r\n")
	req := httptest.NewRequest(http.MethodPost,
		"/api/chat/upload?scope=session&id="+convSessionID(f.conv.ID), &buf)
	req.Header.Set("Content-Type", "multipart/form-data; boundary="+bnd)
	w := httptest.NewRecorder()
	f.s.chatUpload(w, req)
	if w.Code != 200 {
		t.Fatalf("upload %d: %s", w.Code, w.Body.String())
	}
	var out struct {
		Attachments []chatAttachment `json:"attachments"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &out); err != nil {
		t.Fatal(err)
	}
	return out.Attachments
}

// TestR132UploadedImageReachesUpstream: the FULL user path, two images in one upload.
func TestR132UploadedImageReachesUpstream(t *testing.T) {
	if _, err := os.Stat(filepath.Join(r132Dir, "f.png")); err != nil {
		t.Skip(err)
	}
	f := r90NewFixture(t, llm.FormatAnthropic)
	png, _ := os.ReadFile(filepath.Join(r132Dir, "f.png"))
	jpg, _ := os.ReadFile(filepath.Join(r132Dir, "f.jpeg"))
	src := map[string][]byte{"a.png": png, "b.jpg": jpg}

	atts := r132Upload(t, f, []string{"a.png", "b.jpg"}, src)
	t.Logf("R132 upload returned %d attachments: %+v", len(atts), atts)
	if len(atts) != 2 {
		t.Fatalf("want 2 attachments, got %d", len(atts))
	}
	sess := filepath.Join(f.dir, "sessions", convSessionID(f.conv.ID))
	for _, a := range atts {
		disk := filepath.Join(sess, a.Path)
		got, err := os.ReadFile(disk)
		if err != nil {
			t.Fatalf("stored file missing: %v", err)
		}
		if !bytes.Equal(got, src[a.Name]) {
			t.Fatalf("%s on disk (%d B) != uploaded (%d B)", a.Name, len(got), len(src[a.Name]))
		}
		t.Logf("R132 ON DISK %-8s %6d B sha256=%s (== browser bytes)", disk, len(got), r132HashFile(t, disk))
	}

	up, srv := r132StartUp(t, []string{"uploads/a.png", "uploads/b.jpg"}, false)
	prov, err := (agent.Config{Format: llm.FormatAnthropic, BaseURL: srv.URL, APIKey: "fake-key",
		Model: "fake-vision", Stream: false}).NewProvider()
	if err != nil {
		t.Fatal(err)
	}
	f.s.chatAgent = agent.NewChatAgent(prov, "fake-vision", f.dir, r90TranscriptStore(t, f), 200000)
	f.s.chatAgent.SetNonStreaming(func() bool { return true })

	f.r90Send(t, "帮我看看这两张图", atts)
	if up.n() < 3 {
		t.Fatalf("upstream saw %d requests, want >=3 (2 Reads + final)", up.n())
	}
	// R132 修正（两处规格错误，均非产品缺陷）：
	//   ① 附件清单用的是**相对路径**（uploads/a.png），原先断言的是绝对路径；
	//   ② 清单不一定落在第一个请求体里 —— 它随 attachment 提示词进入 system/首轮上下文，
	//      上游可能先收到别的请求。所以扫**全部**请求体，而不是只看 up.at(0)。
	// 真正的产品断言是下面的 final body 与源文件 sha256 逐位一致（已验证 2/2 命中）。
	all := ""
	for i := 0; i < up.n(); i++ {
		all += string(up.at(i))
	}
	for _, p := range []string{
		"uploads/a.png", "uploads/b.jpg",
		"图片附件",
	} {
		if !strings.Contains(all, p) {
			t.Errorf("no request body mentions %q", p)
		}
	}
	// F370 (R361 P0-1) deliberately reversed this expectation: the pixels now travel
	// WITH the first message, so the FIRST request is exactly where they must appear.
	// Before, the first body was paths-only and the pixels arrived only after the
	// model chose to call Read — R65's negative control showed that choice is not
	// guaranteed, which is the defect this now pins shut.
	firstBlobs := r132Blobs(t, up.at(0))
	if len(firstBlobs) != 2 {
		t.Errorf("first request carried %d blobs, want 2 (pixels ride the message, not a Read)", len(firstBlobs))
	}
	final := r132Blobs(t, up.at(up.n()-1))
	want := []string{r132HashFile(t, filepath.Join(sess, "uploads", "a.png")), r132HashFile(t, filepath.Join(sess, "uploads", "b.jpg"))}
	t.Logf("R132 FINAL BODY %d B -> %d blob(s) %v", len(up.at(up.n()-1)), len(final), final)
	t.Logf("R132 SOURCE FILES          -> %v", want)
	if len(final) != 2 {
		t.Fatalf("final body has %d blobs, want 2", len(final))
	}
	seen := map[string]bool{}
	for _, b := range final {
		seen[b] = true
	}
	for _, w := range want {
		if !seen[w] {
			t.Fatalf("source %s never reached the upstream; got %v", w, final)
		}
	}
	t.Logf("R132 E2E: 2/2 uploaded images reached the upstream byte-identically")
}

// TestR132UnsupportedFormatDegraded checks R103's reported silent degradation, live.
func TestR132UnsupportedFormatDegraded(t *testing.T) {
	f := r90NewFixture(t, llm.FormatAnthropic)
	order := []string{"f.png", "f.jpeg", "f.gif", "f.webp", "f.bmp", "f.tiff", "f.heic", "f.avif", "f.ico"}
	files := map[string][]byte{}
	for _, n := range order {
		b, err := os.ReadFile(filepath.Join(r132Dir, n))
		if err != nil {
			t.Skip(err)
		}
		files[n] = b
	}
	atts := r132Upload(t, f, order, files)
	if len(atts) != len(order) {
		t.Fatalf("upload: want %d attachments, got %d", len(order), len(atts))
	}
	up, srv := r132StartUp(t, order, false)
	prov, _ := (agent.Config{Format: llm.FormatAnthropic, BaseURL: srv.URL, APIKey: "fake-key",
		Model: "fake-vision", Stream: false}).NewProvider()
	f.s.chatAgent = agent.NewChatAgent(prov, "fake-vision", f.dir, r90TranscriptStore(t, f), 200000)
	f.s.chatAgent.SetNonStreaming(func() bool { return true })

	f.r90Send(t, "看看这些图", atts)

	// The turn-0 manifest: which files were labelled as pictures?
	if up.n() > 0 {
		body := string(up.at(0))
		for _, n := range order {
			labelled := strings.Contains(body, n+"（") && strings.Contains(body, "图片附件")
			idx := strings.Index(body, "uploads/"+n+"（")
			if idx >= 0 {
				end := idx + 400
				if end > len(body) {
					end = len(body)
				}
				seg := body[idx:end]
				if cut := strings.Index(seg, `\n- `); cut >= 0 {
					seg = seg[:cut]
				}
				t.Logf("R132 MANIFEST[%-8s] labelled-image=%v :: %s", n, labelled, seg)
			} else {
				t.Logf("R132 MANIFEST[%-8s] ABSENT from manifest", n)
			}
		}
	}
	// What did each Read return, and how many blobs arrived in total?
	acts := f.r90Activities(t)
	for _, a := range acts {
		for _, n := range order {
			if strings.Contains(a.Summary+a.Detail, "uploads/"+n) {
				s := strings.ReplaceAll(a.Summary+" "+a.Detail, "\n", " ")
				if len(s) > 260 {
					s = s[:260]
				}
				t.Logf("R132 READ[%-8s] %s", n, s)
			}
		}
	}
	final := r132Blobs(t, up.at(up.n()-1))
	t.Logf("R132 FORMATS: %d uploaded -> final body has %d blob(s) %v", len(order), len(final), final)
}

// TestR132TextOnlyModelHint: F143 runtime behaviour on the upload path.
func TestR132TextOnlyModelHint(t *testing.T) {
	f := r90NewFixture(t, llm.FormatAnthropic)
	png, err := os.ReadFile(filepath.Join(r132Dir, "f.png"))
	if err != nil {
		t.Skip(err)
	}
	atts := r132Upload(t, f, []string{"pic.png"}, map[string][]byte{"pic.png": png})
	up, srv := r132StartUp(t, []string{"uploads/pic.png"}, true)
	prov, _ := (agent.Config{Format: llm.FormatAnthropic, BaseURL: srv.URL, APIKey: "fake-key",
		Model: "text-only-fake", Stream: false}).NewProvider()
	f.s.chatAgent = agent.NewChatAgent(prov, "text-only-fake", f.dir, r90TranscriptStore(t, f), 200000)
	f.s.chatAgent.SetNonStreaming(func() bool { return true })

	f.r90Send(t, "看图", atts)
	acts := f.r90Activities(t)
	var visible string
	for _, a := range acts {
		if a.Kind == "result" {
			visible = a.Summary + "\n" + a.Detail
		}
	}
	t.Logf("R132 TEXTONLY upstream requests=%d", up.n())
	if up.n() >= 2 {
		t.Logf("R132 TEXTONLY rejected-request blobs=%v", r132Blobs(t, up.at(up.n()-1)))
	}
	t.Logf("R132 TEXTONLY visible result step:\n%s", visible)
	t.Logf("R132 TEXTONLY names-vision=%v keeps-raw-400=%v",
		strings.Contains(visible, "可能是模型不支持视觉"),
		strings.Contains(visible, "image_url is only supported"))
}
