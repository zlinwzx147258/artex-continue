package agent

import (
	"context"
	"encoding/json"
	"fmt"
	"net"
	"net/url"
	"strconv"
	"strings"

	"github.com/Autumn-27/artex/db"
	actool "github.com/Autumn-27/norma/tool"
)

// normalizeURIHostIP 把 URL host 归一化成 net.IP 与规范 IP 字面量。
//
// 实现已统一下沉到 db.NormalizeURIHostIP（db/asset_gate.go）：同一套判定同时服务
// agent 的 insert_assets、服务端 POST /api/assets，以及对已落库资产的复核
// (db/asset_intercept_match.go)。保留本函数只是 agent 内部的薄封装（历史调用点与
// B1 的测试引用它），归一化语义只有一份实现，避免副本各自漂移后被用来绕过拦截。
func normalizeURIHostIP(host string) (net.IP, string, bool) {
	return db.NormalizeURIHostIP(host)
}

// looksLikeLegacyIPv4 / legacyIPv4PartShape / isHexDigit / parseLegacyIPv4 /
// parseLegacyIPv4Part 原先在这里各有一份副本。归一化下沉到 db 后它们已无调用点，
// 删除以免留成「另一份可能被误用/漂移的实现」；唯一实现在 db/asset_gate.go。

// assetInterceptCandidates 提取一条待插入资产输入项的 域名/IP/URL 候选串，用于资产拦截匹配。
// URL 的 host 会拆出归类，使「只带 URL」的服务/端点资产也能被 域名/IP 规则命中。
func assetInterceptCandidates(item assetInputItem) (domains, ips, urls []string) {
	add := func(dst *[]string, s string) {
		if s = strings.TrimSpace(s); s != "" {
			*dst = append(*dst, s)
		}
	}
	add(&domains, item.Domain)
	for _, d := range item.BoundDomains {
		add(&domains, d)
	}
	add(&ips, item.IP)
	add(&ips, item.ServiceIP)
	add(&urls, item.URL)
	if item.URL != "" {
		if u, err := url.Parse(item.URL); err == nil {
			// 归一化后的【规范】IP 字面量才入 ips：cidr/exact_ip/fuzzy_ip 规则只认
			// 规范写法，直接用原始 host 会让 2130706433 / 0x7f.0.0.1 之类写法漏放(OCR 缺陷 6)。
			// 域名统一小写(url host 本就大小写不敏感)，避免大小写差异影响域名规则命中。
			// ok 但无 IP = 畸形写法，连域名都不当——不给绕过留降级通道。
			if ip, lit, ok := normalizeURIHostIP(u.Hostname()); ok {
				if ip != nil {
					add(&ips, lit)
				}
			} else if h := strings.ToLower(strings.TrimSpace(u.Hostname())); h != "" {
				add(&domains, h)
			}
		}
	}
	return domains, ips, urls
}

// assetInputLabel 返回一条待插入资产的简短标识，用于拦截说明消息。
func assetInputLabel(item assetInputItem) string {
	typ := strings.TrimSpace(item.Type)
	var target string
	switch {
	case strings.TrimSpace(item.Domain) != "":
		target = strings.TrimSpace(item.Domain)
	case strings.TrimSpace(item.URL) != "":
		target = strings.TrimSpace(item.URL)
	case strings.TrimSpace(item.IP) != "":
		target = strings.TrimSpace(item.IP)
	case strings.TrimSpace(item.ServiceIP) != "":
		target = strings.TrimSpace(item.ServiceIP)
	default:
		target = "(未知)"
	}
	if typ != "" {
		return fmt.Sprintf("[%s] %s", typ, target)
	}
	return target
}

// =====================================================================
// Unified asset insertion tools
// =====================================================================

// SetAssetStore wires the asset store and company store onto this ToolSet
// so the insert_assets, add_company_scope, and list_assets tools are active.
func (t *ToolSet) SetAssetStore(as *db.AssetStore, cs *db.CompanyStore) {
	t.as = as
	t.cs = cs
}

// assetInputItem is one element of the insert_assets "assets" array.
type assetInputItem struct {
	Type string `json:"type"` // root_domain|ip|subdomain|app|service|endpoint

	// ---- root_domain / subdomain ----
	Domain      string   `json:"domain"`
	ICP         string   `json:"icp"`
	RecordType  string   `json:"record_type"`
	RecordValue []string `json:"record_value"`

	// ---- ip ----
	IP           string           `json:"ip"`
	BoundDomains []string         `json:"bound_domains"`
	OpenPorts    []db.PortService `json:"open_ports"`

	// ---- app ----
	AppName     string `json:"app_name"`
	BundleID    string `json:"bundle_id"`
	Category    string `json:"category"`
	Description string `json:"description"`
	AppICP      string `json:"app_icp"`
	CompanyID   *int64 `json:"company_id"` // explicit company link (app only; others auto-attribute via scope)

	// ---- service (http) ----
	URL           string           `json:"url"`
	Technologies  []string         `json:"technologies"`
	StatusCode    *int             `json:"status_code"`
	ContentLength *int64           `json:"content_length"`
	PageTitle     string           `json:"page_title"`
	FaviconMMH3   string           `json:"favicon_mmh3"`
	Auth          []map[string]any `json:"auth"`
	ServiceName   string           `json:"service_name"`
	ServiceIP     string           `json:"service_ip"` // optional enrichment IP

	// ---- service (other) ----
	Port  int    `json:"port"`
	Proto string `json:"proto"`

	// ---- endpoint ----
	Method string           `json:"method"`
	Params []map[string]any `json:"params"`
}

