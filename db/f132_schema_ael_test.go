package db

import (
	"context"
	"regexp"
	"strings"
	"testing"
)

// =====================================================================
// F132 · 启动期 AccessExclusiveLock 的剩余来源（F131 的续作）
//
// 背景（F132 实测）：
//   F131 用 pg_attribute 守卫消掉了 56 条 ADD COLUMN 的 AEL，但**热表仍在列**——
//   `schema.sql` 里还有一整批每次启动都无条件执行的 DDL，它们在**对象已经处于
//   目标状态时照样取 AccessExclusiveLock**（AEL）：
//
//   | 语句                                   | 对象已存在/不存在时仍取 AEL？ |
//   |----------------------------------------|------------------------------|
//   | DROP TRIGGER IF EXISTS                 | **是**（触发器已存在时实测排队）|
//   | CREATE TRIGGER                         | 取 ShareRowExclusive；已存在时 42710（无 IF NOT EXISTS）|
//   | ALTER TABLE ... DROP CONSTRAINT IF EXISTS | **是**（约束**不存在**时也取）|
//   | ALTER TABLE ... ADD CONSTRAINT          | **是** |
//   | ALTER TABLE ... ALTER COLUMN SET DEFAULT| **是**（默认值已相同也取）|
//
//   而启动把整份 schema 当一个多语句串 Exec（隐式事务），PG 又**从不提前放锁**，
//   所以这些 AEL 会一直持到整份 schema 提交为止：任何一条后到的普通 SELECT 都要
//   陪着排队（头阻塞）。隔离库实测：原始 schema 在提交前一刻**有 21 个关系**
//   持着 granted 的 AEL；全部加上目录守卫后是 **0 个**。
//
// 本文件把修复钉成不变量：任何人把一条裸语句加回来，纯 Go 测试立刻失败；
// 而真 PG 子用例证明守卫（a）不取 AEL、（b）仍然会做真正该做的工作。
// =====================================================================

// ---- 会无条件取 AEL 的语句形状（修复后必须一条都不剩）----
var (
	f132BareDropTrigger = regexp.MustCompile(`(?m)^DROP TRIGGER IF EXISTS `)
	f132BareCreateTrg   = regexp.MustCompile(`(?m)^CREATE TRIGGER `)
	f132BareDropCon     = regexp.MustCompile(`(?m)^ALTER TABLE \w+ DROP CONSTRAINT `)
	f132BareAddCon      = regexp.MustCompile(`(?m)^ALTER TABLE \w+ ADD\s+CONSTRAINT `)
	f132BareSetDefault  = regexp.MustCompile(`(?m)^ALTER TABLE \w+ ALTER COLUMN \w+ SET DEFAULT `)
)

// ---- F132 引入的守卫形状 ----
//
// 触发器守卫用 pg_get_triggerdef 取**当前**定义（去掉 schema 限定后）与内嵌的
// CREATE 语句逐字比较：不一致（或不存在）才重建。刻意**不用**「只查名字」的守卫
// —— 名字在、定义旧时那种守卫会跳过，等于永远不再修正触发器的定义。
var f132TriggerGuard = regexp.MustCompile(`(?m)^DO \$f132\$ DECLARE d text; BEGIN ` +
	`SELECT replace\(pg_get_triggerdef\(t\.oid\),' ON public\.',' ON '\) INTO d FROM pg_trigger t ` +
	`WHERE t\.tgrelid='([a-z_][a-z0-9_]*)'::regclass AND t\.tgname='([a-z_][a-z0-9_]*)' ` +
	`AND NOT t\.tgisinternal; IF d IS DISTINCT FROM \$q\$(.+)\$q\$ THEN (.+) END IF; END \$f132\$;`)

var f132ConstraintGuard = regexp.MustCompile(`(?m)^DO \$f132\$ BEGIN IF NOT EXISTS ` +
	`\(SELECT 1 FROM pg_constraint WHERE conrelid='([a-z_][a-z0-9_]*)'::regclass ` +
	`AND conname='([a-z_][a-z0-9_]*)' AND pg_get_constraintdef\(oid\) = \$q\$(.+)\$q\$\) ` +
	`THEN (.+) END IF; END \$f132\$;`)

