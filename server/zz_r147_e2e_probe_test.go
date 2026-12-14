package server

import (
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/Autumn-27/artex/agent"
	"github.com/Autumn-27/norma/llm"
)

// R147 probe — RE-verify the image read path end to end AFTER batch 12 added
// three gates (F181 pixel geometry / F182 unsupported format / F183 total budget),
// and confirm none of them broke the path R132 measured as working.
//
// R132's evidence was 2/2 uploaded images reaching the fake upstream
// byte-identically. This probe re-measures that, then walks the eight scenarios
// the gates are supposed to govern, and finally asks the two questions the gates
// raise rather than answer: is a TEXT block substituted for an omitted image a
// legal message structure, and do all adapters apply the same gate.
//
// Nothing here contacts a real model: every upstream is httptest. No product code
// is modified; fixtures are resolved by r147Assets (in-repo testdata/r147_assets,
// regenerated on demand from testdata/gen/r147_gen.py).

// r147AssetSentinel is the file whose presence means "this corpus is complete".
// Every generated corpus writes it, so a half-populated directory is never
// mistaken for a usable one.
const r147AssetSentinel = "4k_3840x2160.jpg"

// r147Assets locates the R147/R152 image corpus, in this order:
//
//  1. $ARTEX_R147_ASSETS / $R147_ASSETS   explicit override
//  2. <repo>/testdata/r147_assets         the durable, in-repo default
//  3. %TEMP%/r147_assets                  backwards compatibility (pre-R330)
//  4. none present                        generate it from the in-repo script
//
// The old implementation only ever looked at %TEMP%, and its generator scripts
// lived in /tmp beside the fixtures, so any reboot or temp sweep silently
// degraded twelve assertions to SKIP on every full regression run. The generator
// now ships in testdata/gen/, so the corpus is always reconstructible.
func r147Assets(t *testing.T) string {
	t.Helper()
	root := r147RepoRoot(t)

	var candidates []string
	for _, env := range []string{"ARTEX_R147_ASSETS", "R147_ASSETS"} {
		if dir := strings.TrimSpace(os.Getenv(env)); dir != "" {
			if r147CorpusComplete(dir) {
				return dir
			}
			t.Logf("R147: %s=%s does not hold a complete corpus, continuing lookup", env, dir)
		}
	}
	candidates = append(candidates,
		filepath.Join(root, "testdata", "r147_assets"),
		filepath.Join(os.TempDir(), "r147_assets"),
	)
	for _, dir := range candidates {
		if r147CorpusComplete(dir) {
			return dir
		}
	}

	// Nothing usable on disk. Regenerate into the in-repo location (never /tmp,
	// which is what evaporates) and carry on if that works.
	gen := filepath.Join(root, "testdata", "gen", "r147_gen.py")
	if _, err := os.Stat(gen); err != nil {
		// The generator is tracked in git, so its absence means the checkout is
		// incomplete rather than that the corpus needs rebuilding. Say that,
		// instead of telling the reader to run a script that is not there.
		t.Skipf("R147 fixtures missing AND the in-repo generator is absent (%v).\n"+
			"  the generator is tracked in git; restore it with:\n"+
			"      git checkout -- testdata/gen/r147_gen.py\n"+
			"  then generate the corpus with: python testdata/gen/r147_gen.py\n"+
			"  expected files in %s, starting with %s",
			err, filepath.Join(root, "testdata", "r147_assets"), r147AssetSentinel)
	}
	dir := filepath.Join(root, "testdata", "r147_assets")
	if genErr := r147GenerateCorpus(t, gen, dir); genErr != nil {
		t.Skipf("R147 fixtures missing and auto-generation failed (%v).\n"+
			"  run it by hand and read the error: python testdata/gen/r147_gen.py\n"+
			"  it needs numpy + Pillow: python -m pip install numpy pillow", genErr)
	}
	if !r147CorpusComplete(dir) {
		t.Skipf("R147 generator exited cleanly but %s is still absent from %s — "+
			"check that testdata/gen/r147_gen.py wrote to the directory it was told to",
			r147AssetSentinel, dir)
	}
	t.Logf("R147: corpus was missing; regenerated into %s", dir)
	return dir
}

// r147CorpusComplete reports whether dir holds the sentinel fixture. The probes
// need the whole corpus, so a directory that only has one file is not enough —
// but the sentinel is the one every scenario depends on, and checking it costs a
// single stat instead of 40.
func r147CorpusComplete(dir string) bool {
	fi, err := os.Stat(filepath.Join(dir, r147AssetSentinel))
	return err == nil && fi.Size() > 0
}

// r147RepoRoot walks up from the test's working directory (the package dir) to
// the module root, identified by go.mod. It returns "." if none is found, which
// keeps the lookup relative rather than inventing an absolute path.
func r147RepoRoot(t *testing.T) string {
	t.Helper()
	dir, err := os.Getwd()
	if err != nil {
		return "."
	}
	for {
		if fi, statErr := os.Stat(filepath.Join(dir, "go.mod")); statErr == nil && !fi.IsDir() {
			return dir
		}
		parent := filepath.Dir(dir)
		if parent == dir {
			return "."
		}
		dir = parent
	}
}

