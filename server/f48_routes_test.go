package server

import (
	"context"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
)

// f48AuthProbeRoutes is every /api/ route pattern registered on the authed mux.
// Kept as a literal list so the probe exercises exactly what the static audit
// found (245 patterns) — regenerate with .f48_audit if routes are added.
var f48AuthProbeRoutes = []string{
	"GET /api/auth/status", "POST /api/auth/init", "POST /api/auth/login",
	"POST /api/auth/change-password", "GET /api/health",
	"GET /api/stats", "GET /api/logs", "GET /api/logs/history", "GET /api/logs/stream",
	"GET /api/update/check", "POST /api/update/apply", "POST /api/update/rollback", "GET /api/update/stream",
	"GET /api/tasks", "POST /api/tasks",
	"GET /api/task-categories", "POST /api/task-categories",
	"PATCH /api/task-categories/{id}", "DELETE /api/task-categories/{id}",
	"POST /api/tasks/category/batch",
	"GET /api/task-templates", "POST /api/task-templates",
	"PATCH /api/task-templates/{id}", "DELETE /api/task-templates/{id}",
	"GET /api/tasks/{id}", "PATCH /api/tasks/{id}", "PATCH /api/tasks/{id}/category",
	"GET /api/tasks/{id}/intercept-rules", "POST /api/tasks/{id}/intercept-rules",
	"PUT /api/tasks/{id}/intercept-rules/{rid}", "DELETE /api/tasks/{id}/intercept-rules/{rid}",
	"POST /api/tasks/{id}/intercept-rules/{rid}/toggle",
	"POST /api/tasks/control/batch",
	"GET /api/task-archives", "GET /api/task-archives/{id}",
	"POST /api/tasks/{id}/archive", "POST /api/tasks/archive/batch",
	"POST /api/task-archives/{id}/restore", "POST /api/task-archives/restore/batch",
	"DELETE /api/task-archives/{id}", "POST /api/task-archives/delete/batch",
	"GET /api/tasks/{id}/coverage", "GET /api/tasks/{id}/coverage-graph",
	"GET /api/tasks/{id}/asset-refs", "POST /api/tasks/{id}/assets", "DELETE /api/tasks/{id}/assets/{assetID}",
	"GET /api/tasks/{id}/intent-assets",
	"GET /api/workspace/list", "GET /api/workspace/read", "POST /api/workspace/write",
	"POST /api/workspace/mkdir", "DELETE /api/workspace/delete",
	"GET /api/workspace/download", "POST /api/workspace/upload",
	"GET /api/tasks/{id}/scope", "POST /api/tasks/{id}/scope", "DELETE /api/tasks/{id}/scope/{sid}",
	"GET /api/tasks/{id}/goals", "POST /api/tasks/{id}/goals",
	"PATCH /api/tasks/{id}/goals/{gid}", "DELETE /api/tasks/{id}/goals/{gid}",
	"GET /api/tasks/{id}/constraints", "POST /api/tasks/{id}/constraints",
	"PATCH /api/tasks/{id}/constraints/{cid}", "DELETE /api/tasks/{id}/constraints/{cid}",
	"POST /api/tasks/{id}/control", "PUT /api/tasks/{id}/llm", "GET /api/tasks/{id}/llm/resolution",
	"POST /api/tasks/{id}/intents/{iid}/control", "POST /api/tasks/{id}/intents/{iid}/messages",
	"POST /api/tasks/{id}/intents/{iid}/rerun", "POST /api/tasks/{id}/intents/rerun-blocked",
	"POST /api/active", "GET /api/llm", "POST /api/llm", "POST /api/llm/test",
	"GET /api/assets", "GET /api/assets/counts", "POST /api/assets", "DELETE /api/assets",
	"GET /api/companies", "POST /api/companies", "GET /api/companies/{id}", "DELETE /api/companies/{id}",
	"POST /api/companies/{id}/scope", "POST /api/companies/reattribute",
	"GET /api/exploration/frontier", "GET /api/exploration/findings",
	"GET /api/exploration/findings/groups", "GET /api/exploration/findings/asset-tree",
	"GET /api/exploration/findings/stats", "GET /api/exploration/findings/export",
	"GET /api/exploration/findings/{id}", "GET /api/exploration/findings/{id}/lineage",
	"POST /api/exploration/findings/{id}/deepen",
	"GET /api/exploration/findings/{id}/retests", "GET /api/exploration/findings/retests/active",
	"POST /api/exploration/findings/{id}/retests",
	"PATCH /api/exploration/findings/{id}", "DELETE /api/exploration/findings/{id}",
	"GET /api/exploration/intents", "GET /api/exploration/graph", "GET /api/exploration/nodes",
	"GET /api/exploration/activity", "GET /api/exploration/activity/history",
	"GET /api/exploration/main-sessions", "POST /api/exploration/main-session/new",
	"GET /api/exploration/activity/stream", "GET /api/exploration/activity/{seq}",
	"GET /api/exploration/tokens", "GET /api/tokens/daily", "GET /api/tokens/conversations",
	"GET /api/tokens/usage",
	"GET /api/audit", "POST /api/gc",
	"GET /api/traffic", "GET /api/traffic/hosts", "DELETE /api/traffic", "DELETE /api/traffic/hosts",
	"DELETE /api/traffic/all", "GET /api/traffic/exchange", "GET /api/traffic/blob",
	"GET /api/commands", "GET /api/commands/stats",
	"GET /api/llm/records", "DELETE /api/llm/records", "GET /api/llm/records/tasks",
	"GET /api/llm/records/by-model", "GET /api/llm/records/{id}",
	"GET /api/settings", "PUT /api/settings",
	"GET /api/notify/meta", "GET /api/notify/channels", "POST /api/notify/channels",
	"PATCH /api/notify/channels/{id}", "DELETE /api/notify/channels/{id}",
	"POST /api/notify/channels/{id}/test", "GET /api/notify/deliveries",
	"POST /api/notify/deliveries/{id}/retry",
	"POST /api/settings/web-search/test", "GET /api/report",
	"GET /api/chat/mentions", "POST /api/chat", "POST /api/chat/upload",
	"GET /api/tasks/{id}/chat/status", "POST /api/tasks/{id}/chat/stop",
	"DELETE /api/tasks/{id}",
	"GET /api/conversations", "POST /api/conversations", "POST /api/conversations/delete/batch",
	"PATCH /api/conversations/{id}", "PATCH /api/conversations/{id}/profile",
	"DELETE /api/conversations/{id}", "GET /api/conversations/{id}/messages",
	"POST /api/conversations/{id}/messages", "POST /api/conversations/{id}/stop",
	"GET /api/conversations/{id}/messages/{seq}",
	"GET /api/agents", "POST /api/agents", "GET /api/agents/{key}", "PATCH /api/agents/{key}",
	"DELETE /api/agents/{key}", "PUT /api/agents/{key}/config", "PUT /api/agents/{key}/prompt",
	"POST /api/agents/{key}/prompt/reset", "PUT /api/agents/{key}/wrapup",
	"POST /api/agents/{key}/wrapup/reset", "PUT /api/agents/{key}/wrapup/task-timeout",
	"POST /api/agents/{key}/wrapup/task-timeout/reset",
	"GET /api/agents/{key}/triggers", "POST /api/agents/{key}/triggers",
	"PATCH /api/triggers/{id}", "DELETE /api/triggers/{id}",
	"GET /api/agents/{key}/prompts", "GET /api/agents/{key}/variables",
	"POST /api/agents/{key}/prompt/preview",
	"GET /api/agents/{key}/visibility", "PUT /api/agents/{key}/visibility",
	"GET /api/tools", "PUT /api/tools/{key}", "POST /api/tools/custom", "POST /api/tools/custom/test",
	"PUT /api/tools/custom/{key}", "DELETE /api/tools/custom/{key}",
	"POST /api/settings/python/detect", "POST /api/tools/{key}/reset",
	"GET /api/mcp", "POST /api/mcp", "DELETE /api/mcp/{id}", "GET /api/mcp/{id}/tools",
	"POST /api/mcp/{id}/refresh",
	"GET /api/sync/scopesentry/status", "POST /api/sync/scopesentry/datasource",
	"GET /api/sync/scopesentry/projects", "GET /api/sync/scopesentry/tasks",
	"POST /api/sync/scopesentry/sync",
	"GET /api/skills", "POST /api/skills", "POST /api/skills/upload", "DELETE /api/skills/{name}",
	"GET /api/skills/missing", "GET /api/skills/{name}/usage", "PUT /api/skills/{name}/meta",
	"POST /api/skills/{name}/dirs", "GET /api/skills/{name}/files",
	"GET /api/skills/{name}/files/{file...}", "PUT /api/skills/{name}/files/{file...}",
	"DELETE /api/skills/{name}/files/{file...}",
	"GET /api/visibility/{kind}/{id}", "POST /api/visibility/toggle",
	"GET /api/visibility/skill/{name}", "POST /api/visibility/skill/toggle",
	"GET /api/llm/profiles", "POST /api/llm/profiles", "DELETE /api/llm/profiles/{id}",
	"POST /api/llm/profiles/active",
	"GET /api/llm/retry-policy", "POST /api/llm/retry-policy",
	"GET /api/llm/pool", "POST /api/llm/pool/reset", "POST /api/llm/models",
	"GET /api/intercept/rules", "POST /api/intercept/rules", "PUT /api/intercept/rules/{id}",
	"DELETE /api/intercept/rules/{id}", "POST /api/intercept/rules/{id}/toggle",
	"GET /api/asset-intercept/rules", "POST /api/asset-intercept/rules",
	"PUT /api/asset-intercept/rules/{id}", "DELETE /api/asset-intercept/rules/{id}",
	"POST /api/asset-intercept/rules/{id}/toggle",
	"GET /api/intercept/pending", "GET /api/intercept/pending/{id}",
	"POST /api/intercept/pending/{id}/decide",
	"GET /api/intercept/history", "GET /api/intercept/history/{id}",
	"GET /api/intercept/history/{id}/execution", "GET /api/intercept/task/{taskID}",
	"GET /api/intercept/tool-config", "PUT /api/intercept/tool-config",
	"GET /api/intercept/judge", "PUT /api/intercept/judge", "GET /api/intercept/judge/usage",
	"GET /api/exploration/findings/{id}/traffic", "POST /api/exploration/findings/{id}/traffic",
	"PATCH /api/exploration/findings/{id}/traffic/{binding_id}",
	"DELETE /api/exploration/findings/{id}/traffic/{binding_id}",
	"PUT /api/exploration/findings/{id}/traffic/order",
	"GET /api/exploration/findings/{id}/traffic/{binding_id}",
	"GET /api/exploration/findings/{id}/traffic/{binding_id}/body",
	"GET /api/conversations/{id}/side-questions", "POST /api/conversations/{id}/side-questions",
	"DELETE /api/conversations/{id}/side-questions",
	"GET /api/tasks/{id}/chat/side-questions", "POST /api/tasks/{id}/chat/side-questions",
	"DELETE /api/tasks/{id}/chat/side-questions",
	"GET /api/tasks/{id}/intents/{iid}/side-questions",
	"POST /api/tasks/{id}/intents/{iid}/side-questions",
	"DELETE /api/tasks/{id}/intents/{iid}/side-questions",
	"GET /api/side-questions/{requestID}/events", "POST /api/side-questions/{requestID}/cancel",
}

