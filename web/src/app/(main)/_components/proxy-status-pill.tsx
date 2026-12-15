"use client";

import * as React from "react";

import Link from "next/link";

import {
  AlertTriangleIcon,
  ArrowRightIcon,
  GlobeIcon,
  Loader2Icon,
  PlayIcon,
  SquareIcon,
} from "lucide-react";
import { toast } from "sonner";

import { Badge } from "@/components/ui/badge";
import { Button } from "@/components/ui/button";
import { Label } from "@/components/ui/label";
import { Popover, PopoverContent, PopoverTrigger } from "@/components/ui/popover";
import { Separator } from "@/components/ui/separator";
import { Switch } from "@/components/ui/switch";
import { api } from "@/lib/api";
import { notifyProxyChanged, PROXY_CHANGED_EVENT } from "@/lib/proxy-utils";
import type { MihomoMode, ProxyConfigResponse, ProxyStatus } from "@/lib/types";
import { cn } from "@/lib/utils";

const MODES: { value: MihomoMode; label: string }[] = [
  { value: "rule", label: "Rule" },
  { value: "global", label: "Global" },
  { value: "direct", label: "Direct" },
];

function modeLabel(mode: string | undefined): string {
  if (mode === "global") return "Global";
  if (mode === "direct") return "Direct";
  return "Rule";
}

