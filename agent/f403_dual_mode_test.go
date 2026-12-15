package agent

import (
	"context"
	"encoding/json"
	"fmt"
	"iter"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/Autumn-27/artex/db"
	"github.com/Autumn-27/norma/llm"
	"github.com/Autumn-27/norma/skill"
	actool "github.com/Autumn-27/norma/tool"
)

// Compile-time guarantee that *db.DB directly implements DeliverableStore.
var _ DeliverableStore = (*db.DB)(nil)

// fakeDeliverableStore is an in-memory DeliverableStore for pure unit tests.
type fakeDeliverableStore struct {
	mu    sync.Mutex
	next  int64
	items []*db.Deliverable
}

func newFakeDeliverableStore() *fakeDeliverableStore {
	return &fakeDeliverableStore{next: 1}
}

func (f *fakeDeliverableStore) CreateDeliverable(_ context.Context, in db.CreateDeliverableInput) (*db.Deliverable, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	id := f.next
	f.next++
	kind := in.Kind
	if kind == "" {
		kind = db.DeliverableKindArtifact
	}
	status := in.Status
	if status == "" {
		status = db.DeliverableStatusFinal
	}
	now := time.Now().UTC()
	d := &db.Deliverable{
		ID:           id,
		TaskID:       in.TaskID,
		NodeID:       in.NodeID,
		IntentID:     in.IntentID,
		Kind:         kind,
		Title:        in.Title,
		Summary:      in.Summary,
		ContentMD:    in.ContentMD,
		ArtifactPath: in.ArtifactPath,
		Status:       status,
		Worker:       in.Worker,
		Metadata:     in.Metadata,
		CreatedAt:    now,
		UpdatedAt:    now,
	}
	f.items = append(f.items, d)
	cp := *d
	return &cp, nil
}

func (f *fakeDeliverableStore) ListDeliverables(_ context.Context, filter db.DeliverableFilter) ([]*db.Deliverable, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	limit := filter.Limit
	if limit <= 0 {
		limit = 200
	}
	q := strings.ToLower(strings.TrimSpace(filter.Query))
	out := make([]*db.Deliverable, 0)
	// Newest first (matching db.ListDeliverables ORDER BY created_at DESC, id DESC).
	for i := len(f.items) - 1; i >= 0; i-- {
		d := f.items[i]
		if filter.TaskID > 0 && d.TaskID != filter.TaskID {
			continue
		}
		if filter.Kind != "" && d.Kind != filter.Kind {
			continue
		}
		if filter.Status != "" && d.Status != filter.Status {
			continue
		}
		if q != "" && !strings.Contains(strings.ToLower(d.Title), q) && !strings.Contains(strings.ToLower(d.Summary), q) {
			continue
		}
		cp := *d
		if !filter.IncludeContent {
			cp.ContentMD = ""
		}
		out = append(out, &cp)
		if len(out) >= limit {
			break
		}
	}
	return out, nil
}

func (f *fakeDeliverableStore) GetDeliverable(_ context.Context, id int64) (*db.Deliverable, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	for _, d := range f.items {
		if d.ID == id {
			cp := *d
			return &cp, nil
		}
	}
	return nil, db.ErrDeliverableNotFound
}

func (f *fakeDeliverableStore) CountDeliverablesByTask(_ context.Context, taskID int64) (int, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	n := 0
	for _, d := range f.items {
		if d.TaskID == taskID {
			n++
		}
	}
	return n, nil
}

// f403InspectProvider records the CompletionRequest sent by an agent run and
// immediately finishes with a short plain-text reply.
type f403InspectProvider struct {
	mu   sync.Mutex
	reqs []llm.CompletionRequest
}

func (p *f403InspectProvider) Complete(_ context.Context, req llm.CompletionRequest) (llm.Message, string, llm.Usage, error) {
	p.mu.Lock()
	p.reqs = append(p.reqs, req)
	p.mu.Unlock()
	return llm.Message{
		Role:    llm.RoleAssistant,
		Content: []llm.ContentBlock{{Type: llm.BlockText, Text: "ok"}},
	}, "end_turn", llm.Usage{}, nil
}

