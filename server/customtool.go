package server

import (
	"bytes"
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"math"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/Autumn-27/artex/db"
	"github.com/Autumn-27/artex/traffic"
	"github.com/Autumn-27/norma/permission"
	"github.com/Autumn-27/norma/safedial"
	actool "github.com/Autumn-27/norma/tool"
)

// 本文件实现自定义工具执行器(docs/自定义工具设计.md)。system=false 的 tools 行按
// kind 分派:command(渲染命令→复用 Bash 底层 run)、script(仅 Python;写临时文件、
// stdin=参数 JSON + env TOOL_*、用配置的解释器)、http(原生请求+可设代理)。这些工具
// 像流量/编排工具一样 seed 不需要(它们本就在 tools 表),经 hostTools 注入、按绑定过滤。

// ---------- 自定义工具 CRUD ----------

type customToolReq struct {
	Key         string          `json:"key"`
	Description string          `json:"description"`
	Schema      json.RawMessage `json:"schema"`
	Agents      []string        `json:"agents"`
	Enabled     bool            `json:"enabled"`
	Kind        string          `json:"kind"` // command | script | http
	Exec        json.RawMessage `json:"exec"`
	Deferred    bool            `json:"deferred"`
}

var reToolKey = reAgentKey // 同 agent key 规则:小写字母开头 + 小写字母/数字/下划线

func (s *Server) pgCreateCustomTool(w http.ResponseWriter, r *http.Request) {
	pg := s.pg(w)
	if pg == nil {
		return
	}
	var req customToolReq
	if err := decode(r, &req); err != nil {
		writeErr(w, 400, err.Error())
		return
	}
	req.Key = strings.TrimSpace(req.Key)
	if !reToolKey.MatchString(req.Key) {
		writeErr(w, 400, "key 需小写字母开头，仅含小写字母/数字/下划线")
		return
	}
	if req.Kind != "command" && req.Kind != "script" && req.Kind != "http" && req.Kind != "shell" {
		writeErr(w, 400, "kind 需为 command / script / http / shell")
		return
	}
	if req.Kind == "http" && !hasSchemaProps(req.Schema) {
		writeErr(w, 400, "http 工具必须提供参数 JSON Schema(不能留空)")
		return
	}
	if exist, _ := pg.GetTool(req.Key); exist != nil {
		writeErr(w, 409, "该 key 已存在(内置或自定义工具)")
		return
	}
	if err := pg.CreateCustomTool(&db.Tool{
		Key: req.Key, Description: req.Description, Schema: req.Schema, Agents: req.Agents,
		Enabled: req.Enabled, Kind: req.Kind, Exec: req.Exec, Deferred: req.Deferred,
	}); err != nil {
		writeStoreErr(w, err)
		return
	}
	writeJSON(w, 200, map[string]any{"key": req.Key})
}

func (s *Server) pgUpdateCustomTool(w http.ResponseWriter, r *http.Request) {
	pg := s.pg(w)
	if pg == nil {
		return
	}
	key := r.PathValue("key")
	existing, err := pg.GetTool(key)
	if err != nil {
		writeStoreErr(w, err)
		return
	}
	if existing == nil || existing.System {
		writeErr(w, 400, "只能编辑自定义工具")
		return
	}
	var req customToolReq
	if err := decode(r, &req); err != nil {
		writeErr(w, 400, err.Error())
		return
	}
	if req.Kind != "command" && req.Kind != "script" && req.Kind != "http" && req.Kind != "shell" {
		writeErr(w, 400, "kind 需为 command / script / http / shell")
		return
	}
	if req.Kind == "http" && !hasSchemaProps(req.Schema) {
		writeErr(w, 400, "http 工具必须提供参数 JSON Schema(不能留空)")
		return
	}
	if err := pg.UpdateCustomTool(&db.Tool{
		Key: key, Description: req.Description, Schema: req.Schema, Agents: req.Agents,
		Enabled: req.Enabled, Kind: req.Kind, Exec: req.Exec, Deferred: req.Deferred,
	}); err != nil {
		writeStoreErr(w, err)
		return
	}
	writeJSON(w, 200, map[string]any{"ok": true})
}

