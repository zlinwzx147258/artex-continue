package transcript

import (
	"errors"
	"fmt"
	"testing"
)

// F397 · sync 失败必须与写失败**可区分**。
//
// 两种失败的运维含义完全不同：
//
//	w.Flush() 失败 → 字节没进内核，这条记录确实丢了
//	f.Sync() 失败  → 字节已在页缓存，记录通常仍在，只是「落盘未确认」
//
// 如果把后者也报成「records are being dropped」，运维会去查「为什么记录少了」，
// 而真实风险是「最近的记录可能不持久」—— 查错方向。
//
// 这条必须是**源码守卫**，不能只手工拼一个 `fmt.Errorf` 再 `errors.Is`：
// 那种写法只验证「我拼的格式能被判别」，不验证 `Append` 真的这么拼了。
// R397 实测：M2 变异（把 Append 的 `%w: ...errSyncUnconfirmed...` 改成
// 普通 `fmt.Errorf`）下，手工版**仍然通过** —— 它根本没碰 Append。
func TestAppendWrapsSyncError(t *testing.T) {
	src, err := readTranscriptSource()
	if err != nil {
		t.Fatalf("读 transcript.go 失败: %v", err)
	}

	// 定位 Append 里 f.Sync() 失败的那个 return。
	const anchor = "if err := f.Sync(); err != nil {"
	i := indexOf(src, anchor)
	if i < 0 {
		t.Fatalf("找不到 f.Sync() 调用 —— fsync 被删了？那 NUL 零洞必然复发")
	}
	body := src[i:]
	if next := indexOf(body, "\n\t}"); next >= 0 {
		body = body[:next+2]
	}

	if !contains(body, "errSyncUnconfirmed") {
		t.Fatalf("Append 的 sync 失败没有用 errSyncUnconfirmed 包装 —— "+
			"report 无法区分「落盘未确认」和「记录被丢弃」，运维会查错方向：\n%s", body)
	}
	if !contains(body, "%w") {
		t.Fatalf("Append 的 sync 失败必须用 %%w 保留原始错误（否则诊断信息丢失）：\n%s", body)
	}
}

// 判别逻辑本身：包装后的 error 必须能被 errors.Is 认出来，且原始错误可追溯。
func TestSyncErrorIsWrappable(t *testing.T) {
	inner := fmt.Errorf("FlushFileBuffers: The parameter is incorrect.")
	wrapped := fmt.Errorf("%w: transcript: sync %s: %w", errSyncUnconfirmed, "x.jsonl", inner)

	if !errors.Is(wrapped, errSyncUnconfirmed) {
		t.Fatalf("包装后 errors.Is 必须为真：%v", wrapped)
	}
	if !errors.Is(wrapped, inner) {
		t.Fatalf("原始 sync 错误必须可追溯：%v", wrapped)
	}
	if errors.Is(fmt.Errorf("no space left on device"), errSyncUnconfirmed) {
		t.Fatal("普通写错误不应被误判为 sync 未确认")
	}
}

// 反过来：`report` 必须真的走 sync 分支（而不是只判断了却没接上）。
//
// 这条是源码守卫：`report` 里的 `errors.Is(err, errSyncUnconfirmed)` 分支
// 必须有独立的 log 文案，否则「区分」只是名义上的。
func TestReportHasSeparateSyncBranch(t *testing.T) {
	src, err := readTranscriptSource()
	if err != nil {
		t.Fatalf("读 transcript.go 失败: %v", err)
	}

	const anchor = "func report(path string, err error, hook func(error)) {"
	i := indexOf(src, anchor)
	if i < 0 {
		t.Fatalf("找不到 report 定义 —— 结构变了，请更新本守卫")
	}
	body := src[i:]
	if next := indexOf(body, "\nfunc "); next >= 0 {
		body = body[:next]
	}

	if !contains(body, "errors.Is(err, errSyncUnconfirmed)") {
		t.Fatal("report 没有区分 sync 失败 —— 两种失败会共用「records are being dropped」，" +
			"而 sync 失败时记录通常仍在，这个文案会误导运维去查错方向")
	}
	if !contains(body, "落盘未确认") {
		t.Fatal("report 的 sync 分支没有独立文案")
	}
}
