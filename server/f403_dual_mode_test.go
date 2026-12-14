package server

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/Autumn-27/artex/agent"
	"github.com/Autumn-27/artex/db"
	"github.com/Autumn-27/artex/stall"
)

func TestF403DeliverableArtifactPathSanitization(t *testing.T) {
	valid := map[string]string{
		"":                        "",
		"   ":                     "",
		"reports/summary.md":      "reports/summary.md",
		"./nested/sub/result.csv": "nested/sub/result.csv",
		`dir\sub\artifact.txt`:    "dir/sub/artifact.txt",
	}
	for in, want := range valid {
		got, err := sanitizeDeliverableArtifactPath(in)
		if err != nil {
			t.Fatalf("sanitizeDeliverableArtifactPath(%q) unexpected error: %v", in, err)
		}
		if got != want {
			t.Fatalf("sanitizeDeliverableArtifactPath(%q) = %q, want %q", in, got, want)
		}
	}

	invalid := []string{
		"../escape.md",
		"a/../../etc/passwd",
		"/etc/passwd",
		`\windows\system32\drivers\etc\hosts`,
		`C:\secret.txt`,
		"C:relative.txt",
		"ok\x00evil.txt",
		".",
		"..",
	}
	for _, in := range invalid {
		if got, err := sanitizeDeliverableArtifactPath(in); err == nil {
			t.Fatalf("sanitizeDeliverableArtifactPath(%q) expected error, got %q", in, got)
		}
	}
}

func TestF403DeliverableArtifactExistsSymlinkConfinement(t *testing.T) {
	root := t.TempDir()
	taskDir := filepath.Join(root, "tasks", "42")
	reportDir := filepath.Join(taskDir, "reports")
	if err := os.MkdirAll(reportDir, 0o755); err != nil {
		t.Fatal(err)
	}
	outFile := filepath.Join(reportDir, "summary.md")
	if err := os.WriteFile(outFile, []byte("# ok"), 0o644); err != nil {
		t.Fatal(err)
	}
	outsideFile := filepath.Join(root, "outside.txt")
	if err := os.WriteFile(outsideFile, []byte("secret"), 0o644); err != nil {
		t.Fatal(err)
	}

	s := &Server{m: &Manager{dir: root}}

	if !s.deliverableArtifactExists(42, "reports/summary.md") {
		t.Fatal("expected existing task workspace artifact to return true")
	}
	if s.deliverableArtifactExists(42, "reports/missing.md") {
		t.Fatal("expected missing artifact to return false")
	}
	if s.deliverableArtifactExists(42, "reports") {
		t.Fatal("expected directory path to return false")
	}
	if s.deliverableArtifactExists(42, "../outside.txt") {
		t.Fatal("expected traversal path to return false")
	}
	// If the OS allows unprivileged symlink creation, verify symlink escape is refused.
	linkPath := filepath.Join(taskDir, "escape.txt")
	if err := os.Symlink(outsideFile, linkPath); err == nil {
		if s.deliverableArtifactExists(42, "escape.txt") {
			t.Fatal("expected symlink pointing outside task workspace to return false")
		}
	}
}

func TestF403TaskDTOCarriesModeAndDefaultsSecurity(t *testing.T) {
	legacy := &Task{ID: "1", ExpID: 10, Description: "legacy", Goal: "g", CreatedAt: time.Now().Unix()}
	dtoLegacy := taskDTO(legacy, "running")
	if dtoLegacy.Mode != db.TaskModeSecurity {
		t.Fatalf("empty task mode normalized to %q, want %q", dtoLegacy.Mode, db.TaskModeSecurity)
	}

	gen := &Task{ID: "2", ExpID: 11, Mode: db.TaskModeGeneral, Description: "research", Goal: "g", CreatedAt: time.Now().Unix()}
	dtoGen := taskDTO(gen, "running")
	if dtoGen.Mode != db.TaskModeGeneral {
		t.Fatalf("general task mode = %q, want %q", dtoGen.Mode, db.TaskModeGeneral)
	}
}

