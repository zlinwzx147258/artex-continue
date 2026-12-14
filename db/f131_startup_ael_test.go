package db

import (
	"context"
	"database/sql"
	"strings"
	"testing"
	"time"
)

// =====================================================================
// F131 · 真 PG 端到端：守卫形式不再让读者排队等 AccessExclusiveLock
//
// 这是 F131 红/绿的库内版本。它不依赖 804k 行的规模 —— 被测量的是**锁语义**，
// 而锁语义只取决于语句形状（取不取 AEL），与表里有多少行无关；规模只影响
// 那条 AEL 被持有的时长，而时长问题由「事务内是否持锁」这一断言覆盖。
//
// 契约（两个子用例）：
//  1. 裸 `ALTER TABLE ... ADD COLUMN IF NOT EXISTS`（列已存在）→ 在该事务里
//     pg_locks 上能看到 granted 的 AccessExclusiveLock。这是 RED：证明
//     IF NOT EXISTS 在列已存在时**不省锁**。
//  2. 守卫形式（列已存在 → 跳过 ALTER）→ 同一事务里 activity 上**一把表锁都没有**。
//     这是 GREEN，也是 F131 修复的原子目标。
//
// 用真正的 schema 里的语句形状（activity.main_seg）而不是造一个新表：这样
// 测试钉住的就是生产启动路径实际执行的那条语句。
// =====================================================================

const (
	f131Table  = "activity"
	f131Column = "main_seg"
)

// f131Conn 打开一条独立会话（lock_timeout=0，且持锁方不会因
// idle_in_transaction_session_timeout 被掐断）。
func f131Conn(t *testing.T, dsn string) *sql.DB {
	t.Helper()
	joiner := "?"
	if strings.Contains(dsn, "?") {
		joiner = "&"
	}
	conn, err := sql.Open("pgx", dsn+joiner+"options=-c%20lock_timeout%3D0%20-c%20idle_in_transaction_session_timeout%3D0")
	if err != nil {
		f178DBUnavailable(t, err)
	}
	if err := conn.PingContext(context.Background()); err != nil {
		conn.Close()
		f178DBUnavailable(t, err)
	}
	return conn
}

// f131GrantedTableLocks 返回当前会话在 activity 上持有的、已授予的表级锁。
func f131GrantedTableLocks(t *testing.T, tx *sql.Tx) []string {
	t.Helper()
	rows, err := tx.QueryContext(context.Background(), `
SELECT l.mode
  FROM pg_locks l
  JOIN pg_class c ON c.oid = l.relation
 WHERE c.relname = $1 AND l.granted AND l.mode LIKE '%Lock'`, f131Table)
	if err != nil {
		t.Fatalf("read pg_locks: %v", err)
	}
	defer rows.Close()
	var modes []string
	for rows.Next() {
		var m string
		if err := rows.Scan(&m); err != nil {
			t.Fatalf("scan pg_locks: %v", err)
		}
		modes = append(modes, m)
	}
	if err := rows.Err(); err != nil {
		t.Fatalf("iterate pg_locks: %v", err)
	}
	return modes
}

func f131HasAEL(modes []string) bool {
	for _, m := range modes {
		if m == "AccessExclusiveLock" {
			return true
		}
	}
	return false
}

// f131EnsureSchemaAndColumn 保证目标表/列存在，并把它记进 cleanup。
// activity.main_seg 由 schema.sql 建列，所以正常库里已存在；这里只做防御性
// 兜底，免得测试在「迁移中途」的库上因缺列而误判。
func f131EnsureSchemaAndColumn(t *testing.T, dsn string) {
	t.Helper()
	d, err := Open(dsn)
	if err != nil {
		f178DBUnavailable(t, err)
	}
	defer d.Close()
	var n int
	if err := d.QueryRow(`SELECT count(*) FROM information_schema.columns
	                      WHERE table_name=$1 AND column_name=$2`,
		f131Table, f131Column).Scan(&n); err != nil {
		t.Fatalf("probe %s.%s: %v", f131Table, f131Column, err)
	}
	if n == 0 {
		t.Skipf("%s.%s 不存在，跳过（本测试钉的是「列已存在」这条路径）", f131Table, f131Column)
	}
}

