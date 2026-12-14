//go:build f289red

// F289 · **红侧**用例（build tag f289red）。
//
// 这个文件刻意只用「修复前也存在」的 API，所以它能同时跑在原始 spool.go 与修复版
// spool.go 上 —— 同一份测试体，换实现即可得到红/绿，而不是两套各自为政的断言。
// F289 红/绿复现测试。
//
// 修复版的正式回归不用这个 tag（语义更强的用例在 f289_spool_concurrency_test.go）。
package db

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
)

func f289RedQueue(t *testing.T) *spoolQueue {
	t.Helper()
	dir := t.TempDir()
	q := &spoolQueue{dir: filepath.Join(dir, spoolSubdir), on: true, wake: make(chan struct{}, 1)}
	if err := os.MkdirAll(q.dir, 0o755); err != nil {
		t.Fatal(err)
	}
	q.maxBytes, q.noLimit = spoolDefaultMaxBytes, false
	return q
}

func f289RedEntry(key string) SpoolEntry {
	e := SpoolEntry{Typ: spoolTypLLMUsage, Key: key, At: time.Now().UTC()}
	e.Payload = json.RawMessage(`{"model":"f289red","input_tokens":1,"status":"ok"}`)
	return e
}

// TestF289RedOpenFailureIsNotDrained —— 缺陷②a。
// 红：不可读（非 NotExist）的打开失败被判 drained=true ⇒ 调用方 os.Remove 删数据。
func TestF289RedOpenFailureIsNotDrained(t *testing.T) {
	d := f275DeadDB(t, t.TempDir())
	// 用超长名构造一个「一定打不开、且不是 NotExist」的路径（本机实测：
	// "The filename, directory name, or volume label syntax is incorrect."）。
	path := filepath.Join(d.spool.dir, "spool-"+strings.Repeat("9", 300)+".jsonl")
	if f, err := os.Open(path); err == nil {
		_ = f.Close()
		t.Skip("本平台能打开该名字，构造不出目标场景")
	} else if os.IsNotExist(err) {
		t.Skipf("本平台把非法名报成 NotExist，测不到目标分支: %v", err)
	}
	_, drained := d.replaySpoolFile(context.Background(), path)
	if drained {
		t.Fatalf("红：os.Open 因「权限/句柄/非法名」失败，却被判为 drained=true —— " +
			"replaySpoolOnce 随即 os.Remove(path)，**删掉尚未重放的数据**")
	}
	t.Log("绿：非 NotExist 的打开失败 ⇒ drained=false（片段保留）")
}

// TestF289RedTruncatedScanIsNotDrained —— 缺陷②b（sc.Err()）。
//
// 红：Scanner 因超长行提前停止，却仍可能返回 drained=true ⇒ 调用方 os.Remove
//
//	删掉整个片段，超长行与它**之后的所有行**永久丢失。
//
// 前置必须让「读到的条目」全部重放成功，否则 remainder 非空 → drained=false，
// 缺陷被掩盖（本用例初版就踩过：死句柄把每个条目都判成可用性失败，于是永远
// 走 remainder 分支）。所以这里用**真实测试库**（llm_usage 允许自由插入）。
func TestF289RedTruncatedScanIsNotDrained(t *testing.T) {
	d, err := Open(testDSN(t))
	if err != nil {
		f178DBUnavailable(t, err)
	}
	t.Cleanup(func() { d.Close() })
	d.SetSpoolDataDir(t.TempDir())
	q := d.spool

	const marker = "F289-red-truncated"
	q.maxBytes, q.noLimit = spoolDefaultMaxBytes, false
	path := filepath.Join(q.dir, "spool-20260101T000000.000000000Z-000042.jsonl")

	mk := func(key string) []byte {
		e := SpoolEntry{Typ: spoolTypLLMUsage, Key: key, At: time.Now().UTC()}
		e.Payload = json.RawMessage(`{"model":"` + marker + `","input_tokens":1,"status":"ok"}`)
		raw, _ := json.Marshal(e)
		return append(raw, byte(10))
	}
	var b []byte
	b = append(b, mk("f289-red-trunc-a")...)
	b = append(b, make([]byte, spoolMaxEntryBytes+8192)...) // 超长行 → Scanner 停
	b = append(b, byte(10))
	b = append(b, mk("f289-red-trunc-b")...) // 这一行在超长行**之后**，Scanner 读不到
	if err := os.WriteFile(path, b, 0o644); err != nil {
		t.Fatal(err)
	}

	_, drained := d.replaySpoolFile(context.Background(), path)
	if drained {
		if _, statErr := os.Stat(path); statErr != nil {
			t.Fatalf("红：Scanner 在超长行上静默停止（sc.Err() != nil），却被判 drained=true ⇒ "+
				"replaySpoolOnce 把片段删掉，超长行及其**之后的行**（%s 等）永久丢失", "f289-red-trunc-b")
		}
		t.Fatalf("红：Scanner 在超长行上静默停止，却被判 drained=true（片段本应保留并记错）")
	}
	t.Log("绿：sc.Err() != nil ⇒ drained=false，片段保留（未重放的行不会随片段一起消失）")
}

