package server

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"net"
	"net/url"
	"os"
	"path/filepath"
	"runtime"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/Autumn-27/artex/agent"
	"github.com/Autumn-27/artex/config"
	pgdb "github.com/Autumn-27/artex/db"
	"github.com/Autumn-27/artex/enrich"
	"github.com/Autumn-27/artex/guard"
	"github.com/Autumn-27/artex/intercept"
	"github.com/Autumn-27/artex/mihomo"
	"github.com/Autumn-27/artex/notify"
	"github.com/Autumn-27/artex/panicsafe"
	"github.com/Autumn-27/artex/traffic"
	"github.com/Autumn-27/norma/safedial"
	actool "github.com/Autumn-27/norma/tool"
)

// Task is one engagement: a description + goal + its own exploration store,
// sharing the process-wide asset store. ID is the PG task id as a string; ExpID
// is the exploration the task owns.
type Task struct {
	ID           string `json:"id"`
	ExpID        int64  `json:"exploration_id"`
	Mode         string `json:"mode"` // "security" | "general"
	Name         string `json:"name"` // 可选任务名称;空=未命名
	CategoryID   *int64 `json:"category_id,omitempty"`
	CategoryName string `json:"category_name,omitempty"`
	PinnedAt     int64  `json:"pinned_at,omitempty"`
	Description  string `json:"description"`
	Goal         string `json:"goal"`
	CreatedAt    int64  `json:"created_at"`
	CompletedAt  int64  `json:"completed_at,omitempty"` // 进入终态的 unix 秒;0=未完成
	Paused       bool   `json:"paused"`
	Queued       bool   `json:"queued"` // 因并发上限被挂起、等待空位自动启动;true=尚未开跑
	// QueuedAt is an internal Unix-nanosecond ordering key. It is deliberately
	// finer than CreatedAt so several tasks enqueued in the same second retain
	// their real FIFO order.
	QueuedAt           int64   `json:"queued_at,omitempty"`
	QueueMode          string  `json:"queue_mode,omitempty"`
	ParentRef          string  `json:"parent_ref,omitempty"`     // 父任务 id(编排 spawn 记录)
	LLMProfileID       *int64  `json:"llm_profile_id,omitempty"` // 指定运行本任务 planner/worker 的 LLM 配置;nil=用全局激活配置
	LLMProfileIDs      []int64 `json:"llm_profile_ids,omitempty"`
	ActiveLLMProfileID *int64  `json:"active_llm_profile_id,omitempty"`
	LLMChainRevision   int64   `json:"-"`
	LLMFailoverState   string  `json:"llm_failover_state,omitempty"`
	LLMFailoverReason  string  `json:"llm_failover_reason,omitempty"`
	SourceTaskIDs      []int64 `json:"source_task_ids,omitempty"`
	CompanyIDs         []int64 `json:"company_ids,omitempty"`
	Status             string  `json:"status"` // persisted lifecycle status (done/failed/timeout 为终态；空/其它则由运行态推导)
	// 任务级超时(见 docs/任务级超时与收尾设计.md)。DeadlineAt/FirstRunAt 为 unix 秒,0=未设/未运行。
	TimeoutSeconds       int                    `json:"timeout_seconds"`
	PlanHeartbeatSeconds int                    `json:"plan_heartbeat_seconds"` // planner 心跳触发间隔(秒)
	CoverageEnabled      bool                   `json:"coverage_enabled"`       // 资产覆盖度功能开关(创建时定,默认开)
	FirstRunAt           int64                  `json:"first_run_at,omitempty"`
	DeadlineAt           int64                  `json:"deadline_at,omitempty"`
	Store                *pgdb.ExplorationStore `json:"-"`
	Guard                *guard.Guard           `json:"-"`
	notify               chan struct{}
	lifecycleMu          sync.RWMutex
	llmMu                sync.RWMutex

	// pendingTriggers accumulates the concrete changes (worker done / finding) that
	// fired planning rounds since the last one consumed them. The debounce coalesces
	// a burst into one round, so several may pile up before drainTriggers() clears them.
	trigMu          sync.Mutex
	pendingTriggers []agent.TriggerEvent
}

// taskLifecycleState is an internally consistent view of the mutable task
// lifecycle and inherited-scope context. Callers must use lifecycleSnapshot and
// updateLifecycle instead of reading or writing the corresponding Task fields
// directly after the task has been published by Manager.
type taskLifecycleState struct {
	Name          string
	PinnedAt      int64
	Status        string
	Paused        bool
	Queued        bool
	QueuedAt      int64
	QueueMode     string
	CompletedAt   int64
	FirstRunAt    int64
	DeadlineAt    int64
	SourceTaskIDs []int64
	CompanyIDs    []int64
	CategoryID    *int64
	CategoryName  string
}

func (t *Task) lifecycleSnapshot() taskLifecycleState {
	if t == nil {
		return taskLifecycleState{}
	}
	t.lifecycleMu.RLock()
	defer t.lifecycleMu.RUnlock()
	return t.lifecycleSnapshotLocked()
}

func (t *Task) lifecycleSnapshotLocked() taskLifecycleState {
	return taskLifecycleState{
		Name:          t.Name,
		PinnedAt:      t.PinnedAt,
		Status:        t.Status,
		Paused:        t.Paused,
		Queued:        t.Queued,
		QueuedAt:      t.QueuedAt,
		QueueMode:     t.QueueMode,
		CompletedAt:   t.CompletedAt,
		FirstRunAt:    t.FirstRunAt,
		DeadlineAt:    t.DeadlineAt,
		SourceTaskIDs: append([]int64(nil), t.SourceTaskIDs...),
		CompanyIDs:    append([]int64(nil), t.CompanyIDs...),
		CategoryID:    cloneInt64Ptr(t.CategoryID),
		CategoryName:  t.CategoryName,
	}
}

func (t *Task) updateLifecycle(update func(*taskLifecycleState)) {
	if t == nil || update == nil {
		return
	}
	t.lifecycleMu.Lock()
	state := t.lifecycleSnapshotLocked()
	update(&state)
	t.Name = state.Name
	t.PinnedAt = state.PinnedAt
	t.Status = state.Status
	t.Paused = state.Paused
	t.Queued = state.Queued
	t.QueuedAt = state.QueuedAt
	t.QueueMode = state.QueueMode
	t.CompletedAt = state.CompletedAt
	t.FirstRunAt = state.FirstRunAt
	t.DeadlineAt = state.DeadlineAt
	t.SourceTaskIDs = append(t.SourceTaskIDs[:0], state.SourceTaskIDs...)
	t.CompanyIDs = append(t.CompanyIDs[:0], state.CompanyIDs...)
	t.CategoryID = cloneInt64Ptr(state.CategoryID)
	t.CategoryName = state.CategoryName
	t.lifecycleMu.Unlock()
}

type taskLLMState struct {
	ProfileID      *int64
	ProfileIDs     []int64
	ActiveID       *int64
	ChainRevision  int64
	FailoverState  string
	FailoverReason string
}

func cloneInt64Ptr(value *int64) *int64 {
	if value == nil {
		return nil
	}
	copy := *value
	return &copy
}

func (t *Task) llmStateSnapshot() taskLLMState {
	t.llmMu.RLock()
	defer t.llmMu.RUnlock()
	return taskLLMState{
		ProfileID:      cloneInt64Ptr(t.LLMProfileID),
		ProfileIDs:     append(make([]int64, 0, len(t.LLMProfileIDs)), t.LLMProfileIDs...),
		ActiveID:       cloneInt64Ptr(t.ActiveLLMProfileID),
		ChainRevision:  t.LLMChainRevision,
		FailoverState:  t.LLMFailoverState,
		FailoverReason: t.LLMFailoverReason,
	}
}

func (t *Task) setLLMState(profileID, activeID *int64, profileIDs []int64, revision int64, state, reason string) bool {
	t.llmMu.Lock()
	defer t.llmMu.Unlock()
	if revision < t.LLMChainRevision {
		return false
	}
	t.LLMProfileID = cloneInt64Ptr(profileID)
	t.ActiveLLMProfileID = cloneInt64Ptr(activeID)
	t.LLMProfileIDs = append(t.LLMProfileIDs[:0], profileIDs...)
	t.LLMChainRevision = revision
	t.LLMFailoverState = state
	t.LLMFailoverReason = reason
	return true
}

// DeleteTaskOptions controls cleanup of data stored outside the task's own
// exploration graph. All options default to false for backward compatibility.
type DeleteTaskOptions struct {
	DeleteAssets     bool `json:"delete_assets"`
	DeleteTraffic    bool `json:"delete_traffic"`
	DeleteFiles      bool `json:"delete_files"`
	DeleteFindings   bool `json:"delete_findings"`
	DeleteLLMRecords bool `json:"delete_llm_records"`
}

// DeleteTaskResult makes destructive cleanup auditable to API callers.
type DeleteTaskResult struct {
	Deleted           string `json:"deleted"`
	AssetsDeleted     int64  `json:"assets_deleted"`
	AssetsDetached    int64  `json:"assets_detached"`
	TrafficDeleted    int64  `json:"traffic_deleted"`
	FilesDeleted      bool   `json:"files_deleted"`
	FindingsDeleted   int64  `json:"findings_deleted"`
	LLMRecordsDeleted int64  `json:"llm_records_deleted"`
	CleanupWarning    string `json:"cleanup_warning,omitempty"`
}

// Manager owns the PostgreSQL data source (asset graph + every task's exploration
// graph + config) and the in-memory set of task handles.
type Manager struct {
	dir         string
	keyDir      string
	mihomoDir   string
	pg          *pgdb.DB
	assets      *pgdb.AssetStore
	traffic     *traffic.Traffic       // process-wide recording proxy (may be nil)
	enrich      *enrich.Engine         // engine-side asset auto-completion (DNS/HTTP)
	interceptor *intercept.Interceptor // user-configured tool-call interception rules
	mihomo      *mihomo.Service        // managed Mihomo sidecar (runtime files under <keyDir>/mihomo)

	companyMu sync.Mutex // serializes task/company-scope commits with live handle registration
	// taskStateMu preserves commit order between PostgreSQL lifecycle writes and
	// their in-memory mirrors. lifecycleMu makes snapshots race-free, but without
	// this outer write lock an older request could commit first and publish last.
	taskStateMu sync.Mutex
	mu          sync.RWMutex
	tasks       map[string]*Task
	active      string
	trafficOn   bool // 流量捕获开关（默认关；settings.traffic_capture）
	llmRecOn    bool // LLM 录制开关（默认关；settings.llm_record）
	// 联网搜索开关与来源（默认关；settings.web_search_*）。brave-free 需要 braveKey；tavily 需要 tavilyKey。
	// webSearchProxy 是独立出口代理(http/https/socks5/socks5h | "direct" | "")，与记录流量的 MITM 代理无关。
	webSearchOn      bool
	webSearchBackend string
	braveKey         string
	tavilyKey        string
	webSearchProxy   string
	// globalProxy is the manual egress proxy URL (http/https/socks5/socks5h,
	// optional user:pass). Used when egressMode == "manual".
	globalProxy string
	// Unified egress control (F406): "direct" | "manual" | "mihomo".
	egressMode    string
	noProxy       string
	mihomoCfg     mihomo.Config
	mihomoCfgInit bool
	// initialDefaultTaskMode holds the optional startup default from config.json
	// or ARTEX_DEFAULT_MODE ("general" | "security" | ""). Used only when the DB
	// setting settings.default_task_mode is unset/empty.
	initialDefaultTaskMode string
}

// processLowIntegrity is recorded at startup by cmd/artex on Windows when the
// running token is below Medium integrity (either configured via integrity=low
// or inherited from a Low mandatory file label).
var processLowIntegrity atomic.Bool

// SetProcessLowIntegrity records whether the current process is executing under
// a Low integrity token on Windows so /api/proxy/status can surface a warning.
func SetProcessLowIntegrity(low bool) {
	processLowIntegrity.Store(low)
}

// processIntegrityWarning returns a non-empty Chinese warning when running on
// Windows under Low integrity (either live token or config.json/ARTEX_INTEGRITY=low).
func processIntegrityWarning() string {
	if runtime.GOOS != "windows" {
		return ""
	}
	if processLowIntegrity.Load() || strings.EqualFold(strings.TrimSpace(config.Integrity()), "low") {
		return "当前进程运行于 Windows Low 完整性沙箱（integrity=low）：Mihomo 写入运行时目录或开启 TUN 网卡可能受限，建议保持 TUN 关闭或切回 Medium 完整性。"
	}
	return ""
}

