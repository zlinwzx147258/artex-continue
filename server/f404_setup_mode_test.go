package server

import (
	"bytes"
	"context"
	"database/sql"
	"database/sql/driver"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"

	pgdb "github.com/Autumn-27/artex/db"
)

// f404SettingsMemDB is a minimal in-memory database/sql/driver.Connector
// implementing only the `settings` key-value queries used by authStatus,
// authInit, Manager.DefaultTaskMode, and Manager.SetDefaultTaskMode so the
// HTTP setup contract runs deterministically even without a live PostgreSQL server.
type f404SettingsMemDB struct {
	mu   sync.Mutex
	rows map[string]string
}

func newF404MemPG(t *testing.T) (*pgdb.DB, *f404SettingsMemDB) {
	t.Helper()
	store := &f404SettingsMemDB{rows: map[string]string{}}
	sqlDB := sql.OpenDB(store)
	t.Cleanup(func() { _ = sqlDB.Close() })
	return &pgdb.DB{DB: sqlDB}, store
}

func (s *f404SettingsMemDB) Connect(context.Context) (driver.Conn, error) {
	return &f404MemConn{store: s}, nil
}

func (s *f404SettingsMemDB) Driver() driver.Driver { return f404MemDriver{} }

type f404MemDriver struct{}

func (f404MemDriver) Open(string) (driver.Conn, error) { return nil, driver.ErrSkip }

type f404MemConn struct {
	store *f404SettingsMemDB
}

func (c *f404MemConn) Prepare(string) (driver.Stmt, error) { return nil, driver.ErrSkip }
func (c *f404MemConn) Close() error                        { return nil }
func (c *f404MemConn) Begin() (driver.Tx, error)           { return nil, driver.ErrSkip }

func (c *f404MemConn) QueryContext(_ context.Context, query string, args []driver.NamedValue) (driver.Rows, error) {
	q := strings.ToUpper(strings.Join(strings.Fields(query), " "))
	if strings.HasPrefix(q, "SELECT VALUE FROM SETTINGS WHERE KEY=$1") && len(args) == 1 {
		key, _ := args[0].Value.(string)
		c.store.mu.Lock()
		val, ok := c.store.rows[key]
		c.store.mu.Unlock()
		return &f404SingleStringRows{val: val, hasRow: ok}, nil
	}
	return nil, driver.ErrSkip
}

func (c *f404MemConn) ExecContext(_ context.Context, query string, args []driver.NamedValue) (driver.Result, error) {
	q := strings.ToUpper(strings.Join(strings.Fields(query), " "))
	switch {
	case strings.Contains(q, "INSERT INTO SETTINGS") && strings.Contains(q, "DO NOTHING") && len(args) == 2:
		k, _ := args[0].Value.(string)
		v, _ := args[1].Value.(string)
		c.store.mu.Lock()
		defer c.store.mu.Unlock()
		if _, exists := c.store.rows[k]; exists {
			return driver.RowsAffected(0), nil
		}
		c.store.rows[k] = v
		return driver.RowsAffected(1), nil
	case strings.Contains(q, "INSERT INTO SETTINGS") && strings.Contains(q, "DO UPDATE") && len(args) == 2:
		k, _ := args[0].Value.(string)
		v, _ := args[1].Value.(string)
		c.store.mu.Lock()
		c.store.rows[k] = v
		c.store.mu.Unlock()
		return driver.RowsAffected(1), nil
	case strings.HasPrefix(q, "DELETE FROM SETTINGS WHERE KEY=$1") && len(args) == 1:
		k, _ := args[0].Value.(string)
		c.store.mu.Lock()
		_, existed := c.store.rows[k]
		delete(c.store.rows, k)
		c.store.mu.Unlock()
		if existed {
			return driver.RowsAffected(1), nil
		}
		return driver.RowsAffected(0), nil
	default:
		return nil, driver.ErrSkip
	}
}

type f404SingleStringRows struct {
	val    string
	hasRow bool
	done   bool
}

func (r *f404SingleStringRows) Columns() []string { return []string{"value"} }
func (r *f404SingleStringRows) Close() error      { return nil }
func (r *f404SingleStringRows) Next(dest []driver.Value) error {
	if !r.hasRow || r.done {
		return io.EOF
	}
	r.done = true
	dest[0] = r.val
	return nil
}

