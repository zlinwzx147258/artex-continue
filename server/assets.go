package server

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	"strconv"
	"strings"

	"github.com/Autumn-27/artex/db"
)

// companyScopeInputs accepts both the new [{kind,value}] contract and the
// historical ["example.com","203.0.113.10"] contract.
type companyScopeInputs []db.ScopeInput

const maxCompanyMutationBodyBytes = 2 << 20

// perf #217/#218: the asset batch write endpoints decoded r.Body with no size cap
// and no item count cap. The body is buffered whole by the JSON decoder, and
// DeleteByIDs expands one placeholder per id, which blows past PostgreSQL's 65535
// bind-parameter limit; insertAssets also runs several round-trips per asset.
const (
	maxAssetMutationBodyBytes = 2 << 20 // same 2MiB budget as the company mutations
	maxAssetDeleteIDs         = 10000   // hard cap on ?ids length (well under 65535)
	maxAssetInsertItems       = 2000    // hard cap on one POST /api/assets batch
)

// decodeAssetMutationRequest bounds the request body before decoding, mirroring
// decodeCompanyMutationRequest: an oversized body is a 413, malformed JSON a 400.
func decodeAssetMutationRequest(w http.ResponseWriter, r *http.Request, value any) bool {
	r.Body = http.MaxBytesReader(w, r.Body, maxAssetMutationBodyBytes)
	if err := json.NewDecoder(r.Body).Decode(value); err != nil {
		var tooLarge *http.MaxBytesError
		if errors.As(err, &tooLarge) {
			writeErr(w, http.StatusRequestEntityTooLarge, "请求正文过大")
		} else {
			writeErr(w, http.StatusBadRequest, "invalid JSON: "+err.Error())
		}
		return false
	}
	return true
}

func decodeCompanyMutationRequest(w http.ResponseWriter, r *http.Request, value any) bool {
	r.Body = http.MaxBytesReader(w, r.Body, maxCompanyMutationBodyBytes)
	if err := json.NewDecoder(r.Body).Decode(value); err != nil {
		var tooLarge *http.MaxBytesError
		if errors.As(err, &tooLarge) {
			writeErr(w, http.StatusRequestEntityTooLarge, "请求正文过大")
		} else {
			writeErr(w, http.StatusBadRequest, "invalid JSON: "+err.Error())
		}
		return false
	}
	return true
}

func (items *companyScopeInputs) UnmarshalJSON(data []byte) error {
	var rawItems []json.RawMessage
	if err := json.Unmarshal(data, &rawItems); err != nil {
		return err
	}
	out := make([]db.ScopeInput, 0, len(rawItems))
	for i, raw := range rawItems {
		var legacy string
		if err := json.Unmarshal(raw, &legacy); err == nil {
			out = append(out, db.ScopeInput{Value: legacy})
			continue
		}
		var structured db.ScopeInput
		if err := json.Unmarshal(raw, &structured); err != nil {
			return fmt.Errorf("scope[%d] must be a string or {kind,value}", i)
		}
		out = append(out, structured)
	}
	*items = out
	return nil
}

// assetStore returns the asset store.
func (s *Server) assetStore() *db.AssetStore {
	if s.m.pg == nil {
		return nil
	}
	return s.m.pg.Assets()
}

// companyStore returns the company store.
func (s *Server) companyStore() *db.CompanyStore {
	if s.m.pg == nil {
		return nil
	}
	return s.m.pg.Companies()
}

// =====================================================================
// GET /api/companies
// =====================================================================

func (s *Server) listCompanies(w http.ResponseWriter, r *http.Request) {
	cs := s.companyStore()
	if cs == nil {
		writeErr(w, 503, "database unavailable")
		return
	}
	companies, err := cs.ListCompanies()
	if err != nil {
		writeStoreErr(w, err)
		return
	}
	writeJSON(w, 200, companies)
}

// =====================================================================
// POST /api/companies
// =====================================================================

