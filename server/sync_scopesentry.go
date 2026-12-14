package server

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/Autumn-27/artex/db"
	"github.com/Autumn-27/artex/mcphttp"
)

// 资产同步（ScopeSentry 数据源）。
//
// ScopeSentry 是一个 ASM 资产测绘平台，通过其 MCP 接口按【项目】/【任务】两个维度
// 拉取子域名、Web 应用、服务等资产，映射为 ARTEX 的公司 + 资产模型。数据源本身是
// 一个名为 "ScopeSentry" 的 http 传输 MCP 行（url + X-API-Key 头保存在 mcp_servers）。
//
// 与 agent 工具层不同，这里用 mcphttp.Client.Call 直接调用 MCP 工具、拿原始 JSON，
// 不触发 AskUser 权限弹窗（后台批量同步）。

const (
	scopeSentryMCPName = "ScopeSentry"
	syncMaxPerType     = 5000 // 单目标单类型的入库保护上限
	syncDefaultPage    = 100
	// perf #300: queryInt only enforced n > 0, so ?size=1000000 was forwarded
	// verbatim to the upstream MCP (list_projects_data / list_tasks) — upstream
	// load plus a correspondingly huge response body fed straight into our decoder.
	// syncSSRun already caps its page_size at 500; use the same bound here.
	syncMaxPageSize = 500
	// perf #301: errs/warnings grew linearly with the asset count (up to
	// syncMaxPerType per target+type, each entry a string carrying host/URL), so a
	// multi-target sync could serialize tens of thousands of strings into one
	// response. Keep the field names and shapes; only truncate the content.
	syncMaxListEntries = 200
	// Request-body bound for POST /api/sync/scopesentry/sync (same 2MiB budget as
	// the other mutation endpoints in this package).
	maxSyncRequestBodyBytes = 2 << 20
)

// findMCPByName returns the MCP server row with the given name, or nil.
func (s *Server) findMCPByName(name string) (*db.MCPServer, error) {
	all, err := s.m.pg.ListMCP()
	if err != nil {
		return nil, err
	}
	for _, m := range all {
		if m.Name == name {
			return m, nil
		}
	}
	return nil, nil
}

// scopeSentryClient dials the configured ScopeSentry MCP (http transport). The env
// map doubles as HTTP headers (X-API-Key). Callers must Close the client.
func (s *Server) scopeSentryClient(ctx context.Context) (*mcphttp.Client, error) {
	m, err := s.findMCPByName(scopeSentryMCPName)
	if err != nil {
		return nil, err
	}
	if m == nil {
		return nil, fmt.Errorf("数据源 %s 不存在，请先创建", scopeSentryMCPName)
	}
	if m.URL == "" {
		return nil, fmt.Errorf("数据源 %s 未配置 URL，请先配置", scopeSentryMCPName)
	}
	return mcphttp.New(ctx, m.Name, m.URL, jsonStrMap(m.Env), m.Insecure)
}

// scopeSentryErrText 返回可以展示给调用方的 ScopeSentry 数据源故障文案。
//
// R108：这三处此前是 `writeErr(w, 502, err.Error())`。scopeSentryClient 的第一步
// 是 findMCPByName → s.m.pg.ListMCP()，所以数据库一有故障（连接池关闭、SQLSTATE、
// 表名/列名）驱动原文就顺着 502 响应回显给客户端 —— 与 F121/F129 清扫的
// `writeErr(w, 500, err.Error())` 是同一类泄露，只因状态码是 502 而不在那批的
// 替换范围内。
//
// 保留 502（上游数据源故障）与「数据源 X 不存在/未配置 URL」这两条**刻意面向用户**
// 的配置提示；只有底层故障（含驱动错误、header 名非法、拨号失败）被泛化。判据复用
// isPublicErr 之外的独立白名单，避免把 db sentinel 的措辞泄露成不一致的中文。
func scopeSentryErrText(err error) string {
	if err == nil {
		return ""
	}
	msg := err.Error()
	// 配置类提示：handler 自己构造，措辞固定且面向用户，不含内部细节。
	if strings.HasPrefix(msg, "数据源 ") {
		return msg
	}
	logHiddenErr(err)
	return "ScopeSentry 数据源不可用，请检查数据源配置后重试"
}

// envHasValue reports whether the env/header map has any non-empty value
// (i.e. an API key / Authorization header was filled in).
func envHasValue(raw json.RawMessage) bool {
	for _, v := range jsonStrMap(raw) {
		if strings.TrimSpace(v) != "" {
			return true
		}
	}
	return false
}

// ---------- GET /api/sync/scopesentry/status ----------

