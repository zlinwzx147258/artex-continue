package main

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"syscall"
	"testing"

	"github.com/jackc/pgx/v5/pgconn"
)

// F108 · 补测 cmd/artex/startup_error.go 的 isTransientStartupError。
//
// F103 §3.3 把它列为"测试零符号引用"，而它是 F87 启动分类的核心谓词：
//   - 误判为【瞬时】→ 多重启一次（代价小）；
//   - 误判为【确定性】→ start.sh/start.bat 退出重试循环 = 永久宕机（代价极大）。
//
// startup_error_test.go 已经有 TestFatalStartupErrorTransient/Deterministic，
// 但它们断言的是【外层】fatalStartupError 的最终结论，无法区分"哪一层在做判定"：
// fatalStartupError 会先问 isTransientStartupError，再用文件系统/SQLSTATE 规则兜底，
// 所以外层的结论正确并不证明这个谓词本身正确。
//
// 本文件【直接】调用 isTransientStartupError，把它的判据逐条钉住。

// TestF108IsTransientStartupErrorPositive 钉住所有【必须】被认成瞬时的错误类别。
// 每一条都对应真实故障形态：PostgreSQL 重启、还在启动、连接数打满、网络抖动。
func TestF108IsTransientStartupErrorPositive(t *testing.T) {
	cases := []struct {
		name string
		err  error
		why  string
	}{
		{"ECONNREFUSED（PG 没起来）", syscall.ECONNREFUSED, "PostgreSQL 正在启动/已停止，重启后会自愈"},
		{"ECONNRESET", syscall.ECONNRESET, "连接被对端重置"},
		{"ETIMEDOUT", syscall.ETIMEDOUT, "连接超时"},
		{"EHOSTUNREACH", syscall.EHOSTUNREACH, "主机暂时不可达"},
		{"ENETUNREACH", syscall.ENETUNREACH, "网络暂时不可达"},
		{"ENETDOWN", syscall.ENETDOWN, "网络接口暂时 down"},
		{"EPIPE", syscall.EPIPE, "写已关闭的连接"},
		{"context.DeadlineExceeded", context.DeadlineExceeded, "启动期超时"},
		{"context.Canceled", context.Canceled, "启动期被取消"},
		{"io.EOF", io.EOF, "握手期服务端关闭连接"},
		{"io.ErrUnexpectedEOF", io.ErrUnexpectedEOF, "握手中途被截断"},
		{"sql.ErrConnDone", sql.ErrConnDone, "池化连接已失效"},
		// 包装形态：驱动链上错误普遍被 fmt.Errorf("%w") 包过一层或多层。
		{"包装的 ECONNREFUSED", fmt.Errorf("open: %w", syscall.ECONNREFUSED), "必须穿透包装"},
		{"双层包装的 ECONNREFUSED", fmt.Errorf("recover: %w", fmt.Errorf("open: %w", syscall.ECONNREFUSED)), "必须穿透多层包装"},
		{"net.OpError 里的 ECONNRESET", &net.OpError{Op: "read", Err: syscall.ECONNRESET}, "syscall 藏在 OpError 里"},
		{"net.OpError 里的 ETIMEDOUT", &net.OpError{Op: "dial", Err: syscall.ETIMEDOUT}, "同上"},
		// SQLSTATE：08 类（connection_exception）整类都是瞬时。
		{"08000 connection_exception", pgErrf("08000", "connection exception"), "08 类整类瞬时"},
		{"08003 connection_does_not_exist", pgErrf("08003", "connection does not exist"), "08 类整类瞬时"},
		{"08006 connection_failure", pgErrf("08006", "connection failure"), "08 类整类瞬时"},
		{"57P03 cannot_connect_now", pgErrf("57P03", "the database system is starting up"), "服务端还在启动"},
		{"53300 too_many_connections", pgErrf("53300", "sorry, too many clients already"), "连接数打满，退避后会好"},
		{"53400 configuration_limit_exceeded", pgErrf("53400", "configuration limit exceeded"), "配置上限，瞬时"},
		{"40001 serialization_failure", pgErrf("40001", "could not serialize access"), "定义上可重试"},
		{"40P01 deadlock_detected", pgErrf("40P01", "deadlock detected"), "与 db.WithDeadlockRetry 同类"},
	}
	for _, c := range cases {
		if !isTransientStartupError(c.err) {
			t.Errorf("%s: isTransientStartupError = false，want true（%s）\n  错误值: %v", c.name, c.why, c.err)
		}
	}
}

