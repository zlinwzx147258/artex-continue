package llmpool

import (
	"errors"
	"testing"

	"github.com/Autumn-27/norma/llm"
)

// =============================================================================
// F217 / R209 · P1：口径分裂的另一半是**大小写**，F211 只统一了正则
//
// F211/R193 把两处正则统一成同一个字面量 `status (\d{3})\b`，并写了
// TestF211StatusCaliberMatchesLLM 锁住它 —— 但那个用例**全小写**，于是两处
// 之间剩下的唯一差异（llm.HTTPStatus 先 ToLower，llmpool.statusOf 没有）
// 完全没有被覆盖，套件全绿而缺陷仍在。
//
// R209 实测：
//
//	"STATUS 403: SUBSCRIPTION_NOT_FOUND"
//	  llm.HTTPStatus   → 403  / ClassifyForbidden = permanent
//	  llmpool.statusOf → 0    / isHardFailure     = false     ← 相反
//
// 本文件补的就是这个盲区：同样的样本，大写、首字母大写、全小写各跑一遍。
// =============================================================================

// 五个判定点里属于这两处的行为级断言：对同一批错误，llmpool.statusOf 与
// llm.HTTPStatus 必须给出同一个状态码 —— **与大小写无关**。
//
// 修复前 `STATUS 403: ...` / `Status 403: ...` 这几条红（statusOf=0）。
func TestF217StatusCaliberIsCaseInsensitive(t *testing.T) {
	cases := []struct {
		msg  string
		want int
	}{
		// R209 的实测样本：三种大小写必须同值
		{`STATUS 403: SUBSCRIPTION_NOT_FOUND`, 403},
		{`Status 403: SUBSCRIPTION_NOT_FOUND`, 403},
		{`status 403: SUBSCRIPTION_NOT_FOUND`, 403},
		// 其余状态码同样不得因大小写而变
		{`STATUS 402: no credit`, 402},
		{`Status 429: rate_limit_error`, 429},
		{`STATUS 500: internal`, 500},
		{`HTTP: STATUS 403: x`, 403},
		// F211 的护栏必须仍然成立：四位数不是状态码，大写也一样
		{`STATUS 40301: {"code":"SUBSCRIPTION_NOT_FOUND"}`, 0},
		{`Status 4030: nope`, 0},
		// 只认**第一条** status：正文里回显的上游状态不得翻案
		{`STATUS 429: upstream peer said STATUS 403: subscription required`, 429},
		// 无状态码
		{`DIAL TCP: CONNECTION RESET BY PEER`, 0},
	}
	for _, c := range cases {
		err := errors.New(c.msg)
		got, upstream := statusOf(err), llm.HTTPStatus(err)
		if got != upstream {
			t.Errorf("口径分裂: %q -> llmpool.statusOf=%d, llm.HTTPStatus=%d（必须相等）", c.msg, got, upstream)
		}
		if got != c.want {
			t.Errorf("%q -> statusOf=%d, want %d", c.msg, got, c.want)
		}
	}
}

// P1 的业务后果：同一个大写 403，熔断层与 llm 层必须给出同一个结论。
//
// 修复前：llm 层 ClassifyForbidden=permanent（正文含 subscription），
// 但 statusOf 读 0 → isHardFailure 走不到 403 分支 → false。
// 一条错误，两个相反结论 —— 正是 R193 追的那个形状，只是换了维度。
func TestF217Uppercase403IsHardInBothLayers(t *testing.T) {
	for _, msg := range []string{
		`STATUS 403: SUBSCRIPTION_NOT_FOUND`,
		`Status 403: SUBSCRIPTION_NOT_FOUND`,
		`status 403: SUBSCRIPTION_NOT_FOUND`,
	} {
		err := errors.New(msg)
		if kind := llm.ClassifyForbidden(err); kind != llm.ForbiddenPermanent {
			t.Fatalf("%q: ClassifyForbidden=%v, want permanent（样本前提）", msg, kind)
		}
		if !isHardFailure(err) {
			t.Errorf("%q: isHardFailure=false，但 llm 层判 permanent —— 两处结论相反", msg)
		}
	}
}

// =============================================================================
// F217 / R209 · P2：isHardFailure(nil) 不得 panic
//
// statusOf 无条件下解引用 err，所以 isHardFailure(nil) 会 nil-deref。今天三个
// 调用点都被 shouldFailover 的 nil 前置检查挡住，但这把安全放在调用方而不是
// 函数自己身上 —— 正是「潜在地雷」：新增一个调用点就炸。
// =============================================================================

func TestF217IsHardFailureNilDoesNotPanic(t *testing.T) {
	if got := isHardFailure(nil); got {
		t.Errorf("isHardFailure(nil) = true, want false（nil 没有状态码，不构成硬失败）")
	}
}

// 同级守卫的一致性：这一族判定函数都自带 nil 检查，不依赖调用方。
// 只断言 isHardFailure 会漏掉「别人都加、只有它没加」的一半证据。
func TestF217NilGuardsMatchSiblings(t *testing.T) {
	if shouldFailover(t.Context(), nil) {
		t.Error("shouldFailover(nil) = true, want false")
	}
	if code := llm.HTTPStatus(nil); code != 0 {
		t.Errorf("llm.HTTPStatus(nil) = %d, want 0", code)
	}
	if kind := llm.ClassifyForbidden(nil); kind != llm.ForbiddenUnknown {
		t.Errorf("llm.ClassifyForbidden(nil) = %v, want unknown", kind)
	}
}
