"use client";

import * as React from "react";

import Link from "next/link";

import {
  ChevronDownIcon,
  ChevronUpIcon,
  ClockAlertIcon,
  ExternalLinkIcon,
  GitCompareIcon,
  Loader2Icon,
  RotateCcwIcon,
  SaveIcon,
  ShieldAlertIcon,
  TimerResetIcon,
} from "lucide-react";
import { toast } from "sonner";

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
import { Collapsible, CollapsibleContent, CollapsibleTrigger } from "@/components/ui/collapsible";
import {
  Dialog,
  DialogContent,
  DialogDescription,
  DialogHeader,
  DialogTitle,
} from "@/components/ui/dialog";
import { Input } from "@/components/ui/input";
import { Label } from "@/components/ui/label";
import { Separator } from "@/components/ui/separator";
import { Textarea } from "@/components/ui/textarea";
import { api } from "@/lib/api";
import type { PromptAgentOverview, PromptJudgeOverview, TaskMode } from "@/lib/types";
import { cn } from "@/lib/utils";

import { PromptDiffView } from "./prompt-diff-view";

function failActionLabel(action: PromptJudgeOverview["fail_action"]): string {
  if (action === "allow") return "放行 (allow)";
  if (action === "deny") return "拒绝 (deny)";
  return "转人工审批 (ask)";
}

export interface WrapupGuardrailPanelProps {
  mode: TaskMode;
  agents: PromptAgentOverview[];
  judge: PromptJudgeOverview;
  onOverviewRefresh: () => void;
}

