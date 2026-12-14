package server

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"iter"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Autumn-27/artex/agent"
	"github.com/Autumn-27/artex/db"
	"github.com/Autumn-27/artex/llmpool"
	"github.com/Autumn-27/norma/llm"
)

// TestF402TestLLMStoredKeyProxyAndSchemeGuard verifies B-01 in testLLM:
// stored keys cannot be exfiltrated via https->http scheme downgrade or a
// caller-injected proxy, while same-scheme + same-host (and caller-supplied
// own API keys) keep working.
func TestF402TestLLMStoredKeyProxyAndSchemeGuard(t *testing.T) {
	const storedKey = "sk-f402-stored-secret"
	var hits int64
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		atomic.AddInt64(&hits, 1)
		w.Header().Set("content-type", "application/json")
		_, _ = w.Write([]byte(`{"id":"msg","type":"message","role":"assistant","model":"m",` +
			`"content":[{"type":"text","text":"OK"}],"stop_reason":"end_turn",` +
			`"usage":{"input_tokens":1,"output_tokens":1}}`))
	}))
	defer upstream.Close()

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	s := &Server{ctx: ctx, jwtKey: []byte("f402-key")}
	cfg := agent.ConfigFrom("anthropic", "m", upstream.URL, storedKey, "")
	cfg.Format = llm.FormatAnthropic
	cfg.Stream = false
	s.llmCfg = cfg

	post := func(body map[string]any) *httptest.ResponseRecorder {
		raw, _ := json.Marshal(body)
		r := httptest.NewRequest(http.MethodPost, "/api/llm/test", bytes.NewReader(raw))
		r.Header.Set("Content-Type", "application/json")
		rec := httptest.NewRecorder()
		s.testLLM(rec, r)
		return rec
	}

	// 1. Stored key + injected proxy must be rejected (400) before any request.
	before := atomic.LoadInt64(&hits)
	rec := post(map[string]any{
		"provider": "anthropic", "model": "m",
		"base_url": upstream.URL, "api_key": "",
		"proxy": "http://127.0.0.1:8888", "streaming": false,
	})
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("stored key + injected proxy expected 400, got %d body=%s", rec.Code, rec.Body.String())
	}
	if atomic.LoadInt64(&hits) != before {
		t.Fatalf("injected proxy guard must reject before dialing upstream")
	}

	// 2. Invalid proxy scheme must return 400.
	rec = post(map[string]any{
		"provider": "anthropic", "model": "m",
		"base_url": upstream.URL, "api_key": "sk-own",
		"proxy": "ftp://127.0.0.1:21", "streaming": false,
	})
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("invalid proxy scheme expected 400, got %d body=%s", rec.Code, rec.Body.String())
	}

	// 3. Stored https:// profile downgraded to http:// same host must return 400.
	httpsCfg := agent.ConfigFrom("anthropic", "m", "https://api.example.com/v1", storedKey, "")
	httpsCfg.Format = llm.FormatAnthropic
	httpsCfg.Stream = false
	s.cfgMu.Lock()
	s.llmCfg = httpsCfg
	s.cfgMu.Unlock()
	rec = post(map[string]any{
		"provider": "anthropic", "model": "m",
		"base_url": "http://api.example.com/v1", "api_key": "",
		"streaming": false,
	})
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("https->http scheme downgrade with stored key expected 400, got %d body=%s", rec.Code, rec.Body.String())
	}
}

// TestF402AuthExactAllowlistAndBodyLimit verifies B-56 (exact auth allowlist,
// no `/api/auth/` prefix wildcard) and B-20 (64 KiB body cap on /api/auth/login).
func TestF402AuthExactAllowlistAndBodyLimit(t *testing.T) {
	s := &Server{jwtKey: []byte("0123456789abcdef0123456789abcdef")}
	inner := http.NewServeMux()
	inner.HandleFunc("/", func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
	})
	h := s.requireAuth(inner)

	for _, exempt := range []string{
		"/api/auth/status", "/api/auth/init", "/api/auth/login",
		"/api/health", "/api/ready",
	} {
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, exempt, nil))
		if rec.Code != http.StatusOK {
			t.Errorf("exempt path %s expected 200, got %d", exempt, rec.Code)
		}
	}

	for _, blocked := range []string{
		"/api/auth/change-password",
		"/api/auth/unknown-future-route",
		"/api/auth/",
		"/api/auth/../tasks",
	} {
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, blocked, nil))
		if rec.Code != http.StatusUnauthorized {
			t.Errorf("non-exempt path %s expected 401 at requireAuth, got %d", blocked, rec.Code)
		}
	}

	// Oversized JSON body on /api/auth/login must return 413.
	s.m = &Manager{pg: &db.DB{}}
	giant := `{"username":"ARTEX","password":"` + strings.Repeat("a", maxAuthBodyBytes+1024) + `"}`
	rec := httptest.NewRecorder()
	s.authLogin(rec, httptest.NewRequest(http.MethodPost, "/api/auth/login", strings.NewReader(giant)))
	if rec.Code != http.StatusRequestEntityTooLarge {
		t.Fatalf("oversized authLogin body expected 413, got %d body=%s", rec.Code, rec.Body.String())
	}
}

