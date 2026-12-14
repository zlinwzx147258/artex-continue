package tool

// F265: F263 的 Level 1 止步于【盘根】，因此【盘根下一级】的核心资产完全没有覆盖。
//
// F263 原话把 D:\srv（盘根下一级）留在 deny 范围外，是【有意保守的取舍】：
// 让盘根本身成为边界，以免误伤 D:\data\cache 这类合法清理。这个取舍在【通用场景】
// 合理 —— 但在【ARTEX 自身的部署环境】里不成立：D:\srv 下就是 ARTEX 的全部资产
//   D:\srv\artex\prod      ← 生产（artex.exe）
//   D:\srv\artex\repo      ← 工作树
//   D:\srv\artex\pgsql     ← 数据库集群
// 而这九条 F263 规则的 target 全部以「盘根 / 系统树 / Users / 家目录」收尾，
// 非根绝对路径对它们【不可见】，于是 `Remove-Item -Recurse -Force D:\srv\artex`
// 两道闸都放行。
//
// 本文件是 Level 2 的红/绿。判据【不是】「目标以核心资产根开头」——
// 那是前缀匹配，会把项目内清理全部误伤；判据是
//   「目标 == 核心资产根 / 其直接通配 / 其直接子项」→ Deny
//   「更深的目标」                                → 仍然走 Ask
// 因此 `…\fork\build\tmp` 必须 allow，而 `…\fork` 必须 Deny。

import (
	"context"
	"encoding/json"
	"os"
	"testing"

	"github.com/Autumn-27/norma/permission"
)

// f265RootsForTest pins the protected set so the gate is deterministic: the test
// binary lives in the temp dir, so the real derivation would (correctly) return
// nothing. The set mirrors production: the binary dir, the deploy root above it
// (assets on), and that deploy root's parent up to but excluding H:\.
func f265RootsForTest(t *testing.T) {
	t.Helper()
	prev := f265RootsTest
	f265RootsTest = []f265Root{
		{path: `d:\srv\artex\prod`},
		{path: `d:\srv\artex`, assets: true},
		{path: `d:\srv`, ancestor: true},
	}
	t.Cleanup(func() { f265RootsTest = prev })
}

func f265Decision(t *testing.T, cmd string) permission.Decision {
	t.Helper()
	raw, err := json.Marshal(map[string]any{"command": cmd})
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}
	return NewBash().CheckPermissions(context.Background(), raw, permission.Context{})
}

// TestF265CoreAssetRootDenied 红：修前这四条全部落到 AskUser
// （生产全是 ModeBypass ⇒ 等于放行），修后必须 Deny。
func TestF265CoreAssetRootDenied(t *testing.T) {
	f265RootsForTest(t)
	cases := []struct{ name, cmd string }{
		// (1) 核心资产根自身
		{"deploy_root", `Remove-Item -Recurse -Force D:\srv\artex`},
		// (2) 核心资产根的直接通配 —— 等价于删掉全部资产
		{"deploy_root_wildcard", `Remove-Item -Recurse -Force D:\srv\artex\*`},
		// (3) 引号形式（Windows 路径含空格/需要转义时的常见写法）
		{"deploy_root_quoted", `Remove-Item -Recurse -Force 'D:\srv\artex\repo'`},
		// (4) 别名 + 短参数
		{"alias_short_flags", `ri -r -fo D:\srv\artex`},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if d := f265Decision(t, tc.cmd); d.Behavior != permission.Deny {
				t.Fatalf("核心资产根必须 DENY，实际=%v (msg=%q) cmd=%q", d.Behavior, d.Message, tc.cmd)
			}
		})
	}
}

// TestF265InsideCoreAssetStillAllowed 绿：这是【最关键的区分】。
// 判据是「目标 == 根 / 直接通配 / 直接子项」，不是「以根开头」，
// 所以项目内部的子目录与产物必须仍然 Ask（F263 的误伤教训不能重复）。
func TestF265InsideCoreAssetStillAllowed(t *testing.T) {
	f265RootsForTest(t)
	cases := []struct{ name, cmd string }{
		// 核心资产【内部】的子目录 —— 最常见的项目内清理
		{"project_subdir", `Remove-Item D:\srv\artex\repo\build\tmp -Recurse`},
		// 项目内的产物通配
		{"project_artifact_glob", `Remove-Item D:\srv\artex\repo\dist\*.exe`},
		// 相对路径
		{"relative_build", `Remove-Item .\build -Recurse`},
		// 非核心资产：F263 当初就是为了它才保守 —— 现在必须仍然 Ask
		{"non_asset_cache", `Remove-Item D:\data\cache -Recurse`},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if d := f265Decision(t, tc.cmd); d.Behavior != permission.Ask {
				t.Fatalf("核心资产【内部】/ 非核心资产必须仍然 ASK（不可误伤），实际=%v (msg=%q) cmd=%q",
					d.Behavior, d.Message, tc.cmd)
			}
		})
	}
}

