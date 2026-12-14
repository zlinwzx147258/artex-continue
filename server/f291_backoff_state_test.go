package server

// F291 · 红/绿：退避状态机被 spool 的「成功语义」反噬。
//
// R357 受控停机验收（90 秒窗口，PG 全程不可用，一个活跃任务）实测：
//
//	日志 448 行（目标 ≤25）
//	down_seconds 分布: 0s×51、1s×5、3s×3、11s×1
//	ENTER 60 次 / 误判恢复 59 次
//	⇒ 退避窗口永远升不到 30s 上限
//
// 根因链（本文件的夹具逐环复现）：
//
//	① db/exploration.go 的 AppendActivity 在 spool 接管后返回 (0, nil)
//	② server/engine.go 看到 err == nil ⇒ 认为「PG 恢复了」⇒ db.NotePGSuccess()
//	③ availability 状态机的 down/fails 被清零
//	④ 下一次失败又从 1s 开始退避 ⇒ 永远升不到 30s
//	⑥ 每 1-3 秒刷一行 ⇒ 125 秒 448 行
//
// 本文件不伪造错误：用「指向一个没人监听的端口」的死句柄制造真实的连接拒绝，
// R339/R357 现场 PG 停掉时拿到的就是这一类（连 SQLSTATE 都没有）。
//
// 关键旁证（lead 在 R357 之后的第二次意外停机里实测）：日志出现过
// 「已持续 6m0s，累计 7 次失败，按 30s 退避」—— 说明退避本身是对的，**只在没有
// activity 写入的静默窗口**才升得上去。一旦 worker/planner 动起来就被清零。
// 所以修法必须保住「静默窗口才升档」这个正确行为，而不是绕过状态机。

import (
	"fmt"
	"log"
	"os"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/Autumn-27/artex/db"
)

// f291BackoffEngine builds the minimal Engine appendActivity needs.
func f291BackoffEngine() *Engine { return &Engine{} }

// f291BackoffTask points the engine at a dead store (writes always fail with a
// connection error, and the spool IS attached so the takeover path is exercised).
func f291BackoffTask(t *testing.T, spoolParent string) *Task {
	t.Helper()
	d := f275DeadDBForServer(t)
	d.SetSpoolDataDir(spoolParent)
	return &Task{ID: "f291-backoff", ExpID: 1, Store: d.Exploration(1)}
}

// captureF291Logs redirects the standard logger into a buffer for the duration of
// one test, returning a reader for the accumulated output.
func captureF291Logs(t *testing.T) func() (int, string) {
	t.Helper()
	var mu sync.Mutex
	var buf strings.Builder
	log.SetOutput(f291LogWriter(func(p []byte) (int, error) {
		mu.Lock()
		buf.Write(p)
		mu.Unlock()
		return len(p), nil
	}))
	t.Cleanup(func() { log.SetOutput(os.Stderr) })
	return func() (int, string) {
		mu.Lock()
		defer mu.Unlock()
		s := buf.String()
		return strings.Count(s, "\n"), s
	}
}

type f291LogWriter func([]byte) (int, error)

func (f f291LogWriter) Write(p []byte) (int, error) { return f(p) }

