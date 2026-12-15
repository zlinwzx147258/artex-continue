"use client";

import * as React from "react";

import Link from "next/link";

import {
  ArrowRightIcon,
  BriefcaseIcon,
  CpuIcon,
  FlaskConicalIcon,
  GlobeIcon,
  KeyboardIcon,
  LockIcon,
  RadioTowerIcon,
  SearchIcon,
  ShieldAlertIcon,
} from "lucide-react";
import { toast } from "sonner";

import { Alert, AlertDescription } from "@/components/ui/alert";
import { Badge } from "@/components/ui/badge";
import { Button } from "@/components/ui/button";
import { Card, CardContent, CardDescription, CardHeader, CardTitle } from "@/components/ui/card";
import { Input } from "@/components/ui/input";
import { Label } from "@/components/ui/label";
import { Select, SelectContent, SelectItem, SelectTrigger, SelectValue } from "@/components/ui/select";
import { Switch } from "@/components/ui/switch";
import { api } from "@/lib/api";
import { CHAT_SEND_MODE_OPTIONS, type ChatSendMode, setChatSendMode, useChatSendMode } from "@/lib/chat-send-mode";
import { setLocalStorageValue } from "@/lib/local-storage.client";
import { WORK_MODE_STORAGE_KEY } from "@/lib/preferences/preferences-config";
import { notifyProxyChanged, PROXY_CHANGED_EVENT } from "@/lib/proxy-utils";
import type { EgressMode, MihomoMode, Settings, TaskMode } from "@/lib/types";
import { usePreferencesStore } from "@/stores/preferences/preferences-provider";

import { DiskCard } from "./_components/disk-card";
import { UpdateCard } from "./_components/update-card";

