"use client";

import * as React from "react";

import Link from "next/link";

import {
  AlertCircleIcon,
  AlertTriangleIcon,
  ArrowDownIcon,
  ArrowRightIcon,
  ArrowUpIcon,
  DownloadIcon,
  GlobeIcon,
  InfoIcon,
  Loader2Icon,
  PlayIcon,
  RefreshCwIcon,
  RotateCwIcon,
  SquareIcon,
} from "lucide-react";
import { toast } from "sonner";

import { Alert, AlertDescription, AlertTitle } from "@/components/ui/alert";
import { Badge } from "@/components/ui/badge";
import { Button } from "@/components/ui/button";
import { Tabs, TabsContent, TabsList, TabsTrigger } from "@/components/ui/tabs";
import { api } from "@/lib/api";
import { formatBytes, getMihomoVersion, notifyProxyChanged, PROXY_CHANGED_EVENT } from "@/lib/proxy-utils";
import type { MihomoMode, ProxyConfigResponse, ProxyConflict, ProxyStatus } from "@/lib/types";
import { cn } from "@/lib/utils";

import { ConnectionsLogsTab } from "./_components/connections-logs-tab";
import { InstallKernelDialog } from "./_components/install-kernel-dialog";
import { KernelConfigTab } from "./_components/kernel-config-tab";
import { ProxiesTab } from "./_components/proxies-tab";
import { RoutingTab } from "./_components/routing-tab";

const MIHOMO_MODES: { value: MihomoMode; label: string }[] = [
  { value: "rule", label: "Rule" },
  { value: "global", label: "Global" },
  { value: "direct", label: "Direct" },
];

function conflictVisual(severity: string) {
  const s = severity.toLowerCase();
  if (s === "error") {
    return {
      className: "border-destructive/40 bg-destructive/10 text-destructive",
      icon: AlertCircleIcon,
      badge: "错误",
    };
  }
  if (s === "warning") {
    return {
      className: "border-amber-500/40 bg-amber-500/10 text-amber-700 dark:text-amber-300",
      icon: AlertTriangleIcon,
      badge: "警告",
    };
  }
  return {
    className: "border-sky-500/40 bg-sky-500/10 text-sky-700 dark:text-sky-300",
    icon: InfoIcon,
    badge: "提示",
  };
}

