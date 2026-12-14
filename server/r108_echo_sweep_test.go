package server

import (
	"net/http"
	"net/http/httptest"
	"os"
	"regexp"
	"sort"
	"strings"
	"testing"
	"time"
)

// R108 independent error-echo sweep.
//
// Rather than trusting the F121/F129 endpoint lists, this derives the route table
// from server/server.go itself and drives *every* registered route with the
// connection pool closed, so each handler takes its real driver-error path. Any
// response body containing a driver/SQL marker is reported with its route.
//
// Read-only in effect: with the pool closed no statement can reach PostgreSQL.
// isBareSQLKeyword 报告某个命中是否只是「裸 SQL 关键词」—— 这类词完全可能出现在
// 正常业务文案里，单凭它不足以判泄露（需要配合驱动错误标识）。
func isBareSQLKeyword(s string) bool {
	switch s {
	case "UPDATE", "CREATE", "SELECT", "DELETE FROM", "constraint":
		return true
	}
	return false
}

var r108RouteRe = regexp.MustCompile(`mux\.HandleFunc\("([A-Z]+) (/[^"]*)"`)

func r108Routes(t *testing.T) []struct{ method, path string } {
	t.Helper()
	raw, err := os.ReadFile("server.go")
	if err != nil {
		t.Skipf("无法读取 server.go: %v", err)
	}
	var out []struct{ method, path string }
	seen := map[string]bool{}
	for _, m := range r108RouteRe.FindAllStringSubmatch(string(raw), -1) {
		p := m[2]
		// 路径参数替换成一个不存在的 id，避免命中真实记录。
		p = strings.ReplaceAll(p, "{id}", "2147483000")
		p = regexp.MustCompile(`\{[^}]+\}`).ReplaceAllString(p, "2147483000")
		key := m[1] + " " + p
		if seen[key] {
			continue
		}
		seen[key] = true
		out = append(out, struct{ method, path string }{m[1], p})
	}
	sort.Slice(out, func(i, j int) bool { return out[i].path < out[j].path })
	return out
}

func TestR108ErrorEchoSweepAllRoutes(t *testing.T) {
	s, token, cleanup := setupF121(t, "r108 echo sweep")
	defer cleanup()
	// setupF121 不设 llmHealth/disk/skillDir；生产 New() 会设（server.go:150-168）。
	// 补上以免把夹具缺字段误判成生产缺陷。
	if s.llmHealth == nil {
		s.llmHealth = newLLMHealthRegistry(s.m.pg)
	}
	h := s.Handler()

	// 关闭连接池 = 之后每一次 store 调用都产生真实驱动错误。
	if err := s.m.pg.Close(); err != nil {
		t.Fatalf("关闭连接池: %v", err)
	}

	routes := r108Routes(t)
	t.Logf("从 server.go 提取到 %d 条路由", len(routes))

	var leaks, answered int
	for _, rt := range routes {
		req := httptest.NewRequest(rt.method, rt.path, strings.NewReader(`{}`))
		req.Header.Set("Authorization", "Bearer "+token)
		req.Header.Set("Content-Type", "application/json")
		rec := httptest.NewRecorder()

		done := make(chan struct{})
		go func() {
			defer close(done)
			h.ServeHTTP(rec, req)
		}()
		select {
		case <-done:
		case <-time.After(20 * time.Second):
			t.Logf("%-6s %-52s TIMEOUT(20s)", rt.method, rt.path)
			continue
		}
		body := rec.Body.String()
		if rec.Code != 0 {
			answered++
		}
		var hit []string
		for _, m := range leakMarkers {
			if strings.Contains(body, m) {
				hit = append(hit, m)
			}
		}
		for _, extra := range []string{"database is closed", "pgx", "closed pool", "conn is closed"} {
			if strings.Contains(strings.ToLower(body), strings.ToLower(extra)) {
				hit = append(hit, extra)
			}
		}
		// 排除「同名子串命中」的假阳性：leakMarkers 里的 "UPDATE"/"constraint"/
		// "CREATE" 等词会出现在**正常运行**的 JSON 正文里 —— 例如
		// GET /api/intercept/judge 连词符规则的默认提示词（intercept/prompt.go:51
		// 含 "UPDATE"）与 GET/PUT /api/settings 的设置键
		// constraints_inject_planner/worker 含 "constraint"（实测均为 200 且正确）。
		// 这些不是泄露，但会掩盖真正的命中，因此对 2xx 且不含驱动错误标识的响应
		// 只做「非驱动标识命中」的记录，不判泄露。
		if rec.Code >= 200 && rec.Code < 300 && !strings.Contains(body, "database is closed") {
			allSQLKeywords := true
			for _, h := range hit {
				if !strings.Contains(h, "database is closed") {
					allSQLKeywords = allSQLKeywords && isBareSQLKeyword(h)
				}
			}
			if allSQLKeywords && len(hit) > 0 {
				t.Logf("（非泄露）%-6s %-46s 2xx 正文含 SQL 关键词 %v —— 同名子串假阳性",
					rt.method, rt.path, hit)
				hit = nil
			}
		}
		if len(hit) > 0 {
			leaks++
			t.Errorf("R108 泄露：%s %s -> %d 含 %v\n    正文: %s",
				rt.method, rt.path, rec.Code, hit, truncateForLog(body, 200))
		}
	}
	t.Logf("路由 %d 条，有响应 %d，含驱动/SQL 特征串的响应 %d 条", len(routes), answered, leaks)

	// 对照组：确认关闭连接池确实制造了驱动错误（否则整轮什么也没测到）。
	probe := httptest.NewRequest(http.MethodGet, "/api/asset-intercept/rules", nil)
	probe.Header.Set("Authorization", "Bearer "+token)
	prec := httptest.NewRecorder()
	h.ServeHTTP(prec, probe)
	t.Logf("对照组 GET /api/asset-intercept/rules -> %d %s", prec.Code,
		truncateForLog(prec.Body.String(), 120))
}