func (s *Server) syncSSStatus(w http.ResponseWriter, r *http.Request) {
	if s.pg(w) == nil {
		return
	}
	m, err := s.findMCPByName(scopeSentryMCPName)
	if err != nil {
		// fix(F129): findMCPByName 走 ListMCP（DB 查询），原先直接回显 err.Error()
		// 会把驱动/表名细节带给客户端；改用统一工具（细节转服务端日志）。
		writeStoreErr(w, err)
		return
	}
	resp := map[string]any{
		"exists":     m != nil,
		"configured": false,
		"enabled":    false,
		"reachable":  false,
		"tools":      []string{},
	}
	if m == nil {
		writeJSON(w, 200, resp)
		return
	}
	configured := m.URL != "" && envHasValue(m.Env)
	resp["configured"] = configured
	resp["enabled"] = m.Enabled
	resp["url"] = m.URL
	if m.Tools != nil {
		resp["tools"] = m.Tools
	}
	// Light reachability probe only when it can actually connect.
	if configured && m.Enabled {
		ctx, cancel := context.WithTimeout(r.Context(), 12*time.Second)
		defer cancel()
		if cl, cerr := mcphttp.New(ctx, m.Name, m.URL, jsonStrMap(m.Env), m.Insecure); cerr == nil {
			if _, terr := cl.Tools(ctx); terr == nil {
				resp["reachable"] = true
			}
			_ = cl.Close()
		}
	}
	writeJSON(w, 200, resp)
}

// ---------- POST /api/sync/scopesentry/datasource ----------
// Creates the placeholder row if missing, and/or sets URL + API key and enables it.

func (s *Server) syncSSDatasource(w http.ResponseWriter, r *http.Request) {
	pg := s.pg(w)
	if pg == nil {
		return
	}
	var body struct {
		URL    string `json:"url"`
		APIKey string `json:"api_key"`
	}
	_ = decode(r, &body) // empty body = just create the placeholder
	body.URL = strings.TrimSpace(body.URL)
	body.APIKey = strings.TrimSpace(body.APIKey)

	m, err := s.findMCPByName(scopeSentryMCPName)
	if err != nil {
		// fix(F129): findMCPByName 走 ListMCP（DB 查询），原先直接回显 err.Error()
		// 会把驱动/表名细节带给客户端；改用统一工具（细节转服务端日志）。
		writeStoreErr(w, err)
		return
	}
	if m == nil {
		m = &db.MCPServer{Name: scopeSentryMCPName, Transport: "http", Env: json.RawMessage(`{"X-API-Key":""}`)}
	}
	if body.URL != "" {
		m.URL = body.URL
	}
	if body.APIKey != "" {
		env, _ := json.Marshal(map[string]string{"X-API-Key": body.APIKey})
		m.Env = env
	}
	// Enable only once it can actually be used.
	m.Enabled = m.URL != "" && envHasValue(m.Env)

	id, err := pg.SaveMCP(m)
	if err != nil {
		writeStoreErr(w, err)
		return
	}
	m.ID = id
	// Best-effort tool discovery so the status card shows tools right away.
	if m.Enabled {
		ctx, cancel := context.WithTimeout(r.Context(), 30*time.Second)
		_ = s.discoverAndCacheMCP(ctx, m)
		cancel()
	}
	writeJSON(w, 200, map[string]any{"id": id, "enabled": m.Enabled})
}

// ---------- GET /api/sync/scopesentry/projects ----------

func (s *Server) syncSSProjects(w http.ResponseWriter, r *http.Request) {
	if s.pg(w) == nil {
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), 60*time.Second)
	defer cancel()
	cl, err := s.scopeSentryClient(ctx)
	if err != nil {
		writeErr(w, 502, scopeSentryErrText(err))
		return
	}
	defer cl.Close()

	args := map[string]any{
		"pageIndex": queryInt(r, "page", 1),
		"pageSize":  queryIntBounded(r, "size", 50, syncMaxPageSize),
	}
	if q := r.URL.Query().Get("search"); q != "" {
		args["search"] = q
	}
	text, err := cl.Call(ctx, "list_projects_data", args)
	if err != nil {
		writeErr(w, 502, "list_projects_data 失败: "+err.Error())
		return
	}
	// {result:{All:[{id,name,logo,AssetCount,tag}], <tag>:[...]}, tag:{...}}
	var env struct {
		Result map[string]json.RawMessage `json:"result"`
		Tag    map[string]int             `json:"tag"`
	}
	if err := json.Unmarshal([]byte(text), &env); err != nil {
		writeErr(w, 502, "解析项目列表失败: "+err.Error())
		return
	}
	projects := json.RawMessage("[]")
	if raw, ok := env.Result["All"]; ok && len(raw) > 0 {
		projects = raw
	}
	writeJSON(w, 200, map[string]any{"projects": projects, "tag": env.Tag})
}

// ---------- GET /api/sync/scopesentry/tasks ----------

func (s *Server) syncSSTasks(w http.ResponseWriter, r *http.Request) {
	if s.pg(w) == nil {
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), 60*time.Second)
	defer cancel()
	cl, err := s.scopeSentryClient(ctx)
	if err != nil {
		writeErr(w, 502, scopeSentryErrText(err))
		return
	}
	defer cl.Close()

	args := map[string]any{
		"pageIndex": queryInt(r, "page", 1),
		"pageSize":  queryIntBounded(r, "size", 50, syncMaxPageSize),
	}
	if q := r.URL.Query().Get("search"); q != "" {
		args["search"] = q
	}
	text, err := cl.Call(ctx, "list_tasks", args)
	if err != nil {
		writeErr(w, 502, "list_tasks 失败: "+err.Error())
		return
	}
	var env struct {
		List json.RawMessage `json:"list"`
	}
	if err := json.Unmarshal([]byte(text), &env); err != nil {
		writeErr(w, 502, "解析任务列表失败: "+err.Error())
		return
	}
	tasks := env.List
	if len(tasks) == 0 {
		tasks = json.RawMessage("[]")
	}
	writeJSON(w, 200, map[string]any{"tasks": tasks})
}

