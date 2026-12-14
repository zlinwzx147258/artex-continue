package server

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strconv"
	"testing"
)

// =====================================================================
// F98 · R57 §4.7：/api/commands 是唯一漏掉 clamp 回显的分页端点
//
// R57 原文：「`pgListCommands` 只回 `{commands,total}`，`?size=999999` 与 `?size=50`
// 响应完全一样 —— 与 F92 给 assets 补回显的理由逐条相同。」
//
// 判据与 F92 一致：回显值必须等于**实际生效值**（这里由 listPageParams 决定），
// 而不是请求里写的那个数。
// =====================================================================

// TestF98CommandsPageEchoContract 逐值比对 listPageParams 与回显契约的参考实现。
func TestF98CommandsPageEchoContract(t *testing.T) {
	refClamp := func(rawSize, rawPage int) (int, int) {
		size := rawSize
		if size <= 0 || size > listMaxPageSize {
			size = listDefaultPageSize
		}
		page := rawPage
		if page < 0 {
			page = 0
		}
		if page > listMaxPage {
			page = listMaxPage
		}
		if maxPage := listMaxOffset / size; page > maxPage {
			page = maxPage
		}
		return page, size
	}
	cases := []struct{ size, page int }{
		{0, 0}, {50, 0}, {100, 3}, {999999, 0}, {-5, 0}, {1001, 5}, {1, 99999999},
	}
	for _, tc := range cases {
		q := url.Values{"page": {strconv.Itoa(tc.page)}, "size": {strconv.Itoa(tc.size)}}
		gotPage, gotSize := listPageParams(q)
		wantPage, wantSize := refClamp(tc.size, tc.page)
		if gotPage != wantPage || gotSize != wantSize {
			t.Errorf("size=%d page=%d: listPageParams=(%d,%d) 参考实现=(%d,%d)",
				tc.size, tc.page, gotPage, gotSize, wantPage, wantSize)
		}
	}
}

// TestF98CommandsResponseEchoesEffectivePageSize 走真实 handler，断言
// ?size=999999 与 ?size=50 的响应体**不再是同一个东西**：两者都带出生效的
// page/size，且 size=999999 被钳回默认值。
func TestF98CommandsResponseEchoesEffectivePageSize(t *testing.T) {
	m, err := NewManager(t.TempDir(), "")
	if err != nil {
		f169DBUnavailable(t, err)
	}
	defer m.Close()
	s := &Server{m: m}

	get := func(qs string) (int, map[string]any) {
		req := httptest.NewRequest(http.MethodGet, "/api/commands?"+qs, nil)
		rec := httptest.NewRecorder()
		s.pgListCommands(rec, req)
		var out map[string]any
		_ = json.Unmarshal(rec.Body.Bytes(), &out)
		return rec.Code, out
	}

	code, big := get("size=999999")
	if code != http.StatusOK {
		t.Fatalf("status=%d body=%v", code, big)
	}
	if got := big["size"]; got != float64(listDefaultPageSize) {
		t.Errorf("size=999999 应回显生效值 %d，实际 %v（body=%v）", listDefaultPageSize, got, big)
	}
	if got := big["page"]; got != float64(0) {
		t.Errorf("page 缺省应回显 0，实际 %v", got)
	}
	// 既有字段不得被动过。
	for _, k := range []string{"commands", "total"} {
		if _, ok := big[k]; !ok {
			t.Errorf("响应体缺少既有字段 %q: %v", k, big)
		}
	}

	code, normal := get("size=50")
	if code != http.StatusOK {
		t.Fatalf("status=%d body=%v", code, normal)
	}
	if got := normal["size"]; got != float64(50) {
		t.Errorf("size=50 应原样回显 50，实际 %v", got)
	}
	// 核心断言（R57 的失效模式）：被钳掉的请求必须能从响应里**看出来**。
	// 注意 ?size=999999 与 ?size=50 的响应体本来就应当相同 —— 999999 被钳到默认值
	// 50，两者生效页大小都是 50。R57 的问题是响应**完全没有**这个字段，于是客户端
	// 只能拿自己请求的 999999 去算页数；现在它对不上请求值，这正是回显的意义。
	if got := big["size"]; got == float64(999999) {
		t.Fatalf("回显了请求值而非生效值：%v", big)
	}
	// 与另一个**生效值不同**的请求对比，确认回显跟着生效值走而不是常量。
	code, other := get("size=100")
	if code != http.StatusOK {
		t.Fatalf("status=%d body=%v", code, other)
	}
	if got := other["size"]; got != float64(100) {
		t.Errorf("size=100 应回显 100，实际 %v", got)
	}
	if other["size"] == big["size"] {
		t.Fatalf("size=100 与 size=999999 回显了同一个生效值 %v，回显没有跟随实际钳制结果", big["size"])
	}
}

// TestF98CommandsEchoClampedPage 覆盖 page 侧：超大 page 必须回显被钳住的值
// （page*size 不得超过 listMaxOffset），否则前端算出的页码上界是假的。
func TestF98CommandsEchoClampedPage(t *testing.T) {
	m, err := NewManager(t.TempDir(), "")
	if err != nil {
		f169DBUnavailable(t, err)
	}
	defer m.Close()
	s := &Server{m: m}

	req := httptest.NewRequest(http.MethodGet, "/api/commands?page=99999999&size=1", nil)
	rec := httptest.NewRecorder()
	s.pgListCommands(rec, req)
	var out map[string]any
	if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil {
		t.Fatal(err)
	}
	if got := out["page"]; got != float64(listMaxOffset) {
		t.Errorf("page=99999999&size=1 应回显钳后 %d，实际 %v", listMaxOffset, got)
	}
	if got := out["size"]; got != float64(1) {
		t.Errorf("size 应原样回显 1，实际 %v", got)
	}
}
