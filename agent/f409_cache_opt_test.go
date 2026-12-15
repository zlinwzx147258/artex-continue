package agent

import (
	"encoding/json"
	"net/http"
	"strings"
	"testing"

	"github.com/Autumn-27/artex/db"
	"github.com/Autumn-27/norma/llm"
)

func TestF409QuotaAwareHTTPClientScalesIdlePool(t *testing.T) {
	cl, err := quotaAwareHTTPClientWithNoProxy("", "", "")
	if err != nil {
		t.Fatalf("quotaAwareHTTPClientWithNoProxy: %v", err)
	}
	qt, ok := cl.Transport.(quotaAwareTransport)
	if !ok {
		t.Fatalf("Transport = %T, want quotaAwareTransport", cl.Transport)
	}
	tr, ok := qt.base.(*http.Transport)
	if !ok {
		t.Fatalf("base transport = %T, want *http.Transport", qt.base)
	}
	if tr.MaxIdleConnsPerHost < 64 {
		t.Fatalf("MaxIdleConnsPerHost = %d, want >= 64 (Go default 2 breaks high-concurrency keep-alive affinity)", tr.MaxIdleConnsPerHost)
	}
	if tr.MaxIdleConns < tr.MaxIdleConnsPerHost {
		t.Fatalf("MaxIdleConns = %d < MaxIdleConnsPerHost = %d", tr.MaxIdleConns, tr.MaxIdleConnsPerHost)
	}
}

func TestF409WorkerSystemStaticBoundaryWithoutDeferredTools(t *testing.T) {
	prev := PromptOverride
	t.Cleanup(func() { PromptOverride = prev })
	PromptOverride = func(string) (string, bool) { return "STATIC_BODY", true }

	sys, b := buildWorkerSystem(false, "127.0.0.1:8788", "/ca.pem", "/data", "", DeferredInfo{})
	if len(sys) != 1 || b != 1 {
		t.Fatalf("buildWorkerSystem without deferred tools = (len=%d, boundary=%d), want (1, 1)", len(sys), b)
	}
}

func TestF409HasWorkerIntentInHistoryDetectsLegacyAndModernTranscripts(t *testing.T) {
	intent := &db.Node{ID: 77, Payload: json.RawMessage(`{"summary":"probe /admin"}`)}
	mandateSec := buildWorkerIntentMandate(false, "/data/tasks/19/i77", intent, nil)
	mandateGen := buildWorkerIntentMandate(true, "/data/tasks/19/i77", intent, nil)

	if !hasWorkerIntentInHistory([]llm.Message{llm.UserText("overview\n\n" + mandateSec)}, 77) {
		t.Fatal("expected security mandate to be detected in history")
	}
	if !hasWorkerIntentInHistory([]llm.Message{llm.UserText("overview\n\n" + mandateGen)}, 77) {
		t.Fatal("expected general mandate to be detected in history")
	}
	// Pre-F409 transcript only had graph_overview in input[0] (intent lived in system prompt).
	if hasWorkerIntentInHistory([]llm.Message{llm.UserText("【全局探索态势】：{\"facts\":5}")}, 77) {
		t.Fatal("legacy transcript without mandate in messages should return false")
	}
	// Post-compaction boundary: mandate must be checked in MessagesForAPI(msgs), not behind boundary.
	behindBoundary := []llm.Message{
		llm.UserText(mandateSec),
		llm.BoundaryMessage(llm.BoundaryMeta{Trigger: "auto"}),
		llm.UserText("Summary without mandate"),
	}
	if hasWorkerIntentInHistory(behindBoundary, 77) {
		t.Fatal("mandate hidden behind compaction boundary must not count as active")
	}
}

func TestF409SelectColdDigestsAppendsNewDigestsAtTail(t *testing.T) {
	base := []digestItem{
		{id: 10, entry: map[string]any{"id": int64(10), "body": "d10", "member_count": 3}, freshness: 100},
		{id: 20, entry: map[string]any{"id": int64(20), "body": "d20", "member_count": 4}, freshness: 200},
	}
	withNew := append(append([]digestItem(nil), base...), digestItem{
		id: 30, entry: map[string]any{"id": int64(30), "body": "d30", "member_count": 5}, freshness: 300,
	})

	shown1, more1 := selectColdDigests(base, 15)
	shown2, more2 := selectColdDigests(withNew, 15)
	if len(more1) != 0 || len(more2) != 0 {
		t.Fatalf("unexpected overflow: more1=%v more2=%v", more1, more2)
	}
	if len(shown1) != 2 || len(shown2) != 3 {
		t.Fatalf("unexpected lengths: %d, %d", len(shown1), len(shown2))
	}
	if shown2[0]["id"] != int64(10) || shown2[1]["id"] != int64(20) || shown2[2]["id"] != int64(30) {
		t.Fatalf("cold_digests did not keep ascending append-only order: %+v", shown2)
	}
	b1, _ := json.Marshal(shown1)
	b2, _ := json.Marshal(shown2)
	// Everything before the closing ']' of shown1 must be an exact prefix of shown2.
	prefix := strings.TrimSuffix(string(b1), "]")
	if !strings.HasPrefix(string(b2), prefix+",") {
		t.Fatalf("adding digest #30 busted prior prefix:\nb1=%s\nb2=%s", b1, b2)
	}
}

func TestF409GraphOverviewFindingsStayFrozenWhenFactsGrow(t *testing.T) {
	p1 := graphOverviewPayload{
		"task":           map[string]any{"description": "target", "goal": "audit"},
		"goals":          []map[string]any{{"id": 1, "state": "open", "text": "g1"}},
		"cold_digests":   []map[string]any{{"id": 5, "body": "digest", "member_count": 4}},
		"findings_total": 1,
		"finding_list":   []map[string]any{{"id": 9, "summary": "vuln 1"}},
		"facts":          10,
		"recent_facts":   []map[string]any{{"id": 100, "summary": "fact 100"}},
	}
	p2 := graphOverviewPayload{
		"task":           map[string]any{"description": "target", "goal": "audit"},
		"goals":          []map[string]any{{"id": 1, "state": "open", "text": "g1"}},
		"cold_digests":   []map[string]any{{"id": 5, "body": "digest", "member_count": 4}},
		"findings_total": 1,
		"finding_list":   []map[string]any{{"id": 9, "summary": "vuln 1"}},
		"facts":          11,
		"recent_facts":   []map[string]any{{"id": 100, "summary": "fact 100"}, {"id": 101, "summary": "fact 101"}},
	}
	b1, err := json.Marshal(p1)
	if err != nil {
		t.Fatal(err)
	}
	b2, err := json.Marshal(p2)
	if err != nil {
		t.Fatal(err)
	}
	s1, s2 := string(b1), string(b2)
	cut := strings.Index(s1, `"facts":`)
	if cut <= 0 {
		t.Fatalf("missing facts key in %s", s1)
	}
	if !strings.Contains(s1[:cut], `"finding_list":`) {
		t.Fatalf("finding_list must precede facts in serialized JSON: %s", s1)
	}
	if s1[:cut] != s2[:cut] {
		t.Fatalf("findings prefix mutated when only facts grew:\ns1=%s\ns2=%s", s1[:cut], s2[:cut])
	}
}