// ---------- POST /api/sync/scopesentry/sync ----------

type ssSyncReq struct {
	Dimension     string   `json:"dimension"`   // "project" | "task"
	Targets       []string `json:"targets"`     // project ObjectIDs, or task names
	AssetTypes    []string `json:"asset_types"` // subdomain | app | service
	CreateCompany bool     `json:"create_company"`
	PageSize      int      `json:"page_size"`
}

func (s *Server) syncSSRun(w http.ResponseWriter, r *http.Request) {
	if s.pg(w) == nil {
		return
	}
	as := s.assetStore()
	cs := s.companyStore()
	if as == nil || cs == nil {
		writeErr(w, 503, "database unavailable")
		return
	}
	var req ssSyncReq
	// perf #301 (same class): the targets list was decoded from an unbounded body.
	// 2MiB still fits ~70k ObjectIDs, far beyond any selectable list.
	r.Body = http.MaxBytesReader(w, r.Body, maxSyncRequestBodyBytes)
	if err := decode(r, &req); err != nil {
		var tooLarge *http.MaxBytesError
		if errors.As(err, &tooLarge) {
			writeErr(w, http.StatusRequestEntityTooLarge, "请求正文过大")
			return
		}
		writeErr(w, 400, "invalid JSON: "+err.Error())
		return
	}
	if req.Dimension != "project" && req.Dimension != "task" {
		writeErr(w, 400, "dimension 必须是 project 或 task")
		return
	}
	if len(req.Targets) == 0 {
		writeErr(w, 400, "targets 不能为空")
		return
	}
	if len(req.AssetTypes) == 0 {
		req.AssetTypes = []string{"subdomain", "service", "app"}
	}
	pageSize := req.PageSize
	if pageSize <= 0 || pageSize > 500 {
		pageSize = syncDefaultPage
	}

	// 资产闸门：同步写入前先把规则集装载好。失败即 fail-closed 整批中止——外部同步
	// 不能成为绕过内置黑名单/白名单的第二条写入路径。同步无任务上下文，只取全局规则。
	ssBlockRules, ssAllowRules, err := as.AssetGateRules(0)
	if err != nil {
		// 观测:闸门装载失败的 fail-closed 此前只回在响应体里。同步失败时
		// 「规则读不到」与「ScopeSentry 侧故障」在日志上必须能区分(OCR/R16)。
		log.Printf("[sync] [资产闸门] 加载资产拦截规则失败，本次 %d 个目标未同步任何资产: %v", len(req.Targets), err)
		// R78: err here is the raw pgx error from AssetStore.AssetGateRules (this endpoint is
		// not on any writeStoreErr path), so it used to echo driver text — the same leak class
		// F121/F129 swept. Keep the fail-closed wording, move the driver detail to the log.
		writeStoreErrMsg(w, err, "[资产闸门] 加载资产拦截规则失败，为安全起见本次未同步任何资产")
		return
	}

	ctx, cancel := context.WithTimeout(r.Context(), 10*time.Minute)
	defer cancel()
	cl, err := s.scopeSentryClient(ctx)
	if err != nil {
		writeErr(w, 502, scopeSentryErrText(err))
		return
	}
	defer cl.Close()

	synced := map[string]int{"subdomain": 0, "app": 0, "service": 0, "ip": 0}
	var companies []string
	var warnings, errs []string
	madeCompany := false
	// 观测:被闸门拒绝的条数单独计数。此前拒绝只作为一条字符串混在 errs 里返回给
	// 前端,日志无痕——「同步进来 0 条」到底是闸门全拒、还是 ScopeSentry 拉不到,
	// 事后无法定位。这里只累加一个计数器,不改变任一条的既有处理路径。
	gateDenied := 0

	for _, target := range req.Targets {
		filter := map[string]any{}
		switch req.Dimension {
		case "project":
			filter["project"] = []string{target}
			if req.CreateCompany {
				name, roots, perr := s.ssProjectMeta(ctx, cl, target)
				if perr != nil {
					warnings = append(warnings, fmt.Sprintf("项目 %s 详情获取失败: %v", target, perr))
				} else if name != "" {
					cid, cerr := cs.UpsertByName(name)
					if cerr != nil {
						warnings = append(warnings, fmt.Sprintf("公司 %s 创建失败: %v", name, cerr))
					} else {
						companies = append(companies, name)
						madeCompany = true
						if len(roots) > 0 {
							// F50: all four results used to be discarded, so a company
							// whose scope write failed (or whose root domains were
							// unparsable) synced its assets with NO attribution and left
							// no trace anywhere — the response said success and the log
							// said nothing. The counts are now logged unconditionally and
							// a genuine failure is surfaced in "warnings".
							//
							// Not escalated to a whole-sync failure on purpose: the scope
							// is a side effect that feeds RecomputeAttribution, while the
							// asset ingest below is the operation the user asked for. One
							// bad project root must not discard every other target's (and
							// this target's own) successfully ingested assets, so this
							// stays a warning. "skipped" is deliberately NOT warned on:
							// re-syncing a project legitimately re-adds an existing scope.
							scopeAdded, scopeSkipped, scopeInvalid, scopeErrors := cs.AddScope(cid, roots, "scopesentry:"+name)
							log.Printf("[sync] 公司范围写入: 公司 %s (id=%d) 目标根域 %v → 新增 %d/跳过 %d/无效 %d, 存储错误 %d",
								name, cid, roots, scopeAdded, scopeSkipped, scopeInvalid, len(scopeErrors))
							for _, scopeErr := range scopeErrors {
								log.Printf("[sync] 公司范围写入失败: 公司 %s (id=%d): %s", name, cid, scopeErr)
							}
							warnings = append(warnings, scopeWriteWarnings(name, scopeInvalid, scopeErrors)...)
						}
					}
				}
			}
		case "task":
			filter["task"] = []string{target}
		}

		for _, at := range req.AssetTypes {
			ssType, ok := map[string]string{"subdomain": "subdomain", "service": "asset", "app": "app"}[at]
			if !ok {
				warnings = append(warnings, "未知资产类型，已跳过: "+at)
				continue
			}
			items, truncated, ferr := s.ssPageAll(ctx, cl, ssType, filter, pageSize)
			if ferr != nil {
				errs = append(errs, fmt.Sprintf("%s(%s) 拉取失败: %v", at, target, ferr))
				continue
			}
			if truncated {
				warnings = append(warnings, fmt.Sprintf("%s(%s) 达到 %d 条上限，已截断", at, target, syncMaxPerType))
			}
			// F113: 一批一个事务（窗口内每项一个 SAVEPOINT），替代此前逐条 upsert
			// 的 N 次提交。判定、计数与错误文案全部走同一份 ssIngestOne。
			//
			// raws 可能为空（拉取失败或全部截断）——空批次不落库、不产生错误。
			batchErrs, berr := s.ssIngestBatch(as, at, items, synced, ssBlockRules, ssAllowRules)
			if berr != nil {
				// 窗口级失败：本窗口已整批回滚（此前窗口若已提交则保持原样）。
				// 与逐条版本一样进 errs[]，绝不静默。
				errs = append(errs, fmt.Sprintf("%s(%s) 入库失败: %v", at, target, berr))
				continue
			}
			if len(batchErrs) != len(items) {
				// 防呆：错误切片必须与条目一一对应，否则计数/上报会错位。
				errs = append(errs, fmt.Sprintf("%s(%s) 入库结果与条目数不一致: %d vs %d",
					at, target, len(batchErrs), len(items)))
				continue
			}
			for i, e := range batchErrs {
				if e == "" {
					continue
				}
				if strings.Contains(e, "资产拦截规则拒绝") {
					gateDenied++
				}
				errs = append(errs, e+"（来源: "+at+"("+target+") 第 "+strconv.Itoa(i+1)+" 条）")
			}
		}
	}

	// Rebuild company attribution so freshly-synced assets attach to their company
	// (scope was written above; assets came after).
	if madeCompany {
		_ = cs.RecomputeAttribution()
	}

	// 观测:一次同步一条聚合摘要(不是每条资产一行)。有失败/拒绝/截断才值得看,
	// 全绿时只留一行 DEBUG 级别也够用的正常摘要。
	// F113: 计数只在窗口提交成功后并入(synced)，所以这里的「入库 N」= 真正提交的行数；
	// 有窗口整体回滚时，errs 里会有一条「入库失败」，N 不含那些行。
	log.Printf("[sync] 完成: 目标 %d 个, 入库 subdomain=%d app=%d service=%d ip=%d, 闸门拒绝 %d 条, 警告 %d, 错误 %d",
		len(req.Targets), synced["subdomain"], synced["app"], synced["service"], synced["ip"],
		gateDenied, len(warnings), len(errs))

	writeJSON(w, 200, map[string]any{
		"synced":    synced,
		"companies": companies,
		// perf #301: same fields/types as before, truncated to a bounded length.
		"warnings": capSyncList("警告", warnings),
		"errors":   capSyncList("错误", errs),
	})
}

