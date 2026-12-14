package server

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/Autumn-27/artex/agent"
	"github.com/Autumn-27/artex/db"
	"github.com/Autumn-27/artex/intercept"
)

// TestF404RoutesRequireAuth verifies every newly registered F404 route rejects
// unauthenticated requests with 401 before touching any handler state.
func TestF404RoutesRequireAuth(t *testing.T) {
	s := &Server{jwtKey: []byte("f404-auth-probe-key-0123456789ab")}
	h := s.Handler()

	routes := []struct {
		method string
		path   string
	}{
		{http.MethodGet, "/api/prompts/overview"},
		{http.MethodPost, "/api/agents/general_planner/prompt/rollback"},
		{http.MethodPost, "/api/prompts/judge/reset"},
		{http.MethodGet, "/api/prompts/export"},
		{http.MethodPost, "/api/prompts/import"},
		{http.MethodGet, "/api/prompt-templates"},
		{http.MethodPost, "/api/prompt-templates"},
		{http.MethodGet, "/api/prompt-templates/1"},
		{http.MethodPatch, "/api/prompt-templates/1"},
		{http.MethodPut, "/api/prompt-templates/1"},
		{http.MethodDelete, "/api/prompt-templates/1"},
		{http.MethodPost, "/api/prompt-templates/1/duplicate"},
		{http.MethodPost, "/api/prompt-templates/1/reset"},
	}

	for _, rt := range routes {
		req := httptest.NewRequest(rt.method, rt.path, strings.NewReader(`{}`))
		req.Header.Set("Content-Type", "application/json")
		rec := httptest.NewRecorder()
		func() {
			defer func() {
				if p := recover(); p != nil {
					t.Fatalf("AUTH BYPASS: %s %s panicked inside handler without token: %v", rt.method, rt.path, p)
				}
			}()
			h.ServeHTTP(rec, req)
		}()
		if rec.Code != http.StatusUnauthorized {
			t.Errorf("%s %s without token = %d (body=%q), want 401", rt.method, rt.path, rec.Code, rec.Body.String())
		}
	}
}

// TestF404PromptMgmtPureHelpersAndErrorMapping covers pure validation, normalization,
// body-cap decoding, nil-safety, and F121 non-leaking error mapping without PG.
func TestF404PromptMgmtPureHelpersAndErrorMapping(t *testing.T) {
	// 1. Mode query validation
	for raw, want := range map[string]string{
		"":         "all",
		"all":      "all",
		"ALL":      "all",
		"general":  db.TaskModeGeneral,
		"GENERAL":  db.TaskModeGeneral,
		"security": db.TaskModeSecurity,
	} {
		got, ok := parsePromptModeQuery(raw)
		if !ok || got != want {
			t.Fatalf("parsePromptModeQuery(%q) = (%q,%v), want (%q,true)", raw, got, ok, want)
		}
	}
	for _, bad := range []string{"shared", "invalid", "pentest", "both"} {
		if got, ok := parsePromptModeQuery(bad); ok {
			t.Fatalf("parsePromptModeQuery(%q) = (%q,true), want invalid", bad, got)
		}
	}

	// 2. Category & tags normalization
	if c, err := normalizePromptTemplateCategory(""); err != nil || c != "custom" {
		t.Fatalf("empty category = (%q,%v), want (custom,nil)", c, err)
	}
	if c, err := normalizePromptTemplateCategory(" Code_Audit "); err != nil || c != "code_audit" {
		t.Fatalf("Code_Audit = (%q,%v), want (code_audit,nil)", c, err)
	}
	for _, badCat := range []string{"1invalid", "has space", "bad/slash", strings.Repeat("a", db.MaxPromptTemplateCategoryRunes+1)} {
		if _, err := normalizePromptTemplateCategory(badCat); err == nil {
			t.Fatalf("expected invalid category error for %q", badCat)
		}
	}
	tags, err := normalizePromptTemplateTags([]string{"  Web ", "web", "", "API\x00", "api"})
	if err != nil || !slices.Equal(tags, []string{"Web", "API"}) {
		t.Fatalf("normalizePromptTemplateTags = (%v,%v), want ([Web API],nil)", tags, err)
	}
	tooMany := make([]string, db.MaxPromptTemplateTags+1)
	for i := range tooMany {
		tooMany[i] = fmt.Sprintf("tag%d", i)
	}
	if _, err := normalizePromptTemplateTags(tooMany); err == nil {
		t.Fatal("expected error when tag count exceeds limit")
	}

	// 3. Builtin template diff helper
	seeds := db.BuiltinPromptTemplates()
	if len(seeds) < 11 {
		t.Fatalf("expected >= 11 builtin prompt template seeds, got %d", len(seeds))
	}
	s0 := seeds[0]
	unmodified := &db.PromptTemplate{
		Slug:        s0.Slug,
		Mode:        s0.Mode,
		Category:    s0.Category,
		Name:        s0.Name,
		Description: s0.Description,
		Content:     s0.Content,
		GoalHint:    s0.GoalHint,
		Tags:        slices.Clone(s0.Tags),
		IsBuiltin:   true,
	}
	if builtinPromptTemplateModified(unmodified, s0, true) {
		t.Fatal("unmodified builtin template reported as modified")
	}
	modified := *unmodified
	modified.GoalHint = s0.GoalHint + " (edited)"
	if !builtinPromptTemplateModified(&modified, s0, true) {
		t.Fatal("modified builtin template not detected")
	}

	// 4. Request body cap enforcement on decodePromptTemplateRequest -> 413
	oversized := `{"mode":"general","name":"big","content":"` + strings.Repeat("x", maxPromptTemplateBodyBytes+1024) + `"}`
	rec := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodPost, "/api/prompt-templates", strings.NewReader(oversized))
	var parsed promptTemplateRequest
	if _, ok := decodePromptTemplateRequest(rec, req, &parsed); ok {
		t.Fatal("expected decodePromptTemplateRequest to reject oversized body")
	}
	if rec.Code != http.StatusRequestEntityTooLarge {
		t.Fatalf("oversized prompt template decode status = %d, want 413", rec.Code)
	}

	// 5. F121 non-leaking error mapping in writePromptTemplateErr
	cases := []struct {
		name     string
		err      error
		wantCode int
		noLeak   string
	}{
		{"invalid", fmt.Errorf("%w: bad name", db.ErrPromptTemplateInvalid), http.StatusBadRequest, ""},
		{"conflict", db.ErrPromptTemplateNameConflict, http.StatusConflict, ""},
		{"not found", db.ErrPromptTemplateNotFound, http.StatusNotFound, ""},
		{"builtin delete", db.ErrPromptTemplateBuiltin, http.StatusBadRequest, ""},
		{"driver leak hidden", errors.New(`pq: relation "prompt_templates" violates constraint (SQLSTATE 23514)`), http.StatusInternalServerError, "SQLSTATE"},
	}
	for _, tc := range cases {
		w := httptest.NewRecorder()
		writePromptTemplateErr(w, tc.err)
		if w.Code != tc.wantCode {
			t.Errorf("%s: status = %d, want %d (body=%s)", tc.name, w.Code, tc.wantCode, w.Body.String())
		}
		if tc.noLeak != "" && strings.Contains(w.Body.String(), tc.noLeak) {
			t.Errorf("%s: leaked internal token %q in body=%s", tc.name, tc.noLeak, w.Body.String())
		}
	}

	// 6. Nil-safe judge config and 503 when interceptor is uninitialized
	bare := &Server{}
	cfg := bare.safeJudgeConfig()
	if cfg.Prompt != intercept.DefaultJudgePrompt {
		t.Fatal("safeJudgeConfig on nil Server did not fall back to DefaultJudgePrompt")
	}
	w := httptest.NewRecorder()
	bare.pgResetJudgePrompt(w, httptest.NewRequest(http.MethodPost, "/api/prompts/judge/reset", nil))
	if w.Code != http.StatusServiceUnavailable {
		t.Fatalf("pgResetJudgePrompt with nil manager = %d, want 503", w.Code)
	}
}

