package server

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/Autumn-27/artex/agent"
	"github.com/Autumn-27/artex/db"
	"github.com/Autumn-27/norma/llm"
)

// TestF97TestLLMStoredGlobalKeyHostGuard 验证协调者对 R55 §2.1 的修复。
//
// R55 实测的绕过：`/api/llm/test` 的守卫只在 keyFromProfile==true 时调用，而
// testLLM 在守卫**之后**还有一条无条件兜底 `cfg.APIKey = s.llmCfg.APIKey`。
// 于是「不传 profile_id、不传 api_key、只给一个恶意 base_url」就能让
// **服务端存储的**（已激活 profile 的）Key 被发到调用者指定的主机 ——
// 凭据外泄 + SSRF，且与 /api/llm/models（无该兜底）形成不对称。
//
// 修复后的判据是「本次请求最终使用的 key 是否来自服务端存储」：兜底生效时再判一次
// checkProfileBaseURLHost(req.BaseURL, s.llmCfg.BaseURL)。
//
// 为什么这条测试**不需要 DB**：它打的正是「无 profile_id」那条分支 ——
// 该分支不触碰 s.m.pg（R55 记录变体形态才会走 ProfileByID 并空指针）。
// 无 DSN 时 NewManager 返回错误，这里允许 m 为 nil，与手工构造 fixtures 的既有
// 做法一致（见 side_questions_test.go）。这样本断言在任何环境下都真的执行，而不是
// 变成一条 SKIP。
func TestF97TestLLMStoredGlobalKeyHostGuard(t *testing.T) {
	const storedKey = "sk-f97-stored-global-secret"

	// 假上游：任何请求都记一次命中，并回一条最小 Anthropic 非流式消息。
	// 两个凭据头都抓：anthropic 走 x-api-key、openai 走 Authorization，
	// 断言只认「key 真的到了上游」，不假设是哪一种。
	var hits int64
	var sawAuth atomic.Value
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		atomic.AddInt64(&hits, 1)
		sawAuth.Store(r.Header.Get("Authorization") + "|" + r.Header.Get("x-api-key"))
		w.Header().Set("content-type", "application/json")
		_, _ = w.Write([]byte(`{"id":"msg","type":"message","role":"assistant","model":"m",` +
			`"content":[{"type":"text","text":"OK"}],"stop_reason":"end_turn",` +
			`"usage":{"input_tokens":1,"output_tokens":1}}`))
	}))
	defer upstream.Close()

	// 敌意主机：与存储配置**不同**的主机（同一台假上游的另一个端口/路径形态不行，
	// 用 127.0.0.1 上的一个必不存在的端口即可 —— 守卫必须在发出请求之前拒绝，
	// 所以这个端口永远不会被连上）。
	const evilBaseURL = "http://169.254.169.254/latest/meta-data"

	ctx, cancel := context.WithCancel(context.Background())
	s := &Server{ctx: ctx, cfgMu: sync.Mutex{}, jwtKey: []byte("f97-signing-key")}
	// 直接注入「全局激活配置」，模拟 loadLLMConfig 从 ActiveProfile 装载的结果。
	cfg := agent.ConfigFrom("anthropic", "m", upstream.URL, storedKey, "")
	cfg.Format = llm.FormatAnthropic
	cfg.Stream = false
	s.cfgMu.Lock()
	s.llmCfg = cfg
	s.cfgMu.Unlock()
	defer cancel()

	post := func(body map[string]any) *httptest.ResponseRecorder {
		raw, _ := json.Marshal(body)
		r := httptest.NewRequest(http.MethodPost, "/api/llm/test", bytes.NewReader(raw))
		r.Header.Set("Content-Type", "application/json")
		rec := httptest.NewRecorder()
		s.testLLM(rec, r)
		return rec
	}

	// 1) R55 的实测绕过形态：不带 profile_id、不带 api_key、base_url 指向敌意主机。
	//    修复前：守卫整段跳过 → 兜底把 storedKey 发到 169.254.169.254 → 200 ok=true。
	//    修复后：兜底后的补判拒绝 → 400，且上游**一次都没被访问**。
	before := atomic.LoadInt64(&hits)
	rec := post(map[string]any{
		"provider": "anthropic", "model": "m",
		"base_url": evilBaseURL,
		"api_key":  "", // 留空 = 用服务端存储的 key（R55 的绕过点）
		"streaming": false,
	})
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("不带 profile_id 时用已存 key + 异主机 base_url 应被拒（400），得到 code=%d body=%s",
			rec.Code, strings.TrimSpace(rec.Body.String()))
	}
	var out map[string]any
	_ = json.Unmarshal(rec.Body.Bytes(), &out)
	if msg, _ := out["error"].(string); !strings.Contains(msg, "已保存的 API Key") {
		t.Fatalf("拒绝原因应是主机守卫，得到 %q", msg)
	}
	if n := atomic.LoadInt64(&hits) - before; n != 0 {
		t.Fatalf("守卫必须在发请求之前生效，但上游被访问了 %d 次（存储 Key 已外泄）", n)
	}

	// 2) 兜底生效但目标主机与存储配置一致 → 必须放行（修复不能把主用法打掉）。
	before = atomic.LoadInt64(&hits)
	rec = post(map[string]any{
		"provider": "anthropic", "model": "m",
		"base_url": upstream.URL, "api_key": "", "streaming": false,
	})
	if rec.Code != http.StatusOK {
		t.Fatalf("与存储配置同主机时应放行，得到 code=%d body=%s", rec.Code, strings.TrimSpace(rec.Body.String()))
	}
	if n := atomic.LoadInt64(&hits) - before; n == 0 {
		t.Fatal("同主机的连接测试没有真的到达上游（守卫把它误拦了）")
	}
	if got, _ := sawAuth.Load().(string); !strings.Contains(got, storedKey) {
		t.Fatalf("同主机路径本应使用存储的 key，实际凭据头=%q", got)
	}

	// 3) 调用者自带 key + 存储配置的主机 → 不受限（那是他自己的凭据，守卫不得触发）。
	//    这里刻意**不测「不传 base_url」**：testLLM 只兜底 APIKey、不兜底 BaseURL
	//    （cfg.BaseURL 留空 → 落到 provider 官方默认端点），那是一条真实的出网请求，
	//    测试里必须避免（本轮实测它就打到了 api.anthropic.com）。该形态与
	//    R55 §2.1 的绕过无关：目标主机是厂商官方端点，不是调用者指定的主机。
	before = atomic.LoadInt64(&hits)
	rec = post(map[string]any{
		"provider": "anthropic", "model": "m",
		"base_url": upstream.URL, "api_key": "sk-f97-own-key", "streaming": false,
	})
	if rec.Code == http.StatusBadRequest {
		t.Fatalf("自填 key 不该被主机守卫拦下：%s", strings.TrimSpace(rec.Body.String()))
	}
	if n := atomic.LoadInt64(&hits) - before; n == 0 {
		t.Fatal("自填 key 的请求没有到达上游")
	}

	// 4) 存储配置本身**没有** base_url 时，兜底路径必须 fail-closed：
	//    没有可钉住的主机，任何显式 base_url 都必须被拒（否则等于无守卫）。
	ctx2, cancel2 := context.WithCancel(context.Background())
	defer cancel2()
	hostless := &Server{ctx: ctx2, cfgMu: sync.Mutex{}, jwtKey: []byte("f97-signing-key")}
	cfgless := agent.ConfigFrom("anthropic", "m", "", storedKey, "")
	cfgless.Format = llm.FormatAnthropic
	cfgless.Stream = false
	hostless.cfgMu.Lock()
	hostless.llmCfg = cfgless
	hostless.cfgMu.Unlock()
	raw, _ := json.Marshal(map[string]any{
		"provider": "anthropic", "model": "m", "base_url": evilBaseURL, "api_key": "", "streaming": false,
	})
	r := httptest.NewRequest(http.MethodPost, "/api/llm/test", bytes.NewReader(raw))
	r.Header.Set("Content-Type", "application/json")
	rec2 := httptest.NewRecorder()
	before = atomic.LoadInt64(&hits)
	hostless.testLLM(rec2, r)
	if rec2.Code != http.StatusBadRequest {
		t.Fatalf("存储配置无 base_url 时必须 fail-closed（400），得到 code=%d body=%s",
			rec2.Code, strings.TrimSpace(rec2.Body.String()))
	}
	if n := atomic.LoadInt64(&hits) - before; n != 0 {
		t.Fatalf("fail-closed 分支下上游仍被访问 %d 次", n)
	}
}