// ssProjectMeta fetches a project's display name and its target root domains
// (get_project.target is a newline-separated list) for company + scope creation.
func (s *Server) ssProjectMeta(ctx context.Context, cl *mcphttp.Client, projectID string) (name string, roots []string, err error) {
	text, err := cl.Call(ctx, "get_project", map[string]any{"id": projectID})
	if err != nil {
		return "", nil, err
	}
	var p struct {
		Name   string `json:"name"`
		Target string `json:"target"`
	}
	if err := json.Unmarshal([]byte(text), &p); err != nil {
		return "", nil, err
	}
	for _, line := range strings.Split(p.Target, "\n") {
		if t := strings.TrimSpace(line); t != "" {
			roots = append(roots, t)
		}
	}
	return p.Name, roots, nil
}

// ssPageAll pages through list_assets for one asset_type + filter until an empty
// page or the protection cap. The {list:[...]} envelope has no total, so an empty
// page is the ONLY reliable end-of-data signal: a short page may simply mean the
// upstream capped the requested pageSize lower than we asked (OCR 缺陷 86).
func (s *Server) ssPageAll(ctx context.Context, cl *mcphttp.Client, ssType string, filter map[string]any, pageSize int) (items []json.RawMessage, truncated bool, err error) {
	for page := 1; ; page++ {
		args := map[string]any{"asset_type": ssType, "pageIndex": page, "pageSize": pageSize}
		if len(filter) > 0 {
			args["filter"] = filter
		}
		text, cerr := cl.Call(ctx, "list_assets", args)
		if cerr != nil {
			return items, truncated, cerr
		}
		var env struct {
			List []json.RawMessage `json:"list"`
		}
		if uerr := json.Unmarshal([]byte(text), &env); uerr != nil {
			return items, truncated, uerr
		}
		if len(env.List) == 0 {
			break
		}
		items = append(items, env.List...)
		if len(items) >= syncMaxPerType {
			items = items[:syncMaxPerType]
			truncated = true
			break
		}
		// OCR 缺陷 86: 此前用「本页条数 < 请求的 pageSize」判定末页。上游对 pageSize
		// 有更小的硬性上限时（请求 500 实际只返回 100），第一页就会被误判成最后一页，
		// 只同步到部分资产，而 truncated 仍为 false —— 调用方完全无法感知漏同步。
		// 上游的 {list:[...]} 信封没有 total，无法据此判断末页；改为只以空页
		// （上面的 len(env.List)==0）作为终止条件。这不是无界循环：items 每轮至少
		// 增加 1 条，syncMaxPerType 的截断分支必然在有限轮内命中。
	}
	return items, truncated, nil
}

