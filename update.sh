#!/usr/bin/env bash
# ARTEX 更新脚本：① Docker 从源码重新构建  ② 本地编译更新（重建二进制）
# 与 install.sh 对应：install 负责首次落地，update 负责升级到新版本。
# DB 迁移无需手动执行——artex 每次启动都会幂等重跑 schema.sql（含 ADD COLUMN/CREATE
# INDEX IF NOT EXISTS），所以“重启即迁移”。数据（pgdata 卷、./data、./skills）不受影响。
set -euo pipefail
cd "$(cd "$(dirname "$0")" && pwd)"

info(){ printf '\033[36m[*]\033[0m %s\n' "$*"; }
ok(){   printf '\033[32m[+]\033[0m %s\n' "$*"; }
warn(){ printf '\033[33m[!]\033[0m %s\n' "$*"; }
die(){  printf '\033[31m[x]\033[0m %s\n' "$*" >&2; exit 1; }
ask(){  local p="$1" d="${2:-}" a; read -rp "$p${d:+ [$d]}: " a; echo "${a:-$d}"; }

# fix(M-11/ocr 14): 与 install.sh 同一段说明，见那里的长注释。本文件里问题更突出：
# update_local 之前先 sync_repo（git pull）把代码拉到新版，而 server/webui/dist 在
# .gitignore 里、git pull 不会更新它 —— 于是升级后拿到的是「旧前端 + 新后端」。
reuse_stale_frontend_notice(){
  if [ "${ARTEX_REQUIRE_FRESH_FRONTEND:-}" = "1" ]; then
    die "server/webui/dist 已存在但未检测到 npm：复用它可能得到「旧前端 + 新后端」，运行期会出现接口 404 / 字段缺失。ARTEX_REQUIRE_FRESH_FRONTEND=1 时拒绝继续。请装好 Node.js/npm 后执行 ./build.sh 重新导出前端；若接受该风险，去掉这个变量再跑。"
  fi
  if [ "${ARTEX_ALLOW_STALE_FRONTEND:-}" = "1" ]; then
    info "ARTEX_ALLOW_STALE_FRONTEND=1：已显式接受「复用可能过期的 server/webui/dist」"
    return 0
  fi
  warn "注意：即将复用已存在的 server/webui/dist，它可能落后于本次后端代码（尤其刚 git pull 过）。"
  warn "  · 原因：server/webui/dist 被 .gitignore 忽略，git pull 与源码更新都不会重建它；"
  warn "  · 后果：本次后端接口/字段若有改动，旧前端调用会在运行期 404 或字段缺失，编译期无提示；"
  warn "  · 建议：装好 Node.js/npm 后执行 ./build.sh，会重新导出前端并同步 dist；"
  warn "  · 若这就是你要的（明确接受上述后果）：设 ARTEX_ALLOW_STALE_FRONTEND=1 可减少提示；"
  warn "  · 若要求前端必须是新的：设 ARTEX_REQUIRE_FRESH_FRONTEND=1，本脚本会直接中止。"
  return 0
}

DOCKER_CMD=(docker)

# ── 可选：同步仓库到最新代码（compose/脚本/本地编译源码都靠它更新）───────
sync_repo(){
  [ -d .git ] && command -v git >/dev/null 2>&1 || { warn "非 git 工作副本，跳过 git pull"; return; }
  [ "$(ask '拉取最新代码 (git pull --ff-only)? (y/n)' y)" = y ] || return
  if ! git pull --ff-only; then
    warn "git pull 未能快进（本地有改动或分支分叉）——请手动处理后重试，本次沿用当前代码"
  fi
}

