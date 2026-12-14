package server

import (
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"net/http"
	"os"
	"path"
	"path/filepath"
	"strconv"
	"strings"

	"github.com/Autumn-27/artex/db"
)

const (
	settingGeneralSkillsSeeded = "general_skills_seeded_v1"
	maxDeliverableListLimit    = 500
	defaultDeliverableLimit    = 100
)

var (
	generalSkillAgentKeys = []string{
		"general_worker",
		"general_planner",
		"general_mainagent",
		"general_assistant",
	}
	builtinGeneralSkills = []string{
		"deep-research",
		"software-engineering",
		"data-analysis",
		"long-horizon-ops",
	}
)

// DeliverableDTO matches web/src/lib/types.ts Deliverable.
type DeliverableDTO struct {
	ID              int64           `json:"id"`
	TaskID          string          `json:"task_id"`
	TaskName        string          `json:"task_name,omitempty"`
	TaskDescription string          `json:"task_description,omitempty"`
	NodeID          *int64          `json:"node_id,omitempty"`
	IntentID        *int64          `json:"intent_id,omitempty"`
	Kind            string          `json:"kind"`
	Title           string          `json:"title"`
	Summary         string          `json:"summary"`
	ContentMD       string          `json:"content_md,omitempty"`
	ArtifactPath    string          `json:"artifact_path"`
	ArtifactExists  *bool           `json:"artifact_exists,omitempty"`
	Status          string          `json:"status"`
	Worker          string          `json:"worker"`
	Metadata        json.RawMessage `json:"metadata,omitempty"`
	Inherited       bool            `json:"inherited,omitempty"`
	SourceTaskID    string          `json:"source_task_id,omitempty"`
	CreatedAt       string          `json:"created_at"`
	UpdatedAt       string          `json:"updated_at"`
}

func (s *Server) registerDeliverables(mux *http.ServeMux) {
	mux.HandleFunc("GET /api/tasks/{id}/deliverables", s.listTaskDeliverables)
	mux.HandleFunc("POST /api/tasks/{id}/deliverables", s.createTaskDeliverable)
	mux.HandleFunc("GET /api/deliverables", s.listDeliverables)
	mux.HandleFunc("GET /api/deliverables/{id}", s.getDeliverable)
	mux.HandleFunc("PATCH /api/deliverables/{id}", s.updateDeliverable)
	mux.HandleFunc("DELETE /api/deliverables/{id}", s.deleteDeliverable)
}

func normalizeTaskModeOrDefault(raw string) string {
	if mode, err := db.NormalizeTaskMode(raw); err == nil {
		return mode
	}
	return db.TaskModeSecurity
}

// sanitizeDeliverableArtifactPath enforces a safe relative lexical path inside
// a task workspace directory (rejects absolute paths, drive prefixes, NUL bytes,
// and ".." traversal; normalizes "\" -> "/"). Empty string is allowed.
func sanitizeDeliverableArtifactPath(raw string) (string, error) {
	s := strings.TrimSpace(raw)
	if s == "" {
		return "", nil
	}
	if strings.ContainsRune(s, 0) {
		return "", fmt.Errorf("artifact_path 不能包含 NUL 字节")
	}
	s = strings.ReplaceAll(s, "\\", "/")
	if strings.HasPrefix(s, "/") {
		return "", fmt.Errorf("artifact_path 必须是任务工作区内的相对路径")
	}
	if len(s) >= 2 && s[1] == ':' {
		return "", fmt.Errorf("artifact_path 不能包含盘符或绝对路径")
	}
	for _, seg := range strings.Split(s, "/") {
		if seg == ".." {
			return "", fmt.Errorf("artifact_path 不允许包含路径穿越段 '..'")
		}
	}
	clean := path.Clean(s)
	if clean == "." || clean == ".." || strings.HasPrefix(clean, "../") || strings.HasPrefix(clean, "/") {
		return "", fmt.Errorf("artifact_path 非法")
	}
	return clean, nil
}

