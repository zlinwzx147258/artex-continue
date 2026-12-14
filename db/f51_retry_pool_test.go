package db

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgconn"
)

// f51Deadlock builds a 40P01 the way the driver reports it.
func f51Deadlock() error {
	return &pgconn.PgError{Code: "40P01", Message: "deadlock detected"}
}

// TestF51WithDeadlockRetryReplaysOnly40P01 pins the policy of the shared helper:
// a deadlock is replayed until it succeeds, and nothing else is ever retried.
func TestF51WithDeadlockRetryReplaysOnly40P01(t *testing.T) {
	noSleep := []time.Duration{time.Millisecond, time.Millisecond}
	sleep := func(time.Duration) {}

	t.Run("retries until success and reports attempt count", func(t *testing.T) {
		attempts := 0
		err := withDeadlockRetry(noSleep, sleep, func() error {
			attempts++
			if attempts < 3 {
				return f51Deadlock()
			}
			return nil
		})
		if err != nil {
			t.Fatalf("err=%v, want nil", err)
		}
		if attempts != 3 {
			t.Fatalf("attempts=%d, want 3", attempts)
		}
	})

	t.Run("wrapped deadlock is still retryable", func(t *testing.T) {
		// The driver error arrives wrapped in practice (fmt.Errorf("...: %w")),
		// so the predicate must look through the wrap instead of comparing types.
		attempts := 0
		err := withDeadlockRetry(noSleep, sleep, func() error {
			attempts++
			if attempts < 2 {
				return fmt.Errorf("move task: %w", f51Deadlock())
			}
			return nil
		})
		if err != nil || attempts != 2 {
			t.Fatalf("attempts=%d err=%v, want 2 and nil", attempts, err)
		}
	})

	t.Run("exhaustion returns the original 40P01 unchanged", func(t *testing.T) {
		attempts := 0
		err := withDeadlockRetry(noSleep, sleep, func() error {
			attempts++
			return f51Deadlock()
		})
		// len(delays)+1 attempts: every delay is spent, then one final try.
		if attempts != len(noSleep)+1 {
			t.Fatalf("attempts=%d, want %d", attempts, len(noSleep)+1)
		}
		if !isPostgresDeadlock(err) {
			t.Fatalf("err=%v, want the original 40P01 to surface", err)
		}
	})

	t.Run("non-deadlock errors are never retried", func(t *testing.T) {
		sentinel := errors.New("permission denied for table tasks")
		attempts := 0
		err := withDeadlockRetry(noSleep, func(time.Duration) {
			t.Fatal("a non-deadlock error must not be retried")
		}, func() error {
			attempts++
			return sentinel
		})
		if attempts != 1 || !errors.Is(err, sentinel) {
			t.Fatalf("attempts=%d err=%v, want 1 and the sentinel unchanged", attempts, err)
		}
	})

	t.Run("serialization failure is not treated as a deadlock", func(t *testing.T) {
		// Every write tx in this package runs at READ COMMITTED and cannot emit
		// 40001; retrying something the code never produces would be dead weight.
		attempts := 0
		err := withDeadlockRetry(noSleep, func(time.Duration) {
			t.Fatal("40001 must not be retried")
		}, func() error {
			attempts++
			return &pgconn.PgError{Code: "40001", Message: "could not serialize access"}
		})
		if attempts != 1 || err == nil {
			t.Fatalf("attempts=%d err=%v, want 1 attempt and a surfaced error", attempts, err)
		}
	})
}

// TestF51SchemaRetryKeepsItsOwnDelays guards the refactor of applySchemaWithRetry
// onto the shared helper: the schema keeps its longer, schema-specific backoff
// and still surfaces a non-deadlock failure on the first attempt.
func TestF51SchemaRetryKeepsItsOwnDelays(t *testing.T) {
	var delays []time.Duration
	attempts := 0
	err := applySchemaWithRetry(t.Context(), schemaExecFunc(func(context.Context, string, ...any) (sql.Result, error) {
		attempts++
		if attempts < 3 {
			return nil, f51Deadlock()
		}
		return nil, nil
	}), func(d time.Duration) { delays = append(delays, d) })
	if err != nil {
		t.Fatalf("err=%v, want nil", err)
	}
	if len(delays) != 2 {
		t.Fatalf("delays=%v, want 2", delays)
	}
	for i, d := range delays {
		if d != schemaDeadlockRetryDelays[i] {
			t.Fatalf("delay[%d]=%v, want the schema schedule %v", i, d, schemaDeadlockRetryDelays[i])
		}
	}
}

