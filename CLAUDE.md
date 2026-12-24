# CLAUDE.md

This file provides guidance to Claude Code (claude.ai/code) when working with code in this repository.

> Last updated for v0.5.0 (2026-09-21). See `CHANGELOG.md` / `REQUIREMENTS.md` / `.release-please-manifest.json` for release notes.

## Project Overview

NovaWorkbench is a local-first, AI-native developer workbench managing multiple local projects through a Web UI and unifying: AI context (memories / knowledge bases / **Skills**), requirement tracking with AI-driven refinement/analysis/design, Claude Agent-driven code generation with **sub-task orchestration** + **auto commit-push-PR**, `docker compose` run-session management, AI-assisted PR review against GitHub/GitLab/Gitea (with **GPG signing**), **ACL/RBAC** user management, **Agent Server** remote execution (SSH + Node bridge), **weekly reports**, **scheduled tasks**, calendar view, a token-usage dashboard, plus **LaunchSpec (immediate design-and-coding)** and **repository-sync** (design 阶段先 sync origin/`<base>` 再落 `requirements.design_base_sha`)。Backend shells out to **`claude` CLI** (`@anthropic-ai/claude-code`) for full-feature AI tasks(wizard/review/codegen/design) and a direct HTTP OpenAI-compatible channel for lightweight calls(title/description);`claude -p ... --output-format stream-json --dangerously-skip-permissions` as subprocess with project dir as CWD.

## Tech Stack

- **Backend**: Go 1.25, stdlib `net/http` + `database/sql` with three pure-Go drivers (no CGO): SQLite via `modernc.org/sqlite`, MySQL via `github.com/go-sql-driver/mysql`, PostgreSQL via `github.com/jackc/pgx/v5/stdlib`. **SSH/SFTP**: `golang.org/x/crypto` + `github.com/pkg/sftp` (Agent Server remote channel). Go 1.22+ router pattern (`METHOD /path/{id}`). Session auth is **32-byte random hex** derived via `util.NewID` (NOT JWT — no `golang-jwt` dep); SSE uses stdlib `http.Flusher` (NOT WebSocket).
- **Frontend**: React 19 + TypeScript 6 + Vite 8 + React Router v7. **i18n**: `i18next ^26` + `react-i18next ^17` (`frontend/src/i18n/`, 16 zh-CN/en-US module pairs under `frontend/src/i18n/locales/modules/`, LanguageSwitcher in Layout/Login). Lint: `oxlint`.
- **Storage**: SQLite by default (WAL mode, single writer `MaxOpenConns=1`) at `~/.novaworkbench/data/nova.db`; optionally MySQL/PostgreSQL via `NOVA_DB_DRIVER`/`NOVA_DB_DSN` or the 设置→数据库 page (saved to `~/.novaworkbench/dbconfig.json`; env wins; restart required to switch). One-shot data copy: `go run ./cmd/server -migrate [-from <sqlite path>]`. **AES-256-GCM master key** at `~/.novaworkbench/secret.key` (0600, override by `NOVA_SECRET_KEY_PATH`).
- **Dev**: Docker Compose (backend `:9527`, frontend `:5173`).

## Commands

The canonical build is **single-binary**: the frontend SPA is built into `frontend/dist`, copied to `backend/web/dist/`, then embedded into the Go binary via `//go:embed all:dist` (see `backend/web/embed.go`). The resulting Go binary serves the SPA at `/` with a react-router fallback.

```bash
make build                       # frontend build -> copy -> CGO_ENABLED=0 go build -> dist/nova
make build-frontend              # npm ci + npm run build -> backend/web/dist (via scripts/with-node.sh)
make build-backend               # backend only (pair with NOVA_SKIP_FRONTEND=1)
make run                         # dev backend only (frontend HMR runs separately)
make doctor                      # scripts/check-build-deps.sh --with-frontend
make clean                       # remove embedded dist, built binary, .deps-checked sentinel
INSTALL=1 make build             # auto-install missing toolchain via scripts/check-build-deps.sh
NOVA_NODE_BIN=/path/to/node/bin make build   # pin the Node used by the frontend build
scripts/with-node.sh npm run build           # run any command with a Vite-compatible Node (20.19+/22.12+)
SKIP_DEPS_CHECK=1 make build     # bypass the preflight (CI cache)

# Backend (from backend/)
go run ./cmd/server              # dev server on :9527
go run ./cmd/server -migrate -from <src.db>     # SQLite -> MySQL/Postgres one-shot copy
go run ./cmd/server -port N                    # override NOVA_PORT
go vet ./...                     # lint

# Nova CLI subcommands (intercepted by main.go before flag.Parse; install/uninstall Linux-only)
nova install                     # writes /etc/systemd/system/nova.service + daemon-reload + enable --now
nova uninstall                   # removes unit (data dir preserved)
nova version                     # prints Version/Commit/BuildDate (from ldflags)

# Frontend (from frontend/)
npm run dev                      # Vite :5173, proxies /api -> :9527
npm run build                    # tsc -b && vite build
npm run lint                     # oxlint
npm run preview                  # serve the production build

# Docker Compose (repo root)
docker-compose up                # backend (uid 1000) mounts ~/.novaworkbench(+ claude subdir) and $HOME/workspace

# Local dev against PostgreSQL
make run                         # DSN comes from ~/.novaworkbench/dbconfig.json (设置→数据库 page saves it); NOVA_DB_DRIVER/NOVA_DB_DSN env wins
```

Env vars the backend reads: `NOVA_PORT` (default `9527`), `CLAUDE_BIN` (default `claude`), `CLAUDE_TIMEOUT` (default `120s`; 仅用于短调用(摘要/标题)；本地 wizard 阶段改用 `NOVA_STAGE_IDLE_TIMEOUT`+`NOVA_STAGE_MAX_TOTAL_TIMEOUT`), `NOVA_AGENT_TIMEOUT` (default `35m`; Agent Server 远端 design/coding/sub-task SSE ctx 总时长，与 `CLAUDE_TIMEOUT` 不联动), `NOVA_AGENT_IDLE_TIMEOUT` (default `30m`; v0.5.x rolling ctx idle window — Agent Server 远端流静默超过此值才 cancel，与 `NOVA_AGENT_TIMEOUT` 互为正交：idle 防静默、total 防 zombie worker), `NOVA_AGENT_WORKTREE_ROOT` (default `/tmp/nova-agent`; Agent Server 远端 scratch clone / worktree 根目录，后端 `agentWorktreeRootFor(srv)` 与 worker `assertWorkDirInScope` 共用，注入 nohup/systemd/launchd；优先级 env > `agent_servers.worktree_root`（设置→Agent 服务器 每台服务器可单独配置，因各主机磁盘布局不同）> KV `agent.worktree_root`（全局默认）> `/tmp/nova-agent`；`/tmp` 为小 tmpfs 时设为磁盘路径如 `/var/lib/nova-agent` 并重装 worker，不能用软链，worker `/v1/health` 上报 `worktreeRoot`，每次远端执行前 `ensureRemoteWorkerReady` 发现不一致会自动重启 worker 同步；`installNodeWorker` / Check / 每次远端执行 clone 前都会 `mkdir -p` 该目录并写探针校验 worker 用户权限，root 安装时先由 root 预创建并 chown 给 `nova`), `NOVA_AGENT_MIN_FREE_MB` (default `1024`; 建远端 worktree 前根目录所在文件系统的最小剩余空间，不足直接报明确错误), `NOVA_SESSION_SYNC_TIMEOUT` (default `5m`; Agent Server 会话下行同步预算 — 旧固定 60s 对 0.5–3.6MB 的会话转录太紧), `NOVA_SESSION_SYNC_FALLBACK` (default `1`; `0` 关闭「远端会话目录发现式定位」退回只信计算路径 — 应急止血开关, `handler/wizard_remote.go` `sessionFallbackEnabled()`), `NOVA_AGENT_MAX_TOTAL_TIMEOUT` (default `8h`; v0.5.x rolling ctx 绝对 cap，叠在 idle 之上兜底远端 worker 永不退出), `NOVA_SUBTASK_IDLE_TIMEOUT` (default `30m`; v0.5.x 本地子任务 rolling ctx idle window — 本地 claude 静默超过此值才 cancel；surface 时 error_kind=`idle-timeout` 区别于 `stalled`), `NOVA_STAGE_IDLE_TIMEOUT` (default `30m`; 本地 wizard 阶段(方案设计/开发实现/阶段答疑/编排子任务) rolling ctx idle window — 截止时间随每次 stdout 事件**向后滑动**，仍在输出就永不误杀；静默超过此值才 cancel，surface 时终止原因=idle-timeout), `NOVA_STAGE_MAX_TOTAL_TIMEOUT` (default `8h`; 同一批本地阶段的绝对 cap，叠在 idle 之上兜底「一直有输出但永不结束」), `NOVA_DB_DRIVER` (`sqlite` default | `mysql` | `postgres`), `NOVA_DB_DSN`, `NOVA_DB_PATH` (sqlite file), `NOVA_AUTOINSTALL` (default `1`; `0` disables preflight auto-install), `NOVA_SKIP_FRONTEND` (pair with `make build-backend`), `NOVA_SECRET_KEY_PATH` (AES master key override), `NOVA_SCHED_INTERVAL` / `NOVA_SCHED_CONCURRENCY` / `NOVA_SCHED_MAX_LATENESS` (scheduler tick tuning), `NOVA_SUBTASK_CONCURRENCY` (sub-task process-level OOM cap;两条路径共享), `NOVA_AUTH_DISABLED` (auth bypass, `middleware/auth.go`), `NOVA_ORCH_STALE_AFTER` (orchestration self-heal stale threshold), `NOVA_AGENT_WORKER_SOURCE_DIR` / `NOVA_CLAUDE_HOME` / `CLAUDE_CONFIG_DIR` (agent server + claude home), `NOVA_LLM_HTTP_TIMEOUT` (default `30s`; 直接 HTTP LLM 通道「轻负载」调用超时——标题/描述提炼、commit message)、`NOVA_LLM_HTTP_HEAVY_TIMEOUT` (default `5m`; 直接 HTTP LLM 通道「重负载」调用超时——实施计划拆子任务(8192 max_tokens)/报告转知识/PDF 转 Markdown/想法转需求/Mermaid 图)。30s 的旧上限会让「拆分子任务」必然超时并降级为 1 个子任务，故重负载单独放宽), `GITHUB_TOKEN` (skill install fallback). The frontend reads `VITE_API_BASE` (default `http://localhost:9527`).

## Architecture

`cmd/server/main.go` wires everything; ~220 routes registered on a single `http.ServeMux` (Go 1.22 method+path pattern). Dependency flow:

```
handler/  ->  service/  ->  *db.DB (model/ holds structs, no behavior)
                |
        llm.Gateway (claude CLI subprocess + direct HTTP LLM)
        store.JobStore (in-memory ring buffer of background jobs, cap 50)
        platform.Client (github/gitlab/gitea HTTP)
        scheduler.Scheduler (scheduled_tasks + orchestration_batches ticks)
```

### Layering (`backend/internal/`)

16 sub-packages: **业务层** `handler/` (88 files, one struct per resource; `response.go` envelope + SSE helper) / `service/` (51 files, 业务逻辑 + 原始 SQL, no repository abstraction) / `model/` (15 files, 纯 struct + JSON tags) / `util/` (`NewID(prefix)` `<prefix>_<8 hex chars>` + claude session slug 编解码) / `middleware/` (`Logger` + `CORS` + `Auth` + `RequirePermission(aclSvc, key)`); **基础设施** `db/` (三方言连接 + `*db.DB` 包装,`Ident`/`OnConflict`/`$N` 占位符) / `llm/` (Claude CLI 网关 `Gateway` + 直接 HTTP LLM 通道 `httpchat.go` + Skills 注入 `inject_skills.go`) / `platform/` (`Client` 接口 + GitHub/GitLab/Gitea + GPG 签名 + commit-language 检测) / `preflight/` (运行时依赖探测/安装) / `prompt/` (按 `requirement.kind` 切分的角色无关 prompt 片段) / `secret/` (AES-256-GCM 主密钥管理,master key 在 `~/.novaworkbench/secret.key` 0600) / `scheduler/` (两独立 tick loop:`scheduled_tasks` 30s + `orchestration_batches` 10s) / `ssh/` (SSH/SFTP 客户端 + agent-worker HTTP transport) / `store/` (`JobStore` ring buffer cap 50) / `version/` (ldflags 注入 `Version`/`Commit`/`BuildDate`) / `servicemgr/` (`nova install/uninstall` 写 systemd unit,Linux `//go:build linux` + 其他平台 stub). `main.go` 共享 `store.NewJobStore(50)` 给 9 个 handler:`WizardHandler` / `RunnerHandler` / `ReviewHandler` / `SubTaskRunner` / `ReportHandler` / `MergeHandler` / `RequirementHandler` / `AgentServerHandler` / `PreflightHandler`. 注:`ScheduleExecutor` 不接 sharedJobs,由 `handler/schedule_executor.go` 自管 goroutine.

### Database layer & migrations (`internal/db/`)

`db.Init(cfg)` opens the driver selected by `LoadConfig()` (env > `dbconfig.json` > sqlite default) and runs `migrate()`. SQLite keeps WAL + `MaxOpenConns=1`; MySQL/Postgres get a small pool. The schema lives in one canonical SQLite-flavored DDL block (`schema.go`); `fixupSchema` translates it per dialect (Postgres: `DATETIME`→`TIMESTAMP`; MySQL: indexed `TEXT`→`VARCHAR`, backticked `` `key` ``, expression defaults `DEFAULT ('…')` on TEXT). Statements run one by one; idempotency relies on per-dialect "duplicate column"/"duplicate key name" error matching.

Services hold `*db.DB` (not `*sql.DB`) — a thin wrapper that rebinds `?`→`$N` on PostgreSQL (`Exec`/`Query`/`QueryRow`/`Begin`), quotes reserved identifiers via `Ident` (the `key` column is reserved in MySQL), and builds upsert suffixes via `OnConflict` (`ON CONFLICT … DO UPDATE` vs `ON DUPLICATE KEY UPDATE`). **Conventions for new SQL**: write `?` placeholders, go through the wrapper, use `Ident`/`OnConflict` where relevant. New columns still follow the ad-hoc pattern: append an `ALTER TABLE` to `alterColumns` in `schema.go` — no separate migration files.

`db.Migrate(src, dst)` copies the **44 tables listed in `copyOrder`** parent-first, preserving IDs and skipping duplicate PKs; it backs both the `-migrate` CLI flag and `POST /api/settings/database/migrate` (settings UI). (`copyOrder` is a hand-maintained subset of the schema — the issue-monitor tables are not in it.)

**38 tables** (`schema.go:14,31,46,86,107,122,142,149,156,170,180,193,199,211,224,235,258,276,288,298,306,314,321,332,341,350,367,400,439,466,516,638,669,716,743,776,829`):

