package llmpool

import (
	"errors"
	"fmt"
	"io"
	"log"
	"strings"
	"sync"
	"testing"
)

// =============================================================================
// F214 / R198 缺口 3 · 熔断层的 403 分类日志
//
// R198：生产 startup-b18.log 第 78 行只有
//	[llmpool] 配置 "11"(cline-pass/deepseek-v4.1-flash) 已熔断：openai: status 403: {...}
// 看不出这个 403 被判成什么、凭什么。而它其实命中了永久词表的
// "model routing is not supported"，是「不重试 + 硬熔断」的那条路径。
//
// 修复后必须能在日志里读到：分类结果 + 命中的关键词；且同一分类组合只记一次。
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

func f214FreshLedger() {
	f214Forbidden.mu.Lock()
	f214Forbidden.seen = map[string]bool{}
	f214Forbidden.mu.Unlock()
}

// 绿：permanent 403（B18 里真实出现的那条）→ 有分类日志 + 命中词。
func TestF214Breaker403PermanentIsClassified(t *testing.T) {
	f214FreshLedger()
	logs := f214CaptureLog(t)

	// b18 第 78 行的逐字复刻。
	err := errors.New(`openai: status 403: {"error":{"code":"API_REQUEST_ERROR_CODE","message":"Error 403: client-supplied \"providerOptions\" model routing is not supported"}}`)

	if !isHardFailure(err) {
		t.Fatal("model routing is not supported 应判硬失败")
	}

	out := logs()
	line := f214Find(out, "[403-classify]")
	if line == "" {
		t.Fatalf("403 被分类时没有日志（R198 缺口 3 未修）：\n%s", out)
	}
	if !strings.Contains(line, "classified=permanent") {
		t.Errorf("分类结果未记录：%s", line)
	}
	if !strings.Contains(line, "model routing is not supported") {
		t.Errorf("命中的关键词未记录：%s", line)
	}
}

// 绿：transient 403 → 判成非硬失败，且日志写明 transient。
func TestF214Breaker403TransientIsClassified(t *testing.T) {
	f214FreshLedger()
	logs := f214CaptureLog(t)

	err := errors.New(`gw: status 403: {"message":"temporarily banned, please try again later"}`)

	if isHardFailure(err) {
		t.Fatal("temporarily banned 不应判硬失败（F202）")
	}

	line := f214Find(logs(), "[403-classify]")
	if line == "" {
		t.Fatalf("transient 403 没有分类日志")
	}
	if !strings.Contains(line, "classified=transient") {
		t.Errorf("分类结果未记录：%s", line)
	}
	if !strings.Contains(line, "temporarily banned") {
		t.Errorf("命中的关键词未记录：%s", line)
	}
}

// 防刷屏：同一分类组合反复出现 → 只记 1 行。
func TestF214BreakerClassificationLoggedOncePerCombo(t *testing.T) {
	f214FreshLedger()
	logs := f214CaptureLog(t)

	err := errors.New(`openai: status 403: {"error":{"message":"Error 403: client-supplied \"providerOptions\" model routing is not supported"}}`)
	for i := 0; i < 50; i++ {
		_ = isHardFailure(err)
	}

	if n := f214Count(logs(), "[403-classify]"); n != 1 {
		t.Fatalf("同一分类组合出现 50 次应只记 1 行，实际 %d 行 —— 存在刷屏", n)
	}
}

// 不同分类组合各记一行（transient 与 permanent 不是同一组合）。
func TestF214BreakerDistinctCombosEachLogged(t *testing.T) {
	f214FreshLedger()
	logs := f214CaptureLog(t)

	_ = isHardFailure(errors.New(`openai: status 403: model routing is not supported`))
	_ = isHardFailure(errors.New(`gw: status 403: temporarily banned`))
	_ = isHardFailure(errors.New(`openai: status 403: forbidden`))

	out := logs()
	for _, want := range []string{"classified=permanent", "classified=transient", "classified=unknown"} {
		if n := f214Count(out, want); n != 1 {
			t.Errorf("%s 应恰好 1 行，实际 %d 行\n%s", want, n, out)
		}
	}
	if n := f214Count(out, "[403-classify]"); n != 3 {
		t.Fatalf("3 个不同组合应有 3 行，实际 %d 行", n)
	}
}

// 反向护栏：非 403 不得产生分类日志（401/402/404 由状态码直接决定，不走三分类）。
func TestF214BreakerNonForbiddenIsSilent(t *testing.T) {
	f214FreshLedger()
	logs := f214CaptureLog(t)

	for _, status := range []int{400, 401, 402, 404, 429, 500} {
		_ = isHardFailure(fmt.Errorf("openai: status %d: something", status))
	}

	if out := logs(); strings.Contains(out, "[403-classify]") {
		t.Fatalf("非 403 不得产出分类日志：\n%s", out)
	}
}

// 语义未变：分类日志不得改变 isHardFailure 的返回值（F202 的红线）。
func TestF214BreakerVerdictUnchanged(t *testing.T) {
	f214FreshLedger()
	_ = f214CaptureLog(t) // 吞掉日志，只验证判定

	cases := []struct {
		msg  string
		hard bool
	}{
		{`openai: status 403: subscription not found`, true},
		{`openai: status 403: permission_error`, true},
		{`gw: status 403: temporarily banned`, false},
		{`gw: status 403: cloudflare captcha`, false},
		{`openai: status 403: forbidden`, false}, // 裸 403 保守：软熔断
		{`openai: status 401: unauthorized`, true},
		{`openai: status 402: no credit`, true},
		{`openai: status 404: model not found`, true},
	}
	for _, c := range cases {
		if got := isHardFailure(errors.New(c.msg)); got != c.hard {
			t.Errorf("%s: isHardFailure=%v, want %v", c.msg, got, c.hard)
		}
	}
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