package db

import (
	"context"
	"database/sql"
	"fmt"
	"net/url"
	"os"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	_ "github.com/jackc/pgx/v5/stdlib"
)

// =====================================================================
// F52 · 跨包共享测试库的污染与配额防护（本包内的副本）
//
// 与 agent/server/evidence 三个包用的是同一套策略，实现为什么必须在这里再写一份：
// 本文件是 package db，而 agent 依赖 db —— import agent 会形成 db→agent→db 循环。
// 把逻辑放进一个 app/testutil 新包当然可以，但那是新增一个生产可见的包，而这里
// 需要的只是两个清理动作；重复 30 行比给生产代码引入一个只为测试存在的依赖更保守。
// 修改其一时请同步另一处（两边都带 F52 标记）。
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
func cleanupStaleInterceptRules(label string, d *DB, resolvedDSN string) {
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

// =====================================================================
// F85 · notification_* 表的跨轮次污染防护
//
// 现象（F79 实证）：跑完一轮 ./db/ 后测试库里留下 notification_events 行，
// 其中一部分 fanned_out=false。下一个进程里的 TestFanOutMarksEventsWithNoMatchingChannel
// 是**唯一一个按全局待处理事件做断言的用例**——它只建一个永不匹配的渠道，然后
// 要求 FanOutPendingEvents 返回 0 条投递。任何别的渠道（F58 泄漏的 catch-all）
// 或任何别的未分派事件都能把这条断言打红，实测报「不该产生投递，得到 1」。
//
// 为什么不是"某个测试忘了 t.Cleanup"那么简单：泄漏源于**用例之间的扫描耦合**，
// 而不是单个用例的清理写漏。三条路径都会留下未分派事件：
//  1. db/f75_nul_regression_test.go —— 用 t.Context() 调 RecordFinding，而同文件的
//     t.Cleanup 只删 findings / exploration_nodes，从不删 notification_events
//     （exploration_nodes 是被删了，但事件行不在它的级联范围内）。
//  2. db/finding_traffic_archive_test.go —— 同理，defer 只清 task_archives / task。
//     这条尤其隐蔽：它的 t.Cleanup 用的是**子测试自己的** t，所以即使 t.Context()
//     未取消也删不掉外层记录的 5 条事件。
//  3. db/finding_retests_test.go 的 retestDB —— 复测判 fixed 会走
//     SetFindingStatusWithNotify 登记状态变更事件，清理里没有事件。
// 任何一条都足以让下一轮的全局扫描断言变红，而且失败与否取决于用例顺序。
//
// 取向与 F74 的拦截规则清理完全一致：**让残留无法影响判定**，而不是保证不残留。
// 进程被 kill（超时/OOM）时 defer / t.Cleanup 根本不会执行，"不残留"不是可
// 依赖的性质；套件启动时无条件清一遍才是。
//
// 为什么可以整表清空（不像拦截规则那样必须按 note 精确匹配）：
// notification_events 是**纯测试产物**。本仓库的生产代码只在
// assertRecordedFinding 类路径里写它（RecordNotificationEventTx / findings 状态变更），
// 没有任何 seed、迁移或配置会写入；F85 期间查过生产库 artex，notification_channels
// 是 0 行（用户从未配过推送），307 行事件全是历史上在 artex 上误跑测试留下的。
// 所以这里不需要白名单，只需要保证**永远不连生产库**——那由 f52IsProductionDSN
// 这道门负责，它判的是【实际连上的那个 DSN】(F74 的结论)，不是 os.Getenv。
//
// 删除顺序被 ON DELETE CASCADE 保证：deliveries → events → channels。
// 显式分三条语句写是为了让日志能报出各表清了多少行，"渠道清了但事件没清"
// 这种半清理状态一眼可见。
// =====================================================================

// f85NotificationPurgeSQL 是本包 F85 清理要执行的三条语句，按外键依赖倒序。
// 之所以把 SQL 单独列出来而不是写在函数里：测试要能直接断言"清的是哪三张表"，
// 也要能让"误连生产库时一条都不执行"这件事在代码上一眼可查。
var f85NotificationPurgeSQL = []string{
	// 投递行：channel_id / event_id 都带级联，但显式删更直观，也不依赖级联是否被改过。
	`DELETE FROM notification_deliveries`,
	// 事件行：纯测试产物，见上方说明。
	`DELETE FROM notification_events`,
	// 渠道行：本仓库测试自建的渠道名全部落在下面 f85TestChannelNames 里。
	// 这里用 name IN (...) 而不是整表清空，是为了给"用户手工在测试库里配了一个
	// 真实机器人渠道"这种情形留一条活路——那种渠道不该被测试进程删掉。
	``, // 由 f85NotificationChannelPurgeSQL() 填充（占位符数量按清单长度生成）
}

// f85TestChannelNames 列出本仓库【测试】建 notification_channels 时用的 name。
//
// 每个条目必须与创建处的字面量逐字一致，改了创建处就要同步这里，否则那条残留
// 会漏清（F52 的拦截规则清单踩过同一个坑：清单对不上就等于没清）。
//
// 来源（F85 普查，`grep -rn 'Name:\|"name"' --include=*_test.go`）：
//   - db/notification_test.go  newTestChannel：Name = "测试渠道-" + t.Name()
//     —— t.Name() 形如 TestFanOutRoutesEventsByFilter/全收渠道收到_high，
//     所以用前缀匹配，"测试渠道-" 之后的任何子测试名都覆盖得到。
//   - db/notification_test.go  CRUD 往返 / 不限流 / 负限流
//   - db/f58_startup_notify_test.go  f58-disabled（F83 已修清理，这里是第二层保险）
//   - server/notify_api_test.go 的 16 个字面量（该包 TestMain 共用本清单）
//
// 匹配用 name = $n OR name LIKE $n||'%' 的写法太绕，直接拆成"精确名"+"前缀"
// 两个清单：精确名给固定字面量，前缀给带 t.Name() 拼接的那一组。
// 这样每条 SQL 参数的语义都是单一的，不会出现"某个名字既是前缀又是全名"的歧义。
var f85TestChannelNames = []string{
	"CRUD 往返",
	"不限流",
	"负限流",
	"f58-disabled",
	// server/notify_api_test.go 的渠道名（该包与 db 共用同一份清单）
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
	"x", // TestNotifyChannelAPICreateValidation 的用例载荷；校验失败的不会落库，
	// 但"落库后才发现非法"的路径会，留着无害。
}

// f85TestChannelPrefixes 是"测试自建渠道名"的前缀，用于带 t.Name() 拼接的那一组。
var f85TestChannelPrefixes = []string{
	"测试渠道-", // db/notification_test.go newTestChannel
}

// f85NotificationChannelPurgeSQL 返回 `DELETE FROM notification_channels WHERE
// name IN ($1,...,$n) OR name LIKE $k OR name ~ $j` 与对应参数。
//
// 三层匹配，从最精确到最宽：
//  1. 字面量清单（f85TestChannelNames）—— 每个测试建渠道时写死的名字。
//  2. 前缀（f85TestChannelPrefixes）—— 带 t.Name() 拼接的那一组。
//  3. 正则 `^f[0-9]+-` —— 本仓库 F 系列回归测试的命名形态。这一层是为了让
//     "以后新写一个 f<NN>-xxx 渠道测试"自动被覆盖，而不是每次泄漏都回来补清单。
//     用正则而非 LIKE 'f%'：后者会把用户自建的 feishu-群 之类一起删掉。
//     实测这一层是必要的：只靠 1+2 时，起名不在清单里的渠道仍能把
//     TestFanOutMarksEventsWithNoMatchingChannel 打红（见 F85 报告的控制实验）。
//
// 用 IN + 逐个占位符而不是数组参数：database/sql 各驱动对 []string → text[]
// 的支持不一致（同 F52 的 f52RuleNoteDeleteSQL），占位符列表没有这层不确定性。
// LIKE 的模式串由 Go 侧拼好再作为**参数**传入，也不把数据拼进 SQL 文本。
func f85NotificationChannelPurgeSQL() (string, []any) {
	ph := make([]string, 0, len(f85TestChannelNames)+len(f85TestChannelPrefixes))
	args := make([]any, 0, len(f85TestChannelNames)+len(f85TestChannelPrefixes))
	for _, n := range f85TestChannelNames {
		ph = append(ph, fmt.Sprintf("name = $%d", len(args)+1))
		args = append(args, n)
	}
	for _, p := range f85TestChannelPrefixes {
		// 前缀用 ESCAPE 免掉 % / _ 被当成通配符的可能；本清单里没有这两个字符，
		// 但清单是自由文本、以后可能被加进来，先钉住语义比事后排雷便宜。
		ph = append(ph, fmt.Sprintf("name LIKE $%d ESCAPE '\\'", len(args)+1))
		args = append(args, escapeLikePrefix(p)+"%")
	}
	// F85: 追加"回归测试命名形态"的匹配。控制实验证明只靠上面的字面量清单会留一个
	// 复发口子：随便起个名（不在清单里）的渠道照样能吃掉事件、把
	// TestFanOutMarksEventsWithNoMatchingChannel 打红（实测「不该产生投递，得到 1」）。
	// 本仓库的 F 系列回归测试建的渠道形如 f58-disabled —— 正是 F58 泄漏的那一个。
	//
	// 用 POSIX 正则而不是 LIKE：`^f[0-9]+-` 的字符类 LIKE 表达不了，而任务里举例的
	// `name LIKE 'f%'` 会连用户自己起的名字（feishu-群 之类）一起删掉。正则只匹配
	// "f<数字>-" 这个本仓库回归测试的命名形态，既自动覆盖以后新增的 f<N>-xxx 渠道
	// （这才是"根治"，而不是修掉今天这一个实例），又不碰用户数据。
	for _, re := range []string{`^f[0-9]+-`} {
		ph = append(ph, fmt.Sprintf("name ~ $%d", len(args)+1))
		args = append(args, re)
	}
	return `DELETE FROM notification_channels WHERE ` + strings.Join(ph, " OR "), args
}

// escapeLikePrefix 把 LIKE 前缀里的通配符转义，使 `LIKE $1 ESCAPE '\'` 变成
// 字面前缀匹配。清单里目前没有通配符，这个函数是为了让以后加名字时不必再想一遍。
func escapeLikePrefix(s string) string {
	r := strings.NewReplacer(`\`, `\\`, `%`, `\%`, `_`, `\_`)
	return r.Replace(s)
}

// cleanupStaleNotificationData 清掉测试库 notification_* 三张表里上一轮（或
// 上一轮被 kill 的进程）留下的行。动机与取舍见本文件顶部的 F85 段。
//
// 失败只打印而不 panic：少一层保护不等于本轮失败，而且这是套件启动路径，
// 在 m.Run() 之前 panic 会把整个包的测试结果一起吞掉（比残留更难查）。
func cleanupStaleNotificationData(label string, d *DB, resolvedDSN string) {
	if d == nil {
		return
	}
	// F74/F85: 判定必须用【实际连上的那个 DSN】，不能用 os.Getenv("ARTEX_PG_DSN")。
	// db.DSN() 的回退链是 env → config.json，而 config.json 在生产目录下
	// (dbname=artex)；在那边跑 go test 时 env 是空的，只看 env 的守卫会判 false，
	// 清理就会真的连上生产库执行 DELETE。F85 在生产库 artex 上实测到 307 行
	// notification_events —— 正是这条链曾经走通过一次的证据。
	if f52IsProductionDSN(resolvedDSN) {
		fmt.Fprintf(os.Stderr, "[%s tests] F85 DSN 指向生产库 artex — 跳过 notification_* 清理\n", label)
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	// 先单独跑渠道那条（参数是拼出来的），再跑前两条无参数的。
	// 顺序：deliveries → events → channels，与 f85NotificationPurgeSQL 的注释一致。
	stmts := append([]string{}, f85NotificationPurgeSQL[:2]...)
	chSQL, chArgs := f85NotificationChannelPurgeSQL()
	stmts = append(stmts, chSQL)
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
// F161 · skill_usage / 归档聚合的跨轮次污染防护
//
// 现象：TestSkillUsageLedger 反复报 "missing calls: want 2, got 0"，
// 且 **反复出现**——手工 `DELETE FROM skill_usage WHERE skill LIKE 'f124-%'`
// 之后跑一轮测试又回来。
//
// 根因有两层，缺一不可：
//
//  1. **清理从来没生效**。db 里 20 个测试文件同时写着 `defer d.Close()` 和
//     `t.Cleanup(...d.Exec...)`。`defer` 属于测试函数体，在函数 return 时立刻执行；
//     `t.Cleanup` 注册的回调要等函数体（含 defer）全部返回之后才运行 ⇒
//     t.Cleanup 里的每一条 d.Exec 都拿到 `sql: database is closed`。
//     而清理代码几乎都写成 `_, _ = d.Exec(...)`，错误被静默丢弃 ⇒
//     用例变绿、库里留一堆行、日志里一个字都没有。F161 实测复现：
//     单跑 TestF124…，skill_usage 净增 48 行（3+10+9+8+7+6+5 恰好是本用例的插入量）、
//     task_archives 净增 1 行；探针打印出 t.Cleanup 里的 Exec 错误正是
//     "sql: database is closed"。
//
//  2. **第二层残留不在 skill_usage**。TestF124… 会把 target skill 名写进
//     task_archives.aggregate_stats->'missing_skill_stats'（calls=100000）。
//     MissingSkillStats 的合并逻辑（mergeArchivedSkillStats）按 skill 名把归档计数
//     累加到结果上，且**截断发生在合并之后**。于是一条归档快照就能以 100000 次调用
//     稳居榜首，把 TestSkillUsageLedger 自己的 2 计数行挤出 top-N。
//     这解释了"为什么删了 skill_usage 又回来"：污染源根本不在那张表里。
//     实测：库里 5 条归档快照带 f124-miss-target-*（101200/314300/328800/44100/850700），
//     全都是历史轮次留下的。
//
// 取向与 F74/F85 一致：**让残留无法影响判定**，而不是指望"不残留"。
// 进程被 kill / panic / OOM 时 defer 与 t.Cleanup 都不会跑，"不残留"不是可依赖的性质；
// 套件启动时无条件清一遍才是。这也是本包唯一能覆盖"上一轮归档快照"的时机。
//
// 为什么可以按正则清而不是精确清单：只清**本仓库测试自己的命名空间**
//   - ^f[0-9]+-      F 系列回归测试（本仓库测试命名惯例，F85 已用同一形态）
//   - ^zz-          audit 探针 / 一次性测试文件的惯例前缀
//   - ^archive-skill-  db/task_archives_test.go 的归档用 skill 名
// 生产代码不会生成这些名字（它们全部来自 *_test.go 的字面量），所以既覆盖残留，
// 又不可能删到用户真实数据。且必须先过 f52IsProductionDSN 这道门（F74 的结论：
// 判【实际连上的那个 DSN】，不是 os.Getenv）。
//
// 归档快照无法"整行删掉"——它可能还含有真实任务的统计（本用例的归档是纯测试产物，
// 但别的轮次/别的测试可能不是），所以只把数组里属于测试命名空间的**元素**过滤掉，
// 其余键值原样保留。
// =====================================================================

// f161TestSkillNamespace 匹配本仓库测试写入 skill_usage.skill / 归档 skill 名的前缀。
// 与 F85 的 `^f[0-9]+-` 形态保持一致，并加上 zz- / archive-skill- 两组。
const f161TestSkillNamespace = `^(f[0-9]+-|zz-|archive-skill-)`

// f161SkillUsagePurgeSQL 删除 skill_usage 里测试命名空间的行。
const f161SkillUsagePurgeSQL = `DELETE FROM skill_usage WHERE skill ~ $1`

// f161ArchivePurgeSQL 把 task_archives.aggregate_stats 的 skill 数组里
// 属于测试命名空间的元素过滤掉，保留其余键与其余元素。
//
// 只改两层 skill 统计键（missing_skill_stats / skill_stats）：
//   - missing_skill_stats 是 TestF124… 写入的那一层，也是真正的元凶；
//   - skill_stats 是它 found=true 的对应物，顺手一起清，避免下一个"found 版"用例踩坑。
// `skills`（name→count 的 map）不动：本仓库测试从不写它，且 map 的键删除需要
// 逐键重建，改动面大而收益为零。
//
// jsonb_typeof 守卫是必需的：老归档格式可能没有这两个键，或不是数组。
// 对缺失/NULL 的键做 jsonb_array_elements 会直接报错，让整个清理失败。
const f161ArchivePurgeSQL = `
UPDATE task_archives SET aggregate_stats = jsonb_set(
         jsonb_set(aggregate_stats,
           '{missing_skill_stats}',
           COALESCE((SELECT jsonb_agg(e) FROM jsonb_array_elements(aggregate_stats->'missing_skill_stats') e
                      WHERE COALESCE(e->>'skill','') !~ $1), '[]'::jsonb)),
         '{skill_stats}',
         COALESCE((SELECT jsonb_agg(e) FROM jsonb_array_elements(aggregate_stats->'skill_stats') e
                    WHERE COALESCE(e->>'skill','') !~ $1), '[]'::jsonb))
 WHERE aggregate_stats IS NOT NULL
   AND (   (jsonb_typeof(aggregate_stats->'missing_skill_stats') = 'array'
            AND EXISTS (SELECT 1 FROM jsonb_array_elements(aggregate_stats->'missing_skill_stats') e
                         WHERE COALESCE(e->>'skill','') ~ $1))
        OR (jsonb_typeof(aggregate_stats->'skill_stats') = 'array'
            AND EXISTS (SELECT 1 FROM jsonb_array_elements(aggregate_stats->'skill_stats') e
                         WHERE COALESCE(e->>'skill','') ~ $1)))`

// cleanupStaleSkillUsage 清除 skill_usage 与 task_archives 聚合里测试命名空间的残留。
// 出错只打印：少一层保护不是失败（与 cleanupStaleInterceptRules 一致）。
func cleanupStaleSkillUsage(label string, d *DB, resolvedDSN string) {
	if d == nil {
		return
	}
	// F74/F161: 判定必须用【实际连上的那个 DSN】，不能用 os.Getenv("ARTEX_PG_DSN")。
	// db.DSN() 的回退链是 env → config.json，而 config.json 在生产目录下
	// (dbname=artex)；在那边跑 go test 时 env 是空的，只看 env 的守卫会判 false，
	// 清理就会真的连上生产库执行 DELETE。
	if f52IsProductionDSN(resolvedDSN) {
		fmt.Fprintf(os.Stderr, "[%s tests] F161 DSN 指向生产库 artex — 跳过 skill_usage 残留清理\n", label)
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	total := int64(0)
	for _, q := range []string{f161SkillUsagePurgeSQL, f161ArchivePurgeSQL} {
		res, err := d.ExecContext(ctx, q, f161TestSkillNamespace)
		if err != nil {
			fmt.Fprintf(os.Stderr, "[%s tests] F161 skill_usage/归档残留清理失败 (%v)（继续，仅少一层保护）\n", label, err)
			return
		}
		n, _ := res.RowsAffected()
		total += n
	}
	if total > 0 {
		fmt.Fprintf(os.Stderr, "[%s tests] F161 已清理 %d 行上一轮残留的 skill_usage/归档 skill 统计\n", label, total)
	}
}

// f108SkipCounter tallies how many PostgreSQL-backed tests skipped themselves
// because no database was configured. See noDatabaseConfigured below.
var f108SkipCounter atomic.Int64

// f108TestMainNoDB is the whole "no database configured" path of TestMain.
//
// audit F103 §7.1 — the "green but zero coverage" channel: `db` resolves its DSN
// through config.PostgresDSN(), whose BaseDir() lands in db/ when the test binary
// runs (go test sets the working directory to the package directory), so a
// config.json that lives in the repo root is NOT found. 741 PostgreSQL tests then
// skip themselves and `go test ./db/` still prints "ok". The old code did print a
// warning to stderr, but `go test` only shows package stderr when the package
// FAILS or with -v — which is exactly the one case where nobody needs it.
//
// F108 makes the skips visible in two ways, both without turning a legitimate
// local configuration into a red build:
//
//  1. the counter is printed AFTER m.Run(), i.e. on stdout, which `go test`
//     always shows ("ok  ...  12.3s  [N PostgreSQL tests SKIPPED: no DB config]");
//  2. exit code stays 0 unless the operator opts in with ARTEX_REQUIRE_TEST_DB=1,
//     which is the supported way for CI to FAIL instead of silently skipping.
//
// Refusing to run at all would be too aggressive: a developer with no DSN could
// no longer run the pure-function tests that share these packages.
func f108TestMainNoDB(m *testing.M, pkg string, err error) int {
	const banner = "==================== NO DATABASE CONFIGURED ===================="
	fmt.Fprintf(os.Stderr, "\n%s\n[%s tests] every PostgreSQL test in ./%s/ will SKIP itself (%v)\n"+
		"[%s tests] hint: set ARTEX_CONFIG=/path/to/artex/config.json (or ARTEX_PG_DSN); "+
		"the config file is looked up in the package directory, not the repo root\n"+
		"[%s tests] the skip count is printed below; set ARTEX_REQUIRE_TEST_DB=1 to fail instead\n%s\n",
		banner, pkg, pkg, err, pkg, pkg, banner)

	code := m.Run()

	skipped := int(f108SkipCounter.Load())
	if skipped == 0 {
		// No test even reached a skip site: either the package has no DB tests or
		// they grew a different guard. Say so rather than printing a misleading 0.
		fmt.Printf("\n[%s tests] NO DATABASE CONFIGURED — 0 PostgreSQL tests attempted a DB connection\n", pkg)
	} else {
		fmt.Printf("\n[%s tests] %d PostgreSQL tests SKIPPED (no database config) — this run proves nothing about DB behaviour\n", pkg, skipped)
	}
	if v := strings.TrimSpace(os.Getenv("ARTEX_REQUIRE_TEST_DB")); v == "1" || strings.EqualFold(v, "true") {
		fmt.Fprintf(os.Stderr, "[%s tests] ARTEX_REQUIRE_TEST_DB is set → FAILING instead of skipping silently\n", pkg)
		return 1
	}
	return code
}

// f108ExitAfterSkip is the "a database IS configured but is not usable right now"
// exit path of TestMain.
//
// R185 measured the hole this closes. f108TestMainNoDB applies ARTEX_REQUIRE_TEST_DB
// only on the NO-CONFIGURATION path (db.DSN() returning an error). Everything below
// it — sql.Open failing, Ping failing, the suite session not pinnable, the advisory
// lock not acquired — printed "DB tests will SKIP" and called os.Exit(m.Run()), so a
// DSN that RESOLVES but a PostgreSQL that refuses the connection skipped every DB
// test and `go test ./db/` still printed "ok" (exit 0) WITH the strict switch set.
// Measured: ARTEX_PG_DSN=<refused port> ARTEX_REQUIRE_TEST_DB=1 go test ./db/
// → "postgres unreachable — DB tests will SKIP", --- SKIP, ok, exit 0.
//
// That is the worst shape of the "green but zero coverage" channel: the operator has
// declared a database is expected to be there, and the run reports success anyway.
// The switch is honoured here for the same reason F108 exists at all.
func f108ExitAfterSkip(m *testing.M, pkg, reason string) int {
	fmt.Fprintf(os.Stderr, "[%s tests] %s — DB tests will SKIP\n", pkg, reason)
	code := m.Run()
	if v := strings.TrimSpace(os.Getenv("ARTEX_REQUIRE_TEST_DB")); v == "1" || strings.EqualFold(v, "true") {
		fmt.Fprintf(os.Stderr, "[%s tests] ARTEX_REQUIRE_TEST_DB is set → FAILING: a database is configured "+
			"but unusable (%s), so skipping is not an acceptable verdict\n", pkg, reason)
		return 1
	}
	fmt.Fprintf(os.Stderr, "[%s tests] set ARTEX_REQUIRE_TEST_DB=1 to turn this skip into a failure\n", pkg)
	return code
}

// TestMain acquires a PostgreSQL advisory lock (7337741002) for the entire
// db test suite. Packages agent and server hold the same lock, so parallel
// `go test ./...` runs serialize across packages on the shared dev DB and
// avoid cross-package cleanup races (e.g. DELETE FROM assets WHERE id > X
// from one package deleting assets created by another).
func TestMain(m *testing.M) {
	dsn, source, err := DSN()
	if err != nil {
		os.Exit(f108TestMainNoDB(m, "db", err))
	}
	fmt.Fprintf(os.Stderr, "[db tests] database config source: %s\n", source)
	// F52: 回收上一轮被 kill 的进程留下的裸 handle，再拿套件锁。顺序不能反：
	// 锁的等待本身也要一条连接，配额没腾出来时这一步同样会被 FATAL 拒掉。
	// （完整动机见 agent/testmain_test.go 的 F52 说明；本包在 package db 内，
	// 不能 import agent —— 那会形成 db→agent→db 的循环。）
	reclaimStaleTestConnections("db", dsn)
	conn, err := sql.Open("pgx", dsn)
	if err != nil {
		os.Exit(f108ExitAfterSkip(m, "db", fmt.Sprintf("sql.Open failed (%v)", err)))
	}
	defer conn.Close()
	if conn.Ping() != nil {
		os.Exit(f108ExitAfterSkip(m, "db", "postgres unreachable"))
	}
	// The lock MUST be taken on one pinned session and released on that same
	// session. Running pg_advisory_lock through *sql.DB is unsound for exactly the
	// reason db/db.go documents for the schema-migration lock: Exec outside a
	// transaction may hand back a different pooled connection, and a session-level
	// advisory lock is invisible to — and unreleasable from — any other one. Lose
	// this and the cross-package serialization silently stops existing, which is
	// the failure mode this lock was added to prevent.
	pinned, err := conn.Conn(context.Background())
	if err != nil {
		os.Exit(f108ExitAfterSkip(m, "db", fmt.Sprintf("cannot pin a session for the suite lock (%v)", err)))
	}
	defer pinned.Close()
	// The server sets lock_timeout=15s, and a lock wait that times out returns an
	// error instead of blocking — which would turn "serialize across packages"
	// into "run concurrently after 15s", the exact race this lock exists to stop.
	// Clear it on this session only, since the point of the wait is to wait.
	if _, err := pinned.ExecContext(context.Background(), `SET lock_timeout = 0`); err != nil {
		fmt.Fprintf(os.Stderr, "[db tests] cannot clear lock_timeout — suite lock may time out (%v)\n", err)
	}
	// F52（实测复现的失效）：pg_advisory_lock 的等待是被 statement_timeout（服务端
	// 60s）掐的，不是 lock_timeout。只清 lock_timeout 时这里会等满 60s 拿到 57014
	// （实测输出：suite advisory lock NOT acquired … SQLSTATE 57014），下面的错误
	// 分支再把套件放行成【不串行】——锁形同不存在，而这正是"跨包清理互相删数据"的
	// 成因。只在套件这一个会话上放开。
	if _, err := pinned.ExecContext(context.Background(), `SET statement_timeout = 0`); err != nil {
		fmt.Fprintf(os.Stderr, "[db tests] cannot clear statement_timeout — suite lock will be aborted after 60s (%v)\n", err)
	}
	if _, err := pinned.ExecContext(context.Background(), `SELECT pg_advisory_lock(7337741002)`); err != nil {
		// The advisory lock failing is also "the environment is not usable"; it must not report success under strict mode either.
		os.Exit(f108ExitAfterSkip(m, "db", fmt.Sprintf("suite advisory lock NOT acquired (%v)", err)))
	}
	// 拿到锁之后才清规则残留：此刻 agent/server 两个包都不在跑，被删的规则不可能是
	// 别人正在用的（这是套件锁存在的意义之一）。放在锁之前反而会误删兄弟包的规则。
	cleanupStaleInterceptRules("db", &DB{DB: conn}, dsn)
	// F85: 同一道锁下再清 notification_* —— 理由与上一行相同（此刻兄弟包都不在跑），
	// 而且这是本包唯一能覆盖"上一轮被 kill 留下的未分派事件"的时机：
	// TestFanOutMarksEventsWithNoMatchingChannel 按全局待处理事件断言，
	// 任何残留都会让它变红，见文件顶部 F85 段。
	cleanupStaleNotificationData("db", &DB{DB: conn}, dsn)
	// F161: 同一道锁下再清 skill_usage / 归档聚合里的**测试命名空间**残留。
	// 理由与上面两处相同，且这里是唯一能覆盖"上一轮被 kill / panic 留下的归档快照"
	// 的时机 —— F161 实测：TestF124 的归档快照（aggregate_stats 里带
	// f124-miss-target-* 与 100000 次计数）能跨轮次存活，把
	// TestSkillUsageLedger 的 2 计数行挤出 MissingSkillStats 榜单，报
	// "missing calls: want 2, got 0"。删 skill_usage 行**消不掉**这类污染，
	// 因为计数来自 task_archives。
	cleanupStaleSkillUsage("db", &DB{DB: conn}, dsn)
	defer pinned.ExecContext(context.Background(), `SELECT pg_advisory_unlock(7337741002)`) //nolint:errcheck
	os.Exit(m.Run())
}