func (p *f403InspectProvider) Stream(ctx context.Context, req llm.CompletionRequest) iter.Seq2[llm.StreamEvent, error] {
	return func(yield func(llm.StreamEvent, error) bool) {
		p.mu.Lock()
		p.reqs = append(p.reqs, req)
		p.mu.Unlock()
		if !yield(llm.StreamEvent{Type: llm.SEMessageStart}, nil) {
			return
		}
		if !yield(llm.StreamEvent{Type: llm.SETextDelta, Text: "ok"}, nil) {
			return
		}
		if !yield(llm.StreamEvent{Type: llm.SEMessageDelta, StopReason: "end_turn"}, nil) {
			return
		}
		yield(llm.StreamEvent{Type: llm.SEMessageStop}, nil)
	}
}

func (p *f403InspectProvider) lastRequest(t *testing.T) llm.CompletionRequest {
	t.Helper()
	p.mu.Lock()
	defer p.mu.Unlock()
	if len(p.reqs) == 0 {
		t.Fatal("expected at least 1 LLM request")
	}
	return p.reqs[len(p.reqs)-1]
}

func toolNameSet(tools []actool.CoreTool) map[string]bool {
	m := make(map[string]bool, len(tools))
	for _, tl := range tools {
		if tl != nil {
			m[tl.Name()] = true
		}
	}
	return m
}

func TestF403ModeRoutingAndRunInfo(t *testing.T) {
	for _, raw := range []string{"general", "GENERAL", "  General  "} {
		if !IsGeneralMode(raw) {
			t.Errorf("IsGeneralMode(%q) = false, want true", raw)
		}
	}
	for _, raw := range []string{"", "security", "SECURITY", "other"} {
		if IsGeneralMode(raw) {
			t.Errorf("IsGeneralMode(%q) = true, want false", raw)
		}
	}

	cases := []struct {
		base, mode, want string
	}{
		{"goals", "", "goals"},
		{"planner", "security", "planner"},
		{"worker", "security", "worker"},
		{"mainagent", "", "mainagent"},
		{"goals", "general", "general_goals"},
		{"planner", "general", "general_planner"},
		{"worker", "GENERAL", "general_worker"},
		{"mainagent", " general ", "general_mainagent"},
		{"assistant", "general", "general_assistant"},
		{"general_worker", "general", "general_worker"}, // idempotent
		{"", "general", ""},
	}
	for _, tc := range cases {
		if got := AgentKeyForMode(tc.base, tc.mode); got != tc.want {
			t.Errorf("AgentKeyForMode(%q, %q) = %q, want %q", tc.base, tc.mode, got, tc.want)
		}
	}

	outer := RunInfo{TaskID: 12, ExplorationID: 34, IntentID: 56, TaskMode: db.TaskModeGeneral}
	ctx := WithRunInfo(context.Background(), outer)
	if got := RunInfoFrom(ctx); got != outer {
		t.Fatalf("RunInfo round-trip = %+v, want %+v", got, outer)
	}
	if got := chatRunInfo(ctx, "conv-9"); got.TaskMode != db.TaskModeGeneral || got.SessionID != "conv-9" {
		t.Fatalf("chatRunInfo did not preserve TaskMode: %+v", got)
	}
}

func TestF403SanitizeArtifactPath(t *testing.T) {
	valid := []struct {
		in, want string
	}{
		{"", ""},
		{"   ", ""},
		{"report.md", "report.md"},
		{"./outputs/metrics.csv", "outputs/metrics.csv"},
		{`i12\sub\summary.md`, "i12/sub/summary.md"},
		{"a/b/c.json", "a/b/c.json"},
	}
	for _, tc := range valid {
		got, err := sanitizeArtifactPath(tc.in)
		if err != nil {
			t.Errorf("sanitizeArtifactPath(%q) unexpected error: %v", tc.in, err)
			continue
		}
		if got != tc.want {
			t.Errorf("sanitizeArtifactPath(%q) = %q, want %q", tc.in, got, tc.want)
		}
	}

	invalid := []string{
		"../secret.txt",
		"sub/../../etc/passwd",
		"a/../b.txt",
		"/etc/passwd",
		`\Windows\System32\drivers`,
		`\\server\share\file.txt`,
		`C:\opt\artex\file.txt`,
		`C:relative.txt`,
		"foo\x00bar.md",
		".",
		"..",
	}
	for _, bad := range invalid {
		if got, err := sanitizeArtifactPath(bad); err == nil {
			t.Errorf("sanitizeArtifactPath(%q) succeeded with %q, want rejection", bad, got)
		}
	}
}

