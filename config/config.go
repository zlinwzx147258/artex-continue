// Package config loads runtime configuration from a JSON file, with environment
// variables taking precedence. Currently it carries the PostgreSQL connection.
package config

import (
	"bytes"
	"encoding/json"
	"fmt"
	"log"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"sync"
)

// Database is the PostgreSQL connection config. Either set DSN directly, or set
// the component fields and a DSN is assembled from them.
type Database struct {
	DSN      string `json:"dsn"`
	Host     string `json:"host"`
	Port     int    `json:"port"`
	User     string `json:"user"`
	Password string `json:"password"`
	DBName   string `json:"dbname"`
	SSLMode  string `json:"sslmode"`

	// AutoCreate opts in to "the target database does not exist ⇒ CREATE DATABASE
	// it" at startup (db.ensureDatabase). Absent/false is the default and means
	// fail-closed: a missing database is reported, never conjured.
	//
	// Why the safe value is the default (F158): a typed-wrong `dbname` used to be
	// indistinguishable from a first-ever deployment. The process created an empty
	// database, applied the idempotent schema to it and came up "healthy" while the
	// real data sat untouched in the database the operator meant to name — no error,
	// no log line, so the only visible symptom was "all my data is gone". Naming the
	// target database is a configuration act; silently inventing one on a typo is
	// the kind of convenience that costs an outage. See ARTEX_PG_AUTO_CREATE /
	// AutoCreateDatabase for the opt-in, and db.ensureDatabase for the loud warning
	// the opt-in produces.
	AutoCreate bool `json:"auto_create"`
}

// Config is the on-disk config file shape.
type Config struct {
	Database Database `json:"database"`
	SkillDir string   `json:"skill_dir"`

	// Integrity is the startup process-integrity policy (F153). Windows-only; it
	// exists on every platform so a shared config.json still parses off Windows.
	//
	//	"current" / "" (default) — leave the inherited level alone. Combined with
	//	    the startup self-check, which warns when the process is below Medium.
	//	"medium" — if the process is below Medium, try to raise it; if raising
	//	    fails, report loudly (raising needs SeTcbPrivilege, so it normally
	//	    fails for a non-elevated Low process).
	//	"low" — lower the process to Low, sandboxing the worker shells. This
	//	    deliberately costs the workers the abilities listed in the startup
	//	    warning (writes to Medium locations, cross-process write access/UAC
	//	    virtualization), so enable it only when that is the intent.
	//
	// Unrecognised values are rejected (not silently ignored) by the caller's
	// policy parser — a typo in a security setting must not mean "do nothing".
	Integrity string `json:"integrity"`

	// DefaultTaskMode is the initial default task mode ("general" | "security" | "")
	// used before the user persists default_task_mode in PostgreSQL settings (via
	// first-run /setup or PUT /api/settings). Precedence:
	//   env ARTEX_DEFAULT_MODE  >  config file (default_task_mode)  >  ""
	// Empty means unset (Manager.DefaultTaskMode falls back to "security").
	DefaultTaskMode string `json:"default_task_mode,omitempty"`
}

// BaseDir is the directory that anchors all runtime artifacts (config.json and
// the data/ store). It is the directory the running binary lives in, so a
// distributed executable keeps its files next to itself on any OS (Windows,
// Linux, …) regardless of the working directory it is launched from.
//
// When launched via `go run`, the binary is throwaway: it sits either in a temp
// build dir (cache miss → fresh link) OR straight inside the Go build cache
// (cache hit → run from $GOCACHE/.../...-d). We detect both and fall back to the
// current working directory so dev artifacts (data/, transcripts) and config
// resolve against the project dir, not the throwaway binary's location.
func BaseDir() string {
	exe, err := os.Executable()
	if err != nil {
		return "."
	}
	dir := filepath.Dir(exe)
	if isGoRunDir(dir) {
		return "." // throwaway `go run` binary → use CWD
	}
	return dir
}

// isGoRunDir reports whether dir is where `go run` parked its executable: under
// the system temp dir (cache miss), or anywhere inside a Go build cache
// (…/go-build/…, the cache-hit case — NOT under os.TempDir(), which is why the
// old temp-only check failed intermittently). In both cases the binary is
// throwaway, so config/data must resolve against the CWD.
func isGoRunDir(dir string) bool {
	if tmp := os.TempDir(); tmp != "" {
		if rel, err := filepath.Rel(tmp, dir); err == nil && rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
			return true
		}
	}
	for _, seg := range strings.Split(filepath.ToSlash(dir), "/") {
		if seg == "go-build" {
			return true
		}
	}
	return false
}

// Path returns the config file path. Resolution order:
//  1. env ARTEX_CONFIG (explicit override)
//  2. ./config.json in the current working directory (running from the project
//     dir — robust no matter where `go run` placed the temp/cached binary)
//  3. config.json next to the executable (a distributed binary keeps it beside)
//
// The first existing file wins. If none exist, the CWD path is returned so the
// "not found" message points at the project dir the user most likely expected.
func Path() string {
	if v := strings.TrimSpace(os.Getenv("ARTEX_CONFIG")); v != "" {
		return v
	}
	var candidates []string
	if cwd, err := os.Getwd(); err == nil {
		candidates = append(candidates, filepath.Join(cwd, "config.json"))
	}
	candidates = append(candidates, filepath.Join(BaseDir(), "config.json"))
	for _, c := range candidates {
		if _, err := os.Stat(c); err == nil {
			return c
		}
	}
	return candidates[0]
}

// Load reads and parses the config file, then applies environment overrides
// carried on Config (currently ARTEX_DEFAULT_MODE). A missing/unreadable file
// yields a zero file-backed Config (so callers fall back to defaults and env
// overrides still take effect) rather than an error.
//
// A file that exists but does not parse also yields a zero file-backed Config
// (callers rely on that), but it is reported — see warnBadConfig for why it is
// both loud and once-per-path rather than per call.
func Load() Config {
	var c Config
	path := Path()
	b, err := os.ReadFile(path)
	if err == nil {
		if err := json.Unmarshal(b, &c); err != nil {
			warnBadConfig(path, err)
		}
	}
	if mode, ok := normalizeDefaultTaskMode(c.DefaultTaskMode); ok {
		c.DefaultTaskMode = mode
	} else {
		warnBadDefaultTaskMode("配置文件 "+path+" (default_task_mode)", c.DefaultTaskMode)
		c.DefaultTaskMode = ""
	}
	if rawEnv := strings.TrimSpace(os.Getenv(defaultTaskModeEnv)); rawEnv != "" {
		if mode, ok := normalizeDefaultTaskMode(rawEnv); ok {
			c.DefaultTaskMode = mode
		} else {
			warnBadDefaultTaskMode("环境变量 "+defaultTaskModeEnv, rawEnv)
		}
	}
	return c
}

// warnBadConfig reports an unparseable config file.
//
// Why here at all: the error used to be discarded, so a syntactically broken file
// (stray comma, `"port":"5432"`) or a field type mismatch silently produced a ZERO
// Config. The caller then failed with "未找到数据库配置 … 请创建该配置文件" — blaming a
// missing file for a file that is present and broken, while the real cause never
// reached the logs.
//
// Why once per path: Load is called repeatedly (PostgresDSN once at startup, but
// SkillDir on every call), so an unconditional log line would repeat forever. The
// message is emitted the first time each distinct path fails.
func warnBadConfig(path string, err error) {
	warnedConfigMu.Lock()
	defer warnedConfigMu.Unlock()
	if warnedConfigPaths[path] {
		return
	}
	if warnedConfigPaths == nil {
		warnedConfigPaths = map[string]bool{}
	}
	warnedConfigPaths[path] = true
	log.Printf("[config] 配置文件 %s 解析失败，将按空配置处理（这会让「未找到数据库配置」的报错指向错误的根因）：%v", path, err)
}

// warnedConfigPaths tracks which config paths already produced a parse warning.
// Load is not documented as goroutine-safe, but it is reachable from several
// goroutines (SkillDir → wireAgentAugment), so the map is guarded.
var (
	warnedConfigMu    sync.Mutex
	warnedConfigPaths = map[string]bool{}

	warnedDefaultModeMu   sync.Mutex
	warnedDefaultModeKeys = map[string]bool{}
)

// defaultTaskModeEnv is the environment override for Config.DefaultTaskMode.
const defaultTaskModeEnv = "ARTEX_DEFAULT_MODE"

// normalizeDefaultTaskMode trims and lowercases raw and accepts "", "general",
// or "security". Any other non-empty string returns ("", false).
func normalizeDefaultTaskMode(raw string) (string, bool) {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case "":
		return "", true
	case "general":
		return "general", true
	case "security":
		return "security", true
	default:
		return "", false
	}
}

// warnBadDefaultTaskMode reports an unrecognised default task mode once per
// (source, raw value) pair so repeated Load() calls do not spam logs.
func warnBadDefaultTaskMode(source, raw string) {
	key := source + "\x00" + raw
	warnedDefaultModeMu.Lock()
	defer warnedDefaultModeMu.Unlock()
	if warnedDefaultModeKeys[key] {
		return
	}
	if warnedDefaultModeKeys == nil {
		warnedDefaultModeKeys = map[string]bool{}
	}
	warnedDefaultModeKeys[key] = true
	log.Printf("[config] %s 中的默认模式 %q 无效（仅支持 general / security），已忽略", source, raw)
}

// DefaultTaskMode returns the configured initial default task mode ("general" |
// "security" | "") with precedence:
//
//	env ARTEX_DEFAULT_MODE  >  config file (default_task_mode)  >  ""
//
// Invalid non-empty values are logged once and ignored. An empty return value
// means unset (Manager.DefaultTaskMode falls back to "security").
func DefaultTaskMode() string {
	return Load().DefaultTaskMode
}

// SkillDir returns the skill root directory with precedence:
//
//	env ARTEX_SKILL_DIR  >  config file (skill_dir)  >  BaseDir()/skills
//
// The directory is created if it does not exist.
func SkillDir() string {
	var d string
	if v := strings.TrimSpace(os.Getenv("ARTEX_SKILL_DIR")); v != "" {
		d = v
	} else if v := strings.TrimSpace(Load().SkillDir); v != "" {
		d = v
	} else {
		d = filepath.Join(BaseDir(), "skills")
	}
	// audit: the error was discarded and the path was returned anyway. A skill
	// directory under an unwritable parent, an illegal path, or a file in the way
	// left callers scanning a directory that does not exist, with no signal.
	// Creation stays best-effort (the caller may not need skills), but a failure
	// is now reported instead of being mistaken for "ready".
	if err := os.MkdirAll(d, 0o755); err != nil {
		log.Printf("[config] 技能目录 %s 创建失败（技能可能不可用）：%v", d, err)
	}
	return d
}