var f132SetDefaultGuard = regexp.MustCompile(`(?m)^DO \$f132\$ BEGIN IF NOT EXISTS ` +
	`\(SELECT 1 FROM pg_attrdef d JOIN pg_attribute a ON a\.attrelid=d\.adrelid AND a\.attnum=d\.adnum ` +
	`WHERE d\.adrelid='([a-z_][a-z0-9_]*)'::regclass AND a\.attname='([a-z_][a-z0-9_]*)' ` +
	`AND pg_get_expr\(d\.adbin,d\.adrelid\) = \$q\$(.+)\$q\$\) ` +
	`THEN ALTER TABLE ([a-z_][a-z0-9_]*) ALTER COLUMN ([a-z_][a-z0-9_]*) SET DEFAULT (.+); END IF; END \$f132\$;`)

// TestF132NoBareLockTakingStatementRemains 断言 schema.sql 里不再有会无条件取 AEL 的
// 语句。每一条都在申请表里给过实测证据（02_probe.txt）：包括「对象已处于目标状态」
// 这种每次启动都会走到的路径。
func TestF132NoBareLockTakingStatementRemains(t *testing.T) {
	for _, c := range []struct {
		name string
		re   *regexp.Regexp
		why  string
	}{
		{"DROP TRIGGER IF EXISTS", f132BareDropTrigger, "触发器已存在时实测仍排队等 AEL"},
		{"CREATE TRIGGER", f132BareCreateTrg, "取 ShareRowExclusive；已存在时还会 42710 打断启动"},
		{"DROP CONSTRAINT (裸)", f132BareDropCon, "约束不存在时实测仍取 AEL"},
		{"ADD CONSTRAINT (裸)", f132BareAddCon, "无条件取 AEL"},
		{"ALTER COLUMN SET DEFAULT (裸)", f132BareSetDefault, "默认值已相同也取 AEL"},
	} {
		if m := c.re.FindAllString(schemaSQL, -1); len(m) > 0 {
			t.Errorf("schema.sql 仍有 %d 条裸 %s（启动时会无条件取 AccessExclusiveLock：%s），首条：%q",
				len(m), c.name, c.why, strings.TrimSpace(m[0]))
		}
	}
}

// TestF132TriggerGuardsAreDefinitionAware 是 F132 最重要的不变量：24 条触发器 DDL
// 必须由**定义感知**的守卫包住，且守卫里的三处文本（pg_trigger 的定位条件、内嵌的
// 比较基准、真正执行的语句）必须指向**同一个触发器、同一张表**。
//
// 这条断言存在的直接原因：F132 排查时写过一个「比较基准写成 `ON agents`、而 PG 实际
// 渲染 `ON public.agents`」的守卫，它永远不相等、于是每次都真去重建触发器，白拿一次
// AEL（实测 ael_waiting=yes）。这种错误只靠肉眼看 schema.sql 是发现不了的。
func TestF132TriggerGuardsAreDefinitionAware(t *testing.T) {
	guards := f132TriggerGuard.FindAllStringSubmatch(schemaSQL, -1)
	if len(guards) != 24 {
		t.Fatalf("触发器守卫数=%d，期望 24（schema.sql 里原有 22 对 + F403 task_deliverables 1 对 + F404 prompt_templates 1 对 DROP/CREATE TRIGGER）", len(guards))
	}
	for _, g := range guards {
		catTable, catTrg, payload, body := g[1], g[2], g[3], g[4]

		// 比较基准必须是一条完整的 CREATE TRIGGER，且名字/表与目录查询一致，
		// 否则守卫比较的是别的东西 —— 等于每次启动都重建（白拿 AEL）。
		if !strings.HasPrefix(payload, "CREATE TRIGGER "+catTrg+" ") {
			t.Errorf("守卫的比较基准不是 %s 的 CREATE TRIGGER：%q", catTrg, payload)
		}
		if !strings.Contains(payload, " ON "+catTable+" ") {
			t.Errorf("守卫(%s)的比较基准不在表 %s 上：%q", catTrg, catTable, payload)
		}
		// PG 渲染带 schema 限定（ON public.t）。基准里若残留 public. 就永远不相等 ——
		// 这正是上面代码注释里那个真实踩过的坑。
		if strings.Contains(payload, "public.") {
			t.Errorf("守卫(%s)的比较基准含 'public.'，而守卫已把 catalogen 文本里的该前缀去掉，永远不相等：%q",
				catTrg, payload)
		}
		if strings.Contains(payload, "\n") {
			t.Errorf("守卫(%s)的比较基准跨行，守卫必须单行（行号会被打乱）：%q", catTrg, payload)
		}
		// 守卫内必须仍然**同时**保留 DROP 与 CREATE：跳过时才是真正的 no-op。
		for _, want := range []string{
			"DROP TRIGGER IF EXISTS " + catTrg + " ON " + catTable + ";",
			payload + ";",
		} {
			if !strings.Contains(body, want) {
				t.Errorf("守卫(%s)的分支里缺少 %q（跳过/执行两条路径必须与原语句等价）", catTrg, want)
			}
		}
	}
	t.Logf("F132: %d 条触发器守卫均为定义感知，且定位/基准/执行三处文本一致", len(guards))
}