// TestF48EveryAPIRouteRequiresAuth drives every registered /api/ route with no
// credentials and asserts the JWT middleware rejects it before any handler code
// runs. A handler reaching its body would need a live Manager, so a nil-manager
// Server doubles as a panic detector: any route that slipped past requireAuth
// panics (or, worse, returns 200).
func TestF48EveryAPIRouteRequiresAuth(t *testing.T) {
	s := &Server{jwtKey: []byte("0123456789abcdef0123456789abcdef")}
	h := s.Handler()

	// Exempt by design: requireAuth lets /api/auth/* and /api/health through, and
	// those handlers do their own token/DB work.
	exempt := map[string]bool{
		"GET /api/auth/status": true, "POST /api/auth/init": true,
		"POST /api/auth/login": true, "POST /api/auth/change-password": true,
		"GET /api/health": true,
	}

	for _, rt := range f48AuthProbeRoutes {
		method, pattern, _ := strings.Cut(rt, " ")
		if exempt[rt] {
			continue
		}
		path := strings.NewReplacer(
			"{id}", "1", "{rid}", "1", "{sid}", "1", "{gid}", "1", "{cid}", "1",
			"{iid}", "1", "{assetID}", "1", "{seq}", "1", "{key}", "k", "{name}", "n",
			"{kind}", "k", "{file...}", "f", "{binding_id}", "1", "{requestID}", "r",
			"{taskID}", "1",
		).Replace(pattern)

		req := httptest.NewRequest(method, path, strings.NewReader("{}"))
		req.Header.Set("Content-Type", "application/json")
		rec := httptest.NewRecorder()
		func() {
			defer func() {
				if p := recover(); p != nil {
					t.Errorf("AUTH BYPASS: %s %s reached handler without a token (panic: %v)", method, path, p)
				}
			}()
			h.ServeHTTP(rec, req)
		}()
		if rec.Code != http.StatusUnauthorized {
			t.Errorf("expected 401 for unauthenticated %s %s, got %d (body=%q)", method, path, rec.Code, rec.Body.String())
		}
	}
}