// Settings keys the UI toggles at runtime.
const (
	settingTrafficCapture      = "traffic_capture"
	settingAgentTrafficBinding = "agent_traffic_binding"
	settingWebSearchOn         = "web_search_enabled"
	settingWebSearchBackend    = "web_search_backend"
	settingBraveKey            = "brave_search_api_key"
	settingTavilyKey           = "tavily_search_api_key"
	settingWebSearchProxy      = "web_search_proxy"
	// settingGlobalProxy is the manual global egress proxy for all target traffic
	// (http/https/socks5/socks5h). Empty = direct. Distinct from web_search_proxy
	// and the per-profile LLM proxy.
	settingGlobalProxy  = "global_proxy"
	settingEgressMode   = "egress_mode"
	settingNoProxy      = "no_proxy"
	settingMihomoConfig = "mihomo_config"
	settingWorkers      = "workers"
	settingLLMRecord    = "llm_record"

	// EgressModeDirect / EgressModeManual / EgressModeMihomo are the valid
	// settings.egress_mode values.
	EgressModeDirect = "direct"
	EgressModeManual = "manual"
	EgressModeMihomo = "mihomo"
	// LLM 轮询(故障转移)。默认关闭——开启后走「全局激活配置」的 agent 在当前配置
	// 不可用(余额不足/key 失效/限流/服务异常)时自动切到下一个配置。
	// settingLLMPoolBindFallback 仅在轮询开启时有意义:默认关闭,即 agent/任务显式
	// 绑定了某个配置就只用它、失败即失败;开启后绑定的配置失败也会回落到轮询链。
	settingLLMPoolOn           = "llm_pool_enabled"
	settingLLMPoolBindFallback = "llm_pool_bind_fallback"
	// 任务并发上限:开关 + 上限数。默认关闭;开启后默认上限 5(见 defaultConcurrencyLimit)。
	settingConcurrencyOn    = "task_concurrency_enabled"
	settingConcurrencyLimit = "task_concurrency_limit"
	// 实验功能:noa 模型驱动上下文压缩(norma v0.4.0)。默认关闭——开启后平台接入的四类
	// agent(planner/worker/主 agent/对话)由 noa 接管上下文压缩,取代内置 compaction。
	// 每 run 读一次,切换只影响之后启动的 run。
	settingNoaCompaction   = "noa_compaction"
	settingDefaultTaskMode = "default_task_mode"
	// defaultWebSearchBackend is used when web search is on but no backend was picked.
	defaultWebSearchBackend = "ddgs"
	// deepSeekWebSearchBackend borrows the active LLM profile instead of its own
	// key, so it only works on an anthropic-format profile pointed at DeepSeek.
	deepSeekWebSearchBackend = "deepseek"
	// defaultWorkers is the concurrent work-agent count when the setting is unset.
	defaultWorkers = 3
	// defaultConcurrencyLimit is the simultaneous-running-task cap when the feature
	// is enabled but no explicit limit was saved.
	defaultConcurrencyLimit = 5
)

// ConcurrencyLimit returns whether the simultaneous-running-task cap is enabled and
// its limit (default 5 when enabled but unset). limit is always >=1 when enabled.
func (m *Manager) ConcurrencyLimit() (enabled bool, limit int) {
	on, _, _ := m.pg.GetSetting(settingConcurrencyOn)
	if strings.TrimSpace(on) != "true" {
		return false, 0
	}
	limit = defaultConcurrencyLimit
	if v, ok, _ := m.pg.GetSetting(settingConcurrencyLimit); ok {
		if n, err := strconv.Atoi(strings.TrimSpace(v)); err == nil && n >= 1 {
			limit = n
		}
	}
	return true, limit
}

// SetConcurrency persists the running-task concurrency cap. limit<1 is clamped to 1.
func (m *Manager) SetConcurrency(enabled bool, limit int) error {
	if limit < 1 {
		limit = defaultConcurrencyLimit
	}
	if err := m.pg.SetSetting(settingConcurrencyLimit, strconv.Itoa(limit)); err != nil {
		return err
	}
	return m.pg.SetSetting(settingConcurrencyOn, strconv.FormatBool(enabled))
}

// Workers returns the configured concurrent work-agent count (default 3). Read
// per-task at engine.Run, so a change applies to tasks started afterwards.
func (m *Manager) Workers() int {
	v, ok, err := m.pg.GetSetting(settingWorkers)
	if err != nil || !ok {
		return defaultWorkers
	}
	n, err := strconv.Atoi(strings.TrimSpace(v))
	if err != nil || n <= 0 {
		return defaultWorkers
	}
	return n
}

// SetWorkers persists the concurrent work-agent count. Values <=0 are rejected.
func (m *Manager) SetWorkers(n int) error {
	if n <= 0 {
		return fmt.Errorf("workers 必须 >0")
	}
	return m.pg.SetSetting(settingWorkers, strconv.Itoa(n))
}

// Enrich returns the asset auto-completion engine (may be nil if init failed).
func (m *Manager) Enrich() *enrich.Engine { return m.enrich }

// NewManager connects to PostgreSQL and, if proxyAddr is non-empty, starts the
// traffic-recording proxy. PostgreSQL is required (it is the single data source).
func NewManager(dir, proxyAddr string) (*Manager, error) {
	return NewManagerWithKeyDir(dir, proxyAddr, "")
}

// NewManagerWithKeyDir is NewManager with an explicit keyDir (strictly outside
// dataDir) where Mihomo runtime files (<keyDir>/mihomo) are isolated so they
// are never reachable via /api/workspace.
func NewManagerWithKeyDir(dir, proxyAddr, keyDir string) (*Manager, error) {
	// Resolve the data dir to an ABSOLUTE path up front. Every data path derives
	// from it — notably the MITM CA cert, whose path is injected into worker shells
	// (SSL_CERT_FILE/CURL_CA_BUNDLE) and read by WebFetch. A relative path (the
	// default is "./data" under `go run`) only resolves when the current working
	// directory happens to match, so curl/WebFetch in a different CWD fail to load
	// the CA → TLS to the proxy breaks (curl 000 / EOF). Absolute makes it CWD-proof.
	if abs, err := filepath.Abs(dir); err == nil {
		dir = abs
	}
	if keyDir = strings.TrimSpace(keyDir); keyDir != "" {
		if abs, err := filepath.Abs(keyDir); err == nil {
			keyDir = abs
		}
	}
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return nil, err
	}
	dsn, source, err := pgdb.DSN()
	if err != nil {
		return nil, err
	}
	log.Printf("[pg] 数据库配置来源: %s", source)
	pg, err := pgdb.Open(dsn)
	if err != nil {
		return nil, err
	}
	if err := pg.RecoverFindingRetests(); err != nil {
		pg.Close()
		return nil, fmt.Errorf("recover finding retests: %w", err)
	}
	if err := pg.EnsureLLMRecordsTable(); err != nil {
		log.Printf("[llmrec] create table: %v", err)
	}
	if err := pg.EnsureLLMUsageTable(); err != nil {
		log.Printf("[llmusage] create table: %v", err)
	}
	// F275：把本地溢出队列挂到 data/ 下（必须在这里，因为 data 目录到 NewManager
	// 才确定；db.Open 更早）。之后所有「PG 不可用」的写回失败都会转存到
	// <data>/spool/*.jsonl，由 server.New 启动的后台循环重放，而不是丢弃。
	pg.SetSpoolDataDir(dir)
	mihomoDir := resolveMihomoDir(keyDir, dir)
	m := &Manager{
		dir:           dir,
		keyDir:        keyDir,
		mihomoDir:     mihomoDir,
		pg:            pg,
		assets:        pg.Assets(),
		tasks:         map[string]*Task{},
		interceptor:   intercept.New(pg),
		egressMode:    EgressModeDirect,
		noProxy:       traffic.NormalizeNoProxy(""),
		mihomoCfg:     mihomo.DefaultConfig(),
		mihomoCfgInit: true,
	}
	if proxyAddr != "" {
		tr, err := traffic.Open(filepath.Join(dir, "traffic"), proxyAddr)
		if err != nil {
			log.Printf("[traffic] disabled: %v", err)
		} else {
			err = tr.RecoverHostDeleteStages(func(_ int64, taskID int64) (bool, error) {
				if taskID <= 0 {
					return false, errors.New("归档流量暂存日志缺少任务 ID")
				}
				task, taskErr := pg.GetTask(taskID)
				if taskErr != nil {
					return false, taskErr
				}
				// Archived/permanently deleted tasks are hidden from GetTask. A
				// restored task is visible and needs the staged traffic put back.
				return task == nil, nil
			})
			if err != nil {
				_ = tr.Close()
				_ = pg.Close()
				return nil, fmt.Errorf("recover traffic delete staging: %w", err)
			}
		}
		if tr != nil {
			m.traffic = tr
			go func() {
				// R218: the recording proxy runs for the whole process lifetime and
				// every captured request flows through it. A panic here (in the
				// mitmproxy addon path, on a goroutine no caller owns) used to kill the
				// backend; with the barrier it stops the proxy and says so. The proxy is
				// deliberately NOT restarted from here: restarting after a panic would
				// re-enter the same broken state on the next request.
				defer panicsafe.Recover("traffic-proxy")
				log.Printf("[traffic] recording proxy on %s (set HTTP_PROXY=%s + trust _ca CA)", proxyAddr, tr.ProxyAddr())
				if err := tr.Start(); err != nil {
					log.Printf("[traffic] proxy stopped: %v", err)
				}
			}()
		}
	}
	// Asset auto-completion engine (§5): HTTP probes routed through the recording
	// proxy (via m.ProxyAddr, which honors the traffic-capture toggle).
	m.trafficOn = pg.GetBool(settingTrafficCapture, false)
	// LLM 录制开关（默认关）。录制器每次调用时读取此标志。
	m.llmRecOn = pg.GetBool(settingLLMRecord, false)
	// Load persisted web-search config (default: off, ddgs).
	m.webSearchOn = pg.GetBool(settingWebSearchOn, false)
	if v, ok, _ := pg.GetSetting(settingWebSearchBackend); ok && v != "" {
		m.webSearchBackend = v
	} else {
		m.webSearchBackend = defaultWebSearchBackend
	}
	if v, ok, _ := pg.GetSetting(settingBraveKey); ok {
		m.braveKey = v
	}
	if v, ok, _ := pg.GetSetting(settingTavilyKey); ok {
		m.tavilyKey = v
	}
	if v, ok, _ := pg.GetSetting(settingWebSearchProxy); ok {
		m.webSearchProxy = v
	}
	// Manual global egress proxy (used when egress_mode == "manual").
	if v, ok, _ := pg.GetSetting(settingGlobalProxy); ok {
		m.globalProxy = strings.TrimSpace(v)
	}
	// Unified egress settings (F406): egress_mode, no_proxy, mihomo_config.
	if v, ok, _ := pg.GetSetting(settingEgressMode); ok && strings.TrimSpace(v) != "" {
		if norm, err := normalizeEgressMode(v); err == nil {
			m.egressMode = norm
		} else {
			log.Printf("[proxy] 未知 egress_mode %q，回落默认模式", v)
			if m.globalProxy != "" {
				m.egressMode = EgressModeManual
			}
		}
	} else if m.globalProxy != "" {
		// Backward-compatible default: existing deployments with global_proxy set
		// stay in manual mode until the operator switches to Mihomo or direct.
		m.egressMode = EgressModeManual
	}
	if v, ok, _ := pg.GetSetting(settingNoProxy); ok {
		m.noProxy = traffic.NormalizeNoProxy(v)
	}
	if v, ok, _ := pg.GetSetting(settingMihomoConfig); ok && strings.TrimSpace(v) != "" {
		if cfg, err := mihomo.ParseConfigJSON(v); err != nil {
			log.Printf("[mihomo] 解析持久化配置失败，使用默认配置: %v", err)
		} else {
			m.mihomoCfg = cfg
		}
	}
	// Initialize isolated Mihomo sidecar service (under <keyDir>/mihomo, never inside data/).
	if svc, err := mihomo.NewService(m.mihomoDir, m.mihomoCfg); err != nil {
		log.Printf("[mihomo] 初始化服务失败（ARTEX 将继续运行）: %v", err)
	} else {
		svc.SetNoProxy(m.noProxy)
		m.mihomo = svc
		if m.egressMode == EgressModeMihomo && m.mihomoCfg.Enabled {
			startCtx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
			if err := m.mihomo.Start(startCtx); err != nil {
				log.Printf("[mihomo] 启动失败（ARTEX 将继续运行）: %v", err)
			}
			cancel()
		}
	}
	m.enrich = enrich.New(m.assets, m.ProxyAddr, 4)
	// Sync safedial, MITM upstream/NO_PROXY, notify, enrich, and browser MCP.
	m.syncEgressRuntime()
	return m, nil
}

