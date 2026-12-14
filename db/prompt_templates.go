package db

import (
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/jackc/pgx/v5/pgconn"
)

const (
	MaxPromptTemplateNameRunes     = 120
	MaxPromptTemplateDescRunes     = 600
	MaxPromptTemplateContentRunes  = 16000
	MaxPromptTemplateGoalHintRunes = 4000
	MaxPromptTemplateCategoryRunes = 32
	MaxPromptTemplateTags          = 16
	MaxPromptTemplateTagRunes      = 32

	PromptTemplateDefaultSortOrder = 100
	MaxPromptTemplateSortOrder     = 100000
)

var (
	ErrPromptTemplateInvalid      = errors.New("invalid prompt template")
	ErrPromptTemplateNotFound     = errors.New("prompt template not found")
	ErrPromptTemplateNameConflict = errors.New("prompt template name already exists")
	ErrPromptTemplateBuiltin      = errors.New("builtin prompt template cannot be deleted")
)

// PromptTemplate represents one reusable mode-scoped prompt preset stored in
// prompt_templates (F404 Dual-Mode Prompt Management).
type PromptTemplate struct {
	ID          int64     `json:"id"`
	Slug        string    `json:"slug,omitempty"`
	Mode        string    `json:"mode"`
	Category    string    `json:"category"`
	Name        string    `json:"name"`
	NKey        string    `json:"-"`
	Description string    `json:"description"`
	Content     string    `json:"content"`
	GoalHint    string    `json:"goal_hint"`
	Tags        []string  `json:"tags"`
	IsBuiltin   bool      `json:"is_builtin"`
	SortOrder   int       `json:"sort_order"`
	CreatedAt   time.Time `json:"created_at"`
	UpdatedAt   time.Time `json:"updated_at"`
}

// PromptTemplateInput holds fields for creating or fully replacing a prompt template.
type PromptTemplateInput struct {
	Slug        string // internal/seed only; user API always leaves empty
	Mode        string // "general" | "security"
	Category    string // normalized lowercase slug, default "custom"
	Name        string
	Description string
	Content     string
	GoalHint    string
	Tags        []string
	IsBuiltin   bool // internal/seed only; user API always false
	SortOrder   *int // nil -> 100
}

// PromptTemplatePatch updates only fields flagged as set. Tags uses an explicit
// SetTags flag so an omitted tags key preserves existing tags while [] clears them.
type PromptTemplatePatch struct {
	Mode        *string
	Category    *string
	Name        *string
	Description *string
	Content     *string
	GoalHint    *string
	Tags        []string
	SetTags     bool
	SortOrder   *int
}

// PromptTemplateFilter scopes ListPromptTemplates queries.
type PromptTemplateFilter struct {
	Mode     string // "" or "all" = all, or "general" | "security"
	Category string // "" or "all" = all
	Tag      string // "" = all (case-insensitive exact match in tags JSONB array)
	Query    string // "" = all (ILIKE on name/description/content/goal_hint with ESCAPE '\')
}

var promptTemplateCategoryRe = regexp.MustCompile(`^[a-z][a-z0-9_-]{0,31}$`)

const promptTemplateCols = `id, COALESCE(slug,''), mode, category, name, nkey, description, content, goal_hint, tags, is_builtin, sort_order, created_at, updated_at`

// NormalizePromptTemplateMode strictly requires an explicit "general" or "security"
// mode (case-insensitive, trimmed). Empty or unknown values return ErrPromptTemplateInvalid.
func NormalizePromptTemplateMode(raw string) (string, error) {
	s := strings.ToLower(strings.TrimSpace(utf8Clean(raw)))
	if s == "" {
		return "", fmt.Errorf("%w: mode is required", ErrPromptTemplateInvalid)
	}
	mode, err := NormalizeTaskMode(s)
	if err != nil {
		return "", fmt.Errorf("%w: %v", ErrPromptTemplateInvalid, err)
	}
	return mode, nil
}

// NormalizePromptTemplateCategory trims and lowercases a category slug.
// Empty input defaults to "custom". Non-empty values must match ^[a-z][a-z0-9_-]{0,31}$.
func NormalizePromptTemplateCategory(raw string) (string, error) {
	s := strings.ToLower(strings.TrimSpace(utf8Clean(raw)))
	if s == "" {
		return "custom", nil
	}
	if !promptTemplateCategoryRe.MatchString(s) {
		return "", fmt.Errorf("%w: invalid category %q", ErrPromptTemplateInvalid, raw)
	}
	return s, nil
}

// NormalizePromptTemplateName strips NUL/invalid UTF-8, collapses internal whitespace,
// validates non-empty and max rune count, and returns (displayName, lowercaseNKey, err).
func NormalizePromptTemplateName(raw string) (string, string, error) {
	name := promptTemplateDisplayName(raw)
	if name == "" {
		return "", "", fmt.Errorf("%w: name is required", ErrPromptTemplateInvalid)
	}
	if utf8.RuneCountInString(name) > MaxPromptTemplateNameRunes {
		return "", "", fmt.Errorf("%w: name exceeds %d characters", ErrPromptTemplateInvalid, MaxPromptTemplateNameRunes)
	}
	return name, strings.ToLower(name), nil
}

func promptTemplateDisplayName(raw string) string {
	return strings.Join(strings.Fields(utf8Clean(raw)), " ")
}

func promptTemplateNKey(raw string) string {
	return strings.ToLower(promptTemplateDisplayName(raw))
}