// deliverableArtifactExists checks whether artifactPath points to an existing
// file inside the task's workspace directory without following symlinks or
// Windows junctions outside the task directory.
func (s *Server) deliverableArtifactExists(taskID int64, artifactPath string) bool {
	if s == nil || s.m == nil || strings.TrimSpace(s.m.dir) == "" || taskID <= 0 {
		return false
	}
	clean, err := sanitizeDeliverableArtifactPath(artifactPath)
	if err != nil || clean == "" {
		return false
	}
	taskDir := filepath.Clean(filepath.Join(s.wsRoot(), "tasks", strconv.FormatInt(taskID, 10)))
	if realTaskDir, err := filepath.EvalSymlinks(taskDir); err == nil {
		taskDir = filepath.Clean(realTaskDir)
	}
	abs := filepath.Clean(filepath.Join(taskDir, filepath.FromSlash(clean)))
	if abs != taskDir && !strings.HasPrefix(abs, taskDir+string(os.PathSeparator)) {
		return false
	}
	real, ok := wsRealPath(taskDir, abs)
	if !ok {
		return false
	}
	st, err := os.Stat(real)
	return err == nil && !st.IsDir()
}

func deliverableDTO(d *db.Deliverable, inherited bool, sourceTaskID int64, artifactExists *bool) DeliverableDTO {
	if d == nil {
		return DeliverableDTO{}
	}
	var meta json.RawMessage
	if len(d.Metadata) > 0 && string(d.Metadata) != "{}" {
		meta = d.Metadata
	}
	dto := DeliverableDTO{
		ID:              d.ID,
		TaskID:          i64s(d.TaskID),
		TaskName:        d.TaskName,
		TaskDescription: d.TaskDescription,
		NodeID:          d.NodeID,
		IntentID:        d.IntentID,
		Kind:            d.Kind,
		Title:           d.Title,
		Summary:         d.Summary,
		ContentMD:       d.ContentMD,
		ArtifactPath:    d.ArtifactPath,
		ArtifactExists:  artifactExists,
		Status:          d.Status,
		Worker:          d.Worker,
		Metadata:        meta,
		Inherited:       inherited,
		CreatedAt:       rfc3339(d.CreatedAt),
		UpdatedAt:       rfc3339(d.UpdatedAt),
	}
	if inherited && sourceTaskID > 0 {
		dto.SourceTaskID = i64s(sourceTaskID)
	}
	return dto
}

func parseIncludeContent(raw string) bool {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case "1", "true", "yes":
		return true
	default:
		return false
	}
}

func parseDeliverableFilterParams(r *http.Request) (kind, status, q string, err error) {
	qVals := r.URL.Query()
	kind = strings.ToLower(strings.TrimSpace(qVals.Get("kind")))
	if kind != "" && !db.ValidDeliverableKind(kind) {
		return "", "", "", fmt.Errorf("无效的交付物类型 kind=%q", kind)
	}
	status = strings.ToLower(strings.TrimSpace(qVals.Get("status")))
	if status != "" && !db.ValidDeliverableStatus(status) {
		return "", "", "", fmt.Errorf("无效的交付物状态 status=%q", status)
	}
	q = strings.TrimSpace(qVals.Get("q"))
	return kind, status, q, nil
}

func writeDeliverableErr(w http.ResponseWriter, err error) {
	switch {
	case errors.Is(err, db.ErrDeliverableNotFound):
		writeErr(w, http.StatusNotFound, "交付物不存在")
	case errors.Is(err, db.ErrDeliverableInvalid):
		writeErr(w, http.StatusBadRequest, err.Error())
	default:
		writeStoreErr(w, err)
	}
}