func (s *Server) pgDeleteCustomTool(w http.ResponseWriter, r *http.Request) {
	pg := s.pg(w)
	if pg == nil {
		return
	}
	key := r.PathValue("key")
	if err := pg.DeleteCustomTool(key); err != nil {
		writeStoreErr(w, err)
		return
	}
	writeJSON(w, 200, map[string]any{"deleted": key})
}

// testToolReq is a dry-run request from the editor: run the given (possibly unsaved)
// exec spec with sample params, without persisting the tool. Same executor path as a
// real tool call — it runs arbitrary command/script/http on the server, which the
// custom-tool feature already allows, so no new capability is granted.
type testToolReq struct {
	Kind   string          `json:"kind"` // command | script | http
	Exec   json.RawMessage `json:"exec"`
	Params map[string]any  `json:"params"`
}

// pgTestCustomTool executes an exec spec once and returns its raw output + error
// flag, so the editor can debug a tool before saving it. Per-kind timeouts still
// apply from the exec spec (with defaults); the outer ceiling is a hard backstop.
func (s *Server) pgTestCustomTool(w http.ResponseWriter, r *http.Request) {
	pg := s.pg(w)
	if pg == nil {
		return
	}
	var req testToolReq
	if err := decode(r, &req); err != nil {
		writeDecodeErr(w, err)
		return
	}
	params := req.Params
	if params == nil {
		params = map[string]any{}
	}
	ctx, cancel := context.WithTimeout(r.Context(), 10*time.Minute)
	defer cancel()
	tc := &actool.ToolContext{WorkingDir: s.m.dir} // run in the project dir, like a real call
	var res actool.Result
	switch req.Kind {
	case "command":
		res, _ = s.runCommandTool(ctx, req.Exec, params, tc)
	case "script":
		res, _ = s.runScriptTool(ctx, "test", req.Exec, params, tc)
	case "http":
		res, _ = s.runHTTPTool(ctx, req.Exec, params, tc)
	case "shell":
		writeErr(w, 400, "shell 类型工具是 bash 环境声明，无可执行内容")
		return
	default:
		writeErr(w, 400, "未知工具类型: "+req.Kind)
		return
	}
	writeJSON(w, 200, map[string]any{"output": res.Flatten(), "is_error": res.IsError})
}

// ---------- Python 解释器(检测 + 入库 + 覆盖) ----------

const settingPythonInterp = "python_interpreter"

// detectPython finds a python interpreter absolute path (python3 preferred).
func detectPython() string {
	for _, c := range []string{"python3", "python"} {
		if p, err := exec.LookPath(c); err == nil {
			return p
		}
	}
	return ""
}

// pythonInterpreter resolves the interpreter: user-set > stored auto-detect > live
// detect. "" only when truly none found.
func (s *Server) pythonInterpreter() string {
	if v, ok, _ := s.m.pg.GetSetting(settingPythonInterp); ok && strings.TrimSpace(v) != "" {
		return strings.TrimSpace(v)
	}
	return detectPython()
}

// seedPythonInterpreter stores the auto-detected interpreter on startup if unset
// (never clobbers a user-set value).
//
// fix F98/R57-9: the SetSetting error used to be discarded while the log claimed
// 「自动检测到 python 解释器」 unconditionally — the setting was NOT persisted, so the
// claim was false on every restart and 自定义工具 would keep re-detecting (or fall
// back to a different interpreter) with nothing in the log to explain it. A failed
// write is retried once (the statement is a single-row idempotent upsert, so a
// replay is safe), and if it still fails the line says so explicitly instead of
// asserting success. The detected path is still usable for THIS process — only the
// persistence failed — so the log names both facts.
func (s *Server) seedPythonInterpreter() {
	if v, ok, _ := s.m.pg.GetSetting(settingPythonInterp); ok && strings.TrimSpace(v) != "" {
		return
	}
	p := detectPython()
	if p == "" {
		return
	}
	var err error
	for attempt := 1; attempt <= 2; attempt++ {
		if err = s.m.pg.SetSetting(settingPythonInterp, p); err == nil {
			log.Printf("[custom-tool] 自动检测到 python 解释器并已保存: %s", p)
			return
		}
		log.Printf("[custom-tool] 自动检测到 python 解释器 %s，但保存设置失败 (第 %d/2 次): %v", p, attempt, err)
		if attempt < 2 {
			time.Sleep(50 * time.Millisecond)
		}
	}
	// Not persisted: the next process will detect again, and a concurrently running
	// one may resolve a different interpreter. That is the state the operator needs
	// to see, so the failure is reported at error level rather than swallowed.
	log.Printf("[custom-tool] python 解释器 %s 未能持久化(setting %s)，重启后会重新检测；本次运行仍使用它",
		p, settingPythonInterp)
}

