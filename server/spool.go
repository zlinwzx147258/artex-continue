package server

import (
	"context"
	"log"

	"github.com/Autumn-27/artex/db"
)

// F275 · spool 重放的服务端接线。
//
// 数据库侧（db/spool.go）负责「转存 + 重放 + 额度」，这里只做两件服务端才知道的事：
//   1. 把 PG 恢复的信号翻译成一次立即重放（dbGate.onRecover）；
//   2. 让「积压了多少」在日志里可见——R339 的教训是隐性丢失不可接受，所以 spool
//      的存在本身必须是可观测的，而不是等着有人去 grep 文件系统。

// humanBytesForLog 只是把字节数写成给人看的形式（日志里 "183.4 MB" 比
// "192233472" 更容易判断「离 500MB 上限还有多远」）。server 包已有一个
// humanBytes（server/chatupload.go），直接复用而不是再写一份。
func humanBytesForLog(n int64) string { return humanBytes(n) }

// replaySpool 在 PG 恢复瞬间重放积压（同步执行，先于业务唤醒）。
func (s *Server) replaySpool() {
	if s == nil || s.m == nil || s.m.pg == nil {
		return
	}
	pg := s.m.pg
	st := pg.SpoolStats()
	if !st.Enabled {
		return
	}
	if st.DiskFiles == 0 && st.MemOnlyPending == 0 {
		return // 没有积压：不要为"恢复"这件事凭空刷一行 spool 日志
	}
	before := st.PendingEntries
	if before == 0 && st.DiskBytes > 0 {
		// 老版本的 SpoolStats 没有 PendingEntries（例如混跑期间的旧进程语义），
		// 退化成「有多少片段」这个上界，而不是报 0 —— 报 0 会让人以为积压已空。
		before = int64(st.DiskFiles)
	}
	pg.ReplaySpoolNow(context.Background())
	after := pg.SpoolStats()
	// F282：这里原来把 DiskFiles 当「条数」打出来。在「每条一个文件」的旧实现里
	// 两者恰好相等，改成滚动片段后就不再相等了 —— 一条运维日志本身在说谎比没有
	// 日志更糟，所以现在用真正的条目计数 PendingEntries。
	log.Printf("[spool] PG 恢复后重放：积压 %d 条 → 剩余 %d 条（本次成功 %d 条，累计已重放 %d 条，%d 个片段/%s）",
		before, after.PendingEntries, after.Replayed-st.Replayed, after.Replayed,
		after.DiskFiles, humanBytesForLog(after.DiskBytes))
	if after.Dropped > st.Dropped {
		log.Printf("[spool] ⚠ 有 %d 条积压数据因 spool 容量上限被丢弃（上限见 ARTEX_DB_SPOOL_MAX_MB）",
			after.Dropped-st.Dropped)
	}
	if after.LastError != "" {
		log.Printf("[spool] 最近一次 spool 告警: %s", after.LastError)
	}
	// F290：重放刚改变了积压/丢弃的数字，立刻刷新观察者，别让 /api/health 在
	// 下一个 10s tick 之前继续展示重放前的旧值。refresh 在锁外调 SpoolStats，
	// 且它自己会看到 before→after 的 Dropped 增量并补一行日志。
	if s.spool != nil {
		s.spool.refreshNow()
	}
	_ = db.SpoolEnabled // 保持 db 依赖显式（类型与常量都来自该包）
}
