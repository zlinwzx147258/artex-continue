#!/usr/bin/env bash
# ARTEX cross-platform release builder.
#
# The default mode builds one target and embeds the already-exported frontend.
# `./build.sh --release` builds and packages all supported desktop/server targets.
#
# Environment variables:
#   ARTEX_TARGET_OS=linux             One target OS in single-target mode.
#   ARTEX_TARGET_ARCH=amd64           One target arch in single-target mode.
#   ARTEX_TARGETS=linux/amd64,...     Comma-separated targets for multi-target mode.
#   ARTEX_BUILD_VERSION=v0.3.3        Version embedded in the binary and archive name.
#   ARTEX_OUTPUT=/path/to/artex       Explicit binary path in single-target mode.
#   ARTEX_OUTPUT_DIR=dist             Directory for default binary paths.
#   ARTEX_PACKAGE=1                   Create a zip archive for each target.
#   ARTEX_PACKAGE_DIR=dist            Directory for release archives.
#   ARTEX_COMPRESS=off                UPX mode: off, auto, or required.
#   ARTEX_UPX_ARGS="--best --lzma"    Arguments passed to UPX.
#   ARTEX_SKIP_FRONTEND=1             Reuse server/webui/dist (for CI artifact builds).
#   ARTEX_SKIP_NPM_CI=1               Skip npm ci while rebuilding the frontend.
#                                     The deps must already be COMPLETE; this is
#                                     now verified by a gate (R118).
#   ARTEX_NPM_CI_RUN_SCRIPTS=1        Run npm lifecycle scripts during npm ci.
#                                     Default is --ignore-scripts (see R118 note
#                                     at the npm ci call site).
#   ARTEX_ALLOW_INCOMPLETE_DEPS=1     Downgrade the dependency gate to a warning.
#   ARTEX_GOSUMDB=sum.golang.org      Go checksum database.
#   ARTEX_FRESHNESS_SLACK_SEC=2       Tolerance (seconds) for the frontend freshness gate.
#   ARTEX_ALLOW_STALE_FRONTEND=1      Deliberately embed a stale frontend (loud warning).
#   ARTEX_ARTIFACT_SHA256=<hex>       Pin the embedded frontend tree hash (CI reuse).
#   ARTEX_FRESHNESS_CHECK_ONLY=1      Run only the freshness gate, then exit.
set -euo pipefail

cd "$(cd "$(dirname "$0")" && pwd)"

info() { printf '\033[36m[*]\033[0m %s\n' "$*"; }
ok() { printf '\033[32m[+]\033[0m %s\n' "$*"; }
warn() { printf '\033[33m[!]\033[0m %s\n' "$*" >&2; }
die() { printf '\033[31m[x]\033[0m %s\n' "$*" >&2; exit 1; }

# ---------- frontend freshness gate (F166) ---------------------------------
# 缺陷 #1 的结构性根因：build.sh 从不检查「产物是否比前端源码新」。ARTEX_SKIP_FRONTEND=1
# 只校验 server/webui/dist/index.html **存在**（见下方紧邻的那段注释），于是会放行
# 「index.html 在、内容却是几小时前的旧导出」——曾导致已修复的前端改动被旧产物挡在线下（R110 缺陷 #1）。
#
# 判据与证据强度（按优先级）：
#   1. mtime：权威产物最新文件的 mtime 必须不早于最新前端源码的 mtime。
#      ⚠ 权威产物是 **web/out**（next build 直接写的那份，mtime 才是构建时刻），
#      **不能**拿 server/webui/dist 的 mtime 当唯一证据：`cp -r` 与解压都会把时间戳
#      刷成"复制/解压时刻"（F166 实测：cp -r 不保留 mtime，cp -a 才保留；本机无 rsync，
#      所以 build.sh 走的就是 rm -rf + cp -R 这条路径）⇒「dist 看起来很新」不是证据。
#   2. 双副本逐字节一致：web/out 与 server/webui/dist 同时存在时必须 diff 为空（缺陷 #6）。
#   3. 显式钉住：给出 ARTEX_ARTIFACT_SHA256=<hex> 时校验内嵌产物树的聚合 sha256。
#      这条与 mtime 无关，是 CI 复用产物时**唯一可靠**的证据。
# 判为陈陈旧即 die（fail-loud，与 build.sh 既有风格一致）；只有显式
# ARTEX_ALLOW_STALE_FRONTEND=1 才降级为告警放行。
FRONTEND_SRC_PATHS="web/src web/public web/scripts web/package.json web/package-lock.json web/next.config.mjs web/postcss.config.mjs web/tsconfig.json web/tsconfig.scripts.json"
FRONTEND_SLACK_SEC="${ARTEX_FRESHNESS_SLACK_SEC:-2}"

