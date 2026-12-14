package agent

import (
	"context"
	"encoding/json"
	"errors"
	"iter"
	"os"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/Autumn-27/artex/db"
	"github.com/Autumn-27/norma/llm"
	actool "github.com/Autumn-27/norma/tool"
)

// =============================================================================
// F402 · AG-01: minor() singleton spin + minor→major backoff handoff
// =============================================================================

func TestF402AG01UnpairableSingletonsHaveZeroFoldableBlocks(t *testing.T) {
	// Construct the exact Task 14 production shape: 25 eligible cold singletons
	// with no edges and no shared parents (uncompressed >= c.n == 20, yet
	// g.group produces 0 blocks).
	nodes := make([]cgNode, 25)
	uncompressed := make(map[int64]bool, 25)
	for i := range nodes {
		id := int64(i + 1)
		nodes[i] = cgNode{ID: id, Kind: db.KindFact, State: "confirmed"}
		uncompressed[id] = true
	}
	g := newColdGraph(nodes, nil)
	c := NewCompactor(nil, "test")
	if got := len(g.group(uncompressed, c.params)); got != 0 {
		t.Fatalf("unpairable cold singletons produced %d blocks, want 0", got)
	}

	// Contrast: once two cold nodes share an edge, g.group yields a foldable block
	// so minor() immediately becomes eligible again even if major is backed off.
	gPair := newColdGraph(nodes, []cgEdge{{From: 1, To: 2, Rel: db.RelDerivedFrom}})
	if got := len(gPair.group(uncompressed, c.params)); got == 0 {
		t.Fatal("pairable cold nodes must produce at least 1 foldable block")
	}

	// Source-level wiring check: OnPlannerRound must gate needMinor on foldableBlocks > 0
	// and minor() must apply major backoff after the minor→major handoff.
	src, err := os.ReadFile("compaction.go")
	if err != nil {
		t.Fatalf("read compaction.go: %v", err)
	}
	s := string(src)
	if !strings.Contains(s, "needMinor := uncompressed >= c.n && foldableBlocks > 0") {
		t.Fatal("OnPlannerRound must gate needMinor on foldableBlocks > 0 (AG-01)")
	}
	handoffIdx := strings.Index(s, "if ad, e := ts.ActiveDigests(); e == nil && len(ad) >= c.m {")
	if handoffIdx < 0 {
		t.Fatal("minor→major handoff anchor missing")
	}
	handoffBody := s[handoffIdx:]
	if next := strings.Index(handoffBody, "\nfunc "); next >= 0 {
		handoffBody = handoffBody[:next]
	}
	if !strings.Contains(handoffBody, "c.applyMajorBackoff(ts.ID(), stats)") {
		t.Fatal("minor→major handoff must apply major backoff from stats.Noop() (AG-01)")
	}
}

func TestF402AG01ApplyMajorBackoffSemantics(t *testing.T) {
	silenceLog(t)
	c := NewCompactor(nil, "test")
	const exp int64 = 40201

	// No-op stats must arm backoff.
	noopStats := newRoundStats("minor")
	noopStats.setMode("major")
	noopStats.setNoop()
	c.applyMajorBackoff(exp, noopStats)
	if !c.majorBackedOff(exp) {
		t.Fatal("applyMajorBackoff with noop stats must arm backoff")
	}

	// Nil stats (direct test call without withRoundStats) must not disturb existing backoff.
	c.applyMajorBackoff(exp, nil)
	if !c.majorBackedOff(exp) {
		t.Fatal("applyMajorBackoff with nil stats must not clear existing backoff")
	}

	// Productive stats must clear backoff immediately.
	workStats := newRoundStats("minor")
	workStats.setMode("major")
	c.applyMajorBackoff(exp, workStats)
	if c.majorBackedOff(exp) {
		t.Fatal("applyMajorBackoff with non-noop stats must clear backoff")
	}
}

// =============================================================================
// F402 · AG-03: bgContext / commitContext lifecycle abort + CancelAndWait/Forget
// =============================================================================

