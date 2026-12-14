package server

import (
	"crypto/rand"
	"errors"
	"fmt"
	"log"
	"math/big"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"time"
	"unicode/utf8"

	pgdb "github.com/Autumn-27/artex/db"
	"github.com/golang-jwt/jwt/v5"
	"golang.org/x/crypto/bcrypt"
)

const (
	jwtKeyFilename = "jwt.key"
	authPassKey    = "auth.password_hash"
	jwtTTL         = 7 * 24 * time.Hour
	keyChars       = "abcdefghijklmnopqrstuvwxyzABCDEFGHIJKLMNOPQRSTUVWXYZ0123456789"

	// 下限与 setup 页的前端校验一致——校验只放在前端等于没放，直接打 API 就能
	// 绕过。上限是 bcrypt 的硬限制：超过 72 字节 GenerateFromPassword 会返回
	// ErrPasswordTooLong，提前挡掉好过让用户收到一句含义不明的「密码加密失败」。
	minPasswordRunes = 8
	maxPasswordBytes = 72
	// F402 (B-20): 未认证登录/初始化与改密接口的请求体硬上限，防超大 JSON OOM DoS。
	maxAuthBodyBytes = 64 << 10
)

// errDataSourceUnavailable 是密码相关读操作失败时统一的回复。这些 handler 绝不能
// 把"读不到"当成"没有设置"：authInit 曾因此在数据库报错时放行，让未认证请求覆盖
// 掉已有的管理员密码。
const errDataSourceUnavailable = "数据源暂时不可用，请稍后重试"

// validatePassword 返回空串表示通过，否则返回可直接展示给用户的中文原因。
func validatePassword(pw string) string {
	if utf8.RuneCountInString(pw) < minPasswordRunes {
		return fmt.Sprintf("密码长度至少 %d 位", minPasswordRunes)
	}
	if len(pw) > maxPasswordBytes {
		return fmt.Sprintf("密码长度不能超过 %d 字节", maxPasswordBytes)
	}
	return ""
}

