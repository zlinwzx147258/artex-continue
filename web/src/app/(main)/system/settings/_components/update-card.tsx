"use client";

import * as React from "react";

import {
  CheckCircle2Icon,
  DownloadIcon,
  ExternalLinkIcon,
  RefreshCwIcon,
  RotateCcwIcon,
  TriangleAlertIcon,
} from "lucide-react";
import { toast } from "sonner";

import { Badge } from "@/components/ui/badge";
import { Button } from "@/components/ui/button";
import { Card, CardContent, CardDescription, CardHeader, CardTitle } from "@/components/ui/card";
import { Progress } from "@/components/ui/progress";
import { api, http, sseUrl } from "@/lib/api";
import type { UpdateCheck, UpdateProgress } from "@/lib/types";

/** 等待新版本上线的最长时间。一次升级要经过三次进程启动（暂存 → 换装 → 新版），
 *  每次都是秒级，三分钟足够覆盖慢磁盘和 Docker 容器重建。 */
const RESTART_TIMEOUT_MS = 180_000;

// 单次 /api/health 探测的硬上限。没有它的话，请求进黑洞（换装瞬间的 TCP 半开、代理挂住）
// 时这个 await 永不返回，waitForNewVersion 里所有的取消检查都再没有机会执行。
const HEALTH_PROBE_TIMEOUT_MS = 5000;

// SSE 连续出错到这个次数后，用一次普通 http() 请求探测后端状态：EventSource 不暴露
// 状态码，只有 http() 能在 401 时清 token 并跳登录（否则只会无限静默重连）。
// 与 sessions-tab.tsx / logs/page.tsx / use-side-questions.ts 三处同值，保持行为一致。
const SSE_PROBE_AFTER_RETRIES = 3;

// 抽成模块级函数（而不是内联进 onerror）以照抄 sessions-tab.tsx 的 probeSseAuth：
// 逻辑只有「计数 → 到阈值且无在途探测时发一次需鉴权的轻量 http()」，探测结果由 http() 自己处理
// （401 清 token + 跳登录）；返回 true 表示已达到重试上限。
function probeSseAuth(retries: React.RefObject<number>, probing: React.RefObject<boolean>): boolean {
  retries.current += 1;
  if (retries.current < SSE_PROBE_AFTER_RETRIES) return false;
  if (!probing.current) {
    probing.current = true;
    void http("/logs?limit=1")
      .catch(() => {
        /* 探测失败不额外处理：401 已由 http() 内部跳登录 */
      })
      .finally(() => {
        probing.current = false;
      });
  }
  return true;
}

function humanSize(n?: number): string {
  if (!n || n <= 0) return "";
  const units = ["B", "KB", "MB", "GB"];
  let v = n;
  let i = 0;
  while (v >= 1024 && i < units.length - 1) {
    v /= 1024;
    i++;
  }
  return `${v.toFixed(i === 0 ? 0 : 1)} ${units[i]}`;
}

// 可取消的 sleep：已取消时立即返回 false，调用方据此退出，不再走 reload/toast。
// 用轮询等待而不是「sleep 里挂取消回调」，是因为挂回调还得把回调登记进清理逻辑，
// 这里每个等待点最多 2s，轮询的开销可以忽略。
function cancellableSleep(ms: number, isCancelled: () => boolean): Promise<boolean> {
  return new Promise((resolve) => {
    const started = Date.now();
    const tick = () => {
      if (isCancelled()) {
        resolve(false);
        return;
      }
      if (Date.now() - started >= ms) {
        resolve(true);
        return;
      }
      setTimeout(tick, 200);
    };
    tick();
  });
}

