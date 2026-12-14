"use client";

import * as React from "react";

import { HardDriveIcon, InfoIcon, TriangleAlertIcon } from "lucide-react";

import { Badge } from "@/components/ui/badge";
import { Card, CardContent, CardDescription, CardHeader, CardTitle } from "@/components/ui/card";
import { useVisibilityAwareInterval } from "@/hooks/use-visibility-aware-interval";
import { api } from "@/lib/api";
import type { DiskLevel, DiskStatus, DiskVolume } from "@/lib/types";

// 磁盘水位轮询间隔。后端自己的检查周期是小时级（diskguard_interval_min 默认 60），
// 30s 只是让「刚清完盘」的结果尽快反映到页面上，不会给后端增加可观测的负担。
const DISK_POLL_MS = 30_000;

// 档位 → 颜色。四档（正常/黄/橙/红）与后端 diskLevelFor 的「大于等于」边界一一对应；
// unknown（尚未检查过）刻意用中性灰而不是绿：把「不知道」画成「正常」就是谎报。
const levelTone: Record<DiskLevel, string> = {
  ok: "text-emerald-600 dark:text-emerald-400",
  warn: "text-amber-600 dark:text-amber-400",
  error: "text-orange-600 dark:text-orange-400",
  critical: "text-red-600 dark:text-red-400",
  unknown: "text-muted-foreground",
};

const levelBar: Record<DiskLevel, string> = {
  ok: "bg-emerald-500",
  warn: "bg-amber-500",
  error: "bg-orange-500",
  critical: "bg-red-500",
  unknown: "bg-muted-foreground/40",
};

const levelLabel: Record<DiskLevel, string> = {
  ok: "正常",
  warn: "偏高",
  error: "紧张",
  critical: "危急",
  unknown: "未知",
};

const levelBorder: Record<DiskLevel, string> = {
  ok: "border-emerald-500/40",
  warn: "border-amber-500/50",
  error: "border-orange-500/50",
  critical: "border-red-500/60",
  unknown: "border-border",
};

// 未知档位（后端将来新增档位、或字段缺失）退回 unknown，不要让界面崩在查表上。
function asLevel(v: string | undefined): DiskLevel {
  return v === "ok" || v === "warn" || v === "error" || v === "critical" ? v : "unknown";
}

// 与后端 diskHumanBytes 同样的二进制单位（B/KiB/MiB/GiB/TiB）——后端日志里写的是
// 「剩余 12.3 GiB」，页面上显示「12.3 GB」会让两边对不上，排障时先要换算单位。
function humanBytes(n: number): string {
  if (!Number.isFinite(n)) return "—";
  const neg = n < 0;
  let v = Math.abs(n);
  if (v < 1024) return `${neg ? "-" : ""}${Math.round(v)} B`;
  const units = ["KiB", "MiB", "GiB", "TiB", "PiB"];
  let i = -1;
  while (v >= 1024 && i < units.length - 1) {
    v /= 1024;
    i++;
  }
  return `${neg ? "-" : ""}${v.toFixed(1)} ${units[i]}`;
}

function pct(v: number | undefined): string {
  return Number.isFinite(v) ? `${(v as number).toFixed(1)}%` : "—";
}

function badgeClass(level: DiskLevel): string {
  return `border ${levelBorder[level]} ${levelTone[level]} bg-transparent`;
}

// volumeTitle 给一行卷选个标题：优先盘符（仅 /api/stats 有），退到目录逻辑名。
// categories 兜空：后端字段缺失时会是 null，直接 .join 会抛异常把整个卡片打白。
function volumeTitle(vol: DiskVolume): string {
  const cats = (vol.categories ?? []).join(" / ");
  return vol.volume ?? (cats || "未命名卷");
}

