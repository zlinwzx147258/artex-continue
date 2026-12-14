"use client";

import * as React from "react";

import { BriefcaseIcon, LibraryIcon, PlusIcon, SaveIcon, Settings2Icon, ShieldIcon, Trash2Icon } from "lucide-react";
import { toast } from "sonner";

import { AssetInterceptRulesEditor } from "@/components/asset-intercept-rules-editor";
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
import {
  Combobox,
  ComboboxContent,
  ComboboxEmpty,
  ComboboxInput,
  ComboboxItem,
  ComboboxList,
} from "@/components/ui/combobox";
import { Field, FieldDescription, FieldGroup, FieldLabel } from "@/components/ui/field";
import { Input } from "@/components/ui/input";
import { NativeSelect, NativeSelectOption } from "@/components/ui/native-select";
import { ScrollArea } from "@/components/ui/scroll-area";
import { Sheet, SheetContent, SheetDescription, SheetFooter, SheetHeader, SheetTitle } from "@/components/ui/sheet";
import { Spinner } from "@/components/ui/spinner";
import { Textarea } from "@/components/ui/textarea";
import { api } from "@/lib/api";
import { normalizeTaskMode, TASK_MODE_META } from "@/lib/deliverables";
import type { AssetInterceptRuleInput, TaskCategory, TaskMode, TaskTemplate } from "@/lib/types";
import { cn } from "@/lib/utils";

interface TemplateDraft {
  name: string;
  mode: TaskMode;
  description: string;
  goal: string;
  categoryID: number | null;
  interceptRules: AssetInterceptRuleInput[];
}

// TemplateSeed 是「另存为模板」时从创建表单带入的初值。
type TemplateSeed = Pick<TemplateDraft, "mode" | "description" | "goal" | "categoryID" | "interceptRules">;

interface TaskTemplateManagerProps {
  open: boolean;
  onOpenChange: (open: boolean) => void;
  templates: TaskTemplate[];
  defaultMode: TaskMode;
  seed: TemplateSeed | null;
  onCreated: (template: TaskTemplate) => void;
  onUpdated: (template: TaskTemplate) => void;
  onDeleted: (id: number) => void;
}

const emptyDraft = (mode: TaskMode = "security"): TemplateDraft => ({
  name: "",
  mode,
  description: "",
  goal: "",
  categoryID: null,
  interceptRules: [],
});

function templateDraft(template: TaskTemplate): TemplateDraft {
  return {
    name: template.name,
    mode: normalizeTaskMode(template.mode),
    description: template.description,
    goal: template.goal,
    categoryID: template.category_id ?? null,
    interceptRules: template.intercept_rules ?? [],
  };
}