// TestF402CORSAllowsLastEventIDAndPATCH verifies W-05 without violating F48.
func TestF402CORSAllowsLastEventIDAndPATCH(t *testing.T) {
	s := &Server{jwtKey: []byte("0123456789abcdef0123456789abcdef")}
	h := s.Handler()
	req := httptest.NewRequest(http.MethodOptions, "/api/tasks", nil)
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)

	if rec.Code != http.StatusNoContent {
		t.Fatalf("preflight expected 204, got %d", rec.Code)
	}
	if !strings.Contains(rec.Header().Get("Access-Control-Allow-Methods"), "PATCH") {
		t.Fatalf("Allow-Methods missing PATCH: %q", rec.Header().Get("Access-Control-Allow-Methods"))
	}
	hdrs := rec.Header().Get("Access-Control-Allow-Headers")
	if !strings.Contains(hdrs, "Last-Event-ID") || !strings.Contains(hdrs, "Authorization") {
		t.Fatalf("Allow-Headers missing Last-Event-ID/Authorization: %q", hdrs)
	}
	if got := rec.Header().Get("Access-Control-Allow-Credentials"); got != "" {
		t.Fatalf("Allow-Credentials must stay empty, got %q", got)
	}
}

// TestF402WorkspaceDeleteRejectsIntermediateLink verifies B-13: wsDelete must
// reject deleting an entry through an intermediate symlink pointing outside the
// workspace root, while still permitting deletion of a direct link inside root.
func TestF402WorkspaceDeleteRejectsIntermediateLink(t *testing.T) {
	wsDir := t.TempDir()
	outsideDir := t.TempDir()
	victim := filepath.Join(outsideDir, "victim.txt")
	if err := os.WriteFile(victim, []byte("keep"), 0o644); err != nil {
		t.Fatal(err)
	}
	outsideLink := filepath.Join(outsideDir, "leaf_link")
	if err := os.Symlink(victim, outsideLink); err != nil {
		t.Skipf("symlink creation unavailable on this host: %v", err)
	}
	dirLink := filepath.Join(wsDir, "escape_dir")
	if err := os.Symlink(outsideDir, dirLink); err != nil {
		t.Skipf("dir symlink creation unavailable on this host: %v", err)
	}

	s := &Server{m: &Manager{dir: wsDir}}

	// Attempt to delete leaf_link through escape_dir must be rejected with 400.
	rec := httptest.NewRecorder()
	s.wsDelete(rec, httptest.NewRequest(http.MethodDelete, "/api/workspace/delete?path=escape_dir/leaf_link", nil))
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("wsDelete through intermediate symlink expected 400, got %d body=%s", rec.Code, rec.Body.String())
	}
	if _, err := os.Lstat(outsideLink); err != nil {
		t.Fatalf("outside leaf_link was deleted through intermediate symlink: %v", err)
	}

	// Deleting the direct link itself inside wsDir must succeed and preserve outsideDir.
	rec = httptest.NewRecorder()
	s.wsDelete(rec, httptest.NewRequest(http.MethodDelete, "/api/workspace/delete?path=escape_dir", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("wsDelete direct symlink expected 200, got %d body=%s", rec.Code, rec.Body.String())
	}
	if _, err := os.Stat(victim); err != nil {
		t.Fatalf("outside victim file was harmed when deleting direct symlink: %v", err)
	}
}

