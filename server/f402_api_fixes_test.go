package server

import (
	"archive/zip"
	"bytes"
	"context"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"iter"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Autumn-27/artex/db"
	"github.com/Autumn-27/artex/sidequestion"
	"github.com/Autumn-27/norma/llm"
	"github.com/Autumn-27/norma/skill"
	actool "github.com/Autumn-27/norma/tool"
)

// =============================================================================
// B-01: checkProfileBaseURLHost scheme match + pgListModels proxy & redirect guard
// =============================================================================

func TestF402B01CheckProfileSchemeDowngradeAndProxy(t *testing.T) {
	t.Run("scheme downgrade forbidden while same-scheme same-host allowed", func(t *testing.T) {
		if err := checkProfileBaseURLHost("http://api.example.com/v1", "https://api.example.com/v1"); err == nil {
			t.Fatal("expected https->http scheme downgrade to be rejected")
		}
		if err := checkProfileBaseURLHost("https://api.example.com/v1", "http://api.example.com/v1"); err == nil {
			t.Fatal("expected http->https scheme mismatch to be rejected")
		}
		if err := checkProfileBaseURLHost("https://api.example.com/other/v2", "https://api.example.com/v1"); err != nil {
			t.Fatalf("same-scheme same-host must stay allowed: %v", err)
		}
		if err := checkProfileBaseURLHost("http://127.0.0.1:8080/v2", "http://127.0.0.1:8080/v1"); err != nil {
			t.Fatalf("same http scheme+host must stay allowed: %v", err)
		}
	})

	t.Run("parseProxyURL validates scheme and host", func(t *testing.T) {
		for _, good := range []string{
			"http://127.0.0.1:8080",
			"https://proxy.example.com:8443",
			"socks5://127.0.0.1:1080",
			"socks5h://127.0.0.1:1080",
		} {
			if _, err := parseProxyURL(good); err != nil {
				t.Errorf("expected valid proxy %q, got err=%v", good, err)
			}
		}
		for _, bad := range []string{
			"://bad-url",
			"ftp://proxy.example.com:21",
			"file:///etc/passwd",
			"http://",
			"proxy-without-scheme:8080",
		} {
			if _, err := parseProxyURL(bad); err == nil {
				t.Errorf("expected invalid proxy %q to fail closed", bad)
			}
		}
	})

	t.Run("pgListModels rejects invalid proxy with 400 and does not follow redirects", func(t *testing.T) {
		var redirectTargetHits int64
		redirectTarget := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			atomic.AddInt64(&redirectTargetHits, 1)
			w.Header().Set("content-type", "application/json")
			_, _ = w.Write([]byte(`{"data":[{"id":"leaked"}]}`))
		}))
		defer redirectTarget.Close()

		redirectOrigin := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			http.Redirect(w, r, redirectTarget.URL+"/v1/models", http.StatusFound)
		}))
		defer redirectOrigin.Close()

		s := &Server{}

		// Invalid proxy must return 400 instead of silently falling back to direct.
		badBody, _ := json.Marshal(map[string]any{
			"provider": "anthropic",
			"base_url": redirectOrigin.URL,
			"api_key":  "sk-own-test-key",
			"proxy":    "ftp://127.0.0.1:21",
		})
		rec := httptest.NewRecorder()
		req := httptest.NewRequest(http.MethodPost, "/api/llm/models", bytes.NewReader(badBody))
		s.pgListModels(rec, req)
		if rec.Code != http.StatusBadRequest {
			t.Fatalf("invalid req.Proxy must return 400, got %d body=%s", rec.Code, rec.Body.String())
		}

		// Cross-host 302 redirect must NOT be followed (prevents x-api-key exfiltration).
		redirBody, _ := json.Marshal(map[string]any{
			"provider": "anthropic",
			"base_url": redirectOrigin.URL,
			"api_key":  "sk-secret-do-not-forward",
		})
		rec2 := httptest.NewRecorder()
		req2 := httptest.NewRequest(http.MethodPost, "/api/llm/models", bytes.NewReader(redirBody))
		s.pgListModels(rec2, req2)
		if hits := atomic.LoadInt64(&redirectTargetHits); hits != 0 {
			t.Fatalf("pgListModels followed redirect and hit target %d times (credential leak)", hits)
		}
	})

	t.Run("pgListModels forbids caller proxy override when using stored profile key", func(t *testing.T) {
		m, err := NewManager(t.TempDir(), "")
		if err != nil {
			f169DBUnavailable(t, err)
		}
		defer m.Close()
		pg := m.PG()

		var upstreamHits int64
		upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			atomic.AddInt64(&upstreamHits, 1)
			w.Header().Set("content-type", "application/json")
			_, _ = w.Write([]byte(`{"data":[{"id":"claude-test"}]}`))
		}))
		defer upstream.Close()

		suffix := strconv.FormatInt(time.Now().UnixNano(), 10)
		pid, err := pg.SaveProfile(&db.LLMProfile{
			Name:    "f402-b01-" + suffix,
			Format:  "anthropic",
			BaseURL: upstream.URL,
			Model:   "claude-test",
			APIKey:  "sk-stored-b01-secret",
		})
		if err != nil {
			t.Fatalf("save profile: %v", err)
		}
		defer func() { _ = pg.DeleteProfile(pid) }()

		s := &Server{m: m}
		body, _ := json.Marshal(map[string]any{
			"provider":   "anthropic",
			"base_url":   upstream.URL,
			"api_key":    "",
			"profile_id": pid,
			"proxy":      "http://127.0.0.1:8888",
		})
		rec := httptest.NewRecorder()
		req := httptest.NewRequest(http.MethodPost, "/api/llm/models", bytes.NewReader(body))
		s.pgListModels(rec, req)
		if rec.Code != http.StatusBadRequest {
			t.Fatalf("stored key + caller proxy override must return 400, got %d body=%s", rec.Code, rec.Body.String())
		}
		if atomic.LoadInt64(&upstreamHits) != 0 {
			t.Fatalf("upstream should not be hit when proxy override is rejected")
		}

		// Same host + no proxy override must still succeed.
		okBody, _ := json.Marshal(map[string]any{
			"provider":   "anthropic",
			"base_url":   upstream.URL,
			"api_key":    "",
			"profile_id": pid,
		})
		recOK := httptest.NewRecorder()
		reqOK := httptest.NewRequest(http.MethodPost, "/api/llm/models", bytes.NewReader(okBody))
		s.pgListModels(recOK, reqOK)
		if recOK.Code != http.StatusOK || !strings.Contains(recOK.Body.String(), `"claude-test"`) {
			t.Fatalf("stored key without proxy override should succeed, got %d body=%s", recOK.Code, recOK.Body.String())
		}
	})
}

// =============================================================================
// B-02: chat attachment path confinement, count cap & cumulative byte budget
// =============================================================================

