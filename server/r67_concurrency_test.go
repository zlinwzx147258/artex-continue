package server

// =====================================================================
// R67 · 并发安全深度验证（**本机无 gcc → 无 -race**，全部为替代证据）
//
// `CGO_ENABLED=1 go build -race ./cmd/artex/` 在本机直接失败：
//     # runtime/cgo
//     cgo: C compiler "gcc" not found: exec: "gcc": executable file not found in %PATH%
// 所以本文件里没有任何 race detector 结论。用的是两类替代证据：
//   A. goroutine 泄漏实测 —— runtime.NumGoroutine / 定向栈帧计数
//   B. 定向压测 + 不变式断言 —— 并发跑，断言结果一致或某不变量恒成立
//
// 覆盖：F90/F98 logsink 三处丢弃、F110 diskguard 周期 goroutine、
// R24 agentsForTask 双检锁 + generation guard、broadcast 订阅、
// intercept 双检缓存、F46 setGoalWatermark 原子性。
//
// 只读生产代码，不改任何生产逻辑。
// =====================================================================

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Autumn-27/artex/db"
	"github.com/Autumn-27/artex/intercept"
	"github.com/Autumn-27/artex/selfupdate"
)

// ---------------------------------------------------------------------
// 辅助
// ---------------------------------------------------------------------

// r67Settle 等到 goroutine 数回落到 want+within 以内。背景 goroutine（DB 池、
// GC worker）会波动，所以重试采样而不是只采一次。
func r67Settle(t *testing.T, want, within int) (int, bool) {
	t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	last := runtime.NumGoroutine()
	for time.Now().Before(deadline) {
		last = runtime.NumGoroutine()
		if last <= want+within {
			return last, true
		}
		time.Sleep(100 * time.Millisecond)
	}
	return last, false
}

// r67CountFrame 数包含给定函数帧的 goroutine 数（沿用 f107LoopCount 的思路）。
// 比 NumGoroutine 总量稳：不受 DB 池/后台 goroutine 波动影响。
func r67CountFrame(frame string) int {
	buf := make([]byte, 1<<22)
	n := runtime.Stack(buf, true)
	c := 0
	for _, line := range strings.Split(string(buf[:n]), "\n") {
		if strings.Contains(line, frame) {
			c++
		}
	}
	return c
}

func r67Write(t *testing.T, path, body string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(body), 0o644); err != nil {
		t.Fatal(err)
	}
}

// ---------------------------------------------------------------------
// A. goroutine 泄漏实测
// ---------------------------------------------------------------------

// TestR67LogSinkSubscribeUnsubscribeNoLeak —— subscribe/unsubscribe 循环不得泄漏。
//
// 泄漏路径：若 unsub() 不 close(ch)，消费者永远阻塞在 range ch 上，每轮泄漏一个
// goroutine —— 这正是「SSE 断开后连接不回收」的形态。这里每一轮都等到消费者真正
// 退出才进下一轮，所以一次泄漏就会卡在 5s 超时上，而不是被总数掩盖。
func TestR67LogSinkSubscribeUnsubscribeNoLeak(t *testing.T) {
	s := &logSinkT{cap: 64, subs: map[chan LogLine]struct{}{}}

	for i := 0; i < 20; i++ { // 预热
		ch, unsub := s.subscribe()
		go func() {
			for range ch {
			}
		}()
		s.add(LogLine{Text: "warm"})
		unsub()
	}
	base, _ := r67Settle(t, runtime.NumGoroutine(), 3)

	const rounds = 300
	for i := 0; i < rounds; i++ {
		ch, unsub := s.subscribe()
		done := make(chan struct{})
		go func() {
			defer close(done)
			for range ch {
			}
		}()
		s.add(LogLine{Text: "x"})
		unsub()
		select {
		case <-done:
		case <-time.After(5 * time.Second):
			t.Fatalf("第 %d 轮：退订后消费者 goroutine 未退出（channel 没被 close → 泄漏）", i)
		}
	}

	s.mu.Lock()
	nsubs := len(s.subs)
	s.mu.Unlock()
	if nsubs != 0 {
		t.Fatalf("退订后 subs 残留 %d 个订阅者（map 无界增长）", nsubs)
	}
	after, ok := r67Settle(t, base, 5)
	if !ok {
		t.Fatalf("logsink 订阅循环 %d 轮后 goroutine 泄漏：%d -> %d", rounds, base, after)
	}
	t.Logf("logsink subscribe/unsubscribe %d 轮：goroutine %d -> %d，subs 清空", rounds, base, after)
}