# 文件（或 stdin，无参数时）的 sha256。找不到工具就返回非 0，由调用方降级。
sha256_of() {
  if command -v sha256sum >/dev/null 2>&1; then sha256sum "$@" | cut -d' ' -f1
  elif command -v shasum >/dev/null 2>&1; then shasum -a 256 "$@" | cut -d' ' -f1
  else return 1; fi
}

file_mtime() {
  if stat -c '%Y' "$1" >/dev/null 2>&1; then stat -c '%Y' "$1"; else stat -f '%m' "$1"; fi
}

# 一组路径下最新的文件 mtime（epoch 秒）；一个文件都没有时输出 0。
newest_mtime_under() {
  if find --version 2>/dev/null | grep -qi gnu; then
    # GNU find：一次 -printf 比逐个 stat 快得多（web/src 有 200+ 文件）。
    # head -1 会提前关管道，sort 收到 SIGPIPE 在 pipefail 下是 141，故吞掉。
    local raw newest
    raw="$(find "$@" -type f -printf '%T@\n' 2>/dev/null | sort -rn | head -1 || true)"
    newest="${raw%%.*}"
    case "$newest" in
      ''|*[!0-9]*) newest=0 ;;
    esac
    printf '%s\n' "$newest"
    return 0
  fi
  # BSD/macOS find 没有 -printf：退回逐个 stat（只在小文件树上用）。
  local newest=0 m p
  while IFS= read -r p; do
    m="$(file_mtime "$p" 2>/dev/null || printf '0')"
    case "$m" in ''|*[!0-9]*) m=0 ;; esac
    if [ "$m" -gt "$newest" ]; then newest="$m"; fi
  done < <(find "$@" -type f 2>/dev/null || true)
  printf '%s\n' "$newest"
}

# 产物树的聚合 sha256：对「文件内容 sha256 + 相对路径」按路径排序后整体再哈希。
# 只在同一套排序规则下可比，用于 ARTEX_ARTIFACT_SHA256 跨机器钉住 CI 产物。
frontend_tree_sha256() {
  (
    cd "$1" || exit 1
    find . -type f 2>/dev/null | LC_ALL=C sort | while IFS= read -r f; do
      printf '%s  %s\n' "$(sha256_of "$f" || printf 'unhashable')" "${f#./}"
    done
  ) | sha256_of || true
}

human_time() {
  date -d "@$1" '+%Y-%m-%d %H:%M:%S' 2>/dev/null || printf '%s' "$1"
}