// VolumeRow 渲染单个卷：档位徽标 + 百分比 + 进度条 + 剩余/总量 + 增长率 + 盘符/路径。
function VolumeRow({ vol }: { vol: DiskVolume }) {
  const level = asLevel(vol.level);
  const usedPct = Number.isFinite(vol.used_pct) ? Math.min(100, Math.max(0, vol.used_pct)) : 0;
  const cats: string[] = vol.categories ?? [];
  const paths: string[] = vol.paths ?? [];
  return (
    <div className="flex flex-col gap-1.5 rounded-md border p-3">
      <div className="flex items-center justify-between gap-3">
        <div className="flex min-w-0 items-center gap-2">
          {/* 盘符只在需登录的 /api/stats 里出现；匿名端点拿不到，所以缺失时不留空壳。 */}
          <span className="truncate font-medium text-xs">{volumeTitle(vol)}</span>
          <Badge variant="outline" className={badgeClass(level)}>
            {levelLabel[level]}
          </Badge>
        </div>
        <span className={`shrink-0 font-medium text-xs tabular-nums ${levelTone[level]}`}>{pct(vol.used_pct)}</span>
      </div>

      <div className="h-1.5 w-full overflow-hidden rounded-full bg-muted">
        <div className={`h-full rounded-full ${levelBar[level]}`} style={{ width: `${usedPct}%` }} />
      </div>

      <div className="flex flex-wrap items-center gap-x-3 gap-y-1 text-muted-foreground text-xs">
        <span>
          剩余 <span className="font-medium text-foreground tabular-nums">{humanBytes(vol.free_bytes)}</span>
        </span>
        <span>
          总量 <span className="tabular-nums">{humanBytes(vol.total_bytes)}</span>
        </span>
        <span>
          增长{" "}
          {vol.growth_known ? (
            // 只有 growth_known 为真时这个数字才有意义：0 既可能是「没涨」也可能是
            // 「样本不足」，后端特意用单独一个布尔量把两者分开，这里必须跟着区分。
            <span className="font-medium text-foreground tabular-nums">
              {vol.growth_bytes_per_day > 0 ? "+" : ""}
              {humanBytes(vol.growth_bytes_per_day)}/天
            </span>
          ) : (
            <span title="采样点不足两天，还无法估算增长率">样本不足</span>
          )}
        </span>
      </div>

      {cats.length > 0 && (
        <div className="flex flex-wrap gap-1">
          {cats.map((c) => (
            <Badge key={c} variant="secondary" className="text-[10px]">
              {c}
            </Badge>
          ))}
        </div>
      )}

      {paths.length > 0 && (
        <div className="flex flex-col gap-0.5">
          {paths.map((p) => (
            <span key={p} className="break-all font-mono text-[11px] text-muted-foreground">
              {p}
            </span>
          ))}
        </div>
      )}
    </div>
  );
}

/**
 * DiskCard 展示 F110 的磁盘水位。此前 disk 字段只在 API/日志里可见，页面上看不到，
 * 于是「磁盘快满了」这件事只有去 tail 后端日志的人知道。
 *
 * 走 /api/stats 而不是匿名的 /api/health：只有前者会给出卷标识与绝对路径，
 * 而运维看到告警后第一个问题就是「该清哪个目录」。
 */
