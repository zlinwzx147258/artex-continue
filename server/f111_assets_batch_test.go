package server

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

// F111 · POST /api/assets 批量写入的逐条语义（性能修复的回归护栏）
//
// 背景：insertAssets 原先逐条调用 upsert，每条各自开事务 + 取公司范围咨询锁 +
// 提交，于是 N 条 = N 次串行 fsync，实测 1/10/50/200 条耗时严格线性
// （0.30 / 1.8 / 12.8 / 150.6 s）。修法是把整批收进【一个】事务 + 每条一个
// SAVEPOINT，保留「逐条成功/逐条报错」的对外契约。
//
// 本用例钉住那个契约：中间某条非法时，非法那条进 errors[]，其余每条照常写入
// results[] 且 id 有效。若哪天有人把批处理简化成「整批原子」，这条会红——那
// 正是不能让前端与 R60 悄悄失去逐条语义的原因。

type f111InsertResp struct {
	Results []struct {
		Index int    `json:"index"`
		ID    int64  `json:"id"`
		Type  string `json:"type"`
	} `json:"results"`
	Errors []struct {
		Index int    `json:"index"`
		Error string `json:"error"`
	} `json:"errors"`
}

// f111Post 走真实 handler 发一批资产。
func f111Post(t *testing.T, s *Server, taskID int64, assets []map[string]any) (int, f111InsertResp) {
	t.Helper()
	body, _ := json.Marshal(map[string]any{"task_id": taskID, "assets": assets})
	req := httptest.NewRequest(http.MethodPost, "/api/assets", strings.NewReader(string(body)))
	req.Header.Set("Content-Type", "application/json")
	rec := httptest.NewRecorder()
	s.insertAssets(rec, req)
	var out f111InsertResp
	_ = json.Unmarshal(rec.Body.Bytes(), &out)
	return rec.Code, out
}

// TestF111InsertAssetsKeepsPerItemSemantics 是 F111 的核心回归用例。
func TestF111InsertAssetsKeepsPerItemSemantics(t *testing.T) {
	m, err := NewManager(t.TempDir(), "")
	if err != nil {
		f169DBUnavailable(t, err)
	}
	defer m.Close()
	s := &Server{m: m}

	// 用时间戳生成互不冲突的地址，避免与其它用例/其它包的残留互相影响。
	stamp := time.Now().UnixNano() % 200
	ip := func(i int) string {
		return "10.200." + itoa(int(stamp)) + "." + itoa(i)
	}
	const bad = 2
	assets := []map[string]any{}
	for i := 0; i < 5; i++ {
		if i == bad {
			// 非法 IP：UpsertIP 会在校验阶段返回错误（不产生任何写入）。
			assets = append(assets, map[string]any{"type": "ip", "ip": "not-an-ip-地址"})
			continue
		}
		assets = append(assets, map[string]any{"type": "ip", "ip": ip(i)})
	}

	code, out := f111Post(t, s, 0, assets)
	if code != http.StatusOK {
		t.Fatalf("status=%d out=%+v", code, out)
	}
	// 1) 非法那条只在 errors[] 里
	if len(out.Errors) != 1 || out.Errors[0].Index != bad {
		t.Fatalf("errors 应只有 index=%d 一条，实际 %+v", bad, out.Errors)
	}
	if out.Errors[0].Error == "" {
		t.Fatalf("errors[0].error 不应为空")
	}
	// 2) 其余每条都在 results[] 且 id 有效
	wantIdx := map[int]bool{0: true, 1: true, 3: true, 4: true}
	if len(out.Results) != len(wantIdx) {
		t.Fatalf("results 应有 %d 条，实际 %d（%+v）", len(wantIdx), len(out.Results), out.Results)
	}
	seen := map[int]bool{}
	for _, r := range out.Results {
		if !wantIdx[r.Index] {
			t.Fatalf("results 出现了不该有的 index=%d", r.Index)
		}
		if r.ID <= 0 {
			t.Fatalf("index=%d 的 id 必须为正，实际 %d", r.Index, r.ID)
		}
		if seen[r.Index] {
			t.Fatalf("index=%d 在 results 里重复", r.Index)
		}
		seen[r.Index] = true
	}
	// 3) 失败的条目绝不能出现在 results 里
	for _, r := range out.Results {
		if r.Index == bad {
			t.Fatalf("失败条目 index=%d 不该出现在 results 中", bad)
		}
	}

	// 4) 关键：合法条目必须真的 committed（不是只渲染了响应）。
	//    用 Manager 持有的 *db.DB 直查：AssetStore 不暴露裸 SQL，
	//    而「响应说写成功」与「行真的在库里」是两件事，必须分开验证。
	for i := 0; i < 5; i++ {
		if i == bad {
			continue
		}
		var n int
		if err := m.pg.QueryRow(`SELECT count(*) FROM assets WHERE type='ip' AND ip=$1`, ip(i)).Scan(&n); err != nil {
			t.Fatalf("verify ip %s: %v", ip(i), err)
		}
		if n == 0 {
			t.Fatalf("index=%d 的资产 %s 未落库——逐条语义被破坏（成功条目被整批回滚）", i, ip(i))
		}
	}
	t.Cleanup(func() {
		for i := 0; i < 5; i++ {
			if i == bad {
				continue
			}
			_, _ = m.pg.Exec(`DELETE FROM assets WHERE type='ip' AND ip=$1`, ip(i))
		}
	})
}

