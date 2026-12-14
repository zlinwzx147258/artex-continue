package selfupdate

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"log"
	"os"
	"os/exec"
	"strings"
	"sync"
	"time"
)

// smokeEnv 让被冒烟测试拉起的子进程直接跳过 Bootstrap。
//
// 严格来说不加也不会出事：子进程的 os.Executable() 是 artex.new，推导出来的
// 全部路径都带 .new 前缀，碰不到真正的升级文件。但依赖这种巧合太脆弱，
// 显式短路一目了然，也省掉子进程一次无谓的磁盘探测。
const smokeEnv = "ARTEX_SELFUPDATE_SMOKE"

// Action 是 Bootstrap 给 main 的指令。
type Action int

const (
	// Continue：照常启动 server。
	Continue Action = iota
	// Restart：立刻以 ExitRestart 退出，让守护脚本重新拉起。
	Restart
)

// State 描述本次启动时的升级状态，供 /api/update/check 如实告诉前端
// "上一次升级是成功了还是被回滚了"。
type State struct {
	Pending     bool   // 换装后尚未确认稳定
	RolledBack  bool   // 本次启动刚刚执行过自动回滚
	FailedStage bool   // 暂存件校验/冒烟未通过，已丢弃
	Detail      string // 面向用户的一句话说明
}

// Bootstrap 在 main 的最开头运行，必须在任何监听端口、打开数据库之前调用。
//
// 三种局面：
//
//	① 存在暂存件 artex.new  → 校验 + 冒烟，通过则换装并要求重启；不通过则丢弃继续跑旧版
//	② 只剩标记文件          → 说明刚换装完，累计一次尝试；连续失败够多次则回滚
//	③ 什么都没有            → 正常启动
func Bootstrap() (Action, State) {
	if os.Getenv(smokeEnv) != "" {
		return Continue, State{}
	}
	p, err := ResolvePaths()
	if err != nil {
		log.Printf("[update] 跳过自举：%v", err)
		return Continue, State{}
	}

	if _, err := os.Stat(p.New); err == nil {
		return applyStaged(p)
	}

	m, found, err := readMarker(p.Marker)
	if err != nil {
		// 标记存在但读不了/写坏了：状态机的前提已经不可信。当"无标记"继续跑，
		// 等于把「换装后尚未确认」的新版本当成普通启动，自动回滚保护静默失效；
		// 反过来贸然回滚又可能把正在正常服务的新版本换掉。两者都比保持现状更
		// 危险，所以这里只如实告警：跑当前二进制，并让前端把原因显示出来。
		log.Printf("[update] %v", err)
		return Continue, State{Detail: "升级标记无法读取或已损坏，本次启动不做自动回滚判断：" + err.Error()}
	}
	if !found {
		return Continue, State{}
	}
	return confirmOrRollback(p, m)
}

