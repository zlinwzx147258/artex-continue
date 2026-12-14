"use client";

import * as React from "react";

import Link from "next/link";

import {
  AlertCircleIcon,
  ChevronRightIcon,
  CodeIcon,
  DownloadIcon,
  ExternalLinkIcon,
  EyeIcon,
  FileCodeIcon,
  FileTextIcon,
  FolderOpenIcon,
  PackageCheckIcon,
  PencilIcon,
  PlusIcon,
  RefreshCwIcon,
  SearchIcon,
  Trash2Icon,
  UserIcon,
  XIcon,
} from "lucide-react";
import { toast } from "sonner";

import { Markdown } from "@/components/markdown";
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
import { Card, CardContent } from "@/components/ui/card";
import {
  Dialog,
  DialogContent,
  DialogDescription,
  DialogFooter,
  DialogHeader,
  DialogTitle,
} from "@/components/ui/dialog";
import { Input } from "@/components/ui/input";
import { Label } from "@/components/ui/label";
import { Select, SelectContent, SelectGroup, SelectItem, SelectTrigger, SelectValue } from "@/components/ui/select";
import { Sheet, SheetContent, SheetFooter, SheetHeader, SheetTitle } from "@/components/ui/sheet";
import { Spinner } from "@/components/ui/spinner";
import { Textarea } from "@/components/ui/textarea";
import { useVisibilityAwareInterval } from "@/hooks/use-visibility-aware-interval";
import { api } from "@/lib/api";
import {
  DELIVERABLE_KIND_META,
  DELIVERABLE_KINDS,
  DELIVERABLE_STATUS_META,
  DELIVERABLE_STATUSES,
  taskArtifactWorkspacePath,
} from "@/lib/deliverables";
import type { Deliverable, DeliverableKind, DeliverableStatus, WorkspaceFile } from "@/lib/types";
import { cn } from "@/lib/utils";

type DetailCacheEntry =
  | { status: "loading" }
  | { status: "loaded"; data: Deliverable }
  | { status: "error"; error: string };

type EditorModalState =
  | { mode: "create" }
  | { mode: "edit"; item: Deliverable; loadingDetail: boolean; detailError: string };

type PreviewSheetState = {
  wsPath: string;
  displayPath: string;
  canJumpWorkspace: boolean;
  loading: boolean;
  file: WorkspaceFile | null;
  error: string;
  rawMode: boolean;
};

function isAbortError(err: unknown): boolean {
  return typeof err === "object" && err !== null && "name" in err && (err as { name?: unknown }).name === "AbortError";
}

function fmtDateTime(raw?: string): string {
  if (!raw) return "—";
  const ts = Date.parse(raw);
  if (Number.isNaN(ts)) return raw;
  return new Date(ts).toLocaleString("zh-CN", {
    year: "2-digit",
    month: "2-digit",
    day: "2-digit",
    hour: "2-digit",
    minute: "2-digit",
  });
}

function fmtSize(n: number): string {
  if (n < 1024) return `${n} B`;
  if (n < 1024 * 1024) return `${(n / 1024).toFixed(1)} KB`;
  if (n < 1024 * 1024 * 1024) return `${(n / 1024 / 1024).toFixed(1)} MB`;
  return `${(n / 1024 / 1024 / 1024).toFixed(1)} GB`;
}

function isMarkdownPath(path: string): boolean {
  return /\.(md|markdown|mdx)$/i.test(path.trim());
}

function kindMeta(kind: string) {
  return DELIVERABLE_KIND_META[kind as DeliverableKind] ?? DELIVERABLE_KIND_META.artifact;
}

function statusMeta(status: string) {
  return DELIVERABLE_STATUS_META[status as DeliverableStatus] ?? DELIVERABLE_STATUS_META.final;
}

