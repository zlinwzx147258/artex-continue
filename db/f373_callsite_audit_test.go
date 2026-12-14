package db

// F373 · 穷举审计：`err == nil` 不许被当成「PG 恢复」信号。
//
// 缺陷模式（同一形状，已被实测证明三次）：
//
//	实例1 F291  AppendActivity 在 spool 接管后返回 (0, nil) ⇒ engine 读成恢复
//	            ⇒ 退避永远升不到 30s（实测 448 行/90s、59 次误判恢复）。
//	实例2 F368  GetAgentByKey 命中进程内缓存 ⇒ 返回 (row, nil)，全程没发 SQL
//	            ⇒ 若调 NotePGSuccess() 就是同一个缺陷。
//	实例3 R371  constraints.go:58 / tools_digest.go:85 / assembly.go:284 是同一形状
//	            的残留（当时无缓存 ⇒ 潜在问题）。R371 实测：死句柄 + 缓存命中 ⇒
//	            (row,nil)，复刻旧版无条件 NotePGSuccess() 后 ConnAvailable() false→true。
//
// 本文件不测业务行为（那在 server/ 与 agent/ 的 F373 用例里），它测【调用点的
// 准入判据】，因为这一类缺陷的代价恰恰是"没人审的那一行"：
//
//	① 穷举：全仓 NotePGSuccess 真实调用点必须逐字等于白名单（新增一个点就变红）；
//	② 判据：agent/、server/ 的每个调用点必须有 F373-SQL-OK 标记（写明"为什么这里
//	   err==nil 等于真发起了 SQL"）；
//	③ 护栏：db/ 的每个调用点必须处在真的发起 SQL 的代码附近；
//	④ 反例固化：GetAgentByKey 那条缓存路径上不许出现调用（F368 修掉的正是它）；
//	⑤ 触发器：三个"暂时无缓存"的读函数仍必须无缓存 —— 谁加缓存谁先在这里变红，
//	   而不是让生产悄悄退避失灵。

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// f373Expected 是审计得出的**全部**真实调用点（文件 → 次数）。9 处。
//
//	db/  : settings.go:GetBool、llmretry.go:LLMRetryPolicy（都在 GetSetting 之后）、
//	        task_archives.go:ClaimTaskArchiveJob（FOR UPDATE 查询之后、COMMIT 之后）
//	server/: assembly.go:wireTools→ToolResolve（ListTools 之后）、
//	        dbgate.go:Observe（probeOnce→PingContext 真实探测恢复边沿）、
//	        engine.go:appendActivity（AppendActivityDeferred 且 deferred==nil）
//	agent/ : constraints.go:constraintBlock（ListConstraints 之后）、
//	        tools_digest.go:coldDigestsRecent（ActiveDigests 之后）
var f373Expected = map[string]int{
	"db/settings.go":        1,
	"db/llmretry.go":        1,
	"db/task_archives.go":   2,
	"server/assembly.go":    1,
	"server/dbgate.go":      1,
	"server/engine.go":      1,
	"agent/constraints.go":  1,
	"agent/tools_digest.go": 1,
}

// f373CallSite 是一个真实调用点（行号 1-based）。
type f373CallSite struct {
	key  string // 白名单键（仓库根为基准：db/settings.go…）
	file string // 可直接 os.ReadFile 的路径
	line int
}

// f373IsComment 报告这一行是否整行注释。只判整行，因为本仓的调用点都独占一行
// （`db.NotePGSuccess()`）；行尾注释里的函数名不应被算成调用点。
func f373IsComment(t string) bool {
	return strings.HasPrefix(t, "//") || strings.HasPrefix(t, "*") || strings.HasPrefix(t, "/*")
}