// TestF131BareAddColumnTakesAELInsideTransaction 是 RED 侧：断言「列已存在」
// 时裸 ALTER 仍然在这个事务里持着 AccessExclusiveLock。
//
// 如果 PostgreSQL 哪天改成先查 catalog 再取锁，这条测试会失败 —— 那是好事：
// 它说明守卫已不再必要，应当连同守卫一起重新评估，而不是让一个过时的
// workaround 悄悄留在 schema.sql 里。
func TestF131BareAddColumnTakesAELInsideTransaction(t *testing.T) {
	dsn := testDSN(t)
	f131EnsureSchemaAndColumn(t, dsn)
	conn := f131Conn(t, dsn)
	defer conn.Close()
	ctx := context.Background()

	tx, err := conn.BeginTx(ctx, nil)
	if err != nil {
		t.Skipf("begin: %v", err)
	}
	defer tx.Rollback() //nolint:errcheck

	// 这条语句与 schema.sql 第 361 行逐字一致（改写前）。
	if _, err := tx.ExecContext(ctx,
		`ALTER TABLE activity ADD COLUMN IF NOT EXISTS main_seg INTEGER`); err != nil {
		t.Fatalf("bare ADD COLUMN IF NOT EXISTS: %v", err)
	}
	modes := f131GrantedTableLocks(t, tx)
	if !f131HasAEL(modes) {
		t.Errorf("裸 ADD COLUMN IF NOT EXISTS（列已存在）未持有 AccessExclusiveLock，锁=%v —— "+
			"PG 行为可能已改变，请重新评估 schema.sql 的目录守卫是否还需要", modes)
	} else {
		t.Logf("RED 确认：列已存在时裸 ALTER 仍在本事务内持有 AEL（锁=%v）", modes)
	}
}

