package server

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log"
	"strings"
	"sync"
	"testing"

	"github.com/Autumn-27/artex/db"
	"github.com/Autumn-27/norma/llm"
)

// =============================================================================
// F214 / R198 · 可观测性三缺口的红/绿实证
//
// 缺口 1：task-llm 成功 0 行（b18: 126 行全部含「失败」）
// 缺口 2：noThinking 无日志（见 agent/f214_observability_test.go）
// 缺口 3：status 403 只记状态码、不记分类（ClassifyForbidden 在 b18 出现 0 行）
//
// 每个场景都断言两件事：**该记的记到了**，并且**该抑制的抑制住了**。
// 防刷屏是本修复的最大风险，所以「不刷屏」与「有日志」被同等对待。
// =============================================================================

// f214CaptureLog 把 log 输出接到内存，测试结束后恢复。
func f214CaptureLog(t *testing.T) func() string {
	t.Helper()
	var mu sync.Mutex
	var sb strings.Builder
	old, oldFlags := log.Writer(), log.Flags()
	log.SetOutput(io.MultiWriter(f214LockedWriter{mu: &mu, sb: &sb}))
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

type f214LockedWriter struct {
	mu *sync.Mutex
	sb *strings.Builder
}

func (w f214LockedWriter) Write(p []byte) (int, error) {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.sb.Write(p)
}

// freshSuccessLedger 把全局账本清空，让每个用例从「从未记过」的起点开始断言。
func freshSuccessLedger() {
	f214Success.mu.Lock()
	f214Success.firstLogged = map[string]bool{}
	f214Success.suppressed = map[string]int64{}
	f214Success.mu.Unlock()
}

func freshForbiddenLedger() {
	f214Forbidden.mu.Lock()
	f214Forbidden.seen = map[string]bool{}
	f214Forbidden.mu.Unlock()
}

// -----------------------------------------------------------------------------
// 缺口 1 绿：一次普通成功 → 必须有成功日志，且带 provider / 耗时 / attempt。
// -----------------------------------------------------------------------------

func TestF214SuccessIsLoggedWithProviderAndCost(t *testing.T) {
	freshSuccessLedger()
	logs := f214CaptureLog(t)

	prov := &scriptedLLMProvider{events: []llm.StreamEvent{{Type: llm.SETextDelta, Text: "ok"}}}
	hooks := taskLLMStreamHooks{
		current: func() (taskLLMSelection, error) {
			return taskLLMSelection{profileID: 11, provider: prov}, nil
		},
	}

	if _, err := collectTaskLLMStream(streamTaskLLM(context.Background(), "7", llm.CompletionRequest{}, hooks)); err != nil {
		t.Fatal(err)
	}

	out := logs()
	line := f214FindLine(out, "[task-llm] task 7 成功")
	if line == "" {
		t.Fatalf("成功的 task-llm 调用没有留下日志（R198 缺口 1 未修）：\n%s", out)
	}
	for _, want := range []string{"provider=profile:11", "attempt=1", "耗时="} {
		if !strings.Contains(line, want) {
			t.Errorf("成功日志缺少 %q：%s", want, line)
		}
	}
}

// 缺口 1 绿：失败后故障转移成功 → 必须**单独**记一行，且不是采样能丢掉的。
func TestF214FailoverRecoveryIsAlwaysLogged(t *testing.T) {
	freshSuccessLedger()
	logs := f214CaptureLog(t)

	quota := errors.New("openai: status 402: insufficient_quota")
	first := &scriptedLLMProvider{err: quota}
	second := &scriptedLLMProvider{events: []llm.StreamEvent{{Type: llm.SETextDelta, Text: "recovered"}}}
	active := int64(11)
	hooks := taskLLMStreamHooks{
		current: func() (taskLLMSelection, error) {
			if active == 11 {
				return taskLLMSelection{profileID: 11, provider: first}, nil
			}
			return taskLLMSelection{profileID: 22, provider: second}, nil
		},
		exhaust: func(taskLLMSelection, error) (db.TaskLLMTransition, error) {
			active = 22
			next := active
			return db.TaskLLMTransition{PreviousProfileID: 11, NextProfileID: &next, Advanced: true}, nil
		},
	}

	if _, err := collectTaskLLMStream(streamTaskLLM(context.Background(), "7", llm.CompletionRequest{}, hooks)); err != nil {
		t.Fatal(err)
	}

	line := f214FindLine(logs(), "故障转移后成功")
	if line == "" {
		t.Fatalf("故障转移后的成功没有记录，无法从日志判断「换 profile 是否救回来了」")
	}
	if !strings.Contains(line, "provider=profile:22") || !strings.Contains(line, "故障转移前失败段数=1") {
		t.Errorf("故障转移成功日志缺少 provider 或失败段数：%s", line)
	}
}

// 缺口 1 防刷屏：连续 100 次普通成功 → 只允许 1 行（首次），不是 100 行。
func TestF214ManySuccessesDoNotFlood(t *testing.T) {
	freshSuccessLedger()
	logs := f214CaptureLog(t)

	prov := &scriptedLLMProvider{events: []llm.StreamEvent{{Type: llm.SETextDelta, Text: "ok"}}}
	hooks := taskLLMStreamHooks{
		current: func() (taskLLMSelection, error) {
			return taskLLMSelection{profileID: 11, provider: prov}, nil
		},
	}

	const runs = 100
	for i := 0; i < runs; i++ {
		if _, err := collectTaskLLMStream(streamTaskLLM(context.Background(), "7", llm.CompletionRequest{}, hooks)); err != nil {
			t.Fatal(err)
		}
	}

	lines := f214CountLines(logs(), "[task-llm] task 7 成功")
	if lines != 1 {
		t.Fatalf("100 次连续成功应只记 1 行（首次），实际 %d 行 —— 存在刷屏", lines)
	}
}

// 缺口 1 防刷屏（采样上界）：跨过采样点后，汇总行数必须约等于 runs/N，不得线性增长。
func TestF214SuccessSamplingIsBounded(t *testing.T) {
	// 缩短采样间隔，用 10 次一串来验证「每 N 次一行」的算法本身。
	freshSuccessLedger()
	logs := f214CaptureLog(t)

	const n = 5
	prev := f214SuccessSampleEvery
	f214SuccessSampleEvery = n
	t.Cleanup(func() { f214SuccessSampleEvery = prev })

	prov := &scriptedLLMProvider{events: []llm.StreamEvent{{Type: llm.SETextDelta, Text: "ok"}}}
	hooks := taskLLMStreamHooks{
		current: func() (taskLLMSelection, error) {
			return taskLLMSelection{profileID: 11, provider: prov}, nil
		},
	}

	const runs = 1 + 4*n // 1 行首次 + 每个采样点 1 行
	for i := 0; i < runs; i++ {
		if _, err := collectTaskLLMStream(streamTaskLLM(context.Background(), "7", llm.CompletionRequest{}, hooks)); err != nil {
			t.Fatal(err)
		}
	}

	lines := f214CountLines(logs(), "[task-llm] task 7 成功")
	if lines > 1+runs/n {
		t.Fatalf("采样未生效：%d 次成功产出 %d 行，上界应为 %d", runs, lines, 1+runs/n)
	}
	if lines < 2 {
		t.Fatalf("采样点应至少产出 1 行汇总，实际总共 %d 行", lines)
	}
}

// -----------------------------------------------------------------------------
// 缺口 3：403 分类日志 —— permanent / transient 各一行，同一组合不重复。
// -----------------------------------------------------------------------------

func TestF214ForbiddenClassificationLoggedOncePerKind(t *testing.T) {
	freshForbiddenLedger()
	logs := f214CaptureLog(t)

	permanent := errors.New(`openai: status 403: {"error":{"message":"Error 403: client-supplied model routing is not supported"}}`)
	transient := errors.New(`gw: status 403: {"error":{"message":"temporarily banned, please try again later"}}`)

	// 各触发两次，模拟同一 403 反复出现。
	for i := 0; i < 2; i++ {
		logForbiddenClassification("profile:11", permanent)
		logForbiddenClassification("profile:11", transient)
	}

	out := logs()
	permLine := f214FindLine(out, "classified=permanent")
	transLine := f214FindLine(out, "classified=transient")
	if permLine == "" {
		t.Fatalf("permanent 403 没有分类日志（R198 缺口 3 未修）：\n%s", out)
	}
	if transLine == "" {
		t.Fatalf("transient 403 没有分类日志（R198 缺口 3 未修）：\n%s", out)
	}
	// 命中词必须出现，否则「凭什么这么判」仍然不可复核。
	if !strings.Contains(permLine, "model routing is not supported") {
		t.Errorf("permanent 分类日志未记录命中的关键词：%s", permLine)
	}
	if !strings.Contains(transLine, "temporarily banned") {
		t.Errorf("transient 分类日志未记录命中的关键词：%s", transLine)
	}
	if !strings.Contains(permLine, "provider=profile:11") {
		t.Errorf("分类日志未记录 provider：%s", permLine)
	}

	// 防刷屏：同一 provider+分类组合出现两次，只能有 1 行。
	if got := f214CountLines(out, "classified=permanent"); got != 1 {
		t.Errorf("同一 provider+分类组合应只记 1 行，实际 %d 行 —— 存在刷屏", got)
	}
	if got := f214CountLines(out, "classified=transient"); got != 1 {
		t.Errorf("同一 provider+分类组合应只记 1 行，实际 %d 行 —— 存在刷屏", got)
	}
}

// 缺口 3 反向护栏：非 403 不得进入分类日志（429/5xx 走别的路径，记下来只是噪音）。
func TestF214NonForbiddenIsNotClassified(t *testing.T) {
	freshForbiddenLedger()
	logs := f214CaptureLog(t)

	for _, msg := range []string{
		`openai: status 429: rate_limit_error`,
		`openai: status 500: internal server error`,
		`gw: status 429: upstream peer said status 403: subscription required`,
	} {
		logForbiddenClassification("profile:11", errors.New(msg))
	}

	if out := logs(); strings.Contains(out, "[403-classify]") {
		t.Fatalf("非 403（或只有正文引用 403）不得产出分类日志：\n%s", out)
	}
}

// 缺口 3 一致性：分类日志里的结论必须与 isRetryableStreamError 的最终判定同源。
// 这条守住「日志说的」和「代码做的」不会各说各话。
func TestF214ClassificationAgreesWithRetryVerdict(t *testing.T) {
	cases := []struct {
		msg        string
		retryable  bool
		wantKind   string
		wantStatus int
	}{
		{`openai: status 403: subscription not found`, false, "permanent", 403},
		{`gw: status 403: temporarily banned`, true, "transient", 403},
		{`openai: status 403: forbidden`, true, "unknown", 403},
	}
	for _, c := range cases {
		err := errors.New(c.msg)
		detail := llm.ClassifyForbiddenDetail(err)
		if detail.Kind.String() != c.wantKind || detail.Status != c.wantStatus {
			t.Errorf("%s: detail=%+v, want kind=%s status=%d", c.msg, detail, c.wantKind, c.wantStatus)
		}
		if got := isRetryableStreamError(err); got != c.retryable {
			t.Errorf("%s: isRetryableStreamError=%v, want %v（日志结论与实际判定不一致）", c.msg, got, c.retryable)
		}
	}
}

// 缺口 1 反向护栏：失败不得被记成成功（防止修复把语义改反）。
func TestF214FailureIsNotLoggedAsSuccess(t *testing.T) {
	freshSuccessLedger()
	logs := f214CaptureLog(t)

	prov := &scriptedLLMProvider{err: errors.New(`openai: status 400: unsupported_parameter`)}
	hooks := taskLLMStreamHooks{
		current: func() (taskLLMSelection, error) {
			return taskLLMSelection{profileID: 11, provider: prov}, nil
		},
	}

	_, _ = collectTaskLLMStream(streamTaskLLM(context.Background(), "7", llm.CompletionRequest{}, hooks))

	if out := logs(); strings.Contains(out, "[task-llm] task 7 成功") {
		t.Fatalf("失败被记成了成功：\n%s", out)
	}
}

// -----------------------------------------------------------------------------
// helpers
// -----------------------------------------------------------------------------

func f214FindLine(haystack, needle string) string {
	for _, line := range strings.Split(haystack, "\n") {
		if strings.Contains(line, needle) {
			return line
		}
	}
	return ""
}

func f214CountLines(haystack, needle string) int {
	n := 0
	for _, line := range strings.Split(haystack, "\n") {
		if strings.Contains(line, needle) {
			n++
		}
	}
	return n
}

var _ = fmt.Sprintf // keep fmt imported for future diagnostics