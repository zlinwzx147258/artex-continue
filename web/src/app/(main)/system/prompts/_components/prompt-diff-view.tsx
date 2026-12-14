"use client";

import * as React from "react";

import { CheckCircle2Icon, Columns2Icon, Rows3Icon } from "lucide-react";

import { Badge } from "@/components/ui/badge";
import { Button } from "@/components/ui/button";
import { cn } from "@/lib/utils";

type DiffOpKind = "equal" | "del" | "add";

interface DiffLineOp {
  id: string;
  kind: DiffOpKind;
  oldLine?: number;
  newLine?: number;
  text: string;
}

interface SideBySideRow {
  id: string;
  left?: { line: number; text: string; kind: "equal" | "del" };
  right?: { line: number; text: string; kind: "equal" | "add" };
}

const MAX_LCS_CELLS = 400_000;

function splitLines(text: string): string[] {
  if (!text) return [];
  return text.replace(/\r\n/g, "\n").split("\n");
}

function computeLineDiff(oldText: string, newText: string): {
  ops: DiffLineOp[];
  added: number;
  removed: number;
} {
  const a = splitLines(oldText);
  const b = splitLines(newText);

  if (a.length === 0 && b.length === 0) {
    return { ops: [], added: 0, removed: 0 };
  }

  // Trim identical prefix & suffix before LCS so large edits stay fast and bounded.
  let prefix = 0;
  while (prefix < a.length && prefix < b.length && a[prefix] === b[prefix]) {
    prefix += 1;
  }

  let suffix = 0;
  while (
    suffix < a.length - prefix &&
    suffix < b.length - prefix &&
    a[a.length - 1 - suffix] === b[b.length - 1 - suffix]
  ) {
    suffix += 1;
  }

  const midA = a.slice(prefix, a.length - suffix);
  const midB = b.slice(prefix, b.length - suffix);

  const ops: DiffLineOp[] = [];
  let added = 0;
  let removed = 0;

  for (let i = 0; i < prefix; i++) {
    ops.push({ id: `eq-${i + 1}-${i + 1}`, kind: "equal", oldLine: i + 1, newLine: i + 1, text: a[i] });
  }

  const m = midA.length;
  const n = midB.length;

  if (m === 0) {
    for (let j = 0; j < n; j++) {
      const nl = prefix + j + 1;
      ops.push({ id: `add-x-${nl}`, kind: "add", newLine: nl, text: midB[j] });
      added += 1;
    }
  } else if (n === 0) {
    for (let i = 0; i < m; i++) {
      const ol = prefix + i + 1;
      ops.push({ id: `del-${ol}-x`, kind: "del", oldLine: ol, text: midA[i] });
      removed += 1;
    }
  } else if (m * n > MAX_LCS_CELLS) {
    // Fallback for huge prompts: emit removed middle block followed by added middle block.
    for (let i = 0; i < m; i++) {
      const ol = prefix + i + 1;
      ops.push({ id: `del-${ol}-x`, kind: "del", oldLine: ol, text: midA[i] });
      removed += 1;
    }
    for (let j = 0; j < n; j++) {
      const nl = prefix + j + 1;
      ops.push({ id: `add-x-${nl}`, kind: "add", newLine: nl, text: midB[j] });
      added += 1;
    }
  } else {
    const stride = n + 1;
    const dp = new Int32Array((m + 1) * stride);
    for (let i = m - 1; i >= 0; i--) {
      const rowOff = i * stride;
      const nextRowOff = (i + 1) * stride;
      for (let j = n - 1; j >= 0; j--) {
        if (midA[i] === midB[j]) {
          dp[rowOff + j] = dp[nextRowOff + j + 1] + 1;
        } else {
          const down = dp[nextRowOff + j];
          const right = dp[rowOff + j + 1];
          dp[rowOff + j] = down >= right ? down : right;
        }
      }
    }

    let i = 0;
    let j = 0;
    while (i < m && j < n) {
      if (midA[i] === midB[j]) {
        const ol = prefix + i + 1;
        const nl = prefix + j + 1;
        ops.push({ id: `eq-${ol}-${nl}`, kind: "equal", oldLine: ol, newLine: nl, text: midA[i] });
        i += 1;
        j += 1;
      } else if (dp[(i + 1) * stride + j] >= dp[i * stride + (j + 1)]) {
        const ol = prefix + i + 1;
        ops.push({ id: `del-${ol}-x`, kind: "del", oldLine: ol, text: midA[i] });
        removed += 1;
        i += 1;
      } else {
        const nl = prefix + j + 1;
        ops.push({ id: `add-x-${nl}`, kind: "add", newLine: nl, text: midB[j] });
        added += 1;
        j += 1;
      }
    }
    while (i < m) {
      const ol = prefix + i + 1;
      ops.push({ id: `del-${ol}-x`, kind: "del", oldLine: ol, text: midA[i] });
      removed += 1;
      i += 1;
    }
    while (j < n) {
      const nl = prefix + j + 1;
      ops.push({ id: `add-x-${nl}`, kind: "add", newLine: nl, text: midB[j] });
      added += 1;
      j += 1;
    }
  }

  for (let s = 0; s < suffix; s++) {
    const ol = a.length - suffix + s + 1;
    const nl = b.length - suffix + s + 1;
    ops.push({ id: `eq-${ol}-${nl}`, kind: "equal", oldLine: ol, newLine: nl, text: a[ol - 1] });
  }

  return { ops, added, removed };
}