func TestF402AG03BgContextHonorsParentCancel(t *testing.T) {
	c := NewCompactor(nil, "test")
	c.maxDur = 5 * time.Minute

	parent, cancelParent := context.WithCancelCause(context.Background())
	bg, cancelBg := c.bgContext(parent)
	defer cancelBg()

	if bg.Err() != nil {
		t.Fatalf("bg should start alive, got %v", bg.Err())
	}
	if dl, ok := bg.Deadline(); !ok || time.Until(dl) < 4*time.Minute {
		t.Fatalf("bg should carry maxDur deadline, ok=%v", ok)
	}

	cancelParent(AbortTaskDeleted)
	select {
	case <-bg.Done():
	case <-time.After(time.Second):
		t.Fatal("bgContext ignored parent AbortTaskDeleted cancellation (AG-03)")
	}
	if !errors.Is(context.Cause(bg), AbortTaskDeleted) {
		t.Fatalf("cause=%v, want AbortTaskDeleted", context.Cause(bg))
	}
}

func TestF402AG03CommitContextAbortsOnHardLifecycleCauseOnly(t *testing.T) {
	c := NewCompactor(nil, "test")
	c.commitBudget = 5 * time.Second

	// Hard lifecycle aborts must cancel commitContext both pre-cancelled and mid-commit.
	for _, cause := range []*AbortCause{
		AbortTaskDeleted,
		AbortShutdown,
		AbortPausedByUser,
		AbortPausedByOrchestrator,
		AbortPausedOnReload,
		AbortGoalMet,
	} {
		// Pre-cancelled
		pre, cancelPre := context.WithCancelCause(context.Background())
		cancelPre(cause)
		ccb, ccancel := c.commitContext(pre)
		if ccb.Err() == nil {
			ccancel()
			t.Fatalf("commitContext stayed alive for pre-cancelled %s (AG-03)", cause.Code)
		}
		ccancel()

		// Mid-commit cancellation
		live, cancelLive := context.WithCancelCause(context.Background())
		ccb2, ccancel2 := c.commitContext(live)
		if ccb2.Err() != nil {
			ccancel2()
			t.Fatalf("commitContext started dead for live ctx: %v", ccb2.Err())
		}
		cancelLive(cause)
		select {
		case <-ccb2.Done():
		case <-time.After(time.Second):
			ccancel2()
			t.Fatalf("commitContext did not abort mid-commit on %s (AG-03)", cause.Code)
		}
		ccancel2()
	}

	// Anti-regression (F219): round timeout expiry and plain cancel must still keep commitBudget alive.
	timedOut, cancelTO := context.WithTimeout(context.Background(), time.Millisecond)
	defer cancelTO()
	<-timedOut.Done()
	ccbTO, ccancelTO := c.commitContext(timedOut)
	defer ccancelTO()
	if ccbTO.Err() != nil {
		t.Fatalf("commitContext must survive round DeadlineExceeded (F219), got %v", ccbTO.Err())
	}

	plain, cancelPlain := context.WithCancel(context.Background())
	ccbPlain, ccancelPlain := c.commitContext(plain)
	defer ccancelPlain()
	cancelPlain()
	time.Sleep(15 * time.Millisecond)
	if ccbPlain.Err() != nil {
		t.Fatalf("commitContext must survive plain cancel (F219), got %v", ccbPlain.Err())
	}
}

func TestF402AG03CancelAndWaitAndForget(t *testing.T) {
	// Nil safety
	var nilComp *Compactor
	if err := nilComp.CancelAndWait(context.Background(), 1); err != nil {
		t.Fatalf("nil CancelAndWait: %v", err)
	}
	nilComp.Forget(1)

	c := NewCompactor(nil, "test")
	const exp int64 = 40203
	if !c.tryStart(exp) {
		t.Fatal("tryStart failed")
	}
	runCtx, runCancel := context.WithCancelCause(context.Background())
	run := c.registerRun(exp, runCancel)

	gotCause := make(chan error, 1)
	go func() {
		defer c.finishRun(exp, run)
		<-runCtx.Done()
		gotCause <- context.Cause(runCtx)
	}()

	waitCtx, cancelWait := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancelWait()
	if err := c.CancelAndWait(waitCtx, exp); err != nil {
		t.Fatalf("CancelAndWait: %v", err)
	}
	if err := <-gotCause; !errors.Is(err, AbortTaskDeleted) {
		t.Fatalf("CancelAndWait cause=%v, want AbortTaskDeleted", err)
	}

	c.noteMajorNoop(exp)
	c.Forget(exp)
	c.mu.Lock()
	_, hasLast := c.lastRun[exp]
	_, hasNoop := c.noopUntil[exp]
	_, hasRun := c.running[exp]
	_, hasAct := c.active[exp]
	c.mu.Unlock()
	if hasLast || hasNoop || hasRun || hasAct {
		t.Fatalf("Forget leaked state: last=%v noop=%v running=%v active=%v", hasLast, hasNoop, hasRun, hasAct)
	}
}

