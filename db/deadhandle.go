package db

import "database/sql"

// F281 · 跨包测试构造口：把「已打开、但所有操作必失败」的 *sql.DB 包成 *DB。
//
// 为什么需要它（而不是让每个测试包各自拼一个 *DB）：
//
//	db/f275_fixture_test.go 里的 openDeadHandle 定义在 _test.go 文件里，Go 只把它
//	编进 db 自己的测试二进制，server/ 的测试**看不到**这个符号。F275 的 server 侧
//	夹具（server/f275_fixture_test.go）因此引用了一个不存在的导出函数，
//	`go vet ./server/` 报 undefined: db.NewDeadHandleForTest —— 整个 server 测试
//	二进制编译失败，连 F270/F271/F277 的用例都跑不起来。
//
// 与其在两个测试树里各抄一份「死句柄」构造（必然漂移：一处改了 connect_timeout、
// 另一处没改，红/绿的失败形状就不再一致），不如在这一处导出。
//
// 契约：
//   - 调用方拥有 sqlDB 的生命周期，本函数【不】Close 它 —— 构造它的夹具自己注册
//     t.Cleanup，重复 Close 会让「句柄已关闭」和「PG 不可达」两种失败形状混在一起，
//     而那正是这些测试要区分的东西。
//   - spool 保持 nil（转存关闭），即 F275 之前的行为；需要转存的用例走
//     AttachSpool 之类的显式接线，不靠这里偷偷开。
//   - agentCache 必须建：读路径（GetBool/GetAgentByKey 之外的那些）会解引用它。
//
// 生产路径绝不调用（名字带 ForTest）。它存在只为让「进程活着、PostgreSQL 没了」
// 这个形状在 server/ 的红/绿里可复现，且不需要真的去停一个 PG。
func NewDeadHandleForTest(sqlDB *sql.DB) *DB {
	if sqlDB == nil {
		return nil
	}
	return &DB{DB: sqlDB, agentCache: newAgentCacheState()}
}
