package db

// =====================================================================
// R67 · F111 咨询锁语义验证（无 -race 的定向断言）
//
// db/assets.go 的 MutateAssetsBatch 注释把「锁不会被 SAVEPOINT 回滚释放」当作
// 正确性的**前提**，而不是可选项：
//
//   "withCompanyScopeMutation takes the company-scope advisory lock BEFORE this
//    function creates any savepoint. A subtransaction rollback only releases locks
//    acquired inside that subtransaction, so ROLLBACK TO SAVEPOINT on a failed item
//    does not drop the batch-wide lock (verified directly against pg_locks) ...
//    Taking the lock inside a per-item savepoint would silently drop the mutex on
//    the first failed asset."
//
// 这段推理如果错了，N 条批量写里第一条失败的资产就会把公司范围的互斥丢掉，
// 后面的项在「没有互斥」的状态下并发写同一 company —— 是静默的一致性缺陷。
//
// 本文件直接向 PostgreSQL 求证这两条：
//   A. SAVEPOINT 之前取的 xact 咨询锁 → ROLLBACK TO SAVEPOINT 之后**仍然持有**；
//   B. SAVEPOINT 之内取的 xact 咨询锁 → ROLLBACK TO SAVEPOINT 之后**已被释放**。
//
// 探针用**另一条连接**上的 pg_try_advisory_lock 判断锁是否被持有（同会话内
// 自己的锁永远可见，无法区分，所以必须换连接）。
// =====================================================================

import (
	"context"
	"testing"
)

// r67HoldsLock 在一条独立连接上探测 xact 咨询锁是否被别的会话持有。
// 返回 true 表示「已被持有」（即对方还没释放）。
//
// 用会话级 pg_try_advisory_lock 探测：它和 xact 版共用同一把锁空间，
// 拿得到就说明没人持有，立刻在**同一条连接**上解锁，不留残留。
func r67HoldsLock(t *testing.T, d *DB, key int64) bool {
	t.Helper()
	ctx := context.Background()
	conn, err := d.Conn(ctx)
	if err != nil {
		t.Fatalf("取探测连接失败: %v", err)
	}
	defer conn.Close()

	var got bool
	if err := conn.QueryRowContext(ctx, `SELECT pg_try_advisory_lock($1)`, key).Scan(&got); err != nil {
		t.Fatalf("探测锁失败: %v", err)
	}
	if got {
		if _, err := conn.ExecContext(ctx, `SELECT pg_advisory_unlock($1)`, key); err != nil {
			t.Fatalf("探测后解锁失败（会污染后续用例）: %v", err)
		}
		return false
	}
	return true
}

// r67AdvisoryKey 给本文件用一组不与生产键冲突的测试键。
// 生产占用：7337741001(schema) / 7337741003(company) / 7337741004(evidence) / 7337741010。
func r67AdvisoryKey(n int64) int64 { return 9900000000 + n }

