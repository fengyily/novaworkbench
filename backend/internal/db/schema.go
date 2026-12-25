package db

import (
	"fmt"
	"regexp"
	"strings"
)

// canonicalSchema is the single source of truth for the database schema,
// written in SQLite-flavored DDL. Dialect fixups (see fixupSchema) translate
// it for MySQL / PostgreSQL at migration time — keep this block portable:
// no driver-specific functions, only TEXT/INTEGER/DATETIME column types.
const canonicalSchema = `
CREATE TABLE IF NOT EXISTS projects (
	id TEXT PRIMARY KEY,
	name TEXT NOT NULL,
	local_path TEXT NOT NULL UNIQUE,
	remote_url TEXT DEFAULT '',
	status TEXT DEFAULT 'active',
	default_branch TEXT DEFAULT 'main',
	project_type TEXT DEFAULT '',
	claude_files TEXT DEFAULT '{}',
	added_at DATETIME DEFAULT CURRENT_TIMESTAMP,
	updated_at DATETIME DEFAULT CURRENT_TIMESTAMP,
	last_scanned_at DATETIME,
	description TEXT NOT NULL DEFAULT '',
	description_manual INTEGER NOT NULL DEFAULT 0,
	description_hash TEXT NOT NULL DEFAULT ''
);

-- Project-level CLAUDE.md (the "项目级约定" asset). Stored in the DB on
-- purpose: the document is a managed asset of the platform, not a file in
-- the user's repository — it must work for non-git projects too, and it
-- must never dirty a working tree.
--
-- One row per project (project_id is UNIQUE). md_content is MEDIUMTEXT on
-- MySQL (see mysqlMediumTextCol) because a CLAUDE.md can exceed the 64KB
-- TEXT ceiling. The injection side truncates at 32KB anyway.
CREATE TABLE IF NOT EXISTS project_claude_docs (
	id TEXT PRIMARY KEY,
	project_id TEXT NOT NULL UNIQUE,
	md_content TEXT NOT NULL DEFAULT '',
	source TEXT NOT NULL DEFAULT 'generated',
	generated_at DATETIME,
	-- manual_edited_at: when a HUMAN last edited the document. It is the
	-- guard flag for the destructive replaces (an AI regeneration, a disk
	-- import): while it is set, such a replace needs an explicit
	-- confirmation from the user. NULL = the current content is purely
	-- machine-written and may be replaced without asking.
	manual_edited_at DATETIME,
	updated_at DATETIME DEFAULT CURRENT_TIMESTAMP,
	FOREIGN KEY (project_id) REFERENCES projects(id) ON DELETE CASCADE
);

-- project_claude_doc_revisions: frozen history of the project-level
-- CLAUDE.md. Every destructive replace snapshots the OUTGOING document
-- here first, so a hand-edited version the user has already read is never
-- lost without a way back. Mirror of code_review_revisions /
-- design_revisions with owner = project_id.
--
-- reason says WHY the snapshot was taken ('regenerate' / 'import' /
-- 'restore'), so the history reads as a sequence of events.
CREATE TABLE IF NOT EXISTS project_claude_doc_revisions (
	id TEXT PRIMARY KEY,
	project_id TEXT NOT NULL,
	md_content TEXT NOT NULL DEFAULT '',
	source TEXT NOT NULL DEFAULT '',
	reason TEXT NOT NULL DEFAULT '',
	created_at DATETIME DEFAULT CURRENT_TIMESTAMP,
	FOREIGN KEY (project_id) REFERENCES projects(id) ON DELETE CASCADE
);

CREATE INDEX IF NOT EXISTS idx_pcd_rev_project ON project_claude_doc_revisions(project_id);

CREATE TABLE IF NOT EXISTS memories (
	id TEXT PRIMARY KEY,
	project_id TEXT NOT NULL,
	type TEXT NOT NULL DEFAULT 'business_context',
	title TEXT DEFAULT '',
	content TEXT NOT NULL,
	source TEXT DEFAULT 'user_input',
	file_path TEXT DEFAULT '',
	tags TEXT DEFAULT '[]',
	created_at DATETIME DEFAULT CURRENT_TIMESTAMP,
	updated_at DATETIME DEFAULT CURRENT_TIMESTAMP,
	valid_until DATETIME,
	FOREIGN KEY (project_id) REFERENCES projects(id) ON DELETE CASCADE
);

CREATE TABLE IF NOT EXISTS requirements (
	id TEXT PRIMARY KEY,
	project_id TEXT NOT NULL,
	title TEXT NOT NULL,
	description TEXT DEFAULT '',
	status TEXT DEFAULT 'draft',
	priority TEXT DEFAULT 'medium',
	kind TEXT NOT NULL DEFAULT 'requirement',
	acceptance_criteria TEXT DEFAULT '[]',
	design_docs TEXT DEFAULT '[]',
	conversation_ids TEXT DEFAULT '[]',
	assigned_to TEXT DEFAULT '',
	created_by TEXT DEFAULT 'user',
	source_requirement_id TEXT NOT NULL DEFAULT '',
	branch_name TEXT NOT NULL DEFAULT '',
	worktree_path TEXT NOT NULL DEFAULT '',
	wiki_docs TEXT NOT NULL DEFAULT '',
	created_at DATETIME DEFAULT CURRENT_TIMESTAMP,
	updated_at DATETIME DEFAULT CURRENT_TIMESTAMP,
	completed_at DATETIME,
	-- Calendar-view scheduling fields. Both nullable so legacy rows stay on
	-- the original created_at anchor without a backfill — the frontend treats
	-- (NULL, NULL) as "未排期" and falls back to created_at. Writes go through
	-- service.UpdateSchedule which validates end >= start.
	planned_start_at DATETIME,
	planned_end_at DATETIME,
	FOREIGN KEY (project_id) REFERENCES projects(id) ON DELETE CASCADE
);

-- 需求「执行顺序依赖」的边表。子需求之间平级（requirements.parent_id 才是
-- 层级边，全部子需求都指向同一个主需求），先后关系用这张**独立的**边表
-- 表达 —— DAG 天然多对多，需要 UNIQUE 防重复边、需要按「被依赖方」反查
-- （删除前置时清理）、需要跨库迁移；JSON 列在 MySQL 上既无法建索引也
-- 无法反查。
--
--   requirement_id —— 依赖方（后置子需求）
--   depends_on_id  —— 被依赖方（前置子需求）
--   batch_id       —— 同一次「方案拆分」的批次 id（spb_xxx）；跨批次不建边
--
-- MySQL 不能索引 TEXT 列 —— depends_on_id 必须进 mysqlIndexedCol 白名单，
-- 否则 CREATE TABLE 在 MySQL 上直接失败（SQLite / Postgres 会静默接受）。
--
-- 悬空边的清理不依赖 ON DELETE CASCADE：SQLite 从不开 PRAGMA foreign_keys，
-- CASCADE 不会触发，必须由 service 显式删两个方向。
CREATE TABLE IF NOT EXISTS requirement_dependencies (
	id             TEXT PRIMARY KEY,
	requirement_id TEXT NOT NULL,
	depends_on_id  TEXT NOT NULL,
	batch_id       TEXT NOT NULL DEFAULT '',
	created_at     DATETIME DEFAULT CURRENT_TIMESTAMP,
	UNIQUE(requirement_id, depends_on_id),
	FOREIGN KEY (requirement_id) REFERENCES requirements(id) ON DELETE CASCADE,
	FOREIGN KEY (depends_on_id) REFERENCES requirements(id) ON DELETE CASCADE
);
CREATE INDEX IF NOT EXISTS idx_req_deps_depends_on ON requirement_dependencies(depends_on_id);

-- ── 跨项目需求 (cross-project requirement) ─────────────────────────────────
--
-- 一个横跨多个项目 / 仓库的顶层需求实体。它与 requirements **并存**而不是
-- 合并：requirements.project_id 是 NOT NULL + FK + CASCADE，且既有数十条路径
-- 假设「一需求一项目」（worktree 隔离 / git 分支 / PR / review / 子任务编排 /
-- token 统计），把 project_id 改成可空会波及全部路径。
--
-- 子需求仍然是普通的 requirements 行（各归各的项目），通过
-- requirements.cross_requirement_id 挂回本实体 —— 这样子需求自动继承现有的
-- analyst / architect / coding 三阶段与全部下游能力，不重复造轮子。
--
-- MySQL 不能索引裸 TEXT 列 —— cross_requirement_id / phase_id 必须进
-- mysqlIndexedCol 白名单，否则 CREATE TABLE 在 MySQL 上直接失败。
CREATE TABLE IF NOT EXISTS cross_requirements (
    id                  TEXT PRIMARY KEY,
    title               TEXT NOT NULL,
    description         TEXT NOT NULL DEFAULT '',
    status              TEXT NOT NULL DEFAULT 'draft',
    priority            TEXT NOT NULL DEFAULT 'medium',
    kind                TEXT NOT NULL DEFAULT 'requirement',
    acceptance_criteria TEXT NOT NULL DEFAULT '[]',
    -- 整体方案（JSON 数组，形状与 requirements.design_docs 一致）
    design_docs         TEXT NOT NULL DEFAULT '[]',
    design_session_id   TEXT NOT NULL DEFAULT '',
    design_job_id       TEXT NOT NULL DEFAULT '',
    -- 拆分批次 id（spb_xxx）：标记这个跨项目需求已经被拆分过。'' = 从未拆分。
    --
    -- 它是「一个跨项目需求只能拆一次」这条不变量的**原子**载体：确认拆分时
    -- 用一条带条件的 UPDATE 抢占它（条件里还带 NOT EXISTS(子需求)），并发
    -- 重复确认只有一方能抢到 —— 另一方拿到 0 行受影响，整批回滚。
    split_batch_id      TEXT NOT NULL DEFAULT '',
    -- status_locked: 生命周期状态被**人工**设置过（归档 / 手动标记完成 …），
    -- 标记为 1 时读路径的派生刷新不得改动它 —— 人工的判断不能被下一次 GET
    -- 悄悄重算掉。0 = 状态由派生逻辑接管。
    --
    -- 锁在「事实变了」时释放：整体方案被保存 / 拆分产生新子需求 —— 这两件事
    -- 改变了状态所依据的事实，机器重新接管生命周期。
    status_locked       INTEGER NOT NULL DEFAULT 0,
    created_by          TEXT NOT NULL DEFAULT 'user',
    created_at          DATETIME DEFAULT CURRENT_TIMESTAMP,
    updated_at          DATETIME DEFAULT CURRENT_TIMESTAMP,
    completed_at        DATETIME,
    -- deleted_at — 回收站标记。NULL = 不在回收站；非空 = 被移入回收站的时间。
    --
    -- 它与 status **正交**：status 是生命周期（草稿 → … → done / 归档），
    -- deleted_at 是「这条要不要出现在列表里」。分开的理由是「归档」与「删除」
    -- 是两件事 —— 归档是保留（只是收起来），删除是移进回收站（可恢复）。
    --
    -- **刻意不建索引**：这一列是通过 alterColumns 后补的（见 schema.go 的
    -- ALTER 列表），而 canonical DDL 里的 CREATE INDEX 跑在 ALTER **之前** ——
    -- 存量库上 CREATE TABLE 是 no-op（表早就存在、没有这列），于是建索引的
    -- 语句会因「列不存在」直接失败，整个服务起不来。与 requirements.
    -- cross_requirement_id 同一个坑（那边也是因此故意不索引）。
    -- 这张表几十行，全表扫足够。
    deleted_at          DATETIME
);
CREATE INDEX IF NOT EXISTS idx_xreq_status ON cross_requirements(status);

-- 参与项目映射。role 是自由文本（前端 / 后端 / 移动端 …），用于 UI 展示。
--
-- base_branch: 该参与项目的**基础分支** —— 这个仓库里的子需求从哪条分支
-- 开发。跨项目需求里每个仓库可能处在不同的发布线上（A 走 develop、B 走
-- release/2026q1），所以基础分支必须**逐项目**指定，不能全局一个值。
--
-- 空串 = 不指定：子需求沿用该项目的默认分支（projects.default_branch）。
-- 拆分时这个值会被盖到子需求的 requirements.base_branch 上（来源标记
-- 'cross_project'），子需求自己显式选过的基础分支不受影响。
CREATE TABLE IF NOT EXISTS cross_requirement_projects (
    id                   TEXT PRIMARY KEY,
    cross_requirement_id TEXT NOT NULL,
    project_id           TEXT NOT NULL,
    role                 TEXT NOT NULL DEFAULT '',
    base_branch          TEXT NOT NULL DEFAULT '',
    sort_order           INTEGER NOT NULL DEFAULT 0,
    created_at           DATETIME DEFAULT CURRENT_TIMESTAMP,
    UNIQUE(cross_requirement_id, project_id)
);
CREATE INDEX IF NOT EXISTS idx_xrp_cross ON cross_requirement_projects(cross_requirement_id);

-- 阶段（联调 / 集成测试单元）。verify_report 存 Markdown 验证结论（落库，
-- 不依赖 JobStore 内存环，后端重启后仍可回看）。
CREATE TABLE IF NOT EXISTS cross_requirement_phases (
    id                   TEXT PRIMARY KEY,
    cross_requirement_id TEXT NOT NULL,
    name                 TEXT NOT NULL,
    description          TEXT NOT NULL DEFAULT '',
    sort_order           INTEGER NOT NULL DEFAULT 0,
    status               TEXT NOT NULL DEFAULT 'pending',
    verify_job_id        TEXT NOT NULL DEFAULT '',
    verify_report        TEXT NOT NULL DEFAULT '',
    verified_at          DATETIME,
    created_at           DATETIME DEFAULT CURRENT_TIMESTAMP,
    updated_at           DATETIME DEFAULT CURRENT_TIMESTAMP
);
CREATE INDEX IF NOT EXISTS idx_xphase_cross ON cross_requirement_phases(cross_requirement_id);

-- 阶段包含哪些子需求。
CREATE TABLE IF NOT EXISTS cross_requirement_phase_items (
    id             TEXT PRIMARY KEY,
    phase_id       TEXT NOT NULL,
    requirement_id TEXT NOT NULL,
    UNIQUE(phase_id, requirement_id)
);
CREATE INDEX IF NOT EXISTS idx_xpi_phase ON cross_requirement_phase_items(phase_id);

-- 跨项目需求的**基线台账**：每个参与仓库当前锁定在哪个提交上。
--
-- 为什么单独一张表，而不是给 cross_requirement_projects 加列：那张表是
-- **替换语义**（SetProjects = DELETE + INSERT，用户在 UI 上编辑参与项目
-- 就整表重来），加进去的列会在用户改一次参与项目后被抹掉。基线台账要活
-- 过那次编辑 —— 它记录的是「这份整体方案是对着哪个提交写的」。
--
-- base_sha      锁定的提交（40 hex）。空 = 未锁定（仓库不是 git / 无 origin）。
-- worktree_path 该仓库的隔离 worktree（detached HEAD，停在 base_sha 上）。
--                删除跨项目需求时据此清理。
-- degraded      1 = 该仓库没能锁定基线，方案读的是共享检出（可能陈旧）。
--
-- 一个参与项目一行：UNIQUE(cross_requirement_id, project_id)。
CREATE TABLE IF NOT EXISTS cross_requirement_bases (
    id                   TEXT PRIMARY KEY,
    cross_requirement_id TEXT NOT NULL,
    project_id           TEXT NOT NULL,
    base_branch          TEXT NOT NULL DEFAULT '',
    base_sha             TEXT NOT NULL DEFAULT '',
    worktree_path        TEXT NOT NULL DEFAULT '',
    degraded             INTEGER NOT NULL DEFAULT 0,
    updated_at           DATETIME DEFAULT CURRENT_TIMESTAMP,
    UNIQUE(cross_requirement_id, project_id)
);
CREATE INDEX IF NOT EXISTS idx_xbase_cross ON cross_requirement_bases(cross_requirement_id);

-- Attachments owned by a cross-project requirement (xreq_*). Column-for-column
-- identical to requirement_attachments / code_review_attachments (only the
-- owner column differs) on purpose: fixupSchema's MySQL "indexed TEXT ->
-- VARCHAR" translation keys off the column shape, and AttachmentService drives
-- every owner table through the same SQL with the table/owner-column swapped at
-- construction time.
--
-- The owner id space (xreq_*) never collides with req_* / crv_*, so all three
-- attachment tables can share one on-disk root (attachmentRoot/<owner_id>/).
CREATE TABLE IF NOT EXISTS cross_requirement_attachments (
	id                   TEXT PRIMARY KEY,
	cross_requirement_id TEXT NOT NULL,
	filename             TEXT NOT NULL,
	stored_path          TEXT NOT NULL,
	mime_type            TEXT NOT NULL DEFAULT 'application/octet-stream',
	size_bytes           INTEGER NOT NULL DEFAULT 0,
	sha256               TEXT NOT NULL,
	description          TEXT NOT NULL DEFAULT '',
	manifest_text        TEXT NOT NULL DEFAULT '',
	uploaded_by          TEXT NOT NULL DEFAULT '',
	uploaded_at          DATETIME DEFAULT CURRENT_TIMESTAMP,
	FOREIGN KEY (cross_requirement_id) REFERENCES cross_requirements(id) ON DELETE CASCADE
);
CREATE UNIQUE INDEX IF NOT EXISTS idx_uniq_attach_xreq_sha
	ON cross_requirement_attachments(cross_requirement_id, sha256);
CREATE INDEX IF NOT EXISTS idx_crxreq_cross ON cross_requirement_attachments(cross_requirement_id);

-- 跨项目需求的「方案调整对话」轮次（一行一问一答）。
--
-- 与 requirement_qa_turns 同型，owner 列换成 cross_requirement_id，**没有
-- stage 列** —— 一个跨项目需求只有一条调整线程（调整的是整体方案，不存在
-- 「设计阶段 / 开发阶段」之分）。
--
-- 为什么要有这张表：整体方案是跨仓库的一次性产物，落地后常常留着「待决策
-- 事项」（接口超时取多少、幂等键用哪种策略）。用户需要跟 AI 就这些点谈拢，
-- 谈完再重跑一次方案作业把结论吃进去。这段对话必须持久化：
--   - 作业是后台跑的，答案由后端产出，用户关掉浏览器答案不能丢；
--   - 「按讨论结论重新补全方案」时，方案作业要读这段记录当输入；
--   - 几天后再回来看「这个结论当时是怎么定的」也要读得到。
--
-- session_id / source_session_id 记的是会话账：source 是首轮 fork 的那个
-- 「整体方案会话」，session 是本线程自己的会话。两者分开是为了判断
-- 「方案是不是被重跑过」——方案重跑后 source 变了，线程就重新 fork 一份，
-- 而不是继续用一份已经对不上方案的旧上下文。
CREATE TABLE IF NOT EXISTS cross_requirement_qa_turns (
    id                  TEXT PRIMARY KEY,
    cross_requirement_id TEXT NOT NULL,
    question            TEXT NOT NULL DEFAULT '',
    answer              TEXT NOT NULL DEFAULT '',
    status              TEXT NOT NULL DEFAULT 'running',
    job_id              TEXT NOT NULL DEFAULT '',
    model               TEXT NOT NULL DEFAULT '',
    session_id          TEXT NOT NULL DEFAULT '',
    source_session_id   TEXT NOT NULL DEFAULT '',
    resumed             INTEGER NOT NULL DEFAULT 0,
    -- error_kind classifies a failed turn (empty-result / stale-session /
    -- cli-crash / timeout …). Empty on success.
    error_kind          TEXT NOT NULL DEFAULT '',
    created_by          TEXT NOT NULL DEFAULT '',
    created_at          DATETIME DEFAULT CURRENT_TIMESTAMP,
    updated_at          DATETIME DEFAULT CURRENT_TIMESTAMP,
    finished_at         DATETIME,
    FOREIGN KEY (cross_requirement_id) REFERENCES cross_requirements(id) ON DELETE CASCADE
);
-- 线程视图恒为「某个跨项目需求的全部轮次，按时间正序」。
CREATE INDEX IF NOT EXISTS idx_xqa_cross ON cross_requirement_qa_turns(cross_requirement_id, created_at);

-- Per-requirement file attachments. Each row is one file uploaded against a
-- requirement — the wizard's three role-gated stages (analyst / architect /
-- developer) all share this single set, and Claude ingests each via Read
-- using the absolute path resolved from stored_path (root + basename) plus
-- the description column the user wrote when uploading.
--
-- manifest_text holds a pre-computed entry listing for archives (zip via Go
-- stdlib, tar via shell hint) computed on upload. Empty for opaque files.
-- Read tool still works on the bytes, but the precomputed manifest lets
-- Claude plan unzip -p invocations without a separate unzip -l round trip.
-- sha256 drives dedup: a re-upload of the same content reuses the same row.
CREATE TABLE IF NOT EXISTS requirement_attachments (
	id              TEXT PRIMARY KEY,
	requirement_id  TEXT NOT NULL,
	filename        TEXT NOT NULL,
	stored_path     TEXT NOT NULL,
	mime_type       TEXT NOT NULL DEFAULT 'application/octet-stream',
	size_bytes      INTEGER NOT NULL DEFAULT 0,
	sha256          TEXT NOT NULL,
	description     TEXT NOT NULL DEFAULT '',
	manifest_text   TEXT NOT NULL DEFAULT '',
	uploaded_by     TEXT NOT NULL DEFAULT '',
	uploaded_at     DATETIME DEFAULT CURRENT_TIMESTAMP,
	FOREIGN KEY (requirement_id) REFERENCES requirements(id) ON DELETE CASCADE
);
-- Re-uploading the same bytes keeps a single row. The unique pair is on
-- (requirement_id, sha256) — different requirements can hold the same
-- content independently.
CREATE UNIQUE INDEX IF NOT EXISTS idx_uniq_attach_req_sha
	ON requirement_attachments(requirement_id, sha256);
CREATE INDEX IF NOT EXISTS idx_ra_req ON requirement_attachments(requirement_id);

-- Directories the user authorized Claude to read for a requirement. Unlike
-- requirement_attachments (which copies file bytes into NovaWorkbench's own
-- store), a row here points at a directory that stays where it is on disk and
-- is granted to the claude session via the CLI's --add-dir flag. The
-- plan-mode architect stage needs this: without the grant, a read of a path
-- outside the session's working directory needs a permission decision that
-- nobody is there to make in a non-interactive run.
--
-- path holds the NORMALIZED absolute path (see service.NormalizeDirPath):
-- a leading tilde is expanded, the path is made absolute and cleaned.
-- Symlinks are not resolved. The unique pair is on (requirement_id, path)
-- so granting the same directory twice is a no-op rather than a second row.
CREATE TABLE IF NOT EXISTS requirement_dirs (
	id              TEXT PRIMARY KEY,
	requirement_id  TEXT NOT NULL,
	path            TEXT NOT NULL,
	label           TEXT NOT NULL DEFAULT '',
	added_by        TEXT NOT NULL DEFAULT '',
	added_at        DATETIME DEFAULT CURRENT_TIMESTAMP,
	FOREIGN KEY (requirement_id) REFERENCES requirements(id) ON DELETE CASCADE
);
CREATE UNIQUE INDEX IF NOT EXISTS idx_uniq_reqdir_req_path
	ON requirement_dirs(requirement_id, path);
CREATE INDEX IF NOT EXISTS idx_rd_req ON requirement_dirs(requirement_id);

CREATE TABLE IF NOT EXISTS knowledge (
	id TEXT PRIMARY KEY,
	project_id TEXT NOT NULL,
	title TEXT NOT NULL,
	content TEXT NOT NULL,
	category TEXT DEFAULT '',
	source_type TEXT DEFAULT 'user_defined',
	source_ref TEXT DEFAULT '',
	is_reviewed INTEGER DEFAULT 0,
	is_approved INTEGER DEFAULT 1,
	created_at DATETIME DEFAULT CURRENT_TIMESTAMP,
	updated_at DATETIME DEFAULT CURRENT_TIMESTAMP,
	FOREIGN KEY (project_id) REFERENCES projects(id) ON DELETE CASCADE
);

CREATE TABLE IF NOT EXISTS conversations (
	id TEXT PRIMARY KEY,
	project_id TEXT NOT NULL,
	session_id TEXT NOT NULL,
	role TEXT NOT NULL,
	content TEXT NOT NULL,
	context_snapshot TEXT DEFAULT '',
	tokens_used INTEGER DEFAULT 0,
	created_at DATETIME DEFAULT CURRENT_TIMESTAMP,
	FOREIGN KEY (project_id) REFERENCES projects(id) ON DELETE CASCADE
);

CREATE INDEX IF NOT EXISTS idx_memories_project ON memories(project_id);
CREATE INDEX IF NOT EXISTS idx_memories_type ON memories(type);
CREATE INDEX IF NOT EXISTS idx_req_project ON requirements(project_id);
CREATE INDEX IF NOT EXISTS idx_req_status ON requirements(status);
CREATE INDEX IF NOT EXISTS idx_knowledge_project ON knowledge(project_id);
CREATE INDEX IF NOT EXISTS idx_conv_project ON conversations(project_id);
CREATE INDEX IF NOT EXISTS idx_conv_session ON conversations(session_id);

CREATE TABLE IF NOT EXISTS refinement_chats (
	requirement_id TEXT PRIMARY KEY,
	messages TEXT DEFAULT '[]',
	updated_at DATETIME DEFAULT CURRENT_TIMESTAMP,
	FOREIGN KEY (requirement_id) REFERENCES requirements(id) ON DELETE CASCADE
);

CREATE TABLE IF NOT EXISTS coding_chats (
	requirement_id TEXT PRIMARY KEY,
	messages TEXT DEFAULT '[]',
	updated_at DATETIME DEFAULT CURRENT_TIMESTAMP,
	FOREIGN KEY (requirement_id) REFERENCES requirements(id) ON DELETE CASCADE
);

-- 阶段答疑对话 (Stage Q&A Chat) — 针对「方案设计会话」/「开发会话」的独立答疑线程。
--
-- 一行一问一答(turn 表)而不是整段转录表,原因有二:
--   1. 答疑由后端 job 化执行(goroutine 后台跑),答案必须由后端落库 —— 用户发问后
--      关掉浏览器,答案不能丢。refinement_chats / coding_chats 那种「前端 PUT 整段
--      转录」的形态与此冲突。
--   2. status / job_id(刷新重连句柄) / resumed(降级按轮发生)天然是 per-turn 字段。
--
-- 会话元数据记在每一轮行上,不另设线程表:
--   session_id        —— 本轮实际运行的 QA 会话 id(首问 fork 时预铸)
--   source_session_id —— fork 时的源会话快照(requirements.design_session_id /
--                       coding_session_id)。源会话重跑后 id 失配即被检出 → 自动
--                       重新 fork,旧问答保留展示。
--   resumed           —— 1=续接了 QA 会话上下文 / 0=降级为全新会话(源会话失效)。
--
-- 关键不变式:本表 session_id 是答疑流程唯一写入的会话列 —— requirements 的
-- design_session_id / coding_session_id 全程只读,答疑零污染。
CREATE TABLE IF NOT EXISTS requirement_qa_turns (
	id                TEXT PRIMARY KEY,
	requirement_id    TEXT NOT NULL,
	stage             TEXT NOT NULL DEFAULT 'design',
	question          TEXT NOT NULL DEFAULT '',
	answer            TEXT NOT NULL DEFAULT '',
	status            TEXT NOT NULL DEFAULT 'running',
	job_id            TEXT NOT NULL DEFAULT '',
	model             TEXT NOT NULL DEFAULT '',
	session_id        TEXT NOT NULL DEFAULT '',
	source_session_id TEXT NOT NULL DEFAULT '',
	resumed           INTEGER NOT NULL DEFAULT 0,
	-- error_kind classifies a failed turn (empty-result /
	-- empty-result-after-fallback / stale-session / fork-guard / cli-crash /
	-- timeout). Empty on success. Added by alterColumns below for legacy
	-- databases.
	error_kind        TEXT NOT NULL DEFAULT '',
	created_by        TEXT NOT NULL DEFAULT '',
	created_at        DATETIME DEFAULT CURRENT_TIMESTAMP,
	updated_at        DATETIME DEFAULT CURRENT_TIMESTAMP,
	finished_at       DATETIME,
	FOREIGN KEY (requirement_id) REFERENCES requirements(id) ON DELETE CASCADE
);
-- 线程视图恒为「某个需求的某个阶段的全部轮次,按时间正序」。
CREATE INDEX IF NOT EXISTS idx_qa_req_stage ON requirement_qa_turns(requirement_id, stage, created_at);

CREATE TABLE IF NOT EXISTS project_run_configs (
	id           TEXT PRIMARY KEY,
	project_id   TEXT NOT NULL,
	name         TEXT NOT NULL DEFAULT 'default',
	work_dir     TEXT NOT NULL DEFAULT '',
	compose_file TEXT NOT NULL DEFAULT 'docker-compose.yml',
	extra_args   TEXT NOT NULL DEFAULT '[]',
	env_overrides TEXT NOT NULL DEFAULT '{}',
	is_default   INTEGER NOT NULL DEFAULT 1,
	created_at   DATETIME DEFAULT CURRENT_TIMESTAMP,
	FOREIGN KEY (project_id) REFERENCES projects(id) ON DELETE CASCADE
);
CREATE INDEX IF NOT EXISTS idx_run_cfg_project ON project_run_configs(project_id);

CREATE TABLE IF NOT EXISTS platform_tokens (
	id         TEXT PRIMARY KEY,
	name       TEXT NOT NULL,
	platform   TEXT NOT NULL,
	base_url   TEXT NOT NULL DEFAULT '',
	token      TEXT NOT NULL,
	created_at DATETIME NOT NULL DEFAULT CURRENT_TIMESTAMP,
	updated_at DATETIME NOT NULL DEFAULT CURRENT_TIMESTAMP
);

CREATE TABLE IF NOT EXISTS roles (
	id            TEXT PRIMARY KEY,
	key           TEXT NOT NULL UNIQUE,
	name          TEXT NOT NULL,
	description   TEXT DEFAULT '',
	system_prompt TEXT NOT NULL DEFAULT '',
	model         TEXT NOT NULL DEFAULT '',
	sort_order    INTEGER NOT NULL DEFAULT 0,
	enabled       INTEGER NOT NULL DEFAULT 1,
	created_at    DATETIME DEFAULT CURRENT_TIMESTAMP,
	updated_at    DATETIME DEFAULT CURRENT_TIMESTAMP
);

CREATE TABLE IF NOT EXISTS settings (
	key        TEXT PRIMARY KEY,
	value      TEXT NOT NULL DEFAULT '',
	updated_at DATETIME DEFAULT CURRENT_TIMESTAMP
);

-- Running backend instances. Each nova server process registers one row and
-- refreshes heartbeat_at every 15s. The row is deleted on graceful exit.
--
-- Why it exists: two backends pointed at the same database each run their
-- OWN scheduler tick and their OWN in-memory JobStore, so the same
-- orchestration batch got dispatched twice (two claude processes for one
-- sub-task) and a Stop request could not reach the process owned by the
-- other instance. The scheduler consults this table before dispatching and
-- only the instance holding the "exclusive" lease dispatches.
--
-- A row whose heartbeat is older than 60s is considered dead (the process
-- was SIGKILLed and never got to clean up) and is ignored.
CREATE TABLE IF NOT EXISTS backend_instances (
	id           TEXT PRIMARY KEY,
	pid          INTEGER NOT NULL DEFAULT 0,
	host         TEXT    NOT NULL DEFAULT '',
	started_at   DATETIME,
	heartbeat_at DATETIME
);

CREATE TABLE IF NOT EXISTS claude_configs (
	id            TEXT PRIMARY KEY,
	name          TEXT NOT NULL DEFAULT '',
	base_url      TEXT NOT NULL DEFAULT '',
	auth_token    TEXT NOT NULL DEFAULT '',
	models        TEXT NOT NULL DEFAULT '[]',
	default_model TEXT NOT NULL DEFAULT '',
	is_active     INTEGER NOT NULL DEFAULT 0,
	created_at    DATETIME DEFAULT CURRENT_TIMESTAMP,
	updated_at    DATETIME DEFAULT CURRENT_TIMESTAMP
);

CREATE TABLE IF NOT EXISTS weekly_reports (
	id           TEXT PRIMARY KEY,
	project_id   TEXT NOT NULL,
	period_start TEXT NOT NULL,
	period_end   TEXT NOT NULL,
	rule         TEXT NOT NULL DEFAULT '',
	content      TEXT NOT NULL DEFAULT '',
	status       TEXT NOT NULL DEFAULT 'done',
	created_at   DATETIME DEFAULT CURRENT_TIMESTAMP,
	FOREIGN KEY (project_id) REFERENCES projects(id) ON DELETE CASCADE
);
CREATE INDEX IF NOT EXISTS idx_weekly_reports_project ON weekly_reports(project_id);

CREATE TABLE IF NOT EXISTS job_logs (
	job_id          TEXT PRIMARY KEY,
	requirement_id  TEXT NOT NULL DEFAULT '',
	status          TEXT NOT NULL DEFAULT '',
	exit_code       INTEGER NOT NULL DEFAULT 0,
	started_at      TEXT NOT NULL DEFAULT '',
	finished_at    TEXT NOT NULL DEFAULT '',
	log             TEXT NOT NULL DEFAULT '[]'
);
CREATE INDEX IF NOT EXISTS idx_job_logs_req ON job_logs(requirement_id);

CREATE TABLE IF NOT EXISTS token_usage (
	id                      TEXT PRIMARY KEY,
	requirement_id          TEXT,
	project_id              TEXT NOT NULL,
	job_id                  TEXT NOT NULL DEFAULT '',
	step                    TEXT NOT NULL,
	model                   TEXT NOT NULL DEFAULT '',
	input_tokens            INTEGER NOT NULL DEFAULT 0,
	output_tokens           INTEGER NOT NULL DEFAULT 0,
	cache_creation_tokens   INTEGER NOT NULL DEFAULT 0,
	cache_read_tokens       INTEGER NOT NULL DEFAULT 0,
	meta                    TEXT NOT NULL DEFAULT '',
	created_at              DATETIME DEFAULT CURRENT_TIMESTAMP
);
CREATE INDEX IF NOT EXISTS idx_usage_req    ON token_usage(requirement_id);
CREATE INDEX IF NOT EXISTS idx_usage_proj   ON token_usage(project_id);
CREATE INDEX IF NOT EXISTS idx_usage_created ON token_usage(created_at);

-- User-Role-Permission (RBAC) tables. NOTE: the existing roles table above
-- stores AI personas (analyst/architect/developer/reviewer) -- it is a DIFFERENT
-- concept from the RBAC role definitions here, which live in acl_roles to
-- avoid table-name / UI confusion.

CREATE TABLE IF NOT EXISTS users (
	id             TEXT PRIMARY KEY,
	username       TEXT NOT NULL UNIQUE,
	display_name   TEXT NOT NULL DEFAULT '',
	password_hash  TEXT NOT NULL DEFAULT '',
	status         TEXT NOT NULL DEFAULT 'active',
	is_admin       INTEGER NOT NULL DEFAULT 0,
	-- locale: the user's preferred UI language (BCP-47, e.g. "zh-CN" /
	-- "en-US"). Empty = no explicit preference — the frontend falls back to
	-- the browser-level choice (localStorage nova_lang / navigator.language).
	-- Written by PUT /api/auth/locale, must match the i18n whitelist.
	locale         TEXT NOT NULL DEFAULT '',
	last_login_at  DATETIME,
	created_at     DATETIME DEFAULT CURRENT_TIMESTAMP,
	updated_at     DATETIME DEFAULT CURRENT_TIMESTAMP
);
CREATE INDEX IF NOT EXISTS idx_users_username ON users(username);

CREATE TABLE IF NOT EXISTS acl_roles (
	id          TEXT PRIMARY KEY,
	key         TEXT NOT NULL UNIQUE,
	name        TEXT NOT NULL,
	description TEXT DEFAULT '',
	is_builtin  INTEGER NOT NULL DEFAULT 0,
	sort_order  INTEGER NOT NULL DEFAULT 0,
	enabled     INTEGER NOT NULL DEFAULT 1,
	created_at  DATETIME DEFAULT CURRENT_TIMESTAMP,
	updated_at  DATETIME DEFAULT CURRENT_TIMESTAMP
);

CREATE TABLE IF NOT EXISTS permissions (
	id          TEXT PRIMARY KEY,
	key         TEXT NOT NULL UNIQUE,
	name        TEXT NOT NULL,
	module      TEXT NOT NULL DEFAULT '',
	description TEXT DEFAULT '',
	sort_order  INTEGER NOT NULL DEFAULT 0,
	created_at  DATETIME DEFAULT CURRENT_TIMESTAMP
);

CREATE TABLE IF NOT EXISTS acl_role_permissions (
	role_id       TEXT NOT NULL,
	permission_id TEXT NOT NULL,
	PRIMARY KEY (role_id, permission_id),
	FOREIGN KEY (role_id) REFERENCES acl_roles(id) ON DELETE CASCADE,
	FOREIGN KEY (permission_id) REFERENCES permissions(id) ON DELETE CASCADE
);

CREATE TABLE IF NOT EXISTS acl_user_roles (
	user_id    TEXT NOT NULL,
	role_id    TEXT NOT NULL,
	PRIMARY KEY (user_id, role_id),
	FOREIGN KEY (user_id) REFERENCES users(id) ON DELETE CASCADE,
	FOREIGN KEY (role_id) REFERENCES acl_roles(id) ON DELETE CASCADE
);

CREATE TABLE IF NOT EXISTS user_projects (
	user_id    TEXT NOT NULL,
	project_id TEXT NOT NULL,
	assigned_at DATETIME DEFAULT CURRENT_TIMESTAMP,
	PRIMARY KEY (user_id, project_id),
	FOREIGN KEY (user_id) REFERENCES users(id) ON DELETE CASCADE,
	FOREIGN KEY (project_id) REFERENCES projects(id) ON DELETE CASCADE
);
CREATE INDEX IF NOT EXISTS idx_user_projects_user ON user_projects(user_id);

-- Per-user project stars driving the "⭐ 星标项目" pinned block on /projects.
-- Shape mirrors user_projects on purpose so the MySQL "indexed TEXT -> VARCHAR"
-- fixup needs no special case.
--
-- user_id intentionally carries NO foreign key: the NOVA_AUTH_DISABLED bypass
-- (middleware/auth.go) injects a synthetic principal with user_id="admin" that
-- has no row in users. SQLite never enables PRAGMA foreign_keys so it wouldn't
-- notice, but MySQL / PostgreSQL would reject the insert outright.
CREATE TABLE IF NOT EXISTS project_stars (
	user_id    TEXT NOT NULL,
	project_id TEXT NOT NULL,
	starred_at DATETIME DEFAULT CURRENT_TIMESTAMP,
	PRIMARY KEY (user_id, project_id),
	FOREIGN KEY (project_id) REFERENCES projects(id) ON DELETE CASCADE
);
CREATE INDEX IF NOT EXISTS idx_project_stars_user ON project_stars(user_id);

CREATE TABLE IF NOT EXISTS sessions (
	token       TEXT PRIMARY KEY,
	user_id     TEXT NOT NULL,
	expires_at  DATETIME NOT NULL,
	created_at  DATETIME DEFAULT CURRENT_TIMESTAMP,
	FOREIGN KEY (user_id) REFERENCES users(id) ON DELETE CASCADE
);
CREATE INDEX IF NOT EXISTS idx_sessions_user ON sessions(user_id);

CREATE TABLE IF NOT EXISTS skills (
	id          TEXT PRIMARY KEY,
	name        TEXT NOT NULL,
	slug        TEXT NOT NULL UNIQUE,
	content     TEXT NOT NULL,
	description TEXT NOT NULL DEFAULT '',
	enabled     INTEGER NOT NULL DEFAULT 1,
	source_url  TEXT NOT NULL DEFAULT '',
	created_at  DATETIME NOT NULL DEFAULT CURRENT_TIMESTAMP,
	updated_at  DATETIME NOT NULL DEFAULT CURRENT_TIMESTAMP
);

-- Agent servers: remote Linux/macOS execution targets. The credential
-- (auth_value) is stored as an AES-256-GCM ciphertext (base64, nonce embedded)
-- by internal/secret and never returned in API responses. status is updated
-- by the Check goroutine and check_result holds the last human-readable summary.
-- Schema added 2026-09 by Agent-Server feature.
CREATE TABLE IF NOT EXISTS agent_servers (
	id              TEXT PRIMARY KEY,
	name            TEXT NOT NULL,
	host            TEXT NOT NULL,
	port            INTEGER NOT NULL DEFAULT 22,
	username        TEXT NOT NULL DEFAULT 'root',
	auth_type       TEXT NOT NULL DEFAULT 'key',
	auth_value      TEXT NOT NULL DEFAULT '',
	auth_value_algo TEXT NOT NULL DEFAULT 'aes-gcm',
	status          TEXT NOT NULL DEFAULT 'unknown',
	last_check_at   DATETIME,
	check_result    TEXT NOT NULL DEFAULT '',
	-- per-server remote scratch-clone / worktree root ('' = global default)
	worktree_root   TEXT NOT NULL DEFAULT '',
	-- install_job_id is added by alterColumns below (legacy column).
	-- worker_version is added by alterColumns below (legacy column).
	claude_bin      TEXT NOT NULL DEFAULT '',
	node_bin      TEXT NOT NULL DEFAULT '',
	extra_paths     TEXT NOT NULL DEFAULT '',
	system_info     TEXT NOT NULL DEFAULT '',
	system_info_collected_at DATETIME,
	created_at      DATETIME NOT NULL DEFAULT CURRENT_TIMESTAMP,
	updated_at      DATETIME NOT NULL DEFAULT CURRENT_TIMESTAMP
);
CREATE INDEX IF NOT EXISTS idx_agent_servers_status ON agent_servers(status);

-- Sub-task: a manually-triggered child agent under a requirement's developing
-- stage. Each sub-task forks the requirement's coding_session_id (or
-- design_session_id as fallback) so every child agent shares the main agent's
-- context — project files, design docs, prior conversation — but runs in its
-- own claude process with its own session id. Artifact holds the final
-- Markdown report the child agent produced, persisted on completion so the
-- history survives JobStore ring-buffer eviction and server restarts.
-- Lifecycle: pending → running → done | error. Status mirrors JobStore job
-- status so the UI can show the same spinner / error chip pattern.
CREATE TABLE IF NOT EXISTS sub_tasks (
	id                 TEXT PRIMARY KEY,
	requirement_id     TEXT NOT NULL,
	parent_subtask_id  TEXT NOT NULL DEFAULT '',
	title              TEXT NOT NULL DEFAULT '',
	prompt             TEXT NOT NULL DEFAULT '',
	status             TEXT NOT NULL DEFAULT 'pending',
	session_id         TEXT NOT NULL DEFAULT '',
	source_session_id  TEXT NOT NULL DEFAULT '',
	job_id             TEXT NOT NULL DEFAULT '',
	artifact           TEXT NOT NULL DEFAULT '',
	model              TEXT NOT NULL DEFAULT '',
	claude_config_id   TEXT NOT NULL DEFAULT '',
	input_tokens       INTEGER NOT NULL DEFAULT 0,
	output_tokens      INTEGER NOT NULL DEFAULT 0,
	cache_creation_tokens INTEGER NOT NULL DEFAULT 0,
	cache_read_tokens  INTEGER NOT NULL DEFAULT 0,
	cost_cents         INTEGER NOT NULL DEFAULT 0,
	duration_seconds   INTEGER NOT NULL DEFAULT 0,
	created_at         DATETIME DEFAULT CURRENT_TIMESTAMP,
	updated_at         DATETIME DEFAULT CURRENT_TIMESTAMP,
	completed_at       DATETIME,
	FOREIGN KEY (requirement_id) REFERENCES requirements(id) ON DELETE CASCADE
);
CREATE INDEX IF NOT EXISTS idx_sub_tasks_req ON sub_tasks(requirement_id);
-- Jobs 看板按 job_id 反查子任务标题（Job.RequirementID 语义重载，子任务是
-- 数量最多的一类 job）。放在 canonical 块里而不是 alterColumns：MySQL 下
-- alterColumns 追加的列仍是 TEXT，建索引会报 "BLOB/TEXT column used in key
-- specification" 直接让 migrate() 失败；canonical 块里 job_id 会被
-- mysqlIndexedCol 改写成 VARCHAR(64)。
CREATE INDEX IF NOT EXISTS idx_sub_tasks_job ON sub_tasks(job_id);

-- Model reasoning captured while a manual sub-task ran. Kept in its own table
-- (not a sub_tasks column) so List / SSE payloads never carry tens of KB of
-- thinking text. The report card fetches it lazily on expand. No FK: SQLite
-- never enables foreign_keys, so SubTaskService.DeleteByIDs cleans it up.
CREATE TABLE IF NOT EXISTS sub_task_thinking (
	sub_task_id TEXT PRIMARY KEY,
	content     TEXT NOT NULL DEFAULT '',
	updated_at  DATETIME DEFAULT CURRENT_TIMESTAMP
);

-- The implementation plan produced by a plan-mode sub-task. Kept in its own
-- table (not a sub_tasks column) for the same reason as sub_task_thinking:
-- a plan can reach tens of KB, and putting it on sub_tasks would bloat the
-- List / SSE payloads. The card fetches it lazily on expand. No FK: SQLite
-- never enables foreign_keys, so SubTaskService.DeleteByIDs cleans it up.
--
-- The row survives the plan → auto conversion on purpose: the implementation
-- phase injects this text into the prompt as the spec it must follow.
CREATE TABLE IF NOT EXISTS sub_task_plans (
	sub_task_id TEXT PRIMARY KEY,
	content     TEXT NOT NULL DEFAULT '',
	created_at  DATETIME DEFAULT CURRENT_TIMESTAMP,
	updated_at  DATETIME DEFAULT CURRENT_TIMESTAMP
);

-- Orchestration batch: a coordinator row for one auto-orchestrated dispatch
-- run. tryAutoOrchestrate INSERTs N sub_tasks + 1 orchestration_batches in a
-- single Tx, then OrchestrationQueue's tick loop walks the batch by batch_seq
-- and atomically claims each child via ClaimNextPending. When every child
-- reaches a terminal status the batch flips dispatching -> summarizing and
-- the summary round (also driven by the tick) forks the orchestrator session
-- to produce requirements.coding_plan.
--
-- summary_heartbeat_at is the 5s tick the RunOrchestratorSummary goroutine
-- writes while the summary round is in flight. A stale heartbeat (>5min) is
-- the recovery signal that re-arms summary_status='pending' on the next tick.
-- batch_id + batch_seq on sub_tasks keep each child's batch membership and
-- ordering — empty batch_id means a manual sub_task (legacy path).
CREATE TABLE IF NOT EXISTS orchestration_batches (
	id                      TEXT PRIMARY KEY,
	requirement_id          TEXT NOT NULL,
	orchestrator_session_id TEXT NOT NULL DEFAULT '',
	model                   TEXT NOT NULL DEFAULT '',
	work_dir                TEXT NOT NULL DEFAULT '',
	claude_config_id        TEXT NOT NULL DEFAULT '',
	total_children          INTEGER NOT NULL DEFAULT 0,
	status                  TEXT NOT NULL DEFAULT 'dispatching',
	summary_status          TEXT NOT NULL DEFAULT 'pending',
	summary_job_id          TEXT NOT NULL DEFAULT '',
	summary_heartbeat_at    DATETIME,
	meta                    TEXT NOT NULL DEFAULT '',
	created_at              DATETIME DEFAULT CURRENT_TIMESTAMP,
	updated_at              DATETIME DEFAULT CURRENT_TIMESTAMP,
	auto_pushed_at          DATETIME,
	completed_at            DATETIME,
	FOREIGN KEY (requirement_id) REFERENCES requirements(id) ON DELETE CASCADE
);
CREATE INDEX IF NOT EXISTS idx_orch_batches_req    ON orchestration_batches(requirement_id);
CREATE INDEX IF NOT EXISTS idx_orch_batches_active ON orchestration_batches(status, updated_at);

-- Scheduled one-shot task: fires architect-design or start-coding at a future
-- time with a pre-selected model. Lifecycle (no retry):
--   pending → running → succeeded | failed
--   pending → canceled                (user cancel)
--   running → failed                  (boot recovery)
CREATE TABLE IF NOT EXISTS scheduled_tasks (
	id                    TEXT PRIMARY KEY,
	task_type             TEXT NOT NULL DEFAULT 'design',   -- 'design' | 'coding' | 'design_and_coding' | 'wiki'（无 CHECK 约束，取值白名单在 service.ScheduledTaskService.Create）
	requirement_id        TEXT NOT NULL,
	project_id            TEXT NOT NULL DEFAULT '',
	requirement_title     TEXT NOT NULL DEFAULT '',
	run_at                DATETIME NOT NULL,
	model                 TEXT NOT NULL DEFAULT '',         -- design 模型 / design_and_coding 设计阶段模型；'' = 角色默认
	read_knowledge        INTEGER NOT NULL DEFAULT 0,
	branch_name           TEXT NOT NULL DEFAULT '',         -- coding / design_and_coding
	base_branch           TEXT NOT NULL DEFAULT '',         -- coding / design_and_coding
	agent_server_id       TEXT NOT NULL DEFAULT '',         -- design / coding / design_and_coding 设计阶段执行环境
	split_tasks           INTEGER NOT NULL DEFAULT 0,       -- coding / design_and_coding 开发方式
	coding_model          TEXT NOT NULL DEFAULT '',         -- design_and_coding 开发阶段模型；'' = 角色默认
	coding_agent_server_id TEXT NOT NULL DEFAULT '',        -- design_and_coding 开发阶段执行环境 ('' = 本地)
	status                TEXT NOT NULL DEFAULT 'pending',
	job_id                TEXT NOT NULL DEFAULT '',         -- 关联 JobStore / job_logs
	error_message         TEXT NOT NULL DEFAULT '',
	created_by            TEXT NOT NULL DEFAULT '',         -- username
	created_at            DATETIME DEFAULT CURRENT_TIMESTAMP,
	updated_at            DATETIME DEFAULT CURRENT_TIMESTAMP,
	executed_at           DATETIME,                         -- 认领时间；pending 时 NULL
	recurrence            TEXT NOT NULL DEFAULT 'once',     -- 'once' | 'daily' | 'weekly'
	recur_time            TEXT NOT NULL DEFAULT '',         -- "HH:MM" 本地时刻 (daily/weekly)
	recur_days            TEXT NOT NULL DEFAULT '',         -- 周几 CSV, 0-6, 0=周日 (weekly)
	recur_tz              TEXT NOT NULL DEFAULT '',         -- IANA 时区名，把时刻投影成 UTC
	active                INTEGER NOT NULL DEFAULT 1,       -- 启用/暂停闸门 (Due 仅取 active=1)
	last_run_at           DATETIME,                         -- 上次触发时刻 (UTC, nullable)
	last_status           TEXT NOT NULL DEFAULT '',         -- 上次结果 succeeded/failed
	last_error            TEXT NOT NULL DEFAULT '',         -- 上次错误
	last_job_id           TEXT NOT NULL DEFAULT '',         -- 上次 JobStore job
	run_count             INTEGER NOT NULL DEFAULT 0,       -- 已执行次数
	FOREIGN KEY (requirement_id) REFERENCES requirements(id) ON DELETE CASCADE
);
CREATE INDEX IF NOT EXISTS idx_sched_status  ON scheduled_tasks(status);
CREATE INDEX IF NOT EXISTS idx_sched_req     ON scheduled_tasks(requirement_id);
CREATE INDEX IF NOT EXISTS idx_sched_run_at  ON scheduled_tasks(run_at);
-- NOTE: idx_sched_task_type intentionally omitted — task_type 不在
-- mysqlIndexedCol 白名单，MySQL 下索引 TEXT 会失败。List 端 Go 侧过滤即可。

-- Issue monitors: one row per project that opts in to GitHub Issue auto-import.
-- The ticker (scheduler/issue_monitor_queue.go) walks active rows on a fixed
-- interval and, for each matching open Issue, INSERTs a brand-new
-- requirements row (kind='issue') with the source_* columns populated.
-- De-duplication of the (project, source) tuple is enforced at the application
-- layer (per-monitor mutex + SELECT-then-INSERT in RunOne) — a plain lookup
-- index below serves the dedup query and stays portable across SQLite / MySQL
-- / Postgres without needing partial-unique-index gymnastics. The lifecycle
-- columns mirror scheduled_tasks so an operator can quickly inspect recent
-- activity via last_run_at / last_status / last_error.
CREATE TABLE IF NOT EXISTS issue_monitors (
	id                TEXT PRIMARY KEY,
	project_id        TEXT NOT NULL,
	-- label: the GitHub Label string the ticker polls with. Empty = disabled.
	label             TEXT NOT NULL DEFAULT '',

	-- ── 执行方式 / 开发流程 (v0.5.x) ─────────────────────────────────────
	-- launch_mode: create_only | immediate | scheduled. The immediate/scheduled
	-- literals are deliberately identical to LaunchSpec.Mode's wire values so
	-- the poller copies the field straight into a LaunchSpec and hands it to
	-- the same handler.dispatchLaunch path requirement creation uses.
	launch_mode       TEXT NOT NULL DEFAULT 'create_only',
	-- skip_design: 开发流程. 1 = 直接开发 (coding only), 0 = 方案开发
	-- (design+coding). Copied onto the new requirement's skip_design so
	-- resolveLaunchTaskType picks coding vs design_and_coding.
	skip_design       INTEGER NOT NULL DEFAULT 0,
	-- Per-stage dispatch config. Each *claude_config_id binds a claude_configs
	-- row ('' = global default config) and each *agent_server_id names the
	-- agent_servers row to run on ('' = local). Mirrors scheduled_tasks'
	-- stage split so dispatchScheduled can store them verbatim.
	design_model             TEXT NOT NULL DEFAULT '',
	design_claude_config_id  TEXT NOT NULL DEFAULT '',
	design_agent_server_id   TEXT NOT NULL DEFAULT '',
	coding_model             TEXT NOT NULL DEFAULT '',
	coding_claude_config_id  TEXT NOT NULL DEFAULT '',
	coding_agent_server_id   TEXT NOT NULL DEFAULT '',
	-- 时间窗 (only meaningful when launch_mode='scheduled'). These define WHEN
	-- a newly imported Issue should be developed — NOT a recurrence handed to
	-- scheduled_tasks. buildLaunchSpec resolves them via service.NextRunAt into
	-- a concrete run_at on a recurrence='once' row, so each Issue is developed
	-- exactly once. Passing 'daily' through as a recurrence would re-arm and
	-- re-run design+coding on the same requirement every day (see
	-- model/scheduled_task.go's re-arm contract).
	recurrence        TEXT NOT NULL DEFAULT 'daily',
	recur_time        TEXT NOT NULL DEFAULT '09:00',
	recur_days        TEXT NOT NULL DEFAULT '',
	recur_tz          TEXT NOT NULL DEFAULT '',

	-- ── legacy, superseded by launch_mode / per-stage columns above ──────
	-- Kept in place (never DROPped) because alterColumns is add-only: the
	-- migration relies on isIgnorableDDLError swallowing "duplicate column",
	-- and a DROP COLUMN is not idempotent. Go code no longer references these.
	model             TEXT NOT NULL DEFAULT '',
	claude_config_id  TEXT NOT NULL DEFAULT '',
	exec_env          TEXT NOT NULL DEFAULT 'local',
	agent_server_id   TEXT NOT NULL DEFAULT '',
	flow              TEXT NOT NULL DEFAULT 'create_and_develop',

	-- auto_push: 开发完成后自动 commit/push/PR (replaces the old
	-- flow='create_and_push' variant). For issue-monitor rows we default 0 so
	-- the branch lives in the worktree before someone clicks the manual
	-- "推送 → PR" action. 0 does not mean "no PR ever", only "don't
	-- auto-dispatch yet".
	auto_push         INTEGER NOT NULL DEFAULT 0,
	-- comment_on_pr: when 1 and this monitor's requirement reaches PR-create
	-- success, the auto-push hook calls platform.PostIssueComment on the
	-- originating Issue. Never closes or labels the Issue (decision locked
	-- at design time) — only a single comment is dispatched.
	comment_on_pr     INTEGER NOT NULL DEFAULT 0,
	-- comment_posted: one-shot guard the comment-back hook flips to 1 after
	-- the first successful PostIssueComment, so a re-push (manual or retry)
	-- never posts the same comment twice.
	comment_posted    INTEGER NOT NULL DEFAULT 0,
	-- interval_minutes: per-monitor minimum delay between two RunOne calls.
	-- Clamped to >=1 minute at write time (and ALSO checked against the env
	-- floor NOVA_ISSUE_MONITOR_INTERVAL — a 30s env forces a 1-minute minimum
	-- regardless of what the user typed in the UI).
	interval_minutes  INTEGER NOT NULL DEFAULT 5,
	-- max_concurrent_launches: per-monitor parallel-launch cap. Mirrors
	-- subtask.concurrency in spirit: at most N requirements imported by this
	-- monitor may be in the wizard pipeline (analyzing/designing/designed/
	-- developing) at once. The rest sit in issue_monitor_pending_launches
	-- until a slot frees up. Default 1 keeps the "import one, develop one"
	-- mental model. The user-visible knob in the form unlocks 2/3 when
	-- they actually want concurrency.
	max_concurrent_launches INTEGER NOT NULL DEFAULT 1,
	-- active: master pause toggle. The ticker only walks active=1 rows and
	-- the toggle flips to 0 instantly on PUT, taking effect on the next tick.
	active            INTEGER NOT NULL DEFAULT 1,
	last_run_at       DATETIME,
	last_status       TEXT NOT NULL DEFAULT '',     -- 'ok' | 'partial' | 'failed'
	last_error        TEXT NOT NULL DEFAULT '',
	run_count         INTEGER NOT NULL DEFAULT 0,
	created_at        DATETIME DEFAULT CURRENT_TIMESTAMP,
	updated_at        DATETIME DEFAULT CURRENT_TIMESTAMP,
	FOREIGN KEY (project_id) REFERENCES projects(id) ON DELETE CASCADE
);
-- Indexes: lookup-active-rows is the tick's hot path. Non-unique on purpose
-- (the application-layer SELECT-then-INSERT in service.RunOne is the dedup
-- gate). Per-monitor mutex prevents same-monitor races. The per-row UNIQUE
-- constraint would have required dialect-specific partial-unique gymnastics.
CREATE INDEX IF NOT EXISTS idx_issue_monitors_active  ON issue_monitors(active, last_run_at);
CREATE INDEX IF NOT EXISTS idx_issue_monitors_project ON issue_monitors(project_id);

-- Pending-launch queue. Decouples "import Issue + write requirement" from
-- "start design/coding": RunOne just inserts rows here when it imports K
-- issues at once, and the new scheduler.IssueMonitorLaunchQueue drains them
-- under the per-monitor max_concurrent_launches cap. Without this table,
-- importing 10 issues at once would spawn 10 claude subprocesses back-to-back
-- and exhaust the project limiter / token budget.
--
-- Lifecycle:
--   RunOne INSERTs a row when spec != nil (mode != create_only).
--   LaunchQueue tick SELECTs due rows ORDER BY run_at, dispatches each via
--     the wizard dispatch path, and DELETEs the row on dispatch attempt
--     (success AND failure — failures bump attempts + push run_at forward).
--   The cap is enforced on the dispatch side, not here, so a stuck monitor
--     doesn't deadlock the table.
--
-- run_at semantics:
--   - immediate: now() at RunOne time (so the next tick picks it up
--     immediately, subject to the per-monitor cap).
--   - scheduled: NextRunAt(monitor.recur_*) computed by RunOne. Identical
--     to the value that would have been handed to dispatchScheduled.
--   - on dispatch failure: bumped by min(2^attempts, 30) minutes, capped at
--     5 attempts. After that last_error holds the failure description and
--     the queue stops retrying.
--
-- Unique on requirement_id: a single imported requirement must not appear
-- twice. The pair (monitor_id, requirement_id) is logically redundant but
-- the per-row UNIQUE is cheaper than a composite and the FK already pins
-- project_id through the monitor row.
CREATE TABLE IF NOT EXISTS issue_monitor_pending_launches (
	id              TEXT PRIMARY KEY,
	monitor_id      TEXT NOT NULL,
	requirement_id  TEXT NOT NULL UNIQUE,
	mode            TEXT NOT NULL,             -- "immediate" | "scheduled"
	run_at          DATETIME NOT NULL,
	attempts        INTEGER NOT NULL DEFAULT 0,
	last_error      TEXT NOT NULL DEFAULT '',
	created_at      DATETIME DEFAULT CURRENT_TIMESTAMP,
	updated_at      DATETIME DEFAULT CURRENT_TIMESTAMP,
	FOREIGN KEY (monitor_id) REFERENCES issue_monitors(id) ON DELETE CASCADE
);
-- Hot path: tick scans WHERE monitor_id = ? AND run_at <= now() ORDER BY run_at
-- LIMIT free. (monitor_id, run_at) is the natural covering index.
CREATE INDEX IF NOT EXISTS idx_impl_monitor_due
	ON issue_monitor_pending_launches(monitor_id, run_at);

-- ── IM Channels (Slack / 飞书, extensible to other IMs) ────────────────────
-- im_channels: one configured IM connection (a Slack bot token or a Feishu
-- self-built app). auth_value holds the AES-256-GCM ciphertext produced by
-- internal/secret — the API never returns it, only auth_value_set.
CREATE TABLE IF NOT EXISTS im_channels (
	id           TEXT PRIMARY KEY,
	kind         TEXT NOT NULL DEFAULT 'slack',   -- slack | feishu
	name         TEXT NOT NULL DEFAULT '',
	app_id       TEXT NOT NULL DEFAULT '',        -- 飞书 App ID (plaintext)
	base_url     TEXT NOT NULL DEFAULT '',        -- '' = official endpoint
	auth_value   TEXT NOT NULL DEFAULT '',        -- AES-256-GCM ciphertext
	bot_user_id  TEXT NOT NULL DEFAULT '',        -- written by Verify
	bot_name     TEXT NOT NULL DEFAULT '',
	status       TEXT NOT NULL DEFAULT 'unknown', -- unknown | ready | error
	active       INTEGER NOT NULL DEFAULT 1,
	created_at   DATETIME DEFAULT CURRENT_TIMESTAMP,
	updated_at   DATETIME DEFAULT CURRENT_TIMESTAMP
);
CREATE INDEX IF NOT EXISTS idx_im_channels_active ON im_channels(active);

-- im_bindings: one chat of a channel bound to one project, plus the execution
-- policy. The policy columns mirror issue_monitors (same names, same meaning)
-- so a binding maps straight onto a model.LaunchSpec.
CREATE TABLE IF NOT EXISTS im_bindings (
	id                 TEXT PRIMARY KEY,
	channel_id         TEXT NOT NULL,
	project_id         TEXT NOT NULL,
	chat_id            TEXT NOT NULL,
	chat_name          TEXT NOT NULL DEFAULT '',
	trigger_mode       TEXT NOT NULL DEFAULT 'mention',   -- mention | keyword | all
	keywords           TEXT NOT NULL DEFAULT '',          -- CSV, keyword mode only
	allowed_authors    TEXT NOT NULL DEFAULT '',          -- CSV of author ids, '' = anyone
	launch_mode        TEXT NOT NULL DEFAULT 'create_only', -- create_only | immediate
	skip_design        INTEGER NOT NULL DEFAULT 0,
	design_model             TEXT NOT NULL DEFAULT '',
	design_claude_config_id  TEXT NOT NULL DEFAULT '',
	design_agent_server_id   TEXT NOT NULL DEFAULT '',
	coding_model             TEXT NOT NULL DEFAULT '',
	coding_claude_config_id  TEXT NOT NULL DEFAULT '',
	coding_agent_server_id   TEXT NOT NULL DEFAULT '',
	effort             TEXT NOT NULL DEFAULT '',
	coding_effort      TEXT NOT NULL DEFAULT '',
	auto_push          INTEGER NOT NULL DEFAULT 0,
	require_confirm    INTEGER NOT NULL DEFAULT 1,
	max_concurrent_launches INTEGER NOT NULL DEFAULT 1,
	cursor             TEXT NOT NULL DEFAULT '',          -- fetch high-water mark
	poll_seconds       INTEGER NOT NULL DEFAULT 60,
	active             INTEGER NOT NULL DEFAULT 1,
	last_run_at        DATETIME,
	last_status        TEXT NOT NULL DEFAULT '',
	last_error         TEXT NOT NULL DEFAULT '',
	created_at         DATETIME DEFAULT CURRENT_TIMESTAMP,
	updated_at         DATETIME DEFAULT CURRENT_TIMESTAMP,
	UNIQUE (channel_id, chat_id),
	FOREIGN KEY (channel_id) REFERENCES im_channels(id) ON DELETE CASCADE,
	FOREIGN KEY (project_id) REFERENCES projects(id) ON DELETE CASCADE
);
CREATE INDEX IF NOT EXISTS idx_im_bindings_active  ON im_bindings(active, last_run_at);
CREATE INDEX IF NOT EXISTS idx_im_bindings_channel ON im_bindings(channel_id);
CREATE INDEX IF NOT EXISTS idx_im_bindings_project ON im_bindings(project_id);

-- im_messages: one inbound chat message. The table doubles as the work queue
-- (status + attempts + next_attempt_at) — IM messages arrive one at a time, so
-- the issue-monitor's separate pending-launch table is not needed here.
-- UNIQUE(channel_id, external_msg_id) is the correctness gate: a lost or
-- imprecise cursor can only cause a re-fetch, never a duplicate requirement.
CREATE TABLE IF NOT EXISTS im_messages (
	id               TEXT PRIMARY KEY,
	binding_id       TEXT NOT NULL,
	channel_id       TEXT NOT NULL,
	external_msg_id  TEXT NOT NULL,
	thread_id        TEXT NOT NULL DEFAULT '',
	author_id        TEXT NOT NULL DEFAULT '',
	author_name      TEXT NOT NULL DEFAULT '',
	msg_text         TEXT NOT NULL DEFAULT '',
	-- mentions_bot: whether the message addressed the bot. Persisted because
	-- the trigger gate runs at PROCESS time, long after the fetch.
	mentions_bot     INTEGER NOT NULL DEFAULT 0,
	status           TEXT NOT NULL DEFAULT 'pending',
	intent           TEXT NOT NULL DEFAULT '',
	requirement_id   TEXT NOT NULL DEFAULT '',
	reply_text       TEXT NOT NULL DEFAULT '',
	attempts         INTEGER NOT NULL DEFAULT 0,
	next_attempt_at  DATETIME,
	notified_status  TEXT NOT NULL DEFAULT '',
	created_at       DATETIME DEFAULT CURRENT_TIMESTAMP,
	updated_at       DATETIME DEFAULT CURRENT_TIMESTAMP,
	UNIQUE (channel_id, external_msg_id),
	FOREIGN KEY (binding_id) REFERENCES im_bindings(id) ON DELETE CASCADE
);
CREATE INDEX IF NOT EXISTS idx_im_messages_pending ON im_messages(status, next_attempt_at);
CREATE INDEX IF NOT EXISTS idx_im_messages_binding ON im_messages(binding_id, created_at);
CREATE INDEX IF NOT EXISTS idx_im_messages_req     ON im_messages(requirement_id);

-- Persisted code-review sessions. One row per Review run (both the branch
-- Review the user composes by hand AND the legacy "review this open PR"
-- entry point, discriminated by review_type). The row exists BEFORE the run
-- starts because attachments need a stable owner id to upload against —
-- the draft status is exactly that pre-run window.
--
-- description is the user-written context ("本次改动的目标是…") that the
-- reviewer prompt checks the diff against, reporting 目标达成情况 in goal_met.
-- result_md holds the Markdown report with the trailing JSON contract block
-- stripped. findings_json holds that block's findings array verbatim, and
-- p0/p1/p3_count are denormalised from it so the history table renders
-- without parsing JSON per row. All three counts stay 0 (and findings_json
-- empty) when the model didn't honour the contract — the UI degrades to
-- plain-Markdown rendering.
CREATE TABLE IF NOT EXISTS code_reviews (
	id              TEXT PRIMARY KEY,
	project_id      TEXT NOT NULL,
	review_type     TEXT NOT NULL DEFAULT 'branch',   -- 'branch' | 'pr'
	branch          TEXT NOT NULL DEFAULT '',
	base_branch     TEXT NOT NULL DEFAULT '',
	pr_number       INTEGER NOT NULL DEFAULT 0,
	title           TEXT NOT NULL DEFAULT '',
	description     TEXT NOT NULL DEFAULT '',
	status          TEXT NOT NULL DEFAULT 'draft',    -- draft|running|done|error
	job_id          TEXT NOT NULL DEFAULT '',
	result_md       TEXT NOT NULL DEFAULT '',
	findings_json   TEXT NOT NULL DEFAULT '',
	p0_count        INTEGER NOT NULL DEFAULT 0,
	p1_count        INTEGER NOT NULL DEFAULT 0,
	p3_count        INTEGER NOT NULL DEFAULT 0,
	goal_met        TEXT NOT NULL DEFAULT '',         -- yes|partial|no|''
	model           TEXT NOT NULL DEFAULT '',
	-- claude_config_id / agent_server_id are the Review session's "where and
	-- with what" bindings, chosen in the Review tab's toolbar and persisted so
	-- a re-run from history reproduces the same setup. claude_config_id is the
	-- claude_configs row the gateway sources auth + base URL from (empty =
	-- fall back to the role binding, then the global active config).
	-- agent_server_id is the Agent Server the run executes on (empty = 本地),
	-- a plain TEXT pointer with no FK so the column never blocks migration.
	claude_config_id TEXT NOT NULL DEFAULT '',
	agent_server_id  TEXT NOT NULL DEFAULT '',
	-- claude_session_id is the stream's session_id for the LAST run of this
	-- review. 追问 (follow-up questions) resume that conversation with the
	-- CLI's --resume flag, so the model answers with the whole diff + report
	-- context it already built instead of re-reading everything. Empty (or a session
	-- the CLI no longer has on disk) is not an error: the follow-up falls
	-- back to a fresh run whose prompt embeds the stored report.
	claude_session_id TEXT NOT NULL DEFAULT '',
	created_by      TEXT NOT NULL DEFAULT '',
	created_at      DATETIME DEFAULT CURRENT_TIMESTAMP,
	updated_at      DATETIME DEFAULT CURRENT_TIMESTAMP,
	finished_at     DATETIME,
	FOREIGN KEY (project_id) REFERENCES projects(id) ON DELETE CASCADE
);
CREATE INDEX IF NOT EXISTS idx_cr_project ON code_reviews(project_id, created_at);

-- Attachments owned by a Review session. Column-for-column identical to
-- requirement_attachments (only requirement_id -> review_id) on purpose:
-- fixupSchema's MySQL "indexed TEXT -> VARCHAR" translation keys off the
-- column shape, and AttachmentService drives both tables through the same
-- SQL with the table/owner-column swapped at construction time.
CREATE TABLE IF NOT EXISTS code_review_attachments (
	id              TEXT PRIMARY KEY,
	review_id       TEXT NOT NULL,
	filename        TEXT NOT NULL,
	stored_path     TEXT NOT NULL,
	mime_type       TEXT NOT NULL DEFAULT 'application/octet-stream',
	size_bytes      INTEGER NOT NULL DEFAULT 0,
	sha256          TEXT NOT NULL,
	description     TEXT NOT NULL DEFAULT '',
	manifest_text   TEXT NOT NULL DEFAULT '',
	uploaded_by     TEXT NOT NULL DEFAULT '',
	uploaded_at     DATETIME DEFAULT CURRENT_TIMESTAMP,
	FOREIGN KEY (review_id) REFERENCES code_reviews(id) ON DELETE CASCADE
);
CREATE UNIQUE INDEX IF NOT EXISTS idx_uniq_attach_crv_sha
	ON code_review_attachments(review_id, sha256);
CREATE INDEX IF NOT EXISTS idx_cra_review ON code_review_attachments(review_id);

-- Follow-up questions asked against a finished Review ("追问"). One row per
-- question, holding both the question and the model's answer so the thread
-- survives a page reload and a backend restart (the JobStore is memory-only).
--
-- A follow-up never re-grades the review: it does not touch result_md /
-- findings_json / the P0·P1·P3 counts. It is a read-only Q&A turn on top of
-- the report, resumed from code_reviews.claude_session_id when that session
-- is still available and run fresh (with the report embedded in the prompt)
-- when it isn't.
CREATE TABLE IF NOT EXISTS code_review_followups (
	id              TEXT PRIMARY KEY,
	review_id       TEXT NOT NULL,
	question        TEXT NOT NULL DEFAULT '',
	answer          TEXT NOT NULL DEFAULT '',
	status          TEXT NOT NULL DEFAULT 'running',  -- running|done|error
	job_id          TEXT NOT NULL DEFAULT '',
	model           TEXT NOT NULL DEFAULT '',
	-- resumed records whether this turn actually continued the review's
	-- claude session (1) or had to start a fresh one with the report pasted
	-- into the prompt (0). Surfaced in the UI so a user who sees a shallower
	-- answer knows why.
	resumed         INTEGER NOT NULL DEFAULT 0,
	created_by      TEXT NOT NULL DEFAULT '',
	created_at      DATETIME DEFAULT CURRENT_TIMESTAMP,
	updated_at      DATETIME DEFAULT CURRENT_TIMESTAMP,
	finished_at     DATETIME,
	FOREIGN KEY (review_id) REFERENCES code_reviews(id) ON DELETE CASCADE
);
-- The thread view is always "every follow-up of one review, oldest first".
CREATE INDEX IF NOT EXISTS idx_crf_review ON code_review_followups(review_id, created_at);

-- Frozen versions of a review's report ("v1 / v2 / …").
--
-- code_reviews keeps the CURRENT version, so every existing read path (the
-- history list, the PR comment回贴, the 追问 prompt) is untouched. This table
-- is the history behind it: 「基于追问对话重新生成」 snapshots the version it
-- is about to replace, which is what makes the operation non-destructive —
-- a v2 that reads worse than v1 can be switched back, and a failed
-- regeneration leaves the review exactly as it was.
--
-- rev_no is 1-based per review (not globally), hence the composite unique
-- index rather than a bare column constraint.
CREATE TABLE IF NOT EXISTS code_review_revisions (
	id              TEXT PRIMARY KEY,
	review_id       TEXT NOT NULL,
	rev_no          INTEGER NOT NULL DEFAULT 1,
	-- trigger_kind: 'initial' (a Review run) | 'regenerate' (基于追问重新生成).
	-- Named *_kind because a bare "trigger" column is a reserved word in MySQL.
	trigger_kind    TEXT NOT NULL DEFAULT 'initial',
	result_md       TEXT NOT NULL DEFAULT '',
	findings_json   TEXT NOT NULL DEFAULT '',
	p0_count        INTEGER NOT NULL DEFAULT 0,
	p1_count        INTEGER NOT NULL DEFAULT 0,
	p3_count        INTEGER NOT NULL DEFAULT 0,
	goal_met        TEXT NOT NULL DEFAULT '',
	goal_checks_json TEXT NOT NULL DEFAULT '',
	-- How many 追问 turns had been answered when this version was produced.
	-- The UI compares it against the live thread length to show "有 N 条新
	-- 追问尚未纳入报告".
	followup_count  INTEGER NOT NULL DEFAULT 0,
	model           TEXT NOT NULL DEFAULT '',
	created_at      DATETIME DEFAULT CURRENT_TIMESTAMP,
	FOREIGN KEY (review_id) REFERENCES code_reviews(id) ON DELETE CASCADE
);
CREATE UNIQUE INDEX IF NOT EXISTS idx_uniq_crr_rev ON code_review_revisions(review_id, rev_no);
CREATE INDEX IF NOT EXISTS idx_crr_review ON code_review_revisions(review_id, rev_no);

-- design_revisions: frozen history of a requirement's design_doc, so
-- 「重新生成技术方案」 can replace the current version without destroying
-- the one the user has already read. Mirror of code_review_revisions with
-- owner = requirement_id. requirements.design_docs is ALWAYS the current
-- version (every existing read path stays untouched). This table holds
-- every version that was ever current. trigger_kind = 'initial' (a first
-- design pass) or 'regenerate' (some explicit re-generation by the user).
CREATE TABLE IF NOT EXISTS design_revisions (
	id              TEXT PRIMARY KEY,
	requirement_id  TEXT NOT NULL,
	rev_no          INTEGER NOT NULL DEFAULT 1,
	-- trigger_kind: 'initial' (首次生成的方案) | 'regenerate' (某次重新生成的产物).
	-- Named *_kind because a bare "trigger" column is a reserved word in MySQL.
	trigger_kind    TEXT NOT NULL DEFAULT 'initial',
	design_docs     TEXT NOT NULL DEFAULT '',
	design_base_sha TEXT NOT NULL DEFAULT '',
	model           TEXT NOT NULL DEFAULT '',
	claude_config_id TEXT NOT NULL DEFAULT '',
	created_at      DATETIME DEFAULT CURRENT_TIMESTAMP,
	FOREIGN KEY (requirement_id) REFERENCES requirements(id) ON DELETE CASCADE
);
CREATE UNIQUE INDEX IF NOT EXISTS idx_uniq_dr_rev ON design_revisions(requirement_id, rev_no);
CREATE INDEX IF NOT EXISTS idx_dr_req ON design_revisions(requirement_id, rev_no);
`

