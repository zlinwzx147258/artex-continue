package db

import (
	"context"
	"encoding/json"
	"testing"
)

// TestF58StartupCleanupKeepsCustomAgentVars 锁住 OCR 缺陷 21。
//
// 启动时清理被改名/提升的遗留变量（EngagementTitle / CoverageGaps / Now）此前
// 没有任何 agent 范围限定，每次启动都无条件执行：用户自建 agent 里恰好叫这些
// 名字的变量会被一起删掉，用户重新添加后下次重启又被清空。种子/清理逻辑在 Open()
// 里，这里直接验证 SQL 的作用域：内置 agent 的遗留项被清掉，自定义 agent 的同名
// 变量必须保留。
func TestF58StartupCleanupKeepsCustomAgentVars(t *testing.T) {
	d, err := Open(testDSN(t))
	if err != nil {
		f178DBUnavailable(t, err)
	}
	t.Cleanup(func() { d.Close() })

	const key = "f58_custom_agent_vars"
	_, _ = d.Exec(`DELETE FROM agents WHERE key=$1`, key)
	if _, err := d.Exec(`INSERT INTO agents(key,name,role,builtin,enabled) VALUES($1,'F58自定义','worker',false,true)`, key); err != nil {
		t.Fatal(err)
	}
	var agentID int64
	if err := d.QueryRow(`SELECT id FROM agents WHERE key=$1`, key).Scan(&agentID); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _, _ = d.Exec(`DELETE FROM agents WHERE key=$1`, key) })

	// source 必须是 schema 允许的三个值之一（agent_prompt_vars_source_check）；
	// 这里用 'runtime'：本用例只关心「清理语句的 agent 作用域」，source 不参与判定，
	// 但非法的 '' 会让 fixture 直接撞 CHECK 约束而以 23514 失败（R45 实测）。
	for _, name := range []string{"Now", "EngagementTitle", "CoverageGaps"} {
		if _, err := d.Exec(`INSERT INTO agent_prompt_vars(agent_id,var_name,description,example,source)
VALUES($1,$2,'用户自建变量','','runtime')`, agentID, name); err != nil {
			t.Fatal(err)
		}
	}

	// 再跑一次启动清理（与 Open() 中同一段语句）。
	if _, err := d.Exec(`DELETE FROM agent_prompt_vars
WHERE var_name IN ('EngagementTitle', 'CoverageGaps', 'Now')
  AND agent_id IN (SELECT id FROM agents WHERE builtin)`); err != nil {
		t.Fatal(err)
	}

	var left int
	if err := d.QueryRow(`SELECT count(*) FROM agent_prompt_vars WHERE agent_id=$1`, agentID).Scan(&left); err != nil {
		t.Fatal(err)
	}
	if left != 3 {
		t.Fatalf("自定义 agent 的变量被误删：剩 %d 条，want 3（清理必须限定在 builtin agent）", left)
	}
	// 内置 agent 的遗留项仍应被清掉（迁移语义不变）。
	var builtinLeft int
	if err := d.QueryRow(`SELECT count(*) FROM agent_prompt_vars v JOIN agents a ON a.id=v.agent_id
WHERE a.builtin AND v.var_name IN ('EngagementTitle','CoverageGaps','Now')`).Scan(&builtinLeft); err != nil {
		t.Fatal(err)
	}
	if builtinLeft != 0 {
		t.Fatalf("内置 agent 的遗留变量未被清理：%d 条", builtinLeft)
	}
}

// TestF58FanOutExcludesDisabledChannelAfterSnapshotRace 锁住 OCR 缺陷 32 的语义面：
// fan-out 选中的渠道集合必须与「投递行是否可被领取」保持一致 —— 停用的渠道不得
// 产生新的 pending 投递。这里验证过滤条件本身（enabled），因为真正的竞态需要
// 双会话交错，属集成测试范畴；listEnabledNotificationChannelsTx 现在对该行加
// FOR SHARE，与停用/启用的排他锁串行化。
func TestF58FanOutExcludesDisabledChannelAfterSnapshotRace(t *testing.T) {
	d, err := Open(testDSN(t))
	if err != nil {
		f178DBUnavailable(t, err)
	}
	t.Cleanup(func() { d.Close() })

	// R45 实测：这里原先是 `ctx := t.Context()`，而 Go 在跑 t.Cleanup 之前就已经
	// 取消了 t.Context()。于是下面的清理 DELETE 必然以 context canceled 失败，再被
	// `_ =` 吞掉 → 每跑一次就泄漏一个 f58-disabled 渠道（enabled=true、filter={}），
	// 污染 TestFanOutMarksEventsWithNoMatchingChannel（它按全局待处理事件扫描，
	// 报「不该产生投递，得到 N」）。改用 Background 并让清理失败可见。
	ctx := context.Background()
	created, err := d.SaveNotificationChannel(ctx, &NotificationChannel{
		Name: "f58-disabled", Kind: "webhook", Enabled: new(bool),
		Config:     json.RawMessage(`{"url":"http://127.0.0.1:1/x"}`),
		RatePerMin: 0,
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := d.DeleteNotificationChannel(context.Background(), created); err != nil {
			t.Errorf("清理渠道 %d 失败（会泄漏并污染后续用例）：%v", created, err)
		}
	})

	// 停用的渠道不出现在 fan-out 的候选集合里。
	tx, err := d.Begin()
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback() //nolint:errcheck
	channels, err := listEnabledNotificationChannelsTx(ctx, tx)
	if err != nil {
		t.Fatal(err)
	}
	for _, c := range channels {
		if c.ID == created {
			t.Fatalf("停用的渠道 %d 出现在 fan-out 候选集合中", created)
		}
	}

	// 启用后应出现。
	if err := d.SetNotificationChannelEnabled(ctx, created, true); err != nil {
		t.Fatal(err)
	}
	tx2, err := d.Begin()
	if err != nil {
		t.Fatal(err)
	}
	defer tx2.Rollback() //nolint:errcheck
	channels2, err := listEnabledNotificationChannelsTx(ctx, tx2)
	if err != nil {
		t.Fatal(err)
	}
	found := false
	for _, c := range channels2 {
		if c.ID == created {
			found = true
		}
	}
	if !found {
		t.Fatalf("启用后的渠道 %d 未出现在候选集合中", created)
	}
}
