"use client";

import * as React from "react";
import { ListTodo } from "lucide-react";

import { Popover, PopoverContent, PopoverTrigger } from "@/components/ui/popover";
import { cn } from "@/lib/utils";

// TodoPopover shows the latest TodoWrite state of a session (chat conversation or
// task worker/planner replay). The full todo list isn't in the activity list
// (detail is lazy), so on open it fetches the detail of the most-recent TodoWrite
// call — by seq — and parses its {todos:[…]} JSON. Purely client-side; the caller
// supplies the seq + a detail fetcher (conversation or exploration endpoint).
export function TodoPopover({
  seq,
  fetchDetail,
}: {
  seq: number | null;
  fetchDetail: (seq: number) => Promise<string>;
}) {
  const [open, setOpen] = React.useState(false);
  const [todos, setTodos] = React.useState<{ content: string; status: string }[] | null>(null);
  const [loading, setLoading] = React.useState(false);
  const [err, setErr] = React.useState("");

  // fetchDetail 的调用方多用行内箭头函数(每次父组件重渲染都换引用)。若把它放进
  // load 的依赖,弹窗打开期间父级轮询/流式重渲染就会不停重跑 effect、反复请求详情。
  // 用 ref 持有最新实现,load 只依赖 seq。
  const fetchDetailRef = React.useRef(fetchDetail);
  React.useEffect(() => {
    fetchDetailRef.current = fetchDetail;
  }, [fetchDetail]);
  // 请求版本号:关闭再打开、seq 变化或卸载时,晚到的旧响应不得落地。
  const reqRef = React.useRef(0);

  const load = React.useCallback(async () => {
    if (seq == null) return;
    const reqId = ++reqRef.current;
    setLoading(true);
    setErr("");
    try {
      const detail = await fetchDetailRef.current(seq);
      if (reqId !== reqRef.current) return;
      const start = detail.indexOf("{"); // detail 可能带 "TodoWrite " 前缀
      const parsed = JSON.parse(start >= 0 ? detail.slice(start) : detail);
      setTodos(Array.isArray(parsed?.todos) ? parsed.todos : []);
    } catch {
      if (reqId !== reqRef.current) return;
      setErr("解析 Todo 失败");
      setTodos(null);
    } finally {
      if (reqId === reqRef.current) setLoading(false);
    }
  }, [seq]);

  // refetch on each open — todos change as the run progresses.
  React.useEffect(() => {
    if (open) load();
  }, [open, load]);

  // 卸载:使在途请求的结果失效(避免卸载后 setState)。
  React.useEffect(() => () => {
    reqRef.current++;
  }, []);

  const disabled = seq == null;
  const MARK: Record<string, string> = { pending: "☐", in_progress: "▶", completed: "✔" };
  return (
    <Popover open={open} onOpenChange={disabled ? undefined : setOpen}>
      <PopoverTrigger asChild>
        <button
          type="button"
          disabled={disabled}
          title={disabled ? "本会话暂无 Todo" : "查看最近 Todo"}
          className="text-muted-foreground/70 hover:text-primary flex items-center gap-0.5 text-xs disabled:pointer-events-none disabled:opacity-40"
        >
          <ListTodo className="size-3" />
          Todo
        </button>
      </PopoverTrigger>
      <PopoverContent align="end" className="max-h-80 w-80 overflow-auto p-2">
        <p className="text-muted-foreground px-1 pb-1 text-[11px] font-medium">
          最近 Todo{loading ? " · 加载中…" : ""}
        </p>
        {err && <p className="text-destructive px-1 text-xs">{err}</p>}
        {todos && todos.length === 0 && !loading && (
          <p className="text-muted-foreground px-1 text-xs">（空）</p>
        )}
        <ul className="space-y-0.5">
          {(todos ?? []).map((t, i) => (
            <li
              key={`${i}:${t.content}`}
              className={cn("flex gap-1.5 px-1 text-xs", t.status === "completed" && "text-muted-foreground line-through")}
            >
              <span className="shrink-0">{MARK[t.status] ?? "☐"}</span>
              <span className="break-words">{t.content}</span>
            </li>
          ))}
        </ul>
      </PopoverContent>
    </Popover>
  );
}
