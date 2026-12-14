import type { DeliverableKind, DeliverableStatus, TaskMode } from "@/lib/types";

export const TASK_MODE_META: Record<
  TaskMode,
  {
    label: string;
    shortLabel: string;
    badgeClass: string;
  }
> = {
  general: {
    label: "通用自主工作",
    shortLabel: "通用工作",
    badgeClass: "border-blue-500/30 bg-blue-500/10 text-blue-600 dark:text-blue-400",
  },
  security: {
    label: "安全渗透测试",
    shortLabel: "安全渗透",
    badgeClass: "border-emerald-500/30 bg-emerald-500/10 text-emerald-600 dark:text-emerald-400",
  },
};

export function normalizeTaskMode(mode?: string | null): TaskMode {
  return mode === "general" ? "general" : "security";
}

export const DELIVERABLE_KINDS: readonly DeliverableKind[] = [
  "report",
  "code",
  "dataset",
  "analysis",
  "document",
  "artifact",
  "milestone",
] as const;

export const DELIVERABLE_KIND_META: Record<
  DeliverableKind,
  {
    label: string;
    badgeClass: string;
  }
> = {
  report: {
    label: "报告",
    badgeClass: "border-violet-500/30 bg-violet-500/10 text-violet-600 dark:text-violet-400",
  },
  code: {
    label: "代码",
    badgeClass: "border-sky-500/30 bg-sky-500/10 text-sky-600 dark:text-sky-400",
  },
  dataset: {
    label: "数据集",
    badgeClass: "border-amber-500/30 bg-amber-500/10 text-amber-600 dark:text-amber-400",
  },
  analysis: {
    label: "分析",
    badgeClass: "border-indigo-500/30 bg-indigo-500/10 text-indigo-600 dark:text-indigo-400",
  },
  document: {
    label: "文档",
    badgeClass: "border-teal-500/30 bg-teal-500/10 text-teal-600 dark:text-teal-400",
  },
  artifact: {
    label: "产物",
    badgeClass: "border-slate-500/30 bg-slate-500/10 text-slate-600 dark:text-slate-300",
  },
  milestone: {
    label: "里程碑",
    badgeClass: "border-emerald-500/30 bg-emerald-500/10 text-emerald-600 dark:text-emerald-400",
  },
};

export const DELIVERABLE_STATUSES: readonly DeliverableStatus[] = ["draft", "final", "verified", "archived"] as const;

export const DELIVERABLE_STATUS_META: Record<
  DeliverableStatus,
  {
    label: string;
    badgeClass: string;
  }
> = {
  draft: {
    label: "草稿",
    badgeClass: "border-zinc-500/30 bg-zinc-500/10 text-zinc-600 dark:text-zinc-400",
  },
  final: {
    label: "已完成",
    badgeClass: "border-blue-500/30 bg-blue-500/10 text-blue-600 dark:text-blue-400",
  },
  verified: {
    label: "已验收",
    badgeClass: "border-emerald-500/30 bg-emerald-500/10 text-emerald-600 dark:text-emerald-400",
  },
  archived: {
    label: "已归档",
    badgeClass: "border-amber-500/30 bg-amber-500/10 text-amber-600 dark:text-amber-400",
  },
};

/**
 * Resolves a deliverable's relative `artifact_path` into a `/api/workspace/*` path
 * scoped inside `tasks/<taskId>/...`, preventing path traversal outside the task dir.
 */
export function taskArtifactWorkspacePath(taskId: string, artifactPath: string): string | null {
  const cleanTask = taskId.trim();
  const raw = artifactPath.trim().replace(/\\/g, "/");
  if (!cleanTask || !raw) return null;
  if (raw.startsWith("/") || /^[a-zA-Z]:/.test(raw) || raw.includes("\0")) return null;
  const segments = raw.split("/").filter(Boolean);
  if (segments.length === 0 || segments.some((s) => s === "." || s === "..")) return null;
  const rel = segments.join("/");
  // If already prefixed with tasks/<taskId>/, avoid doubling.
  const taskPrefix = `tasks/${cleanTask}/`;
  if (rel.startsWith(taskPrefix)) return rel;
  return `${taskPrefix}${rel}`;
}