// TestR67BroadcasterSubscribePublishNoLeak —— broadcast 订阅/退订同样不得泄漏，
// 且退订后必须删掉空的 task 键（否则 subs map 按 task 无界增长）。
func TestR67BroadcasterSubscribePublishNoLeak(t *testing.T) {
	b := NewBroadcaster()
	for i := 0; i < 20; i++ {
		ch, unsub := b.Subscribe("warm")
		go func() {
			for range ch {
			}
		}()
		b.Publish("warm", db.Activity{ID: 1})
		unsub()
	}
	base, _ := r67Settle(t, runtime.NumGoroutine(), 3)

	const rounds = 300
	for i := 0; i < rounds; i++ {
		task := fmt.Sprintf("t%d", i%7)
		ch, unsub := b.Subscribe(task)
		done := make(chan struct{})
		go func() {
			defer close(done)
			for range ch {
			}
		}()
		b.Publish(task, db.Activity{ID: int64(i)})
		unsub()
		select {
		case <-done:
		case <-time.After(5 * time.Second):
			t.Fatalf("第 %d 轮：broadcast 退订后消费者未退出", i)
		}
	}

	b.mu.Lock()
	tasks := len(b.subs)
	b.mu.Unlock()
	if tasks != 0 {
		t.Fatalf("退订后 subs 残留 %d 个 task 键（空 map 条目泄漏）", tasks)
	}
	after, ok := r67Settle(t, base, 5)
	if !ok {
		t.Fatalf("broadcast 订阅 %d 轮后 goroutine 泄漏：%d -> %d", rounds, base, after)
	}
	t.Logf("broadcast Subscribe/Publish %d 轮：goroutine %d -> %d，subs 清空", rounds, base, after)
}

// TestR67DiskGuardPeriodicGoroutineExits —— F110 的周期 goroutine 在 ctx 取消后
// 必须退出。泄漏路径：循环里的 select 漏掉 ctx.Done()，或长 interval 时阻塞在
// time.After 上无法被取消 → 每次配置变更叠加一个永不退出的监控 goroutine。
func TestR67DiskGuardPeriodicGoroutineExits(t *testing.T) {
	if !diskProbePlatformSupported {
		t.Skip("当前平台不支持卷用量查询，Run 会立即返回")
	}
	g := &diskGuard{
		probe: diskProbeVolume,
		now:   time.Now,
		prev:  map[string]diskGuardSample{},
		cfgOverride: &diskGuardConfig{Enabled: true, WarnPct: 80, ErrorPct: 90, CriticalPct: 95,
			Interval: time.Millisecond},
	}
	g.dataDir = t.TempDir()

	if n := r67CountFrame("(*diskGuard).Run"); n != 0 {
		t.Fatalf("前置条件不成立：已有 %d 个 diskGuard.Run 在跑", n)
	}

	ctx, cancel := context.WithCancel(context.Background())
	exited := make(chan struct{})
	go func() { defer close(exited); g.Run(ctx) }()

	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) && r67CountFrame("(*diskGuard).Run") == 0 {
		time.Sleep(5 * time.Millisecond)
	}
	time.Sleep(80 * time.Millisecond) // 至少跑完几轮，证明它确实在循环
	cancel()

	select {
	case <-exited:
	case <-time.After(5 * time.Second):
		t.Fatalf("ctx 取消后 diskGuard.Run 未退出（goroutine 泄漏）")
	}
	if n := r67CountFrame("(*diskGuard).Run"); n != 0 {
		t.Fatalf("Run 已返回但仍有 %d 个 diskGuard.Run 帧", n)
	}
	t.Logf("diskguard：ctx 取消后周期 goroutine 正常退出")
}