frontend_freshness_gate() {
  local src_newest art_dir art_label art_newest verdict dist_hash copy_mismatch
  copy_mismatch=0
  src_newest="$(newest_mtime_under $FRONTEND_SRC_PATHS)"
  if [ "$src_newest" = "0" ]; then
    die "新鲜度闸门：$FRONTEND_SRC_PATHS 下找不到任何前端源码文件（路径变了？），无法判定产物是否陈旧。"
  fi

  if [ -f web/out/index.html ]; then
    art_dir="web/out"
    art_label="web/out"
  elif [ -f server/webui/dist/index.html ]; then
    art_dir="server/webui/dist"
    art_label="server/webui/dist"
    warn "新鲜度闸门：没有 web/out，只能用 server/webui/dist 的 mtime 作**弱**证据（cp -r/解压会刷新 mtime）。"
  else
    die "新鲜度闸门：web/out/index.html 与 server/webui/dist/index.html 都不存在，没有可内嵌的前端产物。"
  fi
  art_newest="$(newest_mtime_under "$art_dir")"

  info "新鲜度闸门：源码最新 $(human_time "$src_newest") / 产物最新($art_label) $(human_time "$art_newest")，容差 ${FRONTEND_SLACK_SEC}s"

  verdict="fresh"
  if [ "$((art_newest + FRONTEND_SLACK_SEC))" -lt "$src_newest" ]; then
    verdict="stale"
    warn "前端产物陈旧：$art_label 早于最新源码 —— 内嵌它会让前端修复静默不上线（缺陷 #1）。"
  else
    ok "前端产物不早于源码（$art_label）"
  fi

  # 双副本一致（缺陷 #6）
  if [ -d web/out ] && [ -d server/webui/dist ]; then
    if diff -r -q web/out server/webui/dist >/dev/null 2>&1; then
      ok "web/out 与 server/webui/dist 逐字节相同"
    else
      verdict="stale"
      copy_mismatch=1
      warn "web/out 与 server/webui/dist 不一致 —— 内嵌的是 dist，与刚构建的产物不是同一份（缺陷 #6）。"
      diff -r -q web/out server/webui/dist 2>&1 | head -5 >&2 || true
    fi
  fi

  # 聚合 hash：报告出来供 CI 用 ARTEX_ARTIFACT_SHA256 钉住；给了就校验。
  if [ -d server/webui/dist ]; then
    dist_hash="$(frontend_tree_sha256 server/webui/dist)"
    if [ -n "$dist_hash" ]; then
      info "内嵌前端产物树 sha256 = $dist_hash"
      if [ -n "${ARTEX_ARTIFACT_SHA256:-}" ]; then
        if [ "$ARTEX_ARTIFACT_SHA256" = "$dist_hash" ]; then
          ok "ARTEX_ARTIFACT_SHA256 与内嵌产物树一致"
          if [ "$copy_mismatch" = "0" ]; then
            verdict="fresh"
          fi
        else
          verdict="stale"
          warn "ARTEX_ARTIFACT_SHA256 不匹配：期望 ${ARTEX_ARTIFACT_SHA256}，实际 ${dist_hash}。"
        fi
      fi
    fi
  fi

  if [ "$verdict" = "fresh" ]; then return 0; fi
  if [ "${ARTEX_ALLOW_STALE_FRONTEND:-0}" = "1" ]; then
    warn "ARTEX_ALLOW_STALE_FRONTEND=1：放行陈旧前端产物 —— 这个二进制的前端【不是】当前源码编出来的，只在明确知情时使用。"
    return 0
  fi
  die "前端产物新鲜度闸门未通过（见上）。请跑完整 ./build.sh 重建前端；CI 复用产物请用 ARTEX_ARTIFACT_SHA256=<hex> 钉住它的哈希（或显式 ARTEX_ALLOW_STALE_FRONTEND=1）。"
}