// loadOrCreateJWTKey reads the 32-byte signing key from keyDir/jwt.key. keyDir is
// the project base dir (next to the executable), NOT the browsable workspace root
// (dataDir) — the signing key must never be listable/downloadable via the file
// manager. Legacy installs kept it at dataDir/jwt.key; if present there it is
// migrated (key preserved, so sessions stay valid) and the old copy removed.
// On first run a random key is generated and persisted.
//
// The legacy copy is deleted UNCONDITIONALLY, including when keyDir/jwt.key already
// exists (the previous version only migrated while the new file was missing, so a
// failed delete — or a new key that was created first — left dataDir/jwt.key on
// disk forever, and nothing ever retried: that file is both readable through the
// file manager and a second, fully valid signing key). A delete failure is
// reported, never silently ignored: it is a key-exposure incident.
func loadOrCreateJWTKey(keyDir, dataDir string) ([]byte, error) {
	path := filepath.Join(keyDir, jwtKeyFilename)
	// one-time migration out of the old in-workspace location.
	if legacy := filepath.Join(dataDir, jwtKeyFilename); legacy != path {
		hadLegacy := false
		// newPathUnverified 记录「新位置 stat 失败，且原因不是不存在」——此时既没有
		// 迁移、也无法确认新位置有没有可用 key，旧文件可能仍是唯一一把有效签名密钥。
		newPathUnverified := false
		var rerr error
		if data, rawErr := os.ReadFile(legacy); rawErr == nil {
			hadLegacy = len(strings.TrimSpace(string(data))) >= 32
			// Never overwrite an existing key: replacing it would invalidate every
			// issued token. With both files present we keep the new one and just
			// remove the legacy copy below.
			var serr error
			if _, serr = os.Stat(path); os.IsNotExist(serr) {
				if werr := os.WriteFile(path, data, 0o600); werr != nil {
					return nil, fmt.Errorf("write jwt key: %w", werr)
				}
				log.Printf("[auth] JWT key 已从 %s 迁移到 %s（移出可浏览工作区）", legacy, path)
			} else if serr != nil {
				// fix(F124 C): stat 报的不是「不存在」时，上面既没迁移也没确认新位置，
				// 只说明「问不出来」。此时按下面的判据保留旧文件：删掉它，紧接着的
				// os.ReadFile(path) 一旦也失败就会生成随机新 key —— 已签发 token 全部
				// 立即失效，而这把旧 key 也许还是唯一可用的那一把。
				newPathUnverified = true
				log.Printf("[auth] 警告：无法确认 JWT key 新位置 %s: %v；旧文件 %s 保留不删", path, serr, legacy)
			}
		} else {
			rerr = rawErr
			if !os.IsNotExist(rerr) {
				// Unreadable for any other reason: it may still hold a usable key, so do
				// not pretend it is gone — surface it once and keep starting.
				log.Printf("[auth] 警告：无法读取旧 JWT key %s: %v；请手工确认并删除该文件", legacy, rerr)
			}
		}
		// fix(F86 #6): 只删「确实读到了内容」或「确认它就是不存在的」这两种情况。
		// 原先是无条件 os.Remove：上面那条 !os.IsNotExist(rerr) 分支刚说完
		// 「读不到就保留文件、让操作者手工确认」，紧接着却照样把文件删掉 —— 两者直接
		// 矛盾。删除在权限位被改坏（进程对目录有写权限即可 unlink mode 000 的文件）
		// 或 legacy 是空目录（EISDIR）时都会成功，而注释承诺的正是不要在这种时候销毁
		// 一把可能仍然有效的签名密钥（keyDir/jwt.key 不存在时还会顺带生成新 key，
		// 已签发的 token 全部立即失效）。
		//
		// fix(F124 C): F86 只在【legacy 读不到】时保留文件，却漏了另一半 ——
		// 【新位置 stat 报非 NotExist 错误】时也没有迁移、也无法确认 keyDir/jwt.key
		// 是否存在，旧文件因此可能仍是进程唯一能拿到的签名密钥。此时删掉它，紧接着的
		// os.ReadFile(path) 一旦失败就会生成随机新 key（已签发 token 全部失效）。
		// 所以删除条件收敛为「已确认迁移成功」或「确认它不存在」，即
		// hadLegacy && !newPathUnverified ；hadLegacy 但新位置问不出来 → 保留。
		switch {
		case hadLegacy && !newPathUnverified, os.IsNotExist(rerr):
			if err := os.Remove(legacy); err != nil && !os.IsNotExist(err) {
				return nil, fmt.Errorf("删除旧 JWT key %s 失败（该文件仍可被工作区读取，且仍是有效签名密钥）: %w", legacy, err)
			} else if err == nil && hadLegacy {
				log.Printf("[auth] 旧 JWT key %s 已删除（不再可经工作区读取）", legacy)
			}
		case hadLegacy && newPathUnverified:
			// 读取到了可用长度的旧 key，但新位置的状态未知：保留文件，交给操作者确认
			// （上面已记一条警告）。删除的风险是销毁唯一一把有效签名密钥。
			log.Printf("[auth] 无法确认新位置 %s 的状态，旧 JWT key %s 已保留不删", path, legacy)
		default:
			// 读取失败且原因不是「不存在」：保留文件，交给操作者确认（上面已记一条警告）。
			log.Printf("[auth] 旧 JWT key %s 读取失败，已保留不删（请手工确认后删除）", legacy)
		}
	}
	if data, err := os.ReadFile(path); err == nil && len(strings.TrimSpace(string(data))) >= 32 {
		return []byte(strings.TrimSpace(string(data))), nil
	}
	buf := make([]byte, 32)
	for i := range buf {
		n, err := rand.Int(rand.Reader, big.NewInt(int64(len(keyChars))))
		if err != nil {
			return nil, fmt.Errorf("generate jwt key: %w", err)
		}
		buf[i] = keyChars[n.Int64()]
	}
	if err := os.WriteFile(path, buf, 0600); err != nil {
		return nil, fmt.Errorf("write jwt key: %w", err)
	}
	log.Printf("[auth] 新 JWT key 已写入 %s", path)
	return buf, nil
}

// signJWT issues a 7-day HS256 token for user ARTEX.
func signJWT(key []byte) (string, error) {
	return jwt.NewWithClaims(jwt.SigningMethodHS256, jwt.RegisteredClaims{
		Subject:   "ARTEX",
		ExpiresAt: jwt.NewNumericDate(time.Now().Add(jwtTTL)),
		IssuedAt:  jwt.NewNumericDate(time.Now()),
	}).SignedString(key)
}

// verifyJWT returns true when tokenStr is a valid, non-expired HS256 token.
func verifyJWT(tokenStr string, key []byte) bool {
	t, err := jwt.Parse(tokenStr, func(t *jwt.Token) (any, error) {
		if _, ok := t.Method.(*jwt.SigningMethodHMAC); !ok {
			return nil, fmt.Errorf("unexpected signing method")
		}
		return key, nil
	})
	return err == nil && t.Valid
}

