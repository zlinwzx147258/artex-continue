package db

import (
	"context"
	"testing"
	"time"

	"github.com/Autumn-27/artex/notify"
)

// F39 / OCR 缺陷 114：到期判定必须与实际领取条件同口径。
//
// DigestBatchDue 原先只看 state 和 created_at，不看 next_attempt_at，于是处于
// 重试退避期、或租约（sending）尚未到期的投递也会满足「最老的一条够老了」，
// 渠道被判定为到期；但 ClaimDigestBatch 带 next_attempt_at <= now() 条件，会
// 返回空。结果：整个退避窗口内每个 tick 都白跑一遍，汇总消息被静默推迟。
func TestDigestBatchDueHonoursRetryBackoff(t *testing.T) {
	d := notifyTestDB(t)
	ctx := context.Background()
	ch := newTestChannel(t, d, notify.KindDingTalk, NotifyModeDigest, `{}`)
	for i := 0; i < 2; i++ {
		addTestEvent(t, d, notify.EventFindingCreated, int64(7100+i), notify.Snapshot{Severity: "high"})
	}
	if _, _, err := d.FanOutPendingEvents(ctx, 100); err != nil {
		t.Fatal(err)
	}
	// 把两条投递都推老，使「年龄」条件必然满足；差别只在 next_attempt_at。
	if _, err := d.Exec(`UPDATE notification_deliveries
SET created_at = now() - interval '40 minutes', next_attempt_at = now() - interval '40 minutes'
WHERE channel_id=$1`, ch.ID); err != nil {
		t.Fatal(err)
	}
	due, err := d.DigestBatchDue(ctx, ch.ID, 30*time.Minute)
	if err != nil {
		t.Fatalf("判断批次到期失败: %v", err)
	}
	if !due {
		t.Fatal("退避已到期、且批次已攒够周期时应判定为到期")
	}

	// 进入退避期（模拟一次发送失败后的 RescheduleDeliveries）：只把全部行的
	// next_attempt_at 推到未来，created_at 保持不变。
	if _, err := d.Exec(`UPDATE notification_deliveries
SET state=$2, next_attempt_at = now() + interval '30 minutes'
WHERE channel_id=$1`, ch.ID, NotifyStatePending); err != nil {
		t.Fatal(err)
	}
	due, err = d.DigestBatchDue(ctx, ch.ID, 30*time.Minute)
	if err != nil {
		t.Fatalf("判断批次到期失败: %v", err)
	}
	if due {
		t.Fatal("退避期内不应判定为到期（否则每个 tick 都会空领一次）")
	}
	// 与领取条件必须一致：判定为未到期时，领取同样应当什么都不返回。
	claimed, err := d.ClaimDigestBatch(ctx, ch.ID, MaxDigestBatchSize, time.Minute)
	if err != nil {
		t.Fatalf("领取汇总批次失败: %v", err)
	}
	if len(claimed) != 0 {
		t.Fatalf("退避期内不应领取到投递，得到 %d 条", len(claimed))
	}
}

// F39 / OCR 缺陷 115：分段续发回队时必须清掉 batch_id。
//
// DeferDeliveries 把「本条汇总消息装不下、留到下一批」的投递退回 pending，但
// 没有清 batch_id。ClaimDigestBatch 用 COALESCE(batch_id, $1) 保留原批次号，
// 于是这些行会一直挂在一个**已经投递完成**的批次号下，投递历史里与它们从未
// 参与过的消息分到同一组。
func TestDeferDeliveriesClearsBatchID(t *testing.T) {
	d := notifyTestDB(t)
	ctx := context.Background()
	ch := newTestChannel(t, d, notify.KindDingTalk, NotifyModeDigest, `{}`)
	for i := 0; i < 4; i++ {
		addTestEvent(t, d, notify.EventFindingCreated, int64(7200+i), notify.Snapshot{Severity: "high"})
	}
	if _, _, err := d.FanOutPendingEvents(ctx, 100); err != nil {
		t.Fatal(err)
	}
	if _, err := d.Exec(`UPDATE notification_deliveries SET next_attempt_at = now() - interval '1 minute' WHERE channel_id=$1`, ch.ID); err != nil {
		t.Fatal(err)
	}
	claimed, err := d.ClaimDigestBatch(ctx, ch.ID, MaxDigestBatchSize, time.Minute)
	if err != nil {
		t.Fatal(err)
	}
	if len(claimed) != 4 {
		t.Fatalf("应一次领走 4 条，得到 %d 条", len(claimed))
	}
	// 模拟渠道只装下前 2 条：后 2 条回队续发。
	if err := d.MarkDeliveriesSent(ctx, []int64{claimed[0].ID, claimed[1].ID}); err != nil {
		t.Fatal(err)
	}
	if err := d.DeferDeliveries(ctx, []int64{claimed[2].ID, claimed[3].ID}, "分段续发"); err != nil {
		t.Fatal(err)
	}
	var stale int
	if err := d.QueryRow(`SELECT COUNT(*) FROM notification_deliveries
WHERE id = ANY($1::bigint[]) AND batch_id IS NOT NULL`, []int64{claimed[2].ID, claimed[3].ID}).Scan(&stale); err != nil {
		t.Fatal(err)
	}
	if stale != 0 {
		t.Fatalf("回队续发的投递应清空 batch_id，仍有 %d 条保留旧批次号", stale)
	}
}
