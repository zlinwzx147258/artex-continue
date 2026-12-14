package db

import (
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"
	"unicode/utf8"
)

func TestF404SchemaPromptTemplatesDDL(t *testing.T) {
	for _, snippet := range []string{
		"-- O. 双模式提示词模板库",
		"CREATE TABLE IF NOT EXISTS prompt_templates",
		"CHECK (mode IN ('general', 'security'))",
		"UNIQUE (mode, nkey)",
		"CREATE INDEX IF NOT EXISTS idx_prompt_templates_mode_sort ON prompt_templates(mode, sort_order ASC, id ASC);",
		"trg_prompt_templates_upd",
	} {
		if !strings.Contains(schemaSQL, snippet) {
			t.Errorf("schema.sql missing expected F404 DDL snippet: %q", snippet)
		}
	}
}

func TestF404BuiltinPromptTemplatesCatalog(t *testing.T) {
	items := BuiltinPromptTemplates()
	if len(items) != 11 {
		t.Fatalf("BuiltinPromptTemplates len=%d, want 11", len(items))
	}

	type wantMeta struct {
		mode      string
		category  string
		name      string
		sortOrder int
		tags      []string
	}
	expected := map[string]wantMeta{
		"gen-e2e-engineering":    {TaskModeGeneral, "engineering", "端到端软件研发与测试交付", 10, []string{"研发", "架构", "单测"}},
		"gen-deep-research":      {TaskModeGeneral, "research", "深度技术与竞品调研报告", 20, []string{"调研", "选型", "对比矩阵"}},
		"gen-reproducible-data":  {TaskModeGeneral, "data", "可复现数据分析与建模", 30, []string{"数据", "统计", "可视化"}},
		"gen-continuous-monitor": {TaskModeGeneral, "monitoring", "24h 持续巡检与变更跟踪", 40, []string{"巡检", "监控", "长周期"}},
		"gen-root-cause-debug":   {TaskModeGeneral, "debugging", "复杂 Bug 根因排障与回归防护", 50, []string{"排障", "根因", "回归测试"}},
		"gen-tech-documentation": {TaskModeGeneral, "documentation", "高质量技术方案与接口文档", 60, []string{"文档", "架构", "API"}},
		"sec-web-app-assessment": {TaskModeSecurity, "web", "授权 Web 应用安全评估", 10, []string{"授权评估", "Web", "合规"}},
		"sec-api-authz-audit":    {TaskModeSecurity, "api", "API 权限与业务逻辑审计", 20, []string{"API", "鉴权", "业务逻辑"}},
		"sec-source-code-audit":  {TaskModeSecurity, "code_audit", "源码白盒安全审计", 30, []string{"白盒审计", "代码安全", "修复建议"}},
		"sec-exposure-inventory": {TaskModeSecurity, "asset_recon", "授权暴露面与资产梳理", 40, []string{"资产梳理", "暴露面", "基线"}},
		"sec-remediation-retest": {TaskModeSecurity, "retest", "安全修复复测与闭环验证", 50, []string{"复测", "闭环验证", "回归"}},
	}

	var genCount, secCount int
	seenSlug := map[string]struct{}{}
	for _, it := range items {
		if _, dup := seenSlug[it.Slug]; dup {
			t.Fatalf("duplicate builtin slug %q", it.Slug)
		}
		seenSlug[it.Slug] = struct{}{}

		want, ok := expected[it.Slug]
		if !ok {
			t.Errorf("unexpected builtin slug %q", it.Slug)
			continue
		}
		if it.Mode != want.mode {
			t.Errorf("%s mode=%q, want %q", it.Slug, it.Mode, want.mode)
		}
		if it.Mode == TaskModeGeneral {
			genCount++
		} else if it.Mode == TaskModeSecurity {
			secCount++
		}
		if it.Category != want.category {
			t.Errorf("%s category=%q, want %q", it.Slug, it.Category, want.category)
		}
		if it.Name != want.name {
			t.Errorf("%s name=%q, want %q", it.Slug, it.Name, want.name)
		}
		if !it.IsBuiltin {
			t.Errorf("%s IsBuiltin=false, want true", it.Slug)
		}
		if it.SortOrder == nil || *it.SortOrder != want.sortOrder {
			t.Errorf("%s SortOrder=%v, want %d", it.Slug, it.SortOrder, want.sortOrder)
		}
		if strings.Join(it.Tags, ",") != strings.Join(want.tags, ",") {
			t.Errorf("%s tags=%v, want %v", it.Slug, it.Tags, want.tags)
		}
		if strings.TrimSpace(it.Description) == "" || strings.TrimSpace(it.GoalHint) == "" {
			t.Errorf("%s description and goal_hint must be non-empty", it.Slug)
		}
		if !strings.Contains(it.Content, "[待填写：") || strings.Count(it.Content, "\n") < 4 {
			t.Errorf("%s content must be structured multi-line with placeholders", it.Slug)
		}
		if _, _, err := NormalizePromptTemplateInput(it); err != nil {
			t.Errorf("%s failed NormalizePromptTemplateInput: %v", it.Slug, err)
		}
	}
	if genCount != 6 || secCount != 5 {
		t.Fatalf("builtin counts general=%d security=%d, want 6/5", genCount, secCount)
	}

	// Fresh-copy isolation: mutating returned items must not mutate subsequent calls.
	items[0].Name = "mutated"
	items[0].Tags[0] = "mutated-tag"
	*items[0].SortOrder = 999
	fresh, ok := BuiltinPromptTemplateBySlug("  GEN-E2E-ENGINEERING ")
	if !ok {
		t.Fatal("BuiltinPromptTemplateBySlug failed case-insensitive lookup")
	}
	if fresh.Name != "端到端软件研发与测试交付" || fresh.Tags[0] != "研发" || *fresh.SortOrder != 10 {
		t.Fatalf("BuiltinPromptTemplates returned shared mutable state: %+v", fresh)
	}
	if _, ok := BuiltinPromptTemplateBySlug("nonexistent-slug"); ok {
		t.Fatal("BuiltinPromptTemplateBySlug must return false for unknown slug")
	}
	if _, ok := BuiltinPromptTemplateBySlug("   "); ok {
		t.Fatal("BuiltinPromptTemplateBySlug must return false for blank slug")
	}
}

