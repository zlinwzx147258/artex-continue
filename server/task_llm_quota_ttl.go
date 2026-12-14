package server

// F226 — automatic recovery of a quota-exhausted task-chain entry (R224).
//
// R224 found the residue R217 knowingly left behind. R217's borrow keeps a
// starved task RUNNING (on a global pool member), so the task never stalls — but
// the task's own chain entry stayed status='quota_exhausted' forever, because
// markTaskLLMProfileQuotaExhausted is the only writer of that status and it only
// ever SETS it. Production carried task 12 / profile 4 in that state for 19
// hours: the configured profile's quota had long since recovered and the task was
// still borrowing somebody else's profile, with no path back short of editing the
// chain or archiving the task. R217's own comment ("用户 profile 恢复后立即回到
// 原始行为") therefore only held for users who edited the chain.
//
// This file adds the missing recovery path, and nothing else:
//
//   - the mechanism is a TIME-OUT (db.ResetExpiredTaskLLMProfileQuota), the same
//     shape as F216's poison TTL, because it is the only signal available
//     self-contained in the row. Probing a profile costs a real LLM call and an
//     owner per profile; llm_profile_health tracks the POOL breaker, not one
//     task's chain, so it cannot answer "is THIS task's profile back".
//   - it is configurable (ARTEX_TASK_CHAIN_QUOTA_TTL, default 1h) and 0 disables
//     it, which restores the pre-F226 behaviour exactly.
//   - it does NOT fight R217. R217 decides the borrow at the exhausted marker on
//     every call and writes nothing; this sweep only ever moves a row from
//     quota_exhausted back to ready and, for the unambiguous single-member shape,
//     restores the cursor the marker had nulled. Once the cursor is back, the
//     borrow gate (len(chain)==1 && ActiveID==nil) stops matching and the task
//     runs on its OWN profile again — which is precisely what R217 promised.
//     If the quota is still gone the next call re-marks the row and the borrow
//     resumes on the following call, so recovery and borrowing are strictly
//     alternating states, never competing ones.

import (
	"log"
	"os"
	"strconv"
	"strings"
	"time"

	"github.com/Autumn-27/artex/db"
	"github.com/Autumn-27/artex/panicsafe"
)

// taskChainQuotaTTLEnv is how long a chain entry may stay quota_exhausted before
// the sweep puts it back to ready. 1h by default, matching F216's poison TTL for
// the same reason: one probe per entry per hour is a bounded (<one extra call per
// parked entry per hour) price for automatic recovery, and far below the retry
// rates that made F192/F197 storm-prone. A non-positive value disables the sweep.
const taskChainQuotaTTLEnv = "ARTEX_TASK_CHAIN_QUOTA_TTL"

const defaultTaskChainQuotaTTL = time.Hour

// taskChainQuotaTTL resolves the TTL. Invalid values fall back to the default and
// are logged rather than guessed; NEGATIVE is invalid (a negative duration is a
// typo, not a request to disable), while 0 is the documented "off".
func taskChainQuotaTTL() time.Duration {
	raw := strings.TrimSpace(os.Getenv(taskChainQuotaTTLEnv))
	if raw == "" {
		return defaultTaskChainQuotaTTL
	}
	d, err := time.ParseDuration(raw)
	switch {
	case err != nil:
		log.Printf("[task-quota-ttl] ignore invalid %s=%q (%v) — using default %v",
			taskChainQuotaTTLEnv, raw, err, defaultTaskChainQuotaTTL)
		return defaultTaskChainQuotaTTL
	case d < 0:
		log.Printf("[task-quota-ttl] ignore negative %s=%q — using default %v (use 0 to disable)",
			taskChainQuotaTTLEnv, raw, defaultTaskChainQuotaTTL)
		return defaultTaskChainQuotaTTL
	default:
		return d
	}
}

// taskChainQuotaSweepInterval derives the poll period from the TTL: recovery must
// be observed within one TTL of expiry, and there is no point sweeping faster than
// a quarter of it. The 10s floor keeps a small test/operator TTL from turning into
// a busy loop; the 1m ceiling keeps the steady-state query rate at one cheap
// SELECT a minute even for a day-long TTL.
//
// It is a variable only so a test can pin the period instead of sleeping.
var taskChainQuotaSweepInterval = func(ttl time.Duration) time.Duration {
	period := ttl / 4
	if period < 10*time.Second {
		return 10 * time.Second
	}
	if period > time.Minute {
		return time.Minute
	}
	return period
}