func (s *Server) createCompany(w http.ResponseWriter, r *http.Request) {
	cs := s.companyStore()
	if cs == nil {
		writeErr(w, 503, "database unavailable")
		return
	}
	var req struct {
		Name  string             `json:"name"`
		Logo  string             `json:"logo"`
		Scope companyScopeInputs `json:"scope"`
	}
	if !decodeCompanyMutationRequest(w, r, &req) {
		return
	}
	req.Name = strings.TrimSpace(req.Name)
	if req.Name == "" {
		writeErr(w, 400, "name required")
		return
	}
	if err := db.ValidateCompanyScopeInputBounds(req.Scope); err != nil {
		writeErr(w, http.StatusBadRequest, err.Error())
		return
	}
	id, added, skipped, invalid, scopeErrs, err := cs.CreateCompanyWithScope(req.Name, req.Logo, req.Scope, "api")
	if err != nil {
		if errors.Is(err, db.ErrCompanyNameConflict) {
			writeErr(w, http.StatusConflict, "企业名称已存在")
			return
		}
		var validationErr *db.CompanyScopeValidationError
		if errors.As(err, &validationErr) {
			writeErr(w, http.StatusBadRequest, validationErr.Error())
			return
		}
		writeStoreErr(w, err)
		return
	}
	out := map[string]any{
		"id":            id,
		"created":       true,
		"scope_added":   added,
		"scope_skipped": skipped,
		"scope_invalid": invalid,
	}
	if len(scopeErrs) > 0 {
		out["scope_errors"] = scopeErrs
	}
	writeJSON(w, 201, out)
}

// =====================================================================
// GET /api/companies/{id}
// =====================================================================

func (s *Server) getCompany(w http.ResponseWriter, r *http.Request) {
	cs := s.companyStore()
	if cs == nil {
		writeErr(w, 503, "database unavailable")
		return
	}
	id, err := strconv.ParseInt(r.PathValue("id"), 10, 64)
	if err != nil {
		writeErr(w, 400, "invalid id")
		return
	}
	c, err := cs.GetCompany(id)
	if err != nil {
		writeStoreErr(w, err)
		return
	}
	if c == nil {
		writeErr(w, 404, "company not found")
		return
	}
	scope, err := cs.GetScope(id)
	if err != nil {
		writeStoreErr(w, err)
		return
	}
	writeJSON(w, 200, map[string]any{"company": c, "scope": scope})
}

// =====================================================================
// POST /api/companies/{id}/scope
// =====================================================================

func (s *Server) addCompanyScope(w http.ResponseWriter, r *http.Request) {
	cs := s.companyStore()
	if cs == nil {
		writeErr(w, 503, "database unavailable")
		return
	}
	id, err := strconv.ParseInt(r.PathValue("id"), 10, 64)
	if err != nil {
		writeErr(w, 400, "invalid company id")
		return
	}
	var req struct {
		Scope  companyScopeInputs `json:"scope"`
		Reason string             `json:"reason"`
		Reset  bool               `json:"reset"` // if true, replace existing scope
	}
	if !decodeCompanyMutationRequest(w, r, &req) {
		return
	}
	if err := db.ValidateCompanyScopeInputBounds(req.Scope); err != nil {
		writeErr(w, http.StatusBadRequest, err.Error())
		return
	}
	var added, skipped, invalid int
	var errs []string
	var mutationErr error
	if req.Reset {
		added, invalid, errs, mutationErr = cs.UpdateScopeInputsChecked(id, req.Scope, req.Reason)
	} else {
		added, skipped, invalid, errs, mutationErr = cs.AddScopeInputsChecked(id, req.Scope, req.Reason)
	}
	if mutationErr != nil {
		if errors.Is(mutationErr, db.ErrCompanyNotFound) {
			writeErr(w, http.StatusNotFound, "company not found")
			return
		}
		var validationErr *db.CompanyScopeValidationError
		if errors.As(mutationErr, &validationErr) {
			writeErr(w, http.StatusBadRequest, validationErr.Error())
			return
		}
		writeStoreErr(w, mutationErr)
		return
	}
	out := map[string]any{
		"added":   added,
		"skipped": skipped,
		"invalid": invalid,
	}
	if len(errs) > 0 {
		out["errors"] = errs
	}
	// Reported separately from errors: this is pre-existing bad data, not a fault
	// in the submitted rules, but the operator still has to see it or those assets
	// look like the IP/CIDR rules simply never match. A failure to build the
	// warning must not fail the scope write that already committed.
	if warning, err := cs.MalformedIPAssetWarning(); err == nil && warning != "" {
		out["warnings"] = []string{warning}
	}
	writeJSON(w, 200, out)
}