// f373Collect 扫描给定包目录下的非测试 .go 文件，返回真实调用点与逐文件计数。
func f373Collect(t *testing.T, dirs ...string) (map[string]int, []f373CallSite) {
	t.Helper()
	counts := map[string]int{}
	var sites []f373CallSite
	for _, dir := range dirs {
		ents, err := os.ReadDir(dir)
		if err != nil {
			t.Fatalf("读取目录 %s 失败: %v", dir, err)
		}
		for _, e := range ents {
			if e.IsDir() || !strings.HasSuffix(e.Name(), ".go") || strings.HasSuffix(e.Name(), "_test.go") {
				continue
			}
			full := filepath.ToSlash(filepath.Join(dir, e.Name()))
			// 白名单以仓库根为基准（db/...、server/...、agent/...），而这里的
			// dir 是 "../db" 这种相对于 db 包目录的形式 ⇒ 去掉前缀再登记。
			rel := strings.TrimPrefix(full, "../")
			lines := f373Lines(t, full)
			for i, raw := range lines {
				trimmed := strings.TrimSpace(raw)
				if f373IsComment(trimmed) || !strings.Contains(trimmed, "NotePGSuccess(") {
					continue
				}
				if strings.Contains(trimmed, "func NotePGSuccess") {
					continue // 定义本身
				}
				counts[rel]++
				sites = append(sites, f373CallSite{key: rel, file: full, line: i + 1})
			}
		}
	}
	return counts, sites
}

// f373Lines 读取文本文件为行切片（去掉 CR，避免 CRLF 影响 TrimSpace 之外的比较）。
func f373Lines(t *testing.T, path string) []string {
	t.Helper()
	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("读取 %s 失败: %v", path, err)
	}
	return strings.Split(strings.ReplaceAll(string(b), "\r\n", "\n"), "\n")
}

// TestF373CallSitesExhaustive 是 ①：调用点集合必须逐字等于白名单。
//
// 它会让"新增一个 NotePGSuccess 调用点"变成红灯，而不是等下一次 51 分钟停机
// 才发现退避升不上去。改白名单必须同时回答一个问题：这条路径真的发起 SQL 吗？
func TestF373CallSitesExhaustive(t *testing.T) {
	counts, sites := f373Collect(t, "../db", "../server", "../agent")

	for f, want := range f373Expected {
		if got := counts[f]; got != want {
			t.Errorf("F373：%s 有 %d 个 NotePGSuccess 调用点，期望 %d（新增/删除调用点必须在此登记并给出判据）", f, got, want)
		}
	}
	for f, got := range counts {
		if _, ok := f373Expected[f]; !ok {
			t.Errorf("F373：%s 出现了未登记的 %d 个 NotePGSuccess 调用点 —— 先判定「这条路径真的发起 SQL 吗」，再登记判据", f, got)
		}
	}
	t.Logf("F373：穷举到 %d 个真实调用点：%v", len(sites), counts)
	if len(sites) == 0 {
		t.Fatal("F373：一个调用点都没扫到，夹具失效（路径或 grep 判据写错了）")
	}
}

// TestF373AgentServerCallSitesHaveCriteria 是 ② 与 ④：
//   - agent/、server/ 的每个调用点前面必须有 F373-SQL-OK 判据标记（30 行内）；
//   - assembly.go 的 ToolAugment 区域内必须**没有**调用点（F368 的场景：缓存命中）。
func TestF373AgentServerCallSitesHaveCriteria(t *testing.T) {
	_, sites := f373Collect(t, "../agent", "../server")
	if len(sites) == 0 {
		t.Fatal("F373：没扫到 agent//server/ 的调用点，夹具失效")
	}
	for _, s := range sites {
		lines := f373Lines(t, s.file)
		from := s.line - 1 - 30
		if from < 0 {
			from = 0
		}
		marked := false
		for i := from; i < s.line-1; i++ {
			if strings.Contains(lines[i], "F373-SQL-OK") {
				marked = true
				break
			}
		}
		if !marked {
			t.Errorf("F373：%s:%d 的 NotePGSuccess 没有 F373-SQL-OK 判据注释 —— 没有判据的调用点就是下一次误判恢复的候选", s.key, s.line)
		}
	}

	// ④ 反例固化：wireAgentAugment（GetAgentByKey 有缓存）里绝不能出现调用。
	asm := f373Lines(t, "../server/assembly.go")
	start, end := -1, -1
	for i, l := range asm {
		if strings.HasPrefix(strings.TrimSpace(l), "func wireAgentAugment(") {
			start = i
		}
		if start >= 0 && strings.HasPrefix(strings.TrimSpace(l), "func wireTools(") {
			end = i
			break
		}
	}
	if start < 0 || end <= start {
		t.Fatalf("F373：定位不到 wireAgentAugment/wireTools 区域（start=%d end=%d），夹具失效", start, end)
	}
	for i := start; i < end; i++ {
		trimmed := strings.TrimSpace(asm[i])
		if !f373IsComment(trimmed) && strings.Contains(trimmed, "NotePGSuccess(") {
			t.Errorf("F373：server/assembly.go:%d 在 wireAgentAugment 里调了 NotePGSuccess —— "+
				"GetAgentByKey 命中进程内缓存时根本没发 SQL，这就是 F368 已修掉的缺陷形状", i+1)
		}
	}
}