// ---------- exec 规格 ----------

type commandExec struct {
	Command   string `json:"command"`
	TimeoutMs int    `json:"timeout_ms"`
}
type scriptExec struct {
	Code      string `json:"code"`
	TimeoutMs int    `json:"timeout_ms"`
}
type httpExec struct {
	Method            string            `json:"method"`
	URL               string            `json:"url"`
	Headers           map[string]string `json:"headers"`
	Body              string            `json:"body"`
	TimeoutMs         int               `json:"timeout_ms"`
	Proxy             string            `json:"proxy"`
	UseRecordingProxy bool              `json:"use_recording_proxy"`
}

func timeoutOr(ms, def int) time.Duration {
	if ms <= 0 {
		return time.Duration(def) * time.Millisecond
	}
	return time.Duration(ms) * time.Millisecond
}

// ---------- 通用工具构造 ----------

// customTools builds CoreTools for every user-defined (system=false) tool row.
// shell-kind tools are environment hints only — they surface in the Bash tool
// description via ToolResolve and do NOT create callable tool entries here.
func (s *Server) customTools() ([]actool.CoreTool, error) {
	rows, err := s.m.pg.ListCustomTools()
	if err != nil {
		return nil, err
	}
	out := make([]actool.CoreTool, 0, len(rows))
	for _, t := range rows {
		if t.Kind == "shell" {
			continue // shell hints are handled by ToolResolve → Bash description
		}
		out = append(out, s.buildCustomTool(t))
	}
	return out, nil
}

// buildCustomTool turns one custom-tool row into a CoreTool. Empty schema → a thin
// {args:string} (薄壳工具), so command/http templates can use {args}.
func (s *Server) buildCustomTool(t *db.Tool) actool.CoreTool {
	schema := ensureSchema(t.Schema)
	key, kind, execRaw := t.Key, t.Kind, t.Exec
	run := func(ctx context.Context, in json.RawMessage, tc *actool.ToolContext) (actool.Result, error) {
		var params map[string]any
		if len(in) > 0 {
			_ = json.Unmarshal(in, &params)
		}
		if params == nil {
			params = map[string]any{}
		}
		switch kind {
		case "command":
			return s.runCommandTool(ctx, execRaw, params, tc)
		case "script":
			return s.runScriptTool(ctx, key, execRaw, params, tc)
		case "http":
			return s.runHTTPTool(ctx, execRaw, params, tc)
		default:
			return actool.Errorf("未知自定义工具类型: " + kind), nil
		}
	}
	return actool.Build(actool.Spec{
		Name: key, Description: t.Description, Schema: schema,
		Permissions: func(context.Context, json.RawMessage, permission.Context) permission.Decision {
			return permission.Allowed()
		},
		Run: run,
	})
}

// hasSchemaProps reports whether raw is a JSON-Schema object with ≥1 property.
// http tools require an explicit schema (the auto {args} shell can't name the
// {param} placeholders in URL/headers/body), so an empty schema is rejected.
func hasSchemaProps(raw json.RawMessage) bool {
	if len(raw) == 0 {
		return false
	}
	var m map[string]any
	if json.Unmarshal(raw, &m) != nil {
		return false
	}
	props, _ := m["properties"].(map[string]any)
	return len(props) > 0
}

// ensureSchema returns the tool's schema, or a thin {args:string} when none given.
func ensureSchema(raw json.RawMessage) map[string]any {
	var m map[string]any
	if len(raw) > 0 {
		_ = json.Unmarshal(raw, &m)
	}
	props, _ := m["properties"].(map[string]any)
	if len(props) > 0 {
		return m
	}
	return map[string]any{
		"type": "object",
		"properties": map[string]any{
			"args": map[string]any{"type": "string", "description": "命令/参数(自由文本)"},
		},
	}
}

// ---------- command:渲染命令 → 复用 Bash 底层 run ----------