export function ProxyStatusPill() {
  const [open, setOpen] = React.useState(false);
  const [status, setStatus] = React.useState<ProxyStatus | null>(null);
  const [config, setConfig] = React.useState<ProxyConfigResponse | null>(null);
  const [busy, setBusy] = React.useState(false);

  const load = React.useCallback(async () => {
    try {
      const [st, cfg] = await Promise.all([api.proxyStatus(), api.proxyConfig()]);
      setStatus(st);
      setConfig(cfg);
    } catch {
      // 顶栏静默，避免未登录或网络抖动时反复弹窗
    }
  }, []);

  React.useEffect(() => {
    void load();
    const onChanged = () => {
      void load();
    };
    window.addEventListener(PROXY_CHANGED_EVENT, onChanged);
    return () => window.removeEventListener(PROXY_CHANGED_EVENT, onChanged);
  }, [load]);

  const handleOpenChange = (next: boolean) => {
    setOpen(next);
    if (next) {
      void load();
    }
  };

  if (!status) return null;

  const running = status.mihomo.running;
  const egress = status.egress_mode;
  const conflicts = status.conflicts ?? [];
  const severeConflicts = conflicts.filter((c) => c.severity === "error" || c.severity === "warning");

  let dotClass = "bg-muted-foreground/60";
  let pillText = "直连";
  let pillClass = "border-border bg-muted/40 text-muted-foreground hover:bg-muted/70";

  if (egress === "mihomo") {
    if (running) {
      dotClass = "bg-emerald-500";
      pillText = `Mihomo · ${modeLabel(status.mihomo.mode)}`;
      pillClass =
        "border-emerald-500/30 bg-emerald-500/10 text-emerald-700 hover:bg-emerald-500/15 dark:text-emerald-300";
    } else {
      dotClass = "bg-amber-500";
      pillText = status.mihomo.binary_found ? "Mihomo · 已停止" : "Mihomo · 未安装";
      pillClass =
        "border-amber-500/30 bg-amber-500/10 text-amber-700 hover:bg-amber-500/15 dark:text-amber-300";
    }
  } else if (egress === "manual") {
    dotClass = "bg-blue-500";
    pillText = "外部代理";
    pillClass = "border-blue-500/30 bg-blue-500/10 text-blue-700 hover:bg-blue-500/15 dark:text-blue-300";
  }

  const toggleKernel = async () => {
    if (busy) return;
    setBusy(true);
    try {
      if (running) {
        await api.proxyMihomoStop();
        toast.success("Mihomo 内核已停止");
      } else {
        await api.proxyMihomoStart();
        toast.success("Mihomo 内核已启动");
      }
      notifyProxyChanged();
      await load();
    } catch (err) {
      toast.error(`操作失败：${(err as Error).message}`);
    } finally {
      setBusy(false);
    }
  };

  const switchMode = async (mode: MihomoMode) => {
    if (busy || status.mihomo.mode === mode) return;
    setBusy(true);
    try {
      if (running) {
        await api.proxyMihomoMode(mode);
      } else {
        await api.updateProxyConfig({ mihomo: { mode } });
      }
      notifyProxyChanged();
      await load();
      toast.success(`代理模式已切换为 ${mode.toUpperCase()}`);
    } catch (err) {
      toast.error(`切换模式失败：${(err as Error).message}`);
    } finally {
      setBusy(false);
    }
  };

  const toggleProxyLLM = async (checked: boolean) => {
    if (busy) return;
    setBusy(true);
    try {
      await api.updateProxyConfig({ mihomo: { proxy_llm: checked } });
      notifyProxyChanged();
      await load();
      toast.success(checked ? "已开启代理 LLM 供应商" : "已关闭代理 LLM 供应商");
    } catch (err) {
      toast.error(`更新失败：${(err as Error).message}`);
    } finally {
      setBusy(false);
    }
  };

  return (
    <Popover open={open} onOpenChange={handleOpenChange}>
      <PopoverTrigger asChild>
        <button
          type="button"
          title="网络代理状态与快捷控制"
          className={cn(
            "inline-flex h-7 items-center gap-1.5 rounded-full border px-2.5 font-medium text-xs transition-colors",
            pillClass,
          )}
        >
          <span className={cn("size-1.5 shrink-0 rounded-full", dotClass)} />
          <span className="hidden sm:inline">{pillText}</span>
          <GlobeIcon className="size-3.5 sm:hidden" />
          {conflicts.length > 0 && (
            <span
              className={cn(
                "inline-flex h-4 min-w-4 items-center justify-center rounded-full px-1 text-[10px] font-semibold tabular-nums",
                severeConflicts.length > 0
                  ? "bg-amber-500 text-white"
                  : "bg-sky-500/20 text-sky-700 dark:text-sky-300",
              )}
              title={`检测到 ${conflicts.length} 条代理诊断提示`}
            >
              {conflicts.length}
            </span>
          )}
        </button>
      </PopoverTrigger>

      <PopoverContent align="end" className="w-80 p-3">
        <div className="flex flex-col gap-3">
          {/* 头部状态 + 启停按钮 */}
          <div className="flex items-center justify-between gap-2">
            <div className="min-w-0">
              <p className="font-medium text-sm">网络代理状态</p>
              <p className="truncate text-muted-foreground text-xs">
                {egress === "mihomo"
                  ? running
                    ? `Mihomo 运行中 · :${status.mihomo.mixed_port || 17890}`
                    : status.mihomo.binary_found
                      ? "Mihomo 内核已停止"
                      : "未安装 Mihomo 内核"
                  : egress === "manual"
                    ? `外部代理：${status.global_proxy_masked || "未填写"}`
                    : "全局直连（屏蔽宿主机代理 env）"}
              </p>
            </div>
            <Button
              type="button"
              size="sm"
              variant={running ? "outline" : "default"}
              className={cn("h-7 shrink-0 px-2.5 text-xs", running && "text-destructive hover:text-destructive")}
              disabled={busy || (!running && !status.mihomo.binary_found)}
              onClick={() => void toggleKernel()}
            >
              {busy ? (
                <Loader2Icon className="size-3.5 animate-spin" />
              ) : running ? (
                <SquareIcon className="size-3" />
              ) : (
                <PlayIcon className="size-3" />
              )}
              {running ? "停止" : "启动"}
            </Button>
          </div>

          <Separator />

          {/* 模式快速切换 */}
          <div className="flex flex-col gap-1.5">
            <span className="text-muted-foreground text-xs">Mihomo 路由模式</span>
            <div className="grid grid-cols-3 gap-1 rounded-lg border bg-muted/40 p-0.5">
              {MODES.map((m) => {
                const active = (status.mihomo.mode ?? "rule") === m.value;
                return (
                  <button
                    key={m.value}
                    type="button"
                    disabled={busy}
                    onClick={() => void switchMode(m.value)}
                    className={cn(
                      "rounded-md py-1 font-medium text-xs transition-colors",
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
          </div>

          {/* 代理 LLM 供应商快捷开关 */}
          <div className="flex items-center justify-between gap-2 rounded-md border px-2.5 py-2">
            <div className="min-w-0">
              <Label htmlFor="pill-proxy-llm" className="text-xs font-medium">
                代理 LLM 供应商
              </Label>
              <p className="text-[11px] text-muted-foreground">影响「跟随全局」的模型配置</p>
            </div>
            <Switch
              id="pill-proxy-llm"
              checked={Boolean(config?.mihomo.proxy_llm)}
              disabled={busy || !config}
              onCheckedChange={(v) => void toggleProxyLLM(v)}
            />
          </div>

          {/* 冲突提示摘要 */}
          {conflicts.length > 0 && (
            <Link
              href="/system/proxy"
              onClick={() => setOpen(false)}
              className="flex items-center justify-between gap-2 rounded-md border border-amber-500/30 bg-amber-500/10 px-2.5 py-2 text-amber-700 text-xs transition-colors hover:bg-amber-500/15 dark:text-amber-300"
            >
              <span className="flex items-center gap-1.5">
                <AlertTriangleIcon className="size-3.5 shrink-0" />
                检测到 {conflicts.length} 项配置冲突 / 提示
              </span>
              <Badge variant="outline" className="border-amber-500/40 text-[10px]">
                查看
              </Badge>
            </Link>
          )}

          {/* 进入网络代理控制中心 */}
          <Link href="/system/proxy" onClick={() => setOpen(false)}>
            <Button type="button" variant="outline" size="sm" className="w-full justify-between text-xs">
              <span>进入网络代理控制中心</span>
              <ArrowRightIcon className="size-3.5" />
            </Button>
          </Link>
        </div>
      </PopoverContent>
    </Popover>
  );
}
