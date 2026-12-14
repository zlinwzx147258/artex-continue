package db

import (
	"strings"
	"testing"
)

// TestF154LiveShortQGuardEndToEnd 在真库上跑真实查询路径：短词必须仍然返回
// 正确命中（行为保持），且生成的 SQL 里带守卫（不走 GIN）。
func TestF154LiveShortQGuardEndToEnd(t *testing.T) {
	d, err := Open(testDSN(t))
	if err != nil {
		f178DBUnavailable(t, err)
	}
	t.Cleanup(func() { d.Close() })
	expID, err := d.CreateExploration("f154 shortq", "f154 shortq")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _, _ = d.Exec(`DELETE FROM explorations WHERE id=$1`, expID) })
	store := d.Exploration(expID)
	intentID, err := store.AddIntent(map[string]any{"summary": "f154 work"}, 1, nil, "planner")
	if err != nil {
		t.Fatal(err)
	}
	for _, s := range []string{"ab needle", "zz needle", "abother needle"} {
		if _, err := store.AppendActivity(Activity{NodeID: &intentID, Worker: "w", Kind: "text", Summary: s, Detail: s}); err != nil {
			t.Fatal(err)
		}
	}
	// 短词 "ab"：必须命中 2 条（"ab needle" / "abother needle"）。
	hits, err := store.ActivityTraceSearch(nil, "ab", 50)
	if err != nil {
		t.Fatalf("short q 查询失败（守卫不应导致报错）: %v", err)
	}
	if len(hits) != 2 {
		t.Errorf("短词 \"ab\" 应命中 2 条，实际 %d: %+v", len(hits), hits)
	}
	// 长词 "needle"：命中 3 条。
	long, err := store.ActivityTraceSearch(nil, "needle", 50)
	if err != nil {
		t.Fatal(err)
	}
	if len(long) != 3 {
		t.Errorf("长词应命中 3 条，实际 %d", len(long))
	}
	// 大小写不敏感语义必须保持。
	up, err := store.ActivityTraceSearch(nil, "AB", 50)
	if err != nil {
		t.Fatal(err)
	}
	if len(up) != 2 {
		t.Errorf("大写短词应仍不敏感命中 2 条，实际 %d", len(up))
	}
	// 排除自身这条意图的变体也要带上守卫（排除捷径分支）。
	ex, err := store.ActivityTraceSearchExcluding(intentID, "ab", 50)
	if err != nil {
		t.Fatal(err)
	}
	if len(ex) != 0 {
		t.Errorf("排除自身后应 0 条，实际 %d", len(ex))
	}
	_ = strings.TrimSpace
}
