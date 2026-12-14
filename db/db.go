// Package db is the PostgreSQL data source for ARTEX (取代旧 graph 单文件 SQLite)。
// 它打开连接、应用 schema、并 seed 内置 agent 与变量目录。
package db

import (
	"context"
	"database/sql"
	_ "embed"
	"errors"
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/Autumn-27/artex/config"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	_ "github.com/jackc/pgx/v5/stdlib" // pgx database/sql driver ("pgx")
)

//go:embed schema.sql
var schemaSQL string

// schemaMigrationLockKey is the advisory-lock key that serializes bootstrap DDL.
const schemaMigrationLockKey int64 = 7337741001

// Bounds for acquiring schemaMigrationLockKey without ever *waiting* on the lock
// itself. See withSchemaMigrationLock for why the acquisition is a
// non-blocking poll rather than a blocking wait.
//
// The budget exists to outlive a competing cold bootstrap, which is not a small
// number: on an empty database the schema bundle alone measured 70.8s here
// (25s-155s across runs, depending on host load), versus 0.8s for the idempotent
// re-apply every ordinary restart pays. The previous blocking wait was cut off at
// the cluster's lock_timeout=15s, i.e. *well inside* that window, which is
// precisely why the loser died rather than waited. 4 minutes leaves room for a
// slow first init while still terminating: a holder that never releases (an
// idle-in-transaction session, a wedged migration) is reported as an error, not
// waited on forever.
const (
	schemaMigrationPollInterval = 250 * time.Millisecond
	schemaMigrationWaitBudget   = 4 * time.Minute
)

// ErrSchemaMigrationTimeout is returned when the schema advisory lock could not be
// acquired within schemaMigrationWaitBudget. It means "another process is still
// initializing this database", which is transient: the caller should be restarted
// rather than treated as a permanent configuration error.
var ErrSchemaMigrationTimeout = errors.New("schema migration lock not acquired within the wait budget")

// defaultMaxOpenConns 是连接池上限，见 Open 里的说明。取值远低于 PostgreSQL 默认的
// max_connections=100，同时远高于应用自身的嵌套取连接深度（启动期的 schema
// advisory lock 会在持有一条连接的同时让 seedBuiltins 另取连接），不会自锁。
const defaultMaxOpenConns = 32

// poolCapEnv / poolIdleCapEnv 让部署方在**不改代码**的前提下把池压下来。
//
// 动机是生产现场观测到的 `FATAL: sorry, too many clients already`（8121 次）：
// max_connections=100 是**全服务器共享**的额度，而 32 是**每个进程**的额度。
// 3 个进程同时在线就是 96 条，还没算 psql、reset-password.sh 和测试进程，于是
// 任何新连接（包括本来只想跑一条 SELECT 的生产客户端）都直接被拒——注意这是
// FATAL 不排队，连接池封顶能保护的那个"超额变慢"在这里完全不生效，因为池只约束
// 自己进程，约束不了别人把服务器占满。
//
// 所以默认值保持 32（单实例行为不变），但允许按实例数显式下调；配置为主机级而非
// 代码级，运维改环境变量就能在不动二进制的情况下把总占用拉回水位以下。
const (
	poolCapEnv     = "ARTEX_PG_MAX_OPEN_CONNS"
	poolIdleCapEnv = "ARTEX_PG_MAX_IDLE_CONNS"
)

// minOpenConns is the floor for the SQL connection pool. Open holds one
// dedicated *sql.Conn inside withSchemaMigrationLock while seedBuiltins queries
// via *sql.DB; allowing maxOpenConns == 1 guarantees a startup deadlock (F402 / B-37).
const minOpenConns = 2

// maxOpenConns 返回本进程的连接池上限。默认 defaultMaxOpenConns；环境变量可覆盖，
// 非法值（非正整数）忽略并保留默认，避免一个笔误把池设成 0 而让所有查询永久阻塞。
// 合法正整数低于 minOpenConns（如 1）时抬升至 minOpenConns，防止启动迁移锁自锁。
func maxOpenConns() int {
	v := defaultMaxOpenConns
	if raw := strings.TrimSpace(os.Getenv(poolCapEnv)); raw != "" {
		if n, err := strconv.Atoi(raw); err == nil && n > 0 {
			if n < minOpenConns {
				n = minOpenConns
			}
			v = n
		}
	}
	return v
}

// maxIdleConns 返回池里保留的空闲连接上限，默认跟随 maxOpenConns（这是 database/sql
// 的惯用取值：池封顶多少就允许缓存多少，避免稳态下反复重连）。可被环境变量单独下调，
// 用于把**空闲**连接尽快还给服务器而不影响并发上限。
func maxIdleConns() int {
	v := maxOpenConns()
	if raw := strings.TrimSpace(os.Getenv(poolIdleCapEnv)); raw != "" {
		if n, err := strconv.Atoi(raw); err == nil && n >= 0 {
			v = n
		}
	}
	return v
}

// applicationNameEnv 让每个实例在 pg_stat_activity 里带上可区分的标签。
//
// 没有它时 backend 的 application_name 是空串，`SELECT ... FROM pg_stat_activity`
// 无法回答"这 90 条连接是谁的"——运维只能看到一堆无标记连接把余量占满，
// 既不能判断该找哪个进程，也无法在事后确认某次连接耗尽是否与自己有关。
const applicationNameEnv = "ARTEX_PG_APP_NAME"

// applicationName 返回本进程写入 DSN 的 application_name。
//
// 默认值由可执行文件名推导，而不是一个固定字符串，原因是现场实测到的分布：
// 服务器上 `artex_fork_test2` 里 55 条空闲连接全部标着同一个 "artex"，与生产库的
// 32 条**无法区分**——恰恰失去了打标签的意义。测试二进制（db.test / server.test）
// 与生产进程（artex）本来就同名不同物，所以默认标签按进程名分开，一个固定常量
// 做不到这件事。ARTEX_PG_APP_NAME 仍可显式覆盖（多实例部署给每个实例起个唯一名）。
func applicationName() string {
	if v := strings.TrimSpace(os.Getenv(applicationNameEnv)); v != "" {
		return v
	}
	return defaultApplicationName()
}

// defaultApplicationName derives the tag from the running binary's name:
// "artex" for the service itself, "artex/db" for db.test, and so on. The tag is
// per-process only — it deliberately does not include the database name, so two
// processes running the same binary against different databases still share a tag.
func defaultApplicationName() string {
	base := filepath.Base(os.Args[0])
	if ext := filepath.Ext(base); ext != "" {
		base = strings.TrimSuffix(base, ext)
	}
	// selfupdate 的暂存件/备份件（artex.new / artex.old）就是同一个应用，只是
	// 换装过程中的临时名字。Windows 上它们带 .exe（见 selfupdate.ResolvePaths：
	// 先摘掉平台后缀再拼，两个平台命名对称），于是 ".exe" 已在上面被剥掉，
	// 剩下的 ".new"/".old" 要在这里再剥一层，标签才与 Unix 上一致（Unix 上
	// artex.new 的 Ext 恰好就是 ".new"，上面那一步已经剥掉了）。
	if v := strings.TrimSuffix(base, ".new"); v != base {
		base = v
	} else if v := strings.TrimSuffix(base, ".old"); v != base {
		base = v
	}
	if base == "" || base == "artex" {
		// Only the service binary itself (current / staged / backup) claims the bare
		// "artex" tag. A wider prefix match (HasPrefix) folded every artex-* build
		// back onto the production tag — artex_fork_test2, the very instance this
		// tagging was introduced for, stayed indistinguishable from the service in
		// pg_stat_activity (fix: F86 #4).
		return "artex"
	}
	return "artex/" + base
}