func TestF403RecordAndListDeliverables(t *testing.T) {
	store := newFakeDeliverableStore()
	tsx := NewToolSet(nil, "worker-1")
	tsx.SetMode(db.TaskModeGeneral)
	tsx.SetTaskID(77)
	tsx.SetDeliverableStore(store)

	notified := 0
	tsx.SetNotify(func() { notified++ })

	rec := tsx.RecordDeliverableTool()
	list := tsx.ListDeliverablesTool()

	// Path traversal must be rejected before writing anything.
	res, err := rec.Call(context.Background(), json.RawMessage(`{"title":"Leak","artifact_path":"../outside.md"}`), nil)
	if err != nil {
		t.Fatalf("unexpected transport err: %v", err)
	}
	if !res.IsError {
		t.Fatalf("expected path traversal error, got %q", res.Flatten())
	}
	if tsx.Writes().Deliverables != 0 {
		t.Fatalf("writes incremented on rejected deliverable: %+v", tsx.Writes())
	}

	// Invalid kind / status / empty title / non-object metadata rejected.
	for _, badJSON := range []string{
		`{"title":""}`,
		`{"title":"X","kind":"vuln"}`,
		`{"title":"X","status":"pwned"}`,
		`{"title":"X","artifact_path":"/etc/passwd"}`,
		`{"title":"X","metadata":[1,2,3]}`,
	} {
		r, err := rec.Call(context.Background(), json.RawMessage(badJSON), nil)
		if err != nil || !r.IsError {
			t.Errorf("input %s: expected tool error, got isError=%v err=%v text=%q", badJSON, r.IsError, err, r.Flatten())
		}
	}

	// Valid creation persists, normalizes backslash path, increments writes, notifies.
	res, err = rec.Call(context.Background(), json.RawMessage(`{
		"title": "Architecture Comparison Report",
		"kind": "report",
		"summary": "Compared 3 storage engines with benchmarks.",
		"content_md": "# Full Report\nDetailed benchmark tables...",
		"artifact_path": "i5\\report.md",
		"status": "verified",
		"metadata": {"benchmarks": 3}
	}`), nil)
	if err != nil {
		t.Fatalf("record_deliverable call: %v", err)
	}
	if res.IsError {
		t.Fatalf("record_deliverable failed: %s", res.Flatten())
	}
	var recOut map[string]any
	if err := json.Unmarshal([]byte(res.Flatten()), &recOut); err != nil {
		t.Fatalf("decode record_deliverable output: %v; raw=%s", err, res.Flatten())
	}
	if recOut["deliverable_id"] != float64(1) || recOut["artifact_path"] != "i5/report.md" || recOut["status"] != "verified" {
		t.Fatalf("unexpected record_deliverable output: %+v", recOut)
	}
	if notified != 1 {
		t.Fatalf("notify count = %d, want 1", notified)
	}
	if w := tsx.Writes(); w.Deliverables != 1 || w.Total() != 1 || w.String() != "事实0 交付物1" {
		t.Fatalf("unexpected WriteCounts: %+v (%q)", w, w.String())
	}

	// Add a second deliverable of a different kind to test filtering.
	res2, err := rec.Call(context.Background(), json.RawMessage(`{
		"title": "Cleaned CSV Dataset",
		"kind": "dataset",
		"summary": "10k rows cleaned.",
		"artifact_path": "data/cleaned.csv",
		"status": "draft"
	}`), nil)
	if err != nil || res2.IsError {
		t.Fatalf("second record_deliverable failed: err=%v out=%s", err, res2.Flatten())
	}

	// Filter by kind=report with include_content=false vs true.
	listRes, err := list.Call(context.Background(), json.RawMessage(`{"kind":"report","include_content":false}`), nil)
	if err != nil || listRes.IsError {
		t.Fatalf("list_deliverables failed: err=%v out=%s", err, listRes.Flatten())
	}
	var listOut struct {
		Count        int              `json:"count"`
		Deliverables []map[string]any `json:"deliverables"`
	}
	if err := json.Unmarshal([]byte(listRes.Flatten()), &listOut); err != nil {
		t.Fatalf("decode list_deliverables: %v", err)
	}
	if listOut.Count != 1 || listOut.Deliverables[0]["title"] != "Architecture Comparison Report" {
		t.Fatalf("unexpected filtered deliverables: %+v", listOut)
	}
	if _, hasMD := listOut.Deliverables[0]["content_md"]; hasMD {
		t.Fatalf("include_content=false should omit content_md: %+v", listOut.Deliverables[0])
	}

	listResWithContent, err := list.Call(context.Background(), json.RawMessage(`{"kind":"report","include_content":true}`), nil)
	if err != nil || listResWithContent.IsError {
		t.Fatalf("list_deliverables(include_content=true) failed: err=%v out=%s", err, listResWithContent.Flatten())
	}
	if !strings.Contains(listResWithContent.Flatten(), "Detailed benchmark tables") {
		t.Fatalf("include_content=true did not return content_md: %s", listResWithContent.Flatten())
	}

	// Nil deliverable store must fail cleanly without panicking.
	nilTS := NewToolSet(nil, "worker")
	if r, err := nilTS.RecordDeliverableTool().Call(context.Background(), json.RawMessage(`{"title":"x"}`), nil); err != nil || !r.IsError {
		t.Fatalf("expected graceful error on nil deliverable store, got isError=%v err=%v", r.IsError, err)
	}
	if r, err := nilTS.ListDeliverablesTool().Call(context.Background(), json.RawMessage(`{}`), nil); err != nil || !r.IsError {
		t.Fatalf("expected graceful error on nil deliverable store list, got isError=%v err=%v", r.IsError, err)
	}
}

