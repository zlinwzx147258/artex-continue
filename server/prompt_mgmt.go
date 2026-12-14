package server

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	"regexp"
	"slices"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/Autumn-27/artex/agent"
	"github.com/Autumn-27/artex/db"
	"github.com/Autumn-27/artex/intercept"
)

const (
	maxPromptRollbackBodyBytes = 32 << 10  // 32 KiB
	maxPromptTemplateBodyBytes = 512 << 10 // 512 KiB
	maxPromptImportBodyBytes   = 4 << 20   // 4 MiB
	maxPromptTextRunes         = 64000     // cap for system/wrapup/judge prompt in import
	maxPromptImportAgents      = 100
	maxPromptImportTemplates   = 200
)

var rePromptTemplateCategory = regexp.MustCompile(`^[a-z][a-z0-9_-]{0,31}$`)

// --- Overview & Judge DTOs ---

type promptOverviewCounts struct {
	GeneralAgents     int `json:"general_agents"`
	SecurityAgents    int `json:"security_agents"`
	SharedAgents      int `json:"shared_agents"`
	GeneralTemplates  int `json:"general_templates"`
	SecurityTemplates int `json:"security_templates"`
}

type promptAgentOverview struct {
	Key                           string     `json:"key"`
	Name                          string     `json:"name"`
	Description                   string     `json:"description"`
	Role                          string     `json:"role"`
	Builtin                       bool       `json:"builtin"`
	Enabled                       bool       `json:"enabled"`
	Mode                          string     `json:"mode"`
	Category                      string     `json:"category"`
	CurrentVersion                int        `json:"current_version"`
	VersionCount                  int        `json:"version_count"`
	HasDefault                    bool       `json:"has_default"`
	IsSystemCustomized            bool       `json:"is_system_customized"`
	PromptUpdatedAt               *time.Time `json:"prompt_updated_at,omitempty"`
	WrapupPrompt                  string     `json:"wrapup_prompt"`
	WrapupDefault                 string     `json:"wrapup_default"`
	WrapupMaxTurns                int        `json:"wrapup_max_turns"`
	WrapupMaxTurnsDefault         int        `json:"wrapup_max_turns_default"`
	IsWrapupCustomized            bool       `json:"is_wrapup_customized"`
	TaskTimeoutWrapupSupported    bool       `json:"task_timeout_wrapup_supported"`
	TaskTimeoutWrapupPrompt       string     `json:"task_timeout_wrapup_prompt"`
	TaskTimeoutWrapupDefault      string     `json:"task_timeout_wrapup_default"`
	TaskTimeoutWrapupMaxTurns     int        `json:"task_timeout_wrapup_max_turns"`
	TaskTimeoutWrapupMaxTurnsDef  int        `json:"task_timeout_wrapup_max_turns_default"`
	IsTaskTimeoutWrapupCustomized bool       `json:"is_task_timeout_wrapup_customized"`
}

type promptJudgeOverview struct {
	intercept.JudgeConfig
	DefaultPrompt string `json:"default_prompt"`
	IsCustomized  bool   `json:"is_customized"`
}

type promptsOverviewResponse struct {
	Mode   string                `json:"mode"`
	Counts promptOverviewCounts  `json:"counts"`
	Agents []promptAgentOverview `json:"agents"`
	Judge  promptJudgeOverview   `json:"judge"`
}

// --- Export / Import DTOs ---

type PromptPack struct {
	SchemaVersion int                  `json:"schema_version"` // 1
	ExportedAt    string               `json:"exported_at"`    // RFC3339
	Mode          string               `json:"mode"`           // general | security | all
	Agents        []PromptPackAgent    `json:"agents"`
	Judge         *PromptPackJudge     `json:"judge,omitempty"`
	Templates     []PromptPackTemplate `json:"templates"`
}

type PromptPackAgent struct {
	Key                       string  `json:"key"`
	Mode                      string  `json:"mode,omitempty"`
	SystemPrompt              *string `json:"system_prompt,omitempty"`
	IsSystemCustomized        bool    `json:"is_system_customized,omitempty"`
	WrapupPrompt              *string `json:"wrapup_prompt,omitempty"`
	WrapupMaxTurns            *int    `json:"wrapup_max_turns,omitempty"`
	TaskTimeoutWrapupPrompt   *string `json:"task_timeout_wrapup_prompt,omitempty"`
	TaskTimeoutWrapupMaxTurns *int    `json:"task_timeout_wrapup_max_turns,omitempty"`
}

type PromptPackJudge struct {
	Prompt       *string `json:"prompt,omitempty"`
	IsCustomized bool    `json:"is_customized,omitempty"`
}

type PromptPackTemplate struct {
	Slug        string   `json:"slug,omitempty"`
	Mode        string   `json:"mode"`
	Category    string   `json:"category"`
	Name        string   `json:"name"`
	Description string   `json:"description"`
	Content     string   `json:"content"`
	GoalHint    string   `json:"goal_hint"`
	Tags        []string `json:"tags"`
	SortOrder   int      `json:"sort_order"`
}

type PromptPackImportRequest struct {
	DryRun           bool       `json:"dry_run"`
	ConflictStrategy string     `json:"conflict_strategy"` // "skip" (default) | "overwrite" | "rename"
	IncludeJudge     *bool      `json:"include_judge"`     // default true when pack.Judge != nil
	Pack             PromptPack `json:"pack"`
}

type PromptPackImportItem struct {
	Kind    string `json:"kind"` // "agent" | "judge" | "template"
	Key     string `json:"key"`  // agent key, "llm_judge", or template name
	Mode    string `json:"mode,omitempty"`
	Status  string `json:"status"`
	Message string `json:"message,omitempty"`
}

type PromptPackImportSummary struct {
	AgentsApplied    int  `json:"agents_applied"`
	AgentsUnchanged  int  `json:"agents_unchanged"`
	AgentsSkipped    int  `json:"agents_skipped"`
	AgentsFailed     int  `json:"agents_failed"`
	TemplatesCreated int  `json:"templates_created"`
	TemplatesUpdated int  `json:"templates_updated"`
	TemplatesSkipped int  `json:"templates_skipped"`
	TemplatesFailed  int  `json:"templates_failed"`
	JudgeUpdated     bool `json:"judge_updated"`
}

type PromptPackImportResult struct {
	DryRun  bool                    `json:"dry_run"`
	OK      bool                    `json:"ok"`
	Summary PromptPackImportSummary `json:"summary"`
	Items   []PromptPackImportItem  `json:"items"`
}

// --- Shared Helpers ---

func (s *Server) promptCodeTailOpts() agent.CodeTailOptions {
	trafficOn := false
	if s.m != nil {
		trafficOn = s.m.TrafficEnabled()
	}
	return agent.CodeTailOptions{
		TrafficRecording: trafficOn,
	}
}

func (s *Server) safeJudgeConfig() intercept.JudgeConfig {
	if s.m != nil && s.m.interceptor != nil {
		return s.m.interceptor.GetJudgeConfig()
	}
	return intercept.JudgeConfig{
		Enabled:           false,
		ProfileID:         0,
		Prompt:            intercept.DefaultJudgePrompt,
		TimeoutSeconds:    30,
		FailAction:        "ask",
		AskTimeoutSeconds: 300,
		AskTimeoutAction:  "deny",
	}
}