// insertAssets is the unified insert_assets agent tool.
func (t *ToolSet) insertAssets() actool.CoreTool {
	return writeTool(
		"insert_assets",
		"批量登记新发现的资产，一次可混合多种类型（type 见枚举）。\n"+
			"各类型必填字段：root_domain→domain；ip→ip（须为 IPv4/IPv6，非主机名）；subdomain→domain；app→app_name；service(HTTP)→url；service(非HTTP)→service_name（ip/domain 至少填一个；**port 可选，未知请省略或填 0**，记为「端口待补」）；endpoint→url+method。其余字段含义见各自说明。\n"+
			"★这是【资产本身】的登记入口：子域/service/endpoint/指纹（技术栈、组件名+版本）/凭据都写这里；判断、推理、'未发现'类结论才用 record_fact。\n"+
			"auth/technologies/params 为追加合并(append)，不覆盖原值。\n"+
			"返回：{results:[{index,id,type}], errors:[{index,error}]}。**部分失败时整个结果是 error(IsError) 并附 failed/hint**：请按 errors[] 的 index 修正后只重发失败条目，不要当作已全部成功。",
		obj(map[string]any{
			// task_id 不暴露给模型：worker 归属哪个 task 由程序经 SetTaskID 权威赋值(见 handler)。
			"assets": map[string]any{
				"type":        "array",
				"description": "资产数组，每个元素对应一条资产记录",
				"items": obj(map[string]any{
					"type": map[string]any{
						"type":        "string",
						"enum":        []string{"root_domain", "ip", "subdomain", "app", "service", "endpoint"},
						"description": "资产类型",
					},
					// root_domain / subdomain
					"domain":      str("根域名或子域名（root_domain/subdomain 必填）"),
					"icp":         str("ICP 备案号（可选）"),
					"record_type": str("DNS 解析类型：A/AAAA/CNAME/MX 等（subdomain 可选）"),
					"record_value": map[string]any{
						"type":        "array",
						"items":       map[string]any{"type": "string"},
						"description": "DNS 解析值列表（subdomain 可选，如 [\"1.2.3.4\",\"2.3.4.5\"]）",
					},
					// ip
					"ip": str("IP 地址，必须是 IPv4/IPv6 地址，不能填主机名（主机名请用 type=subdomain 的 domain 字段）；ip 类型必填；service/endpoint 类型可填，用于关联 IP"),
					"bound_domains": map[string]any{
						"type":        "array",
						"items":       map[string]any{"type": "string"},
						"description": "该 IP 绑定的域名列表（ip 类型可选）",
					},
					"open_ports": map[string]any{
						"type":        "array",
						"description": "开放端口列表（ip 类型可选）",
						"items": obj(map[string]any{
							"port":    intp("端口号"),
							"service": str("服务名称，如 http/ssh/mysql 等（可选）"),
						}, "port"),
					},
					// app
					"app_name":    str("应用名称（app 类型必填）"),
					"bundle_id":   str("Bundle ID（app 类型可选）"),
					"category":    str("应用分类（可选）"),
					"description": str("应用描述（可选）"),
					"app_icp":     str("应用 ICP 备案（可选）"),
					"company_id":  intp("归属企业 id（app 类型可选；app 无法靠 scope 自动归因，需显式指定。id 由 add_company_scope 返回）"),
					// service (http)
					"url":         str("完整 URL，含协议和端口（HTTP 服务必填；service_type 自动设为 http）"),
					"status_code": intp("HTTP 响应状态码，如 200/301/403/404（可选）"),
					"content_length": map[string]any{
						"type":        "integer",
						"description": "HTTP 响应体字节数（可选）",
					},
					"page_title":   str("页面 <title> 内容（可选）"),
					"favicon_mmh3": str("favicon MMH3 哈希（可选）"),
					"technologies": map[string]any{
						"type":        "array",
						"items":       map[string]any{"type": "string"},
						"description": "指纹/技术栈列表，如 [\"Nginx\",\"Vue\",\"Bootstrap\"]（可选）",
					},
					"auth": map[string]any{
						"type":        "array",
						"description": "发现的认证信息列表，每条含 type/username/password 等字段（可选，追加不覆盖）",
						"items":       map[string]any{"type": "object"},
					},
					// service (other，非 HTTP)
					"service_name": str("服务名称，如 ssh/mysql/redis（service 非 HTTP 时必填）"),
					"port":         intp("端口号（service 非 HTTP 时可选；未知请省略或填 0，记为「端口待补」，不会因此拒绝）"),
					// endpoint
					"method": str("HTTP 方法：GET/POST/PUT/PATCH/DELETE 等（endpoint 必填）"),
					"params": map[string]any{
						"type":        "array",
						"description": "请求参数列表，每条含 location(query/body/header/path)/name/value/type（可选，追加不覆盖）",
						"items":       map[string]any{"type": "object"},
					},
				}, "type"),
			},
		}, "assets"),
		func(_ context.Context, in json.RawMessage) (actool.Result, error) {
			if t.as == nil {
				return actool.Errorf("insert_assets 未启用: AssetStore 未初始化"), nil
			}
			var a struct {
				Assets []assetInputItem `json:"assets"`
			}
			if err := json.Unmarshal(in, &a); err != nil {
				return actool.Errorf("invalid input: " + err.Error()), nil
			}
			// task_id 由程序权威赋值(worker: SetTaskID)，不接受模型传入——避免模型漏传/错传
			// 导致资产未归任务或归错任务。无任务上下文的调用方(auto/pentest/chat)其 t.taskID=0。
			taskID := t.taskID
			// 批量写入用的 store。注意：闭包内必须用 MutateAssetsBatch 传进来的 scoped
			// store，绝不能再走 as/t.as 上的 UpsertXxx —— 那些会各自开一个事务，
			// 等于把 F113 又改回 N 次提交。
			as := t.as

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

			// 资产闸门规则一次性载入。加载失败 = 本次调用失败：绝不能把「读不到规则」
			// 当成「没有规则」——那样 DB 抖动/超时/权限错误会让全局内置黑名单(.gov/.edu)
			// 与任务级 CIDR 白名单一起静默失效，而下面的 Upsert 仍照常执行(OCR 缺陷 1)。
			// 拦截规则 = 全局 ∪ 任务级 block；允许规则 = 任务级 allow。
			//
			// 走 db.AssetGateRules 而不是在这里手工拼：这条闸门共三处调用方
			// (insert_assets / POST /api/assets / CheckAssetsIntercept)，此前各自拼装。
			// 三份实现一旦漂移，漂移点正好落在安全边界上——比如以后给 allow 增加全局
			// 来源、或给 block 增加内置规则来源，只改 AssetGateRules 就会让本工具的
			// 拦截/白名单语义静默落后。判定与装载都只能有一份实现。
			blockRules, allowRules, err := t.as.AssetGateRules(t.taskID)
			if err != nil {
				return actool.Errorf("[资产闸门] 加载资产拦截规则失败，为安全起见本次未插入任何资产: " + err.Error()), nil
			}

			// F113: N 条 = N 次 fsync 的另一半（F111 修的是 HTTP 路径，报告了这里）。
			// 此前每条资产各自 UpsertXxx → 每条一个 withCompanyScopeMutation 事务 →
			// 每条约一次 COMMIT/fsync，耗时严格线性于条数（实测 50 条 8.5s / 116 次提交）。
			// 现在整批走 F111 的 db.MutateAssetsBatch：一个事务 + 每项一个 SAVEPOINT，
			// 于是「批内一条失败不连累其余条」与「一次提交」可以同时成立。
			//
			// 闸门刻意【留在批量事务之外】的循环里逐条判定：闸门是读规则 + 纯函数判定，
			// 不需要事务；被拒的项连事务都不进（skip 表），语义与原来逐条 continue 完全一致；
			// 同时也避免「闸门判定失败」被误记成批内某一项的错误。
			eligible := make([]bool, len(a.Assets))
			for i, item := range a.Assets {
				// 资产闸门：先拦截后允许，被拒的资产禁止插入（跳过 Upsert 及后续副作用）。
				//
				// fix(R73): 判定改走 db.EvaluateAssetGateInputs，与 POST /api/assets、
				// CheckAssetsIntercept（db/task_assets.go）同源。此前这里只调
				// db.EvaluateAssetGate，用的是本文件的 assetInterceptCandidates —— 它
				// 没有 malformed 通道，于是 AssetGateCandidates 契约里那条
				// 「自称 IP 却解析失败（256.0.0.1 / 1.2.3.4.5）→ 整条拒绝」在这一条
				// 入口上不存在：实测同一项在 HTTP 入口被拒、在 agent 入口被接受并落库。
				// 规则命中本身两条路径一致（无绕过），差别只在 malformed 这一层；
				// 但闸门是安全边界，三条入口的判定必须逐字同源，不能靠「碰巧一致」。
				domains, ips, urls := assetInterceptCandidates(item)
				gateItem := db.AssetGateInput{
					Domain:       item.Domain,
					BoundDomains: item.BoundDomains,
					IP:           item.IP,
					ServiceIP:    item.ServiceIP,
					URL:          item.URL,
				}
				// 候选仍按本文件的提取结果传入（保持 agent 侧既有归一化语义不变），
				// 这里只为补上 malformed 判定；两条通道任一拒绝即拒绝。
				if d, _ := db.EvaluateAssetGateInputs(blockRules, allowRules, []db.AssetGateInput{gateItem}); !d.Allowed {
					errs = append(errs, errEntry{
						Index: i,
						Error: fmt.Sprintf("资产 %s %s，已禁止插入", assetInputLabel(item), d.Reason),
					})
					continue
				}
				if d := db.EvaluateAssetGate(blockRules, allowRules, domains, ips, urls); !d.Allowed {
					errs = append(errs, errEntry{
						Index: i,
						Error: fmt.Sprintf("资产 %s %s，已禁止插入", assetInputLabel(item), d.Reason),
					})
					continue
				}
				eligible[i] = true
			}

			// eligible=false（被闸门拒绝）的项不参与批量写入，收集阶段也直接跳过。
			// softMsgs[i] 收本项「资产已入库」之后的副作用失败文案，按项收集、
			// 收集阶段再按 index 顺序回填 errors[] —— 顺序与逐条版本逐字一致。
			softMsgs := make([][]string, len(a.Assets))
			// anchorIDs 收集本次真正写入的资产 id；提交前不锚定（见下面的说明）。
			var anchorIDs []int64

			batch, batchErr := as.MutateAssetsBatch(len(a.Assets), func(scoped *db.AssetStore, i int) (db.AssetBatchResult, error) {
				if !eligible[i] {
					return db.AssetBatchResult{}, nil
				}
				item := a.Assets[i]
				typ := strings.TrimSpace(item.Type)
				var id int64
				var err error

				switch typ {
				case "root_domain":
					id, err = scoped.UpsertRootDomain(db.UpsertRootDomainReq{
						Domain: item.Domain,
						ICP:    item.ICP,
						TaskID: taskID,
					})

				case "ip":
					id, err = scoped.UpsertIP(db.UpsertIPReq{
						IP:           item.IP,
						BoundDomains: item.BoundDomains,
						OpenPorts:    item.OpenPorts,
						TaskID:       taskID,
					})

				case "subdomain":
					id, err = scoped.UpsertSubdomain(db.UpsertSubdomainReq{
						Domain:      item.Domain,
						RecordType:  item.RecordType,
						RecordValue: item.RecordValue,
						ICP:         item.ICP,
						TaskID:      taskID,
					})

				case "app":
					id, err = scoped.UpsertApp(db.UpsertAppReq{
						Name:        item.AppName,
						BundleID:    item.BundleID,
						Category:    item.Category,
						Description: item.Description,
						ICP:         item.AppICP,
						CompanyID:   item.CompanyID,
						TaskID:      taskID,
					})

				case "service":
					// distinguish HTTP vs other by presence of url
					if item.URL != "" {
						// agent may send "ip" or "service_ip" for the enrichment IP; accept both
						svcIP := item.ServiceIP
						if svcIP == "" {
							svcIP = item.IP
						}
						id, err = scoped.UpsertHTTPService(db.UpsertHTTPServiceReq{
							URL:           item.URL,
							Technologies:  item.Technologies,
							StatusCode:    item.StatusCode,
							ContentLength: item.ContentLength,
							PageTitle:     item.PageTitle,
							FaviconMMH3:   item.FaviconMMH3,
							Auth:          item.Auth,
							IP:            svcIP,
							TaskID:        taskID,
						})
					} else {
						id, err = scoped.UpsertOtherService(db.UpsertOtherServiceReq{
							Domain:      item.Domain,
							IP:          item.IP,
							Port:        item.Port,
							ServiceName: item.ServiceName,
							Auth:        item.Auth,
							TaskID:      taskID,
						})
					}

				case "endpoint":
					// The tool schema documents `ip` as valid for service/endpoint
					// ("service/endpoint 类型可填，用于关联 IP"), and the gate above
					// plus AddAutoScope below both read item.IP. Using only ServiceIP
					// here silently dropped the IP association the model asked for and
					// left persisted state disagreeing with the intercepted/auto-scoped
					// view. Same fallback as the HTTP-service branch.
					epIP := item.ServiceIP
					if epIP == "" {
						epIP = item.IP
					}
					id, err = scoped.UpsertEndpoint(db.UpsertEndpointReq{
						URL:    item.URL,
						Method: item.Method,
						Params: item.Params,
						IP:     epIP,
						TaskID: taskID,
					})

				default:
					// 原先是「errs += 后 continue」；现在返回批内硬错误：
					// MutateAssetsBatch 回滚本项 SAVEPOINT，其余项不受影响。
					// 文案逐字保持（模型/前端按它判别）。
					return db.AssetBatchResult{}, fmt.Errorf("unknown type: %s", typ)
				}

				if err != nil {
					return db.AssetBatchResult{}, err
				}
				anchorIDs = append(anchorIDs, id)
				res := db.AssetBatchResult{ID: id}
				var sourceNodeID *int64
				var summary string
				if taskID > 0 {
					if t.ownerNode > 0 {
						nodeID := t.ownerNode
						sourceNodeID = &nodeID
					}
					summary = "Agent 通过 insert_assets 登记"
					if t.ownerNode > 0 {
						summary = fmt.Sprintf("Worker 意图 #%d 通过 insert_assets 登记", t.ownerNode)
					}
				}
				// 自动入测试范围(source='auto')：只对 worker 顶层显式插入的这一项，按其
				// 类型加保守范围；side-effect 派生的资产不经此处，故范围不盲目扩大。taskID=0 时无操作。
				// 与覆盖度开关无关：task_scope 是任务的范围边界(list/查询的过滤基准)，
				// 覆盖度开关只决定要不要把它当分母去算指标，不决定要不要累积范围本身。
				{
					if taskID > 0 {
						// 此前这两处都用 `_ =` 丢弃错误：资产已入库并计入 results(调用方认为
						// 成功)，却没有进任务范围/没有任务来源记录，list_assets 与覆盖度统计
						// 再也看不到它——静默数据不一致(OCR 缺陷 8)。落库已是既成事实、无法
						// 回滚，故作为本次调用的显式错误上报，让模型/操作者能察觉并重试。
						//
						// F113: 来源链接写进自己的 SAVEPOINT（F111 的 InSavepoint）。它跑在
						// 批量事务里，裸失败会把整个事务打成 aborted 并连累其余项——与上面
						// 「已入库、只上报」的契约相反；SAVEPOINT 保住「链接丢失、资产保留」。
						// 错误文案与逐条版本逐字一致。
						if serr := scoped.InSavepoint(func() error {
							return scoped.SetTaskAssetSource(taskID, id, "agent", summary, sourceNodeID)
						}); serr != nil {
							softMsgs[i] = append(softMsgs[i], "记录任务资产来源失败(资产已入库): "+serr.Error())
						}
					}
					svcIP := item.ServiceIP
					if svcIP == "" {
						svcIP = item.IP
					}
					// F113: 自动范围同样在自己的 SAVEPOINT 里。它与上面那条副作用同性质：
					// 资产已写入、失败只上报不回滚（task_scope 是范围累积，不该拖垮整批）。
					if aerr := scoped.InSavepoint(func() error {
						return scoped.AddAutoScope(taskID, typ, item.Domain, item.URL, svcIP)
					}); aerr != nil {
						softMsgs[i] = append(softMsgs[i], "自动加入任务范围失败(资产已入库): "+aerr.Error())
					}
				}
				return res, nil
			})

			// 批量事务本身失败（BEGIN/锁/SAVEPOINT/COMMIT 级别）：整批回滚。
			// 与 HTTP 路径同一套语义——此时任何一条都不能报「已写入」。
			if batchErr != nil {
				return actool.Errorf("批量写入事务失败，本次 " + strconv.Itoa(len(a.Assets)) +
					" 条资产全部未写入: " + batchErr.Error()), nil
			}

			// 提交之后才计入写入计数与探索锚点。此前逐条版本是「写成功即计数/锚定」，
			// 现在合成一个事务，若在提交前锚定，会把一个可能回滚掉的 id 立刻写进
			// exploration_anchors（asset_id 有硬外键）——那时整次调用都会失败，
			// 等于把「一条写失败」放大成「整批不可用」。故延后到提交成功之后。
			for _, id := range anchorIDs {
				t.writes.Assets++
				t.anchorOwner(id)
			}

			// 结果收集：与逐条版本相同的顺序、相同的响应形状。
			// 被闸门拒绝的项已经在上面进过 errors[]（eligible=false），此处跳过；
			// 批内硬错误进 errors[]，软错误随该条的 results 一起进 errors[]。
			for i := range a.Assets {
				if !eligible[i] {
					continue
				}
				if batch[i].Err != nil {
					errs = append(errs, errEntry{Index: i, Error: batch[i].Err.Error()})
					continue
				}
				results = append(results, result{
					Index: i,
					ID:    batch[i].ID,
					Type:  strings.TrimSpace(a.Assets[i].Type),
				})
				for _, msg := range softMsgs[i] {
					errs = append(errs, errEntry{Index: i, Error: msg})
				}
			}

			// ── F199: 让模型「看得见」失败 ────────────────────────────────────
			// 此前无论 errors[] 里堆了多少条，返回永远是 jsonResult(...) = Text()，
			// 即 IsError=false。于是「批内 7 条全部被 port 拒」在模型眼里与「全部
			// 成功」毫无区别：它只看到一段 JSON，判定自己写完了，转手去调 record_fact
			// 并且不再重试（F195 的因果链：work#9 00:41 被拒 → 00:41:34 转 record_fact，
			// 此后零重试）。加上批内错误只进 activity.Detail、不进启动日志，运维侧同样
			// 无从发现——「is_error=false」才是这个缺陷难以定位的最后一层。
			//
			// 判定按「有没有任何一条失败或没写成功」而不是「errors 非空」：
			//   · 硬错误/闸门拒绝 → 该项没落库 → 必须 IsError=true；
			//   · 软错误（资产已入库、仅来源/范围副作用失败）→ 资产本身写成功，但
			//     调用并没完全达成意图，也标记为错误，避免又一次静默不一致。
			// 部分成功仍然保留 results[]：模型据此知道哪些已写、哪些要重发，
			// 不再需要靠猜测。（全批成功时 IsError 仍是 false，行为不变。）
			body := map[string]any{
				"results": results,
				"errors":  errs,
			}
			if len(errs) == 0 {
				return jsonResult(body)
			}
			failed := len(a.Assets) - len(results)
			body["failed"] = failed
			if failed == 0 {
				// 全部落库，只有副作用（任务来源/自动范围）失败：资产本身在库里，
				// 让模型知道无需重发资产，但仍标记 IsError 以免又变成静默不一致。
				body["hint"] = fmt.Sprintf("%d 条资产均已入库，但存在 %d 条副作用失败（见 errors[]）；无需重发资产，请据此判断是否需要补齐任务来源/范围。", len(results), len(errs))
			} else {
				body["hint"] = fmt.Sprintf(
					"%d/%d 条未写入（见 errors[]，逐个 index 对应输入下标）。不要当作已成功：按 errors[] 指出的字段修正后，只重发这些 index 对应的条目；已成功的不要重发。",
					failed, len(a.Assets))
			}
			raw, merr := json.Marshal(body)
			if merr != nil {
				return actool.Errorf("insert_assets 部分失败，且结果序列化失败: " + merr.Error()), nil
			}
			// Errorf = IsError(true)：模型与 activity/origin 日志都会把它当错误。
			return actool.Errorf(string(raw)), nil
		},
	)
}