// TestF291SpooledWriteDoesNotResetBackoff is the task's main assertion for defect 1.
//
// RED (before the fix): every spooled activity write returns (0, nil), so the engine
// calls db.NotePGSuccess() once per record. The state machine never accumulates
// failures: each iteration ends with down=false and fails=0, the backoff window is
// forever 1s, and one "已恢复: 不可用 0s" line is printed per record — the exact
// shape of R357's 59 false recoveries.
//
// GREEN (after the fix): a spooled write is NOT a recovery. down stays true, fails
// keeps climbing, the window escalates 1→2→4→8→16→30s, and the guard prints at most
// one transition line for the whole episode.
func TestF291SpooledWriteDoesNotResetBackoff(t *testing.T) {
	// Inject a clock so the test can advance time without waiting 90s.
	clock := time.Unix(1700000000, 0)
	var guardMu sync.Mutex
	var guardLines []string
	guard := db.NewAvailabilityForTest(
		func() time.Time { return clock },
		func(format string, args ...any) {
			guardMu.Lock()
			guardLines = append(guardLines, fmt.Sprintf(format, args...))
			guardMu.Unlock()
		},
	)
	prev := db.SetPGAvailabilityForTest(guard)
	t.Cleanup(func() { db.SetPGAvailabilityForTest(prev) })

	task := f291BackoffTask(t, t.TempDir())
	e := f291BackoffEngine()
	count := captureF291Logs(t)

	// 40 steps over a simulated 90-second outage: production reached ~10 records/min
	// per task during a stall, and R357's window was 125s, so 40 records is the
	// realistic order of magnitude that produced 448 lines.
	const steps = 40
	for i := 0; i < steps; i++ {
		clock = clock.Add(2 * time.Second) // 2s per step ⇒ 80s of outage
		_, err := e.appendActivity(task, db.Activity{
			Worker: "worker", Kind: "tool_use", Tool: "bash", Summary: "f291 step",
		})
		if err != nil {
			t.Fatalf("第 %d 步：spool 已接管，appendActivity 不应返回错误，得到 %v", i, err)
		}
	}

	// ① The state machine must still consider PostgreSQL DOWN. RED: down==false
	//    because the last spooled write was misread as a recovery.
	snap := guard.Snapshot()
	if !snap.Down {
		t.Fatalf("缺陷 1 红/绿：%d 次 spool 接管之后状态机应为 down=true，得到 down=%v fails=%d "+
			"（红=每次都被 NotePGSuccess 清零；这正是 59 次误判恢复的来源）",
			steps, snap.Down, snap.Fails)
	}

	// ② The failure count must have accumulated, not reset to 0/1.
	if snap.Fails < 5 {
		t.Fatalf("缺陷 1 红/绿：%d 次失败应累计到 fails≥5，得到 fails=%d "+
			"（红=被反复清零，退避窗口永远停在 1s）", steps, snap.Fails)
	}

	// ③ The backoff must have climbed to its 30s cap. RED: NextProbeIn stays ~1s.
	if snap.NextProbeIn < 20*time.Second {
		t.Fatalf("缺陷 1 红/绿：退避窗口应升到接近 30s 上限，得到 NextProbeIn=%v "+
			"（红=永远 1s，这就是「每 1-3 秒刷一行」的原因）", snap.NextProbeIn)
	}

	// ④ The false-recovery line must NOT appear. RED: one per record (R357: 59).
	total, text := count()
	if got := strings.Count(text, "已恢复"); got > 0 {
		t.Fatalf("缺陷 1 红/绿：PG 全程不可用期间出现了 %d 条「PostgreSQL 已恢复」误判行 "+
			"（红=R357 的 59 次）；状态机被 spool 的成功语义反噬", got)
	}

	// ⑤ Log folding: the window must stay bounded. RED was ~2 lines/record ⇒ 480.
	//    GREEN: at most the transition line + a 5-minute summary + a few stragglers.
	if total > 25 {
		t.Fatalf("缺陷 1 红/绿：%d 条记录产生了 %d 行日志（目标 ≤25，红≈480）:\n%s", steps, total, text)
	}

	guardMu.Lock()
	gLines := len(guardLines)
	guardMu.Unlock()
	if gLines == 0 {
		t.Fatal("守卫一行都没打 —— 故障变成完全静默，运维将失去信号")
	}
	t.Logf("缺陷 1 绿：%d 次 spool 接管 → down=%v fails=%d NextProbeIn=%v；"+
		"engine 日志=%d 行，守卫=%d 行（红≈480 行 / 59 次误判恢复）",
		steps, snap.Down, snap.Fails, snap.NextProbeIn.Round(time.Second), total, gLines)
}