// Integrity returns the requested process-integrity policy (F153) with precedence:
//
//	env ARTEX_INTEGRITY  >  config file (integrity)  >  "" (meaning "current")
//
// The raw string is returned unvalidated on purpose: config.go stays free of the
// platform-specific vocabulary, and the caller owns both interpreting the value and
// rejecting a typo. An empty result means "leave the process alone".
func Integrity() string {
	if v := strings.TrimSpace(os.Getenv("ARTEX_INTEGRITY")); v != "" {
		return v
	}
	return strings.TrimSpace(Load().Integrity)
}

// AutoCreateDatabase reports whether startup may CREATE the target database when it
// does not exist (F158), with precedence:
//
//	env ARTEX_PG_AUTO_CREATE  >  config file (database.auto_create)  >  false
//
// The default is FALSE — fail-closed. db.ensureDatabase used to create the database
// unconditionally, which made a mistyped `dbname` start the service against a
// brand-new empty database: the schema is idempotent, so the process booted
// "successfully", reported nothing, and the operator's real data appeared to have
// vanished. Automatic creation is only ever wanted on a first-time bootstrap
// (a fresh cluster / a Docker volume that has never been initialised), which is a
// one-off act an operator can opt into; a typo is not. Opting in is therefore
// explicit, and db.ensureDatabase logs a loud line naming the database it creates
// so an opt-in deployment still leaves a trace.
//
// Accepted truthy values: "1" / "true" (case-insensitive). Anything else — including
// an unparseable value and the empty string — means false, so a blank or malformed
// env var can never switch database creation ON by accident.
func AutoCreateDatabase() bool {
	if raw, ok := os.LookupEnv(autoCreateEnv); ok {
		switch strings.ToLower(strings.TrimSpace(raw)) {
		case "1", "true":
			return true
		case "":
			// Treated as unset so a blank env var does not shadow the config file.
		default:
			return false
		}
	}
	return Load().Database.AutoCreate
}

// autoCreateEnv is the environment override for Database.AutoCreate. It follows the
// ARTEX_PG_* convention of the other PostgreSQL knobs (ARTEX_PG_DSN,
// ARTEX_PG_MAX_OPEN_CONNS, ARTEX_PG_APP_NAME).
const autoCreateEnv = "ARTEX_PG_AUTO_CREATE"

// PostgresDSN resolves the connection string with precedence:
//
//	env ARTEX_PG_DSN  >  config file (database.dsn, or assembled from fields)
//
// There is NO built-in fallback: when neither source supplies a database config,
// it returns an error naming the config path it inspected, so startup fails loudly
// instead of silently connecting to a wrong default. source describes where the
// DSN came from (for startup logging).
func PostgresDSN() (dsn, source string, err error) {
	if v := strings.TrimSpace(os.Getenv("ARTEX_PG_DSN")); v != "" {
		return v, "环境变量 ARTEX_PG_DSN", nil
	}
	db := Load().Database
	if d := strings.TrimSpace(db.DSN); d != "" {
		return d, "配置文件 " + Path() + " (database.dsn)", nil
	}
	if db.Host != "" || db.DBName != "" || db.User != "" {
		return db.buildDSN(), "配置文件 " + Path() + " (database 字段)", nil
	}
	return "", "", fmt.Errorf("未找到数据库配置：环境变量 ARTEX_PG_DSN 未设置，且配置文件 %s 未提供 database（dsn 或 host/user/dbname）。请创建该配置文件或设置环境变量后重试", Path())
}

func (d Database) buildDSN() string {
	host := d.Host
	if host == "" {
		host = "127.0.0.1"
	}
	port := d.Port
	if port == 0 {
		port = 5432
	}
	ssl := d.SSLMode
	if ssl == "" {
		ssl = "disable"
	}
	u := url.URL{
		Scheme: "postgres",
		Host:   host + ":" + strconv.Itoa(port),
		Path:   "/" + d.DBName,
	}
	if d.User != "" {
		if d.Password != "" {
			u.User = url.UserPassword(d.User, d.Password)
		} else {
			u.User = url.User(d.User)
		}
	}
	u.RawQuery = url.Values{"sslmode": {ssl}}.Encode()
	return u.String()
}

// RedactedMask 是脱敏后替换掉的字面量。与 notify.MaskedPrefix 不同：这里的值只用于
// 日志/报错文字，永远不会被回填到配置里，所以用固定常量而不带末位提示。
const RedactedMask = "****"

// redactEmbeddedDepth 是【历史遗留常量】，不再参与判定。它原本被当作「字符串内嵌
// 解码层数」的闸门，实际收到的是 redactAny 的**结构化递归深度**（每下钻一层 map/slice
// 就 +1）——而 redactEmbedded 自身不做任何递归（真正的嵌套解读在 redactText 的
// 正则里），于是 `depth >= 3` 等价于「字符串处在结构第 3 层及以下就完全不做文本
// 掩码」。日志最常见的形态恰好命中该深度：{"messages":[{"role":"user","content":
// "password=xxx"}]} 里 content 位于 map0→slice1→map2→值3，sensitiveKey("content")
// 为 false，凭据就原样进了日志与 /logs 页面（OCR 缺陷 config.go:509）。
// 保留了常量只为不改动既有引用；新增代码不要再用它做深度判断。
const redactEmbeddedDepth = 3

// redactAnyDepth 限制结构化值的递归层数，防御构造出来的超深 JSON。
const redactAnyDepth = 12

// redactExactKeyNames 里是「键名本身就等于这个名字」就算敏感的情况（比较前会先
// 去掉分隔符并转小写，所以 x-api-key / X_API_KEY / apiKey 命中同一条）。
//
// 为什么 key/pass 这类短名只能精确匹配、不能做后缀匹配：`tool_key`、`agent_key`、
// `asset key`、`bypass`、`compass` 都会被子串规则误伤，把有用的诊断信息打掉。
// `nkey` 刻意不在表内：它是 companies.nkey —— 公司名的归一化形式（见 db/companies.go），
// 与凭据无关，打掉只会让日志里认不出是哪家公司。
// `bearer` is here because a config/query key literally named `bearer` holds a
// bearer token; `authentication` because it is the other name for the
// Authorization material. Both are exact-only matches on purpose:
// `authentication_method` normalizes to "authenticationmethod", which matches
// neither the exact name nor any suffix, so that config name keeps showing its
// value (`password`, `jwt`, ...) in the log. The trade-off accepted for
// `authentication` is that a *value* under a bare `authentication` key
// (`{"authentication":"jwt"}`) is masked as if it were a credential — erring
// toward masking a synonym of `authorization` is the safe direction.
var redactExactKeyNames = map[string]bool{
	"auth": true, "authorization": true, "authentication": true,
	"cookie": true, "setcookie": true,
	"token": true, "pwd": true, "passwd": true, "pass": true,
	"key": true, "keys": true, "apikey": true,
	"dsn": true, "jwt": true, "proxy": true, "bearer": true,
	"secret": true, "secrets": true, "secretkeys": true,
	"mihomosecret": true, "subscriptionurl": true,
	"credential": true, "credentials": true,
}

// redactKeySuffixes 是「键名以它结尾」就算敏感的后缀。这些都是**不会**出现在
// 非凭据键名里的完整词，所以后缀匹配是安全的：`output_tokens`/`max_tokens`/
// `token_profiles` 以 tokens 结尾、不加 s 的后缀匹配不到；`password_policy` 也
// 匹配不到 password 的任何后缀（它以 policy 结尾）。
//
// `pwd` / `pass` / `passphrase` / `jwtkey` 是 R10 实测漏网的键名（`mysql_pwd`、
// `root_pass`、`user_pass`、`jwt_key`）。`pass` 是唯一会和普通英文词撞车的后缀，
// 由 sensitiveKey 里的 benignPassWord 例外表挡住 `bypass` / `compass`。
var redactKeySuffixes = []string{
	"apikey", "apisecret", "accesskey", "privatekey", "secretkey", "signingkey",
	"encryptionkey", "consumerkey", "sessionkey", "pkey", "jwtkey",
	"accesstoken", "refreshtoken", "idtoken", "sessiontoken", "authtoken",
	"bearertoken", "csrftoken", "clientsecret", "appsecret",
	"password", "passwd", "pwd", "pass", "passphrase", "secret", "secrets",
	"token", "authorization", "auth",
	"cookie", "cookies", "credential", "credentials", "jwt", "dsn", "private",
	// Password *hashes* are credentials too: a leaked bcrypt/argon2 hash is an
	// offline-crackable credential, while `password_policy` (which ends in
	// "policy") stays untouched by design.
	"passwordhash", "passwdhash", "pwhash",
	// [R55 §2.2(b) 复核] 复数形态的凭据名。它们此前两边都漏：exact 表只收单数，
	// 后缀表也没有复数拼写，于是 normalizeKey 后的 "apikeys" / "pemkeys" 既不等于
	// 任何 exact 名、也不以任何后缀结尾 → 值（含其对象元素数组）原样进日志。
	// R55 举的 `{"tokens":[{"v":"SECRET"}]}` / `{"api_keys":[{"v":…}]}` 属于这一类。
	//
	// 为什么不在这些后缀上再叠一层「去掉复数 s」的通用规则：`tokens` 必须保持
	// benign —— 它是 token 计数（TaskTotalDTO.Tokens、db/task_archives.go 的
	// stats["tokens"]），打掉它会把用量统计从日志里抹掉，而条带正则的
	// TestSensitiveKeyPrecision 明确钉住 `tokens` 不敏感。逐词补复数只覆盖凭据名，
	// 不会波及 `*_tokens` / `*_keys` 这类计数与标识键。
	//
	// `key`/`keys` 单复数都在 exact 表里，这里不重复。
	"apikeys", "accesstokens", "refreshtokens", "authtokens",
	"pemkeys", "secretkeys", "privatekeys", "authkeys",
	"passwords", "passwds", "userpasswords", "appsecrets", "clientsecrets",
	"subscriptionurl",
}

// redactBenignPassWords are the only words allowed to end in "pass" without
// being treated as a credential by the `*pass` rule below. They are ordinary
// English words that occur as real config/flag names (`bypass` in guard,
// `compass` in asset scans), so masking them would delete diagnostics.
// Matching is suffix-based so `no_bypass` / `bypass_scope`... stay intact:
// only a name that *ends* in one of these words is exempt.
var redactBenignPassWords = []string{
	"bypass", "compass", "surpass", "overpass", "underpass", "repass",
}

// benignPassWord reports whether n ends in a non-credential "pass" word.
func benignPassWord(n string) bool {
	for _, w := range redactBenignPassWords {
		if strings.HasSuffix(n, w) {
			return true
		}
	}
	return false
}

