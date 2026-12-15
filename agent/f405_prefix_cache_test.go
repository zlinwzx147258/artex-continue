package agent

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/Autumn-27/artex/db"
	actool "github.com/Autumn-27/norma/tool"
)

func TestF405ParallelWorkersShareStaticSystemPrefix(t *testing.T) {
	prev := PromptOverride
	t.Cleanup(func() { PromptOverride = prev })
	PromptOverride = func(key string) (string, bool) {
		return "STATIC_WORKER_BODY_" + key, true
	}

	constraints := "\n\n【操作约束】\n- allow: workspace-only"
	def := DeferredInfo{
		FindingGuidance: "\n\nSTATIC_FINDING_GUIDANCE_BLOCK",
		Deferred:        []string{"mcp__docs__search", "mcp__browser__open"},
		GlobalNames:     []string{"mcp__docs__search", "mcp__browser__open"},
	}

	intent1 := &db.Node{ID: 101, Payload: json.RawMessage(`{"summary":"analyze module A","asset_ids":[1]}`)}
	intent2 := &db.Node{ID: 102, Payload: json.RawMessage(`{"summary":"analyze module B","asset_ids":[2]}`)}
	assets1 := []*db.Asset{{ID: 1, Type: "service", URL: "https://a.example.test", LastSeen: "2026-12-14T10:00:00Z"}}
	assets2 := []*db.Asset{{ID: 2, Type: "service", URL: "https://b.example.test", LastSeen: "2026-12-14T10:00:05Z"}}

	for _, general := range []bool{false, true} {
		modeName := "security"
		if general {
			modeName = "general"
		}
		t.Run(modeName, func(t *testing.T) {
			sys1, b1 := buildWorkerSystem(general, "127.0.0.1:8080", "/ca.pem", "/data", constraints, def)
			sys2, b2 := buildWorkerSystem(general, "127.0.0.1:8080", "/ca.pem", "/data", constraints, def)
			m1 := buildWorkerIntentMandate(general, "/data/tasks/7/i101", intent1, assets1)
			m2 := buildWorkerIntentMandate(general, "/data/tasks/7/i102", intent2, assets2)

			// F409: Entire worker SystemPrompt is 100% shared static prefix across
			// parallel workers (no per-intent tail inside instructions before tools).
			if b1 != 2 || b2 != 2 {
				t.Fatalf("DynamicBoundary = (%d, %d), want (2, 2) covering static body + deferred tools", b1, b2)
			}
			if len(sys1) != 2 || len(sys2) != 2 {
				t.Fatalf("len(sys) = (%d, %d), want (2, 2)", len(sys1), len(sys2))
			}
			for i := 0; i < b1; i++ {
				if sys1[i] != sys2[i] {
					t.Fatalf("shared static segment[%d] diverged across parallel workers:\nw1=%q\nw2=%q", i, sys1[i], sys2[i])
				}
			}

			flat1 := strings.Join(sys1, "\n\n")
			flat2 := strings.Join(sys2, "\n\n")
			if flat1 != flat2 {
				t.Fatalf("parallel workers' SystemPrompt diverged:\nw1=%q\nw2=%q", flat1, flat2)
			}
			sharedPrefix := flat1

			// All task-shared blocks must sit inside the shared prefix, strictly BEFORE per-intent runDir/intent.
			for _, mustShare := range []string{
				"STATIC_WORKER_BODY_",
				"附件与图片",
				constraints,
				def.FindingGuidance,
				"<available-deferred-tools>",
				"mcp__docs__search",
			} {
				if !strings.Contains(sharedPrefix, mustShare) {
					t.Errorf("shared static prefix missing %q", mustShare)
				}
			}
			for _, perIntent := range []string{"/data/tasks/7/i101", "/data/tasks/7/i102", "analyze module A", "analyze module B"} {
				if strings.Contains(sharedPrefix, perIntent) {
					t.Errorf("per-intent literal %q leaked into shared static prefix", perIntent)
				}
			}

			// Verify concrete runDir and intent mandate are preserved in buildWorkerIntentMandate.
			if !strings.Contains(m1, "/data/tasks/7/i101") || !strings.Contains(m1, "analyze module A") {
				t.Errorf("worker 1 mandate missing runDir or intent: %q", m1)
			}
			if !strings.Contains(m2, "/data/tasks/7/i102") || !strings.Contains(m2, "analyze module B") {
				t.Errorf("worker 2 mandate missing runDir or intent: %q", m2)
			}
		})
	}
}