// =============================================================================
// F402 · AG-02: batch writeback tools return IsError=true on failure
// =============================================================================

func f402ResultText(r actool.Result) string {
	var b strings.Builder
	for _, blk := range r.Content {
		if blk.Type == llm.BlockText {
			b.WriteString(blk.Text)
		}
	}
	return b.String()
}

func TestF402AG02BatchWriteResultSemantics(t *testing.T) {
	// Full success -> IsError=false, no failed/errors/hint fields.
	okRes, err := batchWriteResult("record_fact", map[string]any{"ids": []int64{10, 11}}, 2, nil)
	if err != nil {
		t.Fatalf("batchWriteResult success err: %v", err)
	}
	okText := f402ResultText(okRes)
	if okRes.IsError {
		t.Fatalf("full-batch success must have IsError=false: %s", okText)
	}
	var okBody map[string]any
	if err := json.Unmarshal([]byte(okText), &okBody); err != nil {
		t.Fatalf("unmarshal ok body: %v", err)
	}
	if _, has := okBody["failed"]; has {
		t.Fatalf("full-batch success must not contain failed: %v", okBody)
	}

	// Partial failure -> IsError=true, preserves ids + reopened + failed + errors + hint.
	partRes, err := batchWriteResult(
		"add_intent",
		map[string]any{"ids": []int64{42, 0}, "reopened": map[string]int64{"0": 42}},
		2,
		map[string]string{"1": "summary 不能为空"},
	)
	if err != nil {
		t.Fatalf("batchWriteResult partial err: %v", err)
	}
	partText := f402ResultText(partRes)
	if !partRes.IsError {
		t.Fatalf("partial failure must set IsError=true (AG-02): %s", partText)
	}
	var partBody map[string]any
	if err := json.Unmarshal([]byte(partText), &partBody); err != nil {
		t.Fatalf("unmarshal partial body: %v", err)
	}
	if partBody["failed"] != float64(1) {
		t.Fatalf("failed=%v, want 1", partBody["failed"])
	}
	if _, ok := partBody["reopened"]; !ok {
		t.Fatalf("partial failure must preserve reopened field: %v", partBody)
	}
	if hint, _ := partBody["hint"].(string); hint == "" {
		t.Fatalf("partial failure must include hint: %v", partBody)
	}
}

func TestF402AG02BatchToolsReturnIsErrorOnZeroOfNFailure(t *testing.T) {
	dead := f368DeadStoreAgent(t)
	ts := NewToolSet(dead.Exploration(1), "worker")
	ts.SetTaskID(1)
	ts.SetAssetStore(dead.Assets(), dead.Companies())

	cases := []struct {
		name  string
		tool  actool.CoreTool
		input string
	}{
		{"record_fact", ts.recordFact(), `{"facts":[{"summary":""},{"summary":"  "}]}`},
		{"add_intent", ts.addIntent(), `{"intents":[{"summary":""}]}`},
		{"set_goals", ts.setGoals(), `{"goals":[{"text":""}]}`},
		{"set_constraints", ts.setConstraints(), `{"constraints":[{"text":""}]}`},
		{"add_hint", ts.addHint(), `{"hints":[{"text":""}]}`},
		{"add_task_scope", ts.addTaskScope(), `{"entries":[{"kind":"invalid_kind","value":"example.com"}]}`},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			res, err := tc.tool.Call(context.Background(), json.RawMessage(tc.input), nil)
			if err != nil {
				t.Fatalf("%s returned Go error: %v", tc.name, err)
			}
			txt := f402ResultText(res)
			if !res.IsError {
				t.Fatalf("%s returned IsError=false on 0/N total batch failure (AG-02): %s", tc.name, txt)
			}
			var body map[string]any
			if err := json.Unmarshal([]byte(txt), &body); err != nil {
				t.Fatalf("%s error payload must stay valid JSON: %v (raw=%q)", tc.name, err, txt)
			}
			if _, ok := body["errors"]; !ok {
				t.Fatalf("%s missing errors map: %v", tc.name, body)
			}
			if f, _ := body["failed"].(float64); f < 1 {
				t.Fatalf("%s failed=%v, want >= 1", tc.name, body["failed"])
			}
		})
	}
}

