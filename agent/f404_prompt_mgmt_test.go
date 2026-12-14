package agent

import (
	"encoding/json"
	"strings"
	"testing"
)

func TestF404PromptAgentModeAndFilter(t *testing.T) {
	modeCases := []struct {
		key  string
		want string
	}{
		// 5 general built-ins
		{"general_goals", PromptModeGeneral},
		{"general_planner", PromptModeGeneral},
		{"general_mainagent", PromptModeGeneral},
		{"general_worker", PromptModeGeneral},
		{"general_assistant", PromptModeGeneral},
		// custom general-prefixed agents
		{"general_reviewer", PromptModeGeneral},
		{" general_worker ", PromptModeGeneral},
		// 8 security built-ins (incl. reporter & retester)
		{"goals", PromptModeSecurity},
		{"planner", PromptModeSecurity},
		{"mainagent", PromptModeSecurity},
		{"worker", PromptModeSecurity},
		{"auto", PromptModeSecurity},
		{"pentest", PromptModeSecurity},
		{"reporter", PromptModeSecurity},
		{"retester", PromptModeSecurity},
		{" reporter ", PromptModeSecurity},
		// shared / custom agents
		{"custom_bot", PromptModeShared},
		{"my_assistant", PromptModeShared},
		{"", PromptModeShared},
	}

	for _, tc := range modeCases {
		got := PromptAgentMode(tc.key)
		if got != tc.want {
			t.Errorf("PromptAgentMode(%q) = %q, want %q", tc.key, got, tc.want)
		}
		if alias := PromptModeForAgent(tc.key); alias != got {
			t.Errorf("PromptModeForAgent(%q) = %q, want %q", tc.key, alias, got)
		}
	}

	filterCases := []struct {
		key    string
		filter string
		want   bool
	}{
		{"general_planner", "", true},
		{"planner", "", true},
		{"custom_bot", "", true},
		{"general_planner", "all", true},
		{"planner", " ALL ", true},
		{"custom_bot", "all", true},
		{"general_planner", "general", true},
		{"general_worker", " GENERAL ", true},
		{"custom_bot", "general", true},
		{"planner", "general", false},
		{"reporter", "general", false},
		{"planner", "security", true},
		{"retester", " Security ", true},
		{"custom_bot", "security", true},
		{"general_planner", "security", false},
		{"general_assistant", "security", false},
		{"custom_bot", "shared", true},
		{"general_planner", "shared", false},
		{"planner", "shared", false},
		{"custom_bot", "invalid_mode", false},
		{"general_planner", "invalid_mode", false},
		{"planner", "invalid_mode", false},
	}

	for _, tc := range filterCases {
		if got := PromptAgentMatchesMode(tc.key, tc.filter); got != tc.want {
			t.Errorf("PromptAgentMatchesMode(%q, %q) = %v, want %v", tc.key, tc.filter, got, tc.want)
		}
	}
}

func TestF404PromptAgentCategory(t *testing.T) {
	cases := []struct {
		key     string
		builtin bool
		want    string
	}{
		{"goals", true, PromptCategoryOrchestration},
		{"planner", true, PromptCategoryOrchestration},
		{"mainagent", true, PromptCategoryOrchestration},
		{"worker", true, PromptCategoryOrchestration},
		{"general_goals", true, PromptCategoryOrchestration},
		{"general_planner", true, PromptCategoryOrchestration},
		{"general_mainagent", true, PromptCategoryOrchestration},
		{"general_worker", true, PromptCategoryOrchestration},
		{"auto", true, PromptCategoryAssistant},
		{"pentest", true, PromptCategoryAssistant},
		{"general_assistant", true, PromptCategoryAssistant},
		{"reporter", false, PromptCategoryAutomation},
		{"reporter", true, PromptCategoryAutomation},
		{"retester", false, PromptCategoryAutomation},
		{"retester", true, PromptCategoryAutomation},
		{"custom_agent", false, PromptCategoryCustom},
		{"general_custom_agent", false, PromptCategoryCustom},
		{"future_builtin", true, PromptCategoryAssistant},
	}

	for _, tc := range cases {
		if got := PromptAgentCategory(tc.key, tc.builtin); got != tc.want {
			t.Errorf("PromptAgentCategory(%q, %v) = %q, want %q", tc.key, tc.builtin, got, tc.want)
		}
	}
}