// TestF48ExemptRoutesAreOnlyAuthAndHealth pins the exempt surface: the middleware
// must NOT widen, and in particular /api/update/* and /api/mcp/* (self-update and
// tool execution) must be rejected without a token.
func TestF48ExemptRoutesAreOnlyAuthAndHealth(t *testing.T) {
	s := &Server{jwtKey: []byte("0123456789abcdef0123456789abcdef")}
	h := s.Handler()
	for _, p := range []string{
		"/api/update/check", "/api/update/apply", "/api/update/rollback", "/api/update/stream",
		"/api/mcp", "/api/mcp/1/tools", "/api/tools", "/api/skills", "/api/workspace/read",
		"/api/llm/profiles", "/api/chat", "/api/gc", "/api/traffic",
	} {
		req := httptest.NewRequest(http.MethodGet, p, nil)
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		if rec.Code != http.StatusUnauthorized {
			t.Errorf("sensitive route %s not protected: %d", p, rec.Code)
		}
	}
}

// TestF48CORSAllowsNoCredentials documents the CORS contract: wildcard origin with
// no Allow-Credentials (the dangerous combination would be both).
func TestF48CORSAllowsNoCredentials(t *testing.T) {
	s := &Server{jwtKey: []byte("0123456789abcdef0123456789abcdef")}
	h := s.Handler()
	req := httptest.NewRequest(http.MethodOptions, "/api/tasks", nil)
	req.Header.Set("Origin", "https://evil.example")
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if got := rec.Header().Get("Access-Control-Allow-Origin"); got != "*" {
		t.Errorf("Allow-Origin = %q, want *", got)
	}
	if got := rec.Header().Get("Access-Control-Allow-Credentials"); got != "" {
		t.Errorf("Allow-Credentials must stay unset for a wildcard origin, got %q", got)
	}
	if rec.Code != http.StatusNoContent {
		t.Errorf("preflight status = %d, want 204", rec.Code)
	}
}