| 表 | ID 前缀 | 一句话 |
|---|---|---|
| `projects` / `memories` / `knowledge` | `proj_` / `mem_` / `kb_` | 项目元数据 / 跨项目 AI 记忆 / 文档扫描条目(upsert by source_ref/source_type) |
| `requirements` / `conversations` / `refinement_chats` / `coding_chats` | `req_` / (uuid) / (PK=req_id) | 需求+kind/status/design_docs/calendar(+`parent_id` 主/子需求,仅一层、同项目,与 `source_requirement_id` 转需求溯源语义不同;`PUT /api/requirements/{id}/parent`,删除主需求时子需求自动脱离) / Claude 会话 / 分析师会话 / 开发者会话 |
| `project_run_configs` / `platform_tokens` / `roles` / `acl_roles` / `permissions` | (PK=proj_id) / `tok_` / 固定 / `arole_` / 固定 | docker-compose run 配置 / GitHub/GitLab/Gitea Token / **AI persona**(注 system prompt) / **RBAC 角色**(`RequirePermission` 用) / 权限枚举 |
| `settings` / `claude_configs` / `weekly_reports` / `job_logs` / `token_usage` | (PK=key) / `ccfg_` / - / (PK=job_id) / `tu_` | KV 设置 / 多 Claude 配置 / 项目周报 / Job 持久化日志 / LLM token 用量 |
| `users` / `acl_role_permissions` / `acl_user_roles` / `user_projects` / `sessions` | `usr_` / 复合 PK / 复合 PK / 复合 PK / 32-byte hex | ACL 用户(含 `locale`) / 角色-权限 / 用户-角色 / 用户-项目授权 / **session token**(非 JWT) |
| `project_stars` | 复合 PK(`user_id`+`project_id`) | **按用户**的项目星标(`/projects` 置顶 + Dashboard 排序);`user_id` 刻意不加外键(`NOVA_AUTH_DISABLED` 注入的合成 `admin` 在 `users` 中无行),`Purge` 显式清理 |
| `skills` / `agent_servers` / `sub_tasks` / `orchestration_batches` / `scheduled_tasks` | `skill_` / `agent_` / `st_` / `ob_` / `sched_` | AI Skills(`.claude/agents/`) / 远端 Agent 主机(凭据 AES-256-GCM 加密) / 需求子任务(`task_kind` 区分普通实现 / 需求级 Review 轮次) / 子任务批派发 / 定时任务(design/coding/design_and_coding) |
| `issue_monitors` / `issue_monitor_pending_launches` | `im_` / `imp_` | GitHub Issue 监控配置 / 待启动开发的 Issue 队列 |
| `code_reviews` / `code_review_attachments` | `crv_` / `att_` | **Review 会话**(分支 Review + PR Review + **需求级 Review**(`review_type='requirement'`,带 `requirement_id`/`role_key`)共用,持有描述/状态/`result_md`/`findings_json`/P0·P1·P3 计数/`goal_met`,以及 `model`/`claude_config_id`/`agent_server_id` 执行绑定 + `claude_session_id` 供追问 `--resume`) / Review 会话的附件(逐列照抄 `requirement_attachments`,owner 列为 `review_id`) |
| `code_review_followups` | `crf_` | **Review 追问**(一行一问一答,`resumed` 记录是否续接了原 Review 会话;`CodeReviewService.Delete` 显式清理,不依赖 SQLite 不生效的 FK CASCADE) |
| `code_review_revisions` | `crr_` | **Review 报告版本**(一行一版,`rev_no` 按 review 从 1 递增,`trigger_kind` 区分 `initial`/`regenerate`;`code_reviews` 只存「当前版」,所有既有读路径不变,本表是其身后的历史——这正是「基于对话重新生成」敢点的原因:被替换的那版仍可读、可切回。`trigger_kind` 而非 `trigger`,后者在 MySQL 是保留字) |
| `requirement_qa_turns` | `qat_` | **阶段答疑轮次**(一行一问一答,`stage` 区分 design/coding;`session_id` 是本轮运行的 QA 会话(首问 fork 时预铸),`source_session_id` 是 fork 来源的阶段会话快照,`resumed` 记录本轮是否真的续接了会话上下文;源会话重跑后 `source_session_id` 失配 → 自动重新 fork,旧轮保留。**本表 `session_id` 是答疑流程唯一写入的会话列**——`requirements.design_session_id`/`coding_session_id` 全程只读,答疑零污染) |
| `cross_requirement_qa_turns` | `xqat_` | **跨项目需求 · 方案调整对话轮次**(一行一问一答,owner 列 `cross_requirement_id`,**没有 `stage` 列** —— 一个 xreq 只有一条线程)。`session_id` = 线程自己的会话,`source_session_id` = fork 来源的**整体方案会话**快照(方案重跑后失配 → 重新 fork)。答案由后端落库,并被下一次方案作业当「调整讨论记录」读进提示词 |

> **`roles` vs `acl_roles`**: 两个"角色"语义独立。`roles` = AI persona(由 wizard/review 注入 system prompt);`acl_roles` = RBAC 角色(由 `middleware/auth.go` `RequirePermission` 消费)。

### Authentication & ACL

ACL 落地在 7 张表(`users`/`sessions`/`acl_roles`/`permissions`/`acl_role_permissions`/`acl_user_roles`/`user_projects`);`handler/acl.go` 注册 `/api/acl/{users,roles,permissions,...}`。`middleware/auth.go:78` 的 `RequirePermission(aclSvc, "perm.key")` 守卫路由级权限;未登录返回 401。前端 `utils/auth.tsx` 提供 `AuthProvider` + `useAuth`,401 时跳 `/login`。**Session token 是 32-byte random hex(非 JWT)**;首次启动 seed admin 账户并把随机密码打到日志。`users.locale` 列支持每用户语言偏好(`PUT /api/auth/locale`)。

### Agent Servers (`agent_servers` + `secret` + `ssh` + `agent-worker/`)

远端执行资源: 把"本机"换成一/多台 Linux/macOS 远端服务器,Claude CLI 任务在远端运行,需求数据由本地数据库统一管理(经 git worktree 同步 + `--resume` 多轮开发)。链路:`llm.Gateway.BuildRemoteEnvPairs*` 构造 env → `ssh/client.go` SSH → 目标机 `agent-worker/server.mjs`(Node 18+)listen `127.0.0.1:7000` → 调本机 `claude` CLI。**凭据**(SSH Key / 密码)**用 AES-256-GCM 加密**存 `agent_servers.auth_value`,master key 在 `~/.novaworkbench/secret.key`(0600);API 响应 `auth_value` 字段 `json:"-"` 屏蔽,前端只看到 `auth_value_set: true/false`。`servicemgr_linux.go` 实现 `nova install`(写 `/etc/systemd/system/nova.service` + `daemon-reload` + `enable --now`);UI 在 `SettingsAgentServers.tsx`(`/settings/agent-servers`),含 check / install 实时 SSE 流。

**远端会话往返(上行 push / 下行 pull)** — `handler/wizard_remote.go`。Claude CLI 把会话转录写在 `$HOME/.claude/projects/<slug-of-cwd>/<sid>.jsonl`,`slug = util.EncodeClaudeSlug(cwd)`。**「算」出来的路径只是假设**:远端 work root 可能在跑完与下载之间变了(`NOVA_AGENT_WORKTREE_ROOT` / `agent_servers.worktree_root` / KV `agent.worktree_root`)、CLI 会解析 cwd 里的符号链接(`/tmp` → `/private/tmp`)、worker 的 `HOME` 可能与 SSH 会话不同 —— 假设落空时旧实现**静默**丢掉转录(`ErrRemoteDirMissing` 被吞),下一次追加任务只能以全新会话启动,上下文全丢(req_6a9b88dd80fe8f01)。三条修复:①**发现式定位** `resolveRemoteSessionDir` / `chooseRemoteSessionDir`(纯函数、可单测)先探计算路径,再用一次 `ls -1 <root>/*/<sid>.jsonl` 反查真正持有该会话文件的目录,其次按 slug 名 / slug 子串(realpath 分歧)匹配;②**下行按 sid 精确拉取**而非整目录搬运(消除跨需求污染 + 传输量无界),落到**两个**本地目录(既有候选 slug 目录 + requirement worktree slug 目录,后者按需创建),超时可配 `NOVA_SESSION_SYNC_TIMEOUT`(默认 5m,旧固定 60s),每条路径都有日志(不再静默);③**跨机回源**: `requirements.session_server_id` 记录「会话文件当前在哪台机器」(`agent_server_id` 记的是「这次开发在哪台跑」,换机器会被覆盖),上行前 `ensureSessionAvailableLocally` 从旧机器把转录拉回本机再推给新机器 —— 「换一台 Agent Server 也能继续会话」由此成立。远端分支另需回写 CLI 真实上报的 session id(`persistRemoteCodingSession`),否则 DB 一直指向 pre-mint 的 UUID。`handler/review_remote.go` 的远端 Review **没有**这套上下行同步(同源问题的另一个入口,本次未处理,代码里有注释指向本节)。

### Sub-tasks & Orchestration

需求在 coding 阶段可被**自动拆分为子任务**(`handler/wizard_subtask.go` + `wizard_orchestration.go`),由 `scheduler/orchestration_queue.go`(10s tick)派发,经 `handler/sub_task_runner.go` 执行;UI 在 `components/SubTaskPanel.tsx`。`scheduled_tasks` 表 + `handler/schedule.go` 支持 `design`/`coding`/`design_and_coding` 三种**一次性或 cron 周期(每天/每周)**定时任务(`scheduler/scheduler.go` 30s tick, 并发 2);UI 在 `SchedulesPage.tsx`(`/schedules`)。

**执行准入(两条路径共享)**: `service/project_limiter.go` 的 `ProjectLimiter` 是**按 `project_id` 的内存闸门**——编排 tick 与 `SubTaskRunner.Run`(含手动 重做/继续)都先过项目闸门、再过**进程级 OOM 上限**(env `NOVA_SUBTASK_CONCURRENCY`,两条路径共享同一 chan),顺序固定以免互锁。闸门上限来自 KV 设置 `subtask.concurrency`(默认 1,**按项目独立生效**),tick/Run 每次入口 `SetMax` 刷新 → 改设置 ≤10s 生效无需重启。tick 满槽时**不认领 DB 行**(行保持 pending,卡片显示「排队中」);手动路径则轮询等待。**失败自动重做**: `subtask.auto_retry`(默认 **false**,即默认手动恢复)+ `subtask.retry_max`,开启后 tick 在「无 pending 可认领」时经 `SubTaskService.ReArmErroredForRetry` 把 `error` 子任务翻回 `pending`(`sub_tasks.retry_count` 计数封顶,镜像 `summary_attempts` 模式),仅作用于编排子任务。三项配置在 `GET/PUT /api/settings/subtask` + `SettingsSubTask.tsx`(`/settings/subtask`,复用 `setting.llm` 权限键)。**思考过程**:手动子任务(`source='manual'`)的模型 thinking 文本由 `thinkingCollector`(`handler/thinking_collector.go`,本地 `runClaudeStream` 与远端 `parseStreamJSONFromReader` 共用)采集,上限 256 KB,`finishSubTask` 落到独立表 `sub_task_thinking`(不进 List 载荷,`DeleteByIDs` 显式清理),报告卡片展开时经 `GET /api/requirements/{id}/sub-tasks/{sid}/thinking` 懒加载。**v0.5.0 新增**:`sub_task_runner` 支持删除失败的子任务并清理其 Claude session;手动启动子任务(`SubTaskRunner.Run`)可选择会话模式(新会话 / 续接);编排子任务按 project 闸门排队。

**「无主」pending 行 = 永远「排队中」(2026-11 修复)** —— `pending` 行只有两类合法归属:有 `batch_id`(编排子任务,由 `ClaimNextPending(batch_id)` 认领)或有 `job_id`(已派发的手动/Review/push_pr 行,在项目闸门前等待)。**两者皆空的行没有任何派发器拥有**:编排 tick 按 batch 认领看不到它、手动路径只在用户显式操作时才跑(而重做/继续/追加调整/删除全部按终态设门禁)、开机自愈 `RecoverInterrupted` 又**只覆盖带 `job_id` 的行**(2026-11 后续修复:带 `parent_subtask_id` 的子行现在也归开机自愈管,详见下节「子任务卡在运行中」)——于是它永远停在「排队中 · 等待项目空闲」,且**无法启动、无法取消、连删除都不行**(删除要求 `status='error'`)。本例:需求 `req_e896c6db7b6d37ac` 第 2 轮 Review 的 P1 修复任务 `st_4902e8300e10184f` 就这样卡死,导致「修复 → 回归 Review → 直到 P0/P1 清零」的闭环**永远不收敛**。两处修复:①`handler/review_subtask.go` 的 `CreateFixes` 改走 `runner.NewPendingSubTask`(建行 **+** 建 job **+** 预铸 session id)再 `go runner.Run(...)`——它曾是全代码库**唯一**一个「建了行却不派发」的 sub_task 生产者;②兜底自愈 `scheduler/orchestration_queue.go` 的 `selfHealOrphanPending`(每个 tick 跑一次)按精确签名 `status='pending' AND job_id='' AND batch_id=''` 挑出孤儿并经 `SubTaskExecutor.DispatchOrphanSubTask` 重新派发。**年龄门槛用 `updated_at` 而非 `created_at`**(60s):`RedoReset`/`ContinueReset` 是**原地**翻回 pending 并把 `updated_at` 刷成 now,按 `created_at` 过滤会与那个几毫秒的派发窗口抢跑同一行、起两个 claude 进程;认领用 `ClaimOrphanPending` 做 compare-and-set(重跑完整谓词),只有一方能赢。前端相应把「pending 且无 job 且无 batch」从 `statusQueued` 拆成 `statusNotDispatched`「等待启动 · 尚未派发」并配琥珀色,别再把卡死状态伪装成排队。

**破坏性命令守卫:变量静态解析(2026-11)** —— 守卫(`handler/destructive_guard.go` + `destructive_guard_vars.go` + `destructive_guard_shell.go`)拦截子任务里会删/移工作目录的 Bash 命令。判定落在**操作数**上,操作数**静态解析不出来就一律 fail closed**(`hasUnresolvableMeta`:含 `$`、反引号、`~`、`!`、重定向符、引号等一律算「可能指向工作目录」)。这条 fail-closed 原本是对的,但把极常见的写法一并误杀:`TREE=/tmp/p1repro/tree` … `rm -rf "$TREE"` —— 变量不可解析,可它绑的就是一个普通字面量路径,显然不是工作目录。代价是实的:`st_1ade1c126af93917`(P1-2 修复子任务)造假设备树复现隔离检查漏报,整条子任务被 kill(报「禁止删除工作目录或其父目录。」)。

修法**不是**再加一条白名单(换个变量名、换个引号形态又会被拦),而是**把变量解析出来,再用同一套路径规则判它解析后的值**——所以放行的是「这个路径确实不在工作目录」,不是「这个写法看着眼熟」。三条解析规则都按 **shell 语义**定,不是猜:

- **只认独立赋值**:`VAR=x` 作为独立语句才对后续语句生效;`VAR=x cmd` 这种前缀赋值**不影响 cmd 自己参数的展开**(实测 `TREE=old; TREE=new echo "[$TREE]"` → `[old]`),所以不作为依据。
- **按语句顺序**:`rm -rf "$TMP"` 写在 `TMP=$(mktemp -d)` **之前**时,删的是 TMP 的**旧值**,不是临时目录 ⇒ 拦截。守卫因此**按序遍历**语句、边走边累积绑定,而不是全命令扫一遍。
- **最后一次赋值生效**:shell 里后赋值赢,所以 `TREE=/tmp/x` 后又 `TREE=<工作目录>` ⇒ 拦。

值本身必须**可静态判定**才解析:纯字面量(可带引号、可含空格)才认;含 `$`、命令替换、`~`、glob、`;` 一律**仍然 fail closed**(`literalPathValue`)。`mktemp -d` 单独算一类(`varTempDir`):它在系统临时目录下,**不可能是工作目录**,但要继续受「整条命令里该变量有且仅有一次赋值」+「命令里没有 `TMPDIR=`」+「后缀无 `..` 段」三条约束(`mktempVars`)。解析出值后**照常判危险**:`TREE=<工作目录>`、`TREE=..`、`TREE=<工作目录的父目录>` 全部照拦;`TREE=/tmp/x` 放行。**新增子目录后缀也支持**:`"$TREE/src"` 解析成 `<值>/src` 一起判。

顺带**堵掉三个等价绕过**(守卫是最后一道防线,换个写法就能删工作目录等于没有守卫):①**命令替换** `$(rm -rf <wd>)` / 反引号 —— 分段器把替换留在同一段里,外层根本看不到里面的 `rm`,现在按 `sh -c`/`eval` 的同款口径递归分析(`commandSubstitutions`);单引号里的不算(不执行),双引号里的算(会执行)。②**绝对路径的二进制** `/bin/rm -rf <wd>` —— 按 basename 匹配(`isDestructiveBinary`),`/bin/rm` 就是 `rm`。③**`rm -r` 不带 `-f`** —— 非交互 shell 里它照样删掉整棵树,原来却因为「没有 force 标志」被判为非破坏性(而 `rm --recursive` 又被拦,两者不一致);现在**递归就是破坏性**,判不判由操作数决定,`rm -r build/` 照常放行。另加 **`find . -delete`**(`find -exec rm -rf {} +` 同理)—— 它和 `rm -rf .` 等价,会清空工作目录;但 `find . -name '*.o' -delete` 这种**按名字筛选**的定向清理照常放行(`findIsTreeDeleting` 区分「删整棵树」与「删子集」)。

另外**相对路径基准跟着 `cd` 走**(`noteCds`):`cd .. && rm -rf <名字>` 瞄准的就是工作目录,原来按「工作目录的相对路径」判会放过。`cd` 目标**不存在**时 shell 的 cd 失败、cwd 不变,守卫也照此处理(`os.Stat`);`cd` 目标**无法静态解析**(`cd ~`、`cd $X`)时基准视为未知,相对操作数一律 fail closed。

