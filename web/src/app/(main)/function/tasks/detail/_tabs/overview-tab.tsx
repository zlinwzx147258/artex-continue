"use client";

import * as React from "react";

import {
  ActivityIcon,
  AlertTriangleIcon,
  ArrowRightIcon,
  BugIcon,
  CheckIcon,
  ClockIcon,
  CoinsIcon,
  FileCodeIcon,
  ListChecksIcon,
  PackageCheckIcon,
  PencilIcon,
  PlusIcon,
  RefreshCwIcon,
  ShieldAlertIcon,
  ShieldCheckIcon,
  TargetIcon,
  Trash2Icon,
  XIcon,
} from "lucide-react";

import { StatusBadge } from "@/components/status-badge";
import { Badge } from "@/components/ui/badge";
import { Button } from "@/components/ui/button";
import { Card, CardContent, CardDescription, CardHeader, CardTitle } from "@/components/ui/card";
import { Input } from "@/components/ui/input";
import { NativeSelect, NativeSelectOption } from "@/components/ui/native-select";
import { Progress } from "@/components/ui/progress";
import { Switch } from "@/components/ui/switch";
import { Tooltip, TooltipContent, TooltipTrigger } from "@/components/ui/tooltip";
import { startVisibilityAwareInterval } from "@/hooks/use-visibility-aware-interval";
import { api } from "@/lib/api";
import {
  DELIVERABLE_KIND_META,
  DELIVERABLE_KINDS,
  DELIVERABLE_STATUS_META,
  DELIVERABLE_STATUSES,
  normalizeTaskMode,
} from "@/lib/deliverables";
import type {
  AssetInterceptKind,
  AssetInterceptRule,
  Deliverable,
  DeliverableKind,
  DeliverableStatus,
  Finding,
  ModelTokenStat,
  Stats,
  Task,
  TaskConstraint,
  TaskGoal,
  TaskMode,
  TaskNode,
  TaskScopeRow,
  WorkerUsage,
} from "@/lib/types";
import { cn } from "@/lib/utils";

// 紧凑格式化 token 数（12345 → 12.3k，2000000 → 2M）。
function fmtTokens(n: number): string {
  if (n >= 1_000_000) return (n / 1_000_000).toFixed(n >= 10_000_000 ? 0 : 1) + "M";
  if (n >= 1000) return (n / 1000).toFixed(n >= 10000 ? 0 : 1) + "k";
  return String(n);
}

// 缓存命中率 = 缓存读 / 输入（InputTokens 已含 cache_read 子集，故比值在 0–100%，保留 1 位小数）。
function cacheHitRate(cacheRead: number, input: number): string {
  if (input <= 0) return "—";
  const pct = Math.min(100, Math.max(0, (cacheRead / input) * 100));
  return `${pct.toFixed(1)}%`;
}

function laneHitTone(cacheRead: number, input: number): string {
  if (input <= 0) return "text-muted-foreground";
  const pct = (cacheRead / input) * 100;
  if (pct >= 90) return "text-emerald-500";
  if (pct >= 60) return "text-amber-500";
  return "text-muted-foreground";
}

// 测试范围一条的显示值：域名 / 网段 / 公司。
function scopeValue(row: TaskScopeRow): string {
  if (row.value) return row.value;
  if (row.domain) return row.domain;
  if (row.net) return row.net;
  if (row.company_id) return row.company_name?.trim() ? row.company_name : `企业 #${row.company_id}`;
  return "—";
}

const SCOPE_KIND_LABELS: Record<TaskScopeRow["kind"], string> = {
  company: "公司",
  root_domain: "根域名",
  subdomain: "子域名",
  ip: "IP",
  cidr: "网段",
  icp: "ICP",
  keyword: "关键词",
};

const SCOPE_SOURCE_LABELS: Record<TaskScopeRow["source"], string> = {
  auto: "自动",
  agent: "Agent",
  manual: "手动",
};

function StatCard({
  label,
  value,
  sub,
  icon: Icon,
}: {
  label: string;
  value: React.ReactNode;
  sub?: string;
  icon: React.ElementType;
}) {
  return (
    <Card className="gap-1.5">
      <CardHeader className="pb-0">
        <CardDescription className="flex items-center gap-1.5">
          <Icon className="size-3.5" /> {label}
        </CardDescription>
        <CardTitle className="text-2xl tabular-nums">{value}</CardTitle>
      </CardHeader>
      {sub && <CardContent className="text-xs text-muted-foreground">{sub}</CardContent>}
    </Card>
  );
}

