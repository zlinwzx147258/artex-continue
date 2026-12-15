"use client";

import * as React from "react";

import Link from "next/link";

import {
  AlertTriangleIcon,
  ArrowRightIcon,
  ExternalLinkIcon,
  GlobeIcon,
  LockIcon,
  NetworkIcon,
  RadioTowerIcon,
  SaveIcon,
  ServerIcon,
  ShieldAlertIcon,
  UnplugIcon,
} from "lucide-react";
import { toast } from "sonner";

import { Alert, AlertDescription, AlertTitle } from "@/components/ui/alert";
import { Badge } from "@/components/ui/badge";
import { Button } from "@/components/ui/button";
import { Card, CardContent, CardDescription, CardHeader, CardTitle } from "@/components/ui/card";
import { Input } from "@/components/ui/input";
import { Label } from "@/components/ui/label";
import { Switch } from "@/components/ui/switch";
import { Textarea } from "@/components/ui/textarea";
import { api } from "@/lib/api";
import {
  composeNoProxy,
  extractCustomNoProxy,
  LOCKED_NO_PROXY_HOSTS,
  notifyProxyChanged,
} from "@/lib/proxy-utils";
import type { EgressMode, MihomoConfig, ProxyConfigResponse, ProxyRouteEntry, ProxyStatus } from "@/lib/types";
import { cn } from "@/lib/utils";
import { usePreferencesStore } from "@/stores/preferences/preferences-provider";

function routeBadge(entry: ProxyRouteEntry | undefined) {
  const via = (entry?.via ?? "direct").toLowerCase();
  const target = entry?.target ?? "";
  if (via === "mihomo") {
    return (
      <Badge
        variant="outline"
        className="border-emerald-500/30 bg-emerald-500/10 text-emerald-600 dark:text-emerald-400"
        title={target || undefined}
      >
        经 Mihomo{target ? ` · ${target}` : ""}
      </Badge>
    );
  }
  if (via === "mitm+mihomo") {
    return (
      <Badge
        variant="outline"
        className="border-emerald-500/30 bg-emerald-500/10 text-emerald-600 dark:text-emerald-400"
        title={target || undefined}
      >
        MITM → Mihomo{target ? ` · ${target}` : ""}
      </Badge>
    );
  }
  if (via === "mitm+manual") {
    return (
      <Badge
        variant="outline"
        className="border-blue-500/30 bg-blue-500/10 text-blue-600 dark:text-blue-400"
        title={target || undefined}
      >
        MITM → 外部代理{target ? ` · ${target}` : ""}
      </Badge>
    );
  }
  if (via === "mitm" || via.startsWith("mitm+")) {
    return (
      <Badge
        variant="outline"
        className="border-sky-500/30 bg-sky-500/10 text-sky-600 dark:text-sky-400"
        title={target || undefined}
      >
        MITM 录制{target ? ` · ${target}` : ""}
      </Badge>
    );
  }
  if (via === "manual" || via === "custom") {
    return (
      <Badge
        variant="outline"
        className="border-blue-500/30 bg-blue-500/10 text-blue-600 dark:text-blue-400"
        title={target || undefined}
      >
        外部代理{target ? ` · ${target}` : ""}
      </Badge>
    );
  }
  return (
    <Badge variant="outline" className="text-muted-foreground" title={target || undefined}>
      直连
    </Badge>
  );
}

interface SubsystemItem {
  key: keyof Pick<
    MihomoConfig,
    | "proxy_workers"
    | "proxy_llm"
    | "proxy_web_search"
    | "proxy_self_update"
    | "proxy_mcp_remote"
    | "proxy_notify"
    | "proxy_enrich_dns"
  >;
  routeKey: keyof ProxyStatus["routes"];
  title: string;
  defaultHint?: string;
  description: React.ReactNode;
  extra?: React.ReactNode;
}