// =============================================================================
// F402 · AG-04: hiddenMembersFor fail-safe + F368 gate + graphOverviewData wiring
// =============================================================================

func TestF402AG04HiddenMembersForFailsSafeAndHonorsF368Gate(t *testing.T) {
	dead := f368DeadStoreAgent(t)
	store := dead.Exploration(1)

	// Force PG availability into backoff window using a real dead-handle failure.
	frozen := time.Date(2026, 12, 14, 2, 30, 0, 0, time.UTC)
	avail := db.NewAvailabilityForTest(func() time.Time { return frozen }, nil)
	prev := db.SetPGAvailabilityForTest(avail)
	t.Cleanup(func() { db.SetPGAvailabilityForTest(prev) })

	// Prime the outage state before capturing logs so we only measure calls inside the backoff window.
	if _, err := store.CoveredMembers(); err == nil {
		t.Fatal("dead handle unexpectedly succeeded")
	} else if !db.NotePGError(err) {
		t.Fatalf("dead handle error not recognized as unavailable: %v", err)
	}

	sink := f368CaptureLogsAgent(t)

	var wg sync.WaitGroup
	for i := 0; i < 16; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			hidden := hiddenMembersFor(store)
			if hidden(123) {
				t.Errorf("hiddenMembersFor must fail safe (return false) when DB is unavailable")
			}
		}()
	}
	wg.Wait()

	if n, out := sink.lines(); n != 0 {
		t.Fatalf("hiddenMembersFor logged %d lines during PG backoff window (expected 0):\n%s", n, out)
	}

	// Verify graphOverviewData delegates to hiddenMembersFor instead of nil hotAtRender.
	src, err := os.ReadFile("tools.go")
	if err != nil {
		t.Fatalf("read tools.go: %v", err)
	}
	if !strings.Contains(string(src), "hidden := hiddenMembersFor(t.ts)") {
		t.Fatal("graphOverviewData must reuse hiddenMembersFor(t.ts) (AG-04)")
	}
	if strings.Contains(string(src), "var hotAtRender map[int64]bool") {
		t.Fatal("stale nil-map hotAtRender copy still present in tools.go (AG-04)")
	}
}

// =============================================================================
// F402 · AG-05: DecomposeGoalsWithProvider wires AugmentTools & guards task-less scope
// =============================================================================

type f402GoalsProvider struct {
	mu      sync.Mutex
	lastReq llm.CompletionRequest
}

func (p *f402GoalsProvider) Complete(_ context.Context, req llm.CompletionRequest) (llm.Message, string, llm.Usage, error) {
	p.mu.Lock()
	p.lastReq = req
	p.mu.Unlock()
	return llm.Message{Role: llm.RoleAssistant, Content: []llm.ContentBlock{llm.TextBlock("done")}}, "end_turn", llm.Usage{}, nil
}

func (p *f402GoalsProvider) Stream(_ context.Context, req llm.CompletionRequest) iter.Seq2[llm.StreamEvent, error] {
	p.mu.Lock()
	p.lastReq = req
	p.mu.Unlock()
	return func(yield func(llm.StreamEvent, error) bool) {
		yield(llm.StreamEvent{Type: llm.SETextDelta, Text: "done"}, nil)
		yield(llm.StreamEvent{Type: llm.SEMessageDelta, StopReason: "end_turn"}, nil)
		yield(llm.StreamEvent{Type: llm.SEMessageStop}, nil)
	}
}