export default function SystemProxyPage() {
  const [status, setStatus] = React.useState<ProxyStatus | null>(null);
  const [config, setConfig] = React.useState<ProxyConfigResponse | null>(null);
  const [loading, setLoading] = React.useState(true);
  const [loadError, setLoadError] = React.useState("");
  const [activeTab, setActiveTab] = React.useState("routing");
  const [installOpen, setInstallOpen] = React.useState(false);

  const [lifecycleBusy, setLifecycleBusy] = React.useState<"start" | "stop" | "restart" | null>(null);
  const [switchingMode, setSwitchingMode] = React.useState(false);
  const [trafficTotals, setTrafficTotals] = React.useState<{ upload: number; download: number }>({
    upload: 0,
    download: 0,
  });

  const loadAll = React.useCallback(async () => {
    setLoadError("");
    try {
      const [st, cfg] = await Promise.all([api.proxyStatus(), api.proxyConfig()]);
      setStatus(st);
      setConfig(cfg);
    } catch (err) {
      setLoadError((err as Error).message);
    } finally {
      setLoading(false);
    }
  }, []);

  React.useEffect(() => {
    void loadAll();
    const onChanged = () => {
      void loadAll();
    };
    window.addEventListener(PROXY_CHANGED_EVENT, onChanged);
    return () => window.removeEventListener(PROXY_CHANGED_EVENT, onChanged);
  }, [loadAll]);

  // 运行中时轮询顶部累计流量（10s 间隔，页面不可见时跳过以减少后台开销）
  const mihomoRunning = Boolean(status?.mihomo?.running);
  React.useEffect(() => {
    if (!mihomoRunning) {
      setTrafficTotals({ upload: 0, download: 0 });
      return;
    }
    let alive = true;
    const poll = () => {
      if (typeof document !== "undefined" && document.hidden) return;
      api
        .proxyMihomoConnections()
        .then((res) => {
          if (!alive) return;
          setTrafficTotals({
            upload: res.uploadTotal ?? 0,
            download: res.downloadTotal ?? 0,
          });
        })
        .catch(() => undefined);
    };
    const onVisibilityChange = () => {
      if (!document.hidden) {
        poll();
      }
    };
    poll();
    const timer = globalThis.setInterval(poll, 10000);
    document.addEventListener("visibilitychange", onVisibilityChange);
    return () => {
      alive = false;
      globalThis.clearInterval(timer);
      document.removeEventListener("visibilitychange", onVisibilityChange);
    };
  }, [mihomoRunning]);

  const runLifecycle = async (action: "start" | "stop" | "restart") => {
    if (lifecycleBusy) return;
    setLifecycleBusy(action);
    try {
      const nextStatus =
        action === "start"
          ? await api.proxyMihomoStart()
          : action === "stop"
            ? await api.proxyMihomoStop()
            : await api.proxyMihomoRestart();
      setStatus(nextStatus);
      notifyProxyChanged();
      await loadAll();
      toast.success(action === "start" ? "Mihomo 内核已启动" : action === "stop" ? "Mihomo 内核已停止" : "Mihomo 内核已重启");
    } catch (err) {
      toast.error(`操作失败：${(err as Error).message}`);
    } finally {
      setLifecycleBusy(null);
    }
  };

  const changeMode = async (mode: MihomoMode) => {
    if (switchingMode || status?.mihomo.mode === mode) return;
    setSwitchingMode(true);
    try {
      if (status?.mihomo.running) {
        await api.proxyMihomoMode(mode);
      } else {
        await api.updateProxyConfig({ mihomo: { mode } });
      }
      notifyProxyChanged();
      await loadAll();
      toast.success(`代理模式已切换为 ${mode.toUpperCase()}`);
    } catch (err) {
      toast.error(`切换模式失败：${(err as Error).message}`);
    } finally {
      setSwitchingMode(false);
    }
  };

  const version = getMihomoVersion(status?.mihomo);
  const binaryFound = Boolean(status?.mihomo?.binary_found);
  const conflicts: ProxyConflict[] = status?.conflicts ?? [];

  return (
    <div className="flex flex-1 flex-col gap-4 md:gap-6">
      {/* 顶部标题与内核状态控制栏 */}
      <div className="flex flex-col gap-3 rounded-xl border bg-card p-4 shadow-xs">
        <div className="flex flex-wrap items-start justify-between gap-3">
          <div className="flex flex-col gap-1">
            <div className="flex flex-wrap items-center gap-2.5">
              <h1 className="flex items-center gap-2 font-semibold text-xl tracking-tight">
                <GlobeIcon className="size-5 text-primary" />
                网络代理
              </h1>
              {status ? (
                status.mihomo.running ? (
                  <Badge className="gap-1.5 bg-emerald-600/15 text-emerald-700 hover:bg-emerald-600/15 dark:text-emerald-300">
                    <span className="size-2 rounded-full bg-emerald-500" />
                    运行中{version ? ` ${version}` : ""}
                  </Badge>
                ) : binaryFound ? (
                  <Badge variant="secondary" className="gap-1.5">
                    <span className="size-2 rounded-full bg-muted-foreground/60" />
                    已停止{version ? ` · ${version}` : ""}
                  </Badge>
                ) : (
                  <Badge
                    variant="outline"
                    className="gap-1.5 border-amber-500/40 bg-amber-500/10 text-amber-700 dark:text-amber-300"
                  >
                    <span className="size-2 rounded-full bg-amber-500" />
                    未安装内核
                  </Badge>
                )
              ) : null}
            </div>
            <p className="text-muted-foreground text-sm">
              Mihomo 代理内核与全平台统一出网控制中心（双模式可用）
            </p>
          </div>

          {/* 右侧操作区 */}
          <div className="flex flex-wrap items-center gap-2">
            {/* Rule / Global / Direct 快捷分段开关 */}
            <div className="inline-flex rounded-lg border bg-muted/40 p-0.5">
              {MIHOMO_MODES.map((m) => {
                const active = (status?.mihomo.mode ?? config?.mihomo.mode ?? "rule") === m.value;
                return (
                  <button
                    key={m.value}
                    type="button"
                    disabled={!status || switchingMode}
                    onClick={() => void changeMode(m.value)}
                    className={cn(
                      "rounded-md px-2.5 py-1 font-medium text-xs transition-colors",
                      active
                        ? "bg-background text-foreground shadow-xs"
                        : "text-muted-foreground hover:text-foreground",
                    )}
                  >
                    {m.label}
                  </button>
                );
              })}
            </div>

            {status?.mihomo.running ? (
              <>
                <Button
                  type="button"
                  size="sm"
                  variant="outline"
                  disabled={lifecycleBusy !== null}
                  onClick={() => void runLifecycle("restart")}
                >
                  {lifecycleBusy === "restart" ? (
                    <Loader2Icon className="size-3.5 animate-spin" />
                  ) : (
                    <RotateCwIcon className="size-3.5" />
                  )}
                  重启
                </Button>
                <Button
                  type="button"
                  size="sm"
                  variant="outline"
                  className="text-destructive hover:text-destructive"
                  disabled={lifecycleBusy !== null}
                  onClick={() => void runLifecycle("stop")}
                >
                  {lifecycleBusy === "stop" ? (
                    <Loader2Icon className="size-3.5 animate-spin" />
                  ) : (
                    <SquareIcon className="size-3.5" />
                  )}
                  停止
                </Button>
              </>
            ) : (
              <Button
                type="button"
                size="sm"
                disabled={!status || !binaryFound || lifecycleBusy !== null}
                onClick={() => void runLifecycle("start")}
              >
                {lifecycleBusy === "start" ? (
                  <Loader2Icon className="size-3.5 animate-spin" />
                ) : (
                  <PlayIcon className="size-3.5" />
                )}
                启动
              </Button>
            )}

            <Button
              type="button"
              size="sm"
              variant={binaryFound ? "outline" : "default"}
              onClick={() => setInstallOpen(true)}
            >
              <DownloadIcon className="size-3.5" />
              {binaryFound ? "更新内核" : "一键安装 Mihomo 内核"}
            </Button>

            <Button
              type="button"
              size="icon"
              variant="ghost"
              className="size-8"
              aria-label="刷新状态"
              onClick={() => void loadAll()}
            >
              <RefreshCwIcon className={cn("size-4", loading && "animate-spin")} />
            </Button>
          </div>
        </div>

        {/* 活跃端口与流量统计条 */}
        {status && (
          <div className="flex flex-wrap items-center gap-x-4 gap-y-1 border-t pt-2.5 text-muted-foreground text-xs">
            <span>
              混合端口：<code className="font-mono text-foreground">127.0.0.1:{status.mihomo.mixed_port || 17890}</code>
            </span>
            {status.mihomo.running && status.mihomo.pid ? (
              <span className="tabular-nums">PID {status.mihomo.pid}</span>
            ) : null}
            {status.mihomo.running && (
              <>
                <span className="inline-flex items-center gap-1 tabular-nums">
                  <ArrowUpIcon className="size-3 text-sky-500" />
                  上传 {formatBytes(trafficTotals.upload)}
                </span>
                <span className="inline-flex items-center gap-1 tabular-nums">
                  <ArrowDownIcon className="size-3 text-emerald-500" />
                  下载 {formatBytes(trafficTotals.download)}
                </span>
              </>
            )}
            {status.effective_egress_proxy && (
              <span className="truncate">
                有效出口：<code className="font-mono text-foreground">{status.effective_egress_proxy}</code>
              </span>
            )}
          </div>
        )}
      </div>

      {/* 加载错误 */}
      {loadError && (
        <Alert variant="destructive">
          <AlertCircleIcon className="size-4" />
          <AlertTitle>加载网络代理配置失败</AlertTitle>
          <AlertDescription className="flex flex-wrap items-center justify-between gap-2">
            <span>{loadError}</span>
            <Button type="button" size="sm" variant="outline" onClick={() => void loadAll()}>
              重试
            </Button>
          </AlertDescription>
        </Alert>
      )}

      {/* 内核错误与低完整性警告 */}
      {status?.mihomo.last_error && (
        <Alert variant="destructive">
          <AlertCircleIcon className="size-4" />
          <AlertTitle>Mihomo 内核异常</AlertTitle>
          <AlertDescription className="font-mono text-xs">{status.mihomo.last_error}</AlertDescription>
        </Alert>
      )}

      {status?.mihomo.integrity_warning && (
        <Alert className="border-amber-500/40 bg-amber-500/10">
          <AlertTriangleIcon className="size-4 text-amber-600 dark:text-amber-400" />
          <AlertTitle className="text-sm">权限 / 沙箱提示</AlertTitle>
          <AlertDescription className="text-xs">{status.mihomo.integrity_warning}</AlertDescription>
        </Alert>
      )}

      {/* 实时冲突诊断横幅 */}
      {conflicts.length > 0 && (
        <div className="flex flex-col gap-2">
          {conflicts.map((c) => {
            const v = conflictVisual(c.severity);
            const Icon = v.icon;
            return (
              <div
                key={c.id}
                className={cn(
                  "flex flex-wrap items-start justify-between gap-3 rounded-lg border px-3.5 py-2.5 text-xs",
                  v.className,
                )}
              >
                <div className="flex min-w-0 flex-1 items-start gap-2.5">
                  <Icon className="mt-0.5 size-4 shrink-0" />
                  <div className="min-w-0 flex-1">
                    <div className="flex flex-wrap items-center gap-2">
                      <span className="font-medium text-sm">{c.title}</span>
                      <Badge variant="outline" className="h-4 border-current/30 px-1.5 text-[10px]">
                        {v.badge} · {c.category}
                      </Badge>
                    </div>
                    <p className="mt-0.5 leading-relaxed opacity-90">{c.detail}</p>
                  </div>
                </div>
                {c.target_route && (
                  <Link href={c.target_route} className="shrink-0">
                    <Button type="button" size="sm" variant="outline" className="h-7 bg-background/80 text-xs">
                      前往处理
                      <ArrowRightIcon className="size-3" />
                    </Button>
                  </Link>
                )}
              </div>
            );
          })}
        </div>
      )}

      {/* 四大功能标签页 */}
      {status && config ? (
        <Tabs value={activeTab} onValueChange={setActiveTab} className="flex flex-1 flex-col">
          <TabsList className="w-fit flex-wrap">
            <TabsTrigger value="routing">流量接管与路由</TabsTrigger>
            <TabsTrigger value="proxies">节点与策略组</TabsTrigger>
            <TabsTrigger value="kernel">内核与订阅配置</TabsTrigger>
            <TabsTrigger value="runtime">实时连接与日志</TabsTrigger>
          </TabsList>

          <TabsContent value="routing" className="mt-4">
            <RoutingTab
              status={status}
              config={config}
              onUpdated={loadAll}
              onOpenInstall={() => setInstallOpen(true)}
            />
          </TabsContent>

          <TabsContent value="proxies" className="mt-4">
            <ProxiesTab running={status.mihomo.running} />
          </TabsContent>

          <TabsContent value="kernel" className="mt-4">
            <KernelConfigTab
              status={status}
              config={config}
              onUpdated={loadAll}
              onOpenInstall={() => setInstallOpen(true)}
            />
          </TabsContent>

          <TabsContent value="runtime" className="mt-4">
            <ConnectionsLogsTab running={status.mihomo.running} />
          </TabsContent>
        </Tabs>
      ) : loading ? (
        <div className="flex items-center justify-center gap-2 rounded-xl border border-dashed py-16 text-muted-foreground text-sm">
          <Loader2Icon className="size-4 animate-spin" />
          正在加载网络代理状态…
        </div>
      ) : null}

      <InstallKernelDialog
        open={installOpen}
        onOpenChange={setInstallOpen}
        binaryFound={binaryFound}
        onInstalled={() => {
          notifyProxyChanged();
          void loadAll();
        }}
      />
    </div>
  );
}