func parsePromptModeQuery(raw string) (string, bool) {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case "", "all":
		return "all", true
	case db.TaskModeGeneral:
		return db.TaskModeGeneral, true
	case db.TaskModeSecurity:
		return db.TaskModeSecurity, true
	default:
		return "", false
	}
}

func parsePromptBoolQuery(raw string) bool {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case "1", "true", "yes", "on":
		return true
	default:
		return false
	}
}

func stripPromptNUL(s string) string {
	return strings.ReplaceAll(s, "\x00", "")
}

func normalizePromptTemplateName(raw string) string {
	return strings.Join(strings.Fields(stripPromptNUL(raw)), " ")
}

func normalizePromptTemplateCategory(raw string) (string, error) {
	c := strings.ToLower(strings.TrimSpace(stripPromptNUL(raw)))
	if c == "" {
		return "custom", nil
	}
	if !rePromptTemplateCategory.MatchString(c) {
		return "", fmt.Errorf("分类 category 格式无效（仅允许小写字母开头，含小写字母/数字/下划线/连字符，最多 %d 字符）", db.MaxPromptTemplateCategoryRunes)
	}
	return c, nil
}

func normalizePromptTemplateTags(raw []string) ([]string, error) {
	if len(raw) == 0 {
		return []string{}, nil
	}
	seen := make(map[string]struct{}, len(raw))
	out := make([]string, 0, len(raw))
	for _, t := range raw {
		clean := strings.TrimSpace(stripPromptNUL(t))
		if clean == "" {
			continue
		}
		if utf8.RuneCountInString(clean) > db.MaxPromptTemplateTagRunes {
			return nil, fmt.Errorf("单个标签最多 %d 个字符", db.MaxPromptTemplateTagRunes)
		}
		key := strings.ToLower(clean)
		if _, dup := seen[key]; dup {
			continue
		}
		seen[key] = struct{}{}
		out = append(out, clean)
		if len(out) > db.MaxPromptTemplateTags {
			return nil, fmt.Errorf("标签数量最多 %d 个", db.MaxPromptTemplateTags)
		}
	}
	return out, nil
}

func clampPromptSortOrder(v int) int {
	if v < 0 {
		return 0
	}
	if v > 100000 {
		return 100000
	}
	return v
}

func isSystemPromptCustomized(currentTemplate, defaultTemplate string, hasDefault bool) bool {
	if !hasDefault {
		return false
	}
	cur := strings.TrimSpace(currentTemplate)
	if cur == "" {
		return false
	}
	return cur != strings.TrimSpace(defaultTemplate)
}

func builtinPromptTemplateModified(tpl *db.PromptTemplate, seed db.PromptTemplateInput, hasSeed bool) bool {
	if !hasSeed || tpl == nil {
		return true
	}
	seedName := normalizePromptTemplateName(seed.Name)
	seedCat, err := normalizePromptTemplateCategory(seed.Category)
	if err != nil {
		return true
	}
	seedDesc := strings.TrimSpace(stripPromptNUL(seed.Description))
	seedContent := strings.TrimSpace(stripPromptNUL(seed.Content))
	seedGoalHint := strings.TrimSpace(stripPromptNUL(seed.GoalHint))
	seedTags, err := normalizePromptTemplateTags(seed.Tags)
	if err != nil {
		return true
	}
	curTags, err := normalizePromptTemplateTags(tpl.Tags)
	if err != nil {
		return true
	}
	if normalizePromptTemplateName(tpl.Name) != seedName ||
		strings.ToLower(strings.TrimSpace(tpl.Category)) != seedCat ||
		strings.TrimSpace(tpl.Description) != seedDesc ||
		strings.TrimSpace(tpl.Content) != seedContent ||
		strings.TrimSpace(tpl.GoalHint) != seedGoalHint ||
		!slices.Equal(curTags, seedTags) {
		return true
	}
	return false
}

func promptTemplateMatchesValues(existing *db.PromptTemplate, name, category, desc, content, goalHint string, tags []string, sortOrder int) bool {
	if existing == nil {
		return false
	}
	curTags, _ := normalizePromptTemplateTags(existing.Tags)
	return normalizePromptTemplateName(existing.Name) == name &&
		strings.ToLower(strings.TrimSpace(existing.Category)) == category &&
		strings.TrimSpace(existing.Description) == desc &&
		strings.TrimSpace(existing.Content) == content &&
		strings.TrimSpace(existing.GoalHint) == goalHint &&
		slices.Equal(curTags, tags) &&
		existing.SortOrder == sortOrder
}

// --- Endpoint 1: GET /api/prompts/overview ---

func (s *Server) pgPromptsOverview(w http.ResponseWriter, r *http.Request) {
	pg := s.pg(w)
	if pg == nil {
		return
	}
	mode, ok := parsePromptModeQuery(r.URL.Query().Get("mode"))
	if !ok {
		writeErr(w, http.StatusBadRequest, "无效的模式参数 mode（仅支持 general、security 或 all）")
		return
	}
	ags, err := pg.ListAgents()
	if err != nil {
		writeStoreErr(w, err)
		return
	}
	states, err := pg.ListAgentPromptStates()
	if err != nil {
		writeStoreErr(w, err)
		return
	}
	templates, err := pg.ListPromptTemplates(db.PromptTemplateFilter{})
	if err != nil {
		writeStoreErr(w, err)
		return
	}

	var counts promptOverviewCounts
	for _, tpl := range templates {
		if tpl == nil {
			continue
		}
		switch tpl.Mode {
		case db.TaskModeGeneral:
			counts.GeneralTemplates++
		case db.TaskModeSecurity:
			counts.SecurityTemplates++
		}
	}

	opts := s.promptCodeTailOpts()
	agentItems := make([]promptAgentOverview, 0, len(ags))
	for _, a := range ags {
		if a == nil {
			continue
		}
		meta := agent.DescribeAgentPrompt(a.Key, a.Builtin, opts)
		switch meta.Mode {
		case agent.PromptModeGeneral:
			counts.GeneralAgents++
		case agent.PromptModeSecurity:
			counts.SecurityAgents++
		default:
			counts.SharedAgents++
		}
		if !agent.PromptAgentMatchesMode(a.Key, mode) {
			continue
		}
		st := states[a.Key]
		defTmpl, hasDefault := agent.DefaultPromptForAgent(a.Key)
		wrapupTurnsDef := agent.WrapupTurnsDefault(a.Key)
		timeoutDef := agent.TaskTimeoutWrapupDefault(a.Key)
		agentItems = append(agentItems, promptAgentOverview{
			Key:                           a.Key,
			Name:                          a.Name,
			Description:                   a.Description,
			Role:                          a.Role,
			Builtin:                       a.Builtin,
			Enabled:                       a.Enabled,
			Mode:                          meta.Mode,
			Category:                      meta.Category,
			CurrentVersion:                st.CurrentVersion,
			VersionCount:                  st.VersionCount,
			HasDefault:                    hasDefault,
			IsSystemCustomized:            isSystemPromptCustomized(st.CurrentTemplate, defTmpl, hasDefault),
			PromptUpdatedAt:               st.UpdatedAt,
			WrapupPrompt:                  a.WrapupPrompt,
			WrapupDefault:                 agent.WrapupDefault(a.Key),
			WrapupMaxTurns:                a.WrapupMaxTurns,
			WrapupMaxTurnsDefault:         wrapupTurnsDef,
			IsWrapupCustomized:            strings.TrimSpace(a.WrapupPrompt) != "" || a.WrapupMaxTurns > 0,
			TaskTimeoutWrapupSupported:    meta.SupportsTaskTimeoutWrapup,
			TaskTimeoutWrapupPrompt:       a.TaskTimeoutWrapupPrompt,
			TaskTimeoutWrapupDefault:      timeoutDef,
			TaskTimeoutWrapupMaxTurns:     a.TaskTimeoutWrapupMaxTurns,
			TaskTimeoutWrapupMaxTurnsDef:  wrapupTurnsDef,
			IsTaskTimeoutWrapupCustomized: strings.TrimSpace(a.TaskTimeoutWrapupPrompt) != "" || a.TaskTimeoutWrapupMaxTurns > 0,
		})
	}

	judgeCfg := s.safeJudgeConfig()
	resp := promptsOverviewResponse{
		Mode:   mode,
		Counts: counts,
		Agents: agentItems,
		Judge: promptJudgeOverview{
			JudgeConfig:   judgeCfg,
			DefaultPrompt: intercept.DefaultJudgePrompt,
			IsCustomized:  strings.TrimSpace(judgeCfg.Prompt) != strings.TrimSpace(intercept.DefaultJudgePrompt),
		},
	}
	writeJSON(w, http.StatusOK, resp)
}

