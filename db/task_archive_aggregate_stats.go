package db

import (
	"encoding/json"
	"log"
	"sort"
	"sync"
)

// taskArchiveAggregate is the compact, non-sensitive statistics section of a
// cold archive manifest. Fields are additive so older archive formats remain
// readable when new dashboard dimensions are introduced.
type taskArchiveAggregate struct {
	TokenProfiles     []ProfileUsage    `json:"token_profiles"`
	TokenDaily        []ProfileDayUsage `json:"token_daily"`
	Skills            map[string]int    `json:"skills"`
	SkillStats        []SkillStat       `json:"skill_stats"`
	MissingSkillStats []SkillStat       `json:"missing_skill_stats"`
	Tools             map[string]int    `json:"tools"`
	FindingStats      FindingStats      `json:"finding_stats"`
}

// perf: archivedTaskAggregates 被 6 个仪表盘入口每次请求各调一次，而每次都要把
// task_archives.aggregate_stats 全表拉回并逐条 JSON 解码；归档量随使用线性增长，
// 单次请求的 I/O 与解码开销同步放大。
//
// 这里加进程内缓存，但**不用 TTL/显式失效点保证正确性**——惰性 TTL 会读到旧值
// (数据正确性 bug)，而归档完成(CompleteTaskArchive)/恢复(CompleteTaskArchiveRestore)/
// 删除(DeleteTaskArchiveStub)分别落在另外的文件里，没有单一钩子可挂。
//
// 改用「可见归档行的 (id, 版本) 集合指纹」做每个调用的校验：三元组
// (db, server, md5(string_agg(id || ':' || updated_at || ':' || xmin))) 不变 ⇒ 结果必然不变。
//
// R24 实测确认过一版**指纹盲区**：早先只哈希 id 集合，`UPDATE task_archives SET
// aggregate_stats=...`（id 集合不变）后指纹不变，第二次调用仍返回旧 stats。
// 该盲区当时不可达（aggregate_stats 只在 CompleteTaskArchive 一处写入，且同一句
// UPDATE 同时把 tasks.archived_at 从 NULL 置为 now()，行首次进入可见集合 ⇒ 指纹必变），
// 但那是**隐式契约**：sub-agent 在测试里已经能复现盲区，任何新增的「在已可见归档行上
// 改写 aggregate_stats」的路径都会静默把旧值喂给 6 个仪表盘。所以这里让指纹覆盖内容维度。
//
// 覆盖方式经过实测取舍（1000 条归档行、每行约 1.1KB 真实形状的 aggregate_stats）：
//   - md5(aggregate_stats::text)（R24 的原始建议）：把它 detoast 成文本再哈希，
//     单次指纹 0.66ms → 65.5ms，**+65ms**，远超「<5ms 才采用」的门槛。缓存因此比
//     它要替代的那次全量读取（JSON 解码，同场景 144.8ms）也没省下多少，等于把仪表盘
//     的延迟重新做了一遍——不可接受。
//   - updated_at：单次指纹 0.58ms → 0.66ms，**±0ms**，且同样能捕获「id 集合不变、
//     内容被改写」（实测 old_changed=false / updated_at_changed=true）。
// 因此采用 updated_at（并叠一个 xmin，见下）。它成立的依据是仓库内的 schema 契约：
//   db/schema.sql 的 trg_task_archives_upd BEFORE UPDATE ON task_archives →
//   set_updated_at()，而该函数无条件执行 `NEW.updated_at = now()`（不看 OLD/NEW），
//   所以 task_archives 上**任何** UPDATE（谁写的、写哪一列、甚至显式赋值 updated_at）
//   都会把一个新时间戳写进该行。TestArchivedTaskAggregatesTriggerContract 直接断言
//   这条契约，避免它被悄悄改掉后指纹静默退化成「只看 id 集合」。
//
// 为什么同时叠 xmin：updated_at 是 TIMESTAMPTZ（微秒粒度），理论上两次改写落在同一
// 微秒会得到相同指纹；而 updated_at 又依赖上面那条触发器契约。xmin 是 MVCC 的行版本
// 号，**任何** UPDATE 都必然产生新元组和新 xmin，不依赖任何触发器，也是零 detoast
// 代价。实测「updated_at + xmin」1000 行真实形状下 0.81ms（基线 0.58ms，**+0.24ms**），
// 远低于 5ms 门槛，所以两个都要：任一条被破坏时另一个仍然兜住。
//
// 与显式失效的关系：CompleteTaskArchive / CompleteTaskArchiveRestore /
// DeleteTaskArchiveStub 成功后都会调 InvalidateArchivedTaskAggregatesCache。
// 那是**冗余但更正确**的双保险——指纹只保证「我们想到了的维度」完备，显式失效
// 让写路径自己声明「我改了聚合数据」，不必指望指纹的完备性。
//
// 多实例部署说明：缓存与失效都是**进程内**的。A 实例归档完成后只清自己的缓存；
// B 实例的缓存靠上面这次指纹校验兜住（内容变了指纹就变），不会长期读到旧值。
var archivedAggregateCache struct {
	mu       sync.Mutex
	dbName   string
	serverAd string
	finger   string
	items    []taskArchiveAggregate
	valid    bool
}

