package db

import (
	"database/sql"
	"database/sql/driver"
	"errors"
	"io"
	"log"
	"net"
	"os"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	"github.com/jackc/pgx/v5/pgconn"
)

// F270 · PostgreSQL 连接层退避与日志折叠。
//
// 缺陷（生产日志实测，2026-11-20 17:14:37 → 18:06:04，PG 崩溃 51 分钟）：期间
// artex 刷了 4123 行重连错误，其中 [task-archive] 1544 行、[db] 1045 行、
// [notify] 1030 行、[compaction] 322 行、[activity] 84 行、[task-quota-ttl] 52 行。
// 频率恒定：[task-archive] 每 2 秒一条（17:30:00/02/04/06/08…），每分钟 71-89 行，
// 全程没有任何退避。
//
// 那些行不是"查询失败"，而是**连接失败** —— 日志原文
//
//	[llmusage] insert: failed to connect to `user=artex database=artex`:
//	127.0.0.1:5432: dial error: dial tcp 127.0.0.1:5432: connectex:
//	No connection could be made because the target machine actively refused it
//
// 是 *pgconn.ConnectError，即"TCP 握手就没成"。PG 已死时这种尝试 100% 失败，
// 每次失败还要新建一条连接（CPU + 句柄），恒定间隔重试就把一次数据库故障放大成
// 一场自伤：日志膨胀掩盖真信号，而 PG 只是【部分】不可用（如 R111 实测的
// 秒级拒连）时，这层不断加码的连接压力还会反过来加剧故障——正是正反馈的形状。
//
// 这个文件只做一件事：把"连接不可用"从"查询失败"里分出来，对它施加
// **指数退避 + 状态迁移日志**。查询类错误（语法/约束/死锁）一律照旧，仍走
// withDeadlockRetry 等既有路径，行为不变。
//
// 三个部件的分工：
//   - IsConnUnavailable：结构判定，不猜消息文本（见下）。
//   - Availability.Allow：退避窗口。窗口内调用方**连尝试都不要做**。
//   - Availability.Note：失败计入状态机，日志只在**状态迁移**时打一条，
//     持续期每 summaryEvery 一条汇总，恢复时一条。
//
// 回退开关 ARTEX_DB_BACKOFF=0：Allow 恒 true（不拦截）、Note 恒 false（不自认领
// 错误、不改状态），于是每个调用方都退回"自己打自己的日志、每轮都试"的旧行为。
// 这是运维现场的一键止损位，不是给新代码用的默认。

// dbBackoffEnv 关闭 F270 的保护。只有明确写 0/false/off 才算关闭：拼错的值
// 保留保护（失败方向是"多试几次"，而不是"回到重试风暴"）。
const dbBackoffEnv = "ARTEX_DB_BACKOFF"

// 退避参数。首 1s 起，逐次翻倍，封顶 30s。
//
// 为什么封顶 30s 而不是 60s：上限同时是**恢复延迟**。PG 回来后，正在退避的
// 后台 worker 最多要等一个窗口才会再试一次，30s 是"无需人工干预"的可接受代价；
// 结构上本轮不改连接池本身的探活（那块由 database/sql 自己管），所以恢复的
// 真正下限就是这个窗口。
const (
	dbBackoffBase    = time.Second
	dbBackoffMax     = 30 * time.Second
	dbSummaryEvery   = 5 * time.Minute
	dbBackoffSummary = "[db-unavail] PostgreSQL 仍不可用：已持续 %v，累计 %d 次连接失败，" +
		"本次按 %v 退避后重试（期间已折叠 %d 行等价日志；%s=0 可退回旧行为）"
)

// connUnavailableEnvHint 让每条提示都带上回退开关名，现场不必翻代码。
const connUnavailableEnvHint = dbBackoffEnv

// Availability 是"数据库连接是否可用"的进程级状态机。
//
// 它是独立的 struct（不是包级散变量）有两个原因：状态机的日志抑制需要被
// 单测直接摆布（注入时钟、注入日志落点），以及 server/ 的测试要能在不碰真实
// PG 的前提下把它按进"不可用"再抬起来。语序上它与 agentCacheState 同类：
// DB 本身保持 composite literal 友好，所以状态不塞进 DB 的字段里。
type Availability struct {
	mu       sync.Mutex
	now      func() time.Time
	logf     func(string, ...any)
	disabled bool

	base, max  time.Duration
	summaryGap time.Duration

	down        bool      // 当前是否处于"连接不可用"状态
	fails       int       // 本次故障期累计的连接失败次数
	began       time.Time // 本次故障期开始时间
	probeAt     time.Time // 最早允许下一次尝试的时刻
	lastSummary time.Time // 上一次打汇总行的时刻
	folded      int       // 本次故障期已被折叠（未逐条打印）的行数
}

