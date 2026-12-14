package server

import (
	"database/sql"
	"encoding/json"
	"fmt"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/Autumn-27/artex/db"
	_ "github.com/jackc/pgx/v5/stdlib"
)

// =====================================================================
// F124 · A 项：ssIngestOne 丢弃 UpsertIP 的语句级错误 → 整窗口回滚
//
// 现状（server/sync_scopesentry.go:662，提交树 638dfbd 与工作区都在）：
//
//	if _, err := scoped.UpsertIP(...); err == nil { synced["ip"]++ }
//
// 错误被丢弃 ⇒ 回调返回 (res, nil) ⇒ MutateAssetsBatch 走 RELEASE SAVEPOINT
// 的「成功」路径。若该错误是**语句级**错误（PostgreSQL 已把事务标记为 aborted），
// RELEASE 自己就会失败 ⇒ MutateAssetsBatch 返回批次级错误 ⇒ ssIngestBatch
// 返回 (nil, err) ⇒ 同一窗口（最多 500 条）里本可写入的条目全部回滚，
// 而响应只报「整批未写入」。
//
// 为什么必须用真实的语句级错误而不是 ValidateAssetIP：后者在任何 SQL 之前就
// 返回，事务没有被 abort，SAVEPOINT 能正常收住（db/zz_r62_audit_*_test.go 的
// 对照用例正是这一点）。本用例走 R62 点名的生产路径：**锁等待超时**
// （lock_timeout → SQLSTATE 57014，与线上服务器 lock_timeout=15s 的预设一致）——
// 资产库里某个 IP 的行正被另一个事务锁着，upsert 的 ON CONFLICT DO UPDATE 等锁，
// 超时后 PostgreSQL 直接报语句错误并 abort 事务。
//
// 期望（修后）：失败的只有那一个 IP；子域行与同一数组里的其它 IP 照常落库，
// 失败原因进入该条的错误文案（errors[]），兄弟条目完全不受影响。
// =====================================================================

// f124DBWithLockTimeout 打开与测试库相同的库，但把 lock_timeout 写进 DSN 的
// options：pgx 会对该池的**每条连接**生效，因此批量事务里的语句必然受它约束
// （只 SET 一次是不可靠的——连接池会把设置留在别的连接上）。
//
// 刻意绕开 db.Open：它会先取 schema-migration 咨询锁并重放 schema，而那条
// pg_advisory_lock 同样受 lock_timeout 约束，被并行 agent 的测试进程挡住时会直接
// 超时，用例就变成「环境竞争的假红」。测试库的 schema 由 TestMain 的 db.Open 建好，
// 这里只需要一个受控超时的连接池。
func f124DBWithLockTimeout(t *testing.T, timeout string) *db.DB {
	t.Helper()
	base, source, err := db.DSN()
	if err != nil {
		f169DBUnavailable(t, err)
	}
	if f52IsProductionDSN(base) {
		t.Skipf("DSN 指向生产库（source=%s）— 绝不连接", source)
	}
	u, err := url.Parse(base)
	if err != nil {
		t.Fatalf("解析 DSN 失败: %v", err)
	}
	q := u.Query()
	q.Set("options", "-c lock_timeout="+timeout)
	u.RawQuery = q.Encode()
	sqlDB, err := sql.Open("pgx", u.String())
	if err != nil {
		t.Fatalf("sql.Open: %v", err)
	}
	sqlDB.SetMaxOpenConns(4)
	if err := sqlDB.Ping(); err != nil {
		_ = sqlDB.Close()
		f169DBUnavailable(t, err)
	}
	d := &db.DB{DB: sqlDB}
	t.Cleanup(func() { _ = sqlDB.Close() })

	var exists *string
	if err := d.QueryRow(`SELECT to_regclass('public.assets')::text`).Scan(&exists); err != nil || exists == nil {
		f169DBUnavailableNoErr(t, "测试库没有 assets 表")
	}
	var got string
	if err := d.QueryRow(`SELECT current_setting('lock_timeout')`).Scan(&got); err != nil {
		t.Fatalf("读取 lock_timeout 失败: %v", err)
	}
	if got == "" || got == "0" {
		t.Fatalf("DSN options 未生效：lock_timeout=%q（用例必须先有能力触发锁等待超时）", got)
	}
	t.Logf("已连接测试库，lock_timeout=%s", got)
	return d
}

