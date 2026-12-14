package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/Autumn-27/artex/config"
)

// =====================================================================
// F149 · 缺陷 3（R94 M2）：Docker 里 jwt.key 的位置不一致
//
// R94 原文：「cmd/artex/main.go:128 传 keyDir=config.BaseDir() = 可执行文件目录 /app，
// 而 Dockerfile:41 / docker-compose.yml:39 均记 jwt.key 持久化点为 /app/data。
// 两 Dockerfile 无 USER（root 运行）→ 无即时启动失败，但容器重建即丢 key →
// 全部已签发 token 失效（与 compose「容器重建也不丢」矛盾）」。
//
// 修法（见 main.go resolveKeyDir 的长注释）：**不动**默认 keyDir。改成 dataDir 有两个
// 已证实的硬伤——dataDir 是经 /api/workspace 暴露的可浏览工作区（F86/F124 的密钥泄漏
// 面），且会绕过 server/auth.go 的 legacy 迁移、令既有部署的已签发 token 全部失效
// （已用真实 loadOrCreateJWTKey 实测：legacy 关系成立时沿用旧 key，keyDir==dataDir
// 时不沿用）。容器那条路径改由**持久化 /app** 解决：镜像声明
// VOLUME ["/app/data", "/app/jwt.key"]，Docker 建匿名卷并跨容器重建保留。
//
// 所以这里钉三件事：默认行为不变、逃生口可用、Docker/compose 配置与 keyDir 一致。
// =====================================================================

// TestF149ResolveKeyDirDefaultUnchanged 钉住默认行为与修复前**逐字一致**：
// 未设 ARTEX_KEY_DIR 时返回 config.BaseDir() 的绝对路径。
func TestF149ResolveKeyDirDefaultUnchanged(t *testing.T) {
	t.Setenv("ARTEX_KEY_DIR", "")
	got := resolveKeyDir()
	want := mustAbs(t, config.BaseDir())
	if got != want {
		t.Fatalf("默认 keyDir 必须仍是 BaseDir()=%q，得到 %q", want, got)
	}
	if got == "." || got == "" {
		t.Fatalf("keyDir 不应退化成相对路径: %q", got)
	}
	t.Logf("默认 keyDir=%s（与 BaseDir() 一致，未变）", got)
}

// TestF149ResolveKeyDirDefaultIsNotWorkspaceRoot 记录「不把密钥放进 dataDir」这个决策：
// 默认 keyDir 必须与 dataDir（可浏览工作区根）不同。
func TestF149ResolveKeyDirDefaultIsNotWorkspaceRoot(t *testing.T) {
	t.Setenv("ARTEX_KEY_DIR", "")
	got := resolveKeyDir()
	dataDir := mustAbs(t, filepath.Join(config.BaseDir(), "data"))
	if got == dataDir {
		t.Fatalf("默认 keyDir 不得等于 dataDir（jwt.key 会变成可经 /api/workspace 下载）: %s", got)
	}
	t.Logf("keyDir=%s ≠ dataDir=%s（密钥不在可浏览工作区内）", got, dataDir)
}

// TestF149ResolveKeyDirEnvOverride 钉住逃生口：ARTEX_KEY_DIR 优先，且容忍空白。
// 这是给「/app 只读、密钥要落别处」的部署（例如日后加非 root USER）准备的。
func TestF149ResolveKeyDirEnvOverride(t *testing.T) {
	override := t.TempDir()
	t.Setenv("ARTEX_KEY_DIR", override)
	if got := resolveKeyDir(); got != override {
		t.Fatalf("ARTEX_KEY_DIR 应优先，期望 %q，得到 %q", override, got)
	}
	// 前后空白要容忍（env 文件/编排里很容易带进来）。
	t.Setenv("ARTEX_KEY_DIR", "  "+override+"  ")
	if got := resolveKeyDir(); got != override {
		t.Fatalf("ARTEX_KEY_DIR 的空白应被裁剪，期望 %q，得到 %q", override, got)
	}
	// 纯空白退回默认，而不是把 keyDir 设成 "   "（那会让 jwt.key 落到 CWD 下的怪目录）。
	t.Setenv("ARTEX_KEY_DIR", "   ")
	if got := resolveKeyDir(); got != mustAbs(t, config.BaseDir()) {
		t.Fatalf("纯空白 ARTEX_KEY_DIR 应退回默认，得到 %q", got)
	}
}

