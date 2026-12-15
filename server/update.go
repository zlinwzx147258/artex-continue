package server

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"net/http"
	"runtime"
	"sync"
	"time"

	"github.com/Autumn-27/artex/panicsafe"
	"github.com/Autumn-27/artex/selfupdate"
)

// 页面一键更新的 HTTP 面。真正的下载/校验/换装逻辑全在 selfupdate 包里，
// 这里只负责鉴权边界、并发互斥、进度广播，以及把"该退出了"告诉 main。
//
// 重启不由本进程完成：暂存好新版本后进程以 selfupdate.ExitRestart 退出，
// 由守护脚本（start.sh / start.bat，Docker 下是 ENTRYPOINT）重新拉起。

// restartCh 在升级就绪或回滚完成后关闭，main 收到后以 ExitRestart 退出。
var (
	restartOnce sync.Once
	restartCh   = make(chan struct{})
)

// RestartRequested 返回一个在"请退出并让守护进程重新拉起我"时关闭的 channel。
func RestartRequested() <-chan struct{} { return restartCh }

func requestRestart() { restartOnce.Do(func() { close(restartCh) }) }

// bootState 是本次启动时 selfupdate.Bootstrap 的结论（升级成功 / 刚回滚 /
// 暂存件被丢弃），由 main 注入，供 /api/update/check 如实告诉前端上一次升级的下场。
var (
	bootStateMu sync.Mutex
	bootState   selfupdate.State
)

// SetBootUpdateState 由 main 在启动时调用一次。
func SetBootUpdateState(st selfupdate.State) {
	bootStateMu.Lock()
	defer bootStateMu.Unlock()
	bootState = st
}

func bootUpdateState() selfupdate.State {
	bootStateMu.Lock()
	defer bootStateMu.Unlock()
	return bootState
}

// releaseCache 缓存 GitHub 的最新版本查询结果。
//
// 顶栏的"有新版本"提示会在每次整页加载时查一次，而未认证的 GitHub API 是
// 每 IP 每小时 60 次——不缓存的话，多开几个标签页或刷几次页面就把配额耗光了，
// 之后真想更新时反而查不动。用户显式点"检查更新"时可以 force 绕过缓存。
type releaseCache struct {
	mu  sync.Mutex
	rel *selfupdate.Release
	err error
	at  time.Time
	// inflight 非 nil 表示已经有一次查询在路上（channel 在结果写回缓存后才关闭）。
	// 旧实现把整个 fetch 都放在锁内做，而 releaseCache 是全局单例：/api/update/check
	// 与 /api/update/apply 共用这把锁，GitHub 一慢，apply 就得先排队等满 20s 超时，
	// 然后自己再回源一次。改成 in-flight 合并后，锁只用来登记/读取状态。
	inflight chan struct{}
	// fetch 是取数函数，仅为测试留的注入点；为 nil 时走真正的 GitHub 查询。
	fetch func(context.Context, *http.Client) (*selfupdate.Release, error)
}

const (
	releaseTTL = 30 * time.Minute
	// 失败结果也缓存一小会儿，否则 GitHub 不可达时每次页面加载都要干等一次超时；
	// 但 TTL 要短，网络恢复后很快就能自己好。
	releaseErrTTL = 2 * time.Minute
	// 查询用的超时。NewClient 的 30 分钟超时是给下载整包用的，查版本不能等那么久。
	releaseTimeout = 20 * time.Second
)

var relCache = &releaseCache{}

