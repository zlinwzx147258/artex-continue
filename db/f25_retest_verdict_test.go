package db

import "testing"

// TestInterruptedRetestClearsStagedVerdict 钉住 OCR 缺陷 26：agent 已暂存
// verdict='fixed' 后复测被 stop/failed（或服务重启），行不能停留在
// status='failed' 但 verdict='fixed' —— 任何按 verdict 展示/判定的消费方都会把
// 中断的复测当成「已修复」，与 FinishFindingRetest「中断优先」的语义相反。
func TestInterruptedRetestClearsStagedVerdict(t *testing.T) {
	for _, terminal := range []string{"failed", "stopped"} {
		t.Run(terminal, func(t *testing.T) {
			d, fid := retestDB(t)
			if _, err := d.SetFindingStatus(fid, FindingInProgress); err != nil {
				t.Fatal(err)
			}
			r, c, _, err := d.CreateFindingRetest(t.Context(), fid, "check")
			if err != nil {
				t.Fatal(err)
			}
			if _, err := d.StartFindingRetest(t.Context(), r.ID); err != nil {
				t.Fatal(err)
			}
			if err := d.RecordFindingRetestResult(t.Context(), c.ID, "fixed", "summary", "proof"); err != nil {
				t.Fatal(err)
			}
			if err := d.FinishFindingRetest(r.ID, terminal, "interrupted"); err != nil {
				t.Fatal(err)
			}
			var status, verdict, summary, evidence string
			if err := d.QueryRow(`SELECT status, verdict, summary, evidence FROM finding_retests WHERE id=$1`, r.ID).
				Scan(&status, &verdict, &summary, &evidence); err != nil {
				t.Fatal(err)
			}
			if status != terminal {
				t.Fatalf("status=%q want %q", status, terminal)
			}
			if verdict != "" || summary != "" || evidence != "" {
				t.Fatalf("staged verdict survived an interrupted run: verdict=%q summary=%q evidence=%q", verdict, summary, evidence)
			}
			// The finding must not have been moved to fixed by the interrupted run.
			f, err := d.GetFinding(fid)
			if err != nil {
				t.Fatal(err)
			}
			if f.Status == FindingFixed {
				t.Fatal("interrupted retest marked the finding as fixed")
			}
		})
	}
}

// TestRecoverFindingRetestsClearsStagedVerdict 覆盖同一缺陷的重启路径：
// RecoverFindingRetests 把 running 行收敛成 stopped 时也必须清掉暂存结论。
func TestRecoverFindingRetestsClearsStagedVerdict(t *testing.T) {
	d, fid := retestDB(t)
	if _, err := d.SetFindingStatus(fid, FindingInProgress); err != nil {
		t.Fatal(err)
	}
	r, c, _, err := d.CreateFindingRetest(t.Context(), fid, "check")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := d.StartFindingRetest(t.Context(), r.ID); err != nil {
		t.Fatal(err)
	}
	if err := d.RecordFindingRetestResult(t.Context(), c.ID, "fixed", "summary", "proof"); err != nil {
		t.Fatal(err)
	}
	if err := d.RecoverFindingRetests(); err != nil {
		t.Fatal(err)
	}
	var status, verdict string
	if err := d.QueryRow(`SELECT status, verdict FROM finding_retests WHERE id=$1`, r.ID).Scan(&status, &verdict); err != nil {
		t.Fatal(err)
	}
	if status != "stopped" || verdict != "" {
		t.Fatalf("status=%q verdict=%q want stopped/empty", status, verdict)
	}
}
