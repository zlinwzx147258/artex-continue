package compaction

import (
	"errors"
	"testing"
)

// F215 · R200 的第三处：compaction.go:242 的裸 `"status 413"`。
//
// IsOverflow 用裸子串判「这条错误是 prompt-too-long」，于是：
//   - `status 41301`（4 位伪状态码）含 `status 413` → 被当成溢出；
//   - 自己状态是 429/500、正文引用了上游 `status 413` → 被当成溢出。
//
// 误判成溢出的代价不是多打一次 API：Reactive 会强制压缩一次并重试，把本可退避恢复
// 的限流推迟成一次全量摘要调用（真金白银的 token），还可能掩盖原始错误。
//
// 修复口径与 llm 层一致：状态码走 llm.HTTPStatus(err)，措辞类判定（too long /
// context length / maximum context）保持原样。
func TestF215OverflowUsesRealStatusCode(t *testing.T) {
	// 红：4 位伪状态码不得被读成 413。
	for _, msg := range []string{
		"gw: status 41301: request throttled by edge",
		"gw: status 4130: nope",
	} {
		if IsOverflow(errors.New(msg)) {
			t.Errorf("4 位伪状态码不得被读成 413（修复前 \"status 413\" 子串命中它）: %s", msg)
		}
	}
	// 红：自己的状态不是 413 时，正文引用的上游 413 不得冒充。
	if IsOverflow(errors.New(`openai: status 429: too many requests (earlier upstream said status 413: too large)`)) {
		t.Error("自己的状态是 429 就不算溢出：正文里引用的上游 status 413 不得冒充")
	}
	// 绿：真正的 413 仍然算溢出。
	if !IsOverflow(errors.New("anthropic: status 413: request body too large")) {
		t.Error("真正的 413 必须仍判溢出")
	}
	// 绿：措辞类判定保持原样（这些本来就是正文措辞，不是状态码）。
	for _, msg := range []string{
		"anthropic: status 400: prompt is too long",
		"context length exceeded",
		"maximum context window reached",
		"error: context_length_exceeded",
	} {
		if !IsOverflow(errors.New(msg)) {
			t.Errorf("措辞类溢出判定不得被本次修改动摇: %s", msg)
		}
	}
}