package handler

import (
	"context"
	"encoding/json"
	"fmt"
	"log"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/novaworkbench/backend/internal/db"
	"github.com/novaworkbench/backend/internal/llm"
	"github.com/novaworkbench/backend/internal/model"
	"github.com/novaworkbench/backend/internal/platform"
	promptpkg "github.com/novaworkbench/backend/internal/prompt"
	"github.com/novaworkbench/backend/internal/service"
	"github.com/novaworkbench/backend/internal/store"
)

// MergeHandler implements the post-coding "合入" (merge / PR) step. After
// start-coding leaves the working tree on the dev branch (feat/<req_id>) with
// possibly uncommitted changes, the user chooses one of two paths:
//  1. local merge — commit + merge dev into a target branch (default main),
//     with AI-assisted conflict resolution when the merge hits conflicts;
//  2. push + PR — commit + push the dev branch to origin and surface a quick
//     "create PR" link built from the repo's remote URL.
//
// All long-running work (merge, push, AI conflict resolution, conclude) runs as
// a JobStore job streamed via the existing /api/wizard/jobs/{id}[/stream]
// endpoints — same pattern as start-coding. The repo state (checked-out
// branch, mid-merge MERGE_HEAD) lives on disk, so a backend restart between
// steps is recoverable: /merge/state reads the real git state.
type MergeHandler struct {
	db            *db.DB
	projectSvc    *service.ProjectService
	reqSvc        *service.RequirementService
	llm           *llm.Gateway
	jobs          *store.JobStore
	roleSvc       *service.RoleService
	platformSvc   *service.PlatformTokenService
	jobLogSvc     *service.JobLogService
	claudeCfg     *service.ClaudeConfigService
	usageSvc      usageRecorder
	subTaskSvc    *service.SubTaskService
	subTaskRunner *SubTaskRunner
	// agentSvrSvc resolves the Agent server a requirement was developed on.
	// Non-nil enables the remote push / cleanup paths (see merge_agent.go);
	// nil keeps every requirement on the local git path.
	agentSvrSvc *service.AgentServerService
	// settingSvc exposes the settings KV, which carries the project
	// CLAUDE.md injection policy (see handler/claude_doc_injection.go).
	settingSvc *service.SettingService
	// gitCredSvc injects the project's platform token into the merge-stage
	// `git fetch origin <base>` (defect point 3). BuildEnv returns
	// (nil, noop, nil) for SSH remotes / projects without a token so a
	// misconfigured project degrades to ambient credentials instead of
	// erroring.
	gitCredSvc *service.GitCredentialService
}

func NewMergeHandler(database *db.DB, projectSvc *service.ProjectService, reqSvc *service.RequirementService, llmGateway *llm.Gateway, jobs *store.JobStore, roleSvc *service.RoleService, platformSvc *service.PlatformTokenService, jobLogSvc *service.JobLogService, claudeCfg *service.ClaudeConfigService, usageSvc usageRecorder, subTaskSvc *service.SubTaskService, subTaskRunner *SubTaskRunner, agentSvrSvc *service.AgentServerService, gitCredSvc *service.GitCredentialService) *MergeHandler {
	return &MergeHandler{
		db:            database,
		projectSvc:    projectSvc,
		reqSvc:        reqSvc,
		llm:           llmGateway,
		jobs:          jobs,
		roleSvc:       roleSvc,
		platformSvc:   platformSvc,
		jobLogSvc:     jobLogSvc,
		claudeCfg:     claudeCfg,
		usageSvc:      usageSvc,
		subTaskSvc:    subTaskSvc,
		subTaskRunner: subTaskRunner,
		agentSvrSvc:   agentSvrSvc,
		gitCredSvc:    gitCredSvc,
	}
}

// SetSettingService wires the settings KV into the Merge handler.
//
// The project CLAUDE.md injection policy lives in the settings KV (see
// handler/claude_doc_injection.go). It is a setter rather than a constructor
// argument so the existing NewMergeHandler call shape — and its tests — stay
// put.
func (h *MergeHandler) SetSettingService(svc *service.SettingService) {
	h.settingSvc = svc
}

// mergeClaudeDoc resolves the project-level CLAUDE.md injection for a
// merge-stage run.
//
// The merge stage resolves CONFLICTS in the user's repository, so it must
// work against the project's own conventions — the same conventions the
// coding stage that produced the changes worked against.
func (h *MergeHandler) mergeClaudeDoc(projectID, workDir string) claudeDocInjection {
	if h.projectSvc == nil {
		return claudeDocInjection{}
	}
	return resolveClaudeDocInjection(h.projectSvc, h.settingSvc, projectID, workDir)
}

// activeConfigMeta returns the currently-active claude config's id + currency
// for cost attribution on token_usage rows. Best-effort: empty on no config /
// any lookup error, so a pricing gap never blocks a merge.
func (h *MergeHandler) activeConfigMeta() (id, currency string) {
	if h.claudeCfg == nil {
		return "", ""
	}
	c, err := h.claudeCfg.ActiveConfig()
	if err != nil || c == nil {
		return "", ""
	}
	return c.ID, c.Currency
}

// persistJob saves the finished job's full log to job_logs so it survives a
// backend restart (the in-memory JobStore is lost on restart). Mirrors the
// defer pattern used by start-coding / review. Best-effort: errors are logged
// and never break the goroutine. model is the effective model the claude CLI
// ran with (empty when the role had no model override → CLI default).
func (h *MergeHandler) persistJob(job *store.Job, reqID, model string) {
	if h.jobLogSvc == nil {
		return
	}
	lines, status, exitCode := job.Snapshot()
	if perr := h.jobLogSvc.Save(job.ID, reqID, string(status), exitCode, job.StartedAt, job.FinishedAt, lines, model, job.ErrorKind); perr != nil {
		log.Printf("[merge] failed to persist job log %s: %v", job.ID, perr)
	}
}

// roleConfig loads a role's system prompt + model + the Claude config the
// role is bound to (developer for conflict resolution, pr_author for PR
// summary). On miss it returns empty strings so a broken role config never
// blocks the merge/PR flow.
func (h *MergeHandler) roleConfig(key string) (systemPrompt, model, configID string) {
	r, err := h.roleSvc.GetByKey(key)
	if err != nil {
		log.Printf("[merge] role %q not found, using CLI defaults: %v", key, err)
		return "", "", ""
	}
	cfg, _ := h.claudeCfg.ResolveRoleConfig(r)
	cid := ""
	if cfg != nil {
		cid = cfg.ID
	}
	return r.SystemPrompt, r.Model, cid
}

// loadReqProject resolves the requirement + its project (LocalPath /
// DefaultBranch / PlatformType). Shared by every endpoint. Returns the
// requirement row too — its BranchName/WorktreePath drive worktree isolation.
//
// defaultBranch follows the precedence chain the user sees in the UI:
// the design-stage base stamp on the requirement row (reqRow.BaseBranch)
// wins when present, otherwise the project's stored DefaultBranch,
// otherwise the literal "main" sentinel. The merge stage uses this value
// as both the git merge target AND the PR base — so picking a non-default
// base at design time now flows through to the PR without any extra wiring.
func (h *MergeHandler) loadReqProject(w http.ResponseWriter, r *http.Request) (reqRow *model.Requirement, projectPath, defaultBranch, platformType string, ok bool) {
	reqID := r.PathValue("id")
	reqRow, err := h.reqSvc.Get(reqID)
	if err != nil {
		writeError(w, http.StatusNotFound, "REQ_NOT_FOUND", "需求不存在")
		return nil, "", "", "", false
	}
	project, err := h.projectSvc.Get(reqRow.ProjectID)
	if err != nil || project.LocalPath == "" {
		writeError(w, http.StatusNotFound, "PROJECT_NOT_FOUND", "项目路径不存在")
		return nil, "", "", "", false
	}
	db := reqRow.BaseBranch
	if db == "" {
		db = project.DefaultBranch
	}
	if db == "" {
		db = "main"
	}
	return reqRow, project.LocalPath, db, project.PlatformType, true
}

// ── git helpers (all run with git -C <dir>) ────────────────────────────────

// gitDefaultTimeout bounds the helpers that have no explicit budget.
//
// These calls are mostly local plumbing (rev-parse / status / add), but they
// share the failure mode of the networked ones: `git` spawns helpers that can
// wedge the stdout pipe, and a helper that never exits used to hang the
// caller forever. Five minutes is far above any legitimate local git call
// and far below "the user gave up".
//
// A var (not a const) so the tests can shrink it — see git_process_test.go.
var gitDefaultTimeout = 5 * time.Minute

// gitRun runs a git command in dir and returns trimmed stdout. On failure the
// error carries trimmed stderr so the caller can surface it.
func gitRun(dir string, args ...string) (string, error) {
	return gitRunCtx(context.Background(), gitDefaultTimeout, dir, nil, args...)
}

// gitRunIdentity is gitRun with optional committer/author identity injected
// via `-c user.name=...` / `-c user.email=...`. Either side may be empty —
// the empty side is skipped and git falls back to its own config lookup.
// This matters for subcommands that CREATE commits (merge --no-edit, etc.):
// commitAll handles its own injection but the read-only helper can't know
// whether the caller is about to create a commit, so the merge paths use
// this variant explicitly.
func gitRunIdentity(dir, gitName, gitEmail string, args ...string) (string, error) {
	full := []string{"-C", dir}
	if gitName != "" {
		full = append(full, "-c", "user.name="+gitName)
	}
	if gitEmail != "" {
		full = append(full, "-c", "user.email="+gitEmail)
	}
	full = append(full, args...)
	return gitRunCtx(context.Background(), gitDefaultTimeout, dir, nil, full[2:]...)
}

// gitRunWithEnv is gitRun with an arbitrary extra-env slice ("KEY=VALUE"
// pairs) appended after os.Environ(). Used by mergeAndResolveBase to inject
// the project's platform token (via GIT_ASKPASS) into the merge-stage
// `git fetch origin <base>` call so private HTTPS repos can be fetched
// without falling back to ambient credentials. Failures return trimmed
// stderr so the caller can surface them; best-effort semantics are the
// caller's responsibility (the merge stage logs the failure and skips the
// merge gate).
func gitRunWithEnv(dir string, env []string, args ...string) (string, error) {
	return gitRunCtx(context.Background(), gitDefaultTimeout, dir, env, args...)
}

// gitRunCtx is the single git execution primitive: it runs `git -C <dir>
// <args>` under a context deadline and returns trimmed stdout.
//
// Every git helper in this package funnels through it so that the process
// hardening lives in exactly one place:
//
//   - the child runs in its own process group and the group is SIGKILLed
//     when the deadline fires (git's `git-remote-https` / ssh grandchildren
//     would otherwise survive and hold the stdout pipe open), and
//   - cmd.WaitDelay bounds the wait on those pipes, so even a leaked
//     grandchild cannot wedge the caller forever.
//
// Without this, `git fetch` / `git push` against an unreachable remote hung
// the request indefinitely — the "拆分确认" button sat on "创建中…" with no
// error and no timeout. See git_process_unix.go.
func gitRunCtx(parent context.Context, timeout time.Duration, dir string, env []string, args ...string) (string, error) {
	ctx, cancel := context.WithTimeout(parent, timeout)
	defer cancel()
	full := append([]string{"-C", dir}, args...)
	cmd := exec.CommandContext(ctx, "git", full...)
	var stdout, stderr strings.Builder
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	if len(env) > 0 {
		cmd.Env = append(os.Environ(), env...)
	}
	configureGitProcess(cmd)
	if err := cmd.Run(); err != nil {
		return stdout.String(), fmt.Errorf("%s: %w", strings.TrimSpace(stderr.String()), err)
	}
	return strings.TrimSpace(stdout.String()), nil
}

func currentBranch(dir string) string {
	out, err := gitRun(dir, "rev-parse", "--abbrev-ref", "HEAD")
	if err != nil {
		return ""
	}
	return out
}