// alterColumns adds columns to older databases. ALTER TABLE fails when the
// column already exists — migrate ignores the dialect-specific "duplicate
// column" error.
var alterColumns = []string{
	// locale: per-user UI language preference (BCP-47 tag, e.g. "zh-CN").
	// Empty = follow the browser-level setting. See handler/auth.go
	// UpdateLocale — the value is validated against the frontend's supported
	// language whitelist before it is written.
	`ALTER TABLE users ADD COLUMN locale TEXT NOT NULL DEFAULT ''`,
	`ALTER TABLE projects ADD COLUMN platform_type TEXT NOT NULL DEFAULT ''`,
	`ALTER TABLE projects ADD COLUMN platform_token_id TEXT NOT NULL DEFAULT ''`,
	// install_job_id: persisted JobStore job id for the running install on an
	// agent server, so a page refresh can reconnect to its SSE stream and
	// replay history (same pattern as requirements.analysis_job_id / apply_job_id).
	// Cleared by runInstall's defer on Finish so a stale id never lingers
	// after the job is gone (matters because JobStore is in-memory and can
	// evict the job on backend restart while the DB column still holds it).
	`ALTER TABLE agent_servers ADD COLUMN install_job_id TEXT NOT NULL DEFAULT ''`,
	// worker_version: the nova-agent-worker version the last successful install
	// stamped into the uploaded server.mjs (see handler/agent_worker_files.go
	// agentWorkerVersion). The check flow compares the running worker's reported
	// version against this to detect a stale process that survived a restart.
	`ALTER TABLE agent_servers ADD COLUMN worker_version TEXT NOT NULL DEFAULT ''`,
	// claude_bin / node_bin / extra_paths: persisted install-time facts so the
	// settings UI can show the actually-installed CLI locations without SSH'ing
	// back. The on-disk ~/.novaworkbench/extra-paths file remains the worker
	// process's PATH source — these DB columns mirror it for UI display +
	// future per-server env injection (see handler/agent_server.go
	// collectSystemInfo / UpdateRuntime). Captured at the end of runInstall;
	// claude_bin / node_bin stay stable across Check / startWorkerIfDown.
	`ALTER TABLE agent_servers ADD COLUMN claude_bin TEXT NOT NULL DEFAULT ''`,
	`ALTER TABLE agent_servers ADD COLUMN node_bin TEXT NOT NULL DEFAULT ''`,
	`ALTER TABLE agent_servers ADD COLUMN extra_paths TEXT NOT NULL DEFAULT ''`,
	// system_info: JSON snapshot of OS / kernel / hostname / CPUs / mem /
	// disk / IPs / uptime / claude_version collected at end of runCheck
	// (and once after runInstall). Nullable DATETIME so the UI can show
	// "上次盘点 N 分钟前"; empty string means "never collected yet".
	`ALTER TABLE agent_servers ADD COLUMN system_info TEXT NOT NULL DEFAULT ''`,
	`ALTER TABLE agent_servers ADD COLUMN system_info_collected_at DATETIME`,
	// worktree_root: per-server override of the remote scratch-clone /
	// worktree root. '' = global default (env > settings.agent.worktree_root >
	// /tmp/nova-agent). See handler/agent_paths.go agentWorktreeRootFor.
	`ALTER TABLE agent_servers ADD COLUMN worktree_root TEXT NOT NULL DEFAULT ''`,
	`ALTER TABLE requirements ADD COLUMN analysis_session_id TEXT NOT NULL DEFAULT ''`,
	`ALTER TABLE requirements ADD COLUMN design_session_id TEXT NOT NULL DEFAULT ''`,
	// design_revision_no: which version of the design plan requirements currently holds.
	// Starts at 0 so a database written before design_revisions existed reads as "v0",
	// mirroring code_reviews.revision_no (DEFAULT 1 there because every code-review
	// row has at least one stored report, whereas a requirement may have zero designs).
	// Bumped on Snapshot; the UI renders it as 「当前版 · vN」.
	`ALTER TABLE requirements ADD COLUMN design_revision_no INTEGER NOT NULL DEFAULT 0`,
	`ALTER TABLE requirements ADD COLUMN design_job_id TEXT NOT NULL DEFAULT ''`,
	`ALTER TABLE requirements ADD COLUMN coding_session_id TEXT NOT NULL DEFAULT ''`,
	`ALTER TABLE requirements ADD COLUMN analysis_job_id TEXT NOT NULL DEFAULT ''`,
	`ALTER TABLE requirements ADD COLUMN apply_job_id TEXT NOT NULL DEFAULT ''`,
	// coding_job_id: persisted JobStore job id for the running start-coding /
	// adjust-coding / continue-coding job, so the detail page can reconnect to
	// its SSE stream after a refresh. Mirrors design_job_id / apply_job_id.
	// Cleared on terminal so a stale id never lingers after the job is gone
	// (JobStore is in-memory; without this a restart would leave the column
	// pointing at a dead id and the page would 404 on /api/wizard/jobs/{id}).
	// Fixes req_57a1397b01268480's "schedule ran but UI stayed blind" symptom:
	// the scheduler path used to keep the job_id only in scheduled_tasks.job_id
	// and never surface it to the frontend, so a refreshed detail page had no
	// way to attach to the live coding SSE stream.
	`ALTER TABLE requirements ADD COLUMN coding_job_id TEXT NOT NULL DEFAULT ''`,
	// last_coding_job_id: the most recent coding (start/adjust/continue) job id,
	// DURABLE — never cleared on terminal. coding_job_id above is cleared when a
	// job finishes so the liveness badge doesn't get stuck pointing at a dead
	// in-memory job, but that left NO durable hook for the detail page to
	// replay a finished coding log after a backend restart (the in-memory
	// JobStore is gone, localStorage is browser-local and unreliable). This
	// column is written alongside coding_job_id at every coding entry point
	// (before the goroutine spawns, so it survives a mid-run crash) and left
	// intact on terminal. The detail page reads it back, hits
	// /api/wizard/jobs/{id} (which falls back to job_logs), and replays the
	// completion summary. Fixes req_3f2f69dd900e0a30's "报告没落库 / 日志因
	// 服务重启已清空" symptom.
	`ALTER TABLE requirements ADD COLUMN last_coding_job_id TEXT NOT NULL DEFAULT ''`,
	`ALTER TABLE requirements ADD COLUMN skip_analysis INTEGER NOT NULL DEFAULT 1`,
	// skip_design: "直接开发" — when true, the requirement skips the analyst AND
	// architect stages entirely and goes straight to coding (draft → developing).
	// Default 0 because the full pipeline stays the default flow.
	`ALTER TABLE requirements ADD COLUMN skip_design INTEGER NOT NULL DEFAULT 0`,
	// Git worktree isolation for parallel development: each requirement's dev
	// branch + worktree path so adjust-coding and the merge step can locate the
	// isolated working tree instead of the shared project checkout.
	`ALTER TABLE requirements ADD COLUMN branch_name TEXT NOT NULL DEFAULT ''`,
	`ALTER TABLE requirements ADD COLUMN worktree_path TEXT NOT NULL DEFAULT ''`,
	`ALTER TABLE weekly_reports ADD COLUMN git_branch TEXT NOT NULL DEFAULT ''`,
	`ALTER TABLE weekly_reports ADD COLUMN git_author TEXT NOT NULL DEFAULT ''`,
	`ALTER TABLE projects ADD COLUMN deleted_at TEXT`,
	`ALTER TABLE projects ADD COLUMN deleted_dir INTEGER NOT NULL DEFAULT 0`,
	`ALTER TABLE projects ADD COLUMN description TEXT NOT NULL DEFAULT ''`,
	`ALTER TABLE projects ADD COLUMN description_manual INTEGER NOT NULL DEFAULT 0`,
	`ALTER TABLE projects ADD COLUMN description_hash TEXT NOT NULL DEFAULT ''`,
	// Per-stage execution model: the effective model name (--model value or
	// CLI default) actually dispatched to the claude CLI for each wizard stage.
	// Written only on the success path so a failed run never clobbers the last
	// good record. Empty = stage not yet run (or run before this column
	// existed); the UI hides the badge for empty values.
	`ALTER TABLE requirements ADD COLUMN analyst_model TEXT NOT NULL DEFAULT ''`,
	`ALTER TABLE requirements ADD COLUMN architect_model TEXT NOT NULL DEFAULT ''`,
	`ALTER TABLE requirements ADD COLUMN developer_model TEXT NOT NULL DEFAULT ''`,
	`ALTER TABLE requirements ADD COLUMN reviewer_model TEXT NOT NULL DEFAULT ''`,
	// Per-stage Claude-config binding: the claude_configs.id the user actually
	// selected for the architect-design / developer stage. Persisted alongside
	// the *_model columns (success path only) so a page refresh / re-entry
	// restores BOTH the config dropdown and the model, and adjust/continue runs
	// fall back to the requirement's own persisted config instead of the global
	// active one. Empty = stage not yet run (or predates this column) → the UI
	// falls back to the active config. Same duplicate-column idempotency as above.
	`ALTER TABLE requirements ADD COLUMN architect_config_id TEXT NOT NULL DEFAULT ''`,
	`ALTER TABLE requirements ADD COLUMN developer_config_id TEXT NOT NULL DEFAULT ''`,
	// Sub-task Claude-config binding: the claude_configs.id the child agent was
	// actually dispatched against (inherited from the parent requirement's
	// developer stage, picked in the composer, or resolved from the model).
	// Written when the child run starts so an aborted/failed child still records
	// the gateway it used; paired with sub_tasks.model it answers "which
	// config+model did this child inherit from the main task". Empty = legacy
	// row (pre-column) or no config resolved.
	`ALTER TABLE sub_tasks ADD COLUMN claude_config_id TEXT NOT NULL DEFAULT ''`,
	// Agent-server binding for the developer stage: the agent_servers.id chosen
	// in the start-coding modal (or re-bound by adjust-coding / continue-coding).
	// Persisted only on the success path of the developer job so a failed run
	// never clobbers the last good binding — same semantics as analyst_model /
	// developer_model above. Empty = 本地 (no remote agent). Plain TEXT pointer
	// with no declared FK so the column never blocks migration; the human-
	// readable name is resolved at read time via a LEFT JOIN against
	// agent_servers (see service.RequirementService.List/Get).
	`ALTER TABLE requirements ADD COLUMN agent_server_id TEXT NOT NULL DEFAULT ''`,
	// Agent-server binding for the architect-design stage: the agent_servers.id
	// chosen in the design toolbar dropdown. Mirrors agent_server_id above but
	// stamped by the design stage prologue so a failed coding run doesn't
	// overwrite a successful design-stage binding (and vice-versa). Empty =
	// 本地. The existing alterColumns machinery swallows "duplicate column"
	// errors on already-migrated DBs (sqlite/mysql/pg), so this is safe to
	// ship before all deployments have caught up.
	`ALTER TABLE requirements ADD COLUMN design_agent_server_id TEXT NOT NULL DEFAULT ''`,
	// Which Agent server currently holds this requirement's Claude session
	// files (the .jsonl transcripts). Distinct from agent_server_id, which
	// records "where the last development run happened" and is OVERWRITTEN
	// when the user switches servers — this one keeps pointing at the host
	// that still has the transcript, so the up-sync can pull it back before
	// pushing it to the new target (跨 Agent Server 续接会话). Empty = local /
	// unknown; legacy rows read as empty and simply can't be recovered.
	`ALTER TABLE requirements ADD COLUMN session_server_id TEXT NOT NULL DEFAULT ''`,
	// Merged "design_and_coding" scheduled task: per-stage model / agent-server
	// binding for the developer half of the chained run. coding_model mirrors
	// the design-stage model column (empty = role default resolved at dispatch
	// time); coding_agent_server_id mirrors agent_server_id / design_agent_server_id
	// (empty = 本地). Both default '' so legacy rows from before the merge feature
	// continue to scan cleanly without a backfill.
	// Review-session execution bindings (see the code_reviews DDL above):
	// which claude config to source auth/base-URL from, and which Agent
	// Server to run on ('' = 本地). Added here so databases created before the
	// model / exec-env pickers existed pick the columns up on the next boot.
	`ALTER TABLE code_reviews ADD COLUMN claude_config_id TEXT NOT NULL DEFAULT ''`,
	`ALTER TABLE code_reviews ADD COLUMN agent_server_id TEXT NOT NULL DEFAULT ''`,
	// Claude session id of the review's last run, so 追问 can `--resume` the
	// conversation that already holds the diff and the report.
	`ALTER TABLE code_reviews ADD COLUMN claude_session_id TEXT NOT NULL DEFAULT ''`,
	// Per-criterion evidence behind the one-word goal_met verdict (the
	// contract's optional `goal_checks` array, stored verbatim). Empty on
	// every pre-existing row and on any run where the model skipped it.
	`ALTER TABLE code_reviews ADD COLUMN goal_checks_json TEXT NOT NULL DEFAULT ''`,
	// Which version of the report the row currently holds. Defaults to 1 so
	// a database written before code_review_revisions existed reads as "v1",
	// which is exactly what its single stored report is.
	`ALTER TABLE code_reviews ADD COLUMN revision_no INTEGER NOT NULL DEFAULT 1`,
	`ALTER TABLE scheduled_tasks ADD COLUMN coding_model TEXT NOT NULL DEFAULT ''`,
	`ALTER TABLE scheduled_tasks ADD COLUMN coding_agent_server_id TEXT NOT NULL DEFAULT ''`,
	// Recurring scheduled tasks: an "alarm-style" repeating plan lives on the
	// same row as a one-shot task (recurrence='once' is the legacy default so
	// existing rows keep one-shot semantics). A recurring row is re-armed by
	// service.Finish (status→pending, run_at pushed to the next occurrence)
	// instead of going terminal; the last-run outcome is kept in the last_*
	// columns since status can no longer represent it. last_run_at is a
	// nullable DATETIME (→ TIMESTAMP on Postgres via fixupSchema) and is read
	// through parseRunAtString to survive the modernc SQLite time round-trip.
	`ALTER TABLE scheduled_tasks ADD COLUMN recurrence TEXT NOT NULL DEFAULT 'once'`,
	`ALTER TABLE scheduled_tasks ADD COLUMN recur_time TEXT NOT NULL DEFAULT ''`,
	`ALTER TABLE scheduled_tasks ADD COLUMN recur_days TEXT NOT NULL DEFAULT ''`,
	`ALTER TABLE scheduled_tasks ADD COLUMN recur_tz TEXT NOT NULL DEFAULT ''`,
	`ALTER TABLE scheduled_tasks ADD COLUMN active INTEGER NOT NULL DEFAULT 1`,
	`ALTER TABLE scheduled_tasks ADD COLUMN last_run_at DATETIME`,
	`ALTER TABLE scheduled_tasks ADD COLUMN last_status TEXT NOT NULL DEFAULT ''`,
	`ALTER TABLE scheduled_tasks ADD COLUMN last_error TEXT NOT NULL DEFAULT ''`,
	`ALTER TABLE scheduled_tasks ADD COLUMN last_job_id TEXT NOT NULL DEFAULT ''`,
	`ALTER TABLE scheduled_tasks ADD COLUMN run_count INTEGER NOT NULL DEFAULT 0`,
	// Code-transport mode for scheduled Agent-server runs. Mirrors
	// requirements.sync_mode: "" = origin clone/push (legacy default),
	// "local" = git bundle over SFTP. The schedule row carries the user's
	// choice so the scheduler can forward it to the wizard handler at
	// dispatch time, instead of forcing the UI to re-pick on every fire.
	`ALTER TABLE scheduled_tasks ADD COLUMN sync_mode TEXT NOT NULL DEFAULT ''`,
	// v0.6.x "不创建分支" 开关镜像 requirements.no_branch。当 1 时,scheduler
	// 把 schedule.no_branch 透传到 codingRunParams.NoBranch,wizard 跳过
	// worktree 创建、直接在 base 分支开发并跳过 PR。INTEGER + DEFAULT 0
	// 与 requirements.no_branch 同一约定,0 = 沿用现有"feat/req_xxx 分支
	// + 自动 PR"行为(向后兼容)。launch spec 入口
	// (requirement_launch.go dispatchScheduled) 是唯一写入路径。
	`ALTER TABLE scheduled_tasks ADD COLUMN no_branch INTEGER NOT NULL DEFAULT 0`,
	// Per-role Claude-config binding: lets a role carry its own ANTHROPIC_BASE_URL
	// + ANTHROPIC_AUTH_TOKEN pair (via claude_configs.id) so the role's chosen
	// model runs against the role's chosen gateway, not just the global active
	// config. Empty = "no binding → use the global default (active) config" so
	// existing rows keep their current behavior.
	`ALTER TABLE roles ADD COLUMN claude_config_id TEXT NOT NULL DEFAULT ''`,
	// Review jobs are project-level (not bound to a requirement), so the review
	// model is persisted on the durable job log instead of the requirement row.
	`ALTER TABLE job_logs ADD COLUMN model TEXT NOT NULL DEFAULT ''`,
	// error_kind records WHY a job failed, in a machine-readable form:
	// "stalled" (the stream went silent and the watchdog killed it),
	// "idle-timeout" (the rolling idle ctx cancelled the run), or
	// "terminated" (we stopped it ourselves and it never produced a result).
	// Before this column existed a failed job was persisted as status=done /
	// exit_code=0 with an "✅ 完成" line in the same log — the durable record
	// contradicted the failure the user saw.
	`ALTER TABLE job_logs ADD COLUMN error_kind TEXT NOT NULL DEFAULT ''`,
	// Model pricing is bound to each Claude config (platform): the models
	// column carries per-model input/output unit prices, and currency is the
	// accounting unit for that platform (USD/CNY; empty = not yet set).
	`ALTER TABLE claude_configs ADD COLUMN currency TEXT NOT NULL DEFAULT ''`,
	// Cost attribution: every token_usage row records which config (platform)
	// served the request and a currency snapshot, so cost can be recomputed
	// from that config's (possibly later-edited) unit prices. The price itself
	// is NOT snapshotted — edits take effect retroactively ("设置后生效").
	`ALTER TABLE token_usage ADD COLUMN claude_config_id TEXT NOT NULL DEFAULT ''`,
	`ALTER TABLE token_usage ADD COLUMN currency TEXT NOT NULL DEFAULT ''`,
	// Git commit identity bound to each platform token (so Docker runs without
	// a mounted ~/.gitconfig can still commit as the right account). Empty =
	// fall back to git's normal config lookup (host ~/.gitconfig etc.).
	`ALTER TABLE platform_tokens ADD COLUMN git_user_name  TEXT NOT NULL DEFAULT ''`,
	`ALTER TABLE platform_tokens ADD COLUMN git_user_email TEXT NOT NULL DEFAULT ''`,
	// GPG signing material bound to each platform token, so the UID email of
	// the signing key matches the committer identity on the same row (see
	// merge.go:lookupGitIdentity). gpg_private_key and gpg_passphrase store
	// AES-256-GCM ciphertext produced by internal/secret (master key at
	// ~/.novaworkbench/secret.key, 0600). gpg_key_id is the 16-hex key id
	// backfilled after the runtime provision step imports the key into a
	// per-request GNUPGHOME; empty until then. gpg_enabled is the user-
	// controlled toggle — when 0 the ciphertexts are retained but signing is
	// skipped, so flipping the switch never silently re-enables an old key.
	`ALTER TABLE platform_tokens ADD COLUMN gpg_key_id      TEXT NOT NULL DEFAULT ''`,
	`ALTER TABLE platform_tokens ADD COLUMN gpg_private_key TEXT NOT NULL DEFAULT ''`,
	`ALTER TABLE platform_tokens ADD COLUMN gpg_passphrase  TEXT NOT NULL DEFAULT ''`,
	`ALTER TABLE platform_tokens ADD COLUMN gpg_enabled     INTEGER NOT NULL DEFAULT 0`,
	// Requirement kind: broadens "需求" into three top-level categories — issue
	// (a defect/bug report), requirement (a planned feature, the legacy default),
	// idea (an exploratory note). The wizard uses it to inject kind-specific
	// prompt context blocks (see internal/prompt/kind_blocks.go) and the
	// frontend uses it to drive UX affordances (badge, CTA visibility). Default
	// 'requirement' keeps historical rows on the legacy flow without any data
	// backfill. Validated in service.RequirementService; no CHECK constraint so
	// the column behaves like the existing status/priority TEXT columns.
	`ALTER TABLE requirements ADD COLUMN kind TEXT NOT NULL DEFAULT 'requirement'`,
	// Wiki-type requirement: Markdown document body produced by the
	// plan-mode "生成知识库文档" wizard stage. Stores plan-markdown content
	// verbatim (same shape as design_docs). Empty string = no document
	// yet. Validated in service.RequirementService; no CHECK constraint —
	// keeps parity with status/priority/kind TEXT columns. The wizard
	// session id (wiki_session_id) is added alongside in the same migration
	// for the same rationale. Idempotent via isIgnorableDDLError.
	`ALTER TABLE requirements ADD COLUMN wiki_docs        TEXT NOT NULL DEFAULT ''`,
	`ALTER TABLE requirements ADD COLUMN wiki_session_id  TEXT NOT NULL DEFAULT ''`,
	// Active wiki-generation JobStore job id — added in v0.5.x so a page
	// refresh during an in-flight wiki run can reconnect to the live SSE
	// stream. Mirrors design_job_id / analysis_job_id / apply_job_id /
	// coding_job_id: persisted before the goroutine spawns, cleared on
	// terminal (success / error / stale session) paths inside
	// finalizeWikiRun, and self-healed on Get via healStaleJobs so a server
	// restart between the DB write and the clearing call doesn't wedge
	// the UI into a perpetual spinner. Idempotent via isIgnorableDDLError.
	`ALTER TABLE requirements ADD COLUMN wiki_job_id      TEXT NOT NULL DEFAULT ''`,
	// Source traceability for promoted / split-off requirements. Set when an
	// idea (or another kind) is summarized into a brand-new requirement via the
	// "总结转需求" action. The original row keeps its own kind (so discussions
	// aren't mutated); only the new requirement carries this pointer. Empty =
	// no parent requirement.
	`ALTER TABLE requirements ADD COLUMN source_requirement_id TEXT NOT NULL DEFAULT ''`,
	// Parent/child hierarchy (one level). parent_id points at the master
	// requirement a row is nested under in the /requirements list; empty =
	// top level. Distinct from source_requirement_id (promotion provenance).
	// No FK and no index (TEXT index would need VARCHAR on MySQL).
	`ALTER TABLE requirements ADD COLUMN parent_id TEXT NOT NULL DEFAULT ''`,
	// 引用需求：方案设计阶段注入的「关联需求上下文」。JSON 数组字符串，形如
	// [{"requirement_id":"req_x","note":"复用其鉴权中间件"}]，空 = "[]"。
	//
	// 与 parent_id（主/子层级，仅一层同项目）、source_requirement_id（转需求
	// 溯源）三者语义互斥：这一列表达的是「本需求参考了哪些别的需求」，允许
	// 跨项目，且不构成层级。
	//
	// 之所以用 JSON 列而不是 join 表：新表需要额外的 service / handler /
	// 路由 / 删除清理 / copyOrder 维护，而 SQLite 从不开 PRAGMA
	// foreign_keys，ON DELETE CASCADE 不生效；JSON 列随 requirements 行一起
	// 被 db.Migrate 复制，跨库迁移零成本。被引用需求被删后的「悬空引用」在
	// 解析阶段直接跳过，不做跨方言的 JSON 数组 UPDATE。
	//
	// TEXT NOT NULL DEFAULT '[]' 兼容 SQLite / MySQL / Postgres 三方言：
	// mysqlTextDefault 会把 MySQL 上的 TEXT DEFAULT '[]' 转成 DEFAULT ('[]')，
	// 与 tags / marks 完全同款。isIgnorableDDLError 吞掉"duplicate column"
	// 以便历史库平滑升级。
	`ALTER TABLE requirements ADD COLUMN referenced_requirements TEXT NOT NULL DEFAULT '[]'`,
	// Per-stage context compression (analyst / architect / coding). When the
	// user clicks "压缩上下文", the wizard handler asks Claude to summarize the
	// current session via --resume and stores the result here, then clears the
	// matching *_session_id so the next turn starts a fresh session with the
	// summary prepended to its first prompt. compressed_at lets the UI show
	// "已压缩 N 分钟前" without recomputing from the summary text. Empty string
	// / NULL = stage not yet compressed.
	`ALTER TABLE requirements ADD COLUMN analyst_context_summary TEXT NOT NULL DEFAULT ''`,
	`ALTER TABLE requirements ADD COLUMN analyst_compressed_at   DATETIME`,
	`ALTER TABLE requirements ADD COLUMN design_context_summary  TEXT NOT NULL DEFAULT ''`,
	`ALTER TABLE requirements ADD COLUMN design_compressed_at    DATETIME`,
	`ALTER TABLE requirements ADD COLUMN coding_context_summary  TEXT NOT NULL DEFAULT ''`,
	`ALTER TABLE requirements ADD COLUMN coding_compressed_at    DATETIME`,
	// Calendar-view scheduling fields: both nullable so a fresh ALTER adds them
	// to existing DBs without rewriting historical rows. Frontend falls back
	// to created_at when both are NULL — legacy rows therefore appear on the
	// day they were created and the calendar is immediately useful without a
	// backfill pass.
	`ALTER TABLE requirements ADD COLUMN planned_start_at DATETIME`,
	`ALTER TABLE requirements ADD COLUMN planned_end_at   DATETIME`,
	// Session-level context-usage snapshots (analyst / design / coding). The
	// wizard's runClaudeStream writes a JSON blob here at the end of every
	// claude turn (same point it emits the `usage` SSE event), keyed by session:
	// {"analyst_chat":{...},"architect_design":{...},"coding":{...}}. The
	// frontend seeds its usage bars from this on load so the bar survives page
	// refresh / panel collapse instead of dropping to 0%. One JSON column
	// (read-modify-write in a tx) beats three columns and keeps the live
	// telemetry out of the compression-summary columns above. Empty = no
	// snapshot yet.
	`ALTER TABLE requirements ADD COLUMN usage_snapshots TEXT NOT NULL DEFAULT ''`,
	// Agent server table: covered in canonicalSchema; nothing further to alter.
	// Project ↔ Claude session slug: claude CLI stores per-session JSONL under
	// $NOVA_CLAUDE_HOME/projects/<slug>/, where <slug> is an encoding of the
	// working directory path. The remote-coding path (handler/wizard.go
	// runRemoteCoding) needs the same slug on the remote server so SFTP
	// session sync lands in the right directory and `--resume <session_id>`
	// finds the jsonl. Cached here on first local execution by scanning the
	// local projects dir; empty = not yet discovered.
	`ALTER TABLE projects ADD COLUMN claude_project_slug TEXT NOT NULL DEFAULT ''`,
	// coding_plan: the developer main-agent's "task breakdown" Markdown,
	// produced on the start-coding turn and refreshed whenever the user asks
	// the main agent to re-plan. Empty = main agent hasn't emitted one yet, or
	// the user is using the developer stage in the legacy single-process mode.
	// Surfaced by the SubTaskPanel as the parent plan every child task forks
	// from; persisted on completion so a server restart / JobStore eviction
	// doesn't lose the breakdown.
	`ALTER TABLE requirements ADD COLUMN coding_plan TEXT NOT NULL DEFAULT ''`,
	// coding_step_plan: the plan-mode "implementation steps" Markdown produced
	// by the planner persona at the start of the SPLIT coding path
	// (split_tasks=true + local execution). Distinct from coding_plan above:
	// this one is the *input* to the decomposition step (it is parsed into
	// sub_tasks rows), while coding_plan is the *output* summary the
	// orchestrator writes once every child has finished. Keeping them apart
	// means the summary round can't clobber the steps the batch was built from
	// (and the SubTaskPanel's summary card keeps rendering what it always did).
	`ALTER TABLE requirements ADD COLUMN coding_step_plan TEXT NOT NULL DEFAULT ''`,
	// coding_phase: sub-state of the coding stage — '' | 'planning' |
	// 'decomposing'. Deliberately NOT part of requirements.status: adding
	// statuses there would ripple through validTransitions, the frontend
	// status chips, the `status=active` list filter, the calendar and i18n for
	// what is really just a two-line progress hint. Doubles as the re-entry
	// lock for start-coding (see StartCoding, which pairs it with
	// JobStore.Live so a crashed run can't leave a permanent lock).
	`ALTER TABLE requirements ADD COLUMN coding_phase TEXT NOT NULL DEFAULT ''`,
	// orchestration_batches.meta: the raw step JSON this batch was built from.
	// Write-only provenance for now — it lets an operator diff "what the
	// planner proposed" against "what actually got dispatched" when a batch
	// looks wrong, without re-running the planning turn.
	`ALTER TABLE orchestration_batches ADD COLUMN meta TEXT NOT NULL DEFAULT ''`,
	// Development-environment provenance, stamped once when the coding stage
	// starts (StartCoding). dev_source is "agent" (the requirement was coded
	// on a remote Agent server) or "local" (coded on the NovaWorkbench host);
	// empty = the coding stage never ran / predates this column.
	// agent_server_id points at the agent_servers row used, so every FOLLOW-UP
	// action that touches the working tree (推送并发起 PR / 清理开发环境 /
	// 子任务派发) can be routed back to the SAME server the code lives on
	// instead of silently falling back to the local checkout.
	`ALTER TABLE requirements ADD COLUMN dev_source TEXT NOT NULL DEFAULT ''`,
	// NOTE: agent_server_id is also added above (line 449, the developer-stage
	// binding introduced by commit 99242ae). This dev_source ALTER is from
	// commit f230269 and used to add a duplicate of agent_server_id by mistake
	// — keep only the canonical ALTER above so the duplicate "already exists"
	// noise in the Postgres log goes away.
	// Development-mode provenance for the coding stage. Stamped once when
	// StartCoding runs so the UI can show "本次开发基于会话/方案" and so a
	// follow-up run that omits the field can default to the persisted value.
	// Values: "session" = fork/resume the design session (legacy default),
	// "design"  = fresh session, hand the stored design doc to the agent
	// via the -p prompt; empty = never ran / predates this column.
	`ALTER TABLE requirements ADD COLUMN dev_mode TEXT NOT NULL DEFAULT ''`,
	// Code-transport mode for Agent-server execution. Stamped once when the
	// coding stage starts (StartCoding). "" == 远程/origin 传输 (the legacy
	// default: remote host clones origin, pushes back to origin); "local" ==
	// git-bundle 传输 for local self-hosted repos with no reachable remote —
	// code is shipped to / from the agent host as single bundle files over
	// SFTP and integrated locally via 本地合并. Every follow-up action
	// (追加调整 / 继续开发 / 子任务 / 合并 / 清理) reads the persisted value so
	// the whole lifecycle stays consistent with how the code was first shipped.
	`ALTER TABLE requirements ADD COLUMN sync_mode TEXT NOT NULL DEFAULT ''`,
	// Auto-push toggle for the coding stage. When 1 (the default), the three
	// development-completion points (local non-split, Agent-server, and the
	// split orchestrator summary) auto-dispatch the "提交 → 推送 → 创建 PR"
	// sub-task so a finished requirement ships without a manual click. Stored
	// as INTEGER (same convention as skip_analysis / skip_design) so the Go
	// bool field scans consistently across SQLite / MySQL / Postgres. The user
	// can clear it per-requirement from the start-coding preflight dialog.
	`ALTER TABLE requirements ADD COLUMN auto_push INTEGER NOT NULL DEFAULT 1`,
	// "不创建分支" 模式开关(v0.6.x)。当 1 时,StartCoding 跳过 worktree 创建
	// 与分支 checkout,直接在项目目录的 base 分支上开发;commit / push 都到
	// base 分支,跳过 PR 创建(gh/glab/tea 在 head==base 时必然失败)。持久化
	// 到 coding run 起点(CodingSessionID 不变),由 ContinueCoding / AdjustCoding
	// / autoPushPR / LocalMerge / Cleanup 读取以保持生命周期一致。INTEGER +
	// DEFAULT 0 与 skip_analysis/skip_design/auto_push 同一约定,保证
	// SQLite/MySQL/PG 一致扫描。0 = 沿用现有"feat/req_xxx 分支 + 自动 PR"
	// 行为(向后兼容)。
	`ALTER TABLE requirements ADD COLUMN no_branch INTEGER NOT NULL DEFAULT 0`,
	// Three independent post-development flags (split of the legacy single
	// auto_push toggle). All default 1 so existing rows keep "做完全套"的旧
	// 行为;新列与 requirements.auto_push 同时维护,旧 AutoPush 读取点继续
	// 当「应该跑自动收尾吗」的总开关 (= auto_commit OR auto_push_remote OR
	// auto_create_pr)。命名约定沿用 skip_analysis / skip_design / auto_push
	// / no_branch 的 INTEGER(0/1) + DEFAULT 约定,保证 SQLite/MySQL/PG 一致。
	//   - auto_commit       : commit 工作区改动 (默认 ON,= 自动 commit)
	//   - auto_push_remote  : commit 后推送到 origin (默认 ON,= 自动 push)
	//   - auto_create_pr    : push 后开 PR (默认 ON,= 自动 PR)
	// 三者独立,通过后端 dispatch 阶段化执行:都开 = 旧行为;只 commit = 不
	// 推送、不开 PR;commit+push = 不开 PR。push_pr_shell / push_pr_base /
	// dispatchPushPRSubTask 入口按 flag 跳过对应阶段;issue-monitor 的
	// auto_push 列保持单开关不动(单独语义)。
	`ALTER TABLE requirements ADD COLUMN auto_commit INTEGER NOT NULL DEFAULT 1`,
	`ALTER TABLE requirements ADD COLUMN auto_push_remote INTEGER NOT NULL DEFAULT 1`,
	`ALTER TABLE requirements ADD COLUMN auto_create_pr INTEGER NOT NULL DEFAULT 1`,
	// Plan-analysis timing. analysis_started_at is stamped when the requirement
	// enters the "analyzing" stage (and reset — started re-stamped, ended
	// cleared — on every re-entry so "重新计算" holds); analysis_ended_at is
	// stamped when the plan is finalized (→ "designed"). Both are backfilled
	// idempotently via COALESCE on the skip-analysis / skip-design side paths
	// (UpdateStatus into "designing"/"developing" and UpdateDesign's direct
	// "designing" write) so a requirement that skips a stage still records a
	// sensible start/end. Nullable, no default: legacy rows scan as NULL and the
	// frontend renders "—". The matching development-stage span (dev_started_at /
	// dev_ended_at) is NOT stored — it is derived in RequirementService.Get from
	// MIN(sub_tasks.created_at) / MAX(sub_tasks.completed_at) so redo/continue
	// resets recompute it automatically.
	`ALTER TABLE requirements ADD COLUMN analysis_started_at DATETIME`,
	`ALTER TABLE requirements ADD COLUMN analysis_ended_at   DATETIME`,
	// Per-sub-task token usage (mirrors token_usage per-row columns but stays
	// inline so a child agent's cost lives next to its artifact without a
	// second SELECT against token_usage). input_tokens / output_tokens are the
	// terminal result-event counts; cache_* tokens help the UI display the
	// "缓存命中率" badge alongside the cost. cost_cents is the resolved cost
	// (config's per-model unit price × tokens, same formula the dashboard
	// uses), written best-effort on completion — empty when the model has no
	// pricing configured yet. duration_seconds records wall-clock from
	// MarkRunning to Finish so the SubTaskCard header can show "耗时 2m15s".
	`ALTER TABLE sub_tasks ADD COLUMN input_tokens         INTEGER NOT NULL DEFAULT 0`,
	`ALTER TABLE sub_tasks ADD COLUMN output_tokens        INTEGER NOT NULL DEFAULT 0`,
	`ALTER TABLE sub_tasks ADD COLUMN cache_creation_tokens INTEGER NOT NULL DEFAULT 0`,
	`ALTER TABLE sub_tasks ADD COLUMN cache_read_tokens     INTEGER NOT NULL DEFAULT 0`,
	`ALTER TABLE sub_tasks ADD COLUMN cost_cents            INTEGER NOT NULL DEFAULT 0`,
	`ALTER TABLE sub_tasks ADD COLUMN duration_seconds      INTEGER NOT NULL DEFAULT 0`,
	// Orchestration batch linkage: every child row stamped by tryAutoOrchestrate
	// carries the parent orchestration_batches.id so the tick loop can claim
	// them in batch_seq order. batch_id='' means a manual sub_task (legacy
	// path) — RecoverInterrupted treats those differently from batched ones.
	// batch_id_seq_run is the 5s heartbeat ClaimNextPending / MarkHeartbeat
	// writes while the child is running; a stale value (>5min) is the signal
	// RecoverInterrupted uses to flip a crashed "running" row back to "pending"
	// so the next tick re-dispatches it instead of leaving it stuck.
	`ALTER TABLE sub_tasks ADD COLUMN batch_id          TEXT NOT NULL DEFAULT ''`,
	`ALTER TABLE sub_tasks ADD COLUMN batch_seq         INTEGER NOT NULL DEFAULT 0`,
	`ALTER TABLE sub_tasks ADD COLUMN batch_id_seq_run  DATETIME`,
	// Mirrors the orchestration_batches column above for older DBs that
	// bootstrapped before the table itself shipped — fixup is idempotent
	// because migrate() ignores "duplicate column" errors.
	`ALTER TABLE orchestration_batches ADD COLUMN summary_heartbeat_at DATETIME`,
	// Provenance marker distinguishing auto-orchestrated sub-tasks (created by
	// tryAutoOrchestrate) from manually-triggered ones (StartSubTask / Adjust /
	// Redo). Set at insert time and never mutated by SetBatchID, so manual
	// children stay marked "manual" even after GenerateSubTaskSummary groups
	// them under a summary batch_id.
	`ALTER TABLE sub_tasks ADD COLUMN source TEXT NOT NULL DEFAULT 'manual'`,
	// Per-sub-task execution environment. Empty string = 本地执行; non-empty =
	// the agent_servers.id the child should run on. Auto-orchestrated children
	// inherit the parent requirement's agent_server_id (continuity with the
	// environment the code lives in); manually-created children default to the
	// parent's value but the user may override (including down to 本地).
	//
	// Deliberately NULLABLE (no DEFAULT): existing rows created before this
	// column scan as NULL, and SubTaskRunner.Run falls back to the parent
	// requirement's agent_server_id for them (preserving the pre-feature
	// behavior where every child ran on req.AgentServerID). Rows inserted
	// after this migration always carry an explicit value — an empty string
	// there means the user deliberately chose 本地, which must NOT fall back
	// to a remote parent. NULL vs '' is the only signal that distinguishes
	// "legacy / unspecified" from "explicitly local".
	`ALTER TABLE sub_tasks ADD COLUMN agent_server_id TEXT`,
	// Per-row session-threading policy for manually-created sub-tasks. Three
	// values: "fork" (default — inherit parent coding session via
	// --fork-session), "with_context" (new session with parent context block
	// injected), "bare" (new session, no context, no role system prompt).
	// Default 'fork' preserves the legacy behavior on every existing row.
	`ALTER TABLE sub_tasks ADD COLUMN session_mode TEXT NOT NULL DEFAULT 'fork'`,
	// Automatic-failure-retry counter for auto-orchestrated children. Bumped by
	// SubTaskService.ReArmErroredForRetry each time the orchestration tick flips
	// a failed child back to 'pending' (only when setting subtask.auto_retry is
	// on), and compared against setting subtask.retry_max so a deterministically
	// failing child stops after N attempts instead of looping forever — the same
	// shape as orchestration_batches.summary_attempts. Manual 重做 / 继续 do NOT
	// touch it: the column counts automatic re-arms only.
	`ALTER TABLE sub_tasks ADD COLUMN retry_count INTEGER NOT NULL DEFAULT 0`,
	// 父子链接：Adjust / Redo / Continue 产生的子任务挂在父任务 id 之下。
	// 空串 = 根任务（手动创建或自动编排的行），DEFAULT '' 让存量数据自动成为根，
	// 无需 backfill。SubTaskPanel 据此递归构建树。
	`ALTER TABLE sub_tasks ADD COLUMN parent_subtask_id TEXT NOT NULL DEFAULT ''`,
	// v0.5.x: 手动子任务的三阶段输出（理解 / 实施 / 小结）。仅手动触发路径会写入，
	// 自动编排（source='auto'）保持 phase_emitted=0 不渲染三段区。phase_emitted
	// 是前端判定「是否折叠三段区」的开关；旧数据全 0、零侵入。四个列均 NOT NULL +
	// DEFAULT 空 / 0，迁移期无需 backfill。isIgnorableDDLError 会吞 "duplicate column"。
	`ALTER TABLE sub_tasks ADD COLUMN phase_understanding TEXT NOT NULL DEFAULT ''`,
	`ALTER TABLE sub_tasks ADD COLUMN phase_implementation TEXT NOT NULL DEFAULT ''`,
	`ALTER TABLE sub_tasks ADD COLUMN phase_summary         TEXT NOT NULL DEFAULT ''`,
	`ALTER TABLE sub_tasks ADD COLUMN phase_emitted         INTEGER NOT NULL DEFAULT 0`,
	// 手动子任务的报告详略：'auto'（默认，由提示词启发式判定）/ 'brief'（简洁，
	// 不注入三段指令、不启用 phase tracker）/ 'full'（强制三段）。'auto' 行
	// 会在 SubTaskRunner.Run 入口被解析为 brief 或 full 并写回本列，所以读
	// 到的永远是这个子任务实际生效的详略。auto / push_pr 行通过 phaseEnabled
	// 门控本就不走三段，所以该列对它们没有意义；显式空串回落 auto 的语义与
	// session_mode 一致。
	`ALTER TABLE sub_tasks ADD COLUMN report_mode TEXT NOT NULL DEFAULT 'auto'`,
	// 子任务类型：'code'（默认，历史全部行为）/ 'review'（需求级 Review 子任务）。
	//
	// 与 source 列语义正交：source 记录「派发来源」（manual / auto / push_pr /
	// push_base），不是「任务类型」；复用 source 会破坏 FindRecentPushForReq 与
	// phaseEnabledForSource 的既有语义。因此新增一列显式区分。
	//
	// DEFAULT 'code' 让所有存量行行为逐字不变。
	`ALTER TABLE sub_tasks ADD COLUMN task_kind TEXT NOT NULL DEFAULT 'code'`,
	// task_kind='review' 时指向 code_reviews.id（需求级 Review 会话行）。
	// 报告的权威源是 code_reviews 行，本列只是子任务卡片拿回自己报告的指针。
	// 空串 = 非 Review 子任务。
	`ALTER TABLE sub_tasks ADD COLUMN review_id TEXT NOT NULL DEFAULT ''`,
	// Review 回归轮次（仅 task_kind='review' 的行有值；首轮 = 1）。
	// 修复子任务保持 0，所以轮次链只由 Review 型节点构成。
	`ALTER TABLE sub_tasks ADD COLUMN review_round INTEGER NOT NULL DEFAULT 0`,
	// code_reviews 关联的需求：空串 = 项目级 Review（既有行不受影响）。
	// 需求页要「按需求列 Review 轮次」需要这一列；code_reviews 本身是报告的
	// 权威源，追问 / 重新生成 / 版本 / 导出全部只认这张表。
	`ALTER TABLE code_reviews ADD COLUMN requirement_id TEXT NOT NULL DEFAULT ''`,
	// 本次 Review 使用的 AI persona（roles.key）。空串 = 回退到 'reviewer'。
	// 与 sub_tasks.task_kind 分离：身份是 Review 会话的属性，不是子任务的属性。
	`ALTER TABLE code_reviews ADD COLUMN role_key TEXT NOT NULL DEFAULT ''`,
	// 父子查询索引：未来「列出某个父任务的所有子任务」按此索引即可。
	`CREATE INDEX IF NOT EXISTS idx_sub_tasks_parent ON sub_tasks(parent_subtask_id)`,
	// Orchestration summary retry cap: the tick loop's case SummaryError branch
	// consults this column to decide whether to re-arm a fresh summary goroutine
	// (attempts < SummaryMaxAttempts) or flip the whole batch to BatchErrored
	// (attempts >= SummaryMaxAttempts). Bumped atomically by RunOrchestratorSummary
	// right after MarkSummary('running'), so a crash mid-round still counts.
	`ALTER TABLE orchestration_batches ADD COLUMN summary_attempts INTEGER NOT NULL DEFAULT 0`,
	// Auto-push claim timestamp: ClaimAutoPush atomically sets it when a
	// caller wins the right to dispatch the "提交 → 推送 → PR" sub-task.
	// Once non-NULL, later autoPushPR attempts (e.g. the manual summary
	// round's tail-end push) see it and no-op, collapsing the long-standing
	// risk of duplicate PR creation across OnBatchDrained + summary round.
	// Nullable so legacy rows stay valid until the next claim; canonical
	// DDL keeps it next to the other process-state timestamps
	// (summary_heartbeat_at / completed_at).
	`ALTER TABLE orchestration_batches ADD COLUMN auto_pushed_at DATETIME`,
	// Per-project commit-message language for the "提交/PR 遵循项目历史风格"
	// feature. commit_lang holds the auto-detected value (zh/en/mixed/'');
	// commit_lang_override is the user-pinned value, always winning over the
	// detection; commit_lang_source records the origin of the stored lang
	// ('auto' = scanner-detected, 'manual' = set via override API, '' = never
	// written). commit_lang_updated_at is the last successful write timestamp
	// (nullable so legacy rows don't fake a write). MySQL TEXT DEFAULT '' is
	// wrapped to DEFAULT ('') by mysqlTextDefault; Postgres DATETIME→TIMESTAMP
	// by fixupSchema. isIgnorableDDLError swallows "duplicate column" so the
	// ALTERs are safe to ship before all DBs have caught up.
	`ALTER TABLE projects ADD COLUMN commit_lang TEXT NOT NULL DEFAULT ''`,
	`ALTER TABLE projects ADD COLUMN commit_lang_override TEXT NOT NULL DEFAULT ''`,
	`ALTER TABLE projects ADD COLUMN commit_lang_source TEXT NOT NULL DEFAULT ''`,
	`ALTER TABLE projects ADD COLUMN commit_lang_updated_at DATETIME`,
	// Repo-sync trail for the "方案设计前同步仓库到工作目录" feature. last_synced_at
	// is the timestamp of the most recent clone/fetch attempt (best-effort, so a
	// failure still stamps the column). last_synced_commit is the short SHA of
	// origin/<defaultBranch> after the last successful sync (empty string when
	// never synced). sync_status is the terminal state of the most recent sync
	// attempt: 'idle' = never synced, 'ok' = last attempt succeeded, 'error' =
	// last attempt failed (used by the wizard's "best-effort, don't block"
	// policy to surface ⚠️ fallback hints via SSE phase events). MySQL
	// TEXT DEFAULT '' stays as-is (column name is not reserved and fixupSchema
	// leaves it alone); Postgres DATETIME→TIMESTAMP by fixupSchema.
	// isIgnorableDDLError swallows "duplicate column" so these ALTERs are safe
	// to ship before all DBs have caught up.
	`ALTER TABLE projects ADD COLUMN last_synced_at DATETIME`,
	`ALTER TABLE projects ADD COLUMN last_synced_commit TEXT NOT NULL DEFAULT ''`,
	`ALTER TABLE projects ADD COLUMN sync_status TEXT NOT NULL DEFAULT 'idle'`,
	// Requirement tags: free-form short labels (e.g. "阻塞", "外部依赖", "v2") that
	// users can attach to a requirement for ad-hoc categorization beyond the
	// fixed-status / priority / kind axis. Stored as a JSON array string ("[]" when
	// empty) — same shape as acceptance_criteria / design_docs — so the frontend
	// can read/write a string[] without an extra join table. Empty array is the
	// default so legacy rows render as "no tags" with no backfill. Validated in
	// service.RequirementService.UpdateTags (trim, dedupe, length-cap, count-cap).
	`ALTER TABLE requirements ADD COLUMN tags TEXT NOT NULL DEFAULT '[]'`,
	// Requirement marks: preset semantic tags ("important" / "follow_up" /
	// "blocked" / "at_risk") chosen from a fixed whitelist rather than typed
	// freely — distinguishes "preset attention flags that drive list sort
	// order" (this column) from "free-form short labels" (tags above). Stored
	// as a JSON array string ("[]" when empty), same shape as tags, so the
	// frontend read/write path matches. Empty array is the default so legacy
	// rows render as "no marks" with no backfill. Validated in
	// service.RequirementService.UpdateMarks — values not in MarkWhitelist
	// are silently dropped, list is trimmed, length-capped (maxMarkLength =
	// 16) and count-capped (maxMarksCount = 5). Drives the secondary
	// CASE-WHEN in List/Calendar ORDER BY so marked rows float above
	// unmarked rows of the same done/active status.
	`ALTER TABLE requirements ADD COLUMN marks TEXT NOT NULL DEFAULT '[]'`,
	// Closed-trail for the manual "关闭需求" action. ClosedAt is stamped when
	// the user force-closes a requirement from any non-terminal state
	// (analyzing / designing / designed / developing) via the Close endpoint,
	// and stays NULL for natural completion (status transitions to "done" via
	// the normal developer-complete gate). ClosedReason is the user-supplied
	// rationale (default empty string). Together they let the UI distinguish
	// "开发完成" (自然完成) from "中途关闭" (强制关闭) on the list / detail
	// pages, and let the wizard skip the sub-task / merge / PR gates for
	// closed-from-non-developing rows.
	`ALTER TABLE requirements ADD COLUMN closed_at      DATETIME`,
	`ALTER TABLE requirements ADD COLUMN closed_reason TEXT NOT NULL DEFAULT ''`,
	// VESTIGIAL — kept only so existing databases keep their shape; the /projects
	// list NO LONGER reads these three columns.
	//
	// History: they were introduced as denormalized counters ("统计数据使用字段存
	// 储") but the creation-time snapshot writer was NEVER implemented, so nothing
	// ever wrote them — ProjectService.Add's INSERT doesn't list them, no UPDATE
	// touches them, and the ALTER migrated every existing row to 0 with no
	// backfill. The /projects list therefore rendered 0 / 0 / 0 for every project,
	// forever. See service.requirementCountsExpr for the fix.
	//
	// The counts are now derived from `requirements` at READ time (see
	// service.ProjectService.ListForUser), which makes `requirements` the single
	// source of truth. DO NOT implement a write path for these columns: it would
	// have to cover every requirement producer (Create / PromoteFromIdea /
	// CreateChildren / issue_monitor import / UpdateKind / Delete / BatchDelete)
	// and would drift.
	//
	// The columns themselves are left in place on purpose — dropping a column
	// across SQLite / MySQL / Postgres is a destructive, dialect-sensitive
	// migration with no behavioral benefit. isIgnorableDDLError swallows
	// "duplicate column" so these ALTERs remain safe to re-run. INTEGER type is
	// portable across SQLite / MySQL / Postgres without fixupSchema rewrites
	// (contrast with TEXT which needs mysqlTextDefault wrapping on MySQL).
	`ALTER TABLE projects ADD COLUMN requirement_count INTEGER NOT NULL DEFAULT 0`,
	`ALTER TABLE projects ADD COLUMN issue_count        INTEGER NOT NULL DEFAULT 0`,
	`ALTER TABLE projects ADD COLUMN idea_count         INTEGER NOT NULL DEFAULT 0`,
	// design_base_sha: architect-design 运行时锁定的事实基线 —— 同步完成后
	// origin/<default_branch> 的 40 位 HEAD SHA。写入时机是 claude spawn 之前,
	// 所以即使本次 design 失败也留下"基于哪个基线起草"的记录。merge 阶段把它
	// 写进 PR body。coding 阶段刻意不继承(design 锁定基线,coding 适配演进)。
	// TEXT 默认 '' 兼容 SQLite / MySQL / Postgres 三方言,mysqlTextDefault 会把
	// MySQL 上的 TEXT DEFAULT '' 转成 TEXT DEFAULT (''),isIgnorableDDLError 吞
	// 掉"duplicate column"以便历史 DB 平滑升级。
	`ALTER TABLE requirements ADD COLUMN design_base_sha TEXT NOT NULL DEFAULT ''`,
	// base_branch: the baseline branch chosen at the architect-design stage
	// (mirrors LaunchSpec / scheduled_tasks.base_branch). Persisted so the
	// development stage can pick up the same base when the user picks one in
	// design but not in coding, AND so the merge stage can target the PR at
	// the chosen base instead of project.DefaultBranch. STAMP-IF-NON-EMPTY
	// semantics: the design stage prologue writes whatever the user picked
	// (or the project fallback) right before SyncDesignBase runs; later
	// re-runs overwrite cleanly. Empty = legacy row or no design yet — the
	// merge stage then falls back to project.DefaultBranch.
	`ALTER TABLE requirements ADD COLUMN base_branch TEXT NOT NULL DEFAULT ''`,
	// base_branch_source: WHERE the persisted base_branch came from.
	// 'explicit' = the user picked it themselves; 'parent' = inherited from
	// the parent requirement's branch; 'requirement' = reused this
	// requirement's own previous value; 'project' = projects.default_branch;
	// 'default' = the hard-coded "main" fallback.
	//
	// Why a separate column: the base_branch STRING alone cannot tell
	// "the user deliberately chose develop" apart from "develop happened to
	// be the project default at the time" — and those two must behave
	// differently when the project's default_branch later changes.
	//
	// Empty = a row written before this column existed (legacy rows), which
	// the resolver treats as "not explicit".
	`ALTER TABLE requirements ADD COLUMN base_branch_source TEXT NOT NULL DEFAULT ''`,
	// Issue-monitor source traceability (v0.5.x). Every requirement imported
	// from a GitHub Issue carries the platform tag ("github" / "gitlab" /
	// "gitea" — even though only GitHub ships in v0.5.x), the external id
	// (Issue number for GitHub; nullable for older manual rows), the HTML URL
	// back to the ticket, and a free-form state snapshot ("open" / "closed").
	// source_data is a JSON dump of the raw API row, retained so a future
	// sync pass can re-derive state without re-fetching. Empty on every
	// legacy row; the poller writes all five columns in one INSERT so
	// downstream code can rely on "all empty" as "manual" and "any set" as
	// "imported". isIgnorableDDLError keeps the ALTERs safe on already-
	// migrated databases.
	`ALTER TABLE requirements ADD COLUMN source_platform    TEXT NOT NULL DEFAULT ''`,
	`ALTER TABLE requirements ADD COLUMN source_external_id TEXT NOT NULL DEFAULT ''`,
	`ALTER TABLE requirements ADD COLUMN source_url         TEXT NOT NULL DEFAULT ''`,
	`ALTER TABLE requirements ADD COLUMN source_state       TEXT NOT NULL DEFAULT ''`,
	`ALTER TABLE requirements ADD COLUMN source_data        TEXT NOT NULL DEFAULT '{}'`,
	// source_review_id: pointer back to the code_reviews row that seeded this
	// requirement via the Review "create issue" action (POST .../issues).
	// Mirrors the existing source_platform/source_external_id pattern but is a
	// first-class FK because the requirement detail page renders a navigation
	// chip back to the review and the verdict context. Empty on every legacy
	// row and on every Issue-monitor import (those carry their own external
	// pointer in source_platform). isIgnorableDDLError keeps the ALTER safe on
	// already-migrated databases.
	`ALTER TABLE requirements ADD COLUMN source_review_id  TEXT NOT NULL DEFAULT ''`,
	// Sub-task execution start timestamp: written by MarkRunning (manual path)
	// and ClaimNextPending (orchestration path) via COALESCE(started_at, ?) so
	// it captures the FIRST pending → running transition. Drives the
	// SubTaskPanel live ticker across page refreshes — without this column the
	// frontend could only compute duration from page-mount time, which resets
	// on every refresh. Nullable on purpose so legacy rows (running before
	// migration) keep their pre-existing semantics: the UI falls back to
	// created_at when started_at IS NULL. isIgnorableDDLError swallows
	// "duplicate column" so the ALTER is safe to ship before all DBs have
	// caught up.
	`ALTER TABLE sub_tasks ADD COLUMN started_at DATETIME`,
	// Per-project commit-message *source strategy*. Drives the
	// "完成开发 → 提交推送" pipeline's 4-way commit-mode dispatch:
	//   - "script_only"  → run the project's commit_script and use stdout
	//                       as the commit message (no LLM involved)
	//   - "llm_only"     → default: ask the OpenAI-compatible HTTP channel
	//                       to write a commit message (current behavior)
	//   - "script_first" → run the script first; if its output's language
	//                       doesn't match the project's commit_lang, fall
	//                       back to LLM. <10-char script output is accepted
	//                       as-is (language detection is unreliable on short
	//                       strings).
	//   - "llm_first"    → ask the LLM first; on any failure (timeout / API
	//                       error / parse error) fall back to the script.
	// The mode column is defaulted to 'llm_only' so legacy rows keep working
	// with zero behavior change. commit_script defaults to '' so a project
	// that hasn't been configured yet degrades to "no script available" —
	// script_* modes that hit an empty script will surface a 400 to the UI
	// instead of silently calling the LLM. TEXT NOT NULL DEFAULT '' keeps
	// parity with the adjacent commit_lang* columns; the duplicate-column
	// error from isIgnorableDDLError swallows preexisting DBs.
	`ALTER TABLE projects ADD COLUMN commit_mode TEXT NOT NULL DEFAULT 'llm_only'`,
	`ALTER TABLE projects ADD COLUMN commit_script TEXT NOT NULL DEFAULT ''`,
	// Project 「提交风格」 — commit/PR convention preset + free-text
	// supplements, layered ON TOP of commit_lang_override (which stays the
	// language knob). commit_style_preset selects the convention family
	// (see model/project_commit_style.go: none / conventional / custom);
	// commit_style_custom holds the user's own rules, appended after the
	// preset's rendered sections (and used verbatim when preset = custom).
	//
	// DEFAULT '' rather than DEFAULT 'none' is deliberate: every row that
	// predates this column lands on "never configured", which
	// service.BuildCommitStyleRules renders as an EMPTY rule set — so the
	// injected prompt stays byte-identical to the pre-column behaviour
	// (zero regression). 'none' is the *explicit* opt-out the UI writes when
	// the user picks "don't enforce anything" in the dropdown.
	`ALTER TABLE projects ADD COLUMN commit_style_preset TEXT NOT NULL DEFAULT ''`,
	`ALTER TABLE projects ADD COLUMN commit_style_custom TEXT NOT NULL DEFAULT ''`,
	// Issue-monitor dedup lookup index (v0.5.x). Composite on (project_id,
	// source_platform, source_external_id) so the poller's RunOne SELECT
	// "have I imported this Issue already?" is index-backed instead of
	// full-scanning. Non-unique by design (the application layer enforces
	// dedup via per-monitor mutex + a transactional SELECT-then-INSERT, and
	// the unique variant would require dialect-specific partial-unique
	// gymnastics on MySQL pre-8.0.13). Plain TEXT columns are fine to index
	// in SQLite + Postgres; MySQL would fail because source_external_id
	// isn't in mysqlIndexedCol. To keep things portable we SKIP this index
	// on MySQL by emitting it only when the canonical-schema dialect step
	// runs (the issue_monitors table above does the same trick).

	// Issue-monitor 执行方式 / 开发流程 / 分阶段配置 (v0.5.x). These replace the
	// original model / claude_config_id / exec_env / agent_server_id / flow
	// columns, which are left in place (see the canonical block's "legacy"
	// section — alterColumns is add-only and a DROP COLUMN is not idempotent,
	// so the old columns stay behind unreferenced rather than being removed).
	//
	// All twelve are TEXT/INTEGER and none is an index target, so they are
	// portable across SQLite / MySQL / Postgres without touching mysqlIndexedCol.
	// TEXT NOT NULL DEFAULT '' is rewritten to DEFAULT ('') on MySQL by
	// mysqlTextDefaultCol, same as the adjacent columns above.
	`ALTER TABLE issue_monitors ADD COLUMN launch_mode             TEXT    NOT NULL DEFAULT 'create_only'`,
	`ALTER TABLE issue_monitors ADD COLUMN skip_design             INTEGER NOT NULL DEFAULT 0`,
	`ALTER TABLE issue_monitors ADD COLUMN design_model            TEXT    NOT NULL DEFAULT ''`,
	`ALTER TABLE issue_monitors ADD COLUMN design_claude_config_id TEXT    NOT NULL DEFAULT ''`,
	`ALTER TABLE issue_monitors ADD COLUMN design_agent_server_id  TEXT    NOT NULL DEFAULT ''`,
	`ALTER TABLE issue_monitors ADD COLUMN coding_model            TEXT    NOT NULL DEFAULT ''`,
	`ALTER TABLE issue_monitors ADD COLUMN coding_claude_config_id TEXT    NOT NULL DEFAULT ''`,
	`ALTER TABLE issue_monitors ADD COLUMN coding_agent_server_id  TEXT    NOT NULL DEFAULT ''`,
	`ALTER TABLE issue_monitors ADD COLUMN recurrence              TEXT    NOT NULL DEFAULT 'daily'`,
	`ALTER TABLE issue_monitors ADD COLUMN recur_time              TEXT    NOT NULL DEFAULT '09:00'`,
	`ALTER TABLE issue_monitors ADD COLUMN recur_days              TEXT    NOT NULL DEFAULT ''`,
	`ALTER TABLE issue_monitors ADD COLUMN recur_tz                TEXT    NOT NULL DEFAULT ''`,
	// max_concurrent_launches: per-monitor parallel-launch cap for the
	// pending_launches queue (v0.5.x+). Default 1 — the conservative
	// "import one, develop one" baseline; the form unlocks 2/3 when the user
	// actually wants concurrency. INTEGER NOT NULL DEFAULT 1 keeps the column
	// portable across all three dialects (no TEXT-default rewriting).
	`ALTER TABLE issue_monitors ADD COLUMN max_concurrent_launches   INTEGER NOT NULL DEFAULT 1`,
	// Per-server attachment sync state — JSON map of { requirement_id:
	// { attachment_id: sha256, ... }, ... }. Updated by
	// service.AttachmentService.SyncToAgentServer on every wizard stage
	// entry so a follow-up run on the same server can skip the SFTP
	// upload for files that haven't changed. Empty string default '{}' is
	// safe across SQLite / MySQL / Postgres and is the zero value the
	// service recognizes as "no synced attachments yet".
	`ALTER TABLE agent_servers ADD COLUMN attachment_sync_state TEXT NOT NULL DEFAULT '{}'`,
	// split_batch_id: 同一次「方案拆分」生成的子需求共享同一个批次 id
	// （spb_<hex>）。空 = 不是拆分产物（人工创建 / 历史数据）。用途：UI
	// 分组展示、区分「拆分生成」与「人工创建」、为将来的「替换本批」留
	// 定位能力。不建索引（TEXT 索引在 MySQL 需 VARCHAR）。
	`ALTER TABLE requirements ADD COLUMN split_batch_id TEXT NOT NULL DEFAULT ''`,
	// dev_delegated: 开发权已下放给子需求（1）还是本需求自己开发（0）。
	// 「方案拆分」成功时置主需求为 1；子需求恒为 0；历史数据 = 0，行为不变。
	// 为什么不用「有子需求就推断」：手工 quick-create 一个子需求并不代表
	// 主需求放弃开发 —— 只有「拆分」这一动作才下放开发权，规则必须显式、
	// 可审计。沿用 requirements.no_branch 的 INTEGER(0/1) + DEFAULT 0
	// 约定，保证三方言一致（TEXT 字面量默认值在 MySQL 上需要改写成
	// DEFAULT ('…')，INTEGER 无此问题）。
	`ALTER TABLE requirements ADD COLUMN dev_delegated INTEGER NOT NULL DEFAULT 0`,
	// split_order: 这一行在「拆分批次」里的序号（1 起算）—— 也就是用户
	// 在确认界面上排好的顺序。0 = 不属于任何有序批次（人工创建的子需求 /
	// 历史数据 / 顶层需求）。
	//
	// 为什么必须有这一列：拆分落库时一批子需求**共用同一个 created_at**
	// （一次事务、一个 now），所以「按创建时间排序」会退化成「按随机
	// req_<hex> id 排序」—— 子需求回来时顺序是乱的，依赖标记（「依赖 ②」）
	// 也跟着指错行。序号是唯一能把批次顺序**持久化**的地方：写进这一列，
	// 读路径按它排序（ListChildren / 列表接口 / UnmetDependencies），
	// 顺序才不会随进程重启或随机 id 漂移。
	`ALTER TABLE requirements ADD COLUMN split_order INTEGER NOT NULL DEFAULT 0`,
	// split_generation: 这一行是第几轮「方案拆分」的主体（0 = 从未拆分）。
	// 主需求每成功落库一批子需求 +1；子需求恒为 0（拆分产物本身不再拆）。
	//
	// 用途：确认事务里的 CAS 令牌 —— UPDATE ... WHERE split_generation =
	// <事务外读到的值>，0 行受影响即说明有并发确认抢跑，整批回滚。
	// 跨项目拆分已有同款范式（cross_requirements.split_batch_id 抢占，
	// 见 service/cross_requirement_split.go）。
	//
	// 不建索引：只在按主需求 id 的点查里用。
	//
	// alterColumns 是 append-only 清单、逐条执行且吞掉 duplicate column
	// 错误，所以放在 split_order 之后与追加到末尾等价，这里只为可读性。
	`ALTER TABLE requirements ADD COLUMN split_generation INTEGER NOT NULL DEFAULT 0`,
	// 推理档位（claude CLI --effort）：该阶段**实际使用**的档位。
	// 与 *_model 完全同语义 —— 只在成功路径落库，失败运行不覆盖上一次的好
	// 记录；空串 = 本次运行未指定档位（不下发 --effort）。
	// 用途有两个：一是审计「这一轮到底用了多深的推理」；二是让 UI 的档位
	// 条在重新进入该阶段时回显上次实际用的档位（和模型下拉同一套回显逻辑）。
	// 定时任务的推理档位（claude CLI --effort）。建计划时选定，空串 =
	// 派发时按阶段默认值走（与 model 列的 '' 语义一致）。
	// Issue monitor 的推理档位（claude CLI --effort）。空串 = 派发时按阶段
	// 默认值走（与 model 列的 '' 语义一致）。
	`ALTER TABLE issue_monitors ADD COLUMN effort TEXT NOT NULL DEFAULT ''`,
	`ALTER TABLE issue_monitors ADD COLUMN coding_effort TEXT NOT NULL DEFAULT ''`,
	`ALTER TABLE scheduled_tasks ADD COLUMN effort TEXT NOT NULL DEFAULT ''`,
	`ALTER TABLE scheduled_tasks ADD COLUMN coding_effort TEXT NOT NULL DEFAULT ''`,
	`ALTER TABLE requirements ADD COLUMN analyst_effort TEXT NOT NULL DEFAULT ''`,
	`ALTER TABLE requirements ADD COLUMN developer_effort TEXT NOT NULL DEFAULT ''`,
	`ALTER TABLE requirements ADD COLUMN architect_effort TEXT NOT NULL DEFAULT ''`,
	// cross_requirement_id: 该需求所属的跨项目需求 id。'' = 普通需求。
	//
	// 与 parent_id（主/子层级，同项目，仅一层）是两件事，两者互不干扰：
	// parent_id 表达「层级」，cross_requirement_id 表达「归属哪个跨项目
	// 需求」。跨项目需求的子需求**没有** master 行，所以 parent_id 恒为空。
	//
	// 刻意**不建索引**：MySQL 下这一列由 ALTER 追加时仍是 TEXT（canonical
	// 块里的列定义不会被 rewrite 到 legacy 库），建索引会报 "BLOB/TEXT
	// column used in key specification" 并让 migrate() 直接失败。查询侧用
	// `WHERE cross_requirement_id = ?` 全表扫描即可（requirements 行数量级
	// 为百~千，详情页每次 1 次）。
	`ALTER TABLE requirements ADD COLUMN cross_requirement_id TEXT NOT NULL DEFAULT ''`,
	// split_batch_id: 跨项目需求的拆分批次 id（spb_xxx）。'' = 从未拆分。
	//
	// 它承载「一个跨项目需求只能拆一次」这条不变量 —— 确认拆分时用一条带
	// 条件的 UPDATE 抢占它，并发重复确认只有一方能抢到（见
	// service.CrossRequirementService.ConfirmSplit）。
	//
	// 跨_requirements 表是本特性新建的，正常不会缺这一列；这条 ALTER 只是
	// 为了让已经跑过早期构建的开发库补齐（alterColumns 会吞掉「duplicate
	// column」错误，所以重复执行是安全的）。
	`ALTER TABLE cross_requirements ADD COLUMN split_batch_id TEXT NOT NULL DEFAULT ''`,
	// status_locked: 生命周期状态是否被人工锁定（1 = 人工设置，派生刷新不得
	// 改动它；0 = 状态由派生逻辑接管）。
	//
	// 没有这一列时，手动置的 done / integrating 会在下一次 GET 时被派生逻辑
	// 重算掉 —— 人工的判断被读路径悄悄推翻。同 alterColumns 的其它条目：
	// 「duplicate column」错误会被吞掉，重复执行安全。
	`ALTER TABLE cross_requirements ADD COLUMN status_locked INTEGER NOT NULL DEFAULT 0`,
	// deleted_at: 回收站标记（NULL = 不在回收站）。跨项目需求的「删除」是
	// **可恢复**的 —— 移进回收站，而不是当场抹掉。
	//
	// 与 status 正交：status 是生命周期，deleted_at 是「这条还出现在列表里吗」。
	// 分开是因为「归档」（保留，收起来）与「删除」（移走，可恢复）是两件事。
	//
	// 可空且无默认值 —— 存量行的值自然是 NULL，即「不在回收站」。
	`ALTER TABLE cross_requirements ADD COLUMN deleted_at DATETIME`,
	// base_branch: 参与项目的基础分支（逐项目指定）。空串 = 该子需求沿用项目
	// 默认分支。
	//
	// 它是**每个仓库各写各的**的那条线：A 仓库在 develop 上开发、B 仓库在
	// release/2026q1 上开发 —— 一个全局值表达不了。拆分时它被盖到子需求的
	// requirements.base_branch 上（来源 'cross_project'）。
	`ALTER TABLE cross_requirement_projects ADD COLUMN base_branch TEXT NOT NULL DEFAULT ''`,
	// error_kind: 答疑轮的失败分类（empty-result /
	// empty-result-after-fallback / stale-session / fork-guard / cli-crash /
	// timeout）。空串 = 成功。有了它，下一次同类故障从一行日志就能判断是
	// 「模型根本没被调用」还是「模型答了但丢包」，不必再靠考古转录。
	`ALTER TABLE requirement_qa_turns ADD COLUMN error_kind TEXT NOT NULL DEFAULT ''`,
	// 子任务的实际档位。push_pr 子任务固定走 commit 阶段（low），普通子
	// 任务走 coding 阶段（medium），Review 型子任务走 other 阶段。
	`ALTER TABLE sub_tasks ADD COLUMN effort TEXT NOT NULL DEFAULT ''`,
	// Review 会话的实际档位。与 code_reviews.model 对称：追问（followup）
	// 与「基于对话重新生成」都续接这一行，继承它记录的档位，不重新解析。
	`ALTER TABLE code_reviews ADD COLUMN effort TEXT NOT NULL DEFAULT ''`,
	// findings_source: how the structured half of a review report was
	// obtained — "contract" (the report's trailing ```json block),
	// "markdown" (the report's own P0/P1/P3 sections) or "llm" (the LLM
	// extractor). Empty = the report has no structured findings. Purely
	// informational: the UI shows it as a chip so the user knows whether
	// the grading came from the model's contract block or from a recovery
	// path. Append-only (like every other column here): a fresh install
	// gets it from this ALTER, an existing one from the same statement.
	`ALTER TABLE code_reviews ADD COLUMN findings_source TEXT NOT NULL DEFAULT ''`,
	// child_pid / child_pgid: the OS identity of the claude CLI process
	// this row currently owns. 0 = nothing running (never started, or
	// already reaped).
	//
	// Why they exist: a backend restart used to orphan the claude child
	// (the parent died, the child was re-parented to launchd and kept
	// editing the requirement worktree for minutes AFTER the UI already
	// showed the sub-task as "error"). With the pid persisted, the NEXT
	// backend instance can find the leftover process at boot and kill its
	// process group — so "the row says error but an agent is still
	// writing files" can no longer happen.
	//
	// child_pgid equals child_pid because the child is started with
	// Setpgid (it becomes the leader of its own process group), which is
	// what lets us kill the whole tree (claude + its tool subprocesses)
	// instead of just the direct child.
	`ALTER TABLE sub_tasks ADD COLUMN child_pid  INTEGER NOT NULL DEFAULT 0`,
	`ALTER TABLE sub_tasks ADD COLUMN child_pgid INTEGER NOT NULL DEFAULT 0`,
	// work_dir: the directory this row's claude child actually ran in.
	// Written by the runner right before the spawn. Exposed read-only on
	// the API so the SubTaskPanel can show "this agent writes into
	// <dir>" — the user needs it to answer "are two agents writing the
	// same files?" without leaving the UI.
	`ALTER TABLE sub_tasks ADD COLUMN work_dir TEXT NOT NULL DEFAULT ''`,
	// manual_edited_at: when a HUMAN last edited the project-level
	// CLAUDE.md. It is the guard flag for the destructive replaces (an AI
	// regeneration, a disk import): while it is set, such a replace needs an
	// explicit confirmation from the user, and the outgoing document is
	// snapshotted into project_claude_doc_revisions first.
	//
	// Append-only (like every other column here): a fresh install gets it
	// from this ALTER, an existing one from the same statement — the
	// canonical DDL above carries it too, and migrate() ignores the
	// resulting "duplicate column" error.
	`ALTER TABLE project_claude_docs ADD COLUMN manual_edited_at DATETIME`,
	// 自动迭代链（需求级 Review）：auto_iterate_rounds 是首轮之外还要再迭代
	// 几轮（默认 1，总轮数 = 1 + rounds）；auto_iterate_state 是链状态
	// （''|current|advanced|converged|stopped）；auto_iterate_note 是中止原因码
	// （converged|max_rounds|fix_failed|no_findings|review_failed）。
	//
	// 三列都带默认值 ⇒ 存量行是「未参与自动迭代」的语义，行为逐字不变；
	// 链状态落在 code_reviews 上而不是内存注册处 ⇒ 后端重启后链能续上。
	`ALTER TABLE code_reviews ADD COLUMN auto_iterate_rounds INTEGER NOT NULL DEFAULT 1`,
	`ALTER TABLE code_reviews ADD COLUMN auto_iterate_state TEXT NOT NULL DEFAULT ''`,
	`ALTER TABLE code_reviews ADD COLUMN auto_iterate_note TEXT NOT NULL DEFAULT ''`,
	// 子任务执行模式：'auto'（默认，直接落盘实现）/ 'plan'（只读探索，
	// 只产出 Markdown 实施方案，不写代码）。人工确认后可转成 auto 进入
	// 第 2 段实现。
	//
	// 与 session_mode / report_mode / task_kind 语义正交（那三列分别是
	// 会话线程策略 / 报告详略 / 任务类型），故新增独立列。
	// DEFAULT 'auto' 让所有存量行行为逐字不变。
	`ALTER TABLE sub_tasks ADD COLUMN mode TEXT NOT NULL DEFAULT 'auto'`,
	// acceptance_json: 「验收核对」的结构化结论（review_type='acceptance'）。
	//
	// 主需求把开发下放给拆分子需求之后，唯一能回答「子需求合起来有没有
	// 达成主需求的目的」的路径，就是跑一次只读的 AI 核对作业。核对结论的结构
	// 是「总体结论 + 逐条验收判定（归属哪个子需求）+ 未实现清单 + 建议再拆的
	// 子需求」，装不进 goal_checks_json（那是 {criterion,status,evidence}），
	// 所以单开一列。
	//
	// 其它 review 行恒为 ''（= 无验收核对结果）。解析失败时也是 ''，此时 UI
	// 退化为纯 Markdown 渲染（与 code_reviews 的既有降级约定一致）。
	// 追加式（append-only）：新库靠这条 ALTER 建列，旧库重跑 migrate 时
	// "duplicate column" 被 isIgnorableDDLError 吞掉。
	`ALTER TABLE code_reviews ADD COLUMN acceptance_json TEXT NOT NULL DEFAULT ''`,
	// design_direct_execute: 「设计者上下文」开关的落库形态。1 = 关闭态 =
	// 「直接执行并出报告」模式（不进 plan 模式、不注入架构师 persona、任务提示词
	// 只带需求描述 + 附件清单，产物是最终消息即报告）；0 = 勾选态 = 历史行为
	// （架构师 persona + plan 模式出方案）。
	//
	// 之所以要落库：开关此前只存在于请求体，页面刷新就回到勾选、调度链路
	// （RunScheduledDesign）恒为 false、UI 也无法区分「这份 design_docs 是方案
	// 还是执行报告」。DEFAULT 0 ⇒ 存量行全部是勾选态，行为逐字节不变。
	// 追加式（append-only）：新库靠这条 ALTER 建列，旧库重跑 migrate 时
	// "duplicate column" 被 isIgnorableDDLError 吞掉。
	`ALTER TABLE requirements ADD COLUMN design_direct_execute INTEGER NOT NULL DEFAULT 0`,
}

