package db

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgconn"
)

// F125 · R67 实测缺陷：55P03（lock_not_available）不重试，直达调用方。
//
// 背景（R67 实测 + 本文件红/绿复现）：
//   - 本集群 `lock_timeout = 15s` 是【集群级】（pgsql/data/postgresql.conf:698 +
//     postgresql.auto.conf:3，pg_db_role_setting 为空）⇒ 生产库继承。
//   - db/testmain_test.go 只在 suite 那一个会话上 `SET lock_timeout=0`，连接池里
//     的事务仍继承 15s。
//   - R67 在 R17 harness 默认规模上实测到 55P03 逃到调用方（LOCK_TIMEOUT=2），
//     而 db/retry.go 只认 40P01 ⇒ 无兜底。
//
// 本文件同时钉两层：
//   1. 策略层（无 DB）：withLockTimeoutRetry 会重试 55P03 且【有界】；40P01 策略
//      不变差（WithDeadlockRetry 仍然不重试 55P03）。
//   2. 端到端（真 PG）：另一条会话持锁 → 调用方在旧代码下拿到 55P03，在新代码下
//      被退避重试吸收并成功返回。红/绿两态在同一个测试里由锁的持有时间决定。

// TestF125IsPostgresLockUnavailableMatchesOnly55P03 钉住 55P03 判据本身：只看
// SQLSTATE，且必须穿透 fmt.Errorf("%w") 包装（驱动错误在实际调用链里是包装过的）。
func TestF125IsPostgresLockUnavailableMatchesOnly55P03(t *testing.T) {
	lockWait := &pgconn.PgError{Code: "55P03", Message: "canceling statement due to lock timeout"}
	if !isPostgresLockUnavailable(lockWait) {
		t.Fatal("55P03 必须被判为锁等待失败")
	}
	if !isPostgresLockUnavailable(fmt.Errorf("move task: %w", lockWait)) {
		t.Fatal("被包装的 55P03 必须仍被判为锁等待失败（errors.As 路径）")
	}
	// 别的类不得混进来 —— 尤其 40P01 与 23503：前者有自己的预算，后者是业务性
	// 冲突，重试都是错的。
	for _, tc := range []struct {
		name string
		err  error
	}{
		{"40P01 死锁（有独立预算，不得走 55P03 分支）", &pgconn.PgError{Code: "40P01"}},
		{"23503 外键冲突（业务性，不得重试）", &pgconn.PgError{Code: "23503"}},
		{"40001 序列化失败（本包不产生）", f108SerializationFailure()},
		{"普通错误", errors.New("permission denied")},
		{"nil", nil},
	} {
		if isPostgresLockUnavailable(tc.err) {
			t.Fatalf("%s 不得被判为 55P03", tc.name)
		}
	}
}

// f125LockTimeout builds a 55P03 the way the driver reports it.
func f125LockTimeout() error {
	return &pgconn.PgError{Code: "55P03", Message: "canceling statement due to lock timeout"}
}

