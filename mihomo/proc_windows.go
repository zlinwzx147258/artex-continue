//go:build windows

package mihomo

import (
	"context"
	"fmt"
	"io"
	"os"
	"os/exec"
	"strconv"
	"sync"
	"syscall"
	"time"
	"unsafe"
)

const (
	createNewProcessGroup = 0x00000200 // CREATE_NEW_PROCESS_GROUP

	processTerminate = 0x0001
	processSetQuota  = 0x0100

	jobObjectExtendedLimitInformationClass = 9
	jobObjectLimitKillOnJobClose           = 0x00002000
)

var (
	kernel32DLL                  = syscall.NewLazyDLL("kernel32.dll")
	procCreateJobObjectW         = kernel32DLL.NewProc("CreateJobObjectW")
	procSetInformationJobObject  = kernel32DLL.NewProc("SetInformationJobObject")
	procAssignProcessToJobObject = kernel32DLL.NewProc("AssignProcessToJobObject")
)

type ioCounters struct {
	ReadOperationCount  uint64
	WriteOperationCount uint64
	OtherOperationCount uint64
	ReadTransferCount   uint64
	WriteTransferCount  uint64
	OtherTransferCount  uint64
}

type jobObjectBasicLimitInformation64 struct {
	PerProcessUserTimeLimit int64
	PerJobUserTimeLimit     int64
	LimitFlags              uint32
	_                       uint32
	MinimumWorkingSetSize   uint64
	MaximumWorkingSetSize   uint64
	ActiveProcessLimit      uint32
	_                       uint32
	Affinity                uint64
	PriorityClass           uint32
	SchedulingClass         uint32
}

type jobObjectExtendedLimitInformation64 struct {
	BasicLimitInformation jobObjectBasicLimitInformation64
	IoInfo                ioCounters
	ProcessMemoryLimit    uint64
	JobMemoryLimit        uint64
	PeakProcessMemoryUsed uint64
	PeakJobMemoryUsed     uint64
}

type jobObjectBasicLimitInformation32 struct {
	PerProcessUserTimeLimit int64
	PerJobUserTimeLimit     int64
	LimitFlags              uint32
	MinimumWorkingSetSize   uint32
	MaximumWorkingSetSize   uint32
	ActiveProcessLimit      uint32
	Affinity                uint32
	PriorityClass           uint32
	SchedulingClass         uint32
	_                       uint32 // 8-byte alignment tail padding for LARGE_INTEGER on 32-bit Windows
}

type jobObjectExtendedLimitInformation32 struct {
	BasicLimitInformation jobObjectBasicLimitInformation32
	IoInfo                ioCounters
	ProcessMemoryLimit    uint32
	JobMemoryLimit        uint32
	PeakProcessMemoryUsed uint32
	PeakJobMemoryUsed     uint32
}

// Compile-time checks guaranteeing exact Win32 JOBOBJECT_EXTENDED_LIMIT_INFORMATION sizes.
var (
	_ [144 - unsafe.Sizeof(jobObjectExtendedLimitInformation64{})]byte
	_ [unsafe.Sizeof(jobObjectExtendedLimitInformation64{}) - 144]byte
	_ [112 - unsafe.Sizeof(jobObjectExtendedLimitInformation32{})]byte
	_ [unsafe.Sizeof(jobObjectExtendedLimitInformation32{}) - 112]byte
)

type windowsJobHandle struct {
	mu     sync.Mutex
	handle syscall.Handle
}

// Close releases the underlying Windows Job Object handle. Because the Job Object
// is configured with JOB_OBJECT_LIMIT_KILL_ON_JOB_CLOSE, closing the final handle
// causes the Windows kernel to terminate the entire child process tree atomically.
// Close is safe for concurrent and repeated calls.
func (j *windowsJobHandle) Close() error {
	if j == nil {
		return nil
	}
	j.mu.Lock()
	h := j.handle
	j.handle = 0
	j.mu.Unlock()
	if h == 0 || h == syscall.InvalidHandle {
		return nil
	}
	return syscall.CloseHandle(h)
}

func configureProcessGroup(cmd *exec.Cmd) {
	if cmd.SysProcAttr == nil {
		cmd.SysProcAttr = &syscall.SysProcAttr{}
	}
	cmd.SysProcAttr.CreationFlags |= createNewProcessGroup
	cmd.SysProcAttr.HideWindow = true
}

// attachChildJob creates an anonymous non-inheritable Windows Job Object configured
// with JOB_OBJECT_LIMIT_KILL_ON_JOB_CLOSE and assigns proc to it. If the parent
// process crashes or is force-killed, Windows closes the handle and terminates
// the child process tree automatically, preventing orphaned mihomo.exe instances.
func attachChildJob(proc *os.Process) (io.Closer, error) {
	if proc == nil || proc.Pid <= 0 {
		return nil, nil
	}

	r1, _, callErr := procCreateJobObjectW.Call(0, 0)
	if r1 == 0 {
		return nil, fmt.Errorf("CreateJobObjectW failed: %w", normalizeWinErr(callErr))
	}
	job := syscall.Handle(r1)

	if err := setJobKillOnClose(job); err != nil {
		_ = syscall.CloseHandle(job)
		return nil, err
	}

	hProc, err := syscall.OpenProcess(processSetQuota|processTerminate, false, uint32(proc.Pid))
	if err != nil {
		_ = syscall.CloseHandle(job)
		return nil, fmt.Errorf("OpenProcess(pid=%d) failed: %w", proc.Pid, err)
	}
	defer func() {
		_ = syscall.CloseHandle(hProc)
	}()

	r1, _, callErr = procAssignProcessToJobObject.Call(uintptr(job), uintptr(hProc))
	if r1 == 0 {
		_ = syscall.CloseHandle(job)
		return nil, fmt.Errorf("AssignProcessToJobObject(pid=%d) failed: %w", proc.Pid, normalizeWinErr(callErr))
	}

	return &windowsJobHandle{handle: job}, nil
}

func setJobKillOnClose(job syscall.Handle) error {
	if unsafe.Sizeof(uintptr(0)) == 8 {
		var info jobObjectExtendedLimitInformation64
		info.BasicLimitInformation.LimitFlags = jobObjectLimitKillOnJobClose
		r1, _, callErr := procSetInformationJobObject.Call(
			uintptr(job),
			uintptr(jobObjectExtendedLimitInformationClass),
			uintptr(unsafe.Pointer(&info)),
			unsafe.Sizeof(info),
		)
		if r1 == 0 {
			return fmt.Errorf("SetInformationJobObject(64) failed: %w", normalizeWinErr(callErr))
		}
		return nil
	}

	var info jobObjectExtendedLimitInformation32
	info.BasicLimitInformation.LimitFlags = jobObjectLimitKillOnJobClose
	r1, _, callErr := procSetInformationJobObject.Call(
		uintptr(job),
		uintptr(jobObjectExtendedLimitInformationClass),
		uintptr(unsafe.Pointer(&info)),
		unsafe.Sizeof(info),
	)
	if r1 == 0 {
		return fmt.Errorf("SetInformationJobObject(32) failed: %w", normalizeWinErr(callErr))
	}
	return nil
}

func normalizeWinErr(err error) error {
	if err == nil {
		return syscall.EINVAL
	}
	if errno, ok := err.(syscall.Errno); ok && errno == 0 {
		return syscall.EINVAL
	}
	return err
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
