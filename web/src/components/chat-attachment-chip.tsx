"use client";

import * as React from "react";

import { PaperclipIcon, XIcon } from "lucide-react";

import { workspaceFileUrl } from "@/lib/api";

// 附件 chip：图片渲染缩略图，其余保持原来的「回形针 + 文件名 + 大小」样式。
//
// 为什么按扩展名判断：chatUpload 只回 {name,path,size}（后端用客户端文件名落盘），
// ChatAttachment 里没有 MIME 字段，历史附件只能看后缀；正在选的文件额外用 File.type
// 兜底（见 isImageAttachment 的第二个参数）。

// 与 llm.ImageMediaType（types.go）一致：只有这四种图片会被 Read 工具交给模型。
const IMAGE_EXTS = new Set(["png", "jpg", "jpeg", "gif", "webp"]);

// MAX_IMAGE_BYTES 对齐 llm.MaxImageBytes（5 MiB）：超过它的图片能传上来，但 Read
// 会拒绝，模型永远看不到，所以在选文件时就先拦掉。
export const MAX_IMAGE_BYTES = 5 * 1024 * 1024;

export function isImageAttachment(name: string, mime?: string): boolean {
  const dot = name.lastIndexOf(".");
  if (dot >= 0 && IMAGE_EXTS.has(name.slice(dot + 1).toLowerCase())) return true;
  // 上传时 File 自带 MIME，用它兜住「后缀缺失/异常但确属图片」的文件；历史附件没有
  // MIME 可依，只能靠后缀（所以 IMAGE_EXTS 判断必须保留）。
  return mime ? IMAGE_EXTS.has(mime.slice(mime.indexOf("/") + 1).toLowerCase()) : false;
}

// isOversizedImage 判定「能被 Read 工具识别的图片，但超过了 llm.MaxImageBytes」。
// 非图片一律不拦（后端 maxChatUpload=128MiB 才是它们的上限）。
function isOversizedImage(f: File): boolean {
  if (f.size <= MAX_IMAGE_BYTES) return false;
  const mime = f.type || "";
  return mime.startsWith("image/") || isImageAttachment(f.name);
}

function fmtBytes(n: number): string {
  if (n >= 1 << 20) return `${(n / (1 << 20)).toFixed(1)} MB`;
  if (n >= 1 << 10) return `${(n / (1 << 10)).toFixed(1)} KB`;
  return `${n} B`;
}

// splitOversizedImages 把刚选的批次分成「可上传」+ 提示文案。超限的图片只跳过自己，
// 同批次的其它文件照常上传（后端 maxChatUpload=128MiB 才是总上限，图片只是 Read 会失败）。
export function splitOversizedImages(files: File[]): { ok: File[]; error: string } {
  const ok: File[] = [];
  const bad: string[] = [];
  for (const f of files) {
    if (isOversizedImage(f)) {
      bad.push(`图片 ${f.name}（${fmtBytes(f.size)}）超过 ${fmtBytes(MAX_IMAGE_BYTES)} 上限，已跳过`);
    } else {
      ok.push(f);
    }
  }
  return { ok, error: bad.join("；") };
}

// 默认样式沿用「输入框附件 chip」（chat 页 Composer 与任务主 Agent 输入框原来那套）；
// 气泡里的 chip 通过 className 传入自己的样式，保证非图片附件的渲染与改动前逐像素一致。
const CHIP_CLASS = "flex items-center gap-1.5 rounded-md border bg-muted/50 px-2 py-1 text-xs";
const NAME_CLASS = "max-w-[160px] truncate";
const THUMB_CLASS = "size-10 rounded border object-cover";

// ChatAttachmentChip 渲染一个附件（待发送队列里或已发送气泡里）。图片走缩略图 + 点击
// 看原图；缩略图取不到（mock/文件已删/无权限）时自动退回普通文件 chip，不炸 UI。
export function ChatAttachmentChip({
  name,
  path,
  size,
  base,
  onRemove,
  className = CHIP_CLASS,
  nameClassName = NAME_CLASS,
  thumbClassName = THUMB_CLASS,
}: {
  name: string;
  path: string;
  size: number;
  // base 是该附件 path 的解析根（相对 workspace 根）：任务/会话的 agent CWD，
  // 如 "tasks/<id>"、"sessions/conv-<id>"。省略时不尝试预览（只显示文件 chip）。
  base?: string;
  onRemove?: () => void;
  className?: string;
  nameClassName?: string;
  thumbClassName?: string;
}) {
  const isImage = isImageAttachment(name);
  const [broken, setBroken] = React.useState(false);
  const url = React.useMemo(() => (isImage && base ? workspaceFileUrl(base, path) : ""), [isImage, base, path]);
  // 「查看原图」是顶层跳转,后端默认的 Content-Disposition: attachment 会让浏览器直接
  // 下载而不是显示。带 inline=1 请求渲染;后端仅在扩展名+嗅探内容都判定为图片时才照办,
  // 其它文件仍是下载(见 server/workspace.go inlineImageMediaType)。
  const openUrl = React.useMemo(
    () => (isImage && base ? workspaceFileUrl(base, path, true) : ""),
    [isImage, base, path],
  );
  return (
    <div className={className} title={url ? `${path}（点击查看原图）` : path}>
      {url && !broken ? (
        <button
          type="button"
          className="shrink-0"
          // noopener/noreferrer：目标 URL 带 token（workspaceFileUrl 把它拼进查询串），
          // 不加的话新窗口能通过 window.opener 反控本页，且 token 会经 Referer 泄漏给
          // 外部站点。与 sidebar/search-dialog.tsx 的写法保持一致。
          onClick={() => window.open(openUrl, "_blank", "noopener,noreferrer")}
          title="查看原图"
        >
          {/* biome-ignore lint/performance/noImgElement: 用户上传的运行时路径，next/image 无法优化 */}
          <img src={url} alt={name} className={thumbClassName} onError={() => setBroken(true)} />
        </button>
      ) : (
        <PaperclipIcon className="size-3 shrink-0 text-primary" />
      )}
      <span className={nameClassName}>{name}</span>
      <span className="shrink-0 text-muted-foreground">{fmtBytes(size)}</span>
      {onRemove && (
        <button
          type="button"
          className="ml-0.5 text-muted-foreground hover:text-foreground"
          onClick={onRemove}
          title="移除"
        >
          <XIcon className="size-3" />
        </button>
      )}
    </div>
  );
}