// TestF289RedActiveSegmentInodeSwapped —— 缺陷①（重放把活跃片段当已完成片段）。
//
// 断言针对**根因**而不是平台症状，理由必须写清楚（见报告 §红/绿、§诚实）：
//
// R355 描述的后果「append 的 O_APPEND 落旧 inode ⇒ 静默丢失」是 **POSIX** 语义。
// 本机 Windows 实测两种情形：
//
//	· append 句柄仍打开时 rename ⇒ 被拒（"Access is denied"），本轮重放报错，
//	  数据不丢但重放卡住；
//	· append 句柄已关闭（appendToDisk 是一行一开一关，绝大多数时刻如此）⇒ rename
//	  **成功**，旧文件被新文件替换，句柄窗口里写进去的行在 POSIX 上就永久消失。
//
// 两种平台共同的根因只有一个：**重放候选里含活跃片段**。所以这里断言根因：
//
//	红：diskFiles()（原始实现的重放来源）含 q.active
//	绿：重放候选不含当前活跃片段（退役机制把它换成新片段后才允许重放）
func TestF289RedActiveSegmentInodeSwapped(t *testing.T) {
	d := f275DeadDB(t, t.TempDir())
	q := f289RedQueue(t)
	d.spool = q

	if !q.appendToDisk(f289RedEntry("seed")) {
		t.Fatal("append 失败")
	}
	q.mu.Lock()
	active := q.active
	q.mu.Unlock()
	if active == "" {
		t.Fatal("前置：应有活跃片段")
	}

	// 原始实现用 diskFiles() 当重放来源（R355 缺陷①的原话）。
	// 注意本文件的作用域：它**只针对修复前实现**做红侧取证。修复后 diskFiles()
	// 恢复了"含活跃片段"的统计语义（Cap/Stats 必须算上正在写入的字节），所以修复版的
	// 绿侧断言在 f289_spool_concurrency_test.go（那里断言 replayCandidates 不含
	// 活跃片段）。两个文件各管一侧，不互相冒充。
	files, _ := q.diskFiles()
	for _, f := range files {
		if f == active {
			t.Fatalf("红：重放来源含**活跃片段** %s —— 重放对它 tmp+rename 会换掉 inode。"+
				"appendToDisk 是「开 fd → 写 → 关」，落在 fd 窗口里的 append 在 POSIX 上写进"+
				"已脱离目录的旧 inode ⇒ 数据永久消失（deferred 已 +1）；在 Windows 上则表现为"+
				"rename 被拒、本轮重放中止", filepath.Base(f))
		}
	}
	t.Logf("绿：重放候选不含活跃片段 %s（候选=%d 个）", filepath.Base(active), len(files))
}