// r147PythonExecutable finds an interpreter that can actually run the generator.
// `python3` is a Microsoft Store alias stub on this host (it prints "Python was
// not found" and exits 9009), so it is probed rather than assumed.
func r147PythonExecutable(t *testing.T) (string, error) {
	t.Helper()
	if env := strings.TrimSpace(os.Getenv("ARTEX_PYTHON")); env != "" {
		if err := r147ProbePython(t, env); err != nil {
			return "", fmt.Errorf("ARTEX_PYTHON=%s: %w", env, err)
		}
		return env, nil
	}
	var tried []string
	for _, name := range []string{"python", "python3", "py"} {
		path, err := exec.LookPath(name)
		if err != nil {
			continue
		}
		if err := r147ProbePython(t, path); err != nil {
			tried = append(tried, fmt.Sprintf("%s (%v)", name, err))
			continue
		}
		return path, nil
	}
	if len(tried) == 0 {
		return "", fmt.Errorf("no python interpreter on PATH (tried python, python3, py)")
	}
	return "", fmt.Errorf("no usable python interpreter: %s", strings.Join(tried, "; "))
}

func r147ProbePython(t *testing.T, exe string) error {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()
	// Import the two libraries the generator needs, so a bare interpreter is
	// rejected here rather than halfway through encoding 24 MiB of fixtures.
	out, err := exec.CommandContext(ctx, exe, "-c", "import numpy, PIL").CombinedOutput()
	if err != nil {
		return fmt.Errorf("cannot import numpy/PIL: %v: %s", err, r147FirstLine(out))
	}
	return nil
}

func r147FirstLine(b []byte) string {
	s := strings.TrimSpace(string(b))
	if i := strings.IndexByte(s, '\n'); i >= 0 {
		s = s[:i]
	}
	if len(s) > 200 {
		s = s[:200]
	}
	return s
}

// r147GenerateCorpus runs the in-repo generator. It encodes 44 files / ~42 MiB,
// which takes roughly half a minute, so the budget is generous and the command
// is cancellable if the caller's context is.
func r147GenerateCorpus(t *testing.T, script, outDir string) error {
	t.Helper()
	py, err := r147PythonExecutable(t)
	if err != nil {
		return err
	}
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Minute)
	defer cancel()
	cmd := exec.CommandContext(ctx, py, script, "--out", outDir)
	cmd.Dir = filepath.Dir(filepath.Dir(outDir)) // repo root; script resolves from __file__ anyway
	out, err := cmd.CombinedOutput()
	if err != nil {
		return fmt.Errorf("%s %s: %v: %s", py, script, err, r147FirstLine(out))
	}
	t.Logf("R147: generated corpus with %s:\n%s", py, r147FirstLine(out))
	return nil
}

// ---------- upstream that records every request ----------

type r147Up struct {
	mu    sync.Mutex
	paths []string
	bodys [][]byte
}

func (u *r147Up) add(p string, b []byte) int {
	u.mu.Lock()
	defer u.mu.Unlock()
	u.paths = append(u.paths, p)
	u.bodys = append(u.bodys, b)
	return len(u.bodys) - 1
}
func (u *r147Up) n() int {
	u.mu.Lock()
	defer u.mu.Unlock()
	return len(u.bodys)
}
func (u *r147Up) at(i int) []byte {
	u.mu.Lock()
	defer u.mu.Unlock()
	return u.bodys[i]
}
func (u *r147Up) pathAt(i int) string {
	u.mu.Lock()
	defer u.mu.Unlock()
	return u.paths[i]
}

func (u *r147Up) all() string {
	u.mu.Lock()
	defer u.mu.Unlock()
	var s strings.Builder
	for _, b := range u.bodys {
		s.Write(b)
	}
	return s.String()
}