func TestF402B02ChatAttachmentsConfinementAndCaps(t *testing.T) {
	baseDir := t.TempDir()
	uploadsDir := filepath.Join(baseDir, "uploads")
	if err := os.MkdirAll(uploadsDir, 0o755); err != nil {
		t.Fatal(err)
	}
	outsideFile := filepath.Join(t.TempDir(), "secret.png")
	if err := os.WriteFile(outsideFile, f119PNGBytes(t), 0o644); err != nil {
		t.Fatal(err)
	}
	validPNG := filepath.Join(uploadsDir, "ok.png")
	if err := os.WriteFile(validPNG, f119PNGBytes(t), 0o644); err != nil {
		t.Fatal(err)
	}

	if got, err := resolveChatAttachmentPath(baseDir, "uploads/ok.png"); err != nil || got != validPNG {
		t.Fatalf("valid path rejected: got=%q err=%v want=%q", got, err, validPNG)
	}
	badPaths := []string{
		"",
		"uploads",
		"uploads/",
		"uploads/.",
		"../secret.png",
		"uploads/../secret.png",
		"uploads/sub/../../secret.png",
		`uploads\ok.png`,
		`uploads\..\secret.png`,
		"/etc/passwd",
		"other/ok.png",
		"uploads/bad\x00.png",
	}
	for _, p := range badPaths {
		if got, err := resolveChatAttachmentPath(baseDir, p); err == nil {
			t.Errorf("expected invalid path %q to be rejected, got %q", p, got)
		}
	}

	// Symlink escape test (skip only if OS denies symlink creation without privilege).
	linkPath := filepath.Join(uploadsDir, "link.png")
	if err := os.Symlink(outsideFile, linkPath); err == nil {
		if got, err := resolveChatAttachmentPath(baseDir, "uploads/link.png"); err == nil {
			t.Fatalf("symlink escaping uploads/ must be rejected, got %q", got)
		}
	}

	// Attachment count cap (> maxChatAttachments rejected).
	tooMany := make([]chatAttachment, maxChatAttachments+1)
	for i := range tooMany {
		tooMany[i] = chatAttachment{Name: "ok.png", Path: "uploads/ok.png", Size: 88}
	}
	if err := validateChatAttachments(tooMany, baseDir); err == nil {
		t.Fatalf("expected >%d attachments to be rejected", maxChatAttachments)
	}

	// Defense-in-depth: composeAgentMessage skips invalid paths completely.
	evilAtts := []chatAttachment{
		{Name: "secret.png", Path: "../secret.png", Size: 88},
		{Name: "abs.png", Path: outsideFile, Size: 88},
	}
	if got := composeAgentMessage("hello", evilAtts, baseDir); got != "hello" {
		t.Fatalf("composeAgentMessage must skip invalid paths, got %q", got)
	}

	// turnImages skips invalid paths and enforces cumulative 20 MiB byte budget.
	if imgs := turnImages(evilAtts, baseDir); len(imgs) != 0 {
		t.Fatalf("turnImages must skip invalid paths, got %d entries", len(imgs))
	}

	// Create 6 PNGs of ~4 MiB each (each <= 5 MiB per-image limit, total 24 MiB > 20 MiB).
	payload4M := append(f119PNGBytes(t), make([]byte, (4<<20)-len(f119PNGBytes(t)))...)
	budgetAtts := make([]chatAttachment, 0, 6)
	for i := 0; i < 6; i++ {
		name := fmt.Sprintf("chunk-%d.png", i)
		p := filepath.Join(uploadsDir, name)
		if err := os.WriteFile(p, payload4M, 0o644); err != nil {
			t.Fatal(err)
		}
		budgetAtts = append(budgetAtts, chatAttachment{Name: name, Path: "uploads/" + name, Size: int64(len(payload4M))})
	}
	imgs := turnImages(budgetAtts, baseDir)
	if len(imgs) != 6 {
		t.Fatalf("expected 6 turnImage entries (5 delivered + 1 budget note), got %d", len(imgs))
	}
	var delivered int
	var totalDelivered int64
	for _, img := range imgs {
		if img.Data != "" {
			delivered++
			totalDelivered += img.Size
		}
	}
	if totalDelivered > maxChatTurnImageTotalBytes {
		t.Fatalf("total delivered image bytes %d exceeded cap %d", totalDelivered, maxChatTurnImageTotalBytes)
	}
	if delivered != 5 || imgs[5].Data != "" || imgs[5].Note == "" {
		t.Fatalf("expected 5 delivered and 6th refused with budget note; delivered=%d last=%+v", delivered, imgs[5])
	}
}

// =============================================================================
// B-06: task archive startup recovery must not destroy staging on DB failure / 'archiving'
// =============================================================================

func TestF402B06TaskArchiveRecoveryPreservesStaging(t *testing.T) {
	t.Run("startTaskArchiveWorker disables worker before touching staging when RecoverTaskArchiveJobs fails", func(t *testing.T) {
		dataDir := t.TempDir()
		dead := f275DeadDBForServer(t)
		stagingRoot := filepath.Join(taskArchiveRoot(dataDir), ".staging", "archive-999")
		if err := os.MkdirAll(filepath.Join(stagingRoot, "payload", "files", "tasks", "999"), 0o755); err != nil {
			t.Fatal(err)
		}
		sentinel := filepath.Join(stagingRoot, "payload", "files", "tasks", "999", "important.txt")
		if err := os.WriteFile(sentinel, []byte("precious"), 0o644); err != nil {
			t.Fatal(err)
		}
		// Even without journal.json (which recoverTaskArchiveStages would delete),
		// failing RecoverTaskArchiveJobs must return before touching .staging at all.
		s := &Server{
			ctx: context.Background(),
			m:   &Manager{pg: dead, dir: dataDir},
		}
		s.startTaskArchiveWorker()
		if _, err := os.Stat(sentinel); err != nil {
			t.Fatalf("staging file was touched/deleted despite RecoverTaskArchiveJobs failing: %v", err)
		}
	})

	t.Run("recoverTaskArchiveStages rolls back staging when archive state is still archiving", func(t *testing.T) {
		m, err := NewManager(t.TempDir(), "")
		if err != nil {
			f169DBUnavailable(t, err)
		}
		defer m.Close()
		pg := m.PG()

		task, err := pg.CreateTask("f402 b06 staging rollback", "goal", nil, 0, 0)
		if err != nil {
			t.Fatalf("create task: %v", err)
		}
		defer func() {
			_, _ = pg.Exec(`DELETE FROM task_archives WHERE task_id=$1`, task.ID)
			_ = pg.DeleteTask(task.ID)
		}()
		_, _ = pg.Exec(`UPDATE tasks SET paused=true WHERE id=$1`, task.ID)
		archive, err := pg.QueueTaskArchive(task.ID)
		if err != nil {
			t.Fatalf("queue archive: %v", err)
		}
		// Force row into 'archiving' (uncommitted crash state).
		if _, err := pg.Exec(`UPDATE task_archives SET state=$2 WHERE id=$1`, archive.ID, db.Archiving); err != nil {
			t.Fatalf("set archiving state: %v", err)
		}

		dataDir := t.TempDir()
		taskIDStr := strconv.FormatInt(task.ID, 10)
		liveTaskDir := filepath.Join(dataDir, "tasks", taskIDStr)
		stagedRoot := filepath.Join(taskArchiveRoot(dataDir), ".staging", strconv.FormatInt(archive.ID, 10))
		relPath := filepath.Join("files", "tasks", taskIDStr)
		stagedTaskDir := filepath.Join(stagedRoot, "payload", relPath)
		if err := os.MkdirAll(stagedTaskDir, 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(stagedTaskDir, "workspace.txt"), []byte("survive"), 0o644); err != nil {
			t.Fatal(err)
		}
		journal := archiveStageJournal{
			ArchiveID: archive.ID,
			TaskID:    taskIDStr,
			Moves:     []archiveFileMove{{Source: liveTaskDir, Relative: relPath}},
		}
		if err := writeArchiveJournal(filepath.Join(stagedRoot, "journal.json"), journal); err != nil {
			t.Fatal(err)
		}

		if err := recoverTaskArchiveStages(dataDir, pg); err != nil {
			t.Fatalf("recoverTaskArchiveStages: %v", err)
		}
		got, err := os.ReadFile(filepath.Join(liveTaskDir, "workspace.txt"))
		if err != nil || string(got) != "survive" {
			t.Fatalf("expected staging to be rolled back to live task dir, got=%q err=%v", string(got), err)
		}
	})
}

