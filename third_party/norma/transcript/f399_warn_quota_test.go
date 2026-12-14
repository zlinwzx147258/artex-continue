package transcript

import (
	"errors"
	"fmt"
	"testing"
)

// R397 Q3 · sync 失败**不能**消耗 `warned` 额度。
//
// `warned` 是一次性命额，用来保证「磁盘满」这种持续故障只报一次而不是刷屏。
// 一条低危的「sync 未确认」告警若把它用掉，之后**真正的 Flush 失败（字节真丢）**
// 就再也不会报 —— 与 F397 想达到的效果正好反向。
//
// 同时验证：sync 失败时 `w.last` 仍然推进（字节确实在文件里），否则下一条记录的
// parent_uuid 会跳过它，UUID 链与文件内容分叉。
func TestSyncFailureDoesNotConsumeWarnQuota(t *testing.T) {
	s := NewStore(t.TempDir())
	w := s.NewWriter("quota", "")

	// 模拟两种失败，直接调 fail() 与 write 的分支逻辑等价物。
	syncErr := fmt.Errorf("%w: transcript: sync x: disk", errSyncUnconfirmed)
	writeErr := errors.New("no space left on device")

	// 先走 sync 分支（模拟 write 里的 syncOnly 路径）。
	if w.err == nil {
		w.err = syncErr
	}
	if w.warned {
		t.Fatal("sync 失败不应设置 warned")
	}

	// 再走真正的写失败 —— 必须仍然能被播报。
	announce, _ := w.fail(writeErr)
	if !announce {
		t.Fatal("真正的写失败必须能播报 —— warned 被低危 sync 告警吃掉了")
	}
	if w.warned != true {
		t.Fatal("写失败之后 warned 应为 true")
	}

	// 第二次写失败不应再播报（去重）。
	announce2, _ := w.fail(writeErr)
	if announce2 {
		t.Fatal("第二次写失败不应重复播报")
	}
}

// sync 失败必须**推进** w.last（否则 UUID 链与文件分叉）。
//
// 这条是源码守卫：write() 里的推进条件必须把 syncOnly 算进去。
func TestWriteAdvancesLastOnSyncFailure(t *testing.T) {
	src, err := readTranscriptSource()
	if err != nil {
		t.Fatalf("读 transcript.go 失败: %v", err)
	}

	const anchor = "syncOnly := err != nil && errors.Is(err, errSyncUnconfirmed)"
	i := indexOf(src, anchor)
	if i < 0 {
		t.Fatalf("找不到 syncOnly 判定 —— 结构变了，请更新本守卫")
	}
	body := src[i:]
	if next := indexOf(body, "\n\tpath := w.path"); next >= 0 {
		body = body[:next]
	}

	if !contains(body, "w.last = r.UUID") {
		t.Fatalf("sync 失败时没有推进 w.last —— 下一条记录的 parent_uuid 会跳过它，"+
			"UUID 链与文件内容分叉：\n%s", body)
	}
	if !contains(body, "syncOnly") {
		t.Fatalf("推进条件没有考虑 syncOnly：\n%s", body)
	}
}

// 反向：真正的写失败**不能**推进 w.last（那条记录确实不在文件里）。
func TestWriteDoesNotAdvanceLastOnRealFailure(t *testing.T) {
	src, err := readTranscriptSource()
	if err != nil {
		t.Fatalf("读 transcript.go 失败: %v", err)
	}

	const anchor = "syncOnly := err != nil && errors.Is(err, errSyncUnconfirmed)"
	i := indexOf(src, anchor)
	if i < 0 {
		t.Fatalf("找不到 syncOnly 判定")
	}
	body := src[i:]
	if next := indexOf(body, "\n\tpath := w.path"); next >= 0 {
		body = body[:next]
	}

	// 推进条件必须是 `err == nil || syncOnly`，不能是无条件推进。
	if !contains(body, "err == nil || syncOnly") {
		t.Fatalf("推进条件不对 —— 真正的写失败不能推进 w.last（记录不在文件里）：\n%s", body)
	}
}
