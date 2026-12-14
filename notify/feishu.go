package notify

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"strconv"
	"time"
)

// feishuChannel 实现飞书（含 Lark）自定义机器人，走交互式卡片。
//
// 平台特性：
//   - 加签算法与钉钉**不同**，且极易写错，见 feishuSign 注释。
//   - 与钉钉一样把业务错误塞在 HTTP 200 的 body 里（code != 0）。
//   - 卡片 header 支持颜色模板，用级别映射配色，让人在消息列表里一眼看出严重程度。
type feishuChannel struct{}

func (feishuChannel) Kind() string { return KindFeishu }

// 飞书自定义机器人约 5 次/秒，折合 100 次/分钟。
func (feishuChannel) DefaultRatePerMin() int { return 100 }

// Webhook 地址末段即机器人唯一标识，属凭据。
func (feishuChannel) SecretKeys() []string { return []string{"webhook", "secret"} }

// 同理：改 Webhook 地址必须对新地址重新表态签名密钥。
func (feishuChannel) DestinationKeys() []string { return []string{"webhook"} }

func (feishuChannel) Validate(cfg map[string]any) error {
	hook := cfgString(cfg, "webhook")
	if hook == "" {
		return errors.New("缺少 Webhook 地址")
	}
	if err := validateHTTPURL(hook); err != nil {
		return fmt.Errorf("Webhook 地址无效: %w", err)
	}
	return nil
}

func (c feishuChannel) Send(ctx context.Context, cfg map[string]any, m Message) (int, error) {
	if err := c.Validate(cfg); err != nil {
		return 0, Permanent(err)
	}
	card, kept := feishuCard(m)
	payload := map[string]any{
		"msg_type": "interactive",
		"card":     card,
	}
	// 加签参数与消息同层，且只在配置了 secret 时出现。
	if secret := cfgString(cfg, "secret"); secret != "" {
		ts := strconv.FormatInt(time.Now().Unix(), 10)
		payload["timestamp"] = ts
		payload["sign"] = feishuSign(ts, secret)
	}
	raw, err := doJSON(ctx, "POST", cfgString(cfg, "webhook"), nil, payload)
	if err != nil {
		return 0, err
	}
	var res struct {
		// 标准响应：code/msg。
		Code int    `json:"code"`
		Msg  string `json:"msg"`
		// 旧版 hook 用这套字段名，一并兼容（成功时 StatusCode 为 0）。
		// 用指针是为了区分「显式为 0」与「字段不存在」（审计 183）：旧版 hook 的
		// 成功响应是 {"StatusCode":0,...}，而标准响应是 {"code":0,...}。零值 int
		// 判断时后者会因为字段缺失而读到 0，等于把「没这个字段」当成「成功」。
		StatusCode    *int   `json:"StatusCode"`
		StatusMessage string `json:"StatusMessage"`
	}
	if err := json.Unmarshal(raw, &res); err != nil {
		return 0, fmt.Errorf("解析飞书响应失败: %w (%s)", err, snippet(raw))
	}
	if res.Code != 0 {
		// 11232 是飞书的「触发 IM 系统维度限流」（frequency limited），9499 是
		// 自定义机器人的「too many request」（每分钟 20 条的频控）——都是瞬时故障，
		// 退避重试有效（审计 180 / F61）。
		//
		// 9499 此前被本段注释归为「配置问题，重试不会自愈」，但它其实是频控码：
		// 判成 Permanent 后 server/notifier.go 会直接 FailDeliveries 终结这条投递，
		// 一次限流就永久丢消息——与 kept 机制「不让消息静默丢失」的初衷相悖。
		// 其余（19021 签名校验失败、19001/19007 地址或机器人无效）确实是配置问题。
		if res.Code == 11232 || res.Code == 9499 {
			return 0, fmt.Errorf("飞书临时失败 %d: %s", res.Code, res.Msg)
		}
		return 0, Permanent(fmt.Errorf("飞书返回错误 %d: %s", res.Code, res.Msg))
	}
	// 只有字段真的存在且非 0 才报错，同时保留对旧版响应的兼容。
	if res.StatusCode != nil && *res.StatusCode != 0 {
		return 0, Permanent(fmt.Errorf("飞书返回错误 %d: %s", *res.StatusCode, res.StatusMessage))
	}
	return kept, nil
}