// =============================================================================
// B-12: psQuote escapes all 5 PowerShell 5.1 single-quote delimiters
// =============================================================================

func TestF402B12PsQuoteUnicodeDelimiters(t *testing.T) {
	delims := []string{"'", "\u2018", "\u2019", "\u201a", "\u201b"}
	for _, d := range delims {
		got := psQuote("a" + d + "b")
		want := "'a" + d + d + "b'"
		if got != want {
			t.Errorf("psQuote(%q) = %q, want %q", "a"+d+"b", got, want)
		}
	}

	if runtime.GOOS == "windows" {
		dir := t.TempDir()
		marker := filepath.Join(dir, "unicode_breakout.txt")
		// U+2018 / U+2019 break out of PowerShell 5.1 single-quoted literals if undoubled.
		payload := "a\u2019; New-Item -Force -ItemType File -Path " + marker + "; \u2018"
		cmd := renderTemplate("Write-Output {a}", map[string]any{"a": payload}, shellQuote)
		in, _ := json.Marshal(map[string]any{"command": cmd})
		if _, err := actool.NewBash().Call(context.Background(), in, &actool.ToolContext{WorkingDir: dir}); err != nil {
			t.Fatalf("bash floor: %v", err)
		}
		if _, err := os.Stat(marker); err == nil {
			t.Fatalf("PowerShell Unicode quote breakout succeeded and created %s (cmd=%q)", marker, cmd)
		}
	}
}

// =============================================================================
// B-17: yamlScalar + rewriteSkillFrontmatter + fsCreateSkill mcps injection
// =============================================================================

func TestF402B17SkillFrontmatterInjectionAndYamlScalar(t *testing.T) {
	mustQuote := []string{
		"line1\nmcps: evil",
		"line1\rmcps: evil",
		"[a, b]",
		"{k: v}",
		"*alias",
		"&anchor",
		"!tag",
		"| block",
		"> folded",
		"- item",
		"? key",
		"%YAML",
		"@at",
		"`tick",
		",comma",
		"]close",
		"}close",
		"---",
		"...",
		" leading",
		"trailing ",
	}
	for _, s := range mustQuote {
		got := yamlScalar(s)
		if !strings.HasPrefix(got, `"`) || !strings.HasSuffix(got, `"`) {
			t.Errorf("yamlScalar(%q) = %q, expected double-quoted scalar", s, got)
		}
		if strings.ContainsAny(got, "\r\n") {
			t.Errorf("yamlScalar(%q) emitted raw newline: %q", s, got)
		}
	}
	if got := yamlScalar("plain description"); got != "plain description" {
		t.Errorf("plain scalar unexpectedly altered: %q", got)
	}

	// rewriteSkillFrontmatter must block frontmatter injection via description/license/compatibility.
	baseMD := []byte("---\nname: test-skill\ndescription: orig\n---\nbody\n")
	injectedDesc := "safe\nmcps: evil-server\n---\n# hacked"
	injectedLic := "[MIT]"
	updated, err := rewriteSkillFrontmatter(baseMD, nil, &injectedDesc, &injectedLic, nil)
	if err != nil {
		t.Fatalf("rewriteSkillFrontmatter: %v", err)
	}
	skillRoot := t.TempDir()
	skDir := filepath.Join(skillRoot, "test-skill")
	if err := os.MkdirAll(skDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(skDir, "SKILL.md"), updated, 0o644); err != nil {
		t.Fatal(err)
	}
	reg, err := skill.LoadDir(skillRoot)
	if err != nil {
		t.Fatalf("skill.LoadDir: %v", err)
	}
	sk, ok := reg.Get("test-skill")
	if !ok {
		t.Fatalf("skill missing after frontmatter rewrite:\n%s", updated)
	}
	if len(sk.MCPs) != 0 {
		t.Fatalf("injected mcps leaked into parsed skill: %+v\nSKILL.md:\n%s", sk.MCPs, updated)
	}
	if sk.License != "[MIT]" {
		t.Fatalf("indicator-prefixed license corrupted: got %q want %q", sk.License, "[MIT]")
	}

	// Invalid MCP names (newline, comma, control char) must be rejected by both rewrite & fsCreateSkill.
	for _, bad := range [][]string{{"ok", "bad\nname: evil"}, {"a,b"}, {"bad\x00mcp"}} {
		if _, err := rewriteSkillFrontmatter(baseMD, &bad, nil, nil, nil); err == nil {
			t.Errorf("rewriteSkillFrontmatter accepted bad mcps %q", bad)
		}
	}

	s := &Server{skillDir: t.TempDir()}
	badCreate, _ := json.Marshal(map[string]any{
		"name":        "good-skill",
		"description": "desc",
		"mcps":        []string{"valid", "evil\nname: pwn"},
	})
	rec := httptest.NewRecorder()
	s.fsCreateSkill(rec, httptest.NewRequest(http.MethodPost, "/api/skills", bytes.NewReader(badCreate)))
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("fsCreateSkill must reject injected mcp name with 400, got %d body=%s", rec.Code, rec.Body.String())
	}

	// Valid mcps serialize safely and round-trip via skill.LoadDir.
	goodCreate, _ := json.Marshal(map[string]any{
		"name":        "good-skill",
		"description": "desc",
		"mcps":        []string{"browser", "nmap:pro"},
	})
	rec2 := httptest.NewRecorder()
	s.fsCreateSkill(rec2, httptest.NewRequest(http.MethodPost, "/api/skills", bytes.NewReader(goodCreate)))
	if rec2.Code != http.StatusCreated {
		t.Fatalf("fsCreateSkill valid mcps failed: %d body=%s", rec2.Code, rec2.Body.String())
	}
	reg2, err := skill.LoadDir(s.skillDir)
	if err != nil {
		t.Fatalf("LoadDir: %v", err)
	}
	sk2, ok := reg2.Get("good-skill")
	if !ok || strings.Join(sk2.MCPs, "|") != "browser|nmap:pro" {
		t.Fatalf("valid mcps did not round-trip: ok=%v mcps=%v", ok, sk2.MCPs)
	}
}