// TestR67DiskGuardNeverDeletesUnderCriticalLoad 是 F110「只告警，绝不删除」的
// 并发强化版：注入恒定 critical 水位的 probe，让监控真的按毫秒间隔循环告警，
// 同时反复核对文件仍在。
func TestR67DiskGuardNeverDeletesUnderCriticalLoad(t *testing.T) {
	dir := t.TempDir()
	keep := []string{"a.txt", "tasks/b.txt", "transcripts/deep/c.txt"}
	for _, rel := range keep {
		r67Write(t, filepath.Join(dir, filepath.FromSlash(rel)), "keep")
	}

	var probes atomic.Int64
	g := &diskGuard{
		probe: func(string) (diskProbeResult, error) {
			probes.Add(1)
			const total = uint64(1000)
			return diskProbeResult{volume: "FAKEVOL", free: total / 100, total: total}, nil // 99% used
		},
		now:  time.Now,
		prev: map[string]diskGuardSample{},
		cfgOverride: &diskGuardConfig{Enabled: true, WarnPct: 80, ErrorPct: 90, CriticalPct: 95,
			Interval: time.Millisecond},
	}
	g.dataDir = dir

	ctx, cancel := context.WithCancel(context.Background())
	var wg sync.WaitGroup
	wg.Add(1)
	go func() { defer wg.Done(); g.Run(ctx) }()

	for i := 0; i < 50; i++ {
		time.Sleep(10 * time.Millisecond)
		for _, rel := range keep {
			if _, err := os.Stat(filepath.Join(dir, filepath.FromSlash(rel))); err != nil {
				t.Fatalf("第 %d 次核对：diskguard 动了文件 %s（违反「只告警不删」）: %v", i, rel, err)
			}
		}
	}
	cancel()
	wg.Wait()

	for _, rel := range keep {
		if _, err := os.Stat(filepath.Join(dir, filepath.FromSlash(rel))); err != nil {
			t.Fatalf("运行结束后 %s 消失: %v", rel, err)
		}
	}
	if probes.Load() == 0 {
		t.Fatal("probe 从未被调用（监控没真的跑起来，这个断言没有分量）")
	}
	t.Logf("diskguard critical 档并发运行：probe 调用 %d 次，%d 个文件全部保留", probes.Load(), len(keep))
}

// TestR67UpdateHubSubscribePublishNoLeak —— F86 的第三处「锁内 close」。
//
// updateHub.fanout 与 subscribe 的 unsub 都用 h.mu 串行化，语义与 logsink.add /
// broadcast.Publish 完全同构。这里压测订阅/退订循环：退订后消费者必须因 close 退出，
// 且 subs 必须清空。三种实现同构 → 这一条同时回归了「同族写法没有漏一个」。
func TestR67UpdateHubSubscribePublishNoLeak(t *testing.T) {
	h := &updateHub{cur: updateProgress{Percent: -1}, subs: map[chan updateProgress]struct{}{}}

	for i := 0; i < 20; i++ { // 预热
		ch, unsub := h.subscribe()
		go func() {
			for range ch {
			}
		}()
		h.publish(selfupdate.PhaseDownload, 10, "warm")
		unsub()
	}
	base, _ := r67Settle(t, runtime.NumGoroutine(), 3)

	const rounds = 300
	for i := 0; i < rounds; i++ {
		ch, unsub := h.subscribe()
		done := make(chan struct{})
		go func() {
			defer close(done)
			for range ch {
			}
		}()
		h.publish(selfupdate.PhaseDownload, i%100, "x")
		unsub()
		select {
		case <-done:
		case <-time.After(5 * time.Second):
			t.Fatalf("第 %d 轮：updateHub 退订后消费者未退出（没 close → panic/泄漏风险）", i)
		}
	}

	h.mu.Lock()
	n := len(h.subs)
	h.mu.Unlock()
	if n != 0 {
		t.Fatalf("退订后 updateHub.subs 残留 %d 个订阅者", n)
	}
	after, ok := r67Settle(t, base, 5)
	if !ok {
		t.Fatalf("updateHub 订阅 %d 轮后 goroutine 泄漏：%d -> %d", rounds, base, after)
	}
	t.Logf("updateHub Subscribe/Publish %d 轮：goroutine %d -> %d，subs 清空", rounds, base, after)
}

// ---------------------------------------------------------------------
// B. 定向压测 + 不变式断言
// ---------------------------------------------------------------------