// SetKeyDir updates the key directory used to host Mihomo runtime files
// (<keyDir>/mihomo, always kept outside dataDir). Safe to call before Mihomo
// starts (or in tests constructing Manager via NewManager).
func (m *Manager) SetKeyDir(dir string) {
	if m == nil {
		return
	}
	dir = strings.TrimSpace(dir)
	if dir != "" {
		if abs, err := filepath.Abs(dir); err == nil {
			dir = abs
		}
	}
	newMihomoDir := resolveMihomoDir(dir, m.dir)

	m.mu.Lock()
	m.keyDir = dir
	cur := m.mihomo
	cfg := m.mihomoConfigLocked()
	noProxy := traffic.NormalizeNoProxy(m.noProxy)
	needInit := cur == nil || (!cur.Running() && cur.BaseDir() != newMihomoDir)
	m.mihomoDir = newMihomoDir
	m.mu.Unlock()

	if needInit {
		if svc, err := mihomo.NewService(newMihomoDir, cfg); err != nil {
			log.Printf("[mihomo] SetKeyDir 重新初始化服务失败: %v", err)
		} else {
			svc.SetNoProxy(noProxy)
			m.mu.Lock()
			m.mihomo = svc
			m.mu.Unlock()
		}
	}
	m.syncEgressRuntime()
}

// resolveMihomoDir computes the isolated Mihomo runtime directory.
// It guarantees the directory NEVER sits inside dataDir (which /api/workspace serves).
func resolveMihomoDir(keyDir, dataDir string) string {
	var absData string
	if d := strings.TrimSpace(dataDir); d != "" {
		if abs, err := filepath.Abs(d); err == nil {
			absData = abs
		} else {
			absData = filepath.Clean(d)
		}
	}
	if k := strings.TrimSpace(keyDir); k != "" {
		if abs, err := filepath.Abs(k); err == nil {
			k = abs
		} else {
			k = filepath.Clean(k)
		}
		if absData == "" || !pathWithinOrEqual(k, absData) {
			return filepath.Join(k, "mihomo")
		}
	}
	if absData != "" {
		parent := filepath.Dir(absData)
		if parent != "" && parent != absData {
			if strings.EqualFold(filepath.Base(absData), "data") {
				return filepath.Join(parent, "mihomo")
			}
			return filepath.Join(parent, "mihomo-"+filepath.Base(absData))
		}
	}
	return filepath.Join(os.TempDir(), "artex-mihomo")
}

func pathWithinOrEqual(candidate, root string) bool {
	rel, err := filepath.Rel(root, candidate)
	if err != nil {
		return false
	}
	if rel == "." {
		return true
	}
	return rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator))
}

func normalizeEgressMode(raw string) (string, error) {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case EgressModeDirect:
		return EgressModeDirect, nil
	case EgressModeManual:
		return EgressModeManual, nil
	case EgressModeMihomo:
		return EgressModeMihomo, nil
	default:
		return "", fmt.Errorf("无效的出口模式 egress_mode %q（仅支持 direct / manual / mihomo）", raw)
	}
}

// TrafficEnabled reports whether traffic capture is on (default off). When off,
// no proxy/traffic tools/prompt are injected into agents (nothing is recorded).
func (m *Manager) TrafficEnabled() bool {
	m.mu.RLock()
	defer m.mu.RUnlock()
	return m.trafficOn
}

// SetTrafficEnabled persists and applies the traffic-capture toggle. Callers must
// rebuild the agents (applyLLM) afterwards so the new proxy/tools/prompt take hold.
func (m *Manager) SetTrafficEnabled(on bool) error {
	if err := m.pg.SetBool(settingTrafficCapture, on); err != nil {
		return err
	}
	m.mu.Lock()
	m.trafficOn = on
	m.mu.Unlock()
	// Reconcile MITM upstream, safedial, enrich, notify, and browser MCP.
	m.syncEgressRuntime()
	return nil
}

// LLMRecordEnabled reports whether LLM request/response recording is on
// (默认关；settings.llm_record). The recorder consults this per call, so the
// toggle takes effect immediately without rebuilding agents.
func (m *Manager) LLMRecordEnabled() bool {
	m.mu.RLock()
	defer m.mu.RUnlock()
	return m.llmRecOn
}

// SetLLMRecordEnabled persists and applies the LLM-record toggle. Effective at
// once — no applyLLM needed, since the recorder reads the flag on every call.
func (m *Manager) SetLLMRecordEnabled(on bool) error {
	if err := m.pg.SetBool(settingLLMRecord, on); err != nil {
		return err
	}
	m.mu.Lock()
	m.llmRecOn = on
	m.mu.Unlock()
	return nil
}

// NoaCompactionEnabled reports whether the experimental noa context-compression
// mechanism is on (默认关；settings.noa_compaction). Read per agent run via the
// injected resolver, so a toggle takes effect on the next run without rebuild.
func (m *Manager) NoaCompactionEnabled() bool {
	return m.pg.GetBool(settingNoaCompaction, false)
}

// SetNoaCompaction persists the noa toggle. Effective on the next agent run —
// the resolver reads it per run, so no rebuild is needed.
func (m *Manager) SetNoaCompaction(on bool) error {
	return m.pg.SetBool(settingNoaCompaction, on)
}

// SetInitialDefaultTaskMode configures the startup fallback default task mode
// (from config.json / ARTEX_DEFAULT_MODE) used before a value is persisted in
// PostgreSQL settings. Empty string clears the fallback; valid values
// ("general" | "security", case-insensitive) are stored normalized; invalid
// non-empty values are ignored.
func (m *Manager) SetInitialDefaultTaskMode(raw string) {
	if m == nil {
		return
	}
	trimmed := strings.TrimSpace(raw)
	val := ""
	if trimmed != "" {
		norm, err := pgdb.NormalizeTaskMode(trimmed)
		if err != nil {
			return
		}
		val = norm
	}
	m.mu.Lock()
	m.initialDefaultTaskMode = val
	m.mu.Unlock()
}

func (m *Manager) fallbackDefaultTaskMode() string {
	if m == nil {
		return pgdb.TaskModeSecurity
	}
	m.mu.RLock()
	initMode := m.initialDefaultTaskMode
	m.mu.RUnlock()
	if pgdb.ValidTaskMode(initMode) {
		return initMode
	}
	return pgdb.TaskModeSecurity
}

// DefaultTaskMode returns the platform's default task mode ("security" | "general").
// Precedence: PostgreSQL settings.default_task_mode > configured initial default
// (config.json / ARTEX_DEFAULT_MODE) > "security".
func (m *Manager) DefaultTaskMode() string {
	if m == nil {
		return pgdb.TaskModeSecurity
	}
	if m.pg == nil {
		return m.fallbackDefaultTaskMode()
	}
	v, ok, err := m.pg.GetSetting(settingDefaultTaskMode)
	if err != nil || !ok || strings.TrimSpace(v) == "" {
		return m.fallbackDefaultTaskMode()
	}
	if mode, err := pgdb.NormalizeTaskMode(v); err == nil {
		return mode
	}
	return m.fallbackDefaultTaskMode()
}

// SetDefaultTaskMode validates and persists the platform's default task mode.
func (m *Manager) SetDefaultTaskMode(raw string) error {
	mode, err := pgdb.NormalizeTaskMode(raw)
	if err != nil {
		return err
	}
	if m == nil || m.pg == nil {
		return fmt.Errorf("database unavailable")
	}
	return m.pg.SetSetting(settingDefaultTaskMode, mode)
}

// LLMPoolEnabled reports whether LLM failover ("轮询") is on (默认关；
// settings.llm_pool_enabled). Read when the provider chain is built (applyLLM),
// so a change requires a rebuild — putSettings does that.
func (m *Manager) LLMPoolEnabled() bool {
	if m.pg == nil {
		return false
	}
	return m.pg.GetBool(settingLLMPoolOn, false)
}

// SetLLMPoolEnabled persists the failover toggle. Callers rebuild agents
// (applyLLM) afterwards so it takes effect.
func (m *Manager) SetLLMPoolEnabled(on bool) error { return m.pg.SetBool(settingLLMPoolOn, on) }

// LLMPoolBindFallback reports whether an agent/task that is BOUND to a specific
// profile still falls back to the chain when that profile fails (默认关：绑定即
// 独占，失败即失败). Only meaningful while LLMPoolEnabled.
func (m *Manager) LLMPoolBindFallback() bool {
	if m.pg == nil {
		return false
	}
	return m.pg.GetBool(settingLLMPoolBindFallback, false)
}

// SetLLMPoolBindFallback persists the bound-profile fallback toggle. Callers
// rebuild agents (applyLLM) afterwards.
func (m *Manager) SetLLMPoolBindFallback(on bool) error {
	return m.pg.SetBool(settingLLMPoolBindFallback, on)
}

// WebSearch returns the current web-search config: whether it is enabled, the
// backend ("ddgs" | "brave-free" | "tavily"), the Brave API key, the Tavily API
// key (each empty unless set), and the dedicated egress proxy (empty = direct).
func (m *Manager) WebSearch() (on bool, backend, braveKey, tavilyKey, proxy string) {
	m.mu.RLock()
	defer m.mu.RUnlock()
	backend = m.webSearchBackend
	if backend == "" {
		backend = defaultWebSearchBackend
	}
	return m.webSearchOn, backend, m.braveKey, m.tavilyKey, m.webSearchProxy
}

// WebSearchOpts returns the config as the agent-package struct the server pushes
// into each agent. Disabled when off, or when a keyed backend is selected without
// its key (so a half-configured backend never silently drops the tool at session build).
func (m *Manager) WebSearchOpts() agent.WebSearchOpts {
	on, backend, braveKey, tavilyKey, rawProxy := m.WebSearch()
	if on && backend == "brave-free" && strings.TrimSpace(braveKey) == "" {
		on = false
	}
	if on && backend == "tavily" && strings.TrimSpace(tavilyKey) == "" {
		on = false
	}
	var activeProxy, activeBaseURL, deepSeekKey, deepSeekModel string
	if strings.EqualFold(strings.TrimSpace(backend), deepSeekWebSearchBackend) {
		activeBaseURL, deepSeekKey, deepSeekModel, activeProxy = m.deepSeekSearchCredsFull()
	}
	effProxy, _ := m.EffectiveWebSearchProxy(backend, activeProxy, activeBaseURL)
	o := agent.WebSearchOpts{
		Enabled:         on,
		Backend:         backend,
		BraveKey:        braveKey,
		TavilyKey:       tavilyKey,
		Proxy:           effProxy,
		NoProxy:         m.NoProxy(),
		DisableEnvProxy: m.DisableEnvProxy() || traffic.IsDirectSentinel(rawProxy),
	}
	if strings.EqualFold(strings.TrimSpace(backend), deepSeekWebSearchBackend) {
		o.DeepSeekBaseURL, o.DeepSeekAPIKey, o.DeepSeekModel = activeBaseURL, deepSeekKey, deepSeekModel
	}
	return o
}

// deepSeekSearchCreds resolves the credentials the "deepseek" search backend
// borrows from the active LLM profile (it has no key of its own). Whether that
// profile can actually drive server-side search — DeepSeek exposes it only on
// the Anthropic-format endpoint — is deliberately NOT validated here: the UI
// states the requirement and the user decides. A profile that can't serve it
// simply fails at search time (or at the settings page's 测试 button), which is
// the same feedback every other backend gives for a bad key.
func (m *Manager) deepSeekSearchCreds() (baseURL, apiKey, model string) {
	baseURL, apiKey, model, _ = m.deepSeekSearchCredsFull()
	return baseURL, apiKey, model
}

func (m *Manager) deepSeekSearchCredsFull() (baseURL, apiKey, model, profileProxy string) {
	if m == nil || m.pg == nil {
		return "", "", "", ""
	}
	p, err := m.pg.ActiveProfile()
	if err != nil || p == nil {
		return "", "", "", ""
	}
	return p.BaseURL, p.APIKey, p.Model, strings.TrimSpace(p.Proxy)
}

// SetWebSearch persists and applies the web-search settings. braveKey, tavilyKey, and
// proxy are each left untouched when nil (so toggling the switch doesn't wipe a saved
// key/proxy; pass a pointer to "" to clear). Callers must rebuild agents (applyLLM)
// afterwards so the settings take effect.
func (m *Manager) SetWebSearch(on bool, backend string, braveKey, tavilyKey, proxy *string) error {
	backend = strings.TrimSpace(backend)
	if backend == "" {
		backend = defaultWebSearchBackend
	}
	if proxy != nil {
		if err := traffic.ValidateProxySetting(*proxy); err != nil {
			return err
		}
	}
	if err := m.pg.SetBool(settingWebSearchOn, on); err != nil {
		return err
	}
	if err := m.pg.SetSetting(settingWebSearchBackend, backend); err != nil {
		return err
	}
	m.mu.Lock()
	m.webSearchOn = on
	m.webSearchBackend = backend
	m.mu.Unlock()
	if braveKey != nil {
		if err := m.pg.SetSetting(settingBraveKey, *braveKey); err != nil {
			return err
		}
		m.mu.Lock()
		m.braveKey = *braveKey
		m.mu.Unlock()
	}
	if tavilyKey != nil {
		if err := m.pg.SetSetting(settingTavilyKey, *tavilyKey); err != nil {
			return err
		}
		m.mu.Lock()
		m.tavilyKey = *tavilyKey
		m.mu.Unlock()
	}
	if proxy != nil {
		p := strings.TrimSpace(*proxy)
		if err := m.pg.SetSetting(settingWebSearchProxy, p); err != nil {
			return err
		}
		m.mu.Lock()
		m.webSearchProxy = p
		m.mu.Unlock()
	}
	return nil
}

