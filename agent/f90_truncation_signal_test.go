package agent

import (
	"encoding/json"
	"fmt"
	"testing"

	"github.com/Autumn-27/artex/db"
)

// =====================================================================
// F90 · 「先裁剪、后交给不感知裁剪的下游」的其余调用点
//
// F84 修的是 agent/capture.go 的 approvalHistory：裁剪发生在 bounded() 之外，
// 下游 WithTrace 只在自己的窗口溢出时置 cut，于是 context_truncated 恒 false。
//
// 同一模式在工具读端还有三处：SQL 的 LIMIT 先把行裁掉，返回值里没有任何字段
// 说明「还有更早的」——模型据此把窗口当成全集。这三个测试断言「裁剪必须可见」。
// =====================================================================

// TestF90GetWorkerTraceSummaryWindowIsVisible pins the ①/② branch of
// get_worker_trace. The ③ branch (step_ids) already reports omitted_step_ids +
// notice when it defers ids; ①/② silently returned `limit` rows and dropped the
// rest, so the model read a truncated process as the whole process.
func TestF90GetWorkerTraceSummaryWindowIsVisible(t *testing.T) {
	d := testDB(t)
	t.Cleanup(func() { d.Close() })

	task, err := d.CreateTask("f90-trace-window", "goal", nil, 0, 0)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = d.DeleteTask(task.ID) })
	store := d.Exploration(task.ExplorationID)
	intent, err := store.AddIntent(map[string]any{"summary": "window work"}, 1, nil, "planner")
	if err != nil {
		t.Fatal(err)
	}
	for i := range 6 {
		if _, err := store.AppendActivity(db.Activity{
			NodeID: &intent, Worker: "w", Kind: "result", Tool: "HTTP",
			Summary: fmt.Sprintf("step %d", i), Detail: fmt.Sprintf("detail %d", i),
		}); err != nil {
			t.Fatal(err)
		}
	}

	tools := NewToolSet(store, "worker")
	tools.SetAssetStore(d.Assets(), d.Companies())

	// Capped at 3 of 6 steps → the drop must be visible.
	cappedInput, _ := json.Marshal(map[string]any{"intent_id": intent, "limit": 3})
	capped := callReadJSON(t, tools.getWorkerTrace(), string(cappedInput)).(map[string]any)
	if steps := capped["steps"].([]any); len(steps) != 3 {
		t.Fatalf("steps=%d, want 3 (the cap itself must not change)", len(steps))
	}
	if capped["possibly_truncated"] != true {
		t.Fatalf("裁剪不可见：6 步只返回 3 步，返回值没有任何字段说明还有更早的步骤 —— %#v", capped)
	}
	if notice, _ := capped["notice"].(string); notice == "" {
		t.Fatalf("possibly_truncated 置位却没有 notice，模型不知道该怎么取回剩余步骤: %#v", capped)
	}

	// Under the cap → no false positive.
	fullInput, _ := json.Marshal(map[string]any{"intent_id": intent, "limit": 50})
	full := callReadJSON(t, tools.getWorkerTrace(), string(fullInput)).(map[string]any)
	if len(full["steps"].([]any)) != 6 {
		t.Fatalf("steps=%d, want all 6", len(full["steps"].([]any)))
	}
	if _, flagged := full["possibly_truncated"]; flagged {
		t.Fatalf("未命中上限却被标记为截断（误报）: %#v", full)
	}

	// Keyword search (②) has its own default window (100); a capped search must
	// report the drop too.
	searchInput, _ := json.Marshal(map[string]any{"intent_id": intent, "q": "step", "limit": 2})
	searched := callReadJSON(t, tools.getWorkerTrace(), string(searchInput)).(map[string]any)
	if searched["possibly_truncated"] != true {
		t.Fatalf("关键字检索被裁剪却不可见: %#v", searched)
	}
}