// TestF291RealRecoveryStillClearsBackoff pins the other half of the requirement: the
// fix must not turn the state machine into something that can never recover. A row
// that genuinely reaches PostgreSQL (a live handle) must still clear the guard
// immediately and print exactly one recovery line.
//
// This is the regression risk of the fix: the deferred branch returns early with
// (0, nil), so an implementation that is too eager would skip NotePGSuccess for
// real writes too and leave the process permanently "down".
func TestF291RealRecoveryStillClearsBackoff(t *testing.T) {
	pg := f99OpenDB(t)
	if pg == nil {
		t.Skip("无测试库配置，跳过需要真实 PG 的恢复断言")
	}
	t.Cleanup(func() { pg.Close() })

	clock := time.Unix(1700000000, 0)
	var guardMu sync.Mutex
	var guardLines []string
	guard := db.NewAvailabilityForTest(
		func() time.Time { return clock },
		func(format string, args ...any) {
			guardMu.Lock()
			guardLines = append(guardLines, fmt.Sprintf(format, args...))
			guardMu.Unlock()
		},
	)
	prev := db.SetPGAvailabilityForTest(guard)
	t.Cleanup(func() { db.SetPGAvailabilityForTest(prev) })

	// Drive the state machine into "down" through the guard's own API, then prove a
	// real write lifts it.
	realErr := f281ConnErr(t)
	if !db.NotePGError(realErr) {
		t.Fatal("夹具失效：真实拨号错误未被守卫认领")
	}
	if !guard.Snapshot().Down {
		t.Fatal("夹具失效：守卫未进入 down")
	}

	expID, err := pg.CreateExploration("F291 recovery", "prove a real write still clears the guard")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _, _ = pg.Exec(`DELETE FROM explorations WHERE id=$1`, expID) })

	task := &Task{ID: "f291-recovery", ExpID: expID, Store: pg.Exploration(expID)}
	e := f291BackoffEngine()
	count := captureF291Logs(t)

	id, err := e.appendActivity(task, db.Activity{Worker: "worker", Kind: "result", Summary: "f291 real write"})
	if err != nil {
		t.Fatalf("真实句柄写入失败: %v", err)
	}
	if id == 0 {
		t.Fatal("真实写进 PG 的行应返回非零 id（0 是 spool 接管的语义）")
	}
	if snap := guard.Snapshot(); snap.Down {
		t.Fatalf("真实写入之后状态机仍为 down（fails=%d）—— 恢复被修法破坏了", snap.Fails)
	}
	guardMu.Lock()
	recovered := 0
	for _, l := range guardLines {
		if strings.Contains(l, "已恢复") {
			recovered++
		}
	}
	guardMu.Unlock()
	if recovered != 1 {
		t.Fatalf("恢复行应为 1 条，得到 %d 条", recovered)
	}
	if n, out := count(); n != 0 {
		t.Logf("注意：engine 在成功路径上打了 %d 行（预期 0，除非发生重试）:\n%s", n, out)
	}
	t.Logf("缺陷 1 绿（恢复沿）：真实写入 id=%d → down=false，恢复行 1 条", id)
}

// TestF291DeferredSignalIsExplicit pins the db-layer contract the engine relies on:
// a spooled write reports deferred!=nil with err==nil and id==0, while a real write
// reports deferred==nil with id>=1. If this contract drifts, the engine silently
// reverts to treating spool takeovers as recoveries.
func TestF291DeferredSignalIsExplicit(t *testing.T) {
	d := f275DeadDBForServer(t)
	d.SetSpoolDataDir(t.TempDir())
	store := d.Exploration(1)

	id, deferred, err := store.AppendActivityDeferred(db.Activity{Worker: "worker", Kind: "tool_use", Tool: "bash", Summary: "f291 deferred"})
	if err != nil {
		t.Fatalf("spool 接管时 err 应为 nil（记录没丢），得到 %v", err)
	}
	if deferred == nil {
		t.Fatal("spool 接管时 deferred 必须非 nil —— 否则 engine 无从区分「写进 PG」和「被转存」")
	}
	if id != 0 {
		t.Fatalf("spool 接管时 id 应为 0（无行号），得到 %d", id)
	}
	if !db.IsUnavailable(deferred) {
		t.Fatalf("deferred 应携带原始连接错误，得到 %v", deferred)
	}
	// The legacy signature must stay consistent with the new one.
	if legacyID, legacyErr := store.AppendActivity(db.Activity{Kind: "tool_use", Worker: "worker"}); legacyID != 0 || legacyErr != nil {
		t.Fatalf("AppendActivity 兼容层返回 (%d,%v)，期望 (0,nil)", legacyID, legacyErr)
	}
	t.Log("缺陷 1 绿（契约）：spool 接管 = (id=0, deferred≠nil, err=nil)")
}