// browserMCPName is the seeded Playwright MCP whose proxy args + CA env are kept
// in sync with the unified egress / traffic-capture state.
const browserMCPName = "browser"

// syncBrowserMCPProxy reconciles the seeded browser MCP's proxy args + CA env with
// the current egress and traffic-capture state:
//   - proxy non-empty → inject --proxy-server=<proxy>, --proxy-bypass-list=<chromiumBypass>,
//     and NODE_EXTRA_CA_CERTS (only when capture MITM is active);
//   - proxy empty → strip all proxy args and NODE_EXTRA_CA_CERTS.
//
// Idempotent, and a no-op if the user deleted/renamed the MCP. Must be called
// WITHOUT m.mu held (ProxyAddr/ProxyCACert/NoProxy take the lock).
func (m *Manager) syncBrowserMCPProxy() {
	if m == nil || m.pg == nil {
		return
	}
	servers, err := m.pg.ListMCP()
	if err != nil {
		log.Printf("[mcp] browser 代理同步: 读取 MCP 列表失败: %v", err)
		return
	}
	var srv *pgdb.MCPServer
	for _, s := range servers {
		if s.Name == browserMCPName {
			srv = s
			break
		}
	}
	if srv == nil {
		return // user removed/renamed it — leave it alone
	}

	proxy := m.ProxyAddr()  // MITM when capture on, else EgressProxy (Mihomo / manual)
	cert := m.ProxyCACert() // "" when capture off
	bypass := chromiumProxyBypassList(m.NoProxy())

	args := stripProxyArgs(decodeStrSlice(srv.Args))
	env := decodeStrMap(srv.Env)
	delete(env, "NODE_EXTRA_CA_CERTS")
	if proxy != "" {
		args = append(args, "--proxy-server="+proxy)
		if bypass != "" {
			args = append(args, "--proxy-bypass-list="+bypass)
		}
		if cert != "" {
			env["NODE_EXTRA_CA_CERTS"] = cert
		}
	}
	srv.Args = encodeJSON(args)
	srv.Env = encodeJSON(env)
	if _, err := m.pg.SaveMCP(srv); err != nil {
		log.Printf("[mcp] browser 代理同步失败: %v", err)
		return
	}
	if proxy != "" {
		log.Printf("[mcp] browser MCP 已同步代理 %s (bypass=%s, CA=%s)", traffic.MaskProxyURL(proxy), bypass, cert)
	} else {
		log.Printf("[mcp] browser MCP 已移除代理配置")
	}
}

// stripProxyArgs removes any --proxy-server/--proxy-bypass/--proxy-bypass-list
// flags (both "--flag val" and "--flag=val" forms) so they can be re-added
// cleanly from current state, without mutating the input slice.
func stripProxyArgs(args []string) []string {
	out := make([]string, 0, len(args))
	for i := 0; i < len(args); i++ {
		a := args[i]
		if a == "--proxy-server" || a == "--proxy-bypass" || a == "--proxy-bypass-list" {
			i++ // skip the following value too
			continue
		}
		if strings.HasPrefix(a, "--proxy-server=") ||
			strings.HasPrefix(a, "--proxy-bypass=") ||
			strings.HasPrefix(a, "--proxy-bypass-list=") {
			continue
		}
		out = append(out, a)
	}
	return out
}

// chromiumProxyBypassList converts a normalized comma-separated NO_PROXY list
// into Chromium's semicolon-separated --proxy-bypass-list format.
func chromiumProxyBypassList(noProxy string) string {
	norm := traffic.NormalizeNoProxy(noProxy)
	if norm == "" {
		return ""
	}
	parts := strings.Split(norm, ",")
	out := make([]string, 0, len(parts))
	for _, p := range parts {
		p = strings.TrimSpace(p)
		if p == "" {
			continue
		}
		if strings.HasPrefix(p, ".") {
			p = "*" + p
		}
		out = append(out, p)
	}
	return strings.Join(out, ";")
}

func decodeStrSlice(raw json.RawMessage) []string {
	var out []string
	if len(raw) > 0 {
		_ = json.Unmarshal(raw, &out)
	}
	return out
}

func decodeStrMap(raw json.RawMessage) map[string]string {
	out := map[string]string{}
	if len(raw) > 0 {
		_ = json.Unmarshal(raw, &out)
	}
	return out
}

func encodeJSON(v any) json.RawMessage {
	b, err := json.Marshal(v)
	if err != nil {
		return nil
	}
	return b
}

// HostTools are runtime host-provided tools added to EVERY agent's base list (via
// ToolAugment); the tools table then filters them per-agent binding. Currently the
// traffic tools, gated by the global capture switch: empty when capture is off, so
// no agent gets traffic_search/traffic_get regardless of binding.
func (m *Manager) HostTools() []actool.CoreTool {
	if m.traffic == nil || !m.TrafficEnabled() {
		return nil
	}
	return m.traffic.Tools()
}

func (m *Manager) Assets() *pgdb.AssetStore  { return m.assets }
func (m *Manager) PG() *pgdb.DB              { return m.pg }
func (m *Manager) Traffic() *traffic.Traffic { return m.traffic }
func (m *Manager) MihomoService() *mihomo.Service {
	if m == nil {
		return nil
	}
	m.mu.RLock()
	defer m.mu.RUnlock()
	return m.mihomo
}

func (m *Manager) mihomoConfigLocked() mihomo.Config {
	if !m.mihomoCfgInit && m.mihomoCfg.MixedPort == 0 && m.mihomoCfg.ControllerPort == 0 && m.mihomoCfg.Mode == "" {
		return mihomo.DefaultConfig()
	}
	return mihomo.NormalizeConfig(m.mihomoCfg)
}

// MihomoConfig returns a normalized copy of the current Mihomo configuration.
func (m *Manager) MihomoConfig() mihomo.Config {
	if m == nil {
		return mihomo.DefaultConfig()
	}
	m.mu.RLock()
	defer m.mu.RUnlock()
	return m.mihomoConfigLocked()
}

// EgressMode returns the active egress mode ("direct" | "manual" | "mihomo").
func (m *Manager) EgressMode() string {
	if m == nil {
		return EgressModeDirect
	}
	m.mu.RLock()
	defer m.mu.RUnlock()
	switch m.egressMode {
	case EgressModeDirect, EgressModeManual, EgressModeMihomo:
		return m.egressMode
	default:
		if strings.TrimSpace(m.globalProxy) != "" {
			return EgressModeManual
		}
		return EgressModeDirect
	}
}

// SetEgressMode validates, persists, and applies the unified egress mode.
func (m *Manager) SetEgressMode(raw string) error {
	mode, err := normalizeEgressMode(raw)
	if err != nil {
		return err
	}
	if m.pg != nil {
		if err := m.pg.SetSetting(settingEgressMode, mode); err != nil {
			return err
		}
	}
	m.mu.Lock()
	m.egressMode = mode
	m.mu.Unlock()
	m.syncEgressRuntime()
	return nil
}

// NoProxy returns the normalized NO_PROXY exclusion list (always starting with
// 127.0.0.1,localhost,::1).
func (m *Manager) NoProxy() string {
	if m == nil {
		return traffic.NormalizeNoProxy("")
	}
	m.mu.RLock()
	raw := m.noProxy
	m.mu.RUnlock()
	return traffic.NormalizeNoProxy(raw)
}

// SetNoProxy normalizes, persists, and propagates NO_PROXY to Mihomo and all
// runtime subsystems.
func (m *Manager) SetNoProxy(raw string) error {
	norm := traffic.NormalizeNoProxy(raw)
	if m.pg != nil {
		if err := m.pg.SetSetting(settingNoProxy, norm); err != nil {
			return err
		}
	}
	m.mu.Lock()
	m.noProxy = norm
	svc := m.mihomo
	m.mu.Unlock()
	if svc != nil {
		svc.SetNoProxy(norm)
	}
	m.syncEgressRuntime()
	return nil
}

// SaveMihomoConfig validates, persists, and applies a new Mihomo configuration.
func (m *Manager) SaveMihomoConfig(cfg mihomo.Config) error {
	cfg = mihomo.NormalizeConfig(cfg)
	if err := mihomo.ValidateConfig(cfg); err != nil {
		return err
	}
	if m.pg != nil {
		b, err := json.Marshal(cfg)
		if err != nil {
			return fmt.Errorf("marshal mihomo config: %w", err)
		}
		if err := m.pg.SetSetting(settingMihomoConfig, string(b)); err != nil {
			return err
		}
	}
	m.mu.Lock()
	m.mihomoCfg = cfg
	m.mihomoCfgInit = true
	svc := m.mihomo
	m.mu.Unlock()
	if svc != nil {
		if err := svc.UpdateConfig(cfg); err != nil {
			return err
		}
	}
	m.syncEgressRuntime()
	return nil
}

// EgressProxy returns the active upstream egress proxy URL for worker/target
// traffic (excluding the local MITM recording layer):
//   - "mihomo" → Mihomo mixed proxy URL when running && ProxyWorkers is true
//   - "manual" → globalProxy
//   - "direct" → ""
func (m *Manager) EgressProxy() string {
	if m == nil {
		return ""
	}
	mode := m.EgressMode()
	switch mode {
	case EgressModeMihomo:
		m.mu.RLock()
		svc := m.mihomo
		cfg := m.mihomoConfigLocked()
		m.mu.RUnlock()
		if svc != nil && svc.Running() && cfg.ProxyWorkers {
			return svc.MixedProxyURL()
		}
		return ""
	case EgressModeManual:
		return m.GlobalProxy()
	default:
		return ""
	}
}

// ProxyAddr returns the egress proxy address agents route target traffic through:
//   - capture ON  → the recording MITM proxy (which exits via EgressProxy());
//     agents also get its CA (see ProxyCACert).
//   - capture OFF → EgressProxy() directly (empty CA — real target certs).
func (m *Manager) ProxyAddr() string {
	if m == nil {
		return ""
	}
	if m.traffic != nil && m.TrafficEnabled() {
		return m.traffic.ProxyAddr()
	}
	return m.EgressProxy()
}

// ProxyCACert returns the CA cert path agents must trust to verify HTTPS through
// the egress proxy. Non-empty ONLY when traffic capture is on (the MITM re-signs
// certs).
func (m *Manager) ProxyCACert() string {
	if m == nil || m.traffic == nil || !m.TrafficEnabled() {
		return ""
	}
	return m.traffic.CACertPath()
}

// DisableEnvProxy returns true when explicit direct or active Mihomo routing is
// in effect, preventing stray host OS HTTP_PROXY/HTTPS_PROXY/ALL_PROXY env vars
// from hijacking ARTEX requests (C9).
func (m *Manager) DisableEnvProxy() bool {
	if m == nil {
		return false
	}
	switch m.EgressMode() {
	case EgressModeDirect:
		return true
	case EgressModeMihomo:
		if svc := m.MihomoService(); svc != nil && svc.Running() {
			return true
		}
		return false
	default:
		return false
	}
}

// AgentProxyConfig builds the full agent.ProxyConfig for Worker, ChatAgent,
// MainAgent, and Planner. When captureAllowed is false (e.g. General Mode),
// the MITM recording proxy and CA cert are omitted while EgressProxyAddr,
// NoProxy, and DisableEnvProxy remain preserved (C4, C9).
func (m *Manager) AgentProxyConfig(captureAllowed bool) agent.ProxyConfig {
	if m == nil {
		return agent.ProxyConfig{}
	}
	egress := m.EgressProxy()
	noProxy := m.NoProxy()
	disableEnv := m.DisableEnvProxy()
	if captureAllowed && m.traffic != nil && m.TrafficEnabled() {
		return agent.ProxyConfig{
			ProxyAddr:       m.traffic.ProxyAddr(),
			ProxyCACert:     m.traffic.CACertPath(),
			EgressProxyAddr: egress,
			NoProxy:         noProxy,
			DisableEnvProxy: disableEnv,
		}
	}
	return agent.ProxyConfig{
		ProxyAddr:       egress,
		ProxyCACert:     "",
		EgressProxyAddr: egress,
		NoProxy:         noProxy,
		DisableEnvProxy: disableEnv,
	}
}