# ---------- frontend dependency completeness gate (R118) --------------------
# 缺陷 #8（R118 实测定位）：ARTEX_SKIP_NPM_CI=1 的语义是「CI 里依赖已装好，跳过安装」，
# 但它**只跳过安装、不校验依赖是否真的完整**。一次被中断/半成品的 npm ci 仍会留下一个
# 看着存在的 web/node_modules，于是失败点被推迟到很久之后：R118 第九批升级实测是
# `Cannot find module '.../next/dist/bin/next'`（next 目录只有 745K 的残缺解包），
# 报错离真正的原因（依赖不完整）很远，排查要重来一整轮构建。
# ⇒ 既然要「信任已有的 node_modules」，就先证明它值得信任。
# 判据是「声明即存在」：package.json 里每一个 dependencies/devDependencies 名字都必须有
# 对应的 node_modules/<name>/package.json。这是 56 次 stat（不遍历目录，远离 web/node_modules
# 的体积），再补几个「被截断的解包最先丢」的关键入口做定点检查（next 的 CLI 入口、
# react/react-dom、postcss/tailwind 链——它们任一缺失都会让 build-static.mjs 直接崩）。
# 与新鲜度闸门同风格：fail-loud，只有显式 ARTEX_ALLOW_INCOMPLETE_DEPS=1 才降级为告警。
FRONTEND_DEPS_CRITICAL="next/dist/bin/next next/package.json react/package.json react-dom/package.json postcss/package.json tailwindcss/package.json @tailwindcss/postcss/package.json typescript/package.json"

frontend_deps_gate() {
  local nm="web/node_modules" missing="" crit_missing="" name f detail=""
  [ -d "$nm" ] || die "依赖完整性闸门：$nm 不存在。ARTEX_SKIP_NPM_CI=1 的前提是依赖已装好，请先在 web/ 跑一次 npm ci，或 unset ARTEX_SKIP_NPM_CI 让 build.sh 自己装。"

  # 声明的依赖逐个 stat。用 node 解析 package.json（前端分支本来就要求 node），
  # node 不可用时退回纯 shell 解析，避免闸门本身成为新的失败点。
  if command -v node >/dev/null 2>&1; then
    missing="$(node -e '
      const fs=require("fs");
      const p=JSON.parse(fs.readFileSync("web/package.json","utf8"));
      const names=[...Object.keys(p.dependencies||{}),...Object.keys(p.devDependencies||{})];
      const miss=names.filter(n=>{try{return !fs.statSync("web/node_modules/"+n+"/package.json").isFile()}catch{return true}});
      process.stdout.write(miss.join(" "));
    ' 2>/dev/null || true)"
  else
    warn "依赖完整性闸门：PATH 里没有 node，改用 grep 粗查 package.json 的依赖名（可能漏掉嵌套/别名）。"
    missing="$(grep -oE '"[^"]+": *"[^"]+"' web/package.json | sed -n 's/^"\([^"]*\)".*/\1/p' | \
      while IFS= read -r name; do
        case "$name" in
          name|version|private|scripts|dependencies|devDependencies|lint-staged) continue ;;
        esac
        [ -f "$nm/$name/package.json" ] || printf '%s ' "$name"
      done)"
  fi

  for f in $FRONTEND_DEPS_CRITICAL; do
    if [ ! -s "$nm/$f" ]; then crit_missing="$crit_missing $f"; fi
  done

  # npm 自己的「这次装了多少」账本：它能识别出「目录在、安装没跑完」。
  [ -f "$nm/.package-lock.json" ] || detail="缺少 $nm/.package-lock.json（npm 的安装账本，半成品安装不会留下它）"

  if [ -n "$missing" ] || [ -n "$crit_missing" ] || [ -n "$detail" ]; then
    warn "依赖完整性闸门未通过 —— ARTEX_SKIP_NPM_CI=1 复用的 node_modules 不完整："
    [ -n "$missing" ] && warn "  声明的依赖缺 $(( $(printf '%s' "$missing" | wc -w) )) 个：$(printf '%s' "$missing" | cut -c1-200)"
    [ -n "$crit_missing" ] && warn "  关键入口缺失/为空：$crit_missing"
    [ -n "$detail" ] && warn "  $detail"
    if [ "${ARTEX_ALLOW_INCOMPLETE_DEPS:-0}" = "1" ]; then
      warn "ARTEX_ALLOW_INCOMPLETE_DEPS=1：放行不完整的依赖树 —— 构建大概率会在 next 入口处失败，仅在明确知情时使用。"
      return 0
    fi
    die "依赖完整性闸门未通过（见上）。修法：cd web && npm ci（或 npm ci --ignore-scripts，见下方说明）重建依赖；不要在依赖不完整时用 ARTEX_SKIP_NPM_CI=1。"
  fi

  ok "依赖完整性闸门通过（声明依赖 0 缺失，关键入口齐全）"
  return 0
}

