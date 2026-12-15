package server

import (
	"context"
	"encoding/json"
	"fmt"
	"iter"
	"math"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strconv"
	"sync"
	"testing"
	"time"

	"github.com/Autumn-27/artex/agent"
	"github.com/Autumn-27/artex/db"
	"github.com/Autumn-27/artex/llmrec"
	"github.com/Autumn-27/artex/sidequestion"
	"github.com/Autumn-27/norma/llm"
	actool "github.com/Autumn-27/norma/tool"
	"github.com/Autumn-27/norma/transcript"
)

func TestF405SortedDeferredBindNamesAndSortCoreTools(t *testing.T) {
	binds := map[string][]string{
		"z_custom": {"worker", "planner"},
		"a_custom": {"worker"},
		"m_custom": {"planner"},
		"d_custom": {"worker"},
		"b_custom": {"worker", "mainagent"},
		"k_custom": {"worker"},
		"x_custom": {"mainagent"},
		"c_custom": {"worker"},
	}
	want := []string{"a_custom", "b_custom", "c_custom", "d_custom", "k_custom", "z_custom"}
	for i := 0; i < 50; i++ {
		got := sortedDeferredBindNames(binds, "worker")
		if !reflect.DeepEqual(got, want) {
			t.Fatalf("iteration %d: sortedDeferredBindNames = %v, want %v", i, got, want)
		}
	}

	makeTool := func(name string) actool.CoreTool {
		return actool.Build(actool.Spec{
			Name:        name,
			Description: name,
			Schema:      map[string]any{"type": "object"},
			Run: func(context.Context, json.RawMessage, *actool.ToolContext) (actool.Result, error) {
				return actool.Result{}, nil
			},
		})
	}
	tools := []actool.CoreTool{makeTool("z_t"), makeTool("a_t"), makeTool("m_t"), makeTool("b_t")}
	sortCoreTools(tools)
	gotNames := make([]string, len(tools))
	for i, tool := range tools {
		gotNames[i] = tool.Name()
	}
	wantTools := []string{"a_t", "b_t", "m_t", "z_t"}
	if !reflect.DeepEqual(gotNames, wantTools) {
		t.Fatalf("sortCoreTools = %v, want %v", gotNames, wantTools)
	}
}

func TestF405SideStickySessionID(t *testing.T) {
	var s Server
	cases := []struct {
		name       string
		parent     sidequestion.Parent
		exchangeID string
		want       string
	}{
		{
			name:       "conversation parent",
			parent:     sidequestion.Parent{ConversationID: 42},
			exchangeID: "req-1",
			want:       "conv-42",
		},
		{
			name:       "task-attributed conversation prefers conversation session id",
			parent:     sidequestion.Parent{ConversationID: 42, TaskID: 7, ExplorationID: 14},
			exchangeID: "req-2",
			want:       "conv-42",
		},
		{
			name:       "worker parent reuses WorkerSessionID",
			parent:     sidequestion.Parent{TaskID: 7, ExplorationID: 14, IntentID: 99},
			exchangeID: "req-3",
			want:       agent.WorkerSessionID(14, 99),
		},
		{
			name:       "mainagent parent reuses exp-main",
			parent:     sidequestion.Parent{TaskID: 7, ExplorationID: 14},
			exchangeID: "req-4",
			want:       "exp14-main",
		},
		{
			name:       "fallback when no parent session id present",
			parent:     sidequestion.Parent{},
			exchangeID: "req-5",
			want:       "exp0-btw-req-5",
		},
		{
			name:       "fallback when both parent and exchange empty",
			parent:     sidequestion.Parent{},
			exchangeID: "",
			want:       "btw",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := s.sideStickySessionID(tc.parent, tc.exchangeID); got != tc.want {
				t.Fatalf("sideStickySessionID(%+v, %q) = %q, want %q", tc.parent, tc.exchangeID, got, tc.want)
			}
		})
	}
}

type sessionCaptureProvider struct {
	mu         sync.Mutex
	sessionIDs []string
}

func (p *sessionCaptureProvider) Stream(ctx context.Context, _ llm.CompletionRequest) iter.Seq2[llm.StreamEvent, error] {
	return func(yield func(llm.StreamEvent, error) bool) {
		p.mu.Lock()
		p.sessionIDs = append(p.sessionIDs, transcript.SessionIDFrom(ctx))
		p.mu.Unlock()
		if !yield(llm.StreamEvent{
			Type:  llm.SEMessageStart,
			Usage: llm.Usage{InputTokens: 1000, CacheReadTokens: 980, OutputTokens: 20},
		}, nil) {
			return
		}
		if !yield(llm.StreamEvent{Type: llm.SETextDelta, Text: "sticky ok"}, nil) {
			return
		}
		yield(llm.StreamEvent{Type: llm.SEMessageStop}, nil)
	}
}