// =============================================================================
// B-20: decode default cap + decodeLimited + fsWriteFile 10 MiB cap
// =============================================================================

func TestF402B20DecodeBodyLimits(t *testing.T) {
	// decode rejects bodies larger than defaultMaxJSONBodyBytes.
	oversized := `{"x":"` + strings.Repeat("A", defaultMaxJSONBodyBytes+1024) + `"}`
	var out map[string]string
	err := decode(httptest.NewRequest(http.MethodPost, "/", strings.NewReader(oversized)), &out)
	var tooLarge *http.MaxBytesError
	if !errors.As(err, &tooLarge) {
		t.Fatalf("decode must return *http.MaxBytesError on >%d byte body, got %v", defaultMaxJSONBodyBytes, err)
	}

	// decodeLimited enforces explicit smaller cap.
	rec := httptest.NewRecorder()
	small := `{"x":"` + strings.Repeat("B", 128) + `"}`
	err = decodeLimited(rec, httptest.NewRequest(http.MethodPost, "/", strings.NewReader(small)), &out, 64)
	if !errors.As(err, &tooLarge) {
		t.Fatalf("decodeLimited(64) must return *http.MaxBytesError, got %v", err)
	}

	// fsWriteFile allows >2 MiB (up to 10 MiB) and rejects >10 MiB with 413.
	skillDir := t.TempDir()
	if err := os.MkdirAll(filepath.Join(skillDir, "big-skill"), 0o755); err != nil {
		t.Fatal(err)
	}
	s := &Server{skillDir: skillDir}

	payload3M := `{"content":"` + strings.Repeat("X", 3<<20) + `"}`
	r3 := httptest.NewRequest(http.MethodPut, "/api/skills/big-skill/files/big.txt", strings.NewReader(payload3M))
	r3.SetPathValue("name", "big-skill")
	r3.SetPathValue("file", "big.txt")
	w3 := httptest.NewRecorder()
	s.fsWriteFile(w3, r3)
	if w3.Code != http.StatusOK {
		t.Fatalf("fsWriteFile 3 MiB payload should succeed under 10 MiB cap, got %d body=%s", w3.Code, w3.Body.String())
	}

	payload11M := `{"content":"` + strings.Repeat("X", (10<<20)+4096) + `"}`
	r11 := httptest.NewRequest(http.MethodPut, "/api/skills/big-skill/files/huge.txt", strings.NewReader(payload11M))
	r11.SetPathValue("name", "big-skill")
	r11.SetPathValue("file", "huge.txt")
	w11 := httptest.NewRecorder()
	s.fsWriteFile(w11, r11)
	if w11.Code != http.StatusRequestEntityTooLarge {
		t.Fatalf("fsWriteFile >10 MiB payload must return 413, got %d body=%s", w11.Code, w11.Body.String())
	}
}

// =============================================================================
// B-27: atomic claimConversationRun + guarded finishRetest defer on !started
// =============================================================================

func TestF402B27AtomicClaimAndRetestDeferGuard(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	s := &Server{
		ctx:        ctx,
		chatBusy:   map[string]bool{},
		chatCancel: map[string]context.CancelCauseFunc{},
	}

	ctx1, cancel1, ok1 := s.claimConversationRun(42, "conv-42")
	if !ok1 || ctx1 == nil || cancel1 == nil {
		t.Fatal("first claimConversationRun must succeed")
	}
	defer cancel1(nil)

	ctx2, cancel2, ok2 := s.claimConversationRun(42, "conv-42")
	if ok2 || ctx2 != nil || cancel2 != nil {
		t.Fatal("second concurrent claimConversationRun must fail cleanly")
	}
	// Original cancel func must remain registered and functional.
	s.chatMu.Lock()
	gotCancel := s.chatCancel["conv-42"]
	s.chatMu.Unlock()
	if gotCancel == nil {
		t.Fatal("original chatCancel was lost")
	}
	gotCancel(errors.New("stop-turn-1"))
	if ctx1.Err() == nil {
		t.Fatal("original ctx1 was not cancelled via stored chatCancel")
	}

	t.Run("turn losing StartFindingRetest does not seal active running retest", func(t *testing.T) {
		rs, fid := newRetestServer(t)
		retest, conv, created, err := rs.m.pg.CreateFindingRetest(context.Background(), fid, "b27")
		if err != nil || !created {
			t.Fatalf("CreateFindingRetest: created=%v err=%v", created, err)
		}
		// Simulate Turn 1 winning StartFindingRetest so DB status is now 'running'.
		started, err := rs.m.pg.StartFindingRetest(context.Background(), retest.ID)
		if err != nil || !started {
			t.Fatalf("StartFindingRetest: started=%v err=%v", started, err)
		}
		// Even if a stale Turn 2 somehow enters runConversationTurn while DB row is
		// already running (or after failing to claim StartFindingRetest), it must NOT
		// fail the active retest.
		rctx, rcancel := context.WithCancelCause(context.Background())
		rs.runConversationTurn(rctx, rcancel, conv, "duplicate", rs.convBusyKey(conv.ID))

		after, err := rs.m.pg.FindingRetestForConversation(context.Background(), conv.ID)
		if err != nil || after == nil {
			t.Fatalf("reload retest: %v", err)
		}
		if after.Status != "running" {
			t.Fatalf("active retest was corrupted by non-winning turn: status=%q want running", after.Status)
		}
	})
}

// =============================================================================
// B-28: flushSideSnapshots version guards + latest cleanup + map bounds
// =============================================================================