// EffectiveLLMProxy resolves the 3-state LLM proxy precedence:
//  1. profileProxy == "direct" -> ("", "direct")
//  2. profileProxy != ""       -> (profileProxy, "custom")
//  3. profileProxy == ""       -> Mihomo mixed URL ("mihomo") when egressMode=="mihomo"
//     && Mihomo running && ProxyLLM && baseURL does not match NO_PROXY; else ("", "direct").
func (m *Manager) EffectiveLLMProxy(profileProxy, baseURL string) (proxyURL string, route string) {
	trimmed := strings.TrimSpace(profileProxy)
	if traffic.IsDirectSentinel(trimmed) {
		return "", "direct"
	}
	if trimmed != "" {
		return trimmed, "custom"
	}
	if m != nil && m.EgressMode() == EgressModeMihomo {
		m.mu.RLock()
		svc := m.mihomo
		cfg := m.mihomoConfigLocked()
		noProxy := traffic.NormalizeNoProxy(m.noProxy)
		m.mu.RUnlock()
		if svc != nil && svc.Running() && cfg.ProxyLLM {
			if strings.TrimSpace(baseURL) == "" || !traffic.MatchesNoProxy(baseURL, noProxy) {
				if u := svc.MixedProxyURL(); u != "" {
					return u, "mihomo"
				}
			}
		}
	}
	return "", "direct"
}

// EffectiveWebSearchProxy resolves the effective proxy URL and route label for
// web search requests (including C11: deepseek backend follows LLM proxy policy
// unless web_search_proxy is explicitly overridden).
func (m *Manager) EffectiveWebSearchProxy(backend, activeProfileProxy, activeBaseURL string) (proxyURL string, route string) {
	if m == nil {
		return "", "direct"
	}
	m.mu.RLock()
	wsProxy := strings.TrimSpace(m.webSearchProxy)
	m.mu.RUnlock()
	return m.ResolveWebSearchProxy(wsProxy, backend, activeProfileProxy, activeBaseURL)
}

// ResolveWebSearchProxy resolves the effective proxy URL and route label using
// an explicit overrideProxy (e.g. from testWebSearch's unsaved form input or the
// persisted web_search_proxy setting).
func (m *Manager) ResolveWebSearchProxy(overrideProxy, backend, activeProfileProxy, activeBaseURL string) (proxyURL string, route string) {
	wsProxy := strings.TrimSpace(overrideProxy)
	if traffic.IsDirectSentinel(wsProxy) {
		return "", "direct"
	}
	if wsProxy != "" {
		return wsProxy, "custom"
	}
	if strings.EqualFold(strings.TrimSpace(backend), deepSeekWebSearchBackend) {
		return m.EffectiveLLMProxy(activeProfileProxy, activeBaseURL)
	}
	if m == nil {
		return "", "direct"
	}
	switch m.EgressMode() {
	case EgressModeMihomo:
		m.mu.RLock()
		svc := m.mihomo
		cfg := m.mihomoConfigLocked()
		m.mu.RUnlock()
		if svc != nil && svc.Running() && cfg.ProxyWebSearch {
			if u := svc.MixedProxyURL(); u != "" {
				return u, "mihomo"
			}
		}
	case EgressModeManual:
		if gp := m.GlobalProxy(); gp != "" {
			return gp, "manual"
		}
	}
	return "", "direct"
}

// EffectiveSelfUpdateProxy returns the proxy URL and route for GitHub self-updates.
func (m *Manager) EffectiveSelfUpdateProxy() (string, string) {
	if m == nil {
		return "", "direct"
	}
	switch m.EgressMode() {
	case EgressModeMihomo:
		m.mu.RLock()
		svc := m.mihomo
		cfg := m.mihomoConfigLocked()
		m.mu.RUnlock()
		if svc != nil && svc.Running() && cfg.ProxySelfUpdate {
			if u := svc.MixedProxyURL(); u != "" {
				return u, "mihomo"
			}
		}
	case EgressModeManual:
		if gp := m.GlobalProxy(); gp != "" {
			return gp, "manual"
		}
	}
	return "", "direct"
}

// EffectiveNotifyProxy returns the proxy URL and route for outbound IM/webhook notifications.
func (m *Manager) EffectiveNotifyProxy() (string, string) {
	if m == nil {
		return "", "direct"
	}
	if m.EgressMode() == EgressModeMihomo {
		m.mu.RLock()
		svc := m.mihomo
		cfg := m.mihomoConfigLocked()
		m.mu.RUnlock()
		if svc != nil && svc.Running() && cfg.ProxyNotify {
			if u := svc.MixedProxyURL(); u != "" {
				return u, "mihomo"
			}
		}
	}
	return "", "direct"
}

// EffectiveRemoteMCPProxy returns the proxy URL and route for remote HTTP/SSE MCP clients.
func (m *Manager) EffectiveRemoteMCPProxy() (string, string) {
	if m == nil {
		return "", "direct"
	}
	if m.EgressMode() == EgressModeMihomo {
		m.mu.RLock()
		svc := m.mihomo
		cfg := m.mihomoConfigLocked()
		m.mu.RUnlock()
		if svc != nil && svc.Running() && cfg.ProxyMCPRemote {
			if u := svc.MixedProxyURL(); u != "" {
				return u, "mihomo"
			}
		}
	}
	return "", "direct"
}

// EffectiveEnrichDNS returns Mihomo's local DNS listener address when Mihomo is
// active and ProxyEnrichDNS is enabled, else "".
func (m *Manager) EffectiveEnrichDNS() string {
	if m == nil || m.EgressMode() != EgressModeMihomo {
		return ""
	}
	m.mu.RLock()
	svc := m.mihomo
	cfg := m.mihomoConfigLocked()
	m.mu.RUnlock()
	if svc != nil && svc.Running() && cfg.ProxyEnrichDNS {
		return svc.DNSAddr()
	}
	return ""
}

// syncEgressRuntime synchronizes safedial, MITM upstream/NO_PROXY, notify,
// enrich, and the built-in browser MCP with the current unified egress state.
// Must be called WITHOUT m.mu held.
func (m *Manager) syncEgressRuntime() {
	if m == nil {
		return
	}
	egress := m.EgressProxy()
	noProxy := m.NoProxy()

	var managed []string
	var blocked []string
	if m.traffic != nil {
		if hp := proxyHostPort(m.traffic.ProxyAddr()); hp != "" {
			managed = append(managed, hp)
		}
	}
	if svc := m.MihomoService(); svc != nil {
		if ctrl := strings.TrimSpace(svc.ControllerAddr()); ctrl != "" {
			blocked = append(blocked, ctrl)
		}
		if mp := proxyHostPort(svc.MixedProxyURL()); mp != "" {
			managed = append(managed, mp)
		} else if cfg := m.MihomoConfig(); cfg.MixedPort > 0 {
			managed = append(managed, fmt.Sprintf("127.0.0.1:%d", cfg.MixedPort))
		}
	} else {
		cfg := m.MihomoConfig()
		if cfg.ControllerPort > 0 {
			blocked = append(blocked, fmt.Sprintf("127.0.0.1:%d", cfg.ControllerPort))
		}
	}
	safedial.SetManagedProxyAddrs(managed)
	safedial.SetBlockedLoopbackAddrs(blocked)

	if m.traffic != nil {
		if err := m.traffic.SetUpstreamProxy(egress); err != nil {
			log.Printf("[proxy] 更新记录代理上游失败 (%s): %v", traffic.MaskProxyURL(egress), err)
		}
		m.traffic.SetNoProxy(noProxy)
	}

	notify.SetProxyProvider(func() (string, string) {
		p, _ := m.EffectiveNotifyProxy()
		return p, m.NoProxy()
	})

	if m.enrich != nil {
		m.enrich.SetNoProxyFunc(m.NoProxy)
		m.enrich.SetDNSResolverFunc(m.EffectiveEnrichDNS)
	}

	if m.pg != nil {
		m.syncBrowserMCPProxy()
	}
}

// proxyHostPort extracts host:port from a proxy URL (or bare host:port).
func proxyHostPort(raw string) string {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return ""
	}
	if strings.Contains(raw, "://") {
		u, err := url.Parse(raw)
		if err != nil || u.Host == "" {
			return ""
		}
		return u.Host
	}
	if _, _, err := net.SplitHostPort(raw); err == nil {
		return raw
	}
	return ""
}

// GlobalProxy returns the configured manual global egress proxy URL (empty = unset).
func (m *Manager) GlobalProxy() string {
	if m == nil {
		return ""
	}
	m.mu.RLock()
	defer m.mu.RUnlock()
	return m.globalProxy
}

// SetGlobalProxy validates, persists and applies the manual global egress proxy
// (http/https/socks5/socks5h, optional user:pass; empty = clear). Callers must
// rebuild agents afterwards so the capture-off path picks up the change too.
func (m *Manager) SetGlobalProxy(raw string) error {
	raw = strings.TrimSpace(raw)
	if raw != "" {
		if _, err := traffic.ValidateProxyURL(raw); err != nil {
			return err
		}
	}
	if m.pg != nil {
		if err := m.pg.SetSetting(settingGlobalProxy, raw); err != nil {
			return err
		}
	}
	m.mu.Lock()
	m.globalProxy = raw
	m.mu.Unlock()
	m.syncEgressRuntime()
	return nil
}

func (m *Manager) Close() error {
	m.mu.Lock()
	mihomoSvc := m.mihomo
	enrichEng := m.enrich
	trafficSvc := m.traffic
	pg := m.pg
	m.mu.Unlock()
	// Close Mihomo FIRST so Exit 0 / Exit 75 never leaves an orphaned mihomo.exe.
	if mihomoSvc != nil {
		if err := mihomoSvc.Close(); err != nil {
			log.Printf("[mihomo] close: %v", err)
		}
	}
	if enrichEng != nil {
		enrichEng.Close()
	}
	if trafficSvc != nil {
		trafficSvc.Close()
	}
	if pg != nil {
		return pg.Close()
	}
	return nil
}

// isTerminalStatus reports whether a task status is terminal (done/failed/timeout).
// Package-local shim over db.IsTerminal so all server files share one definition.
func isTerminalStatus(status string) bool { return pgdb.IsTerminal(status) }

// unixOrZero returns t's unix seconds, or 0 when the time is nil.
func unixOrZero(t *time.Time) int64 {
	if t == nil {
		return 0
	}
	return t.Unix()
}

func unixNanoOrZero(t *time.Time) int64 {
	if t == nil {
		return 0
	}
	return t.UnixNano()
}

func taskFromPG(pt *pgdb.Task, store *pgdb.ExplorationStore, ic *intercept.Interceptor) *Task {
	return &Task{
		ID: strconv.FormatInt(pt.ID, 10), ExpID: pt.ExplorationID,
		Mode:       normalizeTaskModeOrDefault(pt.Mode),
		Name:       pt.Name,
		CategoryID: cloneInt64Ptr(pt.CategoryID), CategoryName: pt.CategoryName,
		PinnedAt:    unixOrZero(pt.PinnedAt),
		Description: pt.Description, Goal: pt.Goal, CreatedAt: pt.CreatedAt.Unix(), Paused: pt.Paused, Queued: pt.Queued,
		QueuedAt: unixNanoOrZero(pt.QueuedAt), QueueMode: pt.QueueMode,
		CompletedAt: unixOrZero(pt.CompletedAt), Status: pt.Status, ParentRef: pt.ParentRef,
		LLMProfileID:  pt.LLMProfileID,
		LLMProfileIDs: append([]int64(nil), pt.LLMProfileIDs...), ActiveLLMProfileID: pt.ActiveLLMProfileID,
		LLMChainRevision: pt.LLMChainRevision,
		LLMFailoverState: pt.LLMFailoverState, LLMFailoverReason: pt.LLMFailoverReason,
		SourceTaskIDs:  append([]int64(nil), pt.SourceTaskIDs...),
		CompanyIDs:     append([]int64(nil), pt.CompanyIDs...),
		TimeoutSeconds: pt.TimeoutSeconds, PlanHeartbeatSeconds: pt.PlanHeartbeatSeconds,
		CoverageEnabled: pt.CoverageEnabled,
		FirstRunAt:      unixOrZero(pt.FirstRunAt), DeadlineAt: unixOrZero(pt.DeadlineAt),
		Store: store, Guard: guard.NewWithInterceptor(ic), notify: make(chan struct{}, 1),
	}
}

// UpdateTaskMetadata changes list-only task metadata without interrupting any
// planner, main-agent, or worker call.
func (m *Manager) UpdateTaskMetadata(taskID string, patch pgdb.TaskPatch) (*Task, error) {
	m.taskStateMu.Lock()
	defer m.taskStateMu.Unlock()
	id, err := strconv.ParseInt(taskID, 10, 64)
	if err != nil || id <= 0 {
		return nil, nil
	}
	updated, err := m.pg.UpdateTask(id, patch)
	if err != nil || updated == nil {
		return nil, err
	}
	m.mu.RLock()
	task := m.tasks[taskID]
	m.mu.RUnlock()
	if task == nil {
		return nil, nil
	}
	task.updateLifecycle(func(state *taskLifecycleState) {
		state.Name = updated.Name
		state.PinnedAt = unixOrZero(updated.PinnedAt)
	})
	return task, nil
}