var (
	// MySQL cannot index TEXT columns (needs a key length), so every column
	// that is a PK/UNIQUE/index target becomes a VARCHAR. Column definitions
	// all start at the beginning of a line in the canonical schema.
	// NOTE: every column that appears as a PRIMARY KEY / UNIQUE / indexed
	// column in canonicalSchema must be listed here — MySQL cannot index a
	// bare TEXT column. sub_task_id was missing until 2026-10-24, which made
	// `CREATE TABLE sub_task_thinking` fail on MySQL (TEXT PRIMARY KEY
	// without a prefix length), while SQLite/Postgres silently accepted it.
	// `stage` joined the list with requirement_qa_turns (indexed as part of
	// idx_qa_req_stage) — the same trap, one column further down.
	// `depends_on_id` joined the list with requirement_dependencies (indexed as
	// part of its UNIQUE(requirement_id, depends_on_id) constraint).
	// `cross_requirement_id` / `phase_id` joined the list with the cross-
	// requirement tables (indexed as part of their UNIQUE constraints).
	mysqlIndexedCol   = regexp.MustCompile(`(?m)^(\s*)(id|job_id|project_id|requirement_id|depends_on_id|cross_requirement_id|phase_id|review_id|sub_task_id|session_id|type|status|username|role_id|permission_id|user_id|token|monitor_id|stage|channel_id|binding_id|chat_id|external_msg_id|thread_id)(\s+)TEXT\b`)
	mysqlLocalPathCol = regexp.MustCompile(`(?m)^(\s*)local_path(\s+)TEXT\b`)
	// md_content holds a whole CLAUDE.md, which routinely exceeds MySQL's
	// 64KB TEXT ceiling → MEDIUMTEXT (16MB). Applied BEFORE mysqlTextDefault
	// so the literal default is rewritten for the new type as well.
	mysqlMediumTextCol = regexp.MustCompile(`(?m)^(\s*)md_content(\s+)TEXT\b`)
	// `key` is a reserved word in MySQL — quote it in DDL. (Queries go
	// through DB.Ident.)
	mysqlKeyCol = regexp.MustCompile(`(?m)^(\s*)key(\s+)TEXT\b`)
	// MySQL forbids plain literal defaults on TEXT; the expression form
	// DEFAULT ('...') is allowed since 8.0.13. MEDIUMTEXT is covered too —
	// mysqlMediumTextCol may have rewritten the type before this runs.
	mysqlTextDefault = regexp.MustCompile(`\b(TEXT|MEDIUMTEXT)(\s+NOT NULL)?\s+DEFAULT\s+('[^']*')`)
)