// --- Endpoint 2: POST /api/agents/{key}/prompt/rollback ---

func (s *Server) pgRollbackPrompt(w http.ResponseWriter, r *http.Request) {
	pg, a, ok := s.agentByKey(w, r)
	if !ok {
		return
	}
	var req struct {
		Version int `json:"version"`
	}
	if err := decodeLimited(w, r, &req, maxPromptRollbackBodyBytes); err != nil {
		writeDecodeErr(w, err)
		return
	}
	if req.Version <= 0 {
		writeErr(w, http.StatusBadRequest, "version 必须为正整数")
		return
	}
	newVer, tmpl, err := pg.RollbackPrompt(a.ID, req.Version, "ui")
	if err != nil {
		if errors.Is(err, db.ErrPromptVersionNotFound) {
			writeErr(w, http.StatusNotFound, "指定的提示词版本不存在")
			return
		}
		writeStoreErr(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"version":          newVer,
		"rolled_back_from": req.Version,
		"template_text":    tmpl,
	})
}

// --- Endpoint 3: POST /api/prompts/judge/reset ---

func (s *Server) pgResetJudgePrompt(w http.ResponseWriter, _ *http.Request) {
	if s.m == nil || s.m.interceptor == nil || s.m.pg == nil {
		writeErr(w, http.StatusServiceUnavailable, "安全裁判服务未初始化")
		return
	}
	cfg := s.m.interceptor.GetJudgeConfig()
	cfg.Prompt = ""
	if err := s.m.interceptor.SetJudgeConfig(cfg); err != nil {
		writeStoreErr(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"ok":             true,
		"prompt":         intercept.DefaultJudgePrompt,
		"default_prompt": intercept.DefaultJudgePrompt,
		"is_customized":  false,
	})
}

// --- Endpoints 4-10: /api/prompt-templates CRUD + Duplicate + Reset ---

type promptTemplateRequest struct {
	Mode        *string  `json:"mode"`
	Category    *string  `json:"category"`
	Name        *string  `json:"name"`
	Description *string  `json:"description"`
	Content     *string  `json:"content"`
	GoalHint    *string  `json:"goal_hint"`
	Tags        []string `json:"tags"`
	SortOrder   *int     `json:"sort_order"`
}

func decodePromptTemplateRequest(w http.ResponseWriter, r *http.Request, req *promptTemplateRequest) (map[string]struct{}, bool) {
	if r.Body == nil {
		writeErr(w, http.StatusBadRequest, "请求正文不能为空")
		return nil, false
	}
	r.Body = http.MaxBytesReader(w, r.Body, maxPromptTemplateBodyBytes)
	body, err := io.ReadAll(r.Body)
	if err != nil {
		writeDecodeErr(w, err)
		return nil, false
	}
	var raw map[string]json.RawMessage
	if err := json.Unmarshal(body, &raw); err != nil {
		writeErr(w, http.StatusBadRequest, err.Error())
		return nil, false
	}
	if raw == nil {
		writeErr(w, http.StatusBadRequest, "请求正文必须为 JSON 对象")
		return nil, false
	}
	if err := json.Unmarshal(body, req); err != nil {
		writeErr(w, http.StatusBadRequest, err.Error())
		return nil, false
	}
	present := make(map[string]struct{}, len(raw))
	for k := range raw {
		present[k] = struct{}{}
	}
	return present, true
}

func validatePromptTemplateFields(req promptTemplateRequest, tagsPresent bool) error {
	if req.Name != nil {
		v := normalizePromptTemplateName(*req.Name)
		if v == "" {
			return fmt.Errorf("name 不能为空")
		}
		if utf8.RuneCountInString(v) > db.MaxPromptTemplateNameRunes {
			return fmt.Errorf("name 最多 %d 个字符", db.MaxPromptTemplateNameRunes)
		}
	}
	if req.Category != nil {
		if _, err := normalizePromptTemplateCategory(*req.Category); err != nil {
			return err
		}
	}
	if req.Description != nil {
		if utf8.RuneCountInString(strings.TrimSpace(stripPromptNUL(*req.Description))) > db.MaxPromptTemplateDescRunes {
			return fmt.Errorf("description 最多 %d 个字符", db.MaxPromptTemplateDescRunes)
		}
	}
	if req.Content != nil {
		v := strings.TrimSpace(stripPromptNUL(*req.Content))
		if v == "" {
			return fmt.Errorf("content 不能为空")
		}
		if utf8.RuneCountInString(v) > db.MaxPromptTemplateContentRunes {
			return fmt.Errorf("content 最多 %d 个字符", db.MaxPromptTemplateContentRunes)
		}
	}
	if req.GoalHint != nil {
		if utf8.RuneCountInString(strings.TrimSpace(stripPromptNUL(*req.GoalHint))) > db.MaxPromptTemplateGoalHintRunes {
			return fmt.Errorf("goal_hint 最多 %d 个字符", db.MaxPromptTemplateGoalHintRunes)
		}
	}
	if tagsPresent {
		if _, err := normalizePromptTemplateTags(req.Tags); err != nil {
			return err
		}
	}
	return nil
}

func writePromptTemplateErr(w http.ResponseWriter, err error) {
	switch {
	case errors.Is(err, db.ErrPromptTemplateInvalid):
		writeErr(w, http.StatusBadRequest, err.Error())
	case errors.Is(err, db.ErrPromptTemplateNameConflict):
		writeErr(w, http.StatusConflict, "同模式下模板名称已存在")
	case errors.Is(err, db.ErrPromptTemplateNotFound):
		writeErr(w, http.StatusNotFound, "prompt template not found")
	case errors.Is(err, db.ErrPromptTemplateBuiltin):
		writeErr(w, http.StatusBadRequest, "内置模板不可删除，可复制后编辑或恢复默认")
	default:
		writeStoreErr(w, err)
	}
}