**残留风险**:变量若被展开成 `/../../<工作目录绝对路径>` 仍能打到工作目录——那需要子任务**刻意**拼出工作目录路径,不是误伤形态;守卫的定位本来就是「防误删工作目录」而非通用沙箱(见文件头注释)。

**子任务卡在「运行中」且点停止无效(2026-11)** —— 需求 `req_0ee0bfd8de6f5da6` 的修复子任务 `[P1-4] device_inputs 用 git ls-files…`(`st_b1c4395863f9581f`)自 17:13 起一直显示「运行中」、日志空白,点「停止」后卡片**立刻又变回「运行中」**。根因是三段叠加,缺一不可:①**进程死在运行中** —— `job_logs` 没有该 job 的任何行(运行期的 `Save` 在 defer 里,进程被 kill 就没落地),JobStore 是纯内存(cap 50)也没有它,但 DB 行还停在 `running`;②**开机自愈够不着它** —— `RecoverInterrupted` 的 pass 1 谓词是 `status IN (running,pending) AND batch_id='' AND parent_subtask_id=''`,pass 2 要求 `batch_id!=''`,而 `batch_id='' AND parent_subtask_id!=''` 这一类(`CreateFixes` 的修复子任务 / `Recheck` 的轮次子任务 / `CreateAdjustment`)**没有任何一条自愈路径覆盖** ⇒ 永久卡住;③**点停止也救不回来** —— `StopSubTask` 在 JobStore 里找不到 job 时直接 `409 JOB_GONE`、**一行 DB 都不写**,行继续停在 `running`;而 `running` 恰恰是前端**唯一没有任何按钮**的状态(继续/重做只渲染在 `error`/`stopped` 行,删除只认 `error`)⇒ `running` 行是**用户无路可走的死局**。

四处修复,都是「状态机不许把用户的操作undo掉」这个方向:

- **F1 `MarkRunning` 改 compare-and-set**(`service/sub_task.go`):`UPDATE … WHERE id=? AND status != 'stopped'`,返回 `(time.Time, bool, error)`,bool = 是否抢到。原先是无守卫的 `WHERE id=?` + 调用点前的只读 `Get` 检查 ⇒ 用户在两者之间点停止,派发 goroutine 仍会把行改回 `running`(就是「点停止又变回运行中」)。**谓词刻意是 `!= 'stopped'` 而不是 `IN ('pending','running')`**:上一轮的 `Finish` 可能落在 `ContinueReset` 与本次 `MarkRunning` 之间把行写成 `done`,收紧谓词会让用户的「继续」静默失效。**它不是互斥锁**(同一行两次 `MarkRunning` 都会成功)——单派发权由 `ClaimNextPending` / `ClaimOrphanPending` 负责。四个调用点(`sub_task_runner.go` / `push_pr_shell.go`×2 / `push_pr_base.go`)在 CAS 失败时**放弃执行**,不 spawn claude、不跑 git。MySQL 的 `RowsAffected` 是「变了的行数」而非「匹配的行数」,所以 0 行时会回读一次状态区分「用户停了」与「什么都没变」。
- **F2 `StopSubTask` 不再是死路**(`handler/wizard_subtask.go`):JobStore 里 job 缺失 / 已终态时,不再 409,而是把行落到 `stopped`(新 service 方法 `MarkStoppedWithReason`,横幅里多一行「后台任务已不存在…」),返回 200。远端执行仍 501、行本来就不是 running 仍 409 NOT_RUNNING。
- **F3 开机自愈覆盖子行**(`service/sub_task.go` `RecoverInterrupted` 新增 pass 1b):`batch_id='' AND parent_subtask_id!=''` 的 `running` 行 → `error`;`pending` 行**只在带 `job_id` 时**才翻(带 job 的说明派发它的 goroutine 随进程死了,没人会再跑它;**不带 job 的必须留在 `pending`** —— 那是孤儿清扫 `ListOrphanPending` 的救援对象,翻了它就废掉了这条自愈链)。旧的「子行刻意排除」理由是「不静默重跑子行」,但 `RecoverInterrupted` 本来就只翻状态、不重跑 —— 而排除的代价是这类行**彻底无路可走**。
- **F4 终态写不许覆盖 `stopped`**:`finishInternal` / `FinishWithPhases` 的 `UPDATE` 加上 `AND status != 'stopped'`。原先它们是 `WHERE id=?` 无守卫写,而 `finishSubTask` 的停止对账分支是**读**——停止落在读与写之间,行就被晚到的 `Finish` 复活成 `done`。同理 `push_pr` / `push_base` 的 defer 里那个无守卫 `Finish` 会把用户停掉的行改回 `done`。

配套:`store.JobStore` 的环形缓冲**不再驱逐正在运行的 job**(原先无条件覆写 `ring[next]`,50 个新 job 就能把一个活着的挤出去),而是**优先回收已结束的槽位、槽位全忙就扩容** —— 因为「这个 job 还活着吗」正是靠查这个缓冲回答的,活着的 job 被挤出去会让「还在跑」和「已经没了」长得一模一样。

**残留**:①只有编排子任务有心跳(`batch_id_seq_run`),`batch_id=''` 的行**没有运行时看门狗** —— 进程重启才能自愈;要根治需要给子任务行加独立心跳。②`StopSubTask` 在 `MarkRunning` 之后、spawn claude 之前有一段准备工作目录(建 worktree,可能是分钟级),那段里 `job.Cancel()` 是空操作(`job.SetCmd` 还没调),所以 F4 补了一次「spawn 前复查行状态」,但**用户点停止到进程真正起来的竞态**仍未完全消除。



拆分(`POST /api/requirements/{id}/split`)的候选列表是**进程内内存态**(刷新页面即丢,CLAUDE.md 既有的「候选列表是临时的」定位不变),但状态必须**可发现**:弹窗关掉再打开,用户要能看到上一轮拆分的进度与候选,而不是被迫重跑一次 AI。

- **`splitRuns` 登记处**(`handler/requirement_split_registry.go`)—— 一次拆分运行的唯一权威事实来源:`byJob[jobID]` 存状态/候选/错误/执行环境,`latest[reqID]` 存「这个需求最近一次拆分是哪一个 job」(**恢复的钥匙**)。容量上限 32,淘汰时**只淘汰已结束的 run**,正在跑的那一轮永不淘汰(否则用户重开弹窗接不回)。`splitLocks` 退化为纯并发闸门(同一需求同时只允许跑一次),职责不重叠。登记必须**在 `locks.acquire` 成功之后、`writeJSON` 之前**:抢锁失败时若已登记,`latest[reqID]` 会被一个根本没跑起来的 job 覆盖,正在跑的那一轮就从「最近一次拆分」里消失。
- **`GET /api/requirements/{id}/split/state`** —— 读端点,回 `{status: none|running|done|error, job_id, running, error_message, candidates[], references[], model, exec_env, agent_server_id, created_at, finished_at}`。「没跑过」是 **200 + `{status:"none"}`**,不是 404。登记处与 JobStore 解耦,所以 job 被 ring buffer(cap 50)淘汰后,状态与候选仍然拿得到。确认落库成功后 `ConfirmSplit` 调 `consumeLatest(reqID)`,该 run 随即读作「不存在」—— 重开弹窗回到配置阶段,不会看到一份已经落过库的旧候选。
- **SSE 终帧契约** —— `GET .../split/{job_id}/stream` 的 `job_done` 帧:`result` 是**对象** `{"tasks":[...], "references":[...]}`(旧实现塞裸数组,前端读 `result.tasks` 恒为 undefined,拆分在 UI 上一直是坏的),并带 `error_message`(后端给的用户可见中文失败原因)。前端解析器同时兼容裸数组 / `{tasks}` / `{candidates}`。run 的终态必须在 `job.Finish` **之前**写进登记处 —— `store.Job.Finish` 会关闭订阅者 channel,订阅者醒来时读到的必须是已填好的状态。
- **「互相参考」由模型以架构师视角判断**(`prompt/split.go` 的 `SplitJSONContract` 第 9 条 + `NormalizeSplitOutput`)—— 这一层人眼很难自己判断(11 个候选就是 55 个组合),所以**模型给结论 + 理由**:JSON 信封多一个 `references: [{from, to, reason}]`(`from`/`to` 是批次内序号,互相引用是**无向**的,归一成 `from < to` 并去重;自引用 / 越界序号一律丢弃,总数封顶 20)。契约里写死了「references ≠ depends_on」「宁可少连,不要两两相连」「reason 必填」三条 —— 否则模型会把它当可选格式而返回空数组,或者把 66 对全连上把上下文淹掉。归一化后的建议存在 `splitRun.References`,随终帧 `result.references` 与 state 端点一起下发;前端默认**勾上**模型建议并把 `reason` 显示在每一行旁边(用户可以逐条否定),完整的 N×N 矩阵收在「展开全部组合」里。删/移候选时参考关系**跟着重编号**(而不是整段丢弃)—— 序号是位置型的,旧实现直接清空等于白要了模型的判断。
- **确认落库的 git 阶段必须有界且不卡死**(`handler/requirement_split_branch.go` + `handler/git_process_unix.go`)—— 「创建子需求」曾长期停在「创建中…」:根因是 `exec.CommandContext` 只杀**直接**的 `git` 进程,而 `git fetch`/`git push`/`git ls-remote` 会派生 `git-remote-https`/`ssh` **孙进程**并持有 stdout 管道;ctx 超时后 git 死了,孙进程还活着,`cmd.Wait()` 永远等不到管道 EOF ⇒ **超时被静默忽略,HTTP 请求永不返回**。修法两半都要:①`configureGitProcess` 让 git 进自己的进程组,取消时 **SIGKILL 整个组**(孙进程可能不理 SIGTERM);②`cmd.WaitDelay` 给管道等待封顶,即使有孙进程漏网也不能把调用方卡死。`gitRun`/`gitRunWithTimeout`/`gitRunWithEnv`/`gitRunIdentity` 全部走 `gitRunCtx` 这一个入口。另外整个栈底准备共享 `splitStackBudget`(2min)总预算,单步超时用 `splitStepBudget(deadline, step)` 夹紧;远端可达性用一次廉价 `git ls-remote` 探针(15s)判定 —— 不通就直接 `SPLIT_REMOTE_UNREACHABLE` 失败(15s 内返回),而不是先 fetch 再 push 各烧一次超时(旧路径 ~2min 才报错)。远端与本地同 sha 时**跳过 fetch**(`git fetch` 在大仓库可能是分钟级,`ls-remote` 只是一次往返),此时用**本地** ref(`origin/<branch>` 可能是没刷新过的陈旧 remote-tracking ref)。前端再加一道 `AbortController` 兜底(150s)并把已耗时秒数显示在按钮上。
- **前端恢复流程**(`RequirementSplitModal.tsx`)—— 弹窗**挂载即查 state**(父组件是条件渲染 `{splitOpen && <RequirementSplitModal/>}`,关闭即卸载,本地状态全丢):`none` → 配置阶段;`running` → 运行中阶段并重挂 SSE(`store.Job.Subscribe()` 会**重放全部历史日志**,所以重连不丢进度);`done` + 候选 → 直接进复核阶段;`error` → 配置阶段并显示后端原因。断线按 1s→2s→4s→8s→10s 退避重连,重连多次失败则降级为每 3s 轮询 state 端点。收到终帧必须 `close()` 流 —— `createEventStream` 在流**自然结束**时也会触发 `onError`(`api/stream.ts`),不 close 会用一条假错误覆盖终态。`SPLIT_IN_PROGRESS`(409)不弹错,改为查 state 并**接管正在跑的那一轮**(多标签页并发)。
- **子需求的顺序必须落库**(`requirements.split_order`,2026-11)—— 一批子需求**共用同一个 `created_at`**(一个事务、一个 `now`),所以「按创建时间排」在批内是未定义的:实际退化成按随机 `req_<hex>` id 排,子需求回来时顺序是乱的,依赖标记(「依赖 ②」)也跟着指错行。顺序的唯一持久化落点是 `split_order`(批次内序号,1 起算;0 = 不属于有序批次 = 人工创建 / 历史数据):`service.CreateChildren` 按位置写入,`ListChildren` / 列表接口 `ORDER BY` / `UnmetDependencies` 都按它排序(`split_order > 0` 的排前面,其余按创建时间兜底),前端 `RequirementChildrenPanel` 用它渲染序号与依赖标记。**序号空间只有一个**:`service.OrderSplitTasks`(排序 + 重编号成连续 1..N + 给「旧序号 → 新序号」映射)被 handler(`ConfirmSplit`)、prompt 归一化层(`NormalizeSplitOutput` 重编号并同步翻译 `depends_on` / `references`)与前端(`orderRows`)共用 —— 模型的 `order` 可以不连续(1、3、7),但落库前一律归一成 1..N,否则「依赖 3」在模型 / 前端 / 数据库三套坐标系里指的是三行。
**失败归因与持久化(2026-11)**: `runClaudeStream`(`handler/wizard_stream.go`)的收尾路径**不再先 kill 再 Wait**——失败时先给 CLI `streamExitGrace`(1.5s)自己退出的窗口,拿到的才是它自己的退出码;超时才由我们 SIGTERM 进程组(`killReason=teardown`)。**这不是洁癖**:Claude CLI 把 SIGTERM 当作**正常退出(143)**,所以旧实现里每次提前结束都伪装成「Claude 异常退出: exit status 143」,把 NovaWorkbench 自己的 SIGTERM 记在 CLI 头上。终止原因由 `claudeKillReason` 首写生效地记录(`watchdog` / `guard` / `teardown` / `hard-timeout`),`terminationMessage` 据此分四种文案(看门狗 / 我们杀的 / CLI 自己退的 / 硬超时),并附一行固定字段序的诊断(`耗时/事件数/最后事件类型/stdout结束/stderr/退出码/终止原因`)。**看门狗接线**:`runStallWatchdog` 现在接收调用方的 `*atomic.Bool`(旧实现自建后丢弃 ⇒ `error_kind=stalled` 与「流静默」文案曾是死代码)。`scanner.Err()` 也不再被吞(`stdoutEnded=scan-error`)。stderr 缓冲改 `syncBuffer`(裸 `bytes.Buffer` 与 os/exec 的 copy goroutine 竞态)。**落库诚实**:`job_logs` 新增 `error_kind` 列(`stalled` / `idle-timeout` / `terminated`),失败时 `status=error` / `exit_code=1`,不再出现「error 行 + ✅ 子任务完成！」同屏。**fork 秒崩兜底**: `looksLikeForkInstantCrash` 命中(无结果 / stdout=eof|scan-error / 无 assistant 事件 / <10s / 或是 teardown、或是 transcript 证明**零次 api-request**)时,自动改走已有的「新会话(含需求上下文)」路径重试一次,两次都失败则把两条错误都写进 artifact。判定用的 `claude_transcript_probe.go` **只读记录类型与时间戳**,不读正文(fork 会继承父会话历史,故按运行起始时间窗过滤)。

### 项目级 CLAUDE.md 的注入(原生项目记忆通道)

托管副本(`project_claude_docs.md_content`,只在 DB 里,从不落在仓库文件系统)要**通过 Claude CLI 自己的项目记忆通道**送给模型,而不是拼进用户提示词。统一入口 `handler/claude_doc_injection.go` 决定**带不带、在哪一层带**:

- **原生通道(默认)**——托管副本被物化成真实的 `CLAUDE.md`(`service/claude_doc_memory.go`,落在 `~/.novaworkbench/memory/<projectID>/`,**绝不写进用户的仓库**:自动 commit-push-PR 跑的是 `git add -A`,写进去就会被提交进用户分支),用 `--add-dir` 授权给会话;同时用 `--settings` 的顶层 `claudeMdExcludes` 把**仓库自己那份**排除掉 ⇒ **上下文里只有一份项目文档**,权威性由机制保证,不再靠提示词里一句「以本块为准」。

**CLI 契约是实测出来的,不是推断的**(`scripts/probe-claude-md.sh` 用本地 mock `/v1/messages` 抓真实请求载荷,结论固化在 `internal/llm/claude_md_settings.go` 的文件头):