// ssIngest maps one ScopeSentry asset JSON to the ARTEX asset store and upserts it.
// Returns a non-empty error string on failure. synced is incremented per kind.
//
// 闸门：ScopeSentry 是外部数据源，同步进来的资产同样会落进跨任务共享资产库、被
// agent 当作测试目标，所以必须先过资产闸门。blockRules/allowRules 由 syncSSRun
// 在循环外一次装载（同步无任务上下文 → 只取全局规则），装载失败整批中止。
// 逐条命中即跳过该条并返回原因（同批其余条目仍照常判定/落库）——不能因为
// 「数据来自内部工具」就免检。
// ssIngestBatchSize 是每批入库的条数上限。
//
// perf #218 / F113: 逐条 ingest 时每条各自一个事务（UpsertXxx →
// withCompanyScopeMutation），于是 N 条 = N 次 COMMIT/fsync —— 单目标单类型上限
// syncMaxPerType=5000 时最多 5000 次。现在按批收进一个事务
// （db.MutateAssetsBatch：一个事务 + 每项一个 SAVEPOINT，逐条隔离仍然成立）。
//
// 为什么是 500 而不是「整批一个事务」：每个资产写都要取 company-scope 咨询锁，
// 事务越长，这把锁持得越久，并发的资产写就被串行化越久（N 次短锁 vs 1 次长锁的
// 取舍）。窗口小 → fsync 多；窗口大 → 锁持得久。500 是折中：5000 条从 5000 次
// 提交降到 10 次，同时把并发写的最坏等待从「整批」压到「一批」。
// 实测见 server/f113_sync_batch_test.go：N 条 → 提交次数 = ⌈N/500⌉。
const ssIngestBatchSize = 500