// devBranchAndDir resolves the dev branch name and the directory where it is
// checked out for a requirement. For an isolated-worktree requirement whose
// worktree still exists this is the stored branch name + worktree path; in any
// other case (legacy requirement, or a worktree that was removed out-of-band)
// it falls back to the main checkout's current branch + the project directory.
//
// Drift guard: a non-empty reqRow.WorktreePath that does NOT match
// WorktreePath(projectPath, reqID) is treated as a stale row pointing at
// another requirement's directory. We log a warning and collapse to
// projectPath so merge / push never runs git commands in the wrong checkout
// (req_c46e8d66491ae3a2 → req_cd5079181af7335a symptom). The persisted row
// is left alone here — anchorWorktree on the next coding run will clear it
// once it notices the mismatch.
func devBranchAndDir(reqRow *model.Requirement, projectPath string) (dev, dir string) {
	dir = projectPath
	dev = currentBranch(projectPath)
	if reqRow.WorktreePath != "" {
		if matches, expected := WorktreePathMatches(reqRow.ID, reqRow.WorktreePath, projectPath); !matches {
			log.Printf("[merge] %s: drifted worktree_path %q (expected %q) — collapsing to project dir",
				reqRow.ID, reqRow.WorktreePath, expected)
		} else if _, err := os.Stat(reqRow.WorktreePath); err == nil {
			dir = reqRow.WorktreePath
			dev = reqRow.BranchName
		}
	}
	return dev, dir
}

// uncommittedFiles returns the porcelain status entries (one per changed file,
// path only). Empty when the tree is clean.
func uncommittedFiles(dir string) []string {
	out, err := gitRun(dir, "status", "--porcelain")
	if err != nil {
		return nil
	}
	var files []string
	for _, line := range strings.Split(out, "\n") {
		if len(line) < 3 {
			continue
		}
		files = append(files, strings.TrimSpace(line[3:]))
	}
	return files
}

func conflictedFiles(dir string) []string {
	out, err := gitRun(dir, "diff", "--name-only", "--diff-filter=U")
	if err != nil {
		return nil
	}
	var files []string
	for _, l := range strings.Split(out, "\n") {
		if l = strings.TrimSpace(l); l != "" {
			files = append(files, l)
		}
	}
	return files
}

// midMerge reports whether a merge is in progress (MERGE_HEAD exists).
func midMerge(dir string) bool {
	_, err := gitRun(dir, "rev-parse", "-q", "--verify", "MERGE_HEAD")
	return err == nil
}

// aheadBehind returns (ahead, behind) of dev relative to target: how many
// commits dev has that target doesn't, and vice versa.
func aheadBehind(dir, target, dev string) (ahead, behind int) {
	out, err := gitRun(dir, "rev-list", "--left-right", "--count", target+"..."+dev)
	if err != nil {
		return 0, 0
	}
	parts := strings.Fields(out)
	if len(parts) >= 1 {
		behind, _ = strconv.Atoi(parts[0]) // left = target (commits in target not in dev)
	}
	if len(parts) >= 2 {
		ahead, _ = strconv.Atoi(parts[1]) // right = dev (commits in dev not in target)
	}
	return ahead, behind
}

func remoteURL(dir string) string {
	out, err := gitRun(dir, "config", "--get", "remote.origin.url")
	if err != nil {
		return ""
	}
	return out
}

// commitAll stages everything and commits with msg. Returns committed=true if a
// commit was created; false (clean tree, nothing to commit) is NOT an error.
// gitName / gitEmail, when non-empty, are injected as `-c user.name=...` /
// `-c user.email=...` to give the commit a stable identity on hosts that have
// no global git config (notably Docker containers without ~/.gitconfig mounted).
// Either may be empty — the empty side is skipped and git falls back to its
// own config lookup, which keeps existing behaviour on developer machines.
// signKeyID / gpgProgram, when both non-empty, opt the commit into GPG
// signing via three extra `-c` flags. When either is empty no signing flag
// is added — behaviour matches the no-2 signature byte-for-byte so existing
// callers (and unconfigured users) see no change.
func commitAll(dir, msg, gitName, gitEmail, signKeyID, gpgProgram string) (committed bool, err error) {
	if _, err := gitRun(dir, "add", "-A"); err != nil {
		return false, err
	}
	// Detect a clean tree via porcelain status before committing. This is
	// locale-independent — matching git's "nothing to commit" message fails on a
	// localized git (e.g. "无文件要提交，工作区干净"), which surfaces as an
	// empty-stderr "exit status 1".
	out, err := gitRun(dir, "status", "--porcelain")
	if err != nil {
		return false, err
	}
	if strings.TrimSpace(out) == "" {
		return false, nil
	}

	// Build `git -C <dir> [-c user.name=...] [-c user.email=...] [-c signing...]
	// commit -m <msg>`. Args are passed as a string slice (no shell), so
	// spaces / quotes in the identity are safe.
	gitArgs := []string{"-C", dir}
	if gitName != "" {
		gitArgs = append(gitArgs, "-c", "user.name="+gitName)
	}
	if gitEmail != "" {
		gitArgs = append(gitArgs, "-c", "user.email="+gitEmail)
	}
	if signKeyID != "" && gpgProgram != "" {
		gitArgs = append(gitArgs,
			"-c", "commit.gpgsign=true",
			"-c", "user.signingkey="+signKeyID,
			"-c", "gpg.program="+gpgProgram,
		)
	}
	gitArgs = append(gitArgs, "commit", "-m", msg)
	cmd := exec.Command("git", gitArgs...)
	var stdout, stderr strings.Builder
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	if err := cmd.Run(); err != nil {
		// Map gpg-specific stderr into the same Chinese error lines the
		// remote path uses, so users see actionable hints no matter where
		// the failure happened. Empty classifier output falls back to the
		// raw stderr.
		if hint := classifyGitSignFailure(stderr.String()); hint != "" {
			return false, fmt.Errorf("%s: %w", hint, err)
		}
		return false, fmt.Errorf("%s: %w", strings.TrimSpace(stderr.String()), err)
	}
	return true, nil
}

// resolveLocalGPGSigning provisions a temp GPG home + wrapper for the given
// dev directory and returns the (signing keyid, gpg.program wrapper path,
// idempotent cleanup) the merge flow must thread through commitAll and any
// Claude-driven git commit.
//
// Four non-fatal outcomes all collapse to ( "", "", noopCleanup, nil ):
//   - requirement / project / token chain is incomplete (no token bound);
//   - the token exists but has GPG disabled (gpg_enabled = 0);
//   - GPG is enabled but no private key has been uploaded yet;
//   - the project platform_token_id is empty.
//
// Two outcomes are returned with err != nil so the caller can log them:
//   - decryption failure (master key lost / ciphertext corruption);
//   - provisionLocalGPG failure (gpg missing, wrong passphrase, disk full).
//
// In every "not configured" branch the function returns a noopCleanup so the
// caller can `defer cleanup()` unconditionally. This keeps the merge code
// path identical to the pre-GPG behaviour when the user hasn't opted in:
// no extra `-c` flags, no extra log lines, no extra filesystem writes.
//
// On success, gpgProgram is `<gnupgHome>/git-gpg-wrapper` — the same wrapper
// the wizard-coding path writes — so any subprocess that picks up the
// worktree-level `commit.gpgsign=true` config (most importantly Claude's
// own `git commit --no-edit` in aiResolveConflicts) signs through the same
// keyring without any further wiring.
func resolveLocalGPGSigning(h *MergeHandler, reqRow *model.Requirement, devDir string, job *store.Job) (keyID, gpgProgram string, cleanup func(), err error) {
	noopCleanup := func() {}
	if reqRow == nil || h.projectSvc == nil || h.platformSvc == nil {
		return "", "", noopCleanup, nil
	}
	project, pErr := h.projectSvc.Get(reqRow.ProjectID)
	if pErr != nil || project == nil || project.PlatformTokenID == "" {
		return "", "", noopCleanup, nil
	}
	enabled, _, armored, passphrase, matErr := h.platformSvc.GPGSigningMaterial(project.PlatformTokenID)
	if matErr != nil {
		return "", "", noopCleanup, fmt.Errorf("读取签名材料失败：%w", matErr)
	}
	if !enabled || armored == "" {
		return "", "", noopCleanup, nil
	}
	gitName, gitEmail := h.gitIdentityForReq(reqRow)

	// Resolve the base repository path (parent of the shared git dir). For a
	// non-worktree checkout this equals devDir; for a worktree-isolated
	// requirement it points back to the main checkout, which is what
	// `git config --worktree` is conceptually attached to. rev-parse returns
	// an absolute path, so the `..` walks the same way in both cases.
	baseRepo := devDir
	if common, gErr := gitRun(devDir, "rev-parse", "--git-common-dir"); gErr == nil {
		common = strings.TrimSpace(common)
		if common != "" {
			if abs, absErr := filepath.Abs(common); absErr == nil {
				baseRepo = filepath.Dir(abs)
			}
		}
	}

	gnupgHome, keyID, signCleanup, provErr := provisionLocalGPG(devDir, baseRepo, armored, passphrase, gitName, gitEmail)
	if provErr != nil {
		return "", "", noopCleanup, provErr
	}
	if job != nil {
		// One info line, only when signing actually fires — unconfigured
		// users see no change from before this feature was added.
		job.Append(store.LogLine{Type: "message", Content: "🔐 本次提交将带 GPG 签名（keyid=" + keyID + "）"})
	}
	return keyID, gnupgHome + "/git-gpg-wrapper", signCleanup, nil
}

// parseRemote splits a remote URL into platform, webBase, owner, repo.
// Handles git@host:o/r[.git], ssh://git@host:port/o/r[.git], https://host/o/r[.git].
func parseRemote(rawURL, fallbackPlatform string) (platform, webBase, owner, repo string) {
	host, op, rp := "", "", ""
	if strings.HasPrefix(rawURL, "git@") {
		// git@github.com:owner/repo.git
		rest := strings.TrimPrefix(rawURL, "git@")
		if at := strings.Index(rest, "@"); at == -1 {
			if idx := strings.Index(rest, ":"); idx >= 0 {
				host = rest[:idx]
				op, rp = splitOwnerRepo(rest[idx+1:])
			}
		}
	} else if strings.HasPrefix(rawURL, "ssh://") {
		// ssh://git@host:port/o/r.git  or  ssh://git@host/o/r.git
		u, err := url.Parse(rawURL)
		if err == nil {
			host = u.Hostname()
			op, rp = splitOwnerRepo(strings.TrimPrefix(u.Path, "/"))
		}
	} else {
		// https://host/o/r.git  (also http://)
		u, err := url.Parse(rawURL)
		if err == nil {
			host = u.Hostname()
			op, rp = splitOwnerRepo(strings.TrimPrefix(u.Path, "/"))
		}
	}
	owner, repo = op, rp

	// platform: explicit fallback first, else infer from host.
	platform = fallbackPlatform
	if platform == "" {
		switch {
		case host == "github.com":
			platform = "github"
		case strings.Contains(host, "gitlab"):
			platform = "gitlab"
		default:
			platform = "gitea" // reasonable default for self-hosted
		}
	}
	if host == "github.com" {
		webBase = "https://github.com"
	} else if host != "" {
		webBase = "https://" + host
	} else if platform == "github" {
		webBase = "https://github.com"
	}
	return platform, webBase, owner, repo
}

// splitOwnerRepo takes "owner/repo.git" or "owner/repo" and returns the parts.
func splitOwnerRepo(s string) (owner, repo string) {
	s = strings.TrimSuffix(s, ".git")
	s = strings.TrimSuffix(s, "/")
	if i := strings.Index(s, "/"); i >= 0 {
		return s[:i], s[i+1:]
	}
	return s, ""
}

// buildPRURL constructs a "create PR / merge request" compare URL for the given
// platform. base = target branch, head = dev branch.
func buildPRURL(platform, webBase, owner, repo, base, head string) string {
	if webBase == "" || owner == "" || repo == "" {
		return ""
	}
	switch platform {
	case "gitlab":
		return fmt.Sprintf("%s/%s/%s/-/merge_requests/new?merge_request[source_branch]=%s&merge_request[target_branch]=%s",
			webBase, owner, repo, url.QueryEscape(head), url.QueryEscape(base))
	case "gitea":
		return fmt.Sprintf("%s/%s/%s/compare/%s...%s", webBase, owner, repo, url.PathEscape(base), url.PathEscape(head))
	default: // github
		return fmt.Sprintf("%s/%s/%s/compare/%s...%s?expand=1", webBase, owner, repo, url.PathEscape(base), url.PathEscape(head))
	}
}

// ── endpoints ───────────────────────────────────────────────────────────────

