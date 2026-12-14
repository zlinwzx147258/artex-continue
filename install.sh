#!/usr/bin/env bash
# ARTEX 安装脚本：① 从本仓库源码构建 Docker 镜像  ② 本地编译运行
set -euo pipefail
cd "$(cd "$(dirname "$0")" && pwd)"

info(){ printf '\033[36m[*]\033[0m %s\n' "$*"; }
ok(){   printf '\033[32m[+]\033[0m %s\n' "$*"; }
warn(){ printf '\033[33m[!]\033[0m %s\n' "$*"; }
die(){  printf '\033[31m[x]\033[0m %s\n' "$*" >&2; exit 1; }
ask(){  local p="$1" d="${2:-}" a; read -rp "$p${d:+ [$d]}: " a; echo "${a:-$d}"; }

# fix(M-11/ocr 14): 无 npm 时复用 server/webui/dist 等于「用一块**可能与本次后端不匹配**
# 的前端」。该目录在 .gitignore 里，git pull / 源码更新都不会动它（update.sh 的 sync_repo
# 恰好先把代码拉到新版），而 server/*.go 与 web/src/lib/types.ts 的接口/字段改动都不会
# 有编译期反应 —— 运行期才表现为 404 / 字段缺失。原实现只打一句听起来成功的提示。
#
# 取向（协调者确认）：**默认继续 + 醒目警告**，不让默认行为变成「拒绝」——那会废掉
# 「无 npm 也想跑后端」这条本来就合法的路径（也就是 install.sh 里那三条分支要保护的东西）。
#   ARTEX_REQUIRE_FRESH_FRONTEND=1 → 拒绝继续（要求前端必须是新的）
#   ARTEX_ALLOW_STALE_FRONTEND=1   → 用户已明确接受后果，只留一行提示
reuse_stale_frontend_notice(){
  if [ "${ARTEX_REQUIRE_FRESH_FRONTEND:-}" = "1" ]; then
    die "server/webui/dist 已存在但未检测到 npm：复用它可能得到「旧前端 + 新后端」，运行期会出现接口 404 / 字段缺失。ARTEX_REQUIRE_FRESH_FRONTEND=1 时拒绝继续。请装好 Node.js/npm 后执行 ./build.sh 重新导出前端；若接受该风险，去掉这个变量再跑。"
  fi
  if [ "${ARTEX_ALLOW_STALE_FRONTEND:-}" = "1" ]; then
    info "ARTEX_ALLOW_STALE_FRONTEND=1：已显式接受「复用可能过期的 server/webui/dist」"
    return 0
  fi
  warn "注意：即将复用已存在的 server/webui/dist，它可能落后于本次后端代码。"
  warn "  · 原因：server/webui/dist 被 .gitignore 忽略，git pull 与源码更新都不会重建它；"
  warn "  · 后果：本次后端接口/字段若有改动，旧前端调用会在运行期 404 或字段缺失，编译期无提示；"
  warn "  · 建议：装好 Node.js/npm 后执行 ./build.sh，会重新导出前端并同步 dist；"
  warn "  · 若这就是你要的（明确接受上述后果）：设 ARTEX_ALLOW_STALE_FRONTEND=1 可减少提示；"
  warn "  · 若要求前端必须是新的：设 ARTEX_REQUIRE_FRESH_FRONTEND=1，本脚本会直接中止。"
  return 0
}
rand(){ head -c 18 /dev/urandom | base64 | tr -dc 'A-Za-z0-9' | head -c 24; }

SELECTED_DEFAULT_MODE=""
select_default_mode(){
  local raw="${ARTEX_DEFAULT_MODE:-}"
  if [ -n "$raw" ]; then
    local norm
    norm="$(printf '%s' "$raw" | tr '[:upper:]' '[:lower:]' | tr -d '[:space:]')"
    case "$norm" in
      general|security)
        SELECTED_DEFAULT_MODE="$norm"
        info "使用环境变量 ARTEX_DEFAULT_MODE=${SELECTED_DEFAULT_MODE}"
        return 0 ;;
      *)
        warn "忽略无效的环境变量 ARTEX_DEFAULT_MODE=${raw}（仅支持 general / security）" ;;
    esac
  fi

  if [ ! -t 0 ]; then
    SELECTED_DEFAULT_MODE="security"
    info "非交互终端：默认工作模式设为 security（可通过环境变量 ARTEX_DEFAULT_MODE=general|security 预设）"
    return 0
  fi

  echo ""
  echo "请选择初始默认工作模式："
  echo "  1) 通用工作模式 (general — 24h 自主研发 / 深度调研 / 数据分析 / 交付物)"
  echo "  2) 安全渗透模式 (security — 沿用原版默认网安提示词与渗透工作流)"
  echo "  提示：两种模式及完整默认提示词均已内置，安装后随时可在 /setup 或侧栏一键切换。"
  while true; do
    local choice norm
    choice="$(ask '选择初始模式 (1=general, 2=security)' 2)"
    norm="$(printf '%s' "$choice" | tr '[:upper:]' '[:lower:]' | tr -d '[:space:]')"
    case "$norm" in
      1|general|g)
        SELECTED_DEFAULT_MODE="general"
        ok "已选择初始默认模式：general（通用工作模式）"
        return 0 ;;
      2|security|s|"")
        SELECTED_DEFAULT_MODE="security"
        ok "已选择初始默认模式：security（安全渗透模式 · 沿用原版默认网安提示词）"
        return 0 ;;
      *)
        warn "无效输入：${choice}，请输入 1（general）或 2（security）" ;;
    esac
  done
}