// addCompanyScope writes to company_scope table and triggers asset attribution.
func (t *ToolSet) addCompanyScope() actool.CoreTool {
	return writeTool(
		"add_company_scope",
		"把域名/IP/CIDR/ICP备案/企业关键词加入某公司的【资产范围】——域名、网络和ICP会自动认领命中的资产，关键词只提供给Agent作为范围提示。\n"+
			"公司名唯一：company 不存在则新建，已存在则复用(只把范围并进去)。\n"+
			"scope 一行一条，系统自动识别：根域名 / URL / 单个 IP / CIDR 网段 / ICP备案 / 企业关键词。\n"+
			"务必给 reason 说明归属依据(whois/证书/ASN 等)。\n"+
			"护栏：拒绝裸 TLD 与过宽网段(IPv4前缀需为/16-/32、IPv6前缀需为/32-/128)，非法行会被跳过并在 errors 返回。",
		obj(map[string]any{
			"company": str("公司名(不存在则新建、存在则复用；名称唯一)"),
			"scope":   str("资产范围，一行一条：域名 / URL / IP / CIDR / ICP备案 / 企业关键词"),
			"reason":  str("归属依据(证据/来源)，务必填写"),
			"logo":    str("公司图标 URL(可选；仅新建公司时生效)"),
		}, "company", "scope"),
		func(_ context.Context, in json.RawMessage) (actool.Result, error) {
			if t.cs == nil {
				return actool.Errorf("add_company_scope 未启用: CompanyStore 未初始化"), nil
			}
			var a struct {
				Company string `json:"company"`
				Scope   string `json:"scope"`
				Reason  string `json:"reason"`
				Logo    string `json:"logo"`
			}
			if err := json.Unmarshal(in, &a); err != nil {
				return actool.Errorf(err.Error()), nil
			}
			if strings.TrimSpace(a.Company) == "" {
				return actool.Errorf("company 不能为空"), nil
			}
			companyID, _, err := t.cs.UpsertCompany(a.Company, a.Logo)
			if err != nil {
				return actool.Errorf("创建/获取公司失败: " + err.Error()), nil
			}
			lines := splitLines(a.Scope)
			added, skipped, invalid, errMsgs := t.cs.AddScope(companyID, lines, a.Reason)
			out := map[string]any{
				"company_id": companyID,
				"added":      added,
				"skipped":    skipped,
				"invalid":    invalid,
			}
			if len(errMsgs) > 0 {
				out["errors"] = errMsgs
			}
			return jsonResult(out)
		},
	)
}