usage() {
  cat <<'EOF'
用法：
  ./build.sh                         编译当前系统当前架构
  ./build.sh --target linux/amd64   编译一个指定目标
  ./build.sh --release               编译并打包全部支持的目标

选项：
  --release              构建 Linux、macOS、Windows 的 amd64/arm64 目标并生成 zip
  --target OS/ARCH       设置单个目标，例如 windows/amd64
  --upx                  强制使用 UPX 压缩二进制（可能影响部分 Linux 环境兼容性）
  --no-compress          不使用 UPX，仅使用 Go linker 裁剪并压缩 zip
  --help                 显示帮助

多目标列表可通过 ARTEX_TARGETS 覆盖，例如：
  ARTEX_TARGETS=linux/amd64,windows/amd64 ./build.sh --release
EOF
}

RELEASE_TARGETS_DEFAULT="linux/amd64,linux/arm64,darwin/amd64,darwin/arm64,windows/amd64"
ARTEX_RELEASE="${ARTEX_RELEASE:-0}"
ARTEX_COMPRESS="${ARTEX_COMPRESS:-off}"
ARTEX_PACKAGE="${ARTEX_PACKAGE:-0}"

while [ "$#" -gt 0 ]; do
  case "$1" in
    --release)
      ARTEX_RELEASE=1
      ARTEX_PACKAGE=1
      shift
      ;;
    --target)
      [ "$#" -ge 2 ] || die "--target 需要 OS/ARCH 参数"
      target_arg="$2"
      case "$target_arg" in
        */*)
          ARTEX_TARGET_OS="${target_arg%%/*}"
          ARTEX_TARGET_ARCH="${target_arg##*/}"
          ARTEX_TARGETS="$target_arg"
          ;;
        *) die "目标必须是 OS/ARCH，例如 linux/amd64" ;;
      esac
      shift 2
      ;;
    --no-compress)
      ARTEX_COMPRESS=0
      shift
      ;;
    --upx)
      ARTEX_COMPRESS=required
      shift
      ;;
    --help|-h)
      usage
      exit 0
      ;;
    *) die "未知参数：$1（使用 --help 查看用法）" ;;
  esac
done

command -v go >/dev/null 2>&1 || die "未检测到 Go（项目需要 Go 1.26 或更高版本）"

ARTEX_GOSUMDB="${ARTEX_GOSUMDB:-sum.golang.org}"
if [ -z "${ARTEX_BUILD_VERSION:-}" ]; then
  if command -v git >/dev/null 2>&1 && git rev-parse --is-inside-work-tree >/dev/null 2>&1; then
    ARTEX_BUILD_VERSION="$(git describe --tags --always --dirty)"
  else
    ARTEX_BUILD_VERSION="dev"
  fi
fi
# Release tags are commonly passed as v0.3.3; keep the binary version consistent.
ARTEX_BUILD_VERSION="${ARTEX_BUILD_VERSION#v}"
ARTEX_OUTPUT_DIR="${ARTEX_OUTPUT_DIR:-dist}"
ARTEX_PACKAGE_DIR="${ARTEX_PACKAGE_DIR:-$ARTEX_OUTPUT_DIR}"
ARTEX_UPX_ARGS="${ARTEX_UPX_ARGS:---best --lzma}"

if [ "${ARTEX_RELEASE}" = "1" ]; then
  ARTEX_TARGETS="${ARTEX_TARGETS:-$RELEASE_TARGETS_DEFAULT}"
