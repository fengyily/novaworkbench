package main

import (
	"context"
	"flag"
	"fmt"
	"log"
	"net/http"
	"os"
	"os/signal"
	"runtime"
	"strconv"
	"strings"
	"syscall"
	"time"
	// Embed the IANA timezone database into the binary. The build is
	// CGO_ENABLED=0 single-binary and may run in a scratch container with no
	// system tzdata, so time.LoadLocation(tz) — used by the recurring
	// scheduled-task NextRunAt computation — would otherwise fail. This
	// makes every IANA zone name resolvable regardless of the host.
	_ "time/tzdata"

	"github.com/novaworkbench/backend/internal/db"
	"github.com/novaworkbench/backend/internal/handler"
	"github.com/novaworkbench/backend/internal/llm"
	"github.com/novaworkbench/backend/internal/middleware"
	"github.com/novaworkbench/backend/internal/model"
	"github.com/novaworkbench/backend/internal/preflight"
	"github.com/novaworkbench/backend/internal/scheduler"
	"github.com/novaworkbench/backend/internal/secret"
	"github.com/novaworkbench/backend/internal/service"
	"github.com/novaworkbench/backend/internal/servicemgr"
	"github.com/novaworkbench/backend/internal/store"
	"github.com/novaworkbench/backend/web"
)

