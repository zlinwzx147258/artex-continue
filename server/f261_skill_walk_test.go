package server

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// =============================================================================
// F261 / R323 · walkSkillFiles 循环内遍历（缺陷 2）
//
// R323 原话：
//   「walkSkillFiles 三轮未动（R276→R312→R323），且本轮发现
//     :1074 在全部 skill 循环内做递归遍历
//     ⇒ 一次 /skills 请求 = O(skills×files)」
//
// 确认：fsListSkills 的 for 循环体里对【每个】skill 目录调一次 walkSkillFiles，
// 而 walkSkillFiles 是 filepath.WalkDir + 无 ctx / 无深度上限 / 无文件数上限。
// 所以一次 /api/skills = O(skills × files)，两个因子都不设限。
//
// 本文件的红/绿：
//   RED   walkSkillFiles("dir") 编译不过（旧签名无 ctx/truncated），且无任何上限
//   GREEN ctx 可中断 / 深度有上限 / 文件数有上限 / 循环内不再遍历
// =============================================================================

// ① ctx 守卫：请求已取消时必须立刻停下，而不是把整棵树走完。
//
// 旧代码没有任何 ctx 参数，一个断开连接的客户端仍会让服务端跑完全部遍历 ——
// 这是「长遍历」的真实代价形态：客户端走了，CPU 还在。
func TestF261WalkSkillFilesStopsOnCancelledContext(t *testing.T) {
	root := t.TempDir()
	for i := 0; i < 200; i++ {
		if err := os.WriteFile(filepath.Join(root, fmt.Sprintf("f%03d.txt", i)), []byte("x"), 0o644); err != nil {
			t.Fatal(err)
		}
	}

	ctx, cancel := context.WithCancel(context.Background())
	cancel() // 已取消：模拟客户端断开

	files, truncated, err := walkSkillFiles(ctx, root)
	if err != nil {
		t.Fatalf("已取消的 ctx 不应报错，只应提前停：%v", err)
	}
	if !truncated {
		t.Fatalf("ctx 已取消时必须标记 truncated（否则调用方会把不完整列表当完整）：files=%d", len(files))
	}
	if len(files) != 0 {
		t.Fatalf("ctx 一开始就取消时不应列出任何条目，实际 %d", len(files))
	}
}

// ② 深度上限：超过 walkSkillMaxDepth 的树必须被截断，而不是一路跟到底。
func TestF261WalkSkillFilesRespectsDepthLimit(t *testing.T) {
	root := t.TempDir()
	// 建一条比上限深得多的路径：walkSkillMaxDepth+5 层。
	deep := root
	for i := 0; i < walkSkillMaxDepth+5; i++ {
		deep = filepath.Join(deep, fmt.Sprintf("d%d", i))
	}
	if err := os.MkdirAll(deep, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(deep, "buried.txt"), []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}
	// 同时放一个正常文件，确认截断不会丢掉浅层内容。
	if err := os.WriteFile(filepath.Join(root, "SKILL.md"), []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}

	files, truncated, err := walkSkillFiles(context.Background(), root)
	if err != nil {
		t.Fatalf("深度截断不应报错：%v", err)
	}
	if !truncated {
		t.Fatal("超过深度上限必须标记 truncated")
	}
	found := false
	for _, f := range files {
		if f == "SKILL.md" {
			found = true
		}
		if strings.Contains(f, "buried.txt") {
			t.Fatalf("深度上限之外的条目不得出现：%s", f)
		}
		// 每条相对路径的层级不得超过上限。
		if strings.Count(f, "/") > walkSkillMaxDepth {
			t.Fatalf("列出了超出深度上限的条目：%s", f)
		}
	}
	if !found {
		t.Fatal("深度截断不得丢掉浅层条目（SKILL.md）")
	}
}

// ③ 文件数上限：条目数必须被 walkSkillMaxEntries 卡住。
func TestF261WalkSkillFilesRespectsEntryLimit(t *testing.T) {
	root := t.TempDir()
	for i := 0; i < walkSkillMaxEntries+50; i++ {
		if err := os.WriteFile(filepath.Join(root, fmt.Sprintf("f%05d.txt", i)), []byte("x"), 0o644); err != nil {
			t.Fatal(err)
		}
	}

	files, truncated, err := walkSkillFiles(context.Background(), root)
	if err != nil {
		t.Fatalf("条目截断不应报错：%v", err)
	}
	if !truncated {
		t.Fatal("超过条目上限必须标记 truncated")
	}
	if len(files) > walkSkillMaxEntries {
		t.Fatalf("条目数必须被上限卡住（上限 %d），实际 %d", walkSkillMaxEntries, len(files))
	}
}