func newAvailability() *Availability {
	return &Availability{
		now:        time.Now,
		logf:       log.Printf,
		disabled:   !dbBackoffEnabled(),
		base:       dbBackoffBase,
		max:        dbBackoffMax,
		summaryGap: dbSummaryEvery,
	}
}

// dbBackoffEnabled 解析 ARTEX_DB_BACKOFF。默认开。
func dbBackoffEnabled() bool {
	switch strings.ToLower(strings.TrimSpace(os.Getenv(dbBackoffEnv))) {
	case "0", "false", "off", "no":
		return false
	default:
		return true
	}
}

// pgAvail 是进程级单例。所有子系统共用**同一个**状态机，这不是为了省内存，而是
// 为了让"一次 PG 故障"在日志里只留一组行：各子系统各自持有一份就会各打一条迁移
// 行，8 个子系统就是 8 行，F270 的收益立刻打折。
//
// 用 atomic.Pointer 而不是普通变量，是为了让测试能整体换掉它（SetPGAvailabilityForTest）
// 而不需要在热路径上加锁：Allow/Note 被 GetBool 这种每请求调用一次的地方使用。
var pgAvail atomic.Pointer[Availability]

func init() { pgAvail.Store(newAvailability()) }

func avail() *Availability { return pgAvail.Load() }

// ConnAvailable 报告此刻是否应当尝试访问 PostgreSQL。
//
// false = 正在退避窗口内，调用方应当**直接跳过本次尝试**（连试都不要试）。
// 这是 F270 把"每秒都在试"变成"每 30 秒试一次"的关键：拦截发生在**发起连接
// 之前**，所以省下的不只是日志，还有新建连接的 CPU 与句柄。
func ConnAvailable() bool { return avail().Allow() }

// NotePGError 记录一次数据库错误，并报告调用方是否应当**放弃自己打日志**。
//
// 返回 true 当且仅当：err 是连接类错误，且退避保护生效。此时状态机已经把这次
// 失败（以及后续被折叠的同类失败）写进了自己的日志，调用方再打一行就是重复。
//
// 返回 false 的两种情形都必须由调用方照常打日志：
//   - err 不是连接类（语法/约束/死锁/FK 违反…）—— F270 刻意不碰它们；
//   - ARTEX_DB_BACKOFF=0（现场回退）—— 行为与修复前逐字一致。
func NotePGError(err error) bool { return avail().Note(err) }

// NotePGSuccess 清除不可用状态；从"不可用"回到"可用"时打一条恢复行。
//
// 调用方在**任何一次成功的数据库访问**之后调用即可。故障期的绝大部分尝试都
// 会失败，所以这条恢复行天然只会出现在真正的恢复时刻。
func NotePGSuccess() { avail().Success() }

// AvailabilitySnapshotNow 是进程级状态机的一次只读快照（F372）。
//
// 存在的理由：这个状态机把 R357 的 448 行折成 2 行，但它此前在**任何 API 上都没有
// 出口** —— 验收只能靠数日志行。R367 指出这带来一个具体风险：闸门（dbGate，5s 探测）
// 与本状态机（退避窗口，最长 30s）可以一个说 up 一个说 down，而没有任何响应能看出
// 分歧。/api/health 的 db.availability 子对象就是它的出口。
//
// 纯内存读（一把 mutex + 几个字段，无 I/O），所以 health 端点可以直接调用它 ——
// 这满足「health 绝不 ping 数据库」的硬约束。server/ 侧不要为此加后台观察者：
// 那两个状态机要与探测**同一时刻**对比才有意义，缓存快照反而会掩盖分歧。
func AvailabilitySnapshotNow() AvailabilitySnapshot { return avail().Snapshot() }

