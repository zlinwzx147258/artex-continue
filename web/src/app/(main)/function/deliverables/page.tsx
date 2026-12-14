"use client";

import * as React from "react";

import Link from "next/link";

import {
  ChevronDownIcon,
  ChevronRightIcon,
  DownloadIcon,
  ExternalLinkIcon,
  EyeIcon,
  FileTextIcon,
  Loader2Icon,
  PackageCheckIcon,
  RefreshCwIcon,
  SearchIcon,
  Trash2Icon,
} from "lucide-react";
import { toast } from "sonner";

import { Markdown } from "@/components/markdown";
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
import { Card } from "@/components/ui/card";
import { Input } from "@/components/ui/input";
import { Select, SelectContent, SelectItem, SelectTrigger, SelectValue } from "@/components/ui/select";
import { Sheet, SheetContent, SheetDescription, SheetHeader, SheetTitle } from "@/components/ui/sheet";
import { useVisibilityAwareInterval } from "@/hooks/use-visibility-aware-interval";
import { api } from "@/lib/api";
import {
  DELIVERABLE_KIND_META,
  DELIVERABLE_KINDS,
  DELIVERABLE_STATUS_META,
  DELIVERABLE_STATUSES,
  taskArtifactWorkspacePath,
} from "@/lib/deliverables";
import type { Deliverable, DeliverableKind, DeliverableStatus, Task, WorkspaceFile } from "@/lib/types";
import { cn } from "@/lib/utils";

const PAGE_SIZE = 50;