export default function SystemSettingsPage() {
  const [trafficCapture, setTrafficCapture] = React.useState(false);
  const [agentTrafficBinding, setAgentTrafficBinding] = React.useState(false);
  const [webSearch, setWebSearch] = React.useState(false);
  const [backend, setBackend] = React.useState("ddgs");
  const [braveKeySet, setBraveKeySet] = React.useState(false);
  const [braveKeyInput, setBraveKeyInput] = React.useState("");
  const [tavilyKeySet, setTavilyKeySet] = React.useState(false);
  const [tavilyKeyInput, setTavilyKeyInput] = React.useState("");
  const [savingTavilyKey, setSavingTavilyKey] = React.useState(false);
  const [proxyInput, setProxyInput] = React.useState("");
  const [wsProxyMode, setWsProxyMode] = React.useState<"inherit" | "direct" | "custom">("inherit");
  const [savingProxy, setSavingProxy] = React.useState(false);
  const [globalProxyInput, setGlobalProxyInput] = React.useState("");
  const [globalProxyMasked, setGlobalProxyMasked] = React.useState("");
  const [egressMode, setEgressMode] = React.useState<EgressMode>("direct");
  const [mihomoRunning, setMihomoRunning] = React.useState(false);
  const [mihomoMode, setMihomoMode] = React.useState<MihomoMode>("rule");
  const [mihomoMixedPort, setMihomoMixedPort] = React.useState(17890);
  const [mihomoFlags, setMihomoFlags] = React.useState({
    workers: true,
    llm: false,
    webSearch: true,
    selfUpdate: true,
    mcpRemote: false,
    notify: false,
    enrichDns: false,
  });
  const [savingGlobalProxy, setSavingGlobalProxy] = React.useState(false);
  const [testing, setTesting] = React.useState(false);
  const [loaded, setLoaded] = React.useState(false);
  const [loadError, setLoadError] = React.useState("");
  const [loadingSettings, setLoadingSettings] = React.useState(false);
  const [saving, setSaving] = React.useState(false);
  const [savingKey, setSavingKey] = React.useState(false);
  const [pyInterp, setPyInterp] = React.useState("");
  const [workers, setWorkers] = React.useState("3");
  const [savingWorkers, setSavingWorkers] = React.useState(false);
  // 操作约束注入范围(默认都开)。
  const [injectPlanner, setInjectPlanner] = React.useState(true);
  const [injectWorker, setInjectWorker] = React.useState(true);
  // 实验功能:noa 上下文压缩(默认关)。
  const [noaCompaction, setNoaCompaction] = React.useState(false);
  const [defaultTaskMode, setDefaultTaskMode] = React.useState<TaskMode>("security");
  const [savingTaskMode, setSavingTaskMode] = React.useState(false);
  const setWorkMode = usePreferencesStore((s) => s.setWorkMode);
  // 纯前端偏好：不走 /api/settings，直接读写 localStorage。
  const sendMode = useChatSendMode();
  // apply 里"只初始化一次"的受控输入标记。
  const inputsInitializedRef = React.useRef(false);

  const apply = React.useCallback((s: Settings) => {
    setTrafficCapture(!!s.traffic_capture);
    setAgentTrafficBinding(!!s.agent_traffic_binding);
    setWebSearch(!!s.web_search_enabled);
    setBackend(s.web_search_backend || "ddgs");
    setBraveKeySet(!!s.brave_key_set);
    setTavilyKeySet(!!s.tavily_key_set);
    setEgressMode(s.egress_mode ?? (s.global_proxy?.trim() ? "manual" : "direct"));
    setGlobalProxyMasked(s.global_proxy_masked ?? "");
    setMihomoRunning(Boolean(s.mihomo_running));
    setMihomoMode(s.mihomo_mode ?? "rule");
    setMihomoMixedPort(s.mihomo_mixed_port ?? 17890);
    setMihomoFlags({
      workers: s.mihomo_proxy_workers !== false,
      llm: Boolean(s.mihomo_proxy_llm),
      webSearch: s.mihomo_proxy_web_search !== false,
      selfUpdate: s.mihomo_proxy_self_update !== false,
      mcpRemote: Boolean(s.mihomo_proxy_mcp_remote),
      notify: Boolean(s.mihomo_proxy_notify),
      enrichDns: Boolean(s.mihomo_proxy_enrich_dns),
    });
    const rawWsProxy = (s.web_search_proxy ?? "").trim();
    const resolvedWsMode: "inherit" | "direct" | "custom" =
      rawWsProxy === "" ? "inherit" : rawWsProxy.toLowerCase() === "direct" ? "direct" : "custom";
    setWsProxyMode(resolvedWsMode);
    // 受控输入框(代理地址/Python 解释器/并发数)只在**首次加载**时初始化:apply 会在
    // 任意一次保存成功后整体回写,若无条件覆盖,用户在其他输入框里已输入但尚未保存的
    // 内容会被静默改回服务端旧值,看起来就像"输入丢了"。
    if (!inputsInitializedRef.current) {
      inputsInitializedRef.current = true;
      setProxyInput(resolvedWsMode === "custom" ? rawWsProxy : "");
      setGlobalProxyInput(s.global_proxy ?? "");
      setPyInterp(s.python_interpreter ?? "");
      setWorkers(String(s.workers ?? 3));
    }
    setInjectPlanner(s.constraints_inject_planner !== false);
    setInjectWorker(s.constraints_inject_worker !== false);
    setNoaCompaction(!!s.noa_compaction);
    setDefaultTaskMode(s.default_task_mode === "general" ? "general" : "security");
  }, []);

  const changeDefaultTaskMode = (next: TaskMode) => {
    const prev = defaultTaskMode;
    setDefaultTaskMode(next);
    setSavingTaskMode(true);
    api
      .setSettings({ default_task_mode: next })
      .then((s) => {
        apply(s);
        setWorkMode(next);
        setLocalStorageValue(WORK_MODE_STORAGE_KEY, next);
        toast.success(next === "general" ? "默认任务模式已切换为「通用自主工作」" : "默认任务模式已切换为「安全渗透测试」");
      })
      .catch((e) => {
        setDefaultTaskMode(prev);
        toast.error(`保存失败：${(e as Error).message}`);
      })
      .finally(() => setSavingTaskMode(false));
  };

  const saveWorkers = () => {
    const n = Number(workers);
    if (!Number.isInteger(n) || n <= 0) {
      toast.error("并发数必须是大于 0 的整数");
      return;
    }
    setSavingWorkers(true);
    api
      .setSettings({ workers: n })
      .then((s) => {
        apply(s);
        toast.success("已保存并发工作 agent 数（对之后启动的任务生效）");
      })
      .catch((e) => toast.error("保存失败：" + (e as Error).message))
      .finally(() => setSavingWorkers(false));
  };

  const savePython = () => {
    setSaving(true);
    api
      .setSettings({ python_interpreter: pyInterp.trim() })
      .then((s) => {
        apply(s);
        toast.success("已保存 Python 解释器配置");
      })
      .catch((e) => toast.error("保存失败：" + (e as Error).message))
      .finally(() => setSaving(false));
  };
  const detectPython = () => {
    setSaving(true);
    api
      .detectPython()
      .then((r) => setPyInterp(r.python_interpreter))
      .catch(() => undefined)
      .finally(() => setSaving(false));
  };

  const loadSeqRef = React.useRef(0);
  const loadSettings = React.useCallback(() => {
    const seq = ++loadSeqRef.current;
    setLoadingSettings(true);
    setLoadError("");
    api
      .settings()
      .then((s) => {
        if (seq !== loadSeqRef.current) return;
        apply(s);
        setLoaded(true);
      })
      .catch((e: unknown) => {
        if (seq !== loadSeqRef.current) return;
        // 加载失败时必须保持 loaded=false，避免页面用默认初值解锁编辑并在保存时覆盖真实配置。
        const msg = (e as Error)?.message ?? String(e);
        setLoadError(msg);
        toast.error(`加载系统配置失败：${msg}`);
      })
      .finally(() => {
        if (seq === loadSeqRef.current) setLoadingSettings(false);
      });
  }, [apply]);

  React.useEffect(() => {
    loadSettings();
    const onProxyChanged = () => loadSettings();
    window.addEventListener(PROXY_CHANGED_EVENT, onProxyChanged);
    return () => {
      loadSeqRef.current++;
      window.removeEventListener(PROXY_CHANGED_EVENT, onProxyChanged);
    };
  }, [loadSettings]);

  const toggleTraffic = (v: boolean) => {
    setTrafficCapture(v); // optimistic
    setSaving(true);
    api
      .setSettings({ traffic_capture: v })
      .then((s) => {
        apply(s);
        notifyProxyChanged();
      })
      .catch(() => setTrafficCapture(!v)) // revert on failure
      .finally(() => setSaving(false));
  };

  const toggleInjectPlanner = (v: boolean) => {
    setInjectPlanner(v); // optimistic
    api
      .setSettings({ constraints_inject_planner: v })
      .then(apply)
      .catch(() => setInjectPlanner(!v)); // revert on failure
  };

  const toggleAgentTrafficBinding = (v: boolean) => {
    setAgentTrafficBinding(v);
    setSaving(true);
    api
      .setSettings({ agent_traffic_binding: v })
      .then((s) => {
        apply(s);
        toast.success(v ? "已开启 Agent 自动绑定流量" : "已关闭 Agent 自动绑定流量");
      })
      .catch((e) => {
        setAgentTrafficBinding(!v);
        toast.error(`保存失败：${(e as Error).message}`);
      })
      .finally(() => setSaving(false));
  };

  const toggleInjectWorker = (v: boolean) => {
    setInjectWorker(v); // optimistic
    api
      .setSettings({ constraints_inject_worker: v })
      .then(apply)
      .catch(() => setInjectWorker(!v)); // revert on failure
  };

  const toggleNoaCompaction = (v: boolean) => {
    setNoaCompaction(v); // optimistic
    api
      .setSettings({ noa_compaction: v })
      .then((s) => {
        apply(s);
        toast.success(v ? "已开启 noa 上下文压缩（对之后启动的运行生效）" : "已关闭 noa 上下文压缩（恢复内置压缩）");
      })
      .catch((e) => {
        setNoaCompaction(!v); // revert on failure
        toast.error(`保存失败：${(e as Error).message}`);
      });
  };

  // Persist a web-search patch (enable and/or backend). Optimistic with refetch.
  const saveWebSearch = (patch: Partial<Settings>) => {
    setSaving(true);
    api
      .setSettings(patch)
      .then((s) => {
        apply(s);
        toast.success("已保存网络搜索配置");
      })
      .catch((e) => {
        toast.error("保存失败：" + (e as Error).message);
        api
          .settings()
          .then(apply)
          .catch(() => undefined);
      })
      .finally(() => setSaving(false));
  };

  const saveBraveKey = () => {
    setSavingKey(true);
    api
      .setSettings({ brave_search_api_key: braveKeyInput })
      .then((s) => {
        apply(s);
        setBraveKeyInput("");
        toast.success("已保存 Brave API Key");
      })
      .catch((e) => toast.error("保存失败：" + (e as Error).message))
      .finally(() => setSavingKey(false));
  };

  const saveTavilyKey = () => {
    setSavingTavilyKey(true);
    api
      .setSettings({ tavily_search_api_key: tavilyKeyInput })
      .then((s) => {
        apply(s);
        setTavilyKeyInput("");
        toast.success("已保存 Tavily API Key");
      })
      .catch((e) => toast.error("保存失败：" + (e as Error).message))
      .finally(() => setSavingTavilyKey(false));
  };

  const changeWsProxyMode = (next: "inherit" | "direct" | "custom") => {
    setWsProxyMode(next);
    if (next === "custom") return;
    setSavingProxy(true);
    const val = next === "direct" ? "direct" : "";
    api
      .setSettings({ web_search_proxy: val })
      .then((s) => {
        apply(s);
        notifyProxyChanged();
        toast.success(next === "direct" ? "网络搜索代理已设为「强制直连」" : "网络搜索代理已设为「跟随系统出口 / Mihomo」");
      })
      .catch((e) => toast.error("保存失败：" + (e as Error).message))
      .finally(() => setSavingProxy(false));
  };

  const saveProxy = () => {
    const val = proxyInput.trim();
    if (!val) {
      toast.error("请输入独立代理 URL，或切换为「跟随系统出口 / 强制直连」");
      return;
    }
    setSavingProxy(true);
    api
      .setSettings({ web_search_proxy: val })
      .then((s) => {
        apply(s);
        notifyProxyChanged();
        toast.success("已保存网络搜索独立代理");
      })
      .catch((e) => toast.error("保存失败：" + (e as Error).message))
      .finally(() => setSavingProxy(false));
  };

  const saveGlobalProxy = () => {
    setSavingGlobalProxy(true);
    api
      .setSettings({ global_proxy: globalProxyInput.trim() })
      .then((s) => {
        apply(s);
        notifyProxyChanged();
        toast.success(globalProxyInput.trim() ? "已保存外部代理地址" : "已清除外部代理地址");
      })
      .catch((e) => toast.error("保存失败：" + (e as Error).message))
      .finally(() => setSavingGlobalProxy(false));
  };

  // Run a real "test" search ("test") against the CURRENT form values (backend +
  // proxy + entered key), falling back to saved values server-side. Toasts result.
  const runTest = () => {
    setTesting(true);
    const effectiveWsProxy = wsProxyMode === "inherit" ? "" : wsProxyMode === "direct" ? "direct" : proxyInput.trim();
    api
      .testWebSearch({
        web_search_backend: backend,
        web_search_proxy: effectiveWsProxy,
        brave_search_api_key: braveKeyInput,
        tavily_search_api_key: tavilyKeyInput,
      })
      .then((r) => {
        if (r.ok) toast.success(`搜索测试成功 · ${r.backend} 返回 ${r.count} 条结果`);
        else toast.error("搜索测试失败：" + (r.error || "未知错误"));
      })
      .catch((e) => toast.error("搜索测试失败：" + (e as Error).message))
      .finally(() => setTesting(false));
  };

  // brave-free selected but no key stored and none being entered → tool stays off.
  const braveNeedsKey = webSearch && backend === "brave-free" && !braveKeySet;

  return (
    <div className="flex flex-1 flex-col gap-4 md:gap-6">
      <div>
        <h1 className="text-xl font-semibold tracking-tight">系统配置</h1>
        <p className="text-muted-foreground text-sm">全局运行时开关</p>
      </div>

      {loadError && !loaded && (
        <Alert variant="destructive">
          <AlertDescription className="flex flex-wrap items-center justify-between gap-2">
            <span>加载系统配置失败：{loadError}（配置项已锁定以防误覆盖）</span>
            <Button variant="outline" size="sm" disabled={loadingSettings} onClick={loadSettings}>
              {loadingSettings ? "重试中…" : "重试"}
            </Button>
          </AlertDescription>
        </Alert>
      )}

      {/* 多列而非 grid：网络搜索卡片比其余高数倍，且高度随所选后端变化（brave/tavily
          的 key 输入是条件渲染）。grid 会按最高的一张撑满整行、在旁边留下大片空白，
          多列则自动按内容高度平衡填充。卡片间距靠 mb 而非 gap——多列布局下
          column-gap 只管列间距，行间距要由子元素自己给。 */}
      <div className="columns-1 gap-4 md:gap-6 lg:columns-2">
        <UpdateCard />

        {/* F110 的后端只把磁盘水位发到 API 与日志里，页面上一直看不到；这里把
            /api/stats 的 disk 字段接出来（走需登录端点才有盘符与绝对路径）。 */}
        <DiskCard />

        <Card className="mb-4 break-inside-avoid md:mb-6">
          <CardHeader>
            <CardTitle className="flex items-center gap-2 text-base">
              <BriefcaseIcon className="size-4" />
              默认任务模式
            </CardTitle>
            <CardDescription>
              控制平台侧栏工作区视图与新建任务的默认运行模式，可随时在侧栏顶部或新建任务时按单任务覆盖：
              <br />• <b>安全渗透测试</b>：启用漏洞发现、资产覆盖度、MITM 流量捕获与资产拦截。
              <br />• <b>通用自主工作</b>：面向 24h 软件研发、深度调研、数据分析与长周期自主执行，聚焦里程碑与交付物沉淀。
            </CardDescription>
          </CardHeader>
          <CardContent className="flex items-center justify-between gap-4">
            <Label htmlFor="default-task-mode" className="text-sm font-normal text-muted-foreground">
              当前默认：{defaultTaskMode === "general" ? "通用自主工作" : "安全渗透测试"}
            </Label>
            <Select
              value={defaultTaskMode}
              disabled={!loaded || savingTaskMode}
              onValueChange={(v) => changeDefaultTaskMode(v as TaskMode)}
            >
              <SelectTrigger id="default-task-mode" className="w-44">
                <SelectValue />
              </SelectTrigger>
              <SelectContent>
                <SelectItem value="security">安全渗透测试</SelectItem>
                <SelectItem value="general">通用自主工作</SelectItem>
              </SelectContent>
            </Select>
          </CardContent>
        </Card>

        <Card className="mb-4 break-inside-avoid md:mb-6">
          <CardHeader>
            <CardTitle className="flex items-center gap-2 text-base">
              <RadioTowerIcon className="size-4" />
              流量捕获
            </CardTitle>
            <CardDescription>
              开启后，所有 Agent 的 HTTP 流量经记录代理全量落库，并向 Agent 注入 traffic_search / traffic_get
              工具与代理配置（提示词含代理说明）。
              <br />
              关闭（默认）时不记录任何流量：Agent
              <b>不会</b>拿到代理配置与流量工具，提示词也<b>不含</b>代理相关内容。切换后会即时重建 Agent 生效。
            </CardDescription>
          </CardHeader>
          <CardContent className="flex items-center justify-between gap-4">
            <Label htmlFor="traffic-capture" className="text-sm font-normal text-muted-foreground">
              {trafficCapture ? "已开启 · 正在记录流量并注入代理" : "已关闭 · 不记录、不注入代理"}
            </Label>
            <Switch
              id="traffic-capture"
              checked={trafficCapture}
              disabled={!loaded || saving}
              onCheckedChange={toggleTraffic}
            />
          </CardContent>
        </Card>

        <Card className="mb-4 break-inside-avoid md:mb-6">
          <CardHeader>
            <CardTitle className="flex items-center gap-2 text-base">
              <RadioTowerIcon className="size-4" />
              Agent 自动绑定流量
            </CardTitle>
            <CardDescription id="agent-traffic-binding-description">
              默认关闭。开启后，漏洞入库时触发的报告 Agent 会核对已有 HTTP 请求/响应，关联对应流量后再编写报告。
              <b>查阅数据包及额外的工具调用会增加 Token 消耗。</b>
              <br />
              TCP、未抓包或没有匹配流量时仍可正常上报。此开关不影响流量捕获、人工绑定及已保存证据的查看。 对下一轮 Agent
              生效；关闭后会立即拒绝新的自动绑定。
            </CardDescription>
          </CardHeader>
          <CardContent className="flex items-center justify-between gap-4">
            <Label htmlFor="agent-traffic-binding" className="text-sm font-normal text-muted-foreground">
              {agentTrafficBinding ? "已开启 · 会增加 Token 消耗" : "已关闭 · 可继续人工绑定"}
            </Label>
            <Switch
              id="agent-traffic-binding"
              aria-describedby="agent-traffic-binding-description"
              checked={agentTrafficBinding}
              disabled={!loaded || saving}
              onCheckedChange={toggleAgentTrafficBinding}
            />
          </CardContent>
        </Card>

        <Card className="mb-4 break-inside-avoid md:mb-6">
          <CardHeader>
            <div className="flex flex-wrap items-center justify-between gap-2">
              <CardTitle className="flex items-center gap-2 text-base">
                <GlobeIcon className="size-4" />
                出网代理摘要
              </CardTitle>
              {egressMode === "mihomo" ? (
                <Badge
                  variant="outline"
                  className={
                    mihomoRunning
                      ? "border-emerald-500/40 bg-emerald-500/10 text-emerald-700 dark:text-emerald-300"
                      : "border-amber-500/40 bg-amber-500/10 text-amber-700 dark:text-amber-300"
                  }
                >
                  {mihomoRunning ? `Mihomo 内核 · ${mihomoMode.toUpperCase()} · :${mihomoMixedPort}` : "Mihomo 内核（已停止）"}
                </Badge>
              ) : egressMode === "manual" ? (
                <Badge variant="outline" className="border-blue-500/40 bg-blue-500/10 text-blue-700 dark:text-blue-300">
                  外部代理
                </Badge>
              ) : (
                <Badge variant="secondary">直连</Badge>
              )}
            </div>
            <CardDescription>
              全平台出网出口由「网络代理」统一收口管理，涵盖 Worker / 浏览器 MCP / 系统更新 / 资产探测及按需开启的
              LLM / 搜索 / 通知通道。安全模式开启流量捕获时自动串联为 <code>MITM → 出口代理</code>。
            </CardDescription>
          </CardHeader>
          <CardContent className="flex flex-col gap-3">
            {/* 通道接管状态徽章 */}
            <div className="flex flex-wrap items-center gap-1.5">
              {(
                [
                  { label: "Worker", on: egressMode === "mihomo" ? mihomoFlags.workers : egressMode === "manual" && Boolean(globalProxyMasked) },
                  { label: "LLM", on: egressMode === "mihomo" && mihomoFlags.llm },
                  { label: "搜索", on: egressMode === "mihomo" ? mihomoFlags.webSearch : egressMode === "manual" && Boolean(globalProxyMasked) },
                  { label: "更新", on: egressMode === "mihomo" ? mihomoFlags.selfUpdate : egressMode === "manual" && Boolean(globalProxyMasked) },
                  { label: "通知", on: egressMode === "mihomo" && mihomoFlags.notify },
                  { label: "远程 MCP", on: egressMode === "mihomo" && mihomoFlags.mcpRemote },
                  { label: "DNS", on: egressMode === "mihomo" && mihomoFlags.enrichDns },
                ] as const
              ).map((ch) => (
                <Badge
                  key={ch.label}
                  variant="outline"
                  className={
                    ch.on
                      ? "border-emerald-500/30 bg-emerald-500/10 text-emerald-700 dark:text-emerald-300"
                      : "text-muted-foreground"
                  }
                >
                  {ch.label} {ch.on ? "✓" : "直连"}
                </Badge>
              ))}
            </div>

            {egressMode === "mihomo" ? (
              <div className="flex items-start gap-2 rounded-lg border bg-muted/30 p-3 text-muted-foreground text-xs leading-relaxed">
                <LockIcon className="mt-0.5 size-3.5 shrink-0 text-emerald-600 dark:text-emerald-400" />
                <div>
                  当前由 <b>Mihomo 内核托管</b>（<code>127.0.0.1:{mihomoMixedPort}</code>
                  ），传统外部代理输入框已自动锁定以消除双代理冲突。
                  {globalProxyMasked && (
                    <span className="mt-1 block">
                      （已忽略旧外部代理 <code>{globalProxyMasked}</code>）
                    </span>
                  )}
                </div>
              </div>
            ) : egressMode === "manual" ? (
              <div className="flex flex-col gap-2">
                <Label htmlFor="global-proxy" className="text-sm font-normal text-muted-foreground">
                  外部代理地址（支持 http / https / socks5 / socks5h）
                </Label>
                <div className="flex items-center gap-2">
                  <Input
                    id="global-proxy"
                    autoComplete="off"
                    className="font-mono text-xs"
                    placeholder="http://127.0.0.1:7890 或 socks5h://user:pass@host:1080"
                    value={globalProxyInput}
                    disabled={!loaded || savingGlobalProxy}
                    onChange={(e) => setGlobalProxyInput(e.target.value)}
                  />
                  <Button type="button" onClick={saveGlobalProxy} disabled={!loaded || savingGlobalProxy}>
                    保存
                  </Button>
                </div>
                {globalProxyMasked && (
                  <p className="font-mono text-muted-foreground text-xs">当前已保存：{globalProxyMasked}</p>
                )}
              </div>
            ) : (
              <p className="rounded-lg border bg-muted/30 p-3 text-muted-foreground text-xs">
                当前处于<b>直连模式</b>，系统已自动屏蔽宿主机 <code>HTTP_PROXY</code> / <code>ALL_PROXY</code>{" "}
                环境变量漂移。如需启用 Mihomo 代理内核或配置外部代理，请前往「网络代理」。
              </p>
            )}

            <div className="flex justify-end">
              <Link href="/system/proxy">
                <Button type="button" variant="outline" size="sm">
                  前往网络代理配置
                  <ArrowRightIcon className="size-3.5" />
                </Button>
              </Link>
            </div>
          </CardContent>
        </Card>

        <Card className="mb-4 break-inside-avoid md:mb-6">
          <CardHeader>
            <CardTitle className="flex items-center gap-2 text-base">
              <ShieldAlertIcon className="size-4" />
              操作约束注入
            </CardTitle>
            <CardDescription>
              开启后，把每个任务的<b>操作约束</b>（在任务总览「操作约束」里维护的 allow/deny 条目）拼进对应 Agent
              的系统提示，用来框定探索边界（如「仅测当前端口」「禁止爆破」）。
              <br />
              可分别控制注入到 <b>规划者（planner）</b>与 <b>执行者（worker）</b>
              ；默认都开。切换即时生效（下一轮读取），无需重建 Agent。关闭后该 Agent 不再看到约束。
            </CardDescription>
          </CardHeader>
          <CardContent className="flex flex-col gap-4">
            <div className="flex items-center justify-between gap-4">
              <Label htmlFor="inject-planner" className="text-sm font-normal text-muted-foreground">
                注入规划者（planner）{injectPlanner ? " · 已开启" : " · 已关闭"}
              </Label>
              <Switch
                id="inject-planner"
                checked={injectPlanner}
                disabled={!loaded}
                onCheckedChange={toggleInjectPlanner}
              />
            </div>
            <div className="flex items-center justify-between gap-4">
              <Label htmlFor="inject-worker" className="text-sm font-normal text-muted-foreground">
                注入执行者（worker）{injectWorker ? " · 已开启" : " · 已关闭"}
              </Label>
              <Switch
                id="inject-worker"
                checked={injectWorker}
                disabled={!loaded}
                onCheckedChange={toggleInjectWorker}
              />
            </div>
          </CardContent>
        </Card>

        <Card className="mb-4 break-inside-avoid md:mb-6">
          <CardHeader>
            <CardTitle className="flex items-center gap-2 text-base">
              <FlaskConicalIcon className="size-4" />
              实验功能
            </CardTitle>
            <CardDescription>
              尚在验证中的机制，默认关闭。可能改变 Agent 行为或影响稳定性，请在了解影响后启用。
              <br />
              <b>noa 上下文压缩</b>：由模型主动压缩长对话历史（norma v0.4.0）。开启后平台接入的四类 Agent（
              <b>规划者 / 执行者 / 主 Agent / 对话</b>）改用 noa 接管上下文，取代内置压缩，
              压缩原文会归档到任务工作目录下便于回溯。切换即时生效（对之后启动的运行生效），无需重建 Agent；
              关闭后立即恢复内置压缩。
            </CardDescription>
          </CardHeader>
          <CardContent className="flex items-center justify-between gap-4">
            <Label htmlFor="noa-compaction" className="text-sm font-normal text-muted-foreground">
              noa 上下文压缩{noaCompaction ? " · 已开启" : " · 已关闭"}
            </Label>
            <Switch
              id="noa-compaction"
              checked={noaCompaction}
              disabled={!loaded}
              onCheckedChange={toggleNoaCompaction}
            />
          </CardContent>
        </Card>

        <Card className="mb-4 break-inside-avoid md:mb-6">
          <CardHeader>
            <CardTitle className="flex items-center gap-2 text-base">
              <SearchIcon className="size-4" />
              网络搜索
            </CardTitle>
            <CardDescription>
              这是网络搜索的<b>总开关 + 来源配置</b>。开启后，才能在<b>每个 Agent 的配置</b>里单独选择是否启用
              <b>web_search</b>（仅返回标题/链接/摘要，不抓取正文；抓取由 WebFetch 负责）。网络搜索<b>不走</b>
              记录代理，独立于流量捕获。
              <br />
              来源可选 <b>DuckDuckGo（ddgs）</b>（无需 Key）、<b>Brave（免费版）</b>（需填写 Brave API Key）、{" "}
              <b>Tavily</b>（需填写 Tavily API Key）或 <b>DeepSeek</b>（复用当前 LLM 配置）。总开关关闭时，各
              Agent 的网络搜索开关不可用。
            </CardDescription>
          </CardHeader>
          <CardContent className="flex flex-col gap-4">
            <div className="flex items-center justify-between gap-4">
              <Label htmlFor="web-search" className="text-sm font-normal text-muted-foreground">
                {webSearch ? "总开关已开启 · 可在各 Agent 配置里单独启用" : "已关闭 · 各 Agent 无法启用网络搜索"}
              </Label>
              <Switch
                id="web-search"
                checked={webSearch}
                disabled={!loaded || saving}
                onCheckedChange={(v) => {
                  setWebSearch(v); // optimistic
                  saveWebSearch({ web_search_enabled: v });
                }}
              />
            </div>

            {webSearch && (
              <div className="flex items-center justify-between gap-4">
                <Label className="text-sm font-normal text-muted-foreground">搜索来源</Label>
                <Select
                  value={backend}
                  disabled={!loaded || saving}
                  onValueChange={(v) => {
                    setBackend(v); // optimistic
                    saveWebSearch({ web_search_backend: v });
                  }}
                >
                  <SelectTrigger className="w-48 shrink-0">
                    <SelectValue placeholder="选择来源" />
                  </SelectTrigger>
                  <SelectContent>
                    <SelectItem value="ddgs">DuckDuckGo（ddgs · 免费无 Key）</SelectItem>
                    <SelectItem value="brave-free">Brave（免费版 · 需 Key）</SelectItem>
                    <SelectItem value="tavily">Tavily（需 Key）</SelectItem>
                    <SelectItem value="deepseek">DeepSeek（官方）</SelectItem>
                  </SelectContent>
                </Select>
              </div>
            )}

            {webSearch && backend === "deepseek" && (
              <div className="border-border/60 bg-muted/30 flex flex-col gap-2 rounded-md border p-3">
                <p className="text-sm font-medium">DeepSeek 官方联网搜索</p>
                <p className="text-muted-foreground text-xs leading-relaxed">
                  该来源直接复用<b>当前激活的 LLM 配置</b>。因此它
                  <b>仅支持 DeepSeek 官方模型</b>，且该配置<b>必须使用 anthropic 协议</b>
                  ——DeepSeek 的 OpenAI 协议端点不支持服务端搜索。切换 LLM 配置后此来源可能失效。
                </p>
                <p className="text-muted-foreground text-xs leading-relaxed">
                  与其它来源不同，搜索由 <b>DeepSeek 服务端执行</b>：每次搜索会额外消耗一次模型调用（产生 Token
                  费用），且<b>不计入流量留痕</b>；代理路由默认<b>继承当前激活 LLM 配置的代理策略</b>
                  （受全局 Mihomo「代理 LLM 供应商」或该模型自定义代理控制），除非在下方显式覆盖为「强制直连」或「独立代理
                  URL」。返回结果<b>只有标题和链接</b>（无摘要），需要正文时由 WebFetch 抓取。
                </p>
                <p className="text-muted-foreground text-xs leading-relaxed">
                  是否满足上述条件由你自行确认，系统不做拦截；可用下方「测试搜索」按钮实际跑一次来验证。
                </p>
              </div>
            )}

            {webSearch && backend === "brave-free" && (
              <div className="flex flex-col gap-2">
                <Label htmlFor="brave-key" className="text-sm font-normal text-muted-foreground">
                  Brave Search API Key
                  {braveKeySet && <span className="ml-2 text-xs text-emerald-500">已配置</span>}
                </Label>
                <div className="flex items-center gap-2">
                  <Input
                    id="brave-key"
                    type="password"
                    autoComplete="off"
                    placeholder={braveKeySet ? "已配置（留空则不变）" : "输入 Brave API Key"}
                    value={braveKeyInput}
                    disabled={!loaded || savingKey}
                    onChange={(e) => setBraveKeyInput(e.target.value)}
                  />
                  <Button
                    type="button"
                    onClick={saveBraveKey}
                    disabled={!loaded || savingKey || braveKeyInput.trim() === ""}
                  >
                    保存
                  </Button>
                </div>
                {braveNeedsKey && (
                  <p className="text-xs text-amber-500">
                    已选择 Brave 但尚未配置 Key —— 在保存 Key 之前，搜索工具不会启用。
                  </p>
                )}
                <p className="text-muted-foreground text-xs">
                  免费版额度约 2,000 次/月。前往 https://brave.com/search/api/ 获取 Key。
                </p>
              </div>
            )}

            {webSearch && backend === "tavily" && (
              <div className="flex flex-col gap-2">
                <Label htmlFor="tavily-key" className="text-sm font-normal text-muted-foreground">
                  Tavily Search API Key
                  {tavilyKeySet && <span className="ml-2 text-xs text-emerald-500">已配置</span>}
                </Label>
                <div className="flex items-center gap-2">
                  <Input
                    id="tavily-key"
                    type="password"
                    autoComplete="off"
                    placeholder={tavilyKeySet ? "已配置（留空则不变）" : "输入 Tavily API Key（tvly-…）"}
                    value={tavilyKeyInput}
                    disabled={!loaded || savingTavilyKey}
                    onChange={(e) => setTavilyKeyInput(e.target.value)}
                  />
                  <Button
                    type="button"
                    onClick={saveTavilyKey}
                    disabled={!loaded || savingTavilyKey || tavilyKeyInput.trim() === ""}
                  >
                    保存
                  </Button>
                </div>
                {webSearch && backend === "tavily" && !tavilyKeySet && (
                  <p className="text-xs text-amber-500">
                    已选择 Tavily 但尚未配置 Key —— 在保存 Key 之前，搜索工具不会启用。
                  </p>
                )}
                <p className="text-muted-foreground text-xs">前往 https://tavily.com 注册并获取 API Key。</p>
              </div>
            )}

            {webSearch && (
              <div className="flex flex-col gap-2.5">
                <div className="flex items-center justify-between gap-4">
                  <Label htmlFor="ws-proxy-mode" className="text-sm font-normal text-muted-foreground">
                    出口代理策略
                  </Label>
                  <Select
                    value={wsProxyMode}
                    disabled={!loaded || savingProxy}
                    onValueChange={(v) => changeWsProxyMode(v as "inherit" | "direct" | "custom")}
                  >
                    <SelectTrigger id="ws-proxy-mode" className="w-60 shrink-0">
                      <SelectValue />
                    </SelectTrigger>
                    <SelectContent>
                      <SelectItem value="inherit">跟随系统出口 / Mihomo（推荐）</SelectItem>
                      <SelectItem value="direct">强制直连</SelectItem>
                      <SelectItem value="custom">独立代理 URL</SelectItem>
                    </SelectContent>
                  </Select>
                </div>

                {wsProxyMode === "custom" && (
                  <div className="flex items-center gap-2">
                    <Input
                      id="ws-proxy"
                      autoComplete="off"
                      className="font-mono text-xs"
                      placeholder="http://host:port 或 socks5h://host:port"
                      value={proxyInput}
                      disabled={!loaded || savingProxy}
                      onChange={(e) => setProxyInput(e.target.value)}
                    />
                    <Button type="button" onClick={saveProxy} disabled={!loaded || savingProxy}>
                      保存
                    </Button>
                  </div>
                )}

                <p className="text-muted-foreground text-xs">
                  {wsProxyMode === "inherit"
                    ? backend === "deepseek"
                      ? "当前跟随激活 LLM 配置的代理策略（不走 MITM 流量录制）。"
                      : egressMode === "mihomo" && mihomoFlags.webSearch
                        ? `当前跟随 Mihomo 内核出口（127.0.0.1:${mihomoMixedPort}），不走 MITM 流量录制。`
                        : egressMode === "manual" && globalProxyMasked
                          ? `当前跟随外部系统代理（${globalProxyMasked}），不走 MITM 流量录制。`
                          : "当前跟随系统出口（直连），可在「网络代理」中统一开启接管。"
                    : wsProxyMode === "direct"
                      ? "已强制直连搜索端点，忽略全局代理与 Mihomo 设置。"
                      : "仅网络搜索使用该独立代理 URL（支持 http/https/socks5/socks5h），优先级高于系统出口。"}
                </p>
              </div>
            )}

            {webSearch && (
              <div className="flex items-center justify-between gap-4 border-t pt-4">
                <p className="text-muted-foreground text-xs">
                  用当前配置（来源 + 代理 + Key）实际搜索一次「test」，验证是否可用。
                </p>
                <Button
                  type="button"
                  variant="outline"
                  onClick={runTest}
                  disabled={!loaded || testing}
                  className="shrink-0"
                >
                  {testing ? "测试中…" : "测试搜索"}
                </Button>
              </div>
            )}
          </CardContent>
        </Card>

        <Card className="mb-4 break-inside-avoid md:mb-6">
          <CardHeader>
            <CardTitle className="flex items-center gap-2 text-base">
              <RadioTowerIcon className="size-4" />
              自定义脚本 · Python 解释器
            </CardTitle>
            <CardDescription>
              自定义 <b>script</b> 类型工具用它跑 Python。开机会自动检测（python3 优先）；此处可手填 venv /
              特定版本的绝对路径，留空则运行时自动检测。
            </CardDescription>
          </CardHeader>
          <CardContent className="flex flex-col gap-3">
            <div className="flex items-center gap-2">
              <Input
                className="font-mono text-sm"
                placeholder="/usr/bin/python3（留空=自动检测）"
                value={pyInterp}
                disabled={!loaded || saving}
                onChange={(e) => setPyInterp(e.target.value)}
              />
              <Button variant="outline" onClick={detectPython} disabled={!loaded || saving}>
                重新检测
              </Button>
              <Button onClick={savePython} disabled={!loaded || saving}>
                保存
              </Button>
            </div>
          </CardContent>
        </Card>

        <Card className="mb-4 break-inside-avoid md:mb-6">
          <CardHeader>
            <CardTitle className="flex items-center gap-2 text-base">
              <CpuIcon className="size-4" />
              工作并发 · Work Agent 数
            </CardTitle>
            <CardDescription>
              每个任务并发运行的工作 agent 数量（默认 3）。数值越大并发探测越多、消耗也越高。修改后
              <b>对之后启动的任务生效</b>，正在运行的任务不受影响。
            </CardDescription>
          </CardHeader>
          <CardContent className="flex flex-col gap-3">
            <div className="flex items-center gap-2">
              <Input
                type="number"
                min={1}
                className="w-32 font-mono text-sm"
                placeholder="3"
                value={workers}
                disabled={!loaded || savingWorkers}
                onChange={(e) => setWorkers(e.target.value)}
              />
              <Button onClick={saveWorkers} disabled={!loaded || savingWorkers}>
                保存
              </Button>
            </div>
          </CardContent>
        </Card>

        <Card className="mb-4 break-inside-avoid md:mb-6">
          <CardHeader>
            <CardTitle className="flex items-center gap-2 text-base">
              <KeyboardIcon className="size-4" />
              会话输入框发送键位
            </CardTitle>
            <CardDescription>
              对话页与任务详情的主 Agent 会话输入框共用此设置，选择后立即生效、无需保存。
              <br />
              该偏好<b>只存在本浏览器</b>，不随账号同步，换浏览器或清理站点数据后需重新设置。
            </CardDescription>
          </CardHeader>
          <CardContent className="flex items-center justify-between gap-4">
            <Label htmlFor="chat-send-mode" className="text-sm font-normal text-muted-foreground">
              发送方式
            </Label>
            <Select value={sendMode} onValueChange={(v) => setChatSendMode(v as ChatSendMode)}>
              <SelectTrigger id="chat-send-mode" className="w-72">
                <SelectValue />
              </SelectTrigger>
              <SelectContent>
                {CHAT_SEND_MODE_OPTIONS.map((option) => (
                  <SelectItem key={option.value} value={option.value}>
                    {option.label}
                  </SelectItem>
                ))}
              </SelectContent>
            </Select>
          </CardContent>
        </Card>
      </div>
    </div>
  );
}