// ssIngestBatch 把一批原始资产落库，返回与逐条版本逐字相同的错误字符串切片
// （下标与 raws 对齐，空串 = 该条无错误）。
//
// 返回的 error 只在「某个窗口的批量事务本身失败」时非 nil（BEGIN/锁/SAVEPOINT/
// COMMIT 级别）——此时该窗口整批回滚、一条都不能当成功。此前的窗口已经提交，
// 其条目按已写入处理；这一点与「逐条提交」在失败粒度上不同，故调用方必须按
// 窗口粒度报告，不能谎称「什么都没写」。
func (s *Server) ssIngestBatch(as *db.AssetStore, assetType string, raws []json.RawMessage, synced map[string]int, blockRules, allowRules []db.AssetInterceptRule) ([]string, error) {
	msgs := make([]string, len(raws))
	for start := 0; start < len(raws); start += ssIngestBatchSize {
		end := start + ssIngestBatchSize
		if end > len(raws) {
			end = len(raws)
		}
		window := raws[start:end]
		itemMsgs := make([]string, len(window))
		winDeltas := make([]map[string]int, len(window))
		for i := range winDeltas {
			winDeltas[i] = map[string]int{}
		}
		// fix(R73): 必须接住 MutateAssetsBatch 的返回值。此前是 `_, berr := ...` ——
		// 回调里 hard=true 的分支返回 db.AssetBatchResult{Err: errors.New(msg)}，
		// 而 MutateAssetsBatch 正是把**项级硬错误**放进 out[i].Err 交回调用方
		// （db/assets.go:190 `out[i] = AssetBatchResult{Err: itemErr}`，随后
		// `return out, nil`）。丢弃返回值 ⇒ itemMsgs[i] 在 hard 分支上永远是空串。
		//
		// 后果（不是日志问题，是**错误被静默吞掉**）：ssIngestOne 里所有
		// UpsertXxx 失败（subdomain/app/service/endpoint 的 upsert 报错）都走
		// hard=true，于是这些条目既不进 synced、也不进 errors[]；ssIngestBatch 返回
		// 的 msgs 里对应位置是 ""，syncSSRun 的 `if e == "" { continue }` 直接跳过
		// （server/sync_scopesentry.go:423）→ 响应 200 且 errors[] 里没有任何记录，
		// 用户看到的是「同步成功」，而库里这些资产一条都没有。这与本函数的 doc
		// comment（「空串 = 该条无错误」）直接矛盾，也是 F113 从「逐条提交」收成
		// 批量窗口时引入的回归：逐条版本里每个 UpsertXxx 的错误都被 append 进 errs。
		// 窗口级失败（berr != nil，整批回滚）仍走下面那条分支，语义不变。
		out, berr := as.MutateAssetsBatch(len(window), func(scoped *db.AssetStore, i int) (db.AssetBatchResult, error) {
			hard, msg := s.ssIngestOne(scoped, assetType, window[i], winDeltas[i], blockRules, allowRules)
			if hard {
				// 返回错误 → MutateAssetsBatch 回滚本项 SAVEPOINT（等同逐条版本里
				// 该条自己那个事务回滚），并把 msg 作为本项错误交回调用方。
				if msg == "" {
					msg = assetType + " 写入失败"
				}
				return db.AssetBatchResult{}, errors.New(msg)
			}
			// 软错误：条目已写入，只有子项被拒（如 subdomain.ip[] 里某个 IP 被闸门
			// 拒绝）——行必须保留，错误仍要上报。
			itemMsgs[i] = msg
			return db.AssetBatchResult{}, nil
		})
		if berr != nil {
			return nil, fmt.Errorf("第 %d..%d 条（共 %d 条）: %w", start+1, end, len(window), berr)
		}
		// 计数只在窗口提交成功之后并入：窗口整体回滚时 synced 必须一动不动，
		// 否则响应会报出「同步了 N 条」而库里一条都没有（此前逐条提交正是逐条累加）。
		for i := range window {
			// fix(R73): 项级硬错误回填到该条的消息位。软错误已由回调写进 itemMsgs[i]，
			// 二者互斥（hard 分支不写 itemMsgs，soft 分支不返回 Err），故按 Err 覆盖
			// 是安全的；错误文案与逐条版本的 append 内容同源（都是 ssIngestOne 的 msg）。
			if i < len(out) && out[i].Err != nil {
				itemMsgs[i] = out[i].Err.Error()
			}
			for kind, n := range winDeltas[i] {
				synced[kind] += n
			}
			msgs[start+i] = itemMsgs[i]
		}
	}
	return msgs, nil
}

// ssIngest 是「单条」入口，保留原签名给既有调用方与闸门用例（server/f6_*、
// server/f86_*）：它现在就是 ssIngestBatch 的 1 条窗口，判定/落库/文案与批量
// 路径共用同一份 ssIngestOne，不存在第二份实现。
func (s *Server) ssIngest(as *db.AssetStore, assetType string, raw json.RawMessage, synced map[string]int, blockRules, allowRules []db.AssetInterceptRule) string {
	msgs, err := s.ssIngestBatch(as, assetType, []json.RawMessage{raw}, synced, blockRules, allowRules)
	if err != nil {
		return assetType + " 写入事务失败: " + err.Error()
	}
	if len(msgs) == 0 {
		return ""
	}
	return msgs[0]
}