// get 返回最新 Release，命中缓存则不访问网络。
//
// 回源时不再把网络请求放在锁内：锁里只登记一个 in-flight 标记并读出缓存状态，
// 锁外发请求（最长 20s），同刻到达的其它请求（包括 force 的）等这一个结果即可。
// 这既保住了"并发查询只打一次 GitHub"的初衷，又不会让 /api/update/apply 排在
// 一次慢查询后面白等 20s，也挡住了连点 force 造成的 N×20s 串行回源与限流。
func (c *releaseCache) get(ctx context.Context, client *http.Client, force bool) (*selfupdate.Release, error) {
	// wait 非 nil 表示本次请求搭了别人的车；mine 为我们自己发的这一次。
	var wait chan struct{}
	var mine bool
	for {
		c.mu.Lock()
		// force 只用于"缓存过期"这一判断：已经有人在查询时，复用它的结果比再打一次
		// GitHub 更快也更省配额，而用户要的实时性已经由那次查询满足了。
		if c.inflight == nil {
			ttl := releaseTTL
			if c.err != nil {
				ttl = releaseErrTTL
			}
			if !force && !c.at.IsZero() && time.Since(c.at) < ttl {
				rel, err := c.rel, c.err
				c.mu.Unlock()
				return rel, err
			}
			c.inflight = make(chan struct{})
			mine = true
		} else {
			wait = c.inflight
		}
		c.mu.Unlock()
		if mine {
			break
		}

		// 等待者用自己的 ctx，绝不无限期挂在别人的请求上。
		select {
		case <-wait:
			c.mu.Lock()
			rel, err := c.rel, c.err
			hasData := !c.at.IsZero()
			c.mu.Unlock()
			if hasData {
				return rel, err
			}
			// 发请求的那一方被取消了、什么都没写回，自己接手发一次。
			continue
		case <-ctx.Done():
			// 等待者被取消：把上一次的好结果和"已取消"一起返回，与本函数自己发起
			// 请求时被取消的行为保持一致。绝对不能返回 c.err——那会把"上一次查询
			// 失败"这种陈旧错误当成当前结果报给访客。注意不要在这里读 c.rel，
			// 否则可能与正在写缓存的所有者产生数据竞争（它会在释放锁之前从锁内
			// 写入，随后才关闭 channel）。
			c.mu.Lock()
			rel := c.rel
			c.mu.Unlock()
			return rel, ctx.Err()
		}
	}

	// 这里是唯一的 in-flight 所有者。即使 fetch 里 panic（net/http 只会 recover 掉
	// 这个连接），也必须清掉标记并唤醒等待者，否则后续所有查询都会永远等在一个不会
	// 关闭的 channel 上——一个 panic 就把更新接口整个卡死。
	released := false
	defer func() {
		if released {
			return
		}
		c.mu.Lock()
		ch := c.inflight
		c.inflight = nil
		c.mu.Unlock()
		if ch != nil {
			close(ch)
		}
	}()

	fetch := c.fetch
	if fetch == nil {
		fetch = selfupdate.FetchLatest
	}
	fctx, cancel := context.WithTimeout(ctx, releaseTimeout)
	rel, err := fetch(fctx, client)
	cancel()

	// 请求被取消（用户关了标签页）不代表 GitHub 有问题，别把它写进缓存，
	// 否则下一个访客会拿到一条莫名其妙的"已取消"错误。
	callerCanceled := err != nil && ctx.Err() != nil && errors.Is(ctx.Err(), context.Canceled)

	c.mu.Lock()
	if !callerCanceled {
		c.rel, c.err, c.at = rel, err, time.Now()
	}
	ch := c.inflight
	c.inflight = nil
	released = true
	// 取消路径返回上一次的好结果，这里在锁内取值，避免和别的 goroutine 写缓存竞争。
	cachedRel := c.rel
	c.mu.Unlock()
	close(ch) // 唤醒等待者；它们按 c.at 判断有没有拿到结果

	if callerCanceled {
		return cachedRel, err
	}
	return rel, err
}

// updateProgress 是推给前端的一条进度。
type updateProgress struct {
	Phase   selfupdate.Phase `json:"phase"`
	Percent int              `json:"percent"` // 仅下载阶段有意义；其余为 -1
	Message string           `json:"message"`
	Version string           `json:"version,omitempty"`
	Error   string           `json:"error,omitempty"`
}

// updateHub 持有一次升级的进度并广播给 SSE 订阅者。
//
// running 同时充当互斥：更新或回滚期间再次触发两者中的任何一个都直接 409，
// 避免两个 goroutine 同时去动同一个二进制（两个更新会抢 artex.new，两个回滚
// 会抢 artex/artex.old）。
type updateHub struct {
	mu      sync.Mutex
	running bool
	cur     updateProgress
	subs    map[chan updateProgress]struct{}
}

var updHub = &updateHub{
	cur:  updateProgress{Phase: selfupdate.PhaseIdle, Percent: -1},
	subs: map[chan updateProgress]struct{}{},
}