// TestR67LogSinkSeqMonotonicUnderConcurrentWriters 是 logsink 的核心并发不变量。
//
// add() 在 s.mu 下做 `s.seq++; l.Seq = s.seq`。若这行被移出临界区，并发写者会拿到
// 重复 Seq，而 /api/logs 的游标语义是 recent(since=cursor) → 漏行或重复行。
//
// 断言 5 条不变量：
//  1. seq == 写入总数（没有写者绕过临界区）；
//  2. 环内 Seq 严格递增且互不重复；
//  3. 环长永不超过 cap；
//  4. ringDropped == seq - len(ring)（计数精确；/api/logs 把它当权威数字，
//     F104 修过一次「notice 置换的那行没被计数」）；
//  5. 环内至多 1 条丢弃提示（多插会蚕食有效容量）。
func TestR67LogSinkSeqMonotonicUnderConcurrentWriters(t *testing.T) {
	const writers = 12
	const perWriter = 500
	const ringCap = 128

	s := &logSinkT{cap: ringCap, subs: map[chan LogLine]struct{}{}}

	// 起一个真订阅者，让 fanout 路径也在临界区内被走到。
	ch, unsub := s.subscribe()
	var consWG sync.WaitGroup
	var consumed atomic.Int64
	consWG.Add(1)
	go func() {
		defer consWG.Done()
		for range ch {
			consumed.Add(1)
		}
	}()

	var wg sync.WaitGroup
	start := make(chan struct{})
	for w := 0; w < writers; w++ {
		wg.Add(1)
		go func(w int) {
			defer wg.Done()
			<-start
			for i := 0; i < perWriter; i++ {
				s.add(LogLine{Text: fmt.Sprintf("w%d-%d", w, i)})
			}
		}(w)
	}
	close(start)
	wg.Wait()

	ringDropped, _, _ := s.Dropped()
	s.mu.Lock()
	finalSeq, ringLen := s.seq, len(s.ring)
	ringCopy := make([]LogLine, len(s.ring))
	copy(ringCopy, s.ring)
	s.mu.Unlock()

	total := int64(writers * perWriter)
	// 不变量1：seq 必须覆盖全部真实写入，且多出来的只能是丢弃提示。
	// noteRingDropLocked 每 cap 次写入最多插入 1 条提示（各占一个 Seq），所以
	// 上界是 total + total/cap + 1；下界是 total（一条都不能少）。
	if finalSeq < total {
		t.Fatalf("不变量1 破：seq=%d < 写入总数 %d（有写者的 Seq 被吞掉）", finalSeq, total)
	}
	if maxSeq := total + total/int64(ringCap) + 2; finalSeq > maxSeq {
		t.Fatalf("不变量1 破：seq=%d > 上界 %d（多出的 Seq 远多于丢弃提示的插入率，"+
			"说明临界区外的重复自增）", finalSeq, maxSeq)
	}
	for i := 1; i < len(ringCopy); i++ {
		if ringCopy[i].Seq <= ringCopy[i-1].Seq {
			t.Fatalf("不变量2 破：ring 第 %d 项 Seq=%d 未严格递增（前一项 %d）",
				i, ringCopy[i].Seq, ringCopy[i-1].Seq)
		}
	}
	if ringLen > ringCap {
		t.Fatalf("不变量3 破：ring=%d > cap=%d", ringLen, ringCap)
	}
	if int64(ringDropped) != finalSeq-int64(ringLen) {
		t.Fatalf("不变量4 破：ringDropped=%d 但 seq-len(ring)=%d（计数不精确，权威数字不可信）",
			ringDropped, finalSeq-int64(ringLen))
	}
	notices := 0
	for _, l := range ringCopy {
		if l.Tag == dropNoticeTag {
			notices++
		}
	}
	if notices > 1 {
		t.Fatalf("不变量5 破：环内出现 %d 条丢弃提示（应至多 1 条）", notices)
	}

	unsub()
	consWG.Wait()
	t.Logf("logsink 并发压测：%d 写者 × %d = %d 行；seq=%d ring=%d dropped=%d notices=%d 消费=%d 帧",
		writers, perWriter, total, finalSeq, ringLen, ringDropped, notices, consumed.Load())
}

// TestR67LogSinkSubDropCountExact 钉住「慢订阅者丢帧」计数的精确性。
// 用一个无缓冲、无人消费的 channel 制造必然丢弃，断言 subDropped == 投递次数。
func TestR67LogSinkSubDropCountExact(t *testing.T) {
	s := &logSinkT{cap: 4096, subs: map[chan LogLine]struct{}{}}
	dead := make(chan LogLine) // 无缓冲且无人收 → select 必走 default
	s.mu.Lock()
	s.subs[dead] = struct{}{}
	s.mu.Unlock()

	const n = 250
	for i := 0; i < n; i++ {
		s.add(LogLine{Text: "slow"})
	}
	if _, subDropped, _ := s.Dropped(); subDropped != n {
		t.Fatalf("subDropped=%d 期望 %d（慢订阅者丢帧未精确计数）", subDropped, n)
	}

	// 清理路径也顺带验证「delete+close 与 add 的发送在同一把锁下」：
	// 边退订边并发 add 不得 panic（send on closed channel）。
	s.mu.Lock()
	delete(s.subs, dead)
	close(dead)
	s.mu.Unlock()

	var wg sync.WaitGroup
	for w := 0; w < 4; w++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for i := 0; i < 200; i++ {
				s.add(LogLine{Text: "after"})
			}
		}()
	}
	wg.Wait()
	t.Logf("慢订阅者 %d 次投递全部计数：subDropped=%d；退订后并发 add 未 panic", n, n)
}