// TestF111InsertAssetsKeepsBatchResponseShape 断言响应外壳没被改动：
// 顶层仍是 {results, errors}，且全成功时 errors 为空。
func TestF111InsertAssetsKeepsBatchResponseShape(t *testing.T) {
	m, err := NewManager(t.TempDir(), "")
	if err != nil {
		f169DBUnavailable(t, err)
	}
	defer m.Close()
	s := &Server{m: m}

	stamp := time.Now().UnixNano() % 200
	ip := func(i int) string { return "10.201." + itoa(int(stamp)) + "." + itoa(i) }
	assets := []map[string]any{}
	for i := 1; i <= 3; i++ {
		assets = append(assets, map[string]any{"type": "ip", "ip": ip(i)})
	}
	body, _ := json.Marshal(map[string]any{"task_id": 0, "assets": assets})
	req := httptest.NewRequest(http.MethodPost, "/api/assets", strings.NewReader(string(body)))
	req.Header.Set("Content-Type", "application/json")
	rec := httptest.NewRecorder()
	s.insertAssets(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("status=%d body=%s", rec.Code, rec.Body.String())
	}
	var raw map[string]json.RawMessage
	if err := json.Unmarshal(rec.Body.Bytes(), &raw); err != nil {
		t.Fatalf("响应不是 JSON 对象: %v", err)
	}
	for _, k := range []string{"results", "errors"} {
		if _, ok := raw[k]; !ok {
			t.Fatalf("响应缺少既有字段 %q: %s", k, rec.Body.String())
		}
	}
	var out f111InsertResp
	_ = json.Unmarshal(rec.Body.Bytes(), &out)
	if len(out.Results) != 3 || len(out.Errors) != 0 {
		t.Fatalf("全成功批次应为 3 results / 0 errors，实际 %d / %d", len(out.Results), len(out.Errors))
	}
	t.Cleanup(func() {
		for i := 1; i <= 3; i++ {
			_, _ = m.pg.Exec(`DELETE FROM assets WHERE type='ip' AND ip=$1`, ip(i))
		}
	})
}

// TestF111InsertAssetsUnknownTypeIsPerItem 钉住「未知 type」这条不进库、
// 只进 errors[]，且不打断同批其它条目。
func TestF111InsertAssetsUnknownTypeIsPerItem(t *testing.T) {
	m, err := NewManager(t.TempDir(), "")
	if err != nil {
		f169DBUnavailable(t, err)
	}
	defer m.Close()
	s := &Server{m: m}

	stamp := time.Now().UnixNano() % 200
	good := "10.202." + itoa(int(stamp)) + ".1"
	assets := []map[string]any{
		{"type": "ip", "ip": good},
		{"type": "nonsense", "ip": "10.202.250.250"},
	}
	code, out := f111Post(t, s, 0, assets)
	if code != http.StatusOK {
		t.Fatalf("status=%d out=%+v", code, out)
	}
	if len(out.Errors) != 1 || out.Errors[0].Index != 1 {
		t.Fatalf("errors 应只有 index=1，实际 %+v", out.Errors)
	}
	if !strings.Contains(out.Errors[0].Error, "unknown type") {
		t.Fatalf("错误信息应说明 unknown type，实际 %q", out.Errors[0].Error)
	}
	if len(out.Results) != 1 || out.Results[0].Index != 0 || out.Results[0].ID <= 0 {
		t.Fatalf("合法条目应正常写入，实际 %+v", out.Results)
	}
	t.Cleanup(func() {
		_, _ = m.pg.Exec(`DELETE FROM assets WHERE type='ip' AND ip=$1`, good)
	})
}

// itoa 避免为一处字符串拼接再引入 strconv 到本文件（包内已有 strconv 用例）。
func itoa(n int) string {
	if n == 0 {
		return "0"
	}
	neg := n < 0
	if neg {
		n = -n
	}
	var b []byte
	for n > 0 {
		b = append([]byte{byte('0' + n%10)}, b...)
		n /= 10
	}
	if neg {
		return "-" + string(b)
	}
	return string(b)
}
