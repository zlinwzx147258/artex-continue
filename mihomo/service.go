package mihomo

import (
	"bufio"
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"time"

	"gopkg.in/yaml.v3"
)

const (
	secretByteLen      = 32
	logRingCapacity    = 500
	startReadyTimeout  = 10 * time.Second
	startPollInterval  = 100 * time.Millisecond
	stopWaitTimeout    = 5 * time.Second
	secretFileName     = "controller.secret"
	profileFileName    = "profile.yaml"
	runtimeFileName    = "runtime.yaml"
	workDirName        = "work"
	maxScannerLineSize = 256 * 1024
)

// Service manages the lifecycle, isolated storage, runtime YAML generation,
// secret authentication, and log capture of a local Mihomo sidecar process.
type Service struct {
	baseDir string
	secret  string

	opMu sync.Mutex // serializes Start / Stop / Restart / Reload
	mu   sync.RWMutex

	cfg            Config
	noProxy        string
	cmd            *exec.Cmd
	jobCloser      io.Closer
	waitDone       chan struct{}
	stopping       bool
	running        bool
	pid            int
	activeCtrlPort int
	binaryPath     string
	binarySource   string
	binaryVersion  string
	runtimeVersion string
	startedAt      time.Time
	lastError      string
	startCancel    context.CancelFunc

	logs *logRing
}

// NewService creates a Mihomo Service rooted at baseDir (which MUST live outside
// ARTEX's data/ workspace directory). It creates baseDir with 0700 permissions
// and loads or generates a 32-byte random hex controller secret in
// <baseDir>/controller.secret with 0600 permissions.
func NewService(baseDir string, cfg Config) (*Service, error) {
	baseDir = strings.TrimSpace(baseDir)
	if baseDir == "" {
		return nil, fmt.Errorf("mihomo baseDir is required")
	}
	absBase, err := filepath.Abs(baseDir)
	if err != nil {
		return nil, fmt.Errorf("resolve mihomo baseDir: %w", err)
	}
	if err := os.MkdirAll(absBase, 0700); err != nil {
		return nil, fmt.Errorf("create mihomo baseDir: %w", err)
	}
	if runtime.GOOS != "windows" {
		_ = os.Chmod(absBase, 0700)
	}

	cfg = NormalizeConfig(cfg)
	if err := ValidateConfig(cfg); err != nil {
		return nil, fmt.Errorf("invalid mihomo config: %w", err)
	}

	secret, err := loadOrCreateSecret(absBase)
	if err != nil {
		return nil, err
	}

	return &Service{
		baseDir: absBase,
		secret:  secret,
		cfg:     cfg,
		logs:    newLogRing(logRingCapacity, secret),
	}, nil
}

// BaseDir returns the isolated directory where Mihomo runtime files live.
func (s *Service) BaseDir() string {
	return s.baseDir
}

// ProfilePath returns `<baseDir>/profile.yaml`.
func (s *Service) ProfilePath() string {
	return filepath.Join(s.baseDir, profileFileName)
}

// RuntimeConfigPath returns `<baseDir>/runtime.yaml`.
func (s *Service) RuntimeConfigPath() string {
	return filepath.Join(s.baseDir, runtimeFileName)
}

// WorkDir returns `<baseDir>/work`.
func (s *Service) WorkDir() string {
	return filepath.Join(s.baseDir, workDirName)
}

// Config returns a normalized copy of the current service configuration.
func (s *Service) Config() Config {
	s.mu.RLock()
	cfg := s.cfg
	s.mu.RUnlock()
	return NormalizeConfig(cfg)
}

// UpdateConfig validates and updates the service configuration in memory.
// Call Reload or Restart to apply changes to a running Mihomo process.
func (s *Service) UpdateConfig(cfg Config) error {
	cfg = NormalizeConfig(cfg)
	if err := ValidateConfig(cfg); err != nil {
		return err
	}
	s.mu.Lock()
	s.cfg = cfg
	s.mu.Unlock()
	return nil
}

// SetNoProxy stores the NO_PROXY bypass string compiled into runtime.yaml rules.
func (s *Service) SetNoProxy(noProxy string) {
	s.mu.Lock()
	s.noProxy = strings.TrimSpace(noProxy)
	s.mu.Unlock()
}

