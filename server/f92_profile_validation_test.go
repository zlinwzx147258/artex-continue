package server

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/Autumn-27/artex/db"
)

// TestF92SaveProfileRejectsBadInputWithReadableError 钉住 R52 端到端实测的缺陷：
// POST /api/llm/profiles 不校验 format，缺失或拼错的值直接撞 schema 的
// llm_profiles_format_check，用户拿到的是
//
//	ERROR: new row for relation "llm_profiles" violates check constraint
//	"llm_profiles_format_check" (SQLSTATE 23514)
//
// —— 一个 500，既没说是哪个字段，也没说该填什么。规范说 API 必须自防御：
// 前端（web/src/app/(main)/system/llm/page.tsx 的 save()）虽然只送三个合法值，
// 但 handler 是公开 API，任何客户端都能直接 POST。
//
// 同时钉住 R46 P3 提到的同类问题：model / name / base_url 的形状也必须在这里拦，
// 而不是靠列约束或"反正前端会填"。
//
// 关键断言不只是状态码：**错误文本必须可读**（不得含 SQLSTATE / check constraint
// / relation 等数据库内部措辞），否则"改成 400 但消息还是原文"等于没修。
func TestF92SaveProfileRejectsBadInputWithReadableError(t *testing.T) {
	m, err := NewManager(t.TempDir(), "")
	if err != nil {
		f169DBUnavailable(t, err)
	}
	defer m.Close()
	// 用完整 Server：合法分支会走 invalidateProfileAgents + reapplyActiveProfile，
	// 零值 Server 上这些辅助字段（profMu/provCacheMu/map）虽然也能用，但完整实例
	// 才是线上真实路径（同 f83_testllm_guard_test.go 的做法）。
	td := t.TempDir()
	ctxS, cancelS := context.WithCancel(context.Background())
	s := New(ctxS, m, td, td, td)
	quiesceServerOnCleanup(t, s, cancelS)

	post := func(body map[string]any) (int, string) {
		b, _ := json.Marshal(body)
		req := httptest.NewRequest(http.MethodPost, "/api/llm/profiles", bytes.NewReader(b))
		rec := httptest.NewRecorder()
		s.pgSaveProfile(rec, req)
		var out struct {
			Error string `json:"error"`
			ID    int64  `json:"id"`
		}
		_ = json.Unmarshal(rec.Body.Bytes(), &out)
		if rec.Code == 200 && out.ID > 0 {
			_ = m.pg.DeleteProfile(out.ID)
		}
		return rec.Code, out.Error
	}

	// suffix 让名字带上本轮的纳秒时间戳：上一轮进程被 kill 时 t.Cleanup/defer 没
	// 跑掉的行不会被本用例撞上 llm_profiles_name_key（f83 踩过同一个坑）。
	suffix := fmt.Sprintf("%d", time.Now().UnixNano())
	base := func() map[string]any {
		return map[string]any{
			"name": "f92-" + suffix, "format": "openai", "model": "gpt-4o",
			"base_url": "https://api.example.com/v1",
		}
	}

	cases := []struct {
		name     string
		mutate   func(map[string]any)
		wantWord string // 错误文本里必须出现的关键词（可读的中文说明）
	}{
		{
			name:     "missing format",
			mutate:   func(b map[string]any) { delete(b, "format") },
			wantWord: "format",
		},
		{
			name:     "illegal format",
			mutate:   func(b map[string]any) { b["format"] = "gemini" },
			wantWord: "format",
		},
		{
			name:     "blank format",
			mutate:   func(b map[string]any) { b["format"] = "   " },
			wantWord: "format",
		},
		{
			name:     "missing model",
			mutate:   func(b map[string]any) { delete(b, "model") },
			wantWord: "模型",
		},
		{
			name:     "blank model",
			mutate:   func(b map[string]any) { b["model"] = "  " },
			wantWord: "模型",
		},
		{
			name:     "missing name",
			mutate:   func(b map[string]any) { delete(b, "name") },
			wantWord: "名称",
		},
		{
			name:     "blank name",
			mutate:   func(b map[string]any) { b["name"] = "" },
			wantWord: "名称",
		},
		{
			name:     "base_url without scheme",
			mutate:   func(b map[string]any) { b["base_url"] = "api.example.com/v1" },
			wantWord: "base_url",
		},
		{
			name:     "base_url with non-http scheme",
			mutate:   func(b map[string]any) { b["base_url"] = "file:///etc/passwd" },
			wantWord: "base_url",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			body := base()
			tc.mutate(body)
			code, msg := post(body)
			if code != http.StatusBadRequest {
				t.Fatalf("%s: 期望 400 + 可读错误，实际 code=%d msg=%q", tc.name, code, msg)
			}
			if !strings.Contains(msg, tc.wantWord) {
				t.Errorf("%s: 错误文本应点明字段 %q，实际 %q", tc.name, tc.wantWord, msg)
			}
			// 这是本用例的核心：不允许把数据库内部措辞甩给用户。
			for _, leak := range []string{"SQLSTATE", "check constraint", "relation", "violates", "23514"} {
				if strings.Contains(msg, leak) {
					t.Errorf("%s: 错误文本泄漏了数据库内部措辞 %q: %q", tc.name, leak, msg)
				}
			}
		})
	}

	// 合法输入必须照常成功（行为保持）：format 是三个允许值之一时不得被误拦。
	for _, f := range []string{"openai", "anthropic", "openai-responses"} {
		t.Run("valid format "+f, func(t *testing.T) {
			b := base()
			b["name"] = "f92-ok-" + f + "-" + suffix
			b["format"] = f
			if code, msg := post(b); code != http.StatusOK {
				t.Fatalf("合法 format %q 应保存成功，实际 code=%d msg=%q", f, code, msg)
			}
		})
	}

	// base_url 留空必须继续被接受：llm.NewProvider 会在空值时回落到该格式的公共
	// 端点，且守卫路径依赖「无 base_url 的配置存在」（f83 的 fail-closed 用例）。
	// 把空值也判成非法会是一次行为变更，不在本缺陷范围内。
	t.Run("empty base_url stays accepted", func(t *testing.T) {
		b := base()
		b["name"] = "f92-nobase-" + suffix
		delete(b, "base_url")
		if code, msg := post(b); code != http.StatusOK {
			t.Fatalf("空 base_url 属既有合法用法，不应被拦，实际 code=%d msg=%q", code, msg)
		}
	})

	// 空白字符包裹的合法值应被 trim 后接受：前端已 trim，但直接调 API 的客户端
	// 送 " openai" 若被原样存下，同样会撞 CHECK（那正是本缺陷的形态之一）。
	t.Run("padded values are trimmed", func(t *testing.T) {
		b := base()
		b["name"] = "  f92-pad-" + suffix + "  "
		b["format"] = " openai "
		b["model"] = " gpt-4o "
		if code, msg := post(b); code != http.StatusOK {
			t.Fatalf("带空白的合法值应 trim 后成功，实际 code=%d msg=%q", code, msg)
		}
	})
}