func TestF404SetupManagerInitialDefaultTaskModeFallback(t *testing.T) {
	var nilMgr *Manager
	if got := nilMgr.DefaultTaskMode(); got != pgdb.TaskModeSecurity {
		t.Fatalf("nil Manager.DefaultTaskMode() = %q, want %q", got, pgdb.TaskModeSecurity)
	}

	m := &Manager{}
	if got := m.DefaultTaskMode(); got != pgdb.TaskModeSecurity {
		t.Fatalf("zero Manager.DefaultTaskMode() = %q, want %q", got, pgdb.TaskModeSecurity)
	}

	m.SetInitialDefaultTaskMode("  GENERAL ")
	if got := m.DefaultTaskMode(); got != pgdb.TaskModeGeneral {
		t.Fatalf("after SetInitialDefaultTaskMode(GENERAL): got %q, want %q", got, pgdb.TaskModeGeneral)
	}

	// Invalid value must be ignored rather than clobbering a valid fallback.
	m.SetInitialDefaultTaskMode("not_a_mode")
	if got := m.DefaultTaskMode(); got != pgdb.TaskModeGeneral {
		t.Fatalf("invalid SetInitialDefaultTaskMode must be ignored: got %q, want %q", got, pgdb.TaskModeGeneral)
	}

	m.SetInitialDefaultTaskMode("Security")
	if got := m.DefaultTaskMode(); got != pgdb.TaskModeSecurity {
		t.Fatalf("after SetInitialDefaultTaskMode(Security): got %q, want %q", got, pgdb.TaskModeSecurity)
	}

	m.SetInitialDefaultTaskMode("general")
	m.SetInitialDefaultTaskMode("")
	if got := m.DefaultTaskMode(); got != pgdb.TaskModeSecurity {
		t.Fatalf("after clearing initial mode: got %q, want %q", got, pgdb.TaskModeSecurity)
	}
}