// TestF402ModelErrorBudgetConcurrentSafety verifies B-21 under concurrent workers.
func TestF402ModelErrorBudgetConcurrentSafety(t *testing.T) {
	b := &modelErrorBudget{}
	var wg sync.WaitGroup
	now := time.Now()
	for i := 0; i < 16; i++ {
		wg.Add(1)
		go func(id int) {
			defer wg.Done()
			for j := 0; j < 200; j++ {
				b.observe(now.Add(time.Duration(j)*time.Millisecond), j%2 == 0)
				_, _ = b.ratio(now.Add(time.Duration(j) * time.Millisecond))
				_, _, _ = b.exhausted(now.Add(time.Duration(j)*time.Millisecond), 0.8)
				if j%50 == 0 {
					b.reset()
				}
			}
		}(i)
	}
	wg.Wait()
}

type f402FailThenSucceedProvider struct {
	id   int64
	fail bool
	hits *[]int64
	mu   *sync.Mutex
}

func (p *f402FailThenSucceedProvider) Complete(_ context.Context, _ llm.CompletionRequest) (llm.Message, string, llm.Usage, error) {
	p.mu.Lock()
	*p.hits = append(*p.hits, p.id)
	p.mu.Unlock()
	if p.fail {
		return llm.Message{}, "", llm.Usage{}, errors.New("status 502 bad gateway")
	}
	return llm.Message{Role: llm.RoleAssistant}, "end_turn", llm.Usage{}, nil
}

func (p *f402FailThenSucceedProvider) Stream(_ context.Context, _ llm.CompletionRequest) iter.Seq2[llm.StreamEvent, error] {
	return func(yield func(llm.StreamEvent, error) bool) {
		p.mu.Lock()
		*p.hits = append(*p.hits, p.id)
		p.mu.Unlock()
		if p.fail {
			yield(llm.StreamEvent{}, errors.New("status 502 bad gateway"))
			return
		}
		yield(llm.StreamEvent{Type: llm.SETextDelta, Text: "ok"}, nil)
	}
}

// TestF402TaskLLMNoDoubleFailover verifies B-23: when a profile trips open
// after its retry loop, completeTaskLLM and streamTaskLLM keep `next` on the
// next iteration instead of re-calling hooks.current(), double-counting
// priorFailures, or re-executing the dead profile at boundary iteration 7.
func TestF402TaskLLMNoDoubleFailover(t *testing.T) {
	for _, mode := range []string{"complete", "stream"} {
		t.Run(mode, func(t *testing.T) {
			var mu sync.Mutex
			var hits []int64
			reg := llmpool.NewRegistry(nil, nil)
			reg.SetPolicy(1, time.Minute) // trip on first fail

			// Chain of maxCircuitFailovers (8) failing profiles followed by 1 healthy profile (#9).
			// Before B-23 fix, double-counting priorFailures halved capacity to 4 AND on
			// priorFailures==7 re-executed dead profile #1! With the fix, all 8 failovers
			// advance cleanly 1->2->3->4->5->6->7->8->9 and succeed on #9.
			providers := map[int64]llm.Provider{}
			for id := int64(1); id <= int64(maxCircuitFailovers+1); id++ {
				providers[id] = &f402FailThenSucceedProvider{
					id:   id,
					fail: id <= int64(maxCircuitFailovers),
					hits: &hits,
					mu:   &mu,
				}
			}

			var currentCalls int
			var failoverCalls int
			hooks := taskLLMStreamHooks{
				current: func() (taskLLMSelection, error) {
					currentCalls++
					return taskLLMSelection{
						profileID: 1,
						provider:  providers[1],
						retry:     agent.RetryConfig{StreamAttempts: 1, StreamInterval: time.Millisecond},
					}, nil
				},
				circuit: taskLLMCircuitHooks{
					note: func(sel taskLLMSelection, err error) bool {
						reg.Trip(sel.profileID, err.Error(), false)
						return reg.IsOpen(sel.profileID)
					},
					open: func(sel taskLLMSelection) bool {
						return reg.IsOpen(sel.profileID)
					},
					pass: func(sel taskLLMSelection) {
						reg.Pass(sel.profileID)
					},
					failover: func(cur taskLLMSelection) (taskLLMSelection, bool) {
						if !reg.IsOpen(cur.profileID) {
							return taskLLMSelection{}, false
						}
						failoverCalls++
						nextID := cur.profileID + 1
						p, ok := providers[nextID]
						if !ok {
							return taskLLMSelection{}, false
						}
						return taskLLMSelection{
							profileID: nextID,
							provider:  p,
							retry:     agent.RetryConfig{StreamAttempts: 1, StreamInterval: time.Millisecond},
						}, true
					},
				},
			}

			if mode == "complete" {
				_, _, _, err := completeTaskLLM(context.Background(), "1", llm.CompletionRequest{}, hooks)
				if err != nil {
					t.Fatalf("completeTaskLLM expected success on profile #%d, got %v (hits=%v)", maxCircuitFailovers+1, err, hits)
				}
			} else {
				var gotErr error
				for _, err := range streamTaskLLM(context.Background(), "1", llm.CompletionRequest{}, hooks) {
					if err != nil {
						gotErr = err
					}
				}
				if gotErr != nil {
					t.Fatalf("streamTaskLLM expected success on profile #%d, got %v (hits=%v)", maxCircuitFailovers+1, gotErr, hits)
				}
			}

			if currentCalls != 1 {
				t.Fatalf("%s: hooks.current() called %d times, want 1 (must not overwrite failover next)", mode, currentCalls)
			}
			if failoverCalls != maxCircuitFailovers {
				t.Fatalf("%s: tryFailover called %d times, want %d (double-failover regression)", mode, failoverCalls, maxCircuitFailovers)
			}
			if len(hits) != maxCircuitFailovers+1 || hits[len(hits)-1] != int64(maxCircuitFailovers+1) {
				t.Fatalf("%s: unexpected provider hit sequence %v", mode, hits)
			}
		})
	}
}

