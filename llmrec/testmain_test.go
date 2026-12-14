package llmrec

import (
	"fmt"
	"os"
	"strings"
	"testing"

	"github.com/Autumn-27/artex/db"
)

// TestMain 存在的唯一理由是【表的次序】[R45/R54]。
//
// llm_usage 不在 db/schema.sql 里，而是由 db.EnsureLLMUsageTable() 在服务启动时
// 惰性建（server/manager.go:373）——这是有意的设计：用量台账属于可选功能，不该
// 让 schema.sql 承担它。代价是：本包是唯一【直接】依赖 llm_usage 的测试包，
// 于是"在一张全新库上第一个跑 llmrec"时表还不存在，三条测试全部报
// `relation "llm_usage" does not exist (SQLSTATE 42P01)`（R45/R54 各自实测到）。
// 失败与并发无关，纯粹取决于包的执行次序——`./db/` 先跑过（db/task_archives_test.go
// 等也会调 EnsureLLMUsageTable）就绿，先跑 llmrec 就红。
//
// 修法：套件启动时自己把表建出来（R54 的首选建议），而不是让测试 Skip。
// Skip 会把"全新库第一个跑"变成静默零覆盖——那正是本缺陷藏了这么久的原因；
// 把语句复制一份到测试里则会在 llm_usage 的 DDL 改动后悄悄漂移（db.llmUsageSchema
// 未导出）。调生产代码里同一个幂等函数，语义与顺序都与服务启动完全一致。
//
// 不拿跨包套件锁（7337741002）：本包没有别的包那样的跨表 DELETE 净化，
// 建表本身是幂等的，而加锁只会让"单跑本包"也要排队等兄弟包。
func TestMain(m *testing.M) {
	// 与 db/agent/server/evidence 四包一致：只用 ARTEX_PG_DSN，不看 config.json。
	// 落到 config.json 的回退链会把测试指向生产库（database.dbname=artex），
	// 在那边建表等于动生产库——铁律禁止。
	if dsn := os.Getenv("ARTEX_PG_DSN"); dsn != "" {
		ensureLLMUsageTableOrExit(dsn)
	}
	code := m.Run()
	// R95: a run that skipped the DSN-gated PG tests must not look like full
	// coverage. F108 does the same for db/agent/server; this package had no
	// counter of its own, so `go test ./llmrec/` printed a bare "ok".
	if n := f26SkipCounter.Load(); n > 0 {
		fmt.Printf("\n[llmrec tests] %d PostgreSQL tests SKIPPED (ARTEX_PG_DSN unset) — this run proves nothing about their behaviour\n", n)
		if v := os.Getenv("ARTEX_REQUIRE_TEST_DB"); v == "1" || strings.EqualFold(v, "true") {
			fmt.Fprintf(os.Stderr, "[llmrec tests] ARTEX_REQUIRE_TEST_DB is set → FAILING instead of skipping silently\n")
			code = 1
		}
	}
	os.Exit(code)
}

// ensureLLMUsageTableOrExit 在新库上补建 llm_usage。三种"没建成"都不该让整个包
// 静默变绿，但处理方式不同：
//   - 连不上 PG：打印一行，放行。此时各用例自己的 db.Open 也会失败并 Skip，
//     与本包原来的行为一致（沿用 db/agent/server TestMain 的既有取向）。
//   - 连上了但建表失败：os.Exit(1)。这就是本次要修的 42P01，藏在 Skip 后面
//     只会重演同一个坑。
func ensureLLMUsageTableOrExit(dsn string) {
	pg, err := db.Open(dsn)
	if err != nil {
		fmt.Fprintf(os.Stderr, "[llmrec tests] postgres unavailable — DB tests will SKIP (%v)\n", err)
		return
	}
	defer pg.Close()
	if err := pg.EnsureLLMUsageTable(); err != nil {
		fmt.Fprintf(os.Stderr, "[llmrec tests] EnsureLLMUsageTable failed — refusing to run green against a missing llm_usage: %v\n", err)
		os.Exit(1)
	}
}
