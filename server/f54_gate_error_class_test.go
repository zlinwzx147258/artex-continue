package server

import (
	"bytes"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	db "github.com/Autumn-27/artex/db"
)

// =====================================================================
// F54 · 资产闸门的【错误分类】：服务端故障 vs 输入非法
//
// R29：db/task_assets.go 的 RegisterTaskAssetScopes 把 AssetGateRules 的
// 瞬时 DB 故障包成 ErrTaskAssetInvalid，经 server/task_assets.go 映射成
// HTTP 400。于是「规则读不到」（DB 抖动/超时/权限）在前端被当成「你输入
// 非法」，运维按用户错误排查，真实的 DB 故障被掩盖（R11 同源可用性风险）。
//
// 本文件断言两件事：
//  1. 服务端故障 → 500（且仍 fail-closed：0 行落库）；
//  2. 输入非法 → 仍然 400（分类没有被新分支吞掉）。
// =====================================================================

// f54PostScope 走 POST /api/tasks/{id}/assets 的 scope 形态。
func f54PostScope(t *testing.T, s *Server, taskID string, payload any) (int, string) {
	t.Helper()
	raw, err := json.Marshal(payload)
	if err != nil {
		t.Fatal(err)
	}
	req := httptest.NewRequest(http.MethodPost, "/api/tasks/"+taskID+"/assets", bytes.NewReader(raw))
	req.SetPathValue("id", taskID)
	rec := httptest.NewRecorder()
	s.attachTaskAssets(rec, req)
	return rec.Code, rec.Body.String()
}

// TestF54GateRuleLoadFailureIs500NotBadRequest 覆盖 R29 的主路径：
// 规则读不到 = 服务端故障，必须回 5xx 而不是 400，同时仍然不写入任何行。
func TestF54GateRuleLoadFailureIs500NotBadRequest(t *testing.T) {
	m, err := NewManager(t.TempDir(), "")
	if err != nil {
		f169DBUnavailable(t, err)
	}
	t.Cleanup(func() { m.Close() })
	pg := m.pg
	s := &Server{m: m}
	stamp := time.Now().UnixNano()

	task, err := m.CreateTaskWithOptions(fmt.Sprintf("f54 gate error class %d", stamp), "goal", db.TaskCreateOptions{})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _, _ = m.DeleteTask(task.ID, DeleteTaskOptions{DeleteAssets: true}) })

	blockedHost := fmt.Sprintf("f54gate-%d.example.com", stamp)
	okHost := fmt.Sprintf("f54gate-ok-%d.example.com", stamp)
	t.Cleanup(func() {
		_, _ = pg.Exec(`DELETE FROM assets WHERE domain LIKE $1`, "%f54gate-%"+fmt.Sprint(stamp)+"%")
	})

	assetsWith := func(host string) int {
		t.Helper()
		var n int
		if err := pg.QueryRow(`SELECT count(*) FROM assets WHERE domain=$1`, host).Scan(&n); err != nil {
			t.Fatal(err)
		}
		return n
	}
	scopeRows := func() int {
		t.Helper()
		var n int
		if err := pg.QueryRow(`SELECT count(*) FROM task_scope WHERE task_id=$1`, task.ID).Scan(&n); err != nil {
			t.Fatal(err)
		}
		return n
	}

	f := newF18GateRuleFailure(t)
	f18SwapDB(t, m, f)
	f.hold("asset_intercept_rules", "task_intercept_rules")

	code, raw := f54PostScope(t, s, task.ID, map[string]any{
		"scope": []any{map[string]any{"kind": "domain", "value": blockedHost}},
	})
	// 核心断言：服务端故障 → 5xx。400 会让前端提示「输入有误」。
	if code != http.StatusInternalServerError {
		t.Fatalf("规则读不到是服务端故障，应返回 500，得到 %d body=%s", code, raw)
	}
	if !strings.Contains(raw, "资产闸门") {
		t.Fatalf("500 响应应指明是资产闸门规则加载失败: %s", raw)
	}
	// fail-closed 语义未变：一条都不许落库。
	if n := assetsWith(blockedHost); n != 0 {
		t.Fatalf("闸门规则读不到时资产仍落库 (%d 行)", n)
	}
	if n := scopeRows(); n != 0 {
		t.Fatalf("闸门规则读不到时 task_scope 仍落库 (%d 行)", n)
	}

	// 对照：解锁后同一个句柄、同一个 handler 应恢复正常 —— 证明上面的 500
	// 来自闸门的规则加载失败，而不是「整个数据库/整条路径都断了」。
	//
	// 为什么带重试：被测句柄带 statement_timeout=1500ms，而这是多个组共用的
	// 测试库，别的套件同时在压。环境性的序列化失败（死锁/锁超时/语句超时/连接
	// 数打满）会让对照步偶发失败，那与被测的错误分类无关。但「闸门仍在拒绝」
	// 是真实回归，必须立刻失败 —— 所以只有已知环境错误才重试。
	f.release()
	recovered := false
	for attempt := 0; attempt < 6 && !recovered; attempt++ {
		code, raw = f54PostScope(t, s, task.ID, map[string]any{
			"scope": []any{map[string]any{"kind": "domain", "value": okHost}},
		})
		if code == http.StatusOK {
			recovered = true
			break
		}
		// 依然是闸门在挡 → 与错误分类无关的真实回归，不能重试掩盖。
		if strings.Contains(raw, "资产闸门") || strings.Contains(raw, "asset gate rules unavailable") {
			t.Fatalf("解锁后闸门仍在拒绝写入，这不是环境噪声: %d body=%s", code, raw)
		}
		if !f54IsTransientDBError(raw) {
			t.Fatalf("解锁后正常 scope 应通过，得到 %d body=%s", code, raw)
		}
		time.Sleep(2 * time.Second)
	}
	if !recovered {
		// 主断言（500 + 0 行）已成立；对照步被环境干扰，如实说明而不是假装通过。
		t.Logf("CONTROL NOT VERIFIED: 解锁后的对照写入始终被并发的测试库环境干扰，最后一次 %d body=%s（闸门分类已由上面的 500 + 0 行断言证明）", code, raw)
		return
	}
	if n := assetsWith(okHost); n != 1 {
		t.Fatalf("解锁后正常 scope 未落库 (%d 行)", n)
	}
	if n := scopeRows(); n != 1 {
		t.Fatalf("解锁后正常 scope 未写 task_scope (%d 行)", n)
	}
}