// InvalidateArchivedTaskAggregatesCache 显式丢弃缓存。归档完成 / 恢复 / 删除三条
// 写路径在提交成功后各自调用它（见 CompleteTaskArchive、CompleteTaskArchiveRestore、
// DeleteTaskArchiveStub）；常规读取路径不依赖它（每次调用都会校验指纹）。
//
// 这是**进程内**缓存：多实例部署时它只清掉当前进程的条目，其他实例的条目由指纹
// 校验兜住——它们的下一次调用会因为 aggregate_stats 内容变化而重新读取。
func InvalidateArchivedTaskAggregatesCache() {
	archivedAggregateCache.mu.Lock()
	archivedAggregateCache.valid = false
	archivedAggregateCache.items = nil
	archivedAggregateCache.mu.Unlock()
}

// archivedAggregateFingerprint returns the (database, server, visible-archive version-set)
// identity the cache is keyed on. Keying on the database and server too keeps two *DB
// instances in one process (the test database and a live one share this package-level
// cache) apart.
//
// The id set alone is NOT enough: rewriting aggregate_stats on a row that is already
// visible leaves the id set untouched, and a cache keyed on ids would keep serving the
// pre-rewrite statistics to every dashboard (R24 指纹盲区, reproduced against the test
// database). Hashing updated_at + xmin closes that hole.
//
// Why not md5(aggregate_stats::text): measured at 1000 visible archives with ~1.1 KB of
// realistic aggregate_stats each, detoasting the jsonb costs +61.7ms per fingerprint
// against a 0.58ms baseline — while this function is on the dashboard path and the whole
// point of the cache is to avoid re-reading that data. updated_at and xmin are plain
// row metadata: measured +0.24ms for both. The trade is sound only because
// trg_task_archives_upd → set_updated_at() unconditionally stamps every UPDATE on
// task_archives (see db/schema.sql), which TestArchivedTaskAggregatesTriggerContract
// asserts; xmin covers that same rewrite independently of any trigger, so no single
// broken assumption silently degrades this to an id-only cache.
func (d *DB) archivedAggregateFingerprint() (dbName, serverAddr, fingerprint string, err error) {
	err = d.QueryRow(`SELECT COALESCE(current_database(),''),
       COALESCE(inet_server_addr()::text,'') || ':' || COALESCE(inet_server_port(),0)::text,
       COALESCE(md5(string_agg(archive.id::text || ':' || archive.updated_at::text || ':' || archive.xmin::text, ',' ORDER BY archive.id)), '')
FROM task_archives archive
JOIN tasks task ON task.id = archive.task_id
WHERE task.archived_at IS NOT NULL`).Scan(&dbName, &serverAddr, &fingerprint)
	return
}