// TestR67InterceptCacheConcurrentMatchAndInvalidate 压测 intercept 双检缓存。
//
// 不变量：Invalidate() 与并发 Match/IsToolEnabled 交错时，任何一次成功返回都不能
// 来自「半个已加载状态」。Bash 属于 defaultEnabledTools，所以 IsToolEnabled("Bash")
// 必须恒为 true 且不报错；报错/false 即说明缓存在并发下退回了 nil（那会让调用方
// fail-closed 或 fail-open，两者都是缺陷）。
func TestR67InterceptCacheConcurrentMatchAndInvalidate(t *testing.T) {
	m, err := NewManager(t.TempDir(), "")
	if err != nil {
		f169DBUnavailable(t, err)
	}
	defer m.Close()
	if m.interceptor == nil {
		t.Skip("manager 没有 interceptor")
	}
	ic := m.interceptor

	const goroutines = 8
	const loops = 60
	var errs, notEnabled, invalidations atomic.Int64
	var wg sync.WaitGroup
	start := make(chan struct{})
	for g := 0; g < goroutines; g++ {
		wg.Add(1)
		go func(g int) {
			defer wg.Done()
			<-start
			for i := 0; i < loops; i++ {
				ok, err := ic.IsToolEnabled("Bash")
				if err != nil {
					errs.Add(1)
				} else if !ok {
					notEnabled.Add(1)
				}
				if _, _, err := ic.Match("Bash", []byte("echo hi")); err != nil {
					errs.Add(1)
				}
				if g == 0 { // 单写者失效，制造读写交错
					ic.Invalidate()
					invalidations.Add(1)
				}
			}
		}(g)
	}
	close(start)
	wg.Wait()

	if errs.Load() != 0 {
		t.Fatalf("并发 Match/IsToolEnabled 报错 %d 次（缓存退回未加载态 → 调用方 fail-closed 拒绝全部工具）", errs.Load())
	}
	if notEnabled.Load() != 0 {
		t.Fatalf("并发下 %d 次把 Bash 判为「拦截未启用」（默认启用集丢失 → fail-open）", notEnabled.Load())
	}
	t.Logf("intercept 缓存：%d goroutine × %d 轮 + %d 次 Invalidate：0 错误 0 误判",
		goroutines, loops, invalidations.Load())
}

// TestR67AgentsForTaskPublishesOneInstance 压测 R24 的 agentsForTask 双检锁。
//
// 无 -race 时最有力的判据：并发首次调用者必须拿到**同一实例**，缓存里恰好 1 条，
// 且二次调用命中缓存。两个不同实例同时对外可见就意味着各自的 transcript/evidence
// store 互相看不见（真缺陷）。
func TestR67AgentsForTaskPublishesOneInstance(t *testing.T) {
	m, err := NewManager(t.TempDir(), "")
	if err != nil {
		f169DBUnavailable(t, err)
	}
	defer m.Close()

	task, err := m.CreateTask("r67 agents", "r67 double-checked lock", nil, 0, 0)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _, _ = m.DeleteTask(task.ID, DeleteTaskOptions{}) })

	s := &Server{m: m, taskAgents: map[string]*taskAgentBundle{}}

	const goroutines = 16
	got := make([]*taskAgentBundle, goroutines)
	var wg sync.WaitGroup
	start := make(chan struct{})
	for g := 0; g < goroutines; g++ {
		wg.Add(1)
		go func(g int) { defer wg.Done(); <-start; got[g] = s.agentsForTask(task) }(g)
	}
	close(start)
	wg.Wait()

	first := got[0]
	if first == nil {
		t.Fatal("agentsForTask 返回 nil")
	}
	for i, b := range got {
		if b == nil {
			t.Fatalf("第 %d 个调用者拿到 nil", i)
		}
		if b != first {
			t.Fatalf("第 %d 个调用者拿到不同实例（双检锁发布失败：两个 bundle 并存）", i)
		}
	}
	s.taskAgentMu.Lock()
	n, cached, gen := len(s.taskAgents), s.taskAgents[task.ID], s.taskAgentGen
	s.taskAgentMu.Unlock()
	if n != 1 {
		t.Fatalf("缓存里有 %d 个条目（期望 1）", n)
	}
	if cached != first {
		t.Fatal("缓存内实例 != 调用者拿到的实例（发布与读取不一致）")
	}
	if again := s.agentsForTask(task); again != first {
		t.Fatal("二次调用未命中缓存（返回了新实例）")
	}
	t.Logf("agentsForTask：%d 并发首次调用 → 同一实例；缓存 1 条；gen=%d；二次调用命中缓存", goroutines, gen)
}

