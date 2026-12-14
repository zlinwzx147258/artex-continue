package agent

import (
	"context"
	"errors"
	"io"
	"iter"
	"log"
	"strings"
	"sync"
	"testing"

	"github.com/Autumn-27/norma/llm"
)

// =============================================================================
// F214 / R198 缺口 2 · noThinking 学习事件的日志
//
// R198：remembering/noThinking 全为 0，「首次被拒即记住」是否生效不可验证。
//
// 这里断言的语义分两层：
//   1. 首次被拒 → 必须有日志，且日志里能看到上游 epoch 与**被拒的原因**；
//   2. 同一上游再次被拒 → 不得重复记（天然不刷屏）。
//
// 断言直接打在 rememberThinkingRejected 上，不依赖数据库 fixture：这条路径只
// 需要 noThinking 状态和一个 error，用 DB 只会让测试变脆而不会多验证任何东西。
// 「compress() 真的会调用它」由已有的 F192/F204 测试覆盖。
// =============================================================================

func f214CaptureLog(t *testing.T) func() string {
	t.Helper()
	var mu sync.Mutex
	var sb strings.Builder
	old, oldFlags := log.Writer(), log.Flags()
	log.SetOutput(f214Writer{mu: &mu, sb: &sb})
	log.SetFlags(0)
	t.Cleanup(func() {
		log.SetOutput(old)
		log.SetFlags(oldFlags)
	})
	return func() string {
		mu.Lock()
		defer mu.Unlock()
		return sb.String()
	}
}

type f214Writer struct {
	mu *sync.Mutex
	sb *strings.Builder
}

func (w f214Writer) Write(p []byte) (int, error) {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.sb.Write(p)
}

// f214ThinkingRejected 是生产日志里那句 400 的逐字复刻（MiniMax 要求 adaptive thinking）。
func f214ThinkingRejected() error {
	return errors.New(`anthropic: status 400: {"type":"error","error":{"type":"invalid_request_error",` +
		`"message":"invalid params, model \"MiniMax-M3.1-Flash\" requires adaptive thinking; ` +
		`thinking.type=\"disabled\" (including reasoning.effort=none) is not allowed (2013)"}}`)
}

// 前置断言：这个错误确实会被判定为 thinking 模式被拒，否则下面的用例没有意义。
func TestF214ThinkingFixtureIsRecognised(t *testing.T) {
	if !llm.IsThinkingModeRejected(f214ThinkingRejected()) {
		t.Fatal("fixture 不再是 thinking 模式拒绝，用例前提失效")
	}
}

// 绿：首次被拒 → 有日志，含上游 key 与被拒原因。
func TestF214ThinkingRejectionIsLoggedWithReason(t *testing.T) {
	logs := f214CaptureLog(t)
	c := NewCompactor(&f214NopProvider{}, "f214-model")
	key := c.upstreamKey()

	c.rememberThinkingRejected(key, f214ThinkingRejected())

	out := logs()
	line := f214Find(out, "remembering that upstream")
	if line == "" {
		t.Fatalf("首次被拒没有留下 noThinking 日志（R198 缺口 2 未修）：\n%s", out)
	}
	if !strings.Contains(line, key) {
		t.Errorf("日志缺少上游 epoch %q：%s", key, line)
	}
	// R198 的核心诉求：能看出「凭什么记住」。原日志只有结论，没有原因。
	if !strings.Contains(line, "requires adaptive thinking") {
		t.Errorf("日志缺少被拒原因，无法判断这次学习是否学对了：%s", line)
	}
	if !strings.Contains(line, "rejection=") {
		t.Errorf("日志未标记 rejection 字段：%s", line)
	}
}

// 防刷屏：同一上游第二次被拒 → 不得重复记。
func TestF214ThinkingRejectionLoggedOnlyOncePerUpstream(t *testing.T) {
	logs := f214CaptureLog(t)
	c := NewCompactor(&f214NopProvider{}, "f214-model")

	c.rememberThinkingRejected("chain:11:rev3", f214ThinkingRejected())
	c.rememberThinkingRejected("chain:11:rev3", f214ThinkingRejected())
	c.rememberThinkingRejected("chain:11:rev3", f214ThinkingRejected())

	if n := f214Count(logs(), "remembering that upstream"); n != 1 {
		t.Fatalf("同一上游应只记 1 行，实际 %d 行 —— 存在刷屏", n)
	}
}

// 换上游（故障转移后）→ 必须**单独**记一行：这正是要观察的「新上游是否也拒绝」。
func TestF214DifferentUpstreamGetsItsOwnLine(t *testing.T) {
	logs := f214CaptureLog(t)
	c := NewCompactor(&f214NopProvider{}, "f214-model")

	c.rememberThinkingRejected("chain:11:rev3", f214ThinkingRejected())
	c.rememberThinkingRejected("chain:22:rev4", f214ThinkingRejected())

	out := logs()
	if n := f214Count(out, "remembering that upstream"); n != 2 {
		t.Fatalf("两个不同上游应各记 1 行，实际 %d 行", n)
	}
	if !strings.Contains(out, "chain:11:rev3") || !strings.Contains(out, "chain:22:rev4") {
		t.Errorf("日志未区分上游 epoch：\n%s", out)
	}
}

// 长正文必须被截断，不能让一行日志被 provider body 撑爆。
func TestF214RejectionReasonIsTruncated(t *testing.T) {
	logs := f214CaptureLog(t)
	c := NewCompactor(&f214NopProvider{}, "f214-model")

	huge := strings.Repeat("x", 5000)
	c.rememberThinkingRejected("chain:11:rev3", errors.New(huge))

	line := f214Find(logs(), "remembering that upstream")
	if line == "" {
		t.Fatal("没有日志")
	}
	if len(line) > 1000 {
		t.Fatalf("被拒原因未截断，日志行长度=%d", len(line))
	}
	if !strings.Contains(line, "…") {
		t.Error("截断后应带省略号标记")
	}
}

// f214NopProvider 只满足 llm.Provider 接口，用例不需要真的调用它。
type f214NopProvider struct{}

func (p *f214NopProvider) Complete(ctx context.Context, req llm.CompletionRequest) (llm.Message, string, llm.Usage, error) {
	return llm.Message{}, "", llm.Usage{}, nil
}

func (p *f214NopProvider) Stream(ctx context.Context, req llm.CompletionRequest) iter.Seq2[llm.StreamEvent, error] {
	return func(yield func(llm.StreamEvent, error) bool) {}
}

func f214Find(haystack, needle string) string {
	for _, line := range strings.Split(haystack, "\n") {
		if strings.Contains(line, needle) {
			return line
		}
	}
	return ""
}

func f214Count(haystack, needle string) int {
	n := 0
	for _, line := range strings.Split(haystack, "\n") {
		if strings.Contains(line, needle) {
			n++
		}
	}
	return n
}

var _ = io.Discard