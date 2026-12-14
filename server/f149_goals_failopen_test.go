package server

import (
	"bytes"
	"context"
	"log"
	"os"
	"strings"
	"sync"
	"testing"

	pgdb "github.com/Autumn-27/artex/db"
)

// syncBuffer 是并发安全的日志缓冲（log 可能被其它 goroutine 写）。
type syncBuffer struct {
	mu sync.Mutex
	b  bytes.Buffer
}

func (s *syncBuffer) Write(p []byte) (int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.b.Write(p)
}

func (s *syncBuffer) String() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.b.String()
}

// =====================================================================
// F149 · 缺陷 1：server/goals.go 兜底写入的 fail-open
//
// F148 报的越界项（原话）：「OriginFactID()/AddNode/Link 的 error 被 `_` 丢弃：
// 兜底写入失败时 specs 仍被填充并返回，UI 会显示一个并未落库的目标（真·fail-open
// 变体）」。
//
// 这里的断言范围刻意分成两层，并说明为什么：
//
//  1. **createGoals 的返回值**是缺陷的现场：`specs` 非空 ⇒ 上层（唯一的消费者
//     startTaskEngine）会为它发一条「目标已建立」活动。所以「写入失败时不得返回
//     spec」就是被钉住的契约本身。
//  2. 不直接断言 SSE/「目标已建立」那条活动：那条活动要先落库（emitActivity →
//     t.Store.AppendActivity）成功、再由 bc.Publish 扇出，而本用例让写入失败的
//     手段是**外键**（见下），它会让同一次探索的活动写入也一起失败（emitActivity
//     在 appendActivity 报错时直接 return，不 publish）。也就是说：在 FK 夹具下
//     「UI 看到假目标」这条路被 appendActivity 顺带挡住了，用 SSE 断言会得到假绿。
//     缺陷的**真实**触发场景是【目标写入这条路径失败、活动写入随后成功】——两者
//     都写同一个库，能造成这种不对称的正是「短暂故障」：AddNode 单次尝试、无重试，
//     而 appendActivity 失败后会重试 3 次（server/engine.go appendActivity），
//     一次连接抖动/锁超时落在前者、被后者重试兜住，就得到「库里没有目标、活动里
//     有一条目标」的结果。这种时序无法在单测里确定性复现，所以用例收敛到契约层，
//     并在报告里如实标注证据强度。
//
// 让写入失败的手段：把 store 指向一个**不存在的 exploration id**。AddNode 的
// INSERT 撞 exploration_nodes.exploration_id 的外键（23503）而失败；同一分支里
// OriginFactID 查不到 origin 只返回 (0, nil)（不是错误），所以走的正是
// 「origin=0 + AddNode 报错」这条路径。这也保证它【不是】被上面 decErr 早退覆盖。
// =====================================================================

// f149Probe 造一个足以驱动 createGoals 的最小 Server + 一个真实存在的 exploration。
// PG 不可用时整组跳过（NewManager 会报连接错误）。
func f149Probe(t *testing.T) (*Server, *pgdb.DB, int64) {
	t.Helper()
	m, err := NewManager(t.TempDir(), "")
	if err != nil {
		f169DBUnavailable(t, err)
	}
	t.Cleanup(func() { m.Close() })
	d := m.pg
	expID, err := d.CreateExploration("f149 fail-open", "兜底写入失败不得宣称目标")
	if err != nil {
		t.Skipf("CreateExploration 失败（%v），跳过", err)
	}
	s := &Server{m: m, engine: NewEngine(m), taskAgents: map[string]*taskAgentBundle{}}
	return s, d, expID
}

// f149Task 造一个 Task：ID "0" 让 taskLLMRuntime 走 parseTaskID 失败分支（不查库、
// 不碰 LLM），于是 DecomposeGoals 必然无产出、落到「原始目标兜底」这条唯一分支。
func f149Task(store *pgdb.ExplorationStore, expID int64, goal string) *Task {
	tk := &Task{ID: "0", ExpID: expID, Goal: goal, notify: make(chan struct{}, 1)}
	tk.Store = store
	return tk
}

// TestF149FixtureProvesWriteFailure 先证明夹具真的让目标写入失败。
// 没有这一步，下面两条用例都可能因为「其实写成功了」而失去意义。
func TestF149FixtureProvesWriteFailure(t *testing.T) {
	_, d, _ := f149Probe(t)
	const missingExp = int64(1) << 62 // 不存在的探索 id
	store := d.Exploration(missingExp)
	_, err := store.AddNode(pgdb.KindGoal, map[string]any{"text": "probe"}, 0, "open", "system", nil)
	if err == nil {
		t.Fatalf("夹具无效：对不存在的 exploration(%d) 写入 goal 竟然成功", missingExp)
	}
	t.Logf("夹具确认：AddNode 对不存在的探索失败 = %v", err)
}