// CreateTask creates a task + its exploration and makes it active.
// timeoutSeconds is the task-level wall-clock budget (0 = 不限时).
func (m *Manager) CreateTask(description, goal string, llmProfileID *int64, timeoutSeconds, planHeartbeatSeconds int) (*Task, error) {
	var ids []int64
	if llmProfileID != nil {
		ids = []int64{*llmProfileID}
	}
	return m.CreateTaskWithOptions(description, goal, pgdb.TaskCreateOptions{
		LLMProfileIDs: ids, TimeoutSeconds: timeoutSeconds, PlanHeartbeatSeconds: planHeartbeatSeconds,
	})
}

func (m *Manager) CreateTaskWithOptions(description, goal string, opts pgdb.TaskCreateOptions) (*Task, error) {
	if len(opts.CompanyIDs) > 0 {
		m.companyMu.Lock()
		defer m.companyMu.Unlock()
	}
	pt, err := m.pg.CreateTaskWithOptions(description, goal, opts)
	if err != nil {
		return nil, err
	}
	t := taskFromPG(pt, m.pg.Exploration(pt.ExplorationID), m.interceptor)
	m.mu.Lock()
	m.tasks[t.ID] = t
	m.active = t.ID
	m.mu.Unlock()
	return t, nil
}

// RenameTaskCategory persists a category name and refreshes every live task DTO
// that references it. taskStateMu keeps this ordered with task reassignment.
func (m *Manager) RenameTaskCategory(id int64, name string) (*pgdb.TaskCategory, error) {
	m.taskStateMu.Lock()
	defer m.taskStateMu.Unlock()
	category, err := m.pg.RenameTaskCategory(id, name)
	if err != nil {
		return nil, err
	}
	m.mu.RLock()
	defer m.mu.RUnlock()
	for _, task := range m.tasks {
		task.updateLifecycle(func(state *taskLifecycleState) {
			if state.CategoryID != nil && *state.CategoryID == id {
				state.CategoryName = category.Name
			}
		})
	}
	return category, nil
}

// DeleteTaskCategory moves all affected live tasks to the uncategorized bucket.
func (m *Manager) DeleteTaskCategory(id int64) (bool, error) {
	m.taskStateMu.Lock()
	defer m.taskStateMu.Unlock()
	deleted, err := m.pg.DeleteTaskCategory(id)
	if err != nil || !deleted {
		return deleted, err
	}
	m.mu.RLock()
	defer m.mu.RUnlock()
	for _, task := range m.tasks {
		task.updateLifecycle(func(state *taskLifecycleState) {
			if state.CategoryID != nil && *state.CategoryID == id {
				state.CategoryID = nil
				state.CategoryName = ""
			}
		})
	}
	return true, nil
}

// SetTaskCategory updates one live task without interrupting its runtime.
func (m *Manager) SetTaskCategory(taskID string, categoryID *int64) (*pgdb.TaskCategory, error) {
	m.taskStateMu.Lock()
	defer m.taskStateMu.Unlock()
	id, err := strconv.ParseInt(taskID, 10, 64)
	if err != nil || id <= 0 {
		return nil, pgdb.ErrTaskCategoryTaskNotFound
	}
	category, err := m.pg.SetTaskCategory(id, categoryID)
	if err != nil {
		return nil, err
	}
	m.mu.RLock()
	task := m.tasks[taskID]
	m.mu.RUnlock()
	if task != nil {
		task.updateLifecycle(func(state *taskLifecycleState) {
			state.CategoryID = cloneInt64Ptr(categoryID)
			state.CategoryName = ""
			if category != nil {
				state.CategoryName = category.Name
			}
		})
	}
	return category, nil
}

// SetTasksCategory applies one category change to several tasks at once. The
// database write and the in-memory refresh share taskStateMu, so a concurrent
// single-task update cannot interleave and leave a live DTO stale. The returned
// set holds the ids that were actually moved; callers report the rest as gone.
func (m *Manager) SetTasksCategory(taskIDs []string, categoryID *int64) (map[string]bool, *pgdb.TaskCategory, error) {
	m.taskStateMu.Lock()
	defer m.taskStateMu.Unlock()
	numeric := make([]int64, 0, len(taskIDs))
	for _, taskID := range taskIDs {
		id, err := strconv.ParseInt(taskID, 10, 64)
		if err != nil || id <= 0 {
			return nil, nil, pgdb.ErrTaskCategoryTaskNotFound
		}
		numeric = append(numeric, id)
	}
	updatedIDs, category, err := m.pg.SetTasksCategory(numeric, categoryID)
	if err != nil {
		return nil, nil, err
	}
	categoryName := ""
	if category != nil {
		categoryName = category.Name
	}
	updated := make(map[string]bool, len(updatedIDs))
	m.mu.RLock()
	tasks := make([]*Task, 0, len(updatedIDs))
	for _, id := range updatedIDs {
		taskID := strconv.FormatInt(id, 10)
		updated[taskID] = true
		if task := m.tasks[taskID]; task != nil {
			tasks = append(tasks, task)
		}
	}
	m.mu.RUnlock()
	for _, task := range tasks {
		task.updateLifecycle(func(state *taskLifecycleState) {
			state.CategoryID = cloneInt64Ptr(categoryID)
			state.CategoryName = categoryName
		})
	}
	return updated, category, nil
}

// DeleteCompanyWithAssets keeps the database cascade and live task handles in
// one manager-level critical section. This closes the gap where a task could
// commit its company scope immediately before registration and miss the
// post-delete in-memory sweep.
func (m *Manager) DeleteCompanyWithAssets(id int64, deleteAssets bool) (int64, error) {
	m.companyMu.Lock()
	defer m.companyMu.Unlock()
	assetsDeleted, err := m.pg.Companies().DeleteCompanyWithAssets(id, deleteAssets)
	if err != nil {
		return 0, err
	}
	m.mu.Lock()
	for _, task := range m.tasks {
		task.updateLifecycle(func(state *taskLifecycleState) {
			companyIDs := make([]int64, 0, len(state.CompanyIDs))
			for _, companyID := range state.CompanyIDs {
				if companyID != id {
					companyIDs = append(companyIDs, companyID)
				}
			}
			state.CompanyIDs = companyIDs
		})
	}
	m.mu.Unlock()
	return assetsDeleted, nil
}

// ReplaceTaskLLMProfiles resets a task's ordered provider chain and mirrors the
// committed state onto the live task handle. Terminal tasks are editable too —
// their 主 Agent 对话 keeps running on the chain after the task finishes.
func (m *Manager) ReplaceTaskLLMProfiles(id string, profileIDs []int64, activeProfileID int64) (int64, error) {
	n, err := strconv.ParseInt(id, 10, 64)
	if err != nil {
		return 0, err
	}
	if err := m.pg.ReplaceTaskLLMProfiles(n, profileIDs, activeProfileID); err != nil {
		return 0, err
	}
	pt, err := m.pg.GetTask(n)
	if err != nil || pt == nil {
		return 0, err
	}
	m.mu.Lock()
	if task := m.tasks[id]; task != nil {
		task.setLLMState(pt.LLMProfileID, pt.ActiveLLMProfileID, pt.LLMProfileIDs, pt.LLMChainRevision, pt.LLMFailoverState, pt.LLMFailoverReason)
	}
	m.mu.Unlock()
	// 终态任务不重开额度阻塞意图:任务已经没有 worker 在跑,重开只会把它们从
	// blocked 挪到 open——那里既没人执行,也不再满足「重跑意图」的可重跑条件,
	// 反而变成死状态。终态任务想接着跑,走重跑意图/新增目标,那条路会把任务重新
	// admit 回运行态。
	if pgdb.IsTerminal(pt.Status) {
		return 0, nil
	}
	if task, ok := m.Task(id); ok {
		reopened, reopenErr := task.Store.ReopenIntentsByBlockedReason(pgdb.IntentBlockedLLMQuota)
		if reopenErr != nil {
			return reopened, reopenErr
		}
		return reopened, nil
	}
	return 0, nil
}