// extractToken reads the JWT from Authorization: Bearer header,
// artex_token cookie, or ?token= query param (for SSE connections).
func extractToken(r *http.Request) string {
	if h := r.Header.Get("Authorization"); strings.HasPrefix(h, "Bearer ") {
		return strings.TrimPrefix(h, "Bearer ")
	}
	if c, err := r.Cookie("artex_token"); err == nil && c.Value != "" {
		return c.Value
	}
	return r.URL.Query().Get("token")
}

// authExemptPaths lists the exact API endpoints that may be reached without a
// JWT (F402 / KNOWN-ISSUES §1.3). Replaces the former `/api/auth/` prefix
// wildcard so `/api/auth/change-password` and any future `/api/auth/*` routes
// require authentication by default.
var authExemptPaths = map[string]bool{
	"/api/auth/status": true,
	"/api/auth/init":   true,
	"/api/auth/login":  true,
	"/api/health":      true,
	"/api/ready":       true,
}

// requireAuth wraps h with JWT validation.
// Only the exact paths in authExemptPaths are exempt.
// /api/ready 必须匿名：探针（外部监控/负载均衡/编排）没有 JWT。它不泄露安装布局
// —— 与 /api/health 用同一个脱敏视图（db 对象只给 state/counts/时间戳，不含
// last_error、host、user、database）。
func (s *Server) requireAuth(h http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if authExemptPaths[r.URL.Path] {
			h.ServeHTTP(w, r)
			return
		}
		tok := extractToken(r)
		if tok == "" {
			writeErr(w, 401, "未授权")
			return
		}
		if !verifyJWT(tok, s.jwtKey) {
			writeErr(w, 401, "token 无效或已过期")
			return
		}
		h.ServeHTTP(w, r)
	})
}

// GET /api/auth/status — reports whether the admin password has been initialised.
// 读失败必须回 503 而不是 initialized:false：前端在 initialized:false 时会把用户
// 送到 /setup 去设置密码（login/page.tsx），把数据库故障包装成 200 等于把用户往
// 覆盖已有密码的路上推。
func (s *Server) authStatus(w http.ResponseWriter, r *http.Request) {
	pg := s.pg(w)
	if pg == nil {
		return
	}
	hash, _, err := pg.GetSetting(authPassKey)
	if err != nil {
		writeErr(w, 503, errDataSourceUnavailable)
		return
	}
	writeJSON(w, 200, map[string]any{
		"initialized":       hash != "",
		"default_task_mode": s.m.DefaultTaskMode(),
	})
}

// POST /api/auth/init — sets the password for the first time; rejected if already set.
func (s *Server) authInit(w http.ResponseWriter, r *http.Request) {
	pg := s.pg(w)
	if pg == nil {
		return
	}
	existing, _, err := pg.GetSetting(authPassKey)
	if err != nil {
		writeErr(w, 503, errDataSourceUnavailable)
		return
	}
	if existing != "" {
		writeErr(w, 403, "密码已设置")
		return
	}
	var req struct {
		Password        string `json:"password"`
		DefaultTaskMode string `json:"default_task_mode"`
	}
	if err := decodeLimited(w, r, &req, maxAuthBodyBytes); err != nil {
		var mbe *http.MaxBytesError
		if errors.As(err, &mbe) {
			writeErr(w, http.StatusRequestEntityTooLarge, "请求体过大")
			return
		}
		writeErr(w, 400, "密码不能为空")
		return
	}
	if req.Password == "" {
		writeErr(w, 400, "密码不能为空")
		return
	}
	if msg := validatePassword(req.Password); msg != "" {
		writeErr(w, 400, msg)
		return
	}
	var requestedMode string
	if rawMode := strings.TrimSpace(req.DefaultTaskMode); rawMode != "" {
		normMode, err := pgdb.NormalizeTaskMode(rawMode)
		if err != nil {
			writeErr(w, 400, "默认任务模式 default_task_mode 无效（仅支持 security 或 general）")
			return
		}
		requestedMode = normMode
	}
	hash, err := bcrypt.GenerateFromPassword([]byte(req.Password), bcrypt.DefaultCost)
	if err != nil {
		writeErr(w, 500, "密码加密失败")
		return
	}
	// 用 INSERT ... ON CONFLICT DO NOTHING 而不是 upsert：上面那次 GetSetting 只是
	// 快速失败路径，真正"仅首次可设"的保证落在主键约束上。bcrypt 要跑几十毫秒，
	// 这期间别的请求完全可能先把密码设好，而读检查本身也可能因故障而失效。
	inserted, err := pg.InsertSettingIfAbsent(authPassKey, string(hash))
	if err != nil {
		writeStoreErrMsg(w, err, "保存失败")
		return
	}
	if !inserted {
		writeErr(w, 403, "密码已设置")
		return
	}
	if requestedMode != "" {
		if err := s.m.SetDefaultTaskMode(requestedMode); err != nil {
			log.Printf("[auth] 初始化保存默认模式 %q 失败: %v", requestedMode, err)
			writeStoreErrMsg(w, err, "保存默认模式失败")
			return
		}
	}
	tok, err := signJWT(s.jwtKey)
	if err != nil {
		writeErr(w, 500, "token 生成失败")
		return
	}
	writeJSON(w, 200, map[string]any{
		"token":             tok,
		"default_task_mode": s.m.DefaultTaskMode(),
	})
}