// TestF291RedMechanismReproduces proves the red is real, using the SAME fixture and
// the SAME state machine — only the pre-fix code path:
//
//	legacy AppendActivity (returns 0,nil on spool takeover) + NotePGSuccess
//
// i.e. exactly what server/engine.go did before the fix. It must reset the guard to
// healthy and print a false "已恢复: 不可用 0s" line, which is the mechanism behind
// R357's 59 false recoveries and the 448-line window. If this test ever stops
// failing to reproduce, the green above is no longer proving anything.
func TestF291RedMechanismReproduces(t *testing.T) {
	clock := time.Unix(1700000000, 0)
	var guardMu sync.Mutex
	var guardText strings.Builder
	guard := db.NewAvailabilityForTest(
		func() time.Time { return clock },
		func(format string, args ...any) {
			guardMu.Lock()
			guardText.WriteString(fmt.Sprintf(format, args...) + "\n")
			guardMu.Unlock()
		},
	)
	prev := db.SetPGAvailabilityForTest(guard)
	t.Cleanup(func() { db.SetPGAvailabilityForTest(prev) })

	d := f275DeadDBForServer(t)
	d.SetSpoolDataDir(t.TempDir())
	store := d.Exploration(1)

	// Pre-fix engine loop, verbatim: the spool takes the row, AppendActivity says
	// (0, nil), the caller reads nil as success and reports a recovery.
	var recoveries int
	for i := 0; i < 10; i++ {
		clock = clock.Add(2 * time.Second)
		id, err := store.AppendActivity(db.Activity{Worker: "worker", Kind: "tool_use", Tool: "bash"})
		if err != nil || id != 0 {
			t.Fatalf("夹具失效：期望 spool 接管返回 (0,nil)，得到 (%d,%v)", id, err)
		}
		db.NotePGSuccess() // ← 这就是被修掉的那一行
		recoveries++
	}

	// The red outcome: the guard believes PG is healthy even though every single
	// write went to the spool.
	if snap := guard.Snapshot(); snap.Down {
		t.Fatalf("RED 未复现：旧路径下状态机仍为 down（fails=%d）—— 夹具不再代表修前行为", snap.Fails)
	}
	guardMu.Lock()
	text := guardText.String()
	guardMu.Unlock()
	got := strings.Count(text, "已恢复")
	if got < recoveries {
		t.Fatalf("RED 未复现：%d 次 NotePGSuccess 只产生 %d 条误判恢复行（期望 ≥%d）", recoveries, got, recoveries)
	}
	if !strings.Contains(text, "不可用 0s") {
		t.Fatalf("RED 未复现：缺少「不可用 0s」形态的误判恢复行:\n%s", text)
	}
	t.Logf("RED 已复现：旧路径 10 次 spool 接管 → %d 次误判恢复（含「不可用 0s」），"+
		"fails 被清零 ⇒ 退避窗口永远回到 1s。这与 R357 的 down_seconds 分布 0s×51/1s×5/3s×3/11s×1 同形。", got)
}

