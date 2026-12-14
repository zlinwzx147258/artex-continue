"use client";

import { setClientCookie } from "../cookie.client";
import { setLocalStorageValue } from "../local-storage.client";
import { PREFERENCE_PERSISTENCE, type PreferenceKey } from "./preferences-config";

export async function persistPreference(key: PreferenceKey, value: string) {
  const mode = PREFERENCE_PERSISTENCE[key];

  switch (mode) {
    case "none":
      return;

    // 静态导出无 Node 服务端，server-cookie 退化为浏览器 cookie（写入语义等价）。
    case "server-cookie":
    case "client-cookie":
      // "use client" 只表示这是 Client Component，Next 仍会在服务端预渲染它：
      // 渲染期/非浏览器环境调用会因 document 未定义抛 ReferenceError，并被 async
      // 包成 rejected Promise —— 而调用方全是 `void persistPreference(...)`
      // 的 fire-and-forget 写法，异常被静默吞掉且产生 unhandled rejection。
      if (typeof document === "undefined") return;
      // 浏览器侧同样会抛：隐私模式 / 第三方上下文里写 document.cookie 抛 SecurityError
      // （见 app/(main)/layout.tsx 里对同一风险的 try/catch）。localStorage 分支有
      // setLocalStorageValue 自带的 try/catch 兜住，这条分支没有 —— 不包住的话，
      // 一次切换主题就会产生 unhandled rejection。写失败不影响内存中的偏好状态。
      try {
        setClientCookie(key, value);
      } catch {
        // 忽略：cookie 写不进去只影响下次刷新，不应让调用方（fire-and-forget）失败。
      }
      return;

    case "localStorage":
      if (typeof window === "undefined") return;
      setLocalStorageValue(key, value);
      return;

    default:
      return;
  }
}
