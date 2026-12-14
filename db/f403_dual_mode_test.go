package db

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"testing"
)

func TestF403NormalizeAndValidTaskMode(t *testing.T) {
	cases := []struct {
		raw     string
		want    string
		wantErr bool
	}{
		{"", TaskModeSecurity, false},
		{"   ", TaskModeSecurity, false},
		{"security", TaskModeSecurity, false},
		{"SECURITY", TaskModeSecurity, false},
		{"  Security \t", TaskModeSecurity, false},
		{"general", TaskModeGeneral, false},
		{"GENERAL", TaskModeGeneral, false},
		{" General ", TaskModeGeneral, false},
		{"pentest", "", true},
		{"auto", "", true},
		{"general-2", "", true},
	}
	for _, tc := range cases {
		got, err := NormalizeTaskMode(tc.raw)
		if tc.wantErr {
			if !errors.Is(err, ErrTaskModeInvalid) {
				t.Errorf("NormalizeTaskMode(%q) err=%v, want ErrTaskModeInvalid", tc.raw, err)
			}
			continue
		}
		if err != nil {
			t.Errorf("NormalizeTaskMode(%q) unexpected err=%v", tc.raw, err)
		}
		if got != tc.want {
			t.Errorf("NormalizeTaskMode(%q)=%q, want %q", tc.raw, got, tc.want)
		}
	}

	if !ValidTaskMode(TaskModeSecurity) || !ValidTaskMode(TaskModeGeneral) {
		t.Fatal("ValidTaskMode must accept security and general")
	}
	for _, bad := range []string{"", "SECURITY", "GENERAL", "pentest"} {
		if ValidTaskMode(bad) {
			t.Errorf("ValidTaskMode(%q)=true, want false", bad)
		}
	}
}