func (s *Server) pgListPromptTemplates(w http.ResponseWriter, r *http.Request) {
	pg := s.pg(w)
	if pg == nil {
		return
	}
	mode, ok := parsePromptModeQuery(r.URL.Query().Get("mode"))
	if !ok {
		writeErr(w, http.StatusBadRequest, "无效的模式参数 mode（仅支持 general、security 或 all）")
		return
	}
	filterMode := mode
	if filterMode == "all" {
		filterMode = ""
	}
	list, err := pg.ListPromptTemplates(db.PromptTemplateFilter{
		Mode:     filterMode,
		Category: strings.TrimSpace(r.URL.Query().Get("category")),
		Tag:      strings.TrimSpace(r.URL.Query().Get("tag")),
		Query:    strings.TrimSpace(r.URL.Query().Get("q")),
	})
	if err != nil {
		writeStoreErr(w, err)
		return
	}
	if list == nil {
		list = []*db.PromptTemplate{}
	}
	writeJSON(w, http.StatusOK, map[string]any{"templates": list})
}

func (s *Server) pgGetPromptTemplate(w http.ResponseWriter, r *http.Request) {
	pg := s.pg(w)
	if pg == nil {
		return
	}
	id, ok := pathInt(r, "id")
	if !ok || id <= 0 {
		writeErr(w, http.StatusBadRequest, "bad prompt template id")
		return
	}
	tpl, err := pg.GetPromptTemplate(id)
	if err != nil {
		writeStoreErr(w, err)
		return
	}
	if tpl == nil {
		writeErr(w, http.StatusNotFound, "prompt template not found")
		return
	}
	writeJSON(w, http.StatusOK, tpl)
}

func (s *Server) pgCreatePromptTemplate(w http.ResponseWriter, r *http.Request) {
	pg := s.pg(w)
	if pg == nil {
		return
	}
	var req promptTemplateRequest
	present, ok := decodePromptTemplateRequest(w, r, &req)
	if !ok {
		return
	}
	mode := strings.ToLower(strings.TrimSpace(stringValue(req.Mode)))
	if mode != db.TaskModeGeneral && mode != db.TaskModeSecurity {
		writeErr(w, http.StatusBadRequest, "无效的模板模式 mode（必须为 general 或 security）")
		return
	}
	_, tagsPresent := present["tags"]
	if err := validatePromptTemplateFields(req, tagsPresent); err != nil {
		writeErr(w, http.StatusBadRequest, err.Error())
		return
	}
	if req.Name == nil {
		writeErr(w, http.StatusBadRequest, "name 不能为空")
		return
	}
	if req.Content == nil {
		writeErr(w, http.StatusBadRequest, "content 不能为空")
		return
	}
	tpl, err := pg.CreatePromptTemplate(db.PromptTemplateInput{
		Slug:        "",
		Mode:        mode,
		Category:    stringValue(req.Category),
		Name:        stringValue(req.Name),
		Description: stringValue(req.Description),
		Content:     stringValue(req.Content),
		GoalHint:    stringValue(req.GoalHint),
		Tags:        req.Tags,
		IsBuiltin:   false,
		SortOrder:   req.SortOrder,
	})
	if err != nil {
		writePromptTemplateErr(w, err)
		return
	}
	writeJSON(w, http.StatusCreated, tpl)
}

func (s *Server) pgUpdatePromptTemplate(w http.ResponseWriter, r *http.Request) {
	pg := s.pg(w)
	if pg == nil {
		return
	}
	id, ok := pathInt(r, "id")
	if !ok || id <= 0 {
		writeErr(w, http.StatusBadRequest, "bad prompt template id")
		return
	}
	var req promptTemplateRequest
	present, ok := decodePromptTemplateRequest(w, r, &req)
	if !ok {
		return
	}
	_, tagsPresent := present["tags"]
	if req.Mode == nil && req.Category == nil && req.Name == nil &&
		req.Description == nil && req.Content == nil && req.GoalHint == nil &&
		req.SortOrder == nil && !tagsPresent {
		writeErr(w, http.StatusBadRequest, "至少需要提供 mode、category、name、description、content、goal_hint、tags 或 sort_order")
		return
	}
	if err := validatePromptTemplateFields(req, tagsPresent); err != nil {
		writeErr(w, http.StatusBadRequest, err.Error())
		return
	}
	patch := db.PromptTemplatePatch{
		Category:    req.Category,
		Name:        req.Name,
		Description: req.Description,
		Content:     req.Content,
		GoalHint:    req.GoalHint,
		SortOrder:   req.SortOrder,
	}
	if req.Mode != nil {
		mode := strings.ToLower(strings.TrimSpace(*req.Mode))
		if mode != db.TaskModeGeneral && mode != db.TaskModeSecurity {
			writeErr(w, http.StatusBadRequest, "无效的模板模式 mode（必须为 general 或 security）")
			return
		}
		patch.Mode = &mode
	}
	if tagsPresent {
		patch.SetTags = true
		patch.Tags = req.Tags
	}
	tpl, err := pg.PatchPromptTemplate(id, patch)
	if err != nil {
		writePromptTemplateErr(w, err)
		return
	}
	writeJSON(w, http.StatusOK, tpl)
}

func (s *Server) pgDeletePromptTemplate(w http.ResponseWriter, r *http.Request) {
	pg := s.pg(w)
	if pg == nil {
		return
	}
	id, ok := pathInt(r, "id")
	if !ok || id <= 0 {
		writeErr(w, http.StatusBadRequest, "bad prompt template id")
		return
	}
	deleted, err := pg.DeletePromptTemplate(id)
	if err != nil {
		writePromptTemplateErr(w, err)
		return
	}
	if !deleted {
		writeErr(w, http.StatusNotFound, "prompt template not found")
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"deleted": id})
}

func (s *Server) pgDuplicatePromptTemplate(w http.ResponseWriter, r *http.Request) {
	pg := s.pg(w)
	if pg == nil {
		return
	}
	id, ok := pathInt(r, "id")
	if !ok || id <= 0 {
		writeErr(w, http.StatusBadRequest, "bad prompt template id")
		return
	}
	var req struct {
		Name string `json:"name"`
	}
	if err := decodeLimited(w, r, &req, maxPromptRollbackBodyBytes); err != nil && !errors.Is(err, io.EOF) {
		writeDecodeErr(w, err)
		return
	}
	if name := normalizePromptTemplateName(req.Name); utf8.RuneCountInString(name) > db.MaxPromptTemplateNameRunes {
		writeErr(w, http.StatusBadRequest, fmt.Sprintf("name 最多 %d 个字符", db.MaxPromptTemplateNameRunes))
		return
	}
	tpl, err := pg.DuplicatePromptTemplate(id, req.Name)
	if err != nil {
		writePromptTemplateErr(w, err)
		return
	}
	writeJSON(w, http.StatusCreated, tpl)
}

func (s *Server) pgResetPromptTemplate(w http.ResponseWriter, r *http.Request) {
	pg := s.pg(w)
	if pg == nil {
		return
	}
	id, ok := pathInt(r, "id")
	if !ok || id <= 0 {
		writeErr(w, http.StatusBadRequest, "bad prompt template id")
		return
	}
	tpl, err := pg.ResetBuiltinPromptTemplate(id)
	if err != nil {
		writePromptTemplateErr(w, err)
		return
	}
	writeJSON(w, http.StatusOK, tpl)
}

// --- Endpoint 11: GET /api/prompts/export ---

