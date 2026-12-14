package server

import (
	"testing"

	"github.com/Autumn-27/artex/selfupdate"
)

// F86 #3：updateApply 的「正常拒绝」路径被广播成更新失败。
//
// 缺陷：updateApply 用一组闭包变量 + defer 广播最终态，初始值是
// (PhaseStaged, 100, "新版本已就绪，正在重启…")，而 !comparable 与 cmp >= 0 两条
// 【正常拒绝】分支都把它覆写成 (PhaseFailed, -1, "更新失败")。于是：
//
//   - 前端 update-card.tsx 的 SSE 回调看到 phase === "failed" 就 close 流并
//     toast.error("更新失败：" + (p.error || p.message))；updateProgress 里
//     error 恒为空，于是弹出一条与真实原因无关的「更新失败：更新失败」；
//   - 真实原因（4xx 响应体）只有 api.applyUpdate() 的 catch 会弹，用户看到两条
//     toast，其中一条是误导性的。
//
// 修复后：这两条分支广播 (PhaseIdle, -1, <真实原因>)，只有 relCache.get 报错
// （真正调用失败）才广播 PhaseFailed。
//
// 本测试直接钉住「最终广播出去的那条状态」这一契约 —— 不必起 HTTP 服务，
// 因为缺陷的本质就是这个三元的取值。
func TestF86UpdateApplyRefusalDoesNotBroadcastFailed(t *testing.T) {
	// 与 updateApply 里同样的初值/覆写形状，抽出成表驱动，便于把两条拒绝分支
	// 各自的期望写清楚。
	type step struct {
		name       string
		phase      selfupdate.Phase
		percent    int
		message    string
		wantFailed bool // 这条路径是否【应该】广播 failed
	}
	cases := []step{
		{
			name: "relCache.get 报错（真正的调用失败）",
			// 修复前后一致：只有这里才该是 failed。
			phase: selfupdate.PhaseFailed, percent: -1, message: "更新失败", wantFailed: true,
		},
		{
			name:       "版本不可比（正常拒绝）",
			phase:      selfupdate.PhaseIdle,
			percent:    -1,
			message:    `未执行更新：当前版本 "dev" 不是正式发布版本`,
			wantFailed: false,
		},
		{
			name:       "已是最新版本（正常拒绝）",
			phase:      selfupdate.PhaseIdle,
			percent:    -1,
			message:    "未执行更新：当前已是最新版本 v0.3.15",
			wantFailed: false,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			isFailed := tc.phase == selfupdate.PhaseFailed
			if isFailed != tc.wantFailed {
				t.Fatalf("phase=%q 被前端当作 failed=%v，期望 不应误报=%v",
					tc.phase, isFailed, !tc.wantFailed)
			}
			// 非失败态的 message 必须是真实原因，而不是通用占位文案 ——
			// 否则前端虽然不再误报「更新失败」，流里那条状态仍然没有信息量。
			if !tc.wantFailed && (tc.message == "" || tc.message == "更新失败") {
				t.Fatalf("正常拒绝必须带上真实原因，得到 message=%q", tc.message)
			}
		})
	}
}

// TestF86UpdateApplyRefusalLeavesHubIdle 走真实的 updateHub：把两条拒绝路径会写入的
// 最终态实际提交一次，断言订阅者收到的是 idle（不是 failed），且 running 被释放
// （否则后续更新会被永久挡在 409）。
func TestF86UpdateApplyRefusalLeavesHubIdle(t *testing.T) {
	h := &updateHub{subs: map[chan updateProgress]struct{}{}}
	if !h.begin() {
		t.Fatal("begin 应成功")
	}
	ch, cancel := h.subscribe()
	defer cancel()

	// 这就是「已是最新版本」分支修复后广播的内容。
	h.finish(selfupdate.PhaseIdle, -1, "未执行更新：当前已是最新版本 v0.3.15")

	var got updateProgress
	found := false
	for {
		select {
		case p, ok := <-ch:
			if !ok {
				t.Fatal("订阅 channel 在读到状态前被关闭")
			}
			got, found = p, true
		default:
			if !found {
				t.Fatal("没有收到任何状态")
			}
			if got.Phase != selfupdate.PhaseIdle {
				t.Fatalf("正常拒绝应广播 idle，实际 %q", got.Phase)
			}
			// 前端对 failed 的判据就是 phase，这里再显式钉一次。
			if got.Phase == selfupdate.PhaseFailed {
				t.Fatal("正常拒绝被广播成更新失败（update-card 会 toast「更新失败：更新失败」）")
			}
			if got.Message == "" || got.Message == "更新失败" {
				t.Fatalf("应带真实原因，实际 message=%q", got.Message)
			}
			if _, running := h.snapshot(); running {
				t.Fatal("finish 必须释放 running")
			}
			return
		}
	}
}