func TestF403DeliverableValidationHelpers(t *testing.T) {
	validKinds := []string{
		DeliverableKindReport, DeliverableKindCode, DeliverableKindDataset,
		DeliverableKindAnalysis, DeliverableKindDocument, DeliverableKindArtifact,
		DeliverableKindMilestone,
	}
	for _, k := range validKinds {
		if !ValidDeliverableKind(k) {
			t.Errorf("ValidDeliverableKind(%q)=false, want true", k)
		}
		got, err := normalizeDeliverableKind(" "+strings.ToUpper(k)+" ", DeliverableKindArtifact)
		if err != nil || got != k {
			t.Errorf("normalizeDeliverableKind(%q)=(%q,%v), want (%q,nil)", k, got, err, k)
		}
	}
	if def, err := normalizeDeliverableKind(" ", DeliverableKindArtifact); err != nil || def != DeliverableKindArtifact {
		t.Fatalf("empty kind default=(%q,%v), want (%q,nil)", def, err, DeliverableKindArtifact)
	}
	if _, err := normalizeDeliverableKind("exploit", DeliverableKindArtifact); !errors.Is(err, ErrDeliverableInvalid) {
		t.Fatalf("invalid kind err=%v, want ErrDeliverableInvalid", err)
	}

	validStatuses := []string{
		DeliverableStatusDraft, DeliverableStatusFinal, DeliverableStatusVerified, DeliverableStatusArchived,
	}
	for _, s := range validStatuses {
		if !ValidDeliverableStatus(s) {
			t.Errorf("ValidDeliverableStatus(%q)=false, want true", s)
		}
		got, err := normalizeDeliverableStatus(" "+strings.ToUpper(s)+" ", DeliverableStatusFinal)
		if err != nil || got != s {
			t.Errorf("normalizeDeliverableStatus(%q)=(%q,%v), want (%q,nil)", s, got, err, s)
		}
	}
	if def, err := normalizeDeliverableStatus("", DeliverableStatusFinal); err != nil || def != DeliverableStatusFinal {
		t.Fatalf("empty status default=(%q,%v), want (%q,nil)", def, err, DeliverableStatusFinal)
	}
	if _, err := normalizeDeliverableStatus("published", DeliverableStatusFinal); !errors.Is(err, ErrDeliverableInvalid) {
		t.Fatalf("invalid status err=%v, want ErrDeliverableInvalid", err)
	}

	// Metadata defaults, validation, and NUL stripping.
	if m, err := normalizeDeliverableMetadata(nil); err != nil || string(m) != `{}` {
		t.Fatalf("nil metadata=(%q,%v), want ({},nil)", string(m), err)
	}
	if _, err := normalizeDeliverableMetadata(json.RawMessage(`{bad`)); !errors.Is(err, ErrDeliverableInvalid) {
		t.Fatalf("invalid json metadata err=%v, want ErrDeliverableInvalid", err)
	}
	if m, err := normalizeDeliverableMetadata(json.RawMessage(`{"k":"a\u0000b"}`)); err != nil || strings.Contains(string(m), `\u0000`) {
		t.Fatalf("metadata NUL clean failed: (%q, %v)", string(m), err)
	}

	// LIKE escaping and filter builder.
	if got := escapeDeliverableLike(`100%_a\b`); got != `100\%\_a\\b` {
		t.Fatalf("escapeDeliverableLike=%q, want %q", got, `100\%\_a\\b`)
	}
	where, args, err := buildDeliverableWhere(DeliverableFilter{
		TaskID: 42,
		Kind:   "REPORT",
		Status: "VERIFIED",
		Query:  "50%_done",
	})
	if err != nil {
		t.Fatalf("buildDeliverableWhere: %v", err)
	}
	if !strings.Contains(where, `t.deleted_at IS NULL`) || !strings.Contains(where, `ESCAPE '\'`) || len(args) != 4 {
		t.Fatalf("unexpected where=%q args=%v", where, args)
	}
	if args[3] != `%50\%\_done%` {
		t.Fatalf("escaped query arg=%v, want %%50\\%%\\_done%%", args[3])
	}
	if _, _, err := buildDeliverableWhere(DeliverableFilter{Kind: "bogus"}); !errors.Is(err, ErrDeliverableInvalid) {
		t.Fatalf("bad filter kind err=%v, want ErrDeliverableInvalid", err)
	}
	if _, _, err := buildDeliverableWhere(DeliverableFilter{Status: "bogus"}); !errors.Is(err, ErrDeliverableInvalid) {
		t.Fatalf("bad filter status err=%v, want ErrDeliverableInvalid", err)
	}

	zero := int64(0)
	neg := int64(-5)
	pos := int64(9)
	if positiveOptionalID(nil) != nil || positiveOptionalID(&zero) != nil || positiveOptionalID(&neg) != nil {
		t.Fatal("positiveOptionalID must return nil for nil/<=0")
	}
	if got := positiveOptionalID(&pos); got == nil || *got != 9 {
		t.Fatalf("positiveOptionalID(&9)=%v, want 9", got)
	}
}

func TestF403TaskTemplateModeNormalization(t *testing.T) {
	in, _, err := normalizeTaskTemplateInput(TaskTemplateInput{
		Name: "Research Preset", Description: "desc", Goal: "goal",
	})
	if err != nil || in.Mode != TaskModeSecurity {
		t.Fatalf("default template mode=(%q,%v), want (security,nil)", in.Mode, err)
	}
	in, _, err = normalizeTaskTemplateInput(TaskTemplateInput{
		Name: "Research Preset", Description: "desc", Goal: "goal", Mode: " GENERAL ",
	})
	if err != nil || in.Mode != TaskModeGeneral {
		t.Fatalf("general template mode=(%q,%v), want (general,nil)", in.Mode, err)
	}
	if _, _, err := normalizeTaskTemplateInput(TaskTemplateInput{
		Name: "Bad", Description: "desc", Goal: "goal", Mode: "invalid",
	}); !errors.Is(err, ErrTaskTemplateInvalid) {
		t.Fatalf("invalid template mode err=%v, want ErrTaskTemplateInvalid", err)
	}

	gen := "General"
	patch, _, err := normalizeTaskTemplatePatch(TaskTemplatePatch{Mode: &gen})
	if err != nil || patch.Mode == nil || *patch.Mode != TaskModeGeneral {
		t.Fatalf("mode-only patch=(%v,%v), want general", patch.Mode, err)
	}
	bad := "other"
	if _, _, err := normalizeTaskTemplatePatch(TaskTemplatePatch{Mode: &bad}); !errors.Is(err, ErrTaskTemplateInvalid) {
		t.Fatalf("invalid patch mode err=%v, want ErrTaskTemplateInvalid", err)
	}
	if _, _, err := normalizeTaskTemplatePatch(TaskTemplatePatch{}); !errors.Is(err, ErrTaskTemplateInvalid) {
		t.Fatalf("empty patch err=%v, want ErrTaskTemplateInvalid", err)
	}
}

