"use client";

import { useCallback, useEffect, useRef, useState } from "react";

import { toast } from "sonner";

import { http, sseUrl } from "@/lib/api";
import { isBtwCommand, type SideExchange, type SideHistory, sideAPI } from "@/lib/side-questions";

// SSE 连续出错到这个次数后，用一次普通 http() 请求探测后端状态（见下方 error 监听）。
const SSE_PROBE_AFTER_RETRIES = 3;

// crypto.randomUUID 仅在安全上下文可用(https/localhost);经 IP+http 访问时降级。
function newSideRequestID(): string {
  return (
    globalThis.crypto?.randomUUID?.() ?? `btw-${Date.now().toString(36)}-${Math.random().toString(36).slice(2, 12)}`
  );
}

function merge(old: SideExchange[], incoming: SideExchange[]) {
  const byID = new Map(old.map((item) => [item.id, item]));
  for (const item of incoming) {
    if ((byID.get(item.id)?.sequence ?? -1) <= item.sequence) byID.set(item.id, item);
  }
  return [...byID.values()].sort((a, b) => a.ordinal - b.ordinal);
}

// 轮询间隔抽成常量：后端慢时保持可预期，也便于与 in-flight 去重配合。
const SIDE_POLL_INTERVAL_MS = 2000;

export function useSideQuestions(parent: string | null) {
  const [stateParent, setStateParent] = useState(parent);
  const current = stateParent === parent;
  const [open, setOpen] = useState(false);
  const [items, setItems] = useState<SideExchange[]>([]);
  const [snapshot, setSnapshot] = useState<SideHistory["snapshot"]>(null);
  const [draft, setDraft] = useState("");
  const [busy, setBusy] = useState(false);
  const [loading, setLoading] = useState(false);
  const [nextCursor, setNextCursor] = useState(0);
  const [error, setError] = useState("");
  const [loadError, setLoadError] = useState("");
  const epoch = useRef(0);
  const [streamEpoch, setStreamEpoch] = useState(0);
  const cursor = useRef(0);
  const submitting = useRef(false);
  const retry = useRef<{ question: string; id: string } | null>(null);
  const accepted = useRef<{ id: string; question: string } | null>(null);
  // SSE 连续出错计数 / 探测互斥：用于 token 过期时的 401 探测。
  const sseRetriesRef = useRef(0);
  const sseProbingRef = useRef(false);
  const running = current ? items.find((item) => item.status === "running") : undefined;
  const runningID = running?.id;

  const restoreFailedDraft = useCallback((incoming: SideExchange[]) => {
    const pending = accepted.current;
    if (!pending) return;
    const item = incoming.find((entry) => entry.id === pending.id);
    if (!item || item.status === "running") return;
    accepted.current = null;
    if (item.status === "failed" || item.status === "interrupted") {
      setDraft((old) => old || pending.question);
    }
  }, []);

  const load = useCallback(
    async (before = 0, signal?: AbortSignal) => {
      if (!parent) return;
      const version = epoch.current;
      try {
        const data = await sideAPI.history(parent, before, signal);
        // 被取消的请求不写状态：调用方已在 cleanup 里丢弃这批数据。
        if (version !== epoch.current || signal?.aborted) return;
        setItems((old) => merge(old, data.items));
        restoreFailedDraft(data.items);
        setSnapshot(data.snapshot);
        setLoadError("");
        if (before || !cursor.current) {
          cursor.current = data.next_cursor;
          setNextCursor(data.next_cursor);
        }
      } catch (err) {
        // 主动取消（关闭面板/卸载/切换 parent）不是错误，不要写进 loadError。
        if (version === epoch.current && !signal?.aborted) setLoadError((err as Error).message);
      }
    },
    [parent, restoreFailedDraft],
  );

  useEffect(() => {
    epoch.current++;
    setStateParent(parent);
    setItems([]);
    setSnapshot(null);
    setNextCursor(0);
    setDraft("");
    setError("");
    setLoadError("");
    setBusy(false);
    submitting.current = false;
    retry.current = null;
    accepted.current = null;
    cursor.current = 0;
    if (!parent) {
      setOpen(false);
      setLoading(false);
      return;
    }
    const version = epoch.current;
    setLoading(true);
    void sideAPI
      .history(parent)
      .then((data) => {
        if (version !== epoch.current) return;
        setItems((old) => merge(old, data.items));
        setSnapshot(data.snapshot);
        setNextCursor(data.next_cursor);
        cursor.current = data.next_cursor;
      })
      .catch((err: Error) => {
        if (version === epoch.current) setError(err.message);
      })
      .finally(() => {
        if (version === epoch.current) setLoading(false);
      });
    return () => {
      epoch.current++;
    };
  }, [parent]);

  // 轮询：in-flight 去重 + 页面隐藏时停轮询 + 恢复可见立即刷新一次。
  // 没有去重时，只要后端响应慢于 2s，定时器就会不断叠加请求（请求风暴）。
  useEffect(() => {
    if (!open || !parent) return;
    let inFlight = false;
    const controller = new AbortController();
    const tick = async () => {
      if (inFlight) return; // 上一轮还没回来，跳过本次 tick
      if (typeof document !== "undefined" && document.hidden) return; // 隐藏时不必拉历史
      inFlight = true;
      try {
        await load(0, controller.signal);
      } finally {
        inFlight = false;
      }
    };
    void tick();
    const timer = setInterval(() => void tick(), SIDE_POLL_INTERVAL_MS);
    // 从后台标签页切回来时立刻对齐一次，而不是等下一个 tick。
    const onVisible = () => {
      if (!document.hidden) void tick();
    };
    document.addEventListener("visibilitychange", onVisible);
    return () => {
      clearInterval(timer);
      document.removeEventListener("visibilitychange", onVisible);
      controller.abort();
    };
  }, [open, parent, load]);

  // biome-ignore lint/correctness/useExhaustiveDependencies: Reconnect after a clear attempt invalidates older callbacks.
  useEffect(() => {
    if (!runningID) return;
    const version = epoch.current;
    const stream = new EventSource(sseUrl(`/api/side-questions/${runningID}/events`));
    stream.addEventListener("open", () => {
      sseRetriesRef.current = 0;
    });
    stream.addEventListener("error", () => {
      // EventSource 会自己重连，但它不暴露状态码：token 过期时这里只会带着挂载时
      // 固化的（已失效的）query token 无限重连，页面永远不知道要跳登录。连续失败
      // 若干次后用一次受鉴权保护的 http() 探真实状态（不能探免鉴权的 /health）——
      // 401 由 http() 负责清 token + 跳登录。
      sseRetriesRef.current += 1;
      if (sseProbingRef.current || sseRetriesRef.current < SSE_PROBE_AFTER_RETRIES) return;
      sseProbingRef.current = true;
      void http("/logs?limit=1")
        .catch((err) => {
          if (err instanceof Error && err.name === "AuthError") {
            stream.close();
          }
        })
        .finally(() => {
          sseProbingRef.current = false;
          sseRetriesRef.current = 0;
        });
    });
    stream.addEventListener("snapshot", (event) => {
      if (version !== epoch.current) return;
      try {
        const item = JSON.parse((event as MessageEvent).data) as SideExchange;
        if (item.id !== runningID) return;
        setItems((old) => merge(old, [item]));
        restoreFailedDraft([item]);
        if (item.status !== "running") stream.close();
      } catch {
        setError("旁路数据解析失败，请重新打开面板");
      }
    });
    stream.addEventListener("cleared", () => {
      stream.close();
      if (version === epoch.current) setItems([]);
    });
    return () => stream.close();
  }, [runningID, streamEpoch, restoreFailedDraft]);

  const ask = async (input: string) => {
    const question = input.trim();
    if (!parent || !question || submitting.current || running) return;
    const version = epoch.current;
    submitting.current = true;
    setBusy(true);
    setError("");
    setDraft(question);
    setOpen(true);
    if (retry.current?.question !== question) retry.current = { question, id: newSideRequestID() };
    try {
      const item = await sideAPI.ask(parent, question, retry.current.id);
      if (version !== epoch.current) return;
      setItems((old) => merge(old, [item]));
      accepted.current = { id: item.id, question };
      setDraft("");
      setError("");
      retry.current = null;
      // epoch 可能在 await 期间变化（切换 parent / clear），那就不要再补一次历史。
      if (version === epoch.current) void load();
    } catch (err) {
      if (version === epoch.current) {
        setError((err as Error).message);
      }
    } finally {
      if (version === epoch.current) {
        submitting.current = false;
        setBusy(false);
      }
    }
  };

  const handleCommand = (text: string, clear: () => void) => {
    if (!parent || !isBtwCommand(text)) return false;
    const question = text.trim().slice(4).trim();
    setOpen(true);
    clear();
    if (question) {
      setDraft(question);
      void ask(question);
    }
    return true;
  };

  const clear = async () => {
    if (!parent || submitting.current) return;
    submitting.current = true;
    setBusy(true);
    const version = ++epoch.current;
    try {
      await sideAPI.clear(parent);
      if (version !== epoch.current) return;
      setItems([]);
      setNextCursor(0);
      cursor.current = 0;
      setError("");
      retry.current = null;
      accepted.current = null;
    } catch (err) {
      if (version === epoch.current) toast.error((err as Error).message);
    } finally {
      if (version === epoch.current) {
        submitting.current = false;
        setBusy(false);
        setStreamEpoch((value) => value + 1);
        // 与 ask 同理：epoch 已经变化时这次刷新是多余的（新 parent 自己会拉）。
        if (version === epoch.current) void load();
      }
    }
  };

  const stop = async () => {
    if (running) {
      try {
        await sideAPI.cancel(running.id);
      } catch (err) {
        toast.error((err as Error).message);
      }
    }
  };
  return {
    open,
    setOpen,
    items: current ? items : [],
    snapshot: current ? snapshot : null,
    draft: current ? draft : "",
    setDraft,
    busy: current && busy,
    loading: !current || loading,
    error: current ? error || loadError : "",
    running,
    nextCursor: current ? nextCursor : 0,
    load,
    ask,
    handleCommand,
    clear,
    stop,
    enabled: !!parent,
  };
}

export type SideQuestions = ReturnType<typeof useSideQuestions>;