func main() {
	log.SetFlags(log.LstdFlags | log.Lshortfile)

	// Subcommand interception. Must run BEFORE flag.Parse() so the server's
	// own flags (-migrate / -port) keep their familiar shape; install,
	// uninstall, and version each carry their own flag.FlagSet internally so
	// they never collide with the server's flags.
	if len(os.Args) > 1 {
		switch os.Args[1] {
		case "install":
			if err := servicemgr.RunInstall(os.Args[2:]); err != nil {
				log.Fatalf("nova install: %v", err)
			}
			return
		case "uninstall":
			if err := servicemgr.RunUninstall(os.Args[2:]); err != nil {
				log.Fatalf("nova uninstall: %v", err)
			}
			return
		case "version":
			servicemgr.RunVersion()
			return
		}
	}

	migrateFlag := flag.Bool("migrate", false,
		"one-shot data migration: copy all data from a SQLite file into the configured target database (NOVA_DB_DRIVER/NOVA_DB_DSN or dbconfig.json), then exit")
	fromFlag := flag.String("from", db.DefaultSQLitePath,
		"SQLite source path for -migrate")
	portFlag := flag.String("port", "",
		"HTTP listen port (overrides NOVA_PORT; default 9527). Example: -port 9000")
	flag.Parse()

	if *migrateFlag {
		runMigration(*fromFlag)
		return
	}

	log.Println("NovaWorkbench Backend starting...")

	// Database — driver from env > ~/.novaworkbench/dbconfig.json > sqlite default.
	cfg := db.LoadConfig()
	database, err := db.Init(cfg)
	if err != nil {
		log.Fatalf("Failed to initialize database: %v", err)
	}
	defer database.Close()

	// Load (or generate) the master encryption key used by internal/secret to
	// seal Agent-server credentials. Failure here is fatal — there is no
	// recoverable mode for a missing master key, and silently degrading to
	// plaintext storage would defeat the whole feature.
	if err := secret.Init(); err != nil {
		log.Fatalf("Failed to initialize secret store: %v", err)
	}
	log.Printf("[secret] master key loaded from %s", secret.KeyPath())

	// Services
	platformSvc := service.NewPlatformTokenService(database)
	gitCredSvc := service.NewGitCredentialService(database)
	projectSvc := service.NewProjectService(database, platformSvc, gitCredSvc)
	// Inject the credential service into the handler package so the
	// package-level gitCredentialEnv / gitCredentialEnvForProject helpers
	// (used by sub-task runner, auto-push PR, and worktree sync) can resolve
	// project → platform token lookups without each caller holding the
	// service directly.
	handler.SetGitCredentialService(gitCredSvc)
	memorySvc := service.NewMemoryService(database)
	knowledgeSvc := service.NewKnowledgeService(database)
	// reportArchiveSvc must be constructed BEFORE reqSvc / subTaskSvc so it
	// can be injected into their constructors — Delete / DeleteByIDs use it
	// to clean up the knowledge table when a requirement or sub-task row is
	// removed.
	reportArchiveSvc := service.NewReportArchiveService(database)
	reqSvc := service.NewRequirementService(database, reportArchiveSvc)
	roleSvc := service.NewRoleService(database)
	settingSvc := service.NewSettingService(database)
	// Restore the UI-configured Agent Server work root (env still wins).
	if v, err := settingSvc.Get(service.SettingAgentWorktreeRoot); err == nil {
		if root, nerr := handler.NormalizeAgentWorktreeRoot(v); nerr == nil {
			handler.SetAgentWorktreeRootSetting(root)
		}
	}
	reportSvc := service.NewReportService(database)
	jobLogSvc := service.NewJobLogService(database)
	usageSvc := service.NewUsageService(database)
	aclSvc := service.NewACLService(database)
	skillSvc := service.NewSkillService(database)
	agentSvrSvc := service.NewAgentServerService(database)
	subTaskSvc := service.NewSubTaskService(database, reportArchiveSvc)
	subTaskEvents := service.NewSubTaskEventHub()
	subTaskSvc.SetEvents(subTaskEvents)
	log.Printf("[sub-task-event] hub initialized")
	schedSvc := service.NewScheduledTaskService(database)

	// Seed built-in roles on first run (idempotent).
	if err := roleSvc.SeedDefaults(); err != nil {
		log.Printf("[main] role seed: %v", err)
	}
	// Migrate the developer role prompt on upgrade: existing databases whose
	// developer role still carries the pre-sub-task-collaboration "执行者"
	// persona get rewritten to the new "统筹协调者" persona so the start-coding
	// turn actually emits a task breakdown (without this, users who upgraded
	// would still see Claude write code directly because SeedDefaults leaves
	// existing rows alone). MigrateDeveloperRole is a no-op when the row
	// already carries the new prompt or was genuinely user-customized.
	if migrated, err := roleSvc.MigrateDeveloperRole(); err != nil {
		log.Printf("[main] developer role migrate: %v", err)
	} else if migrated {
		log.Println("[main] developer role prompt 已升级到「统筹协调者」版本")
	}
	// Second-generation upgrade: v2 coordinator prompt (text JSON block) →
	// v3 (Write tool writes subtasks.json; backend captures the structured
	// tool_use). Same idempotent, per-boot style as MigrateDeveloperRole.
	if migrated, err := roleSvc.MigrateDeveloperRoleWriteChannel(); err != nil {
		log.Printf("[main] developer role write-channel migrate: %v", err)
	} else if migrated {
		log.Println("[main] developer role prompt 已升级到「Write 工具提交拆分」版本")
	}
	// Upgrade the executor role prompt to the "直接落地实现" persona. Same
	// substring-fingerprint + idempotent pattern as MigrateDeveloperRole: the
	// existing row's prompt is rewritten only when it still carries the old
	// "严禁拆任务" signature; user-customized prompts are left alone (settings
	// page reset button is the supported opt-in for those).
	if migrated, err := roleSvc.MigrateExecutorRole(); err != nil {
		log.Printf("[main] executor role migrate: %v", err)
	} else if migrated {
		log.Println("[main] executor role prompt 已升级到「直接落地实现」版本")
	}
	// Upgrade the architect role prompt to the template-driven persona (需求/
	// 项目上下文/输出要求/工作方式约束). Same fingerprint + idempotent pattern.
	if migrated, err := roleSvc.MigrateArchitectRole(); err != nil {
		log.Printf("[main] architect role migrate: %v", err)
	} else if migrated {
		log.Println("[main] architect role prompt 已升级到「模板驱动」版本")
	}

	// SINGLE-INSTANCE REGISTRATION.
	//
	// Two backends pointed at the same database each ran their own scheduler
	// tick and their own in-memory JobStore, so the same orchestration batch
	// was dispatched twice (two claude processes for one sub-task) and a Stop
	// request could not reach the process owned by the other instance.
	//
	// The registration + heartbeat elects ONE dispatcher; the others stand by.
	// The lease is fail-safe in the "keep working" direction: a lease read
	// failure dispatches anyway (a stopped scheduler is worse than a
	// duplicated one).
	instanceSvc := service.NewBackendInstanceService(database)
	instanceID, err := instanceSvc.StartHeartbeat("")
	if err != nil {
		log.Printf("[main] backend instance registration failed: %v (dispatch lease disabled)", err)
	} else {
		log.Printf("[main] backend instance registered: id=%s", instanceID)
		defer instanceSvc.Stop()
	}

	// Sub-task execution is driven by in-memory goroutines — a restart leaves
	// running/pending rows orphaned (eternal spinner in the UI). Recover them
	// to error so the user re-dispatches via 重新拆分.
	if n, err := subTaskSvc.RecoverInterrupted(); err != nil {
		log.Printf("[main] sub-task orphan recovery: %v", err)
	} else if n > 0 {
		log.Printf("[main] 回收了 %d 个因服务重启而中断的子任务", n)
	}

	// Kill the claude processes that outlived the PREVIOUS backend.
	//
	// A claude child runs in its own process group, so it does NOT die with
	// a backend that was SIGKILLed — it is re-parented to launchd and keeps
	// editing the requirement's worktree for minutes after the UI already
	// showed the sub-task as "error". The user then saw an agent "repeatedly
	// answering" because two processes (the orphan + a freshly dispatched
	// one) were writing to the same tree.
	//
	// The child's pid was persisted per row (sub_tasks.child_pid), so the
	// new instance can find it. The kill is identity-checked (the command
	// line must still look like our claude CLI) because pids get recycled.
	if n, err := subTaskSvc.ReapOrphanChildren(); err != nil {
		log.Printf("[main] orphan agent reaper: %v", err)
	} else if n > 0 {
		log.Printf("[main] 回收了 %d 个遗留的 Agent 进程", n)
	}


	// Seed the RBAC catalog (permissions / roles / bindings) and a default
	// admin account on first run. The default admin password is printed once
	// so the first login can bootstrap user/project assignment.
	if pw, err := aclSvc.SeedDefaults(); err != nil {
		log.Printf("[main] acl seed: %v", err)
	} else if pw != "" {
		log.Printf("[acl] default admin account created — username: admin  password: %s  (change it after first login)", pw)
	}

	// Claude CLI configurations (multi-config). Constructed before the gateway
	// so it can serve as the ClaudeEnvProvider. MigrateLegacy is one-way +
	// idempotent: it seeds a single active "默认配置" from the legacy settings
	// keys the first time the new table is empty.
	claudeCfgSvc := service.NewClaudeConfigService(database)
	if err := claudeCfgSvc.MigrateLegacy(); err != nil {
		log.Printf("[main] claude config legacy migrate: %v", err)
	}

	// Preflight dependency registry — probes the host for Claude CLI / Node /
	// npm / git / docker and (when NOVA_AUTOINSTALL is not "0") tries to
	// install anything missing in the background. Same advisory style as
	// llm.New: never halts the server; AI features already degrade to stub
	// responses when claude is missing (see gateway.go:53).
	pfRegistry := preflight.New(os.Getenv("CLAUDE_BIN"))
	pfResults := pfRegistry.CheckAll(context.Background())
	for _, r := range pfResults {
		if !r.Installed {
			log.Printf("[preflight] ⚠️  %s 未安装: %s (手动: %s)", r.Label, r.Err, r.Manual)
		} else {
			log.Printf("[preflight] ✅ %s: %s (%s)", r.Label, r.Path, r.Version)
		}
	}
	if os.Getenv("NOVA_AUTOINSTALL") != "0" {
		// Best-effort background install. Uses a noop sink at startup since
		// the shared JobStore isn't constructed yet — installs run but
		// progress isn't streamed until the user opens the settings page.
		go pfRegistry.EnsureAll(context.Background(), nil)
	}

	// Shared LLM gateway (wraps the claude CLI). The active claude_configs row
	// supplies ANTHROPIC_AUTH_TOKEN / ANTHROPIC_BASE_URL (via claudeCfgSvc, the
	// ClaudeEnvProvider); settingSvc supplies the direct HTTP LLM channel for
	// lightweight tasks. Switching the active config applies immediately on
	// the next subprocess — no restart needed.
	llmGateway := llm.New(claudeCfgSvc, settingSvc)

	// Reasoning-effort policy (claude CLI --effort): the per-stage default
	// tiers + the master switch live in the settings table, so a change takes
	// effect on the next run without a restart. Wired with a setter rather
	// than a third New() argument so llm.New's signature stays unchanged.
	llmGateway.SetEffortProvider(settingSvc)
	// The persona delivery mode (append vs replace the CLI's default system
	// prompt) is a settings-driven choice — see handler/claude_doc_injection.go.
	llmGateway.SetPersonaModeProvider(settingSvc)

	// Scanner depends on the LLM gateway (auto project description generation)
	// and the project service (description persistence).
	scannerSvc := service.NewScannerService(database, projectSvc, llmGateway)

	// Handlers
	projectH := handler.NewProjectHandler(projectSvc, scannerSvc)
	healthH := handler.NewHealthHandler(pfRegistry)
	dashboardH := handler.NewDashboardHandler(projectSvc)
	// LocalPathProvider returns every active project's local_path so the FS
	// handler can build its path whitelist. Closure over projectSvc avoids a
	// direct handler -> service.ProjectService import cycle.
	fsH := handler.NewFsHandler(func() []string {
		paths, err := projectSvc.ListAllLocalPaths(context.Background())
		if err != nil {
			return nil
		}
		return paths
	})
	memoryH := handler.NewMemoryHandler(memorySvc)
	// knowledgeH wraps KnowledgeService + the LLM gateway (for AI diagram
	// generation) + the UsageService (for token-cost accounting on every
	// generated diagram). Mirrors the constructor shape used by
	// reportArchiveH below.
	knowledgeH := handler.NewKnowledgeHandler(knowledgeSvc, llmGateway, usageSvc)
	// Attachments: per-requirement file store. Metadata in
	// requirement_attachments; files under
	// ~/.novaworkbench/attachments/<req_id>/. Used by the wizard's three
	// role-gated stages — see service.AttachmentService.BuildManifest.
	attachmentSvc := service.NewAttachmentService(database)
	attachmentH := handler.NewAttachmentHandler(attachmentSvc)
	// Review-scoped attachments: identical HTTP surface, different owner
	// table (code_review_attachments). The handler reads r.PathValue("id")
	// either way, so a second AttachmentHandler instance mounted under
	// /api/code-reviews/{id}/attachments is all that's needed.
	reviewAttachmentSvc := service.NewCodeReviewAttachmentService(database)
	reviewAttachmentH := handler.NewAttachmentHandler(reviewAttachmentSvc)
	// Cross-project-requirement attachments: a third instance of the same
	// handler, bound to the cross_requirement_attachments table (owner
	// column cross_requirement_id). The owner id space (xreq_*) never
	// collides with req_* / crv_*, so all three attachment stores can share
	// one on-disk root.
	crossAttachmentSvc := service.NewCrossRequirementAttachmentService(database)
	crossAttachmentH := handler.NewAttachmentHandler(crossAttachmentSvc)
	// Authorized directories: the directories the user granted Claude read
	// access to for a requirement. Handed to the claude CLI as --add-dir,
	// which is what keeps a plan-mode stage from stalling on a path outside
	// its working directory. Metadata in requirement_dirs; the directories
	// themselves stay where they are on disk.
	requirementDirSvc := service.NewRequirementDirService(database)
	requirementDirH := handler.NewRequirementDirHandler(requirementDirSvc, attachmentSvc)
	// Persisted Review sessions — owner of the attachments above, carrier of
	// the user-written 改动目标 description, landing spot for the graded
	// (P0/P1/P3) report.
	codeReviewSvc := service.NewCodeReviewService(database, reviewAttachmentSvc)
	// A requirement-level Review runs in an in-memory goroutine too, and its
	// report lives in a DIFFERENT table (code_reviews). The sub-task orphan
	// recovery (above) fixes the card; this one fixes the round's status, so
	// the requirement page doesn't show a spinner for a round that died with
	// the backend.
	if n, err := codeReviewSvc.RecoverInterruptedRunning(); err != nil {
		log.Printf("[main] requirement review orphan recovery: %v", err)
	} else if n > 0 {
		log.Printf("[main] 回收了 %d 个因服务重启而中断的需求级 Review", n)
	}
	// 追问 thread of a finished review — persisted because the JobStore that
	// carries the live stream is memory-only.
	codeReviewFollowupSvc := service.NewCodeReviewFollowupService(database)
	// Frozen versions of a review's report. code_reviews keeps the current
	// one; this is the history that makes 「基于追问对话重新生成」 safe to
	// click — the version it replaces stays readable and restorable.
	codeReviewRevisionSvc := service.NewCodeReviewRevisionService(database)
	scannerH := handler.NewScannerHandler(scannerSvc)
	sharedJobs := store.NewJobStore(50)
	preflightH := handler.NewPreflightHandler(pfRegistry, sharedJobs)
	// Jobs board — resolves titles for the ring buffer's jobs at read time
	// (Job.RequirementID is semantically overloaded across ~40 producers) and
	// multiplexes every job's log into ONE SSE connection.
	jobBoardSvc := service.NewJobBoardService(database)
	jobsBoardH := handler.NewJobsBoardHandler(sharedJobs, jobBoardSvc, aclSvc)
	// SubTaskRunner is the shared executor for child-agent rows: both the
	// wizard (manual sub-tasks + auto-orchestrated children) and the merge
	// handler (push + PR sub-task) delegate to it. Constructed once so the
	// ring-buffer of live jobs is shared across handlers. The wizard handler
	// is built first and its remote-coding entrypoint is injected below —
	// the runner needs it to dispatch children to an Agent server, while the
	// wizard needs the runner for sub-task rows, so neither can be a pure
	// constructor argument of the other.
	//
	// sub-task concurrency cap (env NOVA_SUBTASK_CONCURRENCY) prevents the
	// "make run → SIGKILL on parent" symptom: too many parallel claude Node.js
	// children trip macOS jetsam / Linux OOM killer on the parent nova process
	// — a SIGKILL Go cannot intercept. Default 4 ≈ leaves ~1 GB headroom on a
	// 4 GB jetsam threshold. See plan-ancient-snail.md.
	subTaskConcurrency := handler.DefaultSubTaskConcurrency
	if env := os.Getenv("NOVA_SUBTASK_CONCURRENCY"); env != "" {
		if n, perr := strconv.Atoi(env); perr == nil && n > 0 {
			subTaskConcurrency = n
		} else {
			log.Printf("[startup] ignoring invalid NOVA_SUBTASK_CONCURRENCY=%q (want positive int), falling back to %d", env, subTaskConcurrency)
		}
	}
	// Process-wide ceiling, shared by BOTH dispatch paths (manual runner and
	// orchestration tick) so the total number of claude children is capped once
	// instead of once per path.
	subTaskGlobalSem := make(chan struct{}, subTaskConcurrency)
	// Per-project admission gate: "子任务从项目的角度排队". One shared instance so a
	// manual 重做 and an auto-orchestrated child compete for the SAME project
	// slots. The cap comes from settings (subtask.concurrency, default 1) and is
	// refreshed on every tick / Run, so changing it in the UI takes effect
	// without a restart.
	subTaskConc, subTaskAutoRetry, subTaskRetryMax, scErr := settingSvc.SubTaskConfig()
	if scErr != nil {
		log.Printf("[startup] read sub-task settings: %v (using defaults)", scErr)
	}
	log.Printf("[startup] sub-task policy: per-project concurrency=%d auto-retry=%v retry-max=%d (process ceiling=%d)",
		subTaskConc, subTaskAutoRetry, subTaskRetryMax, subTaskConcurrency)
	projectLimiter := service.NewProjectLimiter(subTaskConc)
	// Per-WORKING-DIRECTORY gate, shared by both dispatch paths (the manual
	// runner and the orchestration queue). Two sub-tasks of the same
	// requirement share one worktree, so with the project cap above 1 they
	// used to run concurrently and both edit the same files — each child's
	// probe result was then invalidated by the sibling's edit, which is what
	// made the model re-verify and re-state its conclusion over and over.
	worktreeLimiter := service.NewWorktreeLimiter()
	subTaskRunner := handler.NewSubTaskRunner(projectSvc, subTaskSvc, reqSvc, sharedJobs, llmGateway, roleSvc, jobLogSvc, claudeCfgSvc, usageSvc, skillSvc, platformSvc, agentSvrSvc, nil, subTaskConcurrency, subTaskGlobalSem, projectLimiter, settingSvc)
	subTaskRunner.SetWorktreeLimiter(worktreeLimiter)
	batchSvc := service.NewOrchestrationBatchService(database)
	if n, err := batchSvc.Recover(); err != nil {
		log.Printf("[main] orchestration batch recovery: %v", err)
	} else if n > 0 {
		log.Printf("[main] orchestration batch recovery: reset %d stale summaries", n)
	}
	worktreeH := handler.NewWorktreeHandler(projectSvc, gitCredSvc)
	// 跨项目需求 (cross-project requirement) — a top-level entity that spans
	// several projects. Its children are ordinary requirements rows, so they
	// inherit the whole existing pipeline (analyst / architect / coding /
	// worktree / PR / review) without any of it being re-implemented.
	crossReqSvc := service.NewCrossRequirementService(database)
	wizardH := handler.NewWizardHandler(database, projectSvc, reqSvc, knowledgeSvc, llmGateway, sharedJobs, roleSvc, jobLogSvc, claudeCfgSvc, usageSvc, skillSvc, platformSvc, agentSvrSvc, subTaskSvc, subTaskRunner, batchSvc, settingSvc, worktreeH, gitCredSvc)
	// Wire the remote-coding entrypoint AFTER both are built: children of an
	// Agent-server-developed requirement run on that server, so every sub-task
	// dispatch (manual / orchestrated / push+PR) routes through it.
	subTaskRunner.SetRemoteCoding(wizardH.RunRemoteCoding)
	// The architect stage injects the cross-project overall design into a
	// requirement that belongs to one. Optional — nil keeps the existing
	// design prompt byte-identical.
	wizardH.SetCrossRequirementSvc(crossReqSvc)
	crossReqH := handler.NewCrossRequirementHandler(crossReqSvc, reqSvc, projectSvc, llmGateway,
		sharedJobs, roleSvc, claudeCfgSvc, usageSvc, worktreeH, settingSvc, crossAttachmentSvc)
	// 方案调整对话的线程存储 —— 可选（未接线时调整面板返回 503），所以走
	// setter 而不是构造参数。
	crossReqH.SetCrossRequirementQASvc(service.NewCrossRequirementQAService(database))
	subTaskRunner.SetAttachmentSvc(attachmentSvc)
	subTaskRunner.SetRequirementDirSvc(requirementDirSvc)
	// Requirement handler is constructed here — after wizardH + schedSvc — so
	// its Create handler can dispatch the optional 启动计划 (immediate wizard
	// run / scheduled task) atomically. See requirement_launch.go and
	// requirement.go's Create method.
	reqH := handler.NewRequirementHandler(reqSvc, llmGateway, sharedJobs, usageSvc, wizardH, schedSvc)
	// Report-archive handler — turns finished dev / sub-task reports into
	// knowledge rows. Sync HTTP endpoints (not JobStore-backed) so the click
	// is round-trippable. No RequirePermission — same convention as
	// /api/requirements/{id}/archive (auth middleware covers it).
	reportArchiveH := handler.NewReportArchiveHandler(reqSvc, subTaskSvc, reportArchiveSvc, llmGateway, usageSvc)
	// Scheduled-task executor (wizard bridge) and HTTP handler. The
	// scheduler package polls scheduled_tasks rows and dispatches through
	// the executor; both live in main.go so the lifecycle is the same as
	// the rest of the wiring.
	schedExec := handler.NewScheduledExecutor(wizardH, schedSvc)
	schedH := handler.NewScheduleHandler(schedSvc, reqSvc)
	schedulerRunner := scheduler.New(database, schedExec)
	// Only the instance holding the dispatch lease runs the tick loops.
	schedulerRunner.SetLease(instanceSvc)
	if _, err := schedulerRunner.Recover(); err != nil {
		log.Printf("[main] scheduler recovery: %v", err)
	}
	schedulerRunner.Start()
	// OrchestrationQueue: tick loop that drives auto-orchestrated sub-task
	// dispatch + summary round for restart-safe batch execution. Independent
	// of schedulerRunner (scheduled_tasks vs orchestration_batches are
	// separate concerns). The wizard handler is the SubTaskExecutor; the
	// queue Kick()s immediately after each batch creation in
	// tryAutoOrchestrate so the first child doesn't wait the full interval.
	// Admission goes through the shared projectLimiter: with the default cap of
	// 1 each PROJECT runs its children strictly sequentially (so a long-running
	// child can't have its worktree / git branch / dev server contended by a
	// sibling the queue claims on the next tick), while different projects
	// proceed in parallel. Raise settings → 子任务 → 并发数 only when the project's
	// children are known not to contend for the same worktree. The process-wide
	// ceiling (subTaskGlobalSem) still bounds the total across projects.
	orchQueue := scheduler.NewOrchestrationQueue(database, batchSvc, subTaskSvc, reqSvc, wizardH, projectLimiter, settingSvc, subTaskGlobalSem, 10*time.Second)
	// The SAME worktree gate the manual runner uses — the two paths must
	// exclude each other, not just themselves.
	orchQueue.SetWorktreeLimiter(worktreeLimiter)
	// Only the instance holding the dispatch lease dispatches batches.
	orchQueue.SetInstanceLease(instanceSvc)
	if err := orchQueue.Recover(); err != nil {
		log.Printf("[main] orchestration queue recover: %v", err)
	}
	go orchQueue.Start()
	defer orchQueue.Stop()
	wizardH.SetOrchQueue(orchQueue)

	// Issue-monitor (v0.5.x): per-project "auto-import GitHub Issue" setting.
	// The service owns the issue_monitors table; the handler exposes the
	// project-level CRUD UI; the queue (declared below) ticks every
	// NOVA_ISSUE_MONITOR_INTERVAL and dispatches the per-monitor
	// service.RunOne — which (a) resolves the project's git remote + token,
	// (b) lists matching open Issues via platform.Client.ListIssues, (c)
	// dedups + creates a requirements row per Issue, and (d) optionally
	// chains into wizard.start-design-and-coding per the monitor's flow.
	issueMonSvc := service.NewIssueMonitorService(database).
		SetLaunchFn(func(ctx context.Context, requirementID string, spec model.LaunchSpec) (string, string, string, string) {
			return wizardH.RunLaunchForMonitor(ctx, requirementID, spec, schedSvc)
		}).
		SetProvider(func(ctx context.Context, projectID string) (string, string, string, string, error) {
			proj, err := projectSvc.Get(projectID)
			if err != nil || proj == nil {
				return "", "", "", "", fmt.Errorf("project not found: %w", err)
			}
			var token, baseURL string
			if proj.PlatformTokenID != "" {
				if tok, terr := platformSvc.Get(proj.PlatformTokenID); terr == nil {
					token = tok.Token
					baseURL = tok.BaseURL
				}
			}
			repoURL, repoErr := handler.EffectiveRemoteURL(proj.LocalPath, proj.RemoteURL)
			if repoErr != nil {
				return "", "", "", "", repoErr
			}
			return proj.PlatformType, baseURL, token, repoURL, nil
		})
	wizardH.SetIssueMonSvc(issueMonSvc)
	// Attachment service: per-requirement files. The wizard injects the
	// manifest block into every stage's system prompt so Claude knows what
	// the user uploaded alongside the requirement. Built by the
	// attachment handler below — wiring order: handler builds first,
	// wizard then SetAttachmentSvc.
	wizardH.SetAttachmentSvc(attachmentSvc)
	// Authorized-directory service: the directories the user granted Claude
	// read access to for a requirement. The wizard passes them to the claude
	// CLI as --add-dir (and names them in the prompt) so a plan-mode stage
	// can read them without a permission decision nobody is there to make.
	wizardH.SetRequirementDirSvc(requirementDirSvc)
	// Design revision service: persistence for the 「重新生成技术方案」 flow
	// (see req_11e485759f583db8). The wizard freezes the current plan into
	// design_revisions BEFORE a regenerate run starts, and the
	// /api/requirements/{id}/design-revisions/* REST handlers list /
	// fetch / restore the older versions. Nil-safe — a deployment that
	// disables the feature leaves the wizard without version history and
	// the routes register handlers that return 500 "service unavailable".
	designRevSvc := service.NewDesignRevisionService(database)
	wizardH.SetDesignRevisionSvc(designRevSvc)
	// requirement_qa_turns — the 阶段答疑 (stage Q&A) threads. The wizard
	// handler owns the write path (fork a QA session off the design /
	// coding session, run the turn, persist the answer); the service owns
	// the turn rows. Nil-safe: without it the Q&A endpoints answer
	// "service not enabled".
	qaSvc := service.NewRequirementQAService(database)
	wizardH.SetRequirementQASvc(qaSvc)
	issueMonH := handler.NewIssueMonitorHandler(issueMonSvc, projectSvc)
	issueMonSemSize := 4
	if env := os.Getenv("NOVA_ISSUE_MONITOR_CONCURRENCY"); env != "" {
		if n, err := strconv.Atoi(env); err == nil && n > 0 {
			issueMonSemSize = n
		}
	}
	issueMonSem := make(chan struct{}, issueMonSemSize)
	issueQueue := scheduler.NewIssueMonitorQueue(database, issueMonSvc, issueMonSem)
	if err := issueQueue.Recover(); err != nil {
		log.Printf("[main] issue-monitor queue recover: %v", err)
	}
	go issueQueue.Start()
	defer issueQueue.Stop()

	// Pending-launch drain queue (v0.5.x+). IssueMonitorQueue above does
	// the polling + requirement creation; this queue drains the rows
	// that polling enqueued, under each monitor's max_concurrent_launches
	// cap. The two are independent on purpose — polling cadence is gated
	// by the platform's API rate, dispatch cadence is gated by the
	// user's token budget. NOVA_IMPL_TICK overrides the 30s default.
	implQueue := scheduler.NewIssueMonitorLaunchQueue(
		database, issueMonSvc, schedSvc,
		func(ctx context.Context, requirementID string, spec model.LaunchSpec) (string, string, string, string) {
			return wizardH.RunLaunchForMonitor(ctx, requirementID, spec, schedSvc)
		},
		0, // 0 → default cadence resolved inside the constructor
	)
	if err := implQueue.Recover(); err != nil {
		log.Printf("[main] impl-queue recover: %v", err)
	}
	go implQueue.Start()
	defer implQueue.Stop()

	// IM channels (Slack / 飞书): pull-based inbound messages → triage →
	// requirement + optional dispatch → thread replies. The service reuses the
	// SAME wizard dispatch entry the issue-monitor uses, so a chat-created
	// requirement behaves exactly like a hand-created one.
	channelSvc := service.NewChannelService(database).
		SetLaunchFn(func(ctx context.Context, requirementID string, spec model.LaunchSpec) (string, string, string, string) {
			return wizardH.RunLaunchForMonitor(ctx, requirementID, spec, schedSvc)
		}).
		SetAnalyzer(llmGateway).
		SetUsageRecorder(usageSvc.Record)
	channelSem := make(chan struct{}, scheduler.ChannelConcurrency())
	channelQueue := scheduler.NewChannelQueue(database, channelSvc, channelSem)
	if err := channelQueue.Recover(); err != nil {
		log.Printf("[main] im-channel queue recover: %v", err)
	}
	go channelQueue.Start()
	defer channelQueue.Stop()
	channelH := handler.NewChannelHandler(channelSvc, channelQueue)

	runnerH := handler.NewRunnerHandler(projectSvc, sharedJobs, database)
	reviewH := handler.NewReviewHandler(projectSvc, platformSvc, roleSvc, llmGateway, sharedJobs, jobLogSvc, claudeCfgSvc, usageSvc)
	// Branch-Review extras, injected post-construction so the legacy
	// constructor signature (and its tests) stay put.
	reviewH.SetCodeReviewSvc(codeReviewSvc)
	reviewH.SetAttachmentSvc(reviewAttachmentSvc)
	reviewH.SetGitCredentialSvc(gitCredSvc)
	reviewH.SetAgentServerSvc(agentSvrSvc)
	reviewH.SetCodeReviewFollowupSvc(codeReviewFollowupSvc)
	reviewH.SetCodeReviewRevisionSvc(codeReviewRevisionSvc)
	// Wires the "turn a Review finding into a tracked issue" action. Done as a
	// setter rather than a constructor arg so the existing NewReviewHandler
	// tests keep working — and so a build that disables the requirement
	// service simply exposes no /issues endpoint.
	reviewH.SetRequirementSvc(reqSvc)
	// The project CLAUDE.md injection policy lives in the settings KV, so
	// the Review handler needs the settings service to read it (see
	// handler/claude_doc_injection.go).
	reviewH.SetSettingService(settingSvc)
	// 需求级 Review（Review 作为子任务）——独立的 handler，因为它拥有的是
	// 「轮次链」这一层编排：建 Review 行 → 建 task_kind='review' 的子任务 →
	// findings 转修复子子任务 → 回归 Review（round +1）。执行面复用同一个
	// subTaskRunner，报告面复用同一张 code_reviews 表。
	reqReviewH := handler.NewRequirementReviewHandler(
		reqSvc, projectSvc, subTaskSvc, codeReviewSvc, codeReviewRevisionSvc,
		roleSvc, claudeCfgSvc, gitCredSvc, subTaskRunner, sharedJobs, settingSvc,
	)
	// 需求级 Review 的「自动迭代」链的兜底巡检：链的正常驱动是事件钩子
	//（本轮结束 → 建修复子任务 → 修复完成 → 发起下一轮），但后端重启会
	// 杀掉驱动它的 goroutine，链就会永远停在这里。巡检按 20s 的节奏读
	// 落库的链状态，把断在半路的链接上。
	go reqReviewH.StartAutoIterateReconciler(context.Background())
	// 验收核对 (acceptance check) — 主需求把开发下放给子需求之后，跑一次
	// 只读的 AI 核对，回答「子需求合起来有没有达成主需求的目的」。结论落在
	// 同一张 code_reviews 表（review_type='acceptance'），与需求级 Review 的
	// 轮次链分开读。仅本地执行：远端拿不到各子需求本地的 worktree 目录。
	acceptanceH := handler.NewAcceptanceHandler(
		reqSvc, projectSvc, codeReviewSvc, roleSvc, claudeCfgSvc,
		sharedJobs, llmGateway, usageSvc,
	)
	reportH := handler.NewReportHandler(projectSvc, reportSvc, llmGateway, sharedJobs, claudeCfgSvc)
	mergeH := handler.NewMergeHandler(database, projectSvc, reqSvc, llmGateway, sharedJobs, roleSvc, platformSvc, jobLogSvc, claudeCfgSvc, usageSvc, subTaskSvc, subTaskRunner, agentSvrSvc, gitCredSvc)
	// The project CLAUDE.md injection policy lives in the settings KV (see
	// handler/claude_doc_injection.go).
	mergeH.SetSettingService(settingSvc)
	platformH := handler.NewPlatformHandler(platformSvc)
	roleH := handler.NewRoleHandler(roleSvc, claudeCfgSvc)
	settingH := handler.NewSettingHandler(settingSvc)
	claudeCfgH := handler.NewClaudeConfigHandler(claudeCfgSvc)
	databaseH := handler.NewDatabaseHandler(database, cfg)
	usageH := handler.NewUsageHandler(usageSvc)
	authH := handler.NewAuthHandler(aclSvc)
	aclH := handler.NewACLHandler(aclSvc)
	skillH := handler.NewSkillHandler(skillSvc)

	// Agent-server resource: SSH targets for remote claude execution. The
	// credential is sealed by internal/secret (AES-256-GCM); the wizard's
	// StartCoding remote branch consumes this service when a request carries
	// agent_server_id.
	agentSvrH := handler.NewAgentServerHandler(agentSvrSvc, reqSvc, sharedJobs, projectSvc)

	// Router
	mux := http.NewServeMux()

	// Health
	mux.HandleFunc("GET /api/health", healthH.Health)

	// Preflight — dependency snapshot + background install jobs. Reuses the
	// shared JobStore + the same SSE shape as wizardH.StreamJob so the
	// frontend can subscribe identically.
	mux.HandleFunc("GET /api/preflight", preflightH.Snapshot)
	mux.HandleFunc("POST /api/preflight/install", preflightH.Install)
	mux.HandleFunc("GET /api/preflight/jobs/{id}", preflightH.GetJob)
	mux.HandleFunc("GET /api/preflight/jobs/{id}/stream", preflightH.StreamJob)

	// Auth (login is public; logout/me require a session — enforced by the
	// Auth middleware, which is applied to the whole mux below).
	mux.HandleFunc("POST /api/auth/login", authH.Login)
	mux.HandleFunc("POST /api/auth/logout", authH.Logout)
	mux.HandleFunc("GET /api/auth/me", authH.Me)
	mux.HandleFunc("PUT /api/auth/locale", authH.UpdateLocale)

	// ACL — user / role / permission management. Every route is guarded by
	// the setting.users (user management) or setting.acl (role/permission
	// management) permission; admins ("*") always pass.
	mux.HandleFunc("GET /api/acl/users", middleware.RequirePermission(aclSvc, "setting.users")(http.HandlerFunc(aclH.ListUsers)).ServeHTTP)
	mux.HandleFunc("POST /api/acl/users", middleware.RequirePermission(aclSvc, "setting.users")(http.HandlerFunc(aclH.CreateUser)).ServeHTTP)
	mux.HandleFunc("GET /api/acl/users/{id}", middleware.RequirePermission(aclSvc, "setting.users")(http.HandlerFunc(aclH.GetUser)).ServeHTTP)
	mux.HandleFunc("PUT /api/acl/users/{id}", middleware.RequirePermission(aclSvc, "setting.users")(http.HandlerFunc(aclH.UpdateUser)).ServeHTTP)
	mux.HandleFunc("DELETE /api/acl/users/{id}", middleware.RequirePermission(aclSvc, "setting.users")(http.HandlerFunc(aclH.DeleteUser)).ServeHTTP)
	mux.HandleFunc("PUT /api/acl/users/{id}/projects", middleware.RequirePermission(aclSvc, "setting.users")(http.HandlerFunc(aclH.AssignProjects)).ServeHTTP)

	mux.HandleFunc("GET /api/acl/roles", middleware.RequirePermission(aclSvc, "setting.acl")(http.HandlerFunc(aclH.ListRoles)).ServeHTTP)
	mux.HandleFunc("POST /api/acl/roles", middleware.RequirePermission(aclSvc, "setting.acl")(http.HandlerFunc(aclH.CreateRole)).ServeHTTP)
	mux.HandleFunc("GET /api/acl/roles/{id}", middleware.RequirePermission(aclSvc, "setting.acl")(http.HandlerFunc(aclH.GetRole)).ServeHTTP)
	mux.HandleFunc("PUT /api/acl/roles/{id}", middleware.RequirePermission(aclSvc, "setting.acl")(http.HandlerFunc(aclH.UpdateRole)).ServeHTTP)
	mux.HandleFunc("DELETE /api/acl/roles/{id}", middleware.RequirePermission(aclSvc, "setting.acl")(http.HandlerFunc(aclH.DeleteRole)).ServeHTTP)

	mux.HandleFunc("GET /api/acl/permissions", middleware.RequirePermission(aclSvc, "setting.acl")(http.HandlerFunc(aclH.ListPermissions)).ServeHTTP)

	// Dashboard
	mux.HandleFunc("GET /api/dashboard", dashboardH.Dashboard)

	// Projects
	mux.HandleFunc("GET /api/projects", projectH.List)
	mux.HandleFunc("POST /api/projects", middleware.RequirePermission(aclSvc, "project.manage")(http.HandlerFunc(projectH.Add)).ServeHTTP)
	// Read-only inspection of a local path for the add-project page. Same
	// permission as adding a project — it discloses nothing that POST
	// /api/projects doesn't already expose.
	mux.HandleFunc("GET /api/projects/probe-local", middleware.RequirePermission(aclSvc, "project.manage")(http.HandlerFunc(projectH.ProbeLocal)).ServeHTTP)
	mux.HandleFunc("GET /api/projects/trash", projectH.Trash)
	mux.HandleFunc("GET /api/projects/{id}", projectH.Get)
	mux.HandleFunc("DELETE /api/projects/{id}", middleware.RequirePermission(aclSvc, "project.manage")(http.HandlerFunc(projectH.Remove)).ServeHTTP)
	mux.HandleFunc("POST /api/projects/{id}/restore", middleware.RequirePermission(aclSvc, "project.manage")(http.HandlerFunc(projectH.Restore)).ServeHTTP)
	mux.HandleFunc("DELETE /api/projects/{id}/purge", middleware.RequirePermission(aclSvc, "project.manage")(http.HandlerFunc(projectH.Purge)).ServeHTTP)
	mux.HandleFunc("POST /api/projects/{id}/scan", scannerH.Scan)

	// Issue-monitor (v0.5.x GitHub-only). Five routes:
	//   GET    /api/projects/{id}/issue-monitor       → fetch config (404)
	//   PUT    /api/projects/{id}/issue-monitor       → upsert
	//   DELETE /api/projects/{id}/issue-monitor       → remove
	//   POST   /api/projects/{id}/issue-monitor/test  → preview matches
	//   GET    /api/issue-monitors/active             → ops visibility
	mux.HandleFunc("GET /api/projects/{id}/issue-monitor", issueMonH.Get)
	mux.HandleFunc("PUT /api/projects/{id}/issue-monitor", issueMonH.Put)
	mux.HandleFunc("DELETE /api/projects/{id}/issue-monitor", issueMonH.Delete)
	mux.HandleFunc("POST /api/projects/{id}/issue-monitor/test", issueMonH.Test)
	mux.HandleFunc("GET /api/issue-monitors/active", issueMonH.ListActive)

	// IM 频道（设置 → IM 频道）。All routes require setting.channels, which
	// only the admin role holds by default: a binding can create requirements
	// and dispatch coding runs from untrusted chat messages.
	chGuard := middleware.RequirePermission(aclSvc, "setting.channels")
	chHandle := func(fn http.HandlerFunc) http.HandlerFunc {
		return chGuard(fn).ServeHTTP
	}
	mux.HandleFunc("GET /api/settings/channels", chHandle(channelH.List))
	mux.HandleFunc("POST /api/settings/channels", chHandle(channelH.Create))
	mux.HandleFunc("GET /api/settings/channels/{id}", chHandle(channelH.Get))
	mux.HandleFunc("PUT /api/settings/channels/{id}", chHandle(channelH.Update))
	mux.HandleFunc("DELETE /api/settings/channels/{id}", chHandle(channelH.Delete))
	mux.HandleFunc("POST /api/settings/channels/{id}/verify", chHandle(channelH.Verify))
	mux.HandleFunc("GET /api/settings/channels/{id}/chats", chHandle(channelH.Chats))
	mux.HandleFunc("GET /api/settings/channels/{id}/bindings", chHandle(channelH.ListBindings))
	mux.HandleFunc("POST /api/settings/channels/{id}/bindings", chHandle(channelH.CreateBinding))
	mux.HandleFunc("PUT /api/settings/channels/{id}/bindings/{bid}", chHandle(channelH.UpdateBinding))
	mux.HandleFunc("DELETE /api/settings/channels/{id}/bindings/{bid}", chHandle(channelH.DeleteBinding))
	mux.HandleFunc("POST /api/settings/channels/{id}/bindings/{bid}/test", chHandle(channelH.TestBinding))
	mux.HandleFunc("GET /api/settings/channels/{id}/messages", chHandle(channelH.Messages))

	// Project-level CLAUDE.md — the managed project asset that is injected
	// into the analysis / design / coding / sub-task stages. Six routes:
	//   GET    /api/projects/{id}/claude-doc                → the document (200 even when absent)
	//   PUT    /api/projects/{id}/claude-doc                → manual save
	//   DELETE /api/projects/{id}/claude-doc                → drop it
	//   POST   /api/projects/{id}/claude-doc/generate       → AI generation (async job)
	//   POST   /api/projects/{id}/claude-doc/import         → import the on-disk CLAUDE.md
	//   GET    /api/projects/{id}/claude-doc/jobs/{job_id}/stream → SSE progress
	claudeDocH := handler.NewProjectClaudeDocHandler(projectSvc, llmGateway, sharedJobs)
	// The project CLAUDE.md injection policy lives in the settings KV (see
	// handler/claude_doc_injection.go) — the panel shows which channel is
	// active.
	claudeDocH.SetSettingService(settingSvc)
	mux.HandleFunc("GET /api/projects/{id}/claude-doc", claudeDocH.Get)
	mux.HandleFunc("PUT /api/projects/{id}/claude-doc", claudeDocH.Put)
	mux.HandleFunc("DELETE /api/projects/{id}/claude-doc", claudeDocH.Delete)
	mux.HandleFunc("POST /api/projects/{id}/claude-doc/generate", claudeDocH.Generate)
	mux.HandleFunc("POST /api/projects/{id}/claude-doc/import", claudeDocH.Import)
	mux.HandleFunc("GET /api/projects/{id}/claude-doc/jobs/{job_id}/stream", claudeDocH.StreamJob)
	// Version history — every destructive replace (an AI regeneration, a disk
	// import) snapshots the outgoing document, so a hand-edited version the
	// user has already read can be restored.
	mux.HandleFunc("GET /api/projects/{id}/claude-doc/revisions", claudeDocH.ListRevisions)
	mux.HandleFunc("POST /api/projects/{id}/claude-doc/revisions/{rev_id}/restore", claudeDocH.RestoreRevision)

	// Run sessions (docker compose)
	mux.HandleFunc("POST /api/projects/{id}/run/start", runnerH.Start)
	mux.HandleFunc("POST /api/projects/{id}/run/stop", runnerH.Stop)
	mux.HandleFunc("GET /api/projects/{id}/run/status", runnerH.Status)

	// PR list + Claude Review
	mux.HandleFunc("GET /api/projects/{id}/prs", reviewH.ListPRs)
	mux.HandleFunc("POST /api/projects/{id}/prs/review", reviewH.StartReview)
	mux.HandleFunc("GET /api/projects/{id}/prs/jobs/{job_id}/stream", reviewH.StreamReviewJob)
	mux.HandleFunc("POST /api/projects/{id}/prs/{pr_number}/comment", reviewH.SubmitComment)

	// Branch Review sessions — a persisted review entity the user composes
	// (branch + base + description + attachments) before starting the run.
	// The run itself streams over the PR job-stream route above; no second
	// SSE channel. No RequirePermission gate, matching the /prs routes.
	mux.HandleFunc("POST /api/projects/{id}/reviews", reviewH.CreateReview)
	mux.HandleFunc("GET /api/projects/{id}/reviews", reviewH.ListReviews)
	mux.HandleFunc("GET /api/reviews/{rid}", reviewH.GetReview)
	mux.HandleFunc("PUT /api/reviews/{rid}", reviewH.UpdateReview)
	mux.HandleFunc("DELETE /api/reviews/{rid}", reviewH.DeleteReview)
	mux.HandleFunc("POST /api/reviews/{rid}/start", reviewH.StartReviewSession)
	// 追问: ask a finished review for more detail. Streams on the same job
	// channel as the review itself; never re-grades the report.
	mux.HandleFunc("GET /api/reviews/{rid}/followups", reviewH.ListFollowups)
	mux.HandleFunc("POST /api/reviews/{rid}/followups", reviewH.AskFollowup)
	mux.HandleFunc("DELETE /api/reviews/{rid}/followups/{fid}", reviewH.DeleteFollowup)
	// 重新生成: rewrite the report in light of the 追问 thread. Streams on the
	// same job channel; the version it replaces is frozen first, so the
	// revision routes below can always get it back.
	mux.HandleFunc("POST /api/reviews/{rid}/regenerate", reviewH.RegenerateReview)
	// 重新解析结构化结果: re-read the trailing JSON contract out of an
	// ALREADY-FINISHED report and back-fill the structured columns. It runs
	// no model — the report the user read is the report they keep.
	mux.HandleFunc("POST /api/reviews/{rid}/reparse", reviewH.ReparseReview)
	// The AI fallback for a report whose grading could not be recovered
	// deterministically. It runs a model, so it is asynchronous: it returns
	// a JobStore id and streams over the shared wizard job channel
	// (GET /api/wizard/jobs/{job_id}/stream).
	mux.HandleFunc("POST /api/reviews/{rid}/reparse/ai", reviewH.ReparseReviewWithAI)
	mux.HandleFunc("GET /api/reviews/{rid}/revisions", reviewH.ListRevisions)
	mux.HandleFunc("GET /api/reviews/{rid}/revisions/{n}", reviewH.GetRevision)
	mux.HandleFunc("POST /api/reviews/{rid}/revisions/{n}/restore", reviewH.RestoreRevision)
	// Review-session attachments — same handler as the requirement ones,
	// bound to the review-scoped service instance.
	mux.HandleFunc("POST /api/code-reviews/{id}/attachments", reviewAttachmentH.Upload)
	mux.HandleFunc("GET /api/code-reviews/{id}/attachments", reviewAttachmentH.List)
	mux.HandleFunc("GET /api/code-reviews/{id}/attachments/{att_id}/content", reviewAttachmentH.Content)
	// "Turn this finding into a tracked issue": single finding_ref or batch by
	// severity. See handler/review_issue.go for the body shape and the
	// per-mode dispatch.
	mux.HandleFunc("POST /api/code-reviews/{rid}/issues", reviewH.CreateIssuesFromReview)
	mux.HandleFunc("PUT /api/code-reviews/{id}/attachments/{att_id}", reviewAttachmentH.UpdateDescription)
	mux.HandleFunc("DELETE /api/code-reviews/{id}/attachments/{att_id}", reviewAttachmentH.Delete)

	// 需求级 Review: the requirement detail page can launch a Review as a
	// SUB-TASK (task_kind='review'), turn its findings into fix sub-tasks,
	// and re-review until P0/P1 are clear. The report itself lives in the
	// same code_reviews table, so 追问 / 重新生成 / 版本 / 导出 keep working
	// unchanged. See handler/review_subtask.go.
	mux.HandleFunc("POST /api/requirements/{id}/reviews", reqReviewH.StartReview)
	mux.HandleFunc("GET /api/requirements/{id}/reviews", reqReviewH.ListReviews)
	mux.HandleFunc("POST /api/requirements/{id}/reviews/{rid}/fixes", reqReviewH.CreateFixes)
	mux.HandleFunc("POST /api/requirements/{id}/reviews/{rid}/recheck", reqReviewH.Recheck)
	// The composer's starting point: the requirement's own goal plus the
	// acceptance points it implies (instant), and the defects the project's
	// static checks report (slow, on demand — it spawns the toolchain).
	mux.HandleFunc("POST /api/requirements/{id}/reviews/candidates", reqReviewH.ReviewCandidates)
	mux.HandleFunc("POST /api/requirements/{id}/reviews/candidates/scan", reqReviewH.ReviewCandidatesScan)
	// 验收核对 (acceptance check) — 主需求（dev_delegated=1）对自己拆出来的
	// 子需求做一次只读的达成度核对。结论落在 code_reviews
	// （review_type='acceptance'），与上面的需求级 Review 轮次链互不干扰。
	//
	//   POST .../acceptance-check                     → {job_id, review_id}
	//   GET  .../acceptance-check                     → 历史核对列表
	//   GET  .../acceptance-check/{cid}               → 单次核对（含结构化结论）
	//   GET  .../acceptance-check/jobs/{job_id}/stream → SSE（终帧带 review_id / verdict）
	//
	// 与其它需求路由一样：仅鉴权，不加 RequirePermission（见 main.go 里需求
	// 路由的既有约定）。
	mux.HandleFunc("POST /api/requirements/{id}/acceptance-check", acceptanceH.StartCheck)
	mux.HandleFunc("GET /api/requirements/{id}/acceptance-check", acceptanceH.ListChecks)
	mux.HandleFunc("GET /api/requirements/{id}/acceptance-check/{cid}", acceptanceH.GetCheck)
	mux.HandleFunc("GET /api/requirements/{id}/acceptance-check/jobs/{job_id}/stream", acceptanceH.StreamCheckJob)

	// Project platform config
	mux.HandleFunc("PATCH /api/projects/{id}", middleware.RequirePermission(aclSvc, "project.manage")(http.HandlerFunc(projectH.UpdateBasicInfo)).ServeHTTP)
	mux.HandleFunc("PATCH /api/projects/{id}/platform", projectH.UpdatePlatform)

	// Per-user project star (pins the project to the top of /projects and the
	// dashboard). Deliberately NOT behind project.manage — starring is a
	// personal view preference, and the handler already enforces CanAccess.
	mux.HandleFunc("PUT /api/projects/{id}/star", projectH.SetStar)

	// Manual repo sync — pulls origin/<default_branch> and refreshes sync badge.
	mux.HandleFunc("POST /api/projects/{id}/sync", projectH.SyncNow)

	// Project description (AI-generated from CLAUDE.md, manual-edit lockable)
	mux.HandleFunc("PUT /api/projects/{id}/description", projectH.UpdateDescription)
	mux.HandleFunc("POST /api/projects/{id}/description/regenerate", projectH.RegenerateDescription)
	mux.HandleFunc("POST /api/projects/descriptions/backfill", projectH.BackfillDescriptions)

	// Project commit/PR language override — user-pinned value that wins over
	// the scanner's auto-detection when generating commit messages, push
	// summaries, and PR titles/bodies.
	mux.HandleFunc("PUT /api/projects/{id}/commit-lang-override", projectH.SetCommitLangOverride)
	// Project commit-push-config — choose the per-project commit-message
	// sourcing strategy (script_only / llm_only / script_first / llm_first)
	// used by handler.mergeGenerate on /merge/local and /merge/push. The
	// optional "script" field is the shell snippet whose stdout becomes
	// the commit message in script_* / llm_first modes; "" + mode=llm_only
	// is the default behaviour with zero effect on legacy callers.
	mux.HandleFunc("PUT /api/projects/{id}/commit-push-config", projectH.SetCommitPushConfig)

	// Project 「提交风格」 — the language pin + convention preset +
	// free-text supplements, written together in one PUT (they're one card
	// in the UI and the prompt builders read them as a combination).
	// Registered next to commit-lang-override, which it supersedes on the UI
	// side but stays available for API clients.
	mux.HandleFunc("PUT /api/projects/{id}/commit-style", projectH.SetCommitStyle)
	// Preview renders the same commit/PR convention block that would be
	// injected into the prompt, for a not-yet-saved (preset, custom, lang).
	// Pure function — no DB access, no permission check beyond the global
	// auth middleware, so the overview card can call it on every keystroke
	// (debounced) without a round-trip through the project row.
	mux.HandleFunc("POST /api/projects/commit-style/preview", projectH.PreviewCommitStyle)

	// Weekly reports (AI-generated from git log + requirement data)
	mux.HandleFunc("GET /api/projects/{id}/reports", reportH.List)
	mux.HandleFunc("GET /api/projects/{id}/reports/rule", reportH.GetRule)
	mux.HandleFunc("PUT /api/projects/{id}/reports/rule", reportH.SaveRule)
	mux.HandleFunc("GET /api/projects/{id}/reports/rule-presets", reportH.GetRulePresets)
	mux.HandleFunc("GET /api/projects/{id}/reports/git-info", reportH.GetGitInfo)
	mux.HandleFunc("POST /api/projects/{id}/reports/generate", reportH.Generate)
	mux.HandleFunc("GET /api/projects/{id}/reports/jobs/{job_id}/stream", reportH.StreamJob)
	mux.HandleFunc("GET /api/projects/{id}/reports/{report_id}", reportH.Get)
	mux.HandleFunc("DELETE /api/projects/{id}/reports/{report_id}", reportH.Delete)

	// Platform tokens (settings)
	mux.HandleFunc("GET /api/settings/tokens", platformH.List)
	mux.HandleFunc("POST /api/settings/tokens", platformH.Create)
	mux.HandleFunc("PUT /api/settings/tokens/{id}", platformH.Update)
	mux.HandleFunc("DELETE /api/settings/tokens/{id}", platformH.Delete)
	mux.HandleFunc("POST /api/settings/tokens/{id}/test", platformH.TestPlatformToken)
	mux.HandleFunc("POST /api/settings/tokens/{id}/gpg/generate", platformH.GenerateGPGKey)

	// Agent servers (settings) — remote Linux/macOS execution targets with
	// AES-256-GCM-encrypted credentials. CRUD + Check/Install (background
	// JobStore jobs streamed over SSE, same shape as wizard/preflight).
	mux.HandleFunc("GET /api/settings/agent-servers", agentSvrH.List)
	mux.HandleFunc("POST /api/settings/agent-servers", agentSvrH.Create)
	mux.HandleFunc("GET /api/settings/agent-servers/{id}", agentSvrH.Get)
	mux.HandleFunc("PUT /api/settings/agent-servers/{id}", agentSvrH.Update)
	mux.HandleFunc("DELETE /api/settings/agent-servers/{id}", agentSvrH.Delete)
	mux.HandleFunc("POST /api/settings/agent-servers/{id}/check", agentSvrH.Check)
	mux.HandleFunc("POST /api/settings/agent-servers/{id}/install", agentSvrH.Install)
	mux.HandleFunc("POST /api/settings/agent-servers/{id}/test", agentSvrH.TestConnection)
	// Cleanup: scan + reclaim worktrees older than 7 days on this Agent server.
	// TODO(per-route-permission): like its siblings, this route is not wrapped
	// in middleware.RequirePermission; flag for maintainers to decide whether
	// to gate the entire /api/settings/agent-servers block on a permission key.
	mux.HandleFunc("POST /api/settings/agent-servers/{id}/cleanup", agentSvrH.Cleanup)
	mux.HandleFunc("GET /api/settings/agent-servers/jobs/{id}", agentSvrH.GetJob)
	mux.HandleFunc("GET /api/settings/agent-servers/jobs/{id}/stream", agentSvrH.StreamJob)

	// Roles (settings) — per-role system prompt + model, drives claude CLI flags
	mux.HandleFunc("GET /api/settings/roles", roleH.List)
	mux.HandleFunc("GET /api/settings/roles/{id}", roleH.Get)
	mux.HandleFunc("PUT /api/settings/roles/{id}", roleH.Update)
	mux.HandleFunc("POST /api/settings/roles/{id}/reset", roleH.Reset)

	// Skills (settings) — managed skill files written into .claude/agents/ before
	// each claude CLI invocation; market endpoint proxies a remote registry manifest.
	mux.HandleFunc("GET /api/settings/skills", skillH.List)
	mux.HandleFunc("POST /api/settings/skills", skillH.Create)
	mux.HandleFunc("PUT /api/settings/skills/{id}", skillH.Update)
	mux.HandleFunc("DELETE /api/settings/skills/{id}", skillH.Delete)
	mux.HandleFunc("GET /api/settings/skills/markets", skillH.Markets)
	mux.HandleFunc("GET /api/settings/skills/market", skillH.Market)
	// Command-installed skills — scan ~/.claude/skills (npx skills add) and
	// integrate discovered skills (imported with enabled=false via POST above).
	mux.HandleFunc("GET /api/settings/skills/installed", skillH.Installed)
	mux.HandleFunc("POST /api/settings/skills/install-command", skillH.InstallCommand)

	// Claude CLI configurations (settings) — multiple named configs (auth
	// token + base URL + model list); the active one is injected as env vars
	// into every claude subprocess, and switching it also re-points all roles
	// to its default model.
	mux.HandleFunc("GET /api/settings/claude/configs", claudeCfgH.List)
	mux.HandleFunc("POST /api/settings/claude/configs", claudeCfgH.Create)
	mux.HandleFunc("PUT /api/settings/claude/configs/{id}", claudeCfgH.Update)
	mux.HandleFunc("DELETE /api/settings/claude/configs/{id}", claudeCfgH.Delete)
	mux.HandleFunc("POST /api/settings/claude/configs/{id}/activate", claudeCfgH.Activate)
	mux.HandleFunc("GET /api/settings/claude/configs/active", claudeCfgH.Active)
	mux.HandleFunc("POST /api/settings/claude/configs/{id}/test", claudeCfgH.TestConnection)

	// Direct HTTP LLM channel (settings) — base URL + API key + model for
	// lightweight tasks (requirement title distillation). Bypasses claude CLI.
	mux.HandleFunc("GET /api/settings/llm", settingH.GetLLM)
	mux.HandleFunc("PUT /api/settings/llm", settingH.UpdateLLM)
	// Connectivity probe for the direct channel — one real chat completion
	// through the same code path the business calls use. Gated by
	// "setting.llm": unlike GET/PUT (which never expose the secret), this
	// route makes the backend POST to a caller-supplied address, so it is
	// restricted to accounts that may manage the channel in the first place.
	mux.HandleFunc("POST /api/settings/llm/test", middleware.RequirePermission(aclSvc, "setting.llm")(http.HandlerFunc(settingH.TestLLM)).ServeHTTP)

	// Sub-task execution policy (settings) — per-project concurrency + whether
	// a failed auto-orchestrated child is re-done automatically (default off:
	// recovery is a manual action) + the automatic-retry cap. Read live by the
	// orchestration tick and SubTaskRunner, so a change needs no restart.
	mux.HandleFunc("GET /api/settings/subtask", settingH.GetSubTaskConfig)
	mux.HandleFunc("PUT /api/settings/subtask", settingH.UpdateSubTaskConfig)
	// The project-level CLAUDE.md injection policy — the rollback surface
	// for the native channel (see handler/claude_doc_injection.go).
	mux.HandleFunc("GET /api/settings/claude-doc-injection", settingH.GetClaudeDocInjection)
	mux.HandleFunc("PUT /api/settings/claude-doc-injection", settingH.UpdateClaudeDocInjection)

	// Reasoning-effort policy (settings) — the per-stage default tiers for the
	// claude CLI's --effort flag (方案设计 / 开发实现 / 提交推送 / 其他) plus a
	// master switch that turns the flag off entirely. Read live on every
	// claude run through llm.Gateway.ResolveEffort, so a change needs no
	// restart. Permission key reuses "setting.llm" (same as the subtask
	// settings, see SettingsSubTask).
	mux.HandleFunc("GET /api/settings/effort", settingH.GetEffortConfig)
	mux.HandleFunc("PUT /api/settings/effort", settingH.UpdateEffortConfig)

	// Coding-stage recovery policy (settings) — how many times the coding
	// stage may automatically RESUME a turn that the claude CLI aborted
	// because the model filled its per-response output budget
	// ("exceeded the N output token maximum"). 0 = never resume, only label
	// the failure. Read live before every coding run, so a change needs no
	// restart. Permission key reuses "setting.llm" (same as the effort /
	// subtask settings).
	mux.HandleFunc("GET /api/settings/coding-recovery", settingH.GetCodingRecoveryConfig)
	mux.HandleFunc("PUT /api/settings/coding-recovery", settingH.UpdateCodingRecoveryConfig)

	// Agent Server remote work root — editable in 设置 → Agent 服务器; env
	// NOVA_AGENT_WORKTREE_ROOT still wins. Remote workers resync before runs.
	mux.HandleFunc("GET /api/settings/agent-worktree", settingH.GetAgentWorktree)
	mux.HandleFunc("PUT /api/settings/agent-worktree", settingH.UpdateAgentWorktree)

	// Git-sync timeout (settings) — upper bound on the design-stage hard sync
	// (gates + fetch + ff). Read live on every design entry by WizardHandler,
	// so a change needs no restart. Permission key reuses "setting.llm" (same
	// as the subtask settings, see SettingsSubTask).
	mux.HandleFunc("GET /api/settings/git-sync", settingH.GetGitSyncConfig)
	mux.HandleFunc("PUT /api/settings/git-sync", settingH.UpdateGitSyncConfig)

	// Orchestration behaviour (settings) — global flag controlling whether
	// the orchestration queue automatically flips a batch to "summarizing"
	// once every child is terminal. Read live at the top of each tick
	// (≤10s cadence), so a change needs no restart. Defaults to off when
	// the key is missing, so freshly-upgraded installations start in the
	// manual-summary mode without any operator action.
	mux.HandleFunc("GET /api/settings/orchestration", settingH.GetOrchestration)
	mux.HandleFunc("PUT /api/settings/orchestration", settingH.UpdateOrchestration)

	// Database (settings) — driver info, connection test, save (takes effect
	// on restart), and one-shot SQLite → MySQL/Postgres data migration.
	mux.HandleFunc("GET /api/settings/database", databaseH.Get)
	mux.HandleFunc("POST /api/settings/database/test", databaseH.Test)
	mux.HandleFunc("PUT /api/settings/database", databaseH.Save)
	mux.HandleFunc("POST /api/settings/database/migrate", databaseH.Migrate)

	// File system browser — gated by fs.browse permission; path-level allow-list
	// is enforced inside FsHandler.resolveAllowedPath (~/workspace + project roots).
	fsB := middleware.RequirePermission(aclSvc, "fs.browse")
	mux.HandleFunc("GET /api/fs/ls", fsB(http.HandlerFunc(fsH.ListDir)).ServeHTTP)
	mux.HandleFunc("GET /api/fs/validate", fsB(http.HandlerFunc(fsH.ValidatePath)).ServeHTTP)
	mux.HandleFunc("GET /api/fs/git-branches", fsB(http.HandlerFunc(fsH.GitBranches)).ServeHTTP)

	// Requirements
	// 跨项目需求 (cross-project requirement) — a top-level entity spanning
	// several projects / repositories. The children it creates are ordinary
	// requirements rows (each in its own project), so the whole existing
	// development pipeline applies to them unchanged.
	//
	//   GET    /api/cross-requirements                       → list + live progress
	//   POST   /api/cross-requirements                       → create
	//   GET    /api/cross-requirements/trash                 → the trash (deleted_at IS NOT NULL)
	//   GET    /api/cross-requirements/{id}                  → detail
	//   PUT    /api/cross-requirements/{id}                  → update
	//   DELETE /api/cross-requirements/{id}                  → move to the trash (soft)
	//   POST   /api/cross-requirements/{id}/restore          → bring it back from the trash
	//   DELETE /api/cross-requirements/{id}/purge             → permanent delete (trash only; children detach)
	//   PUT    /api/cross-requirements/{id}/projects         → participating projects
	//   POST   /api/cross-requirements/{id}/design           → start the overall-design job
	//   GET    /api/cross-requirements/{id}/design/state     → the most recent design run
	//   GET    /api/cross-requirements/{id}/design/{job}/stream → SSE (result.design)
	//   PUT    /api/cross-requirements/{id}/design           → save a hand-edited design
	//   POST   /api/cross-requirements/{id}/design/adjust    → ask about the design (one turn)
	//   GET    /api/cross-requirements/{id}/design/adjust    → the whole adjustment thread
	//   DELETE /api/cross-requirements/{id}/design/adjust    → clear the thread
	//   DELETE /api/cross-requirements/{id}/design/adjust/turns/{tid} → drop one turn
	//   GET    /api/cross-requirements/{id}/design/adjust/{job}/stream → SSE
	//   POST   /api/cross-requirements/{id}/split            → start the split job
	//   GET    /api/cross-requirements/{id}/split/state      → the most recent split run
	//   GET    /api/cross-requirements/{id}/split/{job}/stream → SSE (result.candidates)
	//   POST   /api/cross-requirements/{id}/split/confirm    → persist the candidates
	//   POST   /api/cross-requirements/{id}/phases           → create a phase
	//   PUT    /api/cross-requirements/{id}/phases/{pid}     → update a phase
	//   DELETE /api/cross-requirements/{id}/phases/{pid}     → delete a phase
	//   POST   /api/cross-requirements/{id}/phases/{pid}/verify → start the verification job
	//   GET    /api/cross-requirements/{id}/phases/{pid}/verify/{job}/stream → SSE
	// Read routes only need the menu permission (the observer role sees the
	// progress); every mutating route — create / update / delete, changing
	// the participating projects, and the three AI jobs (design, split,
	// verify) that consume tokens — requires the separate write key.
	crossReadPerm := middleware.RequirePermission(aclSvc, "menu.cross_requirements")
	crossWritePerm := middleware.RequirePermission(aclSvc, "cross_requirement.manage")
	mux.HandleFunc("GET /api/cross-requirements", crossReadPerm(http.HandlerFunc(crossReqH.List)).ServeHTTP)
	mux.HandleFunc("POST /api/cross-requirements", crossWritePerm(http.HandlerFunc(crossReqH.Create)).ServeHTTP)
	mux.HandleFunc("GET /api/cross-requirements/trash", crossReadPerm(http.HandlerFunc(crossReqH.Trash)).ServeHTTP)
	mux.HandleFunc("GET /api/cross-requirements/{id}", crossReadPerm(http.HandlerFunc(crossReqH.Get)).ServeHTTP)
	mux.HandleFunc("PUT /api/cross-requirements/{id}", crossWritePerm(http.HandlerFunc(crossReqH.Update)).ServeHTTP)
	mux.HandleFunc("DELETE /api/cross-requirements/{id}", crossWritePerm(http.HandlerFunc(crossReqH.Delete)).ServeHTTP)
	mux.HandleFunc("POST /api/cross-requirements/{id}/restore", crossWritePerm(http.HandlerFunc(crossReqH.Restore)).ServeHTTP)
	mux.HandleFunc("DELETE /api/cross-requirements/{id}/purge", crossWritePerm(http.HandlerFunc(crossReqH.Purge)).ServeHTTP)
	mux.HandleFunc("PUT /api/cross-requirements/{id}/projects", crossWritePerm(http.HandlerFunc(crossReqH.SetProjects)).ServeHTTP)
	mux.HandleFunc("POST /api/cross-requirements/{id}/design", crossWritePerm(http.HandlerFunc(crossReqH.StartDesign)).ServeHTTP)
	mux.HandleFunc("GET /api/cross-requirements/{id}/design/state", crossReadPerm(http.HandlerFunc(crossReqH.DesignState)).ServeHTTP)
	mux.HandleFunc("GET /api/cross-requirements/{id}/design/{job_id}/stream", crossReadPerm(http.HandlerFunc(crossReqH.StreamDesignJob)).ServeHTTP)
	mux.HandleFunc("PUT /api/cross-requirements/{id}/design", crossWritePerm(http.HandlerFunc(crossReqH.SaveDesign)).ServeHTTP)
	mux.HandleFunc("POST /api/cross-requirements/{id}/design/adjust", crossWritePerm(http.HandlerFunc(crossReqH.AskAdjust)).ServeHTTP)
	mux.HandleFunc("GET /api/cross-requirements/{id}/design/adjust", crossReadPerm(http.HandlerFunc(crossReqH.AdjustState)).ServeHTTP)
	mux.HandleFunc("DELETE /api/cross-requirements/{id}/design/adjust", crossWritePerm(http.HandlerFunc(crossReqH.ResetAdjust)).ServeHTTP)
	mux.HandleFunc("DELETE /api/cross-requirements/{id}/design/adjust/turns/{tid}", crossWritePerm(http.HandlerFunc(crossReqH.DeleteAdjustTurn)).ServeHTTP)
	mux.HandleFunc("GET /api/cross-requirements/{id}/design/adjust/{job_id}/stream", crossReadPerm(http.HandlerFunc(crossReqH.StreamAdjustJob)).ServeHTTP)
	mux.HandleFunc("POST /api/cross-requirements/{id}/split", crossWritePerm(http.HandlerFunc(crossReqH.StartSplit)).ServeHTTP)
	mux.HandleFunc("GET /api/cross-requirements/{id}/split/state", crossReadPerm(http.HandlerFunc(crossReqH.SplitState)).ServeHTTP)
	mux.HandleFunc("GET /api/cross-requirements/{id}/split/{job_id}/stream", crossReadPerm(http.HandlerFunc(crossReqH.StreamSplitJob)).ServeHTTP)
	mux.HandleFunc("POST /api/cross-requirements/{id}/split/confirm", crossWritePerm(http.HandlerFunc(crossReqH.ConfirmSplit)).ServeHTTP)
	mux.HandleFunc("POST /api/cross-requirements/{id}/phases", crossWritePerm(http.HandlerFunc(crossReqH.CreatePhase)).ServeHTTP)
	mux.HandleFunc("PUT /api/cross-requirements/{id}/phases/{pid}", crossWritePerm(http.HandlerFunc(crossReqH.UpdatePhase)).ServeHTTP)
	mux.HandleFunc("DELETE /api/cross-requirements/{id}/phases/{pid}", crossWritePerm(http.HandlerFunc(crossReqH.DeletePhase)).ServeHTTP)
	mux.HandleFunc("POST /api/cross-requirements/{id}/phases/{pid}/verify", crossWritePerm(http.HandlerFunc(crossReqH.StartVerify)).ServeHTTP)
	mux.HandleFunc("GET /api/cross-requirements/{id}/phases/{pid}/verify/{job_id}/stream", crossReadPerm(http.HandlerFunc(crossReqH.StreamVerifyJob)).ServeHTTP)
	// 跨项目需求的附件 —— 与需求 / Review 的附件同一套 handler，只是绑到
	// cross_requirement_attachments 表。权限门与本组其它路由一致（需求 /
	// Review 的附件路由没有门，这里跟着 xreq 这一组的口径走）。
	mux.HandleFunc("POST /api/cross-requirements/{id}/attachments", crossWritePerm(http.HandlerFunc(crossAttachmentH.Upload)).ServeHTTP)
	mux.HandleFunc("GET /api/cross-requirements/{id}/attachments", crossReadPerm(http.HandlerFunc(crossAttachmentH.List)).ServeHTTP)
	mux.HandleFunc("GET /api/cross-requirements/{id}/attachments/{att_id}/content", crossReadPerm(http.HandlerFunc(crossAttachmentH.Content)).ServeHTTP)
	mux.HandleFunc("PUT /api/cross-requirements/{id}/attachments/{att_id}", crossWritePerm(http.HandlerFunc(crossAttachmentH.UpdateDescription)).ServeHTTP)
	mux.HandleFunc("DELETE /api/cross-requirements/{id}/attachments/{att_id}", crossWritePerm(http.HandlerFunc(crossAttachmentH.Delete)).ServeHTTP)

	mux.HandleFunc("GET /api/requirements", reqH.List)
	mux.HandleFunc("POST /api/requirements", reqH.Create)
	// Calendar slim endpoint. MUST be registered before the {id} literal
	// route below — Go 1.22 ServeMux prioritizes literal segments over
	// wildcards, so "calendar" is never captured as an id.
	mux.HandleFunc("GET /api/requirements/calendar", reqH.Calendar)
	// Stateless file-parsing endpoint — no DB write.
	mux.HandleFunc("POST /api/requirements/parse-file", reqH.ParseFile)
	// Batch delete — deletes several requirements in one request. MUST be
	// registered before the {id} routes below so "batch-delete" is never
	// captured as an id (same convention as /calendar and /parse-file
	// above).
	mux.HandleFunc("POST /api/requirements/batch-delete", reqH.BatchDelete)
	mux.HandleFunc("GET /api/requirements/{id}", reqH.Get)
	mux.HandleFunc("PUT /api/requirements/{id}", reqH.Update)
	mux.HandleFunc("PATCH /api/requirements/{id}/status", reqH.UpdateStatus)
	mux.HandleFunc("PATCH /api/requirements/{id}/kind", reqH.UpdateKind)
	mux.HandleFunc("PATCH /api/requirements/{id}/schedule", reqH.UpdateSchedule)
	// Force-close + tag management. Close skips the validTransitions gate so
	// the user can short-circuit the lifecycle from any active stage; see
	// service.RequirementService.Close for the rules. UpdateTags replaces the
	// full tag list (chips editor on the detail page).
	mux.HandleFunc("POST /api/requirements/{id}/close", reqH.Close)
	mux.HandleFunc("PUT /api/requirements/{id}/tags", reqH.UpdateTags)
	// UpdateMarks replaces the requirement's preset mark list (important /
	// follow_up / blocked / at_risk). Service normalizes against
	// MarkWhitelist (unknown values silently dropped) + count-capped.
	mux.HandleFunc("PUT /api/requirements/{id}/marks", reqH.UpdateMarks)
	// SetParent nests a requirement under a master requirement (one level).
	mux.HandleFunc("PUT /api/requirements/{id}/parent", reqH.SetParent)
	// References: the requirements this one points at for design context.
	// GET returns the resolved set (direct + inherited from the master
	// requirement); PUT replaces the direct set in one call. The referenced
	// requirements' bodies are injected into the design prompt server-side —
	// they are never part of either response.
	mux.HandleFunc("GET /api/requirements/{id}/references", reqH.GetReferences)
	mux.HandleFunc("PUT /api/requirements/{id}/references", reqH.SetReferences)
	// PromoteFromIdea: turns a finished idea-discussion thread into a new
	// requirement row (kind=requirement, source_requirement_id=idea.id). The
	// original idea is left fully intact — see service.PromoteFromIdea.
	mux.HandleFunc("POST /api/requirements/{id}/promote", reqH.PromoteFromIdea)
	// 方案拆分 (requirement split) — turns the master's technical design into
	// candidate sub-requirements, which the user confirms before they land.
	//
	//   POST .../split                     → start the AI split, returns {job_id}
	//   GET  .../split/{job_id}/stream     → SSE; the terminal frame carries result.tasks
	//   POST .../split/confirm             → persist the confirmed candidates
	//   GET  .../split/state               → the most recent split run of this
	//                                        requirement (status / candidates /
	//                                        error). "Never ran" → 200 + status:none.
	//   GET  .../children                  → the children + their dependency edges
	//
	// The SSE endpoint is dedicated (rather than the shared
	// /api/wizard/jobs/{id}/stream) because only this flow needs to hand a
	// structured payload on the terminal frame — see handler/requirement_split.go.
	mux.HandleFunc("POST /api/requirements/{id}/split", wizardH.Split)
	mux.HandleFunc("POST /api/requirements/{id}/split/confirm", wizardH.ConfirmSplit)
	mux.HandleFunc("GET /api/requirements/{id}/split/state", wizardH.GetSplitState)
	mux.HandleFunc("GET /api/requirements/{id}/split/{job_id}/stream", wizardH.StreamSplitJob)
	mux.HandleFunc("GET /api/requirements/{id}/children", wizardH.ListChildren)
	mux.HandleFunc("DELETE /api/requirements/{id}", reqH.Delete)
	mux.HandleFunc("GET /api/requirements/{id}/chat-history", reqH.GetChatHistory)
	mux.HandleFunc("PUT /api/requirements/{id}/chat-history", reqH.SaveChatHistory)
	// 阶段答疑 (stage Q&A) — a read-only Q&A thread forked off the
	// requirement's design / coding session. The POST that asks the
	// question lives under /api/wizard (it dispatches a background job);
	// the three read/mutate endpoints live here next to the other
	// requirement-scoped data.
	mux.HandleFunc("GET /api/requirements/{id}/qa-chat/{stage}", wizardH.ListStageQA)
	mux.HandleFunc("DELETE /api/requirements/{id}/qa-chat/{stage}", wizardH.ResetStageQA)
	mux.HandleFunc("DELETE /api/requirements/{id}/qa-chat/{stage}/turns/{tid}", wizardH.DeleteStageQATurn)
	mux.HandleFunc("GET /api/requirements/{id}/coding-chat", reqH.GetCodingChat)
	mux.HandleFunc("PUT /api/requirements/{id}/coding-chat", reqH.SaveCodingChat)
	mux.HandleFunc("DELETE /api/requirements/{id}/analysis-session", reqH.ClearAnalysisSession)
	mux.HandleFunc("POST /api/requirements/{id}/archive", reqH.Archive)
	mux.HandleFunc("POST /api/requirements/{id}/unarchive", reqH.Unarchive)
	// Requirement attachments — multipart upload + list + download + edit
	// description + delete. Same auth middleware as the rest of /api; no
	// RequirePermission gate (auth alone is enough — the requirement
	// itself is the scope).
	mux.HandleFunc("POST /api/requirements/{id}/attachments", attachmentH.Upload)
	mux.HandleFunc("GET /api/requirements/{id}/attachments", attachmentH.List)
	mux.HandleFunc("GET /api/requirements/{id}/attachments/{att_id}/content", attachmentH.Content)
	mux.HandleFunc("PUT /api/requirements/{id}/attachments/{att_id}", attachmentH.UpdateDescription)
	mux.HandleFunc("DELETE /api/requirements/{id}/attachments/{att_id}", attachmentH.Delete)
	// Authorized directories — the directories Claude may read for this
	// requirement (handed to the CLI as --add-dir).
	mux.HandleFunc("POST /api/requirements/{id}/dirs", requirementDirH.Add)
	mux.HandleFunc("GET /api/requirements/{id}/dirs", requirementDirH.List)
	mux.HandleFunc("DELETE /api/requirements/{id}/dirs/{dir_id}", requirementDirH.Delete)
	// Wiki archive / unarchive — distinct from the regular archive above
	// (which is bound to status='done' + design_docs). WikiArchive
	// accepts status ∈ {designed, done} and writes source_type='wiki_doc'
	// so the /knowledge page can list wiki entries distinctly.
	mux.HandleFunc("POST /api/requirements/{id}/wiki-archive", reqH.WikiArchive)
	mux.HandleFunc("POST /api/requirements/{id}/wiki-unarchive", reqH.WikiUnarchive)
	// Report-archive endpoints (主 Agent 汇总报告 + 子任务报告 → knowledge).
	// No RequirePermission — auth middleware is the gate, same as the
	// /archive / /unarchive siblings above.
	mux.HandleFunc("POST /api/requirements/{id}/dev-report/archive", reportArchiveH.ArchiveDevReport)
	mux.HandleFunc("POST /api/requirements/{id}/sub-tasks/{sid}/archive", reportArchiveH.ArchiveSubTaskReport)
	mux.HandleFunc("GET /api/requirements/{id}/report-archives", reportArchiveH.ListArchives)

	// Token usage (per-requirement / per-project aggregation; review rows
	// are recorded but excluded from project totals — surfaced separately).
	mux.HandleFunc("GET /api/usage/requirement/{id}", usageH.Requirement)
	mux.HandleFunc("GET /api/usage/requirement/{id}/rows", usageH.Rows)
	mux.HandleFunc("GET /api/usage/by-requirement", usageH.ByRequirement)
	mux.HandleFunc("GET /api/usage/project/{id}", usageH.Project)
	// By-job usage summary — drives the per-sub-task 🪙 token strip on the
	// SubTaskPanel. Returns the zero-value summary when no token_usage row
	// exists yet (still-running / failed before result event).
	mux.HandleFunc("GET /api/usage/job/{jobId}", usageH.ByJobID)

	// Wizard (requirement refinement + coding via Claude CLI)
	// Three-role stage-gate: analyst → architect → developer.
	mux.HandleFunc("POST /api/wizard/analyst-chat", wizardH.AnalystChat)
	mux.HandleFunc("POST /api/wizard/developer-chat", wizardH.DeveloperChat)
	// 阶段答疑 (stage Q&A) — asks one question against the requirement's
	// design / coding session. The handler forks a dedicated QA session
	// (so the production session stays untouched), dispatches the turn as
	// a background job and returns {job_id, turn_id}; the answer streams
	// through the shared GET /api/wizard/jobs/{id}/stream channel.
	mux.HandleFunc("POST /api/wizard/qa-chat", wizardH.AskStageQA)
	mux.HandleFunc("POST /api/wizard/architect-design", wizardH.ArchitectDesign)
	// Design-doc import — bypasses Claude / JobStore / SSE so the user can
	// paste or upload an externally-generated Markdown plan and land
	// directly in status="designed". The companion /import-design-file
	// endpoint is a stateless multipart reader that returns the raw bytes
	// for the frontend to display before the user confirms the import.
	mux.HandleFunc("PUT /api/wizard/import-design", wizardH.ImportDesign)
	mux.HandleFunc("POST /api/wizard/import-design-file", wizardH.ImportDesignFile)
	// Design-revision routes: version history of a requirement's design
	// plan (see req_11e485759f583db8). requirements.design_docs is the
	// current version; design_revisions holds every version that USED TO
	// BE current, frozen by the wizard's "重新生成技术方案" path so the
	// user can restore a previous plan after a disappointing regenerate.
	// The pattern mirrors the code-review /reviews/{rid}/revisions/* set
	// so the front-end can reuse the same component.
	mux.HandleFunc("GET /api/requirements/{id}/design-revisions", wizardH.ListDesignRevisions)
	mux.HandleFunc("GET /api/requirements/{id}/design-revisions/{n}", wizardH.GetDesignRevision)
	mux.HandleFunc("POST /api/requirements/{id}/design-revisions/{n}/restore", wizardH.RestoreDesignRevision)
	mux.HandleFunc("POST /api/wizard/start-coding", wizardH.StartCoding)
	mux.HandleFunc("POST /api/wizard/adjust-coding", wizardH.AdjustCoding)
	mux.HandleFunc("POST /api/wizard/continue-coding", wizardH.ContinueCoding)
	// 继续设计 — resumes an interrupted architect-design session (--resume
	// design_session_id) and asks Claude to finish the plan. Recovery path
	// for backend restarts / killed runs / proxy errors; the counterpart of
	// continue-coding. Reuses the shared job-stream SSE endpoint.
	mux.HandleFunc("POST /api/wizard/continue-design", wizardH.ContinueDesign)
	// "立即生成方案并开发" — chains architect-design + start-coding back-to-back
	// with per-stage model / Claude-config / Agent-server / branch / split_tasks
	// overrides. Mirrors scheduled design_and_coding but writes no
	// scheduled_tasks row; the chained callbacks only touch requirements.
	mux.HandleFunc("POST /api/wizard/requirements/{id}/design-and-coding", wizardH.RunImmediateDesignAndCoding)
	mux.HandleFunc("GET /api/wizard/jobs/{id}", wizardH.GetJob)
	mux.HandleFunc("GET /api/wizard/jobs/{id}/stream", wizardH.StreamJob)
	mux.HandleFunc("GET /api/wizard/active-jobs", wizardH.GetActiveJobs)

	// Jobs board — the live grid of every running job.
	//   GET /api/jobs         → card list (running + recently finished)
	//   GET /api/jobs/stream  → ONE multiplexed SSE carrying every job's log
	// A single stream is deliberate: browsers cap HTTP/1.1 at 6 concurrent
	// connections per origin, so one stream per tile would stall at the 7th.
	jobsPerm := middleware.RequirePermission(aclSvc, "menu.jobs")
	mux.HandleFunc("GET /api/jobs", jobsPerm(http.HandlerFunc(jobsBoardH.List)).ServeHTTP)
	mux.HandleFunc("GET /api/jobs/stream", jobsPerm(http.HandlerFunc(jobsBoardH.Stream)).ServeHTTP)
	mux.HandleFunc("POST /api/wizard/refine-doc", wizardH.RefineDoc)
	mux.HandleFunc("POST /api/wizard/apply-doc", wizardH.ApplyDoc)
	// Wiki-kind document generator — plan-mode claude that produces a
	// read-only Markdown body, persisted to requirements.wiki_docs (NOT
	// design_docs). Mirrors architect-design's prepare / exec / finalize
	// shape; see handler/wizard_wiki.go for the full rationale.
	mux.HandleFunc("POST /api/wizard/wiki/generate", wizardH.GenerateWikiDoc)

	// Context compression (analyst / architect / coding) — see wizard
	// CompressContext for the SSE protocol and persist semantics. The
	// lightweight GET mirrors a single stage's stored summary + the
	// compressed_at timestamp for the "📦 已压缩" badge.
	mux.HandleFunc("POST /api/wizard/compress-context", wizardH.CompressContext)
	mux.HandleFunc("GET /api/wizard/requirement/{id}/context-summary", wizardH.GetContextSummary)

	// Scheduled tasks (定时任务) — one-shot, future-dated wizard actions
	// (architect-design / start-coding) with a pre-selected model. Five
	// routes: create / list / get / cancel / delete. Shares the wizard's
	// JobStore for execution logs (scheduled_tasks.job_id references
	// /api/wizard/jobs/{id}); execution semantics handled by the
	// internal/scheduler package.
	schedulePerm := middleware.RequirePermission(aclSvc, "menu.projects")
	mux.HandleFunc("POST /api/schedules", schedulePerm(http.HandlerFunc(schedH.Create)).ServeHTTP)
	mux.HandleFunc("GET /api/schedules", schedulePerm(http.HandlerFunc(schedH.List)).ServeHTTP)
	mux.HandleFunc("GET /api/schedules/{id}", schedulePerm(http.HandlerFunc(schedH.Get)).ServeHTTP)
	mux.HandleFunc("PATCH /api/schedules/{id}", schedulePerm(http.HandlerFunc(schedH.Update)).ServeHTTP)
	mux.HandleFunc("POST /api/schedules/{id}/cancel", schedulePerm(http.HandlerFunc(schedH.Cancel)).ServeHTTP)
	mux.HandleFunc("DELETE /api/schedules/{id}", schedulePerm(http.HandlerFunc(schedH.Delete)).ServeHTTP)

	// Sub-task (子任务) endpoints — manually-triggered child agents that
	// fork the requirement's coding_session_id so they share the main
	// agent's context. Three REST routes; SSE streams reuse the existing
	// /api/wizard/jobs/{id}/stream endpoint (sub_task.job_id is the wire
	// that lets SubTaskPanel subscribe to the same event flow as
	// CodingChat).
	mux.HandleFunc("POST /api/requirements/{id}/sub-tasks", wizardH.StartSubTask)
	mux.HandleFunc("GET /api/requirements/{id}/sub-tasks", wizardH.ListSubTasks)
	mux.HandleFunc("GET /api/requirements/{id}/sub-tasks/{sid}", wizardH.GetSubTask)
	mux.HandleFunc("GET /api/requirements/{id}/sub-tasks/{sid}/thinking", wizardH.GetSubTaskThinking)
	// The implementation plan produced by a plan-mode sub-task. Fetched
	// lazily (never part of the list payload); 200 + {content:""} when the
	// row has no plan.
	mux.HandleFunc("GET /api/requirements/{id}/sub-tasks/{sid}/plan", wizardH.GetSubTaskPlan)
	// Convert a finished plan-mode sub-task into the implementation phase,
	// in place. 409 when the row is not a finished plan-mode sub-task.
	mux.HandleFunc("POST /api/requirements/{id}/sub-tasks/{sid}/start-dev", wizardH.StartSubTaskDev)
	// Append a follow-up instruction to an existing sub-task (resumes the
	// parent's claude session via --fork-session). Same scope as
	// AdjustCoding — reuses the spawn helper in wizard.go.
	mux.HandleFunc("POST /api/requirements/{id}/sub-tasks/{sid}/adjust", wizardH.AdjustSubTask)
	// Re-run a FAILED sub-task with its original prompt (optionally switching
	// models). Forks the failed run's source session for a clean retry.
	mux.HandleFunc("POST /api/requirements/{id}/sub-tasks/{sid}/redo", wizardH.RedoSubTask)
	// In-place resume on the SAME session id (--resume parent.SessionID, no
	// fork). Trigger conditions: parent.status ∈ {error, stopped}. Preserves
	// the existing artifact on the row until the new Finish writes over it,
	// so a refresh mid-run still shows the previous report.
	mux.HandleFunc("POST /api/requirements/{id}/sub-tasks/{sid}/continue", wizardH.ContinueSubTask)
	// Cancel a running sub-task's claude subprocess and flip status to
	// "stopped". 501 STOP_REMOTE_NOT_SUPPORTED when the requirement was
	// developed on an Agent server (no kill RPC yet on the worker).
	mux.HandleFunc("POST /api/requirements/{id}/sub-tasks/{sid}/stop", wizardH.StopSubTask)
	// Delete a FAILED sub-task and its descendant subtree, tearing down each
	// row's on-disk claude session JSONL (local os.Remove + remote SSH rm,
	// best-effort). 409 NOT_ERROR when the target isn't failed; 409 HAS_ACTIVE
	// when the subtree still has a running/pending row.
	mux.HandleFunc("DELETE /api/requirements/{id}/sub-tasks/{sid}", wizardH.DeleteSubTask)
	// Manual re-split: resumes the coding session with the decomposition
	// trigger and runs the same parse+dispatch pipeline as StartCoding's
	// auto-orchestrate. Escape hatch for when auto-orchestration produced
	// no children (or the user wants a fresh split).
	mux.HandleFunc("POST /api/requirements/{id}/re-orchestrate", wizardH.ReOrchestrate)
	mux.HandleFunc("POST /api/requirements/{id}/sub-tasks/summary", wizardH.GenerateSubTaskSummary)
	// Per-requirement sub-task SSE stream — emits a "changed" signal whenever
	// any sub_tasks row for the requirement transitions state. The frontend
	// SubTaskPanel subscribes and re-fetches the list on every event so the
	// panel converges within ~1s of a status flip instead of waiting up to
	// 5s for the polling timer. See service.SubTaskEventHub +
	// handler.StreamSubTasks.
	mux.HandleFunc("GET /api/requirements/{id}/sub-tasks/stream", wizardH.StreamSubTasks)
	// Live snapshot of the most recent orchestration_batches row for a
	// requirement. The SubTaskPanel polls this every 3-5s while children
	// are alive to drive the summary-CTA banner; returns the latest batch
	// in any status (dispatching / summarizing / completed / errored) so a
	// finished run still surfaces as "✅ 已完成" rather than vanishing.
	mux.HandleFunc("GET /api/requirements/{id}/orchestration/batch", wizardH.GetOrchestrationBatch)
	// NOTE: /api/requirements/{id}/orchestrate is no longer registered —
	// the old manual "一键编排" endpoint is replaced by StartCoding's auto
	// dispatch (wizard.tryAutoOrchestrate). The main agent outputs
	// [SUBTASKS_READY] as part of its normal decomposition turn and the
	// handler fans out automatically.

	// Merge / PR step (post-coding 合入). Local merge + AI conflict
	// resolution, or push + create-PR link. Jobs reuse the wizard job stream.
	mux.HandleFunc("GET /api/requirements/{id}/merge/state", mergeH.State)
	mux.HandleFunc("POST /api/requirements/{id}/merge/local", mergeH.LocalMerge)
	mux.HandleFunc("POST /api/requirements/{id}/merge/abort", mergeH.Abort)
	mux.HandleFunc("POST /api/requirements/{id}/merge/continue", mergeH.Continue)
	mux.HandleFunc("POST /api/requirements/{id}/merge/resolve", mergeH.Resolve)
	mux.HandleFunc("POST /api/requirements/{id}/merge/push", mergeH.Push)

	// Worktree cleanup — remove a finished/abandoned requirement's isolated
	// dev worktree + branch so parallel dev dirs don't accumulate on disk.
	mux.HandleFunc("POST /api/requirements/{id}/worktree/cleanup", mergeH.Cleanup)

	// Memories
	mux.HandleFunc("GET /api/memories", memoryH.List)
	mux.HandleFunc("POST /api/memories", memoryH.Create)
	mux.HandleFunc("GET /api/memories/{id}", memoryH.Get)
	mux.HandleFunc("PUT /api/memories/{id}", memoryH.Update)
	mux.HandleFunc("DELETE /api/memories/{id}", memoryH.Delete)

	// Knowledge
	mux.HandleFunc("GET /api/knowledge", knowledgeH.List)
	mux.HandleFunc("GET /api/knowledge/search", knowledgeH.Search)
	mux.HandleFunc("POST /api/knowledge", knowledgeH.Create)
	// PDF upload → parse → LLM-polish → knowledge row. multipart/form-data
	// body (field "file" + "project_id"); see KnowledgeHandler.UploadPdf.
	mux.HandleFunc("POST /api/knowledge/upload-pdf", knowledgeH.UploadPdf)
	mux.HandleFunc("GET /api/knowledge/{id}", knowledgeH.Get)
	mux.HandleFunc("PUT /api/knowledge/{id}", knowledgeH.Update)
	mux.HandleFunc("DELETE /api/knowledge/{id}", knowledgeH.Delete)
	// AI-generated architecture / sequence / state diagrams. Source:
	// free-form text + optional kind hint. Upsert by (project_id,
	// source_type='ai_diagram', source_ref=sha256(project+input)[:16]) so a
	// duplicate request refreshes the same row instead of producing parallel
	// copies. Sync (no JobStore) — same shape as report-archive.
	mux.HandleFunc("POST /api/knowledge/generate-diagram", knowledgeH.GenerateDiagram)
	// Plan → knowledge extraction. Frontend DOM-walks the rendered design-doc
	// panel for ```mermaid``` blocks, posts each one here, backend writes a
	// knowledge row per block (no LLM call — the model already emitted the
	// blocks when generating the plan).
	mux.HandleFunc("POST /api/knowledge/extract-diagrams", knowledgeH.ExtractDiagrams)
	mux.HandleFunc("GET /api/knowledge/review/list", knowledgeH.ListForReview)
	mux.HandleFunc("POST /api/knowledge/review/batch", knowledgeH.BatchReview)

	// Apply middleware. Auth sits inside Logger/CORS so unauthenticated
	// requests are still logged and CORS headers are present on 401s.
	// (CORS is outermost so preflight OPTIONS never reaches Auth.)
	//
	// Two mux separation: apiMux is auth-gated (every /api/... route needs
	// a session); spaMux serves the embedded frontend at / and is PUBLIC so
	// the /login page can render before the user signs in. A top-level
	// dispatcher routes by URL prefix.
	apiHandler := middleware.CORS(middleware.Logger(middleware.Auth(aclSvc)(mux)))

	// Register the embedded SPA (frontend/dist via //go:embed) on a separate
	// public mux. Must run AFTER every precise /api/... route is registered
	// on `mux` so the catch-all only fires for non-API paths on the SPA mux.
	// No-ops when no frontend was embedded (backend-only mode via
	// NOVA_SKIP_FRONTEND=1).
	spaMux := http.NewServeMux()
	web.Register(spaMux)

	rootHandler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasPrefix(r.URL.Path, "/api/") {
			apiHandler.ServeHTTP(w, r)
			return
		}
		spaMux.ServeHTTP(w, r)
	})

	port := *portFlag
	if port == "" {
		port = os.Getenv("NOVA_PORT")
	}
	if port == "" {
		port = "9527"
	}

	srv := &http.Server{
		Addr:         ":" + port,
		Handler:      rootHandler,
		ReadTimeout:  15 * time.Second,
		WriteTimeout: 0, // disabled — background jobs and SSE handlers manage their own timeouts
		IdleTimeout:  120 * time.Second,
	}

	// Startup banner: capture pid / ppid / GOMAXPROCS so post-mortem logs of an
	// unexpected exit (SIGKILL we cannot catch) at least pin down whether the
	// process tree was sane. "make run" + "go run" wrappers strip some env, so
	// the parent pid is the most useful single value here.
	log.Printf("[startup] pid=%d ppid=%d GOMAXPROCS=%d subTaskConcurrency=%d", os.Getpid(), os.Getppid(), runtime.GOMAXPROCS(0), subTaskConcurrency)

	// Graceful shutdown. SIGINT / SIGTERM get the full 30s drain so in-flight
	// claude child processes can flush their session jsonl (StreamCmd sets
	// WaitDelay to give them 5s soft-exit). SIGHUP (e.g. terminal disconnect
	// under "make run") gets only 2s — terminal detachment is almost always
	// the user walking away, not a planned stop, so we shouldn't block.
	go func() {
		sigCh := make(chan os.Signal, 1)
		signal.Notify(sigCh, syscall.SIGINT, syscall.SIGTERM, syscall.SIGHUP)
		sig := <-sigCh
		shutdownTimeout := 30 * time.Second
		if sig == syscall.SIGHUP {
			shutdownTimeout = 2 * time.Second
		}
		log.Printf("[shutdown] received signal=%v, draining (timeout=%s)...", sig, shutdownTimeout)
		ctx, cancel := context.WithTimeout(context.Background(), shutdownTimeout)
		defer cancel()
		srv.Shutdown(ctx)
		// Stop the scheduled-task poller after the HTTP server is down so
		// any in-flight dispatcher finishes writing its job_log before we
		// tear everything down. Stop() waits up to 2s for the loop to exit.
		schedulerRunner.Stop()
		// Signal the claude children this backend spawned, so they exit with
		// their session jsonl intact instead of being re-parented to launchd
		// and continuing to edit the requirement's worktree after the
		// backend is gone. The pid is persisted per sub-task row, so even a
		// child that outlives this process is found by the next boot's
		// orphan reaper.
		if n := sharedJobs.CancelAll(); n > 0 {
			log.Printf("[shutdown] signalled %d running agent process(es)", n)
		}
	}()

	log.Printf("Server listening on http://localhost:%s", port)
	if err := srv.ListenAndServe(); err != http.ErrServerClosed {
		log.Fatalf("Server error: %v", err)
	}
}