func TestF403BuiltinGeneralAgents(t *testing.T) {
	byKey := map[string]builtinAgent{}
	for _, a := range builtinAgents {
		if _, dup := byKey[a.key]; dup {
			t.Fatalf("duplicate builtinAgent key %q", a.key)
		}
		byKey[a.key] = a
	}
	// Existing 6 security agents must stay intact.
	for _, k := range []string{"goals", "planner", "mainagent", "worker", "auto", "pentest"} {
		if _, ok := byKey[k]; !ok {
			t.Errorf("existing builtin agent %q missing", k)
		}
	}
	// New 5 general agents.
	wantGeneral := map[string]struct {
		role             string
		interactiveShell bool
		unlimitedRun     bool
	}{
		"general_goals":     {"goals", false, false},
		"general_planner":   {"planner", false, false},
		"general_mainagent": {"main", false, false},
		"general_worker":    {"worker", true, false},
		"general_assistant": {"assistant", true, true},
	}
	for key, want := range wantGeneral {
		got, ok := byKey[key]
		if !ok {
			t.Errorf("missing general builtin agent %q", key)
			continue
		}
		if got.role != want.role {
			t.Errorf("%s role=%q, want %q", key, got.role, want.role)
		}
		if got.interactiveShell != want.interactiveShell {
			t.Errorf("%s interactiveShell=%v, want %v", key, got.interactiveShell, want.interactiveShell)
		}
		if want.unlimitedRun {
			if got.runSeconds == nil || *got.runSeconds != 0 {
				t.Errorf("%s runSeconds=%v, want 0", key, got.runSeconds)
			}
		}
	}
}

func TestF403SchemaDualModeDDL(t *testing.T) {
	for _, snippet := range []string{
		"CREATE INDEX IF NOT EXISTS idx_tasks_mode_alive ON tasks(mode, created_at DESC)",
		"attrelid='tasks'::regclass AND attname='mode'",
		"attrelid='task_archives'::regclass AND attname='task_mode'",
		"attrelid='task_templates'::regclass AND attname='mode'",
		"CREATE TABLE IF NOT EXISTS task_deliverables",
		"idx_task_deliverables_task",
		"idx_task_deliverables_kind",
		"idx_task_deliverables_node",
		"trg_task_deliverables_upd",
	} {
		if !strings.Contains(schemaSQL, snippet) {
			t.Errorf("schema.sql missing expected Dual-Mode DDL snippet: %q", snippet)
		}
	}
}