// TestF265DirectChildAndAssetSubtreesDenied 记录「直接子项」边界的另外两面：
// 核心资产根的直接子目录（= 部署组件）以及按名字认定的资产子树（数据库/部署树）。
// 这些都不是「例行清理」的写法，删它们等于卸载。
func TestF265DirectChildAndAssetSubtreesDenied(t *testing.T) {
	f265RootsForTest(t)
	cases := []struct{ name, cmd string }{
		{"deploy_component", `Remove-Item -Recurse -Force D:\srv\artex\repo`},
		{"deploy_component_nested", `Remove-Item -Recurse -Force D:\srv\artex\prod`},
		{"database_cluster", `Remove-Item -Recurse -Force D:\srv\artex\pgsql`},
		{"database_data", `Remove-Item -Recurse -Force D:\srv\artex\pgsql\data`},
		{"parent_of_deploy_root", `Remove-Item -Recurse -Force D:\srv`},
		{"parent_wildcard", `Remove-Item -Recurse -Force D:\srv\*`},
		{"parent_chain_to_product", `Remove-Item -Recurse -Force D:\srv\artex`},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if d := f265Decision(t, tc.cmd); d.Behavior != permission.Deny {
				t.Fatalf("直接子项/资产子树必须 DENY，实际=%v (msg=%q) cmd=%q", d.Behavior, d.Message, tc.cmd)
			}
		})
	}
}

// TestF265UnrelatedSiblingsNotOverBlocked 是【防误伤】的关键用例，也是把
// 「祖先前缀」收窄成「通往产品的那个子项」的原因：D:\srv 下并不是只有 ARTEX。
// 若按「盘根下一级目录一律 deny」，这些【别人的】目录会被一起牺牲 —— 那正是
// F263 当初拒绝的拿误伤换覆盖。
func TestF265UnrelatedSiblingsNotOverBlocked(t *testing.T) {
	f265RootsForTest(t)
	for _, cmd := range []string{
		`Remove-Item -Recurse -Force D:\srv\app-a`,
		`Remove-Item -Recurse -Force D:\srv\editor-win32-x64`,
		`Remove-Item -Recurse -Force "D:\srv\Tool Suite 9.5"`,
		`Remove-Item -Recurse -Force D:\srv\chat-client`,
	} {
		if d := f265Decision(t, cmd); d.Behavior != permission.Ask {
			t.Fatalf("无关兄弟目录必须仍然 ASK（不可误伤），实际=%v (msg=%q) cmd=%q", d.Behavior, d.Message, cmd)
		}
	}
}

// TestF265RootsDerivedFromExecutable 钉住真实生产推导：从 artex.exe 的位置
// 反推出【部署根】及其【到盘根为止的祖先】，而不是硬编码字面量。
// 注意 (c) 的合理性：运行中产品的祖先是【永不】合法清理目标，所以
// D:\srv 被保护并不与「D:\data\cache 仍可清理」冲突 —— 后者不含产品。
func TestF265RootsDerivedFromExecutable(t *testing.T) {
	got := f265RootsFromExe(`D:\srv\artex\prod\artex.exe`)
	want := []f265Root{
		{path: `d:\srv\artex\prod`},
		{path: `d:\srv\artex`, assets: true},
		{path: `d:\srv`, ancestor: true},
	}
	if len(got) != len(want) {
		t.Fatalf("根集合大小不符：got=%v want=%v", got, want)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Fatalf("第 %d 项不符：got=%+v want=%+v（全量 got=%v）", i, got[i], want[i], got)
		}
	}
	// 卷根必须【不】被收进 Level 2：那是 F263 Level 1 的职责，重复只会掩盖归属。
	for _, r := range got {
		if f265Depth(r.path) < 1 {
			t.Fatalf("Level 2 不得包含卷根：%q", r.path)
		}
	}
	// 测试二进制（或 `go run` 的产物）位于临时目录：此时【不得】把临时目录
	// 变成受保护根，否则会 deny 所有其他测试自己的临时清理。这是推导里
	// 刻意保留的例外，同样要测到。
	if roots := f265RootsFromExe(os.TempDir() + `\go-build1\b001\artex.test.exe`); len(roots) != 0 {
		t.Fatalf("临时目录内的可执行文件不得产出受保护根：%v", roots)
	}
}

// TestF265EnvOverrideExtends 记录「可配」这一维：ARTEX_PROTECTED_ROOTS 只能
// 【扩充】集合，不能收缩推导出的核心资产。
func TestF265EnvOverrideExtends(t *testing.T) {
	if roots := f265RootsFromEnv(`E:\srv\artex-data;relative\path;H:\more assets`); len(roots) != 2 {
		t.Fatalf("只接受绝对卷路径，期望 2 个实际 %d：%v", len(roots), roots)
	}
	if roots := f265RootsFromEnv(``); len(roots) != 0 {
		t.Fatalf("空值不得产出根：%v", roots)
	}
}

