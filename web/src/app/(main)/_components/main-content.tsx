"use client";

import { type ReactNode, useEffect, useState } from "react";

import { usePathname } from "next/navigation";

import { Separator } from "@/components/ui/separator";
import { SidebarTrigger } from "@/components/ui/sidebar";
import { useCurrentUser } from "@/hooks/use-current-user";
import { api } from "@/lib/api";
import { MOCK } from "@/lib/mock/enabled";
import { cn } from "@/lib/utils";

import { ProxyStatusPill } from "./proxy-status-pill";
import { AccountSwitcher } from "./sidebar/account-switcher";
import { LayoutControls } from "./sidebar/layout-controls";
import { SearchDialog } from "./sidebar/search-dialog";
import { ThemeSwitcher } from "./sidebar/theme-switcher";
import { UpdateBadge } from "./update-badge";

// 任务详情页保持原样：它自带头部/Tabs 与内边距，这里不再叠加全局头部和 padding。
function isFullBleed(pathname: string) {
  const p = (() => {
    try {
      return decodeURIComponent(pathname);
    } catch {
      return pathname;
    }
  })();
  // 静态导出开了 trailingSlash，列表页自身的 pathname 是 "/function/tasks/"，
  // 先去掉尾斜杠再判前缀，否则列表页会被误判成详情页而丢掉全局头部。
  const normalized = p.replace(/\/+$/, "");
  return normalized.startsWith("/function/tasks/");
}

export function MainContent({ children }: { children: ReactNode }) {
  const currentUser = useCurrentUser();
  const pathname = usePathname();
  const [version, setVersion] = useState("");

  // MOCK demo（Vercel）没有真实登录：auth.getToken() 返回 "mock-demo" 这个非 JWT 占位串，
  // auth.getCurrentUser() 解析它必然返回 null，于是顶栏头像与「修改密码/退出登录」菜单
  // 会整块消失（改动前 useCurrentUser 的 FALLBACK 恰好遮住了这一点）。仅在 MOCK 下补一个
  // 展示用用户，真实鉴权路径完全不受影响（未登录仍传空数组 → AccountSwitcher 返回 null）。
  const switcherUser = currentUser ?? (MOCK ? { id: "mock", name: "ARTEX", email: "", avatar: "", role: "operator" } : null);

  useEffect(() => {
    api
      .health()
      .then((h) => setVersion((h.version ?? "").replace(/^v(?=\d)/, "")))
      .catch(() => setVersion(""));
  }, []);

  if (isFullBleed(pathname)) {
    return <>{children}</>;
  }

  return (
    <>
      <header
        className={cn(
          "flex h-12 shrink-0 items-center gap-2 border-b transition-[width,height] ease-linear group-has-data-[collapsible=icon]/sidebar-wrapper:h-12",
          "[html[data-navbar-style=sticky]_&]:sticky [html[data-navbar-style=sticky]_&]:top-0 [html[data-navbar-style=sticky]_&]:z-50 [html[data-navbar-style=sticky]_&]:overflow-hidden [html[data-navbar-style=sticky]_&]:rounded-t-[inherit] [html[data-navbar-style=sticky]_&]:bg-background/50 [html[data-navbar-style=sticky]_&]:backdrop-blur-md",
        )}
      >
        <div className="flex w-full items-center justify-between px-4 lg:px-6">
          <div className="flex items-center gap-1 lg:gap-2">
            <SidebarTrigger className="-ml-1" />
            <Separator
              orientation="vertical"
              className="mx-2 data-[orientation=vertical]:h-4 data-[orientation=vertical]:self-center"
            />
            <SearchDialog />
          </div>
          <div className="flex items-center gap-2">
            {version && (
              <span className="font-medium text-muted-foreground text-xs tabular-nums">版本 · {version}</span>
            )}
            <ProxyStatusPill />
            <UpdateBadge />
            <LayoutControls />
            <ThemeSwitcher />
            {/* useCurrentUser 未认证时返回 null：AccountSwitcher 自身对空数组已返回 null，
                这里传空数组即可，不再伪造一个 user 对象。
                key：AccountSwitcher 内部是 useState(users[0])（只取首次渲染的值），而
                useCurrentUser() 首次渲染必然是 null —— 不加 key 时 activeUser 会永久停在
                undefined，头像与「退出登录」菜单再也不会渲染。用户解析出来/切换后换 key
                强制重挂载，让它用真实用户重新初始化。
                switcherUser 见上方：MOCK demo 下补一个展示用用户，真实路径下等同于 currentUser。 */}
            <AccountSwitcher key={switcherUser?.id ?? "anonymous"} users={switcherUser ? [switcherUser] : []} />
          </div>
        </div>
      </header>
      <div className="min-h-0 min-w-0 flex-1 overflow-x-hidden p-4 has-data-[content-padding=false]:p-0 md:p-6 md:has-data-[content-padding=false]:p-0">
        {children}
      </div>
    </>
  );
}
