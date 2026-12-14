package agent

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/Autumn-27/norma/harness"
	"github.com/Autumn-27/norma/llm"
)

// F380/R376 R1 · 宿主的视觉诊断与 wire 层的「这个模型能不能看图」必须给同一个答案。
//
// 背景：agent/terminalreason.go 曾经自带一份 subject/reject 正则副本，与
// llm.IsVisionRefusal 各自演化。F379 修掉 wire 层的两处**双向**缺陷时，宿主的副本被
// 留在写域之外，于是同一个上游报错会有两个互斥的结论：
//
//	wire 层：学会了「该模型不支持图片」⇒ 此后扣留像素
//	宿主层：诊断说这不是视觉问题 ⇒ 运维被引去查网络/鉴权/限流
//
// 危害不对称但都真实：前者把一个能看图的模型永久降级，后者让用户永远不知道该换模型。
// 现在判定只有一份实现（本包委托给 llm.IsVisionRefusal），下面的用例把「一致」这件事
// 钉成断言 —— 任何人重新长出第二份词表，都会在这里亮红灯。
//
// 注意：这些用例喂的是**真实形状**的供应商报错（含 `status 400:` 前缀），因为
// llm.IsVisionRefusal 会读 HTTP 状态；裸句子会被当成「没有状态」而放行，测不到东西。
func TestF380VisionDiagnosisAgreesWithWireClassifier(t *testing.T) {
	cases := []struct {
		name string
		body string
		// wantHint 是**期望**的宿主诊断是否出现。它必须同时等于 llm.IsVisionRefusal
		// 的判定 —— 断言两处，而不是只断言其中一处。
		wantHint bool
		why      string
	}{
		{
			name:     "真实的 anthropic 拒绝（R105 抓到的原文）",
			body:     r105RealProviderError,
			wantHint: true,
			why:      "image_url + only supported by certain models 是视觉拒绝的教科书写法",
		},
		{
			name:     "F379 修掉的假阴性：image not supported",
			body:     `openai: status 400: image not supported`,
			wantHint: true,
			why:      "最典型的措辞曾因 subject 是前置条件而一个都匹配不上 ⇒ unsupported 永远学不会",
		},
		{
			name:     "F379 修掉的假阴性：does not support images",
			body:     `anthropic: status 400: this model does not support images`,
			wantHint: true,
			why:      "同上；这是用户最可能真的看到的句子",
		},
		{
			name:     "F379 修掉的假阳性：tool_result 格式错",
			body:     `openai: status 400: invalid content type for tool_result block`,
			wantHint: false,
			why:      "`content type` 是 FORMAT 词，不是模态证据；曾因与 reject 词表重叠而误判",
		},
		{
			name:     "F379 修掉的假阳性：JSON 内容类型",
			body:     `openai: status 400: invalid content type: application/json`,
			wantHint: false,
			why:      "同样的自重叠；一个格式 400 不得让能看图的模型永久失明",
		},
		{
			name:     "生成而非识别",
			body:     `openai: status 400: image generation is not supported by this model`,
			wantHint: false,
			why:      "ARTEX 只要求「看」；判成视觉拒绝是纯损失",
		},
		{
			name:     "载荷过大是可修的，不是能力事实",
			body:     `openai: status 400: request too large for image content`,
			wantHint: false,
			why:      "调用方可以缩小图片；这与「模型不支持」是两回事",
		},
		{
			name:     "鉴权失败提到图片也不行",
			body:     `openai: status 401: unauthorized (image_url present)`,
			wantHint: false,
			why:      "401/403/429/5xx 是鉴权/配额/传输问题；降级会把一个能用的多模态 profile 关掉",
		},
		{
			name:     "普通 5xx",
			body:     `openai: status 500: internal server error`,
			wantHint: false,
			why:      "阴性对照：与视觉无关的失败不得产生视觉诊断",
		},
	}

	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			err := errors.New(c.body)

			// 1) wire 层的判定
			wire := llm.IsVisionRefusal(err)
			// 2) 宿主层的诊断
			_, detail := terminalText(context.Background(),
				&harness.Terminal{Reason: harness.ReasonModelError, Err: err},
				&runTrace{startedAt: time.Now()})
			host := false
			if len(detail) > 0 {
				host = containsVisionHint(detail)
			}

			if wire != c.wantHint {
				t.Errorf("wire 层判定 = %v, 期望 %v（%s）\n  报错: %s", wire, c.wantHint, c.why, c.body)
			}
			if host != c.wantHint {
				t.Errorf("宿主诊断 = %v, 期望 %v（%s）\n  报错: %s\n  详情:\n%s", host, c.wantHint, c.why, c.body, detail)
			}
			if wire != host {
				t.Errorf("两层结论分叉：wire=%v 但宿主=%v —— 这正是 F380 要消灭的分歧（%s）\n  报错: %s",
					wire, host, c.why, c.body)
			}
		})
	}
}

// 终态门控必须保留：只有「携带供应商失败」的 reason 才谈视觉。一个正常结束的运行
// 即使错误文本里提到图片，也不该被安上视觉诊断 —— 否则每条完成记录都会带一段误导。
func TestF380VisionGateStillApplies(t *testing.T) {
	err := errors.New(r105RealProviderError)
	for _, reason := range []harness.TerminalReason{
		harness.ReasonCompleted, harness.ReasonTimeout, harness.ReasonMaxTurns, harness.ReasonAbortedTools,
	} {
		if got := visionSupportHint(reason, &harness.Terminal{Reason: reason, Err: err}); got != "" {
			t.Errorf("reason %q 不该产生视觉诊断，却得到: %q", reason, got)
		}
	}
	// nil 安全
	if got := visionSupportHint(harness.ReasonModelError, nil); got != "" {
		t.Fatalf("nil terminal 应无诊断，得到 %q", got)
	}
	if got := visionSupportHint(harness.ReasonModelError, &harness.Terminal{Err: nil}); got != "" {
		t.Fatalf("nil err 应无诊断，得到 %q", got)
	}
}

// containsVisionHint 只认诊断标签本身，避免用「详情里出现了 image_url」这种会漏判的
// 弱条件（诊断文本里本来就会提到 image_url）。
func containsVisionHint(detail string) bool {
	return strings.Contains(detail, "可能是模型不支持视觉")
}