func setupF404HTTPServer(t *testing.T) (*Server, http.Handler, string) {
	t.Helper()
	dsn, _, err := db.DSN()
	if err != nil {
		f169DBUnavailable(t, err)
	}
	pg, err := db.Open(dsn)
	if err != nil {
		f169DBUnavailable(t, err)
	}
	t.Cleanup(func() { _ = pg.Close() })
	m := &Manager{
		pg:          pg,
		interceptor: intercept.New(pg),
		dir:         t.TempDir(),
		tasks:       map[string]*Task{},
	}
	s := &Server{
		ctx:    context.Background(),
		m:      m,
		jwtKey: []byte("f404-http-test-jwt-key-012345678"),
	}
	seedPrompts(pg)
	_ = s.seedFindingRetester()
	token, err := signJWT(s.jwtKey)
	if err != nil {
		t.Fatal(err)
	}
	return s, s.Handler(), token
}

// snapshotAgentPromptForCleanup records an agent's current_prompt_id and max
// agent_prompts.id so t.Cleanup restores the exact pre-test state without
// leaving extra prompt versions behind in a shared test database.
func snapshotAgentPromptForCleanup(t *testing.T, pg *db.DB, agentID int64) {
	t.Helper()
	var origPromptID *int64
	if err := pg.QueryRow(`SELECT current_prompt_id FROM agents WHERE id=$1`, agentID).Scan(&origPromptID); err != nil {
		t.Fatalf("snapshot current_prompt_id for agent %d: %v", agentID, err)
	}
	var maxID int64
	if err := pg.QueryRow(`SELECT COALESCE(MAX(id), 0) FROM agent_prompts WHERE agent_id=$1`, agentID).Scan(&maxID); err != nil {
		t.Fatalf("snapshot max prompt id for agent %d: %v", agentID, err)
	}
	t.Cleanup(func() {
		_, _ = pg.Exec(`UPDATE agents SET current_prompt_id=$1 WHERE id=$2`, origPromptID, agentID)
		_, _ = pg.Exec(`DELETE FROM agent_prompts WHERE agent_id=$1 AND id>$2`, agentID, maxID)
		pg.InvalidateAgentCache()
	})
}

func f404DoJSON(t *testing.T, h http.Handler, token, method, path string, body any) (int, []byte, http.Header) {
	t.Helper()
	var reader *bytes.Reader
	switch v := body.(type) {
	case nil:
		reader = bytes.NewReader(nil)
	case string:
		reader = bytes.NewReader([]byte(v))
	case []byte:
		reader = bytes.NewReader(v)
	default:
		data, err := json.Marshal(v)
		if err != nil {
			t.Fatalf("marshal %s %s: %v", method, path, err)
		}
		reader = bytes.NewReader(data)
	}
	req := httptest.NewRequest(method, path, reader)
	req.Header.Set("Authorization", "Bearer "+token)
	req.Header.Set("Content-Type", "application/json")
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	return rec.Code, rec.Body.Bytes(), rec.Header()
}