// redactKeywordPattern 只用于**无法解析成结构**的文本（libpq key=value DSN、
// 表单体、被日志拼进句子的片段）。这里刻意不含裸 `key` / `auth`：`key=value`
// 是技术文档和报错里常见的英文片段，把它打掉只会毁掉诊断信息，而真正的凭据键
// 一定有前缀（api_key= / access_key= / auth_token=），上面两条规则会覆盖。
//
// value 分支有一个额外的 `bearer|basic|…\s+\S+` 形式：`Authorization=Bearer
// sk-xxx` 这种「方案词 + 空格 + 凭据」的写法，单靠 `[^\s&;,]*` 只会掩掉
// "Bearer"，真正的 token 反而留在后面。方案词是固定集合，所以这个分支不会像
// 「任意两个词」那样把 libpq DSN 后面的 `dbname=x` 也吃掉。
//
// 边界类刻意包含「凭据键名可能紧跟在谁后面」的全部字符：空白、URL/查询分隔符
// （`&;?,=`）、shell/配置/日志的括号（`([{]`），以及 R46 实测漏网的 `]` `'` `"`
// `<` `%` `+`。这些不是装饰：
//
//   - `]`：调试输出把整段 key=value 塞进方括号（`[/api]password=x`、`headers=[password=x]`）；
//   - `'` `"`：SQL / 日志里把整串引起来（`'password=x'`、`"password=x"`）；
//   - `<`：HTML/XML 片段（`<password=x>`）；
//   - `%` `+`：URL 编码。`+` 本身就是空格，直接算边界；而 `%20`（编码后的空格，
//     即注释点名的 `?options=-c%20password=x` 场景）是三字符序列，所以边界分支里
//     单独列一条 `%[0-9A-Fa-f]{2}`，否则 `%` 后面还隔着一个 `2`，键名仍匹配不到。
//
// 这些边界都不会出现在敏感键名内部（键名是 [a-z_-]），所以不会误伤
// `password_policy=` 这类非敏感键——它仍要求「完整键名 + 可选的 \s*=\s*」。
//
// [R46 P1] 补齐前的实测泄漏（Redact 与 RedactText 同漏）：
// `postgres://u@h/db?options=-c%20password=s3cret`、`?options=-c+password=s3cret`、
// `[/api]password=s3cret`、`'password=s3cret'`、`"password=s3cret"`、`<password=s3cret>`。
//
// [R55 §2.2(a)] 前缀式凭据名此前**全部**漏（`POSTGRES_PASSWORD=`、`DB_PASSWORD=`、
// `MYSQL_ROOT_PASSWORD=`、`mysql_pwd=`、`root_pass=`、`user_pass=`、`db_password=`、
// `{"env":"POSTGRES_PASSWORD=…"}`）：键名段是 `[a-z_-]`，而边界分支不含 `_`，于是
// 「边界 + password」要求 password 前面必须是分隔符，`POSTGRES_PASSWORD` 里的 `_`
// 让它匹配不到。结构路径（sensitiveKey → redactKeySuffixes）**认得**这些名字，
// 同一个类在两条路径上判定不一致 —— 而 RedactText 正是裸文本（日志行、/logs 页面、
// 连接错误）的唯一防线。
//
// 修法照 R55 的建议走「精细式」，而不是把 `_` 补进边界字符类：补 `_` 会让 `_` 成为
// 合法边界，任何 `x_pass=` / `x_password=` 形态（连带 `bypass_x`、`_pass` 这类普通
// 片段）都开始进入匹配面，那是把误伤面从「凭据名」放宽到「任意含 `_` 的标识符」。
// 改为：**边界 + 完整凭据词结尾**——候选键名是 `[A-Za-z0-9_.-]*` + 凭据词，即
// 「前缀式名称」；`*pass` 单独一条（`[A-Za-z0-9_.-]+pass`），使 `root_pass=`
// 命中而**裸** `pass=` 不进文本掩码面（旧行为保持，改动面只覆盖实测泄漏）。
//
// 正则只负责「圈出候选」，最终是否掩码由 redactKeywordWordSensitive 决定（见其注释：
// Go 的 RE2 没有后顾之，无法在正则内部断言「凭据词恰好落在键名末尾」）。两个方向都钉住：
//   - 合法凭据名掩码：POSTGRES_PASSWORD / MYSQL_ROOT_PASSWORD / MYSQL_PWD /
//     ROOT_PASS / DB_PASSWORD / aws_secret_access_key；
//   - 普通词不误伤：compass / bypass / passenger / surpass / passport /
//     password_policy / authentication_method / max_tokens / output_tokens / tokens。
const redactKeywordPattern = `(?i)(^|%[0-9A-Fa-f]{2}|[\s&;?,=(\]\[{%+'"<])((?:[A-Za-z0-9_.-]*(?:password|passwd|passphrase|pwd|password[_-]?hash|passwd[_-]?hash|pw[_-]?hash|secret|secret[_-]?key|token|credential|authorization|authentication|api[_-]?key|access[_-]?key|private[_-]?key|jwt[_-]?key|bearer|dsn|jwt|cookies?|passwords|passwds|api[_-]?keys|auth[_-]?keys|private[_-]?keys|secret[_-]?keys|access[_-]?tokens|refresh[_-]?tokens|auth[_-]?tokens|pem[_-]?keys|app[_-]?secrets|client[_-]?secrets)|[A-Za-z0-9_.-]+pass)\]{0,1})\s*=\s*('[^']*'|"[^"]*"|(?:bearer|basic|digest|token|oauth)\s+[^\s,;&]+|[^\s&;,"]*)`

var redactKeywordRe = regexp.MustCompile(redactKeywordPattern)

// redactKeywordTail 是「前缀式」候选键名的末尾凭据词表（**归一化形态**，即
// normalizeKey 之后的拼写：`api_key` → `apikey`、`secret_key` → `secretkey`）。
// 写错成带下划线的拼写会永远匹配不到，因为判定前已经折掉分隔符。
//
// 词表与 redactKeySuffixes 同源但**不做** `key`/`auth`/`pass` 三个短词：文本里
// `key=` / `auth=` 是技术文档常见英文片段（旧注释已论证），`pass` 只认带分隔符的
// `*pass`（见 redactKeywordWordSensitive）。
var redactKeywordTail = regexp.MustCompile(`(?i)(?:password|passwd|passphrase|pwd|passwordhash|passwdhash|pwhash|secret|secretkey|token|credential|authorization|authentication|apikey|accesskey|privatekey|jwtkey|bearer|dsn|jwt|cookie|cookies|passwords|passwds|apikeys|privatekeys|secretkeys|appsecrets|clientsecrets|accesstokens|refreshtokens|authtokens|pemkeys|authkeys)$`)

// redactKeywordReplaceAll 是 redactKeywordRe 的替换入口：只掩「凭据词落到键名末尾」
// 的候选，其余（`passenger=`、`compass=`、`password_policy=`、`output_tokens=`）
// 原样返回，不影响排障信息。
//
// [F101] redactKeywordMayMatch 在这里把 R56 实测的 ~12–16 µs 回退挡在正则之外：
// 判据为假说明正则不可能匹配，直接原样返回。判据**只做减法**——为真时下方路径与
// 修复前逐字节一致，掩码判定仍然全部由 redactKeywordWordSensitive 收口。
func redactKeywordReplaceAll(s string) string {
	if !redactKeywordMayMatch(s) {
		return s
	}
	return redactKeywordRe.ReplaceAllStringFunc(s, func(m string) string {
		sub := redactKeywordRe.FindStringSubmatch(m)
		if len(sub) < 4 {
			return m
		}
		if !redactKeywordWordSensitive(sub[2]) {
			return m
		}
		// 重建为「边界 + 原键名 + = + 掩码」：键名与边界逐字保留（含 `env[NAME]=`
		// 形态里被 `\]{0,1}` 吃掉的收尾方括号），只替换值。
		return sub[1] + sub[2] + "=" + RedactedMask
	})
}

// redactKeywordWordSensitive 判断候选键名是否真的是凭据名 —— 即「完整凭据词结尾」。
//
// 为什么判定不能留在正则里：Go 的 RE2 不支持后顾/前瞻，`[A-Za-z0-9_.-]*(?:password|…)`
// 这种写法里前缀字符类会贪婪地吃字符，正则内部无法断言「凭据词就在末尾且前面是词边界」。
// 所以候选回收宽一点，最后由本函数用与 sensitiveKey 同一套归一化 (`normalizeKey`) 收口。
// 词表比 sensitiveKey 窄是**刻意**的：文本里 `key=`/`auth=`/裸 `pass=` 是普通英文片段，
// 打掉它们等于毁掉日志（旧注释的同一取舍）。
func redactKeywordWordSensitive(word string) bool {
	// 收尾方括号（`env[POSTGRES_PASSWORD]=`）由正则的 `\]{0,1}` 收进候选，它不属于
	// 键名，normalizeKey 也不会折掉它 —— 判定前显式剥掉，否则 `postgrespassword]`
	// 匹配不到任何尾部凭据词，这条形态会重新变成泄漏。
	word = strings.TrimSuffix(strings.TrimSpace(word), "]")
	n := normalizeKey(word)
	if n == "" {
		return false
	}
	// `*pass`：普通英文词（bypass / compass / surpass / …）由例外表挡住，其余
	// `root_pass` / `smtp_pass` / `db_pass` 必须掩码 —— 它们正是 R10/R55 实测漏网。
	if strings.HasSuffix(n, "pass") {
		if benignPassWord(n) {
			return false
		}
		w := strings.ToLower(strings.TrimSpace(word))
		// 分隔符必须在**原词**里判定（normalizeKey 已经把 `_`/`-`/`.` 折掉，
		// `root_pass` 折成 "rootpass"，用它判断分隔符会永远为假 —— 这正是本函数
		// 第一版写错的地方）。`passenger`/`passion` 不会走到这里：正则要求 `pass`
		// 后面紧跟 `=`（允许一个收尾 `]`），它们的 `pass` 之后还有字母。
		if len(w) > len("pass") {
			switch w[len(w)-len("pass")-1] {
			case '_', '-', '.', ' ', '/':
				return true
			}
		}
		return false
	}
	return redactKeywordTail.MatchString(n)
}

// redactKeywordFoldLongS / redactKeywordFoldKelvin 是 `(?i)` 下**唯一**能与凭据词里的
// ASCII 字母互换的非 ASCII rune：U+017F（ſ，折叠到 s）与 U+212A（K，折叠到 k）。
// 这不是经验之谈：TestRedactKeywordGateFoldRunes 用实测字面量钉住这两条，
// 且用 regexp/syntax 的字母表枚举验证过 0x80–0x2FFFF 范围内没有第三个。
//
// 为什么必须单独处理它们：redactKeywordMayMatch 做的是**字节级**快筛，而
// `(?i)password` 会匹配 `paſsword`、`(?i)api[_-]?key` 会匹配 `apiKey`。字节快筛
// 看不见这两种形态，所以扫到就直接放行给正则（保守方向）。
//
// [F101] 这是 R56 性能回退修复的一部分：放行只会让**极少数**串退回慢路径，
// 而漏放行会漏掩码 —— 必须宁可慢。
//
// 用字节序列而不是 strings.Contains 做检查，是为了把判据的主循环保持在「一遍字节扫」
// 的量级：两个 strings.Contains 各自要重扫整串，实测把 37 字节的普通行从 ~31 ns 抬到
// ~60 ns。C5 与 E2 都大于 0xBF，因此永远是 UTF-8 的前导字节，按位置比对不会错位。
var (
	redactKeywordFoldLongS  = [2]byte{0xC5, 0xBF}       // U+017F
	redactKeywordFoldKelvin = [3]byte{0xE2, 0x84, 0xAA} // U+212A
)

