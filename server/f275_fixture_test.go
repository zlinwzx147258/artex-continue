package server

import (
	"database/sql"
	"testing"

	"github.com/Autumn-27/artex/db"
)

// F275 测试夹具（server 侧）。
//
// f275DeadDBForServer 构造一个「写入一定失败、失败属于连接不可用」的 *db.DB：
// 指向 127.0.0.1:1（无人监听，立即 RST）。刻意不走 db.Open（它会 ping 并失败），
// 因为需要的形状正是「进程活着、PG 没了」—— R339 的现场。
//
// 绝不通过停掉 PG 来制造失败：生产库与测试库都必须继续运行。
func f275DeadDBForServer(t *testing.T) *db.DB {
	t.Helper()
	sqlDB, err := sql.Open("pgx", "postgres://artex:x@127.0.0.1:1/none?sslmode=disable&connect_timeout=1")
	if err != nil {
		t.Fatalf("构造死连接句柄失败: %v", err)
	}
	sqlDB.SetMaxOpenConns(1)
	sqlDB.SetMaxIdleConns(1)
	d := db.NewDeadHandleForTest(sqlDB)
	t.Cleanup(func() { d.Close() })
	return d
}