// addTaskScope lets the plan agent add test scope to THE CURRENT TASK — the coverage
// denominator and the task's authorization edge. Worker discoveries are auto-scoped
// (precise host) by insertAssets; this tool is for DELIBERATELY WIDENING: pull a whole
// root domain or whole company into scope, or add a specific subdomain / ip.
func (t *ToolSet) addTaskScope() actool.CoreTool {
	return writeTool(
		"add_task_scope",
		"把测试范围加入【本任务】——这是本任务的授权边界，也是资产测试覆盖度的分母。\n"+
			"kind 支持：company(整个公司名下资产) / root_domain(整个根域，含所有子域) / subdomain(单个精确子域) / ip / cidr / icp / keyword。\n"+
			"说明：worker 逐个碰到的主机会被系统【自动】加进范围(精确子域)；本工具用于【主动扩大】——把整个根域/整个公司纳入，或补充指定某子域/IP。\n"+
			"value：company 传公司名或 id(公司须已存在)；root_domain/subdomain 传域名；ip/cidr 传 IP 或网段；icp/keyword 传备案号或企业关键词。\n"+
			"务必给 reason 说明依据(可审计)。多条用 entries 数组。",
		obj(map[string]any{
			"entries": map[string]any{"type": "array", "description": "批量：[{kind, value}]。kind∈company/root_domain/subdomain/ip/cidr/icp/keyword。", "items": map[string]any{"type": "object"}},
			"kind":    str("[单条] company / root_domain / subdomain / ip / cidr / icp / keyword"),
			"value":   str("[单条] 公司名或id / 域名 / IP / CIDR / ICP / 关键词"),
			"reason":  str("加入依据(用于审计)，务必填写"),
		}),
		func(_ context.Context, in json.RawMessage) (actool.Result, error) {
			if t.as == nil {
				return actool.Errorf("add_task_scope 未启用: AssetStore 未初始化"), nil
			}
			if t.taskID <= 0 {
				return actool.Errorf("add_task_scope 需要任务上下文(当前无 task)"), nil
			}
			type scopeEntry struct {
				Kind  string `json:"kind"`
				Value string `json:"value"`
			}
			var a struct {
				Entries    []scopeEntry `json:"entries"`
				scopeEntry              // 单条模式
				Reason     string       `json:"reason"`
			}
			// 这是写操作(加任务授权范围)，不能带着 Unmarshal 的零值继续：类型错误时
			// encoding/json 可能只填了部分字段就返回错误，继续执行会把半截/空的
			// kind+value 写进 task_scope，也无法区分「没传单条参数」与「解析失败」。
			if err := json.Unmarshal(in, &a); err != nil {
				return actool.Errorf("invalid input: " + err.Error()), nil
			}
			items := a.Entries
			if len(items) == 0 {
				items = []scopeEntry{a.scopeEntry}
			}
			var added []map[string]any
			errs := map[string]string{}
			for i, e := range items {
				ts, err := t.as.AddAgentScope(t.taskID, strings.TrimSpace(e.Kind), e.Value, a.Reason, "agent")
				if err != nil {
					errs[strconv.Itoa(i)] = err.Error()
					continue
				}
				added = append(added, map[string]any{"kind": ts.Kind, "domain": ts.Domain, "net": ts.Net, "value": ts.Value, "company_id": ts.CompanyID})
			}
			out := map[string]any{"added": added}
			return batchWriteResult("add_task_scope", out, len(items), errs)
		},
	)
}

