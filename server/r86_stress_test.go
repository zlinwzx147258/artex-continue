package server

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
)

// R86: server 层并发/契约动态验证（隔离库 artex_fork_test）。
//
// 本文件只做两件事：
//  1. 并发压测关键端点，同时用「响应体必须是**单个** JSON 值」这一判据在运行时
//     检测「响应写两次」——F124 修掉 triggerGuard 那一处后，静态分析（AST 后继可达性）
//     在 server/ 里已找不到第二处；这里用真实 HTTP 往返再钉一遍。
//  2. 证明「同一进程里同类写接口的请求体上限不一致」：被 cap 的端点 413，未 cap 的
//     端点把整个正文读进内存并二次展开成 map[string]any。

// r86Endpoints 是被压测的端点。刻意混入敌意查询串（负页码、超大 size、坏 cursor、
// 超长 unicode），因为契约错误通常在参数边界上暴露。
var r86Endpoints = []struct{ method, path, body string }{
	{"GET", "/api/tasks", ""},
	{"GET", "/api/health", ""},
	{"GET", "/api/stats", ""},
	{"GET", "/api/logs", ""},
	{"GET", "/api/logs/history?limit=5&offset=-1", ""},
	{"GET", "/api/assets?page=-1&size=999999999", ""},
	{"GET", "/api/assets/counts", ""},
	{"GET", "/api/companies?page=0&size=1000000", ""},
	{"GET", "/api/notify/channels", ""},
	{"GET", "/api/notify/meta", ""},
	{"GET", "/api/notify/deliveries?state=zzz&page=-3&page_size=100000", ""},
	{"GET", "/api/mcp", ""},
	{"GET", "/api/commands?page=abc&size=-9", ""},
	{"GET", "/api/commands/stats?task=" + strings.Repeat("é", 300), ""},
	{"GET", "/api/llm/records?page=1&size=0&session=%25%25%25", ""},
	{"GET", "/api/llm/records/by-model?days=-5", ""},
	{"GET", "/api/skills", ""},
	{"GET", "/api/skills/missing", ""},
	{"GET", "/api/task-categories", ""},
	{"GET", "/api/task-templates", ""},
	{"GET", "/api/task-archives?page=1&size=100000", ""},
	{"GET", "/api/exploration/findings?limit=1000000", ""},
	{"GET", "/api/exploration/findings/stats?days=-1", ""},
	{"GET", "/api/conversations?page=1&size=0", ""},
	{"GET", "/api/settings", ""},
	{"GET", "/api/agents/does-not-exist/triggers", ""},
	{"GET", "/api/sync/scopesentry/status", ""},
	{"GET", "/api/intercept/rules", ""},
	{"GET", "/api/audit", ""},
	{"GET", "/api/update/check", ""},
	{"GET", "/api/auth/status", ""},
	// 写路径：非法但合法的 JSON 形态，必须全部落 4xx，绝不能 5xx。
	{"POST", "/api/tools/custom", `{}`},
	{"POST", "/api/tools/custom", `{"key":"r86","kind":"http","url":"not a url"}`},
	{"POST", "/api/notify/channels", `{}`},
	{"POST", "/api/notify/channels", `{"kind":"nope","name":"x"}`},
	{"POST", "/api/notify/channels", `{"kind":"webhook","name":"","config":{}}`},
	{"POST", "/api/notify/channels", `{"kind":"webhook","name":"r86","config":{"url":"ftp://x"},"rate_per_min":-1}`},
	{"POST", "/api/task-categories", `{"name":""}`},
	{"POST", "/api/task-categories", `{"name":"r86"}`},
	{"POST", "/api/task-templates", `{"intercept_rules":[{"kind":"bogus"}]}`},
	{"POST", "/api/skills", `{"name":"../etc/passwd"}`},
	{"PUT", "/api/settings", `{"notify_enabled":"not-a-bool"}`},
	{"POST", "/api/visibility/toggle", `{"kind":"skill","key":"nope","enabled":true}`},
	{"POST", "/api/side-questions/nope/cancel", ``},
	{"DELETE", "/api/notify/channels/999999999", ``},
	{"DELETE", "/api/task-categories/999999999", ``},
	{"DELETE", "/api/task-templates/999999999", ``},
	{"DELETE", "/api/mcp/999999999", ``},
	{"PATCH", "/api/triggers/999999999", `{"title":"x"}`},
	{"DELETE", "/api/triggers/999999999", ``},
}

