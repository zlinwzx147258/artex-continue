"use client";

import * as React from "react";

import { useSearchParams } from "next/navigation";

import {
  AlertCircleIcon,
  BotIcon,
  BriefcaseBusinessIcon,
  DownloadIcon,
  FileTextIcon,
  Loader2Icon,
  RefreshCwIcon,
  ShieldCheckIcon,
  SparklesIcon,
  TimerResetIcon,
  UploadIcon,
} from "lucide-react";

import { Alert, AlertDescription } from "@/components/ui/alert";
import { Badge } from "@/components/ui/badge";
import { Button } from "@/components/ui/button";
import { Tabs, TabsContent, TabsList, TabsTrigger } from "@/components/ui/tabs";
import { api } from "@/lib/api";
import type { PromptsOverview, TaskMode } from "@/lib/types";
import { cn } from "@/lib/utils";
import { usePreferencesStore } from "@/stores/preferences/preferences-provider";

import { PromptPackDialog } from "./_components/prompt-pack-dialog";
import { SystemPromptsPanel } from "./_components/system-prompts-panel";
import { TemplateLibraryPanel } from "./_components/template-library-panel";
import { WrapupGuardrailPanel } from "./_components/wrapup-guardrail-panel";

type PromptTab = "agents" | "wrapup" | "templates";

function parseModeParam(raw: string | null): TaskMode | null {
  if (raw === "general" || raw === "security") return raw;
  return null;
}

function parseTabParam(raw: string | null): PromptTab {
  if (raw === "wrapup" || raw === "templates" || raw === "agents") return raw;
  return "agents";
}

