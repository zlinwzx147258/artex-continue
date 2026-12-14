"use client";

import * as React from "react";

/**
 * 轮询定时器，但标签页隐藏时暂停。
 *
 * 背景：这些轮询原本一律用裸 setInterval，切到别的标签页后仍然照常打后端
 * （发现页 3s、概览页 3s 打 5 个接口、会话页 2s/5s…）。后台标签页的轮询结果没人看，
 * 只是白烧后端的 CPU 和连接池。此前只有 use-side-questions 自己写了 visibilitychange，
 * 其余全是裸 setInterval——这里把那段逻辑抽出来共用。
 *
 * 语义：
 *   - 隐藏期间的 tick 直接跳过，不发请求；
 *   - 从后台切回前台时立刻补跑一次，而不是干等下一个 tick（否则用户切回来会看到
 *     最长一整个间隔的旧数据）；
 *   - 回调走 ref / 闭包，回调换身份不会重建定时器。
 *
 * 调用方仍然负责自己的「卸载后不要写 state」保护（effect 内的 cancelled 标志）——
 * 这里只接管调度，不接管取消语义，cleanup 后不会再触发任何回调。
 */

export type VisibilityAwareIntervalOptions = {
  /** 是否在注册时立刻跑一次；默认 true。调用方已自行打过首轮时传 false 避免重复请求。 */
  immediate?: boolean;
};

/**
 * 非 hook 版本：给「回调定义在 effect 内部、必须闭包捕获 effect 局部变量」的场景用。
 * 返回值是停止函数（等价于 clearInterval + removeEventListener）。
 *
 * 之所以需要它：概要页的 load() 闭包了 effect 内的 cancelled/loading，把它提到组件层
 * 去配合 hook 会引入一大片改动，风险远大于收益。共享的调度语义只有一份（下面 hook
 * 也是复用它），所以不存在两套行为。
 */
export function startVisibilityAwareInterval(
  callback: () => void,
  intervalMs: number,
  options: VisibilityAwareIntervalOptions = {},
): () => void {
  const { immediate = true } = options;
  // 非浏览器环境（SSR/测试）没有 document，或调用方要求停用：返回一个 no-op 停止函数。
  if (intervalMs <= 0 || typeof document === "undefined") {
    return () => {
      // 没有启动过定时器，无需清理。
    };
  }
  const hidden = () => document.hidden;
  const tick = () => {
    if (hidden()) return; // 隐藏时不打后端
    callback();
  };
  if (immediate && !hidden()) callback();
  const timer = setInterval(tick, intervalMs);
  // 切回前台立刻补一次，别让用户先看到一屏旧数据。
  const onVisible = () => {
    if (!hidden()) callback();
  };
  document.addEventListener("visibilitychange", onVisible);
  return () => {
    clearInterval(timer);
    document.removeEventListener("visibilitychange", onVisible);
  };
}

/**
 * hook 版本：回调是组件层的稳定引用（useCallback / 内联箭头均可）时用这个。
 * 卸载时自动停止；依赖只有 intervalMs / enabled / immediate，不会因为回调换身份而重建。
 */
export function useVisibilityAwareInterval(
  callback: () => void,
  intervalMs: number,
  options: VisibilityAwareIntervalOptions & { enabled?: boolean } = {},
) {
  const { immediate = true, enabled = true } = options;
  const callbackRef = React.useRef(callback);
  // 每次渲染后同步最新回调，让下面的 effect 只依赖 intervalMs/enabled/immediate。
  React.useEffect(() => {
    callbackRef.current = callback;
  });

  React.useEffect(() => {
    if (!enabled) return;
    return startVisibilityAwareInterval(
      () => {
        callbackRef.current();
      },
      intervalMs,
      { immediate },
    );
  }, [intervalMs, enabled, immediate]);
}