func TestF402B28SideSnapshotVersionGuardsAndBounds(t *testing.T) {
	t.Run("spool unavailable re-queue does not overwrite newer snapshot", func(t *testing.T) {
		dead := f275DeadDBForServer(t)
		// Deliberately do NOT call SetSpoolDataDir so DeferSideCheckpoint returns false.
		f368DriveDownState(t, dead)
		t.Cleanup(db.NotePGSuccess)

		s := &Server{
			side: &sideQuestionState{
				pending:   map[string]sidequestion.Snapshot{},
				latest:    map[string]sidequestion.Snapshot{},
				seen:      map[string][2]int64{},
				runs:      map[string]sideRun{},
				done:      make(chan struct{}),
				failures:  map[string]sideSnapFailure{},
				abandoned: map[string][2]int64{},
			},
			m: &Manager{pg: dead},
		}
		p := sidequestion.Parent{TaskID: 55, ExplorationID: 55, IntentID: 1}
		key := p.Key()
		v1 := sidequestion.Snapshot{Parent: p, RunID: 100, Version: 1, CapturedAt: time.Now().UTC()}
		v2 := sidequestion.Snapshot{Parent: p, RunID: 100, Version: 2, CapturedAt: time.Now().UTC()}

		// Pre-seed v1 in pending, and test version guard when a newer snapshot lands
		// in pending while flush runs (simulated by checking v2 survives and latest clears on spool).
		s.side.pending[key] = v1
		s.side.latest[key] = v1
		s.flushSideSnapshots()

		// Without spool, v1 must be re-queued safely.
		s.side.mu.Lock()
		got, ok := s.side.pending[key]
		s.side.mu.Unlock()
		if !ok || got.Version != 1 {
			t.Fatalf("expected v1 re-queued when spool unavailable, got ok=%v ver=%d", ok, got.Version)
		}

		// Now enable spool, put v1 in pending while latest ALREADY holds newer v2:
		// spooling v1 must NOT delete newer v2 from latest[key].
		dead.SetSpoolDataDir(t.TempDir())
		s.side.mu.Lock()
		s.side.pending[key] = v1
		s.side.latest[key] = v2
		s.side.mu.Unlock()
		s.flushSideSnapshots()

		s.side.mu.Lock()
		gotLatest, latestStillV2 := s.side.latest[key]
		s.side.mu.Unlock()
		if !latestStillV2 || gotLatest.Version != 2 {
			t.Fatalf("spooling stale v1 clobbered newer v2 in latest: ok=%v ver=%d", latestStillV2, gotLatest.Version)
		}

		// Flushing v2 itself releases matching latest[key] and pending[key] (no RAM leak).
		s.side.mu.Lock()
		s.side.pending[key] = v2
		s.side.latest[key] = v2
		s.side.mu.Unlock()
		s.flushSideSnapshots()

		s.side.mu.Lock()
		_, latestLeft := s.side.latest[key]
		_, pendingLeft := s.side.pending[key]
		s.side.mu.Unlock()
		if latestLeft || pendingLeft {
			t.Fatalf("after spool defer, matching latest/pending must be released: latestLeft=%v pendingLeft=%v", latestLeft, pendingLeft)
		}
	})

	t.Run("pruneSideMapsLocked bounds seen/failures/abandoned while keeping active keys", func(t *testing.T) {
		origMax := maxSideTrackedKeys
		maxSideTrackedKeys = 8
		t.Cleanup(func() { maxSideTrackedKeys = origMax })

		s := &Server{
			side: &sideQuestionState{
				pending:   map[string]sidequestion.Snapshot{"active-key": {}},
				latest:    map[string]sidequestion.Snapshot{},
				seen:      map[string][2]int64{},
				runs:      map[string]sideRun{},
				done:      make(chan struct{}),
				failures:  map[string]sideSnapFailure{},
				abandoned: map[string][2]int64{},
			},
		}
		s.side.seen["active-key"] = [2]int64{1, 1}
		for i := 0; i < 20; i++ {
			k := fmt.Sprintf("stale-%d", i)
			s.side.seen[k] = [2]int64{1, int64(i)}
			s.side.failures[k] = sideSnapFailure{run: 1, version: int64(i), attempts: 1}
			s.side.abandoned[k] = [2]int64{1, int64(i)}
		}
		s.side.mu.Lock()
		s.pruneSideMapsLocked()
		seenLen := len(s.side.seen)
		failLen := len(s.side.failures)
		abandLen := len(s.side.abandoned)
		_, activeKept := s.side.seen["active-key"]
		s.side.mu.Unlock()

		if seenLen > 8 || failLen > 8 || abandLen > 8 {
			t.Fatalf("maps were not pruned to <=8: seen=%d failures=%d abandoned=%d", seenLen, failLen, abandLen)
		}
		if !activeKept {
			t.Fatal("active key must not be evicted by pruneSideMapsLocked")
		}

		// forgetSideWhere removes matching keys across all maps.
		s.forgetSideWhere(func(k string) bool { return k == "active-key" })
		s.side.mu.Lock()
		_, stillSeen := s.side.seen["active-key"]
		_, stillPending := s.side.pending["active-key"]
		s.side.mu.Unlock()
		if stillSeen || stillPending {
			t.Fatalf("forgetSideWhere did not evict active-key: seen=%v pending=%v", stillSeen, stillPending)
		}
	})
}

// =============================================================================
// B-29: runSide panic finalizes DB status='failed' & sideEvents closes orphaned SSE
// =============================================================================

type f402PanickingProvider struct{}

func (f402PanickingProvider) Stream(context.Context, llm.CompletionRequest) iter.Seq2[llm.StreamEvent, error] {
	panic("f402 simulated provider panic")
}

func (f402PanickingProvider) Complete(context.Context, llm.CompletionRequest) (llm.Message, string, llm.Usage, error) {
	panic("f402 simulated provider panic")
}