// State returns the current merge-able state of the requirement's repo:
// the dev branch (current HEAD), target branch, uncommitted changes, and a
// preview PR URL.
// GET /api/requirements/{id}/merge/state
func (h *MergeHandler) State(w http.ResponseWriter, r *http.Request) {
	reqRow, dir, defaultBranch, platformType, ok := h.loadReqProject(w, r)
	if !ok {
		return
	}

	// Not a git repo → tell the frontend merge is unavailable.
	if _, err := gitRun(dir, "rev-parse", "--is-inside-work-tree"); err != nil {
		writeJSON(w, http.StatusOK, map[string]interface{}{
			"is_git": false, "requirement_id": reqRow.ID,
		})
		return
	}

	// dev branch + the directory where it's checked out (the worktree when the
	// requirement has one; the main checkout otherwise).
	dev, devDir := devBranchAndDir(reqRow, dir)
	target := defaultBranch
	hasRemote := false
	remote := remoteURL(dir)
	if remote != "" {
		hasRemote = true
	}
	pf, webBase, owner, repo := parseRemote(remote, platformType)
	uncommitted := uncommittedFiles(devDir)
	ahead, behind := 0, 0
	if dev != "" && target != "" && dev != "HEAD" {
		// ahead/behind is computed from the shared .git, so the main checkout
		// (dir) works regardless of which worktree has dev checked out.
		ahead, behind = aheadBehind(dir, target, dev)
	}
	// The no-branch mode has no dev branch (its worktree sits on a detached
	// HEAD on the base line). Echo the base as the development landing spot
	// so the UI doesn't render an empty branch.
	if reqRow.NoBranch && (dev == "" || dev == "HEAD") {
		dev = target
	}
	prURL := ""
	// No-branch 模式:v0.6.x 的 dev==base 场景下 buildPRURL 会生成退化的
	// `.../compare/main...main` 链接,前端拿到这个 URL 后会尝试「打开 PR」,
	// 但平台(head=head)==base 必然拒绝。直接省略,前端根据 no_branch=true 隐藏
	// PR CTA、改成「已直接在 base 完成」展示。
	if !reqRow.NoBranch {
		prURL = buildPRURL(pf, webBase, owner, repo, target, dev)
	}

	writeJSON(w, http.StatusOK, map[string]interface{}{
		"is_git":            true,
		"requirement_id":    reqRow.ID,
		"dev_branch":        dev,
		"target_branch":     target,
		"uncommitted_count": len(uncommitted),
		"uncommitted_files": uncommitted,
		"ahead":             ahead,
		"behind":            behind,
		"has_remote":        hasRemote,
		"remote_url":        remote,
		"platform":          pf,
		"pr_url":            prURL,
		"mid_merge":         midMerge(dir),
		"conflict_files":    conflictedFiles(dir),
		"worktree_path":     reqRow.WorktreePath,
		"no_branch":         reqRow.NoBranch,
	})
}

// LocalMerge commits uncommitted dev-branch changes, checks out the target
// branch, and merges dev into it. On conflict the job finishes as error with a
// "conflict" log line (file list) and the repo is left mid-merge for the
// abort/resolve/continue endpoints to pick up.
// POST /api/requirements/{id}/merge/local
func (h *MergeHandler) LocalMerge(w http.ResponseWriter, r *http.Request) {
	reqRow, dir, defaultBranch, _, ok := h.loadReqProject(w, r)
	if !ok {
		return
	}
	var body struct {
		TargetBranch  string `json:"target_branch"`
		CommitMessage string `json:"commit_message"`
		DeleteBranch  bool   `json:"delete_branch"`
	}
	_ = json.NewDecoder(r.Body).Decode(&body)

	dev, devDir := devBranchAndDir(reqRow, dir)
	// A requirement developed on an Agent server has its commits on that host
	// (and on origin once pushed) — never in the local checkout. Merging
	// locally would silently produce an empty merge, or fail on a missing
	// branch, and either way the user would think the work was integrated.
	// Point them at the push+PR path, which IS routed to the agent server.
	if h.usesAgentServer(reqRow) {
		writeError(w, http.StatusConflict, "AGENT_SERVER_REQUIRED",
			"该需求由 Agent 服务器开发，代码位于远端工作区，无法在本地直接合入。请使用「推送并发起 PR」（将在同一台 Agent 服务器上执行）。")
		return
	}
	// No-branch 模式(v0.6.x):开发直接落在 base 分支上,「合并 base 到 base」
	// 是 no-op 而 `git checkout <target>` 会以「Already on 'main'」失败。短路
	// LocalMerge,告诉前端无需任何合并操作;真正的推送/收尾走 autoPushPR /
	// 手动 Push,都已经路由到 runPushBaseShellJob。
	if reqRow.NoBranch {
		writeJSON(w, http.StatusOK, map[string]interface{}{
			"ok":            true,
			"message":       "不创建分支模式:代码已在隔离 worktree 中开发并直接推送到 base 分支,无需合并",
			"no_branch":     true,
			"target_branch": defaultBranch,
		})
		return
	}
	if dev == "" || dev == "HEAD" {
		writeError(w, http.StatusBadRequest, "NO_BRANCH", "当前处于 detached HEAD，无法合并")
		return
	}
	target := body.TargetBranch
	if target == "" {
		target = defaultBranch
	}
	commitMsg := body.CommitMessage
	// Strategy dispatch (only when the user left the merge-modal field
	// empty). Loads the project row to read commit_mode / commit_script
	// and routes via the four-mode contract; the surfaced strategy
	// string is logged into the in-memory job (and thus into the JobLog
	// snapshot at Finish time) so the UI can render "提交信息：策略 X"
	// without any extra round-trip. Failures here degrade to the
	// legacy dev-branch fallback so a misconfigured mode never turns
	// a local merge into a hard error.
	commitStrategy := commitStrategyUser
	if commitMsg == "" {
		if proj, _ := h.loadProjectNoWrite(reqRow.ID); proj != nil {
			if generated, _, strategy, gerr := generateCommitMessage(r.Context(), h.llm, reqRow, proj, commitMsg, ""); gerr == nil && generated != "" {
				commitMsg = generated
				commitStrategy = strategy
			} else if gerr != nil {
				log.Printf("[merge/local] %s: commit-mode dispatch failed (%v), falling back to dev branch name", reqRow.ID, gerr)
			}
		}
	}
	// Worktree isolation: when the dev branch lives in its own worktree, the
	// merge into target must happen in the main checkout (a branch can only be
	// checked out in one worktree). We commit inside the worktree, then check
	// out target in the main dir to merge.
	usingWorktree := reqRow.WorktreePath != "" && devDir != dir

	job := h.jobs.Create(reqRow.ID)
	job.SetType("merge") // Jobs board: type label
	writeJSON(w, http.StatusOK, map[string]string{"job_id": job.ID})

	go func() {
		defer h.persistJob(job, reqRow.ID, "")
		log.Printf("[merge/local] job %s req %s: %s → %s", job.ID, reqRow.ID, dev, target)

		// Surface the commit-message strategy so the UI's job_done
		// handler can render "提交信息：策略 X". The line is plain info
		// (not an error) so the toolbar / timeline picks it up
		// uniformly across the four modes + the user-supplied path.
		if commitStrategy != "" && commitStrategy != commitStrategyUser {
			job.Append(store.LogLine{Type: "info", Content: "提交信息：策略 " + commitStrategy + "（已自动生成）"})
		}

		// Pull the project's git identity from its platform token (best-effort;
		// empty values fall back to host git config so existing behaviour is
		// preserved on dev machines).
		gitName, gitEmail := h.gitIdentityForReq(reqRow)

		// Provision GPG signing material when the platform token has it
		// enabled. resolveLocalGPGSigning is a no-op (returns empty strings
		// + a noop cleanup) for unconfigured users, so this block doesn't
		// add any log noise when GPG isn't in play. Provision failures are
		// surfaced as a warning and the merge continues unsigned — a GPG
		// infrastructure issue must not block all local merges.
		signKeyID, gpgProgram, signingCleanup, gpgErr := resolveLocalGPGSigning(h, reqRow, devDir, job)
		if gpgErr != nil {
			job.Append(store.LogLine{Type: "message", Content: "⚠️ GPG 准备失败，本次提交将不签名：" + gpgErr.Error()})
		}
		if signingCleanup != nil {
			defer signingCleanup()
		}

		// 1. Commit pending dev-branch changes first (in the worktree / checkout
		//    where dev is actually checked out).
		if commitMsg == "" {
			commitMsg = dev
		}
		if committed, err := commitAll(devDir, commitMsg, gitName, gitEmail, signKeyID, gpgProgram); err != nil {
			job.Append(store.LogLine{Type: "error", Content: "❌ 提交失败: " + err.Error()})
			job.Finish(1, store.JobError)
			return
		} else if committed {
			job.Append(store.LogLine{Type: "message", Content: "💾 已提交未提交改动: " + commitMsg})
		} else {
			job.Append(store.LogLine{Type: "message", Content: "ℹ️ 工作区干净，无需提交"})
		}

		// 2. For a worktree-isolated dev branch, the main checkout must host
		//    the merge of dev → target. Refuse if the main tree is dirty — we
		//    can't safely switch it to target. Guide the user to push+PR.
		if usingWorktree {
			if dirty := uncommittedFiles(dir); len(dirty) > 0 {
				filesJSON, _ := json.Marshal(dirty)
				job.Append(store.LogLine{Type: "error", Content: "❌ 主工作区有未提交改动，无法切换到目标分支进行合入: " + string(filesJSON)})
				job.Append(store.LogLine{Type: "error", Content: "请先提交/暂存主工作区改动，或改用「推送并发起 PR」路径。"})
				job.Finish(1, store.JobError)
				return
			}
		}

		// 3. Checkout target (in the main checkout when using a worktree, else
		//    in the same dir dev was committed).
		mergeDir := dir
		if !usingWorktree {
			mergeDir = devDir
		}
		if out, err := gitRun(mergeDir, "checkout", target); err != nil {
			job.Append(store.LogLine{Type: "error", Content: "❌ 切换目标分支失败: " + out + " " + err.Error()})
			job.Finish(1, store.JobError)
			return
		} else {
			job.Append(store.LogLine{Type: "message", Content: "🌿 切换到 " + target})
		}

		// 4. Merge dev. Use --no-edit so a merge commit (if any) doesn't open an
		// editor. Inject the project identity so a Docker host without a
		// mounted ~/.gitconfig can still author + commit the merge.
		mergeOut, mergeErr := gitRunIdentity(mergeDir, gitName, gitEmail, "merge", "--no-edit", dev)
		for _, line := range strings.Split(mergeOut, "\n") {
			if line = strings.TrimSpace(line); line != "" {
				job.Append(store.LogLine{Type: "message", Content: line})
			}
		}
		if mergeErr == nil {
			// Optional: delete the dev branch now that it's merged.
			if body.DeleteBranch {
				// Worktree holds the dev branch's checkout — remove it first
				// (best-effort; a dirty worktree is left for the cleanup entry).
				if usingWorktree {
					if rerr := RemoveWorktree(dir, reqRow.WorktreePath, false); rerr != nil {
						job.Append(store.LogLine{Type: "message", Content: "ℹ️ 移除 worktree 失败（可能含未跟踪文件），请用「清理开发环境」处理: " + rerr.Error()})
					} else {
						job.Append(store.LogLine{Type: "message", Content: "🗑️ 已移除 worktree"})
					}
				}
				if out, err := gitRun(dir, "branch", "-d", dev); err != nil {
					job.Append(store.LogLine{Type: "message", Content: "ℹ️ 删除分支失败（可忽略）: " + out})
				} else {
					job.Append(store.LogLine{Type: "message", Content: "🗑️ 已删除分支: " + dev})
				}
				if perr := h.reqSvc.UpdateWorktree(reqRow.ID, "", ""); perr != nil {
					log.Printf("[merge/local] clear worktree fields for %s: %v", reqRow.ID, perr)
				}
			}
			// Merge completed — bump parent requirement last-active time.
			if merr := h.reqSvc.Touch(reqRow.ID); merr != nil {
				log.Printf("[merge] touch requirement %s: %v", reqRow.ID, merr)
			}
			job.Append(store.LogLine{Type: "done", Content: "✅ 已合并 " + dev + " → " + target})
			job.Finish(0, store.JobDone)
			return
		}

		// Merge failed — distinguish conflict from other errors. A real conflict
		// leaves conflicted files; surface them so the UI offers resolution.
		conflicts := conflictedFiles(dir)
		if len(conflicts) > 0 {
			filesJSON, _ := json.Marshal(conflicts)
			job.Append(store.LogLine{Type: "conflict", Content: "⚠️ 合并存在冲突，请解决: " + string(filesJSON)})
			job.Append(store.LogLine{Type: "error", Content: "合并未完成（仓库处于冲突态）"})
			job.Finish(1, store.JobError)
			return
		}
		job.Append(store.LogLine{Type: "error", Content: "❌ 合并失败: " + mergeErr.Error()})
		job.Finish(1, store.JobError)
	}()
}