// begin 以 CAS 语义抢占升级/回滚权限，已在进行中则返回 false。
func (h *updateHub) begin() bool {
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.running {
		return false
	}
	h.running = true
	h.cur = updateProgress{Phase: selfupdate.PhaseDownload, Percent: 0, Message: "准备中…", Version: h.cur.Version}
	h.fanout(h.cur)
	return true
}

// finish 结束一次更新/回滚，广播最终状态并释放 running。
//
// 由调用方给出最终状态（暂存成功 / 失败 / 回滚完成），而不是像原来那样把非 nil
// 的 error 一律当作"下载失败"——那会把启动阶段（同步段）的 4xx 也报成下载失败。
func (h *updateHub) finish(ph selfupdate.Phase, pct int, msg string) {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.running = false
	h.cur = updateProgress{Phase: ph, Percent: pct, Message: msg, Version: h.cur.Version}
	h.fanout(h.cur)
}

func (h *updateHub) publish(ph selfupdate.Phase, pct int, msg string) {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.cur = updateProgress{Phase: ph, Percent: pct, Message: msg, Version: h.cur.Version}
	h.fanout(h.cur)
}

// fanout 必须在持有 h.mu 时调用。订阅者 channel 是有缓冲的，满了就丢——
// 进度是可丢弃的瞬时信息，绝不能让一个卡住的 SSE 连接阻塞升级本身。
func (h *updateHub) fanout(p updateProgress) {
	for ch := range h.subs {
		select {
		case ch <- p:
		default:
		}
	}
}

func (h *updateHub) snapshot() (updateProgress, bool) {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.cur, h.running
}

func (h *updateHub) subscribe() (<-chan updateProgress, func()) {
	ch := make(chan updateProgress, 64)
	h.mu.Lock()
	h.subs[ch] = struct{}{}
	h.mu.Unlock()
	var once sync.Once
	return ch, func() {
		once.Do(func() {
			h.mu.Lock()
			delete(h.subs, ch)
			// Close under the same lock fanout sends under (mirrors logsink.add/subscribe):
			// closing after Unlock() can interleave with an in-flight send and panic with
			// "send on closed channel" — the non-blocking select only guards a full buffer,
			// not a closed channel.
			close(ch)
			h.mu.Unlock()
		})
	}
}

// updateCheck 查询 GitHub 上的最新正式版并与当前版本比较。
//
// 前端也会直连 api.github.com（GitHub 的 CORS 是 *），但**以本接口为准**：
// 下载是后端做的，只有后端能访问 GitHub 才谈得上更新。浏览器能连、服务器连不上
// 的情况很常见（服务器在内网、或代理只配在浏览器上），那时点更新必然失败，
// 不如在检查这一步就如实报错。
func (s *Server) updateCheck(w http.ResponseWriter, r *http.Request) {
	current := BuildVersion
	mode := "binary"
	if selfupdate.InDocker() {
		mode = "docker"
	}
	boot := bootUpdateState()
	out := map[string]any{
		"current":     current,
		"mode":        mode,
		"os":          runtime.GOOS,
		"arch":        runtime.GOARCH,
		"has_backup":  selfupdate.HasBackup(),
		"repo":        selfupdate.Repo,
		"boot_notice": boot.Detail,
		"rolled_back": boot.RolledBack,
	}

	// 顶栏提示走缓存（默认）；用户点"检查更新"时带 force=1 强制回源。
	force := r.URL.Query().Get("force") != ""
	updateProxy, _ := s.m.EffectiveSelfUpdateProxy()
	client := selfupdate.NewClient(updateProxy)
	defer selfupdate.CloseIdleConnections(client) // 短命 client：确定性回收空闲连接
	rel, err := relCache.get(r.Context(), client, force)
	if err != nil {
		out["error"] = err.Error()
		writeJSON(w, 200, out)
		return
	}

	latest := rel.TagName
	out["latest"] = latest
	out["notes"] = rel.Body
	out["html_url"] = rel.HTMLURL
	if !rel.PublishedAt.IsZero() {
		out["published_at"] = rel.PublishedAt.Format(time.RFC3339)
	}

	asset := selfupdate.AssetName(latest, runtime.GOOS, runtime.GOARCH)
	out["asset"] = asset
	if a, ok := rel.FindAsset(asset); ok {
		out["asset_available"] = true
		out["size"] = a.Size
	} else {
		out["asset_available"] = false
	}

	cmp, comparable := selfupdate.CompareVersions(current, latest)
	out["comparable"] = comparable
	out["has_update"] = comparable && cmp < 0
	if !comparable {
		// 开发构建（dev / git describe 带后缀）没有可比较的版本号。放行只会
		// 用正式版覆盖掉本地正在调试的二进制，所以直接不给更新。
		out["reason"] = fmt.Sprintf("当前版本 %q 不是正式发布版本，已禁用一键更新", current)
	}
	writeJSON(w, 200, out)
}