// ReadProfile returns the saved user profile YAML from `<baseDir>/profile.yaml`.
// If the file does not exist yet, it returns "", nil.
func (s *Service) ReadProfile() (string, error) {
	b, err := os.ReadFile(s.ProfilePath())
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return "", nil
		}
		return "", fmt.Errorf("read mihomo profile: %w", err)
	}
	return string(b), nil
}

// WriteProfile validates and atomically persists user profile YAML to
// `<baseDir>/profile.yaml` with 0600 permissions.
func (s *Service) WriteProfile(profileYAML string) error {
	trimmed := strings.TrimSpace(profileYAML)
	if trimmed != "" {
		var doc map[string]any
		if err := yaml.Unmarshal([]byte(trimmed), &doc); err != nil {
			return fmt.Errorf("invalid profile yaml: %w", err)
		}
	}
	return writeFileAtomic0600(s.ProfilePath(), []byte(profileYAML))
}

// Client returns an authenticated External Controller API client bound to
// 127.0.0.1:<controller_port>. Callers never need direct access to the secret.
func (s *Service) Client() *Client {
	return NewClient(s.ControllerAddr(), s.secret)
}

// Running reports whether the managed Mihomo child process is currently alive and ready.
func (s *Service) Running() bool {
	s.mu.RLock()
	running := s.running
	s.mu.RUnlock()
	return running
}

// MixedProxyURL returns "http://127.0.0.1:<mixed_port>" when Mihomo is running, else "".
func (s *Service) MixedProxyURL() string {
	s.mu.RLock()
	running := s.running
	port := s.cfg.MixedPort
	s.mu.RUnlock()
	if !running || port <= 0 {
		return ""
	}
	return fmt.Sprintf("http://127.0.0.1:%d", port)
}

// ControllerAddr returns the loopback External Controller address ("127.0.0.1:<controller_port>").
func (s *Service) ControllerAddr() string {
	s.mu.RLock()
	port := s.activeCtrlPort
	if port == 0 {
		port = s.cfg.ControllerPort
	}
	s.mu.RUnlock()
	if port <= 0 {
		port = DefaultControllerPort
	}
	return fmt.Sprintf("127.0.0.1:%d", port)
}

// DNSAddr returns "127.0.0.1:<dns_port>" when Mihomo is running and DNSPort > 0, else "".
func (s *Service) DNSAddr() string {
	s.mu.RLock()
	running := s.running
	port := s.cfg.DNSPort
	s.mu.RUnlock()
	if !running || port <= 0 {
		return ""
	}
	return fmt.Sprintf("127.0.0.1:%d", port)
}

// RecentLogs returns up to limit most recent secret-redacted log entries in chronological order.
// When limit <= 0, all buffered entries (up to 500) are returned.
func (s *Service) RecentLogs(limit int) []LogEntry {
	return s.logs.Recent(limit)
}

// Status returns a snapshot of the service state without ever exposing secrets.
func (s *Service) Status(ctx context.Context) Status {
	s.mu.RLock()
	cfg := NormalizeConfig(s.cfg)
	running := s.running
	pid := s.pid
	binPath := s.binaryPath
	binSource := s.binarySource
	binVer := s.binaryVersion
	rtVer := s.runtimeVersion
	startedAt := s.startedAt
	lastErr := s.lastError
	ctrlPort := s.activeCtrlPort
	if ctrlPort == 0 {
		ctrlPort = cfg.ControllerPort
	}
	s.mu.RUnlock()

	if !running || binPath == "" {
		binPath, binSource = ResolveBinary(s.baseDir, cfg.BinaryPath)
	}
	binFound := binPath != ""

	var profileBytes int
	if info, err := os.Stat(s.ProfilePath()); err == nil && !info.IsDir() {
		profileBytes = int(info.Size())
	}

	st := Status{
		Enabled:        cfg.Enabled,
		Running:        running,
		BinaryPath:     binPath,
		BinarySource:   binSource,
		BinaryFound:    binFound,
		BinaryVersion:  binVer,
		RuntimeVersion: rtVer,
		MixedPort:      cfg.MixedPort,
		ControllerAddr: fmt.Sprintf("127.0.0.1:%d", ctrlPort),
		DNSPort:        cfg.DNSPort,
		Mode:           cfg.Mode,
		AllowLAN:       cfg.AllowLAN,
		TunEnabled:     cfg.TunEnabled,
		ConfigSource:   cfg.ConfigSource,
		ProfileBytes:   profileBytes,
		LastError:      lastErr,
	}

	if running {
		st.PID = pid
		st.MixedProxyURL = fmt.Sprintf("http://127.0.0.1:%d", cfg.MixedPort)
		if cfg.DNSPort > 0 {
			st.DNSAddr = fmt.Sprintf("127.0.0.1:%d", cfg.DNSPort)
		}
		if !startedAt.IsZero() {
			t := startedAt
			st.StartedAt = &t
			if secs := int64(time.Since(startedAt).Seconds()); secs >= 0 {
				st.UptimeSeconds = secs
			}
		}
		if st.RuntimeVersion == "" && ctx != nil {
			vctx, cancel := context.WithTimeout(ctx, 2*time.Second)
			if v, err := s.Client().Version(vctx); err == nil && v != "" {
				st.RuntimeVersion = v
				s.mu.Lock()
				if s.running {
					s.runtimeVersion = v
				}
				s.mu.Unlock()
			}
			cancel()
		}
	}

	return st
}

