"use client";

import * as React from "react";

import {
  CheckIcon,
  Code2Icon,
  DownloadIcon,
  EyeIcon,
  EyeOffIcon,
  LinkIcon,
  Loader2Icon,
  PlusIcon,
  RefreshCwIcon,
  SaveIcon,
  ServerCogIcon,
  Trash2Icon,
} from "lucide-react";
import { toast } from "sonner";

import { Badge } from "@/components/ui/badge";
import { Button } from "@/components/ui/button";
import { Card, CardContent, CardDescription, CardHeader, CardTitle } from "@/components/ui/card";
import { Checkbox } from "@/components/ui/checkbox";
import { Input } from "@/components/ui/input";
import { Label } from "@/components/ui/label";
import { Select, SelectContent, SelectItem, SelectTrigger, SelectValue } from "@/components/ui/select";
import { Switch } from "@/components/ui/switch";
import { Textarea } from "@/components/ui/textarea";
import { api } from "@/lib/api";
import { notifyProxyChanged } from "@/lib/proxy-utils";
import type {
  MihomoConfigSource,
  MihomoLogLevel,
  ProxyConfigResponse,
  ProxyStatus,
  SimpleNode,
  SimpleNodeType,
} from "@/lib/types";
import { cn } from "@/lib/utils";

const NODE_TYPES: { value: SimpleNodeType; label: string }[] = [
  { value: "socks5", label: "SOCKS5" },
  { value: "http", label: "HTTP / HTTPS" },
  { value: "ss", label: "Shadowsocks (ss)" },
  { value: "trojan", label: "Trojan" },
  { value: "vmess", label: "VMess" },
  { value: "vless", label: "VLESS" },
  { value: "hysteria2", label: "Hysteria2" },
];

const EMPTY_NODE: SimpleNode = {
  name: "",
  type: "socks5",
  server: "",
  port: 1080,
  username: "",
  password: "",
  cipher: "aes-256-gcm",
  uuid: "",
  tls: false,
  sni: "",
  skip_cert_verify: false,
  udp: true,
};

function binarySourceLabel(source: string | undefined, found: boolean): string {
  if (!found) return "未检测到内核";
  switch (source) {
    case "configured":
      return "自定义路径";
    case "managed":
      return "内置托管安装";
    case "adjacent":
      return "同级目录";
    case "path":
      return "系统 PATH";
    default:
      return source ? `已检测 (${source})` : "已检测到内核";
  }
}

