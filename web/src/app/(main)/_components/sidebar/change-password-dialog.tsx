"use client";

import * as React from "react";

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
import { Input } from "@/components/ui/input";
import { Label } from "@/components/ui/label";
import { api } from "@/lib/api";

export function ChangePasswordDialog({
  open,
  onOpenChange,
}: {
  readonly open: boolean;
  readonly onOpenChange: (open: boolean) => void;
}) {
  const [oldPassword, setOldPassword] = React.useState("");
  const [newPassword, setNewPassword] = React.useState("");
  const [confirmPassword, setConfirmPassword] = React.useState("");
  const [saving, setSaving] = React.useState(false);
  // 请求归属：关闭弹窗后旧请求的 .then/.finally 不得再回写状态（否则会把重新打开的
  // 弹窗关掉、或让新弹窗一打开就显示「修改中…」）。每次提交自增，回调里校验。
  const requestSeq = React.useRef(0);

  // reset fields whenever the dialog closes
  React.useEffect(() => {
    if (!open) {
      setOldPassword("");
      setNewPassword("");
      setConfirmPassword("");
      // saving 也必须复位：以前只清三个输入，关闭时在途请求留下的 saving=true 会让
      // 重新打开的弹窗输入全禁用、按钮一直显示「修改中…」。
      setSaving(false);
      requestSeq.current++;
    }
  }, [open]);

  function submit(e: React.FormEvent) {
    e.preventDefault();
    if (saving) return; // 保存中禁止重复提交
    if (!oldPassword || !newPassword) {
      toast.error("请填写当前密码和新密码");
      return;
    }
    if (newPassword !== confirmPassword) {
      toast.error("两次输入的新密码不一致");
      return;
    }
    const seq = ++requestSeq.current;
    setSaving(true);
    api
      .changePassword(oldPassword, newPassword)
      .then(() => {
        if (seq !== requestSeq.current) return; // 弹窗已关闭/已重新提交：丢弃过期结果
        toast.success("密码已修改");
        onOpenChange(false);
      })
      .catch((err) => {
        if (seq !== requestSeq.current) return;
        toast.error(`修改失败：${(err as Error).message}`);
      })
      .finally(() => {
        if (seq !== requestSeq.current) return;
        setSaving(false);
      });
  }

  return (
    <Dialog
      open={open}
      onOpenChange={(next) => {
        // 保存中不允许关闭：ESC/点遮罩关掉后请求仍在飞行，其回调会关掉之后重新打开的
        // 弹窗并弹出成功提示。请求归属校验已兜底，这里再挡住误触。
        if (!next && saving) return;
        onOpenChange(next);
      }}
    >
      <DialogContent className="sm:max-w-md">
        <form onSubmit={submit}>
          <DialogHeader>
            <DialogTitle>修改密码</DialogTitle>
            <DialogDescription>
              用户名固定为 <b>ARTEX</b>。需先输入当前密码验证；修改后已签发的登录 token 仍有效直至过期。
            </DialogDescription>
          </DialogHeader>
          <div className="flex flex-col gap-3 py-4">
            <div className="flex flex-col gap-1.5">
              <Label htmlFor="cp-old">当前密码</Label>
              <Input
                id="cp-old"
                type="password"
                autoComplete="current-password"
                value={oldPassword}
                disabled={saving}
                onChange={(e) => setOldPassword(e.target.value)}
              />
            </div>
            <div className="flex flex-col gap-1.5">
              <Label htmlFor="cp-new">新密码</Label>
              <Input
                id="cp-new"
                type="password"
                autoComplete="new-password"
                value={newPassword}
                disabled={saving}
                onChange={(e) => setNewPassword(e.target.value)}
              />
            </div>
            <div className="flex flex-col gap-1.5">
              <Label htmlFor="cp-confirm">确认新密码</Label>
              <Input
                id="cp-confirm"
                type="password"
                autoComplete="new-password"
                value={confirmPassword}
                disabled={saving}
                onChange={(e) => setConfirmPassword(e.target.value)}
              />
            </div>
          </div>
          <DialogFooter>
            <Button type="button" variant="outline" onClick={() => onOpenChange(false)} disabled={saving}>
              取消
            </Button>
            <Button type="submit" disabled={saving}>
              {saving ? "修改中…" : "确认修改"}
            </Button>
          </DialogFooter>
        </form>
      </DialogContent>
    </Dialog>
  );
}