func TestF403ModeValidationRejectsInvalidValues(t *testing.T) {
	s := &Server{
		m: &Manager{dir: t.TempDir(), tasks: map[string]*Task{}},
	}

	// 1. POST /api/tasks with invalid mode -> 400
	req := httptest.NewRequest(http.MethodPost, "/api/tasks", bytes.NewBufferString(`{"description":"d","goal":"g","mode":"bogus"}`))
	rec := httptest.NewRecorder()
	s.createTask(rec, req)
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("createTask invalid mode: status = %d body=%s, want 400", rec.Code, rec.Body.String())
	}

	// 2. PUT /api/settings with invalid default_task_mode -> 400
	req = httptest.NewRequest(http.MethodPut, "/api/settings", bytes.NewBufferString(`{"default_task_mode":"invalid_mode"}`))
	rec = httptest.NewRecorder()
	s.putSettings(rec, req)
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("putSettings invalid default_task_mode: status = %d body=%s, want 400", rec.Code, rec.Body.String())
	}

	// 3. Deliverable filter validation
	req = httptest.NewRequest(http.MethodGet, "/api/deliverables?kind=not_a_kind", nil)
	if _, _, _, err := parseDeliverableFilterParams(req); err == nil {
		t.Fatal("expected invalid deliverable kind filter to return error")
	}
	req = httptest.NewRequest(http.MethodGet, "/api/deliverables?status=not_a_status", nil)
	if _, _, _, err := parseDeliverableFilterParams(req); err == nil {
		t.Fatal("expected invalid deliverable status filter to return error")
	}
	req = httptest.NewRequest(http.MethodGet, "/api/deliverables?kind=REPORT&status=VERIFIED&q=hello", nil)
	kind, status, q, err := parseDeliverableFilterParams(req)
	if err != nil || kind != db.DeliverableKindReport || status != db.DeliverableStatusVerified || q != "hello" {
		t.Fatalf("unexpected filter parse result: kind=%q status=%q q=%q err=%v", kind, status, q, err)
	}
}

func TestF403GetReportRoutesGeneralMode(t *testing.T) {
	genTask := &Task{
		ID:          "7",
		ExpID:       70,
		Mode:        db.TaskModeGeneral,
		Name:        "技术选型调研",
		Description: "技术选型调研任务",
		Goal:        "对比 3 套数据库方案并产出选型报告",
	}
	m := &Manager{
		dir:    t.TempDir(),
		tasks:  map[string]*Task{"7": genTask},
		active: "7",
	}
	s := &Server{m: m}

	req := httptest.NewRequest(http.MethodGet, "/api/report?task=7", nil)
	rec := httptest.NewRecorder()
	s.getReport(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("getReport general mode status = %d body=%s, want 200", rec.Code, rec.Body.String())
	}
	if ct := rec.Header().Get("Content-Type"); !strings.Contains(ct, "text/markdown") {
		t.Fatalf("unexpected Content-Type: %q", ct)
	}
	body := rec.Body.String()
	if !strings.Contains(body, "# 任务执行总结报告 — 技术选型调研") {
		t.Fatalf("expected GeneralMarkdown heading, got:\n%s", body)
	}
	if strings.Contains(body, "渗透测试报告") {
		t.Fatalf("general mode report must not emit security heading, got:\n%s", body)
	}
}