export function UpdateCard() {
  const [info, setInfo] = React.useState<UpdateCheck | null>(null);
  const [checking, setChecking] = React.useState(true);
  const [progress, setProgress] = React.useState<UpdateProgress | null>(null);
  // 与 progress 分开：暂存完成后进程就没了，SSE 会断，此时要切到轮询 /api/health。
  const [restarting, setRestarting] = React.useState(false);
  const [busy, setBusy] = React.useState(false);

  // 卸载标志 + 在途 EventSource 句柄。
  // waitForNewVersion 会跑最多 180s，openStream 的 SSE 也可能长连；组件卸载时它们
  // 都不认识「页面已经没了」，于是会继续 setState、toast，甚至 window.location.reload()
  // ——离开设置页之后被强行刷新，正在填的表单直接丢失。所有副作用前都要查一次 aliveRef。
  const aliveRef = React.useRef(true);
  const esRef = React.useRef<EventSource | null>(null);
  // SSE 连续出错计数 / 探测互斥：用于 token 过期时的 401 探测（见 probeSseAuth）。
  // 放在组件里（而非模块级）是因为 openStream 每次更新都会新建 EventSource，
  // 计数必须随这一次订阅重置，不能跨订阅累计。
  const sseRetriesRef = React.useRef(0);
  const sseProbingRef = React.useRef(false);
  React.useEffect(() => {
    aliveRef.current = true;
    return () => {
      aliveRef.current = false;
      esRef.current?.close();
      esRef.current = null;
    };
  }, []);

  // quiet 同时决定要不要绕过后端缓存：进页面时的自动检查用缓存（顶栏刚查过），
  // 用户手动点「检查更新」则强制回源，否则刚发布的版本要等缓存过期才看得到。
  const check = React.useCallback((quiet = false) => {
    setChecking(true);
    api
      .checkUpdate(!quiet)
      .then((r) => {
        setInfo(r);
        if (!quiet) {
          if (r.error) toast.error("检查更新失败：" + r.error);
          else if (r.has_update) toast.success(`发现新版本 ${r.latest}`);
          else if (r.comparable) toast.success("当前已是最新版本");
        }
      })
      .catch((e) => {
        if (!quiet) toast.error("检查更新失败：" + (e as Error).message);
      })
      .finally(() => setChecking(false));
  }, []);

  React.useEffect(() => {
    check(true);
  }, [check]);

  // 轮询 /api/health 直到版本号变化。
  //
  // 判据必须是"版本变了"而不是"能连上了"：换装过程中旧版本会短暂地重新起来一次
  // （那一次只负责把 artex.new 换上去然后立刻退出），只看连通性会误判成功。
  const waitForNewVersion = React.useCallback(async (fromVersion: string) => {
    setRestarting(true);
    const deadline = Date.now() + RESTART_TIMEOUT_MS;
    while (Date.now() < deadline) {
      if (!(await cancellableSleep(2000, () => !aliveRef.current))) return; // 已离开页面
      try {
        const r = await fetch("/api/health", {
          cache: "no-store",
          signal: AbortSignal.timeout(HEALTH_PROBE_TIMEOUT_MS),
        });
        if (!aliveRef.current) return;
        if (r.ok) {
          const j = (await r.json()) as { version?: string };
          // 解析期间也可能卸载：reload 是不可逆的副作用，最后一次确认。
          if (!aliveRef.current) return;
          if (j.version && j.version !== fromVersion) {
            toast.success(`已更新到 ${j.version}，正在重新加载页面`);
            // 这 800ms 同样要可取消：否则「成功提示已弹出、用户切走页面」之后仍会 reload。
            if (!(await cancellableSleep(800, () => !aliveRef.current))) return;
            window.location.reload();
            return;
          }
        }
      } catch {
        // 重启窗口内连不上是预期的，继续轮询。
      }
    }
    if (!aliveRef.current) return;
    setRestarting(false);
    setBusy(false);
    setProgress(null);
    toast.error("等待服务重启超时。请检查后端日志，或确认 artex 是通过 start.sh / start.bat 启动的。");
  }, []);

  // 订阅更新进度。SSE 不走 Next 的 /api 重写（那层会缓冲，事件推不出来）。
  const openStream = React.useCallback(
    (fromVersion: string) => {
      esRef.current?.close();
      sseRetriesRef.current = 0;
      const es = new EventSource(sseUrl("/api/update/stream"));
      esRef.current = es;
      let lastPhase: UpdateProgress["phase"] = "downloading";
      es.onopen = () => {
        sseRetriesRef.current = 0;
      };
      es.onmessage = (ev) => {
        if (!aliveRef.current) {
          es.close();
          if (esRef.current === es) esRef.current = null;
          return;
        }
        let p: UpdateProgress;
        try {
          p = JSON.parse(ev.data) as UpdateProgress;
        } catch {
          return;
        }
        lastPhase = p.phase;
        setProgress(p);
        if (p.phase === "failed") {
          es.close();
          if (esRef.current === es) esRef.current = null;
          setBusy(false);
          setProgress(null);
          toast.error("更新失败：" + (p.error || p.message));
          return;
        }
        if (p.phase === "staged") {
          es.close();
          if (esRef.current === es) esRef.current = null;
          void waitForNewVersion(fromVersion);
        }
      };
      es.onerror = () => {
        if (!aliveRef.current) {
          es.close();
          if (esRef.current === es) esRef.current = null;
          return;
        }
        // F55: 不在首次出错时立刻 close()，允许 EventSource 自动重连到 SSE_PROBE_AFTER_RETRIES 次；
        // 但若浏览器已将流直接置为 CLOSED（例如 401/非 SSE 响应，不会再自动重连），立即触发鉴权探测并收尾。
        if (es.readyState === EventSource.CLOSED) {
          sseRetriesRef.current = SSE_PROBE_AFTER_RETRIES - 1;
        }
        const exhausted = probeSseAuth(sseRetriesRef, sseProbingRef);
        if (!exhausted) return;
        es.close();
        if (esRef.current === es) esRef.current = null;
        sseRetriesRef.current = 0;
        // 进程退出前若已进入后期解压/暂存阶段，断流大概率是换装重启，直接转入版本轮询。
        if (lastPhase === "extracting" || lastPhase === "staged") {
          void waitForNewVersion(fromVersion);
        } else {
          setBusy(false);
          setProgress(null);
          toast.error("更新进度连接中断，请检查服务状态后重试");
        }
      };
      return es;
    },
    [waitForNewVersion],
  );

  const doUpdate = () => {
    if (!info) return;
    const from = info.current;
    const ok = window.confirm(
      `确定更新到 ${info.latest}？\n\n` +
        "更新会重启程序，正在运行的任务会被中断。\n" +
        (info.mode === "docker"
          ? "\n注意：容器内更新只替换程序本身，不会更新镜像里的 playwright / nmap 等工具链；" +
            "若新版本依赖新工具，请改用 docker compose pull。"
          : ""),
    );
    if (!ok) return;

    setBusy(true);
    setProgress({ phase: "downloading", percent: 0, message: "准备中…" });
    const es = openStream(from);
    api.applyUpdate().catch((e) => {
      es.close();
      if (esRef.current === es) esRef.current = null;
      setBusy(false);
      setProgress(null);
      toast.error("启动更新失败：" + (e as Error).message);
    });
  };

  const doRollback = () => {
    if (!info) return;
    if (
      !window.confirm(
        "回滚到上一版本？\n\n程序会重启，正在运行的任务会被中断。\n注意：数据库结构不会回退，旧版本可能无法识别新版写入的数据。",
      )
    )
      return;
    const from = info.current;
    setBusy(true);
    api
      .rollbackUpdate()
      .then(() => {
        toast.success("已切换到上一版本，正在重启…");
        void waitForNewVersion(from);
      })
      .catch((e) => {
        setBusy(false);
        toast.error("回滚失败：" + (e as Error).message);
      });
  };

  const phase = progress?.phase;
  const showProgress = busy || restarting;
  // 只有下载阶段拿得到真实百分比（按 Content-Length 算）。校验/解压/等待重启都是
  // 时长不可知的阶段，进度条填满并加个脉冲动画表示"在忙但说不准还要多久"。
  const downloading = !restarting && phase === "downloading";
  const pct = downloading ? Math.max(progress?.percent ?? 0, 0) : 100;

  return (
    // 设置页是多列瀑布流布局，卡片自己负责行间距并禁止跨列断开（见 page.tsx 的注释）。
    <Card className="mb-4 break-inside-avoid md:mb-6">
      <CardHeader>
        <CardTitle className="flex items-center gap-2 text-base">
          <DownloadIcon className="size-4" />
          版本与更新
        </CardTitle>
        <CardDescription>从 GitHub 检查并安装新版本。更新会重启程序，正在运行的任务会被中断。</CardDescription>
      </CardHeader>
      <CardContent className="space-y-4">
        <div className="flex flex-wrap items-center gap-2 text-sm">
          <span className="text-muted-foreground">当前版本</span>
          <Badge variant="secondary" className="font-mono">
            {info?.current ?? "…"}
          </Badge>
          {info && (
            <>
              <Badge variant="outline" className="font-mono">
                {info.os}/{info.arch}
              </Badge>
              <Badge variant="outline">{info.mode === "docker" ? "Docker" : "独立程序"}</Badge>
            </>
          )}
          {info?.latest && (
            <>
              <span className="text-muted-foreground">最新版本</span>
              <Badge variant={info.has_update ? "default" : "secondary"} className="font-mono">
                {info.latest}
              </Badge>
            </>
          )}
          {info?.html_url && (
            <a
              href={info.html_url}
              target="_blank"
              rel="noreferrer"
              className="inline-flex items-center gap-1 text-xs text-muted-foreground underline-offset-4 hover:underline"
            >
              更新日志 <ExternalLinkIcon className="size-3" />
            </a>
          )}
        </div>

        {info?.boot_notice && (
          <p className="flex items-start gap-2 rounded-md border border-amber-500/40 bg-amber-500/10 p-2 text-xs text-amber-700 dark:text-amber-400">
            <TriangleAlertIcon className="mt-0.5 size-3.5 shrink-0" />
            {info.boot_notice}
          </p>
        )}

        {info?.error && (
          <p className="flex items-start gap-2 rounded-md border border-destructive/40 bg-destructive/10 p-2 text-xs text-destructive">
            <TriangleAlertIcon className="mt-0.5 size-3.5 shrink-0" />
            无法连接 GitHub：{info.error}
            {"　"}可在「系统 → 网络代理」中配置 Mihomo 或代理后重试。
          </p>
        )}

        {info && !info.comparable && info.reason && <p className="text-xs text-muted-foreground">{info.reason}</p>}

        {info?.has_update && info.asset_available === false && (
          <p className="flex items-start gap-2 rounded-md border border-destructive/40 bg-destructive/10 p-2 text-xs text-destructive">
            <TriangleAlertIcon className="mt-0.5 size-3.5 shrink-0" />
            {info.latest} 没有提供 {info.os}/{info.arch} 的发布包（缺少 {info.asset}），无法自动更新。
          </p>
        )}

        {info?.has_update && info.asset_available !== false && (
          <p className="text-xs text-muted-foreground">
            将下载 <span className="font-mono">{info.asset}</span>
            {info.size ? `（${humanSize(info.size)}）` : ""}，校验 SHA256 并冒烟测试后才会替换，失败自动保留当前版本。
          </p>
        )}

        {info && !info.has_update && info.comparable && !info.error && (
          <p className="flex items-center gap-2 text-xs text-muted-foreground">
            <CheckCircle2Icon className="size-3.5 text-emerald-600" />
            当前已是最新版本。
          </p>
        )}

        {info?.mode === "docker" && info.has_update && (
          <p className="text-xs text-muted-foreground">
            Docker 下的更新只替换程序本身，不更新镜像里的 playwright / nmap 等工具链，且
            <span className="font-mono"> docker compose up -d </span>
            重建容器后会退回镜像自带的版本。需要连镜像一起升级请执行
            <span className="font-mono"> docker compose pull artex &amp;&amp; docker compose up -d artex</span>。
          </p>
        )}

        {showProgress && (
          <div className="space-y-1.5">
            <Progress value={pct} className={downloading ? undefined : "animate-pulse"} />
            <p className="text-xs text-muted-foreground">
              {restarting ? "正在重启并应用新版本，请稍候（页面会自动刷新）…" : progress?.message}
            </p>
          </div>
        )}

        <div className="flex flex-wrap gap-2">
          <Button variant="outline" size="sm" onClick={() => check(false)} disabled={checking || busy || restarting}>
            <RefreshCwIcon className={checking ? "size-4 animate-spin" : "size-4"} />
            检查更新
          </Button>
          <Button
            size="sm"
            onClick={doUpdate}
            disabled={busy || restarting || !info?.has_update || info?.asset_available === false}
          >
            <DownloadIcon className="size-4" />
            {info?.has_update ? `更新到 ${info.latest}` : "立即更新"}
          </Button>
          {info?.has_backup && (
            <Button variant="ghost" size="sm" onClick={doRollback} disabled={busy || restarting}>
              <RotateCcwIcon className="size-4" />
              回滚到上一版本
            </Button>
          )}
        </div>

        <p className="text-xs text-muted-foreground">
          一键更新依赖守护脚本重启程序。请通过 <span className="font-mono">start.sh</span>（Windows 为
          <span className="font-mono"> start.bat</span>）启动 ARTEX；直接运行 artex 本体时，程序退出后不会被自动拉起。
        </p>
      </CardContent>
    </Card>
  );
}