export function RoutingTab({
  status,
  config,
  onUpdated,
  onOpenInstall,
}: {
  status: ProxyStatus;
  config: ProxyConfigResponse;
  onUpdated: () => Promise<void>;
  onOpenInstall: () => void;
}) {
  const workMode = usePreferencesStore((s) => s.workMode);
  const [savingMode, setSavingMode] = React.useState(false);
  const [globalProxyInput, setGlobalProxyInput] = React.useState(config.global_proxy ?? "");
  const [savingGlobalProxy, setSavingGlobalProxy] = React.useState(false);
  const [customNoProxy, setCustomNoProxy] = React.useState(() => extractCustomNoProxy(config.no_proxy));
  const [savingNoProxy, setSavingNoProxy] = React.useState(false);
  const [savingKey, setSavingKey] = React.useState<string | null>(null);

  React.useEffect(() => {
    setGlobalProxyInput(config.global_proxy ?? "");
    setCustomNoProxy(extractCustomNoProxy(config.no_proxy));
  }, [config.global_proxy, config.no_proxy]);

  const egressMode = config.egress_mode;
  const mihomoCfg = config.mihomo;

  const selectEgressMode = async (mode: EgressMode) => {
    if (savingMode || mode === egressMode) return;
    setSavingMode(true);
    try {
      await api.updateProxyConfig({
        egress_mode: mode,
        mihomo: { enabled: mode === "mihomo" },
      });
      notifyProxyChanged();
      await onUpdated();
      const label =
        mode === "mihomo" ? "Mihomo 内核托管" : mode === "manual" ? "外部自定义代理" : "全部直连";
      toast.success(`出网模式已切换为「${label}」`);
    } catch (err) {
      toast.error(`切换出网模式失败：${(err as Error).message}`);
    } finally {
      setSavingMode(false);
    }
  };

  const saveManualProxy = async () => {
    setSavingGlobalProxy(true);
    try {
      await api.updateProxyConfig({
        egress_mode: "manual",
        global_proxy: globalProxyInput.trim(),
      });
      notifyProxyChanged();
      await onUpdated();
      toast.success(globalProxyInput.trim() ? "已保存外部自定义代理" : "已清空外部代理地址");
    } catch (err) {
      toast.error(`保存代理失败：${(err as Error).message}`);
    } finally {
      setSavingGlobalProxy(false);
    }
  };

  const toggleMihomoFlag = async (key: keyof MihomoConfig, next: boolean, label: string) => {
    setSavingKey(String(key));
    try {
      await api.updateProxyConfig({
        mihomo: { [key]: next },
      });
      notifyProxyChanged();
      await onUpdated();
      toast.success(`${label}${next ? "已开启" : "已关闭"}`);
    } catch (err) {
      toast.error(`更新「${label}」失败：${(err as Error).message}`);
    } finally {
      setSavingKey(null);
    }
  };

  const saveNoProxy = async () => {
    setSavingNoProxy(true);
    try {
      await api.updateProxyConfig({
        no_proxy: composeNoProxy(customNoProxy),
      });
      notifyProxyChanged();
      await onUpdated();
      toast.success("已更新全局绕过列表 (NO_PROXY)");
    } catch (err) {
      toast.error(`保存绕过列表失败：${(err as Error).message}`);
    } finally {
      setSavingNoProxy(false);
    }
  };

  // 实时拓扑链路计算
  const mitmInPath = workMode === "security" && status.traffic_capture;
  const mitmPortLabel = status.mitm_proxy_addr
    ? status.mitm_proxy_addr.replace(/^https?:\/\//, "")
    : "127.0.0.1:8788";
  const mihomoPort = status.mihomo.mixed_port || mihomoCfg.mixed_port || 17890;

  const egressNodeLabel = (() => {
    if (egressMode === "mihomo") {
      if (!status.mihomo.running) return `Mihomo (:${mihomoPort} · 未运行)`;
      if (!mihomoCfg.proxy_workers) return "直连（Worker 接管已关）";
      return `Mihomo (:${mihomoPort} · ${status.mihomo.mode.toUpperCase()})`;
    }
    if (egressMode === "manual") {
      return status.global_proxy_masked ? `外部代理 (${status.global_proxy_masked})` : "外部代理（未填写）";
    }
    return "直连（禁用宿主机 env 漂移）";
  })();

  const finalHopLabel =
    egressMode === "mihomo" && status.mihomo.running && mihomoCfg.proxy_workers
      ? "代理节点 / 规则分流"
      : egressMode === "manual" && status.global_proxy_masked
        ? "上游代理出网"
        : "目标网络";

  const subsystems: SubsystemItem[] = [
    {
      key: "proxy_workers",
      routeKey: "workers",
      title: "接管 Worker 全部进出流量",
      defaultHint: "默认开启",
      description:
        "涵盖 Bash / PowerShell / PTY 交互式终端、WebFetch、浏览器 MCP（自动同步参数与 NO_PROXY）、资产探测与自定义脚本工具。",
    },
    {
      key: "proxy_llm",
      routeKey: "llm_default",
      title: "代理 LLM 供应商",
      defaultHint: "默认关闭",
      description: (
        <>
          控制所有策略为「跟随全局」的 LLM 模型配置。本地回环端点（如 <code>127.0.0.1</code> / <code>localhost</code>
          的 Ollama、vLLM）<b>自动豁免直连</b>；可在{" "}
          <Link href="/system/llm" className="text-primary underline underline-offset-2">
            LLM 配置页
          </Link>{" "}
          为单个模型覆盖「强制直连」或「自定义代理」。
        </>
      ),
    },
    {
      key: "proxy_web_search",
      routeKey: "web_search",
      title: "接管网络搜索 (web_search)",
      defaultHint: "默认开启",
      description: (
        <>
          供 DuckDuckGo / Brave / Tavily 搜索端点使用（当{" "}
          <Link href="/system/settings" className="text-primary underline underline-offset-2">
            系统配置
          </Link>{" "}
          中搜索代理设为「跟随系统出口」时生效）。
        </>
      ),
    },
    {
      key: "proxy_self_update",
      routeKey: "self_update",
      title: "接管系统自动更新 (GitHub)",
      defaultHint: "默认开启",
      description: "用于版本检查与一键更新从 GitHub Release 拉取构建包。",
    },
    {
      key: "proxy_mcp_remote",
      routeKey: "mcp_remote",
      title: "接管远程 HTTP / SSE MCP",
      defaultHint: "默认关闭",
      description:
        "为远程 HTTP / SSE MCP 服务器（及 ScopeSentry 等外部数据源）注入出口代理；本地回环 MCP 始终受 NO_PROXY 保护。",
    },
    {
      key: "proxy_notify",
      routeKey: "notify",
      title: "接管通知推送 (Telegram / 海外 Webhook)",
      defaultHint: "默认关闭",
      description: "解决受限网络下 Telegram Bot 或海外 Webhook 投递超时，同时保留目标内网 SSRF 安全守卫。",
    },
    {
      key: "proxy_enrich_dns",
      routeKey: "enrich_dns",
      title: "接管资产 DNS 查询 (enrich)",
      defaultHint: "默认关闭",
      description: "将资产探测引擎（dnsx）的 DNS 解析指向 Mihomo 内置 DNS 监听端口。",
      extra:
        mihomoCfg.dns_port === 0 ? (
          <p className="mt-1 flex items-center gap-1.5 text-amber-600 text-xs dark:text-amber-400">
            <AlertTriangleIcon className="size-3.5 shrink-0" />
            <span>
              当前 <code>dns_port = 0</code>（DNS 服务未启用），开启后请前往「内核与订阅配置」设置非零 DNS 端口（如
              17853）以生效。
            </span>
          </p>
        ) : (
          <p className="mt-1 text-muted-foreground text-xs">
            当前 DNS 解析端点：<code>127.0.0.1:{mihomoCfg.dns_port}</code>
          </p>
        ),
    },
  ];

  return (
    <div className="flex flex-col gap-4 md:gap-6">
      {/* 顶部实时拓扑链路条 */}
      <Card>
        <CardHeader className="pb-3">
          <div className="flex flex-wrap items-center justify-between gap-2">
            <div>
              <CardTitle className="flex items-center gap-2 text-base">
                <NetworkIcon className="size-4" />
                当前实时流量拓扑
              </CardTitle>
              <CardDescription>
                按当前工作模式（{workMode === "security" ? "安全渗透模式" : "通用自主工作模式"}）与流量捕获状态实时计算
              </CardDescription>
            </div>
            {workMode === "general" && status.traffic_capture && (
              <Badge variant="outline" className="border-sky-500/30 bg-sky-500/10 text-sky-600 dark:text-sky-400">
                通用模式自动跳过 MITM 录制
              </Badge>
            )}
          </div>
        </CardHeader>
        <CardContent>
          <div className="flex flex-wrap items-center gap-2 rounded-lg border bg-muted/30 p-3 text-xs">
            <span className="inline-flex items-center gap-1.5 rounded-md border bg-background px-2.5 py-1.5 font-medium">
              Worker / 浏览器
            </span>
            <ArrowRightIcon className="size-3.5 text-muted-foreground" />
            {mitmInPath && (
              <>
                <span className="inline-flex items-center gap-1.5 rounded-md border border-sky-500/30 bg-sky-500/10 px-2.5 py-1.5 font-medium text-sky-700 dark:text-sky-300">
                  <RadioTowerIcon className="size-3.5" />
                  MITM 录制 ({mitmPortLabel})
                </span>
                <ArrowRightIcon className="size-3.5 text-muted-foreground" />
              </>
            )}
            <span
              className={cn(
                "inline-flex items-center gap-1.5 rounded-md border px-2.5 py-1.5 font-medium",
                egressMode === "mihomo" && status.mihomo.running
                  ? "border-emerald-500/30 bg-emerald-500/10 text-emerald-700 dark:text-emerald-300"
                  : egressMode === "manual"
                    ? "border-blue-500/30 bg-blue-500/10 text-blue-700 dark:text-blue-300"
                    : "bg-background text-muted-foreground",
              )}
            >
              <GlobeIcon className="size-3.5" />
              {egressNodeLabel}
            </span>
            <ArrowRightIcon className="size-3.5 text-muted-foreground" />
            <span className="inline-flex items-center gap-1.5 rounded-md border bg-background px-2.5 py-1.5 font-medium">
              {finalHopLabel}
            </span>
          </div>
        </CardContent>
      </Card>

      {/* 三选一互斥出口模式卡片 */}
      <Card>
        <CardHeader>
          <CardTitle className="text-base">出网出口模式（三选一互斥）</CardTitle>
          <CardDescription>
            全平台唯一出口真值源，消除多个代理输入框互相覆盖的歧义。切换后即时同步所有 Agent 与浏览器 MCP。
          </CardDescription>
        </CardHeader>
        <CardContent className="flex flex-col gap-4">
          <div className="grid grid-cols-1 gap-3 md:grid-cols-3">
            {/* Mihomo 内核托管 */}
            <button
              type="button"
              disabled={savingMode}
              onClick={() => void selectEgressMode("mihomo")}
              className={cn(
                "flex flex-col items-start gap-2 rounded-lg border p-4 text-left transition-colors",
                egressMode === "mihomo"
                  ? "border-emerald-500 bg-emerald-500/5 ring-1 ring-emerald-500/40"
                  : "hover:border-foreground/30 hover:bg-muted/30",
              )}
            >
              <div className="flex w-full items-center justify-between gap-2">
                <span className="flex items-center gap-2 font-medium text-sm">
                  <GlobeIcon className="size-4 text-emerald-600 dark:text-emerald-400" />
                  Mihomo 内核托管
                </span>
                {egressMode === "mihomo" && (
                  <Badge className="bg-emerald-600 text-white hover:bg-emerald-600">当前生效</Badge>
                )}
              </div>
              <p className="text-muted-foreground text-xs leading-relaxed">
                内置独立 Mihomo 混合端口（<code>127.0.0.1:{mihomoPort}</code>），支持规则分流、订阅拉取、策略组测速与按通道精细开关。
              </p>
            </button>

            {/* 外部自定义代理 */}
            <button
              type="button"
              disabled={savingMode}
              onClick={() => void selectEgressMode("manual")}
              className={cn(
                "flex flex-col items-start gap-2 rounded-lg border p-4 text-left transition-colors",
                egressMode === "manual"
                  ? "border-blue-500 bg-blue-500/5 ring-1 ring-blue-500/40"
                  : "hover:border-foreground/30 hover:bg-muted/30",
              )}
            >
              <div className="flex w-full items-center justify-between gap-2">
                <span className="flex items-center gap-2 font-medium text-sm">
                  <ServerIcon className="size-4 text-blue-600 dark:text-blue-400" />
                  外部自定义代理
                </span>
                {egressMode === "manual" && (
                  <Badge className="bg-blue-600 text-white hover:bg-blue-600">当前生效</Badge>
                )}
              </div>
              <p className="text-muted-foreground text-xs leading-relaxed">
                指向宿主机或外部代理服务器（<code>http / https / socks5 / socks5h</code>），适合已有独立代理或跳板机场景。
              </p>
            </button>

            {/* 直连 */}
            <button
              type="button"
              disabled={savingMode}
              onClick={() => void selectEgressMode("direct")}
              className={cn(
                "flex flex-col items-start gap-2 rounded-lg border p-4 text-left transition-colors",
                egressMode === "direct"
                  ? "border-foreground/60 bg-muted/50 ring-1 ring-foreground/30"
                  : "hover:border-foreground/30 hover:bg-muted/30",
              )}
            >
              <div className="flex w-full items-center justify-between gap-2">
                <span className="flex items-center gap-2 font-medium text-sm">
                  <UnplugIcon className="size-4 text-muted-foreground" />
                  直连
                </span>
                {egressMode === "direct" && <Badge variant="secondary">当前生效</Badge>}
              </div>
              <p className="text-muted-foreground text-xs leading-relaxed">
                所有通道默认直连出网，并显式清空子进程继承的宿主机 <code>HTTP_PROXY</code> / <code>ALL_PROXY</code>{" "}
                环境变量漂移。
              </p>
            </button>
          </div>

          {egressMode === "mihomo" && !status.mihomo.binary_found && (
            <Alert className="border-amber-500/40 bg-amber-500/10">
              <AlertTriangleIcon className="size-4 text-amber-600 dark:text-amber-400" />
              <AlertTitle className="text-sm">尚未检测到 Mihomo 内核</AlertTitle>
              <AlertDescription className="flex flex-wrap items-center justify-between gap-2 text-xs">
                <span>请先安装 Mihomo 二进制文件或在「内核与订阅配置」中指定已有路径，然后启动内核。</span>
                <Button type="button" size="sm" variant="outline" onClick={onOpenInstall}>
                  一键安装 Mihomo 内核
                </Button>
              </AlertDescription>
            </Alert>
          )}

          {/* 仅当选中外部自定义代理时才展开 global_proxy 输入框 */}
          {egressMode === "manual" && (
            <div className="flex flex-col gap-2 rounded-lg border border-blue-500/30 bg-blue-500/5 p-4">
              <Label htmlFor="manual-global-proxy" className="text-sm font-medium">
                外部代理地址（global_proxy）
              </Label>
              <div className="flex items-center gap-2">
                <Input
                  id="manual-global-proxy"
                  className="font-mono text-xs"
                  autoComplete="off"
                  placeholder="http://127.0.0.1:7890 或 socks5h://user:pass@host:1080"
                  value={globalProxyInput}
                  disabled={savingGlobalProxy}
                  onChange={(e) => setGlobalProxyInput(e.target.value)}
                />
                <Button type="button" disabled={savingGlobalProxy} onClick={() => void saveManualProxy()}>
                  <SaveIcon className="size-4" />
                  保存
                </Button>
              </div>
              <p className="text-muted-foreground text-xs">
                支持 <code>http</code> / <code>https</code> / <code>socks5</code> / <code>socks5h</code>。若带{" "}
                <code>user:pass@</code> 认证，注意 Chromium 浏览器 MCP 原生不支持内嵌代理认证，此时推荐切换为本地 Mihomo
                无认证混合端口中转。
              </p>
            </div>
          )}
        </CardContent>
      </Card>

      {/* 分通道接管开关矩阵 */}
      <Card>
        <CardHeader>
          <div className="flex flex-wrap items-center justify-between gap-2">
            <div>
              <CardTitle className="text-base">分通道流量接管开关</CardTitle>
              <CardDescription>
                精细控制哪些 ARTEX 子系统走 Mihomo 代理，避免误把国内直连模型或本地服务拖入海外节点。
              </CardDescription>
            </div>
            <Link href="/system/llm">
              <Button variant="outline" size="sm">
                查看 LLM 独立代理策略
                <ExternalLinkIcon className="size-3.5" />
              </Button>
            </Link>
          </div>
        </CardHeader>
        <CardContent className="flex flex-col divide-y">
          {subsystems.map((item) => {
            const checked = Boolean(mihomoCfg[item.key]);
            const route = status.routes?.[item.routeKey];
            const busy = savingKey === item.key;
            return (
              <div key={item.key} className="flex flex-col gap-2 py-3.5 first:pt-0 last:pb-0 sm:flex-row sm:items-center sm:justify-between sm:gap-4">
                <div className="min-w-0 flex-1">
                  <div className="flex flex-wrap items-center gap-2">
                    <Label htmlFor={`switch-${item.key}`} className="font-medium text-sm">
                      {item.title}
                    </Label>
                    {item.defaultHint && (
                      <span className="text-muted-foreground text-xs">({item.defaultHint})</span>
                    )}
                    {routeBadge(route)}
                  </div>
                  <p className="mt-1 text-muted-foreground text-xs leading-relaxed">{item.description}</p>
                  {item.extra}
                </div>
                <Switch
                  id={`switch-${item.key}`}
                  checked={checked}
                  disabled={busy}
                  onCheckedChange={(v) => void toggleMihomoFlag(item.key, v, item.title)}
                />
              </div>
            );
          })}

          {/* 高级选项：TUN 透明代理 */}
          <div className="mt-2 pt-4">
            <div className="flex flex-col gap-3 rounded-lg border border-amber-500/30 bg-amber-500/5 p-3.5">
              <div className="flex items-start justify-between gap-4">
                <div className="min-w-0 flex-1">
                  <div className="flex flex-wrap items-center gap-2">
                    <ShieldAlertIcon className="size-4 text-amber-600 dark:text-amber-400" />
                    <Label htmlFor="switch-tun-enabled" className="font-medium text-sm">
                      高级选项：TUN 透明代理模式（接管原生 TCP / UDP / ICMP）
                    </Label>
                    <Badge variant="outline" className="border-amber-500/40 text-amber-600 dark:text-amber-400">
                      默认关闭
                    </Badge>
                  </div>
                  <p className="mt-1 text-muted-foreground text-xs leading-relaxed">
                    开启后 Mihomo 创建虚拟网卡接管不识别 <code>HTTP_PROXY</code> 的底层网络工具（如 nmap / 原生 UDP / ICMP）。
                  </p>
                </div>
                <Switch
                  id="switch-tun-enabled"
                  checked={Boolean(mihomoCfg.tun_enabled)}
                  disabled={savingKey === "tun_enabled"}
                  onCheckedChange={(v) => void toggleMihomoFlag("tun_enabled", v, "TUN 透明代理模式")}
                />
              </div>
              <div className="rounded-md border border-amber-500/20 bg-background/70 p-2.5 text-muted-foreground text-xs leading-relaxed">
                <b className="text-foreground">平台与权限提示：</b>
                Windows 下需要<b>管理员权限</b>并依赖 <code>wintun.dll</code>（若启用了低完整性进程沙箱{" "}
                <code>integrity: &quot;low&quot;</code> 则无法创建 TUN 网卡）；Linux/macOS 需要 <code>CAP_NET_ADMIN</code>{" "}
                或 root 权限。ARTEX 会自动为本地监听端口与 <code>NO_PROXY</code> 回环段保留豁免规则，防止管理界面与数据库流量回环。
              </div>
            </div>
          </div>
        </CardContent>
      </Card>

      {/* 统一 NO_PROXY / 绕过列表编辑器 */}
      <Card>
        <CardHeader>
          <CardTitle className="text-base">全局绕过列表（NO_PROXY）</CardTitle>
          <CardDescription>
            统一注入到 Worker 环境变量、浏览器 MCP <code>--proxy-bypass</code>、MITM 上游以及 Go HTTP 客户端与 Mihomo
            直连前置规则中。
          </CardDescription>
        </CardHeader>
        <CardContent className="flex flex-col gap-3">
          <div className="flex flex-wrap items-center gap-2">
            <span className="text-muted-foreground text-xs">内置强制保护（不可移除）：</span>
            {LOCKED_NO_PROXY_HOSTS.map((host) => (
              <Badge key={host} variant="secondary" className="gap-1 font-mono text-xs">
                <LockIcon className="size-3 text-muted-foreground" />
                {host}
              </Badge>
            ))}
          </div>

          <div className="grid gap-2">
            <Label htmlFor="no-proxy-extra" className="text-xs text-muted-foreground">
              自定义绕过主机 / 域名后缀 / CIDR（逗号、分号或换行分隔）
            </Label>
            <Textarea
              id="no-proxy-extra"
              className="font-mono text-xs"
              rows={3}
              placeholder={"*.local, 10.0.0.0/8, 192.168.0.0/16, git.corp.internal"}
              value={customNoProxy}
              disabled={savingNoProxy}
              onChange={(e) => setCustomNoProxy(e.target.value)}
            />
          </div>

          <div className="flex items-center justify-between gap-2">
            <p className="text-muted-foreground text-xs">
              例如内网靶场网段、私有 Git 仓库或本地开发服务，避免流量误走代理或触发回环死循环。
            </p>
            <Button type="button" size="sm" disabled={savingNoProxy} onClick={() => void saveNoProxy()}>
              <SaveIcon className="size-3.5" />
              保存绕过列表
            </Button>
          </div>
        </CardContent>
      </Card>
    </div>
  );
}
