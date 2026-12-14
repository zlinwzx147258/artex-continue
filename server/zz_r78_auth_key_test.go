package server

import (
	"os"
	"path/filepath"
	"runtime"
	"testing"
)

// =====================================================================
// R78 · 独立复验 F124 C 项（auth.go 删除 legacy JWT key 的条件）
//
// 与既有 f124_auth_legacy_cond_test.go 的区别（独立性所在）：
//   - 上面那个用例只覆盖「hadLegacy && newPathUnverified」这一格；
//   - 本用例走**条件真值表**，把 switch 的四个格全部枚举一遍，并额外覆盖
//     「legacy 长度 < 32（hadLegacy=false）」这条边界，以及「legacy 读取失败
//     且原因不是 NotExist」这一格（default 分支）。
//
// 一律不打印 key 内容，只打印长度与文件是否留存。
// =====================================================================

// r78ProbeLegacy 用给定 keyDir/dataDir 调一次 loadOrCreateJWTKey，
// 返回 (keyLen, legacyStillThere, errText)。
func r78ProbeLegacy(t *testing.T, keyDir, dataDir string) (int, bool, string) {
	t.Helper()
	key, err := loadOrCreateJWTKey(keyDir, dataDir)
	_, statErr := os.Stat(filepath.Join(dataDir, jwtKeyFilename))
	kept := statErr == nil
	et := ""
	if err != nil {
		et = err.Error()
	}
	return len(key), kept, et
}

// TestR78JWTTruthTable 枚举删除条件的四个格。
func TestR78JWTTruthTable(t *testing.T) {
	if runtime.GOOS != "windows" {
		t.Skip("本用例依赖 Windows 的非法路径字符构造「stat 报非 NotExist」")
	}
	badDir := ""
	{
		base := t.TempDir()
		cand := filepath.Join(base, "keydir:bad")
		if _, err := os.Stat(filepath.Join(cand, jwtKeyFilename)); err != nil && !os.IsNotExist(err) {
			badDir = cand
		}
	}
	if badDir == "" {
		t.Skip("本平台无法构造 stat 报非 NotExist 的路径")
	}
	t.Logf("不可确认的新位置: %s", badDir)

	// 格 1：hadLegacy=true（≥32 字节）+ 新位置【可确认不存在】→ 迁移 + 删旧（F86 的正道）
	t.Run("格1 hadLegacy + 新位置确认不存在 → 迁移并删除", func(t *testing.T) {
		base := t.TempDir()
		keyDir, dataDir := filepath.Join(base, "keydir"), filepath.Join(base, "datadir")
		mustMkdir(t, keyDir, dataDir)
		const material = "R78-legacy-key-material-0123456789abcdef" // ≥32 字节，仅测试夹具
		mustWrite(t, filepath.Join(dataDir, jwtKeyFilename), material)
		n, kept, et := r78ProbeLegacy(t, keyDir, dataDir)
		t.Logf("keyLen=%d 旧文件仍在=%v err=%q", n, kept, et)
		if kept {
			t.Error("新位置确认可迁移，旧 key 仍被保留 —— 那把 key 仍可经工作区读取（暴露面没消除）")
		}
	})

	// 格 2：hadLegacy=true + 新位置【不可确认】(F124 C 修的那一格) → 必须保留
	t.Run("格2 hadLegacy + 新位置不可确认 → 保留（F124 C）", func(t *testing.T) {
		base := t.TempDir()
		dataDir := filepath.Join(base, "datadir")
		mustMkdir(t, dataDir)
		mustWrite(t, filepath.Join(dataDir, jwtKeyFilename), "R78-legacy-key-material-0123456789abcdef")
		n, kept, et := r78ProbeLegacy(t, badDir, dataDir)
		t.Logf("keyLen=%d 旧文件仍在=%v err=%q", n, kept, et)
		if !kept {
			t.Error("新位置问不出来时旧 key 被删 —— 它可能仍是唯一可用的签名密钥")
		}
	})

	// 格 3：hadLegacy=false（legacy 只有 8 字节）+ 新位置不可确认 → 不是有效 key，删不删都无安全影响
	t.Run("格3 hadLegacy=false（太短）→ 不构成有效密钥", func(t *testing.T) {
		base := t.TempDir()
		dataDir := filepath.Join(base, "datadir")
		mustMkdir(t, dataDir)
		mustWrite(t, filepath.Join(dataDir, jwtKeyFilename), "short")
		n, kept, et := r78ProbeLegacy(t, badDir, dataDir)
		t.Logf("keyLen=%d 旧文件仍在=%v err=%q（短文件不构成可用签名密钥，保留与否无安全影响）", n, kept, et)
		if n != 0 && n < 32 {
			t.Errorf("返回了长度 %d 的 key：低于 32 字节的签名密钥强度不足", n)
		}
	})

	// 格 4：legacy 不存在 + 新位置也不可用 → 必须报错，不能静默用空 key 启动
	t.Run("格4 两处都没有可用 key → 必须报错", func(t *testing.T) {
		base := t.TempDir()
		dataDir := filepath.Join(base, "datadir")
		mustMkdir(t, dataDir)
		n, kept, et := r78ProbeLegacy(t, badDir, dataDir)
		t.Logf("keyLen=%d kept=%v err=%q", n, kept, et)
		if et == "" {
			t.Error("新位置无法写入时未报错 —— 调用方 New() 会拿到空/短 key 继续启动")
		}
		if n > 0 && n < 32 {
			t.Errorf("返回了 %d 字节的弱 key", n)
		}
	})
}

// TestR78JWTDeleteIsNotUnconditional 是对 F86 意图的独立复核：
// 只要 legacy 读不到（权限坏/目录），就必须保留文件而不是删掉。
func TestR78JWTDeleteIsNotUnconditional(t *testing.T) {
	base := t.TempDir()
	keyDir, dataDir := filepath.Join(base, "keydir"), filepath.Join(base, "datadir")
	mustMkdir(t, keyDir, dataDir)
	// legacy 是一个【目录】：os.ReadFile 报 EISDIR（非 NotExist），而 os.Remove 能成功删掉空目录。
	if err := os.MkdirAll(filepath.Join(dataDir, jwtKeyFilename), 0o700); err != nil {
		t.Fatal(err)
	}
	n, kept, et := r78ProbeLegacy(t, keyDir, dataDir)
	t.Logf("legacy=EISDIR 目录: keyLen=%d 仍在=%v err=%q", n, kept, et)
	if !kept {
		t.Error("legacy 是读不到的目录时被 os.Remove 删掉了 —— F86 #6 的意图（读不到就保留）失效")
	}
}

func mustMkdir(t *testing.T, dirs ...string) {
	t.Helper()
	for _, d := range dirs {
		if err := os.MkdirAll(d, 0o700); err != nil {
			t.Fatal(err)
		}
	}
}

func mustWrite(t *testing.T, path, content string) {
	t.Helper()
	if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
}
