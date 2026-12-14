package server

import (
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
)

// =====================================================================
// F124 · C 项：auth.go 删除 legacy JWT key 的条件（回归）
//
// R62 b1-8：HEAD~1 把 os.Remove 关在「stat(path) 存在 + 写成功」的分支内；
// 638dfbd 重写后变成 `case hadLegacy, os.IsNotExist(rerr):` —— 只要 legacy 读到了
// 内容（hadLegacy）就删，**即使 os.Stat(path) 报的是非 NotExist 错误**：新位置
// 既没有迁移，也没有确认过那里有没有一把可用 key。
//
// 危害：删掉 dataDir/jwt.key 之后，紧随其后的 os.ReadFile(path) 一旦失败，函数会
// 生成一把**新的**随机 key —— 已签发的 token 全部立即失效，而旧文件也许正是唯一
// 可用的那把签名密钥（同一文件上方的注释承诺的正是不要在这种时候销毁它）。
//
// 复现手法（Windows）：让 keyDir 含非法路径字符，于是
//   os.Stat(keyDir/jwt.key) → "The filename, directory name, or volume label syntax
//   is incorrect."，os.IsNotExist 为 **false**（实测，见下面的前置条件自检）；
// 而 dataDir/jwt.key 仍是一把 32 字节的可读旧 key。
// 这正是「hadLegacy 为真 + 新位置问不出来」的组合，删除与否是本用例唯一的判据。
//
// 注：该构造下 os.WriteFile(path, ...) 同样会失败，函数最终返回错误 —— 这与
// 「已发 token 全失效」并不冲突，因为签名密钥的去向由**文件是否还在**决定，
// 而本用例断言的就是它。为了不让判据依赖「函数是否报错」这种无关维度，
// 下面刻意不断言 err。
// =====================================================================

// f124KeyDirWithUnstatablePath 返回一个 keyDir，使 keyDir/jwt.key 的 stat 失败且
// 原因不是「不存在」；平台不支持时返回 ""（调用方 skip）。
func f124KeyDirWithUnstatablePath(t *testing.T, base string) string {
	t.Helper()
	candidates := []string{"keydir:bad", "keydir*?bad"}
	if runtime.GOOS != "windows" {
		// POSIX 上非法字符只有 NUL；Go 会在参数里截断，stat 结果不可依赖。
		return ""
	}
	for _, name := range candidates {
		dir := filepath.Join(base, name)
		if _, err := os.Stat(filepath.Join(dir, jwtKeyFilename)); err != nil && !os.IsNotExist(err) {
			return dir
		}
	}
	return ""
}

// TestF124AuthKeepsLegacyKeyWhenNewPathStatFails 是 C 项的主用例（红 → 绿）。
func TestF124AuthKeepsLegacyKeyWhenNewPathStatFails(t *testing.T) {
	base := t.TempDir()
	keyDir := f124KeyDirWithUnstatablePath(t, base)
	if keyDir == "" {
		t.Skipf("本平台无法构造「stat 报非 NotExist 错误」的路径（%s）", runtime.GOOS)
	}
	dataDir := filepath.Join(base, "datadir")
	if err := os.MkdirAll(dataDir, 0o700); err != nil {
		t.Fatal(err)
	}
	legacy := filepath.Join(dataDir, jwtKeyFilename)
	const old = "F124-legacy-signing-key-material"
	if err := os.WriteFile(legacy, []byte(old), 0o600); err != nil {
		t.Fatal(err)
	}
	if len(old) < 32 {
		t.Fatal("fixture 太短：legacy 必须 ≥32 字节才会被认作可用 key")
	}

	// 前置条件自检：缺陷条件必须真的成立，否则本用例什么也没证明。
	srPath := filepath.Join(keyDir, jwtKeyFilename)
	_, serr := os.Stat(srPath)
	if serr == nil || os.IsNotExist(serr) {
		t.Skipf("缺陷条件不成立：stat(%q) err=%v IsNotExist=%v", srPath, serr, os.IsNotExist(serr))
	}
	t.Logf("前置条件成立：stat(%q) = %v（IsNotExist=false，新位置不可确认）", srPath, serr)

	// 不断言 err：新位置写不进去本来就该报错，本用例只关心旧文件是否被销毁。
	key, err := loadOrCreateJWTKey(keyDir, dataDir)
	t.Logf("loadOrCreateJWTKey: keyLen=%d err=%v", len(key), err)

	if _, statErr := os.Stat(legacy); statErr != nil {
		t.Fatalf("缺陷 C 复现：新位置 stat 报非 NotExist 错误（%v）时旧 JWT key %s 仍被删除 —— "+
			"它可能仍是唯一可用的签名密钥，紧随其后生成的新 key 会让所有已签发 token 失效", serr, legacy)
	}
	t.Logf("OK: 新位置不可确认，legacy %s 已保留", legacy)
}

// TestF124AuthStillRemovesLegacyOnVerifiedMigration 是对照：F86 的意图（新位置
// 状态明确时照常迁移 + 删除）不能因为 C 项的收敛而被回退。
func TestF124AuthStillRemovesLegacyOnVerifiedMigration(t *testing.T) {
	base := t.TempDir()
	keyDir := filepath.Join(base, "keydir")
	dataDir := filepath.Join(base, "datadir")
	if err := os.MkdirAll(keyDir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(dataDir, 0o700); err != nil {
		t.Fatal(err)
	}
	legacy := filepath.Join(dataDir, jwtKeyFilename)
	const old = "F124-legacy-signing-key-material"
	if err := os.WriteFile(legacy, []byte(old), 0o600); err != nil {
		t.Fatal(err)
	}

	key, err := loadOrCreateJWTKey(keyDir, dataDir)
	if err != nil {
		t.Fatalf("正常迁移不应报错: %v", err)
	}
	if string(key) != old {
		t.Fatalf("应沿用旧 key 的内容（否则已签发 token 全失效），得到 %q", string(key))
	}
	if _, err := os.Stat(legacy); !os.IsNotExist(err) {
		t.Fatalf("新位置确认不存在（可迁移）时旧 key 应被删除，Stat err=%v", err)
	}
	if b, err := os.ReadFile(filepath.Join(keyDir, jwtKeyFilename)); err != nil || strings.TrimSpace(string(b)) != old {
		t.Fatalf("新位置应有旧 key 的副本: err=%v", err)
	}
}