func (s *Server) listTaskDeliverables(w http.ResponseWriter, r *http.Request) {
	pg := s.pg(w)
	if pg == nil {
		return
	}
	t, ok := s.m.Task(r.PathValue("id"))
	if !ok {
		writeErr(w, http.StatusNotFound, "task not found")
		return
	}
	taskID, err := strconv.ParseInt(t.ID, 10, 64)
	if err != nil || taskID <= 0 {
		writeErr(w, http.StatusBadRequest, "bad task id")
		return
	}
	kind, status, q, err := parseDeliverableFilterParams(r)
	if err != nil {
		writeErr(w, http.StatusBadRequest, err.Error())
		return
	}
	includeContent := parseIncludeContent(r.URL.Query().Get("include_content"))

	own, err := pg.ListDeliverables(r.Context(), db.DeliverableFilter{
		TaskID:         taskID,
		Kind:           kind,
		Status:         status,
		Query:          q,
		Limit:          maxDeliverableListLimit,
		IncludeContent: includeContent,
	})
	if err != nil {
		writeDeliverableErr(w, err)
		return
	}

	dtos := make([]DeliverableDTO, 0, len(own))
	for _, d := range own {
		dtos = append(dtos, deliverableDTO(d, false, 0, nil))
	}

	// Read-only inherited deliverables from direct source tasks.
	seenSources := map[int64]bool{taskID: true}
	for _, srcID := range t.lifecycleSnapshot().SourceTaskIDs {
		if srcID <= 0 || seenSources[srcID] {
			continue
		}
		seenSources[srcID] = true
		inheritedItems, ierr := pg.ListDeliverables(r.Context(), db.DeliverableFilter{
			TaskID:         srcID,
			Kind:           kind,
			Status:         status,
			Query:          q,
			Limit:          maxDeliverableListLimit,
			IncludeContent: includeContent,
		})
		if ierr != nil {
			log.Printf("[deliverables] load inherited source_task=%d for task=%d: %v", srcID, taskID, ierr)
			continue
		}
		for _, d := range inheritedItems {
			dtos = append(dtos, deliverableDTO(d, true, srcID, nil))
		}
	}

	writeJSON(w, http.StatusOK, map[string]any{"deliverables": dtos})
}

func (s *Server) createTaskDeliverable(w http.ResponseWriter, r *http.Request) {
	pg := s.pg(w)
	if pg == nil {
		return
	}
	t, ok := s.m.Task(r.PathValue("id"))
	if !ok {
		writeErr(w, http.StatusNotFound, "task not found")
		return
	}
	taskID, err := strconv.ParseInt(t.ID, 10, 64)
	if err != nil || taskID <= 0 {
		writeErr(w, http.StatusBadRequest, "bad task id")
		return
	}
	var req struct {
		Kind         string          `json:"kind"`
		Title        string          `json:"title"`
		Summary      string          `json:"summary"`
		ContentMD    string          `json:"content_md"`
		ArtifactPath string          `json:"artifact_path"`
		Status       string          `json:"status"`
		Worker       string          `json:"worker"`
		Metadata     json.RawMessage `json:"metadata"`
	}
	if err := decode(r, &req); err != nil {
		writeDecodeErr(w, err)
		return
	}
	if strings.TrimSpace(req.Title) == "" {
		writeErr(w, http.StatusBadRequest, "title 不能为空")
		return
	}
	kind := strings.ToLower(strings.TrimSpace(req.Kind))
	if kind != "" && !db.ValidDeliverableKind(kind) {
		writeErr(w, http.StatusBadRequest, fmt.Sprintf("无效的交付物类型 kind=%q", req.Kind))
		return
	}
	status := strings.ToLower(strings.TrimSpace(req.Status))
	if status != "" && !db.ValidDeliverableStatus(status) {
		writeErr(w, http.StatusBadRequest, fmt.Sprintf("无效的交付物状态 status=%q", req.Status))
		return
	}
	cleanPath, err := sanitizeDeliverableArtifactPath(req.ArtifactPath)
	if err != nil {
		writeErr(w, http.StatusBadRequest, err.Error())
		return
	}
	worker := strings.TrimSpace(req.Worker)
	if worker == "" {
		worker = "operator"
	}

	created, err := pg.CreateDeliverable(r.Context(), db.CreateDeliverableInput{
		TaskID:       taskID,
		Kind:         kind,
		Title:        req.Title,
		Summary:      req.Summary,
		ContentMD:    req.ContentMD,
		ArtifactPath: cleanPath,
		Status:       status,
		Worker:       worker,
		Metadata:     req.Metadata,
	})
	if err != nil {
		writeDeliverableErr(w, err)
		return
	}
	exists := s.deliverableArtifactExists(created.TaskID, created.ArtifactPath)
	writeJSON(w, http.StatusCreated, deliverableDTO(created, false, 0, &exists))
}

