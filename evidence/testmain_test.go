package evidence

import (
	"context"
	"database/sql"
	"fmt"
	"net/url"
	"os"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/Autumn-27/artex/db"
)

// Initialize an explicitly configured fresh database before taking the same
// suite lock as db, agent and server. Hold it on one pinned connection.
func TestMain(m *testing.M) {
	if os.Getenv("ARTEX_PG_DSN") == "" {
		os.Exit(m.Run())
	}
	os.Exit(runEvidenceSuite(m))
}
func runEvidenceSuite(m *testing.M) int {
	// F52: 回收上一轮被 kill 的进程留下的裸 handle，再拿套件锁。顺序不能反：
	// 锁的等待本身也要一条连接，配额没腾出来时这一步同样会被 FATAL 拒掉。
	reclaimStaleTestConnections("evidence", os.Getenv("ARTEX_PG_DSN"))
	pg, err := db.Open(os.Getenv("ARTEX_PG_DSN"))
	if err != nil {
		// Returning the failure keeps a broken DSN loud, but panicking here also
		// aborts the other packages' results in a combined `go test ./...` run.
		fmt.Fprintf(os.Stderr, "[evidence tests] cannot open the database: %v\n", err)
		return 1
	}
	defer pg.Close()
	conn, err := pg.Conn(context.Background())
	if err != nil {
		fmt.Fprintf(os.Stderr, "[evidence tests] cannot pin a session for the suite lock: %v\n", err)
		return 1
	}
	defer conn.Close()
	// The server sets lock_timeout=15s, and a lock wait that times out returns an
	// error instead of blocking. That turned this suite lock into a 15s delay
	// followed by a panic — the tests then ran unserialized, or not at all, which
	// is exactly the cross-package race the lock was added to prevent.
	if _, err = conn.ExecContext(context.Background(), `SET lock_timeout = 0`); err != nil {
		fmt.Fprintf(os.Stderr, "[evidence tests] cannot clear lock_timeout: %v\n", err)
	}
	// F52（实测复现的失效）：pg_advisory_lock 的等待是被 statement_timeout（服务端
	// 60s）掐的，不是 lock_timeout。只清 lock_timeout 时这里会等满 60s 拿到 57014，
	// 下面的错误分支再把套件放行成【不串行】——锁形同不存在。只在套件会话上放开。
	if _, err = conn.ExecContext(context.Background(), `SET statement_timeout = 0`); err != nil {
		fmt.Fprintf(os.Stderr, "[evidence tests] cannot clear statement_timeout: %v\n", err)
	}
	if _, err = conn.ExecContext(context.Background(), `SELECT pg_advisory_lock(7337741002)`); err != nil {
		// Proceed unserialized rather than skip: a missing lock is a weaker
		// guarantee, not a reason to lose the run's whole coverage. The warning is
		// the signal.
		fmt.Fprintf(os.Stderr, "[evidence tests] suite advisory lock NOT acquired — running unserialized: %v\n", err)
		return m.Run()
	}
	// 拿到锁之后才清规则残留：此刻 db/agent/server 都不在跑，被删的规则不可能是
	// 别人正在用的。
	cleanupStaleInterceptRules("evidence", pg.DB, os.Getenv("ARTEX_PG_DSN"))
	// F85: 同一道锁下再清 notification_*。完整动机与根因见 db/testmain_test.go 的
	// F85 段；结论是 notification_events 刻意不随 findings 级联删除，任何走过
	// RecordFinding / SetFindingStatusWithNotify 的用例都会留下 fanned_out=false
	// 的事件行（本包的 evidenceFixture 就调 RecordFinding），而 db 包的
	// TestFanOutMarksEventsWithNoMatchingChannel 按全局待处理事件断言。
	// db/agent/server/evidence 共用同一测试库与同一把锁，四个包各清一遍。
	cleanupStaleNotificationData("evidence", pg.DB, os.Getenv("ARTEX_PG_DSN"))
	defer conn.ExecContext(context.Background(), `SELECT pg_advisory_unlock(7337741002)`)
	return m.Run()
}

