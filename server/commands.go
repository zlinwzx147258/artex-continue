package server

import (
	"net/http"
	"net/url"
	"strconv"
	"strings"

	"github.com/Autumn-27/artex/db"
)

// Pagination bounds for the record list endpoints. db.ListCommands/db.ListLLMRecords
// only floor size (<=0 → 50) and floor page (<0 → 0); they take neither an upper
// bound nor an overflow check, so an unbounded ?size= made one request load and
// serialize an unbounded number of records, and a huge ?page= wrapped page*size
// into a negative OFFSET. Both lists are read 25–100 rows at a time by the UI.
const (
	listDefaultPageSize = 50
	listMaxPageSize     = 1000
	listMaxPage         = 1000000 // keeps page*size well below the int32 OFFSET limit
	maxUsageDays        = 3650    // 10y; the UI only ever asks for 7/30/365
	// R34 §6.2/§6.3: the cost of these list endpoints is driven by OFFSET, not by
	// page — db.ListCommands/ListLLMRecords pass offset = page*size straight into
	// SQL, and ListCommands' LATERAL result lookup then re-probes its index once per
	// emitted row, i.e. offset+limit times. listMaxPage bounded page*size only
	// against integer overflow, not against that linear cost.
	//
	// Measured (EXPLAIN ANALYZE, 800k activity rows = 266,667 tool_use, warm, WITH
	// idx_act_tooluse_global from db/schema.sql), Execution Time vs OFFSET:
	//     0 -> ~1ms | 10,000 -> 24ms | 40,000 -> 97ms | 60,000 -> 145ms
	//   200,000 -> 480ms | 266,000 -> 650ms | >=1M -> ~670ms
	// Before that index existed the same shape was an Index Scan Backward on
	// activity_pkey that discarded 533,334 rows (92ms at OFFSET 0), and the forced
	// Seq Scan path sorted offset+limit rows and spilled (external merge
	// Disk: 35,016kB, 4.2s). Both are what the offset bound below caps.
	//
	// 100,000 keeps the worst served page at ~240ms and is far beyond anything the
	// UI can reach: listPageParams only feeds pgListCommands (commands page) and
	// pgListLLMRecords (llm-records page), and both are prev/next-only with no
	// jump-to-page input and no page round-trip into the URL. (The shared
	// TablePagination component, which does expose the last page, drives other
	// endpoints — findings / task archives.) Reaching this bound needs ~2,000 clicks.
	listMaxOffset = 100000
)

// clampInt bounds v to [min,max] (defensive; inputs come straight from the query).
func clampInt(v, min, max int) int {
	if v < min {
		return min
	}
	if v > max {
		return max
	}
	return v
}

// listPageParams parses the shared ?page/?size pair of the record list endpoints.
// Out-of-range size falls back to the default (the same rule the db layer applies
// to size<=0), so only abuse — never a normal page — changes behaviour. page is
// additionally bounded so that page*size can never exceed listMaxOffset: size is
// normalised first, so the bound is exact (see listMaxOffset for the cost model).
func listPageParams(q url.Values) (page, size int) {
	size = atoiDefault(q.Get("size"), listDefaultPageSize)
	if size <= 0 || size > listMaxPageSize {
		size = listDefaultPageSize
	}
	page = clampInt(atoiDefault(q.Get("page"), 0), 0, listMaxPage)
	if maxPage := listMaxOffset / size; page > maxPage {
		page = maxPage
	}
	return page, size
}

// pgListCommands returns tool executions (any tool) from the activity table.
//
// audit F98/R57-7: this was the last paged endpoint that forwarded the CLAMPED
// page/size to the db layer but echoed neither — so ?size=999999 and ?size=50
// produced byte-identical responses while only 50 rows ever came back. The reason
// is word-for-word F92's for assets: db.ListCommands applies the same fallback
// (size<=0 or >1000 → 50) and the offset bound, and a client computing page counts
// as total/size from the value IT sent under-reports the pages that exist and hides
// the truncation. Echo the effective values instead.
func (s *Server) pgListCommands(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	page, size := listPageParams(q)
	keyword := q.Get("q")

	records, total, err := s.m.PG().ListCommands(commandTaskFilter(q.Get("task")), keyword, page, size)
	if err != nil {
		writeStoreErr(w, err)
		return
	}
	writeJSON(w, 200, map[string]any{"commands": records, "total": total, "page": page, "size": size})
}

// pgToolStats returns per-tool call counts for the tool-execution history, under
// the same task/keyword filters the list takes — the summary describes the whole
// filtered set, not the page on screen.
func (s *Server) pgToolStats(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	pg := s.m.PG()
	if pg == nil {
		writeJSON(w, 200, map[string]any{"stats": []db.ToolStat{}})
		return
	}
	stats, err := pg.ToolStats(commandTaskFilter(q.Get("task")), q.Get("q"))
	if err != nil {
		writeStoreErr(w, err)
		return
	}
	writeJSON(w, 200, map[string]any{"stats": stats})
}

