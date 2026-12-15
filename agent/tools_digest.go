package agent

// cold-digest §6: graph_overview folding + the restore tools.
//
//	coldDigestsRecent — builds the folded cold region for graph_overview:
//	  cold_digests (flat {id, body, member_count}), newest-member first, capped.
//	expand_digest(id)  — level-1 restore: a digest's member compact list.

import (
	"context"
	"encoding/json"
	"fmt"
	"log"
	"sort"

	"github.com/Autumn-27/artex/db"
	actool "github.com/Autumn-27/norma/tool"
)

// digestMemberEntry builds the compact per-member view expand_digest returns —
// same shape as recent_facts / recent_done_intents (§6.1 middle level). store is
// the digest's OWNING store (the current task, or a read-only source task §2).
func (t *ToolSet) digestMemberEntry(store *db.ExplorationStore, id int64) (map[string]any, error) {
	n, err := store.GetNode(id)
	if err != nil {
		// DB 故障与「节点确实不存在」必须可区分：以前这里把读错误也报成 missing，
		// expand_digest 的调用方（LLM）会以为该成员已被删除而丢弃这条线索。
		return nil, fmt.Errorf("读取 digest 成员 #%d 失败: %w", id, err)
	}
	if n == nil {
		return map[string]any{"id": id, "missing": true}, nil
	}
	m := compactNode(n)
	m["state"] = n.State
	var p map[string]any
	if json.Unmarshal(n.Payload, &p) == nil {
		if c, ok := p["confidence"].(string); ok && c != "" {
			m["confidence"] = c
		}
	}
	return m, nil
}

// coldDigestsRecent returns a store's active digests as flat bodies for
// graph_overview, ordered by the recency of their freshest member (max member id ≈
// latest cooled node — a digest near the live frontier is likelier relevant), and
// capped at `cap`. Overflow digest ids are returned separately (moreIDs) so they
// stay reachable via expand_digest even when not shown inline — cold_digests is the
// only exit for folded cold nodes. Shared by the current task overview and the
// read-only related-task overview (§2 cross-task reuse).
//
// A digest whose member list cannot be read is kept VISIBLE with member_count -1
// (+ members_error) and is never trimmed into moreIDs: "读失败" must not be
// rendered as "这个摘要没有成员" (OCR 缺陷 tools_digest.go:77).
// digestItem is one active digest rendered for the overview. degraded marks a
// digest whose member list could not be read (freshness/member_count unknown).
type digestItem struct {
	id        int64
	entry     map[string]any
	freshness int64 // max member id (ids are monotonic ≈ creation time)
	degraded  bool  // member list unreadable → freshness/member_count unknown
}

func coldDigestsRecent(store *db.ExplorationStore, cap int) (shown []map[string]any, moreIDs []int64) {
	// F368: 前置拦截。退避窗口内这次读必然失败，而失败的处理是"跳过 digest"
	// （返回 nil），所以尝试连接换不来任何信息，只换来一次握手 + 一行日志。
	// 生产实测 90 秒停机里这里打了 49 行 —— 48 个 worker 每轮各一次。
	//
	// 业务语义不变：读不到 ⇒ 跳过（不崩），cold_digests 留空，下一轮再试。
	if !db.ConnAvailable() {
		return nil, nil
	}
	ads, err := store.ActiveDigests()
	if err != nil {
		// cold_digests 是折叠冷节点的唯一出口：读失败时静默返回「没有 digest」会让
		// 概览看起来一切正常，实际是查询挂了。至少留一条日志痕迹。
		//
		// F368: 连接类失败交给共享守卫归类（它自己会打迁移/汇总行），不逐次打印；
		// 非连接类（语法/权限…）照旧必打。
		if !db.NotePGError(err) {
			log.Printf("[digest] 读取 active digests 失败: %v", err)
		}
		return nil, nil
	}
	// F373-SQL-OK: 到达这里就说明这次读真的打了 PG —— 判据同 constraints.go 的
	// 三处：① `!db.ConnAvailable()` 的前置拦截已经 return（跳过不读走不到这里）；
	// ② store.ActiveDigests() 是无缓存直查（db/digest.go:110，只有一次 s.db.Query）；
	// ③ 失败分支已在上面 return。
	// ⇒ err==nil ⇒ 真的连上了 ⇒ 可以当恢复信号。将来给它加缓存必须同时删掉或
	// 改写这行（db.TestF373ReadPathsStillUncached 会先变红提醒）。
	db.NotePGSuccess()
	if len(ads) == 0 {
		return nil, nil
	}
	items := make([]digestItem, 0, len(ads))
	for _, d := range ads {
		items = append(items, coldDigestEntry(store, d))
	}
	return selectColdDigests(items, cap)
}

// digestMemberSource is the single store operation cold-digest rendering performs.
// Narrowing it to an interface (instead of *db.ExplorationStore) is what makes the
// "member list unreadable" path reachable in a test: DigestMembers runs on the same
// pool as ActiveDigests, so nothing outside the store can fail only the former.
// *db.ExplorationStore satisfies it as-is.
type digestMemberSource interface {
	DigestMembers(digestID int64) ([]int64, error)
}