// NormalizePromptTemplateTags cleans, trims, validates max rune length per tag,
// deduplicates case-insensitively while preserving display casing, drops empties,
// and caps the slice at MaxPromptTemplateTags. Always returns a non-nil slice.
func NormalizePromptTemplateTags(raw []string) ([]string, error) {
	out := []string{}
	if len(raw) == 0 {
		return out, nil
	}
	seen := make(map[string]struct{}, len(raw))
	for _, item := range raw {
		s := strings.TrimSpace(utf8Clean(item))
		if s == "" {
			continue
		}
		if utf8.RuneCountInString(s) > MaxPromptTemplateTagRunes {
			return nil, fmt.Errorf("%w: tag exceeds %d characters", ErrPromptTemplateInvalid, MaxPromptTemplateTagRunes)
		}
		key := strings.ToLower(s)
		if _, dup := seen[key]; dup {
			continue
		}
		seen[key] = struct{}{}
		if len(out) < MaxPromptTemplateTags {
			out = append(out, s)
		}
	}
	return out, nil
}

// ClampPromptTemplateSortOrder bounds sort_order to [0, MaxPromptTemplateSortOrder].
func ClampPromptTemplateSortOrder(v int) int {
	if v < 0 {
		return 0
	}
	if v > MaxPromptTemplateSortOrder {
		return MaxPromptTemplateSortOrder
	}
	return v
}

// NormalizePromptTemplateInput validates and normalizes a PromptTemplateInput,
// returning the cleaned input alongside its lowercase nkey.
func NormalizePromptTemplateInput(in PromptTemplateInput) (PromptTemplateInput, string, error) {
	mode, err := NormalizePromptTemplateMode(in.Mode)
	if err != nil {
		return in, "", err
	}
	category, err := NormalizePromptTemplateCategory(in.Category)
	if err != nil {
		return in, "", err
	}
	name, nkey, err := NormalizePromptTemplateName(in.Name)
	if err != nil {
		return in, "", err
	}
	desc := strings.TrimSpace(utf8Clean(in.Description))
	if utf8.RuneCountInString(desc) > MaxPromptTemplateDescRunes {
		return in, "", fmt.Errorf("%w: description exceeds %d characters", ErrPromptTemplateInvalid, MaxPromptTemplateDescRunes)
	}
	content := strings.TrimSpace(utf8Clean(in.Content))
	if content == "" {
		return in, "", fmt.Errorf("%w: content is required", ErrPromptTemplateInvalid)
	}
	if utf8.RuneCountInString(content) > MaxPromptTemplateContentRunes {
		return in, "", fmt.Errorf("%w: content exceeds %d characters", ErrPromptTemplateInvalid, MaxPromptTemplateContentRunes)
	}
	goalHint := strings.TrimSpace(utf8Clean(in.GoalHint))
	if utf8.RuneCountInString(goalHint) > MaxPromptTemplateGoalHintRunes {
		return in, "", fmt.Errorf("%w: goal_hint exceeds %d characters", ErrPromptTemplateInvalid, MaxPromptTemplateGoalHintRunes)
	}
	tags, err := NormalizePromptTemplateTags(in.Tags)
	if err != nil {
		return in, "", err
	}
	sortOrder := PromptTemplateDefaultSortOrder
	if in.SortOrder != nil {
		sortOrder = ClampPromptTemplateSortOrder(*in.SortOrder)
	}
	in.Slug = strings.ToLower(strings.TrimSpace(utf8Clean(in.Slug)))
	in.Mode = mode
	in.Category = category
	in.Name = name
	in.Description = desc
	in.Content = content
	in.GoalHint = goalHint
	in.Tags = tags
	in.SortOrder = &sortOrder
	return in, nkey, nil
}

func normalizePromptTemplatePatch(patch PromptTemplatePatch) (PromptTemplatePatch, *string, error) {
	if patch.Mode == nil && patch.Category == nil && patch.Name == nil &&
		patch.Description == nil && patch.Content == nil && patch.GoalHint == nil &&
		!patch.SetTags && patch.SortOrder == nil {
		return patch, nil, fmt.Errorf("%w: no fields supplied", ErrPromptTemplateInvalid)
	}
	if patch.Mode != nil {
		mode, err := NormalizePromptTemplateMode(*patch.Mode)
		if err != nil {
			return patch, nil, err
		}
		patch.Mode = &mode
	}
	if patch.Category != nil {
		cat, err := NormalizePromptTemplateCategory(*patch.Category)
		if err != nil {
			return patch, nil, err
		}
		patch.Category = &cat
	}
	var nkey *string
	if patch.Name != nil {
		name, key, err := NormalizePromptTemplateName(*patch.Name)
		if err != nil {
			return patch, nil, err
		}
		patch.Name = &name
		nkey = &key
	}
	if patch.Description != nil {
		desc := strings.TrimSpace(utf8Clean(*patch.Description))
		if utf8.RuneCountInString(desc) > MaxPromptTemplateDescRunes {
			return patch, nil, fmt.Errorf("%w: description exceeds %d characters", ErrPromptTemplateInvalid, MaxPromptTemplateDescRunes)
		}
		patch.Description = &desc
	}
	if patch.Content != nil {
		content := strings.TrimSpace(utf8Clean(*patch.Content))
		if content == "" {
			return patch, nil, fmt.Errorf("%w: content is required", ErrPromptTemplateInvalid)
		}
		if utf8.RuneCountInString(content) > MaxPromptTemplateContentRunes {
			return patch, nil, fmt.Errorf("%w: content exceeds %d characters", ErrPromptTemplateInvalid, MaxPromptTemplateContentRunes)
		}
		patch.Content = &content
	}
	if patch.GoalHint != nil {
		goalHint := strings.TrimSpace(utf8Clean(*patch.GoalHint))
		if utf8.RuneCountInString(goalHint) > MaxPromptTemplateGoalHintRunes {
			return patch, nil, fmt.Errorf("%w: goal_hint exceeds %d characters", ErrPromptTemplateInvalid, MaxPromptTemplateGoalHintRunes)
		}
		patch.GoalHint = &goalHint
	}
	if patch.SetTags {
		tags, err := NormalizePromptTemplateTags(patch.Tags)
		if err != nil {
			return patch, nil, err
		}
		patch.Tags = tags
	}
	if patch.SortOrder != nil {
		v := ClampPromptTemplateSortOrder(*patch.SortOrder)
		patch.SortOrder = &v
	}
	return patch, nkey, nil
}