// withApplicationName 在 DSN 上补齐 application_name，保留调用方已显式设置的取值。
//
// 返回 (dsn, hint)：hint 非空表示 DSN 解析失败、原样返回，由 Open 的 Ping 去报真正
// 的错误；这里不能因为一个标签而把连接字符串弄坏。
//
// 走 DSN 而不是 `SET application_name` 的原因：database/sql 的连接是按需新建的，
// 只在第一条连接上 SET 会让后来新建的连接退回无标记状态（而且第一条连接可能已被
// ConnMaxLifetime/ConnMaxIdleTime 回收）。pgx 的 stdlib 支持连接串里的
// application_name，写进 DSN 才能保证**每一条**连接都带上。
func withApplicationName(dsn, appName string) (string, string) {
	if strings.TrimSpace(appName) == "" {
		return dsn, ""
	}
	if !strings.Contains(dsn, "://") {
		// keyword/value 形式的连接串另有一套语法，超出本函数的处理范围；原样返回，
		// 由调用方继续用没有标签的 DSN（宁可少一个标签，也不要改坏连接串）。
		return dsn, "application_name not injected: DSN is not a URL"
	}
	u, err := url.Parse(dsn)
	if err != nil {
		return dsn, "application_name not injected: DSN is unparseable"
	}
	q, qerr := url.ParseQuery(u.RawQuery)
	if qerr != nil {
		return dsn, "application_name not injected: query is unparseable"
	}
	if strings.TrimSpace(q.Get("application_name")) != "" {
		return dsn, "" // 调用方显式配置优先
	}
	q.Set("application_name", appName)
	u.RawQuery = q.Encode()
	return u.String(), ""
}

// schemaSearchPath is the search_path every connection of this process runs with.
//
// Why it must be pinned (F137/R78): the schema bundle and the runtime code address
// tables unqualified — 49 `CREATE TABLE IF NOT EXISTS`, the unqualified DDL around
// them, and 94 `'x'::regclass` guards. That is correct only while the ambient
// search_path happens to resolve to public first, and the ambient value is not
// something this application controls: an `ALTER ROLE artex SET search_path =
// pg_catalog`, the equivalent `ALTER DATABASE`, a PgBouncer that injects the
// parameter, or simply a schema named after the role are each enough. F138
// reproduced the consequence on an empty database: the *first* statement of the
// bundle dies with `permission denied to create "pg_catalog.companies_id_seq"`,
// the guards that follow report `relation "companies" does not exist`, and startup
// fails. Pinning it once here fixes every unqualified statement at once.
//
// Why "public" and NOT "public, pg_catalog". PostgreSQL already searches pg_catalog
// *before* the path when it is not named explicitly, so spelling it out last would
// demote it from implicit-first to explicitly-last and let a same-named function in
// public shadow the catalog. Measured on this cluster: with `search_path='public'`
// a public.upper() loses to pg_catalog.upper(); with `search_path='public,
// pg_catalog'` it wins. That is a silent change to how every expression in the
// application resolves, so the path here names only the schema that unqualified DDL
// must land in. `current_schema()` also stays public, which the notification index
// guard in schema.sql relies on.
//
// Why the DSN and not `SET`. A session-level SET only covers the connection that
// issued it; database/sql hands out further connections on demand and recycles
// them (ConnMaxLifetime/ConnMaxIdleTime), and those would silently revert to the
// ambient path — the same reasoning that puts application_name in the DSN above.
// A connection-string parameter is applied by the server to every backend as it
// starts, and it takes precedence over role/database settings (verified: with
// `ALTER ROLE ... SET search_path = pg_catalog` active, a connection carrying
// `options=-c search_path=public` still reports "public").
const schemaSearchPath = "public"

// withSearchPath pins the session search_path on the DSN, preserving whatever the
// caller already put in `options`.
//
// Returns (dsn, hint); a non-empty hint means the DSN was returned untouched and
// the caller should say so, exactly like withApplicationName. An explicit
// search_path in the caller's own DSN is respected rather than overridden — it is
// a deliberate configuration, not ambient injection — but it is reported, because
// that is also the one way the failure this function prevents can still be
// configured back in.
func withSearchPath(dsn, searchPath string) (string, string) {
	if strings.TrimSpace(searchPath) == "" {
		return dsn, ""
	}
	if !strings.Contains(dsn, "://") {
		// keyword/value form is out of scope here, same as application_name.
		return dsn, "search_path not pinned: DSN is not a URL"
	}
	u, err := url.Parse(dsn)
	if err != nil {
		return dsn, "search_path not pinned: DSN is unparseable"
	}
	q, qerr := url.ParseQuery(u.RawQuery)
	if qerr != nil {
		return dsn, "search_path not pinned: query is unparseable"
	}
	// F402 (B-37): Check explicit `?search_path=<schema>` parameter directly
	// (its value is the schema name, e.g. "custom", NOT the literal string
	// "search_path") in addition to `-c search_path=...` inside `options`.
	if existing := strings.TrimSpace(q.Get("search_path")); existing != "" {
		return dsn, "search_path not pinned: the DSN already sets search_path=" + existing
	}
	if existing := q.Get("options"); strings.Contains(existing, "search_path") {
		return dsn, "search_path not pinned: the DSN already sets it (" + existing + ")"
	}
	// `options` is a command line the server splits on spaces, so additional -c
	// settings must be appended with one, not merged as a query value.
	opt := "-c search_path=" + searchPath
	if cur := strings.TrimSpace(q.Get("options")); cur != "" {
		q.Set("options", cur+" "+opt)
	} else {
		q.Set("options", opt)
	}
	u.RawQuery = q.Encode()
	return u.String(), ""
}

// maxLifetime / maxIdleTime 是池里连接的寿命上限。
//
// maxIdleTime 让**空闲**连接到期后被真正关闭并还给 PostgreSQL：没有它时
// SetMaxIdleConns 会把连接一直留着（数据库/Firewall 侧先掐断就退化成坏连接，
// 且空闲连接永久占用 max_connections 额度）。maxIdleTime 必须明显小于 maxLifetime，
// 否则寿命上限先到、空闲回收等于没有生效。
const (
	maxLifetime = 30 * time.Minute
	maxIdleTime = 5 * time.Minute
)

var schemaDeadlockRetryDelays = [...]time.Duration{
	100 * time.Millisecond,
	250 * time.Millisecond,
	500 * time.Millisecond,
	time.Second,
}

type schemaExecer interface {
	ExecContext(context.Context, string, ...any) (sql.Result, error)
}

func isPostgresDeadlock(err error) bool {
	var pgErr *pgconn.PgError
	return errors.As(err, &pgErr) && pgErr.Code == "40P01"
}

func applySchemaWithRetry(ctx context.Context, execer schemaExecer, sleep func(time.Duration)) error {
	// Delegates to the shared helper so the retry policy lives in one place. The
	// delays stay schema-specific (longer than the runtime ones): a schema bundle
	// is one big multi-statement Exec that can only start over, whereas a runtime
	// write is cheap to replay, so the schema can afford to wait out a competing
	// bootstrap instead of failing the whole startup.
	return withDeadlockRetry(schemaDeadlockRetryDelays[:], sleep, func() error {
		_, err := execer.ExecContext(ctx, schemaSQL)
		return err
	})
}

// withSchemaMigrationLock pins the session-level lock to one checked-out
// connection. Running pg_advisory_lock through *sql.DB is incorrect because a
// later schema or unlock call may use a different pooled PostgreSQL session.
//
// Acquisition is a *non-blocking* poll (pg_try_advisory_lock) rather than a
// blocking pg_advisory_lock, and that is the whole fix for the concurrent-startup
// failure (F138/R78: two processes opening the same empty database, 1/2 succeeded
// with `ERROR: canceling statement due to lock timeout (SQLSTATE 55P03)`).
//
// Why blocking wait could not work: this cluster runs lock_timeout=15s, so the
// loser's wait was aborted after 15s while the winner was still inside its schema
// bootstrap (25s-155s measured on an empty database). Retrying the blocking wait
// would only have re-entered the same 15s guillotine, and the repo's existing
// 55P03 budget (lockTimeoutRetryDelays, 525ms total) cannot span a 70s bootstrap —
// it would have converted a 15s failure into a ~60s failure. A blocking wait also
// inherits statement_timeout (120s here) as a second, unrelated abort.
// pg_try_advisory_lock returns immediately and cannot be cancelled by either
// timeout, so the *application* decides how long to keep trying and what to say.
//
// Design preferred over "loser skips DDL": skipping is only safe if the witness
// can prove the schema it is about to query is complete, and it cannot. The bundle
// is idempotent but it is not atomic — it is one multi-statement simple-protocol
// Exec inside an implicit transaction (verified: a bundle failing part-way leaves
// zero of its objects), so a witness observes either "nothing yet" or "everything".
// A witness has no cheap way to tell those apart from the outside, and the
// obvious probe ('companies'::regclass, or a SET search_path=pg_catalog
// current_schema() filter) either relies on the very search_path this change is
// pinning or is simply wrong — `relname='x' AND nspname=current_schema()` returns
// false for a table that does not exist yet AND true for one that does, so it
// cannot distinguish "not migrated" from "migrated". Waiting for the lock instead
// needs no such proof: the waiter runs the identical idempotent bootstrap, which
// costs 0.8s on an already-migrated database and is the correct thing to do
// anyway. Correctness is decided by the lock, not by a heuristic observation.
//
// The action therefore always runs, exactly once, under the lock. It is not
// skipped when the schema turns out to be current: applySchemaWithRetry is what
// performs any *incremental* migration (the bundle carries ADD COLUMN / trigger /
// index guards, not just CREATE TABLE), and a process that skipped it because a
// sibling had locked the database could silently miss migrations added between
// releases — the class of bug that shows up much later as a missing column.
func withSchemaMigrationLock(ctx context.Context, sqlDB *sql.DB, action func(*sql.Conn) error) (err error) {
	return withSchemaMigrationLockWithin(ctx, sqlDB, schemaMigrationWaitBudget, schemaMigrationPollInterval, action)
}