// r147StartUp returns readPaths[n] for request n, then ends the turn. It answers
// each of the three wires in its own dialect so one probe can drive all adapters.
func r147StartUp(t *testing.T, format llm.Format, readPaths []string) (*r147Up, *httptest.Server) {
	t.Helper()
	u := &r147Up{}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := r147ReadAll(r)
		n := u.add(r.URL.Path, body)
		w.Header().Set("content-type", "application/json")
		if n < len(readPaths) {
			raw, _ := json.Marshal(map[string]any{"file_path": readPaths[n]})
			switch format {
			case llm.FormatOpenAI:
				args, _ := json.Marshal(string(raw))
				fmt.Fprintf(w, `{"id":"c%d","object":"chat.completion","model":"fake","choices":[{"index":0,`+
					`"message":{"role":"assistant","content":null,"tool_calls":[{"id":"call%d","type":"function",`+
					`"function":{"name":"Read","arguments":%s}}]},"finish_reason":"tool_calls"}],`+
					`"usage":{"prompt_tokens":10,"completion_tokens":5}}`, n, n, string(args))
			case llm.FormatOpenAIResponses:
				fmt.Fprintf(w, `{"id":"r%d","status":"completed","output":[{"type":"function_call",`+
					`"call_id":"call%d","name":"Read","arguments":%s}],`+
					`"usage":{"input_tokens":10,"output_tokens":5}}`, n, n, r147JSONStr(string(raw)))
			default:
				fmt.Fprintf(w, `{"id":"m%d","type":"message","role":"assistant","model":"fake",`+
					`"content":[{"type":"tool_use","id":"call%d","name":"Read","input":%s}],`+
					`"stop_reason":"tool_use","usage":{"input_tokens":10,"output_tokens":5}}`, n, n, string(raw))
			}
			return
		}
		switch format {
		case llm.FormatOpenAI:
			fmt.Fprint(w, `{"id":"cf","object":"chat.completion","model":"fake","choices":[{"index":0,`+
				`"message":{"role":"assistant","content":"READ_DONE"},"finish_reason":"stop"}],`+
				`"usage":{"prompt_tokens":11,"completion_tokens":6}}`)
		case llm.FormatOpenAIResponses:
			fmt.Fprint(w, `{"id":"rf","status":"completed","output":[{"type":"message","role":"assistant",`+
				`"content":[{"type":"output_text","text":"READ_DONE"}]}],`+
				`"usage":{"input_tokens":11,"output_tokens":6}}`)
		default:
			fmt.Fprint(w, `{"id":"mF","type":"message","role":"assistant","model":"fake",`+
				`"content":[{"type":"text","text":"READ_DONE"}],"stop_reason":"end_turn",`+
				`"usage":{"input_tokens":11,"output_tokens":6}}`)
		}
	}))
	t.Cleanup(srv.Close)
	return u, srv
}

func r147ReadAll(r *http.Request) ([]byte, error) {
	defer r.Body.Close()
	buf := make([]byte, 0, 1<<20)
	tmp := make([]byte, 64<<10)
	for {
		n, err := r.Body.Read(tmp)
		buf = append(buf, tmp[:n]...)
		if err != nil {
			return buf, nil
		}
	}
}

func r147JSONStr(s string) string {
	b, _ := json.Marshal(s)
	return string(b)
}

// r147Blobs extracts sha256:len for every base64 field that decodes to an image.
func r147Blobs(t *testing.T, body []byte) []string {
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

func r147Hash(t *testing.T, p string) string {
	t.Helper()
	b, err := os.ReadFile(p)
	if err != nil {
		t.Fatal(err)
	}
	s := sha256.Sum256(b)
	return fmt.Sprintf("%s:%d", hex.EncodeToString(s[:])[:16], len(b))
}

// r147Upload posts several files in ONE multipart request, as the real UI does.
func r147Upload(t *testing.T, f *r90Fixture, order []string, files map[string][]byte) []chatAttachment {
	t.Helper()
	var buf strings.Builder
	bnd := "r147boundary"
	for _, name := range order {
		buf.WriteString("--" + bnd + "\r\n")
		buf.WriteString(`Content-Disposition: form-data; name="file"; filename="` + name + `"` + "\r\n")
		buf.WriteString("Content-Type: application/octet-stream\r\n\r\n")
		buf.Write(files[name])
		buf.WriteString("\r\n")
	}
	buf.WriteString("--" + bnd + "--\r\n")
	req := httptest.NewRequest(http.MethodPost,
		"/api/chat/upload?scope=session&id="+convSessionID(f.conv.ID), strings.NewReader(buf.String()))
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

// r147Drive builds the fixture, uploads the files, scripts Read for each and
// returns the upstream plus the conversation's activities.
func r147Drive(t *testing.T, format llm.Format, files map[string][]byte, order []string, readPaths []string) (*r90Fixture, *r147Up) {
	t.Helper()
	f := r90NewFixture(t, format)
	atts := r147Upload(t, f, order, files)
	up, srv := r147StartUp(t, format, readPaths)
	prov, err := (agent.Config{Format: format, BaseURL: srv.URL, APIKey: "fake-key",
		Model: "fake-vision", Stream: false}).NewProvider()
	if err != nil {
		t.Fatal(err)
	}
	f.s.chatAgent = agent.NewChatAgent(prov, "fake-vision", f.dir, r90TranscriptStore(t, f), 200000)
	f.s.chatAgent.SetNonStreaming(func() bool { return true })
	f.r90Send(t, "看图", atts)
	return f, up
}

func r147ReadFile(t *testing.T, dir string, names ...string) map[string][]byte {
	t.Helper()
	m := map[string][]byte{}
	for _, n := range names {
		b, err := os.ReadFile(filepath.Join(dir, n))
		if err != nil {
			t.Skip(err)
		}
		m[n] = b
	}
	return m
}