func (s *Server) pgExportPrompts(w http.ResponseWriter, r *http.Request) {
	pg := s.pg(w)
	if pg == nil {
		return
	}
	mode, ok := parsePromptModeQuery(r.URL.Query().Get("mode"))
	if !ok {
		writeErr(w, http.StatusBadRequest, "无效的模式参数 mode（仅支持 general、security 或 all）")
		return
	}
	includeBuiltin := parsePromptBoolQuery(r.URL.Query().Get("include_builtin_templates"))
	download := parsePromptBoolQuery(r.URL.Query().Get("download"))

	ags, err := pg.ListAgents()
	if err != nil {
		writeStoreErr(w, err)
		return
	}
	states, err := pg.ListAgentPromptStates()
	if err != nil {
		writeStoreErr(w, err)
		return
	}
	tplFilter := db.PromptTemplateFilter{}
	if mode != "all" {
		tplFilter.Mode = mode
	}
	templates, err := pg.ListPromptTemplates(tplFilter)
	if err != nil {
		writeStoreErr(w, err)
		return
	}

	packAgents := make([]PromptPackAgent, 0, len(ags))
	for _, a := range ags {
		if a == nil || !agent.PromptAgentMatchesMode(a.Key, mode) {
			continue
		}
		st := states[a.Key]
		defTmpl, hasDefault := agent.DefaultPromptForAgent(a.Key)
		entry := PromptPackAgent{
			Key:                a.Key,
			Mode:               agent.PromptAgentMode(a.Key),
			IsSystemCustomized: isSystemPromptCustomized(st.CurrentTemplate, defTmpl, hasDefault),
		}
		if st.CurrentTemplate != "" {
			sys := st.CurrentTemplate
			entry.SystemPrompt = &sys
		}
		if a.WrapupPrompt != "" {
			wp := a.WrapupPrompt
			entry.WrapupPrompt = &wp
		}
		if a.WrapupMaxTurns > 0 {
			wt := a.WrapupMaxTurns
			entry.WrapupMaxTurns = &wt
		}
		if a.TaskTimeoutWrapupPrompt != "" {
			twp := a.TaskTimeoutWrapupPrompt
			entry.TaskTimeoutWrapupPrompt = &twp
		}
		if a.TaskTimeoutWrapupMaxTurns > 0 {
			twt := a.TaskTimeoutWrapupMaxTurns
			entry.TaskTimeoutWrapupMaxTurns = &twt
		}
		packAgents = append(packAgents, entry)
	}

	seedBySlug := map[string]db.PromptTemplateInput{}
	for _, seed := range db.BuiltinPromptTemplates() {
		if seed.Slug != "" {
			seedBySlug[seed.Slug] = seed
		}
	}

	packTemplates := make([]PromptPackTemplate, 0, len(templates))
	for _, tpl := range templates {
		if tpl == nil {
			continue
		}
		if !includeBuiltin && tpl.IsBuiltin {
			seed, hasSeed := seedBySlug[tpl.Slug]
			if !builtinPromptTemplateModified(tpl, seed, hasSeed) {
				continue
			}
		}
		tags := tpl.Tags
		if tags == nil {
			tags = []string{}
		}
		packTemplates = append(packTemplates, PromptPackTemplate{
			Slug:        tpl.Slug,
			Mode:        tpl.Mode,
			Category:    tpl.Category,
			Name:        tpl.Name,
			Description: tpl.Description,
			Content:     tpl.Content,
			GoalHint:    tpl.GoalHint,
			Tags:        tags,
			SortOrder:   tpl.SortOrder,
		})
	}

	judgeCfg := s.safeJudgeConfig()
	judgePrompt := judgeCfg.Prompt
	pack := PromptPack{
		SchemaVersion: 1,
		ExportedAt:    time.Now().UTC().Format(time.RFC3339),
		Mode:          mode,
		Agents:        packAgents,
		Judge: &PromptPackJudge{
			Prompt:       &judgePrompt,
			IsCustomized: strings.TrimSpace(judgeCfg.Prompt) != strings.TrimSpace(intercept.DefaultJudgePrompt),
		},
		Templates: packTemplates,
	}

	if download {
		filename := fmt.Sprintf("artex-prompts-%s-%s.json", mode, time.Now().Format("20060102"))
		w.Header().Set("Content-Disposition", fmt.Sprintf("attachment; filename=%q", filename))
	}
	writeJSON(w, http.StatusOK, pack)
}

// --- Endpoint 12: POST /api/prompts/import ---

func importStatus(dryRun bool, kind string) string {
	if !dryRun {
		switch kind {
		case "create":
			return "created"
		case "update":
			return "updated"
		case "skip":
			return "skipped"
		default:
			return kind
		}
	}
	switch kind {
	case "create":
		return "would_create"
	case "update":
		return "would_update"
	case "skip":
		return "would_skip"
	default:
		return kind
	}
}

func truncateRunes(s string, max int) string {
	if max <= 0 {
		return ""
	}
	rs := []rune(s)
	if len(rs) <= max {
		return s
	}
	return string(rs[:max])
}

func uniqueImportedTemplateName(pg *db.DB, mode, baseName string, reserved map[string]map[string]struct{}) (string, error) {
	for n := 1; n <= 1000; n++ {
		suffix := " (导入)"
		if n > 1 {
			suffix = fmt.Sprintf(" (导入 %d)", n)
		}
		maxBase := db.MaxPromptTemplateNameRunes - utf8.RuneCountInString(suffix)
		trimmedBase := strings.TrimSpace(truncateRunes(baseName, maxBase))
		candidate := normalizePromptTemplateName(trimmedBase + suffix)
		nkey := strings.ToLower(candidate)
		if reserved[mode] != nil {
			if _, taken := reserved[mode][nkey]; taken {
				continue
			}
		}
		exist, err := pg.GetPromptTemplateByModeName(mode, candidate)
		if err != nil {
			return "", err
		}
		if exist == nil {
			return candidate, nil
		}
	}
	return "", fmt.Errorf("无法为模板生成唯一导入名称")
}