function TaskTemplateManager({
  open,
  onOpenChange,
  templates,
  defaultMode,
  seed,
  onCreated,
  onUpdated,
  onDeleted,
}: TaskTemplateManagerProps) {
  const [selectedID, setSelectedID] = React.useState<number | null>(null);
  const [draft, setDraft] = React.useState<TemplateDraft>(() => emptyDraft(defaultMode));
  const [saving, setSaving] = React.useState(false);
  const [deleteOpen, setDeleteOpen] = React.useState(false);
  const [deleting, setDeleting] = React.useState(false);
  const [categories, setCategories] = React.useState<TaskCategory[]>([]);
  const wasOpen = React.useRef(false);
  // 每次切换模板、新建模板、编辑表单或开关抽屉时递增版本号，并维护当前选中模板 ref。
  // 请求飞行期间若用户改了选择或继续输入，响应回来时不回写 selectedID/draft，避免覆盖新输入。
  const draftVersionRef = React.useRef(0);
  const selectedIDRef = React.useRef<number | null>(null);

  React.useEffect(() => {
    selectedIDRef.current = selectedID;
  }, [selectedID]);

  React.useEffect(() => {
    if (!open) return;
    let alive = true;
    api
      .taskCategories()
      .then((next) => {
        if (alive) setCategories(next);
      })
      .catch(() => {
        if (alive) setCategories([]);
      });
    return () => {
      alive = false;
    };
  }, [open]);

  React.useEffect(() => {
    if (open !== wasOpen.current) {
      draftVersionRef.current += 1;
    }
    if (open && !wasOpen.current) {
      if (seed) {
        const seedMode = normalizeTaskMode(seed.mode);
        selectedIDRef.current = null;
        setSelectedID(null);
        setDraft({
          name: "",
          mode: seedMode,
          description: seed.description,
          goal: seed.goal,
          categoryID: seed.categoryID,
          interceptRules: seedMode === "general" ? [] : seed.interceptRules,
        });
      } else if (templates[0]) {
        selectedIDRef.current = templates[0].id;
        setSelectedID(templates[0].id);
        setDraft(templateDraft(templates[0]));
      } else {
        selectedIDRef.current = null;
        setSelectedID(null);
        setDraft(emptyDraft(defaultMode));
      }
    }
    wasOpen.current = open;
  }, [defaultMode, open, seed, templates]);

  const handleSheetOpenChange = (nextOpen: boolean) => {
    draftVersionRef.current += 1;
    onOpenChange(nextOpen);
  };

  const selectTemplate = (template: TaskTemplate) => {
    draftVersionRef.current += 1;
    selectedIDRef.current = template.id;
    setSelectedID(template.id);
    setDraft(templateDraft(template));
  };

  const startNew = () => {
    draftVersionRef.current += 1;
    selectedIDRef.current = null;
    setSelectedID(null);
    setDraft(emptyDraft(defaultMode));
  };

  const updateDraft = (field: "name" | "description" | "goal", value: string) => {
    draftVersionRef.current += 1;
    setDraft((current) => ({ ...current, [field]: value }));
  };

  const patchDraft = (patch: Partial<TemplateDraft>) => {
    draftVersionRef.current += 1;
    setDraft((current) => ({ ...current, ...patch }));
  };

  async function save() {
    // 保存与删除必须互斥：两者并发修改同一模板时，晚返回的 update 会把已删除模板
    // 重新插回列表并覆盖 draft，选中项与编辑内容随之错位。
    if (saving || deleting) return;
    const mode = normalizeTaskMode(draft.mode);
    const input = {
      name: draft.name.trim(),
      mode,
      description: draft.description.trim(),
      goal: draft.goal.trim(),
      category_id: draft.categoryID,
      intercept_rules:
        mode === "general"
          ? []
          : draft.interceptRules.map((r) => ({ ...r, pattern: r.pattern.trim() })).filter((r) => r.pattern !== ""),
    };
    if (!input.name || !input.description || !input.goal) {
      toast.error("请填写模板名称、描述和目标");
      return;
    }
    const targetID = selectedID;
    const capturedVersion = draftVersionRef.current;
    setSaving(true);
    try {
      if (targetID == null) {
        const created = await api.createTaskTemplate(input);
        onCreated(created);
        // 请求期间用户切了模板、新建、继续编辑或关闭抽屉：只更新列表，不动 draft/selectedID。
        if (draftVersionRef.current === capturedVersion && selectedIDRef.current === targetID) {
          selectedIDRef.current = created.id;
          setSelectedID(created.id);
          setDraft(templateDraft(created));
        }
        toast.success("模板已创建");
      } else {
        const updated = await api.updateTaskTemplate(targetID, input);
        onUpdated(updated);
        // 同上：期间用户改了选择/内容时不再回写，避免丢失其输入。
        if (draftVersionRef.current === capturedVersion && selectedIDRef.current === targetID) {
          setDraft(templateDraft(updated));
        }
        toast.success("模板已更新");
      }
    } catch (error) {
      toast.error(`保存失败：${(error as Error).message}`);
    } finally {
      setSaving(false);
    }
  }

  async function remove() {
    if (selectedID == null) return;
    // 与 save 互斥，理由同上。
    if (saving || deleting) return;
    const targetID = selectedID;
    const capturedVersion = draftVersionRef.current;
    setDeleting(true);
    try {
      await api.deleteTaskTemplate(targetID);
      onDeleted(targetID);
      if (draftVersionRef.current === capturedVersion && selectedIDRef.current === targetID) {
        const next = templates.find((template) => template.id !== targetID);
        if (next) {
          selectTemplate(next);
        } else {
          startNew();
        }
      }
      setDeleteOpen(false);
      toast.success("模板已删除");
    } catch (error) {
      toast.error(`删除失败：${(error as Error).message}`);
    } finally {
      setDeleting(false);
    }
  }

  let saveLabel = saving ? "保存中" : "保存修改";
  if (!saving && selectedID == null) saveLabel = "创建模板";
  const isGeneralDraft = draft.mode === "general";

  return (
    <>
      <Sheet open={open} onOpenChange={handleSheetOpenChange}>
        <SheetContent className="grid h-full w-full! max-w-none! grid-rows-[auto_minmax(0,1fr)_auto] gap-0 overflow-hidden p-0 sm:w-[48rem]! sm:max-w-[48rem]!">
          <SheetHeader className="border-b px-6 py-5">
            <SheetTitle>任务模板管理</SheetTitle>
            <SheetDescription>
              模板保存运行模式、描述、目标、分类与安全模式拦截/允许规则；修改不会影响已经创建的任务。
            </SheetDescription>
          </SheetHeader>
          <div className="grid min-h-0 overflow-y-auto lg:grid-cols-[15rem_minmax(0,1fr)] lg:overflow-hidden">
            <div className="flex min-h-0 flex-col border-b p-3 lg:border-r lg:border-b-0">
              <Button type="button" variant="outline" className="w-full" onClick={startNew}>
                <PlusIcon data-icon="inline-start" />
                新建模板
              </Button>
              <ScrollArea className="mt-2 max-h-44 lg:max-h-none lg:flex-1">
                <div className="flex flex-col gap-1 pr-2">
                  {templates.length === 0 && (
                    <p className="px-2 py-6 text-center text-muted-foreground text-sm">暂无模板</p>
                  )}
                  {templates.map((template) => {
                    const mode = normalizeTaskMode(template.mode);
                    const modeMeta = TASK_MODE_META[mode];
                    return (
                      <button
                        key={template.id}
                        type="button"
                        className={cn(
                          "min-w-0 rounded-md px-2.5 py-2 text-left transition-colors",
                          selectedID === template.id ? "bg-accent text-accent-foreground" : "hover:bg-accent/50",
                        )}
                        onClick={() => selectTemplate(template)}
                      >
                        <div className="flex min-w-0 items-center justify-between gap-1.5">
                          <span className="truncate font-medium text-sm">{template.name}</span>
                          <Badge
                            variant="outline"
                            className={cn("h-4.5 shrink-0 px-1.5 py-0 font-medium text-[10px]", modeMeta.badgeClass)}
                          >
                            {modeMeta.shortLabel}
                          </Badge>
                        </div>
                        <span className="mt-0.5 block truncate text-muted-foreground text-xs">
                          {template.description}
                        </span>
                      </button>
                    );
                  })}
                </div>
              </ScrollArea>
            </div>
            <ScrollArea className="min-h-0">
              <FieldGroup className="p-6">
                <Field>
                  <FieldLabel>运行模式</FieldLabel>
                  <fieldset
                    aria-label="模板运行模式"
                    className="m-0 grid min-w-0 grid-cols-2 gap-1 rounded-lg border bg-muted/60 p-1 text-xs"
                  >
                    <button
                      type="button"
                      aria-pressed={draft.mode === "general"}
                      onClick={() => patchDraft({ mode: "general" })}
                      className={cn(
                        "flex items-center justify-center gap-1.5 rounded-md px-2.5 py-1.5 font-medium transition-all",
                        draft.mode === "general"
                          ? "bg-background text-blue-600 shadow-xs ring-1 ring-blue-500/25 dark:text-blue-400"
                          : "text-muted-foreground hover:text-foreground",
                      )}
                    >
                      <BriefcaseIcon className="size-3.5 shrink-0" />
                      <span>{TASK_MODE_META.general.label}</span>
                    </button>
                    <button
                      type="button"
                      aria-pressed={draft.mode === "security"}
                      onClick={() => patchDraft({ mode: "security" })}
                      className={cn(
                        "flex items-center justify-center gap-1.5 rounded-md px-2.5 py-1.5 font-medium transition-all",
                        draft.mode === "security"
                          ? "bg-background text-emerald-600 shadow-xs ring-1 ring-emerald-500/25 dark:text-emerald-400"
                          : "text-muted-foreground hover:text-foreground",
                      )}
                    >
                      <ShieldIcon className="size-3.5 shrink-0" />
                      <span>{TASK_MODE_META.security.label}</span>
                    </button>
                  </fieldset>
                  <FieldDescription>
                    应用模板时将自动切换到对应模式；未标注模式的旧模板默认为安全渗透。
                  </FieldDescription>
                </Field>
                <Field>
                  <FieldLabel htmlFor="task-template-name">模板名称</FieldLabel>
                  <Input
                    id="task-template-name"
                    value={draft.name}
                    maxLength={120}
                    placeholder={isGeneralDraft ? "例如：周度技术调研与报告" : "例如：外部 Web 渗透"}
                    onChange={(event) => updateDraft("name", event.target.value)}
                  />
                </Field>
                <Field>
                  <FieldLabel htmlFor="task-template-description">描述</FieldLabel>
                  <Textarea
                    id="task-template-description"
                    className="min-h-28"
                    value={draft.description}
                    placeholder={isGeneralDraft ? "任务背景、输入资料与约束说明" : "测试对象与背景"}
                    onChange={(event) => updateDraft("description", event.target.value)}
                  />
                </Field>
                <Field>
                  <FieldLabel htmlFor="task-template-goal">目标</FieldLabel>
                  <Textarea
                    id="task-template-goal"
                    className="min-h-28"
                    value={draft.goal}
                    placeholder={isGeneralDraft ? "预期里程碑与交付物要求" : "任务需要达成的目标"}
                    onChange={(event) => updateDraft("goal", event.target.value)}
                  />
                </Field>
                <Field>
                  <FieldLabel htmlFor="task-template-category">任务分类</FieldLabel>
                  <NativeSelect
                    id="task-template-category"
                    className="w-full"
                    value={draft.categoryID == null ? "" : String(draft.categoryID)}
                    onChange={(event) =>
                      patchDraft({ categoryID: event.target.value === "" ? null : Number(event.target.value) })
                    }
                  >
                    <NativeSelectOption value="">未分类</NativeSelectOption>
                    {categories.map((c) => (
                      <NativeSelectOption key={c.id} value={String(c.id)}>
                        {c.name}
                      </NativeSelectOption>
                    ))}
                  </NativeSelect>
                  <FieldDescription>应用模板时预填此分类（可再改）。</FieldDescription>
                </Field>
                {!isGeneralDraft && (
                  <Field>
                    <FieldLabel>任务级拦截 / 允许规则</FieldLabel>
                    <AssetInterceptRulesEditor
                      value={draft.interceptRules}
                      onChange={(rules) => patchDraft({ interceptRules: rules })}
                    />
                    <FieldDescription>
                      应用模板时预填这些任务级规则（拦截/允许，仅对新任务生效，不进全局）。
                    </FieldDescription>
                  </Field>
                )}
              </FieldGroup>
            </ScrollArea>
          </div>
          <SheetFooter className="border-t px-6 py-4 sm:flex-row sm:items-center">
            {selectedID != null && (
              <Button
                type="button"
                variant="destructive"
                className="sm:mr-auto"
                disabled={deleting || saving}
                onClick={() => setDeleteOpen(true)}
              >
                <Trash2Icon data-icon="inline-start" />
                删除模板
              </Button>
            )}
            <Button type="button" variant="outline" onClick={() => handleSheetOpenChange(false)}>
              关闭
            </Button>
            <Button type="button" disabled={saving || deleting} onClick={() => void save()}>
              {saving ? <Spinner data-icon="inline-start" /> : <SaveIcon data-icon="inline-start" />}
              {saveLabel}
            </Button>
          </SheetFooter>
        </SheetContent>
      </Sheet>
      <AlertDialog
        open={deleteOpen}
        onOpenChange={(nextOpen) => {
          if (deleting && !nextOpen) return;
          setDeleteOpen(nextOpen);
        }}
      >
        <AlertDialogContent>
          <AlertDialogHeader>
            <AlertDialogTitle>删除模板「{draft.name || "未命名模板"}」？</AlertDialogTitle>
            <AlertDialogDescription>已由该模板创建的任务不会受到影响。</AlertDialogDescription>
          </AlertDialogHeader>
          <AlertDialogFooter>
            <AlertDialogCancel disabled={deleting || saving}>取消</AlertDialogCancel>
            <AlertDialogAction
              variant="destructive"
              disabled={deleting || saving}
              onClick={(event) => {
                event.preventDefault();
                void remove();
              }}
            >
              {deleting && <Spinner data-icon="inline-start" />}
              {deleting ? "删除中" : "删除"}
            </AlertDialogAction>
          </AlertDialogFooter>
        </AlertDialogContent>
      </AlertDialog>
    </>
  );
}