func (s *Server) listDeliverables(w http.ResponseWriter, r *http.Request) {
	pg := s.pg(w)
	if pg == nil {
		return
	}
	kind, status, q, err := parseDeliverableFilterParams(r)
	if err != nil {
		writeErr(w, http.StatusBadRequest, err.Error())
		return
	}
	var taskID int64
	if rawTID := strings.TrimSpace(r.URL.Query().Get("task_id")); rawTID != "" {
		parsed, perr := strconv.ParseInt(rawTID, 10, 64)
		if perr != nil || parsed <= 0 {
			writeErr(w, http.StatusBadRequest, "bad task_id")
			return
		}
		taskID = parsed
	}
	limit := defaultDeliverableLimit
	if rawLimit := strings.TrimSpace(r.URL.Query().Get("limit")); rawLimit != "" {
		parsed, perr := strconv.Atoi(rawLimit)
		if perr != nil || parsed <= 0 {
			writeErr(w, http.StatusBadRequest, "bad limit")
			return
		}
		if parsed > maxDeliverableListLimit {
			parsed = maxDeliverableListLimit
		}
		limit = parsed
	}
	offset := 0
	if rawOffset := strings.TrimSpace(r.URL.Query().Get("offset")); rawOffset != "" {
		parsed, perr := strconv.Atoi(rawOffset)
		if perr != nil || parsed < 0 {
			writeErr(w, http.StatusBadRequest, "bad offset")
			return
		}
		offset = parsed
	}
	includeContent := parseIncludeContent(r.URL.Query().Get("include_content"))

	filter := db.DeliverableFilter{
		TaskID:         taskID,
		Kind:           kind,
		Status:         status,
		Query:          q,
		Limit:          limit,
		Offset:         offset,
		IncludeContent: includeContent,
	}
	items, err := pg.ListDeliverables(r.Context(), filter)
	if err != nil {
		writeDeliverableErr(w, err)
		return
	}
	total := len(items)
	if offset > 0 || len(items) >= limit {
		if counted, cerr := pg.CountDeliverables(r.Context(), filter); cerr == nil {
			total = counted
		} else {
			total = offset + len(items)
		}
	}
	dtos := make([]DeliverableDTO, 0, len(items))
	for _, d := range items {
		dtos = append(dtos, deliverableDTO(d, false, 0, nil))
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"deliverables": dtos,
		"total":        total,
	})
}

func (s *Server) getDeliverable(w http.ResponseWriter, r *http.Request) {
	pg := s.pg(w)
	if pg == nil {
		return
	}
	id, ok := pathInt(r, "id")
	if !ok {
		writeErr(w, http.StatusBadRequest, "bad deliverable id")
		return
	}
	item, err := pg.GetDeliverable(r.Context(), id)
	if err != nil {
		writeDeliverableErr(w, err)
		return
	}
	exists := s.deliverableArtifactExists(item.TaskID, item.ArtifactPath)
	writeJSON(w, http.StatusOK, deliverableDTO(item, false, 0, &exists))
}