func TestF405WorkerResumeAssetsImmutability(t *testing.T) {
	prev := PromptOverride
	t.Cleanup(func() { PromptOverride = prev })
	PromptOverride = func(string) (string, bool) { return "STATIC_BODY", true }

	intent := &db.Node{ID: 42, Payload: json.RawMessage(`{"summary":"verify service","asset_ids":[10,20]}`)}
	def := DeferredInfo{GlobalNames: []string{"mcp__tool__a"}}

	status200 := 200
	a10Run1 := &db.Asset{
		ID:           10,
		Type:         "service",
		URL:          "https://api.example.test",
		StatusCode:   &status200,
		TaskIDs:      []int64{9, 3},
		Technologies: []string{"nginx", "go"},
		OpenPorts:    []map[string]any{{"port": 443, "service": "https", "updated_at": "2026-12-14T10:00:00Z"}},
		Extra: map[string]any{
			"banner":     "nginx/1.25",
			"last_seen":  "2026-12-14T10:00:00Z",
			"updated_at": "2026-12-14T10:00:01Z",
			"nested":     map[string]any{"keep": "ok", "updated_at": "2026-12-14T10:00:02Z"},
		},
		LastSeen: "2026-12-14T10:00:00Z",
	}
	a20Run1 := &db.Asset{
		ID:           20,
		Type:         "endpoint",
		URL:          "https://api.example.test/v1/health",
		TaskIDs:      []int64{3},
		Technologies: []string{"json"},
		LastSeen:     "2026-12-14T10:00:05Z",
	}

	// Simulate concurrent insert_assets / enricher updates before Resume:
	// different LastSeen, different updated_at, reversed slice order (ORDER BY last_seen DESC),
	// and reordered TaskIDs / Technologies.
	a10Resume := &db.Asset{
		ID:           10,
		Type:         "service",
		URL:          "https://api.example.test",
		StatusCode:   &status200,
		TaskIDs:      []int64{3, 9},
		Technologies: []string{"go", "nginx"},
		OpenPorts:    []map[string]any{{"port": 443, "service": "https", "updated_at": "2026-12-14T12:34:56Z"}},
		Extra: map[string]any{
			"banner":     "nginx/1.25",
			"last_seen":  "2026-12-14T12:34:56Z",
			"updated_at": "2026-12-14T12:34:57Z",
			"nested":     map[string]any{"keep": "ok", "updated_at": "2026-12-14T12:34:58Z"},
		},
		LastSeen: "2026-12-14T12:34:56Z",
	}
	a20Resume := &db.Asset{
		ID:           20,
		Type:         "endpoint",
		URL:          "https://api.example.test/v1/health",
		TaskIDs:      []int64{3},
		Technologies: []string{"json"},
		LastSeen:     "2026-12-14T12:00:00Z",
	}

	sysRun1, b1 := buildWorkerSystem(false, "", "", "/data", "", def)
	sysResume, b2 := buildWorkerSystem(false, "", "", "/data", "", def)
	mRun1 := buildWorkerIntentMandate(false, "/data/tasks/1/i42", intent, []*db.Asset{a20Run1, a10Run1})
	mResume := buildWorkerIntentMandate(false, "/data/tasks/1/i42", intent, []*db.Asset{a10Resume, a20Resume})

	if b1 != b2 || len(sysRun1) != len(sysResume) {
		t.Fatalf("Resume changed system structure: (%d,%d) vs (%d,%d)", len(sysRun1), b1, len(sysResume), b2)
	}
	for i := range sysRun1 {
		if sysRun1[i] != sysResume[i] {
			t.Fatalf("Worker Resume SystemPrompt[%d] mutated:\nrun1:   %s\nresume: %s", i, sysRun1[i], sysResume[i])
		}
	}
	if mRun1 != mResume {
		t.Fatalf("Worker Resume mandate mutated after last_seen/updated_at/order changes:\nrun1:   %s\nresume: %s", mRun1, mResume)
	}

	tail := mRun1
	if strings.Contains(tail, "last_seen") || strings.Contains(tail, "updated_at") {
		t.Fatalf("volatile timestamp fields leaked into worker system prompt: %s", tail)
	}
	idx10 := strings.Index(tail, `"id":10`)
	idx20 := strings.Index(tail, `"id":20`)
	if idx10 < 0 || idx20 < 0 || idx10 >= idx20 {
		t.Fatalf("assets were not sorted deterministically by ID ascending: idx10=%d idx20=%d", idx10, idx20)
	}
	if !strings.Contains(tail, `"banner":"nginx/1.25"`) || !strings.Contains(tail, `"keep":"ok"`) {
		t.Fatalf("non-volatile extra metadata was unexpectedly stripped: %s", tail)
	}
	// Caller's Asset structs must not be mutated.
	if a10Run1.LastSeen != "2026-12-14T10:00:00Z" || a10Run1.Extra["updated_at"] != "2026-12-14T10:00:01Z" {
		t.Fatal("marshalStableWorkerAssets mutated caller Asset in place")
	}
}