// Abort cancels an in-progress merge (git merge --abort) and returns HEAD to the
// dev branch. No-op (returns ok) when no merge is in progress.
// POST /api/requirements/{id}/merge/abort
func (h *MergeHandler) Abort(w http.ResponseWriter, r *http.Request) {
	_, dir, _, _, ok := h.loadReqProject(w, r)
	if !ok {
		return
	}
	if midMerge(dir) {
		if _, err := gitRun(dir, "merge", "--abort"); err != nil {
			writeError(w, http.StatusInternalServerError, "ABORT_FAILED", "中止合并失败: "+err.Error())
			return
		}
	}
	// Return to the dev branch (the branch we merged from). We can't know it
	// from state alone after abort, but the requirement's coding branch follows
	// the feat/<req_id> convention; falling back to "stay on target" is safe.
	writeJSON(w, http.StatusOK, map[string]interface{}{"ok": true})
}

// Continue concludes a merge the user resolved manually in their editor:
// stage everything and create the merge commit, then finish the job.
// POST /api/requirements/{id}/merge/continue
func (h *MergeHandler) Continue(w http.ResponseWriter, r *http.Request) {
	reqRow, dir, _, _, ok := h.loadReqProject(w, r)
	if !ok {
		return
	}
	if !midMerge(dir) {
		writeError(w, http.StatusBadRequest, "NO_MERGE", "当前没有进行中的合并")
		return
	}
	job := h.jobs.Create(reqRow.ID)
	job.SetType("merge") // Jobs board: type label
	writeJSON(w, http.StatusOK, map[string]string{"job_id": job.ID})

	go func() {
		defer h.persistJob(job, reqRow.ID, "")
		if _, err := gitRun(dir, "add", "-A"); err != nil {
			job.Append(store.LogLine{Type: "error", Content: "❌ git add 失败: " + err.Error()})
			job.Finish(1, store.JobError)
			return
		}
		if remaining := conflictedFiles(dir); len(remaining) > 0 {
			filesJSON, _ := json.Marshal(remaining)
			job.Append(store.LogLine{Type: "conflict", Content: "⚠️ 仍有未解决冲突: " + string(filesJSON)})
			job.Append(store.LogLine{Type: "error", Content: "请先在编辑器中解决全部冲突再继续"})
			job.Finish(1, store.JobError)
			return
		}

		// Conclude the merge with a real `git -c user.name=... -c user.email=...`
		// commit so it works on Docker hosts with no ~/.gitconfig mounted.
		gitName, gitEmail := h.gitIdentityForReq(reqRow)
		gitArgs := []string{"-C", dir}
		if gitName != "" {
			gitArgs = append(gitArgs, "-c", "user.name="+gitName)
		}
		if gitEmail != "" {
			gitArgs = append(gitArgs, "-c", "user.email="+gitEmail)
		}
		gitArgs = append(gitArgs, "commit", "--no-edit")
		cmd := exec.Command("git", gitArgs...)
		var stdout, stderr strings.Builder
		cmd.Stdout = &stdout
		cmd.Stderr = &stderr
		if err := cmd.Run(); err != nil {
			job.Append(store.LogLine{Type: "error", Content: "❌ 完成合并提交失败: " + strings.TrimSpace(stderr.String()) + ": " + err.Error()})
			job.Finish(1, store.JobError)
			return
		}
		job.Append(store.LogLine{Type: "done", Content: "✅ 冲突已解决，合并完成"})
		job.Finish(0, store.JobDone)
	}()
}

// Resolve runs Claude (developer role, full tool use) to resolve the active
// merge's conflict markers, then commits to conclude the merge. Streams tool
// calls / messages into the job via runClaudeStream.
// POST /api/requirements/{id}/merge/resolve
func (h *MergeHandler) Resolve(w http.ResponseWriter, r *http.Request) {
	reqRow, dir, _, _, ok := h.loadReqProject(w, r)
	if !ok {
		return
	}
	if !midMerge(dir) {
		writeError(w, http.StatusBadRequest, "NO_MERGE", "当前没有进行中的合并")
		return
	}
	conflicts := conflictedFiles(dir)
	if len(conflicts) == 0 {
		writeError(w, http.StatusBadRequest, "NO_CONFLICT", "没有冲突文件可解决")
		return
	}

	job := h.jobs.Create(reqRow.ID)
	job.SetType("merge") // Jobs board: type label
	writeJSON(w, http.StatusOK, map[string]string{"job_id": job.ID})

	systemPrompt, model, claudeConfigID := h.roleConfig("developer")

	go func() {
		defer h.persistJob(job, reqRow.ID, model)
		job.Append(store.LogLine{Type: "phase", Content: "🤖 Claude 正在解决合并冲突..."})

		fileList := strings.Join(conflicts, "\n")
		prompt := fmt.Sprintf("当前仓库处于 git 合并冲突状态。以下文件存在冲突标记（<<<<<<< / ======= / >>>>>>>）：\n%s\n\n"+
			"请逐个读取这些冲突文件，理解 \"ours\"（当前目标分支）与 \"theirs\"（被合并分支）双方的意图，"+
			"合理整合两边的改动、消除冲突标记后写回文件。完成后执行 `git add -A` 暂存所有已解决的文件，"+
			"再执行 `git commit --no-edit` 完成合并提交。不要留下任何冲突标记。用中文说明你的处理。", fileList)
		// 强制 git 提交/推送规范（禁 AI 署名 + 凭据说明）。
		prompt += "\n" + promptpkg.GitCommitConvention + "\n"

		// Pin the project's git identity into Claude's env so its
		// `git commit --no-edit` runs with a real committer on Docker hosts.
		var extraEnv []string
		if name, email := h.gitIdentityForReq(reqRow); name != "" || email != "" {
			if name != "" {
				extraEnv = append(extraEnv, "GIT_AUTHOR_NAME="+name, "GIT_COMMITTER_NAME="+name)
			}
			if email != "" {
				extraEnv = append(extraEnv, "GIT_AUTHOR_EMAIL="+email, "GIT_COMMITTER_EMAIL="+email)
			}
		}
		// HTTPS 平台凭据：临时 askpass 脚本 + GIT_TERMINAL_PROMPT=0，
		// 让 Claude 的 `git commit` / 后续任何 git 操作在无 ambient 凭据
		// 的环境下也能认证。SSH / 无 token 时 helper 返回空 env，no-op
		// cleanup 不影响。defer 写在 goroutine 内、cmd 启动之后。
		if credEnv, credCleanup := gitCredentialEnv(h.projectSvc, h.platformSvc, reqRow); len(credEnv) > 0 {
			extraEnv = append(extraEnv, credEnv...)
			defer credCleanup()
		}

		mergeOpts := llm.StreamOpts{
			Prompt:         prompt,
			WorkDir:        dir,
			SystemPrompt:   systemPrompt,
			Model:          model,
			Effort:         resolveEffort(h.llm, "", llm.StageCommit),
			ClaudeConfigID: claudeConfigID,
			ExtraEnv:       extraEnv,
			// empty PermissionMode → --dangerously-skip-permissions (full tool use)
		}
		// The project conventions reach the merge through the CLI's own
		// project-memory channel: resolving a merge is a project-level
		// decision, so it works against the project's conventions.
		mergeClaudeDoc := h.mergeClaudeDoc(reqRow.ProjectID, dir)
		mergeClaudeDoc.ApplyTo(&mergeOpts)
		cmd := h.llm.StreamCmd(context.Background(), mergeOpts)
		configID, currency := h.activeConfigMeta()
		runClaudeStream(jobSink{job}, cmd, "merge-resolve", &usageCtx{
			Rec:            h.usageSvc,
			RequirementID:  reqRow.ID,
			ProjectID:      reqRow.ProjectID,
			JobID:          job.ID,
			Step:           "merge",
			Model:          model,
			ClaudeConfigID: configID,
			Currency:       currency,
		}, nil, nil, 0)

		// After the run, inspect the repo: a concluded merge no longer has
		// MERGE_HEAD. If it's gone, the AI finished; otherwise surface a hint
		// so the user can fall back to manual resolution.
		if !midMerge(dir) {
			job.Append(store.LogLine{Type: "done", Content: "✅ AI 已解决冲突并完成合并"})
			job.Finish(0, store.JobDone)
			return
		}
		if remaining := conflictedFiles(dir); len(remaining) > 0 {
			filesJSON, _ := json.Marshal(remaining)
			job.Append(store.LogLine{Type: "conflict", Content: "⚠️ AI 未能解决全部冲突: " + string(filesJSON)})
		}
		job.Append(store.LogLine{Type: "error", Content: "AI 未完成合并，请在编辑器中手动解决剩余冲突后点「继续完成合并」"})
		job.Finish(1, store.JobError)
	}()
}

