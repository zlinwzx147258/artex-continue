package db

import "testing"

// TestF84OrphanSealClearsStagedVerdict pins the R49-confirmed defect: the orphan
// sealing path in CreateFindingRetest was the only one of the four terminal paths
// that did not clear verdict/summary/evidence. The other three
// (FinishFindingRetest, FailPendingRetestForConversation, RecoverFindingRetests)
// all clear them, because a row whose status says "failed" must not keep a staged
// verdict='fixed' that consumers read as a completed result.
func TestF84OrphanSealClearsStagedVerdict(t *testing.T) {
	d, fid := retestDB(t)

	// Build the orphan exactly as the historical accident did: no conversation,
	// but with a verdict/summary/evidence already staged by the (now gone) agent.
	var orphanID int64
	if err := d.QueryRow(`INSERT INTO finding_retests(finding_id, conversation_id, status, snapshot, verdict, summary, evidence)
		VALUES ($1, NULL, 'running', '{}'::jsonb, 'fixed', 'staged summary', 'staged proof') RETURNING id`, fid).
		Scan(&orphanID); err != nil {
		t.Fatalf("构造孤儿复测行失败: %v", err)
	}
	t.Cleanup(func() { _, _ = d.Exec(`DELETE FROM finding_retests WHERE id=$1`, orphanID) })

	// Creating a new retest seals the orphan as a side effect.
	if _, _, _, err := d.CreateFindingRetest(t.Context(), fid, "孤儿封口应清结论"); err != nil {
		t.Fatalf("孤儿行存在时应能正常发起复测: %v", err)
	}

	var status, verdict, summary, evidence, errMsg string
	if err := d.QueryRow(`SELECT status, verdict, summary, evidence, error FROM finding_retests WHERE id=$1`, orphanID).
		Scan(&status, &verdict, &summary, &evidence, &errMsg); err != nil {
		t.Fatal(err)
	}
	if status != "failed" {
		t.Fatalf("孤儿应被封口为 failed, got %q", status)
	}
	if verdict != "" || summary != "" || evidence != "" {
		t.Fatalf("孤儿封口未清暂存结论（另 3 条终态路径都清）: verdict=%q summary=%q evidence=%q",
			verdict, summary, evidence)
	}
	if errMsg == "" {
		t.Fatal("孤儿封口必须留下可读原因")
	}
}