// ProbePorts verifies that all configured Mihomo loopback ports can be bound
// on 127.0.0.1 before spawning the child process. This catches both occupied
// ports and Windows Hyper-V / WinNAT dynamic port exclusion ranges early.
func ProbePorts(cfg Config) error {
	cfg = NormalizeConfig(cfg)
	if err := ValidateConfig(cfg); err != nil {
		return err
	}

	if err := probeTCPPort("mixed_port", "127.0.0.1", cfg.MixedPort); err != nil {
		return err
	}
	if err := probeTCPPort("controller_port", "127.0.0.1", cfg.ControllerPort); err != nil {
		return err
	}
	if cfg.DNSPort > 0 {
		if err := probeTCPPort("dns_port", "127.0.0.1", cfg.DNSPort); err != nil {
			return err
		}
		if err := probeUDPPort("dns_port", "127.0.0.1", cfg.DNSPort); err != nil {
			return err
		}
	}
	return nil
}

func probeTCPPort(label, host string, port int) error {
	addr := net.JoinHostPort(host, strconv.Itoa(port))
	ln, err := net.Listen("tcp", addr)
	if err != nil {
		return fmt.Errorf("mihomo %s %s is unavailable (port may be occupied or blocked by Windows Hyper-V excluded port range): %w", label, addr, err)
	}
	_ = ln.Close()
	return nil
}

func probeUDPPort(label, host string, port int) error {
	addr := net.JoinHostPort(host, strconv.Itoa(port))
	pc, err := net.ListenPacket("udp", addr)
	if err != nil {
		return fmt.Errorf("mihomo %s UDP %s is unavailable (port may be occupied or blocked by Windows Hyper-V excluded port range): %w", label, addr, err)
	}
	_ = pc.Close()
	return nil
}