// TestF404OverviewAndModeIsolationHTTP verifies GET /api/prompts/overview mode
// filtering, counts, zero-N+1 state summary, and shared custom agent visibility.
func TestF404OverviewAndModeIsolationHTTP(t *testing.T) {
	s, h, token := setupF404HTTPServer(t)

	// Invalid mode -> 400
	code, _, _ := f404DoJSON(t, h, token, http.MethodGet, "/api/prompts/overview?mode=bogus", nil)
	if code != http.StatusBadRequest {
		t.Fatalf("overview invalid mode = %d, want 400", code)
	}

	// Create a temporary shared custom agent to verify shared visibility in both modes.
	customKey := fmt.Sprintf("f404_custom_%d", time.Now().UnixNano()%1000000)
	code, raw, _ := f404DoJSON(t, h, token, http.MethodPost, "/api/agents", map[string]any{
		"key": customKey, "name": "F404 自定义助手", "description": "test shared custom agent",
	})
	if code != http.StatusOK {
		t.Fatalf("create custom agent = %d body=%s", code, string(raw))
	}
	t.Cleanup(func() { _ = s.m.pg.DeleteAgent(customKey) })

	// 1. All mode
	code, raw, _ = f404DoJSON(t, h, token, http.MethodGet, "/api/prompts/overview?mode=all", nil)
	if code != http.StatusOK {
		t.Fatalf("overview all = %d body=%s", code, string(raw))
	}
	var ovAll promptsOverviewResponse
	if err := json.Unmarshal(raw, &ovAll); err != nil {
		t.Fatal(err)
	}
	if ovAll.Mode != "all" {
		t.Fatalf("overview mode = %q, want all", ovAll.Mode)
	}
	if ovAll.Counts.GeneralAgents < 5 || ovAll.Counts.SecurityAgents < 8 || ovAll.Counts.SharedAgents < 1 {
		t.Fatalf("unexpected agent counts: %+v", ovAll.Counts)
	}
	if ovAll.Counts.GeneralTemplates < 6 || ovAll.Counts.SecurityTemplates < 5 {
		t.Fatalf("unexpected template counts: %+v", ovAll.Counts)
	}
	if ovAll.Judge.DefaultPrompt != intercept.DefaultJudgePrompt {
		t.Fatal("overview judge default_prompt mismatch")
	}

	// 2. General mode: must contain general_* + shared custom, ZERO security builtins.
	code, raw, _ = f404DoJSON(t, h, token, http.MethodGet, "/api/prompts/overview?mode=general", nil)
	if code != http.StatusOK {
		t.Fatalf("overview general = %d body=%s", code, string(raw))
	}
	var ovGen promptsOverviewResponse
	if err := json.Unmarshal(raw, &ovGen); err != nil {
		t.Fatal(err)
	}
	foundGenPlanner := false
	foundCustom := false
	for _, a := range ovGen.Agents {
		if a.Mode == agent.PromptModeSecurity {
			t.Fatalf("security agent %q leaked into general overview", a.Key)
		}
		if a.Key == "general_planner" {
			foundGenPlanner = true
			if !a.HasDefault || !a.TaskTimeoutWrapupSupported {
				t.Fatalf("general_planner metadata wrong: %+v", a)
			}
		}
		if a.Key == customKey {
			foundCustom = true
			if a.Mode != agent.PromptModeShared || a.Category != agent.PromptCategoryCustom || a.HasDefault {
				t.Fatalf("custom agent metadata wrong: %+v", a)
			}
		}
	}
	if !foundGenPlanner || !foundCustom {
		t.Fatalf("general overview missing expected agents: genPlanner=%v custom=%v", foundGenPlanner, foundCustom)
	}

	// 3. Security mode: must contain security builtins + shared custom, ZERO general_* builtins.
	code, raw, _ = f404DoJSON(t, h, token, http.MethodGet, "/api/prompts/overview?mode=security", nil)
	if code != http.StatusOK {
		t.Fatalf("overview security = %d body=%s", code, string(raw))
	}
	var ovSec promptsOverviewResponse
	if err := json.Unmarshal(raw, &ovSec); err != nil {
		t.Fatal(err)
	}
	foundSecWorker := false
	foundCustomSec := false
	for _, a := range ovSec.Agents {
		if a.Mode == agent.PromptModeGeneral {
			t.Fatalf("general agent %q leaked into security overview", a.Key)
		}
		if a.Key == "worker" {
			foundSecWorker = true
		}
		if a.Key == customKey {
			foundCustomSec = true
		}
	}
	if !foundSecWorker || !foundCustomSec {
		t.Fatalf("security overview missing expected agents: worker=%v custom=%v", foundSecWorker, foundCustomSec)
	}
}

