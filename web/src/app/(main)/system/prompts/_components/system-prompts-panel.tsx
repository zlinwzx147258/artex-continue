"use client";

import * as React from "react";

import Link from "next/link";

import {
  AlertCircleIcon,
  BotIcon,
  CheckIcon,
  ChevronDownIcon,
  ChevronUpIcon,
  CopyIcon,
  ExternalLinkIcon,
  EyeIcon,
  GitCompareIcon,
  HistoryIcon,
  Loader2Icon,
  LockIcon,
  PlayIcon,
  RotateCcwIcon,
  SaveIcon,
  SearchIcon,
  SlidersHorizontalIcon,
  SparklesIcon,
  Undo2Icon,
} from "lucide-react";
import { toast } from "sonner";

import { Alert, AlertDescription } from "@/components/ui/alert";
import {
  AlertDialog,
  AlertDialogAction,
  AlertDialogCancel,
  AlertDialogContent,
  AlertDialogDescription,
  AlertDialogFooter,
  AlertDialogHeader,
  AlertDialogTitle,
} from "@/components/ui/alert-dialog";
import { Badge } from "@/components/ui/badge";
import { Button } from "@/components/ui/button";
import { Card, CardContent, CardDescription, CardHeader, CardTitle } from "@/components/ui/card";
import {
  Dialog,
  DialogContent,
  DialogDescription,
  DialogHeader,
  DialogTitle,
} from "@/components/ui/dialog";
import { Input } from "@/components/ui/input";
import { Label } from "@/components/ui/label";
import { Select, SelectContent, SelectItem, SelectTrigger, SelectValue } from "@/components/ui/select";
import { Separator } from "@/components/ui/separator";
import { Tabs, TabsContent, TabsList, TabsTrigger } from "@/components/ui/tabs";
import { Textarea } from "@/components/ui/textarea";
import { Tooltip, TooltipContent, TooltipTrigger } from "@/components/ui/tooltip";
import { api } from "@/lib/api";
import type {
  AgentDetail,
  PromptAgentOverview,
  PromptPreviewResult,
  PromptVersion,
  TaskMode,
} from "@/lib/types";
import { cn } from "@/lib/utils";

import { PromptDiffView } from "./prompt-diff-view";

const DIFF_DRAFT_KEY = "__draft__";
const DIFF_DEFAULT_KEY = "__default__";

function formatShortTime(ts?: string): string {
  if (!ts) return "—";
  const d = new Date(ts);
  if (Number.isNaN(d.getTime())) return ts;
  return d.toLocaleString("zh-CN", {
    month: "2-digit",
    day: "2-digit",
    hour: "2-digit",
    minute: "2-digit",
  });
}

function defaultLabelForAgentMode(agentMode?: string): { badge: string; resetBtn: string; compareBtn: string; diffLabel: string } {
  if (agentMode === "security") {
    return {
      badge: "原版默认",
      resetBtn: "恢复原版默认",
      compareBtn: "对比原版默认",
      diffLabel: "原版默认提示词",
    };
  }
  return {
    badge: "内置默认",
    resetBtn: "恢复内置默认",
    compareBtn: "对比内置默认",
    diffLabel: "内置默认提示词",
  };
}

function groupAgents(agents: PromptAgentOverview[]): { label: string; items: PromptAgentOverview[] }[] {
  const orchestration: PromptAgentOverview[] = [];
  const assistantAuto: PromptAgentOverview[] = [];
  const customShared: PromptAgentOverview[] = [];

  for (const a of agents) {
    if (a.mode === "shared" || a.category === "custom") {
      customShared.push(a);
    } else if (a.category === "orchestration") {
      orchestration.push(a);
    } else {
      assistantAuto.push(a);
    }
  }

  return [
    { label: "编排核心", items: orchestration },
    { label: "对话与自动化", items: assistantAuto },
    { label: "自定义 · 双模式", items: customShared },
  ].filter((g) => g.items.length > 0);
}

export interface SystemPromptsPanelProps {
  mode: TaskMode;
  agents: PromptAgentOverview[];
  initialAgentKey?: string | null;
  onOverviewRefresh: () => void;
}