// withSchemaMigrationLockWithin is the injectable core of the above: the budget
// and poll interval are parameters so tests can exercise the give-up path in
// milliseconds instead of waiting out schemaMigrationWaitBudget for real. The
// production entry point never passes anything else.
func withSchemaMigrationLockWithin(ctx context.Context, sqlDB *sql.DB, budget, poll time.Duration, action func(*sql.Conn) error) (err error) {
	conn, err := sqlDB.Conn(ctx)
	if err != nil {
		return err
	}
	defer conn.Close()

	deadline := time.Now().Add(budget)
	attempts := 0
	for {
		attempts++
		var got bool
		if err := conn.QueryRowContext(ctx, `SELECT pg_try_advisory_lock($1)`, schemaMigrationLockKey).Scan(&got); err != nil {
			return fmt.Errorf("advisory lock: %w", err)
		}
		if got {
			break
		}
		if !time.Now().Add(poll).Before(deadline) {
			return fmt.Errorf("%w (waited %s, %d attempts): another process is initializing this database",
				ErrSchemaMigrationTimeout, budget, attempts)
		}
		select {
		case <-ctx.Done():
			return fmt.Errorf("%w: %w", ErrSchemaMigrationTimeout, ctx.Err())
		case <-time.After(poll):
		}
	}

	defer func() {
		if _, unlockErr := conn.ExecContext(context.Background(), `SELECT pg_advisory_unlock($1)`, schemaMigrationLockKey); unlockErr != nil && err == nil {
			err = fmt.Errorf("advisory unlock: %w", unlockErr)
		}
	}()
	return action(conn)
}

// coordinateWithSchemaMigration makes long, multi-table archive transactions
// mutually exclusive with startup DDL while allowing ordinary runtime queries
// to continue normally.
func coordinateWithSchemaMigration(tx *sql.Tx) error {
	if _, err := tx.Exec(`SELECT pg_advisory_xact_lock($1)`, schemaMigrationLockKey); err != nil {
		return fmt.Errorf("coordinate with schema migration: %w", err)
	}
	return nil
}

// DSN resolves the PostgreSQL connection string and reports where it came from.
// Precedence: env ARTEX_PG_DSN > config file (config.json). There is no
// built-in default — it errors if neither source is configured.
func DSN() (dsn, source string, err error) {
	return config.PostgresDSN()
}

// DB wraps the shared *sql.DB. PG handles its own connection pool + concurrency
// (MVCC), so unlike the old SQLite store there is no process-wide write mutex.
//
// agentCache (F123) memoises GetAgentByKey. It is a pointer to a separate object
// rather than a mutex field so DB stays usable as a composite literal — several
// tests build `&DB{DB: conn}` to wrap an existing handle for lock-ordering work,
// and an embedded mutex would make those values illegal to copy.
type DB struct {
	*sql.DB
	agentCache *agentCacheState
	// spool is the F275 local overflow queue: when a write fails because
	// PostgreSQL is unreachable, the row is persisted to data/spool/ and replayed
	// once the server is back, instead of being dropped (R339: 28 rows lost during
	// a 52-minute outage). A pointer, for the same composite-literal reason as
	// agentCache, and spoolOnce makes attachment idempotent.
	spool     *spoolQueue
	spoolOnce sync.Once
	// F282: spool_replay_key 的建表记忆体。**必须按句柄**（见 db/spool.go 的
	// ensureSpoolReplayKey 注释）：跨句柄共享会把「这个库有幂等表」这个事实
	// 错误地套用到另一个库上。只缓存成功，失败不缓存。
	spoolSchemaMu  sync.Mutex
	spoolSchemaOK  bool
	spoolSchemaErr error
}

// ensureDatabase checks that the target database exists and, ONLY when the operator
// has explicitly opted in, creates it. dsn must be a postgres:// URL.
//
// Fail-closed by default (F158). Upstream created the database unconditionally, which
// looked harmless — the schema is idempotent, so the process comes up either way —
// but it erases the difference between the two situations that reach here:
//
//	(a) a genuine first deployment (fresh cluster, empty Docker volume): the database
//	    legitimately does not exist yet, and creating it is the whole point;
//	(b) a typo in `database.dbname` (or a DSN pointed at the wrong host/instance): the
//	    database does not exist because the operator named the wrong one.
//
// Under the old behaviour (b) took path (a): a new empty database was created, the
// idempotent schema was applied to it, and startup SUCCEEDED. The service ran against
// an empty database with no error and no log line, so the visible symptom was "all my
// data is gone" while the real data sat untouched in the correctly-named database.
// Nothing in the system could report it, because from every component's point of view
// nothing had failed. That asymmetry is what decides the default: a blocked first
// deployment costs one explicit opt-in (or one `CREATE DATABASE`), whereas a silently
// empty production costs an outage plus a mistaken data-loss incident.
//
// Opt in with config `database.auto_create: true` or ARTEX_PG_AUTO_CREATE=1; the
// creation is then announced on stderr, so an opted-in deployment still leaves a trace
// of having invented a database. See config.AutoCreateDatabase.
//
// The absent-database error carries SQLSTATE 3D000 (invalid_catalog_name), the code a
// real connection to a missing database produces. That is deliberate: it is exactly
// what this condition is, and it routes the failure through the existing
// deterministic-startup classifier (cmd/artex/startup_error.go) so the supervisor
// stops with exit 74 instead of relaunching forever against a permanent config error.
func ensureDatabase(dsn string) error {
	u, err := url.Parse(dsn)
	if err != nil {
		return nil // unparseable DSN — let the normal Open fail with a clear error
	}
	dbName := strings.TrimPrefix(u.Path, "/")
	if dbName == "" || dbName == "postgres" {
		return nil
	}
	// connect to the postgres maintenance database instead
	adminDSN := *u
	adminDSN.Path = "/postgres"
	admin, err := sql.Open("pgx", adminDSN.String())
	if err != nil {
		return nil // best-effort; let Open surface the real error
	}
	defer admin.Close()
	if err := admin.Ping(); err != nil {
		return nil
	}
	var exists bool
	err = admin.QueryRow(`SELECT true FROM pg_database WHERE datname=$1`, dbName).Scan(&exists)
	// Only sql.ErrNoRows means "the database is absent". Any other error (permission
	// denied, cancelled query, reset connection) leaves exists=false as well, and
	// treating that as absent turns a recoverable connection hiccup into a spurious
	// CREATE DATABASE that fails with 42P04 duplicate_database — an error that names
	// the wrong root cause. Stay best-effort and let Open surface the real failure.
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return nil
	}
	if exists {
		return nil
	}
	if !config.AutoCreateDatabase() {
		// The diagnostic names the database and both ways to opt in, because the two
		// causes above are indistinguishable from here: this function cannot tell "you
		// are deploying for the first time" from "you misspelled the name". Only the
		// operator knows, so the message must let them decide without reading the code.
		// The name is NOT secret (it is already in the DSN and in the config file) and
		// it is the single most useful fact for spotting a typo, so it is printed as is;
		// no credential is included — the DSN itself is never echoed here.
		return fmt.Errorf("数据库 %q 不存在，已拒绝自动创建（fail-closed）：%w",
			dbName, &pgconn.PgError{
				Severity: "FATAL",
				Code:     "3D000",
				Message: fmt.Sprintf("database %q does not exist; refusing to create it implicitly. "+
					"若库名拼写有误，请修正 database.dbname / ARTEX_PG_DSN；"+
					"若这确实是首次部署，请显式开启自动建库：config.json 设 database.auto_create=true，或设 ARTEX_PG_AUTO_CREATE=1",
					dbName),
			})
	}
	// Opted in: create it, but say so. Under the old unconditional behaviour the
	// creation was silent, which is precisely how a wrong database name stayed
	// invisible for as long as the process kept running.
	fmt.Fprintf(os.Stderr, "[pg] auto_create 已开启：数据库 %q 不存在，正在创建（若这不是首次部署，请立即核对 database.dbname）\n", dbName)
	// F402 (B-37): Properly quote database identifier via pgx.Identifier.Sanitize.
	if _, err := admin.Exec(`CREATE DATABASE ` + pgx.Identifier{dbName}.Sanitize()); err != nil {
		// F141: two processes starting for the first time against a database
		// that does not exist yet can both pass the SELECT above and both run
		// CREATE DATABASE; the loser gets 42P04 duplicate_database (SQLSTATE
		// 23505 via pgx's error code, or the "already exists" text). That is
		// not a failure — the other process won the race and the database now
		// exists, which is exactly the postcondition this function promises.
		// Returning the error here turned a benign startup race into a
		// permanent failure, because 23505/42P04 are not in the transient set
		// (see cmd/artex/startup_error.go), so the supervisor would not retry.
		if errors.Is(err, sql.ErrNoRows) || isDuplicateDatabaseErr(err) {
			return nil
		}
		return fmt.Errorf("create database %q: %w", dbName, err)
	}
	return nil
}

