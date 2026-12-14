package server

import (
	"os"
	"os/exec"
	"path/filepath"
	"testing"
)

// TestWorkspaceResolveRefusesJunctionEscape pins the Windows gap that
// EvalSymlinks alone cannot see: a junction (IO_REPARSE_TAG_MOUNT_POINT,
// creatable by an unprivileged `mklink /J`) is reported by Go as
// ModeIrregular, NOT ModeSymlink, and EvalSymlinks returns it unchanged while
// every downstream syscall still follows it. Before the component-wise Lstat
// walk, `wsResolve("jlink/secret.txt")` returned true and ReadFile opened a
// file outside the root. Skipped when junctions cannot be created.
func TestWorkspaceResolveRefusesJunctionEscape(t *testing.T) {
	root := t.TempDir()
	outside := t.TempDir()
	if err := os.WriteFile(filepath.Join(outside, "secret.txt"), []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}
	jlink := filepath.Join(root, "jlink")
	if err := exec.Command("cmd", "/c", "mklink", "/J", jlink, outside).Run(); err != nil {
		t.Skipf("cannot create junction (not Windows or no cmd): %v", err)
	}
	s := &Server{m: &Manager{dir: root}}

	// A junction as an intermediate segment must not resolve.
	if _, ok := s.wsResolve("jlink/secret.txt"); ok {
		t.Fatal("wsResolve followed a junction out of the root")
	}
	// A junction whose final segment does not exist yet must also not resolve:
	// the old code only Lstat'ed the full path, which fails with NotExist here
	// and skipped the link check entirely.
	if _, ok := s.wsResolve("jlink/newdir"); ok {
		t.Fatal("wsResolve allowed creating a directory through a junction")
	}
	// An ordinary path inside the root must still resolve.
	if _, ok := s.wsResolve("plain.txt"); !ok {
		t.Fatal("wsResolve rejected an ordinary in-root path")
	}
}
