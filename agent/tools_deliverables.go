package agent

import (
	"context"
	"encoding/json"
	"fmt"
	"log"
	"path"
	"path/filepath"
	"strings"
	"time"

	"github.com/Autumn-27/artex/db"
	actool "github.com/Autumn-27/norma/tool"
)

// DeliverableStore is the persistence interface for General Work Mode
// deliverables. *db.DB implements this directly; unit tests may supply an
// in-memory fake.
type DeliverableStore interface {
	CreateDeliverable(ctx context.Context, in db.CreateDeliverableInput) (*db.Deliverable, error)
	ListDeliverables(ctx context.Context, filter db.DeliverableFilter) ([]*db.Deliverable, error)
	GetDeliverable(ctx context.Context, id int64) (*db.Deliverable, error)
	CountDeliverablesByTask(ctx context.Context, taskID int64) (int, error)
}

// sanitizeArtifactPath validates that raw is a clean relative lexical path
// staying strictly inside the task work directory. Empty string is allowed
// (artifact_path is optional). Absolute paths, drive letters, UNC paths, NUL
// bytes, and ".." traversal segments are rejected; backslashes are normalized
// to forward slashes.
func sanitizeArtifactPath(raw string) (string, error) {
	s := strings.TrimSpace(raw)
	if s == "" {
		return "", nil
	}
	if strings.ContainsRune(s, 0) {
		return "", fmt.Errorf("artifact_path 不得包含 NUL 字节")
	}
	if strings.HasPrefix(s, "/") || strings.HasPrefix(s, "\\") {
		return "", fmt.Errorf("artifact_path 必须是相对任务工作目录的路径，禁止使用绝对路径或 UNC 路径: %q", raw)
	}
	if filepath.IsAbs(s) || filepath.VolumeName(s) != "" || (len(s) >= 2 && s[1] == ':') {
		return "", fmt.Errorf("artifact_path 必须是相对任务工作目录的路径，禁止包含盘符或绝对路径: %q", raw)
	}
	normalized := strings.ReplaceAll(s, "\\", "/")
	for _, seg := range strings.Split(normalized, "/") {
		if seg == ".." {
			return "", fmt.Errorf("artifact_path 不得包含路径穿越片段 \"..\": %q", raw)
		}
	}
	cleaned := path.Clean(normalized)
	if cleaned == "." || cleaned == ".." || strings.HasPrefix(cleaned, "../") || strings.HasPrefix(cleaned, "/") {
		return "", fmt.Errorf("artifact_path 必须指向任务工作目录内的有效相对文件路径: %q", raw)
	}
	return cleaned, nil
}

// SanitizeArtifactPath exposes artifact_path validation for callers outside package agent.
func SanitizeArtifactPath(raw string) (string, error) {
	return sanitizeArtifactPath(raw)
}

// ListDeliverablesTool exposes list_deliverables for cross-task or server callers.
func (t *ToolSet) ListDeliverablesTool() actool.CoreTool { return t.listDeliverables() }

// RecordDeliverableTool exposes record_deliverable for cross-task or server callers.
func (t *ToolSet) RecordDeliverableTool() actool.CoreTool { return t.recordDeliverable() }

// GeneralGoalsTools returns the domain tool set for General Mode goal decomposition
// (no pentest asset scope tool).
func (t *ToolSet) GeneralGoalsTools() []actool.CoreTool {
	return []actool.CoreTool{
		t.setGoals(),
		t.setConstraints(),
	}
}

// GeneralPlannerTools returns the domain tool set for the General Mode planner
// (orchestration, deliverables, facts, worker traces, milestone proof; zero pentest tools).
func (t *ToolSet) GeneralPlannerTools() []actool.CoreTool {
	return []actool.CoreTool{
		t.graphOverview(),
		t.listDeliverables(),
		t.recordDeliverable(),
		t.listFacts(),
		t.nodeDetail(),
		t.expandDigest(),
		t.getWorkerOutput(),
		t.getWorkerTrace(),
		t.listWorkerTraces(),
		t.searchAllWorkerTraces(),
		t.listGoals(),
		t.addIntent(),
		t.proveGoal(),
		t.goalMet(),
		t.killWorkTool(),
		t.steerWorkTool(),
	}
}