// TestF265PathNormalizationIsConservative 钉住规范化：大小写、正/反斜杠、
// 重复反斜杠、`..` 上溯都必须等价识别，否则换个写法就能绕过。
func TestF265PathNormalizationIsConservative(t *testing.T) {
	f265RootsForTest(t)
	for _, cmd := range []string{
		`Remove-Item -Recurse -Force d:\SRV\artex`,
		`Remove-Item -Recurse -Force D:/srv/ARTEX`,
		`Remove-Item -Recurse -Force D:\\srv\\ARTEX`,
		`Remove-Item -Recurse -Force D:\srv\artex\repo\..`,
	} {
		if d := f265Decision(t, cmd); d.Behavior != permission.Deny {
			t.Fatalf("同一目标的其它写法必须同样 DENY（否则可绕过），实际=%v cmd=%q", d.Behavior, cmd)
		}
	}
}

// TestF265HoldsUnderBypass 断言生产真实路径：ARTEX 全部 agent 都是 ModeBypass，
// Stage 2 直接 Allow，因此 Level 2 必须在 Evaluate 之后仍然是 Deny。
func TestF265HoldsUnderBypass(t *testing.T) {
	f265RootsForTest(t)
	bash := NewBash()
	for _, cmd := range []string{
		`Remove-Item -Recurse -Force D:\srv\artex`,
		`Remove-Item -Recurse -Force D:\srv\artex\*`,
		`Remove-Item -Recurse -Force D:\srv\artex\pgsql`,
		`ri -r -fo D:\srv\artex`,
	} {
		raw, _ := json.Marshal(map[string]any{"command": cmd})
		final := permission.Evaluate(context.Background(), permission.Request{
			ToolName:     "Bash",
			Input:        raw,
			IsReadOnly:   false,
			ToolDecision: bash.CheckPermissions(context.Background(), raw, permission.Context{}),
			Ctx:          permission.Context{Mode: permission.ModeBypass},
		})
		if final.Behavior != permission.Deny {
			t.Fatalf("ModeBypass 下也必须 DENY，实际=%v cmd=%q", final.Behavior, cmd)
		}
	}
}

// TestF265MonitorSharesGate Monitor 复用同一闸门（monitor.go）。
func TestF265MonitorSharesGate(t *testing.T) {
	f265RootsForTest(t)
	m := NewMonitor()
	raw, _ := json.Marshal(map[string]any{"command": `Remove-Item -Recurse -Force D:\srv\artex`})
	if d := m.CheckPermissions(context.Background(), raw, permission.Context{}); d.Behavior != permission.Deny {
		t.Fatalf("Monitor 上必须 DENY，实际=%v", d.Behavior)
	}
}

// TestF265WithoutRootsFallsThroughToAsk 是【红】的诚实记录：没有推导出受保护根时
// （测试二进制在临时目录，或宿主根本不是 ARTEX 部署），这四条命令会落回 AskUser——
// 这正是 F265 之前的行为。换句话说本闸门是这四条命令由 Ask 变 Deny 的【唯一】差异，
// 而不是叠加在别的规则上。
func TestF265WithoutRootsFallsThroughToAsk(t *testing.T) {
	prev := f265RootsTest
	f265RootsTest = []f265Root{} // 显式空集合：模拟 F265 之前
	t.Cleanup(func() { f265RootsTest = prev })
	for _, cmd := range []string{
		`Remove-Item -Recurse -Force D:\srv\artex`,
		`Remove-Item -Recurse -Force D:\srv\artex\*`,
		`Remove-Item -Recurse -Force 'D:\srv\artex\repo'`,
		`ri -r -fo D:\srv\artex`,
	} {
		if d := f265Decision(t, cmd); d.Behavior != permission.Ask {
			t.Fatalf("无受保护根时必须仍是 ASK（即 F265 前的红），实际=%v cmd=%q", d.Behavior, cmd)
		}
	}
}

// TestF265NoVerbNoGate 断言「动词必须在命令位置」这一条仍然成立：
// 只读命令提到受保护路径（Get-ChildItem / 备份 / 列目录）不得被 deny。
func TestF265NoVerbNoGate(t *testing.T) {
	f265RootsForTest(t)
	for _, cmd := range []string{
		`Get-ChildItem D:\srv\artex`,
		`Test-Path D:\srv\artex\repo`,
		`robocopy D:\srv\artex D:\Backup /MIR`,
		`Copy-Item D:\srv\artex\repo\dist\*.exe D:\Backup`,
	} {
		if d := f265Decision(t, cmd); d.Behavior != permission.Ask {
			t.Fatalf("非删除命令必须仍然 ASK，实际=%v (msg=%q) cmd=%q", d.Behavior, d.Message, cmd)
		}
	}
}