// Push orchestrates the "推送并发起 PR" flow by triggering a sub-task:
// commit pending dev-branch changes → fetch+merge the main (base) branch into
// dev (AI-resolving conflicts if needed) → push the dev branch to origin →
// CreatePR via the platform API. All work is delegated to a Claude sub-agent
// (sharing the requirement's main-agent session context) so the configured
// model drives the entire flow. The previous inline implementation did the
// same work in goroutines owned by this handler — the requirement (req_xxx)
// moved the work into a sub-task so the user gets the same model-aware
// execution path as the other post-development flows.
//
// The sub-task is recorded as a row in sub_tasks and surfaces in the
// SubTaskPanel like any other child agent — its artifact Markdown carries the
// PR link + push status so the user can revisit it after the JobStore ring
// buffer evicts the live job. The streaming experience is unchanged: the
// handler returns { job_id, sub_task_id } immediately and the frontend
// subscribes to /api/wizard/jobs/{job_id}/stream exactly like the old path.
//
// Re-running is idempotent: a re-push after a PR already exists surfaces the
// existing PR link (multi-push fine-tuning).
// POST /api/requirements/{id}/merge/push
func (h *MergeHandler) Push(w http.ResponseWriter, r *http.Request) {
	reqRow, dir, _, platformType, ok := h.loadReqProject(w, r)
	if !ok {
		return
	}
	var body struct {
		CommitMessage string `json:"commit_message"`
		Model         string `json:"model"`
	}
	_ = json.NewDecoder(r.Body).Decode(&body)

	// dev branch + the worktree/checkout where it lives. The sub-task inherits
	// the requirement's isolated worktree via SubTaskRunner.Run; we only need
	// the branch name here (used by the prompt the child agent runs against).
	dev, _ := devBranchAndDir(reqRow, dir)
	// Agent-server requirements have no local dev branch (the code lives on
	// the agent host), so the detached-HEAD guard below must not apply. The
	// branch name is resolved from the requirement row instead.
	if h.usesAgentServer(reqRow) {
		dev = remoteBranchFor(reqRow)
	} else if dev == "" || dev == "HEAD" {
		// The no-branch mode has no dev branch by design: its isolated
		// worktree runs on a DETACHED HEAD parked on the base line, so
		// branch_name is empty. The push target IS the base branch, so the
		// guard must not reject the manual push.
		if !reqRow.NoBranch {
			writeError(w, http.StatusBadRequest, "NO_BRANCH", "当前处于 detached HEAD，无法推送")
			return
		}
	}
	remote := remoteURL(dir)
	if remote == "" {
		writeError(w, http.StatusBadRequest, "NO_REMOTE", "项目未配置 origin 远程仓库，无法推送")
		return
	}

	// Refuse when the sub-task runner / service isn't wired (legacy / non-
	// distributed deployment). Surfacing 503 lets the frontend fall back to a
	// clear "功能不可用" message instead of an opaque 500.
	if h.subTaskSvc == nil || h.subTaskRunner == nil {
		writeError(w, http.StatusServiceUnavailable, "UNAVAILABLE", "推送子任务功能未启用")
		return
	}

	// base = the main branch to merge into dev + the PR base target.
	// Precedence mirrors loadReqProject: reqRow.BaseBranch (design-stage
	// stamp) > project.DefaultBranch > "main". The same value flows into
	// both the git merge target and the platform.CreatePR call so the
	// auto-opened PR targets the user-picked base instead of the project
	// default.
	project, _ := h.loadProjectNoWrite(reqRow.ID)
	base := reqRow.BaseBranch
	if base == "" && project != nil && project.DefaultBranch != "" {
		base = project.DefaultBranch
	}
	if base == "" {
		base = "main"
	}

	// 项目历史语言风格：用于让 Claude 子代理写 commit / PR title / PR body 时
	// 遵循项目历史语言偏好（zh / en / mixed）。优先使用已加载的 project 行；
	// 若加载失败则降级到包内私有 helper 直查 DB。
	//
	// 提交规范（conventional / custom 预设）本路径不需要单独透传：下面
	// dispatch 的子任务会自己 buildGitProjectContext → loadProject 读项目行，
	// 在那里注入 StyleHint / PRLangRules。两条路径读的是同一行，不会分叉。
	commitLang := ""
	if project != nil {
		commitLang = service.ResolveCommitLang(project.CommitLang, project.CommitLangOverride)
	}
	if commitLang == "" {
		commitLang, _ = loadProjectGitStyle(h.db, reqRow.ProjectID)
	}

	// Resolve the effective model + claude config up-front so the SubTaskPanel
	// can render the badge from the moment the row appears. Precedence:
	// explicit body.Model > the requirement's own persisted developer model >
	// the pr_author role's configured model. The runner resolves the gateway
	// the same way when it spawns the CLI, so the persisted value matches the
	// dispatched one. See pushPRRuntimeModel for why the requirement's pairing
	// must beat the pr_author / global-active default — the push/PR child
	// inherits the main task's model AND gateway.
	_, prModel, prCfgID := h.roleConfig("pr_author")
	effectiveModel, roleConfigID := pushPRRuntimeModel(reqRow, body.Model, prModel, prCfgID)

	// Commit-message strategy dispatch. The user-typed path
	// (`commitStrategyUser`) is preserved by passing body.CommitMessage
	// through to dispatchPushPRSubTask unchanged; the four
	// strategy modes run only when the field is empty. Failures
	// here degrade to the legacy "let the sub-task invent a
	// message" path rather than blocking the push.
	pushCommitMsg := body.CommitMessage
	_ = commitStrategyUser // reserved: future sub-task metadata when the dispatch layer reports it back to the frontend
	if pushCommitMsg == "" {
		if generated, _, strategy, gerr := generateCommitMessage(r.Context(), h.llm, reqRow, project, pushCommitMsg, ""); gerr == nil && generated != "" {
			pushCommitMsg = generated
			log.Printf("[merge/push] %s: commit-mode strategy=%s", reqRow.ID, strategy)
		} else if gerr != nil {
			log.Printf("[merge/push] %s: commit-mode dispatch failed (%v), falling back to sub-task generated message", reqRow.ID, gerr)
		}
	}

	// Dispatch the push+PR child agent through the shared core so the manual
	// path here and the automatic WizardHandler.autoPushPR path never diverge.
	// The child starts a fresh session (the main-agent session may already be
	// gone or unsuitable to continue) and runs in the requirement's own
	// worktree / agent server (resolved inside dispatchPushPRSubTask).
	//
	// No-branch 模式 (v0.6.x) 例外:dev == base 且 gh/glab/tea 必然拒绝 head==base,
	// 路由到 runPushBaseShellJob — commit + push base + 无 PR,逻辑与 auto 入口
	// 共享同一 shell job。
	var jobID, subTaskID string
	// Manual "推送并创建 PR" button always runs the full chain
	// (commit + push + PR) regardless of the requirement's stored stage
	// flags — the user explicitly clicked the manual button, so the
	// preflight auto-stage toggles (which govern auto-dispatch only) don't
	// apply here. PR-creation is forced on; PR title/body are passed empty
	// (the LLM child prompts its own).
	if reqRow.NoBranch {
		var berr error
		jobID, subTaskID, berr = h.subTaskRunner.RunPushBaseShellJob(reqRow, base, remote, platformType, pushCommitMsg, effectiveModel, roleConfigID, commitLang, "", true, true)
		if berr != nil {
			writeError(w, http.StatusInternalServerError, "DB_ERROR", berr.Error())
			return
		}
		log.Printf("[merge/push] %s: no-branch → base-shell job=%s base=%s", reqRow.ID, jobID, base)
	} else {
		var err error
		jobID, subTaskID, err = dispatchPushPRSubTask(h.subTaskRunner, reqRow, dev, base, remote, platformType, pushCommitMsg, effectiveModel, roleConfigID, commitLang, "manual", true, true, true)
		if err != nil {
			writeError(w, http.StatusInternalServerError, "DB_ERROR", err.Error())
			return
		}
		log.Printf("[merge/push] sub-task %s job %s req %s: branch=%s", subTaskID, jobID, reqRow.ID, dev)
	}
	// Push/PR sub-task dispatched — bump parent requirement last-active time.
	if perr := h.reqSvc.Touch(reqRow.ID); perr != nil {
		log.Printf("[merge] touch requirement %s after push dispatch: %v", reqRow.ID, perr)
	}
	writeJSON(w, http.StatusOK, map[string]string{
		"job_id":      jobID,
		"sub_task_id": subTaskID,
	})
}

// dispatchPushPRSubTask builds the "提交 → 合并主分支 → 推送 → 创建 PR" prompt
// and dispatches it as a child agent through the shared SubTaskRunner. It is
// the single dispatch core behind both MergeHandler.Push (the manual
// "推送并发起 PR" button) and WizardHandler.autoPushPR (the automatic
// post-development trigger), so the two paths stay byte-for-byte identical.
//
// commitMessage empty → the child falls back to the dev branch name inside the
// prompt. model / roleConfigID are the caller's pre-resolved effective values
// (pr_author role by default). sourceSID is deliberately empty: the push child
// runs a fresh session because the requirement's main-agent session may have
// ended or be unsuitable to continue. The sub-task is routed to where the code
// physically lives (codeLivesOnAgent): the agent host for remote-sync, or the
// local worktree for local-sync — where the origin credentials actually live.
//
// sourceTag stamps the row's provenance so FindRecentPushForReq can later
// detect a duplicate dispatch ("auto" from autoPushPR; "manual" from the page
// button). The idempotency short-circuit was the result of investigating
// req_f7bece3eb6cebc18, where both triggers fired and produced 2 commit+push
// runs.
//
// Returns the JobStore job id + sub_tasks row id so an HTTP caller can hand
// them to the frontend for SSE subscription; the automatic caller ignores them.
func dispatchPushPRSubTask(runner *SubTaskRunner, reqRow *model.Requirement, dev, base, remote, platformType, commitMessage, modelName, roleConfigID, commitLang, sourceTag string, autoCommit, autoPushRemote, autoCreatePR bool) (jobID, subTaskID string, err error) {
	log.Printf("[push-pr] %s: dispatch attempt source=%s model=%s cfg=%s commit_msg_set=%v (commit=%v push=%v pr=%v)",
		reqRow.ID, sourceTag, modelName, roleConfigID, commitMessage != "", autoCommit, autoPushRemote, autoCreatePR)

	// Idempotency guard: collapse manual+auto races that fire within a few
	// seconds of each other. A row already tagged push_pr AND still
	// pending/running means another dispatch is in-flight — return its ids
	// so the caller (manual button or autoPushPR) can subscribe to its SSE
	// stream instead of starting a second concurrent push that would race
	// on git push -u and CreatePR.
	const lookbackSec = 90
	if existing, ferr := runner.subTaskSvc.FindRecentPushForReq(reqRow.ID, lookbackSec); ferr != nil {
		log.Printf("[push-pr] %s: idempotency lookup failed: %v (continuing)", reqRow.ID, ferr)
	} else if existing != nil {
		log.Printf("[push-pr] %s: idempotent hit existing sub_task=%s job_id=%s status=%s created_at=%s",
			reqRow.ID, existing.ID, existing.JobID, existing.Status, existing.CreatedAt.Format(time.RFC3339))
		return existing.JobID, existing.ID, nil
	}

	// Per-project git context block — styles, commit mode, and the
	// platform-token env reminders all live here. forPR=true so the block
	// also carries the PR title/body language rules (formerly emitted as a
	// separate service.PRLangRules(commitLang) call below the prompt body,
	//	now consolidated into the single block to avoid duplication). Falls
	// back to "" when the project row / token row is missing; buildPushSubTaskPrompt
	// then degrades to "just GitCommitConvention" so callers never see an
	// empty tail.
	gitBlock := gitProjectBlock(runner.projectSvc, runner.platformSvc, reqRow, true)
	prompt := buildPushSubTaskPrompt(reqRow, dev, base, remote, platformType, commitMessage, commitLang, autoPushRemote, autoCreatePR, gitBlock)
	// Sub-task card title reflects which stages are actually being run on
	// the agent host — same convention as runPushPRShellJob's stage-aware
	// "本地 shell 推送" variant. The auto path's wording differs because
	// the remote LLM is the runner, not a local shell.
	var title string
	switch {
	case autoCreatePR:
		title = "推送并创建 PR"
	case autoPushRemote:
		title = "推送 (跳过 PR)"
	default:
		title = "提交 (跳过推送)"
	}
	if commitMessage != "" {
		title = title + ": " + truncateMergePrompt(commitMessage, 40)
	}
	sourceSID := ""
	// Route the push/PR child to where the code physically lives: on the agent
	// host only for origin-transport (remote-sync) requirements. Local-sync
	// (sync_mode="local") syncs code back to the LOCAL worktree each round, so
	// commit/push/PR must run locally where the origin credentials live.
	pushServerID := ""
	if codeLivesOnAgent(reqRow) {
		pushServerID = reqRow.AgentServerID
	}
	// Pass sourceTag into the runner so the row's source column lands as
	// SubTaskSourcePushPR and the lookup above stays self-consistent.
	st, job, newSID, nerr := runner.NewPendingSubTask(reqRow.ID, title, prompt, modelName, sourceSID, pushServerID, "", "", "", "")
	if nerr != nil {
		return "", "", nerr
	}
	if sourceTag == model.SubTaskSourcePushPR || sourceTag == "auto" || sourceTag == "manual" {
		// Persist the discriminator separately from NewPendingSubTask's
		// default ("manual"). UpdateSource stamps the same column without
		// touching anything else.
		if uerr := runner.subTaskSvc.UpdateSource(st.ID, model.SubTaskSourcePushPR); uerr != nil {
			log.Printf("[push-pr] %s: failed to stamp source=push_pr on %s: %v", reqRow.ID, st.ID, uerr)
		}
	}
	log.Printf("[push-pr] %s: dispatched new sub_task=%s job_id=%s model=%s", reqRow.ID, st.ID, job.ID, modelName)
	go runner.Run(reqRow, st, job, newSID, sourceSID, prompt, modelName, roleConfigID, false, true, false, false, "", "")
	return job.ID, st.ID, nil
}