func (s *Server) runCommandTool(ctx context.Context, execRaw json.RawMessage, params map[string]any, tc *actool.ToolContext) (actool.Result, error) {
	var spec commandExec
	if err := json.Unmarshal(execRaw, &spec); err != nil {
		return actool.Errorf("command 执行规格解析失败: " + err.Error()), nil
	}
	if strings.TrimSpace(spec.Command) == "" {
		return actool.Errorf("command 为空"), nil
	}
	cmd := renderTemplate(spec.Command, params, shellQuote)
	// 复用 Bash 也在用的底层 run(经 Bash CoreTool.Call):自动继承安全 floor/超时/
	// 代理 env/输出溢出。工具与 Bash 平级、共用底层,不经过 Bash 这个工具让模型调。
	bashIn, _ := json.Marshal(map[string]any{"command": cmd})
	if spec.TimeoutMs > 0 {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, timeoutOr(spec.TimeoutMs, 120000))
		defer cancel()
	}
	return actool.NewBash().Call(ctx, bashIn, tc)
}

// ---------- script(仅 Python):临时文件 + stdin JSON + env ----------

func (s *Server) runScriptTool(ctx context.Context, key string, execRaw json.RawMessage, params map[string]any, tc *actool.ToolContext) (actool.Result, error) {
	var spec scriptExec
	if err := json.Unmarshal(execRaw, &spec); err != nil {
		return actool.Errorf("script 执行规格解析失败: " + err.Error()), nil
	}
	if strings.TrimSpace(spec.Code) == "" {
		return actool.Errorf("script code 为空"), nil
	}
	interp := s.pythonInterpreter()
	if interp == "" {
		return actool.Errorf("未配置且未检测到 python 解释器(在系统配置里设置)"), nil
	}
	workDir := s.m.dir
	var sessionEnv []string
	if tc != nil {
		if tc.WorkingDir != "" {
			workDir = tc.WorkingDir
		}
		sessionEnv = tc.Env
	}
	body, err := execPython(ctx, interp, key, spec.Code, params, workDir, sessionEnv, timeoutOr(spec.TimeoutMs, 120000))
	if err != nil {
		return actool.Errorf(err.Error()), nil
	}
	return actool.Text(actool.Capture(tc, body)), nil
}

// maxPythonToolOutputBytes caps combined stdout+stderr captured by execPython (B-32).
var maxPythonToolOutputBytes = 4 << 20 // 4 MiB

type limitedBuffer struct {
	mu        sync.Mutex
	buf       bytes.Buffer
	limit     int
	truncated bool
}

func (lb *limitedBuffer) Write(p []byte) (int, error) {
	lb.mu.Lock()
	defer lb.mu.Unlock()
	remain := lb.limit - lb.buf.Len()
	if remain > 0 {
		if len(p) <= remain {
			lb.buf.Write(p)
		} else {
			lb.buf.Write(p[:remain])
			lb.truncated = true
		}
	} else if len(p) > 0 {
		lb.truncated = true
	}
	return len(p), nil
}

func (lb *limitedBuffer) result() (string, bool) {
	lb.mu.Lock()
	defer lb.mu.Unlock()
	return lb.buf.String(), lb.truncated
}

// killProcessTree terminates p and its descendants so an orphaned grandchild
// cannot keep stdout/stderr pipes open past timeout/cancellation (B-32).
func killProcessTree(p *os.Process) {
	if p == nil {
		return
	}
	pid := strconv.Itoa(p.Pid)
	if runtime.GOOS == "windows" {
		if err := exec.Command("taskkill", "/T", "/F", "/PID", pid).Run(); err != nil {
			_ = p.Kill()
		}
		return
	}
	_ = exec.Command("pkill", "-KILL", "-P", pid).Run()
	_ = p.Kill()
}

