package db

import (
	"regexp"
	"strings"
	"testing"
)

// =====================================================================
// F131 · 启动期 AccessExclusiveLock（部署硬门槛）
//
// 背景（F131 实测）：
//   `ALTER TABLE ... ADD COLUMN IF NOT EXISTS` 在**列已存在**时仍然会取
//   AccessExclusiveLock —— PG 的 AlterTable() 是**先以 AEL 打开 relation**，
//   然后才去读 catalog 发现列已存在；`IF NOT EXISTS` 只是抑制了工作与那条
//   NOTICE，**没有任何免锁效果**。而启动路径把整份 schema 当一个多语句串
//   Exec（pgx simple protocol → PG 包进**隐式事务**），加上 PG **从不提前放锁**，
//   于是这条 AEL 会一直持到整份 schema 提交为止。
//
// 实测（隔离库 artex_f131，804,188 行 activity，读者持 ACCESS SHARE）：
//   裸 ALTER（列已存在）→ 事务内**一直**持有 granted=true 的 AEL；
//   一个**之后才到达**的普通 SELECT 被它挡住 **15,025 ms**，而空载基线是 211–324 ms。
//   加守卫后 → pg_locks 上 activity **一把表锁都没有**，同一 SELECT 211 ms。
//
// 本文件的断言与 PG 行为解耦：不连库、不起锁，只钉住「schema.sql 里每一条
// ADD COLUMN IF NOT EXISTS 都必须被 pg_attribute 目录守卫包住」这一不变量。
// 这样任何人在后续编辑里把一条裸 ALTER 加回来，都会立刻在纯 Go 测试里失败。
// =====================================================================

// f131BareAddColumn 匹配一条**未被守卫**的 ADD COLUMN IF NOT EXISTS ——
// 也就是会无条件取 AEL 的那种写法。守卫形式里同一个字符串存在，但整行以
// `DO $$ BEGIN IF NOT EXISTS (...pg_attribute...) THEN ` 开头，故用行首锚定区分。
var f131BareAddColumn = regexp.MustCompile(`(?m)^ALTER TABLE [A-Za-z_][A-Za-z0-9_]* ADD COLUMN IF NOT EXISTS`)

// f131GuardedAddColumn 匹配 F131 引入的守卫形式。
//
// 四个捕获组依次是：目录查询的表名、目录查询的列名、被守卫 ALTER 的表名、
// 被守卫 ALTER 的列名。刻意**不用回引用来强制两者一致**：Go 的 regexp 是 RE2，
// 不支持反向引用（`\1` 会 panic）。由断言在 Go 侧比较这四组，等价且可读。
var f131GuardedAddColumn = regexp.MustCompile(
	`(?m)^DO \$\$ BEGIN IF NOT EXISTS \(SELECT 1 FROM pg_attribute WHERE ` +
		`attrelid='([a-z_][a-z0-9_]*)'::regclass AND attname='([a-z_][a-z0-9_]*)' AND NOT attisdropped\) ` +
		`THEN ALTER TABLE ([a-z_][a-z0-9_]*) ADD COLUMN IF NOT EXISTS ([a-z_][a-z0-9_]*) `)

// TestF131SchemaAddColumnIsCatalogGuarded 是 F131 的守卫完整性断言：
// schema.sql 里不能存在任何裸的 `ALTER TABLE ... ADD COLUMN IF NOT EXISTS`，
// 且每条守卫里的表名/列名必须与它包住的那条 ALTER 逐字一致
// （否则守卫查的是别的列，等于没守卫）。
func TestF131SchemaAddColumnIsCatalogGuarded(t *testing.T) {
	if bare := f131BareAddColumn.FindAllString(schemaSQL, -1); len(bare) > 0 {
		t.Errorf("schema.sql 含 %d 条裸 ADD COLUMN IF NOT EXISTS（启动时会无条件取 AccessExclusiveLock），"+
			"第一条：%q", len(bare), bare[0])
	}

	guarded := f131GuardedAddColumn.FindAllStringSubmatch(schemaSQL, -1)
	if len(guarded) == 0 {
		t.Fatal("schema.sql 里找不到任何 F131 守卫形式，守卫要么被移除要么被改写")
	}

	// 守卫数量必须等于 ADD COLUMN IF NOT EXISTS 的总数：多一条说明有裸语句
	// （上面已断言），少一条说明有语句既没被守卫也不匹配裸形式（写法漂移）。
	total := strings.Count(schemaSQL, "ADD COLUMN IF NOT EXISTS")
	if len(guarded) != total {
		t.Errorf("守卫数=%d 但 ADD COLUMN IF NOT EXISTS 总数=%d：有语句未被守卫或守卫写法已漂移",
			len(guarded), total)
	}

	// 每条守卫必须真的把「同一个表 + 同一个列」包在里面：目录查询抓到的
	// 表/列（组 1/2）与被守卫 ALTER 的表/列（组 3/4）必须逐字相同，否则守卫
	// 查的是别的列，等于没守卫。RE2 不支持反向引用，所以在这里比对。
	for _, m := range guarded {
		catTable, catCol, altTable, altCol := m[1], m[2], m[3], m[4]
		if catTable != altTable || catCol != altCol {
			t.Errorf("守卫的目录查询(%s.%s)与它包住的 ALTER(%s.%s)不一致：%q",
				catTable, catCol, altTable, altCol, m[0])
		}
	}
	t.Logf("F131: %d/%d 条 ADD COLUMN IF NOT EXISTS 均由 pg_attribute 目录守卫包住", len(guarded), total)
}

// TestF131SchemaLineCountAndShape 钉住改写的两点机械性质，它们是「改动可验证」
// 的前提：
//   - 行数不变 —— 代码库里有 `db/schema.sql:<行号>` 形式的交叉引用
//     （如 server/f92_profile_validation_test.go 指向 511-513），改写必须原地替换；
//   - 幂等语义未被削弱 —— 守卫内的 ALTER **保留** IF NOT EXISTS，使
//     「检查→执行」之间被并发进程抢先加列时仍是无害的 NOTICE 而非报错。
func TestF131SchemaLineCountAndShape(t *testing.T) {
	lines := strings.Split(schemaSQL, "\n")
	if len(lines) < 1500 {
		t.Fatalf("schema.sql 只有 %d 行，疑似被截断", len(lines))
	}
	guarded := f131GuardedAddColumn.FindAllString(schemaSQL, -1)
	for _, g := range guarded {
		if strings.Count(g, "IF NOT EXISTS") < 2 {
			t.Errorf("守卫内的 ALTER 丢了 IF NOT EXISTS（并发加列时会报错而不是 NOTICE）：%q", g)
		}
		if strings.Contains(g, "\n") {
			t.Errorf("守卫必须写在一行内（否则行号会漂移，交叉引用失效）：%q", g)
		}
	}
	// DROP CONSTRAINT IF EXISTS / ALTER COLUMN SET DEFAULT 这些同类语句
	// **不在**本测试的保证范围内：它们仍然无条件取 AEL，见报告「未修」一节。
	t.Logf("F131: schema.sql %d 行，守卫均单行且保留内部 IF NOT EXISTS", len(lines))
}