// GeneralWorkerTools returns the domain tool set for a General Mode worker
// (deliverables, facts, peer trace lookup; zero pentest asset/finding/traffic tools).
// SDK file/search/shell tools including MultiEdit/Glob/Grep are appended by Worker.execute.
func (t *ToolSet) GeneralWorkerTools() []actool.CoreTool {
	return []actool.CoreTool{
		t.listDeliverables(),
		t.recordDeliverable(),
		t.recordFact(),
		t.searchAllWorkerTraces(),
		t.getWorkerTrace(),
		t.nodeDetail(),
	}
}

// GeneralMainAgentTools returns the domain tool set for the General Mode human-in-the-loop
// commander (observability, deliverables, steering, goals & constraints; zero pentest tools).
func (t *ToolSet) GeneralMainAgentTools() []actool.CoreTool {
	return []actool.CoreTool{
		t.graphOverview(),
		t.listDeliverables(),
		t.recordDeliverable(),
		t.listFacts(),
		t.recordFact(),
		t.nodeDetail(),
		t.expandDigest(),
		t.getWorkerOutput(),
		t.getWorkerTrace(),
		t.searchAllWorkerTraces(),
		t.addHint(),
		t.addIntent(),
		t.steerWorkTool(),
		t.setGoals(),
		t.setConstraints(),
	}
}

