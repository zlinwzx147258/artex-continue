package server

import (
	"fmt"
	"os"
	"testing"

	"github.com/Autumn-27/artex/db"
)

// f99OpenDB returns a *db.DB bound to the shared test database, or nil when the
// environment supplies no usable one.
//
// This is the helper server/f99_health_persist_test.go was left without: the file
// called f99OpenDB but the definition never made it to disk, so the whole package
// failed to build (`vet: undefined: f99OpenDB`) and none of the F99 breaker-state
// assertions could run. A test that cannot compile proves nothing, which is the
// same class of failure as the silent write loss it was written to catch.
//
// Why it returns nil instead of calling t.Skip directly:
//
//   - The two callers already read `if pg == nil { return }`. Keeping the decision
//     in one place means "no database" is handled identically in both, and the
//     reason is reported once, here.
//   - t.Skip inside a helper still skips on behalf of the calling test, but the
//     callers are written against the nil contract; honouring it keeps the
//     existing bodies unchanged.
//
// Lookup goes through db.DSN() rather than os.Getenv so this matches every other
// DB-backed test in the package (db.DSN is exactly `config.PostgresDSN()`, whose
// fallback chain is ARTEX_PG_DSN → config.json). Reading only the env var would
// silently skip in a checkout that is configured through config.json.
//
// The production guard is mandatory, not defensive: db.DSN()'s fallback reaches
// config.json, and the production directory holds one with dbname=artex. Both F99
// callers *close* the handle and one of them INSERTs a profile row, so connecting
// to the wrong database here would be a real write to production. f52IsProductionDSN
// is the same check TestMain and the F74/F85 cleanups use; the rule "never touch
// the production library" must not depend on this file's author having remembered
// to check.
//
// The handle is NOT registered with t.Cleanup here. The callers own its lifetime
// on purpose: TestF99HealthRegistryRealFailureBecomesVisible has to Close() it
// mid-test to simulate an unavailable database, and a cleanup that also closed it
// would turn the second Close into a no-op at best and hide the intent at worst.
// TestF99HealthRegistryHealthyDBReportsNoLoss registers its own cleanup.
func f99OpenDB(t *testing.T) *db.DB {
	t.Helper()

	dsn, source, err := db.DSN()
	if err != nil {
		t.Logf("F99: 无数据库配置（%v）— 跳过需要真实库的熔断落库用例", err)
		return nil
	}
	if f52IsProductionDSN(dsn) {
		// Louder than t.Logf: a DSN pointing at artex here is a configuration
		// accident worth seeing, even though the correct outcome is to skip.
		fmt.Fprintf(os.Stderr,
			"[F99] DSN 指向生产库 artex (source=%s) — 跳过熔断落库用例，绝不连接\n", source)
		return nil
	}

	pg, err := db.Open(dsn)
	if err != nil {
		t.Logf("F99: 打开测试库失败（%v）— 跳过需要真实库的熔断落库用例", err)
		return nil
	}
	return pg
}
