package server

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"github.com/Autumn-27/artex/db"
	actool "github.com/Autumn-27/norma/tool"
)

// 平台操作工具(给内置 Auto agent 用):建/改 skill、自定义工具、MCP。都是 host 工具,
// seed 进 tools 表、默认绑定 auto,经 hostTools 注入。复用现有 db/文件系统逻辑。

func (s *Server) platformTools() []actool.CoreTool {
	return []actool.CoreTool{
		s.toolCreateSkill(),
		s.toolUpdateSkillFile(),
		s.toolCreateCustomTool(),
		s.toolUpdateCustomTool(),
		s.toolCreateMCP(),
		s.toolUpdateMCP(),
		s.toolDeleteAssetsByHost(),
	}
}

// platformToolKeys are the tool keys the Auto agent gets bound by default.
var platformToolKeys = []string{
	"create_skill", "update_skill_file",
	"create_custom_tool", "update_custom_tool",
	"create_mcp", "update_mcp",
	"delete_assets_by_host",
}

// ---- assets ----

// toolDeleteAssetsByHost hard-deletes every asset tied to one host (exact match).
// Platform-level (not a per-task tool): operates on the global, cross-task asset库.
func (s *Server) toolDeleteAssetsByHost() actool.CoreTool {
	return wrTool("delete_assets_by_host",
		"按 host 精确删除资产：删掉该 host 的域名/子域名，以及其下的服务(service)、接口(endpoint)。\n"+
			"host 完全匹配(小写、去空格)，不是模糊/通配。\n"+
			"传根域名(如 example.com)会连带删除它的子域名及其服务/接口；传子域名(如 a.example.com)或 IP 只删该 host 自身及其服务/接口。\n"+
			"⚠️ 硬删除、作用于全局资产库(跨任务共享)、不可撤销。",
		objSchema(map[string]any{
			"host": strParam("要删除的 host：域名/子域名/IP。完全匹配，如 example.com 或 a.example.com 或 1.2.3.4"),
		}, "host"),
		func(_ context.Context, in json.RawMessage) (actool.Result, error) {
			var a struct {
				Host string `json:"host"`
			}
			if err := json.Unmarshal(in, &a); err != nil {
				return actool.Errorf("参数解析失败: " + err.Error()), nil
			}
			if strings.TrimSpace(a.Host) == "" {
				return actool.Errorf("host 不能为空"), nil
			}
			if s.m == nil {
				return actool.Errorf("资产库未初始化"), nil
			}
			as := s.assetStore()
			if as == nil {
				return actool.Errorf("资产库未初始化"), nil
			}
			counts, err := as.DeleteByHost(a.Host)
			if err != nil {
				return actool.Errorf("删除失败: " + err.Error()), nil
			}
			var total int64
			for _, n := range counts {
				total += n
			}
			return jsonResult(map[string]any{
				"host":            a.Host,
				"deleted":         total,
				"deleted_by_type": counts,
			})
		})
}

// ---- skills ----