// TestF291WindowLinesDropsFromStormToQuiet is the task's headline acceptance:
// "从 448 行降到 ≤25 行".
//
// Both arms run the SAME fixture, the SAME injected clock and the SAME state
// machine, over the SAME simulated 90-second outage with the SAME record rate
// (R357 observed ~1 activity record per 1.5s from one busy task ⇒ 60 records over
// 90s). The ONLY difference is the code path:
//
//	RED   = pre-fix loop: legacy AppendActivity + NotePGSuccess on every nil error
//	GREEN = fixed engine.appendActivity (deferred signal, no false success)
//
// Lines are counted from ONE place: every log.Printf and every guard line goes into
// the same buffer, so the number is the real total an operator would see.
func TestF291WindowLinesDropsFromStormToQuiet(t *testing.T) {
	const (
		records = 60 // ~90s at R357's observed rate
		limit   = 25 // R357's target
	)

	run := func(t *testing.T, fixed bool) (lines int, recovered int, fails int, backoff time.Duration) {
		t.Helper()
		clock := time.Unix(1700000000, 0)

		var mu sync.Mutex
		var buf strings.Builder
		w := f291LogWriter(func(p []byte) (int, error) {
			mu.Lock()
			buf.Write(p)
			mu.Unlock()
			return len(p), nil
		})
		log.SetOutput(w)
		t.Cleanup(func() { log.SetOutput(os.Stderr) })

		// The guard writes through the SAME sink: its folding is part of the count.
		guard := db.NewAvailabilityForTest(
			func() time.Time { return clock },
			func(format string, args ...any) { log.Printf(format, args...) },
		)
		prev := db.SetPGAvailabilityForTest(guard)
		t.Cleanup(func() { db.SetPGAvailabilityForTest(prev) })

		store := f291BackoffTask(t, t.TempDir()).Store
		task := &Task{ID: "f291-window", ExpID: 1, Store: store}
		e := f291BackoffEngine()

		for i := 0; i < records; i++ {
			clock = clock.Add(1500 * time.Millisecond)
			rec := db.Activity{Worker: "worker", Kind: "tool_use", Tool: "bash", Summary: "f291 window"}
			if fixed {
				if _, err := e.appendActivity(task, rec); err != nil {
					t.Fatalf("green 路径返回错误: %v", err)
				}
				continue
			}
			// Pre-fix path, character for character.
			if _, err := store.AppendActivity(rec); err != nil {
				t.Fatalf("red 夹具失效: %v", err)
			}
			db.NotePGSuccess()
		}

		snap := guard.Snapshot()
		mu.Lock()
		text := buf.String()
		mu.Unlock()
		return strings.Count(text, "\n"), strings.Count(text, "已恢复"), snap.Fails, snap.NextProbeIn
	}

	redLines, redRecovered, redFails, redBackoff := run(t, false)
	greenLines, greenRecovered, greenFails, greenBackoff := run(t, true)

	// RED must actually be the storm, otherwise the comparison proves nothing.
	if redLines <= limit {
		t.Fatalf("RED 未复现风暴：修前路径只打了 %d 行（≤%d），夹具不再代表 R357 的 448 行", redLines, limit)
	}
	if redRecovered == 0 {
		t.Fatal("RED 未复现：修前路径没有任何「已恢复」误判行")
	}

	// GREEN must land under the target.
	if greenLines > limit {
		t.Fatalf("缺陷 1 验收失败：修后 %d 条记录仍产生 %d 行（目标 ≤%d）", records, greenLines, limit)
	}
	if greenRecovered != 0 {
		t.Fatalf("缺陷 1 验收失败：修后仍有 %d 条「已恢复」误判行", greenRecovered)
	}
	if greenFails < records {
		t.Fatalf("缺陷 1 验收失败：修后失败计数应累计到 %d，得到 %d（退避无法升档）", records, greenFails)
	}
	if greenBackoff < 20*time.Second {
		t.Fatalf("缺陷 1 验收失败：修后退避应升到接近 30s，得到 %v", greenBackoff)
	}

	t.Logf("缺陷 1 验收（90s 模拟窗口 / %d 条记录）：\n"+
		"  红（修前）: %d 行、%d 次误判恢复、fails 被清零至 %d、退避 %v\n"+
		"  绿（修后）: %d 行、%d 次误判恢复、fails=%d、退避 %v\n"+
		"  ⇒ 行数 %d → %d（目标 ≤%d，R357 生产实测 448）",
		records, redLines, redRecovered, redFails, redBackoff.Round(time.Second),
		greenLines, greenRecovered, greenFails, greenBackoff.Round(time.Second),
		redLines, greenLines, limit)
}
