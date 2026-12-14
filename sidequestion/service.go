package sidequestion

import (
	"context"
	"errors"
	"strings"

	"github.com/Autumn-27/norma/llm"
)

// SideQuestionService has no harness, tool executor, transcript writer or model
// failover chain. Answer is one completion; Respond adds bounded preparation
// and at most one context-overflow recovery around that completion.
type SideQuestionService struct{ Provider llm.Provider }

type Answer struct {
	Text       string
	Usage      llm.Usage
	ToolUse    bool
	StopReason string
}

// ErrTruncated marks a reply the model cut off at its output limit. The caller
// must not present a truncated answer as a complete one.
var ErrTruncated = errors.New("模型输出达到长度上限而被截断，请缩小问题范围后重试")

func truncated(stopReason string) bool {
	return stopReason == "max_tokens" || stopReason == "length"
}

func (s SideQuestionService) Answer(ctx context.Context, req llm.CompletionRequest, streaming bool, update func(Answer)) (out Answer, err error) {
	if streaming {
		complete := false
		for ev, streamErr := range s.Provider.Stream(ctx, req) {
			if streamErr != nil {
				err = streamErr
				break
			}
			switch ev.Type {
			case llm.SETextDelta:
				out.Text += ev.Text
			case llm.SEToolUseStart:
				out.ToolUse = true
			case llm.SEMessageStart, llm.SEMessageDelta:
				// audit: the stop reason was dropped here, so a reply the model
				// truncated at MaxTokens was delivered as if it were a finished
				// answer — silently losing the tail of the reply.
				if ev.StopReason != "" {
					out.StopReason = ev.StopReason
				}
				out.Usage.Add(ev.Usage)
			case llm.SEMessageStop:
				complete = true
			}
			if update != nil {
				update(out)
			}
			if ctx.Err() != nil {
				err = ctx.Err()
				break
			}
		}
		if err == nil && !complete {
			err = errors.New("模型响应中断，请重新提问")
		}
	} else {
		var msg llm.Message
		msg, out.StopReason, out.Usage, err = s.Provider.Complete(ctx, req)
		out.Text, out.ToolUse = msg.Text(), len(msg.ToolUses()) > 0
	}
	// audit: only fall back to the context error when the provider gave us
	// nothing. Overwriting unconditionally replaced the REAL cause (HTTP 503,
	// context_length_exceeded, a mid-stream error) with "context canceled"
	// whenever the caller's cancellation landed first — the user then saw a
	// generic cancel instead of the provider failure, and Respond's
	// overflow-recovery check could no longer recognise the real error.
	if err == nil && ctx.Err() != nil {
		err = ctx.Err()
	}
	if err == nil && strings.TrimSpace(out.Text) == "" {
		if out.ToolUse {
			out.Text = "当前旁路提问不能执行工具操作，请在主会话中发出操作请求。"
		} else {
			err = errors.New("模型没有返回回答")
		}
	}
	// audit: a truncated reply must not be presented as complete. Report it after
	// the empty-reply handling above so a cut-off answer that produced no text at
	// all still reports the more specific "no answer" cause.
	if err == nil && truncated(out.StopReason) {
		err = ErrTruncated
	}
	return out, err
}
