import { http } from "@/lib/api";

export interface SideModel {
  model: string;
  name: string;
  format: string;
  profile_id: number;
}
export interface SideExchange {
  id: string;
  ordinal: number;
  client_request_id: string;
  question: string;
  answer: string;
  status: "running" | "completed" | "failed" | "cancelled" | "interrupted";
  error?: string;
  model: SideModel;
  snapshot_at: string;
  created_at: string;
  sequence: number;
  context?: {
    phase?: "preparing" | "summarizing_history" | "compressing_snapshot" | "retrying" | "answering";
    recent_exchanges: number;
    history_summarized: boolean;
    snapshot_summarized: boolean;
    estimated_input_tokens?: number;
    input_budget?: number;
    output_tokens?: number;
    overflow_retried?: boolean;
  };
}
export interface SideHistory {
  items: SideExchange[];
  current: SideExchange | null;
  next_cursor: number;
  snapshot: { captured_at: string; model: SideModel; available: boolean; reason: string } | null;
}

// 侧问面板按 2s 轮询，而后端一次回答可能很慢：http/fetch 自身没有超时，一旦上游挂住，
// 请求会无限堆积、面板永远停在 loading。这里统一注入硬超时，并把外部 signal（切换 parent
// / 关闭面板 / 卸载时 cleanup 调用）桥接进来，让在途请求可以被真正中止。
// 15s 是给「读/写一次回答」用的；clear 是批量删除，见 SIDE_CLEAR_TIMEOUT_MS。
export const SIDE_REQUEST_TIMEOUT_MS = 15000;

// fix(F45/F49): clear 走的是 `DELETE .../side-questions`，后端在 flushMu 下串行执行
// 「等在途 flush（每个快照 3s 超时）→ ClearSideHistory 事务（UPDATE 会话行 +
// DELETE 全部 side_question_requests）」。历史很大或恰好撞上一次慢 flush 时，单次请求
// 本身就可能超过 15s，前端却先抛「请求超时，请重试」——此时后端的删除往往已经提交，
// 用户重试得到的是一个「看起来失败但实际成功」的假象。
// 删除是幂等的（重复删除等价于已清空），所以放宽到 60s 只增加等待上限，不会带来重复副作用。
export const SIDE_CLEAR_TIMEOUT_MS = 60000;

async function request<T>(
  path: string,
  method = "GET",
  body?: unknown,
  signal?: AbortSignal,
  // 可选超时：不传则沿用 SIDE_REQUEST_TIMEOUT_MS，现有调用点语义完全不变。
  timeoutMs: number = SIDE_REQUEST_TIMEOUT_MS,
): Promise<T> {
  const controller = new AbortController();
  let timedOut = false;
  const abort = () => controller.abort();
  const timer = setTimeout(() => {
    timedOut = true;
    controller.abort();
  }, timeoutMs);
  if (signal?.aborted) abort();
  else signal?.addEventListener("abort", abort, { once: true });
  try {
    return await http<T>(path.replace(/^\/api/, ""), {
      method,
      body: body === undefined ? undefined : JSON.stringify(body),
      signal: controller.signal,
      // http() 自己也有一个默认 30s 的定时器，且调用方带 signal 时会 mergeAbortSignals
      // 把两者并到一起 —— 不关掉它，SIDE_CLEAR_TIMEOUT_MS=60s 永远到不了：clear 会在 30s
      // 被 http 的内层 abort 掉，抛出的还是 http 的 TimeoutError 文案而不是本函数的
      // 「请求超时，请重试」，F45/F49 的修复目标落空。这里统一由本函数的定时器负责
      // （request 自身始终带超时，关掉内层不会失去保护）。
      timeoutMs: 0,
    });
  } catch (err) {
    // 区分「超时」与「调用方主动取消」，两者都表现为 AbortError，但文案不同。
    if (timedOut) throw new Error("请求超时，请重试");
    if (signal?.aborted) throw new Error("请求已取消");
    throw err;
  } finally {
    clearTimeout(timer);
    signal?.removeEventListener("abort", abort);
  }
}

export const sideAPI = {
  // 历史必须归一化后再交给调用方:items 一旦不是数组,消费端的 setState updater 会抛,
  // 而 React 会把 updater 的异常推迟到 render 阶段重抛 —— 那时调用方的 catch 已经够不着,
  // 整页直接被错误边界接管。
  // 可选 signal 是新增参数，老调用方（不传）行为不变。
  history: async (parent: string, before = 0, signal?: AbortSignal) => {
    const data = await request<Partial<SideHistory>>(
      `${parent}/side-questions?before=${before}`,
      "GET",
      undefined,
      signal,
    );
    return {
      items: Array.isArray(data?.items) ? data.items : [],
      current: data?.current ?? null,
      next_cursor: Number(data?.next_cursor) || 0,
      snapshot: data?.snapshot ?? null,
    } satisfies SideHistory;
  },
  ask: (parent: string, question: string, client_request_id: string, signal?: AbortSignal) =>
    request<SideExchange>(`${parent}/side-questions`, "POST", { question, client_request_id }, signal),
  // 删除用更长的超时：见 SIDE_CLEAR_TIMEOUT_MS 的说明。签名不变（signal 仍是第 2 个参数），
  // 调用方 use-side-questions.ts 不需要改动。
  clear: (parent: string, signal?: AbortSignal) =>
    request(`${parent}/side-questions`, "DELETE", undefined, signal, SIDE_CLEAR_TIMEOUT_MS),
  cancel: (id: string, signal?: AbortSignal) => request(`/api/side-questions/${id}/cancel`, "POST", undefined, signal),
};

export function isBtwCommand(text: string) {
  return /^\/btw(?:\s|$)/.test(text.trim());
}