func TestF403EngineObserveStallRoutesByMode(t *testing.T) {
	var logs []string
	g := stall.New(10, func(format string, args ...any) {
		logs = append(logs, format)
	})
	e := &Engine{stallGate: g}

	for i := 0; i < 25; i++ {
		e.observeStall("gen-7", db.TaskModeGeneral, "done", agent.WriteCounts{Deliverables: 1})
	}
	snap := g.TaskSnapshot("gen-7")
	if snap.Completed != 25 || snap.Done != 25 || snap.Findings != 0 {
		t.Fatalf("unexpected general stall snapshot: %+v", snap)
	}
	for _, line := range logs {
		if strings.Contains(line, "[WARN]") || strings.Contains(line, "[ALERT]") {
			t.Fatalf("general mode task must never emit security stall WARN/ALERT: %q", line)
		}
	}

	e.observeStall("sec-8", db.TaskModeSecurity, "done", agent.WriteCounts{Findings: 2})
	secSnap := g.TaskSnapshot("sec-8")
	if secSnap.Completed != 1 || secSnap.Findings != 2 {
		t.Fatalf("unexpected security stall snapshot: %+v", secSnap)
	}
}

func TestF403BuildTaskAgentBundleRoutesKeysByMode(t *testing.T) {
	dir := t.TempDir()
	m := &Manager{dir: dir, tasks: map[string]*Task{}}
	e := NewEngine(m)
	s := &Server{
		ctx:        context.Background(),
		m:          m,
		engine:     e,
		taskAgents: map[string]*taskAgentBundle{},
	}

	genBundle := s.buildTaskAgentBundle(&Task{ID: "7", Mode: db.TaskModeGeneral})
	if genBundle.runtime.agentKey != "general_goals" ||
		genBundle.plannerRuntime.agentKey != "general_planner" ||
		genBundle.workerRuntime.agentKey != "general_worker" ||
		genBundle.mainRuntime.agentKey != "general_mainagent" {
		t.Fatalf("general bundle agentKeys mismatch: goals=%q planner=%q worker=%q main=%q",
			genBundle.runtime.agentKey, genBundle.plannerRuntime.agentKey,
			genBundle.workerRuntime.agentKey, genBundle.mainRuntime.agentKey)
	}

	secBundle := s.buildTaskAgentBundle(&Task{ID: "8", Mode: db.TaskModeSecurity})
	if secBundle.runtime.agentKey != "goals" ||
		secBundle.plannerRuntime.agentKey != "planner" ||
		secBundle.workerRuntime.agentKey != "worker" ||
		secBundle.mainRuntime.agentKey != "mainagent" {
		t.Fatalf("security bundle agentKeys mismatch: goals=%q planner=%q worker=%q main=%q",
			secBundle.runtime.agentKey, secBundle.plannerRuntime.agentKey,
			secBundle.workerRuntime.agentKey, secBundle.mainRuntime.agentKey)
	}
}

