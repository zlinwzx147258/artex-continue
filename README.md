<div align="center">

# ARTEX Continue

**A Crash-Resilient, Dual-Mode 24/7 Autonomous Multi-Agent Platform — Single Go Binary + PostgreSQL DAG + Next.js 16**

[![License: AGPL-3.0](https://img.shields.io/badge/License-AGPL--3.0-blue.svg)](LICENSE)
[![Release](https://img.shields.io/badge/Release-v0.4.3-10b981?logo=github)](https://github.com/zlinwzx147258/artex-continue/releases/latest)
[![Go](https://img.shields.io/badge/Go-1.26+-00ADD8?logo=go&logoColor=white)](go.mod)
[![Next.js](https://img.shields.io/badge/Next.js_16-React_19-black?logo=next.js)](web/package.json)
[![PostgreSQL](https://img.shields.io/badge/PostgreSQL-16+-336791?logo=postgresql&logoColor=white)](docker-compose.yml)
[![Zero-Docker](https://img.shields.io/badge/Native-Zero--Docker_Win_%26_Linux-0ea5e9)](#quick-start)
[![KV Cache & Mihomo](https://img.shields.io/badge/KV_Cache_98%25%2B-Mihomo_Kernel-f59e0b)](#prefix-cache-engine--built-in-mihomo-routing)
[![3-Layer Audit](https://img.shields.io/badge/3--Layer_Audit-550%2F550_Files_%C2%B7_108%2B14_Fixes-8b5cf6)](HARDENING-LOG.md)

**English** | **[简体中文](README_ZH.md)** | **[Full Hardening Log (61 Batches · 108+14 Fixes)](HARDENING-LOG.md)**

[Why ARTEX Continue?](#why-artex-continue) · [Architecture](#architecture) · [Dual-Mode & Prompts](#dual-mode-architecture--prompt-management) · [Prefix-Cache & Mihomo](#prefix-cache-engine--built-in-mihomo-routing) · [Hardening](#production-hardening-snapshot) · [Quick Start](#quick-start) · [Screenshots](#screenshots) · [API & Layout](#api-highlights--repository-layout) · [License](#origin-attribution--agpl-30-license)

</div>

---

**ARTEX Continue (`artex-continue`)** is an open-source, deeply hardened continuation of the archived **ARTEX** multi-agent engine — packaged as a **zero-CGO single Go binary** (`go:embed` Next.js 16 / React 19 UI + embedded `norma` runtime + PostgreSQL 16+). It unifies **General Autonomous Work** (software engineering, deep research, data analysis, 24h operations) and **Authorized Security Assessment** on one crash-resilient 24/7 kernel, features a **DeepSeek / Multi-Provider `97%–99%+` KV Prefix-Cache Engine (`F405` + `F409`)** and a **Built-in Mihomo Traffic Kernel with Optional LLM Routing (`F406`–`F408`)**, runs **natively on Windows and Linux without Docker**, and incorporates **61 hardening batches** (**108 + 14 verified defect/conflict fixes** across a **100% `550/550`-file 3-layer code audit**).

| Global Situational Dashboard | Persistent Exploration & Planning DAG |
| :---: | :---: |
| ![Dashboard](screenshots/dashboard.png) | ![Planning & Exploration DAG](screenshots/graph.png) |

---

## Why ARTEX Continue?

Most single-loop ReAct agent frameworks degrade within **15–30 minutes**: context windows bloat until attention drifts, single-threaded execution wastes wall-clock time and loses everything on a process crash, and running tasks become an unsteerable black box.

| Failure Mode in Typical ReAct Agents | How ARTEX Continue Solves It for 24/7 Runs |
| :--- | :--- |
| **Volatile in-memory state** — one crash or DB blip wipes hours of work | **1. Persistent PostgreSQL Exploration DAG (`goal` → `intent` → `fact` / `deliverable` / `finding`)**: Every milestone, dispatched workflow, evidence node, and artifact lineage edge lives in PostgreSQL. During transient PostgreSQL restarts, `dbGate` parks workers and stages writes to an atomic disk queue (`db/spool`), replaying **`0` dropped writes** before resuming. |
| **Long-chat hallucination & serial bottlenecks** | **2. Event-Driven Stateless Planner + Parallel Worker Pool (`worker ×N`)**: The `planner` wakes in a fresh stateless session per graph event (reading pre-fetched `graph_overview` + persistent `TodoWrite` stage gates). Parallel workers claim isolated `i<intent_id>/` workspaces, cross-search peer traces (`search_all_worker_traces`), and enter a `180s` **Settlement Wrap-Up** window before step/time limits to hand off `exhausted` / `blocked` checkpoints cleanly. |
| **Unbounded context growth across multi-day runs** | **3. Cold-Graph Hierarchical Digest Compaction**: Completed subgraphs fold automatically into high-signal `digest` nodes (`NodesLite` `~20.9×` projection + community partitioning). The planner sees hot frontier + cold digests, calling `expand_digest(id)` on demand without losing raw evidence. |
| **Black-box execution — cannot steer or ask questions mid-run** | **4. Non-Blocking Human Steering & `/btw` Side-Questions**: Use `steer_work` to redirect a running worker mid-flight without killing it, `add_hint` to inject clues, or `set_goals` to wake finished tasks with new milestones. Ask `/btw <question>` on an isolated, image-stripped snapshot without polluting main context, while **Intercept Gate** enforces `allow`/`deny` rules via human approval cards + a separately metered **LLM Judge**. |
| **Torn JSONL writes corrupt entire session histories** | **5. Crash-Safe `fsync` JSONL Transcripts**: Every turn flushes with `f.Sync()`. `LoadTolerant` skips torn NUL segments, salvages valid trailing records, and runs bidirectional `cleanResumed` (`tool_use` / `tool_result` pairing + compaction boundary protection), cutting corrupted history loss from **`55% → 0.03%`**. |
| **Single upstream stall, KV cache thrashing, or image bomb kills cost & uptime** | **6. `97%–99%+` KV Prefix-Cache, Session-Sticky Failover & 5-Layer Vision**: Idle-gated chunked `MicroCompact`, **DeepSeek V3.2 `<think>`-safe reminder folding**, ordered static-first prompts, and FNV-1a session-sticky `llmpool` push KV cache hit rates to **`97%–99%+`**, paired with half-open circuit breakers, a **3-layer streaming watchdog** (`180s` first-byte / `120s` per-token idle / wall-clock), **5-layer vision bomb guards** (`5 MiB / 64 MP / 16,384 px`; `20` images / `16 MiB / 256 MP`), Skills, MCP (`http`/`sse`/`stdio`), 6-channel alerts, and cold archives. |
| **Fragmented proxy boxes, worker IP leaks & MITM chaining conflicts** | **7. Built-in Mihomo Sidecar Kernel & Unified Egress (`/system/proxy`)**: Managed MetaCubeX `mihomo` sidecar (`keyDir/mihomo` `0600` isolation, 1-click installer, masked subscriptions, 7-protocol node builder, live delay/connections/TUN) unifies `mihomo \| manual \| direct` egress — chaining behind Security MITM capture (`Worker → MITM → Mihomo → Node`) or directly in General Mode, with **opt-in 3-state LLM proxy routing** (auto loopback bypass for Ollama/vLLM), fail-closed `WebFetch`, and a **live 8-rule conflict detector**. |

---

## Architecture

```mermaid
flowchart TB
  subgraph UI["Web Console — Next.js 16 + React 19 (Embedded via go:embed)"]
    SW["Sidebar Mode Switcher · /setup Picker · Header Proxy Status Pill"]
    WS["Dual Workspaces: General (8 Tabs + Deliverables) | Security (10 Tabs + Assets/Traffic)"]
    PR["Prompt Center (/system/prompts) & Mihomo Proxy Console (/system/proxy)"]
    HITL["Human-in-the-Loop Chat · Live steer_work · /btw Side-Questions · Intercept Approval"]
  end

  subgraph SRV["Service & Resilience Layer — Go Single Binary (REST /api/* + Same-Origin SSE)"]
    MGR["Task Lifecycle Manager · Scheduler · Deadline Coordinator · Cold Archive Worker"]
    DBG["PostgreSQL Availability Gate + Atomic Local Disk Replay (dbGate + db/spool)"]
    POOL["Session-Sticky LLM Failover Pool · 98%+ Prefix-Cache Engine · 3-Layer Watchdog"]
  end

  subgraph ENG["24/7 Event-Driven Autonomous Kernel — Embedded Norma Runtime"]
    GOALS["Goal & Constraint Decomposer (general_goals / goals)"]
    PLAN["Stateless Event-Driven Planner (general_planner / planner + Persistent TodoWrite)"]
    WORK["Parallel Worker Pool (general_worker / worker x N · Isolated Intent Workspaces)"]
    MAIN["Interactive Coordinator (general_mainagent / mainagent) + /btw Snapshot Engine"]
  end

  subgraph DATA["Persistent Domain & Crash-Safe Storage"]
    DAG[("PostgreSQL Exploration DAG: goal / intent / fact / digest / hint")]
    GEN_DB[("General Mode: task_deliverables (7 Types x 4 States) + Task Artifacts")]
    SEC_DB[("Security Mode: Enterprise Asset Graph + Findings + Immutable MITM Evidence")]
    TX[("Crash-Safe JSONL Transcripts: fsync + Tolerant Loader + Tail Salvage")]
  end

  subgraph EXT["Multimodal Vision, Guardrails, Mihomo Egress & Extensibility"]
    VIS["Native Vision (Anthropic / OpenAI Chat / Responses + 5-Layer Pixel-Bomb Guard)"]
    GUARD["Tool Intercept Gate (Allow/Deny Rules + Human Approval + Metered LLM Judge)"]
    TOOLS["Full Toolchain: Edit / MultiEdit / Bash / WebSearch / Skills / MCP (HTTP·SSE·Stdio)"]
    NET["Managed Mihomo Kernel & 3-Way Egress (Worker/MITM Chain · Opt-In LLM Proxy · Safedial)"]
  end

  UI -->|"REST + SSE"| SRV
  SRV --> ENG
  GOALS --> DAG
  PLAN <-->|"graph_overview / dispatch / prove_goal"| DAG
  WORK -->|"record_fact + cross-worker trace search"| DAG
  WORK -->|"General: record_deliverable"| GEN_DB
  WORK -->|"Security: insert_assets / record_finding"| SEC_DB
  ENG --> TX
  ENG --> POOL --> VIS
  POOL -.->|"Opt-in proxy_llm"| NET
  WORK --> GUARD --> TOOLS --> NET
  SRV <--> DBG --> DAG
```

---

## Dual-Mode Architecture & Prompt Management

ARTEX Continue runs two purpose-built operating modes on one unified scheduling kernel — with **zero cross-contamination** (`F403` invariant) and **100% backward compatibility** for existing security tasks and archives:

| Dimension | General Work Mode (`general`) | Security Assessment Mode (`security`) |
| :--- | :--- | :--- |
| **Primary Mission** | **24/7 Autonomous Engineering & Knowledge Work**: software engineering, deep research, data science, long-horizon ops, technical docs | **Authorized Security Research & Assessment**: 100% preserved upstream workflow with hardened reliability |
| **Built-in Agent Roles** | **5 roles**: `general_goals` · `general_planner` · `general_worker` · `general_mainagent` · `general_assistant` | **8 original roles**: `goals` · `planner` · `worker` · `mainagent` · `auto` · `pentest` · `reporter` · `retester` |
| **Prompts & Templates** | **5 general system prompts + 6 scenario templates** (SWE, Deep Research, Data Analysis, 24h Monitoring, Root-Cause Debug, Tech Specs) | **100% preserved original security system prompts + 5 defensive assessment templates** (diff, rollback & 1-click restore anytime) |
| **Built-in Skills** | `software-engineering` · `deep-research` · `data-analysis` · `long-horizon-ops` | `api-recon` · `playwright-cli` · `scopesentry` (freely composable per agent) |
| **Domain Data & Proof** | **`task_deliverables`** (`report`/`code`/`dataset`/`analysis`/`document`/`artifact`/`milestone` × `draft`→`final`→`verified`→`archived`), atomically linked to DAG `fact` nodes for `prove_goal` | **Dual Enterprise Asset Graph + Exploration DAG** (`exploration_anchors`), `findings` database, immutable HTTP traffic evidence & 1-click `retester` |
| **Network & Toolchain** | Full dev/research tools (`MultiEdit`, `Glob`, `Grep`, `WebSearch`, `WebFetch`); **zero MITM hijack & zero `.edu`/`.gov` false blocks** (direct or `Worker → Mihomo/Manual → Node`) | **Recording MITM proxy** with full-text SQLite indexing (chains cleanly into egress: `Worker → MITM → Mihomo/Manual → Node`); strict fail-closed **AssetGate** scope & `.gov`/`.edu` default blocks |
| **Anti-Stall & Workspace** | `stall.ObserveGeneral` (tracks deliverable/fact velocity — never false-alarms on `findings=0`); **8-tab workspace** + `report.GeneralMarkdown` | `stall.Observe` (per-task dynamic `p90`/`max` finding baseline); **10-tab workspace** + ScopeSentry sync + severity-graded `report.Markdown` |

### Dual-Mode Prompt Management Center (`/system/prompts`) & Mode Picker

- **Transparent Prompt Studio**: Manage all **13 built-in roles** (5 `general` + 8 original `security` + custom `shared` agents) in one workspace. Insert `{{.VarName}}` placeholders at the cursor via **Variable Chips** (validated by Go `text/template` + variable allowlists), run **live template rendering previews**, and inspect the **read-only runtime `code_tail`** (workspace path rules, image/attachment notices, traffic tool blocks) so `Editable DB Prompt + Read-Only Code Tail = Complete Runtime System Prompt` is 100% transparent.
- **Unified / Side-by-Side Diff, Rollback & 1-Click Default Restore**: Compare any two states (unsaved draft, active prompt, historical version, or immutable built-in original default) in **Unified** or **Side-by-Side** diff views, roll back losslessly to any version, or restore original built-in defaults in one click.
- **Wrap-Up, LLM Judge, Scenario Library & JSON Prompt Packs**: Dedicated editors for **Per-Run Wrap-Up**, **Task-Timeout Wrap-Up**, and **Guardrail LLM Judge** prompts; **11 built-in scenario templates** with one-click **Apply to New Task** (auto-filling mode, prompt, and `goal_hint`) or **Apply to Chat**; plus **JSON Prompt Pack Export / Import** (`schema_version: 1`) featuring a zero-write `dry_run` change preview table and `skip` / `overwrite` / `rename` conflict strategies.
- **Lifecycle-Wide Default Mode Selection**: Pick your initial default mode during installation (`install-win.ps1 -DefaultMode general|security`, `install.sh`, `ARTEX_DEFAULT_MODE`, or `config.json`), confirm via the dual-card picker on first-run **`/setup`**, toggle globally anytime from the top sidebar switch, or override `mode` per task.

---

## Prefix-Cache Engine & Built-in Mihomo Routing

- **DeepSeek & Multi-Provider `97%–99%+` KV Prefix-Cache Architecture (`F405`)**:
  - **Zero Hot-Turn Mutation & `<think>`-Safe Folding**: Idle-gated chunked `MicroCompact` freezes `60%–85%` tool outputs while vendor KV cache is warm (`5m` `CacheIdleTTL`, batched `85%` emergency relief + 5-turn cooldown); harness reminders (`TodoReminder`, `SkillInvocation`, notifications, `Settlement`) fold onto trailing `role: "tool"` wire messages so **DeepSeek V3.2** never strips historical `<think>` blocks mid-loop (human & image messages are never folded).
  - **Byte-Stable Prefixes, Sticky `llmpool` & `by_worker` Telemetry**: Immutable `Settlement` tool schemas, forked-prefix `AutoCompact`, static-first prompts + deterministic ordered `graph_overview` JSON (hour-coarsened `{{.Now}}`, stripped volatile timestamps, sorted MCP/Subagent tools), FNV-1a session-sticky failover pinning (reused by `/btw`), Anthropic 4-breakpoint `cache_control`, and 1-decimal `by_worker` cache hit-rate cards on Dashboard & Task Overview.
- **Built-in Mihomo Traffic Kernel & Unified Egress Routing (`F406` · `/system/proxy`)**:
  - **Hardened Mihomo Sidecar**: Zero-new-Go-module `mihomo/` manager (`keyDir/mihomo` `0600` secret storage outside `data/`, random 32-byte Bearer controller secret, loopback-only controller blocked from workers via `safedial`, port-collision probing) with 1-click official kernel installer, masked subscription import, 7-protocol quick node builder, raw YAML editor, live proxy group/delay testing, connection upload/download monitor, kernel logs, and opt-in TUN mode.
  - **Full Worker Takeover, Opt-In LLM Proxy & 8-Rule Conflict Detector**: 3-way mutually exclusive `egress_mode` (`mihomo` | `manual` | `direct`) governs Worker shells/PTY/`WebFetch`/Browser MCP/Enrich/custom scripts, Web Search, Self-Update, Remote MCP, Notifications, and Enrich DNS — plus **optional LLM provider proxy** (`proxy_llm`, default OFF, with 3-state per-profile `Follow Global / Force Direct / Custom` & automatic loopback bypass for local Ollama/vLLM) and **14 resolved proxy/settings conflicts** unified under a header status pill and live 8-rule detector.

---

## Production Hardening Snapshot

Compared to the archived `v0.3.15` snapshot, `artex-continue` (`v0.4.3`) has undergone **61 engineering batches** and a deterministic **3-layer (`L1` file / `L2` cross-module / `L3` system concurrency) audit across `550/550` (`100.0%`) production files**:

| Milestone Area | Scope | Verified Engineering Outcome |
| :--- | :--- | :--- |
| **Baseline Criticals & `T1–T6` Perf** | Batches 1–10 | Fixed **8/8 baseline Criticals (`C-1`–`C-8`)**; startup PostgreSQL `AccessExclusiveLock` relations **`21 → 0`**; batched asset upserts **`115×–575×`**; `MetGoalsSince` **`109×`**; log-redaction pre-gate **`18.9×–59.5×`**; `intercept.Match` **`20 → 1 alloc/op`** |
| **Multimodal Vision & Bomb Guard** | Batches 11–20, 31–37 | Native `BlockImage` across Anthropic / OpenAI Chat / Responses; **5-layer image guard** (`40 MiB` oversized read peak allocation **`40.02 → 0.05 MiB`**); Turn 2+ multi-tool image retention & 24h capability self-healing |
| **24/7 Outage & Crash Resilience** | Batches 21–30, 46–53 | **3-layer streaming watchdog** (eliminated `706.6s` connection blackholes while passing `259.8s` deep-thinking streams); `dbGate` + `db/spool` (`0` dropped writes in live PG outages); `39/39` goroutine panic barriers; corrupted JSONL history loss **`55% → 0.03%`** |
| **`R400` 3-Layer Full-Repo Audit** | Batch 54 (`F402+`) | **`550/550` (`100.0%`)** production files audited (`195` Backend/DB/Ops + `162` Agent/Norma + `193` Web); **`108` confirmed fixes (`14C / 93H / 1M`) + `8` companion fixes**, **`0` false positives (`0%` FP)**, **`24` new `f402_*_test.go` suites** |
| **Dual-Mode & Prompt Governance** | Batches 55–56 (`F403`–`F404`) | Zero-regression `general` + `security` Dual-Mode platform, `/system/prompts` Studio (13 built-in seeds, read-only `code_tail`, 11 templates, `dry_run` JSON packs), `/setup` & Zero-Docker Native Windows PowerShell 5.1/7+ suite |
| **98%+ LLM Prefix-Cache Engine** | Batch 57 (`F405`) | Idle-gated chunked `MicroCompact`, DeepSeek V3.2 `<think>`-safe reminder folding, byte-stable `Settlement` & forked `AutoCompact`, ordered blackboard JSON, FNV-1a sticky `llmpool` & `by_worker` telemetry (`~90% → 97%–99%+` KV hit rate; **`33` `TestF405*` tests**) |
| **Mihomo Kernel & Proxy Unification** | Batch 58 (`F406`) | Managed `mihomo/` sidecar + `/system/proxy` console, `Worker → MITM → Mihomo` chaining, opt-in 3-state LLM proxy, **14 proxy/settings conflict fixes** + live 8-rule detector (**`32` `TestF406*` tests**; **`20/20` Go + `22/22` `norma` pkgs + `34/34` static routes** green) |
| **Responses Cache, Async MITM & Job Guard** | Batches 59–61 (`F407`–`F409`) | Async MITM recording queue (zero `reclaim()` proxy stalls), `http_request` template/dynamic fix & Windows direct `NO_PROXY=*`, Windows Job Object preventing orphan `mihomo.exe` + 60fps collapsible `ProxiesTab`, plus `prompt_cache_key` sticky routing (auto 400/422 fallback), Responses reminder folding, `MaxIdleConnsPerHost=128` keep-alive scaling, shared static Worker `SystemPrompt` + `Compaction.PinnedContext`, and append-only `graph_overview` |

👉 **[Read the Complete 61-Batch Chronicle & 108+14 Fix Ledger →](HARDENING-LOG.md)**

---

## Quick Start

> **Requirements**: **PostgreSQL 16+** (portable zip auto-initialized on Windows, or bundled in Docker) and at least one **LLM API key** (configured via environment variables or visually in **System → LLM** after launch).

### 1. Prebuilt Binaries (Fastest — `v0.4.3`)

Download the ready-to-run single binary archive (embedded Web UI, zero Node.js/Go build tools needed) for **`linux/amd64`**, **`linux/arm64`**, **`darwin/amd64`**, **`darwin/arm64`**, or **`windows/amd64`** (with `SHA256SUMS`) from **[GitHub Releases (`v0.4.3`)](https://github.com/zlinwzx147258/artex-continue/releases/latest)**.  
*(The Windows release `.zip` already bundles `artex.exe`, `start.bat`, `stop.bat`, and `scripts\windows\*.ps1` — pair with portable PostgreSQL below and run `.\scripts\windows\install-win.ps1 -SkipBuild`!)*

### 2. Windows Native — Zero Docker (Recommended on Windows)

Run natively on Windows 10/11 or Windows Server with **zero Docker Desktop, zero WSL2, and zero MSI installers** (compatible with built-in Windows PowerShell 5.1 and PowerShell 7+; run in a **standard non-Administrator** PowerShell window so PostgreSQL `initdb.exe` accepts the token):

```powershell
git clone https://github.com/zlinwzx147258/artex-continue.git
cd artex-continue

# 1) Optional if PostgreSQL 16+ is not already running on port 5432:
#    Download official EDB Windows x86-64 PostgreSQL 16+ binaries (.zip) from:
#    https://www.enterprisedb.com/download-postgresql-binaries
#    Extract into .\pgsql\ (so .\pgsql\bin\initdb.exe and pg_ctl.exe exist).

# 2) Auto-initialize UTF-8/scram-sha-256 .\pgdata (127.0.0.1 only), write UTF-8 no-BOM config.json,
#    and build the embedded single-binary artex.exe (pass -SkipBuild if using a Release artex.exe):
.\scripts\windows\install-win.ps1 -DefaultMode general   # or -DefaultMode security (interactive if omitted)

# 3) Start portable PostgreSQL + guardian-monitored ARTEX on http://localhost:8787
.\scripts\windows\start-win.ps1

# 4) Graceful shutdown (writes data\.stop and stops only this directory's artex.exe; add -StopDb to stop PG)
.\stop.bat
```

### 3. Linux / macOS Native Single Binary

```bash
git clone https://github.com/zlinwzx147258/artex-continue.git
cd artex-continue

# Option A: Interactive installer (Docker or local build + default mode prompt / ARTEX_DEFAULT_MODE)
ARTEX_DEFAULT_MODE=general ./install.sh

# Option B: Manual zero-CGO single-binary build (requires Go 1.26+, Node.js 20+, PostgreSQL 16+)
cd web && npm ci && npm run build:static && cd ..
rm -rf server/webui/dist && cp -r web/out server/webui/dist
CGO_ENABLED=0 go build -tags embedui -trimpath -o artex ./cmd/artex
cp config.example.json config.json   # edit PostgreSQL credentials (or export ARTEX_PG_DSN)
./start.sh                           # listens on http://localhost:9399 by default (pass -addr :8787 to customize)
```

### 4. Docker Compose (Prebuilt GHCR Image or Local Source Build)

```bash
git clone https://github.com/zlinwzx147258/artex-continue.git
cd artex-continue
cp .env.example .env
# Edit .env: set a strong POSTGRES_PASSWORD, optional ARTEX_DEFAULT_MODE=general|security & LLM keys

# Build from local source (Dockerfile.source) and start PostgreSQL 16 + ARTEX on http://localhost:8787:
docker compose up -d --build
# (Prebuilt multi-arch image is also published at: ghcr.io/zlinwzx147258/artex-continue:latest)
```

> **Zero-Backend Browser Preview**: Want to explore the 34-route UI before setting up PostgreSQL or LLM keys? Run `cd web && npm ci && NEXT_PUBLIC_MOCK=1 npm run dev` (or `NEXT_PUBLIC_MOCK=1 npm run build:static`) for an instant interactive mock workspace.

---

## Screenshots

<details><summary>📸 <b>Click to expand all 13 verified platform & security-mode screenshots</b> (Dashboard & DAG shown above)</summary>

| Task Center (Milestones · Modes · Cold Archives) | Live Sessions (Main Agent · Parallel Workers · Tool Traces) |
| :---: | :---: |
| ![Task Center](screenshots/tasks.png) | ![Live Sessions](screenshots/sessions.png) |

| Human-in-the-Loop Chat (Vision Upload · `/btw` · Steering) | Agent Studio (Dual-Mode Built-ins · Prompts · Triggers) |
| :---: | :---: |
| ![Human-in-the-Loop Chat](screenshots/chat.png) | ![Agent Studio](screenshots/agents.png) |

| Multi-Provider LLM Failover Pool & Rate Limits | Tool Intercept Gate & Metered LLM Judge |
| :---: | :---: |
| ![LLM Pool](screenshots/llm.png) | ![Intercept Gate](screenshots/intercept.png) |

| Real-Time Backend Log Stream (Epoch Dedupe · History Scroll) | Security Mode: Findings & 1-Click Independent `retester` |
| :---: | :---: |
| ![Backend Logs](screenshots/logs.png) | ![Vulnerability Findings](screenshots/findings.png) |

| Security Mode: Enterprise Asset Inventory | Security Mode: Force-Directed Asset Coverage Graph |
| :---: | :---: |
| ![Enterprise Assets](screenshots/assets.png) | ![Asset Coverage Graph](screenshots/assets_test.png) |

| Security Mode: Recording MITM Traffic Audit & Immutable Evidence |
| :---: |
| ![MITM Traffic Audit](screenshots/traffic.png) |

</details>

---

## API Highlights & Repository Layout

All `/api/*` endpoints except `/api/health`, `/api/ready`, and `/api/auth/{status,init,login}` enforce JWT authentication and bounded `http.MaxBytesReader` bodies:

| Domain | Key Endpoints | Highlights |
| :--- | :--- | :--- |
| **Health & Outage Spool** | `GET /api/health` · `GET /api/ready` · `GET /api/spool` | Live DB gate state (`503` on `/api/ready` during outage), vision funnel counters, local disk spool metrics |
| **Tasks & Milestones** | `GET / POST /api/tasks` · `POST /api/tasks/{id}/{goals,constraints}` | Per-task `mode: "general" \| "security"`, `llm_profile_ids` failover chain, live milestone wakeup & `allow`/`deny` bounds |
| **General Deliverables** | `GET / POST /api/tasks/{id}/deliverables` · `GET /api/deliverables` | Filter/verify 7 deliverable types across tasks (`kind`, `status`, `q`, `include_content`) with symlink-safe `artifact_path` |
| **Dual-Mode Prompts** | `GET /api/prompts/{overview,export}` · `POST /api/prompts/import` · `POST /api/agents/{key}/prompt/{preview,rollback,reset}` · `/api/prompt-templates` | Live `text/template` preview + read-only `code_tail`, version rollback, 1-click original default restore, 11 scenario templates & `dry_run` JSON packs |
| **Mihomo & Egress Proxy** | `GET /api/proxy/status` · `GET / PUT /api/proxy/config` · `/api/proxy/mihomo/{install,start,proxies,yaml,subscription/fetch,nodes/compile,connections,logs}` | 3-way `egress_mode` (`mihomo` \| `manual` \| `direct`), 1-click Mihomo kernel lifecycle, masked subscriptions, opt-in LLM routing & live 8-rule conflict diagnostics |
| **Workspace & Archives** | `/api/workspace/{list,read,write,upload}` · `/api/task-archives/{id}/restore` | Reparse-point-guarded workspace editor (`wsRealPath`) and lossless cold task archive export/restore |

```text
artex-continue/
├── cmd/artex/           # Single-binary entrypoint (port pre-bind, exit codes 74/75, graceful drain)
├── agent/               # Dual-mode orchestration (general_* + security seeds, static-first prompts, ordered DAG overview)
├── server/              # REST/SSE handlers, Engine loops, /system/prompts & /system/proxy APIs, workspace & archives
├── mihomo/              # Managed MetaCubeX Mihomo sidecar (0600 keyDir isolation, 1-click installer, YAML/node compiler)
├── db/                  # Zero-AEL idempotent schema.sql, DAG, deliverables, prompt_templates, by_worker cache stats, spool
├── llmpool/ & llmrec/   # FNV-1a session-sticky failover circuit breaker + UTF-8-safe raw LLM recorder
├── guard/ & intercept/  # Pre-tool safety rules, human approval gate & metered LLM Judge
├── skills/              # Hot-reloaded skills (software-engineering, deep-research, data-analysis, long-horizon-ops, ...)
├── scripts/windows/     # Zero-Docker Windows PowerShell 5.1/7+ suite (install-win / start-win / stop-win.ps1)
├── third_party/norma/   # Hardened embedded runtime (idle-gated compaction, <think>-safe wire folding, vision, safedial)
└── web/                 # Next.js 16 + React 19 + Tailwind CSS 4 + shadcn/ui static-export frontend (34 routes)
```

### Contributing

Issues and Pull Requests are welcome! Before submitting a PR, verify all zero-regression gates pass without hardcoded secrets or private paths:

```bash
go build ./... && go vet ./... && go test ./...
cd third_party/norma && go test $(go list ./... | grep -v '/noa') && cd ../..
cd web && npx tsc --noEmit && npm run build:static
```

---

## Origin, Attribution & AGPL-3.0 License

- **Open-Source Continuation Lineage**: **ARTEX** and the [`norma`](https://github.com/Autumn-27/norma) runtime were originally created and open-sourced under AGPL-3.0 by **[@Autumn-27](https://github.com/Autumn-27)**. Following the archival and removal of upstream repositories and prebuilt images, **`artex-continue`** continues development from the community-preserved `v0.3.15` snapshot (`mhtsec/ARTEX`, `Glasden/ARTEX`) as a 100% source-buildable, dual-mode autonomous platform. Full modification lineage and copyright notices are documented in [`NOTICE`](NOTICE) and [`CHANGELOG.md`](CHANGELOG.md).
- **Ecosystem Acknowledgments**: Frontend dashboard template derived from [Next.js Shadcn Admin Dashboard](https://github.com/arhamkhnz/next-shadcn-admin-dashboard) (© 2024 Mohammed Arham Khan, [MIT License](web/LICENSE)); intercept approval detail interaction inspired by [AegisHook](https://github.com/RuoJi6/AegisHook/blob/main/web/src/components/CallDetail.vue); asset sync integration with [ScopeSentry](https://github.com/Autumn-27/ScopeSentry); early autonomous exploration inspiration from [Cairn](https://github.com/oritera/Cairn).
- **License ([AGPL-3.0](LICENSE))**: Licensed under the **GNU Affero General Public License v3.0**. Derivative works and modified versions offered as a network/SaaS service must make their complete corresponding source code available under AGPL-3.0.
- **Responsible Use & Disclaimer**: `General Work Mode` is built for lawful engineering, research, analytics, and operations (use `allow`/`deny` constraints and Intercept Gate when automating sensitive environments). `Security Assessment Mode` is provided **strictly for authorized defensive security auditing, code review research, and isolated local lab testing**. Unauthorized scanning or testing against systems without explicit written permission is strictly prohibited. Provided **"AS IS"** without warranty of any kind.
