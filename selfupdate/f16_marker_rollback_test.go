package selfupdate

import (
	"os"
	"strings"
	"sync"
	"testing"
)

// writeFailDir makes writeMarker (os.WriteFile) fail while leaving every other path
// usable: the marker's PARENT is replaced by a directory of the same name, so
// WriteFile returns EISDIR/EEXIST instead of succeeding. The upgrade marker is the
// only record of "a new version is pending confirmation", so this reproduces the
// disk-full / read-only-install-dir failure mode the report calls out.
func writeFailDir(t *testing.T, markerPath string) {
	t.Helper()
	if err := os.Mkdir(markerPath, 0o755); err != nil {
		t.Fatalf("制造写标记失败: %v", err)
	}
}

// TestApplyStagedRollsBackWhenMarkerUnwritable is the regression guard for OCR 57:
// applyStaged used to log a writeMarker failure and still return Restart. Without the
// marker a new version that crashes on startup never accumulates an attempt count, so
// confirmOrRollback never fires and the supervisor restarts the broken binary forever.
// The fix must put the previous version back and NOT ask for a restart of the new one.
func TestApplyStagedRollsBackWhenMarkerUnwritable(t *testing.T) {
	requireUnix(t)
	p := testPaths(t)
	fakeBin(t, p.Current, "old", 0)
	stage(t, p, "new", 0)
	writeFailDir(t, p.Marker) // 换装后写标记必定失败

	action, st := applyStaged(p)

	if action == Restart {
		t.Fatal("标记写不进去时不能要求重启：新版起不来将无人回滚")
	}
	if !st.RolledBack {
		t.Errorf("应报告已回滚，得到 %+v", st)
	}
	// 关键不变量：路径上必须是能跑起来的旧版本，且失败的新版留在 .failed 供排查。
	if !strings.Contains(readAll(t, p.Current), "old") {
		t.Error("回滚后 artex 应是旧版本")
	}
	if _, err := os.Stat(p.Current); err != nil {
		t.Fatalf("回滚后 %s 必须存在，否则守护脚本永远拉不起来: %v", p.Current, err)
	}
}

// TestConfirmRollsBackWhenMarkerUnwritable covers the same guard on the
// "post-swap startup" path: confirmOrRollback increments the attempt count and
// persists it. If that write fails the count is lost, so the rollback that should
// fire after maxAttempts is silently disabled. It must roll back instead.
func TestConfirmRollsBackWhenMarkerUnwritable(t *testing.T) {
	requireUnix(t)
	p := testPaths(t)
	fakeBin(t, p.Current, "new", 0) // 当前跑的是(将要失败的)新版
	fakeBin(t, p.Old, "old", 0)     // 备份里是旧版
	writeFailDir(t, p.Marker)

	action, st := confirmOrRollback(p, marker{From: "0.3.7", To: "0.3.8", Attempts: maxAttempts})

	if action == Restart {
		t.Fatal("尝试计数无法持久化时不能继续重启，否则回滚永远不会触发")
	}
	if !strings.Contains(readAll(t, p.Current), "old") {
		t.Error("写标记失败后应回滚到旧版本")
	}
	if _, err := os.Stat(p.Current); err != nil {
		t.Fatalf("回滚后 %s 必须存在: %v", p.Current, err)
	}
	_ = st
}

// TestSwapAndRollbackAreSerialized pins OCR 59: Stage's commit, the automatic
// rollback and the manual Rollback all rename the same Current/Old paths. There was
// no in-package mutex, so two concurrent operators (double-click / client retry, or
// a rollback racing a stage) could interleave renames and leave NO executable at
// p.Current — unrecoverable without a human on the box. Concurrent swaps must
// serialize and always leave exactly one runnable Current.
func TestSwapAndRollbackAreSerialized(t *testing.T) {
	requireUnix(t)
	p := testPaths(t)
	fakeBin(t, p.Current, "v1", 0)

	const n = 8
	var wg sync.WaitGroup
	for i := range n {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			// Alternate swap and rollback-shaped traffic on the same paths.
			fakeBin(t, p.New, "v2", 0)
			if i%2 == 0 {
				_ = swap(p)
			} else {
				_ = ensureCurrent(p)
			}
		}(i)
	}
	wg.Wait()

	// The invariant that matters is not which version won, but that the path the
	// supervisor restarts still holds an executable file.
	if _, err := os.Stat(p.Current); err != nil {
		t.Fatalf("并发换装/回滚后 %s 必须存在: %v", p.Current, err)
	}
	if got := readAll(t, p.Current); !strings.Contains(got, "v1") && !strings.Contains(got, "v2") {
		t.Errorf("Current 内容既不是任一版本，疑似 rename 交错损坏: %q", got)
	}
}