// =====================================================================
// DELETE /api/companies/{id}
// =====================================================================

func (s *Server) deleteCompany(w http.ResponseWriter, r *http.Request) {
	cs := s.companyStore()
	if cs == nil {
		writeErr(w, 503, "database unavailable")
		return
	}
	id, err := strconv.ParseInt(r.PathValue("id"), 10, 64)
	if err != nil {
		writeErr(w, 400, "invalid id")
		return
	}
	var req struct {
		DeleteAssets bool `json:"delete_assets"`
	}
	// The body is optional. Only an actual empty body is ignored; malformed or
	// trailing JSON is a client error. Bounded like the other asset mutations so a
	// caller cannot park an unbounded body on the decoder.
	r.Body = http.MaxBytesReader(w, r.Body, maxAssetMutationBodyBytes)
	decoder := json.NewDecoder(r.Body)
	if err := decoder.Decode(&req); err != nil {
		if !errors.Is(err, io.EOF) {
			writeErr(w, http.StatusBadRequest, "invalid JSON: "+err.Error())
			return
		}
	} else {
		var trailing any
		if err := decoder.Decode(&trailing); !errors.Is(err, io.EOF) {
			if err == nil {
				writeErr(w, http.StatusBadRequest, "invalid JSON: multiple values")
			} else {
				writeErr(w, http.StatusBadRequest, "invalid JSON: "+err.Error())
			}
			return
		}
	}

	assetsDeleted, err := s.m.DeleteCompanyWithAssets(id, req.DeleteAssets)
	if err != nil {
		if errors.Is(err, db.ErrCompanyNotFound) {
			writeErr(w, http.StatusNotFound, "company not found")
			return
		}
		writeStoreErr(w, err)
		return
	}
	writeJSON(w, 200, map[string]any{"deleted": 1, "assets_deleted": assetsDeleted})
}

// =====================================================================
// POST /api/companies/reattribute
// =====================================================================

func (s *Server) reattribute(w http.ResponseWriter, r *http.Request) {
	cs := s.companyStore()
	if cs == nil {
		writeErr(w, 503, "database unavailable")
		return
	}
	if err := cs.RecomputeAttribution(); err != nil {
		writeStoreErr(w, err)
		return
	}
	writeJSON(w, 200, map[string]any{"ok": true})
}

// =====================================================================
// GET /api/assets
// =====================================================================

const (
	defaultAssetPageSize = 50
	maxAssetPageSize     = 200
)

// assetPageLimit 把 ?limit 收敛到实际会用的页大小，并返回该【生效值】供响应回显。
//
// fix #F92: 此前 handler 把请求里的 limit 只用于查询、从不回显，于是
// ?limit=1000 会返回 200 行(被 maxAssetPageSize 截断)，而响应体里没有任何字段
// 说明这件事——前端拿「自己请求的 size」去算 Math.ceil(total/size) 会少报页数，
// 把「被截断」这件事一起掩盖掉。同类的分页端点(explorationNodes/getTraffic/
// pgListCommands)都回显生效值，这里是唯一漏掉的一个(R52 端到端实测)。
//
// 取值语义与既有的 clamp 逐字保持一致：<=0 → 默认值，>max → 上限。
func assetPageLimit(raw string) int {
	limit, _ := strconv.Atoi(raw)
	if limit <= 0 {
		return defaultAssetPageSize
	}
	if limit > maxAssetPageSize {
		return maxAssetPageSize
	}
	return limit
}

