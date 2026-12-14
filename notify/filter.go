package notify

import (
	"encoding/json"
	"fmt"
	"slices"
	"strings"
)

// Filter 是 notification_channels.filter 这一 JSONB 列的契约：渠道实例的过滤条件。
// 所有字段都可选，缺省即「不过滤」——这正是畸形配置的兜底语义，见 ParseFilter。
type Filter struct {
	// MinSeverity 是最低级别门槛（low/medium/high/critical），空=不设门槛。
	MinSeverity string `json:"min_severity"`
	// TaskIDs / AssetIDs 为空数组表示不限；非空则要求事件与它有交集。
	TaskIDs  []int64 `json:"task_ids"`
	AssetIDs []int64 `json:"asset_ids"`
	// VulnClassInclude 为空表示全收；非空则要求 vulnclass 命中其中任一关键词。
	// VulnClassExclude 命中任一关键词即排除（排除优先于包含）。
	// 匹配方式为大小写不敏感的子串——比正则安全：用户配错正则不会让渠道静默失效。
	VulnClassInclude []string `json:"vulnclass_include"`
	VulnClassExclude []string `json:"vulnclass_exclude"`
	// OnStatusChange 决定该渠道是否接收漏洞状态变更事件（仅 realtime 模式有意义）。
	OnStatusChange bool `json:"on_status_change"`
}

// ParseFilter 解析渠道过滤配置。
//
// **永不返回 error。** 这是刻意的设计选择：过滤条件配置畸形时一律退化为
// 「不过滤 = 全部命中」，因为对一个漏洞通知系统来说，**多推一条远好过
// 静默漏掉一条高危**。让解析失败变成「不推送」，等于给用户一个看起来配好了、
// 实际什么都不推的渠道——这是最糟的失败模式。
//
// **兜底语义的边界（R82 复核）**：上面这句「全部命中」只对**正向**过滤条件成立。
// OnStatusChange 是**反向**过滤（false = 丢弃），零值 Filter 下它是 false，因此
// 畸形/空配置的渠道仍然收不到状态变更事件——对一个曾显式开启 on_status_change
// 却把 JSON 写坏了的渠道，这等于被静默关掉（且投递历史无痕迹）。这与「畸形即
// 全命中」的表述不一致。
//
// 刻意**不改**成兜底 OnStatusChange=true：那会让每一个「没配过过滤条件」的新渠道
// 都开始收状态变更流水（见 Match 的注释：默认关是刻意的产品取舍），代价远大于
// 收益，属于本包「宁可少改」的边界之外。这里选择把契约写实，而不是悄悄改变默认。
func ParseFilter(raw []byte) Filter {
	var f Filter
	if len(raw) == 0 {
		return f
	}
	// 解析失败时必须显式回退。json.Unmarshal 按字段顺序解析，遇错只记录
	// 第一个错误并继续，已经解析成功的字段会留在 f 上；`{"task_ids":[1,2],
	// "min_severity":5}` 这种畸形配置会得到「半填充」的 Filter，Match 于是按任务
	// 范围静默过滤掉其它事件——正是本函数承诺要避免的失败模式。
	if json.Unmarshal(raw, &f) != nil {
		return Filter{}
	}
	return f
}

// ValidMinSeverity 报告 s 是否为合法的级别门槛（空串表示不设门槛）。
func ValidMinSeverity(s string) bool {
	if s == "" {
		return true
	}
	_, ok := severityRank[s]
	return ok
}

// Validate 校验过滤配置里**取值受限**的字段，供保存渠道时调用。
//
// 为什么必须在写入时拦：Match 对未知门槛的判定是 `rank >= 0`，恒为真——
// 也就是说 min_severity 打错一个字（"hgih"），过滤器会**静默失效**变成
// 「全推」。这与本包「宁可多推不可漏推」的取舍方向一致（不会漏），
// 但后果是用户以为自己在做分级推送、实际把全部漏洞灌进群里，
// 而且没有任何迹象提示他配错了。这类「静默降级」正应该在入口处拦掉。
//
// 注意 Validate 只用于**写入**路径。读取路径仍走 ParseFilter 的宽容语义，
// 这样历史数据里已经存在的坏值不会让渠道整个读不出来。
func (f Filter) Validate() error {
	if !ValidMinSeverity(f.MinSeverity) {
		return fmt.Errorf("最低级别 %q 无效，可选：low / medium / high / critical，或留空表示不限", f.MinSeverity)
	}
	// 包含列表全是空白（如前端提交 ["  "]）会让 len>0 成立而 containsAnyFold
	// 跳过所有关键词，Match 对每个事件恒返回 false —— 渠道「配好了」却一条都不推。
	// 这是本包最忌讳的静默失效，必须在写入路径拦掉。
	if len(f.VulnClassInclude) > 0 && !hasNonBlankKeyword(f.VulnClassInclude) {
		return fmt.Errorf("漏洞类型包含关键词不能全为空白，否则该渠道会丢弃所有事件")
	}
	return nil
}

// hasNonBlankKeyword 报告关键词列表里是否至少有一个有效（TrimSpace 后非空）项。
func hasNonBlankKeyword(keywords []string) bool {
	for _, kw := range keywords {
		if strings.TrimSpace(kw) != "" {
			return true
		}
	}
	return false
}

// Match 判定一个事件是否应投递到带有该过滤条件的渠道。
//
// **永不返回 error**，理由同 ParseFilter：任何内部异常都按「命中」处理。
// 判定顺序：事件类型 → 级别门槛 → 任务/资产范围 → 漏洞类型关键词。
func Match(f Filter, s Snapshot) bool {
	// 状态变更事件只有显式开启的渠道才接收。默认关，因为绝大多数使用者
	// 期望「推送」指的是「发现新漏洞」，而不是流水账式地跟进每个状态流转。
	if s.Kind == EventFindingStatusChanged && !f.OnStatusChange {
		return false
	}
	if !AtLeast(s.Severity, f.MinSeverity) {
		return false
	}
	if len(f.TaskIDs) > 0 && !slices.Contains(f.TaskIDs, s.TaskID) {
		return false
	}
	if len(f.AssetIDs) > 0 && !intersectsInt(f.AssetIDs, s.AssetIDs) {
		return false
	}
	// 排除优先：命中任一排除关键词即出局，即便同时命中了包含列表。
	if len(f.VulnClassExclude) > 0 && containsAnyFold(s.VulnClass, f.VulnClassExclude) {
		return false
	}
	// 全空白的包含列表按「不限」处理：Validate 已经在写入路径拦掉新配置，但历史
	// 数据里可能已存在，读取路径仍须宽容——否则该渠道会静默丢弃全部事件。
	if len(f.VulnClassInclude) > 0 && hasNonBlankKeyword(f.VulnClassInclude) &&
		!containsAnyFold(s.VulnClass, f.VulnClassInclude) {
		return false
	}
	return true
}

func intersectsInt(a, b []int64) bool {
	// 小集合线性扫描即可；两边的量级都是「人手勾选的几十个」，
	// 建 map 的开销大于收益。
	for _, v := range b {
		if slices.Contains(a, v) {
			return true
		}
	}
	return false
}

// containsAnyFold 报告 s 是否包含 keywords 中任一关键词（大小写不敏感）。
func containsAnyFold(s string, keywords []string) bool {
	lower := strings.ToLower(s)
	for _, kw := range keywords {
		kw = strings.ToLower(strings.TrimSpace(kw))
		if kw != "" && strings.Contains(lower, kw) {
			return true
		}
	}
	return false
}