// coldDigestEntry renders ONE active digest for the overview. Split out from
// coldDigestsRecent so the member-read failure path (the M-3 fix) can be driven
// directly with a real digest node.
func coldDigestEntry(store digestMemberSource, d *db.Node) digestItem {
	var p struct {
		Body string `json:"body"`
	}
	_ = json.Unmarshal(d.Payload, &p)
	ms, err := store.DigestMembers(d.ID) // sorted asc → last = freshest
	if err != nil {
		// 读失败 ≠「这个 digest 没有成员」。以前只记日志、让 ms 保持 nil，于是下面
		// 产出 member_count: 0 + freshness: 0：概览上它变成一个「没有任何成员的折叠
		// 区」，还会被排序挤到末尾、截断进 cold_digests_more（只剩裸 id）。而
		// cold_digests 是折叠冷节点的唯一出口，LLM 极可能据此把这条摘要当成空/不重要
		// 而丢弃 —— 与「区分查询失败 ≠ 无数据」正好相反（OCR 缺陷 tools_digest.go:77）。
		log.Printf("[digest] 读取 digest #%d 成员失败（member_count 记为未知，保留 body 可见）: %v", d.ID, err)
		return digestItem{id: d.ID, degraded: true, entry: degradedDigestEntry(d.ID, p.Body, err)}
	}
	var fresh int64
	if len(ms) > 0 {
		fresh = ms[len(ms)-1] // ids are monotonic ≈ creation time
	}
	return digestItem{
		id:        d.ID,
		entry:     map[string]any{"id": d.ID, "body": p.Body, "member_count": len(ms)},
		freshness: fresh,
	}
}

// degradedDigestEntry builds the overview entry for a digest whose member list
// could not be read. member_count is -1 ("unknown"), never 0: 0 is a legitimate
// value meaning "this digest really has no members", and collapsing the two made
// a DB outage look like an empty fold-out region (§ M-3).
func degradedDigestEntry(id int64, body string, err error) map[string]any {
	return map[string]any{
		"id": id, "body": body,
		"member_count":  -1, // -1 = 未知（查询失败），0 才是「真的没有成员」
		"members_error": "读取成员列表失败，成员数与新鲜度未知: " + err.Error(),
	}
}

// selectColdDigests orders entries and applies the display cap. Degraded entries
// sort FIRST and are never moved into moreIDs: their recency is unknown, and
// burying them at the tail (freshness 0) is exactly how a read failure used to get
// truncated out of the only exit for folded cold nodes — leaving the model a bare
// id it has no reason to expand.
//
// F409: After selecting the top-`cap` freshest normal digests, those kept normal
// digests are emitted in ascending id order (oldest → newest) so creating a new
// digest appends at the tail instead of prepending at index 0 and invalidating
// all earlier digests in the LLM KV prefix cache.
func selectColdDigests(items []digestItem, cap int) (shown []map[string]any, moreIDs []int64) {
	sort.SliceStable(items, func(i, j int) bool {
		if items[i].degraded != items[j].degraded {
			return items[i].degraded
		}
		return items[i].freshness > items[j].freshness
	})
	var keptNormal []digestItem
	for _, it := range items {
		if it.degraded {
			shown = append(shown, it.entry)
			continue
		}
		if len(keptNormal) < cap {
			keptNormal = append(keptNormal, it)
			continue
		}
		moreIDs = append(moreIDs, it.id)
	}
	sort.SliceStable(keptNormal, func(i, j int) bool {
		return keptNormal[i].id < keptNormal[j].id
	})
	for _, it := range keptNormal {
		shown = append(shown, it.entry)
	}
	return shown, moreIDs
}

// hiddenMembersFor returns a predicate telling whether a member is hidden (folded
// into an active digest AND still cold) in the given store — so a source task's
// overview folds exactly the way that task folds itself (§2 cross-task: "当前任务
// 什么展示逻辑，关联任务就什么逻辑"). A revived (now hot) covered member is NOT
// hidden (§6 render-time revival check). Returns a never-hidden predicate when the
// store has no digests.
func hiddenMembersFor(store *db.ExplorationStore) func(int64) bool {
	// F402 (AG-04) / F368: short-circuit during PG outage backoff windows instead of
	// hammering the dead pool on every worker/planner overview render.
	// Note: intentionally does NOT call db.NotePGSuccess() here so F373's exhaustive
	// NotePGSuccess call-site whitelist (db/f373_callsite_audit_test.go) stays exact;
	// coldDigestsRecent immediately following in overview rendering handles recovery.
	if !db.ConnAvailable() {
		return func(int64) bool { return false }
	}
	covered, err := store.CoveredMembers()
	if err != nil {
		// 读失败 ≠ 「没有 digest」：后者返回空覆盖集是安全的，前者若当空处理则
		// 折叠关系整体丢失（节点重复展示）。两者都不隐藏，但故障要留痕。
		if !db.NotePGError(err) {
			log.Printf("[digest] 读取 covered members 失败，本轮不做折叠: %v", err)
		}
		return func(int64) bool { return false }
	}
	if len(covered) == 0 {
		return func(int64) bool { return false }
	}
	cg, _, err := loadColdGraph(store)
	if err != nil {
		// 拿不到冷图就无法做「复活检查」：hot 为 nil 会让 !hot[id] 恒为 true，
		// 于是所有 covered 成员（含已复活、本应重新展示的热节点）都被判定为 hidden 而
		// 从概览里消失。显示层宁可多露不可丢信息 —— 读取失败时一律不隐藏。
		if !db.NotePGError(err) {
			log.Printf("[digest] 加载冷图失败，本轮不做折叠（避免复活节点被误隐藏）: %v", err)
		}
		return func(int64) bool { return false }
	}
	hot := cg.hotSet()
	return func(id int64) bool { _, c := covered[id]; return c && !hot[id] }
}