func (s *Server) listAssets(w http.ResponseWriter, r *http.Request) {
	as := s.assetStore()
	if as == nil {
		writeErr(w, 503, "database unavailable")
		return
	}
	q := r.URL.Query()
	typ := q.Get("type")
	limit := assetPageLimit(q.Get("limit"))
	offset, _ := strconv.Atoi(q.Get("offset"))
	if offset < 0 {
		offset = 0
	}

	assets := []*db.Asset{}
	var err error
	// total is the full match count ignoring limit/offset. Count first so an offset
	// beyond the last row can return an empty page without an expensive scan.
	total := 0

	if dsl := q.Get("dsl"); dsl != "" {
		if err := db.ValidateDSL(dsl); err != nil {
			writeErr(w, http.StatusBadRequest, err.Error())
			return
		}
		// task_id scopes the DSL search to a task's assets (the task detail
		// "测试资产" search); 0 means the global asset view.
		taskID, _ := strconv.ParseInt(q.Get("task_id"), 10, 64)
		total, err = as.CountDSL(dsl, typ, taskID)
		if err == nil && offset < total {
			assets, err = as.QueryDSL(dsl, typ, taskID, limit, offset)
		}
	} else {
		companyID, _ := strconv.ParseInt(q.Get("company_id"), 10, 64)
		taskID, _ := strconv.ParseInt(q.Get("task_id"), 10, 64)
		switch {
		case companyID > 0:
			total, err = as.CountByCompany(companyID, typ)
			if err == nil && offset < total {
				assets, err = as.QueryByCompany(companyID, typ, limit, offset)
			}
		case taskID > 0:
			total, err = as.CountByTask(taskID, typ)
			if err == nil && offset < total {
				assets, err = as.QueryByTask(taskID, typ, limit, offset)
			}
		default:
			if typ == "" {
				typ = "root_domain"
			}
			total, err = as.CountByType(typ)
			if err == nil && offset < total {
				assets, err = as.QueryByType(typ, limit, offset)
			}
		}
	}

	if err != nil {
		writeStoreErr(w, err)
		return
	}
	writeJSON(w, 200, map[string]any{
		"count":  len(assets),
		"total":  total,
		"assets": assets,
		// 生效的页大小与偏移，让调用者能区分「最后一页」和「被截断了」。
		// 注意 offset 回显的是【收敛后】的值(负数→0)，与 limit 同口径。
		"limit":  limit,
		"offset": offset,
	})
}

// =====================================================================
// GET /api/assets/counts
// =====================================================================

func (s *Server) assetCounts(w http.ResponseWriter, r *http.Request) {
	as := s.assetStore()
	if as == nil {
		writeErr(w, 503, "database unavailable")
		return
	}
	var counts map[string]int
	var err error
	if taskID, _ := strconv.ParseInt(r.URL.Query().Get("task_id"), 10, 64); taskID > 0 {
		counts, err = as.CountsByTypeForTask(taskID)
	} else {
		counts, err = as.CountsByType()
	}
	if err != nil {
		writeStoreErr(w, err)
		return
	}
	writeJSON(w, 200, counts)
}

// =====================================================================
// DELETE /api/assets
// =====================================================================

func (s *Server) deleteAssets(w http.ResponseWriter, r *http.Request) {
	as := s.assetStore()
	if as == nil {
		writeErr(w, 503, "database unavailable")
		return
	}
	var req struct {
		IDs []int64 `json:"ids"`
	}
	if !decodeAssetMutationRequest(w, r, &req) {
		return
	}
	if len(req.IDs) == 0 {
		writeErr(w, 400, "ids required")
		return
	}
	if len(req.IDs) > maxAssetDeleteIDs {
		writeErr(w, 400, fmt.Sprintf("ids 数量超出上限（最多 %d 条）", maxAssetDeleteIDs))
		return
	}
	deleted, err := as.DeleteByIDs(req.IDs)
	if err != nil {
		writeStoreErr(w, err)
		return
	}
	writeJSON(w, 200, map[string]any{"deleted": deleted})
}

