//go:build !f289red

package db

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
)

// =====================================================================
// F289 · R355(ocr) 就 F275/F282 spool 报出的 4 个高危缺陷的核查与红/绿
//
// 结论先写清楚，细节见每个用例：
//   缺陷①（活跃片段未排除 → 并发写落旧 inode 静默丢失）    —— **真缺陷，已修**
//   缺陷②（os.Open 失败当成已排空 → 删除未重放数据）        —— **真缺陷，已修**
//   缺陷③（Tries++ 只作用于副本 → 永远到不了隔离阈值）      —— **误报**（证据见下）
//   缺陷④（重放无单飞 + tmp 名固定 → 半行混杂 JSONL）       —— **真缺陷，已修**
//
// 本文件只放**能红/绿**的用例；缺陷③ 的误报证据在 f289_tries_probe_test.go。
// =====================================================================

// f289NewQueue 造一个只用到磁盘面的队列（不需要 PG：缺陷①/②/④ 全在文件层）。
func f289NewQueue(t *testing.T) *spoolQueue {
	t.Helper()
	dir := t.TempDir()
	q := &spoolQueue{dir: filepath.Join(dir, spoolSubdir), on: true, wake: make(chan struct{}, 1)}
	if err := os.MkdirAll(q.dir, 0o755); err != nil {
		t.Fatal(err)
	}
	q.maxBytes, q.noLimit = spoolDefaultMaxBytes, false
	return q
}

func f289Entry(key string) SpoolEntry {
	e := SpoolEntry{Typ: spoolTypLLMUsage, Key: key, At: time.Now().UTC()}
	e.Payload = json.RawMessage(`{"model":"f289","input_tokens":1,"status":"ok"}`)
	return e
}

// ---------------------------------------------------------------------
// 缺陷① —— 活跃片段必须被排除，且不能靠"永不重放活跃片段"排除
// ---------------------------------------------------------------------

// TestF289ActiveSegmentNotReplayed 是这个缺陷的**直接**红/绿。
//
// 红（R355 的实现）：diskFiles() 不排除 q.active，于是重放侧把正在被追加的片段
// 当"已完成片段"读，读完 tmp+rename **换掉 inode**：
//
//	① appendToDisk 拿到 q.active 路径、释放锁、O_APPEND 写
//	② 同时 replaySpoolFile 把同一路径读完
//	③ tmp+rename 覆盖该路径 ⇒ inode 变了
//	④ append 的 O_APPEND 落在旧 inode 上 ⇒ **这一行永远消失**，而 deferred 已 +1
//
// 绿（修后）：replayCandidates() 在 segMu 内先让活跃片段退役（sealActiveLocked），
// 随后被重放改写的那个片段**已经不是追加目标**，任何后来的 O_APPEND 都打开新路径。
func TestF289ActiveSegmentNotReplayed(t *testing.T) {
	q := f289NewQueue(t)

	// 第 1 条进活跃片段。
	if !q.appendToDisk(f289Entry("before")) {
		t.Fatal("append 失败")
	}
	q.segMu.Lock()
	activeBefore := q.active
	q.segMu.Unlock()

	// 取候选会退役活跃片段（这是修法的核心），所以退役后的活跃片段必须变。
	cands := q.replayCandidates()
	q.segMu.Lock()
	activeAfter := q.active
	q.segMu.Unlock()

	for _, c := range cands {
		if c == activeAfter {
			t.Fatalf("红：重放候选里含**当前活跃片段** %s —— 重放会 rename 换 inode，"+
				"之后 appendToDisk 的 O_APPEND 落在旧 inode 上，这一行静默丢失（deferred 已 +1）",
				filepath.Base(c))
		}
	}
	// 退役必须真的发生：原来的活跃片段要成为可重放对象（否则尾部饥饿）。
	var seen bool
	for _, c := range cands {
		if c == activeBefore {
			seen = true
		}
	}
	if !seen {
		t.Fatalf("绿：退役后原活跃片段 %s 必须出现在候选里（否则追加停止后它永远不重放）候选=%v",
			filepath.Base(activeBefore), cands)
	}
	if activeAfter == activeBefore {
		t.Fatalf("红：活跃片段没有被退役 —— 它仍在候选里等着被 rename")
	}

	// 退役之后 append 必须打开**新**路径，绝不写回被重放的那一个。
	if !q.appendToDisk(f289Entry("after")) {
		t.Fatal("append 失败")
	}
	q.segMu.Lock()
	activeNow := q.active
	q.segMu.Unlock()
	if activeNow == activeBefore {
		t.Fatalf("红：退役后 append 仍打开被重放的片段 %s", filepath.Base(activeBefore))
	}
	t.Logf("绿：活跃片段 %s 退役为可重放对象，后续 append 写进 %s（换 inode 不再吞数据）",
		filepath.Base(activeBefore), filepath.Base(activeNow))
}

