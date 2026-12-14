"use client";

import * as React from "react";

import { useRouter } from "next/navigation";

import {
  CopyIcon,
  FilesIcon,
  Loader2Icon,
  MessageSquarePlusIcon,
  PencilIcon,
  PlusIcon,
  RotateCcwIcon,
  SearchIcon,
  SparklesIcon,
  TargetIcon,
  Trash2Icon,
  XIcon,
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
import { Card, CardContent, CardDescription, CardFooter, CardHeader, CardTitle } from "@/components/ui/card";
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
import { Select, SelectContent, SelectItem, SelectTrigger, SelectValue } from "@/components/ui/select";
import { Textarea } from "@/components/ui/textarea";
import { api } from "@/lib/api";
import type { PromptTemplate, PromptTemplateInput, TaskMode } from "@/lib/types";
import { cn } from "@/lib/utils";

interface CategoryOption {
  value: string;
  label: string;
}

const GENERAL_CATEGORIES: CategoryOption[] = [
  { value: "engineering", label: "研发工程" },
  { value: "research", label: "深度调研" },
  { value: "data", label: "数据分析" },
  { value: "monitoring", label: "持续巡检" },
  { value: "debugging", label: "排障调试" },
  { value: "documentation", label: "技术文档" },
  { value: "custom", label: "自定义" },
];

const SECURITY_CATEGORIES: CategoryOption[] = [
  { value: "web", label: "Web 评估" },
  { value: "api", label: "API 审计" },
  { value: "code_audit", label: "源码审计" },
  { value: "asset_recon", label: "暴露面梳理" },
  { value: "retest", label: "修复复测" },
  { value: "custom", label: "自定义" },
];

function categoriesForMode(mode: TaskMode): CategoryOption[] {
  return mode === "general" ? GENERAL_CATEGORIES : SECURITY_CATEGORIES;
}

function categoryLabel(mode: TaskMode, cat: string): string {
  const list = categoriesForMode(mode);
  return list.find((c) => c.value === cat)?.label ?? cat;
}

function parseTagInput(raw: string): string[] {
  const seen = new Set<string>();
  const out: string[] = [];
  for (const part of raw.split(/[,，\n]+/)) {
    const t = part.trim();
    if (!t) continue;
    const key = t.toLowerCase();
    if (seen.has(key)) continue;
    seen.add(key);
    out.push(t.slice(0, 32));
    if (out.length >= 16) break;
  }
  return out;
}

interface TemplateEditorDialogProps {
  open: boolean;
  defaultMode: TaskMode;
  editing: PromptTemplate | null;
  onOpenChange: (open: boolean) => void;
  onSaved: () => void;
}

function TemplateEditorDialog({
  open,
  defaultMode,
  editing,
  onOpenChange,
  onSaved,
}: TemplateEditorDialogProps) {
  const [mode, setMode] = React.useState<TaskMode>(defaultMode);
  const [name, setName] = React.useState("");
  const [categorySelect, setCategorySelect] = React.useState("custom");
  const [customCategory, setCustomCategory] = React.useState("");
  const [description, setDescription] = React.useState("");
  const [content, setContent] = React.useState("");
  const [goalHint, setGoalHint] = React.useState("");
  const [tagsText, setTagsText] = React.useState("");
  const [sortOrder, setSortOrder] = React.useState("100");
  const [saving, setSaving] = React.useState(false);

  React.useEffect(() => {
    if (!open) return;
    if (editing) {
      const cats = categoriesForMode(editing.mode);
      const isKnown = cats.some((c) => c.value === editing.category);
      setMode(editing.mode);
      setName(editing.name);
      setCategorySelect(isKnown ? editing.category : "__custom__");
      setCustomCategory(isKnown ? "" : editing.category);
      setDescription(editing.description);
      setContent(editing.content);
      setGoalHint(editing.goal_hint);
      setTagsText((editing.tags ?? []).join(", "));
      setSortOrder(String(editing.sort_order ?? 100));
    } else {
      setMode(defaultMode);
      setName("");
      setCategorySelect(defaultMode === "general" ? "engineering" : "web");
      setCustomCategory("");
      setDescription("");
      setContent("");
      setGoalHint("");
      setTagsText("");
      setSortOrder("100");
    }
  }, [open, editing, defaultMode]);

  const modeCats = categoriesForMode(mode);
  const parsedTags = React.useMemo(() => parseTagInput(tagsText), [tagsText]);
  const resolvedCategory =
    categorySelect === "__custom__" ? customCategory.trim().toLowerCase() || "custom" : categorySelect;

  async function handleSave() {
    const trimmedName = name.trim();
    const trimmedContent = content.trim();
    if (!trimmedName || !trimmedContent) {
      toast.error("请填写模板名称和正文内容");
      return;
    }
    if (!/^[a-z][a-z0-9_-]{0,31}$/.test(resolvedCategory)) {
      toast.error("自定义分类标识须以小写字母开头，仅含小写字母/数字/下划线/连字符");
      return;
    }
    const orderNum = Math.min(100000, Math.max(0, Math.floor(Number(sortOrder) || 100)));
    const payload: PromptTemplateInput = {
      mode,
      category: resolvedCategory,
      name: trimmedName,
      description: description.trim(),
      content: trimmedContent,
      goal_hint: goalHint.trim(),
      tags: parsedTags,
      sort_order: orderNum,
    };

    setSaving(true);
    try {
      if (editing) {
        await api.updatePromptTemplate(editing.id, payload);
        toast.success(`已更新模板「${trimmedName}」`);
      } else {
        await api.createPromptTemplate(payload);
        toast.success(`已创建模板「${trimmedName}」`);
      }
      onOpenChange(false);
      onSaved();
    } catch (err) {
      toast.error(`保存失败：${err instanceof Error ? err.message : String(err)}`);
    } finally {
      setSaving(false);
    }
  }

  return (
    <Dialog open={open} onOpenChange={onOpenChange}>
      <DialogContent className="flex max-h-[88vh] flex-col gap-0 p-0 sm:max-w-2xl">
        <DialogHeader className="border-b px-6 py-4">
          <DialogTitle>{editing ? `编辑场景模板 · ${editing.name}` : "新建场景提示词模板"}</DialogTitle>
          <DialogDescription>
            保存后可在「提示词管理」一键应用到新任务或对话草稿，也可随提示词包导出备份。
          </DialogDescription>
        </DialogHeader>

        <div className="grid flex-1 gap-4 overflow-y-auto px-6 py-4">
          <div className="grid gap-4 sm:grid-cols-2">
            <div className="grid gap-1.5">
              <Label htmlFor="tpl-name">模板名称 *</Label>
              <Input
                id="tpl-name"
                value={name}
                onChange={(e) => setName(e.target.value)}
                placeholder="如：微服务接口性能剖析"
                maxLength={120}
              />
            </div>

            <div className="grid gap-1.5">
              <Label htmlFor="tpl-mode">适用工作模式</Label>
              <Select
                value={mode}
                disabled={Boolean(editing?.is_builtin)}
                onValueChange={(v) => {
                  const next = v as TaskMode;
                  setMode(next);
                  const nextCats = categoriesForMode(next);
                  if (!nextCats.some((c) => c.value === categorySelect) && categorySelect !== "__custom__") {
                    setCategorySelect(nextCats[0]?.value ?? "custom");
                  }
                }}
              >
                <SelectTrigger id="tpl-mode">
                  <SelectValue />
                </SelectTrigger>
                <SelectContent>
                  <SelectItem value="general">通用工作模式</SelectItem>
                  <SelectItem value="security">安全渗透模式</SelectItem>
                </SelectContent>
              </Select>
              {editing?.is_builtin && (
                <span className="text-muted-foreground text-[11px]">内置模板不可切换所属模式</span>
              )}
            </div>
          </div>

          <div className="grid gap-4 sm:grid-cols-3">
            <div className="grid gap-1.5 sm:col-span-2">
              <Label htmlFor="tpl-cat">场景分类</Label>
              <div className="flex gap-2">
                <Select value={categorySelect} onValueChange={setCategorySelect}>
                  <SelectTrigger id="tpl-cat" className="w-44 shrink-0">
                    <SelectValue />
                  </SelectTrigger>
                  <SelectContent>
                    {modeCats.map((c) => (
                      <SelectItem key={c.value} value={c.value}>
                        {c.label}
                      </SelectItem>
                    ))}
                    <SelectItem value="__custom__">其他自定义标识…</SelectItem>
                  </SelectContent>
                </Select>
                {categorySelect === "__custom__" && (
                  <Input
                    value={customCategory}
                    onChange={(e) => setCustomCategory(e.target.value)}
                    placeholder="小写 slug，如 perf_audit"
                    className="font-mono text-xs"
                  />
                )}
              </div>
            </div>

            <div className="grid gap-1.5">
              <Label htmlFor="tpl-sort">排序权重</Label>
              <Input
                id="tpl-sort"
                type="number"
                min={0}
                max={100000}
                value={sortOrder}
                onChange={(e) => setSortOrder(e.target.value)}
              />
            </div>
          </div>

          <div className="grid gap-1.5">
            <Label htmlFor="tpl-desc">简短说明</Label>
            <Input
              id="tpl-desc"
              value={description}
              onChange={(e) => setDescription(e.target.value)}
              placeholder="一句话说明适用场景与预期产出"
              maxLength={600}
            />
          </div>

          <div className="grid gap-1.5">
            <div className="flex items-center justify-between">
              <Label htmlFor="tpl-content">提示词正文 *</Label>
              <span className="text-muted-foreground text-[11px] tabular-nums">{content.length} 字符</span>
            </div>
            <Textarea
              id="tpl-content"
              rows={9}
              className="font-mono text-xs leading-relaxed"
              value={content}
              onChange={(e) => setContent(e.target.value)}
              placeholder="输入结构化任务说明或对话提示词正文，可用 [待填写：...] 标注待补全槽位"
            />
          </div>

          <div className="grid gap-1.5">
            <Label htmlFor="tpl-goal">目标建议（应用到新任务时自动回填「任务目标」）</Label>
            <Textarea
              id="tpl-goal"
              rows={2}
              className="text-xs"
              value={goalHint}
              onChange={(e) => setGoalHint(e.target.value)}
              placeholder="如：完成功能实现并通过全量测试与静态检查，输出验收报告"
            />
          </div>

          <div className="grid gap-1.5">
            <Label htmlFor="tpl-tags">标签（逗号分隔，最多 16 个）</Label>
            <Input
              id="tpl-tags"
              value={tagsText}
              onChange={(e) => setTagsText(e.target.value)}
              placeholder="如：研发, 架构, 回归测试"
            />
            {parsedTags.length > 0 && (
              <div className="flex flex-wrap gap-1 pt-0.5">
                {parsedTags.map((tag) => (
                  <Badge key={tag} variant="secondary" className="px-1.5 py-0 text-[10px]">
                    #{tag}
                  </Badge>
                ))}
              </div>
            )}
          </div>
        </div>

        <DialogFooter className="border-t px-6 py-3">
          <Button type="button" variant="outline" onClick={() => onOpenChange(false)} disabled={saving}>
            取消
          </Button>
          <Button
            type="button"
            disabled={saving || !name.trim() || !content.trim()}
            onClick={() => {
              void handleSave();
            }}
          >
            {saving && <Loader2Icon className="mr-1.5 size-3.5 animate-spin" />}
            {editing ? "保存修改" : "创建模板"}
          </Button>
        </DialogFooter>
      </DialogContent>
    </Dialog>
  );
}

export interface TemplateLibraryPanelProps {
  mode: TaskMode;
  onTemplatesChanged: () => void;
}

export function TemplateLibraryPanel({ mode, onTemplatesChanged }: TemplateLibraryPanelProps) {
  const router = useRouter();
  const [templates, setTemplates] = React.useState<PromptTemplate[]>([]);
  const [modeTags, setModeTags] = React.useState<string[]>([]);
  const [loading, setLoading] = React.useState(true);
  const [error, setError] = React.useState("");

  const [category, setCategory] = React.useState("");
  const [selectedTag, setSelectedTag] = React.useState("");
  const [searchInput, setSearchInput] = React.useState("");
  const [debouncedQuery, setDebouncedQuery] = React.useState("");

  const [editorOpen, setEditorOpen] = React.useState(false);
  const [editingTemplate, setEditingTemplate] = React.useState<PromptTemplate | null>(null);
  const [deleteTarget, setDeleteTarget] = React.useState<PromptTemplate | null>(null);
  const [resetTarget, setResetTarget] = React.useState<PromptTemplate | null>(null);
  const [busyId, setBusyId] = React.useState<number | null>(null);

  const reqSeqRef = React.useRef(0);
  const abortRef = React.useRef<AbortController | null>(null);

  // Debounce search query.
  React.useEffect(() => {
    const t = globalThis.setTimeout(() => {
      setDebouncedQuery(searchInput.trim());
    }, 250);
    return () => globalThis.clearTimeout(t);
  }, [searchInput]);

  const loadTemplates = React.useCallback(() => {
    abortRef.current?.abort();
    const ac = new AbortController();
    abortRef.current = ac;
    const seq = ++reqSeqRef.current;
    setLoading(true);
    setError("");

    api
      .promptTemplates(
        {
          mode,
          category: category || undefined,
          tag: selectedTag || undefined,
          q: debouncedQuery || undefined,
        },
        ac.signal,
      )
      .then((list) => {
        if (seq !== reqSeqRef.current) return;
        setTemplates(list);
        if (!category && !selectedTag && !debouncedQuery) {
          const tagSet = new Set<string>();
          for (const item of list) {
            for (const tg of item.tags ?? []) tagSet.add(tg);
          }
          setModeTags([...tagSet]);
        }
      })
      .catch((err) => {
        if (seq !== reqSeqRef.current) return;
        if (err instanceof Error && err.name === "AbortError") return;
        setError(err instanceof Error ? err.message : String(err));
      })
      .finally(() => {
        if (seq === reqSeqRef.current) setLoading(false);
      });
  }, [mode, category, selectedTag, debouncedQuery]);

  // Fetch filtered templates with AbortController + monotonic seq guard.
  React.useEffect(() => {
    loadTemplates();
    return () => {
      abortRef.current?.abort();
      reqSeqRef.current += 1;
    };
  }, [loadTemplates]);

  const categories = categoriesForMode(mode);

  function triggerReload() {
    loadTemplates();
    onTemplatesChanged();
  }

  async function handleCopy(tpl: PromptTemplate) {
    try {
      await navigator.clipboard.writeText(tpl.content);
      toast.success(`已复制「${tpl.name}」提示词正文`);
    } catch {
      toast.error("复制到剪贴板失败，请检查浏览器权限");
    }
  }

  async function handleDuplicate(tpl: PromptTemplate) {
    setBusyId(tpl.id);
    try {
      const dup = await api.duplicatePromptTemplate(tpl.id);
      toast.success(`已复制为「${dup.name}」`);
      triggerReload();
    } catch (err) {
      toast.error(`复制失败：${err instanceof Error ? err.message : String(err)}`);
    } finally {
      setBusyId(null);
    }
  }

  async function confirmDelete() {
    if (!deleteTarget) return;
    const target = deleteTarget;
    setBusyId(target.id);
    try {
      await api.deletePromptTemplate(target.id);
      toast.success(`已删除模板「${target.name}」`);
      setDeleteTarget(null);
      triggerReload();
    } catch (err) {
      toast.error(`删除失败：${err instanceof Error ? err.message : String(err)}`);
    } finally {
      setBusyId(null);
    }
  }

  async function confirmReset() {
    if (!resetTarget) return;
    const target = resetTarget;
    setBusyId(target.id);
    try {
      await api.resetPromptTemplate(target.id);
      toast.success(`已恢复「${target.name}」为${mode === "security" ? "原版默认" : "内置默认"}`);
      setResetTarget(null);
      triggerReload();
    } catch (err) {
      toast.error(`恢复默认失败：${err instanceof Error ? err.message : String(err)}`);
    } finally {
      setBusyId(null);
    }
  }

  const hasFilters = Boolean(category || selectedTag || searchInput.trim());

  return (
    <div className="flex flex-col gap-4">
      {/* Toolbar */}
      <div className="flex flex-col gap-3 rounded-lg border bg-card p-4">
        <div className="flex flex-wrap items-center justify-between gap-2">
          <div className="relative min-w-[240px] flex-1 max-w-md">
            <SearchIcon className="pointer-events-none absolute top-1/2 left-2.5 size-3.5 -translate-y-1/2 text-muted-foreground" />
            <Input
              value={searchInput}
              onChange={(e) => setSearchInput(e.target.value)}
              placeholder={`搜索${mode === "general" ? "通用工作" : "安全渗透"}场景模板名称、描述或正文…`}
              className="h-8 pl-8 pr-8 text-xs"
            />
            {searchInput && (
              <button
                type="button"
                aria-label="清空搜索"
                onClick={() => setSearchInput("")}
                className="absolute top-1/2 right-2 -translate-y-1/2 text-muted-foreground hover:text-foreground"
              >
                <XIcon className="size-3.5" />
              </button>
            )}
          </div>

          <div className="flex items-center gap-2">
            {hasFilters && (
              <Button
                type="button"
                size="sm"
                variant="ghost"
                className="h-8 text-xs"
                onClick={() => {
                  setCategory("");
                  setSelectedTag("");
                  setSearchInput("");
                  setDebouncedQuery("");
                }}
              >
                重置筛选
              </Button>
            )}
            <Button
              type="button"
              size="sm"
              className="h-8"
              onClick={() => {
                setEditingTemplate(null);
                setEditorOpen(true);
              }}
            >
              <PlusIcon className="size-3.5" />
              新建模板
            </Button>
          </div>
        </div>

        {/* Category pills */}
        <div className="flex flex-wrap items-center gap-1.5">
          <button
            type="button"
            onClick={() => setCategory("")}
            className={cn(
              "rounded-md border px-2.5 py-1 text-xs transition-colors",
              category === ""
                ? "border-primary bg-primary text-primary-foreground"
                : "border-border bg-background text-muted-foreground hover:bg-muted",
            )}
          >
            全部分类
          </button>
          {categories.map((cat) => (
            <button
              key={cat.value}
              type="button"
              onClick={() => setCategory(category === cat.value ? "" : cat.value)}
              className={cn(
                "rounded-md border px-2.5 py-1 text-xs transition-colors",
                category === cat.value
                  ? "border-primary bg-primary text-primary-foreground"
                  : "border-border bg-background text-muted-foreground hover:bg-muted",
              )}
            >
              {cat.label}
            </button>
          ))}
        </div>

        {/* Tag chips */}
        {modeTags.length > 0 && (
          <div className="flex flex-wrap items-center gap-1.5 border-t pt-2.5">
            <span className="mr-1 text-[11px] text-muted-foreground">标签筛选：</span>
            {modeTags.map((tg) => (
              <button
                key={tg}
                type="button"
                onClick={() => setSelectedTag(selectedTag === tg ? "" : tg)}
                className={cn(
                  "rounded-full border px-2 py-0.5 text-[11px] transition-colors",
                  selectedTag === tg
                    ? "border-primary bg-primary/10 font-medium text-primary"
                    : "border-border/70 bg-muted/30 text-muted-foreground hover:bg-muted",
                )}
              >
                #{tg}
              </button>
            ))}
          </div>
        )}
      </div>

      {/* Error or loading or grid */}
      {error && (
        <div className="rounded-lg border border-destructive/30 bg-destructive/5 px-4 py-3 text-destructive text-xs">
          加载场景模板失败：{error}
        </div>
      )}

      {loading ? (
        <div className="flex items-center justify-center gap-2 py-16 text-muted-foreground text-sm">
          <Loader2Icon className="size-4 animate-spin" />
          正在加载模板库…
        </div>
      ) : templates.length === 0 ? (
        <div className="flex flex-col items-center justify-center gap-2 rounded-lg border border-dashed py-16 text-center">
          <SparklesIcon className="size-6 text-muted-foreground/60" />
          <p className="font-medium text-sm">暂无匹配的场景提示词模板</p>
          <p className="text-muted-foreground text-xs">可调整筛选条件，或点击右上角「新建模板」沉淀团队常用指令。</p>
        </div>
      ) : (
        <div className="grid grid-cols-1 gap-4 md:grid-cols-2 xl:grid-cols-3">
          {templates.map((tpl) => {
            const isBusy = busyId === tpl.id;
            return (
              <Card key={tpl.id} className="flex flex-col justify-between gap-0 overflow-hidden py-0">
                <CardHeader className="gap-2 border-b bg-muted/20 px-4 py-3.5">
                  <div className="flex items-start justify-between gap-2">
                    <CardTitle className="line-clamp-1 text-sm leading-snug">{tpl.name}</CardTitle>
                    <div className="flex shrink-0 items-center gap-1">
                      <Badge variant="outline" className="px-1.5 py-0 text-[10px]">
                        {categoryLabel(tpl.mode, tpl.category)}
                      </Badge>
                      {tpl.is_builtin ? (
                        <Badge variant="secondary" className="px-1.5 py-0 text-[10px]">
                          {tpl.mode === "security" ? "原版内置" : "内置"}
                        </Badge>
                      ) : (
                        <Badge variant="outline" className="border-primary/40 px-1.5 py-0 text-[10px] text-primary">
                          自定义
                        </Badge>
                      )}
                    </div>
                  </div>
                  <CardDescription className="line-clamp-2 min-h-8 text-xs">
                    {tpl.description || "（无简短说明）"}
                  </CardDescription>
                </CardHeader>

                <CardContent className="flex flex-1 flex-col gap-2.5 px-4 py-3.5">
                  <pre className="line-clamp-5 rounded-md border bg-muted/35 p-2.5 font-mono text-[11px] leading-relaxed whitespace-pre-wrap text-foreground/90">
                    {tpl.content}
                  </pre>

                  {tpl.goal_hint && (
                    <div className="rounded-md border border-dashed bg-background px-2.5 py-1.5 text-[11px]">
                      <span className="font-medium text-muted-foreground">目标建议：</span>
                      <span className="text-foreground/90">{tpl.goal_hint}</span>
                    </div>
                  )}

                  {(tpl.tags ?? []).length > 0 && (
                    <div className="flex flex-wrap gap-1 pt-0.5">
                      {tpl.tags.map((tg) => (
                        <Badge key={tg} variant="secondary" className="px-1.5 py-0 text-[10px] font-normal">
                          #{tg}
                        </Badge>
                      ))}
                    </div>
                  )}
                </CardContent>

                <CardFooter className="flex flex-col items-stretch gap-2 border-t bg-muted/10 px-4 py-3">
                  <div className="grid grid-cols-2 gap-2">
                    <Button
                      type="button"
                      size="sm"
                      className="h-8 gap-1 text-xs"
                      onClick={() => {
                        router.push(`/function/tasks?create=1&mode=${tpl.mode}&preset_id=${tpl.id}`);
                      }}
                    >
                      <TargetIcon className="size-3.5" />
                      应用到新任务
                    </Button>
                    <Button
                      type="button"
                      size="sm"
                      variant="secondary"
                      className="h-8 gap-1 text-xs"
                      onClick={() => {
                        router.push(`/chat?preset_id=${tpl.id}`);
                      }}
                    >
                      <MessageSquarePlusIcon className="size-3.5" />
                      应用到对话
                    </Button>
                  </div>

                  <div className="flex items-center justify-between gap-1 pt-0.5">
                    <div className="flex items-center gap-1">
                      <Button
                        type="button"
                        size="sm"
                        variant="ghost"
                        className="h-7 gap-1 px-2 text-xs text-muted-foreground"
                        onClick={() => {
                          void handleCopy(tpl);
                        }}
                      >
                        <CopyIcon className="size-3" />
                        复制正文
                      </Button>
                      <Button
                        type="button"
                        size="sm"
                        variant="ghost"
                        className="h-7 gap-1 px-2 text-xs text-muted-foreground"
                        onClick={() => {
                          setEditingTemplate(tpl);
                          setEditorOpen(true);
                        }}
                      >
                        <PencilIcon className="size-3" />
                        编辑
                      </Button>
                      <Button
                        type="button"
                        size="sm"
                        variant="ghost"
                        disabled={isBusy}
                        className="h-7 gap-1 px-2 text-xs text-muted-foreground"
                        onClick={() => {
                          void handleDuplicate(tpl);
                        }}
                      >
                        <FilesIcon className="size-3" />
                        复制模板
                      </Button>
                    </div>

                    {tpl.is_builtin ? (
                      <Button
                        type="button"
                        size="sm"
                        variant="ghost"
                        disabled={isBusy}
                        className="h-7 gap-1 px-2 text-xs text-muted-foreground hover:text-foreground"
                        onClick={() => setResetTarget(tpl)}
                      >
                        <RotateCcwIcon className="size-3" />
                        恢复默认
                      </Button>
                    ) : (
                      <Button
                        type="button"
                        size="sm"
                        variant="ghost"
                        disabled={isBusy}
                        className="h-7 gap-1 px-2 text-xs text-muted-foreground hover:text-destructive"
                        onClick={() => setDeleteTarget(tpl)}
                      >
                        <Trash2Icon className="size-3" />
                        删除
                      </Button>
                    )}
                  </div>
                </CardFooter>
              </Card>
            );
          })}
        </div>
      )}

      <TemplateEditorDialog
        open={editorOpen}
        defaultMode={mode}
        editing={editingTemplate}
        onOpenChange={setEditorOpen}
        onSaved={triggerReload}
      />

      {/* Delete confirmation */}
      <AlertDialog
        open={Boolean(deleteTarget)}
        onOpenChange={(o) => {
          if (!o) setDeleteTarget(null);
        }}
      >
        <AlertDialogContent>
          <AlertDialogHeader>
            <AlertDialogTitle>删除场景模板「{deleteTarget?.name}」？</AlertDialogTitle>
            <AlertDialogDescription>删除后将无法找回，但不影响已创建的任务或历史对话。</AlertDialogDescription>
          </AlertDialogHeader>
          <AlertDialogFooter>
            <AlertDialogCancel>取消</AlertDialogCancel>
            <AlertDialogAction
              variant="destructive"
              onClick={() => {
                void confirmDelete();
              }}
            >
              确认删除
            </AlertDialogAction>
          </AlertDialogFooter>
        </AlertDialogContent>
      </AlertDialog>

      {/* Reset builtin confirmation */}
      <AlertDialog
        open={Boolean(resetTarget)}
        onOpenChange={(o) => {
          if (!o) setResetTarget(null);
        }}
      >
        <AlertDialogContent>
          <AlertDialogHeader>
            <AlertDialogTitle>
              恢复内置模板「{resetTarget?.name}」为{mode === "security" ? "原版默认" : "内置默认"}？
            </AlertDialogTitle>
            <AlertDialogDescription>
              该模板的名称、分类、描述、正文、目标建议与标签将还原为随版本内置的原始基线内容。
            </AlertDialogDescription>
          </AlertDialogHeader>
          <AlertDialogFooter>
            <AlertDialogCancel>取消</AlertDialogCancel>
            <AlertDialogAction
              onClick={() => {
                void confirmReset();
              }}
            >
              确认恢复
            </AlertDialogAction>
          </AlertDialogFooter>
        </AlertDialogContent>
      </AlertDialog>
    </div>
  );
}