func TestF404PromptTemplateNormalizationAndValidation(t *testing.T) {
	// Strict mode normalization (empty must be rejected, unlike NormalizeTaskMode).
	for _, tc := range []struct {
		raw     string
		want    string
		wantErr bool
	}{
		{"general", TaskModeGeneral, false},
		{" GENERAL ", TaskModeGeneral, false},
		{"security", TaskModeSecurity, false},
		{"Security\t", TaskModeSecurity, false},
		{"", "", true},
		{"   ", "", true},
		{"all", "", true},
		{"shared", "", true},
		{"pentest", "", true},
	} {
		got, err := NormalizePromptTemplateMode(tc.raw)
		if tc.wantErr {
			if !errors.Is(err, ErrPromptTemplateInvalid) {
				t.Errorf("NormalizePromptTemplateMode(%q) err=%v, want ErrPromptTemplateInvalid", tc.raw, err)
			}
			continue
		}
		if err != nil || got != tc.want {
			t.Errorf("NormalizePromptTemplateMode(%q)=(%q,%v), want (%q,nil)", tc.raw, got, err, tc.want)
		}
	}

	// Category normalization.
	if cat, err := NormalizePromptTemplateCategory("   "); err != nil || cat != "custom" {
		t.Fatalf("empty category=(%q,%v), want (custom,nil)", cat, err)
	}
	if cat, err := NormalizePromptTemplateCategory(" Code_Audit-1 "); err != nil || cat != "code_audit-1" {
		t.Fatalf("valid category=(%q,%v), want (code_audit-1,nil)", cat, err)
	}
	for _, badCat := range []string{"1digit", "-dash", "bad space", "中文", strings.Repeat("a", MaxPromptTemplateCategoryRunes+1)} {
		if _, err := NormalizePromptTemplateCategory(badCat); !errors.Is(err, ErrPromptTemplateInvalid) {
			t.Errorf("NormalizePromptTemplateCategory(%q) err=%v, want ErrPromptTemplateInvalid", badCat, err)
		}
	}

	// Name whitespace collapse, NUL cleaning, and rune length.
	name, nkey, err := NormalizePromptTemplateName("  API\x00  Audit\t\nTemplate  ")
	if err != nil || name != "API Audit Template" || nkey != "api audit template" {
		t.Fatalf("NormalizePromptTemplateName=(%q,%q,%v)", name, nkey, err)
	}
	if _, _, err := NormalizePromptTemplateName("  \x00 "); !errors.Is(err, ErrPromptTemplateInvalid) {
		t.Fatalf("blank name err=%v, want ErrPromptTemplateInvalid", err)
	}
	if _, _, err := NormalizePromptTemplateName(strings.Repeat("测", MaxPromptTemplateNameRunes+1)); !errors.Is(err, ErrPromptTemplateInvalid) {
		t.Fatalf("oversized name err=%v, want ErrPromptTemplateInvalid", err)
	}

	// Tags: trim, drop empty, case-insensitive dedup preserving display casing, cap at 16, reject >32 runes.
	tags, err := NormalizePromptTemplateTags([]string{"  API ", "api", "", "\x00", "Web", "WEB"})
	if err != nil || strings.Join(tags, ",") != "API,Web" {
		t.Fatalf("NormalizePromptTemplateTags=(%v,%v), want [API Web]", tags, err)
	}
	emptyTags, err := NormalizePromptTemplateTags(nil)
	if err != nil || emptyTags == nil || len(emptyTags) != 0 {
		t.Fatalf("nil tags=(%#v,%v), want non-nil empty slice", emptyTags, err)
	}
	many := make([]string, 0, MaxPromptTemplateTags+5)
	for i := 0; i < MaxPromptTemplateTags+5; i++ {
		many = append(many, fmt.Sprintf("tag-%d", i))
	}
	capped, err := NormalizePromptTemplateTags(many)
	if err != nil || len(capped) != MaxPromptTemplateTags {
		t.Fatalf("capped tags len=%d err=%v, want %d", len(capped), err, MaxPromptTemplateTags)
	}
	if _, err := NormalizePromptTemplateTags([]string{strings.Repeat("标", MaxPromptTemplateTagRunes+1)}); !errors.Is(err, ErrPromptTemplateInvalid) {
		t.Fatalf("oversized tag err=%v, want ErrPromptTemplateInvalid", err)
	}
	rawJSON, err := marshalPromptTemplateTags([]string{"a\x00b"})
	if err != nil || string(rawJSON) != `["ab"]` {
		t.Fatalf("marshalPromptTemplateTags=%q err=%v, want [\"ab\"]", string(rawJSON), err)
	}

	// SortOrder clamping.
	if ClampPromptTemplateSortOrder(-5) != 0 || ClampPromptTemplateSortOrder(MaxPromptTemplateSortOrder+1) != MaxPromptTemplateSortOrder || ClampPromptTemplateSortOrder(42) != 42 {
		t.Fatal("ClampPromptTemplateSortOrder bounds failed")
	}

	// Full input bounds and NUL cleanup.
	orderHigh := 200000
	norm, gotNKey, err := NormalizePromptTemplateInput(PromptTemplateInput{
		Mode:        "GENERAL",
		Name:        "  My\x00  Preset ",
		Description: "desc\x00 ",
		Content:     "  body\x00line  ",
		GoalHint:    " goal\x00 ",
		Tags:        []string{"A", "a"},
		SortOrder:   &orderHigh,
	})
	if err != nil {
		t.Fatalf("NormalizePromptTemplateInput: %v", err)
	}
	if norm.Mode != TaskModeGeneral || norm.Category != "custom" || norm.Name != "My Preset" || gotNKey != "my preset" ||
		norm.Description != "desc" || norm.Content != "bodyline" || norm.GoalHint != "goal" ||
		*norm.SortOrder != MaxPromptTemplateSortOrder {
		t.Fatalf("unexpected normalized input: %+v", norm)
	}
	if _, _, err := NormalizePromptTemplateInput(PromptTemplateInput{Mode: TaskModeGeneral, Name: "ok", Content: "   "}); !errors.Is(err, ErrPromptTemplateInvalid) {
		t.Fatalf("empty content err=%v, want ErrPromptTemplateInvalid", err)
	}
	if _, _, err := NormalizePromptTemplateInput(PromptTemplateInput{Mode: TaskModeGeneral, Name: "ok", Content: "ok", Description: strings.Repeat("d", MaxPromptTemplateDescRunes+1)}); !errors.Is(err, ErrPromptTemplateInvalid) {
		t.Fatalf("oversized desc err=%v, want ErrPromptTemplateInvalid", err)
	}
	if _, _, err := NormalizePromptTemplateInput(PromptTemplateInput{Mode: TaskModeGeneral, Name: "ok", Content: strings.Repeat("c", MaxPromptTemplateContentRunes+1)}); !errors.Is(err, ErrPromptTemplateInvalid) {
		t.Fatalf("oversized content err=%v, want ErrPromptTemplateInvalid", err)
	}
	if _, _, err := NormalizePromptTemplateInput(PromptTemplateInput{Mode: TaskModeGeneral, Name: "ok", Content: "ok", GoalHint: strings.Repeat("g", MaxPromptTemplateGoalHintRunes+1)}); !errors.Is(err, ErrPromptTemplateInvalid) {
		t.Fatalf("oversized goal_hint err=%v, want ErrPromptTemplateInvalid", err)
	}

	// LIKE escape & WHERE builder.
	if got := escapePromptTemplateLike(`50%_a\b`); got != `50\%\_a\\b` {
		t.Fatalf("escapePromptTemplateLike=%q", got)
	}
	where, args, err := buildPromptTemplateWhere(PromptTemplateFilter{
		Mode:     "SECURITY",
		Category: "API",
		Tag:      "鉴权",
		Query:    `100%_test`,
	})
	if err != nil {
		t.Fatalf("buildPromptTemplateWhere: %v", err)
	}
	if !strings.Contains(where, `mode = $1`) || !strings.Contains(where, `category = $2`) ||
		!strings.Contains(where, `jsonb_array_elements_text(tags)`) || !strings.Contains(where, `ESCAPE '\'`) || len(args) != 4 {
		t.Fatalf("unexpected where=%q args=%v", where, args)
	}
	if args[3] != `%100\%\_test%` {
		t.Fatalf("escaped query arg=%v", args[3])
	}
	if wAll, aAll, err := buildPromptTemplateWhere(PromptTemplateFilter{Mode: "all", Category: "all"}); err != nil || wAll != "" || len(aAll) != 0 {
		t.Fatalf("all filter=(%q,%v,%v), want empty", wAll, aAll, err)
	}

	// Duplicate auto-naming stays within MaxPromptTemplateNameRunes.
	if got := formatDuplicatePromptTemplateName("模板A", 1); got != "模板A (副本)" {
		t.Fatalf("seq 1=%q", got)
	}
	if got := formatDuplicatePromptTemplateName("模板A", 2); got != "模板A (副本 2)" {
		t.Fatalf("seq 2=%q", got)
	}
	longBase := strings.Repeat("长", MaxPromptTemplateNameRunes)
	if got := formatDuplicatePromptTemplateName(longBase, 12); utf8.RuneCountInString(got) > MaxPromptTemplateNameRunes || !strings.HasSuffix(got, " (副本 12)") {
		t.Fatalf("long duplicate name invalid: len=%d val=%q", utf8.RuneCountInString(got), got)
	}
}