// TestF404AgentDetailPreviewResetAndRollbackHTTP verifies additive pgGetAgent /
// pgPreviewPrompt / pgResetPrompt upgrades and append-only rollback + F123 cache invalidation.
func TestF404AgentDetailPreviewResetAndRollbackHTTP(t *testing.T) {
	s, h, token := setupF404HTTPServer(t)

	// Capture original general_planner prompt so cleanup leaves DB clean.
	ag, err := s.m.pg.GetAgentByKey("general_planner")
	if err != nil || ag == nil {
		t.Fatalf("load general_planner: agent=%v err=%v", ag, err)
	}
	origPrompt, err := s.m.pg.CurrentPrompt(ag.ID)
	if err != nil {
		t.Fatal(err)
	}
	origVers, err := s.m.pg.ListPromptVersions(ag.ID)
	if err != nil || len(origVers) == 0 {
		t.Fatalf("list initial versions: len=%d err=%v", len(origVers), err)
	}
	baseVer := origVers[0].Version
	snapshotAgentPromptForCleanup(t, s.m.pg, ag.ID)

	// 1. GET /api/agents/general_planner includes additive F404 fields + legacy fields.
	code, raw, _ := f404DoJSON(t, h, token, http.MethodGet, "/api/agents/general_planner", nil)
	if code != http.StatusOK {
		t.Fatalf("get agent = %d body=%s", code, string(raw))
	}
	var detail map[string]any
	if err := json.Unmarshal(raw, &detail); err != nil {
		t.Fatal(err)
	}
	if detail["mode"] != agent.PromptModeGeneral || detail["category"] != agent.PromptCategoryOrchestration {
		t.Fatalf("unexpected agent detail mode/category: %v / %v", detail["mode"], detail["category"])
	}
	if detail["has_default"] != true || strings.TrimSpace(fmt.Sprint(detail["default_prompt"])) == "" {
		t.Fatalf("expected non-empty default_prompt on general_planner")
	}
	codeTail, _ := detail["code_tail"].(string)
	if codeTail == "" || codeTail != agent.CodeTailForAgent("general_planner", s.promptCodeTailOpts()) {
		t.Fatalf("agent detail code_tail mismatch: got len=%d", len(codeTail))
	}
	if detail["agent"] == nil || detail["wrapup_default"] == nil {
		t.Fatalf("legacy /api/agents/{key} fields missing: %v", detail)
	}

	// 2. POST /api/agents/general_planner/prompt/preview returns rendered, code_tail, full_preview, referenced_vars.
	code, raw, _ = f404DoJSON(t, h, token, http.MethodPost, "/api/agents/general_planner/prompt/preview", map[string]any{
		"template": "目标: {{.Goal}} | 时间: {{.Now}}",
		"sample":   map[string]string{"Goal": "交付单元测试", "Now": "2026-12-14 12:00:00"},
	})
	if code != http.StatusOK {
		t.Fatalf("preview valid = %d body=%s", code, string(raw))
	}
	var prev struct {
		Rendered       string   `json:"rendered"`
		CodeTail       string   `json:"code_tail"`
		FullPreview    string   `json:"full_preview"`
		ReferencedVars []string `json:"referenced_vars"`
		Error          string   `json:"error"`
	}
	if err := json.Unmarshal(raw, &prev); err != nil {
		t.Fatal(err)
	}
	if prev.Error != "" || prev.Rendered != "目标: 交付单元测试 | 时间: 2026-12-14 12:00:00" {
		t.Fatalf("unexpected preview output: %+v", prev)
	}
	if prev.CodeTail != codeTail || !strings.Contains(prev.FullPreview, prev.Rendered) || !strings.Contains(prev.FullPreview, codeTail) {
		t.Fatalf("full_preview missing rendered or code_tail: %+v", prev)
	}
	if !slices.Contains(prev.ReferencedVars, "Goal") || !slices.Contains(prev.ReferencedVars, "Now") {
		t.Fatalf("referenced_vars missing Goal/Now: %v", prev.ReferencedVars)
	}

	// Preview with invalid variable still returns 200 with error, code_tail, and empty referenced_vars array.
	code, raw, _ = f404DoJSON(t, h, token, http.MethodPost, "/api/agents/general_planner/prompt/preview", map[string]any{
		"template": "Bad {{.DefinitelyMissingVar}}",
	})
	if code != http.StatusOK {
		t.Fatalf("preview error case status = %d, want 200", code)
	}
	var prevErr struct {
		Rendered       string   `json:"rendered"`
		CodeTail       string   `json:"code_tail"`
		FullPreview    string   `json:"full_preview"`
		ReferencedVars []string `json:"referenced_vars"`
		Error          string   `json:"error"`
	}
	if err := json.Unmarshal(raw, &prevErr); err != nil {
		t.Fatal(err)
	}
	if prevErr.Error == "" || prevErr.Rendered != "" || prevErr.FullPreview != "" || prevErr.CodeTail != codeTail || prevErr.ReferencedVars == nil {
		t.Fatalf("unexpected preview error payload: %+v", prevErr)
	}

	// 3. Save customized prompt -> rollback to baseVer -> verify append-only version & immediate cache invalidation.
	customText := "F404 定制通用规划提示词 {{.Goal}} {{.Now}}"
	code, raw, _ = f404DoJSON(t, h, token, http.MethodPut, "/api/agents/general_planner/prompt", map[string]any{
		"template": customText,
		"note":     "f404 customize",
	})
	if code != http.StatusOK {
		t.Fatalf("save prompt = %d body=%s", code, string(raw))
	}
	var saved struct {
		Version int `json:"version"`
	}
	_ = json.Unmarshal(raw, &saved)
	if saved.Version <= baseVer {
		t.Fatalf("expected new version > %d, got %d", baseVer, saved.Version)
	}

	// Rollback negative checks
	code, _, _ = f404DoJSON(t, h, token, http.MethodPost, "/api/agents/general_planner/prompt/rollback", map[string]any{"version": 0})
	if code != http.StatusBadRequest {
		t.Fatalf("rollback version=0 status = %d, want 400", code)
	}
	code, _, _ = f404DoJSON(t, h, token, http.MethodPost, "/api/agents/general_planner/prompt/rollback", map[string]any{"version": 999999})
	if code != http.StatusNotFound {
		t.Fatalf("rollback nonexistent version status = %d, want 404", code)
	}
	code, _, _ = f404DoJSON(t, h, token, http.MethodPost, "/api/agents/general_planner/prompt/rollback",
		`{"version":1,"pad":"`+strings.Repeat("A", maxPromptRollbackBodyBytes+1024)+`"}`)
	if code != http.StatusRequestEntityTooLarge {
		t.Fatalf("rollback oversized body status = %d, want 413", code)
	}

	// Rollback to baseVer
	code, raw, _ = f404DoJSON(t, h, token, http.MethodPost, "/api/agents/general_planner/prompt/rollback", map[string]any{"version": baseVer})
	if code != http.StatusOK {
		t.Fatalf("rollback = %d body=%s", code, string(raw))
	}
	var rb struct {
		Version        int    `json:"version"`
		RolledBackFrom int    `json:"rolled_back_from"`
		TemplateText   string `json:"template_text"`
	}
	if err := json.Unmarshal(raw, &rb); err != nil {
		t.Fatal(err)
	}
	if rb.Version <= saved.Version || rb.RolledBackFrom != baseVer || rb.TemplateText != origPrompt {
		t.Fatalf("unexpected rollback response: ver=%d from=%d matchOrig=%v", rb.Version, rb.RolledBackFrom, rb.TemplateText == origPrompt)
	}
	// Verify runtime PromptOverride immediately sees rolled-back prompt (F123 cache invalidation).
	gotLive, err := s.m.pg.CurrentPrompt(ag.ID)
	if err != nil || gotLive != origPrompt {
		t.Fatalf("post-rollback CurrentPrompt mismatch: err=%v equal=%v", err, gotLive == origPrompt)
	}

	// 4. pgResetPrompt now works for retester via DefaultPromptForAgent.
	if retester, err := s.m.pg.GetAgentByKey("retester"); err == nil && retester != nil {
		snapshotAgentPromptForCleanup(t, s.m.pg, retester.ID)
		code, raw, _ = f404DoJSON(t, h, token, http.MethodPost, "/api/agents/retester/prompt/reset", nil)
		if code != http.StatusOK {
			t.Fatalf("reset retester prompt = %d body=%s, want 200", code, string(raw))
		}
		gotRetester, _ := s.m.pg.CurrentPrompt(retester.ID)
		if gotRetester != agent.RetesterDefaultPrompt {
			t.Fatal("retester reset did not write RetesterDefaultPrompt")
		}
	}
}

// TestF404JudgeResetPreservesSettingsHTTP verifies POST /api/prompts/judge/reset
// clears ONLY the judge prompt while preserving enabled/profile/timeouts/fail actions.
func TestF404JudgeResetPreservesSettingsHTTP(t *testing.T) {
	s, h, token := setupF404HTTPServer(t)

	origCfg := s.m.interceptor.GetJudgeConfig()
	t.Cleanup(func() {
		_ = s.m.interceptor.SetJudgeConfig(origCfg)
	})

	customCfg := intercept.JudgeConfig{
		Enabled:           true,
		ProfileID:         origCfg.ProfileID,
		Prompt:            "F404 自定义安全裁判提示词，仅用于测试验证",
		TimeoutSeconds:    45,
		FailAction:        "deny",
		AskTimeoutSeconds: 180,
		AskTimeoutAction:  "allow",
	}
	if err := s.m.interceptor.SetJudgeConfig(customCfg); err != nil {
		t.Fatalf("seed custom judge config: %v", err)
	}

	// Overview should show is_customized=true before reset.
	code, raw, _ := f404DoJSON(t, h, token, http.MethodGet, "/api/prompts/overview", nil)
	if code != http.StatusOK {
		t.Fatalf("overview = %d body=%s", code, string(raw))
	}
	var ov promptsOverviewResponse
	_ = json.Unmarshal(raw, &ov)
	if !ov.Judge.IsCustomized || ov.Judge.Prompt != customCfg.Prompt {
		t.Fatalf("expected overview judge customized before reset: %+v", ov.Judge)
	}

	// Reset judge prompt
	code, raw, _ = f404DoJSON(t, h, token, http.MethodPost, "/api/prompts/judge/reset", nil)
	if code != http.StatusOK {
		t.Fatalf("judge reset = %d body=%s", code, string(raw))
	}
	var res struct {
		OK            bool   `json:"ok"`
		Prompt        string `json:"prompt"`
		DefaultPrompt string `json:"default_prompt"`
		IsCustomized  bool   `json:"is_customized"`
	}
	if err := json.Unmarshal(raw, &res); err != nil {
		t.Fatal(err)
	}
	if !res.OK || res.IsCustomized || res.Prompt != intercept.DefaultJudgePrompt || res.DefaultPrompt != intercept.DefaultJudgePrompt {
		t.Fatalf("unexpected judge reset response: %+v", res)
	}

	after := s.m.interceptor.GetJudgeConfig()
	if after.Prompt != intercept.DefaultJudgePrompt {
		t.Fatal("judge prompt was not reset to DefaultJudgePrompt")
	}
	if after.Enabled != customCfg.Enabled ||
		after.ProfileID != customCfg.ProfileID ||
		after.TimeoutSeconds != customCfg.TimeoutSeconds ||
		after.FailAction != customCfg.FailAction ||
		after.AskTimeoutSeconds != customCfg.AskTimeoutSeconds ||
		after.AskTimeoutAction != customCfg.AskTimeoutAction {
		t.Fatalf("judge reset altered non-prompt settings: got=%+v want=%+v", after, customCfg)
	}
}