func (s *Server) pgImportPrompts(w http.ResponseWriter, r *http.Request) {
	pg := s.pg(w)
	if pg == nil {
		return
	}
	var req PromptPackImportRequest
	if err := decodeLimited(w, r, &req, maxPromptImportBodyBytes); err != nil {
		writeDecodeErr(w, err)
		return
	}
	if req.Pack.SchemaVersion != 1 {
		writeErr(w, http.StatusBadRequest, "不支持的提示词包版本，仅支持 schema_version=1")
		return
	}
	strategy := strings.ToLower(strings.TrimSpace(req.ConflictStrategy))
	if strategy == "" {
		strategy = "skip"
	}
	if strategy != "skip" && strategy != "overwrite" && strategy != "rename" {
		writeErr(w, http.StatusBadRequest, "无效的冲突策略 conflict_strategy（仅支持 skip、overwrite 或 rename）")
		return
	}
	if len(req.Pack.Agents) > maxPromptImportAgents {
		writeErr(w, http.StatusBadRequest, fmt.Sprintf("单次导入角色数量超过上限（最多 %d）", maxPromptImportAgents))
		return
	}
	if len(req.Pack.Templates) > maxPromptImportTemplates {
		writeErr(w, http.StatusBadRequest, fmt.Sprintf("单次导入模板数量超过上限（最多 %d）", maxPromptImportTemplates))
		return
	}

	ags, err := pg.ListAgents()
	if err != nil {
		writeStoreErr(w, err)
		return
	}
	states, err := pg.ListAgentPromptStates()
	if err != nil {
		writeStoreErr(w, err)
		return
	}
	agentMap := make(map[string]db.Agent, len(ags))
	for _, a := range ags {
		if a == nil {
			continue
		}
		agentMap[a.Key] = *a
	}

	var summary PromptPackImportSummary
	items := make([]PromptPackImportItem, 0, len(req.Pack.Agents)+len(req.Pack.Templates)+1)
	judgeFailed := false

	// 1. Agents (system prompt + wrapup + task-timeout wrapup)
	for _, entry := range req.Pack.Agents {
		key := strings.TrimSpace(entry.Key)
		if key == "" {
			summary.AgentsFailed++
			items = append(items, PromptPackImportItem{
				Kind:    "agent",
				Key:     key,
				Mode:    entry.Mode,
				Status:  "error",
				Message: "角色 key 不能为空",
			})
			continue
		}
		a, exists := agentMap[key]
		if !exists {
			summary.AgentsSkipped++
			items = append(items, PromptPackImportItem{
				Kind:    "agent",
				Key:     key,
				Mode:    entry.Mode,
				Status:  importStatus(req.DryRun, "skip"),
				Message: "目标系统中不存在该角色，已跳过",
			})
			continue
		}
		agentMode := agent.PromptAgentMode(a.Key)

		// Validate ALL fields for this agent before any DB mutation.
		var valErr string
		if entry.SystemPrompt != nil {
			if strings.ContainsRune(*entry.SystemPrompt, '\x00') {
				valErr = "系统提示词包含非法空字节"
			} else if utf8.RuneCountInString(*entry.SystemPrompt) > maxPromptTextRunes {
				valErr = fmt.Sprintf("系统提示词长度超过上限（最多 %d 字符）", maxPromptTextRunes)
			} else {
				vars, err := pg.PromptVars(a.ID)
				if err != nil {
					log.Printf("[prompts/import] load prompt vars for %s: %v", a.Key, err)
					valErr = "读取角色变量目录失败"
				} else if bad := validateTemplate(*entry.SystemPrompt, withGlobalVars(vars)); bad != "" {
					valErr = bad
				}
			}
		}
		if valErr == "" && entry.WrapupPrompt != nil {
			if strings.ContainsRune(*entry.WrapupPrompt, '\x00') {
				valErr = "单轮收尾提示词包含非法空字节"
			} else if utf8.RuneCountInString(*entry.WrapupPrompt) > maxPromptTextRunes {
				valErr = fmt.Sprintf("单轮收尾提示词长度超过上限（最多 %d 字符）", maxPromptTextRunes)
			}
		}
		if valErr == "" && entry.WrapupMaxTurns != nil && *entry.WrapupMaxTurns < 0 {
			valErr = "wrapup_max_turns 不能为负数"
		}
		if valErr == "" && entry.TaskTimeoutWrapupPrompt != nil {
			if strings.ContainsRune(*entry.TaskTimeoutWrapupPrompt, '\x00') {
				valErr = "任务级超时收尾提示词包含非法空字节"
			} else if utf8.RuneCountInString(*entry.TaskTimeoutWrapupPrompt) > maxPromptTextRunes {
				valErr = fmt.Sprintf("任务级超时收尾提示词长度超过上限（最多 %d 字符）", maxPromptTextRunes)
			}
		}
		if valErr == "" && entry.TaskTimeoutWrapupMaxTurns != nil && *entry.TaskTimeoutWrapupMaxTurns < 0 {
			valErr = "task_timeout_wrapup_max_turns 不能为负数"
		}
		if valErr != "" {
			summary.AgentsFailed++
			items = append(items, PromptPackImportItem{
				Kind:    "agent",
				Key:     a.Key,
				Mode:    agentMode,
				Status:  "error",
				Message: valErr,
			})
			continue
		}

		st := states[a.Key]
		sysChanged := entry.SystemPrompt != nil && *entry.SystemPrompt != st.CurrentTemplate
		wrapupPromptChanged := entry.WrapupPrompt != nil && *entry.WrapupPrompt != a.WrapupPrompt
		wrapupTurnsChanged := entry.WrapupMaxTurns != nil && *entry.WrapupMaxTurns != a.WrapupMaxTurns
		timeoutPromptVal := a.TaskTimeoutWrapupPrompt
		if entry.TaskTimeoutWrapupPrompt != nil {
			timeoutPromptVal = *entry.TaskTimeoutWrapupPrompt
		}
		timeoutTurnsVal := a.TaskTimeoutWrapupMaxTurns
		if entry.TaskTimeoutWrapupMaxTurns != nil {
			timeoutTurnsVal = *entry.TaskTimeoutWrapupMaxTurns
		}
		timeoutChanged := (entry.TaskTimeoutWrapupPrompt != nil && timeoutPromptVal != a.TaskTimeoutWrapupPrompt) ||
			(entry.TaskTimeoutWrapupMaxTurns != nil && timeoutTurnsVal != a.TaskTimeoutWrapupMaxTurns)

		if !sysChanged && !wrapupPromptChanged && !wrapupTurnsChanged && !timeoutChanged {
			summary.AgentsUnchanged++
			items = append(items, PromptPackImportItem{
				Kind:    "agent",
				Key:     a.Key,
				Mode:    agentMode,
				Status:  "unchanged",
				Message: "内容无变更",
			})
			continue
		}

		changedParts := make([]string, 0, 3)
		if sysChanged {
			changedParts = append(changedParts, "系统提示词")
		}
		if wrapupPromptChanged || wrapupTurnsChanged {
			changedParts = append(changedParts, "单轮收尾配置")
		}
		if timeoutChanged {
			changedParts = append(changedParts, "任务超时收尾配置")
		}

		if req.DryRun {
			summary.AgentsApplied++
			items = append(items, PromptPackImportItem{
				Kind:    "agent",
				Key:     a.Key,
				Mode:    agentMode,
				Status:  importStatus(true, "update"),
				Message: "将更新：" + strings.Join(changedParts, "、"),
			})
			continue
		}

		var applyErr error
		if sysChanged {
			if _, err := pg.SavePrompt(a.ID, *entry.SystemPrompt, "导入提示词包", "import"); err != nil {
				applyErr = err
			} else {
				st.CurrentTemplate = *entry.SystemPrompt
				states[a.Key] = st
			}
		}
		if applyErr == nil && wrapupPromptChanged {
			if err := pg.SetAgentWrapupPrompt(a.Key, *entry.WrapupPrompt); err != nil {
				applyErr = err
			} else {
				a.WrapupPrompt = *entry.WrapupPrompt
			}
		}
		if applyErr == nil && wrapupTurnsChanged {
			if err := pg.SetAgentWrapupMaxTurns(a.Key, *entry.WrapupMaxTurns); err != nil {
				applyErr = err
			} else {
				a.WrapupMaxTurns = *entry.WrapupMaxTurns
			}
		}
		if applyErr == nil && timeoutChanged {
			if err := pg.SetAgentTaskTimeoutWrapup(a.Key, timeoutPromptVal, timeoutTurnsVal); err != nil {
				applyErr = err
			} else {
				a.TaskTimeoutWrapupPrompt = timeoutPromptVal
				a.TaskTimeoutWrapupMaxTurns = timeoutTurnsVal
			}
		}
		if applyErr != nil {
			log.Printf("[prompts/import] apply agent %s: %v", a.Key, applyErr)
			summary.AgentsFailed++
			items = append(items, PromptPackImportItem{
				Kind:    "agent",
				Key:     a.Key,
				Mode:    agentMode,
				Status:  "error",
				Message: "保存角色提示词失败，请查看服务端日志",
			})
			continue
		}
		agentMap[a.Key] = a
		summary.AgentsApplied++
		items = append(items, PromptPackImportItem{
			Kind:    "agent",
			Key:     a.Key,
			Mode:    agentMode,
			Status:  importStatus(false, "update"),
			Message: "已更新：" + strings.Join(changedParts, "、"),
		})
	}

	// 2. Shared Guardrail LLM Judge prompt
	includeJudge := req.IncludeJudge == nil || *req.IncludeJudge
	if includeJudge && req.Pack.Judge != nil && req.Pack.Judge.Prompt != nil {
		rawPrompt := *req.Pack.Judge.Prompt
		if strings.ContainsRune(rawPrompt, '\x00') {
			judgeFailed = true
			items = append(items, PromptPackImportItem{
				Kind:    "judge",
				Key:     "llm_judge",
				Status:  "error",
				Message: "安全裁判提示词包含非法空字节",
			})
		} else if utf8.RuneCountInString(rawPrompt) > maxPromptTextRunes {
			judgeFailed = true
			items = append(items, PromptPackImportItem{
				Kind:    "judge",
				Key:     "llm_judge",
				Status:  "error",
				Message: fmt.Sprintf("安全裁判提示词长度超过上限（最多 %d 字符）", maxPromptTextRunes),
			})
		} else {
			curCfg := s.safeJudgeConfig()
			effectiveTarget := rawPrompt
			if strings.TrimSpace(effectiveTarget) == "" {
				effectiveTarget = intercept.DefaultJudgePrompt
			}
			if strings.TrimSpace(effectiveTarget) == strings.TrimSpace(curCfg.Prompt) {
				items = append(items, PromptPackImportItem{
					Kind:    "judge",
					Key:     "llm_judge",
					Status:  "unchanged",
					Message: "内容无变更",
				})
			} else if req.DryRun {
				summary.JudgeUpdated = true
				items = append(items, PromptPackImportItem{
					Kind:    "judge",
					Key:     "llm_judge",
					Status:  importStatus(true, "update"),
					Message: "将更新安全裁判提示词",
				})
			} else if s.m == nil || s.m.interceptor == nil {
				judgeFailed = true
				items = append(items, PromptPackImportItem{
					Kind:    "judge",
					Key:     "llm_judge",
					Status:  "error",
					Message: "安全裁判服务未初始化",
				})
			} else {
				curCfg.Prompt = rawPrompt
				if err := s.m.interceptor.SetJudgeConfig(curCfg); err != nil {
					log.Printf("[prompts/import] apply judge prompt: %v", err)
					judgeFailed = true
					items = append(items, PromptPackImportItem{
						Kind:    "judge",
						Key:     "llm_judge",
						Status:  "error",
						Message: "保存安全裁判提示词失败，请查看服务端日志",
					})
				} else {
					summary.JudgeUpdated = true
					items = append(items, PromptPackImportItem{
						Kind:    "judge",
						Key:     "llm_judge",
						Status:  importStatus(false, "update"),
						Message: "已更新安全裁判提示词",
					})
				}
			}
		}
	}

	// 3. Mode-scoped Prompt Templates
	reservedNames := map[string]map[string]struct{}{
		db.TaskModeGeneral:  {},
		db.TaskModeSecurity: {},
	}
	for _, entry := range req.Pack.Templates {
		displayKey := normalizePromptTemplateName(entry.Name)
		mode := strings.ToLower(strings.TrimSpace(entry.Mode))
		if mode != db.TaskModeGeneral && mode != db.TaskModeSecurity {
			summary.TemplatesFailed++
			items = append(items, PromptPackImportItem{
				Kind:    "template",
				Key:     displayKey,
				Mode:    entry.Mode,
				Status:  "error",
				Message: "无效的模板模式 mode（必须为 general 或 security）",
			})
			continue
		}
		if displayKey == "" || utf8.RuneCountInString(displayKey) > db.MaxPromptTemplateNameRunes {
			summary.TemplatesFailed++
			items = append(items, PromptPackImportItem{
				Kind:    "template",
				Key:     displayKey,
				Mode:    mode,
				Status:  "error",
				Message: fmt.Sprintf("模板名称不能为空且最多 %d 个字符", db.MaxPromptTemplateNameRunes),
			})
			continue
		}
		cat, err := normalizePromptTemplateCategory(entry.Category)
		if err != nil {
			summary.TemplatesFailed++
			items = append(items, PromptPackImportItem{
				Kind:    "template",
				Key:     displayKey,
				Mode:    mode,
				Status:  "error",
				Message: err.Error(),
			})
			continue
		}
		desc := strings.TrimSpace(stripPromptNUL(entry.Description))
		if utf8.RuneCountInString(desc) > db.MaxPromptTemplateDescRunes {
			summary.TemplatesFailed++
			items = append(items, PromptPackImportItem{
				Kind:    "template",
				Key:     displayKey,
				Mode:    mode,
				Status:  "error",
				Message: fmt.Sprintf("description 最多 %d 个字符", db.MaxPromptTemplateDescRunes),
			})
			continue
		}
		content := strings.TrimSpace(stripPromptNUL(entry.Content))
		if content == "" || utf8.RuneCountInString(content) > db.MaxPromptTemplateContentRunes {
			summary.TemplatesFailed++
			items = append(items, PromptPackImportItem{
				Kind:    "template",
				Key:     displayKey,
				Mode:    mode,
				Status:  "error",
				Message: fmt.Sprintf("模板内容不能为空且最多 %d 个字符", db.MaxPromptTemplateContentRunes),
			})
			continue
		}
		goalHint := strings.TrimSpace(stripPromptNUL(entry.GoalHint))
		if utf8.RuneCountInString(goalHint) > db.MaxPromptTemplateGoalHintRunes {
			summary.TemplatesFailed++
			items = append(items, PromptPackImportItem{
				Kind:    "template",
				Key:     displayKey,
				Mode:    mode,
				Status:  "error",
				Message: fmt.Sprintf("goal_hint 最多 %d 个字符", db.MaxPromptTemplateGoalHintRunes),
			})
			continue
		}
		cleanTags, err := normalizePromptTemplateTags(entry.Tags)
		if err != nil {
			summary.TemplatesFailed++
			items = append(items, PromptPackImportItem{
				Kind:    "template",
				Key:     displayKey,
				Mode:    mode,
				Status:  "error",
				Message: err.Error(),
			})
			continue
		}
		var sortOrderPtr *int
		createSortOrder := 100
		if entry.SortOrder > 0 {
			so := clampPromptSortOrder(entry.SortOrder)
			sortOrderPtr = &so
			createSortOrder = so
		} else if entry.SortOrder < 0 {
			so := 0
			sortOrderPtr = &so
			createSortOrder = 0
		}

		slug := strings.TrimSpace(stripPromptNUL(entry.Slug))
		var existing *db.PromptTemplate
		if slug != "" {
			existing, err = pg.GetPromptTemplateBySlug(slug)
			if err != nil {
				log.Printf("[prompts/import] lookup template slug %q: %v", slug, err)
				summary.TemplatesFailed++
				items = append(items, PromptPackImportItem{
					Kind:    "template",
					Key:     displayKey,
					Mode:    mode,
					Status:  "error",
					Message: "查询已有模板失败，请查看服务端日志",
				})
				continue
			}
			if existing != nil && existing.Mode != mode {
				summary.TemplatesFailed++
				items = append(items, PromptPackImportItem{
					Kind:    "template",
					Key:     displayKey,
					Mode:    mode,
					Status:  "error",
					Message: "模板 slug 对应的已有模板模式与导入 mode 不一致",
				})
				continue
			}
		}
		if existing == nil {
			existing, err = pg.GetPromptTemplateByModeName(mode, displayKey)
			if err != nil {
				log.Printf("[prompts/import] lookup template (%s,%q): %v", mode, displayKey, err)
				summary.TemplatesFailed++
				items = append(items, PromptPackImportItem{
					Kind:    "template",
					Key:     displayKey,
					Mode:    mode,
					Status:  "error",
					Message: "查询已有模板失败，请查看服务端日志",
				})
				continue
			}
		}

		nkey := strings.ToLower(displayKey)
		_, inPackConflict := reservedNames[mode][nkey]

		// No conflict in DB or earlier in this pack -> create.
		if existing == nil && !inPackConflict {
			if req.DryRun {
				reservedNames[mode][nkey] = struct{}{}
				summary.TemplatesCreated++
				items = append(items, PromptPackImportItem{
					Kind:    "template",
					Key:     displayKey,
					Mode:    mode,
					Status:  importStatus(true, "create"),
					Message: "将新建场景模板",
				})
				continue
			}
			so := createSortOrder
			created, err := pg.CreatePromptTemplate(db.PromptTemplateInput{
				Slug:        "",
				Mode:        mode,
				Category:    cat,
				Name:        displayKey,
				Description: desc,
				Content:     content,
				GoalHint:    goalHint,
				Tags:        cleanTags,
				IsBuiltin:   false,
				SortOrder:   &so,
			})
			if err != nil {
				log.Printf("[prompts/import] create template (%s,%q): %v", mode, displayKey, err)
				summary.TemplatesFailed++
				items = append(items, PromptPackImportItem{
					Kind:    "template",
					Key:     displayKey,
					Mode:    mode,
					Status:  "error",
					Message: "创建场景模板失败，请查看服务端日志",
				})
				continue
			}
			reservedNames[mode][strings.ToLower(created.Name)] = struct{}{}
			summary.TemplatesCreated++
			items = append(items, PromptPackImportItem{
				Kind:    "template",
				Key:     created.Name,
				Mode:    mode,
				Status:  importStatus(false, "create"),
				Message: "已新建场景模板",
			})
			continue
		}

		// Conflict handling: skip | overwrite | rename
		switch strategy {
		case "skip":
			summary.TemplatesSkipped++
			items = append(items, PromptPackImportItem{
				Kind:    "template",
				Key:     displayKey,
				Mode:    mode,
				Status:  importStatus(req.DryRun, "skip"),
				Message: "存在同名/同标识模板，已按策略跳过",
			})

		case "overwrite":
			targetSortOrder := createSortOrder
			if existing != nil && sortOrderPtr == nil {
				targetSortOrder = existing.SortOrder
			}
			if existing != nil && promptTemplateMatchesValues(existing, displayKey, cat, desc, content, goalHint, cleanTags, targetSortOrder) {
				summary.TemplatesSkipped++
				items = append(items, PromptPackImportItem{
					Kind:    "template",
					Key:     displayKey,
					Mode:    mode,
					Status:  "unchanged",
					Message: "内容无变更",
				})
				continue
			}
			if req.DryRun {
				summary.TemplatesUpdated++
				items = append(items, PromptPackImportItem{
					Kind:    "template",
					Key:     displayKey,
					Mode:    mode,
					Status:  importStatus(true, "update"),
					Message: "将覆盖已有模板",
				})
				continue
			}
			if existing == nil {
				// Re-fetch in case an earlier item in this same pack just created it.
				existing, err = pg.GetPromptTemplateByModeName(mode, displayKey)
				if err != nil || existing == nil {
					summary.TemplatesFailed++
					items = append(items, PromptPackImportItem{
						Kind:    "template",
						Key:     displayKey,
						Mode:    mode,
						Status:  "error",
						Message: "覆盖已有模板失败",
					})
					continue
				}
			}
			updated, err := pg.PatchPromptTemplate(existing.ID, db.PromptTemplatePatch{
				Category:    &cat,
				Name:        &displayKey,
				Description: &desc,
				Content:     &content,
				GoalHint:    &goalHint,
				Tags:        cleanTags,
				SetTags:     true,
				SortOrder:   sortOrderPtr,
			})
			if err != nil {
				log.Printf("[prompts/import] overwrite template id=%d (%s,%q): %v", existing.ID, mode, displayKey, err)
				summary.TemplatesFailed++
				msg := "覆盖已有模板失败，请查看服务端日志"
				if errors.Is(err, db.ErrPromptTemplateNameConflict) {
					msg = "同模式下目标名称与其他模板冲突"
				}
				items = append(items, PromptPackImportItem{
					Kind:    "template",
					Key:     displayKey,
					Mode:    mode,
					Status:  "error",
					Message: msg,
				})
				continue
			}
			summary.TemplatesUpdated++
			items = append(items, PromptPackImportItem{
				Kind:    "template",
				Key:     updated.Name,
				Mode:    mode,
				Status:  importStatus(false, "update"),
				Message: "已覆盖已有模板",
			})

		case "rename":
			renamed, err := uniqueImportedTemplateName(pg, mode, displayKey, reservedNames)
			if err != nil {
				log.Printf("[prompts/import] rename template (%s,%q): %v", mode, displayKey, err)
				summary.TemplatesFailed++
				items = append(items, PromptPackImportItem{
					Kind:    "template",
					Key:     displayKey,
					Mode:    mode,
					Status:  "error",
					Message: "无法生成不冲突的导入模板名称",
				})
				continue
			}
			if req.DryRun {
				reservedNames[mode][strings.ToLower(renamed)] = struct{}{}
				summary.TemplatesCreated++
				items = append(items, PromptPackImportItem{
					Kind:    "template",
					Key:     renamed,
					Mode:    mode,
					Status:  importStatus(true, "create"),
					Message: fmt.Sprintf("将重命名为「%s」并新建", renamed),
				})
				continue
			}
			so := createSortOrder
			created, err := pg.CreatePromptTemplate(db.PromptTemplateInput{
				Slug:        "",
				Mode:        mode,
				Category:    cat,
				Name:        renamed,
				Description: desc,
				Content:     content,
				GoalHint:    goalHint,
				Tags:        cleanTags,
				IsBuiltin:   false,
				SortOrder:   &so,
			})
			if err != nil {
				log.Printf("[prompts/import] create renamed template (%s,%q): %v", mode, renamed, err)
				summary.TemplatesFailed++
				items = append(items, PromptPackImportItem{
					Kind:    "template",
					Key:     renamed,
					Mode:    mode,
					Status:  "error",
					Message: "创建重命名模板失败，请查看服务端日志",
				})
				continue
			}
			reservedNames[mode][strings.ToLower(created.Name)] = struct{}{}
			summary.TemplatesCreated++
			items = append(items, PromptPackImportItem{
				Kind:    "template",
				Key:     created.Name,
				Mode:    mode,
				Status:  importStatus(false, "create"),
				Message: fmt.Sprintf("已重命名为「%s」并新建", created.Name),
			})
		}
	}

	writeJSON(w, http.StatusOK, PromptPackImportResult{
		DryRun:  req.DryRun,
		OK:      summary.AgentsFailed == 0 && summary.TemplatesFailed == 0 && !judgeFailed,
		Summary: summary,
		Items:   items,
	})
}
