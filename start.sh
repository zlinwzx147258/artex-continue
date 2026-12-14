#!/bin/sh
# ARTEX 守护启动脚本（Linux / macOS / Docker ENTRYPOINT）
#
# 用法：
#   ./start.sh                       前台运行（Ctrl-C 停止）
#   nohup ./start.sh >artex.log 2>&1 &   后台常驻
#   ./start.sh -addr :80 -proxy 127.0.0.1:8081   额外参数原样透传给 artex
#                                    （不传参数时默认 -addr :9399 -proxy 127.0.0.1:9499，
#                                      见下方 set --；端口被占时脚本会先报错并给替代端口）
#
# 它只做一件事：把 artex 跑起来，进程退出后按退出码决定要不要再拉起。
#
#   0      用户正常停止        → 退出循环
#   75     程序请求重启        → 立刻重跑（页面点了"一键更新"或"回滚"）
#   74     启动注定失败        → 退出循环（不再重启；见 cmd/artex/main.go ExitStartup）
#                                例外：升级标记在盘上时先重跑有限次，见下面的分支注释
#   其他   崩溃                → 退避后重跑（1→2→4…最多 60 秒）
#
# 74 是必须区分的：端口被别的进程占住、监听地址非法、数据库配置错，重跑多少次结果
# 都一样。把它们当成"崩溃"会让脚本 1→2→4…60 秒地无限重启，日志刷满而问题永远
# 不会好——用户要的是一个明确的失败信号，不是一场重启风暴。
#
# 但 74 ≠ 永远不重跑：刚换装完（升级标记还在）时，自更新的自动回滚本来就靠"反复
# 拉起新版累计失败次数"来触发，直接退出会把这层安全网拆掉。
#
# 刻意不在这里做下载、SHA256 校验或换装：那些逻辑在 sh 和 bat 上要写两套，
# 而它们恰恰是最不能出错的一环——一旦换上跑不起来的二进制，本脚本会忠实地
# 反复拉起它，用户只能上机器手工救。所以校验/换装全部留在 Go 里（selfupdate 包），
# 由 artex 自己在启动时完成，脚本保持傻瓜化。
set -u

cd "$(dirname "$0")" || exit 1

BIN=./artex
[ -x "$BIN" ] || { echo "[artex] 找不到可执行文件 $BIN" >&2; exit 1; }

# ---- F279：绝不让 artex 从网络安装任何东西 ----
#
# artex 启动时会解析 ripgrep（rg）；在 F279 之前，只要 rg 解析不到就会跑
# `npm install -g @vscode/ripgrep`（联网）。代码默认值现已反转（安装需要显式
# NORMA_RIPGREP_ALLOW_INSTALL），cmd/artex/main.go 在启动时又钉了一遍，这一行是
# 第三层：任何不经过前两者的启动路径依然被覆盖。
#
# 这里用 NO_INSTALL 而不是「留空」，因为 NO_INSTALL 的优先级【高于】opt-in：
# 带着 ALLOW_INSTALL 的环境变量进到这个脚本，也不能把监护脚本变成联网开关。
# 要在开发机装 rg，请显式在交互式 shell 里 opt-in，让联网行为看得见。
#
# 只禁止【安装】，不禁止【使用】：rg 存在就照用，没有就退化为纯 Go grep。
export NORMA_RIPGREP_NO_INSTALL=1

DEFAULT_ADDR=:9399
DEFAULT_PROXY=127.0.0.1:9499

# 默认监听地址。为什么必须显式给：不设时裸跑会落到二进制内置的 flag 默认值
# :8787 + 代理 127.0.0.1:8788（见 cmd/artex/main.go），而这两个端口在本机都被
# 别的进程占着。:8787 被占 → 绑定失败 → 退出码 74 → 下面的 74 分支判定
# "启动注定失败"直接退出，服务停摆。
#
# 端口是【实测】选的，不是猜的（F136）：netstat 与 Go net.Listen 双重确认
# :9399/:9499 在本机无任何绑定。注意「netstat 没看到」还不够 —— Windows 允许
# 通配绑定与「只绑 127.0.0.1」的绑定并存而不报错，此时浏览器会连到后者。
# 常见例子：若其它本机服务占着 127.0.0.1:9010，Go 的
# net.Listen(":9010") 照样返回成功 —— 所以选端口要看 netstat 的【全部地址】。
#
# ⚠️ 还有比 9010 更难查的第三形态（F139 实测，本机稳定复现）：某个端口
# 【通配能绑、回环绑不了】，而 netstat 与 netsh 的排除表【都看不到它】——
# 多半落在 Windows 动态端口范围内（本机 1024 起 /64511 个）被 NAT/Hyper-V
# 预留。原定的 :9199 正是这种：
#   net.Listen(":9199")        -> OK,  bound [::]:9199
#   net.Listen("127.0.0.1:9199") -> FAIL, WSAEACCES
# 这最危险，因为 :9399 这一个地址同时承载前端与 API，而健康检查、前端、
# 反代都走 127.0.0.1 —— 「启动成功」与「回环不可达」可以同时成立，
# 换装后健康检查必然失败，会触发一次不必要的回滚，甚至被误判成「新版本坏了」。
# 所以判据必须是【通配与回环都能绑】，缺一不可，且要当场现测（会随时间变化）。
#
# 为什么不用 :9000：R76 实测 :9000 被生产实例(同一进程也监听 :8788)占用，
# fork 裸跑照样 exit 74。
[ "$#" -gt 0 ] || set -- -addr "$DEFAULT_ADDR" -proxy "$DEFAULT_PROXY"