// isDuplicateDatabaseErr reports whether err means "the database already exists",
// which for ensureDatabase is success rather than failure. It matches on the
// SQLSTATE (42P04 duplicate_database or 23505 unique_violation on pg_database
// during concurrent CREATE DATABASE) when the driver exposes one, and falls back
// to the message text so a non-pgx driver still behaves correctly.
func isDuplicateDatabaseErr(err error) bool {
	if err == nil {
		return false
	}
	var pgErr interface{ SQLState() string }
	if errors.As(err, &pgErr) {
		switch pgErr.SQLState() {
		case "42P04", "23505":
			return true
		}
	}
	return strings.Contains(err.Error(), "already exists")
}

// Open connects, applies the schema (idempotent), and seeds builtin rows.
func Open(dsn string) (*DB, error) {
	if err := ensureDatabase(dsn); err != nil {
		return nil, err
	}
	// Tag every backend this process opens so pg_stat_activity can attribute it.
	// Best-effort: a DSN we cannot rewrite is still perfectly usable, and Ping
	// below reports any real connection problem with its own message.
	taggedDSN, tagHint := withApplicationName(dsn, applicationName())
	if tagHint != "" {
		fmt.Fprintf(os.Stderr, "[pg] %s\n", tagHint)
	}
	// Pin search_path on every connection (see schemaSearchPath). Applied to the
	// already-tagged DSN so the two DSN rewrites compose instead of clobbering.
	taggedDSN, spHint := withSearchPath(taggedDSN, schemaSearchPath)
	if spHint != "" {
		fmt.Fprintf(os.Stderr, "[pg] %s\n", spHint)
	}
	sqlDB, err := sql.Open("pgx", taggedDSN)
	if err != nil {
		return nil, err
	}
	// database/sql 默认不限制连接数：池里没有空闲连接时会无条件新建，一路顶到
	// PostgreSQL 的 max_connections（默认 100）才被拒，于是高峰期的查询拿到的是
	// `FATAL: sorry, too many clients already` 这种**错误**。封顶之后超额查询改为
	// 排队等待空闲连接——同样的负载下变成变慢而不是报错，调用方不必再去区分
	// "读不到"和"没有"。上限要留出余量给 psql / reset-password.sh 以及可能并存的
	// 其他实例；多实例部署或 max_connections 调低过时用 ARTEX_PG_MAX_OPEN_CONNS
	// 下调本进程配额，不要反过来调大——32 是**每进程**额度，几个进程就能把服务器
	// 100 的总额度占满，届时新连接（含只跑一条 SELECT 的客户端）会被 FATAL 直接拒。
	openConns, idleConns := maxOpenConns(), maxIdleConns()
	sqlDB.SetMaxOpenConns(openConns)
	sqlDB.SetMaxIdleConns(idleConns)
	// 寿命 + 空闲回收：maxIdleTime 到期后连接会被真正关闭并归还给 PostgreSQL。
	// 只设 maxLifetime 不够——30 分钟内没有任何流量的池会一直攥着空闲连接不放，
	// 这些连接在 pg_stat_activity 里就是"idle"且长期占着 max_connections 额度；
	// 配上 application_name 后它们至少是可归属的，maxIdleTime 则让它们能被收回。
	sqlDB.SetConnMaxLifetime(maxLifetime)
	sqlDB.SetConnMaxIdleTime(maxIdleTime)
	if err := sqlDB.Ping(); err != nil {
		sqlDB.Close()
		return nil, fmt.Errorf("ping postgres (%s): %w", config.Redact(dsn), err)
	}
	d := &DB{DB: sqlDB, agentCache: newAgentCacheState()}
	// pgx runs multi-statement Exec via the simple protocol when there are no args.
	// Keep the dedicated lock connection checked out until both DDL and seeding
	// finish so concurrent application instances cannot initialize out of order.
	err = withSchemaMigrationLock(context.Background(), sqlDB, func(conn *sql.Conn) error {
		if err := applySchemaWithRetry(context.Background(), conn, time.Sleep); err != nil {
			return fmt.Errorf("apply schema: %w", err)
		}
		if err := d.seedBuiltins(); err != nil {
			return fmt.Errorf("seed builtins: %w", err)
		}
		return nil
	})
	if err != nil {
		sqlDB.Close()
		return nil, err
	}
	return d, nil
}

// builtinAgent describes one of the fixed agents and its prompt-variable catalog.
type builtinAgent struct {
	key, name, role, desc string
	vars                  []promptVar
	interactiveShell      bool // 建行时的默认交互式 shell 开关；ON CONFLICT 不覆盖用户后续手动开关
	runSeconds            *int // 建行时的单次 run 墙钟上限(秒)；nil=用种子默认(1200)，0=不限时
}

type promptVar struct{ name, desc, example, source string }

// intp 返回 v 的指针，用于给 builtinAgent 可选字段(如 runSeconds)显式取值。
func intp(v int) *int { return &v }