func TestF404PreDBValidationGuards(t *testing.T) {
	d := &DB{}

	if got, err := d.GetPromptTemplate(0); got != nil || err != nil {
		t.Fatalf("GetPromptTemplate(0)=(%v,%v), want (nil,nil)", got, err)
	}
	if got, err := d.GetPromptTemplateBySlug("   "); got != nil || err != nil {
		t.Fatalf("GetPromptTemplateBySlug(blank)=(%v,%v), want (nil,nil)", got, err)
	}
	if _, err := d.GetPromptTemplateByModeName("invalid", "x"); !errors.Is(err, ErrPromptTemplateInvalid) {
		t.Fatalf("GetPromptTemplateByModeName invalid mode err=%v", err)
	}
	if got, err := d.GetPromptTemplateByModeName(TaskModeGeneral, "  "); got != nil || err != nil {
		t.Fatalf("GetPromptTemplateByModeName blank name=(%v,%v), want (nil,nil)", got, err)
	}
	if _, err := d.CreatePromptTemplate(PromptTemplateInput{Name: "x", Content: "y"}); !errors.Is(err, ErrPromptTemplateInvalid) {
		t.Fatalf("CreatePromptTemplate missing mode err=%v", err)
	}
	if _, err := d.PatchPromptTemplate(0, PromptTemplatePatch{}); !errors.Is(err, ErrPromptTemplateNotFound) {
		t.Fatalf("PatchPromptTemplate(0) err=%v, want ErrPromptTemplateNotFound", err)
	}
	if _, err := d.PatchPromptTemplate(1, PromptTemplatePatch{}); !errors.Is(err, ErrPromptTemplateInvalid) {
		t.Fatalf("PatchPromptTemplate(empty) err=%v, want ErrPromptTemplateInvalid", err)
	}
	if deleted, err := d.DeletePromptTemplate(0); deleted || err != nil {
		t.Fatalf("DeletePromptTemplate(0)=(%v,%v), want (false,nil)", deleted, err)
	}
	if _, err := d.DuplicatePromptTemplate(0, ""); !errors.Is(err, ErrPromptTemplateNotFound) {
		t.Fatalf("DuplicatePromptTemplate(0) err=%v", err)
	}
	if _, err := d.DuplicatePromptTemplate(1, strings.Repeat("x", MaxPromptTemplateNameRunes+1)); !errors.Is(err, ErrPromptTemplateInvalid) {
		t.Fatalf("DuplicatePromptTemplate oversized name err=%v", err)
	}
	if _, err := d.ResetBuiltinPromptTemplate(0); !errors.Is(err, ErrPromptTemplateNotFound) {
		t.Fatalf("ResetBuiltinPromptTemplate(0) err=%v", err)
	}
	if _, err := d.ListPromptTemplates(PromptTemplateFilter{Mode: "bogus"}); !errors.Is(err, ErrPromptTemplateInvalid) {
		t.Fatalf("ListPromptTemplates bad mode err=%v", err)
	}
	if _, err := d.GetPromptVersion(0, 1); !errors.Is(err, ErrPromptVersionNotFound) {
		t.Fatalf("GetPromptVersion(0,1) err=%v", err)
	}
	if _, err := d.GetPromptVersion(1, 0); !errors.Is(err, ErrPromptVersionNotFound) {
		t.Fatalf("GetPromptVersion(1,0) err=%v", err)
	}
	if _, _, err := d.RollbackPrompt(0, 1, "ui"); !errors.Is(err, ErrPromptVersionNotFound) {
		t.Fatalf("RollbackPrompt(0,1) err=%v", err)
	}
	if _, _, err := d.RollbackPrompt(1, 0, "ui"); !errors.Is(err, ErrPromptVersionNotFound) {
		t.Fatalf("RollbackPrompt(1,0) err=%v", err)
	}
}