DOCKER_CMD=(docker)
select_docker_command(){
  if docker info >/dev/null 2>&1; then
    DOCKER_CMD=(docker)
  elif command -v sudo >/dev/null 2>&1 && sudo -n docker info >/dev/null 2>&1; then
    DOCKER_CMD=(sudo -n docker)
    warn "当前账号不能直接访问 Docker，改用免密 sudo 执行 Docker 命令"
  else
    die "无法访问 Docker daemon。请启动 Docker，并为当前用户配置 docker 组权限或免密 sudo docker。"
  fi
}

# ── docker 环境检测 / 自动安装 ───────────────────
ensure_docker(){
  if command -v docker >/dev/null 2>&1 && docker compose version >/dev/null 2>&1; then
    select_docker_command
    ok "已检测到 docker 与 docker compose"; return
  fi
  warn "未检测到 docker / docker compose"
  case "$(uname -s)" in
    Linux)
      if [ "$(ask '自动安装 Docker? (y/n)' y)" = y ]; then
        curl -fsSL https://get.docker.com | sh
        sudo usermod -aG docker "$USER" || true
        select_docker_command
        ok "Docker 安装完成（用户组变更需重新登录后免 sudo）"
      else
        die "请自行安装 docker 后重试"
      fi ;;
    Darwin) die "macOS 请安装 Docker Desktop：https://www.docker.com/products/docker-desktop/" ;;
    *)      die "请自行安装 docker 后重试" ;;
  esac
}

# ── ① 从源码构建 Docker 镜像 ────────────────────
install_docker(){
  ensure_docker
  if [ ! -f .env ]; then
    cp .env.example .env || die "缺少 .env.example，无法生成 Docker 配置"
    local pw key
    pw="$(ask 'Postgres 密码（回车随机生成）' "$(rand)")"
    key="$(ask 'ANTHROPIC_API_KEY（可留空，后续在 UI 配）' '')"
    select_default_mode
    sed -i.bak "s|^POSTGRES_PASSWORD=.*|POSTGRES_PASSWORD=${pw}|" .env
    sed -i.bak "s|^ANTHROPIC_API_KEY=.*|ANTHROPIC_API_KEY=${key}|" .env
    if grep -q '^ARTEX_DEFAULT_MODE=' .env; then
      sed -i.bak "s|^ARTEX_DEFAULT_MODE=.*|ARTEX_DEFAULT_MODE=${SELECTED_DEFAULT_MODE}|" .env
    else
      printf '\nARTEX_DEFAULT_MODE=%s\n' "${SELECTED_DEFAULT_MODE}" >> .env
    fi
    rm -f .env.bak
    ok "已生成 .env（POSTGRES_PASSWORD 已设置，默认模式=${SELECTED_DEFAULT_MODE}）"
  else
    info "沿用已存在的 .env"
  fi
  # 原作者的 Docker Hub 镜像已下架。从当前源码构建，避免依赖上游镜像。
  # Dockerfile.source 在构建容器内完成 npm/Go 编译，宿主机无需安装 Node/Go。
  info "从当前源码构建 ARTEX Docker 镜像（首次构建需要下载构建依赖和 Playwright）…"
  "${DOCKER_CMD[@]}" compose build artex
  info "启动 ARTEX 和 PostgreSQL…"
  "${DOCKER_CMD[@]}" compose up -d
  ok "启动完成 → http://localhost:8787"
  info "查看日志：docker compose logs -f artex"
}