func TestF402B29SideRunPanicFinalizesAndOrphanSSECloses(t *testing.T) {
	m, err := NewManager(t.TempDir(), "")
	if err != nil {
		f169DBUnavailable(t, err)
	}
	defer m.Close()
	pg := m.PG()

	c, err := pg.CreateConversation("reporter", "f402 b29", nil)
	if err != nil {
		t.Fatalf("create conversation: %v", err)
	}
	defer func() { _ = pg.DeleteConversation(c.ID) }()

	parent := sidequestion.Parent{ConversationID: c.ID}
	snap := sidequestion.Snapshot{
		Parent:     parent,
		RunID:      time.Now().UnixNano(),
		Version:    1,
		CapturedAt: time.Now().UTC(),
		Model:      sidequestion.Model{Format: "anthropic", Model: "m", Identity: "id"},
	}
	if err := pg.SaveSideSnapshot(context.Background(), snap); err != nil {
		t.Fatalf("SaveSideSnapshot: %v", err)
	}

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	s := &Server{
		ctx: ctx,
		m:   m,
		side: &sideQuestionState{
			pending:   map[string]sidequestion.Snapshot{},
			latest:    map[string]sidequestion.Snapshot{},
			seen:      map[string][2]int64{},
			runs:      map[string]sideRun{},
			done:      make(chan struct{}),
			failures:  map[string]sideSnapFailure{},
			abandoned: map[string][2]int64{},
		},
	}

	// 1) Panicking provider inside runSide must finalize DB status='failed' so next request is not wedged.
	ex, created, err := pg.StartSideRequest(context.Background(), snap, "f402-panic-1", "will panic?")
	if err != nil || !created {
		t.Fatalf("StartSideRequest: created=%v err=%v", created, err)
	}
	runCtx, runCancel := context.WithTimeout(ctx, 10*time.Second)
	doneCh := make(chan struct{})
	s.side.mu.Lock()
	s.side.runs[ex.ID] = sideRun{key: parent.Key(), parent: parent, cancel: runCancel, done: doneCh}
	s.side.mu.Unlock()
	go s.runSide(runCtx, runCancel, *ex, parent, f402PanickingProvider{}, snap, "will panic?")
	select {
	case <-doneCh:
	case <-time.After(5 * time.Second):
		t.Fatal("runSide did not finish after panic")
	}
	row, err := pg.SideRequest(context.Background(), ex.ID)
	if err != nil || row == nil {
		t.Fatalf("SideRequest after panic: %v", err)
	}
	if row.Status != "failed" {
		t.Fatalf("panicked runSide left DB status=%q, want failed", row.Status)
	}

	// 2) Orphaned DB 'running' row with no local s.side.runs entry must be finalized by sideEvents.
	ex2, created2, err := pg.StartSideRequest(context.Background(), snap, "f402-orphan-2", "orphaned?")
	if err != nil || !created2 {
		t.Fatalf("second StartSideRequest failed (still wedged?): created=%v err=%v", created2, err)
	}
	origGrace := sideOrphanGrace
	sideOrphanGrace = 50 * time.Millisecond
	t.Cleanup(func() { sideOrphanGrace = origGrace })

	rec := httptest.NewRecorder()
	sseCtx, sseCancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer sseCancel()
	req := httptest.NewRequest(http.MethodGet, "/api/side-questions/"+ex2.ID+"/events", nil).WithContext(sseCtx)
	req.SetPathValue("requestID", ex2.ID)
	s.sideEvents(rec, req)
	if sseCtx.Err() != nil {
		t.Fatalf("sideEvents hung on orphaned running row instead of closing cleanly")
	}
	if !strings.Contains(rec.Body.String(), `"status":"failed"`) {
		t.Fatalf("sideEvents did not emit terminal failed snapshot: %s", rec.Body.String())
	}
	row2, err := pg.SideRequest(context.Background(), ex2.ID)
	if err != nil || row2 == nil || row2.Status != "failed" {
		t.Fatalf("orphaned row was not finalized in DB: row=%+v err=%v", row2, err)
	}
}

// =============================================================================
// B-30: fsUploadSkill rejects spoofed >20 MiB entry & invalidates skillFilesCache
// =============================================================================

func f402BuildSpoofedZip(t *testing.T, skillName string, payloadSize int) []byte {
	t.Helper()
	var buf bytes.Buffer
	zw := zip.NewWriter(&buf)
	w1, err := zw.Create("SKILL.md")
	if err != nil {
		t.Fatal(err)
	}
	_, _ = w1.Write([]byte("---\nname: " + skillName + "\ndescription: test\n---\nbody\n"))

	w2, err := zw.Create("big.bin")
	if err != nil {
		t.Fatal(err)
	}
	// Highly compressible zeroes: compressed zip stays tiny (<30 KiB), uncompressed > 20 MiB.
	chunk := make([]byte, 64<<10)
	for remain := payloadSize; remain > 0; {
		n := len(chunk)
		if remain < n {
			n = remain
		}
		if _, err := w2.Write(chunk[:n]); err != nil {
			t.Fatal(err)
		}
		remain -= n
	}
	if err := zw.Close(); err != nil {
		t.Fatal(err)
	}
	raw := buf.Bytes()

	// Spoof uncompressed size of big.bin to 10 bytes in both local header and central directory
	// so f.UncompressedSize64 passes the pre-check and only the real io.Copy length guard catches it.
	var wantSizeBytes [4]byte
	binary.LittleEndian.PutUint32(wantSizeBytes[:], uint32(payloadSize))
	var spoofed [4]byte
	binary.LittleEndian.PutUint32(spoofed[:], 10)

	// Patch local file header for "big.bin" (signature PK\x03\x04, uncompressed size at +22).
	sigLocal := []byte{'P', 'K', 3, 4}
	for i := 0; i < len(raw)-30; i++ {
		if bytes.Equal(raw[i:i+4], sigLocal) {
			nameLen := int(binary.LittleEndian.Uint16(raw[i+26 : i+28]))
			if i+30+nameLen <= len(raw) && string(raw[i+30:i+30+nameLen]) == "big.bin" {
				if bytes.Equal(raw[i+22:i+26], wantSizeBytes[:]) {
					copy(raw[i+22:i+26], spoofed[:])
				}
			}
		}
	}
	// Patch central directory header for "big.bin" (signature PK\x01\x02, uncompressed size at +24).
	sigCD := []byte{'P', 'K', 1, 2}
	patchedCD := false
	for i := 0; i < len(raw)-46; i++ {
		if bytes.Equal(raw[i:i+4], sigCD) {
			nameLen := int(binary.LittleEndian.Uint16(raw[i+28 : i+30]))
			if i+46+nameLen <= len(raw) && string(raw[i+46:i+46+nameLen]) == "big.bin" {
				if bytes.Equal(raw[i+24:i+28], wantSizeBytes[:]) {
					copy(raw[i+24:i+28], spoofed[:])
					patchedCD = true
				}
			}
		}
	}
	if !patchedCD {
		t.Fatal("failed to patch central directory uncompressed size for big.bin")
	}
	return raw
}

func f402PostMultipartZip(t *testing.T, s *Server, zipBytes []byte, overwrite bool) *httptest.ResponseRecorder {
	t.Helper()
	var body bytes.Buffer
	mw := multipart.NewWriter(&body)
	fw, err := mw.CreateFormFile("file", "skill.zip")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := fw.Write(zipBytes); err != nil {
		t.Fatal(err)
	}
	if err := mw.Close(); err != nil {
		t.Fatal(err)
	}
	target := "/api/skills/upload"
	if overwrite {
		target += "?overwrite=true"
	}
	req := httptest.NewRequest(http.MethodPost, target, &body)
	req.Header.Set("Content-Type", mw.FormDataContentType())
	rec := httptest.NewRecorder()
	s.fsUploadSkill(rec, req)
	return rec
}