// TestF404PromptTemplatesHTTPCRUDDuplicateResetAndBodyCap tests full template API lifecycle,
// mode isolation, built-in delete protection & reset, and 512 KiB body cap (413).
func TestF404PromptTemplatesHTTPCRUDDuplicateResetAndBodyCap(t *testing.T) {
	s, h, token := setupF404HTTPServer(t)

	// 1. Mode filtering & invalid mode
	code, _, _ := f404DoJSON(t, h, token, http.MethodGet, "/api/prompt-templates?mode=invalid", nil)
	if code != http.StatusBadRequest {
		t.Fatalf("list invalid mode = %d, want 400", code)
	}
	code, raw, _ := f404DoJSON(t, h, token, http.MethodGet, "/api/prompt-templates?mode=general", nil)
	if code != http.StatusOK {
		t.Fatalf("list general = %d body=%s", code, string(raw))
	}
	var genList struct {
		Templates []*db.PromptTemplate `json:"templates"`
	}
	if err := json.Unmarshal(raw, &genList); err != nil {
		t.Fatal(err)
	}
	if len(genList.Templates) < 6 {
		t.Fatalf("expected >= 6 general templates, got %d", len(genList.Templates))
	}
	var builtinGen *db.PromptTemplate
	for _, tpl := range genList.Templates {
		if tpl.Mode != db.TaskModeGeneral {
			t.Fatalf("security template %q leaked into general list", tpl.Name)
		}
		if tpl.IsBuiltin && builtinGen == nil {
			builtinGen = tpl
		}
	}
	if builtinGen == nil {
		t.Fatal("no builtin general template found")
	}

	// 2. Body cap -> 413
	code, _, _ = f404DoJSON(t, h, token, http.MethodPost, "/api/prompt-templates",
		`{"mode":"general","name":"oversized","content":"`+strings.Repeat("x", maxPromptTemplateBodyBytes+1024)+`"}`)
	if code != http.StatusRequestEntityTooLarge {
		t.Fatalf("oversized create status = %d, want 413", code)
	}

	// 3. Create requires explicit valid mode
	code, _, _ = f404DoJSON(t, h, token, http.MethodPost, "/api/prompt-templates", map[string]any{
		"name": "missing-mode", "content": "hello",
	})
	if code != http.StatusBadRequest {
		t.Fatalf("create missing mode = %d, want 400", code)
	}

	// 4. Create general + same name in security (mode isolation) + conflict in same mode
	name := fmt.Sprintf("F404 场景模板 %d", time.Now().UnixNano())
	code, raw, _ = f404DoJSON(t, h, token, http.MethodPost, "/api/prompt-templates", map[string]any{
		"mode":        "general",
		"category":    "engineering",
		"name":        name,
		"description": "通用研发测试模板",
		"content":     "请完成目标并输出结构化报告。",
		"goal_hint":   "全部单测通过",
		"tags":        []string{"研发", "单测"},
	})
	if code != http.StatusCreated {
		t.Fatalf("create general template = %d body=%s", code, string(raw))
	}
	var createdGen db.PromptTemplate
	_ = json.Unmarshal(raw, &createdGen)
	t.Cleanup(func() { _, _ = s.m.pg.DeletePromptTemplate(createdGen.ID) })
	if createdGen.IsBuiltin || createdGen.Slug != "" {
		t.Fatalf("user-created template must not be builtin/slugged: %+v", createdGen)
	}

	// Conflict in same mode -> 409
	code, _, _ = f404DoJSON(t, h, token, http.MethodPost, "/api/prompt-templates", map[string]any{
		"mode": "general", "name": "  " + name + "  ", "content": "dup",
	})
	if code != http.StatusConflict {
		t.Fatalf("duplicate name in same mode = %d, want 409", code)
	}

	// Same name in security mode -> 201 (isolated!)
	code, raw, _ = f404DoJSON(t, h, token, http.MethodPost, "/api/prompt-templates", map[string]any{
		"mode": "security", "category": "web", "name": name, "content": "授权 Web 安全基线检查。",
	})
	if code != http.StatusCreated {
		t.Fatalf("same name in opposite mode = %d body=%s, want 201", code, string(raw))
	}
	var createdSec db.PromptTemplate
	_ = json.Unmarshal(raw, &createdSec)
	t.Cleanup(func() { _, _ = s.m.pg.DeletePromptTemplate(createdSec.ID) })

	// 5. GET by id + PATCH omitting tags preserves tags + PATCH tags:[] clears tags + PUT alias
	code, raw, _ = f404DoJSON(t, h, token, http.MethodGet, fmt.Sprintf("/api/prompt-templates/%d", createdGen.ID), nil)
	if code != http.StatusOK {
		t.Fatalf("get template = %d body=%s", code, string(raw))
	}
	code, raw, _ = f404DoJSON(t, h, token, http.MethodPatch, fmt.Sprintf("/api/prompt-templates/%d", createdGen.ID), map[string]any{
		"description": "更新后的描述",
	})
	if code != http.StatusOK {
		t.Fatalf("patch description = %d body=%s", code, string(raw))
	}
	var patched db.PromptTemplate
	_ = json.Unmarshal(raw, &patched)
	if patched.Description != "更新后的描述" || !slices.Equal(patched.Tags, []string{"研发", "单测"}) {
		t.Fatalf("patch without tags should preserve tags: %+v", patched)
	}
	code, raw, _ = f404DoJSON(t, h, token, http.MethodPatch, fmt.Sprintf("/api/prompt-templates/%d", createdGen.ID), map[string]any{
		"tags": []string{},
	})
	if code != http.StatusOK {
		t.Fatalf("patch clear tags = %d body=%s", code, string(raw))
	}
	_ = json.Unmarshal(raw, &patched)
	if len(patched.Tags) != 0 {
		t.Fatalf("expected empty tags after explicit tags:[], got %v", patched.Tags)
	}
	code, _, _ = f404DoJSON(t, h, token, http.MethodPut, fmt.Sprintf("/api/prompt-templates/%d", createdGen.ID), map[string]any{
		"goal_hint": "通过 PUT 更新目标提示",
	})
	if code != http.StatusOK {
		t.Fatalf("PUT update template = %d, want 200", code)
	}
	code, _, _ = f404DoJSON(t, h, token, http.MethodPatch, fmt.Sprintf("/api/prompt-templates/%d", createdGen.ID), map[string]any{})
	if code != http.StatusBadRequest {
		t.Fatalf("empty patch = %d, want 400", code)
	}

	// 6. Duplicate (empty body allowed)
	code, raw, _ = f404DoJSON(t, h, token, http.MethodPost, fmt.Sprintf("/api/prompt-templates/%d/duplicate", createdGen.ID), nil)
	if code != http.StatusCreated {
		t.Fatalf("duplicate = %d body=%s", code, string(raw))
	}
	var dup db.PromptTemplate
	_ = json.Unmarshal(raw, &dup)
	t.Cleanup(func() { _, _ = s.m.pg.DeletePromptTemplate(dup.ID) })
	if dup.ID == createdGen.ID || !strings.Contains(dup.Name, "副本") || dup.IsBuiltin {
		t.Fatalf("unexpected duplicate result: %+v", dup)
	}

	// 7. Builtin delete rejected (400), edit + reset restores seed, reset custom rejected (400)
	code, _, _ = f404DoJSON(t, h, token, http.MethodDelete, fmt.Sprintf("/api/prompt-templates/%d", builtinGen.ID), nil)
	if code != http.StatusBadRequest {
		t.Fatalf("delete builtin = %d, want 400", code)
	}
	t.Cleanup(func() { _, _ = s.m.pg.ResetBuiltinPromptTemplate(builtinGen.ID) })
	code, _, _ = f404DoJSON(t, h, token, http.MethodPatch, fmt.Sprintf("/api/prompt-templates/%d", builtinGen.ID), map[string]any{
		"description": "临时改写的内置模板描述",
	})
	if code != http.StatusOK {
		t.Fatalf("edit builtin description = %d, want 200", code)
	}
	code, raw, _ = f404DoJSON(t, h, token, http.MethodPost, fmt.Sprintf("/api/prompt-templates/%d/reset", builtinGen.ID), nil)
	if code != http.StatusOK {
		t.Fatalf("reset builtin = %d body=%s", code, string(raw))
	}
	var restored db.PromptTemplate
	_ = json.Unmarshal(raw, &restored)
	if restored.Description != builtinGen.Description {
		t.Fatalf("reset builtin did not restore description: got=%q want=%q", restored.Description, builtinGen.Description)
	}
	code, _, _ = f404DoJSON(t, h, token, http.MethodPost, fmt.Sprintf("/api/prompt-templates/%d/reset", createdGen.ID), nil)
	if code != http.StatusBadRequest {
		t.Fatalf("reset custom template = %d, want 400", code)
	}

	// 8. Delete custom -> 200, second delete -> 404
	code, raw, _ = f404DoJSON(t, h, token, http.MethodDelete, fmt.Sprintf("/api/prompt-templates/%d", createdGen.ID), nil)
	if code != http.StatusOK || !strings.Contains(string(raw), fmt.Sprintf("%d", createdGen.ID)) {
		t.Fatalf("delete custom = %d body=%s", code, string(raw))
	}
	code, _, _ = f404DoJSON(t, h, token, http.MethodDelete, fmt.Sprintf("/api/prompt-templates/%d", createdGen.ID), nil)
	if code != http.StatusNotFound {
		t.Fatalf("second delete = %d, want 404", code)
	}
}