// commandTaskFilter parses the ?task= exploration id. Absent or unparsable → nil
// (no filter), matching the list endpoint's long-standing lenient behaviour.
func commandTaskFilter(v string) *int64 {
	if v == "" {
		return nil
	}
	n, err := strconv.ParseInt(v, 10, 64)
	if err != nil {
		return nil
	}
	return &n
}

// pgListLLMRecords returns paginated LLM call records.
func (s *Server) pgListLLMRecords(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	page, size := listPageParams(q)
	model := q.Get("model")
	session := q.Get("session")
	task := q.Get("task")

	records, total, err := s.m.PG().ListLLMRecords(model, session, task, page, size)
	if err != nil {
		writeStoreErr(w, err)
		return
	}
	writeJSON(w, 200, map[string]any{"records": records, "total": total})
}

// pgTokenByModel returns a task's LLM token usage grouped by model (and
// additively by agent lane in by_worker), from the always-on llm_usage metering
// ledger. Accurate even with per-agent model bindings, pool rotation/failover,
// and interrupted runs (every call is metered on success or error). No recording
// toggle required.
func (s *Server) pgTokenByModel(w http.ResponseWriter, r *http.Request) {
	id := strings.TrimSpace(r.URL.Query().Get("task"))
	if id == "" {
		writeErr(w, 400, "missing task")
		return
	}
	pg := s.m.PG()
	if pg == nil {
		writeJSON(w, 200, map[string]any{"models": []db.ModelTokenStat{}, "by_worker": []db.WorkerUsage{}})
		return
	}
	models, err := pg.TokenByModel(id)
	if err != nil {
		writeStoreErr(w, err)
		return
	}
	byWorker, err := pg.TokenByWorker(id)
	if err != nil {
		writeStoreErr(w, err)
		return
	}
	writeJSON(w, 200, map[string]any{"models": models, "by_worker": byWorker})
}

// pgUsageStats returns global llm_usage aggregates for the dashboard's "new" token
// view: per-profile totals (all-time) + per-(profile, day) buckets for the daily
// chart + per-lane (by_worker) cache hit breakdown. Sourced from the always-on
// metering ledger, so it is accurate across per-agent bindings, pool rotation,
// and interrupted runs.
func (s *Server) pgUsageStats(w http.ResponseWriter, r *http.Request) {
	pg := s.m.PG()
	if pg == nil {
		writeJSON(w, 200, map[string]any{
			"by_profile": []db.ProfileUsage{},
			"daily":      []db.ProfileDayUsage{},
			"by_worker":  []db.WorkerUsage{},
		})
		return
	}
	// perf #230/#59: clamp ?days= so the day-bucket aggregate cannot be widened
	// into an unbounded history scan by a single request. <=0 keeps the db layer's
	// long-standing "default 365" fallback so only abuse changes behaviour.
	days := atoiDefault(r.URL.Query().Get("days"), 365)
	if days <= 0 {
		days = 365
	}
	days = clampInt(days, 1, maxUsageDays)
	byProfile, err := pg.UsageByProfile()
	if err != nil {
		writeStoreErr(w, err)
		return
	}
	daily, err := pg.UsageDaily(days)
	if err != nil {
		writeStoreErr(w, err)
		return
	}
	byWorker, err := pg.UsageByWorker()
	if err != nil {
		writeStoreErr(w, err)
		return
	}
	writeJSON(w, 200, map[string]any{
		"by_profile": byProfile,
		"daily":      daily,
		"by_worker":  byWorker,
	})
}

// pgLLMTasks returns distinct recorded tasks with counts, for the page's task
// picker (pick a task → filter the list, then delete its conversations).
func (s *Server) pgLLMTasks(w http.ResponseWriter, r *http.Request) {
	tasks, err := s.m.PG().LLMTasks()
	if err != nil {
		writeStoreErr(w, err)
		return
	}
	writeJSON(w, 200, map[string]any{"tasks": tasks})
}

// pgDeleteLLMRecords removes all LLM records for one exact task_id (the same
// match the task picker uses). Empty task → 400. Returns rows deleted.
func (s *Server) pgDeleteLLMRecords(w http.ResponseWriter, r *http.Request) {
	task := strings.TrimSpace(r.URL.Query().Get("task"))
	if task == "" {
		writeErr(w, 400, "missing task")
		return
	}
	n, err := s.m.PG().DeleteLLMRecords(task)
	if err != nil {
		writeStoreErr(w, err)
		return
	}
	writeJSON(w, 200, map[string]any{"deleted": n})
}

// pgGetLLMRecord returns a single LLM record with full request/response bodies.
func (s *Server) pgGetLLMRecord(w http.ResponseWriter, r *http.Request) {
	id, err := strconv.ParseInt(r.PathValue("id"), 10, 64)
	if err != nil {
		writeErr(w, 400, "invalid id")
		return
	}
	rec, err := s.m.PG().GetLLMRecord(id)
	if err != nil {
		writeErr(w, 404, "not found")
		return
	}
	writeJSON(w, 200, rec)
}
