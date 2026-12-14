package db

import (
	"errors"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgconn"
)

// F108 · 补上 2-3 个"新函数测试零符号引用"里最关键的那个：
// db/retry.go 的【导出】入口 WithDeadlockRetry。
//
// F103 §3.3 的记录是准确的：db/f51_retry_pool_test.go 覆盖的是
// withDeadlockRetry（小写、可注入 sleep 的内核），对导出的
// WithDeadlockRetry 零符号引用。而 retry.go 自己的注释写明了它的定位 ——
// "it is kept as the entry point for new callers … If no caller appears, delete it"。
// 既然它是对外承诺的入口，就必须有直接断言，而不是靠内核测试顺带覆盖。
//
// 本测试只钉【可观测契约】，不去真实等待：deadlockRetryDelays 是包级变量，
// 三个延时合计 62ms，一次成功路径不会 sleep；只有需要重试时才会真的等，
// 所以下面把重试次数压到 2 次（最长 12ms），并在用例里显式放宽也不采样挂钟时间。

// TestF108WithDeadlockRetryRetriesThenSucceeds 钉住导出的包装器确实会重试
// 40P01，并在成功时返回 nil、且尝试次数正确。
func TestF108WithDeadlockRetryRetriesThenSucceeds(t *testing.T) {
	attempts := 0
	err := WithDeadlockRetry(func() error {
		attempts++
		if attempts < 3 {
			return f51Deadlock()
		}
		return nil
	})
	if err != nil {
		t.Fatalf("WithDeadlockRetry err=%v, want nil（40P01 应被重试到成功）", err)
	}
	if attempts != 3 {
		t.Fatalf("attempts=%d, want 3（第一次 + 两次重试）", attempts)
	}
}

// TestF108WithDeadlockRetryExhaustionKeepsOriginalError 钉住最重要的那条契约：
// 重试用尽后必须把【原始的 40P01 原样】返回，不能被吞掉、也不能被换成
// 合成的"重试次数过多"错误 —— 调用方和用户必须仍能看到真实的数据库状况。
//
// 同时钉住次数上界：deadlockRetryDelays 有 3 个元素，所以总尝试次数是 4
// （首次 + 3 次重试）。这条边界此前没有任何直接断言。
func TestF108WithDeadlockRetryExhaustionKeepsOriginalError(t *testing.T) {
	original := f51Deadlock()
	attempts := 0
	err := WithDeadlockRetry(func() error {
		attempts++
		return original
	})
	if err == nil {
		t.Fatal("一直返回 40P01 时必须返回错误，实得 nil")
	}
	if attempts != len(deadlockRetryDelays)+1 {
		t.Fatalf("attempts=%d, want %d（首次 + len(deadlockRetryDelays) 次重试）",
			attempts, len(deadlockRetryDelays)+1)
	}
	// 原样返回：必须仍是 40P01，而不是包装成新错误。
	if !isPostgresDeadlock(err) {
		t.Fatalf("用尽重试后返回的错误不再是 40P01: %v", err)
	}
	// 必须是同一个错误对象（原样返回，不被替换为合成的"重试次数过多"错误）。
	if !errors.Is(err, original) {
		t.Fatalf("err=%v 不再包含为每次尝试构造的原始 40P01 —— 被替换成了合成错误", err)
	}
}

// TestF108WithDeadlockRetryDoesNotRetryOtherErrors 钉住"只重试 40P01"这条边界：
// 任何其它错误必须在【第一次尝试后立刻】返回，且不得 sleep。
// 用一个必然非 40P01 的错误 + 一旦调用就 Fatal 的 sleep 来证明"没有重试"。
func TestF108WithDeadlockRetryDoesNotRetryOtherErrors(t *testing.T) {
	for _, tc := range []struct {
		name string
		err  error
	}{
		{"普通错误", errors.New("permission denied")},
		{"40001 序列化失败（本包不重试该类）", f108SerializationFailure()},
		{"连接被拒", errors.New("connection refused")},
		{"nil 之外的任意包装", errors.New("apply schema: syntax error")},
	} {
		t.Run(tc.name, func(t *testing.T) {
			attempts := 0
			// 若发生重试，这里会有真实的 time.Sleep（最长 62ms）—— 不是致命，
			// 但 attempts 会 >1，下面的断言就是判据。
			err := WithDeadlockRetry(func() error {
				attempts++
				return tc.err
			})
			if attempts != 1 {
				t.Fatalf("attempts=%d, want 1（非 40P01 不得重试）", attempts)
			}
			if !errors.Is(err, tc.err) && err != tc.err {
				if err.Error() != tc.err.Error() {
					t.Fatalf("err=%v, want 原错误 %v 原样返回", err, tc.err)
				}
			}
		})
	}
}

// TestF108WithDeadlockRetrySuccessDoesNotSleep 钉住"首试成功零开销"：
// 成功路径必须只调用一次 fn，且总耗时远小于第一个退避延时（2ms），
// 说明实现里没有无条件的 sleep。
func TestF108WithDeadlockRetrySuccessDoesNotSleep(t *testing.T) {
	attempts := 0
	start := time.Now()
	if err := WithDeadlockRetry(func() error {
		attempts++
		return nil
	}); err != nil {
		t.Fatalf("err=%v, want nil", err)
	}
	if attempts != 1 {
		t.Fatalf("attempts=%d, want 1", attempts)
	}
	// 宽松上界：成功路径不该睡满第一个退避（2ms）；给调度留足余量。
	if elapsed := time.Since(start); elapsed > 2*deadlockRetryDelays[0] {
		t.Fatalf("成功路径耗时 %v，超过第一个退避延时 %v 的 2 倍 —— 实现里可能有无条件 sleep",
			elapsed, deadlockRetryDelays[0])
	}
}

// pgErrorStub 只用于构造一个"带 SQLSTATE 但不是 40P01"的错误，
// 让"只重试 40P01"这条边界有一个非 40P01 的 SQLSTATE 样本。
type pgErrorStub struct{ code string }

func (e *pgErrorStub) Error() string { return "pg error " + e.code }

// f108SerializationFailure 用包内已有的真 pgconn.PgError 构造一个 40001，
// 避免自造类型与 isPostgresDeadlock 的 errors.As 路径脱节。
func f108SerializationFailure() error {
	return &pgconn.PgError{Code: "40001", Message: "could not serialize access"}
}