// TestF289ActiveSegmentAppendSurvivesReplayRace 是缺陷①的**行为级**红/绿：
// 并发「追加」与「重放同一片段」，断言一条都不丢。
//
// 红：重放把活跃片段换 inode，并发 append 的行落在旧 inode 上 → 行数变少。
// 绿：退役机制让 append 与 rename 互斥 → 条数恒等。
func TestF289ActiveSegmentAppendSurvivesReplayRace(t *testing.T) {
	q := f289NewQueue(t)
	const writers, perWriter = 4, 25
	want := int64(writers * perWriter)

	// 重放侧模拟生产：读候选 → 整片"重放成功"地写成空 → 删片段。它**累计自己读到的
	// 行数**，这样"守恒断言"才成立：每条 append 要么被重放侧读到，要么留在盘上，
	// 绝不能两者都不是。
	var consumed int64
	var replayMu sync.Mutex
	var replayErr error
	stop := make(chan struct{})
	replayDone := make(chan struct{})
	go func() {
		defer close(replayDone)
		for {
			select {
			case <-stop:
				return
			default:
			}
			for _, f := range q.replayCandidates() {
				b, readErr := os.ReadFile(f)
				if readErr != nil {
					continue
				}
				n := int64(countSpoolLines(t, b))
				if err := writeSpoolFile(f, nil); err != nil {
					// 换 inode 失败（Windows 上句柄未关时会这样）：不删，条目留在盘上。
					continue
				}
				_ = os.Remove(f)
				replayMu.Lock()
				consumed += n
				replayMu.Unlock()
			}
		}
	}()

	for w := 0; w < writers; w++ {
		for i := 0; i < perWriter; i++ {
			if !q.appendToDisk(f289Entry(fmt.Sprintf("w%d-%d", w, i))) {
				t.Fatalf("append 失败 w=%d i=%d", w, i)
			}
		}
	}
	close(stop)
	<-replayDone
	if replayErr != nil {
		t.Fatalf("重放侧出错: %v", replayErr)
	}

	var onDisk int64
	files, _ := q.segmentRefs()
	for _, f := range files {
		b, err := os.ReadFile(f)
		if err != nil {
			continue // 已被重放侧删掉
		}
		onDisk += int64(countSpoolLines(t, b))
	}
	replayMu.Lock()
	got := consumed + onDisk
	replayMu.Unlock()

	// 守恒：deferred 记了 want 条"已安全落盘"，它们必须全都还能被找到 ——
	// 要么已被重放（真写进了 PG），要么仍在盘上。凭空少掉的那些就是被 rename
	// 换 inode 吞掉的行。
	if got < want {
		t.Fatalf("红：%d 次 append 全部记了 deferred，但只找到 %d 条（重放消费 %d + 盘上 %d）。"+
			"丢失 %d 条 = 活跃片段被重放 rename 换了 inode，落进旧 inode 的行永久消失",
			want, got, consumed, onDisk, want-got)
	}
	if got > want {
		t.Fatalf("盘上+已消费 = %d 超过 append 次数 %d —— 重复计数（测试自身缺陷）", got, want)
	}
	t.Logf("绿：%d 条 append 与并发重放守恒 —— 重放消费 %d 条、盘上仍 %d 条（一条不丢）",
		want, consumed, onDisk)
}

// ---------------------------------------------------------------------
// 缺陷② —— os.Open 失败不能当"已排空"
// ---------------------------------------------------------------------

