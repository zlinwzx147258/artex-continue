package main

import (
	"context"
	"database/sql"
	"fmt"
	"io"
	"net"
	"os"
	"path/filepath"
	"syscall"
	"testing"

	"github.com/Autumn-27/artex/config"
	"github.com/jackc/pgx/v5/pgconn"
)

// TestFatalStartupErrorTransient is the HIGH-1 regression: a connection-level
// failure from server.NewManager must keep exit code 1 so start.sh's backoff can
// relaunch the service once PostgreSQL comes back. Classifying it as ExitStartup
// would leave the service permanently down after one database restart — which is
// exactly what this project hit three times with a crashing PostgreSQL.
func TestFatalStartupErrorTransient(t *testing.T) {
	transient := []struct {
		name string
		err  error
	}{
		{"连接被拒（PostgreSQL 还没起来）", connectRefused()},
		{"裸 ECONNREFUSED", syscall.ECONNREFUSED},
		{"连接超时", fmt.Errorf("ping postgres: %w", context.DeadlineExceeded)},
		{"对端关闭连接 (EOF)", fmt.Errorf("apply schema: %w", io.EOF)},
		{"意外 EOF", io.ErrUnexpectedEOF},
		{"连接被重置", &net.OpError{Op: "read", Err: syscall.ECONNRESET}},
		{"主机不可达", syscall.EHOSTUNREACH},
		{"池化连接已失效", fmt.Errorf("recover finding retests: %w", sql.ErrConnDone)},
		{"PostgreSQL 正在启动 (57P03)", pgError("57P03", "the database system is starting up")},
		{"连接过多 (53300)", pgError("53300", "sorry, too many clients already")},
		{"连接异常类 08", pgError("08006", "connection failure")},
		{"被包了两层的连接被拒", fmt.Errorf("recover traffic delete staging: %w",
			fmt.Errorf("open: %w", syscall.ECONNREFUSED))},
	}
	for _, c := range transient {
		if fatalStartupError(c.err) {
			t.Errorf("%s: fatalStartupError(%v) = true，瞬时故障必须返回退出码 1 让守护脚本退避重启", c.name, c.err)
		}
	}
}

// TestFatalStartupErrorDeterministic covers the other half: failures that really
// are environment-invariant still stop the restart loop.
func TestFatalStartupErrorDeterministic(t *testing.T) {
	fatal := []struct {
		name string
		err  error
	}{
		{"数据目录不可写", &os.PathError{Op: "mkdir", Path: "/data", Err: os.ErrPermission}},
		{"数据目录路径上有文件", &os.PathError{Op: "mkdir", Path: "/data", Err: syscall.ENOTDIR}},
		{"磁盘写满", &os.PathError{Op: "mkdir", Path: "/data", Err: syscall.ENOSPC}},
		{"只读卷", &os.PathError{Op: "mkdir", Path: "/data", Err: syscall.EROFS}},
		{"口令被拒 (28P01)", pgError("28P01", "password authentication failed")},
		{"库不存在 (3D000)", pgError("3D000", "database does not exist")},
		{"权限不足跑不了 DDL (42501)", pgError("42501", "permission denied for schema public")},
	}
	for _, c := range fatal {
		if !fatalStartupError(c.err) {
			t.Errorf("%s: fatalStartupError(%v) = false，确定性故障应返回 ExitStartup", c.name, c.err)
		}
	}
}

// TestFatalStartupErrorUnknownIsTransient documents the deliberate default: an
// error the classifier cannot place must keep the retryable crash code. Being
// wrong here costs a restart; being wrong the other way costs the service.
func TestFatalStartupErrorUnknownIsTransient(t *testing.T) {
	// Pin the environment to "a DSN exists": with no DSN configured the same string
	// would trip the missing-config rule instead of exercising the default.
	t.Setenv("ARTEX_PG_DSN", "postgres://u:p@127.0.0.1:5432/db?sslmode=disable")
	if fatalStartupError(fmt.Errorf("some unexpected failure")) {
		t.Fatal("无法识别的错误应默认按瞬时故障处理（退出码 1），而不是永久停服")
	}
}

// TestFatalStartupErrorNil keeps the "no error, nothing to decide" contract.
func TestFatalStartupErrorNil(t *testing.T) {
	if fatalStartupError(nil) {
		t.Fatal("fatalStartupError(nil) = true，无错误不应判为启动失败")
	}
}

// TestFatalStartupErrorMissingDSN proves the config-missing case is still fatal
// even though the error itself is a plain fmt.Errorf with no sentinel: the
// classifier recognises it by exact match against what config.PostgresDSN reports
// for the same environment, so it cannot rot into a no-op on a wording change.
func TestFatalStartupErrorMissingDSN(t *testing.T) {
	t.Setenv("ARTEX_PG_DSN", "")
	t.Setenv("ARTEX_CONFIG", filepath.Join(t.TempDir(), "absent.json"))
	_, _, dsnErr := config.PostgresDSN()
	if dsnErr == nil {
		t.Fatal("前置条件不成立：本用例需要 config.PostgresDSN 返回错误")
	}
	if !fatalStartupError(dsnErr) {
		t.Fatal("没有可用的数据库配置属于确定性失败，必须返回 ExitStartup")
	}
}

// connectRefused builds the error shape a real pgx connection attempt produces
// when nothing is listening.
func connectRefused() error {
	return fmt.Errorf("ping postgres (postgres://artex@127.0.0.1:5432/artex): %w",
		&net.OpError{Op: "dial", Net: "tcp",
			Addr: &net.TCPAddr{IP: net.IPv4(127, 0, 0, 1), Port: 5432},
			Err:  syscall.ECONNREFUSED})
}

// pgError builds the *pgconn.PgError a server-side rejection arrives as.
func pgError(code, msg string) error {
	return &pgconn.PgError{Code: code, Message: msg, Severity: "FATAL"}
}