// TestF404ExportImportDryRunConflictsAndLimitsHTTP verifies mode-isolated export,
// 4 MiB body cap, dry_run non-mutation, Go template rejection without clobbering,
// and skip/overwrite/rename conflict strategies.
func TestF404ExportImportDryRunConflictsAndLimitsHTTP(t *testing.T) {
	s, h, token := setupF404HTTPServer(t)

	// Snapshot agents & judge for clean restore.
	genAssist, err := s.m.pg.GetAgentByKey("general_assistant")
	if err != nil || genAssist == nil {
		t.Fatalf("load general_assistant: %v", err)
	}
	genPlanner, err := s.m.pg.GetAgentByKey("general_planner")
	if err != nil || genPlanner == nil {
		t.Fatalf("load general_planner: %v", err)
	}
	origAssistPrompt, _ := s.m.pg.CurrentPrompt(genAssist.ID)
	origAssistWrapup := genAssist.WrapupPrompt
	origAssistTurns := genAssist.WrapupMaxTurns
	origPlannerPrompt, _ := s.m.pg.CurrentPrompt(genPlanner.ID)
	origJudgeCfg := s.m.interceptor.GetJudgeConfig()
	snapshotAgentPromptForCleanup(t, s.m.pg, genAssist.ID)
	snapshotAgentPromptForCleanup(t, s.m.pg, genPlanner.ID)
	t.Cleanup(func() {
		_ = s.m.pg.SetAgentWrapupPrompt(genAssist.Key, origAssistWrapup)
		_ = s.m.pg.SetAgentWrapupMaxTurns(genAssist.Key, origAssistTurns)
		_ = s.m.interceptor.SetJudgeConfig(origJudgeCfg)
	})

	// Seed one custom general template and one custom security template for export/conflict tests.
	suffix := time.Now().UnixNano()
	genTpl, err := s.m.pg.CreatePromptTemplate(db.PromptTemplateInput{
		Mode: db.TaskModeGeneral, Category: "research",
		Name: fmt.Sprintf("F404 导出测试通用 %d", suffix), Content: "原始通用模板正文", GoalHint: "原始目标",
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _, _ = s.m.pg.DeletePromptTemplate(genTpl.ID) })

	secTpl, err := s.m.pg.CreatePromptTemplate(db.PromptTemplateInput{
		Mode: db.TaskModeSecurity, Category: "web",
		Name: fmt.Sprintf("F404 导出测试安全 %d", suffix), Content: "授权 Web 基线评估正文", GoalHint: "合规报告",
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _, _ = s.m.pg.DeletePromptTemplate(secTpl.ID) })

	// 1. Export mode=general (download=1, include_builtin_templates=false) -> mode isolation + attachment header.
	code, raw, hdr := f404DoJSON(t, h, token, http.MethodGet, "/api/prompts/export?mode=general&download=1", nil)
	if code != http.StatusOK {
		t.Fatalf("export general = %d body=%s", code, string(raw))
	}
	if cd := hdr.Get("Content-Disposition"); !strings.Contains(cd, "attachment") || !strings.Contains(cd, "artex-prompts-general-") {
		t.Fatalf("unexpected Content-Disposition: %q", cd)
	}
	var expGen PromptPack
	if err := json.Unmarshal(raw, &expGen); err != nil {
		t.Fatal(err)
	}
	if expGen.SchemaVersion != 1 || expGen.Mode != db.TaskModeGeneral {
		t.Fatalf("unexpected export header: version=%d mode=%q", expGen.SchemaVersion, expGen.Mode)
	}
	for _, a := range expGen.Agents {
		if a.Mode == agent.PromptModeSecurity {
			t.Fatalf("security agent %q leaked into general export", a.Key)
		}
	}
	foundGenCustom := false
	for _, tpl := range expGen.Templates {
		if tpl.Mode != db.TaskModeGeneral {
			t.Fatalf("security template %q leaked into general export", tpl.Name)
		}
		if tpl.Name == genTpl.Name {
			foundGenCustom = true
		}
	}
	if !foundGenCustom {
		t.Fatalf("custom general template %q missing from general export", genTpl.Name)
	}

	// Export with include_builtin_templates=true includes all general builtins too.
	code, raw, _ = f404DoJSON(t, h, token, http.MethodGet, "/api/prompts/export?mode=general&include_builtin_templates=true", nil)
	if code != http.StatusOK {
		t.Fatalf("export general+builtins = %d", code)
	}
	var expGenAll PromptPack
	_ = json.Unmarshal(raw, &expGenAll)
	if len(expGenAll.Templates) < len(expGen.Templates)+6 {
		t.Fatalf("include_builtin_templates=true did not include unmodified builtins: got=%d vs customOnly=%d",
			len(expGenAll.Templates), len(expGen.Templates))
	}

	// 2. Import 4 MiB body cap -> 413, bad schema_version -> 400, bad strategy -> 400.
	bigImport := `{"dry_run":true,"pack":{"schema_version":1,"agents":[],"templates":[{"mode":"general","name":"big","content":"` +
		strings.Repeat("B", maxPromptImportBodyBytes+4096) + `"}]}}`
	code, _, _ = f404DoJSON(t, h, token, http.MethodPost, "/api/prompts/import", bigImport)
	if code != http.StatusRequestEntityTooLarge {
		t.Fatalf("oversized import status = %d, want 413", code)
	}
	code, _, _ = f404DoJSON(t, h, token, http.MethodPost, "/api/prompts/import", map[string]any{
		"dry_run": true, "pack": map[string]any{"schema_version": 2},
	})
	if code != http.StatusBadRequest {
		t.Fatalf("bad schema_version = %d, want 400", code)
	}
	code, _, _ = f404DoJSON(t, h, token, http.MethodPost, "/api/prompts/import", map[string]any{
		"dry_run": true, "conflict_strategy": "merge", "pack": map[string]any{"schema_version": 1},
	})
	if code != http.StatusBadRequest {
		t.Fatalf("bad conflict_strategy = %d, want 400", code)
	}

	// 3. Dry-run preview must NOT mutate DB and must catch invalid Go template syntax/vars.
	newAssistPrompt := "F404 导入后的通用助手提示词 {{.Now}}"
	newAssistWrapup := "F404 导入收尾提示词"
	newAssistTurns := 7
	badPlannerPrompt := "无效变量 {{.DoesNotExistInCatalog}}"
	newJudgePrompt := "F404 导入裁判提示词"
	freshTplName := fmt.Sprintf("F404 新建导入模板 %d", suffix)
	dryReq := PromptPackImportRequest{
		DryRun:           true,
		ConflictStrategy: "skip",
		Pack: PromptPack{
			SchemaVersion: 1,
			Mode:          "general",
			Agents: []PromptPackAgent{
				{Key: "general_assistant", SystemPrompt: &newAssistPrompt, WrapupPrompt: &newAssistWrapup, WrapupMaxTurns: &newAssistTurns},
				{Key: "general_planner", SystemPrompt: &badPlannerPrompt},
				{Key: "nonexistent_role_xyz", SystemPrompt: &newAssistPrompt},
			},
			Judge: &PromptPackJudge{Prompt: &newJudgePrompt},
			Templates: []PromptPackTemplate{
				{Mode: "general", Category: "data", Name: freshTplName, Content: "全新分析模板正文"},
				{Mode: "general", Category: "research", Name: genTpl.Name, Content: "覆盖尝试正文"},
			},
		},
	}
	code, raw, _ = f404DoJSON(t, h, token, http.MethodPost, "/api/prompts/import", dryReq)
	if code != http.StatusOK {
		t.Fatalf("dry_run import = %d body=%s", code, string(raw))
	}
	var dryRes PromptPackImportResult
	if err := json.Unmarshal(raw, &dryRes); err != nil {
		t.Fatal(err)
	}
	if !dryRes.DryRun || dryRes.OK {
		t.Fatalf("dry_run result flags wrong (expected DryRun=true, OK=false due to bad template): %+v", dryRes)
	}
	if dryRes.Summary.AgentsApplied != 1 || dryRes.Summary.AgentsFailed != 1 || dryRes.Summary.AgentsSkipped != 1 ||
		dryRes.Summary.TemplatesCreated != 1 || dryRes.Summary.TemplatesSkipped != 1 || !dryRes.Summary.JudgeUpdated {
		t.Fatalf("unexpected dry_run summary: %+v", dryRes.Summary)
	}
	// Verify DB completely untouched by dry_run!
	if cur, _ := s.m.pg.CurrentPrompt(genAssist.ID); cur != origAssistPrompt {
		t.Fatal("dry_run mutated general_assistant prompt")
	}
	if exist, _ := s.m.pg.GetPromptTemplateByModeName(db.TaskModeGeneral, freshTplName); exist != nil {
		t.Fatal("dry_run created template in DB")
	}
	if got := s.m.interceptor.GetJudgeConfig(); got.Prompt != origJudgeCfg.Prompt {
		t.Fatal("dry_run mutated judge prompt")
	}

	// 4. Apply mode with skip + include_judge=false:
	//    - general_assistant updated
	//    - general_planner rejected WITHOUT clobbering existing prompt
	//    - freshTplName created
	//    - genTpl skipped
	//    - judge untouched because include_judge=false
	incFalse := false
	applySkipReq := dryReq
	applySkipReq.DryRun = false
	applySkipReq.IncludeJudge = &incFalse
	code, raw, _ = f404DoJSON(t, h, token, http.MethodPost, "/api/prompts/import", applySkipReq)
	if code != http.StatusOK {
		t.Fatalf("apply skip import = %d body=%s", code, string(raw))
	}
	var applyRes PromptPackImportResult
	_ = json.Unmarshal(raw, &applyRes)
	if applyRes.DryRun || applyRes.OK || applyRes.Summary.AgentsApplied != 1 || applyRes.Summary.AgentsFailed != 1 ||
		applyRes.Summary.TemplatesCreated != 1 || applyRes.Summary.TemplatesSkipped != 1 || applyRes.Summary.JudgeUpdated {
		t.Fatalf("unexpected apply skip result: %+v", applyRes)
	}
	createdFresh, _ := s.m.pg.GetPromptTemplateByModeName(db.TaskModeGeneral, freshTplName)
	if createdFresh == nil {
		t.Fatal("fresh template was not created in apply mode")
	}
	t.Cleanup(func() { _, _ = s.m.pg.DeletePromptTemplate(createdFresh.ID) })
	if cur, _ := s.m.pg.CurrentPrompt(genAssist.ID); cur != newAssistPrompt {
		t.Fatal("general_assistant prompt was not applied")
	}
	if cur, _ := s.m.pg.CurrentPrompt(genPlanner.ID); cur != origPlannerPrompt {
		t.Fatal("invalid template clobbered general_planner existing prompt")
	}
	if got := s.m.interceptor.GetJudgeConfig(); got.Prompt != origJudgeCfg.Prompt {
		t.Fatal("include_judge=false unexpectedly modified judge prompt")
	}
	if curTpl, _ := s.m.pg.GetPromptTemplate(genTpl.ID); curTpl.Content != "原始通用模板正文" {
		t.Fatalf("skip strategy overwrote existing template: %q", curTpl.Content)
	}

	// 5. Apply mode with overwrite + rename strategies on conflicting template!
	owReq := PromptPackImportRequest{
		DryRun:           false,
		ConflictStrategy: "overwrite",
		Pack: PromptPack{
			SchemaVersion: 1,
			Templates: []PromptPackTemplate{
				{Mode: "general", Category: "research", Name: genTpl.Name, Content: "覆盖后的通用模板正文", GoalHint: "新目标"},
			},
		},
	}
	code, raw, _ = f404DoJSON(t, h, token, http.MethodPost, "/api/prompts/import", owReq)
	if code != http.StatusOK {
		t.Fatalf("apply overwrite = %d body=%s", code, string(raw))
	}
	var owRes PromptPackImportResult
	_ = json.Unmarshal(raw, &owRes)
	if !owRes.OK || owRes.Summary.TemplatesUpdated != 1 {
		t.Fatalf("unexpected overwrite result: %+v", owRes)
	}
	if curTpl, _ := s.m.pg.GetPromptTemplate(genTpl.ID); curTpl.Content != "覆盖后的通用模板正文" {
		t.Fatalf("overwrite did not update template content: %q", curTpl.Content)
	}

	// Rename strategy creates "<name> (导入)" without touching existing genTpl.
	renReq := PromptPackImportRequest{
		DryRun:           false,
		ConflictStrategy: "rename",
		Pack: PromptPack{
			SchemaVersion: 1,
			Templates: []PromptPackTemplate{
				{Mode: "general", Category: "research", Name: genTpl.Name, Content: "重命名导入正文", GoalHint: "重命名目标"},
			},
		},
	}
	code, raw, _ = f404DoJSON(t, h, token, http.MethodPost, "/api/prompts/import", renReq)
	if code != http.StatusOK {
		t.Fatalf("apply rename = %d body=%s", code, string(raw))
	}
	var renRes PromptPackImportResult
	_ = json.Unmarshal(raw, &renRes)
	if !renRes.OK || renRes.Summary.TemplatesCreated != 1 || len(renRes.Items) != 1 {
		t.Fatalf("unexpected rename result: %+v", renRes)
	}
	renamedTpl, _ := s.m.pg.GetPromptTemplateByModeName(db.TaskModeGeneral, renRes.Items[0].Key)
	if renamedTpl == nil || !strings.Contains(renamedTpl.Name, "(导入)") {
		t.Fatalf("renamed template not found or wrong name: key=%q tpl=%+v", renRes.Items[0].Key, renamedTpl)
	}
	t.Cleanup(func() { _, _ = s.m.pg.DeletePromptTemplate(renamedTpl.ID) })
}

// TestF404ClosedDBDoesNotLeakDriverErrors verifies F121/R108 non-leak discipline
// across the new prompt management endpoints when the PG pool fails.
func TestF404ClosedDBDoesNotLeakDriverErrors(t *testing.T) {
	s, h, token := setupF404HTTPServer(t)
	if err := s.m.pg.Close(); err != nil {
		t.Fatal(err)
	}
	probes := []struct {
		method string
		path   string
		body   any
	}{
		{http.MethodGet, "/api/prompts/overview", nil},
		{http.MethodGet, "/api/prompts/export", nil},
		{http.MethodGet, "/api/prompt-templates", nil},
		{http.MethodPost, "/api/prompts/judge/reset", nil},
		{http.MethodPost, "/api/prompts/import", map[string]any{"dry_run": true, "pack": map[string]any{"schema_version": 1}}},
	}
	for _, p := range probes {
		code, raw, _ := f404DoJSON(t, h, token, p.method, p.path, p.body)
		if code != http.StatusInternalServerError {
			t.Errorf("%s %s on closed DB = %d (body=%s), want 500", p.method, p.path, code, string(raw))
			continue
		}
		assertNoLeak(t, string(raw))
	}
}