func (p *sessionCaptureProvider) Complete(ctx context.Context, _ llm.CompletionRequest) (llm.Message, string, llm.Usage, error) {
	p.mu.Lock()
	p.sessionIDs = append(p.sessionIDs, transcript.SessionIDFrom(ctx))
	p.mu.Unlock()
	return llm.Message{
		Role:    llm.RoleAssistant,
		Content: []llm.ContentBlock{llm.TextBlock("sticky ok")},
	}, "end_turn", llm.Usage{InputTokens: 1000, CacheReadTokens: 980, OutputTokens: 20}, nil
}

func (p *sessionCaptureProvider) lastSessionID() string {
	p.mu.Lock()
	defer p.mu.Unlock()
	if len(p.sessionIDs) == 0 {
		return ""
	}
	return p.sessionIDs[len(p.sessionIDs)-1]
}

func TestF405SideRunReusesParentSessionIDAndMetersBtwLane(t *testing.T) {
	f := newSideHTTPFixture(t)
	if err := f.m.pg.EnsureLLMUsageTable(); err != nil {
		t.Fatalf("EnsureLLMUsageTable: %v", err)
	}
	capProv := &sessionCaptureProvider{}
	recProv := llmrec.Wrap(capProv, f.m.pg, "deepseek-chat", "ds-sticky", "", "", func() bool { return false })
	f.s.cfgMu.Lock()
	f.s.llmDirect = bindSideProvider(recProv, f.s.llmCfg, 0, "fixture")
	f.s.cfgMu.Unlock()

	// 1. Conversation parent -> conv-<id>
	convParent, convPath := f.conversation(t)
	f.checkpoint(t, convParent)
	e1 := decodeSide(t, f.call(t, "POST", convPath, map[string]string{"question": "q1", "client_request_id": "f405-conv"}, 202))
	waitSide(t, f.m.pg, e1.ID, "completed")
	wantConvSID := convSessionID(convParent.ConversationID)
	if got := capProv.lastSessionID(); got != wantConvSID {
		t.Fatalf("conversation /btw session id = %q, want %q", got, wantConvSID)
	}

	// 2. Worker parent -> exp<expID>-worker-i<iid>, while llm_usage still tags worker="btw"
	task, err := f.m.CreateTask("f405 sticky side", "context", nil, 0, 0)
	if err != nil {
		t.Fatal(err)
	}
	taskID, _ := strconv.ParseInt(task.ID, 10, 64)
	t.Cleanup(func() {
		_, _ = f.m.pg.Exec(`DELETE FROM llm_usage WHERE task_id = $1`, task.ID)
		_ = f.m.pg.DeleteTask(taskID)
	})
	iid, err := task.Store.AddNode(db.KindIntent, map[string]any{"summary": "worker sticky"}, 1, "paused", "planner", nil)
	if err != nil {
		t.Fatal(err)
	}
	workerParent := sidequestion.Parent{TaskID: taskID, ExplorationID: task.ExpID, IntentID: iid}
	f.checkpoint(t, workerParent)
	workerPath := fmt.Sprintf("/api/tasks/%s/intents/%d/side-questions", task.ID, iid)
	e2 := decodeSide(t, f.call(t, "POST", workerPath, map[string]string{"question": "q2", "client_request_id": "f405-worker"}, 202))
	waitSide(t, f.m.pg, e2.ID, "completed")

	wantWorkerSID := agent.WorkerSessionID(task.ExpID, iid)
	if got := capProv.lastSessionID(); got != wantWorkerSID {
		t.Fatalf("worker /btw session id = %q, want %q", got, wantWorkerSID)
	}

	lanes, err := f.m.pg.TokenByWorker(task.ID)
	if err != nil {
		t.Fatalf("TokenByWorker: %v", err)
	}
	if len(lanes) != 1 || lanes[0].Worker != "btw" {
		t.Fatalf("expected llm_usage lane 'btw' for worker /btw call, got %+v", lanes)
	}
	if math.Abs(lanes[0].CacheHitRate-98.0) > 1e-9 {
		t.Fatalf("expected 98.0%% hit rate for /btw call, got %+v", lanes[0])
	}
}

func TestF405UsageEndpointsNilPGIncludeEmptyByWorker(t *testing.T) {
	s := &Server{m: &Manager{}}

	req1 := httptest.NewRequest(http.MethodGet, "/api/llm/records/by-model?task=42", nil)
	rec1 := httptest.NewRecorder()
	s.pgTokenByModel(rec1, req1)
	if rec1.Code != http.StatusOK {
		t.Fatalf("pgTokenByModel nil pg status=%d", rec1.Code)
	}
	var body1 struct {
		Models   []db.ModelTokenStat `json:"models"`
		ByWorker []db.WorkerUsage    `json:"by_worker"`
	}
	if err := json.Unmarshal(rec1.Body.Bytes(), &body1); err != nil {
		t.Fatalf("decode by-model: %v", err)
	}
	if body1.Models == nil || body1.ByWorker == nil {
		t.Fatalf("expected non-nil empty arrays, got %s", rec1.Body.String())
	}

	req2 := httptest.NewRequest(http.MethodGet, "/api/tokens/usage?days=7", nil)
	rec2 := httptest.NewRecorder()
	s.pgUsageStats(rec2, req2)
	if rec2.Code != http.StatusOK {
		t.Fatalf("pgUsageStats nil pg status=%d", rec2.Code)
	}
	var body2 struct {
		ByProfile []db.ProfileUsage    `json:"by_profile"`
		Daily     []db.ProfileDayUsage `json:"daily"`
		ByWorker  []db.WorkerUsage     `json:"by_worker"`
	}
	if err := json.Unmarshal(rec2.Body.Bytes(), &body2); err != nil {
		t.Fatalf("decode usage: %v", err)
	}
	if body2.ByProfile == nil || body2.Daily == nil || body2.ByWorker == nil {
		t.Fatalf("expected non-nil empty arrays, got %s", rec2.Body.String())
	}
}