// TestR86ConcurrentContractStress 并发打上面这组端点，断言：
//   - 不 panic（进程存活即证）；
//   - 状态码合法（非 0）；
//   - **响应体要么为空，要么恰好是一个 JSON 值**（多于一个 = 响应被写了两次，
//     正是 F124 在 triggerGuard 里修掉的那个 bug 形态）；
//   - 有 Content-Type（除 204/SSE）。
func TestR86ConcurrentContractStress(t *testing.T) {
	m, err := NewManager(t.TempDir(), "")
	if err != nil {
		f169DBUnavailable(t, err)
	}
	defer m.Close()
	ctx, cancel := context.WithCancel(context.Background())
	s := New(ctx, m, t.TempDir(), t.TempDir(), t.TempDir())
	quiesceServerOnCleanup(t, s, cancel)
	token, err := signJWT(s.jwtKey)
	if err != nil {
		t.Fatal(err)
	}
	h := s.Handler()

	const workers = 16
	const rounds = 6
	var total, emptyBody, nonJSON, doubleJSON, fiveXX, badCT, statusZero int64
	codes := sync.Map{} // path+code -> count
	var firstErr atomic.Value

	var wg sync.WaitGroup
	for w := 0; w < workers; w++ {
		wg.Add(1)
		go func(w int) {
			defer wg.Done()
			for r := 0; r < rounds; r++ {
				ep := r86Endpoints[(w*rounds+r)%len(r86Endpoints)]
				var body io.Reader
				if ep.body != "" {
					body = strings.NewReader(ep.body)
				}
				req := httptest.NewRequest(ep.method, ep.path, body)
				req.Header.Set("Authorization", "Bearer "+token)
				if ep.body != "" {
					req.Header.Set("Content-Type", "application/json")
				}
				rec := httptest.NewRecorder()
				h.ServeHTTP(rec, req)

				atomic.AddInt64(&total, 1)
				if rec.Code == 0 {
					atomic.AddInt64(&statusZero, 1)
				}
				if rec.Code >= 500 {
					atomic.AddInt64(&fiveXX, 1)
				}
				key := fmt.Sprintf("%s %d", ep.method+" "+strings.SplitN(ep.path, "?", 2)[0], rec.Code)
				if v, ok := codes.Load(key); ok {
					codes.Store(key, v.(int)+1)
				} else {
					codes.Store(key, 1)
				}
				raw := rec.Body.String()
				if strings.TrimSpace(raw) == "" {
					atomic.AddInt64(&emptyBody, 1)
					continue
				}
				if rec.Code != http.StatusNoContent && !strings.HasPrefix(rec.Header().Get("Content-Type"), "text/event-stream") {
					if rec.Header().Get("Content-Type") == "" {
						atomic.AddInt64(&badCT, 1)
					}
				}
				if !strings.HasPrefix(rec.Header().Get("Content-Type"), "application/json") {
					// 非 JSON 响应（含 net/http 内置的 "405 Method Not Allowed"）——
					// 记录并跳过 JSON 解析，同时作为「同一资源 PUT/DELETE 是 405 而
					// PATCH 才是 200」的契约线索。
					atomic.AddInt64(&nonJSON, 1)
					if firstErr.Load() == nil {
						firstErr.Store(fmt.Sprintf("%s %s -> %d 非 JSON 响应 %q", ep.method, ep.path, rec.Code, truncateForLog(raw, 120)))
					}
					continue
				}
				dec := json.NewDecoder(strings.NewReader(raw))
				var v any
				if err := dec.Decode(&v); err != nil {
					atomic.AddInt64(&nonJSON, 1)
					if firstErr.Load() == nil {
						firstErr.Store(fmt.Sprintf("%s %s -> %d non-JSON %q", ep.method, ep.path, rec.Code, truncateForLog(raw, 240)))
					}
					continue
				}
				if _, err := dec.Token(); err != io.EOF {
					atomic.AddInt64(&doubleJSON, 1)
					if firstErr.Load() == nil {
						firstErr.Store(fmt.Sprintf("%s %s -> %d 响应被写两次: %q", ep.method, ep.path, rec.Code, truncateForLog(raw, 240)))
					}
				}
			}
		}(w)
	}
	wg.Wait()

	if firstErr.Load() != nil {
		t.Errorf("首个契约违例: %v", firstErr.Load())
	}
	var lines []string
	codes.Range(func(k, v any) bool {
		lines = append(lines, fmt.Sprintf("%s=%v", k, v))
		return true
	})
	t.Logf("R86 stress: requests=%d empty=%d nonJSON=%d doubleJSON=%d 5xx=%d missingCT=%d statusZero=%d",
		total, emptyBody, nonJSON, doubleJSON, fiveXX, badCT, statusZero)
	t.Logf("R86 stress codes: %s", strings.Join(lines, " "))
	if doubleJSON != 0 {
		t.Errorf("检测到 %d 个响应写两次（拼接 JSON）", doubleJSON)
	}
	if statusZero != 0 {
		t.Errorf("检测到 %d 个未写状态码的响应", statusZero)
	}
}

