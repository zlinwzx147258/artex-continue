package mihomo

import (
	"context"
	"errors"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"
)

func TestF408AttachChildJobNilSafe(t *testing.T) {
	closer, err := attachChildJob(nil)
	if err != nil {
		t.Fatalf("attachChildJob(nil) returned unexpected error: %v", err)
	}
	if closer != nil {
		_ = closer.Close()
		t.Fatalf("attachChildJob(nil) expected nil closer, got %#v", closer)
	}
}

func TestF408WindowsJobObjectKillsChildOnClose(t *testing.T) {
	if runtime.GOOS != "windows" {
		t.Skip("Windows Job Object termination test runs only on Windows")
	}

	// Use ping -n 31 127.0.0.1 which sleeps ~30s reliably without needing an interactive console.
	cmd := exec.Command("ping", "-n", "31", "127.0.0.1")
	configureProcessGroup(cmd)
	if err := cmd.Start(); err != nil {
		t.Fatalf("start child process: %v", err)
	}

	closer, err := attachChildJob(cmd.Process)
	if err != nil {
		_ = cmd.Process.Kill()
		_ = cmd.Wait()
		t.Fatalf("attachChildJob failed: %v", err)
	}
	if closer == nil {
		_ = cmd.Process.Kill()
		_ = cmd.Wait()
		t.Fatalf("attachChildJob returned nil closer on Windows")
	}

	waitCh := make(chan error, 1)
	go func() {
		waitCh <- cmd.Wait()
	}()

	// Ensure the child process is still alive before closing the Job Object handle.
	select {
	case werr := <-waitCh:
		_ = closer.Close()
		t.Fatalf("child process exited prematurely before Job Object close: %v", werr)
	case <-time.After(150 * time.Millisecond):
	}

	// Closing the Job Object handle must atomically terminate the child via JOB_OBJECT_LIMIT_KILL_ON_JOB_CLOSE.
	if err := closer.Close(); err != nil {
		_ = cmd.Process.Kill()
		t.Fatalf("close Job Object handle: %v", err)
	}

	select {
	case <-waitCh:
		// Child terminated as expected.
	case <-time.After(2 * time.Second):
		_ = cmd.Process.Kill()
		t.Fatalf("child process did not exit within 2s after Job Object handle was closed")
	}

	// Second Close must be a safe no-op.
	if err := closer.Close(); err != nil {
		t.Fatalf("second Close() returned error: %v", err)
	}
}

func TestF408MMDBMissingStartupHint(t *testing.T) {
	workDir := filepath.Join(t.TempDir(), "work")
	got := formatReadyError(
		errors.New("mihomo process exited prematurely"),
		errors.New("exit status 1"),
		`time="2026-12-15T15:00:00Z" level=fatal msg="Can't find MMDB, start download"`,
		"",
		workDir,
	)
	wantHint := "（缺少地理数据库 Country.mmdb，请确保网络可下载或手动将 Country.mmdb 放入 " + workDir + "）"
	if !strings.Contains(got, wantHint) {
		t.Fatalf("expected MMDB hint %q in error message, got %q", wantHint, got)
	}

	// Case-insensitive match via stdout excerpt fallback.
	gotStdout := formatReadyError(
		errors.New("mihomo process exited prematurely"),
		nil,
		"some stderr line",
		"FATAL: can't find mmdb in work dir",
		workDir,
	)
	if !strings.Contains(gotStdout, wantHint) {
		t.Fatalf("expected case-insensitive MMDB hint from stdout excerpt, got %q", gotStdout)
	}

	// Unrelated failure must not append MMDB hint.
	gotOther := formatReadyError(
		errors.New("mihomo process exited prematurely"),
		errors.New("exit status 1"),
		"invalid yaml syntax on line 12",
		"",
		workDir,
	)
	if strings.Contains(gotOther, "Country.mmdb") {
		t.Fatalf("unexpected MMDB hint on unrelated error: %q", gotOther)
	}

	// End-to-end Service.Start() check with a tiny fake binary that emits "Can't find MMDB" and exits.
	fakeBin := buildFakeMMDBErrorBinary(t)
	baseDir := filepath.Join(t.TempDir(), "mihomo-mmdb")
	cfg := DefaultConfig()
	cfg.BinaryPath = fakeBin
	cfg.MixedPort = allocFreePortF408(t)
	cfg.ControllerPort = allocFreePortF408(t)
	cfg.DNSPort = 0

	svc, err := NewService(baseDir, cfg)
	if err != nil {
		t.Fatalf("NewService failed: %v", err)
	}
	defer func() {
		_ = svc.Stop()
	}()

	startErr := svc.Start(context.Background())
	if startErr == nil {
		t.Fatalf("expected Service.Start to fail when fake binary exits with MMDB error")
	}
	expectedWorkHint := "（缺少地理数据库 Country.mmdb，请确保网络可下载或手动将 Country.mmdb 放入 " + svc.WorkDir() + "）"
	if !strings.Contains(startErr.Error(), expectedWorkHint) {
		t.Fatalf("Service.Start error missing actionable MMDB hint:\n got: %s\nwant substring: %s", startErr.Error(), expectedWorkHint)
	}
	if svc.Running() {
		t.Fatalf("expected svc.Running() == false after failed start")
	}
}

func buildFakeMMDBErrorBinary(t *testing.T) string {
	t.Helper()
	srcDir := t.TempDir()
	srcPath := filepath.Join(srcDir, "main.go")
	outPath := filepath.Join(srcDir, binaryFileName(runtime.GOOS))

	src := `package main

import (
	"flag"
	"fmt"
	"os"
)

func main() {
	showVer := flag.Bool("v", false, "version")
	_ = flag.String("d", "", "work dir")
	_ = flag.String("f", "", "config file")
	flag.Parse()
	if *showVer {
		fmt.Println("Mihomo Meta v1.19.10-mmdb-test")
		return
	}
	fmt.Fprintln(os.Stderr, "level=fatal msg=\"Can't find MMDB, start download\"")
	os.Exit(1)
}
`
	if err := os.WriteFile(srcPath, []byte(src), 0600); err != nil {
		t.Fatalf("write fake mmdb binary source: %v", err)
	}
	cmd := exec.Command("go", "build", "-o", outPath, srcPath)
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("compile fake mmdb binary: %v\n%s", err, string(out))
	}
	return outPath
}

func allocFreePortF408(t *testing.T) int {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("allocate free tcp port: %v", err)
	}
	defer func() { _ = ln.Close() }()
	return ln.Addr().(*net.TCPAddr).Port
}
