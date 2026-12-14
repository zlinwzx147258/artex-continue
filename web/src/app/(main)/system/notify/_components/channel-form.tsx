"use client";

import { CheckIcon, RotateCcwIcon, Trash2Icon } from "lucide-react";

import { Button } from "@/components/ui/button";
import { Input } from "@/components/ui/input";
import { Label } from "@/components/ui/label";
import { Select, SelectContent, SelectItem, SelectTrigger, SelectValue } from "@/components/ui/select";
import { Switch } from "@/components/ui/switch";
import { Textarea } from "@/components/ui/textarea";
import type { NotificationFilter } from "@/lib/types";

// asText / inputType 是本文件内的取值辅助（与控件渲染强相关），不放在 channel-fields。
import { type FieldDef, type FieldKind, SEVERITY_OPTIONS } from "./channel-fields";

// asText 把任意配置值渲染成输入框可用的字符串。
// config 来自 JSON，值可能是 string / number / boolean / array / object / null。
function asText(v: unknown): string {
  if (typeof v === "string") return v;
  if (v === null || v === undefined) return "";
  // 对象/数组必须序列化成**可回写**的文本:直接 String(v) 得到 "[object Object]",
  // buildConfig 再按 kind 解析时(如 webhook 的 headers 走 parseKV)解析不出任何键值,
  // 用户只是打开表单点保存就会把库里的请求头/参数清空。
  const serialized = JSON.stringify(v);
  return serialized ?? "";
}

// kvToText 把 kv 字段的配置值摊平成 parseKV 能原样读回的 "KEY=VALUE" 行文本。
// 后端把 kv 配置反序列化成嵌套对象(如 webhook 的 headers)，直接取其 JSON 文本
// ("{\"Authorization\":\"…\"}") 会被 parseKV 当成没有 "=" 的行丢掉。
function kvToText(v: unknown): string {
  if (typeof v === "string") return v;
  if (v === null || v === undefined) return "";
  if (typeof v === "object" && !Array.isArray(v)) {
    return Object.entries(v as Record<string, unknown>)
      .map(([k, val]) => `${k}=${val === null || val === undefined ? "" : String(val)}`)
      .join("\n");
  }
  return asText(v);
}

// inputType 把字段类型映射到 input 的 type 属性。
function inputType(kind: FieldKind): "text" | "password" | "number" {
  if (kind === "password") return "password";
  if (kind === "number") return "number";
  return "text";
}