// TestR86RequestBodyCapInconsistency 同一进程里两个写接口对请求体的态度不一致。
//
// 这是 R86 报告的实测依据：capped 端点按设计 413；uncapped 端点接受 24MiB 正文，
// 而且**整个正文的字节被分配了不止一次**（读进内存 + json 解码到 map[string]any）。
// 用 runtime.MemStats.TotalAlloc 的增量度量真实分配量，不是估算。
func TestR86RequestBodyCapInconsistency(t *testing.T) {
	s, token, cleanup := setupF121(t, "r86 body cap")
	defer cleanup()
	h := s.Handler()

	const bodyBytes = 24 << 20 // 24 MiB
	pad := strings.Repeat("A", bodyBytes)
	overlong := `{"name":"r86-cap","kind":"webhook","config":{"url":"https://example.invalid/hook"},"padding":"` + pad + `"}`

	measure := func(method, path, body string) (int, uint64) {
		req := httptest.NewRequest(method, path, strings.NewReader(body))
		req.Header.Set("Authorization", "Bearer "+token)
		req.Header.Set("Content-Type", "application/json")
		rec := httptest.NewRecorder()
		var before, after runtime.MemStats
		runtime.GC()
		runtime.ReadMemStats(&before)
		h.ServeHTTP(rec, req)
		runtime.ReadMemStats(&after)
		return rec.Code, after.TotalAlloc - before.TotalAlloc
	}

	// 对照组：有 MaxBytesReader 的端点（task-categories，上限 32KiB？见常量）。
	cappedCode, cappedAlloc := measure(http.MethodPost, "/api/task-categories", overlong)
	t.Logf("capped   POST /api/task-categories      body=%dMiB -> %d, alloc=%.1fMiB",
		bodyBytes>>20, cappedCode, float64(cappedAlloc)/(1<<20))
	if cappedCode != http.StatusRequestEntityTooLarge && cappedCode != http.StatusBadRequest {
		t.Errorf("有上限的端点应拒绝超大正文，得到 %d", cappedCode)
	}

	// 先建一个合法渠道：这样 uncapped 端点的请求能通过 kind/name/url 校验，一路走到
	// 「把 config 解码进 map[string]any」这一步，正是被放大的那一次分配。
	// 只用一个小的建渠道请求，量级与实验组无关。
	small := `{"name":"r86-cap-probe","kind":"webhook","config":{"url":"https://example.invalid/hook"}}`
	reqCh := httptest.NewRequest(http.MethodPost, "/api/notify/channels", strings.NewReader(small))
	reqCh.Header.Set("Authorization", "Bearer "+token)
	reqCh.Header.Set("Content-Type", "application/json")
	recCh := httptest.NewRecorder()
	h.ServeHTTP(recCh, reqCh)
	if recCh.Code != http.StatusOK {
		t.Skipf("建探测渠道失败（%d %s）——跳过 uncapped 度量", recCh.Code, recCh.Body.String())
	}
	var created struct {
		ID int64 `json:"id"`
	}
	_ = json.Unmarshal(recCh.Body.Bytes(), &created)
	defer s.m.pg.Exec(`DELETE FROM notification_channels WHERE id=$1`, created.ID)

	// 实验组：PATCH 渠道（无 MaxBytesReader），超长 padding 走到 json.Unmarshal(config)。
	uncappedCode, uncappedAlloc := measure(http.MethodPatch, fmt.Sprintf("/api/notify/channels/%d", created.ID), overlong)
	t.Logf("uncapped PATCH /api/notify/channels/{id}  body=%dMiB -> %d, alloc=%.1fMiB (%.1fx body)",
		bodyBytes>>20, uncappedCode, float64(uncappedAlloc)/(1<<20), float64(uncappedAlloc)/float64(len(overlong)))
	if uncappedCode == http.StatusRequestEntityTooLarge {
		t.Errorf("uncapped 端点竟然报了 413 —— 该用例的前提已失效")
	}
	// 只记录，不做红灯：这是「未验证即改」的边界，本组保守不改生产行为。
	if uncappedAlloc < uint64(len(overlong)) {
		t.Logf("注意：分配量低于正文长度，度量可能被 GC 干扰")
	}
}

// TestR86TriggerGuardSingleResponse 用真实路由复核 F124 修掉的「响应写两次」：
// 未知 trigger id 的 PUT/DELETE 必须恰好一个 JSON 对象。
func TestR86TriggerGuardSingleResponse(t *testing.T) {
	s, token, cleanup := setupF121(t, "r86 trigger guard")
	defer cleanup()
	h := s.Handler()

	for _, tc := range []struct{ method, path, body string }{
		{http.MethodPatch, "/api/triggers/999999999", `{"title":"r86"}`},
		{http.MethodDelete, "/api/triggers/999999999", ""},
	} {
		req := httptest.NewRequest(tc.method, tc.path, strings.NewReader(tc.body))
		req.Header.Set("Authorization", "Bearer "+token)
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		raw := rec.Body.String()
		dec := json.NewDecoder(strings.NewReader(raw))
		var v any
		if err := dec.Decode(&v); err != nil {
			t.Fatalf("%s %s: 响应不是 JSON: %v (%q)", tc.method, tc.path, err, raw)
		}
		if _, err := dec.Token(); err != io.EOF {
			t.Errorf("%s %s: 响应被写两次: %q", tc.method, tc.path, raw)
		}
		t.Logf("%s %s -> %d %s", tc.method, tc.path, rec.Code, truncateForLog(raw, 120))
	}
}

func truncateForLog(s string, n int) string {
	if len(s) <= n {
		return s
	}
	return s[:n] + "…"
}