func marshalPromptTemplateTags(tags []string) ([]byte, error) {
	if tags == nil {
		tags = []string{}
	}
	b, err := json.Marshal(tags)
	if err != nil {
		return nil, err
	}
	return jsonbClean(b), nil
}

func escapePromptTemplateLike(s string) string {
	s = strings.ReplaceAll(s, `\`, `\\`)
	s = strings.ReplaceAll(s, `%`, `\%`)
	s = strings.ReplaceAll(s, `_`, `\_`)
	return s
}

func isPromptTemplateUniqueViolation(err error) bool {
	var pgErr *pgconn.PgError
	return errors.As(err, &pgErr) && pgErr.Code == "23505"
}

func scanPromptTemplate(row interface{ Scan(...any) error }) (PromptTemplate, error) {
	var t PromptTemplate
	var tagsRaw []byte
	if err := row.Scan(
		&t.ID, &t.Slug, &t.Mode, &t.Category, &t.Name, &t.NKey,
		&t.Description, &t.Content, &t.GoalHint, &tagsRaw,
		&t.IsBuiltin, &t.SortOrder, &t.CreatedAt, &t.UpdatedAt,
	); err != nil {
		return t, err
	}
	t.Tags = []string{}
	if len(tagsRaw) > 0 {
		if err := json.Unmarshal(tagsRaw, &t.Tags); err != nil {
			return t, err
		}
		if t.Tags == nil {
			t.Tags = []string{}
		}
	}
	return t, nil
}

func buildPromptTemplateWhere(filter PromptTemplateFilter) (string, []any, error) {
	conds := make([]string, 0, 4)
	args := make([]any, 0, 4)
	nextArg := func(v any) string {
		args = append(args, v)
		return fmt.Sprintf("$%d", len(args))
	}

	if rawMode := strings.ToLower(strings.TrimSpace(utf8Clean(filter.Mode))); rawMode != "" && rawMode != "all" {
		mode, err := NormalizePromptTemplateMode(rawMode)
		if err != nil {
			return "", nil, err
		}
		conds = append(conds, `mode = `+nextArg(mode))
	}
	if rawCat := strings.ToLower(strings.TrimSpace(utf8Clean(filter.Category))); rawCat != "" && rawCat != "all" {
		cat, err := NormalizePromptTemplateCategory(rawCat)
		if err != nil {
			return "", nil, err
		}
		conds = append(conds, `category = `+nextArg(cat))
	}
	if tag := strings.TrimSpace(utf8Clean(filter.Tag)); tag != "" {
		p := nextArg(tag)
		conds = append(conds, `EXISTS (SELECT 1 FROM jsonb_array_elements_text(tags) AS t(val) WHERE lower(t.val) = lower(`+p+`))`)
	}
	if q := strings.TrimSpace(utf8Clean(filter.Query)); q != "" {
		p := nextArg(`%` + escapePromptTemplateLike(q) + `%`)
		conds = append(conds, `(name ILIKE `+p+` ESCAPE '\' OR description ILIKE `+p+` ESCAPE '\' OR content ILIKE `+p+` ESCAPE '\' OR goal_hint ILIKE `+p+` ESCAPE '\')`)
	}
	if len(conds) == 0 {
		return "", args, nil
	}
	return ` WHERE ` + strings.Join(conds, ` AND `), args, nil
}

// BuiltinPromptTemplates returns a fresh copy of the 11 shipped dual-mode
// prompt templates (6 general + 5 authorized defensive security).
func BuiltinPromptTemplates() []PromptTemplateInput {
	return []PromptTemplateInput{
		// ── General Mode (6 templates) ───────────────────────────────────
		{
			Slug:        "gen-e2e-engineering",
			Mode:        TaskModeGeneral,
			Category:    "engineering",
			Name:        "端到端软件研发与测试交付",
			Description: "面向完整功能开发或模块重构任务，规范需求澄清、方案设计、代码实现、自动化测试与交付验收全流程。",
			Content: strings.Join([]string{
				"请围绕以下软件研发任务执行端到端设计与交付：",
				"",
				"1. 任务背景与目标：[待填写：说明需要新增的功能、重构的模块或解决的业务问题]",
				"2. 技术栈与代码仓库：[待填写：语言、框架、目标目录与兼容性约束]",
				"3. 架构与接口设计：先调研现有实现与调用链，明确边界与数据结构，保持向下兼容并避免破坏既有契约。",
				"4. 编码与质量标准：按最小变更原则分步实现，覆盖空值、并发与异常边界，代码风格与项目保持一致。",
				"5. 测试与验证闭环：补充单元测试与关键集成测试，执行构建、静态检查与回归测试并记录真实结果。",
				"6. 交付清单：汇总变更文件、关键设计取舍、测试结果与后续演进建议。",
			}, "\n"),
			GoalHint:  "完成目标功能或重构实现，通过构建、静态检查与自动化测试，并输出清晰的变更与验证说明。",
			Tags:      []string{"研发", "架构", "单测"},
			IsBuiltin: true,
			SortOrder: intp(10),
		},
		{
			Slug:        "gen-deep-research",
			Mode:        TaskModeGeneral,
			Category:    "research",
			Name:        "深度技术与竞品调研报告",
			Description: "系统化调研技术方案、开源框架或行业竞品，沉淀带证据来源的对比矩阵、风险评估与落地选型建议。",
			Content: strings.Join([]string{
				"请针对以下主题开展深度技术或竞品调研并输出结构化报告：",
				"",
				"1. 调研主题与决策问题：[待填写：选型方向、待对比方案或竞品清单]",
				"2. 核心评估维度：[待填写：性能、生态成熟度、维护成本、许可合规、可扩展性等]",
				"3. 一手证据核查：优先核对官方文档、版本发布记录、架构设计与公开基准数据，明确区分已验证事实与推断。",
				"4. 横向对比矩阵：使用统一口径整理对比表，逐项说明核心优势、适用边界与主要短板。",
				"5. 选型建议与落地路径：给出推荐方案、备选方案、分阶段试点步骤及关键风险缓解策略。",
				"6. 报告交付规范：输出结构清晰的 Markdown 调研报告，并附关键参考来源清单。",
			}, "\n"),
			GoalHint:  "产出包含一手证据来源、横向对比矩阵、选型结论与风险评估的完整调研报告。",
			Tags:      []string{"调研", "选型", "对比矩阵"},
			IsBuiltin: true,
			SortOrder: intp(20),
		},
		{
			Slug:        "gen-reproducible-data",
			Mode:        TaskModeGeneral,
			Category:    "data",
			Name:        "可复现数据分析与建模",
			Description: "强调数据清洗、统计检验、可复现脚本与图表结论闭环，适用于指标归因、实验评估与预测建模任务。",
			Content: strings.Join([]string{
				"请针对以下数据集执行可复现的数据分析与建模任务：",
				"",
				"1. 数据源与业务问题：[待填写：数据文件路径/字段说明及待回答的核心业务或指标问题]",
				"2. 数据质量审计：先核查样本规模、缺失值、异常值、重复记录与口径差异，固化清洗规则并记录剔除比例。",
				"3. 统计与建模分析：围绕核心假设开展分层对比、相关性或显著性检验，评估模型效果与过拟合风险。",
				"4. 可复现工程化：将清洗、计算、评估与制图步骤整理为可独立重跑的脚本，固定随机种子并附运行说明。",
				"5. 可视化与业务洞察：输出标注样本口径与单位的图表及汇总表，给出可执行建议与结论适用边界。",
			}, "\n"),
			GoalHint:  "产出可一键复现的分析脚本、清洗与统计校验结果、核心图表及基于数据的结论报告。",
			Tags:      []string{"数据", "统计", "可视化"},
			IsBuiltin: true,
			SortOrder: intp(30),
		},
		{
			Slug:        "gen-continuous-monitor",
			Mode:        TaskModeGeneral,
			Category:    "monitoring",
			Name:        "24h 持续巡检与变更跟踪",
			Description: "适用于跨时段持续运行的巡检、状态观测与变更跟踪任务，按里程碑沉淀基线对比、异常告警与阶段简报。",
			Content: strings.Join([]string{
				"请按持续巡检模式执行以下跟踪与观测任务：",
				"",
				"1. 巡检对象与关注指标：[待填写：目标服务、代码仓库、数据管道或外部动态及关注阈值]",
				"2. 初始基线建立：首轮采集并记录当前正常状态快照（版本、关键指标与清单），作为后续增量比对基准。",
				"3. 周期性核查与去重：每轮聚焦新增变更、指标漂移与异常状态，避免重复汇报无变化的正常项。",
				"4. 异常分级与线索沉淀：发现偏离基线时记录发生时间、影响范围与初步根因线索，按优先级排序。",
				"5. 阶段性里程碑简报：定期汇总状态总览、关键变更记录与建议跟进行动，保持上下文可追溯。",
			}, "\n"),
			GoalHint:  "建立可核对的基线快照，持续跟踪并记录关键变更与异常线索，按阶段产出清晰的巡检汇总报告。",
			Tags:      []string{"巡检", "监控", "长周期"},
			IsBuiltin: true,
			SortOrder: intp(40),
		},
		{
			Slug:        "gen-root-cause-debug",
			Mode:        TaskModeGeneral,
			Category:    "debugging",
			Name:        "复杂 Bug 根因排障与回归防护",
			Description: "通过最小复现、证据链排查与定点修复解决复杂线上或并发故障，并补齐自动化回归测试防止问题反复。",
			Content: strings.Join([]string{
				"请按系统化排障流程定位并修复以下缺陷：",
				"",
				"1. 故障现象与复现线索：[待填写：报错日志、触发步骤、出现频率及受影响模块]",
				"2. 最小复现构建：优先在本地或测试环境构造稳定复现路径，明确故障前后的输入与状态变化。",
				"3. 根因证据链分析：结合日志、堆栈、源码追踪与对照实验排除表象干扰，证实真正根因与触发机理。",
				"4. 最小副作用修复：针对根因实施定点修复，并排查同类调用路径是否存在相同隐患。",
				"5. 回归测试防护：新增覆盖该故障场景的自动化回归测试，确认修复后相关套件全部通过。",
			}, "\n"),
			GoalHint:  "定位并证实缺陷真实根因，完成最小副作用修复，补齐自动化回归测试且相关测试全部通过。",
			Tags:      []string{"排障", "根因", "回归测试"},
			IsBuiltin: true,
			SortOrder: intp(50),
		},
		{
			Slug:        "gen-tech-documentation",
			Mode:        TaskModeGeneral,
			Category:    "documentation",
			Name:        "高质量技术方案与接口文档",
			Description: "基于真实源码与运行契约编写技术架构设计、运维手册或 API 接口文档，确保字段、示例与实现零漂移。",
			Content: strings.Join([]string{
				"请基于真实代码与系统实现编写以下技术文档：",
				"",
				"1. 文档类型与目标读者：[待填写：架构设计文档 / API 手册 / 运维指南及目标读者角色]",
				"2. 覆盖模块与范围：[待填写：涉及的服务、核心源码目录、配置项或接口列表]",
				"3. 代码事实核对：逐一核实源码中的字段定义、默认值、错误码、状态流转与边界限制，杜绝臆造内容。",
				"4. 结构与可读性：补充架构或流程图、快速上手步骤、完整请求响应示例与排障常见问题。",
				"5. 一致性自检：核对文档中的所有命令、配置键与参数示例均与当前实现一致，输出可直接归档的 Markdown。",
			}, "\n"),
			GoalHint:  "产出结构完整、与当前代码实现严格一致的技术文档，涵盖架构说明、准确示例与注意事项。",
			Tags:      []string{"文档", "架构", "API"},
			IsBuiltin: true,
			SortOrder: intp(60),
		},

		// ── Security Mode (5 clean authorized defensive templates) ───────
		{
			Slug:        "sec-web-app-assessment",
			Mode:        TaskModeSecurity,
			Category:    "web",
			Name:        "授权 Web 应用安全评估",
			Description: "针对已获明确授权的 Web 应用开展非破坏性安全基线核查、输入校验与会话安全评估，并输出分级整改建议。",
			Content: strings.Join([]string{
				"请在明确授权范围内对目标 Web 应用开展合规安全评估：",
				"",
				"1. 授权评估范围：[待填写：已授权评估站点、测试账号、时间窗口及严禁触碰的业务边界]",
				"2. 应用结构梳理：盘点主要页面、认证与会话入口、核心表单及安全响应头配置现状。",
				"3. 重点安全基线核查：聚焦身份认证与会话保护、访问控制边界、输入输出安全编码及敏感配置暴露。",
				"4. 非破坏性验证准则：坚持只读优先与最小影响原则，严禁执行删除数据或影响服务可用性的操作。",
				"5. 证据与修复交付：为每项确认风险整理可复核记录、影响评级及可落地的代码与配置整改建议。",
			}, "\n"),
			GoalHint:  "在授权范围内完成 Web 应用关键安全基线与风险项核查，输出附带复核证据与修复建议的分级评估报告。",
			Tags:      []string{"授权评估", "Web", "合规"},
			IsBuiltin: true,
			SortOrder: intp(10),
		},
		{
			Slug:        "sec-api-authz-audit",
			Mode:        TaskModeSecurity,
			Category:    "api",
			Name:        "API 权限与业务逻辑审计",
			Description: "面向授权 REST/GraphQL 接口体系，重点核查身份鉴权、租户与角色隔离、对象级权限校验及状态流转完整性。",
			Content: strings.Join([]string{
				"请在授权范围内对目标 API 接口开展权限控制与业务逻辑安全审计：",
				"",
				"1. 审计对象与测试凭证：[待填写：API 基础地址、接口文档清单及不同角色的授权测试账号]",
				"2. 权限矩阵梳理：按角色与租户维度建立资源-操作权限矩阵，界定公开、普通与管理接口边界。",
				"3. 鉴权与隔离核查：核验令牌校验一致性、对象级权限校验、跨角色访问边界及敏感字段响应裁剪。",
				"4. 业务流转完整性审计：检查审批、配额、状态机转换与幂等控制是否存在校验缺失或边界疏漏。",
				"5. 架构级加固建议：按风险级别整理核查证据、根因归类及统一的鉴权中间件修复建议。",
			}, "\n"),
			GoalHint:  "梳理授权 API 权限矩阵并完成鉴权与业务流转合规核查，输出可验证的缺陷清单与架构级加固建议。",
			Tags:      []string{"API", "鉴权", "业务逻辑"},
			IsBuiltin: true,
			SortOrder: intp(20),
		},
		{
			Slug:        "sec-source-code-audit",
			Mode:        TaskModeSecurity,
			Category:    "code_audit",
			Name:        "源码白盒安全审计",
			Description: "通过源码静态审阅与数据流追踪，识别认证授权、输入处理、依赖组件与敏感凭据管理等代码级安全隐患。",
			Content: strings.Join([]string{
				"请对指定代码库开展白盒安全代码审计：",
				"",
				"1. 审计仓库与重点范围：[待填写：代码目录、语言框架、核心安全敏感模块及重点关注变更]",
				"2. 信任边界盘点：梳理外部输入入口（HTTP/RPC/文件/配置）、鉴权链路与高权限操作调用点。",
				"3. 数据流与安全编码审阅：重点检查查询参数化、文件路径边界、模板与序列化处理、凭据保护及并发安全。",
				"4. 依赖与配置基线核查：审查第三方组件版本风险、默认配置安全性及日志敏感数据脱敏机制。",
				"5. 精确修复交付：每项发现标注准确文件路径与行号、风险成因说明及可直接落地的安全代码修复方案。",
			}, "\n"),
			GoalHint:  "完成指定源码范围的白盒安全审计，输出精确定位到文件行号的风险清单、判定证据与代码修复建议。",
			Tags:      []string{"白盒审计", "代码安全", "修复建议"},
			IsBuiltin: true,
			SortOrder: intp(30),
		},
		{
			Slug:        "sec-exposure-inventory",
			Mode:        TaskModeSecurity,
			Category:    "asset_recon",
			Name:        "授权暴露面与资产梳理",
			Description: "在明确授权的资产边界内开展域名、服务端口、组件指纹与证书基线盘点，建立清晰的可维护资产台账。",
			Content: strings.Join([]string{
				"请在严格授权边界内开展暴露面与资产盘点：",
				"",
				"1. 授权资产边界：[待填写：已授权域名、网段、应用清单及明确排除的非授权目标]",
				"2. 资产发现与去重：严格限定在授权范围内梳理存活域名、站点入口、开放端口与服务协议。",
				"3. 服务与配置基线核查：记录服务组件版本、TLS 证书有效性、安全响应头及非预期暴露入口。",
				"4. 优先级分类：识别高关注度业务入口、过期证书与冗余暴露服务，按收敛优先级排序。",
				"5. 基线台账交付：输出去重后的结构化资产盘点表与暴露面收敛加固建议，支持后续周期性比对。",
			}, "\n"),
			GoalHint:  "在授权边界内完成资产与服务暴露面基线盘点，输出去重后的资产清单、配置观察项及收敛加固建议。",
			Tags:      []string{"资产梳理", "暴露面", "基线"},
			IsBuiltin: true,
			SortOrder: intp(40),
		},
		{
			Slug:        "sec-remediation-retest",
			Mode:        TaskModeSecurity,
			Category:    "retest",
			Name:        "安全修复复测与闭环验证",
			Description: "针对已提交整改的历史安全问题开展定向复测与回归核验，确认修复彻底生效且未引入旁路或功能回退。",
			Content: strings.Join([]string{
				"请对以下已完成整改的安全问题执行复测与闭环验证：",
				"",
				"1. 待复测问题清单：[待填写：问题编号、原始风险描述、修复版本及授权验证环境]",
				"2. 修复实现核对：对照整改说明与代码变更，核实修复点覆盖原始根因及同类关联接口。",
				"3. 定向回归验证：在授权环境按非破坏性方式逐条复核原始场景与关键边界变体，确认防御策略生效。",
				"4. 明确闭环结论：逐项判定为已彻底修复、部分修复需补充或未修复，并附带可追溯的核验记录。",
				"5. 巩固建议交付：汇总复测结果、遗留事项及预防回归的自动化安全单测或基线检查建议。",
			}, "\n"),
			GoalHint:  "逐条完成待复测安全问题的闭环核验，输出带明确结论、验证证据与残留风险说明的复测报告。",
			Tags:      []string{"复测", "闭环验证", "回归"},
			IsBuiltin: true,
			SortOrder: intp(50),
		},
	}
}

// BuiltinPromptTemplateBySlug returns a fresh copy of the built-in template
// matching slug, or (zero, false) when slug is not a shipped built-in.
func BuiltinPromptTemplateBySlug(slug string) (PromptTemplateInput, bool) {
	s := strings.ToLower(strings.TrimSpace(utf8Clean(slug)))
	if s == "" {
		return PromptTemplateInput{}, false
	}
	for _, item := range BuiltinPromptTemplates() {
		if item.Slug == s {
			return item, true
		}
	}
	return PromptTemplateInput{}, false
}

// SeedPromptTemplates idempotently seeds the 11 built-in prompt templates once
// per database (guarded by settings marker "prompt_templates_builtin_v1").
func (d *DB) SeedPromptTemplates() error {
	return d.seedBuiltinPromptTemplates()
}

func (d *DB) seedBuiltinPromptTemplates() error {
	_, err := d.runOnceSeedTx("prompt_templates_builtin_v1", "true", func(tx *sql.Tx) error {
		for _, raw := range BuiltinPromptTemplates() {
			in, nkey, err := NormalizePromptTemplateInput(raw)
			if err != nil {
				return fmt.Errorf("builtin prompt template %q: %w", raw.Slug, err)
			}
			tagsJSON, err := marshalPromptTemplateTags(in.Tags)
			if err != nil {
				return fmt.Errorf("builtin prompt template %q tags: %w", raw.Slug, err)
			}
			sortOrder := PromptTemplateDefaultSortOrder
			if in.SortOrder != nil {
				sortOrder = *in.SortOrder
			}
			if _, err := tx.Exec(`
INSERT INTO prompt_templates(
    slug, mode, category, name, nkey, description, content, goal_hint, tags, is_builtin, sort_order
)
VALUES (NULLIF($1,''), $2, $3, $4, $5, $6, $7, $8, $9::jsonb, $10, $11)
ON CONFLICT DO NOTHING`,
				in.Slug, in.Mode, in.Category, in.Name, nkey,
				in.Description, in.Content, in.GoalHint, string(tagsJSON), true, sortOrder,
			); err != nil {
				return fmt.Errorf("seed prompt template %q: %w", in.Slug, err)
			}
		}
		return nil
	})
	return err
}

// ListPromptTemplates returns prompt templates matching filter ordered by
// sort_order ASC, updated_at DESC, id ASC. Always returns a non-nil slice.
func (d *DB) ListPromptTemplates(filter PromptTemplateFilter) ([]*PromptTemplate, error) {
	where, args, err := buildPromptTemplateWhere(filter)
	if err != nil {
		return nil, err
	}
	query := `SELECT ` + promptTemplateCols + ` FROM prompt_templates` + where + ` ORDER BY sort_order ASC, updated_at DESC, id ASC`
	rows, err := d.Query(query, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []*PromptTemplate{}
	for rows.Next() {
		t, err := scanPromptTemplate(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, &t)
	}
	return out, rows.Err()
}

// GetPromptTemplate returns one prompt template by id, or (nil, nil) when not found.
func (d *DB) GetPromptTemplate(id int64) (*PromptTemplate, error) {
	if id <= 0 {
		return nil, nil
	}
	t, err := scanPromptTemplate(d.QueryRow(`SELECT `+promptTemplateCols+` FROM prompt_templates WHERE id=$1`, id))
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return &t, nil
}

// GetPromptTemplateBySlug returns one prompt template by slug, or (nil, nil) when not found.
func (d *DB) GetPromptTemplateBySlug(slug string) (*PromptTemplate, error) {
	s := strings.ToLower(strings.TrimSpace(utf8Clean(slug)))
	if s == "" {
		return nil, nil
	}
	t, err := scanPromptTemplate(d.QueryRow(`SELECT `+promptTemplateCols+` FROM prompt_templates WHERE slug=$1`, s))
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return &t, nil
}

// GetPromptTemplateByModeName looks up a template by (mode, normalized lowercase name),
// returning (nil, nil) when absent. Used for import conflict detection.
func (d *DB) GetPromptTemplateByModeName(mode, name string) (*PromptTemplate, error) {
	normMode, err := NormalizePromptTemplateMode(mode)
	if err != nil {
		return nil, err
	}
	nkey := promptTemplateNKey(name)
	if nkey == "" {
		return nil, nil
	}
	t, err := scanPromptTemplate(d.QueryRow(`SELECT `+promptTemplateCols+` FROM prompt_templates WHERE mode=$1 AND nkey=$2`, normMode, nkey))
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return &t, nil
}

// CreatePromptTemplate inserts a new prompt template, enforcing UNIQUE(mode, nkey)
// and mapping unique violations to ErrPromptTemplateNameConflict.
func (d *DB) CreatePromptTemplate(in PromptTemplateInput) (*PromptTemplate, error) {
	norm, nkey, err := NormalizePromptTemplateInput(in)
	if err != nil {
		return nil, err
	}
	tagsJSON, err := marshalPromptTemplateTags(norm.Tags)
	if err != nil {
		return nil, err
	}
	sortOrder := PromptTemplateDefaultSortOrder
	if norm.SortOrder != nil {
		sortOrder = *norm.SortOrder
	}
	t, err := scanPromptTemplate(d.QueryRow(`
INSERT INTO prompt_templates(
    slug, mode, category, name, nkey, description, content, goal_hint, tags, is_builtin, sort_order
)
VALUES (NULLIF($1,''), $2, $3, $4, $5, $6, $7, $8, $9::jsonb, $10, $11)
RETURNING `+promptTemplateCols,
		norm.Slug, norm.Mode, norm.Category, norm.Name, nkey,
		norm.Description, norm.Content, norm.GoalHint, string(tagsJSON), norm.IsBuiltin, sortOrder,
	))
	if isPromptTemplateUniqueViolation(err) {
		return nil, ErrPromptTemplateNameConflict
	}
	if err != nil {
		return nil, err
	}
	return &t, nil
}

// UpdatePromptTemplate replaces the editable fields of one prompt template by delegating
// to PatchPromptTemplate. Changing mode on a built-in template is rejected.
func (d *DB) UpdatePromptTemplate(id int64, in PromptTemplateInput) (*PromptTemplate, error) {
	norm, _, err := NormalizePromptTemplateInput(in)
	if err != nil {
		return nil, err
	}
	return d.PatchPromptTemplate(id, PromptTemplatePatch{
		Mode:        &norm.Mode,
		Category:    &norm.Category,
		Name:        &norm.Name,
		Description: &norm.Description,
		Content:     &norm.Content,
		GoalHint:    &norm.GoalHint,
		Tags:        norm.Tags,
		SetTags:     true,
		SortOrder:   norm.SortOrder,
	})
}

// PatchPromptTemplate atomically updates only supplied fields in one UPDATE ... RETURNING.
// Changing mode on a built-in template (is_builtin=true) is rejected with ErrPromptTemplateInvalid.
func (d *DB) PatchPromptTemplate(id int64, patch PromptTemplatePatch) (*PromptTemplate, error) {
	if id <= 0 {
		return nil, ErrPromptTemplateNotFound
	}
	patch, nkey, err := normalizePromptTemplatePatch(patch)
	if err != nil {
		return nil, err
	}
	tagsJSON, err := marshalPromptTemplateTags(patch.Tags)
	if err != nil {
		return nil, err
	}
	t, err := scanPromptTemplate(d.QueryRow(`
UPDATE prompt_templates
SET mode        = CASE WHEN $2  THEN $3::text  ELSE mode        END,
    category    = CASE WHEN $4  THEN $5::text  ELSE category    END,
    name        = CASE WHEN $6  THEN $7::text  ELSE name        END,
    nkey        = CASE WHEN $6  THEN $8::text  ELSE nkey        END,
    description = CASE WHEN $9  THEN $10::text ELSE description END,
    content     = CASE WHEN $11 THEN $12::text ELSE content     END,
    goal_hint   = CASE WHEN $13 THEN $14::text ELSE goal_hint   END,
    tags        = CASE WHEN $15 THEN $16::jsonb ELSE tags       END,
    sort_order  = CASE WHEN $17 THEN $18::int  ELSE sort_order  END
WHERE id = $1
  AND (NOT $2 OR NOT is_builtin OR mode = $3::text)
RETURNING `+promptTemplateCols,
		id,
		patch.Mode != nil, patch.Mode,
		patch.Category != nil, patch.Category,
		patch.Name != nil, patch.Name, nkey,
		patch.Description != nil, patch.Description,
		patch.Content != nil, patch.Content,
		patch.GoalHint != nil, patch.GoalHint,
		patch.SetTags, string(tagsJSON),
		patch.SortOrder != nil, patch.SortOrder,
	))
	if errors.Is(err, sql.ErrNoRows) {
		if patch.Mode != nil {
			var isBuiltin bool
			var curMode string
			checkErr := d.QueryRow(`SELECT is_builtin, mode FROM prompt_templates WHERE id=$1`, id).Scan(&isBuiltin, &curMode)
			if checkErr == nil && isBuiltin && curMode != *patch.Mode {
				return nil, fmt.Errorf("%w: cannot change mode of builtin prompt template", ErrPromptTemplateInvalid)
			}
			if checkErr != nil && !errors.Is(checkErr, sql.ErrNoRows) {
				return nil, checkErr
			}
		}
		return nil, ErrPromptTemplateNotFound
	}
	if isPromptTemplateUniqueViolation(err) {
		return nil, ErrPromptTemplateNameConflict
	}
	if err != nil {
		return nil, err
	}
	return &t, nil
}

// DeletePromptTemplate deletes a custom prompt template. Built-in templates cannot be
// deleted and return (false, ErrPromptTemplateBuiltin). Absent IDs return (false, nil).
func (d *DB) DeletePromptTemplate(id int64) (bool, error) {
	if id <= 0 {
		return false, nil
	}
	res, err := d.Exec(`DELETE FROM prompt_templates WHERE id=$1 AND NOT is_builtin`, id)
	if err != nil {
		return false, err
	}
	n, err := res.RowsAffected()
	if err != nil {
		return false, err
	}
	if n > 0 {
		return true, nil
	}
	var isBuiltin bool
	checkErr := d.QueryRow(`SELECT is_builtin FROM prompt_templates WHERE id=$1`, id).Scan(&isBuiltin)
	if errors.Is(checkErr, sql.ErrNoRows) {
		return false, nil
	}
	if checkErr != nil {
		return false, checkErr
	}
	if isBuiltin {
		return false, ErrPromptTemplateBuiltin
	}
	return false, nil
}

func formatDuplicatePromptTemplateName(base string, seq int) string {
	suffix := " (副本)"
	if seq >= 2 {
		suffix = fmt.Sprintf(" (副本 %d)", seq)
	}
	baseRunes := []rune(promptTemplateDisplayName(base))
	maxBase := MaxPromptTemplateNameRunes - utf8.RuneCountInString(suffix)
	if maxBase < 1 {
		maxBase = 1
	}
	if len(baseRunes) > maxBase {
		baseRunes = baseRunes[:maxBase]
	}
	prefix := strings.TrimSpace(string(baseRunes))
	if prefix == "" {
		prefix = "模板"
	}
	return prefix + suffix
}

// DuplicatePromptTemplate clones an existing template into a new custom row
// (is_builtin=false, slug=NULL, sort_order=100). When newName is empty, generates
// a unique "<orig> (副本)" / "<orig> (副本 2)" name within the same mode.
func (d *DB) DuplicatePromptTemplate(id int64, newName string) (*PromptTemplate, error) {
	if id <= 0 {
		return nil, ErrPromptTemplateNotFound
	}
	cleanedName := promptTemplateDisplayName(newName)
	if cleanedName != "" && utf8.RuneCountInString(cleanedName) > MaxPromptTemplateNameRunes {
		return nil, fmt.Errorf("%w: name exceeds %d characters", ErrPromptTemplateInvalid, MaxPromptTemplateNameRunes)
	}
	src, err := d.GetPromptTemplate(id)
	if err != nil {
		return nil, err
	}
	if src == nil {
		return nil, ErrPromptTemplateNotFound
	}
	cloneInput := func(name string) PromptTemplateInput {
		order := PromptTemplateDefaultSortOrder
		tags := append([]string(nil), src.Tags...)
		return PromptTemplateInput{
			Slug:        "",
			Mode:        src.Mode,
			Category:    src.Category,
			Name:        name,
			Description: src.Description,
			Content:     src.Content,
			GoalHint:    src.GoalHint,
			Tags:        tags,
			IsBuiltin:   false,
			SortOrder:   &order,
		}
	}
	if cleanedName != "" {
		return d.CreatePromptTemplate(cloneInput(cleanedName))
	}
	for seq := 1; seq <= 100; seq++ {
		cand := formatDuplicatePromptTemplateName(src.Name, seq)
		created, err := d.CreatePromptTemplate(cloneInput(cand))
		if errors.Is(err, ErrPromptTemplateNameConflict) {
			continue
		}
		return created, err
	}
	return nil, ErrPromptTemplateNameConflict
}

// ResetBuiltinPromptTemplate restores a built-in template's editable fields
// (name, category, description, content, goal_hint, tags, sort_order) from the
// code seed identified by its slug.
func (d *DB) ResetBuiltinPromptTemplate(id int64) (*PromptTemplate, error) {
	if id <= 0 {
		return nil, ErrPromptTemplateNotFound
	}
	cur, err := d.GetPromptTemplate(id)
	if err != nil {
		return nil, err
	}
	if cur == nil {
		return nil, ErrPromptTemplateNotFound
	}
	if !cur.IsBuiltin || strings.TrimSpace(cur.Slug) == "" {
		return nil, fmt.Errorf("%w: only builtin prompt templates can be reset", ErrPromptTemplateInvalid)
	}
	seed, ok := BuiltinPromptTemplateBySlug(cur.Slug)
	if !ok {
		return nil, fmt.Errorf("%w: unknown builtin prompt template slug %q", ErrPromptTemplateInvalid, cur.Slug)
	}
	norm, nkey, err := NormalizePromptTemplateInput(seed)
	if err != nil {
		return nil, err
	}
	tagsJSON, err := marshalPromptTemplateTags(norm.Tags)
	if err != nil {
		return nil, err
	}
	sortOrder := PromptTemplateDefaultSortOrder
	if norm.SortOrder != nil {
		sortOrder = *norm.SortOrder
	}
	t, err := scanPromptTemplate(d.QueryRow(`
UPDATE prompt_templates
SET category    = $2,
    name        = $3,
    nkey        = $4,
    description = $5,
    content     = $6,
    goal_hint   = $7,
    tags        = $8::jsonb,
    sort_order  = $9
WHERE id = $1 AND is_builtin = true
RETURNING `+promptTemplateCols,
		id, norm.Category, norm.Name, nkey,
		norm.Description, norm.Content, norm.GoalHint, string(tagsJSON), sortOrder,
	))
	if errors.Is(err, sql.ErrNoRows) {
		return nil, ErrPromptTemplateNotFound
	}
	if isPromptTemplateUniqueViolation(err) {
		return nil, ErrPromptTemplateNameConflict
	}
	if err != nil {
		return nil, err
	}
	return &t, nil
}
