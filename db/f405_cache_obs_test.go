package db

import (
	"context"
	"fmt"
	"math"
	"testing"
	"time"
)

func TestF405CacheHitRatePct(t *testing.T) {
	cases := []struct {
		name      string
		cacheRead int
		input     int
		want      float64
	}{
		{"zero input", 0, 0, 0},
		{"zero input non-zero cache", 100, 0, 0},
		{"negative cache", -10, 1000, 0},
		{"zero hit", 0, 5000, 0},
		{"98.6 exact", 986, 1000, 98.6},
		{"round down", 9864, 10000, 98.6},
		{"round up", 9865, 10000, 98.7},
		{"full hit", 1000, 1000, 100},
		{"clamped above 100", 1200, 1000, 100},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := CacheHitRatePct(tc.cacheRead, tc.input)
			if math.Abs(got-tc.want) > 1e-9 {
				t.Fatalf("CacheHitRatePct(%d, %d) = %.4f, want %.4f", tc.cacheRead, tc.input, got, tc.want)
			}
		})
	}
}

func TestF405GetByIDsDeterministicOrderUnderLastSeenMutation(t *testing.T) {
	d, av2, _ := testSetup(t)
	t.Cleanup(func() { d.Close() })

	suffix := fmt.Sprintf("f405-%d.test", time.Now().UnixNano())
	id1, err := av2.UpsertRootDomain(UpsertRootDomainReq{Domain: "a-" + suffix, TaskID: 99405})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { deleteAsset(d, id1) })

	id2, err := av2.UpsertRootDomain(UpsertRootDomainReq{Domain: "b-" + suffix, TaskID: 99405})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { deleteAsset(d, id2) })

	id3, err := av2.UpsertRootDomain(UpsertRootDomainReq{Domain: "c-" + suffix, TaskID: 99405})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { deleteAsset(d, id3) })

	if !(id1 < id2 && id2 < id3) {
		t.Fatalf("expected ascending ids, got %d, %d, %d", id1, id2, id3)
	}

	assertAsc := func(label string, list []*Asset) {
		t.Helper()
		if len(list) != 3 {
			t.Fatalf("%s: len=%d, want 3", label, len(list))
		}
		if list[0].ID != id1 || list[1].ID != id2 || list[2].ID != id3 {
			t.Fatalf("%s: got ids [%d, %d, %d], want [%d, %d, %d]",
				label, list[0].ID, list[1].ID, list[2].ID, id1, id2, id3)
		}
	}

	// Make last_seen order opposite of id order: id3 oldest, id1 newest.
	if _, err := d.Exec(`UPDATE assets SET last_seen = now() - interval '10 minutes' WHERE id = $1`, id3); err != nil {
		t.Fatal(err)
	}
	if _, err := d.Exec(`UPDATE assets SET last_seen = now() - interval '5 minutes' WHERE id = $1`, id2); err != nil {
		t.Fatal(err)
	}
	if _, err := d.Exec(`UPDATE assets SET last_seen = now() WHERE id = $1`, id1); err != nil {
		t.Fatal(err)
	}

	got, err := av2.GetByIDs([]int64{id3, id1, id2})
	if err != nil {
		t.Fatal(err)
	}
	assertAsc("GetByIDs before mutation", got)

	gotCtx, err := av2.GetByIDsContext(context.Background(), []int64{id2, id3, id1})
	if err != nil {
		t.Fatal(err)
	}
	assertAsc("GetByIDsContext before mutation", gotCtx)

	// Simulate concurrent enrich/insert_assets bumping id2's last_seen to be newest.
	if _, err := d.Exec(`UPDATE assets SET last_seen = now() + interval '5 minutes' WHERE id = $1`, id2); err != nil {
		t.Fatal(err)
	}

	gotAfter, err := av2.GetByIDs([]int64{id3, id1, id2})
	if err != nil {
		t.Fatal(err)
	}
	assertAsc("GetByIDs after last_seen mutation", gotAfter)

	gotCtxAfter, err := av2.GetByIDsContext(context.Background(), []int64{id3, id2, id1})
	if err != nil {
		t.Fatal(err)
	}
	assertAsc("GetByIDsContext after last_seen mutation", gotCtxAfter)
}