// listUntestedAssets lets the plan agent pull the current + directly inherited
// scope's not-yet-tested assets on demand (filter by type, paginated).
func (t *ToolSet) listUntestedAssets() actool.CoreTool {
	return readTool(
		"list_untested_assets",
		"查询【本任务及直接关联任务】范围内、还没被事实锚点覆盖的资产（关联范围只读，供你自己判断要不要补测，不代替你决策）。\n"+
			"可选按资产类型过滤：root_domain/subdomain/service/app/endpoint/ip。\n"+
			"分页：page 从 1 起、page_size 默认 10。返回 {assets:[{id,type,label}], total, page, page_size}。仅任务上下文可用。",
		obj(map[string]any{
			"type":      str("资产类型过滤（可选）：root_domain/subdomain/service/app/endpoint/ip"),
			"page":      intp("页码，从 1 起（默认 1）"),
			"page_size": intp("每页数量（默认 10）"),
		}),
		func(_ context.Context, in json.RawMessage) (actool.Result, error) {
			if t.as == nil {
				return actool.Errorf("list_untested_assets 未启用: AssetStore 未初始化"), nil
			}
			if t.taskID <= 0 || t.ts == nil {
				return actool.Errorf("list_untested_assets 需要任务上下文"), nil
			}
			var a struct {
				Type     string `json:"type"`
				Page     int    `json:"page"`
				PageSize int    `json:"page_size"`
			}
			_ = json.Unmarshal(in, &a)
			if a.Page <= 0 {
				a.Page = 1
			}
			if a.PageSize <= 0 {
				a.PageSize = 10
			}
			offset := (a.Page - 1) * a.PageSize
			assets, total, err := t.as.ListUntestedAssetsWithSources(t.taskID, strings.TrimSpace(a.Type), a.PageSize, offset)
			if err != nil {
				return actool.Errorf(err.Error()), nil
			}
			return jsonResult(map[string]any{
				"assets": assets, "total": total, "page": a.Page, "page_size": a.PageSize,
			})
		},
	)
}

