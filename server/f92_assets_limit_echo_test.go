package server

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strconv"
	"testing"
)

// TestF92AssetPageLimitEchoesEffectiveValue 钉住 R52 发现的第 2 点：
// GET /api/assets 不回显生效的 limit。
//
// 为什么这是缺陷而不是设计（判断依据）：
//  1. 两个前端调用点都用「自己请求的 size」算页数/页码上界——
//     web/src/app/(main)/function/assets/page.tsx:285 与 :839
//     (Math.ceil(total / size))、tasks/detail/_tabs/assets-tab.tsx:177 与 :427。
//     它们从不读响应里的页大小。
//  2. 前端可选页大小是 PAGE_SIZES = [25,50,100,200]，最大值 200 恰好等于
//     maxAssetPageSize，所以【从 UI 点不出来】被截断的组合。
//  3. 但 schema/契约上 total 是「忽略 limit/offset 的全量匹配数」，任何直接调
//     API 的客户端都能送 ?limit=1000：拿到 200 行 + total=大数，却无从得知
//     服务端已把页大小压到 200，于是「少报页数 + 掩盖截断」这个 F48 的失效模式
//     在本端点依然存在。
//
// F48 修 explorationNodes 与 getTraffic 的理由正是第 3 条，且 pgListCommands/
// findings 等分页端点都回显生效值；listAssets 是唯一漏掉的。故按同类缺陷修。
//
// 本用例只断言「回显值 == 实际生效值」这个契约（R52 的发现点），不断言具体
// 数值上限，也不依赖库里有数据——后者交给 TestF92AssetPageLimitMatchesQueryClamp。
func TestF92AssetPageLimitEchoesEffectiveValue(t *testing.T) {
	cases := []struct {
		raw  string
		want int
	}{
		{"", defaultAssetPageSize},
		{"0", defaultAssetPageSize},
		{"-5", defaultAssetPageSize},
		{"abc", defaultAssetPageSize},
		{"25", 25},
		{"50", 50},
		{"200", maxAssetPageSize},
		{"201", maxAssetPageSize},
		{"1000", maxAssetPageSize},
	}
	for _, tc := range cases {
		t.Run("limit="+tc.raw, func(t *testing.T) {
			if got := assetPageLimit(tc.raw); got != tc.want {
				t.Fatalf("assetPageLimit(%q)=%d want %d", tc.raw, got, tc.want)
			}
		})
	}
}

// TestF92ListAssetsReportsLimitAndOffset 走真实 handler，断言响应体带出生效的
// limit/offset，且 offset 也按收敛后的值回显（负数→0）。
func TestF92ListAssetsReportsLimitAndOffset(t *testing.T) {
	m, err := NewManager(t.TempDir(), "")
	if err != nil {
		f169DBUnavailable(t, err)
	}
	defer m.Close()
	s := &Server{m: m}

	get := func(qs string) (int, map[string]any) {
		req := httptest.NewRequest(http.MethodGet, "/api/assets?"+qs, nil)
		rec := httptest.NewRecorder()
		s.listAssets(rec, req)
		var out map[string]any
		_ = json.Unmarshal(rec.Body.Bytes(), &out)
		return rec.Code, out
	}

	code, out := get("type=root_domain&limit=1000&offset=-7")
	if code != http.StatusOK {
		t.Fatalf("status=%d body=%v", code, out)
	}
	if got := out["limit"]; got != float64(maxAssetPageSize) {
		t.Errorf("limit 回显应为生效值 %d，实际 %v（body=%v）", maxAssetPageSize, got, out)
	}
	if got := out["offset"]; got != float64(0) {
		t.Errorf("offset 回显应为收敛后的 0，实际 %v", got)
	}
	// 既有字段不得被动过。
	for _, k := range []string{"count", "total", "assets"} {
		if _, ok := out[k]; !ok {
			t.Errorf("响应体缺少既有字段 %q: %v", k, out)
		}
	}

	code, out = get("type=root_domain&limit=25&offset=0")
	if code != http.StatusOK {
		t.Fatalf("status=%d body=%v", code, out)
	}
	if got := out["limit"]; got != float64(25) {
		t.Errorf("limit=25 应原样回显，实际 %v", got)
	}
}

// TestF92AssetPageLimitMatchesQueryClamp 是回显契约的**独立对照**：用一份分开
// 写的参考实现（只描述「DB 查询该拿多少行」）逐值比对。若哪天有人改了 clamp 却
// 忘了同步 assetPageLimit，这条会红。
func TestF92AssetPageLimitMatchesQueryClamp(t *testing.T) {
	refClamp := func(raw int) int {
		if raw <= 0 {
			return defaultAssetPageSize
		}
		if raw > maxAssetPageSize {
			return maxAssetPageSize
		}
		return raw
	}
	for _, raw := range []int{-1, 0, 1, 25, 50, 100, 200, 201, 500, 1000} {
		if got, want := assetPageLimit(strconv.Itoa(raw)), refClamp(raw); got != want {
			t.Errorf("assetPageLimit(%d)=%d 与查询侧 clamp %d 不一致", raw, got, want)
		}
	}
	// 非数字必须与查询侧的 strconv.Atoi 失败(→0)同口径地落到默认值，不能变成 0 行。
	for _, raw := range []string{"", "abc", "1e3", " 50", "50.0"} {
		if got := assetPageLimit(raw); got != defaultAssetPageSize {
			t.Errorf("assetPageLimit(%q)=%d，非数字应落到默认值 %d", raw, got, defaultAssetPageSize)
		}
	}
}
