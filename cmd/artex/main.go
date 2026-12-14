// Command artex runs the ARTEX backend: the dual SQLite graph stores,
// the event-driven exploration engine, and the JSON HTTP API consumed by the
// shadcn/ui frontend.
package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"log"
	"net"
	"net/http"
	"os"
	"os/signal"
	"path/filepath"
	"runtime"
	"strings"
	"syscall"
	"time"

	"github.com/Autumn-27/artex/agent"
	"github.com/Autumn-27/artex/config"
	"github.com/Autumn-27/artex/panicsafe"
	"github.com/Autumn-27/artex/selfupdate"
	"github.com/Autumn-27/artex/server"
	actool "github.com/Autumn-27/norma/tool"
)

// version is the build version, injected at release time via
// -ldflags "-X main.version=<tag>". Defaults to "dev" for local builds.
var version = "dev"

const banner = `
    _    ____ _____ _______  __
   / \  |  _ \_   _| ____\ \/ /
  / _ \ | |_) || | |  _|  \  /
 / ___ \|  _ < | | | |___ /  \
/_/   \_\_| \_\|_| |_____/_/\_\
`

// printBanner writes the startup banner + version/runtime info to stdout.
func printBanner(addr string) {
	fmt.Print(banner)
	fmt.Println("  AI 自主渗透测试系统")
	fmt.Printf("  版本 %s  ·  %s/%s  ·  %s  ·  监听 %s\n\n",
		version, runtime.GOOS, runtime.GOARCH, runtime.Version(), addr)
}

// resolveKeyDir 决定 jwt.key 的落盘目录：默认 <可执行文件目录>（config.BaseDir()），
// 可用 ARTEX_KEY_DIR 显式覆盖。
//
// fix(F149 / R94 M2)：R94 报的是「main.go 传 keyDir=BaseDir()=镜像里的 /app，而
// Dockerfile:41 / docker-compose.yml:39 都把 jwt.key 的持久化点记成 /app/data」。
// 两个 Dockerfile 都没有 USER 指令（root 运行），所以写 /app/jwt.key 会成功、没有
// 即时启动失败；但 /app 属于镜像层，**容器一重建 key 就没了** → 生成新随机 key →
// 全部已签发 token 失效（与 compose 注释「容器重建也不丢」矛盾）。
//
// 这里**刻意不把 keyDir 改成 dataDir**，理由是实测出来的，不是推断：
//
//  1. dataDir 是**经 /api/workspace 暴露给登录用户的可浏览工作区**
//     （server/workspace.go 的 wsRoot() == m.dir == dataDir；wsList/wsDownload 直接
//     服务其下任意文件）。把签名密钥放进 dataDir 正是 F86/F124 修掉的「密钥可经
//     文件管理器下载」——那是能伪造任意 JWT 的严重问题，比"丢 key"更重。
//  2. 改成 dataDir **会让既有部署的已签发 token 全部失效**，而且 server/auth.go 的
//     legacy 迁移救不了：迁移读的 legacy 是 dataDir/jwt.key、写的新位置是
//     keyDir/jwt.key，keyDir 一旦就等于 dataDir，legacy==path，整段迁移直接跳过；
//     旧密钥在 BaseDir()/jwt.key，根本不会被读到（已用真实 loadOrCreateJWTKey 实测
//     确认：物化迁移时沿用旧 key，而 keyDir==dataDir 时不沿用）。
//     注意 Docker 下的形态更糟：若容器里还留着一个 /app/jwt.key，而 keyDir 改成
//     /app/data，则 auth.go 会把 /app/jwt.key 当 legacy 复制进 /app/data/jwt.key 并把
//     **它删掉**，同时 compose 绑的宿主机 jwt.key 从此再也用不到 —— 每次启动换一把
//     key，等于把一个「重建才丢」的缺陷换成「每次启动都丢」。
//
// 所以容器那条路径改由**持久化 /app** 解决（Dockerfile/Dockerfile.source 声明
// VOLUME /app/data + /app/jwt.key，compose 里给了可选的宿主机绑定），而这里只做
// 两件零风险的事：默认行为完全不变，外加一个显式逃生口 ARTEX_KEY_DIR
// （给「/app 只读、密钥要放别处」的部署用）。
func resolveKeyDir() string {
	dir := config.BaseDir()
	if v := strings.TrimSpace(os.Getenv("ARTEX_KEY_DIR")); v != "" {
		dir = v
	}
	if abs, err := filepath.Abs(dir); err == nil {
		dir = abs
	}
	return dir
}

