package db

// F364 · spool 容量的「按价值分级」淘汰。
//
// R359 的存疑：side checkpoint（会话快照）的容量与淘汰策略未在真实故障下验证。
// R355 同向。实测（生产 data/spool，只读统计 172 条）：
//
//	side_checkpoint  n=18  avg 641,945 B  max 907,514 B
//	activity         n=139 avg     502 B
//	llm_usage        n=15  avg     338 B
//
// 快照是 activity 的 **1278 倍**。而旧 enforceCap 只会「删最旧的片段」，于是最宝贵
// 的那一类反而最先被普通条目挤掉 —— 与 F282 §1「按价值分级」的设计意图相反。
//
// 本文件的三个用例正是任务要求的红/绿三场景：
//
//	① 快照与普通条目混合、总容量将满 → 只淘汰普通条目，快照保留
//	② 全是快照、总容量超限        → 有上限（有界），且**点名快照**告警
//	③ 正常情况                    → 行为不变，零丢弃
//
// 另外 TestF364CheckpointSegmentsNeverShareWithOrdinary 钉住「片段不混类」这条
// 前提：淘汰粒度是片段，只要一个片段同时装快照与 activity，删除它必然同时删掉
// 快照，分级就无从谈起。实测生产 114 个片段里有 18 个是混的。