- `claudeMdExcludes` 是 **settings 顶层键**(不是 env var),值是绝对路径;实测经内联 `--settings` JSON 生效,**不需要** managed/policy settings 文件。
- `--add-dir` **单独用不会**让 CLI 加载 `<dir>/CLAUDE.md`——它只授权读权限。必须**同时**设 `CLAUDE_CODE_ADDITIONAL_DIRECTORIES_CLAUDE_MD=1`,CLI 才会把被授权目录当「CLAUDE.md dirs」。该 env var 是**进程级**的,所以排除清单必须覆盖**所有**被授权目录,否则无关的 CLAUDE.md 会混进上下文。
- `CLAUDE.md` 与 `AGENTS.md` 是 CLI 眼中的**互斥备选**:有 CLAUDE.md 时 AGENTS.md 不加载,但**排除 CLAUDE.md 会把 AGENTS.md 顶上来**。要真正做到「只有一份」,两个都得排除。
- **`--system-prompt` 并不会**让 CLI 不再加载仓库的 CLAUDE.md(实测 V2)。计划书里「注入层错位」的前提在这个 CLI 版本上不成立;托管副本与 CLI 自带副本其实**都在用户轮**里,差别在于 CLI 那份带「这些指令覆盖默认行为」的强框架。**因此 persona 是否从 `--system-prompt` 改成 `--append-system-prompt` 与原生通道无关**,它被拆成独立的 `claudedoc.system_prompt_mode` 开关(默认 `replace` = 改动前行为),要单独灰度。

**三个 KV 开关**(`settings` 表,读端走 `service.SettingService`,**不发版即可回滚**):

| key | 默认 | 说明 |
|---|---|---|
| `claudedoc.inject_mode` | `native` | `native` = 走 CLI 原生通道;`prompt` = 退回拼进提示词(应急回退)。 |
| `claudedoc.exclude_repo_doc` | `1` | 排除仓库自己的 CLAUDE.md/AGENTS.md,保证单一副本。 |
| `claudedoc.system_prompt_mode` | `replace` | persona 用 `--system-prompt`(整体替换)还是 `--append-system-prompt`(追加)。与原生通道**无关**,需单独灰度。 |

物化失败(家目录只读、磁盘满)**降级为提示词注入**,绝不阻断一次需求。远端(Agent Server)同理:托管副本 SFTP 落到 `<worktreeRoot>/<projectID>/memory/CLAUDE.md`,排除清单用的是**远端路径**;上传失败同样降级。worker 侧协议(`claudeMdDir` / `claudeMdExcludes`)与本地路径逐字对齐(`agent-worker/server.mjs` + `deploy/` + Go 内嵌副本三份,靠 `scripts/sync-agent-worker.sh` 保持同步)。

**去重**(原生通道下才生效,否则会连仓库那份一起丢):`collectProjectContext` 的预读不再内联 CLAUDE.md/AGENTS.md,知识库块也过滤掉 `source_ref` 为这两个文件的条目(scanner 把它们索引成了 knowledge 行)——否则同一份文档会从第三条路**绕回**提示词里。

### 跨项目需求(附件 + 富文本/插图 + 面板化)

跨项目需求(`cross_requirements`,xreq_*)是横跨多个仓库的顶层实体。它是**独立实体**,不是 `requirements` 的一种 kind(`requirements.project_id` NOT NULL + FK + CASCADE,既有数十条路径假设「一需求一项目」);子需求 = 普通 `requirements` 行,靠 `requirements.cross_requirement_id` 挂回父实体。派生数据(完成百分比、各项目完成数)**不落库**,是读路径实时聚合的。

**附件**(`cross_requirement_attachments` 表)与需求 / Review 的附件同型:逐列照抄 `requirement_attachments`,只把 owner 列换成 `cross_requirement_id`。`service.NewCrossRequirementAttachmentService` 复用同一套 `AttachmentService`(表名 + owner 列在**构造期**固定,SQL 方法体完全共用),所以 `handler.NewAttachmentHandler` 一行不改就能挂在 `/api/cross-requirements/{id}/attachments/...` 下 —— 三个 owner id 空间(`req_*` / `crv_*` / `xreq_*`)互不冲突,可共用一个磁盘根 `attachmentRoot/<owner_id>/`。

- **插图**走 `nova://attachment/<id>` 标记(与需求同一套约定):前端 `RichDescriptionEditor` 粘贴/拖拽/选图 → `useAttachmentUpload` 压缩上传 → 光标处插入标记;渲染时 `rewriteNovaLinks` 把标记换成 `/api/cross-requirements/<id>/attachments/<attId>/content`。**标记里没有 owner 信息**,所以渲染方必须被告知附件在哪个集合 —— 这就是 `rewriteNovaLinks(md, ownerId, resource)` / `useAttachmentUpload(ownerId, resource)` 多出来的 `resource` 参数。`MarkdownRender` 的 `isAuthedImageUrl` 也必须认得 `cross-requirements`,否则登录态下插图渲染成碎图标。
- **AI 也能看到**:`attachManifestFor` + `rewriteAttachmentMarkers`(两个都是 owner 无关的纯函数)把附件清单与描述里的标记带进跨项目作业的提示词(整体方案 / 拆分 / 阶段验证)。跨项目作业**只在本地跑**(工作目录 `~/.novaworkbench/xreq/<id>/<kind>`),所以 `attachDir` 恒为本地根,不需要 `resolveAttachDirFor` 那套 SSH 同步。
- **删除**要显式删附件行:SQLite 从不开 `PRAGMA foreign_keys`,schema 里的 `ON DELETE CASCADE` 是装饰。

**草稿行**:`POST /api/cross-requirements` 带 `draft:true` 时允许**空标题 + 零参与项目**(占位标题 `（草稿）`),其余校验一步不松(基础分支名非法照样整批拒绝)。原因是面板式创建流程要在用户填完之前先落一行 —— 插图 / 附件必须有一个**已存在的宿主行**才能落库(与 `CreateRequirementForm` 预建需求草稿同构)。「至少一个项目」这条不变量的真正落点**不在创建**,而在**开始设计 / 开始拆分** —— 那两个动作没有参与项目就没有工作区可跑。

**面板而非弹窗**:新建 / 编辑 / 拆分确认 / 详情页显示描述四处都是**页面内联面板**(跨项目需求页原本有两个 `.xreq-modal`,均已删除;只剩被内联编辑器复用的 `.xreq-panel-actions`)。表单组件在 `components/CrossRequirementForm/`,复用 `RichDescriptionEditor` + `AttachmentPanel`,视觉对齐普通需求的 `.create-req-form`。新建面板的**草稿清理是 mount-only effect**:依赖驱动的 cleanup 会在每次击键时重跑(React 先跑上一次的 cleanup),把用户正在写的草稿删掉 —— 与 `CreateRequirementForm` 里同一段注释讲的是同一个坑。

**回收站(删除是两步的)**:`cross_requirements.deleted_at`(DATETIME,NULL = 不在回收站)。**删除 = 移进回收站 → 彻底删除**,不可逆的那一步只能从回收站里发起 —— 因为跨项目需求被拆过之后,整体方案 / 联调阶段 / 跨项目依赖是**不可再生产**的东西(子需求里的代码还在,但「三个仓库怎么对齐」的上下文丢了就是丢了)。这一套**逐字照抄 `projects` 的回收站**(active/trash 双视图、`Remove` 软删 / `Restore` / `Purge` 带 `NOT_IN_TRASH` 闸门 / `ListTrash`),不发明第二套词汇。

- **接口**:`DELETE /api/cross-requirements/{id}`(软删)**语义已变**、新增 `POST .../{id}/restore`、`DELETE .../{id}/purge`、`GET /api/cross-requirements/trash`。`DELETE` 原本是硬删,改语义是**有意的**:不可逆删除从此需要两步。
- **回收站里的行只读**:`service.requireActive` 是所有写路径(更新 / 归档 / 改参与项目 / 存方案 / 拆分 / 阶段 / 验证)共用的闸门,返回 `ErrCrossRequirementInTrash` → HTTP 409 `XREQ_IN_TRASH`。少这道闸门,用户会在垃圾堆里干活,作业跑完还会把结果写回一条已被「删掉」的行。
- **恢复不是回滚**:只清 `deleted_at`,**不碰 `status_locked`**(人工标过的 done / 归档继续有效);没锁的行由读路径按**当前事实**重算 —— 子需求可能在回收站期间被做完了,恢复回来时显示旧状态就是错的。回收站期间派生刷新早退(`ApplyDerivedStatus`),状态冻结在「被移走的那一刻」。
- **子需求一律脱离保留**,不级联删(它们背后可能有代码 / 分支 / PR)。`Purge` 才把 `cross_requirement_id` 置空并删阶段 / 映射 / 基线 / 附件行 + 清理 worktree。确认框(`components/CrossRequirementPurgeDialog.tsx`,列表页与详情页共用)把「会保留的」与「会永久丢的」分成两块风险面板 —— 子需求那半句是让人敢点这个按钮的关键。
- **草稿清理要两步**:新建面板放弃时走「软删 + 立即 purge」(`discardDraft`),否则废弃草稿会堆在回收站里。
- **状态筛选补「已归档」**:跨项目需求的 `archived` 状态此前在前端**完全不可达**(筛选器里没有这一项,后端默认又排除归档行)—— 归档行存在库里但用户永远看不到。

### 跨项目需求 · 方案追加调整(微调方案)

整体方案跑完之后常留着「待决策事项」(接口超时取多少、幂等键用哪种策略……)。原有的两个出口都不够用:「重新生成」是盲跑(用户说不清要改什么),手工编辑则没有讨论过程。这条路径补上第三种:**跟 AI 谈拢 → 重跑方案作业把结论吃进去**。

- **待决策事项进契约**:`prompt.CrossDesignContract` 里多一段**软性**的 `## 待决策事项`(没有就写「（无）」)。服务端用 `prompt.ExtractCrossPendingDecisions` 解析成 `[]model.CrossPendingDecision`,详情接口现算返回(`Detail.PendingDecisions`)—— **不落库**,它就是方案正文的一部分,方案一改它就跟着变。标题匹配刻意宽松(按 `待决策` / `待定` / `待确认` / `开放问题` / `遗留问题` **包含**匹配,接受二三级标题):存量方案的待决策点很可能在模型自选标题下。
- **调整对话**:一条挂在这个跨项目需求下的线程(`cross_requirement_qa_turns` 表,一行一问一答,形状照抄 `requirement_qa_turns` 但 owner 列换成 `cross_requirement_id`、**没有 `stage` 列** —— 一个 xreq 只有一条线程)。后端 `handler/cross_requirement_adjust.go`,前端 `components/CrossDesignAdjustPanel.tsx`。答案由**后端**落库(关掉浏览器答案不能丢),前端**不从 SSE 重建答案**,终帧后重拉线程。
- **会话策略 = fork 整体方案会话**:首轮 `--resume <design_session_id> --fork-session --session-id <新 id>`(模型保留自己写方案时的探索记忆),后续轮 `--resume <线程会话>`,两者都失效时降级为 fresh(把当前方案原文 + 参与项目 + 约定 + 附件 + 待决策事项 + 此前问答贴进提示词)。`cross_requirements.design_session_id` 这一列本来就存在、一直写空串,现在由方案作业落 `out.sessionID`(CLI 没报出会话 id 时**必须清空** —— 旧会话对应旧方案)。**手工编辑保留这个 id**(手编改的是文字,不是「这份方案是哪个会话写的」这个事实),否则调整线程会静默降级成 fresh(浅一层,不报错,最难查的那种退化)。
- **fork 的 cwd 必须是方案作业的那个**(`~/.novaworkbench/xreq/<id>/design`):claude CLI 的会话转录按 cwd 的 slug 分目录存放,换 cwd 就找不到源会话(仓库自己的结论见 `wizard_qa.go` 的锚定注释)。调整线程的每一轮(首轮 fork / 后续 resume / 降级 fresh)都用它 —— **一个都不能例外**,否则下一轮 `--resume` 又找不到线程自己的会话。两条线程的转录落在同一目录、不同的 session id,互不冲突。
- **决策树与单项目的阶段答疑共用一棵**(`handler/qa_session_plan.go` 的 `resolveQASessionPlan`):两个功能问的是同一个问题(「这一轮跑在哪个会话里」),只是 turn 模型不同 —— 两棵树 = 两套 bug,而单项目那棵树已被 `wizard_qa_test.go` 的九个子测试钉死。
- **没有 fork 守卫**:单项目的 `requireAnchoredFork` 防的是「fork 之后模型拿着共享检出的绝对路径去改文件」。跨项目作业**不能改代码**(Write / Edit / NotebookEdit 在协议层被禁用),不存在这个风险 —— 照抄一段守卫只会造一条永远不触发的分支。
- **工具权限:可读可查,不可改**(2026-11) —— 跨项目作业过去在协议层把 `Write` / `Edit` / `Bash` / `NotebookEdit` 全禁了,模型只能 Read / Glob / Grep:一份不看 git 历史、不看 blame、不看跨仓库 diff 的方案。现在对齐「项目」里方案设计 / 开发的权限口径:**`Bash` 放开**(可跑 `git log` / `git show` / `git diff` / `git blame` / `grep` 等只读命令),**`Write` / `Edit` / `NotebookEdit` 仍然禁用** —— 跨项目阶段只产出方案 / 拆分 / 验证报告,真正的开发在拆出来的子需求里做(那边全权限)。「不改仓库」这条保证由**两层**兜住:①**CLI denylist**(`crossDisallowedTools`,`--disallowedTools` 的 `Bash(git checkout *)` 形态)拒掉所有会改动仓库的 git 子命令 —— 拒规则在权限模式**之前**求值,`--dangerously-skip-permissions` 绕不过它,而且拒绝是**非致命**的:模型拿到一条「命令被拒绝」的工具错误就改用只读写法(`git show <sha>:<path>`),作业照常跑完;②**破坏性命令守卫**(`crossJobSink`,复用子任务那套 `destructiveCommandReason`)堵住 CLI denylist 覆盖不到的**文件系统类**(`rm -rf` / `mv` / `find -delete`)—— 它按二进制 basename 匹配,`/bin/rm` 也照样被拦;受保护目录 = `opts.AddDirs`(授权与保护同一个决定,同一份清单)。**为什么必须堵**:跨项目作业读到的目录不全是安全的 —— 参与仓库锁定不了基线时读的是用户的**共享检出**,阶段验证还要读子需求开发者**未提交的实现 worktree**,这些未提交改动一旦被改写就找不回来了。**残留**(已记录):CLI 的模式匹配是**字面**的,`/usr/bin/git checkout …` 这种带绝对路径的写法不在 denylist 匹配范围内(提示词已禁止跑改动仓库的 git 命令)。另:提示词新增 `prompt.CrossToolNote`(整体方案 / 拆分 / 阶段验证三处注入)+ 调整对话的规则 2 —— **放开能力必须同时讲清边界**,否则模型不知道自己能跑命令,等于没放开。
- **读取的是**基线台账**里的树,不是重新 fetch**(`crossWorkspaceFromBases`):调整的对象是**已经写好的那份方案**,方案里的 `文件路径:行号` 是对着锁定基线写的;再 fetch 一次把基线挪走,模型读到的行号就对不上方案 —— 而且每问一句就要 fetch N 个仓库。
- **回答必须显式分三段**(prompt 契约写死):`## 已确认结论` / `## 待决策事项` / `## 调整建议`。这是「按讨论结论重新补全方案」能吃下结论的**唯一**依据 —— 服务端靠 `ExtractCrossConfirmedConclusions` / `ExtractCrossOpenDecisions` 抽出来,重跑方案时喂进提示词。**「已确认」与「待决策」的区分**是要紧的一条:用户只是提问、还在权衡、或者模型说「建议选 A」的,一律不算「已确认」—— 把没拍板的东西写成结论,重跑时就会被当成用户的决定写进方案。
- **`apply_discussion` 是显式开关**(`POST .../design` 的请求体):页头的「重新生成」是「从头再来」(不勾 → 提示词与这个特性存在之前**逐字相同**),调整面板里的「按讨论结论重新补全方案」才勾。讨论记录里混着用户还没拍板的问答,自动注入等于 AI 替用户拍板。
- **互斥**:方案作业与调整轮次不能并发(前者把讨论记录整段喂进提示词,后者还没落答案)—— 提问时 409 `XREQ_IN_PROGRESS`,起方案作业时 409 `XREQ_ADJUST_RUNNING`。
- **接口**:`POST|GET|DELETE /api/cross-requirements/{id}/design/adjust`、`DELETE .../design/adjust/turns/{tid}`、`GET .../design/adjust/{job}/stream`。GET 返回 `{status, job_id, running, error_message, turns[]}`(一次拿全:线程 + 正在跑的那一轮)。回收站里的行**读得到但写不了**(409 `XREQ_IN_TRASH`);`Purge` 必须显式删轮次行(SQLite 的 CASCADE 是装饰)。