func TestF403GraphOverviewDualMode(t *testing.T) {
	store := newFakeDeliverableStore()
	for i := 1; i <= 12; i++ {
		nid := int64(100 + i)
		iid := int64(200 + i)
		_, err := store.CreateDeliverable(context.Background(), db.CreateDeliverableInput{
			TaskID:       55,
			NodeID:       &nid,
			IntentID:     &iid,
			Kind:         db.DeliverableKindReport,
			Title:        fmt.Sprintf("Deliverable %d", i),
			Summary:      fmt.Sprintf("Summary %d", i),
			ArtifactPath: fmt.Sprintf("i%d/out.md", i),
			Status:       db.DeliverableStatusFinal,
			Worker:       "worker-1",
		})
		if err != nil {
			t.Fatalf("seed deliverable %d: %v", i, err)
		}
	}

	// General mode: emits mode="general", deliverables_total=12, deliverable_list capped at 10,
	// omits findings_total, finding_list, coverage.
	genTS := NewToolSet(nil, "planner")
	genTS.SetMode(db.TaskModeGeneral)
	genTS.SetTaskID(55)
	genTS.SetDeliverableStore(store)
	genData := genTS.graphOverviewData()

	if genData["mode"] != db.TaskModeGeneral {
		t.Fatalf("general overview mode = %v, want %q", genData["mode"], db.TaskModeGeneral)
	}
	if genData["deliverables_total"] != 12 {
		t.Fatalf("deliverables_total = %v, want 12", genData["deliverables_total"])
	}
	dlist, ok := genData["deliverable_list"].([]map[string]any)
	if !ok || len(dlist) != 10 {
		t.Fatalf("deliverable_list len = %d (ok=%v), want 10", len(dlist), ok)
	}
	// F409: Selected latest-10 window is emitted in chronological ascending order
	// (oldest → newest) so additions append at the tail for KV prefix stability.
	oldest := dlist[0]
	if oldest["title"] != "Deliverable 3" || oldest["node_id"] != int64(103) || oldest["from_intent"] != int64(203) {
		t.Fatalf("oldest deliverable in latest-10 window mismatch: %+v", oldest)
	}
	latest := dlist[len(dlist)-1]
	if latest["title"] != "Deliverable 12" || latest["node_id"] != int64(112) || latest["from_intent"] != int64(212) {
		t.Fatalf("latest deliverable entry mismatch: %+v", latest)
	}
	for _, forbidden := range []string{"findings_total", "finding_list", "coverage"} {
		if _, exists := genData[forbidden]; exists {
			t.Errorf("general overview must omit %q, got %+v", forbidden, genData[forbidden])
		}
	}

	// Security mode (default): must NOT emit general-mode keys.
	secTS := NewToolSet(nil, "planner")
	secTS.SetTaskID(55)
	secTS.SetDeliverableStore(store)
	secData := secTS.graphOverviewData()
	for _, genOnly := range []string{"mode", "deliverables_total", "deliverable_list"} {
		if _, exists := secData[genOnly]; exists {
			t.Errorf("security overview must not emit %q, got %+v", genOnly, secData[genOnly])
		}
	}
}