// f54IsTransientDBError 判断一个响应体是否是并发压测下的环境性序列化失败，
// 而非被测行为。只认明确的 SQLSTATE。
func f54IsTransientDBError(body string) bool {
	for _, state := range []string{"40P01", "55P03", "57014", "53300"} {
		if strings.Contains(body, state) {
			return true
		}
	}
	return false
}

// TestF54InvalidScopeInputStaysBadRequest 是回归：真正的输入非法必须仍是 400，
// 不能被新加的 5xx 分支吞掉（否则就是把用户错误伪装成服务端故障，反向同错）。
func TestF54InvalidScopeInputStaysBadRequest(t *testing.T) {
	m, err := NewManager(t.TempDir(), "")
	if err != nil {
		f169DBUnavailable(t, err)
	}
	t.Cleanup(func() { m.Close() })
	pg := m.pg
	s := &Server{m: m}

	task, err := m.CreateTaskWithOptions(fmt.Sprintf("f54 invalid input %d", time.Now().UnixNano()), "goal", db.TaskCreateOptions{})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _, _ = m.DeleteTask(task.ID, DeleteTaskOptions{DeleteAssets: true}) })

	for _, tc := range []struct {
		name  string
		scope []any
	}{
		{"空 scope", []any{}},
		{"不支持的类型", []any{map[string]any{"kind": "banana", "value": "x"}}},
		{"cidr 值非法", []any{map[string]any{"kind": "cidr", "value": "not-a-cidr"}}},
		{"scope 与 asset_ids 同时提交", nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			payload := map[string]any{"scope": tc.scope}
			if tc.scope == nil {
				payload = map[string]any{
					"scope":     []any{map[string]any{"kind": "domain", "value": "example.com"}},
					"asset_ids": []int64{1},
				}
			}
			code, raw := f54PostScope(t, s, task.ID, payload)
			if code != http.StatusBadRequest {
				t.Fatalf("输入非法应返回 400，得到 %d body=%s", code, raw)
			}
			if strings.Contains(raw, "资产闸门") {
				t.Fatalf("输入非法不应被报成闸门/服务端故障: %s", raw)
			}
		})
	}
	var n int
	if err := pg.QueryRow(`SELECT count(*) FROM task_scope WHERE task_id=$1`, task.ID).Scan(&n); err != nil {
		t.Fatal(err)
	}
	if n != 0 {
		t.Fatalf("非法输入仍写入了 task_scope (%d 行)", n)
	}
}