# 端口预检（F136）。
#
# 为什么值得在拉起 artex 之前自己查一遍：真的撞端口时 artex 以 74 退出，而 74
# 的意思是"启动注定失败、不再重启"——脚本会直接退出，用户看到的是一句 exit，
# 得自己从日志里翻出是哪一条 bind 失败。这里提前把「哪个端口、谁占着、换哪个」
# 摆到终端上。
#
# 为什么它是【警告】而不是退出：判断端口是否空闲没有可靠办法。
#   - 只有 netstat 可能拿到占用者的 PID，但 netstat 不一定装了；
#   - 只有 Go 能百分百复刻 artex 的绑定语义，本脚本里没有 Go 的 listener。
# 任何一个都可能在"其实空闲"时误报，所以宁可多喊一句，也不能因为误判就不让启动。
# 真正的判据永远是 artex 自己的退出码（74 分支会原样转达）。
#
# 只对「脚本自己挑的默认端口」生效：用户显式传了 -addr 就按用户的来，不插嘴。
addr_port=$(printf '%s' "$DEFAULT_ADDR" | sed 's/.*://')
proxy_port=$(printf '%s' "$DEFAULT_PROXY" | sed 's/.*://')

used_lines() {
	netstat -ano 2>/dev/null | grep LISTENING || true
}

# 端口必须作为一个完整字段出现：":9399" 后面不能再跟数字，否则 93990 会被误判。
# netstat 行的末尾是 PID，所以不能用 "$" 去锚端口。
port_re() {
	printf ':%s([^0-9]|$)' "$1"
}

port_used() {
	used_lines | awk -v p="$(port_re "$1")" '$0 ~ p { found = 1 } END { exit !found }'
}

port_owner() {
	used_lines | awk -v p="$(port_re "$1")" '$0 ~ p { print $NF; exit }'
}

netstat_available=0
if command -v netstat >/dev/null 2>&1; then
	if [ -n "$(used_lines)" ]; then
		netstat_available=1
	fi
fi

warn_port() {
	pid=$(port_owner "$1")
	name=""
	if [ -n "$pid" ] && command -v tasklist >/dev/null 2>&1; then
		name=$(tasklist /FI "PID eq $pid" /FO CSV /NH 2>/dev/null | head -1 | cut -d, -f1 | tr -d '"')
	elif [ -n "$pid" ] && command -v ps >/dev/null 2>&1; then
		name=$(ps -p "$pid" -o comm= 2>/dev/null)
	fi
	echo "[artex] 警告：端口 $1 已被占用${pid:+（PID $pid${name:+，$name}）}。" >&2
	echo "[artex]       artex 会绑定失败并以退出码 74 结束（74 = 不再重启）。" >&2
	echo "[artex]       换一个空闲端口，例如：" >&2
	echo "[artex]         ./start.sh -addr :$2 -proxy 127.0.0.1:$3" >&2
}

if [ "$netstat_available" -eq 1 ]; then
	if port_used "$addr_port"; then
		warn_port "$addr_port" 9399 9499
	fi
	if port_used "$proxy_port"; then
		warn_port "$proxy_port" 9499 9599
	fi
fi

RESTART_CODE=75
STARTUP_FAIL_CODE=74
MAX_DELAY=60

# 升级标记文件。必须与 Go 侧 selfupdate.Paths.Marker 一致：可执行文件所在目录 +
# 去掉扩展名后的名字 + ".upgrade.json"（Windows 上是 artex.exe → artex.upgrade.json，
# 后缀不参与）。脚本开头已经 cd 到了自身目录，而 BIN 是 ./artex，所以就是这里。
#
# 判断错了也不会出事，只是退化成旧行为：Go 侧解析标记用的是 EvalSymlinks 之后的
# 路径，若 ./artex 是符号链接，这里看不到标记 → 74 直接退出（与改动前一致），
# 不会误判成"有标记"而多跑几轮。
UPGRADE_MARKER=./artex.upgrade.json

