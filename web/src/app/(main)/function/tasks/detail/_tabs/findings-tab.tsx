"use client";

import * as React from "react";

import Link from "next/link";

import { ArrowDownIcon, ArrowUpIcon, ArrowUpRightIcon, ChevronRightIcon } from "lucide-react";
import { toast } from "sonner";

import { StatusBadge } from "@/components/status-badge";
import { Badge } from "@/components/ui/badge";
import { Card, CardContent } from "@/components/ui/card";
import { Select, SelectContent, SelectGroup, SelectItem, SelectTrigger } from "@/components/ui/select";
import { startVisibilityAwareInterval } from "@/hooks/use-visibility-aware-interval";
import { api } from "@/lib/api";
import { useStoredSortPreference } from "@/lib/sort-preference";
import { statusMeta } from "@/lib/status";
import type { Finding, FindingStatus } from "@/lib/types";
import { cn } from "@/lib/utils";

type FindingSortField = "time";

const FINDING_SORT_FIELDS: readonly FindingSortField[] = ["time"];
const FINDING_SORT_PREFERENCE_KEY = "artex_task_findings_sort";

// F56: 后端任务分支固定 ListByKind(KindFinding, 200)（server.go），既不返回 total 也不带
// 「被截断」标志，且本 Tab 只渲染这个数组、没有分页游标 —— 超出部分此前是**静默**消失的。
// 这里按「拿到满额即可能被截断」提示用户，不做任何截断/过滤：宁可多提示一次，也不能让
// 用户以为这是本任务的全部发现。上限本身是刻意的（防止大任务把前端拖垮），故不取消，
// 只补可见性。数字必须与 server.go 的 200 保持一致。
const SERVER_FINDING_LIMIT = 200;

function findingLabel(finding: Finding): string {
  if (finding.name?.trim()) return finding.name;
  if (finding.vulnclass?.trim()) return finding.vulnclass;
  return "未分类";
}

const FINDING_STATUSES: FindingStatus[] = [
  "pending",
  "in_progress",
  "confirmed",
  "resolved",
  "fixed",
  "false_positive",
  "ignored",
  "duplicate",
  "risk_accepted",
];

// perf(R3/F8): 轮询每 3s 返回一批全新对象。内容没变时保留旧数组，下面 items 的 useMemo
// 和 Row 的 memo 就都不会失效（整张表与已展开的证据面板跳过重渲染）。
//
// 这里刻意**不**逐项 JSON.stringify 整个 Finding：evidence 可达上千字符，每轮轮询把每项
// 完整序列化一遍，列表大时开销可能反超它避免的那次重渲染。改为拼接一份「本组件渲染真正
// 会用到的字段」签名——签名相同 ⇒ 渲染结果必然相同。
//
// 维持条件：Row 里新增被渲染的字段时必须同步加进 findingSig。漏加不会报错，只会让该字段
// 的更新被静默吞掉（要等别的字段变化才显示），所以存在性敏感的字段宁可一并纳入。
function findingSig(f: Finding): string {
  return [
    f.id,
    f.finding_id ?? "",
    f.status,
    f.severity,
    f.name ?? "", // 可选字段先归一成 ""，否则 undefined 与 "" 会算成两个签名
    f.vulnclass,
    f.summary,
    f.ts,
    f.traffic_count ?? -1,
    // inherited/source_task_id 直接渲染（只读徽标、状态 Select 与详情链接的条件），
    // task_id 决定本组件的 items 过滤结果：三者漏掉都会让该字段的更新被静默吞掉。
    (f.inherited ?? false) ? "1" : "0",
    f.source_task_id ?? "",
    f.task_id ?? "",
    // evidence 只在行展开时可见，但展开状态是 Row 自己的 state：不比对它，
    // 「只更新了证据」的刷新就不会重渲染，已展开的行会一直显示旧证据。
    f.evidence,
    (f.assets ?? []).map((a) => `${a.id}\u0001${a.type}\u0001${a.label}`).join("\u0002"),
  ].join("\u0001");
}

function findingsEqual(a: Finding[], b: Finding[]): boolean {
  if (a === b) return true;
  if (a.length !== b.length) return false;
  // 按 id 建映射再比，不依赖后端返回顺序（后端换排序不该被当成内容变化）。
  const prev = new Map<string, string>();
  for (const f of a) prev.set(f.id, findingSig(f));
  for (const f of b) {
    const sig = prev.get(f.id);
    if (sig === undefined || sig !== findingSig(f)) return false;
  }
  return true;
}