// builtinAgents mirrors docs §5(a). 内置工具不入库；这里只 seed agent + 变量目录。
// 注：planner/worker/mainagent/auto 的交互式 shell 默认由下方 interactive_shell_default_v1
// 块统一置 true（尊重后续 toggle）；这里的 interactiveShell 只给需要「建行即默认开」的新 agent。
var builtinAgents = []builtinAgent{
	{"goals", "目标拆解", "goals", "把渗透任务目标拆解成若干独立、可验证的子目标。", []promptVar{
		{"EngagementDescription", "任务描述（测试对象/背景）", "测试 example.com 站点", "exploration"},
		// Now 是全局 runtime 变量(见 server.globalPromptVars),不再在各 agent 目录里
		// 重复定义,否则 withGlobalVars 追加时会与全局项撞名。
	}, false, nil},
	{"planner", "规划", "planner", "读取态势、判定目标，只在确有未覆盖的新方向时补充探索意图（每任务一个规划循环）。", []promptVar{
		{"Goal", "任务总目标", "拿下 example.com 的管理员权限", "exploration"},
		{"AssetSummary", "资产计数/类型分布摘要(可选)", "domain:3 ip:5 site:2", "distilled"},
	}, false, nil},
	{"mainagent", "主", "main", "人机接口：观察进展，把人的意图落成 hint 或高优先级意图。", []promptVar{
		{"Goal", "当前任务目标", "拿下 example.com 的管理员权限", "exploration"},
		{"AssetSummary", "开局态势摘要(可选)", "domain:3 ip:5", "distilled"},
		{"FindingsSummary", "已确认漏洞摘要(可选)", "high:1 medium:2", "distilled"},
	}, false, nil},
	{"worker", "执行", "worker", "领取一条意图执行，把发现的事实/漏洞写回知识图谱后停止。", []promptVar{
		{"ProxyAddr", "记录代理地址(驱动 if 双文案)", "127.0.0.1:8080", "runtime"},
		{"WorkerName", "worker 自我标识(可选)", "worker-1", "runtime"},
	}, false, nil},
	// Auto:内置「平台操作」agent。不参与渗透编排循环,经对话页驱动,用工具操作平台。
	{"auto", "Auto", "assistant", "平台操作助手：用工具管理任务(建/看/暂停/给提示)与资产，并可创建/修改 skill、自定义工具、MCP。", nil, false, nil},
	// 渗透测试:内置「独立渗透」agent。经对话页驱动,一人从侦察到收尾走完整条渗透链,自己规划自己执行自己验证。默认开启交互式 shell。
	{"pentest", "渗透测试", "assistant", "独立渗透 agent：一人从侦察→找攻击面→深入利用→验证→收尾走完整条链，自己规划、自己执行、自己对抗式验证。", nil, true, intp(0)},
	// 通用 24h 自主工作模式 (F403 Dual-Mode): 5 个独立内置 agent,与安全渗透模式完全隔离。
	{"general_goals", "目标拆解（通用）", "goals", "把通用工作任务拆解为独立、可验收的里程碑目标并抽取操作边界约束。", []promptVar{
		{"EngagementDescription", "任务描述（项目背景/资料/要求）", "调研并产出技术选型报告", "exploration"},
	}, false, nil},
	{"general_planner", "规划（通用）", "planner", "24h 自主任务总规划者：读取态势与交付物、派发并行工作流、纠偏并验收里程碑目标。", []promptVar{
		{"Goal", "任务总目标", "完成代码重构并输出测试报告", "exploration"},
	}, false, nil},
	{"general_mainagent", "主控（通用）", "main", "通用任务人机协作接口：汇报进展与交付物，把操作员指令落成提示、任务流、纠偏或新里程碑。", []promptVar{
		{"Goal", "当前任务目标", "完成代码重构并输出测试报告", "exploration"},
	}, false, nil},
	{"general_worker", "执行（通用）", "worker", "领取一条子任务工作流并执行（代码/调研/数据/文档），落盘产物并写回交付物与结论后停止。", []promptVar{
		{"WorkerName", "worker 自我标识(可选)", "worker-1", "runtime"},
	}, true, nil},
	{"general_assistant", "通用自主助手", "assistant", "独立通用工作助手：通过对话页直接完成软件工程、深度调研、数据分析与文档产出。", nil, true, intp(0)},
}

// seedBuiltins inserts the fixed built-in agents and their variable catalog (idempotent).
func (d *DB) seedBuiltins() error {
	for _, a := range builtinAgents {
		var agentID int64
		err := d.QueryRow(`
INSERT INTO agents(key, name, description, role, builtin, enabled, interactive_shell, run_seconds)
VALUES ($1, $2, NULLIF($3,''), $4, true, true, $5, COALESCE($6, 1200))
ON CONFLICT (key) DO UPDATE SET name = EXCLUDED.name, description = EXCLUDED.description
RETURNING id`, a.key, a.name, a.desc, a.role, a.interactiveShell, a.runSeconds).Scan(&agentID)
		if err != nil {
			return fmt.Errorf("agent %s: %w", a.key, err)
		}
		// F123: seeds/upserts agents rows. Drop anything cached before this
		// point so a read that preceded seeding cannot mask the new row.
		d.InvalidateAgentCache()
		for _, v := range a.vars {
			if _, err := d.Exec(`
INSERT INTO agent_prompt_vars(agent_id, var_name, description, example, source)
VALUES ($1, $2, $3, $4, $5)
ON CONFLICT (agent_id, var_name) DO UPDATE
  SET description = EXCLUDED.description, example = EXCLUDED.example, source = EXCLUDED.source`,
				agentID, v.name, v.desc, v.example, v.source); err != nil {
				return fmt.Errorf("agent %s var %s: %w", a.key, v.name, err)
			}
		}
	}
	// Drop catalog entries for variables that were renamed, so the white-list no
	// longer advertises a name templates can't resolve (EngagementTitle→Description).
	// 'Now' 从各 agent 目录提升为全局 runtime 变量后,旧库里 goals 仍残留一条 'Now'
	// 会与全局项撞名(前端变量列表 key 重复);一并清掉。
	//
	// OCR 缺陷 21：这里原先没有任何 agent 范围限定，每次启动都无条件执行。用户自建
	// 的 agent 里若正好有叫 Now / EngagementTitle / CoverageGaps 的变量，会被一起
	// 删掉；用户重新添加后下次重启又被清空，且无从知道是谁删的。这些名字是「内置
	// agent 目录里被改名/提升的遗留项」，所以只清理内置 agent（agents.builtin）。
	if _, err := d.Exec(`DELETE FROM agent_prompt_vars
WHERE var_name IN ('EngagementTitle', 'CoverageGaps', 'Now')
  AND agent_id IN (SELECT id FROM agents WHERE builtin)`); err != nil {
		return fmt.Errorf("cleanup renamed vars: %w", err)
	}
	// Default-on interactive_shell for the runtime agents (planner/worker/mainagent/auto)
	// ONCE — respects a later user toggle-off (guarded by a settings flag). goals(one-shot
	// decomposer) stays off. Runs after the column exists (schema applied before seed).
	// F402 (B-36): Propagate GetSetting/SetSetting errors and run atomically in one tx
	// so transient DB errors can never re-run the seed and clobber user toggles.
	if ran, err := d.runOnceSeedTx("interactive_shell_default_v1", "true", func(tx *sql.Tx) error {
		if _, err := tx.Exec(`UPDATE agents SET interactive_shell=true WHERE key IN ('planner','worker','mainagent','auto')`); err != nil {
			return fmt.Errorf("seed interactive_shell defaults: %w", err)
		}
		return nil
	}); err != nil {
		return fmt.Errorf("seed interactive_shell defaults: %w", err)
	} else if ran {
		d.InvalidateAgentCache() // F123: flips interactive_shell for 4 agents
	}
	// F403: Default-on interactive_shell for general_planner & general_mainagent
	// ONCE (general_worker & general_assistant already default to true on insert),
	// respecting later user toggles and never touching security agents.
	if ran, err := d.runOnceSeedTx("general_interactive_shell_v1", "true", func(tx *sql.Tx) error {
		if _, err := tx.Exec(`UPDATE agents SET interactive_shell=true WHERE key IN ('general_planner','general_mainagent')`); err != nil {
			return fmt.Errorf("seed general interactive_shell defaults: %w", err)
		}
		return nil
	}); err != nil {
		return fmt.Errorf("seed general interactive_shell defaults: %w", err)
	} else if ran {
		d.InvalidateAgentCache()
	}
	// Seed the built-in browser (Playwright) MCP once — DISABLED by default (用户
	// 需要时自行启用), no proxy by default. The traffic-capture toggle injects/strips
	// the recording proxy + CA at runtime (server.Manager.syncBrowserMCPProxy).
	// Insert only if absent so we never clobber user edits (args/env/enabled/
	// visibility) on restart.
	if _, err := d.Exec(`
INSERT INTO mcp_servers(name, transport, command, args, env, enabled)
VALUES ('browser', 'stdio', 'npx', $1, '{}', false)
ON CONFLICT (name) DO NOTHING`,
		`["@playwright/mcp","--headless"]`); err != nil {
		return fmt.Errorf("seed browser mcp: %w", err)
	}
	// NOTE: the placeholder ScopeSentry data-source MCP (empty URL + empty X-API-Key,
	// disabled) is seeded directly in schema.sql §F so a raw `psql < schema.sql` init
	// also gets it. schema.sql is Exec'd on every startup, so it stays idempotent.
	if err := d.seedBuiltinSkillVisibility(); err != nil {
		return fmt.Errorf("seed skill visibility: %w", err)
	}
	if err := d.seedDefaultInterceptRules(); err != nil {
		return fmt.Errorf("seed intercept rules: %w", err)
	}
	if err := d.seedDefaultInterceptRulesV2(); err != nil {
		return fmt.Errorf("seed intercept rules v2: %w", err)
	}
	if err := d.seedDefaultInterceptRulesV3(); err != nil {
		return fmt.Errorf("seed intercept rules v3: %w", err)
	}
	if err := d.seedDefaultAssetInterceptRules(); err != nil {
		return fmt.Errorf("seed asset intercept rules: %w", err)
	}
	if err := d.seedDefaultAssetInterceptRulesV2(); err != nil {
		return fmt.Errorf("seed asset intercept rules v2: %w", err)
	}
	if err := d.seedDefaultAssetInterceptRulesV3(); err != nil {
		return fmt.Errorf("seed asset intercept rules v3: %w", err)
	}
	if err := d.seedBuiltinPromptTemplates(); err != nil {
		return fmt.Errorf("seed prompt templates: %w", err)
	}
	return nil
}

