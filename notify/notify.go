// Package notify 实现漏洞发现的 IM / 邮件推送渠道适配层。
//
// 分层：本包是**叶子包**，只依赖标准库。它不认识数据库、不认识 server。渠道配置
// 以 map[string]any 传入（对应 notification_channels.config 这一 JSONB 列），
// 待推送内容以 Message 传入。这样拆开的好处是：签名计算、UTF-8 截断、过滤匹配这些
// 真正容易出错的地方可以脱离 PostgreSQL 单测，宿主只需在 server 侧做编排。
//
// 并发约定：Channel 的实现必须**无状态**。同一个 Channel 实例会被多个渠道配置
// （甚至同一渠道的多个机器人实例）并发复用，所有凭据一律从 cfg 参数传入，
// 不允许把 webhook URL 之类的东西缓存进实现自身的字段。
package notify

import "strings"

// 渠道类型标识。取值同时是 notification_channels.kind 的合法集合，由 server 侧
// 白名单校验（与 findings.status 同理，不用 DB CHECK，方便后续加渠道）。
const (
	KindDingTalk = "dingtalk" // 钉钉自定义机器人
	KindFeishu   = "feishu"   // 飞书(含 Lark)自定义机器人
	KindWeCom    = "wecom"    // 企业微信群机器人
	KindWebhook  = "webhook"  // 通用 Webhook：自定义方法/头/JSON 模板
	KindTelegram = "telegram" // Telegram Bot API
	KindEmail    = "email"    // SMTP 邮件
)

// 事件类型，对应 notification_events.kind。
const (
	EventFindingCreated       = "finding_created"
	EventFindingStatusChanged = "finding_status_changed"
)

// InitKind 是 config 里为空的 kind 的兜底值。
const InitKind = KindDingTalk

// severityRank 把漏洞级别映射成可比较的序数。未知级别返回 0，因此任何
// min_severity 设置都会把未知级别挡在外面——存疑时不推，避免误报刷屏。
//
// 键只有小写是**刻意**的：这里只登记规范取值，大小写变体在查询前统一归一化
// （见 normalizeSeverity），而不是在表里堆一堆 "High"/"HIGH" 的同义键。
var severityRank = map[string]int{
	"low":      1,
	"medium":   2,
	"high":     3,
	"critical": 4,
}

// normalizeSeverity 归一化**数据侧**的级别取值：裁首尾空白并转小写。
//
// 为什么必须做：severity 是 agent 可写、入库**无白名单校验**的字段，
// report_finding 工具与模型输出里的 " High "、"High"、"HIGH" 会原样落库。
// 不归一化时它们查不到 severityRank（序数 0），于是被任何非空 min_severity
// 挡掉——用户按「高危及以上」配的渠道会静默漏掉全部大小写不规范的高危漏洞，
// 消息里看不到、投递历史里也没有任何痕迹。归一化只可能让判定更宽松
// （多推），绝不会新增漏推，与本包「宁可多推不可漏推」的取舍一致。审计 192。
//
// 只归一化大小写与空白，不做同义词/中文映射：把「严重」猜成 critical
// 属于臆测，猜错的方向（把低危判成严重）反而造成告警疲劳。
//
// **作用域**：只用于 SeverityRank / AtLeast 这条**路由判定**链路。级别标签
// （SeverityLabel）与汇总分布计数刻意仍按规范取值精确匹配——展示层对不规范
// 取值统一收敛成「未知级别」，不做「猜它想表达哪一档」的推断。
func normalizeSeverity(severity string) string {
	s := strings.TrimSpace(severity)
	if s == "" {
		return ""
	}
	return strings.ToLower(s)
}

// SeverityRank 返回级别的序数；未知级别返回 0。
func SeverityRank(severity string) int { return severityRank[normalizeSeverity(severity)] }

// severityLabelUnknown 是未知级别的固定兜底标签。
//
// 不用「原样回显」而用固定串：severity 来自 agent 可写、入库无白名单校验的字段
// （findings.severity 没有 CHECK），原样回显等于让任意字符串进入消息标题与正文。
// 各渲染出口虽然会对级别标签再做一次转义，但兜底仍应给一个有限取值——注入面
// 不该靠调用方每次都记得转义来收窄。审计 54。
const severityLabelUnknown = "未知级别"

// SeverityLabel 返回带 emoji 的中文级别名，用于消息标题与卡片配色。
// 未知级别返回固定标签，不回显原始值。
//
// 这里**刻意不归一化大小写**（F61 复核确认）：F33 组把「展示层只做精确匹配、
// 大小写变体统一收敛成未知级别」写成了显式契约，b5_severity_test.go 也钉住了
// 它（"HIGH" → 未知级别）。F61 不再单方面改动，但已上报一处由此产生的内部
// 不一致：同一个 "HIGH" 在 SeverityRank/AtLeast（路由判定）与
// report.severityOrdinal（导出排序）里按高危处理，在这里却显示成未知级别——
// 用户按「高危及以上」配的渠道会**收到**这条通知，只是消息里写着「未知级别」。
func SeverityLabel(severity string) string {
	switch severity {
	case "critical":
		return "🔴 严重"
	case "high":
		return "🟠 高危"
	case "medium":
		return "🟡 中危"
	case "low":
		return "🔵 低危"
	default:
		return severityLabelUnknown
	}
}

// StatusLabel 把处置状态翻译成中文，用于状态变更消息。
func StatusLabel(status string) string {
	switch status {
	case "pending":
		return "待处理"
	case "in_progress":
		return "处理中"
	case "confirmed":
		return "已确认"
	case "resolved":
		return "已处理"
	case "fixed":
		return "已修复"
	case "false_positive":
		return "误报"
	case "ignored":
		return "忽略"
	case "duplicate":
		return "重复"
	case "risk_accepted":
		return "风险接受"
	default:
		return status
	}
}

// AtLeast 判断 severity 是否达到 min 门槛。min 为空表示不设门槛，一律通过。
// 注意未知 severity 的序数为 0，会被任何非空 min 拒掉（见 severityRank 注释）。
func AtLeast(severity, min string) bool {
	if min == "" {
		return true
	}
	return SeverityRank(severity) >= SeverityRank(min)
}