function buildSideBySideRows(ops: DiffLineOp[]): SideBySideRow[] {
  const rows: SideBySideRow[] = [];
  let idx = 0;
  let rowSeq = 0;

  while (idx < ops.length) {
    const cur = ops[idx];
    if (cur.kind === "equal") {
      rowSeq += 1;
      rows.push({
        id: `s-${rowSeq}-${cur.id}`,
        left: { line: cur.oldLine ?? 0, text: cur.text, kind: "equal" },
        right: { line: cur.newLine ?? 0, text: cur.text, kind: "equal" },
      });
      idx += 1;
      continue;
    }

    const dels: DiffLineOp[] = [];
    const adds: DiffLineOp[] = [];
    while (idx < ops.length && ops[idx].kind !== "equal") {
      if (ops[idx].kind === "del") dels.push(ops[idx]);
      else adds.push(ops[idx]);
      idx += 1;
    }

    const pairCount = Math.max(dels.length, adds.length);
    for (let k = 0; k < pairCount; k++) {
      const d = dels[k];
      const a = adds[k];
      rowSeq += 1;
      rows.push({
        id: `s-${rowSeq}-${d?.id ?? "none"}-${a?.id ?? "none"}`,
        left: d ? { line: d.oldLine ?? 0, text: d.text, kind: "del" } : undefined,
        right: a ? { line: a.newLine ?? 0, text: a.text, kind: "add" } : undefined,
      });
    }
  }
  return rows;
}

export interface PromptDiffViewProps {
  oldText: string;
  newText: string;
  leftLabel?: string;
  rightLabel?: string;
  defaultLayout?: "unified" | "split";
  maxHeightClassName?: string;
}