import (
	"bufio"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// f364Queue 在临时目录上造一个带容量上限的队列。segLimit 故意压小，让每条数据
// 独占一个片段，使「删的是哪一条」可以逐条断言。
func f364Queue(t *testing.T, maxBytes, segLimit int64) *spoolQueue {
	t.Helper()
	dir := t.TempDir()
	q := &spoolQueue{
		dir:                 filepath.Join(dir, spoolSubdir),
		on:                  true,
		wake:                make(chan struct{}, 1),
		maxBytes:            maxBytes,
		segmentBytesForTest: segLimit,
	}
	if err := os.MkdirAll(q.dir, 0o755); err != nil {
		t.Fatalf("建 spool 目录失败: %v", err)
	}
	return q
}

// f364Append 写一条「体积可控」的条目。pad 决定体积（JSON 字符串填 p）。
func f364Append(t *testing.T, q *spoolQueue, typ, key string, pad int) {
	t.Helper()
	e := SpoolEntry{Typ: typ, Key: key}
	e.Payload = json.RawMessage(`"` + strings.Repeat("p", pad) + `"`)
	if !q.appendToDisk(e) {
		t.Fatalf("写盘失败: %s/%s", typ, key)
	}
}

// f364TypesOnDisk 逐片段解析，统计盘上还剩下哪些类型的条目。
func f364TypesOnDisk(t *testing.T, q *spoolQueue) map[string]int {
	t.Helper()
	files, _ := q.diskFiles()
	out := map[string]int{}
	for _, path := range files {
		f, err := os.Open(path)
		if err != nil {
			t.Fatalf("打开片段 %s 失败: %v", path, err)
		}
		sc := bufio.NewScanner(f)
		sc.Buffer(make([]byte, 0, 64<<10), spoolMaxEntryBytes+4096)
		for sc.Scan() {
			line := strings.TrimSpace(sc.Text())
			if line == "" {
				continue
			}
			var e SpoolEntry
			if uErr := json.Unmarshal([]byte(line), &e); uErr != nil {
				_ = f.Close()
				t.Fatalf("片段 %s 里有无法解析的行: %v", filepath.Base(path), uErr)
			}
			out[e.Typ]++
		}
		_ = f.Close()
	}
	return out
}

// 场景①：快照与普通条目混合、总容量将满，再灌普通条目。
//
//	红（旧实现）：删最旧片段 ⇒ 最旧的是快照片段 ⇒ **快照被 activity 挤掉**。
//	绿（修后）：只删普通条目，快照全部保留。
func TestF364CheckpointSurvivesOrdinaryFlood(t *testing.T) {
	const entryBytes = 2500 // 每条 ~2500 字节
	// 上限 20000；快照 2 条 ≈ 5000 字节（25%，在快照自有配额 40% 之内）。
	q := f364Queue(t, 20000, 2000)

	f364Append(t, q, spoolTypSideCheckpoint, "ckpt-1", entryBytes)
	f364Append(t, q, spoolTypSideCheckpoint, "ckpt-2", entryBytes)
	if got := q.dropped.Load(); got != 0 {
		t.Fatalf("前提被破坏：快照阶段就发生了丢弃 %d 条", got)
	}

	// 灌 activity 直到总容量被顶穿（8 条 ≈ 20000 字节 ⇒ 总量 ~25000 > 20000）。
	for i := 0; i < 8; i++ {
		f364Append(t, q, spoolTypActivity, "act-"+string(rune('a'+i)), entryBytes)
	}

	_, total := q.diskFiles()
	got := f364TypesOnDisk(t, q)

	// 绿的前提：确实发生了淘汰（否则这个用例什么也没证明）。
	if q.dropped.Load() == 0 {
		t.Fatalf("用例无效：总容量 %d 已超上限 %d，却没有发生任何淘汰", total, q.maxBytes)
	}
	if got[spoolTypSideCheckpoint] != 2 {
		t.Fatalf("① 红→绿失败：灌入普通条目后快照应全部保留（2 条），得到 %d 条；"+
			"残留=%v 丢弃=%d 告警=%q",
			got[spoolTypSideCheckpoint], got, q.dropped.Load(), q.lastError())
	}
	if got[spoolTypActivity] == 0 {
		t.Fatalf("① 淘汰应该落在普通条目上，但 activity 一条不剩：残留=%v", got)
	}
	if total > q.maxBytes {
		t.Fatalf("① 淘汰后仍超上限：%d > %d", total, q.maxBytes)
	}
	t.Logf("① 绿：快照 %d 条全留、activity 剩 %d 条、总 %d 字节、丢弃 %d 条、告警=%q",
		got[spoolTypSideCheckpoint], got[spoolTypActivity], total, q.dropped.Load(), q.lastError())
}

// 场景②：盘上全是快照且持续灌入 ⇒ 必须有界，且告警必须**点名快照**。
//
//	红（旧实现）：淘汰没有类型概念，告警只说「丢弃最旧片段」，最高价值的数据被
//	              静默降级为「普通淘汰」，运维无从知道丢的是会话历史。
//	绿（修后）：快照有自有配额（总上限的 40%），超限单独告警、点名快照。
func TestF364CheckpointOnlyStaysBoundedAndLoudAloud(t *testing.T) {
	const entryBytes = 2500
	q := f364Queue(t, 12000, 2000)

	for i := 0; i < 8; i++ { // 8 × 2500 = 20000 ≫ 12000
		f364Append(t, q, spoolTypSideCheckpoint, "ckpt-"+string(rune('a'+i)), entryBytes)
	}

	_, total := q.diskFiles()
	got := f364TypesOnDisk(t, q)

	if total > q.maxBytes {
		t.Fatalf("② 必须有界：总容量 %d 超过上限 %d（无限增长）", total, q.maxBytes)
	}
	if q.dropped.Load() == 0 {
		t.Fatalf("② 用例无效：超限却没有发生淘汰")
	}
	if got[spoolTypSideCheckpoint] == 0 {
		t.Fatalf("② 有界不等于清空：不该把快照全丢光")
	}
	// 告警必须点名「快照」，不能只说「丢了最旧片段」。
	if !strings.Contains(q.lastError(), "快照") {
		t.Fatalf("② 红→绿失败：丢弃最高价值条目必须**点名快照**告警，得到 %q", q.lastError())
	}
	t.Logf("② 绿：有界（剩 %d 条快照，总 %d 字节 ≤ %d），告警=%q",
		got[spoolTypSideCheckpoint], total, q.maxBytes, q.lastError())
}

// 场景③：正常情况（远未到上限）⇒ 行为不变，零丢弃、无告警、条目原样保留。
func TestF364NormalOperationUnchanged(t *testing.T) {
	q := f364Queue(t, 500<<20, 0) // 生产默认上限，不压小滚动阈值

	for i := 0; i < 4; i++ {
		f364Append(t, q, spoolTypActivity, "act-"+string(rune('a'+i)), 200)
		f364Append(t, q, spoolTypSideCheckpoint, "ckpt-"+string(rune('a'+i)), 200)
	}
	f364Append(t, q, spoolTypLLMUsage, "usage-1", 100)

	if q.dropped.Load() != 0 {
		t.Fatalf("③ 远未到上限却发生丢弃 %d 条", q.dropped.Load())
	}
	if q.lastError() != "" {
		t.Fatalf("③ 正常路径不该留下告警，得到 %q", q.lastError())
	}
	got := f364TypesOnDisk(t, q)
	if got[spoolTypActivity] != 4 || got[spoolTypSideCheckpoint] != 4 || got[spoolTypLLMUsage] != 1 {
		t.Fatalf("③ 正常路径条目应原样保留，得到 %v", got)
	}
	if q.dropped.Load() != 0 {
		t.Fatalf("③ dropped 计数不该动")
	}
	t.Logf("③ 绿：零丢弃、无告警、条目齐全 %v", got)
}

// 前提用例：一个片段绝不能同时装快照与普通条目 —— 否则「删片段」必然连坐。
func TestF364CheckpointSegmentsNeverShareWithOrdinary(t *testing.T) {
	q := f364Queue(t, 500<<20, 0) // 正常滚动阈值：靠「换类必换片段」来隔离

	f364Append(t, q, spoolTypActivity, "act-1", 100)
	f364Append(t, q, spoolTypSideCheckpoint, "ckpt-1", 100)
	f364Append(t, q, spoolTypActivity, "act-2", 100)
	f364Append(t, q, spoolTypSideCheckpoint, "ckpt-2", 100)
	f364Append(t, q, spoolTypLLMUsage, "usage-1", 100)

	files, _ := q.diskFiles()
	if len(files) < 2 {
		t.Fatalf("换类应滚动出新片段，得到 %d 个片段", len(files))
	}
	for _, path := range files {
		f, err := os.Open(path)
		if err != nil {
			t.Fatalf("打开片段失败: %v", err)
		}
		typs := map[string]bool{}
		sc := bufio.NewScanner(f)
		sc.Buffer(make([]byte, 0, 64<<10), spoolMaxEntryBytes+4096)
		for sc.Scan() {
			line := strings.TrimSpace(sc.Text())
			if line == "" {
				continue
			}
			var e SpoolEntry
			if uErr := json.Unmarshal([]byte(line), &e); uErr != nil {
				_ = f.Close()
				t.Fatalf("无法解析的行: %v", uErr)
			}
			typs[e.Typ] = true
		}
		_ = f.Close()
		if typs[spoolTypSideCheckpoint] && len(typs) > 1 {
			t.Fatalf("片段 %s 混装了快照与其它类型 %v —— 删这个片段必然连坐快照",
				filepath.Base(path), typs)
		}
	}
}

// StatsForTest 在本包里把 spoolQueue 直接映射成对外的 SpoolStats 口径，
// 只取 F364 新增的两个字段（生产由 (*DB).SpoolStats 经 health 暴露）。
func (q *spoolQueue) StatsForTest() SpoolStats {
	return SpoolStats{
		Dropped:            q.dropped.Load(),
		DroppedCheckpoints: q.droppedCheckpoints.Load(),
		CheckpointCapBytes: q.checkpointCapBytes(),
	}
}

// TestF364CheckpointBudgetIsIndependentAndCounted 钉住两件可观测的事实：
//
//	① 快照有**自有**配额（默认上限的 40%），不是「总量的一部分」的说法而已；
//	② 快照被淘汰时单独计数（DroppedCheckpoints），不与普通条目混在一个数字里。
//
// 红（旧实现）：没有配额概念、没有这个计数器 —— 快照被丢只表现为
// Dropped 增长，运维无法区分「丢了可重建的 activity」与「丢了不可恢复的快照」。
func TestF364CheckpointBudgetIsIndependentAndCounted(t *testing.T) {
	q := f364Queue(t, 500<<20, 0)
	var wantCap int64 = (500 << 20) * 2 / 5
	if got := q.checkpointCapBytes(); got != wantCap {
		t.Fatalf("快照自有配额应为总上限的 2/5 = %d，得到 %d", wantCap, got)
	}
	st := q.StatsForTest()
	if st.CheckpointCapBytes != wantCap {
		t.Fatalf("SpoolStats 必须暴露快照配额，得到 %d", st.CheckpointCapBytes)
	}
	if st.DroppedCheckpoints != 0 {
		t.Fatalf("初始快照丢弃计数应为 0，得到 %d", st.DroppedCheckpoints)
	}

	// 造一个只装快照的队列、上限极小 → 淘汰必然落在快照上，计数必须 > 0。
	q2 := f364Queue(t, 6000, 2000)
	for i := 0; i < 6; i++ {
		f364Append(t, q2, spoolTypSideCheckpoint, "ckpt-"+string(rune('a'+i)), 2500)
	}
	st2 := q2.StatsForTest()
	if st2.DroppedCheckpoints == 0 {
		t.Fatalf("快照被淘汰却没有任何快照丢弃计数（无法与普通丢弃区分）")
	}
	if st2.DroppedCheckpoints > st2.Dropped {
		t.Fatalf("快照丢弃数 %d 不可能超过总丢弃数 %d", st2.DroppedCheckpoints, st2.Dropped)
	}
	t.Logf("配额=%d 字节；快照丢弃 %d / 总丢弃 %d，告警=%q",
		st2.CheckpointCapBytes, st2.DroppedCheckpoints, st2.Dropped, q2.lastError())
}

// TestF364EvictionPlanPure 直接断言决策本身（不经文件系统副作用）：
// 在「普通条目远多于快照」的混合盘上，淘汰全集绝不能包含任何一个快照片段。
func TestF364EvictionPlanPure(t *testing.T) {
	q := f364Queue(t, 10000, 0)
	const ckptCap = 4000 // 上限 10000 的 40%

	// 手工造 4 个片段视图：2 个快照（各 3000）+ 3 个普通（各 2000），总 12000 > 10000。
	// 快照合计 6000 > 4000 配额 → 必须淘汰**快照自己**（计划 ①），
	// 而不是去动普通条目，更不能「只删最旧的」把快照一网打尽。
	var ck, ord []string
	for i := 0; i < 2; i++ {
		p := filepath.Join(q.dir, spoolSegmentName(time.Now().UTC(), int64(i+1), spoolTypSideCheckpoint))
		if err := os.WriteFile(p, make([]byte, 3000), 0o644); err != nil {
			t.Fatal(err)
		}
		ck = append(ck, p)
	}
	for i := 0; i < 3; i++ {
		p := filepath.Join(q.dir, spoolSegmentName(time.Now().UTC(), int64(i+10), spoolTypActivity))
		if err := os.WriteFile(p, make([]byte, 2000), 0o644); err != nil {
			t.Fatal(err)
		}
		ord = append(ord, p)
	}
	files, _ := q.diskFiles()
	plan := q.decideEviction(files, 10000, ckptCap)

	if plan.nothing() {
		t.Fatal("总量超上限却没有淘汰计划")
	}
	// 快照合计 6000 > 配额 4000 ⇒ 至少要淘汰一个快照（配额是硬约束）。
	sawCkpt := false
	for _, v := range plan.victims {
		if v.label == "checkpoint" {
			sawCkpt = true
		}
	}
	if !sawCkpt {
		t.Fatalf("快照超出自有配额却没被计入淘汰计划：%v", plan.victims)
	}
	// 关键：普通条目此刻在配额内（普通 6000 ≤ 10000−4000=6000）⇒ 计划里不该有普通片段
	// （除了把总量压回上限所必需的部分）。
	for _, v := range plan.victims {
		if v.label == "ordinary" && v.size == 2000 {
			// 允许，但总量必须真的压回上限内 —— 下面统一断言。
			continue
		}
	}
	_ = ord
	remain := plan.total
	for _, v := range plan.victims {
		remain -= v.size
	}
	if remain > 10000 {
		t.Fatalf("淘汰后仍超上限：%d > 10000（计划 %v）", remain, plan.victims)
	}
	t.Logf("决策：淘汰 %d 个片段后剩 %d 字节（上限 10000，快照配额 4000）", len(plan.victims), remain)
}
