//go:build windows

package server

import (
	"path/filepath"
	"testing"
)

// R78 · 独立复验 R73 的 diskguard 两处修复（纯函数 / 只读探测，不写盘、不碰生产）。
//
// 复验目标（自己测，不信报告）：
//  1. 卷 key 回退：相对路径 / 同卷多路径 → 必须收敛成同一个 key（否则同一卷被报成
//     多个条目、告警不合并）；且绝不能退化成裸相对目录名。
//  2. freeToCaller==0 时 used_pct 不得是 100（配额耗尽 ≠ 卷满）。
func TestR78DiskPickFreeZeroCallerNotFull(t *testing.T) {
	const total = 1000 << 30
	cases := []struct {
		name       string
		free, tf   uint64
		want       uint64
		wantNot100 bool
	}{
		{"freeToCaller=0（配额耗尽）→ 回退卷级可用量", 0, total / 2, total / 2, true},
		{"freeToCaller>0 → 原样采用（不能被 totalFree 覆盖）", 123, 999999, 123, false},
		{"两者都为 0（真满盘/探测异常）→ 保持 0", 0, 0, 0, false},
	}
	for _, c := range cases {
		got := diskPickFree(c.free, c.tf)
		if got != c.want {
			t.Errorf("%s: diskPickFree(%d,%d)=%d, want %d", c.name, c.free, c.tf, got, c.want)
		}
		if c.wantNot100 {
			pct := diskUsedPctOf(total, got)
			if pct >= 100 {
				t.Errorf("%s: 回退后 used_pct=%.1f —— 仍然误报满盘", c.name, pct)
			}
			t.Logf("%s: used_pct=%.1f%%（不是 100）", c.name, pct)
		}
	}
	// 对照：不做回退时的错误结论（证明这条修复不是无害的）
	if pct := diskUsedPctOf(total, 0); pct != 100 {
		t.Fatalf("前提失效：free=0 时 diskUsedPctOf 应给 100，实得 %.1f", pct)
	} else {
		t.Logf("对照：freeToCaller=0 未回退时 used_pct=%.0f%% → 会触发 critical（R73 描述的误报）", pct)
	}
}

// TestR78DiskVolumeKeyStableAndNotBareRelative 复验卷 key 回退。
func TestR78DiskVolumeKeyStableAndNotBareRelative(t *testing.T) {
	// ① 相对路径（模拟 diskguard_paths 里的 "pgdata"）不得退化成裸目录名。
	rel := "pgdata"
	k1 := diskVolumeKey(rel)
	k2 := diskVolumeKey(rel)
	if k1 != k2 {
		t.Errorf("同一输入两次给出不同 key: %q vs %q", k1, k2)
	}
	if k1 == filepath.Clean(rel) {
		t.Errorf("相对路径的卷 key 仍是裸相对目录名 %q —— R73 的回退没生效", k1)
	}
	t.Logf("相对路径 %q -> key %q", rel, k1)

	// ② 同一卷上的多个路径（含相对与绝对）必须收敛成同一个 key。
	abs, err := filepath.Abs("pgdata")
	if err != nil {
		t.Skipf("Abs 失败: %v", err)
	}
	var keys []string
	for _, p := range []string{rel, abs, abs + string(filepath.Separator) + "base", "logs"} {
		keys = append(keys, diskVolumeKey(p))
	}
	uniq := map[string]bool{}
	for _, k := range keys {
		uniq[k] = true
	}
	t.Logf("key 集合: %v", keys)
	if len(uniq) != 1 {
		t.Errorf("同一卷的路径给出了 %d 个不同 key %v —— 卷条目会分裂、告警不合并", len(uniq), keys)
	}
}

// TestR78DiskProbeVolumeLive 真探测（只读）：当前平台必须给出非空 volume、
// total>0、free<=total，且 used_pct 落在 [0,100]。
func TestR78DiskProbeVolumeLive(t *testing.T) {
	dir := t.TempDir()
	res, err := diskProbeVolume(dir)
	if err != nil {
		t.Skipf("本平台不支持探测: %v", err)
	}
	if res.volume == "" {
		t.Error("volume key 为空 —— 与字段契约（卷标识）矛盾")
	}
	if res.total == 0 {
		t.Error("total=0 —— 探测失败被当成成功返回")
	}
	if res.free > res.total {
		t.Errorf("free(%d) > total(%d) —— 取值逻辑有误", res.free, res.total)
	}
	pct := diskUsedPctOf(res.total, res.free)
	t.Logf("探测 %s: volume=%q total=%d free=%d used_pct=%.1f", dir, res.volume, res.total, res.free, pct)
	if pct < 0 || pct > 100 {
		t.Errorf("used_pct=%.1f 越界 [0,100]", pct)
	}
}
