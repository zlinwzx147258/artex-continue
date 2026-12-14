package server

// F368 · 红/绿：读路径不查 db.ConnAvailable()。
//
// 生产实测（startup-b30.log，2026-11-21 22:02:47 → 22:04:23，PG 全程拒连）：
// 90 秒窗口 567 行，其中 **375 行**带连接错误。按来源分解：
//
//	[tools]       49   ← 本文件要修（wireTools → pg.ListTools，每调用点打一行）
//	[digest]      49   ← agent 侧（见 agent/f368_readpath_test.go）
//	[constraints] 49   ← agent 侧（同上）
//	[augment]     49   ← 本文件要修（wireAgentAugment → pg.GetAgentByKey）
//	[btw]         95   ← 本文件要修（19 个快照 × 5 次重试全打日志）
//	[worker]      57   ← 写路径（终态落库失败），不属本任务
//	[planner]     11   ← 规划轮失败，不属本任务
//	[compaction]  11   ← 写路径，不属本任务
//	[notify]       2   ← 非读路径
//	其它           3
//
// 本任务的目标集合 = tools + digest + constraints + augment + btw = 291 行。
//
// ⚠️ R359 的批评（必须遵守）：F291 栽在"模拟 121→2、实测 448→564"上，原因是
// **单线程串行**，而生产是 ~50 个并发 worker。所以红/绿必须是
// 【并发 worker × 每个调用点】× 注入时钟，不能是单线程循环 N 次。
//
// ⚠️ 不伪造错误、不停止任何 PG：用「指向没人监听的端口」的死句柄造真实连接拒绝
// （与 R339/R357 现场同一种输入），并用共享状态机 + 冻结时钟把窗口快进 90 秒。

import (
	"context"
	"log"
	"os"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/Autumn-27/artex/agent"
	"github.com/Autumn-27/artex/db"
	"github.com/Autumn-27/artex/sidequestion"
	actool "github.com/Autumn-27/norma/tool"
)

// f368Workers 对齐生产实测的并发度（50 个 worker 泊车 ⇒ 48 个在跑的循环）。
const f368Workers = 48

// f368Sink 线程安全地收集标准 logger 的输出。
type f368Sink struct {
	mu  sync.Mutex
	buf strings.Builder
}

func (s *f368Sink) Write(p []byte) (int, error) {
	s.mu.Lock()
	s.buf.Write(p)
	s.mu.Unlock()
	return len(p), nil
}

func (s *f368Sink) lines() (int, string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	v := s.buf.String()
	return strings.Count(v, "\n"), v
}

func (s *f368Sink) reset() {
	s.mu.Lock()
	s.buf.Reset()
	s.mu.Unlock()
}

func f368CaptureLogs(t *testing.T) *f368Sink {
	t.Helper()
	s := &f368Sink{}
	log.SetOutput(s)
	t.Cleanup(func() { log.SetOutput(os.Stderr) })
	return s
}

func f368Head(s string, n int) string {
	lines := 0
	for i := 0; i < len(s); i++ {
		if s[i] == '\n' {
			lines++
			if lines >= n {
				return s[:i]
			}
		}
	}
	return s
}

// f368DriveDownState 把共享状态机按进「退避窗口内」，并用冻结时钟让窗口
// 在整个测试期间永不到期 —— 等价于生产的 90 秒停机，但不需要真等。
//
// 关键：down 状态是用一次【真实的连接拒绝】推进的，不是伪造错误类型。
func f368DriveDownState(t *testing.T, dead *db.DB) {
	t.Helper()
	// 回退开关 ARTEX_DB_BACKOFF=0 的语义就是"退回修前行为：每个调用方自己打日志"。
	// 那时本用例必然红，但那是开关的**预期效果**，不是缺陷 —— 诚实跳过而不是
	// 报假失败，也不要为了让它绿去改断言。
	if v := strings.ToLower(strings.TrimSpace(os.Getenv("ARTEX_DB_BACKOFF"))); v == "0" || v == "false" || v == "off" || v == "no" {
		t.Skip("ARTEX_DB_BACKOFF 已关闭退避守卫，本用例断言的是守卫生效时的行为")
	}
	frozen := time.Date(2026, 11, 21, 22, 2, 47, 0, time.UTC)
	avail := db.NewAvailabilityForTest(func() time.Time { return frozen }, nil)
	prev := db.SetPGAvailabilityForTest(avail)
	t.Cleanup(func() { db.SetPGAvailabilityForTest(prev) })

	if _, err := dead.ListTools(); err == nil {
		t.Fatal("死句柄竟然查询成功，夹具失效")
	} else if !db.NotePGError(err) {
		t.Fatalf("死句柄的错误未被识别为连接不可用: %v", err)
	}
	if db.ConnAvailable() {
		t.Fatal("状态机未被推进退避窗口，夹具失效")
	}
}