// TestF92ValidateLLMProfileAllowsEverySchemaFormat 是上一条的纯函数对照：允许集合
// 必须与 schema.sql 的 llm_profiles_format_check 逐字一致。多一个会让非法值漏到
// CHECK 上（回到 500），少一个会把合法配置拦在门外。
func TestF92ValidateLLMProfileAllowsEverySchemaFormat(t *testing.T) {
	const schemaCheckValues = "openai,anthropic,openai-responses" // db/schema.sql:511-513
	if got := strings.Join(llmProfileFormats, ","); got != schemaCheckValues {
		t.Fatalf("format 允许集合与 schema CHECK 不一致: got %q want %q", got, schemaCheckValues)
	}
	for _, f := range llmProfileFormats {
		p := &db.LLMProfile{Name: "n", Format: f, Model: "m"}
		if bad := validateLLMProfile(p); bad != "" {
			t.Errorf("format %q 应被接受，却报了 %q", f, bad)
		}
	}
	// 大小写必须敏感：DB 的 CHECK 是区分大小写的，接受 "OpenAI" 会放过一个必然撞
	// CHECK 的值（handler 会先通过校验、再拿到 500）。
	p := &db.LLMProfile{Name: "n", Format: "OpenAI", Model: "m"}
	if bad := validateLLMProfile(p); bad == "" {
		t.Error("format \"OpenAI\" 与 schema CHECK 不匹配（CHECK 区分大小写），应被拒绝")
	}
	// 不该顺带改掉其它字段。
	orig := &db.LLMProfile{Name: " n ", Format: "openai", Model: " m ", BaseURL: " https://h/v1 "}
	if bad := validateLLMProfile(orig); bad != "" {
		t.Fatalf("合法输入不该报错: %q", bad)
	}
	if orig.Format != "openai" || orig.Name != "n" || orig.Model != "m" || orig.BaseURL != "https://h/v1" {
		t.Fatalf("校验应只做 trim，实际 name=%q format=%q model=%q base_url=%q",
			orig.Name, orig.Format, orig.Model, orig.BaseURL)
	}
}
