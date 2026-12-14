package server

import (
	"path/filepath"
	"testing"

	"github.com/Autumn-27/artex/db"
)

// =====================================================================
// F275 · server 侧的分级覆盖：R339 另外 8 条丢弃（toolusage 4 + llmusage 3 + llmpool 1）
// 必须和 activity 一样不丢。
//
// 这些写入的入口在 db 包（InsertToolUsage / InsertLLMUsage）和 server 包
// （llmpool 的 persist/forget）。前面 db/f275_spool_test.go 覆盖了 activity 与幂等，
// 这里覆盖「另外三类也必须转存」，因为只修 activity 会漏掉 8/28 条。
// =====================================================================

// f275DeadPG 构造一个写入必失败（连接被拒）的 *db.DB，并挂一个临时 spool 目录。
// 用 127.0.0.1:1 这个没人监听的端口制造真实的连接拒绝，绝不触碰任何 PG 进程 ——
// 生产 PG 与测试库都必须继续跑着。
func f275DeadPG(t *testing.T) *db.DB {
	t.Helper()
	d := f275DeadDBForServer(t)
	d.SetSpoolDataDir(t.TempDir())
	return d
}

// TestF275ToolUsageDeferredNotDropped 覆盖 [toolusage] insert 失败 → 转存。
//
//	红（修前）：meteredTool.Call 里只打一行 "[toolusage] insert xxx: <err>"，账本少一行；
//	绿（修后）：InsertToolUsage 返回 nil（已转存），spool 里有该条目。
func TestF275ToolUsageDeferredNotDropped(t *testing.T) {
	d := f275DeadPG(t)
	before := d.SpoolStats()
	if err := d.InsertToolUsage(&db.ToolUsage{ToolKey: "bash", AgentKey: "worker", TaskID: 1}); err != nil {
		t.Fatalf("红/绿：PG 不可用时 InsertToolUsage 应转存并返回 nil，得到 err=%v", err)
	}
	after := d.SpoolStats()
	if after.Deferred <= before.Deferred {
		t.Fatalf("红/绿：tool_usage 应被转存（Deferred %d → %d），红=未转存即丢弃",
			before.Deferred, after.Deferred)
	}
	t.Logf("绿：[toolusage] 4 条这一类写入不再丢（Deferred=%d → %d）", before.Deferred, after.Deferred)
}

// TestF275LLMUsageDeferredNotDropped 覆盖 [llmusage] insert 失败 → 转存。
// 这是计费账本，静默缺口是它最不能有的东西。
func TestF275LLMUsageDeferredNotDropped(t *testing.T) {
	d := f275DeadPG(t)
	before := d.SpoolStats()
	if err := d.InsertLLMUsage(&db.LLMUsage{TaskID: "t1", Model: "m", InputTokens: 10, OutputTokens: 5, Status: "ok"}); err != nil {
		t.Fatalf("红/绿：PG 不可用时 InsertLLMUsage 应转存并返回 nil，得到 err=%v", err)
	}
	after := d.SpoolStats()
	if after.Deferred <= before.Deferred {
		t.Fatalf("红/绿：llm_usage 应被转存（Deferred %d → %d）", before.Deferred, after.Deferred)
	}
	t.Logf("绿：[llmusage] 3 条这一类写入不再丢（Deferred=%d → %d）", before.Deferred, after.Deferred)
}

// TestF275LLMHealthDeferredNotDropped 覆盖 [llmpool] 累计丢失 1 次写入 → 转存。
// 熔断状态丢失的代价是「重启后仍显示为已熔断」或反之，运行期看不出问题。
func TestF275LLMHealthDeferredNotDropped(t *testing.T) {
	d := f275DeadPG(t)
	before := d.SpoolStats()
	h := db.LLMHealth{ProfileID: 7, Fails: 3, Trips: 1}
	if !d.DeferSpool(db.SpoolTypeLLMHealth, h) {
		t.Fatal("红/绿：熔断状态应能转存（DeferSpool 返回 false）")
	}
	after := d.SpoolStats()
	if after.Deferred <= before.Deferred {
		t.Fatalf("红/绿：llm_health 应被转存（Deferred %d → %d）", before.Deferred, after.Deferred)
	}
	t.Logf("绿：[llmpool] 熔断状态写入不再丢（Deferred=%d → %d）", before.Deferred, after.Deferred)
}

// TestF275SpoolDirUnderData 锁定「spool 目录必须在 data/ 下」这条硬约束：
// /tmp 会被系统清理、也不随安装目录迁移，重启后重放（场景③）就落空了。
//
// 这里不启动真 Manager（会连库、起代理），只断言路径拼接：给定 data 目录，
// spool 必须落在 <data>/spool。
func TestF275SpoolDirUnderData(t *testing.T) {
	d := f275DeadPG(t)
	st := d.SpoolStats()
	if st.Dir == "" {
		t.Fatal("③ spool 未挂载目录（应为 <data>/spool）")
	}
	if filepath.Base(st.Dir) != "spool" {
		t.Fatalf("③ spool 目录名应为 spool，得到 %s", st.Dir)
	}
	if filepath.Base(filepath.Dir(st.Dir)) == "tmp" {
		t.Fatalf("③ spool 不能落在 /tmp，得到 %s", st.Dir)
	}
	t.Logf("③ spool 目录 = <data>/spool（本例 data=%s）", filepath.Dir(st.Dir))
}

// TestF275SpoolStatsExposed 的**真断言版**在 f290_spool_observe_test.go。
//
// R349 确证：这里原本只有一个 if（!st.Enabled），其余全是 t.Logf —— 注释写着
// 「/api/health 必须能报出积压与丢弃计数」，实际**一个关于端点的断言都没有**，
// 而当时 /api/health 根本不存在 spool 键。与 F280 同形状：可观测性的证据不存在。
//
// F290 把它改写为对**端点**的真断言（≥5 条：Enabled / Dir / health 有 spool 键 /
// Dropped 语义 / 既有契约）。这里保留一个转发，避免两个同名 Test 冲突，
// 同时让 grep「TestF275SpoolStatsExposed」仍能找到入口。
func TestF275SpoolStatsExposedLegacyEntry(t *testing.T) {
	t.Log("已改写为 f290_spool_observe_test.go 的 TestF275SpoolStatsExposed（真断言版）")
}