else
  ARTEX_TARGET_OS="${ARTEX_TARGET_OS:-$(GOSUMDB="$ARTEX_GOSUMDB" go env GOOS)}"
  ARTEX_TARGET_ARCH="${ARTEX_TARGET_ARCH:-$(GOSUMDB="$ARTEX_GOSUMDB" go env GOARCH)}"
  ARTEX_TARGETS="${ARTEX_TARGETS:-${ARTEX_TARGET_OS}/${ARTEX_TARGET_ARCH}}"
fi

if [ "${ARTEX_FRESHNESS_CHECK_ONLY:-0}" = "1" ]; then
  # 只跑新鲜度闸门（运维/CI 当 preflight 用）：不构建、不同步、不写任何产物。
  info "ARTEX_FRESHNESS_CHECK_ONLY=1：只跑前端产物新鲜度闸门"
  frontend_freshness_gate
  ok "新鲜度闸门通过（本次未构建）"
  exit 0
fi

if [ "${ARTEX_SKIP_FRONTEND:-0}" = "1" ]; then
  # fix: 只校验目录不够。go:embed all:webui/dist 要求目录里真的有可嵌入文件，
  # 而「有文件、却没有 index.html」的半成品/陈旧导出能编过，却会产出每个路由都
  # 404 白屏的二进制（见 config 下方同一道校验）。干净 clone 上 dist 本就不存在
  # （.gitignore），这里直接指向正确的准备方式，而不是让 go build 抛
  # "pattern all:webui/dist: no matching files found"。
  [ -d server/webui/dist ] || die "ARTEX_SKIP_FRONTEND=1 但 server/webui/dist 不存在（该目录被 .gitignore 忽略，干净 clone 里没有）。请先跑一次 ./build.sh（会构建前端并同步），或在 CI 里先下载 web-dist 产物到 server/webui/dist。"
  [ -f server/webui/dist/index.html ] || die "ARTEX_SKIP_FRONTEND=1 但 server/webui/dist 缺少 index.html（半成品/陈旧导出）。内嵌这种目录会得到每个路由都 404 白屏的二进制，请重新构建前端后再试。"
  # fix(F166): 上面两条只证「存在」，不证「是当前源码编出来的」。CI 复用产物时**必须**
  # 再过一次新鲜度闸门，否则本次缺陷 #1（陈旧 dist 被静默内嵌）会原样复现。
  frontend_freshness_gate