// execPython writes the code to a temp .py under workDir/.tools, runs it via interp
// with the params JSON on stdin + scalar params mirrored to TOOL_<NAME> env, and
// returns combined stdout+stderr (with a timeout/exit note). Standalone + testable.
func execPython(ctx context.Context, interp, key, code string, params map[string]any, workDir string, sessionEnv []string, timeout time.Duration) (string, error) {
	toolsDir := filepath.Join(workDir, ".tools")
	if err := os.MkdirAll(toolsDir, 0o755); err != nil {
		return "", err
	}
	f, err := os.CreateTemp(toolsDir, key+"-*.py")
	if err != nil {
		return "", err
	}
	tmp := f.Name()
	defer os.Remove(tmp)
	if _, err := f.WriteString(code); err != nil {
		f.Close()
		return "", err
	}
	f.Close()

	runCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	c := exec.CommandContext(runCtx, interp, tmp)
	c.Cancel = func() error {
		killProcessTree(c.Process)
		return nil
	}
	c.WaitDelay = 3 * time.Second
	c.Dir = workDir
	c.Env = append(os.Environ(), sessionEnv...) // 会话代理 env
	for k, v := range params {                  // 标量参数镜像成 TOOL_<NAME>
		if sv, ok := scalarStr(v); ok {
			c.Env = append(c.Env, "TOOL_"+strings.ToUpper(k)+"="+sv)
		}
	}
	pj, _ := json.Marshal(params)
	c.Stdin = bytes.NewReader(pj) // 参数 JSON 走 stdin
	out := &limitedBuffer{limit: maxPythonToolOutputBytes}
	c.Stdout = out
	c.Stderr = out
	err = c.Run()
	body, truncated := out.result()
	if truncated {
		body += "\n... [输出超出上限已截断] ..."
	}
	if runCtx.Err() == context.DeadlineExceeded {
		body += "\n... [超时终止] ..."
	} else if runCtx.Err() != nil {
		body += "\n... [已取消] ..."
	} else if err != nil && !errors.Is(err, exec.ErrWaitDelay) {
		body += "\n[exit: " + err.Error() + "]"
	}
	return body, nil
}

// ---------- http:原生请求 + 代理 ----------

const (
	minDynamicHTTPTimeoutMs = 1000
	maxDynamicHTTPTimeoutMs = 300000
)

func clampHTTPTimeoutMs(ms int64) int {
	if ms < minDynamicHTTPTimeoutMs {
		return minDynamicHTTPTimeoutMs
	}
	if ms > maxDynamicHTTPTimeoutMs {
		return maxDynamicHTTPTimeoutMs
	}
	return int(ms)
}

func parseDynamicTimeoutMs(v any) (int, bool) {
	switch x := v.(type) {
	case float64:
		if math.IsNaN(x) || math.IsInf(x, 0) || x <= 0 {
			return 0, false
		}
		if x >= float64(maxDynamicHTTPTimeoutMs) {
			return maxDynamicHTTPTimeoutMs, true
		}
		if x <= float64(minDynamicHTTPTimeoutMs) {
			return minDynamicHTTPTimeoutMs, true
		}
		return int(x), true
	case int:
		if x <= 0 {
			return 0, false
		}
		return clampHTTPTimeoutMs(int64(x)), true
	case int64:
		if x <= 0 {
			return 0, false
		}
		return clampHTTPTimeoutMs(x), true
	case json.Number:
		if n, err := x.Int64(); err == nil {
			if n <= 0 {
				return 0, false
			}
			return clampHTTPTimeoutMs(n), true
		}
		if f, err := x.Float64(); err == nil {
			return parseDynamicTimeoutMs(f)
		}
	}
	return 0, false
}

func applyDynamicHeaders(req *http.Request, raw any) {
	if raw == nil {
		return
	}
	var hdrs map[string]any
	switch x := raw.(type) {
	case map[string]any:
		hdrs = x
	case map[string]string:
		for k, v := range x {
			hk := strings.TrimSpace(k)
			hv := strings.TrimSpace(v)
			if hk == "" || hv == "" {
				continue
			}
			req.Header.Set(hk, hv)
		}
		return
	case string:
		trimmed := strings.TrimSpace(x)
		if !strings.HasPrefix(trimmed, "{") {
			return
		}
		if err := json.Unmarshal([]byte(trimmed), &hdrs); err != nil {
			return
		}
	default:
		return
	}
	for k, v := range hdrs {
		hk := strings.TrimSpace(k)
		if hk == "" || v == nil {
			continue
		}
		var hv string
		if sv, ok := scalarStr(v); ok {
			hv = strings.TrimSpace(sv)
		} else {
			hv = strings.TrimSpace(fmt.Sprint(v))
		}
		if hv == "" {
			continue
		}
		req.Header.Set(hk, hv)
	}
}