// Start compiles runtime.yaml, probes loopback ports, resolves the Mihomo binary,
// launches the isolated subprocess, and waits up to 10s for GET /version readiness.
func (s *Service) Start(ctx context.Context) error {
	if ctx == nil {
		ctx = context.Background()
	}

	s.opMu.Lock()
	defer s.opMu.Unlock()

	s.mu.RLock()
	if s.running {
		s.mu.RUnlock()
		return nil
	}
	cfg := NormalizeConfig(s.cfg)
	noProxy := s.noProxy
	s.mu.RUnlock()

	fail := func(err error) error {
		s.setLastError(err.Error())
		s.logs.Add("service", "start failed: "+err.Error())
		return err
	}

	if err := ValidateConfig(cfg); err != nil {
		return fail(fmt.Errorf("invalid mihomo config: %w", err))
	}

	// Probe loopback ports before spawning to fail fast on conflicts or Hyper-V exclusions.
	if err := ProbePorts(cfg); err != nil {
		return fail(err)
	}

	binPath, binSource := ResolveBinary(s.baseDir, cfg.BinaryPath)
	if binPath == "" {
		return fail(fmt.Errorf("mihomo binary not found (configure binary_path or run one-click install)"))
	}

	binVer, _ := ProbeBinaryVersion(ctx, binPath)

	profileYAML, err := s.ReadProfile()
	if err != nil {
		return fail(err)
	}

	runtimeYAML, err := BuildRuntimeConfig(profileYAML, cfg, noProxy, s.secret)
	if err != nil {
		return fail(fmt.Errorf("compile runtime yaml: %w", err))
	}

	workDir := s.WorkDir()
	if err := os.MkdirAll(workDir, 0700); err != nil {
		return fail(fmt.Errorf("create mihomo work dir: %w", err))
	}
	runtimePath := s.RuntimeConfigPath()
	if err := writeFileAtomic0600(runtimePath, []byte(runtimeYAML)); err != nil {
		return fail(fmt.Errorf("write runtime yaml: %w", err))
	}

	cmd := exec.Command(binPath, "-d", workDir, "-f", runtimePath)
	cmd.Dir = workDir
	cmd.Env = minimalChildEnv()
	configureProcessGroup(cmd)

	stdoutPipe, err := cmd.StdoutPipe()
	if err != nil {
		return fail(fmt.Errorf("attach mihomo stdout pipe: %w", err))
	}
	stderrPipe, err := cmd.StderrPipe()
	if err != nil {
		return fail(fmt.Errorf("attach mihomo stderr pipe: %w", err))
	}

	if err := cmd.Start(); err != nil {
		return fail(fmt.Errorf("spawn mihomo process: %w", err))
	}

	jobCloser, jobErr := attachChildJob(cmd.Process)
	if jobErr != nil {
		s.logs.Add("service", fmt.Sprintf("warning: attach child process job object failed pid=%d: %v", cmd.Process.Pid, jobErr))
	}

	waitDone := make(chan struct{})
	var pipeWG sync.WaitGroup
	pipeWG.Add(2)
	go s.captureStream("stdout", stdoutPipe, &pipeWG)
	go s.captureStream("stderr", stderrPipe, &pipeWG)

	startCtx, cancelStart := context.WithTimeout(ctx, startReadyTimeout)
	defer cancelStart()

	s.mu.Lock()
	s.cmd = cmd
	s.jobCloser = jobCloser
	s.waitDone = waitDone
	s.stopping = false
	s.running = false
	s.pid = cmd.Process.Pid
	s.activeCtrlPort = cfg.ControllerPort
	s.binaryPath = binPath
	s.binarySource = binSource
	s.binaryVersion = binVer
	s.runtimeVersion = ""
	s.startCancel = cancelStart
	s.mu.Unlock()

	var exitErr error
	var exitErrMu sync.Mutex
	go func() {
		pipeWG.Wait()
		werr := cmd.Wait()
		exitErrMu.Lock()
		exitErr = werr
		exitErrMu.Unlock()
		s.onProcessExit(cmd, werr)
		close(waitDone)
	}()

	s.logs.Add("service", fmt.Sprintf("starting mihomo pid=%d mixed=127.0.0.1:%d controller=127.0.0.1:%d", cmd.Process.Pid, cfg.MixedPort, cfg.ControllerPort))

	client := NewClient(fmt.Sprintf("127.0.0.1:%d", cfg.ControllerPort), s.secret)
	rtVer, readyErr := s.waitForReady(startCtx, client, waitDone)

	s.mu.Lock()
	s.startCancel = nil
	s.mu.Unlock()

	if readyErr != nil {
		s.mu.Lock()
		s.stopping = true
		jc := s.jobCloser
		s.jobCloser = nil
		s.mu.Unlock()

		terminateManagedProcess(cmd.Process, jc, waitDone)
		select {
		case <-waitDone:
		case <-time.After(stopWaitTimeout):
		}

		exitErrMu.Lock()
		werr := exitErr
		exitErrMu.Unlock()

		excerpt := s.logs.RecentExcerpt("stderr", 8)
		stdoutExcerpt := s.logs.RecentExcerpt("stdout", 8)
		if excerpt == "" {
			excerpt = stdoutExcerpt
		}
		errMsg := formatReadyError(readyErr, werr, excerpt, stdoutExcerpt, workDir)
		return fail(errors.New(errMsg))
	}

	s.mu.Lock()
	if s.cmd == cmd {
		s.running = true
		s.runtimeVersion = rtVer
		s.startedAt = time.Now()
		s.lastError = ""
	}
	s.mu.Unlock()

	s.logs.Add("service", fmt.Sprintf("mihomo ready pid=%d version=%s", cmd.Process.Pid, rtVer))
	return nil
}