func TestF403DeliverablesRESTHandlersAndDualModeLivePG(t *testing.T) {
	dir := t.TempDir()
	m, err := NewManager(dir, "")
	if err != nil {
		f169DBUnavailable(t, err)
	}
	t.Cleanup(func() { m.Close() })

	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	s, err := NewE(ctx, m, dir, dir, dir)
	if err != nil {
		t.Fatalf("NewE: %v", err)
	}

	// Verify settings default_task_mode round-trip.
	origMode := m.DefaultTaskMode()
	t.Cleanup(func() { _ = m.SetDefaultTaskMode(origMode) })
	rec := httptest.NewRecorder()
	s.putSettings(rec, httptest.NewRequest(http.MethodPut, "/api/settings", bytes.NewBufferString(`{"default_task_mode":"general"}`)))
	if rec.Code != http.StatusOK {
		t.Fatalf("putSettings default_task_mode=general: %d %s", rec.Code, rec.Body.String())
	}
	if got := s.settingsPayload()["default_task_mode"]; got != db.TaskModeGeneral {
		t.Fatalf("settingsPayload default_task_mode = %v, want general", got)
	}

	// Create a General Work Mode task referencing a .edu research URL:
	// must NOT be rejected by the pentest AssetGateRules blacklist.
	createBody := `{"mode":"general","name":"F403 通用调研","description":"调研 https://arxiv.edu/abs/2601.00001","goal":"输出选型对比报告","coverage_enabled":true}`
	rec = httptest.NewRecorder()
	s.createTask(rec, httptest.NewRequest(http.MethodPost, "/api/tasks", bytes.NewBufferString(createBody)))
	if rec.Code != http.StatusCreated {
		t.Fatalf("createTask general mode with .edu URL failed: %d %s", rec.Code, rec.Body.String())
	}
	var created TaskDTO
	if err := json.Unmarshal(rec.Body.Bytes(), &created); err != nil {
		t.Fatalf("decode created task: %v", err)
	}
	t.Cleanup(func() {
		_, _ = m.DeleteTask(created.ID, DeleteTaskOptions{})
	})
	if created.Mode != db.TaskModeGeneral {
		t.Fatalf("created.Mode = %q, want general", created.Mode)
	}
	if created.CoverageEnabled {
		t.Fatalf("general mode task must force coverage_enabled=false")
	}

	// Create an artifact file in the task workspace and POST a deliverable.
	artifactFile := filepath.Join(dir, "tasks", created.ID, "reports", "summary.md")
	if err := os.MkdirAll(filepath.Dir(artifactFile), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(artifactFile, []byte("# 调研报告\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	mux := http.NewServeMux()
	s.registerDeliverables(mux)

	// Path traversal must return 400.
	rec = httptest.NewRecorder()
	mux.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/api/tasks/"+created.ID+"/deliverables",
		bytes.NewBufferString(`{"title":"bad","artifact_path":"../escape.md"}`)))
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("traversal artifact_path status = %d, want 400", rec.Code)
	}

	// Valid POST -> 201.
	rec = httptest.NewRecorder()
	mux.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/api/tasks/"+created.ID+"/deliverables",
		bytes.NewBufferString(`{"kind":"report","title":"选型对比报告","summary":"对比摘要","content_md":"## 结论\n方案 B","artifact_path":"reports/summary.md","status":"final"}`)))
	if rec.Code != http.StatusCreated {
		t.Fatalf("POST deliverable status = %d body=%s, want 201", rec.Code, rec.Body.String())
	}
	var dDTO DeliverableDTO
	if err := json.Unmarshal(rec.Body.Bytes(), &dDTO); err != nil {
		t.Fatalf("decode deliverable: %v", err)
	}
	if dDTO.ArtifactExists == nil || !*dDTO.ArtifactExists {
		t.Fatalf("expected artifact_exists=true, got %v", dDTO.ArtifactExists)
	}

	// GET /api/deliverables/{id}
	rec = httptest.NewRecorder()
	mux.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/api/deliverables/"+i64s(dDTO.ID), nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("GET deliverable status = %d body=%s", rec.Code, rec.Body.String())
	}

	// PATCH /api/deliverables/{id}
	rec = httptest.NewRecorder()
	mux.ServeHTTP(rec, httptest.NewRequest(http.MethodPatch, "/api/deliverables/"+i64s(dDTO.ID),
		bytes.NewBufferString(`{"status":"verified"}`)))
	if rec.Code != http.StatusOK {
		t.Fatalf("PATCH deliverable status = %d body=%s", rec.Code, rec.Body.String())
	}

	// GET /api/report?task=<id>
	rec = httptest.NewRecorder()
	s.getReport(rec, httptest.NewRequest(http.MethodGet, "/api/report?task="+created.ID, nil))
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), "选型对比报告") {
		t.Fatalf("GET general report status=%d body=%s", rec.Code, rec.Body.String())
	}

	// DELETE /api/deliverables/{id}
	rec = httptest.NewRecorder()
	mux.ServeHTTP(rec, httptest.NewRequest(http.MethodDelete, "/api/deliverables/"+i64s(dDTO.ID), nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("DELETE deliverable status = %d body=%s", rec.Code, rec.Body.String())
	}
}