func TestR67F111AdvisoryLockSurvivesSavepointRollback(t *testing.T) {
	d, err := Open(testDSN(t))
	if err != nil {
		f178DBUnavailable(t, err)
	}
	defer d.Close()

	ctx := context.Background()
	key := r67AdvisoryKey(1)

	// 前置：确保没人持有。
	if r67HoldsLock(t, d, key) {
		t.Fatalf("前置条件不成立：锁 %d 已被别人持有", key)
	}

	// 独占一条连接，手工扮演 withCompanyScopeMutation + MutateAssetsBatch 的语句序：
	//   BEGIN → pg_advisory_xact_lock → SAVEPOINT → (失败) ROLLBACK TO SAVEPOINT
	conn, err := d.Conn(ctx)
	if err != nil {
		t.Fatalf("取连接失败: %v", err)
	}
	defer conn.Close()

	if _, err := conn.ExecContext(ctx, `BEGIN`); err != nil {
		t.Fatal(err)
	}
	if _, err := conn.ExecContext(ctx, `SELECT pg_advisory_xact_lock($1)`, key); err != nil {
		t.Fatal(err)
	}
	if _, err := conn.ExecContext(ctx, `SAVEPOINT r67_sp`); err != nil {
		t.Fatal(err)
	}
	// 让子事务内发生一次真实错误（模拟 item 写入失败），再回滚到保存点。
	// 1/0 会中止子事务，正是 MutateAssetsBatch 里 itemErr != nil 的形态。
	if _, err := conn.ExecContext(ctx, `SELECT 1/0`); err == nil {
		t.Fatal("期望 1/0 报错以中止子事务")
	}
	if _, err := conn.ExecContext(ctx, `ROLLBACK TO SAVEPOINT r67_sp`); err != nil {
		t.Fatalf("ROLLBACK TO SAVEPOINT 失败: %v", err)
	}

	// 核心断言 A：锁必须仍然被持有。
	if !r67HoldsLock(t, d, key) {
		t.Fatalf("断言A 破：SAVEPOINT 之前取的 xact 咨询锁在 ROLLBACK TO SAVEPOINT 之后被释放了 —— "+
			"MutateAssetsBatch 的「批量互斥」前提不成立，第一条失败的资产就会丢掉公司范围互斥（锁键 %d）", key)
	}
	t.Logf("断言A ✓ 锁在 SAVEPOINT 之前取得，ROLLBACK TO SAVEPOINT 之后仍被持有")

	if _, err := conn.ExecContext(ctx, `COMMIT`); err != nil {
		t.Fatal(err)
	}
	// 事务结束后锁必须释放（xact 锁随事务结束）。
	if r67HoldsLock(t, d, key) {
		t.Fatalf("COMMIT 之后锁 %d 仍被持有（xact 锁应随事务结束释放）", key)
	}
	t.Logf("断言A' ✓ COMMIT 后锁随事务释放")
}

func TestR67F111AdvisoryLockInsideSavepointIsReleased(t *testing.T) {
	d, err := Open(testDSN(t))
	if err != nil {
		f178DBUnavailable(t, err)
	}
	defer d.Close()

	ctx := context.Background()
	key := r67AdvisoryKey(2)

	if r67HoldsLock(t, d, key) {
		t.Fatalf("前置条件不成立：锁 %d 已被别人持有", key)
	}

	conn, err := d.Conn(ctx)
	if err != nil {
		t.Fatalf("取连接失败: %v", err)
	}
	defer conn.Close()

	// 反向用例：把锁取在 SAVEPOINT **之内**，回滚保存点后锁应被释放。
	// 这正是 F111 注释警告的「错误写法」，用来证明判据对方向敏感 ——
	// 若这一条也「仍然持有」，说明上面的断言 A 其实测不出任何东西。
	if _, err := conn.ExecContext(ctx, `BEGIN`); err != nil {
		t.Fatal(err)
	}
	if _, err := conn.ExecContext(ctx, `SAVEPOINT r67_sp2`); err != nil {
		t.Fatal(err)
	}
	if _, err := conn.ExecContext(ctx, `SELECT pg_advisory_xact_lock($1)`, key); err != nil {
		t.Fatal(err)
	}
	// 先确认此刻确实持有（否则下面的断言毫无意义）。
	if !r67HoldsLock(t, d, key) {
		t.Fatalf("子事务内取锁后探测不到持有，用例无意义（锁键 %d）", key)
	}
	if _, err := conn.ExecContext(ctx, `ROLLBACK TO SAVEPOINT r67_sp2`); err != nil {
		t.Fatalf("ROLLBACK TO SAVEPOINT 失败: %v", err)
	}

	// 核心断言 B：子事务内取的锁随子事务回滚被释放。
	if r67HoldsLock(t, d, key) {
		t.Fatalf("断言B 破：SAVEPOINT 之内取的 xact 咨询锁在 ROLLBACK TO SAVEPOINT 之后**仍被持有** —— "+
			"那么断言A 就没有区分力（锁键 %d），F111 的推理需要重新审视", key)
	}
	t.Logf("断言B ✓ 锁在 SAVEPOINT 之内取得，ROLLBACK TO SAVEPOINT 之后已被释放" +
		"（证明判据对「锁的取得位置」敏感，断言A 有效）")

	if _, err := conn.ExecContext(ctx, `ROLLBACK`); err != nil {
		t.Fatal(err)
	}
}