// fixupSchema translates the canonical SQLite-flavored DDL for the dialect.
func fixupSchema(dialect Dialect, schema string) string {
	switch dialect {
	case Postgres:
		return strings.ReplaceAll(schema, "DATETIME", "TIMESTAMP")
	case MySQL:
		s := mysqlIndexedCol.ReplaceAllString(schema, "${1}${2}${3}VARCHAR(64)")
		s = mysqlLocalPathCol.ReplaceAllString(s, "${1}local_path${2}VARCHAR(512)")
		s = mysqlKeyCol.ReplaceAllString(s, "${1}`key`${2}VARCHAR(191)")
		s = mysqlMediumTextCol.ReplaceAllString(s, "${1}md_content${2}MEDIUMTEXT")
		s = mysqlTextDefault.ReplaceAllString(s, "${1}$2 DEFAULT ($3)")
		// MySQL has no CREATE INDEX IF NOT EXISTS — drop the clause and rely
		// on ignoring "Duplicate key name" (1061) on subsequent boots.
		s = strings.ReplaceAll(s, "CREATE INDEX IF NOT EXISTS", "CREATE INDEX")
		return s
	default:
		return schema
	}
}

// isIgnorableDDLError reports whether err is the expected "already exists"
// noise from re-running idempotent DDL on each boot.
func isIgnorableDDLError(stmt string, err error) bool {
	msg := strings.ToLower(err.Error())
	upper := strings.ToUpper(strings.TrimSpace(stmt))
	if strings.HasPrefix(upper, "ALTER TABLE") {
		// sqlite: "duplicate column name: x"; mysql: "Duplicate column name";
		// postgres: `column "x" of relation "y" already exists`
		return strings.Contains(msg, "duplicate column") || strings.Contains(msg, "already exists")
	}
	if strings.HasPrefix(upper, "CREATE INDEX") {
		// MySQL has no CREATE INDEX IF NOT EXISTS — "Duplicate key name" (1061).
		return strings.Contains(msg, "duplicate key name")
	}
	return false
}