// TestF149FallbackWriteFailureReturnsNoSpec 是本缺陷的主用例（RED/GREEN）。
//
// RED（修复前）：createGoals 返回 1 条 spec，而该探索下 goal 节点数 = 0
//
//	→ 上层会把这条 spec 变成「目标已建立」活动。
//
// GREEN（修复后）：返回 0 条，且 goal 节点数仍为 0 —— 两者一致，不再宣称不存在的目标。
func TestF149FallbackWriteFailureReturnsNoSpec(t *testing.T) {
	s, d, _ := f149Probe(t)
	const missingExp = int64(1) << 62
	store := d.Exploration(missingExp)
	const goal = "兜底写入失败不得宣称目标"

	specs := s.createGoals(context.Background(), f149Task(store, missingExp, goal), nil)

	// 独立确认这次写入确实失败了（否则断言就成了「因为别的原因没返回」）。
	if _, lerr := store.ListByKind(pgdb.KindGoal, 10); lerr != nil && !strings.Contains(lerr.Error(), "does not exist") {
		t.Logf("提示：回读 goal 报错（FK 场景下属预期）: %v", lerr)
	}

	t.Logf("createGoals 返回 %d 条 spec（%+v）；goal 写入经夹具确认为失败", len(specs), specs)
	if len(specs) != 0 {
		t.Fatalf("FAIL-OPEN：目标写入失败，createGoals 却返回了 %d 条 spec（%+v）——"+
			"startTaskEngine 会把它们变成「目标已建立」活动，向 UI 宣称一个并未落库的目标",
			len(specs), specs)
	}
}

// TestF149FallbackWriteSuccessStillReturnsSpec 是配对用例，防「修过头」：
// 写入成功的兜底路径必须照旧返回 1 条 spec 并建立 spawns 边。若这条挂了，说明修复
// 把「LLM 无产出 → 原始目标作为单目标」这个合法兜底一起关掉了，那会让任务连一个
// 目标都没有，比原缺陷更糟。
func TestF149FallbackWriteSuccessStillReturnsSpec(t *testing.T) {
	s, d, expID := f149Probe(t)
	store := d.Exploration(expID)
	// 造 origin fact，让 Link 那条边被真实执行（而不是被 origin<=0 跳过）。
	if _, err := store.AddNode(pgdb.KindFact, map[string]any{"text": "root"}, 0, "origin", "system", nil); err != nil {
		t.Fatalf("seed origin fact: %v", err)
	}
	const goal = "兜底写入成功仍要照旧返回"

	specs := s.createGoals(context.Background(), f149Task(store, expID, goal), nil)
	if len(specs) != 1 || specs[0].Text != goal {
		t.Fatalf("写入成功的兜底路径必须返回恰好 1 条 spec(%q)，得到 %d 条: %+v", goal, len(specs), specs)
	}
	nodes, err := store.ListByKind(pgdb.KindGoal, 10)
	if err != nil {
		t.Fatalf("回读 goal 失败: %v", err)
	}
	if len(nodes) != 1 {
		t.Fatalf("期望库里恰好 1 个 goal 节点，得到 %d", len(nodes))
	}
	origin, err := store.OriginFactID()
	if err != nil || origin <= 0 {
		t.Fatalf("origin fact 读取异常: id=%d err=%v", origin, err)
	}
	edges, err := store.Edges(100)
	if err != nil {
		t.Fatalf("Edges 失败: %v", err)
	}
	linked := false
	for _, e := range edges {
		if e.From == origin && e.Rel == pgdb.RelSpawns && e.To == nodes[0].ID {
			linked = true
		}
	}
	if !linked {
		t.Fatalf("spawns 边未建立：origin=%d goal=%d edges=%+v", origin, nodes[0].ID, edges)
	}
	t.Logf("GREEN：写入成功时 spec=1、goal 节点=1、spawns 边已建立")
}

// TestF149NonNumericTaskIDIsReported 覆盖「顺带」那个低危项：
// server/goals.go 的 `taskID, _ := strconv.ParseInt(t.ID, 10, 64)`。
//
// 危害评估（决定改法）：taskID 只用于两处 —— ① add_task_scope 工具的启用条件
// （as != nil && taskID > 0）；② set_goals 的来源标记。它**不**参与活动落库
// （db.ExplorationStore.AppendActivity 的 INSERT 只有 exploration_id，没有 task_id），
// 也不参与目标节点写入。所以非数字 ID 的后果只是"少一个拆解工具"，不是静默写坏数据。
// 因此**不做 fail-closed**：这里没有正确的 id 可以替换，为拆解中途 abort 会让任务彻底
// 没有目标（比少一个工具糟得多）—— 正是 agent/goals.go:181 明确警告过的方向。
// 但"静默变成 0"不可查，故补一条日志。生产上 Task.ID 恒为 strconv.FormatInt(pt.ID,10)
// （server/manager.go:833），所以这条只会在测试/未来的非数字 ID 形态下出现。
//
// RED：修复前无任何输出。GREEN：出现这条日志。
func TestF149NonNumericTaskIDIsReported(t *testing.T) {
	s, d, expID := f149Probe(t)
	store := d.Exploration(expID)
	const goal = "非数字任务 id 必须可查"

	var buf syncBuffer
	log.SetOutput(&buf)
	t.Cleanup(func() { log.SetOutput(os.Stderr) })

	tk := &Task{ID: "task-not-a-number", ExpID: expID, Goal: goal, notify: make(chan struct{}, 1)}
	tk.Store = store

	specs := s.createGoals(context.Background(), tk, nil)

	// 控制流不变：兜底写入照旧成功、照旧返回 spec（不因 id 非数字而丢目标）。
	if len(specs) != 1 {
		t.Fatalf("非数字任务 id 不应影响兜底写入，期望 1 条 spec，得到 %d 条", len(specs))
	}
	out := buf.String()
	t.Logf("日志输出: %s", strings.TrimSpace(out))
	if !strings.Contains(out, "任务 id 不是十进制数字") {
		t.Fatalf("GREEN FAIL：非数字任务 id 没有被记下来（修复前是彻底静默）\n日志: %s", out)
	}
	if !strings.Contains(out, "add_task_scope") {
		t.Fatalf("日志应说明后果是缺 add_task_scope 工具\n日志: %s", out)
	}
	t.Logf("GREEN：非数字任务 id 已可查（且控制流未变、目标照旧写入）")
}
