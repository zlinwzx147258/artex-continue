package selfupdate

import (
	"strings"
	"testing"
)

// humanSize 的单位表只有 K/M/G/T，但循环里的 exp 会随 n 继续增长：
// n >= 1024^5（1 PiB）时 exp 达到 4，"KMGT"[exp] 直接越界 panic。
// asset.Size 是服务端 JSON 提供的值，且在渲染进度时**先于**任何校验被使用，
// 所以这条崩溃路径必须在函数内部兜住——而不是靠「真实发布包不会这么大」。
//
// 修复前：humanSize(1<<50) panic: runtime error: index out of range [4] with length 4
// 修复后：返回夹在最大单位上的标签（数值仍然正确表达该量级）。
func TestHumanSizeDoesNotPanicBeyondTable(t *testing.T) {
	cases := []int64{
		1 << 40, // 1 TiB — 表内最后一档
		1 << 50, // 1 PiB — 修复前 exp=4 越界
		1 << 60, // 1 EiB
		1<<62 - 1,
	}
	for _, n := range cases {
		got := humanSize(n) // 修复前这里 panic
		if got == "" {
			t.Fatalf("humanSize(%d) returned empty", n)
		}
		if !strings.HasSuffix(got, "B") {
			t.Fatalf("humanSize(%d) = %q, want a B-suffixed label", n, got)
		}
	}
}

// 表内取值的既有行为必须保持不变（夹取只影响越界那一档）。
func TestHumanSizeTableValuesUnchanged(t *testing.T) {
	cases := map[int64]string{
		0:         "0 B",
		1023:      "1023 B",
		1024:      "1.0 KB",
		1024 * 30: "30.0 KB",
		1 << 20:   "1.0 MB",
		1 << 30:   "1.0 GB",
		1 << 40:   "1.0 TB",
	}
	for n, want := range cases {
		if got := humanSize(n); got != want {
			t.Fatalf("humanSize(%d) = %q, want %q", n, got, want)
		}
	}
}