else
  command -v npm >/dev/null 2>&1 || die "未检测到 npm（前端静态构建需要 Node.js/npm）"
  info "构建前端静态资源"
  if [ "${ARTEX_SKIP_NPM_CI:-0}" != "1" ]; then
    (cd web && npm ci)
  fi
  # fix: 直接调用静态导出脚本，而不是 `npm run build:static`。
  # `npm run` 一定会再经过一层 shell 才执行脚本（Windows 上是 cmd.exe），脚本里的
  # `next`/`node` 这类裸命令名于是要再走一次 PATH 解析。这一层很脆：R64 实测到的
  # `'NEXT_EXPORT' 不是内部或外部命令` 就出在这层（POSIX 的「命令前赋环境变量」写法
  # cmd.exe 不认），而本机 cmd 甚至解析不出裸 `node`（`where node` 能找到、
  # 裸跑却报 9009）——两条路都会让前端产物压根生不出来。
  # build.sh 自己就是 shell，能正确解析 PATH（实测 `node` 可用），
  # 所以直接用 node 跑同一个脚本，少一层易碎环节；只有在 PATH 里没有 node 时才退回 npm。
  if command -v node >/dev/null 2>&1; then
    (cd web && node scripts/build-static.mjs)
  else
    (cd web && npm run build:static)
  fi
  # fix: 内嵌的是静态导出产物 web/out（NEXT_EXPORT=1 才生成），不是 next build 的
  # .next 服务端产物。这里显式校验，避免导出失败/误用 build 时把一个空目录同步进
  # server/webui/dist——那会让 go:embed 直接编译失败，或者更糟：编出一个没有
  # index.html、每个路由都 404 白屏的二进制。
  [ -f web/out/index.html ] || die "静态导出产物缺失：web/out/index.html（build:static 需设 NEXT_EXPORT=1）"
  info "同步前端资源到 server/webui/dist"
  mkdir -p server/webui/dist
  # fix: rsync 在 Windows/Git-Bash 上通常没有，直接 die 会挡住 macOS/Linux 以外的
  # 全部平台（包括本项目实际使用的 Windows）。有 rsync 就用（--delete 保证不留旧
  # 哈希文件），没有就退回 rm -rf + cp -R，产物完全等价。
  if command -v rsync >/dev/null 2>&1; then
    rsync -a --delete web/out/ server/webui/dist/
  else
    rm -rf server/webui/dist
    mkdir -p server/webui/dist
    # fix(F166): 用 cp -a 而不是 cp -R —— dist 的 mtime 因此等于 web/out 的构建时刻，
    # 不再被"复制时刻"污染（F166 实测 cp -R 会刷新 mtime，让后续新鲜度检查失真；
    # 本机没有 rsync，走的正是这一支）。产物内容与 cp -R 完全一致，只是保留了时间戳。
    cp -a web/out/. server/webui/dist/
  fi
  # 刚构建完，产物理应不旧于源码；在这里再闸一次，把「构建成功但导出没更新」
  # （例如 build-static.mjs 静默早退）这类情况挡在编译之前，而不是等上线后才发现。
  frontend_freshness_gate
fi

compress_binary() {
  binary="$1"
  goos="$2"
  case "$ARTEX_COMPRESS" in
    0|off|false|none)
      info "跳过 UPX：$binary"
      return 0
      ;;
    auto|required|true|1) ;;
    *) die "ARTEX_COMPRESS 必须是 off、auto 或 required" ;;
  esac

  if ! command -v upx >/dev/null 2>&1; then
    if [ "$ARTEX_COMPRESS" = "required" ]; then
      die "ARTEX_COMPRESS=required 但未检测到 upx"
    fi
    warn "未检测到 upx，保留 linker 压缩结果：$binary"
    return 0
  fi

  before=$(wc -c < "$binary" | tr -d ' ')
  upx_args="$ARTEX_UPX_ARGS"
  [ "$goos" = "darwin" ] && upx_args="$upx_args --force-macos"
  # shellcheck disable=SC2086
  if ! upx $upx_args -- "$binary"; then
    if [ "$ARTEX_COMPRESS" = "required" ]; then
      die "UPX 压缩失败：$binary"
    fi
    warn "UPX 不支持该目标格式，保留未压缩二进制：$binary"
    return 0
  fi
  after=$(wc -c < "$binary" | tr -d ' ')
  ok "UPX 压缩完成：$binary (${before} -> ${after} bytes)"
}