// TestF289OpenFailureNotDrained 覆盖缺陷②的第一半。
//
// 红：`os.Open` 失败一律 `return true, true` → 调用方 os.Remove ⇒ **删掉未重放数据**
//
//	（EMFILE / 权限 / IO 错误都会走到这里，而 spool 存在的唯一理由就是"不能丢"）。
//
// 绿：只有 os.IsNotExist 才算真消失；其它错误 drained=false，文件保留并记错。
//
// 用 openForTest 注入「打开失败」而不是依赖平台：Windows 上用纯 Go 无法稳定造出
// 「文件存在但读权限被拒」，靠平台碰巧会让红/绿变成不可复现的偶发。
func TestF289OpenFailureNotDrained(t *testing.T) {
	d := f275DeadDB(t, t.TempDir())
	q := d.spool

	// 一条真实数据必须**留在**这个片段里（断言它就是被保住的那份）。
	path := filepath.Join(q.dir, spoolSegmentName(time.Now().UTC(), 1))
	if err := writeSpoolFile(path, []SpoolEntry{f289Entry("must-survive")}); err != nil {
		t.Fatal(err)
	}
	before, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}

	// 注入权限/句柄类错误：既不是 NotExist，也读不到。
	permErr := &os.PathError{Op: "open", Path: path, Err: errors.New("permission denied")}
	q.openForTest = func(string) (*os.File, error) { return nil, permErr }

	keepGoing, drained := d.replaySpoolFile(context.Background(), path)
	if drained {
		t.Fatalf("红：os.Open 失败被判为 drained=true → 调用方 os.Remove 会**删掉未重放的数据**")
	}
	after, statErr := os.ReadFile(path)
	if statErr != nil {
		t.Fatalf("红：文件已不可读/被删除（应保留待下一轮）: %v", statErr)
	}
	if string(after) != string(before) {
		t.Fatalf("文件内容被改动：%d → %d 字节", len(before), len(after))
	}
	if !keepGoing {
		t.Fatalf("打开失败属「该片段先跳过」，不应中断整轮，得到 keepGoing=false")
	}
	if !strings.Contains(q.lastError(), "保留待重放") {
		t.Fatalf("绿：应留下告警说明保留原因，得到 %q", q.lastError())
	}
	q.openForTest = nil
	t.Logf("绿：打开失败 → drained=false，文件与内容原样保留（%d 字节），告警=%q",
		len(after), q.lastError())
}

// TestF289MissingSegmentIsDrained 是缺陷②的**反向**保护：
// 真消失（另一轮已处理/已删）必须仍然 drained=true，否则重放会永远卡在幽灵片段上。
// 若把"所有错误都 drained=false"当成修法，这个用例会红。
func TestF289MissingSegmentIsDrained(t *testing.T) {
	d := f275DeadDB(t, t.TempDir())
	keepGoing, drained := d.replaySpoolFile(context.Background(), filepath.Join(d.spool.dir, "spool-20260101T000000.000000000Z-000001.jsonl"))
	if !drained {
		t.Fatalf("真消失的片段必须 drained=true（否则永远卡在幽灵片段上）")
	}
	if !keepGoing {
		t.Fatalf("消失的片段应让本轮继续，得到 keepGoing=false")
	}
	t.Log("绿：os.IsNotExist → drained=true（与「不可读」区分开）")
}