// ssIngestOne 是一条资产的确定性落库核心（无事务管理）：闸门判定 + Upsert + 计数。
// 返回值 (hard, msg)：
//   - hard=true：该条没能写入（或写入已被 SAVEPOINT 回滚），msg 必须上报；
//   - hard=false, msg=="n"：该条已写入，仅子项被拒，msg 上报但行保留；
//   - hard=false, msg==""：该条已写入且无任何问题。
func (s *Server) ssIngestOne(scoped *db.AssetStore, assetType string, raw json.RawMessage, synced map[string]int, blockRules, allowRules []db.AssetInterceptRule) (bool, string) {
	// 本地 helper：对一条待落库资产跑闸门，被拒返回可读原因。
	denied := func(item db.AssetGateInput, label string) string {
		if d, _ := db.EvaluateAssetGateInputs(blockRules, allowRules, []db.AssetGateInput{item}); !d.Allowed {
			return "资产 " + label + " 被资产拦截规则拒绝，已跳过：" + d.Reason
		}
		return ""
	}
	switch assetType {
	case "subdomain":
		var it struct {
			Host  string   `json:"host"`
			Type  string   `json:"type"`
			Value []string `json:"value"`
			IP    []string `json:"ip"`
		}
		if err := json.Unmarshal(raw, &it); err != nil {
			return true, "subdomain 解析失败: " + err.Error()
		}
		if it.Host == "" {
			return false, ""
		}
		if reason := denied(db.AssetGateInput{
			Type: "subdomain", Domain: it.Host, BoundDomains: it.IP, IP: firstNonEmpty(it.IP...),
			RecordType: it.Type, RecordValue: it.Value,
		}, it.Host); reason != "" {
			return false, reason
		}
		if _, err := scoped.UpsertSubdomain(db.UpsertSubdomainReq{Domain: it.Host, RecordType: it.Type, RecordValue: it.Value}); err != nil {
			return true, "subdomain " + it.Host + ": " + err.Error()
		}
		synced["subdomain"]++
		// fix(F86 #7): 被拒的 IP 只跳过【这一条】，不再中断整批。原先是第一个被拒
		// IP 就 return，一条形如 {"host":"x","ip":["10.0.0.5","8.8.8.8"]} 的记录里
		// 10.0.0.5 被拒后，本来合法的 8.8.8.8 既不落库也不上报（synced["ip"] 同样少计）。
		// 纪律不变：被拒的仍然不注册；拒绝原因聚合后一次性返回，调用方的
		// 「资产拦截规则拒绝」计数与错误列表行为保持原样。
		// F113 语义保持：下面这条注释原文描述的是「本函数逐条提交」时 upsert 失败
		// 被丢弃的影响面。收进批量窗口后 upsert 失败会回滚本项 SAVEPOINT、不再计入
		// synced；但那段是**保守形状**——失败本来就不该被算作成功，且被拒的 IP 与
		// 聚合原因上报路径完全未变，故此处仍按原样保留说明，不改变任何一条的判定。
		var ipDenied []string
		var ipFailed []string
		for _, ip := range it.IP {
			if ip == "" {
				continue
			}
			// 闸门必须【逐条、且只按 IP 本身】判定：
			//  1. 逐条 —— 下面的 UpsertIP 是逐条落库的，只判 ips[0] 会让数组里第 2 个
			//     及之后的 IP（尤其内网/回环）绕开判定(OCR/R1 缺陷 3)；
			//  2. 只按 IP —— 不能把 it.Host 放进候选域名：否则一旦该 host 命中任务
			//     白名单（或数组里另一个 IP 命中），同一批里被污染的内网 IP 就一起被
			//     放行。IP 条目的网络身份就是它自己，凭同批其它候选获准正是这条绕过。
			//     代价是「任务白名单只写了域名」时同步进来的 IP 会被跳过（fail-closed），
			//     子域本身仍照常同步；无白名单的常规同步完全不受影响。
			if reason := denied(db.AssetGateInput{Type: "ip", IP: ip}, ip); reason != "" {
				ipDenied = append(ipDenied, reason)
				continue
			}
			// fix(F124 A): 这里此前丢弃 UpsertIP 的错误（`err == nil { synced["ip"]++ }`）。
			// 只要错误是**语句级**的（PostgreSQL 已把整个事务标记为 aborted：上游
			// cast/`::cidr` 报错、或语句被 lock_timeout/57014 取消），后续**任何**
			// 语句都会报 SQLSTATE 25P02 —— 包括 MutateAssetsBatch 收尾那句
			// RELEASE SAVEPOINT。于是回调虽然返回 (res, nil)，批次仍以
			// 「释放保存点失败(item i): current transaction is aborted」告终 →
			// ssIngestBatch 返回 (nil, err) → 本窗口（最多 ssIngestBatchSize=500 条）
			// 里**全部正常条目一起回滚**，响应还谎报「整批未写入」。F113 把逐条提交
			// 收成批量窗口后，爆炸半径从 1 条放大到 500 条。
			//
			// 修法：给**每一个 IP** 套一层自己的 SAVEPOINT（scoped.InSavepoint 的语义
			// 正是「辅助写入失败不拖垮已经写好的行」）。语句失败后 ROLLBACK TO
			// SAVEPOINT 会把事务从 aborted 状态恢复，因此：
			//   - 本项的子域行与同数组里其它 IP 全部照常保留（逐 IP 隔离）；
			//   - 本项后续语句不再被 25P02 连带击穿；
			//   - 失败原因逐条聚合进本项错误文案（errors[]），synced["ip"] 只在真正
			//     写入时累加。
			// 两个反例都被排除：只记错误继续循环 → 第二条语句起全是 25P02 噪声；
			// 直接返回 item 级错误 → 连本项已写好的子域行一起回滚，与逐条提交时代的
			// 行为不一致。
			if err := scoped.InSavepoint(func() error {
				_, uerr := scoped.UpsertIP(db.UpsertIPReq{IP: ip, BoundDomains: []string{it.Host}})
				return uerr
			}); err != nil {
				ipFailed = append(ipFailed, "IP "+ip+" 写入失败（子域 "+it.Host+" 已同步）: "+err.Error())
				continue
			}
			synced["ip"]++
		}
		if len(ipDenied) > 0 || len(ipFailed) > 0 {
			// 子域已写入（软错误）：行保留，只把被拒/写入失败的 IP 原因上报。
			return false, strings.Join(append(ipDenied, ipFailed...), "; ")
		}
	case "app":
		var it struct {
			Name        string `json:"name"`
			Category    string `json:"category"`
			Description string `json:"description"`
			ICP         string `json:"icp"`
		}
		if err := json.Unmarshal(raw, &it); err != nil {
			return true, "app 解析失败: " + err.Error()
		}
		if it.Name == "" {
			return false, ""
		}
		if _, err := scoped.UpsertApp(db.UpsertAppReq{Name: it.Name, Category: it.Category, Description: it.Description, ICP: it.ICP}); err != nil {
			return true, "app " + it.Name + ": " + err.Error()
		}
		synced["app"]++
	case "service":
		var it struct {
			Domain   string   `json:"domain"`
			IP       string   `json:"ip"`
			Port     string   `json:"port"`
			Service  string   `json:"service"`
			URL      string   `json:"url"`
			Title    string   `json:"title"`
			Status   *int     `json:"status"`
			Products []string `json:"products"`
			Icon     string   `json:"icon"`
		}
		if err := json.Unmarshal(raw, &it); err != nil {
			return true, "service 解析失败: " + err.Error()
		}
		if it.Service == "http" || it.URL != "" {
			if it.URL == "" {
				return false, ""
			}
			if reason := denied(db.AssetGateInput{Type: "service", Domain: it.Domain, IP: it.IP, URL: it.URL},
				firstNonEmpty(it.URL, it.Domain, it.IP)); reason != "" {
				return false, reason
			}
			if _, err := scoped.UpsertHTTPService(db.UpsertHTTPServiceReq{
				URL: it.URL, Technologies: it.Products, StatusCode: it.Status,
				PageTitle: it.Title, FaviconMMH3: it.Icon, IP: it.IP,
			}); err != nil {
				return true, "service " + it.URL + ": " + err.Error()
			}
		} else {
			port, _ := strconv.Atoi(it.Port)
			if reason := denied(db.AssetGateInput{Type: "service", Domain: it.Domain, IP: it.IP},
				firstNonEmpty(it.Domain, it.IP)); reason != "" {
				return false, reason
			}
			if _, err := scoped.UpsertOtherService(db.UpsertOtherServiceReq{
				Domain: it.Domain, IP: it.IP, Port: port, ServiceName: it.Service,
			}); err != nil {
				return true, "service " + it.IP + ":" + it.Port + ": " + err.Error()
			}
		}
		synced["service"]++
	}
	return false, ""
}