// redactJSONFoldDottedI 是 sensitiveKey 侧**多出来**的那个非 ASCII 参与者：
// U+0130（İ）。redactKeywordFoldLongS/Kelvin 覆盖的是 `(?i)` 正则的折叠面，而
// sensitiveKey 走的是 unicode.ToLower —— `unicode.ToLower(U+0130) == 'i'`，所以
// 键名 `apİ_key` 归一化后是 "apikey"，sensitiveKey 会判敏感，而 redactJSONKVText
// 正是用它做最终判定（redactJSONKVMayMatch 只是前置筛）。
//
// 这不是推演：TestF109JSONGateFoldRunes 对 0x80–0x2FFFF 做轨道扫描 + 把折
// 叠 rune 逐个替换进真实敏感键名实测 sensitiveKey，得到的危险集合就是
// {U+0130, U+212A}（U+017F 只会折到 's'，而 's' 不在敏感词里 —— 一并放行只是为了
// 与关键字判据共用同一套字节序列，代价是极端串多发一次正则）。
var redactJSONFoldDottedI = [2]byte{0xC4, 0xB0} // U+0130

// redactKeywordHeadBytes 是键名分支里每个凭据词的**首字母**（小写）。判据用它做一层
// 一字节表的前置过滤，把绝大多数位置挡在 switch 之外：实测（37 字节普通行）加这一层
// 从 ~44 ns 降到 ~31 ns，长行从 ~107 ns 降到 ~75 ns，而真凭据行不变（~20 ns）。
// 索引时按 `c|0x20` 折叠大小写，所以表里只放小写。
var redactKeywordHeadBytes = [256]bool{
	'a': true, 'b': true, 'c': true, 'd': true, 'j': true,
	'p': true, 'r': true, 's': true, 't': true,
}

// redactKeywordNameByte reports whether c belongs to the pattern's key-name class
// `[A-Za-z0-9_.-]`. The class is ASCII, so a byte test is exact.
func redactKeywordNameByte(c byte) bool {
	switch {
	case c >= 'a' && c <= 'z', c >= 'A' && c <= 'Z', c >= '0' && c <= '9':
		return true
	case c == '_' || c == '.' || c == '-':
		return true
	}
	return false
}

// redactKeywordSpaceByte reports whether c is one of the characters Go's regexp
// `\s` matches. That class is ASCII-only in Go ([\\t\\n\\f\\r ]): `\v` and every
// Unicode space are deliberately absent, so this list stays byte-for-byte in sync
// with the pattern instead of drifting toward a wider Unicode notion of space.
func redactKeywordSpaceByte(c byte) bool {
	switch c {
	case ' ', '\t', '\n', '\f', '\r':
		return true
	}
	return false
}

// redactKeywordEndsAtEquals reports whether the text at s[j:] completes a
// candidate whose credential word ended at j: further name bytes, an optional
// closing `]` (the pattern's `\]{0,1}`, which covers `env[POSTGRES_PASSWORD]=`),
// optional `\s`, then `=`.
//
// It is deliberately MORE permissive than the pattern — it allows name bytes
// where the pattern permits only `]` — because every extra acceptance is a false
// positive that merely re-runs the regex, while a missed one would be a missed
// mask.
func redactKeywordEndsAtEquals(s string, j int) bool {
	for j < len(s) && redactKeywordNameByte(s[j]) {
		j++
	}
	if j < len(s) && s[j] == ']' {
		j++
	}
	for j < len(s) && redactKeywordSpaceByte(s[j]) {
		j++
	}
	return j < len(s) && s[j] == '='
}

// redactKeywordMayMatch 是 redactKeywordReplaceAll 的廉价前置判据，也是 [F101] 对
// R56 实测回退的修法。
//
// 为什么需要它：redactKeywordPattern 的键名分支是
// `[A-Za-z0-9_.-]*(?:password|…|client[_-]?secrets)`。Go 的 RE2 保证线性时间、
// 不会回溯爆炸，但这个形状的常数极大 —— 实测 MatchString 在 37 字节的
// `db pool stats idle=3 inuse=1 max=32` 上要 ~12 µs，因为每个起始位置都要先吞掉
// 一段 `[A-Za-z0-9_.-]*` 再逐个试 29 个备选。R56 实测生产 server_logs 里
// 13,643/74,703 = 18.3% 的行含 `=`，而 logSink.Write 在请求路径同步执行。
//
// 判据本身：**模式要匹配，就必须先有一段「边界 + 完整凭据词 + =」**。凭据词是固定
// 集合，所以只要对每个位置做「三字符前缀 + 走到 `=`」的字节级检查，就能判定
// 「正则根本不可能匹配」。返回 false 时直接跳过整个正则。
//
// 保守性（不漏掩码）的论证：
//   - 三字符前缀表覆盖了 redactKeywordPattern 键名分支的**每一个**备选（含
//     `[A-Za-z0-9_.-]+pass` 的 `pas`），由 TestRedactKeywordGateCoversEveryBranch
//     从 pattern 里解析出分支逐个断言，pattern 以后加词会立刻测失败；
//   - 正则的键名段只含 name 字节，所以凭据词到 `=` 之间只能是 name 字节 / 一个 `]` /
//     `\s`，redactKeywordEndsAtEquals 全部放行（且放得更宽）；
//   - 唯一的非 ASCII 参与面是 redactKeywordFoldLongS / redactKeywordFoldKelvin，开头直接放行；
//   - 边界分支（`^` / `%XX` / 单字符类）永不消耗凭据词自身，所以「凭据词出现在
//     任意位置」是必要条件，逐位置扫描不会漏。
//
// 反过来，本判据为 true 时**不保证**正则真的匹配（例如 `password_policy=`、
// `tokens=`、`passenger=`），那只是回到原路径，由
// redactKeywordWordSensitive 收口 —— 行为与修复前逐字节一致。
//
// 性能：`db pool stats idle=3 inuse=1 max=32` 由 ~12–16 µs / 3 allocs 降到
// ~30 ns / 0 allocs（R56 的目标是回到 ~25 ns 量级）。真实凭据行只多付这一次
// 扫描（~20 ns），命中后仍然走正则。
func redactKeywordMayMatch(s string) bool {
	n := len(s)
	for i := 0; i < n; i++ {
		c := s[i]
		if c >= 0x80 {
			// Only U+017F (Long s, folds to 's') and U+212A (Kelvin sign, folds to
			// 'k') can stand in for an ASCII letter under `(?i)`; every other
			// non-ASCII byte is inert for this pattern. Checking them here costs
			// nothing extra (same pass) and keeps CJK log lines on the fast path
			// instead of bouncing them to the regex.
			if i+1 < n && c == redactKeywordFoldLongS[0] && s[i+1] == redactKeywordFoldLongS[1] {
				return true
			}
			if i+2 < n && c == redactKeywordFoldKelvin[0] && s[i+1] == redactKeywordFoldKelvin[1] &&
				s[i+2] == redactKeywordFoldKelvin[2] {
				return true
			}
			continue
		}
		if i+2 >= n {
			continue
		}
		// One-byte table front-end: rejects ~80% of positions before the switch.
		if !redactKeywordHeadBytes[c|0x20] {
			continue
		}
		switch c | 0x20 {
		case 'p':
			switch s[i+1] | 0x20 {
			case 'a': // password / passwd / passphrase / *pass
				if s[i+2]|0x20 == 's' && redactKeywordEndsAtEquals(s, i+3) {
					return true
				}
			case 'w': // pwd / pw[_-]?hash
				if c2 := s[i+2] | 0x20; c2 == 'd' || c2 == 'h' || ((s[i+2] == '_' || s[i+2] == '-') && i+3 < n && s[i+3]|0x20 == 'h') {
					if redactKeywordEndsAtEquals(s, i+3) {
						return true
					}
				}
			case 'r': // private[_-]?key(s)
				if s[i+2]|0x20 == 'i' && redactKeywordEndsAtEquals(s, i+3) {
					return true
				}
			case 'e': // pem[_-]?keys
				if s[i+2]|0x20 == 'm' && redactKeywordEndsAtEquals(s, i+3) {
					return true
				}
			}
		case 's': // secret / secret[_-]?key(s)
			if s[i+1]|0x20 == 'e' && s[i+2]|0x20 == 'c' && redactKeywordEndsAtEquals(s, i+3) {
				return true
			}
		case 't': // token
			if s[i+1]|0x20 == 'o' && s[i+2]|0x20 == 'k' && redactKeywordEndsAtEquals(s, i+3) {
				return true
			}
		case 'c':
			switch s[i+1] | 0x20 {
			case 'r': // credential
				if s[i+2]|0x20 == 'e' && redactKeywordEndsAtEquals(s, i+3) {
					return true
				}
			case 'l': // client[_-]?secrets
				if s[i+2]|0x20 == 'i' && redactKeywordEndsAtEquals(s, i+3) {
					return true
				}
			case 'o': // cookie / cookies
				if s[i+2]|0x20 == 'o' && redactKeywordEndsAtEquals(s, i+3) {
					return true
				}
			}
		case 'a':
			switch s[i+1] | 0x20 {
			case 'u': // authorization / authentication / auth[_-]?tokens
				if s[i+2]|0x20 == 't' && redactKeywordEndsAtEquals(s, i+3) {
					return true
				}
			case 'p': // api[_-]?key(s)
				if d := s[i+2] | 0x20; (d == 'i' || d == 'p') && redactKeywordEndsAtEquals(s, i+3) {
					return true
				}
			case 'c': // access[_-]?key / access[_-]?tokens
				if s[i+2]|0x20 == 'c' && redactKeywordEndsAtEquals(s, i+3) {
					return true
				}
			}
		case 'j': // jwt / jwt[_-]?key
			if s[i+1]|0x20 == 'w' && s[i+2]|0x20 == 't' && redactKeywordEndsAtEquals(s, i+3) {
				return true
			}
		case 'b': // bearer
			if s[i+1]|0x20 == 'e' && s[i+2]|0x20 == 'a' && redactKeywordEndsAtEquals(s, i+3) {
				return true
			}
		case 'd': // dsn
			if s[i+1]|0x20 == 's' && s[i+2]|0x20 == 'n' && redactKeywordEndsAtEquals(s, i+3) {
				return true
			}
		case 'r': // refresh[_-]?tokens
			if s[i+1]|0x20 == 'e' && s[i+2]|0x20 == 'f' && redactKeywordEndsAtEquals(s, i+3) {
				return true
			}
		}
	}
	return false
}