func TestF404PromptMgmtDBIntegration(t *testing.T) {
	d, err := Open(testDSN(t))
	if err != nil {
		f178DBUnavailable(t, err)
	}
	t.Cleanup(func() { d.Close() })

	t.Run("builtin prompt templates seeded idempotently", func(t *testing.T) {
		for _, seed := range BuiltinPromptTemplates() {
			got, err := d.GetPromptTemplateBySlug(seed.Slug)
			if err != nil || got == nil {
				t.Fatalf("GetPromptTemplateBySlug(%q)=(%v,%v), want seeded row", seed.Slug, got, err)
			}
			if !got.IsBuiltin || got.Mode != seed.Mode {
				t.Fatalf("seeded %q mismatch: is_builtin=%v mode=%q", seed.Slug, got.IsBuiltin, got.Mode)
			}
		}
		if err := d.SeedPromptTemplates(); err != nil {
			t.Fatalf("re-run SeedPromptTemplates: %v", err)
		}
	})

	t.Run("CRUD, mode isolation, filtering, and patch/update", func(t *testing.T) {
		suffix := fmt.Sprintf("f404_%d", time.Now().UnixNano())
		baseName := "  F404 50%_Custom " + suffix + "  "

		genTpl, err := d.CreatePromptTemplate(PromptTemplateInput{
			Mode:        TaskModeGeneral,
			Category:    "ENGINEERING",
			Name:        baseName,
			Description: "Desc\x00 " + suffix,
			Content:     "Body content " + suffix,
			GoalHint:    "Goal hint " + suffix,
			Tags:        []string{"Go", "go", "F404Tag_" + suffix},
		})
		if err != nil {
			t.Fatalf("CreatePromptTemplate(general): %v", err)
		}
		t.Cleanup(func() { _, _ = d.DeletePromptTemplate(genTpl.ID) })

		if genTpl.IsBuiltin || genTpl.Slug != "" || genTpl.SortOrder != PromptTemplateDefaultSortOrder {
			t.Fatalf("unexpected custom defaults: %+v", genTpl)
		}
		if genTpl.Category != "engineering" || len(genTpl.Tags) != 2 || genTpl.Tags[0] != "Go" {
			t.Fatalf("unexpected normalized fields: %+v", genTpl)
		}

		// Same name (different case/spacing) in same mode conflicts.
		if _, err := d.CreatePromptTemplate(PromptTemplateInput{
			Mode:    TaskModeGeneral,
			Name:    strings.ToLower(strings.TrimSpace(baseName)),
			Content: "dup",
		}); !errors.Is(err, ErrPromptTemplateNameConflict) {
			t.Fatalf("same-mode duplicate err=%v, want ErrPromptTemplateNameConflict", err)
		}

		// Same name in opposite mode succeeds (UNIQUE(mode, nkey)).
		secTpl, err := d.CreatePromptTemplate(PromptTemplateInput{
			Mode:     TaskModeSecurity,
			Category: "api",
			Name:     baseName,
			Content:  "Authorized API audit " + suffix,
			Tags:     []string{"API"},
		})
		if err != nil {
			t.Fatalf("CreatePromptTemplate(security same name): %v", err)
		}
		t.Cleanup(func() { _, _ = d.DeletePromptTemplate(secTpl.ID) })

		// Lookup by mode+name.
		found, err := d.GetPromptTemplateByModeName(TaskModeGeneral, strings.ToUpper(genTpl.Name))
		if err != nil || found == nil || found.ID != genTpl.ID {
			t.Fatalf("GetPromptTemplateByModeName=(%v,%v), want id=%d", found, err, genTpl.ID)
		}

		// Filtered list: mode + category + case-insensitive tag + escaped LIKE query.
		list, err := d.ListPromptTemplates(PromptTemplateFilter{
			Mode:     TaskModeGeneral,
			Category: "engineering",
			Tag:      "f404tag_" + suffix,
			Query:    "50%_Custom " + suffix,
		})
		if err != nil || len(list) != 1 || list[0].ID != genTpl.ID {
			t.Fatalf("ListPromptTemplates filtered=(%d,%v), want 1 matching id=%d", len(list), err, genTpl.ID)
		}

		// Patch preserving tags when SetTags=false.
		newDesc := "Patched desc"
		patched, err := d.PatchPromptTemplate(genTpl.ID, PromptTemplatePatch{Description: &newDesc})
		if err != nil || patched.Description != newDesc || len(patched.Tags) != 2 {
			t.Fatalf("PatchPromptTemplate preserve tags=(%v,%v)", patched, err)
		}

		// Patch clearing tags when SetTags=true and Tags=[].
		cleared, err := d.PatchPromptTemplate(genTpl.ID, PromptTemplatePatch{SetTags: true, Tags: []string{}})
		if err != nil || cleared.Tags == nil || len(cleared.Tags) != 0 {
			t.Fatalf("PatchPromptTemplate clear tags=(%v,%v)", cleared, err)
		}

		// UpdatePromptTemplate full replace.
		order := 77
		updated, err := d.UpdatePromptTemplate(genTpl.ID, PromptTemplateInput{
			Mode:        TaskModeGeneral,
			Category:    "research",
			Name:        genTpl.Name + " v2",
			Description: "Replaced desc",
			Content:     "Replaced content",
			GoalHint:    "Replaced goal",
			Tags:        []string{"NewTag"},
			SortOrder:   &order,
		})
		if err != nil || updated.Category != "research" || updated.SortOrder != 77 || len(updated.Tags) != 1 {
			t.Fatalf("UpdatePromptTemplate=(%v,%v)", updated, err)
		}

		// Delete twice.
		ok, err := d.DeletePromptTemplate(genTpl.ID)
		if err != nil || !ok {
			t.Fatalf("DeletePromptTemplate=(%v,%v), want (true,nil)", ok, err)
		}
		ok2, err := d.DeletePromptTemplate(genTpl.ID)
		if err != nil || ok2 {
			t.Fatalf("second DeletePromptTemplate=(%v,%v), want (false,nil)", ok2, err)
		}
		if after, err := d.GetPromptTemplate(genTpl.ID); err != nil || after != nil {
			t.Fatalf("GetPromptTemplate after delete=(%v,%v), want (nil,nil)", after, err)
		}
	})

	t.Run("builtin protections, duplicate auto-naming, and reset", func(t *testing.T) {
		builtin, err := d.GetPromptTemplateBySlug("gen-e2e-engineering")
		if err != nil || builtin == nil {
			t.Fatalf("load builtin gen-e2e-engineering: %v", err)
		}
		t.Cleanup(func() { _, _ = d.ResetBuiltinPromptTemplate(builtin.ID) })

		// Builtin cannot be deleted.
		if deleted, err := d.DeletePromptTemplate(builtin.ID); deleted || !errors.Is(err, ErrPromptTemplateBuiltin) {
			t.Fatalf("DeletePromptTemplate(builtin)=(%v,%v), want (false,ErrPromptTemplateBuiltin)", deleted, err)
		}

		// Builtin cannot change mode.
		secMode := TaskModeSecurity
		if _, err := d.PatchPromptTemplate(builtin.ID, PromptTemplatePatch{Mode: &secMode}); !errors.Is(err, ErrPromptTemplateInvalid) {
			t.Fatalf("PatchPromptTemplate(builtin mode change) err=%v, want ErrPromptTemplateInvalid", err)
		}

		// Builtin can keep its own mode while editing content/name, then reset.
		sameMode := TaskModeGeneral
		editedName := fmt.Sprintf("临时编辑 %d", time.Now().UnixNano())
		editedContent := "临时自定义正文内容"
		edited, err := d.PatchPromptTemplate(builtin.ID, PromptTemplatePatch{
			Mode:    &sameMode,
			Name:    &editedName,
			Content: &editedContent,
			SetTags: true,
			Tags:    []string{"临时"},
		})
		if err != nil || edited.Name != editedName || edited.Content != editedContent {
			t.Fatalf("PatchPromptTemplate(builtin edit)=(%v,%v)", edited, err)
		}

		// Duplicate auto-naming (1st -> (副本), 2nd -> (副本 2)).
		dup1, err := d.DuplicatePromptTemplate(builtin.ID, "")
		if err != nil {
			t.Fatalf("DuplicatePromptTemplate #1: %v", err)
		}
		t.Cleanup(func() { _, _ = d.DeletePromptTemplate(dup1.ID) })
		if dup1.IsBuiltin || dup1.Slug != "" || dup1.SortOrder != PromptTemplateDefaultSortOrder || dup1.Name != editedName+" (副本)" {
			t.Fatalf("unexpected dup1: %+v", dup1)
		}

		dup2, err := d.DuplicatePromptTemplate(builtin.ID, "")
		if err != nil {
			t.Fatalf("DuplicatePromptTemplate #2: %v", err)
		}
		t.Cleanup(func() { _, _ = d.DeletePromptTemplate(dup2.ID) })
		if dup2.Name != editedName+" (副本 2)" {
			t.Fatalf("dup2.Name=%q, want %q", dup2.Name, editedName+" (副本 2)")
		}

		// Non-builtin cannot be reset.
		if _, err := d.ResetBuiltinPromptTemplate(dup1.ID); !errors.Is(err, ErrPromptTemplateInvalid) {
			t.Fatalf("ResetBuiltinPromptTemplate(custom) err=%v, want ErrPromptTemplateInvalid", err)
		}

		// Reset restores exact code seed.
		restored, err := d.ResetBuiltinPromptTemplate(builtin.ID)
		if err != nil {
			t.Fatalf("ResetBuiltinPromptTemplate: %v", err)
		}
		seed, _ := BuiltinPromptTemplateBySlug("gen-e2e-engineering")
		if restored.Name != seed.Name || restored.Content != seed.Content || restored.SortOrder != *seed.SortOrder || strings.Join(restored.Tags, ",") != strings.Join(seed.Tags, ",") {
			t.Fatalf("restored builtin mismatch: got=%+v", restored)
		}
	})

	t.Run("prompt versions UpdatedBy, GetPromptVersion, RollbackPrompt, and ListAgentPromptStates", func(t *testing.T) {
		key := fmt.Sprintf("f404_ag_%d", time.Now().UnixNano())
		ag, err := d.CreateAgent(key, "F404 Test Agent", "prompt rollback test")
		if err != nil {
			t.Fatalf("CreateAgent: %v", err)
		}
		t.Cleanup(func() { _ = d.DeleteAgent(key) })

		states0, err := d.ListAgentPromptStates()
		if err != nil {
			t.Fatalf("ListAgentPromptStates(initial): %v", err)
		}
		st0, ok := states0[key]
		if !ok || st0.AgentID != ag.ID || st0.CurrentVersion != 0 || st0.VersionCount != 0 || st0.UpdatedAt != nil {
			t.Fatalf("unexpected initial AgentPromptState: ok=%v state=%+v", ok, st0)
		}

		v1, err := d.SavePrompt(ag.ID, "prompt v1 body", "init", "alice")
		if err != nil || v1 != 1 {
			t.Fatalf("SavePrompt v1=(%d,%v)", v1, err)
		}
		v2, err := d.SavePrompt(ag.ID, "prompt v2 body", "update", "bob")
		if err != nil || v2 != 2 {
			t.Fatalf("SavePrompt v2=(%d,%v)", v2, err)
		}

		versions, err := d.ListPromptVersions(ag.ID)
		if err != nil || len(versions) != 2 {
			t.Fatalf("ListPromptVersions=(%d,%v)", len(versions), err)
		}
		if versions[0].Version != 2 || versions[0].UpdatedBy != "bob" || versions[1].Version != 1 || versions[1].UpdatedBy != "alice" {
			t.Fatalf("unexpected PromptVersions UpdatedBy: %+v", versions)
		}

		gotV1, err := d.GetPromptVersion(ag.ID, 1)
		if err != nil || gotV1.Template != "prompt v1 body" || gotV1.UpdatedBy != "alice" {
			t.Fatalf("GetPromptVersion(1)=(%v,%v)", gotV1, err)
		}
		if _, err := d.GetPromptVersion(ag.ID, 99); !errors.Is(err, ErrPromptVersionNotFound) {
			t.Fatalf("GetPromptVersion(99) err=%v, want ErrPromptVersionNotFound", err)
		}

		// Prime agent cache before rollback to exercise F123 invalidation path.
		if _, err := d.GetAgentByKey(key); err != nil {
			t.Fatalf("GetAgentByKey: %v", err)
		}

		newVer, tmpl, err := d.RollbackPrompt(ag.ID, 1, "")
		if err != nil {
			t.Fatalf("RollbackPrompt: %v", err)
		}
		if newVer != 3 || tmpl != "prompt v1 body" {
			t.Fatalf("RollbackPrompt=(%d,%q), want (3,'prompt v1 body')", newVer, tmpl)
		}
		gotV3, err := d.GetPromptVersion(ag.ID, 3)
		if err != nil || gotV3.Note != "回滚至 v1" || gotV3.UpdatedBy != "ui" || gotV3.Template != "prompt v1 body" {
			t.Fatalf("GetPromptVersion(3)=(%v,%v)", gotV3, err)
		}
		cur, err := d.CurrentPrompt(ag.ID)
		if err != nil || cur != "prompt v1 body" {
			t.Fatalf("CurrentPrompt after rollback=(%q,%v)", cur, err)
		}

		if _, _, err := d.RollbackPrompt(ag.ID, 999, "ui"); !errors.Is(err, ErrPromptVersionNotFound) {
			t.Fatalf("RollbackPrompt(999) err=%v, want ErrPromptVersionNotFound", err)
		}

		states, err := d.ListAgentPromptStates()
		if err != nil {
			t.Fatalf("ListAgentPromptStates(after rollback): %v", err)
		}
		st, ok := states[key]
		if !ok || st.CurrentVersion != 3 || st.VersionCount != 3 || st.CurrentTemplate != "prompt v1 body" || st.UpdatedAt == nil {
			t.Fatalf("unexpected AgentPromptState after rollback: ok=%v state=%+v", ok, st)
		}
	})
}
