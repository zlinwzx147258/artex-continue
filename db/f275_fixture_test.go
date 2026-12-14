package db

import (
	"database/sql"
	"testing"

	"github.com/jackc/pgx/v5/pgconn"
)

// F275 测试夹具。
//
// openDeadHandle 构造一个「写入一定失败、且失败属于连接不可用」的 *DB：
// 指向 127.0.0.1:1（无人监听，RST 立即返回）。刻意不走 Open()，因为 Open 会
// ping 并在失败时返回错误，而这里需要的正是「句柄存在、写入必失败」这个形状 ——
// R339 现场就是这种形状：进程活着，PG 没了。
//
// 用 5432 以外的死端口而不是把 PG 停掉：测试绝不能碰生产/测试库的 PG 进程。
//
// F291: since the spool takeover now feeds the shared availability guard on purpose,
// every caller of this fixture must run against a private guard — otherwise a
// dead-handle test leaves the process-wide singleton in `down` and silently changes
// what later tests observe. Isolating here covers all call sites at once (the F282
// ones call openDeadHandle directly), which is why the fixture, not the fix, owns it.
func openDeadHandle(t *testing.T) (*DB, error) {
	t.Helper()
	isolatePGAvailability(t)
	sqlDB, err := sql.Open("pgx", "postgres://artex:x@127.0.0.1:1/none?sslmode=disable&connect_timeout=1")
	if err != nil {
		return nil, err
	}
	// 一条连接就够，避免测试里堆出成百上千条重试连接。
	sqlDB.SetMaxOpenConns(1)
	sqlDB.SetMaxIdleConns(1)
	return &DB{DB: sqlDB, agentCache: newAgentCacheState()}, nil
}

// errWithSQLState 造一个带指定 SQLSTATE 的 *pgconn.PgError，用于分类判定测试。
func errWithSQLState(code string) error {
	return &pgconn.PgError{Code: code, Message: "f275 test: " + code}
}

// isolatePGAvailability gives the calling test a private availability state machine
// and restores the shared one when it finishes.
//
// Why every dead-handle fixture needs this (F291): before the fix, a spooled write
// never touched the guard — the deferred path returned (0, nil) and the availability
// singleton was left completely alone, so a dead-handle test could not affect any
// later test. The F291 fix deliberately makes the spooled failure count (that IS the
// defect: an unreachable PostgreSQL has to keep accumulating failures or the backoff
// window never grows), which means a test that writes through a dead handle now
// drives the PROCESS-WIDE singleton into `down` with a multi-second probe window.
// Any later test in the same package then sees ConnAvailable()==false and silently
// gets the "skipped because the connection is down" paths — measured: a global guard
// left in `down` by the F275 spool tests made db.TestSideTaskArchiveVersions fail
// with "archive snapshot identity/state mismatch" because ClaimTaskArchiveJob
// returned (nil,nil) inside the backoff window.
//
// The isolation is therefore part of the fixture's contract, not of the fix: the
// production behaviour (a dead PG keeps the guard down) is exactly what we want.
func isolatePGAvailability(t *testing.T) {
	t.Helper()
	prev := SetPGAvailabilityForTest(NewAvailabilityForTest(nil, nil))
	t.Cleanup(func() {
		SetPGAvailabilityForTest(prev)
		// Leave the shared machine in a known-good state for tests that do not
		// install their own guard, and re-read ARTEX_DB_BACKOFF like a fresh process.
		ResetPGAvailabilityForTest()
	})
}
