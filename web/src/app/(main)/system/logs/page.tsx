"use client";

import * as React from "react";

import { toast } from "sonner";

import { Button } from "@/components/ui/button";
import { Input } from "@/components/ui/input";
import { useVisibilityAwareInterval } from "@/hooks/use-visibility-aware-interval";
import { http, sseUrl } from "@/lib/api";
import { MOCK } from "@/lib/mock/enabled";
import type { LogDropped, LogLine, LogsHistoryPage, LogsSnapshot } from "@/lib/types";
import { cn } from "@/lib/utils";

// Mock demo：无后端 SSE，塞几行示例日志。
const MOCK_LOGS: LogLine[] = [
  { seq: 1, ts: "2026-07-26T03:55:00Z", level: "info", tag: "engine", text: "ARTEX v0.1.0 backend listening on :8787 (workers=3)" },
  { seq: 2, ts: "2026-07-26T03:55:01Z", level: "info", tag: "config", text: "LLM configured from DB: anthropic / claude-opus-4-8" },
  { seq: 3, ts: "2026-07-26T03:56:10Z", level: "info", tag: "planner", text: "task t-acme-web: 第 3 轮规划，生成意图 i-4" },
  { seq: 4, ts: "2026-07-26T03:57:00Z", level: "warn", tag: "guard", text: "block bash: 目标越界 out.evil.example 不在 scope 内" },
  { seq: 5, ts: "2026-07-26T03:57:30Z", level: "info", tag: "work#1", text: "report_finding: Default Credentials (high) 已落库" },
  { seq: 6, ts: "2026-07-26T03:58:20Z", level: "error", tag: "work#3", text: "intercept: mysqldump 命中破坏性规则，等待人工审批" },
];

const levelTone: Record<LogLine["level"], string> = {
  info: "text-foreground/80",
  warn: "text-amber-600 dark:text-amber-400",
  error: "text-red-600 dark:text-red-400",
};const levelDot: Record<LogLine["level"], string> = {
  info: "bg-muted-foreground/40",
  warn: "bg-amber-500",
  error: "bg-red-500",
};

// SSE 连续出错到这个次数后，用一次普通 http() 请求探测后端：
// EventSource 不暴露状态码，只有 http() 能在 401 时清 token 并跳登录。
const SSE_PROBE_AFTER_RETRIES = 3;

// 实时收帧与「加载更早日志」此前用了不一致的容量上限(3000 vs 5000):只要用户加载过
// 历史把列表撑到 3000 行以上,下一条实时日志就会把刚加载进来的早期记录裁掉,而且是
// 逐帧持续裁掉 —— 表现为"加载更早日志"后旧记录瞬间消失。抽成同一个常量。
const MAX_LINES = 5000;

// 暂停期间的内存缓冲上限（超过则丢最旧的）。后端每秒几十行是可预期的量级，
// 这个上限足够覆盖「暂停后去泡杯咖啡」，又不会让标签页吃满内存。
const PENDING_LIMIT = 2000;

function fmtTime(ts: string) {
  const d = new Date(ts);
  if (isNaN(d.getTime())) return "";
  const p = (n: number) => String(n).padStart(2, "0");
  return `${d.getFullYear()}-${p(d.getMonth() + 1)}-${p(d.getDate())} ${p(d.getHours())}:${p(d.getMinutes())}:${p(d.getSeconds())}`;
}

// mergeDropped 取两个来源里的**较大值**逐个字段合并。
//
// 为什么是 max 而不是「后到的覆盖」：三处计数都是生命周期累计值、只增不减，而两个
// 端点（/logs 与 /logs/history）各自回的是取样瞬间的值。/logs 每 5s 轮询、history 只在
// 点「加载更早日志」时来一次，后者的响应可能比前者的缓存更旧——直接覆盖会让页面上的
// 数字往回跳，看上去像"丢弃被撤销了"。max 下只会单调不减，与后端语义一致。
function mergeDropped(cur: LogDropped | null, next?: LogDropped): LogDropped | null {
  if (!next) return cur;
  if (!cur) return next;
  return {
    ring: Math.max(cur.ring, next.ring),
    sub: Math.max(cur.sub, next.sub),
    db: Math.max(cur.db, next.db),
  };
}

type ClientLogLine = LogLine & { _epoch?: number };

function logDedupKey(l: ClientLogLine): string {
  if (l.db_id && l.db_id > 0) return `db:${l.db_id}`;
  return `seq:${l._epoch ?? 0}:${l.seq}`;
}