// listAssets lets an agent query the asset table.
func (t *ToolSet) listAssets() actool.CoreTool {
	return readTool(
		"list_assets",
		"查询资产库：DSL 表达式搜索，或按 id/ids 直取；支持分页。只返回【本任务及直接关联任务】测试范围内的资产。\n"+
			"DSL：field=value 模糊(ILIKE) | field==value 精确 | field!=value 排除 | 数字字段支持 > >= < <= | 裸词=全文模糊；AND/OR 组合(AND 优先级高)，可用括号分组。资产类型用独立 type 参数，不写进 DSL。\n"+
			"未传 id/ids 时 dsl 必须非空（不允许无条件全量查询）。\n"+
			"可用字段：domain(根/子/服务域名)、root_domain、ip、url、page_title、icp、service_name、app_name、method(如 GET/POST)、service_type(http|other)、record_type(如 A/CNAME)、technology(数组，=模糊 ==精确)、port/status_code/company_id(整数)。\n"+
			"示例：status_code>=400 AND technology=shiro ；(port==80 OR port==443) AND technology=nginx",
		obj(map[string]any{
			"dsl":    str(`DSL 查询表达式（语法/字段见工具描述）。未传 id/ids 时必须非空。`),
			"type":   str("资产类型过滤：root_domain|ip|subdomain|app|service|endpoint（独立字段，可与 dsl 叠加；单独 type 不足以查询，仍需 dsl）"),
			"id":     intp("直接按单个资产 id 取（可选，与 dsl/type 互斥）"),
			"ids":    map[string]any{"type": "array", "items": map[string]any{"type": "integer"}, "description": "直接按多个资产 id 取（可选，与 dsl/type 互斥）"},
			"limit":  intp("返回上限，默认 10（可选）"),
			"offset": intp("分页偏移，默认 0（可选）"),
		}),
		func(_ context.Context, in json.RawMessage) (actool.Result, error) {
			if t.as == nil {
				return actool.Errorf("list_assets 未启用: AssetStore 未初始化"), nil
			}
			var a struct {
				DSL    string  `json:"dsl"`
				Type   string  `json:"type"`
				ID     int64   `json:"id"`
				IDs    []int64 `json:"ids"`
				Limit  int     `json:"limit"`
				Offset int     `json:"offset"`
			}
			_ = json.Unmarshal(in, &a)
			if a.Limit <= 0 {
				a.Limit = 10
			}

			var assets []*db.Asset
			var err error
			switch {
			case a.ID > 0:
				assets, err = t.as.GetByIDsInScope(t.taskID, []int64{a.ID})
			case len(a.IDs) > 0:
				assets, err = t.as.GetByIDsInScope(t.taskID, a.IDs)
			case a.DSL != "":
				assets, err = t.as.QueryDSLInScope(a.DSL, a.Type, t.taskID, a.Limit, a.Offset)
			default:
				return actool.Errorf("未传 id/ids 时 dsl 不能为空：不允许无条件查询全部资产，请提供查询条件"), nil
			}
			if err != nil {
				return actool.Errorf("DSL 错误: " + err.Error()), nil
			}
			return jsonResult(map[string]any{
				"count":  len(assets),
				"assets": assets,
			})
		},
	)
}