// TestF51ApplicationNameInjection pins the DSN tagging used to make connections
// attributable in pg_stat_activity.
func TestF51ApplicationNameInjection(t *testing.T) {
	cases := []struct {
		name      string
		dsn       string
		appName   string
		wantApp   string
		wantInErr bool
	}{
		{
			name:    "adds the tag when absent",
			dsn:     "postgres://artex:pw@127.0.0.1:5432/artex?sslmode=disable",
			appName: "artex",
			wantApp: "artex",
		},
		{
			name:    "preserves an explicit tag on the DSN",
			dsn:     "postgres://artex:pw@127.0.0.1:5432/artex?sslmode=disable&application_name=explicit",
			appName: "artex",
			wantApp: "explicit",
		},
		{
			name:    "keeps the DSN usable when it is not a URL",
			dsn:     "host=127.0.0.1 user=artex dbname=artex",
			appName: "artex",
			// keyword/value form is out of scope: returned untouched, and the
			// caller is told via the hint rather than silently losing the tag.
			wantInErr: true,
		},
		{
			name:    "empty application name is a no-op",
			dsn:     "postgres://artex:pw@127.0.0.1:5432/artex?sslmode=disable",
			appName: "",
			wantApp: "",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got, hint := withApplicationName(tc.dsn, tc.appName)
			if tc.wantInErr {
				if hint == "" {
					t.Fatal("want a hint explaining why the tag was not injected")
				}
				if got != tc.dsn {
					t.Fatalf("dsn rewritten to %q, want it untouched", got)
				}
				return
			}
			if hint != "" {
				t.Fatalf("unexpected hint: %s", hint)
			}
			u, err := url.Parse(got)
			if err != nil {
				t.Fatalf("result is not a valid URL: %v", err)
			}
			if app := u.Query().Get("application_name"); app != tc.wantApp {
				t.Fatalf("application_name=%q, want %q", app, tc.wantApp)
			}
			// The tag must not cost any other connection parameter.
			if ssl := u.Query().Get("sslmode"); tc.dsn != "" && !tc.wantInErr && ssl == "" {
				t.Fatalf("sslmode was dropped from %q", got)
			}
		})
	}
}

// TestF51OpenTagsConnectionsEndToEnd proves the tag reaches the server on every
// physical connection, not just the first one. It deliberately holds three
// sessions open at once: a "SET application_name" startup hook (the tempting
// alternative to the DSN parameter) would pass a single-connection check and
// still leave later connections untagged, which is the state the production
// database was observed in.
func TestF51OpenTagsConnectionsEndToEnd(t *testing.T) {
	dsn := testDSN(t)
	const want = "artex/f51test"
	tagged, hint := withApplicationName(dsn, want)
	if hint != "" {
		f178DBUnavailableNoErr(t, "DSN is not URL-shaped: "+hint)
	}

	sqlDB, err := sql.Open("pgx", tagged)
	if err != nil {
		t.Skipf("sql.Open: %v", err)
	}
	defer sqlDB.Close()
	sqlDB.SetMaxOpenConns(3)
	sqlDB.SetMaxIdleConns(3)

	conns := make([]*sql.Conn, 0, 3)
	defer func() {
		for _, c := range conns {
			c.Close()
		}
	}()
	for i := 0; i < 3; i++ {
		c, err := sqlDB.Conn(t.Context())
		if err != nil {
			f178DBUnavailable(t, err)
		}
		conns = append(conns, c)
	}
	for i, c := range conns {
		var got string
		if err := c.QueryRowContext(t.Context(), `SELECT current_setting('application_name')`).Scan(&got); err != nil {
			t.Fatalf("read application_name on connection %d: %v", i, err)
		}
		if got != want {
			t.Fatalf("connection %d reports application_name=%q, want %q", i, got, want)
		}
	}
}

// TestF51DefaultApplicationNameDistinguishesTestBinaries pins the reason the
// default tag is derived from the binary name: during the incident every test
// connection and every production connection carried the same label, so
// pg_stat_activity could not tell the two apart. A test runner's os.Args[0] is
// the compiled test binary, which must therefore get its own tag.
func TestF51DefaultApplicationNameDistinguishesTestBinaries(t *testing.T) {
	got := defaultApplicationName()
	if got != "artex" && !strings.HasPrefix(got, "artex/") {
		t.Fatalf("defaultApplicationName()=%q, want an artex-prefixed tag", got)
	}
	// The test binary is not named "artex", so it must not claim that tag.
	if got == "artex" {
		t.Fatalf("test binary reports the production tag %q; test and prod connections "+
			"would be indistinguishable in pg_stat_activity", got)
	}
	if !strings.HasPrefix(got, "artex/") {
		t.Fatalf("defaultApplicationName()=%q, want the artex/<binary> form", got)
	}
}

// TestF51PoolCapEnvOverride pins that the pool cap stays 32 by default and can
// only be lowered/raised through validated env values.
func TestF51PoolCapEnvOverride(t *testing.T) {
	if got := maxOpenConns(); got != defaultMaxOpenConns {
		t.Fatalf("default maxOpenConns=%d, want %d", got, defaultMaxOpenConns)
	}
	if got := maxIdleConns(); got != defaultMaxOpenConns {
		t.Fatalf("default maxIdleConns=%d, want %d (follows open)", got, defaultMaxOpenConns)
	}

	t.Setenv(poolCapEnv, "8")
	if got := maxOpenConns(); got != 8 {
		t.Fatalf("maxOpenConns=%d, want 8", got)
	}
	if got := maxIdleConns(); got != 8 {
		t.Fatalf("maxIdleConns=%d, want 8 (follows the lowered cap)", got)
	}

	t.Setenv(poolIdleCapEnv, "2")
	if got := maxIdleConns(); got != 2 {
		t.Fatalf("maxIdleConns=%d, want 2", got)
	}

	// A typo must not be able to block the pool entirely (0 would make every
	// query wait forever for a connection that can never be opened).
	for _, bad := range []string{"0", "-4", "abc", "  "} {
		t.Setenv(poolCapEnv, bad)
		if got := maxOpenConns(); got != defaultMaxOpenConns {
			t.Fatalf("maxOpenConns(%q)=%d, want the default %d", bad, got, defaultMaxOpenConns)
		}
	}
}