// TestF124DiscardedUpsertIPStatementErrorDoesNotPoisonWindow 是 A 项的主用例。
//
// 一条窗口两条：第 1 条的 ip[] 里有一个被另一个事务锁住的地址（语句级失败，
// 57014）+ 一个完全可写的新地址；第 2 条完全正常。
func TestF124DiscardedUpsertIPStatementErrorDoesNotPoisonWindow(t *testing.T) {
	const lockTimeout = "6s"
	pg := f124DBWithLockTimeout(t, lockTimeout)
	as := pg.Assets()

	stamp := time.Now().UnixNano()
	lockedIP := fmt.Sprintf("10.213.%d.%d", stamp%250, (stamp/250)%250)
	freeIP := fmt.Sprintf("10.214.%d.%d", stamp%250, (stamp/250)%250)
	victimHost := fmt.Sprintf("f124victim-%d.example.com", stamp%1_000_000)
	siblingHost := fmt.Sprintf("f124sibling-%d.example.com", stamp%1_000_000)
	t.Cleanup(func() {
		_, _ = pg.Exec(`DELETE FROM assets WHERE domain LIKE $1`, "f124victim-%")
		_, _ = pg.Exec(`DELETE FROM assets WHERE domain LIKE $1`, "f124sibling-%")
		_, _ = pg.Exec(`DELETE FROM assets WHERE type='ip' AND ip IN ($1,$2)`, lockedIP, freeIP)
	})

	// 1) 先把 lockedIP 写进资产库（正常路径），供下面的持锁事务锁住它。
	if _, err := as.UpsertIP(db.UpsertIPReq{IP: lockedIP}); err != nil {
		t.Fatalf("准备 IP 行失败: %v", err)
	}

	// 2) 另一个事务锁住那一行并一直持有：批量事务里的 upsert 会等它 → 锁等待超时
	//    → SQLSTATE 57014（语句错误，事务 aborted）。ssIngestBatch 自己会因为等锁
	//    阻塞约 lock_timeout，所以这里不需要 sleep 校准。
	//    30s 的兜底到期是「lock_timeout 没生效」的护栏：那时用例以明确信息失败，
	//    而不是挂死。
	locked := make(chan struct{})  // 持锁事务已拿到行锁
	release := make(chan struct{}) // 主用例允许它放手
	holderErr := make(chan error, 1)
	go func() {
		tx, err := pg.Begin()
		if err != nil {
			holderErr <- fmt.Errorf("开始持锁事务失败: %w", err)
			return
		}
		var lockedRow int64
		if err := tx.QueryRow(`SELECT id FROM assets WHERE type='ip' AND ip=$1 FOR UPDATE`, lockedIP).Scan(&lockedRow); err != nil {
			_ = tx.Rollback()
			holderErr <- fmt.Errorf("锁住 IP 行失败: %w", err)
			return
		}
		close(locked)
		select {
		case <-release:
			_ = tx.Rollback()
			holderErr <- nil
		case <-time.After(30 * time.Second):
			_ = tx.Rollback()
			holderErr <- fmt.Errorf("持锁 30s 到期：lock_timeout 没有生效，用例判据不成立")
		}
	}()
	select {
	case <-locked:
	case err := <-holderErr:
		t.Fatalf("持锁事务未能就绪: %v", err)
	case <-time.After(20 * time.Second):
		t.Fatalf("20s 内未取得行锁（准备阶段异常）")
	}
	defer func() {
		close(release)
		if err := <-holderErr; err != nil {
			t.Errorf("持锁事务: %v", err)
		}
	}()

	// 3) 一个窗口两条。
	raws := []json.RawMessage{
		json.RawMessage(fmt.Sprintf(`{"host":"%s","type":"A","ip":["%s","%s"]}`, victimHost, lockedIP, freeIP)),
		json.RawMessage(fmt.Sprintf(`{"host":"%s","type":"A","ip":[]}`, siblingHost)),
	}
	synced := map[string]int{"subdomain": 0, "ip": 0}
	s := &Server{} // ssIngestBatch/ssIngestOne 不触碰 Server 的其他字段
	start := time.Now()
	msgs, berr := s.ssIngestBatch(as, "subdomain", raws, synced, nil, nil)
	t.Logf("ssIngestBatch 返回: batchErr=%v\n         msgs=%q\n         synced=%v  elapsed=%s",
		berr, msgs, synced, time.Since(start).Round(time.Millisecond))

	count := func(q string, args ...any) int {
		t.Helper()
		var n int
		if err := pg.QueryRow(q, args...).Scan(&n); err != nil {
			t.Fatalf("计数失败 (%s): %v", q, err)
		}
		return n
	}
	siblingRows := count(`SELECT count(*) FROM assets WHERE type='subdomain' AND domain=$1`, siblingHost)
	victimRows := count(`SELECT count(*) FROM assets WHERE type='subdomain' AND domain=$1`, victimHost)
	lockedRows := count(`SELECT count(*) FROM assets WHERE type='ip' AND ip=$1`, lockedIP)
	freeRows := count(`SELECT count(*) FROM assets WHERE type='ip' AND ip=$1`, freeIP)
	t.Logf("落库核查: sibling=%d victim=%d lockedIP=%d freeIP=%d", siblingRows, victimRows, lockedRows, freeRows)

	// —— 修后的契约：坏的那个 IP 只影响它自己，兄弟条目与同项其它 IP 全部存活 ——
	if berr != nil {
		t.Fatalf("缺陷 A 复现：一个 IP 的语句级错误炸掉了整个窗口 batchErr=%v（兄弟条目被一起回滚）", berr)
	}
	if len(msgs) != 2 {
		t.Fatalf("错误切片必须与条目一一对应，得到 %d 条: %q", len(msgs), msgs)
	}
	if msgs[0] == "" {
		t.Errorf("第 1 条里那个 IP 的写入失败必须被上报（此前被静默丢弃），得到空串")
	} else if !strings.Contains(msgs[0], lockedIP) || !strings.Contains(msgs[0], "写入失败") {
		t.Errorf("第 1 条的错误文案应点名失败的 IP 并说明失败: %q", msgs[0])
	}
	if msgs[1] != "" {
		t.Errorf("第 2 条完全正常，不该有错误: %q", msgs[1])
	}
	if siblingRows != 1 {
		t.Errorf("逐条语义被破坏：兄弟条目应存活（want 1 行），得到 %d 行", siblingRows)
	}
	if victimRows != 1 {
		t.Errorf("子域行应当保留（坏的只是它的一个 IP，与逐条提交时的行为一致），得到 %d 行", victimRows)
	}
	if freeRows != 1 {
		t.Errorf("同一 ip[] 里没被锁住的地址应照常落库（逐 IP 隔离），得到 %d 行", freeRows)
	}
	if lockedRows != 1 {
		t.Errorf("被锁住的 IP 行本身应保持原样（只回滚这次失败的 upsert），得到 %d 行", lockedRows)
	}
	if synced["subdomain"] != 2 || synced["ip"] != 1 {
		t.Errorf("计数语义错误：want subdomain=2 ip=1（只有可写的那个 IP 计数），得到 %v", synced)
	}
}
