package model

import "time"

type Project struct {
	ID                string     `json:"id"`
	Name              string     `json:"name"`
	LocalPath         string     `json:"local_path"`
	RemoteURL         string     `json:"remote_url"`
	Status            string     `json:"status"`
	DefaultBranch     string     `json:"default_branch"`
	ProjectType       string     `json:"project_type"`
	ClaudeFiles       string     `json:"claude_files"`
	PlatformType      string     `json:"platform_type"`
	PlatformTokenID   string     `json:"platform_token_id"`
	AddedAt           time.Time  `json:"added_at"`
	UpdatedAt         time.Time  `json:"updated_at"`
	LastScannedAt     *time.Time `json:"last_scanned_at,omitempty"`
	DeletedAt         *string    `json:"deleted_at,omitempty"`
	DeletedDir        int        `json:"deleted_dir"`
	Description       string     `json:"description"`
	DescriptionManual bool       `json:"description_manual"`
	DescriptionHash   string     `json:"-"`
	// ClaudeProjectSlug is the directory name Claude CLI assigned to this
	// project under ~/.claude/projects/<slug>/. Cached on first local
	// start-coding (DiscoverAndCacheClaudeProjectSlug); read by the Agent
	// Server path (handler/wizard.go runRemoteCoding) to map the local
	// session dir to the remote cwd's slug for SFTP session sync. Empty
	// until discovered.
	ClaudeProjectSlug string `json:"claude_project_slug,omitempty"`
	// Commit language preference driving the "提交/PR 遵循项目历史风格"
	// pipeline. CommitLang is the auto-detected dominant language of the
	// project's git history (zh / en / mixed / ""). CommitLangOverride is
	// the user-pinned value and always wins over CommitLang when non-empty.
	// CommitLangSource records who set CommitLang ("auto" via scanner,
	// "manual" via override API, "" never written). CommitLangUpdatedAt is
	// the last successful write timestamp. Consumed by the wizard push
	// sub-task prompt, the pr_author role, and the frontend style chip.
	CommitLang          string     `json:"commit_lang,omitempty"`
	CommitLangOverride  string     `json:"commit_lang_override,omitempty"`
	CommitLangSource    string     `json:"commit_lang_source,omitempty"`
	CommitLangUpdatedAt *time.Time `json:"commit_lang_updated_at,omitempty"`
	// Commit-message source strategy for the "完成开发 → 提交推送" pipeline.
	// CommitMode is one of the values in project_commit_mode.go (script_only /
	// llm_only / script_first / llm_first). CommitScript is the user-configured
	// shell snippet whose stdout becomes the commit message in script_only +
	// script_first paths; empty in llm_only mode. Read by
	// handler.mergeGenerate (strategy dispatch) when the user hasn't filled
	// body.commit_message on /merge/local or /merge/push. Persisted to the
	// projects row by service.ProjectService.SetCommitPushConfig.
	CommitMode   string `json:"commit_mode,omitempty"`
	CommitScript string `json:"commit_script,omitempty"`
	// Commit/PR convention preset + free-text supplements, layered on top
	// of CommitLangOverride above (that one says WHICH language, these say
	// WHICH format). Written by service.ProjectService.SetCommitStyle from
	// the 「提交风格」card on the project overview, read by every prompt
	// generation path via service.BuildCommitStyleRules.
	//
	// CommitStylePreset is one of the values in project_commit_style.go
	// (none / conventional / custom); the empty string is the
	// never-configured state that renders to "inject nothing". Preset
	// intentionally does NOT decide the language — the same
	// `type(scope): subject` shape is rendered with a zh or an en example
	// depending on the resolved commit language.
	CommitStylePreset string `json:"commit_style_preset,omitempty"`
	// CommitStyleCustom is the user's own rules text (capped at
	// model.CommitStyleCustomMaxLen). Appended after the preset's rendered
	// sections when preset = conventional; used verbatim when preset =
	// custom; ignored when preset is "" / none. Blank for most projects.
	CommitStyleCustom string `json:"commit_style_custom,omitempty"`
	// Repo-sync trail for the "方案设计前同步仓库到工作目录" wizard prologue.
	// LastSyncedAt is the timestamp of the most recent clone/fetch attempt
	// (best-effort — failure still stamps the column). LastSyncedCommit is the
	// short SHA of origin/<defaultBranch> after the last successful sync
	// (empty until first sync). SyncStatus is the terminal state of the most
	// recent sync attempt: 'idle' = never synced, 'ok' = success, 'error' =
	// last attempt failed (see service.SyncStatusIdle/OK/Error constants).
	// Surfaced via GET /api/projects/{id} so the ProjectDetail badge and the
	// architect-design "24h stale" hint can read it without a new endpoint.
	LastSyncedAt     *time.Time `json:"last_synced_at,omitempty"`
	LastSyncedCommit string     `json:"last_synced_commit"`
	SyncStatus       string     `json:"sync_status"` // idle | ok | error
	// Requirement / issue / idea counts for the project, surfaced on the
	// /projects list page. They are DERIVED AT READ TIME from the requirements
	// table, bucketed by kind: 'requirement' → RequirementCount, 'issue' →
	// IssueCount, 'idea' → IdeaCount. An empty kind (a legacy row written
	// before the kind column existed) counts as 'requirement'; the 'wiki' kind
	// counts in none of the three; status is not filtered, so archived
	// requirements still count.
	//
	// The three same-named columns on the `projects` row are VESTIGIAL: they
	// were introduced as denormalized counters, but the creation-time snapshot
	// writer was never implemented, so nothing ever wrote them and they always
	// held 0 — which is why the list page rendered 0 / 0 / 0 for every
	// project. They are neither read nor written any more; `requirements` is
	// the single source of truth.
	//
	// service.requirementCountsExpr is the authoritative definition of the
	// bucketing rules — keep this comment in sync with it.
	RequirementCount int `json:"requirement_count"`
	IssueCount       int `json:"issue_count"`
	IdeaCount        int `json:"idea_count"`
	// Starred is a per-user flag, not a column on projects — it is derived by
	// ListForUser's LEFT JOIN against project_stars for the calling user.
	// Always false on the internal List() / unauthenticated paths and on
	// single-row reads (Get / getAny), which don't know the caller.
	Starred bool `json:"starred"`
}