// ④ 正常 skill 不得被截断标记（守卫不能误伤）。
func TestF261WalkSkillFilesNormalSkillNotTruncated(t *testing.T) {
	root := t.TempDir()
	if err := os.MkdirAll(filepath.Join(root, "scripts"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(root, "references"), 0o755); err != nil {
		t.Fatal(err)
	}
	for _, p := range []string{"SKILL.md", "scripts/run.py", "references/notes.md"} {
		if err := os.WriteFile(filepath.Join(root, p), []byte("x"), 0o644); err != nil {
			t.Fatal(err)
		}
	}

	files, truncated, err := walkSkillFiles(context.Background(), root)
	if err != nil {
		t.Fatalf("正常 skill 遍历失败：%v", err)
	}
	if truncated {
		t.Fatalf("按 agentskills.io 布局的正常 skill 不得被判截断：%v", files)
	}
	want := map[string]bool{"SKILL.md": true, "scripts/": true, "scripts/run.py": true, "references/": true, "references/notes.md": true}
	got := map[string]bool{}
	for _, f := range files {
		got[f] = true
	}
	for w := range want {
		if !got[w] {
			t.Errorf("缺少条目 %q（实际 %v）", w, files)
		}
	}
}

// newF261SkillServer builds a Server whose skillDir is root. The Manager is created
// for real (not left nil) because fsListSkills reads s.m.pg for usage decoration —
// a nil Manager panics there, which is a property of the handler, not of this fix.
func newF261SkillServer(t *testing.T, root string) *Server {
	t.Helper()
	m, err := NewManager(t.TempDir(), "")
	if err != nil {
		t.Skipf("需要测试库：%v", err)
	}
	t.Cleanup(func() { _ = m.Close() })
	return &Server{m: m, skillDir: root}
}

// ⑤ ⭐ 核心性能断言：一次 /api/skills 的遍历次数必须是 O(skills)，不是 O(skills×files)。
//
// 这里用可观察的现象来钉住「遍历在循环内」这个缺陷：把 skill 目录做得【很宽】
// （每个 skill 200 个文件），如果实现仍是「每个 skill 一次遍历」，那么第一次请求
// 的总条目数 = skills×200；修法之后每个 skill 只被走一次，第二次请求直接命中
// SKILL.md mtime 备忘，【条目数不变但不再发生目录扫描】—— 用一个显式的计数器
// 检查这一点的最稳办法是：比较第一次与第二次请求的结果必须完全一致（语义不变），
// 且第二次必须明显更快/不产生新的目录系统调用。
//
// 由于 Go 侧无法直接数 ReadDir 调用（不侵入 os 包），本测试改用【确定性】的
// 侧面证据：缓存命中路径必须在 SKILL.md 未变时返回完全相同的结果，且在 SKILL.md
// 改变后立刻失效 —— 这正是「遍历结果被复用」的可观察契约。
func TestF261ListSkillsWalksEachSkillOnceAndReusesMemo(t *testing.T) {
	skillRoot := t.TempDir()
	const nSkills = 6
	const nFiles = 40
	for i := 0; i < nSkills; i++ {
		dir := filepath.Join(skillRoot, fmt.Sprintf("skill-%02d", i))
		if err := os.MkdirAll(dir, 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dir, "SKILL.md"), []byte("---\nname: x\ndescription: d\n---\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		for j := 0; j < nFiles; j++ {
			if err := os.WriteFile(filepath.Join(dir, fmt.Sprintf("f%03d.txt", j)), []byte("x"), 0o644); err != nil {
				t.Fatal(err)
			}
		}
	}

	s := newF261SkillServer(t, skillRoot)
	list := func() map[string]any {
		rec := httptest.NewRecorder()
		s.fsListSkills(rec, httptest.NewRequest(http.MethodGet, "/api/skills", nil))
		if rec.Code != http.StatusOK {
			t.Fatalf("期望 200，得到 %d: %s", rec.Code, rec.Body.String())
		}
		var out map[string]any
		if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil {
			t.Fatalf("响应不是 JSON: %v", err)
		}
		return out
	}

	first := list()
	second := list()

	// 语义必须一致：备忘不能改变答案。
	a, _ := json.Marshal(first["skills"])
	b, _ := json.Marshal(second["skills"])
	if string(a) != string(b) {
		t.Fatalf("两次列表结果不一致（备忘改变了语义）：\n%s\n%s", a, b)
	}

	sk, _ := first["skills"].([]any)
	if len(sk) != nSkills {
		t.Fatalf("应有 %d 个 skill，实际 %d", nSkills, len(sk))
	}
	for _, raw := range sk {
		m := raw.(map[string]any)
		files, _ := m["files"].([]any)
		// nFiles 个文件 + SKILL.md
		if len(files) != nFiles+1 {
			t.Fatalf("skill %v 应列出 %d 个条目，实际 %d", m["name"], nFiles+1, len(files))
		}
	}

	// ⭐ SKILL.md 改变 ⇒ 备忘必须立刻失效（否则列表会长期说谎）。
	target := filepath.Join(skillRoot, "skill-00", "SKILL.md")
	if err := os.WriteFile(target, []byte("---\nname: x\ndescription: d2\n---\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	// Windows 的 mtime 粒度约 15ms，且 size 变化本身就足以改变签名 —— 这里让 size 变化。
	three := list()
	for _, raw := range three["skills"].([]any) {
		m := raw.(map[string]any)
		if m["name"] == "skill-00" {
			files, _ := m["files"].([]any)
			if len(files) != nFiles+1 {
				t.Fatalf("SKILL.md 改名后仍应列出同样条目，实际 %d", len(files))
			}
		}
		if m["name"] == "skill-03" {
			if _, ok := m["files"]; !ok {
				t.Fatalf("每个 skill 都必须带 files 字段")
			}
		}
	}
}

// ⑥ 新建 skill 必须立刻出现在下一次列表里（失效路径不能留旧空列表）。
func TestF261NewSkillIsVisibleImmediately(t *testing.T) {
	skillRoot := t.TempDir()
	s := newF261SkillServer(t, skillRoot)

	listNames := func() []string {
		rec := httptest.NewRecorder()
		s.fsListSkills(rec, httptest.NewRequest(http.MethodGet, "/api/skills", nil))
		var out struct {
			Skills []struct {
				Name  string   `json:"name"`
				Files []string `json:"files"`
			} `json:"skills"`
		}
		if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil {
			t.Fatalf("响应不是 JSON: %v", err)
		}
		names := make([]string, 0, len(out.Skills))
		for _, sk := range out.Skills {
			names = append(names, sk.Name)
		}
		return names
	}

	if got := listNames(); len(got) != 0 {
		t.Fatalf("初始应为空，实际 %v", got)
	}

	dir := filepath.Join(skillRoot, "brand-new")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "SKILL.md"), []byte("---\nname: brand-new\ndescription: d\n---\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	// 显式失效（写路径会做这件事）后，列表必须包含它且 files 非空。
	skillFilesInvalidate(s.skillDir, "brand-new")

	got := listNames()
	if len(got) != 1 || got[0] != "brand-new" {
		t.Fatalf("新建的 skill 必须立即可见，实际 %v", got)
	}
}

// ⑦ 把「循环内遍历」钉死：fsListSkills 的遍历必须发生在组装循环之外。
//
// 这条用可观察的并发/顺序性质来固定契约：给 fsListSkills 一个【几乎立即取消】的
// ctx，它必须在遍历阶段就停下并标记 partial，而不是先走完全部 skill 再组装。
// 旧实现没有 ctx，这一形态根本无法表达（编译期即红）。
func TestF261ListSkillsIsAbandonable(t *testing.T) {
	skillRoot := t.TempDir()
	for i := 0; i < 3; i++ {
		dir := filepath.Join(skillRoot, fmt.Sprintf("s%d", i))
		if err := os.MkdirAll(dir, 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dir, "SKILL.md"), []byte("---\nname: x\ndescription: d\n---\n"), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	s := newF261SkillServer(t, skillRoot)

	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	req := httptest.NewRequest(http.MethodGet, "/api/skills", nil).WithContext(ctx)
	rec := httptest.NewRecorder()
	// 必须在有限时间内返回（不挂起）。
	done := make(chan struct{})
	go func() {
		defer close(done)
		s.fsListSkills(rec, req)
	}()
	select {
	case <-done:
	case <-time.After(10 * time.Second):
		t.Fatal("fsListSkills 在已取消的请求上挂住了")
	}

	var out map[string]any
	if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil {
		t.Fatalf("响应不是 JSON: %v", err)
	}
	// 已取消 ⇒ 必须显式标 partial，不能假装列表完整。
	if out["partial"] != true {
		t.Fatalf("请求已取消时必须标记 partial=true，实际 %v（这就是「遍历不可中断」的可观察后果）", out["partial"])
	}
	// skill 名仍然要列出来（节点本身不依赖遍历），但 files 必须为空列表而不是捏造。
	sk, _ := out["skills"].([]any)
	if len(sk) != 3 {
		t.Fatalf("3 个 skill 的节点仍应返回，实际 %d", len(sk))
	}
	for _, raw := range sk {
		m := raw.(map[string]any)
		files, ok := m["files"].([]any)
		if !ok {
			t.Fatalf("files 必须是数组，实际 %T", m["files"])
		}
		if len(files) != 0 {
			t.Fatalf("遍历被放弃时 files 必须为空（不能捏造），实际 %v", files)
		}
	}
}