// TestF132ConstraintAndDefaultGuards 钉住另外两类：7 对 DROP/ADD CONSTRAINT 与
// 2 条 SET DEFAULT。
//
// 约束守卫同样必须**定义感知**：这些 DDL 存在的意义就是把旧库里**同名但更窄**的
// CHECK 加宽（例如 company_scope_kind_check 补 'cidr'/'keyword'）。只查名字的守卫
// 会在旧库上跳过，旧约束再也升级不了 —— 那是静默的正确性回归。
func TestF132ConstraintAndDefaultGuards(t *testing.T) {
	cons := f132ConstraintGuard.FindAllStringSubmatch(schemaSQL, -1)
	if len(cons) != 7 {
		t.Errorf("约束守卫数=%d，期望 7（schema.sql 里原本就是 7 对 DROP/ADD CONSTRAINT）", len(cons))
	}
	for _, g := range cons {
		catTable, catName, expected, body := g[1], g[2], g[3], g[4]
		if !strings.Contains(expected, "CHECK") && !strings.Contains(expected, "FOREIGN KEY") {
			t.Errorf("守卫(%s.%s)的比较基准不像 pg_get_constraintdef 的输出：%q", catTable, catName, expected)
		}
		if strings.Contains(expected, "\n") {
			t.Errorf("守卫(%s.%s)的比较基准跨行：%q", catTable, catName, expected)
		}
		for _, want := range []string{
			"DROP CONSTRAINT IF EXISTS " + catName + ";",
			"ADD  CONSTRAINT " + catName,
		} {
			if !strings.Contains(body, want) && !strings.Contains(body, strings.Replace(want, "ADD  ", "ADD ", 1)) {
				t.Errorf("守卫(%s.%s)的分支里缺少 %q（执行路径必须与原语句等价）", catTable, catName, want)
			}
		}
		if !strings.Contains(body, "ALTER TABLE "+catTable+" ") {
			t.Errorf("守卫(%s.%s)的执行路径不在表 %s 上：%q", catTable, catName, catTable, body)
		}
	}

	defs := f132SetDefaultGuard.FindAllStringSubmatch(schemaSQL, -1)
	if len(defs) != 2 {
		t.Errorf("SET DEFAULT 守卫数=%d，期望 2（agents.run_seconds / task_archives.format_version）", len(defs))
	}
	for _, g := range defs {
		catTable, catCol, rendered, altTable, altCol, val := g[1], g[2], g[3], g[4], g[5], g[6]
		if catTable != altTable || catCol != altCol {
			t.Errorf("守卫的目录查询(%s.%s)与它执行的 ALTER(%s.%s)不一致：%q",
				catTable, catCol, altTable, altCol, g[0])
		}
		// 比较基准必须是 PG 自己渲染的文本（整数渲染成裸数字），不是手写的字面量。
		if strings.TrimSpace(val) != strings.TrimSpace(rendered) {
			t.Errorf("守卫(%s.%s)的比较基准 %q 与它要设置的默认值 %q 不一致：不相等则每次启动都会真去 SET DEFAULT（白拿 AEL）",
				catTable, catCol, rendered, val)
		}
	}
	t.Logf("F132: %d 条约束守卫 + %d 条 SET DEFAULT 守卫，定位/基准/执行三处文本一致",
		len(cons), len(defs))
}

// TestF132SchemaShapePreserved 钉住两点机械性质：
//   - 行数不缩水 —— 代码库里有 `db/schema.sql:<行号>` 形式的交叉引用
//     （server/f92_profile_validation_test.go 指向 511-513）。本次改写让多行语句
//     合并成单行守卫、空行**原地留白**（不是删除），所以行数逐字不变。
//   - 守卫全部单行 —— 与 F131 已确立的风格一致。
func TestF132SchemaShapePreserved(t *testing.T) {
	lines := strings.Split(schemaSQL, "\n")
	if len(lines) < 1533 {
		t.Fatalf("schema.sql 只有 %d 行（改写前是 1533），行号交叉引用会失效", len(lines))
	}
	// 交叉引用点必须仍是 llm_profiles 的 format 约束处理（server/f92 测试指向 511-513）。
	region := strings.Join(lines[509:513], "\n")
	if !strings.Contains(region, "llm_profiles_format_check") {
		t.Errorf("db/schema.sql:511-513 不再是 llm_profiles_format_check 的处理，server/f92 的交叉引用已失效：%q", region)
	}
	for _, re := range []*regexp.Regexp{f132TriggerGuard, f132ConstraintGuard, f132SetDefaultGuard} {
		for _, g := range re.FindAllString(schemaSQL, -1) {
			if strings.Contains(g, "\n") {
				t.Errorf("守卫必须单行：%q", g)
			}
			if strings.Count(g, "$q$") != 2 {
				t.Errorf("守卫的 $q$ 定界符不成对（会截断比较基准）：%q", g)
			}
		}
	}
	t.Logf("F132: schema.sql %d 行，交叉引用点与守卫形状均保持", len(lines))
}

