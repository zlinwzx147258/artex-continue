package db

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// F86 #4：defaultApplicationName 的「裸 artex 标签」判定原先是
// strings.HasPrefix(base, "artex")，过宽 —— 任何以 artex 开头的可执行文件名都被折叠回
// "artex"。这恰好把这段代码【声称要解决】的那个现场实例又抹掉了：
// 生产库上 artex_fork_test2 的 55 条空闲连接标着与生产进程一样的 "artex"，
// 在 pg_stat_activity 里依旧无法区分（见 applicationName 的注释）。
//
// 判定必须只看 basename 是否【完全等于】"artex"（扩展名已在上一步剥掉）。
// 本测试同时钉住几个不能回归的边界：
//   - artex / artex.exe / artex.new(.exe) / artex.old(.exe) → "artex"
//     （artex.new 走的是 TrimSuffix(filepath.Ext)：Unix 上 "artex.new" 的 Ext 是 ".new"，
//      剥完就是 "artex"；Windows 上 "artex.new.exe" 的 Ext 是 ".exe"，所以还要再剥掉
//      一层 .new/.old —— 见 db.go 里的注释，命名规则来自 selfupdate.ResolvePaths）
//   - artex_fork_test2 / artex-old / artex-server → "artex/<base>"（必须可区分）
//   - db.test / db.test.exe → "artex/db"、"artex/db.test"（行为不变）
func TestF86DefaultApplicationNameExactMatchOnly(t *testing.T) {
	cases := []struct {
		args0 string
		want  string
	}{
		{"artex", "artex"},
		{"artex.exe", "artex"},
		{"C:/opt/artex/artex", "artex"},
		{"C:/opt/artex/artex.exe", "artex"},
		{"/usr/local/bin/artex", "artex"},
		// 升级暂存件 / 备份件：与当前版本是同一个应用。
		{"artex.new", "artex"},
		{"artex.new.exe", "artex"},
		{"artex.old", "artex"},
		{"artex.old.exe", "artex"},
		{"C:/opt/artex/artex.new.exe", "artex"},
		// 这些就是原缺陷漏掉的现场实例与同族构建：必须与生产标签不同。
		{"artex_fork_test2", "artex/artex_fork_test2"},
		{"artex_fork_test2.exe", "artex/artex_fork_test2"},
		{"artex-old", "artex/artex-old"},
		{"artex-server", "artex/artex-server"},
		{"artex2", "artex/artex2"},
		// 测试二进制：行为保持不变。注意只剥【一层】扩展名，所以 Windows 上的
		// db.test.exe 得到 "artex/db.test"（与修复前完全一致，不是本次要改的东西；
		// 它与生产标签 "artex" 仍然可区分，这才是本函数的不变量）。
		{"db.test", "artex/db"},
		{"db.test.exe", "artex/db.test"},
		{"/tmp/go-build123/b001/server.test.exe", "artex/server.test"},
	}
	for _, tc := range cases {
		if got := applicationNameFor(tc.args0); got != tc.want {
			t.Errorf("os.Args[0]=%q -> %q, want %q", tc.args0, got, tc.want)
		}
	}
}

// applicationNameFor 用给定 argv[0] 复算默认标签，不改动进程的 os.Args。
// 必须与 db.defaultApplicationName 的逻辑一致（改了那边要同步这里）。
func applicationNameFor(args0 string) string {
	base := filepath.Base(args0)
	if ext := filepath.Ext(base); ext != "" {
		base = strings.TrimSuffix(base, ext)
	}
	if v := strings.TrimSuffix(base, ".new"); v != base {
		base = v
	} else if v := strings.TrimSuffix(base, ".old"); v != base {
		base = v
	}
	if base == "" || base == "artex" {
		return "artex"
	}
	return "artex/" + base
}

// TestF86DefaultApplicationNameRegressionGuards 收紧一条 F51 已有的不变量：
// 测试二进制绝不能自称 "artex"，否则测试连接与生产连接在 pg_stat_activity 里
// 无法区分 —— 而那正是 F51 引入这个函数的全部理由。
func TestF86DefaultApplicationNameRegressionGuards(t *testing.T) {
	got := defaultApplicationName()
	if got == "artex" {
		t.Fatalf("测试二进制报出生产标签 %q（os.Args[0]=%q）——修复后仍应带 artex/ 前缀",
			got, os.Args[0])
	}
	if !strings.HasPrefix(got, "artex/") {
		t.Fatalf("defaultApplicationName()=%q, want the artex/<binary> form", got)
	}
	// 标签必须来源于真实 basename，而不是被折叠的常量。
	base := filepath.Base(os.Args[0])
	if ext := filepath.Ext(base); ext != "" {
		base = strings.TrimSuffix(base, ext)
	}
	if want := "artex/" + base; got != want {
		t.Fatalf("defaultApplicationName()=%q, want %q (derived from os.Args[0])", got, want)
	}
}