// TestF373DBCallSitesAreAfterRealSQL 是 ③：db/ 的调用点必须处在真的发起 SQL 的
// 代码附近（±60 行内有 SQL 语句，或调用了已知会发起 SQL 的函数）。
func TestF373DBCallSitesAreAfterRealSQL(t *testing.T) {
	sqlEvidence := []string{
		"SELECT ", "INSERT ", "UPDATE ", "DELETE ",
		"d.GetSetting(", "d.BeginTx(", "QueryRow(", "d.Query(", "d.Exec(",
	}
	_, sites := f373Collect(t, "../db")
	if len(sites) == 0 {
		t.Fatal("F373：没扫到 db/ 的调用点，夹具失效")
	}
	for _, s := range sites {
		lines := f373Lines(t, s.file)
		lo, hi := s.line-1-60, s.line-1+60
		if lo < 0 {
			lo = 0
		}
		if hi > len(lines) {
			hi = len(lines)
		}
		hit := ""
		for i := lo; i < hi; i++ {
			for _, ev := range sqlEvidence {
				if strings.Contains(lines[i], ev) {
					hit = ev
					break
				}
			}
			if hit != "" {
				break
			}
		}
		if hit == "" {
			t.Errorf("F373：%s:%d 的 NotePGSuccess 附近找不到任何 SQL 证据 —— 这条路径可能根本没访问 PG", s.key, s.line)
		}
	}
}

// TestF373ReadPathsStillUncached 是 ⑤：三个"当前无缓存"的读函数必须仍然直查。
//
// 这是本缺陷的触发器：R371 明确说这三处"当前没有缓存，所以属于潜在问题，但已
// 证明一旦加缓存就会致命"。与其等缓存被加上之后靠人发现，不如让缓存本身先在
// 这里变红 —— 届时同时要处理调用点（要么改成"缓存命中不恢复"，要么删掉调用）。
func TestF373ReadPathsStillUncached(t *testing.T) {
	cases := []struct{ file, fn, query string }{
		{"../db/constraints.go", "func (s *ExplorationStore) ListConstraints(", "SELECT"},
		{"../db/digest.go", "func (s *ExplorationStore) ActiveDigests(", "SELECT"},
		{"../db/tools.go", "func (d *DB) ListTools(", "SELECT"},
	}
	// 缓存痕迹：命中快路径必然有这些词之一。
	cacheTraces := []string{"sync.Map", "Cache", "cache", "memo", "snapshot"}
	for _, c := range cases {
		lines := f373Lines(t, c.file)
		start, end := -1, -1
		for i, l := range lines {
			if strings.HasPrefix(strings.TrimSpace(l), c.fn) {
				start = i
			}
			if start >= 0 && i > start && strings.HasPrefix(strings.TrimSpace(l), "}") {
				end = i
				break
			}
		}
		if start < 0 || end <= start {
			t.Fatalf("F373：定位不到 %s 的函数体（start=%d end=%d），夹具失效", c.fn, start, end)
		}
		body := lines[start : end+1]
		queries := 0
		for _, l := range body {
			if strings.TrimSpace(l) != "" && !f373IsComment(strings.TrimSpace(l)) && strings.Contains(l, c.query) {
				queries++
			}
		}
		if queries != 1 {
			t.Errorf("F373：%s 的函数体里有 %d 处 %s，期望恰好 1 处（读路径的形状变了，请重新判定调用点判据）", c.fn, queries, c.query)
		}
		for _, l := range body {
			trimmed := strings.TrimSpace(l)
			if f373IsComment(trimmed) {
				continue
			}
			for _, tr := range cacheTraces {
				if strings.Contains(trimmed, tr) {
					t.Errorf("F373：%s 出现了缓存痕迹 %q（%s）—— 一旦加缓存，agent//server/ 上那行 "+
						"NotePGSuccess 就会把「缓存命中」读成「PG 恢复」，与 F291 同源；必须同时改掉调用点",
						c.fn, tr, trimmed)
				}
			}
		}
	}
}