// =====================================================================
// F85 · notification_* 表的跨轮次污染防护（本包副本）
//
// 完整动机、根因与取舍见 db/testmain_test.go 的 F85 段（主文档）。结论：
// notification_events 刻意不随 findings 级联删除，任何走过 RecordFinding /
// SetFindingStatusWithNotify 的用例都会留下 fanned_out=false 的事件行
// （本包 evidenceFixture 就调 RecordFinding），而 db 包的
// TestFanOutMarksEventsWithNoMatchingChannel 按全局待处理事件断言，残留事件被
// 分派到任何 catch-all 渠道上就报「不该产生投递，得到 N」（F79：999 条 + f58-disabled）。
// db/agent/server/evidence 共用同一测试库与同一把套件锁 (7337741002)，
// 所以四个包的 TestMain 拿到锁之后各清一遍：谁先跑谁清，谁都不靠别人。
//
// 取向同 F52/F74：让残留无法影响判定，而不是保证不残留。生产库判定用
// 【实际连上的 DSN】(f52IsProductionDSN)，不是 os.Getenv —— F85 在生产库 artex
// 上实测到 307 行 notification_events，这条链曾经走通过一次。
// =====================================================================

// f85NotificationPurgeSQL 是本包 F85 清理的前两条语句，按外键依赖倒序。
// 第三条（渠道）的参数是拼出来的，见 f85NotificationChannelPurgeSQL。
var f85NotificationPurgeSQL = []string{
	`DELETE FROM notification_deliveries`,
	`DELETE FROM notification_events`,
}

// f85TestChannelNames 列出本仓库【测试】建 notification_channels 时用的 name。
// 每条必须与创建处的字面量逐字一致，改了创建处就要同步这里（F52 的拦截规则清单
// 踩过同一个坑：清单对不上等于没清）。F85 普查来源：
//   - db/notification_test.go：CRUD 往返 / 不限流 / 负限流（"测试渠道-" 走前缀清单）
//   - db/f58_startup_notify_test.go：f58-disabled
//   - server/notify_api_test.go 的 16 个字面量
//
// 用 name IN (...) 而不是整表清空，是给"用户手工在测试库里配了真实机器人渠道"
// 留一条活路 —— 那种渠道不该被测试进程删掉。
var f85TestChannelNames = []string{
	"CRUD 往返",
	"不限流",
	"负限流",
	"f58-disabled",
	"实时推送",
	"掩码用例",
	"改名后",
	"坏配置用例",
	"仅严重",
	"汇总推送",
	"停用渠道",
	"状态变更订阅",
	"不订阅状态变更",
	"测试发送",
	"坏地址",
	"失败重试",
	"回链",
	"无回链",
	"分段汇总",
	"x", // TestNotifyChannelAPICreateValidation 的用例载荷
}

// f85TestChannelPrefixes 是"测试自建渠道名"的前缀，给带 t.Name() 拼接的那一组。
var f85TestChannelPrefixes = []string{
	"测试渠道-", // db/notification_test.go newTestChannel：Name = "测试渠道-" + t.Name()
}

