package server

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/Autumn-27/artex/db"
)

// =====================================================================
// F124 · D 项：triggers.go 未知 id 的幻影成功 200 + 同一响应写两次
//
// 两条独立缺陷（R62 b1-9/10、b2-4 都报了）：
//
//  1. 幻影成功：triggerOwnerAgent 对 sql.ErrNoRows 返回 (nil,false,nil)，而
//     调用方没有把 found=false 变成 404 —— pgUpdateTrigger 里 `if !found` 分支
//     又能被 reached…… 实测是它被写进了「守卫已拒绝」的分支，而 pgDeleteTrigger
//     直接忽略 found。未知 id 于是走到 `UPDATE/DELETE ... WHERE id=$1`（影响 0 行），
//     返回 200 {"ok":true} / {"deleted":id} —— 一个不存在的触发器被报成改/删成功。
//  2. 双写响应：守卫在查询出错时自己 writeErr(500)，返回 (found, false)，调用方看到
//     `!ok && !found` 再 writeErr(404)：WriteHeader 二次调用被 net/http 忽略（记一条
//     superfluous 日志），但**正文两个 JSON 被拼在一起**，客户端拿到的是
//     `{"error":"..."}{"error":"触发器不存在"}`。
//
// 本文件按 HTTP 契约断言（状态码 + 正文里恰好一个 JSON 对象），修前修后可直接对照。
// =====================================================================

// f124NewTriggerFixture 建一个自定义 agent + 它的一个触发器，返回 trigger id。
func f124NewTriggerFixture(t *testing.T, m *Manager) (agentKey string, triggerID int64) {
	t.Helper()
	stamp := time.Now().UnixNano() % 1_000_000
	agentKey = fmt.Sprintf("f124agent%d", stamp)
	if _, err := m.pg.CreateAgent(agentKey, "F124 触发器宿主", ""); err != nil {
		t.Fatalf("创建自定义 agent 失败: %v", err)
	}
	t.Cleanup(func() { _ = m.pg.DeleteAgent(agentKey) })

	tr, err := m.pg.CreateTrigger(&db.AgentTrigger{
		AgentKey: agentKey, Enabled: true, IntervalSec: 60, IntervalMessage: "f124 fixture",
	})
	if err != nil {
		t.Fatalf("创建触发器失败: %v", err)
	}
	t.Cleanup(func() { _ = m.pg.DeleteTrigger(tr.ID) })
	return agentKey, tr.ID
}

// f124PatchBody 是一个通过 validateTrigger 的合法更新体。
func f124PatchBody() string {
	return `{"enabled":true,"interval_sec":90,"interval_message":"f124 patched"}`
}

// countJSONObjects 数正文里出现了几个 JSON 对象（双写会得到 2）。
func countJSONObjects(s string) int {
	dec := json.NewDecoder(strings.NewReader(s))
	n := 0
	for {
		var v any
		if err := dec.Decode(&v); err != nil {
			return n
		}
		n++
	}
}

func TestF124TriggerUnknownIDIs404SingleWrite(t *testing.T) {
	m, err := NewManager(t.TempDir(), "")
	if err != nil {
		f169DBUnavailable(t, err)
	}
	t.Cleanup(func() { m.Close() })
	s := &Server{m: m}
	_, triggerID := f124NewTriggerFixture(t, m)

	const unknownID = 999999999

	t.Run("更新未知 id", func(t *testing.T) {
		rec := httptest.NewRecorder()
		req := httptest.NewRequest(http.MethodPatch, "/api/triggers/"+strconv.Itoa(unknownID), strings.NewReader(f124PatchBody()))
		req.SetPathValue("id", strconv.Itoa(unknownID))
		s.pgUpdateTrigger(rec, req)
		t.Logf("PATCH 未知 id → status=%d body=%q", rec.Code, rec.Body.String())
		if rec.Code != http.StatusNotFound {
			t.Errorf("未知 id 的更新应 404，得到 %d（幻影成功）body=%s", rec.Code, rec.Body.String())
		}
		if n := countJSONObjects(rec.Body.String()); n != 1 {
			t.Errorf("响应被写 %d 次（应为 1 次）: %s", n, rec.Body.String())
		}
	})

	t.Run("删除未知 id", func(t *testing.T) {
		rec := httptest.NewRecorder()
		req := httptest.NewRequest(http.MethodDelete, "/api/triggers/"+strconv.Itoa(unknownID), nil)
		req.SetPathValue("id", strconv.Itoa(unknownID))
		s.pgDeleteTrigger(rec, req)
		t.Logf("DELETE 未知 id → status=%d body=%q", rec.Code, rec.Body.String())
		if rec.Code != http.StatusNotFound {
			t.Errorf("未知 id 的删除应 404，得到 %d（幻影成功）body=%s", rec.Code, rec.Body.String())
		}
		if n := countJSONObjects(rec.Body.String()); n != 1 {
			t.Errorf("响应被写 %d 次（应为 1 次）: %s", n, rec.Body.String())
		}
	})

	t.Run("存在的 id 仍正常", func(t *testing.T) {
		rec := httptest.NewRecorder()
		req := httptest.NewRequest(http.MethodPatch, "/api/triggers/"+strconv.Itoa(int(triggerID)), strings.NewReader(f124PatchBody()))
		req.SetPathValue("id", strconv.Itoa(int(triggerID)))
		s.pgUpdateTrigger(rec, req)
		if rec.Code != http.StatusOK {
			t.Fatalf("存在的触发器更新应 200，得到 %d body=%s", rec.Code, rec.Body.String())
		}
		var out map[string]any
		if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil {
			t.Fatalf("响应不是 JSON: %v (%s)", err, rec.Body.String())
		}
		if out["ok"] != true {
			t.Fatalf("want ok=true, got %v", out)
		}
		var sec int
		if err := m.pg.QueryRow(`SELECT interval_sec FROM agent_triggers WHERE id=$1`, triggerID).Scan(&sec); err != nil {
			t.Fatal(err)
		}
		if sec != 90 {
			t.Errorf("更新未落库（interval_sec want 90, got %d）", sec)
		}
	})

	t.Run("内置 agent 仍被拒 400 且单写", func(t *testing.T) {
		tr, err := m.pg.CreateTrigger(&db.AgentTrigger{AgentKey: "worker", Enabled: true, IntervalSec: 60, IntervalMessage: "f124 builtin guard"})
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = m.pg.DeleteTrigger(tr.ID) })
		rec := httptest.NewRecorder()
		req := httptest.NewRequest(http.MethodPatch, "/api/triggers/"+strconv.Itoa(int(tr.ID)), strings.NewReader(f124PatchBody()))
		req.SetPathValue("id", strconv.Itoa(int(tr.ID)))
		s.pgUpdateTrigger(rec, req)
		if rec.Code != http.StatusBadRequest {
			t.Fatalf("内置 agent 的触发器应 400，得到 %d body=%s", rec.Code, rec.Body.String())
		}
		if n := countJSONObjects(rec.Body.String()); n != 1 {
			t.Errorf("响应被写 %d 次（应为 1 次）: %s", n, rec.Body.String())
		}
	})
}