func TestF405UsageEndpointsReturnByWorkerBreakdown(t *testing.T) {
	dsn, _, err := db.DSN()
	if err != nil {
		f169DBUnavailable(t, err)
	}
	pg, err := db.Open(dsn)
	if err != nil {
		f169DBUnavailable(t, err)
	}
	t.Cleanup(func() { pg.Close() })
	if err := pg.EnsureLLMUsageTable(); err != nil {
		t.Fatalf("EnsureLLMUsageTable: %v", err)
	}

	taskID := fmt.Sprintf("f405-http-%d", time.Now().UnixNano())
	t.Cleanup(func() {
		_, _ = pg.Exec(`DELETE FROM llm_usage WHERE task_id = $1`, taskID)
	})

	for _, u := range []*db.LLMUsage{
		{TaskID: taskID, Worker: "worker", Model: "deepseek-chat", ProfileName: "ds-f405", InputTokens: 10000, OutputTokens: 400, CacheRead: 9860, Status: "ok"},
		{TaskID: taskID, Worker: "compactor", Model: "deepseek-chat", ProfileName: "ds-f405", InputTokens: 2000, OutputTokens: 200, CacheRead: 240, Status: "ok"},
	} {
		if err := pg.InsertLLMUsage(u); err != nil {
			t.Fatalf("InsertLLMUsage: %v", err)
		}
	}

	s := &Server{m: &Manager{pg: pg}}

	// 1. Per-task endpoint: GET /api/llm/records/by-model?task=<id>
	req1 := httptest.NewRequest(http.MethodGet, "/api/llm/records/by-model?task="+taskID, nil)
	rec1 := httptest.NewRecorder()
	s.pgTokenByModel(rec1, req1)
	if rec1.Code != http.StatusOK {
		t.Fatalf("pgTokenByModel status=%d body=%s", rec1.Code, rec1.Body.String())
	}
	var resp1 struct {
		Models   []db.ModelTokenStat `json:"models"`
		ByWorker []db.WorkerUsage    `json:"by_worker"`
	}
	if err := json.Unmarshal(rec1.Body.Bytes(), &resp1); err != nil {
		t.Fatalf("decode by-model: %v", err)
	}
	if len(resp1.Models) != 1 || resp1.Models[0].Model != "deepseek-chat" {
		t.Fatalf("unexpected models: %+v", resp1.Models)
	}
	if len(resp1.ByWorker) != 2 {
		t.Fatalf("expected 2 worker lanes, got %+v", resp1.ByWorker)
	}
	if resp1.ByWorker[0].Worker != "worker" || math.Abs(resp1.ByWorker[0].CacheHitRate-98.6) > 1e-9 {
		t.Fatalf("unexpected worker lane[0]: %+v", resp1.ByWorker[0])
	}
	if resp1.ByWorker[1].Worker != "compactor" || math.Abs(resp1.ByWorker[1].CacheHitRate-12.0) > 1e-9 {
		t.Fatalf("unexpected worker lane[1]: %+v", resp1.ByWorker[1])
	}

	// 2. Global dashboard endpoint: GET /api/tokens/usage?days=7
	req2 := httptest.NewRequest(http.MethodGet, "/api/tokens/usage?days=7", nil)
	rec2 := httptest.NewRecorder()
	s.pgUsageStats(rec2, req2)
	if rec2.Code != http.StatusOK {
		t.Fatalf("pgUsageStats status=%d body=%s", rec2.Code, rec2.Body.String())
	}
	var resp2 struct {
		ByProfile []db.ProfileUsage    `json:"by_profile"`
		Daily     []db.ProfileDayUsage `json:"daily"`
		ByWorker  []db.WorkerUsage     `json:"by_worker"`
	}
	if err := json.Unmarshal(rec2.Body.Bytes(), &resp2); err != nil {
		t.Fatalf("decode usage: %v", err)
	}
	foundWorker, foundCompactor := false, false
	for _, w := range resp2.ByWorker {
		if w.Worker == "worker" {
			foundWorker = true
		}
		if w.Worker == "compactor" {
			foundCompactor = true
		}
	}
	if !foundWorker || !foundCompactor {
		t.Fatalf("pgUsageStats by_worker missing expected lanes: %+v", resp2.ByWorker)
	}
}