type f402OKPinger struct{}

func (f402OKPinger) PingContext(context.Context) error { return nil }

// TestF402DBGateRecoverySyncsAvailability verifies B-24: when dbGate confirms
// PG recovery, db.NotePGSuccess() runs BEFORE onRecover() so woken tasks see
// db.ConnAvailable() == true immediately.
func TestF402DBGateRecoverySyncsAvailability(t *testing.T) {
	// Drive process-wide db.Availability into down state with a structured dial error
	// (IsConnUnavailable ignores unstructured errors.New strings).
	db.NotePGError(&net.OpError{Op: "dial", Net: "tcp", Err: errors.New("connection refused")})
	t.Cleanup(db.NotePGSuccess)
	if db.ConnAvailable() {
		t.Fatal("setup: expected db.ConnAvailable() == false after connection refused")
	}

	g := &dbGate{
		pg:          f402OKPinger{},
		mode:        dbAwareDegraded,
		fails:       1,
		gap:         time.Second,
		pingTimeout: time.Second,
		now:         time.Now,
		view:        dbGateView{State: dbGateStateDown},
		down:        true,
	}
	var availInsideRecover bool
	g.onRecover = func() {
		availInsideRecover = db.ConnAvailable()
	}

	if !g.Observe(context.Background()) {
		t.Fatal("Observe expected true on successful ping")
	}
	if !availInsideRecover {
		t.Fatal("db.ConnAvailable() was still false inside dbGate.onRecover (B-24 split-brain)")
	}
}

// TestF402NewEReturnsErrorOnJWTKeyDir verifies B-09/B-10: NewE returns an error
// instead of calling log.Fatalf when jwt.key is a directory (EISDIR).
func TestF402NewEReturnsErrorOnJWTKeyDir(t *testing.T) {
	dir := t.TempDir()
	if err := os.Mkdir(filepath.Join(dir, jwtKeyFilename), 0o755); err != nil {
		t.Fatal(err)
	}
	srv, err := NewE(context.Background(), &Manager{}, dir, dir, dir)
	if err == nil || srv != nil {
		t.Fatalf("NewE with directory at jwt.key expected error, got srv=%v err=%v", srv, err)
	}
}

// TestF402PlannerBarrierParkCauseIncludesDBDown verifies B-22.
func TestF402PlannerBarrierParkCauseIncludesDBDown(t *testing.T) {
	e := NewEngine(&Manager{})
	var up atomic.Bool
	up.Store(false)
	e.SetDBAvailability(up.Load)
	if cause := e.barrierParkCause("1"); cause == "" {
		t.Fatal("expected non-empty barrierParkCause when DB unavailable")
	}
	up.Store(true)
	if cause := e.barrierParkCause("1"); cause != "" {
		t.Fatalf("expected empty barrierParkCause when DB available, got %q", cause)
	}
}