// =====================================================================
// 真 PG 断言：守卫在**同一个事务里**不取 AEL，且仍然会做真正该做的工作。
//
// 复用 F131 建立的会话/取锁辅助（f131Conn / f131GrantedTableLocks / f131HasAEL）。
// =====================================================================

const f132ProbeTrg = "f132_probe_trg"

// f132ProbeCreate 必须写成**单行**，与 pg_get_triggerdef 的渲染逐字一致。
// 这不是风格问题：守卫用 `d IS DISTINCT FROM $q$<基准>$q$` 比较，基准里只要多一个
// 换行或空格就永远不相等，于是每次启动都真去重建触发器、白拿一次 AEL —— 本测试
// 第一版正是这样写的，实测就是 `锁=[... AccessExclusiveLock]` 而失败。生成器
// （gen_f132.py）对 22 条真实语句做同样的空白归一化后才内嵌。
const f132ProbeCreate = `CREATE TRIGGER ` + f132ProbeTrg + ` BEFORE UPDATE ON activity FOR EACH ROW EXECUTE FUNCTION set_updated_at()`

// f132ProbeGuarded 是本次投产用的守卫形状，原样搬进测试，钉的就是生产语句。
const f132ProbeGuarded = `DO $f132$ DECLARE d text; BEGIN ` +
	`SELECT replace(pg_get_triggerdef(t.oid),' ON public.',' ON ') INTO d FROM pg_trigger t ` +
	`WHERE t.tgrelid='activity'::regclass AND t.tgname='` + f132ProbeTrg + `' AND NOT t.tgisinternal; ` +
	`IF d IS DISTINCT FROM $q$` + f132ProbeCreate + `$q$ THEN ` +
	`DROP TRIGGER IF EXISTS ` + f132ProbeTrg + ` ON activity; ` + f132ProbeCreate + `; ` +
	`END IF; END $f132$;`

// TestF132BareDropTriggerTakesAELInsideTransaction 是 RED：触发器**已存在**时，
// 裸 `DROP TRIGGER IF EXISTS` 仍在这个事务里持着 AEL。这正是 `tasks`/`agents` 等
// 热表在 F131 之后仍然阻塞的原因。
func TestF132BareDropTriggerTakesAELInsideTransaction(t *testing.T) {
	dsn := testDSN(t)
	f131EnsureSchemaAndColumn(t, dsn)
	conn := f131Conn(t, dsn)
	defer conn.Close()
	ctx := context.Background()

	// 造一个探针触发器（真实 schema 里 activity 的触发器不归本次改动管，
	// 这里用独立名字，跑完即删）。
	if _, err := conn.ExecContext(ctx, `DROP TRIGGER IF EXISTS `+f132ProbeTrg+` ON activity`); err != nil {
		t.Fatalf("drop probe trigger: %v", err)
	}
	if _, err := conn.ExecContext(ctx, f132ProbeCreate); err != nil {
		t.Fatalf("create probe trigger: %v", err)
	}
	defer func() {
		_, _ = conn.ExecContext(context.Background(), `DROP TRIGGER IF EXISTS `+f132ProbeTrg+` ON activity`)
	}()

	tx, err := conn.BeginTx(ctx, nil)
	if err != nil {
		t.Skipf("begin: %v", err)
	}
	defer tx.Rollback() //nolint:errcheck

	if _, err := tx.ExecContext(ctx, `DROP TRIGGER IF EXISTS `+f132ProbeTrg+` ON activity`); err != nil {
		t.Fatalf("bare DROP TRIGGER: %v", err)
	}
	modes := f131GrantedTableLocks(t, tx)
	if !f131HasAEL(modes) {
		t.Errorf("裸 DROP TRIGGER IF EXISTS（触发器已存在）未持有 AEL，锁=%v —— "+
			"PG 行为可能已改变，请重新评估 F132 的守卫是否还需要", modes)
	} else {
		t.Logf("RED 确认：触发器已存在时裸 DROP TRIGGER 仍在本事务内持有 AEL（锁=%v）", modes)
	}
}