// TestF131GuardedAddColumnTakesNoAELInsideTransaction 是 GREEN 侧：断言 F131 的
// 守卫形式在「列已存在」时**完全不取表锁**，因而不会再让读者排队。
//
// 同时断言守卫在「列确实缺失」时**仍然会**加列 —— 否则这条守卫就是拿正确性
// 换性能，那不可接受。缺失路径用一个专门的临时列验证，跑完即删。
func TestF131GuardedAddColumnTakesNoAELInsideTransaction(t *testing.T) {
	dsn := testDSN(t)
	f131EnsureSchemaAndColumn(t, dsn)
	conn := f131Conn(t, dsn)
	defer conn.Close()
	ctx := context.Background()

	// --- (a) 列已存在：必须一把表锁都不取 ---
	tx, err := conn.BeginTx(ctx, nil)
	if err != nil {
		t.Skipf("begin: %v", err)
	}
	guarded := `DO $f131$ BEGIN
  IF NOT EXISTS (SELECT 1 FROM pg_attribute
                  WHERE attrelid='activity'::regclass AND attname='main_seg' AND NOT attisdropped) THEN
    ALTER TABLE activity ADD COLUMN IF NOT EXISTS main_seg INTEGER;
  END IF;
END $f131$;`
	if _, err := tx.ExecContext(ctx, guarded); err != nil {
		tx.Rollback() //nolint:errcheck
		t.Fatalf("guarded block: %v", err)
	}
	modes := f131GrantedTableLocks(t, tx)
	if f131HasAEL(modes) {
		tx.Rollback() //nolint:errcheck
		t.Errorf("守卫形式（列已存在）仍持有 AccessExclusiveLock，锁=%v —— 修复未生效", modes)
	} else {
		t.Logf("GREEN 确认：列已存在时守卫形式不取任何 activity 表锁（锁=%v）", modes)
	}
	if err := tx.Rollback(); err != nil {
		t.Fatalf("rollback: %v", err)
	}

	// --- (b) 列确实缺失：守卫必须仍然把它加出来 ---
	const probeCol = "f131_guard_probe"
	if _, err := conn.ExecContext(ctx,
		`ALTER TABLE activity DROP COLUMN IF EXISTS `+probeCol); err != nil {
		t.Fatalf("drop probe column: %v", err)
	}
	defer func() {
		_, _ = conn.ExecContext(context.Background(),
			`ALTER TABLE activity DROP COLUMN IF EXISTS `+probeCol)
	}()
	missing := `DO $f131$ BEGIN
  IF NOT EXISTS (SELECT 1 FROM pg_attribute
                  WHERE attrelid='activity'::regclass AND attname='` + probeCol + `' AND NOT attisdropped) THEN
    ALTER TABLE activity ADD COLUMN IF NOT EXISTS ` + probeCol + ` INTEGER;
  END IF;
END $f131$;`
	if _, err := conn.ExecContext(ctx, missing); err != nil {
		t.Fatalf("guarded block for a missing column must succeed: %v", err)
	}
	var have int
	if err := conn.QueryRowContext(ctx,
		`SELECT count(*) FROM pg_attribute
		  WHERE attrelid='activity'::regclass AND attname=$1 AND NOT attisdropped`,
		probeCol).Scan(&have); err != nil {
		t.Fatalf("verify probe column: %v", err)
	}
	if have != 1 {
		t.Errorf("守卫跳过了真正缺失的列 %s：schema 正确性被破坏了", probeCol)
	}

	// --- (c) 删除后的列被 PG 标记为 attisdropped，守卫必须把它视作「存在」，
	//         与其重建（那正是 ADD COLUMN IF NOT EXISTS 的语义）。这里只断言
	//         判断谓词本身对已存在列返回「存在」，避免触碰真实 schema 列。 ---
	var exists int
	if err := conn.QueryRowContext(ctx,
		`SELECT count(*) FROM pg_attribute
		  WHERE attrelid='activity'::regclass AND attname=$1 AND NOT attisdropped`,
		f131Column).Scan(&exists); err != nil {
		t.Fatalf("probe guard predicate: %v", err)
	}
	if exists != 1 {
		t.Fatalf("守卫谓词对已存在列 %s 判定为不存在（%d）——目录查询写错了", f131Column, exists)
	}
}

// TestF131GuardedSchemaApplyIsIdempotentAndUnaffected 用真正的 schemaSQL 连跑两次，
// 断言守卫不破坏启动幂等性。这是「不破坏现有功能」的最低验收：只要守卫写坏
// （例如 ::regclass 打错表名会直接抛错），第二条就会失败并让整份 schema 回滚。
func TestF131GuardedSchemaApplyIsIdempotentAndUnaffected(t *testing.T) {
	dsn := testDSN(t)
	d, err := Open(dsn)
	if err != nil {
		f178DBUnavailable(t, err)
	}
	defer d.Close()

	// Open 已经跑过一次 applySchemaWithRetry；这里再跑两次，覆盖「重启」。
	for i := 2; i <= 3; i++ {
		ctx, cancel := context.WithTimeout(context.Background(), 3*time.Minute)
		if err := applySchemaWithRetry(ctx, d.DB, time.Sleep); err != nil {
			cancel()
			t.Fatalf("第 %d 次 applySchemaWithRetry 失败（守卫破坏了幂等性）：%v", i, err)
		}
		cancel()
	}
	// 列必须还在（守卫没有把真实工作也跳掉）。
	var n int
	if err := d.QueryRow(`SELECT count(*) FROM information_schema.columns
	                      WHERE table_name=$1 AND column_name=$2`,
		f131Table, f131Column).Scan(&n); err != nil {
		t.Fatalf("verify column: %v", err)
	}
	if n != 1 {
		t.Fatalf("%s.%s 在 3 次 apply 后消失了 —— schema 正确性被破坏", f131Table, f131Column)
	}
}