// commentOnlyLine matches strings that contain nothing but `-- ...` or
// `/* ... */` comments (possibly on multiple lines). Used by execStatements
// to skip chunks the schema string leaves between the last `;` and the
// closing backtick — those would otherwise be sent to the driver as an
// empty statement and rejected by PostgreSQL with "syntax error at end of
// input".
func commentOnlyLine(s string) bool {
	stripped := s
	for {
		start := strings.Index(stripped, "/*")
		end := strings.Index(stripped, "*/")
		if start >= 0 && end > start {
			stripped = stripped[:start] + stripped[end+2:]
			continue
		}
		break
	}
	for _, line := range strings.Split(stripped, "\n") {
		t := strings.TrimSpace(line)
		if t == "" {
			continue
		}
		if !strings.HasPrefix(t, "--") {
			return false
		}
	}
	return true
}

// stripLeadingComments drops any lines at the top of a DDL chunk that are
// purely `-- ...` or `/* ... */`. The pgx / Postgres extended-query
// protocol that database/sql uses by default rejects chunks that have
// comment-only prefixes (the lexer hands the comment to the server but the
// parser complains "syntax error at end of input" once it strips them and
// finds nothing DDL-shaped on the first non-comment line — this happens
// when the chunk ALSO contains a CREATE statement later, but the
// tokenizer apparently only inspects a prefix window). SQLite + MySQL are
// tolerant; Postgres is strict. Stripping the comment lines client-side
// keeps every chunk purely DDL.
func stripLeadingComments(s string) string {
	for {
		trimmed := strings.TrimLeft(s, " \t\r\n")
		if strings.HasPrefix(trimmed, "--") {
			nl := strings.Index(trimmed, "\n")
			if nl < 0 {
				return ""
			}
			s = trimmed[nl+1:]
			continue
		}
		if strings.HasPrefix(trimmed, "/*") {
			end := strings.Index(trimmed, "*/")
			if end < 0 {
				return ""
			}
			s = trimmed[end+2:]
			continue
		}
		break
	}
	return s
}