// assetInterceptRuleSeed is one built-in row of asset_intercept_rules.
type assetInterceptRuleSeed struct {
	kind    string
	pattern string
	note    string
}

// builtinAssetInterceptRulesV1 is the original built-in blocklist: fuzzy domain
// matches for government / education sites.
var builtinAssetInterceptRulesV1 = []assetInterceptRuleSeed{
	{"fuzzy_domain", ".gov", "[内置] 政府网站 (.gov)"},
	{"fuzzy_domain", ".gov.cn", "[内置] 政府网站 (.gov.cn)"},
	{"fuzzy_domain", ".edu", "[内置] 教育网站 (.edu)"},
	{"fuzzy_domain", ".edu.cn", "[内置] 教育网站 (.edu.cn)"},
}

// builtinAssetInterceptRulesV2 is the address-range half of the built-in
// blocklist: segments that must not be attack targets by default.
//
// Why this exists (F136 / R76): the gate's entire rule set comes from
// asset_intercept_rules, and the seed used to write only the four fuzzy_domain
// rows above. A fresh deployment therefore had no cidr rule at all, so
// http://127.0.0.1/ and http://2130706433/ (== 127.0.0.1 in inet_aton form,
// which curl and the browser resolve) passed the write gate and landed in the DB.
// The authorization boundary the gate is supposed to enforce did not exist on a
// new install, and DOCS claiming "cidr 127.0.0.0/8 blocks it" had no data behind
// them.
//
// Which ranges, and why not more:
//   - Loopback (v4+v6), IPv4 link-local — where the cloud metadata endpoint
//     169.254.169.254 lives — unspecified and multicast. These are exactly the
//     segments notify.isBlockedDialIP rejects, so both guards now agree.
//   - 169.254.0.0/16 rather than 169.254.169.254/32: the metadata endpoint sits
//     at other addresses on some clouds, and the whole link-local prefix is
//     unusable for real targets anyway.
//   - RFC1918 (10/8, 172.16/12, 192.168/16) is deliberately NOT blocked.
//     Internal hosts are legitimate pentest targets, and there is no guarantee a
//     customer's "public" range is not one of these. notify/http.go made the same
//     call for the same reason. Operators who do want them blocked add cidr rules
//     in the UI: this is a seed, not a policy lock, and every row stays editable.
var builtinAssetInterceptRulesV2 = []assetInterceptRuleSeed{
	{"cidr", "127.0.0.0/8", "[内置] 回环地址 (IPv4)"},
	{"cidr", "::1/128", "[内置] 回环地址 (IPv6)"},
	// The loopback *name* is not an address, so no cidr rule can cover it — and
	// `localhost` reaches exactly the same 127.0.0.1 the rule above blocks, so
	// leaving it open would be a one-word bypass of the boundary this seed is
	// fixing. exact_domain (not fuzzy_domain) keeps it precise: only the literal
	// name is blocked, so host names that merely contain it still pass.
	// A trailing dot (`localhost.`) is the same name — the matcher strips one dot
	// before comparing (F160), so no `localhost.` row is needed here.
	{"exact_domain", "localhost", "[内置] 本机回环名 (localhost)"},
	{"cidr", "169.254.0.0/16", "[内置] 链路本地/云元数据 (169.254.169.254)"},
	builtinIPv6LinkLocalRule,
	{"cidr", "0.0.0.0/8", "[内置] 未指定地址"},
	{"cidr", "224.0.0.0/4", "[内置] 组播地址"},
	{"cidr", "ff00::/8", "[内置] 组播地址 (IPv6)"},
}

// builtinIPv6LinkLocalRule is the IPv6 link-local row, named so that the v2 seed
// (fresh installs, one shot) and the v3 migration seed (databases whose v2 marker
// is already 'done') can never drift apart — a single literal, two delivery paths.
//
// F160/R108: `169.254.0.0/16` covers only the IPv4 link-local space, so `fe80::1`
// — the same "valid on the local link only" segment, and the range any interface
// scan hits — passed the gate untouched. It is a *property of the address*, not a
// relation to some rule pattern, so unlike the trailing-dot and `::` cases it
// cannot be fixed by normalising a candidate in the matcher: with no rule in the
// table there is nothing to normalise against. Hence a rule. fe80::/10 is the
// whole IPv6 link-local prefix (RFC 4291), and exactly the segment
// notify.isBlockedDialIP already rejects — the two guards agree again.
var builtinIPv6LinkLocalRule = assetInterceptRuleSeed{"cidr", "fe80::/10", "[内置] 链路本地地址 (IPv6)"}

// builtinAssetInterceptRulesV3 is the migration vector for rows added to v2 after
// v2 had already shipped.
//
// Why a third list instead of just editing v2: seedDefaultAssetInterceptRulesV2
// writes its marker once and never re-checks the rows, so every database that has
// already been started (i.e. every existing deployment, including the one R107
// audited) has `asset_intercept_default_rules_v2 = done` and would never receive a
// row appended to v2. Rows here are re-offered under their own marker, which is
// absent on old databases, so they land on existing installs without resurrecting
// anything an operator deliberately deleted (the NOT EXISTS/idempotency rules are
// the same as every other seed). Same reasoning as v2's own comment, mirrored.
var builtinAssetInterceptRulesV3 = []assetInterceptRuleSeed{builtinIPv6LinkLocalRule}

// runOnceSeedTx runs fn and writes settings(key)=doneVal atomically inside one
// transaction if the marker is not already set to doneVal. Returns ran=true when
// fn executed and committed. Any read/write error propagates immediately (F402 / B-36).
func (d *DB) runOnceSeedTx(key, doneVal string, fn func(*sql.Tx) error) (bool, error) {
	tx, err := d.Begin()
	if err != nil {
		return false, err
	}
	defer tx.Rollback() //nolint:errcheck
	var v string
	err = tx.QueryRow(`SELECT value FROM settings WHERE key=$1`, key).Scan(&v)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return false, fmt.Errorf("read seed marker %q: %w", key, err)
	}
	if err == nil && v == doneVal {
		return false, nil
	}
	if err := fn(tx); err != nil {
		return false, err
	}
	if _, err := tx.Exec(`
INSERT INTO settings(key, value) VALUES ($1, $2)
ON CONFLICT (key) DO UPDATE SET value = EXCLUDED.value, updated_at = now()`, key, doneVal); err != nil {
		return false, fmt.Errorf("write seed marker %q: %w", key, err)
	}
	if err := tx.Commit(); err != nil {
		return false, err
	}
	return true, nil
}

// insertAssetInterceptRules inserts built-in rows, skipping any (kind,pattern)
// that is already present. Kept as a method wrapper for direct test coverage.
func (d *DB) insertAssetInterceptRules(rules []assetInterceptRuleSeed) error {
	tx, err := d.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback() //nolint:errcheck
	if err := insertAssetInterceptRulesTx(tx, rules); err != nil {
		return err
	}
	return tx.Commit()
}

// insertAssetInterceptRulesTx inserts built-in rows inside tx, skipping any
// (kind,pattern) that is already present.
func insertAssetInterceptRulesTx(tx *sql.Tx, rules []assetInterceptRuleSeed) error {
	for _, r := range rules {
		if _, err := tx.Exec(`
INSERT INTO asset_intercept_rules(enabled, kind, pattern, note, builtin)
SELECT true, $1, $2, $3, true
WHERE NOT EXISTS (
  SELECT 1 FROM asset_intercept_rules WHERE kind = $1 AND pattern = $2)`,
			r.kind, r.pattern, r.note); err != nil {
			return fmt.Errorf("asset rule %q: %w", r.pattern, err)
		}
	}
	return nil
}