package_binary() {
  binary="$1"
  goos="$2"
  goarch="$3"
  package_name="artex-${ARTEX_BUILD_VERSION}-${goos}-${goarch}"
  package_root="${ARTEX_PACKAGE_DIR}/${package_name}"
  archive="${ARTEX_PACKAGE_DIR}/${package_name}.zip"

  command -v zip >/dev/null 2>&1 || die "打包需要 zip"
  rm -rf "$package_root" "$archive"
  mkdir -p "$package_root"
  cp "$binary" "$package_root/"
  # 守护启动脚本是正式入口：页面上的一键更新要靠它在进程退出后重新拉起，
  # 直接跑 artex 本体的话更新完就再也起不来了。按目标系统只带对应的那一份。
  if [ "$goos" = "windows" ]; then
    cp start.bat "$package_root/"
    if [ -f stop.bat ]; then cp stop.bat "$package_root/"; fi
    if [ -d scripts/windows ]; then
      mkdir -p "$package_root/scripts/windows"
      cp scripts/windows/*.ps1 "$package_root/scripts/windows/"
    fi
  else
    cp start.sh "$package_root/"
    chmod +x "$package_root/start.sh"
  fi
  cp -R skills "$package_root/"
  cp config.example.json "$package_root/"
  if [ -f README.md ]; then cp README.md "$package_root/"; fi
  if [ -f LICENSE ]; then cp LICENSE "$package_root/"; fi
  if [ -f NOTICE ]; then cp NOTICE "$package_root/"; fi
  (cd "$ARTEX_PACKAGE_DIR" && zip -q -r -9 "$(basename "$archive")" "$(basename "$package_root")")
  rm -rf "$package_root"
  ok "Release 压缩包：$archive"
}

build_target() {
  target="$1"
  case "$target" in
    */*) ;;
    *) die "无效目标：$target（必须是 OS/ARCH）" ;;
  esac
  goos="${target%%/*}"
  goarch="${target##*/}"
  case "$goos" in
    linux|darwin|windows) ;;
    *) die "不支持的系统：$goos（支持 linux、darwin、windows）" ;;
  esac

  binary_name="artex"
  [ "$goos" = "windows" ] && binary_name="artex.exe"
  if [ -n "${ARTEX_OUTPUT:-}" ] && [ "$ARTEX_RELEASE" != "1" ]; then
    output="$ARTEX_OUTPUT"
  else
    output="${ARTEX_OUTPUT_DIR}/artex-${goos}-${goarch}/${binary_name}"
  fi
  mkdir -p "$(dirname "$output")"

  info "编译 ${goos}/${goarch}，版本 ${ARTEX_BUILD_VERSION}"
  GOSUMDB="$ARTEX_GOSUMDB" \
  CGO_ENABLED=0 \
  GOOS="$goos" \
  GOARCH="$goarch" \
  go build \
    -tags embedui \
    -trimpath \
    -ldflags "-s -w -buildid= -X main.version=${ARTEX_BUILD_VERSION}" \
    -o "$output" \
    ./cmd/artex

  compress_binary "$output" "$goos"
  if command -v file >/dev/null 2>&1; then file "$output"; fi
  if [ "$ARTEX_PACKAGE" = "1" ]; then package_binary "$output" "$goos" "$goarch"; fi
  ok "编译完成：$output"
}

write_checksums() {
  [ "$ARTEX_PACKAGE" = "1" ] || return 0
  checksum_file="$ARTEX_PACKAGE_DIR/SHA256SUMS"
  if command -v sha256sum >/dev/null 2>&1; then
    (cd "$ARTEX_PACKAGE_DIR" && for archive in *.zip; do sha256sum "$archive"; done > "$(basename "$checksum_file")")
  elif command -v shasum >/dev/null 2>&1; then
    (cd "$ARTEX_PACKAGE_DIR" && for archive in *.zip; do shasum -a 256 "$archive"; done > "$(basename "$checksum_file")")
  else
    warn "未检测到 sha256sum 或 shasum，跳过 SHA256SUMS"
    return 0
  fi
  ok "校验文件：$checksum_file"
}

mkdir -p "$ARTEX_OUTPUT_DIR"
if [ "$ARTEX_PACKAGE" = "1" ]; then mkdir -p "$ARTEX_PACKAGE_DIR"; fi

old_ifs="$IFS"
IFS=','
read -r -a targets <<< "$ARTEX_TARGETS"
IFS="$old_ifs"
[ "${#targets[@]}" -gt 0 ] || die "ARTEX_TARGETS 不能为空"
for target in "${targets[@]}"; do
  target="${target//[[:space:]]/}"
  [ -n "$target" ] || continue
  build_target "$target"
done

if [ "$ARTEX_PACKAGE" = "1" ]; then
  write_checksums
  info "Release 包已生成于：$ARTEX_PACKAGE_DIR"
fi