// POST /api/auth/change-password — changes the admin password. Requires a valid
// token (this route is under /api/auth/* which requireAuth exempts, so the token
// is validated here) AND the current password.
func (s *Server) authChangePassword(w http.ResponseWriter, r *http.Request) {
	pg := s.pg(w)
	if pg == nil {
		return
	}
	if !verifyJWT(extractToken(r), s.jwtKey) {
		writeErr(w, 401, "未授权")
		return
	}
	var req struct {
		OldPassword string `json:"old_password"`
		NewPassword string `json:"new_password"`
	}
	if err := decodeLimited(w, r, &req, maxAuthBodyBytes); err != nil {
		var mbe *http.MaxBytesError
		if errors.As(err, &mbe) {
			writeErr(w, http.StatusRequestEntityTooLarge, "请求体过大")
			return
		}
		writeErr(w, 400, "请求格式错误")
		return
	}
	if req.NewPassword == "" {
		writeErr(w, 400, "新密码不能为空")
		return
	}
	if msg := validatePassword(req.NewPassword); msg != "" {
		writeErr(w, 400, msg)
		return
	}
	hash, ok, err := pg.GetSetting(authPassKey)
	if err != nil {
		writeErr(w, 503, errDataSourceUnavailable)
		return
	}
	if !ok || hash == "" {
		writeErr(w, 403, "密码未初始化，请先设置密码")
		return
	}
	if err := bcrypt.CompareHashAndPassword([]byte(hash), []byte(req.OldPassword)); err != nil {
		writeErr(w, 401, "当前密码错误")
		return
	}
	newHash, err := bcrypt.GenerateFromPassword([]byte(req.NewPassword), bcrypt.DefaultCost)
	if err != nil {
		writeErr(w, 500, "密码加密失败")
		return
	}
	if err := pg.SetSetting(authPassKey, string(newHash)); err != nil {
		writeStoreErrMsg(w, err, "保存失败")
		return
	}
	writeJSON(w, 200, map[string]any{"ok": true})
}

// POST /api/auth/login — validates username/password and returns a JWT.
func (s *Server) authLogin(w http.ResponseWriter, r *http.Request) {
	pg := s.pg(w)
	if pg == nil {
		return
	}
	var req struct {
		Username string `json:"username"`
		Password string `json:"password"`
	}
	if err := decodeLimited(w, r, &req, maxAuthBodyBytes); err != nil {
		var mbe *http.MaxBytesError
		if errors.As(err, &mbe) {
			writeErr(w, http.StatusRequestEntityTooLarge, "请求体过大")
			return
		}
		writeErr(w, 400, "请求格式错误")
		return
	}
	if req.Username != "ARTEX" {
		writeErr(w, 401, "用户名或密码错误")
		return
	}
	hash, ok, err := pg.GetSetting(authPassKey)
	if err != nil {
		writeErr(w, 503, errDataSourceUnavailable)
		return
	}
	if !ok || hash == "" {
		writeErr(w, 403, "密码未初始化，请先设置密码")
		return
	}
	if err := bcrypt.CompareHashAndPassword([]byte(hash), []byte(req.Password)); err != nil {
		writeErr(w, 401, "用户名或密码错误")
		return
	}
	tok, err := signJWT(s.jwtKey)
	if err != nil {
		writeErr(w, 500, "token 生成失败")
		return
	}
	writeJSON(w, 200, map[string]any{"token": tok})
}