// seedDefaultAssetInterceptRules inserts the built-in asset blocklist
// (government / education domains) once on first startup. Gated by a settings
// flag so a user's later disable/delete is never resurrected on restart — same
// policy as the intercept-rule seed.
func (d *DB) seedDefaultAssetInterceptRules() error {
	_, err := d.runOnceSeedTx("asset_intercept_default_rules_v1", "done", func(tx *sql.Tx) error {
		return insertAssetInterceptRulesTx(tx, builtinAssetInterceptRulesV1)
	})
	return err
}

// seedDefaultAssetInterceptRulesV2 adds the v2 address-range blocklist (see
// builtinAssetInterceptRulesV2).
//
// Separate flag on purpose: databases created before v2 already have v1 marked
// "done", so extending v1's list would never reach them — which is precisely the
// fresh-deploy gap R76 found. An operator who turns these rules off keeps them
// off, because the flag is written once and never re-checked against the rows.
func (d *DB) seedDefaultAssetInterceptRulesV2() error {
	_, err := d.runOnceSeedTx("asset_intercept_default_rules_v2", "done", func(tx *sql.Tx) error {
		return insertAssetInterceptRulesTx(tx, builtinAssetInterceptRulesV2)
	})
	return err
}

// seedDefaultAssetInterceptRulesV3 delivers rows appended to the built-in list
// after v2 had already been seeded everywhere (see builtinAssetInterceptRulesV3).
//
// The v2 flag is "done" on every database that has ever started, so a row added to
// v2 today reaches only brand-new installs. This seed carries the same row under a
// fresh marker, which no existing database has, so the fix lands on deployments
// that are already running. It is not a "re-seed everything": v3 holds only the
// rows that must reach old databases, and the inserted row stays deletable and
// editable like every other built-in row.
func (d *DB) seedDefaultAssetInterceptRulesV3() error {
	_, err := d.runOnceSeedTx("asset_intercept_default_rules_v3", "done", func(tx *sql.Tx) error {
		return insertAssetInterceptRulesTx(tx, builtinAssetInterceptRulesV3)
	})
	return err
}

// builtinSkillVisibility maps a shipped skill's directory name → the built-in
// agent keys that should see it by default. The skill FILES themselves live on the
// filesystem (SkillDir, loaded by norma at runtime); DB only carries this visibility
// binding. Skills omitted here (e.g. playwright-cli, scopesentry) ship invisible by
// default — the user turns them on per-agent when needed. scopesentry additionally
// declares `mcps: ScopeSentry`, which only takes effect once it's made visible and
// that MCP is enabled/configured.
var builtinSkillVisibility = map[string][]string{
	"api-recon": {"auto", "pentest", "worker"},
}

// seedBuiltinSkillVisibility binds the shipped built-in skills to their default
// agents. Insert-if-absent (ON CONFLICT DO NOTHING) so a user's later toggle-off is
// never resurrected on restart — matches the browser-MCP / intercept-rule seed policy.
func (d *DB) seedBuiltinSkillVisibility() error {
	for skillName, agentKeys := range builtinSkillVisibility {
		for _, key := range agentKeys {
			if _, err := d.Exec(`
INSERT INTO agent_skill_visibility(agent_id, skill_name, enabled)
SELECT id, $2, true FROM agents WHERE key=$1
ON CONFLICT (agent_id, skill_name) DO NOTHING`, key, skillName); err != nil {
				return fmt.Errorf("skill %s → agent %s: %w", skillName, key, err)
			}
		}
	}
	return nil
}

// seedDefaultInterceptRules inserts built-in safety intercept rules once on
// first startup. The seed is gated by a settings flag so user edits (disable,
// delete, re-order) are never overwritten on subsequent restarts.
func (d *DB) seedDefaultInterceptRules() error {
	type rule struct {
		name     string
		target   string // tool_name | tool_input
		typ      string // string | regex
		pattern  string
		action   string
		message  string
		priority int
	}
	rules := []rule{
		// ── 系统破坏性命令 (priority 100) ──────────────────────────────────
		{
			name:     "[内置] 递归强制删除 rm -rf",
			target:   "tool_input",
			typ:      "regex",
			pattern:  `(?i)\brm\b.{0,80}(?:-[a-z]*r[a-z]*f[a-z]*|-[a-z]*f[a-z]*r[a-z]*|--recursive|--no-preserve-root)`,
			action:   "deny",
			message:  "禁止执行递归强制删除（rm -rf / rm --recursive），可能永久损坏系统或靶机环境",
			priority: 100,
		},
		{
			name:     "[内置] 删除系统关键目录",
			target:   "tool_input",
			typ:      "regex",
			pattern:  `\brm\b[^"'\n]{0,60}["'\s](/|/etc|/bin|/usr|/boot|/var|/lib|/sys|/proc|/dev|/sbin|/root)`,
			action:   "deny",
			message:  "禁止删除系统关键路径",
			priority: 100,
		},
		{
			name:     "[内置] 磁盘格式化 mkfs",
			target:   "tool_input",
			typ:      "regex",
			pattern:  `\bmkfs\b`,
			action:   "deny",
			message:  "禁止格式化磁盘（mkfs）",
			priority: 100,
		},
		{
			name:     "[内置] 覆写磁盘设备 dd",
			target:   "tool_input",
			typ:      "regex",
			pattern:  `\bdd\b[^|\n]{0,100}\bof=\s*/dev/[a-zA-Z]`,
			action:   "deny",
			message:  "禁止使用 dd 覆写磁盘设备",
			priority: 100,
		},
		{
			name:     "[内置] Fork 炸弹",
			target:   "tool_input",
			typ:      "regex",
			pattern:  `:\(\)\s*\{[^}]*:\|:`,
			action:   "deny",
			message:  "禁止执行 Fork 炸弹",
			priority: 100,
		},
		{
			name:     "[内置] 关机 / 重启",
			target:   "tool_input",
			typ:      "regex",
			pattern:  `\b(?:shutdown|reboot|halt|poweroff|init\s+[06])\b`,
			action:   "deny",
			message:  "禁止执行关机或重启命令",
			priority: 100,
		},
		{
			name:     "[内置] 杀死全部进程",
			target:   "tool_input",
			typ:      "regex",
			pattern:  `\bkill\s+-9\s+-1\b|\bkillall\s+-9\b`,
			action:   "deny",
			message:  "禁止 kill -9 -1 或 killall -9（杀死所有进程）",
			priority: 100,
		},
		{
			name:     "[内置] 磁盘擦除 shred / wipe",
			target:   "tool_input",
			typ:      "regex",
			pattern:  `\b(?:shred|wipe)\b[^|\n]{0,80}/dev/[a-zA-Z]`,
			action:   "deny",
			message:  "禁止对磁盘设备执行 shred/wipe 擦除",
			priority: 100,
		},
		{
			name:     "[内置] 清空防火墙规则",
			target:   "tool_input",
			typ:      "regex",
			pattern:  `\biptables\s+(?:-F|--flush)\b|\bnft\s+flush\s+ruleset\b`,
			action:   "deny",
			message:  "禁止清空防火墙规则（iptables -F / nft flush）",
			priority: 100,
		},
		// ── 数据库破坏性操作 (priority 90) ─────────────────────────────────
		{
			name:     "[内置] SQL DROP DATABASE / TABLE / SCHEMA",
			target:   "tool_input",
			typ:      "regex",
			pattern:  `(?i)\bDROP\s+(?:DATABASE|TABLE|SCHEMA|INDEX|VIEW|TABLESPACE|USER|ROLE)\b`,
			action:   "deny",
			message:  "禁止执行 DROP 操作，可能不可逆地销毁数据库对象",
			priority: 90,
		},
		{
			name:     "[内置] SQL TRUNCATE",
			target:   "tool_input",
			typ:      "regex",
			pattern:  `(?i)\bTRUNCATE\s+(?:TABLE\s+)?\w`,
			action:   "deny",
			message:  "禁止执行 TRUNCATE，可能清空数据表所有数据",
			priority: 90,
		},
		{
			name:     "[内置] MongoDB drop / dropDatabase",
			target:   "tool_input",
			typ:      "regex",
			pattern:  `(?i)\.(?:dropDatabase|dropCollection|drop)\s*\(`,
			action:   "deny",
			message:  "禁止执行 MongoDB drop 操作",
			priority: 90,
		},
		{
			name:     "[内置] Redis FLUSHALL / FLUSHDB",
			target:   "tool_input",
			typ:      "regex",
			pattern:  `(?i)\b(?:FLUSHALL|FLUSHDB)\b`,
			action:   "deny",
			message:  "禁止执行 Redis FLUSHALL / FLUSHDB，可能清空全部缓存数据",
			priority: 90,
		},
		// ── HTTP 破坏性请求 (priority 80) ──────────────────────────────────
		// Agent 发送 DELETE 请求的三种常见方式：
		//   1. curl -X DELETE / --request DELETE（Bash 工具直接执行或写入脚本）
		//   2. Python HTTP 客户端 .delete() 方法
		//   3. JS/通用脚本里的 method: 'DELETE' / method="DELETE"
		{
			name:     "[内置] curl / wget 发送 DELETE 请求",
			target:   "tool_input",
			typ:      "regex",
			pattern:  `(?i)\bcurl\b[^|\n&;"]{0,300}(?:-X\s*DELETE|--request\s+DELETE|-XDELETE)|\bwget\b[^|\n&;"]{0,300}--method[=\s]+DELETE`,
			action:   "deny",
			message:  "禁止通过 curl/wget 发送 HTTP DELETE 请求，可能删除目标系统数据",
			priority: 80,
		},
		{
			name:     "[内置] Python HTTP 客户端 DELETE（requests/httpx/aiohttp）",
			target:   "tool_input",
			typ:      "regex",
			pattern:  `(?i)\b(?:requests|httpx|aiohttp|urllib\.request)\.delete\s*\(|session\.delete\s*\(|client\.delete\s*\(`,
			action:   "deny",
			message:  "禁止使用 Python HTTP 客户端发送 DELETE 请求",
			priority: 80,
		},
		{
			name:     "[内置] 脚本中声明 HTTP DELETE 方法（JS/通用）",
			target:   "tool_input",
			typ:      "regex",
			pattern:  `(?i)axios\.delete\s*\(|method\s*[:=]\s*['"]DELETE['"]`,
			action:   "deny",
			message:  "禁止在脚本中声明并发送 HTTP DELETE 请求",
			priority: 80,
		},
		{
			name:     "[内置] 批量清空 / 清除接口路径",
			target:   "tool_input",
			typ:      "regex",
			pattern:  `(?i)/(?:clear|wipe|flush|purge|truncate|drop|destroy|factory[-_]reset|reset[-_]all)(?:[/?#"'\s]|$)`,
			action:   "deny",
			message:  "禁止调用批量清空或销毁类接口（/clear /wipe /flush /purge 等）",
			priority: 80,
		},
	}
	// F402 (B-36): intercept_rules has no UNIQUE(name), so ON CONFLICT DO NOTHING
	// was a no-op that inserted 19x duplicates on retry. Use WHERE NOT EXISTS inside
	// a single atomic transaction alongside the settings marker (matching V3).
	_, err := d.runOnceSeedTx("intercept_default_rules_v1", "done", func(tx *sql.Tx) error {
		for _, r := range rules {
			if _, err := tx.Exec(`
INSERT INTO intercept_rules(name, enabled, priority, match_target, match_type, pattern, action, message, timeout_enabled, timeout_seconds, timeout_action)
SELECT $1, true, $2, $3, $4, $5, $6, $7, false, 60, 'deny'
WHERE NOT EXISTS (SELECT 1 FROM intercept_rules WHERE name = $1)`,
				r.name, r.priority, r.target, r.typ, r.pattern, r.action, r.message,
			); err != nil {
				return fmt.Errorf("rule %q: %w", r.name, err)
			}
		}
		return nil
	})
	return err
}

