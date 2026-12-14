"use client";

import * as React from "react";

import {
  AlertCircleIcon,
  CodeIcon,
  DownloadIcon,
  EyeIcon,
  FileIcon,
  FolderIcon,
  FolderOpenIcon,
  FolderPlusIcon,
  HardDriveIcon,
  RefreshCwIcon,
  SaveIcon,
  Trash2Icon,
  UploadIcon,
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
import { Sheet, SheetContent, SheetFooter, SheetHeader, SheetTitle } from "@/components/ui/sheet";
import { Spinner } from "@/components/ui/spinner";
import { Table, TableBody, TableCell, TableHead, TableHeader, TableRow } from "@/components/ui/table";
import { Textarea } from "@/components/ui/textarea";
import { api } from "@/lib/api";
import type { WorkspaceEntry, WorkspaceFile } from "@/lib/types";
import { cn } from "@/lib/utils";

type EditState = {
  file: WorkspaceFile;
  content: string;
  dirty: boolean;
  saving: boolean;
  previewMd: boolean;
};

type DiscardAction = { type: "close" } | { type: "open"; path: string };

function fmtSize(n: number): string {
  if (n < 1024) return `${n} B`;
  if (n < 1024 * 1024) return `${(n / 1024).toFixed(1)} KB`;
  if (n < 1024 * 1024 * 1024) return `${(n / 1024 / 1024).toFixed(1)} MB`;
  return `${(n / 1024 / 1024 / 1024).toFixed(1)} GB`;
}

function fmtTime(ms: number): string {
  if (!Number.isFinite(ms) || ms <= 0) return "—";
  return new Date(ms).toLocaleString("zh-CN", {
    year: "2-digit",
    month: "2-digit",
    day: "2-digit",
    hour: "2-digit",
    minute: "2-digit",
  });
}

function isMarkdownFile(path: string): boolean {
  return /\.(md|markdown|mdx)$/i.test(path.trim());
}

function isNotFoundError(err: unknown): boolean {
  const msg = err instanceof Error ? err.message : String(err ?? "");
  return msg.includes("路径不存在") || msg.includes("不存在") || /\b404\b/.test(msg) || /not\s*found/i.test(msg);
}

/**
 * Clamps any candidate workspace path strictly inside `rootPath` (`tasks/${taskId}`).
 * Any path traversal or path outside `rootPath` falls back to `rootPath`.
 */
function clampToRoot(rootPath: string, candidate?: string | null): string {
  if (!candidate) return rootPath;
  const normalized = candidate.trim().replace(/\\/g, "/").replace(/^\/+|\/+$/g, "");
  if (!normalized) return rootPath;
  const segments = normalized.split("/");
  if (segments.some((s) => !s || s === "." || s === "..")) return rootPath;
  if (normalized === rootPath || normalized.startsWith(`${rootPath}/`)) {
    return normalized;
  }
  return rootPath;
}

function isStrictlyBelowRoot(rootPath: string, candidate: string): boolean {
  const clamped = clampToRoot(rootPath, candidate);
  return clamped.startsWith(`${rootPath}/`);
}

function toRelativeDisplay(rootPath: string, fullPath: string): string {
  if (fullPath === rootPath) return "";
  if (fullPath.startsWith(`${rootPath}/`)) return fullPath.slice(rootPath.length + 1);
  return fullPath;
}

function parentDirWithinRoot(rootPath: string, fullPath: string): string {
  const clamped = clampToRoot(rootPath, fullPath);
  if (clamped === rootPath) return rootPath;
  const idx = clamped.lastIndexOf("/");
  if (idx <= rootPath.length) return rootPath;
  return clampToRoot(rootPath, clamped.slice(0, idx));
}

function isValidFolderName(name: string): boolean {
  const trimmed = name.trim();
  if (!trimmed || trimmed === "." || trimmed === "..") return false;
  return !/[\\/\0]/.test(trimmed);
}

export function TaskWorkspaceTab({
  taskId,
  initialTargetPath,
  onInitialTargetConsumed,
}: {
  taskId: string;
  initialTargetPath?: string | null;
  onInitialTargetConsumed?: () => void;
}) {
  const rootPath = `tasks/${taskId}`;

  const [path, setPath] = React.useState(rootPath);
  const [entries, setEntries] = React.useState<WorkspaceEntry[]>([]);
  const [loading, setLoading] = React.useState(true);
  const [dirMissing, setDirMissing] = React.useState(false);
  const [loadError, setLoadError] = React.useState("");

  // File editor Sheet state
  const [edit, setEdit] = React.useState<EditState | null>(null);
  const [fileLoadingPath, setFileLoadingPath] = React.useState<string | null>(null);
  const [discardAction, setDiscardAction] = React.useState<DiscardAction | null>(null);

  // Mkdir dialog state
  const [mkdirOpen, setMkdirOpen] = React.useState(false);
  const [mkdirName, setMkdirName] = React.useState("");
  const [mkdirError, setMkdirError] = React.useState("");
  const [mkdirBusy, setMkdirBusy] = React.useState(false);

  // Upload state
  const [uploading, setUploading] = React.useState(false);

  // Delete AlertDialog state
  const [deleteTarget, setDeleteTarget] = React.useState<WorkspaceEntry | null>(null);
  const [deleting, setDeleting] = React.useState(false);

  const uploadRef = React.useRef<HTMLInputElement>(null);
  const mountedRef = React.useRef(true);
  const taskIdRef = React.useRef(taskId);
  const rootPathRef = React.useRef(rootPath);
  const pathRef = React.useRef(path);
  const dirMissingRef = React.useRef(dirMissing);
  const listSeqRef = React.useRef(0);
  const fileSeqRef = React.useRef(0);
  const mkdirBusyRef = React.useRef(false);
  const uploadingRef = React.useRef(false);
  const deletingRef = React.useRef(false);

  React.useEffect(() => {
    mountedRef.current = true;
    return () => {
      mountedRef.current = false;
    };
  }, []);

  React.useEffect(() => {
    pathRef.current = path;
  }, [path]);

  React.useEffect(() => {
    dirMissingRef.current = dirMissing;
  }, [dirMissing]);

  const loadDir = React.useCallback(
    async (rawTarget: string): Promise<WorkspaceEntry[] | null> => {
      const forTask = taskId;
      const scopedRoot = `tasks/${forTask}`;
      const target = clampToRoot(scopedRoot, rawTarget);
      const seq = ++listSeqRef.current;

      setLoading(true);
      setLoadError("");

      try {
        const res = await api.workspaceList(target);
        if (!mountedRef.current || taskIdRef.current !== forTask || listSeqRef.current !== seq) return null;
        const resolvedPath = clampToRoot(scopedRoot, res?.path ?? target);
        const list = (Array.isArray(res?.entries) ? res.entries : []).filter((entry) =>
          isStrictlyBelowRoot(scopedRoot, entry.path),
        );
        setPath(resolvedPath);
        setEntries(list);
        setDirMissing(false);
        setLoadError("");
        return list;
      } catch (err) {
        if (!mountedRef.current || taskIdRef.current !== forTask || listSeqRef.current !== seq) return null;
        if (isNotFoundError(err)) {
          if (target === scopedRoot) {
            setPath(scopedRoot);
            setEntries([]);
            setDirMissing(true);
            setLoadError("");
            return [];
          }
          // Subdirectory disappeared; return cleanly to task workspace root.
          toast.info("目录不存在，已返回工作区根目录");
          return loadDir(scopedRoot);
        }
        setLoadError(err instanceof Error ? err.message : "读取工作区目录失败");
        return null;
      } finally {
        if (mountedRef.current && taskIdRef.current === forTask && listSeqRef.current === seq) {
          setLoading(false);
        }
      }
    },
    [taskId],
  );

  const openFileAtPath = React.useCallback(
    (rawFilePath: string) => {
      const forTask = taskId;
      const scopedRoot = `tasks/${forTask}`;
      if (!isStrictlyBelowRoot(scopedRoot, rawFilePath)) {
        toast.error("只能打开当前任务工作区内的文件");
        return;
      }
      const targetPath = clampToRoot(scopedRoot, rawFilePath);
      const seq = ++fileSeqRef.current;
      setFileLoadingPath(targetPath);

      api
        .workspaceRead(targetPath)
        .then((file) => {
          if (!mountedRef.current || taskIdRef.current !== forTask || fileSeqRef.current !== seq) return;
          setEdit({
            file,
            content: file.content ?? "",
            dirty: false,
            saving: false,
            previewMd: false,
          });
        })
        .catch((err) => {
          if (!mountedRef.current || taskIdRef.current !== forTask || fileSeqRef.current !== seq) return;
          toast.error(`打开文件失败：${err instanceof Error ? err.message : "未知错误"}`);
        })
        .finally(() => {
          if (mountedRef.current && taskIdRef.current === forTask && fileSeqRef.current === seq) {
            setFileLoadingPath(null);
          }
        });
    },
    [taskId],
  );

  // Reset & initial load when taskId changes.
  React.useEffect(() => {
    const scopedRoot = `tasks/${taskId}`;
    taskIdRef.current = taskId;
    rootPathRef.current = scopedRoot;
    pathRef.current = scopedRoot;
    dirMissingRef.current = false;
    mkdirBusyRef.current = false;
    uploadingRef.current = false;
    deletingRef.current = false;
    fileSeqRef.current += 1;

    setPath(scopedRoot);
    setEntries([]);
    setDirMissing(false);
    setLoadError("");
    setEdit(null);
    setFileLoadingPath(null);
    setDiscardAction(null);
    setMkdirOpen(false);
    setMkdirName("");
    setMkdirError("");
    setMkdirBusy(false);
    setUploading(false);
    setDeleteTarget(null);
    setDeleting(false);

    void loadDir(scopedRoot);
    return () => {
      listSeqRef.current += 1;
      fileSeqRef.current += 1;
    };
  }, [taskId, loadDir]);

  // Handle jump-to-workspace target from DeliverablesTab (strictly scoped to rootPath).
  // Kept separate from the taskId reset effect so clearing `initialTargetPath` via
  // `onInitialTargetConsumed` never resets state or cancels the jump fetch.
  React.useEffect(() => {
    if (!initialTargetPath) return;
    const forTask = taskId;
    const scopedRoot = `tasks/${forTask}`;
    const clamped = clampToRoot(scopedRoot, initialTargetPath);
    onInitialTargetConsumed?.();

    if (clamped === scopedRoot) {
      void loadDir(scopedRoot);
      return;
    }

    const parent = parentDirWithinRoot(scopedRoot, clamped);
    void loadDir(parent).then((list) => {
      if (!mountedRef.current || taskIdRef.current !== forTask || !list) return;
      const matched = list.find((item) => item.path === clamped);
      if (matched?.dir) {
        void loadDir(clamped);
      } else {
        openFileAtPath(clamped);
      }
    });
  }, [initialTargetPath, taskId, loadDir, openFileAtPath, onInitialTargetConsumed]);

  const crumbs = React.useMemo(() => {
    const rel = toRelativeDisplay(rootPath, path);
    const parts = rel ? rel.split("/").filter(Boolean) : [];
    const acc: { name: string; path: string }[] = [{ name: "工作区根", path: rootPath }];
    let cur = rootPath;
    for (const part of parts) {
      cur = `${cur}/${part}`;
      acc.push({ name: part, path: cur });
    }
    return acc;
  }, [rootPath, path]);

  const requestOpenFile = (entry: WorkspaceEntry) => {
    if (edit?.dirty) {
      setDiscardAction({ type: "open", path: entry.path });
      return;
    }
    openFileAtPath(entry.path);
  };

  const requestCloseSheet = () => {
    if (edit?.saving) return;
    if (edit?.dirty) {
      setDiscardAction({ type: "close" });
      return;
    }
    fileSeqRef.current += 1;
    setEdit(null);
    setFileLoadingPath(null);
  };

  const confirmDiscard = () => {
    const action = discardAction;
    setDiscardAction(null);
    if (!action) return;
    if (action.type === "close") {
      fileSeqRef.current += 1;
      setEdit(null);
      setFileLoadingPath(null);
    } else {
      openFileAtPath(action.path);
    }
  };

  const saveFile = () => {
    if (!edit || edit.saving) return;
    const forTask = taskId;
    const submitted = edit.content;
    const filePath = edit.file.path;
    if (!isStrictlyBelowRoot(rootPathRef.current, filePath)) {
      toast.error("禁止写入当前任务工作区之外的路径");
      return;
    }

    setEdit((cur) => (cur && cur.file.path === filePath ? { ...cur, saving: true } : cur));
    api
      .workspaceWrite(filePath, submitted)
      .then(() => {
        if (!mountedRef.current || taskIdRef.current !== forTask) return;
        toast.success("文件已保存");
        setEdit((cur) =>
          cur && cur.file.path === filePath
            ? { ...cur, dirty: cur.content !== submitted, saving: false }
            : cur,
        );
        void loadDir(pathRef.current);
      })
      .catch((err) => {
        if (!mountedRef.current || taskIdRef.current !== forTask) return;
        toast.error(`保存失败：${err instanceof Error ? err.message : "未知错误"}`);
        setEdit((cur) => (cur && cur.file.path === filePath ? { ...cur, saving: false } : cur));
      });
  };

  const doUpload = async (files: FileList | null) => {
    if (!files || files.length === 0 || uploadingRef.current) return;
    const fileArr = Array.from(files);
    const forTask = taskId;
    const targetDir = clampToRoot(rootPathRef.current, pathRef.current);
    uploadingRef.current = true;
    setUploading(true);

    try {
      if (dirMissingRef.current) {
        await api.workspaceMkdir(targetDir);
      }
      const res = await api.workspaceUpload(targetDir, fileArr);
      if (!mountedRef.current || taskIdRef.current !== forTask) return;
      toast.success(`已上传 ${res.uploaded} 个文件`);
      void loadDir(targetDir);
    } catch (err) {
      if (!mountedRef.current || taskIdRef.current !== forTask) return;
      toast.error(`上传失败：${err instanceof Error ? err.message : "未知错误"}`);
    } finally {
      if (uploadRef.current) uploadRef.current.value = "";
      if (mountedRef.current && taskIdRef.current === forTask) {
        uploadingRef.current = false;
        setUploading(false);
      }
    }
  };

  const doMkdir = async (e: React.FormEvent) => {
    e.preventDefault();
    if (mkdirBusyRef.current) return;
    const name = mkdirName.trim();
    if (!isValidFolderName(name)) {
      setMkdirError("文件夹名称不能包含路径分隔符或特殊相对路径");
      return;
    }

    const forTask = taskId;
    const currentDir = clampToRoot(rootPathRef.current, pathRef.current);
    const target = `${currentDir}/${name}`;
    mkdirBusyRef.current = true;
    setMkdirBusy(true);
    setMkdirError("");

    try {
      await api.workspaceMkdir(target);
      if (!mountedRef.current || taskIdRef.current !== forTask) return;
      mkdirBusyRef.current = false;
      setMkdirBusy(false);
      setMkdirOpen(false);
      setMkdirName("");
      toast.success("已创建文件夹");
      void loadDir(currentDir);
    } catch (err) {
      if (!mountedRef.current || taskIdRef.current !== forTask) return;
      setMkdirError(err instanceof Error ? err.message : "创建失败");
    } finally {
      if (mountedRef.current && taskIdRef.current === forTask) {
        mkdirBusyRef.current = false;
        setMkdirBusy(false);
      }
    }
  };

  const confirmDelete = async () => {
    if (!deleteTarget || deletingRef.current) return;
    const target = deleteTarget;
    const forTask = taskId;
    const scopedRoot = rootPathRef.current;
    if (!isStrictlyBelowRoot(scopedRoot, target.path)) {
      toast.error("禁止删除任务工作区根目录或目录外文件");
      setDeleteTarget(null);
      return;
    }

    deletingRef.current = true;
    setDeleting(true);
    try {
      await api.workspaceDelete(target.path);
      if (!mountedRef.current || taskIdRef.current !== forTask) return;
      // If the currently open file was deleted (or inside a deleted directory), close the Sheet.
      setEdit((cur) => {
        if (!cur) return cur;
        const removed =
          cur.file.path === target.path || (target.dir && cur.file.path.startsWith(`${target.path}/`));
        if (removed) {
          fileSeqRef.current += 1;
          return null;
        }
        return cur;
      });
      setDeleteTarget(null);
      toast.success(`已删除${target.dir ? "文件夹" : "文件"}「${target.name}」`);
      void loadDir(pathRef.current);
    } catch (err) {
      if (!mountedRef.current || taskIdRef.current !== forTask) return;
      toast.error(`删除失败：${err instanceof Error ? err.message : "未知错误"}`);
    } finally {
      if (mountedRef.current && taskIdRef.current === forTask) {
        deletingRef.current = false;
        setDeleting(false);
      }
    }
  };

  const downloadFile = (filePath: string) => {
    if (!isStrictlyBelowRoot(rootPathRef.current, filePath)) {
      toast.error("只能下载当前任务工作区内的文件");
      return;
    }
    void api.workspaceDownload(filePath).catch((err) => {
      toast.error(`下载失败：${err instanceof Error ? err.message : "未知错误"}`);
    });
  };

  const openDisplayPath = edit ? toRelativeDisplay(rootPath, edit.file.path) || edit.file.path : "";
  const sheetOpen = edit !== null || fileLoadingPath !== null;

  let sheetBody: React.ReactNode = null;
  if (fileLoadingPath && !edit) {
    sheetBody = (
      <div className="flex flex-1 flex-col items-center justify-center gap-2 p-8 text-sm text-muted-foreground">
        <Spinner className="size-5" />
        正在打开文件…
      </div>
    );
  } else if (edit) {
    sheetBody = (
      <>
        <SheetHeader className="border-b p-4">
          <SheetTitle className="flex items-center gap-2 truncate font-mono text-sm">
            {fileLoadingPath ? <Spinner className="size-4 shrink-0" /> : <FileIcon className="size-4 shrink-0" />}
            <span className="truncate" title={openDisplayPath}>
              {openDisplayPath}
            </span>
          </SheetTitle>
          <div className="flex items-center justify-between gap-2 text-xs text-muted-foreground">
            <span className="truncate font-mono">{edit.file.path}</span>
            <span className="shrink-0">{fmtSize(edit.file.size)}</span>
          </div>
        </SheetHeader>

        {edit.file.binary || edit.file.too_large ? (
          <div className="flex flex-1 flex-col items-center justify-center gap-3 p-8 text-center">
            <p className="text-sm text-muted-foreground">
              {edit.file.too_large ? "文件过大，不支持在线预览/编辑。" : "二进制文件，不支持在线预览/编辑。"}
            </p>
            <Button variant="outline" onClick={() => downloadFile(edit.file.path)}>
              <DownloadIcon />
              下载文件
            </Button>
          </div>
        ) : (
          <>
            <div className="min-h-0 flex-1 overflow-auto p-3">
              {edit.previewMd && isMarkdownFile(edit.file.path) ? (
                <div className="rounded-md border bg-muted/20 p-4">
                  <Markdown text={edit.content} />
                </div>
              ) : (
                <Textarea
                  value={edit.content}
                  onChange={(ev) => setEdit((cur) => (cur ? { ...cur, content: ev.target.value, dirty: true } : cur))}
                  spellCheck={false}
                  className="h-full min-h-[55vh] resize-none font-mono text-xs leading-relaxed"
                />
              )}
            </div>
            <SheetFooter className="flex-row items-center justify-between border-t p-3">
              <div className="flex items-center gap-2">
                <span
                  className={cn(
                    "text-xs",
                    edit.dirty ? "font-medium text-amber-600 dark:text-amber-400" : "text-muted-foreground",
                  )}
                >
                  {edit.dirty ? "未保存的修改" : "已同步"}
                </span>
                {isMarkdownFile(edit.file.path) && (
                  <Button
                    size="sm"
                    variant="ghost"
                    className="h-7 px-2 text-xs"
                    onClick={() => setEdit((cur) => (cur ? { ...cur, previewMd: !cur.previewMd } : cur))}
                  >
                    {edit.previewMd ? (
                      <>
                        <CodeIcon className="size-3.5" />
                        编辑源码
                      </>
                    ) : (
                      <>
                        <EyeIcon className="size-3.5" />
                        预览 Markdown
                      </>
                    )}
                  </Button>
                )}
              </div>
              <div className="flex gap-2">
                <Button variant="outline" size="sm" onClick={() => downloadFile(edit.file.path)}>
                  <DownloadIcon className="size-3.5" />
                  下载
                </Button>
                <Button
                  size="sm"
                  onClick={saveFile}
                  disabled={!edit.dirty || edit.saving || fileLoadingPath !== null}
                >
                  {edit.saving ? <Spinner data-icon="inline-start" /> : <SaveIcon className="size-3.5" />}
                  {edit.saving ? "保存中…" : "保存"}
                </Button>
              </div>
            </SheetFooter>
          </>
        )}
      </>
    );
  }

  return (
    <div className="flex flex-col gap-4">
      {/* Header: relative breadcrumb + actions */}
      <div className="flex flex-wrap items-center justify-between gap-3">
        <div className="flex min-w-0 flex-wrap items-center gap-1 text-sm">
          <HardDriveIcon className="mr-1 size-4 shrink-0 text-muted-foreground" />
          {crumbs.map((c, i) => (
            <React.Fragment key={c.path}>
              {i > 0 && <span className="text-muted-foreground">/</span>}
              <button
                type="button"
                onClick={() => void loadDir(c.path)}
                className={cn(
                  "max-w-[180px] truncate rounded px-1.5 py-0.5 hover:bg-accent",
                  i === crumbs.length - 1 ? "font-medium text-foreground" : "text-muted-foreground",
                )}
                title={c.name}
              >
                {c.name}
              </button>
            </React.Fragment>
          ))}
        </div>

        <div className="flex items-center gap-2">
          <Button
            variant="outline"
            size="sm"
            onClick={() => {
              setMkdirName("");
              setMkdirError("");
              setMkdirOpen(true);
            }}
          >
            <FolderPlusIcon className="size-3.5" />
            新建文件夹
          </Button>
          <Button
            variant="outline"
            size="sm"
            disabled={uploading}
            onClick={() => uploadRef.current?.click()}
          >
            {uploading ? <Spinner data-icon="inline-start" /> : <UploadIcon className="size-3.5" />}
            {uploading ? "上传中…" : "上传文件"}
          </Button>
          <Button
            variant="ghost"
            size="icon"
            className="size-8"
            onClick={() => void loadDir(path)}
            title="刷新"
            aria-label="刷新目录"
          >
            <RefreshCwIcon className={cn("size-4", loading && "animate-spin")} />
          </Button>
          <input
            ref={uploadRef}
            type="file"
            multiple
            className="hidden"
            onChange={(e) => void doUpload(e.target.files)}
          />
        </div>
      </div>

      {/* Error banner */}
      {loadError && (
        <div className="flex items-center justify-between gap-3 rounded-lg border border-destructive/40 bg-destructive/5 px-4 py-3 text-sm">
          <div className="flex items-center gap-2 text-destructive">
            <AlertCircleIcon className="size-4 shrink-0" />
            <span>读取工作区失败：{loadError}</span>
          </div>
          <Button size="sm" variant="outline" onClick={() => void loadDir(path)}>
            重试
          </Button>
        </div>
      )}

      {/* Friendly empty state when tasks/${taskId} has not been created on disk yet */}
      {dirMissing && !loading ? (
        <Card>
          <CardContent className="flex flex-col items-center justify-center gap-3 py-14 text-center">
            <FolderOpenIcon className="size-8 text-muted-foreground/40" />
            <div className="flex flex-col gap-1">
              <p className="text-sm font-medium">任务工作区尚未生成文件</p>
              <p className="text-xs text-muted-foreground">
                目录 <code className="rounded bg-muted px-1 py-0.5 font-mono">{rootPath}</code>{" "}
                将在执行器落盘产物时自动创建，您也可以直接上传资料或新建文件夹。
              </p>
            </div>
            <div className="flex items-center gap-2">
              <Button
                size="sm"
                variant="outline"
                onClick={() => {
                  setMkdirName("");
                  setMkdirError("");
                  setMkdirOpen(true);
                }}
              >
                <FolderPlusIcon className="size-3.5" />
                新建文件夹
              </Button>
              <Button size="sm" variant="outline" disabled={uploading} onClick={() => uploadRef.current?.click()}>
                <UploadIcon className="size-3.5" />
                上传文件
              </Button>
            </div>
          </CardContent>
        </Card>
      ) : (
        <Card>
          <CardContent className="p-0">
            <Table>
              <TableHeader>
                <TableRow>
                  <TableHead>名称</TableHead>
                  <TableHead className="w-28 text-right">大小</TableHead>
                  <TableHead className="w-40">修改时间</TableHead>
                  <TableHead className="w-24 text-right">操作</TableHead>
                </TableRow>
              </TableHeader>
              <TableBody>
                {entries.length === 0 && (
                  <TableRow>
                    <TableCell colSpan={4} className="py-10 text-center text-sm text-muted-foreground">
                      {loading ? "加载中…" : "空目录"}
                    </TableCell>
                  </TableRow>
                )}
                {entries.map((entry) => (
                  <TableRow key={entry.path}>
                    <TableCell>
                      <button
                        type="button"
                        onClick={() => {
                          if (entry.dir) {
                            void loadDir(entry.path);
                          } else {
                            requestOpenFile(entry);
                          }
                        }}
                        className="flex max-w-full items-center gap-2 text-left hover:underline"
                      >
                        {entry.dir ? (
                          <FolderIcon className="size-4 shrink-0 text-blue-500" />
                        ) : (
                          <FileIcon className="size-4 shrink-0 text-muted-foreground" />
                        )}
                        <span className="truncate font-mono text-sm">{entry.name}</span>
                      </button>
                    </TableCell>
                    <TableCell className="text-right font-mono text-xs text-muted-foreground">
                      {entry.dir ? "—" : fmtSize(entry.size)}
                    </TableCell>
                    <TableCell className="text-xs text-muted-foreground">{fmtTime(entry.mtime)}</TableCell>
                    <TableCell>
                      <div className="flex items-center justify-end gap-1">
                        {!entry.dir && (
                          <Button
                            variant="ghost"
                            size="icon"
                            className="size-7"
                            title="下载"
                            aria-label={`下载 ${entry.name}`}
                            onClick={() => downloadFile(entry.path)}
                          >
                            <DownloadIcon className="size-3.5" />
                          </Button>
                        )}
                        <Button
                          variant="ghost"
                          size="icon"
                          className="size-7 text-destructive hover:text-destructive"
                          title="删除"
                          aria-label={`删除 ${entry.name}`}
                          onClick={() => setDeleteTarget(entry)}
                        >
                          <Trash2Icon className="size-3.5" />
                        </Button>
                      </div>
                    </TableCell>
                  </TableRow>
                ))}
              </TableBody>
            </Table>
          </CardContent>
        </Card>
      )}

      {/* File viewer / editor Sheet */}
      <Sheet
        open={sheetOpen}
        onOpenChange={(open) => {
          if (!open) requestCloseSheet();
        }}
      >
        <SheetContent side="right" className="flex w-full flex-col gap-0 p-0 sm:max-w-2xl">
          {sheetBody}
        </SheetContent>
      </Sheet>

      {/* New folder Dialog */}
      <Dialog
        open={mkdirOpen}
        onOpenChange={(open) => {
          if (!open && mkdirBusyRef.current) return;
          setMkdirOpen(open);
          if (!open) {
            setMkdirName("");
            setMkdirError("");
          }
        }}
      >
        <DialogContent className="sm:max-w-sm">
          <DialogHeader>
            <DialogTitle>新建文件夹</DialogTitle>
            <DialogDescription>
              在 <code className="rounded bg-muted px-1 py-0.5 font-mono text-xs">{toRelativeDisplay(rootPath, path) || "工作区根"}</code>{" "}
              下创建子目录。
            </DialogDescription>
          </DialogHeader>
          <form onSubmit={(e) => void doMkdir(e)} className="flex flex-col gap-3">
            <Input
              autoFocus
              value={mkdirName}
              onChange={(e) => {
                setMkdirName(e.target.value);
                if (mkdirError) setMkdirError("");
              }}
              placeholder="文件夹名称，如 reports"
              disabled={mkdirBusy}
            />
            {mkdirError && <p className="text-xs text-destructive">{mkdirError}</p>}
            <DialogFooter>
              <Button
                type="button"
                variant="outline"
                disabled={mkdirBusy}
                onClick={() => {
                  if (!mkdirBusyRef.current) setMkdirOpen(false);
                }}
              >
                取消
              </Button>
              <Button type="submit" disabled={mkdirBusy || !mkdirName.trim()}>
                {mkdirBusy && <Spinner data-icon="inline-start" />}
                {mkdirBusy ? "创建中…" : "创建"}
              </Button>
            </DialogFooter>
          </form>
        </DialogContent>
      </Dialog>

      {/* Delete file / folder confirmation AlertDialog */}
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
            <AlertDialogTitle>删除{deleteTarget?.dir ? "文件夹" : "文件"}？</AlertDialogTitle>
            <AlertDialogDescription>
              确认删除{deleteTarget?.dir ? "目录" : "文件"}「{deleteTarget?.name}」？
              {deleteTarget?.dir ? "该目录下的所有子文件与子目录将被一并删除，且不可撤销。" : "删除后无法恢复。"}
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

      {/* Unsaved changes confirmation AlertDialog */}
      <AlertDialog
        open={discardAction !== null}
        onOpenChange={(open) => {
          if (!open) setDiscardAction(null);
        }}
      >
        <AlertDialogContent>
          <AlertDialogHeader>
            <AlertDialogTitle>放弃未保存的修改？</AlertDialogTitle>
            <AlertDialogDescription>
              当前打开的文件存在尚未保存的更改，继续操作将丢弃这些修改。
            </AlertDialogDescription>
          </AlertDialogHeader>
          <AlertDialogFooter>
            <AlertDialogCancel>继续编辑</AlertDialogCancel>
            <AlertDialogAction variant="destructive" onClick={confirmDiscard}>
              放弃修改
            </AlertDialogAction>
          </AlertDialogFooter>
        </AlertDialogContent>
      </AlertDialog>
    </div>
  );
}