// perf: memo 化行组件。父级每次拿到新数组时，未变化的行可以整行跳过渲染。
const Row = React.memo(function Row({
  f,
  contextTaskId,
  onStatus,
}: {
  f: Finding;
  contextTaskId: string;
  onStatus: (f: Finding, next: FindingStatus) => void;
}) {
  const [open, setOpen] = React.useState(false);
  return (
    <div className="border-b last:border-b-0">
      <div className="flex w-full items-center gap-3 px-4 py-3 text-sm hover:bg-accent/40">
        <button
          type="button"
          onClick={() => setOpen((o) => !o)}
          className="flex min-w-0 flex-1 items-center gap-3 text-left"
        >
          <ChevronRightIcon
            className={cn("size-4 shrink-0 text-muted-foreground transition-transform", open && "rotate-90")}
          />
          <StatusBadge domain="severity" value={f.severity} dot />
          <div className="flex min-w-0 flex-1 flex-col gap-1">
            <div className="flex min-w-0 items-center gap-2">
              <span className="truncate font-medium">{findingLabel(f)}</span>
              {f.inherited && f.source_task_id && (
                <Badge variant="outline" className="shrink-0">
                  来源 #{f.source_task_id} · 只读
                </Badge>
              )}
            </div>
            <span className="truncate text-xs text-muted-foreground">{f.summary}</span>
          </div>
        </button>
        <Badge variant="outline">流量证据 {f.traffic_count ?? 0} 条</Badge>
        {f.assets && f.assets.length > 0 && (
          <div className="hidden shrink-0 flex-wrap justify-end gap-1 sm:flex">
            {f.assets.slice(0, 2).map((a) => (
              <code
                key={a.id}
                className="max-w-[10rem] truncate rounded bg-muted px-1.5 py-0.5 font-mono text-xs"
                title={`${a.type} · ${a.label}`}
              >
                {a.label}
              </code>
            ))}
            {f.assets.length > 2 && <span className="text-xs text-muted-foreground">+{f.assets.length - 2}</span>}
          </div>
        )}
        {f.finding_id && !f.inherited ? (
          <Select value={f.status} onValueChange={(v) => onStatus(f, v as FindingStatus)}>
            <SelectTrigger size="sm" className="h-7 w-28 shrink-0 border-none px-1 shadow-none focus-visible:ring-0">
              <StatusBadge domain="finding" value={f.status} dot />
            </SelectTrigger>
            <SelectContent position="popper" align="end">
              <SelectGroup>
                {FINDING_STATUSES.map((st) => (
                  <SelectItem key={st} value={st}>
                    {statusMeta("finding", st).label}
                  </SelectItem>
                ))}
              </SelectGroup>
            </SelectContent>
          </Select>
        ) : (
          <StatusBadge domain="finding" value={f.status} dot />
        )}
        <span className="hidden shrink-0 text-xs text-muted-foreground md:block">
          {new Date(f.ts).toLocaleString("zh-CN")}
        </span>
        {f.finding_id && (
          <Link
            href={
              f.inherited
                ? `/function/findings/detail?id=${f.finding_id}&context_task=${contextTaskId}`
                : `/function/findings/detail?id=${f.finding_id}`
            }
            className="text-muted-foreground hover:text-primary inline-flex shrink-0 items-center gap-0.5 text-xs"
            title="查看漏洞详情"
          >
            详情
            <ArrowUpRightIcon className="size-3" />
          </Link>
        )}
      </div>
      {open && (
        <div className="bg-muted/30 px-4 pb-4 pl-11">
          <div className="mb-1 text-xs font-medium text-muted-foreground">证据 / PoC</div>
          <pre className="overflow-auto rounded-md border bg-background p-3 font-mono text-xs whitespace-pre-wrap">
            {f.evidence}
          </pre>
        </div>
      )}
    </div>
  );
});