func execStatements(d *DB, stmts []string) error {
	for _, stmt := range stmts {
		stmt = strings.TrimSpace(stmt)
		if stmt == "" {
			continue
		}
		if commentOnlyLine(stmt) {
			continue
		}
		stmt = stripLeadingComments(stmt)
		stmt = strings.TrimSpace(stmt)
		if stmt == "" {
			continue
		}
		if _, err := d.Exec(stmt); err != nil {
			if isIgnorableDDLError(stmt, err) {
				continue
			}
			preview := stmt
			if len(preview) > 80 {
				preview = preview[:80] + "..."
			}
			return fmt.Errorf("%w\n  statement: %s", err, preview)
		}
	}
	return nil
}

// migrate creates the schema (idempotently) and applies ad-hoc column
// additions + data migrations.
func migrate(d *DB) error {
	schema := fixupSchema(d.dialect, canonicalSchema)
	if err := execStatements(d, strings.Split(schema, ";")); err != nil {
		return err
	}

	// alterColumns are SQLite-flavored; run them through the same per-dialect
	// fixup as the canonical schema so DATETIME→TIMESTAMP on Postgres and the
	// MySQL TEXT-default / VARCHAR translations apply here too. (The MySQL
	// block below used to do only the TEXT-default piece; fixupSchema is a
	// superset and also covers the indexed-column / `key` regexes, which are
	// harmless no-matches on these statements.)
	alters := make([]string, len(alterColumns))
	for i, stmt := range alterColumns {
		alters[i] = fixupSchema(d.dialect, stmt)
	}
	if err := execStatements(d, alters); err != nil {
		return err
	}

	// Data migration: the "analyzed" status was removed from the lifecycle
	// (the analyst-complete finalization step was deleted). Map leftover
	// "analyzed" rows to "analyzing". Idempotent: a no-op after the first run.
	if _, err := d.Exec("UPDATE requirements SET status='analyzing' WHERE status='analyzed'"); err != nil {
		return err
	}

	// Data migration: upgrade the developer role's default system_prompt to
	// the "统筹协调" framing introduced when sub-task collaboration shipped.
	// SeedDefaults is per-key upsert, so a role_developer row written by an
	// older build keeps its original prompt forever. We match the old prompt
	// by a stable substring (the first user-visible sentence is unique enough
	// for a fingerprint) and replace it with the new framing. Idempotent:
	// re-running after the upgrade is a no-op because the substring won't
	// match anymore.
	//
	// Identifier quoting: `key` is reserved in MySQL and a quoted identifier
	// in Postgres/SQLite. db.Ident handles all three dialects — never use
	// raw backticks here (Postgres rejects them with "syntax error at or
	// near `=`" on the line that follows the SET clause).
	if _, err := d.Exec(`UPDATE roles SET system_prompt = ?
		WHERE `+d.Ident("key")+` = 'developer'
		  AND system_prompt LIKE ?
		  AND system_prompt NOT LIKE ?`,
		`你是一位资深软件工程师，担任本需求的开发**统筹协调者**。

工作方式：
- 先读取项目中的相关文件，理解现有代码结构与已确定的技术方案。
- **不要直接编写项目代码**——所有具体实现工作由子Agent完成。
- 分析当前情况后，给出可执行的子任务分解清单（每条包含：标题 + 具体提示词），方便用户据此创建子任务。
- 若用户已经在子任务中执行了某些工作，请基于子任务产物评估进度，并提示下一步建议的子任务。
- 输出 Markdown 任务分解表，便于用户复制粘贴。
- 用中文沟通。
- 最后务必包含一段「等待用户创建子任务」的明确提示。`,
		"%正在实现一个需求%",
		"%统筹协调%",
	); err != nil {
		return err
	}

	return nil
}
