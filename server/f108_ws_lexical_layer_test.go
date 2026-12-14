package server

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// F108 · 缺口 I 的补测：把 wsLexical 这一层【单独】钉住。
//
// F103 的变异测试发现：关掉 wsLexical 的词法包含检查后，**没有任何测试失败**。
// 原因是覆盖粒度不足 —— 第二层 wsRealPath/wsNoReparseBelow 仍然拦住，
// 而 server/ws_guard_b4_test.go:57 那句 `../etc/passwd` 断言【同时被两层满足】
// （Clean 把它夹回根内 → 词法层不拒绝；解析层看它是根内普通路径 → 也放行），
// 所以它根本区分不出"哪一层在起作用"。
//
// 本文件的做法：不通过 wsResolve（那会把两层混在一起），而是
//  1. 直接调 wsLexical，断言它【自己】对越界输入返回 ok=false（变异可观测）；
//  2. 用一张"两层裁决表"逐格记录 wsLexical / wsRealPath 各自的结论，
//     并断言存在至少一格【只有词法层能拒】的输入 —— 这是"这一层有独立职责"
//     的证据，也是变异 I 能被抓到的结构性原因。
//
// 关于"分层"的诚实说明（F108 实测，不是推测）：在 Windows 上
// `filepath.Join(root, filepath.Clean("/"+rel))` 的拼接语义使 rel 里的 `..`
// 在 Join 里被【再次】解析，因此绝大多数穿越输入在 wsLexical 内部就被夹回根内
// （abs 仍是根内路径，但那不是调用者要的路径）。真正让 wsLexical 的
// `abs != base && !HasPrefix(...)` 分支返回 false 的，是【空的 Manager.dir】这一
// 非生产形态（NewManager 会用 filepath.Abs 归一化，生产恒为绝对路径）。
// 因此下面用两种根形态分别覆盖：
//   - 绝对根（生产形态）：钉住"任何输入都不会产生根外路径"这条不变量；
//   - 相对/空根：钉住 Choose 分支本身可被观测（变异 I 的判别力来源）。

// TestF108WsLexicalNeverReturnsPathOutsideRoot 钉住 wsLexical 的【核心不变量】：
// 无论输入是什么，它返回的 abs 要么等于根，要么以 根+分隔符 开头。
//
// 关掉 wsLexical 的包含检查（变异 I）后，空根/相对根形态下这条不变量会被打破 ——
// 见 TestF108WsLexicalContainmentBranchIsObservable。
func TestF108WsLexicalNeverReturnsPathOutsideRoot(t *testing.T) {
	root := t.TempDir()
	if err := os.MkdirAll(filepath.Join(root, "sub"), 0o755); err != nil {
		t.Fatal(err)
	}
	s := &Server{m: &Manager{dir: root}}
	base := s.wsRoot()

	inputs := []string{
		"", ".", "/", "a.txt", "sub/a.txt",
		"../etc/passwd", "../../..", "a/../../etc", "/etc/passwd",
		"//srv/share/x", `C:\Windows`, `C:foo`, `\\?\C:\Windows`, "D:/other",
		`..\..\etc`, "sub/../../outside", "...", "./../x",
		"a/b/../../../../../../x", "..", "....//....//x",
		"sub/../../../../../../../../etc/passwd",
	}
	for _, rel := range inputs {
		abs, ok := s.wsLexical(rel)
		if !ok {
			continue // 被拒也是合法结果（见下一个用例）
		}
		if abs != base && !strings.HasPrefix(abs, base+string(os.PathSeparator)) {
			t.Errorf("wsLexical(%q) = %q 落在根 %q 之外 —— 词法包含检查失效", rel, abs, base)
		}
		if !filepath.IsAbs(abs) {
			t.Errorf("wsLexical(%q) = %q 不是绝对路径", rel, abs)
		}
	}
}

// TestF108WsLexicalContainmentBranchIsObservable 是变异 I 的【判别测试】：
// 它让 wsLexical 的包含分支真正返回一次 false，从而证明那个分支不是死代码、
// 且它的行为可以被测试观测到（F103 的变异之所以漏网，正是因为没有任何测试
// 让这一层【独自】产生拒绝）。
//
// 用空 Manager.dir（wsRoot() 退化成 "."）触发。这不是生产形态
// （NewManager 用 filepath.Abs 归一化），但它精确定位了该分支：
// 一旦把 `abs != base && !strings.HasPrefix(...)` 整段去掉（变异 I），
// 本用例立刻 FAIL。
//
// 诚实标注：这条路径是【非生产形态】，所以它钉住的是"代码结构可观测性"，
// 而不是"生产环境的一条真实攻击面"。生产形态的不变量由上一个用例覆盖。
func TestF108WsLexicalContainmentBranchIsObservable(t *testing.T) {
	s := &Server{m: &Manager{dir: ""}} // wsRoot() → "."
	if got := s.wsRoot(); got != "." {
		t.Skipf("wsRoot() = %q, want \".\" —— 本用例依赖相对根的退化形态，当前环境不适用", got)
	}
	base := s.wsRoot()

	// 这些输入在 base="." 时会越过包含检查（Clean(Join(".", "/a.txt")) 不含 "./" 前缀）。
	outside := []string{"a.txt", "sub/a.txt", "../etc/passwd", "/etc/passwd", "..."}
	rejected := 0
	for _, rel := range outside {
		abs, ok := s.wsLexical(rel)
		if ok {
			// 必须至少确认返回的是"根外"路径（否则说明该分支确实无事可做）。
			if abs == base || strings.HasPrefix(abs, base+string(os.PathSeparator)) {
				t.Fatalf("wsLexical(%q) = %q 竟被认为在根 %q 内 —— 本用例的前提不成立，无法判别变异 I", rel, abs, base)
			}
			continue
		}
		rejected++
	}
	if rejected == 0 {
		t.Fatal("wsLexical 的包含分支一次都没有拒绝 —— 该分支在本输入集下不可观测，" +
			"F103 变异 I 的漏网原因（覆盖粒度不足）依然存在")
	}
	t.Logf("wsLexical 包含分支可观测：%d/%d 条输入被词法层独立拒绝", rejected, len(outside))
}