export function FindingsTab({ taskId }: { taskId: string }) {
  const [findings, setFindings] = React.useState<Finding[]>([]);
  const [sortPreference, setSortPreference] = useStoredSortPreference(
    FINDING_SORT_PREFERENCE_KEY,
    FINDING_SORT_FIELDS,
    "time",
    "desc",
  );

  React.useEffect(() => {
    let active = true;
    // 序号守卫：只判 active 只能防卸载，防不住乱序——慢的旧响应回来得晚，会覆盖掉
    // 更新的数据，直到下一轮轮询才自愈。同文件 chatStatus/loadSession 用的是同一模式。
    let latest = 0;
    const load = () => {
      const request = ++latest;
      api
        .findings(taskId)
        .then((fs) => {
          if (!active || request !== latest) return;
          setFindings((cur) => (findingsEqual(cur, fs) ? cur : fs));
        })
        .catch(() => {
          // Keep the last successful snapshot during transient refresh failures.
        });
    };
    load();
    // 隐藏标签页时不必每 3s 打一次后端:离开页面(或切到别的标签页)后继续轮询只是白烧后端。
    // immediate=false 是因为首轮已由上面显式 load() 打过。
    const stopPolling = startVisibilityAwareInterval(load, 3000, { immediate: false });
    return () => {
      active = false;
      stopPolling();
    };
  }, [taskId]);

  const onStatus = React.useCallback(async (f: Finding, next: FindingStatus) => {
    if (f.inherited || !f.finding_id || next === f.status) return;
    const prev = f.status;
    setFindings((cur) => cur.map((x) => (x.id === f.id ? { ...x, status: next } : x)));
    try {
      await api.setFindingStatus(f.finding_id, next);
      toast.success(`已标记为「${statusMeta("finding", next).label}」`);
    } catch (e) {
      setFindings((cur) => cur.map((x) => (x.id === f.id ? { ...x, status: prev } : x)));
      toast.error("更新失败：" + (e as Error).message);
    }
  }, []);

  // perf: 过滤+排序此前在渲染期执行，每轮轮询（3s）都会对全量发现重算一遍。
  const items = React.useMemo(
    () =>
      findings
        .filter((f) => f.task_id === taskId || f.inherited)
        .sort((a, b) => {
          const compared = Date.parse(a.ts) - Date.parse(b.ts);
          if (compared !== 0) return sortPreference.direction === "asc" ? compared : -compared;
          return b.id.localeCompare(a.id, undefined, { numeric: true });
        }),
    [findings, taskId, sortPreference.direction],
  );

  // F56: 后端按 id DESC 最多返回 200 条（见 server.go 的 ListByKind(db.KindFinding, 200)）。
  // 拿到满额就说明「可能还有更早的发现没返回」。判据用 findings.length（后端原始条数）而
  // 不是 items.length：items 会再按 task_id 过滤掉别的任务的残留项，用它会漏报。
  const possiblyTruncated = findings.length >= SERVER_FINDING_LIMIT;

  return (
    <Card className="overflow-hidden py-0">
      <CardContent className="px-0">
        <div className="flex items-center border-b px-4 py-2 text-xs text-muted-foreground">
          <span className="min-w-0 flex-1">漏洞 / 证据</span>
          <button
            type="button"
            className="inline-flex items-center gap-1 outline-none focus-visible:underline"
            aria-label={`发现时间当前${sortPreference.direction === "asc" ? "正序" : "倒序"}，点击切换排序方向`}
            onClick={() =>
              setSortPreference((current) => ({
                field: "time",
                direction: current.direction === "asc" ? "desc" : "asc",
              }))
            }
          >
            <span>发现时间</span>
            {sortPreference.direction === "asc" ? (
              <ArrowUpIcon className="size-3.5" />
            ) : (
              <ArrowDownIcon className="size-3.5" />
            )}
          </button>
        </div>
        {items.map((f) => (
          <Row key={f.id} f={f} contextTaskId={taskId} onStatus={onStatus} />
        ))}
        {items.length === 0 && (
          <p className="px-4 py-8 text-center text-sm text-muted-foreground">本任务及直接关联任务暂无确认发现。</p>
        )}
        {/* F56: 静默截断改为可见提示。上限保留（防大任务拖垮前端），只是不再假装「这就是全部」。 */}
        {possiblyTruncated && (
          <p className="border-t px-4 py-2 text-amber-600 text-xs dark:text-amber-500">
            仅显示最新 {SERVER_FINDING_LIMIT} 条，可能有更早的发现未在此列出。
          </p>
        )}
      </CardContent>
    </Card>
  );
}
