package db

import (
	"encoding/json"
	"testing"
)

// TestRetestDedupIgnoresOrphanWithoutConversation 钉住审计 25 的修复。
//
// conversation_id 可空，而没有会话的 pending/running 行是孤儿：ListActiveFindingRetests
// 按 `conversation_id IS NOT NULL` 把它过滤掉（列表上看不到「复测中」），可
// CreateFindingRetest 的去重若把它当作活动复测，用户就会陷入「反复点击→始终返回
// 同一个孤儿、既不建会话也不调度」的死循环，只能等服务重启清理。
//
// 这里直接构造这样一行孤儿，然后断言新复测仍然能发起。
func TestRetestDedupIgnoresOrphanWithoutConversation(t *testing.T) {
	d, fid := retestDB(t)

	var orphanID int64
	err := d.QueryRow(`INSERT INTO finding_retests(finding_id, conversation_id, status, snapshot)
		VALUES ($1, NULL, 'pending', '{}'::jsonb) RETURNING id`, fid).Scan(&orphanID)
	if err != nil {
		t.Fatalf("构造孤儿复测行失败: %v", err)
	}
	t.Cleanup(func() { _, _ = d.Exec(`DELETE FROM finding_retests WHERE id=$1`, orphanID) })

	// 前提校验：孤儿行确实对列表接口不可见（两个函数的口径本来就该一致）。
	actives, err := d.ListActiveFindingRetests(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	for _, a := range actives {
		if a.ID == orphanID {
			t.Fatalf("前提已变：列表接口竟然返回了无会话的行 %d", orphanID)
		}
	}

	// 修复前这里会返回孤儿行且 created=false，用户永远发不起复测。
	r, c, created, err := d.CreateFindingRetest(t.Context(), fid, "孤儿行不应阻塞新复测")
	if err != nil {
		t.Fatalf("孤儿行存在时应能正常发起复测: %v", err)
	}
	if !created || c == nil {
		t.Fatalf("孤儿行不应被当成活动复测（created=%v conv=%v retest=%+v）", created, c, r)
	}
	if r.ID == orphanID {
		t.Fatal("返回了无会话的孤儿行，新复测从未创建")
	}
	if r.ConversationID == nil {
		t.Fatal("新建的复测必须带会话")
	}
}

// TestArchiveRestoreOnlyTouchesReferencedSnapshots 钉住审计 27 的修复。
//
// traffic_evidence_snapshots 是**全局表**（快照按内容哈希跨任务共享），原来那条
// `UPDATE ... WHERE EXISTS(绑定引用该快照)` 会更新并锁定全库所有仍有绑定的快照行，
// 而恢复事务后面还要插 llm_records 等大体量数据才提交——期间别的任务的
// AddFindingTrafficTx 与 evidence GC 全被行锁挡住。
//
// 断言：恢复只清掉本次归档实际引用的快照，其它任务的「未引用」标记必须原样保留。
func TestArchiveRestoreOnlyTouchesReferencedSnapshots(t *testing.T) {
	d, err := Open(testDSN(t))
	if err != nil {
		f178DBUnavailable(t, err)
	}
	defer d.Close()

	task, err := d.CreateTask("archive snapshot scope", "fixture", nil, 0, 0)
	if err != nil {
		t.Fatal(err)
	}
	defer d.DeleteTask(task.ID)

	ownedFinding, err := d.AddFinding(task.ID, 0, "traffic-test", "归档内的漏洞", "high", "", "", "worker", nil)
	if err != nil {
		t.Fatal(err)
	}
	defer d.DeleteFinding(ownedFinding)

	// 另一个任务/漏洞：它的快照**不属于**本次归档，但同样"有绑定"，
	// 正是被旧写法连带更新（并加锁）的那类行。
	otherFinding, err := d.AddFinding(0, 0, "traffic-test", "归档外的漏洞", "low", "", "", "worker", nil)
	if err != nil {
		t.Fatal(err)
	}
	defer d.DeleteFinding(otherFinding)

	mkSnapshot := func(url string) TrafficEvidenceSnapshot {
		t.Helper()
		s := TrafficEvidenceSnapshot{
			SourceTrafficID: "traffic-1",
			CapturedAt:      1700000000000,
			URL:             url,
			Method:          "GET",
			Status:          200,
			ReqHash:         "reqhash-" + url,
			RespHash:        "resphash-" + url,
		}
		s.ID = TrafficSnapshotID(s)
		return s
	}
	archivedSnap := mkSnapshot("https://in-archive.example.com/")
	foreignSnap := mkSnapshot("https://out-of-archive.example.com/")

	insertSnapshots := func(items ...TrafficEvidenceSnapshot) {
		t.Helper()
		tx, err := d.Begin()
		if err != nil {
			t.Fatal(err)
		}
		defer tx.Rollback() //nolint:errcheck
		for _, item := range items {
			if err := InsertEvidenceSnapshotTx(tx, item); err != nil {
				t.Fatal(err)
			}
		}
		if err := tx.Commit(); err != nil {
			t.Fatal(err)
		}
	}
	insertSnapshots(archivedSnap, foreignSnap)
	defer d.Exec(`DELETE FROM finding_traffic_bindings WHERE snapshot_id IN ($1,$2)`, archivedSnap.ID, foreignSnap.ID)
	defer d.Exec(`DELETE FROM traffic_evidence_snapshots WHERE id IN ($1,$2)`, archivedSnap.ID, foreignSnap.ID)

	// 外来的快照先被引用过，再被 GC 标成未引用——旧写法会把它重新清空。
	if _, err := d.Exec(`INSERT INTO finding_traffic_bindings(finding_id,snapshot_id,role,note,position)
		VALUES ($1,$2,'supporting','',0)`, otherFinding, foreignSnap.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := d.Exec(`UPDATE traffic_evidence_snapshots SET unreferenced_at=now() WHERE id=$1`, foreignSnap.ID); err != nil {
		t.Fatal(err)
	}

	// 归档里的绑定行是 to_jsonb 的整行快照，字段齐全（含 id / created_at）。
	bindingRow := map[string]any{
		"id":          999999001,
		"finding_id":  ownedFinding,
		"snapshot_id": archivedSnap.ID,
		"role":        "supporting",
		"note":        "",
		"position":    0,
		"created_at":  "2026-01-01T00:00:00Z",
	}
	bindingsRaw, err := json.Marshal([]map[string]any{bindingRow})
	if err != nil {
		t.Fatal(err)
	}
	snapshotsRaw, err := json.Marshal([]TrafficEvidenceSnapshot{archivedSnap})
	if err != nil {
		t.Fatal(err)
	}

	snapshot := &TaskArchiveSnapshot{
		FormatVersion: 3,
		TaskID:        task.ID,
		Tables: map[string]json.RawMessage{
			"traffic_evidence_snapshots": snapshotsRaw,
			"finding_traffic_bindings":   bindingsRaw,
		},
	}

	tx, err := d.Begin()
	if err != nil {
		t.Fatal(err)
	}
	if err := restoreFindingTrafficTx(tx, snapshot); err != nil {
		tx.Rollback() //nolint:errcheck
		t.Fatalf("恢复归档证据失败: %v", err)
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}

	var archivedUnref, foreignUnref *string
	if err := d.QueryRow(`SELECT unreferenced_at::text FROM traffic_evidence_snapshots WHERE id=$1`, archivedSnap.ID).Scan(&archivedUnref); err != nil {
		t.Fatal(err)
	}
	if err := d.QueryRow(`SELECT unreferenced_at::text FROM traffic_evidence_snapshots WHERE id=$1`, foreignSnap.ID).Scan(&foreignUnref); err != nil {
		t.Fatal(err)
	}
	if archivedUnref != nil {
		t.Errorf("本次归档引用的快照必须被恢复为「已引用」，得到 unreferenced_at=%v", *archivedUnref)
	}
	if foreignUnref == nil {
		t.Error("归档之外的快照被连带改成「已引用」——恢复又变成了全表 UPDATE（审计 27 回归）")
	}
}
