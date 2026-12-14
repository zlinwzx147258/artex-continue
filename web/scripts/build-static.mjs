// 静态导出构建入口（跨平台）。
//
// fix: 原 npm script 是 `NEXT_EXPORT=1 next build`。那是 POSIX 的「命令前赋环境变量」写法，
// cmd.exe 会把它解析成命令 `NEXT_EXPORT` 并直接失败：
//   'NEXT_EXPORT' 不是内部或外部命令，也不是可运行的程序或批处理文件。
// 于是 Windows 上永远跑不到 next build，也就永远生不出 web/out，
// 进而 `go build -tags embedui` 必然因 server/webui/dist 缺失而失败。
//
// 这里把环境变量在 Node 里设置，再以同一个 Node 可执行文件调用 Next 的入口脚本。
// 选择理由（对比任务书给的三个方案）：
//   (a) 在 next.config 里写死 output:'export' —— 会让 `next dev` 也进入导出模式，
//       失去 /api 反代与 HMR，破坏开发流程，故只把它作为「由 NEXT_EXPORT 驱动」保留；
//   (b) `set NEXT_EXPORT=1&& next build` —— 纯 cmd 语法，POSIX 下必坏；
//   (c) 本方案 —— 一份脚本两个平台行为一致，且不新增任何依赖（不需要 cross-env）。
//
// 直接调用 node_modules/next/dist/bin/next 而不是 .bin/next shim：
// .bin 下是 .cmd/.ps1/shell 包装脚本，行为在各平台/各 shell 下不一致，
// 这里用同一个 node 直接执行入口，规避 shim 差异。
import { spawn } from "node:child_process";
import { fileURLToPath } from "node:url";

const nextBin = fileURLToPath(new URL("../node_modules/next/dist/bin/next", import.meta.url));

const child = spawn(process.execPath, [nextBin, "build"], {
  stdio: "inherit",
  env: { ...process.env, NEXT_EXPORT: "1" },
});

child.on("exit", (code, signal) => {
  if (signal) {
    console.error(`[build-static] next build 被信号终止：${signal}`);
    process.exit(1);
  }
  process.exit(code ?? 1);
});
child.on("error", (err) => {
  console.error(`[build-static] 无法启动 next build：${err.message}`);
  process.exit(1);
});