func (s *Server) runHTTPTool(ctx context.Context, execRaw json.RawMessage, params map[string]any, tc *actool.ToolContext) (actool.Result, error) {
	var spec httpExec
	if err := json.Unmarshal(execRaw, &spec); err != nil {
		return actool.Errorf("http 执行规格解析失败: " + err.Error()), nil
	}
	method := strings.ToUpper(strings.TrimSpace(renderHTTPTemplate(spec.Method, params)))
	if method == "" {
		method = "GET"
	}
	rawURL := strings.TrimSpace(renderHTTPTemplate(spec.URL, params))
	if rawURL == "" {
		return actool.Errorf("http url 为空"), nil
	}
	var bodyReader io.Reader
	if spec.Body != "" {
		if renderedBody := renderHTTPTemplate(spec.Body, params); renderedBody != "" {
			bodyReader = strings.NewReader(renderedBody)
		}
	}
	timeout := timeoutOr(spec.TimeoutMs, 30000)
	if ms, ok := parseDynamicTimeoutMs(params["timeout_ms"]); ok {
		timeout = time.Duration(ms) * time.Millisecond
	}
	runCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	req, err := http.NewRequestWithContext(runCtx, method, rawURL, bodyReader)
	if err != nil {
		return actool.Errorf(err.Error()), nil
	}
	for k, v := range spec.Headers {
		hk := strings.TrimSpace(k)
		if hk == "" {
			continue
		}
		rendered := strings.TrimSpace(renderHTTPTemplate(v, params))
		if rendered == "" && strings.Contains(v, "{") {
			continue
		}
		req.Header.Set(hk, rendered)
	}
	applyDynamicHeaders(req, params["headers"])
	client := &http.Client{Timeout: timeout}
	// perf: httpProxyTransport allocates a fresh Transport per call (it never caches),
	// so leaving it alone strands its idle pool until IdleConnTimeout (90s default) —
	// one residual connection + readLoop/writeLoop goroutine per HTTP tool call, which
	// accumulates fast in batch-probing scenarios. Close it once the body is drained.
	//
	// F196/R155: a nil Transport means net/http falls back to DefaultTransport, which
	// has NO egress guard — R155 measured a local listener accepting this tool's
	// request. The transport is therefore always concrete and always guarded.
	// ModeSensitive: a custom HTTP tool is an operator-authored probe step and may
	// legitimately target an internal host (the asset gate, not this guard, is what
	// bounds authorized scope). What the guard refuses is the segment no probe step
	// needs and every credential thief wants: link-local/metadata, 0.0.0.0,
	// multicast. ARTEX_EGRESS_STRICT=1 adds loopback.
	renderedProxy := strings.TrimSpace(renderHTTPTemplate(spec.Proxy, params))
	if renderedProxy == "" && !strings.Contains(spec.Proxy, "{") {
		if p, ok := params["proxy"].(string); ok && strings.TrimSpace(p) != "" {
			renderedProxy = strings.TrimSpace(p)
		}
	}
	useRec := spec.UseRecordingProxy
	if rawURP, exists := params["use_recording_proxy"]; exists {
		switch v := rawURP.(type) {
		case bool:
			useRec = v
		case string:
			switch strings.ToLower(strings.TrimSpace(v)) {
			case "true":
				useRec = true
			case "false":
				useRec = false
			}
		}
	}
	tr, err := s.httpProxyTransport(httpExec{
		Proxy:             renderedProxy,
		UseRecordingProxy: useRec,
	})
	if err != nil {
		return actool.Errorf("代理配置无效: " + err.Error()), nil
	}
	if tr == nil {
		tr = safedial.GuardNewTransport(safedial.Posture())
	} else {
		tr = safedial.GuardTransport(tr, safedial.Posture())
	}
	client.Transport = tr
	defer tr.CloseIdleConnections()
	// The guard is installed twice by GuardTransport/GuardRequests: at the dial
	// (covers DNS rebinding) and at the request (covers a proxy, where Control only
	// sees the proxy's own address — this tool has a proxy mode of its own).
	resp, err := client.Do(req)
	if err != nil {
		return actool.Errorf("请求失败: " + err.Error()), nil
	}
	// Defers run LIFO: this drain returns the connection to the idle pool first, then
	// the CloseIdleConnections above tears that pool down.
	defer resp.Body.Close()
	respBody, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	respHeaders := make(map[string]string, len(resp.Header))
	for k, vals := range resp.Header {
		respHeaders[k] = strings.Join(vals, ", ")
	}
	out := map[string]any{
		"status":  resp.StatusCode,
		"body":    string(respBody),
		"headers": respHeaders,
	}
	if resp.Request != nil && resp.Request.URL != nil {
		out["final_url"] = resp.Request.URL.String()
	}
	b, _ := json.Marshal(out)
	return actool.Text(actool.Capture(tc, string(b))), nil
}