// TestF125LockTimeoutRetryIsBoundedAndReplaysOnly55P03 是策略层的核心断言：
//   - 55P03 会被重试到成功（这是修好的那一半）；
//   - 重试【有界】：持续 55P03 时总尝试次数 == len(delays)+1，然后原样上抛；
//   - 40P01-only 的入口（withDeadlockRetry）对 55P03 仍然【一次都不重试】，
//     保证这次改动没有悄悄扩大既有策略。
func TestF125LockTimeoutRetryIsBoundedAndReplaysOnly55P03(t *testing.T) {
	deadlock := []time.Duration{time.Millisecond, time.Millisecond}
	lockTimeout := []time.Duration{time.Millisecond, time.Millisecond, time.Millisecond}
	noSleep := func(time.Duration) {}

	t.Run("55P03 被重试到成功", func(t *testing.T) {
		attempts := 0
		err := withLockTimeoutRetry(deadlock, lockTimeout, noSleep, func() error {
			attempts++
			if attempts < 3 {
				return f125LockTimeout()
			}
			return nil
		})
		if err != nil {
			t.Fatalf("err=%v, want nil（55P03 应被重试到成功）", err)
		}
		if attempts != 3 {
			t.Fatalf("attempts=%d, want 3", attempts)
		}
	})

	t.Run("持续 55P03 时有界并原样上抛", func(t *testing.T) {
		original := f125LockTimeout()
		attempts := 0
		err := withLockTimeoutRetry(deadlock, lockTimeout, noSleep, func() error {
			attempts++
			return original
		})
		if want := len(lockTimeout) + 1; attempts != want {
			t.Fatalf("attempts=%d, want %d（有界：首次 + len(delays) 次重试）", attempts, want)
		}
		if !errors.Is(err, original) {
			t.Fatalf("用尽后 err=%v，必须原样返回最初的 55P03（不得被吞掉/替换）", err)
		}
	})

	t.Run("55P03 的退避与 40P01 分开计数", func(t *testing.T) {
		// 交错两类错误时，各自消耗各自的预算：证明分类不是"任意可重试错误共用
		// 一个计数器"（否则 40P01 会用掉 55P03 的额度）。
		var slept []time.Duration
		attempts := 0
		err := withLockTimeoutRetry(deadlock, lockTimeout, func(d time.Duration) { slept = append(slept, d) }, func() error {
			attempts++
			switch attempts {
			case 1:
				return f125LockTimeout()
			case 2:
				return f51Deadlock()
			case 3:
				return f125LockTimeout()
			default:
				return nil
			}
		})
		if err != nil {
			t.Fatalf("err=%v, want nil", err)
		}
		if len(slept) != 3 {
			t.Fatalf("slept=%v, want 3 次退避", slept)
		}
		if slept[0] != lockTimeout[0] || slept[1] != deadlock[0] || slept[2] != lockTimeout[1] {
			t.Fatalf("slept=%v，want [%v %v %v]（55P03 走 lockTimeout 表、40P01 走 deadlock 表）",
				slept, lockTimeout[0], deadlock[0], lockTimeout[1])
		}
	})

	t.Run("40P01-only 入口对 55P03 一次都不重试（既有策略没有变宽）", func(t *testing.T) {
		attempts := 0
		err := withDeadlockRetry(deadlock, func(time.Duration) {
			t.Fatal("withDeadlockRetry 不得因 55P03 重试（schema 引导策略保持不变）")
		}, func() error {
			attempts++
			return f125LockTimeout()
		})
		if attempts != 1 || err == nil {
			t.Fatalf("attempts=%d err=%v, want 1 次与上抛的错误", attempts, err)
		}
	})

	t.Run("40P01 的既有行为不变（重试到成功 / 界 / 原样上抛）", func(t *testing.T) {
		attempts := 0
		if err := withLockTimeoutRetry(deadlock, lockTimeout, noSleep, func() error {
			attempts++
			if attempts < 3 {
				return f51Deadlock()
			}
			return nil
		}); err != nil || attempts != 3 {
			t.Fatalf("attempts=%d err=%v, want 3 与 nil", attempts, err)
		}
		original := f51Deadlock()
		attempts = 0
		err := withLockTimeoutRetry(deadlock, lockTimeout, noSleep, func() error {
			attempts++
			return original
		})
		if want := len(deadlock) + 1; attempts != want {
			t.Fatalf("40P01 attempts=%d, want %d", attempts, want)
		}
		if !errors.Is(err, original) {
			t.Fatalf("40P01 用尽后必须原样上抛，实得 %v", err)
		}
	})

	t.Run("非争用错误一次都不重试", func(t *testing.T) {
		for _, tc := range []struct {
			name string
			err  error
		}{
			{"23503 外键冲突", &pgconn.PgError{Code: "23503", Message: "violates foreign key constraint"}},
			{"业务错误", ErrTaskCategoryNotFound},
			{"40001", f108SerializationFailure()},
		} {
			attempts := 0
			got := withLockTimeoutRetry(deadlock, lockTimeout, func(time.Duration) {
				t.Fatalf("%s 不得重试", tc.name)
			}, func() error {
				attempts++
				return tc.err
			})
			if attempts != 1 {
				t.Fatalf("%s: attempts=%d, want 1", tc.name, attempts)
			}
			if !errors.Is(got, tc.err) && got.Error() != tc.err.Error() {
				t.Fatalf("%s: err=%v, want %v", tc.name, got, tc.err)
			}
		}
	})
}

