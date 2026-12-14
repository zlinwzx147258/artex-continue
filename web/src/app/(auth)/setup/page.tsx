"use client";

import { useEffect, useState } from "react";

import { useRouter } from "next/navigation";

import { BriefcaseBusinessIcon, CheckCircle2Icon, ShieldCheckIcon } from "lucide-react";

import { Button } from "@/components/ui/button";
import { Input } from "@/components/ui/input";
import { Label } from "@/components/ui/label";
import { api } from "@/lib/api";
import { auth } from "@/lib/auth";
import type { TaskMode } from "@/lib/types";
import { cn } from "@/lib/utils";
import { usePreferencesStore } from "@/stores/preferences/preferences-provider";

const MODE_OPTIONS: {
  value: TaskMode;
  title: string;
  tag: string;
  description: string;
  icon: typeof BriefcaseBusinessIcon;
}[] = [
  {
    value: "general",
    title: "通用工作模式",
    tag: "general",
    description: "24h 自主研发、深度调研、数据分析与交付物工作台（内置通用提示词体系）",
    icon: BriefcaseBusinessIcon,
  },
  {
    value: "security",
    title: "安全渗透模式",
    tag: "security",
    description: "完整沿用 ARTEX 原始默认网安提示词、资产图谱、漏洞复测与流量证据工作台",
    icon: ShieldCheckIcon,
  },
];

function parseMode(raw?: string): TaskMode {
  return raw === "general" ? "general" : "security";
}