export function OverviewTab({
  taskId,
  task: initialTask,
  mode,
  onNavigateTab,
}: {
  taskId: string;
  task?: Task | null;
  mode?: TaskMode;
  onNavigateTab?: (tab: string) => void;
}) {
  const [task, setTask] = React.useState<Task | null>(null);
  const [stats, setStats] = React.useState<Stats | null>(null);
  const [intents, setIntents] = React.useState<TaskNode[]>([]);
  const [findings, setFindings] = React.useState<Finding[]>([]);
  const [deliverables, setDeliverables] = React.useState<Deliverable[]>([]);
  const [coverage, setCoverage] = React.useState<{
    enabled: boolean;
    scope_rows: number;
    denominator: number;
    tested: number;
    pct: number | null;
    by_type: { type: string; total: number; tested: number }[];
  } | null>(null);
  // 正在重跑的意图 id（含 "__all__" 表示批量），用于禁用按钮 + 转圈。
  const [rerunning, setRerunning] = React.useState<Set<string>>(new Set());
  // 测试范围列表 + 新增表单状态。
  const [scope, setScope] = React.useState<TaskScopeRow[]>([]);
  const [scopeKind, setScopeKind] = React.useState<TaskScopeRow["kind"]>("root_domain");
  const [scopeValueInput, setScopeValueInput] = React.useState("");
  const [scopeBusy, setScopeBusy] = React.useState(false);
  const [scopeErr, setScopeErr] = React.useState("");
  // 按模型 / 按通道的 token 用量（来自常开的 llm_usage 计量账本，逐次精确）。
  const [modelTokens, setModelTokens] = React.useState<ModelTokenStat[]>([]);
  const [workerTokens, setWorkerTokens] = React.useState<WorkerUsage[]>([]);
  // 目标管理：目标列表 + 新增表单 + 行内编辑状态。
  const [goals, setGoals] = React.useState<TaskGoal[]>([]);
  const [goalText, setGoalText] = React.useState("");
  const [goalVuln, setGoalVuln] = React.useState("");
  const [goalBusy, setGoalBusy] = React.useState(false);
  const [goalErr, setGoalErr] = React.useState("");
  const [editingGoalId, setEditingGoalId] = React.useState<string | null>(null);
  const [editText, setEditText] = React.useState("");
  const [editVuln, setEditVuln] = React.useState("");
  // 约束管理：约束列表 + 新增表单 + 行内编辑状态。
  const [constraints, setConstraints] = React.useState<TaskConstraint[]>([]);
  const [conText, setConText] = React.useState("");
  const [conKind, setConKind] = React.useState<TaskConstraint["kind"]>("deny");
  const [conBusy, setConBusy] = React.useState(false);
  const [conErr, setConErr] = React.useState("");
  const [editingConId, setEditingConId] = React.useState<string | null>(null);
  const [editConText, setEditConText] = React.useState("");
  const [editConKind, setEditConKind] = React.useState<TaskConstraint["kind"]>("deny");

  const mountedRef = React.useRef(true);
  const taskIdRef = React.useRef(taskId);
  const mainSeqRef = React.useRef(0);
  const tokensSeqRef = React.useRef(0);
  const tokensInFlightRef = React.useRef(false);
  const scopeSeqRef = React.useRef(0);
  const scopeInFlightRef = React.useRef(false);
  const scopeMutatingRef = React.useRef<Set<symbol>>(new Set());
  const goalsSeqRef = React.useRef(0);
  const goalsInFlightRef = React.useRef(false);
  const goalsMutatingRef = React.useRef<Set<symbol>>(new Set());
  const constraintsSeqRef = React.useRef(0);
  const constraintsInFlightRef = React.useRef(false);
  const constraintsMutatingRef = React.useRef<Set<symbol>>(new Set());
  const coverageSeqRef = React.useRef(0);
  const coverageInFlightRef = React.useRef(false);
  const deliverablesSeqRef = React.useRef(0);
  const deliverablesInFlightRef = React.useRef(false);
  const goalBusyRef = React.useRef(false);
  const conBusyRef = React.useRef(false);
  const scopeBusyRef = React.useRef(false);
  const rerunningRef = React.useRef<Set<string>>(new Set());

  const effectiveTask = task ?? initialTask ?? null;
  const resolvedMode = normalizeTaskMode(mode ?? effectiveTask?.mode);
  const isGeneral = resolvedMode === "general";

  React.useEffect(() => {
    mountedRef.current = true;
    return () => {
      mountedRef.current = false;
    };
  }, []);

  React.useEffect(() => {
    taskIdRef.current = taskId;
  }, [taskId]);

  const loadTokens = React.useCallback(
    async (force = false) => {
      if (!force && tokensInFlightRef.current) return;
      const forTask = taskId;
      const seq = ++tokensSeqRef.current;
      tokensInFlightRef.current = true;
      try {
        const resp = await api.tokensByModel(forTask);
        if (!mountedRef.current || taskIdRef.current !== forTask || tokensSeqRef.current !== seq) return;
        setModelTokens(resp.models);
        setWorkerTokens(resp.by_worker ?? []);
      } catch {
        // 忽略：无 PG 时接口报错，卡片自然为空
      } finally {
        if (tokensSeqRef.current === seq) tokensInFlightRef.current = false;
      }
    },
    [taskId],
  );

  const loadScope = React.useCallback(
    async (force = false) => {
      if (!force && (scopeInFlightRef.current || scopeMutatingRef.current.size > 0)) return;
      const forTask = taskId;
      const seq = ++scopeSeqRef.current;
      scopeInFlightRef.current = true;
      try {
        const resp = await api.taskScope(forTask);
        if (!mountedRef.current || taskIdRef.current !== forTask || scopeSeqRef.current !== seq) return;
        setScope(resp.scope);
      } catch {
        // 忽略：无 asset store 时接口 503，范围卡片自然为空
      } finally {
        if (scopeSeqRef.current === seq) scopeInFlightRef.current = false;
      }
    },
    [taskId],
  );

  const loadDeliverables = React.useCallback(
    async (force = false) => {
      if (!force && deliverablesInFlightRef.current) return;
      const forTask = taskId;
      const seq = ++deliverablesSeqRef.current;
      deliverablesInFlightRef.current = true;
      try {
        const rows = await api.taskDeliverables(forTask);
        if (!mountedRef.current || taskIdRef.current !== forTask || deliverablesSeqRef.current !== seq) return;
        setDeliverables(rows);
      } catch {
        // 忽略：瞬时错误，下次轮询重试
      } finally {
        if (deliverablesSeqRef.current === seq) deliverablesInFlightRef.current = false;
      }
    },
    [taskId],
  );

  const loadGoals = React.useCallback(
    async (force = false) => {
      if (!force && (goalsInFlightRef.current || goalsMutatingRef.current.size > 0)) return;
      const forTask = taskId;
      const seq = ++goalsSeqRef.current;
      goalsInFlightRef.current = true;
      try {
        const resp = await api.taskGoals(forTask);
        if (!mountedRef.current || taskIdRef.current !== forTask || goalsSeqRef.current !== seq) return;
        setGoals(resp.goals);
      } catch {
        // 忽略：瞬时错误，下次轮询重试
      } finally {
        if (goalsSeqRef.current === seq) goalsInFlightRef.current = false;
      }
    },
    [taskId],
  );

  const addGoal = async () => {
    if (goalBusy || goalBusyRef.current) return;
    const text = goalText.trim();
    if (!text) return;
    const forTask = taskId;
    const mutSet = goalsMutatingRef.current;
    const mutToken = Symbol();
    goalBusyRef.current = true;
    setGoalBusy(true);
    setGoalErr("");
    mutSet.add(mutToken);
    goalsSeqRef.current += 1;
    goalsInFlightRef.current = false;
    try {
      await api.addGoal(forTask, text, isGeneral ? undefined : goalVuln.trim() || undefined);
      if (!mountedRef.current || taskIdRef.current !== forTask) return;
      setGoalText("");
      setGoalVuln("");
      await loadGoals(true);
    } catch (e) {
      if (!mountedRef.current || taskIdRef.current !== forTask) return;
      setGoalErr(e instanceof Error ? e.message : "添加失败");
    } finally {
      mutSet.delete(mutToken);
      if (mountedRef.current && taskIdRef.current === forTask) {
        goalBusyRef.current = false;
        setGoalBusy(false);
      }
    }
  };

  const startEditGoal = (g: TaskGoal) => {
    setEditingGoalId(g.id);
    setEditText(g.text);
    setEditVuln(g.vulnclass ?? "");
  };

  const cancelEditGoal = () => {
    setEditingGoalId(null);
    setEditText("");
    setEditVuln("");
  };

  const saveEditGoal = async (g: TaskGoal) => {
    if (goalBusy || goalBusyRef.current) return;
    const text = editText.trim();
    if (!text) return;
    const forTask = taskId;
    const mutSet = goalsMutatingRef.current;
    const mutToken = Symbol();
    goalBusyRef.current = true;
    setGoalBusy(true);
    setGoalErr("");
    mutSet.add(mutToken);
    goalsSeqRef.current += 1;
    goalsInFlightRef.current = false;
    try {
      await api.updateGoal(forTask, g.id, text, isGeneral ? undefined : editVuln.trim() || undefined);
      if (!mountedRef.current || taskIdRef.current !== forTask) return;
      cancelEditGoal();
      await loadGoals(true);
    } catch (e) {
      if (!mountedRef.current || taskIdRef.current !== forTask) return;
      setGoalErr(e instanceof Error ? e.message : "保存失败");
    } finally {
      mutSet.delete(mutToken);
      if (mountedRef.current && taskIdRef.current === forTask) {
        goalBusyRef.current = false;
        setGoalBusy(false);
      }
    }
  };

  const removeGoal = async (g: TaskGoal) => {
    const forTask = taskId;
    const mutSet = goalsMutatingRef.current;
    const mutToken = Symbol();
    mutSet.add(mutToken);
    goalsSeqRef.current += 1;
    goalsInFlightRef.current = false;
    setGoals((prev) => prev.filter((x) => x.id !== g.id));
    try {
      await api.deleteGoal(forTask, g.id);
      if (taskIdRef.current === forTask) {
        goalsSeqRef.current += 1;
        goalsInFlightRef.current = false;
      }
    } catch {
      if (mountedRef.current && taskIdRef.current === forTask) {
        await loadGoals(true); // 删除失败：重新拉取还原
      }
    } finally {
      mutSet.delete(mutToken);
    }
  };

  const loadConstraints = React.useCallback(
    async (force = false) => {
      if (!force && (constraintsInFlightRef.current || constraintsMutatingRef.current.size > 0)) return;
      const forTask = taskId;
      const seq = ++constraintsSeqRef.current;
      constraintsInFlightRef.current = true;
      try {
        const resp = await api.taskConstraints(forTask);
        if (!mountedRef.current || taskIdRef.current !== forTask || constraintsSeqRef.current !== seq) return;
        setConstraints(resp.constraints);
      } catch {
        // 忽略：瞬时错误，下次轮询重试
      } finally {
        if (constraintsSeqRef.current === seq) constraintsInFlightRef.current = false;
      }
    },
    [taskId],
  );

  const addConstraint = async () => {
    if (conBusy || conBusyRef.current) return;
    const text = conText.trim();
    if (!text) return;
    const forTask = taskId;
    const mutSet = constraintsMutatingRef.current;
    const mutToken = Symbol();
    conBusyRef.current = true;
    setConBusy(true);
    setConErr("");
    mutSet.add(mutToken);
    constraintsSeqRef.current += 1;
    constraintsInFlightRef.current = false;
    try {
      await api.addConstraint(forTask, text, conKind);
      if (!mountedRef.current || taskIdRef.current !== forTask) return;
      setConText("");
      await loadConstraints(true);
    } catch (e) {
      if (!mountedRef.current || taskIdRef.current !== forTask) return;
      setConErr(e instanceof Error ? e.message : "添加失败");
    } finally {
      mutSet.delete(mutToken);
      if (mountedRef.current && taskIdRef.current === forTask) {
        conBusyRef.current = false;
        setConBusy(false);
      }
    }
  };

  const startEditConstraint = (c: TaskConstraint) => {
    setEditingConId(c.id);
    setEditConText(c.text);
    setEditConKind(c.kind);
  };

  const cancelEditConstraint = () => {
    setEditingConId(null);
    setEditConText("");
    setEditConKind("deny");
  };

  const saveEditConstraint = async (c: TaskConstraint) => {
    if (conBusy || conBusyRef.current) return;
    const text = editConText.trim();
    if (!text) return;
    const forTask = taskId;
    const mutSet = constraintsMutatingRef.current;
    const mutToken = Symbol();
    conBusyRef.current = true;
    setConBusy(true);
    setConErr("");
    mutSet.add(mutToken);
    constraintsSeqRef.current += 1;
    constraintsInFlightRef.current = false;
    try {
      await api.updateConstraint(forTask, c.id, text, editConKind);
      if (!mountedRef.current || taskIdRef.current !== forTask) return;
      cancelEditConstraint();
      await loadConstraints(true);
    } catch (e) {
      if (!mountedRef.current || taskIdRef.current !== forTask) return;
      setConErr(e instanceof Error ? e.message : "保存失败");
    } finally {
      mutSet.delete(mutToken);
      if (mountedRef.current && taskIdRef.current === forTask) {
        conBusyRef.current = false;
        setConBusy(false);
      }
    }
  };

  const removeConstraint = async (c: TaskConstraint) => {
    const forTask = taskId;
    const mutSet = constraintsMutatingRef.current;
    const mutToken = Symbol();
    mutSet.add(mutToken);
    constraintsSeqRef.current += 1;
    constraintsInFlightRef.current = false;
    setConstraints((prev) => prev.filter((x) => x.id !== c.id));
    try {
      await api.deleteConstraint(forTask, c.id);
      if (taskIdRef.current === forTask) {
        constraintsSeqRef.current += 1;
        constraintsInFlightRef.current = false;
      }
    } catch {
      if (mountedRef.current && taskIdRef.current === forTask) {
        await loadConstraints(true); // 删除失败：重新拉取还原
      }
    } finally {
      mutSet.delete(mutToken);
    }
  };

  const addScope = async () => {
    if (scopeBusy || scopeBusyRef.current) return;
    const value = scopeValueInput.trim();
    if (!value) return;
    const forTask = taskId;
    const mutSet = scopeMutatingRef.current;
    const mutToken = Symbol();
    scopeBusyRef.current = true;
    setScopeBusy(true);
    setScopeErr("");
    mutSet.add(mutToken);
    scopeSeqRef.current += 1;
    scopeInFlightRef.current = false;
    try {
      await api.addTaskScope(forTask, scopeKind, value);
      if (!mountedRef.current || taskIdRef.current !== forTask) return;
      setScopeValueInput("");
      await loadScope(true);
    } catch (e) {
      if (!mountedRef.current || taskIdRef.current !== forTask) return;
      setScopeErr(e instanceof Error ? e.message : "添加失败");
    } finally {
      mutSet.delete(mutToken);
      if (mountedRef.current && taskIdRef.current === forTask) {
        scopeBusyRef.current = false;
        setScopeBusy(false);
      }
    }
  };

  const removeScope = async (row: TaskScopeRow) => {
    const forTask = taskId;
    const mutSet = scopeMutatingRef.current;
    const mutToken = Symbol();
    mutSet.add(mutToken);
    scopeSeqRef.current += 1;
    scopeInFlightRef.current = false;
    setScope((prev) => prev.filter((s) => s.id !== row.id));
    try {
      await api.deleteTaskScope(forTask, row.id);
      if (taskIdRef.current === forTask) {
        scopeSeqRef.current += 1;
        scopeInFlightRef.current = false;
      }
    } catch {
      if (mountedRef.current && taskIdRef.current === forTask) {
        await loadScope(true); // 删除失败：重新拉取还原
      }
    } finally {
      mutSet.delete(mutToken);
    }
  };

  const markRerun = (key: string, on: boolean) => {
    if (on) rerunningRef.current.add(key);
    else rerunningRef.current.delete(key);
    setRerunning(new Set(rerunningRef.current));
  };

  // 重跑单条：置回 open（乐观更新本地 state，3s 轮询兜底），worker 会重新认领、从头再跑。
  const rerunOne = async (id: string) => {
    if (rerunningRef.current.has(id) || rerunningRef.current.has("__all__")) return;
    const forTask = taskId;
    markRerun(id, true);
    mainSeqRef.current += 1;
    try {
      await api.rerunIntent(forTask, id);
      if (!mountedRef.current || taskIdRef.current !== forTask) return;
      mainSeqRef.current += 1;
      setIntents((prev) => prev.map((i) => (i.id === id ? { ...i, state: "open" } : i)));
    } catch {
      // 失败忽略：下次轮询仍显示 blocked，用户可再点
    } finally {
      if (mountedRef.current && taskIdRef.current === forTask) {
        markRerun(id, false);
      }
    }
  };

  // 批量重跑本任务全部 blocked。
  const rerunAll = async () => {
    if (rerunningRef.current.has("__all__")) return;
    const forTask = taskId;
    markRerun("__all__", true);
    mainSeqRef.current += 1;
    try {
      await api.rerunBlocked(forTask);
      if (!mountedRef.current || taskIdRef.current !== forTask) return;
      mainSeqRef.current += 1;
      setIntents((prev) => prev.map((i) => (i.state === "blocked" ? { ...i, state: "open" } : i)));
    } catch {
      // ignore
    } finally {
      if (mountedRef.current && taskIdRef.current === forTask) {
        markRerun("__all__", false);
      }
    }
  };

  // 切换 taskId 时重置全部状态与锁（独立于 mode 派生，避免未传 mode prop 时重设 task 造成循环）。
  React.useEffect(() => {
    taskIdRef.current = taskId;
    goalBusyRef.current = false;
    conBusyRef.current = false;
    scopeBusyRef.current = false;
    scopeMutatingRef.current = new Set();
    goalsMutatingRef.current = new Set();
    constraintsMutatingRef.current = new Set();
    rerunningRef.current = new Set();
    setTask(null);
    setStats(null);
    setIntents([]);
    setFindings([]);
    setDeliverables([]);
    setCoverage(null);
    setModelTokens([]);
    setScope([]);
    setGoals([]);
    setConstraints([]);
    setGoalBusy(false);
    setConBusy(false);
    setScopeBusy(false);
    setGoalErr("");
    setConErr("");
    setScopeErr("");
    setEditingGoalId(null);
    setEditingConId(null);
    setRerunning(new Set());
  }, [taskId]);

  React.useEffect(() => {
    let cancelled = false;
    let loading = false;
    taskIdRef.current = taskId;
    if (isGeneral) {
      setFindings([]);
      setCoverage(null);
      setScope([]);
    } else {
      setDeliverables([]);
    }

    const loadCoverage = (force = false) => {
      if (!force && coverageInFlightRef.current) return;
      const forTask = taskId;
      const seq = ++coverageSeqRef.current;
      coverageInFlightRef.current = true;
      api
        .taskCoverage(forTask)
        .then((c) => {
          if (!cancelled && mountedRef.current && taskIdRef.current === forTask && coverageSeqRef.current === seq) {
            setCoverage(c);
          }
        })
        .catch(() => {
          // A transient coverage failure is retried by the next poll.
        })
        .finally(() => {
          if (coverageSeqRef.current === seq) coverageInFlightRef.current = false;
        });
    };

    const load = async () => {
      if (loading) return;
      loading = true;
      const forTask = taskId;
      const seq = ++mainSeqRef.current;
      try {
        if (isGeneral) {
          const [taskResp, statsResp, intentsResp] = await Promise.all([
            api.task(forTask),
            api.stats(forTask),
            api.intents(forTask),
          ]);
          if (cancelled || !mountedRef.current || taskIdRef.current !== forTask || mainSeqRef.current !== seq) return;
          const activeTask = statsResp.active_task;
          setTask(
            activeTask
              ? {
                  ...taskResp,
                  in_flight: activeTask.in_flight,
                  goals_total: activeTask.goals_total,
                  goals_met: activeTask.goals_met,
                  engine_mode: statsResp.engine_mode ?? activeTask.engine_mode,
                  paused: activeTask.paused,
                }
              : taskResp,
          );
          setStats(statsResp);
          setIntents(intentsResp);
        } else {
          const [taskResp, statsResp, intentsResp, findingsResp] = await Promise.all([
            api.task(forTask),
            api.stats(forTask),
            api.intents(forTask),
            api.findings(forTask),
          ]);
          if (cancelled || !mountedRef.current || taskIdRef.current !== forTask || mainSeqRef.current !== seq) return;
          const activeTask = statsResp.active_task;
          setTask(
            activeTask
              ? {
                  ...taskResp,
                  in_flight: activeTask.in_flight,
                  goals_total: activeTask.goals_total,
                  goals_met: activeTask.goals_met,
                  engine_mode: statsResp.engine_mode ?? activeTask.engine_mode,
                  paused: activeTask.paused,
                }
              : taskResp,
          );
          setStats(statsResp);
          setIntents(intentsResp);
          setFindings(findingsResp);
          // coverage is independent + may 503 when no asset store — fetch separately so
          // its failure never blocks the others.
          loadCoverage();
        }
      } catch {
        // transient errors are ignored; the next poll will retry
      } finally {
        loading = false;
      }
    };

    void load();
    if (isGeneral) {
      void loadDeliverables(true);
    } else {
      void loadScope(true);
    }
    void loadTokens(true);
    void loadGoals(true);
    void loadConstraints(true);
    // 轮询调度单独抽出来:裸 setInterval 在标签页隐藏后仍每 3s 打接口,
    // 纯属白烧后端。immediate=false 是因为首轮已经由上面几行打过,不重复发一轮。
    const stopPolling = startVisibilityAwareInterval(
      () => {
        void load();
        if (isGeneral) {
          void loadDeliverables();
        } else {
          // 轮询必须一并刷新测试范围:否则 Agent 自动新增/其他端修改的 scope 在页签存活期间
          // 永远不可见(此前漏了 loadScope)。
          void loadScope();
        }
        void loadTokens();
        void loadGoals();
        void loadConstraints();
      },
      3000,
      { immediate: false },
    );
    return () => {
      cancelled = true;
      stopPolling();
      mainSeqRef.current += 1;
      tokensSeqRef.current += 1;
      tokensInFlightRef.current = false;
      scopeSeqRef.current += 1;
      scopeInFlightRef.current = false;
      deliverablesSeqRef.current += 1;
      deliverablesInFlightRef.current = false;
      goalsSeqRef.current += 1;
      goalsInFlightRef.current = false;
      constraintsSeqRef.current += 1;
      constraintsInFlightRef.current = false;
      coverageSeqRef.current += 1;
      coverageInFlightRef.current = false;
    };
  }, [taskId, isGeneral, loadScope, loadDeliverables, loadTokens, loadGoals, loadConstraints]);

  const running = intents.filter((i) => i.state === "running");
  const open = intents.filter((i) => i.state === "open");
  const blocked = intents.filter((i) => i.state === "blocked");
  const taskFindings = findings.filter((f) => f.task_id === taskId);
  const goalsPct = effectiveTask?.goals_total
    ? Math.round(((effectiveTask.goals_met ?? 0) / effectiveTask.goals_total) * 100)
    : 0;
  const deliverableStatusCounts = React.useMemo(() => {
    const counts: Record<DeliverableStatus, number> = {
      draft: 0,
      final: 0,
      verified: 0,
      archived: 0,
    };
    for (const d of deliverables) {
      if (d.status in counts) counts[d.status] += 1;
    }
    return counts;
  }, [deliverables]);
  const deliverableKindCounts = React.useMemo(() => {
    const counts: Partial<Record<DeliverableKind, number>> = {};
    for (const d of deliverables) {
      counts[d.kind] = (counts[d.kind] ?? 0) + 1;
    }
    return counts;
  }, [deliverables]);
  // token 合计（跨全部模型），用于卡片头部总览。
  const tokenTotals = modelTokens.reduce(
    (acc, m) => {
      acc.input += m.input_tokens;
      acc.output += m.output_tokens;
      acc.cacheRead += m.cache_read_tokens;
      acc.cacheWrite += m.cache_write_tokens;
      acc.calls += m.calls;
      return acc;
    },
    { input: 0, output: 0, cacheRead: 0, cacheWrite: 0, calls: 0 },
  );

  return (
    <div className="flex flex-col gap-4">
      {/* 原始任务描述与目标(创建时填写的),置顶便于随时回看。 */}
      <Card>
        <CardHeader>
          <CardTitle className="flex items-center gap-2 text-base">
            <TargetIcon className="size-4 text-primary" /> 任务描述与目标
          </CardTitle>
        </CardHeader>
        <CardContent className="grid grid-cols-1 gap-4 sm:grid-cols-2">
          <div className="flex flex-col gap-1.5">
            <div className="text-xs font-medium text-muted-foreground">描述</div>
            <p className="text-sm whitespace-pre-wrap break-words">{effectiveTask?.description?.trim() || "—"}</p>
          </div>
          <div className="flex flex-col gap-1.5">
            <div className="text-xs font-medium text-muted-foreground">目标</div>
            <p className="text-sm whitespace-pre-wrap break-words">{effectiveTask?.goal?.trim() || "—"}</p>
          </div>
        </CardContent>
      </Card>
      {/* 通用模式交付物总览：KPI + 按类型/状态分布 + 最近 5 条交付物 */}
      {isGeneral && (
        <Card>
          <CardHeader className="flex-row items-center justify-between gap-2 space-y-0">
            <CardTitle className="flex items-center gap-2 text-base">
              <PackageCheckIcon className="size-4 text-primary" /> 交付物总览
              <span className="text-muted-foreground text-xs font-normal">（共 {deliverables.length} 项）</span>
            </CardTitle>
            {onNavigateTab && (
              <Button size="sm" variant="ghost" className="h-7 px-2 text-xs" onClick={() => onNavigateTab("deliverables")}>
                查看全部
                <ArrowRightIcon className="size-3.5" />
              </Button>
            )}
          </CardHeader>
          <CardContent className="flex flex-col gap-3">
            {/* 按状态 KPI */}
            <div className="grid grid-cols-2 gap-2.5 sm:grid-cols-4">
              {DELIVERABLE_STATUSES.map((st) => (
                <div key={st} className="flex items-center justify-between rounded-md border px-3 py-2">
                  <Badge variant="outline" className={cn("shrink-0", DELIVERABLE_STATUS_META[st].badgeClass)}>
                    {DELIVERABLE_STATUS_META[st].label}
                  </Badge>
                  <span className="text-lg font-semibold tabular-nums">{deliverableStatusCounts[st]}</span>
                </div>
              ))}
            </div>
            {/* 按类型分布 */}
            {deliverables.length > 0 && (
              <div className="flex flex-wrap items-center gap-1.5 text-xs">
                <span className="text-muted-foreground mr-1">按类型：</span>
                {DELIVERABLE_KINDS.filter((k) => (deliverableKindCounts[k] ?? 0) > 0).map((k) => (
                  <Badge key={k} variant="outline" className={cn("gap-1", DELIVERABLE_KIND_META[k].badgeClass)}>
                    <span>{DELIVERABLE_KIND_META[k].label}</span>
                    <span className="tabular-nums font-semibold">{deliverableKindCounts[k]}</span>
                  </Badge>
                ))}
              </div>
            )}
            {/* 最近 5 条交付物 */}
            {deliverables.length > 0 ? (
              <div className="flex flex-col gap-1.5">
                {deliverables.slice(0, 5).map((d) => {
                  const kMeta = DELIVERABLE_KIND_META[d.kind] ?? DELIVERABLE_KIND_META.artifact;
                  const sMeta = DELIVERABLE_STATUS_META[d.status] ?? DELIVERABLE_STATUS_META.final;
                  return (
                    <div key={d.id} className="flex flex-wrap items-center gap-2 rounded-md border px-2.5 py-1.5 text-sm">
                      <Badge variant="outline" className={cn("shrink-0", kMeta.badgeClass)}>
                        {kMeta.label}
                      </Badge>
                      <Badge variant="outline" className={cn("shrink-0", sMeta.badgeClass)}>
                        {sMeta.label}
                      </Badge>
                      {d.inherited && (
                        <Badge variant="outline" className="shrink-0">
                          继承
                        </Badge>
                      )}
                      <span className="min-w-0 flex-1 truncate font-medium">{d.title}</span>
                      {d.artifact_path && (
                        <code
                          className="inline-flex max-w-56 shrink-0 items-center gap-1 truncate rounded bg-muted px-1.5 py-0.5 font-mono text-xs text-muted-foreground"
                          title={d.artifact_path}
                        >
                          <FileCodeIcon className="size-3 shrink-0" />
                          <span className="truncate">{d.artifact_path}</span>
                        </code>
                      )}
                    </div>
                  );
                })}
              </div>
            ) : (
              <p className="text-muted-foreground text-sm">
                暂无交付物，执行器完成阶段产出或手动登记后会在此汇总显示。
              </p>
            )}
          </CardContent>
        </Card>
      )}
      {/* 目标管理：查看/新增/修改/删除本任务的探索目标。新增与修改会通知规划者并复活任务，
          删除仅通知规划者（不复活）。目标 = 最终可交付/可核验的结果，不是攻击步骤或侦察动作。 */}
      <Card>
        <CardHeader>
          <CardTitle className="flex items-center gap-2 text-base">
            <ListChecksIcon className="size-4 text-primary" /> {isGeneral ? "里程碑目标" : "目标管理"}
            <span className="text-muted-foreground text-xs font-normal">
              {isGeneral
                ? `（最终可验收的里程碑目标，共 ${goals.length} 条；新增/修改会通知规划者并恢复任务）`
                : `（最终可核验的目标，共 ${goals.length} 条；新增/修改会通知规划者并复活任务）`}
            </span>
          </CardTitle>
        </CardHeader>
        <CardContent className="flex flex-col gap-3">
          {/* 新增表单 */}
          <div className="flex flex-wrap items-center gap-2">
            <Input
              className="h-7 min-w-56 flex-1 text-sm"
              placeholder={
                isGeneral
                  ? "新增里程碑目标，如『完成技术方案调研并产出对比报告』"
                  : "新增目标，如『拿到管理员账号的越权访问』"
              }
              value={goalText}
              onChange={(e) => setGoalText(e.target.value)}
              onKeyDown={(e) => {
                if (e.key === "Enter") void addGoal();
              }}
              disabled={goalBusy}
            />
            {!isGeneral && (
              <Input
                className="h-7 w-32 text-sm"
                placeholder="漏洞类(可选)"
                value={goalVuln}
                onChange={(e) => setGoalVuln(e.target.value)}
                onKeyDown={(e) => {
                  if (e.key === "Enter") void addGoal();
                }}
                disabled={goalBusy}
              />
            )}
            <Button size="sm" variant="outline" disabled={goalBusy || !goalText.trim()} onClick={() => void addGoal()}>
              <PlusIcon className="size-3.5" /> 添加
            </Button>
            {goalErr && <span className="text-xs text-red-500">{goalErr}</span>}
          </div>
          {/* 目标列表 */}
          {goals.length > 0 ? (
            <div className="flex flex-col gap-1.5">
              {goals.map((g) =>
                editingGoalId === g.id ? (
                  <div key={g.id} className="flex flex-wrap items-center gap-2 rounded-md border px-2.5 py-1.5">
                    <Input
                      className="h-7 min-w-56 flex-1 text-sm"
                      value={editText}
                      onChange={(e) => setEditText(e.target.value)}
                      onKeyDown={(e) => {
                        if (e.key === "Enter") void saveEditGoal(g);
                        if (e.key === "Escape") cancelEditGoal();
                      }}
                      disabled={goalBusy}
                      autoFocus
                    />
                    {!isGeneral && (
                      <Input
                        className="h-7 w-32 text-sm"
                        placeholder="漏洞类(可选)"
                        value={editVuln}
                        onChange={(e) => setEditVuln(e.target.value)}
                        onKeyDown={(e) => {
                          if (e.key === "Enter") void saveEditGoal(g);
                          if (e.key === "Escape") cancelEditGoal();
                        }}
                        disabled={goalBusy}
                      />
                    )}
                    <Button
                      size="sm"
                      variant="ghost"
                      className="h-6 shrink-0 px-1.5"
                      disabled={goalBusy || !editText.trim()}
                      onClick={() => void saveEditGoal(g)}
                    >
                      <CheckIcon className="size-3.5 text-emerald-500" />
                    </Button>
                    <Button
                      size="sm"
                      variant="ghost"
                      className="h-6 shrink-0 px-1.5"
                      disabled={goalBusy}
                      onClick={cancelEditGoal}
                    >
                      <XIcon className="size-3.5" />
                    </Button>
                  </div>
                ) : (
                  <div key={g.id} className="flex items-center gap-2 rounded-md border px-2.5 py-1.5 text-sm">
                    <StatusBadge domain="goal" value={g.state} />
                    <span className="min-w-0 flex-1 break-words">{g.text}</span>
                    {!isGeneral && g.vulnclass && (
                      <span className="bg-muted text-muted-foreground shrink-0 rounded px-1.5 py-0.5 text-xs">
                        {g.vulnclass}
                      </span>
                    )}
                    <Button
                      size="sm"
                      variant="ghost"
                      className="h-6 shrink-0 px-1.5"
                      disabled={goalBusy}
                      onClick={() => startEditGoal(g)}
                    >
                      <PencilIcon className="size-3.5" />
                    </Button>
                    <Button
                      size="sm"
                      variant="ghost"
                      className="h-6 shrink-0 px-1.5"
                      disabled={goalBusy}
                      onClick={() => void removeGoal(g)}
                    >
                      <Trash2Icon className="size-3.5 text-red-500" />
                    </Button>
                  </div>
                ),
              )}
            </div>
          ) : (
            <p className="text-muted-foreground text-sm">
              {isGeneral
                ? "暂无里程碑目标，添加后规划者会据此拆解工作流并验收达成。"
                : "暂无目标，添加后规划者会据此派发探索意图并判定达成。"}
            </p>
          )}
        </CardContent>
      </Card>
      {/* 操作约束管理：allow=允许 / deny=禁止。约束会在下一轮规划时注入 planner/worker 的系统
          提示以框定探索边界（注入范围可在 系统设置 里按 planner/worker 开关）。改动不即时打断，
          下一轮规划自然读到。 */}
      <Card>
        <CardHeader>
          <CardTitle className="flex items-center gap-2 text-base">
            <ShieldAlertIcon className="size-4 text-amber-500" /> {isGeneral ? "工作约束" : "操作约束"}
            <span className="text-muted-foreground text-xs font-normal">
              {isGeneral
                ? `（框定规划与执行边界，共 ${constraints.length} 条；改动下一轮规划生效）`
                : `（框定 planner/worker 的探索边界，共 ${constraints.length} 条；改动下一轮规划生效）`}
            </span>
          </CardTitle>
        </CardHeader>
        <CardContent className="flex flex-col gap-3">
          {/* 新增表单 */}
          <div className="flex flex-wrap items-center gap-2">
            <NativeSelect
              size="sm"
              value={conKind}
              onChange={(e) => setConKind(e.target.value as TaskConstraint["kind"])}
            >
              <NativeSelectOption value="deny">禁止</NativeSelectOption>
              <NativeSelectOption value="allow">允许</NativeSelectOption>
            </NativeSelect>
            <Input
              className="h-7 min-w-56 flex-1 text-sm"
              placeholder={
                isGeneral
                  ? "一条工作约束，如『仅修改 src/ 目录代码，不改动生产配置』"
                  : "一条操作约束，如『仅测当前端口，不扫其他端口』"
              }
              value={conText}
              onChange={(e) => setConText(e.target.value)}
              onKeyDown={(e) => {
                if (e.key === "Enter") void addConstraint();
              }}
              disabled={conBusy}
            />
            <Button
              size="sm"
              variant="outline"
              disabled={conBusy || !conText.trim()}
              onClick={() => void addConstraint()}
            >
              <PlusIcon className="size-3.5" /> 添加
            </Button>
            {conErr && <span className="text-xs text-red-500">{conErr}</span>}
          </div>
          {/* 约束列表 */}
          {constraints.length > 0 ? (
            <div className="flex flex-col gap-1.5">
              {constraints.map((c) =>
                editingConId === c.id ? (
                  <div key={c.id} className="flex flex-wrap items-center gap-2 rounded-md border px-2.5 py-1.5">
                    <NativeSelect
                      size="sm"
                      value={editConKind}
                      onChange={(e) => setEditConKind(e.target.value as TaskConstraint["kind"])}
                    >
                      <NativeSelectOption value="deny">禁止</NativeSelectOption>
                      <NativeSelectOption value="allow">允许</NativeSelectOption>
                    </NativeSelect>
                    <Input
                      className="h-7 min-w-56 flex-1 text-sm"
                      value={editConText}
                      onChange={(e) => setEditConText(e.target.value)}
                      onKeyDown={(e) => {
                        if (e.key === "Enter") void saveEditConstraint(c);
                        if (e.key === "Escape") cancelEditConstraint();
                      }}
                      disabled={conBusy}
                      autoFocus
                    />
                    <Button
                      size="sm"
                      variant="ghost"
                      className="h-6 shrink-0 px-1.5"
                      disabled={conBusy || !editConText.trim()}
                      onClick={() => void saveEditConstraint(c)}
                    >
                      <CheckIcon className="size-3.5 text-emerald-500" />
                    </Button>
                    <Button
                      size="sm"
                      variant="ghost"
                      className="h-6 shrink-0 px-1.5"
                      disabled={conBusy}
                      onClick={cancelEditConstraint}
                    >
                      <XIcon className="size-3.5" />
                    </Button>
                  </div>
                ) : (
                  <div key={c.id} className="flex items-center gap-2 rounded-md border px-2.5 py-1.5 text-sm">
                    <span
                      className={`shrink-0 rounded px-1.5 py-0.5 text-xs ${
                        c.kind === "allow"
                          ? "bg-emerald-500/15 text-emerald-600 dark:text-emerald-400"
                          : "bg-red-500/15 text-red-600 dark:text-red-400"
                      }`}
                    >
                      {c.kind === "allow" ? "允许" : "禁止"}
                    </span>
                    <span className="min-w-0 flex-1 break-words">{c.text}</span>
                    <Button
                      size="sm"
                      variant="ghost"
                      className="h-6 shrink-0 px-1.5"
                      disabled={conBusy}
                      onClick={() => startEditConstraint(c)}
                    >
                      <PencilIcon className="size-3.5" />
                    </Button>
                    <Button
                      size="sm"
                      variant="ghost"
                      className="h-6 shrink-0 px-1.5"
                      disabled={conBusy}
                      onClick={() => void removeConstraint(c)}
                    >
                      <Trash2Icon className="size-3.5 text-red-500" />
                    </Button>
                  </div>
                ),
              )}
            </div>
          ) : (
            <p className="text-muted-foreground text-sm">
              {isGeneral
                ? "暂无工作约束。建任务时会自动从描述/目标抽取；也可在此手动增删改，用来框定「允许/禁止做哪些操作」。"
                : "暂无操作约束。建任务时会自动从描述/目标抽取；也可在此手动增删改，用来框定「允许/禁止做哪些操作」。"}
            </p>
          )}
        </CardContent>
      </Card>
      {!isGeneral && <TaskInterceptRulesCard taskId={taskId} />}
      {!isGeneral && coverage && coverage.enabled && coverage.scope_rows > 0 && (
        <Card>
          <CardHeader>
            <CardTitle className="flex items-center gap-2 text-base">
              <TargetIcon className="size-4 text-emerald-500" /> 资产测试覆盖度
              <span className="text-muted-foreground text-xs font-normal">（粗估，仅供参考）</span>
            </CardTitle>
          </CardHeader>
          <CardContent className="flex flex-col gap-3">
            <div className="flex items-baseline gap-3">
              <span className="text-2xl font-semibold tabular-nums">
                {coverage.pct != null ? Math.round(coverage.pct * 100) + "%" : "—"}
              </span>
              <span className="text-muted-foreground text-sm">
                已测 {coverage.tested} / 范围内 {coverage.denominator}
              </span>
            </div>
            {coverage.pct != null && <Progress value={Math.round(coverage.pct * 100)} />}
            {(coverage.by_type ?? []).length > 0 && (
              <div className="flex flex-wrap gap-1.5 text-xs">
                {(coverage.by_type ?? []).map((b) => (
                  <span key={b.type} className="bg-muted rounded px-1.5 py-0.5">
                    <span className="text-muted-foreground">{b.type}</span>{" "}
                    <span className="tabular-nums font-medium">
                      {b.tested}/{b.total}
                    </span>
                  </span>
                ))}
              </div>
            )}
          </CardContent>
        </Card>
      )}
      {/* LLM Token 用量：按模型分组，数据来自 llm_records（需开启 LLM 录制）。 */}
      <Card>
        <CardHeader>
          <CardTitle className="flex items-center gap-2 text-base">
            <CoinsIcon className="size-4 text-amber-500" /> LLM Token 用量
            <span className="text-muted-foreground text-xs font-normal">
              （按模型统计{tokenTotals.calls > 0 ? `，共 ${tokenTotals.calls} 次调用` : ""}）
            </span>
          </CardTitle>
        </CardHeader>
        <CardContent className="flex flex-col gap-3">
          {modelTokens.length > 0 ? (
            <>
              {/* 合计总览 */}
              <div className="flex flex-wrap items-baseline gap-x-4 gap-y-1 text-sm">
                <span className="tabular-nums">
                  <span className="text-muted-foreground">输入 </span>
                  <span className="font-semibold">{fmtTokens(tokenTotals.input)}</span>
                </span>
                <span className="tabular-nums">
                  <span className="text-muted-foreground">输出 </span>
                  <span className="font-semibold">{fmtTokens(tokenTotals.output)}</span>
                </span>
                <span className="tabular-nums">
                  <span className="text-muted-foreground">缓存读 </span>
                  <span className="font-semibold">{fmtTokens(tokenTotals.cacheRead)}</span>
                </span>
                <span className="tabular-nums">
                  <span className="text-muted-foreground">缓存命中率 </span>
                  <span className="font-semibold text-emerald-500">
                    {cacheHitRate(tokenTotals.cacheRead, tokenTotals.input)}
                  </span>
                </span>
              </div>
              {/* 按模型明细表 */}
              <div className="overflow-x-auto">
                <table className="w-full text-sm">
                  <thead>
                    <tr className="text-muted-foreground border-b text-left text-xs">
                      <th className="py-1.5 pr-3 font-medium">模型</th>
                      <th className="py-1.5 pr-3 text-right font-medium">调用</th>
                      <th className="py-1.5 pr-3 text-right font-medium">输入</th>
                      <th className="py-1.5 pr-3 text-right font-medium">输出</th>
                      <th className="py-1.5 pr-3 text-right font-medium">缓存读</th>
                      <th className="py-1.5 text-right font-medium">命中率</th>
                    </tr>
                  </thead>
                  <tbody>
                    {modelTokens.map((m) => (
                      <tr key={m.model} className="border-b last:border-0">
                        <td className="max-w-[16rem] truncate py-1.5 pr-3 font-mono text-xs" title={m.model}>
                          {m.model}
                        </td>
                        <td className="py-1.5 pr-3 text-right tabular-nums">{m.calls}</td>
                        <td className="py-1.5 pr-3 text-right tabular-nums">{fmtTokens(m.input_tokens)}</td>
                        <td className="py-1.5 pr-3 text-right tabular-nums">{fmtTokens(m.output_tokens)}</td>
                        <td className="py-1.5 pr-3 text-right tabular-nums">{fmtTokens(m.cache_read_tokens)}</td>
                        <td className="py-1.5 text-right tabular-nums text-emerald-500">
                          {cacheHitRate(m.cache_read_tokens, m.input_tokens)}
                        </td>
                      </tr>
                    ))}
                  </tbody>
                </table>
              </div>
              {workerTokens.length > 0 && (
                <div className="flex flex-wrap items-center gap-1.5 border-t pt-2 text-xs">
                  <span className="text-muted-foreground mr-1">按通道命中率</span>
                  {workerTokens.map((w) => (
                    <Tooltip key={w.worker}>
                      <TooltipTrigger asChild>
                        <span className="inline-flex cursor-help items-center gap-1 rounded-md border bg-muted/30 px-2 py-0.5 font-mono tabular-nums">
                          <span className="text-muted-foreground">{w.worker}</span>
                          <span className={cn("font-semibold", laneHitTone(w.cache_read_tokens, w.input_tokens))}>
                            {cacheHitRate(w.cache_read_tokens, w.input_tokens)}
                          </span>
                        </span>
                      </TooltipTrigger>
                      <TooltipContent side="top" className="block text-[11px] tabular-nums">
                        <div className="font-mono font-semibold">{w.worker}</div>
                        <div className="mt-0.5 opacity-85">
                          调用 {w.calls} · 输入 {fmtTokens(w.input_tokens)} · 缓存读 {fmtTokens(w.cache_read_tokens)} ·
                          输出 {fmtTokens(w.output_tokens)}
                        </div>
                      </TooltipContent>
                    </Tooltip>
                  ))}
                </div>
              )}
            </>
          ) : (
            <p className="text-muted-foreground text-sm">暂无 LLM 用量（任务尚未产生调用，或记录仍在写入）。</p>
          )}
        </CardContent>
      </Card>
      {/* 测试范围：覆盖度分母 + 授权边界，可手动增删（仅安全模式）。 */}
      {!isGeneral && (
        <Card>
          <CardHeader>
            <CardTitle className="flex items-center gap-2 text-base">
              <ShieldCheckIcon className="size-4 text-emerald-500" /> 测试范围
              <span className="text-muted-foreground text-xs font-normal">
                （覆盖度分母 + 授权边界，共 {scope.length} 条）
              </span>
            </CardTitle>
          </CardHeader>
          <CardContent className="flex flex-col gap-3">
            {/* 新增表单 */}
            <div className="flex flex-wrap items-center gap-2">
              <NativeSelect
                size="sm"
                value={scopeKind}
                onChange={(e) => setScopeKind(e.target.value as TaskScopeRow["kind"])}
              >
                <NativeSelectOption value="root_domain">根域名</NativeSelectOption>
                <NativeSelectOption value="subdomain">子域名</NativeSelectOption>
                <NativeSelectOption value="ip">IP</NativeSelectOption>
                <NativeSelectOption value="cidr">网段</NativeSelectOption>
                <NativeSelectOption value="icp">ICP</NativeSelectOption>
                <NativeSelectOption value="keyword">关键词</NativeSelectOption>
                <NativeSelectOption value="company">公司</NativeSelectOption>
              </NativeSelect>
              <Input
                className="h-7 w-56 text-sm"
                placeholder={
                  scopeKind === "company"
                    ? "公司名或 id"
                    : scopeKind === "ip" || scopeKind === "cidr"
                      ? "如 10.0.0.1 或 10.0.0.0/24"
                      : scopeKind === "icp"
                        ? "如 京ICP备12345678号-1"
                        : scopeKind === "keyword"
                          ? "如 企业名称关键词"
                          : "如 example.com"
                }
                value={scopeValueInput}
                onChange={(e) => setScopeValueInput(e.target.value)}
                onKeyDown={(e) => {
                  if (e.key === "Enter") void addScope();
                }}
                disabled={scopeBusy}
              />
              <Button
                size="sm"
                variant="outline"
                disabled={scopeBusy || !scopeValueInput.trim()}
                onClick={() => void addScope()}
              >
                <PlusIcon className="size-3.5" /> 添加
              </Button>
              {scopeErr && <span className="text-xs text-red-500">{scopeErr}</span>}
            </div>
            {/* 范围列表 */}
            {scope.length > 0 ? (
              <div className="flex flex-col gap-1.5">
                {scope.map((row) => (
                  <div key={row.id} className="flex items-center gap-2 rounded-md border px-2.5 py-1.5 text-sm">
                    <span className="bg-muted text-muted-foreground shrink-0 rounded px-1.5 py-0.5 text-xs">
                      {SCOPE_KIND_LABELS[row.kind]}
                    </span>
                    <span className="min-w-0 flex-1 truncate font-mono text-xs">{scopeValue(row)}</span>
                    <span className="text-muted-foreground shrink-0 text-xs">{SCOPE_SOURCE_LABELS[row.source]}</span>
                    {row.task_id.toString() === taskId ? (
                      <Button
                        size="sm"
                        variant="ghost"
                        className="h-6 shrink-0 px-1.5"
                        onClick={() => void removeScope(row)}
                      >
                        <Trash2Icon className="size-3.5 text-red-500" />
                      </Button>
                    ) : (
                      <span className="text-muted-foreground shrink-0 text-xs">继承</span>
                    )}
                  </div>
                ))}
              </div>
            ) : (
              <p className="text-muted-foreground text-sm">暂无测试范围，添加后可作为资产覆盖度的分母。</p>
            )}
          </CardContent>
        </Card>
      )}
      {/* Heartbeat */}
      <Card>
        <CardHeader>
          <CardTitle className="flex items-center gap-2 text-base">
            <ActivityIcon className="size-4 text-blue-500" /> 心跳
          </CardTitle>
        </CardHeader>
        <CardContent className="grid grid-cols-2 gap-4 sm:grid-cols-4">
          <div>
            <div className="text-xs text-muted-foreground">引擎态</div>
            <StatusBadge
              domain="engine"
              value={stats?.engine_mode ?? effectiveTask?.engine_mode ?? "idle"}
              dot
              className="mt-1"
            />
          </div>
          <div>
            <div className="text-xs text-muted-foreground">{isGeneral ? "活跃执行器" : "运行中 Worker"}</div>
            <div className="mt-1 text-lg font-semibold tabular-nums">{running.length}</div>
          </div>
          <div>
            <div className="text-xs text-muted-foreground">最近活动</div>
            <div className="mt-1 inline-flex items-center gap-1 text-sm">
              <ClockIcon className="size-3.5" />
              {effectiveTask?.last_activity ? new Date(effectiveTask.last_activity).toLocaleTimeString("zh-CN") : "—"}
            </div>
          </div>
          <div>
            <div className="text-xs text-muted-foreground">
              {isGeneral ? "里程碑" : "目标"} {effectiveTask?.goals_met ?? 0}/{effectiveTask?.goals_total ?? 0}
            </div>
            <Progress value={goalsPct} className="mt-2" />
          </div>
          {effectiveTask?.completed_unix && effectiveTask.completed_unix > 0 ? (
            <div>
              <div className="text-xs text-muted-foreground">完成时间</div>
              <div className="mt-1 inline-flex items-center gap-1 text-sm">
                <ClockIcon className="size-3.5" />
                {new Date(effectiveTask.completed_unix * 1000).toLocaleString("zh-CN")}
              </div>
            </div>
          ) : null}
        </CardContent>
      </Card>

      {/* Work set */}
      {isGeneral ? (
        <div className="grid grid-cols-1 gap-4 lg:grid-cols-2">
          <Card>
            <CardHeader>
              <CardTitle className="flex items-center gap-2 text-sm">
                <TargetIcon className="size-4" /> 活跃执行器
              </CardTitle>
            </CardHeader>
            <CardContent className="flex flex-col gap-2">
              {running.slice(0, 6).map((i) => (
                <div key={i.id} className="flex items-center gap-2 text-sm">
                  <StatusBadge domain="intent" value={i.state} />
                  <span className="min-w-0 flex-1 truncate">{i.payload}</span>
                </div>
              ))}
              {running.length === 0 && <p className="text-sm text-muted-foreground">暂无活跃执行器</p>}
            </CardContent>
          </Card>

          <Card>
            <CardHeader>
              <CardTitle className="flex items-center gap-2 text-sm">
                <ActivityIcon className="size-4 text-blue-500" /> 执行态势
              </CardTitle>
            </CardHeader>
            <CardContent className="grid grid-cols-2 gap-3 text-sm">
              <div>
                <div className="text-2xl font-semibold tabular-nums text-primary">{deliverables.length}</div>
                <div className="text-xs text-muted-foreground">已登记交付物</div>
              </div>
              <div>
                <div className="text-2xl font-semibold tabular-nums text-blue-600">{running.length}</div>
                <div className="text-xs text-muted-foreground">活跃执行器</div>
              </div>
              <div>
                <div className="text-2xl font-semibold tabular-nums">{open.length}</div>
                <div className="text-xs text-muted-foreground">待领工作流</div>
              </div>
              <div>
                <div className="text-2xl font-semibold tabular-nums text-red-600">{blocked.length}</div>
                <div className="text-xs text-muted-foreground">阻塞/异常</div>
              </div>
            </CardContent>
          </Card>
        </div>
      ) : (
        <div className="grid grid-cols-1 gap-4 lg:grid-cols-3">
          <Card>
            <CardHeader>
              <CardTitle className="flex items-center gap-2 text-sm">
                <TargetIcon className="size-4" /> 进行中意图
              </CardTitle>
            </CardHeader>
            <CardContent className="flex flex-col gap-2">
              {running.slice(0, 6).map((i) => (
                <div key={i.id} className="flex items-center gap-2 text-sm">
                  <StatusBadge domain="intent" value={i.state} />
                  <span className="min-w-0 flex-1 truncate">{i.payload}</span>
                </div>
              ))}
              {running.length === 0 && <p className="text-sm text-muted-foreground">暂无进行中意图</p>}
            </CardContent>
          </Card>

          <Card>
            <CardHeader>
              <CardTitle className="flex items-center gap-2 text-sm">
                <AlertTriangleIcon className="size-4 text-amber-500" /> 需要关注
              </CardTitle>
            </CardHeader>
            <CardContent className="grid grid-cols-2 gap-3 text-sm">
              <div>
                <div className="text-2xl font-semibold tabular-nums text-red-600">{taskFindings.length}</div>
                <div className="text-xs text-muted-foreground">确认漏洞</div>
              </div>
              <div>
                <div className="text-2xl font-semibold tabular-nums text-blue-600">{running.length}</div>
                <div className="text-xs text-muted-foreground">执行中</div>
              </div>
              <div>
                <div className="text-2xl font-semibold tabular-nums">{open.length}</div>
                <div className="text-xs text-muted-foreground">frontier 待领</div>
              </div>
              <div>
                <div className="text-2xl font-semibold tabular-nums text-red-600">{blocked.length}</div>
                <div className="text-xs text-muted-foreground">被拦意图</div>
              </div>
            </CardContent>
          </Card>

          <Card>
            <CardHeader>
              <CardTitle className="flex items-center gap-2 text-sm">
                <BugIcon className="size-4 text-red-500" /> 最近发现
              </CardTitle>
            </CardHeader>
            <CardContent className="flex flex-col gap-2">
              {taskFindings.slice(0, 6).map((f) => (
                <div key={f.id} className="flex items-center gap-2 text-sm">
                  <StatusBadge domain="severity" value={f.severity} dot />
                  <span className="min-w-0 flex-1 truncate">{f.summary}</span>
                </div>
              ))}
              {taskFindings.length === 0 && <p className="text-sm text-muted-foreground">暂无发现</p>}
            </CardContent>
          </Card>
        </div>
      )}

      {/* Blocked intents — 出错/被拦(如 LLM 网络问题)的意图，可一键重跑：置回 open，
          worker 会重新认领、从头再跑（已写回图谱的数据保留）；任务若已终态/暂停会自动复活。 */}
      {blocked.length > 0 && (
        <Card className="border-red-500/30">
          <CardHeader className="flex-row items-center justify-between gap-2 space-y-0">
            <CardTitle className="flex items-center gap-2 text-sm">
              <AlertTriangleIcon className="size-4 text-red-500" /> {isGeneral ? "阻塞/异常工作流" : "被拦/出错意图"}
              <span className="text-xs font-normal text-muted-foreground">（共 {blocked.length} 条，可重跑）</span>
            </CardTitle>
            <Button size="sm" variant="outline" disabled={rerunning.has("__all__")} onClick={() => void rerunAll()}>
              <RefreshCwIcon className={`size-3.5 ${rerunning.has("__all__") ? "animate-spin" : ""}`} />
              全部重跑
            </Button>
          </CardHeader>
          <CardContent className="flex flex-col gap-2">
            {blocked.slice(0, 20).map((i) => (
              <div key={i.id} className="flex items-center gap-2 text-sm">
                <StatusBadge domain="intent" value={i.state} />
                <span className="min-w-0 flex-1 truncate">{i.payload}</span>
                <Button
                  size="sm"
                  variant="ghost"
                  className="h-7 shrink-0 px-2 text-xs"
                  disabled={rerunning.has(i.id) || rerunning.has("__all__")}
                  onClick={() => void rerunOne(i.id)}
                >
                  <RefreshCwIcon className={`size-3 ${rerunning.has(i.id) ? "animate-spin" : ""}`} />
                  重跑
                </Button>
              </div>
            ))}
            {blocked.length > 20 && (
              <p className="text-xs text-muted-foreground">
                仅显示前 20 条，点「全部重跑」处理剩余 {blocked.length - 20} 条。
              </p>
            )}
          </CardContent>
        </Card>
      )}

      {/* Stat cards */}
      {isGeneral ? (
        <div className="grid grid-cols-2 gap-4 lg:grid-cols-3">
          <StatCard label="交付物总数" value={deliverables.length} icon={PackageCheckIcon} sub="本任务（含继承）" />
          <StatCard label="待领工作流" value={open.length} icon={ListChecksIcon} sub="等待执行器认领" />
          <StatCard label="工作流总数" value={intents.length} icon={TargetIcon} sub="本任务全部工作流" />
        </div>
      ) : (
        <div className="grid grid-cols-2 gap-4 lg:grid-cols-3">
          <StatCard label="待领意图" value={open.length} icon={ShieldCheckIcon} sub="frontier 开放" />
          <StatCard label="确认发现" value={taskFindings.length} icon={BugIcon} sub="本任务" />
          <StatCard label="意图总数" value={intents.length} icon={AlertTriangleIcon} sub="本任务全部意图" />
        </div>
      )}
    </div>
  );
}