func TestF405GraphOverviewOrderedJSONStability(t *testing.T) {
	t.Run("security_order_and_prefix_invariance", func(t *testing.T) {
		makePayload := func(frontierOpen, doneTotal, tested int) graphOverviewPayload {
			return graphOverviewPayload{
				"coverage":            map[string]any{"denominator": 10, "tested": tested, "host_count": 3},
				"running_intents":     []map[string]any{{"id": 9, "summary": "running work"}},
				"open_intents":        []map[string]any{{"id": 10, "summary": "queued work"}},
				"frontier_open":       frontierOpen,
				"recent_done_intents": []map[string]any{{"id": 8, "summary": "done work"}},
				"done_intents_total":  doneTotal,
				"finding_list":        []map[string]any{{"id": 7, "summary": "finding 1"}},
				"findings_total":      1,
				"recent_facts":        []map[string]any{{"id": 6, "summary": "fact 1"}},
				"facts":               1,
				"cold_digests_more":   []int64{4},
				"cold_digests":        []map[string]any{{"id": 5, "body": "digest body", "member_count": 3}},
				"hints":               []map[string]any{{"id": 3, "text": "hint 1"}},
				"goals":               []map[string]any{{"id": 2, "state": "open", "text": "goal 1"}},
				"related_tasks":       []map[string]any{{"source_task_id": 1, "inherited": true}},
				"task":                map[string]any{"description": "task desc", "goal": "task goal"},
			}
		}

		b1, err := json.Marshal(makePayload(3, 5, 2))
		if err != nil {
			t.Fatalf("marshal overview 1: %v", err)
		}
		b2, err := json.Marshal(makePayload(1, 9, 7))
		if err != nil {
			t.Fatalf("marshal overview 2: %v", err)
		}
		s1, s2 := string(b1), string(b2)

		wantOrder := []string{
			`"task":`,
			`"related_tasks":`,
			`"goals":`,
			`"hints":`,
			`"cold_digests":`,
			`"cold_digests_more":`,
			`"findings_total":`,
			`"finding_list":`,
			`"facts":`,
			`"recent_facts":`,
			`"done_intents_total":`,
			`"recent_done_intents":`,
			`"frontier_open":`,
			`"open_intents":`,
			`"running_intents":`,
			`"coverage":`,
		}
		prevPos := -1
		for _, key := range wantOrder {
			pos := strings.Index(s1, key)
			if pos < 0 {
				t.Fatalf("missing key %s in overview JSON: %s", key, s1)
			}
			if pos <= prevPos {
				t.Fatalf("key %s appeared at %d <= previous %d in %s", key, pos, prevPos, s1)
			}
			prevPos = pos
		}

		// Mutating volatile frontier/counters must keep the entire static+knowledge prefix byte-identical.
		cut := strings.Index(s1, `"done_intents_total":`)
		if cut <= 0 {
			t.Fatalf("done_intents_total not found in %s", s1)
		}
		if s1[:cut] != s2[:cut] {
			t.Fatalf("static/knowledge prefix changed when only volatile counters changed:\ns1=%s\ns2=%s", s1[:cut], s2[:cut])
		}

		// Worker view deletes coverage without disturbing ordering of preceding fields.
		workerView := makePayload(3, 5, 2)
		workerText := renderWorkerGraphOverview(workerView)
		if strings.Contains(workerText, `"coverage":`) {
			t.Fatalf("worker overview must omit coverage: %s", workerText)
		}
		if strings.Index(workerText, `"task":`) > strings.Index(workerText, `"frontier_open":`) {
			t.Fatalf("worker overview lost static-first key ordering: %s", workerText)
		}
	})

	t.Run("general_mode_and_zero_values", func(t *testing.T) {
		p := graphOverviewPayload{
			"mode":               db.TaskModeGeneral,
			"task":               map[string]any{"description": "d", "goal": "g"},
			"related_tasks":      []map[string]any{},
			"goals":              []map[string]any{},
			"facts":              0,
			"deliverables_total": 0,
			"deliverable_list":   []map[string]any{},
			"frontier_open":      0,
		}
		b, err := json.Marshal(p)
		if err != nil {
			t.Fatalf("marshal general overview: %v", err)
		}
		s := string(b)
		for _, want := range []string{`"mode":"general"`, `"goals":[]`, `"facts":0`, `"deliverables_total":0`, `"frontier_open":0`} {
			if !strings.Contains(s, want) {
				t.Fatalf("zero/empty present field %s dropped from overview JSON: %s", want, s)
			}
		}
		wantOrder := []string{`"mode":`, `"task":`, `"related_tasks":`, `"goals":`, `"deliverables_total":`, `"deliverable_list":`, `"facts":`, `"frontier_open":`}
		prev := -1
		for _, k := range wantOrder {
			pos := strings.Index(s, k)
			if pos <= prev {
				t.Fatalf("general overview key %s out of order (pos=%d prev=%d): %s", k, pos, prev, s)
			}
			prev = pos
		}
	})
}