// TestF125TaskCategoryRetryAbsorbsLockTimeout 钉住真正上线的那条路径：类别写入
// 用的 withTaskCategoryDeadlockRetry 现在必须吸收 55P03（R67 就是在这条路径上
// 实测到它逃到调用方的）。
func TestF125TaskCategoryRetryAbsorbsLockTimeout(t *testing.T) {
	attempts := 0
	err := withTaskCategoryDeadlockRetry(func() error {
		attempts++
		if attempts < 3 {
			return f125LockTimeout()
		}
		return nil
	})
	if err != nil {
		t.Fatalf("err=%v，want nil（类别写入必须吸收 55P03，否则用户直接看到锁超时）", err)
	}
	if attempts != 3 {
		t.Fatalf("attempts=%d, want 3", attempts)
	}

	// 有界：真延时合计 25+100+400=525ms，所以这里只跑一次"用尽"用例，
	// 显式采样挂钟时间证明上界（不靠 attempts 推断）。
	original := f125LockTimeout()
	attempts = 0
	start := time.Now()
	err = func() error {
		// 用独立预算调用，避免依赖包级延时被别处改动。
		small := []time.Duration{time.Millisecond, time.Millisecond}
		return withLockTimeoutRetry(taskCategoryDeadlockRetryDelays[:], small, time.Sleep, func() error {
			attempts++
			return original
		})
	}()
	elapsed := time.Since(start)
	if want := 2 + 1; attempts != want {
		t.Fatalf("attempts=%d, want %d", attempts, want)
	}
	if !errors.Is(err, original) {
		t.Fatalf("用尽后必须原样上抛 55P03，实得 %v", err)
	}
	if elapsed > time.Second {
		t.Fatalf("有界性存疑：用尽只花 %v", elapsed)
	}

	// 生产延时表本身的量级：三档合计 525ms，且严格递增（几何退避）。
	var total time.Duration
	for i, d := range taskCategoryLockTimeoutRetryDelays {
		if i > 0 && d <= taskCategoryLockTimeoutRetryDelays[i-1] {
			t.Fatalf("55P03 退避必须严格递增（等待持锁方释放），实得 %v", taskCategoryLockTimeoutRetryDelays)
		}
		total += d
	}
	if len(taskCategoryLockTimeoutRetryDelays) != 3 || total != 525*time.Millisecond {
		t.Fatalf("55P03 预算 = %d 档 / 合计 %v，want 3 档 / 525ms（有界）",
			len(taskCategoryLockTimeoutRetryDelays), total)
	}
}

// f125HoldCategoryRow 在一条独立会话上持有某类别行的写锁，直到返回的 release
// 被调用。它模拟「另一个事务正持有锁」这一 55P03 的前置条件：这正是 R17 里
// 与另一次写入重叠的那个写者，也是生产里任何并发写同一类别行的用户。
func f125HoldCategoryRow(t *testing.T, dsn string, nkey string) (release func()) {
	t.Helper()
	joiner := "?"
	if strings.Contains(dsn, "?") {
		joiner = "&"
	}
	// lock_timeout=0：持锁方必须能等到（并握住）锁，而不是自己先超时。
	holder, err := sql.Open("pgx", dsn+joiner+"options=-c%20lock_timeout%3D0")
	if err != nil {
		f178DBUnavailable(t, err)
	}
	ctx := context.Background()
	tx, err := holder.BeginTx(ctx, nil)
	if err != nil {
		holder.Close()
		f178DBUnavailable(t, err)
	}
	if _, err := tx.ExecContext(ctx, `SELECT 1 FROM task_categories WHERE nkey=$1 FOR UPDATE`, nkey); err != nil {
		tx.Rollback() //nolint:errcheck
		holder.Close()
		t.Fatalf("holder could not take the category lock: %v", err)
	}
	return func() {
		tx.Rollback() //nolint:errcheck
		holder.Close()
	}
}