const TASK_RULE_KIND_OPTIONS: { value: AssetInterceptKind; label: string; placeholder: string }[] = [
  { value: "exact_domain", label: "域名(全等)", placeholder: "example.gov.cn" },
  { value: "exact_ip", label: "IP(全等)", placeholder: "203.0.113.10" },
  { value: "exact_url", label: "URL(全等)", placeholder: "https://example.com/login" },
  { value: "fuzzy_domain", label: "域名(模糊)", placeholder: ".gov.cn" },
  { value: "fuzzy_ip", label: "IP(模糊)", placeholder: "203.0.113." },
  { value: "fuzzy_url", label: "URL(模糊)", placeholder: "/admin" },
  { value: "cidr", label: "CIDR 网段", placeholder: "192.168.0.0/16" },
];

const TASK_RULE_KIND_LABEL: Record<AssetInterceptKind, string> = Object.fromEntries(
  TASK_RULE_KIND_OPTIONS.map((o) => [o.value, o.label]),
) as Record<AssetInterceptKind, string>;

// TaskInterceptRulesCard 在任务详情总览里管理「任务级资产拦截 / 允许规则」：
// 列表 + 新增 + 行内编辑 + 删除 + 启用开关。规则仅本任务生效，不进全局表。
function TaskInterceptRulesCard({ taskId }: { taskId: string }) {
  const [rules, setRules] = React.useState<AssetInterceptRule[]>([]);
  const [busy, setBusy] = React.useState(false);
  const [err, setErr] = React.useState("");
  const [newAction, setNewAction] = React.useState<"block" | "allow">("block");
  const [newKind, setNewKind] = React.useState<AssetInterceptKind>("fuzzy_domain");
  const [newPattern, setNewPattern] = React.useState("");
  const [newNote, setNewNote] = React.useState("");
  const [editId, setEditId] = React.useState<number | null>(null);
  const [editAction, setEditAction] = React.useState<"block" | "allow">("block");
  const [editKind, setEditKind] = React.useState<AssetInterceptKind>("fuzzy_domain");
  const [editPattern, setEditPattern] = React.useState("");
  const [editNote, setEditNote] = React.useState("");
  const [togglingIds, setTogglingIds] = React.useState<Set<number>>(() => new Set());

  const mountedRef = React.useRef(true);
  const taskIdRef = React.useRef(taskId);
  const rulesSeqRef = React.useRef(0);
  const busyRef = React.useRef(false);
  const togglingIdsRef = React.useRef<Set<number>>(new Set());

  React.useEffect(() => {
    mountedRef.current = true;
    return () => {
      mountedRef.current = false;
    };
  }, []);

  React.useEffect(() => {
    taskIdRef.current = taskId;
  }, [taskId]);

  const load = React.useCallback(async () => {
    const forTask = taskId;
    const seq = ++rulesSeqRef.current;
    try {
      const next = await api.taskInterceptRules(forTask);
      if (!mountedRef.current || taskIdRef.current !== forTask || rulesSeqRef.current !== seq) return;
      setRules(next);
    } catch {
      // 忽略瞬时错误
    }
  }, [taskId]);

  React.useEffect(() => {
    taskIdRef.current = taskId;
    busyRef.current = false;
    togglingIdsRef.current = new Set();
    setRules([]);
    setEditId(null);
    setErr("");
    setBusy(false);
    setTogglingIds(new Set());
    void load();
    return () => {
      rulesSeqRef.current += 1;
    };
  }, [taskId, load]);

  async function add() {
    if (busy || busyRef.current) return;
    if (!newPattern.trim()) return;
    const forTask = taskId;
    busyRef.current = true;
    setBusy(true);
    setErr("");
    rulesSeqRef.current += 1;
    try {
      await api.createTaskInterceptRule(forTask, {
        action: newAction,
        kind: newKind,
        pattern: newPattern.trim(),
        note: newNote.trim(),
        enabled: true,
      });
      if (!mountedRef.current || taskIdRef.current !== forTask) return;
      setNewPattern("");
      setNewNote("");
      await load();
    } catch (e) {
      if (!mountedRef.current || taskIdRef.current !== forTask) return;
      setErr((e as Error).message);
    } finally {
      if (mountedRef.current && taskIdRef.current === forTask) {
        busyRef.current = false;
        setBusy(false);
      }
    }
  }

  function startEdit(r: AssetInterceptRule) {
    setEditId(r.id);
    setEditAction(r.action ?? "block");
    setEditKind(r.kind);
    setEditPattern(r.pattern);
    setEditNote(r.note);
    setErr("");
  }

  async function saveEdit(r: AssetInterceptRule) {
    if (busy || busyRef.current) return;
    if (!editPattern.trim()) return;
    const forTask = taskId;
    busyRef.current = true;
    setBusy(true);
    setErr("");
    rulesSeqRef.current += 1;
    try {
      await api.updateTaskInterceptRule(forTask, r.id, {
        action: editAction,
        kind: editKind,
        pattern: editPattern.trim(),
        note: editNote.trim(),
        enabled: r.enabled,
      });
      if (!mountedRef.current || taskIdRef.current !== forTask) return;
      setEditId(null);
      await load();
    } catch (e) {
      if (!mountedRef.current || taskIdRef.current !== forTask) return;
      setErr((e as Error).message);
    } finally {
      if (mountedRef.current && taskIdRef.current === forTask) {
        busyRef.current = false;
        setBusy(false);
      }
    }
  }

  async function remove(r: AssetInterceptRule) {
    if (busy || busyRef.current || togglingIdsRef.current.has(r.id)) return;
    const forTask = taskId;
    rulesSeqRef.current += 1;
    setRules((prev) => prev.filter((x) => x.id !== r.id));
    try {
      await api.deleteTaskInterceptRule(forTask, r.id);
      if (taskIdRef.current === forTask) {
        rulesSeqRef.current += 1;
      }
    } catch {
      if (mountedRef.current && taskIdRef.current === forTask) {
        await load();
      }
    }
  }

  async function toggle(r: AssetInterceptRule) {
    if (togglingIdsRef.current.has(r.id)) return;
    const forTask = taskId;
    const nextEnabled = !r.enabled;
    togglingIdsRef.current.add(r.id);
    setTogglingIds(new Set(togglingIdsRef.current));
    rulesSeqRef.current += 1;
    setRules((prev) => prev.map((x) => (x.id === r.id ? { ...x, enabled: nextEnabled } : x)));
    try {
      await api.toggleTaskInterceptRule(forTask, r.id, nextEnabled);
      if (taskIdRef.current === forTask) {
        rulesSeqRef.current += 1;
      }
    } catch {
      if (mountedRef.current && taskIdRef.current === forTask) {
        await load();
      }
    } finally {
      if (mountedRef.current && taskIdRef.current === forTask) {
        togglingIdsRef.current.delete(r.id);
        setTogglingIds(new Set(togglingIdsRef.current));
      }
    }
  }

  const placeholder = TASK_RULE_KIND_OPTIONS.find((o) => o.value === newKind)?.placeholder ?? "";

  return (
    <Card>
      <CardHeader>
        <CardTitle className="flex items-center gap-2 text-base">
          <ShieldCheckIcon className="size-4 text-sky-500" /> 任务级资产拦截 / 允许
          <span className="text-muted-foreground text-xs font-normal">
            （仅本任务生效，不进全局；先拦截后允许，共 {rules.length} 条）
          </span>
        </CardTitle>
      </CardHeader>
      <CardContent className="flex flex-col gap-3">
        {/* 新增表单 */}
        <div className="flex flex-wrap items-center gap-2">
          <NativeSelect size="sm" value={newAction} onChange={(e) => setNewAction(e.target.value as "block" | "allow")}>
            <NativeSelectOption value="block">拦截</NativeSelectOption>
            <NativeSelectOption value="allow">允许</NativeSelectOption>
          </NativeSelect>
          <NativeSelect size="sm" value={newKind} onChange={(e) => setNewKind(e.target.value as AssetInterceptKind)}>
            {TASK_RULE_KIND_OPTIONS.map((o) => (
              <NativeSelectOption key={o.value} value={o.value}>
                {o.label}
              </NativeSelectOption>
            ))}
          </NativeSelect>
          <Input
            className="h-7 min-w-56 flex-1 text-sm"
            placeholder={placeholder}
            value={newPattern}
            onChange={(e) => setNewPattern(e.target.value)}
            onKeyDown={(e) => {
              if (e.key === "Enter") void add();
            }}
            disabled={busy}
          />
          <Input
            className="h-7 w-36 text-sm"
            placeholder="备注(可选)"
            value={newNote}
            onChange={(e) => setNewNote(e.target.value)}
            disabled={busy}
          />
          <Button size="sm" variant="outline" disabled={busy || !newPattern.trim()} onClick={() => void add()}>
            <PlusIcon className="size-3.5" /> 添加
          </Button>
          {err && <span className="text-xs text-red-500">{err}</span>}
        </div>
        {/* 规则列表 */}
        {rules.length > 0 ? (
          <div className="flex flex-col gap-1.5">
            {rules.map((r) =>
              editId === r.id ? (
                <div key={r.id} className="flex flex-wrap items-center gap-2 rounded-md border px-2.5 py-1.5">
                  <NativeSelect
                    size="sm"
                    value={editAction}
                    onChange={(e) => setEditAction(e.target.value as "block" | "allow")}
                  >
                    <NativeSelectOption value="block">拦截</NativeSelectOption>
                    <NativeSelectOption value="allow">允许</NativeSelectOption>
                  </NativeSelect>
                  <NativeSelect
                    size="sm"
                    value={editKind}
                    onChange={(e) => setEditKind(e.target.value as AssetInterceptKind)}
                  >
                    {TASK_RULE_KIND_OPTIONS.map((o) => (
                      <NativeSelectOption key={o.value} value={o.value}>
                        {o.label}
                      </NativeSelectOption>
                    ))}
                  </NativeSelect>
                  <Input
                    className="h-7 min-w-56 flex-1 text-sm"
                    value={editPattern}
                    onChange={(e) => setEditPattern(e.target.value)}
                    onKeyDown={(e) => {
                      if (e.key === "Enter") void saveEdit(r);
                      if (e.key === "Escape") setEditId(null);
                    }}
                    disabled={busy}
                    autoFocus
                  />
                  <Input
                    className="h-7 w-36 text-sm"
                    placeholder="备注(可选)"
                    value={editNote}
                    onChange={(e) => setEditNote(e.target.value)}
                    disabled={busy}
                  />
                  <Button
                    size="sm"
                    variant="ghost"
                    className="h-6 shrink-0 px-1.5"
                    disabled={busy || !editPattern.trim()}
                    onClick={() => void saveEdit(r)}
                  >
                    <CheckIcon className="size-3.5 text-emerald-500" />
                  </Button>
                  <Button
                    size="sm"
                    variant="ghost"
                    className="h-6 shrink-0 px-1.5"
                    disabled={busy}
                    onClick={() => setEditId(null)}
                  >
                    <XIcon className="size-3.5" />
                  </Button>
                </div>
              ) : (
                <div key={r.id} className="flex items-center gap-2 rounded-md border px-2.5 py-1.5 text-sm">
                  <span
                    className={`shrink-0 rounded px-1.5 py-0.5 text-xs ${
                      r.action === "allow"
                        ? "bg-emerald-500/15 text-emerald-600 dark:text-emerald-400"
                        : "bg-red-500/15 text-red-600 dark:text-red-400"
                    }`}
                  >
                    {r.action === "allow" ? "允许" : "拦截"}
                  </span>
                  <span className="text-muted-foreground shrink-0 text-xs">{TASK_RULE_KIND_LABEL[r.kind]}</span>
                  <code className="bg-muted min-w-0 flex-1 truncate rounded px-1.5 py-0.5 text-xs">{r.pattern}</code>
                  {r.note && (
                    <span className="text-muted-foreground max-w-[120px] shrink-0 truncate text-xs">{r.note}</span>
                  )}
                  <Switch
                    checked={r.enabled}
                    disabled={busy || togglingIds.has(r.id)}
                    onCheckedChange={() => void toggle(r)}
                  />
                  <Button
                    size="sm"
                    variant="ghost"
                    className="h-6 shrink-0 px-1.5"
                    disabled={busy || togglingIds.has(r.id)}
                    onClick={() => startEdit(r)}
                  >
                    <PencilIcon className="size-3.5" />
                  </Button>
                  <Button
                    size="sm"
                    variant="ghost"
                    className="h-6 shrink-0 px-1.5"
                    disabled={busy || togglingIds.has(r.id)}
                    onClick={() => void remove(r)}
                  >
                    <Trash2Icon className="size-3.5 text-red-500" />
                  </Button>
                </div>
              ),
            )}
          </div>
        ) : (
          <p className="text-muted-foreground text-sm">
            暂无任务级规则。「拦截」命中即禁止测试；「允许」为白名单——配置后本任务只允许命中允许规则的资产（未配置则不启用白名单）。
          </p>
        )}
      </CardContent>
    </Card>
  );
}