func TestF403GeneralToolsetsAndWorkerExecutionIsolation(t *testing.T) {
	tsx := NewToolSet(nil, "fixture")

	// GeneralGoalsTools: only set_goals + set_constraints.
	gGoals := toolNameSet(tsx.GeneralGoalsTools())
	if len(gGoals) != 2 || !gGoals["set_goals"] || !gGoals["set_constraints"] || gGoals["add_task_scope"] {
		t.Fatalf("GeneralGoalsTools mismatch: %v", gGoals)
	}

	// GeneralPlannerTools: includes deliverable tools, excludes security tools.
	gPlanner := toolNameSet(tsx.GeneralPlannerTools())
	for _, want := range []string{
		"graph_overview", "list_deliverables", "record_deliverable", "list_facts",
		"node_detail", "expand_digest", "get_worker_output", "get_worker_trace",
		"list_worker_traces", "search_all_worker_traces", "list_goals", "add_intent",
		"prove_goal", "goal_met", "kill_work", "steer_work",
	} {
		if !gPlanner[want] {
			t.Errorf("GeneralPlannerTools missing %q", want)
		}
	}
	for _, ban := range []string{"report_finding", "list_findings", "list_assets", "insert_assets", "add_company_scope", "add_task_scope", "list_untested_assets", "list_companies"} {
		if gPlanner[ban] {
			t.Errorf("GeneralPlannerTools must exclude security tool %q", ban)
		}
	}

	// GeneralWorkerTools: includes deliverable tools, excludes security tools.
	gWorker := toolNameSet(tsx.GeneralWorkerTools())
	for _, want := range []string{"list_deliverables", "record_deliverable", "record_fact", "search_all_worker_traces", "get_worker_trace", "node_detail"} {
		if !gWorker[want] {
			t.Errorf("GeneralWorkerTools missing %q", want)
		}
	}
	for _, ban := range []string{"report_finding", "list_findings", "insert_assets", "list_assets"} {
		if gWorker[ban] {
			t.Errorf("GeneralWorkerTools must exclude security tool %q", ban)
		}
	}

	// GeneralMainAgentTools: includes deliverable tools, excludes security tools.
	gMain := toolNameSet(tsx.GeneralMainAgentTools())
	for _, want := range []string{"graph_overview", "list_deliverables", "record_deliverable", "list_facts", "record_fact", "add_hint", "add_intent", "steer_work", "set_goals", "set_constraints"} {
		if !gMain[want] {
			t.Errorf("GeneralMainAgentTools missing %q", want)
		}
	}
	for _, ban := range []string{"report_finding", "list_findings", "insert_assets", "list_assets", "add_company_scope", "add_task_scope", "list_untested_assets"} {
		if gMain[ban] {
			t.Errorf("GeneralMainAgentTools must exclude security tool %q", ban)
		}
	}

	// End-to-end Worker.Execute in general mode (with fake extra traffic tool & MITM proxy):
	// verifies MultiEdit/Glob/Grep restored, extra traffic tool dropped, no workerTrafficBlock,
	// no findingWorkflowTools injection even when FindingTrafficBindingEnabled=true.
	oldPolicy, oldResolve, oldAugment, oldPrompt := FindingTrafficBindingEnabled, ToolResolve, ToolAugment, PromptOverride
	t.Cleanup(func() {
		FindingTrafficBindingEnabled, ToolResolve, ToolAugment, PromptOverride = oldPolicy, oldResolve, oldAugment, oldPrompt
	})
	FindingTrafficBindingEnabled = func() bool { return true }
	ToolResolve, ToolAugment, PromptOverride = nil, nil, nil

	fakeTraffic := readTool("traffic_search", "pentest traffic tool", obj(map[string]any{}), func(context.Context, json.RawMessage) (actool.Result, error) {
		return actool.Text("ok"), nil
	})
	prov := &f403InspectProvider{}
	w := NewWorker(prov, "fixture", t.TempDir(), nil, 16000, 2, fakeTraffic)
	w.SetMode(db.TaskModeGeneral)
	w.SetDeliverableStore(newFakeDeliverableStore())
	w.SetProxy("http://127.0.0.1:8788", "/fake/mitm-ca.pem")
	w.SetConstraintInject(func() bool { return false })
	w.SetNonStreaming(func() bool { return true })

	intent := &db.Node{ID: 9, Kind: db.KindIntent, Payload: json.RawMessage(`{"summary":"Implement CSV parser and unit tests"}`)}
	_, _, err := w.Execute(context.Background(), "worker-1", 42, nil, nil, intent, nil, nil, nil, nil)
	if err != nil {
		t.Fatalf("general Worker.Execute failed: %v", err)
	}
	req := prov.lastRequest(t)
	reqTools := make(map[string]bool, len(req.Tools))
	for _, tl := range req.Tools {
		reqTools[tl.Name] = true
	}
	for _, want := range []string{"MultiEdit", "Glob", "Grep", "Read", "Write", "Edit", "Bash", "record_deliverable", "list_deliverables", "record_fact"} {
		if !reqTools[want] {
			t.Errorf("general worker missing expected tool %q (got %v)", want, reqTools)
		}
	}
	for _, ban := range []string{"traffic_search", "report_finding", "insert_assets", "list_assets"} {
		if reqTools[ban] {
			t.Errorf("general worker must not expose security tool %q", ban)
		}
	}
	sysJoined := strings.Join(req.System, "\n")
	if strings.Contains(sysJoined, "traffic_search") || strings.Contains(sysJoined, "report_finding") || strings.Contains(sysJoined, "流量证据") {
		t.Errorf("general worker system prompt leaked security wording: %q", sysJoined)
	}
	if !strings.Contains(sysJoined, "record_deliverable") || !strings.Contains(sysJoined, "产物落盘规约") {
		t.Errorf("general worker system prompt missing general deliverable instructions: %q", sysJoined)
	}

	// Verify DecomposeGoalsWithMode in general mode omits goalsScopeTail and add_task_scope.
	goalsProv := &f403InspectProvider{}
	_, err = DecomposeGoalsWithMode(context.Background(), goalsProv, db.TaskModeGeneral, t.TempDir(), "Build analytics pipeline", "Use Python 3.12", nil, nil, 42, true, 0, nil)
	if err != nil {
		t.Fatalf("DecomposeGoalsWithMode(general) failed: %v", err)
	}
	gReq := goalsProv.lastRequest(t)
	gReqTools := make(map[string]bool, len(gReq.Tools))
	for _, tl := range gReq.Tools {
		gReqTools[tl.Name] = true
	}
	if !gReqTools["set_goals"] || !gReqTools["set_constraints"] || gReqTools["add_task_scope"] {
		t.Fatalf("general goals toolset mismatch: %v", gReqTools)
	}
	gSys := strings.Join(gReq.System, "\n")
	if strings.Contains(gSys, "add_task_scope") || strings.Contains(gSys, "渗透测试") {
		t.Errorf("general goals system prompt leaked pentest scope/wording: %q", gSys)
	}
}

