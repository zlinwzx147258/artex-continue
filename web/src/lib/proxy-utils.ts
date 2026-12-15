import type { MihomoRuntimeStatus, ProxyItem } from "@/lib/types";

export const PROXY_CHANGED_EVENT = "artex:proxy-changed";

export function notifyProxyChanged(): void {
  if (typeof window === "undefined") return;
  window.dispatchEvent(new Event(PROXY_CHANGED_EVENT));
}

export function formatBytes(bytes: number | undefined | null): string {
  const n = typeof bytes === "number" && Number.isFinite(bytes) && bytes > 0 ? bytes : 0;
  if (n < 1024) return `${Math.round(n)} B`;
  const units = ["KB", "MB", "GB", "TB"];
  let value = n / 1024;
  let idx = 0;
  while (value >= 1024 && idx < units.length - 1) {
    value /= 1024;
    idx += 1;
  }
  return `${value >= 100 ? value.toFixed(0) : value >= 10 ? value.toFixed(1) : value.toFixed(2)} ${units[idx]}`;
}

export function getMihomoVersion(m: MihomoRuntimeStatus | undefined): string {
  if (!m) return "";
  const raw = m.version?.trim() || m.runtime_version?.trim() || m.binary_version?.trim() || "";
  return raw;
}

export function getProxyDelay(item: ProxyItem | undefined): number | null {
  if (!item) return null;
  if (typeof item.delay === "number" && item.delay > 0) return item.delay;
  const hist = item.history;
  if (hist && hist.length > 0) {
    const last = hist[hist.length - 1];
    if (last && typeof last.delay === "number") return last.delay;
  }
  return null;
}

export function delayBadgeTone(delay: number | null | undefined): { label: string; className: string } {
  if (delay === null || delay === undefined) {
    return {
      label: "未测速",
      className: "border-border bg-muted/40 text-muted-foreground",
    };
  }
  if (delay <= 0) {
    return {
      label: "超时",
      className: "border-destructive/40 bg-destructive/10 text-destructive",
    };
  }
  if (delay < 200) {
    return {
      label: `${delay} ms`,
      className: "border-emerald-500/30 bg-emerald-500/10 text-emerald-600 dark:text-emerald-400",
    };
  }
  if (delay <= 600) {
    return {
      label: `${delay} ms`,
      className: "border-amber-500/30 bg-amber-500/10 text-amber-600 dark:text-amber-400",
    };
  }
  return {
    label: `${delay} ms`,
    className: "border-destructive/40 bg-destructive/10 text-destructive",
  };
}

export const LOCKED_NO_PROXY_HOSTS = ["127.0.0.1", "localhost", "::1"] as const;
const LOCKED_SET = new Set<string>(LOCKED_NO_PROXY_HOSTS);

export function extractCustomNoProxy(raw: string | undefined): string {
  if (!raw) return "";
  const parts = raw
    .split(/[\s,;]+/)
    .map((s) => s.trim())
    .filter((s) => s !== "" && !LOCKED_SET.has(s.toLowerCase()));
  return Array.from(new Set(parts)).join(", ");
}

export function composeNoProxy(custom: string): string {
  const extra = custom
    .split(/[\s,;]+/)
    .map((s) => s.trim())
    .filter((s) => s !== "" && !LOCKED_SET.has(s.toLowerCase()));
  return [...LOCKED_NO_PROXY_HOSTS, ...Array.from(new Set(extra))].join(",");
}

const PROXY_ENV_NAMES = new Set(["http_proxy", "https_proxy", "all_proxy"]);

export function findManualProxyEnvKeys(env: Record<string, string> | undefined): string[] {
  if (!env) return [];
  const hits: string[] = [];
  for (const [k, v] of Object.entries(env)) {
    if (PROXY_ENV_NAMES.has(k.trim().toLowerCase()) && v.trim() !== "") {
      hits.push(k.trim());
    }
  }
  return hits;
}

export function findManualProxyEnvKeysInText(text: string): string[] {
  const hits: string[] = [];
  for (const line of text.split("\n")) {
    const trimmed = line.trim();
    if (!trimmed) continue;
    const idx = trimmed.indexOf("=");
    if (idx <= 0) continue;
    const key = trimmed.slice(0, idx).trim();
    const val = trimmed.slice(idx + 1).trim();
    if (PROXY_ENV_NAMES.has(key.toLowerCase()) && val !== "") {
      hits.push(key);
    }
  }
  return hits;
}