### Merge & Weekly Reports

`handler/merge.go` + `merge_agent.go` 在 coding 完成后**自动 commit-push-PR**(支持本地 + Agent Server 远端),UI 在 `RequirementDetail` 的 SubTaskPanel 内嵌入口。`weekly_reports` 表 + `handler/report.go` + `service/report.go` 出项目周报(`git log` + 需求聚合);UI 在 `ProjectWeeklyReport.tsx`(`/projects/:id/reports`)。`token_usage` 表 + `service/usage.go` 聚合按需求/项目/Job 的 LLM token 用量(`/api/usage/*`)。

### Code Review(PR Review + 分支 Review)

Review 有**两个入口、一套管线**,统一落到 `code_reviews` 表(`handler/review.go` + `review_refs.go` + `review_parse.go`、`service/code_review.go`):

- **PR Review**(旧入口,行为不变)—— `GET /api/projects/{id}/prs` 列 Open PR,`POST .../prs/review` 启动。该端点现在是薄壳:建一行 `review_type='pr'` 的会话再 start,返回体仍是 `{"job_id": ...}`,PR comment 回贴链路完全不受影响。
- **分支 Review**(新)—— 可 review**任意分支,包括从未推送的本地分支**。`POST /api/projects/{id}/reviews` 先建 `draft` 会话(会话 id 即附件 owner,所以必须先建后传),再 `PUT /api/reviews/{rid}` 存**改动目标描述**、`POST /api/code-reviews/{rid}/attachments` 传附件,最后 `POST /api/reviews/{rid}/start`。

两者共用 `GET /api/projects/{id}/prs/jobs/{job_id}/stream` 这一条 SSE 通道,不另开流。

关键实现点:

- **ref 解析**(`resolveDiffRefs`)—— 旧实现把 `git diff origin/<base>...origin/<branch>` 写死,只在两边都已推送时成立。现在先 best-effort `git fetch origin --prune`(注入 `GitCredentialService.BuildEnv` 的 askpass env 以支持私有 HTTPS 仓库),再对 head / base **各自**优先 `origin/<x>`、回退本地 `<x>`,两种形式都不存在时直接 400,不让 claude 跑一轮空 diff。**全程不 checkout**,对脏工作区 / worktree 安全。
- **分级契约**(`prompt/review.go`)—— 三维检查清单(代码问题 / **修改目标是否达成** / 安全性)+ **P0 / P1 / P3 三档**(刻意跳过 P2,prompt 里显式声明不使用,否则模型会自行补档)+ 报告末尾一个 ` ```json ` 围栏块。**契约写在任务 prompt 而不是 reviewer persona**:`RoleService.SeedDefaults()` 是 per-key 回填,存量库的 `reviewer` 行不会被覆盖,用户也可能已自定义 persona —— 放 role 里对存量安装会失效。
- **图示契约**(`prompt/review.go` 的 `reviewMermaidDirective`)—— 报告正文要求一个 `## 改动概览图` 小节,用 ```mermaid 块画本次 diff 的调用链 / 流程 / 架构 / 状态流转(口径与 `prompt/kind_blocks.go` 的方案设计 mermaidDirective 对齐,外加「只画 diff 涉及的部分、最多 3 张、琐碎改动写「无」」三条收敛规则)。**Mermaid 块必须在文末 json 块之前**——`extractTrailingJSON` 取最后一个 ` ```json ` 围栏、回退从末尾 brace-match,图放到 JSON 之后会同时打穿两条路径。落库前 `buildReviewOutcome` / `finishFollowup` 都过一遍 `service.SanitizeMermaidBlocks` 兜底 mermaid 11 语法。追问 prompt 同样允许作图,但仍禁止输出 json 块。
- **尾部 JSON 抽取**(`extractTrailingJSON`)—— **不能复用 `wizard_stream.go` 的 `extractJSON`**:那个从**第一个** `{` 开始扫,Review 报告正文里随便一个代码片段花括号就会取错段。这里优先找最后一个 ` ```json ` 围栏,回退为「从**最后**一个顶层 `{` 起的 brace-match(跳过字符串字面量)」。解析失败时走下面的**三层来源**兜底,前端仍会**自动退化**为纯 Markdown 渲染(报告正文本身已含 `## P0/P1/P3` 小节,信息不丢)。
- **结构化结果的三层来源**(`handler/review_mdparse.go` + `handler/review_ai_parse.go`)—— **契约块单点失效**是本项目踩过的坑:结构化清单 100% 依赖模型在回复**末尾**吐那段 ` ```json ` 围栏,而契约块排在最后 = 长报告里它是最先被截断/省略的部分,系统对此零冗余 —— 正文里 P0/P1/P3 写得清清楚楚,却没有任何机器可读入口,于是「生成修复子任务」按钮根本不渲染、「重新解析」永远 422 `CONTRACT_UNAVAILABLE`。现在**三层同源**,产出的都是同一份 `[]model.ReviewFinding`,落库字段 / 判定口径(`service.ReviewVerdict` = `p0==0 && p1==0`)/ 前端渲染全部零改动:
  - **第 0 层 · 契约块**(现状,保留,永远优先)—— `extractTrailingJSON` → `parseContractSections`。
  - **第 1 层 · 正文分级小节**(新增,确定性,零成本)—— `parseMarkdownFindings` 把报告自己的 `## P0/P1/P3` 小节解析成 findings。接入点**两处,缺一不可**:`buildReviewOutcome`(新报告在落库那一刻就有结构化结果,用户不用点任何按钮)+ `ReparseReview`(存量 degraded 报告点「重新解析」当场救回,零模型调用、零 token)。解析规则**刻意写死**(只认 `## P0/P1/P3` 小节、P2 不认、只认列表项/空行分段、「无/没有/N/A/暂无」产不出条目、等级**以小节为准**):宽松的解析器会**凭空造出**模型没写过的问题(比没有更糟——用户会为不存在的问题建修复子任务)。新旧两种条目格式通吃。
  - **第 2 层 · AI 解析**(新增,用户显式触发,异步 job)—— `POST /api/reviews/{rid}/reparse/ai` → JobStore job → `llm.Gateway.ExtractReviewFindingsJSON`(直连 HTTP 通道优先,未配置则退回 claude CLI)→ **复用 `parseContractSections`**(不写第二个解析器)。**不写 `result_md`**(用户读过的报告一字不改),**只写结构化列**,同一 review 有进程内并发闸门(重复点击 409 `AI_PARSE_IN_PROGRESS`)。
  - `code_reviews.findings_source`(`''`/`contract`/`markdown`/`llm`)记录清单来自哪一层,前端以 chip 如实展示 —— 从正文恢复的清单和模型签字的清单不是一回事,用户应该知道。走 `alterColumns` append-only 惯例(不进 canonical DDL)。
  - **提示词侧同源加固**(`prompt/review.go`)—— 条目格式固定为 `**[P0] 一句话标题** — \`文件路径:行号\` — 问题描述 — 建议：具体改法`(**等级冗余写进条目**,正文因此自描述、可被第 1 层无歧义还原;`prompt.ReviewFindingLineFormat` 是 prompt 与解析器的**同一事实来源**);`reviewJSONContract` 加固为「这是硬性要求」「json 块之后不要再输出任何字符」「正文很长时可把 json 块放在正文**之前**先输出(系统按围栏识别,不要求它在最后)」——最后一条利用了 `lastJSONFence` 不要求围栏位于末尾这一既有事实,给「长报告被截断」留了后门。首评与「基于对话重新生成」共用同一常量,改一处两处受益。
- **附件复用**(`service/attachment.go`)—— `AttachmentService` 的表名 / owner 列是**构造期常量**:`NewAttachmentService`(`requirement_attachments` / `requirement_id`)与 `NewCodeReviewAttachmentService`(`code_review_attachments` / `review_id`)。`handler/attachment.go` **一行未改**,`main.go` 构造第二个实例挂到 `/api/code-reviews/{id}/attachments` 即可。两边 owner id 前缀不同(`req_` / `crv_`),共用 `~/.novaworkbench/attachments/<owner_id>/` 不冲突。`handler/attachments_prompt.go` 的包级 `attachManifestFor(svc, ownerID, attachDir)` 被 wizard 与 review 共用。
- **删除**(`CodeReviewService.Delete`)—— 先遍历附件逐个 `Delete`(行 + 落盘文件),再删 `code_review_followups` 行(SQLite 从不开 `PRAGMA foreign_keys`,CASCADE 不会触发),最后删会话行。
- **追问**(`handler/review_followup.go` + `service/code_review_followup.go` + `prompt.BuildFollowupPrompt`)—— 报告出来后可对同一份报告连续提问:`POST /api/reviews/{rid}/followups` 建 `crf_` 行 + JobStore job,**复用 review 那条 SSE 通道**(`/api/projects/{id}/prs/jobs/{job_id}/stream`),答完由后端落库,前端重新拉 `GET .../followups` 渲染整串线程。关键约束:①**追问从不重评**——`result_md`/`findings_json`/P0·P1·P3 计数一律不动,prompt 里显式禁止再输出 ` ```json ` 块(否则会被 `extractTrailingJSON` 当成新契约);②优先 `--resume code_reviews.claude_session_id`(session id 在 review 流的 `session_id` 字段里捕获,本地与远端两条路径都写),会话失效(`isStaleSessionError`)时**自动退化**成全新会话,prompt 里带上报告原文 + 本串已有问答,`code_review_followups.resumed=0` 记录这件事并在 UI 标注;③远端 review 的追问回到**同一台 Agent Server 的同一个 scratch clone**(`/tmp/nova-agent/<project_id>/base`),否则 `--resume` 找不到 session。

- **重新生成 + 报告版本**(`handler/review_regenerate.go` + `service/code_review_revision.go` + `prompt.BuildRegeneratePrompt`)—— 追问只解释不改报告,所以用户在对话里纠正的结论原本是「漂」在报告之外的。`POST /api/reviews/{rid}/regenerate` 把「上一版报告 + 整串追问」按**与首评完全相同的契约**(检查清单 / P0·P1·P3 / `reviewMermaidDirective` / `reviewJSONContract` 全部复用)喂回去,产出一份完整新报告,仍走 review 那条 SSE 通道。这件事的全部设计压力来自一条规则:**重新生成绝不能让用户丢掉已经读过的那版报告**——① 动手前先 `EnsureSnapshot` 把当前版冻进 `code_review_revisions`(老库没有 revision 行的会在此补 v1);② `MarkRegenerating` 是 `MarkRunning` 的非破坏双生子,只改 status/job_id,**不清空** `result_md`/`findings_json`/计数/`claude_session_id`(清了会话就等于每次重生都冷启动,清了报告就没有东西可改);③ 任何失败路径都走 `MarkRegenerateFailed` 翻回 `done`,旧报告原样留着,错误只报在 job 流里;④ 输出还要过 `looksLikeReport`(必须含 `## ` 小节)才允许落地——claude CLI 会 exit 0 却只打印 "Not logged in · Please run /login",首评把它存进 `result_md` 是有用的诊断,重新生成把它盖到好报告上则不是。版本接口:`GET /api/reviews/{rid}/revisions`、`GET .../revisions/{n}`、`POST .../revisions/{n}/restore`(restore 只是改「当前版」,不删任何版本,所以 v1↔v2 可以来回切)。`revisions.followup_count` 记的是**这一版纳入了多少条追问**,`initial` 版一律写 0(review 跑的是 diff,不读对话),前端拿它与当前线程长度相减,得出「还有 N 条追问没进报告」。

- **功能验证证据**(`prompt.reviewAttachmentDirective` + `handler.parseGoalChecks`)—— 契约里新增可选的 `goal_checks: [{criterion, status, evidence}]`,落到 `code_reviews.goal_checks_json`。它**独立于 findings 解析**:`reviewContract` 结构体刻意不含这个字段,encoding/json 直接跳过,所以模型把 `goal_checks` 写成字符串也不会连累分级;`parseGoalChecks` 自己再解一遍,任何失败都退化成「没有依据表」。附件提示也从「按需读取」改成按类型给首步动作(日志先 grep ERROR/panic、文档逐条拆验收点、zip 先看清单再 `unzip -p`),否则一份 2 MB 日志只会换来一句「已确认」。
- **模型 + 执行环境**(两种入口共用)—— Review 工具条有 `ModelSelect` + `ExecEnvSelect`,选择落到 `code_reviews.model` / `claude_config_id` / `agent_server_id`,所以从历史「重跑」会复现同一套模型与执行环境。`model` 列双用:用户选择写入,run 开始时被 `MarkRunning` 覆盖为**生效模型**(`DefaultModelLabel` 哨兵由前端 `ModelSelect` 映回「角色默认」)。
- **Agent Server 执行**(`handler/review_remote.go`)—— Review 是只读运行,**刻意不复用** `prepareRemoteAgentRun`(那条路要 `*model.Requirement` + worktree/分支/GPG/session 同步/commit-push,Review 一样都不需要)。共用的是 SSH 客户端、`/tmp/nova-agent/<project_id>/base` 这个 scratch clone 布局、`ensureRemoteOrigin` / `ensureRemoteWorkerReady` / `workerRunRequest` / `parseStreamJSONFromReader`(后三者经 `ReviewHandler.runRemoteWorkerStream` 统一收口,Review 与追问共用)。附件先经 `SyncToAgentServer` 上行,manifest 用远端路径重算。**限制**:agent 主机只看得到 origin,所以未推送的本地分支在远端 review 不了 —— `resolveRemoteDiffRefs` 直接报错提示改用「本地执行」,而不是去 diff 别的东西。

- **报告视图**(`pages/ProjectCodeReview.tsx` + `.css`)—— 自上而下是 **verdict 结论横幅 → 分级计数 ledger → 问题清单 → 完整报告(折叠)**。verdict 由 `status` + 持久化的 P0/P1 计数推出(`block`/`warn`/`clean`/`error`/`pending`/`plain`),整张卡片的强调色由 `--cr-accent` / `--cr-accent-soft` / `--cr-accent-deep` 三个变量驱动,加一种状态只需加一个变量块。计数为 0 的档位**刻意不上色**(ledger tile 与历史表 chip 同此规则),否则「只有一个 P0」的报告在三色并列里反而看不出来。实心色块一律用 `-deep` 色号:白字压 `--color-warning`(#F59E0B)只有 2.15:1 对比度,`-deep` 变体才过 4.5:1。完整报告挂 `.md-prose`(见上条),且在 `findings_json` 为空(模型未遵守分级契约)时**默认展开**,保证降级路径下信息不被折叠藏起来。报告里的 ```mermaid 块由 `extractMermaidBlocks`(按行扫围栏,避免正则跨嵌套代码块误匹配)提到 ledger 与问题清单之间的 **「改动概览图」** 区块单独渲染——完整报告默认折叠,图留在里面等于没画;图块在正文中保留不删,渲染仍走 `MarkdownRender`,缩放 / 下载工具栏与方案设计、知识库一致。

UI 由 `ProjectDetail` 的 Review tab 以 `<ProjectCodeReview projectId={id} project={project} />` 挂载 —— 对齐 `ProjectWeeklyReport` / `ProjectIssueMonitor` 的同类范式。`AttachmentPanel` 加了 `resource` prop(`'requirements' | 'code-reviews'`)复用整个面板。

`ProjectCodeReview.tsx` 本身只是**容器**:持有 state / SSE / handler,四块面板拆在 `pages/codeReview/`(`ReviewComposer` 范围+验证材料+高级 / `ReviewReport` 结论+证据+图+问题清单 / `ReviewChat` 追问+重新生成 / `ReviewHistory`),外加 `shared.ts`(`SEVERITIES` / `deriveVerdict` / `extractMermaidBlocks` / `isBlankDraft`)。几条不显然的约定:**草稿行自动创建**——`crv_` 行只是附件的 owner,从前要用户先点「创建草稿」,等于把表结构当成了工作流步骤;现在选定分支后防抖自动建,`ensureDraft` 用 ref 缓存在途 promise,让防抖定时器与「开始 Review」按钮抢同一行(否则在防抖窗口内点开始会多出一行空草稿),没填任何内容的空草稿由 `isBlankDraft` 从历史表里过滤掉并提供一键清理。**导出**走 `utils/reviewExport.ts` 的 `buildReviewMarkdown`,它会把报告**重新拼装**(元信息 + 分级统计 + goal_checks + 由 `findings_json` 渲染的问题清单 + `result_md` + 追问附录)—— 契约块已经被后端从 `result_md` 里剥掉了,只导 `result_md` 会交出一份没有问题清单的报告;`.md` 走 Blob,PDF 复用 `exportDesignPdf`(它会预渲染 mermaid,所以改动概览图能进 PDF)。该文件里的 `rt()` 包装**不叫 `t`**:`scripts/check-i18n-keys.mjs` 扫字面量 `t('…')`,会把这些短 key 当成顶层 key。

### 需求级 Review(Review 作为子任务 · 可选题身份/模型 → 修复子子任务 → 回归 Review)

需求开发完成后,**在需求详情页**直接以「子任务」的方式发起 Review —— 不再需要记住分支名跑到项目页手写一遍「改动目标」。链路:

```
需求详情页 · 子任务面板 · 切「🔍 Review」→ 选身份/模型 → 启动
  → code_reviews 行(review_type='requirement',requirement_id=req)
  → sub_tasks 行(task_kind='review',review_id=crv,review_round=N)
  → findings 转成修复子子任务(parent_subtask_id = 该 Review 子任务)
  → 回归 Review(parent = 上一轮,round +1)→ 直到 P0/P1 清零
```

**不新造 Review 管线**:执行面复用 `SubTaskRunner`(闸门/会话/远端/thinking/计费/SSE 全现成),报告面复用 `code_reviews` 表 + `prompt.BuildReviewPrompt` + `review_parse.go` 的契约解析 —— 追问 / 重新生成 / 版本 / 导出 / 项目级历史全部零改动复用。

关键设计点:

- **`sub_tasks.task_kind`**(`'code'`|`'review'`)与 `source` 正交:`source` 记「派发来源」,`task_kind` 记「任务类型」。复用 `source` 会破坏 `FindRecentPushForReq` / `phaseEnabledForSource` 的既有语义。DEFAULT `'code'` ⇒ 存量行行为逐字不变。配套列:`review_id`(→ `code_reviews.id`)、`review_round`(回归轮次,修复子任务恒为 0)。**双向指针**:`code_reviews.requirement_id` + `sub_tasks.review_id`。
- **`code_reviews.requirement_id` / `role_key`** —— `requirement_id` 空 = 项目级 Review(`ListByProject` 已加 `AND requirement_id = ''`,项目级历史列表不受影响);`role_key` = 用的哪个 AI persona(`roles.key`,默认 `reviewer`)。
- **`subTaskRunSpec` 重构**(`handler/sub_task_runner.go`)—— `Run` 的 15 个位置参数收敛成结构体,`Run` 保留为**薄封装**(2 个调用点签名不变),新增 `RunReview` 复用同一骨架。差异只有三处:prompt(审查契约 vs `## 子任务`)、persona(用户选的身份 vs executor)、终态落库(报告写回 `code_reviews`)。`phaseEnabledForRun(kind, source)` 对 review 型恒 false —— 三段式指令会污染审查 prompt 并破坏尾部 JSON 契约。
- **工作区范围模式**(`handler/review_scope.go`)—— 修复子任务改的是**未提交**的工作区,`git diff base...head` 看不到 ⇒ 回归 Review 会复核旧代码、「直到通过」永远不收敛。故范围是三段式:`base...head` + `git diff HEAD` + `git ls-files --others --exclude-standard`(未跟踪文件必须 Read)。ScopeBlock 会**替换** `BuildReviewPrompt` 默认的「对比区间 + 操作步骤」两段(不是追加),否则模型会按旧指令只看 diff。无本地 worktree 时降级 `refs` 模式并在 prompt / UI 明示「只覆盖已提交的改动」。
- **v1 仅本地执行** —— 远端 Agent Server 只看得到 `origin`,回归 Review 会复核旧代码;选远端直接 400。需求本身在远端开发时,Review 仍跑本地(只覆盖本地可见的改动),job 日志明确提示。
- **会话策略** —— 默认 `with_context`(新会话 + 需求/方案上下文块),**不 fork 开发者会话**:让 Reviewer 以独立身份看代码,这正是「身份可选择」的产品意义。
- **通过判定** = `p0==0 && p1==0`(`service.ReviewVerdict`),**非持久化**字段 `verdict`,读时计算 —— 与前端 `pages/codeReview/shared.ts` 的 `deriveVerdict` 口径一致,不产生第二真相源。
- **修复子任务**(`prompt.BuildFixPrompt`)—— 一条 finding 一个子任务;`session_mode='fork'` + 源会话 = `requirements.coding_session_id`(拿的是**开发者**的上下文,不是 Reviewer 的);执行环境跟随本地工作区(与下一次 Review 同树,否则循环不收敛)。
- **findings_json 是数组** —— `code_reviews.findings_json` 存的是 `[]ReviewFinding`(从契约块里摘出来的),不是契约对象。解析要用 `parseFindingsArray`,**不是** `parseFindings`(后者解契约对象,喂数组必失败)。`parseFindingsArray` 同时做等级白名单(丢 P2 之类)。
- **重启自愈** —— 后端重启会留下 `running` 的 Review 行:`CodeReviewService.RecoverInterruptedRunning()`(boot 时跑)把它翻成 `error`;子任务行由既有的 `SubTaskService.RecoverInterrupted()` 负责。
- **通用重做/续接/追加调整对 review 型行一律 409**(`REVIEW_ROW`)—— 重跑一个 Review 子任务必须走「回归 Review」(新开一轮),否则会用 executor 人设跑出没人要的东西。

**API**(`handler/review_subtask.go`,`RequirementReviewHandler`):

| Method | Path | Body | 返回 |
|---|---|---|---|
| POST | `/api/requirements/{id}/reviews` | `{description, role_key?, model?, claude_config_id?, agent_server_id?, base_branch?, session_mode?}` | `{job_id, sub_task_id, review_id}` |
| GET | `/api/requirements/{id}/reviews` | — | `[{review_id, sub_task_id, review_round, status, verdict, p0/p1/p3_count, goal_met, title, model, role_key, created_at, finished_at}]` |
| POST | `/api/requirements/{id}/reviews/{rid}/fixes` | `{finding_ref?, severities?[]}` | `{sub_task_ids: [...]}` |
| POST | `/api/requirements/{id}/reviews/{rid}/recheck` | `{model?, claude_config_id?, role_key?}` | `{job_id, sub_task_id, review_id}` |
| POST | `/api/requirements/{id}/reviews/candidates` | — | `{goal, criteria[], defects[]}`(即时) |
| POST | `/api/requirements/{id}/reviews/candidates/scan` | — | `{goal, criteria[], defects[]}`(跑静态检查,慢) |

**「改动目标」不再要求用户从零写**(`handler/review_candidates.go`)。需求里本来就有审核目标,让用户再抄一遍是无谓劳动;另一方面「有没有 BUG」里有一部分**系统自己就能找到**。于是输入框改成「系统给素材、用户来挑」:

- **goal(预填)** —— 需求标题 + 描述里的**背景部分**(`buildReviewGoal`)。
- **criteria(验收点)** —— 从描述里抽出来的「应该做到什么」(`splitRequirementDescription`)。判定规则:列表项 **或** 强语气动词(应该/必须/需要/…)且无否定词(「不应该」不是验收点)。**默认直接写进框里** —— 它们就是「目标是否达成」的判据,评审必须看到;弱语气词(返回/展示)不进列表,否则「需求背景:一次返回太多数据」这种散文会被误判。
- **defects(疑似缺陷)** —— **项目自己的静态检查**(`go vet` / `tsc --noEmit`)在工作区里报出来的东西,带 `file:line`。这是「系统捞出来的 BUG」的真身(不是模型猜的)。**默认不写进框**:静态检查可能报十几条低价值项,全塞进去会淹没目标本身;用户点一下才加。
- 两类候选都以 **chip** 呈现(点一下写入 / 再点移除),框里的内容始终可编辑 —— chip 是快捷方式,不是表单。
- **扫描与素材分两个端点**:`candidates` 是纯字符串处理、瞬时返回;`candidates/scan` 要起进程(`go vet` 在大仓库上要几十秒),按需触发,不挡输入框可用。
- **description 可以为空**:需求本身就是目标,评审 prompt 的降级路径是「从 diff 自行推断意图」。强制非空框是这次要改掉的核心不合理。

**身份下拉的样式** —— `ReviewIdentitySelect` 只渲染 `<select>`,`className="form-input"`(`index.css` 里**唯一**的表单控件类,`select.form-input` 有专门样式),由调用方提供 label 包装 —— 与 `ExecEnvSelect` 结构完全一致。第一版用了不存在的 `form-select` 类,渲染成浏览器原生下拉,在 composer 那一排里格外扎眼(用户标注的「样式不统一」)。

前端:`components/RequirementReviewCard.tsx`(verdict 横幅 / 分级 ledger / 问题清单 / 生成修复子任务 / 回归 Review)+ `components/ReviewIdentitySelect.tsx`(身份下拉)+ `components/ReviewFocusChips.tsx`(候选要点 chip)+ `SubTaskPanel` 的「普通子任务 | 🔍 Review」模式切换。**Review 模式不判断「开发是否完成」**——那交给人判断:代码一到手(分支有了、推没推都行)就能发起 Review,所以 `developing` 与 `done` 两次 `SubTaskPanel` 挂载都开放 `allowReview`;两次挂载分处**互斥**的状态块(`developing` vs `done`),所以同一页仍只有一个 Review 入口。Review 模式下若需求还没标记完成,composer 会给一行提示(`reviewNotDoneHint`)说明「够不够格由你判断」。配套:需求级 Review 跑在**需求自己的 worktree** 里,对比区间的 head 取**本地分支**而不是 `origin/<branch>`(`reviewScopeRequest.PreferLocalHead`,判定见 `preferLocalHeadFor`)——本地分支可能带着没推送的提交,拿 `origin/<branch>` 比对会静默 Review 掉「推送前的旧代码」,回归 Review 永远收敛不了;例外:**在 Agent Server 上开发**的需求保持 origin 优先(代码在远端并已推送,本地 worktree 只是分支隔离壳),无本地 worktree 的降级模式同理。项目级 Review 一律 origin 优先(PR 的两端都在服务端)。Review 模式的输入框与普通子任务**分开存**(`reviewGoal` vs `prompt`),切模式不会毁掉另一边写的草稿。

### Role config (`roles` 表 + `acl_roles` 表 — 两个"角色"含义不同)

- **`roles` 表(AI persona)** — wizard 的 analyst/architect/developer + review 的 reviewer + extensible,每个有 user-editable **system prompt** 和 **model**,seeded from `service.DefaultRoles()`(`RoleService.SeedDefaults()` called from `main.go`; per-key seed so new roles are backfilled into existing DBs). Managed via `GET/PUT /api/settings/roles[/{id}]` and `POST .../{id}/reset`. Review handler 加载 reviewer role 走 `llm.StreamCmd`,`--system-prompt`/`--model` 与配置的 Claude env 都生效。
- **`acl_roles` 表(RBAC)** — 由 `middleware/auth.go` 的 `RequirePermission` 消费,管用户/角色/权限/项目绑定。**与 `roles` 表语义独立**,不要混淆。

`Gateway.streamArgs` 驱动三个 CLI flag:`--system-prompt <prompt>`(非 plan 模式,全量替换)/ `--append-system-prompt <prompt>`(plan 模式,保留 CLI 指令)/ `--model <id>`(非空时);`PermissionMode`("plan" 或空) 选 `--permission-mode plan` vs `--dangerously-skip-permissions`。`WizardHandler.roleConfig(key)` 加载 active role(miss 时返回空串,broken config 不阻塞 pipeline);`RefineDoc`/`ApplyDoc` 跨角色,目前传空 system prompt/model(CLI 默认)。

### LLM Gateway (`internal/llm/`)

`Gateway` wraps the local `claude` CLI. **Public methods** (handlers consume via these — internal `runClaude*` methods are NOT the entry point anymore): `StreamCmd(ctx, opts) *exec.Cmd` 流式启动 claude 子进程(handler 拥有生命周期) | `GenerateCode(opts) (*exec.Cmd, ctx.CancelFunc)` 一次性代码生成 | `GenerateDescriptionAndTitle(content, kind)` 描述+标题生成 | `SummarizeIdeaToRequirement(content)` idea → requirement 提炼 | `ExtractSubtasksJSON(mainReply, feedback)` 子任务 JSON 抽取 | `GenerateProjectSummary(projectPath, claudeMD)` 项目摘要 | `BuildStreamArgs(opts) []string` 构造 `--system-prompt`/`--model`/`--permission-mode` | `BuildRemoteEnvPairs*(model, extras...)` 远端 Agent Server env 注入 | `GetBinPath() string` 暴露 `claude` 二进制路径。

`Gateway.mergedEnv` 注入 `ANTHROPIC_AUTH_TOKEN`/`ANTHROPIC_BASE_URL`(从 `claude_configs`);传 `--model` 时同步 pin `ANTHROPIC_DEFAULT_{HAIKU,SONNET,OPUS}_MODEL`(防 subagent 在自定义 base URL 上回退失败,如 DeepSeek 400 not found)。

**Direct HTTP LLM channel** (`llm/httpchat.go` + `LLMConfigProvider`): lightweight tasks (title formatting, description regeneration) — OpenAI-compatible `/v1/chat/completions`. Configured via `GET/PUT /api/settings/llm`. **Skills injection** (`llm/inject_skills.go` `BuildSkillsBlock`): active `skills` rows → `--system-prompt` before each spawn. UI in `SettingsSkills.tsx`. **Remote execution**: see "Agent Servers" subsection above.

**通道失败分类(2026-12-23)** —— 直连通道的每个失败都是带类型的 `*llm.ChannelError`(`Kind` = connect/timeout/status/decode/empty),**且带 `URL` 字段**(实际请求地址 = 配置的 base URL + 补上的 `/chat/completions`;不含凭据)。三个导出函数消费它:`llm.IsTransientChannelError`(该不该重试)、`llm.DescribeChannelError`(一行人话:状态码 + 请求地址,**不回显上游 body**)、`llm.ProbeChannel`(设置页「测试连接」,**瞬时失败自动重试 1 次** —— 探测结论会存成通道的「已验证」指纹,让一次误路由就把健康配置判死会让徽章说谎)。

**404 是瞬时状态,不是终态** —— 网关的 edge 会为**它自己误路由的那一次**请求回 404(实测:某网关对 `/v1/chat/completions` 回了一次 nginx 默认 404 页,而同一个客户端一分钟后打同一个 URL 就成功了 —— 路径是对的,那一次响应不是)。所以 `IsTransientChannelError` 把 404/408/429/5xx 都算可重试。代价有界:404 立刻返回,重试只花几秒;真正的 Base URL 配错时,最终消息仍然把**调用过的 URL** 摆出来。

**拆分(decomposing)路径的重试与降级**(`handler/wizard_coding_plan.go` `decomposePlanIntoSteps`)—— 实施计划→子任务的解析走直连通道,**没有 claude CLI 兜底**(CLI 太慢)。失败按上面这套分类决定重试:瞬时错误重试至多 `splitRetryMax=3` 次(1s/2s 退避,总预算 `splitRetryBudget=10m`),**配置类错误**(`llm not configured: base_url and api_key required`)直接终态。降级时 job 日志写的是 `describeSplitErr(err)` 的**人话版本**(状态码 + 请求地址,不再贴 nginx 的 HTML 错误页 —— 那页噪声把唯一有用的信息埋掉了);上游原始错误仍然进服务端日志。降级语义不变:整份计划作为 1 个子任务派发,绝不卡在 0 个子任务。

**「跳过 AI 整理」开关的两个入口(2026-12-23)** —— 直连通道的「整理」那一环(`GenerateDescriptionAndTitle` → `formatAndTitleViaHTTP`:结构化 Markdown + 提炼标题,一次 LLM 往返)有**两个**入口:`POST /api/requirements` 与 `PUT /api/requirements/{id}`,**都由 `skip_organize` 显式驱动**(`false` = 跑,`true`/缺省 = 原样存)。**`Update` 曾经不认这个字段**,于是「跳过 AI 整理」是个死开关:新建表单在挂载时就预建了一条**草稿行**(粘贴图片需要宿主行),提交走的是 `Update`,整理那一环从来没跑过 —— 用户把「跳过 AI 整理」关掉,LLM 依然一次没被调用。现在 `Update` 也认 `skip_organize=false`(缺省仍原样存,**编辑表单因此永远不会被改写**);整理失败只记日志、不影响保存(与 `Create` 同一姿态)。草稿行本身仍以 `skip_organize: true` 建 —— 它只有占位描述,整理必须发生在**提交那一刻的真实文本**上。

**图片占位符跨 LLM 往返**(`llm/attach_markers.go`)—— 描述里的粘贴截图是 `![image](nova://attachment/<id>)`。整理那一环的任务是「把散文重排成模板」,模型**会顺手吃掉它看不懂的行内引用**,而丢掉的截图比排版不完美更严重(用户粘它正是因为文字承载不了那个信息)。所以请求前把占位符换成编号哨兵(`[[ATTACH_1]]`,并追加一句「必须原样保留」),回来后再还原:留下的原位换回,**被模型丢掉的补到文末**,模型自己编出来的残留哨兵清掉。

### SSE + JobStore streaming pattern

Two distinct ways AI/long-running output reaches the browser, both under `text/event-stream`:

**A. Direct SSE** — handler starts `claude` (or another subprocess), parses `stream-json` events itself, and writes `data: {...}\n\n` frames with `http.ResponseController.Flush()` after each. Used by `wizard.DeepRefine`, `wizard.AnalyzeRequirement`, `wizard.GenerateDesignSSE`, `wizard.RefineDoc`, `wizard.ApplyDoc`, `review.StreamReviewJob`. The shared event protocol:

| `type`        | meaning                                  |
|---------------|------------------------------------------|
| `phase`       | human-readable status line ("🤖 ...")     |
| `tool_call`   | Claude is calling a tool (labeled by `toolCallLabel`) |
| `message`     | a line of assistant text                 |
| `tool_result` | truncated output of a tool call          |
| `error`       | failure                                  |
| `done` / `job_done` | terminal; carries final `history`/`result`/`status`/`exit_code` |

`toolCallLabel`(`wizard.go`) 映射 Claude 工具名到中文标签(Read/Bash/Glob/Grep/Write/Edit);`extractJSON`(`wizard_stream.go`) brace-match 抽 JSON;`isLikelyJSON`(`wizard_common.go`) 区分 plan-Markdown vs legacy JSON;`runClaudeStream` 捕获 `out.planContent`(plan-mode `Write` tool_use 写到 `~/.claude/plans/*.md` 的全文,给 `ArchitectDesign`);`scanner.Buffer` 长输出场景提到 `256K→4M`(新增 streaming handler 保留)。**B. JobStore + SSE** — `store.JobStore` 内存 ring buffer cap 50;`Job.Append` 广播到订阅 channel,`Job.Subscribe` 先重放历史再持续推送直到 `Finish`;`POST .../start` 创建 job 立即返回 ID,`GET .../jobs/{id}/stream` 订阅 SSE(replay + live + `job_done` 终止帧);**用户**:`wizard.StartCoding`(codegen)、`runner.Start`(docker compose up)、`review.StartReview`(PR review)、`sub_task_runner`(sub-task 派发)、`report.Generate`(weekly report)、`schedule_executor`(定时任务)、`agent_server.Check/Install`(远端环境)、`preflight.Install`(CLI 工具)。Jobs 内存 only,重启清空;`RunnerHandler.RunSession` 按 project_id 跟踪 live `docker compose` 进程,`Stop` SIGINT + 5s force-kill。

### Wizard pipeline (requirement → code)

The full flow lives in `handler/wizard*.go` (`wizard.go` + `wizard_analyst.go` + `wizard_architect.go` + `wizard_coding.go` + `wizard_subtask.go` + `wizard_orchestration.go` + `wizard_remote.go` + `wizard_stream.go` + `wizard_docs.go` + `wizard_common.go`) and the `RequirementDetail`/`DeepRefineChat`/`DocRefineChat`/`CodingChat` frontend components. A requirement moves through **three role-gated stages**, each completed by a manual user action (no AI self-declaration):

1. **`analyst-chat`** — multi-turn SSE conversation. The requirement analyst reads project files (via tools) and refines the requirement. Conversation history threaded through each request, returned in the `done` event. Completion is **manual** (the prompt no longer asks Claude to emit `[ANALYSIS_COMPLETE]`).
2. **`architect-design`** — runs Claude in **plan mode** (`--permission-mode plan`), restricting Claude to read-only tools + the plan-file Write. Claude explores the codebase, writes a technical implementation plan (Markdown) to `~/.claude/plans/<slug>.md`, and the handler captures the full plan content from the `Write` tool_use event in the stream (`runClaudeStream` → `out.planContent`). The plan Markdown is persisted to `requirements.design_docs` via `reqSvc.UpdateDesign`, status → `designing`. In plan mode the role persona is passed via `--append-system-prompt` (not `--system-prompt`) so the CLI's plan-mode instructions survive. Legacy JSON-format designs (from older runs) are still rendered field-by-field; `parseDesign` on the frontend detects plan Markdown by trying `JSON.parse` and falling back to `{ plan_markdown: raw }`. The architect stage forks off the analyst session (`--resume <analysis_sid> --fork-session`) so it inherits the full analysis conversation.
3. **`refine-doc` / `apply-doc`** — iterative refinement of a stored doc. `doc_type` is `"design"` (updates `design_docs`) or `"coding"` (returns a plain-text dev instruction, no DB write). `refine-doc` ends when Claude emits `[REFINE_COMPLETE]`. For `design` docs, `apply-doc` detects whether the stored doc is plan Markdown (`!isLikelyJSON`) and asks Claude to output updated Markdown (not the legacy JSON schema); the raw Markdown is persisted directly (no `extractJSON`).
4. **`start-coding`** — creates a JobStore job, checks out the dev branch, and runs `llm.GenerateCode` in a goroutine, streaming `tool_call`/`message`/`tool_result`/`done` events into the job. On `job_done` the frontend sets status `developing`; the user manually marks `done`. **`start-coding-immediate`** (LaunchSpec 入口,由 `DesignCodingImmediateModal` 触发)跳过手动 refine-doc,把 design+coding 一次性派发到 JobStore。

Beyond the linear stages: **Sub-task 自动编排** — coding 阶段后,Claude 可将剩余工作拆分为 `sub_tasks` 行,`wizard_orchestration.go` 创建 `orchestration_batches`,`scheduler/orchestration_queue.go` 10s tick 派发,`sub_task_runner.go` 独立执行(UI: `SubTaskPanel.tsx`)。**Auto commit-push-PR** — 全部子任务完成后,`handler/merge.go` 触发 `git commit` + `git push` + 自动创建 PR(走 `platform.Client.CreatePR`)。**执行环境 (ExecEnv)** — design / coding / sub-task 三阶段都暴露 `local / agent-server` 二选一(`ExecEnvSelect.tsx`),后端经 `BuildRemoteEnvPairs*` 决定本地 spawn 或 SSH 远端执行。

The gates map to status transitions: `draft → analyzing` (enter analyst chat) → `designing` (architect-design) → `designed` (manual 方案完成) → `developing` (start-coding) → `done` (manual 开发完成,触发 auto commit-push-PR).

#### 子需求方案参考主需求 (`prompt/parent_context.go` + `handler/wizard_architect.go`)

`requirements.parent_id` 是**仅一层、同项目**的父子嵌套。子需求做 `architect-design` 时原本只看得到自己的标题/描述/附件,主需求里已定的方案、规格、日志、截图全部不可见 —— 于是子需求方案要么与主需求冲突,要么重复设计。`BuildParentContextBlock` 补上这一段,但它是**输入 + 输出**两层:

- **输入层**:`buildParentBlock`(在 `prepareArchitectDesign` 里同步构造,与自身的 attachment manifest 并列)读主需求 → 校验「存在 + 同项目 + 自身非子需求」→ 用 `resolveAttachDir` 解析附件目录(远端执行会把主需求附件同步到该 Agent Server 自己按 `parent_id` 分的目录,与子需求互不覆盖)→ 渲染成 `## 主需求参考（本需求是其子需求）`。描述截断 4KB、方案截断 16KB,**按 rune 截**(按字节会劈开中文字符产生乱码);`design_docs` 为空或遗留 `"[]"` 一律按「主需求尚无方案」处理;附件清单自带的 `## 📎 已附加文件` 标题被改写成 `#### 主需求的附件`,否则父子两个同名清单模型分不清谁的附件是谁的。
- **输出层**:块里同时写死契约,要求方案必须含 `## 主需求关联上下文`(`prompt.ParentContextHeading`)章节,固定四个三级小节(来源 / 继承的约束与决策 / 分工边界 / 相关附件)。**为什么必须提炼进子需求自己的方案**:下游只读子需求自己的 `design_docs` —— `wizard_coding.go` / `wizard_coding_plan.go` 的 `effectiveDesignDocs`、`wizard_subtask.go` 拆子任务、`wizard_docs.go` 的 refine/apply,都不去读主需求。提炼一旦进了 `design_docs`,这些链路**一行都不用改**就带上了主需求上下文,子需求方案因此自包含。

几处不显然的取舍:

- **放用户 prompt 而非 system prompt**:system prompt 已经承载子需求自己的附件清单;而且 design 阶段经常是 `--resume` 分析会话或带 `DesignContextSummary` 的全新会话,两者都没见过主需求 —— prompt 才是每轮必带的位置。本地 claude 与远端 worker 共用 `p.Prompt`,所以 `wizard_remote.go` 无需改动。
- **追加点只有一处**:`prepareDesignWorkspace` 在三个 prompt 分支(analyst resume / skip-analysis 全新 / 带 `DesignContextSummary` 前缀)**之后**统一 append,而不是抄进三个分支(抄三遍必然漂移)。
- **prompt 契约是软保证,落库校验是硬保证**:`finalizeArchitectRun` 在 `UpdateDesign` 前调 `HasParentContextSection`,缺失就往 job 流打一条 `phase` 告警并在方案末尾追加 `BuildParentContextFallback(p.Parent)`,**不自动重跑**(省一轮 token)。`HasParentContextSection` 是围栏感知(fenced block 里引用章节不算)+ 严格二级(`###` 不算),宁可漏判(多一段附录)也不能误判(静默丢掉主需求上下文)。附录标题是 `## 主需求关联上下文（自动附录）`,仍满足 `HasParentContextSection`,所以**粘得住**,refine 不会反复追加。
- **refine / apply 保护**:`parentContextKeepRule` 在 `req.ParentID != ""` 且文档确实含该章节时,给 refine / apply 的 prompt 追加保留规则 —— 否则模型会把它当「对话里没提过的冗余」删掉。文档里没这节时不追加规则(让模型保留一个不存在的章节,只会诱发它凭空编一节)。`doc_type == "coding"` 路径不受影响。
- **一切失败降级为「无父需求」**,绝不阻塞设计(与 `roleConfig` 的「broken config 不阻塞」同构):主需求被删、跨项目、主需求自身也是子需求(防御性复查,仅一层由 schema 保证)都只记日志返回空。`ParentBlock == ""` 时 prompt 与落库行为**逐字不变**,由单测钉住。
- 存量子需求的旧方案不含该章节,重新设计或 refine 后才产生,**不做批量回填**。主需求后续再改也不会自动同步(自包含的代价),要更新就重跑设计或在 refine 里让模型重新提炼。

#### 阶段答疑对话 (Stage Q&A Chat, `handler/wizard_qa.go` + `service/requirement_qa.go` + `prompt/qa_chat.go`)

需求详情页在两条"生产型"会话旁各挂一个只读答疑面板(`components/StageQAChat.tsx`)：**方案设计会话**(`requirements.design_session_id`)与**开发会话**(`coding_session_id`)。用户问"这里为什么这么设计"时，原有入口都有副作用 —— `refine-doc`/`apply-doc` 是改文档流程，`developer-chat`/`adjust-coding` 会续写甚至覆盖 `coding_session_id`，把答疑混进生产主线。

本功能是**第三条路径**：首问 `--resume <源会话> --fork-session --session-id <预铸uuid>` fork 出一个独立 QA 会话，后续轮次纯 `--resume <QA会话>`。fork 继承原会话全部上下文，但答疑的任何一轮都**不写回原会话** —— `design_session_id`/`coding_session_id` 及其 jsonl 转录零污染。

- **数据模型**：`requirement_qa_turns` 一行一问一答（不是转录表）。答疑由后端 job 化执行，答案必须由后端落库（用户关掉浏览器答案不能丢），且 `status`/`job_id`(刷新重连)/`resumed`(降级按轮发生) 天然是 per-turn 字段。会话元数据记在每轮行上，不设第二张表：当前 QA 会话 = 最新一条非 error 轮的 `session_id`；`source_session_id` 是 fork 来源快照。
- **`resolveQASession` 三分支**（纯函数，单测钉全分支）：①**resume** —— 线程 QA 会话还在且 `source_session_id` 与当前阶段会话一致（或阶段会话为空/为空快照）→ 续接；②**fork** —— 阶段会话存在但快照失配（用户重跑了阶段）→ 从新会话重新 fork，旧轮保留展示；③**fresh** —— 都没有 → 预铸 id + 全量上下文注入 prompt。`source_session_id == ""` 的降级轮会被当作可 resume（它自己已经带着粘贴的上下文 + 问答历史），否则下一问会重新 fork 并丢掉用户刚建立的问答。
- **只读保证**：`qaChatDisallowedTools = {"Write","Edit"}` → `--disallowedTools`；prompt 再声明"只答疑、不改文件、不改文档、禁止输出实施计划"。**不用 plan 模式**（plan 模式的 CLI 指令会诱导模型写 plan 文件）。
- **单终点落库**：`runStageQA` 的每条出口都走 `finishQATurn`（答案过 `service.SanitizeMermaidBlocks`，错误文本存进 `answer` 让气泡不空）。stale `--resume` 与 fork 守卫失败都**降级重跑 fresh**（`resumed=0`、`source_session_id=''`），不硬错 —— QA 只读，降级代价只是回答浅一点。
- **fork 守卫的求值时机**：`requireAnchoredFork(reqRow, projectPath)` 必须在 `resolveWorkDir` **之前**调用，且第二参数是**项目路径**而非 worktree —— 前者可能 clear + 重建漂移的 `worktree_path`（此时内存副本不再反映源会话的生成环境），后者本身是 git 仓库，传 worktree 会让守卫每次误触发。
- **超时**：`CLAUDE_TIMEOUT` 不作用于 `StreamCmd` 路径（ctx 由 caller 拥有），实际治理是 `runClaudeStream` 的 stall watchdog → `qaStallTimeout=10m`（fork 后要重读代码，3m 偏紧）+ `qaHardTimeout=30m` 绝对 cap。
- **孤儿修复**：turn 行在 spawn 前就写 `running`，后端重启 / JobStore 驱逐会留下永不完成的轮。`Ask`/`List` 入口 lazy 修复（job 已不在 → `MarkOrphaned` 翻 `error`），前端不会看到永久 spinner。
- **v1 仅本地执行**（对「ExecEnv 约定」的显式豁免）：远端 run 的 jsonl 已由 `syncSessionDownWithTimeout` 下行同步到本地 slug 目录，本地 fork 通常可行；副本缺失表现为 stale → 自动降级，闭环成立。
- **空结果 ≠ 崩溃，且会自动降级重试**（2026-11）：用户报的「Claude 异常退出: exit status 143」其实是**空结果**——CLI 交了终态 `result` 事件（subtype=success）但正文为空，模型**一次都没被调用**（fork 继承了父会话里未完成的后台命令，CLI 的「后台命令没跑完」通知排在提问前面吃掉了这一轮）。143 是 NovaWorkbench 自己收尾 kill 进程组产生的（CLI 把 SIGTERM 当正常退出）。三处修复：①**归因**（公共层 `wizard_stream.go`）：新增 `killReasonPostResult`（拿到 result 后的收尾 kill 记为我们自己的），`gotResult` 分支杀进程组前登记；空结果走新的 `emptyResultMessage()`（不再是「Claude 异常退出」），诊断行**末尾追加** `结果子类型=` / `模型轮次=`（既有字段顺序不动）。`claudeStreamOutcome` 增 `resultEventSeen/resultSubtype/numTurns/resultStopReason/sawAssistantMsg/emptyResult`——注意 `sawAssistant` 在 result 分支也会置位，**不能**用来判断「模型是否出过声」。②**自愈**（答疑路径 `wizard_qa.go`）：`shouldRetryQAFresh()` 用 `probeClaudeTranscript`（只读 type+timestamp，不读正文）证明「api-request=0」⇒ 这一轮败在 fork 机制 ⇒ **自动改用 fresh 模式**（上下文粘贴进 prompt）重跑一次；fresh 成功后 `source_session_id` 落空 ⇒ 下一轮命中 resume 分支，**被污染的父会话再也不会被 fork**。判定要求「转录证明没发过请求」（或 CLI 自报 `num_turns=0` 且无转录），模型出过声时**不重试**（避免掩盖「模型真答了但正文为空」）。③**留痕**：`requirement_qa_turns.error_kind` 新列（`empty-result` / `empty-result-after-fallback` / `stale-session` / `fork-guard` / `cli-crash` / `timeout`），失败分类落库，下一次同类故障从一行日志就能判断是「模型没被调用」还是「模型答了但丢包」。前端 `StageQAChat.tsx` 在失败轮给「重试」按钮（用同一个问题重新提问）。**其他 resume/fork 路径**（追加调整 / 子任务 fork / review 追问）同样可能空结果：①③是公共层，它们立刻受益于「不再误报 143」；②的自动降级目前只在答疑路径接了（子任务路径有自己的 `retryForkAsFreshSession`）。

API：`POST /api/wizard/qa-chat`（返回 `{job_id, turn_id}`，流复用 `GET /api/wizard/jobs/{id}/stream`）+ `GET`/`DELETE /api/requirements/{id}/qa-chat/{stage}` + `DELETE .../turns/{tid}`。前端 `qaChatApi`；答案**不从 SSE 重建** —— `job_done` 后重拉线程，流只用于进度反馈。

### Preflight (`internal/preflight/`)

`preflight.New(CLAUDE_BIN)` builds a registry of runtime deps (`claude`, `node`, `npm`, `git`, `docker`) — `claude`/`node`/`npm` are required, `git`/`docker` are optional (docker enables the runner's compose sessions). `Registry.CheckAll` is network-free (LookPath + `--version`, 5s timeout); runs at startup, never halts the server. Surfaced at `GET /api/preflight` and folded into `/api/health` (`ready` flag = claude installed).

`EnsureAll` / `Install` perform best-effort platform installs — **macOS: Homebrew**; **Debian/Ubuntu: apt + nvm**; **Windows: choco/winget (best-effort)** — and stream per-line progress into a `*store.Job` via the shared JobStore+SSE pattern, so the frontend renders a live "正在安装 Claude CLI..." panel. `NOVA_AUTOINSTALL=0` disables startup auto-install; the user can still trigger `POST /api/preflight/install` from the settings page. The `claude` dep's `Install` installs via `npm install -g @anthropic-ai/claude-code`; its `DependsOn` ensures `npm` (and thus `node`) is installed first. AI features degrade gracefully — `llm.Gateway` falls back to `analyzeStub` when the CLI is missing, so a host without claude still boots.

### Platform abstraction (`internal/platform/`)

`platform.Client` interface (`ListOpenPRs`, `SubmitComment`, `CreatePR`, **commit-language detection**) with three impls: `githubClient`, `gitlabClient`, `giteaClient`. `platform.New(platform, baseURL, token)` returns the right one — GitHub hits `api.github.com`; GitLab/Gitea need a `base_url` (Gitea requires it). Tokens are stored in the `platform_tokens` table and linked to a project via `projects.platform_token_id`. **GPG 签名**: `handler/gpg.go` + `gpg_local.go` + `gpg_remote.go`;**commit-language detection** 在 Scanner 中推断 commit message 语言,写入 `projects.commit_lang_override`,merge 阶段注入 prompt。

### Scanner (`service/scanner.go`)

`Scan` detects project type from indicator files (`go.mod` → Go, `package.json` → Node.js, etc.), records AI config files (`CLAUDE.md`/`AGENTS.md`/`.cursorrules`) in `projects.claude_files`, indexes those docs plus a top-level structure summary into the `knowledge` table (upsert keyed on `source_ref`/`source_type`), and runs **commit-language detection** 推断 commit/PR message 语言(配合 Platform 的 `CreatePR`)。

### Deployment surfaces

- **本地开发**: `make run` + 独立 `npm run dev`(HMR)。
- **systemd 安装**: `sudo nova install`(`servicemgr_linux.go` 写 `/etc/systemd/system/nova.service` + `daemon-reload` + `enable --now`);卸载 `sudo nova uninstall`(保留数据目录)。
- **Agent Server**: `deploy/agent-worker/` 提供 systemd unit 模板;`agent-worker/server.mjs` Node 18+ listen `127.0.0.1:7000` 作为 nova ↔ 远端 `claude` CLI 桥接。
- **打包**: `packaging/nfpm.yaml`(nfpm 出 **deb 给 apt 源**,见 `.github/workflows/release.yml:201` 注释,未输出 rpm);`apt` 源配置见 `README.md → apt 安装`。
- **Release + CI/CD**: `docs/RELEASE.md` 详述 Release Please + ldflags 注入 `version.Version`;`.github/workflows/{deploy,terraform,release,release-please}.yml` 跑 CI/CD(`release-please.yml` v0.5.0 起接管自动 PR);`terraform/` IaC prod provisioning。
- **Docker Compose**: `deploy/docker-compose.{prod,preview}.yml` + `docker-compose.nginx-proxy.yml`(nginx-proxy TLS/host 路由);`deploy/setup/` host bootstrap 脚本;`scripts/start.{sh,ps1}` 启动辅助;`scripts/check-i18n-keys.mjs` + `scripts/check-i18n-cjk.sh` CI i18n 完整性检查。

## Frontend

- **API 客户端 (`frontend/src/api/`)** — **单文件 `client.ts`** 集中 29 个 `*Api` 对象 + `api.get/post/put/patch/delete` 包装;`stream.ts` (93 行) 是 `createEventStream()` SSE 替代品。28 个 `*Api`:`projectsApi` / `dashboardApi` / `fsApi` / `memoriesApi` / `knowledgeApi` / `scannerApi` / `subTasksApi` / `subTaskConfigApi`(v0.5.0 新增) / `requirementsApi` / `wizardApi` / `runnerApi` / `mergeApi` / `reviewApi` / `platformApi` / `claudeApi` / `llmApi` / `databaseApi` / **`rolesApi`(AI persona)** / `skillsApi` / `reportsApi` / `usageApi` / `authApi` / **`aclApi`(RBAC, 含义与 `rolesApi` 不同)** / `preflightApi` / `agentServersApi` / `schedulesApi` / `gitSyncConfigApi`(v0.5.0 新增) / **`codeReviewsApi`(分支 Review 会话 + 追问 `listFollowups`/`ask`/`removeFollowup` + 重新生成与版本 `regenerate`/`listRevisions`/`getRevision`/`restoreRevision`,与 `reviewApi` 的 PR 面并存)** / **`qaChatApi`(阶段答疑:`list`/`ask`/`reset`/`removeTurn` + `streamJobUrl`,复用 `GET /api/wizard/jobs/{id}/stream`)**.
- **路由表 (`App.tsx:55-83`, `RequireAuth` + `<Layout>` 包裹)**: `/login` `Login`; `/` `Dashboard`; `/wizard` `WizardPage`; `/projects/add` `AddProject`; `/projects` `ProjectsList`; `/projects/:id` `ProjectDetail`(内嵌 `/projects/:id/reports` 由 `ProjectWeeklyReport` 渲染); `/requirements` `RequirementsList`; `/requirements/calendar` `RequirementsCalendar`; `/requirements/:id` `RequirementDetail`; `/schedules` `SchedulesPage`; `/knowledge` `KnowledgePage`; `/chat` `Chat`(占位); `/reports` `Reports`(占位); `/settings` `Settings`(嵌套 `index=SettingsTokens` / `users=SettingsUsers` / `acl=SettingsACLRoles` / `roles=SettingsRoles` / `agent-servers=SettingsAgentServers` / `skills=SettingsSkills` / `claude=SettingsClaude` / `llm=SettingsLLM` / `subtask=SettingsSubTask` / `git-sync=SettingsGitSync` / `database=SettingsDatabase` / `preflight=SettingsPreflight`)。

- **i18n (`frontend/src/i18n/`)** — `i18next ^26` + `react-i18next ^17`,顶层 init 在 `i18n/index.ts`(模块顶层自调用 `initI18n()`,先于 App 挂载)。支持 `zh-CN` / `en-US`(`i18n/constants.ts`),18 对模块(`chat`/`common`/`components`/`dashboard`/`errors`/`knowledge`/`login`/`nav`/`projects`/`reports`/`requirements`/`schedules`/`settings`/`status`/`time`/`wizard` 等)。`LanguageSwitcher` 嵌在 `Layout` 与 `Login`。`utils/lang.ts` 持久化到 localStorage + `users.locale`。`utils/intl.ts` 提供 `fmtDate`/`fmtDateTime`。
- **登录**: `/login` + `Login.tsx` + `AuthProvider`(`utils/auth.tsx` 提供 `useAuth` hook)。401 → 自动跳 `/login`(`api/stream.ts:46-50`)。
- **components/** + **utils/**: `Layout` + `FolderPicker` + 三个 Chat(`DeepRefineChat`/`DocRefineChat`/`CodingChat`)消费 SSE over `fetch` + 手动 `ReadableStream`;另含 `AtMentionTextarea` / `ContextUsageBar` / `ExecEnvBadge` / `ExecEnvSelect` / `FullscreenButton` / `MarkdownViewer` / `ModelSelect` / `ScheduleModal` / `SessionContextStrip` / `StatusChips` / `SubTaskPanel` / `SummarizeToRequirementModal` / `DesignCodingImmediateModal`(v0.5.0 新增) / `DevSourceBadge`(v0.5.0 新增),子目录 `calendar/` + `icons/` + `CreateRequirementForm/`;utils 含 13 个工具文件 `auth.tsx`(`AuthProvider`)/ `errMsg.ts` / `exportDesignPdf.tsx` / `intl.ts` / `lang.ts` / `logLines.ts` / `modelConfig.ts` / `modelWindow.ts` / `phaseGroups.ts` / `preview.ts` / `statusChips.ts` / `time.ts` / `useFullscreen.ts`。
- **Markdown 排版单一来源 (`frontend/src/styles/markdown-prose.css`)** — `MarkdownRender` 只吐裸 `<h2>`/`<table>`/`<pre>`,不带任何 class,所以排版必须由宿主提供。排版规则统一收敛到 `.md-prose` 这一个类:给渲染 `<MarkdownRender />` 的外层元素加上 `md-prose` 即可,尺度用 `--md-prose-size` / `--md-prose-lh` 微调(`MarkdownViewer` 14px、`KnowledgeMarkdown` 15px、Code Review 报告 14px)。**新增 Markdown 渲染面请直接复用 `.md-prose`,不要再抄一份排版**——此前 `.md-viewer-body` / `.kmd` 各维护一份近似副本并各自漂移,而 Code Review 报告干脆一条排版都没有、退化成浏览器默认样式。图片 / mermaid 不在此文件内:由 `MarkdownRender` 的 `.image-figure` / `.mermaid-svg` 接管,以保证缩放 + 下载工具栏一致。
- **vite.config.ts** — dev server proxies `/api` → `:9527`。
- **Dockerfile** — `dev` (npm install + `vite --host`), `build` (tsc + vite build), `prod` (nginx serving `dist`)。

### UI 一致性审计 (`scripts/ui-audit/`)

全局复查前端「哪里不统一」的工具,只读、不改 UI。流程:**取证 → 判定 → 复核 → 落盘 → 建单**。

- **取证** — `playwright-core` 驱动 Chromium 逐路由截图(`screenshots/<route>.png`),同时在页面内注入探针采集每个语义控件(`btn-primary` / `input-text` / `card` / `badge` …)的**计算样式指纹**;`manifest.json` 记录 git commit 与每张图的 sha256,证据可校验。
- **判定** — 两类证据:**静态规则**(R1–R10、R13:调色板外硬编码色、令牌被写字面量、类名两套写法、通用类名落在页面私有样式表里、状态色双套词汇表、`<MarkdownRender>` 未挂 `.md-prose`…)与**运行时漂移**(R11:同一控件在不同页面的 computed style 不一致——这是用户真正感知的「不统一」)。`run.mjs check` 只跑静态规则,无需浏览器、无需模型、**也无需 npm install**(`run.mjs` 对浏览器驱动是懒加载),可作 CI 门禁(与 `baseline.json` 比对,只对**新增**违规失败)。每条规则自带稳定 `signature`(标识发现本身——类名、语义角色——而不是它提到的文件),否则改任何一个无关文件都会误报「新增违规」。
- **复核** — `claude -p ... --dangerously-skip-permissions` 让模型 **Read 工具真的打开 PNG** 复核,剔除误报并把标题/描述/建议改写成用户视角;失败即降级为规则文案,不阻断建单。
- **落盘 + 建单** — 截图与报告推到专用分支 `audit/ui-<run-id>` 的 `docs/ui-audit/<run-id>/`,Issue 正文用 raw 绝对 URL 嵌图;每条不一致点**单独**建一个 GitHub Issue(label `ui-audit` + 严重度),run-id 写进正文(`<!-- ui-audit-run: … -->`)用于去重。推送走**临时 git worktree**:不动当前 checkout 的分支,也不要求工作树干净(否则工具自己没提交时就推不了自己的证据)。分支**不要删**——Issue 里的截图链接指向它。

```bash
make ui-audit-deps                                     # 装 playwright-core(复用系统 Chrome,不下载浏览器)
make ui-audit BASE_URL=http://localhost:9527            # 跑全流程并建 Issue
make ui-audit-review  RUN_ID=20261025-2015             # 复用已有采集,只重跑模型复核
make ui-audit-publish RUN_ID=20261025-2015             # 复用已有采集,只推证据+建单
make ui-audit-check                                    # CI 门禁(无浏览器、无模型、无 npm install)
```

**约定**:新增样式一律走 `index.css` 的 `var(--token)`,通用类名(`btn-*` / `form-*` / `input-*`)必须定义在 `frontend/src/index.css` 而不是页面私有样式表——历史上 `.btn-secondary` 落在 `pages/Settings.css`,导致没 import 那张表的其他页面拿不到样式,同一个按钮在不同页面高度从 27px 到 54px 不等。
## Key Conventions

- **API envelope**: every JSON response is `{success: bool, data: T, error: {code, message, suggestion?}}` via `writeJSON`/`writeError`. Throw on the client if `success` is false.
- **SSE frames**: `data: <json>\n\n`, flushed per event. Job-stream handlers replay history, push live lines, then emit one `job_done`/`done` frame and return.
- **Go router**: `mux.HandleFunc("METHOD /path/{id}", ...)`; read path params with `r.PathValue("id")`.
- **`WriteTimeout: 0`** on the server — SSE and long background jobs manage their own timeouts; do not add a global write timeout.
- **Language**: code/comments in English; UI text and AI prompts in Chinese.
- **Design system**: colour + scale tokens live in `frontend/src/styles/tokens.css` (imported first by `index.css`) — the only place a colour literal may appear. Dark is the default theme (`data-theme="dark"`), light is `[data-theme="light"]`; the preference is `localStorage['nova_theme']`, resolved by an inline script in `frontend/index.html` before the CSS loads. Component classes stay in `index.css`. See `docs/design-system.md`.
- **Status colours go through the tone contract**: `utils/statusTone.ts` maps a domain status to `neutral | info | live | warn | ok | bad`; render with `StatusBadge` / `tone-*` classes. Adopted today by `pages/SchedulesPage.tsx` (run statuses) and the `pages/RequirementDetail.tsx` header (requirement lifecycle); the legacy `.status-*` badges elsewhere are being migrated. `live` (amber + pulse + `.is-live` top line) is reserved for "an agent is running right now"; `warn` is the same amber, static. Fonts: self-hosted IBM Plex Sans / Mono (latin subset), CJK via the system stack.
- **Requirement status lifecycle**: `draft → analyzing → designing → designed → developing → done` (plus `archived`). Three role-gated stages (analyst / architect / developer); each completion gate is a manual user action.
- **i18n key 规范**: 增删 i18n key 必须同步更新 `frontend/src/i18n/locales/{zh-CN,en-US}.ts`;CI 跑 `scripts/check-i18n-keys.mjs`(zh/en 同步校验)与 `scripts/check-i18n-cjk.sh`(扫 zh 漏译)。
- **ExecEnv 约定**: `local / agent-server` 必须在 design / coding / sub-task 三阶段以及 Code Review 都通过 `ExecEnvSelect.tsx` 暴露选择;后端经 `BuildRemoteEnvPairs*` 决定本地 spawn 或 SSH 远端执行。