func TestF402B30SkillUploadOversizedAndCacheInvalidation(t *testing.T) {
	skillDir := t.TempDir()
	s := &Server{skillDir: skillDir}

	// 1) Spoofed >20 MiB zip entry must be rejected with 400 (never silently truncated + 201).
	spoofZip := f402BuildSpoofedZip(t, "bomb-skill", maxSkillFileBytes+4096)
	rec := f402PostMultipartZip(t, s, spoofZip, false)
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("spoofed >20 MiB zip entry must return 400, got %d body=%s", rec.Code, rec.Body.String())
	}
	if _, err := os.Stat(filepath.Join(skillDir, "bomb-skill")); !os.IsNotExist(err) {
		t.Fatalf("rejected upload must not leave skill dir installed")
	}

	// 2) Valid upload + toolCreateSkill + toolUpdateSkillFile must all invalidate skillFilesCache.
	keyUpload := skillDir + "\x00up-skill"
	skillFilesMu.Lock()
	skillFilesCache[keyUpload] = skillFilesCacheEntry{files: []string{"stale.txt"}, at: time.Now()}
	skillFilesMu.Unlock()

	var validBuf bytes.Buffer
	zw := zip.NewWriter(&validBuf)
	w1, _ := zw.Create("SKILL.md")
	_, _ = w1.Write([]byte("---\nname: up-skill\ndescription: ok\n---\nbody\n"))
	_ = zw.Close()
	recOK := f402PostMultipartZip(t, s, validBuf.Bytes(), false)
	if recOK.Code != http.StatusCreated {
		t.Fatalf("valid skill upload failed: %d body=%s", recOK.Code, recOK.Body.String())
	}
	skillFilesMu.Lock()
	_, staleAfterUpload := skillFilesCache[keyUpload]
	skillFilesMu.Unlock()
	if staleAfterUpload {
		t.Fatal("fsUploadSkill did not invalidate skillFilesCache")
	}

	// toolCreateSkill & toolUpdateSkillFile cache invalidation.
	keyTool := skillDir + "\x00tool-skill"
	skillFilesMu.Lock()
	skillFilesCache[keyTool] = skillFilesCacheEntry{files: []string{"stale.txt"}, at: time.Now()}
	skillFilesMu.Unlock()
	inCreate, _ := json.Marshal(map[string]any{"name": "tool-skill", "description": "desc"})
	if res, err := s.toolCreateSkill().Call(context.Background(), inCreate, nil); err != nil || res.IsError {
		t.Fatalf("toolCreateSkill: err=%v res=%+v", err, res)
	}
	skillFilesMu.Lock()
	_, staleAfterCreate := skillFilesCache[keyTool]
	skillFilesCache[keyTool] = skillFilesCacheEntry{files: []string{"SKILL.md"}, at: time.Now()}
	skillFilesMu.Unlock()
	if staleAfterCreate {
		t.Fatal("toolCreateSkill did not invalidate skillFilesCache")
	}

	inUpdate, _ := json.Marshal(map[string]any{"name": "tool-skill", "file": "scripts/new.py", "content": "print(1)"})
	if res, err := s.toolUpdateSkillFile().Call(context.Background(), inUpdate, nil); err != nil || res.IsError {
		t.Fatalf("toolUpdateSkillFile: err=%v res=%+v", err, res)
	}
	skillFilesMu.Lock()
	_, staleAfterUpdate := skillFilesCache[keyTool]
	skillFilesMu.Unlock()
	if staleAfterUpdate {
		t.Fatal("toolUpdateSkillFile did not invalidate skillFilesCache")
	}
}

// =============================================================================
// B-31: platform tools check json.Unmarshal, persist merged.Kind, merge MCP fields & validate transport
// =============================================================================

func TestF402B31PlatformToolsValidationAndMerge(t *testing.T) {
	t.Run("all platform tools fail cleanly on malformed JSON", func(t *testing.T) {
		s := &Server{skillDir: t.TempDir()}
		badJSON := json.RawMessage(`{"name": 12345, "enabled": "not-a-bool"`)
		for _, tool := range []actool.CoreTool{
			s.toolCreateSkill(),
			s.toolUpdateSkillFile(),
			s.toolCreateCustomTool(),
			s.toolUpdateCustomTool(),
			s.toolCreateMCP(),
			s.toolUpdateMCP(),
			s.toolDeleteAssetsByHost(),
		} {
			res, err := tool.Call(context.Background(), badJSON, nil)
			if err != nil {
				t.Fatalf("%s returned transport err=%v", tool.Name(), err)
			}
			if !res.IsError {
				t.Errorf("%s accepted malformed JSON without error", tool.Name())
			}
		}
		for _, good := range []string{"stdio", "http", "sse"} {
			if !validMCPTransport(good) {
				t.Errorf("validMCPTransport(%q) = false", good)
			}
		}
		for _, bad := range []string{"", "ws", "grpc", "STDIO"} {
			if validMCPTransport(bad) {
				t.Errorf("validMCPTransport(%q) = true", bad)
			}
		}
	})

	t.Run("DB-backed toolUpdateCustomTool kind persistence & toolUpdateMCP partial merge", func(t *testing.T) {
		m, err := NewManager(t.TempDir(), "")
		if err != nil {
			f169DBUnavailable(t, err)
		}
		defer m.Close()
		pg := m.PG()
		s := &Server{m: m}

		suffix := strconv.FormatInt(time.Now().UnixNano(), 10)
		toolKey := "f402_tool_" + suffix
		defer func() { _ = pg.DeleteCustomTool(toolKey) }()

		createIn, _ := json.Marshal(map[string]any{
			"key":         toolKey,
			"kind":        "command",
			"description": "orig",
			"exec":        map[string]any{"command": "echo hi"},
			"enabled":     true,
		})
		if res, err := s.toolCreateCustomTool().Call(context.Background(), createIn, nil); err != nil || res.IsError {
			t.Fatalf("create custom tool: err=%v res=%+v", err, res)
		}

		// Changing kind from command -> script must persist merged.Kind.
		updKind, _ := json.Marshal(map[string]any{
			"key":  toolKey,
			"kind": "script",
			"exec": map[string]any{"code": "print(1)"},
		})
		if res, err := s.toolUpdateCustomTool().Call(context.Background(), updKind, nil); err != nil || res.IsError {
			t.Fatalf("update custom tool kind: err=%v res=%+v", err, res)
		}
		gotTool, err := pg.GetTool(toolKey)
		if err != nil || gotTool == nil {
			t.Fatalf("GetTool: %v", err)
		}
		if gotTool.Kind != "script" || !gotTool.Enabled {
			t.Fatalf("expected kind=script enabled=true, got kind=%q enabled=%v", gotTool.Kind, gotTool.Enabled)
		}

		// Bad type for enabled must fail without silently disabling the tool.
		badEnabled := json.RawMessage(`{"key":"` + toolKey + `","enabled":"yes"}`)
		if res, _ := s.toolUpdateCustomTool().Call(context.Background(), badEnabled, nil); !res.IsError {
			t.Fatal("expected bad enabled JSON type to return error")
		}
		gotTool2, _ := pg.GetTool(toolKey)
		if gotTool2 == nil || !gotTool2.Enabled {
			t.Fatalf("tool was silently disabled on bad JSON: %+v", gotTool2)
		}

		// toolCreateMCP rejects invalid transport.
		badMCP, _ := json.Marshal(map[string]any{"name": "f402-bad-" + suffix, "transport": "websocket"})
		if res, _ := s.toolCreateMCP().Call(context.Background(), badMCP, nil); !res.IsError {
			t.Fatal("toolCreateMCP must reject invalid transport")
		}

		// Create valid MCP with command/args/env/insecure, then partial update only name.
		mcpName := "f402-mcp-" + suffix
		goodMCP, _ := json.Marshal(map[string]any{
			"name":      mcpName,
			"transport": "stdio",
			"command":   "npx",
			"args":      []string{"-y", "@example/mcp"},
			"env":       map[string]string{"API_TOKEN": "keep-me"},
			"enabled":   false,
			"insecure":  true,
		})
		resCreate, err := s.toolCreateMCP().Call(context.Background(), goodMCP, nil)
		if err != nil || resCreate.IsError {
			t.Fatalf("toolCreateMCP: err=%v res=%+v", err, resCreate)
		}
		servers, err := pg.ListMCP()
		if err != nil {
			t.Fatal(err)
		}
		var mcpID int64
		for _, srv := range servers {
			if srv.Name == mcpName {
				mcpID = srv.ID
				break
			}
		}
		if mcpID == 0 {
			t.Fatalf("created MCP %q not found in DB", mcpName)
		}
		defer func() { _ = pg.DeleteMCP(mcpID) }()

		// Partial update: only rename; omitted fields must NOT be wiped!
		updMCP, _ := json.Marshal(map[string]any{
			"id":   mcpID,
			"name": mcpName + "-renamed",
		})
		if res, err := s.toolUpdateMCP().Call(context.Background(), updMCP, nil); err != nil || res.IsError {
			t.Fatalf("toolUpdateMCP partial: err=%v res=%+v", err, res)
		}
		servers2, err := pg.ListMCP()
		if err != nil {
			t.Fatal(err)
		}
		var after *db.MCPServer
		for _, srv := range servers2 {
			if srv.ID == mcpID {
				after = srv
				break
			}
		}
		if after == nil {
			t.Fatal("updated MCP missing")
		}
		if after.Name != mcpName+"-renamed" || after.Transport != "stdio" || after.Command != "npx" ||
			!strings.Contains(string(after.Env), "keep-me") || after.Enabled != false || after.Insecure != true {
			t.Fatalf("toolUpdateMCP clobbered omitted fields: %+v env=%s args=%s", after, string(after.Env), string(after.Args))
		}

		// Missing MCP id must fail cleanly.
		missingMCP, _ := json.Marshal(map[string]any{"id": int64(999999999), "name": "ghost"})
		if res, _ := s.toolUpdateMCP().Call(context.Background(), missingMCP, nil); !res.IsError {
			t.Fatal("toolUpdateMCP must fail on missing id")
		}
	})
}