func TestF403PromptCatalogWrapupFindingBypassAndSkills(t *testing.T) {
	oldPolicy := FindingTrafficBindingEnabled
	t.Cleanup(func() { FindingTrafficBindingEnabled = oldPolicy })
	FindingTrafficBindingEnabled = func() bool { return true }

	seeds := BuiltinPromptSeeds()
	generalKeys := []string{"general_goals", "general_planner", "general_mainagent", "general_worker", "general_assistant"}
	for _, k := range generalKeys {
		body, ok := seeds[k]
		if !ok || strings.TrimSpace(body) == "" {
			t.Fatalf("BuiltinPromptSeeds missing %q", k)
		}
		if strings.Contains(body, "图片附件") || strings.Contains(body, "不含像素") {
			t.Errorf("BuiltinPromptSeeds[%q] must not embed attachment notice in seeded body", k)
		}
		if _, err := renderTmpl(body, chatPathVars("/data")); err != nil {
			t.Errorf("BuiltinPromptSeeds[%q] failed to render with chatVars: %v", k, err)
		}
	}

	// findingWorkflowTools must be a strict no-op for all general_* agents.
	tsx := NewToolSet(nil, "fixture")
	sampleTools := []actool.CoreTool{tsx.recordDeliverable(), tsx.addHint()}
	for _, k := range generalKeys {
		out, guidance := findingWorkflowTools(k, sampleTools)
		if guidance != "" || len(out) != len(sampleTools) {
			t.Errorf("findingWorkflowTools(%q) mutated general agent: len=%d guidance=%q", k, len(out), guidance)
		}
	}

	// Wrap-up defaults and writeback tools for general_* agents.
	for _, k := range []string{"general_worker", "general_planner", "general_mainagent"} {
		if got := WrapupDefault(k); got == genericWrapUpDefault || got == "" {
			t.Errorf("WrapupDefault(%q) fell back to generic default", k)
		}
		if turns := WrapupTurnsDefault(k); turns != 10 {
			t.Errorf("WrapupTurnsDefault(%q) = %d, want 10", k, turns)
		}
	}
	if tt := TaskTimeoutWrapupDefault("general_worker"); !strings.Contains(tt, "record_deliverable") {
		t.Errorf("TaskTimeoutWrapupDefault(general_worker) missing record_deliverable: %q", tt)
	}
	if tt := TaskTimeoutWrapupDefault("general_planner"); !strings.Contains(tt, "prove_goal") {
		t.Errorf("TaskTimeoutWrapupDefault(general_planner) missing prove_goal: %q", tt)
	}
	gwWB := wrapupWritebackTools("general_worker")
	if len(gwWB) != 2 || gwWB[0] != "record_deliverable" || gwWB[1] != "record_fact" {
		t.Errorf("wrapupWritebackTools(general_worker) = %v, want [record_deliverable record_fact]", gwWB)
	}
	gpWB := wrapupWritebackTools("general_planner")
	if len(gpWB) != 2 || gpWB[0] != "prove_goal" || gpWB[1] != "add_intent" {
		t.Errorf("wrapupWritebackTools(general_planner) = %v, want [prove_goal add_intent]", gpWB)
	}

	// Built-in system prompt builders carry artifact spec + attachment notice without traffic block.
	if s := generalPlannerSystem("Goal X", "/data", "/data/tasks/1"); !strings.Contains(s, "产物落盘规约") || !strings.Contains(s, "图片附件") {
		t.Errorf("generalPlannerSystem missing required code tails: %q", s)
	}
	if s := generalWorkerSystem("/data", "/data/tasks/1/i2"); !strings.Contains(s, "产物落盘规约") || !strings.Contains(s, "图片附件") || strings.Contains(s, "traffic_search") {
		t.Errorf("generalWorkerSystem unexpected content: %q", s)
	}
	if s := generalMainAgentSystem("Goal X", "/data", "/data/tasks/1"); !strings.Contains(s, "产物落盘规约") || !strings.Contains(s, "图片附件") {
		t.Errorf("generalMainAgentSystem missing required code tails: %q", s)
	}
	oldPrompt := PromptOverride
	t.Cleanup(func() { PromptOverride = oldPrompt })
	PromptOverride = nil
	if s := chatSystem("general_assistant", "/data", "/data/sessions/s1"); !strings.Contains(s, "ARTEX 通用自主助手") {
		t.Errorf("chatSystem(general_assistant) did not use generalAssistantDefaultTmpl fallback: %q", s)
	}

	// Verify all 4 built-in general skills load cleanly via norma/skill.LoadDir.
	skillsDir := filepath.Join("..", "skills")
	reg, err := skill.LoadDir(skillsDir)
	if err != nil {
		t.Fatalf("skill.LoadDir(%q) failed: %v", skillsDir, err)
	}
	for _, name := range []string{"deep-research", "software-engineering", "data-analysis", "long-horizon-ops"} {
		sk, ok := reg.Get(name)
		if !ok {
			t.Errorf("built-in general skill %q not loaded from %s", name, skillsDir)
			continue
		}
		if strings.TrimSpace(sk.Description) == "" || strings.TrimSpace(sk.Instructions) == "" {
			t.Errorf("skill %q missing description or instructions", name)
		}
		if !strings.Contains(sk.Instructions, "record_deliverable") {
			t.Errorf("skill %q instructions should reference record_deliverable", name)
		}
	}
}