export function KernelConfigTab({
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
  const m = config.mihomo;

  // Kernel settings state
  const [binaryPath, setBinaryPath] = React.useState(m.binary_path ?? "");
  const [mixedPort, setMixedPort] = React.useState(String(m.mixed_port ?? 17890));
  const [controllerPort, setControllerPort] = React.useState(String(m.controller_port ?? 19090));
  const [dnsPort, setDnsPort] = React.useState(String(m.dns_port ?? 0));
  const [logLevel, setLogLevel] = React.useState<MihomoLogLevel>(m.log_level ?? "warning");
  const [allowLan, setAllowLan] = React.useState(Boolean(m.allow_lan));
  const [testUrl, setTestUrl] = React.useState(m.test_url ?? "https://www.gstatic.com/generate_204");
  const [savingKernel, setSavingKernel] = React.useState(false);

  // Config source selector
  const [sourceTab, setSourceTab] = React.useState<MihomoConfigSource>(m.config_source ?? "yaml");

  // Subscription state (NEVER pre-fill secret URL!)
  const [subUrlInput, setSubUrlInput] = React.useState("");
  const [showSubUrl, setShowSubUrl] = React.useState(false);
  const [fetchProxy, setFetchProxy] = React.useState("");
  const [saveSubUrl, setSaveSubUrl] = React.useState(true);
  const [fetchingSub, setFetchingSub] = React.useState(false);
  const [clearingSub, setClearingSub] = React.useState(false);

  // YAML editor state
  const [yamlText, setYamlText] = React.useState("");
  const [loadingYaml, setLoadingYaml] = React.useState(false);
  const [savingYaml, setSavingYaml] = React.useState(false);

  // Simple nodes state
  const [nodes, setNodes] = React.useState<SimpleNode[]>(() => m.simple_nodes ?? []);
  const [editingIdx, setEditingIdx] = React.useState<number | null>(null);
  const [draftNode, setDraftNode] = React.useState<SimpleNode>(EMPTY_NODE);
  const [compilingNodes, setCompilingNodes] = React.useState(false);
  const [compiledPreview, setCompiledPreview] = React.useState("");

  // Custom rules state
  const [customRulesText, setCustomRulesText] = React.useState(() => (m.custom_rules ?? []).join("\n"));
  const [savingRules, setSavingRules] = React.useState(false);

  React.useEffect(() => {
    setBinaryPath(m.binary_path ?? "");
    setMixedPort(String(m.mixed_port ?? 17890));
    setControllerPort(String(m.controller_port ?? 19090));
    setDnsPort(String(m.dns_port ?? 0));
    setLogLevel(m.log_level ?? "warning");
    setAllowLan(Boolean(m.allow_lan));
    setTestUrl(m.test_url ?? "https://www.gstatic.com/generate_204");
    setSourceTab(m.config_source ?? "yaml");
    setNodes(m.simple_nodes ?? []);
    setCustomRulesText((m.custom_rules ?? []).join("\n"));
  }, [m]);

  const loadYaml = React.useCallback(async () => {
    setLoadingYaml(true);
    try {
      const res = await api.proxyMihomoYaml();
      setYamlText(res.yaml ?? "");
    } catch (err) {
      toast.error(`读取 YAML 失败：${(err as Error).message}`);
    } finally {
      setLoadingYaml(false);
    }
  }, []);

  React.useEffect(() => {
    void loadYaml();
  }, [loadYaml]);

  const saveKernelSettings = async () => {
    const mp = Number(mixedPort);
    const cp = Number(controllerPort);
    const dp = Number(dnsPort);
    if (!Number.isInteger(mp) || mp < 1 || mp > 65535) {
      toast.error("mixed_port 必须是 1~65535 的整数");
      return;
    }
    if (!Number.isInteger(cp) || cp < 1 || cp > 65535) {
      toast.error("controller_port 必须是 1~65535 的整数");
      return;
    }
    if (!Number.isInteger(dp) || dp < 0 || dp > 65535) {
      toast.error("dns_port 必须是 0~65535 的整数（0 表示禁用）");
      return;
    }
    setSavingKernel(true);
    try {
      await api.updateProxyConfig({
        mihomo: {
          binary_path: binaryPath.trim(),
          mixed_port: mp,
          controller_port: cp,
          dns_port: dp,
          log_level: logLevel,
          allow_lan: allowLan,
          test_url: testUrl.trim(),
        },
      });
      notifyProxyChanged();
      await onUpdated();
      toast.success("已保存 Mihomo 内核配置");
    } catch (err) {
      toast.error(`保存内核配置失败：${(err as Error).message}`);
    } finally {
      setSavingKernel(false);
    }
  };

  const fetchSubscription = async () => {
    const trimmed = subUrlInput.trim();
    if (!trimmed && !m.subscription_url_set) {
      toast.error("请先输入订阅链接");
      return;
    }
    setFetchingSub(true);
    try {
      const res = await api.proxyFetchSubscription({
        ...(trimmed ? { url: trimmed } : {}),
        ...(fetchProxy.trim() ? { fetch_proxy: fetchProxy.trim() } : {}),
        save_url: trimmed ? saveSubUrl : false,
      });
      setSubUrlInput("");
      notifyProxyChanged();
      await onUpdated();
      await loadYaml();
      toast.success(
        `订阅拉取成功（${res.bytes} 字节）${res.reloaded ? "并已热重载内核" : ""}`,
      );
    } catch (err) {
      toast.error(`拉取订阅失败：${(err as Error).message}`);
    } finally {
      setFetchingSub(false);
    }
  };

  const clearSubscription = async () => {
    setClearingSub(true);
    try {
      await api.updateProxyConfig({ clear_subscription_url: true });
      notifyProxyChanged();
      await onUpdated();
      toast.success("已清除保存的订阅链接");
    } catch (err) {
      toast.error(`清除订阅链接失败：${(err as Error).message}`);
    } finally {
      setClearingSub(false);
    }
  };

  const saveYaml = async () => {
    if (!yamlText.trim()) {
      toast.error("YAML 内容不能为空");
      return;
    }
    setSavingYaml(true);
    try {
      const res = await api.updateProxyMihomoYaml(yamlText);
      notifyProxyChanged();
      await onUpdated();
      toast.success(res.reloaded ? "YAML 校验通过，已保存并热重载内核" : "YAML 校验通过并已保存");
    } catch (err) {
      toast.error(`保存 YAML 失败：${(err as Error).message}`);
    } finally {
      setSavingYaml(false);
    }
  };

  const commitDraftNode = () => {
    if (!draftNode.name.trim() || !draftNode.server.trim()) {
      toast.error("请填写节点名称与服务器地址");
      return;
    }
    const portNum = Number(draftNode.port);
    if (!Number.isInteger(portNum) || portNum < 1 || portNum > 65535) {
      toast.error("端口必须是 1~65535 的整数");
      return;
    }
    const cleaned: SimpleNode = {
      name: draftNode.name.trim(),
      type: draftNode.type,
      server: draftNode.server.trim(),
      port: portNum,
      ...(draftNode.username?.trim() ? { username: draftNode.username.trim() } : {}),
      ...(draftNode.password?.trim() ? { password: draftNode.password.trim() } : {}),
      ...(draftNode.cipher?.trim() && draftNode.type === "ss" ? { cipher: draftNode.cipher.trim() } : {}),
      ...(draftNode.uuid?.trim() && (draftNode.type === "vmess" || draftNode.type === "vless")
        ? { uuid: draftNode.uuid.trim() }
        : {}),
      tls: Boolean(draftNode.tls),
      ...(draftNode.sni?.trim() ? { sni: draftNode.sni.trim() } : {}),
      skip_cert_verify: Boolean(draftNode.skip_cert_verify),
      udp: Boolean(draftNode.udp),
    };
    setNodes((prev) => {
      if (editingIdx !== null && editingIdx >= 0 && editingIdx < prev.length) {
        return prev.map((item, i) => (i === editingIdx ? cleaned : item));
      }
      return [...prev, cleaned];
    });
    setEditingIdx(null);
    setDraftNode(EMPTY_NODE);
  };

  const removeNode = (idx: number) => {
    setNodes((prev) => prev.filter((_, i) => i !== idx));
    if (editingIdx === idx) {
      setEditingIdx(null);
      setDraftNode(EMPTY_NODE);
    }
  };

  const compileNodes = async (apply: boolean) => {
    if (nodes.length === 0) {
      toast.error("请至少添加一个快捷节点");
      return;
    }
    setCompilingNodes(true);
    try {
      const res = await api.proxyCompileNodes({ nodes, apply });
      setCompiledPreview(res.yaml ?? "");
      if (apply) {
        notifyProxyChanged();
        await onUpdated();
        await loadYaml();
        toast.success(res.reloaded ? "已生成配置并热重载内核" : "已生成配置并保存");
      } else {
        toast.success("已生成 YAML 预览");
      }
    } catch (err) {
      toast.error(`生成节点配置失败：${(err as Error).message}`);
    } finally {
      setCompilingNodes(false);
    }
  };

  const saveCustomRules = async () => {
    setSavingRules(true);
    try {
      const rules = customRulesText
        .split("\n")
        .map((line) => line.trim())
        .filter((line) => line !== "" && !line.startsWith("#"));
      await api.updateProxyConfig({
        mihomo: { custom_rules: rules },
      });
      notifyProxyChanged();
      await onUpdated();
      toast.success(`已保存 ${rules.length} 条自定义前置规则`);
    } catch (err) {
      toast.error(`保存自定义规则失败：${(err as Error).message}`);
    } finally {
      setSavingRules(false);
    }
  };

  return (
    <div className="flex flex-col gap-4 md:gap-6">
      {/* 内核参数卡片 */}
      <Card>
        <CardHeader>
          <div className="flex flex-wrap items-center justify-between gap-2">
            <div>
              <CardTitle className="flex items-center gap-2 text-base">
                <ServerCogIcon className="size-4" />
                Mihomo 内核参数
              </CardTitle>
              <CardDescription>
                配置二进制路径、监听端口与日志级别；External Controller 强制绑定 <code>127.0.0.1</code> 并自动注入随机
                Secret，浏览器永不直连控制端口。
              </CardDescription>
            </div>
            <Button type="button" size="sm" variant="outline" onClick={onOpenInstall}>
              <DownloadIcon className="size-3.5" />
              {status.mihomo.binary_found ? "更新内核" : "一键安装内核"}
            </Button>
          </div>
        </CardHeader>
        <CardContent className="flex flex-col gap-4">
          <div className="grid gap-2">
            <div className="flex flex-wrap items-center justify-between gap-2">
              <Label htmlFor="mihomo-binary-path">内核二进制路径（可选）</Label>
              <Badge
                variant="outline"
                className={cn(
                  status.mihomo.binary_found
                    ? "border-emerald-500/30 bg-emerald-500/10 text-emerald-600 dark:text-emerald-400"
                    : "border-amber-500/30 bg-amber-500/10 text-amber-600 dark:text-amber-400",
                )}
              >
                {binarySourceLabel(status.mihomo.binary_source, status.mihomo.binary_found)}
              </Badge>
            </div>
            <Input
              id="mihomo-binary-path"
              className="font-mono text-xs"
              placeholder={
                status.mihomo.binary_path && status.mihomo.binary_path.length > 0
                  ? status.mihomo.binary_path
                  : "留空自动检测内置托管路径或 PATH 中的 mihomo"
              }
              value={binaryPath}
              disabled={savingKernel}
              onChange={(e) => setBinaryPath(e.target.value)}
            />
            {status.mihomo.binary_path && (
              <p className="truncate font-mono text-muted-foreground text-xs" title={status.mihomo.binary_path}>
                当前解析路径：{status.mihomo.binary_path}
              </p>
            )}
          </div>

          <div className="grid grid-cols-1 gap-4 sm:grid-cols-2 lg:grid-cols-4">
            <div className="grid gap-2">
              <Label htmlFor="mixed-port">混合代理端口 (mixed_port)</Label>
              <Input
                id="mixed-port"
                type="number"
                min={1}
                max={65535}
                value={mixedPort}
                disabled={savingKernel}
                onChange={(e) => setMixedPort(e.target.value)}
              />
            </div>
            <div className="grid gap-2">
              <Label htmlFor="controller-port">控制端口 (controller_port)</Label>
              <Input
                id="controller-port"
                type="number"
                min={1}
                max={65535}
                value={controllerPort}
                disabled={savingKernel}
                onChange={(e) => setControllerPort(e.target.value)}
              />
            </div>
            <div className="grid gap-2">
              <Label htmlFor="dns-port">DNS 监听端口 (0=禁用)</Label>
              <Input
                id="dns-port"
                type="number"
                min={0}
                max={65535}
                value={dnsPort}
                disabled={savingKernel}
                onChange={(e) => setDnsPort(e.target.value)}
              />
            </div>
            <div className="grid gap-2">
              <Label>日志级别 (log_level)</Label>
              <Select value={logLevel} disabled={savingKernel} onValueChange={(v) => setLogLevel(v as MihomoLogLevel)}>
                <SelectTrigger>
                  <SelectValue />
                </SelectTrigger>
                <SelectContent>
                  <SelectItem value="debug">debug</SelectItem>
                  <SelectItem value="info">info</SelectItem>
                  <SelectItem value="warning">warning（推荐）</SelectItem>
                  <SelectItem value="error">error</SelectItem>
                  <SelectItem value="silent">silent</SelectItem>
                </SelectContent>
              </Select>
            </div>
          </div>

          <div className="grid grid-cols-1 gap-4 md:grid-cols-2">
            <div className="grid gap-2">
              <Label htmlFor="test-url">延迟测速 URL (test_url)</Label>
              <Input
                id="test-url"
                className="font-mono text-xs"
                value={testUrl}
                disabled={savingKernel}
                onChange={(e) => setTestUrl(e.target.value)}
              />
            </div>
            <div className="flex items-center justify-between gap-4 rounded-lg border px-3.5 py-2.5">
              <div>
                <Label htmlFor="allow-lan" className="font-medium text-sm">
                  允许局域网连接 (allow_lan)
                </Label>
                <p className="text-muted-foreground text-xs">默认关闭，仅监听本机 127.0.0.1 防止代理端口暴露。</p>
              </div>
              <Switch id="allow-lan" checked={allowLan} disabled={savingKernel} onCheckedChange={setAllowLan} />
            </div>
          </div>

          <div className="flex justify-end">
            <Button type="button" disabled={savingKernel} onClick={() => void saveKernelSettings()}>
              {savingKernel ? <Loader2Icon className="size-4 animate-spin" /> : <SaveIcon className="size-4" />}
              保存内核配置
            </Button>
          </div>
        </CardContent>
      </Card>

      {/* 配置来源选择：订阅链接 / YAML 编辑 / 快捷节点 */}
      <Card>
        <CardHeader>
          <div className="flex flex-wrap items-center justify-between gap-3">
            <div>
              <CardTitle className="text-base">代理配置来源</CardTitle>
              <CardDescription>
                支持 Clash/Mihomo 订阅拉取、直接编辑 YAML，或无订阅时通过快捷节点表单一键编译配置。
              </CardDescription>
            </div>
            <div className="inline-flex rounded-lg border bg-muted/40 p-0.5">
              {(
                [
                  { id: "subscription", label: "订阅链接", icon: LinkIcon },
                  { id: "yaml", label: "YAML 编辑", icon: Code2Icon },
                  { id: "nodes", label: "快捷节点", icon: PlusIcon },
                ] as const
              ).map((item) => {
                const Icon = item.icon;
                const active = sourceTab === item.id;
                return (
                  <button
                    key={item.id}
                    type="button"
                    onClick={() => setSourceTab(item.id)}
                    className={cn(
                      "inline-flex items-center gap-1.5 rounded-md px-3 py-1.5 font-medium text-xs transition-colors",
                      active
                        ? "bg-background text-foreground shadow-xs"
                        : "text-muted-foreground hover:text-foreground",
                    )}
                  >
                    <Icon className="size-3.5" />
                    {item.label}
                  </button>
                );
              })}
            </div>
          </div>
        </CardHeader>
        <CardContent className="flex flex-col gap-4">
          {sourceTab === "subscription" && (
            <div className="flex flex-col gap-4">
              <div className="flex flex-wrap items-center justify-between gap-2 rounded-lg border bg-muted/30 px-3.5 py-2.5 text-xs">
                <div className="flex flex-wrap items-center gap-2">
                  <span className="text-muted-foreground">已保存订阅：</span>
                  {m.subscription_url_set ? (
                    <>
                      <Badge
                        variant="outline"
                        className="border-emerald-500/30 bg-emerald-500/10 font-mono text-emerald-600 dark:text-emerald-400"
                      >
                        {m.subscription_url_masked && m.subscription_url_masked.length > 0
                          ? m.subscription_url_masked
                          : "已配置（掩码隐藏）"}
                      </Badge>
                      {m.subscription_updated_at && (
                        <span className="text-muted-foreground">更新于 {m.subscription_updated_at}</span>
                      )}
                    </>
                  ) : (
                    <Badge variant="outline" className="text-muted-foreground">
                      尚未保存
                    </Badge>
                  )}
                </div>
                {m.subscription_url_set && (
                  <Button
                    type="button"
                    size="sm"
                    variant="ghost"
                    className="h-7 text-destructive hover:text-destructive"
                    disabled={clearingSub}
                    onClick={() => void clearSubscription()}
                  >
                    <Trash2Icon className="size-3.5" />
                    清除已存订阅
                  </Button>
                )}
              </div>

              <div className="grid gap-2">
                <Label htmlFor="sub-url">订阅链接 URL（不回显已存明文）</Label>
                <div className="flex items-center gap-2">
                  <Input
                    id="sub-url"
                    type={showSubUrl ? "text" : "password"}
                    autoComplete="off"
                    className="font-mono text-xs"
                    placeholder={
                      m.subscription_url_set
                        ? "留空直接重新拉取已保存订阅，或粘贴新订阅 URL 覆盖"
                        : "https://sub.example.com/api/v1/client/subscribe?token=..."
                    }
                    value={subUrlInput}
                    disabled={fetchingSub}
                    onChange={(e) => setSubUrlInput(e.target.value)}
                  />
                  <Button
                    type="button"
                    size="icon"
                    variant="outline"
                    aria-label={showSubUrl ? "隐藏订阅地址" : "显示订阅地址"}
                    onClick={() => setShowSubUrl((v) => !v)}
                  >
                    {showSubUrl ? <EyeOffIcon className="size-4" /> : <EyeIcon className="size-4" />}
                  </Button>
                </div>
              </div>

              <div className="grid gap-2">
                <Label htmlFor="sub-fetch-proxy">拉取代理（可选）</Label>
                <Input
                  id="sub-fetch-proxy"
                  className="font-mono text-xs"
                  placeholder="留空直连拉取，或填写临时代理（如 http://127.0.0.1:7890）"
                  value={fetchProxy}
                  disabled={fetchingSub}
                  onChange={(e) => setFetchProxy(e.target.value)}
                />
              </div>

              <div className="flex flex-wrap items-center justify-between gap-3">
                <div className="flex items-center gap-2 text-xs">
                  <Checkbox
                    id="sub-save-url"
                    checked={saveSubUrl}
                    onCheckedChange={(v) => setSaveSubUrl(v === true)}
                  />
                  <Label htmlFor="sub-save-url" className="cursor-pointer font-normal text-xs">
                    拉取成功后保存订阅链接（服务端存储，接口仅返回掩码）
                  </Label>
                </div>
                <Button type="button" disabled={fetchingSub} onClick={() => void fetchSubscription()}>
                  {fetchingSub ? (
                    <Loader2Icon className="size-4 animate-spin" />
                  ) : (
                    <RefreshCwIcon className="size-4" />
                  )}
                  {fetchingSub ? "正在拉取…" : "拉取并热重载"}
                </Button>
              </div>
            </div>
          )}

          {sourceTab === "yaml" && (
            <div className="flex flex-col gap-3">
              <div className="flex flex-wrap items-center justify-between gap-2">
                <p className="text-muted-foreground text-xs">
                  编辑 Mihomo 配置文件。ARTEX 在运行编译时会自动安全覆写端口、<code>external-controller</code> 密钥及{" "}
                  <code>NO_PROXY</code> / 自定义前置规则。
                </p>
                <Button type="button" size="sm" variant="outline" disabled={loadingYaml} onClick={() => void loadYaml()}>
                  <RefreshCwIcon className={cn("size-3.5", loadingYaml && "animate-spin")} />
                  重新读取
                </Button>
              </div>
              <Textarea
                className="min-h-[300px] font-mono text-xs leading-relaxed"
                placeholder={"proxies:\n  - name: hk-01\n    type: socks5\n    server: 1.2.3.4\n    port: 1080\n..."}
                value={yamlText}
                disabled={savingYaml}
                onChange={(e) => setYamlText(e.target.value)}
              />
              <div className="flex justify-end">
                <Button type="button" disabled={savingYaml} onClick={() => void saveYaml()}>
                  {savingYaml ? <Loader2Icon className="size-4 animate-spin" /> : <CheckIcon className="size-4" />}
                  校验保存并热重载
                </Button>
              </div>
            </div>
          )}

          {sourceTab === "nodes" && (
            <div className="flex flex-col gap-4">
              {/* 已有节点列表 */}
              <div className="flex flex-col gap-2">
                <Label className="text-xs text-muted-foreground">已添加节点（{nodes.length}）</Label>
                {nodes.length === 0 ? (
                  <div className="rounded-lg border border-dashed p-4 text-center text-muted-foreground text-xs">
                    暂无快捷节点，在下方表单填写后点击「加入节点列表」。
                  </div>
                ) : (
                  <div className="grid gap-2 sm:grid-cols-2">
                    {nodes.map((node, idx) => (
                      <div
                        key={`${node.name}-${node.server}-${node.port}-${idx}`}
                        className={cn(
                          "flex items-center justify-between gap-2 rounded-lg border p-3 text-xs",
                          editingIdx === idx && "border-primary bg-primary/5",
                        )}
                      >
                        <div className="min-w-0 flex-1">
                          <div className="flex items-center gap-1.5">
                            <span className="truncate font-medium">{node.name}</span>
                            <Badge variant="outline" className="font-mono text-[10px] uppercase">
                              {node.type}
                            </Badge>
                            {node.tls && <Badge variant="secondary" className="text-[10px]">TLS</Badge>}
                            {node.udp && <Badge variant="secondary" className="text-[10px]">UDP</Badge>}
                          </div>
                          <p className="mt-1 truncate font-mono text-muted-foreground">
                            {node.server}:{node.port}
                          </p>
                        </div>
                        <div className="flex shrink-0 items-center gap-1">
                          <Button
                            type="button"
                            size="sm"
                            variant="ghost"
                            className="h-7 px-2 text-xs"
                            onClick={() => {
                              setEditingIdx(idx);
                              setDraftNode({ ...EMPTY_NODE, ...node });
                            }}
                          >
                            编辑
                          </Button>
                          <Button
                            type="button"
                            size="icon"
                            variant="ghost"
                            className="size-7 text-destructive hover:text-destructive"
                            aria-label="删除节点"
                            onClick={() => removeNode(idx)}
                          >
                            <Trash2Icon className="size-3.5" />
                          </Button>
                        </div>
                      </div>
                    ))}
                  </div>
                )}
              </div>

              {/* 节点编辑器 */}
              <div className="flex flex-col gap-3 rounded-lg border bg-muted/20 p-4">
                <div className="flex items-center justify-between">
                  <span className="font-medium text-sm">
                    {editingIdx !== null ? `编辑节点 #${editingIdx + 1}` : "新增快捷节点"}
                  </span>
                  {editingIdx !== null && (
                    <Button
                      type="button"
                      size="sm"
                      variant="ghost"
                      className="h-7 text-xs"
                      onClick={() => {
                        setEditingIdx(null);
                        setDraftNode(EMPTY_NODE);
                      }}
                    >
                      取消编辑
                    </Button>
                  )}
                </div>

                <div className="grid grid-cols-1 gap-3 sm:grid-cols-2 lg:grid-cols-4">
                  <div className="grid gap-1.5">
                    <Label className="text-xs">节点名称</Label>
                    <Input
                      placeholder="HK-Relay-01"
                      value={draftNode.name}
                      onChange={(e) => setDraftNode((d) => ({ ...d, name: e.target.value }))}
                    />
                  </div>
                  <div className="grid gap-1.5">
                    <Label className="text-xs">协议类型</Label>
                    <Select
                      value={draftNode.type}
                      onValueChange={(v) => setDraftNode((d) => ({ ...d, type: v as SimpleNodeType }))}
                    >
                      <SelectTrigger>
                        <SelectValue />
                      </SelectTrigger>
                      <SelectContent>
                        {NODE_TYPES.map((t) => (
                          <SelectItem key={t.value} value={t.value}>
                            {t.label}
                          </SelectItem>
                        ))}
                      </SelectContent>
                    </Select>
                  </div>
                  <div className="grid gap-1.5">
                    <Label className="text-xs">服务器地址</Label>
                    <Input
                      className="font-mono text-xs"
                      placeholder="proxy.example.com"
                      value={draftNode.server}
                      onChange={(e) => setDraftNode((d) => ({ ...d, server: e.target.value }))}
                    />
                  </div>
                  <div className="grid gap-1.5">
                    <Label className="text-xs">端口</Label>
                    <Input
                      type="number"
                      min={1}
                      max={65535}
                      value={String(draftNode.port)}
                      onChange={(e) => setDraftNode((d) => ({ ...d, port: Number(e.target.value) || 0 }))}
                    />
                  </div>
                </div>

                <div className="grid grid-cols-1 gap-3 sm:grid-cols-3">
                  {(draftNode.type === "socks5" || draftNode.type === "http") && (
                    <div className="grid gap-1.5">
                      <Label className="text-xs">用户名（可选）</Label>
                      <Input
                        value={draftNode.username ?? ""}
                        onChange={(e) => setDraftNode((d) => ({ ...d, username: e.target.value }))}
                      />
                    </div>
                  )}
                  {draftNode.type === "ss" && (
                    <div className="grid gap-1.5">
                      <Label className="text-xs">加密方式 (cipher)</Label>
                      <Input
                        className="font-mono text-xs"
                        placeholder="aes-256-gcm / 2022-blake3-aes-128-gcm"
                        value={draftNode.cipher ?? ""}
                        onChange={(e) => setDraftNode((d) => ({ ...d, cipher: e.target.value }))}
                      />
                    </div>
                  )}
                  {(draftNode.type === "vmess" || draftNode.type === "vless") && (
                    <div className="grid gap-1.5">
                      <Label className="text-xs">UUID</Label>
                      <Input
                        className="font-mono text-xs"
                        placeholder="00000000-0000-0000-0000-000000000000"
                        value={draftNode.uuid ?? ""}
                        onChange={(e) => setDraftNode((d) => ({ ...d, uuid: e.target.value }))}
                      />
                    </div>
                  )}
                  {draftNode.type !== "vmess" && draftNode.type !== "vless" && (
                    <div className="grid gap-1.5">
                      <Label className="text-xs">
                        {draftNode.type === "socks5" || draftNode.type === "http" ? "密码（可选）" : "密码 / Auth"}
                      </Label>
                      <Input
                        type="password"
                        autoComplete="off"
                        value={draftNode.password ?? ""}
                        onChange={(e) => setDraftNode((d) => ({ ...d, password: e.target.value }))}
                      />
                    </div>
                  )}
                  <div className="grid gap-1.5">
                    <Label className="text-xs">SNI（可选）</Label>
                    <Input
                      className="font-mono text-xs"
                      placeholder="example.com"
                      value={draftNode.sni ?? ""}
                      onChange={(e) => setDraftNode((d) => ({ ...d, sni: e.target.value }))}
                    />
                  </div>
                </div>

                <div className="flex flex-wrap items-center justify-between gap-3 pt-1">
                  <div className="flex flex-wrap items-center gap-4">
                    <div className="flex items-center gap-2">
                      <Switch
                        id="draft-node-tls"
                        checked={Boolean(draftNode.tls)}
                        onCheckedChange={(v) => setDraftNode((d) => ({ ...d, tls: v }))}
                      />
                      <Label htmlFor="draft-node-tls" className="cursor-pointer font-normal text-xs">
                        启用 TLS
                      </Label>
                    </div>
                    <div className="flex items-center gap-2">
                      <Switch
                        id="draft-node-skip-cert"
                        checked={Boolean(draftNode.skip_cert_verify)}
                        onCheckedChange={(v) => setDraftNode((d) => ({ ...d, skip_cert_verify: v }))}
                      />
                      <Label htmlFor="draft-node-skip-cert" className="cursor-pointer font-normal text-xs">
                        跳过证书校验
                      </Label>
                    </div>
                    <div className="flex items-center gap-2">
                      <Switch
                        id="draft-node-udp"
                        checked={Boolean(draftNode.udp)}
                        onCheckedChange={(v) => setDraftNode((d) => ({ ...d, udp: v }))}
                      />
                      <Label htmlFor="draft-node-udp" className="cursor-pointer font-normal text-xs">
                        UDP 转发
                      </Label>
                    </div>
                  </div>
                  <Button type="button" size="sm" variant="outline" onClick={commitDraftNode}>
                    <PlusIcon className="size-3.5" />
                    {editingIdx !== null ? "更新该节点" : "加入节点列表"}
                  </Button>
                </div>
              </div>

              <div className="flex flex-wrap items-center justify-end gap-2">
                <Button
                  type="button"
                  variant="outline"
                  disabled={compilingNodes || nodes.length === 0}
                  onClick={() => void compileNodes(false)}
                >
                  预览编译 YAML
                </Button>
                <Button
                  type="button"
                  disabled={compilingNodes || nodes.length === 0}
                  onClick={() => void compileNodes(true)}
                >
                  {compilingNodes ? <Loader2Icon className="size-4 animate-spin" /> : <CheckIcon className="size-4" />}
                  生成配置并应用
                </Button>
              </div>

              {compiledPreview && (
                <div className="grid gap-1.5">
                  <Label className="text-xs text-muted-foreground">编译结果预览</Label>
                  <pre className="max-h-60 overflow-auto rounded-lg border bg-muted/40 p-3 font-mono text-xs leading-relaxed">
                    {compiledPreview}
                  </pre>
                </div>
              )}
            </div>
          )}
        </CardContent>
      </Card>

      {/* 自定义路由规则编辑器 */}
      <Card>
        <CardHeader>
          <CardTitle className="text-base">自定义前置路由规则（custom_rules）</CardTitle>
          <CardDescription>
            每行一条标准 Clash / Mihomo 规则，运行时自动插入到订阅 / YAML 原有规则最上方（优先级最高）。
          </CardDescription>
        </CardHeader>
        <CardContent className="flex flex-col gap-3">
          <Textarea
            className="font-mono text-xs leading-relaxed"
            rows={5}
            placeholder={"DOMAIN-SUFFIX,openai.com,PROXY\nDOMAIN-SUFFIX,deepseek.com,DIRECT\nIP-CIDR,10.0.0.0/8,DIRECT,no-resolve"}
            value={customRulesText}
            disabled={savingRules}
            onChange={(e) => setCustomRulesText(e.target.value)}
          />
          <div className="flex items-center justify-between gap-2">
            <p className="text-muted-foreground text-xs">以 # 开头的注释行和空行会自动忽略。</p>
            <Button type="button" size="sm" disabled={savingRules} onClick={() => void saveCustomRules()}>
              {savingRules ? <Loader2Icon className="size-3.5 animate-spin" /> : <SaveIcon className="size-3.5" />}
              保存自定义规则
            </Button>
          </div>
        </CardContent>
      </Card>
    </div>
  );
}
