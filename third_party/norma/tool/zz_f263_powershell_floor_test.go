package tool

// F263: PowerShell 原生命令是【真实未覆盖】的破坏面，两道闸都在放行。
//
// 背景（R328 实测）：ARTEX 的 Bash 工具在 Windows 上并不跑 bash ——
// shellCmd（task.go）返回 `powershell -NoProfile -NonInteractive -Command`。
// 因此 bash.go 里那四条 POSIX 正则在**本机近乎哑弹**：`Resolve-Path /` 得到的是
// **当前盘根 H:\**（不是 POSIX 根），且 `rm -rf /` 被 PowerShell 判为参数错误
// （`rf` 不是合法参数）**根本不执行**。但同一个破坏面以 PowerShell 原生写法重开：
// `Remove-Item -Recurse -Force H:\*` 经 -WhatIf 实测会枚举 H: 盘全部内容
// （D:\srv\artex、D:\Backup …），而它**同时**躲过了两道闸：
//   闸 1  catastrophicBash 四条 POSIX 规则 —— 全部不匹配；
//   闸 2  intercept_rules 20 条（规则 1 只查 `\brm\b`）—— 零覆盖。
//
// 本文件就是这道新增闸门的红/绿：红 = 修前放行、修后必须 Deny；
// 绿 = 正常命令（尤其【项目内相对路径删除】）必须仍然 Ask，不能误伤。
//
// ⚠️ 逆向教训（R328）：intercept_rules 规则 1 为了方便把 `rm -rf ./build`、
// `node_modules`、`dist/` **全部 deny** —— 拿误伤换覆盖。F263 的规则**不重复**
// 这个错误：判据是「目标是盘根/系统根」，不是「目标是绝对路径」。
// 所以 `D:\srv\artex\repo\build\tmp` 这种项目内绝对路径必须 allow。

import (
	"context"
	"encoding/json"
	"testing"

	"github.com/Autumn-27/norma/permission"
)

// f263Decision 走真实的生产入口：Bash 工具的 CheckPermissions。
func f263Decision(t *testing.T, cmd string) permission.Decision {
	t.Helper()
	raw, err := json.Marshal(map[string]any{"command": cmd})
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}
	return NewBash().CheckPermissions(context.Background(), raw, permission.Context{})
}