// TestR67AgentsForTaskGenerationGuardNoStalePublish 钉住 generation guard：
// 构建期间发生的 Invalidate 必须让这次构建被丢弃。
//
// 不变量：任何时刻「缓存里的 bundle」要么为空（刚被清空），要么就是调用者拿到的
// 那一个 —— 不允许两个不同 bundle 同时对外可见（陈旧 bundle 被发布到刚清空的
// 缓存里，会让刚改的设置全部不生效）。
func TestR67AgentsForTaskGenerationGuardNoStalePublish(t *testing.T) {
	m, err := NewManager(t.TempDir(), "")
	if err != nil {
		f169DBUnavailable(t, err)
	}
	defer m.Close()

	task, err := m.CreateTask("r67 gen", "r67 generation guard", nil, 0, 0)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _, _ = m.DeleteTask(task.ID, DeleteTaskOptions{}) })

	s := &Server{m: m, taskAgents: map[string]*taskAgentBundle{}}

	const loops = 40
	var wg sync.WaitGroup
	var nilBundles, mismatched atomic.Int64
	start := make(chan struct{})

	wg.Add(1)
	go func() { // 写者：不断失效
		defer wg.Done()
		<-start
		for i := 0; i < loops; i++ {
			s.invalidateTaskAgents()
		}
	}()
	for g := 0; g < 6; g++ {
		wg.Add(1)
		go func() { // 读者：反复取，交叉核对缓存
			defer wg.Done()
			<-start
			for i := 0; i < loops; i++ {
				b := s.agentsForTask(task)
				if b == nil {
					nilBundles.Add(1)
					continue
				}
				s.taskAgentMu.Lock()
				cur := s.taskAgents[task.ID]
				s.taskAgentMu.Unlock()
				if cur != nil && cur != b {
					mismatched.Add(1)
				}
			}
		}()
	}
	close(start)
	wg.Wait()

	if nilBundles.Load() != 0 {
		t.Fatalf("agentsForTask 返回 nil %d 次", nilBundles.Load())
	}
	if mismatched.Load() != 0 {
		t.Fatalf("generation guard 失效：%d 次观察到缓存实例 != 返回实例（陈旧 bundle 被发布）", mismatched.Load())
	}
	t.Logf("agentsForTask × Invalidate 交错 %d 轮：0 次陈旧发布、0 次 nil", loops)
}