// buildPushSubTaskPrompt composes the task description the push sub-agent
// runs against. The child uses its Bash tool to execute each step verbatim;
// Claude is responsible for surfacing progress / errors through the same
// store.LogLine stream the wizard's coding/adjust paths use.
//
// commitMessage is the user's preferred commit message; empty falls back to
// the dev branch name inside the agent (matches the previous inline path).
// platformType is the project's configured platform ("github" / "gitlab" /
// "gitea") — empty tells the child to surface a compare URL via git
// (no token / no automated PR).
//
// autoCommit / autoPushRemote / autoCreatePR (the post-development stage
// flags from the start-coding preflight) gate which steps the prompt
// actually requires: any stage that's false gets its step dropped from the
// prompt so the LLM doesn't run it. autoCommit is enforced upstream by
// autoPushPR (we never get here with false), so the prompt can assume it
// is true; autoPushRemote=false and autoCreatePR=false are the only
// meaningful variants this helper needs to express.
//
// gitContextBlock is the pre-rendered per-project "本项目 Git 约定" block
// (caller invokes prompt.BuildGitProjectBlock with forPR=true so the PR
// title/body language rules are included). Pass "" to omit — historical
// pre-render callers and tests both rely on the empty-string semantics, but
// dispatchPushPRSubTask (the only production caller) always renders the
// block up-front.
func buildPushSubTaskPrompt(reqRow *model.Requirement, dev, base, remote, platformType, commitMessage, commitLang string, autoPushRemote, autoCreatePR bool, gitContextBlock string) string {
	var b strings.Builder
	switch {
	case autoPushRemote && autoCreatePR:
		b.WriteString("请完成「提交 → 合并主分支 → 推送 → 创建 PR」全流程。")
	case autoPushRemote && !autoCreatePR:
		b.WriteString("请完成「提交 → 合并主分支 → 推送」流程（**不要创建 PR** — 用户在 start-coding 弹窗里关掉了 auto_create_pr）。")
	default:
		// autoCommit only (no push, no PR) — extremely rare on the LLM path
		// (commit-only usually hits the shell job instead) but cover it so
		// the prompt never lies about what to do.
		b.WriteString("请完成「提交」流程（**不要 push，也不要创建 PR** — 用户只勾选了 auto_commit）。")
	}
	b.WriteString("当前任务所有 git 操作都在当前工作目录（worktree / 项目目录）中执行；请避免在工作目录以外执行任何写操作。\n")
	// Agent-server dispatch: the child runs inside the requirement's remote
	// worktree on the agent host (same /tmp/nova-agent/<proj>/<req> layout the
	// coding pass used), so the "当前工作目录" wording above stays true — the
	// note just tells the user where that directory physically is.
	if codeLivesOnAgent(reqRow) {
		b.WriteString("> 本需求由 Agent 服务器开发（远程仓库同步）：本子任务会在该服务器的远端工作区中执行，提交与推送均发生在远端，本地仓库无需（也无法）参与。\n")
	} else if reqRow.AgentServerID != "" {
		b.WriteString("> 本需求由 Agent 服务器开发（本地仓库同步）：代码已同步回本地隔离 worktree，本子任务在本地执行，提交 / 推送 / 创建 PR 均在本地完成。\n")
	}
	b.WriteString("\n")

	b.WriteString("## 上下文\n")
	b.WriteString("- 需求 ID: ")
	b.WriteString(reqRow.ID)
	b.WriteString("\n- 需求标题: ")
	b.WriteString(reqRow.Title)
	b.WriteString("\n- 需求描述: ")
	b.WriteString(strings.TrimSpace(reqRow.Description))
	b.WriteString("\n- 开发分支: ")
	b.WriteString(dev)
	b.WriteString("\n- 主分支（base）: ")
	b.WriteString(base)
	b.WriteString("\n- 远程仓库: ")
	b.WriteString(remote)
	b.WriteString("\n- 平台类型: ")
	if platformType == "" {
		b.WriteString("（未配置，将仅推送到 origin，不自动创建 PR）")
	} else {
		b.WriteString(platformType)
	}
	b.WriteString("\n- 提交信息: ")
	if commitMessage == "" {
		b.WriteString("(为空，使用「")
		b.WriteString(dev)
		b.WriteString("」作为默认提交信息)")
	} else {
		b.WriteString(commitMessage)
	}
	b.WriteString("\n\n")

	b.WriteString("## 执行步骤\n")
	b.WriteString("1. **提交工作区改动**：先 `git status` 检查工作区是否有未提交改动。如果有，运行 `git add -A` 然后用上面的提交信息（或默认信息）`git commit -m \"<提交信息>\"` 完成提交。干净的工作区跳过此步。\n")
	b.WriteString("2. **同步主分支**：运行 `git fetch origin ")
	b.WriteString(base)
	b.WriteString("` 拉取主分支最新代码。\n")
	b.WriteString("3. **合并主分支到开发分支**：运行 `git merge origin/")
	b.WriteString(base)
	b.WriteString(" --no-edit`。如果出现冲突：\n")
	b.WriteString("   - 逐个读取冲突文件，理解 `<<<<<<<`（当前开发分支）与 `>>>>>>>`（主分支）双方的意图。\n")
	b.WriteString("   - 整合双方改动、消除冲突标记后写回文件。\n")
	b.WriteString("   - 运行 `git add -A` 暂存已解决的文件，再运行 `git commit --no-edit` 完成合并提交。\n")
	b.WriteString("   - 不要留下任何冲突标记。\n")
	// Step 4 (push) — only required when autoPushRemote is on. The opening
	//    sentence already told the LLM which stages to run; the body just has
	//    to match. Mirrors the user's start-coding preflight intent so a
	//    "push only, no PR" run doesn't accidentally run git push.
	if autoPushRemote {
		b.WriteString("4. **推送分支**：运行 `git push -u origin ")
		b.WriteString(dev)
		b.WriteString("` 推送开发分支到 origin。如果推送失败（例如需要先 pull），请尝试 `git pull --rebase origin ")
		b.WriteString(dev)
		b.WriteString("` 后再推送，仍失败则报告错误并停止。\n")
	}
	// Step 5 (PR creation) — skipped entirely when autoCreatePR is off. When
	//    skipped, the LLM is told (in the opening sentence) not to run any PR
	//    CLI; not emitting the step at all keeps the prompt's steps list and
	//    the opening sentence consistent.
	if autoCreatePR {
		b.WriteString("5. **创建 PR**（如平台支持）：\n")
		switch platformType {
		case "github":
			// Token-aware instruction: the project's NOVA_PLATFORM_TOKEN /
			// GH_TOKEN env is now seeded by the dispatch path; we no longer
			// claim "gh CLI 已自动认证" because most hosts don't have gh
			// pre-logged-in — the prompt explicitly references the env so the
			// agent knows which one to read.
			b.WriteString("   - 推荐使用 `gh pr create --base ")
			b.WriteString(base)
			b.WriteString(" --head ")
			b.WriteString(dev)
			b.WriteString(" --title \"<PR 标题>\" --body \"<PR 正文>\"` 创建 PR（凭据已在环境变量 `$GH_TOKEN` / `$NOVA_PLATFORM_TOKEN` 中）。\n")
			b.WriteString("   - 如 `gh` 不可用，改用项目配置的 PlatformToken（通过环境变量或 backend API 调用），或告知用户手动访问 ")
			b.WriteString(remote)
			b.WriteString(" 上的 compare 链接创建。\n")
		case "gitlab":
			b.WriteString("   - 使用 `glab mr create --target-branch ")
			b.WriteString(base)
			b.WriteString(" --source-branch ")
			b.WriteString(dev)
			b.WriteString(" --title \"<PR 标题>\" --description \"<PR 正文>\"` 创建 Merge Request（凭据在 `$GITLAB_TOKEN` / `$NOVA_PLATFORM_TOKEN`）。\n")
			b.WriteString("   - 如 `glab` 不可用，告知用户手动通过 GitLab Web UI 创建。\n")
		case "gitea":
			b.WriteString("   - 使用 `tea pr create --base ")
			b.WriteString(base)
			b.WriteString(" --head ")
			b.WriteString(dev)
			b.WriteString(" --title \"<PR 标题>\" --description \"<PR 正文>\"` 创建 PR（凭据在 `$GITEA_TOKEN` / `$NOVA_PLATFORM_TOKEN`）。\n")
			b.WriteString("   - 如 `tea` 不可用，告知用户手动通过 Gitea Web UI 创建。\n")
		default:
			b.WriteString("   - 项目未配置平台 Token / 平台类型。请推送到 origin 后，告知用户手动访问 ")
			b.WriteString(remote)
			b.WriteString(" 上的 compare 链接创建 PR。\n")
		}
	}
	b.WriteString("\n")
	b.WriteString("- 可执行 `git log origin/")
	b.WriteString(base)
	b.WriteString("..")
	b.WriteString(dev)
	b.WriteString("` 和 `git diff origin/")
	b.WriteString(base)
	b.WriteString("...")
	b.WriteString(dev)
	b.WriteString(" --stat` 查看本次改动，再撰写摘要。\n\n")

	b.WriteString("## 重要约束\n")
	b.WriteString("- 所有 git 操作必须显式 `git -C <dir>` 或先 `cd` 到工作目录再执行。\n")
	b.WriteString("- 如遇网络 / 凭据 / 远端权限错误，请明确报告并停止后续步骤。\n")
	b.WriteString("- 完成后请简要输出：执行了哪些步骤、最终状态（成功 / 失败）、PR 链接（如有），方便作为子任务产物落盘。\n\n")

	// 工作目录安全约束。2026-10-24 的事故现场：推送子任务在 PR 已经创建成功后
	// 发现工作目录消失，于是 rm -rf 自己的 cwd + 4 次 clone + 40 轮 gh pr checks
	// 轮询，空转 11 分钟。这一段直接把「不许删目录 / 目录没了就停 / 不要轮询 CI」
	// 写进 prompt；后端另有硬拦截（见 sub_task_runner.go）。
	b.WriteString(promptpkg.WorkingDirSafety)
	b.WriteString("\n")

	// 末尾追加「本项目 Git 约定」块：包含 GitCommitConvention（禁 AI 署名）、
	// 提交风格、提交推送模式、平台凭据注入提示、PR 摘要模板（forPR=true）。
	// 删掉了原来单独的 StyleHint 追加 —— 风格已经在新块里，且重复叠加会让
	// 模型对"硬性指令"产生冗余免疫。新块的 PR 摘要模板也覆盖了原来的
	// PRLangRules(commitLang) 内联一行。
	b.WriteString("\n")
	if strings.TrimSpace(gitContextBlock) == "" {
		// 退化兜底：调用方没有注入（测试 / 旧调用），仍然保留禁 AI 署名规范。
		b.WriteString(promptpkg.GitCommitConvention)
	} else {
		b.WriteString(gitContextBlock)
	}
	b.WriteString("\n")

	return b.String()
}

// truncateMergePrompt renders a short preview of a user-supplied commit
// message for the sub-task card title. Mirrors the existing
// service.truncateForTitle behavior so the card header reads cleanly even
// when the user pastes a multi-line commit template.
func truncateMergePrompt(s string, max int) string {
	cleaned := make([]rune, 0, len(s))
	for _, r := range s {
		if r == '\n' || r == '\r' || r == '\t' {
			cleaned = append(cleaned, ' ')
			continue
		}
		cleaned = append(cleaned, r)
	}
	if len(cleaned) <= max {
		return string(cleaned)
	}
	return string(cleaned[:max]) + "..."
}

// mergeAndResolveBase fetches origin/base and merges it into the dev branch
// (checked out in devDir), running Claude (developer role) to resolve any
// conflicts. It returns (model, stop): stop=true means the merge hit an
// unrecoverable conflict and the caller must stop WITHOUT pushing or creating
// a PR — the dev tree was already restored (merge --abort) and a "conflict"
// frame was appended for human intervention. stop=false means the merge is
// clean (or was resolved) and the flow may continue.
func (h *MergeHandler) mergeAndResolveBase(job *store.Job, devDir, base, dev string, reqRow *model.Requirement) (string, bool) {
	systemPrompt, model, claudeConfigID := h.roleConfig("developer")
	// Pull the project's commit identity so the merge commit (created by
	// `git merge --no-edit`) carries the right author/committer on Docker
	// hosts without a mounted ~/.gitconfig.
	gitName, gitEmail := h.gitIdentityForReq(reqRow)

	// Provision GPG signing material so both (a) the auto-merge commit that
	// `git merge --no-edit` may produce on a clean merge and (b) the commit
	// Claude runs in aiResolveConflicts pick up `commit.gpgsign=true` from
	// the worktree config the provision step writes. Per-invocation -c
	// flags aren't needed here — git reads its own worktree config. Noop
	// for unconfigured users; warning-only on provision failure so the
	// merge itself is never blocked by a GPG infrastructure hiccup.
	_, _, signingCleanup, gpgErr := resolveLocalGPGSigning(h, reqRow, devDir, job)
	if gpgErr != nil {
		job.Append(store.LogLine{Type: "message", Content: "⚠️ GPG 准备失败，本次合并提交将不签名：" + gpgErr.Error()})
	}
	if signingCleanup != nil {
		defer signingCleanup()
	}

	// 2. fetch origin/base (best-effort; a fetch failure just skips the merge).
	//    Inject the project's platform token (defect point 3) so private
	//    HTTPS repos can be fetched without falling back to ambient
	//    credentials. BuildEnv returns (nil, noop, nil) for SSH / unbound
	//    projects, so the env slice is empty and gitRunWithEnv behaves
	//    exactly like gitRun.
	job.Append(store.LogLine{Type: "phase", Content: "⬇️ 拉取主分支 origin/" + base + " ..."})
	credEnv, credCleanup, _ := h.gitCredSvc.BuildEnv(context.Background(), reqRow.ProjectID)
	defer credCleanup()
	fetchEnv := append([]string{"GIT_TERMINAL_PROMPT=0"}, credEnv...)
	if out, ferr := gitRunWithEnv(devDir, fetchEnv, "fetch", "origin", base); ferr != nil {
		job.Append(store.LogLine{Type: "message", Content: "ℹ️ 拉取主分支失败，跳过合并主分支检查: " + strings.TrimSpace(out+" "+ferr.Error())})
		return model, false
	} else if out = strings.TrimSpace(out); out != "" {
		job.Append(store.LogLine{Type: "message", Content: out})
	}

	// 3. merge origin/base into dev. Inject -c user.name/email so the merge
	// commit has a stable identity on Docker hosts.
	job.Append(store.LogLine{Type: "phase", Content: "🌿 合并主分支 origin/" + base + " → " + dev})
	mergeOut, mergeErr := gitRunIdentity(devDir, gitName, gitEmail, "merge", "--no-edit", "origin/"+base)
	for _, line := range strings.Split(mergeOut, "\n") {
		if line = strings.TrimSpace(line); line != "" {
			job.Append(store.LogLine{Type: "message", Content: line})
		}
	}
	if mergeErr == nil {
		return model, false // clean merge (or fast-forward / already up to date)
	}

	conflicts := conflictedFiles(devDir)
	if len(conflicts) == 0 {
		// Non-conflict merge error — abort to be safe and stop.
		if midMerge(devDir) {
			_, _ = gitRun(devDir, "merge", "--abort")
		}
		job.Append(store.LogLine{Type: "error", Content: "❌ 合并主分支失败: " + mergeErr.Error()})
		return model, true
	}

	// AI resolve the conflicts (developer role, full tool use).
	resolved := h.aiResolveConflicts(job, devDir, conflicts, systemPrompt, model, claudeConfigID, reqRow)
	if resolved {
		return model, false
	}

	// Unresolvable: abort to restore a clean dev tree and surface the conflict
	// files so the user can intervene manually, then stop (no push / no PR).
	remaining := conflictedFiles(devDir)
	_, _ = gitRun(devDir, "merge", "--abort")
	filesJSON, _ := json.Marshal(remaining)
	job.Append(store.LogLine{Type: "conflict", Content: "⚠️ 与主分支冲突且未能自动解决，已中止合并，请人为介入处理: " + string(filesJSON)})
	job.Append(store.LogLine{Type: "error", Content: "未推送、未创建 PR。请在编辑器中合并主分支并解决冲突后重试。"})
	return model, true
}

