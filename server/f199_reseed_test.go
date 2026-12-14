package server

// F199 · 真因 A 的「为什么改代码不够」守卫。
//
// F199 的三处修复里有两处只是文本：record_fact 的 description，以及 worker 提示词里
// 「指纹」的归属。但它们都不是「改代码就生效」的：
//   · 工具描述走 SeedTool 的 ON CONFLICT DO NOTHING（首插入only）—— 存量库保留旧文案；
//   · worker 提示词走 SeedPromptIfEmpty（同样首插入only）—— 存量库保留旧版本。
//
// 实测（fork 测试库，修复完成但迁移尚未跑时）：
//   record_fact 描述仍含「包括指纹/枚举等【正向结论】」= true
//   worker 提示词仍含「endpoint / 指纹 / 凭据」   = true
// 也就是说光改代码，F195 的双宣称在生产上会原样保留 —— 这是本迁移存在的唯一理由。
//
// 本用例直接对着「已是旧文案」的库跑 reseedF199InsertAssetsRouting，断言它把两处都
// 刷新成代码默认，且幂等（第二次不追加版本）。

import (
	"strings"
	"testing"

	"github.com/Autumn-27/artex/agent"
	"github.com/Autumn-27/artex/db"
)

// f199PromptVersion 取某 agent 当前指向的提示词版本号。
func f199PromptVersion(t *testing.T, d *db.DB, agentID int64) int {
	t.Helper()
	var ver int
	if err := d.QueryRow(`SELECT p.version FROM agent_prompts p JOIN agents a ON a.current_prompt_id=p.id WHERE a.id=$1`, agentID).Scan(&ver); err != nil {
		t.Fatalf("读取提示词版本失败: %v", err)
	}
	return ver
}

// TestF199ReseedPropagatesRoutingFixToExistingDB 红/绿：无迁移时旧库永久停在旧文案；
// 迁移跑一次即变成代码默认。
func TestF199ReseedPropagatesRoutingFixToExistingDB(t *testing.T) {
	dsn, _, err := db.DSN()
	if err != nil {
		f169DBUnavailable(t, err)
	}
	d, err := db.Open(dsn)
	if err != nil {
		// R185: was a bare t.Skipf, so a refused connection skipped even under
		// ARTEX_REQUIRE_TEST_DB=1 (measured: exit 0). f169DBUnavailable applies the
		// package's F169 verdict — skip by default, FAIL in strict mode.
		f169DBUnavailable(t, err)
	}
	t.Cleanup(func() { d.Close() })

	m := &Manager{pg: d, tasks: map[string]*Task{}}
	s := &Server{m: m}

	w, err := d.GetAgentByKey("worker")
	if err != nil || w == nil {
		t.Skipf("worker agent 不存在（全新库尚未 seed）: %v", err)
	}
	// 记下原始提示词，用例结束恢复，避免污染共用测试库。
	origTmpl, err := d.CurrentPrompt(w.ID)
	if err != nil {
		t.Skipf("读当前 worker 提示词失败: %v", err)
	}
	origFlag, _, _ := d.GetSetting("f199_insert_assets_routing_v1")
	t.Cleanup(func() {
		if origTmpl != "" {
			_, _ = d.SavePrompt(w.ID, origTmpl, "f199 用例恢复", "test")
		}
		_ = d.SetSetting("f199_insert_assets_routing_v1", origFlag)
	})

	// —— 构造「存量库」状态：两处都写回 F199 之前的旧文案 ——
	oldDesc := "把探索【事实/结论】写入探索图，连到产生它的意图（intent_id）。用于记录探索结果——包括指纹/枚举等【正向结论】，和'端口关闭'等【否定结论】。"
	if err := d.RefreshToolDefaults("record_fact", oldDesc, nil); err != nil {
		t.Fatalf("构造旧 record_fact 描述失败: %v", err)
	}
	oldTmpl := "旧版 worker 提示词：- 新资产 → insert_assets：子域 / service / endpoint / 指纹 / 凭据 等一切资产【本身】。"
	if _, err := d.SavePrompt(w.ID, oldTmpl, "f199 用例构造旧文案", "test"); err != nil {
		t.Fatalf("构造旧 worker 提示词失败: %v", err)
	}
	// 清掉守卫 flag，让迁移这次真的跑。
	_ = d.SetSetting("f199_insert_assets_routing_v1", "false")

	// —— 红：迁移前确认仍是旧文案（这就是「只改代码不生效」的证据）——
	var preDesc string
	if err := d.QueryRow(`SELECT description FROM tools WHERE key='record_fact'`).Scan(&preDesc); err != nil {
		t.Fatalf("读 record_fact 描述失败: %v", err)
	}
	preTmpl, _ := d.CurrentPrompt(w.ID)
	if !strings.Contains(preDesc, "包括指纹/枚举等") {
		t.Fatalf("红态构造失败：record_fact 描述应含旧的双宣称文案，实际: %q", preDesc)
	}
	if !strings.Contains(preTmpl, "endpoint / 指纹 / 凭据") {
		t.Fatalf("红态构造失败：worker 提示词应含旧的裸「指纹」列举，实际: %q", preTmpl)
	}
	t.Logf("F199 红：迁移前库中两处仍是旧文案（代码已改但存量库收不到，这正是需要迁移的原因）")

	// —— 跑迁移 ——
	s.reseedF199InsertAssetsRouting()

	// —— 绿之一：工具描述已刷新 ——
	var newDesc string
	if err := d.QueryRow(`SELECT description FROM tools WHERE key='record_fact'`).Scan(&newDesc); err != nil {
		t.Fatalf("读回 record_fact 描述失败: %v", err)
	}
	if strings.Contains(newDesc, "包括指纹/枚举等") {
		t.Error("迁移后 record_fact 描述仍是旧的「包括指纹/枚举等」—— 迁移没生效")
	}
	if !strings.Contains(newDesc, "insert_assets") {
		t.Errorf("迁移后的 record_fact 描述应指向 insert_assets，实际: %q", newDesc)
	}

	// —— 绿之二：worker 提示词已刷新成代码默认 ——
	cur, err := d.CurrentPrompt(w.ID)
	if err != nil {
		t.Fatalf("读回 worker 提示词失败: %v", err)
	}
	if !strings.Contains(cur, "指纹（具体技术栈、组件名+版本）") {
		t.Error("迁移后 worker 提示词未含 F199 的指纹限定语 —— 迁移没生效")
	}
	if strings.Contains(cur, "endpoint / 指纹 / 凭据") {
		t.Error("迁移后 worker 提示词仍含旧的裸「指纹」列举")
	}
	if cur != agent.BuiltinPromptSeeds()["worker"] {
		t.Error("迁移后 worker 提示词应逐字等于代码默认")
	}

	// —— 幂等：第二次跑不追加新版本 ——
	verBefore := f199PromptVersion(t, d, w.ID)
	s.reseedF199InsertAssetsRouting()
	verAfter := f199PromptVersion(t, d, w.ID)
	if verBefore != verAfter {
		t.Errorf("迁移应幂等（flag 守卫），实际版本 %d → %d", verBefore, verAfter)
	}
	t.Logf("F199 绿：存量库两处文案已被迁移刷新（worker 版本 %d），幂等复跑未追加版本", verAfter)
}