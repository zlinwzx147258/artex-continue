"use client";

import * as React from "react";

import { AlertCircleIcon, CheckIcon, CopyIcon, FileTextIcon, RefreshCwIcon } from "lucide-react";
import { toast } from "sonner";

import { Markdown } from "@/components/markdown";
import { Button } from "@/components/ui/button";
import { Card, CardContent, CardHeader, CardTitle } from "@/components/ui/card";
import { api } from "@/lib/api";
import { normalizeTaskMode } from "@/lib/deliverables";
import type { TaskMode } from "@/lib/types";
import { cn, copyText } from "@/lib/utils";

export function ReportTab({ taskId, mode = "security" }: { taskId: string; mode?: TaskMode }) {
  const isGeneral = normalizeTaskMode(mode) === "general";
  const [report, setReport] = React.useState("");
  const [loading, setLoading] = React.useState(true);
  const [error, setError] = React.useState("");
  const [copied, setCopied] = React.useState(false);

  const mountedRef = React.useRef(true);
  const taskIdRef = React.useRef(taskId);
  const loadSeqRef = React.useRef(0);
  const copyTimerRef = React.useRef<ReturnType<typeof globalThis.setTimeout> | null>(null);

  React.useEffect(() => {
    mountedRef.current = true;
    return () => {
      mountedRef.current = false;
      if (copyTimerRef.current !== null) {
        globalThis.clearTimeout(copyTimerRef.current);
        copyTimerRef.current = null;
      }
    };
  }, []);

  const loadReport = React.useCallback(async () => {
    const forTask = taskId;
    const seq = ++loadSeqRef.current;
    setLoading(true);
    setError("");
    try {
      const text = await api.report(forTask);
      if (!mountedRef.current || taskIdRef.current !== forTask || loadSeqRef.current !== seq) return;
      setReport(text);
      setError("");
    } catch (err) {
      if (!mountedRef.current || taskIdRef.current !== forTask || loadSeqRef.current !== seq) return;
      setReport("");
      setError(err instanceof Error ? err.message : "加载报告失败");
    } finally {
      if (mountedRef.current && taskIdRef.current === forTask && loadSeqRef.current === seq) {
        setLoading(false);
      }
    }
  }, [taskId]);

  React.useEffect(() => {
    taskIdRef.current = taskId;
    setReport("");
    setError("");
    setCopied(false);
    if (copyTimerRef.current !== null) {
      globalThis.clearTimeout(copyTimerRef.current);
      copyTimerRef.current = null;
    }
    void loadReport();
    return () => {
      loadSeqRef.current += 1;
    };
  }, [taskId, loadReport]);

  async function copy() {
    if (!report) return;
    const ok = await copyText(report);
    if (!mountedRef.current) return;
    if (ok) {
      setCopied(true);
      toast.success("已复制 Markdown");
      if (copyTimerRef.current !== null) {
        globalThis.clearTimeout(copyTimerRef.current);
      }
      copyTimerRef.current = globalThis.setTimeout(() => {
        copyTimerRef.current = null;
        if (mountedRef.current) setCopied(false);
      }, 1500);
    } else {
      toast.error("复制失败，请手动选择文本复制");
    }
  }

  let content: React.ReactNode;
  if (loading) {
    content = (
      <div className="flex flex-col items-center justify-center gap-2 rounded-md border border-dashed py-16 text-sm text-muted-foreground">
        <FileTextIcon className="size-8 opacity-40" />
        加载中…
      </div>
    );
  } else if (error) {
    content = (
      <div className="flex flex-col items-center justify-center gap-3 rounded-md border border-dashed border-destructive/40 py-14 text-center text-sm">
        <AlertCircleIcon className="size-8 text-destructive/70" />
        <p className="text-destructive">加载失败：{error}</p>
        <Button size="sm" variant="outline" onClick={() => void loadReport()}>
          <RefreshCwIcon className="size-3.5" />
          重试
        </Button>
      </div>
    );
  } else if (report.trim()) {
    content = (
      <div className="max-h-[60vh] overflow-auto rounded-md border bg-muted/20 p-4">
        <Markdown text={report} />
      </div>
    );
  } else {
    content = (
      <div className="flex flex-col items-center justify-center gap-2 rounded-md border border-dashed py-16 text-center text-sm text-muted-foreground">
        <FileTextIcon className="size-8 opacity-40" />
        {isGeneral ? "暂未生成执行总结报告（任务产出交付物或确认结论后可随时查看）" : "暂无报告"}
      </div>
    );
  }

  return (
    <Card>
      <CardHeader className="flex-row items-center justify-between">
        <CardTitle className="flex items-center gap-2 text-sm">
          <FileTextIcon className="size-4" />{" "}
          {isGeneral ? "任务执行总结报告（Markdown）" : "渗透测试报告（Markdown）"}
        </CardTitle>
        <div className="flex gap-2">
          <Button size="sm" variant="ghost" onClick={() => void loadReport()} disabled={loading}>
            <RefreshCwIcon className={cn("size-3.5", loading && "animate-spin")} /> 刷新
          </Button>
          {report.trim() && (
            <Button size="sm" variant="outline" onClick={() => void copy()}>
              {copied ? <CheckIcon /> : <CopyIcon />} 复制
            </Button>
          )}
        </div>
      </CardHeader>
      <CardContent>{content}</CardContent>
    </Card>
  );
}