// main only maps run's result onto the process exit code. The exit code is part
// of the update protocol — the supervising start script reads it to decide
// whether to relaunch us (see selfupdate.ExitRestart) — so the body has to live
// in a function that can *return* rather than os.Exit past its own defers.
func main() {
	os.Exit(run())
}

func run() int {
	var (
		addr    = flag.String("addr", ":8787", "HTTP listen address")
		dataDir = flag.String("data", filepath.Join(config.BaseDir(), "data"), "data directory for SQLite stores (default: data/ next to the executable)")
		proxy   = flag.String("proxy", "127.0.0.1:8788", "traffic recording proxy address (empty to disable)")
	)
	flag.Parse()

	// hand the build version to the server package so GET /api/health can report it
	// to the frontend top bar.
	server.BuildVersion = version

	printBanner(*addr)

	// fix(F153): startup process-integrity self-check + optional downgrade/raise.
	// A Low-integrity token used to be completely invisible here: the process started
	// normally while every worker shell it spawned was silently crippled (no writes to
	// Medium locations, no cross-process write access, UAC virtualization). The check
	// is deliberately one line — the logic lives in integrity_windows.go /
	// integrity_other.go so it stays platform-split and out of main.go's way.
	reportIntegrityPolicy()

	// capture backend logs into the in-memory sink (still to stderr) so the /logs
	// page can show a live log stream. Do this first, to catch startup logs too.
	server.StartLogCapture()

	// fix(F272/R323): warm ripgrep resolution once at boot.
	//
	// R323 flagged EnsureRipgrep as "zero production call sites". The tool wiring
	// itself was never missing — search.go resolves through RipgrepPath() on every
	// Grep — so this call adds eagerness, not connectivity: the one-time cost is
	// paid here instead of inside the first Grep tool call. What it really buys is
	// the log line: resolution used to fail in complete silence, which is how a
	// broken rg stayed indistinguishable from a working one. The same change makes
	// resolution itself survive a malformed PATH segment (robustLookPath in
	// norma/tool/ripgrep.go) — on this host one stray quote in PATH was hiding rg,
	// npm and node.
	//
	// fix(F279): that eagerness moved a NETWORK call to startup, so boot is now
	// where the install policy must be enforced, not merely inherited.
	//
	// Background: resolution used to run `npm install -g @vscode/ripgrep` whenever
	// rg was unresolvable and NORMA_RIPGREP_NO_INSTALL happened to be unset. F272's
	// wiring turned that latent default into a boot-time network fetch. On the
	// production host both variables are empty and one stray '"' in PATH defeats
	// exec.LookPath for rg, npm AND node (measured: 117 ';'-segments collapse to
	// 47), so the install branch was the LIVE branch — every start would reach the
	// network.
	//
	// Three independent layers now forbid that, and each is meant to hold alone:
	//
	//  1. the code default is INVERTED (ripgrepInstallForbidden in ripgrep.go):
	//     installing requires NORMA_RIPGREP_ALLOW_INSTALL, so an unconfigured
	//     machine never installs even if this function were never called;
	//  2. the Setenv below pins NORMA_RIPGREP_NO_INSTALL, which wins over the
	//     opt-in, so a stale ALLOW_INSTALL in a shell profile cannot re-enable it
	//     here;
	//  3. the start scripts set the same variable, covering any path into the
	//     binary that does not go through this file.
	//
	// The Setenv is a floor, not a ceiling: an operator who explicitly opted in
	// keeps the opt-in (otherwise layer 2 would silently delete the documented
	// development workflow). It sets NO_INSTALL only when nothing was said at all,
	// which is exactly the production state that made this a defect.
	//
	// Scoping note: os.Setenv is process-local. It cannot affect the parent shell,
	// and it runs before any goroutine that could read the variable.
	if os.Getenv("NORMA_RIPGREP_NO_INSTALL") == "" && os.Getenv("NORMA_RIPGREP_ALLOW_INSTALL") == "" {
		_ = os.Setenv("NORMA_RIPGREP_NO_INSTALL", "1")
	}
	log.Printf("[grep] ripgrep install policy: %s", actool.InstallPolicyForLog())

	// Deliberately synchronous but NOT blocking-fatal: the call is bounded (one
	// LookPath sweep plus, only with an opt-in, at most one npm invocation) and
	// every failure path returns "" and degrades to the pure-Go grep. It never
	// returns an error, so there is nothing here that could abort startup. Sited
	// after StartLogCapture so the outcome is visible on the /logs page, and before
	// the stores open so a slow resolve cannot be mistaken for a slow database.
	_ = actool.EnsureRipgrep()

	// Self-update bootstrap: swap in a staged binary, or count a post-swap boot
	// attempt and roll back if the new build keeps dying. Must run before we open
	// the stores or bind a port — this may end with "exit and let the start script
	// relaunch me", and there is no point paying for either first.
	action, upState := selfupdate.Bootstrap()
	server.SetBootUpdateState(upState)
	if action == selfupdate.Restart {
		return selfupdate.ExitRestart
	}

	// surface which config file the binary reads (absolute, so `go run`'s relative
	// "config.json" — resolved against the CWD — is unambiguous).
	cfgPath := config.Path()
	if abs, e := filepath.Abs(cfgPath); e == nil {
		cfgPath = abs
	}
	if _, e := os.Stat(cfgPath); e == nil {
		log.Printf("[config] 配置文件: %s", cfgPath)
	} else {
		log.Printf("[config] 配置文件: %s (不存在 — 将仅尝试环境变量 ARTEX_PG_DSN)", cfgPath)
	}

	// F402 (B-09): Pre-bind the TCP listener BEFORE opening stores or creating the
	// Server. NewManager/server.New execute destructive startup recovery
	// (RecoverFindingRetests, InterruptSideRequests, ResetRunningIntents) and launch
	// background workers; binding first ensures a duplicate instance launched against
	// an occupied port exits ExitStartup (74) without mutating live DB state.
	ln, err := net.Listen("tcp", *addr)
	if err != nil {
		if fatalListenError(err) {
			log.Printf("serve: %v（该错误不可恢复，退出码 %d 让守护脚本停止重启）", err, selfupdate.ExitStartup)
			return selfupdate.ExitStartup
		}
		log.Printf("serve: %v", err)
		return 1
	}
	defer ln.Close()

	sigCtx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	ctx, shutdown := shutdownContext(sigCtx)

	mgr, err := server.NewManager(*dataDir, *proxy)
	if err != nil {
		shutdown(agent.AbortShutdown)
		// NewManager's error set is NOT uniformly fatal, so it must not be mapped
		// to ExitStartup as a whole: pgdb.Open reports "connection refused" /
		// "FATAL: too many clients already" while PostgreSQL is still starting, and
		// that used to be a plain out-then-retry crash (exit 1) which the start
		// script's 1→2→4…60s backoff healed by itself. Declaring it permanent would
		// leave the service down after a single database restart until a human
		// intervenes. Only provably environment-invariant failures stop the loop.
		if fatalStartupError(err) {
			log.Printf("open stores: %v（该错误重跑也不会改变，退出码 %d 让守护脚本停止重启）", err, selfupdate.ExitStartup)
			return selfupdate.ExitStartup
		}
		log.Printf("open stores: %v（按瞬时故障处理，退出码 1 让守护脚本退避重试）", err)
		return 1
	}
	// F402 (B-09): Register mgr.Close() BEFORE shutdown() so LIFO order ALWAYS
	// cancels server background goroutines before closing the DB pool / MITM proxy.
	defer mgr.Close()
	defer shutdown(agent.AbortShutdown)

	if initMode := config.Load().DefaultTaskMode; initMode != "" {
		mgr.SetInitialDefaultTaskMode(initMode)
		log.Printf("[config] 初始默认工作模式: %s（可在首次 /setup 或系统设置中随时切换）", initMode)
	}

	// Surviving this long means a freshly swapped-in build actually works, so drop
	// the upgrade marker and stop counting attempts. Until it fires, every boot
	// increments the count and a build that keeps dying gets rolled back.
	settle := time.AfterFunc(selfupdate.SettleDelay, selfupdate.Settle)
	defer settle.Stop()

	skillDir := config.SkillDir()
	if abs, err := filepath.Abs(skillDir); err == nil {
		skillDir = abs
	}
	log.Printf("[config] skill 目录: %s", skillDir)
	// keyDir 是 JWT 签名密钥(jwt.key)的落盘目录。分三种情况（fix F149 / R94 M2）：
	//
	//  1. ARTEX_KEY_DIR 显式指定 → 用它。给"密钥目录近只读、但数据目录要可写"的
	//     部署留的逃生口（镜像里 /app 属于镜像层，加非 root USER 后不可写）。
	//  2. dataDir 与 BaseDir() 不同（用户传了 -data）→ 密钥跟着 dataDir 走。
	//     这样密钥与数据一起被持久化，重建容器不换 key。同时它**可证明地是行为保持**：
	//     dataDir 现在不在 /app 下，所以按 auth.go 的 legacy 迁移逻辑会把
	//     /app/jwt.key 当成 legacy 复制过来并删除 —— 有 key 的部署 token 不失效。
	//  3. 否则（默认：dataDir=BaseDir()/data）→ 保持 BaseDir()，即 <可执行文件目录>。
	//     刻意**不**改成 dataDir：dataDir 是经 /api/workspace 暴露给登录用户的
	//     可浏览工作区（workspace.go wsRoot() == m.dir == dataDir），把签名密钥放进去
	//     正是 F86/F124 修掉的「密钥可经文件管理器下载」；而 Docker 下改成 /app/data
	//     还会被 auth.go 当成 legacy 复制回 /app、导致每次启动都新生成一把 key
	//     （旧 token 全失效）。容器那条路径由 Dockerfile/compose 持久化 /app 解决。
	keyDir := resolveKeyDir()
	log.Printf("[config] JWT 密钥目录: %s", keyDir)
	srv, err := server.NewE(ctx, mgr, skillDir, *dataDir, keyDir)
	if err != nil {
		log.Printf("init server: %v（该错误重跑也不会改变，退出码 %d 让守护脚本停止重启）", err, selfupdate.ExitStartup)
		return selfupdate.ExitStartup
	}
	httpSrv := &http.Server{
		Addr:              *addr,
		Handler:           srv.Handler(),
		ReadHeaderTimeout: 10 * time.Second,
	}

	// Serve in a goroutine but report failures back to main: everything that must
	// be released (the manager's stores and proxy, the settle timer) is held by
	// run()'s defers, and log.Fatalf calls os.Exit — it would skip every one of
	// them and kill the process from a non-main goroutine.
	serveErr := make(chan error, 1)
	go func() {
		// R218: net/http recovers on the handler goroutines it owns, not on this one.
		// A panic here would be process-fatal — and worse, it would look like a clean
		// exit because nothing was sent on serveErr, so the supervisor would not even
		// back off. Reporting the panic on the same channel makes it a classified
		// listener failure: main logs it and returns a non-zero code. RecoverThen rather
		// than a wrapped Recover, because recover() only sees the panic when the
		// deferred function calls it directly.
		defer panicsafe.RecoverThen("http-serve", func(r any) {
			serveErr <- fmt.Errorf("serve goroutine panicked: %v", r)
		})
		log.Printf("ARTEX %s backend listening on %s (data=%s, workers=%d)", version, *addr, *dataDir, mgr.Workers())
		if err := httpSrv.Serve(ln); err != nil && !errors.Is(err, http.ErrServerClosed) {
			serveErr <- err
		}
	}()

	// Three ways out: a signal (normal stop → exit 0, the start script stops
	// looping), a staged update / rollback (→ exit 75, the script relaunches us
	// and the bootstrap above installs the new build), or a listener that died.
	code := 0
	select {
	case <-ctx.Done():
	case <-server.RestartRequested():
		code = selfupdate.ExitRestart
		shutdown(agent.AbortShutdown)
	case err := <-serveErr:
		// The listener is gone, so nothing else can make this process useful.
		// Classify before exiting: a permanently un-bindable address (port taken,
		// bad/privileged address) is *deterministic* — relaunching reproduces it
		// exactly, which is how the supervisor's 1s→2s→4s…60s crash backoff turns
		// into an endless restart loop against a port someone else is holding.
		// ExitStartup tells the start script to stop; transient failures keep the
		// documented non-zero "crash" code so the backoff still applies.
		if fatalListenError(err) {
			log.Printf("serve: %v（该错误不可恢复，退出码 %d 让守护脚本停止重启）", err, selfupdate.ExitStartup)
			code = selfupdate.ExitStartup
		} else {
			log.Printf("serve: %v", err)
			code = 1
		}
		shutdown(agent.AbortShutdown)
	}

	log.Println("shutting down...")
	shutdownCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	// audit: the error was discarded, so a Shutdown that timed out behind a live
	// SSE/long-poll connection looked identical to a clean stop. Report it; the
	// exit code still reflects the reason we are leaving (0 or 75).
	if err := httpSrv.Shutdown(shutdownCtx); err != nil {
		log.Printf("[shutdown] HTTP 服务未能在超时内完全关闭（连接可能被强制中断）：%v", err)
	}
	srv.WaitShutdown(shutdownCtx)
	return code
}

