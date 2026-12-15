"use client";

import * as React from "react";

import {
  ActivityIcon,
  ArrowDownIcon,
  ArrowUpIcon,
  RefreshCwIcon,
  ScrollTextIcon,
  SearchIcon,
  XCircleIcon,
  XIcon,
} from "lucide-react";
import { toast } from "sonner";

import { Badge } from "@/components/ui/badge";
import { Button } from "@/components/ui/button";
import { Card, CardContent, CardDescription, CardHeader, CardTitle } from "@/components/ui/card";
import { Input } from "@/components/ui/input";
import { Label } from "@/components/ui/label";
import { Select, SelectContent, SelectItem, SelectTrigger, SelectValue } from "@/components/ui/select";
import { Switch } from "@/components/ui/switch";
import { Table, TableBody, TableCell, TableHead, TableHeader, TableRow } from "@/components/ui/table";
import { api } from "@/lib/api";
import { formatBytes } from "@/lib/proxy-utils";
import type { MihomoConnectionsResponse, MihomoLogEntry } from "@/lib/types";
import { cn } from "@/lib/utils";

function logLevelKey(entry: MihomoLogEntry): string {
  const raw = (entry.level ?? entry.stream ?? "info").toLowerCase();
  if (raw.includes("err") || raw === "stderr") return "error";
  if (raw.includes("warn")) return "warning";
  if (raw.includes("debug")) return "debug";
  if (raw === "service" || entry.stream?.toLowerCase() === "service") return "service";
  return "info";
}

function logBadgeClass(level: string): string {
  switch (level) {
    case "error":
      return "border-destructive/40 bg-destructive/10 text-destructive";
    case "warning":
      return "border-amber-500/40 bg-amber-500/10 text-amber-600 dark:text-amber-400";
    case "service":
      return "border-sky-500/40 bg-sky-500/10 text-sky-600 dark:text-sky-400";
    case "debug":
      return "border-border bg-muted text-muted-foreground";
    default:
      return "border-emerald-500/30 bg-emerald-500/10 text-emerald-600 dark:text-emerald-400";
  }
}