// ConfigField 按字段定义渲染对应的控件。
//
// 掩码字段的处理是这里唯一的讲究：输入框**不显示**掩码值本身，只显示一行
// 「已保存」提示。这样界面上就只有一个规则——框里有字就是用户填的，
// 空框就是空值。若把 "__masked__:…abc123" 塞进输入框，用户会以为那是要自己
// 删掉的占位文本，反而更容易误清凭据。
export function ConfigField({
  def,
  value,
  isSecret,
  savedMaskedValue,
  onChange,
}: {
  def: FieldDef;
  value: unknown;
  isSecret: boolean;
  savedMaskedValue?: string;
  onChange: (v: unknown) => void;
}) {
  const id = `n-cfg-${def.key}`;
  const raw = asText(value);
  // 后端回显的掩码值：形如 "__masked__:…abc123"，尾部是原值的可辨识片段。
  // 仅字符串且以 "__masked__" 开头才视为已保存掩码；空串 "" 或空对象 {} 均视为未加密/已清空态。
  const masked = isSecret && typeof value === "string" && value.startsWith("__masked__");
  const maskedTail = masked ? (value.split("…")[1] ?? "") : "";
  const isEmptyValue =
    def.kind === "kv"
      ? value == null ||
        (typeof value === "string" && value.trim() === "") ||
        (typeof value === "object" && !Array.isArray(value) && Object.keys(value as Record<string, unknown>).length === 0)
      : raw.trim() === "";
  const markedCleared = isSecret && !masked && Boolean(savedMaskedValue) && isEmptyValue;

  if (def.kind === "switch") {
    return (
      <div className="flex items-center gap-2 text-sm">
        <Switch checked={value === true} onCheckedChange={onChange} aria-label={def.label} />
        {def.label}
        {def.help && <span className="text-muted-foreground">（{def.help}）</span>}
      </div>
    );
  }

  if (def.kind === "select") {
    return (
      <div className="grid gap-2">
        <Label>{def.label}</Label>
        <Select value={raw || def.options?.[0]?.value} onValueChange={onChange}>
          <SelectTrigger>
            <SelectValue />
          </SelectTrigger>
          <SelectContent>
            {(def.options ?? []).map((o) => (
              <SelectItem key={o.value} value={o.value}>
                {o.label}
              </SelectItem>
            ))}
          </SelectContent>
        </Select>
      </div>
    );
  }

  // 控件按字段类型分派。用 if 链而不是嵌套三元，是因为这里要区分四种控件，
  // 三层三元读起来已经要停下来数括号了。
  function control() {
    if (def.kind === "textarea" || def.kind === "kv") {
      // kv 写入端是 parseKV(每行 KEY=VALUE),所以对象必须摊平成 "K=V" 行才可逆;
      // textarea 写入端按原样字符串提交,用 JSON 展示。
      const text = def.kind === "kv" ? kvToText(value) : raw;
      return (
        <Textarea
          id={id}
          className="font-mono"
          placeholder={def.placeholder}
          value={masked ? "" : text}
          onChange={(e) => onChange(e.target.value)}
        />
      );
    }
    if (def.kind === "list") {
      return (
        <Input
          id={id}
          value={Array.isArray(value) ? (value as string[]).join(", ") : raw}
          onChange={(e) => onChange(e.target.value)}
          placeholder={def.placeholder}
        />
      );
    }
    return (
      <Input
        id={id}
        className={def.kind === "text" ? "font-mono" : ""}
        type={inputType(def.kind)}
        placeholder={def.placeholder}
        value={masked ? "" : raw}
        onChange={(e) => onChange(e.target.value)}
      />
    );
  }

  const hint = masked ? (
    <div className="text-muted-foreground flex flex-wrap items-center justify-between gap-2 text-xs">
      <span className="flex items-center gap-1">
        <CheckIcon className="size-3 shrink-0" />
        已保存{maskedTail ? `（尾号 ${maskedTail}）` : ""} · 填入新值即覆盖
      </span>
      <Button
        type="button"
        variant="ghost"
        size="sm"
        className="text-destructive hover:text-destructive h-6 px-2 text-xs"
        onClick={() => onChange(def.kind === "kv" ? {} : "")}
      >
        <Trash2Icon className="size-3" />
        清除已保存凭据
      </Button>
    </div>
  ) : markedCleared ? (
    <div className="flex flex-wrap items-center justify-between gap-2 text-xs text-amber-600 dark:text-amber-400">
      <span>已标记清除，保存后生效</span>
      {savedMaskedValue && (
        <Button
          type="button"
          variant="ghost"
          size="sm"
          className="h-6 px-2 text-xs"
          onClick={() => onChange(savedMaskedValue)}
        >
          <RotateCcwIcon className="size-3" />
          撤销清除
        </Button>
      )}
    </div>
  ) : (
    def.help && <p className="text-muted-foreground text-xs">{def.help}</p>
  );

  return (
    <div className="grid gap-2">
      <Label htmlFor={id}>{def.label}</Label>
      {control()}
      {hint}
    </div>
  );
}

// FilterSummary 把过滤条件摘要成一行，让卡片不用展开就能看出这个渠道推什么。
export function FilterSummary({ filter }: { filter: NotificationFilter }) {
  const parts: string[] = [];
  if (filter.min_severity) {
    parts.push(SEVERITY_OPTIONS.find((o) => o.value === filter.min_severity)?.label ?? filter.min_severity);
  }
  if (filter.vulnclass_include?.length) parts.push(`类型含 ${filter.vulnclass_include.length} 词`);
  if (filter.vulnclass_exclude?.length) parts.push(`排除 ${filter.vulnclass_exclude.length} 词`);
  if (filter.task_ids?.length) parts.push(`${filter.task_ids.length} 个任务`);
  if (filter.asset_ids?.length) parts.push(`${filter.asset_ids.length} 个资产`);
  if (filter.on_status_change) parts.push("含状态变更");
  if (parts.length === 0) {
    return <p className="text-muted-foreground text-sm">全部漏洞</p>;
  }
  return <p className="text-muted-foreground text-sm">{parts.join(" · ")}</p>;
}