export default function LogsPage() {
  const [lines, setLines] = React.useState<ClientLogLine[]>([]);
  const [q, setQ] = React.useState("");
  const [level, setLevel] = React.useState<"all" | LogLine["level"]>("all");
  const [paused, setPaused] = React.useState(false);
  const [loadingHistory, setLoadingHistory] = React.useState(false);
  const [historyError, setHistoryError] = React.useState("");
  const [hasMore, setHasMore] = React.useState(false);
  // F90/R57: 后端三处丢弃计数（ring/sub/db）。/api/logs 与 /api/logs/history 都回传它，
  // 但 SSE 帧里**没有**这个字段（帧就是一行日志），所以只靠流永远看不到断档 ——
  // 必须走一次 http。此前这个字段在 UI 上零引用，等于后端算了没人看。
  const [dropped, setDropped] = React.useState<LogDropped | null>(null);
  const bottom = React.useRef<HTMLDivElement>(null);
  const stick = React.useRef(true);
  const pausedRef = React.useRef(false);
  React.useEffect(() => {
    pausedRef.current = paused;
  }, [paused]);
  // 暂停期间仍然收帧，只是先攒在这里（有界），恢复时一次性追加。
  // 旧实现是收到就丢，暂停期间后端产生的日志永久消失，只能刷新页面找回。
  const pendingRef = React.useRef<ClientLogLine[]>([]);
  const [pendingCount, setPendingCount] = React.useState(0);
  // 后端日志 seq 是进程内自增序号，服务重启后会归零；维护客户端 bootEpochRef 区分不同启动周期，
  // 防止重启后新日志与重启前同 seq 日志碰撞被静默丢弃。
  const bootEpochRef = React.useRef(0);
  const maxLiveSeqRef = React.useRef(0);
  const seenInEpochRef = React.useRef<Map<number, { db_id?: number; ts: string; tag: string; text: string }>>(
    new Map(),
  );
  const historyExhaustedRef = React.useRef(false);

  // 把「收帧」抽成一个稳定函数：SSE 回调和「恢复暂停」都要用它，
  // 逻辑只写一处，去重/上限也统一。
  const acceptLine = React.useCallback((l: ClientLogLine) => {
    const key = logDedupKey(l);
    setLines((prev) => (prev.some((x) => logDedupKey(x) === key) ? prev : [...prev, l].slice(-MAX_LINES)));
  }, []);

  const resumeFromPending = React.useCallback(() => {
    const buffered = pendingRef.current;
    pendingRef.current = [];
    setPendingCount(0);
    if (buffered.length === 0) return;
    setLines((prev) => {
      const seen = new Set(prev.map(logDedupKey));
      const merged = [...prev];
      for (const l of buffered) {
        const key = logDedupKey(l);
        if (seen.has(key)) continue;
        seen.add(key);
        merged.push(l);
      }
      // 与 acceptLine 保持同一个滚动上限，避免恢复瞬间爆内存。
      return merged.slice(-MAX_LINES);
    });
  }, []);

  // Minimum db_id seen — used as the cursor for loading older history.
  const minDbId = React.useMemo(() => {
    let min = 0;
    for (const l of lines) {
      if (l.db_id && (min === 0 || l.db_id < min)) min = l.db_id;
    }
    return min;
  }, [lines]);

  // Live tail via SSE. on connect, replays whatever is in the ring (includes
  // DB-restored history from the last 100 rows written before restart).
  React.useEffect(() => {
    if (MOCK) {
      setLines(MOCK_LOGS.map((l) => ({ ...l, _epoch: 0 })));
      return;
    }
    let retries = 0;
    let probing = false;
    let openedOnce = false;
    let disconnected = false;
    let awaitingReconnectCheck = false;
    const es = new EventSource(sseUrl("/api/logs/stream?since=0"));
    es.onopen = () => {
      retries = 0;
      if (openedOnce || disconnected) {
        awaitingReconnectCheck = true;
      }
      disconnected = false;
      openedOnce = true;
    };
    es.onmessage = (e) => {
      try {
        const raw = JSON.parse(e.data) as LogLine;
        const prevAtSeq = seenInEpochRef.current.get(raw.seq);
        const seqConflict =
          prevAtSeq !== undefined &&
          ((raw.db_id && prevAtSeq.db_id && raw.db_id !== prevAtSeq.db_id) ||
            prevAtSeq.ts !== raw.ts ||
            prevAtSeq.tag !== raw.tag ||
            prevAtSeq.text !== raw.text);
        const backwardAfterReconnect =
          awaitingReconnectCheck &&
          prevAtSeq === undefined &&
          maxLiveSeqRef.current > 0 &&
          raw.seq < maxLiveSeqRef.current;

        if (seqConflict || backwardAfterReconnect) {
          bootEpochRef.current += 1;
          seenInEpochRef.current.clear();
          maxLiveSeqRef.current = 0;
          awaitingReconnectCheck = false;
        } else if (awaitingReconnectCheck && (prevAtSeq !== undefined || raw.seq >= maxLiveSeqRef.current)) {
          awaitingReconnectCheck = false;
        }

        const epoch = bootEpochRef.current;
        if (raw.seq > maxLiveSeqRef.current) maxLiveSeqRef.current = raw.seq;
        if (!prevAtSeq || seqConflict || backwardAfterReconnect) {
          seenInEpochRef.current.set(raw.seq, {
            db_id: raw.db_id,
            ts: raw.ts,
            tag: raw.tag,
            text: raw.text,
          });
          if (seenInEpochRef.current.size > MAX_LINES * 2) {
            const excess = seenInEpochRef.current.size - MAX_LINES;
            let removed = 0;
            for (const k of seenInEpochRef.current.keys()) {
              seenInEpochRef.current.delete(k);
              if (++removed >= excess) break;
            }
          }
        } else if (raw.db_id && !prevAtSeq.db_id) {
          prevAtSeq.db_id = raw.db_id;
        }

        const l: ClientLogLine = { ...raw, _epoch: epoch };
        // 暂停时不丢帧：先缓冲，恢复时再追加（见 resumeFromPending）。
        if (pausedRef.current) {
          const buffered = pendingRef.current;
          const key = logDedupKey(l);
          if (!buffered.some((x) => logDedupKey(x) === key)) {
            buffered.push(l);
            if (buffered.length > PENDING_LIMIT) buffered.splice(0, buffered.length - PENDING_LIMIT);
            setPendingCount(buffered.length);
          }
          return;
        }
        acceptLine(l);
      } catch {
        /* ignore malformed frame */
      }
    };
    es.onerror = () => {
      disconnected = true;
      // EventSource 自己会重连，但重连失败时它不会告诉我们原因：token 过期 / 被踢下线
      // 与后端重启在 JS 侧完全一样（都是 error + 反复重连），页面只会无限静默重连。
      // 因此连续失败若干次后，用一次普通 http() 请求去问真实状态：http() 遇到 401 会
      // 清 token 并跳登录页；后端只是重启的话它恢复 200，这里继续重连即可。
      retries += 1;
      if (probing || retries < SSE_PROBE_AFTER_RETRIES) return;
      probing = true;
      // 只探状态码，不读数据：http() 在 401 时已经做了清理和跳转；
      // 非 401 错误（后端还在重启）静默忽略，等 EventSource 自己重连。
      void http("/logs?limit=1")
        .catch(() => {
          /* 探测失败不代表要做什么：交给下一轮重连判断 */
        })
        .finally(() => {
          probing = false;
          retries = 0;
        });
    };
    return () => {
      es.close();
      // 卸载时丢掉缓冲：组件已经没了，留着只会拖住内存。
      pendingRef.current = [];
    };
  }, [acceptLine]);

  // 暂停 → 恢复：把缓冲的帧补上，用户不会因为暂停过就永久缺一段日志。
  React.useEffect(() => {
    if (!paused) resumeFromPending();
  }, [paused, resumeFromPending]);

  // F90/R57: 把后端的丢弃计数显示出来。
  //
  // 为什么必须轮询而不能只在挂载时读一次：计数是**生命周期累计值**，一次溢出发出的
  // 环提示帧可能正好被本页丢掉（sub 跳帧），而「现在开始丢了」这件事只能由计数变化
  // 表达。5s 一次、标签页隐藏时不打（useVisibilityAwareInterval）。
  //
  // 走普通 http() 而不是 SSE：SSE 推的是日志帧，不带这个字段。
  const refreshDropped = React.useCallback(() => {
    void http<LogsSnapshot>("/logs?limit=1")
      .then((d) => {
        if (d.dropped) setDropped((cur) => mergeDropped(cur, d.dropped));
      })
      .catch(() => {
        /* 取不到就保持上一次的值：探测失败不代表「没有丢弃」 */
      });
  }, []);
  useVisibilityAwareInterval(refreshDropped, 5000, { enabled: !MOCK });

  // Mark "has more" once we have any db_id in view.
  React.useEffect(() => {
    if (minDbId > 1 && !historyExhaustedRef.current) setHasMore(true);
  }, [minDbId]);

  async function loadOlderHistory() {
    if (loadingHistory) return;
    setLoadingHistory(true);
    setHistoryError("");
    try {
      const params = minDbId > 0 ? `?before=${minDbId}&limit=200` : `?limit=200`;
      // 必须走 http()：它会补 /api 前缀并带上 Authorization 头（开启鉴权后裸 fetch
      // 必然 401），并且把非 2xx 抛成异常——以前 `if (!res.ok) return` 会让按钮点了
      // 毫无反应也没有报错。错误交给 catch 做用户可见提示。
      const data = await http<LogsHistoryPage>(`/logs/history${params}`);
      // 翻页时也拿一次丢弃计数：断档的另一半（DB 通道满 → 行根本没落库）只在
      // history 这条路径上能看到，而它正是「加载更早日志」的用户最需要知道的事。
      setDropped((cur) => mergeDropped(cur, data.dropped));
      // data 可能为 null(204/异常响应),直接取 data.items 会抛 TypeError。
      if (data?.items?.length) {
        const items = data.items;
        // 查看较早历史时自动暂停实时追尾，避免新到的实时日志通过 slice(-MAX_LINES) 立即挤掉刚加载的旧记录。
        pausedRef.current = true;
        setPaused(true);
        stick.current = false;
        // Assign synthetic seq numbers below current minimum to keep dedup working.
        setLines((prev) => {
          const minSeq = prev.reduce((m, l) => Math.min(m, l.seq ?? 0), 0);
          const older: ClientLogLine[] = items.map((l, i) => ({
            ...l,
            seq: minSeq - items.length + i,
            _epoch: -1,
          }));
          // Prepend, dedup by db_id (or epoch+seq), and trim from the newest tail so
          // newly fetched older rows are kept rather than discarded at MAX_LINES.
          const merged = [...older, ...prev];
          const seen = new Set<string>();
          const deduped = merged.filter((l) => {
            const key = logDedupKey(l);
            if (seen.has(key)) return false;
            seen.add(key);
            return true;
          });
          return deduped.slice(0, MAX_LINES);
        });
      }
      const more = data?.has_more ?? false;
      if (!more) historyExhaustedRef.current = true;
      setHasMore(more);
    } catch (e) {
      // 静默失败会让「加载更早日志」看起来毫无反应——把原因显式暴露出来。
      const msg = (e as Error).message || "加载失败";
      setHistoryError(msg);
      toast.error(`加载更早日志失败：${msg}`);
    } finally {
      setLoadingHistory(false);
    }
  }

  const filtered = React.useMemo(() => {
    const needle = q.trim().toLowerCase();
    return lines.filter(
      (l) =>
        (level === "all" || l.level === level) &&
        (!needle || l.text.toLowerCase().includes(needle) || l.tag.toLowerCase().includes(needle)),
    );
  }, [lines, q, level]);

  React.useEffect(() => {
    if (stick.current && !paused) bottom.current?.scrollIntoView();
  }, [filtered, paused]);

  const counts = React.useMemo(() => {
    let warn = 0,
      error = 0;
    for (const l of lines) {
      if (l.level === "warn") warn++;
      else if (l.level === "error") error++;
    }
    return { warn, error, total: lines.length };
  }, [lines]);

  // F90/R57: 后端丢过行就必须说出来，否则页面照着一份缺行的历史让人下判断。
  // 两条提示分开写而不是合成一句，因为补救方式不同：ring 丢的行还在数据库里
  // （「加载更早日志」能找回），db 丢的行**任何方式都找不回**，只能改进配置。
  const droppedRing = dropped?.ring ?? 0;
  const droppedDB = dropped?.db ?? 0;

  return (
    <div className="flex flex-1 flex-col gap-3">
      <div>
        <h1 className="text-xl font-semibold tracking-tight">系统日志</h1>
        <p className="text-muted-foreground text-sm">后端实时日志流(planner / worker / 数据库 / 流量 …)</p>
      </div>
      <div className="flex flex-1 flex-col gap-3">
        <div className="flex flex-wrap items-center gap-2">
          <Input
            placeholder="过滤(文本 / tag)…"
            value={q}
            onChange={(e) => setQ(e.target.value)}
            className="h-8 max-w-xs"
          />
          <div className="flex gap-1">
            {(["all", "info", "warn", "error"] as const).map((lv) => (
              <Button
                key={lv}
                size="sm"
                variant={level === lv ? "default" : "outline"}
                className="h-8"
                onClick={() => setLevel(lv)}
              >
                {lv === "all" ? "全部" : lv}
              </Button>
            ))}
          </div>
          <Button
            size="sm"
            variant={paused ? "default" : "outline"}
            className="h-8"
            onClick={() => {
              const next = !paused;
              pausedRef.current = next;
              setPaused(next);
            }}
          >
            {paused ? "已暂停" : "暂停"}
          </Button>
          <Button
            size="sm"
            variant="outline"
            className="h-8"
            onClick={() => {
              setLines([]);
              // 清空同样要丢掉暂停缓冲，否则恢复暂停会把「已清空」的行又补回来。
              pendingRef.current = [];
              setPendingCount(0);
              seenInEpochRef.current.clear();
              maxLiveSeqRef.current = 0;
              historyExhaustedRef.current = false;
              // hasMore 必须一并复位：列表空了之后 minDbId 归零，按钮若还在，点它
              // 会走 `?limit=200` 拉回**最新**的日志并显示在「加载更早日志」的位置——
              // 语义完全相反，用户以为在看历史，其实是最新的。
              setHasMore(false);
            }}
          >
            清空
          </Button>
          <span className="ml-auto text-xs text-muted-foreground">
            {counts.total} 行 ·{" "}
            <span className="text-amber-600 dark:text-amber-400">{counts.warn} 警告</span> ·{" "}
            <span className="text-red-600 dark:text-red-400">{counts.error} 错误</span>
            {pendingCount > 0 && ` · 暂停中已缓存 ${pendingCount} 行`}
          </span>
        </div>

        {/* F90/R57: 断档必须可见。此前 dropped 只在 API 响应里，UI 零引用——
            后端算了却没人看，等于没算。 */}
        {droppedRing > 0 && (
          <p className="rounded-md border border-amber-500/50 px-3 py-2 text-amber-600 text-xs dark:text-amber-400">
            本次会话已丢弃 {droppedRing} 行日志（环形缓冲上限已满，最旧的被淘汰）。
            请用「加载更早日志」从数据库读取被淘汰的那一段。
          </p>
        )}
        {droppedDB > 0 && (
          <p className="rounded-md border border-red-500/50 px-3 py-2 text-red-600 text-xs dark:text-red-400">
            另有 {droppedDB} 行日志连数据库都没写入（落库通道拥塞），任何方式都无法找回 ——
            下面的历史在这几行上是残缺的，请以数据库侧的日志量为准。
          </p>
        )}

        <div
          onScroll={(e) => {
            const el = e.currentTarget;
            stick.current = el.scrollHeight - el.scrollTop - el.clientHeight < 40;
          }}
          className="h-[calc(100vh-14rem)] overflow-auto rounded-lg border bg-card p-2 font-mono text-xs leading-relaxed"
        >
          {hasMore && (
            <div className="flex justify-center py-2">
              <Button
                size="sm"
                variant="outline"
                className="h-7 text-xs"
                disabled={loadingHistory}
                onClick={loadOlderHistory}
              >
                {loadingHistory ? "加载中…" : "加载更早日志"}
              </Button>
            </div>
          )}
          {historyError && <p className="py-1 text-center text-destructive text-xs">加载更早日志失败：{historyError}</p>}
          {filtered.length === 0 ? (
            <p className="py-10 text-center text-muted-foreground">暂无日志。</p>
          ) : (
            filtered.map((l) => {
              const body =
                l.tag && l.text.startsWith("[" + l.tag + "]")
                  ? l.text.slice(l.tag.length + 2).trimStart()
                  : l.text;
              return (
                <div
                  key={`${l._epoch ?? 0}:${l.seq}:${l.db_id ?? 0}`}
                  className="flex items-start gap-2 px-1 py-0.5 hover:bg-muted/40"
                >
                  <span className={cn("mt-1.5 size-1.5 shrink-0 rounded-full", levelDot[l.level])} />
                  <span className="shrink-0 tabular-nums text-muted-foreground">{fmtTime(l.ts)}</span>
                  {l.tag && (
                    <span className="shrink-0 rounded bg-muted px-1 text-[10px] text-foreground/70">{l.tag}</span>
                  )}
                  <span className={cn("min-w-0 whitespace-pre-wrap break-words", levelTone[l.level])}>{body}</span>
                </div>
              );
            })
          )}
          <div ref={bottom} />
        </div>
      </div>
    </div>
  );
}