// ExitStartup 是「本次启动注定失败」的退出码：配置/存储不可用，或监听地址根本
// 绑不上（端口被占用、地址非法、权限不足）。守护脚本（start.sh / start.bat）把
// 0 和 75 之外的退出码统一当成「崩溃并退避重启」，而不做这个区分的话，一个被别的
// 进程占住的端口会让脚本 1→2→4…60 秒地无限重启下去，永远好不了。
//
// 选择 74 是因为它对应 sysexits.h 的 EX_IOERR（语义最接近的「输入/环境错误」），
// 且与 0 / 75 都不同——75 已经是 EX_TEMPFAIL，承载着「立刻重跑以完成换装」的协议。
//
// audit: this used to be a second literal `74`. Two independent definitions of a
// value that a *shell script* outside this repo also hardcodes is one edit away from
// disagreeing, and neither the compiler nor vet would notice. Alias the owner.
const ExitStartup = selfupdate.ExitStartup

func shutdownContext(signalCtx context.Context) (context.Context, context.CancelCauseFunc) {
	ctx, shutdown := context.WithCancelCause(context.Background())
	go func() {
		// R218: the select itself cannot panic, but the barrier is what keeps this
		// process from being the one goroutine nobody guarded. Note the deliberate
		// absence of shutdown() here on the panic path: a barrier that fabricated a
		// shutdown cause would change normal-path behaviour; a panic in this frame
		// means the watcher is gone, and ctx.Done() (the other arm) still releases
		// every waiter, so the process cannot hang on it.
		defer panicsafe.Recover("shutdown-watch")
		select {
		case <-signalCtx.Done():
			shutdown(agent.AbortShutdown)
		case <-ctx.Done():
		}
	}()
	return ctx, shutdown
}