// apiAssetLabel 返回一条待落库资产的简短标识，用于闸门拒绝消息。
// 与 agent 侧 assetInputLabel 的取值优先级保持一致：先看能定位目标的那个字段。
func apiAssetLabel(typ, domain, url, ip, appName, serviceName string) string {
	var target string
	switch {
	case strings.TrimSpace(domain) != "":
		target = strings.TrimSpace(domain)
	case strings.TrimSpace(url) != "":
		target = strings.TrimSpace(url)
	case strings.TrimSpace(ip) != "":
		target = strings.TrimSpace(ip)
	case strings.TrimSpace(appName) != "":
		target = strings.TrimSpace(appName)
	case strings.TrimSpace(serviceName) != "":
		target = strings.TrimSpace(serviceName)
	default:
		target = "(未知)"
	}
	if typ = strings.TrimSpace(typ); typ != "" {
		return fmt.Sprintf("[%s] %s", typ, target)
	}
	return target
}

// =====================================================================
// POST /api/assets
// =====================================================================

func (s *Server) insertAssets(w http.ResponseWriter, r *http.Request) {
	as := s.assetStore()
	if as == nil {
		writeErr(w, 503, "database unavailable")
		return
	}
	var req struct {
		TaskID int64 `json:"task_id"`
		Assets []struct {
			Type string `json:"type"`
			// root_domain / subdomain
			Domain      string   `json:"domain"`
			ICP         string   `json:"icp"`
			RecordType  string   `json:"record_type"`
			RecordValue []string `json:"record_value"`
			// ip
			IP           string           `json:"ip"`
			BoundDomains []string         `json:"bound_domains"`
			OpenPorts    []db.PortService `json:"open_ports"`
			// app
			AppName     string `json:"app_name"`
			BundleID    string `json:"bundle_id"`
			Category    string `json:"category"`
			Description string `json:"description"`
			AppICP      string `json:"app_icp"`
			// service http
			URL           string           `json:"url"`
			Technologies  []string         `json:"technologies"`
			StatusCode    *int             `json:"status_code"`
			ContentLength *int64           `json:"content_length"`
			PageTitle     string           `json:"page_title"`
			FaviconMMH3   string           `json:"favicon_mmh3"`
			Auth          []map[string]any `json:"auth"`
			ServiceIP     string           `json:"service_ip"`
			// service other
			Port        int    `json:"port"`
			ServiceName string `json:"service_name"`
			// endpoint
			Method string           `json:"method"`
			Params []map[string]any `json:"params"`
		} `json:"assets"`
	}
	if !decodeAssetMutationRequest(w, r, &req) {
		return
	}
	// perf #218: cap the batch before the per-asset upsert loop so one request
	// cannot trigger an unbounded number of DB round-trips.
	if len(req.Assets) > maxAssetInsertItems {
		writeErr(w, 400, fmt.Sprintf("assets 数量超出上限（最多 %d 条）", maxAssetInsertItems))
		return
	}

	// 资产闸门（安全边界）：POST /api/assets 直接把资产写进跨任务共享的资产库，
	// 而 agent 拿资产库当合法目标去打。此前这条 HTTP 路径完全不过闸门，等于用 API
	// 绕过 insert_assets 的拦截（例如把 xx.gov.cn 写进库，随后 agent 就照扫）。
	// 判定必须与 agent 侧同源：规则装载 = db.AssetGateRules，候选串提取 =
	// db.AssetGateCandidates。规则读取失败一律拒绝——绝不能把「读不到规则」当成
	// 「没有规则」，否则 DB 抖动会让内置黑名单与任务白名单一起静默失效(OCR 缺陷 1)。
	blockRules, allowRules, err := as.AssetGateRules(req.TaskID)
	if err != nil {
		// 观测:此前失败只回在 HTTP 响应体里,日志里查不到「闸门为什么把写入全拒了」。
		// 每个请求最多一条,不是热路径。
		log.Printf("[assets] task %d: [资产闸门] 加载资产拦截规则失败，本次 %d 条资产全部未写入: %v",
			req.TaskID, len(req.Assets), err)
		writeStoreErrMsg(w, err, "[资产闸门] 加载资产拦截规则失败，为安全起见本次未写入任何资产")
		return
	}
	gateInputs := make([]db.AssetGateInput, len(req.Assets))
	gateLabels := make([]string, len(req.Assets))
	for i, a := range req.Assets {
		svcIP := a.ServiceIP
		if svcIP == "" {
			svcIP = a.IP
		}
		gateInputs[i] = db.AssetGateInput{
			Type:         a.Type,
			Domain:       a.Domain,
			BoundDomains: a.BoundDomains,
			IP:           a.IP,
			ServiceIP:    svcIP,
			URL:          a.URL,
			RecordType:   a.RecordType,
			RecordValue:  a.RecordValue,
		}
		gateLabels[i] = apiAssetLabel(a.Type, a.Domain, a.URL, a.IP, a.AppName, a.ServiceName)
	}
	if d, idx := db.EvaluateAssetGateInputs(blockRules, allowRules, gateInputs); !d.Allowed {
		// 观测:闸门拒绝此前只在响应体里,没有日志也没有计数。批量导入失败时
		// 「是配置错导致全被拒」与「网络/DB 故障」在日志上无法区分(OCR/R16)。
		// 每次请求一条(整批拒绝),带任务号/条数/命中下标/规则原因。
		log.Printf("[assets] task %d: [资产闸门] 整批 %d 条资产被拒绝，本次未写入任何资产：命中下标 %d 资产 %s，原因=%s",
			req.TaskID, len(req.Assets), idx, gateLabels[idx], d.Reason)
		writeErr(w, http.StatusForbidden,
			fmt.Sprintf("资产 %d %s 被资产拦截规则拒绝，本次未写入任何资产：%s", idx, gateLabels[idx], d.Reason))
		return
	}

	type result struct {
		Index int    `json:"index"`
		ID    int64  `json:"id"`
		Type  string `json:"type"`
	}
	type errEntry struct {
		Index int    `json:"index"`
		Error string `json:"error"`
	}
	var results []result
	var errs []errEntry

	// perf #218 / F106: this loop used to call the per-asset upserts one by one,
	// and each upsert opened its own transaction + took the company-scope
	// advisory lock + committed. That made an N-item request cost N serial
	// commits (N fsyncs), strictly linear in N: measured on an empty database,
	// 1/10/50/200 items took 0.30/1.8/12.8/150.6 s.
	//
	// The batch now runs inside one transaction with a savepoint per item. The
	// response shape is unchanged: every item still lands in results[] or
	// errors[] independently, because a failed item rolls back only its own
	// savepoint instead of poisoning the whole transaction.
	batch, batchErr := as.MutateAssetsBatch(len(req.Assets), func(scoped *db.AssetStore, i int) (db.AssetBatchResult, error) {
		a := req.Assets[i]
		var id int64
		var err error
		switch a.Type {
		case "root_domain":
			id, err = scoped.UpsertRootDomain(db.UpsertRootDomainReq{Domain: a.Domain, ICP: a.ICP, TaskID: req.TaskID})
		case "ip":
			id, err = scoped.UpsertIP(db.UpsertIPReq{IP: a.IP, BoundDomains: a.BoundDomains, OpenPorts: a.OpenPorts, TaskID: req.TaskID})
		case "subdomain":
			id, err = scoped.UpsertSubdomain(db.UpsertSubdomainReq{Domain: a.Domain, RecordType: a.RecordType, RecordValue: a.RecordValue, ICP: a.ICP, TaskID: req.TaskID})
		case "app":
			id, err = scoped.UpsertApp(db.UpsertAppReq{Name: a.AppName, BundleID: a.BundleID, Category: a.Category, Description: a.Description, ICP: a.AppICP, TaskID: req.TaskID})
		case "service":
			if a.URL != "" {
				svcIP := a.ServiceIP
				if svcIP == "" {
					svcIP = a.IP
				}
				id, err = scoped.UpsertHTTPService(db.UpsertHTTPServiceReq{URL: a.URL, Technologies: a.Technologies, StatusCode: a.StatusCode, ContentLength: a.ContentLength, PageTitle: a.PageTitle, FaviconMMH3: a.FaviconMMH3, Auth: a.Auth, IP: svcIP, TaskID: req.TaskID})
			} else {
				id, err = scoped.UpsertOtherService(db.UpsertOtherServiceReq{Domain: a.Domain, IP: a.IP, Port: a.Port, ServiceName: a.ServiceName, Auth: a.Auth, TaskID: req.TaskID})
			}
		case "endpoint":
			svcIP := a.ServiceIP
			if svcIP == "" {
				svcIP = a.IP
			}
			id, err = scoped.UpsertEndpoint(db.UpsertEndpointReq{URL: a.URL, Method: a.Method, Params: a.Params, IP: svcIP, TaskID: req.TaskID})
		default:
			return db.AssetBatchResult{}, fmt.Errorf("unknown type: %s", a.Type)
		}
		if err != nil {
			return db.AssetBatchResult{}, err
		}
		res := db.AssetBatchResult{ID: id}
		if req.TaskID > 0 {
			// fix F98/R57-10: this used to be `_ = as.SetTaskAssetSource(...)`. The
			// asset row is already committed at this point, so the write cannot be
			// rolled back — but silently losing the source link meant the row showed
			// up with a blank 「来源」列 later, with the response still claiming
			// success. The agent-side twin of this call (agent/tools_insert.go) was
			// already fixed to report it as a per-item error; do the same here so the
			// caller learns the row is inconsistent instead of discovering it in the
			// UI. Reported through the existing `errors` array — no response-shape
			// change, and the item still appears in `results` with its id because the
			// asset itself really was written.
			//
			// F106: the link write now runs in its own savepoint. Previously it was
			// a separate auto-commit statement, so its failure (e.g. the task row was
			// deleted concurrently) could not affect the asset write. Inside the
			// batch transaction a bare failed statement would abort the whole batch
			// and silently drop every other item, so the savepoint keeps the old
			// behaviour: link lost, asset kept, item still reported.
			if serr := scoped.InSavepoint(func() error {
				return scoped.SetTaskAssetSource(req.TaskID, id, "api", "通过资产 API 登记", nil)
			}); serr != nil {
				res.SoftErr = fmt.Errorf("记录任务资产来源失败(资产已入库): %w", serr)
			}
		}
		return res, nil
	})
	if batchErr != nil {
		// The batch itself could not be isolated or committed — nothing is safe to
		// report as written, because the transaction was rolled back whole.
		log.Printf("[assets] task %d: 批量写入事务失败，本次 %d 条资产全部未写入: %v",
			req.TaskID, len(req.Assets), batchErr)
		writeErr(w, http.StatusInternalServerError,
			"批量写入失败，本次未写入任何资产: "+batchErr.Error())
		return
	}
	for i := range req.Assets {
		// The discriminator is the item's error, exactly as in the per-item loop
		// this replaced: an item with an error is reported in errors[] only, and
		// everything else is reported in results[] with its id.
		if batch[i].Err != nil {
			errs = append(errs, errEntry{Index: i, Error: batch[i].Err.Error()})
			continue
		}
		if batch[i].SoftErr != nil {
			errs = append(errs, errEntry{Index: i, Error: batch[i].SoftErr.Error()})
		}
		results = append(results, result{Index: i, ID: batch[i].ID, Type: req.Assets[i].Type})
	}
	writeJSON(w, 200, map[string]any{"results": results, "errors": errs})
}