func TestF405TokenByWorkerAndUsageByWorker(t *testing.T) {
	d, err := Open(testDSN(t))
	if err != nil {
		f178DBUnavailable(t, err)
	}
	t.Cleanup(func() { d.Close() })

	if err := d.EnsureLLMUsageTable(); err != nil {
		t.Fatalf("EnsureLLMUsageTable: %v", err)
	}

	taskID := fmt.Sprintf("f405-lane-%d", time.Now().UnixNano())
	t.Cleanup(func() {
		_, _ = d.Exec(`DELETE FROM llm_usage WHERE task_id = $1`, taskID)
	})

	rows := []*LLMUsage{
		{TaskID: taskID, Worker: "worker", Model: "deepseek-chat", ProfileName: "ds", InputTokens: 6000, OutputTokens: 300, CacheRead: 5916, CacheWrite: 84, Status: "ok"},
		{TaskID: taskID, Worker: "worker", Model: "deepseek-chat", ProfileName: "ds", InputTokens: 4000, OutputTokens: 200, CacheRead: 3944, CacheWrite: 56, Status: "ok"},
		{TaskID: taskID, Worker: "compactor", Model: "deepseek-chat", ProfileName: "ds", InputTokens: 2000, OutputTokens: 300, CacheRead: 240, CacheWrite: 0, Status: "ok"},
		{TaskID: taskID, Worker: "", Model: "deepseek-chat", ProfileName: "ds", InputTokens: 100, OutputTokens: 20, CacheRead: 0, CacheWrite: 0, Status: "ok"},
	}
	for _, r := range rows {
		if err := d.InsertLLMUsage(r); err != nil {
			t.Fatalf("InsertLLMUsage(%s): %v", r.Worker, err)
		}
	}

	got, err := d.TokenByWorker(taskID)
	if err != nil {
		t.Fatalf("TokenByWorker: %v", err)
	}
	if len(got) != 3 {
		t.Fatalf("TokenByWorker len = %d, want 3: %+v", len(got), got)
	}

	// Expected descending by input+output: worker (10500), compactor (2300), (unknown) (120).
	if got[0].Worker != "worker" || got[0].Calls != 2 || got[0].InputTokens != 10000 ||
		got[0].OutputTokens != 500 || got[0].CacheReadTokens != 9860 || got[0].CacheWriteTokens != 140 ||
		math.Abs(got[0].CacheHitRate-98.6) > 1e-9 {
		t.Fatalf("unexpected worker row: %+v", got[0])
	}
	if got[1].Worker != "compactor" || got[1].Calls != 1 || got[1].InputTokens != 2000 ||
		got[1].OutputTokens != 300 || got[1].CacheReadTokens != 240 ||
		math.Abs(got[1].CacheHitRate-12.0) > 1e-9 {
		t.Fatalf("unexpected compactor row: %+v", got[1])
	}
	if got[2].Worker != "(unknown)" || got[2].Calls != 1 || got[2].InputTokens != 100 ||
		got[2].OutputTokens != 20 || got[2].CacheReadTokens != 0 || got[2].CacheHitRate != 0 {
		t.Fatalf("unexpected unknown row: %+v", got[2])
	}

	global, err := d.UsageByWorker()
	if err != nil {
		t.Fatalf("UsageByWorker: %v", err)
	}
	seen := map[string]bool{}
	for _, w := range global {
		seen[w.Worker] = true
		if w.CacheHitRate < 0 || w.CacheHitRate > 100 {
			t.Fatalf("out-of-range global cache_hit_rate for %s: %v", w.Worker, w.CacheHitRate)
		}
	}
	if !seen["worker"] || !seen["compactor"] {
		t.Fatalf("UsageByWorker missing expected lanes: %+v", global)
	}
}