func (d *DB) archivedTaskAggregates() ([]taskArchiveAggregate, error) {
	dbName, serverAddr, fingerprint, err := d.archivedAggregateFingerprint()
	if err != nil {
		return nil, err
	}
	archivedAggregateCache.mu.Lock()
	if archivedAggregateCache.valid &&
		archivedAggregateCache.dbName == dbName &&
		archivedAggregateCache.serverAd == serverAddr &&
		archivedAggregateCache.finger == fingerprint {
		// 复制外层切片再交出：缓存条目按只读对待，别让调用方改到共享数据。
		items := make([]taskArchiveAggregate, len(archivedAggregateCache.items))
		copy(items, archivedAggregateCache.items)
		archivedAggregateCache.mu.Unlock()
		return items, nil
	}
	archivedAggregateCache.mu.Unlock()

	rawItems, err := d.ArchivedAggregateStats()
	if err != nil {
		return nil, err
	}
	out := make([]taskArchiveAggregate, 0, len(rawItems))
	for _, raw := range rawItems {
		var item taskArchiveAggregate
		if err := json.Unmarshal(raw, &item); err != nil {
			// Skip the unreadable archive instead of failing the whole call. These
			// aggregates are stored as an opaque JSONB snapshot written by whichever
			// build produced the archive; one row in an older/foreign shape used to
			// take down every consumer at once (SkillStats, MissingSkillStats,
			// ToolStats, FindingStats, UsageByProfile, UsageByDay) — six dashboard
			// endpoints returning 500 because of a single stale manifest. Losing that
			// one archive's contribution is the smaller, visible-in-the-log failure.
			// Fields are additive by design (see taskArchiveAggregate), so a partial
			// decode would be worse than none: it would report zeros as real numbers.
			log.Printf("[archive] 跳过无法解析的归档统计（aggregate_stats 反序列化失败）: %v", err)
			continue
		}
		out = append(out, item)
	}

	archivedAggregateCache.mu.Lock()
	archivedAggregateCache.dbName = dbName
	archivedAggregateCache.serverAd = serverAddr
	archivedAggregateCache.finger = fingerprint
	archivedAggregateCache.items = out
	archivedAggregateCache.valid = true
	archivedAggregateCache.mu.Unlock()
	return out, nil
}

func mergeAgentKeys(current, incoming []string) []string {
	seen := make(map[string]bool, len(current)+len(incoming))
	out := make([]string, 0, len(current)+len(incoming))
	for _, group := range [][]string{current, incoming} {
		for _, key := range group {
			if key == "" || seen[key] {
				continue
			}
			seen[key] = true
			out = append(out, key)
		}
	}
	return out
}

func mergeArchivedSkillStats(live []SkillStat, archived []taskArchiveAggregate, missing bool) []SkillStat {
	byName := make(map[string]SkillStat, len(live))
	for _, current := range live {
		byName[current.Skill] = current
	}
	for _, aggregate := range archived {
		coldStats := aggregate.SkillStats
		if missing {
			coldStats = aggregate.MissingSkillStats
		} else if len(coldStats) == 0 {
			// Format v1 initially retained only the call-count map. Preserve those
			// summaries even though agent and timestamp dimensions are unavailable.
			for skill, calls := range aggregate.Skills {
				coldStats = append(coldStats, SkillStat{Skill: skill, Calls: calls, Tasks: 1})
			}
		}
		for _, cold := range coldStats {
			current := byName[cold.Skill]
			current.Skill = cold.Skill
			current.Calls += cold.Calls
			current.Tasks += cold.Tasks
			current.Agents = mergeAgentKeys(current.Agents, cold.Agents)
			if cold.LastUsed != nil && (current.LastUsed == nil || cold.LastUsed.After(*current.LastUsed)) {
				current.LastUsed = cold.LastUsed
			}
			byName[cold.Skill] = current
		}
	}
	out := make([]SkillStat, 0, len(byName))
	for _, current := range byName {
		out = append(out, current)
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].Calls != out[j].Calls {
			return out[i].Calls > out[j].Calls
		}
		return out[i].Skill < out[j].Skill
	})
	return out
}
