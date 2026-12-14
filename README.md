<div align="center">

# ARTEX Continue (`artex-continue`)

**面向 24h 长周期自主执行的双模式多智能体工作与安全研究平台**  
*An Open-Source, Crash-Resilient 24/7 Autonomous Multi-Agent Platform — Dual-Mode Architecture for General Autonomous Work & Security Assessment*

[![License: AGPL v3](https://img.shields.io/badge/License-AGPL_v3-blue.svg)](LICENSE)
[![Go](https://img.shields.io/badge/Go-1.26+-00ADD8?logo=go&logoColor=white)](go.mod)
[![Next.js](https://img.shields.io/badge/Next.js_16-React_19-black?logo=next.js)](web/package.json)
[![PostgreSQL](https://img.shields.io/badge/PostgreSQL-16+-336791?logo=postgresql&logoColor=white)](docker-compose.yml)
[![Architecture](https://img.shields.io/badge/Mode-General_%2B_Security-10b981)](#三双模式架构artex-continue-的标志性进化)
[![Code Audit](https://img.shields.io/badge/3--Layer_OCR_Audit-550%2F550_Prod_Files-8b5cf6)](#四工程加固与质量里程碑56-批次演进与全量三层审计)

[**项目渊源**](#一项目渊源与开源延续) · [**核心架构哲学**](#二核心架构哲学为什么-artex-的设计领先于时代) · [**双模式架构**](#三双模式架构artex-continue-的标志性进化) · [**工程加固里程碑**](#四工程加固与质量里程碑56-批次演进与全量三层审计) · [**快速开始**](#五快速开始与部署指南) · [**界面预览**](#六界面预览) · [**目录与 API**](#七项目结构核心-api-与本地开发) · [**协议与致谢**](#八贡献指南开源协议与致谢)

</div>

---

> **English Summary**  
> **ARTEX Continue (`artex-continue`)** is a community-maintained, deeply hardened open-source continuation of the archived **ARTEX** autonomous multi-agent system (Go single binary with `go:embed` Next.js 16 / React 19 UI + PostgreSQL + embedded `norma` runtime).  
> While upstream ARTEX repositories and prebuilt Docker Hub / GitHub Release artifacts were archived and taken down, **`artex-continue`** makes the entire stack 100% buildable from source — including **first-class Zero-Docker Native Windows Deployment** (portable PostgreSQL + single embedded `artex.exe` binary) alongside Linux/macOS and Docker Compose — fixes **108 confirmed Critical/High defects** uncovered by a **100% (`550/550` production files) 3-layer code audit**, adds native **Multimodal Vision**, and introduces a signature **Dual-Mode Architecture** (with install-time & first-run `/setup` default mode selection plus a full **Dual-Mode Prompt Management Center** at `/system/prompts`):
> - **General Work Mode (`general`)**: A 24-hour autonomous execution platform for **Software Engineering, Deep Research, Data Analysis, Long-Horizon Operations, and Document Production**, featuring structured `task_deliverables` (`report`/`code`/`dataset`/`analysis`/`document`/`artifact`/`milestone`) linked directly to Exploration DAG `fact` proof nodes (`prove_goal`), 5 dedicated built-in agents, 6 built-in scenario prompt templates, 4 domain workflow skills, unhijacked network access, and an 8-tab General Task Workspace.
> - **Security Assessment Mode (`security`)**: 100% preserved & backward-compatible classic autonomous security research workflow (retaining all 8 original built-in security agent prompts intact with anytime version diff, rollback, and one-click restore, plus 5 defensive assessment templates) with dual Asset + Exploration graphs, MITM traffic recording & evidence snapshots, automated `retester` verification, ScopeSentry sync, and a 10-tab Security Task Workspace.

---

## 一、项目渊源与开源延续

**ARTEX** 最初由 [@Autumn-27](https://github.com/Autumn-27) 设计并开源（采用 **AGPL-3.0** 协议），是一套极具前瞻性的多智能体自主探索系统。此后原作者仓库（`Autumn-27/ARTEX`）以及早期官方 Docker Hub 镜像（`autumn27/artex`）与 GitHub Releases 预编译包相继停止维护并下架（老仓库已删库/归档，社区仅留存 `mhtsec/ARTEX`、`Glasden/ARTEX` 等基于 `v0.3.15` 时点的源码备份）。

然而，ARTEX 底层的**持久化有向无环图（Exploration DAG）+ 事件驱动总规划者（Planner）+ 并行执行池（Worker Pool）+ 冷图分层摘要压缩（Cold-Graph Digest Compaction）+ 不停机人在环路（Human-in-the-Loop）**架构，在解决「**24 小时跨天长周期自主任务不迷失、不丢状态、可实时纠偏**」这一核心工程难题上，远超常见的单循环 ReAct 对话套壳方案。

**`artex-continue`**（[https://github.com/zlinwzx147258/artex-continue](https://github.com/zlinwzx147258/artex-continue)）正是为了不让这一优秀架构止步于归档快照而发起的开源延续与深度演进项目：

1. **彻底摆脱失效上游依赖，100% 源码自包含构建**：将内嵌多智能体运行时引擎 [`norma`](https://github.com/Autumn-27/norma) 完整纳入仓库（`third_party/norma`），提供开箱即用的 **Windows 原生免 Docker 一键部署套件（`scripts/windows/*.ps1` + 绿色版 PostgreSQL + `artex.exe` 单二进制）**、`Dockerfile.source` 多阶段本地源码构建与 `build.sh` 跨平台打包，不再依赖任何已下架的第三方预编译镜像。
2. **从单一垂直工具进化为「通用工作 + 安全研究」双模式 24h 自主平台**：在 **100% 兼容并完整保留**原有安全渗透模式全部能力的基础上，将这套长周期多智能体调度引擎推广至日常高频生产力场景——推出一等公民的 **通用工作模式（`general`）**，覆盖端到端软件研发、多源深度调研、可复现数据分析、长周期运维巡检与结构化报告生产。
3. **工业级可靠性与安全加固**：在 `v0.3.15` 基线之上历经 **56 个批次的工程迭代**与覆盖全仓 **550/550 生产源码文件（100%）的三层深度代码审计**，系统性修复了崩溃恢复、上下文压缩、多供应商熔断故障转移、多模态视觉连续对话、SSRF/路径穿越防护以及前端并发竞态等百余项深水区缺陷。

> **开源致谢与谱系声明**：本项目严格遵循 **GNU Affero General Public License v3.0 (AGPL-3.0)** 开源协议，完整保留并致敬原作者 [@Autumn-27](https://github.com/Autumn-27) 对 ARTEX 与 `norma` 引擎的原创贡献、社区源码备份仓库（`mhtsec/ARTEX` / `Glasden/ARTEX`）、前端管理台模板基础（Mohammed Arham Khan, MIT License）、审批详情卡片交互参考（[AegisHook `CallDetail.vue`](https://github.com/RuoJi6/AegisHook/blob/main/web/src/components/CallDetail.vue)）、资产同步生态（[ScopeSentry](https://github.com/Autumn-27/ScopeSentry)）及架构设计参考（[Cairn](https://github.com/oritera/Cairn)）。

---

## 二、核心架构哲学：为什么 ARTEX 的设计领先于时代

市面上的大多数 Agent 框架在运行 15–30 分钟后便会遭遇三大瓶颈：**上下文膨胀导致注意力漂移**、**单线程串行执行效率低下且一旦进程崩溃前功尽弃**、以及**运行期间变成黑盒，人类既无法插话提问也无法实时纠偏**。

`artex-continue` 通过六大工程支柱，构建了真正面向 **24/7 无人值守与人机协同** 的自主执行底座：

### 总体技术架构图

```mermaid
flowchart TB
  subgraph UI["前端交互层 — Next.js 16 + React 19 (go:embed 单二进制内嵌)"]
    SW["侧栏一键模式切换 (通用工作 / 安全渗透)"]
    WS_GEN["通用工作台 (8 页签 + 交付物中心 + 工作区文件)"]
    WS_SEC["安全工作台 (10 页签 + 资产覆盖图 + 流量证据)"]
    HITL["人在环路主控对话 · /btw 旁路问答 · 实时拦截审批卡片"]
  end

  subgraph SRV["服务与韧性层 — Go net/http + JWT + 同源 SSE"]
    MGR["任务生命周期管理器 (Manager · Scheduler · Task Watchdog)"]
    DBG["数据库可用性闸门与本地溢出重放 (dbGate + Disk Spool)"]
    POOL["多供应商 LLM 故障转移池 · 半开探针熔断 · 3 层流式看门狗"]
  end

  subgraph ENG["24h 事件驱动自主引擎 — Embedded Norma Runtime"]
    GOALS["目标与约束拆解器 (goals / general_goals)"]
    PLAN["事件驱动总规划者 (planner / general_planner + 跨轮 TodoWrite)"]
    WORK["并行专职执行池 (worker / general_worker x N · 独立子目录)"]
    MAIN["人在环路主控官 (mainagent / general_mainagent + steer_work)"]
    SIDE["非阻塞旁路问答 (/btw Side-Question 独立快照上下文)"]
  end

  subgraph STATE["持久化状态与双模式域模型"]
    DAG[("探索与规划图谱 PostgreSQL DAG: goal / intent / fact / digest / hint")]
    DELIV[("通用模式 · task_deliverables 交付物库 + 任务工作区产物")]
    ASSET[("安全模式 · 全局企业资产图谱 + findings 漏洞库 + MITM 流量证据")]
    TX[("崩溃安全会话录 Crash-Safe JSONL Transcripts: fsync + 尾段救回")]
  end

  subgraph EXT["多模态、安全护栏与扩展生态"]
    VIS["原生多模态视觉 (Anthropic / OpenAI Chat / Responses + 像素炸弹防护)"]
    GUARD["工具级安全拦截门禁 (规则引擎 + 人工审批 + 独立计量模型兜底裁判)"]
    TOOLS["完整工具链: 文件编辑 / Bash / WebSearch / Skills / MCP (HTTP·SSE·Stdio)"]
    OPS["6 渠道通知推送 (钉钉/飞书/企微/Webhook/TG/邮件) + 冷任务归档与恢复"]
  end

  UI -->|"REST /api/* + SSE"| SRV
  SRV --> ENG
  GOALS --> DAG
  PLAN <-->|"态势预取 / 派发意图 / prove_goal"| DAG
  WORK -->|"record_fact + 跨流过程检索"| DAG
  WORK -->|"通用模式: record_deliverable"| DELIV
  WORK -->|"安全模式: insert_assets / record_finding"| ASSET
  ENG --> TX
  ENG --> POOL --> VIS
  WORK --> GUARD --> TOOLS
  SRV --> OPS
```

### 六大核心架构支柱

#### 1. 持久化探索与规划有向无环图（Persistent Exploration & Planning DAG）
- **状态在数据库，不在易失内存**：每一次目标拆解（`goal`）、子任务派发（`intent`）、实证观察（`fact`）、人为提示（`hint`）、阶段交付物（`deliverable`）或漏洞发现（`finding`），都通过明确的血缘边（`spawns` / `yields` / `derived_from` / `proves`）实时落入 PostgreSQL。
- **跨崩溃、跨重启、跨数据库闪断自愈**：即便宿主机断电重启或容器升级，引擎也能精确恢复运行现场；当 PostgreSQL 发生短暂抖动或重启时，`dbGate` 自动挂起后台循环，写回数据暂存至本地原子溢出队列（`db/spool`），待数据库恢复瞬间**先完整重放、再唤醒业务**，实现零状态丢失。

#### 2. 事件驱动总规划者 + 并行专职执行池（Event-Driven Planner + Parallel Worker Pool）
- **职责严格解耦**：`planner` 是全局唯一的总架构师与意图派发者，每次随图谱变化被唤醒时采用**无状态全新会话**读取预取态势快照（`graph_overview`），彻底杜绝长对话累积幻觉；`worker ×N`（并发度可在系统配置动态调整）从 Frontier 队列原子认领互不重叠的子任务工作流，在专属子目录（`i<intent_id>/`）内执行并落库后即干净退出。
- **跨轮串行依赖管理（Persistent `TodoWrite`）**：面对「① 架构调研 → ② 核心编码 → ③ 集成测试与报告汇总」或多步利用链等强前后依赖任务，`planner` 通过跨唤醒常驻的 `TodoWrite` 清单分阶段推进——前置事实或交付物未落库前绝不提前乱序并发。
- **Worker 间过程级细节共享**：除了结构化的 `fact` 节点，后续 Worker 还可通过 `search_all_worker_traces`、`list_worker_traces` 与 `get_worker_trace` 按需检索本任务其他并行/历史 Worker 的工具执行细节，站在彼此肩膀上推进而不互相污染上下文。
- **预算耗尽优雅收尾与自动接力**：单轮步数/时长即将到点或整个任务到达超时上限时，引擎自动触发**收尾结算时间窗（Settlement Wrap-up）**，引导 Worker 先把已完成交付物（`record_deliverable`）与精确断点（`record_fact`）落库；`planner` 下一轮自动识别 `exhausted`（派发接力意图从断点续跑）与 `blocked`（故障重派或切换路线）。

```mermaid
flowchart LR
  G["goal 里程碑目标"] -->|"spawns"| I1["intent 并行工作流 A"]
  G -->|"spawns"| I2["intent 并行工作流 B"]
  I1 -->|"yields"| F1["fact 实证结论 / 断点记录"]
  I2 -->|"record_deliverable"| D1["deliverable 落盘交付物 + 关联 fact (node_id)"]
  F1 -->|"derived_from"| I3["intent 下一阶段汇总工作流"]
  D1 -->|"derived_from"| I3
  I3 -->|"record_deliverable"| D2["deliverable 终稿成果 (status=verified)"]
  D2 ==>|"prove_goal(goal_id, evidence_id=node_id)"| MET["里程碑达成 (met)"]
  F1 -. "冷区自动归并" .-> DIG["digest 冷图分层摘要 (可按需 expand_digest)"]
```

#### 3. 冷图分层摘要压缩 + 崩溃安全 JSONL 会话录
- **冷图分层压缩（Cold-Graph Digest Compaction）**：随着 24 小时任务持续推进，已完结的旧意图及其支撑事实子图会自动在后台归并压缩为高信噪比的 `digest` 冷区摘要节点；规划者每轮仅读取「最新热区窗口 + 冷区摘要」，需要深究历史细节时随时调用 `expand_digest(id)` 无损展开，从根本上解决跨天运行的上下文膨胀。
- **崩溃安全 JSONL Transcript（`third_party/norma/transcript`）**：会话记录落盘前严格执行 `fsync`，具备断电 NUL 零洞识别、半截损坏尾行自动救回（tail salvage）、中间/尾部悬空工具调用配对修复（`cleanResumed`，防止恢复后触发上游 LLM `HTTP 400`）以及上下文微压缩边界保留能力。

#### 4. 不中断引擎的「人在环路（Human-in-the-Loop）」实时协同
- **主控协作官（Main Agent）实时调度**：任务全速运行期间，操作员随时可在会话页汇报查询进度、通过 `add_hint` 注入新线索、通过 `steer_work` **向正在运行的某个 Worker 实时下发方向微调指令（无需杀死重跑）**、或通过 `set_goals` 追加新里程碑直接唤醒已完成任务继续推进。
- **非阻塞 `/btw` 旁路问答（Side-Questions）**：想在不打扰主流程、不写入任务主会话的前提下向 AI 追问当前某个细节？输入 `/btw <问题>` 即可基于当前会话压缩快照（自动剥离多兆原始图片字节防爆窗）并行获得即时解答。
- **操作约束红线与工具级安全审批门禁（`allow`/`deny` + `Intercept Gate`）**：目标拆解自动提取并注入 `allow`/`deny` 约束；高风险 Shell 命令或破坏性 HTTP 请求（含 `DELETE` 方法及 `/delete`、`/remove`、`/destroy` 等敏感路径）在执行前由 `guard`/`intercept` 拦截，支持**人工弹窗审批**与**独立 Token 计量的模型兜底裁判**。

#### 5. 多供应商 LLM 故障转移池与熔断器（LLM Failover Pool & Circuit Breaker）
- **任务级配置链与在线热切换**：每个任务可绑定由多个供应商（Anthropic / OpenAI Chat / OpenAI Responses / 兼容网关）组成的故障转移配置链（`llm_profile_ids`），运行中甚至任务终态后均可在任务顶栏随时调整顺序或重置额度耗尽状态。
- **进程级健康熔断与三层流式看门狗**：内置半开探针恢复机制（`llmpool`）、跨 Worker 同供应商重试风暴闸门、以及流式首包/空闲/总时长三层看门狗；支持全量原始 LLM 请求与响应录制（`/function/llm-records`）及缓存读写 Token 精细归因。

#### 6. 原生多模态视觉 + Skills + MCP + 全渠道推送 + 冷归档
- **原生多模态视觉（Multimodal Vision）**：完整打通 Anthropic、OpenAI Chat Completions 与 OpenAI Responses 三大协议适配器的识图链路，支持对话贴图与工作区图像读取，内置图像文件头几何校验与像素/尺寸/总字节预算守卫（防解压炸弹与多轮账单失控）。
- **热插拔扩展生态**：支持读取 `skills/*/SKILL.md` 领域工作流技能、接入远程/本地 **MCP 服务**（Streamable `http`、传统 `sse` 与本地 `stdio`）以及自定义脚本/HTTP 工具。
- **6 渠道通知引擎与任务冷归档**：支持将发现结果实时或汇总推送到**钉钉、飞书、企业微信、通用 Webhook、Telegram、SMTP 邮件**（租约投递 + 拨号级防 SSRF + 凭据掩码保护）；完结任务支持一键打包冷归档与跨实例无损恢复（`/api/task-archives`）。

---

## 三、双模式架构：`artex-continue` 的标志性进化

`artex-continue` 支持在**安装部署阶段**（`install-win.ps1 -DefaultMode` / `install.sh` / `ARTEX_DEFAULT_MODE` / `config.json`）与**首次启动 `/setup` 初始化页**选定初始默认工作模式，并在侧边栏顶部内置**一键工作模式切换器（通用工作 / 安全渗透）**（实时同步更新系统 `default_task_mode`），同时支持在创建单个任务时按需指定 `mode`（`"general"` 或 `"security"`）以及在 **双模式提示词管理中心（`/system/prompts`）** 中分层治理全套提示词与场景模板。两种模式共享同一套高可靠 24h 调度内核，但在领域模型、内置角色提示词、工具链网络姿态与工作台界面上深度定制、互不干扰：

### 双模式全景对比

| 维度 | 通用工作模式 (`general`) | 安全渗透模式 (`security`) |
| :--- | :--- | :--- |
| **核心定位** | **24h 通用自主生产力平台**：软件研发、深度调研、数据分析、长周期运维与技术文档交付 | **经典自主安全研究与渗透评估系统**：100% 保留上游核心能力并深度加固向后兼容 |
| **内置专属角色** | **5 个**：`general_goals` · `general_planner` · `general_worker` · `general_mainagent` · `general_assistant` | **8 个原版角色**：`goals` · `planner` · `worker` · `mainagent` · `auto` · `pentest` · `reporter` · `retester` |
| **提示词与场景模板** | **5 套通用角色提示词 + 6 套场景模板**（研发工程 / 深度调研 / 数据分析 / 持续巡检 / 排障调试 / 技术文档） | **100% 保留改造前原始默认网安提示词 + 5 套防御审计模板**（随时版本 Diff、回滚与一键恢复原版默认） |
| **内置领域 Skills** | `deep-research` · `software-engineering` · `data-analysis` · `long-horizon-ops` | `api-recon` · `playwright-cli` · `scopesentry`（均可按 Agent 自由组合） |
| **核心成果数据模型** | **`task_deliverables` 交付物表**（7 种类型 × 4 态生命周期）+ 任务专属工作区文件 | **全局企业资产图谱（`assets`）+ 漏洞发现库（`findings`）+ 独立流量证据快照** |
| **里程碑验收机制** | `record_deliverable` 自动同步创建关联 `KindFact` 节点（`node_id`），由规划者核验真实落盘产物后调用 `prove_goal` 盖章 | 基于实证漏洞 `finding` 或确凿探测事实 `fact` 调用 `prove_goal` 验收攻击面目标 |
| **工具链与网络姿态** | **全量研发/调研工具链解锁**（含 `MultiEdit`/`Glob`/`Grep`/`WebSearch`/`WebFetch`）；**零 MITM 代理劫持**；**零 `.edu`/`.gov` 学术与公开数据源误拦** | 全部 Worker HTTP/Shell 流量默认经 **记录型 MITM 代理 + CA 证书留痕**；强制执行全局与任务级**资产黑白名单门禁**（默认拦截 `.gov`/`.edu`） |
| **反停滞观测口径** | `stall.Gate.ObserveGeneral`：追踪意图完成率（`done_pct`）与交付物/事实产出写入节奏，**绝不因 `findings=0` 误报停滞告警** | `stall.Gate.Observe`：基于单任务历史动态分位基线（`p90` / `max`）观测漏洞产出静默空档 |
| **全局侧栏专属入口** | **交付物中心**（`/function/deliverables`）+ 工作空间 | **发现**（`/function/findings`）· **流量**（`/function/traffic`）· **资产** · **资产同步** · **资产拦截** |
| **任务详情工作台** | **清爽 8 页签**：`会话` · `总览` · `规划图谱` · `交付物` · `工作区文件` · `播报板` · `审批` · `总结报告` | **完整 10 页签**：`会话` · `总览` · `探索链路` · `播报板` · `发现` · `复测` · `测试资产` · `资产覆盖图` · `拦截审批` · `报告` |
| **报告导出引擎** | `report.GeneralMarkdown`：里程碑达成核对表 + 分类交付物索引与正文 + 关键实证结论 + 执行与 Token 统计的执行摘要报告 | `report.Markdown`：按严重度分级的漏洞详情、复现证据链与绑定 HTTP 流量报文报告 |

---

### 1. 通用工作模式（`general`）深度解析

通用工作模式专为需要**跨多小时持续推进、多工作流并行协作、以可核验文件与报告为最终交付准则**的复杂工程与知识任务打造：

- **结构化交付物与证据闭环（`task_deliverables` → `KindFact` → `prove_goal`）**  
  Worker 每完成一项实质成果，调用 `record_deliverable` 写入持久化交付物表，支持 **7 种标准类型**：
  - `report`（深度调研 / 总结报告）
  - `code`（代码实现 / 重构补丁 / 自动化测试）
  - `dataset`（清洗后数据集 / 采集结构化表）
  - `analysis`（统计分析 / 基准评测 / 实验结论）
  - `document`（架构设计 / API 规范 / 运维手册）
  - `artifact`（可执行脚本 / 图表 / 构建产物）
  - `milestone`（长周期阶段性里程碑凭证）
  
  每条交付物拥有明确的生命周期状态（`draft` 草稿 → `final` 已完成 → `verified` 已核验 → `archived` 已归档）及防路径穿越校验的任务内相对路径 `artifact_path`（严格限定于 `tasks/<task_id>/` 工作区内），并在探索图谱上**原子生成关联的 `KindFact` 证据节点（`node_id`）**。总规划者必须核实文件真实存在且满足量化标准后，方可引用该 `node_id` 执行 `prove_goal` 验收里程碑。

- **5 大内置通用 Agent 协同编排 + 4 大内置专业工作流 Skills**  
  - **5 大内置 Agent**：`general_goals`（先提取 `allow`/`deny` 操作红线，再拆解可独立核验的最终里程碑）、`general_planner`（遵守「防停摆硬底线 + 并行职责边界 + `TodoWrite` 串行阶段编排」的总控架构师）、`general_worker`（拥有完整研发与检索工具链的专职执行者）、`general_mainagent`（人在环路主控协作官）、以及 `/chat` 页面开箱即用的 `general_assistant`（全能自主助手）。所有内置提示词均支持在 **「系统 → 提示词管理」（`/system/prompts`）** 与「系统 → Agent」中在线审阅、版本对比与自定义覆盖。
  - **4 大内置标准工作流 Skills**（默认自动绑定至通用 Agent）：
    1. `software-engineering`：代码库勘察 → 最小侵入式 `Edit`/`MultiEdit` 实现 → 真实编译/静态检查/单测 `exit code 0` 门禁 → 变更汇总与 `code` 交付物登记。
    2. `deep-research`：调研问题矩阵 → 多源一手文献/官方文档/源码抓取落盘 → 时效标注与冲突交叉核验 → 带完整出处的执行摘要级 `report` 交付。
    3. `data-analysis`：原始数据只读体检 → 带行数/唯一性/守恒断言的确定性清洗脚本（产出 `dataset`）→ 样本量与分位数交叉统计及可视化图表 → 可复现 `analysis` 报告交付。
    4. `long-horizon-ops`：原子替换的 `state/checkpoint.json` 检查点与幂等批处理 → 瞬态抖动退避 vs 永久阻塞止损分级 → 边跑边沉淀阶段性 `milestone` → 超时前无损交接。

- **纯净研发网络环境、场景预设与专属交付中心**  
  通用工作模式下，新建任务内置 **4 类场景预设（`软件研发` / `深度调研` / `数据分析` / `24h 持续监测`）** 与 **时长快捷档位（`不限时` / `4h` / `12h` / `24h`）**，仪表盘自动切换为通用生产力视图（活跃自主任务、已达成里程碑、累计交付物、待审批项与 LLM 健康池）。Worker 完整装备 `Read` / `Write` / `Edit` / `MultiEdit` / `LS` / `Glob` / `Grep` / `Bash` / `WebFetch` / `WebSearch` / `Skill` / `TodoWrite`、MCP 工具与多模态识图能力；**不挂载安全模式的 MITM 录包代理**（避免干扰 `git`、`npm`、`pip`、`go mod` 或自定义 TLS 校验），**不触发安全资产门禁对 `.edu` / `.gov` 域名的默认拦截**（无障碍抓取高校学术论文与政府开放数据门户）。所有跨任务成果可在全局 **「交付物」中心（`/function/deliverables`）** 按类型、状态与关键词一站式检索、预览 Markdown 正文或一键跳转至任务 **「工作区文件」** 页签在线查看、编辑与下载。

---

### 2. 安全渗透模式（`security`）100% 完整保留

对于安全架构研究与隔离靶场验证场景，只需切回 **「安全渗透」** 模式（所有未显式声明 `mode` 的历史任务与 API 请求均默认归一为 `security`，零迁移成本）：

- **双图锚定架构**：全局共享的企业资产图谱（`root_domain` → `subdomain` / `ip` → `service` → `endpoint` / `app`）与单任务独立的探索图谱通过 `exploration_anchors` 双向关联，驱动力导向**资产测试覆盖图**（范围内资产与已测高亮、折叠展开）。
- **全程留痕与不可篡改流量证据**：记录型 MITM 代理自动录制 HTTP 交互并支持全文索引、状态码分桶与响应长度筛选；确认漏洞时将关联请求/响应报文固化至独立证据库，清空日常流量也不会破坏漏洞证据。
- **一键独立漏洞复测（`retester`）与生态联动**：无需重启原扫描任务，在漏洞列表或详情页即可拉起独立 `retester` 会话核验修复状态（「仍可复现 / 已修复 / 无法确认」）；完整保留 [ScopeSentry](https://github.com/Autumn-27/ScopeSentry) 资产一键导入以及全局/任务级资产黑白名单门禁。

---

### 3. 双模式提示词管理中心（`/system/prompts`）

为解决多智能体系统提示词散落代码黑盒、二次定制难以追踪与原版安全基线易被覆盖的痛点，`artex-continue` 在 **「系统 → 提示词管理」（`/system/prompts`）** 提供了面向双模式的一站式提示词治理工作台：

- **双模式分层纳管与 100% 原版网安提示词无损保留**
  - **通用工作模式（`general`）**：集中管理 **5 个内置通用角色**（编排核心 `general_goals` / `general_planner` / `general_worker` / `general_mainagent` + 对话助手 `general_assistant`）与 **6 套通用场景模板**（端到端软件研发与测试交付、深度技术与竞品调研报告、可复现数据分析与建模、24h 持续巡检与变更跟踪、复杂 Bug 根因排障与回归防护、高质量技术方案与接口文档）。
  - **安全渗透模式（`security`）**：集中管理 **8 个原版安全角色**（编排核心 `goals` / `planner` / `worker` / `mainagent`、对话与自动化 `auto` / `pentest` / `reporter` / `retester`）与 **5 套防御审计与授权评估模板**（授权 Web 应用安全评估、API 权限与业务逻辑审计、源码白盒安全审计、授权暴露面与资产梳理、安全修复复测与闭环验证）。**100% 原样保留双模式改造前的全部原始默认网安提示词**，所有内置默认种子只读固化在二进制内，支持随时与当前草稿或任意历史版本对比、按版本号无损回滚，以及**一键恢复原版默认**（自动生成新版本记录，历史定制零丢失）；用户新建的自定义共享角色（`shared`）在两种模式视图下均可协同管理。
- **角色系统提示词深度编辑器（光标插入变量 + 实时预览与只读代码尾段 + 任意双版本 Diff）**
  - **光标级变量胶囊（Cursor-Insert Variable Chips）**：自动聚合当前角色专属模板变量与全局变量，点击胶囊即在编辑器光标处精准插入 `{{.VarName}}` 占位符，保存前经服务端 Go `text/template` 语法与变量白名单强校验。
  - **实时渲染预览 + 只读代码固定尾段（Read-Only Code-Owned Tail）**：支持填入自定义样例变量值实时预览渲染结果，并独立高亮展示运行时由代码硬编码追加的**只读固定尾段**（如任务/子任务目录落盘规约、图片与附件感知规约、开启流量录制时的流量工具段），让「数据库可编辑正文 + 运行时代码固定注入段 = 最终完整 System Prompt」一目了然。
  - **任意两版本 Unified / Side-by-Side Diff 与一键回滚**：可在「当前未保存草稿」「原版/内置默认」与任意历史版本之间自由组合左右基准，一键切换**统一视图（Unified）**或**左右分栏（Side-by-Side）**逐行对比差异，并支持一键回滚至任意历史版本（`POST /api/agents/{key}/prompt/rollback`）。
- **收尾结算与安全裁判提示词专页（Wrap-Up & Guardrail LLM Judge）**
  - 统一编辑各角色的**单轮步数/时长耗尽收尾提示词（Per-Run Wrap-Up）**与最大收尾轮数；对 `worker` / `planner` / `general_worker` / `general_planner` 开放**任务级总超时收尾提示词（Task-Timeout Wrap-Up）**及轮数配置；同时集中纳管拦截门禁的**安全兜底裁判模型提示词（LLM Judge）**，全部支持与内置默认词弹窗 Diff 及一键重置恢复默认（`POST /api/prompts/judge/reset`）。
- **双模式场景提示词模板库与 JSON 提示词包导入/导出（`dry_run` 预检）**
  - **场景提示词模板库（Scenario Prompt Library）**：支持按模式、分类、标签与全文关键词过滤，支持新建、编辑、一键克隆复制（`duplicate`）及内置模板恢复默认（`reset`，内置模板受防误删保护）；每张模板卡片支持一键 **「应用到新任务」**（自动携带对应工作模式、任务描述与推荐验收目标 `goal_hint` 拉起新建任务弹窗）或 **「应用到对话」**（跳转 `/chat` 自动匹配当前模式推荐助手并预填提示词）。
  - **JSON 提示词包导出与预检导入（Prompt Pack Export / Import）**：支持按 `general`、`security` 或 `all` 一键导出标准 JSON 提示词包（`schema_version: 1`，涵盖角色系统提示词、收尾配置、安全裁判词与场景模板）；导入支持文件上传或粘贴 JSON，内置 **`dry_run` 零写入变更预检表**（逐项提示将新建 / 将更新 / 将跳过 / 无变更 / 校验错误）与 `skip` / `overwrite` / `rename` 三种冲突策略。

---

## 四、工程加固与质量里程碑：56 批次演进与全量三层审计

相比已归档的 `v0.3.15` 上游基线，`artex-continue` 经历了 **56 个完整批次的持续架构演进与工程排雷**，涵盖初始基线致命漏洞清零、`T1–T6` 六大类性能治理、原生多模态视觉与像素炸弹防御、24h 崩溃自愈与数据库停机溢出重放、第 54 批（`R400` / `F402+`）覆盖全仓 **`550 / 550` 生产源码文件（100.0%）** 的三层深度代码审计与 **108 项确认缺陷闭环修复**、第 55 批（`F403`）双模式架构与 `v0.4.0` 跨平台开源发行加固，以及第 56 批（`F404`）双模式提示词管理中心与安装/初始化默认模式选择（版本演进摘要同步见 [`CHANGELOG.md`](CHANGELOG.md)）。

### 1. 里程碑演进与全量三层审计总览

#### 演进阶段里程碑（`v0.3.15` 基线 → `v0.4.0+` 双模式持续演进）

| 演进阶段 | 覆盖范围 | 核心交付与质量里程碑 | 独立核验结果 |
| :--- | :--- | :--- | :--- |
| **基线审计与首波重构** | Batch 1 – Batch 10 | 消除初始基线 **8 项 Critical 致命漏洞** + **T1–T6 性能专项** + 内嵌 `third_party/norma` 多模态识图地基 + 启动期 PostgreSQL AEL 持锁清零（`21 → 0`）+ 并发双进程启动锁根治 + 双层 IDNA 与拨号级 SSRF 防护 | `go build` / `go vet` / `tsc --noEmit` / `norma` 独立模块编译与测试全绿 |
| **多模态闸门与上游熔断治理** | Batch 11 – Batch 20 | 收敛**四道单图闸门 + 多图总量预算闸门**（`5 MiB / 64 MP / 16384 px / 20 张 / 16 MiB / 256 MP`）、修复 `400/403/429` 三层错误语义分裂与无限重放、`NodesLite` 投影瘦身、并行压缩与巨块切分、全仓 goroutine panic 屏障 | `39/39` 后台 goroutine 覆盖 panic 屏障；巨块压缩队列首次可排空 |
| **24h 极速排雷与停机韧性** | Batch 21 – Batch 30 | **三层正交 LLM 流式看门狗**消除 `706.6s` 黑洞（且不误杀 `260s+` 健康长推理）、`Glob`/`Grep` 有界遍历防规划器 `31 分钟` 卡死、PowerShell 高危通配删除与核心目录防误删守卫、PostgreSQL 意外停机放大链根治（`dbGate` + 原子 `db/spool` + `/api/ready`） | 真实停机窗口 `spool dropped = 0`、`checkpoint DROPPED = 0`，重试日志风暴折叠收敛 |
| **视觉闭环、压缩自愈与会话防丢** | Batch 31 – Batch 53 | 多模态视觉生产 HTTP 端到端闭环验证 + 24h 能力自愈 + 静默丢图清零、内容安全审核 `400` 合取判据防压缩永久卡死、压缩单调触发自清除退避、`transcript` 坏行容错 + 落盘 `fsync` + 双向悬空工具调用清理 + 尾段救回 | 损坏 JSONL 会话历史丢失率 **`55% → 0.03%`**；`cleanResumed` 保护压缩边界标记防历史重发 |
| **R400 全量三层代码审计与闭环修复** | Batch 54（`F402+`） | 无外部 LLM 依赖的本地确定性三层（单文件 / 跨模块 / 系统交互）深度审计，覆盖全仓 **`550 / 550` 生产源码文件（100.0%）**；`307` 条原始发现中 `124` 项高优先级条目经两轮独立逐行交叉复核：**`108` 项确认修复、`16` 项透明降级/延后、`0` 误报**（并顺带修复 `8` 项伴随缺陷） | 新增 **`24` 份 `f402_*_test.go`** 回归套件；`19/19` 根 Go 包 + `22/22` 非 NOA `norma` 包 + Web `tsc`/单测全绿 |
| **双模式平台与 `v0.4.0` 发行加固** | Batch 55（`F403`）+ 发行加固 | `security` 安全模式 **100% 零回归** + 全栈 `general` 通用工作模式（`task_deliverables`、5 个内置通用 Agent、4 个领域 Skills、8 页签工作台）；修复 Windows CRLF 正则、`vision-e2e.yml` CI 语法、`build.sh` 打包与新鲜度闸门 + Windows 原生免 Docker 套件 | `32/32` 静态页面导出 + 5 平台 `CGO_ENABLED=0 -tags embedui` 发行包 + `SHA256SUMS` + GHCR 镜像 Actions 全绿 |
| **双模式提示词管理与默认模式选择** | Batch 56（`F404`） | 全新 `/system/prompts` 双模式提示词管理中心（5 通用 + 8 原版安全角色、100% 原版网安默认词保护与回滚/恢复、只读代码尾段透明预览、双版本 Diff、收尾与裁判词专页、11 套内置场景模板库、JSON 提示词包导出与 `dry_run` 导入）+ 全安装链路与首次 `/setup` 默认模式选择 | `19/19` 根 Go 包（含 `TestF404*` / `TestF132*` 24 触发器）+ `33/33` 静态页面导出 + 单二进制 `embedui` 冒烟 + PS 5.1 AST / `bash -n` 全绿 |

#### R400（Batch 54）全仓三层代码审计覆盖率与独立交叉核验矩阵

| 审计域 | 生产源码文件数 | 实际审查覆盖率 | 原始发现 (`C/H/M/L`) | 交叉复核项数 | 确认并闭环修复 (`CONFIRMED`) | 透明降级 / 延后 | 核验误报 (`FP`) |
| :--- | ---: | :---: | :--- | ---: | :--- | :--- | :---: |
| **后端 Server / API / DB / 配置 / 服务与运维** (`server` / `db` / `cmd` / `config` / `mcphttp` / `notify` / `evidence` / `traffic` / `selfupdate` / Docker) | `195` | **`100.0%`** (`195/195`) | `127` (`11C / 44H / 51M / 21L`) | `56` | **`52 项`**（`11 Critical / 40 High / 1 Tracked Medium`） | `4 项`（`B-44` / `B-52` / `B-53` / `B-55`） | **`0`** |
| **Agent 核心、辅助子系统与内嵌 `norma` 运行时** (`agent` / `llmpool` / `llmrec` / `sidequestion` / `stall` / `panicsafe` / `guard` / `third_party/norma`) | `162` | **`100.0%`** (`162/162`) | `87` (`4C / 30H / 33M / 20L`) | `34` | **`25 项`**（`2 Critical / 23 High`） | `9 项`（`NN-01` ~ `NN-09` 实验性 NOA） | **`0`** |
| **Next.js 16 / React 19 前端应用** (`web/src/**`) | `193` | **`100.0%`** (`193/193`) | `93` (`1C / 33H / 41M / 18L`) | `34` | **`31 项`**（`1 Critical / 30 High`，含全部 10 项早期回归） | `3 项`（`W-05` / `W-17` / `W-26`） | **`0`** |
| **全仓总计** | **`550`** | **`100.0%` (`550/550`)** | **`307`** (`16C / 107H / 125M / 59L`) | **`124`** | **`108 项`**（`14 Critical / 93 High / 1 Tracked Medium`） | **`16 项`**（其中 `5` 项亦已顺带闭合） | **`0` (`0%`)** |

---

### 2. 六维工程加固全景矩阵

| 加固维度 | 核心风险面 | 代表性工程解决方案 | 关键可核验指标 |
| :--- | :--- | :--- | :--- |
| **1. 纵深安全与边界隔离** | 已存 API Key 借自定义代理/协议降级/重定向外泄；IPv6/IDNA/畸形 URL 绕过 SSRF 与资产门禁；路径穿越与 PowerShell 弯引号注入；Docker `/app/jwt.key` 被挂载为空目录致 `EISDIR` 崩溃 | `checkProfileBaseURLHost` 同协议同主机校验 + 已存密钥禁覆写代理；`safedial` 剥离方括号/Zone ID 与嵌入 IPv4 拦截；`AssetGate` 双层 IDNA + 反斜杠/畸形输入 Fail-Closed；`wsRealPath` 逐级防符号链接/Junction；`ARTEX_KEY_DIR=/app/keys` 卷物理隔离；全站 JSON 请求体上限 + `/api/auth/*` 精确路由白名单 | 初始 `8/8` Critical + R400 全部安全类 C/H 清零；配置与日志脱敏回归 **`42 + 33`** 条场景全绿 |
| **2. 24h 韧性与崩溃自愈** | `706.6s` LLM 连接黑洞；PG 停机触发 `7,619 行/小时` 重试风暴与快照丢弃；双实例抢跑破坏运行态；JSONL 断电撕裂写导致主 Agent 失忆 | 三层流式看门狗（首字 `180s` / 空闲 `120s` / 可选总墙钟）；`dbGate` + 原子 `db/spool` 先重放后唤醒；`net.Listen` 先预绑定再恢复 DB + 退出码 `74`/`75`；`transcript` 强制 `fsync` + 坏行容错跳过 + 双向 `cleanResumed` + 尾段救回 | 会话损坏历史丢失率 **`55% → 0.03%`**；真实停机 `spool dropped = 0`；**`39/39`** 后台 goroutine panic 屏障 |
| **3. 性能与高并发治理** | 启动期 DDL 无条件持 `AccessExclusiveLock` 阻塞；高频全表扫描与 N+1；全局锁内同步做重 I/O 与全文哈希；热路径缓存穿透与正则开销；`18` 个 per-task map 泄漏 | `db/schema.sql` 全量目录守卫与 `pg_try_advisory_lock` 非阻塞轮询；单事务批量资产 Upsert、sargable 改写、元组水位游标、锁外化分片 I/O、脱敏廉价字节前置门控、`NodesLite` 投影瘦身 | 启动期 AEL 关系数 **`21 → 0`**；批量资产 **`115×–575×`**；脱敏门控 **`18.9×–59.5×`**；`intercept.Match` **`20 → 1 alloc/op`**；`MetGoalsSince` **`109×`** |
| **4. 原生多模态视觉** | 上游 `norma` 无图像块支持；高压缩比像素解压炸弹（`0.87 MiB` PNG 解码需 `3.4 GiB`）；工具调用后 Turn 2+ 静默丢图；OpenAI 并行工具消息被插图拆断报 `HTTP 400` | 自建中性 `BlockImage` 贯通 Anthropic / OpenAI Chat / OpenAI Responses 三适配器；四道单图 + 多图总量预算闸门（`5 MiB / 64 MP / 16384 px / 20 张 / 16 MiB / 256 MP`）；回扫最近含附件路径的 `RoleUser` 挂载图片；并行 `tool` 响应连续输出后再附合成图消息；24h 视觉能力自愈 | `40 MiB` 超大图峰值内存分配 **`40.02 MiB → 0.05 MiB`**；三适配器序列化与真实 HTTP 视觉端到端闭环验收通过 |
| **5. 前端竞态与状态清零** | 资产翻页依赖死锁回第 1 页；改密输错 `401` 误踢下线；SSE 断线误探免鉴权 `/api/health`；`A→B→A` 快速切任务串台覆写；UTF-8/UTF-16 偏移错位清空非 ASCII 报文 | 闭环修复 R400 确认的 **31 项**前端高危/致命缺陷（含全部 10 项早期加固回归）；单调请求序号 `ref` + `taskIDRef` 守卫 + 可见性感知轮询 + 字体按需 `preload` + 逐段 `encodeURIComponent` | `tsc --noEmit` 0 错误、`biome` 0 错误、`7/7` 前端单测通过、`33/33` 静态页面构建通过 |
| **6. CI 与跨平台原生打包** | Linux/macOS 缺构建标签编译失败；Windows CRLF 行尾致正则单测假红；GitHub Actions job 级 `runner.temp` 解析失败；陈旧前端产物混入 `go:embed` 单二进制 | 补齐 `//go:build windows`、正则 `\r?$` 兼容、`vision-e2e.yml` 改用 `$RUNNER_TEMP`、`build.sh` 前端新鲜度闸门 + `copy_mismatch` 防呆与 5 平台打包（含 Windows 原生免 Docker 脚本套件与 `LICENSE`/`NOTICE`） | `19/19` 根 Go 包 + `22/22` 非 NOA `norma` 包 + 5 平台 Release zip + `SHA256SUMS` + 多架构 GHCR 镜像全绿 |

> **实测数据诚实声明**：本节仅披露经独立环境可复现验证的区间与结构性指标（如批量资产写入 `115×–575×` 区间、脱敏前置门控同运行内 `18.9×–59.5×` 区间、受损会话录历史丢失率 `55% → 0.03%`、R400 审计 `550/550` 生产文件覆盖与 `108` 项确认修复、`0%` 误报率），严格剔除一切受测试夹具伪影影响或不可复现的历史单点倍率。

---

### 3. 全量历史缺陷与修复档案（点击展开完整明细）

为保持项目主页清爽易读，同时提供**零省略、可逐条溯源到源码文件**的工程透明度，以下 7 个折叠档案完整收录了自 `v0.3.15` 基线以来的**全部 56 个演进批次**、**初始 8 项致命漏洞与 T1–T6 性能治理**、**R400 三层代码审计确认的全部 108 项高危/严重缺陷（及 8 项伴随修复与 24 份回归测试套件）**，以及 **16 项降级/延后项的透明披露与十大防回归工程铁律**：

<details><summary>📜 展开查看：56 批次完整演进与修复编年史（Batch 1 – Batch 56）</summary>

> 完整覆盖自上游 `v0.3.15` 归档基线以来的 **全部 56 个工程批次**（无任何批次跳号或省略），包含 Batch 55 双模式四切片交付、`v0.4.0` 发行前最终加固以及 Batch 56 双模式提示词管理中心与默认模式选择明细。

#### 1.1 Batch 1 – Batch 56 逐批演进与修复总表

| 批次 | 涉及模块 / 领域 | 核心问题与根因 | 具体修复与验证 |
| :--- | :--- | :--- | :--- |
| **Batch 1** | 全栈基础加固 + `third_party/norma` + 多模态地基 | 上游 `v0.3.15` 存在初始基线 **8 项 Critical** 致命漏洞、T1–T6 六大类性能退化，且上游 `norma` 引擎完全缺失图像块与多模态视觉发送能力 | 落地全部 8 项 Critical 与 T1–T6 头部性能优化；内嵌 `third_party/norma` 并实现 `BlockImage` 及 Anthropic / OpenAI Chat / Responses 三协议适配、图片上传与完整性校验、Token 成本计费、PowerShell `psQuote`、单遍 `renderTemplate`、`utf8Clean` 清洗与 `FOR NO KEY UPDATE` 死锁治理；全栈四项编译全绿 |
| **Batch 2** | DB 启动层 / `server` / `norma` / 构建 | 启动期 `db/schema.sql` 56 条 `ALTER` + 44 条 `TRIGGER` + 10 条 `CONSTRAINT` + 3 条 `SET DEFAULT` 无条件持 AEL 独占锁阻塞；上下文压缩丢图；4 处无界 `io.ReadAll`；`GetAgentByKey` 无缓存；HTTP 500 回显数据库驱动原文；Turbopack 字体路径与跨平台静态构建受阻 | 全部 DDL 改用 `DO $$` 系统目录守卫，启动期持有 AEL 的关系数 **`21 → 0`**；修复压缩保留 image block、新增 `writeStoreErr` 白名单与 `GetAgentByKey` 缓存、`55P03` 锁超时独立退避、`llm/limits.go` 响应体上限、跨平台 `build-static.mjs` 与 18 处缺陷回归测试 |
| **Batch 3** | `notify` / `db` / `third_party/norma` / `server` / 部署 | IPv4-compatible IPv6（`::7f00:1`/`::a9fe:a9fe`）绕过通知 SSRF；PNG 尾随 XMP / iPhone MPO JPEG 被误拒；`COALESCE(task_id,'')` 致索引失效；资产门禁缺回环/云元数据默认规则；`Read` 先整读 40 MiB 图片再判上限；`DELETE /api/mcp/{id}` 非法 ID 返回幻影 200；`norma/tool` 11 处缺陷 | 补齐 `embeddedIPv4`（`::/96`、NAT64、6to4）拦截；PNG/JPEG 完整性改为载荷搜索 `IEND`（含 CRC）与 `EOI`；修复 11 处 `COALESCE` 列包裹；新增 v2 内置资产拦截规则（回环/元数据/组播）；`Read` 增加 512B 前置嗅探闸门（40 MiB 大图峰值分配 **`40.02 → 0.05 MiB`**）；落地 `norma` `schema.go` `[]string`、`taskstop`、`task_windows`、`monitor` `tc.Env` 等 27 项修复 |
| **Batch 4** | 启动并发层 / `db` / `cmd/artex` / `web` | 并发双进程启动因阻塞 `pg_advisory_lock` 撞 `lock_timeout=15s`（`55P03`）致 1/2 失败；自定义 `search_path` 下迁移异常；前端 `preferences-storage.ts` 缺存储异常防护 | `withSchemaMigrationLock` 改为 `pg_try_advisory_lock` 非阻塞轮询（`250ms` 间隔、4min 预算），超时归类为瞬时错误 `ErrSchemaMigrationTimeout`，双进程并发启动 `1/2 → 2/2`；修复 `search_path` 与首批前端存储异常防护 |
| **Batch 5** | `notify` / `cmd/artex` / `server` / 守护端口 | 同主机 `HTTPS → HTTP` 重定向降级明文外发凭据；Windows 下 `syscall.ENOSPC`/`EROFS` 实为 CRT 虚构值致磁盘满/只读卷无限重启；`meteredTool` 包装丢失 `AcceptsRawInput` 豁免；特定动态保留端口区间出现“通配能绑、回环不可达”陷阱 | `notify/http.go` `CheckRedirect` 拦截同主机协议降级；新增 `startup_fs_errno_windows.go` 并入 Win32 错误码 `112/39/19`；修复 `meteredTool` 透传 `AcceptsRawInput`；Linux/macOS `start.sh` 默认端口收敛至 **`:9399` / 代理 `127.0.0.1:9499`** 并以“通配 + 回环双可绑”作可用判据 |
| **Batch 6** | `third_party/norma/tool` & `noa` | `Edit` 空 `old_string` 会把文件内容炸成碎片；`TodoWrite` 的 `status` 无枚举校验致宿主回退 `pending` 重复派发已完成工作；`noa/pipeline.go` nil run panic；另有 2 项无红证试验改动需清理 | `files.go` 拒绝空 `old_string`；`todo.go` 强制校验合法状态枚举；补齐 `noa/pipeline.go` nil 判空防护；坚持实证原则主动回退 2 项未获红证的试验改动 |
| **Batch 7** | `norma/harness` / `agent` / 跨平台测试标签 | 收尾结算阶段将 `l.toolCtx` 换回无 deadline 父 ctx，工具挂住致整轮永不返回；系统提示词未告知模型附件含图；3 个 `diskguard` 测试缺 `//go:build windows` 导致 Linux/macOS `go vet`/`go test` 失败 | 收尾阶段绑定专属 wrap-up 墙钟宽限（默认 90s，由 `l.ctx` 派生保留硬取消）；提示词与附件清单对齐 `【图片附件】` 标注；3 个 Windows 专属测试补齐 `//go:build windows`，Linux/macOS/Windows 全平台 `go vet` 归零 |
| **Batch 8** | `server` / `norma/harness` / `norma/mcp` / `norma/llm` | `plannerLoop`/`workerLoop` 自建 goroutine 无 `recover`，单任务 panic 直接杀进程；MCP 工具返回的图片块被静默丢弃；`imageTokenCost` 上界估算不保守；`llm/sse.go` 纯 `\r` 断行与 64 MiB 无界缓冲；`llm/retry.go` 代理配置失败 fail-open 直连；`agent/goals.go` 丢弃 `captureRun` 错误 | `runTaskRoutine`、`execOne`、`Query` 迭代器全面建立 panic 恢复屏障，将爆炸半径收敛到单任务；新增 `norma/mcp/content.go` 解码保留 MCP 图片；统一 `ImageVisualTokenUpperBound()`；`sse.go` 逐字节兼容 `\r` 与缓冲上限；代理解析失败改 Fail-Closed；补齐 `planner`/`worker` 图片附件说明 |
| **Batch 9** | `agent` / `db` / `server` / `norma/tool` / 构建守卫 | `side_question` 复合父键冲突引发 `SQLSTATE 23514` 永久重试风暴（4.4 万+日志）；`Bash` 缺 `cmd.WaitDelay` 单次可挂 `1,242s`；资产门禁 5 类绕过（尾点 `localhost.` 等）+ 客户端层 IDNA 绕过 + 缺 `IsUnspecified`；`Open()` 无条件静默建库；Engine 18 个 per-task map 泄漏；panic 后任务永久卡 `running` | 新增 `RowParent()` 唯一父键规则 + 5 次重试封顶；全仓补齐 `cmd.WaitDelay`；修复 5 类门禁绕过、UTS#46 客户端 IDNA 与 `IsUnspecified` 守卫；`database.auto_create` 默认关闭 Fail-Closed；根治 18 个 per-task map 泄漏；修复 `SetTaskStatusGuarded` 与 2 处无 `recover` goroutine；落地 `build.sh` 前端新鲜度闸门与停机开关 `data\.stop` |
| **Batch 10** | `db/asset_gate.go` / 安全边界 | UTS#46 过渡型偏差字符（`U+200C` ZWNJ / `U+200D` ZWJ，如 `local\u200dhost`）被客户端 `idna.Lookup` 拒掉后，本地解析器仍丢弃偏差字符解析到 `127.0.0.1` | 拆分 `gateIDNAASCII`（客户端非过渡层）与 `gateResolverIDNAASCII`（解析器过渡层），以两者并集 `gateHostFormCandidates` 接入全部域名/URL 门禁入口，堵死双层 IDNA 差异绕过 |
| **Batch 11** | 多模态端到端与门禁对抗测试网 | 缺乏“上传 API → 落盘 → 附件清单 → `Read` → 上游请求体”逐字节闭环证据与资产门禁对抗自动化套件 | 补齐并跑绿 `server/zz_r132_probe_test.go`（PNG/JPEG 上传至上游请求体 SHA-256 逐字节一致、不支持格式明确降级、纯文本模型提示）与门禁对抗探针及运维启停验证 |
| **Batch 12** | `third_party/norma/tool` & `llm` / `db` | BMP/TIFF/HEIC/AVIF/ICO 被 `isBinary` 静默吞成 `[binary file not shown]`；单请求多图总量无闸门（16 图达 `106.7 MiB`）；缺图片几何尺寸报告；`idx_llm_usage_task` 为严格前缀冗余索引 | 新增 `image_format.go` 手写魔数识别（排在 `isBinary` 之前），统一 `Read` 与清单四要素明确提示转 PNG/JPEG；新增 `imagebudget.go` 多图总量闸门接入三适配器；新增 `image_geometry.go`；清理冗余前缀索引 |
| **Batch 13** | `norma/llm` & `tool` / `db/schema.sql` / 运维脚本 | 单图/总量闸门脱节导致 20 张 `8000×8000` 平色 PNG 绕过字节闸需 **`4.77 GiB`** 解码内存；读不出头时几何闸门放行；BMP/ICO 魔数误判；`DROP INDEX` 护栏只认名称可能误删他表同名索引；PowerShell 脚本路径匹配与子进程识别不完备 | 新增 **`MaxRequestImagePixels = 256 MP`** 总像素闸门并统一多道闸门语义与无误导文案；几何头不可读改 Fail-Closed；加固 BMP/ICO 校验；`DROP INDEX` 护栏升级校验表 OID + 非唯一 + 非部分 + `format('%I.%I')`；规范脚本路径比对与子树反推 |
| **Batch 14** | `agent/compaction.go` / `norma/harness` & `llm` | 压缩路径硬编码 `Thinking:"disabled"` 触发自适应思考模型永久 400 死循环（连续刷屏 321 次）；资产写回在中断瞬间丢失计数（假阴性）；JPEG `APP15` 扩展段可将 SOF 推出 256 KiB 探针窗绕过像素闸门 | 新增 `llm/permanent.go` 识别永久 400 并停止重放，移除硬编码覆盖；新增 `interruptGrace = 100ms` 共享宽限救回正在落库的资产写回；`jpegHeadPixels` 改为完整遍历 SOF 段链封堵绕过 |
| **Batch 15** | `norma/llm` / `agent` / `server` / `norma/safedial` | `openai_responses.go` 只读顶层 `error` 丢失 `response.failed` 内嵌真实错误原因退化为裸 `"stream error"`，叠加配额耗尽被误判为限流，致失效凭据被无限重放；`insert_assets` 非 HTTP 服务硬拒空端口且失败仍返 `is_error=false`；排队工具在已取消 ctx 上仍启动；5 条出站路径缺 `safedial` 守卫 | 解析嵌套 `orError{code,message,type}`；建立配额耗尽分类与故障转移；`insert_assets` 允许未知端口存 `NULL`（配合 `COALESCE(port,0)` 唯一键）并在失败时返回 `IsError=true`；修复 `OmitThinking` 真正丢弃字段；5 条出站路径接入 `safedial` 守卫 |
| **Batch 16** | `norma/llm` / `server/task_llm.go` / `llmpool` | `HTTP 403` 在 `permanent.go`、`isRetryableStreamError` 与 `llmpool.isHardFailure` 三处存在相互冲突的语义分裂，导致单点修改失效或首次即熔断 | 统一三处 `ClassifyForbidden`（`Transient` / `Permanent` / `Unknown`）状态码与正文语义；隔离守卫键并校准配额词表 |
| **Batch 17** | `agent/compaction.go` / `norma/llm` / `db` | 后台压缩 5 分钟预算耗尽顺延被误读为成功；模型拒绝 thinking 未记忆导致反复撞错；`gateway_concurrency_limit` 缺退避分类；`ClassifyForbidden` 被嵌套状态码误导；通过隔离库实测证伪两项无收益索引改动 | 收口 `compaction` `maxDur` 默认 5 分钟上限与可见日志；新增 `noThinking` 记忆与并发限流退避；`ClassifyForbidden` 改为锚定首个 `status (\d{3})`；拒绝低收益盲目加索引 |
| **Batch 18** | `agent/compaction.go` / `db` / `norma/safedial` / `llmpool` | `loadColdGraph` 拉取全量 `exploration_nodes`（含平均 `2,501 B` TOAST payload）耗费 85% 解压时间；`safedial` 出站守卫在 LLM 主路径未接线且曾绕过配额感知；`concurrencyLimitBackoff` 位移溢出可触发负值/panic | 新增 `NodesLite`（只取 `id+kind+state` 仅 `24 B/行`，查询层实测约 **`20.9×`** 提速），压缩组装阶段再按成员批量拉取摘要；补齐 LLM 出站 `safedial` 守卫并保护配额感知；修复退避位移溢出与 `ILIKE` 门控 |
| **Batch 19** | `agent/compaction.go` / `llmpool` / `norma/llm` / `server` | 压缩并行引入 3 项高危缺陷（子 goroutine 无 `recover` 杀进程、Phase 3 因外层 ctx 过期丢弃已完成压缩块、`maxDur` 语义不对称）；poison 记录缺自动恢复快路径；状态码判定散落 5 处不统一 | 并行压缩拆分 prepare / compress（并发 3，单块 120s）/ commit 三段，建立严格 LIFO `wg → sem → recover` 屏障；Phase 3 独立 `commitBudget = 30s` 保住已完成块；poison 引入 1h TTL + `attemptStart` 时间界成功清除；统一 5 处 `llm.HTTPStatus()` 与移位前 clamp |
| **Batch 20** | `agent/compaction.go` / `agent/coldgraph.go` / `panicsafe` / `server` | 单个 `838`/`784` 成员巨块连续 4 轮打爆单块超时致压缩彻底卡死；全仓仍有裸 goroutine 缺 panic 屏障；单配置链尾耗尽无法借用自愈；以及 `ARTEX_COMPACTION_MAX_BLOCK_MEMBERS` 消费端接线补丁 | 新增巨块成员数切分上限（`ARTEX_COMPACTION_MAX_BLOCK_MEMBERS`，默认 32，压缩队列首次可排空）；建立全仓 **`39/39` goroutine panic 屏障**；落地单成员链 `len==1 && cursor==NULL` 只读借用自愈；修正 `commitBudget` 与 poison 重试上限 |
| **Batch 21** | `third_party/norma/llm` / `agent` / `panicsafe` / `server` | worker/planner 主路径无流式超时，21 次建连 × 30s + 退避形成 **`706.6s` 黑洞**；巨块切分尾块退化为 1 节点；panic 屏障正则防回归测试漏检真实形态；任务链 `quota_exhausted` 永不自动回位；压缩请求硬编码 `MaxTokens: 1500` 致思考模型空正文无限重试 | 落地 **F222 + F227 三层流式看门狗**（首字 `180s` / 空闲 `120s` per-token 原子计时 / 可选总墙钟），实测放行 `259.8s / 17,536 tokens` 健康长推理；实现尾块 `K` 合并与 `shell_session` `defer Unlock`；panic 守卫测试升级为 **Go AST 检查**；新增 `quota_exhausted` 1h TTL 启动即扫自愈；抬升压缩输出预算根治 1500 截断 |
| **Batch 22** | `third_party/norma/tool` / `agent` / `norma/llm` | `runGlob` 丢弃 `ctx` 且无深度/文件数上限，导致 `planner` 阻塞卡死 **`31 分钟`**；压缩截断检测假阳性返回半残正文；冷图大连通分量切片跨轮签名漂移；缺少多模态 E2E 门控测试 | `runGlob` 接入 `ctx` + `filepath.SkipAll` + 深度 `20` / 文件 `10,000` 有界守卫；截断检测改信非空 `stop_reason` 且返回错误而非残缺正文；`server/engine.go` 实现启动即尝试压缩与 `round done` 汇总；`coldgraph` 确定性标签传播社区切分；新增 `ARTEX_VISION_E2E=1` 端到端测试套件 |
| **Batch 23** | `agent` / `stall` / `third_party/norma/tool` | Worker 超时收尾提示词顺序靠后致 90s 内来不及写回关键成果；并行压缩 `sem <-` 后未复检 `ctx.Err()` 造成每轮 TOCTOU 白烧；截断抑制无跨轮熔断；`runGrep` 与 `ripgrep` 缺 `ctx` 与 `maxFiles` 双守卫 | 收尾核心写回指令提到第 (1) 项并新增 `stall/` 纯观测反停滞门禁；`sem <-` 后复检 `ctx.Err()` 消除 TOCTOU 白烧；新增有界 `truncSuppress` 跨轮抑制表；`runGrep`/`ripgrep` 落地三模式解析与 `walkGuard` 双守卫；测试隔离 `NORMA_RIPGREP_NO_INSTALL=1` |
| **Batch 24** | `agent` / `norma/harness` / `norma/tool` / `stall` | `Settlement.GraceBudget` 存在但生产零调用点（始终 90s 覆盖不住 3 轮写回）；`ripgrep` 哨兵分隔符在边界篡改正文；提前判定导致模型纯文本结束跳过写回；`streaming` 取槽后未复检快照 `e.toolCtx`；6 套收尾词仅改了 2 套 | 三处构造函数接入 `resolveSettleGrace()`（默认 `90s → 180s`，`ARTEX_SETTLE_GRACE` 可配）；修复 `ripgrep` 哨兵配对解析；新增 `Settlement.WritebackTools` 与单次纯文本提醒（只认 `IsError=false`）；取槽后复检 `e.toolCtx`；补齐全部 6 套收尾词与 per-task LRU `stallGate` |
| **Batch 25** | `agent` / `stall` / `llmpool` / `norma/harness` & `tool` | 交叉互审揭露 10 项“隐式假设被打破”缺陷：写回错误黑名单把 Bash 报错计成写回失败；`stallGate` 常量基线失效；任务链直连绕过熔断器；预算杀被误归因为 TOCTOU；流错弃置工具把残缺参数改写为 `{}` 致 `TodoWrite` 静默清空待办；`bashPermissions` 空命令 fail-open；`ripgrep` 继承外部配置可篡改结果 | 黑名单改派生白名单；`stallGate` 升级单任务动态 30 天 `p90/max` 基线；`TripProbe` 下沉至单次 attempt（`21 → 3` dials，`1m/5m/30m` 阶梯）；新增 `drainAbandonedExec` 禁止以 `{}` 执行残缺工具调用；`bashPermissions` 四规则全量 Fail-Closed；`ripgrep` 加 `--no-config` 首位参数与环境白名单；修正截止感知 `settleWindow` |
| **Batch 26** | `third_party/norma/tool` / `llmpool` / `server` / CI | **P0 安全缺口**：Windows PowerShell 原生命令（如 `Remove-Item -Recurse -Force '<drive>:\*'`）绕过 POSIX 规则与两道闸门；同时修复 Batch 25 引入的 3 项 P1 回归及 flaky `HeapAlloc` 测试 | `bash.go` 新增 PowerShell 原生高危删除拦截与核心目录保护守卫（`F263`/`F265`）；修复 `F262`、`F260` 与 `F261` 回归；将多模态视觉 E2E 接入 GitHub Actions CI（`.github/workflows/vision-e2e.yml`） |
| **Batch 27** | `norma/harness` & `llm` / `server` / `llmpool` | Batch 25 引入的 3 项 P1 回归：零参工具（如 `TaskList`）因空 `arguments` 未发 `SEToolInputJSON` 被误判参数截断；熔断改道绕过单链借用三重门禁；限流词表不一致 | 精确区分零参工具正常结束与真实流中断截断（不破坏 `F254` 防空 `{}` 保护）；收紧 `planCircuitFailover` 守卫恢复 **F268** 借用门禁（仅 `activeID == nil` 允许借用）；统一限流词表与计数语义 |
| **Batch 28** | `db/spool.go` / `server/dbgate.go` / `server/logsink.go` / `agent` | 内存压力触发 PostgreSQL 意外停机 51 分钟后，暴露三大代码放大根因：17 个后台组件恒定 2s/3s 无退避重试狂刷 **`7,619 行/小时`**；`/api/health` 不查 DB 恒返 `ok:true`；停机期应用层丢弃 28 条写入数据；`ripgrep` 启动期联网安装风险 | 落地全链路 PG 不可用退避与日志折叠；`/api/health` 保持 200 并如实报告 `db.state`，新增 `/api/ready`（停机返 `503`）；建立磁盘原子溢出队列 `db/spool`（停机暂存、恢复先重放）；收敛 `[logsink]` 噪声并补齐 spool 可观测指标；封堵启动期联网装 `rg` |
| **Batch 29** | `db/spool.go` / `server/dbgate.go` / `server/side_questions.go` | 受控 125s PG 停机验收暴露 2 处真实停机才可见缺陷：spool 成功落盘返回 `nil` 反噬退避状态机致误报 75 次“已恢复”并清零 `down_seconds`；`side_question` checkpoint 未纳入 spool 保护产生 15 次丢弃 | 分离“spool 落盘成功”与“真实 PG 连通成功”语义，停止错误重置断线计时；将 `side_question` checkpoint 纳入 spool 保护 |
| **Batch 30** | `server` / `db/spool.go` / `norma/llm` | 96s 真实停机验证 Batch 29 闭合（`checkpoint DROPPED = 0`，`down_seconds` 单调累积），同时暴露最后 7 条未门控读路径、spool 容量淘汰先丢快照隐患、像素直传与视觉能力门控缺口 | 为全部 7 条读路径补齐 `db.ConnAvailable()` 门控并穷举排查 `NotePGSuccess` 仅在真实 SQL 成功后调用；spool 实现快照分级淘汰；落地 `WithTurnImages` 像素直传与视觉能力门控注册表（`F370`） |
| **Batch 31** | `third_party/norma/llm` | 视觉能力判定正则双向失准（假阳性误伤非视觉 `tool_result` 400、假阴性漏检真实拒图），且一旦误判 `unsupported` 后 `ResetVisionState` 生产零调用点导致永久降级；视觉链路缺乏可观测性 | 重构精准视觉拒绝判据；引入 24h 自动衰减自愈机制避免永久降级；新增 `[vision]` 日志漏斗与 `/api/health` 脱敏视觉状态统计（`F378`/`F379`） |
| **Batch 32** | `third_party/norma/llm` | 视觉拒图/拦截日志措辞含内部枚举词不利排查；需清理一次性样张生成临时测试文件 | 打磨 `turnimages.go` / `vision.go` 可读中文运维日志并移除一次性临时测试文件 |
| **Batch 33** | `third_party/norma/llm/permanent.go` | 上游非确定性内容安全审核返回 `400 invalid_request_error`（实测同字节重放 `8/8` 均 `200`），却被 `IsPermanentRequestError` 判为永久结构错误并永久 poison 压缩块，导致上下文无法收缩 | 在状态码 switch 之前优先分流内容安全审核拒绝（判为可重试而非永久错误），解除压缩与 planner 误 poison 死锁 |
| **Batch 34** | `agent/compaction.go` / `norma/llm` | 压缩 ALERT 误将内容审核拒绝诊断成 thinking 配置错；宿主与 wire 层维护两份视觉词表；同时迭代剔除过宽裸子串 `"violat"`（防误放行 JSON schema/约束违例 400/422）并修复收窄过头导致的 3 处假阴性 | ALERT 诊断文案改由实际错误正文动态推导并统一视觉词表；内容安全识别升级为**“违规动词 ∧ 政策/准则客体”合取判据**，36 条对抗探针全绿，兼顾零假阴性与零破坏 F192 结构错误边界 |
| **Batch 35** | `agent/f240_observe.go` | 历史冻结的 `other_fails` 残值在后续每一轮都触发 `[WARN]`（6 小时误报 25 次），导致告警疲劳 | 确立“**残值仅在本轮增长时才是活跃回归信号**”原则，静止历史残值不再重复触发活跃告警 |
| **Batch 36** | `third_party/norma/llm/turnimages.go` | 排查发现读图链路残余唯一一处静默丢图分支未进入 `Withheld` 提示通道 | 将该静默丢图路径纳入 `skipped` 与 `Withheld` 显式告知通道，确保所有被跳过的图片均给出具体原因 |
| **Batch 37** | 多模态视觉端到端验收 | 此前视觉闭环证据停留在单元测试层面，缺少真实 HTTP 服务链路端到端验证 | 通过真实 HTTP 完整链路（创建会话 → 上传纯蓝 PNG → 携带附件发消息触发 `WithTurnImages`）验证模型正确识别颜色、`/api/health` 视觉计数器与 `[vision]` 三段漏斗完整闭环 |
| **Batch 38** | `agent/f240_observe.go` | Batch 35 的“仅增长才告警”原则漏掉负残值分支，导致正在收敛愈合的负残值仍每轮误报 | 负残值拆分为恶化/愈合双分支，按本轮 delta 区分真实异常与正常收敛，并清理死代码 |
| **Batch 39** | `agent/f240_observe.go` | 交叉审查发现 `cadence summary` 10 分钟摘要仍将冻结历史残值伪装成实时告警 | `cadence summary` 与 WARN 层统一采用增长判据，消除定期假告警并清理残留无用语句 |
| **Batch 40** | `agent/compaction.go` | 长周期任务压缩出现 `folded=0, attempted=569, failed=0` 持续停滞；初版尝试在复用捷径增加 `blockCovered` 闸门 | 落地初版闸门并观测（随后在 Batch 41 经真实运行日志证伪并诚实回滚） |
| **Batch 41** | `agent/compaction.go` | 运行验证证实 Batch 40 属无触发假修复；定位真根因：`active_digests >= m` 为单调触发条件，遇到不可再合并的图拓扑时导致每轮永久空转 | 回滚 Batch 40 无效改动；为 `major` 压缩单调触发条件增加**自清除退避（10 分钟窗口）**，有新折叠立即解除退避，消除永久空转 |
| **Batch 42** | `agent/compaction.go` | `minor()` 末尾的 `minor → major` handoff 绕过了 Batch 41 的退避检查；且退避检查读路径会提前消耗额度 | 在 `minor → major` handoff 接入 `majorBackedOff` 守卫；将读路径改为纯读并补齐源码守卫测试 |
| **Batch 43** | `agent/compaction.go` | 纯读改造使过期退避键永不清理，导致第 2 次起退避日志被永久静默；“只 supersede 未 fold”的轮次错误拆除了退避窗口 | 退避日志去重改为判断“窗口是否仍活跃”而非“键是否存在”；区分 `toCreate == 0` 与 `supersede` 语义，修复退避被提前拆除 |
| **Batch 44** | 冷图压缩拓扑研究（零代码改动） | 针对长期残留的 `245` 个未压缩孤儿节点展开专项实证调查 | 抽样核验 `10/10` 孤儿节点均承载独立可复核信息（哈希、路径、验证结论），而非碎片残渣；正式定性“不应强行压扁孤儿节点”，避免破坏长周期记忆精度 |
| **Batch 45** | `agent/compaction.go` | Batch 43 引入回归：`SupersedeDigests` 瞬时 DB 失败时因 `setNoop()` 先执行而被错误装上 10 分钟退避；同一函数内双取 `time.Now()` 基准漂移；源码守卫扫描窗口跨函数 | 抽出纯函数 `decideMajorNoop` 并将判定移至 `SupersedeDigests` 成功之后；统一单次时钟基准；收紧源码守卫函数边界 |
| **Batch 46** | `third_party/norma/transcript` & `agentcore` | 会话录文件中间行出现 NUL 零字节损坏，`transcript.Load()` 遇单行坏数据即整文件报错，致使主 Agent 连续数日在“无历史上下文”状态下运行 | 新增容错加载 `LoadTolerant`：跳过损坏行、继续恢复后续全部完整记录并向上报告跳过计数，终结单坏行致全历史失忆 |
| **Batch 47** | `transcript` 容错定量评估 | 评估 Batch 46 修复对受损会话录文件的定量恢复效果 | 实测对比证实：单坏行导致的有效历史丢失率由 **`55%` 降至 `0.03%`**（仅丢单坏行本身） |
| **Batch 48** | `transcript` 损坏根因调查 | 调查会话录 JSONL 出现连续 NUL 零字节段的底层存储成因 | 结合文件元数据排查锁定文件系统层断电部分写风险，推动下一批根因实证 |
| **Batch 49** | `third_party/norma/transcript` | 校验 `VDL == Size` 且非稀疏文件、零段不对齐 4K/512B，确证成因为断电/崩溃时的**撕裂写（部分写）**而非预分配空洞 | 在 `transcript` 写入路径 `Flush` 之后强制执行 **`f.Sync()` 落盘刷盘**，从根因消除断电零洞产生 |
| **Batch 50** | `third_party/norma/transcript` | Batch 49 将 `f.Sync()` 失败与写入失败混为一谈，均输出“记录已丢失 / 审计中断”的误导告警 | 封装独立哨兵错误区分“写入失败（数据未入页缓存）”与“仅 `sync` 失败（已写入但未刷盘）”的运维语义 |
| **Batch 51** | `third_party/norma/agentcore` | `LoadTolerant` 跳过坏行后，可能在历史**中间**留下“有 `tool_use` 无 `tool_result`”的悬空调用，而旧 `cleanResumed` 仅从末尾裁剪，恢复发送触发上游 LLM `HTTP 400` | 重写 `cleanResumed` 为全局扫描摘除中间及尾部悬空 `tool_use`，防止损坏恢复引发上游 `HTTP 400` |
| **Batch 52** | `third_party/norma/agentcore` & `transcript` | Batch 50–51 交叉审查揪出 3 个 P1 + 1 个 P2：`cleanResumed` 未处理反向孤立 `tool_result`；删空 assistant 后产生相邻两条 `user` 违背 Anthropic 角色交替要求；`sync` 失败破坏 UUID 链并耗尽告警额度；零段尾部的完整记录被整行丢弃 | `cleanResumed` 升级双向收集（同时摘除孤立 `tool_use` 与孤立 `tool_result`）并合并相邻同角色消息；`sync` 失败保持 UUID 链推进且不耗写告警额度；新增 `recoverTailRecord` 救回零段之后的完整尾记录；清理 240MB+ 临时构建目录使 `git grep` 从 `13.22s` 提速至 `0.21s` |
| **Batch 53** | `third_party/norma/agentcore` & `transcript` + `agent` | 交叉审查发现 Batch 52 两项回归：合并相邻 `user` 时误把 `compact_boundary(user) + summary(user)` 合成单条，破坏 `llm.IsBoundaryMarker`（要求 `len(Content)==1`）导致压缩前原始历史被重新发给模型；`sync` 失败每次仍打日志形成风暴；以及终态摘要重复提示文本 | 合并相邻同角色消息时严格保护压缩边界标记不被合并；引入独立 `syncWarned` 抑制重复刷屏；移除终态摘要中的重复提示文本 |
| **Batch 54** | **全仓三层 OCR 深度审计（`R400` / `F402+`）** | 对全仓 **`550 / 550` 生产源码文件（100.0%）** 执行三层（单文件 / 跨模块 / 系统交互）深度审计，`307` 条原始发现中 `124` 项高优先级条目经两轮独立逐行交叉复核，确认 **`108` 项真实缺陷（`14C / 93H / 1M`，0 误报）** + `16` 项透明降级/延后 | 闭环修复全部 **108 项确认缺陷**（及 `B-55`/`AX-13`/`AX-14`/`NC-09`/`W-05`/`W-17`/`W-26`/`W-65` 等 8 项伴随缺陷）：覆盖已存 Key/代理/重定向防外泄、聊天附件防穿越、`AssetGate`/Scope 绕过、启动预绑定、Docker `jwt.key` `EISDIR`、归档/Evidence/Traffic/MCP/Spool/DB 并发与 24h 韧性、熔断器与压缩空转、Turn 2+ 识图与 OpenAI 400、以及全部 31 项 Web 前端竞态与回归；新增 **`24` 份 `f402_*_test.go`** |
| **Batch 55** | **双模式 24h 自主工作平台（`F403`）+ `v0.4.0` 发行加固** | 传统 ARTEX 强耦合安全渗透假设（提示词、资产门禁误拦 `.edu`/`.gov`、MITM 代理劫持、以 `findings=0` 误判非渗透长周期任务停滞）；同时开源发行前需补齐跨平台测试、CI 与 Windows 原生免 Docker 体验 | 四切片并行交付双模式架构：`security` 模式 **100% 零回归**，`general` 通用模式新增 `tasks.mode`、`task_deliverables`（7 类型 × 4 态 + 镜像 `KindFact` 驱动 `prove_goal`）、5 个内置通用 Agent、4 个领域 Skills、6 条交付物 REST API、`GeneralMarkdown` 报告、`stall.ObserveGeneral`、侧栏一键切换与 8 页签工作台；叠加 `v0.4.0` 发行加固，5 平台 Release zip + `SHA256SUMS` + GHCR 镜像全绿 |
| **Batch 56** | **双模式提示词管理中心（`/system/prompts`）与安装/初始化默认模式选择（`F404`）** | 双模式系统提示词、收尾词、安全裁判词与常用场景模板缺乏统一按模式分层治理工作台，运行时代码追加尾段不可见，且安装期与首次 `/setup` 缺少直观的默认工作模式预设与选择入口 | 新增 F131/F132 无锁幂等 `prompt_templates` 表（幂等预置 6 套 `general` + 5 套 `security` 场景模板）、`agent/prompt_mgmt.go`（13 个预置角色默认种子 100% 原样保留 + `CodeTailForAgent` 只读尾段透明导出）、`server/prompt_mgmt.go` 12 条提示词治理与 JSON 提示词包导出/`dry_run` 导入 API、前端 `/system/prompts` 三页签工作台（变量光标插入、实时预览、任意双版本 Unified/分栏 Diff、版本回滚、一键应用到任务/对话）；打通 `install-win.ps1 -DefaultMode`、`install.sh`、`ARTEX_DEFAULT_MODE`、`config.json` 与 `/setup` 双卡片默认模式选择；`19/19` Go 包 + `33/33` 静态路由全绿 |

#### 1.2 Batch 55（`F403`）双模式架构四切片交付摘要

- **切片 A · 数据库存储层（`db/`）**：以 F131/F132 无锁目录守卫风格新增 `tasks.mode`、`task_templates.mode`、`task_archives.task_mode`（存量默认 `'security'`）、`idx_tasks_mode_alive`、`task_deliverables` 表（7 类型 × 4 态生命周期 + 3 索引 + 守卫触发器 `trg_task_deliverables_upd`）及 `db/deliverables.go` 全套 CRUD；打通冷归档/恢复双模式兼容并幂等预置 5 个 `general_*` 内置 Agent。
- **切片 B · Agent / 提示词 / 工具 / 技能层（`agent/`, `skills/`）**：新增 `RunInfo.TaskMode`、`AgentKeyForMode`、`DeliverableStore`、`record_deliverable`（原子写入镜像 `KindFact` 与 `intent --yields--> fact` 证据边驱动 `prove_goal`）与 `list_deliverables`（支持跨关联源任务继承）；新增 5 套通用中文 Prompt 与收尾模板（`agent/prompt_general.go`）及 4 个内置通用工作流 Skills（`software-engineering`、`deep-research`、`data-analysis`、`long-horizon-ops`）；通用 Worker 解锁完整 `MultiEdit`/`Glob`/`Grep`/`WebSearch`/`WebFetch` 且彻底脱离 MITM 代理与渗透工具。
- **切片 C · 服务端 / 报告 / 停滞检测层（`server/`, `report/`, `stall/`）**：新增 `server/deliverables.go` 6 条交付物 REST 路由（含 `artifact_path` 词法 + `wsRealPath` 符号链接隔离防穿越）；`/api/settings` 暴露 `default_task_mode`；通用任务创建跳过 `AssetGateRules(0)` 与资产自动提取（放行 `.edu`/`.gov` 公开文献与数据源）；新增 `report.GeneralMarkdown` 与 `stall.ObserveGeneral`（结构性根除非渗透长周期任务因 `findings=0` 误报停滞告警）。
- **切片 D · 前端双模式工作台（`web/src/`）**：侧栏一键模式切换器联动 `PUT /api/settings`；新增跨任务交付物中心 `/function/deliverables`、通用 8 页签任务工作台（含 `DeliverablesTab` 与严格限定 `tasks/{id}` 根目录的 `TaskWorkspaceTab`）、4 类通用场景预设、时长快捷档位与通用生产力仪表盘。

#### 1.3 `v0.4.0` 开源发行前最终加固修复

| 项 | 涉及文件 | 原问题 | 修复方案与验收 |
| :--- | :--- | :--- | :--- |
| **1. Windows CRLF 跨平台测试修复** | `third_party/norma/llm/zz_f150_image_cost_bound_test.go` | `TestF150CostSitesShareOneValue` 行尾正则未匹配 `\r`，在 Windows CRLF 检出环境下触发跨平台假红 | 正则结尾补齐 `\r?$`（`(?m)^var imageTokenCost = llm\.ImageVisualTokenUpperBound\(\)\r?$`），Windows / Linux / macOS 全平台一致通过 |
| **2. GitHub Actions CI 语法修复** | `.github/workflows/vision-e2e.yml` | 3 个 job 顶层声明 `env: LOGDIR: ${{ runner.temp }}/f259` 违反 GitHub Actions 表达式作用域规则，导致工作流在 `0s` 解析阶段直接失败 | 移除 job 级非法 `env` 块，所有步骤日志路径统一改为内置环境变量 `$RUNNER_TEMP/f259-*.log`，`vision-e2e` Actions 工作流全绿通过 |
| **3. 跨平台打包与前端新鲜度闸门修复** | `build.sh`, `.github/workflows/release.yml` | Windows 发行包遗漏 `stop.bat` 与 `scripts/windows/*.ps1`，全平台发行包遗漏 `LICENSE`/`NOTICE`；且 `frontend_freshness_gate` 中 `ARTEX_ARTIFACT_SHA256` 校验未追踪 `copy_mismatch` | `package_binary` 补齐 Windows 原生免 Docker 套件（`stop.bat` + `scripts/windows/*.ps1`）及全平台 `LICENSE`/`NOTICE`；新鲜度闸门引入 `copy_mismatch` 防呆，仅当产物树逐字节一致且哈希匹配时标 `fresh`，杜绝陈旧前端混入单二进制 |
| **4. Windows 原生免 Docker 套件与发行验收** | `scripts/windows/{install,start,stop}-win.ps1`, `stop.bat`, `start.bat`, `selfupdate/` | Windows 无 Docker 用户缺乏开箱即用安装、便携 PostgreSQL 自动初始化、无 BOM UTF-8 `config.json` 生成及按仓库路径精确优雅停机能力 | 交付兼容 PowerShell 5.1 / 7+ 的三件套免 Docker 脚本与便携 `start.bat`/`stop.bat`；对齐 `selfupdate` 指向 `zlinwzx147258/artex-continue`；成功构建并校验 5 平台 `CGO_ENABLED=0 -tags embedui` zip + `SHA256SUMS` + 多架构 GHCR 镜像 |

</details>

<details><summary>🔥 展开查看：初始基线 8 项致命漏洞（Critical）与 T1–T6 性能专项修复清单</summary>

#### 2.1 初始基线 8 项致命漏洞（`C-1` ~ `C-8`）

| # | 源码位置 | 类别 | 原缺陷与风险根因 | 修复措施与验证 |
| :--- | :--- | :--- | :--- | :--- |
| **`C-1`** | `agent/tools_insert.go` | 安全 | 资产闸门规则加载 **Fail-Open**：`ListAssetInterceptRules()` 读取失败被静默忽略为空规则集，数据库瞬时抖动时放行全部本应拦截的受限资产 | 读取拦截规则失败时立即中止本次插入并上抛错误，严格执行 Fail-Closed |
| **`C-2`** | `server/chatupload.go` | 稳定性 | `uniqueUploadPath` 探测循环无上限，且仅识别 `os.IsNotExist`，遇到 `ENAMETOOLONG`/`EACCES`/`EINVAL` 时在持有任务删除屏障下**永久自旋** | 施加文件名 `200` 字节上限（`maxUploadNameBytes`）与 `10,000` 次探测上限（`maxUploadNameAttempts`），非 `IsNotExist` 错误立即上抛 |
| **`C-3`** | `server/logsink.go` | 崩溃 | `add` 在释放 `s.mu` 后向快照订阅通道发送，而注销路径已解锁并 `close(ch)`，导致后台 goroutine 触发 `send on closed channel` **panic 杀进程** | 改为持锁发送并在同一把互斥锁内执行 `close(ch)`，彻底消除发送/关闭竞态 |
| **`C-4`** | `server/workspace.go` | 安全 | 工作区路径校验仅停留在词法 `Clean` + 前缀匹配，不解析符号链接与 Windows Junction（Go 报为 `ModeIrregular`），可读写删工作区外任意宿主机文件 | 新增 `wsRoot` / `wsLexical` / `wsResolve` / `isLinkEntry` / `wsRealPath` / `wsNoReparseBelow`，解析最深存在祖先真实路径并逐组件 `Lstat` 拒绝重解析点（`server/workspace_test.go` 全覆盖） |
| **`C-5`** | `web/src/.../sessions-tab.tsx` | 竞态 | 切换任务时请求 token 重置为 `{}`，迟到的旧任务在途响应可与新任务首请求撞车，绕过守卫将旧任务会话数据写入新任务状态 | 引入 `taskIDRef` 直接比对当前 `taskId` 本身，阻断跨任务异步响应串台 |
| **`C-6`** | `web/src/.../sessions-tab.tsx` | 状态泄漏 | 同一路由切换 `taskId` 不卸载组件，旧任务延迟完成的上传附件、输入草稿与打开中的删除确认框残留至新任务 | 按 `taskId` 维度彻底重置附件列表、输入框草稿与弹窗状态 |
| **`C-7`** | `web/src/.../system/logs/page.tsx` | 鉴权 | 日志历史分页使用裸 `fetch` 未携带 `Authorization` 令牌导致必然 `401`，叠加 `if (!res.ok) return;` 静默失败无任何反馈 | 切换统一 `http()` 客户端自动注入令牌与 `401` 跳转，新增 `historyError` 显式报错渲染 |
| **`C-8`** | `web/src/hooks/use-current-user.ts` | 安全 | 未登录状态返回硬编码 `role: "operator"` 的模块级可变 `FALLBACK` 对象，导致基于角色的 UI 权限判断被错误放行 | 删除 `FALLBACK`，返回类型收紧为 `CurrentUser \| null`（`tsc --noEmit` 全绿校验） |

#### 2.2 `T1–T6` 六大类性能专项治理与经复核实测收益

| 分级 | 瓶颈类型 | 典型原问题 | 落地优化方案 | 经复核实测结果（仅报可复现事实与区间） |
| :--- | :--- | :--- | :--- | :--- |
| **`T1`** | **数据量线性退化与启动独占锁** | `MetGoals` 每 5s 全表扫描历史目标；`scheduler` 启动读全表求 `max(id)`；`COALESCE(task_id,'')` 致 `llm_usage` 索引失效；`ListCompanies` 存在 `801` 次 N+1 查询；`schema.sql` 重启无条件 DDL 拿 AEL；`compaction` 无界拉全列 TOAST | `MetGoalsSince(metAt, afterID)` 元组水位游标；DB 侧聚合 `MaxFindingNodeID`/`MaxMetGoalNodeID`；sargable 改写与批量 `ANY(...)` 查询；全量 `DO $$` 目录守卫与 `pg_try_advisory_lock`；`NodesLite` 投影瘦身；单事务批量资产 Upsert | 批量资产（200 条）：**`115×–575×`**（中位数 `~320×`）；`MetGoalsSince`（20k goals）：**`109×`**（`25.12 → 0.23 ms`）；`llm_usage` sargable：**`23.8×`**；`ListCompanies`（800 企业）：**`5.70×`**（往返 `801 → 2`）；`activity` `count`：**`4.6×`**；`NodesLite` 查询层：**`~20.9×`**；启动 AEL 持锁关系数：**`21 → 0`** |
| **`T2`** | **全局锁内执行重度 I/O** | `traffic/evidence.go` 写锁横跨 `io.Copy + fsync + hash`；`evidence/store.go` 全局锁阻塞并发写入；`manager.go`/`side_questions.go`/`task_llm.go`/`finding_traffic.go` 持全局锁查 DB 或校验全文 SHA-256 | 锁内仅解析元数据与打开 fd，重 I/O 与哈希校验全部移出锁外；`evidence` 引入 `installLocks[64]` 按内容哈希分片；`agentsForTask` 改为代次（generation）双重检查锁；`finding_traffic` 移出全局咨询锁 | `traffic/evidence.go` 锁持有 **`17.41 → 1.24 ms`（`14.0×`）**，竞争者等待 **`16.08 → 0 ms`** |
| **`T3`** | **热路径缓存失效与正则开销** | 空规则集下 `intercept.cached` 保持 `nil`，每次工具调用持写锁重查 DB；`Match` 对每条规则重复转换 `string(input)`；`judgeConfig()` 默认关闭仍每轮查 7 个 setting；日志脱敏正则热路径全量同步执行 | 预分配非 `nil` 空切片明确已缓存语义；`Match` 懒转换入参提至循环外；`Judge` 先判开关再读其余配置；`config` 脱敏新增廉价字节/关键字前置门控（`F101`/`F109`）；`GetAgentByKey` TTL + 代次缓存 | 脱敏门控同运行内对比：**`18.9×–59.5×`**（`BenchmarkF109BeforeAfter`）；`intercept.Match`（20 规则）：**`20 → 1 alloc/op`**（纯工具名匹配 `0 alloc/op`）；空规则 DB 查询 **`50 → 1`** 次 |
| **`T4`** | **资源泄漏与无界缓冲** | `llmrec` 响应捕获缓冲无上限；`customtool`/`selfupdate` 每次新建 HTTP `Transport` 不回收空闲连接；`engine_timeout` per-task `sync.Map` 终态不清理且读路径用 `LoadOrStore`；`traffic` FTS `incremental_vacuum` 无页预算回收不收敛；会话删除遗留 `conv-*.jsonl` | 捕获缓冲施加字节上限与截断标记；复用 `Transport` 并设空闲/响应头超时；读路径改 `Load` 并清理全部 18 个 per-task map；`traffic` 设置 `reclaimVacuumPages=1024` / `reclaimOptimizePages=8192`；新增 `conversation_transcripts.go` 优雅排空与孤儿清理 | `traffic` FTS 索引空间回收收敛：**`101.8 MB → 0.1 MB`**（freelist 归零） |
| **`T5`** | **无界输入与内存放大** | 分页 `limit`/`size`、批量删除 `ids`、错误列表 `errs/warnings`、HTTP JSON 请求体与 LLM 响应读取均缺乏硬上限，单请求可打满内存或撞 PostgreSQL `65535` 参数上限 | 全站分页参数统一 clamp 并在响应回显生效 `limit`；批量 ID 与错误列表加硬上限；`http.MaxBytesReader` 覆盖 45+ 写入接口及未鉴权 `/api/auth/*`；`llm/limits.go` 封堵 4 处无界 `io.ReadAll` | 单请求内存与 DB 参数放大风险全路径封堵 |
| **`T6`** | **前端渲染与后台轮询风暴** | 隐藏后台标签页持续轮询；`registry.ts` 18 个字体别名首屏重复注入 `<link rel="preload">`；大 HTTP 报文/长 diff 同步阻塞主线程；列表轮询每次全量重渲染 | 新增 `useVisibilityAwareInterval` 隐藏暂停、切回补跑；17 处字体改 `preload: false`；`http-code-block` 施加 20k 单行高亮与 1,000 行折叠阈值；`agent-editor` diff 裁剪公共前后缀；`broadcast-tab`/`findings-tab` 引入 `useMemo` + `React.memo` + ID 签名比对 | 首屏字体冗余 preload 清零；后台标签页无效轮询归零；大列表与大报文交互卡顿消除 |

#### 2.3 `F1–F200` 基础安全与数据一致性关键里程碑

- **命令、模板与头部注入纵深防御**：Windows 上 `server/customtool.go` 将 `shellQuote` 委托至 `psQuote`（并在 R400 进一步覆盖 PowerShell 5.1 Unicode 弯引号），`renderTemplate` 改单遍扫描防二次替换注入；`server/platform_tools.go` 新增 `yamlScalar` 防技能 frontmatter YAML 注入；`notify/email.go` 读写双路径拦截邮件头 CRLF 并判永久失败。
- **数据完整性与死锁收敛**：`db/exploration.go` `utf8Clean` 覆盖 24 处调用点剔除 NUL 字节并替换非法 UTF-8，配合 `jsonbClean` 根除 PostgreSQL `22021`/`22P05` 静默丢数据；`db/task_categories.go` 将 `FOR SHARE` 升级为 `FOR NO KEY UPDATE` + `ORDER BY id` 严格锁序纪律，并统一 `db/retry.go` `WithDeadlockRetry`（仅认 `SQLSTATE 40P01`）与 `55P03` 退避；`traffic` 捕获 ID 升级毫秒级 + `10^6` 序列空间防覆盖。
- **守护进程退出码协议与凭据隔离**：新增 `ExitStartup = 74`（区分端口冲突/配置损坏/磁盘满等确定性启动错误与瞬时 PG 抖动）与 `ExitRestart = 75`，防止守护脚本盲目无限重启；`server/auth.go` 无条件清理 `dataDir/jwt.key` 遗留明文副本；`notify/mask.go` 对 `≤ 16` rune 短凭据全量掩码；`logsink` 统一作为脱敏漏斗并输出 `ringDropped`/`subDropped`/`dbDropped` 丢行计数。

#### 2.4 原生多模态视觉「四道单图闸门 + 总量预算闸门」像素炸弹防御体系

为抵御高压缩比恶意或异常图像（例如编码体积仅 `0.87 MiB` 的 `30,000×30,000` 合法 PNG 解码后需耗费 `3.4 GiB` 内存）以及多图累加 OOM，系统在读盘入口与三大协议适配器发送前建立了零外部图像库依赖（纯 Go stdlib）的纵深五道防线：

1. **格式魔数前置识别（先于 `isBinary`）**：手写魔数精确识别 PNG / JPEG / GIF / WebP；对 BMP / TIFF / HEIC / AVIF / ICO 在 `Read` 与上传清单统一返回四要素明确指引（“是图像 → 实际格式 → 当前协议不支持直传 → 建议转换为 PNG/JPEG”），拒绝被 `isBinary` 静默吞并。
2. **单图字节前置闸门（`MaxImageBytes = 5 MiB`）**：`Read` 路径先读 `512 B` 嗅探确认为图像后再按 `stat` 大小前置拦截（`40 MiB` 超大图峰值内存分配从 **`40.02 MiB → 0.05 MiB`**），读取完成后二次复核最终字节数防止并发写入 TOCTOU 膨胀。
3. **容器结构完整性校验**：PNG 载荷扫描含固定 CRC 的完整 12 字节零长 `IEND` 块；JPEG 扫描 `FF D9`（`EOI`）并完整遍历 SOF 段链（封堵利用 `APP15` 扩展段将 SOF 推出 `256 KiB` 探针窗口绕过尺寸检测），既拦截截断损坏图片，又不再误杀带尾随 XMP 或 iPhone MPO 的合法照片。
4. **单图几何像素闸门（`MaxImagePixels = 64 MP` + `MaxImageDim = 16,384 px`）**：主闸 `64 MP`（对齐 `8000×8000` 约 `244 MiB` NRGBA 解码可控边界）防御高压缩炸弹；副闸单边 `16,384 px` 防御极端长条畸形图（如 `1×100,000`）；文件头损坏或不可读一律 **Fail-Closed** 拒绝。
5. **单请求多图总量预算闸门（`BudgetImages`：`20 张` / `16 MiB` 编码总量 / `256 MP` 总解码像素）**：在 Anthropic / OpenAI Chat / OpenAI Responses 三处 `buildBody` 统一拦截，彻底堵死 20 张 `64 MP` 平色 PNG 累加 **`4.77 GiB`** 解码内存炸弹；配合 `WithTurnImages` 像素直传与 24h 视觉能力自动衰减自愈注册表。

#### 2.5 三层正交 LLM 流式看门狗（`F222 + F227`）

针对长周期运行中“21 次建连 × 30s + 退避 = `706.6s` 连接黑洞”与“深度思考模型正常流式生成 `260s+` 不应被单层总超时误杀”的核心矛盾，`third_party/norma/llm/deadline.go` 实现了三层正交看门狗：

| 看门狗层级 | 环境变量 | 默认值 | 保护目标与工程实现 |
| :--- | :--- | :---: | :--- |
| **L1 · 首字响应超时（First-Byte）** | `ARTEX_LLM_FIRST_BYTE_TIMEOUT` | `180s` | 拦截上游 TCP/TLS 建连挂死、代理僵死或首包黑洞（原 `706.6s` 故障在 `180s` 内硬切断并立即触发配置链故障转移） |
| **L2 · 流式空闲超时（Per-Token Idle）** | `ARTEX_LLM_IDLE_TIMEOUT` | `120s` | 单 owner goroutine + Timer，流式热路径每收到一个 token 仅执行一次无锁 `atomic` 时间戳刷新；只要模型持续输出（实测放行 **`259.8s / 17,536 tokens`** 健康长推理）绝不误杀，中途静默断流 `120s` 立刻熔断 |
| **L3 · 总墙钟兜底上限（Total Wall-Clock）** | `ARTEX_LLM_TOTAL_TIMEOUT` | `0`（按需开启） | 可选绝对总时长兜底；会话内联压缩另设共享重试预算 `ARTEX_INLINE_COMPACT_TIMEOUT`，防止外层×内层 8 次重试放大至 24 分钟 |

</details>

<details><summary>🛡️ 展开查看：R400 全量三层审计 — 后端 Server / API 确认缺陷与修复明细（B-01 ~ B-56 等）</summary>

> 本表收录 R400（Batch 54）在后端 HTTP 服务、鉴权、任务生命周期引擎与 API 层确认并闭环修复的 **全部 22 项核心缺陷**（`5 Critical / 16 High / 1 Tracked Medium`）及 **3 项服务端伴随修复**。审计深度标识：`L1` 单文件逻辑 / `L2` 跨模块调用契约 / `L3` 系统级并发与外部交互。

| ID | 级别 | 深度 | 源码位置 | 缺陷根因 | 具体修复方案 |
| :--- | :--- | :---: | :--- | :--- | :--- |
| **`B-01`** | **Critical** | `L3` | `server/server_mgmt.go`, `server/server.go` | `checkProfileBaseURLHost` 未校验协议一致（允许 `https → http` 明文降级）；`pgListModels`/`testLLM`/`testWebSearch` 使用库内已存密钥时仍采信调用方传入的 `req.Proxy`，且 `pgListModels` 缺 `CheckRedirect` 拦截，可借恶意代理或跨域重定向窃取已保存的 API Key | 强制 `strings.EqualFold(q.Scheme, p.Scheme)`；凡使用数据库或全局已存密钥时禁止调用方覆写 `req.Proxy`（固定使用配置自身代理）；`pgListModels` 安装 `http.ErrUseLastResponse` 拒绝对外重定向，非法代理返回 `HTTP 400` |
| **`B-02`** | **Critical** | `L2/L3` | `server/chatupload.go`, `server/conversations.go`, `server/server.go` | 对话与任务聊天直接将客户端传入的 `req.Attachments[].Path` 经 `filepath.Join` 拼接读取，无 `uploads/` 根目录约束、无附件数量上限与累计字节上限，可跨目录读取宿主机任意可读图片并放大内存占用 | 落地 `resolveChatAttachmentPath` 前置校验（越界立即返回 `400`），强制 `uploads/` 前缀、拒绝 `..`/反斜杠/NUL 并校验 `EvalSymlinks` 真实路径仍在根内；限制单次附件数 `≤ 20` 并用 `io.LimitReader` 限制累计读取字节 |
| **`B-05`** | **Critical** | `L3` | 本地自启包装脚本 | 本地自启包装脚本存在从可写数据目录无条件执行外部脚本（带 `-ExecutionPolicy Bypass`）并将 `TEMP`/`TMP` 重定向至可写数据目录的高危提权/持久化隐患 | 移除启动脚本中从可写数据目录无条件执行外部脚本及重定向 `TEMP`/`TMP` 的危险逻辑，并将宿主机专属包装脚本彻底排除出开源发行分支 |
| **`B-06`** | **Critical** | `L3` | `server/task_archives.go`, `server/task_archive_package.go` | `startTaskArchiveWorker` 忽略 `RecoverTaskArchiveJobs()` 失败继续执行 `recoverTaskArchiveStages`，而后者对 `'archiving'` 状态未走回滚直接 `os.RemoveAll`，误删正在归档任务的唯一暂存工作区与会话录 | `RecoverTaskArchiveJobs()` 失败时立即中止启动归档 worker；`recoverTaskArchiveStages` 对 `ArchiveFailed \|\| Archiving \|\| ArchiveQueued` 均执行安全回滚，仅对终态已完成阶段清理临时目录 |
| **`B-09`** | **Critical** | `L3` | `cmd/artex/main.go`, `server/server.go` | 重复启动第二个实例时在 `net.Listen` 之前就运行破坏性 DB 启动恢复与后台循环；端口冲突退出时 LIFO `defer` 先关 DB 再停 worker 触发 use-after-close；`server.New` 调 `log.Fatalf` 返回退出码 `1` 而非 `ExitStartup=74` | 启动流程改为先预绑定 `net.Listen("tcp", *addr)`（失败经 `fatalListenError` 以退出码 `74` 干净退出），成功后再初始化 `NewManager`/`server.New`；修正 `defer` 顺序保证先有界排空停 worker 再关 DB；`server.New` 改为返回 `error` |
| **`B-12`** | High | `L1/L2` | `server/customtool.go` | `psQuote` 仅转义 ASCII 单引号 `'`，遗漏 Windows PowerShell 5.1 词法解析器视为同等单引号定界符的 4 个 Unicode 弯引号（`\u2018`–`\u201b`），可闭合引号注入任意命令 | 使用 `strings.NewReplacer` 对 ASCII `'` 及全部 4 个 Unicode 弯引号定界符统一执行双写转义 |
| **`B-13`** | High | `L1/L2` | `server/workspace.go` | `wsDelete` 仅经词法检查即对符号链接执行 `os.Lstat`/`os.Remove`，未先对父目录执行 `wsRealPath` 校验，存在通过中间父目录符号链接/Junction 越界删除工作区外文件的风险 | 在 `os.Lstat`/`os.Remove` 之前先调用 `wsRealPath` 校验 `filepath.Dir(abs)` 真实路径仍在工作区根内且无任何重解析点 |
| **`B-17`** | High | `L1/L2` | `server/server_mgmt.go`, `server/platform_tools.go` | `rewriteSkillFrontmatter` 4 个字段与 `fsCreateSkill` 的 `mcps` 跳过 `yamlScalar` 转义；且 `yamlScalar` 遗漏 `[`、`{`、`*`、`&`、`!`、`\|`、`>`、`-`、`?`、`%`、`@`、`` ` ``、`---` 等前导 YAML 指示符 | 全字段及 `mcps` 统一经 `yamlScalar` 转义（MCP 名称拒绝换行与逗号），并补齐全部前导 YAML 语法指示符检测与安全双引号包裹 |
| **`B-20`** | High | `L1` | `server/auth.go`, `server/workspace.go`, `server/server_mgmt.go` (+45 处) | 未鉴权 `/api/auth/login`、`/api/auth/init` 及 45+ 写入接口直接 `json.NewDecoder(r.Body)` 解码无界请求体，易遭超大 JSON 载荷 OOM 内存耗尽攻击 | 全站统一替换为带 `http.MaxBytesReader` 的有界解码器（认证接口 `64 KiB`、常规管理接口 `1 MiB`、工作区文件写入 `10 MiB`） |
| **`B-21`** | High | `L2` | `server/task_lifecycle.go`, `server/engine.go` | `modelErrorBudget.samples` 经 `sync.Map` 在多并发 Worker 间共享但内部切片无互斥锁保护，并发追加与裁剪存在数据竞态 | 为 `modelErrorBudget` 引入 `mu sync.Mutex`，全面加锁保护 `observe`/`trim`/`reset`/`ratio`/`exhausted` |
| **`B-22`** | High | `L2` | `server/engine.go` | `plannerLoop` 仅检查 `IsDeleting` 而跳过 `barrierParkCause`，且忽略 PG 停机期间 `HasOpenGoal()` 返回的错误，导致数据库宕机时继续空烧上游 LLM 调用 | 对齐 `workerLoop`，在 `plannerLoop` 入口接入 `barrierParkCause(t.ID)` 泊车门控并显式处理 DB 查询错误 |
| **`B-23`** | High | `L2` | `server/task_llm.go` | `completeTaskLLM`/`streamTaskLLM` 故障转移 `selection = next; continue` 后在下一轮循环头被 `hooks.current()` 覆盖，引发双次 `tryFailover` 与 `priorFailures++` 失败计数翻倍 | 跨 `continue` 正确延续故障转移 `selection` 并移除重复计数，同时严格保留 **F268** `activeID == nil` 单成员链借用防线 |
| **`B-24`** | High | `L3` | `server/dbgate.go`, `server/assembly.go` | `dbGate.Observe()` 探明 PG 恢复后未同步调用 `db.NotePGSuccess()`，导致 `db.ConnAvailable()` 滞后长达 30s，期间被唤醒任务丢失所有 Skills/MCP 并绕过禁用工具过滤 | 在 `g.onRecover()` 唤醒业务之前主动调用 `db.NotePGSuccess()`，消除数据库恢复瞬间的读写门控脑裂窗口 |
| **`B-25`** | High | `L3` | `server/engine_timeout.go` | `deadlineCoordinator` 遇到 `SetTaskStatusGuarded` 瞬时失败直接退出，将 `settling`/`coordStarted` 永久锁死；`runFinalPlannerRound` 的 `for planner == nil` 等待循环无截止时间可无限自旋 | 为 `SetTaskStatusGuarded` 增加有界退避重试与失败状态清理，并为 `for planner == nil` 绑定明确的收尾截止期限 |
| **`B-26`** | High | `L2/L3` | `server/server.go`, `server/engine_timeout.go`, `server/goals.go` | 3 处 `EndLLMCall` 未使用 `defer` 注册，任一中间路径发生 panic 或提前返回将永久泄漏 `activeLLMCalls` 计数，死锁任务退出与删除屏障 | 全部 3 处改为紧随 `BeginLLMCall` 之后 `defer EndLLMCall(t.ID)`，保障异常路径必释放计数 |
| **`B-27`** | High | `L2/L3` | `server/finding_retests.go`, `server/conversations.go` | `startFindingRetest` 未走统一原子认领，且 `defer s.finishRetest` 注册在 `StartFindingRetest` 之前，并发竞态落败的请求退出时触发 `defer` 误杀正在运行的合法复测会话 | 以 `claimed` 布尔标志守护 `defer finishRetest`（`!started` 时置 `false`），并统一接入 `claimConversationRun` 原子认领 |
| **`B-28`** | High | `L2/L3` | `server/side_questions.go` | 刷盘完成时无条件 `delete(pending, key)` 或覆盖写回，导致磁盘/DB I/O 期间新排队的更新版本 checkpoint 被静默丢弃或回退，且 `seen`/`latest` 内存映射随运行无限增长 | 按 `(RunID, Version)` 单调版本号比对后再删除或重排队；延期/丢弃时同步清理 `latest[key]`，并在任务删除/归档/完结时完整回收内存项 |
| **`B-29`** | High | `L2/L3` | `server/side_questions.go` | `/btw` 旁路问答发生 panic 或连续 3 次写库失败后，`side_question_requests.status` 永久滞留在 `'running'`，导致后续所有旁路提问持续报 `HTTP 409 ErrSideBusy` | 在 `panicsafe.Recover` 外层注册终态兜底 `defer` 将未完成行收敛为 `'failed'`；`sideEvents` 主动识别并清理内存中已无活跃 run 的孤儿 `'running'` 行 |
| **`B-30`** | High | `L1/L2` | `server/server_mgmt.go`, `server/workspace.go`, `server/chatupload.go`, `server/platform_tools.go` | `fsUploadSkill` 忽略 `maxSkillFileBytes` 超限截断与 `out.Close()` 落盘错误且漏调 `skillFilesInvalidate`；3 处 `ParseMultipartForm` 上传接口均缺 `defer r.MultipartForm.RemoveAll()` 泄漏磁盘临时文件 | 文件超限明确返回 `HTTP 400`、校验 `out.Close()` 错误、补齐 `skillFilesInvalidate` 缓存失效，并在全部 3 处上传处理器补齐 `defer r.MultipartForm.RemoveAll()` |
| **`B-31`** | High | `L1/L2` | `server/platform_tools.go` | `toolUpdateCustomTool` 漏赋 `merged.Kind = a.Kind` 且吞掉 `json.Unmarshal` 错误；`toolUpdateMCP` 未合并库内既有记录直接覆盖未传字段且未校验 `transport` 枚举 | 补齐 `merged.Kind` 保留赋值与反序列化错误返回；`toolUpdateMCP` 先读库合并既有字段并强制校验合法 `transport`（`http`/`sse`/`stdio`） |
| **`B-32`** | High | `L1` | `server/customtool.go` | `execPython` 使用无界 `CombinedOutput()` 且超时取消后遗留孤儿进程；非法 `spec.Proxy` 返回 `nil` 退化为直连（Fail-Open）；丢弃 3 处 `json.Unmarshal` 错误 | 对子进程标准输出/错误加字节硬上限并在超时/取消时清理进程树；非法代理配置直接返回错误拒绝直连（Fail-Closed）；检查全部 3 处 `json.Unmarshal` 错误 |
| **`B-56`** | **Medium** *(重点跟踪)* | `L1` | `server/auth.go` | 鉴权中间件采用 `strings.HasPrefix(p, "/api/auth/")` 前缀豁免，任何后续新增在 `/api/auth/*` 下的路由都会默认绕过 JWT 登录校验 | 替换为严格精确路径白名单（仅豁免 `/api/auth/status`、`/api/auth/init`、`/api/auth/login`、`/api/health`、`/api/ready`），`/api/auth/change-password` 纳入标准 `requireAuth` |
| *伴随 `W-05`* | Medium | `L2/L3` | `server/server.go` | 前后端分离开发模式下 `cors()` 允许头漏掉 `Last-Event-ID` 与 `PATCH` 方法，破坏跨源 SSE 断线续传与 PATCH 更新 | 补齐 `Last-Event-ID` 与 `PATCH` 允许项，同时严守 `TestF48CORSAllowsNoCredentials`（绝不同时下发 `Allow-Credentials` 与 `*`） |
| *伴随 `W-33` 后端* | High *(联动)* | `L1/L2` | `notify/mask.go` | 通知渠道中空字符串 `""` 或空对象 `{}` 可选凭据被 `MaskConfig` 掩码为 `"__masked__"`，导致前端既无法清空凭据又在修改目标 URL 时被后端以 `400` 拒绝 | 在 `MaskConfig` 跳过空可选凭据（同时严格保留 `MaskedValue("") == MaskedPrefix` 基础单测契约），打通前端凭据清空与目标地址修改 |
| *伴随测试卫生* | Hygiene | — | `server/f110_db_test.go` | 未设置 `ARTEX_PG_DSN` 的干净克隆环境直接运行 `go test ./...` 时，`f110OpenDB` 因无数据库实例直接报红而非优雅跳过 | 未配置外部 `ARTEX_PG_DSN` 时统一改为 `t.Skip(...)`，保障干净源码克隆零外部依赖即可跑绿单元与静态门禁 |

</details>

<details><summary>🗄️ 展开查看：R400 全量三层审计 — 数据库 DB / 配置脱敏 / 服务与运维脚本明细</summary>

#### 4.1 数据库 `db/` 与配置脱敏 `config/` 确认缺陷与修复明细（17 项确认：`3 Critical / 14 High`）

| ID | 级别 | 深度 | 源码位置 | 缺陷根因 | 具体修复方案 |
| :--- | :--- | :---: | :--- | :--- | :--- |
| **`B-03`** | **Critical** | `L3` | `db/asset_gate.go`, `db/asset_intercept_match.go` | 畸形 URL（含非法百分号、无方括号 IPv6 字面量或反斜杠分隔符如 `http://127.0.0.1\foo`）触发 `url.Parse` 报错后，因 authority 不含 `%` 跳过手工兜底解析，导致 `AssetGate` 与落库后拦截双双 **Fail-Open** | 抽出统一共享解析器，authority 按 `"/?#\\"` 切分；凡 `url.Parse` 失败或含 `%`/`\` 均执行解码、IP/域名/IDNA 分类（无法提取或非法转义即标 `malformed=true` 拒绝），同时保持干净 URL 单候选不变量 |
| **`B-04`** | **Critical** | `L3` | `db/asset_gate.go`, `db/assets.go` | `AssetGateInput` 未包含 `RecordType`/`RecordValue`，而 `UpsertSubdomain` 将 `RecordValue` 按逗号拆出并附带调用 `UpsertIP` 落库，使子域解析出的被禁内网/元数据 IP 完全绕过资产拦截门禁 | `AssetGateInput` 新增 `RecordType`/`RecordValue`，在 `server/assets.go` 与 `agent/tools_insert.go` 全链路透传，并将拆分后的解析值逐一经 `NormalizeURIHostIP` 与 `AssetGateRules` 严格校验 |
| **`B-07`** | **Critical** | `L2` | `db/task_archives_restore.go`, `db/schema.sql` | 唯一索引 `uq_av2_service_other` 按 `COALESCE(port, 0)` 建键，但冷归档恢复查询 `findArchiveAssetNaturalID` 写成 `AND port = $3`，导致 `port IS NULL` 的非 HTTP 服务资产不满足 `NULL = 0` 却触发 `ON CONFLICT` 冲突，归档永久恢复失败 | 将查询条件修正为 `AND COALESCE(port, 0) = $3`，并新增空端口非 HTTP 服务资产归档与恢复闭环回归测试 |
| **`B-14`** | High | `L2` | `db/task_assets.go` | `AttachAssetsToTask` 将全局已有资产批量挂载至指定任务时，遗漏任务级与全局 `AssetGateRules(taskID)` 校验 | 在事务内执行 `UPDATE assets` 挂载之前强制加载并校验 `AssetGateRules(taskID)` |
| **`B-15`** | High | `L2` | `db/task_scope.go` | `AddAgentScope` 未执行 `AssetGateRules(taskID)` 门禁，且无 CIDR 前缀长度下限（可写入 `0.0.0.0/0` 或 `::/0` 全网范围） | 接入 `AssetGateRules(taskID)` 拦截校验，并强制施加 CIDR 最小前缀下界（IPv4 `≥ /16`、IPv6 `≥ /32`） |
| **`B-16`** | High | `L3` | `db/asset_gate.go`, `db/asset_intercept_match.go` | 存在性 OR 跨字段匹配允许给越界 `url`/`ip` 资产挂上装饰性白名单 `domain`/`bound_domains`，借此走私通过任务 `allow` 白名单规则 | `AssetGateInput` 显式传入资产 `Type`，要求资产的**主目标字段本身**必须命中 `allow` 白名单规则，彻底阻断跨字段白名单走私 |
| **`B-19`** | High | `L2` | `config/config.go` | 文本脱敏正则 `redactJSONKVRe` 遇嵌套 `{}`/`[]`（如 `{"api_key":{"value":"..."}}`）提前截断泄漏内层密钥；`redactDSNUserinfoRe` 在首个 `@` 处截断，数据库密码本身含 `@` 时泄漏密码后半段 | `redactJSONKVText` 升级为括号与转义平衡扫描完整嵌套对象/数组；DSN 用户信息改为按 `/` 或空白前**最后一个 `@`** 切分，同时保持 `f101`/`f109` 零分配快速门控基准测试全绿 |
| **`B-33`** | High | `L3` | `db/spool.go` | 优雅关机触发的 `context.Canceled` 未被识别为可重试中断，被误当永久数据损坏累加 `Tries` 并把有效 `side_checkpoint` 快照隔离进死信目录；且重放循环未逐条检查 `ctx.Err()` | 当 `ctx.Err() != nil \|\| errors.Is(err, context.Canceled)` 时立即中止重放返回、不递增 `Tries` 且绝不隔离文件；重放循环逐条检查 `ctx.Err()` 并透传至 `applyOnce` |
| **`B-34`** | High | `L2/L3` | `db/spool.go` | `recapAndEnforce` 在获取 `q.segMu` 之前调用 `os.Remove` 淘汰文件，与并发追加及后台重放产生竞态；`writeSpoolFile` 在 `os.Rename` 失败分支泄漏 `.tmp-*` 临时文件 | 先在 `q.segMu` 锁内封口活跃段并排除正在重放的段文件后再执行删除；`os.Rename` 失败分支显式清理 `.tmp-*` |
| **`B-35`** | High | `L3` | `db/task_archives_restore.go` | 恢复冷归档任务时，若原 `active_llm_profile_id` 已被删除而任务配置链中仍有存活 `ready` 成员，恢复逻辑直接置空导致任务永久卡死在 `chain_exhausted` | 对齐 `DeleteProfile` 自愈逻辑：自动将配置链中首个存活 `ready` 配置提升为新的 `active_llm_profile_id`（仅当链中无任何存活项时才清空链） |
| **`B-36`** | High | `L1/L2` | `db/db.go` | 初始化过程丢弃 7 处 `GetSetting` 错误；内置 `intercept_rules` 表无名称唯一约束却写 `ON CONFLICT DO NOTHING`，多次重试初始化时产生重复内置拦截规则 | 完整传播全部 `GetSetting`/`SetSetting` 错误；内置 V1/V2 规则种子改为单事务内 `SELECT ... WHERE NOT EXISTS (SELECT 1 FROM intercept_rules WHERE name=$1)` 严格幂等插入 |
| **`B-37`** | High | `L1/L2` | `db/db.go` | `maxOpenConns()` 允许被配置为 `1`（导致 `withSchemaMigrationLock` 占住唯一连接后 `seedBuiltins` 自死锁）；`withSearchPath` 用 `Contains(val, "search_path")` 检查查询参数值恒假；`CREATE DATABASE` 未转义库名标识符且漏判 `23505` 并发建库冲突 | 强制连接池 `maxOpenConns ≥ 2`；修正为检查 `strings.TrimSpace(q.Get("search_path")) != ""`；使用 `pgx.Identifier{dbName}.Sanitize()` 安全转义库名并同时兼容 `23505` 与 `42P04` |
| **`B-38`** | High | `L3` | `db/triggers.go`, `server/scheduler.go` | `TimedOutTasksSince` 按任务创建顺序 `tasks.id > $1` 推进游标，会永久漏掉早先创建但较晚超时的任务；`goalWatermark()` 遇 DB 抖动报错返回零值退化为全表扫描；`fireIntervals` 丢弃 `TouchTriggerFire` 错误 | 改为按 `(timed_out_at, id)` 元组游标追踪超时并去重；`goalWatermark()` 返回 `(..., ok bool)` 失败跳过本轮绝不回退零水位；检查并记录 `TouchTriggerFire` 错误 |
| **`B-39`** | High | `L3` | `db/notification_delivery.go`, `db/notification.go` | 4 处通知投递完成/重试 `UPDATE` 语句缺少 `AND state = 'sending'` 状态并发栅栏；领取查询缺少 `attempts < MaxNotifyAttempts` 上界与 `c.mode = 'digest'` 模式过滤 | 补齐全部 4 处 `AND state = 'sending'` 状态栅栏、最大重试次数上界守卫与 `digest` 汇总模式过滤条件 |
| **`B-40`** | High | `L2` | `db/intercept_detail.go` | `ResolveIntercept` 与 `CompleteIntercept` 直接将原始 `json.Marshal` 字节写入 `$4::jsonb` 未经 `jsonbClean`/`utf8Clean`，工具输出含 NUL 字节时撞 PG `22P05` 导致审批行永久卡在 `awaiting_result` | 两处写入入库前统一执行 `utf8Clean` 与 `jsonbClean(patch)` 清洗 |
| **`B-41`** | High | `L3` | `db/triggers.go` | `NewToolCallsSince` 查询无 `LIMIT` 上限且加载未截断的全量 `activity.detail` 大字段易触发 OOM，同时普通 `LEFT JOIN` 在重复 `tool_use_id` 时产生笛卡尔行放大 | 改用 `LEFT JOIN LATERAL (... ORDER BY id DESC LIMIT 1)` 精确取单行、施加结果集 `LIMIT 200` 及 `left(detail, 8192)` 数据库侧截断 |
| **`B-42`** | High | `L3` | `db/side_questions.go` | `side_question_sessions` 流式高频全量 JSONB 更新引发严重 PostgreSQL TOAST 表膨胀，且 `server_logs`/`notification_*`/`side_question_sessions` 缺乏周期保留期清理 | 对旁路问答会话快照实施节流合并写盘，并新增分批定期保留期清理任务，保障 24h 跨天长跑存储体积可控 |

#### 4.2 后端服务组件、Docker 容器与运维脚本确认缺陷与修复明细（13 项确认 + 1 项伴随修复：`3 Critical / 10 High / 1 Medium`）

| ID | 级别 | 深度 | 源码位置 | 缺陷根因 | 具体修复方案 |
| :--- | :--- | :---: | :--- | :--- | :--- |
| **`B-08`** | **Critical** | `L2` | `evidence/store.go` | `Collect` 垃圾回收在释放 `WithEvidenceTx` 事务后脱离 `blobInstallLock` 无锁删除 `blobs/` 与 `.staging/`，且漏判 `os.IsNotExist`、`waitForBody` 漏刷 `os.Chtimes`，与并发固化证据竞态可**永久误删活跃漏洞流量证据** | `Collect` 逐个 blob 持有分片锁 `blobInstallLock(hash)` 执行二次 `Stat` + 24h 宽限期校验 + 复核 DB 引用计数后再删除并忽略 `os.IsNotExist`；`waitForBody` 命中时刷新 `os.Chtimes` |
| **`B-10`** | **Critical** | `L3` | `Dockerfile`, `Dockerfile.source`, `docker-compose.yml` | 声明单文件卷 `VOLUME ["/app/data", "/app/jwt.key"]` 导致 Docker 引擎在容器首次启动时自动将 `/app/jwt.key` 创建为**空目录**，主进程读取密钥立即报 `EISDIR` 崩溃退出 | 改为独立密钥目录 `ENV ARTEX_KEY_DIR=/app/keys` 与目录卷 `VOLUME ["/app/data", "/app/keys"]`，同步更新 `docker-compose.yml` 持久化卷配置，彻底根除 `EISDIR` |
| **`B-11`** | **Critical** | `L2` | 本地热换装脚本 | 旧版换装检查只要在 `start.bat` 文本中搜到 `%STOP_MARKER%` 字面量就误判停机开关已处于生效状态（即使 `data\.stop` 文件根本不存在），绕过停机换装安全门禁 | 严格区分 `StopSwitchSupported`（脚本支持）与 `StopSwitchArmed`（实测 `data\.stop` 已落盘布防），未布防一律禁止热换装（宿主机专属脚本亦已排除出开源发行包） |
| **`B-18`** | High | `L3` | `mcphttp/client.go` | Streamable HTTP 与 SSE 两套远程 MCP 客户端均未配置 `CheckRedirect`，遇到跨源 `30x` 重定向时会将 `Authorization`、`X-API-Key`、`*-Token`、`*-Secret` 等敏感凭据头原样转发给第三方主机 | 安装共享 `CheckRedirect` 安全钩子，一旦检测到跨源（协议/主机/端口变化）重定向即自动剥离全部认证与敏感凭据请求头 |
| **`B-43`** | High | `L3` | `evidence/store.go` | `WithInstalledSnapshots` 在持有空闲数据库事务 `WithEvidenceTx` 期间执行整批磁盘 blob 写入、`fsync` 与跨连接 `restore()`，大报文场景易撞 PostgreSQL `idle_in_transaction_session_timeout = 60s` 被强杀回滚 | 将磁盘侧 blob 原子写盘与 `fsync` 全部前移至打开 `WithEvidenceTx` 事务之前，使数据库事务仅覆盖毫秒级纯元数据提交 |
| **`B-45`** | High | `L2` | `mcphttp/client.go` | `NewSSE` 在无超时的 `context.Background()` 下先调用 `hc.Do(req)` 阻塞等待响应头、后启动握手定时器，对端挂起即永久卡死；SSE 单行与 `dataBuf` 无界读取；`readSSEEndpoint` 忽略 `event:` 类型字段 | 在发起 `hc.Do(req)` 之前启动握手超时并绑定 `context.AfterFunc(ctx, cancel)`；对 SSE 单行与累计事件缓冲区施加硬上限；严格校验 `event == "endpoint"` |
| **`B-46`** | High | `L2` | `mcphttp/client.go` | `defer` 逆序执行使 `streamDone` 通道早于 `recordStreamErr` 关闭（读取方观测到 `nil` 错误假象）；`legacyMu.Lock()` 不响应 `ctx.Done()`；`Close()` 发送 `DELETE` 无超时且 Streamable HTTP 路径漏调 `CloseIdleConnections()` | 调整 `defer` 注册顺序确保先写入错误再 `close(streamDone)`；互斥锁改用可响应 `ctx.Done()` 的有界信号量；`DELETE` 会话注销绑定 `5s` 超时并无条件回收空闲连接 |
| **`B-47`** | High | `L3` | `traffic/traffic.go` | `Traffic.Close()` 从未关闭内部 `t.proxy` MITM 监听服务（泄漏端口并在 SQLite 关闭后继续触发写库报错）；且代理上游拨号器未接入 `safedial` 云元数据防护 | `Traffic.Close()` 显式调用 `t.proxy.Shutdown(ctx)`（超时兜底 `Close()`）；上游拨号器接入 `safedial.Posture()`（默认 `ModeSensitive` 拦截云元数据 `169.254.169.254` 与未指定地址，兼顾隔离靶场可达性并支持 `ARTEX_EGRESS_STRICT=1` 严格模式） |
| **`B-48`** | High | `L1` | `traffic/traffic.go` | `spill()` 大报文溢写使用非原子 `os.WriteFile`，且忽略非 `IsNotExist` 的 `os.Stat` I/O 错误仍返回 `storedBody{hash: h}`，在索引中留下无法读取的悬空哈希引用 | 统一改用原子写盘 `writeBlobAtomic`；遇到非 `IsNotExist` 的文件系统异常时安全降级保留内联预览而不写入悬空哈希 |
| **`B-49`** | High | `L2` | `traffic/traffic.go` | 两处后台 `t.reaping.Go(...)` 回收闭包遗漏 `defer panicsafe.Recover("traffic")`；`DeleteHost` 的 `host LIKE ?` 未转义 `%`/`_` 通配符（传入 `%` 可误删全库流量）；`RecoverHostDeleteStages` 靠目录猜测提交态 | 两处后台协程补齐 `panicsafe.Recover`；`LIKE` 模式串严格转义 `\`/`%`/`_` 并附 `ESCAPE '\'`；引入显式提交哨兵文件消除崩溃恢复歧义 |
| **`B-50`** | High | `L2` | `selfupdate/stage.go` | 自更新暂存阶段在获取 `swapMu` 互斥锁之前写入校验文件 `p.Sum` 与重命名 `p.New`，与并发 `Rollback()` 产生文件竞态；`download()` 缺少 `io.LimitReader` 体积上限 | 提前获取 `swapMu` 锁完整覆盖暂存校验、落盘与重命名全过程；`download()` 强制施加 `maxDownloadBytes + 1` 流式读取上限 |
| **`B-51`** | High | `L3` | `start.sh`, `start.bat` | 守护脚本收到 `ExitRestart (75)` 正常热重启或 `UPGRADE_MARKER` 升级标记成功清除后，从未将 `upgrade_retries` 计数器归零，导致日后第二次升级若遇坏包将无法正确触发自动回滚计数 | 在 `ExitRestart (75)` 分支及检测到 `UPGRADE_MARKER` 已清除时显式重置 `upgrade_retries = 0` |
| **`B-54`** | High | `L2` | Windows 停机脚本 | PowerShell 5.1 开启 `$ErrorActionPreference = 'Stop'` 时直接调用原生 `pg_ctl` 会因其向 stderr 输出常规状态提示而误抛终止异常，且未对 `-PgDataDir` 做规范化路径解析 | 补齐 `try/catch` 原生命令退出码判据与完整路径规范化（开源发行包同步提供全新的可移植 `scripts/windows/stop-win.ps1` 与 `stop.bat`） |
| *伴随 `B-55`* | Medium *(降级并修复)* | `L3` | `enrich/enrich.go`, `server/manager.go` | 响应体达到上限截断时遗漏 `\|\| truncated` 判据仍写入失真字节长度；`Manager.Close()` 未调用 `m.enrich.Close()`；缺少 `safedial` 拨号防护 | 补齐 `if readErr != nil \|\| truncated` 判断、`m.enrich.Close()` 生命周期回收与 `safedial` 拨号守卫（新增 `enrich/f402_enrich_test.go`） |

</details>

<details><summary>🤖 展开查看：R400 全量三层审计 — Agent 核心 / 辅助包 / 内嵌 Norma 运行时明细（AG / AX / NC / NT）</summary>

#### 5.1 Agent 核心编排与冷图压缩（`AG-01` ~ `AG-06`，6 项确认：`6 High`）

| ID | 级别 | 深度 | 源码位置 | 缺陷根因 | 具体修复方案 |
| :--- | :--- | :---: | :--- | :--- | :--- |
| **`AG-01`** | High | `L1+L2+L3` | `agent/compaction.go` | 当 `majorBackedOff` 退避抑制 `major` 压缩且冷区存在 `≥ 20` 个不可配对孤儿节点时，`needMinor` 恒为 `true` 导致每 60s 静默空跑 5 次全图 DB 查询；且 `minor → major` handoff 分支漏调 `noteMajorNoop`/`clearMajorNoop` | 在 `maintain()` 直接复用已加载冷图预判 `len(g.group(...)) > 0` 根除 60s 静默空转；在 `minor → major` 返回链路完整接入退避布防与清除，同时严格保留全部 4 条 R392–R394 源码守卫锚点 |
| **`AG-02`** | High | `L2+L3` | `agent/tools.go` | 批量写回工具（`record_fact`/`add_intent` 等 6 个工具）在 `0/N` 条目全部失败时仍返回 `IsError=false`，绕过 F243 收尾写回强提醒并导致 F249 失败率观测失明 | 对齐 F199 错误契约：全部成功保持 `IsError=false`；只要存在失败条目即保留已成功 `ids` 并附 `failed`/`hint` 明细返回 `actool.Errorf`（`IsError=true`），覆盖全部 6 个批量写回工具 |
| **`AG-03`** | High | `L2+L3` | `agent/compaction.go`, `server/server_mgmt.go` | `bgContext` 使用 `context.WithoutCancel(ctx)` 使后台冷图压缩完全脱离任务删除/归档/暂停/停机取消屏障，任务已删除后仍可继续后台空烧 LLM 长达 `5m30s` | 改为从任务 `ctx` 派生可取消压缩上下文，追踪 per-`expID` `(cancel, done)` 并暴露 `CancelAndWait`/`Forget` 接入 `waitTaskQuiescent` 与 `StopTask`；任务取消/停机时不再额外授予 30s `commitBudget` |
| **`AG-04`** | High | `L1+L2` | `agent/tools.go` | `graphOverviewData` 自行复制隐藏节点集合计算逻辑但漏加错误保护：当 `loadColdGraph` 因 DB 瞬时抖动失败时 `hotAtRender` 为 `nil`，会将当前任务全部已复活热区事实与意图静默隐藏 | 删除重复脆弱逻辑，统一复用带错误回退保护与 `db.ConnAvailable()` 门控的 `hiddenMembersFor(t.ts)` |
| **`AG-05`** | High | `L1+L2` | `agent/goals.go`, `agent/toolcatalog.go` | `"goals"` 目标拆解 Agent 未经 `AugmentTools` 标准管线装配，绕过数据库工具覆盖/禁用策略、Token 用量计量、Skills/MCP 注入与 `guardPanic` 屏障 | 将 `"goals"` 完整接入 `WithRunInfo` 与 `AugmentTools` 装配管线，同步将 `add_task_scope` 纳入工具目录与幂等迁移，并保护无任务上下文时不误注入任务作用域工具 |
| **`AG-06`** | High | `L1+L2` | `agent/tools.go` | `prove_goal` 丢弃 `Link` 与 `SetNodeState` 落库错误仍向模型返回 `"marked met"` 假成功；`list_findings`/`list_goals`/`recordOneFact` 静默吞掉 DB 错误把数据库故障伪装成“当前无数据” | `prove_goal` 任何写库步骤失败立即返回 `actool.Errorf`；`list_findings`/`list_goals` 成功保持原 JSON 契约、失败显式返回 `IsError=true`；完整记录并上抛边关联错误 |

#### 5.2 辅助子系统 `llmpool` / `stall` / `sidequestion` / `llmrec` / `panicsafe` / `guard`（7 项确认 + 2 项伴随修复：`2 Critical / 5 High / 2 Medium`）

| ID | 级别 | 深度 | 源码位置 | 缺陷根因 | 具体修复方案 |
| :--- | :--- | :---: | :--- | :--- | :--- |
| **`AX-01`** | **Critical** *(F260 开关)* | `L1+L2+L3` | `llmpool/health.go` | 开启 `ARTEX_LLM_CIRCUIT_STABLE > 0` 后，`Pass()` 为支持长周期衰减保留了历史 `Trips > 0`，但 `TripProbe` 仅凭 `Trips > 0` 误判当前处于半开探针态，致使早已恢复健康的配置遭遇单次偶发抖动即越级跳闸 `5m → 30m` | 结合 `AX-03` 在闭合时清零 `OpenUntil`：将半开态精确定义为 `!st.Open() && !st.OpenUntil.IsZero()`（完整兼容重启恢复），已健康闭合的配置重新享有 `softTripAfter=3` 容错阈值 |
| **`AX-02`** | **Critical** *(F260 开关)* | `L1+L2+L3` | `llmpool/health.go` | `Pass()` 每次调用成功都无条件刷新 `LastSuccess = now` 并写库，既使 `stableForget` 实际测量成了“两次请求间的空闲时长”（活跃配置 24h 永不衰减清零），又在每次 LLM 请求成功时触发 PostgreSQL `SaveLLMHealth` UPSERT 写风暴 | 新增单次打标的恢复时间锚点 `RecoveredAt`（仅在跳闸恢复首次 `Pass()` 时记录、后续健康调用不覆写推进），且仅当内存健康状态发生实质跃迁时才持久化写入 PostgreSQL |
| **`AX-03`** | High *(F260 开关)* | `L1+L2+L3` | `llmpool/health.go` | `Pass()` 在 `!forget` 分支漏清零 `st.OpenUntil`，导致已闭合恢复的熔断器仍残留过期的历史打开截止时间戳 | `Pass()` 在持久化前显式执行 `st.OpenUntil = time.Time{}` 清零，仅保留 `Trips`、`LastTrippedAt` 与 `RecoveredAt` 供稳定窗口衰减计算 |
| **`AX-04`** | High | `L1+L2` | `llmpool/pool.go` | `Pool.Complete` 在遇到非故障转移类错误（如调用方主动 `context.Canceled` 或请求参数 `HTTP 400`）时误调 `p.health.Pass(m.ID)`，向熔断器注入虚假健康恢复信号 | 移除非故障转移错误分支中的 `p.health.Pass(m.ID)` 误调用，使 `Pool.Complete` 与 `Pool.Stream` 的健康状态机语义严格一致 |
| **`AX-05`** | High | `L1+L2+L3` | `stall/gate.go` | 新产出 `findings > 0` 重置 `silentSince` 计时起点时漏重置 `lastLevel`，导致任务一旦触发过一次 `ALERT`，后续再次陷入静默时的早期 `WARN` 预警被永久屏蔽 | 在有新产出重置静默窗口时同步重置 `lastLevel = levelNone` 与 `lastEmit`，且当动态基线重算使当前等级低于 `lastLevel` 时同步下调状态 |
| **`AX-06`** | High | `L1+L2+L3` | `sidequestion/context.go` | `/btw` 旁路问答压缩历史快照 `compactSnapshot` 时直接 `json.Marshal(base[:start])`，将多兆字节的 `BlockImage.Data` 原始 Base64 一并塞入摘要请求，导致含大图会话的旁路问答必现上下文超限硬失败 | 对 `base[:start]` 历史前缀做深拷贝后递归剥离全部 `BlockImage.Data`（含 `tool_result` 嵌套图像块）并替换为轻量占位文本再生成摘要，同时确保尾部保留轮次的原始图片与主会话快照毫发无损 |
| **`AX-07`** | High | `L1+L2+L3` | `llmrec/capture.go`, `db/commands.go` | LLM 原始请求/响应录制按裸字节偏移截断会切裂中文等多字节 UTF-8 字符（且 `SetRequest` 子切片直接引用原缓冲钉住 `32 MiB` 堆内存）；`InsertLLMRecord` 漏做 `utf8Clean` 触发 PG `22021` 编码错误静默丢行 | 截断位置统一回退对齐 `utf8.RuneStart` 合法字符边界并用 `strings.Clone` 断开底层大数组引用；`InsertLLMRecord` 对全部入库文本列统一执行 `utf8Clean` |
| *伴随 `AX-13`* | Medium | `L1` | `panicsafe/panicsafe.go` | `RecoverThen` 先执行清理回调 `then(r)` 再调 `report` 打印日志，一旦回调函数自身再次触发 panic，原始根因 panic 值与调用堆栈将彻底丢失 | 调整执行顺序为先调用 `report(component, r)` 完整记录原始 panic 现场与堆栈，再在独立保护下执行 `then(r)`（`panicsafe/f402_recoverthen_test.go`） |
| *伴随 `AX-14`* | Medium | `L2` | `guard/guard.go` | `applyIntercept` 在任务 `ctx` 已取消时仍发起 LLM 兜底审批 `Judge`，并将上下文取消报错按默认 `FailAction` 折算成 `"allowed"` 放行写入失真审计记录 | 入口前置检查 `ctx.Err() != nil` 立即拒绝返回，绝不在已取消上下文上触发兜底模型裁判或写入假放行审计行（`guard/f402_guard_test.go`） |

#### 5.3 内嵌 `third_party/norma` 核心与工具运行时（12 项确认 + 1 项伴随修复：`12 High / 1 Medium`）

| ID | 级别 | 深度 | 源码位置 | 缺陷根因 | 具体修复方案 |
| :--- | :--- | :---: | :--- | :--- | :--- |
| **`NC-01`** | High | `L1+L2` | `third_party/norma/transcript/transcript.go` | `syncWarned` 去重标志在第 2+ 次发生“写入成功但 `fsync` 失败”时缺少早退分支，仍落入底部 `report(...)` 触发每写一条消息打一行 `log.Printf` 的日志风暴 | 引入显式 `announce` 布尔门控仅在首次 `sync` 告警时触发 `report`，同时完整保留 UUID 链正常推进与写入错误/刷盘错误独立告警额度不变量 |
| **`NC-02`** | High | `L2+L3` | `third_party/norma/llm/turnimages.go` | `lastUserText` 仅检查会话末尾最后一条 `RoleUser` 消息；当对话进入第 2+ 轮经历任意工具调用后，末尾 `RoleUser` 变为纯 `[BlockToolResult]`（无用户文本块），导致首轮上传的对话图片在 Turn 2+ 被全部静默丢弃 *(同步自动闭合 `NN-05`)* | 改为逆向扫描最近一条 `BlockText` 命中已上传附件路径的 `RoleUser` 消息（`targetIdx`）并将图像像素块或降级提示精准挂载至该消息，打通跨工具多轮连续识图 |
| **`NC-03`** | High | `L2` | `third_party/norma/llm/openai.go` | OpenAI Chat 适配器在转换含图片的并行 `BlockToolResult` 时就地插入合成 `role:"user"` 图片消息，将同一轮 `assistant.tool_calls` 对应的连续 `role:"tool"` 响应拆断，触发 OpenAI 及兼容网关永久 `HTTP 400` | 将工具返回产生的合成图片消息暂存至 `toolImgMsgs` 队列，待同一条消息内全部 `role:"tool"` 响应连续输出完毕后再紧随其后统一追加，并完整保留 `ImageForToolCall` 关联标识 |
| **`NC-04`** | High | `L1+L2` | `third_party/norma/safedial/safedial.go` | 无端口方括号 IPv6 字面量（如 `[::ffff:169.254.169.254]`、`[::]`）与带网卡 Zone ID 的 IPv6（`[fe80::1%25eth0]`）令 `SplitHostPort` 与 `net.ParseIP` 双双返回空，在配置上游 HTTP 代理模式下可绕过 `CheckTarget` SSRF 门禁 | 剥离首尾方括号并改用标准库 `netip.ParseAddr`（原生支持 `%zone` 解析与 IPv4-mapped IPv6 识别），提取底层字节交由 `Blocked(net.IP(addr.AsSlice()), m)` 严格拦截 |
| **`NC-05`** | High | `L2+L3` | `third_party/norma/llm/anthropic.go` | `anthropicProvider.Stream` 仅在建流 `doStream` 失败时调用 `noteVisionOutcome`，遗漏流正常结束 `io.EOF`、流读取错误 `serr` 与 SSE 解析错误 `perr` 三条路径，导致 Anthropic 协议下视觉能力探测学习与 24h 衰减自愈停摆 | 在正常读毕 `io.EOF`、`serr` 与 `perr` 三处完整补齐 `noteVisionOutcome` 上报（且在调用方主动提前 `break` 中断流时不误标成功） |
| **`NC-06`** | High | `L2` | `third_party/norma/harness/streaming.go`, `query.go` | 外部消费者在 `awaitInterruptGrace` 宽限等待或 `drainAbandonedExec` 排空期间提前终止 range 循环时，内部继续产出事件触发 Go `iter.Seq2` 双重 `yield` 运行时 panic，且被 `inYield` 二次抛出无法恢复 | 新增迭代器级 `l.stopped` 状态位在 `emit`/`finish`/`recover` 统一门控；`awaitInterruptGrace` 与 `drainAbandonedExec` 返回消费者存活布尔值，已退出时立即停止后续产出与被动压缩 |
| **`NC-07`** | High | `L2+L3` | `third_party/norma/harness/tools.go`, `streaming.go` | 并发执行的工具 goroutine 直接读取循环共享可变字段 `l.toolCtx` 而非入队时绑定的快照 `e.toolCtx`，与收尾阶段 `boundSettleTools`/`bindToolDeadline` 改写 `l.toolCtx` 形成数据竞态与超时串味 | 将入队快照 `e.toolCtx` 作为显式参数逐层透传经 `execOne → execOneUnsafe → t.Call`，彻底消除对可变结构体字段的并发读取 |
| **`NC-08`** | High | `L3` | `third_party/norma/harness/query.go` | 收尾结算窗口（`l.settling == true`）内若触发被动上下文压缩重试，循环重调 `bindToolDeadline()` 会用早已耗尽的外层 `MaxDuration` 覆盖仍存活的收尾宽限时间；且 `drainAbandonedExec` 误调了错误的 timer cancel | 在 `l.settling == true` 期间改为按单调剩余预算 `settleStart + settleGraceUsed` 重绑收尾工具上下文，严守 F262 绝对截止时间不延长、不误砍契约，并修复独立 timer cancel |
| *伴随 `NC-09`* | Medium | `L1+L2` | `third_party/norma/llm/vision.go` | `visionTransitionLine` 状态跃迁日志虽对第 3 参数端点做了脱敏，但第 1 参数直接输出了含原始 URL 的注册表 `key`（`BaseURL\|Model`），可能泄漏自定义网关 URL 中的 `user:pass@` 或查询串密钥 | 对第 1 参数的端点部分同样强制执行 `redactVisionEndpoint` 脱敏，并消除并发日志捕获测试的时序盲区 |
| **`NT-01`** | High | `L2` | `third_party/norma/tool/bash.go` | F265 MSYS 路径核心目录保护正则 `f265MsysTk` 误加了 `^...$` 整行锚定，导致任何前面带 `rm -rf` 等命令动词的真实 Shell 语句均无法匹配，该保护分支在 `ModeBypass` 下 100% 退化为死代码 | 移除错误的整行锚定，改为精确词边界正则 `(?:^\|[\s"'(])/([A-Za-z])/([^\s"';\|&<>(),\[\]]*)`，精准拦截 `rm -rf /<drive>/...` 高危删除且不误伤 `/tmp/...` 正常临时路径 |
| **`NT-02`** | High | `L3` | `third_party/norma/tool/deferred.go` | 延迟加载工具入口 `ExecuteExtraTool` 硬编码 `permission.Allowed()` 并直接调用 `t.Call`，完全绕过 MCP/扩展工具的 `CheckPermissions`、`Disallowed` 禁用表、`Settlement.DisabledTools` 收尾禁表以及 `guard.Guard` 安全拦截审批钩子 | `unlock == nil` 时严格 Fail-Closed，并将内部目标 `(ToolName, params)` 完整路由通过权限校验、禁用名单、收尾禁表与 `PreToolUse`/`PostToolUse` 拦截器全管线 |
| **`NT-03`** | High | `L3` | `third_party/norma/tool/task.go`, `bash.go` | 前台托管 `Bash` 先在内存截断为 `30 KB` 再调用 `Forget` 删掉磁盘完整输出文件，导致上层 `Capture` 溢出保护永远拿不到完整原文；且 `tailFile` 使用无界 `io.ReadAll` | `tailFile` 改用 `io.LimitReader` 有界读取并保持原提示格式；`runBashManaged` 在调用 `Forget` 清理前先将超长完整输出文件安全转存至 `tc.OutputDir` 供按需回查 |
| **`NT-04`** | High | `L3` | `third_party/norma/tool/helpers.go` (+4 处) | `Capture` 输出截断及 `task`/`files`/`webfetch`/`shell_session` 共 5 处字符串切片直接按原始字节下标截断，在中文等多字节 UTF-8 文本中间切出非法半截乱码字节 | 前缀截断统一改用 `runeFloor`、尾部切片改用跳过 UTF-8 续字节的 `runeCeil`，并在 `shell_session` 保障极小窗口至少推进 1 个完整 rune 绝不死循环 |

#### 5.4 Batch 54 新增专项回归测试套件（24 份 `f402_*_test.go`）

Batch 54 为上述全部后端、数据库、服务组件、Agent 与内嵌 `norma` 修复同步落地了 **24 份独立防回归测试文件**（均在仓库源码树中可直接运行核验）：

- **Server / API / 启动与通知掩码（4 份）**：`cmd/artex/f402_prebind_test.go` · `server/f402_api_fixes_test.go` · `server/f402_core_fixes_test.go` · `notify/f402_mask_empty_test.go`
- **数据库门禁、可靠性与配置脱敏（3 份）**：`db/f402_asset_gate_test.go` · `db/f402_reliability_test.go` · `config/f402_redaction_test.go`
- **证据库、流量代理、MCP、自更新与富化服务（5 份）**：`evidence/f402_evidence_test.go` · `traffic/f402_traffic_test.go` · `mcphttp/f402_mcphttp_test.go` · `selfupdate/f402_selfupdate_test.go` · `enrich/f402_enrich_test.go`
- **Agent 核心与辅助子系统（7 份）**：`agent/f402_agent_fixes_test.go` · `llmpool/f402_health_pool_test.go` · `llmrec/f402_capture_utf8_test.go` · `sidequestion/f402_context_image_test.go` · `stall/f402_gate_test.go` · `panicsafe/f402_recoverthen_test.go` · `guard/f402_guard_test.go`
- **内嵌 `third_party/norma` 运行时（5 份）**：`third_party/norma/harness/f402_harness_fixes_test.go` · `third_party/norma/llm/f402_multimodal_vision_test.go` · `third_party/norma/safedial/f402_ipv6_target_test.go` · `third_party/norma/tool/f402_tool_fixes_test.go` · `third_party/norma/transcript/f402_sync_warned_test.go`

</details>

<details><summary>🖥️ 展开查看：R400 全量三层审计 — Web 前端确认缺陷与修复明细（W-01 ~ W-65）</summary>

> 本表收录 R400（Batch 54）在 `web/src/**`（`193 / 193` 生产文件 100.0% 覆盖）确认并闭环修复的 **全部 31 项前端高危/严重缺陷**（`1 Critical / 30 High`，其中带 `*` 标注的 **10 项**为早期性能优化批次引入的依赖/偏移/守卫回归）以及 **3 项前端伴随修复**（另有跨端项 `W-05` 见后端表）。

| ID | 级别 | 深度 | 源码位置 | 缺陷根因 | 具体修复方案 |
| :--- | :--- | :---: | :--- | :--- | :--- |
| **`W-01`**`*` | **Critical** | `L1` | `web/src/app/(main)/function/assets/page.tsx` | 清理依赖告警时误将 `page` 加入调用 `setPage(0)` 的 `useEffect` 依赖数组，导致资产中心全部 6 个资产页签每次点击翻页瞬间被重置回第 1 页 | 拆分为两个职责正交的 effect：`[tab, size, query]` 变更时重置 `setPage(0)`；`[tab, size, query, page]` 变更时仅清空当前页多选集合 `selected` |
| **`W-02`** | High | `L2/L3` | `web/src/lib/api.ts`, `server/auth.go` | 登录页输错密码或已登录用户在设置页修改密码输错旧密码时后端返回 `HTTP 401`，全局 `http()` 拦截器无条件清除本地 JWT 并强制整页刷新跳转 `/login` | `http()` 新增 `skipAuthRedirect` 精细控制选项，对登录鉴权及修改密码接口禁用无条件清令牌与硬跳转，精准就地渲染密码错误提示 |
| **`W-03`**`*` | High | `L2/L3` | `use-side-questions.ts`, `sessions-tab.tsx`, `update-card.tsx` | 4 个 SSE 实时流客户端中有 3 个在断线重连阈值后请求**免鉴权**的 `/api/health` 探测登录态，JWT 过期失效后仍永远收到 `200 OK`，陷入无限静默重连死循环 | 统一改为通过 `http()` 请求对应轻量级**受鉴权保护**端点（`/tasks/{id}/chat/status`、`/update/check`、`/stats`），令牌失效收到 `401` 时立即关闭 `EventSource` 并引导重新登录 |
| **`W-04`** | High | `L2/L3` | `web/src/lib/api.ts` | 文件下载、上传与归档导入导出等 9 个接口直接使用裸 `fetch()` 绕过 `http()`，缺失安全存储读取、`401` 统一跳转、超时控制与结构化错误解析，且下载后立即调用 `URL.revokeObjectURL` 存在浏览器未开始落盘即失效竞态 | 抽取统一底层封装 `rawFetch` 注入异常安全令牌读取、`401` 处理与默认超时（大体积归档上传/下载显式走 `httpNoTimeout`），并将 `URL.revokeObjectURL` 延迟 `1000ms` 释放 |
| **`W-06`** | High | `L2` | `web/src/lib/api.ts` | Skill 名称/文件路径、资产类型、Agent 键与自定义工具键直接模板拼接进请求 URL 未经 `encodeURIComponent`，名称含 `#`、`?`、`%` 或空格时引发 URL 截断或错删/错改目标 | 单段路径参数全部强制执行 `encodeURIComponent`；多段相对路径按 `/` 拆分逐段编码后再拼接，兼顾特殊字符安全与后端路由匹配 |
| **`W-07`**`*` | High | `L1/L3` | `web/src/lib/sort-preference.ts` | Effect 1 在切换列表页签时同步改写 `hydratedKeyRef.current = key`，导致同一次 React 提交周期内 Effect 2 把旧页签 `keyA` 的排序列配置覆盖写入新页签 `keyB` 的 `localStorage` 槽位 | 将 `{ key, preference, hydrated }` 合并为单一原子 `useState` 状态对象，严格限制仅当 `state.hydrated && state.key === key` 时才触发持久化写入 |
| **`W-08`** | High | `L2/L3` | `web/src/app/(main)/chat/page.tsx` | 打开正在生成中的独立会话时，增量消息轮询早于首次 `conversationHistory` 历史拉取完成并锚定游标之前即抢跑启动，导致历史尾部与增量首帧之间出现永久消息缺口 | 将增量轮询 Effect 严格门控于 `historyLoaded === true` 游标锚定完成之后再启动（`.catch()` 分支同样置位确保异常后可自愈重试） |
| **`W-09`** | High | `L1/L3` | `sessions-tab.tsx` | 任务会话页首次引导请求若因网络抖动失败则从未建立 `EventSource`，此后用户点击界面“重试”按钮仅重拉单个子会话数据，永远不会重新执行引导与建立实时 SSE 连接 | 新增 `bootAttempt` 状态计数器纳入引导 effect 依赖，当检测到当前无活跃 `esRef` 连接时点击重试即递增 `bootAttempt` 完整重建引导与 SSE 流 |
| **`W-10`** | High | `L3` | `sessions-tab.tsx` | 尚未点开的冷 Worker 会话在后台收到 SSE 实时计费帧 `accountingItems` 时直接推入 `cur.items`，污染了 `earliestSeq` 最小序号，导致用户首次点开该 Worker 时永久跳过中间整段执行历史 | 将未加载会话的实时 Token 用量分离存储至独立 `liveUsage` 字段（不混入消息序列），并在 `hasMore === true` 分页拉取时剔除早于首帧窗口的残留占位项 |
| **`W-11`** | High | `L1/L2/L3` | `sessions-tab.tsx`, `transcript.tsx` | `<Transcript>` 组件切换子会话时未绑定唯一 `key` 残留上一 Worker 折叠与滚动状态；每次点开 Worker 合成意图首帧发送非法 `activity/-1` 请求；`InterceptCard` 切换 `pendingId` 时未重置审批按钮状态 | 为 `<Transcript>` 显式绑定 ``key={`${taskId}:${activeKey}`}``；为合成意图说明帧直接内联填充 `detail` 并拦截 `seq < 0` 请求；`InterceptCard`/`ToolBlock`/`MessageBlock` 随目标 ID 变化完整重置内部状态 |
| **`W-12`**`*` | High | `L1/L3` | `sessions-tab.tsx` | `loadSession("system")` 的 `.catch()` 分支缺少 `taskIDRef` 当前任务校验，且 3 处 `.finally()` 无条件执行 `loadingKeysRef.delete`，在跨任务切换或 React StrictMode 双挂载下误清活跃请求的加载锁 | 补齐 `taskIDRef.current !== taskId` 门控，且仅在当前任务 ID 与本次请求唯一 token 双重匹配时才释放 `loadingKeysRef` 对应键 |
| **`W-13`** | High | `L1/L3` | `sessions-tab.tsx` | `send`、`sendWorkerChat`、`createMainSession`、`controlWorker` 四个写操作缺少闭包快照 `forTask`/`forIntent` 守卫，慢请求返回时若用户已切走任务或 Worker 会跨上下文污染输入框草稿与会话提示 | 在发起操作瞬间闭包捕获 `forTask` 与 `forIntent`，全部 `.then`/`.catch`/`.finally` 回调仅在目标仍为当前活跃任务与子会话时才允许改写 UI 状态 |
| **`W-14`** | High | `L1/L3` | `sessions-tab.tsx` | `intentsPage` 的 5s 定时轮询缺少单调请求序号守卫，且乐观更新 `patchIntentState` 漏同步更新 `firstIntentsRef` 缓存，导致刚刚停止或删除的 Worker 被迟到的旧轮询响应“诈尸”复活 | 新增单调递增 `intentsPollSeqRef`（每次轮询与用户控制操作均递增使在途旧响应失效），并在 `patchIntentState` 中同步更新 `firstIntentsRef` |
| **`W-15`** | High | `L1/L3` | `tasks/detail/page.tsx` | `taskLoadInFlight` 仅按任务 `id` 简单去重，导致编辑任务保存后的 `onUpdated` 刷新被静默丢弃，并在 `A → B → A` 快速切换时卡住旧状态；`interceptPendingCount` 切任务不归零；`togglePause` 缺防重入锁 | 改用单调递增 `loadSeqRef` + `force` 强制刷新模式；切换任务立即清零 `interceptPendingCount` 并校验序号；`togglePause` 增加 `toggling` 互斥锁与当前 `idRef` 校验 |
| **`W-16`** | High | `L1/L2/L3` | `tasks/page.tsx` | 任务列表搜索框未防抖且无请求序号守卫致乱序旧响应覆写新结果、后台轮询报错狂弹 Toast；归档恢复进入 `restore_failed` 后未移出跟踪集合触发无限 2s 轮询；重试恢复漏加入 `pendingRestoreIDs` 且重复渲染两个恢复按钮 | 增加搜索输入防抖 + 单调序号/组件存活/页面可见性三重守卫（后台静默轮询错误）；非恢复进行中状态立即移出 `pendingRestoreIDs`；重试操作正确登记跟踪、加单行防重入锁并合并消除重复按钮 |
| **`W-18`** | High | `L1/L3` | `overview-tab.tsx` | 任务总览页 4 路 3s 定时轮询均无序号与任务 ID 守卫，经常将用户刚执行的乐观删除覆写打回并跨任务串台；任务级拦截规则开关允许快速连点并发撕裂；多处提交按钮缺 `busy` 防重入 | 为全部 4 路轮询分别建立独立单调序号 `ref` + `taskId`/卸载守卫，任何本地增删改立即递增序号作废在途旧包；规则启停开关按行串行锁定；补齐全部表单提交 `busy` 守卫 |
| **`W-19`**`*` | High | `L1/L2` | `workspace/page.tsx` | 文件保存回调内声明局部变量 `const path = edit.file.path` 遮蔽了外层当前目录状态变量 `path`，导致每次保存文件后调用 `load(path)` 实际把**文件路径**当目录请求列表，必现 `HTTP 400 "不是目录"` | 将局部变量重命名为 `filePath`，保存成功后传入最新目录引用 `pathRef.current` 刷新列表，并在入口增加 `if (edit.saving) return;` 防重入 |
| **`W-20`**`*` | High | `L1/L2/L3` | `traffic-evidence-viewer.tsx` | 校验分段拉取连续性时将后端返回的 **UTF-8 字节偏移** `next.offset` 与前端 JS 字符串的 **UTF-16 码元长度** `content.length` 直接画等号比对，导致凡含中文或非 ASCII 字节的 HTTP 报文点击“加载更多正文”瞬间清空已加载前缀 | 修正为与上一页记录的后端字节游标 `current[side].next_offset` 精确比对（不匹配时安全保留原内容绝不清空），并引入 `sessionGenRef` 在切换流量证据绑定时完整重置分页态 |
| **`W-21`**`*` | High | `L1/L3` | `finding-retest-panel.tsx` | 复测状态轮询依赖 `error` 状态变化驱动下一次调度，当后端连续两次返回完全相同的瞬态错误文本时，React `Object.is` 判定状态未变跳过重渲染，导致复测进度轮询**永久停摆** | 改为在 `finally` 块中递增受 `requestSeq` 保护的 `pollTick` 计数器驱动下一轮定时轮询，并在切换 `findingId` 时完整重置面板状态 |
| **`W-22`**`*` | High | `L1/L3` | `task-template-controls.tsx` | 模板选择器在 `selectTemplate`/`startNew`/`updateDraft`/`patchDraft` 时从未推进 `opSeqOf`/`opTargetID`，致使陈旧响应守卫形同虚设，用户切换模板或正在输入草稿时会被上一模板迟到的保存结果静默覆盖 | 引入随每次切换、新建、编辑与开窗单调递增的 `draftVersionRef` 配合 `selectedIDRef` 双重校验，并在删除请求进行期间锁定确认弹窗防止中途切走 |
| **`W-23`**`*` | High | `L1/L3` | `findings/detail/page.tsx` | 复测或绑定流量更新回调触发 `load()` 时无条件执行 `setFinding(null)`，导致整个漏洞详情页瞬间卸载白屏闪烁并丢失滚动位置；乐观状态更新失败回滚时未校验 `cur.id === finding.id`；`!id` 空参数时残留旧漏洞内容 | 拆分 `load(reset: boolean)` 支持就地静默热刷新（仅在切换不同漏洞 ID 时骨架屏重置）；`!id` 时立即清空旧数据；两处错误回滚严格校验漏洞 ID 一致 |
| **`W-24`** | High | `L1/L3` | `findings/page.tsx` | 用户切换 `assetScope` 或过滤条件时被 `if (!flatStateRef.current.loading)` 条件误拦截直接丢弃新筛选请求，叠加 `"asset"` 按资产树视图无周期轮询兜底，导致列表定格在旧筛选结果永久不更新 | 将筛选条件变更触发的主动加载与后台周期轮询解耦：条件变更始终立即发起新请求并由单调 `flatRequest.current` 淘汰旧响应，`!loading` 防叠包仅作用于 5s 后台轮询 |
| **`W-25`** | High | `L1/L3` | `agent-editor.tsx` | `AgentEditor.reload` 与 `AgentTriggersTab.reload` 均缺乏请求序号守卫，快速从 Agent A 切换到 Agent B 时，Agent A 迟到的慢响应会覆写 Agent B 的提示词编辑器并在用户点击保存时写串数据库 | 两个组件均引入单调递增 `reqSeqRef`（重载与 effect cleanup 同步递增失效旧包），并在切换 `agentKey` 瞬间立即重置提示词预览、历史版本、diff 视图与触发器编辑态 |
| **`W-27`**`*` | High | `L1` | `system/settings/page.tsx` | 系统设置页初始拉取配置失败后，`.finally(() => setLoaded(true))` 依然将默认空表单解锁为可编辑保存态，用户若点击保存会将系统真实全局配置重置覆盖为前端硬编码默认值 | 将 `setLoaded(true)` 严格移入 `.then()` 成功回调内；初始加载失败时保持表单只读锁定，并渲染带一键“重试”按钮的醒目错误提示横幅 |
| **`W-28`** | High | `L1/L3` | `system/settings/_components/update-card.tsx` | 在线更新进度 `EventSource` 在 `es.onerror` 首次触发瞬态网络抖动时立即强制关闭连接且漏重置 `busy` 与 `esRef`，既将更新面板永久锁死，又令预设的 `SSE_PROBE_AFTER_RETRIES` 重试逻辑成为死代码 | 允许 `EventSource` 在重试阈值内自动恢复连接（达到阈值后按 `W-03` 探测受保护端点）；确认进入终态失败时干净关闭清理 `esRef`、重置 `busy=false` 与 `progress=null` 并展示错误详情 |
| **`W-29`** | High | `L1/L3` | `system/settings/_components/update-card.tsx` | 热重启等待新版本上线 `waitForNewVersion` 超时退出分支仅调用了 `setRestarting(false)` 而遗漏 `setBusy(false)`，导致超时后更新进度条悬停且“检查更新 / 回滚”按钮被永久禁用 | 在重启等待超时收尾分支同步执行 `setBusy(false)` 与 `setProgress(null)`，恢复操作按钮可用性 |
| **`W-30`** | High | `L1/L3` | `system/mcp/page.tsx` | MCP 管理页中 `openAdd`/`loadTools` 与手动 `refreshTools` 共用同一个 `toolsReqRef` 序号引用，一方发起新请求使另一方序号失效退回时未联动清除对方的 `refreshing` 或 `toolsLoading` 布尔位，导致旋转加载图标永久卡死 | 当发起新请求递增共享序号使旧请求作废时，同步复位关联的加载状态标志，彻底消除双布尔位互锁 |
| **`W-31`** | High | `L1/L3` | `system/logs/page.tsx` | 系统日志页向上滚动加载更早历史 `loadOlderHistory` 时，将 `[...older, ...prev]` 拼接后却调用 `.slice(-MAX_LINES)` 从**数组尾部**截留最新行，导致缓冲区满 `5,000` 行后新拉取的更早历史被 100% 当场裁掉 | 向上回溯历史分页时改为从顶部保留 `deduped.slice(0, MAX_LINES)`，并在用户上滚翻阅历史期间自动暂停底部实时流尾随改写，防止实时新日志冲走正在阅读的历史页 |
| **`W-32`** | High | `L2/L3` | `system/logs/page.tsx`, `server/logsink.go` | 后端实例重启或热升级后内存日志序号 `seq` 从 `1` 重新计数，前端仅按裸 `seq` 集合去重会把重启后序号小于旧高水位的新日志全部静默当成重复帧丢弃 | 后端日志帧新增实例启动纪元标识 `epoch`，前端升级为按 `${epoch}:${seq}` 与持久化 `db_id` 联合去重及生成 React 行 `key`，跨后端重启无缝续接实时日志 |
| **`W-33`** | High | `L1/L2` | `system/notify/*`, `notify/mask.go` | 通知推送渠道中未填写的可选凭据字段在保存回显后变成掩码哨兵 `"__masked__"`，用户既无法清空已保存的旧密钥，又在仅修改 Webhook/SMTP 目标地址时被后端防凭据盗用规则判定“未显式表态”报 `HTTP 400` | 前后端协同修复：后端 `MaskConfig` 不再对空凭据打掩码；前端对未掩码及用户主动清空的字段显式提交 `""`/`{}`，并为已保存非空掩码凭据提供直观的“清除已保存凭据”交互 |
| **`W-34`** | High | `L1/L3` | `system/skills/page.tsx` | 在线 Skills 编辑器中 `readSkillFile`、`skillUsage` 与 `saveFile` 缺少取消及目标快照校验，从文件 A 快速切至文件 B 时，文件 A 迟到的读取响应会覆盖编辑器中的文件 B 并在保存时写坏磁盘上的文件 B | 为文件读取与用量查询 effect 增加 `cancelled` 清理守卫并在切换文件瞬间清空旧缓冲；`saveFile` 捕获发起瞬间的 `{ skill, path }` 快照，仅在完成时仍匹配当前打开文件才允许清除 `dirty` 标记 |
| *伴随 `W-17`* | Medium | `L1` | `tasks/page.tsx` | 任务列表删除/置顶操作失败弹出错误 Toast 后再次向上 `throw` 异常，在浏览器控制台产生未捕获 Promise Rejection | 在三处弹窗异步确认回调外层补齐安全异常收敛，消除已提示错误的二次未捕获抛出 |
| *伴随 `W-26`* | Medium | `L1` | `traffic/page.tsx` | 流量列表删除操作仅在 `"all"` 清空全部模式下弹错误提示，`"filter"` 按条件删除与 `"selected"` 批量勾选删除失败时完全静默，且删除请求期间缺少防重入锁窗 | 三种删除模式统一接入失败错误 Toast 提示，新增 `deleting` 防重入状态并在删除执行期间锁定确认弹窗 |
| *伴随 `W-65`* | Medium | `L1` | `web/src/components/ui/chart.tsx` | 图表基础组件 `ChartStyle` 使用 `<style dangerouslySetInnerHTML>` 注入主题颜色变量时未校验 `id` 与 `config` 键名格式，若未来传入动态不可信配置存在潜在 CSS/HTML 注入面 | 对图表 `id` 与配置 `key` 强制执行 `/^[a-zA-Z0-9_-]+$/` 严格字符白名单过滤，并拒绝任何包含 `<` 或 `>` 字符的 `color` 值 |

</details>

<details><summary>📋 展开查看：透明说明 — 降级/延后项（实验性 NOA 等 16 项）与工程防回归铁律</summary>

#### 7.1 透明披露：R400 交叉复核中的 16 项降级 / 延后项逐条清单（0 隐瞒、0 误报）

在 R400 三层审计进入两轮独立源码交叉核验的 **`124` 项**高优先级发现中，除确认并立即修复的 **`108` 项**外，其余 **`16` 项**同样经逐行核实确认为真实代码问题（审计误报率 **`0%`**），并按实际生产可达性与开源发行边界做出如下透明定性与处置（其中 **5 项**亦已顺带闭合）：

| # | 审计编号 | 所属模块与位置 | 核验问题机制与影响定性 | 当前生产风险与透明处置状态 |
| :-: | :--- | :--- | :--- | :--- |
| 1 | **`NN-01`** | `third_party/norma/noa/prune.go` | 实验性 NOA 裁剪工具对时可能拆断并行工具调用邻接关系或残留孤立推理块触发上游 `HTTP 400` | **零默认生产影响（明确延后）**：受系统开关 `settings.noa_compaction = false` 严格**默认关闭**，生产默认采用成熟的冷图摘要压缩引擎（`agent/compaction.go`），完全不执行 `noa` 代码路径；已列入 NOA 脱离实验态前的必修准入清单 |
| 2 | **`NN-02`** | `third_party/norma/noa/hideconsumed.go` | 实验性 NOA 隐藏已消费块后可能留下仅含 thinking 块的裸 assistant 轮次导致上游 `400` | 同上（`settings.noa_compaction = false` 默认关闭，列入 NOA 转正前置加固清单） |
| 3 | **`NN-03`** | `third_party/norma/noa/` | 实验性 NOA 紧急截断分支可能覆写已归档的原始块正文 | 同上（默认关闭，列入 NOA 转正前置加固清单） |
| 4 | **`NN-04`** | `third_party/norma/noa/` | 实验性 NOA 预算估算漏计内联图片 Token 成本，可能导致 T1 压缩提醒阈值计算失真 | 同上（默认关闭，列入 NOA 转正前置加固清单） |
| 5 | **`NN-05`** | `third_party/norma/noa/` & `llm/turnimages.go` | 实验性 NOA 在会话尾部注入系统提醒消息后遮蔽了首轮带附件路径的用户消息，导致图片无法挂载 | **已自动顺带闭合**：随 Batch 54 `NC-02`（`turnimages.go` 升级为逆向扫描最近一条命中附件路径的 `RoleUser` 消息）从底层一并根治 |
| 6 | **`NN-06`** | `third_party/norma/noa/` | 实验性 NOA 并发触发 `Compress` 时存在块分区边界重叠违约风险 | **零默认生产影响（明确延后）**：`settings.noa_compaction = false` 默认关闭，列入 NOA 转正前置加固清单 |
| 7 | **`NN-07`** | `third_party/norma/noa/` | 实验性 NOA `RebuildStateFromLog` 遇到部分提交日志批次时可能引起后续 `BlockID` 编号漂移 | 同上（默认关闭，列入 NOA 转正前置加固清单） |
| 8 | **`NN-08`** | `third_party/norma/noa/` | 实验性 NOA 窗口计算硬编码 `200K` 上限而未读取模型实际上下文窗口配置 | 同上（默认关闭，列入 NOA 转正前置加固清单） |
| 9 | **`NN-09`** | `third_party/norma/noa/` | 实验性 NOA `Compactor.Reactive` 探测分支存在视图副作用与尝试次数双计问题 | 同上（默认关闭，列入 NOA 转正前置加固清单） |
| 10 | **`B-44`** | 本地运维脚本 `pg-hba-harden.sh` | 宿主机加固脚本异常回滚分支可能误选备份文件名 | **降级为 Medium（已隔离出发行包）**：属早期内部宿主机运维辅助脚本，不进入 `artex-continue` 开源源码树与任何平台发行包 |
| 11 | **`B-52`** | 本地运维脚本 `pg-preflight.ps1` | 宿主机预检脚本解析多段配置时存在提前退出分支 | **降级为 Medium（已隔离出发行包）**：属内部宿主机预检脚本，已排除出开源仓库，Windows 原生部署统一由全新编写并全量审计的 `scripts/windows/*.ps1` 替代 |
| 12 | **`B-53`** | 开发辅助脚本 `pgtest-ctl.sh` | 本地测试数据库启停辅助脚本目录参数校验偏宽松 | **降级为 Medium（已隔离出发行包）**：仅开发测试辅助用途，不进入任何生产容器或 Release 发行包 |
| 13 | **`B-55`** | `enrich/enrich.go`, `server/manager.go` | 响应截断时漏判 `truncated` 写入失真长度、关闭未调 `Close()` 及缺 `safedial`（当前 `0` 生产活跃调用点） | **降级为 Medium 并已在 Batch 54 完整修复**：虽当前无活跃生产调用，仍一并补齐截断判据、`Close()` 回收、`safedial` 守卫与 `enrich/f402_enrich_test.go` 单测 |
| 14 | **`W-05`** | `server/server.go`（开发态 CORS） | 仅在跨端口本地开发模式下 CORS 允许头漏列 `Last-Event-ID` 与 `PATCH`（生产同源部署不受影响） | **降级为 Medium 并已在 Batch 54 完整修复**：已在 `server/server.go` 补齐允许头并验证 `TestF48CORSAllowsNoCredentials` 安全契约 |
| 15 | **`W-17`** | `web/src/app/(main)/tasks/page.tsx` | 删除/置顶弹窗失败在弹出错误 Toast 后二次 rethrow 产生控制台未捕获拒绝（不影响业务状态与数据） | **降级为 Medium 并已在 Batch 54 完整修复**：已在三处弹窗回调安全收敛已提示异常 |
| 16 | **`W-26`** | `web/src/app/(main)/function/traffic/page.tsx` | 按筛选条件或多选删除流量失败时未弹错误 Toast 且缺按钮防重入（不影响证据库完整性） | **降级为 Medium 并已在 Batch 54 完整修复**：已补齐全部删除模式的错误 Toast、防重入锁与弹窗锁定 |

#### 7.2 工程防回归十大铁律（经 56 批次演进与 R400 审计固化）

1. **绝不“修掉”有意设计的安全护栏（F268 铁律）**：任何看似严格或受限的分支（例如单成员任务 LLM 配置链仅在 `activeID == nil` 时才允许从全局健康池只读借用）在修改前必须核查既有 `f*_test.go` 回归测试与设计契约，严禁将安全隔离防线误判为缺陷拆除。
2. **启动期 DDL 零表级独占锁原则（F131 / F132 铁律）**：`db/schema.sql` 中的所有 `ALTER TABLE`、`CREATE TRIGGER`、`ADD CONSTRAINT` 与 `SET DEFAULT` 必须包裹系统目录存在性/差异性守卫，确保服务重启与平滑升级对在线业务保持 **`0` 个不必要 `AccessExclusiveLock`**。
3. **五道多模态图像防线联动核查**：调整格式魔数识别、单图字节上限（`5 MiB`）、容器完整性校验、单图几何像素上限（`64 MP / 16384 px`）或多图请求总预算（`20 张 / 16 MiB / 256 MP`）中的任意一环时，必须联动验证其余四环，杜绝“修一处开一洞”。
4. **多点错误语义分类单一事实源（F202 铁律）**：`HTTP 400 / 403 / 429`、配额耗尽、并发限流与非确定性内容安全审核的分类判据，严禁在协议解析层、流式重试层与 `llmpool` 熔断层各写一套正则，必须统一收口至共享分类器与 `llm.HTTPStatus()`。
5. **旁路探针绝不伪造数据库恢复信号（F373 铁律）**：内存缓存命中、本地磁盘 `db/spool` 暂存落盘成功或门控早退返回 `nil` 时，严禁调用 `db.NotePGSuccess()`；唯有真实 PostgreSQL SQL 往返成功方可重置断线计时与解除 `dbGate` 泊车。
6. **所有安全与解析边界一律 Fail-Closed**：`AssetGate` URL/域名/IDNA 解析、`safedial` 出口地址校验、`bashPermissions` 高危命令识别、`ExecuteExtraTool` 延迟工具调用、已存凭据代理校验及上传路径解析，遇到畸形输入或元数据加载失败时一律拒绝执行，严禁“打一行警告后放行”。
7. **禁止影子副本自证测试**：所有 `f*_test.go` 回归测试必须直接驱动真实生产包导出的函数、中间件与状态机，绝不允许在测试文件里复制一份“修好后的影子逻辑”自证通过。
8. **上游历史基线诚实隔离**：对内嵌 `third_party/norma` 中默认未启用的实验性 `noa`/`noaadapter` 包内预存在的上游基线测试差异保持透明披露与隔离，绝不为了追求表面数字而篡改或弱化测试断言。
9. **双模式零交叉污染契约（F403 铁律）**：`general` 通用工作模式绝不写入 `assets`/`findings` 渗透表、不挂载 MITM 录包代理、不触发安全资产门禁误拦科研与公开数据源；`security` 安全渗透模式 100% 保持历史数据结构、API 契约与归档格式向后兼容。
10. **无独立复现证据不报性能倍率**：对外文档与变更日志严格禁止引用受夹具缓存伪影影响或单次偶然抖动的极端倍率，仅陈述经独立复现实验确认的稳健区间与结构性复杂度改进事实。

</details>

---

## 五、快速开始与部署指南

> **运行依赖**：**PostgreSQL 16+**（Windows 原生部署支持免安装绿色版 PostgreSQL 自动初始化，Docker 部署已自动内置）；自主执行需配置至少一个 **LLM API Key**（支持通过环境变量预设，或启动后在 Web UI「系统 → LLM」页面可视化添加）。

### 方式一：Windows 原生免 Docker 部署（推荐，零容器依赖）

无需安装 Docker Desktop / WSL2 / Hyper-V，也无需运行系统级数据库安装器（MSI）——仅需 **官方绿色版 PostgreSQL 二进制压缩包 + Go 内嵌前端的 `artex.exe` 单二进制**，即可在 Windows 10/11 或 Windows Server 上以纯原生进程运行（完整兼容系统自带的 Windows PowerShell 5.1 与 PowerShell 7+）。

#### 1. 一键原生部署脚本（绿色版 PostgreSQL 自动初始化 + 单二进制构建）

> **构建环境要求**：Go `1.26+`、Node.js `20+`（推荐 `22 LTS`）。若目录中已有预编译好的 `artex.exe`，可追加 `-SkipBuild` 跳过前端与 Go 编译。  
> **权限提示**：Windows 版 PostgreSQL（`initdb.exe` / `postgres.exe`）出于安全设计默认拒绝提权管理员令牌，请在**普通（非管理员）PowerShell** 窗口中执行以下命令。

```powershell
git clone https://github.com/zlinwzx147258/artex-continue.git
cd artex-continue

# Step 1) 准备绿色版 PostgreSQL（如本机 5432 端口已有运行中的 PostgreSQL 16+ 可跳过此步）
# 前往 EDB 官方二进制页下载 Windows x86-64 PostgreSQL 16+ 绿色包 (.zip)：
#   https://www.enterprisedb.com/download-postgresql-binaries
# 解压至仓库根目录 .\pgsql\（确保存在 .\pgsql\bin\pg_ctl.exe 与 .\pgsql\bin\initdb.exe）

# Step 2) 一键初始化数据库、生成 config.json 并编译内嵌前端的 artex.exe 单二进制
# （自动执行 initdb UTF-8 / scram-sha-256 初始化 .\pgdata、仅绑定 127.0.0.1、生成 24 位强随机密码、
#   交互式引导选择初始默认工作模式 general 或 security、创建 artex 库、写入无 BOM UTF-8 config.json 并编译校验 artex.exe；
#   非交互无人值守部署可显式传 -DefaultMode general 或 -DefaultMode security，或预设环境变量 $env:ARTEX_DEFAULT_MODE）
.\scripts\windows\install-win.ps1

# Step 3) 一键拉起绿色 PostgreSQL 并通过 start.bat 守护启动 ARTEX
.\scripts\windows\start-win.ps1
# 打开浏览器访问 http://localhost:8787（首次进入自动跳转 /setup 初始化管理员密码并确认默认工作模式）
# 注：若 PostgreSQL 已在后台运行，日常也可直接运行根目录 .\start.bat

# Step 4) 安全优雅停机
.\stop.bat                    # 仅停止当前仓库目录下的 artex.exe（写入 data\.stop 防止守护重拉，不停数据库）
.\stop.bat -StopDb            # 一并停止当前目录 artex.exe 与本地绿色 PostgreSQL（等价于 .\scripts\windows\stop-win.ps1 -StopDb）
```

**Windows 原生脚本参数与默认值速查**：

| 脚本 | 支持参数与默认值 | 核心行为说明 |
| :--- | :--- | :--- |
| [`scripts/windows/install-win.ps1`](scripts/windows/install-win.ps1) | `-PgBinDir ''` · `-PgDataDir '.\pgdata'` · `-PgPort 5432` · `-DbHost '127.0.0.1'` · `-DbName 'artex'` · `-DbUser 'artex'` · `-DbPassword ''` · `-Addr ':8787'` · `-Proxy '127.0.0.1:8788'` · `-DefaultMode ''` (`general` \| `security`) · `-SkipBuild` · `-ForceConfig` | 按显式 `-PgBinDir` → `.\pgsql\bin` → `..\pgsql\bin` → `PATH` → `C:\Program Files\PostgreSQL\*\bin` 自动探测 PG；支持绿色 PG 自动 `initdb` 建库或连接已有 PG；生成 `config.json` 时支持 `-DefaultMode`、`ARTEX_DEFAULT_MODE` 或交互式选择初始默认模式（两种模式及原版安全提示词均 100% 内置保留）；默认保留已有 `config.json`（覆盖需显式传 `-ForceConfig`） |
| [`scripts/windows/start-win.ps1`](scripts/windows/start-win.ps1) | `-Addr ':8787'` · `-Proxy '127.0.0.1:8788'` · `-PgBinDir ''` · `-PgDataDir '.\pgdata'` · `-PgPort 5432` · `-NoStartDb` · `-NoGuardian` | 若 `.\pgdata\PG_VERSION` 存在且端口未监听则自动启动绿色 PG 并等待 `pg_isready`；自动清理旧 `data\.stop` 停机标记；默认经 `start.bat` 守护启动（传 `-NoGuardian` 则前台直跑 `artex.exe`；传 `-Proxy ""` 禁用录制代理） |
| [`scripts/windows/stop-win.ps1`](scripts/windows/stop-win.ps1) / [`stop.bat`](stop.bat) | `-StopDb` · `-PgBinDir ''` · `-PgDataDir '.\pgdata'` · `-PgPort 5432` | 先写入 `data\.stop` 阻断守护循环，再按 `ExecutablePath` 精确匹配并优雅终止**仅属于当前仓库目录**的 `artex.exe`（绝不误杀同机其他实例）；加 `-StopDb` 时同步执行 `pg_ctl.exe stop -m fast -w` 停库 |
| [`start.bat`](start.bat) | 默认透传 `-addr :8787 -proxy 127.0.0.1:8788`（禁用代理传 `-proxy=`） | Windows 进程守护启动器：内置端口占用预检提示、退出码协议（`0` 正常停机 / `75` 立即重启换装 / `74` 启动错误不盲目重启 / 其余崩溃 `1s→60s` 指数退避自愈）、`data\.stop` 停机开关与 `artex.exe.new` 热替换 |

#### 2. 手动原生步进命令（适合已有本机 PostgreSQL 或习惯完全手动控制）

如果你本机已有运行中的 PostgreSQL `16+` 服务，或希望手工分步执行构建与启停，可在 PowerShell 中按步操作：

```powershell
# 1) 复制并编辑 config.json（填写本机 PostgreSQL 的 host / port / user / password / dbname，并确保目标库已创建）
Copy-Item config.example.json config.json

# 2) 构建 Next.js 静态前端产物并同步至 go:embed 目录（务必先清空旧 dist，避免目录嵌套导致页面 404）
Push-Location web; npm ci; npm run build:static; Pop-Location
if (Test-Path server\webui\dist) { Remove-Item server\webui\dist -Recurse -Force }
New-Item -ItemType Directory -Path server\webui\dist -Force | Out-Null
Copy-Item -Path web\out\* -Destination server\webui\dist -Recurse -Force

# 3) 编译零 CGO 依赖的内嵌前端单二进制
$env:CGO_ENABLED = "0"
go build -tags embedui -trimpath -o artex.exe ./cmd/artex

# 4) 通过守护脚本启动（默认监听 http://localhost:8787，录制代理 127.0.0.1:8788；支持透传自定义端口）
.\start.bat
# 自定义端口示例：.\start.bat -addr :9399 -proxy 127.0.0.1:9499

# 5) 优雅停机（写入 data\.stop 并停止当前目录 artex.exe；下次手动直接运行 .\start.bat 前请先删掉 data\.stop，或改用 .\scripts\windows\start-win.ps1 启动）
.\stop.bat
```

---

### 方式二：Linux / macOS 原生编译部署

#### 1. 交互式一键安装脚本

```bash
git clone https://github.com/zlinwzx147258/artex-continue.git
cd artex-continue
./install.sh
```

脚本将引导你选择 **① Docker 安装（本地源码构建）** 或 **② 本地编译运行**（可选连接已有 PostgreSQL 或用 Docker 拉起 Postgres），并交互式选择初始默认工作模式（`1=general` 通用工作模式 / `2=security` 安全渗透模式；非交互环境可通过 `ARTEX_DEFAULT_MODE=general|security` 预设，分别自动写入 `.env` 或 `config.json`），随后编译内嵌前端的单二进制。

#### 2. 手动源码编译单二进制

> **环境要求**：Go `1.26+`、Node.js `20+`（推荐 `22 LTS`）、以及可连接的 PostgreSQL `16+` 实例。  
> **注意**：`server/webui/dist/` 属于构建产物（已被 `.gitignore` 忽略），首次从干净仓库带 `-tags embedui` 编译前必须先构建并拷入前端静态产物（或直接运行 `./build.sh`）。

```bash
git clone https://github.com/zlinwzx147258/artex-continue.git
cd artex-continue

# 1) 构建 Next.js 静态前端产物
cd web && npm ci && npm run build:static && cd ..

# 2) 同步至 go:embed 内嵌目录（先删旧 dist，避免 cp -r 嵌套生成 dist/out 导致 404）
rm -rf server/webui/dist && cp -r web/out server/webui/dist

# 3) 编译零 CGO 依赖的自包含单二进制
CGO_ENABLED=0 go build -tags embedui -trimpath -o artex ./cmd/artex

# 4) 配置数据库连接（确保目标数据库已创建，或首次启动设 ARTEX_PG_AUTO_CREATE=1）
cp config.example.json config.json

# 5) 通过守护脚本启动（后台常驻可用：nohup ./start.sh >artex.log 2>&1 &）
./start.sh
```

> **各平台默认监听端口说明**：
> - **Windows 原生（`start.bat` / `start-win.ps1`）、Docker Compose 与裸跑二进制（`./artex`）**：默认监听 **`-addr :8787 -proxy 127.0.0.1:8788`**，访问 **`http://localhost:8787`**（若 `:8787`/`:8788` 已被占用，`start.bat` 会提示占用进程 PID 并给出 `-addr :9399 -proxy 127.0.0.1:9499` 替代命令）；
> - **Linux / macOS 守护脚本（`./start.sh` 无参启动）**：默认监听 **`-addr :9399 -proxy 127.0.0.1:9499`**，访问 **`http://localhost:9399`**；
> - 如需指定自定义端口（或禁用流量录制代理），直接透传参数即可：Linux/macOS 执行 `./start.sh -addr :8787 -proxy ""`，Windows 执行 `.\start.bat -addr :9399 -proxy=`。

---

### 方式三：Docker Compose 本地源码构建部署（宿主机无需安装 Go / Node）

`artex-continue` 使用仓库内置的 `Dockerfile.source` 在构建容器内自动完成前端静态导出、Go 单二进制编译以及运行环境（Python 3.12、Node.js 20、Playwright Chromium、ripgrep、nmap 等常用工具）组装：

```bash
git clone https://github.com/zlinwzx147258/artex-continue.git
cd artex-continue

# 1) 复制环境变量模板并设置数据库密码（POSTGRES_PASSWORD 必填）
cp .env.example .env
# 编辑 .env：填写强随机 POSTGRES_PASSWORD，可选设置 ARTEX_DEFAULT_MODE=general|security 及 ANTHROPIC_API_KEY / OPENAI_API_KEY

# 2) 本地构建镜像并后台启动 PostgreSQL + ARTEX
docker compose up -d --build
```

- **访问地址**：打开浏览器访问 **`http://localhost:8787`**（首次进入会自动跳转 `/setup` 设置管理员密码，并通过双卡片选择器确认默认进入的工作模式）。
- **持久化目录说明**：
  - `./data` 绑定挂载至容器 `/app/data`（保存任务工作区文件、会话录、流量与证据 SQLite 库）；
  - `./skills` 绑定挂载至容器 `/app/skills`（宿主机修改或新增 `SKILL.md` 无需重建镜像）；
  - `/app/keys`（由 `ENV ARTEX_KEY_DIR=/app/keys` 指定）与 PostgreSQL `pgdata` 由 Docker 卷独立持久化，容器重建不会丢失 JWT 登录密钥且密钥不会暴露在工作区文件列表中。
- **升级容器**：拉取最新源码后执行 `docker compose build artex && docker compose up -d artex`（启动时自动幂等执行 `db/schema.sql` 完成平滑迁移）。

---

### 方式四：跨平台 Release 打包构建

`build.sh` 内置了**前端产物新鲜度闸门（Freshness Gate）**，自动校验 `web/out` 与前端源码修改时间及 `server/webui/dist` 逐字节一致性，一键构建 Linux（`amd64`/`arm64`）、macOS（`amd64`/`arm64`）与 Windows（`amd64`）发行压缩包：

```bash
./build.sh --release
# 或按需指定目标平台：
ARTEX_TARGETS=linux/amd64,windows/amd64 ./build.sh --release
```

---

### 核心配置参考

#### 1. 数据库与运行配置（`config.json` 与环境变量）

复制 `config.example.json` 为 `config.json`（也可用 `ARTEX_CONFIG=/path/to/config.json` 指定路径，或直接用环境变量 `ARTEX_PG_DSN` 覆盖数据库连接）：

```json
{
  "database": {
    "host": "127.0.0.1",
    "port": 5432,
    "user": "artex",
    "password": "replace-with-strong-password",
    "dbname": "artex",
    "sslmode": "disable",
    "auto_create": false
  },
  "skill_dir": "",
  "default_task_mode": ""
}
```

| 环境变量 | 作用说明 |
| :--- | :--- |
| `ARTEX_PG_DSN` | 最高优先级的 PostgreSQL 连接串（例如 `postgres://artex:<PASSWORD>@127.0.0.1:5432/artex?sslmode=disable`） |
| `ARTEX_PG_AUTO_CREATE` | 设为 `1` 或 `true` 时允许启动自动执行 `CREATE DATABASE`（首次初始化空集群使用；日常运维建议保持默认关闭，防止库名拼错静默建空库） |
| `ARTEX_DEFAULT_MODE` | 首次启动初始默认工作模式（`general` 通用工作模式 / `security` 安全渗透模式；优先级：**数据库持久化设置（首次 `/setup` 或系统设置） > `ARTEX_DEFAULT_MODE` > `config.json` `default_task_mode` > 默认 `security`**） |
| `ARTEX_KEY_DIR` | 指定 `jwt.key` 独立存放目录（Docker 镜像默认 `/app/keys`，宿主机部署默认在可执行文件同级目录） |
| `ARTEX_SKILL_DIR` | 自定义 `skills/` 根目录路径（默认读取可执行文件同级的 `skills/`） |
| `ANTHROPIC_API_KEY` / `OPENAI_API_KEY` | 初始 LLM 凭据（启动后推荐在 Web UI「系统 → LLM」中管理多套供应商配置链、速率限制与推理强度） |
| `ARTEX_LLM_PROVIDER` / `ARTEX_LLM_MODEL` | 可选初始模型协议与模型名（配合 `ARTEX_LLM_BASE_URL`、`ARTEX_LLM_PROXY` 使用） |
| `ARTEX_NOTIFY_ALLOW_LOCAL` | 设为 `1` 时允许通知推送渠道访问本机环回/链路本地地址（默认拦截以防 SSRF） |

#### 2. 默认模式选择与随时切换（安装期 · 首次 `/setup` · 运行时）

无论初始选择哪一种默认模式，**`general` 与 `security` 两套完整能力及双模式改造前的全部原始默认网安提示词均 100% 内置保留**，并可在全生命周期自由选定或切换：

1. **安装期预设（交互引导与无人值守参数）**：
   - Windows 原生 [`scripts/windows/install-win.ps1`](scripts/windows/install-win.ps1)：生成 `config.json` 时支持交互式选择初始默认模式，或传 `-DefaultMode general|security`（亦支持读取环境变量 `ARTEX_DEFAULT_MODE`）；
   - Linux / macOS [`install.sh`](install.sh) 与 Docker Compose：交互式选择或读取 `ARTEX_DEFAULT_MODE=general|security`，自动写入 `.env`（由 [`docker-compose.yml`](docker-compose.yml) 透传）或 `config.json`（`default_task_mode`）。
2. **首次启动 `/setup` 双卡片确认**：首次打开 Web UI 进入 `/setup` 初始化管理员密码时，页面自动回显安装期预设模式，并提供 **「通用工作模式（`general`）」** 与 **「安全渗透模式（`security`）」** 双卡片选择器一键确认落库。
3. **运行时全局切换与按任务独立指定**：点击左侧导航栏顶部的 **「通用工作 / 安全渗透」** 分段开关可即时切换全局默认模式与侧栏导航；在「任务 → 新建任务」弹窗或调用 `POST /api/tasks` 时亦可按单任务显式指定 `mode: "general" | "security"`（同一实例可同时运行、归档两种模式任务，所有提示词均可在 `/system/prompts` 随时审阅、对比或一键恢复原版默认）。

#### 3. 反向代理与 HTTPS 部署（Nginx SSE 配置）

前端静态资源、REST API 与实时 SSE 活动流全部由同一后端端口同源提供（生产环境无需配置 `NEXT_PUBLIC_SSE_BASE`）。使用 Nginx 反代至 `443` 端口时，**务必关闭代理缓冲**以保证 SSE 事件流实时推送：

```nginx
server {
    listen 443 ssl;
    server_name artex.example.com;
    # ssl_certificate / ssl_certificate_key ...

    location / {
        # Windows 原生 (start.bat / start-win.ps1) 与 Docker 默认端口为 8787；Linux/macOS start.sh 默认端口为 9399，请按实际监听端口填写
        proxy_pass http://127.0.0.1:8787;
        proxy_set_header Host $host;
        proxy_set_header X-Forwarded-Proto $scheme;
        proxy_set_header X-Real-IP $remote_addr;

        # SSE 实时流关键配置：关闭缓冲与缓存、保持 HTTP/1.1 长连接
        proxy_buffering off;
        proxy_cache off;
        proxy_read_timeout 3600s;
        proxy_http_version 1.1;
        proxy_set_header Connection "";
    }
}
```

---

## 六、界面预览

### 平台通用核心工作台与系统管控

| 仪表盘（全局态势 / Token 消耗统计 / 实时活动流） | 任务中心（里程碑进度 / 状态控制 / 归档与恢复） |
| :---: | :---: |
| ![仪表盘](screenshots/dashboard.png) | ![任务中心](screenshots/tasks.png) |

| 会话与执行过程（主控 Agent / 并行 Worker / 工具调用链） | 规划与探索图谱（目标 → 意图 → 事实/成果 DAG 血缘链） |
| :---: | :---: |
| ![会话与执行过程](screenshots/sessions.png) | ![规划与探索图谱](screenshots/graph.png) |

| 人在环路对话与通用自主助手（实时引导 / 多模态贴图 / `/btw`） | Agent 管理（双模式内置 Agent / 提示词定制 / 触发器） |
| :---: | :---: |
| ![人在环路对话](screenshots/chat.png) | ![Agent 管理](screenshots/agents.png) |

| LLM 配置池（多供应商配置链 / 速率限制 / 故障转移） | 安全拦截与人工审批（规则门禁 / 模型兜底审查 / 审批详情） |
| :---: | :---: |
| ![LLM 配置池](screenshots/llm.png) | ![安全拦截与人工审批](screenshots/intercept.png) |

| 实时后端日志流（在线级别过滤 / 历史回溯 / 运行时观测） |
| :---: |
| ![实时后端日志](screenshots/logs.png) |

### 安全渗透模式（`security`）专属视图

| 漏洞发现与一键独立复测 | 企业资产图谱与多维筛选 |
| :---: | :---: |
| ![漏洞发现](screenshots/findings.png) | ![企业资产](screenshots/assets.png) |

| 力导向资产测试覆盖图（范围内资产 · 已测高亮 · 节点折叠展开） |
| :---: |
| ![资产测试覆盖图](screenshots/assets_test.png) |

| 记录型 MITM 流量审计（全文内容检索 / 状态码分桶 / 漏洞证据绑定） |
| :---: |
| ![流量录制](screenshots/traffic.png) |

---

## 七、项目结构、核心 API 与本地开发

### 仓库目录概览

```text
artex-continue/
├── cmd/artex/             # 单二进制主入口（CLI 参数解析、端口预绑定、完整性自检与优雅停机）
├── agent/                 # 双模式智能体编排（general_* 与原版安全模式提示词、只读代码尾段元数据、交付物/双图工具集、冷图压缩）
├── server/                # HTTP API / SSE 服务、Engine 调度循环、双模式提示词治理、任务级 LLM 路由、工作区与冷归档
├── db/                    # PostgreSQL 存储层（幂等 schema.sql、探索 DAG、交付物、场景提示词模板库、资产门禁、本地溢出 Spool）
├── report/                # 双模式 Markdown 报告引擎（GeneralMarkdown 执行摘要报告 + 安全漏洞报告）
├── llmpool/               # 多供应商故障转移池与进程级半开探针健康熔断器
├── llmrec/                # 原始 LLM 请求/响应捕获与 Token 计量装饰器
├── sidequestion/          # 非阻塞 /btw 旁路问答独立上下文快照引擎
├── stall/                 # 按任务隔离的动态基线反停滞观测器（Observe & ObserveGeneral）
├── guard/ & intercept/    # 工具调用前安全拦截引擎、破坏性请求识别与模型兜底裁判
├── mcphttp/               # 远程 MCP 客户端（Streamable HTTP 与传统 SSE 协议支持）
├── notify/                # 6 渠道消息推送引擎（钉钉/飞书/企微/Webhook/Telegram/SMTP 邮件）
├── evidence/ & traffic/   # 记录型 MITM 流量代理（SQLite 增量回收全文索引）与不可变漏洞流量证据库
├── skills/                # 内置可热加载领域技能（deep-research / software-engineering / data-analysis / long-horizon-ops / api-recon / playwright-cli / scopesentry）
├── scripts/
│   ├── windows/           # Windows 原生免 Docker 一键部署套件（install-win.ps1 / start-win.ps1 / stop-win.ps1）
│   └── check-test-hygiene.sh # 测试数据库隔离与卫生门禁脚本
├── third_party/norma/     # 内嵌加固版 norma 多智能体运行时 SDK（harness / tool / llm 多模态适配器 / transcript / safedial）
├── web/                   # Next.js 16 + React 19 + Tailwind CSS 4 + shadcn/ui 前端工程
├── NOTICE                 # AGPL-3.0 §5 上游归属与开源延续声明
├── CHANGELOG.md           # 版本变更与工程演进日志
├── Dockerfile.source      # 零外部私有镜像依赖的多阶段全源码 Docker 构建文件
├── docker-compose.yml     # PostgreSQL 16 + ARTEX 容器编排配置
├── build.sh / install.sh  # 带前端新鲜度闸门的跨平台构建脚本与 Linux/macOS 安装脚本
├── start.sh / start.bat   # Linux / macOS / Windows 进程守护启动脚本（退出码 74/75 自愈与热换装）
└── stop.bat               # Windows 根目录优雅停机入口（联动 data\.stop 停机标记与可选 -StopDb 停库）
```

### 核心 HTTP / SSE 接口速览

除 `/api/health`、`/api/ready` 及 `/api/auth/{status,init,login}` 外，其余 `/api/*` 接口均受 JWT 鉴权保护：

| 领域 | 方法与路由 | 说明 |
| :--- | :--- | :--- |
| **健康与韧性观测** | `GET /api/health` · `GET /api/ready` · `GET /api/stats` · `GET /api/spool` | 实例版本、数据库闸门可用性、引擎运行统计与数据库本地溢出队列状态 |
| **任务与双模式编排** | `GET / POST /api/tasks` · `GET / PATCH /api/tasks/{id}` | 查询与创建任务（支持 `mode: "general" \| "security"` 及任务级 `llm_profile_ids` 配置链） |
| **里程碑与操作约束** | `GET / POST /api/tasks/{id}/goals` · `GET / POST /api/tasks/{id}/constraints` | 在线查看或动态追加可验收里程碑（自动唤醒已完结任务）与 `allow`/`deny` 操作边界 |
| **通用交付物系统** | `GET / POST /api/tasks/{id}/deliverables` · `GET /api/deliverables` · `GET / PATCH / DELETE /api/deliverables/{id}` | 按任务或全局检索、创建、更新、核验与管理结构化交付物（支持 `kind` / `status` / `q` / `include_content` 过滤） |
| **双模式提示词治理** | `GET /api/prompts/overview` · `POST /api/prompts/judge/reset` · `GET /api/prompts/export` · `POST /api/prompts/import` · `GET /api/agents/{key}/prompts` · `PUT /api/agents/{key}/prompt` · `POST /api/agents/{key}/prompt/{preview,rollback,reset}` | 双模式角色提示词与收尾/安全裁判词总览、实时变量渲染预览（含只读代码尾段 `code_tail`）、历史版本无损回滚、一键恢复原版/内置默认及 JSON 提示词包导出与 `dry_run` 预检导入 |
| **场景提示词模板库** | `GET / POST /api/prompt-templates` · `GET / PATCH / PUT / DELETE /api/prompt-templates/{id}` · `POST /api/prompt-templates/{id}/{duplicate,reset}` | 按模式（`general` \| `security`）、分类、标签与关键词管理双模式场景提示词模板，支持一键克隆复制与内置模板恢复默认 |
| **工作区与冷归档** | `GET /api/workspace/{list,read,download}` · `POST /api/workspace/{write,mkdir,upload}` · `POST /api/tasks/{id}/archive` · `POST /api/task-archives/{id}/restore` | 受限工作区文件在线浏览编辑、任务冷归档打包与跨周期一键恢复 |
| **实时日志与流事件** | `GET /api/logs` · `GET /api/logs/history` · `GET /api/logs/stream` (SSE) | 实时后端日志流订阅与历史序号分页回溯 |

### 本地前后端联调开发

```bash
# 一键拉起开发模式：Go 后端 (:8787) + 流量代理 (:8788) + Next.js 热更新前端 (:5173)
./dev.sh

# 或分终端独立运行：
go run ./cmd/artex                      # 仅启动后端（不带 -tags embedui 时由 webui_stub 兜底）
cd web && npm run dev                   # 启动前端开发服（自动代理 /api 请求）
cd web && NEXT_PUBLIC_MOCK=1 npm run dev # 无后端纯前端 Mock 交互预览

# 运行后端全量测试与静态检查：
go vet ./...
go test ./...
```

---

## 八、贡献指南、开源协议与致谢

### 贡献指南（Contributing）

欢迎提交 Issue 与 Pull Request 共同完善 `artex-continue`（包括新增通用领域 `skills/*/SKILL.md`、多供应商适配器增强、UI 交互打磨与底层可靠性改进）：

1. 提交代码变更前请确保通过零回归编译与检查门禁：
   - Go 后端与内嵌引擎：`go build ./...`、`go vet ./...`、`go test ./...`（以及 `cd third_party/norma && go test ./...`）；
   - Web 前端：`cd web && npx tsc --noEmit && npm run build:static`。
2. 请勿在代码、测试夹具或提交记录中硬编码任何真实密钥、口令、私有路径或外部真实资产信息。

### 致谢（Acknowledgments）

- **[Autumn-27](https://github.com/Autumn-27)**：感谢原创设计并开源 **ARTEX** 与 [`norma`](https://github.com/Autumn-27/norma) 多智能体运行时引擎，奠定了双图探索、事件驱动规划与人在环路的核心架构。
- **社区源码归档维护者**（`mhtsec/ARTEX` / `Glasden/ARTEX`）：感谢留存 `v0.3.15` 开源版本快照并提供早期本地源码构建修复思路。
- **[Next.js Shadcn Admin Dashboard](https://github.com/arhamkhnz/next-shadcn-admin-dashboard)**（Copyright © 2024 Mohammed Arham Khan, [MIT License](web/LICENSE)）：前端工作台基础布局与主题框架致谢。
- **[AegisHook](https://github.com/RuoJi6/AegisHook/blob/main/web/src/components/CallDetail.vue)**：工具拦截审批详情卡片的展开展示结构参考。
- **[ScopeSentry](https://github.com/Autumn-27/ScopeSentry)** 与 **[Cairn](https://github.com/oritera/Cairn)**：资产同步接口生态支持与早期自主探索架构参考。

---

### 开源协议与合规免责声明（License & Disclaimer）

#### 开源协议（AGPL-3.0）

本项目基于 **GNU Affero General Public License v3.0（AGPL-3.0）** 授权发布，完整法律文本见仓库根目录的 [`LICENSE`](LICENSE) 文件。

你可以自由使用、修改和分发本项目源码，但**任何衍生作品必须同样以 AGPL-3.0 协议开源**；特别地，**若你修改本项目并通过网络（例如部署为内部或在线 SaaS 服务）向用户提供访问，必须向服务使用者完整公开对应版本的源代码**。

#### 合规使用与免责声明

1. **通用工作模式（`general`）** 面向合法合规的软件开发、技术调研、数据分析、自动化运维与文档生产工作；执行自动命令前请善用系统内置的 `allow`/`deny` 操作约束与命令拦截审批门禁，防止误操作关键生产环境或敏感数据。
2. **安全渗透模式（`security`）** **仅供个人学习、代码审计研究以及在自有/本地完全隔离的靶场环境中进行技术原理验证使用**：
   - **严禁**使用本项目的安全渗透与扫描能力对任何未获明确合法授权或线上联网网站、信息系统发起探测、扫描、漏洞利用或任何干扰性行为；
   - 使用者须严格遵守所在国家或地区关于网络安全、数据安全与个人信息保护的全部法律法规（在中国大陆包括但不限于《中华人民共和国网络安全法》《中华人民共和国数据安全法》《中华人民共和国个人信息保护法》及相关司法解释），**因不当或违法使用本软件产生的一切法律责任与后果均由使用者自行承担**。
3. **免责条款**：本软件按**“现状（AS IS）”**提供，不附带任何明示或默示的适销性、特定用途适用性或不侵权担保。原作者、`artex-continue` 维护者及所有贡献者不对因使用或无法使用本软件所导致的任何直接或间接损失、数据丢失、业务中断或法律纠纷承担任何责任。下载、编译、部署或使用本项目即表示你已阅读、理解并同意遵守上述全部条款。
