"use client";

import * as React from "react";

import { RotateCcwIcon } from "lucide-react";
import { toast } from "sonner";

import { Button } from "@/components/ui/button";
import {
  Dialog,
  DialogContent,
  DialogDescription,
  DialogFooter,
  DialogHeader,
  DialogTitle,
} from "@/components/ui/dialog";
import { Field, FieldDescription, FieldGroup, FieldLabel } from "@/components/ui/field";
import { Spinner } from "@/components/ui/spinner";
import { Textarea } from "@/components/ui/textarea";
import { api } from "@/lib/api";
import type { FindingRetest } from "@/lib/types";

interface FindingRetestDialogProps {
  findingId: string;
  findingName?: string;
  onClose: () => void;
  onStarted?: (retest: FindingRetest) => void;
}

// 仅在打开时挂载，关闭后清空说明；列表与详情共用提交锁及错误处理，启动后留在当前页。
export function FindingRetestDialog({ findingId, findingName, onClose, onStarted }: FindingRetestDialogProps) {
  const notesId = React.useId();
  const [notes, setNotes] = React.useState("");
  const [submitting, setSubmitting] = React.useState(false);
  const submitLock = React.useRef(false);

  async function start() {
    if (submitLock.current) return;
    submitLock.current = true;
    setSubmitting(true);
    let result: Awaited<ReturnType<typeof api.startFindingRetest>>;
    try {
      result = await api.startFindingRetest(findingId, notes.trim());
    } catch (e) {
      toast.error(`发起复测失败：${(e as Error).message}`);
      return;
    } finally {
      submitLock.current = false;
      setSubmitting(false);
    }
    // 服务端已成功创建复测后的动作与接口调用分开：父组件回调（列表状态更新等）一旦
    // 抛错，以前会被上面的 catch 当成接口失败并弹「发起复测失败」—— 实际已创建成功，
    // 且 onClose 不执行、弹窗停在提交前，用户可能再点一次「开始复测」。这里回调异常
    // 单独吞掉并记录，保证无论回调是否成功都关闭弹窗、提示真实结果。
    toast.success(result.created ? "复测已启动，可点击「复测中」查看会话" : "该漏洞正在复测，可查看已有会话");
    try {
      if (result.retest) onStarted?.(result.retest);
    } catch (e) {
      console.error("[finding-retest] onStarted 回调失败（复测已成功创建）:", e);
    } finally {
      onClose();
    }
  }

  return (
    <Dialog open onOpenChange={(open) => !open && !submitLock.current && onClose()}>
      <DialogContent>
        <DialogHeader>
          <DialogTitle>复测漏洞 #{findingId}</DialogTitle>
          <DialogDescription className="break-words">
            {findingName ? <span className="mb-2 block">{findingName}</span> : null}
            复测 Agent
            将读取原证据和测试约束，在独立会话中执行针对性验证。复测成功完成且确认修复后，漏洞状态自动改为「已修复」，其他结论保留原状态。
          </DialogDescription>
        </DialogHeader>
        <FieldGroup>
          <Field data-disabled={submitting}>
            <FieldLabel htmlFor={notesId}>补充说明（可选）</FieldLabel>
            <Textarea
              id={notesId}
              value={notes}
              maxLength={4000}
              rows={4}
              disabled={submitting}
              onChange={(e) => setNotes(e.target.value)}
              placeholder="例如：使用原测试账号验证原接口；修复版本为 v2。"
            />
            <FieldDescription>可补充修复版本、测试条件或本次限制。</FieldDescription>
          </Field>
        </FieldGroup>
        <DialogFooter>
          <Button variant="outline" disabled={submitting} onClick={onClose}>
            取消
          </Button>
          <Button disabled={submitting} onClick={() => void start()}>
            {submitting ? <Spinner data-icon="inline-start" /> : <RotateCcwIcon data-icon="inline-start" />}
            {submitting ? "正在创建…" : "开始复测"}
          </Button>
        </DialogFooter>
      </DialogContent>
    </Dialog>
  );
}
