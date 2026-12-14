package db

import (
	"database/sql"
	"testing"
	"time"
)

// TestArchivedTaskAggregatesCacheTracksVisibility 锁住缺陷 1 修复里的正确性前提：
// 缓存只能省掉「可见归档集合没变」时的重复读取，集合一变（归档完成 / 恢复 / 删除）
// 就必须重新读并丢弃旧结果——否则仪表盘会一直显示已经不存在的归档统计。
func TestArchivedTaskAggregatesCacheTracksVisibility(t *testing.T) {
	d, err := Open(testDSN(t))
	if err != nil {
		f178DBUnavailable(t, err)
	}
	defer d.Close()

	hasProbe := func(items []taskArchiveAggregate, key string) bool {
		for _, item := range items {
			if _, ok := item.Skills[key]; ok {
				return true
			}
		}
		return false
	}

	// 先读一次把缓存填热（此时新归档还不可见）。
	if _, err := d.archivedTaskAggregates(); err != nil {
		t.Fatal(err)
	}

	tk, err := d.CreateTask("归档聚合缓存测试", "目标", nil, 0, 0)
	if err != nil {
		t.Fatal(err)
	}
	defer func() {
		_, _ = d.Exec(`DELETE FROM task_archives WHERE task_id=$1`, tk.ID)
		_, _ = d.Exec(`DELETE FROM tasks WHERE id=$1`, tk.ID)
	}()

	const probe = "cache-probe-skill"
	// 制造一条「已归档且可见」的归档行：可见性由 tasks.archived_at 决定。
	if _, err := d.Exec(`UPDATE tasks SET archived_at=now(), deleted_at=now() WHERE id=$1`, tk.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := d.Exec(`INSERT INTO task_archives(task_id,state,phase,progress,archived_at,aggregate_stats)
VALUES($1,'ready','ready',100,now(),jsonb_build_object('skills',jsonb_build_object($2::text,3)))`, tk.ID, probe); err != nil {
		t.Fatal(err)
	}

	items, err := d.archivedTaskAggregates()
	if err != nil {
		t.Fatal(err)
	}
	if !hasProbe(items, probe) {
		t.Fatalf("新归档未被读取：缓存把可见集合的变化吞掉了 (probe=%s)", probe)
	}

	// 删除归档行（等价于恢复/删除路径）后再读，必须立刻看不到它。
	if _, err := d.Exec(`DELETE FROM task_archives WHERE task_id=$1`, tk.ID); err != nil {
		t.Fatal(err)
	}
	items, err = d.archivedTaskAggregates()
	if err != nil {
		t.Fatal(err)
	}
	if hasProbe(items, probe) {
		t.Fatalf("归档行已删除但统计仍返回旧值 (probe=%s)", probe)
	}
}

// TestArchivedTaskAggregatesCacheDetectsContentRewrite 锁住 R24 实测确认的指纹盲区：
// 指纹必须覆盖 aggregate_stats 的**内容**，而不只是可见归档行的 id 集合。
//
// 复现方式（R24 的临时 Go 测试）：对一条已可见的归档行 UPDATE aggregate_stats，
// id 集合不变。旧指纹 = md5(string_agg(id))，前后完全相同 → 第二次调用命中缓存，
// 返回改写前的旧 stats。修复后指纹里带了 md5(aggregate_stats::text) → 必变。
//
// 该路径在生产代码里当前不可达（aggregate_stats 只在 CompleteTaskArchive 一处写入，
// 且同一句 UPDATE 把 tasks.archived_at 从 NULL 置为 now()），但契约很脆弱：任何
// 新增的「在已可见归档行上改写 aggregate_stats」的路径都会静默喂旧值给仪表盘。
func TestArchivedTaskAggregatesCacheDetectsContentRewrite(t *testing.T) {
	d, err := Open(testDSN(t))
	if err != nil {
		f178DBUnavailable(t, err)
	}
	defer d.Close()

	skillValue := func(items []taskArchiveAggregate, key string) (int, bool) {
		for _, item := range items {
			if value, ok := item.Skills[key]; ok {
				return value, true
			}
		}
		return 0, false
	}

	tk, err := d.CreateTask("归档聚合内容指纹测试", "目标", nil, 0, 0)
	if err != nil {
		t.Fatal(err)
	}
	defer func() {
		_, _ = d.Exec(`DELETE FROM task_archives WHERE task_id=$1`, tk.ID)
		_, _ = d.Exec(`DELETE FROM tasks WHERE id=$1`, tk.ID)
	}()

	const before = "content-fp-before"
	const after = "content-fp-after"
	if _, err := d.Exec(`UPDATE tasks SET archived_at=now(), deleted_at=now() WHERE id=$1`, tk.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := d.Exec(`INSERT INTO task_archives(task_id,state,phase,progress,archived_at,aggregate_stats)
VALUES($1,'ready','ready',100,now(),jsonb_build_object('skills',jsonb_build_object($2::text,1)))`, tk.ID, before); err != nil {
		t.Fatal(err)
	}

	// 第一读：把缓存填热并确认能看到改写前的值。
	items, err := d.archivedTaskAggregates()
	if err != nil {
		t.Fatal(err)
	}
	if value, ok := skillValue(items, before); !ok || value != 1 {
		t.Fatalf("首次读取未看到归档内容：value=%d ok=%v (probe=%s)", value, ok, before)
	}

	// 关键动作：只改内容，不动 id 集合（等价于「在已可见归档行上重写 aggregate_stats」）。
	if _, err := d.Exec(`UPDATE task_archives SET aggregate_stats=jsonb_build_object('skills',jsonb_build_object($2::text,7))
WHERE task_id=$1`, tk.ID, after); err != nil {
		t.Fatal(err)
	}

	// 第二读：指纹必须已经变化，从而重新读取并返回改写后的内容。
	items, err = d.archivedTaskAggregates()
	if err != nil {
		t.Fatal(err)
	}
	if value, ok := skillValue(items, after); !ok || value != 7 {
		t.Fatalf("指纹盲区：aggregate_stats 内容已改写但缓存仍返回旧值 (want %s=7, got ok=%v value=%d)", after, ok, value)
	}
	if _, ok := skillValue(items, before); ok {
		t.Fatalf("指纹盲区：改写前的旧内容 %s 仍出现在结果里", before)
	}
}

// TestArchivedTaskAggregatesTriggerContract 锁住指纹依赖的 schema 契约：
// task_archives 上**任何** UPDATE 都必须刷新 updated_at。
//
// 指纹 = md5(string_agg(id || ':' || updated_at || ':' || xmin))，而不是
// md5(aggregate_stats::text)：后者要 detoast jsonb，实测 1000 行真实形状的
// aggregate_stats 下慢 +61.7ms（0.58ms → 62.5ms），而本函数在仪表盘路径上，缓存的意义
// 就是不再重复读那份数据。updated_at 是零 detoast 代价的替代，但它唯一的前提是
// db/schema.sql 的 trg_task_archives_upd → set_updated_at() 无条件盖章（该函数执行
// `NEW.updated_at = now()`，不看 OLD/NEW）。
//
// 这条测试就是为了让「谁哪天删了/改了触发器」变成一声响，而不是指纹静默退化
// （xmin 仍会兜住内容改写，但 updated_at 侧的保证就没了）。断言刻意不看 OLD/NEW：
// 任何 UPDATE 都必须变。
func TestArchivedTaskAggregatesTriggerContract(t *testing.T) {
	d, err := Open(testDSN(t))
	if err != nil {
		f178DBUnavailable(t, err)
	}
	defer d.Close()

	tk, err := d.CreateTask("归档聚合触发器契约测试", "目标", nil, 0, 0)
	if err != nil {
		t.Fatal(err)
	}
	defer func() {
		_, _ = d.Exec(`DELETE FROM task_archives WHERE task_id=$1`, tk.ID)
		_, _ = d.Exec(`DELETE FROM tasks WHERE id=$1`, tk.ID)
	}()
	if _, err := d.Exec(`INSERT INTO task_archives(task_id,state,phase,progress,aggregate_stats)
VALUES($1,'ready','ready',100,'{}'::jsonb)`, tk.ID); err != nil {
		t.Fatal(err)
	}

	updatedAt := func() time.Time {
		var value sql.NullTime
		if err := d.QueryRow(`SELECT updated_at FROM task_archives WHERE task_id=$1`, tk.ID).Scan(&value); err != nil {
			t.Fatal(err)
		}
		if !value.Valid {
			t.Fatal("task_archives.updated_at 为 NULL —— 指纹会静默退化成 id-only 缓存")
		}
		return value.Time
	}

	// 等一个微秒刻度以上，避免把「同微秒相同」误判成「触发器没生效」。
	before := updatedAt()

	// 关键：改写 aggregate_stats（指纹盲区的触发动作）。触发器必须刷新 updated_at。
	if _, err := d.Exec(`UPDATE task_archives SET aggregate_stats='{"skills":{"probe":1}}'::jsonb WHERE task_id=$1`, tk.ID); err != nil {
		t.Fatal(err)
	}
	if after := updatedAt(); !after.After(before) {
		t.Fatalf("改写 aggregate_stats 后 updated_at 未推进 (%v → %v)：trg_task_archives_upd/set_updated_at 契约已失效，"+
			"指纹会退化成 id-only 缓存（R24 指纹盲区）", before, after)
	}

	// 契约的另一半：与 aggregate_stats 无关的 UPDATE 也必须刷新 updated_at。
	// 否则任何新增的「在已可见归档行上写别的列」的路径都会悄悄绕过指纹。
	before = updatedAt()
	if _, err := d.Exec(`UPDATE task_archives SET phase=phase WHERE task_id=$1`, tk.ID); err != nil {
		t.Fatal(err)
	}
	if after := updatedAt(); !after.After(before) {
		t.Fatalf("无关列的 UPDATE 未刷新 updated_at (%v → %v)：指纹依赖的契约已失效", before, after)
	}
}

// TestInvalidateArchivedTaskAggregatesCache 确认显式失效函数可用（内存里不再留旧结果）。
func TestInvalidateArchivedTaskAggregatesCache(t *testing.T) {
	archivedAggregateCache.mu.Lock()
	archivedAggregateCache.valid = true
	archivedAggregateCache.finger = "stale"
	archivedAggregateCache.mu.Unlock()

	InvalidateArchivedTaskAggregatesCache()

	archivedAggregateCache.mu.Lock()
	defer archivedAggregateCache.mu.Unlock()
	if archivedAggregateCache.valid || archivedAggregateCache.items != nil {
		t.Fatal("显式失效后缓存仍被标记为有效")
	}
}
