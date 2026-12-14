package server

import (
	"net/http"
	"net/http/httptest"
	"path"
	"strings"
	"sync/atomic"
	"testing"
)

// F97 · R55 §2.4(鉴权一节)/§4 的记录项：requireAuth 用**原始** r.URL.Path 做前缀判定。
//
// R55 的结论是「值得记录，但**不是绕过**」：`/api/auth/../tasks`、`/api/./tasks`、
// `/api//tasks`、`/api/health/../tasks` 确实以 `/api/auth/`（或 `/api/health`）开头而
// 通过 requireAuth，但 Go 1.22+ 的 ServeMux 在路由**之前**做 301/307 清理重定向，
// 业务 handler 从未被调用（重定向目标需要新请求，届时 r.URL.Path 已是干净路径）。
//
// 本组的处置是**只报告、不改代码**，理由：
//  1. R55 已确认不可利用，而「谁放行、谁拒绝」的判定改动会直接触及全部 /api 路由的
//     鉴权面 —— 在无 DSN 的环境下（本仓当前状态）无法端到端验证全部路由，收益/风险
//     不划算；
//  2. requireAuth 所在的 server/auth.go 不在本组分配的文件清单内，且正被 F86 改动。
//
// 所以这里把「无绕过」这一事实**钉成断言**：不是因为改了代码，而是为了让它以后
// 一旦被改坏（例如换成自己清理路径、或 ServeMux 的清理行为被绕过）立刻变红。
func TestF97AuthPrefixIsNotABypass(t *testing.T) {
	var reached int64
	var lastPath atomic.Value
	mux := http.NewServeMux()
	// 一个受保护的假业务路由：只要它被调用，就说明 requireAuth 的放行 +
	// ServeMux 的清理**同时**失效了（这正是 R55 记录的残留瑕疵会升级成绕过的条件）。
	mux.HandleFunc("GET /api/tasks", func(w http.ResponseWriter, r *http.Request) {
		atomic.AddInt64(&reached, 1)
		lastPath.Store(r.URL.Path)
		w.WriteHeader(http.StatusOK)
	})
	mux.HandleFunc("GET /api/health", func(w http.ResponseWriter, r *http.Request) {
		atomic.AddInt64(&reached, 1)
		lastPath.Store(r.URL.Path)
		w.WriteHeader(http.StatusOK)
	})

	// requireAuth 只用到 jwtKey，因此可以不带 DB 构造。
	s := &Server{jwtKey: []byte("f97-auth-prefix-key")}
	h := s.requireAuth(mux)

	// R55 实测的四种归一化形态：它们必须**不是 200**（业务 handler 不能被调用）。
	for _, p := range []string{
		"/api/auth/../tasks",
		"/api/./tasks",
		"/api//tasks",
		"/api/health/../tasks",
		"/api/auth/%2e%2e/tasks",
	} {
		before := atomic.LoadInt64(&reached)
		r := httptest.NewRequest(http.MethodGet, p, nil) // 不带 token：未授权请求
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, r)
		if rec.Code == http.StatusOK {
			t.Errorf("%s 返回 200：归一化绕过成功（业务 handler 被调用）", p)
		}
		if n := atomic.LoadInt64(&reached) - before; n != 0 {
			t.Errorf("%s 触达了受保护的业务 handler %d 次（前缀判定 + ServeMux 清理同时失效）", p, n)
		}
		// ServeMux 的清理重定向形态：307（R55 实测）或 301；也可能直接 401/404。
		gotPath, _ := lastPath.Load().(string)
		t.Logf("%s -> code=%d location=%q handler_path=%q", p, rec.Code, rec.Header().Get("Location"), gotPath)
	}

	// 反向：干净路径在**带**有效 token 时必须真的到达 handler（证明上面的断言不是
	// 因为整条链都坏了而"恰好"通过）。
	tok, err := signJWT(s.jwtKey)
	if err != nil {
		t.Fatalf("sign jwt: %v", err)
	}
	before := atomic.LoadInt64(&reached)
	r := httptest.NewRequest(http.MethodGet, "/api/tasks", nil)
	r.Header.Set("Authorization", "Bearer "+tok)
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, r)
	if rec.Code != http.StatusOK {
		t.Fatalf("干净路径 + 有效 token 应到达 handler（200），得到 %d", rec.Code)
	}
	if atomic.LoadInt64(&reached)-before != 1 {
		t.Fatal("干净路径没有到达 handler")
	}

	// 干净路径在**无** token 时必须 401（鉴权本身仍然生效）。
	r = httptest.NewRequest(http.MethodGet, "/api/tasks", nil)
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, r)
	if rec.Code != http.StatusUnauthorized {
		t.Errorf("/api/tasks 无 token 应 401，得到 %d", rec.Code)
	}

	// 文档化的豁免仍然豁免：/api/health 无 token 即 200。
	r = httptest.NewRequest(http.MethodGet, "/api/health", nil)
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, r)
	if rec.Code != http.StatusOK {
		t.Errorf("/api/health 应保持公开（200），得到 %d", rec.Code)
	}

	// 记录建议的加固形态（**未实施**）：path.Clean 后再判定前缀。
	// 这里只断言 path.Clean 确实能消掉这些形态，供决策者判断成本。
	for _, p := range []string{"/api/auth/../tasks", "/api/./tasks", "/api//tasks", "/api/health/../tasks"} {
		c := path.Clean(p)
		if strings.HasPrefix(c, "/api/auth/") || c == "/api/health" {
			t.Errorf("path.Clean(%q) = %q 仍在豁免前缀内 —— 加固方案无效", p, c)
		}
	}
}