export function WrapupGuardrailPanel({
  mode,
  agents,
  judge,
  onOverviewRefresh,
}: WrapupGuardrailPanelProps) {
  const [selectedKey, setSelectedKey] = React.useState<string>(() => agents[0]?.key ?? "");

  React.useEffect(() => {
    if (agents.length === 0) {
      setSelectedKey("");
      return;
    }
    setSelectedKey((prev) => (prev && agents.some((a) => a.key === prev) ? prev : agents[0].key));
  }, [agents]);

  const selectedAgent = React.useMemo(
    () => agents.find((a) => a.key === selectedKey) ?? null,
    [agents, selectedKey],
  );

  // Per-run wrapup state
  const [wrapupPrompt, setWrapupPrompt] = React.useState("");
  const [wrapupTurns, setWrapupTurns] = React.useState("0");
  const [savingWrapup, setSavingWrapup] = React.useState(false);
  const [showWrapupDefault, setShowWrapupDefault] = React.useState(false);

  // Task-timeout wrapup state
  const [ttPrompt, setTtPrompt] = React.useState("");
  const [ttTurns, setTtTurns] = React.useState("0");
  const [savingTt, setSavingTt] = React.useState(false);
  const [showTtDefault, setShowTtDefault] = React.useState(false);

  // Judge state
  const [judgePrompt, setJudgePrompt] = React.useState(judge.prompt);
  const [savingJudge, setSavingJudge] = React.useState(false);
  const [showJudgeDefault, setShowJudgeDefault] = React.useState(false);

  // Diff modal & Reset confirmation
  const [diffModal, setDiffModal] = React.useState<{
    title: string;
    leftLabel: string;
    rightLabel: string;
    oldText: string;
    newText: string;
  } | null>(null);
  const [resetKind, setResetKind] = React.useState<"wrapup" | "task_timeout" | "judge" | null>(null);
  const [resetting, setResetting] = React.useState(false);

  // Sync agent wrapup drafts whenever selected agent data updates.
  React.useEffect(() => {
    if (!selectedAgent) return;
    setWrapupPrompt(selectedAgent.wrapup_prompt ?? "");
    setWrapupTurns(String(selectedAgent.wrapup_max_turns ?? 0));
    setTtPrompt(selectedAgent.task_timeout_wrapup_prompt ?? "");
    setTtTurns(String(selectedAgent.task_timeout_wrapup_max_turns ?? 0));
  }, [selectedAgent]);

  // Sync judge prompt when overview refreshes.
  React.useEffect(() => {
    setJudgePrompt(judge.prompt ?? "");
  }, [judge.prompt]);

  const isSecurityAgent = (selectedAgent?.mode ?? mode) === "security";
  const defaultWord = isSecurityAgent ? "原版默认" : "内置默认";

  async function handleSaveWrapup() {
    if (!selectedAgent || savingWrapup) return;
    setSavingWrapup(true);
    try {
      const turns = Math.max(0, Math.floor(Number(wrapupTurns) || 0));
      await api.saveAgentWrapup(selectedAgent.key, wrapupPrompt, turns);
      toast.success(
        wrapupPrompt.trim() || turns > 0
          ? `已保存「${selectedAgent.name}」的单轮收尾提示词（下次运行生效）`
          : `已清空覆盖，「${selectedAgent.name}」将使用${defaultWord}`,
      );
      onOverviewRefresh();
    } catch (err) {
      toast.error(`保存失败：${err instanceof Error ? err.message : String(err)}`);
    } finally {
      setSavingWrapup(false);
    }
  }

  async function handleSaveTaskTimeoutWrapup() {
    if (!selectedAgent || savingTt) return;
    setSavingTt(true);
    try {
      const turns = Math.max(0, Math.floor(Number(ttTurns) || 0));
      await api.saveAgentTaskTimeoutWrapup(selectedAgent.key, ttPrompt, turns);
      toast.success(`已保存「${selectedAgent.name}」的任务级超时收尾提示词（下次运行生效）`);
      onOverviewRefresh();
    } catch (err) {
      toast.error(`保存失败：${err instanceof Error ? err.message : String(err)}`);
    } finally {
      setSavingTt(false);
    }
  }

  async function handleSaveJudge() {
    if (savingJudge) return;
    setSavingJudge(true);
    try {
      await api.interceptSetJudgeConfig({
        enabled: judge.enabled,
        profile_id: judge.profile_id,
        prompt: judgePrompt,
        timeout_seconds: judge.timeout_seconds,
        fail_action: judge.fail_action,
        ask_timeout_seconds: judge.ask_timeout_seconds,
        ask_timeout_action: judge.ask_timeout_action,
      });
      toast.success("已保存全局安全裁判提示词（其余裁判开关与策略保持不变）");
      onOverviewRefresh();
    } catch (err) {
      toast.error(`保存失败：${err instanceof Error ? err.message : String(err)}`);
    } finally {
      setSavingJudge(false);
    }
  }

  async function confirmReset() {
    if (!resetKind || resetting) return;
    setResetting(true);
    try {
      if (resetKind === "wrapup" && selectedAgent) {
        await api.resetAgentWrapup(selectedAgent.key);
        toast.success(`已将「${selectedAgent.name}」单轮收尾恢复为${defaultWord}`);
      } else if (resetKind === "task_timeout" && selectedAgent) {
        await api.resetAgentTaskTimeoutWrapup(selectedAgent.key);
        toast.success(`已将「${selectedAgent.name}」任务超时收尾恢复为${defaultWord}`);
      } else if (resetKind === "judge") {
        const res = await api.resetJudgePrompt();
        setJudgePrompt(res.prompt);
        toast.success("已恢复全局安全裁判提示词为原版默认（开关与模型绑定未受影响）");
      }
      setResetKind(null);
      onOverviewRefresh();
    } catch (err) {
      toast.error(`恢复失败：${err instanceof Error ? err.message : String(err)}`);
    } finally {
      setResetting(false);
    }
  }

  return (
    <div className="flex flex-col gap-6">
      {/* Section A: Per-Agent Wrap-Up Prompts */}
      <div className="flex flex-col gap-4">
        <div className="flex flex-wrap items-center justify-between gap-2">
          <div>
            <h2 className="flex items-center gap-2 font-semibold text-base">
              <TimerResetIcon className="size-4 text-primary" />
              角色收尾提示词（{mode === "general" ? "通用工作模式" : "安全渗透模式"}）
            </h2>
            <p className="text-muted-foreground text-xs">
              与「Agent 详情 → 收尾提示词」共用同一份数据库存储，在此修改立即同步生效。
            </p>
          </div>
        </div>

        {/* Agent Selector Strip */}
        <div className="flex flex-wrap gap-2">
          {agents.map((a) => {
            const active = a.key === selectedKey;
            const customized = a.is_wrapup_customized || a.is_task_timeout_wrapup_customized;
            return (
              <button
                key={a.key}
                type="button"
                onClick={() => setSelectedKey(a.key)}
                className={cn(
                  "flex items-center gap-2 rounded-lg border px-3 py-2 text-left text-xs transition-colors",
                  active
                    ? "border-primary bg-primary/10 font-medium text-foreground ring-1 ring-primary/25"
                    : "border-border bg-card text-muted-foreground hover:border-primary/40 hover:text-foreground",
                )}
              >
                <span>{a.name}</span>
                <span className="font-mono text-[10px] opacity-70">{a.key}</span>
                {customized && (
                  <Badge
                    variant="outline"
                    className="h-4 border-amber-500/40 bg-amber-500/10 px-1 py-0 text-[9px] text-amber-600 dark:text-amber-400"
                  >
                    已自定义
                  </Badge>
                )}
                {a.task_timeout_wrapup_supported && (
                  <Badge variant="secondary" className="h-4 px-1 py-0 text-[9px]">
                    含超时收尾
                  </Badge>
                )}
              </button>
            );
          })}
        </div>

        {selectedAgent && (
          <div className={cn("grid gap-4", selectedAgent.task_timeout_wrapup_supported ? "xl:grid-cols-2" : "grid-cols-1")}>
            {/* Card 1: Per-Run Wrap-up */}
            <Card className="flex flex-col gap-4 py-4">
              <CardHeader className="gap-1.5 border-b px-5 pb-3.5">
                <div className="flex flex-wrap items-center justify-between gap-2">
                  <CardTitle className="text-sm">
                    单轮收尾提示词 · {selectedAgent.name}
                  </CardTitle>
                  {selectedAgent.is_wrapup_customized ? (
                    <Badge
                      variant="outline"
                      className="border-amber-500/40 bg-amber-500/10 text-[11px] text-amber-600 dark:text-amber-400"
                    >
                      已自定义
                    </Badge>
                  ) : (
                    <Badge variant="secondary" className="text-[11px]">
                      {defaultWord}
                    </Badge>
                  )}
                </div>
                <CardDescription className="text-xs leading-relaxed">
                  当单次执行因步数耗尽或单轮超时终止时注入，用于沉淀未落盘结论与产物。留空即沿用{defaultWord}。
                </CardDescription>
              </CardHeader>

              <CardContent className="flex flex-1 flex-col gap-3 px-5">
                <Textarea
                  rows={8}
                  className="font-mono text-xs leading-relaxed"
                  value={wrapupPrompt}
                  onChange={(e) => setWrapupPrompt(e.target.value)}
                  placeholder={selectedAgent.wrapup_default || `留空则使用${defaultWord}收尾提示词`}
                />

                <div className="flex flex-wrap items-end gap-3">
                  <div className="grid gap-1">
                    <Label htmlFor="wu-turns" className="text-xs">
                      收尾最大轮数（0 = 默认 {selectedAgent.wrapup_max_turns_default} 轮）
                    </Label>
                    <Input
                      id="wu-turns"
                      type="number"
                      min={0}
                      className="h-8 w-36 text-xs"
                      value={wrapupTurns}
                      onChange={(e) => setWrapupTurns(e.target.value)}
                    />
                  </div>
                </div>

                <div className="flex flex-wrap items-center gap-2 pt-1">
                  <Button
                    type="button"
                    size="sm"
                    disabled={savingWrapup}
                    onClick={() => {
                      void handleSaveWrapup();
                    }}
                  >
                    {savingWrapup ? <Loader2Icon className="size-3.5 animate-spin" /> : <SaveIcon className="size-3.5" />}
                    保存
                  </Button>
                  {selectedAgent.wrapup_default && (
                    <Button
                      type="button"
                      size="sm"
                      variant="outline"
                      onClick={() =>
                        setDiffModal({
                          title: `单轮收尾提示词对比 · ${selectedAgent.name}`,
                          leftLabel: `${defaultWord}收尾提示词`,
                          rightLabel: wrapupPrompt.trim() ? "当前自定义编辑内容" : "当前为空（生效内置默认）",
                          oldText: selectedAgent.wrapup_default,
                          newText: wrapupPrompt.trim() ? wrapupPrompt : selectedAgent.wrapup_default,
                        })
                      }
                    >
                      <GitCompareIcon className="size-3.5" />
                      对比{defaultWord}
                    </Button>
                  )}
                  <Button
                    type="button"
                    size="sm"
                    variant="outline"
                    onClick={() => setResetKind("wrapup")}
                  >
                    <RotateCcwIcon className="size-3.5" />
                    恢复{defaultWord}
                  </Button>
                </div>

                {selectedAgent.wrapup_default && (
                  <Collapsible open={showWrapupDefault} onOpenChange={setShowWrapupDefault} className="pt-1">
                    <CollapsibleTrigger asChild>
                      <Button type="button" variant="ghost" size="sm" className="h-7 gap-1 px-2 text-xs text-muted-foreground">
                        {showWrapupDefault ? <ChevronUpIcon className="size-3.5" /> : <ChevronDownIcon className="size-3.5" />}
                        {showWrapupDefault ? `收起${defaultWord}正文` : `查看只读${defaultWord}正文`}
                      </Button>
                    </CollapsibleTrigger>
                    <CollapsibleContent className="pt-2">
                      <pre className="max-h-44 overflow-auto rounded-md border bg-muted/30 p-2.5 font-mono text-[11px] leading-relaxed whitespace-pre-wrap text-muted-foreground">
                        {selectedAgent.wrapup_default}
                      </pre>
                    </CollapsibleContent>
                  </Collapsible>
                )}
              </CardContent>
            </Card>

            {/* Card 2: Task-Timeout Wrap-up (when supported) */}
            {selectedAgent.task_timeout_wrapup_supported && (
              <Card className="flex flex-col gap-4 py-4">
                <CardHeader className="gap-1.5 border-b px-5 pb-3.5">
                  <div className="flex flex-wrap items-center justify-between gap-2">
                    <CardTitle className="flex items-center gap-1.5 text-sm">
                      <ClockAlertIcon className="size-4 text-amber-500" />
                      任务级超时收尾提示词 · {selectedAgent.name}
                    </CardTitle>
                    {selectedAgent.is_task_timeout_wrapup_customized ? (
                      <Badge
                        variant="outline"
                        className="border-amber-500/40 bg-amber-500/10 text-[11px] text-amber-600 dark:text-amber-400"
                      >
                        已自定义
                      </Badge>
                    ) : (
                      <Badge variant="secondary" className="text-[11px]">
                        {defaultWord}
                      </Badge>
                    )}
                  </div>
                  <CardDescription className="text-xs leading-relaxed">
                    当整个任务到达总超时上限即将结束时注入（独立于单轮收尾），指导角色立即收口并做最终判定。
                  </CardDescription>
                </CardHeader>

                <CardContent className="flex flex-1 flex-col gap-3 px-5">
                  <Textarea
                    rows={8}
                    className="font-mono text-xs leading-relaxed"
                    value={ttPrompt}
                    onChange={(e) => setTtPrompt(e.target.value)}
                    placeholder={selectedAgent.task_timeout_wrapup_default || `留空则使用${defaultWord}任务超时收尾词`}
                  />

                  <div className="flex flex-wrap items-end gap-3">
                    <div className="grid gap-1">
                      <Label htmlFor="tt-turns" className="text-xs">
                        超时收尾最大轮数（0 = 默认 {selectedAgent.task_timeout_wrapup_max_turns_default} 轮）
                      </Label>
                      <Input
                        id="tt-turns"
                        type="number"
                        min={0}
                        className="h-8 w-36 text-xs"
                        value={ttTurns}
                        onChange={(e) => setTtTurns(e.target.value)}
                      />
                    </div>
                  </div>

                  <div className="flex flex-wrap items-center gap-2 pt-1">
                    <Button
                      type="button"
                      size="sm"
                      disabled={savingTt}
                      onClick={() => {
                        void handleSaveTaskTimeoutWrapup();
                      }}
                    >
                      {savingTt ? <Loader2Icon className="size-3.5 animate-spin" /> : <SaveIcon className="size-3.5" />}
                      保存
                    </Button>
                    {selectedAgent.task_timeout_wrapup_default && (
                      <Button
                        type="button"
                        size="sm"
                        variant="outline"
                        onClick={() =>
                          setDiffModal({
                            title: `任务超时收尾提示词对比 · ${selectedAgent.name}`,
                            leftLabel: `${defaultWord}任务超时收尾`,
                            rightLabel: ttPrompt.trim() ? "当前自定义编辑内容" : "当前为空（生效内置默认）",
                            oldText: selectedAgent.task_timeout_wrapup_default,
                            newText: ttPrompt.trim() ? ttPrompt : selectedAgent.task_timeout_wrapup_default,
                          })
                        }
                      >
                        <GitCompareIcon className="size-3.5" />
                        对比{defaultWord}
                      </Button>
                    )}
                    <Button
                      type="button"
                      size="sm"
                      variant="outline"
                      onClick={() => setResetKind("task_timeout")}
                    >
                      <RotateCcwIcon className="size-3.5" />
                      恢复{defaultWord}
                    </Button>
                  </div>

                  {selectedAgent.task_timeout_wrapup_default && (
                    <Collapsible open={showTtDefault} onOpenChange={setShowTtDefault} className="pt-1">
                      <CollapsibleTrigger asChild>
                        <Button type="button" variant="ghost" size="sm" className="h-7 gap-1 px-2 text-xs text-muted-foreground">
                          {showTtDefault ? <ChevronUpIcon className="size-3.5" /> : <ChevronDownIcon className="size-3.5" />}
                          {showTtDefault ? `收起${defaultWord}正文` : `查看只读${defaultWord}正文`}
                        </Button>
                      </CollapsibleTrigger>
                      <CollapsibleContent className="pt-2">
                        <pre className="max-h-44 overflow-auto rounded-md border bg-muted/30 p-2.5 font-mono text-[11px] leading-relaxed whitespace-pre-wrap text-muted-foreground">
                          {selectedAgent.task_timeout_wrapup_default}
                        </pre>
                      </CollapsibleContent>
                    </Collapsible>
                  )}
                </CardContent>
              </Card>
            )}
          </div>
        )}
      </div>

      <Separator />

      {/* Section B: Global Intercept LLM Judge Prompt */}
      <Card className="gap-4 py-4">
        <CardHeader className="gap-2 border-b px-5 pb-4">
          <div className="flex flex-wrap items-start justify-between gap-3">
            <div className="flex flex-col gap-1">
              <div className="flex flex-wrap items-center gap-2">
                <ShieldAlertIcon className="size-4 text-primary" />
                <CardTitle className="text-base">全局安全裁判提示词（LLM 兜底审批裁判）</CardTitle>
                <Badge variant="outline" className="border-primary/40 bg-primary/5 text-[11px] text-primary">
                  全局共享 · 双模式生效
                </Badge>
                {judge.is_customized ? (
                  <Badge
                    variant="outline"
                    className="border-amber-500/40 bg-amber-500/10 text-[11px] text-amber-600 dark:text-amber-400"
                  >
                    已自定义
                  </Badge>
                ) : (
                  <Badge variant="secondary" className="text-[11px]">
                    原版默认
                  </Badge>
                )}
              </div>
              <CardDescription className="text-xs">
                当工具调用未命中静态拦截规则时，由该裁判提示词驱动 LLM 判定 allow / ask / deny。此处仅编辑提示词正文，自动保留现有启停开关、模型绑定与超时策略。
              </CardDescription>
            </div>

            <Button variant="outline" size="sm" className="h-8 text-xs" asChild>
              <Link href="/system/intercept">
                <ExternalLinkIcon className="size-3.5" />
                前往拦截规则配置
              </Link>
            </Button>
          </div>

          <div className="flex flex-wrap items-center gap-2 pt-1 text-[11px]">
            <Badge
              variant="outline"
              className={cn(
                judge.enabled
                  ? "border-emerald-500/40 bg-emerald-500/10 text-emerald-600 dark:text-emerald-400"
                  : "text-muted-foreground",
              )}
            >
              状态：{judge.enabled ? "已启用" : "未启用"}
            </Badge>
            <Badge variant="outline" className="text-muted-foreground">
              失败回退：{failActionLabel(judge.fail_action)}
            </Badge>
            <Badge variant="outline" className="text-muted-foreground tabular-nums">
              裁判超时：{judge.timeout_seconds}s
            </Badge>
          </div>
        </CardHeader>

        <CardContent className="flex flex-col gap-3 px-5">
          <Textarea
            rows={10}
            className="font-mono text-xs leading-relaxed"
            value={judgePrompt}
            onChange={(e) => setJudgePrompt(e.target.value)}
            placeholder={judge.default_prompt || "输入 LLM 安全裁判提示词…"}
          />

          <div className="flex flex-wrap items-center gap-2">
            <Button
              type="button"
              size="sm"
              disabled={savingJudge}
              onClick={() => {
                void handleSaveJudge();
              }}
            >
              {savingJudge ? <Loader2Icon className="size-3.5 animate-spin" /> : <SaveIcon className="size-3.5" />}
              保存裁判提示词
            </Button>

            {judge.default_prompt && (
              <Button
                type="button"
                size="sm"
                variant="outline"
                onClick={() =>
                  setDiffModal({
                    title: "全局安全裁判提示词对比",
                    leftLabel: "原版默认裁判提示词",
                    rightLabel: "当前编辑内容",
                    oldText: judge.default_prompt,
                    newText: judgePrompt,
                  })
                }
              >
                <GitCompareIcon className="size-3.5" />
                对比原版默认
              </Button>
            )}

            <Button type="button" size="sm" variant="outline" onClick={() => setResetKind("judge")}>
              <RotateCcwIcon className="size-3.5" />
              恢复原版默认
            </Button>
          </div>

          {judge.default_prompt && (
            <Collapsible open={showJudgeDefault} onOpenChange={setShowJudgeDefault}>
              <CollapsibleTrigger asChild>
                <Button type="button" variant="ghost" size="sm" className="h-7 gap-1 px-2 text-xs text-muted-foreground">
                  {showJudgeDefault ? <ChevronUpIcon className="size-3.5" /> : <ChevronDownIcon className="size-3.5" />}
                  {showJudgeDefault ? "收起原版默认裁判提示词" : "查看只读原版默认裁判提示词"}
                </Button>
              </CollapsibleTrigger>
              <CollapsibleContent className="pt-2">
                <pre className="max-h-52 overflow-auto rounded-md border bg-muted/30 p-3 font-mono text-[11px] leading-relaxed whitespace-pre-wrap text-muted-foreground">
                  {judge.default_prompt}
                </pre>
              </CollapsibleContent>
            </Collapsible>
          )}
        </CardContent>
      </Card>

      {/* Diff Modal */}
      <Dialog
        open={Boolean(diffModal)}
        onOpenChange={(o) => {
          if (!o) setDiffModal(null);
        }}
      >
        <DialogContent className="sm:max-w-4xl">
          <DialogHeader>
            <DialogTitle>{diffModal?.title}</DialogTitle>
            <DialogDescription>支持行内对比与左右分栏对比</DialogDescription>
          </DialogHeader>
          {diffModal && (
            <PromptDiffView
              oldText={diffModal.oldText}
              newText={diffModal.newText}
              leftLabel={diffModal.leftLabel}
              rightLabel={diffModal.rightLabel}
            />
          )}
        </DialogContent>
      </Dialog>

      {/* Reset Confirmation */}
      <AlertDialog
        open={Boolean(resetKind)}
        onOpenChange={(o) => {
          if (!o) setResetKind(null);
        }}
      >
        <AlertDialogContent>
          <AlertDialogHeader>
            <AlertDialogTitle>
              {resetKind === "judge"
                ? "确认将全局安全裁判提示词恢复为原版默认？"
                : resetKind === "task_timeout"
                  ? `确认将「${selectedAgent?.name}」任务超时收尾恢复为${defaultWord}？`
                  : `确认将「${selectedAgent?.name}」单轮收尾恢复为${defaultWord}？`}
            </AlertDialogTitle>
            <AlertDialogDescription>
              {resetKind === "judge"
                ? "仅还原裁判提示词正文，现有的启用状态、绑定模型、超时和失败策略都将完整保留。"
                : "将清空自定义收尾正文与自定义轮数，立即回退至内置基线配置。"}
            </AlertDialogDescription>
          </AlertDialogHeader>
          <AlertDialogFooter>
            <AlertDialogCancel disabled={resetting}>取消</AlertDialogCancel>
            <AlertDialogAction
              disabled={resetting}
              onClick={() => {
                void confirmReset();
              }}
            >
              {resetting && <Loader2Icon className="mr-1.5 size-3.5 animate-spin" />}
              确认恢复
            </AlertDialogAction>
          </AlertDialogFooter>
        </AlertDialogContent>
      </AlertDialog>
    </div>
  );
}