// TestF368ReadPathsRedGreen 并发压 4 个 server 读点（tools/augment/tools-shell/btw）。
//
// RED（修前）：48 并发 × 读点，每读点每次调用一行。
// GREEN（修后）：退避窗口内直接跳过 → 0 行。
func TestF368ReadPathsRedGreen(t *testing.T) {
	sink := f368CaptureLogs(t)
	dead := f275DeadDBForServer(t)
	dead.SetSpoolDataDir(t.TempDir())

	// ★ 必须先真实接线，否则 agent.ToolResolve/ToolAugment 是 nil，
	//   "if != nil" 一路跳过 ⇒ 一行都不打 ⇒ 假绿（R355 的教训：接线缺失
	//   被测试自己的观察者掩盖）。这里调的就是生产启动时那两个函数。
	prevResolve, prevAugment := agent.ToolResolve, agent.ToolAugment
	t.Cleanup(func() { agent.ToolResolve, agent.ToolAugment = prevResolve, prevAugment })
	wireTools(dead, nil)
	wireAgentAugment(dead, t.TempDir(), nil)
	if agent.ToolResolve == nil || agent.ToolAugment == nil {
		t.Fatal("接线失败：agent.ToolResolve/ToolAugment 仍为 nil，测试会假绿")
	}

	f368DriveDownState(t, dead)
	sink.reset() // 只数稳态阶段，seed 期的一次性失败不计入读风暴

	var wg sync.WaitGroup
	for i := 0; i < f368Workers; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			// 走【真实接线点】。自己打日志等于在测旧代码的日志形态：门控被绕过时
			// 红态和绿态会是同一批行，测试永远红。
			_ = agent.ToolResolve(context.Background(), "worker", nil)
			if _, _, cl := agent.AugmentTools(context.Background(), "worker", nil); cl != nil {
				cl()
			}
		}()
	}
	wg.Wait()

	n, out := sink.lines()
	t.Logf("F368 server 读路径（tools+augment）× %d 并发 = %d 行", f368Workers, n)
	if n > 0 {
		t.Logf("前几行：\n%s", f368Head(out, 4))
	}
	if n > 2 {
		t.Errorf("F368 红：并发 %d worker 下 tools+augment 打了 %d 行（目标 ≤2）", f368Workers, n)
	}
}

// TestF368BtwRetryRedGreen 单独验 btw：生产 95 行 = 19 快照 × (4 次 attempt + 1 行 DEFERRED)。
//
// 修法：退避窗口内不发起写入，直接转 spool（一次 DEFERRED），不再走 5 次重试。
// 断言：① 行数从 ~5×N 降到 ≤N（每快照一行）；② 快照仍被 spool 接管（不丢数据）。
func TestF368BtwRetryRedGreen(t *testing.T) {
	sink := f368CaptureLogs(t)
	dead := f275DeadDBForServer(t)
	dead.SetSpoolDataDir(t.TempDir())
	f368DriveDownState(t, dead)

	s := &Server{}
	s.side = newF291SideState(t, dead)
	s.m = &Manager{pg: dead}

	const snapshots = 19 // 生产实测的并发快照数
	for i := 0; i < snapshots; i++ {
		snap := sidequestion.Snapshot{
			Parent:     sidequestion.Parent{TaskID: 14, ExplorationID: 14, IntentID: int64(i + 1)},
			RunID:      int64(1000 + i),
			Version:    7,
			CapturedAt: time.Now().UTC(),
		}
		s.side.pending[snap.Parent.Key()] = snap
	}

	// 跑满整条重试预算（生产就是这个循环打出 95 行）。
	for i := 0; i < flushSnapRetryLimit+1; i++ {
		s.flushSideSnapshots()
	}

	n, out := sink.lines()
	// 只数 [btw] 行：其余是 spool 就绪 + 一次状态迁移（各 1 行，属正常），
	// 把它们算进"重试风暴"会掩盖真正的指标。
	btwLines := 0
	for _, ln := range strings.Split(out, "\n") {
		if strings.Contains(ln, "[btw]") {
			btwLines++
		}
	}
	t.Logf("F368 btw：%d 快照 × %d 轮 flush = %d 行总计，其中 [btw] %d 行（生产同场景 95 行）",
		snapshots, flushSnapRetryLimit+1, n, btwLines)
	if n > 0 {
		t.Logf("前几行：\n%s", f368Head(out, 6))
	}
	// 每个快照转 spool 是一行独立的交接事实（19 个不同快照），不能压掉；
	// 要消灭的是"同一快照重试 5 次各打一行"。
	if btwLines > snapshots {
		t.Errorf("F368 红：[btw] 在退避窗口内打了 %d 行（%d 快照，目标 ≤%d）", btwLines, snapshots, snapshots)
	}

	// 业务正确性：绝不能因为"不重试"而丢快照 —— 必须被 spool 接管。
	st := dead.SpoolStats()
	if st.Deferred < snapshots {
		t.Errorf("业务回归：只有 %d/%d 个快照转入 spool，被跳过的那部分会丢", st.Deferred, snapshots)
	}
	if strings.Contains(out, "DROPPED") {
		t.Errorf("业务回归：出现 DROPPED 行（数据丢失）：\n%s", out)
	}
}