func TestF402AG05DecomposeGoalsWiresAugmentToolsAndGuardsTasklessScope(t *testing.T) {
	// 1. BuiltinToolSeeds must bind "goals" to add_task_scope as well as set_goals & set_constraints.
	seeds := BuiltinToolSeeds()
	byKey := make(map[string]ToolSeed, len(seeds))
	for _, s := range seeds {
		byKey[s.Key] = s
	}
	for _, k := range []string{"set_goals", "set_constraints", "add_task_scope"} {
		s, ok := byKey[k]
		if !ok {
			t.Fatalf("seed %q missing", k)
		}
		found := false
		for _, a := range s.Agents {
			if a == "goals" {
				found = true
				break
			}
		}
		if !found {
			t.Fatalf("seed %q agents=%v missing \"goals\" (AG-05)", k, s.Agents)
		}
	}

	origAugment := ToolAugment
	origResolve := ToolResolve
	t.Cleanup(func() {
		ToolAugment = origAugment
		ToolResolve = origResolve
	})

	// 2. Task-less run (as==nil, taskID==0): ToolResolve override applies, cleanup runs,
	//    and server-injected domainReg["add_task_scope"] is stripped.
	cleanedUp := false
	var seenAgent string
	var seenRunInfo RunInfo
	ToolAugment = func(_ context.Context, agentKey string) ([]actool.CoreTool, DeferredInfo, func()) {
		return nil, DeferredInfo{}, func() { cleanedUp = true }
	}
	ToolResolve = func(ctx context.Context, agentKey string, tools []actool.CoreTool) []actool.CoreTool {
		seenAgent = agentKey
		seenRunInfo = RunInfoFrom(ctx)
		out := make([]actool.CoreTool, 0, len(tools)+1)
		for _, tool := range tools {
			if tool.Name() == "set_goals" {
				out = append(out, DecorateTool(tool, "CUSTOM_GOALS_OVERRIDE_DESC", nil))
				continue
			}
			out = append(out, tool)
		}
		// Simulate server/assembly.go injecting domainReg["add_task_scope"] (taskID=0).
		dummyTS := NewToolSet(nil, "")
		out = append(out, dummyTS.addTaskScope())
		return out
	}

	prov := &f402GoalsProvider{}
	if _, err := DecomposeGoalsWithProvider(context.Background(), prov, t.TempDir(), "test goal", "desc", nil, nil, 0, false, 0, nil); err != nil {
		t.Fatalf("DecomposeGoalsWithProvider task-less: %v", err)
	}
	if !cleanedUp {
		t.Fatal("AugmentTools cleanup was not called in DecomposeGoalsWithProvider")
	}
	if seenAgent != "goals" {
		t.Fatalf("ToolResolve saw agentKey=%q, want \"goals\"", seenAgent)
	}
	if seenRunInfo.TaskID != 0 {
		t.Fatalf("RunInfo.TaskID=%d, want 0", seenRunInfo.TaskID)
	}
	hasCustomDesc := false
	for _, spec := range prov.lastReq.Tools {
		if spec.Name == "add_task_scope" {
			t.Fatal("task-less goals run leaked server-injected add_task_scope (AG-05)")
		}
		if spec.Name == "set_goals" && spec.Description == "CUSTOM_GOALS_OVERRIDE_DESC" {
			hasCustomDesc = true
		}
	}
	if !hasCustomDesc {
		t.Fatal("ToolResolve description override did not reach goals LLM request (AG-05)")
	}
	if strings.Contains(strings.Join(prov.lastReq.System, "\n"), "add_task_scope") {
		t.Fatal("task-less goals prompt must not include goalsScopeTail")
	}

	// 3. Task-backed run where DB disables add_task_scope -> goalsScopeTail must also be omitted.
	dead := f368DeadStoreAgent(t)
	ToolResolve = func(ctx context.Context, agentKey string, tools []actool.CoreTool) []actool.CoreTool {
		seenRunInfo = RunInfoFrom(ctx)
		var out []actool.CoreTool
		for _, tool := range tools {
			if tool.Name() == "add_task_scope" {
				continue // simulate DB disabled/unbound
			}
			out = append(out, tool)
		}
		return out
	}
	prov2 := &f402GoalsProvider{}
	if _, err := DecomposeGoalsWithProvider(context.Background(), prov2, t.TempDir(), "test goal", "desc", dead.Assets(), nil, 42, false, 0, nil); err != nil {
		t.Fatalf("DecomposeGoalsWithProvider task-backed disabled scope: %v", err)
	}
	if seenRunInfo.TaskID != 42 {
		t.Fatalf("RunInfo.TaskID=%d, want 42", seenRunInfo.TaskID)
	}
	if strings.Contains(strings.Join(prov2.lastReq.System, "\n"), "add_task_scope") {
		t.Fatal("goalsScopeTail must not be appended when add_task_scope was dropped by ToolResolve")
	}

	// 4. Task-backed run where add_task_scope survives -> both tool & goalsScopeTail present.
	ToolResolve = func(_ context.Context, _ string, tools []actool.CoreTool) []actool.CoreTool {
		return tools
	}
	prov3 := &f402GoalsProvider{}
	if _, err := DecomposeGoalsWithProvider(context.Background(), prov3, t.TempDir(), "test goal", "desc", dead.Assets(), nil, 42, false, 0, nil); err != nil {
		t.Fatalf("DecomposeGoalsWithProvider task-backed enabled scope: %v", err)
	}
	hasScopeTool := false
	for _, spec := range prov3.lastReq.Tools {
		if spec.Name == "add_task_scope" {
			hasScopeTool = true
		}
	}
	if !hasScopeTool {
		t.Fatal("task-backed goals run missing add_task_scope tool")
	}
	if !strings.Contains(strings.Join(prov3.lastReq.System, "\n"), "add_task_scope") {
		t.Fatal("task-backed goals run missing goalsScopeTail")
	}
}