// resolveDigest finds a digest node by id in the current task, else in a direct
// source task (read-only, §2). Returns the node, its owning store, and the source
// task id (0 = current task). A read failure is returned as an error rather than
// collapsed into (nil,nil,0): "查询失败" and "确实没有这个节点" must not look alike
// to the caller, which otherwise reports a DB outage as "#id 不是 digest 节点".
func (t *ToolSet) resolveDigest(id int64) (*db.Node, *db.ExplorationStore, int64, error) {
	if n, err := t.ts.GetNode(id); err != nil {
		return nil, nil, 0, fmt.Errorf("读取节点 #%d 失败: %w", id, err)
	} else if n != nil && n.Kind == db.KindDigest {
		return n, t.ts, 0, nil
	}
	srcs, err := t.ts.DirectSourceStores()
	if err != nil {
		return nil, nil, 0, fmt.Errorf("读取直接关联任务失败: %w", err)
	}
	for _, s := range srcs {
		if n, err := s.Store.GetNode(id); err != nil {
			return nil, nil, 0, fmt.Errorf("读取关联任务节点 #%d 失败: %w", id, err)
		} else if n != nil && n.Kind == db.KindDigest {
			return n, s.Store, s.Task.TaskID, nil
		}
	}
	return nil, nil, 0, nil
}

// expandDigest returns a digest's covered members as a compact list (§6.1). It is
// a distinct tool from node_detail because it returns a LIST of members, not one
// node's full detail.
func (t *ToolSet) expandDigest() actool.CoreTool {
	return t.writeExpTool("expand_digest",
		"展开一个 cold digest：返回它折叠的成员紧凑列表（id/summary/state/confidence），与概览 recent_facts/recent_done_intents 同形状。要某条完整细节/证据用 node_detail(member_id)。",
		map[string]any{
			"type": "object",
			"properties": map[string]any{
				"id": map[string]any{"type": "integer", "description": "digest 节点 id（来自概览 cold_digests）"},
			},
			"required": []any{"id"},
		},
		func(ctx context.Context, raw json.RawMessage) (actool.Result, error) {
			var in struct {
				ID int64 `json:"id"`
			}
			if err := json.Unmarshal(raw, &in); err != nil {
				// 参数解析失败时 in.ID 保持 0，以前会走到 resolveDigest(0) 并回一句
				// 「#0 不是 digest 节点」，把「输入坏了」误报成「节点不存在」。
				return actool.Errorf("invalid input: " + err.Error()), nil
			}
			n, store, srcTaskID, err := t.resolveDigest(in.ID)
			if err != nil {
				return jsonResult(map[string]any{"error": err.Error()})
			}
			if n == nil {
				return jsonResult(map[string]any{"error": fmt.Sprintf("#%d 不是 digest 节点（本任务或直接关联任务里都没找到）", in.ID)})
			}
			var p struct {
				Body string `json:"body"`
			}
			_ = json.Unmarshal(n.Payload, &p)
			members, err := store.DigestMembers(in.ID)
			if err != nil {
				// 查询失败以前返回成功的 members:[]，调用方无法区分「该 digest 确实没有
				// 成员」和「数据库读失败」，会直接得出摘要为空的错误结论。
				return jsonResult(map[string]any{"error": fmt.Sprintf("读取 digest #%d 的成员失败: %v", in.ID, err)})
			}
			list := make([]map[string]any, 0, len(members))
			for _, m := range members {
				entry, err := t.digestMemberEntry(store, m)
				if err != nil {
					return jsonResult(map[string]any{"error": err.Error()})
				}
				if srcTaskID > 0 { // 关联任务的成员：只读，带继承标记（§2）
					entry["inherited"] = true
					entry["source_task_id"] = srcTaskID
				}
				list = append(list, entry)
			}
			out := map[string]any{
				"id":      in.ID,
				"state":   n.State, // active / superseded
				"body":    p.Body,
				"members": list,
			}
			if srcTaskID > 0 {
				out["inherited"] = true
				out["source_task_id"] = srcTaskID
			}
			return jsonResult(out)
		})
}