// listCompanies lets an agent enumerate companies (企业) with their scope + asset count.
func (t *ToolSet) listCompanies() actool.CoreTool {
	return readTool(
		"list_companies",
		"列出资产库中的【企业/公司】及其资产范围(scope)与已归属资产数。用于查看有哪些公司、"+
			"拿到 company_id（insert_assets 关联 app、list_assets 按 company_id 过滤时用）。"+
			"可选 search 按公司名模糊过滤(不区分大小写)，留空返回全部。",
		obj(map[string]any{
			"search": str("按公司名模糊过滤(可选，不区分大小写)；留空返回全部"),
		}),
		func(_ context.Context, in json.RawMessage) (actool.Result, error) {
			if t.cs == nil {
				return actool.Errorf("list_companies 未启用: CompanyStore 未初始化"), nil
			}
			var a struct {
				Search string `json:"search"`
			}
			_ = json.Unmarshal(in, &a)
			cos, err := t.cs.ListCompanies()
			if err != nil {
				return actool.Errorf("查询公司失败: " + err.Error()), nil
			}
			q := strings.ToLower(strings.TrimSpace(a.Search))
			type companyOut struct {
				ID         int64    `json:"id"`
				Name       string   `json:"name"`
				AssetCount int      `json:"asset_count"`
				Scope      []string `json:"scope"`
			}
			out := make([]companyOut, 0, len(cos))
			for _, c := range cos {
				if q != "" && !strings.Contains(strings.ToLower(c.Name), q) {
					continue
				}
				scope := make([]string, 0, len(c.Scope))
				for _, r := range c.Scope {
					scope = append(scope, r.Raw)
				}
				out = append(out, companyOut{ID: c.ID, Name: c.Name, AssetCount: c.AssetCount, Scope: scope})
			}
			return jsonResult(map[string]any{"count": len(out), "companies": out})
		},
	)
}