func TestF403SecurityModeInvariance(t *testing.T) {
	// WriteCounts string format for security mode (Deliverables == 0) is byte-identical.
	if got := (WriteCounts{Facts: 2, Assets: 5, Findings: 1}).String(); got != "事实2 资产5 漏洞1" {
		t.Fatalf("security WriteCounts.String() regressed: %q", got)
	}
	// Mixed counts include deliverables.
	if got := (WriteCounts{Facts: 1, Assets: 2, Findings: 0, Deliverables: 3}).String(); got != "事实1 资产2 漏洞0 交付物3" {
		t.Fatalf("mixed WriteCounts.String() = %q", got)
	}

	// Security toolsets retain pentest tools and do NOT gain general-only tools.
	tsx := NewToolSet(nil, "sec")
	for name, tools := range map[string][]actool.CoreTool{
		"planner":   tsx.PlannerTools(),
		"worker":    tsx.WorkerTools(),
		"mainagent": tsx.MainAgentTools(),
	} {
		names := toolNameSet(tools)
		if !names["report_finding"] || !names["list_assets"] {
			t.Errorf("security %s lost core pentest tools: %v", name, names)
		}
		if names["record_deliverable"] || names["list_deliverables"] {
			t.Errorf("security %s unexpectedly gained general deliverable tools: %v", name, names)
		}
	}

	// Security wrapup defaults and writebacks stay unchanged.
	if WrapupDefault("worker") != settleWrapUpPrompt || WrapupDefault("planner") != plannerWrapUpDefault {
		t.Fatal("security wrapup defaults changed")
	}
	if wb := wrapupWritebackTools("worker"); len(wb) != 3 || wb[0] != "report_finding" {
		t.Fatalf("security worker writeback tools changed: %v", wb)
	}
}