// f85NotificationChannelPurgeSQL 返回 `DELETE FROM notification_channels WHERE
// name = $1 OR ... OR name LIKE $k ESCAPE '\' OR name ~ $j` 与对应参数。
//
// 三层匹配，从最精确到最宽：
//  1. 字面量清单（f85TestChannelNames）—— 每个测试建渠道时写死的名字。
//  2. 前缀（f85TestChannelPrefixes）—— 带 t.Name() 拼接的那一组。
//  3. 正则 `^f[0-9]+-` —— 本仓库 F 系列回归测试的命名形态（f58-disabled 就是它）。
//     这一层让"以后新写一个 f<NN>-xxx 渠道测试"自动被覆盖，而不是每次泄漏都回来
//     补清单。用正则而非 LIKE 'f%'：后者会把用户自建的 feishu-群 之类一起删掉。
//     实测这一层是必要的：只靠 1+2 时，起名不在清单里的渠道仍能把
//     TestFanOutMarksEventsWithNoMatchingChannel 打红（见 F85 报告的控制实验）。
//
// 用 IN + 逐个占位符而不是数组参数：database/sql 各驱动对 []string → text[]
// 的支持不一致（同 F52 的 f52RuleNoteDeleteSQL）。LIKE 的模式串在 Go 侧拼好后
// 作为**参数**传入，不把数据拼进 SQL 文本。
func f85NotificationChannelPurgeSQL() (string, []any) {
	ph := make([]string, 0, len(f85TestChannelNames)+len(f85TestChannelPrefixes))
	args := make([]any, 0, len(f85TestChannelNames)+len(f85TestChannelPrefixes))
	for _, n := range f85TestChannelNames {
		ph = append(ph, fmt.Sprintf("name = $%d", len(args)+1))
		args = append(args, n)
	}
	for _, p := range f85TestChannelPrefixes {
		ph = append(ph, fmt.Sprintf("name LIKE $%d ESCAPE '\\'", len(args)+1))
		args = append(args, f85EscapeLikePrefix(p)+"%")
	}
	for _, re := range []string{`^f[0-9]+-`} {
		ph = append(ph, fmt.Sprintf("name ~ $%d", len(args)+1))
		args = append(args, re)
	}
	return `DELETE FROM notification_channels WHERE ` + strings.Join(ph, " OR "), args
}

