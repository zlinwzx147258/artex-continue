<div align="center">

# ARTEX Continue (`artex-continue`)

**面向 24h 长周期自主执行的双模式多智能体工作与安全研究平台**  
*An Open-Source, Crash-Resilient 24/7 Autonomous Multi-Agent Platform — Dual-Mode Architecture for General Autonomous Work & Security Assessment*

[![License: AGPL v3](https://img.shields.io/badge/License-AGPL_v3-blue.svg)](LICENSE)
[![Go](https://img.shields.io/badge/Go-1.26+-00ADD8?logo=go&logoColor=white)](go.mod)
[![Next.js](https://img.shields.io/badge/Next.js_16-React_19-black?logo=next.js)](web/package.json)
[![PostgreSQL](https://img.shields.io/badge/PostgreSQL-16+-336791?logo=postgresql&logoColor=white)](docker-compose.yml)
[![Architecture](https://img.shields.io/badge/Mode-General_%2B_Security-10b981)](#三双模式架构artex-continue-的标志性进化)
[![Code Audit](https://img.shields.io/badge/3--Layer_OCR_Audit-550%2F550_Prod_Files-8b5cf6)](#四工程加固与质量里程碑55-批次演进与全量三层审计)

[**项目渊源**](#一项目渊源与开源延续) · [**核心架构哲学**](#二核心架构哲学为什么-artex-的设计领先于时代) · [**双模式架构**](#三双模式架构artex-continue-的标志性进化) · [**工程加固里程碑**](#四工程加固与质量里程碑55-批次演进与全量三层审计) · [**快速开始**](#五快速开始与部署指南) · [**界面预览**](#六界面预览) · [**目录与 API**](#七项目结构核心-api-与本地开发) · [**协议与致谢**](#八贡献指南开源协议与致谢)

</div>

---

> **English Summary**  
> **ARTEX Continue (`artex-continue`)** is a community-maintained, deeply hardened open-source continuation of the archived **ARTEX** autonomous multi-agent system (Go single binary with `go:embed` Next.js 16 / React 19 UI + PostgreSQL + embedded `norma` runtime).  
> While upstream ARTEX repositories and prebuilt Docker Hub / GitHub Release artifacts were archived and taken down, **`artex-continue`** makes the entire stack 100% buildable from source — including **first-class Zero-Docker Native Windows Deployment** (portable PostgreSQL + single embedded `artex.exe` binary) alongside Linux/macOS and Docker Compose — fixes **108 confirmed Critical/High defects** uncovered by a **100% (`550/550` production files) 3-layer code audit**, adds native **Multimodal Vision**, and introduces a signature **Dual-Mode Architecture**:
> - **General Work Mode (`general`)**: A 24-hour autonomous execution platform for **Software Engineering, Deep Research, Data Analysis, Long-Horizon Operations, and Document Production**, featuring structured `task_deliverables` (`report`/`code`/`dataset`/`analysis`/`document`/`artifact`/`milestone`) linked directly to Exploration DAG `fact` proof nodes (`prove_goal`), 5 dedicated built-in agents, 4 domain workflow skills, unhijacked network access, and an 8-tab General Task Workspace.
> - **Security Assessment Mode (`security`)**: 100% preserved & backward-compatible classic autonomous security research workflow with dual Asset + Exploration graphs, MITM traffic recording & evidence snapshots, automated `retester` verification, ScopeSentry sync, and a 10-tab Security Task Workspace.

---

## 一、项目渊源与开源延续

**ARTEX** 最初由 [@Autumn-27](https://github.com/Autumn-27) 设计并开源（采用 **AGPL-3.0** 协议），是一套极具前瞻性的多智能体自主探索系统。此后原作者仓库（`Autumn-27/ARTEX`）以及早期官方 Docker Hub 镜像（`autumn27/artex`）与 GitHub Releases 预编译包相继停止维护并下架（老仓库已删库/归档，社区仅留存 `mhtsec/ARTEX`、`Glasden/ARTEX` 等基于 `v0.3.15` 时点的源码备份）。

然而，ARTEX 底层的**持久化有向无环图（Exploration DAG）+ 事件驱动总规划者（Planner）+ 并行执行池（Worker Pool）+ 冷图分层摘要压缩（Cold-Graph Digest Compaction）+ 不停机人在环路（Human-in-the-Loop）**架构，在解决「**24 小时跨天长周期自主任务不迷失、不丢状态、可实时纠偏**」这一核心工程难题上，远超常见的单循环 ReAct 对话套壳方案。

**`artex-continue`**（[https://github.com/zlinwzx147258/artex-continue](https://github.com/zlinwzx147258/artex-continue)）正是为了不让这一优秀架构止步于归档快照而发起的开源延续与深度演进项目：

1. **彻底摆脱失效上游依赖，100% 源码自包含构建**：将内嵌多智能体运行时引擎 [`norma`](https://github.com/Autumn-27/norma) 完整纳入仓库（`third_party/norma`），提供开箱即用的 **Windows 原生免 Docker 一键部署套件（`scripts/windows/*.ps1` + 绿色版 PostgreSQL + `artex.exe` 单二进制）**、`Dockerfile.source` 多阶段本地源码构建与 `build.sh` 跨平台打包，不再依赖任何已下架的第三方预编译镜像。
2. **从单一垂直工具进化为「通用工作 + 安全研究」双模式 24h 自主平台**：在 **100% 兼容并完整保留**原有安全渗透模式全部能力的基础上，将这套长周期多智能体调度引擎推广至日常高频生产力场景——推出一等公民的 **通用工作模式（`general`）**，覆盖端到端软件研发、多源深度调研、可复现数据分析、长周期运维巡检与结构化报告生产。
3. **工业级可靠性与安全加固**：在 `v0.3.15` 基线之上历经 **55 个批次的工程迭代**与覆盖全仓 **550/550 生产源码文件（100%）的三层深度代码审计**，系统性修复了崩溃恢复、上下文压缩、多供应商熔断故障转移、多模态视觉连续对话、SSRF/路径穿越防护以及前端并发竞态等百余项深水区缺陷。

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

`artex-continue` 在侧边栏顶部内置了**一键工作模式切换器（通用工作 / 安全渗透）**，切换动作自动同步至系统默认配置（`default_task_mode`），同时支持在创建单个任务时按需指定 `mode`（`"general"` 或 `"security"`）。两种模式共享同一套高可靠 24h 调度内核，但在领域模型、内置 Agent、工具链网络姿态与工作台界面上深度定制、互不干扰：

### 双模式全景对比

| 维度 | 通用工作模式 (`general`) | 安全渗透模式 (`security`) |
| :--- | :--- | :--- |
| **核心定位** | **24h 通用自主生产力平台**：软件研发、深度调研、数据分析、长周期运维与技术文档交付 | **经典自主安全研究与渗透评估系统**：100% 保留上游核心能力并深度加固向后兼容 |
| **内置专属 Agent** | 5 个：`general_goals` · `general_planner` · `general_worker` · `general_mainagent` · `general_assistant` | 5 个：`goals` · `planner` · `worker` · `mainagent` · `retester`（独立漏洞复测） |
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
  - **5 大内置 Agent**：`general_goals`（先提取 `allow`/`deny` 操作红线，再拆解可独立核验的最终里程碑）、`general_planner`（遵守「防停摆硬底线 + 并行职责边界 + `TodoWrite` 串行阶段编排」的总控架构师）、`general_worker`（拥有完整研发与检索工具链的专职执行者）、`general_mainagent`（人在环路主控协作官）、以及 `/chat` 页面开箱即用的 `general_assistant`（全能自主助手）。所有内置提示词均支持在「系统 → Agent」中在线审阅与自定义覆盖。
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

## 四、工程加固与质量里程碑：55 批次演进与全量三层审计

相比已归档的 `v0.3.15` 上游基线，`artex-continue` 经历了 **55 个批次的持续架构演进与工程排雷**，并在第 54 批（`R400` / `F402+`）完成了覆盖全仓 **100% 生产代码** 的三层交叉审计与闭环修复（核心版本演进摘要见 [`CHANGELOG.md`](CHANGELOG.md)）：

| 审计域 | 生产源码文件数 | 实际审查覆盖率 | 独立交叉核验结果 |
| :--- | ---: | ---: | :--- |
| **后端服务、数据库、基础设施与运维脚本** (`server` / `db` / `cmd` / `mcphttp` / `notify` / `evidence` / `traffic` / Docker) | 195 | **100.0%** (`195/195`) | 确认并修复 **52 项**（`11 Critical / 40 High / 1 Tracked Medium`） |
| **Agent 核心、辅助子系统与内嵌 `norma` 引擎** (`agent` / `llmpool` / `llmrec` / `sidequestion` / `stall` / `third_party/norma`) | 162 | **100.0%** (`162/162`) | 确认并修复 **25 项**（`2 Critical / 23 High`） |
| **Next.js 16 / React 19 前端应用** (`web/src/**`) | 193 | **100.0%** (`193/193`) | 确认并修复 **31 项**（`1 Critical / 30 High`） |
| **全仓总计** | **550** | **100.0% (`550/550`)** | **108 项高危/严重缺陷全部实锤修复（核验误报率 0%）** |

### 核心加固亮点一览

1. **深度安全防护与租户/边界隔离**
   - **已存凭据防外泄与重定向剥离**：封堵 `testLLM` / `listModels` / `testWebSearch` 接口借自定义 `Proxy`、`https→http` 降级或跨域重定向窃取库内已存 API Key 的攻击面；`mcphttp` 跨域重定向自动剥离 `Authorization` / `X-API-Key` / `*-Token` / `*-Secret` 等敏感请求头。
   - **全栈拨号级 SSRF 与 IPv6 绕过封堵**：在代理出口守卫（`norma/safedial`）与通知推送器同时拦截无端口 IPv6 字面量（如 `[::ffff:169.254.169.254]`、`[::]`）、带 Zone ID 的 IPv6、DNS 重绑定与云元数据地址；资产门禁（`AssetGate`）修复畸形 URL、反斜杠 Authority 与子域解析附带 IP 写入时的旁路漏检，严格执行 **Fail-Closed**。
   - **JWT 签名密钥与可浏览工作区物理隔离（`ARTEX_KEY_DIR=/app/keys`）**：将 `jwt.key` 移出可经 `/api/workspace` 浏览的 `data/` 目录，同时在 `Dockerfile` 与 `Dockerfile.source` 中采用独立目录卷 `VOLUME ["/app/data", "/app/keys"]`，彻底根除早期单文件挂载将 `/app/jwt.key` 建为空目录引发的 `EISDIR` 容器启动崩溃。
   - **文件系统、Shell 与输入边界加固**：对话图片上传严格限制在 `uploads/` 根目录并施加数量/字节上限；工作区删除/读写先经 `wsRealPath` 校验防符号链接越界；自定义工具补齐 Windows PowerShell 5.1 Unicode 弯引号（`\u2018`–`\u201b`）转义与子进程超时回收；全站 HTTP JSON 请求体（含未鉴权 `/api/auth/*` 精确白名单路由）统一施加字节上限。

2. **24h 极端工况稳定性与数据一致性**
   - **防双实例破坏性抢跑与 Fail-Closed 建库保护**：启动流程先完成 `net.Listen` 端口预绑定，再执行数据库运行态恢复，避免端口冲突时第二个实例误重置在跑任务并在 `defer` 阶段提前关闭连接池；`database.auto_create` 默认设为 `false`（库名拼写错误时以退出码 `74` 明确报错停止，而非静默新建空库造成“数据消失”假象）。
   - **冷归档、证据回收与数据库溢出队列（Spool）安全**：修复归档 worker 启动恢复误删进行中暂存目录、`NULL` 端口非 HTTP 服务资产归档恢复唯一键匹配失败、以及已删 LLM 配置导致恢复任务卡死在 `chain_exhausted` 的问题；`evidence` 垃圾回收移出数据库事务锁避免触发 60s `idle_in_transaction_session_timeout`；`spool` 区分优雅停机 `context.Canceled` 与真实数据损坏，避免关机误隔离有效快照。
   - **LLM 熔断器与 24h 压缩循环修复**：修复 `llmpool` 半开探针因历史 `Trips > 0` 永久敏感跳闸及每次成功调用高频刷写 PostgreSQL 的问题；消除 `agent/compaction` 单孤立块 60s 空转与后台压缩脱离任务暂停/归档取消屏障的阻塞隐患。

3. **多模态视觉连续对话与 React 19 前端竞态清零**
   - **Turn 2+ 多模态识图不丢失、不拆散并行工具消息**：修复上传对话图片在经历工具调用进入第 2 轮后被意外丢弃的缺陷；修复 OpenAI 适配器合成内联图片消息时把同一轮并行 `role:"tool"` 响应拆断引发的上游 `HTTP 400` 报错。
   - **前端高频交互竞态全面治理**：修复资产中心 6 页签翻页被重置、修改密码输错 401 误踢登录态、切换任务（A→B→A）轮询串台污染、冷会话历史翻页跳页、非 ASCII 响应体流量证据按 UTF-16 长度误裁切、以及工作区编辑器保存变量遮蔽导致 `HTTP 400` 等 31 项前端交互缺陷。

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
#   创建 artex 库、写入无 BOM UTF-8 config.json、构建静态前端并编译校验 artex.exe）
.\scripts\windows\install-win.ps1

# Step 3) 一键拉起绿色 PostgreSQL 并通过 start.bat 守护启动 ARTEX
.\scripts\windows\start-win.ps1
# 打开浏览器访问 http://localhost:8787（首次进入自动跳转 /setup 初始化管理员密码）
# 注：若 PostgreSQL 已在后台运行，日常也可直接运行根目录 .\start.bat

# Step 4) 安全优雅停机
.\stop.bat                    # 仅停止当前仓库目录下的 artex.exe（写入 data\.stop 防止守护重拉，不停数据库）
.\stop.bat -StopDb            # 一并停止当前目录 artex.exe 与本地绿色 PostgreSQL（等价于 .\scripts\windows\stop-win.ps1 -StopDb）
```

**Windows 原生脚本参数与默认值速查**：

| 脚本 | 支持参数与默认值 | 核心行为说明 |
| :--- | :--- | :--- |
| [`scripts/windows/install-win.ps1`](scripts/windows/install-win.ps1) | `-PgBinDir ''` · `-PgDataDir '.\pgdata'` · `-PgPort 5432` · `-DbHost '127.0.0.1'` · `-DbName 'artex'` · `-DbUser 'artex'` · `-DbPassword ''` · `-Addr ':8787'` · `-Proxy '127.0.0.1:8788'` · `-SkipBuild` · `-ForceConfig` | 按显式 `-PgBinDir` → `.\pgsql\bin` → `..\pgsql\bin` → `PATH` → `C:\Program Files\PostgreSQL\*\bin` 自动探测 PG；支持绿色 PG 自动 `initdb` 建库或连接已有 PG；默认保留已有 `config.json`（覆盖需显式传 `-ForceConfig`） |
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

脚本将引导你选择 **① Docker 安装（本地源码构建）** 或 **② 本地编译运行**（可选连接已有 PostgreSQL 或用 Docker 拉起 Postgres，自动生成 `config.json` 并编译内嵌前端的单二进制）。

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
# 编辑 .env：填写强随机 POSTGRES_PASSWORD，可选填入 ANTHROPIC_API_KEY 或 OPENAI_API_KEY

# 2) 本地构建镜像并后台启动 PostgreSQL + ARTEX
docker compose up -d --build
```

- **访问地址**：打开浏览器访问 **`http://localhost:8787`**（首次进入会自动跳转 `/setup` 初始化管理员密码）。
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
  "skill_dir": ""
}
```

| 环境变量 | 作用说明 |
| :--- | :--- |
| `ARTEX_PG_DSN` | 最高优先级的 PostgreSQL 连接串（例如 `postgres://artex:<PASSWORD>@127.0.0.1:5432/artex?sslmode=disable`） |
| `ARTEX_PG_AUTO_CREATE` | 设为 `1` 或 `true` 时允许启动自动执行 `CREATE DATABASE`（首次初始化空集群使用；日常运维建议保持默认关闭，防止库名拼错静默建空库） |
| `ARTEX_KEY_DIR` | 指定 `jwt.key` 独立存放目录（Docker 镜像默认 `/app/keys`，宿主机部署默认在可执行文件同级目录） |
| `ARTEX_SKILL_DIR` | 自定义 `skills/` 根目录路径（默认读取可执行文件同级的 `skills/`） |
| `ANTHROPIC_API_KEY` / `OPENAI_API_KEY` | 初始 LLM 凭据（启动后推荐在 Web UI「系统 → LLM」中管理多套供应商配置链、速率限制与推理强度） |
| `ARTEX_LLM_PROVIDER` / `ARTEX_LLM_MODEL` | 可选初始模型协议与模型名（配合 `ARTEX_LLM_BASE_URL`、`ARTEX_LLM_PROXY` 使用） |
| `ARTEX_NOTIFY_ALLOW_LOCAL` | 设为 `1` 时允许通知推送渠道访问本机环回/链路本地地址（默认拦截以防 SSRF） |

#### 2. 工作模式切换（`general` ↔ `security`）

1. **全局一键切换**：点击左侧导航栏顶部的 **「通用工作 / 安全渗透」** 分段开关，侧栏菜单将即时切换至对应模式的功能集，并同步更新系统 `default_task_mode` 默认值。
2. **按任务独立指定**：在「任务 → 新建任务」弹窗或调用 `POST /api/tasks` 接口时，可显式选择 `mode: "general"`（通用自主工作）或 `mode: "security"`（安全渗透测试）；同一套实例中可同时运行或归档两种模式的任务。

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
├── agent/                 # 双模式智能体编排（general_* 与安全模式提示词、交付物/双图工具集、冷图压缩）
├── server/                # HTTP API / SSE 服务、Engine 调度循环、任务级 LLM 路由、工作区与冷归档
├── db/                    # PostgreSQL 存储层（幂等 schema.sql、探索 DAG、交付物、资产门禁、本地溢出 Spool）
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
