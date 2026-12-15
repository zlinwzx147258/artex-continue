"use client";

import * as React from "react";

import { DownloadIcon, Loader2Icon } from "lucide-react";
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

export function InstallKernelDialog({
  open,
  onOpenChange,
  binaryFound,
  onInstalled,
}: {
  open: boolean;
  onOpenChange: (open: boolean) => void;
  binaryFound: boolean;
  onInstalled: () => void;
}) {
  const [downloadUrl, setDownloadUrl] = React.useState("");
  const [proxyUrl, setProxyUrl] = React.useState("");
  const [installing, setInstalling] = React.useState(false);

  const handleInstall = async () => {
    if (installing) return;
    setInstalling(true);
    try {
      const res = await api.proxyMihomoInstall({
        ...(downloadUrl.trim() ? { download_url: downloadUrl.trim() } : {}),
        ...(proxyUrl.trim() ? { proxy_url: proxyUrl.trim() } : {}),
      });
      toast.success(`Mihomo 内核已安装：${res.version || res.asset}`, {
        description: res.path,
      });
      onInstalled();
      onOpenChange(false);
    } catch (err) {
      toast.error(`安装内核失败：${(err as Error).message}`);
    } finally {
      setInstalling(false);
    }
  };

  return (
    <Dialog open={open} onOpenChange={onOpenChange}>
      <DialogContent className="sm:max-w-lg">
        <DialogHeader>
          <DialogTitle>{binaryFound ? "更新 / 重新安装 Mihomo 内核" : "一键安装 Mihomo 内核"}</DialogTitle>
          <DialogDescription>
            从官方 GitHub Release 或自定义镜像下载适配当前平台的 Mihomo 二进制文件，并存放于 ARTEX 隔离托管目录中。
          </DialogDescription>
        </DialogHeader>

        <div className="grid gap-4 py-2">
          <div className="grid gap-2">
            <Label htmlFor="install-download-url">自定义镜像 / 下载地址（可选）</Label>
            <Input
              id="install-download-url"
              className="font-mono text-xs"
              placeholder="留空默认拉取官方最新 Release，或填直链 .zip / .gz"
              value={downloadUrl}
              disabled={installing}
              onChange={(e) => setDownloadUrl(e.target.value)}
            />
            <p className="text-muted-foreground text-xs">
              支持 GitHub 镜像加速直链或内网制品库归档文件（.zip / .gz）。
            </p>
          </div>

          <div className="grid gap-2">
            <Label htmlFor="install-proxy-url">下载代理（可选）</Label>
            <Input
              id="install-proxy-url"
              className="font-mono text-xs"
              placeholder="例如 http://127.0.0.1:7890 或 socks5://127.0.0.1:1080"
              value={proxyUrl}
              disabled={installing}
              onChange={(e) => setProxyUrl(e.target.value)}
            />
            <p className="text-muted-foreground text-xs">
              若当前宿主机直连 GitHub 受阻，可临时指定一个代理完成首次下载。
            </p>
          </div>
        </div>

        <DialogFooter>
          <Button type="button" variant="outline" disabled={installing} onClick={() => onOpenChange(false)}>
            取消
          </Button>
          <Button type="button" disabled={installing} onClick={() => void handleInstall()}>
            {installing ? <Loader2Icon className="size-4 animate-spin" /> : <DownloadIcon className="size-4" />}
            {installing ? "正在下载安装…" : "开始安装"}
          </Button>
        </DialogFooter>
      </DialogContent>
    </Dialog>
  );
}