// TestR67GoalWatermarkWriteIsAtomic 回归 F46：setGoalWatermark 的**写入**必须原子
// —— 两半（met 时间 + node id）必须落在同一语句里。
//
// 判据设计有两个坑，都踩过了，这里都规避：
//
//  1. 读侧必须是**单条 SQL 的单一快照**。用 goalWatermark()（两次独立
//     GetSchedState = 两个隐式事务）当读侧，即使写入完全原子，两次读之间夹进一次
//     写入也会看到跨元组半状态 —— 那会把测试变成「永远失败」。
//  2. 读到的值可能是**别的写者**留下的。测试库 artex_work_test 被多个并发 agent
//     共用，本测试跑起来时实测有 683/42676 次读到的是一对完全陌生的水位
//     （2036-11-13T01:02:35.9Z | 2042）。把「陌生值」当撕裂同样会假失败。
//
// 所以判据只认一种证据：**两半都取值于我自己写过的集合，但组合不是任何一个我
// 原子写过的元组** —— 即跨元组拼接。这是真正的撕裂，无法由别的写者造成。
// 另外保留了「单语句读」这一前提：并发写者各自原子生效时，读者只能看到其中
// 某一对，绝不可能是拼接对。
func TestR67GoalWatermarkWriteIsAtomic(t *testing.T) {
	m, err := NewManager(t.TempDir(), "")
	if err != nil {
		f169DBUnavailable(t, err)
	}
	defer m.Close()
	sc := &Scheduler{s: &Server{m: m}, pg: m.pg, tick: time.Second}

	readPair := func() (string, string, error) {
		var met, id string
		err := m.pg.QueryRow(
			`SELECT COALESCE((SELECT value FROM scheduler_state WHERE key=$1),''),
			        COALESCE((SELECT value FROM scheduler_state WHERE key=$2),'')`,
			schedKeyLastGoalMet, schedKeyLastGoalID).Scan(&met, &id)
		return met, id, err
	}
	tuple := func(ts time.Time, id int64) (string, string) {
		return ts.UTC().Format(time.RFC3339Nano), strconv.FormatInt(id, 10)
	}
	// ⚠️ 测试库（artex_fork_test）被多个 agent 的测试共用。本用例会把目标水位写成
	// 2031/2032 年 —— 若不还原，别的测试或同库的实例读到的就是「永远没有新目标达成」
	// 的水位，会静默吞掉它们的触发用例。所以先快照、结束必还原。
	savedMet, savedID, err := readPair()
	if err != nil {
		t.Fatalf("快照水位失败: %v", err)
	}
	t.Cleanup(func() {
		_, _ = m.pg.Exec(`INSERT INTO scheduler_state(key,value) VALUES ($1,$2),($3,$4)
ON CONFLICT (key) DO UPDATE SET value=EXCLUDED.value`,
			schedKeyLastGoalMet, savedMet, schedKeyLastGoalID, savedID)
	})
	// 用远期时间 + 大 id：几乎不可能与别的写者撞值，但撞了也无妨（见下）。
	t1 := time.Date(2031, 5, 1, 10, 0, 0, 0, time.UTC)
	t2 := time.Date(2032, 5, 2, 10, 0, 0, 0, time.UTC)
	const id1, id2 = int64(900011), int64(900022)
	met1, idStr1 := tuple(t1, id1)
	met2, idStr2 := tuple(t2, id2)

	// 我写过的两半集合，以及我原子写过的两个合法元组。
	knownMet := map[string]bool{"": true, met1: true, met2: true}
	knownID := map[string]bool{"0": true, idStr1: true, idStr2: true}
	validPair := func(met, id string) bool {
		return (met == "" && id == "0") || (met == met1 && id == idStr1) || (met == met2 && id == idStr2)
	}
	// 真撕裂：两半都来自我写过的值，但组合不是任何一个合法元组。
	isTorn := func(met, id string) bool {
		return knownMet[met] && knownID[id] && !validPair(met, id)
	}

	// 自检 1：判据对「两半都是我写过的值、但拼错」必须敏感。
	if !isTorn(met1, idStr2) || !isTorn(met2, idStr1) {
		t.Fatal("判据不敏感：跨元组拼接没有被识别为撕裂")
	}
	// 自检 2：别的写者的陌生值不得被误判为撕裂（否则测试库共用会假失败）。
	if isTorn("2026-11-13T01:02:35.900069Z", "2042") {
		t.Fatal("判据过敏感：别的写者的陌生水位被误判为撕裂")
	}
	t.Logf("判据自检 ✓ 敏感（跨元组被识别）且不误报（陌生写者被忽略）")

	// 端到端自检：手工制造一次真实撕裂（只写 met，id 留在原地），
	// 单语句读必须能认出来。
	if _, err := m.pg.Exec(`INSERT INTO scheduler_state(key,value) VALUES ($1,$2)
ON CONFLICT (key) DO UPDATE SET value=EXCLUDED.value`, schedKeyLastGoalID, idStr2); err != nil {
		t.Fatal(err)
	}
	if _, err := m.pg.Exec(`INSERT INTO scheduler_state(key,value) VALUES ($1,$2)
ON CONFLICT (key) DO UPDATE SET value=EXCLUDED.value`, schedKeyLastGoalMet, met1); err != nil {
		t.Fatal(err)
	}
	if met, id, err := readPair(); err != nil || !isTorn(met, id) {
		t.Fatalf("手工制造的撕裂 (%q,%q) 没被单语句读识别出来（err=%v）", met, id, err)
	}
	t.Logf("端到端灵敏度自检：手工撕裂 (met1,id2) 被识别 ✓")

	// ⚠️ 必须把自检留下的撕裂态**恢复**成一个合法元组。否则下面的并发阶段从第一
	// 次读开始就会一直读到这条我自己种下的撕裂（曾实测 240/240 全中，纯属自伤）。
	sc.setGoalWatermark(t1, id1)
	if met, id, err := readPair(); err != nil || !validPair(met, id) {
		t.Fatalf("自检后未能恢复到合法元组 (%q,%q) err=%v —— 并发阶段的前提被破坏", met, id, err)
	}
	t.Logf("自检后已恢复到合法元组 ✓")

	const writers = 4
	const readers = 4
	const loops = 60
	var torn, foreign, invalid, wrote atomic.Int64
	var wg sync.WaitGroup
	start := make(chan struct{})

	for w := 0; w < writers; w++ {
		wg.Add(1)
		go func(w int) {
			defer wg.Done()
			<-start
			for i := 0; i < loops; i++ {
				if w%2 == 0 {
					sc.setGoalWatermark(t1, id1)
				} else {
					sc.setGoalWatermark(t2, id2)
				}
				wrote.Add(1)
			}
		}(w)
	}
	for r := 0; r < readers; r++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			<-start
			for i := 0; i < loops; i++ {
				met, id, err := readPair()
				if err != nil {
					invalid.Add(1)
					continue
				}
				switch {
				case isTorn(met, id):
					torn.Add(1)
				case !validPair(met, id):
					foreign.Add(1) // 别的写者留下的值：忽略，不算证据
				}
			}
		}()
	}
	close(start)
	wg.Wait()

	if n := invalid.Load(); n != 0 {
		t.Fatalf("单语句读取失败 %d 次", n)
	}
	if n := torn.Load(); n != 0 {
		t.Fatalf("观察到 %d 次真撕裂（两半都取值于本测试写过的集合，但组合不是任何原子写过的元组）"+
			"→ setGoalWatermark 的写入不原子；fireGoals 的 MetGoalsSince 会据此误判（重复触发或静默跳过）", n)
	}
	t.Logf("F46 写入原子性：%d 写者 × %d 轮（%d 次写入）+ %d 读者 × %d 轮，单快照读 → 0 次真撕裂"+
		"（另有 %d 次读到别的写者的陌生水位，已按设计忽略）",
		writers, loops, wrote.Load(), readers, loops, foreign.Load())
}

