"use client";

import * as React from "react";

import {
  AlertCircleIcon,
  CheckCircle2Icon,
  DownloadIcon,
  FileUpIcon,
  Loader2Icon,
  ShieldCheckIcon,
  UploadIcon,
} from "lucide-react";
import { toast } from "sonner";

import { Alert, AlertDescription } from "@/components/ui/alert";
import { Badge } from "@/components/ui/badge";
import { Button } from "@/components/ui/button";
import {
  Dialog,
  DialogContent,
  DialogDescription,
  DialogFooter,
  DialogHeader,
  DialogTitle,
} from "@/components/ui/dialog";
import { Label } from "@/components/ui/label";
import { Select, SelectContent, SelectItem, SelectTrigger, SelectValue } from "@/components/ui/select";
import { Switch } from "@/components/ui/switch";
import { Table, TableBody, TableCell, TableHead, TableHeader, TableRow } from "@/components/ui/table";
import { Textarea } from "@/components/ui/textarea";
import { api } from "@/lib/api";
import type {
  PromptImportConflictStrategy,
  PromptPack,
  PromptPackImportResult,
  TaskMode,
} from "@/lib/types";

export interface PromptPackDialogProps {
  openMode: "export" | "import" | null;
  activeMode: TaskMode;
  onClose: () => void;
  onImported: () => void;
}

function formatDateStamp(): string {
  const now = new Date();
  const y = now.getFullYear();
  const m = String(now.getMonth() + 1).padStart(2, "0");
  const d = String(now.getDate()).padStart(2, "0");
  return `${y}${m}${d}`;
}

function downloadJsonFile(data: unknown, filename: string) {
  const blob = new Blob([JSON.stringify(data, null, 2)], { type: "application/json;charset=utf-8" });
  const url = URL.createObjectURL(blob);
  const a = document.createElement("a");
  a.href = url;
  a.download = filename;
  document.body.appendChild(a);
  a.click();
  a.remove();
  globalThis.setTimeout(() => URL.revokeObjectURL(url), 1000);
}

function statusBadgeMeta(status: string): { label: string; className: string } {
  switch (status) {
    case "would_create":
      return { label: "将新建", className: "border-blue-500/30 bg-blue-500/10 text-blue-600 dark:text-blue-400" };
    case "created":
      return { label: "已新建", className: "border-emerald-500/30 bg-emerald-500/10 text-emerald-600 dark:text-emerald-400" };
    case "would_update":
      return { label: "将更新", className: "border-amber-500/30 bg-amber-500/10 text-amber-600 dark:text-amber-400" };
    case "updated":
      return { label: "已更新", className: "border-emerald-500/30 bg-emerald-500/10 text-emerald-600 dark:text-emerald-400" };
    case "would_skip":
      return { label: "将跳过", className: "border-muted-foreground/30 bg-muted text-muted-foreground" };
    case "skipped":
      return { label: "已跳过", className: "border-muted-foreground/30 bg-muted text-muted-foreground" };
    case "unchanged":
      return { label: "无变更", className: "border-border bg-muted/40 text-muted-foreground" };
    case "error":
      return { label: "校验错误", className: "border-destructive/40 bg-destructive/10 text-destructive" };
    default:
      return { label: status, className: "border-border text-muted-foreground" };
  }
}

function kindLabel(kind: string): string {
  if (kind === "agent") return "角色";
  if (kind === "judge") return "安全裁判";
  return "场景模板";
}

