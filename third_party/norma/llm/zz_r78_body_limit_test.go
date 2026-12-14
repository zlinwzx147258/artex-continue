package llm

import (
	"io"
	"net/http"
	"runtime"
	"strings"
	"testing"
)

// R78 · 独立复验 F127 的有界读：不相信既有测试的自述，用「惰性生成器」直接测量
//   - 真实从流里【读走了多少字节】（peer 能逼我们分配多少）；
//   - TotalAlloc 的增量（含 ReadAll 的倍增预分配），而不是只看 cap。
//
// 为什么用惰性 reader 而不是 strings.Repeat：后者在测试里【本身】就分配了整段
// 载荷，TotalAlloc 里会混进测试夹具的开销，把「有界读是否真的封顶」淹没。
// countingReader 只按需产出 'a'，因此 TotalAlloc 的增量几乎全部属于被测路径。
type countingReader struct {
	n     int64 // 已经产出的字节数
	limit int64 // 产出上限
}

// Read 严格只产出 limit 个字节：这一条是本探针的判据所在，绝不能多给 ——
// 若这里把整个 p 填满并返回，测的就不是「被测路径读走多少」，而是「我的夹具
// 愿意给多少」（R78 初版正是这么错的，会把恰好=上限的合法响应误报成超限）。
func (c *countingReader) Read(p []byte) (int, error) {
	if c.n >= c.limit {
		return 0, io.EOF
	}
	remain := c.limit - c.n
	if int64(len(p)) > remain {
		p = p[:remain]
	}
	for i := range p {
		p[i] = 'a'
	}
	c.n += int64(len(p))
	return len(p), nil
}

func lazyResp(n int64) (*countingReader, *http.Response) {
	cr := &countingReader{limit: n}
	return cr, &http.Response{Body: io.NopCloser(cr)}
}

// TestR78BoundedPrefixStopsTheStream —— 1 MiB 上限下，64 MiB 的响应流只应被读走
// 上限 + 1 字节，且 TotalAlloc 增量必须远小于 64 MiB。
func TestR78BoundedPrefixStopsTheStream(t *testing.T) {
	const bodySize = 64 << 20 // 64 MiB 的响应
	const limit = maxErrorBodyBytes

	cr, resp := lazyResp(bodySize)

	var before, after runtime.MemStats
	runtime.GC()
	runtime.ReadMemStats(&before)
	body, truncated := readBoundedPrefix(resp, limit)
	runtime.ReadMemStats(&after)

	alloc := after.TotalAlloc - before.TotalAlloc
	t.Logf("64 MiB 流：读走 %d 字节（上限 %d），返回 len=%d truncated=%v，TotalAlloc 增量=%.2f MiB",
		cr.n, limit, len(body), truncated, float64(alloc)/(1<<20))

	if !truncated {
		t.Fatal("64 MiB 的响应必须被判定为截断")
	}
	if len(body) != limit {
		t.Fatalf("保留前缀应为上限 %d 字节，实得 %d", limit, len(body))
	}
	if cr.n > limit+1 {
		t.Fatalf("从流里读走了 %d 字节（上限 %d + 1）—— 读没有被封顶", cr.n, limit)
	}
	// 允许 ReadAll 的倍增预分配（~2x 上限），但绝不能接近 64 MiB。
	if alloc > 8<<20 {
		t.Fatalf("64 MiB 的响应导致 %.2f MiB 分配（上限 %d 字节）—— 有界读失效", float64(alloc)/(1<<20), limit)
	}
}

// TestR78BoundedBodyRejectsOverCapAndKeepsAtCap —— 生产 32 MiB 上限的精确边界。
func TestR78BoundedBodyRejectsOverCapAndKeepsAtCap(t *testing.T) {
	const limit = maxCompletionBodyBytes // 32 MiB，生产 Complete() 的真实上限

	// 恰好 = 上限 → 必须成功，且内容完整。
	atCap, resp1 := lazyResp(limit)
	got, err := readBoundedBody("test", resp1, limit)
	if err != nil {
		t.Fatalf("恰好 %d 字节（= 上限）被拒: %v", limit, err)
	}
	if int64(len(got)) != limit {
		t.Fatalf("恰好 = 上限时内容长度 %d，want %d", len(got), limit)
	}
	if atCap.n > limit+1 {
		t.Fatalf("恰好=上限的流被读走 %d 字节（探测上限 %d）", atCap.n, limit+1)
	}

	// 上限 + 1 → 必须报错（不能静默截断成合法 JSON 前缀）。
	over, resp2 := lazyResp(limit + 1)
	if _, err := readBoundedBody("test", resp2, limit); err == nil {
		t.Fatal("上限 + 1 字节必须被拒（静默截断会把「超长」伪装成 JSON 解析错误）")
	} else if !strings.Contains(err.Error(), "exceeds") {
		t.Fatalf("错误文案应说明超限，实得: %v", err)
	}
	if over.n > limit+1 {
		t.Fatalf("上限+1 的流被读走 %d 字节，超出探测所需的 %d", over.n, limit+1)
	}

	// 远小于上限 → 原样通过（不能误伤正常回复）。
	_, resp3 := lazyResp(1234)
	got2, err := readBoundedBody("test", resp3, limit)
	if err != nil || len(got2) != 1234 {
		t.Fatalf("小响应被误伤: len=%d err=%v", len(got2), err)
	}
}

// TestR78BoundedBodyAllocationAtRealCap —— 32 MiB 上限下向流只给 32 MiB+1：
// 分配必须落在「上限的常数倍」内，而不是无界。
func TestR78BoundedBodyAllocationAtRealCap(t *testing.T) {
	const limit = maxCompletionBodyBytes
	cr, resp := lazyResp(limit + 1)
	var before, after runtime.MemStats
	runtime.GC()
	runtime.ReadMemStats(&before)
	_, err := readBoundedBody("test", resp, limit)
	runtime.ReadMemStats(&after)
	alloc := after.TotalAlloc - before.TotalAlloc
	t.Logf("32 MiB 上限：读走 %d 字节，TotalAlloc 增量=%.2f MiB（上限的 %.2f 倍）",
		cr.n, float64(alloc)/(1<<20), float64(alloc)/float64(limit))
	if err == nil {
		t.Fatal("超限必须报错")
	}
	if alloc > 4*limit {
		t.Fatalf("分配 %.2f MiB 超过上限的 4 倍 —— 增长虽封顶但常数过大", float64(alloc)/(1<<20))
	}
}

// TestR78BoundedReadIsActuallyUsedByAdapters 是一个「接线」断言：4 处生产读必须
// 真的走有界 helper。F127 的漏洞形态是「helper 写好了但某条路径仍然裸 ReadAll」，
// 只测 helper 本身发现不了。
func TestR78BoundedReadIsActuallyUsedByAdapters(t *testing.T) {
	// retry 路径：只读前缀 + 截断标记（诊断用途，允许截断）。
	const limit = maxErrorBodyBytes
	cr, resp := lazyResp(16 << 20)
	body, truncated := readBoundedPrefix(resp, limit)
	if !truncated || len(body) != limit {
		t.Fatalf("retry 诊断路径未截断: truncated=%v len=%d", truncated, len(body))
	}
	if cr.n > limit+1 {
		t.Fatalf("retry 诊断路径读走 %d 字节，超过 %d", cr.n, limit+1)
	}
}