// redactHeaderRe 匹配 **已知敏感头名** 的 `name: value` 文本形态。redactKeywordRe
// 只认 `name=value`，所以日志里直接把 HTTP 头打出来的行（`Authorization: Bearer
// sk-…`、`Set-Cookie: session=…`）在补强前是完全不掩码的。
//
// 两条刻意的收窄，都是为了「只去掉凭据、不动其余内容」：
//
//  1. 头名是白名单。把所有 `name: value` 都掩掉会把日志毁掉（时间戳、`model: …`、
//     `note: …` 全没了），所以只认已知承载凭据的头。`x-…key`/`x-…token` 用模式
//     覆盖 x-api-key / x-auth-token / x-amz-security-token 这类派生头名。
//  2. value 只吃**一个** token（可带 Bearer/Basic 方案词）。早先的
//     `[^\r\n]*?` 写法会一路吃到行尾，把 `x-api-key: sk-x (status 401)` 里的
//     "(status 401)" 一起打掉 —— 那是排障信息，不是凭据。
//
// 头名前的边界含 `]`，覆盖 `[llm]Authorization: …` 这种 tag 紧跟头名的形态；注意
// 这不会伤到常见的 `[code] authorization: …` —— 那里的边界先落在空格上，`]` 只是
// 另一个候选，头名与 tag 都保持完整。
var redactHeaderRe = regexp.MustCompile(`(?i)(^|[\s;,()\[\]{}])((?:(?:proxy-)?authorization|authentication|x-[a-z0-9-]*(?:key|token)|api-key|set-cookie)\s*:\s*)(?:(?:bearer|basic|digest|negotiate|oauth|token)\s+)?[^\s,;]+`)

// redactHeaderBracketRe 处理「紧跟在 `[` 后面的敏感头名」，例如调试输出把整段请求头
// 塞进方括号：`headers=[Authorization: Bearer sk-…]`。value 类排除 `]`，所以收尾的
// 括号会留在输出里；头名本身保留（它只是名字，不是凭据）。
var redactHeaderBracketRe = regexp.MustCompile(`(?i)\[((?:proxy-)?authorization|authentication|x-[a-z0-9-]*(?:key|token)|api-key)\s*:\s*(?:(?:bearer|basic|digest|negotiate|oauth|token)\s+)?[^\s,;\]]+`)

// redactCookieHeaderRe 处理 Cookie 请求头：它的 value 是 `name=value; name=value`
// 串起来的，被掩的凭据可能不在第一段（`a=1; b=2; sessionid=…`），所以整行 value
// 一起掩。`set-cookie` 不走这条：响应头 value 后面跟的是 HttpOnly/Path 这类属性，
// 掩整行会抹掉属性；它的第一段 cookie 由 redactHeaderRe 处理。
var redactCookieHeaderRe = regexp.MustCompile(`(?i)(^|[\s;,()\[\]{}])(cookie\s*:\s*)([^\r\n]+)`)

func redactHeaderText(s string) string {
	// [F109] F102 实测：这一趟在真实生产 `= :` 行上要 21.4 µs，而绝大多数日志行
	// 根本不含任何凭据头名 —— 正则只可能证明自己无事可做。前置判据把它挡在门外。
	if !redactHeaderMayMatch(s) {
		return s
	}
	s = redactHeaderBracketRe.ReplaceAllString(s, "[${1}: "+RedactedMask)
	s = redactHeaderRe.ReplaceAllString(s, "${1}${2}"+RedactedMask)
	return redactCookieHeaderRe.ReplaceAllString(s, "${1}${2}"+RedactedMask)
}

// redactHeaderNeedles 是三条 header 正则的**头名白名单**（并集）的廉价代表。
//
// 为什么是这几个前缀而不是完整头名表：三条正则的头名分支只有
// `(?:proxy-)?authorization | authentication | x-[a-z0-9-]*(?:key|token) |
// api-key | cookie | set-cookie` 六类，其中
//   - `proxy-authorization` 含 `authorization`；
//   - `set-cookie` 含 `cookie`；
//
// 所以「含 authorization / authentication / api-key / cookie / x-」是「含任一
// 白名单头名」的**超集判据**，词表不会随正则增删而漂移：
// TestF109HeaderGateCoversEveryHeaderName 从三条正则的源文本里解析出全部头名字面量，
// 逐个断言本判据必须放行 —— 以后往正则里加头名而忘了同步判据，测试立刻失败。
var redactHeaderNeedles = []string{
	"authorization", "authentication", "api-key", "cookie",
}

// redactHeaderHasFold reports whether needle occurs at s[i:] under `(?i)`.
// The comparison folds case with `|0x20` on every byte, which is exact for the
// ASCII letters these needles are made of (a non-ASCII byte can never fold into
// a lowercase ASCII letter this way, so it can only cause a miss, never a
// spurious hit — and a miss is ruled out by the fold-rune pass below).
func redactHeaderHasFold(s string, i int, needle string) bool {
	if i < 0 || i+len(needle) > len(s) {
		return false
	}
	for j := 0; j < len(needle); j++ {
		if s[i+j]|0x20 != needle[j] {
			return false
		}
	}
	return true
}

// redactHeaderXMemberMayMatch reports whether s[i:] starts the `x-…key` /
// `x-…token` family: a run of `[a-z0-9-]` (the pattern's member class, case
// folded) that ends in `key` or `token`.
//
// Non-ASCII bytes end the run immediately: the pattern's member class is ASCII,
// so a non-ASCII byte inside `x-…` can only be one of the two folding runes
// (which redactHeaderMayMatch has already accepted unconditionally by the time
// this returns false), never a member.
func redactHeaderXMemberMayMatch(s string, i int) bool {
	for i < len(s) {
		c := s[i]
		if c >= 0x80 {
			return false
		}
		if !(c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' || c >= '0' && c <= '9' || c == '-') {
			return false
		}
		if redactHeaderHasFold(s, i, "key") || redactHeaderHasFold(s, i, "token") {
			return true
		}
		i++
	}
	return false
}

// redactHeaderMayMatch is the cheap front-end for redactHeaderText, the same
// technique as [F101]'s redactKeywordMayMatch: a pure byte scan whose false
// answer proves the three header regexes cannot alter s.
//
// Why it is needed: redactText calls redactHeaderText for every string holding a
// `:`, and ordinary log lines are full of `:` (timestamps, `level: info`, URLs).
// F102 measured the header pass at 21.4 µs/line on real production `= :` lines;
// none of that work could ever mask anything, because none of them contains a
// credential header name.
//
// Soundness (never masks less than before): a header regex can only change s by
// matching one of the six name alternatives listed at redactHeaderNeedles, and
// each matched name is made of ASCII letters, a hyphen and (for the folds) at
// most one of the two runes `(?i)` can substitute for an ASCII letter. So the
// changed string always either contains one of the four needle prefixes in ASCII
// case-folding, or contains U+017F/U+212A. Both are accepted here:
//   - the needle prefixes cover proxy-authorization, authorization,
//     authentication, api-key, cookie, set-cookie directly;
//   - the `x-` family is scanned member by member for its `key`/`token` ending;
//   - the two folding runes are the COMPLETE set for these patterns, verified by
//     TestF109HeaderGateFoldRunes (orbit scan over U+0080..U+2FFFF against the
//     letters these patterns use, plus literal substitution into every header
//     name), and they are accepted unconditionally.
//
// Anything this accepts without the regex matching is just a false positive that
// re-runs the regex — the pre-F109 path, bit for bit.
func redactHeaderMayMatch(s string) bool {
	n := len(s)
	for i := 0; i < n; i++ {
		c := s[i]
		if c >= 0x80 {
			// The only two non-ASCII participants of `(?i)` over these patterns.
			if i+1 < n && c == redactKeywordFoldLongS[0] && s[i+1] == redactKeywordFoldLongS[1] {
				return true
			}
			if i+2 < n && c == redactKeywordFoldKelvin[0] && s[i+1] == redactKeywordFoldKelvin[1] && s[i+2] == redactKeywordFoldKelvin[2] {
				return true
			}
			continue
		}
		switch c | 0x20 {
		case 'a': // authorization | authentication | api-key
			if i+1 >= n {
				continue
			}
			switch s[i+1] | 0x20 {
			case 'u':
				if redactHeaderHasFold(s, i, "authorization") || redactHeaderHasFold(s, i, "authentication") {
					return true
				}
			case 'p':
				if redactHeaderHasFold(s, i, "api-key") {
					return true
				}
			}
		case 'c': // cookie | set-cookie
			if redactHeaderHasFold(s, i, "cookie") {
				return true
			}
		case 'x': // x-…-key | x-…-token
			if i+1 < n && s[i+1] == '-' && redactHeaderXMemberMayMatch(s, i+2) {
				return true
			}
		}
	}
	return false
}

// Redact returns a view of a connection string that is safe to log: the password
// in the URL userinfo, sensitive query parameters, and — critically — the
// libpq key=value form (`host=db user=u password=s3cret`), which url.Parse reads
// as a relative path with no userinfo and therefore used to pass through
// untouched. Any string that is not a parseable URL goes straight to the
// keyword fallback, so a parse failure degrades to masking rather than echoing
// the raw DSN (the caller is usually an error message that lands in logs and in
// the in-memory log ring the /logs page reads).
func Redact(dsn string) string {
	if strings.TrimSpace(dsn) == "" {
		return dsn
	}
	if !strings.Contains(dsn, "://") {
		return redactText(dsn)
	}
	u, err := url.Parse(dsn)
	if err != nil {
		return redactText(dsn)
	}
	if u.User != nil {
		if _, hasPw := u.User.Password(); hasPw {
			u.User = url.UserPassword(u.User.Username(), RedactedMask)
		}
	}
	// Only rewrite the query when it parses cleanly: url.ParseQuery reports an
	// error AND silently drops the parameters it could not parse, so re-encoding
	// a partially-bad query would delete part of the DSN from the log.
	if q, qerr := url.ParseQuery(u.RawQuery); qerr == nil {
		masked := false
		for k := range q {
			if sensitiveKey(k) {
				q.Set(k, RedactedMask)
				masked = true
			}
		}
		if masked {
			u.RawQuery = q.Encode()
		}
	}
	// Last pass over the assembled string catches keyword-style secrets that
	// survive inside a parameter value (libpq `?options=-c password=x`).
	return redactText(u.String())
}

// RedactValue returns a copy of a decoded JSON value with credential-bearing
// keys masked, recursing into nested objects and arrays. The value must be the
// result of encoding/json (map[string]any / []any / string / number / bool);
// anything else is round-tripped through JSON first so structs are handled by
// their json tags as well.
//
// The result is for display only. It is NOT safe to feed back into a config
// update: masked fields would overwrite the stored credentials (that round-trip
// needs notify's MaskedPrefix + IsMasked protocol).
func RedactValue(key string, v any) any { return redactAny(key, v, 0) }