// aiResolveConflicts runs Claude (developer role) to resolve the active merge's
// conflict markers in devDir and conclude the merge. Returns true when the
// merge is concluded (MERGE_HEAD gone, no conflict files left); the repo stays
// mid-merge on failure so the caller can abort.
func (h *MergeHandler) aiResolveConflicts(job *store.Job, devDir string, conflicts []string, systemPrompt, model, claudeConfigID string, reqRow *model.Requirement) bool {
	job.Append(store.LogLine{Type: "phase", Content: "🤖 Claude 正在解决与主分支的合并冲突..."})
	fileList := strings.Join(conflicts, "\n")
	prompt := fmt.Sprintf("当前开发分支正在与主分支合并，以下文件存在冲突标记（<<<<<<< / ======= / >>>>>>>）：\n%s\n\n"+
		"请逐个读取这些冲突文件，理解 \"ours\"（当前开发分支）与 \"theirs\"（主分支）双方的意图，"+
		"合理整合两边的改动、消除冲突标记后写回文件。完成后执行 git add -A 暂存所有已解决的文件，"+
		"再执行 git commit --no-edit 完成合并提交。不要留下任何冲突标记。用中文说明你的处理。", fileList)
	// 强制 git 提交/推送规范（禁 AI 署名 + 凭据说明）。
	prompt += "\n" + promptpkg.GitCommitConvention + "\n"
	// Hand Claude the project's git identity so its `git commit --no-edit`
	// (run inside the merge step) carries the right author/committer on
	// Docker hosts that have no ~/.gitconfig mounted.
	var extraEnv []string
	if reqRow != nil {
		name, email := h.gitIdentityForReq(reqRow)
		if name != "" {
			extraEnv = append(extraEnv, "GIT_AUTHOR_NAME="+name, "GIT_COMMITTER_NAME="+name)
		}
		if email != "" {
			extraEnv = append(extraEnv, "GIT_AUTHOR_EMAIL="+email, "GIT_COMMITTER_EMAIL="+email)
		}
	}
	// HTTPS 平台凭据：临时 askpass 脚本 + GIT_TERMINAL_PROMPT=0，
	// 让 Claude 的 `git commit --no-edit` 在无 ambient 凭据的环境下
	// 也能认证。SSH / 无 token 时 helper 返回空 env，no-op cleanup 不影响。
	if credEnv, credCleanup := gitCredentialEnv(h.projectSvc, h.platformSvc, reqRow); len(credEnv) > 0 {
		extraEnv = append(extraEnv, credEnv...)
		defer credCleanup()
	}
	// Provision GPG signing material in devDir so Claude's `git commit
	// --no-edit` picks up commit.gpgsign=true from the worktree config
	// (the per-invocation -c path used by commitAll doesn't reach a
	// subprocess Claude spawns from its Bash tool). Conflict resolution
	// is more important than signing — a GPG provision failure must not
	// block Claude from finishing the merge, so we warn-and-keep.
	_, _, gpgCleanup, gpgErr := resolveLocalGPGSigning(h, reqRow, devDir, job)
	if gpgErr != nil {
		job.Append(store.LogLine{Type: "message", Content: "⚠️ GPG 准备失败，本次合并提交可能未签名：" + gpgErr.Error()})
	}
	if gpgCleanup != nil {
		defer gpgCleanup()
	}
	pushOpts := llm.StreamOpts{
		Prompt:         prompt,
		WorkDir:        devDir,
		SystemPrompt:   systemPrompt,
		Model:          model,
		Effort:         resolveEffort(h.llm, "", llm.StageCommit),
		ClaudeConfigID: claudeConfigID,
		ExtraEnv:       extraEnv,
	}
	pushClaudeDoc := h.mergeClaudeDoc(reqRow.ProjectID, devDir)
	pushClaudeDoc.ApplyTo(&pushOpts)
	cmd := h.llm.StreamCmd(context.Background(), pushOpts)
	configID, currency := h.activeConfigMeta()
	runClaudeStream(jobSink{job}, cmd, "push-pr-resolve", &usageCtx{
		Rec:            h.usageSvc,
		RequirementID:  reqRow.ID,
		ProjectID:      reqRow.ProjectID,
		JobID:          job.ID,
		Step:           "merge",
		Model:          model,
		ClaudeConfigID: configID,
		Currency:       currency,
	}, nil, nil, 0)
	return !midMerge(devDir) && len(conflictedFiles(devDir)) == 0
}

// generatePRSummary runs Claude (pr_author role) to organize a PR title + body
// from the dev...base diff. Falls back to ("", "", model) on failure so the
// caller degrades to reqRow.Title / reqRow.Description without blocking.
// commitLang is the project's resolved commit language ("" / "zh" / "en" /
// "mixed") and style is the convention preset rendered by
// service.BuildCommitStyleRules; both go into service.PRLangRules so the user
// prompt carries an explicit language + format block that overrides the
// pr_author role's hardcoded Chinese instructions. An empty style leaves the
// block exactly as it was before the preset feature existed.
func (h *MergeHandler) generatePRSummary(job *store.Job, devDir, base, dev string, reqRow *model.Requirement, commitLang string, style service.CommitStyleRules) (title, body, modelOut string) {
	systemPrompt, model, claudeConfigID := h.roleConfig("pr_author")
	modelOut = model
	job.Append(store.LogLine{Type: "phase", Content: "📝 Claude 正在生成 PR 摘要..."})
	prompt := fmt.Sprintf("请为本次开发分支的改动撰写 PR 描述。\n\n开发分支：%s\n主分支（base）：%s\n需求标题：%s\n需求描述：\n%s\n\n"+
		"操作步骤：\n1. 运行 git diff origin/%s...%s 查看本次相对主分支的全部改动\n2. 必要时运行 git log 查看提交历史\n"+
		"3. 结合需求理解改动意图\n4. 按 system prompt 要求的 JSON 格式输出 PR 标题与正文\n\n%s",
		dev, base, reqRow.Title, reqRow.Description, base, dev, service.PRLangRules(commitLang, style))
	prSummaryOpts := llm.StreamOpts{
		Prompt:         prompt,
		WorkDir:        devDir,
		SystemPrompt:   systemPrompt,
		Model:          model,
		Effort:         resolveEffort(h.llm, "", llm.StageCommit),
		ClaudeConfigID: claudeConfigID,
	}
	prSummaryClaudeDoc := h.mergeClaudeDoc(reqRow.ProjectID, devDir)
	prSummaryClaudeDoc.ApplyTo(&prSummaryOpts)
	cmd := h.llm.StreamCmd(context.Background(), prSummaryOpts)
	configID, currency := h.activeConfigMeta()
	out := runClaudeStream(jobSink{job}, cmd, "push-pr-summary", &usageCtx{
		Rec:            h.usageSvc,
		RequirementID:  reqRow.ID,
		ProjectID:      reqRow.ProjectID,
		JobID:          job.ID,
		Step:           "pr-summary",
		Model:          model,
		ClaudeConfigID: configID,
		Currency:       currency,
	}, nil, nil, 0)
	raw := strings.TrimSpace(out.finalResult)
	if out.errMsg != "" {
		job.Append(store.LogLine{Type: "message", Content: "ℹ️ PR 摘要生成异常，将使用默认标题: " + out.errMsg})
		return "", "", model
	}
	if raw == "" {
		return "", "", model
	}
	js := extractJSON(raw)
	var parsed struct {
		Title string `json:"title"`
		Body  string `json:"body"`
	}
	if err := json.Unmarshal([]byte(js), &parsed); err == nil && strings.TrimSpace(parsed.Title) != "" {
		job.Append(store.LogLine{Type: "message", Content: "📝 PR 标题: " + parsed.Title})
		return parsed.Title, parsed.Body, model
	}
	job.Append(store.LogLine{Type: "message", Content: "ℹ️ PR 摘要解析失败，将使用默认标题"})
	return "", "", model
}

// createPRWithFallback calls the platform CreatePR API with the AI-organized
// title/body. On a "PR already exists" error (multi-push fine-tuning) it looks
// up the existing open PR for this head→base and surfaces its link. Falls back
// to a compare URL when no token is configured or creation fails.
func (h *MergeHandler) createPRWithFallback(job *store.Job, project *model.Project, remote, platformType, base, dev, prTitle, prBody string, reqRow *model.Requirement) (prURL string, created bool) {
	pf, webBase, owner, repo := parseRemote(remote, platformType)
	prURL = buildPRURL(pf, webBase, owner, repo, base, dev)

	if project == nil || project.PlatformType == "" || project.PlatformTokenID == "" {
		return prURL, false
	}
	tok, err := h.platformSvc.Get(project.PlatformTokenID)
	if err != nil {
		job.Append(store.LogLine{Type: "message", Content: "ℹ️ 获取平台 Token 失败（可点击下方链接手动创建）: " + err.Error()})
		return prURL, false
	}
	client, err := platform.New(project.PlatformType, tok.BaseURL, tok.Token)
	if err != nil {
		job.Append(store.LogLine{Type: "message", Content: "ℹ️ 平台客户端初始化失败: " + err.Error()})
		return prURL, false
	}

	title := prTitle
	if title == "" {
		title = reqRow.Title
	}
	if title == "" {
		title = dev
	}
	body := prBody
	if body == "" {
		body = reqRow.Description
	}
	// 设计基线可追溯：把 design 阶段锁定的 origin/<base> SHA 附在 PR 正文末尾，
	// 评审者据此判断方案起草时的代码状态与当前 base 差了多少。空值不追加。
	if reqRow.DesignBaseSHA != "" {
		body += "\n\n---\n设计基线 (design base): `" + reqRow.DesignBaseSHA + "`"
	}

	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	pr, cerr := client.CreatePR(ctx, remote, base, dev, title, body)
	if cerr == nil && pr != nil && pr.HTMLURL != "" {
		job.Append(store.LogLine{Type: "message", Content: fmt.Sprintf("🎉 已创建 PR #%d", pr.Number)})
		return pr.HTMLURL, true
	}
	if cerr != nil {
		// Likely "PR already exists" for this head→base (re-push fine-tuning) —
		// look up the existing open PR and surface its link.
		if existing := findExistingPR(client, remote, base, dev); existing != "" {
			job.Append(store.LogLine{Type: "message", Content: "ℹ️ 该分支已存在 PR，已推送更新: " + cerr.Error()})
			return existing, false
		}
		job.Append(store.LogLine{Type: "message", Content: "ℹ️ 自动创建 PR 失败（可点击下方链接手动创建）: " + cerr.Error()})
	}
	return prURL, false
}

// findExistingPR lists open PRs and returns the HTMLURL of the one whose head
// matches dev (and base matches when given). Empty when none / lookup fails.
func findExistingPR(client platform.Client, repoURL, base, dev string) string {
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	prs, err := client.ListOpenPRs(ctx, repoURL)
	if err != nil {
		return ""
	}
	for _, p := range prs {
		if p.HeadBranch == dev && (base == "" || p.BaseBranch == base) {
			return p.HTMLURL
		}
	}
	return ""
}