export function SystemPromptsPanel({
  mode,
  agents,
  initialAgentKey,
  onOverviewRefresh,
}: SystemPromptsPanelProps) {
  const [search, setSearch] = React.useState("");
  const [selectedKey, setSelectedKey] = React.useState<string>(() => {
    if (initialAgentKey && agents.some((a) => a.key === initialAgentKey)) return initialAgentKey;
    return agents[0]?.key ?? "";
  });

  // Ensure selectedKey stays valid when mode/agents change.
  React.useEffect(() => {
    if (agents.length === 0) {
      setSelectedKey("");
      return;
    }
    if (initialAgentKey && agents.some((a) => a.key === initialAgentKey)) {
      setSelectedKey((prev) => (prev && agents.some((a) => a.key === prev) ? prev : initialAgentKey));
      return;
    }
    setSelectedKey((prev) => (prev && agents.some((a) => a.key === prev) ? prev : agents[0].key));
  }, [agents, initialAgentKey]);

  const filteredAgents = React.useMemo(() => {
    const q = search.trim().toLowerCase();
    if (!q) return agents;
    return agents.filter(
      (a) =>
        a.name.toLowerCase().includes(q) ||
        a.key.toLowerCase().includes(q) ||
        a.description.toLowerCase().includes(q),
    );
  }, [agents, search]);

  const groupedAgents = React.useMemo(() => groupAgents(filteredAgents), [filteredAgents]);

  // Detail state
  const [detail, setDetail] = React.useState<AgentDetail | null>(null);
  const [detailLoading, setDetailLoading] = React.useState(false);
  const [detailError, setDetailError] = React.useState("");

  // Editor state
  const [draftPrompt, setDraftPrompt] = React.useState("");
  const [note, setNote] = React.useState("");
  const [saving, setSaving] = React.useState(false);
  const [resetOpen, setResetOpen] = React.useState(false);
  const [resetting, setResetting] = React.useState(false);

  // Preview & sample vars state
  const [sampleValues, setSampleValues] = React.useState<Record<string, string>>({});
  const [showSampleInputs, setShowSampleInputs] = React.useState(false);
  const [previewResult, setPreviewResult] = React.useState<PromptPreviewResult | null>(null);
  const [previewing, setPreviewing] = React.useState(false);
  const [previewTab, setPreviewTab] = React.useState<"rendered" | "full">("rendered");

  // Version history & diff state
  const [diffOpen, setDiffOpen] = React.useState(false);
  const [diffBaseKey, setDiffBaseKey] = React.useState<string>("");
  const [diffTargetKey, setDiffTargetKey] = React.useState<string>(DIFF_DRAFT_KEY);
  const [viewVer, setViewVer] = React.useState<PromptVersion | null>(null);
  const [rollbackTarget, setRollbackTarget] = React.useState<PromptVersion | null>(null);
  const [rollingBack, setRollingBack] = React.useState(false);

  const textareaRef = React.useRef<HTMLTextAreaElement>(null);
  const detailSeqRef = React.useRef(0);
  const detailAbortRef = React.useRef<AbortController | null>(null);
  const previewSeqRef = React.useRef(0);
  const previewAbortRef = React.useRef<AbortController | null>(null);

  const loadDetail = React.useCallback((key: string) => {
    detailAbortRef.current?.abort();
    previewAbortRef.current?.abort();
    previewSeqRef.current += 1;

    if (!key) {
      detailSeqRef.current += 1;
      setDetail(null);
      setDraftPrompt("");
      setPreviewResult(null);
      setDetailLoading(false);
      return;
    }

    const seq = ++detailSeqRef.current;
    const ac = new AbortController();
    detailAbortRef.current = ac;

    setDetailLoading(true);
    setDetailError("");
    setPreviewResult(null);
    setDiffOpen(false);
    setNote("");

    api
      .getAgent(key, ac.signal)
      .then((d) => {
        if (seq !== detailSeqRef.current) return;
        setDetail(d);
        setDraftPrompt(d.prompt ?? "");
        const samples: Record<string, string> = {};
        for (const v of d.variables ?? []) {
          samples[v.name] = v.example ?? "";
        }
        setSampleValues(samples);

        const vers = d.versions ?? [];
        if (vers.length >= 2) {
          setDiffBaseKey(`v:${vers[1].version}`);
          setDiffTargetKey(`v:${vers[0].version}`);
        } else if (d.has_default && d.default_prompt) {
          setDiffBaseKey(DIFF_DEFAULT_KEY);
          setDiffTargetKey(vers[0] ? `v:${vers[0].version}` : DIFF_DRAFT_KEY);
        } else {
          setDiffBaseKey(vers[0] ? `v:${vers[0].version}` : DIFF_DRAFT_KEY);
          setDiffTargetKey(DIFF_DRAFT_KEY);
        }
      })
      .catch((err) => {
        if (seq !== detailSeqRef.current) return;
        if (err instanceof Error && err.name === "AbortError") return;
        setDetailError(err instanceof Error ? err.message : String(err));
        setDetail(null);
      })
      .finally(() => {
        if (seq === detailSeqRef.current) setDetailLoading(false);
      });
  }, []);

  // Load selected agent detail cleanly.
  React.useEffect(() => {
    loadDetail(selectedKey);
    return () => {
      detailAbortRef.current?.abort();
      detailSeqRef.current += 1;
      previewAbortRef.current?.abort();
      previewSeqRef.current += 1;
    };
  }, [selectedKey, loadDetail]);

  const overviewAgent = React.useMemo(
    () => agents.find((a) => a.key === selectedKey) ?? null,
    [agents, selectedKey],
  );

  const effectiveAgentMode = detail?.mode ?? overviewAgent?.mode ?? mode;
  const labels = defaultLabelForAgentMode(effectiveAgentMode);
  const versions = detail?.versions ?? [];
  const variables = detail?.variables ?? [];
  const currentSavedPrompt = detail?.prompt ?? "";
  const isDirty = detail !== null && draftPrompt !== currentSavedPrompt;
  const hasDefault = Boolean(detail?.has_default ?? overviewAgent?.has_default);
  const defaultPromptText = detail?.default_prompt ?? "";
  const codeTail = previewResult?.code_tail ?? detail?.code_tail ?? "";
  const codeTailNotes = detail?.code_tail_notes ?? "";

  const lineCount = draftPrompt ? draftPrompt.split("\n").length : 0;

  function insertVariableAtCursor(varName: string) {
    const token = `{{.${varName}}}`;
    const el = textareaRef.current;
    if (!el) {
      setDraftPrompt((prev) => `${prev}${token}`);
      return;
    }
    const start = el.selectionStart ?? draftPrompt.length;
    const end = el.selectionEnd ?? start;
    const next = `${draftPrompt.slice(0, start)}${token}${draftPrompt.slice(end)}`;
    setDraftPrompt(next);
    const nextCursor = start + token.length;
    globalThis.requestAnimationFrame(() => {
      const target = textareaRef.current;
      if (!target) return;
      target.focus();
      target.setSelectionRange(nextCursor, nextCursor);
    });
  }

  async function handleSave() {
    if (!selectedKey || saving) return;
    setSaving(true);
    try {
      const r = await api.saveAgentPrompt(selectedKey, draftPrompt, note.trim());
      toast.success(`已保存为版本 v${r.version}`);
      setNote("");
      loadDetail(selectedKey);
      onOverviewRefresh();
    } catch (err) {
      toast.error(`保存失败：${err instanceof Error ? err.message : String(err)}`);
    } finally {
      setSaving(false);
    }
  }

  async function handlePreview() {
    if (!selectedKey) return;
    previewAbortRef.current?.abort();
    const ac = new AbortController();
    previewAbortRef.current = ac;
    const seq = ++previewSeqRef.current;
    setPreviewing(true);
    try {
      const res = await api.previewAgentPrompt(selectedKey, draftPrompt, sampleValues, ac.signal);
      if (seq !== previewSeqRef.current) return;
      setPreviewResult(res);
      if (res.error) {
        toast.error("模板渲染校验未通过，请查看下方错误详情");
      }
    } catch (err) {
      if (seq !== previewSeqRef.current) return;
      if (err instanceof Error && err.name === "AbortError") return;
      const msg = err instanceof Error ? err.message : String(err);
      setPreviewResult({ rendered: "", error: msg });
      toast.error(`预览请求失败：${msg}`);
    } finally {
      if (seq === previewSeqRef.current) setPreviewing(false);
    }
  }

  async function handleResetToDefault() {
    if (!selectedKey || resetting) return;
    setResetting(true);
    try {
      const r = await api.resetAgentPrompt(selectedKey);
      toast.success(`已${labels.resetBtn}（生成新版本 v${r.version}）`);
      setResetOpen(false);
      loadDetail(selectedKey);
      onOverviewRefresh();
    } catch (err) {
      toast.error(`恢复失败：${err instanceof Error ? err.message : String(err)}`);
    } finally {
      setResetting(false);
    }
  }

  async function handleRollback() {
    if (!selectedKey || !rollbackTarget || rollingBack) return;
    const targetVer = rollbackTarget.version;
    setRollingBack(true);
    try {
      const r = await api.rollbackAgentPrompt(selectedKey, targetVer);
      toast.success(`已回滚至 v${r.rolled_back_from}（追加保存为新版本 v${r.version}）`);
      setRollbackTarget(null);
      loadDetail(selectedKey);
      onOverviewRefresh();
    } catch (err) {
      toast.error(`回滚失败：${err instanceof Error ? err.message : String(err)}`);
    } finally {
      setRollingBack(false);
    }
  }

  async function copyText(text: string, label: string) {
    try {
      await navigator.clipboard.writeText(text);
      toast.success(`已复制${label}`);
    } catch {
      toast.error("复制失败，请检查剪贴板权限");
    }
  }

  // Resolve diff options (versions + default + draft)
  const diffOptions = React.useMemo(() => {
    const opts: { key: string; label: string; text: string }[] = [
      { key: DIFF_DRAFT_KEY, label: isDirty ? "当前编辑中（未保存）" : "当前编辑内容", text: draftPrompt },
    ];
    if (hasDefault && defaultPromptText) {
      opts.push({ key: DIFF_DEFAULT_KEY, label: labels.diffLabel, text: defaultPromptText });
    }
    for (const v of versions) {
      const isCur = versions[0]?.version === v.version;
      opts.push({
        key: `v:${v.version}`,
        label: `v${v.version}${isCur ? "（当前生效）" : ""}${v.note ? ` · ${v.note}` : ""}`,
        text: v.template_text,
      });
    }
    return opts;
  }, [draftPrompt, isDirty, hasDefault, defaultPromptText, labels.diffLabel, versions]);

  const diffBaseObj = diffOptions.find((o) => o.key === diffBaseKey) ?? diffOptions[1] ?? diffOptions[0];
  const diffTargetObj = diffOptions.find((o) => o.key === diffTargetKey) ?? diffOptions[0];

  function openCompareWithDefault() {
    if (!hasDefault || !defaultPromptText) return;
    setDiffBaseKey(DIFF_DEFAULT_KEY);
    setDiffTargetKey(DIFF_DRAFT_KEY);
    setDiffOpen(true);
  }

  return (
    <div className="grid grid-cols-1 gap-4 lg:grid-cols-[280px_minmax(0,1fr)]">
      {/* Left Master Sidebar */}
      <Card className="flex h-fit flex-col gap-0 overflow-hidden py-0 lg:sticky lg:top-4">
        <CardHeader className="gap-2.5 border-b px-3.5 py-3">
          <div className="flex items-center justify-between gap-2">
            <CardTitle className="text-sm">角色列表</CardTitle>
            <Badge variant="secondary" className="px-1.5 py-0 text-[10px] tabular-nums">
              {agents.length}
            </Badge>
          </div>
          <div className="relative">
            <SearchIcon className="pointer-events-none absolute top-1/2 left-2.5 size-3.5 -translate-y-1/2 text-muted-foreground" />
            <Input
              value={search}
              onChange={(e) => setSearch(e.target.value)}
              placeholder="筛选角色名或 key…"
              className="h-8 pl-8 text-xs"
            />
          </div>
        </CardHeader>

        <CardContent className="max-h-[70vh] overflow-y-auto p-2">
          {groupedAgents.length === 0 ? (
            <p className="py-8 text-center text-muted-foreground text-xs">未找到匹配角色</p>
          ) : (
            <div className="flex flex-col gap-3">
              {groupedAgents.map((group) => (
                <div key={group.label} className="flex flex-col gap-1">
                  <div className="px-2 py-0.5 font-medium text-[11px] text-muted-foreground">{group.label}</div>
                  {group.items.map((a) => {
                    const active = a.key === selectedKey;
                    const itemLabels = defaultLabelForAgentMode(a.mode);
                    return (
                      <button
                        key={a.key}
                        type="button"
                        onClick={() => setSelectedKey(a.key)}
                        className={cn(
                          "flex flex-col gap-1 rounded-md border px-2.5 py-2 text-left transition-colors",
                          active
                            ? "border-primary/60 bg-primary/8 text-foreground"
                            : "border-transparent hover:bg-muted/60",
                        )}
                      >
                        <div className="flex items-center justify-between gap-1.5">
                          <span className="truncate font-medium text-xs">{a.name}</span>
                          <span className="shrink-0 font-mono text-[10px] text-muted-foreground">
                            v{a.current_version || 1}
                          </span>
                        </div>
                        <div className="flex items-center justify-between gap-1.5">
                          <span className="truncate font-mono text-[10px] text-muted-foreground">{a.key}</span>
                          {a.is_system_customized ? (
                            <Badge
                              variant="outline"
                              className="h-4 shrink-0 border-amber-500/40 bg-amber-500/10 px-1 py-0 text-[9px] text-amber-600 dark:text-amber-400"
                            >
                              已定制
                            </Badge>
                          ) : a.has_default ? (
                            <Badge variant="secondary" className="h-4 shrink-0 px-1 py-0 text-[9px]">
                              {itemLabels.badge}
                            </Badge>
                          ) : (
                            <Badge variant="outline" className="h-4 shrink-0 px-1 py-0 text-[9px]">
                              自定义
                            </Badge>
                          )}
                        </div>
                      </button>
                    );
                  })}
                </div>
              ))}
            </div>
          )}
        </CardContent>
      </Card>

      {/* Right Detail Workbench */}
      <div className="flex min-w-0 flex-col gap-4">
        {!selectedKey ? (
          <Card className="py-16 text-center text-muted-foreground text-sm">请从左侧选择一个角色查看与编辑提示词</Card>
        ) : detailLoading && !detail ? (
          <Card className="flex items-center justify-center gap-2 py-20 text-muted-foreground text-sm">
            <Loader2Icon className="size-4 animate-spin" />
            正在加载角色提示词详情…
          </Card>
        ) : detailError && !detail ? (
          <Alert variant="destructive">
            <AlertCircleIcon className="size-4" />
            <AlertDescription>加载角色详情失败：{detailError}</AlertDescription>
          </Alert>
        ) : detail ? (
          <>
            {/* Header & Editor Card */}
            <Card className="gap-4 py-4">
              <CardHeader className="gap-2 border-b px-5 pb-4">
                <div className="flex flex-wrap items-start justify-between gap-3">
                  <div className="flex flex-col gap-1">
                    <div className="flex flex-wrap items-center gap-2">
                      <BotIcon className="size-4 text-primary" />
                      <CardTitle className="text-base">{detail.agent.name}</CardTitle>
                      <code className="rounded bg-muted px-1.5 py-0.5 font-mono text-xs text-muted-foreground">
                        {detail.agent.key}
                      </code>
                      <Badge variant="outline" className="text-[11px]">
                        {effectiveAgentMode === "security"
                          ? "安全渗透 · 原版体系"
                          : effectiveAgentMode === "general"
                            ? "通用工作模式"
                            : "自定义 · 双模式共享"}
                      </Badge>
                      {overviewAgent?.is_system_customized ? (
                        <Badge
                          variant="outline"
                          className="border-amber-500/40 bg-amber-500/10 text-[11px] text-amber-600 dark:text-amber-400"
                        >
                          已定制
                        </Badge>
                      ) : hasDefault ? (
                        <Badge variant="secondary" className="text-[11px]">
                          {labels.badge}
                        </Badge>
                      ) : null}
                      {isDirty && (
                        <Badge variant="outline" className="border-blue-500/40 bg-blue-500/10 text-[11px] text-blue-600 dark:text-blue-400">
                          未保存修改
                        </Badge>
                      )}
                    </div>
                    <CardDescription className="text-xs">
                      {detail.agent.description || "无角色描述"}
                    </CardDescription>
                  </div>

                  <Button variant="outline" size="sm" className="h-8 text-xs" asChild>
                    <Link href={`/system/agents/detail?key=${encodeURIComponent(detail.agent.key)}`}>
                      <ExternalLinkIcon className="size-3.5" />
                      完整 Agent 配置
                    </Link>
                  </Button>
                </div>
              </CardHeader>

              <CardContent className="flex flex-col gap-4 px-5">
                {/* Template Variable Chips */}
                <div className="flex flex-col gap-2">
                  <div className="flex items-center justify-between gap-2">
                    <Label className="text-muted-foreground text-xs">
                      可用模板变量（点击在编辑器光标处插入占位符）
                    </Label>
                    <span className="text-[11px] text-muted-foreground">Go text/template 语法</span>
                  </div>
                  <div className="flex flex-wrap gap-1.5">
                    {variables.length === 0 ? (
                      <span className="text-muted-foreground text-xs">（该角色无声明变量）</span>
                    ) : (
                      variables.map((v) => (
                        <Tooltip key={v.name}>
                          <TooltipTrigger asChild>
                            <button
                              type="button"
                              onClick={() => insertVariableAtCursor(v.name)}
                              className="inline-flex items-center gap-1.5 rounded-md border bg-muted/40 px-2 py-1 font-mono text-xs transition-colors hover:border-primary/50 hover:bg-muted"
                            >
                              <span>{`{{.${v.name}}}`}</span>
                              <Badge variant="secondary" className="px-1 py-0 font-sans text-[10px]">
                                {v.source}
                              </Badge>
                            </button>
                          </TooltipTrigger>
                          <TooltipContent className="max-w-xs space-y-1">
                            <p className="font-medium text-xs">{v.description}</p>
                            {v.example && <p className="text-[11px] opacity-80">示例：{v.example}</p>}
                          </TooltipContent>
                        </Tooltip>
                      ))
                    )}
                  </div>
                </div>

                {/* Editor */}
                <div className="flex flex-col gap-1.5">
                  <div className="flex items-center justify-between gap-2">
                    <Label htmlFor="sys-prompt-editor" className="text-xs font-medium">
                      系统提示词正文
                    </Label>
                    <div className="flex items-center gap-3 text-[11px] text-muted-foreground tabular-nums">
                      <span>
                        {lineCount} 行 · {draftPrompt.length} 字符
                      </span>
                      <button
                        type="button"
                        onClick={() => {
                          void copyText(draftPrompt, "系统提示词正文");
                        }}
                        className="inline-flex items-center gap-1 hover:text-foreground"
                      >
                        <CopyIcon className="size-3" />
                        复制
                      </button>
                    </div>
                  </div>
                  <Textarea
                    id="sys-prompt-editor"
                    ref={textareaRef}
                    rows={16}
                    value={draftPrompt}
                    onChange={(e) => setDraftPrompt(e.target.value)}
                    placeholder="输入 Go 模板格式的系统提示词正文…"
                    className="min-h-[300px] font-mono text-xs leading-relaxed"
                  />
                </div>

                {/* Note + Action Bar */}
                <div className="flex flex-col gap-3 rounded-lg border bg-muted/20 p-3">
                  <div className="grid gap-1.5">
                    <Label htmlFor="sys-prompt-note" className="text-xs">
                      版本备注（可选）
                    </Label>
                    <Input
                      id="sys-prompt-note"
                      value={note}
                      onChange={(e) => setNote(e.target.value)}
                      placeholder="记录本次调整动机，例如：强化交付物验收清单 / 补充鉴权边界约束"
                      className="h-8 bg-background text-xs"
                    />
                  </div>

                  <div className="flex flex-wrap items-center justify-between gap-2">
                    <div className="flex flex-wrap items-center gap-2">
                      <Button
                        type="button"
                        size="sm"
                        disabled={saving || !draftPrompt.trim()}
                        onClick={() => {
                          void handleSave();
                        }}
                      >
                        {saving ? <Loader2Icon className="size-3.5 animate-spin" /> : <SaveIcon className="size-3.5" />}
                        保存为新版本
                      </Button>

                      <Button
                        type="button"
                        size="sm"
                        variant="secondary"
                        disabled={previewing}
                        onClick={() => {
                          void handlePreview();
                        }}
                      >
                        {previewing ? (
                          <Loader2Icon className="size-3.5 animate-spin" />
                        ) : (
                          <PlayIcon className="size-3.5" />
                        )}
                        实时渲染预览
                      </Button>

                      {hasDefault && defaultPromptText && (
                        <Button
                          type="button"
                          size="sm"
                          variant="outline"
                          onClick={openCompareWithDefault}
                        >
                          <GitCompareIcon className="size-3.5" />
                          {labels.compareBtn}
                        </Button>
                      )}
                    </div>

                    <div className="flex items-center gap-2">
                      {isDirty && (
                        <Button
                          type="button"
                          size="sm"
                          variant="ghost"
                          className="text-xs text-muted-foreground"
                          onClick={() => setDraftPrompt(currentSavedPrompt)}
                        >
                          撤销未保存更改
                        </Button>
                      )}
                      {hasDefault && (
                        <Button
                          type="button"
                          size="sm"
                          variant="outline"
                          onClick={() => setResetOpen(true)}
                        >
                          <RotateCcwIcon className="size-3.5" />
                          {labels.resetBtn}
                        </Button>
                      )}
                    </div>
                  </div>
                </div>
              </CardContent>
            </Card>

            {/* Live Render Preview & Code-Owned Tail Card */}
            <Card className="gap-3 py-4">
              <CardHeader className="flex-row flex-wrap items-center justify-between gap-2 px-5 pb-0">
                <div className="flex flex-col gap-0.5">
                  <CardTitle className="flex items-center gap-2 text-sm">
                    <SparklesIcon className="size-4 text-primary" />
                    实时渲染预览与代码固定注入段
                  </CardTitle>
                  <CardDescription className="text-xs">
                    验证 Go 模板语法与变量替换效果，并透明展示运行时固定追加的不可编辑代码段。
                  </CardDescription>
                </div>
                {variables.length > 0 && (
                  <Button
                    type="button"
                    size="sm"
                    variant="ghost"
                    className="h-7 gap-1 text-xs"
                    onClick={() => setShowSampleInputs((v) => !v)}
                  >
                    <SlidersHorizontalIcon className="size-3.5" />
                    自定义预览变量值
                    {showSampleInputs ? <ChevronUpIcon className="size-3.5" /> : <ChevronDownIcon className="size-3.5" />}
                  </Button>
                )}
              </CardHeader>

              <CardContent className="flex flex-col gap-3 px-5">
                {showSampleInputs && variables.length > 0 && (
                  <div className="grid gap-2.5 rounded-md border bg-muted/25 p-3 sm:grid-cols-2">
                    {variables.map((v) => (
                      <div key={v.name} className="grid gap-1">
                        <Label htmlFor={`sample-${v.name}`} className="font-mono text-[11px]">
                          {`{{.${v.name}}}`}
                        </Label>
                        <Input
                          id={`sample-${v.name}`}
                          value={sampleValues[v.name] ?? ""}
                          onChange={(e) =>
                            setSampleValues((prev) => ({
                              ...prev,
                              [v.name]: e.target.value,
                            }))
                          }
                          placeholder={v.example || v.description}
                          className="h-7 bg-background text-xs"
                        />
                      </div>
                    ))}
                  </div>
                )}

                {previewResult?.error && (
                  <Alert variant="destructive">
                    <AlertCircleIcon className="size-4" />
                    <AlertDescription className="font-mono text-xs">
                      模板校验/渲染错误：{previewResult.error}
                    </AlertDescription>
                  </Alert>
                )}

                {previewResult && !previewResult.error && (
                  <div className="flex flex-col gap-2">
                    <div className="flex flex-wrap items-center justify-between gap-2">
                      <Tabs
                        value={previewTab}
                        onValueChange={(v) => setPreviewTab(v as "rendered" | "full")}
                        className="w-fit"
                      >
                        <TabsList className="h-7">
                          <TabsTrigger value="rendered" className="h-6 px-2.5 text-xs">
                            渲染正文
                          </TabsTrigger>
                          <TabsTrigger value="full" className="h-6 px-2.5 text-xs">
                            完整最终提示词
                          </TabsTrigger>
                        </TabsList>
                      </Tabs>
                      <div className="flex flex-wrap items-center gap-1.5">
                        {(previewResult.referenced_vars ?? []).length > 0 && (
                          <span className="text-[11px] text-muted-foreground">
                            引用变量：
                            {(previewResult.referenced_vars ?? []).map((vr) => `{{.${vr}}}`).join("、")}
                          </span>
                        )}
                        <Button
                          type="button"
                          size="sm"
                          variant="ghost"
                          className="h-7 gap-1 px-2 text-xs"
                          onClick={() => {
                            const txt =
                              previewTab === "full"
                                ? (previewResult.full_preview ?? previewResult.rendered)
                                : previewResult.rendered;
                            void copyText(txt, previewTab === "full" ? "完整最终提示词" : "渲染结果");
                          }}
                        >
                          <CopyIcon className="size-3" />
                          复制
                        </Button>
                      </div>
                    </div>

                    <pre className="max-h-72 overflow-auto rounded-md border bg-muted/30 p-3 font-mono text-xs leading-relaxed whitespace-pre-wrap">
                      {previewTab === "full"
                        ? (previewResult.full_preview ?? previewResult.rendered)
                        : previewResult.rendered}
                    </pre>
                  </div>
                )}

                {/* Read-only Code-Owned Tail Box */}
                <div className="flex flex-col gap-2 rounded-lg border border-dashed bg-muted/20 p-3.5">
                  <div className="flex flex-wrap items-center justify-between gap-2">
                    <div className="flex items-center gap-1.5 text-xs font-medium">
                      <LockIcon className="size-3.5 text-muted-foreground" />
                      <span>代码固定注入段（不可编辑）</span>
                    </div>
                    <Badge variant="outline" className="px-1.5 py-0 text-[10px]">
                      运行时由后端自动拼接
                    </Badge>
                  </div>
                  {codeTailNotes && <p className="text-muted-foreground text-xs leading-relaxed">{codeTailNotes}</p>}
                  {codeTail ? (
                    <pre className="max-h-52 overflow-auto rounded-md border bg-background/80 p-2.5 font-mono text-[11px] leading-relaxed whitespace-pre-wrap text-muted-foreground">
                      {codeTail}
                    </pre>
                  ) : (
                    <p className="text-muted-foreground/80 text-xs">（该角色无额外代码固定注入段）</p>
                  )}
                </div>
              </CardContent>
            </Card>

            {/* Version History & Any-Two-Version Diff Card */}
            <Card className="gap-4 py-4">
              <CardHeader className="flex-row flex-wrap items-center justify-between gap-2 px-5 pb-0">
                <div className="flex flex-col gap-0.5">
                  <CardTitle className="flex items-center gap-2 text-sm">
                    <HistoryIcon className="size-4 text-primary" />
                    版本历史与任意双版本对比
                  </CardTitle>
                  <CardDescription className="text-xs">
                    每次保存、恢复默认或回滚均采用只追加（Append-Only）版本记录，支持任意两版本行内/分栏 Diff 与一键回滚。
                  </CardDescription>
                </div>
                <Button
                  type="button"
                  size="sm"
                  variant={diffOpen ? "secondary" : "outline"}
                  className="h-8 gap-1.5 text-xs"
                  onClick={() => setDiffOpen((v) => !v)}
                >
                  <GitCompareIcon className="size-3.5" />
                  {diffOpen ? "收起版本对比" : "展开任意两版本对比"}
                </Button>
              </CardHeader>

              <CardContent className="flex flex-col gap-4 px-5">
                {diffOpen && (
                  <div className="flex flex-col gap-3 rounded-lg border bg-muted/15 p-3.5">
                    <div className="flex flex-wrap items-end gap-3">
                      <div className="grid min-w-[200px] flex-1 gap-1">
                        <Label className="text-xs">基准版本 A</Label>
                        <Select value={diffBaseObj?.key ?? ""} onValueChange={setDiffBaseKey}>
                          <SelectTrigger className="h-8 bg-background text-xs">
                            <SelectValue />
                          </SelectTrigger>
                          <SelectContent>
                            {diffOptions.map((opt) => (
                              <SelectItem key={opt.key} value={opt.key} className="text-xs">
                                {opt.label}
                              </SelectItem>
                            ))}
                          </SelectContent>
                        </Select>
                      </div>

                      <div className="grid min-w-[200px] flex-1 gap-1">
                        <Label className="text-xs">目标版本 B</Label>
                        <Select value={diffTargetObj?.key ?? ""} onValueChange={setDiffTargetKey}>
                          <SelectTrigger className="h-8 bg-background text-xs">
                            <SelectValue />
                          </SelectTrigger>
                          <SelectContent>
                            {diffOptions.map((opt) => (
                              <SelectItem key={opt.key} value={opt.key} className="text-xs">
                                {opt.label}
                              </SelectItem>
                            ))}
                          </SelectContent>
                        </Select>
                      </div>

                      {hasDefault && defaultPromptText && (
                        <Button
                          type="button"
                          size="sm"
                          variant="outline"
                          className="h-8 text-xs"
                          onClick={openCompareWithDefault}
                        >
                          {labels.compareBtn}
                        </Button>
                      )}
                    </div>

                    <PromptDiffView
                      oldText={diffBaseObj?.text ?? ""}
                      newText={diffTargetObj?.text ?? ""}
                      leftLabel={diffBaseObj?.label ?? "基准版本 A"}
                      rightLabel={diffTargetObj?.label ?? "目标版本 B"}
                    />
                  </div>
                )}

                <Separator />

                {versions.length === 0 ? (
                  <p className="py-4 text-center text-muted-foreground text-xs">
                    （暂无历史版本记录，当前直接运行内置基线提示词）
                  </p>
                ) : (
                  <ul className="flex flex-col divide-y rounded-md border">
                    {versions.map((ver, idx) => {
                      const isCurrent = idx === 0;
                      return (
                        <li
                          key={ver.version}
                          className="flex flex-wrap items-center justify-between gap-2 px-3 py-2.5 text-xs hover:bg-muted/30"
                        >
                          <div className="flex min-w-0 flex-1 flex-wrap items-center gap-2">
                            <span className="font-mono font-semibold">v{ver.version}</span>
                            {isCurrent && (
                              <Badge variant="secondary" className="px-1.5 py-0 text-[10px]">
                                <CheckIcon className="mr-0.5 size-2.5" />
                                当前生效
                              </Badge>
                            )}
                            {ver.updated_by && (
                              <Badge variant="outline" className="px-1.5 py-0 font-mono text-[10px] text-muted-foreground">
                                {ver.updated_by}
                              </Badge>
                            )}
                            <span className="truncate text-muted-foreground">{ver.note || "（无备注）"}</span>
                          </div>

                          <div className="flex shrink-0 items-center gap-1.5">
                            <span className="mr-1 text-[11px] text-muted-foreground/75 tabular-nums">
                              {formatShortTime(ver.ts)}
                            </span>
                            <Button
                              type="button"
                              size="sm"
                              variant="ghost"
                              className="h-7 gap-1 px-2 text-xs"
                              onClick={() => setViewVer(ver)}
                            >
                              <EyeIcon className="size-3" />
                              查看
                            </Button>
                            {!isCurrent && versions[0] && (
                              <Button
                                type="button"
                                size="sm"
                                variant="ghost"
                                className="h-7 gap-1 px-2 text-xs"
                                onClick={() => {
                                  setDiffBaseKey(`v:${ver.version}`);
                                  setDiffTargetKey(`v:${versions[0].version}`);
                                  setDiffOpen(true);
                                }}
                              >
                                <GitCompareIcon className="size-3" />
                                对比当前
                              </Button>
                            )}
                            {!isCurrent && (
                              <Button
                                type="button"
                                size="sm"
                                variant="outline"
                                className="h-7 gap-1 px-2 text-xs"
                                onClick={() => setRollbackTarget(ver)}
                              >
                                <Undo2Icon className="size-3" />
                                回滚至此版本
                              </Button>
                            )}
                          </div>
                        </li>
                      );
                    })}
                  </ul>
                )}
              </CardContent>
            </Card>
          </>
        ) : null}
      </div>

      {/* View Version Modal */}
      <Dialog
        open={Boolean(viewVer)}
        onOpenChange={(o) => {
          if (!o) setViewVer(null);
        }}
      >
        <DialogContent className="sm:max-w-2xl">
          <DialogHeader>
            <DialogTitle className="flex items-center gap-2">
              <span>版本 v{viewVer?.version}</span>
              {viewVer?.version === versions[0]?.version && <Badge variant="secondary">当前生效</Badge>}
              {viewVer?.updated_by && (
                <Badge variant="outline" className="font-mono text-[11px]">
                  {viewVer.updated_by}
                </Badge>
              )}
            </DialogTitle>
            <DialogDescription>
              {viewVer?.note || "（无备注）"} · {formatShortTime(viewVer?.ts)}
            </DialogDescription>
          </DialogHeader>
          <pre className="max-h-[55vh] overflow-auto rounded-md border bg-muted/40 p-3 font-mono text-xs leading-relaxed whitespace-pre-wrap">
            {viewVer?.template_text || "（空）"}
          </pre>
          <div className="flex flex-wrap justify-end gap-2">
            {viewVer && viewVer.version !== versions[0]?.version && (
              <Button
                type="button"
                size="sm"
                variant="outline"
                onClick={() => {
                  const target = viewVer;
                  setViewVer(null);
                  setRollbackTarget(target);
                }}
              >
                <Undo2Icon className="size-3.5" />
                直接回滚至此版本
              </Button>
            )}
            <Button
              type="button"
              size="sm"
              onClick={() => {
                if (!viewVer) return;
                setDraftPrompt(viewVer.template_text);
                toast.success(`已载入 v${viewVer.version} 到编辑器，可微调后保存为新版本`);
                setViewVer(null);
              }}
            >
              载入编辑器继续修改
            </Button>
          </div>
        </DialogContent>
      </Dialog>

      {/* Reset Confirmation */}
      <AlertDialog open={resetOpen} onOpenChange={setResetOpen}>
        <AlertDialogContent>
          <AlertDialogHeader>
            <AlertDialogTitle>
              确认将「{detail?.agent.name}」{labels.resetBtn}？
            </AlertDialogTitle>
            <AlertDialogDescription>
              系统将把该角色的提示词还原为{effectiveAgentMode === "security" ? " ARTEX 原版内置默认提示词" : "内置默认提示词"}，并追加保存为最新版本号；所有历史版本均完整保留，可随时回滚。
            </AlertDialogDescription>
          </AlertDialogHeader>
          <AlertDialogFooter>
            <AlertDialogCancel disabled={resetting}>取消</AlertDialogCancel>
            <AlertDialogAction
              disabled={resetting}
              onClick={() => {
                void handleResetToDefault();
              }}
            >
              {resetting && <Loader2Icon className="mr-1.5 size-3.5 animate-spin" />}
              确认{labels.resetBtn}
            </AlertDialogAction>
          </AlertDialogFooter>
        </AlertDialogContent>
      </AlertDialog>

      {/* Rollback Confirmation */}
      <AlertDialog
        open={Boolean(rollbackTarget)}
        onOpenChange={(o) => {
          if (!o) setRollbackTarget(null);
        }}
      >
        <AlertDialogContent>
          <AlertDialogHeader>
            <AlertDialogTitle>
              确认将「{detail?.agent.name}」回滚至 v{rollbackTarget?.version}？
            </AlertDialogTitle>
            <AlertDialogDescription>
              回滚采用只追加写入：将以 v{rollbackTarget?.version} 的正文创建一个新版本并立即生效，原有版本记录不会被删除。
            </AlertDialogDescription>
          </AlertDialogHeader>
          <AlertDialogFooter>
            <AlertDialogCancel disabled={rollingBack}>取消</AlertDialogCancel>
            <AlertDialogAction
              disabled={rollingBack}
              onClick={() => {
                void handleRollback();
              }}
            >
              {rollingBack && <Loader2Icon className="mr-1.5 size-3.5 animate-spin" />}
              确认回滚
            </AlertDialogAction>
          </AlertDialogFooter>
        </AlertDialogContent>
      </AlertDialog>
    </div>
  );
}