// RedactJSON masks credentials in a raw JSON document for logging. A body that
// is not valid JSON falls back to text-level masking, so a truncated or
// non-JSON payload is never logged verbatim.
func RedactJSON(raw []byte) string {
	if len(raw) == 0 {
		return ""
	}
	var v any
	if err := json.Unmarshal(raw, &v); err != nil {
		return redactText(string(raw))
	}
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	// Bodies are logged for humans; escaping &, < and > would garble URLs.
	enc.SetEscapeHTML(false)
	if err := enc.Encode(redactAny("", v, 0)); err != nil {
		return redactText(string(raw))
	}
	return strings.TrimSuffix(buf.String(), "\n")
}

// redactAny copies v, masking values whose key (or, inside an array, the nearest
// enclosing key) is a credential, and rescanning strings that may embed one
// (a nested DSN or a query string).
//
// [R55 §2.2(b) 复核] R55 报告「敏感键下的**对象数组**不被 maskAll」。实测复核结论：
// 机制描述不成立，且按该描述去改是**空操作** —— 敏感键一旦命中，redactAny 在
// 下钻前就整体交给 maskAll，而 maskAll 对 map / []any 都递归、对其它类型返回掩码，
// 所以「敏感键 + 对象元素数组」在修复前就已被整棵掩码（见
// TestF97RedactR55ObjectArrayIsAlreadyMasked 的对照矩阵）。
// R55 举的两个字面量之所以泄漏，是因为键名是**复数** `tokens` / `api_keys`：
// normalizeKey 后 "tokens"/"apikeys"，既不在 redactExactKeyNames，也不匹配
// redactKeySuffixes（"token"/"apikey" 带 s 结尾匹配不上）。其中 `tokens` 是**有意**
// benign（token 计数：TaskTotalDTO.Tokens、db/task_archives.go 的 stats["tokens"]），
// 与既有断言 TestSensitiveKeyPrecision 冲突，故不动；`api_keys`/`passwords` 这类
// 复数凭据名是真实缺口，已补进 redactKeySuffixes（见那里的注释）。
func redactAny(key string, v any, depth int) any {
	if depth > redactAnyDepth {
		// Too deep to walk safely: mask UNCONDITIONALLY. Returning a subtree here —
		// which the pre-R49 code did whenever this level's key was not sensitive —
		// is fail-open, and the comment above this function promises the opposite
		// ("mask rather than chance echoing a secret"). A nesting bomb is a bug or a
		// hostile payload; both deserve the mask, and the caller still sees the
		// shape collapse rather than the contents.
		return RedactedMask
	}
	// A credential key masks its WHOLE subtree, decided BEFORE any descent.
	// Judging only the leaves (the previous behaviour) leaked the most common real
	// shape: `{"api_key": {"value": "sk-live"}}` — the leaf key is "value", which
	// is not sensitive, so the secret came back in cleartext. maskAll keeps the
	// container shape (so a log still shows "there was a credentials list of one
	// object") while replacing every leaf, sensitive-named or not.
	if sensitiveKey(key) {
		return maskAll(v, depth)
	}
	switch t := v.(type) {
	case map[string]any:
		out := make(map[string]any, len(t))
		for k, val := range t {
			out[k] = redactAny(k, val, depth+1)
		}
		return out
	case []any:
		// Arrays carry no key of their own: an array under `credentials` inherits
		// that key, so a bare `["user:pass"]` list still gets scanned. An array of
		// OBJECTS never reaches this case when the key is a credential — maskAll
		// took the whole subtree at the top of this function (R55 §2.2b).
		out := make([]any, len(t))
		for i, val := range t {
			out[i] = redactAny(key, val, depth+1)
		}
		return out
	case string:
		// Unreachable for a sensitive key (masked above), kept as a defensive net
		// for callers that reach this switch through maskAll-free paths.
		if sensitiveKey(key) {
			return RedactedMask
		}
		return redactEmbedded(key, t)
	case float64, int, int64, json.Number:
		// Numbers can never carry a secret by themselves, and masking them would
		// destroy the very metrics (`max_tokens: 4096`) people read logs for.
		return v
	case nil:
		return nil
	case bool:
		return t
	default:
		// Structs / typed slices: go through their JSON encoding so nested fields
		// are visited under their json tags (what the caller would have logged).
		b, err := json.Marshal(t)
		if err != nil {
			return v
		}
		var probe any
		if err := json.Unmarshal(b, &probe); err != nil {
			return v
		}
		return redactAny(key, probe, depth+1)
	}
}

// maskAll replaces every leaf inside v with RedactedMask while preserving the
// container shape. Used once a key has been classified as a credential: the whole
// subtree is then secret-bearing by definition, including leaves whose own names
// look innocuous (`{"api_key": {"value": "sk-live"}}`).
func maskAll(v any, depth int) any {
	if depth > redactAnyDepth {
		return RedactedMask
	}
	switch t := v.(type) {
	case map[string]any:
		out := make(map[string]any, len(t))
		for k, val := range t {
			out[k] = maskAll(val, depth+1)
		}
		return out
	case []any:
		out := make([]any, len(t))
		for i, val := range t {
			out[i] = maskAll(val, depth+1)
		}
		return out
	case nil, bool:
		// nil/booleans carry no secret, and keeping them preserves the "was it set"
		// signal an operator reads for (`{"enabled": true}`).
		return t
	}
	return RedactedMask
}

// redactEmbedded masks credentials that are *inside* a string value: a nested
// connection string, a query string, a form body. Plain prose is passed through
// unchanged — the keyword pattern only fires on `name=<value>` shapes whose name
// is an unambiguous credential name.
//
// 这里【刻意】不再看 depth。传入的 depth 是结构化递归深度而非内嵌解码层数，用它
// 当闸门等同于「结构越深越不脱敏」：`{"messages":[{"role":"user","content":
// "password=xxx"}]}` 的 content 落在第 3 层，凭据就被整体放过（OCR 缺陷
// config.go:509）。函数自身不递归，也没有需要防爆栈的循环，所以直接做文本掩码是
// 安全且必要的——redactText 内部已有正则处理嵌套 DSN，不需要靠深度限制收敛。
func redactEmbedded(key, s string) string {
	if sensitiveKey(key) {
		return RedactedMask
	}
	if strings.ContainsRune(s, '=') || strings.ContainsRune(s, ':') {
		return redactText(s)
	}
	return s
}

// redactText masks credentials anywhere inside free-form text. It has to run in
// BOTH URL mode and text mode, because the credential can hide inside an opaque
// parameter value (a libpq DSN in `?options=`, a JSON blob, a nested DSN in a
// config field), where url.ParseQuery cannot see it.
//
// [F109] The delimiter tests below (`=`, `:`, `{`/`"`) were the only fast path
// the passes had, and F102 measured that they are far too weak: on 3,005 real
// production `=` lines the keyword gate covered just 6.4% of the cost, and the
// remaining ~94% was redactHeaderText / redactJSONKVText running their regexes
// on lines with no credential in them (21.4 µs / 51.0 µs per line).
//
// The fix is the same technique F101 used for the keyword pattern, applied to
// the other two passes: each of them now starts with its own cheap pre-screen
// (redactHeaderMayMatch / redactJSONKVMayMatch), so the regex only runs on text
// that really looks like it carries a credential. The delimiter tests are kept
// because they are a single scan that skips even the pre-screen, and because
// they also gate redactDSNUserinfo.
//
// The DSN-shaped head (`postgres://user:pw@host/db`) has no `name=` in front of
// it, so it is matched explicitly: `<scheme>://<user>:<non-space,non-@>@`. That
// pattern cannot fire inside a keyword replacement because the replacement value
// is `****`, which contains neither `:` nor `@`.
func redactText(s string) string {
	if s == "" {
		return s
	}
	if strings.Contains(s, "=") {
		s = redactKeywordReplaceAll(s)
	}
	// The header shape (`Authorization: Bearer sk-…`) contains no `=`, so it
	// needs its own pass. A `:`-only fast path keeps the extra regex off the hot
	// path for the vast majority of plain log lines.
	if strings.ContainsRune(s, ':') {
		s = redactHeaderText(s)
	}
	if strings.Contains(s, "{") || strings.Contains(s, "\"") {
		s = redactJSONKVText(s)
	}
	if strings.Contains(s, "://") {
		s = redactDSNUserinfo(s)
	}
	return s
}

// RedactText masks credentials in free-form text that is neither a DSN nor a
// JSON document: a log line, an HTTP header dump, a query string. It is the
// same primitive Redact() already degrades to, exported so callers that only
// ever hold plain text (the log sink) do not have to pretend the line is a URL
// first.
//
// Cost is the point: every pass sits behind a single []byte scan
// (strings.Contains/ContainsRune) and the regexes only run on text that
// actually looks like it carries a credential. The common
// `[planner] 步骤 3/7 完成` line returns unchanged after two scans.
func RedactText(s string) string { return redactText(s) }

// redactJSONKVText masks `"key": value` pairs in text that is *shaped* like JSON
// but did not parse (a truncated or slightly malformed body). The key decision
// is delegated to sensitiveKey — the same predicate the structural walk uses —
// so text mode and value mode can never disagree about what counts as a
// credential.
var redactJSONKVRe = regexp.MustCompile(`"((?:[^"\\]|\\.)*)"\s*:\s*("(?:[^"\\]|\\.)*"|[^,}\s]+)`)

func redactJSONKVText(s string) string {
	// [F109] 同样的一层前置判据：JSON 形状的普通日志行（`{"level":"info",…}`）
	// 在 F102 实测里要 51.0 µs 才证明自己没有敏感键。
	if !redactJSONKVMayMatch(s) {
		return s
	}
	return redactJSONKVTextDepth(s, 0)
}

const redactJSONEscapedMaxDepth = 4