// runMigration implements the `-migrate` CLI command: copy all data from a
// SQLite file into the configured target database, print a per-table report,
// and exit.
func runMigration(from string) {
	cfg := db.LoadConfig()
	if db.Dialect(cfg.Driver) == db.SQLite || cfg.Driver == "" {
		log.Fatal("-migrate requires a MySQL/PostgreSQL target: set NOVA_DB_DRIVER+NOVA_DB_DSN or save a config in the settings UI first")
	}

	src, err := db.OpenSQLite(from)
	if err != nil {
		log.Fatalf("open source sqlite %s: %v", from, err)
	}
	defer src.Close()

	dst, err := db.Init(cfg) // opens + creates schema on the target
	if err != nil {
		log.Fatalf("connect target: %v", err)
	}
	defer dst.Close()

	log.Printf("Migrating %s → %s ...", from, cfg.Driver)
	stats, err := db.Migrate(src, dst, func(msg string) { log.Printf("[migrate] %s", msg) })
	if err != nil {
		log.Fatalf("migration failed: %v", err)
	}
	inserted, skipped := 0, 0
	for _, st := range stats {
		inserted += st.Inserted
		skipped += st.Skipped
	}
	log.Printf("Migration complete: %d rows inserted, %d skipped across %d tables. Restart the server to switch to %s.",
		inserted, skipped, len(stats), cfg.Driver)
}
