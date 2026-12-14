//go:build !f289red

package db

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgconn"
)

// =====================================================================
// F289 · 缺陷③核查：R355 报「Tries++ 只作用于副本 → 永久非法条目永远到不了隔离阈值」
//
// 结论：**误报**。这一版实现的 Tries 推进是有效的，理由与实验证据如下。
//
// R355 的论断隐含了三个前提，逐个核对（代码在 db/spool.go 的 replaySpoolEntry /
// replaySpoolFile）：
//
//	前提 A：Tries 的递增只留在副本里，从不回到盘上。
//	  假。非可用性失败路径是 `e.Tries++` 之后 `q.appendToDisk(e)` —— e 此时**已经**
//	  带着 Tries+1，appendToDisk 把它 JSON 序列化后**追加**进活跃片段。而原片段在
//	  重放成功后会整片删除（drained 路径），所以盘上不会留下"Tries=0 的旧副本"。
//	  下一轮读到的就是 Tries=1 的那一行。跨轮累加成立。
//
//	前提 B：remainder 用"未递增的旧副本"重写，把 Tries 抹回 0。
//	  假。replaySpoolFile 里 remainder 只在 replaySpoolEntry 返回 **false** 时收集，
//	  而返回 false 的唯一条件是可**用性**失败（IsUnavailable），那条路径在
//	  `e.Tries++` **之前**就 return 了 —— 也就是说"可用性失败"根本不会递增 Tries，
//	  自然也不存在"抹回"。两条路径互斥：会递增 Tries 的路径（非可用性）恒返回 true，
//	  因此它的条目永远不会进入 remainder。
//
//	前提 C：因此永久非法条目永远到不了 spoolMaxTries。
//	  假。见 TestF289TriesAccumulateToQuarantine 的实测：5 轮后 Quarantine=+1，
//	  且片段被清空、队列不再被堵。
//
// 为什么仍然值得写这个文件：R355 的怀疑对象是**真实存在**的一种反模式（"副本上
// 的计数器"在 Go 里极容易写错），而这套实现恰好靠"返回 false ⇒ 不递增"这条不显眼
// 的互斥守住了它。把核查固化成测试，以后有人把 remainder 改成"无条件收集"就会
// 立刻被这个用例抓成红。
//
// 注意：本用例必须连 PG（要造真实的"非可用性"失败），且刻意用**外键违反**这种
// 永久非法的错误 —— 它不是 IsUnavailable，会走 Tries 累加路径。
// =====================================================================

// f289NonAvailErr 造一个确定的"非可用性"错误（外键违反 23503）。
func f289NonAvailErr() error {
	return &pgconn.PgError{Code: "23503", Message: "f289 fk violation"}
}

// TestF289IsUnavailableClassificationIsTheLoadBearingPart 先锁住前提 B 所依赖的
// 分类语义：外键违反绝不能算"可用性失败"，否则 Tries 路径整条不成立。
func TestF289IsUnavailableClassificationIsTheLoadBearingPart(t *testing.T) {
	if IsUnavailable(f289NonAvailErr()) {
		t.Fatal("23503（外键）必须不算可用性失败，否则永久非法条目会被当作 PG 故障无限保留，永不隔离")
	}
	if !IsUnavailable(context.DeadlineExceeded) {
		t.Fatal("超时必须算可用性失败")
	}
	t.Log("绿：23503=非可用性（走 Tries 累加 + 隔离），超时=可用性（保留待下一轮）")
}