func (s *Service) waitForReady(ctx context.Context, client *Client, waitDone <-chan struct{}) (string, error) {
	ticker := time.NewTicker(startPollInterval)
	defer ticker.Stop()

	for {
		vctx, cancel := context.WithTimeout(ctx, 1*time.Second)
		ver, err := client.Version(vctx)
		cancel()
		if err == nil {
			return ver, nil
		}

		select {
		case <-waitDone:
			return "", fmt.Errorf("mihomo process exited prematurely")
		case <-ctx.Done():
			return "", fmt.Errorf("mihomo controller did not become ready within %s (last probe: %v)", startReadyTimeout, err)
		case <-ticker.C:
		}
	}
}

// Stop terminates the managed Mihomo process tree cleanly. It is idempotent and
// safe to invoke multiple times or during shutdown (e.g., Manager.Close).
func (s *Service) Stop() error {
	// Cancel any in-flight Start readiness wait immediately before acquiring opMu.
	s.mu.RLock()
	cancel := s.startCancel
	s.mu.RUnlock()
	if cancel != nil {
		cancel()
	}

	s.opMu.Lock()
	defer s.opMu.Unlock()

	s.mu.Lock()
	cmd := s.cmd
	waitDone := s.waitDone
	jc := s.jobCloser
	s.jobCloser = nil
	if cmd == nil {
		s.running = false
		s.pid = 0
		s.stopping = false
		s.mu.Unlock()
		if jc != nil {
			_ = jc.Close()
		}
		return nil
	}
	s.stopping = true
	pid := s.pid
	s.mu.Unlock()

	terminateManagedProcess(cmd.Process, jc, waitDone)

	if waitDone != nil {
		select {
		case <-waitDone:
		case <-time.After(stopWaitTimeout):
		}
	}

	s.mu.Lock()
	if s.cmd == cmd {
		s.cmd = nil
		s.jobCloser = nil
		s.waitDone = nil
		s.running = false
		s.pid = 0
		s.stopping = false
		s.runtimeVersion = ""
		s.startedAt = time.Time{}
		s.activeCtrlPort = 0
	}
	s.mu.Unlock()

	s.logs.Add("service", fmt.Sprintf("stopped mihomo pid=%d", pid))
	return nil
}

// Close stops the Mihomo process cleanly (alias for Stop).
func (s *Service) Close() error {
	return s.Stop()
}

// Restart stops any running Mihomo instance and starts a fresh one with current config.
func (s *Service) Restart(ctx context.Context) error {
	if err := s.Stop(); err != nil {
		return err
	}
	return s.Start(ctx)
}

// Reload recompiles runtime.yaml from current profile + config + noProxy + secret
// and hot-reloads Mihomo via PUT /configs?force=true. If ControllerPort changed,
// it performs a full Restart instead.
func (s *Service) Reload(ctx context.Context) error {
	if ctx == nil {
		ctx = context.Background()
	}

	s.mu.RLock()
	running := s.running
	cfg := NormalizeConfig(s.cfg)
	noProxy := s.noProxy
	activeCtrlPort := s.activeCtrlPort
	s.mu.RUnlock()

	if !running {
		return s.Start(ctx)
	}
	if activeCtrlPort != 0 && activeCtrlPort != cfg.ControllerPort {
		return s.Restart(ctx)
	}

	profileYAML, err := s.ReadProfile()
	if err != nil {
		return err
	}
	runtimeYAML, err := BuildRuntimeConfig(profileYAML, cfg, noProxy, s.secret)
	if err != nil {
		return fmt.Errorf("compile runtime yaml: %w", err)
	}
	runtimePath := s.RuntimeConfigPath()
	if err := writeFileAtomic0600(runtimePath, []byte(runtimeYAML)); err != nil {
		return fmt.Errorf("write runtime yaml: %w", err)
	}

	if err := s.Client().ReloadConfig(ctx, runtimePath); err != nil {
		return fmt.Errorf("reload mihomo config: %w", err)
	}
	s.logs.Add("service", "reloaded runtime configuration")
	return nil
}

