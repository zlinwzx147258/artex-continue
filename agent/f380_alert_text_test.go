package agent

import (
	"errors"
	"strings"
	"testing"
)

// F380 · ALERT 文案不得把人引去错误的方向。
//
// 背景：agent/compaction.go 的 ALERT 曾经是一句写死的话，专为 F192 的 MiniMax
// 「thinking.type=disabled 不被允许」而写，之后没再回看。到 F382 时生产上真正打到这行
// 的是**内容审核**拒绝（"Inappropriate input/output rejected for security reasons"），
// 而 R382 的对照实验已经把 thinking 模式假设排除（asis/omit/bare 三种模式全 200）。
// 运维照着那句提示去改 thinking.type，改一百次也不会好。
//
// 现在的文案由错误正文推出，所以它只可能指出报错支持的原因。下面的用例把这个性质钉住：
// 每种报错族必须被指到它自己的修法上，且**不能**再出现「审核拒绝 → 让你去查 thinking」
// 这种把因果颠倒过来的提示。
func TestF380AlertTextPointsAtTheRealCause(t *testing.T) {
	cases := []struct {
		name string
		body string
		// want 是文案里必须出现的定位词；forbid 是**绝不能**出现的误导词。
		want   []string
		forbid []string
	}{
		{
			name: "内容审核拒绝（F382 生产原文）",
			body: `openai-responses: status 400: {"error":{"message":"上游返回 400: Inappropriate input/output rejected for security reasons","type":"invalid_request_error"}}`,
			want: []string{"内容审核", "F382", "回归"},
			// 这一条是重点：审核拒绝绝不能指向 thinking 配置。
			forbid: []string{"Check thinking_type", "adaptive thinking while ARTEX pins"},
		},
		{
			name:   "thinking 模式被拒（F192 原文）",
			body:   `status 400: {"type":"error","error":{"type":"invalid_request_error","message":"invalid params, model \"MiniMax-M3.1-Flash\" requires adaptive thinking; thinking.type=\"disabled\" (including reasoning.effort=none) is not allowed (2013)"}}`,
			want:   []string{"thinking_type", "IsThinkingModeRejected", "自动重试"},
			forbid: []string{"内容审核"},
		},
		{
			name:   "401 鉴权",
			body:   `openai: status 401: unauthorized`,
			want:   []string{"鉴权", "API key"},
			forbid: []string{"thinking_type", "内容审核"},
		},
		{
			name:   "403 订阅",
			body:   `openai: status 403: subscription expired`,
			want:   []string{"鉴权", "订阅"},
			forbid: []string{"thinking_type", "内容审核"},
		},
		{
			name:   "404 路由",
			body:   `openai: status 404: model not found`,
			want:   []string{"404", "model 与 base_url"},
			forbid: []string{"thinking_type", "内容审核"},
		},
		{
			name:   "422 schema",
			body:   `openai: status 422: unprocessable entity`,
			want:   []string{"422", "schema"},
			forbid: []string{"thinking_type", "内容审核"},
		},
		{
			name:   "未知参数（结构性 400）",
			body:   `openai: status 400: unsupported_parameter: temperature`,
			want:   []string{"请求结构", "参数名"},
			forbid: []string{"内容审核", "鉴权"},
		},
		// R384 P2-1 · 这两个词之前零覆盖，删掉不会有测试变红。
		//
		// `adaptive` 单独出现时也必须落 thinking 分支：它是 MiniMax 那句
		// "requires adaptive thinking" 的核心词，供应商换个语序就只剩它。
		{
			name:   "adaptive 单独出现（R384 P2-1 回归保护）",
			body:   `openai: status 400: reasoning_effort is adaptive`,
			want:   []string{"thinking_type", "reasoning_effort"},
			forbid: []string{"内容审核"},
		},
		// `is not allowed` 是 permanent.go 里**不带主体门**的裸 marker（F192 原文的尾巴）。
		// 它必须被识别为**结构**问题，而不是落进「不属于任何已知族」的兜底 ——
		// 后者是 P1-2 那个事实错误，这条用例同时是它的回归保护。
		{
			name:   "is not allowed（裸 marker，无 thinking 主体）",
			body:   `openai: status 400: is not allowed`,
			want:   []string{"请求体被供应商判为不合法"},
			forbid: []string{"不属于任何已知族", "内容审核"},
		},
		// R384 P1-2 · 裸 400（无任何 marker 串）必须落到 400 分支，不能落兜底：
		// permanent.go 把 400 与 401/404/422 并列为最主要的永久族，兜底若说
		// 「不属于任何已知族」就是**事实错误**。
		{
			name:   "裸 400（无 marker 串，R384 P1-2 回归保护）",
			body:   `openai: status 400: messages: roles must alternate`,
			want:   []string{"请求体被供应商判为不合法", "400"},
			forbid: []string{"不属于任何已知族", "thinking_type", "内容审核"},
		},
		// R384 P1-1 · 403 + thinking 措辞：**绝不能**声称已自动重试。
		// permanent.go:215-217 的 IsThinkingModeRejected 对任何 403 直接返回 false，
		// 所以 403 一次回退都不会发生。文案必须给出 403 的结论（鉴权/订阅），
		// 而不是去谈 thinking 模式。
		{
			name:   "403 + thinking 措辞（R384 P1-1 回归保护）",
			body:   `anthropic: status 403: permission_error: thinking.type=disabled not allowed`,
			want:   []string{"403", "鉴权", "订阅"},
			forbid: []string{"已经用「清空该字段再试一次」自动重试过一轮", "不属于任何已知族"},
		},
		// 兜底必须留给**真的**认不出的情况。注意 400 现在有自己的分支，所以兜底
		// 只能用非 4xx 的裸文本来触发 —— 否则就是在测 400 分支，而不是兜底。
		{
			name:   "认不出的正文：不许猜",
			body:   `openai: status 418: 3f9a1c weirdsignal`,
			want:   []string{"不属于任何已知族", "原始报错正文"},
			forbid: []string{"thinking_type", "内容审核"},
		},
	}

	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			got := compactionAlertText(errors.New(c.body))
			for _, w := range c.want {
				if !strings.Contains(got, w) {
					t.Errorf("文案缺少 %q\n  报错: %s\n  文案: %s", w, c.body, got)
				}
			}
			for _, f := range c.forbid {
				if strings.Contains(got, f) {
					t.Errorf("文案出现误导词 %q（该报错不该指向这里）\n  报错: %s\n  文案: %s", f, c.body, got)
				}
			}
		})
	}
}

// nil 安全：这一行在 poisonBlock 里，任何情况下都不能 panic。
func TestF380AlertTextNilSafe(t *testing.T) {
	if got := compactionAlertText(nil); !strings.Contains(got, "compaction cannot proceed") {
		t.Fatalf("nil err 也应给出可读的开头，得到: %q", got)
	}
}