// updateApply 下载并暂存新版本，完成后让进程退出交给守护脚本重启。
//
// 立刻返回 202，实际工作在后台 goroutine 上跑：整包下载可能要几分钟，
// 挂在请求上会被反代超时掐断。进度走 /api/update/stream。
func (s *Server) updateApply(w http.ResponseWriter, r *http.Request) {
	current := BuildVersion

	// 一个更新/回滚在途时，其状态写入缓冲区；提交时再决定是"暂存成功"还是"失败"，
	// 而不是像原来那样先按成功广播 staged。
	phase := selfupdate.PhaseStaged
	percent := 100
	message := "新版本已就绪，正在重启…"
	finish := func() { updHub.finish(phase, percent, message) }

	const busy = "已有一个更新正在进行中"
	if !updHub.begin() {
		writeErr(w, 409, busy)
		return
	}
	// 从这里开始，任何返回路径都必须释放 running 标记，否则后续更新/回滚会被
	// 永久挡在 409 上。
	defer func() {
		if finish != nil {
			finish()
		}
	}()

	// 走缓存：确保装上的就是用户在界面上看到并确认的那个版本。
	updateProxy, _ := s.m.EffectiveSelfUpdateProxy()
	client := selfupdate.NewClient(updateProxy)
	defer selfupdate.CloseIdleConnections(client) // 短命 client：确定性回收空闲连接
	rel, err := relCache.get(r.Context(), client, false)
	if err != nil {
		phase, percent, message = selfupdate.PhaseFailed, -1, "更新失败"
		writeErr(w, 502, err.Error())
		return
	}
	cmp, comparable := selfupdate.CompareVersions(current, rel.TagName)
	if !comparable {
		// fix: 这两条是"用户点了更新、但服务端按规则拒绝"（版本不可比 / 已是最新），
		// 不是更新失败。原来它们也把最终态写成 PhaseFailed，defer 一广播，
		// update-card.tsx 的 `phase === "failed"` 分支就会 close 流并
		// toast.error("更新失败：" + (p.error || p.message))，把误导性的"更新失败：更新失败"
		// 盖在真正的 4xx 原因上（真正的 toast 由 api.applyUpdate() 的 catch 出）。
		// 改为 idle + 真实原因，让 SSE 状态与"什么都没开始"一致。
		phase, percent, message = selfupdate.PhaseIdle, -1,
			fmt.Sprintf("未执行更新：当前版本 %q 不是正式发布版本", current)
		writeErr(w, 400, fmt.Sprintf("当前版本 %q 不是正式发布版本，已禁用一键更新", current))
		return
	}
	if cmp >= 0 {
		// fix: 同上——"已是最新"是正常拒绝，不能报成更新失败。
		phase, percent, message = selfupdate.PhaseIdle, -1,
			fmt.Sprintf("未执行更新：当前已是最新版本 %s", current)
		writeErr(w, 400, fmt.Sprintf("当前已是最新版本 %s", current))
		return
	}

	// 同步段到此结束。接力棒交给后台 goroutine：它负责清 running 并广播最终结果，
	// 所以上面的 defer 到这里必须失效，否则会重复广播。
	finish = nil
	updHub.publish(selfupdate.PhaseDownload, 0, "准备中…")

	go func() {
		// R218: this goroutine owns updHub's `running` flag (the handler handed it over
		// with `finish = nil`), so a panic must not only be logged — it must also clear
		// that flag. Otherwise the hub stays "running" forever and every later update
		// click is rejected 409 busy until the process restarts, i.e. the panic would
		// silently disable the self-update path. Settling state here is why the barrier
		// returns the panic value instead of only logging it — and why it must be
		// RecoverThen (a `recover()` called from inside a helper returns nil; only a
		// DIRECT call in the deferred function sees the panic).
		defer panicsafe.RecoverThen("update-stage", func(any) {
			updHub.finish(selfupdate.PhaseFailed, -1, "更新失败")
		})
		// 刻意用 s.ctx 而不是请求的 ctx：HTTP 响应一返回请求就结束了，
		// 挂在它上面下载会立刻被取消。
		err := selfupdate.Stage(s.ctx, client, rel, current, func(ph selfupdate.Phase, pct int, msg string) {
			updHub.publish(ph, pct, msg)
		})
		if err != nil {
			updHub.finish(selfupdate.PhaseFailed, -1, "更新失败")
			log.Printf("[update] 更新失败：%v", err)
			return
		}
		updHub.finish(selfupdate.PhaseStaged, 100, "新版本已就绪，正在重启…")
		log.Printf("[update] %s → %s 已暂存，即将退出以完成换装", current, rel.TagName)
		// 留一点时间把最后一条进度推给前端，再触发退出。
		time.Sleep(1500 * time.Millisecond)
		requestRestart()
	}()

	writeJSON(w, 202, map[string]any{"ok": true, "target": rel.TagName})
}