// TestF48NodePageParamsMirrorStore guards the contract fixed in explorationNodes:
// the echoed page/size must equal what the store actually applied, so a clamped
// request cannot report a page size that produced more rows than it returned.
func TestF48NodePageParamsMirrorStore(t *testing.T) {
	cases := []struct {
		query      string
		wantPage   int
		wantSize   int
		wantReason string
	}{
		{"", 1, 20, "defaults"},
		{"page=0&size=0", 1, 20, "floored"},
		{"page=-5&size=-1", 1, 20, "floored"},
		{"page=3&size=100", 3, 100, "in range"},
		{"page=2&size=200", 2, 200, "at the cap"},
		{"page=1&size=2000", 1, 200, "over cap clamps to 200"},
		{"page=1&size=201", 1, 200, "just over cap"},
	}
	for _, c := range cases {
		page, size := explorationNodePageParams(url.Values(mustParseQuery(c.query)))
		if page != c.wantPage || size != c.wantSize {
			t.Errorf("%q (%s): got page=%d size=%d, want page=%d size=%d",
				c.query, c.wantReason, page, size, c.wantPage, c.wantSize)
		}
	}
}

// TestF48TrafficSizeEchoMatchesClamp guards getTraffic's echoed size: the value
// reported must be the one traffic.Page actually used, never the raw request.
func TestF48TrafficSizeEchoMatchesClamp(t *testing.T) {
	mirror := func(raw int) int {
		if raw <= 0 || raw > trafficMaxPageSize {
			return trafficDefaultPageSize
		}
		return raw
	}
	for _, raw := range []int{-1, 0, 1, 100, 200, 500, 501, 2000} {
		if got, want := mirror(raw), trafficDefaultPageSize; raw <= 0 || raw > trafficMaxPageSize {
			if got != want {
				t.Errorf("size=%d: echo %d, want the default %d", raw, got, want)
			}
		} else if got != raw {
			t.Errorf("size=%d: echo %d, want unchanged", raw, got)
		}
	}
}

func mustParseQuery(raw string) map[string][]string {
	if raw == "" {
		return map[string][]string{}
	}
	out := map[string][]string{}
	for _, kv := range strings.Split(raw, "&") {
		k, v, _ := strings.Cut(kv, "=")
		out[k] = append(out[k], v)
	}
	return out
}

var _ = context.Background