export function DeliverablesTab({
  taskId,
  onJumpWorkspace,
  onMutated,
}: {
  taskId: string;
  onJumpWorkspace?: (subpath: string) => void;
  onMutated?: () => void;
}) {
  const [items, setItems] = React.useState<Deliverable[]>([]);
  const [loading, setLoading] = React.useState(true);
  const [refreshing, setRefreshing] = React.useState(false);
  const [loadError, setLoadError] = React.useState("");

  const [kindFilter, setKindFilter] = React.useState<string>("all");
  const [statusFilter, setStatusFilter] = React.useState<string>("all");
  const [searchInput, setSearchInput] = React.useState("");
  const [debouncedQuery, setDebouncedQuery] = React.useState("");

  const [expandedIds, setExpandedIds] = React.useState<Set<number>>(() => new Set());
  const [detailCache, setDetailCache] = React.useState<Record<number, DetailCacheEntry>>({});
  const [statusBusyIds, setStatusBusyIds] = React.useState<Set<number>>(() => new Set());

  // Create / Edit dialog state
  const [editorModal, setEditorModal] = React.useState<EditorModalState | null>(null);
  const [formTitle, setFormTitle] = React.useState("");
  const [formKind, setFormKind] = React.useState<DeliverableKind>("artifact");
  const [formStatus, setFormStatus] = React.useState<DeliverableStatus>("final");
  const [formSummary, setFormSummary] = React.useState("");
  const [formArtifactPath, setFormArtifactPath] = React.useState("");
  const [formContentMd, setFormContentMd] = React.useState("");
  const [formError, setFormError] = React.useState("");
  const [saving, setSaving] = React.useState(false);

  // Delete confirmation dialog state
  const [deleteTarget, setDeleteTarget] = React.useState<Deliverable | null>(null);
  const [deleting, setDeleting] = React.useState(false);

  // File preview sheet state
  const [preview, setPreview] = React.useState<PreviewSheetState | null>(null);

  const mountedRef = React.useRef(true);
  const taskIdRef = React.useRef(taskId);
  const loadSeqRef = React.useRef(0);
  const listAbortRef = React.useRef<AbortController | null>(null);
  const mutatingCountRef = React.useRef(0);
  const statusBusyRef = React.useRef<Set<number>>(new Set());
  const savingRef = React.useRef(false);
  const deletingRef = React.useRef(false);
  const detailSeqRef = React.useRef<Map<number, number>>(new Map());
  const detailAbortRef = React.useRef<Map<number, AbortController>>(new Map());
  const editDetailSeqRef = React.useRef(0);
  const editDetailAbortRef = React.useRef<AbortController | null>(null);
  const previewSeqRef = React.useRef(0);

  React.useEffect(() => {
    mountedRef.current = true;
    return () => {
      mountedRef.current = false;
      listAbortRef.current?.abort();
      listAbortRef.current = null;
      editDetailAbortRef.current?.abort();
      editDetailAbortRef.current = null;
      for (const ctrl of detailAbortRef.current.values()) {
        ctrl.abort();
      }
      detailAbortRef.current.clear();
    };
  }, []);

  // Debounce search input (250ms).
  React.useEffect(() => {
    const timer = globalThis.setTimeout(() => {
      setDebouncedQuery(searchInput.trim());
    }, 250);
    return () => {
      globalThis.clearTimeout(timer);
    };
  }, [searchInput]);

  // Reset per-task state cleanly if taskId changes without remount.
  React.useEffect(() => {
    taskIdRef.current = taskId;
    listAbortRef.current?.abort();
    listAbortRef.current = null;
    editDetailAbortRef.current?.abort();
    editDetailAbortRef.current = null;
    for (const ctrl of detailAbortRef.current.values()) {
      ctrl.abort();
    }
    detailAbortRef.current.clear();
    detailSeqRef.current.clear();
    statusBusyRef.current = new Set();
    mutatingCountRef.current = 0;
    savingRef.current = false;
    deletingRef.current = false;
    setItems([]);
    setLoading(true);
    setRefreshing(false);
    setLoadError("");
    setExpandedIds(new Set());
    setDetailCache({});
    setStatusBusyIds(new Set());
    setEditorModal(null);
    setDeleteTarget(null);
    setPreview(null);
  }, [taskId]);

  const loadDeliverables = React.useCallback(
    async (opts?: { silent?: boolean; force?: boolean }) => {
      const silent = opts?.silent ?? false;
      const force = opts?.force ?? false;
      if (!force && mutatingCountRef.current > 0) return;

      const forTask = taskId;
      listAbortRef.current?.abort();
      const controller = new AbortController();
      listAbortRef.current = controller;
      const seq = ++loadSeqRef.current;

      if (silent) {
        setRefreshing(true);
      } else {
        setLoading(true);
        setLoadError("");
      }

      try {
        const rows = await api.taskDeliverables(
          forTask,
          {
            kind: kindFilter === "all" ? undefined : kindFilter,
            status: statusFilter === "all" ? undefined : statusFilter,
            q: debouncedQuery || undefined,
          },
          controller.signal,
        );
        if (!mountedRef.current || taskIdRef.current !== forTask || loadSeqRef.current !== seq) return;
        setItems(rows);
        setLoadError("");
        // Invalidate stale cached detail entries when server updated_at moved forward.
        setDetailCache((prev) => {
          let changed = false;
          const next = { ...prev };
          for (const row of rows) {
            const cached = prev[row.id];
            if (cached?.status === "loaded" && cached.data.updated_at !== row.updated_at) {
              delete next[row.id];
              changed = true;
            }
          }
          return changed ? next : prev;
        });
      } catch (err) {
        if (isAbortError(err)) return;
        if (!mountedRef.current || taskIdRef.current !== forTask || loadSeqRef.current !== seq) return;
        if (!silent) {
          setLoadError(err instanceof Error ? err.message : "加载交付物失败");
        }
      } finally {
        if (listAbortRef.current === controller) {
          listAbortRef.current = null;
        }
        if (mountedRef.current && taskIdRef.current === forTask && loadSeqRef.current === seq) {
          setLoading(false);
          setRefreshing(false);
        }
      }
    },
    [taskId, kindFilter, statusFilter, debouncedQuery],
  );

  // Initial & filter-triggered load.
  React.useEffect(() => {
    void loadDeliverables({ silent: false, force: true });
    return () => {
      loadSeqRef.current += 1;
      listAbortRef.current?.abort();
      listAbortRef.current = null;
    };
  }, [loadDeliverables]);

  // 5s visibility-aware polling (pauses while tab is hidden; immediate=false because the effect above loads first).
  useVisibilityAwareInterval(
    () => {
      void loadDeliverables({ silent: true, force: false });
    },
    5000,
    { immediate: false },
  );

  const fetchDetail = React.useCallback(
    async (deliverableId: number) => {
      const forTask = taskId;
      detailAbortRef.current.get(deliverableId)?.abort();
      const controller = new AbortController();
      detailAbortRef.current.set(deliverableId, controller);
      const seq = (detailSeqRef.current.get(deliverableId) ?? 0) + 1;
      detailSeqRef.current.set(deliverableId, seq);

      setDetailCache((prev) => ({ ...prev, [deliverableId]: { status: "loading" } }));
      try {
        const data = await api.deliverable(deliverableId, controller.signal);
        if (
          !mountedRef.current ||
          taskIdRef.current !== forTask ||
          detailSeqRef.current.get(deliverableId) !== seq
        ) {
          return;
        }
        setDetailCache((prev) => ({ ...prev, [deliverableId]: { status: "loaded", data } }));
      } catch (err) {
        if (isAbortError(err)) return;
        if (
          !mountedRef.current ||
          taskIdRef.current !== forTask ||
          detailSeqRef.current.get(deliverableId) !== seq
        ) {
          return;
        }
        setDetailCache((prev) => ({
          ...prev,
          [deliverableId]: {
            status: "error",
            error: err instanceof Error ? err.message : "加载交付物详情失败",
          },
        }));
      } finally {
        if (detailAbortRef.current.get(deliverableId) === controller) {
          detailAbortRef.current.delete(deliverableId);
        }
      }
    },
    [taskId],
  );

  const toggleExpand = (item: Deliverable) => {
    const isOpen = expandedIds.has(item.id);
    if (isOpen) {
      setExpandedIds((prev) => {
        const next = new Set(prev);
        next.delete(item.id);
        return next;
      });
      return;
    }
    setExpandedIds((prev) => {
      const next = new Set(prev);
      next.add(item.id);
      return next;
    });
    const cached = detailCache[item.id];
    const shouldFetch =
      !cached || cached.status === "error" || (cached.status === "loaded" && cached.data.updated_at !== item.updated_at);
    if (shouldFetch) {
      void fetchDetail(item.id);
    }
  };

  const handleStatusChange = async (item: Deliverable, nextStatus: DeliverableStatus) => {
    if (item.inherited || item.status === nextStatus) return;
    if (statusBusyRef.current.has(item.id)) return;

    const forTask = taskId;
    const prevStatus = item.status;
    statusBusyRef.current.add(item.id);
    setStatusBusyIds(new Set(statusBusyRef.current));
    mutatingCountRef.current += 1;
    loadSeqRef.current += 1;
    listAbortRef.current?.abort();
    listAbortRef.current = null;

    // Optimistic update on list and cached detail.
    setItems((prev) => prev.map((row) => (row.id === item.id ? { ...row, status: nextStatus } : row)));
    setDetailCache((prev) => {
      const entry = prev[item.id];
      if (entry?.status !== "loaded") return prev;
      return { ...prev, [item.id]: { status: "loaded", data: { ...entry.data, status: nextStatus } } };
    });

    try {
      const updated = await api.updateDeliverable(item.id, { status: nextStatus });
      if (!mountedRef.current || taskIdRef.current !== forTask) return;
      loadSeqRef.current += 1;
      setItems((prev) => prev.map((row) => (row.id === item.id ? { ...row, ...updated } : row)));
      setDetailCache((prev) => {
        const entry = prev[item.id];
        if (entry?.status !== "loaded") return prev;
        return {
          ...prev,
          [item.id]: {
            status: "loaded",
            data: {
              ...entry.data,
              ...updated,
              content_md: updated.content_md ?? entry.data.content_md,
            },
          },
        };
      });
      toast.success(`状态已更新为「${statusMeta(nextStatus).label}」`);
    } catch (err) {
      if (!mountedRef.current || taskIdRef.current !== forTask) return;
      // Rollback optimistic change on failure.
      setItems((prev) => prev.map((row) => (row.id === item.id ? { ...row, status: prevStatus } : row)));
      setDetailCache((prev) => {
        const entry = prev[item.id];
        if (entry?.status !== "loaded") return prev;
        return { ...prev, [item.id]: { status: "loaded", data: { ...entry.data, status: prevStatus } } };
      });
      toast.error(`更新状态失败：${err instanceof Error ? err.message : "未知错误"}`);
    } finally {
      mutatingCountRef.current = Math.max(0, mutatingCountRef.current - 1);
      if (mountedRef.current && taskIdRef.current === forTask) {
        statusBusyRef.current.delete(item.id);
        setStatusBusyIds(new Set(statusBusyRef.current));
      }
    }
  };

  const openCreateModal = () => {
    editDetailAbortRef.current?.abort();
    editDetailAbortRef.current = null;
    editDetailSeqRef.current += 1;
    setFormTitle("");
    setFormKind("artifact");
    setFormStatus("final");
    setFormSummary("");
    setFormArtifactPath("");
    setFormContentMd("");
    setFormError("");
    setEditorModal({ mode: "create" });
  };

  const loadEditDetail = React.useCallback(
    async (item: Deliverable) => {
      const forTask = taskId;
      editDetailAbortRef.current?.abort();
      const controller = new AbortController();
      editDetailAbortRef.current = controller;
      const seq = ++editDetailSeqRef.current;

      setEditorModal({ mode: "edit", item, loadingDetail: true, detailError: "" });
      try {
        const full = await api.deliverable(item.id, controller.signal);
        if (!mountedRef.current || taskIdRef.current !== forTask || editDetailSeqRef.current !== seq) return;
        setFormTitle(full.title);
        setFormKind(full.kind);
        setFormStatus(full.status);
        setFormSummary(full.summary);
        setFormArtifactPath(full.artifact_path);
        setFormContentMd(full.content_md ?? "");
        setDetailCache((prev) => ({ ...prev, [full.id]: { status: "loaded", data: full } }));
        setEditorModal({ mode: "edit", item: full, loadingDetail: false, detailError: "" });
      } catch (err) {
        if (isAbortError(err)) return;
        if (!mountedRef.current || taskIdRef.current !== forTask || editDetailSeqRef.current !== seq) return;
        setEditorModal({
          mode: "edit",
          item,
          loadingDetail: false,
          detailError: err instanceof Error ? err.message : "加载完整内容失败",
        });
      } finally {
        if (editDetailAbortRef.current === controller) {
          editDetailAbortRef.current = null;
        }
      }
    },
    [taskId],
  );

  const openEditModal = (item: Deliverable) => {
    if (item.inherited) return;
    setFormError("");
    const cached = detailCache[item.id];
    if (cached?.status === "loaded" && cached.data.updated_at === item.updated_at) {
      const full = cached.data;
      editDetailAbortRef.current?.abort();
      editDetailAbortRef.current = null;
      editDetailSeqRef.current += 1;
      setFormTitle(full.title);
      setFormKind(full.kind);
      setFormStatus(full.status);
      setFormSummary(full.summary);
      setFormArtifactPath(full.artifact_path);
      setFormContentMd(full.content_md ?? "");
      setEditorModal({ mode: "edit", item: full, loadingDetail: false, detailError: "" });
      return;
    }
    // Pre-populate list fields, then load full content_md so saving never overwrites existing Markdown.
    setFormTitle(item.title);
    setFormKind(item.kind);
    setFormStatus(item.status);
    setFormSummary(item.summary);
    setFormArtifactPath(item.artifact_path);
    setFormContentMd(item.content_md ?? "");
    void loadEditDetail(item);
  };

  const closeEditorModal = () => {
    if (savingRef.current) return;
    editDetailAbortRef.current?.abort();
    editDetailAbortRef.current = null;
    editDetailSeqRef.current += 1;
    setEditorModal(null);
    setFormError("");
  };

  const submitEditor = async (e: React.FormEvent) => {
    e.preventDefault();
    if (!editorModal || savingRef.current) return;
    if (editorModal.mode === "edit" && (editorModal.loadingDetail || Boolean(editorModal.detailError))) return;

    const cleanTitle = formTitle.trim();
    if (!cleanTitle) {
      setFormError("请填写交付物标题");
      return;
    }

    const forTask = taskId;
    savingRef.current = true;
    setSaving(true);
    setFormError("");
    mutatingCountRef.current += 1;
    loadSeqRef.current += 1;
    listAbortRef.current?.abort();
    listAbortRef.current = null;

    try {
      if (editorModal.mode === "create") {
        const created = await api.createTaskDeliverable(forTask, {
          title: cleanTitle,
          kind: formKind,
          status: formStatus,
          summary: formSummary.trim(),
          artifact_path: formArtifactPath.trim(),
          content_md: formContentMd,
        });
        if (!mountedRef.current || taskIdRef.current !== forTask) return;
        setDetailCache((prev) => ({ ...prev, [created.id]: { status: "loaded", data: created } }));
        savingRef.current = false;
        setSaving(false);
        setEditorModal(null);
        toast.success("已新建交付物");
        onMutated?.();
        void loadDeliverables({ silent: true, force: true });
      } else {
        const targetId = editorModal.item.id;
        const updated = await api.updateDeliverable(targetId, {
          title: cleanTitle,
          kind: formKind,
          status: formStatus,
          summary: formSummary.trim(),
          artifact_path: formArtifactPath.trim(),
          content_md: formContentMd,
        });
        if (!mountedRef.current || taskIdRef.current !== forTask) return;
        setItems((prev) => prev.map((row) => (row.id === targetId ? { ...row, ...updated } : row)));
        setDetailCache((prev) => ({
          ...prev,
          [targetId]: {
            status: "loaded",
            data: {
              ...updated,
              content_md: updated.content_md ?? formContentMd,
            },
          },
        }));
        savingRef.current = false;
        setSaving(false);
        setEditorModal(null);
        toast.success("已更新交付物");
        onMutated?.();
      }
    } catch (err) {
      if (!mountedRef.current || taskIdRef.current !== forTask) return;
      setFormError(err instanceof Error ? err.message : "保存失败");
    } finally {
      mutatingCountRef.current = Math.max(0, mutatingCountRef.current - 1);
      if (mountedRef.current && taskIdRef.current === forTask) {
        savingRef.current = false;
        setSaving(false);
      }
    }
  };

  const confirmDelete = async () => {
    if (!deleteTarget || deletingRef.current) return;
    const target = deleteTarget;
    const forTask = taskId;
    deletingRef.current = true;
    setDeleting(true);
    mutatingCountRef.current += 1;
    loadSeqRef.current += 1;
    listAbortRef.current?.abort();
    listAbortRef.current = null;

    try {
      await api.deleteDeliverable(target.id);
      if (!mountedRef.current || taskIdRef.current !== forTask) return;
      loadSeqRef.current += 1;
      setItems((prev) => prev.filter((row) => row.id !== target.id));
      setExpandedIds((prev) => {
        if (!prev.has(target.id)) return prev;
        const next = new Set(prev);
        next.delete(target.id);
        return next;
      });
      setDetailCache((prev) => {
        if (!(target.id in prev)) return prev;
        const next = { ...prev };
        delete next[target.id];
        return next;
      });
      setDeleteTarget(null);
      toast.success("已删除交付物");
      onMutated?.();
    } catch (err) {
      if (!mountedRef.current || taskIdRef.current !== forTask) return;
      toast.error(`删除失败：${err instanceof Error ? err.message : "未知错误"}`);
    } finally {
      mutatingCountRef.current = Math.max(0, mutatingCountRef.current - 1);
      if (mountedRef.current && taskIdRef.current === forTask) {
        deletingRef.current = false;
        setDeleting(false);
      }
    }
  };

  const openFilePreview = (wsPath: string, displayPath: string, canJumpWorkspace: boolean) => {
    const forTask = taskId;
    const seq = ++previewSeqRef.current;
    setPreview({
      wsPath,
      displayPath,
      canJumpWorkspace,
      loading: true,
      file: null,
      error: "",
      rawMode: false,
    });
    api
      .workspaceRead(wsPath)
      .then((file) => {
        if (!mountedRef.current || taskIdRef.current !== forTask || previewSeqRef.current !== seq) return;
        setPreview((cur) => (cur && cur.wsPath === wsPath ? { ...cur, loading: false, file, error: "" } : cur));
      })
      .catch((err) => {
        if (!mountedRef.current || taskIdRef.current !== forTask || previewSeqRef.current !== seq) return;
        setPreview((cur) =>
          cur && cur.wsPath === wsPath
            ? {
                ...cur,
                loading: false,
                file: null,
                error: err instanceof Error ? err.message : "读取产物文件失败",
              }
            : cur,
        );
      });
  };

  const downloadArtifact = (wsPath: string) => {
    void api.workspaceDownload(wsPath).catch((err) => {
      toast.error(`下载失败：${err instanceof Error ? err.message : "未知错误"}`);
    });
  };

  const hasFilters = kindFilter !== "all" || statusFilter !== "all" || Boolean(debouncedQuery);

  let submitButtonLabel = editorModal?.mode === "edit" ? "保存修改" : "创建";
  if (saving) {
    submitButtonLabel = "保存中…";
  }

  let listContent: React.ReactNode;
  if (loading && items.length === 0) {
    listContent = (
      <Card>
        <CardContent className="flex flex-col items-center justify-center gap-2 py-14 text-sm text-muted-foreground">
          <Spinner className="size-5" />
          正在加载交付物…
        </CardContent>
      </Card>
    );
  } else if (items.length === 0) {
    listContent = (
      <Card>
        <CardContent className="flex flex-col items-center justify-center gap-3 py-14 text-center">
          <PackageCheckIcon className="size-8 text-muted-foreground/40" />
          <div className="flex flex-col gap-1">
            <p className="text-sm font-medium">{hasFilters ? "没有符合筛选条件的交付物" : "暂无交付物"}</p>
            <p className="text-xs text-muted-foreground">
              {hasFilters
                ? "尝试调整类型、状态或搜索关键词。"
                : "执行器完成阶段产出后会自动登记交付物，您也可以点击右上角手动新建。"}
            </p>
          </div>
          {hasFilters ? (
            <Button
              size="sm"
              variant="outline"
              onClick={() => {
                setKindFilter("all");
                setStatusFilter("all");
                setSearchInput("");
              }}
            >
              清除筛选
            </Button>
          ) : (
            <Button size="sm" variant="outline" onClick={openCreateModal}>
              <PlusIcon className="size-3.5" />
              新建交付物
            </Button>
          )}
        </CardContent>
      </Card>
    );
  } else {
    listContent = (
      <div className="flex flex-col gap-2.5">
        {items.map((item) => {
          const expanded = expandedIds.has(item.id);
          const detailEntry = detailCache[item.id];
          const kMeta = kindMeta(item.kind);
          const sMeta = statusMeta(item.status);
          const wsPath = taskArtifactWorkspacePath(item.task_id || taskId, item.artifact_path);
          const canJumpToWorkspace = Boolean(wsPath && !item.inherited && onJumpWorkspace);
          const isStatusBusy = statusBusyIds.has(item.id);

          let detailBody: React.ReactNode = null;
          if (expanded) {
            if (!detailEntry || detailEntry.status === "loading") {
              detailBody = (
                <div className="flex items-center gap-2 py-4 text-xs text-muted-foreground">
                  <Spinner className="size-3.5" />
                  正在加载交付物详情…
                </div>
              );
            } else if (detailEntry.status === "error") {
              detailBody = (
                <div className="flex items-center justify-between gap-3 py-2 text-xs text-destructive">
                  <span>加载详情失败：{detailEntry.error}</span>
                  <Button size="sm" variant="outline" onClick={() => void fetchDetail(item.id)}>
                    重试
                  </Button>
                </div>
              );
            } else {
              const detailWsPath = taskArtifactWorkspacePath(
                detailEntry.data.task_id || taskId,
                detailEntry.data.artifact_path,
              );
              const detailCanJump = Boolean(detailWsPath && !item.inherited && onJumpWorkspace);
              detailBody = (
                <div className="flex flex-col gap-3">
                  {detailEntry.data.artifact_path && (
                    <div className="flex flex-wrap items-center gap-2 text-xs">
                      <span className="text-muted-foreground">产物路径：</span>
                      <code className="rounded bg-muted px-1.5 py-0.5 font-mono">{detailEntry.data.artifact_path}</code>
                      {detailEntry.data.artifact_exists === false && (
                        <Badge
                          variant="outline"
                          className="border-amber-500/30 bg-amber-500/10 text-amber-600 dark:text-amber-400"
                        >
                          文件未在工作区找到
                        </Badge>
                      )}
                      {detailWsPath && (
                        <div className="flex items-center gap-1.5">
                          <Button
                            size="sm"
                            variant="outline"
                            className="h-6 px-2 text-xs"
                            onClick={() =>
                              openFilePreview(detailWsPath, detailEntry.data.artifact_path, detailCanJump)
                            }
                          >
                            <EyeIcon className="size-3" />
                            预览文件
                          </Button>
                          <Button
                            size="sm"
                            variant="outline"
                            className="h-6 px-2 text-xs"
                            onClick={() => downloadArtifact(detailWsPath)}
                          >
                            <DownloadIcon className="size-3" />
                            下载文件
                          </Button>
                        </div>
                      )}
                    </div>
                  )}

                  {detailEntry.data.content_md?.trim() ? (
                    <div className="max-h-[50vh] overflow-auto rounded-md border bg-background p-3">
                      <Markdown text={detailEntry.data.content_md} />
                    </div>
                  ) : (
                    <p className="text-xs text-muted-foreground">暂无 Markdown 正文内容。</p>
                  )}
                </div>
              );
            }
          }

          return (
            <Card key={item.id} className="gap-0 overflow-hidden py-0">
              <div className="flex flex-wrap items-start gap-3 px-4 py-3 hover:bg-accent/25">
                <button
                  type="button"
                  onClick={() => toggleExpand(item)}
                  className="flex min-w-0 flex-1 items-start gap-2.5 text-left"
                >
                  <ChevronRightIcon
                    className={cn(
                      "mt-0.5 size-4 shrink-0 text-muted-foreground transition-transform",
                      expanded && "rotate-90",
                    )}
                  />
                  <div className="flex min-w-0 flex-1 flex-col gap-1.5">
                    <div className="flex flex-wrap items-center gap-1.5">
                      <Badge variant="outline" className={cn("shrink-0", kMeta.badgeClass)}>
                        {kMeta.label}
                      </Badge>
                      {item.inherited && (
                        <Badge variant="outline" className="shrink-0">
                          继承
                        </Badge>
                      )}
                      <span className="min-w-0 break-words text-sm font-medium">{item.title}</span>
                    </div>

                    {item.summary && (
                      <p className="line-clamp-2 break-words text-xs text-muted-foreground">{item.summary}</p>
                    )}

                    <div className="flex flex-wrap items-center gap-x-3 gap-y-1 text-xs text-muted-foreground">
                      {item.worker && (
                        <span className="inline-flex items-center gap-1 rounded bg-muted px-1.5 py-0.5 font-mono text-[11px]">
                          <UserIcon className="size-3" />
                          {item.worker}
                        </span>
                      )}
                      {item.artifact_path && (
                        <code
                          className="inline-flex max-w-xs items-center gap-1 truncate rounded bg-muted px-1.5 py-0.5 font-mono text-[11px] text-foreground/80"
                          title={item.artifact_path}
                        >
                          <FileCodeIcon className="size-3 shrink-0" />
                          <span className="truncate">{item.artifact_path}</span>
                        </code>
                      )}
                      <span>{fmtDateTime(item.updated_at || item.created_at)}</span>
                    </div>
                  </div>
                </button>

                {/* Right controls (kept outside expand button so selects/links/buttons don't nest) */}
                <div className="flex shrink-0 flex-wrap items-center gap-1.5">
                  {item.inherited && item.source_task_id && (
                    <Button asChild size="sm" variant="ghost" className="h-7 px-2 text-xs">
                      <Link href={`/function/tasks/detail?id=${encodeURIComponent(item.source_task_id)}`}>
                        来源 #{item.source_task_id}
                        <ExternalLinkIcon className="size-3" />
                      </Link>
                    </Button>
                  )}

                  {wsPath && (
                    <>
                      <Button
                        size="sm"
                        variant="outline"
                        className="h-7 px-2 text-xs"
                        title="预览工作区产物文件"
                        onClick={() => openFilePreview(wsPath, item.artifact_path, canJumpToWorkspace)}
                      >
                        <EyeIcon className="size-3.5" />
                        预览
                      </Button>
                      <Button
                        size="icon"
                        variant="ghost"
                        className="size-7"
                        title="下载产物文件"
                        onClick={() => downloadArtifact(wsPath)}
                      >
                        <DownloadIcon className="size-3.5" />
                      </Button>
                      {canJumpToWorkspace && (
                        <Button
                          size="icon"
                          variant="ghost"
                          className="size-7"
                          title="在工作区文件中查看"
                          onClick={() => onJumpWorkspace?.(wsPath)}
                        >
                          <FolderOpenIcon className="size-3.5" />
                        </Button>
                      )}
                    </>
                  )}

                  {item.inherited ? (
                    <Badge variant="outline" className={cn("shrink-0", sMeta.badgeClass)}>
                      {sMeta.label}
                    </Badge>
                  ) : (
                    <>
                      <Select
                        value={item.status}
                        disabled={isStatusBusy}
                        onValueChange={(v) => void handleStatusChange(item, v as DeliverableStatus)}
                      >
                        <SelectTrigger
                          size="sm"
                          className="h-7 w-24 shrink-0 border-none px-1 shadow-none focus-visible:ring-0"
                          aria-label="修改交付物状态"
                        >
                          <Badge variant="outline" className={cn("shrink-0", sMeta.badgeClass)}>
                            {isStatusBusy ? <Spinner className="size-3" /> : null}
                            {sMeta.label}
                          </Badge>
                        </SelectTrigger>
                        <SelectContent position="popper" align="end">
                          <SelectGroup>
                            {DELIVERABLE_STATUSES.map((st) => (
                              <SelectItem key={st} value={st}>
                                {DELIVERABLE_STATUS_META[st].label}
                              </SelectItem>
                            ))}
                          </SelectGroup>
                        </SelectContent>
                      </Select>

                      <Button
                        size="icon"
                        variant="ghost"
                        className="size-7"
                        title="编辑交付物"
                        onClick={() => openEditModal(item)}
                      >
                        <PencilIcon className="size-3.5" />
                      </Button>
                      <Button
                        size="icon"
                        variant="ghost"
                        className="size-7 text-destructive hover:text-destructive"
                        title="删除交付物"
                        onClick={() => setDeleteTarget(item)}
                      >
                        <Trash2Icon className="size-3.5" />
                      </Button>
                    </>
                  )}
                </div>
              </div>

              {expanded && <div className="border-t bg-muted/20 px-4 py-3">{detailBody}</div>}
            </Card>
          );
        })}
      </div>
    );
  }

  let editorBody: React.ReactNode = null;
  if (editorModal?.mode === "edit" && editorModal.loadingDetail) {
    editorBody = (
      <div className="flex items-center justify-center gap-2 py-10 text-sm text-muted-foreground">
        <Spinner className="size-4" />
        正在加载完整交付物内容…
      </div>
    );
  } else if (editorModal?.mode === "edit" && editorModal.detailError) {
    editorBody = (
      <div className="flex flex-col items-center justify-center gap-3 py-8 text-center">
        <p className="text-sm text-destructive">加载失败：{editorModal.detailError}</p>
        <Button size="sm" variant="outline" onClick={() => void loadEditDetail(editorModal.item)}>
          重试加载
        </Button>
      </div>
    );
  } else if (editorModal) {
    editorBody = (
      <form onSubmit={(e) => void submitEditor(e)} className="flex flex-col gap-3.5">
        <div className="flex flex-col gap-1.5">
          <Label htmlFor="deliverable-title">
            标题 <span className="text-destructive">*</span>
          </Label>
          <Input
            id="deliverable-title"
            value={formTitle}
            onChange={(e) => setFormTitle(e.target.value)}
            placeholder="例如：竞品架构对比分析报告"
            disabled={saving}
            required
          />
        </div>

        <div className="grid grid-cols-1 gap-3 sm:grid-cols-2">
          <div className="flex flex-col gap-1.5">
            <Label htmlFor="deliverable-kind">类型</Label>
            <Select value={formKind} onValueChange={(v) => setFormKind(v as DeliverableKind)} disabled={saving}>
              <SelectTrigger id="deliverable-kind" className="w-full">
                <SelectValue />
              </SelectTrigger>
              <SelectContent position="popper">
                <SelectGroup>
                  {DELIVERABLE_KINDS.map((k) => (
                    <SelectItem key={k} value={k}>
                      {DELIVERABLE_KIND_META[k].label}
                    </SelectItem>
                  ))}
                </SelectGroup>
              </SelectContent>
            </Select>
          </div>

          <div className="flex flex-col gap-1.5">
            <Label htmlFor="deliverable-status">状态</Label>
            <Select value={formStatus} onValueChange={(v) => setFormStatus(v as DeliverableStatus)} disabled={saving}>
              <SelectTrigger id="deliverable-status" className="w-full">
                <SelectValue />
              </SelectTrigger>
              <SelectContent position="popper">
                <SelectGroup>
                  {DELIVERABLE_STATUSES.map((s) => (
                    <SelectItem key={s} value={s}>
                      {DELIVERABLE_STATUS_META[s].label}
                    </SelectItem>
                  ))}
                </SelectGroup>
              </SelectContent>
            </Select>
          </div>
        </div>

        <div className="flex flex-col gap-1.5">
          <Label htmlFor="deliverable-summary">摘要</Label>
          <Input
            id="deliverable-summary"
            value={formSummary}
            onChange={(e) => setFormSummary(e.target.value)}
            placeholder="一句话概括核心结论或产出内容"
            disabled={saving}
          />
        </div>

        <div className="flex flex-col gap-1.5">
          <Label htmlFor="deliverable-artifact-path">产物路径（可选）</Label>
          <Input
            id="deliverable-artifact-path"
            value={formArtifactPath}
            onChange={(e) => setFormArtifactPath(e.target.value)}
            placeholder="相对任务工作区路径，如 outputs/report.md"
            className="font-mono text-xs"
            disabled={saving}
          />
        </div>

        <div className="flex flex-col gap-1.5">
          <Label htmlFor="deliverable-content">正文内容（Markdown，可选）</Label>
          <Textarea
            id="deliverable-content"
            value={formContentMd}
            onChange={(e) => setFormContentMd(e.target.value)}
            placeholder="支持 GitHub 风格 Markdown，用于详细记录结论、代码片段或表格…"
            className="min-h-40 font-mono text-xs leading-relaxed"
            disabled={saving}
          />
        </div>

        {formError && <p className="text-xs text-destructive">{formError}</p>}

        <DialogFooter>
          <Button type="button" variant="outline" onClick={closeEditorModal} disabled={saving}>
            取消
          </Button>
          <Button type="submit" disabled={saving || !formTitle.trim()}>
            {saving && <Spinner data-icon="inline-start" />}
            {submitButtonLabel}
          </Button>
        </DialogFooter>
      </form>
    );
  }

  let previewBody: React.ReactNode = null;
  if (preview) {
    if (preview.loading) {
      previewBody = (
        <div className="flex flex-1 flex-col items-center justify-center gap-2 p-8 text-sm text-muted-foreground">
          <Spinner className="size-5" />
          正在读取文件…
        </div>
      );
    } else if (preview.error) {
      previewBody = (
        <div className="flex flex-1 flex-col items-center justify-center gap-3 p-8 text-center">
          <p className="text-sm text-destructive">{preview.error}</p>
          <Button
            size="sm"
            variant="outline"
            onClick={() => openFilePreview(preview.wsPath, preview.displayPath, preview.canJumpWorkspace)}
          >
            重试
          </Button>
        </div>
      );
    } else if (preview.file && (preview.file.binary || preview.file.too_large)) {
      previewBody = (
        <div className="flex flex-1 flex-col items-center justify-center gap-3 p-8 text-center">
          <p className="text-sm text-muted-foreground">
            {preview.file.too_large
              ? "文件过大，不支持在线预览，请下载查看。"
              : "二进制文件，不支持在线预览，请下载查看。"}
          </p>
          <Button variant="outline" onClick={() => downloadArtifact(preview.wsPath)}>
            <DownloadIcon />
            下载文件
          </Button>
        </div>
      );
    } else {
      previewBody = (
        <div className="min-h-0 flex-1 overflow-auto p-4">
          {isMarkdownPath(preview.wsPath) && !preview.rawMode ? (
            <Markdown text={preview.file?.content ?? ""} />
          ) : (
            <pre className="whitespace-pre-wrap break-words rounded-md border bg-muted/20 p-3 font-mono text-xs leading-relaxed">
              {preview.file?.content ?? ""}
            </pre>
          )}
        </div>
      );
    }
  }

  return (
    <div className="flex flex-col gap-4">
      {/* Filters & actions bar */}
      <div className="flex flex-wrap items-center gap-2">
        <Select value={kindFilter} onValueChange={setKindFilter}>
          <SelectTrigger size="sm" className="w-32">
            <SelectValue placeholder="全部类型" />
          </SelectTrigger>
          <SelectContent position="popper">
            <SelectGroup>
              <SelectItem value="all">全部类型</SelectItem>
              {DELIVERABLE_KINDS.map((k) => (
                <SelectItem key={k} value={k}>
                  {DELIVERABLE_KIND_META[k].label}
                </SelectItem>
              ))}
            </SelectGroup>
          </SelectContent>
        </Select>

        <Select value={statusFilter} onValueChange={setStatusFilter}>
          <SelectTrigger size="sm" className="w-32">
            <SelectValue placeholder="全部状态" />
          </SelectTrigger>
          <SelectContent position="popper">
            <SelectGroup>
              <SelectItem value="all">全部状态</SelectItem>
              {DELIVERABLE_STATUSES.map((s) => (
                <SelectItem key={s} value={s}>
                  {DELIVERABLE_STATUS_META[s].label}
                </SelectItem>
              ))}
            </SelectGroup>
          </SelectContent>
        </Select>

        <div className="relative min-w-48 flex-1 sm:max-w-xs">
          <SearchIcon className="pointer-events-none absolute top-1/2 left-2.5 size-3.5 -translate-y-1/2 text-muted-foreground" />
          <Input
            value={searchInput}
            onChange={(e) => setSearchInput(e.target.value)}
            placeholder="搜索标题或摘要…"
            className="h-8 pr-7 pl-8 text-sm"
          />
          {searchInput && (
            <button
              type="button"
              aria-label="清空搜索"
              onClick={() => setSearchInput("")}
              className="absolute top-1/2 right-2 -translate-y-1/2 rounded p-0.5 text-muted-foreground hover:text-foreground"
            >
              <XIcon className="size-3.5" />
            </button>
          )}
        </div>

        <div className="ml-auto flex items-center gap-2">
          <Button
            size="sm"
            variant="outline"
            onClick={() => void loadDeliverables({ silent: false, force: true })}
            disabled={loading}
          >
            <RefreshCwIcon className={cn("size-3.5", (loading || refreshing) && "animate-spin")} />
            刷新
          </Button>
          <Button size="sm" onClick={openCreateModal}>
            <PlusIcon className="size-3.5" />
            新建交付物
          </Button>
        </div>
      </div>

      {/* Error banner */}
      {loadError && (
        <div className="flex items-center justify-between gap-3 rounded-lg border border-destructive/40 bg-destructive/5 px-4 py-3 text-sm">
          <div className="flex items-center gap-2 text-destructive">
            <AlertCircleIcon className="size-4 shrink-0" />
            <span>加载交付物失败：{loadError}</span>
          </div>
          <Button size="sm" variant="outline" onClick={() => void loadDeliverables({ silent: false, force: true })}>
            重试
          </Button>
        </div>
      )}

      {/* Deliverables list */}
      {listContent}

      {/* Create / Edit Dialog */}
      <Dialog
        open={editorModal !== null}
        onOpenChange={(open) => {
          if (!open) closeEditorModal();
        }}
      >
        <DialogContent className="sm:max-w-xl">
          <DialogHeader>
            <DialogTitle>{editorModal?.mode === "edit" ? "编辑交付物" : "新建交付物"}</DialogTitle>
            <DialogDescription>
              {editorModal?.mode === "edit"
                ? "修改交付物的元信息、产物路径或 Markdown 正文内容。"
                : "手动登记任务阶段成果或产物路径，方便后续验收与归档。"}
            </DialogDescription>
          </DialogHeader>
          {editorBody}
        </DialogContent>
      </Dialog>

      {/* Delete confirmation AlertDialog */}
      <AlertDialog
        open={deleteTarget !== null}
        onOpenChange={(open) => {
          if (!open && !deletingRef.current) {
            setDeleteTarget(null);
          }
        }}
      >
        <AlertDialogContent>
          <AlertDialogHeader>
            <AlertDialogTitle>删除交付物？</AlertDialogTitle>
            <AlertDialogDescription>
              确定删除交付物「{deleteTarget?.title}」？此操作会移除交付物记录，不会删除任务工作区中的磁盘文件。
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
              {deleting && <Spinner data-icon="inline-start" />}
              {deleting ? "删除中…" : "确认删除"}
            </AlertDialogAction>
          </AlertDialogFooter>
        </AlertDialogContent>
      </AlertDialog>

      {/* Workspace artifact preview Sheet */}
      <Sheet
        open={preview !== null}
        onOpenChange={(open) => {
          if (!open) {
            previewSeqRef.current += 1;
            setPreview(null);
          }
        }}
      >
        <SheetContent side="right" className="flex w-full flex-col gap-0 p-0 sm:max-w-2xl">
          {preview && (
            <>
              <SheetHeader className="border-b p-4">
                <SheetTitle className="flex items-center gap-2 truncate font-mono text-sm">
                  <FileTextIcon className="size-4 shrink-0" />
                  <span className="truncate" title={preview.wsPath}>
                    {preview.displayPath || preview.wsPath}
                  </span>
                </SheetTitle>
                <div className="flex items-center justify-between gap-2 text-xs text-muted-foreground">
                  <span className="truncate font-mono">{preview.wsPath}</span>
                  {preview.file && <span className="shrink-0">{fmtSize(preview.file.size)}</span>}
                </div>
              </SheetHeader>

              {previewBody}

              <SheetFooter className="flex-row items-center justify-between border-t p-3">
                <div>
                  {preview.file && !preview.file.binary && !preview.file.too_large && isMarkdownPath(preview.wsPath) && (
                    <Button
                      size="sm"
                      variant="ghost"
                      onClick={() => setPreview((cur) => (cur ? { ...cur, rawMode: !cur.rawMode } : cur))}
                    >
                      <CodeIcon className="size-3.5" />
                      {preview.rawMode ? "渲染视图" : "源码视图"}
                    </Button>
                  )}
                </div>
                <div className="flex items-center gap-2">
                  {preview.canJumpWorkspace && onJumpWorkspace && (
                    <Button
                      size="sm"
                      variant="outline"
                      onClick={() => {
                        const target = preview.wsPath;
                        previewSeqRef.current += 1;
                        setPreview(null);
                        onJumpWorkspace(target);
                      }}
                    >
                      <FolderOpenIcon className="size-3.5" />
                      在工作区打开
                    </Button>
                  )}
                  <Button size="sm" variant="outline" onClick={() => downloadArtifact(preview.wsPath)}>
                    <DownloadIcon className="size-3.5" />
                    下载
                  </Button>
                </div>
              </SheetFooter>
            </>
          )}
        </SheetContent>
      </Sheet>
    </div>
  );
}