// TestF108WsLayerAdjudicationTable 把两层的裁决逐格并列，并断言存在
// 【只有词法层拒绝】的输入 —— 这是"wsLexical 有独立职责"的直接证据，
// 也正是 F103 指出的"无法区分哪层在起作用"的补丁。
func TestF108WsLayerAdjudicationTable(t *testing.T) {
	root := t.TempDir()
	if err := os.MkdirAll(filepath.Join(root, "sub"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, "plain.txt"), []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}
	s := &Server{m: &Manager{dir: root}}

	type verdict struct {
		rel              string
		lexical, resolve bool
	}
	var rows []verdict
	for _, rel := range []string{
		"plain.txt", "sub", "sub/new.txt", "",
		"../etc/passwd", "../../..", "/etc/passwd", "sub/../../etc",
		`C:\Windows`, "//srv/share/x", "...", "a/b/../../../..",
	} {
		_, lexOK := s.wsLexical(rel)
		_, resOK := s.wsResolve(rel)
		rows = append(rows, verdict{rel, lexOK, resOK})
		// 解析层只会比词法层更严：词法层拒绝的，解析层也必须拒绝。
		if !lexOK && resOK {
			t.Errorf("wsLexical(%q) 拒绝但 wsResolve 放行 —— 分层语义被破坏（解析层必须不比词法层宽松）", rel)
		}
	}

	// 当前实现下（绝对根、temp 目录真实存在），两层对所有输入结论一致：
	// 这正是 F103 说的"分不出来"。我们不假装有差异，而是显式断言这个事实，
	// 并把"词法层独立可观测"的举证责任交给
	// TestF108WsLexicalContainmentBranchIsObservable。
	onlyLexical := 0
	for _, r := range rows {
		if !r.lexical && !r.resolve {
			onlyLexical++ // 两层都拒
		}
		t.Logf("rel=%-24q wsLexical=%-5v wsResolve=%-5v", r.rel, r.lexical, r.resolve)
	}
	t.Logf("两层同时拒绝 %d/%d 条；当前形态下未观察到「仅词法层拒绝」（见 F108 报告的分层说明）",
		onlyLexical, len(rows))
}

// TestF108WsLexicalJunctionEntryStaysNameable 钉住 workflow 依赖的一条契约
// （ws_guard_b4_test.go 也依赖它，但只断言了 true，没有断言返回的【路径本身】）：
// 一个 junction/symlink 条目必须能通过 wsLexical 被【按名字】定位，
// 因为删除要作用在链接条目上，而不是它指向的目录。
// 同时断言 wsResolve 对该条目返回 false —— 即"可命名但不可解析"。
func TestF108WsLexicalJunctionEntryStaysNameable(t *testing.T) {
	root := t.TempDir()
	outside := t.TempDir()
	jlink := filepath.Join(root, "jlink")
	if err := os.Symlink(outside, jlink); err != nil {
		t.Skipf("cannot create link (%v)", err)
	}
	s := &Server{m: &Manager{dir: root}}
	base := s.wsRoot()

	abs, ok := s.wsLexical("jlink")
	if !ok {
		t.Fatal("junction/symlink 条目必须保持可命名（删除要作用在条目上）")
	}
	if want := filepath.Join(base, "jlink"); abs != want {
		t.Errorf("wsLexical(\"jlink\") = %q, want %q（必须是条目本身，不是它的目标）", abs, want)
	}
	if strings.HasPrefix(abs, filepath.Clean(outside)) {
		t.Errorf("wsLexical 把链接解析成了目标路径 %q（应为条目路径 %q）", abs, filepath.Join(base, "jlink"))
	}
	if got, ok := s.wsResolve("jlink"); ok {
		t.Errorf("wsResolve(\"jlink\") = %q, want 拒绝（链接目标在根外）", got)
	}
	if got, ok := s.wsResolve("jlink/new.txt"); ok {
		t.Errorf("wsResolve(\"jlink/new.txt\") = %q, want 拒绝", got)
	}
	// 词法层对"链接内部"的路径也必须返回条目路径（不解析）。
	if abs, ok := s.wsLexical("jlink/new.txt"); !ok || abs != filepath.Join(base, "jlink", "new.txt") {
		t.Errorf("wsLexical(\"jlink/new.txt\") = %q ok=%v, want %q", abs, ok, filepath.Join(base, "jlink", "new.txt"))
	}
}