// redactJSONKVTextDepth masks sensitive JSON key/value pairs in free-form or
// truncated JSON text (F402 / B-19):
//  1. When a sensitive key's value begins with '{' or '[', scans the balanced
//     object/array container instead of truncating at the first whitespace/comma.
//  2. When a non-sensitive key's string value embeds escaped JSON (e.g.
//     `{"error":"{\"api_key\":\"sk-secret\"}"}`), unescapes and recursively
//     redacts the embedded JSON text.
func redactJSONKVTextDepth(s string, depth int) string {
	if depth > redactJSONEscapedMaxDepth {
		return s
	}
	var out strings.Builder
	pos := 0
	changed := false
	for pos < len(s) {
		loc := redactJSONKVRe.FindStringSubmatchIndex(s[pos:])
		if loc == nil {
			break
		}
		mStart, mEnd := pos+loc[0], pos+loc[1]
		kStart, kEnd := pos+loc[2], pos+loc[3]
		vStart, vEnd := pos+loc[4], pos+loc[5]
		key := s[kStart:kEnd]

		if sensitiveKey(key) {
			replEnd := mEnd
			if vStart < len(s) && (s[vStart] == '{' || s[vStart] == '[') {
				if cEnd, balanced := scanJSONContainerEnd(s, vStart); balanced {
					if s[vStart] != '{' || isJSONObjectBody(s[vStart+1:cEnd-1]) {
						replEnd = cEnd
					}
				} else if cEnd > mEnd && strings.ContainsAny(s[vStart:cEnd], " \t\r\n,") {
					replEnd = cEnd
				}
			}
			if !changed {
				out.Grow(len(s))
				changed = true
			}
			out.WriteString(s[pos:mStart])
			out.WriteByte('"')
			out.WriteString(key)
			out.WriteString(`":"`)
			out.WriteString(RedactedMask)
			out.WriteByte('"')
			pos = replEnd
			continue
		}

		// Non-sensitive key: check if its JSON string value contains escaped JSON.
		if depth < redactJSONEscapedMaxDepth && vEnd-vStart >= 2 && s[vStart] == '"' && s[vEnd-1] == '"' {
			rawVal := s[vStart:vEnd]
			if strings.Contains(rawVal, `\"`) && strings.ContainsRune(rawVal, ':') {
				if maskedVal, ok := redactEscapedJSONString(rawVal, depth+1); ok && maskedVal != rawVal {
					if !changed {
						out.Grow(len(s))
						changed = true
					}
					out.WriteString(s[pos:vStart])
					out.WriteString(maskedVal)
					pos = vEnd
					continue
				}
			}
		}

		if changed {
			out.WriteString(s[pos:mEnd])
		}
		pos = mEnd
	}
	res := s
	if changed {
		out.WriteString(s[pos:])
		res = out.String()
	}
	// Fallback for standalone/truncated escaped JSON fragments not enclosed in a
	// valid outer JSON string (e.g. `err={\"api_key\":\"sk-secret\"`).
	if depth < redactJSONEscapedMaxDepth && strings.Contains(res, `\"`) && strings.ContainsRune(res, ':') {
		res = redactRawEscapedJSONKV(res, depth+1)
	}
	return res
}

// scanJSONContainerEnd scans from an opening '{' or '[' at s[start] to the
// index immediately after its matching '}' or ']', respecting JSON strings
// and backslash escapes. When truncated before closing, returns (len(s), false).
func scanJSONContainerEnd(s string, start int) (int, bool) {
	if start >= len(s) || (s[start] != '{' && s[start] != '[') {
		return start, false
	}
	var stack []byte
	inStr := false
	escaped := false
	for i := start; i < len(s); i++ {
		c := s[i]
		if inStr {
			if escaped {
				escaped = false
				continue
			}
			if c == '\\' {
				escaped = true
				continue
			}
			if c == '"' {
				inStr = false
			}
			continue
		}
		switch c {
		case '"':
			inStr = true
		case '{':
			stack = append(stack, '}')
		case '[':
			stack = append(stack, ']')
		case '}', ']':
			if len(stack) == 0 || stack[len(stack)-1] != c {
				return start, false
			}
			stack = stack[:len(stack)-1]
			if len(stack) == 0 {
				return i + 1, true
			}
		}
	}
	return len(s), false
}

// isJSONObjectBody reports whether body (the slice between '{' and '}') looks
// like a JSON object body (either empty/whitespace or containing a ':' key-value
// separator), avoiding mistaking an unbalanced stray '{' like `{"api_key":{"x"}`
// for a closed inner object that steals the outer '}'.
func isJSONObjectBody(body string) bool {
	return strings.TrimSpace(body) == "" || strings.ContainsRune(body, ':')
}

// redactEscapedJSONString decodes a valid JSON string literal rawVal, applies
// redactJSONKVTextDepth to its inner text, and re-encodes it without HTML escaping.
func redactEscapedJSONString(rawVal string, depth int) (string, bool) {
	var inner string
	if err := json.Unmarshal([]byte(rawVal), &inner); err != nil {
		return "", false
	}
	if !redactJSONKVMayMatch(inner) {
		return rawVal, true
	}
	redacted := redactJSONKVTextDepth(inner, depth)
	if redacted == inner {
		return rawVal, true
	}
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false)
	if err := enc.Encode(redacted); err != nil {
		return "", false
	}
	return strings.TrimSuffix(buf.String(), "\n"), true
}

var redactEscapedJSONKVRe = regexp.MustCompile(`\\"((?:[^"\\]|\\[^"])*)\\"\s*:\s*(\\"(?:[^"\\]|\\[^"])*\\"|[^,}\s]+)`)

// redactRawEscapedJSONKV handles truncated or bare escaped-JSON fragments
// (e.g. `{\"api_key\":\"sk-secret\"`) that could not be decoded as a JSON string.
func redactRawEscapedJSONKV(s string, depth int) string {
	if depth > redactJSONEscapedMaxDepth {
		return s
	}
	return redactEscapedJSONKVRe.ReplaceAllStringFunc(s, func(m string) string {
		sub := redactEscapedJSONKVRe.FindStringSubmatch(m)
		if len(sub) < 3 || !sensitiveKey(sub[1]) {
			return m
		}
		return `\"` + sub[1] + `\":\"` + RedactedMask + `\"`
	})
}

// redactJSONKVMayMatch is the cheap front-end for redactJSONKVText, mirroring
// [F101]'s redactKeywordMayMatch.
//
// Why it is needed: redactText runs redactJSONKVText whenever the text contains
// `{` or `"`. F102 measured the JSON-stacked bucket at 51.0 µs per line. A plain
// `{"level":"info",…}` log line has no sensitive key at all, so every one of
// those microseconds was spent proving a no-op.
//
// The regex can only change s by matching a `"key"` whose name sensitiveKey
// accepts (the callback re-tests it and returns the match untouched otherwise),
// so a necessary condition is that s contains the delimiter pair `"` + `:`.
//
// The credential-word test is the subtractive one, and it is deliberately WIDE:
// it only demands that a credential word appear *somewhere*, not that a key name
// end in one. sensitiveKey's real rules (exact names, redactKeySuffixes,
// normalizeKey folding) all fire on names that contain such a word, so
// "contains a credential word" is a true superset of every name sensitiveKey can
// accept such a word, so "contains a credential word" is a true superset of every
// name sensitiveKey can accept. The words below are every credential-bearing word
// in redactExactKeyNames / redactKeySuffixes — a completeness that is enforced,
// not asserted: TestF109JSONGateCoversTableWords walks both tables entry by entry
// and fails on any word the scan below does not recognise. (An earlier draft of
// this scan missed `proxy` and 7 multi-word entries such as `accesskey` /
// `refreshtoken`; that test is what caught them.)
//
// Because the words are matched as *substrings*, they must be listed
// separately: `refreshtoken` does not contain `token` at the byte level
// (`refresht` + `oken`), so a prefix list alone that assumed containment would
// silently skip it — the exact bug class
// TestF109JSONGateCoversEverySensitiveName is written to catch.
//
// Byte folding `c|0x20` matches Go's regexp `(?i)` for ASCII. sensitiveKey
// lower-cases with unicode.ToLower, whose only extra participations over the
// ASCII letters are U+0130 (folds to 'i') and U+212A (folds to 'k'); both are
// accepted unconditionally, derived empirically by TestF109JSONGateFoldRunes.
//
// A true answer costs one extra scan (~20 ns on a log line) and then the
// original regex — behaviour is unchanged for every string the regex could have
// altered.
func redactJSONKVMayMatch(s string) bool {
	n := len(s)
	// The delimiter pair is a necessary condition of the pattern itself
	// (`"name"\s*:\s*value`), and this one scan rejects `=`-only lines
	// (`idle=3 inuse=1`) before the word scan.
	hasQuote, hasColon := false, false
	for i := 0; i < n; i++ {
		switch s[i] {
		case '"':
			hasQuote = true
		case ':':
			hasColon = true
		}
	}
	if !hasQuote || !hasColon {
		return false
	}
	return redactJSONCredWordAt(s)
}

// redactJSONCredWordAt reports whether any quoted key name in s can carry a
// credential word.
//
// The scan is confined to the span between an opening `"` and the next
// unescaped `"`, because that span is exactly what redactJSONKVRe can capture as
// a key name (`"((?:[^"\\]|\\.)*)"`). Inside that span the comparison SKIPS the
// bytes normalizeKey deletes (`_ - . : / space tab`).
//
// Skipping them is not an optimisation nicety, it is required for soundness:
// normalizeKey folds the name to its bare letters/digits, so the regex key
// `p-assword` and `se-cret` normalize to "password" and "secret" and
// sensitiveKey accepts them. A scan that only looked for the contiguous words
// would let exactly those names through — TestF109GateBruteForceSoundness found
// this by single-byte mutation, and it is the reason this function walks
// significant bytes instead of raw ones.
func redactJSONCredWordAt(s string) bool {
	for i := 0; i < len(s); i++ {
		if s[i] != '"' {
			continue
		}
		// Span = the regex's key-name capture for the quote at i. `\\.` is one
		// unit there, so mirror that when looking for the closing quote.
		hi := i + 1
		for hi < len(s) && s[hi] != '"' {
			if s[hi] == '\\' {
				hi++
			}
			hi++
		}
		if hi > len(s) {
			hi = len(s)
		}
		if redactSpanHasCredWord(s, i+1, hi) {
			return true
		}
		// Resume at the closing quote: it is itself a candidate opening quote for
		// the next span. Skipping past it (i = hi) would miss keys that the regex
		// still matches, e.g. `"{"api_key":…}` or `"ap"_key":…}`, where the span
		// that carries the credential word starts at the quote this loop just
		// consumed as a terminator.
		i = hi - 1
	}
	return false
}

// redactKeySepByte reports whether c is one of the bytes normalizeKey drops when
// folding a key name. Kept byte-for-byte in sync with normalizeKey's switch:
// `_`, `-`, `.`, ` `, `\t`, `:`, `/`.
func redactKeySepByte(c byte) bool {
	switch c {
	case '_', '-', '.', ' ', '\t', ':', '/':
		return true
	}
	return false
}

// redactSigAt returns the index of the k-th significant byte at or after i
// within [i, hi), or -1 when the span runs out first.
func redactSigAt(s string, i, hi int) int {
	for ; i < hi; i++ {
		if !redactKeySepByte(s[i]) {
			return i
		}
	}
	return -1
}