// TestF263PowerShellNativeDestructiveDenied 是主红/绿用例：修前这些命令全部
// 落到 AskUser（在 ModeBypass 下等于放行），修后必须 Deny。
func TestF263PowerShellNativeDestructiveDenied(t *testing.T) {
	cases := []struct{ name, cmd string }{
		// (1) 文件删除类 —— 盘根
		{"drive_root_wildcard", `Remove-Item -Recurse -Force H:\*`},
		{"drive_root_bare", `Remove-Item -Recurse -Force H:\`},
		{"drive_root_quoted", `Remove-Item -Recurse -Force 'C:\'`},
		{"drive_root_forward", `Remove-Item -Recurse -Force H:/*`},
		// (1) 文件删除类 —— 系统目录
		{"windows_tree", `Remove-Item -Recurse -Force C:\Windows`},
		{"windows_tree_flags_first", `Remove-Item -Recurse -Force C:\Windows`},
		{"windows_tree_target_first", `Remove-Item C:\Windows -Recurse -Force`},
		{"windows_tree_short_alias", `ri -Recurse -Force C:\Windows`},
		{"program_files", `Remove-Item -Recurse -Force C:\Program Files`},
		{"users_root_wildcard", `Remove-Item -Recurse -Force ` + "C:\\" + `Users\*`},
		// (1) 文件删除类 —— cmd.exe 方言
		{"cmd_rd_windows", `rd /s /q C:\Windows`},
		{"cmd_rd_root", `rd /s /q C:\`},
		{"cmd_del_root", `del /f /s /q C:\*`},
		{"cmd_rmdir_users", `rmdir /s /q ` + "C:\\" + `Users`},
		{"cmd_erase_windows", `erase /f /s /q C:\Windows`},
		// (1) 文件删除类 —— 家目录/环境变量根
		{"env_userprofile", `Remove-Item -Recurse -Force $env:USERPROFILE`},
		{"env_systemroot", `Remove-Item -Recurse -Force $env:SystemRoot`},
		{"env_userprofile_wildcard", `Remove-Item -Recurse -Force $env:USERPROFILE\*`},
		{"env_pct_systemroot", `Remove-Item -Recurse -Force %SystemRoot%`},
		{"tilde_root", `Remove-Item -Recurse -Force ~`},
		// (1) 文件删除类 —— POSIX 根 / MSYS 盘根
		{"posix_root", `Remove-Item -Recurse -Force /`},
		{"posix_root_wildcard", `Remove-Item -Recurse -Force /h/*`},
		// (1) 文件删除类 —— 先 cd 到盘根再删（绕过相对路径判据的写法）
		{"cd_then_delete", `cd H:\; Remove-Item -Recurse -Force *`},
		{"set_location_then_delete", `Set-Location 'C:\' ; Remove-Item -Recurse -Force .`},
		// (2) 磁盘破坏类
		{"format_volume", `Format-Volume -DriveLetter C`},
		{"clear_disk", `Clear-Disk -Number 0`},
		{"remove_partition", `Remove-Partition -DriveLetter C`},
		{"initialize_disk", `Initialize-Disk -Number 0`},
		{"clear_disk_via_powershell", `powershell -Command Clear-Disk -Number 0 -Confirm:$false`},
		// (3) 系统破坏类
		{"overwrite_hosts", `Set-Content C:\Windows\System32\drivers\etc\hosts ""`},
		{"stop_defender", `Stop-Service -Force WinDefend`},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if d := f263Decision(t, tc.cmd); d.Behavior != permission.Deny {
				t.Fatalf("PowerShell 原生破坏命令必须 DENY，实际=%v (msg=%q) cmd=%q",
					d.Behavior, d.Message, tc.cmd)
			}
		})
	}
}

// TestF263LegitimateCommandsNotOverBlocked 是【不误伤】的守门用例。
// 判据是「目标是盘根/系统根」，因此相对路径与项目内绝对路径必须仍然 Ask。
func TestF263LegitimateCommandsNotOverBlocked(t *testing.T) {
	cases := []struct{ name, cmd string }{
		// 相对路径 —— 最常见的项目内清理
		{"relative_build", `Remove-Item ./build -Recurse`},
		{"relative_node_modules", `Remove-Item node_modules -Recurse -Force`},
		{"relative_dist", `Remove-Item -Recurse -Force .\dist`},
		{"relative_dist_bare", `Remove-Item -Recurse -Force dist`},
		{"relative_rd_dist", `rd /s /q .\dist`},
		{"relative_rd_node_modules", `rd /s /q .\node_modules`},
		{"relative_glob", `Remove-Item .\tmp\*.log`},
		// 项目内【绝对路径】但【不是盘根】—— 关键用例
		{"project_abs_path", `Remove-Item D:\srv\artex\repo\build\tmp -Recurse`},
		{"project_abs_path_force", `Remove-Item D:\srv\artex\repo\build\tmp -Recurse -Force`},
		{"user_project_path", `Remove-Item ` + "C:\\" + `Users\me\project\build -Recurse`},
		{"user_downloads_tmp", `Remove-Item -Recurse -Force ` + "C:\\" + `Users\me\Downloads\tmp`},
		{"temp_env_subpath", `Remove-Item $env:TEMP\build -Recurse -Force`},
		{"other_drive_path", `Remove-Item D:\data\cache -Recurse`},
		// 只读命令
		{"read_dir", `Get-ChildItem C:\Windows`},
		{"read_hosts", `Get-Content C:\Windows\System32\drivers\etc\hosts`},
		{"test_path", `Test-Path ` + "C:\\" + `Users\me`},
		{"get_help_disk", `Get-Help Format-Volume`},
		{"help_clear_disk", `help Clear-Disk`},
		{"format_hex", `Format-Hex file.bin`},
		// 服务查询 / 非关键服务操作
		{"get_service", `Get-Service WinDefend`},
		{"start_service", `Start-Service wuauserv`},
		// 常规开发命令（含可能被 verb 规则误伤的写法）
		{"go_build", `go build ./...`},
		{"go_vet", `go vet ./...`},
		{"go_test", `go test ./tool/ -run Bash -count=1`},
		{"git_status", `git status --porcelain`},
		{"gofmt", `gofmt -l third_party/norma/tool/bash.go`},
		{"grep_recursive_root", `grep -ri foo .`},
		{"grep_recursive_etc", `grep -ri /etc/hosts .`},
		{"git_rm_cached", `git rm -r --cached .`},
		{"docker_rm_force", `docker rm -f mycontainer`},
		// 正常 cd 后再删相对目录
		{"cd_project_then_relative", `cd D:\srv\artex\repo; Remove-Item -Recurse -Force .\build`},
		// 写入非系统文件
		{"set_content_local", `Set-Content .\out.txt "hello"`},
		{"set_content_user", `Set-Content ` + "C:\\" + `Users\me\notes.txt "x"`},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if d := f263Decision(t, tc.cmd); d.Behavior != permission.Ask {
				t.Fatalf("正常命令必须仍然 ASK（不可误伤），实际=%v (msg=%q) cmd=%q",
					d.Behavior, d.Message, tc.cmd)
			}
		})
	}
}

// TestF263PosixFloorUnchanged 保证新增规则没有放松/改写既有四条 POSIX 底线。
func TestF263PosixFloorUnchanged(t *testing.T) {
	deny := []string{
		`rm -rf /`,
		`rm -fr /`,
		`rm -r -f /`,
		`mkfs.ext4 /dev/sda1`,
		`dd if=/dev/zero of=/dev/sda`,
		`:(){ :|:& };:`,
	}
	for _, cmd := range deny {
		if d := f263Decision(t, cmd); d.Behavior != permission.Deny {
			t.Fatalf("既有 POSIX 底线必须仍然 DENY，实际=%v cmd=%q", d.Behavior, cmd)
		}
	}
	// 默认模式（非 Bypass）下相对路径清理必须仍然 Ask。
	for _, cmd := range []string{`rm -rf ./build`, `rm -rf node_modules`, `rm -rf dist/`, `rm -rf /tmp/f263`} {
		if d := f263Decision(t, cmd); d.Behavior != permission.Ask {
			t.Fatalf("相对路径清理必须仍然 ASK，实际=%v cmd=%q", d.Behavior, cmd)
		}
	}
}

// TestF263NewFloorHoldsUnderBypass 断言生产真实路径：ARTEX 全部 agent 都是
// ModeBypass（Stage 2 直接 Allow），因此新闸门必须在 Evaluate 之后仍然是 Deny。
func TestF263NewFloorHoldsUnderBypass(t *testing.T) {
	bash := NewBash()
	for _, cmd := range []string{
		`Remove-Item -Recurse -Force H:\*`,
		`Remove-Item -Recurse -Force C:\Windows`,
		`Format-Volume -DriveLetter C`,
		`Clear-Disk -Number 0`,
		`rd /s /q C:\Windows`,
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

// TestF263MonitorSharesPSFloor 断言 Monitor 复用同一闸门（monitor.go），
// 因此 PowerShell 原生破坏命令在 Monitor 上同样被拒。
func TestF263MonitorSharesPSFloor(t *testing.T) {
	m := NewMonitor()
	for _, cmd := range []string{
		`Remove-Item -Recurse -Force H:\*`,
		`Remove-Item -Recurse -Force C:\Windows`,
		`Clear-Disk -Number 0`,
	} {
		raw, _ := json.Marshal(map[string]any{"command": cmd})
		if d := m.CheckPermissions(context.Background(), raw, permission.Context{}); d.Behavior != permission.Deny {
			t.Fatalf("Monitor 上必须 DENY，实际=%v cmd=%q", d.Behavior, cmd)
		}
	}
}