func runF404SetupAuthSuite(t *testing.T, m *Manager, reset func(t *testing.T)) {
	t.Helper()
	jwtKey := []byte("f404-setup-mode-test-key-0123456")
	s := &Server{m: m, jwtKey: jwtKey}

	getStatus := func(t *testing.T) (bool, string) {
		t.Helper()
		rec := httptest.NewRecorder()
		s.authStatus(rec, httptest.NewRequest(http.MethodGet, "/api/auth/status", nil))
		if rec.Code != http.StatusOK {
			t.Fatalf("GET /api/auth/status code=%d body=%s", rec.Code, rec.Body.String())
		}
		var out struct {
			Initialized     bool   `json:"initialized"`
			DefaultTaskMode string `json:"default_task_mode"`
		}
		if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil {
			t.Fatalf("decode authStatus: %v (body=%s)", err, rec.Body.String())
		}
		return out.Initialized, out.DefaultTaskMode
	}

	t.Run("status_precedence_db_over_initial_over_security", func(t *testing.T) {
		reset(t)
		m.SetInitialDefaultTaskMode("")

		init, mode := getStatus(t)
		if init || mode != pgdb.TaskModeSecurity {
			t.Fatalf("unset everywhere: initialized=%v mode=%q, want false/security", init, mode)
		}

		m.SetInitialDefaultTaskMode("general")
		init, mode = getStatus(t)
		if init || mode != pgdb.TaskModeGeneral {
			t.Fatalf("initial=general without DB setting: initialized=%v mode=%q, want false/general", init, mode)
		}

		if err := m.SetDefaultTaskMode(pgdb.TaskModeSecurity); err != nil {
			t.Fatalf("SetDefaultTaskMode(security): %v", err)
		}
		init, mode = getStatus(t)
		if init || mode != pgdb.TaskModeSecurity {
			t.Fatalf("DB=security must override initial=general: initialized=%v mode=%q, want false/security", init, mode)
		}
	})

	t.Run("init_persists_general_mode", func(t *testing.T) {
		reset(t)
		m.SetInitialDefaultTaskMode("")

		rec := httptest.NewRecorder()
		body := bytes.NewBufferString(`{"password":"correct horse battery","default_task_mode":"general"}`)
		s.authInit(rec, httptest.NewRequest(http.MethodPost, "/api/auth/init", body))
		if rec.Code != http.StatusOK {
			t.Fatalf("POST /api/auth/init code=%d body=%s, want 200", rec.Code, rec.Body.String())
		}
		var out struct {
			Token           string `json:"token"`
			DefaultTaskMode string `json:"default_task_mode"`
		}
		if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil {
			t.Fatalf("decode authInit: %v", err)
		}
		if !verifyJWT(out.Token, jwtKey) {
			t.Fatalf("authInit returned invalid JWT token: %q", out.Token)
		}
		if out.DefaultTaskMode != pgdb.TaskModeGeneral {
			t.Fatalf("authInit default_task_mode=%q, want general", out.DefaultTaskMode)
		}

		stored, ok, err := m.pg.GetSetting(settingDefaultTaskMode)
		if err != nil || !ok || stored != pgdb.TaskModeGeneral {
			t.Fatalf("DB setting default_task_mode=(%q, ok=%v, err=%v), want general", stored, ok, err)
		}
		init, mode := getStatus(t)
		if !init || mode != pgdb.TaskModeGeneral {
			t.Fatalf("post-init status: initialized=%v mode=%q, want true/general", init, mode)
		}

		// Repeat init must be rejected with 403 and preserve existing mode.
		rec2 := httptest.NewRecorder()
		s.authInit(rec2, httptest.NewRequest(http.MethodPost, "/api/auth/init",
			bytes.NewBufferString(`{"password":"another valid pass","default_task_mode":"security"}`)))
		if rec2.Code != http.StatusForbidden {
			t.Fatalf("repeat authInit code=%d body=%s, want 403", rec2.Code, rec2.Body.String())
		}
		if got := m.DefaultTaskMode(); got != pgdb.TaskModeGeneral {
			t.Fatalf("repeat authInit mutated default_task_mode to %q, want general", got)
		}
	})

	t.Run("init_persists_security_mode_over_general_initial_fallback", func(t *testing.T) {
		reset(t)
		m.SetInitialDefaultTaskMode("general")

		rec := httptest.NewRecorder()
		body := bytes.NewBufferString(`{"password":"correct horse battery","default_task_mode":" SECURITY "}`)
		s.authInit(rec, httptest.NewRequest(http.MethodPost, "/api/auth/init", body))
		if rec.Code != http.StatusOK {
			t.Fatalf("POST /api/auth/init code=%d body=%s, want 200", rec.Code, rec.Body.String())
		}
		var out struct {
			Token           string `json:"token"`
			DefaultTaskMode string `json:"default_task_mode"`
		}
		if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil {
			t.Fatalf("decode authInit: %v", err)
		}
		if out.DefaultTaskMode != pgdb.TaskModeSecurity {
			t.Fatalf("authInit default_task_mode=%q, want security", out.DefaultTaskMode)
		}
		if got := m.DefaultTaskMode(); got != pgdb.TaskModeSecurity {
			t.Fatalf("Manager.DefaultTaskMode()=%q, want security", got)
		}
	})

	t.Run("init_rejects_invalid_mode_with_400_and_does_not_init_password", func(t *testing.T) {
		reset(t)
		m.SetInitialDefaultTaskMode("")

		rec := httptest.NewRecorder()
		body := bytes.NewBufferString(`{"password":"correct horse battery","default_task_mode":"bogus_mode"}`)
		s.authInit(rec, httptest.NewRequest(http.MethodPost, "/api/auth/init", body))
		if rec.Code != http.StatusBadRequest {
			t.Fatalf("invalid default_task_mode code=%d body=%s, want 400", rec.Code, rec.Body.String())
		}
		init, mode := getStatus(t)
		if init {
			t.Fatal("invalid default_task_mode must reject BEFORE writing admin password hash")
		}
		if mode != pgdb.TaskModeSecurity {
			t.Fatalf("status default_task_mode=%q, want security", mode)
		}
	})

	t.Run("init_omitting_mode_stays_backward_compatible", func(t *testing.T) {
		reset(t)
		m.SetInitialDefaultTaskMode("")

		rec := httptest.NewRecorder()
		body := bytes.NewBufferString(`{"password":"correct horse battery"}`)
		s.authInit(rec, httptest.NewRequest(http.MethodPost, "/api/auth/init", body))
		if rec.Code != http.StatusOK {
			t.Fatalf("POST /api/auth/init (omitted mode) code=%d body=%s, want 200", rec.Code, rec.Body.String())
		}
		var out struct {
			Token           string `json:"token"`
			DefaultTaskMode string `json:"default_task_mode"`
		}
		if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil {
			t.Fatalf("decode authInit: %v", err)
		}
		if !verifyJWT(out.Token, jwtKey) {
			t.Fatalf("invalid JWT returned")
		}
		if out.DefaultTaskMode != pgdb.TaskModeSecurity {
			t.Fatalf("omitted mode returned %q, want security", out.DefaultTaskMode)
		}
		if _, ok, err := m.pg.GetSetting(settingDefaultTaskMode); err != nil || ok {
			t.Fatalf("omitting mode should not force-write default_task_mode setting: ok=%v err=%v", ok, err)
		}

		// Omitting / blank mode when install-time fallback is general preserves general.
		reset(t)
		m.SetInitialDefaultTaskMode("general")
		rec2 := httptest.NewRecorder()
		s.authInit(rec2, httptest.NewRequest(http.MethodPost, "/api/auth/init",
			bytes.NewBufferString(`{"password":"correct horse battery","default_task_mode":"   "}`)))
		if rec2.Code != http.StatusOK {
			t.Fatalf("POST /api/auth/init (blank mode) code=%d body=%s, want 200", rec2.Code, rec2.Body.String())
		}
		var out2 struct {
			DefaultTaskMode string `json:"default_task_mode"`
		}
		if err := json.Unmarshal(rec2.Body.Bytes(), &out2); err != nil {
			t.Fatalf("decode authInit2: %v", err)
		}
		if out2.DefaultTaskMode != pgdb.TaskModeGeneral {
			t.Fatalf("blank mode with initial=general returned %q, want general", out2.DefaultTaskMode)
		}
	})
}