// redactSpanHasCredWord reports whether the key-name span s[lo:hi] contains a
// credential word once separator bytes are ignored.
//
// Like redactKeywordMayMatch it only inspects each candidate's first THREE
// significant bytes, because every credential word in redactExactKeyNames /
// redactKeySuffixes starts with one of the three-byte shapes in the switch below.
// The word therefore never has to be found in full — a prefix is enough, and a
// false positive merely lets the original regex run.
//
// Where a three-byte shape is shared by a harmless word, the branch demands one
// more significant byte (`redactSigEq`). That extra byte is not a guess: it is
// the fourth byte EVERY sensitive word with that prefix has, so requiring it can
// only reject candidates that no sensitive word could ever reach. The motivating
// case is `api`: without the `k`/`s` follow-up, the perfectly ordinary
// `{"path":"/api/tasks"}` line tripped the gate and paid for the full JSON regex.
//
// TestF109JSONGateCoversTableWords walks both tables entry by entry and fails if
// any word becomes unrecognisable here, so these tables cannot silently drift.
func redactSpanHasCredWord(s string, lo, hi int) bool {
	for a := lo; a < hi; a++ {
		c := s[a]
		if redactKeySepByte(c) {
			continue
		}
		if c >= 0x80 {
			// The non-ASCII runes unicode.ToLower can fold into a sensitive name
			// (U+017F / U+0130 / U+212A). Accepting them is conservative.
			if a+1 < hi && c == redactKeywordFoldLongS[0] && s[a+1] == redactKeywordFoldLongS[1] {
				return true
			}
			if a+1 < hi && c == redactJSONFoldDottedI[0] && s[a+1] == redactJSONFoldDottedI[1] {
				return true
			}
			if a+2 < hi && c == redactKeywordFoldKelvin[0] && s[a+1] == redactKeywordFoldKelvin[1] && s[a+2] == redactKeywordFoldKelvin[2] {
				return true
			}
			continue
		}
		b1 := redactSigAt(s, a+1, hi)
		if b1 < 0 {
			return false
		}
		b2 := redactSigAt(s, b1+1, hi)
		if b2 < 0 {
			return false
		}
		b3 := redactSigAt(s, b2+1, hi)
		eq3 := func(want byte) bool { return b3 >= 0 && s[b3]|0x20 == want }
		if !redactJSONHeadBytes[c|0x20] {
			continue
		}
		switch c | 0x20 {
		case 'p':
			switch s[b1] | 0x20 {
			case 'a': // pass / password / passwd / passwords / passphrase
				if s[b2]|0x20 == 's' && eq3('s') {
					return true
				}
			case 'w': // pwd / pwhash
				if s[b2]|0x20 == 'd' || s[b2]|0x20 == 'h' {
					return true
				}
			case 'k': // pkey
				if s[b2]|0x20 == 'e' && eq3('y') {
					return true
				}
			case 'r': // private / privatekey(s) / proxy
				if s[b2]|0x20 == 'i' && eq3('v') {
					return true // private…
				}
				if s[b2]|0x20 == 'o' && eq3('x') {
					return true // proxy
				}
			case 'e': // pemkeys
				if s[b2]|0x20 == 'm' && eq3('k') {
					return true
				}
			}
		case 's':
			switch s[b1] | 0x20 {
			case 'e':
				switch s[b2] | 0x20 {
				case 'c': // secret / secrets / secretkey(s)
					if eq3('r') {
						return true
					}
				case 's': // sessionkey / sessiontoken
					if eq3('s') {
						return true
					}
				}
			case 'k': // skey
				if s[b2]|0x20 == 'e' && eq3('y') {
					return true
				}
			case 'i': // signingkey
				if s[b2]|0x20 == 'g' && eq3('n') {
					return true
				}
			case 'u': // subscriptionurl
				if s[b2]|0x20 == 'b' && eq3('s') {
					return true
				}
			}
		case 't': // token
			if s[b1]|0x20 == 'o' && s[b2]|0x20 == 'k' && eq3('e') {
				return true
			}
		case 'c':
			switch s[b1] | 0x20 {
			case 'r': // credential(s)
				if s[b2]|0x20 == 'e' && eq3('d') {
					return true
				}
			case 'o':
				switch s[b2] | 0x20 {
				case 'o': // cookie(s)
					if eq3('k') {
						return true
					}
				case 'n': // consumerkey
					if eq3('s') {
						return true
					}
				}
			case 'l': // clientsecret(s)
				if s[b2]|0x20 == 'i' && eq3('e') {
					return true
				}
			case 's': // csrftoken
				if s[b2]|0x20 == 'r' && eq3('f') {
					return true
				}
			}
		case 'a':
			switch s[b1] | 0x20 {
			case 'p':
				switch s[b2] | 0x20 {
				case 'i': // apikey(s) / apisecret
					if eq3('k') || eq3('s') {
						return true
					}
				case 'p': // appsecret(s)
					if eq3('s') {
						return true
					}
				}
			case 'c': // accesskey / accesstoken(s)
				if s[b2]|0x20 == 'c' && eq3('e') {
					return true
				}
			case 'u': // auth / authentication / authorization / authtoken(s)
				if s[b2]|0x20 == 't' && eq3('h') {
					return true
				}
			}
		case 'k': // key / keys
			if s[b1]|0x20 == 'e' && s[b2]|0x20 == 'y' {
				return true
			}
		case 'd': // dsn
			if s[b1]|0x20 == 's' && s[b2]|0x20 == 'n' {
				return true
			}
		case 'j': // jwt / jwtkey
			if s[b1]|0x20 == 'w' && s[b2]|0x20 == 't' {
				return true
			}
		case 'b': // bearer / bearertoken
			if s[b1]|0x20 == 'e' && s[b2]|0x20 == 'a' && eq3('r') {
				return true
			}
		case 'i': // idtoken
			if s[b1]|0x20 == 'd' && s[b2]|0x20 == 't' && eq3('o') {
				return true
			}
		case 'r': // refreshtoken(s)
			if s[b1]|0x20 == 'e' && s[b2]|0x20 == 'f' && eq3('r') {
				return true
			}
		case 'e': // encryptionkey
			if s[b1]|0x20 == 'n' && s[b2]|0x20 == 'c' && eq3('r') {
				return true
			}
		}
	}
	return false
}

// redactJSONHeadBytes 是 redactJSONCredWordAt 里每个凭据词的首字母（小写），
// 与 redactKeywordHeadBytes 同样的作用：把绝大多数位置挡在一字节表之外。
// 索引时按 `c|0x20` 折叠大小写，所以表里只放小写。
// TestF109JSONHeadBytesCoversEveryBranch 逐分支比对，缺一个首字节就失败。
var redactJSONHeadBytes = [256]bool{
	'a': true, 'b': true, 'c': true, 'd': true, 'e': true, 'i': true,
	'j': true, 'k': true, 'p': true, 'r': true, 's': true, 't': true,
}

var redactDSNSchemeRe = regexp.MustCompile(`[A-Za-z][A-Za-z0-9+.\-]*://`)

// redactDSNUserinfo masks passwords embedded in URL/DSN userinfo
// (`scheme://user:password@host`), splitting on the LAST '@' in the authority
// segment so passwords containing '@' (e.g. `p@ssword`) or spaces inside a
// delimited DSN authority are masked completely without leaking suffixes
// (F402 / B-19).
func redactDSNUserinfo(s string) string {
	if !strings.Contains(s, "://") || !strings.ContainsRune(s, '@') {
		return s
	}
	var out strings.Builder
	pos := 0
	changed := false
	for pos < len(s) {
		loc := redactDSNSchemeRe.FindStringIndex(s[pos:])
		if loc == nil {
			break
		}
		authStart := pos + loc[1]
		// Bound authority before path/query/fragment/newline/quotes/closing delimiters.
		segEnd := authStart
		for segEnd < len(s) {
			switch s[segEnd] {
			case '/', '?', '#', '\r', '\n', '"', '\'', ',', ';', ')', ']', '>':
				goto foundSegEnd
			}
			segEnd++
		}
	foundSegEnd:
		seg := s[authStart:segEnd]
		// Primary scan: first non-whitespace token (standard authority with no spaces,
		// handles multiple '@' inside password such as postgres://user:p@ssword@host/db).
		tokEnd := strings.IndexAny(seg, " \t")
		if tokEnd < 0 {
			tokEnd = len(seg)
		}
		firstTok := seg[:tokEnd]
		atIdx := -1
		if idx := strings.LastIndexByte(firstTok, '@'); idx > 0 {
			atIdx = idx
		} else if tokEnd < len(seg) && strings.ContainsRune(firstTok, ':') {
			// Fallback for unescaped whitespace inside a DSN password
			// (e.g. postgres://user:my pass@host/db): only accept when the text
			// after the last '@' in seg is a single host[:port] token (no spaces),
			// no second scheme appears before '@', and firstTok is not a host:port
			// followed by unrelated prose with an email address.
			if idx := strings.LastIndexByte(seg, '@'); idx > 0 {
				afterAt := seg[idx+1:]
				beforeAt := seg[:idx]
				colonInFirst := strings.IndexByte(firstTok, ':')
				pwHead := firstTok[colonInFirst+1:]
				endedAtDelim := segEnd < len(s) && (s[segEnd] == '/' || s[segEnd] == '?' || s[segEnd] == '#')
				if afterAt != "" && !strings.ContainsAny(afterAt, " \t") &&
					!strings.Contains(beforeAt, "://") &&
					!(isAllASCIIPortDigits(pwHead) && !endedAtDelim) {
					atIdx = idx
				}
			}
		}
		if atIdx > 0 {
			userinfo := seg[:atIdx]
			if colonIdx := strings.IndexByte(userinfo, ':'); colonIdx > 0 && !strings.ContainsAny(userinfo[:colonIdx], " \t") {
				pwStart := authStart + colonIdx + 1
				pwEnd := authStart + atIdx
				if !changed {
					out.Grow(len(s))
					changed = true
				}
				out.WriteString(s[pos:pwStart])
				out.WriteString(RedactedMask)
				pos = pwEnd
				continue
			}
		}
		if changed {
			out.WriteString(s[pos:authStart])
		}
		pos = authStart
	}
	if !changed {
		return s
	}
	out.WriteString(s[pos:])
	return out.String()
}

func isAllASCIIPortDigits(s string) bool {
	if len(s) == 0 || len(s) > 5 {
		return false
	}
	for i := 0; i < len(s); i++ {
		if s[i] < '0' || s[i] > '9' {
			return false
		}
	}
	return true
}

// sensitiveKey reports whether a key name (JSON key, header name, query
// parameter) carries a credential. Matching is case-insensitive and ignores
// separator style, then applies exact-or-suffix rules so that `password_hash`
// and `password` are masked while `password_policy` and `output_tokens` are not.
func sensitiveKey(key string) bool {
	n := normalizeKey(key)
	if n == "" {
		return false
	}
	if redactExactKeyNames[n] {
		return true
	}
	for _, suf := range redactKeySuffixes {
		if !strings.HasSuffix(n, suf) {
			continue
		}
		// `*pass` is the one suffix that collides with ordinary English words
		// (`bypass`, `compass` — both real names in this repo). They are
		// exempted here rather than dropped from the suffix list, because
		// `smtp_pass` / `root_pass` / `user_pass` / `db_pass` are exactly the
		// leak R10 measured. `bypass_scope` needs no exemption: it ends in
		// "scope", not in "pass", so the suffix rule never fires.
		if suf == "pass" && benignPassWord(n) {
			continue
		}
		return true
	}
	return false
}

// normalizeKey folds a key to its bare lowercase letters/digits so that
// `API_KEY`, `api-key`, `X-Api-Key` and `apiKey` all collapse to "apikey".
func normalizeKey(key string) string {
	var b strings.Builder
	b.Grow(len(key))
	for _, r := range strings.ToLower(key) {
		switch r {
		case '_', '-', '.', ' ', '\t', ':', '/':
			continue
		}
		b.WriteRune(r)
	}
	return b.String()
}
