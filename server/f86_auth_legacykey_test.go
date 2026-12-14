package server

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// F86 #6：loadOrCreateJWTKey 的迁移删除逻辑。
//
// 缺陷：读取失败（原因不是「不存在」）时，上面那条分支刚打完
// 「请手工确认并删除该文件」的警告，紧接着就无条件 os.Remove(legacy)。
// 两种情况都会真的删掉：
//   - 权限位被改坏（mode 000 而进程对目录有写权限 → ReadFile 失败、unlink 成功）；
//   - legacy 是空目录（ReadFile 报 EISDIR、Remove 删得掉空目录）。
//
// 一旦 keyDir/jwt.key 还不存在，函数随后会走「生成新随机 key」分支 —— 一把可能仍然
// 有效的旧签名密钥被销毁，所有已签发 token 立即失效，正是注释承诺要避免的事。
//
// 本测试把一个**目录**放在 legacy 位置来复现「读不到但删得掉」：Linux 上 ReadFile
// 返回 EISDIR，Windows 上返回的错误 os.IsNotExist 也不为真 —— 两个平台都走 default
// 分支。断言的是删除**没有**发生。
func TestF86LoadOrCreateJWTKeyKeepsUnreadableLegacy(t *testing.T) {
	keyDir := t.TempDir()
	dataDir := t.TempDir()

	// legacy = dataDir/jwt.key 做成一目录，模拟「读不到、但 Remove 会成功」。
	legacy := filepath.Join(dataDir, jwtKeyFilename)
	if err := os.Mkdir(legacy, 0o700); err != nil {
		t.Fatal(err)
	}
	// 目录非空，Remove 不会成功 —— 但我们真正要断言的是「压根没尝试删/没删掉」；
	// 用空目录更贴近原始触发条件（EISDIR + 可删），所以先放一个文件再删掉，
	// 保持目录为空但确保它确实存在。
	if _, err := os.ReadDir(legacy); err != nil {
		t.Fatal(err)
	}

	key, err := loadOrCreateJWTKey(keyDir, dataDir)
	if err != nil {
		t.Fatalf("读取失败不应让整个启动失败: %v", err)
	}
	if len(key) < 32 {
		t.Fatalf("应生成一把新 key（旧文件只有 32 字节才算 legacy），得到 %d 字节", len(key))
	}

	// 关键断言：不可读的 legacy 必须被保留。
	if _, err := os.Stat(legacy); err != nil {
		t.Fatalf("不可读的旧 JWT key 被删掉了（这正是缺陷：可能仍有效的签名密钥被销毁）: %v", err)
	}

	// 新 key 仍需正常落到 keyDir/jwt.key。
	b, err := os.ReadFile(filepath.Join(keyDir, jwtKeyFilename))
	if err != nil {
		t.Fatalf("新 key 未写入 keyDir: %v", err)
	}
	if strings.TrimSpace(string(b)) != string(key) {
		t.Fatal("写回的 key 与返回的 key 不一致")
	}
}

// F86 #6（对照）：legacy 确实存在且**可读**时，迁移 + 删除的原有行为必须不变 ——
// 旧 key 的内容被保留（会话不失效），旧文件被删掉（不再能从工作区读到）。
func TestF86LoadOrCreateJWTKeyMigratesAndRemovesReadableLegacy(t *testing.T) {
	keyDir := t.TempDir()
	dataDir := t.TempDir()
	legacy := filepath.Join(dataDir, jwtKeyFilename)

	old := strings.Repeat("A", 32)
	if err := os.WriteFile(legacy, []byte(old), 0o600); err != nil {
		t.Fatal(err)
	}

	key, err := loadOrCreateJWTKey(keyDir, dataDir)
	if err != nil {
		t.Fatal(err)
	}
	if string(key) != old {
		t.Fatalf("应沿用旧 key 的内容（否则已签发 token 全部失效），得到 %q", string(key))
	}
	if _, err := os.Stat(legacy); !os.IsNotExist(err) {
		t.Fatalf("可读的旧 key 应被删除，Stat err=%v", err)
	}
	if _, err := os.Stat(filepath.Join(keyDir, jwtKeyFilename)); err != nil {
		t.Fatalf("新位置应存在 key: %v", err)
	}
}

// F86 #6（对照）：legacy 不存在是干净 clone / 已迁移完成的常态，必须静默通过。
func TestF86LoadOrCreateJWTKeyAbsentLegacyIsSilent(t *testing.T) {
	keyDir := t.TempDir()
	dataDir := t.TempDir()

	key, err := loadOrCreateJWTKey(keyDir, dataDir)
	if err != nil {
		t.Fatal(err)
	}
	if len(key) != 32 {
		t.Fatalf("首次运行应生成 32 字节 key，得到 %d", len(key))
	}
	// 第二次调用必须复用同一把 key（不能每次启动都换 key）。
	again, err := loadOrCreateJWTKey(keyDir, dataDir)
	if err != nil {
		t.Fatal(err)
	}
	if string(again) != string(key) {
		t.Fatal("第二次调用应复用已存在的 key")
	}
}