// applyStaged 处理"存在暂存件"的局面：校验通过就换装，失败就丢弃。
//
// 这里是整个升级链路唯一会覆盖可执行文件的地方，也是最后一道闸门——冒烟测试挡掉
// 下载损坏、架构选错、动态链接缺失这类问题。一旦放行一个跑不起来的二进制，
// 守护脚本会不知疲倦地反复拉起它，而 Go 代码根本没机会运行，自动回滚也就无从谈起。
func applyStaged(p Paths) (Action, State) {
	// 标记读不了不算致命：下面三条失败分支本来就会清掉标记，换装成功后用的也是
	// 一个全新标记，不依赖这里的旧内容。
	m, found, err := readMarker(p.Marker)
	if err != nil {
		log.Printf("[update] %v（将按无标记处理，换装成功后重建标记）", err)
	}
	if !found {
		m = marker{}
	}

	if err := verifyStaged(p); err != nil {
		log.Printf("[update] 暂存的新版本未通过校验，已丢弃，继续运行当前版本：%v", err)
		cleanStaged(p)
		_ = os.Remove(p.Marker)
		return Continue, State{FailedStage: true, Detail: "新版本校验失败，已丢弃：" + err.Error()}
	}

	if err := swap(p); err != nil {
		log.Printf("[update] 换装失败，继续运行当前版本：%v", err)
		// 兜底：无论 swap 是怎么失败的，p.Current 必须存在，否则守护脚本会一直
		// 拉起一个不存在的路径，进程永远起不来。
		if rerr := ensureCurrent(p); rerr != nil {
			log.Printf("[update] 严重：%s 缺失且无法恢复：%v", p.Current, rerr)
			return Continue, State{FailedStage: true, Detail: "换装失败且当前版本无法恢复：" + rerr.Error()}
		}
		cleanStaged(p)
		_ = os.Remove(p.Marker)
		return Continue, State{FailedStage: true, Detail: "换装失败：" + err.Error()}
	}

	// 换装成功。保留标记，交给下一次启动（跑的就是新版）确认是否稳定。
	m.Attempts = 0
	if m.StagedAt == 0 {
		m.StagedAt = time.Now().Unix()
	}
	if err := writeMarker(p.Marker, m); err != nil {
		// audit: the marker is the ONLY record that a new version is pending
		// confirmation — it drives both the attempt counter and the auto-rollback.
		// Restarting without it means a new version that crashes on startup has no
		// marker, so nothing accumulates, no rollback ever fires, and the supervisor
		// restarts the broken binary forever. Roll back instead of proceeding.
		log.Printf("[update] 写升级标记失败，尝试回滚：%v", err)
		if rerr := rollback(p); rerr != nil {
			if cerr := ensureCurrent(p); cerr != nil {
				log.Printf("[update] 严重：%s 缺失且无法恢复：%v", p.Current, cerr)
				return Continue, State{FailedStage: true, Detail: "写升级标记失败且回滚失败，当前版本缺失：" + cerr.Error()}
			}
			_ = os.Remove(p.Marker)
			return Continue, State{FailedStage: true, Detail: "写升级标记失败（" + err.Error() + "），且回滚失败：" + rerr.Error()}
		}
		_ = os.Remove(p.Marker)
		return Continue, State{RolledBack: true, Detail: "写升级标记失败，已回滚：" + err.Error()}
	}
	log.Printf("[update] 已换装到 %s，退出以重启（exit %d）", orUnknown(m.To), ExitRestart)
	return Restart, State{Pending: true}
}

// confirmOrRollback 处理"换装后的启动"：累计尝试次数，超限则把旧版换回来。
//
// 计数只在 Go 代码跑起来后才递增，所以它覆盖的是"能执行但初始化时崩溃"
// （配置不兼容、端口被占、DB 迁移炸了）这类故障；"根本无法 exec" 由换装前的
// 冒烟测试挡住，两者合起来才是完整的。
func confirmOrRollback(p Paths, m marker) (Action, State) {
	m.Attempts++
	if m.Attempts > maxAttempts {
		if err := rollback(p); err != nil {
			// 回滚都失败了就别再重启了，否则会陷入无限重启。清掉标记，
			// 让进程按当前状态起——起不来的话用户至少能在日志里看到原因。
			log.Printf("[update] 新版本连续 %d 次启动失败，且回滚失败：%v", maxAttempts, err)
			// rollback 已经尽力把某个版本放回 p.Current，这里再兜一次底：路径上
			// 没有可执行文件的话，连"跑起来并在日志里报错"都做不到。
			if rerr := ensureCurrent(p); rerr != nil {
				log.Printf("[update] 严重：%s 缺失且无法恢复：%v", p.Current, rerr)
				return Continue, State{Detail: "新版本启动失败、回滚失败，且当前版本缺失：" + rerr.Error()}
			}
			_ = os.Remove(p.Marker)
			return Continue, State{Detail: "新版本启动失败且回滚失败：" + err.Error()}
		}
		log.Printf("[update] 新版本连续 %d 次启动失败，已回滚到 %s，退出以重启（exit %d）",
			maxAttempts, orUnknown(m.From), ExitRestart)
		_ = os.Remove(p.Marker)
		return Restart, State{RolledBack: true, Detail: fmt.Sprintf("新版本启动失败，已回滚到 %s", orUnknown(m.From))}
	}
	if err := writeMarker(p.Marker, m); err != nil {
		// audit: same reasoning as applyStaged — the marker is the only place the
		// attempt count lives. Losing it silently disables the rollback that is
		// supposed to fire once the new version has failed maxAttempts times, so a
		// broken new version would be restarted forever. Put the known-good previous
		// version back instead of continuing on an untracked new one.
		log.Printf("[update] 更新升级标记失败，尝试回滚：%v", err)
		if rerr := rollback(p); rerr != nil {
			if cerr := ensureCurrent(p); cerr != nil {
				log.Printf("[update] 严重：%s 缺失且无法恢复：%v", p.Current, cerr)
				return Continue, State{Detail: "写升级标记失败且回滚失败，当前版本缺失：" + cerr.Error()}
			}
			_ = os.Remove(p.Marker)
			return Continue, State{Detail: "写升级标记失败（" + err.Error() + "），且回滚失败：" + rerr.Error()}
		}
		_ = os.Remove(p.Marker)
		log.Printf("[update] 已回滚到 %s，退出以重启（exit %d）", orUnknown(m.From), ExitRestart)
		return Restart, State{RolledBack: true, Detail: "写升级标记失败，已回滚：" + err.Error()}
	}
	log.Printf("[update] 新版本启动中（第 %d/%d 次尝试），稳定运行后将确认升级",
		m.Attempts, maxAttempts)
	return Continue, State{Pending: true}
}