// TestF132GuardedTriggerTakesNoAELAndStillWorks 是 GREEN：
//
//	(a) 触发器已存在且定义正确 → 守卫**一把表锁都不取**（投产路径）；
//	(b) 触发器确实缺失 → 守卫**仍然把它建出来**（不能拿正确性换性能）。
func TestF132GuardedTriggerTakesNoAELAndStillWorks(t *testing.T) {
	dsn := testDSN(t)
	f131EnsureSchemaAndColumn(t, dsn)
	conn := f131Conn(t, dsn)
	defer conn.Close()
	ctx := context.Background()

	if _, err := conn.ExecContext(ctx, `DROP TRIGGER IF EXISTS `+f132ProbeTrg+` ON activity`); err != nil {
		t.Fatalf("drop probe trigger: %v", err)
	}
	if _, err := conn.ExecContext(ctx, f132ProbeCreate); err != nil {
		t.Fatalf("create probe trigger: %v", err)
	}
	defer func() {
		_, _ = conn.ExecContext(context.Background(), `DROP TRIGGER IF EXISTS `+f132ProbeTrg+` ON activity`)
	}()

	// --- (a) 已存在且定义一致：跳过，不取锁 ---
	tx, err := conn.BeginTx(ctx, nil)
	if err != nil {
		t.Skipf("begin: %v", err)
	}
	if _, err := tx.ExecContext(ctx, f132ProbeGuarded); err != nil {
		tx.Rollback() //nolint:errcheck
		t.Fatalf("guarded trigger block: %v", err)
	}
	modes := f131GrantedTableLocks(t, tx)
	if f131HasAEL(modes) {
		t.Errorf("守卫形式（触发器已存在且定义一致）仍持有 AEL，锁=%v —— 修复未生效", modes)
	} else {
		t.Logf("GREEN 确认：触发器已存在且定义一致时守卫不取任何 activity 表锁（锁=%v）", modes)
	}
	// 只回滚一次：上面失败分支原先还多调了一次 Rollback，报出
	// 「transaction has already been committed or rolled back」这种与真实原因无关的
	// 噪声，会把 AEL 断言的失败信息盖掉。
	if err := tx.Rollback(); err != nil {
		t.Fatalf("rollback: %v", err)
	}

	// --- (b) 触发器确实缺失：守卫必须把它建出来 ---
	if _, err := conn.ExecContext(ctx, `DROP TRIGGER IF EXISTS `+f132ProbeTrg+` ON activity`); err != nil {
		t.Fatalf("drop probe trigger: %v", err)
	}
	if _, err := conn.ExecContext(ctx, f132ProbeGuarded); err != nil {
		t.Fatalf("guarded block for a missing trigger must succeed: %v", err)
	}
	var have int
	if err := conn.QueryRowContext(ctx,
		`SELECT count(*) FROM pg_trigger WHERE tgrelid='activity'::regclass AND tgname=$1 AND NOT tgisinternal`,
		f132ProbeTrg).Scan(&have); err != nil {
		t.Fatalf("verify probe trigger: %v", err)
	}
	if have != 1 {
		t.Error("守卫跳过了真正缺失的触发器：schema 正确性被破坏")
	}

	// --- (c) 定义不一致（同名但事件不同）：守卫必须重建为正确定义 ---
	if _, err := conn.ExecContext(ctx, `DROP TRIGGER IF EXISTS `+f132ProbeTrg+` ON activity`); err != nil {
		t.Fatalf("drop probe trigger: %v", err)
	}
	if _, err := conn.ExecContext(ctx,
		`CREATE TRIGGER `+f132ProbeTrg+` BEFORE DELETE ON activity FOR EACH ROW EXECUTE FUNCTION set_updated_at()`); err != nil {
		t.Fatalf("create wrong probe trigger: %v", err)
	}
	if _, err := conn.ExecContext(ctx, f132ProbeGuarded); err != nil {
		t.Fatalf("guarded block for a wrong definition must succeed: %v", err)
	}
	var def string
	if err := conn.QueryRowContext(ctx,
		`SELECT pg_get_triggerdef(oid) FROM pg_trigger WHERE tgrelid='activity'::regclass AND tgname=$1`,
		f132ProbeTrg).Scan(&def); err != nil {
		t.Fatalf("read probe trigger def: %v", err)
	}
	if !strings.Contains(def, "BEFORE UPDATE") {
		t.Errorf("守卫没有修正同名但定义不同的触发器（这是「只查名字」守卫会有的静默错误）：%q", def)
	}
}