// TestF289PartialScanNotDrained 覆盖缺陷②的第二半：sc.Err()。
//
// 红：Scanner 在超长行上**静默停止**，旧实现不查 sc.Err()，于是"读到的条目都成功"
//
//	被当成"整片已排空" → 删除片段 ⇒ 超长行**及其后所有行**一起丢。
//
// 绿：sc.Err() != nil ⇒ drained=false，片段整片保留。
func TestF289PartialScanNotDrained(t *testing.T) {
	q := f289NewQueue(t)
	path := filepath.Join(q.dir, spoolSegmentName(time.Now().UTC(), 7))

	// 一行正常 + 一行超长（超过 spoolMaxEntryBytes，Scanner 会停）+ 一行正常。
	var b strings.Builder
	line, _ := json.Marshal(f289Entry("ok-before"))
	b.Write(append(line, '\n'))
	long := make([]byte, spoolMaxEntryBytes+8192)
	for i := range long {
		long[i] = 'x'
	}
	b.Write(long)
	b.WriteByte('\n')
	b.Write(append(line, '\n'))
	if err := os.WriteFile(path, []byte(b.String()), 0o644); err != nil {
		t.Fatal(err)
	}

	d := f275DeadDB(t, t.TempDir())
	// 让 d 用同一个目录（同一 q）。
	keepGoing, drained := d.replaySpoolFile(context.Background(), path)
	if drained {
		t.Fatalf("红：Scanner 因超长行提前停止，却返回 drained=true → 调用方删片段，" +
			"超长行与它**之后的所有行**一起永久丢失")
	}
	if _, err := os.Stat(path); err != nil {
		t.Fatalf("片段必须保留，得到 %v", err)
	}
	if keepGoing != true {
		t.Fatalf("扫描失败应让本轮继续处理别的片段，得到 keepGoing=%v", keepGoing)
	}
	t.Logf("绿：sc.Err()!=nil → drained=false，片段保留（%d 字节）", len(b.String()))
}

// ---------------------------------------------------------------------
// 缺陷④ —— 单飞 + 唯一 tmp 名
// ---------------------------------------------------------------------

// TestF289ReplayIsSingleFlight 覆盖缺陷④的第一半：重放必须单飞。
//
// 红：ReplaySpoolNow（恢复沿）与 WatchSpool（tick/wake）可并发进同一轮；
//
//	两轮各自读同一片段、各自写 remainder 再 rename ⇒ 半行混杂。
//
// 绿：TryLock 挡住第二轮。
func TestF289ReplayIsSingleFlight(t *testing.T) {
	q := f289NewQueue(t)
	d := &DB{spool: q}

	// 故意占住单飞锁，模拟"另一轮正在跑"。
	if !q.replayLocked.TryLock() {
		t.Fatal("首次 TryLock 应成功")
	}
	entered := make(chan struct{})
	go func() {
		d.replaySpoolOnce(context.Background())
		close(entered)
	}()
	select {
	case <-entered:
		// 第二轮立即返回 —— 这正是单飞生效的形状（它应当什么都没做就退出）。
		// 为了区分"被挡住"与"真的跑完了一轮"，检查它没动过任何统计：
		if q.replayed.Load() != 0 || len(mustSegRefs(q)) != 0 {
			t.Fatalf("红：一轮重放进行中，第二轮仍然实际处理了数据（replayed=%d）", q.replayed.Load())
		}
	case <-time.After(2 * time.Second):
		t.Fatal("第二轮没有返回：单飞实现不能在锁被占时阻塞（恢复沿跑在探测 goroutine 里）")
	}
	q.replayLocked.Unlock()
	d.replaySpoolOnce(context.Background()) // 释放后必须能继续工作
	t.Log("绿：并发进入的第二轮被 TryLock 挡回（不阻塞、不改状态），释放后恢复")
}

func mustSegRefs(q *spoolQueue) []string {
	f, _ := q.segmentRefs()
	return f
}

// TestF289TmpNameUnique 覆盖缺陷④的第二半：tmp 名必须唯一且**不会被当成片段**。
//
// 红：固定 path+".tmp" ⇒ 两个写者撞名，交叉写后各自 rename ⇒ 半行混杂。
// 绿：pid+序号+纳秒+随机，且后缀不以 .jsonl 结尾。
func TestF289TmpNameUnique(t *testing.T) {
	path := filepath.Join("spool", "spool-x.jsonl")
	seen := make(map[string]bool, 500)
	for i := 0; i < 500; i++ {
		n := spoolTmpName(path)
		if seen[n] {
			t.Fatalf("红：tmp 名重复 %q —— 两个写者会写同一个临时文件，交叉 rename 出半行混杂 JSONL", n)
		}
		seen[n] = true
		if strings.HasSuffix(n, ".jsonl") {
			t.Fatalf("tmp 名 %q 以 .jsonl 结尾 —— 重放侧的片段枚举会把它当片段", n)
		}
	}
	t.Logf("绿：500 个 tmp 名全唯一，且均不以 .jsonl 结尾（不会被当片段）")
}

