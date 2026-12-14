"use client";

import { createContext, useContext, useEffect, useRef, useState } from "react";

import { type StoreApi, useStore } from "zustand";

import { api } from "@/lib/api";
import { auth } from "@/lib/auth";
import { type FontKey, fontRegistry } from "@/lib/fonts/registry";
import { getLocalStorageValue, setLocalStorageValue } from "@/lib/local-storage.client";
import { MOCK } from "@/lib/mock/enabled";
import {
  CONTENT_LAYOUT_VALUES,
  NAVBAR_STYLE_VALUES,
  SIDEBAR_COLLAPSIBLE_VALUES,
  SIDEBAR_VARIANT_VALUES,
} from "@/lib/preferences/layout";
import { TASK_MODE_VALUES, WORK_MODE_STORAGE_KEY } from "@/lib/preferences/preferences-config";
import { THEME_MODE_VALUES, THEME_PRESET_VALUES } from "@/lib/preferences/theme";
import { applyThemeMode, subscribeToSystemTheme } from "@/lib/preferences/theme-utils";
import type { TaskMode } from "@/lib/types";

import { createPreferencesStore, type PreferencesState } from "./preferences-store";

const PreferencesStoreContext = createContext<StoreApi<PreferencesState> | null>(null);

const FONT_VALUES = Object.keys(fontRegistry) as FontKey[];

function getSafeValue<T extends string>(raw: string | null, allowed: readonly T[]): T | undefined {
  if (!raw) return undefined;
  return allowed.includes(raw as T) ? (raw as T) : undefined;
}

function readDomState(): Partial<PreferencesState> {
  const root = document.documentElement;

  const themeModeAttr = getSafeValue(root.getAttribute("data-theme-mode"), THEME_MODE_VALUES);
  const resolvedMode = root.classList.contains("dark") ? "dark" : "light";

  return {
    themeMode: themeModeAttr ?? resolvedMode,
    resolvedThemeMode: resolvedMode,
    themePreset: getSafeValue(root.getAttribute("data-theme-preset"), THEME_PRESET_VALUES),
    font: getSafeValue(root.getAttribute("data-font"), FONT_VALUES),
    contentLayout: getSafeValue(root.getAttribute("data-content-layout"), CONTENT_LAYOUT_VALUES),
    navbarStyle: getSafeValue(root.getAttribute("data-navbar-style"), NAVBAR_STYLE_VALUES),
    sidebarVariant: getSafeValue(root.getAttribute("data-sidebar-variant"), SIDEBAR_VARIANT_VALUES),
    sidebarCollapsible: getSafeValue(root.getAttribute("data-sidebar-collapsible"), SIDEBAR_COLLAPSIBLE_VALUES),
  };
}

export const PreferencesStoreProvider = ({
  children,
  themeMode,
  themePreset,
  font,
  contentLayout,
  navbarStyle,
}: {
  children: React.ReactNode;
  themeMode: PreferencesState["themeMode"];
  themePreset: PreferencesState["themePreset"];
  font: PreferencesState["font"];
  contentLayout: PreferencesState["contentLayout"];
  navbarStyle: PreferencesState["navbarStyle"];
}) => {
  const [store] = useState<StoreApi<PreferencesState>>(() =>
    createPreferencesStore({
      themeMode,
      themePreset,
      font,
      contentLayout,
      navbarStyle,
    }),
  );

  const domSnapshotRef = useRef<Partial<PreferencesState> | null>(null);
  const workModeTouchedRef = useRef(false);

  useEffect(() => {
    const domState = readDomState();
    domSnapshotRef.current = domState;

    // 只合并【确有值】的键：readDomState 在属性缺失或值不在白名单时会显式返回
    // undefined（例如升级后 cookie/localStorage 里残留的旧 preset 名，被 boot script
    // 原样写回 data-* 属性）。直接 `...domState` 会把这些键覆盖成 undefined，丢掉
    // props/默认值初始化的有效状态，下游受控 Select 与 Sidebar 都会渲染错乱。
    const definedDomState = Object.fromEntries(
      Object.entries(domState).filter(([, value]) => value !== undefined),
    ) as Partial<PreferencesState>;

    const storedWorkMode = getSafeValue<TaskMode>(getLocalStorageValue(WORK_MODE_STORAGE_KEY), TASK_MODE_VALUES);

    store.setState((prev) => ({
      ...prev,
      ...definedDomState,
      ...(storedWorkMode ? { workMode: storedWorkMode } : {}),
      isSynced: true,
    }));

    const unsubscribeWorkMode = store.subscribe((s, p) => {
      if (s.workMode !== p.workMode) {
        workModeTouchedRef.current = true;
        setLocalStorageValue(WORK_MODE_STORAGE_KEY, s.workMode);
      }
    });

    // 仅在已登录或演示模式下向后端同步默认模式，避免 /login、/setup 触发多余 401。
    let alive = true;
    let hasSession = MOCK;
    if (!hasSession) {
      try {
        hasSession = Boolean(auth.getToken());
      } catch {
        hasSession = false;
      }
    }
    if (hasSession) {
      api
        .settings()
        .then((s) => {
          if (!alive || workModeTouchedRef.current) return;
          const remote = getSafeValue<TaskMode>(s.default_task_mode ?? null, TASK_MODE_VALUES);
          if (remote && !storedWorkMode && remote !== store.getState().workMode) {
            store.setState((prev) => ({ ...prev, workMode: remote }));
            setLocalStorageValue(WORK_MODE_STORAGE_KEY, remote);
          }
        })
        .catch(() => {
          /* Best-effort sync; keep local preference on transient errors. */
        });
    }

    return () => {
      alive = false;
      unsubscribeWorkMode();
    };
  }, [store]);

  useEffect(() => {
    let unsubscribeMedia: (() => void) | undefined;

    const applyFromMode = (mode: PreferencesState["themeMode"]) => {
      unsubscribeMedia?.();
      const resolved = applyThemeMode(mode);
      store.setState((prev) => ({ ...prev, resolvedThemeMode: resolved }));

      if (mode === "system") {
        unsubscribeMedia = subscribeToSystemTheme(() => {
          const next = applyThemeMode("system");
          store.setState((prev) => ({ ...prev, resolvedThemeMode: next }));
        });
      }
    };

    const startMode = domSnapshotRef.current?.themeMode ?? store.getState().themeMode;
    applyFromMode(startMode);

    const unsubscribeStore = store.subscribe((s, p) => {
      if (s.themeMode !== p.themeMode) applyFromMode(s.themeMode);
    });

    return () => {
      unsubscribeMedia?.();
      unsubscribeStore();
    };
  }, [store]);

  return <PreferencesStoreContext.Provider value={store}>{children}</PreferencesStoreContext.Provider>;
};

export const usePreferencesStore = <T,>(selector: (state: PreferencesState) => T): T => {
  const store = useContext(PreferencesStoreContext);
  if (!store) throw new Error("Missing PreferencesStoreProvider");
  return useStore(store, selector);
};