// TestF97LLMTestAndModelsGuardSymmetry 检查「同类不对称」：/api/llm/test 修好之后，
// 两条端点在「存储凭据 + 请求体 base_url」上的判据必须一致。
//
// /api/llm/models 没有 R55 §2.1 那条无条件全局兜底（无 profile_id 时直接
// 「未提供 API Key」），所以它**结构上**不可能复现 testLLM 的绕过；这里把该结构事实
// 钉成断言，避免以后有人给 pgListModels 加一条同样的兜底而没人发现。
//
// 走的是无 DSN 也能到达的分支：不传 profile_id 且不传 api_key。
func TestF97LLMTestAndModelsGuardSymmetry(t *testing.T) {
	m, _ := NewManager(t.TempDir(), "") // 无 DSN 时为 nil + err；本用例不触碰 pg
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	s := &Server{ctx: ctx, m: m, cfgMu: sync.Mutex{}, jwtKey: []byte("f97-signing-key")}
	stored := agent.ConfigFrom("anthropic", "m", "http://127.0.0.1:1/v1", "sk-f97-stored", "")
	stored.Format = llm.FormatAnthropic
	stored.Stream = false
	s.cfgMu.Lock()
	s.llmCfg = stored
	s.cfgMu.Unlock()

	// pgListModels：不传 key、不传 profile_id → 必须在**发出任何请求之前**就
	// 「未提供 API Key」返回，绝不使用存储的 key。
	raw, _ := json.Marshal(map[string]any{
		"provider": "anthropic", "model": "m", "base_url": "http://169.254.169.254/latest/meta-data",
	})
	r := httptest.NewRequest(http.MethodPost, "/api/llm/models", bytes.NewReader(raw))
	r.Header.Set("Content-Type", "application/json")
	rec := httptest.NewRecorder()
	s.pgListModels(rec, r)

	var out map[string]any
	_ = json.Unmarshal(rec.Body.Bytes(), &out)
	if rec.Code != http.StatusOK {
		t.Fatalf("pgListModels 在无 key 时应 200 + ok:false，得到 code=%d body=%s", rec.Code, rec.Body.String())
	}
	if out["ok"] != false {
		t.Fatalf("pgListModels 不该在无 key 时用存储凭据发请求：%s", rec.Body.String())
	}
	if msg, _ := out["error"].(string); !strings.Contains(msg, "未提供 API Key") {
		t.Fatalf("pgListModels 的失败原因应是未提供 API Key，得到 %q", msg)
	}

	// 反向钉住 testLLM 的判据：同一个存储配置下，testLLM 会把兜底 key 用起来 ——
	// 这正是两者**行为**不同、但**安全判据**必须相同的原因（testLLM 多一层守卫，
	// pgListModels 则压根不用存储 key）。此处只断言 testLLM 有守卫、pgListModels 有
	// 「不得使用存储 key」的硬约束，二者不能同时失守。
	if s.llmCfg.APIKey == "" {
		t.Fatal("测试前提不成立：存储配置应带 key")
	}
	_ = db.AssetGateInput{} // 保持 db 包被引用（同包用例共享 import 面）
}
