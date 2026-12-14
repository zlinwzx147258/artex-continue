package tool

import (
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"github.com/Autumn-27/norma/llm"
)

// F137 · 红/绿：把「单图上限」提前到读之前（R78 §2-③）。
//
// R78 实测的事实：runRead 先 os.ReadFile 整文件、之后才在 readImageResult 里比对
// MaxImageBytes，所以 40 MiB 的图会分配 40.07 MiB —— 分配发生在「判定超限」之前；
// 上传通道上限 128 MiB，这条路径的真实放大面由此决定，而不是 5 MiB。
//
// 本文件做两件事：
//  1. 在【同一个测试里】并排测「旧行为(整读)」与「新行为(闸门)」的 TotalAlloc，
//     不依赖 git 回退代码就能给出红/绿数字。RED 臂就是旧实现的那一行 os.ReadFile。
//  2. 钉住行为不变：超限图仍报同样的错误、合法小图仍能读、**超限的文本文件不能被
//     误拒**（闸门先嗅探文件头再按大小拒绝，正是为了这个）。

// allocFor 测量 fn 期间的 TotalAlloc 增量（MiB）。调用前先 GC 并允许调用方把
// 大对象释放掉，避免上一臂的活对象污染下一臂的计量。
func allocFor(fn func()) float64 {
	var before, after runtime.MemStats
	runtime.GC()
	runtime.ReadMemStats(&before)
	fn()
	runtime.ReadMemStats(&after)
	return float64(after.TotalAlloc-before.TotalAlloc) / (1 << 20)
}

// writeHugePNG 写一个「合法 PNG 头 + 填充到 size」的夹具。用 Truncate 而不是
// 在内存里拼一个 40 MiB 的切片，避免夹具本身污染后面的计量。
func writeHugePNG(t *testing.T, size int64) (dir, name string) {
	t.Helper()
	dir = t.TempDir()
	name = "huge.png"
	f, err := os.Create(filepath.Join(dir, name))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.Write(tinyPNG(t)); err != nil {
		t.Fatal(err)
	}
	if err := f.Truncate(size); err != nil {
		t.Fatal(err)
	}
	if err := f.Close(); err != nil {
		t.Fatal(err)
	}
	if fi, err := os.Stat(filepath.Join(dir, name)); err != nil || fi.Size() != size {
		t.Fatalf("夹具大小 %v err=%v, want %d", fi, err, size)
	}
	return dir, name
}

// TestF137OversizeReadIsRefusedBeforeTheRead 是红/绿主体。
func TestF137OversizeReadIsRefusedBeforeTheRead(t *testing.T) {
	const size = 40 << 20 // 40 MiB，8× 于 MaxImageBytes
	dir, name := writeHugePNG(t, size)
	full := filepath.Join(dir, name)

	// GREEN：修好之后的工具路径（先 Stat + 嗅探文件头，再拒绝）。
	var res Result
	green := allocFor(func() {
		res = run(t, NewRead(), dir, map[string]any{"file_path": name})
	})

	// RED：旧实现的真实代价——同一份文件上的那次 os.ReadFile。读完立刻放开，
	// 让它是本函数里唯一的大活对象。
	var red float64
	red = allocFor(func() {
		data, err := os.ReadFile(full)
		if err != nil {
			t.Fatal(err)
		}
		if len(data) != size {
			t.Fatalf("整读长度 %d, want %d", len(data), size)
		}
		runtime.KeepAlive(data)
	})

	t.Logf("40 MiB 图（单图上限 %d MiB）: RED(整读)=%.2f MiB  GREEN(闸门)=%.2f MiB  首段文本=%q",
		llm.MaxImageBytes>>20, red, green, head(res.Flatten(), 140))

	if red < 30 {
		t.Fatalf("RED 臂没有真的整读文件（%.2f MiB）—— 计量或夹具失效", red)
	}
	if green > 1 {
		t.Errorf("GREEN 臂仍分配了 %.2f MiB —— 闸门没有挡住读取（want < 1 MiB）", green)
	}
	if green > red/10 {
		t.Errorf("GREEN(%.2f MiB) 未显著低于 RED(%.2f MiB)", green, red)
	}
}