// yamlScalar renders s as a single-line YAML scalar that cannot terminate the
// frontmatter or inject sibling keys. The values here are model-generated prose
// (descriptions routinely contain ':', '#', quotes, and hard line breaks), and a
// raw "%s" splice turns any of those into either an early `---` (the rest of the
// header is then parsed as the instruction body) or extra keys — e.g. a newline
// plus "mcps: evil-server" silently binds the skill to an MCP server and can
// overwrite `name`.
//
// Why double quotes suffice, with no YAML library:
//   - Newlines are folded to spaces FIRST, so the value can never span a line and
//     the "\n---" sequence can never be produced from the value itself.
//   - Inside a double-quoted YAML scalar the only characters needing a backslash
//     escape are '\' and '"' (YAML resolves \\ \" plus the \n/\t/\r escapes we no
//     longer emit). Escaping the backslash first keeps the pair unambiguous.
//   - A leading ':' or '#' and trailing spaces would change meaning in PLAIN
//     style; quoting sidesteps both, and \x00-\x1f (which YAML forbids verbatim,
//     including the \r the frontmatter splitter keys on) is space-folded too.
//   - Values with no special characters stay unquoted, so every file this tool
//     wrote before is byte-identical — the change is strictly additive.
//
// norma's parser reads this same header with a real YAML parser (see
// third_party/norma/skill/skill.go:parse), which resolves \\ and \" as written.
func yamlScalar(s string) string {
	// Fold every line break and other control character to a space.
	var b strings.Builder
	b.Grow(len(s))
	hadLineBreak := false
	for _, r := range s {
		if r == '\n' || r == '\r' || r == '\u2028' || r == '\u2029' {
			hadLineBreak = true
			b.WriteByte(' ')
			continue
		}
		if r == '\t' || (r < 0x20) || r == 0x7f {
			b.WriteByte(' ')
			continue
		}
		b.WriteRune(r)
	}
	raw := b.String()
	v := strings.TrimSpace(raw)
	// Never emit an empty plain scalar ("key:" would parse as null, not "").
	if v == "" {
		return `""`
	}
	needsQuote := hadLineBreak || v != raw || v == "---" || v == "..." || v == "~"
	switch v[0] {
	case ':', '#', '[', '{', '*', '&', '!', '|', '>', '-', '?', '%', '@', '`', ',', ']', '}':
		needsQuote = true
	}
	for _, r := range v {
		switch r {
		case ':', '#', '"', '\'', '\\', '\u2028', '\u2029':
			needsQuote = true
		}
		if needsQuote {
			break
		}
	}
	if !needsQuote {
		return v
	}
	return `"` + strings.NewReplacer(`\`, `\\`, `"`, `\"`).Replace(v) + `"`
}

func (s *Server) toolCreateSkill() actool.CoreTool {
	return wrTool("create_skill",
		"创建一个新 skill(写 SKILL.md，agentskills.io 规范)。name 小写字母/数字/连字符。",
		objSchema(map[string]any{
			"name":         strParam("skill 名(小写字母开头，字母/数字/连字符)"),
			"description":  strParam("skill 描述(必填，说明它做什么/何时用)"),
			"instructions": strParam("Markdown 正文说明(可选)"),
		}, "name", "description"),
		func(_ context.Context, in json.RawMessage) (actool.Result, error) {
			var a struct{ Name, Description, Instructions string }
			if err := json.Unmarshal(in, &a); err != nil {
				return actool.Errorf("参数解析失败: " + err.Error()), nil
			}
			if !validSkillName(a.Name) {
				return actool.Errorf("skill 名不合法(小写字母开头，仅字母/数字/连字符，≤64)"), nil
			}
			if strings.TrimSpace(a.Description) == "" {
				return actool.Errorf("description 必填"), nil
			}
			path := filepath.Join(s.skillDir, a.Name)
			if _, err := os.Stat(path); err == nil {
				return actool.Errorf("skill 已存在: " + a.Name), nil
			}
			if err := os.MkdirAll(path, 0o755); err != nil {
				return actool.Errorf(err.Error()), nil
			}
			var b strings.Builder
			b.WriteString("---\n")
			// bug: description comes from the model. Without quoting, a ':' / '#' /
			// quote / line break can end the frontmatter early or inject sibling keys
			// (e.g. a forged `mcps:`). `name` is already restricted to [a-z0-9-] by
			// validSkillName, so it stays a plain scalar.
			fmt.Fprintf(&b, "name: %s\n", a.Name)
			fmt.Fprintf(&b, "description: %s\n", yamlScalar(a.Description))
			b.WriteString("---\n")
			if strings.TrimSpace(a.Instructions) != "" {
				b.WriteString(a.Instructions)
			} else {
				fmt.Fprintf(&b, "## %s\n\n1. \n2. \n3. \n", a.Name)
			}
			if err := os.WriteFile(filepath.Join(path, "SKILL.md"), []byte(b.String()), 0o644); err != nil {
				_ = os.RemoveAll(path)
				return actool.Errorf(err.Error()), nil
			}
			skillFilesInvalidate(s.skillDir, a.Name)
			return actool.Text("skill created: " + a.Name), nil
		})
}

func (s *Server) toolUpdateSkillFile() actool.CoreTool {
	return wrTool("update_skill_file",
		"写/覆盖某个 skill 内的一个文件(默认 SKILL.md)。用于修改技能内容或加脚本/引用。",
		objSchema(map[string]any{
			"name":    strParam("skill 名"),
			"file":    strParam("相对路径(可选，默认 SKILL.md，如 scripts/run.py)"),
			"content": strParam("文件完整内容"),
		}, "name", "content"),
		func(_ context.Context, in json.RawMessage) (actool.Result, error) {
			var a struct{ Name, File, Content string }
			if err := json.Unmarshal(in, &a); err != nil {
				return actool.Errorf("参数解析失败: " + err.Error()), nil
			}
			if !validSkillName(a.Name) {
				return actool.Errorf("skill 名不合法"), nil
			}
			skillPath := filepath.Join(s.skillDir, a.Name)
			if _, err := os.Stat(skillPath); os.IsNotExist(err) {
				return actool.Errorf("skill 不存在: " + a.Name), nil
			}
			rel := strings.TrimSpace(a.File)
			if rel == "" {
				rel = "SKILL.md"
			}
			clean, msg := skillRelPath(rel)
			if msg != "" {
				return actool.Errorf("非法路径: " + msg), nil
			}
			full := filepath.Join(skillPath, clean)
			if err := os.MkdirAll(filepath.Dir(full), 0o755); err != nil {
				return actool.Errorf(err.Error()), nil
			}
			if err := os.WriteFile(full, []byte(a.Content), 0o644); err != nil {
				return actool.Errorf(err.Error()), nil
			}
			skillFilesInvalidate(s.skillDir, a.Name)
			return actool.Text("skill file written: " + a.Name + "/" + clean), nil
		})
}

// ---- custom tools ----

type customToolToolInput struct {
	Key         string          `json:"key"`
	Description string          `json:"description"`
	Kind        string          `json:"kind"`
	Exec        json.RawMessage `json:"exec"`
	Schema      json.RawMessage `json:"schema"`
	Agents      []string        `json:"agents"`
	Deferred    bool            `json:"deferred"`
	Enabled     *bool           `json:"enabled"`
}

func customToolSchema(keyDesc string) map[string]any {
	return objSchema(map[string]any{
		"key":         strParam(keyDesc),
		"description": strParam("发给模型的描述"),
		"kind":        strParam("shell | command | script(仅Python) | http。shell=bash 环境声明(仅告知模型该工具可在 bash 中直接调用，无需 exec/schema)；其余三种需提供 exec"),
		"exec":        map[string]any{"type": "object", "description": "执行规格(shell 类型不需要): command→{command}; script→{code}; http→{method,url,headers,body,proxy,use_recording_proxy}"},
		"schema":      map[string]any{"type": "object", "description": "参数 JSON-Schema(shell/command/script 可留空; http 必填且需含 properties)"},
		"agents":      map[string]any{"type": "array", "items": map[string]any{"type": "string"}, "description": "绑定的 agent key(可选)"},
		"deferred":    map[string]any{"type": "boolean", "description": "是否延迟(shell 类型无效；仅 command/script/http 的不常用工具才开)"},
		"enabled":     map[string]any{"type": "boolean", "description": "是否启用(默认 true)"},
	}, "key", "kind")
}

func toDBTool(a customToolToolInput) *db.Tool {
	enabled := true
	if a.Enabled != nil {
		enabled = *a.Enabled
	}
	return &db.Tool{
		Key: a.Key, Description: a.Description, Schema: a.Schema, Agents: a.Agents,
		Enabled: enabled, Kind: a.Kind, Exec: a.Exec, Deferred: a.Deferred,
	}
}

// presentJSONKeys reports which top-level keys the caller actually supplied.
//
// update_custom_tool's input struct uses value types, so an omitted field is
// indistinguishable from an explicit zero. That matters because
// db.UpdateCustomTool rewrites the WHOLE row: a partial call that only meant to
// rename a tool would otherwise wipe its description/schema/exec/agents, flip
// deferred back to false and re-enable a deliberately disabled tool.
// OCR 缺陷 77.
func presentJSONKeys(raw json.RawMessage) map[string]bool {
	out := map[string]bool{}
	var m map[string]json.RawMessage
	if json.Unmarshal(raw, &m) != nil {
		return out
	}
	for k := range m {
		out[k] = true
	}
	return out
}

func (s *Server) toolCreateCustomTool() actool.CoreTool {
	return wrTool("create_custom_tool", "【重要】当安装一些平台没有的工具时，调用该工具将安装的工具放入平台中，让平台可以调用！创建一个自定义工具(shell/command/script/http)。shell=bash 环境声明，只需 key+description+agents，无需 exec/schema。",
		customToolSchema("工具 key(小写字母开头，字母/数字/下划线)"),
		func(_ context.Context, in json.RawMessage) (actool.Result, error) {
			var a customToolToolInput
			if err := json.Unmarshal(in, &a); err != nil {
				return actool.Errorf("参数解析失败: " + err.Error()), nil
			}
			if s.m == nil || s.m.pg == nil {
				return actool.Errorf("数据源未初始化"), nil
			}
			a.Key = strings.TrimSpace(a.Key)
			if !reToolKey.MatchString(a.Key) {
				return actool.Errorf("key 需小写字母开头，仅含小写字母/数字/下划线"), nil
			}
			if a.Kind != "shell" && a.Kind != "command" && a.Kind != "script" && a.Kind != "http" {
				return actool.Errorf("kind 需为 shell / command / script / http"), nil
			}
			if a.Kind == "http" && !hasSchemaProps(a.Schema) {
				return actool.Errorf("http 工具必须提供参数 JSON Schema(不能留空)"), nil
			}
			exist, err := s.m.pg.GetTool(a.Key)
			if err != nil {
				return actool.Errorf("读取工具失败: " + err.Error()), nil
			}
			if exist != nil {
				return actool.Errorf("该 key 已存在: " + a.Key), nil
			}
			if err := s.m.pg.CreateCustomTool(toDBTool(a)); err != nil {
				return actool.Errorf(err.Error()), nil
			}
			return actool.Text("custom tool created: " + a.Key), nil
		})
}

func (s *Server) toolUpdateCustomTool() actool.CoreTool {
	return wrTool("update_custom_tool", "修改一个已有的自定义工具(按 key)。",
		customToolSchema("要修改的自定义工具 key"),
		func(_ context.Context, in json.RawMessage) (actool.Result, error) {
			var a customToolToolInput
			if err := json.Unmarshal(in, &a); err != nil {
				return actool.Errorf("参数解析失败: " + err.Error()), nil
			}
			if s.m == nil || s.m.pg == nil {
				return actool.Errorf("数据源未初始化"), nil
			}
			a.Key = strings.TrimSpace(a.Key)
			// OCR 缺陷 77: GetTool 的 error 此前被丢弃 —— 查询失败（连接抖动）时
			// existing 为 nil，会被当成「key 不存在」继续走创建，把一次可重试的
			// 读失败变成写冲突或静默覆盖；这里显式区分。
			existing, err := s.m.pg.GetTool(a.Key)
			if err != nil {
				return actool.Errorf("读取工具失败: " + err.Error()), nil
			}
			if existing == nil || existing.System {
				return actool.Errorf("只能修改自定义工具: " + a.Key), nil
			}
			// 只覆盖调用方显式给出的字段：db.UpdateCustomTool 是整行覆盖，省略的
			// description/schema/exec/agents 会被清空成 {} / []，deferred 被重置为
			// false，enabled 为 nil 时按默认 true 写入，可能把已停用的工具重新启用。
			keys := presentJSONKeys(in)
			if !keys["kind"] {
				a.Kind = existing.Kind
			}
			if a.Kind != "shell" && a.Kind != "command" && a.Kind != "script" && a.Kind != "http" {
				return actool.Errorf("kind 需为 shell / command / script / http"), nil
			}
			merged := *existing
			merged.Key = a.Key
			merged.Kind = a.Kind
			if keys["description"] {
				merged.Description = a.Description
			}
			if keys["schema"] {
				merged.Schema = a.Schema
			}
			if keys["agents"] {
				merged.Agents = a.Agents
			}
			if keys["exec"] {
				merged.Exec = a.Exec
			}
			if keys["deferred"] {
				merged.Deferred = a.Deferred
			}
			if keys["enabled"] {
				if a.Enabled == nil {
					return actool.Errorf("enabled 必须为布尔值"), nil
				}
				merged.Enabled = *a.Enabled
			}
			if merged.Kind == "http" && !hasSchemaProps(merged.Schema) {
				return actool.Errorf("http 工具必须提供参数 JSON Schema(不能留空)"), nil
			}
			if err := s.m.pg.UpdateCustomTool(&merged); err != nil {
				return actool.Errorf(err.Error()), nil
			}
			return actool.Text("custom tool updated: " + a.Key), nil
		})
}

// ---- MCP ----

type mcpToolInput struct {
	ID        int64           `json:"id"`
	Name      string          `json:"name"`
	Transport string          `json:"transport"`
	Command   string          `json:"command"`
	Args      json.RawMessage `json:"args"`
	Env       json.RawMessage `json:"env"`
	URL       string          `json:"url"`
	Enabled   *bool           `json:"enabled"`
	Insecure  *bool           `json:"insecure"`
}

func mcpSchema(withID bool) map[string]any {
	props := map[string]any{
		"name":      strParam("MCP 服务器名"),
		"transport": strParam("stdio | http / sse"),
		"command":   strParam("stdio 的启动命令(如 npx)"),
		"args":      map[string]any{"type": "array", "items": map[string]any{"type": "string"}, "description": "命令参数数组"},
		"env":       map[string]any{"type": "object", "description": "环境变量 {KEY:VALUE}"},
		"url":       strParam("http/sse 的 URL"),
		"enabled":   map[string]any{"type": "boolean", "description": "是否启用(默认 true)"},
		"insecure":  map[string]any{"type": "boolean", "description": "http: 跳过 TLS 证书校验(自签证书时置 true, 默认 false)"},
	}
	required := []string{"name", "transport"}
	if withID {
		props["id"] = map[string]any{"type": "integer", "description": "要修改的 MCP 服务器 id"}
		required = []string{"id", "name", "transport"}
	}
	return objSchema(props, required...)
}

func (a mcpToolInput) toDB() *db.MCPServer {
	enabled := true
	if a.Enabled != nil {
		enabled = *a.Enabled
	}
	insecure := false
	if a.Insecure != nil {
		insecure = *a.Insecure
	}
	return &db.MCPServer{
		ID: a.ID, Name: a.Name, Transport: a.Transport, Command: a.Command,
		Args: a.Args, Env: a.Env, URL: a.URL, Enabled: enabled, Insecure: insecure,
	}
}

func validMCPTransport(t string) bool {
	return t == "stdio" || t == "http" || t == "sse"
}

func (s *Server) toolCreateMCP() actool.CoreTool {
	return wrTool("create_mcp", "创建一个 MCP 服务器(stdio/http/sse)。创建后其工具需按 agent 可见性授权。",
		mcpSchema(false),
		func(_ context.Context, in json.RawMessage) (actool.Result, error) {
			var a mcpToolInput
			if err := json.Unmarshal(in, &a); err != nil {
				return actool.Errorf("参数解析失败: " + err.Error()), nil
			}
			if s.m == nil || s.m.pg == nil {
				return actool.Errorf("数据源未初始化"), nil
			}
			a.ID = 0
			a.Name = strings.TrimSpace(a.Name)
			a.Transport = strings.TrimSpace(a.Transport)
			if a.Name == "" || a.Transport == "" {
				return actool.Errorf("name / transport 必填"), nil
			}
			if !validMCPTransport(a.Transport) {
				return actool.Errorf("transport 需为 stdio / http / sse"), nil
			}
			id, err := s.m.pg.SaveMCP(a.toDB())
			if err != nil {
				return actool.Errorf(err.Error()), nil
			}
			return actool.Text(fmt.Sprintf("mcp created: id=%d name=%s", id, a.Name)), nil
		})
}

func (s *Server) toolUpdateMCP() actool.CoreTool {
	return wrTool("update_mcp", "修改一个已有的 MCP 服务器(按 id)。",
		mcpSchema(true),
		func(_ context.Context, in json.RawMessage) (actool.Result, error) {
			var a mcpToolInput
			if err := json.Unmarshal(in, &a); err != nil {
				return actool.Errorf("参数解析失败: " + err.Error()), nil
			}
			if s.m == nil || s.m.pg == nil {
				return actool.Errorf("数据源未初始化"), nil
			}
			if a.ID <= 0 {
				return actool.Errorf("id 必填"), nil
			}
			servers, err := s.m.pg.ListMCP()
			if err != nil {
				return actool.Errorf("读取 MCP 失败: " + err.Error()), nil
			}
			var existing *db.MCPServer
			for _, srv := range servers {
				if srv.ID == a.ID {
					existing = srv
					break
				}
			}
			if existing == nil {
				return actool.Errorf(fmt.Sprintf("MCP 服务器不存在: id=%d", a.ID)), nil
			}
			keys := presentJSONKeys(in)
			merged := *existing
			if keys["name"] {
				name := strings.TrimSpace(a.Name)
				if name == "" {
					return actool.Errorf("name 不能为空"), nil
				}
				merged.Name = name
			}
			if keys["transport"] {
				tr := strings.TrimSpace(a.Transport)
				if !validMCPTransport(tr) {
					return actool.Errorf("transport 需为 stdio / http / sse"), nil
				}
				merged.Transport = tr
			} else if !validMCPTransport(merged.Transport) {
				return actool.Errorf("transport 需为 stdio / http / sse"), nil
			}
			if keys["command"] {
				merged.Command = a.Command
			}
			if keys["args"] {
				merged.Args = a.Args
			}
			if keys["env"] {
				merged.Env = a.Env
			}
			if keys["url"] {
				merged.URL = a.URL
			}
			if keys["enabled"] {
				if a.Enabled == nil {
					return actool.Errorf("enabled 必须为布尔值"), nil
				}
				merged.Enabled = *a.Enabled
			}
			if keys["insecure"] {
				if a.Insecure == nil {
					return actool.Errorf("insecure 必须为布尔值"), nil
				}
				merged.Insecure = *a.Insecure
			}
			if _, err := s.m.pg.SaveMCP(&merged); err != nil {
				return actool.Errorf(err.Error()), nil
			}
			return actool.Text(fmt.Sprintf("mcp updated: id=%d", a.ID)), nil
		})
}
