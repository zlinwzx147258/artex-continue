"use client";

import { useEffect, useState } from "react";

import { auth, type CurrentUser } from "@/lib/auth";

// 未认证时必须返回 null：以前这里用一个模块级的 FALLBACK 常量把空态伪装成
// role="operator" 的已登录用户，既无法区分「未登录 / 已登录」，又是一个全站共享的
// 可变对象（任何调用方改字段都会串到其他调用方）。解析只在客户端挂载后做一次。
export function useCurrentUser(): CurrentUser | null {
  const [user, setUser] = useState<CurrentUser | null>(null);

  useEffect(() => {
    setUser(auth.getCurrentUser());
  }, []);

  return user;
}