// httpProxyTransport builds a Transport for the http tool's proxy config, or nil
// (direct). Explicit spec.Proxy (including the "direct" sentinel) always takes
// precedence over use_recording_proxy; when spec.Proxy is empty and
// use_recording_proxy is true, routes through the active system egress/recording
// proxy + trusts its MITM CA when capture is on.
// Fails closed (returns error) when a configured proxy URL is invalid or unsupported (B-32).
func (s *Server) httpProxyTransport(spec httpExec) (*http.Transport, error) {
	proxyStr := strings.TrimSpace(spec.Proxy)
	var caFile string
	if proxyStr == "" && spec.UseRecordingProxy && s.m != nil {
		if addr := s.m.ProxyAddr(); addr != "" {
			if strings.Contains(addr, "://") {
				proxyStr = addr
			} else {
				proxyStr = "http://" + addr
			}
			caFile = s.m.ProxyCACert()
		}
	}
	if proxyStr == "" || traffic.IsDirectSentinel(proxyStr) {
		if traffic.IsDirectSentinel(proxyStr) || (s.m != nil && s.m.DisableEnvProxy()) {
			return &http.Transport{Proxy: nil}, nil
		}
		return nil, nil
	}
	noProxy := ""
	if s.m != nil {
		noProxy = s.m.NoProxy()
	}
	proxyFn, err := traffic.ProxyFunc(proxyStr, noProxy)
	if err != nil {
		return nil, err
	}
	tr := &http.Transport{Proxy: proxyFn}
	if caFile != "" {
		if pem, err := os.ReadFile(caFile); err == nil {
			pool, err := x509.SystemCertPool()
			if err != nil || pool == nil {
				pool = x509.NewCertPool()
			}
			if pool.AppendCertsFromPEM(pem) {
				tr.TLSClientConfig = &tls.Config{RootCAs: pool}
			}
		}
	}
	return tr, nil
}

// ---------- helpers ----------

func identity(s string) string { return s }

// shellQuote single-quotes a value for safe interpolation into the command string
// that the Bash floor will execute.
//
// The shell is not chosen here: third_party/norma/tool runs every command through
// shellCmd(), which is `bash -c` on POSIX but **`powershell -Command` on Windows**.
// PowerShell does not treat backslash as an escape character at all, so the POSIX
// idiom `'a'\''` is not read as close-quote / literal-backslash / reopen-quote: it
// closes the string at the second apostrophe and the remainder is parsed as LIVE
// code. A parameter whose value is `a'; <cmd>; '` therefore rendered
// `'a'\''; <cmd>; '\'''` and PowerShell ran `<cmd>` (verified on this host: the
// injected command executed and created a file). Quoting per platform closes the
// gap that a POSIX-only escape leaves on the platform ARTEX actually runs on.
func shellQuote(s string) string {
	if runtime.GOOS == "windows" {
		return psQuote(s)
	}
	return "'" + strings.ReplaceAll(s, "'", `'\''`) + "'"
}

// psQuoteReplacer escapes all 5 PowerShell 5.1 single-quoted string delimiters:
// ASCII apostrophe plus Unicode left/right/low/reversed single quotation marks (B-12).
var psQuoteReplacer = strings.NewReplacer(
	"'", "''",
	"\u2018", "\u2018\u2018",
	"\u2019", "\u2019\u2019",
	"\u201a", "\u201a\u201a",
	"\u201b", "\u201b\u201b",
)

// psQuote single-quotes a value for PowerShell. Inside a single-quoted PowerShell
// string every other character — $, `, \, ", newlines, ; — is literal, while all 5
// PS 5.1 single-quote synonyms (', U+2018..U+201B) close the literal unless doubled.
func psQuote(s string) string {
	return "'" + psQuoteReplacer.Replace(s) + "'"
}