func (t *ToolSet) recordDeliverable() actool.CoreTool {
	return writeTool("record_deliverable",
		"登记一项任务交付物/阶段产物（报告、代码变更、数据集、分析结论、文档或里程碑成果），写入交付物表并在探索图同步创建一个已关联的事实节点（返回 deliverable_id 与 node_id，规划者可直接用 node_id 调用 prove_goal 验收里程碑）。\n"+
			"- 每次产出有实质价值的交付物时立刻调用；大文件内容请先落盘到任务工作目录，再用 artifact_path 指向相对路径（禁止绝对路径或 .. 穿越），同时在 summary 写明关键结论、在 content_md 放精炼正文或完整摘要。\n"+
			"- 调用前可用 list_deliverables 检查是否已有同类交付物，避免重复登记。",
		obj(map[string]any{
			"title":         str("交付物标题（必填，简洁明确，如\"架构重构方案与测试报告\"、\"竞品技术对比分析\"）"),
			"kind":          str("交付物类型（默认 artifact）：report（调研/总结报告）| code（代码/补丁/测试）| dataset（数据表/采集结果）| analysis（数据分析/实验评估）| document（规范/设计/操作文档）| artifact（脚本/构建产物/图表）| milestone（阶段里程碑凭证）"),
			"summary":       str("核心摘要与关键结论（建议 1–3 句话，供规划者验收里程碑与报告汇总）"),
			"content_md":    str("可选：Markdown 格式的交付物正文或结构化要点；大文件请落盘并在 artifact_path 填写相对路径"),
			"artifact_path": str("可选：落盘产物相对任务工作目录的路径（如 i12/report.md、outputs/metrics.csv），禁止绝对路径、盘符或 .. 穿越"),
			"status":        str("可选：交付物状态（默认 final）：draft（草稿/半成品）| final（已完成）| verified（已独立核验通过）| archived（已归档）"),
			"intent_id":     idp("可选：产生本交付物的子任务意图 id（省略时在 worker 运行内自动归属当前意图）"),
			"metadata":      map[string]any{"type": "object", "description": "可选：结构化扩展元信息（如测试结果、指标、参考来源数量等 JSON 对象）"},
		}, "title"),
		func(ctx context.Context, in json.RawMessage) (actool.Result, error) {
			if t.deliverables == nil || t.taskID <= 0 {
				return actool.Errorf("record_deliverable 需要任务上下文与交付物存储：当前 agent 不在支持交付物持久化的任务内运行，无法登记交付物。"), nil
			}
			var a struct {
				Title        string          `json:"title"`
				Kind         string          `json:"kind"`
				Summary      string          `json:"summary"`
				ContentMD    string          `json:"content_md"`
				ArtifactPath string          `json:"artifact_path"`
				Status       string          `json:"status"`
				IntentID     json.RawMessage `json:"intent_id"`
				Metadata     json.RawMessage `json:"metadata"`
			}
			if len(in) > 0 {
				if err := json.Unmarshal(in, &a); err != nil {
					return actool.Errorf(fmt.Sprintf("record_deliverable 参数解析失败: %v", err)), nil
				}
			}
			title := strings.TrimSpace(a.Title)
			if title == "" {
				return actool.Errorf("title 不能为空"), nil
			}
			kind := strings.ToLower(strings.TrimSpace(a.Kind))
			if kind == "" {
				kind = db.DeliverableKindArtifact
			}
			if !db.ValidDeliverableKind(kind) {
				return actool.Errorf(fmt.Sprintf("无效的 kind=%q，允许值：report / code / dataset / analysis / document / artifact / milestone", a.Kind)), nil
			}
			status := strings.ToLower(strings.TrimSpace(a.Status))
			if status == "" {
				status = db.DeliverableStatusFinal
			}
			if !db.ValidDeliverableStatus(status) {
				return actool.Errorf(fmt.Sprintf("无效的 status=%q，允许值：draft / final / verified / archived", a.Status)), nil
			}
			artifactPath, err := sanitizeArtifactPath(a.ArtifactPath)
			if err != nil {
				return actool.Errorf(err.Error()), nil
			}
			var meta json.RawMessage
			if trimmedMeta := strings.TrimSpace(string(a.Metadata)); trimmedMeta != "" && trimmedMeta != "null" {
				var objCheck map[string]any
				if err := json.Unmarshal([]byte(trimmedMeta), &objCheck); err != nil {
					return actool.Errorf(fmt.Sprintf("metadata 必须是 JSON 对象: %v", err)), nil
				}
				meta = json.RawMessage(trimmedMeta)
			}

			summary := strings.TrimSpace(a.Summary)
			intentID := pid(a.IntentID)
			if intentID > 0 {
				if t.ts != nil {
					node, err := t.ts.GetNode(intentID)
					if err != nil || node == nil || node.Kind != db.KindIntent {
						return actool.Errorf("intent_id 必须是本任务的意图（关联任务意图只读）"), nil
					}
				}
			} else if t.ownerNode > 0 && t.ts != nil {
				if node, err := t.ts.GetNode(t.ownerNode); err == nil && node != nil && node.Kind == db.KindIntent {
					intentID = t.ownerNode
				}
			}

			var nodeIDPtr *int64
			if t.ts != nil {
				factSummary := fmt.Sprintf("[交付物:%s] %s", kind, title)
				if summary != "" {
					factSummary += " — " + summary
				}
				payload := map[string]any{
					"deliverable":       true,
					"deliverable_kind":  kind,
					"deliverable_title": title,
					"status":            status,
					"summary":           factSummary,
					"confidence":        "observed",
				}
				if summary != "" {
					payload["detail"] = summary
				}
				if artifactPath != "" {
					payload["artifact_path"] = artifactPath
				}
				nid, nerr := t.ts.AddNode(db.KindFact, payload, 5, "confirmed", t.worker, nil)
				if nerr != nil {
					return actool.Errorf(fmt.Sprintf("record_deliverable 创建关联探索节点失败: %v", nerr)), nil
				}
				nodeIDPtr = &nid
				if intentID > 0 {
					if lerr := t.ts.Link(intentID, db.RelYields, nid); lerr != nil {
						log.Printf("[tools] record_deliverable link intent=%d -> fact=%d failed: %v", intentID, nid, lerr)
					}
				}
			}

			var intentIDPtr *int64
			if intentID > 0 {
				v := intentID
				intentIDPtr = &v
			}
			d, err := t.deliverables.CreateDeliverable(ctx, db.CreateDeliverableInput{
				TaskID:       t.taskID,
				NodeID:       nodeIDPtr,
				IntentID:     intentIDPtr,
				Kind:         kind,
				Title:        title,
				Summary:      summary,
				ContentMD:    a.ContentMD,
				ArtifactPath: artifactPath,
				Status:       status,
				Worker:       t.worker,
				Metadata:     meta,
			})
			if err != nil {
				return actool.Errorf(fmt.Sprintf("record_deliverable 保存交付物失败: %v", err)), nil
			}
			t.writes.Deliverables++
			if t.notify != nil {
				t.notify()
			}

			res := map[string]any{
				"deliverable_id": d.ID,
				"kind":           d.Kind,
				"title":          d.Title,
				"status":         d.Status,
				"artifact_path":  d.ArtifactPath,
			}
			if d.NodeID != nil && *d.NodeID > 0 {
				res["node_id"] = *d.NodeID
			} else if nodeIDPtr != nil && *nodeIDPtr > 0 {
				res["node_id"] = *nodeIDPtr
			}
			return jsonResult(res)
		})
}

