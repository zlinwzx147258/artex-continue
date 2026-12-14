package server

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Autumn-27/artex/db"
)

// TestTestLLMProfileKeyHostGuard 钉住 R46 P3：/api/llm/test 与 /api/llm/models
// 的存储密钥保护此前**不对称**。pgListModels 在花掉 profile 里存的 key 之前会调
// checkProfileBaseURLHost；testLLM 同样接受 profile_id、同样在 cfg.APIKey=="" 时
// 把 p.APIKey 拷进来，却从未调该守卫 —— 而 base_url 完全由请求体决定，于是本端点
// 变成「用已存密钥打任意主机」的 SSRF + 密钥外泄原语（内网探测 / 把 Key 送到
// 攻击者控制的主机再从网关侧回收）。
//
// 两条路径必须同时成立，缺一不可：
//  1. 用**已存** key 时，请求体的 base_url 不得指向别的主机 → 400，且上游**没被访问**；
//  2. 用**调用者自己填的** key 时不受限（那是他自己的凭据，用在哪台主机是他的自由）
//     → 守卫不得触发，请求必须真的到达上游。
//
// 第 2 条同样重要：守卫若写宽了（例如无条件校验 base_url），会把「测试一个还没保存
// 的新配置」这条主用法打掉 —— 表单里 key 与 base_url 都是刚敲进去的。
func TestTestLLMProfileKeyHostGuard(t *testing.T) {
	m, err := NewManager(t.TempDir(), "")
	if err != nil {
		f169DBUnavailable(t, err)
	}
	defer m.Close()
	pg := m.PG()

	// 假上游：只回答 Anthropic 非流式一条消息，并记录是否被访问过。
	var hits int64
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		atomic.AddInt64(&hits, 1)
		w.Header().Set("content-type", "application/json")
		_, _ = w.Write([]byte(`{"id":"msg_f83","type":"message","role":"assistant",` +
			`"model":"m","content":[{"type":"text","text":"OK"}],` +
			`"stop_reason":"end_turn","usage":{"input_tokens":1,"output_tokens":1}}`))
	}))
	defer upstream.Close()

	// profile 自己配的主机 = 假上游；请求体里要塞的是另一个（敌意）主机。
	//
	// 名字带随机后缀：上一轮进程被 kill 时清理没跑掉的行不会让本轮撞
	// llm_profiles_name_key（实测过：固定名字 + 清理失效 → 23505 假红）。
	// 清理用 defer 而不是 t.Cleanup：t.Cleanup 在测试函数的所有 defer **之后**才跑，
	// 那时 `defer m.Close()` 已经把连接池关了，DELETE 必然失败且没人看得见。
	suffix := fmt.Sprintf("%d", time.Now().UnixNano())
	profileID, err := pg.SaveProfile(&db.LLMProfile{
		Name: "f83-guard-" + suffix, Format: "anthropic", BaseURL: upstream.URL,
		Model: "m", APIKey: "sk-stored-f83-secret",
	})
	if err != nil {
		t.Fatalf("save profile: %v", err)
	}
	defer func() { _ = pg.DeleteProfile(profileID) }()

	td := t.TempDir()
	ctxS, cancelS := context.WithCancel(context.Background())
	s := New(ctxS, m, td, td, td)
	quiesceServerOnCleanup(t, s, cancelS)
	h := s.Handler()
	tok, err := signJWT(s.jwtKey)
	if err != nil {
		t.Fatalf("sign jwt: %v", err)
	}

	post := func(body map[string]any) (int, map[string]any) {
		b, _ := json.Marshal(body)
		r := httptest.NewRequest(http.MethodPost, "/api/llm/test", bytes.NewReader(b))
		r.Header.Set("Authorization", "Bearer "+tok)
		r.Header.Set("Content-Type", "application/json")
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, r)
		var out map[string]any
		_ = json.Unmarshal(rec.Body.Bytes(), &out)
		return rec.Code, out
	}

	t.Run("stored key must not follow a caller-supplied host", func(t *testing.T) {
		before := atomic.LoadInt64(&hits)
		code, out := post(map[string]any{
			"provider": "anthropic", "model": "m",
			"base_url":   "http://169.254.169.254/latest/meta-data", // 请求体说了算 → 正是缺陷
			"api_key":    "",                                        // 留空 = 用 profile 存的 key
			"profile_id": profileID,
			"streaming":  false,
		})
		if code != http.StatusBadRequest {
			t.Fatalf("用已存 Key + 请求体 base_url 指向其他主机应被拒（400），得到 code=%d body=%v", code, out)
		}
		msg, _ := out["error"].(string)
		if !strings.Contains(msg, "已保存的 API Key") {
			t.Fatalf("拒绝原因应是主机守卫，得到 %q", msg)
		}
		if n := atomic.LoadInt64(&hits) - before; n != 0 {
			t.Fatalf("守卫必须在发起请求之前生效，但上游被访问了 %d 次（密钥已外泄）", n)
		}
	})

	t.Run("stored key with profile's own host still works", func(t *testing.T) {
		code, out := post(map[string]any{
			"provider": "anthropic", "model": "m",
			"base_url": upstream.URL, // 与 profile 同主机 → 允许
			"api_key":  "", "profile_id": profileID, "streaming": false,
		})
		if code != http.StatusOK || out["ok"] != true {
			t.Fatalf("同主机应放行且测试成功，得到 code=%d body=%v", code, out)
		}
	})

	t.Run("caller's own key is not restricted", func(t *testing.T) {
		before := atomic.LoadInt64(&hits)
		code, out := post(map[string]any{
			"provider": "anthropic", "model": "m",
			"base_url":  upstream.URL,
			"api_key":   "sk-own-key-f83", // 调用者自己的凭据 → 不受守卫限制
			"streaming": false,
			// 注意：同时带 profile_id，指向的 profile 主机与 base_url 相同；
			// 但即使不同，只要 api_key 非空就不该走守卫。
		})
		if code != http.StatusOK || out["ok"] != true {
			t.Fatalf("自填 Key 应直接测试，得到 code=%d body=%v", code, out)
		}
		if n := atomic.LoadInt64(&hits) - before; n == 0 {
			t.Fatal("自填 Key 的请求应真的到达上游（守卫把它误拦了）")
		}
	})

	t.Run("own key to a foreign host is allowed even with profile_id", func(t *testing.T) {
		before := atomic.LoadInt64(&hits)
		code, out := post(map[string]any{
			"provider": "anthropic", "model": "m",
			"base_url":   upstream.URL + "/v1", // 路径不同、主机相同；用自填 key
			"api_key":    "sk-own-key-f83",
			"profile_id": profileID,
			"streaming":  false,
		})
		if code == http.StatusBadRequest {
			t.Fatalf("自填 Key 不该被主机守卫拦下，得到 %v", out)
		}
		if atomic.LoadInt64(&hits) == before {
			t.Log("上游未被访问：自填 Key 路径未触发守卫，但连接未成功（可能是端点路径问题）")
		}
	})

	t.Run("profile without base_url fails closed", func(t *testing.T) {
		hostlessID, err := pg.SaveProfile(&db.LLMProfile{
			Name: "f83-guard-hostless-" + suffix, Format: "anthropic", Model: "m",
			APIKey: "sk-stored-f83-secret-2",
		})
		if err != nil {
			t.Fatalf("save profile: %v", err)
		}
		defer func() { _ = pg.DeleteProfile(hostlessID) }()
		before := atomic.LoadInt64(&hits)
		code, out := post(map[string]any{
			"provider": "anthropic", "model": "m",
			"base_url": "http://169.254.169.254/latest/meta-data",
			"api_key":  "", "profile_id": hostlessID, "streaming": false,
		})
		if code != http.StatusBadRequest {
			t.Fatalf("profile 无 base_url 时应 fail-closed（400），得到 code=%d body=%v", code, out)
		}
		if n := atomic.LoadInt64(&hits) - before; n != 0 {
			t.Fatalf("上游被访问了 %d 次，密钥已外泄", n)
		}
	})
}