// Allow 报告此刻是否应当尝试。
func (a *Availability) Allow() bool {
	if a == nil {
		return true
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.disabled || !a.down {
		return true
	}
	return !a.now().Before(a.probeAt)
}

// backoffDelay 返回第 n 次连续连接失败后应等待的时长：base, 2*base, 4*base…封顶 max。
func (a *Availability) backoffDelay(n int) time.Duration {
	if n < 1 {
		n = 1
	}
	d := a.base
	for i := 1; i < n; i++ {
		d *= 2
		if d >= a.max {
			return a.max
		}
	}
	if d > a.max {
		return a.max
	}
	return d
}

// Note 见 NotePGError。
func (a *Availability) Note(err error) bool {
	if a == nil || err == nil || !IsConnUnavailable(err) {
		return false
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.disabled {
		return false
	}
	now := a.now()
	first := !a.down
	if first {
		a.down = true
		a.began = now
		a.fails = 0
		a.folded = 0
		a.lastSummary = now
	}
	a.fails++
	// 退避窗口在**每次**失败上都重算：窗口是"距离上次失败"的，不是"距离故障
	// 开始"的，否则持续故障期会退化成固定间隔（正是被测出的缺陷）。
	a.probeAt = now.Add(a.backoffDelay(a.fails))

	if first {
		// 迁移行带真实错误文本：这是本次故障期唯一一次逐条打印，必须留着 —
		// 否则故障降级成"只有一行汇总"，根因就无从查起。password 不会出现在
		// 这里：pgconn.ConnectError 的文本只有 user/database/host/dial error。
		a.logf("[db-unavail] 判定 PostgreSQL 连接不可用，进入指数退避（首窗 %v，上限 %v）：%v",
			a.backoffDelay(a.fails), a.max, err)
		return true
	}
	if now.Sub(a.lastSummary) >= a.summaryGap {
		a.lastSummary = now
		a.logf(dbBackoffSummary, now.Sub(a.began).Round(time.Second), a.fails,
			a.backoffDelay(a.fails), a.folded, connUnavailableEnvHint)
		a.folded = 0
		return true
	}
	// 被折叠的一行：不打日志，只计数。调用方看到 true 就知道"已经有人记过了"。
	a.folded++
	return true
}

// Success 见 NotePGSuccess。
func (a *Availability) Success() {
	if a == nil {
		return
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.disabled || !a.down {
		return
	}
	now := a.now()
	a.logf("[db-unavail] PostgreSQL 已恢复：不可用 %v，期间连接失败 %d 次，"+
		"其中 %d 行等价日志被折叠（退避已清零，后台任务立即恢复）",
		now.Sub(a.began).Round(time.Second), a.fails, a.folded)
	a.down = false
	a.fails = 0
	a.folded = 0
	a.began = time.Time{}
	a.probeAt = time.Time{}
	a.lastSummary = time.Time{}
}

// AvailabilitySnapshot 是状态机的一次只读快照（测试与诊断用）。
type AvailabilitySnapshot struct {
	Down        bool
	Fails       int
	Folded      int
	SinceDown   time.Duration
	NextProbeIn time.Duration
	Disabled    bool
}

// Snapshot 返回当前状态的只读快照。
func (a *Availability) Snapshot() AvailabilitySnapshot {
	if a == nil {
		return AvailabilitySnapshot{}
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	s := AvailabilitySnapshot{Down: a.down, Fails: a.fails, Folded: a.folded, Disabled: a.disabled}
	if a.down {
		now := a.now()
		s.SinceDown = now.Sub(a.began)
		s.NextProbeIn = a.probeAt.Sub(now)
	}
	return s
}

// ResetPGAvailabilityForTest 把进程级状态机恢复出厂设置（含重新读取环境变量）。
//
// 仅测试使用：它是进程级单例，一个用例把它按进"不可用"后必须复位，否则会污染
// 同包或后续用例。名字带 ForTest 就是提醒生产路径不要调用。
func ResetPGAvailabilityForTest() {
	p := newAvailability()
	p.summaryGap = dbSummaryEvery
	pgAvail.Store(p)
}

// NewAvailabilityForTest 造一个可以和共享状态机互换的守卫：时钟与日志落点都可注入。
//
// 为什么需要它：F270 的验收标准是"60 秒内从约 30 行降到 ≤5 行"，而要证明这件事
// 就必须能**快进时钟**（不能真等 52 分钟）并**捕获日志行数**。同时它让 server/
// 的用例也能摆布进程级单例，而不必面对真实 PG。
func NewAvailabilityForTest(now func() time.Time, logf func(string, ...any)) *Availability {
	a := newAvailability()
	if now != nil {
		a.now = now
	}
	if logf != nil {
		a.logf = logf
	}
	return a
}

// SetPGAvailabilityForTest 把给定守卫装成进程级单例，返回值是替换前的那个，
// 调用方应当 defer 用它装回去。测试专用的接线口。
func SetPGAvailabilityForTest(a *Availability) *Availability {
	if a == nil {
		return nil
	}
	return pgAvail.Swap(a)
}

// IsConnUnavailable 判定 err 是否表示"数据库连接层不可用"，而不是"一条语句失败"。
//
// 判定是**结构化**的（errors.As/Is + 数值 errno），不 match 消息子串。理由是本
// 仓库已经为这件事付过代价：startup_error.go 的注释记录了"消息文本随服务器
// locale 变"的坑，而 F169 说过嗅探 localized string 是陷阱。
//
// Windows 上必须看数值 errno，不能只写 syscall.ECONNREFUSED —— 本机实测
// (go1.27.0 windows/amd64)：
//
//	net.Dial("tcp","127.0.0.1:1") → *net.OpError → *os.SyscallError → syscall.Errno(10061)
//	errors.Is(dialErr, syscall.ECONNREFUSED) == false
//
// 因为 Windows 的 syscall.ECONNREFUSED 是 APPLICATION_ERROR+i（536870934），而
// 内核返回的 WSAECONNREFUSED 是 10061。生产就是 Windows，只按 syscall.ECONNREFUSED
// 判定会让整个保护在这个平台上**静默失效**。所以两条路都留着：
// 结构信号（*pgconn.ConnectError / dial 失败 / SafeToRetry）为主，errno 数值
// 集合（含 WSA* 值）为兜底。
func IsConnUnavailable(err error) bool {
	if err == nil {
		return false
	}

	// (1) pgx 自己已经说了"握手没成"。这是生产日志里那条错误的实际类型：
	//     "failed to connect to `user=artex database=artex`: ... dial error: ..."。
	//     auth 失败（口令错）也走这里，同样归为"用不了 PG" —— 它同样会每 2 秒
	//     报一次且永远不会自愈，压制是对的选择。
	var connectErr *pgconn.ConnectError
	if errors.As(err, &connectErr) {
		return true
	}

	// (2) 服务器回过话、但话的内容是"我要走了/现在别连"。
	var pgErr *pgconn.PgError
	if errors.As(err, &pgErr) {
		switch pgErr.Code {
		case "57P01", // admin_shutdown —— PG 被停掉时客户端收到的就是它
			"57P02",                   // crash_shutdown
			"57P03",                   // cannot_connect_now —— 启动中/恢复中
			"08000", "08003", "08006", // connection_exception 及其两个子类
			"08001", "08004": // sqlclient_unable_to_establish / sqlserver_rejected
			return true
		}
		// 其它 SQLSTATE（23505 唯一约束、40001/40P01 死锁、55P03 锁超时、
		// 22P05 jsonb NUL…）一律**不是**连接问题：它们必须继续走调用方原有的
		// 处理路径（含 withDeadlockRetry），F270 不介入。
		return false
	}

	// (3) 连接在传输中掉了。pgconn.SafeToRetry 是 pgx 对"这条连接已废、重试安全"
	//     的权威判断，比这里自己拼 errno 集合更贴协议。
	if pgconn.SafeToRetry(err) {
		return true
	}

	// (4) database/sql 与 driver 层的"连接没了"哨兵。
	for _, target := range []error{
		sql.ErrConnDone,
		driver.ErrBadConn,
		pgconn.ErrConnClosed,
		io.EOF,
		io.ErrUnexpectedEOF,
		net.ErrClosed,
	} {
		if errors.Is(err, target) {
			return true
		}
	}

	// (5) 拨号失败。net.OpError.Op=="dial" 覆盖了连接被拒/不可达/DNS 失败/拨号
	//     超时——正是"PG 没起来"这一族的全部形状，且与操作系统无关。
	var opErr *net.OpError
	if errors.As(err, &opErr) && opErr.Op == "dial" {
		return true
	}

	// (6) 超时。只认 net.Error.Timeout()，**不认** context.DeadlineExceeded：
	//     后者的来源太杂（任务暂停/取消、statement_timeout 之外的 ctx 到期），
	//     把"用户按了暂停"误判成"数据库挂了"会污染状态机。
	var netErr net.Error
	if errors.As(err, &netErr) && netErr.Timeout() {
		return true
	}

	// (7) errno 兜底（含 Windows 的 WSA* 值，见上面的实测）。
	var errno syscall.Errno
	if errors.As(err, &errno) {
		switch uintptr(errno) {
		case uintptr(syscall.ECONNREFUSED), // unix: 111
			10061,                       // windows: WSAECONNREFUSED
			uintptr(syscall.ECONNRESET), // unix: 104
			10054,                       // windows: WSAECONNRESET
			uintptr(syscall.ETIMEDOUT),  // unix: 110
			10060,                       // windows: WSAETIMEDOUT
			uintptr(syscall.EHOSTUNREACH),
			10065, // windows: WSAEHOSTUNREACH
			uintptr(syscall.ENETUNREACH),
			10051, // windows: WSAENETUNREACH
			uintptr(syscall.EPIPE),
			10053: // windows: WSAECONNABORTED
			return true
		}
		return false
	}

	// context 取消不是故障（用户暂停/任务删除）；走到这里必须是 false，
	// 否则"暂停一个任务"会连累全局状态机。
	return false
}