// TestF289RedReplayUsesFixedTmpName —— 缺陷④a（tmp 名固定）。
//
// 红：writeSpoolFile 用固定的 path+".tmp"。
// 绿：唯一后缀。
//
// 判定方式：在**重写进行中**观察临时文件名。用 openForTest 类似的思路不适用于
// 写侧，所以直接把固定名与随机名"谁在磁盘上存在"作为判据：先手动占用
// path+".tmp" 并把它设成**目录**（这样写者无法 O_TRUNC 它），然后看重写是否成功。
//
//	红（固定名）：失败 —— 因为两个写者（这里用"另一个写者留下的路径"代表）撞名。
//	绿（随机名）：成功 —— 随机名与占位目录无关。
func TestF289RedReplayUsesFixedTmpName(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "spool-20260101T000000.000000000Z-000007.jsonl")
	// 占住固定名（用目录，令 O_TRUNC 无法打开它）。
	sentinel := path + ".tmp"
	if err := os.Mkdir(sentinel, 0o755); err != nil {
		t.Fatal(err)
	}
	err := writeSpoolFile(path, []SpoolEntry{f289RedEntry("a")})
	if err != nil {
		t.Fatalf("红：tmp 名固定为 path+\".tmp\" —— 该路径已被另一个写者占用（这里用同名目录模拟），"+
			"本次重写直接失败。两个并发重放会各自 O_TRUNC 同一个临时文件、交叉写出半行混杂 JSONL，"+
			"随后各自 rename ⇒ 片段损坏: %v", err)
	}
	if _, statErr := os.Stat(sentinel); statErr != nil {
		t.Fatalf("固定名被本次重写占用/改写了: %v", statErr)
	}
	t.Log("绿：tmp 名是唯一后缀，path+\".tmp\" 完全没被碰到（并发写者不会撞名）")
}

// TestF289RedConcurrentReplayCorruptsSegment —— 缺陷④b（无单飞）的**压力**观测。
//
// 两个 goroutine 各跑真实的 writeSpoolFile 回写同一片段（正是「恢复沿 + tick」并发
// 的形状）。红：固定 tmp 名 ⇒ 交叉写入 ⇒ 出现无法解析的半行。
// 绿：单飞 + 唯一 tmp 名 ⇒ 每行都可解析。
//
// 这是概率性红（-race 不可用，只能靠构造竞争暴露）；实测结果逐次记录，不夸大。
func TestF289RedConcurrentReplayCorruptsSegment(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "spool-20260101T000000.000000000Z-000009.jsonl")

	entries := make([]SpoolEntry, 0, 300)
	for i := 0; i < 300; i++ {
		e := f289RedEntry(strings.Repeat("k", 40) + "-" + strings.Repeat("0", 3) + string(rune('a'+i%26)))
		e.Payload = json.RawMessage(`{"model":"` + strings.Repeat("m", 200) + `","input_tokens":1}`)
		entries = append(entries, e)
	}

	corruptRounds := 0
	const rounds = 60
	for r := 0; r < rounds; r++ {
		if err := writeSpoolFile(path, entries); err != nil {
			t.Fatal(err)
		}
		var wg sync.WaitGroup
		for w := 0; w < 2; w++ {
			wg.Add(1)
			go func() {
				defer wg.Done()
				_ = writeSpoolFile(path, entries)
			}()
		}
		wg.Wait()
		b, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		bad := 0
		for _, ln := range splitSpoolLines(b) {
			if len(strings.TrimSpace(string(ln))) == 0 {
				continue
			}
			var e SpoolEntry
			if json.Unmarshal(ln, &e) != nil {
				bad++
			}
		}
		if bad > 0 {
			corruptRounds++
		}
	}
	if corruptRounds > 0 {
		t.Fatalf("红：%d/%d 轮并发回写后片段含无法解析的半行（重放无单飞 + tmp 名固定）",
			corruptRounds, rounds)
	}
	t.Logf("绿：%d 轮双写者并发回写，0 轮出现半行混杂", rounds)
}
