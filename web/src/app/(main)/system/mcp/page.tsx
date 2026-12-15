"use client";

import * as React from "react";

import Link from "next/link";

import { AlertTriangleIcon, InfoIcon, PlusIcon, RefreshCwIcon, ServerIcon, Trash2Icon } from "lucide-react";
import { toast } from "sonner";

import { Badge } from "@/components/ui/badge";
import { Button } from "@/components/ui/button";
import { Card, CardContent, CardHeader, CardTitle } from "@/components/ui/card";
import { Checkbox } from "@/components/ui/checkbox";
import { Input } from "@/components/ui/input";
import { Label } from "@/components/ui/label";
import { Sheet, SheetContent, SheetDescription, SheetHeader, SheetTitle } from "@/components/ui/sheet";
import { Switch } from "@/components/ui/switch";
import { Tabs, TabsContent, TabsList, TabsTrigger } from "@/components/ui/tabs";
import { Textarea } from "@/components/ui/textarea";
import { api } from "@/lib/api";
import { findManualProxyEnvKeys, findManualProxyEnvKeysInText } from "@/lib/proxy-utils";
import type { Agent, MCPServer, MCPTool } from "@/lib/types";

type Transport = "stdio" | "http" | "sse";
type FormState = {
  name: string;
  transport: Transport;
  command: string;
  args: string;
  url: string;
  env: string;
  insecure: boolean;
};
const emptyForm: FormState = {
  name: "",
  transport: "stdio",
  command: "",
  args: "",
  url: "",
  env: "",
  insecure: false,
};

