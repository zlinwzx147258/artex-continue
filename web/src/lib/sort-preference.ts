"use client";

import * as React from "react";

import { getLocalStorageValue, setLocalStorageValue } from "@/lib/local-storage.client";

export type SortDirection = "asc" | "desc";

export interface SortPreference<Field extends string> {
  field: Field;
  direction: SortDirection;
}

export function useStoredSortPreference<Field extends string>(
  key: string,
  fields: readonly Field[],
  defaultField: Field,
  defaultDirection: SortDirection,
) {
  const defaultPreference = React.useMemo<SortPreference<Field>>(
    () => ({ field: defaultField, direction: defaultDirection }),
    [defaultField, defaultDirection],
  );
  // 把 key、preference、hydrated 打包进同一份 state：切换 key 时的同一个 commit 里，
  // Effect 1 只排队 setState（不改变当前 render 的 state.key），Effect 2 见到
  // state.key !== key 直接跳过，彻底杜绝旧 key 的排序偏好覆盖新 key 的 localStorage。
  const [state, setState] = React.useState<{
    key: string;
    preference: SortPreference<Field>;
    hydrated: boolean;
  }>(() => ({
    key,
    preference: defaultPreference,
    hydrated: false,
  }));

  React.useEffect(() => {
    // key 变化（切换列表）：先从该列表自己的默认值起步，再尝试用存储值覆盖。
    let next = defaultPreference;
    const raw = getLocalStorageValue(key);
    if (raw) {
      try {
        const parsed = JSON.parse(raw) as Partial<SortPreference<string>>;
        const field = fields.find((candidate) => candidate === parsed.field);
        const direction = parsed.direction === "asc" || parsed.direction === "desc" ? parsed.direction : null;
        if (field && direction) next = { field, direction };
      } catch {
        // Ignore malformed or legacy preferences and retain the current default.
      }
    }
    setState({ key, preference: next, hydrated: true });
  }, [fields, key, defaultPreference]);

  React.useEffect(() => {
    // 只有「state 本身已经从当前 key 加载完成」时才落盘，杜绝旧 key 的偏好写入新 key。
    if (!state.hydrated || state.key !== key) return;
    setLocalStorageValue(key, JSON.stringify(state.preference));
  }, [key, state]);

  const setPreference = React.useCallback<React.Dispatch<React.SetStateAction<SortPreference<Field>>>>(
    (action) => {
      setState((prev) => {
        const base = prev.key === key ? prev.preference : defaultPreference;
        const nextPreference = typeof action === "function" ? action(base) : action;
        return { key, preference: nextPreference, hydrated: true };
      });
    },
    [key, defaultPreference],
  );

  const preference = state.key === key ? state.preference : defaultPreference;
  return [preference, setPreference] as const;
}