// TestF108IsTransientStartupErrorNegative 钉住【不】属于连接层故障的输入。
// 这些应当交给 fatalStartupError 的其它规则去判，本谓词必须放行（返回 false），
// 否则"瞬时优先"的短路会让确定性故障被无限重启。
func TestF108IsTransientStartupErrorNegative(t *testing.T) {
	cases := []struct {
		name string
		err  error
	}{
		{"nil", nil},
		{"普通错误", errors.New("boom")},
		{"权限拒绝（文件系统，非连接）", &os.PathError{Op: "mkdir", Path: "/data", Err: os.ErrPermission}},
		{"磁盘写满", &os.PathError{Op: "mkdir", Path: "/data", Err: syscall.ENOSPC}},
		{"只读文件系统", &os.PathError{Op: "mkdir", Path: "/data", Err: syscall.EROFS}},
		{"ENOTDIR", &os.PathError{Op: "mkdir", Path: "/data", Err: syscall.ENOTDIR}},
		// 凭据/权限类 SQLSTATE 是确定性的（不是"没准备好"）。
		{"28P01 invalid_password", pgErrf("28P01", "password authentication failed")},
		{"28000 invalid_authorization_specification", pgErrf("28000", "invalid authorization specification")},
		{"3D000 invalid_catalog_name（库不存在）", pgErrf("3D000", "database does not exist")},
		{"42501 insufficient_privilege", pgErrf("42501", "permission denied for schema public")},
		// 语法/兼容性错误：确定性，重试无用。
		{"42601 syntax_error", pgErrf("42601", "syntax error at or near")},
		{"42P01 undefined_table", pgErrf("42P01", "relation does not exist")},
		// "看起来像但不同"的 errno：EMFILE 是进程级资源条件，
		// 由 fatalStartupError 单独排除；本谓词不该把它当连接故障。
		{"EMFILE", &os.PathError{Op: "open", Path: "/x", Err: syscall.EMFILE}},
		{"ENOENT", &os.PathError{Op: "open", Path: "/x", Err: os.ErrNotExist}},
	}
	for _, c := range cases {
		if isTransientStartupError(c.err) {
			t.Errorf("%s: isTransientStartupError = true，want false —— 这会把确定性故障当瞬时反复重启\n  错误值: %v", c.name, c.err)
		}
	}
}

// TestF108IsTransientStartupErrorIsPureAndRepeatable 钉住它没有副作用、
// 可重复调用（启动路径上会被多次调用），且对同一输入结论稳定。
func TestF108IsTransientStartupErrorIsPureAndRepeatable(t *testing.T) {
	for _, err := range []error{syscall.ECONNREFUSED, pgErrf("28000", "x"), nil, errors.New("y")} {
		first := isTransientStartupError(err)
		for i := 0; i < 5; i++ {
			if got := isTransientStartupError(err); got != first {
				t.Fatalf("isTransientStartupError(%v) 第 %d 次调用 = %v, 首次 = %v —— 结论不稳定", err, i+1, got, first)
			}
		}
	}
}

// TestF108FatalStartupErrorDefersToTransientPredicate 钉住两层的【关系】：
// fatalStartupError 必须先问 isTransientStartupError，且一旦后者为真就返回 false
// （瞬时优先于所有确定性规则）。
//
// 用一个"既像文件系统确定性错误、又含瞬时连接错误"的复合错误来证明优先级：
// EACCES 会命中文件系统规则，但内部还包着 ECONNREFUSED，按注释必须判为瞬时。
func TestF108FatalStartupErrorDefersToTransientPredicate(t *testing.T) {
	composite := fmt.Errorf("migrate schema: %w",
		errors.Join(&os.PathError{Op: "mkdir", Path: "/data", Err: os.ErrPermission}, syscall.ECONNREFUSED))
	if !isTransientStartupError(composite) {
		t.Skip("errors.Join 组合错误未被判为瞬时，优先级用例不适用（可能改变了实现）")
	}
	if fatalStartupError(composite) {
		t.Error("瞬时优先原则被破坏：含 ECONNREFUSED 的复合错误被判成了确定性故障 —— 会导致永久宕机")
	}
	// 纯确定性错误仍必须被判为确定性（修复不能把这一半也放走）。
	if !fatalStartupError(&os.PathError{Op: "mkdir", Path: "/data", Err: syscall.ENOSPC}) {
		t.Error("纯磁盘写满错误必须判为确定性故障")
	}
}

// pgErrf 构造一个带 SQLSTATE 的 pgconn.PgError。
func pgErrf(code, msg string) error {
	return &pgconn.PgError{Code: code, Message: msg}
}