function PromptsWorkspaceInner() {
  const searchParams = useSearchParams();
  const workMode = usePreferencesStore((s) => s.workMode);
  const isSynced = usePreferencesStore((s) => s.isSynced);

  const urlMode = parseModeParam(searchParams.get("mode"));
  const urlTab = parseTabParam(searchParams.get("tab"));
  const urlAgent = searchParams.get("agent");

  const [activeMode, setActiveMode] = React.useState<TaskMode>(() => urlMode ?? workMode);
  const [userTouchedMode, setUserTouchedMode] = React.useState<boolean>(() => urlMode !== null);
  const [activeTab, setActiveTab] = React.useState<PromptTab>(urlTab);

  // Sync with PreferencesStore workMode once hydrated, unless URL or user explicitly picked a mode.
  React.useEffect(() => {
    if (isSynced && !userTouchedMode && !urlMode) {
      setActiveMode(workMode);
    }
  }, [isSynced, userTouchedMode, urlMode, workMode]);

  const [overview, setOverview] = React.useState<PromptsOverview | null>(null);
  const [loading, setLoading] = React.useState(true);
  const [error, setError] = React.useState("");
  const [templateRefreshToken, setTemplateRefreshToken] = React.useState(0);
  const [packDialogMode, setPackDialogMode] = React.useState<"export" | "import" | null>(null);

  const overviewSeqRef = React.useRef(0);
  const overviewAbortRef = React.useRef<AbortController | null>(null);

  const reloadOverview = React.useCallback(() => {
    overviewAbortRef.current?.abort();
    const ac = new AbortController();
    overviewAbortRef.current = ac;
    const seq = ++overviewSeqRef.current;
    setLoading(true);
    setError("");

    api
      .promptsOverview("all", ac.signal)
      .then((data) => {
        if (seq !== overviewSeqRef.current) return;
        setOverview(data);
      })
      .catch((err) => {
        if (seq !== overviewSeqRef.current) return;
        if (err instanceof Error && err.name === "AbortError") return;
        setError(err instanceof Error ? err.message : String(err));
      })
      .finally(() => {
        if (seq === overviewSeqRef.current) setLoading(false);
      });
  }, []);

  React.useEffect(() => {
    reloadOverview();
    return () => {
      overviewAbortRef.current?.abort();
      overviewSeqRef.current += 1;
    };
  }, [reloadOverview]);

  const modeAgents = React.useMemo(() => {
    if (!overview) return [];
    return overview.agents.filter((a) => a.mode === activeMode || a.mode === "shared");
  }, [overview, activeMode]);

  const counts = overview?.counts ?? {
    general_agents: 0,
    security_agents: 0,
    shared_agents: 0,
    general_templates: 0,
    security_templates: 0,
  };

  function selectMode(next: TaskMode) {
    setUserTouchedMode(true);
    setActiveMode(next);
  }

  function handleRefreshAll() {
    reloadOverview();
    setTemplateRefreshToken((n) => n + 1);
  }

  return (
    <div className="flex flex-1 flex-col gap-4 md:gap-5">
      {/* Header */}
      <div className="flex flex-wrap items-start justify-between gap-3">
        <div className="flex flex-col gap-1">
          <div className="flex items-center gap-2">
            <FileTextIcon className="size-5 text-primary" />
            <h1 className="font-semibold text-xl tracking-tight">提示词管理</h1>
          </div>
          <p className="text-muted-foreground text-sm">
            按「通用工作模式」与「安全渗透模式」分层治理角色系统提示词、收尾与安全裁判词及可复用场景模板库
          </p>
        </div>

        <div className="flex flex-wrap items-center gap-2">
          <Button
            type="button"
            size="sm"
            variant="ghost"
            disabled={loading}
            onClick={handleRefreshAll}
          >
            <RefreshCwIcon className={cn("size-3.5", loading && "animate-spin")} />
            刷新
          </Button>
          <Button
            type="button"
            size="sm"
            variant="outline"
            onClick={() => setPackDialogMode("export")}
          >
            <DownloadIcon className="size-3.5" />
            导出提示词包
          </Button>
          <Button
            type="button"
            size="sm"
            variant="outline"
            onClick={() => setPackDialogMode("import")}
          >
            <UploadIcon className="size-3.5" />
            导入提示词包
          </Button>
        </div>
      </div>

      {/* Prominent Dual-Mode Switcher */}
      <div className="grid gap-3 sm:grid-cols-2" role="tablist" aria-label="提示词工作模式切换">
        <button
          type="button"
          role="tab"
          aria-selected={activeMode === "general"}
          onClick={() => selectMode("general")}
          className={cn(
            "flex items-center justify-between gap-3 rounded-xl border p-3.5 text-left transition-all",
            activeMode === "general"
              ? "border-blue-500/60 bg-blue-500/8 shadow-xs ring-1 ring-blue-500/25"
              : "border-border bg-card hover:border-blue-500/35 hover:bg-muted/40",
          )}
        >
          <div className="flex items-center gap-3 min-w-0">
            <div
              className={cn(
                "flex size-9 shrink-0 items-center justify-center rounded-lg border",
                activeMode === "general"
                  ? "border-blue-500/40 bg-blue-500/15 text-blue-600 dark:text-blue-400"
                  : "border-border bg-muted/50 text-muted-foreground",
              )}
            >
              <BriefcaseBusinessIcon className="size-4" />
            </div>
            <div className="min-w-0">
              <div className="flex items-center gap-2">
                <span className="font-semibold text-sm">通用工作模式</span>
                <Badge variant="secondary" className="px-1.5 py-0 text-[10px]">
                  内置默认体系
                </Badge>
              </div>
              <p className="truncate text-muted-foreground text-xs">
                24h 研发、调研、数据分析、巡检与交付物编排提示词
              </p>
            </div>
          </div>
          <div className="flex shrink-0 flex-col items-end gap-1 tabular-nums">
            <Badge
              variant="outline"
              className={cn(
                "text-[11px]",
                activeMode === "general" && "border-blue-500/40 text-blue-600 dark:text-blue-400",
              )}
            >
              {counts.general_agents} 角色 · {counts.general_templates} 模板
            </Badge>
            {counts.shared_agents > 0 && (
              <span className="text-[10px] text-muted-foreground">+{counts.shared_agents} 自定义共享</span>
            )}
          </div>
        </button>

        <button
          type="button"
          role="tab"
          aria-selected={activeMode === "security"}
          onClick={() => selectMode("security")}
          className={cn(
            "flex items-center justify-between gap-3 rounded-xl border p-3.5 text-left transition-all",
            activeMode === "security"
              ? "border-emerald-500/60 bg-emerald-500/8 shadow-xs ring-1 ring-emerald-500/25"
              : "border-border bg-card hover:border-emerald-500/35 hover:bg-muted/40",
          )}
        >
          <div className="flex items-center gap-3 min-w-0">
            <div
              className={cn(
                "flex size-9 shrink-0 items-center justify-center rounded-lg border",
                activeMode === "security"
                  ? "border-emerald-500/40 bg-emerald-500/15 text-emerald-600 dark:text-emerald-400"
                  : "border-border bg-muted/50 text-muted-foreground",
              )}
            >
              <ShieldCheckIcon className="size-4" />
            </div>
            <div className="min-w-0">
              <div className="flex items-center gap-2">
                <span className="font-semibold text-sm">安全渗透模式</span>
                <Badge
                  variant="outline"
                  className="border-emerald-500/40 bg-emerald-500/10 px-1.5 py-0 text-[10px] text-emerald-600 dark:text-emerald-400"
                >
                  原版默认完整保留
                </Badge>
              </div>
              <p className="truncate text-muted-foreground text-xs">
                授权安全评估、资产图谱、漏洞复测、报告生成与原版网安提示词
              </p>
            </div>
          </div>
          <div className="flex shrink-0 flex-col items-end gap-1 tabular-nums">
            <Badge
              variant="outline"
              className={cn(
                "text-[11px]",
                activeMode === "security" && "border-emerald-500/40 text-emerald-600 dark:text-emerald-400",
              )}
            >
              {counts.security_agents} 角色 · {counts.security_templates} 模板
            </Badge>
            {counts.shared_agents > 0 && (
              <span className="text-[10px] text-muted-foreground">+{counts.shared_agents} 自定义共享</span>
            )}
          </div>
        </button>
      </div>

      {error && (
        <Alert variant="destructive">
          <AlertCircleIcon className="size-4" />
          <AlertDescription>加载提示词概览失败：{error}</AlertDescription>
        </Alert>
      )}

      {loading && !overview ? (
        <div className="flex items-center justify-center gap-2 py-20 text-muted-foreground text-sm">
          <Loader2Icon className="size-4 animate-spin" />
          正在加载提示词管理工作台…
        </div>
      ) : (
        <Tabs value={activeTab} onValueChange={(v) => setActiveTab(v as PromptTab)} className="flex flex-1 flex-col gap-4">
          <TabsList className="w-fit">
            <TabsTrigger value="agents" className="gap-1.5">
              <BotIcon className="size-3.5" />
              角色系统提示词
              <Badge variant="secondary" className="ml-0.5 px-1.5 py-0 text-[10px] tabular-nums">
                {modeAgents.length}
              </Badge>
            </TabsTrigger>
            <TabsTrigger value="wrapup" className="gap-1.5">
              <TimerResetIcon className="size-3.5" />
              收尾与安全裁判提示词
            </TabsTrigger>
            <TabsTrigger value="templates" className="gap-1.5">
              <SparklesIcon className="size-3.5" />
              场景提示词模板库
              <Badge variant="secondary" className="ml-0.5 px-1.5 py-0 text-[10px] tabular-nums">
                {activeMode === "general" ? counts.general_templates : counts.security_templates}
              </Badge>
            </TabsTrigger>
          </TabsList>

          <TabsContent value="agents" className="mt-0 flex-1">
            <SystemPromptsPanel
              mode={activeMode}
              agents={modeAgents}
              initialAgentKey={urlAgent}
              onOverviewRefresh={reloadOverview}
            />
          </TabsContent>

          <TabsContent value="wrapup" className="mt-0 flex-1">
            {overview && (
              <WrapupGuardrailPanel
                mode={activeMode}
                agents={modeAgents}
                judge={overview.judge}
                onOverviewRefresh={reloadOverview}
              />
            )}
          </TabsContent>

          <TabsContent value="templates" className="mt-0 flex-1">
            <TemplateLibraryPanel
              key={`${activeMode}-${templateRefreshToken}`}
              mode={activeMode}
              onTemplatesChanged={reloadOverview}
            />
          </TabsContent>
        </Tabs>
      )}

      <PromptPackDialog
        openMode={packDialogMode}
        activeMode={activeMode}
        onClose={() => setPackDialogMode(null)}
        onImported={handleRefreshAll}
      />
    </div>
  );
}

// Wrap useSearchParams in Suspense for Next.js static export (`output: "export"`).
export default function PromptsPage() {
  return (
    <React.Suspense fallback={null}>
      <PromptsWorkspaceInner />
    </React.Suspense>
  );
}