# ── ① Docker 更新 ───────────────────────────────
update_docker(){
  command -v docker >/dev/null 2>&1 && docker compose version >/dev/null 2>&1 \
    || die "未检测到 docker / docker compose，请先用 ./install.sh 安装部署"
  if ! docker info >/dev/null 2>&1; then
    if command -v sudo >/dev/null 2>&1 && sudo -n docker info >/dev/null 2>&1; then
      DOCKER_CMD=(sudo -n docker)
      warn "当前账号不能直接访问 Docker，改用免密 sudo 执行 Docker 命令"
    else
      die "无法访问 Docker daemon。请为当前用户配置 Docker 权限。"
    fi
  fi
  [ -f .env ] || die "未找到 .env，请先运行 ./install.sh 完成首次部署"

  # 已不再依赖上游镜像；升级时先同步仓库，再用本地源码重建。
  # 只重建 artex 镜像，PostgreSQL 与持久化数据均保持不变。
  info "从当前源码重新构建 ARTEX 镜像…"
  "${DOCKER_CMD[@]}" compose build artex
  info "重建并启动（artex 重启时自动迁移 schema）…"
  "${DOCKER_CMD[@]}" compose up -d artex
  ok "更新完成 → http://localhost:8787"
  info "查看日志：docker compose logs -f artex"
  info "清理旧镜像（可选）：docker image prune -f"
}

# ── ② 本地编译更新 ──────────────────────────────
update_local(){
  command -v go >/dev/null 2>&1 || die "未检测到 Go（>=1.26）：https://go.dev/dl/"
  [ -f config.json ] || warn "未找到 config.json——若首次部署请改用 ./install.sh"
  ok "Go: $(go version)"

  if command -v npm >/dev/null 2>&1; then
    info "重建前端静态产物…"
    ( cd web && npm ci && npm run build:static )
    # fix: 同 install.sh / build.sh：校验静态导出真的产出 index.html，避免把
    # 半成品同步进 server/webui/dist 后编出一个全站 404 的二进制。
    [ -f web/out/index.html ] || die "静态导出产物缺失：web/out/index.html（build:static 需 NEXT_EXPORT=1）"
    rm -rf server/webui/dist && cp -r web/out server/webui/dist
    info "重新编译内嵌单二进制…"
    CGO_ENABLED=0 go build -tags embedui -trimpath -o artex ./cmd/artex
  else
    # fix: 同 install.sh。无 npm 时不能拿 -tags embedui 去撞
    # "pattern all:webui/dist: no matching files found"（dist 是 .gitignore 的产物），
    # 也不能内嵌缺少 index.html 的半成品 dist（那是全站 404 的白屏二进制）。
    if [ -f server/webui/dist/index.html ]; then
      warn "未检测到 npm：复用已存在的 server/webui/dist，编译内嵌单二进制"
      reuse_stale_frontend_notice
      CGO_ENABLED=0 go build -tags embedui -trimpath -o artex ./cmd/artex \
        || die "内嵌前端编译失败。若上面报的是 pattern all:webui/dist: no matching files found，说明 server/webui/dist 没准备好（该目录被 .gitignore 忽略，干净 clone 中不存在）：请先执行 ./build.sh。"
    else
      # fix(F86): 同 install.sh。裸「[ -d ... ] && warn ...」在当前语句位置不会触发 set -e
      # （后面还有 warn 与 go build，-e 只对 AND-OR 列表的最后一个命令生效），改成显式 if
      # 是为了不再依赖这个位置巧合。
      if [ -d server/webui/dist ]; then
        warn "server/webui/dist 缺少 index.html（半成品导出）：已跳过内嵌，否则会得到全站 404 的白屏二进制"
      fi
      warn "未检测到 npm：将编译**不内嵌前端**的后端（前端需另跑 npm run dev）"
      warn "需要内嵌前端的单二进制，请先装好 Node.js/npm 并执行：./build.sh"
      CGO_ENABLED=0 go build -o artex ./cmd/artex
    fi
  fi
  ok "编译完成 → ./artex"
  warn "请重启正在运行的 artex 进程以生效（重启时会自动迁移 schema）"
}

echo "=============================="
echo "  ARTEX 更新"
echo "  1) Docker 更新（本地源码构建）"
echo "  2) 本地更新（go 重新编译）"
echo "=============================="
case "$(ask '选择' 1)" in
  1) sync_repo; update_docker ;;
  2) sync_repo; update_local ;;
  *) die "无效选择" ;;
esac