// scopeWriteWarnings turns the discarded AddScope results into user-visible
// warnings. Kept as a pure function so the "silent loss" contract can be asserted
// without a database: an empty return means the scope write succeeded and NOTHING
// is silently dropped (F50). Storage errors win over invalid-line counts — the
// former means no scope landed for that company, the latter only that some roots
// were unusable — and a successful partial write (invalid == 0) stays silent, so a
// healthy re-sync keeps returning the exact same response as before this change.
func scopeWriteWarnings(companyName string, invalid int, scopeErrors []string) []string {
	if len(scopeErrors) > 0 {
		return []string{fmt.Sprintf("公司 %s 的范围写入失败(资产已同步但可能未归属该企业): %s",
			companyName, strings.Join(scopeErrors, "; "))}
	}
	if invalid > 0 {
		return []string{fmt.Sprintf("公司 %s 有 %d 条范围取值无效，该公司归属可能不完整",
			companyName, invalid)}
	}
	return nil
}

// capSyncList truncates a report list to syncMaxListEntries and appends one
// "还有 N 条..." summary line in place of the dropped entries (unchanged when
// nothing was dropped, so normal syncs return the exact same response).
func capSyncList(kind string, list []string) []string {
	if len(list) <= syncMaxListEntries {
		return list
	}
	dropped := len(list) - syncMaxListEntries
	out := make([]string, 0, syncMaxListEntries+1)
	out = append(out, list[:syncMaxListEntries]...)
	return append(out, fmt.Sprintf("还有 %d 条%s未显示（已达 %d 条上限）", dropped, kind, syncMaxListEntries))
}

// firstNonEmpty 返回第一个去空格后非空的字符串，用于给闸门拒绝消息拼一个可读标识。
func firstNonEmpty(vals ...string) string {
	for _, v := range vals {
		if v = strings.TrimSpace(v); v != "" {
			return v
		}
	}
	return "(未知)"
}

// queryInt reads an int query param with a default fallback.
func queryInt(r *http.Request, key string, def int) int {
	if v := r.URL.Query().Get(key); v != "" {
		if n, err := strconv.Atoi(v); err == nil && n > 0 {
			return n
		}
	}
	return def
}

// queryIntBounded is queryInt plus an upper bound: the ScopeSentry list endpoints
// forward page/pageSize straight to the upstream MCP, so an unchecked value is
// upstream load plus a proportionally large response body (perf #300).
func queryIntBounded(r *http.Request, key string, def, max int) int {
	return clampInt(queryInt(r, key, def), 1, max)
}