func TestF404DefaultPromptForAgentAndSeedInvariance(t *testing.T) {
	seedsBefore := BuiltinPromptSeeds()
	wantSeedKeys := []string{
		"goals", "planner", "mainagent", "worker", "auto", "pentest",
		"general_goals", "general_planner", "general_mainagent", "general_worker", "general_assistant",
	}
	if len(seedsBefore) != len(wantSeedKeys) {
		t.Fatalf("BuiltinPromptSeeds() count = %d, want %d (must stay untouched for F105/F143/F147/F403)", len(seedsBefore), len(wantSeedKeys))
	}
	for _, k := range wantSeedKeys {
		if strings.TrimSpace(seedsBefore[k]) == "" {
			t.Fatalf("BuiltinPromptSeeds()[%q] is empty", k)
		}
	}
	if _, ok := seedsBefore["reporter"]; ok {
		t.Fatal("BuiltinPromptSeeds() must not include reporter")
	}
	if _, ok := seedsBefore["retester"]; ok {
		t.Fatal("BuiltinPromptSeeds() must not include retester")
	}

	allPreseeded := append(append([]string{}, wantSeedKeys...), "reporter", "retester")
	if len(allPreseeded) != 13 {
		t.Fatalf("expected 13 pre-seeded agents, got %d", len(allPreseeded))
	}

	for _, key := range allPreseeded {
		got, ok := DefaultPromptForAgent(key)
		if !ok || strings.TrimSpace(got) == "" {
			t.Fatalf("DefaultPromptForAgent(%q) = (%d bytes, %v), want non-empty true", key, len(got), ok)
		}
		switch key {
		case "reporter":
			if got != ReporterDefaultPrompt {
				t.Errorf("DefaultPromptForAgent(reporter) does not match ReporterDefaultPrompt")
			}
		case "retester":
			if got != RetesterDefaultPrompt {
				t.Errorf("DefaultPromptForAgent(retester) does not match RetesterDefaultPrompt")
			}
		default:
			if got != seedsBefore[key] {
				t.Errorf("DefaultPromptForAgent(%q) differs from BuiltinPromptSeeds()[%q]", key, key)
			}
		}

		// F105 invariance: every default prompt renders cleanly with chatPathVars.
		if _, err := renderTmpl(got, chatPathVars("/data")); err != nil {
			t.Errorf("DefaultPromptForAgent(%q) failed to render with chatPathVars: %v", key, err)
		}
		// F143/F147 invariance: attachment notices live only in code-owned tails, never in default bodies.
		if strings.Contains(got, "图片附件") || strings.Contains(got, "不含像素") {
			t.Errorf("DefaultPromptForAgent(%q) must not embed attachment notice in editable body", key)
		}
	}

	// Custom / unknown agents have no built-in default.
	for _, unknown := range []string{"custom_bot", "general_custom", ""} {
		if got, ok := DefaultPromptForAgent(unknown); ok || got != "" {
			t.Errorf("DefaultPromptForAgent(%q) = (%q, %v), want (\"\", false)", unknown, got, ok)
		}
	}

	// BuiltinPromptSeeds snapshot must be completely unchanged after lookups.
	seedsAfter := BuiltinPromptSeeds()
	if len(seedsAfter) != len(seedsBefore) {
		t.Fatalf("BuiltinPromptSeeds() length changed from %d to %d", len(seedsBefore), len(seedsAfter))
	}
	for k, v := range seedsBefore {
		if seedsAfter[k] != v {
			t.Errorf("BuiltinPromptSeeds()[%q] mutated after DefaultPromptForAgent calls", k)
		}
	}
}

