//go:build windows

package mihomo

import (
	"context"
	"os"
	"os/exec"
	"strconv"
	"syscall"
	"time"
)

const createNewProcessGroup = 0x00000200 // CREATE_NEW_PROCESS_GROUP

func configureProcessGroup(cmd *exec.Cmd) {
	if cmd.SysProcAttr == nil {
		cmd.SysProcAttr = &syscall.SysProcAttr{}
	}
	cmd.SysProcAttr.CreationFlags |= createNewProcessGroup
	cmd.SysProcAttr.HideWindow = true
}

// killProcessTree terminates the Mihomo child process and any descendants.
// It uses taskkill /T /F first to clean up the entire process tree, and also
// invokes Process.Kill() as a direct fallback if taskkill is unavailable or fails.
func killProcessTree(p *os.Process) {
	if p == nil || p.Pid <= 0 {
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	tk := exec.CommandContext(ctx, "taskkill", "/T", "/F", "/PID", strconv.Itoa(p.Pid))
	tk.SysProcAttr = &syscall.SysProcAttr{HideWindow: true}
	if err := tk.Run(); err != nil {
		_ = p.Kill()
		return
	}
	// Ensure the direct process handle is also terminated if still exiting.
	_ = p.Kill()
}
