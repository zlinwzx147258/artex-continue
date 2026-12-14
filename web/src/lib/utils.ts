import { type ClassValue, clsx } from "clsx";
import { twMerge } from "tailwind-merge";

export function cn(...inputs: ClassValue[]) {
  return twMerge(clsx(inputs));
}

// 抽屉/对话框(Sheet/Dialog)的 onInteractOutside 关闭判定辅助。
//
// 背景:抽屉内的 Radix 弹层(Select 下拉、DropdownMenu、Popover 等)会 portal 到抽屉
// 之外。开着弹层时点遮罩/抽屉外想收起它,这一次 pointerdown 会被 Select 和 Sheet 两个
// DismissableLayer 同时处理;Select 先关闭且是 discrete 事件、React 会同步 flush,于是
// 轮到 Sheet 的处理器时弹层的 data-state 早已翻成 closed —— 在"当下"检测弹层是否打开
// 天然不可靠(实测已验证)。
//
// 正确做法:Radix 的 pointerdown 监听在冒泡阶段;我们在 capture 阶段(早于它)先把
// "此刻有没有弹层开着"记录下来,onInteractOutside 再读这个记录值来决定是否放行关闭。
//
// 判据必须只认「真正的弹层容器」。此前用 [aria-expanded='true'][data-state='open']
// 兜底:对话框内**展开状态的折叠面板**(Collapsible/Accordion 触发器本身就是
// data-state="open" + aria-expanded="true",但它不是弹层)会误命中,于是 pointerdown
// 被记为"有弹层开着",点击遮罩永远关不掉对话框,只能按 Esc 或 ✕。改为按弹层内容容器
// 的 data-slot 后缀匹配(-content 系列),覆盖 select/dropdown/popover/context-menu/
// menubar/navigation-menu/combobox/tooltip/hover-card/alert-dialog 等。
//
// 必须显式排除 collapsible-content / accordion-content:它们同样是 *-content 且带
// data-state="open",但属于内联折叠面板而非弹层,不排除就等价于没修。
//
// 还必须排除四个「自身根容器」:dialog-content / alert-dialog-content / sheet-content /
// drawer-content。Radix 在对话框/抽屉打开时同样给它们打 data-state="open"(组件正是靠
// data-open:animate-in 做入场动画),且 data-slot 同样以 "-content" 结尾 —— 只排除折叠
// 面板的话,只要对话框自己是打开的,本函数就恒为 true,于是 dialog.tsx 的
// onInteractOutside 每次都 preventDefault,点遮罩永远关不掉对话框(正是本判据要避免的
// 那个 bug)。排除后只剩 select/dropdown-menu/popover/context-menu/menubar/
// navigation-menu/combobox/tooltip/hover-card 等真正的浮层内容容器。
function isRadixOverlayOpenNow(): boolean {
  if (typeof document === "undefined") return false;
  return !!document.querySelector(
    [
      "[data-slot='select-trigger'][data-state='open']",
      "[data-slot='select-content'][data-state='open']",
      "[data-slot$='-content'][data-state='open']:not([data-slot='collapsible-content']):not([data-slot='accordion-content']):not([data-slot='dialog-content']):not([data-slot='alert-dialog-content']):not([data-slot='sheet-content']):not([data-slot='drawer-content'])",
      "[role='listbox'][data-state='open']",
      "[data-radix-popper-content-wrapper]",
    ].join(","),
  );
}

let overlayOpenAtLastPointerDown = false;
if (typeof document !== "undefined") {
  document.addEventListener(
    "pointerdown",
    () => {
      overlayOpenAtLastPointerDown = isRadixOverlayOpenNow();
    },
    true, // capture:抢在 Radix 冒泡阶段的 pointerdown 处理器之前记录
  );
}

// radixOverlayWasOpenAtPointerDown 返回"最近一次 pointerdown 发生时是否有 Radix 弹层
// 开着"。抽屉/对话框据此:开着弹层时点遮罩 → 只收弹层、不关自身。
export function radixOverlayWasOpenAtPointerDown(): boolean {
  return overlayOpenAtLastPointerDown;
}

// copyText 把文本写入剪贴板,返回是否成功。
// 背景:navigator.clipboard 仅在安全上下文(HTTPS / localhost)可用;通过 IP + HTTP
// 访问时它为 undefined,此时降级到 execCommand("copy")。
export async function copyText(text: string): Promise<boolean> {
  if (navigator.clipboard && window.isSecureContext) {
    try {
      await navigator.clipboard.writeText(text);
      return true;
    } catch {
      // 继续走降级方案
    }
  }
  try {
    const textarea = document.createElement("textarea");
    textarea.value = text;
    textarea.style.position = "fixed";
    textarea.style.left = "-9999px";
    textarea.style.top = "0";
    document.body.appendChild(textarea);
    textarea.focus();
    textarea.select();
    const ok = document.execCommand("copy");
    document.body.removeChild(textarea);
    return ok;
  } catch {
    return false;
  }
}

// safeHttpUrl 只放行 http/https 的绝对 URL，其余一律返回 null。
//
// 背景:资产/流量里的 url 来自被测目标的响应、爬取结果与扫描器输出,全是不可信输入。
// 直接把它交给 <a href> 时 React 不会拦协议:`javascript:alert(document.cookie)`
// 会在本应用 origin 下执行,读得到 localStorage 里的 artex_token。这里用 URL 解析
// 而不是字符串前缀匹配——`java\nscript:`、大小写混写、前导空白都靠规范化收敛掉。
export function safeHttpUrl(raw: string | null | undefined): string | null {
  if (!raw) return null;
  try {
    const u = new URL(raw);
    return u.protocol === "http:" || u.protocol === "https:" ? u.href : null;
  } catch {
    // 相对路径 / 非法 URL:不作为可点击地址。
    return null;
  }
}

export const getInitials = (str: string): string => {
  if (typeof str !== "string" || !str.trim()) return "?";

  return (
    str
      .trim()
      .split(/\s+/)
      .filter(Boolean)
      .map((word) => word[0])
      .join("")
      .toUpperCase() || "?"
  );
};

export function formatCurrency(
  amount: number,
  opts?: {
    currency?: string;
    locale?: string;
    minimumFractionDigits?: number;
    maximumFractionDigits?: number;
    noDecimals?: boolean;
  },
) {
  const { currency = "USD", locale = "en-US", minimumFractionDigits, maximumFractionDigits, noDecimals } = opts ?? {};

  const formatOptions: Intl.NumberFormatOptions = {
    style: "currency",
    currency,
    minimumFractionDigits: noDecimals ? 0 : minimumFractionDigits,
    maximumFractionDigits: noDecimals ? 0 : maximumFractionDigits,
  };

  return new Intl.NumberFormat(locale, formatOptions).format(amount);
}