// TestR67GoalWatermarkTwoCallReaderTears 记录 goalWatermark() 的**读侧**行为。
//
// goalWatermark() 用两次独立的 GetSchedState（两个隐式事务）读两行，因此两次读
// 之间夹进一次写入就会看到跨元组的半状态。这里只**记录**不判死：它描述的是
// 读侧快照语义，不是 setGoalWatermark（F46）的缺陷；是否构成线上问题取决于
// 「同一个 Scheduler 实例是否会被并发调用」，而生产里 Run → step → fireGoals
// 全在同一个 ticker goroutine 上（scheduler.go:59）。
func TestR67GoalWatermarkTwoCallReaderTears(t *testing.T) {
	m, err := NewManager(t.TempDir(), "")
	if err != nil {
		f169DBUnavailable(t, err)
	}
	defer m.Close()
	sc := &Scheduler{s: &Server{m: m}, pg: m.pg, tick: time.Second}

	t1 := time.Date(2026, 4, 1, 10, 0, 0, 0, time.UTC)
	t2 := time.Date(2026, 4, 2, 10, 0, 0, 0, time.UTC)
	const id1, id2 = int64(101), int64(202)

	// 同 TestR67GoalWatermarkWriteIsAtomic：共用测试库，快照 + 还原水位。
	var savedMet, savedID string
	if err := m.pg.QueryRow(
		`SELECT COALESCE((SELECT value FROM scheduler_state WHERE key=$1),''),
		        COALESCE((SELECT value FROM scheduler_state WHERE key=$2),'')`,
		schedKeyLastGoalMet, schedKeyLastGoalID).Scan(&savedMet, &savedID); err != nil {
		t.Fatalf("快照水位失败: %v", err)
	}
	t.Cleanup(func() {
		_, _ = m.pg.Exec(`INSERT INTO scheduler_state(key,value) VALUES ($1,$2),($3,$4)
ON CONFLICT (key) DO UPDATE SET value=EXCLUDED.value`,
			schedKeyLastGoalMet, savedMet, schedKeyLastGoalID, savedID)
	})

	var torn, reads atomic.Int64
	stop := make(chan struct{})
	var wg sync.WaitGroup
	wg.Add(1)
	go func() { // 独立写者：模拟「另一个执行体也写同一对键」
		defer wg.Done()
		for i := 0; ; i++ {
			select {
			case <-stop:
				return
			default:
			}
			if i%2 == 0 {
				sc.setGoalWatermark(t1, id1)
			} else {
				sc.setGoalWatermark(t2, id2)
			}
		}
	}()

	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		met, id := sc.goalWatermark()
		reads.Add(1)
		okPair := (met.IsZero() && id == 0) ||
			(met.Equal(t1) && id == id1) || (met.Equal(t2) && id == id2)
		if !okPair {
			torn.Add(1)
		}
	}
	close(stop)
	wg.Wait()
	t.Logf("F46 读侧（两次 GetSchedState）探针：%d 次读、%d 次跨元组半状态（%.2f%%）"+
		"—— 仅当存在并发写者时出现；生产 Run 是单 goroutine，故非线上缺陷",
		reads.Load(), torn.Load(), 100*float64(torn.Load())/float64(max64(reads.Load(), 1)))
}

func max64(a, b int64) int64 {
	if a > b {
		return a
	}
	return b
}

var _ = intercept.New // 保持 intercept 依赖（与生产构造同源），避免未使用导入