export default function MCPPage() {
  const [servers, setServers] = React.useState<MCPServer[]>([]);
  const [agents, setAgents] = React.useState<Agent[]>([]);
  const [visibility, setVisibility] = React.useState<Record<number, string[]>>({});

  const [open, setOpen] = React.useState(false);
  const [editing, setEditing] = React.useState<MCPServer | null>(null); // null = add mode
  const [tab, setTab] = React.useState<"config" | "tools">("config");
  const [form, setForm] = React.useState<FormState>(emptyForm);
  const [saving, setSaving] = React.useState(false);
  const [tools, setTools] = React.useState<MCPTool[]>([]);
  const [toolsLoading, setToolsLoading] = React.useState(false);
  const [refreshing, setRefreshing] = React.useState(false);
  // 工具列表请求序号：在 A 的工具返回前切到 B（或对 A 点刷新后立刻打开 B）时，
  // A 的慢响应会覆盖 B 的 tools，导致工具列表与当前编辑的服务器不匹配。
  const toolsReqRef = React.useRef(0);

  const load = React.useCallback(() => {
    void api
      .agents()
      .then(setAgents)
      .catch(() => undefined);
    void api
      .mcpServers()
      .then((ss) => {
        setServers(ss);
        for (const s of ss) {
          void api
            .resourceVisibility("mcp", s.id)
            .then((ids) => setVisibility((v) => ({ ...v, [s.id]: ids })))
            .catch(() => undefined);
        }
      })
      .catch(() => undefined);
  }, []);
  React.useEffect(() => {
    load();
  }, [load]);

  function setF(patch: Partial<FormState>) {
    setForm((f) => ({ ...f, ...patch }));
  }

  function parseEnv(text: string): Record<string, string> {
    const out: Record<string, string> = {};
    for (const line of text.split("\n")) {
      const trimmed = line.trim();
      if (!trimmed) continue;
      const idx = trimmed.indexOf("=");
      if (idx > 0) {
        const key = trimmed.slice(0, idx).trim();
        if (key) out[key] = trimmed.slice(idx + 1).trim();
      }
    }
    return out;
  }
  function envToText(env: Record<string, string> | undefined): string {
    return Object.entries(env ?? {})
      .map(([k, v]) => `${k}=${v}`)
      .join("\n");
  }

  function openAdd() {
    setEditing(null);
    setForm(emptyForm);
    setTools([]);
    // 作废在飞的 loadTools/refreshTools 响应：否则从「编辑 A」直接点「添加」时，
    // A 的工具会在 add 模式下回填进来（此时没有服务器与之对应）。
    toolsReqRef.current += 1;
    setToolsLoading(false);
    setRefreshing(false);
    setTab("config");
    setOpen(true);
  }

  function openEdit(s: MCPServer) {
    setEditing(s);
    setForm({
      name: s.name,
      transport: s.transport,
      command: s.command ?? "",
      // 每行一个参数：args 是字符串数组，用空格 join/split 会把含空格的参数
      // （如 --path "/data/my dir"）和空串参数拆碎，即使用户只改名称也会写坏。
      args: (s.args ?? []).join("\n"),
      url: s.url ?? "",
      env: envToText(s.env),
      insecure: s.insecure ?? false,
    });
    setRefreshing(false);
    setTab("config");
    setOpen(true);
    void loadTools(s.id);
  }

  async function loadTools(id: number) {
    const request = ++toolsReqRef.current;
    setRefreshing(false);
    setToolsLoading(true);
    try {
      const list = await api.mcpTools(id);
      // 只接受最新一次请求：否则打开 A 后立刻打开 B 时，A 的慢响应会把 B 的工具覆盖掉。
      if (toolsReqRef.current !== request) return;
      setTools(list);
    } catch {
      if (toolsReqRef.current !== request) return;
      setTools([]);
    } finally {
      if (toolsReqRef.current === request) setToolsLoading(false);
    }
  }

  async function saveForm() {
    if (!form.name.trim()) {
      toast.error("请填写名称");
      return;
    }
    if (form.transport === "stdio" && !form.command.trim()) {
      toast.error("请填写命令");
      return;
    }
    if (form.transport !== "stdio" && !form.url.trim()) {
      toast.error("请填写远程 URL");
      return;
    }
    setSaving(true);
    try {
      const base =
        form.transport !== "stdio"
          ? {
              transport: form.transport,
              url: form.url.trim(),
              command: "",
              args: [] as string[],
              env: parseEnv(form.env), // 远程模式下 env 即请求头
              insecure: form.insecure,
            }
          : {
              transport: "stdio" as const,
              command: form.command.trim(),
              // 只去掉行尾空白：行内空格属于参数本身，不能 trim/split 掉。
              args: form.args
                .split("\n")
                .map((a) => a.trimEnd())
                .filter((a) => a !== ""),
              env: parseEnv(form.env),
              insecure: false,
            };
      await api.saveMcpServer({
        ...(editing ? { id: editing.id } : {}),
        name: form.name.trim(),
        enabled: editing ? editing.enabled : true,
        ...base,
      });
      toast.success(editing ? "已保存" : "已添加 MCP 服务器");
      if (!editing) setOpen(false);
      load();
    } catch (e) {
      toast.error("保存失败：" + (e as Error).message);
    } finally {
      setSaving(false);
    }
  }

  async function refreshTools() {
    if (!editing) return;
    const request = ++toolsReqRef.current;
    setToolsLoading(false);
    setRefreshing(true);
    try {
      const t = await api.refreshMcpServer(editing.id);
      // 刷新期间切到别的服务器时丢弃这次结果（loadTools 已把序号推进），
      // 否则旧服务器的工具会串进当前编辑面板。
      if (toolsReqRef.current !== request) return;
      setTools(t);
      toast.success(`发现 ${t.length} 个工具`);
      load();
    } catch (e) {
      if (toolsReqRef.current !== request) return;
      toast.error("刷新失败：" + (e as Error).message);
    } finally {
      if (toolsReqRef.current === request) setRefreshing(false);
    }
  }

  async function removeServer(s: MCPServer) {
    try {
      await api.deleteMcpServer(s.id);
      toast.success(`已删除：${s.name}`);
      setOpen(false);
      load();
    } catch (e) {
      toast.error("删除失败：" + (e as Error).message);
    }
  }

  async function toggleEnabled(s: MCPServer) {
    try {
      await api.saveMcpServer({ ...s, enabled: !s.enabled });
      load();
    } catch (e) {
      toast.error("操作失败：" + (e as Error).message);
    }
  }

  async function toggleVisibility(serverId: number, agentId: string, agentName: string) {
    const on = (visibility[serverId] ?? []).includes(agentId);
    try {
      await api.toggleVisibility(agentId, "mcp", serverId, !on);
      toast.success(`${on ? "取消" : "授予"}「${agentName}」可见`);
      load();
    } catch (e) {
      toast.error("操作失败：" + (e as Error).message);
    }
  }

  function renderForm() {
    const isBrowserMcp = (editing?.name ?? form.name).trim().toLowerCase() === "browser";
    const manualProxyEnvKeys =
      form.transport === "stdio" && !isBrowserMcp ? findManualProxyEnvKeysInText(form.env) : [];

    return (
      <div className="grid gap-4 py-4">
        {isBrowserMcp && (
          <div className="flex items-start gap-2 rounded-lg border border-sky-500/30 bg-sky-500/10 p-3 text-sky-700 text-xs leading-relaxed dark:text-sky-300">
            <InfoIcon className="mt-0.5 size-4 shrink-0" />
            <div>
              代理参数与 MITM CA 由「
              <Link href="/system/proxy" className="font-medium underline underline-offset-2">
                网络代理 / 流量捕获
              </Link>
              」自动托管同步（含 NO_PROXY 绕过列表）。手动添加的 <code>--proxy-server</code>、
              <code>--proxy-bypass</code> 或 <code>NODE_EXTRA_CA_CERTS</code> 会在代理变更时被自动覆写。
            </div>
          </div>
        )}
        {manualProxyEnvKeys.length > 0 && (
          <div className="flex items-start gap-2 rounded-lg border border-amber-500/40 bg-amber-500/10 p-3 text-amber-700 text-xs leading-relaxed dark:text-amber-300">
            <AlertTriangleIcon className="mt-0.5 size-4 shrink-0" />
            <div>
              检测到手动代理环境变量（<code className="font-mono">{manualProxyEnvKeys.join(", ")}</code>
              ），将覆盖系统托管代理。建议移除并交由「
              <Link href="/system/proxy" className="font-medium underline underline-offset-2">
                网络代理
              </Link>
              」统一管理。
            </div>
          </div>
        )}
        <div className="grid gap-2">
          <Label>传输方式</Label>
          <div className="flex gap-2">
            <Button
              type="button"
              variant={form.transport === "stdio" ? "default" : "outline"}
              onClick={() => setF({ transport: "stdio" })}
            >
              stdio（本地）
            </Button>
            <Button
              type="button"
              variant={form.transport === "http" ? "default" : "outline"}
              onClick={() => setF({ transport: "http" })}
            >
              http（远程）
            </Button>
            <Button
              type="button"
              variant={form.transport === "sse" ? "default" : "outline"}
              onClick={() => setF({ transport: "sse" })}
            >
              sse（旧版）
            </Button>
          </div>
        </div>
        <div className="grid gap-2">
          <Label htmlFor="m-name">名称</Label>
          <Input
            id="m-name"
            placeholder="filesystem"
            value={form.name}
            onChange={(e) => setF({ name: e.target.value })}
          />
        </div>
        {form.transport === "stdio" ? (
          <>
            <div className="grid gap-2">
              <Label htmlFor="m-cmd">命令</Label>
              <Input
                id="m-cmd"
                className="font-mono"
                placeholder="npx"
                value={form.command}
                onChange={(e) => setF({ command: e.target.value })}
              />
            </div>
            <div className="grid gap-2">
              <Label htmlFor="m-args">参数（每行一个）</Label>
              <Textarea
                id="m-args"
                className="font-mono"
                rows={3}
                placeholder={"-y\n@modelcontextprotocol/server-filesystem\n/data/my dir"}
                value={form.args}
                onChange={(e) => setF({ args: e.target.value })}
              />
              <p className="text-muted-foreground text-xs">含空格的参数直接写在一行里，不会被拆开。</p>
            </div>
          </>
        ) : (
          <div className="grid gap-2">
            <Label htmlFor="m-url">远程 URL</Label>
            <Input
              id="m-url"
              className="font-mono"
              placeholder="https://mcp.example.com/mcp"
              value={form.url}
              onChange={(e) => setF({ url: e.target.value })}
            />
            <div className="flex items-center gap-2">
              <Checkbox
                id="m-insecure"
                checked={form.insecure}
                onCheckedChange={(v) => setF({ insecure: v === true })}
              />
              <Label htmlFor="m-insecure" className="cursor-pointer font-normal text-sm">
                跳过 TLS 证书校验（自签证书）
              </Label>
            </div>
          </div>
        )}
        <div className="grid gap-2">
          <Label htmlFor="m-env">
            {form.transport !== "stdio"
              ? "请求头（每行 KEY=VALUE，如 Authorization=Bearer xxx）"
              : "环境变量（每行 KEY=VALUE）"}
          </Label>
          <Textarea
            id="m-env"
            className="font-mono"
            placeholder={
              form.transport !== "stdio" ? "Authorization=Bearer xxxx" : "API_KEY=xxxx\nFOO=bar"
            }
            value={form.env}
            onChange={(e) => setF({ env: e.target.value })}
          />
        </div>
      </div>
    );
  }

  function renderTools() {
    return (
      <div className="flex flex-col gap-3 py-4">
        <div className="flex items-center justify-between">
          <span className="text-muted-foreground text-sm">{tools.length} 个工具</span>
          <Button size="sm" variant="outline" disabled={refreshing} onClick={refreshTools}>
            <RefreshCwIcon className={refreshing ? "animate-spin" : ""} /> 刷新
          </Button>
        </div>
        {toolsLoading ? (
          <p className="text-muted-foreground text-sm">加载中…</p>
        ) : tools.length === 0 ? (
          <p className="text-muted-foreground text-sm">尚未发现工具，点击刷新重新获取。</p>
        ) : (
          <div className="flex flex-col divide-y">
            {tools.map((t) => (
              <div key={t.name} className="py-2.5">
                <code className="font-mono text-sm">{t.name}</code>
                {t.description && (
                  <p className="text-muted-foreground mt-0.5 text-xs leading-relaxed">
                    {t.description}
                  </p>
                )}
              </div>
            ))}
          </div>
        )}
      </div>
    );
  }

  return (
    <div className="flex flex-1 flex-col gap-4 md:gap-6">
      <div>
        <h1 className="text-xl font-semibold tracking-tight">MCP</h1>
        <p className="text-muted-foreground text-sm">外部 MCP 工具服务器 · 按 Agent 授权可见</p>
      </div>

      <div className="grid grid-cols-1 gap-4 sm:grid-cols-2 lg:grid-cols-4">
        <button
          type="button"
          onClick={openAdd}
          className="text-foreground/70 border-foreground/70 hover:bg-muted/60 hover:shadow-sm flex min-h-[116px] flex-col items-center justify-center gap-2 rounded-xl border border-dashed transition"
        >
          <PlusIcon className="size-6" />
          <span className="text-sm">添加 MCP</span>
        </button>

        {servers.map((s) => {
          const isBrowser = s.name.trim().toLowerCase() === "browser";
          const manualProxyKeys = s.transport === "stdio" && !isBrowser ? findManualProxyEnvKeys(s.env) : [];
          return (
            <Card
              key={s.id}
              onClick={() => openEdit(s)}
              className="hover:border-primary/60 cursor-pointer gap-3 transition hover:shadow-sm"
            >
              <CardHeader>
                <div className="flex items-center gap-2">
                  <ServerIcon className="text-muted-foreground size-4 shrink-0" />
                  <CardTitle className="truncate text-base">{s.name}</CardTitle>
                  <Badge variant="outline" className="uppercase">
                    {s.transport}
                  </Badge>
                  <div className="ml-auto flex items-center gap-2">
                    <Switch
                      checked={s.enabled}
                      onClick={(e) => e.stopPropagation()}
                      onCheckedChange={() => void toggleEnabled(s)}
                      aria-label="启用"
                    />
                    <Button
                      size="icon"
                      variant="outline"
                      aria-label="删除"
                      onClick={(e) => {
                        e.stopPropagation();
                        void removeServer(s);
                      }}
                    >
                      <Trash2Icon className="text-destructive" />
                    </Button>
                  </div>
                </div>
              </CardHeader>
              <CardContent className="grid gap-3">
                {isBrowser && (
                  <div className="flex items-start gap-1.5 rounded-md border border-sky-500/30 bg-sky-500/10 px-2.5 py-2 text-sky-700 text-xs leading-relaxed dark:text-sky-300">
                    <InfoIcon className="mt-0.5 size-3.5 shrink-0" />
                    <span>
                      代理参数与 MITM CA 由「
                      <Link
                        href="/system/proxy"
                        onClick={(e) => e.stopPropagation()}
                        className="font-medium underline underline-offset-2"
                      >
                        网络代理 / 流量捕获
                      </Link>
                      」自动托管同步（含 NO_PROXY 绕过列表）
                    </span>
                  </div>
                )}
                {manualProxyKeys.length > 0 && (
                  <div className="flex items-start gap-1.5 rounded-md border border-amber-500/40 bg-amber-500/10 px-2.5 py-2 text-amber-700 text-xs leading-relaxed dark:text-amber-300">
                    <AlertTriangleIcon className="mt-0.5 size-3.5 shrink-0" />
                    <span>
                      检测到手动代理环境变量（<code className="font-mono">{manualProxyKeys.join(", ")}</code>
                      ），将覆盖系统托管代理
                    </span>
                  </div>
                )}
                <p className="text-muted-foreground text-sm">
                  {s.tools && s.tools.length > 0 ? `${s.tools.length} 个工具` : "尚未发现工具"}
                </p>
                <div className="grid gap-2">
                  <span className="text-muted-foreground text-xs">可见性（按 Agent 授权）</span>
                  <div className="flex flex-wrap gap-x-4 gap-y-2">
                    {agents.map((a) => {
                      const visId = `mcp-${s.id}-agent-${a.key}`;
                      return (
                        <div key={a.key} className="flex items-center gap-2 text-sm">
                          <Checkbox
                            id={visId}
                            onClick={(e) => e.stopPropagation()}
                            checked={(visibility[s.id] ?? []).includes(a.id)}
                            onCheckedChange={() => void toggleVisibility(s.id, a.id, a.name)}
                          />
                          <Label
                            htmlFor={visId}
                            onClick={(e) => e.stopPropagation()}
                            className="cursor-pointer font-normal text-sm"
                          >
                            {a.name}
                          </Label>
                        </div>
                      );
                    })}
                  </div>
                </div>
              </CardContent>
            </Card>
          );
        })}
      </div>

      <Sheet open={open} onOpenChange={setOpen}>
        <SheetContent
          side="right"
          className="w-full data-[side=right]:sm:max-w-lg"
        >
          <SheetHeader>
            <SheetTitle>{editing ? editing.name : "添加 MCP 服务器"}</SheetTitle>
            <SheetDescription>
              stdio（本地起进程）或 http（远程 Streamable HTTP）
            </SheetDescription>
          </SheetHeader>

          {editing ? (
            <Tabs
              value={tab}
              onValueChange={(v) => setTab(v as "config" | "tools")}
              className="flex min-h-0 flex-1 flex-col px-4"
            >
              <TabsList>
                <TabsTrigger value="config">配置</TabsTrigger>
                <TabsTrigger value="tools">
                  工具列表{tools.length ? `（${tools.length}）` : ""}
                </TabsTrigger>
              </TabsList>
              <TabsContent value="config" className="min-h-0 flex-1 overflow-y-auto">
                {renderForm()}
                <div className="flex gap-2 pt-2 pb-6">
                  <Button onClick={saveForm} disabled={saving}>
                    保存
                  </Button>
                </div>
              </TabsContent>
              <TabsContent value="tools" className="min-h-0 flex-1 overflow-y-auto">
                {renderTools()}
              </TabsContent>
            </Tabs>
          ) : (
            <div className="flex min-h-0 flex-1 flex-col overflow-y-auto px-4">
              {renderForm()}
              <div className="pt-2 pb-6">
                <Button onClick={saveForm} disabled={saving}>
                  <PlusIcon /> 添加
                </Button>
              </div>
            </div>
          )}
        </SheetContent>
      </Sheet>
    </div>
  );
}