func TestF405PlannerInputStaticOverviewBeforeVolatileTriggers(t *testing.T) {
	overview := renderGraphOverview(graphOverviewPayload{
		"task":          map[string]any{"description": "project spec", "goal": "ship v1"},
		"related_tasks": []map[string]any{{"source_task_id": 1, "inherited": true}},
		"goals":         []map[string]any{{"id": 1, "state": "open", "text": "deliver report"}},
		"frontier_open": 1,
	})
	leadEdge := "刚有具体变动（见下面的【本次触发本轮的实际变动】），结合上面的态势规划下一步："
	leadHeartbeat := "本轮是**定时巡检（心跳到点）/无具体变动信号**的唤醒——图不一定有新变动。"
	triggers1 := "\n\n【本次触发本轮的实际变动】：\n- 意图 #11 结束，输出结论：done-11"
	triggers2 := "\n\n【本次触发本轮的实际变动】：\n- 意图 #12 结束，输出结论：done-12"
	todos := []actool.Todo{{Content: "step 2", Status: actool.TodoPending}}

	in1 := buildPlannerInput(overview, leadEdge, triggers1, "", false, false, todos)
	in2 := buildPlannerInput(overview, leadHeartbeat, triggers2, "", false, false, todos)

	idxOv := strings.Index(in1, "【本轮态势")
	idxLead := strings.Index(in1, leadEdge)
	idxTrig := strings.Index(in1, "【本次触发本轮的实际变动】")
	idxTodo := strings.Index(in1, "【你的规划待办")
	if idxOv != 0 {
		t.Fatalf("overview should start at byte 0 of planner input, got idx=%d", idxOv)
	}
	if !(idxOv < idxLead && idxLead < idxTrig && idxTrig < idxTodo) {
		t.Fatalf("planner input ordering violated: overview=%d lead=%d triggers=%d todos=%d", idxOv, idxLead, idxTrig, idxTodo)
	}

	trimmedOverview := strings.TrimLeft(overview, "\n")
	if !strings.HasPrefix(in1, trimmedOverview) || !strings.HasPrefix(in2, trimmedOverview) {
		t.Fatal("consecutive planner wakes did not share the overview prefix")
	}

	// Verify general mode final-round override still places final wrapup and override after triggers.
	inFinal := buildPlannerInput(overview, leadEdge, triggers1, "FINAL_WRAPUP", true, true, nil)
	if strings.Index(inFinal, "【本轮态势") >= strings.Index(inFinal, "FINAL_WRAPUP") {
		t.Fatal("final wrapup must come after overview")
	}
	if !strings.Contains(inFinal, finalRoundOverrideText) {
		t.Fatal("final round input missing finalRoundOverrideText")
	}
}