// TestF90SearchAllWorkerTracesReportsCappedHits pins search_all_worker_traces:
// hits are cut to limit inside SQL, and the old response was a bare {query,hits}
// — indistinguishable from a complete result set.
func TestF90SearchAllWorkerTracesReportsCappedHits(t *testing.T) {
	d := testDB(t)
	t.Cleanup(func() { d.Close() })

	task, err := d.CreateTask("f90-search-cap", "goal", nil, 0, 0)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = d.DeleteTask(task.ID) })
	store := d.Exploration(task.ExplorationID)

	mkIntent := func(summary string) int64 {
		id, addErr := store.AddIntent(map[string]any{"summary": summary}, 1, nil, "planner")
		if addErr != nil {
			t.Fatal(addErr)
		}
		if _, setErr := store.AppendActivity(db.Activity{
			NodeID: &id, Worker: "w", Kind: "result", Summary: "needle " + summary, Detail: "needle body",
		}); setErr != nil {
			t.Fatal(setErr)
		}
		return id
	}
	for i := range 5 {
		mkIntent(fmt.Sprintf("work-%d", i))
	}

	tools := NewToolSet(store, "worker")
	tools.SetAssetStore(d.Assets(), d.Companies())

	// ownerNode 0 = exclude nothing, so all 5 hits are candidates.
	cappedInput, _ := json.Marshal(map[string]any{"q": "needle", "limit": 2})
	capped := callReadJSON(t, tools.searchAllWorkerTraces(), string(cappedInput)).(map[string]any)
	if hits := capped["hits"].([]any); len(hits) != 2 {
		t.Fatalf("hits=%d, want 2 (the cap itself must not change)", len(hits))
	}
	if capped["possibly_truncated"] != true {
		t.Fatalf("命中被 limit 截断却不可见：模型会把前 2 条当成全部命中 —— %#v", capped)
	}

	// Generous limit → complete, no flag.
	fullInput, _ := json.Marshal(map[string]any{"q": "needle", "limit": 100})
	full := callReadJSON(t, tools.searchAllWorkerTraces(), string(fullInput)).(map[string]any)
	if len(full["hits"].([]any)) != 5 {
		t.Fatalf("hits=%d, want 5", len(full["hits"].([]any)))
	}
	if _, flagged := full["possibly_truncated"]; flagged {
		t.Fatalf("未命中上限却被标记为截断（误报）: %#v", full)
	}
}

// TestF90ListWorkerTracesReportsCappedPool pins list_worker_traces, which has
// TWO independent silent caps: the candidate pool read per store (500) and the
// caller's limit (default 50). Neither used to be reported, so a worker believed
// the returned index was every work that had ever run.
func TestF90ListWorkerTracesReportsCappedPool(t *testing.T) {
	d := testDB(t)
	t.Cleanup(func() { d.Close() })

	task, err := d.CreateTask("f90-works-cap", "goal", nil, 0, 0)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = d.DeleteTask(task.ID) })
	store := d.Exploration(task.ExplorationID)

	for i := range 4 {
		id, addErr := store.AddIntent(map[string]any{"summary": fmt.Sprintf("done work %d", i)}, 1, nil, "planner")
		if addErr != nil {
			t.Fatal(addErr)
		}
		if setErr := store.SetIntentState(id, "done"); setErr != nil {
			t.Fatal(setErr)
		}
	}

	tools := NewToolSet(store, "worker")
	tools.SetAssetStore(d.Assets(), d.Companies())

	// limit below the number of executed works → the output cap is hit.
	cappedInput, _ := json.Marshal(map[string]any{"limit": 2})
	capped := callReadJSON(t, tools.listWorkerTraces(), string(cappedInput)).(map[string]any)
	if works := capped["works"].([]any); len(works) != 2 {
		t.Fatalf("works=%d, want 2 (the cap itself must not change)", len(works))
	}
	if capped["possibly_truncated"] != true {
		t.Fatalf("work 索引被 limit 截断却不可见：worker 会以为这就是全部 work —— %#v", capped)
	}

	// Generous limit → complete, no flag.
	fullInput, _ := json.Marshal(map[string]any{"limit": 100})
	full := callReadJSON(t, tools.listWorkerTraces(), string(fullInput)).(map[string]any)
	if len(full["works"].([]any)) != 4 {
		t.Fatalf("works=%d, want 4", len(full["works"].([]any)))
	}
	if _, flagged := full["possibly_truncated"]; flagged {
		t.Fatalf("未命中上限却被标记为截断（误报）: %#v", full)
	}
}