interface TaskTemplateControlsProps {
  mode?: TaskMode;
  description: string;
  goal: string;
  categoryID?: number;
  interceptRules?: AssetInterceptRuleInput[];
  selectedTemplateID: number | null;
  onSelectedTemplateIDChange: (id: number | null) => void;
  onApply: (template: TaskTemplate) => void;
  portalContainer?: React.RefObject<HTMLElement | null>;
}

export function TaskTemplateControls({
  mode,
  description,
  goal,
  categoryID,
  interceptRules,
  selectedTemplateID,
  onSelectedTemplateIDChange,
  onApply,
  portalContainer,
}: TaskTemplateControlsProps) {
  const currentMode = normalizeTaskMode(mode);
  const [templates, setTemplates] = React.useState<TaskTemplate[]>([]);
  const [loading, setLoading] = React.useState(true);
  const [templateInputValue, setTemplateInputValue] = React.useState("");
  const [pendingTemplate, setPendingTemplate] = React.useState<TaskTemplate | null>(null);
  const [managerOpen, setManagerOpen] = React.useState(false);
  const [managerSeed, setManagerSeed] = React.useState<TemplateSeed | null>(null);

  const loadTemplates = React.useCallback(async () => {
    setLoading(true);
    try {
      setTemplates(await api.taskTemplates());
    } catch (error) {
      setTemplates([]);
      toast.error(`加载模板失败：${(error as Error).message}`);
    } finally {
      setLoading(false);
    }
  }, []);

  React.useEffect(() => {
    void loadTemplates();
  }, [loadTemplates]);

  const selectedTemplate = React.useMemo(
    () => templates.find((template) => template.id === selectedTemplateID) ?? null,
    [selectedTemplateID, templates],
  );

  React.useEffect(() => {
    setTemplateInputValue(selectedTemplate?.name ?? "");
  }, [selectedTemplate]);

  const applyTemplate = (template: TaskTemplate) => {
    onApply(template);
    onSelectedTemplateIDChange(template.id);
    setPendingTemplate(null);
  };

  const chooseTemplate = (template: TaskTemplate | null) => {
    if (!template) {
      setTemplateInputValue("");
      onSelectedTemplateIDChange(null);
      return;
    }
    setTemplateInputValue(template.name);
    const templateMode = normalizeTaskMode(template.mode);
    // 空规则行（用户点开一行但没填 pattern）不算内容，否则会频繁弹无意义的确认框。
    const rulesOf = (rules?: AssetInterceptRuleInput[]) => (rules ?? []).filter((r) => r.pattern.trim() !== "");
    const activeRules = currentMode === "general" ? [] : rulesOf(interceptRules);
    const targetRules = templateMode === "general" ? [] : rulesOf(template.intercept_rules);
    const hasContent = description.trim() !== "" || goal.trim() !== "" || categoryID != null || activeRules.length > 0;
    // onApply 会覆盖运行模式、描述、目标、分类与任务级规则，所以确认判定把全部字段算进来。
    const changesContent =
      currentMode !== templateMode ||
      description !== template.description ||
      goal !== template.goal ||
      (categoryID ?? null) !== (template.category_id ?? null) ||
      JSON.stringify(activeRules) !== JSON.stringify(targetRules);
    if (hasContent && changesContent) {
      setPendingTemplate(template);
      return;
    }
    applyTemplate(template);
  };

  const openManager = (seed: TemplateSeed | null) => {
    setManagerSeed(seed);
    setManagerOpen(true);
  };

  const upsertTemplate = (template: TaskTemplate) => {
    setTemplates((current) => [template, ...current.filter((item) => item.id !== template.id)]);
  };

  const deleteTemplate = (id: number) => {
    setTemplates((current) => current.filter((template) => template.id !== id));
    if (selectedTemplateID === id) onSelectedTemplateIDChange(null);
  };

  let pickerPlaceholder = loading ? "正在加载模板" : "暂无任务模板";
  if (!loading && templates.length > 0) pickerPlaceholder = "搜索并选择任务模板";

  return (
    <>
      <Field>
        <div className="flex flex-wrap items-center justify-between gap-2">
          <FieldLabel htmlFor="task-template-picker">任务模板</FieldLabel>
          <div className="flex flex-wrap gap-2">
            <Button type="button" variant="ghost" size="sm" onClick={() => openManager(null)}>
              <Settings2Icon data-icon="inline-start" />
              管理模板
            </Button>
            <Button
              type="button"
              variant="ghost"
              size="sm"
              disabled={!description.trim() || !goal.trim()}
              onClick={() =>
                openManager({
                  mode: currentMode,
                  description,
                  goal,
                  categoryID: categoryID ?? null,
                  interceptRules: currentMode === "general" ? [] : (interceptRules ?? []),
                })
              }
            >
              <SaveIcon data-icon="inline-start" />
              另存为模板
            </Button>
          </div>
        </div>
        <Combobox
          items={templates}
          itemToStringLabel={(template) => template.name}
          itemToStringValue={(template) => String(template.id)}
          inputValue={templateInputValue}
          onInputValueChange={(value) => setTemplateInputValue(value)}
          value={selectedTemplate}
          onValueChange={chooseTemplate}
        >
          <ComboboxInput
            id="task-template-picker"
            className="w-full"
            placeholder={pickerPlaceholder}
            disabled={loading || templates.length === 0}
            showClear
          />
          <ComboboxContent portalContainer={portalContainer}>
            <ComboboxEmpty>没有匹配的模板</ComboboxEmpty>
            <ComboboxList>
              {(template) => {
                const templateMode = normalizeTaskMode(template.mode);
                const modeMeta = TASK_MODE_META[templateMode];
                return (
                  <ComboboxItem key={template.id} value={template}>
                    <LibraryIcon />
                    <div className="min-w-0 flex-1">
                      <div className="flex min-w-0 items-center gap-1.5">
                        <p className="truncate font-medium text-sm">{template.name}</p>
                        <Badge
                          variant="outline"
                          className={cn("h-4.5 shrink-0 px-1.5 py-0 font-medium text-[10px]", modeMeta.badgeClass)}
                        >
                          {modeMeta.shortLabel}
                        </Badge>
                      </div>
                      {template.description && (
                        <p className="truncate text-muted-foreground text-xs">{template.description}</p>
                      )}
                    </div>
                  </ComboboxItem>
                );
              }}
            </ComboboxList>
          </ComboboxContent>
        </Combobox>
        <FieldDescription>
          选择后会复制模板的运行模式、描述、目标、分类与安全模式规则，不与模板保持关联。
        </FieldDescription>
      </Field>

      <AlertDialog
        open={pendingTemplate != null}
        onOpenChange={(open) => {
          if (open) return;
          setPendingTemplate(null);
          setTemplateInputValue(selectedTemplate?.name ?? "");
        }}
      >
        <AlertDialogContent>
          <AlertDialogHeader>
            <AlertDialogTitle>使用模板「{pendingTemplate?.name}」？</AlertDialogTitle>
            <AlertDialogDescription>
              当前已填写的运行模式、描述、目标、任务分类与任务级规则将被模板内容覆盖。
            </AlertDialogDescription>
          </AlertDialogHeader>
          <AlertDialogFooter>
            <AlertDialogCancel>取消</AlertDialogCancel>
            <AlertDialogAction onClick={() => pendingTemplate && applyTemplate(pendingTemplate)}>
              覆盖并使用
            </AlertDialogAction>
          </AlertDialogFooter>
        </AlertDialogContent>
      </AlertDialog>

      <TaskTemplateManager
        open={managerOpen}
        onOpenChange={setManagerOpen}
        templates={templates}
        defaultMode={currentMode}
        seed={managerSeed}
        onCreated={upsertTemplate}
        onUpdated={upsertTemplate}
        onDeleted={deleteTemplate}
      />
    </>
  );
}