// renderTemplate replaces {name} placeholders with each param's rendered value.
//
// The scan is single-pass over the ORIGINAL template and inserted values are never
// rescanned. The previous per-key ReplaceAll loop ran over the already-replaced
// string in Go's random map order, so a value that itself contained "{other}"
// either was or was not substituted depending on iteration order (unstable output),
// and for shell commands it could pull an attacker-supplied param into the command
// line AFTER shellQuote had quoted it — e.g. tmpl "python3 tool.py {a}" with
// a="{b}", b="'; id; '" produced an unquoted `; id; ` (command injection).
func renderTemplate(tmpl string, params map[string]any, quote func(string) string) string {
	var sb strings.Builder
	sb.Grow(len(tmpl))
	for i := 0; i < len(tmpl); {
		if tmpl[i] != '{' {
			sb.WriteByte(tmpl[i])
			i++
			continue
		}
		end := strings.IndexByte(tmpl[i:], '}')
		if end < 0 { // unterminated placeholder: copy the rest verbatim
			sb.WriteString(tmpl[i:])
			break
		}
		name := tmpl[i+1 : i+end]
		v, ok := params[name]
		if !ok {
			// Unknown key: emit the brace and advance ONE byte, not past the
			// whole {...} span. The literal text is reproduced either way, but
			// skipping the span would hide any placeholder nested inside it:
			// a JSON body template like {"flag":"{flag}"} opens with '{' whose
			// first '}' closes the *inner* {flag}, so the span reads as the
			// bogus key `"flag":"{flag` — the real {flag} would then never be
			// matched and the body would ship unrendered.
			sb.WriteByte(tmpl[i])
			i++
			continue
		}
		sb.WriteString(quote(valToStr(v)))
		i += end + 1
	}
	return sb.String()
}

// isPlaceholderKey reports whether s is a valid HTTP template parameter name
// (ASCII identifier: starts with letter or '_', followed by letters, digits,
// '_', or '-'). Used by renderHTTPTemplate so omitted optional placeholders
// like {method}/{body}/{cookie}/{proxy} collapse to "" while JSON object
// literals like {"flag":"{flag}"} or {} remain untouched.
func isPlaceholderKey(s string) bool {
	if len(s) == 0 {
		return false
	}
	for i := 0; i < len(s); i++ {
		c := s[i]
		isLetter := (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') || c == '_'
		isDigit := c >= '0' && c <= '9'
		if i == 0 {
			if !isLetter {
				return false
			}
		} else if !isLetter && !isDigit && c != '-' {
			return false
		}
	}
	return true
}

// renderHTTPTemplate renders {name} placeholders for HTTP custom-tool fields
// (method, url, headers, body, proxy) in a single pass with no rescanning of
// inserted values. Unlike renderTemplate, an omitted optional placeholder whose
// name is a valid identifier resolves to "" rather than leaking literal "{name}"
// tokens onto the wire.
func renderHTTPTemplate(tmpl string, params map[string]any) string {
	var sb strings.Builder
	sb.Grow(len(tmpl))
	for i := 0; i < len(tmpl); {
		if tmpl[i] != '{' {
			sb.WriteByte(tmpl[i])
			i++
			continue
		}
		end := strings.IndexByte(tmpl[i:], '}')
		if end < 0 {
			sb.WriteString(tmpl[i:])
			break
		}
		name := tmpl[i+1 : i+end]
		if v, ok := params[name]; ok {
			sb.WriteString(valToStr(v))
			i += end + 1
			continue
		}
		if isPlaceholderKey(name) {
			i += end + 1
			continue
		}
		sb.WriteByte(tmpl[i])
		i++
	}
	return sb.String()
}

// valToStr renders a param value: scalars as-is, arrays/objects as compact JSON.
func valToStr(v any) string {
	if sv, ok := scalarStr(v); ok {
		return sv
	}
	b, _ := json.Marshal(v)
	return string(b)
}

// scalarStr returns (string, true) for scalar values, ("", false) for arrays/objects.
func scalarStr(v any) (string, bool) {
	switch x := v.(type) {
	case string:
		return x, true
	case bool:
		return fmt.Sprintf("%t", x), true
	case float64:
		if x == float64(int64(x)) {
			return fmt.Sprintf("%d", int64(x)), true
		}
		return fmt.Sprintf("%g", x), true
	case nil:
		return "", true
	default:
		return "", false
	}
}
