package db

import (
	"strconv"
	"strings"
	"testing"
	"time"
)

// TestF75RecordFindingTxCleansNulText 锁住 OCR 缺陷 29。
//
// RecordFindingInput 的 VulnClass/Name/Severity/Summary/Evidence/Worker 会直接
// 进 exploration_nodes.payload(jsonb)、findings 的文本列与 origin。agent 的 JSON
// 入参可以带 NUL：json.Marshal 把 NUL 编成 \u0000 转义，PostgreSQL 的 jsonb 以
// 22P05（unsupported Unicode escape sequence）拒绝整条语句；文本列则以 22021
// (invalid byte sequence) 拒绝。两种失败都发生在事务内，于是整条漏洞登记回滚，
// 用户看到「记录漏洞失败」而根因是工具输出里混进了一个 NUL。
//
// 断言：带 NUL 的输入仍能登记成功，且落库文本里不再有 NUL/\u0000。
func TestF75RecordFindingTxCleansNulText(t *testing.T) {
	d, err := Open(testDSN(t))
	if err != nil {
		f178DBUnavailable(t, err)
	}
	t.Cleanup(func() { d.Close() })

	tk, err := d.CreateTask("F75 NUL 清洗", "目标", nil, 0, 0)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = d.DeleteTask(tk.ID) })
	var eid int64
	if err := d.QueryRow(`SELECT exploration_id FROM tasks WHERE id=$1`, tk.ID).Scan(&eid); err != nil {
		t.Fatal(err)
	}

	marker := "f75nul" + strconv.FormatInt(time.Now().UnixNano(), 10)
	// 每一个进 jsonb/text 的自由文本字段都带一个 NUL。
	const nul = "\x00"
	rec, err := d.Exploration(eid).RecordFinding(t.Context(), RecordFindingInput{
		TaskID:        tk.ID,
		ExplorationID: eid,
		VulnClass:     "sqli" + nul,
		Name:          marker + nul + "标题",
		Severity:      "high",
		Summary:       marker + "摘要" + nul,
		Evidence:      "curl -s " + marker + nul,
		Worker:        "worker" + nul,
	})
	if err != nil {
		t.Fatalf("带 NUL 的漏洞登记被 PostgreSQL 拒绝（缺陷 29）: %v", err)
	}
	if rec == nil || rec.FindingID == 0 {
		t.Fatalf("未返回 finding id: %+v", rec)
	}
	t.Cleanup(func() {
		_, _ = d.Exec(`DELETE FROM findings WHERE id=$1`, rec.FindingID)
		_, _ = d.Exec(`DELETE FROM exploration_nodes WHERE id=$1`, rec.NodeID)
		// F85: RecordFinding 在【同一个事务里】登记了一条 finding_created 推送事件
		// （db/finding_traffic.go 的 RecordNotificationEventTx）。事件行不随 findings
		// 删除而消失——那是刻意的产品语义（findings 表注释：「任务删除仍独立留存」），
		// 但它对测试库意味着每跑一次就留一条 fanned_out=false 的行。这样的事件会被
		// 后续任何一次全局 FanOutPendingEvents 扫描到（本包没有别的清理），
		// 并被分派到当时存在的任何 catch-all 渠道上，把
		// TestFanOutMarksEventsWithNoMatchingChannel 的「不该产生投递」断言打红。
		// 用 Background：t.Context() 在 Cleanup 运行时早已取消，用它等于不清理。
		_, _ = d.Exec(`DELETE FROM notification_events WHERE finding_id=$1`, rec.FindingID)
	})

	// 落库内容不得再带 NUL 或 \u0000 转义。
	var name, summary, worker, payload string
	if err := d.QueryRow(`SELECT name, summary, worker FROM findings WHERE id=$1`, rec.FindingID).
		Scan(&name, &summary, &worker); err != nil {
		t.Fatal(err)
	}
	if err := d.QueryRow(`SELECT payload::text FROM exploration_nodes WHERE id=$1`, rec.NodeID).
		Scan(&payload); err != nil {
		t.Fatal(err)
	}
	for label, got := range map[string]string{
		"findings.name": name, "findings.summary": summary, "findings.worker": worker,
	} {
		if strings.ContainsRune(got, 0) {
			t.Errorf("%s 仍含 NUL: %q", label, got)
		}
	}
	if strings.Contains(payload, `\u0000`) {
		t.Errorf("节点 payload 仍含 \\u0000 转义: %s", payload)
	}
	// 内容本身要保留（清洗只去掉 NUL，不能把整条文本丢掉）。
	if !strings.Contains(name, marker) || !strings.Contains(summary, marker) {
		t.Errorf("清洗把有效文本丢了: name=%q summary=%q", name, summary)
	}
}
