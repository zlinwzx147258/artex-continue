"use client";

import * as React from "react";
import Link from "next/link";

import { BriefcaseIcon, ShieldIcon } from "lucide-react";
import { useShallow } from "zustand/react/shallow";

import {
  Sidebar,
  SidebarContent,
  SidebarFooter,
  SidebarHeader,
  SidebarMenu,
  SidebarMenuButton,
  SidebarMenuItem,
  useSidebar,
} from "@/components/ui/sidebar";
import { APP_CONFIG } from "@/config/app-config";
import { useCurrentUser } from "@/hooks/use-current-user";
import { api } from "@/lib/api";
import { setLocalStorageValue } from "@/lib/local-storage.client";
import { WORK_MODE_STORAGE_KEY } from "@/lib/preferences/preferences-config";
import type { TaskMode } from "@/lib/types";
import { cn } from "@/lib/utils";
import { filterSidebarItemsForMode, sidebarItems } from "@/navigation/sidebar/sidebar-items";
import { usePreferencesStore } from "@/stores/preferences/preferences-provider";

import { NavMain } from "./nav-main";
import { NavUser } from "./nav-user";

// 占位用户：仅用于「未登录 / 尚未解析出用户」时的展示，刻意不带 role，
// 避免再次出现伪造 operator 身份的问题。
const FALLBACK_USER = { name: "未登录", email: "", avatar: "" };

function WorkModeSwitcher({
  mode,
  onSelect,
}: {
  readonly mode: TaskMode;
  readonly onSelect: (next: TaskMode) => void;
}) {
  const { state, isMobile } = useSidebar();
  const collapsed = state === "collapsed" && !isMobile;

  if (collapsed) {
    const next: TaskMode = mode === "general" ? "security" : "general";
    return (
      <SidebarMenu>
        <SidebarMenuItem>
          <SidebarMenuButton
            type="button"
            tooltip={mode === "general" ? "当前：通用工作（点击切换安全渗透）" : "当前：安全渗透（点击切换通用工作）"}
            onClick={() => onSelect(next)}
            className={cn(
              "justify-center",
              mode === "general"
                ? "bg-blue-500/12 text-blue-600 hover:bg-blue-500/20 dark:text-blue-400"
                : "bg-emerald-500/12 text-emerald-600 hover:bg-emerald-500/20 dark:text-emerald-400",
            )}
          >
            {mode === "general" ? <BriefcaseIcon className="size-4" /> : <ShieldIcon className="size-4" />}
          </SidebarMenuButton>
        </SidebarMenuItem>
      </SidebarMenu>
    );
  }

  return (
    <div
      role="tablist"
      aria-label="工作模式切换"
      className="bg-muted/70 grid grid-cols-2 gap-1 rounded-lg border p-0.5 text-xs"
    >
      <button
        type="button"
        role="tab"
        aria-selected={mode === "general"}
        onClick={() => onSelect("general")}
        className={cn(
          "flex items-center justify-center gap-1.5 rounded-md px-2 py-1.5 font-medium transition-all",
          mode === "general"
            ? "bg-background text-blue-600 shadow-xs ring-1 ring-blue-500/25 dark:text-blue-400"
            : "text-muted-foreground hover:text-foreground",
        )}
      >
        <BriefcaseIcon className="size-3.5 shrink-0" />
        <span className="truncate">通用工作</span>
      </button>
      <button
        type="button"
        role="tab"
        aria-selected={mode === "security"}
        onClick={() => onSelect("security")}
        className={cn(
          "flex items-center justify-center gap-1.5 rounded-md px-2 py-1.5 font-medium transition-all",
          mode === "security"
            ? "bg-background text-emerald-600 shadow-xs ring-1 ring-emerald-500/25 dark:text-emerald-400"
            : "text-muted-foreground hover:text-foreground",
        )}
      >
        <ShieldIcon className="size-3.5 shrink-0" />
        <span className="truncate">安全渗透</span>
      </button>
    </div>
  );
}

export function AppSidebar({ ...props }: React.ComponentProps<typeof Sidebar>) {
  const currentUser = useCurrentUser();
  const { sidebarVariant, sidebarCollapsible, isSynced, workMode, setWorkMode } = usePreferencesStore(
    useShallow((s) => ({
      sidebarVariant: s.sidebarVariant,
      sidebarCollapsible: s.sidebarCollapsible,
      isSynced: s.isSynced,
      workMode: s.workMode,
      setWorkMode: s.setWorkMode,
    })),
  );

  const variant = isSynced ? sidebarVariant : props.variant;
  const collapsible = isSynced ? sidebarCollapsible : props.collapsible;

  const handleModeSelect = React.useCallback(
    (next: TaskMode) => {
      if (next === workMode) return;
      setWorkMode(next);
      setLocalStorageValue(WORK_MODE_STORAGE_KEY, next);
      // Best-effort sync to backend default_task_mode so new sessions & settings stay aligned.
      api.setSettings({ default_task_mode: next }).catch(() => {
        /* Keep local preference if backend is unreachable. */
      });
    },
    [workMode, setWorkMode],
  );

  const visibleItems = React.useMemo(() => filterSidebarItemsForMode(sidebarItems, workMode), [workMode]);

  return (
    <Sidebar {...props} variant={variant} collapsible={collapsible}>
      <SidebarHeader className="gap-2">
        <SidebarMenu>
          <SidebarMenuItem>
            <SidebarMenuButton asChild>
              <Link prefetch={false} href="/function/tasks">
                {/* eslint-disable-next-line @next/next/no-img-element */}
                <img src="/logo.png" alt="ARTEX" width={40} height={40} className="shrink-0" />
                <span className="font-semibold text-base">{APP_CONFIG.name}</span>
              </Link>
            </SidebarMenuButton>
          </SidebarMenuItem>
        </SidebarMenu>
        <WorkModeSwitcher mode={workMode} onSelect={handleModeSelect} />
      </SidebarHeader>
      <SidebarContent>
        <NavMain items={visibleItems} />
      </SidebarContent>
      <SidebarFooter>
        {/* useCurrentUser 现在可能为 null（未登录/无 token）：NavUser 已有非空兜底，
            这里只把 user 收敛成空对象即可，避免整块侧栏在会话恢复前闪空。 */}
        <NavUser user={currentUser ?? FALLBACK_USER} />
      </SidebarFooter>
    </Sidebar>
  );
}
