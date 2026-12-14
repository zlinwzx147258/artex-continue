package server

// F276 · 周期巡检的恢复动作（server 层）
//
// 判定（isTaskStale / watchdogScan）住在 Engine 侧且是纯函数；真正的状态转移
// 必须经过 Manager/DB，因此放在这里。刻意只有**一种**恢复动作：
//
//	把「判死」的任务按它自己的准入路径重新拉起（re-admit）。
//
// 为什么不是「直接改 status」：status 只是症状。卡死的真正含义是「没有任何
// 循环在推进它」，写下任何状态都不会让循环回来 —— R103/F107 已经在这条路上
// 踩过两次（status 写了 failed，任务仍然占着并发槽；worker loop return 了，
// started 仍置位，后续 Run 只 Notify 不重启）。恢复的正确形状是让任务的
// planner/worker 重新存在：Engine.Run 起循环（幂等，已 started 则只 Notify），
// 而 DB 侧的状态由既有准入路径 ApplyTaskAdmission 负责，与用户点「继续」
// 走的是同一条路。
//
// 代价与安全：
//   - Run 是幂等的（started 标记），所以「其实还活着」的任务被巡检碰一下
//     只会多一次 Notify（一轮规划），不会起第二套循环；
//   - 只有判据严格成立（见 isTaskStale 的四条互证）才会走到这里；
//   - 全程不碰 completed_at / first_run_at / updated_at 以外的任何列，也不改
//     终态任务的任何字段（isTaskStale 对非 running 直接返回 false）。

import (
	"context"
	"log"
	"time"

	"github.com/Autumn-27/artex/agent"
)

// recoverStaleTask 重新拉起一个被判定为 stale 的任务。
//
// 返回 true 表示确实做了恢复动作（调用方据此决定是否记一行 activity）。
func (s *Server) recoverStaleTask(taskID string) bool {
	if s == nil || s.engine == nil || s.m == nil {
		return false
	}
	// 复核：判定与动作之间可能已过去若干毫秒，任务可能自己动了、被用户暂停、
	// 或进入了删除屏障。任何一条都让「恢复」失去意义，直接让位。
	t, ok := s.m.Task(taskID)
	if !ok || t == nil {
		return false
	}
	lc := t.lifecycleSnapshot()
	if lc.Status != "running" || lc.Paused || lc.Queued ||
		s.engine.IsDeleting(taskID) || s.engine.IsPaused(taskID) {
		return false
	}
	// 有真实在飞调用就不再是 stale —— 与判定同源，避免慢查询把活任务判死。
	if s.engine.ActiveLLMCalls(taskID) > 0 {
		return false
	}
	// 复核活跃度：判定时刻与此刻之间可能已过去几百毫秒，而 recoverStaleTask 前面
	// 要查一次 CountRunningIntents（一次库往返）。这期间任务完全可能刚结束一轮
	// planner round 或一条工具调用 —— 那正是「在飞的调用归零、lastAct 刚被推进」
	// 的瞬间。此时 re-admit 会白付一次 Notify（多烧一轮规划），而它本来就已经
	// 健康。所以用与判定同一个阈值再判一次，而不只是看 ActiveLLMCalls。
	if v := isTaskStale(taskLiveness{
		TaskID:               taskID,
		Status:               lc.Status,
		StartedInThisProcess: s.engine.Started(taskID),
		LastActivity:         s.engine.LastActivity(taskID),
	}, time.Now(), staleThresholdFor(t.PlanHeartbeatSeconds)); !v.Stale {
		return false
	}
	log.Printf("[watchdog] task %s 判定 stale，重新拉起 planner/worker 循环（幂等；已启动则只唤醒一轮规划）", taskID)
	s.engine.clearUpstreamBackoff(taskID)
	// Engine.Run 是恢复的唯一入口：它建 taskRuntime、起 planner + worker 池、
	// 装 deadline 协调器，并对已 started 的任务退化为一次 Notify。与
	// restoreTaskRuntimes / 用户「继续」用的是同一函数，不引入第二套语义。
	s.engine.Run(s.ctx, t)
	return true
}

// startTaskWatchdog 起周期巡检。由 server.New 在常驻服务里一并启动。
//
// 与 R218 的其它常驻服务一致：自己的 goroutine、自己的 panic 隔离、随 s.ctx
// 退出。ARTEX_TASK_WATCHDOG=off 时不启动，行为回到修前（只有启动时一次性清理，
// 运行期没有任何 stale 检测）。
func (s *Server) startTaskWatchdog(ctx context.Context) {
	s.engine.watchdogRun(ctx, func(taskID, _ string) {
		s.recoverStaleTask(taskID)
	})
}

// NOTE（F276 关于「不改生产数据」的边界）：
// 「恢复」与「救活一个卡死任务」在生产语义上是同一件事 —— 它是运维动作，
// 由本进程在**自己的库**上执行。它绝不触碰终态任务、绝不重置 task14 那种
// 「其实活得好好的」任务（判定根本不会命中它，见文件头对 updated_at 的更正），
// 也不做任何跨库操作。生产 task14 的处理见报告：本修复不需要、也不允许去
// 改生产数据；下一次部署到 fork/生产时它会因为「本进程已启动该任务」而
// 立即被排除在 stale 之外。

var _ = agent.AbortPausedOnReload
