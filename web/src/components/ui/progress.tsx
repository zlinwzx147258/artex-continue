"use client"

import * as React from "react"
import { Progress as ProgressPrimitive } from "radix-ui"

import { cn } from "@/lib/utils"

function Progress({
  className,
  value,
  max = 100,
  ...props
}: React.ComponentProps<typeof ProgressPrimitive.Root>) {
  // 指示条此前固定按 /100 换算并直接拼进 transform:调用方传 max!=100 时视觉进度与
  // aria-valuenow/aria-valuemax 不一致;value 越界会溢出成空白或错位;value=null
  // (indeterminate)又被 `value || 0` 当成 0%。这里按 max 归一化并钳制到 0~100。
  const pct = value == null ? 0 : Math.min(100, Math.max(0, (value / max) * 100));
  return (
    <ProgressPrimitive.Root
      data-slot="progress"
      // max 必须继续下传:它被解构出来了,不显式传回就只剩 aria-valuemax 的默认值,
      // 缩放后的视觉进度反而与无障碍语义对不上。
      max={max}
      className={cn(
        "relative flex h-1 w-full items-center overflow-x-hidden rounded-full bg-muted",
        className
      )}
      {...props}
    >
      <ProgressPrimitive.Indicator
        data-slot="progress-indicator"
        className="size-full flex-1 bg-primary transition-all"
        style={{ transform: `translateX(-${100 - pct}%)` }}
      />
    </ProgressPrimitive.Root>
  )
}

export { Progress }