func TestF404CodeTailMatchesLiveRuntimeBuilders(t *testing.T) {
	prev := PromptOverride
	t.Cleanup(func() { PromptOverride = prev })

	const sentinelBody = "F404_SENTINEL_BODY"
	PromptOverride = func(string) (string, bool) { return sentinelBody, true }

	const (
		workDir = "/work/tasks/42"
		runDir  = "/work/tasks/42/i9"
		sessDir = "/work/sessions/conv-7"
	)

	optsNoTraffic := CodeTailOptions{
		TrafficRecording: false,
		WorkDirLabel:     workDir,
		RunDirLabel:      runDir,
		SessionDirLabel:  sessDir,
	}
	optsWithTraffic := CodeTailOptions{
		TrafficRecording: true,
		WorkDirLabel:     workDir,
		RunDirLabel:      runDir,
		SessionDirLabel:  sessDir,
	}

	extractRuntimeTail := func(full string) string {
		t.Helper()
		if !strings.HasPrefix(full, sentinelBody) {
			t.Fatalf("runtime prompt missing sentinel body prefix: %q", full)
		}
		return strings.TrimLeft(strings.TrimPrefix(full, sentinelBody), "\n")
	}

	// 1. goals (security): exact goalsScopeTail trimmed of leading newlines.
	if got, want := CodeTailForAgent("goals", optsNoTraffic), strings.TrimLeft(goalsScopeTail, "\n"); got != want || got == "" {
		t.Errorf("CodeTailForAgent(goals) mismatch: got len=%d want len=%d", len(got), len(want))
	}

	// 2. general_goals: empty tail (no scope tail, no attachment tail).
	if got := CodeTailForAgent("general_goals", optsWithTraffic); got != "" {
		t.Errorf("CodeTailForAgent(general_goals) = %q, want empty", got)
	}

	// 3. planner (security): matches live plannerSystem tail verbatim.
	if got, want := CodeTailForAgent("planner", optsNoTraffic), extractRuntimeTail(plannerSystem("goal", "/work", workDir)); got != want {
		t.Errorf("CodeTailForAgent(planner) drifted from plannerSystem:\ngot:  %q\nwant: %q", got, want)
	}

	// 4. worker (security, recording off): matches live workerSystem without CA cert.
	workerTailOff := CodeTailForAgent("worker", optsNoTraffic)
	if want := extractRuntimeTail(workerSystem("127.0.0.1:8080", "", "/work", runDir)); workerTailOff != want {
		t.Errorf("CodeTailForAgent(worker, off) drifted from workerSystem:\ngot:  %q\nwant: %q", workerTailOff, want)
	}
	if strings.Contains(workerTailOff, "traffic_search") {
		t.Errorf("CodeTailForAgent(worker, off) unexpectedly included traffic block")
	}

	// 5. worker (security, recording on): matches live workerSystem with CA cert.
	workerTailOn := CodeTailForAgent("worker", optsWithTraffic)
	if want := extractRuntimeTail(workerSystem("127.0.0.1:8080", "/ca.pem", "/work", runDir)); workerTailOn != want {
		t.Errorf("CodeTailForAgent(worker, on) drifted from workerSystem:\ngot:  %q\nwant: %q", workerTailOn, want)
	}
	if !strings.Contains(workerTailOn, "traffic_search") {
		t.Errorf("CodeTailForAgent(worker, on) missing traffic block")
	}

	// 6. mainagent (security): matches live mainAgentSystem verbatim.
	if got, want := CodeTailForAgent("mainagent", optsNoTraffic), extractRuntimeTail(mainAgentSystem("goal", "/work", workDir)); got != want {
		t.Errorf("CodeTailForAgent(mainagent) drifted from mainAgentSystem:\ngot:  %q\nwant: %q", got, want)
	}

	// 7. general_planner: matches live generalPlannerSystem verbatim.
	genPlannerTail := CodeTailForAgent("general_planner", optsWithTraffic)
	if want := extractRuntimeTail(generalPlannerSystem("goal", "/work", workDir)); genPlannerTail != want {
		t.Errorf("CodeTailForAgent(general_planner) drifted from generalPlannerSystem:\ngot:  %q\nwant: %q", genPlannerTail, want)
	}
	if strings.Contains(genPlannerTail, "traffic_search") {
		t.Errorf("CodeTailForAgent(general_planner) leaked traffic block")
	}

	// 8. general_worker: matches live generalWorkerSystem verbatim, ignores TrafficRecording=true.
	genWorkerTail := CodeTailForAgent("general_worker", optsWithTraffic)
	if want := extractRuntimeTail(generalWorkerSystem("/work", runDir)); genWorkerTail != want {
		t.Errorf("CodeTailForAgent(general_worker) drifted from generalWorkerSystem:\ngot:  %q\nwant: %q", genWorkerTail, want)
	}
	if strings.Contains(genWorkerTail, "traffic_search") {
		t.Errorf("CodeTailForAgent(general_worker) leaked traffic block when TrafficRecording=true")
	}

	// 9. general_mainagent: matches live generalMainAgentSystem verbatim.
	if got, want := CodeTailForAgent("general_mainagent", optsNoTraffic), extractRuntimeTail(generalMainAgentSystem("goal", "/work", workDir)); got != want {
		t.Errorf("CodeTailForAgent(general_mainagent) drifted from generalMainAgentSystem:\ngot:  %q\nwant: %q", got, want)
	}

	// 10. Conversation & custom roles: match live chatSystem verbatim.
	for _, key := range []string{"general_assistant", "auto", "pentest", "reporter", "retester", "custom_bot"} {
		got := CodeTailForAgent(key, optsWithTraffic)
		want := extractRuntimeTail(chatSystem(key, "/work", sessDir))
		if got != want {
			t.Errorf("CodeTailForAgent(%q) drifted from chatSystem:\ngot:  %q\nwant: %q", key, got, want)
		}
	}

	// 11. Default placeholder labels when CodeTailOptions labels are empty.
	if got := CodeTailForAgent("planner", CodeTailOptions{}); !strings.Contains(got, defaultCodeTailWorkDirLabel) {
		t.Errorf("default planner tail missing %q: %q", defaultCodeTailWorkDirLabel, got)
	}
	if got := CodeTailForAgent("worker", CodeTailOptions{}); !strings.Contains(got, defaultCodeTailRunDirLabel) {
		t.Errorf("default worker tail missing %q: %q", defaultCodeTailRunDirLabel, got)
	}
	if got := CodeTailForAgent("general_assistant", CodeTailOptions{}); !strings.Contains(got, defaultCodeTailSessionDirLabel) {
		t.Errorf("default chat tail missing %q: %q", defaultCodeTailSessionDirLabel, got)
	}

	// 12. Leading newlines are always stripped for clean UI display.
	allKeys := []string{
		"goals", "planner", "worker", "mainagent", "auto", "pentest", "reporter", "retester",
		"general_goals", "general_planner", "general_worker", "general_mainagent", "general_assistant",
		"custom_bot",
	}
	for _, key := range allKeys {
		if tail := CodeTailForAgent(key, optsWithTraffic); strings.HasPrefix(tail, "\n") {
			t.Errorf("CodeTailForAgent(%q) has leading newline", key)
		}
	}
}

