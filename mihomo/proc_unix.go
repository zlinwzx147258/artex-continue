//go:build !windows

package mihomo

import (
	"io"
	"os"
	"os/exec"
	"syscall"
)

func configureProcessGroup(cmd *exec.Cmd) {
	if cmd.SysProcAttr == nil {
		cmd.SysProcAttr = &syscall.SysProcAttr{}
	}
	cmd.SysProcAttr.Setpgid = true
}

// attachChildJob is a no-op on non-Windows platforms where process-group
// management handles child cleanup.
func attachChildJob(_ *os.Process) (io.Closer, error) {
	return nil, nil
}

// killProcessTree terminates the Mihomo child process group via negative PID SIGKILL,
// falling back to killing the direct PID if process-group signaling fails.
func killProcessTree(p *os.Process) {
	if p == nil || p.Pid <= 0 {
		return
	}
	if err := syscall.Kill(-p.Pid, syscall.SIGKILL); err != nil {
		_ = p.Kill()
	}
}
