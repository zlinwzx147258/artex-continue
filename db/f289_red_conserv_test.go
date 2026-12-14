//go:build f289red

package db

import (
	"fmt"
	"os"
	"sync"
	"testing"
)

func TestF289RedConservation(t *testing.T) {
	q := f289RedQueue(t)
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
			segs, _ := q.diskFiles()
			for _, f := range segs {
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
			if !q.appendToDisk(f289RedEntry(fmt.Sprintf("w%d-%d", w, i))) {
				t.Fatalf("红：append 在并发重放期间**直接失败**（w=%d i=%d，lastErr=%q）。"+
					"原始实现里 appendToDisk 与重放侧对同一片段竞争：rename 换掉路径后，"+
					"O_APPEND 打开的是已被替换/不可写的文件 ⇒ 该条数据当场丢弃（dropped+1）。"+
					"修复后活跃片段先退役，这类失败不再发生", w, i, q.lastError())
			}
		}
	}
	close(stop)
	<-replayDone
	if replayErr != nil {
		t.Fatalf("重放侧出错: %v", replayErr)
	}

	var onDisk int64
	files, _ := q.diskFiles()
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
