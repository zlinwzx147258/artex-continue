<div align="center">

# ARTEX Continue

**面向 24/7 长周期自主执行的崩溃自愈双模式多智能体平台 — Go 单二进制内嵌前端 + PostgreSQL DAG + Next.js 16**

[![License: AGPL-3.0](https://img.shields.io/badge/License-AGPL--3.0-blue.svg)](LICENSE)
[![Release](https://img.shields.io/badge/Release-v0.4.3-10b981?logo=github)](https://github.com/zlinwzx147258/artex-continue/releases/latest)
[![Go](https://img.shields.io/badge/Go-1.26+-00ADD8?logo=go&logoColor=white)](go.mod)
[![Next.js](https://img.shields.io/badge/Next.js_16-React_19-black?logo=next.js)](web/package.json)
[![PostgreSQL](https://img.shields.io/badge/PostgreSQL-16+-336791?logo=postgresql&logoColor=white)](docker-compose.yml)
[![Zero-Docker](https://img.shields.io/badge/原生部署-Windows_%26_Linux_免_Docker-0ea5e9)](#快速开始与部署指南)
[![KV Cache & Mihomo](https://img.shields.io/badge/前缀缓存_98%25%2B-内置_Mihomo_内核-f59e0b)](#前缀缓存引擎与内置-mihomo-流量内核)
[![3-Layer Audit](https://img.shields.io/badge/全量三层审计-550%2F550_文件_%C2%B7_108%2B14_项修复-8b5cf6)](HARDENING-LOG.md)

**[English](README.md)** | **简体中文** | **[完整加固与 108+14 项修复档案](HARDENING-LOG.md)**

[为什么选择 ARTEX Continue](#为什么选择-artex-continue) · [总体架构](#总体技术架构) · [双模式与提示词](#双模式架构与提示词管理中心) · [前缀缓存与 Mihomo](#前缀缓存引擎与内置-mihomo-流量内核) · [工程加固](#工程加固里程碑总览) · [快速开始](#快速开始与部署指南) · [界面预览](#界面预览) · [API 与目录](#核心-api-与仓库结构) · [渊源与协议](#项目渊源致谢与-agpl-30-协议)

</div>

---

**ARTEX Continue（`artex-continue`）** 是在原开源项目 **ARTEX** 归档下架后发起的深度加固与双模式演进延续版——采用 **零 CGO 依赖的 Go 单二进制**（`go:embed` 内嵌 Next.js 16 / React 19 前端 + 内嵌 `norma` 多智能体运行时 + PostgreSQL 16+）。它在同一套崩溃自愈的 24/7 自主调度内核上融合了 **通用自主工作模式（`general`）** 与 **安全评估模式（`security`）**，搭载 **DeepSeek / 多供应商 `97%–99%+` KV 前缀缓存引擎（`F405` + `F409`）** 与 **内置 Mihomo 流量内核及可选 LLM 路由（`F406`–`F408`）**，原生支持 **Windows 免 Docker 绿色一键部署**，并在 `v0.3.15` 基线之上完成了 **61 个批次工程迭代**与覆盖全仓 **`550/550` 生产文件的三层深度审计（闭环修复 108 + 14 项高危缺陷与代理冲突）**。

| 全局态势仪表盘（Token 统计 · 活跃状态 · 实时活动流） | 持久化探索与规划有向无环图（Goal → Intent → Fact/Deliverable） |
| :---: | :---: |
| ![仪表盘](screenshots/dashboard.png) | ![规划与探索图谱](screenshots/graph.png) |

---

## 为什么选择 ARTEX Continue

市面上常见的单循环 ReAct Agent 框架在运行 **15–30 分钟** 后往往撞上工程瓶颈：**上下文膨胀与缓存抖动烧穿预算**、**单线程串行且崩溃前功尽弃**、**运行期黑盒无法插话纠偏**以及**代理与流量录制相互打架**。`artex-continue` 以七大架构突破构建了真正可跨天运行的自主底座：

| 传统单循环 ReAct Agent 的典型痛点 | ARTEX Continue 的 24/7 长周期工程解法 |
| :--- | :--- |
| **易失内存状态** — 进程崩溃或数据库闪断即丢失数小时进度 | **1. 持久化 PostgreSQL 探索 DAG（`goal` → `intent` → `fact` / `deliverable` / `finding`）**：目标、意图、证据与产物血缘实时落库。PostgreSQL 短暂重启时，`dbGate` 自动泊车并将写回暂存至本地原子溢出队列（`db/spool`），恢复瞬间**先完整重放（`0` 丢写）再唤醒业务**。 |
| **长对话累积幻觉与单线程串行低效** | **2. 事件驱动无状态总规划者 + 并行执行池（`worker ×N`）**：`planner` 每次唤醒均以**全新无状态会话**读取态势快照（`graph_overview`）与跨轮 `TodoWrite` 阶段门禁；并行 Worker 在专属 `i<intent_id>/` 目录执行，支持 `search_all_worker_traces` 跨流检索同侪细节，步数/时长到点前进入 `180s` **收尾结算窗口**优雅交接 `exhausted` / `blocked` 断点。 |
| **跨天运行上下文无限膨胀打爆窗口** | **3. 冷图分层摘要压缩（Cold-Graph Digest Compaction）**：已完结历史子图在后台自动归并为高信噪比 `digest` 冷区节点（`NodesLite` 查询层提速 `~20.9×` + 标签传播社区切分）；规划者仅读「热区前沿 + 冷区摘要」，需深究细节时随时调用 `expand_digest(id)` 无损展开。 |
| **运行期黑盒 — 无法中途微调方向或无损追问** | **4. 不停机人在环路协同与 `/btw` 旁路问答**：运行中可通过 `steer_work` **向活跃 Worker 实时下发方向纠偏（无需杀进程重跑）**、`add_hint` 注入线索、`set_goals` 追加目标唤醒已完结任务；输入 `/btw <问题>` 基于自动剥离大图字节的独立压缩快照即时问答；高危操作由 **Intercept Gate**（规则门禁 + 人工弹窗审批 + 独立计量的 **LLM 裁判**）把关。 |
| **断电撕裂写导致会话录整文件失忆或上游 `400`** | **5. 崩溃安全 `fsync` JSONL 会话录**：每轮写入强制 `f.Sync()` 刷盘；`LoadTolerant` 自动跳过损坏行、救回 NUL 零段后的完整尾记录，并通过双向 `cleanResumed` 摘除孤立 `tool_use`/`tool_result` 及保护压缩边界，将受损会话历史丢失率从 **`55% 降至 0.03%`**。 |
| **单一连接挂死、KV 缓存抖动或像素炸弹烧穿成本与稳定性** | **6. `97%–99%+` KV 前缀缓存、会话粘性故障转移与五道防线多模态视觉**：空闲门控分块 `MicroCompact`、**DeepSeek V3.2 `<think>` 安全的提醒折叠**、静态前置有序黑板与 FNV-1a 会话粘性 `llmpool` 将稳定循环 KV 命中率推至 **`97%–99%+`**；配套半开探针熔断器、**三层流式看门狗**（首字 `180s` / 逐 Token 空闲 `120s` / 可选总墙钟）、**五道像素炸弹防线**（单图 `5 MiB / 64 MP / 16384 px`、单请求 `20 张 / 16 MiB / 256 MP`）、Skills、MCP（`http`/`sse`/`stdio`）、6 渠道推送与冷归档。 |
| **代理输入框分散冲突、Worker 真实 IP 泄漏与 MITM 串联断链** | **7. 内置受控 Mihomo 旁路内核与三态出口接管（`/system/proxy`）**：受控 MetaCubeX `mihomo` 旁路内核（`keyDir/mihomo` `0600` 凭据隔离、一键安装内核、掩码订阅、7 协议节点构建、实时测速/连接监控/可选 TUN）统一 `mihomo \| manual \| direct` 出口——安全录包下无缝串联 `Worker → MITM → Mihomo → 节点`，通用模式直通 `Worker → Mihomo → 节点`；支持**可选三态 LLM 供应商代理**（本机回环 Ollama/vLLM 自动直连）、`WebFetch` 代理失败禁直连防泄漏及**实时 8 规则冲突检测器**。 |

---

## 总体技术架构

```mermaid
flowchart TB
  subgraph UI["前端交互层 — Next.js 16 + React 19 (go:embed 单二进制内嵌)"]
    SW["侧栏模式切换器 · /setup 初始化选择 · 顶栏实时代理状态胶囊"]
    WS["双模式工作台: 通用 8 页签 + 交付物中心 | 安全 10 页签 + 资产覆盖图 + 流量证据"]
    PR["双模式提示词管理中心 (/system/prompts) & Mihomo 代理工作台 (/system/proxy)"]
    HITL["人在环路主控对话 · steer_work 实时纠偏 · /btw 旁路问答 · 拦截审批卡片"]
  end

  subgraph SRV["服务与韧性层 — Go 单二进制 (REST /api/* + 同源 SSE)"]
    MGR["任务生命周期管理器 · 定时调度器 · 超时收尾协调器 · 冷归档引擎"]
    DBG["数据库可用性闸门与本地原子溢出重放 (dbGate + db/spool)"]
    POOL["会话粘性 LLM 故障转移池 · 98%+ 前缀缓存引擎 · 三层正交流式看门狗"]
  end

  subgraph ENG["24/7 事件驱动自主内核 — 内嵌 Norma 运行时"]
    GOALS["目标与约束红线拆解器 (general_goals / goals)"]
    PLAN["无状态事件驱动总规划者 (general_planner / planner + 跨轮 TodoWrite)"]
    WORK["并行专职执行池 (general_worker / worker x N · 独立子目录工作区)"]
    MAIN["人在环路主控协作官 (general_mainagent / mainagent) + /btw 独立快照引擎"]
  end

  subgraph STATE["持久化双模式域模型与崩溃安全存储"]
    DAG[("PostgreSQL 探索与规划 DAG: goal / intent / fact / digest / hint")]
    DELIV[("通用模式: task_deliverables (7 类型 x 4 状态) + 工作区产物")]
    ASSET[("安全模式: 全局企业资产图谱 + findings 漏洞库 + 不可变 MITM 流量证据")]
    TX[("崩溃安全 JSONL 会话录: fsync + 容错加载 + 尾段救回")]
  end

  subgraph EXT["多模态视觉、安全护栏、Mihomo 流量内核与热插拔生态"]
    VIS["原生多模态视觉 (Anthropic / OpenAI Chat / Responses + 五道像素炸弹防线)"]
    GUARD["工具级安全拦截门禁 (allow/deny 规则 + 人工审批 + 独立计量 LLM 裁判)"]
    TOOLS["全工具链: Edit / MultiEdit / Bash / WebSearch / Skills / MCP (HTTP·SSE·Stdio)"]
    NET["受控 Mihomo 内核与三态出口路由 (Worker/MITM 串联 · 可选 LLM 代理 · Safedial)"]
  end

  UI -->|"REST + SSE"| SRV
  SRV --> ENG
  GOALS --> DAG
  PLAN <-->|"态势预取 / 派发意图 / prove_goal"| DAG
  WORK -->|"record_fact + 跨 Worker 轨迹检索"| DAG
  WORK -->|"通用模式: record_deliverable"| DELIV
  WORK -->|"安全模式: insert_assets / record_finding"| ASSET
  ENG --> TX
  ENG --> POOL --> VIS
  POOL -.->|"可选 proxy_llm"| NET
  WORK --> GUARD --> TOOLS --> NET
  SRV <--> DBG --> DAG
```

---

## 双模式架构与提示词管理中心

`artex-continue` 在同一套 24h 高可靠内核上提供深度定制、零交叉污染（`F403` 铁律）的两种运行模式，对历史任务与归档 **100% 向后兼容**：

| 维度 | 通用工作模式 (`general`) | 安全渗透模式 (`security`) |
| :--- | :--- | :--- |
| **核心定位** | **24h 通用自主生产力平台**：端到端软件研发、深度调研、数据分析、长周期运维巡检与技术文档交付 | **经典授权安全评估与代码审计系统**：100% 原样保留上游全部能力并深度加固 |
| **内置专属角色** | **5 个**：`general_goals` · `general_planner` · `general_worker` · `general_mainagent` · `general_assistant` | **8 个原版角色**：`goals` · `planner` · `worker` · `mainagent` · `auto` · `pentest` · `reporter` · `retester` |
| **提示词与场景模板** | **5 套通用系统提示词 + 6 套场景模板**（软件研发 / 深度调研 / 数据分析 / 24h 持续巡检 / 根因排障 / 技术方案文档） | **100% 原样保留改造前原始网安系统提示词 + 5 套授权评估与防御审计模板**（随时 Diff、回滚与一键恢复默认） |
| **内置领域 Skills** | `software-engineering` · `deep-research` · `data-analysis` · `long-horizon-ops` | `api-recon` · `playwright-cli` · `scopesentry`（支持按 Agent 自由组合） |
| **成果模型与验收** | **`task_deliverables` 交付物表**（`report`/`code`/`dataset`/`analysis`/`document`/`artifact`/`milestone` × `draft`→`final`→`verified`→`archived`），自动镜像生成 `KindFact` 证据节点驱动 `prove_goal` | **全局企业资产图谱 + 探索 DAG 双图锚定**（`exploration_anchors`）、`findings` 漏洞库、不可变流量证据快照与一键独立 `retester` 复测 |
| **网络与工具链姿态** | 解锁完整研发与检索工具链（`MultiEdit`/`Glob`/`Grep`/`WebSearch`/`WebFetch`）；**零 MITM 代理劫持 & 零 `.edu`/`.gov` 误拦**（支持直连或 `Worker → Mihomo/手动代理 → 节点`） | Worker 流量经 **记录型 MITM 代理** 全文留痕（无缝串联上游出口：`Worker → MITM → Mihomo/手动代理 → 节点`）；严格执行 Fail-Closed **AssetGate** 门禁（默认拦截 `.gov`/`.edu`） |
| **反停滞与工作台** | `stall.ObserveGeneral`（按意图完成率与交付物/事实节奏观测，绝不因 `findings=0` 误报）；**清爽 8 页签工作台** + `GeneralMarkdown` 执行摘要报告 | `stall.Observe`（按单任务动态 `p90`/`max` 分位基线观测）；**完整 10 页签工作台** + ScopeSentry 同步 + 分级漏洞报告 |

### 双模式提示词管理中心（`/system/prompts`）与全链路默认模式选择

- **全透明角色提示词工作台**：按模式分层纳管全部 **13 个内置角色**（5 个 `general` + 8 个原版 `security` + 自定义共享角色）。支持点击**变量胶囊（Variable Chips）**在光标处精准插入 `{{.VarName}}`（服务端 Go `text/template` 语法与白名单强校验）、填入样例值**实时渲染预览**，并独立高亮展示运行时由代码硬编码追加的**只读固定尾段（`code_tail`）**，让「数据库可编辑正文 + 运行时只读代码尾段 = 最终完整 System Prompt」一目了然。
- **任意双版本 Diff、无损回滚与一键恢复原版默认**：可在「当前未保存草稿」「当前生效版」「任意历史版本」与「二进制固化的原版/内置默认」之间切换 **Unified（统一视图）** 或 **Side-by-Side（左右分栏）** 逐行对比，一键回滚历史版本或**一键恢复原版默认提示词**（自动生成新版本，历史定制零丢失）。
- **收尾词、安全裁判词、场景模板库与 JSON 提示词包**：专页纳管**单轮耗尽收尾词**、**任务总超时收尾词**与**拦截门禁安全兜底裁判词（LLM Judge）**；内置 **11 套双模式场景模板**，支持一键 **「应用到新任务」**（自动携带对应模式、正文与推荐验收目标 `goal_hint`）或 **「应用到对话」**；支持按模式导出/导入标准 **JSON 提示词包**（含 `dry_run` 零写入变更预检表与 `skip`/`overwrite`/`rename` 冲突策略）。
- **安装期 · 首次 `/setup` · 运行时全周期默认模式选择**：支持在安装脚本（`install-win.ps1 -DefaultMode general|security`、`install.sh`、`ARTEX_DEFAULT_MODE`、`config.json`）预设默认模式，首次访问 **`/setup`** 初始化密码时通过双卡片选择器一键确认，日常随时在左侧栏顶部一键切换全局模式或按单任务独立指定 `mode`。

---

## 前缀缓存引擎与内置 Mihomo 流量内核

- **DeepSeek 与多供应商 `97%–99%+` KV 前缀缓存架构（`F405`）**：
  - **零热轮次滑动篡改与 `<think>` 安全的提醒折叠**：空闲门控分块 `MicroCompact` 在 5 分钟 `CacheIdleTTL` 缓存热窗内保持 `60%–85%` 历史工具结果字节冻结（达 `85%` 紧急水位时分批泄压并冷却 5 轮）；框架注入的纯文本引导（`TodoReminder`、`SkillInvocation`、任务通知与 `Settlement`）在 OpenAI 线协议层自动折叠追加至末尾 `role: "tool"` 消息内，使 **DeepSeek V3.2** 服务端绝不在循环中途回溯剥离历史 `<think>` 块（真实人类输入与图片消息永不折叠）。
  - **字节级稳定前缀、会话粘性 `llmpool` 与 `by_worker` 分通道看板**：`Settlement` 收尾保持 `req.Tools` 不变、`AutoCompact` 分叉复用父前缀、静态规则前置 + 确定性有序 `graph_overview` 黑板 JSON（`{{.Now}}` 粗化至小时、剥离易变时间戳、确定性排序 MCP/Subagent 工具）、FNV-1a 会话亲和与故障转移钉住（`/btw` 复用父会话）、Anthropic 4 断点 `cache_control`，并在仪表盘与任务总览展示 1 位小数 `by_worker` 命中率卡片。
- **内置 Mihomo 流量内核与全栈统一出口路由（`F406` · `/system/proxy`）**：
  - **受控隔离的 Mihomo 旁路内核**：零新增外部 Go 模块构建 `mihomo/` 管理层（运行配置与密钥存储于 `data/` 之外的 `keyDir/mihomo` 目录并强制 `0600` 权限，配备随机 32 字节 Bearer 控制密钥、仅监听回环且通过 `safedial` 对 Worker 封锁控制端口、自动探测端口冲突），提供一键下载安装官方内核、订阅链接掩码导入、7 协议快速节点构建器、原生 YAML 编辑、策略组实时测速选路、活跃连接上下行监控、内核日志与可选 TUN 模式。
  - **Worker 全流量接管、可选三态 LLM 代理与 8 规则实时冲突检测**：互斥三态 `egress_mode`（`mihomo` | `manual` | `direct`）按子系统开关精细接管 Worker 全执行链（Bash/PowerShell/PTY/`WebFetch`/浏览器 MCP/Enrich/自定义脚本）、Web Search、在线自更新、远程 MCP、通知推送与 Enrich DNS；支持**可选 LLM 供应商代理**（`proxy_llm` 默认关闭，每配置支持 `跟随全局 / 强制直连 / 自定义` 三态并对本机回环 Ollama/vLLM 自动直连绕过），闭环修复 **14 项历史代理冲突**并通过顶栏状态胶囊与 8 规则实时冲突检测器透明呈现。

---

## 工程加固里程碑总览

相比已归档的 `v0.3.15` 上游基线，`artex-continue`（`v0.4.3`）历经 **61 个完整批次的工程演进**与覆盖全仓 **`550/550`（`100.0%`）生产源码文件的本地确定性三层（单文件 / 跨模块 / 系统并发交互）代码审计**：

| 加固里程碑阶段 | 覆盖范围 | 经独立复核的工程成果与实测指标 |
| :--- | :--- | :--- |
| **基线致命漏洞清零与 `T1–T6` 性能治理** | Batch 1 – 10 | 清零初始 **8/8 项 Critical 漏洞（`C-1`–`C-8`）**；启动期 PostgreSQL 表级独占锁关系数 **`21 → 0`**；批量资产写入 **`115×–575×`**；`MetGoalsSince` **`109×`**；日志脱敏前置门控 **`18.9×–59.5×`**；`intercept.Match` **`20 → 1 alloc/op`** |
| **原生多模态视觉与五道防线** | Batch 11 – 20, 31 – 37 | 贯通 Anthropic / OpenAI Chat / Responses 原生识图；落地**五道像素解压炸弹防线**（`40 MiB` 超大图峰值内存分配 **`40.02 → 0.05 MiB`**）；修复工具调用后 Turn 2+ 丢图并建立 24h 视觉能力自愈 |
| **24/7 停机自愈与崩溃防丢** | Batch 21 – 30, 46 – 53 | **三层正交 LLM 流式看门狗**消除 `706.6s` 建连黑洞（且放行 `259.8s` 健康深度长推理）；`dbGate` + 原子 `db/spool` 实测数据库停机 **`0` 丢写**；`39/39` 后台协程覆盖 panic 屏障；受损 JSONL 会话丢失率 **`55% → 0.03%`** |
| **`R400` 全仓 100% 三层深度审计** | Batch 54（`F402+`） | 100% 审查 **`550/550`** 生产文件（后端/DB/运维 `195` + Agent/Norma `162` + Web 前端 `193`）；闭环修复 **`108` 项确认高危/致命缺陷（`14C / 93H / 1M`）+ `8` 项伴随缺陷**，核验误报 **`0`（`0%` FP）**，新增 **`24` 份 `f402_*_test.go`** |
| **双模式平台与提示词治理** | Batch 55 – 56（`F403`–`F404`） | `security` 100% 零回归上线 `general` 通用模式、`/system/prompts` 提示词中心（13 内置角色种子保护、只读 `code_tail`、11 场景模板、JSON 包 `dry_run`）、`/setup` 模式选择与 Windows 免 Docker PowerShell 5.1/7+ 套件 |
| **98%+ LLM 前缀缓存引擎** | Batch 57（`F405`） | 5m 空闲门控分块 `MicroCompact`、DeepSeek V3.2 `<think>` 安全提醒折叠、`Settlement` 工具锁定与 `AutoCompact` 同前缀分叉、有序黑板 JSON、FNV-1a 会话粘性 `llmpool` 与 `by_worker` 看板（命中率 **`~90% → 97%–99%+`**；新增 **`33` 项 `TestF405*`**） |
| **内置 Mihomo 内核与代理收口** | Batch 58（`F406`） | 受控 `mihomo/` 旁路内核 + `/system/proxy` 工作台、`Worker → MITM → Mihomo` 串联、可选三态 LLM 代理、闭环修复 **14 项代理与设置冲突** + 8 规则实时冲突检测器（新增 **`32` 项 `TestF406*`**；**`20/20` Go + `22/22` `norma` 包 + `34/34` 静态路由**全绿） |
| **Responses 缓存深化与异步 MITM / 进程托管** | Batch 59 – 61（`F407`–`F409`） | 异步 MITM 流量录制根治多 GB SQLite `reclaim()` 阻塞代理、`http_request` 模板修复与 Windows 直连 `NO_PROXY=*`、Windows Job Object 强绑定防孤儿 `mihomo.exe` + 60fps 折叠乐观切换 `ProxiesTab`、`prompt_cache_key` 粘性路由（400/422 透明回退）、Responses 中段提醒折叠、`MaxIdleConnsPerHost=128` 扩容、Worker 静态系统提示词跨意图共享与 `Compaction.PinnedContext` 及黑板尾部追加排序 |

👉 **[点击查看完整 61 批次编年史与 108+14 项缺陷/冲突修复全档案（`HARDENING-LOG.md`）→](HARDENING-LOG.md)**

---

## 快速开始与部署指南

> **运行前置要求**：**PostgreSQL 16+**（Windows 原生部署支持免安装绿色版自动初始化，Docker 部署已内置）及至少一个 **LLM API Key**（可通过环境变量预设，或启动后在 Web UI「系统 → LLM」可视化配置）。

### 方式一：下载预编译单二进制包（最快上手 — `v0.4.3`）

直接前往 **[GitHub Releases（`v0.4.3`）](https://github.com/zlinwzx147258/artex-continue/releases/latest)** 下载对应平台的零依赖单二进制发行包（已内嵌完整前端静态资源，无需安装 Go 或 Node.js）：支持 **`linux/amd64`**、**`linux/arm64`**、**`darwin/amd64`**、**`darwin/arm64`** 与 **`windows/amd64`**（附 `SHA256SUMS` 校验文件）。  
*（注：Windows 发行包 `.zip` 已完整内置 `artex.exe`、`start.bat`、`stop.bat` 与 `scripts\windows\*.ps1` 免 Docker 套件，配合下方绿色版 PostgreSQL 执行 `.\scripts\windows\install-win.ps1 -SkipBuild` 即可秒级初始化！）*

### 方式二：Windows 原生免 Docker 一键部署（Windows 用户强烈推荐）

无需 Docker Desktop、WSL2、Hyper-V 或系统级 MSI 安装器——仅需 **官方绿色版 PostgreSQL 压缩包 + `artex.exe` 单二进制**，完美兼容系统自带 Windows PowerShell 5.1 与 PowerShell 7+（因 PostgreSQL `initdb.exe` 安全限制，请在**普通非管理员 PowerShell** 窗口执行）：

```powershell
git clone https://github.com/zlinwzx147258/artex-continue.git
cd artex-continue

# 1) 准备绿色版 PostgreSQL（若本机 5432 端口已有运行中的 PostgreSQL 16+ 可跳过此步）：
#    前往 EDB 官方二进制页下载 Windows x86-64 PostgreSQL 16+ (.zip)：
#    https://www.enterprisedb.com/download-postgresql-binaries
#    解压至仓库根目录 .\pgsql\（确保存在 .\pgsql\bin\initdb.exe 与 pg_ctl.exe）

# 2) 一键初始化 UTF-8 / scram-sha-256 数据库 (.\pgdata，仅绑 127.0.0.1)、生成无 BOM UTF-8 config.json
#    并编译内嵌前端的 artex.exe（若已下载 Release 预编译 artex.exe，追加 -SkipBuild 即可免编译）：
.\scripts\windows\install-win.ps1 -DefaultMode general   # 或 -DefaultMode security（省略则交互式引导选择）

# 3) 一键拉起绿色 PostgreSQL 并通过 start.bat 守护启动（默认访问 http://localhost:8787，首次进入跳转 /setup）
.\scripts\windows\start-win.ps1

# 4) 优雅安全停机（自动写入 data\.stop 并仅终止当前仓库目录下的 artex.exe；追加 -StopDb 一并停止绿色 PG）
.\stop.bat
```

- **核心脚本速查**：[`scripts/windows/install-win.ps1`](scripts/windows/install-win.ps1)（支持 `-PgBinDir` / `-PgPort` / `-Addr` / `-DefaultMode` / `-SkipBuild` / `-ForceConfig`）· [`scripts/windows/start-win.ps1`](scripts/windows/start-win.ps1)（自动清理旧 `data\.stop` 并等待 `pg_isready`）· [`scripts/windows/stop-win.ps1`](scripts/windows/stop-win.ps1) / [`stop.bat`](stop.bat)（按进程绝对路径精准停机防误杀）· [`start.bat`](start.bat)（退出码 `74` 防盲目重启 / `75` 热换装 / 指数退避守护）。

### 方式三：Linux / macOS 原生单二进制部署

```bash
git clone https://github.com/zlinwzx147258/artex-continue.git
cd artex-continue

# 选项 A：交互式一键安装脚本（支持选 Docker 或本地编译，并交互选择或通过 ARTEX_DEFAULT_MODE 预设默认模式）
ARTEX_DEFAULT_MODE=general ./install.sh

# 选项 B：手动源码构建零 CGO 单二进制（需 Go 1.26+、Node.js 20+ 与 PostgreSQL 16+）
cd web && npm ci && npm run build:static && cd ..
rm -rf server/webui/dist && cp -r web/out server/webui/dist
CGO_ENABLED=0 go build -tags embedui -trimpath -o artex ./cmd/artex
cp config.example.json config.json   # 编辑数据库连接参数（或设置环境变量 ARTEX_PG_DSN）
./start.sh                           # start.sh 默认监听 http://localhost:9399（可通过 -addr :8787 自定义端口）
```

### 方式四：Docker Compose 容器化部署（支持本地全源码构建或 GHCR 镜像）

```bash
git clone https://github.com/zlinwzx147258/artex-continue.git
cd artex-continue
cp .env.example .env
# 编辑 .env：填写强随机 POSTGRES_PASSWORD，可选预设 ARTEX_DEFAULT_MODE=general|security 及 LLM API Key

# 通过内置 Dockerfile.source 本地构建并启动 PostgreSQL 16 + ARTEX（访问 http://localhost:8787）：
docker compose up -d --build
# （亦发布有多架构预构建镜像：ghcr.io/zlinwzx147258/artex-continue:latest；独立 /app/keys 目录卷彻底根除 jwt.key EISDIR）
```

> **零后端纯浏览器 Mock 交互预览**：暂未配置数据库或 API Key 但想直接体验全部 34 个页面交互？执行 `cd web && npm ci && NEXT_PUBLIC_MOCK=1 npm run dev` 即可在浏览器中零依赖预览完整双模式界面。
>
> **常用环境变量与反代提示**：`ARTEX_PG_DSN`（最高优先级数据库连接串）· `ARTEX_DEFAULT_MODE`（`general` | `security`，优先级：数据库设置 > 环境变量 > `config.json` `default_task_mode` > 默认 `security`）· `ARTEX_PG_AUTO_CREATE=1`（首次自动建库）· `ARTEX_KEY_DIR`（独立密钥目录）。使用 Nginx 反代 HTTPS 时请设置 `proxy_buffering off; proxy_cache off; proxy_read_timeout 3600s;` 以保障同源 SSE 实时流推送。

---

## 界面预览

<details><summary>📸 <b>点击展开查看全部 13 张平台核心与安全模式真实界面截图</b>（仪表盘与规划图谱已展示于页首）</summary>

| 任务中心（双模式筛选 · 里程碑进度 · 冷归档与恢复） | 会话与执行过程（主控 Agent · 并行 Worker · 工具调用链） |
| :---: | :---: |
| ![任务中心](screenshots/tasks.png) | ![会话与执行过程](screenshots/sessions.png) |

| 人在环路对话与自主助手（多模态贴图 · `/btw` · 实时引导） | Agent 工作台（双模式内置角色 · 提示词定制 · 触发器） |
| :---: | :---: |
| ![人在环路对话](screenshots/chat.png) | ![Agent 管理](screenshots/agents.png) |

| 多供应商 LLM 故障转移配置池与速率控制 | 工具安全拦截审批门禁与独立计量模型裁判 |
| :---: | :---: |
| ![LLM 配置池](screenshots/llm.png) | ![安全拦截与人工审批](screenshots/intercept.png) |

| 实时后端日志流（跨重启 Epoch 去重 · 历史分页回溯） | 安全模式：漏洞发现管理与一键独立 `retester` 复测 |
| :---: | :---: |
| ![实时后端日志](screenshots/logs.png) | ![漏洞发现](screenshots/findings.png) |

| 安全模式：企业资产图谱与多维检索 | 安全模式：力导向资产测试覆盖图（已测高亮 · 折叠展开） |
| :---: | :---: |
| ![企业资产](screenshots/assets.png) | ![资产测试覆盖图](screenshots/assets_test.png) |

| 安全模式：记录型 MITM 流量全文审计与不可变漏洞证据绑定 |
| :---: |
| ![流量录制](screenshots/traffic.png) |

</details>

---

## 核心 API 与仓库结构

除 `/api/health`、`/api/ready` 与 `/api/auth/{status,init,login}` 外，全站 `/api/*` 均受精确 JWT 白名单与 `http.MaxBytesReader` 请求体上限保护：

| 领域 | 代表性接口 | 核心能力说明 |
| :--- | :--- | :--- |
| **健康探针与溢出队列** | `GET /api/health` · `GET /api/ready` · `GET /api/spool` | 数据库闸门状态（PG 停机时 `/api/ready` 返 `503`）、多模态视觉统计与本地溢出队列指标 |
| **双模式任务与里程碑** | `GET / POST /api/tasks` · `POST /api/tasks/{id}/{goals,constraints}` | 按任务指定 `mode: "general" \| "security"` 与 `llm_profile_ids` 故障转移链，在线追加目标与 `allow`/`deny` 约束 |
| **通用结构化交付物** | `GET / POST /api/tasks/{id}/deliverables` · `GET /api/deliverables` | 按任务或全局过滤管理 7 类交付物（`kind` / `status` / `q` / `include_content`），防符号链接穿越校验 `artifact_path` |
| **双模式提示词治理** | `GET /api/prompts/{overview,export}` · `POST /api/prompts/import` · `POST /api/agents/{key}/prompt/{preview,rollback,reset}` · `/api/prompt-templates` | 变量实时渲染预览 + 只读 `code_tail`、历史版本无损回滚、一键恢复原版默认、11 套场景模板与 JSON 提示词包 `dry_run` 导入 |
| **Mihomo 与出口路由** | `GET /api/proxy/status` · `GET / PUT /api/proxy/config` · `/api/proxy/mihomo/{install,start,proxies,yaml,subscription/fetch,nodes/compile,connections,logs}` | 三态 `egress_mode`（`mihomo` \| `manual` \| `direct`）、官方内核一键装停、掩码订阅、可选 LLM 路由与 8 规则实时冲突诊断 |
| **工作区文件与冷归档** | `/api/workspace/{list,read,write,upload}` · `/api/task-archives/{id}/restore` | `wsRealPath` 防重解析点穿越的工作区在线读写，以及跨实例任务冷归档打包与一键无损恢复 |

```text
artex-continue/
├── cmd/artex/           # 单二进制入口（端口预绑定防双跑、退出码 74/75 守护协议、优雅排空停机）
├── agent/               # 双模式编排（general_* 与原版安全角色种子、静态前置提示词、确定性有序 DAG 黑板、冷图压缩）
├── server/              # REST/SSE 服务、Engine 调度循环、/system/prompts 与 /system/proxy 接口、受限工作区与冷归档
├── mihomo/              # 受控 MetaCubeX Mihomo 旁路内核（0600 keyDir 凭据隔离、一键安装器、YAML/节点构建器、控制客户端）
├── db/                  # 零 AEL 幂等 schema.sql、探索 DAG、task_deliverables、prompt_templates、by_worker 缓存统计、spool
├── llmpool/ & llmrec/   # FNV-1a 会话粘性半开探针熔断池 + UTF-8 安全截断的原始 LLM 录制器
├── guard/ & intercept/  # 工具调用前安全拦截规则引擎、人工弹窗审批与独立计量模型兜底裁判
├── skills/              # 热加载领域技能（software-engineering / deep-research / data-analysis / long-horizon-ops / ...）
├── scripts/windows/     # Windows 原生免 Docker 部署三件套（install-win.ps1 / start-win.ps1 / stop-win.ps1）
├── third_party/norma/   # 内嵌加固版 norma 运行时（空闲门控压缩 / <think> 安全提醒折叠 / 多模态视觉 / fsync / safedial）
└── web/                 # Next.js 16 + React 19 + Tailwind CSS 4 + shadcn/ui 静态导出前端工程（34 个静态路由）
```

### 贡献指南（Contributing）

欢迎提交 Issue 与 Pull Request（新增通用领域 `skills/*/SKILL.md`、模型适配器增强、交互打磨与底层可靠性改进）。提交 PR 前请确认全量零回归门禁通过，且不含任何真实密钥或私有路径：

```bash
go build ./... && go vet ./... && go test ./...
cd third_party/norma && go test $(go list ./... | grep -v '/noa') && cd ../..
cd web && npx tsc --noEmit && npm run build:static
```

---

## 项目渊源、致谢与 AGPL-3.0 协议

- **开源延续与上游致敬**：**ARTEX** 与 [`norma`](https://github.com/Autumn-27/norma) 多智能体引擎最初由 **[@Autumn-27](https://github.com/Autumn-27)** 原创设计并以 AGPL-3.0 协议开源。在原仓库及早期预编译镜像归档下架后，**`artex-continue`** 基于社区留存的 `v0.3.15` 开源快照（感谢 `mhtsec/ARTEX`、`Glasden/ARTEX`）持续维护演进，实现 100% 源码自包含构建与双模式平台升级。完整谱系与修改声明详见 [`NOTICE`](NOTICE) 与 [`CHANGELOG.md`](CHANGELOG.md)。
- **生态致谢**：前端管理台布局基础致谢 [Next.js Shadcn Admin Dashboard](https://github.com/arhamkhnz/next-shadcn-admin-dashboard)（© 2024 Mohammed Arham Khan, [MIT License](web/LICENSE)）；工具拦截审批详情卡片交互参考 [AegisHook](https://github.com/RuoJi6/AegisHook/blob/main/web/src/components/CallDetail.vue)；资产同步生态兼容 [ScopeSentry](https://github.com/Autumn-27/ScopeSentry)；早期自主探索设计参考 [Cairn](https://github.com/oritera/Cairn)。
- **开源协议（[AGPL-3.0](LICENSE)）**：本项目严格遵循 **GNU Affero General Public License v3.0**。任何衍生作品或修改后通过网络（含内部平台或 SaaS 服务）对外提供访问的部署，必须向服务使用者完整公开对应版本源代码。
- **合规使用与免责声明**：`通用工作模式（general）`面向合法合规的研发、调研、数据分析与运维生产（自动化执行前请善用 `allow`/`deny` 约束与拦截审批门禁）；`安全渗透模式（security）`**仅供个人学习、防御性代码审计研究及自有隔离靶场验证使用，严禁对任何未获明确合法授权的系统发起探测或测试**，使用者须严格遵守《网络安全法》《数据安全法》《个人信息保护法》及所在地法律法规并自行承担全部责任。本软件按**“现状（AS IS）”**提供，不附带任何明示或默示担保。