// =============================================================================
// B-32: execPython bounded output + process tree kill, fail-closed proxy, JSON errors
// =============================================================================

func TestF402B32CustomToolExecAndProxyFailClosed(t *testing.T) {
	s := &Server{}

	t.Run("httpProxyTransport fails closed on invalid proxy", func(t *testing.T) {
		for _, badProxy := range []string{"://bad", "ftp://127.0.0.1:21", "http://", "not-a-url"} {
			tr, err := s.httpProxyTransport(httpExec{Proxy: badProxy})
			if err == nil || tr != nil {
				t.Errorf("httpProxyTransport(%q) = (%v, %v), want (nil, error)", badProxy, tr, err)
			}
		}

		var targetHits int64
		target := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			atomic.AddInt64(&targetHits, 1)
			w.WriteHeader(200)
		}))
		defer target.Close()

		execRaw, _ := json.Marshal(map[string]any{
			"method": "GET",
			"url":    target.URL,
			"proxy":  "ftp://invalid-proxy:21",
		})
		res, err := s.runHTTPTool(context.Background(), execRaw, nil, nil)
		if err != nil {
			t.Fatalf("runHTTPTool err=%v", err)
		}
		if !res.IsError {
			t.Fatalf("runHTTPTool must fail closed on invalid proxy, got %+v", res)
		}
		if atomic.LoadInt64(&targetHits) != 0 {
			t.Fatalf("runHTTPTool sent request directly despite invalid proxy (fail-open)")
		}
	})

	t.Run("execRaw json.Unmarshal errors returned across command/script/http", func(t *testing.T) {
		badExec := json.RawMessage(`{"command": 123`)
		if res, _ := s.runCommandTool(context.Background(), badExec, nil, nil); !res.IsError {
			t.Fatal("runCommandTool ignored malformed execRaw")
		}
		if res, _ := s.runScriptTool(context.Background(), "k", badExec, nil, nil); !res.IsError {
			t.Fatal("runScriptTool ignored malformed execRaw")
		}
		if res, _ := s.runHTTPTool(context.Background(), badExec, nil, nil); !res.IsError {
			t.Fatal("runHTTPTool ignored malformed execRaw")
		}
	})

	t.Run("execPython caps output and kills orphan child tree on timeout", func(t *testing.T) {
		interp, err := exec.LookPath("python3")
		if err != nil {
			interp, err = exec.LookPath("python")
			if err != nil {
				t.Skip("python unavailable")
			}
		}
		if exec.Command(interp, "-c", "pass").Run() != nil {
			t.Skipf("python at %s is not runnable", interp)
		}

		// 1) Bounded output cap.
		origCap := maxPythonToolOutputBytes
		maxPythonToolOutputBytes = 16 << 10 // 16 KiB for fast test
		t.Cleanup(func() { maxPythonToolOutputBytes = origCap })

		out, err := execPython(context.Background(), interp, "cap", `print("A" * 200000)`, nil, t.TempDir(), nil, 10*time.Second)
		if err != nil {
			t.Fatalf("execPython cap: %v", err)
		}
		if len(out) > (16<<10)+256 {
			t.Fatalf("execPython output not capped: len=%d", len(out))
		}
		if !strings.Contains(out, "截断") {
			t.Fatalf("expected truncation notice in output, tail=%q", out[max(0, len(out)-80):])
		}

		// 2) Child process inheriting stdout pipe must not hang execPython past timeout.
		code := `import subprocess, sys, time
subprocess.Popen([sys.executable, "-c", "import time; time.sleep(30)"])
time.sleep(30)
`
		start := time.Now()
		timeoutOut, err := execPython(context.Background(), interp, "tree", code, nil, t.TempDir(), nil, 500*time.Millisecond)
		elapsed := time.Since(start)
		if err != nil {
			t.Fatalf("execPython timeout: %v", err)
		}
		if elapsed > 6*time.Second {
			t.Fatalf("execPython hung waiting on grandchild process: elapsed=%v", elapsed)
		}
		if !strings.Contains(timeoutOut, "超时终止") {
			t.Fatalf("expected timeout notice, got %q", timeoutOut)
		}
	})
}