// LoadExisting rebuilds in-memory task handles from the PG task registry.
//
// perf: the per-task conversion is done OUTSIDE m.mu. taskFromPG issues a DB query
// (Exploration) and builds a Guard/notify channel per task, so holding the write lock
// across the loop scaled lock hold time with the task count and, on a slow DB, hung
// every Task/List/ActiveTask/SetActive/ResolveTask caller — including list polling.
// The lock now covers only the map insert plus the in-memory newest-task pick.
func (m *Manager) LoadExisting() []*Task {
	pts, err := m.pg.ListTasks()
	if err != nil {
		log.Printf("[manager] reload: %v", err)
		return nil
	}
	// Snapshot which rows are actually missing under a READ lock (pure map lookups,
	// no I/O), so handles are still built only for genuinely new tasks — the same
	// work the old loop did, just without the write lock held.
	m.mu.RLock()
	missing := make([]*pgdb.Task, 0, len(pts))
	for _, pt := range pts {
		if _, ok := m.tasks[strconv.FormatInt(pt.ID, 10)]; !ok {
			missing = append(missing, pt)
		}
	}
	m.mu.RUnlock()
	// Build candidates lock-free. The registry is re-checked under m.mu below, so a
	// task inserted by a concurrent path while we build is skipped rather than
	// overwritten — LoadExisting still means "add what PG has and memory lacks".
	type candidate struct {
		id string
		t  *Task
	}
	candidates := make([]candidate, 0, len(missing))
	for _, pt := range missing {
		candidates = append(candidates, candidate{
			id: strconv.FormatInt(pt.ID, 10),
			t:  taskFromPG(pt, m.pg.Exploration(pt.ExplorationID), m.interceptor),
		})
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	var loaded []*Task
	for _, c := range candidates {
		if _, ok := m.tasks[c.id]; ok {
			continue
		}
		m.tasks[c.id] = c.t
		loaded = append(loaded, c.t)
	}
	if m.active == "" {
		var newest *Task
		for _, t := range m.tasks {
			if newest == nil || t.CreatedAt > newest.CreatedAt {
				newest = t
			}
		}
		if newest != nil {
			m.active = newest.ID
		}
	}
	if len(loaded) > 0 {
		log.Printf("[manager] reloaded %d task(s) from PG", len(loaded))
	}
	return loaded
}

// SetTaskPaused persists a task's paused state.
func (m *Manager) SetTaskPaused(id string, paused bool) error {
	m.taskStateMu.Lock()
	defer m.taskStateMu.Unlock()
	n, err := strconv.ParseInt(id, 10, 64)
	if err != nil {
		return err
	}
	if err := m.pg.SetPaused(n, paused); err != nil {
		return err
	}
	m.mu.Lock()
	if t := m.tasks[id]; t != nil {
		t.updateLifecycle(func(state *taskLifecycleState) {
			state.Paused = paused
		})
	}
	m.mu.Unlock()
	return nil
}

// ApplyTaskAdmission atomically commits the lifecycle fields controlled by the
// concurrency scheduler. Keeping status, paused and queue metadata in one UPDATE
// prevents a failed resume from leaving a task half-revived (for example running
// but still user-paused, or dequeued without an Engine start).
//
// preservePosition applies only when the row is already queued. A repeated
// admission keeps its FIFO timestamp; a task that was explicitly paused and is
// now re-queued receives a fresh tail position.
func (m *Manager) ApplyTaskAdmission(id, expectedStatus, status string, queued bool, mode string, preservePosition bool) error {
	m.taskStateMu.Lock()
	defer m.taskStateMu.Unlock()
	n, err := strconv.ParseInt(id, 10, 64)
	if err != nil {
		return err
	}
	if queued {
		if mode != "bootstrap" && mode != "resume" {
			return fmt.Errorf("invalid queue mode %q", mode)
		}
	} else {
		mode = ""
	}

	var queuedAt, completedAt, firstRunAt, deadlineAt sql.NullTime
	var committedMode string
	err = m.pg.QueryRow(`UPDATE tasks
	SET status=$2,
	    completed_at=CASE
	        WHEN $2 IN ('done','failed','timeout') THEN COALESCE(completed_at, now())
	        ELSE NULL
	    END,
	    paused=false,
	    queued=$3,
	    queued_at=CASE
	        WHEN NOT $3 THEN NULL
	        WHEN $5 AND queued THEN COALESCE(queued_at, now())
	        ELSE now()
	    END,
	    queue_mode=CASE
	        WHEN NOT $3 THEN ''
	        WHEN ($5 AND queued AND queue_mode='bootstrap') OR $4='bootstrap' THEN 'bootstrap'
	        ELSE 'resume'
	    END,
	    first_run_at=CASE
	        WHEN $6='timeout' AND $2 NOT IN ('done','failed','timeout') THEN NULL
	        ELSE first_run_at
	    END,
	    deadline_at=CASE
	        WHEN $6='timeout' AND $2 NOT IN ('done','failed','timeout') THEN NULL
	        ELSE deadline_at
	    END
	WHERE id=$1 AND deleted_at IS NULL AND status=$6
	RETURNING queued_at, queue_mode, completed_at, first_run_at, deadline_at`, n, status, queued, mode, preservePosition, expectedStatus).
		Scan(&queuedAt, &committedMode, &completedAt, &firstRunAt, &deadlineAt)
	if errors.Is(err, sql.ErrNoRows) {
		return fmt.Errorf("task %s lifecycle changed before admission (expected status %q)", id, expectedStatus)
	}
	if err != nil {
		return err
	}

	m.mu.Lock()
	if t := m.tasks[id]; t != nil {
		t.updateLifecycle(func(state *taskLifecycleState) {
			state.Status = status
			state.Paused = false
			state.Queued = queued
			state.QueueMode = committedMode
			state.QueuedAt = 0
			if queuedAt.Valid {
				state.QueuedAt = queuedAt.Time.UnixNano()
			}
			state.CompletedAt = 0
			if completedAt.Valid {
				state.CompletedAt = completedAt.Time.Unix()
			}
			state.FirstRunAt = 0
			if firstRunAt.Valid {
				state.FirstRunAt = firstRunAt.Time.Unix()
			}
			state.DeadlineAt = 0
			if deadlineAt.Valid {
				state.DeadlineAt = deadlineAt.Time.Unix()
			}
		})
	}
	m.mu.Unlock()
	return nil
}

// ApplyTaskPause atomically removes a task from the admission queue and records
// the user pause. queue_mode is intentionally retained so resuming a never-run
// bootstrap task still performs goal decomposition, but the next enqueue receives
// a new queued_at timestamp and therefore moves to the FIFO tail.
func (m *Manager) ApplyTaskPause(id string) error {
	m.taskStateMu.Lock()
	defer m.taskStateMu.Unlock()
	n, err := strconv.ParseInt(id, 10, 64)
	if err != nil {
		return err
	}
	var mode string
	err = m.pg.QueryRow(`UPDATE tasks
		SET paused=true, queued=false, queued_at=NULL
		WHERE id=$1 AND deleted_at IS NULL AND paused=false
		  AND status NOT IN ('done','failed','timeout')
		RETURNING COALESCE(queue_mode,'')`, n).Scan(&mode)
	if errors.Is(err, sql.ErrNoRows) {
		return fmt.Errorf("task %s is unavailable for pause", id)
	}
	if err != nil {
		return err
	}
	m.mu.Lock()
	if t := m.tasks[id]; t != nil {
		t.updateLifecycle(func(state *taskLifecycleState) {
			state.Paused = true
			state.Queued = false
			state.QueuedAt = 0
			state.QueueMode = mode
		})
	}
	m.mu.Unlock()
	return nil
}

// EnqueueTask persists the concurrency hold and syncs the in-memory handle.
func (m *Manager) EnqueueTask(id, mode string) error {
	m.taskStateMu.Lock()
	defer m.taskStateMu.Unlock()
	n, err := strconv.ParseInt(id, 10, 64)
	if err != nil {
		return err
	}
	if mode != "bootstrap" && mode != "resume" {
		return fmt.Errorf("invalid queue mode %q", mode)
	}
	var queuedAt time.Time
	var committedMode string
	err = m.pg.QueryRow(`UPDATE tasks
		SET queued=true,
		    queued_at=CASE WHEN queued THEN COALESCE(queued_at, now()) ELSE now() END,
		    queue_mode=CASE
		        WHEN queue_mode='bootstrap' OR $2='bootstrap' THEN 'bootstrap'
		        ELSE 'resume'
		    END
		WHERE id=$1 AND deleted_at IS NULL
		RETURNING queued_at, queue_mode`, n, mode).Scan(&queuedAt, &committedMode)
	if errors.Is(err, sql.ErrNoRows) {
		return fmt.Errorf("task %s is unavailable for enqueue", id)
	}
	if err != nil {
		return err
	}
	m.mu.Lock()
	if t := m.tasks[id]; t != nil {
		t.updateLifecycle(func(state *taskLifecycleState) {
			state.QueuedAt = queuedAt.UnixNano()
			state.Queued = true
			state.QueueMode = committedMode
		})
	}
	m.mu.Unlock()
	return nil
}

// DequeueTask removes the concurrency hold. clearMode=false is used when a user
// pauses a queued task so a later resume still knows whether bootstrap is needed.
func (m *Manager) DequeueTask(id string, clearMode bool) error {
	m.taskStateMu.Lock()
	defer m.taskStateMu.Unlock()
	n, err := strconv.ParseInt(id, 10, 64)
	if err != nil {
		return err
	}
	if err := m.pg.Dequeue(n, clearMode); err != nil {
		return err
	}
	m.mu.Lock()
	if t := m.tasks[id]; t != nil {
		t.updateLifecycle(func(state *taskLifecycleState) {
			state.Queued = false
			state.QueuedAt = 0
			if clearMode {
				state.QueueMode = ""
			}
		})
	}
	m.mu.Unlock()
	return nil
}

// TaskStatus returns a task's current in-memory status (empty if unknown).
func (m *Manager) TaskStatus(id string) string {
	m.mu.RLock()
	defer m.mu.RUnlock()
	if t := m.tasks[id]; t != nil {
		return t.lifecycleSnapshot().Status
	}
	return ""
}

// StampTaskFirstRun stamps first_run_at + deadline_at on the first real run (idempotent
// in DB) and mirrors deadline_at on the live handle. Returns the deadline unix (0 = 不限).
func (m *Manager) StampTaskFirstRun(id string) (int64, error) {
	m.taskStateMu.Lock()
	defer m.taskStateMu.Unlock()
	n, err := strconv.ParseInt(id, 10, 64)
	if err != nil {
		return 0, err
	}
	m.mu.RLock()
	timeout := 0
	if t := m.tasks[id]; t != nil {
		timeout = t.TimeoutSeconds
	}
	m.mu.RUnlock()
	dl, err := m.pg.StampFirstRun(n, timeout)
	if err != nil {
		return 0, err
	}
	var dlUnix int64
	if dl != nil {
		dlUnix = dl.Unix()
	}
	m.mu.Lock()
	if t := m.tasks[id]; t != nil {
		t.updateLifecycle(func(state *taskLifecycleState) {
			if state.FirstRunAt == 0 {
				state.FirstRunAt = time.Now().Unix()
			}
			state.DeadlineAt = dlUnix
		})
	}
	m.mu.Unlock()
	return dlUnix, nil
}

// SetTaskStatusGuarded sets a TERMINAL status only if the task isn't already terminal
// (resolves the completed↔timeout race — first terminal writer wins). Reflects the
// won status on the live handle. won=false means another terminal already stuck.
func (m *Manager) SetTaskStatusGuarded(id, status string) (won bool, err error) {
	m.taskStateMu.Lock()
	defer m.taskStateMu.Unlock()
	n, err := strconv.ParseInt(id, 10, 64)
	if err != nil {
		return false, err
	}
	won, err = m.pg.SetTerminalStatusGuarded(n, status)
	if err != nil || !won {
		return won, err
	}
	m.mu.Lock()
	if t := m.tasks[id]; t != nil {
		t.updateLifecycle(func(state *taskLifecycleState) {
			state.Status = status
			if state.CompletedAt == 0 {
				state.CompletedAt = time.Now().Unix()
			}
		})
	}
	m.mu.Unlock()
	return true, nil
}

// SetTaskStatus persists a task's lifecycle status (e.g. "done") and reflects it
// on the in-memory handle so the derived DTO status shows it without a reload.
func (m *Manager) SetTaskStatus(id, status string) error {
	m.taskStateMu.Lock()
	defer m.taskStateMu.Unlock()
	n, err := strconv.ParseInt(id, 10, 64)
	if err != nil {
		return err
	}
	if err := m.pg.SetStatus(n, status); err != nil {
		return err
	}
	m.mu.Lock()
	if t := m.tasks[id]; t != nil {
		t.updateLifecycle(func(state *taskLifecycleState) {
			state.Status = status
			// Mirror the DB's completed_at stamp on the live handle so the DTO shows
			// the finish time without a reload (terminal -> stamp once; else clear).
			if pgdb.IsTerminal(status) {
				if state.CompletedAt == 0 {
					state.CompletedAt = time.Now().Unix()
				}
			} else {
				state.CompletedAt = 0
			}
		})
	}
	m.mu.Unlock()
	return nil
}

// DeleteTask removes a task and optionally its related global data. Traffic has
// no task-id column, so related exchanges are resolved by exact hosts from the
// task's asset rows. Files are staged before the database operation; traffic is
// staged while PostgreSQL excludes asset/anchor writers. Both are restored on a
// database failure and purged only after its commit.
func (m *Manager) DeleteTask(id string, opts DeleteTaskOptions) (DeleteTaskResult, error) {
	result := DeleteTaskResult{Deleted: id}
	n, err := strconv.ParseInt(id, 10, 64)
	if err != nil {
		return result, err
	}
	registered, err := m.pg.GetTask(n)
	if err != nil {
		return result, err
	}
	if registered == nil {
		m.forgetTask(id, n)
		return result, nil
	}

	var fileStage *taskFileDeleteStage
	if opts.DeleteFiles {
		fileStage, err = stageTaskFiles(m.dir, id, registered.ExplorationID)
		if err != nil {
			// 观测:暂存失败此前只回在 HTTP 500 响应体里,日志无痕 —— 任务删除
			// 失败后磁盘上残留什么、为什么没删掉,事后无从查起。
			log.Printf("[task %s] 删除任务文件失败（工作区/transcript 未做暂存,数据未改动）: %v", id, err)
			return result, err
		}
		result.FilesDeleted = fileStage.deleted
	}

	var trafficStage *traffic.HostDeleteStage
	var prepare func(pgdb.TaskDeletePreparation) error
	if opts.DeleteTraffic && m.traffic != nil {
		prepare = func(p pgdb.TaskDeletePreparation) error {
			if len(p.TrafficHosts) == 0 {
				return nil
			}
			trafficStage, err = m.traffic.StageDeleteHostsExact(p.TrafficHosts)
			if err != nil {
				return err
			}
			result.TrafficDeleted = trafficStage.Deleted()
			return nil
		}
	}

	dbResult, err := m.pg.DeleteTaskCascadePrepared(
		n, opts.DeleteAssets, opts.DeleteFindings, opts.DeleteLLMRecords, prepare,
	)
	if err != nil {
		return result, rollbackTaskDelete(err, trafficStage, fileStage)
	}
	result.AssetsDeleted = dbResult.AssetsDeleted
	result.AssetsDetached = dbResult.AssetsDetached
	result.FindingsDeleted = dbResult.FindingsDeleted
	result.LLMRecordsDeleted = dbResult.LLMRecordsDeleted

	// PostgreSQL is now authoritative: finalize the staged external deletion and
	// forget the live task even if a final purge reports an error. Such errors are
	// typed so the HTTP layer can still tear down the task runtime instead of
	// incorrectly reviving a task whose database row is already gone.
	var finalizeErrs []error
	if trafficStage != nil {
		if err := trafficStage.Commit(); err != nil {
			// 观测:PG 已删掉、磁盘清理没做完是最需要告警的一类「半完成」状态
			// (残留 .delete-staging 目录永远不会再被这次删除回收)。此前该错误
			// 只经 taskDeleteCommittedError 回给 HTTP 层,日志里没有痕迹。
			log.Printf("[task %s] 流量删除已提交但外部清理未完成: %v", id, err)
			finalizeErrs = append(finalizeErrs, fmt.Errorf("finalize traffic deletion: %w", err))
		}
	}
	if fileStage != nil {
		if err := fileStage.commit(); err != nil {
			log.Printf("[task %s] 任务文件删除已提交但暂存目录清理未完成（残留 .delete-staging 需人工清理）: %v", id, err)
			finalizeErrs = append(finalizeErrs, fmt.Errorf("finalize task file deletion: %w", err))
		}
	}
	m.forgetTask(id, n)
	if err := errors.Join(finalizeErrs...); err != nil {
		return result, &taskDeleteCommittedError{err: err}
	}
	// 观测:删除成功留一行汇总(含实际删除的文件/流量/资产计数),否则「任务没了,
	// 到底删掉了什么」只能靠猜。
	log.Printf("[task %s] 已删除: 文件=%v 流量=%v 资产=%d(解绑 %d) 发现=%d LLM记录=%d",
		id, result.FilesDeleted, result.TrafficDeleted,
		result.AssetsDeleted, result.AssetsDetached, result.FindingsDeleted, result.LLMRecordsDeleted)
	return result, nil
}

// taskDeleteCommittedError means PostgreSQL deletion succeeded but purging one
// of the recoverable staging directories failed. The task must stay deleted.
type taskDeleteCommittedError struct{ err error }

func (e *taskDeleteCommittedError) Error() string {
	return "task deletion committed; external cleanup incomplete: " + e.err.Error()
}

func (e *taskDeleteCommittedError) Unwrap() error { return e.err }

func rollbackTaskDelete(cause error, trafficStage *traffic.HostDeleteStage, fileStage *taskFileDeleteStage) error {
	errs := []error{cause}
	// Reverse the preparation order. Both restorations are attempted even if the
	// first one fails, and errors.Join preserves the original PostgreSQL error.
	if trafficStage != nil {
		if err := trafficStage.Rollback(); err != nil {
			// 观测:回滚失败=流量索引/目录可能停在半删状态,日志必须留痕。
			log.Printf("[task delete] 恢复流量失败(索引/目录可能处于半删除状态): %v", err)
			errs = append(errs, fmt.Errorf("restore traffic after task delete failure: %w", err))
		}
	}
	if fileStage != nil {
		if err := fileStage.rollback(); err != nil {
			log.Printf("[task delete] 恢复任务文件失败(工作区/transcript 可能停留在暂存目录): %v", err)
			errs = append(errs, fmt.Errorf("restore task files after task delete failure: %w", err))
		}
	}
	return errors.Join(errs...)
}

func (m *Manager) forgetTask(id string, numericID int64) {
	m.mu.Lock()
	delete(m.tasks, id)
	for _, task := range m.tasks {
		task.updateLifecycle(func(state *taskLifecycleState) {
			kept := make([]int64, 0, len(state.SourceTaskIDs))
			for _, sourceID := range state.SourceTaskIDs {
				if sourceID != numericID {
					kept = append(kept, sourceID)
				}
			}
			state.SourceTaskIDs = kept
		})
	}
	if m.active == id {
		m.active = ""
		for _, t := range m.tasks {
			m.active = t.ID
			break
		}
	}
	m.mu.Unlock()
}

type stagedTaskPath struct {
	source string
	staged string
}

type taskFileDeleteStage struct {
	stageDir string
	moves    []stagedTaskPath
	deleted  bool
	done     bool
}

// stageTaskFiles atomically renames the task workspace and owned transcripts to
// a same-filesystem staging directory. The trailing dash in the transcript
// prefix is significant: exploration 12 must not match exploration 123.
func stageTaskFiles(dataDir, taskID string, explorationID int64) (*taskFileDeleteStage, error) {
	stage := &taskFileDeleteStage{}
	var targets []string
	taskDir := filepath.Join(dataDir, "tasks", taskID)
	if _, err := os.Lstat(taskDir); err == nil {
		targets = append(targets, taskDir)
	} else if !os.IsNotExist(err) {
		return nil, err
	}

	transcriptDir := filepath.Join(dataDir, "transcripts")
	entries, err := os.ReadDir(transcriptDir)
	if err != nil {
		if !os.IsNotExist(err) {
			return nil, err
		}
		entries = nil
	}
	prefix := fmt.Sprintf("exp%d-", explorationID)
	for _, entry := range entries {
		name := entry.Name()
		if !strings.HasPrefix(name, prefix) || (!entry.IsDir() && !strings.HasSuffix(name, ".jsonl")) {
			continue
		}
		targets = append(targets, filepath.Join(transcriptDir, name))
	}
	if len(targets) == 0 {
		stage.done = true
		return stage, nil
	}

	parent := filepath.Join(dataDir, ".delete-staging")
	if err := os.MkdirAll(parent, 0o700); err != nil {
		return nil, err
	}
	stage.stageDir, err = os.MkdirTemp(parent, "task-"+taskID+"-")
	if err != nil {
		return nil, err
	}
	for _, source := range targets {
		staged := filepath.Join(stage.stageDir, fmt.Sprintf("%d-%s", len(stage.moves), filepath.Base(source)))
		if err := os.Rename(source, staged); err != nil {
			cause := fmt.Errorf("stage task file %s: %w", source, err)
			if restoreErr := stage.rollback(); restoreErr != nil {
				return nil, errors.Join(cause, fmt.Errorf("restore partially staged task files: %w", restoreErr))
			}
			return nil, cause
		}
		stage.moves = append(stage.moves, stagedTaskPath{source: source, staged: staged})
	}
	stage.deleted = true
	return stage, nil
}

func (s *taskFileDeleteStage) commit() error {
	if s == nil || s.done {
		return nil
	}
	err := os.RemoveAll(s.stageDir)
	s.done = true
	return err
}

func (s *taskFileDeleteStage) rollback() error {
	if s == nil || s.done {
		return nil
	}
	var errs []error
	for i := len(s.moves) - 1; i >= 0; i-- {
		move := s.moves[i]
		if _, err := os.Lstat(move.source); err == nil {
			errs = append(errs, fmt.Errorf("restore destination already exists: %s", move.source))
			continue
		} else if !os.IsNotExist(err) {
			errs = append(errs, fmt.Errorf("inspect restore destination %s: %w", move.source, err))
			continue
		}
		if err := os.MkdirAll(filepath.Dir(move.source), 0o755); err != nil {
			errs = append(errs, fmt.Errorf("create restore parent for %s: %w", move.source, err))
			continue
		}
		if err := os.Rename(move.staged, move.source); err != nil {
			errs = append(errs, fmt.Errorf("restore %s: %w", move.source, err))
		}
	}
	if len(errs) == 0 && s.stageDir != "" {
		if err := os.RemoveAll(s.stageDir); err != nil {
			errs = append(errs, fmt.Errorf("remove task file stage: %w", err))
		}
	}
	s.done = true
	return errors.Join(errs...)
}

// deleteTaskFiles retains the standalone helper contract used by focused tests.
func deleteTaskFiles(dataDir, taskID string, explorationID int64) (bool, error) {
	stage, err := stageTaskFiles(dataDir, taskID, explorationID)
	if err != nil {
		return false, err
	}
	deleted := stage.deleted
	if err := stage.commit(); err != nil {
		return deleted, err
	}
	return deleted, nil
}

func (m *Manager) Task(id string) (*Task, bool) {
	m.mu.RLock()
	defer m.mu.RUnlock()
	t, ok := m.tasks[id]
	return t, ok
}

// TaskParentRef reads the parent-task pointer under the same lock as the task
// registry. ParentRef is deliberately NOT part of taskLifecycleState (it is only
// ever written once, by spawn_task, and never by a lifecycle transition), but it
// IS written on a handle that is already published — so an unlocked read from a
// concurrent list_tasks would be a data race.
func (m *Manager) TaskParentRef(id string) string {
	m.mu.RLock()
	defer m.mu.RUnlock()
	if t, ok := m.tasks[id]; ok {
		return t.ParentRef
	}
	return ""
}

// SetTaskParentRef mirrors a persisted parent-task edge onto the live handle. The
// DB write must succeed first: callers only reach this after SetParentRef
// committed, so memory never claims a parent the row does not have.
func (m *Manager) SetTaskParentRef(id, parentRef string) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if t, ok := m.tasks[id]; ok {
		t.ParentRef = parentRef
	}
}