// feishuSign 按飞书官方规则计算签名。
//
// 这里特别容易踩坑：官方样例是
//
//	hmac.new(string_to_sign.encode(), digestmod=sha256)
//
// 也就是 **key = timestamp + "\n" + secret，message 为空**，而不是直觉上的
// 「key=secret, message=stringToSign」——那正是钉钉的算法。两边算法刚好反过来，
// 照着另一家的实现写必然签名校验失败（报 19021）。
func feishuSign(timestamp, secret string) string {
	stringToSign := timestamp + "\n" + secret
	mac := hmac.New(sha256.New, []byte(stringToSign))
	return base64.StdEncoding.EncodeToString(mac.Sum(nil))
}

// feishuSeverityTemplate 把漏洞级别映射到卡片 header 配色模板。
// 未知级别用 grey——不用 blue，免得和 low 混淆。
// 与 SeverityLabel 同口径：不做大小写归一化（见 SeverityLabel 的 F61 说明）。
func feishuSeverityTemplate(severity string) string {
	switch severity {
	case "critical":
		return "red"
	case "high":
		return "orange"
	case "medium":
		return "yellow"
	case "low":
		return "blue"
	default:
		return "grey"
	}
}

// feishuMaxCardBytes 是卡片内容的保守上限。飞书对卡片有体积限制，超了整条被拒；
// 取一个明显低于官方上限的值，把 JSON 包装开销也算进来。
const feishuMaxCardBytes = 24000

// feishuCard 构造交互式卡片，返回卡片与**实际写入的条目数**。
// kept 的用途同 markdownBody：只有真正进了卡片的条目才该被标记为已送达。
func feishuCard(m Message) (map[string]any, int) {
	elements := []any{}
	kept := 0
	if m.Batch {
		// 先按整条打包再拼头部：头部要写「其余 N 条将在下一条消息继续」，
		// N 必须来自实际装下的条数。
		//
		// 计量口径必须是**真正会发出去的卡片 JSON**（审计 193 的飞书分支）：
		// 旧实现累加 feishuBatchLine 的原始文本、再减一个借自 markdown 渠道的
		// 常量 markdownReservedBytes，于是两头都少算——每条漏了 lark_md div 的
		// JSON 包装（实测约 +58 字节/条），固定开销漏了 shell/header/intro/按钮。
		//
		// 危害不是「消息小一点」：实测 300 条时 kept=300 而真实卡片 32614 字节，
		// 超上限 36%，飞书按体积拒收整条卡片。而 server/notifier.go 在**渠道未报
		// 错**的情形下已按 delivered 条数标记送达——被拒的那批条目既不在消息里、
		// 也不在失败列表里，彻底消失。这与 markdownBody 的 kept 契约同源。
		reserve := jsonSize(feishuCardShell(m))
		if m.HomeURL != "" {
			reserve += jsonSize(feishuButton("在平台中查看全部", m.HomeURL))
		}
		// intro 也占体积，且文案里的十进制位数随 kept/总条数变化；用 kept=1 度量
		// 即取到位数的上界（其余 N 条 的 N 在 kept 最小时最大）。Items 为空时没有
		// 条目可数，intro 只由 total=0 决定——不能直接切片，否则这里 panic。
		if len(m.Items) > 0 {
			reserve += jsonSize(feishuMarkdownDiv(markdownBatchIntro(m, m.Items[:1], len(m.Items))))
		} else {
			reserve += jsonSize(feishuMarkdownDiv(markdownBatchIntro(m, nil, 0)))
		}
		kept = packItemCount(m.Items, feishuMaxCardBytes, reserve, "", byteSize, func(it Item, idx int) string {
			// 返回序列化后的 element——正文就是这些 JSON，不是原始文本。
			return string(mustJSON(feishuMarkdownDiv(feishuBatchLine(it, idx+1))))
		})
		// 上面的固定开销是量出来的精确值，但 comma 等零头仍是估算；这里用**完整
		// 卡片 JSON** 逐条复检，保证 kept 是确实装得下的条数。packItemCount 至少
		// 返回 1，故循环必然终止（单条极端超长仍照发一条，由渠道侧兜底不变）。
		for kept > 1 && len(feishuBatchJSON(m, kept)) > feishuMaxCardBytes {
			kept--
		}
		items := m.Items[:kept]
		elements = append(elements, feishuMarkdownDiv(markdownBatchIntro(m, items, len(m.Items))))
		for i, it := range items {
			elements = append(elements, feishuMarkdownDiv(feishuBatchLine(it, i+1)))
		}
		if m.HomeURL != "" {
			elements = append(elements, feishuButton("在平台中查看全部", m.HomeURL))
		}
	} else if len(m.Items) > 0 {
		kept = 1
		it := m.Items[0]
		elements = append(elements, feishuMarkdownDiv(feishuItemLines(it)))
		if it.DetailURL != "" {
			elements = append(elements, feishuButton("查看详情", it.DetailURL))
		}
	}

	card := map[string]any{
		"config":   map[string]any{"wide_screen_mode": true},
		"header":   map[string]any{"title": map[string]any{"tag": "plain_text", "content": markdownTitle(m)}},
		"elements": elements,
	}
	// 配色取自**本条真正写进卡片的**首条（审计 186）。此前用 m.Items[0]：
	// Batch 首条超预算、kept 为 0 时，卡片的标题说「无条目」而配色却来自一条
	// 根本没进卡片的条目；批量场景下 m.Items[0] 与 items[0] 也可能并不对应。
	if len(m.Items) > 0 && kept > 0 {
		card["header"].(map[string]any)["template"] = feishuSeverityTemplate(m.Items[0].Severity)
	}
	return card, kept
}