function formatTime(ts?: string): string {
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

type DetailState =
  | { status: "loading" }
  | { status: "loaded"; item: Deliverable }
  | { status: "error"; error: string };

export default function DeliverablesPage() {
  const [items, setItems] = React.useState<Deliverable[]>([]);
  const [total, setTotal] = React.useState(0);
  const [tasks, setTasks] = React.useState<Task[]>([]);
  const [loading, setLoading] = React.useState(true);
  const [error, setError] = React.useState("");

  // Filters
  const [kind, setKind] = React.useState<string>("all");
  const [status, setStatus] = React.useState<string>("all");
  const [taskId, setTaskId] = React.useState<string>("all");
  const [searchInput, setSearchInput] = React.useState("");
  const [query, setQuery] = React.useState("");
  const [page, setPage] = React.useState(0);

  // Expanded rows + lazy-loaded full content
  const [expandedIds, setExpandedIds] = React.useState<Set<number>>(() => new Set());
  const [detailsById, setDetailsById] = React.useState<Record<number, DetailState>>({});
  const detailSeqRef = React.useRef<Record<number, number>>({});

  // Status update locks
  const [updatingIds, setUpdatingIds] = React.useState<Set<number>>(() => new Set());
  const updatingRef = React.useRef<Set<number>>(new Set());

  // Delete confirmation dialog
  const [deleteTarget, setDeleteTarget] = React.useState<Deliverable | null>(null);
  const [deleting, setDeleting] = React.useState(false);
  const deletingRef = React.useRef(false);

  // Workspace artifact preview sheet
  const [previewOpen, setPreviewOpen] = React.useState(false);
  const [previewTitle, setPreviewTitle] = React.useState("");
  const [previewPath, setPreviewPath] = React.useState("");
  const [previewLoading, setPreviewLoading] = React.useState(false);
  const [previewError, setPreviewError] = React.useState("");
  const [previewFile, setPreviewFile] = React.useState<WorkspaceFile | null>(null);
  const previewSeqRef = React.useRef(0);

  // List request guards
  const loadSeqRef = React.useRef(0);
  const abortRef = React.useRef<AbortController | null>(null);

  // Debounce search input
  React.useEffect(() => {
    const t = globalThis.setTimeout(() => {
      const trimmed = searchInput.trim();
      setQuery((prev) => {
        if (prev !== trimmed) setPage(0);
        return trimmed;
      });
    }, 250);
    return () => globalThis.clearTimeout(t);
  }, [searchInput]);

  // Load tasks list once for task filter dropdown
  React.useEffect(() => {
    let alive = true;
    api
      .tasks()
      .then((res) => {
        if (alive) setTasks(res.tasks);
      })
      .catch(() => {
        /* Task filter remains optional if tasks endpoint fails transiently. */
      });
    return () => {
      alive = false;
    };
  }, []);

  const load = React.useCallback(
    async (silent = false) => {
      const seq = ++loadSeqRef.current;
      abortRef.current?.abort();
      const controller = new AbortController();
      abortRef.current = controller;
      if (!silent) {
        setLoading(true);
        setError("");
      }
      try {
        const res = await api.deliverables(
          {
            taskId: taskId !== "all" ? taskId : undefined,
            kind: kind !== "all" ? kind : undefined,
            status: status !== "all" ? status : undefined,
            q: query || undefined,
            limit: PAGE_SIZE,
            offset: page * PAGE_SIZE,
          },
          controller.signal,
        );
        if (seq !== loadSeqRef.current || controller.signal.aborted) return;
        setItems(res.deliverables);
        setTotal(res.total);
        setError("");
      } catch (err) {
        if (seq !== loadSeqRef.current || controller.signal.aborted) return;
        const msg = err instanceof Error ? err.message : String(err);
        if (!silent) setError(msg);
      } finally {
        if (seq === loadSeqRef.current) setLoading(false);
      }
    },
    [taskId, kind, status, query, page],
  );

  React.useEffect(() => {
    void load(false);
    return () => {
      loadSeqRef.current++;
      abortRef.current?.abort();
    };
  }, [load]);

  useVisibilityAwareInterval(() => {
    void load(true);
  }, 10_000);

  const loadDetail = React.useCallback(async (id: number) => {
    const seq = (detailSeqRef.current[id] ?? 0) + 1;
    detailSeqRef.current[id] = seq;
    setDetailsById((prev) => ({ ...prev, [id]: { status: "loading" } }));
    try {
      const full = await api.deliverable(id);
      if (detailSeqRef.current[id] !== seq) return;
      setDetailsById((prev) => ({ ...prev, [id]: { status: "loaded", item: full } }));
    } catch (err) {
      if (detailSeqRef.current[id] !== seq) return;
      setDetailsById((prev) => ({
        ...prev,
        [id]: { status: "error", error: err instanceof Error ? err.message : "加载详情失败" },
      }));
    }
  }, []);

  const toggleExpand = (item: Deliverable) => {
    const willOpen = !expandedIds.has(item.id);
    setExpandedIds((prev) => {
      const next = new Set(prev);
      if (willOpen) next.add(item.id);
      else next.delete(item.id);
      return next;
    });
    if (willOpen) {
      const existing = detailsById[item.id];
      if (!existing || existing.status === "error") {
        void loadDetail(item.id);
      }
    }
  };

  const changeStatus = async (item: Deliverable, nextStatus: DeliverableStatus) => {
    if (item.status === nextStatus || updatingRef.current.has(item.id)) return;
    updatingRef.current.add(item.id);
    setUpdatingIds((prev) => new Set(prev).add(item.id));
    const prevStatus = item.status;
    // Bump loadSeq so an in-flight background poll doesn't snap back our optimistic change.
    loadSeqRef.current++;
    setItems((prev) => prev.map((x) => (x.id === item.id ? { ...x, status: nextStatus } : x)));
    setDetailsById((prev) => {
      const cur = prev[item.id];
      if (cur?.status === "loaded") {
        return { ...prev, [item.id]: { status: "loaded", item: { ...cur.item, status: nextStatus } } };
      }
      return prev;
    });
    try {
      const updated = await api.updateDeliverable(item.id, { status: nextStatus });
      setItems((prev) => prev.map((x) => (x.id === item.id ? { ...x, ...updated } : x)));
      setDetailsById((prev) => {
        const cur = prev[item.id];
        if (cur?.status === "loaded") {
          return { ...prev, [item.id]: { status: "loaded", item: { ...cur.item, ...updated } } };
        }
        return prev;
      });
      toast.success(`状态已更新为「${DELIVERABLE_STATUS_META[nextStatus].label}」`);
    } catch (err) {
      setItems((prev) =>
        prev.map((x) => (x.id === item.id && x.status === nextStatus ? { ...x, status: prevStatus } : x)),
      );
      setDetailsById((prev) => {
        const cur = prev[item.id];
        if (cur?.status === "loaded" && cur.item.status === nextStatus) {
          return { ...prev, [item.id]: { status: "loaded", item: { ...cur.item, status: prevStatus } } };
        }
        return prev;
      });
      toast.error(`状态更新失败：${err instanceof Error ? err.message : String(err)}`);
    } finally {
      updatingRef.current.delete(item.id);
      setUpdatingIds((prev) => {
        const next = new Set(prev);
        next.delete(item.id);
        return next;
      });
    }
  };

  const confirmDelete = async () => {
    if (!deleteTarget || deletingRef.current) return;
    deletingRef.current = true;
    setDeleting(true);
    const target = deleteTarget;
    try {
      await api.deleteDeliverable(target.id);
      loadSeqRef.current++;
      setItems((prev) => prev.filter((x) => x.id !== target.id));
      setTotal((prev) => Math.max(0, prev - 1));
      setDeleteTarget(null);
      toast.success("交付物已删除");
    } catch (err) {
      toast.error(`删除失败：${err instanceof Error ? err.message : String(err)}`);
    } finally {
      deletingRef.current = false;
      setDeleting(false);
    }
  };

  const openArtifactPreview = async (item: Deliverable) => {
    const wsPath = taskArtifactWorkspacePath(item.task_id, item.artifact_path);
    if (!wsPath) return;
    const seq = ++previewSeqRef.current;
    setPreviewTitle(item.title);
    setPreviewPath(wsPath);
    setPreviewFile(null);
    setPreviewError("");
    setPreviewLoading(true);
    setPreviewOpen(true);
    try {
      const file = await api.workspaceRead(wsPath);
      if (seq !== previewSeqRef.current) return;
      setPreviewFile(file);
    } catch (err) {
      if (seq !== previewSeqRef.current) return;
      setPreviewError(err instanceof Error ? err.message : "读取工作区文件失败");
    } finally {
      if (seq === previewSeqRef.current) setPreviewLoading(false);
    }
  };

  const downloadArtifact = (item: Deliverable) => {
    const wsPath = taskArtifactWorkspacePath(item.task_id, item.artifact_path);
    if (!wsPath) return;
    api.workspaceDownload(wsPath).catch((err) => {
      toast.error(`下载失败：${err instanceof Error ? err.message : String(err)}`);
    });
  };

  const statusCounts = React.useMemo(() => {
    const counts = { verified: 0, final: 0, draft: 0, archived: 0 };
    for (const item of items) {
      if (item.status in counts) counts[item.status]++;
    }
    return counts;
  }, [items]);

  const totalPages = Math.max(1, Math.ceil(total / PAGE_SIZE));

  return (
    <div className="flex flex-1 flex-col gap-4 pb-6">
      {/* Header */}
      <div className="flex flex-wrap items-center justify-between gap-3">
        <div>
          <div className="flex items-center gap-2">
            <PackageCheckIcon className="size-5 text-blue-500" />
            <h1 className="text-lg font-semibold tracking-tight">交付物中心</h1>
            <Badge variant="outline" className="tabular-nums text-xs">
              共 {total} 项
            </Badge>
          </div>
          <p className="mt-0.5 text-xs text-muted-foreground">
            跨任务统一查看、验收并下载 24h 自主工作产出的报告、代码、数据集与工作区文件
          </p>
        </div>
        <Button type="button" variant="outline" size="sm" onClick={() => void load(false)} disabled={loading}>
          <RefreshCwIcon className={cn("size-3.5", loading && "animate-spin")} />
          刷新
        </Button>
      </div>

      {/* Summary stat row */}
      <div className="grid grid-cols-2 gap-3 sm:grid-cols-4">
        <Card className="p-3">
          <div className="text-[11px] text-muted-foreground">匹配交付物</div>
          <div className="mt-1 text-xl font-semibold tabular-nums">{total}</div>
        </Card>
        <Card className="p-3">
          <div className="text-[11px] text-muted-foreground">当前页已验收</div>
          <div className="mt-1 text-xl font-semibold tabular-nums text-emerald-600 dark:text-emerald-400">
            {statusCounts.verified}
          </div>
        </Card>
        <Card className="p-3">
          <div className="text-[11px] text-muted-foreground">当前页已完成</div>
          <div className="mt-1 text-xl font-semibold tabular-nums text-blue-600 dark:text-blue-400">
            {statusCounts.final}
          </div>
        </Card>
        <Card className="p-3">
          <div className="text-[11px] text-muted-foreground">当前页草稿</div>
          <div className="mt-1 text-xl font-semibold tabular-nums text-muted-foreground">{statusCounts.draft}</div>
        </Card>
      </div>

      {/* Filter toolbar */}
      <div className="flex flex-wrap items-center gap-2">
        <div className="relative min-w-52 flex-1">
          <SearchIcon className="pointer-events-none absolute top-1/2 left-2.5 size-3.5 -translate-y-1/2 text-muted-foreground" />
          <Input
            value={searchInput}
            onChange={(e) => setSearchInput(e.target.value)}
            placeholder="搜索标题、摘要或产物路径…"
            className="h-9 pl-8 text-sm"
          />
        </div>
        <Select
          value={kind}
          onValueChange={(v) => {
            setKind(v);
            setPage(0);
          }}
        >
          <SelectTrigger className="h-9 w-36 text-xs">
            <SelectValue placeholder="类型" />
          </SelectTrigger>
          <SelectContent>
            <SelectItem value="all">全部类型</SelectItem>
            {DELIVERABLE_KINDS.map((k: DeliverableKind) => (
              <SelectItem key={k} value={k}>
                {DELIVERABLE_KIND_META[k].label}
              </SelectItem>
            ))}
          </SelectContent>
        </Select>
        <Select
          value={status}
          onValueChange={(v) => {
            setStatus(v);
            setPage(0);
          }}
        >
          <SelectTrigger className="h-9 w-36 text-xs">
            <SelectValue placeholder="状态" />
          </SelectTrigger>
          <SelectContent>
            <SelectItem value="all">全部状态</SelectItem>
            {DELIVERABLE_STATUSES.map((s) => (
              <SelectItem key={s} value={s}>
                {DELIVERABLE_STATUS_META[s].label}
              </SelectItem>
            ))}
          </SelectContent>
        </Select>
        <Select
          value={taskId}
          onValueChange={(v) => {
            setTaskId(v);
            setPage(0);
          }}
        >
          <SelectTrigger className="h-9 w-48 text-xs">
            <SelectValue placeholder="所属任务" />
          </SelectTrigger>
          <SelectContent>
            <SelectItem value="all">全部任务</SelectItem>
            {tasks.map((t) => (
              <SelectItem key={t.id} value={t.id}>
                {t.name || t.description.slice(0, 28) || `#${t.id}`}
              </SelectItem>
            ))}
          </SelectContent>
        </Select>
      </div>

      {error && (
        <Alert variant="destructive">
          <AlertDescription className="flex items-center justify-between gap-2">
            <span>加载交付物失败：{error}</span>
            <Button type="button" size="sm" variant="outline" onClick={() => void load(false)}>
              重试
            </Button>
          </AlertDescription>
        </Alert>
      )}

      {/* Deliverables list */}
      {loading && items.length === 0 ? (
        <Card className="flex items-center justify-center gap-2 py-14 text-sm text-muted-foreground">
          <Loader2Icon className="size-4 animate-spin" />
          正在加载交付物…
        </Card>
      ) : items.length === 0 ? (
        <Card className="flex flex-col items-center justify-center gap-2 py-14 text-center">
          <PackageCheckIcon className="size-8 text-muted-foreground/40" />
          <p className="text-sm font-medium">暂无匹配的交付物</p>
          <p className="max-w-md text-xs text-muted-foreground">
            在「通用工作」模式下创建自主任务后，执行器会自动通过 <code>record_deliverable</code> 沉淀报告、代码与产物。
          </p>
          <Button asChild size="sm" variant="outline" className="mt-1">
            <Link href="/function/tasks">前往任务列表</Link>
          </Button>
        </Card>
      ) : (
        <div className="flex flex-col gap-2.5">
          {items.map((item) => {
            const expanded = expandedIds.has(item.id);
            const detail = detailsById[item.id];
            const kindMeta = DELIVERABLE_KIND_META[item.kind] ?? DELIVERABLE_KIND_META.artifact;
            const statusMeta = DELIVERABLE_STATUS_META[item.status] ?? DELIVERABLE_STATUS_META.final;
            const wsPath = taskArtifactWorkspacePath(item.task_id, item.artifact_path);
            const isUpdating = updatingIds.has(item.id);

            return (
              <Card key={item.id} className="overflow-hidden p-0">
                <div className="flex flex-wrap items-start gap-3 p-3.5">
                  <button
                    type="button"
                    onClick={() => toggleExpand(item)}
                    className="mt-0.5 flex size-6 shrink-0 items-center justify-center rounded-md text-muted-foreground hover:bg-muted hover:text-foreground"
                    aria-label={expanded ? "收起详情" : "展开详情"}
                  >
                    {expanded ? <ChevronDownIcon className="size-4" /> : <ChevronRightIcon className="size-4" />}
                  </button>

                  <div className="min-w-0 flex-1">
                    <div className="flex flex-wrap items-center gap-1.5">
                      <Badge variant="outline" className={cn("px-1.5 py-0 text-[10px]", kindMeta.badgeClass)}>
                        {kindMeta.label}
                      </Badge>
                      <Badge variant="outline" className={cn("px-1.5 py-0 text-[10px]", statusMeta.badgeClass)}>
                        {statusMeta.label}
                      </Badge>
                      <button
                        type="button"
                        onClick={() => toggleExpand(item)}
                        className="text-left text-sm font-semibold hover:underline"
                      >
                        {item.title}
                      </button>
                    </div>

                    {item.summary && (
                      <p className={cn("mt-1 text-xs text-muted-foreground", !expanded && "line-clamp-2")}>
                        {item.summary}
                      </p>
                    )}

                    <div className="mt-2 flex flex-wrap items-center gap-x-3 gap-y-1 text-[11px] text-muted-foreground">
                      <Link
                        href={`/function/tasks/detail?id=${encodeURIComponent(item.task_id)}`}
                        className="inline-flex items-center gap-1 text-foreground/80 hover:text-foreground hover:underline"
                      >
                        <span>任务：{item.task_name || item.task_description?.slice(0, 32) || `#${item.task_id}`}</span>
                        <ExternalLinkIcon className="size-3" />
                      </Link>
                      {item.worker && <span className="font-mono">执行器：{item.worker}</span>}
                      <span>更新于 {formatTime(item.updated_at || item.created_at)}</span>
                      {wsPath && (
                        <span className="inline-flex items-center gap-1 rounded bg-muted px-1.5 py-0.5 font-mono text-[10px] text-foreground">
                          <FileTextIcon className="size-3 shrink-0" />
                          {item.artifact_path}
                        </span>
                      )}
                    </div>
                  </div>

                  {/* Row actions */}
                  <div className="flex shrink-0 flex-wrap items-center gap-1.5">
                    {wsPath && (
                      <>
                        <Button
                          type="button"
                          variant="outline"
                          size="sm"
                          className="h-7 px-2 text-xs"
                          onClick={() => void openArtifactPreview(item)}
                        >
                          <EyeIcon className="size-3.5" />
                          预览文件
                        </Button>
                        <Button
                          type="button"
                          variant="outline"
                          size="sm"
                          className="h-7 px-2 text-xs"
                          onClick={() => downloadArtifact(item)}
                        >
                          <DownloadIcon className="size-3.5" />
                          下载
                        </Button>
                      </>
                    )}
                    <Select
                      value={item.status}
                      disabled={isUpdating}
                      onValueChange={(v) => void changeStatus(item, v as DeliverableStatus)}
                    >
                      <SelectTrigger className="h-7 w-24 text-xs">
                        <SelectValue />
                      </SelectTrigger>
                      <SelectContent>
                        {DELIVERABLE_STATUSES.map((s) => (
                          <SelectItem key={s} value={s}>
                            {DELIVERABLE_STATUS_META[s].label}
                          </SelectItem>
                        ))}
                      </SelectContent>
                    </Select>
                    <Button
                      type="button"
                      variant="ghost"
                      size="icon"
                      className="size-7 text-muted-foreground hover:text-destructive"
                      onClick={() => setDeleteTarget(item)}
                      aria-label="删除交付物"
                    >
                      <Trash2Icon className="size-3.5" />
                    </Button>
                  </div>
                </div>

                {/* Expanded Markdown Content */}
                {expanded && (
                  <div className="border-t bg-muted/20 px-4 py-3">
                    {detail?.status === "loading" && (
                      <div className="flex items-center gap-2 py-4 text-xs text-muted-foreground">
                        <Loader2Icon className="size-3.5 animate-spin" />
                        正在加载完整内容…
                      </div>
                    )}
                    {detail?.status === "error" && (
                      <div className="flex items-center justify-between gap-2 py-2 text-xs text-destructive">
                        <span>加载失败：{detail.error}</span>
                        <Button type="button" size="sm" variant="outline" onClick={() => void loadDetail(item.id)}>
                          重试
                        </Button>
                      </div>
                    )}
                    {detail?.status === "loaded" && (
                      <div className="space-y-2">
                        {detail.item.artifact_path && detail.item.artifact_exists === false && (
                          <p className="text-xs text-amber-600 dark:text-amber-400">
                            提示：关联工作区文件 <code>{detail.item.artifact_path}</code> 当前不存在或已被移动。
                          </p>
                        )}
                        {detail.item.content_md?.trim() ? (
                          <div className="rounded-md border bg-background p-3.5 text-sm">
                            <Markdown text={detail.item.content_md} />
                          </div>
                        ) : (
                          <p className="text-xs text-muted-foreground">
                            该交付物未内嵌正文，{wsPath ? "请通过上方「预览文件 / 下载」查看工作区产物。" : "仅包含摘要信息。"}
                          </p>
                        )}
                      </div>
                    )}
                  </div>
                )}
              </Card>
            );
          })}
        </div>
      )}

      {/* Pagination */}
      {total > PAGE_SIZE && (
        <div className="flex items-center justify-between border-t pt-3 text-xs text-muted-foreground">
          <span>
            第 {page + 1} / {totalPages} 页（共 {total} 项）
          </span>
          <div className="flex items-center gap-2">
            <Button
              type="button"
              size="sm"
              variant="outline"
              disabled={page <= 0 || loading}
              onClick={() => setPage((p) => Math.max(0, p - 1))}
            >
              上一页
            </Button>
            <Button
              type="button"
              size="sm"
              variant="outline"
              disabled={page + 1 >= totalPages || loading}
              onClick={() => setPage((p) => p + 1)}
            >
              下一页
            </Button>
          </div>
        </div>
      )}

      {/* Workspace File Preview Sheet */}
      <Sheet
        open={previewOpen}
        onOpenChange={(open) => {
          setPreviewOpen(open);
          if (!open) previewSeqRef.current++;
        }}
      >
        <SheetContent className="flex w-full flex-col sm:max-w-2xl">
          <SheetHeader>
            <SheetTitle className="truncate">{previewTitle || "工作区文件预览"}</SheetTitle>
            <SheetDescription className="flex items-center justify-between gap-2 font-mono text-xs">
              <span className="truncate">{previewPath}</span>
              {previewPath && (
                <Button
                  type="button"
                  size="sm"
                  variant="outline"
                  className="h-7 shrink-0 text-xs"
                  onClick={() => {
                    api.workspaceDownload(previewPath).catch((err) => {
                      toast.error(`下载失败：${err instanceof Error ? err.message : String(err)}`);
                    });
                  }}
                >
                  <DownloadIcon className="size-3.5" />
                  下载
                </Button>
              )}
            </SheetDescription>
          </SheetHeader>
          <div className="mt-3 min-h-0 flex-1 overflow-auto rounded-md border bg-muted/20 p-3">
            {previewLoading ? (
              <div className="flex items-center justify-center gap-2 py-12 text-xs text-muted-foreground">
                <Loader2Icon className="size-4 animate-spin" />
                正在读取文件…
              </div>
            ) : previewError ? (
              <p className="text-xs text-destructive">{previewError}</p>
            ) : previewFile?.binary ? (
              <p className="text-xs text-muted-foreground">
                该文件为二进制文件（{previewFile.size} bytes），请点击右上角「下载」查看。
              </p>
            ) : previewFile ? (
              previewPath.toLowerCase().endsWith(".md") ? (
                <Markdown text={previewFile.content ?? ""} />
              ) : (
                <pre className="whitespace-pre-wrap break-all font-mono text-xs leading-relaxed">
                  {previewFile.content ?? ""}
                </pre>
              )
            ) : null}
          </div>
        </SheetContent>
      </Sheet>

      {/* Delete Confirmation Dialog */}
      <AlertDialog
        open={Boolean(deleteTarget)}
        onOpenChange={(open) => {
          if (!open && !deleting) setDeleteTarget(null);
        }}
      >
        <AlertDialogContent>
          <AlertDialogHeader>
            <AlertDialogTitle>删除交付物？</AlertDialogTitle>
            <AlertDialogDescription>
              确定删除「{deleteTarget?.title}」吗？该操作仅移除交付物记录，不会删除工作区里的原始文件。
            </AlertDialogDescription>
          </AlertDialogHeader>
          <AlertDialogFooter>
            <AlertDialogCancel disabled={deleting}>取消</AlertDialogCancel>
            <AlertDialogAction
              variant="destructive"
              disabled={deleting}
              onClick={(e) => {
                e.preventDefault();
                void confirmDelete();
              }}
            >
              {deleting && <Loader2Icon className="size-3.5 animate-spin" />}
              确认删除
            </AlertDialogAction>
          </AlertDialogFooter>
        </AlertDialogContent>
      </AlertDialog>
    </div>
  );
}