// =============================================================================
// F402 · AG-06: list_findings, list_goals, prove_goal surface DB errors
// =============================================================================

func TestF402AG06ListFindingsListGoalsProveGoalSurfaceDBErrors(t *testing.T) {
	dead := f368DeadStoreAgent(t)
	ts := NewToolSet(dead.Exploration(1), "planner")
	ts.SetTaskID(1)

	resF, err := ts.listFindings().Call(context.Background(), json.RawMessage(`{}`), nil)
	if err != nil {
		t.Fatalf("list_findings Go err: %v", err)
	}
	if !resF.IsError {
		t.Fatalf("list_findings swallowed DB error and returned IsError=false (AG-06): %q", f402ResultText(resF))
	}

	resG, err := ts.listGoals().Call(context.Background(), json.RawMessage(`{}`), nil)
	if err != nil {
		t.Fatalf("list_goals Go err: %v", err)
	}
	if !resG.IsError {
		t.Fatalf("list_goals swallowed DB error and returned IsError=false (AG-06): %q", f402ResultText(resG))
	}

	resP, err := ts.proveGoal().Call(context.Background(), json.RawMessage(`{"goal_id":1,"evidence_id":2}`), nil)
	if err != nil {
		t.Fatalf("prove_goal Go err: %v", err)
	}
	pText := f402ResultText(resP)
	if !resP.IsError {
		t.Fatalf("prove_goal swallowed DB error and returned IsError=false (AG-06): %q", pText)
	}
	if !strings.Contains(pText, "读取目标节点失败") {
		t.Fatalf("prove_goal should distinguish DB read error from invalid goal kind, got: %q", pText)
	}

	// Verify Link and SetNodeState errors in proveGoal are checked in source (not `_ =`).
	src, err := os.ReadFile("tools.go")
	if err != nil {
		t.Fatalf("read tools.go: %v", err)
	}
	s := string(src)
	if strings.Contains(s, "_ = t.ts.Link(ev, db.RelProves, goal)") {
		t.Fatal("proveGoal still ignores t.ts.Link error (AG-06)")
	}
	if strings.Contains(s, "_ = t.ts.SetNodeState(goal, \"met\")") {
		t.Fatal("proveGoal still ignores t.ts.SetNodeState error (AG-06)")
	}
}