func TestF403PreDBInputValidationGuards(t *testing.T) {
	// Zero-value DB exercises pure input validation before touching *sql.DB.
	d := &DB{}
	ctx := context.Background()

	if _, err := d.CreateTaskWithOptions("d", "g", TaskCreateOptions{Mode: "bogus"}); !errors.Is(err, ErrTaskModeInvalid) {
		t.Fatalf("CreateTaskWithOptions invalid mode err=%v, want ErrTaskModeInvalid", err)
	}
	if _, err := d.CreateDeliverable(ctx, CreateDeliverableInput{TaskID: 0, Title: "x"}); !errors.Is(err, ErrDeliverableInvalid) {
		t.Fatalf("CreateDeliverable task_id=0 err=%v, want ErrDeliverableInvalid", err)
	}
	if _, err := d.CreateDeliverable(ctx, CreateDeliverableInput{TaskID: 1, Title: "   "}); !errors.Is(err, ErrDeliverableInvalid) {
		t.Fatalf("CreateDeliverable blank title err=%v, want ErrDeliverableInvalid", err)
	}
	if _, err := d.CreateDeliverable(ctx, CreateDeliverableInput{TaskID: 1, Title: "x", Kind: "bad"}); !errors.Is(err, ErrDeliverableInvalid) {
		t.Fatalf("CreateDeliverable bad kind err=%v, want ErrDeliverableInvalid", err)
	}
	if _, err := d.CreateDeliverable(ctx, CreateDeliverableInput{TaskID: 1, Title: "x", Status: "bad"}); !errors.Is(err, ErrDeliverableInvalid) {
		t.Fatalf("CreateDeliverable bad status err=%v, want ErrDeliverableInvalid", err)
	}
	if _, err := d.CreateDeliverable(ctx, CreateDeliverableInput{TaskID: 1, Title: "x", Metadata: json.RawMessage(`{`)}); !errors.Is(err, ErrDeliverableInvalid) {
		t.Fatalf("CreateDeliverable bad metadata err=%v, want ErrDeliverableInvalid", err)
	}
	if _, err := d.GetDeliverable(ctx, 0); !errors.Is(err, ErrDeliverableNotFound) {
		t.Fatalf("GetDeliverable id=0 err=%v, want ErrDeliverableNotFound", err)
	}
	if err := d.DeleteDeliverable(ctx, -1); !errors.Is(err, ErrDeliverableNotFound) {
		t.Fatalf("DeleteDeliverable id=-1 err=%v, want ErrDeliverableNotFound", err)
	}
	if _, err := d.UpdateDeliverable(ctx, 0, UpdateDeliverablePatch{}); !errors.Is(err, ErrDeliverableNotFound) {
		t.Fatalf("UpdateDeliverable id=0 err=%v, want ErrDeliverableNotFound", err)
	}
	if _, err := d.UpdateDeliverable(ctx, 1, UpdateDeliverablePatch{}); !errors.Is(err, ErrDeliverableInvalid) {
		t.Fatalf("UpdateDeliverable empty patch err=%v, want ErrDeliverableInvalid", err)
	}
	blank := "   "
	if _, err := d.UpdateDeliverable(ctx, 1, UpdateDeliverablePatch{Title: &blank}); !errors.Is(err, ErrDeliverableInvalid) {
		t.Fatalf("UpdateDeliverable blank title err=%v, want ErrDeliverableInvalid", err)
	}
	if _, err := d.ListDeliverables(ctx, DeliverableFilter{Kind: "bad"}); !errors.Is(err, ErrDeliverableInvalid) {
		t.Fatalf("ListDeliverables bad kind err=%v, want ErrDeliverableInvalid", err)
	}
	if _, err := d.CountDeliverables(ctx, DeliverableFilter{Status: "bad"}); !errors.Is(err, ErrDeliverableInvalid) {
		t.Fatalf("CountDeliverables bad status err=%v, want ErrDeliverableInvalid", err)
	}
	if n, err := d.CountDeliverablesByTask(ctx, 0); err != nil || n != 0 {
		t.Fatalf("CountDeliverablesByTask(0)=(%d,%v), want (0,nil)", n, err)
	}
}