export function PromptDiffView({
  oldText,
  newText,
  leftLabel = "基准版本 A",
  rightLabel = "目标版本 B",
  defaultLayout = "unified",
  maxHeightClassName = "max-h-[52vh]",
}: PromptDiffViewProps) {
  const [layout, setLayout] = React.useState<"unified" | "split">(defaultLayout);

  const diff = React.useMemo(() => computeLineDiff(oldText, newText), [oldText, newText]);
  const splitRows = React.useMemo(
    () => (layout === "split" ? buildSideBySideRows(diff.ops) : []),
    [diff.ops, layout],
  );

  const isIdentical = diff.added === 0 && diff.removed === 0;

  return (
    <div className="flex flex-col gap-2">
      <div className="flex flex-wrap items-center justify-between gap-2">
        <div className="flex flex-wrap items-center gap-2 text-xs">
          <span className="font-medium text-muted-foreground">
            {leftLabel} → {rightLabel}
          </span>
          {isIdentical ? (
            <Badge variant="outline" className="gap-1 border-emerald-500/30 bg-emerald-500/10 text-emerald-600 dark:text-emerald-400">
              <CheckCircle2Icon className="size-3" />
              两版本内容完全一致
            </Badge>
          ) : (
            <div className="flex items-center gap-1.5 tabular-nums">
              <Badge variant="outline" className="border-emerald-500/30 bg-emerald-500/10 text-emerald-600 dark:text-emerald-400">
                +{diff.added} 行
              </Badge>
              <Badge variant="outline" className="border-red-500/30 bg-red-500/10 text-red-600 dark:text-red-400">
                -{diff.removed} 行
              </Badge>
            </div>
          )}
        </div>

        <div className="inline-flex items-center rounded-md border bg-muted/40 p-0.5">
          <Button
            type="button"
            size="sm"
            variant={layout === "unified" ? "secondary" : "ghost"}
            className="h-6 gap-1 px-2 text-xs"
            onClick={() => setLayout("unified")}
          >
            <Rows3Icon className="size-3" />
            行内对比
          </Button>
          <Button
            type="button"
            size="sm"
            variant={layout === "split" ? "secondary" : "ghost"}
            className="h-6 gap-1 px-2 text-xs"
            onClick={() => setLayout("split")}
          >
            <Columns2Icon className="size-3" />
            左右分栏对比
          </Button>
        </div>
      </div>

      {isIdentical ? (
        <div className="flex flex-col items-center justify-center gap-1.5 rounded-md border border-dashed bg-muted/20 py-8 text-center">
          <CheckCircle2Icon className="size-5 text-emerald-500" />
          <p className="font-medium text-sm">两版本内容完全一致</p>
          <p className="text-muted-foreground text-xs">未检测到行级增删差异</p>
        </div>
      ) : layout === "unified" ? (
        <div className={cn("overflow-auto rounded-md border bg-background font-mono text-xs", maxHeightClassName)}>
          <div className="min-w-[540px]">
            {diff.ops.map((op) => (
              <div
                key={op.id}
                className={cn(
                  "grid grid-cols-[44px_44px_20px_minmax(0,1fr)] border-b border-border/30 last:border-b-0",
                  op.kind === "add" && "bg-emerald-500/10 text-emerald-900 dark:text-emerald-200",
                  op.kind === "del" && "bg-red-500/10 text-red-900 dark:text-red-200",
                )}
              >
                <span className="select-none border-r border-border/40 px-1.5 py-0.5 text-right text-[11px] text-muted-foreground/70 tabular-nums">
                  {op.oldLine ?? ""}
                </span>
                <span className="select-none border-r border-border/40 px-1.5 py-0.5 text-right text-[11px] text-muted-foreground/70 tabular-nums">
                  {op.newLine ?? ""}
                </span>
                <span className="select-none py-0.5 text-center font-semibold">
                  {op.kind === "add" ? "+" : op.kind === "del" ? "-" : " "}
                </span>
                <span className="whitespace-pre-wrap break-all px-2 py-0.5">{op.text || " "}</span>
              </div>
            ))}
          </div>
        </div>
      ) : (
        <div className={cn("overflow-auto rounded-md border bg-background font-mono text-xs", maxHeightClassName)}>
          <div className="min-w-[760px]">
            <div className="sticky top-0 z-10 grid grid-cols-2 border-b bg-muted/70 text-[11px] font-sans font-medium text-muted-foreground backdrop-blur">
              <div className="truncate border-r px-3 py-1.5">{leftLabel}</div>
              <div className="truncate px-3 py-1.5">{rightLabel}</div>
            </div>
            {splitRows.map((row) => (
              <div key={row.id} className="grid grid-cols-2 border-b border-border/30 last:border-b-0">
                <div
                  className={cn(
                    "grid grid-cols-[42px_minmax(0,1fr)] border-r border-border/40",
                    row.left?.kind === "del" && "bg-red-500/10 text-red-900 dark:text-red-200",
                    !row.left && "bg-muted/20",
                  )}
                >
                  <span className="select-none border-r border-border/40 px-1.5 py-0.5 text-right text-[11px] text-muted-foreground/70 tabular-nums">
                    {row.left?.line ?? ""}
                  </span>
                  <span className="whitespace-pre-wrap break-all px-2 py-0.5">{row.left?.text ?? ""}</span>
                </div>
                <div
                  className={cn(
                    "grid grid-cols-[42px_minmax(0,1fr)]",
                    row.right?.kind === "add" && "bg-emerald-500/10 text-emerald-900 dark:text-emerald-200",
                    !row.right && "bg-muted/20",
                  )}
                >
                  <span className="select-none border-r border-border/40 px-1.5 py-0.5 text-right text-[11px] text-muted-foreground/70 tabular-nums">
                    {row.right?.line ?? ""}
                  </span>
                  <span className="whitespace-pre-wrap break-all px-2 py-0.5">{row.right?.text ?? ""}</span>
                </div>
              </div>
            ))}
          </div>
        </div>
      )}
    </div>
  );
}