export function ConnectionsLogsTab({ running }: { running: boolean }) {
  const [connData, setConnData] = React.useState<MihomoConnectionsResponse>({
    uploadTotal: 0,
    downloadTotal: 0,
    connections: [],
  });
  const [loadingConns, setLoadingConns] = React.useState(false);
  const [connQuery, setConnQuery] = React.useState("");
  const [autoRefresh, setAutoRefresh] = React.useState(true);
  const [closingId, setClosingId] = React.useState<string | null>(null);
  const [closingAll, setClosingAll] = React.useState(false);

  const [logs, setLogs] = React.useState<MihomoLogEntry[]>([]);
  const [loadingLogs, setLoadingLogs] = React.useState(false);
  const [logLevelFilter, setLogLevelFilter] = React.useState("all");
  const [logQuery, setLogQuery] = React.useState("");

  const loadConnections = React.useCallback(async () => {
    if (!running) {
      setConnData({ uploadTotal: 0, downloadTotal: 0, connections: [] });
      return;
    }
    setLoadingConns(true);
    try {
      const res = await api.proxyMihomoConnections();
      setConnData(res);
    } catch {
      /* ignore transient poll error */
    } finally {
      setLoadingConns(false);
    }
  }, [running]);

  const loadLogs = React.useCallback(async () => {
    setLoadingLogs(true);
    try {
      const list = await api.proxyMihomoLogs(200);
      setLogs(list);
    } catch (err) {
      toast.error(`读取内核日志失败：${(err as Error).message}`);
    } finally {
      setLoadingLogs(false);
    }
  }, []);

  React.useEffect(() => {
    void loadConnections();
    void loadLogs();
  }, [loadConnections, loadLogs]);

  React.useEffect(() => {
    if (!running || !autoRefresh) return;
    const timer = globalThis.setInterval(() => {
      void loadConnections();
    }, 3000);
    return () => globalThis.clearInterval(timer);
  }, [running, autoRefresh, loadConnections]);

  const closeOne = async (id: string) => {
    setClosingId(id);
    try {
      await api.proxyMihomoCloseConnection(id);
      await loadConnections();
    } catch (err) {
      toast.error(`关闭连接失败：${(err as Error).message}`);
    } finally {
      setClosingId(null);
    }
  };

  const closeAll = async () => {
    setClosingAll(true);
    try {
      await api.proxyMihomoCloseConnection();
      toast.success("已断开全部活跃连接");
      await loadConnections();
    } catch (err) {
      toast.error(`断开全部连接失败：${(err as Error).message}`);
    } finally {
      setClosingAll(false);
    }
  };

  const filteredConns = React.useMemo(() => {
    const q = connQuery.trim().toLowerCase();
    const list = connData.connections ?? [];
    if (!q) return list;
    return list.filter((c) => {
      const hay = [
        c.metadata.host,
        c.metadata.destinationIP,
        c.metadata.destinationPort,
        c.metadata.processPath ?? "",
        c.rule,
        c.rulePayload,
        ...(c.chains ?? []),
      ]
        .join(" ")
        .toLowerCase();
      return hay.includes(q);
    });
  }, [connData.connections, connQuery]);

  const filteredLogs = React.useMemo(() => {
    const q = logQuery.trim().toLowerCase();
    return logs.filter((entry) => {
      const lv = logLevelKey(entry);
      if (logLevelFilter === "service") {
        if (lv !== "service" && entry.stream?.toLowerCase() !== "service") return false;
      } else if (logLevelFilter !== "all" && lv !== logLevelFilter) {
        return false;
      }
      if (q && !entry.message.toLowerCase().includes(q)) return false;
      return true;
    });
  }, [logs, logLevelFilter, logQuery]);

  return (
    <div className="flex flex-col gap-4 md:gap-6">
      {/* 实时活跃连接表 */}
      <Card>
        <CardHeader className="pb-3">
          <div className="flex flex-wrap items-center justify-between gap-3">
            <div>
              <CardTitle className="flex items-center gap-2 text-base">
                <ActivityIcon className="size-4" />
                实时连接（{filteredConns.length}）
              </CardTitle>
              <CardDescription className="mt-1 flex flex-wrap items-center gap-3 text-xs">
                <span className="inline-flex items-center gap-1 tabular-nums">
                  <ArrowUpIcon className="size-3 text-sky-500" />
                  累计上传 {formatBytes(connData.uploadTotal)}
                </span>
                <span className="inline-flex items-center gap-1 tabular-nums">
                  <ArrowDownIcon className="size-3 text-emerald-500" />
                  累计下载 {formatBytes(connData.downloadTotal)}
                </span>
              </CardDescription>
            </div>

            <div className="flex flex-wrap items-center gap-2">
              <div className="relative w-52">
                <SearchIcon className="pointer-events-none absolute top-1/2 left-2.5 size-3.5 -translate-y-1/2 text-muted-foreground" />
                <Input
                  className="h-8 pl-8 text-xs"
                  placeholder="筛选 Host / 规则 / 链路…"
                  value={connQuery}
                  onChange={(e) => setConnQuery(e.target.value)}
                />
              </div>
              <div className="flex items-center gap-1.5 rounded-md border px-2.5 py-1">
                <Switch
                  id="conn-auto-refresh"
                  checked={autoRefresh}
                  disabled={!running}
                  onCheckedChange={setAutoRefresh}
                />
                <Label htmlFor="conn-auto-refresh" className="text-xs font-normal">
                  3s 自动刷新
                </Label>
              </div>
              <Button
                type="button"
                size="sm"
                variant="outline"
                disabled={!running || loadingConns}
                onClick={() => void loadConnections()}
              >
                <RefreshCwIcon className={cn("size-3.5", loadingConns && "animate-spin")} />
                刷新
              </Button>
              <Button
                type="button"
                size="sm"
                variant="outline"
                className="text-destructive hover:text-destructive"
                disabled={!running || closingAll || connData.connections.length === 0}
                onClick={() => void closeAll()}
              >
                <XCircleIcon className="size-3.5" />
                断开全部
              </Button>
            </div>
          </div>
        </CardHeader>
        <CardContent>
          {!running ? (
            <div className="rounded-lg border border-dashed py-8 text-center text-muted-foreground text-xs">
              Mihomo 内核未运行，暂无实时连接数据。
            </div>
          ) : (
            <div className="overflow-x-auto rounded-md border">
              <Table>
                <TableHeader>
                  <TableRow>
                    <TableHead>目标 / Host</TableHead>
                    <TableHead>命中规则</TableHead>
                    <TableHead>代理链路</TableHead>
                    <TableHead className="text-right">发送</TableHead>
                    <TableHead className="text-right">接收</TableHead>
                    <TableHead className="w-16 text-right">操作</TableHead>
                  </TableRow>
                </TableHeader>
                <TableBody>
                  {filteredConns.length === 0 ? (
                    <TableRow>
                      <TableCell colSpan={6} className="py-8 text-center text-muted-foreground text-xs">
                        当前无活跃连接
                      </TableCell>
                    </TableRow>
                  ) : (
                    filteredConns.map((c) => {
                      const targetHost = c.metadata.host || c.metadata.destinationIP || "未知目标";
                      const destPort = c.metadata.destinationPort ? `:${c.metadata.destinationPort}` : "";
                      const chainText = (c.chains ?? []).slice().reverse().join(" → ") || "DIRECT";
                      return (
                        <TableRow key={c.id}>
                          <TableCell className="max-w-[260px]">
                            <div className="truncate font-mono text-xs font-medium" title={`${targetHost}${destPort}`}>
                              {targetHost}
                              {destPort}
                            </div>
                            <div className="mt-0.5 flex flex-wrap items-center gap-1.5 text-[11px] text-muted-foreground">
                              <span className="uppercase">{c.metadata.network}</span>
                              {c.metadata.type && <span>· {c.metadata.type}</span>}
                              {c.metadata.processPath && (
                                <span className="truncate max-w-[160px]" title={c.metadata.processPath}>
                                  · {c.metadata.processPath}
                                </span>
                              )}
                            </div>
                          </TableCell>
                          <TableCell className="max-w-[180px]">
                            <div className="truncate font-mono text-xs">{c.rule || "MATCH"}</div>
                            {c.rulePayload && (
                              <div className="truncate font-mono text-[11px] text-muted-foreground">
                                {c.rulePayload}
                              </div>
                            )}
                          </TableCell>
                          <TableCell className="max-w-[220px]">
                            <span className="block truncate text-xs" title={chainText}>
                              {chainText}
                            </span>
                          </TableCell>
                          <TableCell className="text-right font-mono text-xs tabular-nums">
                            {formatBytes(c.upload)}
                          </TableCell>
                          <TableCell className="text-right font-mono text-xs tabular-nums">
                            {formatBytes(c.download)}
                          </TableCell>
                          <TableCell className="text-right">
                            <Button
                              type="button"
                              size="icon"
                              variant="ghost"
                              className="size-7 text-muted-foreground hover:text-destructive"
                              aria-label="关闭该连接"
                              disabled={closingId === c.id}
                              onClick={() => void closeOne(c.id)}
                            >
                              <XIcon className="size-3.5" />
                            </Button>
                          </TableCell>
                        </TableRow>
                      );
                    })
                  )}
                </TableBody>
              </Table>
            </div>
          )}
        </CardContent>
      </Card>

      {/* 内核日志面板 */}
      <Card>
        <CardHeader className="pb-3">
          <div className="flex flex-wrap items-center justify-between gap-2">
            <div>
              <CardTitle className="flex items-center gap-2 text-base">
                <ScrollTextIcon className="size-4" />
                内核日志（已自动脱敏）
              </CardTitle>
              <CardDescription className="text-xs">
                展示最近 200 条 Mihomo 进程与服务日志，敏感凭据与控制密钥已由后端脱敏。
              </CardDescription>
            </div>
            <div className="flex flex-wrap items-center gap-2">
              <Input
                className="h-8 w-44 text-xs"
                placeholder="关键字过滤…"
                value={logQuery}
                onChange={(e) => setLogQuery(e.target.value)}
              />
              <Select value={logLevelFilter} onValueChange={setLogLevelFilter}>
                <SelectTrigger className="h-8 w-28 text-xs">
                  <SelectValue />
                </SelectTrigger>
                <SelectContent>
                  <SelectItem value="all">全部级别</SelectItem>
                  <SelectItem value="error">Error</SelectItem>
                  <SelectItem value="warning">Warning</SelectItem>
                  <SelectItem value="info">Info</SelectItem>
                  <SelectItem value="service">Service</SelectItem>
                  <SelectItem value="debug">Debug</SelectItem>
                </SelectContent>
              </Select>
              <Button type="button" size="sm" variant="outline" disabled={loadingLogs} onClick={() => void loadLogs()}>
                <RefreshCwIcon className={cn("size-3.5", loadingLogs && "animate-spin")} />
                刷新日志
              </Button>
            </div>
          </div>
        </CardHeader>
        <CardContent>
          <div className="max-h-96 overflow-y-auto rounded-lg border bg-muted/20 p-2 font-mono text-xs">
            {filteredLogs.length === 0 ? (
              <div className="py-8 text-center text-muted-foreground">暂无匹配的内核日志</div>
            ) : (
              <div className="flex flex-col gap-1">
                {filteredLogs.map((entry, idx) => {
                  const lv = logLevelKey(entry);
                  const ts = entry.time ? entry.time.replace("T", " ").replace(/\.\d+Z?$/, "") : "";
                  return (
                    <div
                      key={`${entry.time}-${idx}`}
                      className="flex items-start gap-2 rounded px-2 py-1 hover:bg-muted/50"
                    >
                      <span className="shrink-0 text-[11px] text-muted-foreground tabular-nums">{ts}</span>
                      <Badge
                        variant="outline"
                        className={cn("h-4 shrink-0 px-1.5 text-[10px] uppercase", logBadgeClass(lv))}
                      >
                        {lv === "service" ? "service" : (entry.level ?? entry.stream ?? lv)}
                      </Badge>
                      <span className="min-w-0 flex-1 break-all leading-relaxed">{entry.message}</span>
                    </div>
                  );
                })}
              </div>
            )}
          </div>
        </CardContent>
      </Card>
    </div>
  );
}