# 存在升级标记时，74 允许额外重跑的次数。
#
# 为什么需要这个上限：正常路径下 Go 侧攒够 maxAttempts(3) 就会回滚并以 75 退出，
# 5 次足够覆盖「1 次起步 + 3 次累计 + 1 次余量」。上限存在的意义是兜住异常状态
# ——例如标记文件损坏（readMarker 报错后 Bootstrap 只告警、不碰标记），此时 Go 侧
# 永远不会回滚，无限重跑就又变回了本脚本要消灭的重启风暴。
UPGRADE_RETRY_LIMIT=5
upgrade_retries=0

child=0
stopping=0

# 转发停止信号给 artex 本体。
#
# Docker 下这是必需的：docker stop 只把 SIGTERM 发给 PID 1（也就是本脚本），
# 不会发给子进程。不转发的话 artex 收不到信号、做不了优雅关闭，10 秒后被 SIGKILL
# 硬杀，正在跑的任务直接断在半路。
forward() {
	stopping=1
	if [ "$child" -ne 0 ]; then
		kill -TERM "$child" 2>/dev/null || true
	fi
}
trap forward INT TERM

delay=1
while :; do
	"$BIN" "$@" &
	child=$!

	# 信号会打断 wait 并让它返回 >128。此时子进程其实还在做优雅关闭，
	# 必须再 wait 一次才能拿到它真正的退出码。
	wait "$child"
	code=$?
	if [ "$code" -gt 128 ]; then
		wait "$child"
		code=$?
	fi
	child=0

	if [ "$stopping" -eq 1 ]; then
		echo "[artex] 已停止"
		exit 0
	fi

	if [ ! -f "$UPGRADE_MARKER" ]; then
		upgrade_retries=0
	fi

	case "$code" in
		0)
			echo "[artex] 正常退出"
			exit 0
			;;
		"$RESTART_CODE")
			# 更新/回滚已就绪：重跑后 artex 会在启动时完成换装（见 selfupdate.Bootstrap）。
			echo "[artex] 请求重启（应用新版本）…"
			upgrade_retries=0
			delay=1
			;;
		"$STARTUP_FAIL_CODE")
			# 74 = 启动注定失败（端口占用/地址非法/存储打不开），重跑一般没有意义。
			#
			# 但有一类情况必须继续重跑：刚换装完还没确认（升级标记在盘上）时，
			# 自更新的自动回滚**依赖守护脚本反复拉起新版**来累计尝试次数
			# （selfupdate.confirmOrRollback：Attempts > maxAttempts(3) 才 rollback）。
			# 如果这里直接退出，一个「换装后根本起不来」的坏版本只会让计数停在 1，
			# 回滚永远不触发，坏二进制 + 标记被永久留在磁盘上——而「新版起不来」正是
			# 回滚最该起作用的场景（换装前的 smokeTest 只验证能 exec，测不出端口/DB
			# 问题）。所以有标记时按崩溃路径继续拉起，让计数涨到能触发回滚；回滚成功
			# 的进程会以 75 退出走上面的分支换回旧版。
			if [ -f "$UPGRADE_MARKER" ] && [ "$upgrade_retries" -lt "$UPGRADE_RETRY_LIMIT" ]; then
				upgrade_retries=$((upgrade_retries + 1))
				echo "[artex] 新版本启动失败 (code=$code)，第 ${upgrade_retries}/${UPGRADE_RETRY_LIMIT} 次重试以累计回滚计数…" >&2
				sleep "$delay"
				delay=$((delay * 2))
				[ "$delay" -gt "$MAX_DELAY" ] && delay=$MAX_DELAY
				continue
			fi
			echo "[artex] 启动失败 (code=$code)，不再重启。请检查监听端口是否被占用、数据库配置是否正确。" >&2
			if [ -f "$UPGRADE_MARKER" ]; then
				echo "[artex] 注意：升级标记 $UPGRADE_MARKER 仍在，重试 ${UPGRADE_RETRY_LIMIT} 次后仍未回滚（标记可能损坏）。旧版本在 artex.old，可人工换回。" >&2
			fi
			exit "$code"
			;;
		*)
			echo "[artex] 异常退出 (code=$code)，${delay}s 后重启" >&2
			sleep "$delay"
			delay=$((delay * 2))
			[ "$delay" -gt "$MAX_DELAY" ] && delay=$MAX_DELAY
			;;
	esac
done