// ActiveTask returns the currently active task (or nil).
func (m *Manager) ActiveTask() *Task {
	m.mu.RLock()
	defer m.mu.RUnlock()
	if m.active == "" {
		return nil
	}
	return m.tasks[m.active]
}

// SetActive switches the active task. Returns false if the id is unknown.
func (m *Manager) SetActive(id string) bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	if _, ok := m.tasks[id]; !ok {
		return false
	}
	m.active = id
	return true
}

func (m *Manager) ResolveTask(id string) *Task {
	if id == "" || id == "active" {
		return m.ActiveTask()
	}
	t, _ := m.Task(id)
	return t
}

func (m *Manager) List() []*Task {
	m.mu.RLock()
	defer m.mu.RUnlock()
	out := make([]*Task, 0, len(m.tasks))
	for _, t := range m.tasks {
		out = append(out, t)
	}
	// 置顶任务优先，组内按置顶时间倒序；普通任务按 id 倒序。m.tasks 是 map，
	// 每次轮询都必须重排，id 则为同刻创建任务提供稳定且唯一的兜底顺序。
	sort.Slice(out, func(i, j int) bool {
		iState := out[i].lifecycleSnapshot()
		jState := out[j].lifecycleSnapshot()
		if (iState.PinnedAt > 0) != (jState.PinnedAt > 0) {
			return iState.PinnedAt > 0
		}
		if iState.PinnedAt != jState.PinnedAt {
			return iState.PinnedAt > jState.PinnedAt
		}
		ai, _ := strconv.ParseInt(out[i].ID, 10, 64)
		aj, _ := strconv.ParseInt(out[j].ID, 10, 64)
		return ai > aj
	})
	return out
}

// Notify signals that the asset/exploration graph changed (debounced consumer
// wakes the planner). Non-blocking.
func (t *Task) Notify() {
	select {
	case t.notify <- struct{}{}:
	default:
	}
}

// NotifyDone is Notify plus a hint: a worker just finished intentID and that is
// what triggered this wake-up. The planner reads the accumulated triggers next
// round so it can spell out which intent finished (+ its output). Events pile up
// (debounce) until the round drains them via drainTriggers.
func (t *Task) NotifyDone(intentID int64) {
	if intentID > 0 {
		t.trigMu.Lock()
		t.pendingTriggers = append(t.pendingTriggers, agent.TriggerEvent{Kind: "done", IntentID: intentID})
		t.trigMu.Unlock()
	}
	t.Notify()
}

// NotifyFinding records that a worker reported a finding on intentID (summary),
// then wakes the planner — so the round spells out which intent found what.
func (t *Task) NotifyFinding(intentID int64, summary string) {
	t.trigMu.Lock()
	t.pendingTriggers = append(t.pendingTriggers, agent.TriggerEvent{Kind: "finding", IntentID: intentID, Detail: summary})
	t.trigMu.Unlock()
	t.Notify()
}

// NotifyGoal records that one OR MORE goals were added in a single set_goals call —
// by the human via the main agent — then wakes the planner, so the next round spells
// out "人新增了 N 个目标：…" instead of the planner having to spot new open goals in
// the overview. One call → one trigger event (set_goals 的一次批量算一条，不逐条刷屏).
// The event survives an early-returning terminal round (drain happens after the gate),
// so a set_goals that revives a done task still surfaces it once the task is running.
func (t *Task) NotifyGoal(texts []string) {
	if len(texts) == 0 {
		return
	}
	t.trigMu.Lock()
	t.pendingTriggers = append(t.pendingTriggers, agent.TriggerEvent{Kind: "goal", Goals: texts})
	t.trigMu.Unlock()
	t.Notify()
}

// NotifyHint records that one OR MORE hints were added in a single add_hint call —
// by the human via the main agent, or by cross-task orchestration — then wakes the
// planner, so the next round is told "人新增了 N 条战略提示：…" and looks at them
// directly instead of having to spot the new hint folded into the graph overview.
// One call → one trigger event (a batched add_hint counts as one, not one per hint).
func (t *Task) NotifyHint(texts []string) {
	if len(texts) == 0 {
		return
	}
	t.trigMu.Lock()
	t.pendingTriggers = append(t.pendingTriggers, agent.TriggerEvent{Kind: "hint", Hints: texts})
	t.trigMu.Unlock()
	t.Notify()
}

// NotifyGoalDeleted records that the human deleted a goal (via 总览的目标管理), then
// wakes the planner so the next round spells out which goal was removed. The event
// survives an early-returning terminal round (drain happens after the gate).
func (t *Task) NotifyGoalDeleted(text string) {
	text = strings.TrimSpace(text)
	if text == "" {
		return
	}
	t.trigMu.Lock()
	t.pendingTriggers = append(t.pendingTriggers, agent.TriggerEvent{Kind: "goal_deleted", Detail: text})
	t.trigMu.Unlock()
	t.Notify()
}

// NotifyGoalEdited records that the human edited a goal (via 总览的目标管理), then wakes
// the planner so the next round spells out the old→new change. The event survives an
// early-returning terminal round (drain happens after the gate).
func (t *Task) NotifyGoalEdited(oldText, newText string) {
	oldText, newText = strings.TrimSpace(oldText), strings.TrimSpace(newText)
	if newText == "" {
		return
	}
	t.trigMu.Lock()
	t.pendingTriggers = append(t.pendingTriggers, agent.TriggerEvent{Kind: "goal_edited", OldGoal: oldText, NewGoal: newText})
	t.trigMu.Unlock()
	t.Notify()
}

// NotifyCancelled records that the human deleted intentID (reason = 删除原因), then
// wakes the planner so the next round spells out which intent was removed and why.
// summary is the intent's text captured before deletion — needed for hard delete,
// where the node is gone by the time the planner reads the trigger. Applies to both
// soft (state='deleted') and hard (physical cascade) delete.
func (t *Task) NotifyCancelled(intentID int64, summary, reason string) {
	if intentID > 0 {
		t.trigMu.Lock()
		t.pendingTriggers = append(t.pendingTriggers, agent.TriggerEvent{Kind: "cancelled", IntentID: intentID, Summary: summary, Detail: reason})
		t.trigMu.Unlock()
	}
	t.Notify()
}

// drainTriggers returns and clears the trigger events accumulated since the last round.
func (t *Task) drainTriggers() []agent.TriggerEvent {
	t.trigMu.Lock()
	defer t.trigMu.Unlock()
	ev := t.pendingTriggers
	t.pendingTriggers = nil
	return ev
}