func TestF404SetupStatusAndInitDefaultModeInMemory(t *testing.T) {
	pg, store := newF404MemPG(t)
	m := &Manager{dir: t.TempDir(), pg: pg}
	runF404SetupAuthSuite(t, m, func(t *testing.T) {
		t.Helper()
		store.mu.Lock()
		delete(store.rows, authPassKey)
		delete(store.rows, settingDefaultTaskMode)
		store.mu.Unlock()
	})
}

func TestF404SetupStatusAndInitDefaultModeLivePG(t *testing.T) {
	dsn, _, dsnErr := pgdb.DSN()
	if dsnErr != nil {
		f169DBUnavailable(t, dsnErr)
	}
	if f52IsProductionDSN(dsn) {
		t.Skip("skipping auth init live-PG test against production dbname=artex")
	}
	m, err := NewManager(t.TempDir(), "")
	if err != nil {
		f169DBUnavailable(t, err)
	}
	defer m.Close()

	type saved struct {
		val string
		ok  bool
	}
	keys := []string{authPassKey, settingDefaultTaskMode}
	orig := make(map[string]saved, len(keys))
	for _, k := range keys {
		v, ok, err := m.pg.GetSetting(k)
		if err != nil {
			t.Fatalf("snapshot setting %q: %v", k, err)
		}
		orig[k] = saved{val: v, ok: ok}
	}
	t.Cleanup(func() {
		for _, k := range keys {
			s := orig[k]
			if s.ok {
				_ = m.pg.SetSetting(k, s.val)
			} else {
				_, _ = m.pg.Exec(`DELETE FROM settings WHERE key=$1`, k)
			}
		}
	})

	runF404SetupAuthSuite(t, m, func(t *testing.T) {
		t.Helper()
		for _, k := range keys {
			if _, err := m.pg.Exec(`DELETE FROM settings WHERE key=$1`, k); err != nil {
				t.Fatalf("delete setting %q: %v", k, err)
			}
		}
	})
}