export function PromptPackDialog({ openMode, activeMode, onClose, onImported }: PromptPackDialogProps) {
  // Export states
  const [exportScope, setExportScope] = React.useState<TaskMode | "all">(activeMode);
  const [includeBuiltins, setIncludeBuiltins] = React.useState(false);
  const [exporting, setExporting] = React.useState(false);

  // Import states
  const [rawJson, setRawJson] = React.useState("");
  const [fileName, setFileName] = React.useState("");
  const [conflictStrategy, setConflictStrategy] = React.useState<PromptImportConflictStrategy>("skip");
  const [includeJudge, setIncludeJudge] = React.useState(true);
  const [parseError, setParseError] = React.useState("");
  const [previewResult, setPreviewResult] = React.useState<PromptPackImportResult | null>(null);
  const [importing, setImporting] = React.useState(false);
  const fileInputRef = React.useRef<HTMLInputElement>(null);
  const reqSeqRef = React.useRef(0);
  const abortRef = React.useRef<AbortController | null>(null);

  React.useEffect(() => {
    if (openMode === "export") {
      setExportScope(activeMode);
      setIncludeBuiltins(false);
    } else if (openMode === "import") {
      setParseError("");
      setPreviewResult(null);
    }
    return () => {
      abortRef.current?.abort();
      reqSeqRef.current += 1;
    };
  }, [openMode, activeMode]);

  async function handleExport() {
    abortRef.current?.abort();
    const ac = new AbortController();
    abortRef.current = ac;
    const seq = ++reqSeqRef.current;
    setExporting(true);
    try {
      const pack = await api.exportPrompts(
        { mode: exportScope, include_builtin_templates: includeBuiltins },
        ac.signal,
      );
      if (seq !== reqSeqRef.current) return;
      const fname = `artex-prompts-${exportScope}-${formatDateStamp()}.json`;
      downloadJsonFile(pack, fname);
      toast.success(`已导出提示词包：${pack.agents.length} 个角色、${pack.templates.length} 个模板`);
      onClose();
    } catch (err) {
      if (seq !== reqSeqRef.current) return;
      if (err instanceof Error && err.name === "AbortError") return;
      toast.error(`导出失败：${err instanceof Error ? err.message : String(err)}`);
    } finally {
      if (seq === reqSeqRef.current) setExporting(false);
    }
  }

  async function handlePickFile(file: File | undefined) {
    if (!file) return;
    if (file.size > 4 * 1024 * 1024) {
      setParseError("文件大小超过 4 MiB 上限，请精简后重试。");
      return;
    }
    try {
      const text = await file.text();
      setFileName(file.name);
      setRawJson(text);
      setParseError("");
      setPreviewResult(null);
    } catch {
      setParseError("读取文件失败，请确认文件编码为 UTF-8 JSON。");
    }
  }

  function parsePackInput(): PromptPack | null {
    const trimmed = rawJson.trim();
    if (!trimmed) {
      setParseError("请上传提示词包 JSON 文件或粘贴 JSON 内容。");
      return null;
    }
    try {
      const parsed = JSON.parse(trimmed) as PromptPack;
      if (!parsed || typeof parsed !== "object" || parsed.schema_version !== 1) {
        setParseError("JSON 缺少合法的 schema_version: 1 字段，请确认文件来自 ARTEX 提示词导出。");
        return null;
      }
      setParseError("");
      return parsed;
    } catch (err) {
      setParseError(`JSON 解析失败：${err instanceof Error ? err.message : String(err)}`);
      return null;
    }
  }

  async function runImport(dryRun: boolean) {
    const pack = parsePackInput();
    if (!pack) return;

    abortRef.current?.abort();
    const ac = new AbortController();
    abortRef.current = ac;
    const seq = ++reqSeqRef.current;
    setImporting(true);

    try {
      const res = await api.importPrompts(
        {
          dry_run: dryRun,
          conflict_strategy: conflictStrategy,
          include_judge: includeJudge,
          pack,
        },
        ac.signal,
      );
      if (seq !== reqSeqRef.current) return;
      setPreviewResult(res);

      if (dryRun) {
        if (res.ok) {
          toast.success("预检完成，未发现阻塞错误，可确认导入。");
        } else {
          toast.warning("预检发现部分条目存在校验错误，请检查下方明细。");
        }
      } else {
        toast.success(
          `导入完成：更新 ${res.summary.agents_applied} 角色，新建 ${res.summary.templates_created} / 更新 ${res.summary.templates_updated} 模板`,
        );
        onImported();
        if (res.ok) {
          setRawJson("");
          setFileName("");
          setPreviewResult(null);
          onClose();
        }
      }
    } catch (err) {
      if (seq !== reqSeqRef.current) return;
      if (err instanceof Error && err.name === "AbortError") return;
      const msg = err instanceof Error ? err.message : String(err);
      setParseError(msg);
      toast.error(`${dryRun ? "预检" : "导入"}失败：${msg}`);
    } finally {
      if (seq === reqSeqRef.current) setImporting(false);
    }
  }

  return (
    <>
      {/* Export Dialog */}
      <Dialog
        open={openMode === "export"}
        onOpenChange={(o) => {
          if (!o) onClose();
        }}
      >
        <DialogContent className="sm:max-w-lg">
          <DialogHeader>
            <DialogTitle className="flex items-center gap-2">
              <DownloadIcon className="size-4" />
              导出提示词包
            </DialogTitle>
            <DialogDescription>
              导出版本化 JSON 提示词包（schema_version=1），包含系统提示词、收尾提示词、安全裁判词与场景模板。
            </DialogDescription>
          </DialogHeader>

          <div className="grid gap-4 py-2">
            <div className="grid gap-1.5">
              <Label htmlFor="export-scope">导出范围</Label>
              <Select value={exportScope} onValueChange={(v) => setExportScope(v as TaskMode | "all")}>
                <SelectTrigger id="export-scope">
                  <SelectValue />
                </SelectTrigger>
                <SelectContent>
                  <SelectItem value={activeMode}>
                    仅当前模式（{activeMode === "general" ? "通用工作模式" : "安全渗透模式"}）
                  </SelectItem>
                  <SelectItem value={activeMode === "general" ? "security" : "general"}>
                    另一模式（{activeMode === "general" ? "安全渗透模式" : "通用工作模式"}）
                  </SelectItem>
                  <SelectItem value="all">全部双模式（通用工作 + 安全渗透 + 共享自定义角色）</SelectItem>
                </SelectContent>
              </Select>
            </div>

            <div className="flex items-center justify-between gap-3 rounded-lg border p-3">
              <div className="grid gap-0.5">
                <Label htmlFor="export-builtins" className="text-sm">
                  包含未修改的内置场景模板
                </Label>
                <span className="text-muted-foreground text-xs">
                  关闭时仅导出自定义模板及已修改过的内置模板，导出包更精简。
                </span>
              </div>
              <Switch id="export-builtins" checked={includeBuiltins} onCheckedChange={setIncludeBuiltins} />
            </div>
          </div>

          <DialogFooter>
            <Button type="button" variant="outline" onClick={onClose} disabled={exporting}>
              取消
            </Button>
            <Button
              type="button"
              disabled={exporting}
              onClick={() => {
                void handleExport();
              }}
            >
              {exporting ? <Loader2Icon className="size-3.5 animate-spin" /> : <DownloadIcon className="size-3.5" />}
              导出 JSON
            </Button>
          </DialogFooter>
        </DialogContent>
      </Dialog>

      {/* Import Dialog */}
      <Dialog
        open={openMode === "import"}
        onOpenChange={(o) => {
          if (!o) onClose();
        }}
      >
        <DialogContent className="flex max-h-[88vh] flex-col gap-0 p-0 sm:max-w-3xl">
          <DialogHeader className="border-b px-6 py-4">
            <DialogTitle className="flex items-center gap-2">
              <UploadIcon className="size-4" />
              导入提示词包
            </DialogTitle>
            <DialogDescription>
              先执行「预检校验」检查 Go 模板语法与命名冲突（不写入数据库），确认无误后再执行正式导入。
            </DialogDescription>
          </DialogHeader>

          <div className="grid flex-1 gap-4 overflow-y-auto px-6 py-4">
            <div className="flex flex-wrap items-center justify-between gap-2">
              <div className="flex items-center gap-2">
                <input
                  ref={fileInputRef}
                  type="file"
                  accept=".json,application/json"
                  className="hidden"
                  onChange={(e) => {
                    const file = e.target.files?.[0];
                    void handlePickFile(file);
                    e.target.value = "";
                  }}
                />
                <Button
                  type="button"
                  size="sm"
                  variant="outline"
                  onClick={() => fileInputRef.current?.click()}
                >
                  <FileUpIcon className="size-3.5" />
                  选择 JSON 文件
                </Button>
                {fileName && (
                  <Badge variant="secondary" className="font-mono text-[11px]">
                    {fileName}
                  </Badge>
                )}
              </div>

              {rawJson && (
                <Button
                  type="button"
                  size="sm"
                  variant="ghost"
                  className="h-7 text-xs text-muted-foreground"
                  onClick={() => {
                    setRawJson("");
                    setFileName("");
                    setPreviewResult(null);
                    setParseError("");
                  }}
                >
                  清空内容
                </Button>
              )}
            </div>

            <Textarea
              rows={7}
              className="font-mono text-xs"
              value={rawJson}
              onChange={(e) => {
                setRawJson(e.target.value);
                setPreviewResult(null);
                if (parseError) setParseError("");
              }}
              placeholder='粘贴由 ARTEX 导出的 JSON（包含 "schema_version": 1, "agents": [...], "templates": [...]）'
            />

            <div className="grid gap-3 rounded-lg border bg-muted/20 p-3 sm:grid-cols-2">
              <div className="grid gap-1.5">
                <Label htmlFor="import-conflict" className="text-xs">
                  同名模板冲突策略
                </Label>
                <Select
                  value={conflictStrategy}
                  onValueChange={(v) => {
                    setConflictStrategy(v as PromptImportConflictStrategy);
                    setPreviewResult(null);
                  }}
                >
                  <SelectTrigger id="import-conflict" className="h-8 text-xs">
                    <SelectValue />
                  </SelectTrigger>
                  <SelectContent>
                    <SelectItem value="skip">跳过同名模板（skip · 安全默认）</SelectItem>
                    <SelectItem value="overwrite">覆盖同名模板（overwrite）</SelectItem>
                    <SelectItem value="rename">保留原模板并重命名导入（rename）</SelectItem>
                  </SelectContent>
                </Select>
              </div>

              <div className="flex items-center justify-between gap-3 rounded-md border bg-background px-3 py-2">
                <div className="grid gap-0.5">
                  <Label htmlFor="import-judge" className="text-xs">
                    同时导入安全裁判提示词
                  </Label>
                  <span className="text-[11px] text-muted-foreground">保留现有启停与模型配置，仅更新提示词</span>
                </div>
                <Switch
                  id="import-judge"
                  checked={includeJudge}
                  onCheckedChange={(v) => {
                    setIncludeJudge(v);
                    setPreviewResult(null);
                  }}
                />
              </div>
            </div>

            {parseError && (
              <Alert variant="destructive">
                <AlertCircleIcon className="size-4" />
                <AlertDescription className="text-xs">{parseError}</AlertDescription>
              </Alert>
            )}

            {previewResult && (
              <div className="flex flex-col gap-3 rounded-lg border p-3">
                <div className="flex flex-wrap items-center justify-between gap-2">
                  <div className="flex items-center gap-2 text-sm font-medium">
                    {previewResult.ok ? (
                      <CheckCircle2Icon className="size-4 text-emerald-500" />
                    ) : (
                      <AlertCircleIcon className="size-4 text-destructive" />
                    )}
                    <span>{previewResult.dry_run ? "预检预览结果" : "导入执行结果"}</span>
                  </div>
                  <div className="flex flex-wrap gap-1.5 text-[11px] tabular-nums">
                    <Badge variant="outline">角色更新 {previewResult.summary.agents_applied}</Badge>
                    <Badge variant="outline">角色无变更 {previewResult.summary.agents_unchanged}</Badge>
                    <Badge variant="outline">模板新建 {previewResult.summary.templates_created}</Badge>
                    <Badge variant="outline">模板更新 {previewResult.summary.templates_updated}</Badge>
                    <Badge variant="outline">跳过 {previewResult.summary.agents_skipped + previewResult.summary.templates_skipped}</Badge>
                    {(previewResult.summary.agents_failed > 0 || previewResult.summary.templates_failed > 0) && (
                      <Badge variant="destructive">
                        失败 {previewResult.summary.agents_failed + previewResult.summary.templates_failed}
                      </Badge>
                    )}
                    {previewResult.summary.judge_updated && (
                      <Badge variant="secondary">含安全裁判更新</Badge>
                    )}
                  </div>
                </div>

                <div className="max-h-60 overflow-auto rounded-md border">
                  <Table>
                    <TableHeader>
                      <TableRow>
                        <TableHead className="w-24 text-xs">类型</TableHead>
                        <TableHead className="text-xs">标识 / 名称</TableHead>
                        <TableHead className="w-24 text-xs">模式</TableHead>
                        <TableHead className="w-24 text-xs">动作</TableHead>
                        <TableHead className="text-xs">说明</TableHead>
                      </TableRow>
                    </TableHeader>
                    <TableBody>
                      {previewResult.items.length === 0 ? (
                        <TableRow>
                          <TableCell colSpan={5} className="py-4 text-center text-muted-foreground text-xs">
                            提示词包中无可处理条目
                          </TableCell>
                        </TableRow>
                      ) : (
                        previewResult.items.map((item, i) => {
                          const badge = statusBadgeMeta(item.status);
                          return (
                            <TableRow key={`${item.kind}-${item.key}-${item.mode ?? "all"}-${i}`}>
                              <TableCell className="text-xs">{kindLabel(item.kind)}</TableCell>
                              <TableCell className="font-mono text-xs">{item.key}</TableCell>
                              <TableCell className="text-xs text-muted-foreground">{item.mode ?? "全局"}</TableCell>
                              <TableCell>
                                <Badge variant="outline" className={`px-1.5 py-0 text-[10px] ${badge.className}`}>
                                  {badge.label}
                                </Badge>
                              </TableCell>
                              <TableCell className="text-xs text-muted-foreground">{item.message ?? "—"}</TableCell>
                            </TableRow>
                          );
                        })
                      )}
                    </TableBody>
                  </Table>
                </div>
              </div>
            )}
          </div>

          <DialogFooter className="border-t px-6 py-3">
            <Button type="button" variant="outline" onClick={onClose} disabled={importing}>
              取消
            </Button>
            <Button
              type="button"
              variant="secondary"
              disabled={importing || !rawJson.trim()}
              onClick={() => {
                void runImport(true);
              }}
            >
              {importing ? <Loader2Icon className="size-3.5 animate-spin" /> : <ShieldCheckIcon className="size-3.5" />}
              预检校验
            </Button>
            <Button
              type="button"
              disabled={importing || !rawJson.trim() || !previewResult?.dry_run}
              onClick={() => {
                void runImport(false);
              }}
            >
              {importing ? <Loader2Icon className="size-3.5 animate-spin" /> : <UploadIcon className="size-3.5" />}
              确认导入
            </Button>
          </DialogFooter>
        </DialogContent>
      </Dialog>
    </>
  );
}