// updateRollback 主动退回上一版本（换装前备份的 artex.old）。
//
// 回滚和更新共用 updateHub 的 running 标记：这里必须先 CAS 置位再动手。原来只用
// snapshot() 读一次 running 就直接换装，且回滚期间从不置位，于是两个并发回滚（或
// 回滚与更新并发）都会通过检查，各自去 rename 同一个 artex/artex.old ——一边把
// Current 挪成 .swap、另一边把 Old 挪成 Current，最后磁盘上可能连一个可执行文件
// 都不剩。置位之后，重复触发会拿到 409 而不是互相踩。
func (s *Server) updateRollback(w http.ResponseWriter, r *http.Request) {
	const busy = "已有更新或回滚正在进行中"
	if !updHub.begin() {
		writeErr(w, 409, busy)
		return
	}
	// 两条失败路径都要显式释放：回滚失败后进程继续跑旧版，用户还得能再点一次。
	released := false
	defer func() {
		if !released {
			updHub.finish(selfupdate.PhaseFailed, -1, "回滚失败")
		}
	}()

	if err := selfupdate.Rollback(); err != nil {
		writeErr(w, 400, err.Error())
		return
	}
	log.Printf("[update] 已手动回滚到上一版本，即将退出以完成切换")
	updHub.finish(selfupdate.PhaseIdle, -1, "已回滚到上一版本，正在重启…")
	released = true
	writeJSON(w, 202, map[string]any{"ok": true})
	panicsafe.Go("update-restart", func() {
		time.Sleep(500 * time.Millisecond)
		requestRestart()
	})
}

// updateStream 以 SSE 推送更新进度。
func (s *Server) updateStream(w http.ResponseWriter, r *http.Request) {
	flusher, ok := w.(http.Flusher)
	if !ok {
		writeErr(w, 500, "streaming unsupported")
		return
	}
	w.Header().Set("Content-Type", "text/event-stream")
	w.Header().Set("Cache-Control", "no-cache")
	w.Header().Set("Connection", "keep-alive")
	w.Header().Set("X-Accel-Buffering", "no")

	ch, unsub := updHub.subscribe()
	defer unsub()

	send := func(p updateProgress) {
		b, _ := json.Marshal(p)
		fmt.Fprintf(w, "data: %s\n\n", b)
		flusher.Flush()
	}
	// 先补一条当前状态，页面刷新后能立刻看到进行中的升级。
	cur, _ := updHub.snapshot()
	send(cur)

	ctx := r.Context()
	ping := time.NewTicker(20 * time.Second)
	defer ping.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case p, ok := <-ch:
			if !ok {
				return
			}
			send(p)
		case <-ping.C:
			fmt.Fprint(w, ": ping\n\n")
			flusher.Flush()
		}
	}
}