func TestF404DescribeAgentPromptAndJSONContract(t *testing.T) {
	opts := CodeTailOptions{TrafficRecording: true}

	expected := []struct {
		key             string
		builtin         bool
		mode            string
		category        string
		hasDefault      bool
		supportsTimeout bool
		nonEmptyTail    bool
	}{
		{"general_goals", true, PromptModeGeneral, PromptCategoryOrchestration, true, false, false},
		{"general_planner", true, PromptModeGeneral, PromptCategoryOrchestration, true, true, true},
		{"general_mainagent", true, PromptModeGeneral, PromptCategoryOrchestration, true, false, true},
		{"general_worker", true, PromptModeGeneral, PromptCategoryOrchestration, true, true, true},
		{"general_assistant", true, PromptModeGeneral, PromptCategoryAssistant, true, false, true},
		{"goals", true, PromptModeSecurity, PromptCategoryOrchestration, true, false, true},
		{"planner", true, PromptModeSecurity, PromptCategoryOrchestration, true, true, true},
		{"mainagent", true, PromptModeSecurity, PromptCategoryOrchestration, true, false, true},
		{"worker", true, PromptModeSecurity, PromptCategoryOrchestration, true, true, true},
		{"auto", true, PromptModeSecurity, PromptCategoryAssistant, true, false, true},
		{"pentest", true, PromptModeSecurity, PromptCategoryAssistant, true, false, true},
		{"reporter", false, PromptModeSecurity, PromptCategoryAutomation, true, false, true},
		{"retester", false, PromptModeSecurity, PromptCategoryAutomation, true, false, true},
		{"custom_helper", false, PromptModeShared, PromptCategoryCustom, false, false, true},
		{"general_custom_helper", false, PromptModeGeneral, PromptCategoryCustom, false, false, true},
	}

	for _, tc := range expected {
		meta := DescribeAgentPrompt(tc.key, tc.builtin, opts)
		if meta.Key != tc.key {
			t.Errorf("%s: Key = %q, want %q", tc.key, meta.Key, tc.key)
		}
		if meta.Mode != tc.mode {
			t.Errorf("%s: Mode = %q, want %q", tc.key, meta.Mode, tc.mode)
		}
		if meta.Category != tc.category {
			t.Errorf("%s: Category = %q, want %q", tc.key, meta.Category, tc.category)
		}
		if meta.HasDefault != tc.hasDefault {
			t.Errorf("%s: HasDefault = %v, want %v", tc.key, meta.HasDefault, tc.hasDefault)
		}
		if meta.SupportsTaskTimeoutWrapup != tc.supportsTimeout {
			t.Errorf("%s: SupportsTaskTimeoutWrapup = %v, want %v", tc.key, meta.SupportsTaskTimeoutWrapup, tc.supportsTimeout)
		}
		if (meta.CodeTailPreview != "") != tc.nonEmptyTail {
			t.Errorf("%s: CodeTailPreview nonEmpty=%v, want %v", tc.key, meta.CodeTailPreview != "", tc.nonEmptyTail)
		}
		if meta.CodeTailPreview != CodeTailForAgent(tc.key, opts) {
			t.Errorf("%s: CodeTailPreview mismatch with CodeTailForAgent", tc.key)
		}
		if strings.TrimSpace(meta.CodeTailNotes) == "" {
			t.Errorf("%s: CodeTailNotes is empty", tc.key)
		}
		if meta.CodeTailNotes != CodeTailNotesForAgent(tc.key) {
			t.Errorf("%s: CodeTailNotes mismatch with CodeTailNotesForAgent", tc.key)
		}
	}

	// Pin JSON field names against Section 4.1 contract.
	raw, err := json.Marshal(DescribeAgentPrompt("worker", true, opts))
	if err != nil {
		t.Fatalf("json.Marshal(AgentPromptMeta) failed: %v", err)
	}
	var fields map[string]any
	if err := json.Unmarshal(raw, &fields); err != nil {
		t.Fatalf("json.Unmarshal failed: %v", err)
	}
	for _, wantKey := range []string{
		"key",
		"mode",
		"category",
		"has_default",
		"supports_task_timeout_wrapup",
		"code_tail_preview",
		"code_tail_notes",
	} {
		if _, ok := fields[wantKey]; !ok {
			t.Errorf("AgentPromptMeta JSON missing expected key %q: %s", wantKey, string(raw))
		}
	}
}
