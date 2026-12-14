//go:build windows

package tool

import (
	"fmt"
	"os"
	"os/exec"
	"strconv"
	"syscall"
)

// windowsDevNullNotice reports an actionable error when command uses a POSIX
// /dev/null redirection, which PowerShell cannot run.
//
// PowerShell parses `2>/dev/null` as a redirection to a FILE, so the operand
// becomes <current-drive>:\dev\null and the command dies with "Could not find a
// part of the path 'H:\dev\null'" (verified on this host, PS 5.1 and pwsh 7.7
// alike). The model reads that as a missing directory on disk rather than a
// shell-dialect mismatch, and retries variants of the same POSIX idiom.
//
// The command is refused, not rewritten. Auto-substituting `2>/dev/null` →
// `2>$null` cannot be done safely by text replacement: the same characters
// inside a quoted string (`echo "/dev/null"`, `grep -n '/dev/null' f`) are a
// literal the command needs, and rewriting those changes what the command
// means. Reporting the fix keeps the command the model wrote intact and puts
// the correction in the one place that knows the shell — the model.
//
// The `&&`/`||` note rides along because the two failures co-occur in practice:
// the reported command was `ls -la <dir> 2>/dev/null || echo ...`, and on the
// PowerShell 5.1 that shellCmd selects BOTH constructs are parse errors, so
// fixing only the redirect would still leave the command unrunnable.
func windowsDevNullNotice(command string) string {
	if !hasDevNullRedirect(command) {
		return ""
	}
	return "命令未被运行：本机 Windows 的 Bash 工具实际通过 PowerShell 执行，而 PowerShell 把 /dev/null 当作文件路径" +
		"（<盘符>:\\dev\\null），因此 `2>/dev/null` 必然报 “Could not find a part of the path”。\n" +
		"请改用 PowerShell 写法后重试：丢弃标准错误用 `2>$null`，丢弃全部输出用 `*>$null`；要写到空设备文件用 `NUL`。\n" +
		"注意：该 PowerShell 版本不支持 `&&` / `||` 连接符，请改用 `;`，" +
		"按退出码分支用 `if ($LASTEXITCODE -eq 0) { ... } else { ... }`（或 `-ErrorAction SilentlyContinue` 抑制错误）。"
}

// createNewProcessGroup isolates the child from our console so it survives the
// per-turn context.
const createNewProcessGroup = 0x00000200 // CREATE_NEW_PROCESS_GROUP

func setDetached(cmd *exec.Cmd) {
	if cmd.SysProcAttr == nil {
		cmd.SysProcAttr = &syscall.SysProcAttr{}
	}
	cmd.SysProcAttr.CreationFlags |= createNewProcessGroup
}

// treeKill terminates the process and its descendants via taskkill.
//
// The taskkill error must not be dropped: it is unresolvable whenever PATH is
// restricted (a slim image) or the call is blocked (EDR), and then the whole tree
// survives while the caller records the task as stopped — reapTasks waits out its
// timeout and Cleanup cannot delete the still-locked session directory. The Unix
// implementation already falls back to the lone process, so mirror it here; the
// fallback still leaves descendants, which is strictly better than leaving all of
// them. The error is reported on stderr so the degraded kill is diagnosable
// rather than silent (R75).
func treeKill(p *os.Process) {
	if err := exec.Command("taskkill", "/T", "/F", "/PID", strconv.Itoa(p.Pid)).Run(); err != nil {
		fmt.Fprintf(os.Stderr, "tool: taskkill /T /F /PID %d failed (%v); falling back to killing the process only\n", p.Pid, err)
		_ = p.Kill()
	}
}