func feishuMarkdownDiv(content string) map[string]any {
	return map[string]any{"tag": "div", "text": map[string]any{"tag": "lark_md", "content": content}}
}

// feishuCardShell 是卡片去掉 elements 内容后的外壳（config + header），供打包时
// 预留固定开销。header.template 的取值只影响几个字节，打包阶段统一按最长的
// 模板名预估，宁可少装一条也不超限。
func feishuCardShell(m Message) map[string]any {
	return map[string]any{
		"config": map[string]any{"wide_screen_mode": true},
		"header": map[string]any{
			"title":    map[string]any{"tag": "plain_text", "content": markdownTitle(m)},
			"template": "orange",
		},
		"elements": []any{},
	}
}

// feishuBatchJSON 按 kept 条重建卡片本体并序列化，供打包复检实际体积。
// 与 feishuCard 的构造顺序保持一致（intro → 条目 → 按钮）。
func feishuBatchJSON(m Message, kept int) []byte {
	items := m.Items[:kept]
	card := feishuCardShell(m)
	els := []any{feishuMarkdownDiv(markdownBatchIntro(m, items, len(m.Items)))}
	for i, it := range items {
		els = append(els, feishuMarkdownDiv(feishuBatchLine(it, i+1)))
	}
	if m.HomeURL != "" {
		els = append(els, feishuButton("在平台中查看全部", m.HomeURL))
	}
	card["elements"] = els
	return mustJSON(card)
}

// jsonSize 返回 v 序列化后的字节数；失败时返回 0（调用方只把它当预留量，
// 而真正决定 kept 的是 feishuBatchJSON 的实测复检）。
func jsonSize(v any) int { return len(mustJSON(v)) }

func mustJSON(v any) []byte {
	raw, err := json.Marshal(v)
	if err != nil {
		return nil
	}
	return raw
}

func feishuButton(label, url string) map[string]any {
	return map[string]any{
		"tag": "action",
		"actions": []any{map[string]any{
			"tag":  "button",
			"text": map[string]any{"tag": "lark_md", "content": label},
			"url":  url,
			"type": "primary",
		}},
	}
}

// feishuItemLines 渲染单个漏洞的 lark_md 正文。
//
// lark_md 与 markdown 是同族的文本格式，同样会解析链接与强调，所以来自外部
// 的字段一律过 markdownText（单行化 + 转义）——否则一条漏洞标题就能在
// 飞书里变成可点击的外链。
func feishuItemLines(it Item) string {
	out := fmt.Sprintf("**%s · %s**", markdownText(SeverityLabel(it.Severity), 0), markdownText(it.Title(), 0))
	if it.IsStatusChange() {
		out += fmt.Sprintf("\n**状态变更**：%s → %s",
			markdownText(StatusLabel(it.FromStatus), 0), markdownText(StatusLabel(it.ToStatus), 0))
	}
	if it.VulnClass != "" && it.VulnClass != it.Title() {
		out += fmt.Sprintf("\n**类型**：%s", markdownText(it.VulnClass, 0))
	}
	if a := assetLine(it.Assets, maxAssetsShown); a != "" {
		out += fmt.Sprintf("\n**资产**：%s", markdownText(a, 0))
	}
	if it.Summary != "" {
		if s := markdownText(it.Summary, maxSummaryRunes); s != "" {
			out += fmt.Sprintf("\n**摘要**：%s", s)
		}
	}
	return out
}

// feishuBatchLine 渲染汇总卡片里的一条。
func feishuBatchLine(it Item, index int) string {
	line := fmt.Sprintf("**%d. %s · %s**", index, markdownText(SeverityLabel(it.Severity), 0), markdownText(it.Title(), 0))
	if a := assetLine(it.Assets, maxAssetsShown); a != "" {
		line += " — " + markdownText(a, 0)
	}
	return line
}