// loadProjectNoWrite re-reads the requirement's project inside a goroutine
// (after the response is already written) to get its platform config.
func (h *MergeHandler) loadProjectNoWrite(reqID string) (*model.Project, error) {
	reqRow, err := h.reqSvc.Get(reqID)
	if err != nil {
		return nil, err
	}
	return h.projectSvc.Get(reqRow.ProjectID)
}

// loadProjectGitStyle 读取指定项目的提交风格，返回「最终语言」与「已渲染的
// 规范块」。调用 service.ResolveCommitLang 按「override 优先 → stored 次之 →
// 空」优先级解析语言，再交给 service.BuildCommitStyleRules 渲染 preset +
// custom。读不到 / 项目不存在时返回空值对，调用方据此省略风格行。
//
// 一次 SELECT 取全四列：语言与规范在 UI 上是同一张卡片、在 prompt 里是同一
// 个块，分两次查只会多一次往返，没有任何一致性收益（同一行同一瞬间）。
// 包内私有，handler 包外部无需依赖此函数。
func loadProjectGitStyle(db *db.DB, projectID string) (string, service.CommitStyleRules) {
	if db == nil || projectID == "" {
		return "", service.CommitStyleRules{}
	}
	var lang, override, preset, custom string
	err := db.QueryRow(
		"SELECT commit_lang, commit_lang_override, commit_style_preset, commit_style_custom FROM projects WHERE id = ?",
		projectID,
	).Scan(&lang, &override, &preset, &custom)
	if err != nil {
		return "", service.CommitStyleRules{}
	}
	resolved := service.ResolveCommitLang(lang, override)
	return resolved, service.BuildCommitStyleRules(preset, custom, resolved)
}

// gitIdentityForReq returns the (name, email) the merge commit should use,
// looked up from the requirement's project → platform_token. Empty strings
// when the project has no token, the token has no identity set, or any
// lookup fails — commitAll treats empty as "skip -c injection" and falls
// back to git's normal config lookup, which preserves existing behaviour
// on dev machines that already have a global ~/.gitconfig.
func (h *MergeHandler) gitIdentityForReq(reqRow *model.Requirement) (string, string) {
	return lookupGitIdentity(h.projectSvc, h.platformSvc, reqRow)
}

// lookupGitIdentity resolves the (name, email) git committer identity for a
// requirement from its project → platform_token. It is shared by the merge
// flow (commit/push via -c user.name/user.email) and the coding stage — the
// latter injects GIT_AUTHOR_*/GIT_COMMITTER_* env into the claude
// subprocess so its Bash-tool `git commit` carries a real identity on hosts
// without ~/.gitconfig (e.g. the Docker container, where the node user has
// no global git identity). Empty strings on any miss; callers must treat
// empty as "skip injection, fall back to git config".
func lookupGitIdentity(projectSvc projectService, platformSvc *service.PlatformTokenService, reqRow *model.Requirement) (string, string) {
	if projectSvc == nil || platformSvc == nil || reqRow == nil {
		return "", ""
	}
	project, err := projectSvc.Get(reqRow.ProjectID)
	if err != nil || project == nil || project.PlatformTokenID == "" {
		return "", ""
	}
	tok, err := platformSvc.Get(project.PlatformTokenID)
	if err != nil || tok == nil {
		return "", ""
	}
	return tok.GitUserName, tok.GitUserEmail
}

// buildIdentityEnv returns the GIT_AUTHOR_* / GIT_COMMITTER_* env entries
// for the given (name, email). Either side may be empty; the matching pair
// is skipped. Returned slice is nil when both sides are empty, so callers
// can append unconditionally. Shared by sub_task_runner.go and
// wizard_orchestration.go so the env shape is locked in one place — the
// existing inline form at merge.go Resolve (merge.go:889-897) is
// intentionally kept inline to avoid an unrelated refactor.
//
// Empty-on-any-miss is the contract: projects whose platform token has
// no git_user_name / git_user_email (or no platform token at all) must
// keep falling back to the host's ~/.gitconfig rather than emit empty
// GIT_AUTHOR_NAME= / GIT_AUTHOR_EMAIL= strings, which git would treat as
// "set identity to the empty string" and reject with "Please tell me who
// you are" — exactly the bug this helper exists to prevent.
func buildIdentityEnv(name, email string) []string {
	var env []string
	if name != "" {
		env = append(env, "GIT_AUTHOR_NAME="+name, "GIT_COMMITTER_NAME="+name)
	}
	if email != "" {
		env = append(env, "GIT_AUTHOR_EMAIL="+email, "GIT_COMMITTER_EMAIL="+email)
	}
	return env
}

// Cleanup removes the requirement's isolated worktree (and prunes git's
// worktree metadata) plus its dev branch, so finished/abandoned requirements
// don't leave stray directories on disk. Refuses a dirty worktree unless
// force=true. Idempotent: a requirement without a worktree returns ok.
// POST /api/requirements/{id}/worktree/cleanup {force?:bool}
func (h *MergeHandler) Cleanup(w http.ResponseWriter, r *http.Request) {
	// base is the requirement's designated base branch (requirements.base_branch
	// → project.DefaultBranch → "main"); loadReqProject already resolves it.
	reqRow, dir, base, _, ok := h.loadReqProject(w, r)
	if !ok {
		return
	}
	var body struct {
		Force bool `json:"force"`
	}
	_ = json.NewDecoder(r.Body).Decode(&body)

	// Agent-server requirements: the dev environment to clean is the worktree
	// on the agent host, not a local one (start-coding never created a local
	// worktree for them). Run the remote cleanup FIRST, then fall through to
	// the local block so any stale local worktree from an earlier local run of
	// the same requirement is reclaimed too.
	if h.usesAgentServer(reqRow) {
		res := h.remoteCleanup(reqRow, body.Force)
		if len(res.dirty) > 0 {
			filesJSON, _ := json.Marshal(res.dirty)
			writeError(w, http.StatusConflict, "WORKTREE_DIRTY",
				"Agent 服务器上的 worktree 存在未提交改动，请先提交或勾选 force 强制清理: "+string(filesJSON))
			return
		}
		if res.errMsg != "" {
			writeError(w, http.StatusInternalServerError, "WORKTREE_REMOVE_FAILED", res.errMsg)
			return
		}
		// Clear the provenance along with the worktree fields: the environment
		// is gone, so later stages must not keep routing to that server.
		if perr := h.reqSvc.UpdateDevSource(reqRow.ID, service.DevSourceLocal, ""); perr != nil {
			log.Printf("[worktree-cleanup] clear dev_source for %s: %v", reqRow.ID, perr)
		}
		if reqRow.WorktreePath == "" {
			if perr := h.reqSvc.UpdateWorktree(reqRow.ID, "", ""); perr != nil {
				log.Printf("[worktree-cleanup] clear DB fields for %s: %v", reqRow.ID, perr)
			}
			msg := "已清理 Agent 服务器上的开发环境"
			if res.skipped {
				msg = "Agent 服务器上无 worktree 需要清理"
			}
			writeJSON(w, http.StatusOK, map[string]interface{}{"ok": true, "message": msg, "remote": true})
			return
		}
		// else: keep going and clean the local leftovers too.
	}

	// No-branch 模式:现在它有真实的隔离 worktree(detached HEAD @ base 线),
	// 所以清理要真的把它删掉。只有「旧版本直接在项目目录开发」的行
	// (worktree_path 为空)才真的无事可做 —— 那时「清理」= 清掉残留字段。
	if reqRow.NoBranch && reqRow.WorktreePath == "" {
		if reqRow.BranchName != "" {
			if cerr := h.reqSvc.UpdateWorktree(reqRow.ID, "", ""); cerr != nil {
				log.Printf("[worktree-cleanup] %s: no-branch clear stale fields: %v", reqRow.ID, cerr)
			}
		}
		writeJSON(w, http.StatusOK, map[string]interface{}{
			"ok":        true,
			"message":   "不创建分支模式（旧版本直接在项目目录开发）:无 worktree 需要清理",
			"no_branch": true,
		})
		return
	}

	if reqRow.WorktreePath == "" {
		writeJSON(w, http.StatusOK, map[string]interface{}{"ok": true, "message": "无 worktree 需要清理"})
		return
	}

	wtPath := reqRow.WorktreePath
	// Drift guard: refuse to remove a worktree whose path does not match the
	// current reqID at the current project. Otherwise the cleanup endpoint
	// could rm -rf an unrelated requirement's directory
	// (req_c46e8d66491ae3a2 → req_cd5079181af7335a contamination).
	if matches, expected := WorktreePathMatches(reqRow.ID, wtPath, dir); !matches {
		log.Printf("[merge-cleanup] %s: refused to remove drifted worktree_path %q (expected %q) — clearing row and skipping",
			reqRow.ID, wtPath, expected)
		if cerr := h.reqSvc.ClearWorktree(reqRow.ID); cerr != nil {
			log.Printf("[merge-cleanup] %s: ClearWorktree after drift refusal failed: %v", reqRow.ID, cerr)
		}
		writeJSON(w, http.StatusOK, map[string]interface{}{"ok": true, "message": "持久化的 worktree 路径与 reqID 不匹配，已清理，无 worktree 实际删除"})
		return
	}
	// The worktree directory still exists → remove it via git. A dirty worktree
	// is refused unless force is set, so an in-progress dev tree isn't dropped
	// accidentally.
	if _, statErr := os.Stat(wtPath); statErr == nil {
		if !body.Force {
			if dirty := uncommittedFiles(wtPath); len(dirty) > 0 {
				filesJSON, _ := json.Marshal(dirty)
				writeError(w, http.StatusConflict, "WORKTREE_DIRTY",
					"worktree 存在未提交改动，请先提交或勾选 force 强制清理: "+string(filesJSON))
				return
			}
			// A detached HEAD's COMMITS are invisible to uncommittedFiles()
			// (it only lists uncommitted files), so the dirty check above
			// would happily delete a worktree that still holds unshipped
			// commits. Count them explicitly.
			if reqRow.NoBranch {
				if n := unpushedCommitCount(wtPath, base); n > 0 {
					writeError(w, http.StatusConflict, "WORKTREE_UNPUSHED",
						fmt.Sprintf("worktree 尚有 %d 个未推送到 %s 的提交，请先推送或勾选 force 强制清理", n, base))
					return
				}
			}
		}
		if err := RemoveWorktree(dir, wtPath, body.Force); err != nil {
			writeError(w, http.StatusInternalServerError, "WORKTREE_REMOVE_FAILED",
				"移除 worktree 失败: "+err.Error())
			return
		}
	}
	// Prune stale worktree metadata whether or not the dir existed, then clear
	// the DB fields so later stages fall back to the shared checkout.
	_, _ = gitRun(dir, "worktree", "prune")

	if reqRow.BranchName != "" {
		// Best-effort branch delete; non-fatal if it fails (not merged, or
		// still checked out somewhere — the user can drop it manually).
		if _, err := gitRun(dir, "branch", "-D", reqRow.BranchName); err != nil {
			log.Printf("[worktree-cleanup] branch -D %s failed (ok): %v", reqRow.BranchName, err)
		}
	} else if reqRow.NoBranch {
		// A no-branch row has no branch of its own, but a requirement that
		// started in branch mode (or went through the design stage before
		// the no_branch choice was made) can still have a leftover
		// feat/<reqID> branch. Drop it by its derived name.
		designBranch := requirementBranchName(reqRow.Kind, reqRow.ID)
		if _, err := gitRun(dir, "branch", "-D", designBranch); err != nil {
			log.Printf("[worktree-cleanup] %s: 清理设计阶段分支 %s 失败（可忽略）: %v", reqRow.ID, designBranch, err)
		}
	}
	if perr := h.reqSvc.UpdateWorktree(reqRow.ID, "", ""); perr != nil {
		log.Printf("[worktree-cleanup] clear DB fields for %s: %v", reqRow.ID, perr)
	}
	// The local dev environment is gone too — drop the provenance so the next
	// stage picks its execution target fresh instead of inheriting a stale one.
	if perr := h.reqSvc.UpdateDevSource(reqRow.ID, service.DevSourceLocal, ""); perr != nil {
		log.Printf("[worktree-cleanup] clear dev_source for %s: %v", reqRow.ID, perr)
	}

	writeJSON(w, http.StatusOK, map[string]interface{}{"ok": true})
}