// Settle 确认新版本已稳定运行，清除升级标记。
//
// 由 main 在 HTTP 监听起来之后延迟调用：活过这段时间才算数，否则标记留在原地，
// 下次启动继续累计尝试次数，直到触发回滚。
func Settle() {
	p, err := ResolvePaths()
	if err != nil {
		return
	}
	settle(p)
}

func settle(p Paths) {
	_, found, err := readMarker(p.Marker)
	if err != nil {
		// 标记存在但读不了/损坏，说明"本次是不是升级后的启动"无法判断：清掉它
		// 可能抹掉待确认状态，留着又可能让下次启动把正常版本误判为待确认。两者
		// 都不好，这里选择什么都不做，并留下日志让人能看到。
		log.Printf("[update] %v（保留标记、跳过确认）", err)
		return
	}
	if !found {
		return // 不是升级后的启动，无事可做
	}
	if err := os.Remove(p.Marker); err != nil && !errors.Is(err, os.ErrNotExist) {
		log.Printf("[update] 清除升级标记失败：%v", err)
		return
	}
	log.Printf("[update] 新版本运行稳定，升级完成（上一版本保留为 %s）", p.Old)
}

// SettleDelay 是判定"新版本活下来了"所需的运行时长。
const SettleDelay = 30 * time.Second

// verifyStaged 校验暂存件：先比对 SHA256，再真正把它拉起来跑一次。
func verifyStaged(p Paths) error {
	want, err := os.ReadFile(p.Sum)
	if err != nil {
		return fmt.Errorf("读取校验和: %w", err)
	}
	got, err := fileSHA256(p.New)
	if err != nil {
		return fmt.Errorf("计算校验和: %w", err)
	}
	if !strings.EqualFold(strings.TrimSpace(string(want)), got) {
		return errors.New("SHA256 不匹配（下载损坏或被篡改）")
	}
	return smokeTest(p.New)
}