# ── ② 本地编译运行 ──────────────────────────────
install_local(){
  echo "数据库安装方式："
  echo "  1) 连接已有 PostgreSQL"
  echo "  2) 用 Docker 起一个 PostgreSQL（需要 docker）"
  case "$(ask '选择' 1)" in
    2)
      ensure_docker
      local pw; pw="$(ask 'Postgres 密码（回车随机）' "$(rand)")"
      "${DOCKER_CMD[@]}" run -d --name artex-pg -p 5432:5432 \
        -e POSTGRES_USER=artex -e POSTGRES_PASSWORD="$pw" -e POSTGRES_DB=artex \
        -v artex-pg:/var/lib/postgresql/data postgres:16-alpine
      DB_HOST=127.0.0.1 DB_PORT=5432 DB_USER=artex DB_PASS="$pw" DB_NAME=artex DB_SSL=disable ;;
    *)
      DB_HOST="$(ask '数据库地址' 127.0.0.1)"
      DB_PORT="$(ask '端口' 5432)"
      DB_USER="$(ask '账号' artex)"
      DB_PASS="$(ask '密码' '')"
      DB_NAME="$(ask '数据库名' artex)"
      DB_SSL="$(ask 'sslmode (disable/require)' disable)" ;;
  esac

  select_default_mode

  # 生成 config.json
  cat > config.json <<JSON
{
  "database": {
    "host": "${DB_HOST}",
    "port": ${DB_PORT},
    "user": "${DB_USER}",
    "password": "${DB_PASS}",
    "dbname": "${DB_NAME}",
    "sslmode": "${DB_SSL}"
  },
  "default_task_mode": "${SELECTED_DEFAULT_MODE}"
}
JSON
  ok "已生成 config.json（初始默认模式：${SELECTED_DEFAULT_MODE}）"

  # go 环境检查
  command -v go >/dev/null 2>&1 || die "未检测到 Go，请先安装 Go（>=1.26）：https://go.dev/dl/"
  ok "Go: $(go version)"

  # 内嵌前端需要 node 出静态产物
  if command -v npm >/dev/null 2>&1; then
    info "构建前端静态产物…"
    ( cd web && npm ci && npm run build:static )
    # fix: 与 build.sh 同一道校验。静态导出必须真的产出 web/out/index.html，
    # 否则下面 cp 进去的是半成品：go:embed 要么直接编不过，要么编出一个每个
    # 路由都 404 白屏、日志里毫无线索的二进制。
    [ -f web/out/index.html ] || die "静态导出产物缺失：web/out/index.html（build:static 需 NEXT_EXPORT=1）"
    rm -rf server/webui/dist && cp -r web/out server/webui/dist
    info "编译内嵌单二进制…"
    CGO_ENABLED=0 go build -tags embedui -trimpath -o artex ./cmd/artex
  else
    # fix: 无 npm 时上面的静态导出整段被跳过。若此时仍强行 -tags embedui，go build 会抛
    # "pattern all:webui/dist: no matching files found"——server/webui/dist 是 .gitignore
    # 的构建产物，干净 clone 里根本不存在。三条分支都不会产出白屏二进制，也不阻断
    # 原本可用的「只编后端」路径。
    if [ -f server/webui/dist/index.html ]; then
      warn "未检测到 npm：复用已存在的 server/webui/dist，编译内嵌单二进制"
      reuse_stale_frontend_notice
      CGO_ENABLED=0 go build -tags embedui -trimpath -o artex ./cmd/artex \
        || die "内嵌前端编译失败。若上面报的是 pattern all:webui/dist: no matching files found，说明 server/webui/dist 没准备好（该目录被 .gitignore 忽略，干净 clone 中不存在）：请先执行 ./build.sh。"
    else
      # fix(F86): 这里原本是裸「[ -d ... ] && warn ...」。实测在本位置并不会因 set -e 中断
      # ——该复合命令后面还有 warn 与 go build，POSIX 的 -e 只对「AND-OR 列表的最后一个
      # 命令」生效。改成显式 if 是为了消掉这层隐式依赖：一旦以后有人把它挪到分支末尾、
      # 或删掉后面两条 warn，它就会变成真实的中断点（退出码 1、无任何提示）。
      if [ -d server/webui/dist ]; then
        warn "server/webui/dist 缺少 index.html（半成品导出）：已跳过内嵌，否则会得到全站 404 的白屏二进制"
      fi
      warn "未检测到 npm：将编译**不内嵌前端**的后端（前端需另跑 npm run dev）"
      warn "需要内嵌前端的单二进制，请先装好 Node.js/npm 并执行：./build.sh"
      CGO_ENABLED=0 go build -o artex ./cmd/artex
    fi
  fi
  ok "编译完成 → ./artex"

  info "启动…（Ctrl-C 退出）"
  ./artex
}

echo "=============================="
echo "  ARTEX 安装"
echo "  1) Docker 安装（本地源码构建）"
echo "  2) 本地运行（go 编译）"
echo "=============================="
case "$(ask '选择' 1)" in
  1) install_docker ;;
  2) install_local ;;
  *) die "无效选择" ;;
esac