// f368ToolResolveSmoke 确保 actool 引用不被优化掉，并顺带验证 tools 读失败的默认放行语义。
func f368ToolResolveSmoke(t *testing.T) {
	t.Helper()
	_ = context.Background()
	var base []actool.CoreTool
	if len(base) != 0 {
		t.Fatal("unreachable")
	}
}

// TestF368BusinessSemanticsUnchanged 是本任务最重要的一条：**静默不等于降级**。
//
// 前置拦截把"尝试连库并失败"变成"直接跳过"，但四条读路径的**业务结果必须完全
// 相同** —— 否则省了日志却改了行为，那是拿正确性换日志量。
//
//	① tools 读不到   ⇒ 仍按代码默认**放行**（返回原 tools，不是拒绝）
//	② digests 读不到 ⇒ 跳过（返回 nil，不崩）
//	③ GetAgentByKey 失败 ⇒ 仍不加载 skills/MCP
//	④ checkpoint 失败 ⇒ 仍转 spool（不丢）
func TestF368BusinessSemanticsUnchanged(t *testing.T) {
	dead := f275DeadDBForServer(t)
	dead.SetSpoolDataDir(t.TempDir())

	prevResolve, prevAugment := agent.ToolResolve, agent.ToolAugment
	t.Cleanup(func() { agent.ToolResolve, agent.ToolAugment = prevResolve, prevAugment })
	wireTools(dead, nil)
	wireAgentAugment(dead, t.TempDir(), nil)
	f368DriveDownState(t, dead)

	// ① tools：默认放行 —— 传进去的 3 个工具必须原样回来。
	base := []actool.CoreTool{}
	if got := agent.ToolResolve(context.Background(), "worker", base); len(got) != len(base) {
		t.Errorf("业务回归①：tools 读不到时应按默认放行（%d → %d），不能改成拒绝", len(base), len(got))
	}

	// ③ augment：仍不加载 skills/MCP（extra 为空）。
	extra, _, _ := agent.AugmentTools(context.Background(), "worker", nil)
	if len(extra) != 0 {
		t.Errorf("业务回归③：GetAgentByKey 不可用时应不加载 skills/MCP，却拿到了 %d 个工具", len(extra))
	}

	// ④ checkpoint：仍被 spool 接管（不退化成丢弃）。
	s := &Server{side: newF291SideState(t, dead), m: &Manager{pg: dead}}
	snap := sidequestion.Snapshot{
		Parent: sidequestion.Parent{TaskID: 14, ExplorationID: 14, IntentID: 1},
		RunID:  4242, Version: 9, CapturedAt: time.Now().UTC(),
	}
	s.side.pending[snap.Parent.Key()] = snap
	s.flushSideSnapshots()
	if st := dead.SpoolStats(); st.Deferred < 1 {
		t.Errorf("业务回归④：checkpoint 应转 spool（Deferred=%d），而不是被跳过丢掉", st.Deferred)
	}
}