// LocalGitChild is one git repository found directly under a probed
// directory. Only the immediate children are listed (no recursion) so a
// probe never walks a whole filesystem tree.
type LocalGitChild struct {
	Path string `json:"path"`
	Name string `json:"name"`
}

// LocalPathProbe is the result of GET /api/projects/probe-local — a
// read-only inspection of a path the user typed on the add-project page.
//
// It tells the frontend whether the path is a git repository, which remote
// it points at, which branch the remote's HEAD tracks, and whether the
// project was already registered. The probe never mutates the repository.
type LocalPathProbe struct {
	// Path is the normalized absolute path that was probed.
	Path string `json:"path"`
	// Exists reports whether the path exists on disk.
	Exists bool `json:"exists"`
	// IsDir reports whether the path is a directory.
	IsDir bool `json:"is_dir"`
	// IsGit reports whether the path holds a git repository (.git may be a
	// directory or a file — the latter is a linked worktree / submodule).
	IsGit bool `json:"is_git"`
	// Name is the base name of the path.
	Name string `json:"name"`
	// OriginURL is the repository's `origin` remote with any embedded
	// credentials stripped. Empty when the repository has no origin.
	OriginURL string `json:"origin_url"`
	// DefaultBranch is the branch origin/HEAD points at, falling back to the
	// currently checked-out branch. Empty when neither is known.
	DefaultBranch string `json:"default_branch"`
	// AlreadyAdded reports whether an active project already occupies this
	// path.
	AlreadyAdded bool `json:"already_added"`
	// GitChildren lists the git repositories directly under a non-git
	// directory, so the user can pick one without typing the full path.
	GitChildren []LocalGitChild `json:"git_children"`
}

// AddProjectRequest is the body of POST /api/projects.
//
// Three modes are supported:
//
//  1. Remote, default target — RemoteURL set, LocalPath empty: the server
//     clones the repository into ~/workspace/<repo-name>.
//  2. Remote, explicit target — RemoteURL and LocalPath both set: the
//     server clones into LocalPath, which must not exist or must be an
//     empty directory.
//  3. Local repository — LocalPath set, RemoteURL empty: the server
//     registers an already-cloned git repository as-is (no clone, no write).
//     The origin remote and base branch are detected automatically.
//
// To authenticate to a private remote, supply PlatformType + PlatformTokenID
// — the same token record created under 设置 → 平台 Token. The token is
// consumed for the clone only; subsequent git operations inside the worktree
// rely on the credentials git caches in the local repo config.
type AddProjectRequest struct {
	// LocalPath is the on-disk location. In mode 1 it is derived from the
	// remote URL; in modes 2 and 3 it is user-supplied.
	LocalPath string `json:"local_path"`
	// RemoteURL is the git remote to clone (modes 1 and 2).
	RemoteURL string `json:"remote_url"`
	// InitGit runs `git init` when the target is not yet a repository. Only
	// meaningful for mode 3 (and for the wizard's new-directory flow) —
	// mode 3 rejects a non-git directory when InitGit is false.
	InitGit bool `json:"init_git"`
	// Branch is the clone branch in mode 2, and the base branch override in
	// mode 3 (where it defaults to the detected base branch).
	Branch string `json:"branch,omitempty"`
	// "github" | "gitlab" | "gitea" — required when PlatformTokenID is set.
	PlatformType string `json:"platform_type,omitempty"`
	// tok_xxx — when set, used to authenticate the clone and persisted on
	// the project row for later PR review.
	PlatformTokenID string `json:"platform_token_id,omitempty"`
}

type DashboardData struct {
	TotalProjects  int            `json:"total_projects"`
	ActiveReqs     int            `json:"active_requirements"`
	PendingReviews int            `json:"pending_reviews"`
	WeeklyCommits  int            `json:"weekly_commits"`
	Projects       []Project      `json:"projects"`
	RecentActivity []ActivityItem `json:"recent_activity"`
}

type ActivityItem struct {
	ProjectName string `json:"project_name"`
	ProjectID   string `json:"project_id"`
	Action      string `json:"action"`
	Detail      string `json:"detail"`
	Timestamp   string `json:"timestamp"`
}