// TestF137OversizeImageStillReportsTheSameRefusal 钉住行为不变：超限图仍然是
// 「error 结果 + 同样的文案」，只是文案里的字节数来自 Stat 而不是 len(data)。
func TestF137OversizeImageStillReportsTheSameRefusal(t *testing.T) {
	const size = 40 << 20
	dir, name := writeHugePNG(t, size)

	res := run(t, NewRead(), dir, map[string]any{"file_path": name})
	got := res.Flatten()
	if _, ok := imageBlockOf(res); ok {
		t.Fatal("超限图被当成 image block 返回了")
	}
	if !res.IsError {
		t.Fatalf("超限图应当是 error 结果: %q", got)
	}
	if !strings.Contains(got, name) || !strings.Contains(got, "limit") {
		t.Fatalf("文案应含文件名与 limit: %q", got)
	}
	if !strings.Contains(got, fmt.Sprintf("%d bytes", size)) {
		t.Errorf("文案里的字节数应等于文件大小 %d: %q", size, got)
	}
	if len(got) > 1024 {
		t.Errorf("错误文案过长(%d bytes)", len(got))
	}
	// 与既有的 read_image_test.go:161 夹具（MaxImageBytes+8 字节）口径一致。
	if _, err := os.Stat(filepath.Join(dir, name)); err != nil {
		t.Fatal(err)
	}

	// 前置闸门与读后二次校验必须走【同一份文案模板】，否则两条路径会漂移。
	// 用同一个 size 比，字节数本身当然不同是正常的。
	sameSize := llm.MaxImageBytes + 1
	pre := oversizedImageResult("x.png", sameSize)
	post, _ := readImageResult("x.png", llm.ImagePNG, make([]byte, sameSize))
	if pre.Flatten() != post.Flatten() {
		t.Errorf("前置闸门与读后校验的文案不一致:\n pre=%q\npost=%q", pre.Flatten(), post.Flatten())
	}
}

// TestF137OversizeTextFileIsNotMisrefused 是这次改动的关键行为保持点：
// 闸门必须先确认「它确实是图片」，否则 6 MiB 的普通文本/日志会被 5 MiB 的图片
// 上限误拒 —— 那是比放大面更严重的功能回归。
func TestF137OversizeTextFileIsNotMisrefused(t *testing.T) {
	dir := t.TempDir()
	const size = 6 << 20 // > MaxImageBytes
	f, err := os.Create(filepath.Join(dir, "big.log"))
	if err != nil {
		t.Fatal(err)
	}
	if err := f.Truncate(size); err != nil {
		t.Fatal(err)
	}
	if err := f.Close(); err != nil {
		t.Fatal(err)
	}

	res := run(t, NewRead(), dir, map[string]any{"file_path": "big.log"})
	got := res.Flatten()
	t.Logf("6 MiB 全 0x00 文件：IsError=%v 首段=%.60q（全 0 内容本身就会走 isBinary 分支，这是旧行为）",
		res.IsError, got)
	if strings.Contains(got, "per-image limit") {
		t.Fatalf("超限的文本文件被图片上限误拒了: %q", got)
	}
	// 内容全 0x00 会被 isBinary 判成二进制 —— 这是本次改动之前就有的行为，
	// 用真正的文本再确认一次闸门不会误伤大文本。
	if err := os.WriteFile(filepath.Join(dir, "big2.log"), []byte(strings.Repeat("line of text\n", 500000)), 0o644); err != nil {
		t.Fatal(err)
	}
	fi, err := os.Stat(filepath.Join(dir, "big2.log"))
	if err != nil {
		t.Fatal(err)
	}
	if fi.Size() <= llm.MaxImageBytes {
		t.Fatalf("夹具 big2.log 只有 %d 字节，没有超过单图上限 %d，测不到闸门", fi.Size(), llm.MaxImageBytes)
	}
	res2 := run(t, NewRead(), dir, map[string]any{"file_path": "big2.log"})
	got2 := res2.Flatten()
	t.Logf("超过单图上限(%d MiB)的纯文本 %d 字节 → IsError=%v 首段=%q",
		llm.MaxImageBytes>>20, fi.Size(), res2.IsError, head(got2, 60))
	if strings.Contains(got2, "per-image limit") {
		t.Fatalf("超限的纯文本被图片上限误拒了（闸门没有先嗅探文件头）: %q", head(got2, 200))
	}
	if strings.Contains(got2, "binary file") {
		t.Fatalf("纯文本被当成二进制: %q", head(got2, 200))
	}
	if !strings.Contains(got2, "1\tline of text") {
		t.Fatalf("超限纯文本没有按文本返回: %q", head(got2, 200))
	}
}

// TestF137SmallImageStillReads 钉住闸门不误伤合法图片。
func TestF137SmallImageStillReads(t *testing.T) {
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "ok.png"), tinyPNG(t), 0o644); err != nil {
		t.Fatal(err)
	}
	res := run(t, NewRead(), dir, map[string]any{"file_path": "ok.png"})
	if _, ok := imageBlockOf(res); !ok {
		t.Fatalf("合法小图不再被当成图片返回: %q", head(res.Flatten(), 200))
	}
}
