"use client";

import * as React from "react";

import { CheckCircle2Icon, GaugeIcon, Loader2Icon, RefreshCwIcon, SearchIcon, ZapIcon } from "lucide-react";
import { toast } from "sonner";

import { Badge } from "@/components/ui/badge";
import { Button } from "@/components/ui/button";
import { Card, CardContent, CardDescription, CardHeader, CardTitle } from "@/components/ui/card";
import { Input } from "@/components/ui/input";
import { api } from "@/lib/api";
import { delayBadgeTone, getProxyDelay, notifyProxyChanged } from "@/lib/proxy-utils";
import type { ProxiesResponse, ProxyItem } from "@/lib/types";
import { cn } from "@/lib/utils";

export function ProxiesTab({ running }: { running: boolean }) {
  const [data, setData] = React.useState<ProxiesResponse | null>(null);
  const [loading, setLoading] = React.useState(false);
  const [error, setError] = React.useState("");
  const [query, setQuery] = React.useState("");
  const [selectingKey, setSelectingKey] = React.useState<string | null>(null);
  const [testingGroup, setTestingGroup] = React.useState<string | null>(null);
  const [testingNode, setTestingNode] = React.useState<string | null>(null);
  const [liveDelays, setLiveDelays] = React.useState<Record<string, number>>({});

  const load = React.useCallback(async () => {
    if (!running) {
      setData(null);
      setError("");
      return;
    }
    setLoading(true);
    setError("");
    try {
      const res = await api.proxyMihomoProxies();
      setData(res);
    } catch (err) {
      setError((err as Error).message);
    } finally {
      setLoading(false);
    }
  }, [running]);

  React.useEffect(() => {
    void load();
  }, [load]);

  const selectNode = async (group: string, node: string) => {
    const key = `${group}::${node}`;
    setSelectingKey(key);
    try {
      await api.proxyMihomoSelect(group, node);
      toast.success(`策略组「${group}」已切换为 ${node}`);
      notifyProxyChanged();
      await load();
    } catch (err) {
      toast.error(`切换节点失败：${(err as Error).message}`);
    } finally {
      setSelectingKey(null);
    }
  };

  const testGroupDelay = async (groupName: string) => {
    setTestingGroup(groupName);
    try {
      const res = await api.proxyMihomoDelay({ group: groupName });
      if (res.delays) {
        setLiveDelays((prev) => ({ ...prev, ...res.delays }));
      }
      toast.success(`策略组「${groupName}」测速完成`);
      await load();
    } catch (err) {
      toast.error(`策略组测速失败：${(err as Error).message}`);
    } finally {
      setTestingGroup(null);
    }
  };

  const testNodeDelay = async (nodeName: string) => {
    setTestingNode(nodeName);
    try {
      const res = await api.proxyMihomoDelay({ name: nodeName });
      const delayMs = res.delay_ms ?? 0;
      setLiveDelays((prev) => ({ ...prev, [nodeName]: delayMs }));
      if (delayMs > 0) {
        toast.success(`${nodeName}：${delayMs} ms`);
      } else {
        toast.warning(res.error ? `${nodeName} 测速失败：${res.error}` : `${nodeName} 测速超时或不可达`);
      }
    } catch (err) {
      setLiveDelays((prev) => ({ ...prev, [nodeName]: 0 }));
      toast.error(`${nodeName} 测速失败：${(err as Error).message}`);
    } finally {
      setTestingNode(null);
    }
  };

  if (!running) {
    return (
      <Card>
        <CardContent className="flex flex-col items-center justify-center gap-2 py-12 text-center">
          <GaugeIcon className="size-8 text-muted-foreground/60" />
          <p className="font-medium text-sm">Mihomo 内核当前未运行</p>
          <p className="text-muted-foreground text-xs">
            请先在页面顶部启动 Mihomo 内核，即可查看策略组、切换出口节点并进行延迟测速。
          </p>
        </CardContent>
      </Card>
    );
  }

  const needle = query.trim().toLowerCase();
  const groups = data?.groups ?? [];
  const allNodes = data?.nodes ?? [];
  const proxyMap = data?.proxies ?? {};

  const resolveDelay = (name: string): number | null => {
    if (Object.hasOwn(liveDelays, name)) {
      return liveDelays[name];
    }
    return getProxyDelay(proxyMap[name]);
  };

  return (
    <div className="flex flex-col gap-4">
      <div className="flex flex-wrap items-center justify-between gap-2">
        <div className="relative w-full max-w-sm">
          <SearchIcon className="pointer-events-none absolute top-1/2 left-2.5 size-4 -translate-y-1/2 text-muted-foreground" />
          <Input
            className="pl-8"
            placeholder="搜索策略组或节点名称…"
            value={query}
            onChange={(e) => setQuery(e.target.value)}
          />
        </div>
        <div className="flex items-center gap-2">
          <span className="text-muted-foreground text-xs">
            {groups.length} 个策略组 · {allNodes.length} 个节点
          </span>
          <Button type="button" size="sm" variant="outline" disabled={loading} onClick={() => void load()}>
            <RefreshCwIcon className={cn("size-3.5", loading && "animate-spin")} />
            刷新
          </Button>
        </div>
      </div>

      {error && (
        <Card className="border-destructive/40 bg-destructive/5">
          <CardContent className="py-4 text-destructive text-sm">加载策略组失败：{error}</CardContent>
        </Card>
      )}

      {!loading && !error && groups.length === 0 && allNodes.length === 0 && (
        <Card>
          <CardContent className="py-10 text-center text-muted-foreground text-sm">
            当前配置下暂无可用策略组或节点，请前往「内核与订阅配置」导入订阅、编写 YAML 或添加快捷节点。
          </CardContent>
        </Card>
      )}

      {groups.map((group) => {
        const members = (group.all ?? []).filter((n) => {
          if (!needle) return true;
          return group.name.toLowerCase().includes(needle) || n.toLowerCase().includes(needle);
        });
        if (needle && members.length === 0 && !group.name.toLowerCase().includes(needle)) {
          return null;
        }
        const isTestingThisGroup = testingGroup === group.name;
        const canManuallySelect = group.type.toLowerCase() === "selector" || group.type.toLowerCase() === "fallback";

        return (
          <Card key={group.name}>
            <CardHeader className="pb-3">
              <div className="flex flex-wrap items-center justify-between gap-2">
                <div className="flex flex-wrap items-center gap-2">
                  <CardTitle className="text-base">{group.name}</CardTitle>
                  <Badge variant="outline" className="font-mono text-xs">
                    {group.type}
                  </Badge>
                  {group.now && (
                    <Badge className="bg-emerald-600/15 text-emerald-700 hover:bg-emerald-600/15 dark:text-emerald-300">
                      当前：{group.now}
                    </Badge>
                  )}
                </div>
                <Button
                  type="button"
                  size="sm"
                  variant="outline"
                  disabled={isTestingThisGroup}
                  onClick={() => void testGroupDelay(group.name)}
                >
                  {isTestingThisGroup ? (
                    <Loader2Icon className="size-3.5 animate-spin" />
                  ) : (
                    <ZapIcon className="size-3.5" />
                  )}
                  {isTestingThisGroup ? "测速中…" : "全部测速"}
                </Button>
              </div>
              <CardDescription className="text-xs">
                共 {group.all?.length ?? 0} 个候选节点
                {canManuallySelect ? " · 点击节点卡片即时切换" : " · 自动策略组（由内核按延迟/规则自动选择）"}
              </CardDescription>
            </CardHeader>
            <CardContent>
              <div className="grid grid-cols-1 gap-2.5 sm:grid-cols-2 lg:grid-cols-3 xl:grid-cols-4">
                {members.map((nodeName) => {
                  const nodeMeta: ProxyItem | undefined = proxyMap[nodeName];
                  const isActive = group.now === nodeName;
                  const delay = resolveDelay(nodeName);
                  const tone = delayBadgeTone(delay);
                  const busySelect = selectingKey === `${group.name}::${nodeName}`;
                  const busyPing = testingNode === nodeName;

                  return (
                    <div
                      key={`${group.name}-${nodeName}`}
                      className={cn(
                        "group flex flex-col justify-between gap-2 rounded-lg border p-3 transition-colors",
                        isActive
                          ? "border-emerald-500/60 bg-emerald-500/5"
                          : "hover:border-foreground/30 hover:bg-muted/30",
                      )}
                    >
                      <button
                        type="button"
                        disabled={busySelect}
                        onClick={() => void selectNode(group.name, nodeName)}
                        className="flex w-full flex-col gap-1 text-left"
                      >
                        <div className="flex items-start justify-between gap-2">
                          <span className="line-clamp-2 break-all font-medium text-xs leading-snug">{nodeName}</span>
                          {isActive && (
                            <CheckCircle2Icon className="size-4 shrink-0 text-emerald-600 dark:text-emerald-400" />
                          )}
                        </div>
                        <div className="flex flex-wrap items-center gap-1.5">
                          {nodeMeta?.type && (
                            <span className="rounded bg-muted px-1.5 py-0.5 font-mono text-[10px] text-muted-foreground">
                              {nodeMeta.type}
                            </span>
                          )}
                          {nodeMeta?.udp && (
                            <span className="rounded bg-muted px-1.5 py-0.5 font-mono text-[10px] text-muted-foreground">
                              UDP
                            </span>
                          )}
                        </div>
                      </button>

                      <div className="flex items-center justify-between gap-2 border-t pt-2">
                        <Badge variant="outline" className={cn("px-1.5 py-0 text-[11px] tabular-nums", tone.className)}>
                          {tone.label}
                        </Badge>
                        <Button
                          type="button"
                          variant="ghost"
                          size="sm"
                          className="h-6 px-2 text-xs text-muted-foreground"
                          disabled={busyPing}
                          onClick={() => void testNodeDelay(nodeName)}
                        >
                          {busyPing ? <Loader2Icon className="size-3 animate-spin" /> : "测速"}
                        </Button>
                      </div>
                    </div>
                  );
                })}
              </div>
            </CardContent>
          </Card>
        );
      })}

      {groups.length === 0 && allNodes.length > 0 && (
        <Card>
          <CardHeader>
            <CardTitle className="text-base">可用节点</CardTitle>
          </CardHeader>
          <CardContent>
            <div className="grid grid-cols-1 gap-2.5 sm:grid-cols-2 lg:grid-cols-3 xl:grid-cols-4">
              {allNodes
                .filter((n) => !needle || n.name.toLowerCase().includes(needle))
                .map((node) => {
                  const delay = resolveDelay(node.name);
                  const tone = delayBadgeTone(delay);
                  const busyPing = testingNode === node.name;
                  return (
                    <div key={node.name} className="flex flex-col justify-between gap-2 rounded-lg border p-3">
                      <div>
                        <p className="break-all font-medium text-xs">{node.name}</p>
                        <p className="mt-1 font-mono text-[10px] text-muted-foreground">
                          {node.type}
                          {node.udp ? " · UDP" : ""}
                        </p>
                      </div>
                      <div className="flex items-center justify-between border-t pt-2">
                        <Badge variant="outline" className={cn("px-1.5 py-0 text-[11px] tabular-nums", tone.className)}>
                          {tone.label}
                        </Badge>
                        <Button
                          type="button"
                          variant="ghost"
                          size="sm"
                          className="h-6 px-2 text-xs text-muted-foreground"
                          disabled={busyPing}
                          onClick={() => void testNodeDelay(node.name)}
                        >
                          {busyPing ? <Loader2Icon className="size-3 animate-spin" /> : "测速"}
                        </Button>
                      </div>
                    </div>
                  );
                })}
            </div>
          </CardContent>
        </Card>
      )}
    </div>
  );
}