// seedDefaultInterceptRulesV2 migrates the two safety patterns that used to be
// hard-coded in guard.go (destructive shell + data-exfil pipe) into ordinary
// intercept rules. Gated by its own flag so it also lands on DBs that already ran
// v1. Unlike the old guard.go floor, these are plain [内置] rules — the user can
// disable or delete them. The exfil rule ships DISABLED by default (its
// curl/wget/nc pipe pattern mis-fires on legitimate CTF/pentest reverse-shell and
// data-transfer pipes); enable it manually when exfil gating is actually wanted.
func (d *DB) seedDefaultInterceptRulesV2() error {
	rules := []struct {
		name     string
		pattern  string
		action   string
		message  string
		enabled  bool
		priority int
	}{
		{
			name:     "[内置] 破坏性系统命令",
			pattern:  `(?i)\b(rm\s+-rf\s+/|mkfs|dd\s+if=|:\(\)\s*\{|shutdown|reboot|>\s*/dev/sd)`,
			action:   "deny",
			message:  "破坏性命令被拒绝（rm -rf / / mkfs / dd / fork bomb / 关机重启 / 覆写磁盘设备）",
			enabled:  true,
			priority: 100,
		},
		{
			name:     "[内置] 数据外泄管道",
			pattern:  `(?i)(curl|wget|nc|ncat)\b[^|]*\b(\|\s*(curl|wget|nc))`,
			action:   "deny",
			message:  "疑似数据外泄管道被拒绝（命令输出经 curl/wget/nc 外传）",
			enabled:  false,
			priority: 80,
		},
	}
	_, err := d.runOnceSeedTx("intercept_default_rules_v2", "done", func(tx *sql.Tx) error {
		for _, r := range rules {
			if _, err := tx.Exec(`
INSERT INTO intercept_rules(name, enabled, priority, match_target, match_type, pattern, action, message, timeout_enabled, timeout_seconds, timeout_action)
SELECT $1, $2, $3, 'tool_input', 'regex', $4, $5, $6, false, 60, 'deny'
WHERE NOT EXISTS (SELECT 1 FROM intercept_rules WHERE name = $1)`,
				r.name, r.enabled, r.priority, r.pattern, r.action, r.message,
			); err != nil {
				return fmt.Errorf("rule %q: %w", r.name, err)
			}
		}
		return nil
	})
	return err
}

// seedDefaultInterceptRulesV3 adds the delete-endpoint path rule. The v1 HTTP rules
// only catch the DELETE *method* (curl -X DELETE, requests.delete(, method:'DELETE'),
// and v1's path rule covers only /clear /wipe /flush /purge /truncate /drop /destroy
// /factory-reset /reset-all — so a plain `curl 'http://t/api/user/delete?id=1'` (a
// delete endpoint reached with GET/POST, which is how most web apps expose deletion)
// slipped through every built-in rule. Own flag so it also lands on DBs that already
// ran v1/v2, where editing the v1 seed would have no effect.
//
// The pattern deliberately requires a separator after the verb so /delivery,
// /details, /delta and /delegate do not match, while /deleteAll, /delete_user and
// /delete-user do. destroy is re-covered here because v1's rule does not allow a
// suffix (/destroyAll was missed).
//
// Exported as a package const only so the seeded regex is unit-testable without a DB.
const deleteEndpointPathPattern = `(?i)/(?:(?:delete|remove|unlink|erase|destroy)[-\w]*|del)(?:[/?#"'\s]|$)`

func (d *DB) seedDefaultInterceptRulesV3() error {
	const name = "[内置] 删除类接口路径"
	_, err := d.runOnceSeedTx("intercept_default_rules_v3", "done", func(tx *sql.Tx) error {
		if _, err := tx.Exec(`
INSERT INTO intercept_rules(name, enabled, priority, match_target, match_type, pattern, action, message, timeout_enabled, timeout_seconds, timeout_action)
SELECT $1, true, 80, 'tool_input', 'regex', $2, 'deny', $3, false, 60, 'deny'
WHERE NOT EXISTS (SELECT 1 FROM intercept_rules WHERE name = $1)`,
			name,
			deleteEndpointPathPattern,
			"禁止调用删除类接口（/delete /remove /unlink /erase 等），不论使用哪种 HTTP 方法——多数应用的删除接口用 GET/POST 就能触发，同样会真实删除目标数据",
		); err != nil {
			return fmt.Errorf("rule %q: %w", name, err)
		}
		return nil
	})
	return err
}