// f85EscapeLikePrefix 转义 LIKE 前缀里的通配符，使 `LIKE $1 ESCAPE '\'` 成为
// 字面前缀匹配。当前清单里没有通配符，这个函数是为了以后加名字时不必再想一遍。
func f85EscapeLikePrefix(s string) string {
	return strings.NewReplacer(`\`, `\\`, `%`, `\%`, `_`, `\_`).Replace(s)
}

// cleanupStaleNotificationData 清掉测试库 notification_* 三张表里上一轮
// （或上一轮被 kill 的进程）留下的行。动机与取舍见本段顶部注释。
//
// 失败只打印不 panic：少一层保护不等于本轮失败，而且这是套件启动路径，
// 在 m.Run() 之前 panic 会把整个包的测试结果一起吞掉（比残留更难查）。
func cleanupStaleNotificationData(label string, d *sql.DB, resolvedDSN string) {
	if d == nil {
		return
	}
	// F74/F85: 判定必须用【实际连上的那个 DSN】（理由见本段顶部注释）。
	if f52IsProductionDSN(resolvedDSN) {
		fmt.Fprintf(os.Stderr, "[%s tests] F85 DSN 指向生产库 artex — 跳过 notification_* 清理\n", label)
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	chSQL, chArgs := f85NotificationChannelPurgeSQL()
	stmts := append(append([]string{}, f85NotificationPurgeSQL...), chSQL)
	total := int64(0)
	for i, q := range stmts {
		var args []any
		if i == len(stmts)-1 {
			args = chArgs
		}
		res, err := d.ExecContext(ctx, q, args...)
		if err != nil {
			fmt.Fprintf(os.Stderr, "[%s tests] F85 notification_* 残留清理失败 (%v)（继续，仅少一层保护）\n", label, err)
			return
		}
		n, _ := res.RowsAffected()
		total += n
	}
	if total > 0 {
		fmt.Fprintf(os.Stderr, "[%s tests] F85 已清理 %d 行上一轮残留的 notification_* 数据\n", label, total)
	}
}

// =====================================================================
// F52 · 跨包共享测试库的污染与配额防护
//
// 动机与取向详见 server/testmain_test.go 的同名段（跨包共享测试辅助需要非
// _test.go 文件，而本任务"只改测试文件"，所以按包各留一份副本；改一处请同步
// db/agent/server/evidence 四处，都带 F52 标记）。
// =====================================================================

const f52ReclaimIdleSecs = 600

// reclaimStaleTestConnections 关掉同一 DSN 上"很久没动过"的 idle 连接。
// 只回收 idle 超过 f52ReclaimIdleSecs 的，并排除 application_name='artex'
// （线上实例自己的池），避免误杀正在跑的包。出错只打印：少一层保护不是失败。
func reclaimStaleTestConnections(label, dsn string) {
	if v := strings.TrimSpace(os.Getenv("ARTEX_F52_RECLAIM_IDLE_SECS")); v != "" {
		if n, err := strconv.Atoi(v); err == nil && n <= 0 {
			return // 显式关闭：留给需要保留现场的人工排查
		}
	}
	admin, err := sql.Open("pgx", f52AdminDSN(dsn))
	if err != nil {
		fmt.Fprintf(os.Stderr, "[%s tests] F52 残留连接回收不可用 (%v)\n", label, err)
		return
	}
	defer admin.Close()
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	// 用 pg_terminate_backend 而不是 DELETE：pg_stat_activity 是视图，
	// `DELETE FROM pg_stat_activity` 会直接报 55000 (cannot delete from view)
	// —— 清理会静默失效。这里只终止同一角色、
	// application_name 不是 'artex'、且闲置超过阈值的后端；
	// 同角色的后端本角色始终可终止，不需 superuser。
	rows, err := admin.QueryContext(ctx, `
SELECT pg_terminate_backend(pid)
  FROM pg_stat_activity
 WHERE backend_type = 'client backend'
   AND pid <> pg_backend_pid()
   AND coalesce(application_name, '') <> 'artex'
   AND state_change < now() - make_interval(secs => $1)
   AND state IN ('idle', 'idle in transaction')`, float64(f52ReclaimIdleSecs))
	if err != nil {
		fmt.Fprintf(os.Stderr, "[%s tests] F52 残留连接回收失败 (%v)（继续，仅少一层保护）\n", label, err)
		return
	}
	defer rows.Close()
	killed := 0
	for rows.Next() {
		var ok bool
		if err := rows.Scan(&ok); err != nil {
			break
		}
		if ok {
			killed++
		}
	}
	if killed > 0 {
		fmt.Fprintf(os.Stderr, "[%s tests] F52 已回收 %d 条上一轮遗留的空闲连接\n", label, killed)
	}
}

// f52AdminDSN 把业务 DSN 指向 postgres 维护库：回收别的连接要在本库之外的会话里做，
// 也不该顺带触发业务库的建库/schema 迁移。
func f52AdminDSN(dsn string) string {
	if u, err := url.Parse(dsn); err == nil && u.Scheme != "" {
		u.Path = "/postgres"
		return u.String()
	}
	return dsn
}

// f52TestRuleNotes 列出本仓库【测试】写全局 asset_intercept_rules 时用的 note。
// 每个条目必须与创建处的字面量逐字一致（server/asset_gate_test.go x2、
// server/f6_asset_gate_entrypoints_test.go x2、agent/b1_asset_gate_test.go、
// db/f6_asset_gate_hardening_test.go、db/f68_tmp_probe_test.go）；改了创建处的 note
// 就必须同步这里，否则那条残留会漏清。
var f52TestRuleNotes = []string{
	"s1 server gate test",
	"s1 cidr gate test",
	"f6 seed variant test",
	"f6 sync ip array test",
	"f6 scope gate test",
	"b1 gate test",
	"f68 tmp probe",
}

// f52RuleNoteDeleteSQL 拼出 `builtin=false AND note IN ($1,...,$n)` 与对应参数。
// 用 IN + 逐个占位符而不是数组参数：database/sql 各驱动对 []string → text[] 的
// 支持不一致，占位符列表没有这层不确定性。
func f52RuleNoteDeleteSQL(prefix string) (string, []any) {
	ph := make([]string, len(f52TestRuleNotes))
	args := make([]any, len(f52TestRuleNotes))
	for i, n := range f52TestRuleNotes {
		ph[i] = fmt.Sprintf("$%d", i+1)
		args[i] = n
	}
	return prefix + " note IN (" + strings.Join(ph, ", ") + ")", args
}

// f52IsProductionDSN 判断 DSN 是否直指生产库。
//
// 为什么需要这一道门：db.DSN() 的回退链是 ARTEX_PG_DSN → config.json。
// 而 config.json 就在部署目录下、dbname=artex；
// 在那个目录里跑 go test 就会把 DSN 落到生产库上。净化只删测试自己的 note，
// 本来就不会碰用户规则；这道门把"压根不连接"也补上，因为铁律是
// 绝不动生产库。
func f52IsProductionDSN(dsn string) bool {
	u, err := url.Parse(dsn)
	if err != nil || u.Scheme == "" {
		return false
	}
	switch strings.TrimPrefix(u.Path, "/") {
	case "artex":
		return true
	}
	return false
}

// cleanupStaleInterceptRules 删除 asset_intercept_rules 里【本仓库测试自己会创建的】
// 残留规则 —— 即上一轮进程被 kill 时 defer / t.Cleanup 没跑掉的那些。
//
// 为什么必须按 note 精确匹配，而不是 F52 原来的 `builtin=false AND note 为空`：
// 那条 SQL 在本仓库【一条都清不掉】。7 处写全局规则的地方全都带非空 note
// （见 f52TestRuleNotes），note 为空 只能匹配手工插入的规则。于是"进程被 kill
// 留下的规则"从来没有被这层清理覆盖过 —— F54 观测到的 198.51.100.0/24 残留
// （note="s1 cidr gate test"，正是本清单的第 2 条）能跨包毒化
// db/task_assets_test.go 的放行断言，根因就在这里：规则写了，清理却匹配不到。
//
// 为什么不是直接 `DELETE WHERE builtin=false`：那会把用户经 UI 配置的真实拦截
// 规则也删掉，而测试库并非每次运行都从零重建。收敛到"本仓库测试自己写过的
// note"，既覆盖全部残留，又不动任何用户数据；同时也让"误跑到生产库"这种
// 事故场景只能命中测试自己的行（生产库上不可能存在这些字面量）。
//
// 内置黑名单（seedDefaultAssetInterceptRules 的 .gov/.edu，builtin=true）永不在
// 删除范围内：note 不在清单里，且这里再叠一道 builtin=false 作为第二重保险。
//
// note 是自由文本，所以这不是安全边界；它保证的是"上一轮被 kill 的残留
// 不会影响下一轮判定"。真正的正确性来自每个测试自己删自己建的规则。
func cleanupStaleInterceptRules(label string, d *sql.DB, resolvedDSN string) {
	if d == nil {
		return
	}
	// F74: 判定必须用【实际连上的那个 DSN】，不能用 os.Getenv("ARTEX_PG_DSN")。
	// db.DSN() 的回退链是 env → config.json，而 config.json 在生产目录下
	// (dbname=artex)；在那边跑 go test 时 env 是空的，只看 env 的守卫会判 false，
	// 清理就会真的连上生产库执行 DELETE。今天它只删测试自己的 note，但"绝不动生产库"
	// 这条铁律不该依赖 note 列表恰好不撞车。
	if f52IsProductionDSN(resolvedDSN) {
		fmt.Fprintf(os.Stderr, "[%s tests] F74 DSN 指向生产库 artex — 跳过拦截规则清理\n", label)
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	q, args := f52RuleNoteDeleteSQL(`DELETE FROM asset_intercept_rules WHERE builtin = false AND`)
	res, err := d.ExecContext(ctx, q, args...)
	if err != nil {
		fmt.Fprintf(os.Stderr, "[%s tests] F74 拦截规则残留清理失败 (%v)（继续）\n", label, err)
		return
	}
	if n, err := res.RowsAffected(); err == nil && n > 0 {
		fmt.Fprintf(os.Stderr, "[%s tests] F74 已清理 %d 条上一轮残留的资产拦截规则\n", label, n)
	}
}