// TestF403DualModeDBIntegration exercises tasks.mode, task_templates.mode,
// task_deliverables CRUD/counts, general_* agent seeds, and archive snapshot/restore
// against a live PostgreSQL instance (skips cleanly when no DB is configured).
func TestF403DualModeDBIntegration(t *testing.T) {
	d, err := Open(testDSN(t))
	if err != nil {
		f178DBUnavailable(t, err)
	}
	t.Cleanup(func() { d.Close() })
	ctx := context.Background()

	t.Run("general builtin agents seeded", func(t *testing.T) {
		for _, key := range []string{"general_goals", "general_planner", "general_mainagent", "general_worker", "general_assistant"} {
			ag, err := d.GetAgentByKey(key)
			if err != nil || ag == nil {
				t.Fatalf("GetAgentByKey(%q) = (%v, %v), want non-nil", key, ag, err)
			}
		}
	})

	t.Run("task mode normalization and general mode disables coverage", func(t *testing.T) {
		covTrue := true
		genTask, err := d.CreateTaskWithOptions("f403 general task", "deliver report", TaskCreateOptions{
			Name:            "F403 General",
			Mode:            TaskModeGeneral,
			CoverageEnabled: &covTrue,
		})
		if err != nil {
			t.Fatalf("CreateTaskWithOptions(general): %v", err)
		}
		t.Cleanup(func() { _ = d.DeleteTask(genTask.ID) })
		if genTask.Mode != TaskModeGeneral {
			t.Fatalf("genTask.Mode=%q, want %q", genTask.Mode, TaskModeGeneral)
		}
		if genTask.CoverageEnabled {
			t.Fatal("general task must force CoverageEnabled=false")
		}
		got, err := d.GetTask(genTask.ID)
		if err != nil || got == nil || got.Mode != TaskModeGeneral {
			t.Fatalf("GetTask(%d)=(%v,%v), want mode=general", genTask.ID, got, err)
		}

		secTask, err := d.CreateTask("f403 default security", "goal", nil, 0, 0)
		if err != nil {
			t.Fatalf("CreateTask(default): %v", err)
		}
		t.Cleanup(func() { _ = d.DeleteTask(secTask.ID) })
		if secTask.Mode != TaskModeSecurity || !secTask.CoverageEnabled {
			t.Fatalf("default task mode=%q coverage=%v, want security/true", secTask.Mode, secTask.CoverageEnabled)
		}
	})

	t.Run("deliverables CRUD, counts, filters, and archive snapshot/restore", func(t *testing.T) {
		task, err := d.CreateTaskWithOptions("f403 deliv desc", "deliverables goal", TaskCreateOptions{
			Name: "F403 Deliverables Task",
			Mode: TaskModeGeneral,
		})
		if err != nil {
			t.Fatalf("CreateTaskWithOptions: %v", err)
		}
		t.Cleanup(func() { _ = d.DeleteTask(task.ID) })

		exp := d.Exploration(task.ExplorationID)
		nodeID, err := exp.AddNode(KindFact, map[string]any{"summary": "report node", "deliverable": true}, 0, "confirmed", "worker-1", nil)
		if err != nil {
			t.Fatalf("AddNode: %v", err)
		}

		created, err := d.CreateDeliverable(ctx, CreateDeliverableInput{
			TaskID:       task.ID,
			NodeID:       &nodeID,
			Kind:         DeliverableKindReport,
			Title:        "Q1 100%_Review",
			Summary:      "Executive summary",
			ContentMD:    "# Full Report\nDetails here.",
			ArtifactPath: "reports/q1.md",
			Worker:       "worker-1",
			Metadata:     json.RawMessage(`{"tag":"v1\u0000"}`),
		})
		if err != nil {
			t.Fatalf("CreateDeliverable: %v", err)
		}
		if created.Status != DeliverableStatusFinal || created.NodeID == nil || *created.NodeID != nodeID {
			t.Fatalf("unexpected created deliverable: %+v", created)
		}

		// List without content omits ContentMD.
		list, err := d.ListDeliverables(ctx, DeliverableFilter{TaskID: task.ID, Query: "100%_"})
		if err != nil || len(list) != 1 || list[0].ContentMD != "" {
			t.Fatalf("ListDeliverables(no content)=(%d,%v), content=%q", len(list), err, func() string {
				if len(list) > 0 {
					return list[0].ContentMD
				}
				return ""
			}())
		}
		// List with IncludeContent=true returns ContentMD.
		listFull, err := d.ListDeliverables(ctx, DeliverableFilter{TaskID: task.ID, IncludeContent: true})
		if err != nil || len(listFull) != 1 || !strings.Contains(listFull[0].ContentMD, "Full Report") {
			t.Fatalf("ListDeliverables(include content) failed: %v", err)
		}
		if cnt, err := d.CountDeliverablesByTask(ctx, task.ID); err != nil || cnt != 1 {
			t.Fatalf("CountDeliverablesByTask=(%d,%v), want 1", cnt, err)
		}
		if all, err := d.CountDeliverablesAll(ctx); err != nil || all[task.ID] != 1 {
			t.Fatalf("CountDeliverablesAll[%d]=%d (err=%v), want 1", task.ID, all[task.ID], err)
		}
		if filtered, err := d.CountDeliverables(ctx, DeliverableFilter{TaskID: task.ID, Kind: DeliverableKindReport}); err != nil || filtered != 1 {
			t.Fatalf("CountDeliverables=(%d,%v), want 1", filtered, err)
		}

		verified := DeliverableStatusVerified
		updated, err := d.UpdateDeliverable(ctx, created.ID, UpdateDeliverablePatch{Status: &verified})
		if err != nil || updated.Status != DeliverableStatusVerified {
			t.Fatalf("UpdateDeliverable=(%v,%v), want verified", updated, err)
		}

		// Archive snapshot captures task_mode and task_deliverables.
		if err := d.SetStatus(task.ID, "done"); err != nil {
			t.Fatal(err)
		}
		arch, err := d.QueueTaskArchive(task.ID)
		if err != nil {
			t.Fatalf("QueueTaskArchive: %v", err)
		}
		if arch.TaskMode != TaskModeGeneral {
			t.Fatalf("TaskArchive.TaskMode=%q, want general", arch.TaskMode)
		}
		snap, err := d.SnapshotTaskArchive(task.ID)
		if err != nil {
			t.Fatalf("SnapshotTaskArchive: %v", err)
		}
		if snap.DataCounts["deliverables"] != 1 || rawRowCount(snap.Tables["task_deliverables"]) != 1 {
			t.Fatalf("archive snapshot deliverables count=%d rows=%d, want 1", snap.DataCounts["deliverables"], rawRowCount(snap.Tables["task_deliverables"]))
		}

		if err := d.DeleteDeliverable(ctx, created.ID); err != nil {
			t.Fatalf("DeleteDeliverable: %v", err)
		}
		if _, err := d.GetDeliverable(ctx, created.ID); !errors.Is(err, ErrDeliverableNotFound) {
			t.Fatalf("GetDeliverable after delete err=%v, want ErrDeliverableNotFound", err)
		}
	})

	t.Run("task template mode create and patch", func(t *testing.T) {
		tpl, err := d.CreateTaskTemplate(TaskTemplateInput{
			Name:        "F403 General Template",
			Description: "Research desc",
			Goal:        "Research goal",
			Mode:        TaskModeGeneral,
		})
		if err != nil {
			t.Fatalf("CreateTaskTemplate: %v", err)
		}
		t.Cleanup(func() { _, _ = d.DeleteTaskTemplate(tpl.ID) })
		if tpl.Mode != TaskModeGeneral {
			t.Fatalf("tpl.Mode=%q, want general", tpl.Mode)
		}
		sec := TaskModeSecurity
		patched, err := d.PatchTaskTemplate(tpl.ID, TaskTemplatePatch{Mode: &sec})
		if err != nil || patched.Mode != TaskModeSecurity {
			t.Fatalf("PatchTaskTemplate=(%v,%v), want security", patched, err)
		}
	})
}