func (s *Service) onProcessExit(cmd *exec.Cmd, waitErr error) {
	s.mu.Lock()
	if s.cmd != cmd {
		s.mu.Unlock()
		return
	}
	jc := s.jobCloser
	s.jobCloser = nil
	wasStopping := s.stopping
	wasRunning := s.running
	pid := s.pid
	s.running = false
	s.cmd = nil
	s.waitDone = nil
	s.pid = 0
	s.stopping = false
	s.runtimeVersion = ""
	s.startedAt = time.Time{}
	s.activeCtrlPort = 0

	if !wasStopping && wasRunning {
		if waitErr != nil {
			s.lastError = fmt.Sprintf("mihomo process exited unexpectedly: %v", waitErr)
		} else {
			s.lastError = "mihomo process exited unexpectedly"
		}
		s.logs.Add("service", fmt.Sprintf("mihomo pid=%d exited unexpectedly (%v)", pid, waitErr))
	}
	s.mu.Unlock()

	if jc != nil {
		_ = jc.Close()
	}
}

func terminateManagedProcess(proc *os.Process, jobCloser io.Closer, waitDone <-chan struct{}) {
	if jobCloser != nil {
		_ = jobCloser.Close()
	}
	if waitDone != nil {
		select {
		case <-waitDone:
			return
		default:
		}
		if jobCloser != nil {
			select {
			case <-waitDone:
				return
			case <-time.After(300 * time.Millisecond):
			}
		}
	}
	if proc != nil {
		killProcessTree(proc)
	}
}

func formatReadyError(readyErr, waitErr error, excerpt, stdoutExcerpt, workDir string) string {
	var errMsg string
	if waitErr != nil && excerpt != "" {
		errMsg = fmt.Sprintf("mihomo exited before becoming ready (%v): %s", waitErr, excerpt)
	} else if excerpt != "" {
		errMsg = fmt.Sprintf("%v: %s", readyErr, excerpt)
	} else if waitErr != nil {
		errMsg = fmt.Sprintf("mihomo exited before becoming ready: %v", waitErr)
	} else {
		errMsg = readyErr.Error()
	}
	if strings.Contains(strings.ToLower(excerpt), "can't find mmdb") ||
		strings.Contains(strings.ToLower(stdoutExcerpt), "can't find mmdb") {
		errMsg += "（缺少地理数据库 Country.mmdb，请确保网络可下载或手动将 Country.mmdb 放入 " + workDir + "）"
	}
	return errMsg
}

func (s *Service) setLastError(msg string) {
	if s.secret != "" {
		msg = strings.ReplaceAll(msg, s.secret, "[REDACTED]")
	}
	s.mu.Lock()
	s.lastError = msg
	s.mu.Unlock()
}

func (s *Service) captureStream(stream string, r io.Reader, wg *sync.WaitGroup) {
	defer wg.Done()
	sc := bufio.NewScanner(r)
	buf := make([]byte, 0, 16*1024)
	sc.Buffer(buf, maxScannerLineSize)
	for sc.Scan() {
		line := strings.TrimSpace(sc.Text())
		if line != "" {
			s.logs.Add(stream, line)
		}
	}
}

// minimalChildEnv builds a minimal OS environment for the Mihomo subprocess
// with NO proxy environment variables and NO ARTEX/controller secrets.
func minimalChildEnv() []string {
	var allowed []string
	if runtime.GOOS == "windows" {
		allowed = []string{
			"SystemRoot",
			"SYSTEMROOT",
			"WINDIR",
			"COMSPEC",
			"TEMP",
			"TMP",
			"PATHEXT",
			"USERPROFILE",
			"HOMEDRIVE",
			"HOMEPATH",
			"APPDATA",
			"LOCALAPPDATA",
			"PROCESSOR_ARCHITECTURE",
			"NUMBER_OF_PROCESSORS",
			"PATH",
			"Path",
		}
	} else {
		allowed = []string{
			"PATH",
			"HOME",
			"TMPDIR",
			"LANG",
			"LC_ALL",
			"TZ",
			"USER",
		}
	}

	seen := make(map[string]struct{}, len(allowed))
	env := make([]string, 0, len(allowed))
	for _, key := range allowed {
		upper := strings.ToUpper(key)
		if _, dup := seen[upper]; dup {
			continue
		}
		if val, ok := os.LookupEnv(key); ok {
			seen[upper] = struct{}{}
			env = append(env, key+"="+val)
		}
	}
	return env
}