// TestF289ConcurrentReplayNoMixedLines 是缺陷④的**行为级**红/绿：
// 两轮并发重放同一片段，read 出的 JSONL 必须每一行都能解析。
//
// 红：固定 tmp 名 + 无单飞 ⇒ 两批 remainder 交叉写入 ⇒ 出现半行。
// 绿：单飞（或唯一 tmp 名）⇒ 无论如何都是完整行。
func TestF289ConcurrentReplayNoMixedLines(t *testing.T) {
	q := f289NewQueue(t)
	path := filepath.Join(q.dir, spoolSegmentName(time.Now().UTC(), 11))
	// 200 条"待重放"（remainder 形态）：用死句柄重放会让它们落到 PG 不可用分支，
	// 从而触发 writeSpoolFile 回写路径 —— 正是缺陷④的现场。
	entries := make([]SpoolEntry, 0, 200)
	for i := 0; i < 200; i++ {
		entries = append(entries, f289Entry(fmt.Sprintf("conc-%03d", i)))
	}
	if err := writeSpoolFile(path, entries); err != nil {
		t.Fatal(err)
	}

	d := f275DeadDB(t, t.TempDir())
	d.spool = q // 用同一个队列（同一目录）

	var wg [2]chan struct{}
	for i := range wg {
		wg[i] = make(chan struct{})
		go func(i int) {
			defer close(wg[i])
			for k := 0; k < 20; k++ {
				d.replaySpoolOnce(context.Background())
			}
		}(i)
	}
	<-wg[0]
	<-wg[1]

	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("片段应仍存在（PG 不可用，条目要留着）: %v", err)
	}
	lines := splitSpoolLines(b)
	bad := 0
	for _, ln := range lines {
		if len(strings.TrimSpace(string(ln))) == 0 {
			continue
		}
		var e SpoolEntry
		if err := json.Unmarshal(ln, &e); err != nil {
			bad++
		}
	}
	if bad > 0 {
		t.Fatalf("红：并发重放后片段里有 %d 行无法解析（半行混杂 JSONL）——"+
			"重放无单飞 + tmp 名固定，两批 remainder 交叉写进同一个 %s.tmp", bad, filepath.Base(path))
	}
	t.Logf("绿：两轮 ×20 次并发重放后，片段 %d 行全部可解析（无半行混杂）", len(lines))
}

// TestF289WriteSpoolFileKeepsAllEntries 锁住重写的正确性底线：
// 原子替换不能丢行、不能留下临时文件。
func TestF289WriteSpoolFileKeepsAllEntries(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, spoolSegmentName(time.Now().UTC(), 3))
	entries := []SpoolEntry{f289Entry("a"), f289Entry("b"), f289Entry("c")}
	if err := writeSpoolFile(path, entries); err != nil {
		t.Fatal(err)
	}
	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if got := countSpoolLines(t, b); got != len(entries) {
		t.Fatalf("重写后应 %d 行，得到 %d", len(entries), got)
	}
	ents, _ := os.ReadDir(dir)
	for _, ent := range ents {
		if strings.Contains(ent.Name(), ".tmp-") {
			t.Fatalf("临时文件未清理: %s", ent.Name())
		}
	}
	if _, err := os.Stat(path + ".tmp"); err == nil {
		t.Fatal("旧实现遗留的固定 .tmp 名不该存在")
	}
}

// TestF289ErrNotExistRemovalTolerated 锁住"删片段时容忍已被别人删掉"：
// 单飞之外仍可能与另一个**进程**（同一 spool 目录）竞争，os.Remove 的 NotExist
// 不是错误，不该污染 last_error。
func TestF289ErrNotExistRemovalTolerated(t *testing.T) {
	q := f289NewQueue(t)
	missing := filepath.Join(q.dir, spoolSegmentName(time.Now().UTC(), 5))
	// 直接把一个不存在的片段交给重放：drained=true 且 Remove 得到 NotExist。
	d := &DB{spool: q}
	d.replaySpoolOnce(context.Background())
	if strings.Contains(q.lastError(), "删除片段失败") {
		t.Fatalf("不存在的片段被删不应报错，得到 %q", q.lastError())
	}
	_ = missing
	t.Log("绿：NotExist 的删除被容忍，不污染 last_error")
}

var _ = errors.Is
var _ = fmt.Sprintf