// resetExpiredTaskChainQuota runs one sweep pass and applies its result to the
// live task handles. Best-effort by design: the sweep is a recovery path for a
// parked state, so a failure here must log and be retried on the next tick — it
// must never take down the caller (a startup, or the sweeper loop).
//
// Returns how many chain entries went back to ready.
func (s *Server) resetExpiredTaskChainQuota(ttl time.Duration) int {
	if s == nil || s.m == nil || s.m.pg == nil || ttl <= 0 {
		return 0
	}
	resets, err := s.m.pg.ResetExpiredTaskLLMProfileQuota(ttl)
	if err != nil {
		log.Printf("[task-quota-ttl] 恢复额度耗尽条目失败（下一轮重试）: %v", err)
		return 0
	}
	for _, entry := range resets {
		log.Printf("[task-quota-ttl] task %d: profile #%d 额度耗尽已超过 %v（耗尽于 %s），转回 ready%s；上次错误: %s",
			entry.TaskID, entry.ProfileID, ttl.Round(time.Second), entry.ExhaustedAt.Local().Format("01-02 15:04:05"),
			cursorRestoredNote(entry.CursorRestored), truncateQuotaReasonForLog(entry.Reason, 200))
		s.applyQuotaReset(entry.TaskID)
	}
	return len(resets)
}

func cursorRestoredNote(restored bool) string {
	if restored {
		return "，单成员链指针已回位（后续调用重新使用该 profile）"
	}
	return "，指针保持不变（多成员链保持既有的链尾标记语义）"
}

func truncateQuotaReasonForLog(value string, max int) string {
	value = strings.TrimSpace(value)
	if max <= 0 || len(value) <= max {
		return value
	}
	return value[:max] + "…"
}

// applyQuotaReset mirrors the committed chain state onto the live handle and
// wakes the task, so the planner loop stops idling on the restored profile
// without waiting for its next heartbeat.
//
// The quota-blocked intent reopen mirrors the two existing recovery paths
// (server_mgmt.go's profile-delete restore and Manager.ReplaceTaskLLMProfiles):
// intents parked with blocked_reason='llm_quota_exhausted' are exactly the work
// that was abandoned because no profile could run, and they are now runnable
// again. Terminal tasks are exempt for the same reason documented there.
func (s *Server) applyQuotaReset(taskID int64) {
	pt, err := s.m.pg.GetTask(taskID)
	if err != nil || pt == nil {
		if err != nil {
			log.Printf("[task-quota-ttl] task %d: 重新读取任务失败: %v", taskID, err)
		}
		return
	}
	s.syncTaskLLMState(pt)
	handle, ok := s.m.Task(strconv.FormatInt(pt.ID, 10))
	if !ok || handle == nil {
		return
	}
	if db.IsTerminal(pt.Status) {
		return
	}
	if s.taskRuntimeAvailable(handle, "planner", "worker") {
		if _, reopenErr := handle.Store.ReopenIntentsByBlockedReason(db.IntentBlockedLLMQuota); reopenErr != nil {
			log.Printf("[task-quota-ttl] task %d: 重开额度阻塞意图失败: %v", pt.ID, reopenErr)
		}
	}
	handle.Notify()
}

// startTaskChainQuotaSweeper starts the poll loop. Not started when the knob is 0
// (disabled) or when there is no database (tests, idle deployments), so an
// unconfigured process does no extra work at all.
//
// F228/R240 追加5 — a NEGATIVE value does NOT stop the sweeper. taskChainQuotaTTL()
// treats a negative duration as a typo, logs it, and falls back to the 1h default,
// so the loop below still starts (ttl > 0). That is deliberate — the same
// reasoning as F222's "a typo must not weaken the ceiling": silently disabling
// automatic recovery because someone typed "-1h" would re-park every
// quota_exhausted entry forever, which is the exact state F226 exists to clear.
// This comment previously claimed "0/negative (disabled)"; it now says what the
// code does. Use 0 to disable.
func (s *Server) startTaskChainQuotaSweeper() {
	if s == nil || s.m == nil || s.m.pg == nil || s.ctx == nil {
		return
	}
	ttl := taskChainQuotaTTL()
	if ttl <= 0 {
		log.Printf("[task-quota-ttl] %s=0，自动恢复已关闭（额度耗尽条目保持现状，仅编辑链可清除）", taskChainQuotaTTLEnv)
		return
	}
	period := taskChainQuotaSweepInterval(ttl)
	log.Printf("[task-quota-ttl] 已启用：额度耗尽超过 %v 的链条目自动转回 ready（每 %v 扫描；%s=0 可关闭）",
		ttl, period, taskChainQuotaTTLEnv)
	panicsafe.Go("task-quota-ttl", func() {
		// One startup pass settles anything that expired while the process was
		// down, so a restart does not have to wait a full period.
		s.resetExpiredTaskChainQuota(ttl)
		ticker := time.NewTicker(period)
		defer ticker.Stop()
		for {
			select {
			case <-s.ctx.Done():
				return
			case <-ticker.C:
				panicsafe.Do("task-quota-ttl", func() {
					s.resetExpiredTaskChainQuota(ttl)
				})
			}
		}
	})
}