func TestF403RecordDeliverableLinksFactAndProvesGoalLiveDB(t *testing.T) {
	d := testDB(t)
	t.Cleanup(func() { d.Close() })

	task, err := d.CreateTaskWithOptions(
		"Live integration test for record_deliverable -> prove_goal",
		"Produce verified analysis report",
		db.TaskCreateOptions{
			Name: fmt.Sprintf("f403-dual-live-%d", time.Now().UnixNano()),
			Mode: db.TaskModeGeneral,
		},
	)
	if err != nil {
		t.Fatalf("CreateTaskWithOptions: %v", err)
	}
	t.Cleanup(func() { _ = d.DeleteTask(task.ID) })

	ts := d.Exploration(task.ExplorationID)
	goalID, err := ts.AddNode(db.KindGoal, map[string]any{"text": "Produce verified analysis report"}, 5, "open", "goals", nil)
	if err != nil {
		t.Fatalf("AddNode goal: %v", err)
	}
	intentID, err := ts.AddNode(db.KindIntent, map[string]any{"summary": "Analyze dataset and write report"}, 5, "running", "planner", nil)
	if err != nil {
		t.Fatalf("AddNode intent: %v", err)
	}

	tsx := NewToolSet(ts, "worker-1")
	tsx.SetMode(db.TaskModeGeneral)
	tsx.SetTaskID(task.ID)
	tsx.SetDeliverableStore(d)
	tsx.SetOwnerNode(intentID)

	res, err := tsx.RecordDeliverableTool().Call(context.Background(), json.RawMessage(`{
		"title": "Dataset Analysis Report",
		"kind": "analysis",
		"summary": "All metrics verified.",
		"content_md": "## Findings\n- Metric A = 99.4%",
		"artifact_path": "i1/analysis.md",
		"status": "verified"
	}`), nil)
	if err != nil || res.IsError {
		t.Fatalf("record_deliverable failed: err=%v out=%s", err, res.Flatten())
	}
	var rec map[string]any
	if err := json.Unmarshal([]byte(res.Flatten()), &rec); err != nil {
		t.Fatalf("unmarshal record_deliverable: %v", err)
	}
	nodeID, ok := rec["node_id"].(float64)
	if !ok || nodeID <= 0 {
		t.Fatalf("expected positive linked node_id, got %+v", rec)
	}

	// Verify intent --yields--> fact edge was created.
	yielded, err := ts.FactsYielded(intentID)
	if err != nil {
		t.Fatalf("FactsYielded: %v", err)
	}
	foundYield := false
	for _, fid := range yielded {
		if fid == int64(nodeID) {
			foundYield = true
			break
		}
	}
	if !foundYield {
		t.Fatalf("expected intent %d --yields--> fact %d, got %v", intentID, int64(nodeID), yielded)
	}

	// Verify prove_goal works natively using the deliverable's linked node_id!
	proveRes, err := tsx.proveGoal().Call(context.Background(), json.RawMessage(fmt.Sprintf(`{
		"goal_id": %d,
		"evidence_id": %d,
		"reason": "Verified analysis report delivered"
	}`, goalID, int64(nodeID))), nil)
	if err != nil || proveRes.IsError {
		t.Fatalf("prove_goal with deliverable node_id failed: err=%v out=%s", err, proveRes.Flatten())
	}
	if !tsx.GoalMet {
		t.Fatalf("expected GoalMet=true after proving sole goal")
	}

	// Verify graphOverviewData includes the live deliverable with from_intent.
	ov := tsx.graphOverviewData()
	if ov["mode"] != db.TaskModeGeneral || ov["deliverables_total"] != 1 {
		t.Fatalf("unexpected live general overview: mode=%v total=%v", ov["mode"], ov["deliverables_total"])
	}
	if _, hasFindings := ov["findings_total"]; hasFindings {
		t.Fatalf("general overview must not include findings_total")
	}
}