func TestF405ChatStaticPrefixSharedAcrossSessions(t *testing.T) {
	prev := PromptOverride
	t.Cleanup(func() { PromptOverride = prev })
	PromptOverride = func(string) (string, bool) { return "STATIC_ASSISTANT_INSTRUCTIONS", true }

	def := DeferredInfo{
		FindingGuidance: "\n\nSTATIC_REPORTER_GUIDANCE",
		GlobalNames:     []string{"mcp__kb__query"},
	}

	static1, info1 := chatStaticSystemReport("general_assistant", "/data")
	static2, info2 := chatStaticSystemReport("general_assistant", "/data")
	if info1.Degraded() || info2.Degraded() {
		t.Fatalf("unexpected prompt degradation: %+v / %+v", info1, info2)
	}
	sys1, b1 := deferredSystemWithSuffix(static1, chatSessionWorkDirLine("/data/sessions/conv-101"), def)
	sys2, b2 := deferredSystemWithSuffix(static2, chatSessionWorkDirLine("/data/sessions/conv-102"), def)

	if b1 != 2 || b2 != 2 || len(sys1) != 3 || len(sys2) != 3 {
		t.Fatalf("unexpected chat system layout: len=(%d,%d) boundary=(%d,%d)", len(sys1), len(sys2), b1, b2)
	}
	for i := 0; i < b1; i++ {
		if sys1[i] != sys2[i] {
			t.Fatalf("chat shared prefix segment[%d] diverged between conv-101 and conv-102", i)
		}
	}
	shared := strings.Join(sys1[:b1], "\n\n")
	if strings.Contains(shared, "conv-101") || strings.Contains(shared, "conv-102") {
		t.Fatalf("per-session directory leaked into shared chat prefix: %s", shared)
	}
	if !strings.Contains(sys1[2], "conv-101") || !strings.Contains(sys2[2], "conv-102") {
		t.Fatalf("per-session directory missing from trailing segment: %q / %q", sys1[2], sys2[2])
	}
}

func TestF405DeferredSystemWithSuffixBoundaries(t *testing.T) {
	sys, b := deferredSystemWithSuffix("STATIC", "\n\nDYNAMIC_TAIL", DeferredInfo{FindingGuidance: "\nGUIDANCE"})
	if b != 1 || len(sys) != 2 || sys[0] != "STATIC\nGUIDANCE" || sys[1] != "DYNAMIC_TAIL" {
		t.Fatalf("no-global suffix layout = (%v, %d), want ([STATIC\\nGUIDANCE, DYNAMIC_TAIL], 1)", sys, b)
	}

	sys2, b2 := deferredSystemWithSuffix("STATIC", "\n\nDYNAMIC_TAIL", DeferredInfo{
		FindingGuidance: "\nGUIDANCE",
		GlobalNames:     []string{"mcp__srv__op"},
	})
	if b2 != 2 || len(sys2) != 3 || sys2[0] != "STATIC\nGUIDANCE" || !strings.Contains(sys2[1], "<available-deferred-tools>") || sys2[2] != "DYNAMIC_TAIL" {
		t.Fatalf("with-global suffix layout = (%v, %d)", sys2, b2)
	}
}