func (s *Server) updateDeliverable(w http.ResponseWriter, r *http.Request) {
	pg := s.pg(w)
	if pg == nil {
		return
	}
	id, ok := pathInt(r, "id")
	if !ok {
		writeErr(w, http.StatusBadRequest, "bad deliverable id")
		return
	}
	var req struct {
		Title        *string         `json:"title"`
		Summary      *string         `json:"summary"`
		ContentMD    *string         `json:"content_md"`
		ArtifactPath *string         `json:"artifact_path"`
		Kind         *string         `json:"kind"`
		Status       *string         `json:"status"`
		Metadata     json.RawMessage `json:"metadata"`
	}
	if err := decode(r, &req); err != nil {
		writeDecodeErr(w, err)
		return
	}
	hasMeta := len(strings.TrimSpace(string(req.Metadata))) > 0
	if req.Title == nil && req.Summary == nil && req.ContentMD == nil &&
		req.ArtifactPath == nil && req.Kind == nil && req.Status == nil && !hasMeta {
		writeErr(w, http.StatusBadRequest, "至少需要提供一个要更新的字段")
		return
	}
	patch := db.UpdateDeliverablePatch{
		Title:     req.Title,
		Summary:   req.Summary,
		ContentMD: req.ContentMD,
		Metadata:  req.Metadata,
	}
	if req.Title != nil && strings.TrimSpace(*req.Title) == "" {
		writeErr(w, http.StatusBadRequest, "title 不能为空")
		return
	}
	if req.Kind != nil {
		k := strings.ToLower(strings.TrimSpace(*req.Kind))
		if !db.ValidDeliverableKind(k) {
			writeErr(w, http.StatusBadRequest, fmt.Sprintf("无效的交付物类型 kind=%q", *req.Kind))
			return
		}
		patch.Kind = &k
	}
	if req.Status != nil {
		st := strings.ToLower(strings.TrimSpace(*req.Status))
		if !db.ValidDeliverableStatus(st) {
			writeErr(w, http.StatusBadRequest, fmt.Sprintf("无效的交付物状态 status=%q", *req.Status))
			return
		}
		patch.Status = &st
	}
	if req.ArtifactPath != nil {
		cleanPath, perr := sanitizeDeliverableArtifactPath(*req.ArtifactPath)
		if perr != nil {
			writeErr(w, http.StatusBadRequest, perr.Error())
			return
		}
		patch.ArtifactPath = &cleanPath
	}

	updated, err := pg.UpdateDeliverable(r.Context(), id, patch)
	if err != nil {
		writeDeliverableErr(w, err)
		return
	}
	exists := s.deliverableArtifactExists(updated.TaskID, updated.ArtifactPath)
	writeJSON(w, http.StatusOK, deliverableDTO(updated, false, 0, &exists))
}

func (s *Server) deleteDeliverable(w http.ResponseWriter, r *http.Request) {
	pg := s.pg(w)
	if pg == nil {
		return
	}
	id, ok := pathInt(r, "id")
	if !ok {
		writeErr(w, http.StatusBadRequest, "bad deliverable id")
		return
	}
	if err := pg.DeleteDeliverable(r.Context(), id); err != nil {
		writeDeliverableErr(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"deleted": id})
}

// seedGeneralSkillBindings grants first-boot visibility of the 4 built-in
// General Work Mode skills ONLY to the general_* built-in agents (never modifying
// any security-mode agent's skill visibility). Guarded by a settings migration
// flag so operator edits after first boot are always preserved across restarts.
func (s *Server) seedGeneralSkillBindings() {
	if s == nil || s.m == nil || s.m.pg == nil {
		return
	}
	pg := s.m.pg
	v, ok, err := pg.GetSetting(settingGeneralSkillsSeeded)
	if err != nil {
		log.Printf("[skills] 读取 %s 失败，跳过本轮通用技能绑定播种: %v", settingGeneralSkillsSeeded, err)
		return
	}
	if ok && strings.TrimSpace(v) != "" {
		return
	}
	allOK := true
	for _, agentKey := range generalSkillAgentKeys {
		a, aerr := pg.GetAgentByKey(agentKey)
		if aerr != nil || a == nil {
			log.Printf("[skills] 通用技能播种跳过 agent=%s（尚未就绪: %v）", agentKey, aerr)
			allOK = false
			continue
		}
		for _, skillName := range builtinGeneralSkills {
			if serr := pg.ToggleSkillVisibility(a.ID, skillName, true); serr != nil {
				log.Printf("[skills] 绑定通用技能 %s -> %s 失败: %v", skillName, agentKey, serr)
				allOK = false
			}
		}
	}
	if allOK {
		if err := pg.SetSetting(settingGeneralSkillsSeeded, "1"); err != nil {
			log.Printf("[skills] 写入 %s 标记失败: %v", settingGeneralSkillsSeeded, err)
		}
	}
}