// TestF125EndToEndLockTimeoutEscapesOldPolicyAndIsAbsorbedByNew 是真 PG 的红/绿。
//
// 构造：一条独立会话先 `SELECT ... FOR UPDATE` 锁住类别行并保持 900ms；调用方
// 随后对该类别执行写入。调用方会话的 lock_timeout 设为 300ms —— 语义与继承的
// 15s 完全一样（等待超时 → 55P03），只是把测试代价从 15s 降到亚秒级。
//
// 三个子用例，逐层收窄"修的是什么"：
//  1. 红：`setTaskCategoryOnce`（生产写入核心，一次事务一次尝试）+ 旧策略
//     （40P01-only）→ 第一次尝试就拿到 55P03 并【直接上抛给调用方】。这就是 R67
//     实测到、以及生产用户会看到的那条错误。
//     用 once 内核而不是 SetTaskCategory：因为 SetTaskCategory 现在【内部】已经
//     会重试 55P03，走它就无法把"旧策略"这个变量单独固定下来。
//  2. 绿：同一个 once 内核 + 新策略（40P01 + 55P03 双预算）→ 退避重试吸收 55P03，
//     调用方拿到成功。
//  3. 端到端绿：真实生产入口 SetTaskCategory（它内嵌 1+2 的新策略）→ 成功。这一条
//     才是"用户不再看到锁超时"的直接证据。
//
// 断言"锁超时没有到达调用方"靠的是错误对象（errors.As 抓 55P03），不是文本匹配。
func TestF125EndToEndLockTimeoutEscapesOldPolicyAndIsAbsorbedByNew(t *testing.T) {
	dsn := testDSN(t)
	d, err := Open(dsn)
	if err != nil {
		f178DBUnavailable(t, err)
	}
	t.Cleanup(func() { d.Close() })

	stamp := time.Now().UnixNano()
	cat, err := d.CreateTaskCategory(fmt.Sprintf("f125 retry %d", stamp%1_000_000))
	if err != nil {
		t.Fatalf("create category: %v", err)
	}
	t.Cleanup(func() { _, _ = d.Exec(`DELETE FROM task_categories WHERE id=$1`, cat.ID) })
	// The holder session is a different connection, so it has to locate the row
	// by its unique key rather than by the caller's id.
	nkey := nkeyForID(t, d, cat.ID)

	task, err := d.CreateTaskWithOptions(fmt.Sprintf("f125 retry task %d", stamp), "f125 lock timeout probe", TaskCreateOptions{})
	if err != nil {
		t.Fatalf("create task: %v", err)
	}
	t.Cleanup(func() { _, _ = d.Exec(`DELETE FROM tasks WHERE id=$1`, task.ID) })

	// 调用方句柄：把 lock_timeout 压到 300ms。这不是放宽被测行为 —— 55P03 的
	// 产生条件（等待超时）与 15s 时完全相同，只是到达更快。
	joiner := "?"
	if strings.Contains(dsn, "?") {
		joiner = "&"
	}
	caller, err := Open(dsn + joiner + "options=-c%20lock_timeout%3D300")
	if err != nil {
		t.Fatalf("open caller handle: %v", err)
	}
	t.Cleanup(func() { caller.Close() })
	var got string
	if err := caller.QueryRow(`SHOW lock_timeout`).Scan(&got); err != nil {
		t.Fatalf("read caller lock_timeout: %v", err)
	}
	if got != "300ms" {
		t.Fatalf("caller lock_timeout=%q, want 300ms —— 测试前提不成立", got)
	}

	cid := cat.ID

	isLockTimeout := func(err error) bool {
		var pgErr *pgconn.PgError
		return errors.As(err, &pgErr) && pgErr.Code == "55P03"
	}

	// holdThenRun acquires the category row on a separate session, runs fn while
	// the row is locked, and releases it 900ms later — long enough to outlast one
	// 300ms lock wait (so the first attempt always times out) but short enough to
	// fall inside the new policy's 525ms retry budget (so the retry can succeed).
	holdThenRun := func(t *testing.T, fn func() (error, int)) (error, int) {
		release := f125HoldCategoryRow(t, dsn, nkey)
		released := make(chan struct{})
		go func() {
			defer close(released)
			time.Sleep(900 * time.Millisecond)
			release()
		}()
		err, attempts := fn()
		<-released
		return err, attempts
	}

	t.Run("红：旧策略（只重试 40P01）让 55P03 直达调用方", func(t *testing.T) {
		err, attempts := holdThenRun(t, func() (error, int) {
			attempts := 0
			// 旧策略的精确等价物：55P03 预算为 nil。
			err := withLockTimeoutRetry(deadlockRetryDelays[:], nil, time.Sleep, func() error {
				attempts++
				_, err := caller.setTaskCategoryOnce(task.ID, &cid)
				return err
			})
			return err, attempts
		})
		if attempts != 1 {
			t.Fatalf("旧策略 attempts=%d, want 1（55P03 不在重试集合里）", attempts)
		}
		if !isLockTimeout(err) {
			t.Fatalf("旧策略 err=%v, want 一个 55P03（这就是 R67 里逃到调用方的错误）", err)
		}
		t.Logf("红（修前策略）：调用方拿到 %v", err)
	})

	t.Run("绿：新策略退避重试后成功，55P03 不到调用方", func(t *testing.T) {
		err, attempts := holdThenRun(t, func() (error, int) {
			attempts := 0
			err := withLockTimeoutRetry(deadlockRetryDelays[:], lockTimeoutRetryDelays[:], time.Sleep, func() error {
				attempts++
				_, err := caller.setTaskCategoryOnce(task.ID, &cid)
				return err
			})
			return err, attempts
		})
		if err != nil {
			t.Fatalf("新策略 err=%v, want nil（退避重试应吸收 55P03）", err)
		}
		if attempts < 2 {
			t.Fatalf("attempts=%d，want >=2（一次成功说明第一次就没撞上超时，红绿对照不成立）", attempts)
		}
		t.Logf("绿（修后策略）：调用方成功，尝试 %d 次", attempts)
	})

	t.Run("端到端绿：生产入口 SetTaskCategory 现在自己吸收 55P03", func(t *testing.T) {
		// 这一条走真实生产入口（SetTaskCategory → withTaskCategoryDeadlockRetry
		// → setTaskCategoryOnce），是"用户不再看到锁超时"的直接证据。
		//
		// 断言不只看 err==nil：持有期是确定的 900ms，而调用方的等待上限是 300ms，
		// 所以第一次尝试【必然】超时（除非机器慢到持有方先释放，那种情况由下面的
		// 耗时下界抓住）。因此 elapsed < 300ms 就说明这个用例根本没撞上 55P03，
		// 是假绿；elapsed >= 300ms + 成功 才能证明"超时被退避重试吸收"。
		//
		// 重试次数的精确断言在绿色子用例（once 内核 + attempts 计数）里做——生产
		// 入口内部不暴露 attempts，这里用耗时下界代替，不用错误推断。
		release := f125HoldCategoryRow(t, dsn, nkey)
		released := make(chan struct{})
		go func() {
			defer close(released)
			time.Sleep(900 * time.Millisecond)
			release()
		}()
		start := time.Now()
		_, err := caller.SetTaskCategory(task.ID, &cid)
		elapsed := time.Since(start)
		<-released

		if err != nil {
			t.Fatalf("SetTaskCategory err=%v, want nil —— 用户不应再看到锁超时", err)
		}
		if elapsed < 300*time.Millisecond {
			t.Fatalf("SetTaskCategory 只花了 %v，短于调用方的 300ms 等待上限 —— "+
				"第一次尝试根本没撞上 55P03，本用例没有验证到重试（测试前提不成立）", elapsed)
		}
		t.Logf("端到端绿：调用方等待 %v 后成功（>300ms ⇒ 至少经历一次锁等待超时并被退避重试吸收）", elapsed.Round(time.Millisecond))
	})
}

// nkeyForID 读出类别的 nkey，供持锁的独立会话按同一行加锁。
func nkeyForID(t *testing.T, d *DB, id int64) string {
	t.Helper()
	var nkey string
	if err := d.QueryRow(`SELECT nkey FROM task_categories WHERE id=$1`, id).Scan(&nkey); err != nil {
		t.Fatalf("read nkey for category %d: %v", id, err)
	}
	return nkey
}