export function DiskCard() {
  const [disk, setDisk] = React.useState<DiskStatus | null>(null);
  const [error, setError] = React.useState("");
  const [loaded, setLoaded] = React.useState(false);

  const refresh = React.useCallback(() => {
    api
      .stats()
      .then((s) => {
        // 老后端可能完全没有 disk 字段（F110 之前），此时保持空态而不是伪造一个。
        // volumes 兜成数组：后端序列化成 null 时下面 .map 会直接抛。
        setDisk(s?.disk ? { ...s.disk, volumes: s.disk.volumes ?? [] } : null);
        setError("");
      })
      .catch((e: unknown) => {
        // 静默吞掉会让「磁盘监控挂了」和「磁盘没问题」长得一模一样，必须区分。
        setError((e as Error)?.message || "无法获取磁盘水位");
      })
      .finally(() => setLoaded(true));
  }, []);

  useVisibilityAwareInterval(refresh, DISK_POLL_MS);

  const level = asLevel(disk?.level);
  const volumes = disk?.volumes ?? [];
  const problems = disk?.config_problems ?? [];
  const skipped = disk?.skipped_categories ?? [];

  return (
    <Card className="mb-4 break-inside-avoid md:mb-6">
      <CardHeader>
        <CardTitle className="flex items-center gap-2 text-base">
          <HardDriveIcon className="size-4" />
          磁盘水位
          {loaded && disk && (
            <Badge variant="outline" className={badgeClass(level)}>
              {levelLabel[level]}
            </Badge>
          )}
        </CardTitle>
        <CardDescription>
          只读监控：周期性检查数据目录所在卷的占用，达到阈值时写入告警日志。
          <b>不会自动删除任何文件</b>，清理需要人工确认。
          {disk && (
            <>
              <br />
              阈值：偏高 {pct(disk.warn_pct)} · 紧张 {pct(disk.error_pct)} · 危急 {pct(disk.critical_pct)}
            </>
          )}
        </CardDescription>
      </CardHeader>
      <CardContent className="flex flex-col gap-3">
        {error && <p className="rounded-md border border-destructive/50 px-3 py-2 text-destructive text-xs">{error}</p>}

        {!loaded && <p className="text-muted-foreground text-xs">加载中…</p>}

        {loaded && !error && !disk && (
          <p className="text-muted-foreground text-xs">后端未提供磁盘水位数据（该版本可能尚未包含磁盘监控）。</p>
        )}

        {disk && !disk.enabled && (
          <p className="rounded-md border border-border px-3 py-2 text-muted-foreground text-xs">
            磁盘监控已关闭（settings 的 <code className="font-mono">diskguard_enabled=false</code>）
            ——下面显示的是关闭前最后一次记录的水位。
          </p>
        )}

        {disk && !disk.platform_supported && (
          <p className="rounded-md border border-amber-500/50 px-3 py-2 text-amber-600 text-xs dark:text-amber-400">
            当前平台不支持磁盘探测，水位为空。
          </p>
        )}

        {disk && !disk.checked_at && (
          <p className="text-muted-foreground text-xs">
            尚未完成首次检查（启动后有初始延迟）。卷的占用会在第一次检查完成后出现在这里。
          </p>
        )}

        {problems.length > 0 && (
          <div className="rounded-md border border-amber-500/50 px-3 py-2 text-amber-600 text-xs dark:text-amber-400">
            <p className="flex items-center gap-1 font-medium">
              <TriangleAlertIcon className="size-3.5" />
              配置有问题，监控范围不完整：
            </p>
            <ul className="mt-1 list-disc pl-5">
              {problems.map((p) => (
                <li key={p} className="break-all">
                  {p}
                </li>
              ))}
            </ul>
          </div>
        )}

        {volumes.length === 0 && disk && disk.checked_at && (
          <p className="text-muted-foreground text-xs">没有可监控的卷。</p>
        )}

        {volumes.map((v, i) => (
          // 卷没有稳定 id（匿名端点连盘符都没有），序号是这里唯一可用的 key。
          <VolumeRow key={v.volume ?? `vol-${i}`} vol={v} />
        ))}

        {skipped.length > 0 && (
          <p className="flex items-center gap-1 text-muted-foreground text-xs">
            <InfoIcon className="size-3.5 shrink-0" />
            已跳过 {skipped.length} 个目录（不存在或不可读）：{skipped.join("、")}
          </p>
        )}

        {disk?.checked_at && (
          <p className="text-muted-foreground text-[11px]">最后检查：{new Date(disk.checked_at).toLocaleString()}</p>
        )}
      </CardContent>
    </Card>
  );
}