// smokeTest 用 -h 拉起新二进制，确认它在当前系统上真的能执行。
// 这能挡掉下载截断、架构选错（exec format error）、缺依赖等一大类问题。
func smokeTest(bin string) error {
	if err := os.Chmod(bin, 0o755); err != nil {
		return fmt.Errorf("赋予执行权限: %w", err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	cmd := exec.CommandContext(ctx, bin, "-h")
	cmd.Env = append(os.Environ(), smokeEnv+"=1")
	out, err := cmd.CombinedOutput()
	if ctx.Err() != nil {
		return errors.New("冒烟测试超时（新二进制无响应）")
	}
	if err != nil {
		snippet := strings.TrimSpace(string(out))
		if len(snippet) > 300 {
			snippet = snippet[:300] + "…"
		}
		return fmt.Errorf("冒烟测试失败: %v: %s", err, snippet)
	}
	return nil
}

// swap 把当前二进制换成暂存的新版本。
//
// Unix 和 Windows 都允许 rename 一个正在运行的可执行文件（Windows 禁止的是删除和
// 覆盖，rename 不在其列），所以这里不需要分平台，也不需要先停掉自己。
func swap(p Paths) error {
	swapMu.Lock()
	defer swapMu.Unlock()
	// Windows 的 rename 不会覆盖已存在的目标，上一轮升级留下的 .old 必须先清掉。
	if err := os.Remove(p.Old); err != nil && !errors.Is(err, os.ErrNotExist) {
		return fmt.Errorf("清理旧备份 %s: %w", p.Old, err)
	}
	if err := os.Rename(p.Current, p.Old); err != nil {
		return fmt.Errorf("备份当前版本: %w", err)
	}
	if err := os.Rename(p.New, p.Current); err != nil {
		// 换装失败但当前版本已经被挪走了，必须原样放回去，否则下次启动没有可执行文件。
		if rerr := os.Rename(p.Old, p.Current); rerr != nil {
			return fmt.Errorf("装入新版本失败(%v)，且恢复当前版本失败: %w", err, rerr)
		}
		return fmt.Errorf("装入新版本: %w", err)
	}
	// 暂存清单已经用不上了，清不掉也只是留个残余文件，不影响换装结果，所以只记日志
	// ——在这里返回错误会让调用方把一次成功的换装当成失败。
	if err := os.Remove(p.Sum); err != nil && !errors.Is(err, os.ErrNotExist) {
		log.Printf("[update] 清理暂存校验和 %s 失败（不影响换装）：%v", p.Sum, err)
	}
	return nil
}

// swapMu serializes every operation that renames the live binaries (Stage's final
// commit, auto-rollback, manual Rollback).
//
// audit: server/update.go does CAS its updateHub running flag, but that guard is
// outside this package and is not an invariant of it: Bootstrap/confirmOrRollback
// run at startup with no hub involved at all. Two interleaved swaps each do
// cleanStaged / os.Remove(tmp) / rename on the SAME paths, and can delete or
// misplace the only executable — after which the supervisor restarts a path that
// does not exist and only a human can recover it. Holding this mutex for the whole
// file-exchange sequence makes the ordering deterministic regardless of caller.
var swapMu sync.Mutex

// rollback 把 swap 备份的旧版本换回来。
//
// 关键不变量：无论中途哪一步失败，磁盘上都必须留下一个可执行的 p.Current。
// 守护脚本（start.sh / start.bat）只按退出码反复拉起 p.Current 这个路径，路径一旦
// 空着就是"永久起不来"，只能人工上机器救——这比回滚失败本身严重得多。
func rollback(p Paths) error {
	swapMu.Lock()
	defer swapMu.Unlock()
	if _, err := os.Stat(p.Old); err != nil {
		return fmt.Errorf("没有可回滚的备份 %s: %w", p.Old, err)
	}
	// 把起不来的新版挪到 .failed 留作排查，而不是直接删掉。
	failed := p.Current + ".failed"
	if err := removeIfExists(failed); err != nil {
		return fmt.Errorf("清理上一次的失败备份 %s: %w", failed, err)
	}
	if err := os.Rename(p.Current, failed); err != nil {
		return fmt.Errorf("移走失败的版本: %w", err)
	}
	if err := os.Rename(p.Old, p.Current); err != nil {
		// p.Current 的位置此刻是空的（刚被移去 .failed）。就这样返回，之后每一次
		// 拉起都会因为"文件不存在"而失败，再没有 Go 代码可以执行、也就再没有机会
		// 自我修复。所以必须先把 .failed 放回 p.Current，恢复成一个可运行的状态
		// （跑的还是起不来的那个版本，但至少路径上有可执行文件，用户也能手动回滚），
		// 再报错。
		if rerr := os.Rename(failed, p.Current); rerr != nil {
			return fmt.Errorf("恢复旧版本失败(%v)，且把失败版本放回 %s 也失败: %w", err, p.Current, rerr)
		}
		log.Printf("[update] 回滚失败（%v），已把 %s 放回，保持当前版本可执行", err, failed)
		return fmt.Errorf("恢复旧版本: %w", err)
	}
	// 回滚成功。旧版回来了，.failed 里的新版留着供排查，不再影响启动路径。
	return nil
}

// removeIfExists 删文件，但把"文件不存在"当作成功。
func removeIfExists(path string) error {
	if err := os.Remove(path); err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	return nil
}

// ensureCurrent 是"失败路径也要留下可执行 Current"的最后一道保险。
//
// 守护脚本是按固定路径反复拉起进程的：那个路径上没有文件时，进程连启动都做不到，
// 更谈不上在日志里报错或自我修复。所以任何换装失败之后，只要 p.Current 不在，就
// 依次尝试把 .failed / .old / .swap 搬回去，保证路径上至少有一个能执行的东西。
func ensureCurrent(p Paths) error {
	if _, err := os.Stat(p.Current); err == nil {
		return nil
	} else if !errors.Is(err, os.ErrNotExist) {
		return err
	}
	for _, cand := range []string{p.Current + ".failed", p.Old, p.Current + ".swap"} {
		if _, err := os.Stat(cand); err != nil {
			continue
		}
		if err := os.Rename(cand, p.Current); err != nil {
			continue
		}
		log.Printf("[update] %s 缺失，已用 %s 恢复出可执行的当前版本", p.Current, cand)
		return nil
	}
	return fmt.Errorf("%s 缺失，且 .failed/.old/.swap 里都没有可恢复的二进制", p.Current)
}

// Rollback 是 /api/update/rollback 的实现：主动退回上一版本。
// 只做换装，重启同样交给守护脚本（调用方随后以 ExitRestart 退出）。
func Rollback() error {
	// Serialize against Stage's commit and the automatic rollback: all three rename
	// the same Current/Old/.swap paths and must not interleave.
	swapMu.Lock()
	defer swapMu.Unlock()
	p, err := ResolvePaths()
	if err != nil {
		return err
	}
	if _, err := os.Stat(p.Old); err != nil {
		return errors.New("没有可回滚的上一版本（" + p.Old + " 不存在）")
	}
	// audit: the staged artifact used to be deleted BEFORE smokeTest(p.Old). When
	// the old binary turns out to be unrunnable (missing runtime, permissions,
	// wrong architecture) the rollback is refused — but the freshly downloaded,
	// checksum-verified new version was already gone, so the user could no longer
	// retry it without re-downloading. Verify the old version first, then clean.
	if err := smokeTest(p.Old); err != nil {
		return fmt.Errorf("上一版本无法执行，拒绝回滚: %w", err)
	}
	cleanStaged(p)
	// 交换当前与备份：回滚之后还能再滚回来。
	tmp := p.Current + ".swap"
	if err := removeIfExists(tmp); err != nil {
		return fmt.Errorf("清理上次回滚的临时文件 %s: %w", tmp, err)
	}
	if err := os.Rename(p.Current, tmp); err != nil {
		return fmt.Errorf("移走当前版本: %w", err)
	}
	if err := os.Rename(p.Old, p.Current); err != nil {
		// 同 rollback：p.Current 位置空了就必须填回去，否则重启路径上没有可执行文件。
		if rerr := os.Rename(tmp, p.Current); rerr != nil {
			return fmt.Errorf("装入上一版本失败(%v)，且把当前版本放回 %s 也失败: %w", err, p.Current, rerr)
		}
		return fmt.Errorf("装入上一版本: %w", err)
	}
	// 到这里切换已经完成，后面的整理无论成败都不能再报错，否则调用方会以为
	// 回滚失败，而实际上 p.Current 已经是上一版本了。
	if err := os.Rename(tmp, p.Old); err != nil {
		log.Printf("[update] 回滚后整理备份失败（不影响运行）：%v", err)
	}
	if err := removeIfExists(p.Marker); err != nil {
		log.Printf("[update] 回滚后清除升级标记失败（下次启动会多累计一次尝试）：%v", err)
	}
	return nil
}

// HasBackup 报告是否存在可回滚的上一版本，供前端决定要不要显示回滚按钮。
func HasBackup() bool {
	p, err := ResolvePaths()
	if err != nil {
		return false
	}
	_, err = os.Stat(p.Old)
	return err == nil
}

func fileSHA256(path string) (string, error) {
	f, err := os.Open(path)
	if err != nil {
		return "", err
	}
	defer f.Close()
	h := sha256.New()
	if _, err := io.Copy(h, f); err != nil {
		return "", err
	}
	return hex.EncodeToString(h.Sum(nil)), nil
}

func orUnknown(s string) string {
	if strings.TrimSpace(s) == "" {
		return "未知版本"
	}
	return s
}