func (t *ToolSet) listDeliverables() actool.CoreTool {
	return readTool("list_deliverables",
		"列出本任务（以及只读关联源任务）已登记的交付物与产物清单；支持按 kind / status / 关键词过滤。默认仅返回摘要以节省上下文，需要完整 Markdown 正文时传 include_content=true。",
		obj(map[string]any{
			"kind":            str("可选：按交付物类型过滤（report / code / dataset / analysis / document / artifact / milestone）"),
			"status":          str("可选：按状态过滤（draft / final / verified / archived）"),
			"q":               str("可选：按标题或摘要关键词过滤（大小写不敏感）"),
			"limit":           intp("可选：最多返回条数（默认 50，上限 200）"),
			"include_content": map[string]any{"type": "boolean", "description": "可选：是否包含 content_md 正文（默认 false）"},
		}),
		func(ctx context.Context, in json.RawMessage) (actool.Result, error) {
			if t.deliverables == nil {
				return actool.Errorf("list_deliverables 不可用：当前未初始化交付物存储。"), nil
			}
			var a struct {
				Kind           string `json:"kind"`
				Status         string `json:"status"`
				Query          string `json:"q"`
				Limit          int    `json:"limit"`
				IncludeContent bool   `json:"include_content"`
			}
			if len(in) > 0 {
				if err := json.Unmarshal(in, &a); err != nil {
					return actool.Errorf(fmt.Sprintf("list_deliverables 参数解析失败: %v", err)), nil
				}
			}
			kind := strings.ToLower(strings.TrimSpace(a.Kind))
			if kind != "" && !db.ValidDeliverableKind(kind) {
				return actool.Errorf(fmt.Sprintf("无效的 kind=%q", a.Kind)), nil
			}
			status := strings.ToLower(strings.TrimSpace(a.Status))
			if status != "" && !db.ValidDeliverableStatus(status) {
				return actool.Errorf(fmt.Sprintf("无效的 status=%q", a.Status)), nil
			}
			limit := a.Limit
			if limit <= 0 {
				limit = 50
			}
			if limit > 200 {
				limit = 200
			}

			items, err := t.deliverables.ListDeliverables(ctx, db.DeliverableFilter{
				TaskID:         t.taskID,
				Kind:           kind,
				Status:         status,
				Query:          strings.TrimSpace(a.Query),
				Limit:          limit,
				IncludeContent: a.IncludeContent,
			})
			if err != nil {
				return actool.Errorf(fmt.Sprintf("list_deliverables 查询失败: %v", err)), nil
			}

			formatItem := func(d *db.Deliverable, inherited bool, sourceTaskID int64) map[string]any {
				m := map[string]any{
					"id":            d.ID,
					"task_id":       d.TaskID,
					"kind":          d.Kind,
					"title":         d.Title,
					"summary":       d.Summary,
					"artifact_path": d.ArtifactPath,
					"status":        d.Status,
					"worker":        d.Worker,
					"created_at":    d.CreatedAt.UTC().Format(time.RFC3339),
				}
				if d.NodeID != nil && *d.NodeID > 0 {
					m["node_id"] = *d.NodeID
				}
				if d.IntentID != nil && *d.IntentID > 0 {
					m["intent_id"] = *d.IntentID
				}
				if a.IncludeContent && d.ContentMD != "" {
					m["content_md"] = d.ContentMD
				}
				if inherited {
					m["inherited"] = true
					m["source_task_id"] = sourceTaskID
				}
				return m
			}

			rows := make([]map[string]any, 0, len(items))
			for _, d := range items {
				if d == nil {
					continue
				}
				rows = append(rows, formatItem(d, false, 0))
			}

			// Read-only inherited deliverables from direct source tasks (one level only).
			if t.ts != nil && len(rows) < limit {
				if sources, serr := t.ts.DirectSourceStores(); serr == nil && len(sources) > 0 {
					if len(sources) > db.MaxTaskSourceCount {
						sources = sources[:db.MaxTaskSourceCount]
					}
					for _, src := range sources {
						if len(rows) >= limit {
							break
						}
						if src.Task.TaskID <= 0 || src.Task.TaskID == t.taskID {
							continue
						}
						rem := limit - len(rows)
						inheritedItems, ierr := t.deliverables.ListDeliverables(ctx, db.DeliverableFilter{
							TaskID:         src.Task.TaskID,
							Kind:           kind,
							Status:         status,
							Query:          strings.TrimSpace(a.Query),
							Limit:          rem,
							IncludeContent: a.IncludeContent,
						})
						if ierr != nil {
							continue
						}
						for _, d := range inheritedItems {
							if d == nil || len(rows) >= limit {
								break
							}
							rows = append(rows, formatItem(d, true, src.Task.TaskID))
						}
					}
				}
			}

			return jsonResult(map[string]any{
				"deliverables": rows,
				"count":        len(rows),
			})
		})
}