func loadOrCreateSecret(baseDir string) (string, error) {
	secretPath := filepath.Join(baseDir, secretFileName)
	if data, err := os.ReadFile(secretPath); err == nil {
		s := strings.TrimSpace(string(data))
		if len(s) >= 32 && !strings.ContainsAny(s, "\r\n\x00") {
			if runtime.GOOS != "windows" {
				_ = os.Chmod(secretPath, 0600)
			}
			return s, nil
		}
	} else if !errors.Is(err, os.ErrNotExist) {
		return "", fmt.Errorf("read mihomo controller secret: %w", err)
	}

	raw := make([]byte, secretByteLen)
	if _, err := rand.Read(raw); err != nil {
		return "", fmt.Errorf("generate mihomo controller secret: %w", err)
	}
	secret := hex.EncodeToString(raw)
	if err := writeFileAtomic0600(secretPath, []byte(secret+"\n")); err != nil {
		return "", fmt.Errorf("persist mihomo controller secret: %w", err)
	}
	return secret, nil
}

func writeFileAtomic0600(dstPath string, data []byte) error {
	dir := filepath.Dir(dstPath)
	if err := os.MkdirAll(dir, 0700); err != nil {
		return fmt.Errorf("create parent dir: %w", err)
	}
	tmp, err := os.CreateTemp(dir, ".tmp-*")
	if err != nil {
		return fmt.Errorf("create temp file: %w", err)
	}
	tmpPath := tmp.Name()
	cleanup := true
	defer func() {
		if cleanup {
			_ = os.Remove(tmpPath)
		}
	}()

	if runtime.GOOS != "windows" {
		if err := tmp.Chmod(0600); err != nil {
			_ = tmp.Close()
			return fmt.Errorf("chmod temp file: %w", err)
		}
	}
	if _, err := tmp.Write(data); err != nil {
		_ = tmp.Close()
		return fmt.Errorf("write temp file: %w", err)
	}
	if err := tmp.Sync(); err != nil {
		_ = tmp.Close()
		return fmt.Errorf("sync temp file: %w", err)
	}
	if err := tmp.Close(); err != nil {
		return fmt.Errorf("close temp file: %w", err)
	}
	if err := os.Rename(tmpPath, dstPath); err != nil {
		return fmt.Errorf("rename temp file to %s: %w", dstPath, err)
	}
	cleanup = false
	if runtime.GOOS != "windows" {
		_ = os.Chmod(dstPath, 0600)
	}
	return nil
}

// logRing is a bounded thread-safe FIFO ring buffer that redacts the controller secret.
type logRing struct {
	mu      sync.Mutex
	entries []LogEntry
	cap     int
	next    int
	count   int
	secret  string
}

func newLogRing(capacity int, secret string) *logRing {
	if capacity <= 0 {
		capacity = logRingCapacity
	}
	return &logRing{
		entries: make([]LogEntry, capacity),
		cap:     capacity,
		secret:  secret,
	}
}

func (r *logRing) Add(stream, msg string) {
	if r.secret != "" {
		msg = strings.ReplaceAll(msg, r.secret, "[REDACTED]")
	}
	r.mu.Lock()
	r.entries[r.next] = LogEntry{
		Time:    time.Now(),
		Stream:  stream,
		Message: msg,
	}
	r.next = (r.next + 1) % r.cap
	if r.count < r.cap {
		r.count++
	}
	r.mu.Unlock()
}

func (r *logRing) Recent(limit int) []LogEntry {
	r.mu.Lock()
	defer r.mu.Unlock()

	if r.count == 0 {
		return []LogEntry{}
	}
	n := r.count
	if limit > 0 && limit < n {
		n = limit
	}

	out := make([]LogEntry, n)
	start := (r.next - n + r.cap) % r.cap
	for i := 0; i < n; i++ {
		out[i] = r.entries[(start+i)%r.cap]
	}
	return out
}

func (r *logRing) RecentExcerpt(stream string, maxLines int) string {
	all := r.Recent(0)
	lines := make([]string, 0, maxLines)
	for i := len(all) - 1; i >= 0 && len(lines) < maxLines; i-- {
		if all[i].Stream == stream {
			lines = append(lines, all[i].Message)
		}
	}
	if len(lines) == 0 {
		return ""
	}
	// Reverse back to chronological order.
	for i, j := 0, len(lines)-1; i < j; i, j = i+1, j-1 {
		lines[i], lines[j] = lines[j], lines[i]
	}
	return strings.Join(lines, " | ")
}