// TestF289TriesAccumulateToQuarantine 是缺陷③的**行为级**判定：模拟重放侧对一条
// 永久非法条目的处理，逐轮检查盘上的 Tries 是否真的在累加，并在第 spoolMaxTries
// 轮被隔离。
//
// 红（若 R355 成立）：每轮 Tries 都被抹回 0，永远到不了阈值，队列永久被堵。
// 绿（实测）：Tries 1→2→…→spoolMaxTries，第 5 轮 Quarantine +1，片段清空。
func TestF289TriesAccumulateToQuarantine(t *testing.T) {
	q := f289NewQueue(t)
	// 只用到文件面：把 applySpoolEntry 的失败固定成"非可用性"。
	// replaySpoolEntry 里除了 applySpoolEntry 之外只碰文件和计数器，所以用死句柄即可，
	// 再让 Typ 触发一个确定的非可用性错误（未知类型 → 普通 error，非 IsUnavailable）。
	d := f275DeadDB(t, t.TempDir())
	d.spool = q

	bad := SpoolEntry{Typ: "f289-bad-type", Key: "f289-permanent", At: time.Now().UTC()}
	bad.Payload = json.RawMessage(`{}`)
	if IsUnavailable(fmt.Errorf("%w: %q", errSpoolUnknownType, bad.Typ)) {
		t.Fatal("前置条件失败：未知类型应属非可用性错误")
	}
	if !q.appendToDisk(bad) {
		t.Fatal("放入非法条目失败")
	}

	seen := make([]int, 0, spoolMaxTries+1)
	for round := 1; round <= spoolMaxTries+1; round++ {
		maxTries := f289MaxTriesOnDisk(t, q)
		seen = append(seen, maxTries)
		if q.quarantine.Load() > 0 {
			break
		}
		// 走**真实**的一轮（含单飞、含 drained → os.Remove）。直接调 replaySpoolFile
		// 会漏掉删除步骤，让"已排空"的片段留在盘上，看起来像指数增长（本用例初版
		// 就被这个假象骗过一次）。
		d.replaySpoolOnce(context.Background())
		t.Logf("round %d: maxTriesOnDisk=%d quarantined=%d segments=%v pending=%d",
			round, maxTries, q.quarantine.Load(), len(filesOf(q)), q.pendingEntries(filesOf(q)))
	}

	quarantined := q.quarantine.Load()
	if quarantined == 0 {
		t.Fatalf("红（R355 的判断）：%d 轮后条目的 Tries 仍未到 %d —— 每轮被抹回 0，"+
			"永久非法条目永远不被隔离，队列被它永久堵死。实测逐轮 maxTries=%v",
			spoolMaxTries+1, spoolMaxTries, seen)
	}
	if errs := q.replayErrs.Load(); errs < int64(spoolMaxTries) {
		t.Fatalf("隔离时重放失败计数应 ≥ %d，得到 %d（Tries 未累加）", spoolMaxTries, errs)
	}
	if !strings.Contains(q.lastError(), "已隔离") {
		t.Fatalf("隔离应留下告警，得到 %q", q.lastError())
	}
	if pending := q.pendingEntries(filesOf(q)); pending != 0 {
		t.Fatalf("隔离后片段应清空（不再阻塞队列），仍有 %d 条", pending)
	}
	t.Logf("绿（**R355 该条误报**）：Tries 逐轮累加 %v → 第 %d 轮隔离，Quarantine=%d，片段已清空；告警=%q",
		seen, len(seen), quarantined, q.lastError())
}

func filesOf(q *spoolQueue) []string {
	f, _ := q.segmentRefs()
	return f
}

// f289MaxTriesOnDisk 读回盘上所有条目里的最大 Tries，用来观察累加是否真的落盘。
func f289MaxTriesOnDisk(t *testing.T, q *spoolQueue) int {
	t.Helper()
	max := 0
	segs, _ := q.segmentRefs()
	for _, f := range segs {
		b, err := os.ReadFile(f)
		if err != nil {
			continue
		}
		for _, line := range strings.Split(string(b), "\n") {
			line = strings.TrimSpace(line)
			if line == "" {
				continue
			}
			var e SpoolEntry
			if json.Unmarshal([]byte(line), &e) != nil {
				continue
			}
			if e.Tries > max {
				max = e.Tries
			}
		}
	}
	return max
}

var _ = filepath.Base