// splitLines splits a multi-line string into non-empty trimmed lines.
func splitLines(s string) []string {
	var out []string
	for _, line := range strings.Split(s, "\n") {
		line = strings.TrimSpace(line)
		if line != "" {
			out = append(out, line)
		}
	}
	return out
}

// WorkerTools returns the tool set for a work agent.
func (t *ToolSet) WorkerTools() []actool.CoreTool {
	return []actool.CoreTool{
		// list_findings 保留：报漏洞前先查本任务已确认漏洞，避免重复上报同一漏洞。
		t.listFindings(),
		t.addFinding(), t.recordFact(),
		// asset management (handlers guard nil store internally)。
		// add_company_scope 不给 worker：定义企业资产范围属规划/主控/Auto 的职责，worker 只执行探索。
		t.insertAssets(), t.listAssets(),
		// 跨 work 回看：worker 也可复用其他 work 的观察，避免重复劳动。
		// search_all_worker_traces：不必先知道 intent_id，按关键字全局捞命中步骤；
		// get_worker_trace：锁定某条 work 后列步骤/就地搜/取完整内容。
		t.searchAllWorkerTraces(), t.getWorkerTrace(),
		// node_detail：worker 拿到 intent_id/节点 id 后可查该节点完整详情（配合上面的回看）。
		t.nodeDetail(),
		// 以下工具仍【不给】worker，只留给 planner/main（读上下文、跨 work 复盘是规划职责，
		// worker 只做单条意图的执行与写回）：list_facts / list_companies / list_worker_traces。
	}
}

// MainAgentTools returns the human-interface tool set.
func (t *ToolSet) MainAgentTools() []actool.CoreTool {
	return []actool.CoreTool{
		t.graphOverview(), t.listFindings(), t.listFacts(), t.nodeDetail(),
		t.expandDigest(), // cold-digest §6.1
		t.getWorkerOutput(), t.getWorkerTrace(), t.searchAllWorkerTraces(), t.addHint(), t.addIntent(),
		// steer_work：人可对某条正在运行的意图(work)实时注入纠偏指令（不打断、不丢进展）。
		t.steerWorkTool(),
		// set_goals：人可在运行时给本任务补一个新的最终目标（规划者据此重判是否达成）。
		t.setGoals(),
		// set_constraints：人可在运行时给本任务补/改操作约束（allow/deny），约束 planner/worker 的探索边界。
		t.setConstraints(),
		// asset management (handlers guard nil store internally)
		t.insertAssets(), t.addCompanyScope(), t.listAssets(),
		t.addFinding(), t.recordFact(),
		t.addTaskScope(),
		// list_untested_assets：按需查本任务范围内未测资产(类型+分页)，自行决定补测。
		t.listUntestedAssets(),
	}
}

// AllDomainTools returns the union of all domain tools across all agent types,
// deduped by name (mainagent order wins). Used by the server to build a registry
// for injecting domain tools into agents (Auto, custom) that don't own a per-task
// ToolSet. The caller provides real stores; tools are callable at taskID=0 scope.
func (t *ToolSet) AllDomainTools() []actool.CoreTool {
	seen := map[string]bool{}
	var out []actool.CoreTool
	all := append(append(t.MainAgentTools(), t.PlannerTools()...), t.WorkerTools()...)
	all = append(all, t.GeneralMainAgentTools()...)
	all = append(all, t.GeneralPlannerTools()...)
	all = append(all, t.GeneralWorkerTools()...)
	for _, tool := range all {
		if !seen[tool.Name()] {
			seen[tool.Name()] = true
			out = append(out, tool)
		}
	}
	return out
}