export default function SetupPage() {
  const router = useRouter();
  const setWorkMode = usePreferencesStore((s) => s.setWorkMode);
  const [password, setPassword] = useState("");
  const [confirm, setConfirm] = useState("");
  const [defaultMode, setDefaultMode] = useState<TaskMode>("security");
  const [error, setError] = useState("");
  const [loading, setLoading] = useState(false);
  const [checking, setChecking] = useState(true);
  // 查不到初始化状态时不能默认当成"未初始化"——那样会把初始化表单摆给一个
  // 其实已经设过密码的实例，用户照着填就会覆盖掉原密码。此时关闭入口。
  const [unavailable, setUnavailable] = useState(false);

  useEffect(() => {
    let alive = true;
    api
      .authStatus()
      .then(({ initialized, default_task_mode }) => {
        if (!alive) return;
        if (initialized) {
          router.replace("/login");
          return;
        }
        setDefaultMode(parseMode(default_task_mode));
      })
      .catch((err) => {
        if (!alive) return;
        setError(err instanceof Error ? err.message : "无法连接到后端服务");
        setUnavailable(true);
      })
      .finally(() => {
        if (alive) setChecking(false);
      });
    return () => {
      alive = false;
    };
  }, [router]);

  async function handleSubmit(e: React.FormEvent) {
    e.preventDefault();
    if (password !== confirm) {
      setError("两次输入的密码不一致");
      return;
    }
    if (password.length < 8) {
      setError("密码长度至少 8 位");
      return;
    }
    setLoading(true);
    setError("");
    try {
      const res = await api.initPassword(password, defaultMode);
      auth.setToken(res.token);
      setWorkMode(parseMode(res.default_task_mode ?? defaultMode));
      router.replace("/function/tasks");
    } catch (err) {
      setError(err instanceof Error ? err.message : "初始化失败");
    } finally {
      setLoading(false);
    }
  }

  if (checking) return null;

  return (
    <div className="flex min-h-dvh">
      {/* Left panel */}
      <div className="hidden flex-col items-center justify-center bg-primary p-12 text-center lg:flex lg:w-1/3">
        <div className="relative flex items-center justify-center">
          <div className="absolute size-80 rounded-full border border-primary-foreground/10" />
          <div className="absolute size-60 rounded-full border border-primary-foreground/15" />
          <div className="absolute size-40 rounded-full border border-primary-foreground/20" />
          {/* eslint-disable-next-line @next/next/no-img-element */}
          <img src="/logo.png" alt="ARTEX" width={160} height={160} className="relative brightness-0 invert" />
        </div>
      </div>

      {/* Right panel */}
      <div className="flex w-full items-center justify-center bg-background p-6 sm:p-8 lg:w-2/3">
        <div className="w-full max-w-lg space-y-8 py-12 lg:py-16">
          <div className="space-y-3 text-center">
            <h2 className="font-medium text-2xl tracking-tight">
              {unavailable ? "无法确认初始化状态" : "初始化密码与默认模式"}
            </h2>
            <p className="mx-auto max-w-xl text-muted-foreground text-sm">
              {unavailable
                ? "后端或数据库暂时不可用。为避免覆盖实例上已有的密码，初始化入口已临时关闭——请恢复服务后重试。"
                : "首次使用 ARTEX，请设置登录密码（至少 8 位）并选择默认进入的工作模式"}
            </p>
          </div>
          {unavailable ? (
            <div className="flex flex-col gap-4">
              {error && <p className="text-center text-destructive text-sm">{error}</p>}
              <Button type="button" className="w-full" onClick={() => window.location.reload()}>
                重试
              </Button>
            </div>
          ) : (
            <form
              onSubmit={(e) => {
                void handleSubmit(e);
              }}
              className="flex flex-col gap-5"
            >
              <div className="space-y-1.5">
                <Label htmlFor="password">新密码</Label>
                <Input
                  id="password"
                  type="password"
                  value={password}
                  onChange={(e) => setPassword(e.target.value)}
                  placeholder="至少 8 位"
                  autoFocus
                  autoComplete="new-password"
                />
              </div>
              <div className="space-y-1.5">
                <Label htmlFor="confirm">确认密码</Label>
                <Input
                  id="confirm"
                  type="password"
                  value={confirm}
                  onChange={(e) => setConfirm(e.target.value)}
                  placeholder="再次输入密码"
                  autoComplete="new-password"
                />
              </div>

              <div className="space-y-2.5 pt-1">
                <Label>默认工作模式</Label>
                <div className="grid gap-3 sm:grid-cols-2" role="radiogroup" aria-label="默认工作模式">
                  {MODE_OPTIONS.map((opt) => {
                    const Icon = opt.icon;
                    const active = defaultMode === opt.value;
                    return (
                      <label
                        key={opt.value}
                        className={cn(
                          "relative flex cursor-pointer flex-col gap-2 rounded-lg border p-3.5 text-left transition-colors",
                          active
                            ? "border-primary bg-primary/5 ring-1 ring-primary/30"
                            : "border-border hover:border-primary/40 hover:bg-muted/40",
                        )}
                      >
                        <input
                          type="radio"
                          name="default-task-mode"
                          value={opt.value}
                          checked={active}
                          onChange={() => setDefaultMode(opt.value)}
                          className="sr-only"
                        />
                        <div className="flex items-center justify-between gap-2">
                          <div className="flex items-center gap-2">
                            <Icon className={cn("size-4 shrink-0", active ? "text-primary" : "text-muted-foreground")} />
                            <span className="font-medium text-sm">{opt.title}</span>
                          </div>
                          {active && <CheckCircle2Icon className="size-4 shrink-0 text-primary" />}
                        </div>
                        <span className="w-fit rounded bg-muted px-1.5 py-0.5 font-mono text-[10px] text-muted-foreground">
                          {opt.tag}
                        </span>
                        <p className="text-muted-foreground text-xs leading-relaxed">{opt.description}</p>
                      </label>
                    );
                  })}
                </div>
                <p className="text-muted-foreground text-xs leading-relaxed">
                  两种模式及其完整默认提示词均已内置，安装后随时可在侧栏一键切换，或在「提示词管理」中随时查看与恢复原版默认。
                </p>
              </div>

              {error && <p className="text-destructive text-sm">{error}</p>}
              <Button type="submit" className="w-full" disabled={loading || !password || !confirm}>
                {loading ? "保存中..." : "设置密码并登录"}
              </Button>
            </form>
          )}
        </div>
      </div>
    </div>
  );
}