func mustAbs(t *testing.T, p string) string {
	t.Helper()
	a, err := filepath.Abs(p)
	if err != nil {
		t.Fatal(err)
	}
	return a
}

// activeYAML 返回去掉注释与空行后的生效配置文本。
// 只有"生效的行"才该被判定——解释性注释里引用坏写法（例如为了说明为什么不能那样绑）
// 不应被当成配置错误，否则这条守卫会逼着注释含糊其辞。
func activeYAML(s string) string {
	var kept []string
	for _, l := range strings.Split(s, "\n") {
		trimmed := strings.TrimSpace(l)
		if trimmed == "" || strings.HasPrefix(trimmed, "#") {
			continue
		}
		kept = append(kept, trimmed)
	}
	return strings.Join(kept, "\n")
}

// TestF149DockerPersistsJWTKeyLocation 是缺陷 3 + F402 (B-10) 的验收点：
//  1. JWT 签名密钥必须落在持久化卷中（且不得落在可经 /api/workspace 浏览的 /app/data 里）；
//  2. Docker VOLUME 声明永远挂载为目录而非普通文件，声明 VOLUME ["/app/jwt.key"] 会导致
//     auth.go 读写 /app/jwt.key 报 EISDIR 而直接启动崩溃（B-10）。因此镜像通过
//     ENV ARTEX_KEY_DIR=/app/keys 指向独立目录卷 VOLUME ["/app/data", "/app/keys"]。
func TestF149DockerPersistsJWTKeyLocation(t *testing.T) {
	// go test 的 CWD 是包目录(cmd/artex)，仓库根在上两级。
	repo := filepath.Join("..", "..")

	const wantEnv = `ENV ARTEX_KEY_DIR=/app/keys`
	const wantVOLUME = `VOLUME ["/app/data", "/app/keys"]`
	for _, f := range []string{"Dockerfile", "Dockerfile.source"} {
		body, err := os.ReadFile(filepath.Join(repo, f))
		if err != nil {
			t.Fatalf("读取 %s: %v", f, err)
		}
		text := string(body)
		if !strings.Contains(text, wantEnv) {
			t.Errorf("%s 必须设置 %s 将 jwt.key 放入独立密钥目录卷", f, wantEnv)
		}
		if !strings.Contains(text, wantVOLUME) {
			t.Errorf("%s 必须把 /app/keys 目录卷声明为持久化卷（避免容器重建丢 key 且避免 /app/jwt.key EISDIR）\n"+
				"期望包含: %s\n当前 VOLUME 行: %s", f, wantVOLUME, volLine(text))
		}
		if strings.Contains(volLine(text), "/app/jwt.key") {
			t.Errorf("%s 的 VOLUME 不得直接声明文件路径 /app/jwt.key（Docker 会挂载成空目录导致 EISDIR）: %s", f, volLine(text))
		}
	}

	compose, err := os.ReadFile(filepath.Join(repo, "docker-compose.yml"))
	if err != nil {
		t.Fatalf("读取 docker-compose.yml: %v", err)
	}
	cs := string(compose)
	active := activeYAML(cs)

	// 生效配置里不得出现这两个绑定：
	//  · /app/data/jwt.key      → 与 keyDir 不符；放入可浏览工作区存在泄漏风险。
	//  · ./jwt.key:/app/jwt.key → 宿主机没有该文件时 Docker 会建一个空目录顶上去导致 EISDIR。
	for _, bad := range []string{"/app/data/jwt.key", "./jwt.key:/app/jwt.key"} {
		if strings.Contains(active, bad) {
			t.Errorf("docker-compose.yml 的生效配置里出现了 %q：与 keyDir 不符，"+
				"或会让宿主机缺文件时被 Docker 建成空目录、导致容器启动即失败", bad)
		}
	}
}

// volLine 取第一个 VOLUME 行，便于报错时定位。
func volLine(s string) string {
	for _, l := range strings.Split(s, "\n") {
		if strings.HasPrefix(strings.TrimSpace(l), "VOLUME") {
			return strings.TrimSpace(l)
		}
	}
	return "<无 VOLUME 行>"
}
