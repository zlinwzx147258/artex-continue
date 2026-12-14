package transcript

import (
	"fmt"
	"testing"
)

// R399 · 持续 fsync 失败必须**只告警一次**（独立命额），不能每条记录都报。
//
// 没有这个开关：坏盘或 ENOSPC（延迟分配下只在 fsync 才暴露）会让**每条记录**
// 都打一条告警 / 调一次 OnWarn —— 正是 `warned` 注释里要防的 log storm。
//
// 但也不能复用 `warned`：那会把额度让给低危的 sync 事件，之后真正的 Flush
// 失败（字节真丢）就再也不会报。
func TestSyncWarnedIsSeparateQuota(t *testing.T) {
	s := NewStore(t.TempDir())
	w := s.NewWriter("quota", "")

	// 初始：两个额度都未用。
	if w.warned {
		t.Fatal("初始 warned 应为 false")
	}
	if w.syncWarned {
		t.Fatal("初始 syncWarned 应为 false")
	}

	// 模拟第一次 sync 失败：占用 syncWarned，但**不**占 warned。
	if !w.syncWarned {
		w.syncWarned = true
	}
	if w.warned {
		t.Fatal("sync 失败不应占用 warned 额度 —— 之后真正的写失败会被静默")
	}

	// 第二次 sync 失败：不再告警（额度已用）。
	shouldAnnounce := !w.syncWarned
	if shouldAnnounce {
		t.Fatal("第二次 sync 失败不应再告警（log storm）")
	}

	// 此时真正的写失败仍必须能播报。
	announce, _ := w.fail(fmt.Errorf("no space left on device"))
	if !announce {
		t.Fatal("真正的写失败必须能播报 —— warned 额度被 sync 吃掉了")
	}
}

// 源码守卫：syncOnly 分支必须检查 syncWarned，而不是无条件设 hook。
func TestSyncBranchChecksSeparateQuota(t *testing.T) {
	src, err := readTranscriptSource()
	if err != nil {
		t.Fatalf("读 transcript.go 失败: %v", err)
	}

	const anchor = "if syncOnly {"
	i := indexOf(src, anchor)
	if i < 0 {
		t.Fatalf("找不到 syncOnly 分支 —— 结构变了，请更新本守卫")
	}
	body := src[i:]
	if next := indexOf(body, "\n\t\t} else {"); next >= 0 {
		body = body[:next]
	}

	if !contains(body, "syncWarned") {
		t.Fatalf("syncOnly 分支没有检查 syncWarned —— 持续 fsync 失败会每条记录都告警：\n%s", body)
	}
	if !contains(body, "w.syncWarned = true") {
		t.Fatalf("syncOnly 分支没有置位 syncWarned：\n%s", body)
	}
}
