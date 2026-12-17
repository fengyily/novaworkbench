package service

import (
	"context"
	"database/sql"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"log"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"time"

	"github.com/novaworkbench/backend/internal/db"
	"github.com/novaworkbench/backend/internal/model"
	"github.com/novaworkbench/backend/internal/util"
)

type ProjectService struct {
	db        *db.DB
	platforms *PlatformTokenService
	// gitCredSvc resolves the project's platform token into a GIT_ASKPASS
	// env for any git fetch / pull triggered on the project checkout. nil is
	// tolerated (the methods below short-circuit on empty projectID or
	// nil service so unit tests don't have to wire a full credential
	// service just to exercise the gate logic).
	gitCredSvc *GitCredentialService
}

// SyncStatus* constants drive the projects.sync_status column (see schema.go's
// last_synced_* ALTERs). The wizard's EnsureClonedAndSynced stamps one of these
// after every clone/fetch attempt; the value is exposed via GET /api/projects/{id}
// so the ProjectDetail badge and the architect-design "24h stale" hint can read
// it without a new endpoint. New rows default to SyncStatusIdle via the column
// DEFAULT clause, so legacy / pre-migration projects render as "待同步" without
// a backfill.
const (
	SyncStatusIdle  = "idle"  // project has never been synced (clone or fetch)
	SyncStatusOK    = "ok"    // last sync attempt succeeded (cloned or fetched)
	SyncStatusError = "error" // last sync attempt failed; wizard fell back to local snapshot
)

// ProjectRef is a lightweight project handle (id + path) used by callers that
// only need to locate the on-disk project (e.g. description backfill).
type ProjectRef struct {
	ID        string
	LocalPath string
}

func NewProjectService(db *db.DB, platforms *PlatformTokenService, gitCredSvc *GitCredentialService) *ProjectService {
	return &ProjectService{db: db, platforms: platforms, gitCredSvc: gitCredSvc}
}

func (s *ProjectService) List() ([]model.Project, error) {
	return s.ListForUser("", true)
}

// requirementCountsExpr returns the SQL expression list that yields the
// 需求数 / 问题数 / 想法数 columns for the project row identified by
// projectsRef (the qualified name of the `projects` table in the enclosing
// query: "p" when it is aliased, "projects" otherwise).
//
// Why this exists: the three numbers used to be denormalized columns on the
// `projects` row (requirement_count / issue_count / idea_count). NOTHING ever
// wrote them — ProjectService.Add's INSERT does not list them and no UPDATE
// anywhere in the tree touches them — so they kept the schema default of 0
// forever and every project rendered 0 / 0 / 0 on /projects. (The alterColumns
// comment in db/schema.go said so too: "the count is a creation-time snapshot
// only ... no historical backfill" — the snapshot writer was never written.)
// Deriving the counts from `requirements` makes `requirements` the single
// source of truth, so the numbers can no longer drift.
//
// Semantics (do not change without updating the front-end contract note in
// frontend/src/api/client.ts):
//   - one bucket per kind — 'requirement' → 需求数, 'issue' → 问题数,
//     'idea' → 想法数. The 'wiki' kind is a knowledge-base entry that never
//     enters the development pipeline and has no column on the list page, so
//     it is counted in none of the three.
//   - an empty kind is a legacy row written before the kind column existed;
//     it means "requirement" (mirrors RequirementService.normalizeKind).
//   - status is NOT filtered: every requirement counts, including
//     'archived'. Archiving a requirement into the knowledge base does not
//     un-create it, and the column is a project-level inventory. Excluding
//     archived would drop a fully-archived project back to 0 / 0 / 0 —
//     exactly the symptom this fix removes.
//
// projectsRef is a code constant ("p" / "projects"), never user input.
// The correlated subqueries hit idx_req_project (requirements(project_id)),
// so the list endpoint still issues exactly ONE statement.
func requirementCountsExpr(projectsRef string) string {
	return `(SELECT COUNT(*) FROM requirements r WHERE r.project_id = ` + projectsRef + `.id AND (r.kind = 'requirement' OR r.kind = '')) AS requirement_count` +
		`, (SELECT COUNT(*) FROM requirements r WHERE r.project_id = ` + projectsRef + `.id AND r.kind = 'issue') AS issue_count` +
		`, (SELECT COUNT(*) FROM requirements r WHERE r.project_id = ` + projectsRef + `.id AND r.kind = 'idea') AS idea_count`
}

// ListForUser returns the projects visible to userID. Admins (isAdmin=true)
// see every non-deleted project; non-admins see only projects assigned via the
// user_projects table. An empty userID with isAdmin=true (the historical
// call site / NOVA_AUTH_DISABLED bypass) returns all projects.
//
// Rows carry a per-user `starred` flag from the project_stars LEFT JOIN and
// starred projects sort first, so both /projects and the dashboard (which
// reuses this through DashboardForUser) pin them to the top. With an empty
// userID the JOIN matches nothing, every row is starred=false and the order
// degrades to the historical updated_at DESC.
func (s *ProjectService) ListForUser(userID string, isAdmin bool) ([]model.Project, error) {
	// userID feeds the JOIN predicate, which precedes WHERE in the statement —
	// it must therefore be the FIRST arg, because *db.DB rebinds `?` to $N on
	// PostgreSQL strictly by position.
	args := []any{userID}
	// CASE WHEN ... THEN 0 ELSE 1 END (INTEGER) rather than a bare IS NOT NULL
	// so the scanned type matches the existing description_manual INTEGER→bool
	// path on all three dialects.
	q := `SELECT p.id, p.name, p.local_path, p.remote_url, p.status, p.default_branch,
		p.project_type, p.claude_files, p.platform_type, p.platform_token_id, p.added_at, p.updated_at, p.last_scanned_at,
		p.deleted_at, p.deleted_dir, p.description, p.description_manual, p.description_hash, p.claude_project_slug,
		p.commit_lang, p.commit_lang_override, p.commit_lang_source, p.commit_lang_updated_at,
		p.commit_mode, p.commit_script, p.commit_style_preset, p.commit_style_custom,
		p.last_synced_at, p.last_synced_commit, p.sync_status,
		` + requirementCountsExpr("p") + `,
		CASE WHEN ps.user_id IS NULL THEN 0 ELSE 1 END AS starred
		FROM projects p
		LEFT JOIN project_stars ps ON ps.project_id = p.id AND ps.user_id = ?`
	if !isAdmin || userID == "" {
		if userID == "" {
			// No user and not admin → nothing visible.
			return []model.Project{}, nil
		}
		q += ` WHERE p.deleted_at IS NULL AND p.id IN (SELECT project_id FROM user_projects WHERE user_id = ?)`
		args = append(args, userID)
	} else {
		q += ` WHERE p.deleted_at IS NULL`
	}
	q += ` ORDER BY starred DESC, p.updated_at DESC`
	rows, err := s.db.Query(q, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var projects []model.Project
	for rows.Next() {
		var p model.Project
		err := rows.Scan(&p.ID, &p.Name, &p.LocalPath, &p.RemoteURL, &p.Status,
			&p.DefaultBranch, &p.ProjectType, &p.ClaudeFiles, &p.PlatformType, &p.PlatformTokenID,
			&p.AddedAt, &p.UpdatedAt, &p.LastScannedAt, &p.DeletedAt, &p.DeletedDir, &p.Description, &p.DescriptionManual, &p.DescriptionHash,
			&p.ClaudeProjectSlug,
			&p.CommitLang, &p.CommitLangOverride, &p.CommitLangSource, &p.CommitLangUpdatedAt,
			&p.CommitMode, &p.CommitScript, &p.CommitStylePreset, &p.CommitStyleCustom,
			&p.LastSyncedAt, &p.LastSyncedCommit, &p.SyncStatus,
			&p.RequirementCount, &p.IssueCount, &p.IdeaCount, &p.Starred)
		if err != nil {
			return nil, err
		}
		projects = append(projects, p)
	}
	return projects, nil
}

// SetStar toggles userID's star on projectID. Stars are a per-user view
// preference: they only affect that user's list ordering, never anyone else's,
// so no project.manage permission is required — the caller's access to the
// project is checked by the handler.
//
// starred=false removes the row; re-starring an already-starred project only
// refreshes starred_at, so the call is idempotent in both directions.
func (s *ProjectService) SetStar(userID, projectID string, starred bool) error {
	if userID == "" {
		return fmt.Errorf("STAR_FAILED: missing user")
	}
	var exists int
	if err := s.db.QueryRow(
		`SELECT COUNT(*) FROM projects WHERE id = ? AND deleted_at IS NULL`, projectID,
	).Scan(&exists); err != nil {
		return fmt.Errorf("STAR_FAILED: lookup: %w", err)
	}
	if exists == 0 {
		return fmt.Errorf("PROJECT_NOT_FOUND: %s", projectID)
	}
	if !starred {
		if _, err := s.db.Exec(
			`DELETE FROM project_stars WHERE user_id = ? AND project_id = ?`, userID, projectID,
		); err != nil {
			return fmt.Errorf("STAR_FAILED: delete: %w", err)
		}
		return nil
	}
	q := `INSERT INTO project_stars (user_id, project_id, starred_at) VALUES (?, ?, ?)` +
		s.db.OnConflict("user_id, project_id", "starred_at = excluded.starred_at")
	if _, err := s.db.Exec(q, userID, projectID, time.Now()); err != nil {
		return fmt.Errorf("STAR_FAILED: insert: %w", err)
	}
	return nil
}

// CanAccess reports whether userID may access projectID. Admins see all; an
// empty userID with isAdmin=true (auth bypass) sees all.
func (s *ProjectService) CanAccess(userID string, isAdmin bool, projectID string) (bool, error) {
	if isAdmin || userID == "" {
		return true, nil
	}
	var count int
	err := s.db.QueryRow(
		`SELECT COUNT(*) FROM user_projects WHERE user_id = ? AND project_id = ?`, userID, projectID,
	).Scan(&count)
	if err != nil {
		return false, err
	}
	return count > 0, nil
}

// ListAllLocalPaths returns local_path values for every active (non
// soft-deleted) project. Used by FsHandler to build the path allow-list for
// /api/fs/*. Empty strings and NULLs are skipped. Returns nil + error on
// query failure.
func (s *ProjectService) ListAllLocalPaths(ctx context.Context) ([]string, error) {
	rows, err := s.db.QueryContext(ctx,
		`SELECT local_path FROM projects WHERE deleted_at IS NULL AND local_path <> ''`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []string
	for rows.Next() {
		var p string
		if err := rows.Scan(&p); err != nil {
			continue
		}
		out = append(out, p)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	return out, nil
}

func (s *ProjectService) Get(id string) (*model.Project, error) {
	var p model.Project
	err := s.db.QueryRow(`SELECT id, name, local_path, remote_url, status, default_branch,
		project_type, claude_files, platform_type, platform_token_id, added_at, updated_at, last_scanned_at,
		deleted_at, deleted_dir, description, description_manual, description_hash, claude_project_slug,
		commit_lang, commit_lang_override, commit_lang_source, commit_lang_updated_at,
		commit_mode, commit_script, commit_style_preset, commit_style_custom,
		last_synced_at, last_synced_commit, sync_status,
		`+requirementCountsExpr("projects")+`
		FROM projects WHERE id = ? AND deleted_at IS NULL`, id).Scan(
		&p.ID, &p.Name, &p.LocalPath, &p.RemoteURL, &p.Status,
		&p.DefaultBranch, &p.ProjectType, &p.ClaudeFiles, &p.PlatformType, &p.PlatformTokenID,
		&p.AddedAt, &p.UpdatedAt, &p.LastScannedAt, &p.DeletedAt, &p.DeletedDir, &p.Description, &p.DescriptionManual, &p.DescriptionHash,
		&p.ClaudeProjectSlug,
		&p.CommitLang, &p.CommitLangOverride, &p.CommitLangSource, &p.CommitLangUpdatedAt,
		&p.CommitMode, &p.CommitScript, &p.CommitStylePreset, &p.CommitStyleCustom,
		&p.LastSyncedAt, &p.LastSyncedCommit, &p.SyncStatus,
		&p.RequirementCount, &p.IssueCount, &p.IdeaCount)
	if err == sql.ErrNoRows {
		return nil, fmt.Errorf("project not found")
	}
	if err != nil {
		return nil, err
	}
	return &p, nil
}

// getAny returns a project regardless of soft-delete state (used by Remove/Restore).
func (s *ProjectService) getAny(id string) (*model.Project, error) {
	var p model.Project
	err := s.db.QueryRow(`SELECT id, name, local_path, remote_url, status, default_branch,
		project_type, claude_files, platform_type, platform_token_id, added_at, updated_at, last_scanned_at,
		deleted_at, deleted_dir, description, description_manual, description_hash, claude_project_slug,
		commit_lang, commit_lang_override, commit_lang_source, commit_lang_updated_at,
		commit_mode, commit_script, commit_style_preset, commit_style_custom,
		last_synced_at, last_synced_commit, sync_status,
		`+requirementCountsExpr("projects")+`
		FROM projects WHERE id = ?`, id).Scan(
		&p.ID, &p.Name, &p.LocalPath, &p.RemoteURL, &p.Status,
		&p.DefaultBranch, &p.ProjectType, &p.ClaudeFiles, &p.PlatformType, &p.PlatformTokenID,
		&p.AddedAt, &p.UpdatedAt, &p.LastScannedAt, &p.DeletedAt, &p.DeletedDir, &p.Description, &p.DescriptionManual, &p.DescriptionHash,
		&p.ClaudeProjectSlug,
		&p.CommitLang, &p.CommitLangOverride, &p.CommitLangSource, &p.CommitLangUpdatedAt,
		&p.CommitMode, &p.CommitScript, &p.CommitStylePreset, &p.CommitStyleCustom,
		&p.LastSyncedAt, &p.LastSyncedCommit, &p.SyncStatus,
		&p.RequirementCount, &p.IssueCount, &p.IdeaCount)
	if err == sql.ErrNoRows {
		return nil, fmt.Errorf("project not found")
	}
	if err != nil {
		return nil, err
	}
	return &p, nil
}

// ListTrash returns soft-deleted projects (deleted_at IS NOT NULL).
func (s *ProjectService) ListTrash() ([]model.Project, error) {
	rows, err := s.db.Query(`SELECT id, name, local_path, remote_url, status, default_branch,
		project_type, claude_files, platform_type, platform_token_id, added_at, updated_at, last_scanned_at,
		deleted_at, deleted_dir, description, description_manual, description_hash, claude_project_slug,
		commit_lang, commit_lang_override, commit_lang_source, commit_lang_updated_at,
		commit_mode, commit_script, commit_style_preset, commit_style_custom,
		last_synced_at, last_synced_commit, sync_status,
		` + requirementCountsExpr("projects") + `
		FROM projects WHERE deleted_at IS NOT NULL ORDER BY deleted_at DESC`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var projects []model.Project
	for rows.Next() {
		var p model.Project
		err := rows.Scan(&p.ID, &p.Name, &p.LocalPath, &p.RemoteURL, &p.Status,
			&p.DefaultBranch, &p.ProjectType, &p.ClaudeFiles, &p.PlatformType, &p.PlatformTokenID,
			&p.AddedAt, &p.UpdatedAt, &p.LastScannedAt, &p.DeletedAt, &p.DeletedDir, &p.Description, &p.DescriptionManual, &p.DescriptionHash,
			&p.ClaudeProjectSlug,
			&p.CommitLang, &p.CommitLangOverride, &p.CommitLangSource, &p.CommitLangUpdatedAt,
			&p.CommitMode, &p.CommitScript, &p.CommitStylePreset, &p.CommitStyleCustom,
			&p.LastSyncedAt, &p.LastSyncedCommit, &p.SyncStatus,
			&p.RequirementCount, &p.IssueCount, &p.IdeaCount)
		if err != nil {
			return nil, err
		}
		projects = append(projects, p)
	}
	return projects, nil
}

// Add registers a project in one of three modes:
//
//  1. remote + no local_path  → clone into ~/workspace/<repo-name>
//  2. remote + local_path     → clone into the user-supplied directory
//  3. local_path only         → register an already-cloned git repository
//
// Mode 1 keeps its historic behaviour byte-for-byte. Mode 2 refuses a
// non-empty target directory (never overwrites, never deletes). Mode 3
// detects the repository's origin and base branch so the registered project
// behaves like a cloned one.
func (s *ProjectService) Add(req model.AddProjectRequest) (*model.Project, error) {
	log.Printf("[gitlab-debug] service.Add entry: remote_url=%q platform_type=%q platform_token_id=%q branch=%q local_path=%q",
		req.RemoteURL, req.PlatformType, req.PlatformTokenID, req.Branch, req.LocalPath)

	remoteURL := strings.TrimSpace(req.RemoteURL)
	localPath := strings.TrimSpace(req.LocalPath)

	switch {
	case remoteURL == "" && localPath == "":
		return nil, fmt.Errorf("PATH_INVALID: local_path or remote_url is required")
	case remoteURL == "":
		// Mode 3 — local repository.
		return s.addLocalRepo(req, localPath)
	case localPath == "":
		// Mode 1 — clone into the default workspace location.
		home, _ := os.UserHomeDir()
		name := repoName(remoteURL)
		if name == "" {
			return nil, fmt.Errorf("REMOTE_URL_INVALID: cannot derive a repository directory name from %s", redactUserinfo(remoteURL))
		}
		localPath = filepath.Join(home, "workspace", name)
		// Legacy behaviour: an existing directory is reused as-is (the clone
		// is skipped) instead of being rejected.
		return s.addClonedRepo(req, localPath, false)
	default:
		// Mode 2 — clone into an explicit target directory.
		normalized, err := normalizeProjectPath(localPath)
		if err != nil {
			return nil, err
		}
		// An explicit target that already holds a git checkout is registered
		// as-is (after verifying its origin) instead of being cloned into —
		// cloning over an existing checkout would mix two histories.
		if isGitRepo(normalized) {
			return s.addExistingCheckout(req, normalized, remoteURL)
		}
		return s.addClonedRepo(req, normalized, true)
	}
}

// addLocalRepo registers an already-existing git repository without cloning
// or writing anything into it.
//
// The origin remote and the base branch are detected so the project behaves
// like a freshly cloned one: without a remote the sync pipeline would skip
// the repository entirely, and without a base branch the `origin/<base>`
// lookups would miss on master/develop checkouts.
//
// The origin is stored with its credentials stripped — a local checkout's
// origin often embeds a personal access token, and the projects table is
// exposed through the API and the logs.
func (s *ProjectService) addLocalRepo(req model.AddProjectRequest, rawPath string) (*model.Project, error) {
	path, err := normalizeProjectPath(rawPath)
	if err != nil {
		return nil, err
	}

	info, statErr := os.Stat(path)
	if statErr != nil {
		if os.IsNotExist(statErr) {
			return nil, fmt.Errorf("PATH_NOT_FOUND: %s does not exist", path)
		}
		return nil, fmt.Errorf("PATH_INVALID: cannot stat %s: %w", path, statErr)
	}
	if !info.IsDir() {
		return nil, fmt.Errorf("PATH_NOT_DIRECTORY: %s is not a directory", path)
	}

	if !isGitRepo(path) {
		// `init_git` stays supported for the wizard's "create a new project
		// directory" flow — it is the one caller that legitimately hands us
		// a directory that is not a repository yet.
		if !req.InitGit {
			return nil, fmt.Errorf("NOT_A_GIT_REPO: %s is not a git repository (only git repos are supported)", path)
		}
		cmd := exec.Command("git", "init")
		cmd.Dir = path
		if out, err := cmd.CombinedOutput(); err != nil {
			return nil, wrapGitError("git init", string(out), err)
		}
	}

	originURL, detectedBranch := detectLocalRepoFacts(path)

	// The platform token is optional here (no clone happens), but when one
	// is supplied it is persisted for later PR review — so make sure the
	// pair is coherent instead of storing a token that can never work.
	if err := s.validateLocalToken(req.PlatformType, req.PlatformTokenID, originURL); err != nil {
		return nil, err
	}

	branch := strings.TrimSpace(req.Branch)
	if branch == "" {
		branch = detectedBranch
	}
	if branch == "" {
		branch = "main"
	}

	return s.insertProject(path, originURL, branch, req)
}

// validateLocalToken checks the platform/token pairing for a local add.
//
// No token at all is fine — the checkout already exists, so no clone needs
// credentials. When a token IS supplied it must belong to the platform the
// request claims, and the platform must match the repository's origin host
// (when that host is recognizable) so a later sync doesn't push to the
// wrong forge.
func (s *ProjectService) validateLocalToken(platformType, tokenID, originURL string) error {
	if tokenID == "" {
		return nil
	}
	if platformType == "" {
		return fmt.Errorf("TOKEN_NOT_FOUND: token id and platform must be supplied together")
	}
	if s.platforms == nil {
		return fmt.Errorf("TOKEN_NOT_FOUND: platform tokens are unavailable")
	}
	tok, err := s.platforms.Get(tokenID)
	if err != nil {
		return fmt.Errorf("TOKEN_NOT_FOUND: %w", err)
	}
	if tok.Platform != platformType {
		return fmt.Errorf("PLATFORM_MISMATCH: token is for %q, request asked for %q", tok.Platform, platformType)
	}
	if host, ok := urlHost(originURL); ok {
		if hp := hostPlatform(host); hp != "" && hp != tok.Platform {
			return fmt.Errorf("PLATFORM_MISMATCH: remote host %q belongs to %q but token is for %q", host, hp, tok.Platform)
		}
	}
	return nil
}

// addExistingCheckout registers a git checkout that already exists on disk
// while the caller also named a remote.
//
// The two remotes must agree: registering a project whose remote_url differs
// from the checkout's actual origin would make every later sync fetch from
// — and every later push publish to — the wrong repository.
func (s *ProjectService) addExistingCheckout(req model.AddProjectRequest, path, suppliedRemote string) (*model.Project, error) {
	originURL, detectedBranch := detectLocalRepoFacts(path)

	supplied := strings.TrimSpace(redactUserinfo(suppliedRemote))
	if originURL != "" && supplied != "" && supplied != originURL {
		return nil, fmt.Errorf("REMOTE_MISMATCH: %s points at %q but the request asked for %q", path, originURL, supplied)
	}
	if originURL == "" {
		originURL = supplied
	}

	branch := strings.TrimSpace(req.Branch)
	if branch == "" {
		branch = detectedBranch
	}
	if branch == "" {
		branch = "main"
	}

	return s.insertProject(path, originURL, branch, req)
}

// addClonedRepo clones a remote into path (modes 1 and 2) and registers the
// result.
//
// strictTarget is set for mode 2 (an explicit user-supplied directory). In
// that mode the target must not exist or must be empty: git happily clones
// into a non-empty directory and would mix the remote's content with
// whatever is already there, so the request is refused instead. Nothing is
// ever deleted to make room — the caller is told to pick another directory
// or to register the existing checkout through the local mode.
//
// Mode 1 (the default ~/workspace/<repo> location) keeps its historic
// behaviour: an existing directory is reused and the clone is skipped.
func (s *ProjectService) addClonedRepo(req model.AddProjectRequest, path string, strictTarget bool) (*model.Project, error) {
	remoteURL := strings.TrimSpace(req.RemoteURL)

	// Validate the optional platform/token pairing before any disk work so
	// a bad token never leaves a half-cloned tree behind.
	tokenSecret, tokenPlatform, tokenBaseURL, tokenGitUserName, err := s.resolveCloneAuth(req.PlatformType, req.PlatformTokenID, remoteURL)
	if err != nil {
		return nil, err
	}

	// Pre-clone token validation: each platform's git HTTP basic auth and the
	// `/user` endpoint use different auth paths, so a token that's valid for
	// the API may still be rejected on `git clone` (e.g. missing
	// `read_repository` scope, or the platform admin disabled basic auth on
	// the git endpoints). Validate up-front and return a specific error
	// instead of the cryptic "HTTP Basic: Access denied" from git. The
	// dispatcher in validatePlatformToken handles github / gitlab / gitea /
	// bitbucket uniformly.
	if tokenSecret != "" && tokenPlatform != "" {
		if vErr := validatePlatformToken(tokenPlatform, tokenBaseURL, tokenSecret, remoteURL); vErr != nil {
			return nil, vErr
		}
	}

	// Inspect the target before cloning.
	info, statErr := os.Stat(path)
	targetExists := false
	switch {
	case statErr != nil && os.IsNotExist(statErr):
		// An explicitly named target must sit in an existing directory —
		// otherwise a typo in the path silently creates a stray tree.
		// The default workspace location is exempt: git creates the
		// intermediate directories itself, which is the historic behaviour.
		if strictTarget {
			parent := filepath.Dir(path)
			pInfo, pErr := os.Stat(parent)
			if pErr != nil || !pInfo.IsDir() {
				return nil, fmt.Errorf("PARENT_NOT_FOUND: parent directory %s does not exist", parent)
			}
		}
	case statErr != nil:
		return nil, fmt.Errorf("PATH_INVALID: cannot stat %s: %w", path, statErr)
	case !info.IsDir():
		return nil, fmt.Errorf("PATH_NOT_DIRECTORY: %s is not a directory", path)
	default:
		targetExists = true
		if strictTarget && !isEmptyDir(path) {
			return nil, fmt.Errorf("DIR_NOT_EMPTY: %s is not empty — pick an empty directory, or register the existing checkout with the local mode", path)
		}
	}

	// Clone unless the target already holds a checkout. Mode 1 (the default
	// ~/workspace/<repo> location) keeps its historic behaviour of reusing an
	// existing directory; mode 2 clones into the (empty or missing) target
	// the user picked.
	needClone := !targetExists || (strictTarget && isEmptyDir(path))
	if needClone {
		if err := cloneRepo(remoteURL, req.Branch, path, tokenPlatform, tokenSecret, tokenGitUserName); err != nil {
			// A failed clone outside the default workspace leaves its
			// wreckage behind (the cleanup guard only removes trees inside
			// ~/workspace). Tell the user so the retry isn't blocked by a
			// DIR_NOT_EMPTY on the leftovers.
			if isHalfClonedTree(path) && !isInsideDefaultWorkspace(path) {
				return nil, fmt.Errorf("%w (the partial clone was left in %s — delete that directory before retrying)", err, path)
			}
			return nil, err
		}
	}

	// The target must be a git repository — the clone above guarantees it,
	// but a pre-existing directory may hold anything.
	if !isGitRepo(path) {
		if !req.InitGit {
			return nil, fmt.Errorf("NOT_A_GIT_REPO: %s is not a git repository (only git repos are supported)", path)
		}
		cmd := exec.Command("git", "init")
		cmd.Dir = path
		if out, err := cmd.CombinedOutput(); err != nil {
			return nil, wrapGitError("git init", string(out), err)
		}
	}

	branch := strings.TrimSpace(req.Branch)
	if branch == "" {
		branch = "main"
	}
	return s.insertProject(path, remoteURL, branch, req)
}

// insertProject writes the project row for an already-validated directory.
//
// A soft-deleted project may still occupy the path — projects.local_path is
// a table-level UNIQUE key and a soft delete only stamps deleted_at — so
// such a row is revived (its requirement history and settings survive)
// instead of failing the insert with a constraint violation.
func (s *ProjectService) insertProject(path, remoteURL, branch string, req model.AddProjectRequest) (*model.Project, error) {
	projectType := detectProjectType(path)
	name := filepath.Base(path)
	claudeFiles := detectClaudeFiles(path)

	// Active duplicate → conflict.
	var active int
	s.db.QueryRow("SELECT COUNT(*) FROM projects WHERE local_path = ? AND deleted_at IS NULL", path).Scan(&active)
	if active > 0 {
		return nil, fmt.Errorf("PROJECT_ALREADY_ADDED: project already added: %s", path)
	}

	now := time.Now()

	// Soft-deleted duplicate → revive the existing row.
	var trashedID string
	err := s.db.QueryRow("SELECT id FROM projects WHERE local_path = ? AND deleted_at IS NOT NULL", path).Scan(&trashedID)
	if err == nil {
		_, upErr := s.db.Exec(`UPDATE projects SET deleted_at = NULL, deleted_dir = 0, name = ?, remote_url = ?,
				default_branch = ?, project_type = ?, claude_files = ?, platform_type = ?, platform_token_id = ?,
				updated_at = ?
			WHERE id = ?`,
			name, remoteURL, branch, projectType, claudeFiles,
			req.PlatformType, req.PlatformTokenID, now, trashedID)
		if upErr != nil {
			return nil, fmt.Errorf("failed to restore project: %w", upErr)
		}
		return s.Get(trashedID)
	}

	id := util.NewID("proj")
	// platform_type/platform_token_id may be empty (public repo, no token).
	// Persist them when supplied so PR review reuses the same credentials.
	_, err = s.db.Exec(`INSERT INTO projects (id, name, local_path, remote_url, status, default_branch, project_type, claude_files,
			platform_type, platform_token_id, added_at, updated_at)
		VALUES (?, ?, ?, ?, 'active', ?, ?, ?, ?, ?, ?, ?)`,
		id, name, path, remoteURL, branch, projectType, claudeFiles,
		req.PlatformType, req.PlatformTokenID, now, now)
	if err != nil {
		return nil, fmt.Errorf("failed to insert project: %w", err)
	}

	return s.Get(id)
}

// resolveCloneAuth validates the platform/token pair supplied with a remote
// add. Returns the raw token secret + its platform kind so cloneRepo can
// build an authenticated URL / ssh command. Errors are surfaced with stable
// prefixes the handler maps to HTTP status codes:
//
//	TOKEN_NOT_FOUND  — token ID missing or unknown
//	PLATFORM_MISMATCH — token platform doesn't match the user-supplied platform_type
//	                    (and can't be inferred from the remote URL host)
//
// Both platformType and tokenID must be set together — passing one without
// the other is treated as TOKEN_NOT_FOUND to keep the contract explicit.
func (s *ProjectService) resolveCloneAuth(platformType, tokenID, remoteURL string) (string, string, string, string, error) {
	host, _ := urlHost(remoteURL)
	log.Printf("[gitlab-debug] resolveCloneAuth in: platform_type=%q token_id=%q remote_host=%q",
		platformType, tokenID, host)
	if tokenID == "" && platformType == "" {
		log.Printf("[gitlab-debug] resolveCloneAuth early-return: no token requested (public-repo path)")
		return "", "", "", "", nil
	}
	if tokenID == "" || platformType == "" {
		return "", "", "", "", fmt.Errorf("TOKEN_NOT_FOUND: token id and platform must be supplied together")
	}
	tok, err := s.platforms.Get(tokenID)
	if err != nil {
		log.Printf("[gitlab-debug] resolveCloneAuth platforms.Get(%q) err=%v", tokenID, err)
		return "", "", "", "", fmt.Errorf("TOKEN_NOT_FOUND: %w", err)
	}
	if tok.Platform != platformType {
		return "", "", "", "", fmt.Errorf("PLATFORM_MISMATCH: token is for %q, request asked for %q", tok.Platform, platformType)
	}
	// Defensive: if the URL host suggests a different platform than the
	// supplied token (e.g. github token + gitlab.com URL), refuse the clone
	// rather than silently push the wrong creds.
	if host != "" && hostPlatform(host) != "" && hostPlatform(host) != tok.Platform {
		return "", "", "", "", fmt.Errorf("PLATFORM_MISMATCH: remote host %q belongs to %q but token is for %q",
			host, hostPlatform(host), tok.Platform)
	}
	log.Printf("[gitlab-debug] resolveCloneAuth out: token=%s platform=%q base_url=%q git_user_name=%q",
		redactToken(tok.Token), tok.Platform, tok.BaseURL, tok.GitUserName)
	return tok.Token, tok.Platform, tok.BaseURL, tok.GitUserName, nil
}

// urlHost extracts the lowercased hostname from a git URL. Returns
// ("", false) for SSH-style scp-like URLs (git@github.com:foo/bar.git),
// where the "host" is buried in the userinfo and a different parser is
// needed — hostPlatform handles those too.
func urlHost(raw string) (string, bool) {
	u, err := url.Parse(raw)
	if err != nil || u.Host == "" {
		return "", false
	}
	return strings.ToLower(u.Hostname()), true
}

// isSSHRemote reports whether raw is an SSH-form git URL that requires the
// `ssh` binary on PATH (i.e. `git` would invoke `GIT_SSH_COMMAND=ssh …`).
// Both the explicit `ssh://` scheme and the scp-like `user@host:path` form
// count; plain https/http URLs do not, even though they may also use a
// token via injectCredentials.
func isSSHRemote(raw string) bool {
	s := strings.TrimSpace(raw)
	if strings.HasPrefix(s, "ssh://") || strings.HasPrefix(s, "git+ssh://") {
		return true
	}
	// scp-like form: `user@host:path`. url.Parse places the whole thing in
	// Path for this shape, so the URL-based scheme check misses it. Fall
	// back to a regex — `[user@]host:path` with no scheme prefix.
	if strings.Contains(s, "://") {
		return false // explicit non-ssh scheme wins
	}
	if i := strings.Index(s, "@"); i > 0 {
		rest := s[i+1:]
		if j := strings.Index(rest, ":"); j > 0 && !strings.Contains(rest[:j], "/") {
			return true
		}
	}
	return false
}

// hostPlatform maps a git host to its platform kind. Empty string = unknown.
func hostPlatform(host string) string {
	switch host {
	case "github.com":
		return "github"
	case "gitlab.com":
		return "gitlab"
	}
	// Gitea is self-hosted — only detectable via the platform_tokens row's
	// base_url. The caller cross-checks that elsewhere.
	return ""
}

// Remove soft-deletes a project. When deleteDir is true, it also physically
// removes the project directory after a workspace-path safety check. On any
// directory-removal failure the soft-delete is rolled back so the project
// remains in its pre-delete state.
func (s *ProjectService) Remove(id string, deleteDir bool) error {
	p, err := s.getAny(id)
	if err != nil {
		return err
	}

	now := time.Now()
	nowStr := now.UTC().Format(time.RFC3339)
	dirVal := 0
	if deleteDir {
		dirVal = 1
	}

	// 1. Soft-delete.
	if _, err := s.db.Exec(
		`UPDATE projects SET deleted_at = ?, deleted_dir = ?, updated_at = ? WHERE id = ?`,
		nowStr, dirVal, now, id); err != nil {
		return err
	}

	// 2. Optionally remove the directory.
	if deleteDir && p.LocalPath != "" {
		if err := s.validateWorkspacePath(p.LocalPath); err != nil {
			s.rollbackDelete(id)
			return err
		}
		if err := os.RemoveAll(p.LocalPath); err != nil {
			s.rollbackDelete(id)
			return fmt.Errorf("REMOVE_DIR_FAILED: %w", err)
		}
	}
	return nil
}

// rollbackDelete clears the soft-delete flags so a failed directory removal
// leaves the project record untouched.
func (s *ProjectService) rollbackDelete(id string) {
	s.db.Exec(`UPDATE projects SET deleted_at = NULL, deleted_dir = 0 WHERE id = ?`, id)
}

// validateWorkspacePath ensures the target path resolves to a location strictly
// inside $HOME/workspace (not the workspace root itself) so a malformed
// local_path can never trigger a destructive removal outside the workspace.
func (s *ProjectService) validateWorkspacePath(path string) error {
	home, err := os.UserHomeDir()
	if err != nil {
		return fmt.Errorf("PATH_OUT_OF_WORKSPACE: cannot resolve home dir: %w", err)
	}
	root := filepath.Join(home, "workspace")

	abs, err := filepath.Abs(path)
	if err != nil {
		return fmt.Errorf("PATH_OUT_OF_WORKSPACE: cannot resolve path: %w", err)
	}
	real, err := filepath.EvalSymlinks(abs)
	if err != nil {
		real = filepath.Clean(abs) // path may not exist yet; fall back to cleaned form
	}
	rootReal, rootErr := filepath.EvalSymlinks(root)
	if rootErr != nil {
		rootReal = filepath.Clean(root)
	}
	sep := string(filepath.Separator)
	if real == rootReal || !strings.HasPrefix(real, rootReal+sep) {
		return fmt.Errorf("PATH_OUT_OF_WORKSPACE: %s is not inside %s", real, rootReal)
	}
	return nil
}

// repoName extracts the repository name from a git URL (git@host:owner/repo.git,
// https://host/owner/repo.git, or a bare path) so a remote add can clone into
// ~/workspace/<repo>.
func repoName(url string) string {
	s := strings.TrimSpace(url)
	s = strings.TrimSuffix(s, "/")
	s = strings.TrimSuffix(s, ".git")
	if i := strings.LastIndex(s, "/"); i >= 0 {
		s = s[i+1:]
	}
	// Reject the path-traversal sentinels: callers do
	// filepath.Join(home, "workspace", repoName(url)), and filepath.Join CLEANS
	// its result — so "." collapses to <home>/workspace (the workspace ROOT)
	// and ".." collapses to <home>. A caller that then treats the result as a
	// throwaway clone destination would be operating on the user's entire
	// workspace, so return "" and let the caller fail loudly instead.
	if s == "" || s == "." || s == ".." || strings.ContainsAny(s, `/\`) {
		return ""
	}
	return s
}

// cloneRepo clones remote into dest, optionally pinning a branch, with a 5m
// timeout. On failure it removes any half-finished clone.
//
// When tokenSecret is non-empty the URL is rewritten to embed credentials
// (HTTPS) or, for SSH URLs, the token is ignored and authentication relies
// on the user's ssh-agent / key — by design, since SSH doesn't take a token.
//
// To prevent the previous behavior — git prompting on STDIN for the host
// key or for credentials and blocking the whole handler — we always set:
//
//	GIT_TERMINAL_PROMPT=0          — never prompt on stdin; fail fast
//	GIT_SSH_COMMAND=...accept-new  — auto-accept first-time host keys,
//	                                 reject changed keys instead of hanging
//	                                 on stdin
//
// A redundant "yes\n" is piped into stdin as belt-and-suspenders.
func cloneRepo(remote, branch, dest, platform, tokenSecret, gitUserName string) error {
	log.Printf("[gitlab-debug] cloneRepo in: platform=%q token=%s git_user_name=%q dest=%q branch=%q",
		platform, redactToken(tokenSecret), gitUserName, dest, branch)
	cloneURL := injectCredentials(remote, platform, tokenSecret, gitUserName)
	log.Printf("[gitlab-debug] cloneRepo final URL: %s", redactUserinfo(cloneURL))

	// Record whether the destination already existed BEFORE git runs. On
	// failure we only clean up a tree this call created — see the removal
	// guard below.
	_, statErr := os.Stat(dest)
	destExistedBefore := statErr == nil

	args := []string{"clone"}
	if branch != "" && branch != "main" && branch != "master" {
		args = append(args, "--branch", branch)
	}
	args = append(args, cloneURL, dest)

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Minute)
	defer cancel()
	cmd := exec.CommandContext(ctx, "git", args...)

	// Strip the userinfo from the URL before logging. injectCredentials
	// returns a URL with embedded creds; we still want a clean view in
	// stderr / debug logs in case git echoes it.
	cmd.Stdin = strings.NewReader("yes\n")
	cmd.Env = append(os.Environ(),
		"GIT_TERMINAL_PROMPT=0",
		"GIT_SSH_COMMAND=ssh -o StrictHostKeyChecking=accept-new -o BatchMode=yes -o UserKnownHostsFile=/dev/null",
	)
	// Run with separate streams so a long stderr (e.g. "fatal: Authentication
	// failed") reaches us even if stdout is silent. CombinedOutput would
	// buffer both; we still concatenate for the error message.
	var stdout, stderr strings.Builder
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	err := cmd.Run()
	if err != nil {
		// Clean up a half-finished clone — but ONLY when it is provably ours.
		//
		// The previous unconditional `os.RemoveAll(dest)` was a data-loss
		// hazard: dest is either a project's local_path (a live checkout with
		// the user's uncommitted work) or <home>/workspace/<repo>. A single
		// network hiccup during `git clone` — exactly what happened on
		// 2026-10-24, when github.com:443 was unreachable — would then wipe
		// the checkout the clone was supposed to update.
		//
		// Three conditions must all hold before we delete:
		//   1. the destination did not exist before this call, and
		//   2. git left nothing behind but a partial .git/ (plus, on some
		//      failures, an empty worktree), and
		//   3. the path is strictly inside <home>/workspace/<repo> — never the
		//      workspace root or $HOME itself.
		if !destExistedBefore && isHalfClonedTree(dest) && isInsideDefaultWorkspace(dest) {
			os.RemoveAll(dest)
		} else if destExistedBefore {
			log.Printf("[clone] %s: clone failed; keeping pre-existing directory untouched", redactUserinfo(dest))
		}
		out := strings.TrimSpace(stdout.String() + stderr.String())
		// Drop any userinfo from URLs in the error so the token never leaks.
		out = redactUserinfo(out)
		// `git` missing on PATH (e.g. minimal container image) — surface a
		// actionable hint instead of the raw `executable file not found`.
		if isMissingExecutable(err) {
			return fmt.Errorf("git 未安装或不在 PATH 中，无法克隆仓库 %s：请在服务端安装 git（如 Alpine: apk add git）", redactUserinfo(remote))
		}
		// SSH remotes on a minimal image: `git` is there but `ssh` is not,
		// and GIT_SSH_COMMAND=ssh … fails with `ssh: not found`. Detect that
		// pattern and tell the user what to install (Alpine: openssh-client).
		if isSSHRemote(remote) && strings.Contains(out, "ssh:") && (strings.Contains(out, "not found") || strings.Contains(out, "No such file")) {
			return fmt.Errorf("ssh 未安装或不在 PATH 中，无法克隆 SSH 仓库 %s：请在服务端安装 openssh 客户端（如 Alpine: apk add openssh-client），或将远程地址改为 https://", redactUserinfo(remote))
		}
		if out == "" {
			out = err.Error()
		}
		return fmt.Errorf("%s — %w", out, err)
	}
	return nil
}

// isHalfClonedTree reports whether dir holds nothing but the wreckage a failed
// `git clone` leaves behind: a `.git` directory and (optionally) an empty
// working tree. A directory with any real file in it is somebody's checkout,
// not ours to delete.
//
// Returned true only when dir exists, is a directory, and every top-level
// entry is either `.git` or an empty directory.
func isHalfClonedTree(dir string) bool {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return false
	}
	for _, e := range entries {
		if e.Name() == ".git" {
			continue
		}
		if !e.IsDir() {
			return false
		}
		sub, sErr := os.ReadDir(filepath.Join(dir, e.Name()))
		if sErr != nil || len(sub) > 0 {
			return false
		}
	}
	return true
}

// isInsideDefaultWorkspace reports whether dir is strictly inside
// <home>/workspace. Mirrors validateWorkspacePath's rule but is usable before
// the destination exists and never returns an error — callers use it as a
// boolean gate on a destructive operation.
func isInsideDefaultWorkspace(dir string) bool {
	home, err := os.UserHomeDir()
	if err != nil || home == "" {
		return false
	}
	root := filepath.Join(home, "workspace")
	absDir, err := filepath.Abs(dir)
	if err != nil {
		return false
	}
	cleanDir := filepath.Clean(absDir)
	cleanRoot := filepath.Clean(root)
	rel, err := filepath.Rel(cleanRoot, cleanDir)
	if err != nil {
		return false
	}
	return rel != "." && rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator))
}

// isMissingExecutable reports whether err is the Go runtime's "executable
// file not found in $PATH" error. exec.Command returns *exec.Error wrapping
// fs.ErrNotExist with this exact message when LookPath fails. Matching the
// string avoids depending on Go's internal error types.
func isMissingExecutable(err error) bool {
	if err == nil {
		return false
	}
	return strings.Contains(err.Error(), "executable file not found in $PATH")
}

// validateGitLabToken probes the GitLab instance with the supplied token
// before attempting a `git clone`. Two checks run in order:
//
//  1. GET {baseURL}/api/v4/user — confirms the token is recognised at all
//     (catches: wrong / expired / revoked tokens, wrong base URL).
//  2. GET {baseURL}/api/v4/projects/{path} — confirms the token can see the
//     specific project the user wants to clone (catches: missing
//     `read_repository` scope, project access not granted, project
//     doesn't exist on this instance).
//
// Both endpoints are authenticated with the `PRIVATE-TOKEN` header (not
// HTTP basic), so they exercise a different code path from `git clone`'s
// HTTP basic auth. A token that passes these checks but still gets
// "HTTP Basic: Access denied" on `git clone` indicates the GitLab admin
// has disabled basic auth on the git endpoints — the returned error
// message points the user at that, instead of leaving them guessing.
//
// All errors are prefixed with `TOKEN_INVALID:` so the handler can map
// them to a dedicated HTTP status. The token is never echoed back; URLs
// are passed through redactUserinfo, then TrimRight'd, so the resulting hint
// URL never carries the double-slash bug the previous version had.
func validateGitLabToken(baseURL, token, remoteURL string) error {
	if baseURL == "" {
		return fmt.Errorf("TOKEN_INVALID: GitLab base_url 未配置 — 请在「平台 Token」中填写 base_url（如 http://172.20.210.36）")
	}
	cleanedBase := strings.TrimRight(redactUserinfo(baseURL), "/")
	apiBase := cleanedBase + "/api/v4"
	client := &http.Client{Timeout: 10 * time.Second}

	// 1. /user — basic token validity.
	userURL := apiBase + "/user"
	log.Printf("[gitlab-debug] probe start: GET %s (platform=gitlab token_len=%d, remote=%s)",
		userURL, len(token), redactUserinfo(remoteURL))
	req, _ := http.NewRequest(http.MethodGet, userURL, nil)
	req.Header.Set("PRIVATE-TOKEN", token)
	resp, err := client.Do(req)
	if err != nil {
		return fmt.Errorf("TOKEN_INVALID: 无法连接 GitLab %s — %w", cleanedBase, err)
	}
	body, _ := io.ReadAll(resp.Body)
	_ = resp.Body.Close()
	log.Printf("[gitlab-debug] /user response: status=%d body=%s", resp.StatusCode, truncateForLog(body, 500))

	switch {
	case resp.StatusCode == http.StatusUnauthorized, resp.StatusCode == http.StatusForbidden:
		return platformTokenInvalidError("gitlab", resp.StatusCode, body, cleanedBase, token)
	case resp.StatusCode != http.StatusOK:
		return fmt.Errorf("TOKEN_INVALID: GitLab /user 响应异常 (HTTP %d): %s",
			resp.StatusCode, truncateForLog(body, 200))
	}

	// 2. /projects/{path} — project-level access. Skipped if we can't
	//    derive a project path from the remote URL.
	projPath := extractGitLabProjectPath(remoteURL)
	if projPath == "" {
		return nil
	}
	projURL := apiBase + "/projects/" + url.PathEscape(projPath)
	log.Printf("[gitlab-debug] probe start: GET %s", projURL)
	req2, _ := http.NewRequest(http.MethodGet, projURL, nil)
	req2.Header.Set("PRIVATE-TOKEN", token)
	resp2, err := client.Do(req2)
	if err != nil {
		return fmt.Errorf("TOKEN_INVALID: 无法连接 GitLab 验证项目访问 — %w", err)
	}
	projBody, _ := io.ReadAll(resp2.Body)
	_ = resp2.Body.Close()
	log.Printf("[gitlab-debug] /projects response: status=%d body=%s",
		resp2.StatusCode, truncateForLog(projBody, 500))
	switch {
	case resp2.StatusCode == http.StatusNotFound:
		return fmt.Errorf("TOKEN_INVALID: 在 GitLab 上找不到项目 %q — 请确认 token 已加入该项目（至少 Reporter）且 remote_url 拼写正确", projPath)
	case resp2.StatusCode == http.StatusUnauthorized, resp2.StatusCode == http.StatusForbidden:
		return platformTokenInvalidError("gitlab", resp2.StatusCode, projBody, cleanedBase, token)
	case resp2.StatusCode != http.StatusOK:
		return fmt.Errorf("TOKEN_INVALID: GitLab /projects 响应异常 (HTTP %d): %s",
			resp2.StatusCode, truncateForLog(projBody, 200))
	}
	return nil
}

// validateGitHubToken mirrors validateGitLabToken for GitHub / GitHub
// Enterprise. /user validates the token; /repos/{owner}/{repo} validates
// project-level access when a remote URL is supplied.
//
// baseURL is optional — for github.com tokens it's left blank and we fall
// back to https://api.github.com. Only GitHub Enterprise deployments need a
// base_url (their /api/v3 root).
func validateGitHubToken(baseURL, token, remoteURL string) error {
	apiBase := resolveGitHubAPIBase(baseURL, remoteURL)
	if apiBase == "" {
		return fmt.Errorf("TOKEN_INVALID: 无法解析 GitHub API 根 — 请在「平台 Token」中填写 base_url（如 https://github.com 或 GitHub Enterprise 的 https://github.acme.com/api/v3）")
	}
	cleanedBase := strings.TrimRight(redactUserinfo(apiBase), "/")
	client := &http.Client{Timeout: 10 * time.Second}

	userURL := cleanedBase + "/user"
	log.Printf("[gitlab-debug] probe start: GET %s (platform=github token_len=%d, remote=%s)",
		userURL, len(token), redactUserinfo(remoteURL))
	req, _ := http.NewRequest(http.MethodGet, userURL, nil)
	req.Header.Set("Authorization", "token "+token)
	req.Header.Set("Accept", "application/vnd.github+json")
	resp, err := client.Do(req)
	if err != nil {
		return fmt.Errorf("TOKEN_INVALID: 无法连接 GitHub %s — %w", cleanedBase, err)
	}
	body, _ := io.ReadAll(resp.Body)
	_ = resp.Body.Close()
	log.Printf("[gitlab-debug] /user response: status=%d body=%s", resp.StatusCode, truncateForLog(body, 500))

	switch {
	case resp.StatusCode == http.StatusUnauthorized, resp.StatusCode == http.StatusForbidden:
		return platformTokenInvalidError("github", resp.StatusCode, body, cleanedBase, token)
	case resp.StatusCode != http.StatusOK:
		return fmt.Errorf("TOKEN_INVALID: GitHub /user 响应异常 (HTTP %d): %s",
			resp.StatusCode, truncateForLog(body, 200))
	}

	owner, repo := extractGitHubRepoPath(remoteURL)
	if owner == "" || repo == "" {
		return nil
	}
	repoURL := cleanedBase + "/repos/" + owner + "/" + repo
	log.Printf("[gitlab-debug] probe start: GET %s", repoURL)
	req2, _ := http.NewRequest(http.MethodGet, repoURL, nil)
	req2.Header.Set("Authorization", "token "+token)
	req2.Header.Set("Accept", "application/vnd.github+json")
	resp2, err := client.Do(req2)
	if err != nil {
		return fmt.Errorf("TOKEN_INVALID: 无法连接 GitHub 验证项目访问 — %w", err)
	}
	repoBody, _ := io.ReadAll(resp2.Body)
	_ = resp2.Body.Close()
	log.Printf("[gitlab-debug] /repos response: status=%d body=%s",
		resp2.StatusCode, truncateForLog(repoBody, 500))
	switch {
	case resp2.StatusCode == http.StatusNotFound:
		return fmt.Errorf("TOKEN_INVALID: 在 GitHub 上找不到仓库 %s/%s — 请确认 token 已加入该仓库且 remote_url 拼写正确", owner, repo)
	case resp2.StatusCode == http.StatusUnauthorized, resp2.StatusCode == http.StatusForbidden:
		return platformTokenInvalidError("github", resp2.StatusCode, repoBody, cleanedBase, token)
	case resp2.StatusCode != http.StatusOK:
		return fmt.Errorf("TOKEN_INVALID: GitHub /repos 响应异常 (HTTP %d): %s",
			resp2.StatusCode, truncateForLog(repoBody, 200))
	}
	return nil
}

// validateGiteaToken probes the configured Self-hosted Gitea /user and (when a
// remote URL is supplied) /repos/{owner}/{repo}. base_url is REQUIRED — unlike
// github.com, there's no implicit fallback for Gitea.
func validateGiteaToken(baseURL, token, remoteURL string) error {
	if baseURL == "" {
		return fmt.Errorf("TOKEN_INVALID: Gitea 必须填写 base_url — 请在「平台 Token」中填写（如 http://gitea.local:3000）")
	}
	cleanedBase := strings.TrimRight(redactUserinfo(baseURL), "/")
	apiBase := cleanedBase + "/api/v1"
	client := &http.Client{Timeout: 10 * time.Second}

	userURL := apiBase + "/user"
	log.Printf("[gitlab-debug] probe start: GET %s (platform=gitea token_len=%d, remote=%s)",
		userURL, len(token), redactUserinfo(remoteURL))
	req, _ := http.NewRequest(http.MethodGet, userURL, nil)
	req.Header.Set("Authorization", "token "+token)
	resp, err := client.Do(req)
	if err != nil {
		return fmt.Errorf("TOKEN_INVALID: 无法连接 Gitea %s — %w", cleanedBase, err)
	}
	body, _ := io.ReadAll(resp.Body)
	_ = resp.Body.Close()
	log.Printf("[gitlab-debug] /user response: status=%d body=%s", resp.StatusCode, truncateForLog(body, 500))

	switch {
	case resp.StatusCode == http.StatusUnauthorized, resp.StatusCode == http.StatusForbidden:
		return platformTokenInvalidError("gitea", resp.StatusCode, body, cleanedBase, token)
	case resp.StatusCode != http.StatusOK:
		return fmt.Errorf("TOKEN_INVALID: Gitea /user 响应异常 (HTTP %d): %s",
			resp.StatusCode, truncateForLog(body, 200))
	}

	owner, repo := extractGiteaRepoPath(remoteURL)
	if owner == "" || repo == "" {
		return nil
	}
	repoURL := apiBase + "/repos/" + owner + "/" + repo
	log.Printf("[gitlab-debug] probe start: GET %s", repoURL)
	req2, _ := http.NewRequest(http.MethodGet, repoURL, nil)
	req2.Header.Set("Authorization", "token "+token)
	resp2, err := client.Do(req2)
	if err != nil {
		return fmt.Errorf("TOKEN_INVALID: 无法连接 Gitea 验证项目访问 — %w", err)
	}
	repoBody, _ := io.ReadAll(resp2.Body)
	_ = resp2.Body.Close()
	log.Printf("[gitlab-debug] /repos response: status=%d body=%s",
		resp2.StatusCode, truncateForLog(repoBody, 500))
	switch {
	case resp2.StatusCode == http.StatusNotFound:
		return fmt.Errorf("TOKEN_INVALID: 在 Gitea 上找不到仓库 %s/%s — 请确认 token 已加入该仓库且 remote_url 拼写正确", owner, repo)
	case resp2.StatusCode == http.StatusUnauthorized, resp2.StatusCode == http.StatusForbidden:
		return platformTokenInvalidError("gitea", resp2.StatusCode, repoBody, cleanedBase, token)
	case resp2.StatusCode != http.StatusOK:
		return fmt.Errorf("TOKEN_INVALID: Gitea /repos 响应异常 (HTTP %d): %s",
			resp2.StatusCode, truncateForLog(repoBody, 200))
	}
	return nil
}

// validateBitbucketToken probes Bitbucket Cloud / Data Center. Cloud PATs
// starting with "ATATT" use Bearer auth; App Passwords and DC PATs use Basic
// auth with the stored token (which the contract says is "username:password").
//
// Routing rule:
//   - token starts with "ATATT"  → Cloud (api.bitbucket.org/2.0); baseURL optional
//   - token is non-ATATT and baseURL is empty → DC intent but missing config → error
//   - baseURL contains "bitbucket.org" → Cloud
//   - otherwise → DC (baseURL + /rest/api/1.0)
func validateBitbucketToken(baseURL, token, remoteURL string) error {
	cloudPAT := strings.HasPrefix(token, "ATATT")
	if baseURL == "" && !cloudPAT {
		return fmt.Errorf("TOKEN_INVALID: Bitbucket Data Center 必须填写 base_url — 请在「平台 Token」中填写（如 https://bitbucket.acme.com）")
	}
	apiBase, isCloud := resolveBitbucketAPIBase(baseURL)
	if cloudPAT {
		// ATATT tokens always go to Cloud, even if the user typed a DC URL.
		apiBase = "https://api.bitbucket.org/2.0"
		isCloud = true
	}
	cleanedBase := strings.TrimRight(apiBase, "/")
	client := &http.Client{Timeout: 10 * time.Second}

	var userURL string
	if isCloud {
		userURL = cleanedBase + "/user"
	} else {
		userURL = cleanedBase + "/users?current"
	}
	log.Printf("[gitlab-debug] probe start: GET %s (platform=bitbucket token_len=%d, remote=%s)",
		userURL, len(token), redactUserinfo(remoteURL))
	req, _ := http.NewRequest(http.MethodGet, userURL, nil)
	if isCloud && strings.HasPrefix(token, "ATATT") { // Cloud PAT v1.0
		req.Header.Set("Authorization", "Bearer "+token)
	} else {
		req.Header.Set("Authorization", "Basic "+base64.StdEncoding.EncodeToString([]byte(token)))
	}
	resp, err := client.Do(req)
	if err != nil {
		return fmt.Errorf("TOKEN_INVALID: 无法连接 Bitbucket %s — %w", cleanedBase, err)
	}
	body, _ := io.ReadAll(resp.Body)
	_ = resp.Body.Close()
	log.Printf("[gitlab-debug] /user response: status=%d body=%s", resp.StatusCode, truncateForLog(body, 500))

	switch {
	case resp.StatusCode == http.StatusUnauthorized, resp.StatusCode == http.StatusForbidden:
		return platformTokenInvalidError("bitbucket", resp.StatusCode, body, cleanedBase, token)
	case resp.StatusCode != http.StatusOK:
		return fmt.Errorf("TOKEN_INVALID: Bitbucket /user 响应异常 (HTTP %d): %s",
			resp.StatusCode, truncateForLog(body, 200))
	}

	workspace, repo := extractBitbucketRepoPath(remoteURL)
	if workspace == "" || repo == "" {
		return nil
	}
	var repoURL string
	if isCloud {
		repoURL = cleanedBase + "/repositories/" + workspace + "/" + repo
	} else {
		repoURL = cleanedBase + "/projects/" + workspace + "/repos/" + repo
	}
	log.Printf("[gitlab-debug] probe start: GET %s", repoURL)
	req2, _ := http.NewRequest(http.MethodGet, repoURL, nil)
	if isCloud && strings.HasPrefix(token, "ATATT") {
		req2.Header.Set("Authorization", "Bearer "+token)
	} else {
		req2.Header.Set("Authorization", "Basic "+base64.StdEncoding.EncodeToString([]byte(token)))
	}
	resp2, err := client.Do(req2)
	if err != nil {
		return fmt.Errorf("TOKEN_INVALID: 无法连接 Bitbucket 验证项目访问 — %w", err)
	}
	repoBody, _ := io.ReadAll(resp2.Body)
	_ = resp2.Body.Close()
	log.Printf("[gitlab-debug] /repos response: status=%d body=%s",
		resp2.StatusCode, truncateForLog(repoBody, 500))
	switch {
	case resp2.StatusCode == http.StatusNotFound:
		return fmt.Errorf("TOKEN_INVALID: 在 Bitbucket 上找不到仓库 %s/%s — 请确认 token 已加入该仓库且 remote_url 拼写正确", workspace, repo)
	case resp2.StatusCode == http.StatusUnauthorized, resp2.StatusCode == http.StatusForbidden:
		return platformTokenInvalidError("bitbucket", resp2.StatusCode, repoBody, cleanedBase, token)
	case resp2.StatusCode != http.StatusOK:
		return fmt.Errorf("TOKEN_INVALID: Bitbucket /repos 响应异常 (HTTP %d): %s",
			resp2.StatusCode, truncateForLog(repoBody, 200))
	}
	return nil
}

// validatePlatformToken is the entry point used by ProjectService.Add and by
// PlatformTokenService.TestPlatformToken. Unknown platform kinds are silently
// skipped so legacy rows from before Bitbucket support don't break.
//
// When remoteURL is a non-SSH http(s) URL, a cheap HEAD probe runs first so
// network-level unreachable errors surface with a distinct REMOTE_UNREACHABLE
// prefix (the platform-specific probes that follow will also fail, but with
// less actionable diagnostics).
func validatePlatformToken(platform, baseURL, token, remoteURL string) error {
	if remoteURL != "" && !isSSHRemote(remoteURL) {
		if err := probeURLReachable(remoteURL); err != nil {
			return fmt.Errorf("REMOTE_UNREACHABLE: 无法访问 %s — %w", redactUserinfo(remoteURL), err)
		}
	}
	switch platform {
	case "gitlab":
		return validateGitLabToken(baseURL, token, remoteURL)
	case "github":
		return validateGitHubToken(baseURL, token, remoteURL)
	case "gitea":
		return validateGiteaToken(baseURL, token, remoteURL)
	case "bitbucket":
		return validateBitbucketToken(baseURL, token, remoteURL)
	default:
		return nil
	}
}

// extractGitLabProjectPath turns a clone URL into the GitLab project
// path. Examples:
//
//	http://gitlab.example.com/team2/videocutbot.git  → "team2/videocutbot"
//	https://gitlab.example.com/group/sub/proj.git    → "group/sub/proj"
//	git@gitlab.example.com:team2/videocutbot.git     → "team2/videocutbot"
//
// Returns "" when no path can be derived.
func extractGitLabProjectPath(remoteURL string) string {
	s := strings.TrimSpace(remoteURL)
	// Strip scp-like `user@host:` prefix for SSH URLs.
	if i := strings.Index(s, "@"); i > 0 {
		rest := s[i+1:]
		if j := strings.Index(rest, ":"); j > 0 && !strings.Contains(rest[:j], "/") {
			s = rest[j+1:]
		}
	}
	u, err := url.Parse(s)
	if err != nil || u.Path == "" {
		return ""
	}
	p := strings.TrimPrefix(u.Path, "/")
	p = strings.TrimSuffix(p, ".git")
	p = strings.TrimSuffix(p, "/")
	return p
}

// wrapGitError returns a clear error when git is missing on PATH, otherwise
// falls back to the previous "git <op> failed: <out> — <err>" format. Used
// by Add's auto-init path where there is no captured git stderr.
func wrapGitError(op, out string, err error) error {
	if isMissingExecutable(err) {
		return fmt.Errorf("git 未安装或不在 PATH 中，无法执行 %s：请在服务端安装 git（如 Alpine: apk add git）", op)
	}
	return fmt.Errorf("%s failed: %s — %w", op, out, err)
}

// injectCredentials returns a clone URL with the token embedded in the
// userinfo for HTTPS remotes. SSH / git@… remotes are returned unchanged —
// SSH auth is key-based, not token-based. An empty tokenSecret passes the
// URL through verbatim (public repo path).
func injectCredentials(remote, platform, tokenSecret, gitUserName string) string {
	if tokenSecret == "" {
		log.Printf("[gitlab-debug] injectCredentials: empty token, returning raw URL host=%q",
			hostOnlyForLog(remote))
		return remote
	}
	u, err := url.Parse(remote)
	if err != nil {
		// url.Parse returns a nil *url.URL on error, so this branch must NOT
		// touch u — the scp-like `git@host:owner/repo.git` form fails with
		// "first path segment in URL cannot contain colon" and used to panic
		// the whole server here (nil deref at the log.Printf below).
		// Pass-through is still the right answer: SSH remotes are key-based,
		// so there is no token to inject in the first place.
		log.Printf("[gitlab-debug] injectCredentials: unparseable URL ssh=%v url=%s err=%v, pass-through",
			isSSHRemote(remote), redactUserinfo(remote), err)
		return remote
	}
	if u.Scheme != "http" && u.Scheme != "https" {
		// git@…:owner/repo.git, ssh://… or any other non-HTTP URL — leave alone.
		log.Printf("[gitlab-debug] injectCredentials: non-http URL host=%q scheme=%q, pass-through",
			u.Host, u.Scheme)
		return remote
	}
	// Drop any existing userinfo before re-attaching our own; otherwise the
	// rewritten URL would carry both the original and injected credentials.
	u.User = nil
	// Build the userinfo. url.UserPassword(username, password) keeps the
	// structural ":" between user and password un-percent-encoded, so the
	// wire form is `http://<user>:<password>@host/...` — which is what
	// GitLab expects (it reads the colon-separated form for HTTP basic).
	//
	// Platform-specific user/password split:
	//   - github / gitea:  user=<token>, password=""  → "https://<token>@host/..."
	//   - gitlab + username: user=<gitUserName>, password=<token>
	//                       → "http://fengyi:glpat-xxx@host/..." (works on self-hosted
	//                         GitLab that rejects the bare `oauth2:` prefix)
	//   - gitlab without username: user="oauth2", password=<token>
	//                       → "http://oauth2:<token>@host/..." (the GitLab-docs form
	//                         for PAT auth; preserved as a fallback if git_user_name
	//                         is empty in the platform_tokens row)
	user := tokenSecret
	password := ""
	switch platform {
	case "gitlab":
		if gitUserName != "" {
			user = gitUserName
			password = tokenSecret
		} else {
			user = "oauth2"
			password = tokenSecret
		}
	}
	u.User = url.UserPassword(user, password)
	out := u.String()
	log.Printf("[gitlab-debug] injectCredentials out: platform=%q token=%s host=%s",
		platform, redactToken(tokenSecret), redactUserinfo(out))
	return out
}

// hostOnlyForLog extracts just the host portion of a raw URL for logging,
// tolerating malformed input.
func hostOnlyForLog(raw string) string {
	u, err := url.Parse(raw)
	if err != nil {
		return "<unparseable>"
	}
	return u.Host
}

// redactUserinfo strips any https://user:token@host segments from s so an
// error message from git can be logged without leaking the token. It is a
// best-effort pass: it only touches the well-formed URL form. The password
// part is optional so both "user:token@" and the token-as-user shapes
// "token:@" / "token@" (github/gitea) are covered.
var userinfoPattern = regexp.MustCompile(`([a-z][a-z0-9+\-.]*://)[^/\s:@]+(?::[^@\s/]*)?@`)

func redactUserinfo(s string) string {
	return userinfoPattern.ReplaceAllString(s, "$1<redacted>@")
}

// redactToken returns a safe-to-log form of a token secret: first 4 + "***" +
// last 4 chars. Short / empty tokens collapse to a sentinel so we never leak
// the full value into the log stream.
func redactToken(s string) string {
	if s == "" {
		return "<empty>"
	}
	if len(s) <= 8 {
		return "<short>"
	}
	return s[:4] + "***" + s[len(s)-4:]
}

// OriginURL returns the project's git remote_url with the platform token
// embedded in userinfo (HTTPS-only). Used by the Agent-server remote path
// (handler/wizard.go runRemoteCoding) so a remote `git clone` can pull the
// repo without the user configuring any credentials on the remote host.
//
// Returns:
//   - ("", NO_REMOTE) when the project has no remote_url
//   - (url, nil)         for the HTTPS-injected case
//   - (raw, nil)         for SSH remotes or projects without a token (pass-through)
func (s *ProjectService) OriginURL(projectID string) (string, error) {
	p, err := s.Get(projectID)
	if err != nil {
		return "", err
	}
	if p.RemoteURL == "" {
		return "", fmt.Errorf("NO_REMOTE: project %s has no remote_url configured", projectID)
	}
	tok, plat, _, gitUserName, err := s.resolveCloneAuth(p.PlatformType, p.PlatformTokenID, p.RemoteURL)
	if err != nil {
		// TOKEN_NOT_FOUND / PLATFORM_MISMATCH: propagate but caller may choose
		// to fall back to the raw URL for a public repo.
		return "", err
	}
	return injectCredentials(p.RemoteURL, plat, tok, gitUserName), nil
}

// FirstOriginURLForProbe returns the first non-soft-deleted project's
// remote_url (with platform credentials injected) so a per-server check job
// can probe git remote reachability without needing project context itself.
//
// "Check" is server-scoped, not project-scoped, so we pick any project with
// a configured remote_url — the probe is just a connectivity smoke test, not
// a clone. Returns ("", nil) when no project has a remote configured (the
// caller should treat that as "nothing to probe" rather than an error).
//
// Callers MUST redact the returned URL via handler.redactOriginForLog before
// surfacing it in any user-visible log line — the token is embedded in
// userinfo and would otherwise leak.
func (s *ProjectService) FirstOriginURLForProbe() (string, error) {
	var (
		id, remoteURL, platformType, platformTokenID string
	)
	err := s.db.QueryRow(
		`SELECT id, remote_url, platform_type, platform_token_id
		   FROM projects
		  WHERE deleted_at IS NULL AND remote_url != ''
		  ORDER BY updated_at DESC
		  LIMIT 1`,
	).Scan(&id, &remoteURL, &platformType, &platformTokenID)
	if err == sql.ErrNoRows {
		return "", nil
	}
	if err != nil {
		return "", err
	}
	// Reuse the same credential-injection path as OriginURL — a project
	// configured without a token (e.g. public repo) falls through with the
	// raw URL, which is fine for an `ls-remote` probe.
	tok, plat, _, gitUserName, cerr := s.resolveCloneAuth(platformType, platformTokenID, remoteURL)
	if cerr != nil {
		// TOKEN_NOT_FOUND / PLATFORM_MISMATCH → fall back to the raw URL so a
		// public repo still probes cleanly. This mirrors OriginURL's
		// "propagate but caller may fall back" semantics, adapted for the
		// probe use-case where any URL is better than nothing.
		return remoteURL, nil
	}
	return injectCredentials(remoteURL, plat, tok, gitUserName), nil
}

// Restore re-clones a soft-deleted project's directory from its stored
// remote_url/default_branch and clears the soft-delete flags. It errors with
// NO_REMOTE / DIR_EXISTS / RESTORE_FAILED / TOKEN_NOT_FOUND / PLATFORM_MISMATCH
// prefix for the handler to map to HTTP status codes.
//
// Re-cloning reuses the platform token that was stored on the project at
// add-time, so a private repo can be restored without re-entering creds.
func (s *ProjectService) Restore(id string) (*model.Project, error) {
	p, err := s.getAny(id)
	if err != nil {
		return nil, err
	}
	if p.RemoteURL == "" {
		return nil, fmt.Errorf("NO_REMOTE: project has no git remote URL, cannot auto-restore")
	}
	if p.LocalPath == "" {
		return nil, fmt.Errorf("NO_REMOTE: project has no local path to restore into")
	}
	if _, err := os.Stat(p.LocalPath); err == nil {
		return nil, fmt.Errorf("DIR_EXISTS: target directory already exists: %s", p.LocalPath)
	}

	tokenSecret, tokenPlatform, _, tokenGitUserName, err := s.resolveCloneAuth(p.PlatformType, p.PlatformTokenID, p.RemoteURL)
	if err != nil {
		return nil, err
	}

	if err := cloneRepo(p.RemoteURL, p.DefaultBranch, p.LocalPath, tokenPlatform, tokenSecret, tokenGitUserName); err != nil {
		return nil, fmt.Errorf("RESTORE_FAILED: %w", err)
	}

	if _, err := s.db.Exec(
		`UPDATE projects SET deleted_at = NULL, deleted_dir = 0, updated_at = ? WHERE id = ?`,
		time.Now(), id); err != nil {
		return nil, err
	}
	return s.Get(id)
}

// EnsureCloned makes sure the project's working directory exists on disk.
// This is the recovery path for Docker environments where a container
// rebuild / fresh workspace mount leaves a previously-added project's
// directory absent: without it the next git operation fails with "非 git
// 仓库" or "git checkout 失败" — the wizard's reported error.
//
// Behaviour:
//   - Directory present → no-op (also a no-op when the path exists but is
//     not a git repo; we deliberately do NOT wipe a populated tree, since
//     removing user work would be far worse than a failed checkout).
//   - Directory missing + RemoteURL empty → error (no remote to restore).
//   - Directory missing + RemoteURL set  → re-clone into LocalPath using the
//     stored platform token + DefaultBranch.
//
// Re-cloning reuses the platform token that was stored on the project at
// add-time, so a private repo can be restored without re-entering creds.
func (s *ProjectService) EnsureCloned(id string) error {
	p, err := s.Get(id)
	if err != nil {
		return err
	}
	if p.LocalPath == "" {
		return fmt.Errorf("project has no local_path")
	}
	switch _, statErr := os.Stat(p.LocalPath); {
	case statErr == nil:
		return nil
	case !os.IsNotExist(statErr):
		return fmt.Errorf("stat project dir: %w", statErr)
	}
	// Directory is missing — only safe to recreate when the project has a
	// stored remote we can clone from.
	if p.RemoteURL == "" {
		return fmt.Errorf("project directory missing and no remote URL to re-clone: %s", p.LocalPath)
	}
	tokenSecret, tokenPlatform, _, tokenGitUserName, err := s.resolveCloneAuth(p.PlatformType, p.PlatformTokenID, p.RemoteURL)
	if err != nil {
		return err
	}
	branch := p.DefaultBranch
	if branch == "" {
		branch = "main"
	}
	if err := cloneRepo(p.RemoteURL, branch, p.LocalPath, tokenPlatform, tokenSecret, tokenGitUserName); err != nil {
		return fmt.Errorf("re-clone from %s: %w", redactUserinfo(p.RemoteURL), err)
	}
	return nil
}

// bootstrapMissingGitDir repairs a project directory whose .git/ was lost
// (manual rm -rf, half-finished clone, Docker volume reset) by re-creating
// it from the project's stored remote_url. It runs only when:
//
//   - the directory exists on disk
//   - .git/ does NOT exist
//   - the project has a non-empty remote_url
//
// It deliberately does NOT checkout any branch — existing source files stay
// untouched on disk and the wizard's worktree-creation stage is what
// creates the dev branch from origin/<base>. The bootstrap is best-effort:
// failures bubble up as a wrapped error so the caller can surface a clear
// "your project path is not a git repo, run X to fix" message instead of
// letting the wizard silently fall through to in-place coding (which was
// the behaviour that caused req_dcffe98eb4187a03 to lose its entire diff
// on 2026-10-13).
//
// When the project has no token configured the bootstrap still runs
// (public repos) — credentials only matter for the fetch step, and an
// unauthenticated fetch against a private repo fails the same way
// EnsureCloned would fail it, surfacing the auth error to the user.
func (s *ProjectService) bootstrapMissingGitDir(p *model.Project, logf func(string)) error {
	if p.LocalPath == "" {
		return fmt.Errorf("project has no local_path")
	}
	if p.RemoteURL == "" {
		return fmt.Errorf("project %s has no remote_url configured — cannot bootstrap .git/", p.Name)
	}
	// Quick re-check: if some other process re-created .git/ between the
	// caller's stat and our git init, skip silently.
	if _, err := os.Stat(filepath.Join(p.LocalPath, ".git")); err == nil {
		return nil
	}
	// Step 1: git init. Safe to run in a directory with existing source
	// files — git will simply start tracking them without touching the
	// files themselves.
	if _, err := gitRunPlain(p.LocalPath, "init"); err != nil {
		return fmt.Errorf("git init: %w", err)
	}
	if logf != nil {
		logf("🔧 git init 已执行")
	}
	// Step 2: register the project remote as `origin`. Allow the existing
	// remote (if any) to be replaced — bootstrap is a one-time repair.
	if _, err := gitRunPlain(p.LocalPath, "remote", "remove", "origin"); err != nil {
		// `remote remove origin` fails when no remote named origin exists;
		// that's fine, ignore.
	}
	if _, err := gitRunPlain(p.LocalPath, "remote", "add", "origin", p.RemoteURL); err != nil {
		return fmt.Errorf("git remote add origin: %w", err)
	}
	if logf != nil {
		logf("🔧 已注册 remote origin → " + redactUserinfo(p.RemoteURL))
	}
	// Step 3: fetch the project's default branch so the wizard's worktree
	// creation can branch off origin/<base>. Use GIT_TERMINAL_PROMPT=0 to
	// never block on stdin, and inject the project's platform token when
	// one is bound (the same path syncBaseBranchService uses).
	baseBranch := p.DefaultBranch
	if baseBranch == "" {
		baseBranch = "main"
	}
	fctx, cancel := context.WithTimeout(context.Background(), fetchTimeout)
	defer cancel()
	baseEnv := append(os.Environ(), "GIT_TERMINAL_PROMPT=0")
	var credEnv []string
	if p.ID != "" && s.gitCredSvc != nil {
		var credCleanup func()
		credEnv, credCleanup, _ = s.gitCredSvc.BuildEnv(fctx, p.ID)
		if credCleanup != nil {
			defer credCleanup()
		}
		baseEnv = append(baseEnv, credEnv...)
	}
	cmd := exec.CommandContext(fctx, "git", fetchArgs(p.LocalPath, baseBranch, len(credEnv) > 0)...)
	cmd.Env = baseEnv
	var stderr strings.Builder
	cmd.Stderr = &stderr
	if runErr := cmd.Run(); runErr != nil {
		return fmt.Errorf("git fetch origin %s: %s%s: %w", baseBranch, strings.TrimSpace(stderr.String()), fetchAuthHint(stderr.String()), runErr)
	}
	if logf != nil {
		logf("🔧 已 fetch origin/" + baseBranch)
	}
	return nil
}

// ProjectSyncResult reports the outcome of EnsureClonedAndSynced so the
// caller (handler wizard stages) can tailor user-facing phase events
// ("cloned" vs "fetched" vs "skipped") without re-inspecting the project.
//
// All fields are best-effort metadata — the function never returns a fatal
// error for git failures; it stamps sync_status=error and lets the wizard
// continue with the local snapshot.
type ProjectSyncResult struct {
	Cloned       bool   // true when this call performed a `git clone`
	Fetched      bool   // true when this call performed a `git fetch origin <base>`
	Bootstrapped bool   // true when this call re-created a missing .git/ from remote_url
	OldSHA       string // HEAD before fetch (empty when Cloned=true or Skipped=true)
	NewSHA       string // origin/<defaultBranch> SHA after fetch (or HEAD after clone)
	Skipped      bool   // true when the project has no remote_url → sync_status stays idle
	Err          error  // non-nil when the last git step failed (network, auth, timeout)
}

// fetchTimeout caps the inner `git fetch origin <base>` so a stalled network
// or an unreachable remote cannot hang a wizard Job. 30s mirrors
// handler/worktree.go's syncBaseBranch timeout.
const fetchTimeout = 30 * time.Second

// syncBaseBranchService is the service-layer twin of handler/worktree.go's
// syncBaseBranch. It fetches the project's main branch into the local repo
// so any worktree branched afterwards starts from the latest upstream SHA.
//
// Returns the pre-fetch HEAD and the post-fetch origin/<baseBranch> SHA so
// the caller can surface them as user-visible phase lines. logf may be nil.
//
// Best-effort by design: no remote / offline / missing ref / fetch failure
// all surface as a non-nil error wrapped with the trimmed stderr — the caller
// (EnsureClonedAndSynced) decides whether to swallow or propagate.
//
// projectID, when non-empty, is used to look up the project's bound
// platform token and inject a GIT_ASKPASS env on the fetch subprocess so
// HTTPS private repos with a project-bound token actually authenticate.
// An empty projectID (or a nil gitCredSvc) keeps the historical
// GIT_TERMINAL_PROMPT=0-only behaviour — useful for unit tests and for
// any future caller that hasn't yet threaded a projectID through.
func (s *ProjectService) syncBaseBranchService(ctx context.Context, projectID, projectPath, baseBranch string, logf func(string)) (oldSHA, newSHA string, err error) {
	if projectPath == "" || baseBranch == "" {
		return "", "", nil
	}
	// Skip non-git checkouts silently (the wizard falls back to the legacy
	// in-place strategy via resolveWorkDir → EnsureWorktreeLogged).
	if _, gerr := gitRunPlain(projectPath, "rev-parse", "--is-inside-work-tree"); gerr != nil {
		return "", "", nil
	}
	if _, gerr := gitRunPlain(projectPath, "remote", "get-url", "origin"); gerr != nil {
		if logf != nil {
			logf("ℹ️ 项目未配置 origin 远程，跳过主分支同步")
		}
		return "", "", nil
	}
	// Capture the pre-fetch HEAD so callers can diff "what changed".
	if head, herr := gitRunPlain(projectPath, "rev-parse", "HEAD"); herr == nil {
		oldSHA = strings.TrimSpace(head)
	}
	// GIT_TERMINAL_PROMPT=0 disables interactive auth (private repos with
	// missing credentials would otherwise hang forever). When the project is
	// bound to a platform token, layer the askpass env on top so the fetch
	// actually authenticates against HTTPS remotes. credEnv is non-empty only
	// when a token was found — empty projectID / nil service / SSH remote /
	// missing token all fall through to the historical prompt-disabled path.
	fctx, cancel := context.WithTimeout(ctx, fetchTimeout)
	defer cancel()
	baseEnv := append(os.Environ(), "GIT_TERMINAL_PROMPT=0")
	var credEnv []string
	if projectID != "" && s.gitCredSvc != nil {
		var credCleanup func()
		credEnv, credCleanup, _ = s.gitCredSvc.BuildEnv(ctx, projectID)
		if credCleanup != nil {
			defer credCleanup()
		}
		baseEnv = append(baseEnv, credEnv...)
	}
	if logf != nil {
		if len(credEnv) > 0 {
			logf("🔑 使用项目绑定 Token 认证")
		} else {
			logf("ℹ️ 项目未绑定平台 Token，将以匿名方式 fetch")
		}
	}
	cmd := exec.CommandContext(fctx, "git", fetchArgs(projectPath, baseBranch, len(credEnv) > 0)...)
	cmd.Env = baseEnv
	var stderr strings.Builder
	cmd.Stderr = &stderr
	if runErr := cmd.Run(); runErr != nil {
		return oldSHA, "", fmt.Errorf("git fetch origin %s: %s%s: %w", baseBranch, strings.TrimSpace(stderr.String()), fetchAuthHint(stderr.String()), runErr)
	}
	if tip, terr := gitRunPlain(projectPath, "rev-parse", "--verify", "--quiet", "origin/"+baseBranch); terr == nil {
		newSHA = strings.TrimSpace(tip)
	}
	if logf != nil {
		logf("🔄 已同步 origin/" + baseBranch)
		if newSHA != "" {
			if msg, terr := gitRunPlain(projectPath, "log", "-1", "origin/"+baseBranch,
				"--format=%h %s (%an, %ad)", "--date=format:%Y-%m-%d %H:%M"); terr == nil {
				if msg = strings.TrimSpace(msg); msg != "" {
					logf("📌 origin/" + baseBranch + " 最新提交: " + msg)
				}
			}
		}
	}
	return oldSHA, newSHA, nil
}

// fetchArgs builds the `git fetch origin <base>` argv. When a platform token
// was injected via GIT_ASKPASS (withToken), ambient credential helpers are
// disabled so askpass is the only credential source — mirroring the remote
// path (handler/git_credentials_remote.go). Without a token the historical
// behaviour is kept.
func fetchArgs(path, baseBranch string, withToken bool) []string {
	args := []string{}
	if withToken {
		args = append(args, "-c", "credential.helper=")
	}
	return append(args, "-C", path, "fetch", "origin", baseBranch)
}

// fetchAuthHint returns a suffix pointing at the platform token when a fetch
// failure looks like an authentication / authorization problem.
func fetchAuthHint(stderr string) string {
	low := strings.ToLower(stderr)
	if strings.Contains(low, "not found") || strings.Contains(low, "authentication failed") {
		return "（请检查项目绑定的平台 Token 及其对该仓库/组织的访问权限，例如 SSO 授权）"
	}
	return ""
}

// gitRunPlain is a thin wrapper over exec.Command("git", ...) for read-only
// subcommands used by syncBaseBranchService. It deliberately does NOT take a
// timeout — callers wrap with their own context when needed.
func gitRunPlain(dir string, args ...string) (string, error) {
	cmd := exec.Command("git", append([]string{"-C", dir}, args...)...)
	var stdout, stderr strings.Builder
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	if err := cmd.Run(); err != nil {
		return stdout.String(), fmt.Errorf("%s: %w", strings.TrimSpace(stderr.String()), err)
	}
	return strings.TrimSpace(stdout.String()), nil
}

// BuildGitCredentialEnv exposes the project's bound platform token as
// GIT_ASKPASS env pairs, so callers outside the service layer can
// authenticate a `git fetch` against a private HTTPS remote.
//
// The project CLAUDE.md generator uses it to fetch the base branch before
// generating a document from the latest main-branch content.
//
// The returned cleanup func releases the temporary askpass script and is
// never nil. A project without a bound token, with an SSH remote, or without
// a remote at all degrades to ambient credentials: an empty env, no error.
func (s *ProjectService) BuildGitCredentialEnv(ctx context.Context, projectID string) ([]string, func()) {
	noop := func() {}
	if s == nil || s.gitCredSvc == nil || strings.TrimSpace(projectID) == "" {
		return nil, noop
	}
	env, cleanup, err := s.gitCredSvc.BuildEnv(ctx, projectID)
	if err != nil || cleanup == nil {
		// BuildEnv already logged the precise reason; degrade silently to
		// ambient credentials.
		return nil, noop
	}
	return env, cleanup
}

// EnsureClonedAndSynced is the wizard prologue for every architect / coding
// / analyst stage: it makes sure the project's local checkout is either
// cloned from origin (when missing) or freshly fetched from origin/<base>
// (when present), and persists the outcome onto projects.sync_status so the
// UI can show "已同步 / 同步失败 / 待同步".
//
// Behaviour matrix:
//
//	remote missing  + dir missing   →  fatal "no remote to re-clone" (matches EnsureCloned)
//	remote missing  + dir present   →  Skipped=true, sync_status stays idle
//	remote present  + dir missing   →  EnsureCloned → Cloned=true, sync_status=ok
//	remote present  + dir present   →  fetch → Fetched=true, sync_status=ok (or error on failure)
//
// Sync failures (network / auth / timeout) are LOGGED and stamped as
// sync_status=error but DO NOT return a non-nil error: the wizard continues
// with the local snapshot so an offline user can still produce a design
// against the last-known code. ctx is used to bound the inner fetch.
func (s *ProjectService) EnsureClonedAndSynced(ctx context.Context, id string, logf func(string)) (ProjectSyncResult, error) {
	var res ProjectSyncResult
	p, err := s.Get(id)
	if err != nil {
		return res, err
	}
	if p.LocalPath == "" {
		return res, fmt.Errorf("project has no local_path")
	}
	now := time.Now()
	stat, statErr := os.Stat(p.LocalPath)
	switch {
	case statErr == nil && !stat.IsDir():
		return res, fmt.Errorf("project path is not a directory: %s", p.LocalPath)
	case statErr != nil && !os.IsNotExist(statErr):
		return res, fmt.Errorf("stat project dir: %w", statErr)
	}

	// Case 1: project has no remote → nothing to sync against. Leave
	// sync_status untouched so a future edit (setting remote_url) starts
	// from idle, and skip both clone and fetch.
	if p.RemoteURL == "" {
		res.Skipped = true
		if logf != nil {
			logf("ℹ️ 项目未配置 remote_url，跳过仓库同步")
		}
		return res, nil
	}

	// Case 2: directory missing → reuse EnsureCloned's clone path. Treat its
	// failure as sync_status=error (the wizard still proceeds to the legacy
	// "project directory not found" error via resolveWorkDirLogged, so the
	// failure is surfaced higher up).
	if statErr != nil {
		if logf != nil {
			logf("🔄 同步仓库到最新版本…（首次 clone）")
		}
		if cerr := s.EnsureCloned(id); cerr != nil {
			res.Err = cerr
			if logf != nil {
				logf("⚠️ " + cerr.Error())
			}
			_ = s.updateSyncStatus(id, SyncStatusError, "", now)
			return res, nil // not fatal — caller decides
		}
		res.Cloned = true
		if head, herr := gitRunPlain(p.LocalPath, "rev-parse", "HEAD"); herr == nil {
			res.NewSHA = strings.TrimSpace(head)
		}
		if logf != nil {
			logf("✅ 仓库已同步（克隆）")
		}
		_ = s.updateSyncStatus(id, SyncStatusOK, res.NewSHA, now)
		return res, nil
	}

	// Case 3a: directory present but .git/ missing → the project's local
	// repo was lost (rm -rf, half-clone, Docker volume reset) but the
	// source files are still on disk. Bootstrap a fresh .git/ from the
	// stored remote_url so the wizard's worktree-creation stage can run.
	// Without this, EnsureWorktreeLogged below returns ErrNotAGitRepo and
	// the wizard would silently fall through to in-place coding — see
	// req_dcffe98eb4187a03 (2026-10-13) where the bug surfaced as 5
	// "done" sub_tasks followed by a push_pr error.
	if _, gerr := os.Stat(filepath.Join(p.LocalPath, ".git")); gerr != nil && os.IsNotExist(gerr) {
		if logf != nil {
			logf("🔧 检测到项目目录缺少 .git/，尝试从 remote_url 自动恢复…")
		}
		if bootErr := s.bootstrapMissingGitDir(p, logf); bootErr != nil {
			res.Err = bootErr
			if logf != nil {
				logf("⚠️ " + bootErr.Error())
			}
			_ = s.updateSyncStatus(id, SyncStatusError, "", now)
			return res, nil // not fatal — wizard surfaces the actionable error
		}
		res.Bootstrapped = true
		if logf != nil {
			logf("✅ 已为项目恢复 .git/（remote 已配置为 origin）")
		}
	}

	// Case 3: directory present → fetch origin/<base>. Best-effort.
	if logf != nil {
		logf("🔄 同步仓库到最新版本…")
	}
	oldSHA, newSHA, ferr := s.syncBaseBranchService(ctx, p.ID, p.LocalPath, p.DefaultBranch, logf)
	if ferr != nil {
		res.Err = ferr
		if logf != nil {
			logf("⚠️ " + ferr.Error())
		}
		_ = s.updateSyncStatus(id, SyncStatusError, "", now)
		return res, nil // not fatal
	}
	res.Fetched = true
	res.OldSHA = oldSHA
	res.NewSHA = newSHA
	if logf != nil {
		logf("✅ 已同步" + shortSHATag(newSHA))
	}
	_ = s.updateSyncStatus(id, SyncStatusOK, newSHA, now)
	return res, nil
}

// shortSHATag renders a 7-char commit tag for SSE phase lines (" 已同步到 abc1234").
// Empty input → empty string so the caller can chain without branching.
func shortSHATag(sha string) string {
	sha = strings.TrimSpace(sha)
	if sha == "" {
		return ""
	}
	if len(sha) > 7 {
		sha = sha[:7]
	}
	return " 到 " + sha
}

// updateSyncStatus stamps last_synced_at / last_synced_commit / sync_status
// + updated_at on a project row. Errors are swallowed by callers (the wizard
// must continue even when the audit row write fails) — only logged here for
// ops visibility.
func (s *ProjectService) updateSyncStatus(id, status, commit string, when time.Time) error {
	_, err := s.db.Exec(
		`UPDATE projects SET sync_status = ?, last_synced_commit = ?, last_synced_at = ?, updated_at = ? WHERE id = ?`,
		status, commit, when, when, id,
	)
	if err != nil {
		log.Printf("[project-sync] update %s status=%s commit=%s: %v", id, status, commit, err)
	}
	return err
}

// UpdateSyncStatus is the public counterpart of updateSyncStatus. The agent-
// server SSH path runs `git fetch origin <base>` inside originTransport
// (handler/wizard_remote.go) and needs to stamp the local projects.sync_status
// from outside the service package — exposes a thin wrapper that fills in the
// timestamp and delegates to the private method so the only DB-write code
// path stays in one spot. Errors are still swallowed at the private layer so a
// failed audit row write never aborts the wizard.
func (s *ProjectService) UpdateSyncStatus(id, status, commit string) {
	_ = s.updateSyncStatus(id, status, commit, time.Now())
}

// Purge permanently removes a soft-deleted project and its on-disk
// directory. Errors are prefixed with NOT_IN_TRASH / PROJECT_NOT_FOUND /
// REMOVE_DIR_FAILED / PURGE_FAILED so the handler can map them to HTTP
// status codes.
//
// Only projects in the trash (deleted_at IS NOT NULL) can be purged. This
// is a defensive gate: a user who hits Purge on an active row by mistake
// should be redirected through the soft-delete modal first.
//
// Child rows in knowledge / memories / requirements / conversations /
// project_run_configs / weekly_reports / user_projects / refinement_chats
// are removed by ON DELETE CASCADE on the projects FK. token_usage has a
// project_id column but no FK (append-only billing log), so we clean it up
// explicitly to keep the table consistent with the project set.
func (s *ProjectService) Purge(id string) error {
	p, err := s.getAny(id)
	if err != nil {
		return err
	}
	if p.DeletedAt == nil {
		return fmt.Errorf("NOT_IN_TRASH: project %s is not in the trash; soft-delete it first", id)
	}

	// Remove the directory when we still own it on disk. deleted_dir == 0
	// means Remove() left it alone; == 1 means Remove() already wiped it.
	// If the path has been re-created since (e.g. user cloned back
	// manually), validateWorkspacePath guards against a runaway removal.
	if p.LocalPath != "" && p.DeletedDir == 0 {
		if _, err := os.Stat(p.LocalPath); err == nil {
			if err := s.validateWorkspacePath(p.LocalPath); err != nil {
				return err
			}
			if err := os.RemoveAll(p.LocalPath); err != nil {
				return fmt.Errorf("REMOVE_DIR_FAILED: %w", err)
			}
		}
	}

	// Delete every child row explicitly, child-first, inside one transaction.
	// The schema declares ON DELETE CASCADE on the projects FK, but SQLite —
	// the default store — never has PRAGMA foreign_keys enabled, so the
	// cascade silently no-ops there and leaves orphan rows behind. Doing the
	// deletes by hand makes purge behave identically on SQLite / MySQL /
	// PostgreSQL (on MySQL/PG the CASCADE already ran, so these are harmless
	// no-ops). token_usage has no FK at all and always needed manual cleanup.
	tx, err := s.db.Begin()
	if err != nil {
		return fmt.Errorf("PURGE_FAILED: begin: %w", err)
	}
	defer tx.Rollback()

	// Dependency edges between sibling requirements — both endpoints are
	// requirements of THIS project, and the edge table has two FKs onto
	// requirements (dependent + prerequisite), so both directions have to go.
	// Must run before the requirements rows are deleted below.
	if _, err := tx.Exec(
		`DELETE FROM requirement_dependencies WHERE requirement_id IN (SELECT id FROM requirements WHERE project_id = ?) OR depends_on_id IN (SELECT id FROM requirements WHERE project_id = ?)`,
		id, id); err != nil {
		return fmt.Errorf("PURGE_FAILED: requirement_dependencies: %w", err)
	}

	// Grandchildren keyed off the project's requirements — delete before the
	// requirements rows they reference.
	// cross_requirement_phase_items references the project's requirements
	// through requirement_id — a purged project must not leave dangling
	// phase members behind.
	reqScoped := []string{"sub_tasks", "orchestration_batches", "scheduled_tasks", "refinement_chats", "coding_chats", "requirement_qa_turns", "requirement_dirs", "cross_requirement_phase_items"}
	for _, tbl := range reqScoped {
		q := `DELETE FROM ` + tbl + ` WHERE requirement_id IN (SELECT id FROM requirements WHERE project_id = ?)`
		if _, err := tx.Exec(q, id); err != nil {
			return fmt.Errorf("PURGE_FAILED: %s: %w", tbl, err)
		}
	}

	// Direct children keyed off project_id.
	// cross_requirement_projects maps a cross-project requirement to its
	// participating projects — a purged project must leave that mapping
	// behind, otherwise the cross requirement keeps a participant that no
	// longer exists.
	projScoped := []string{"token_usage", "memories", "knowledge", "conversations", "project_run_configs", "weekly_reports", "user_projects", "project_stars", "project_claude_docs", "project_claude_doc_revisions", "requirements", "cross_requirement_projects"}
	for _, tbl := range projScoped {
		if _, err := tx.Exec(`DELETE FROM `+tbl+` WHERE project_id = ?`, id); err != nil {
			return fmt.Errorf("PURGE_FAILED: %s: %w", tbl, err)
		}
	}

	if _, err := tx.Exec(`DELETE FROM projects WHERE id = ?`, id); err != nil {
		return fmt.Errorf("PURGE_FAILED: projects: %w", err)
	}
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("PURGE_FAILED: commit: %w", err)
	}
	return nil
}

func (s *ProjectService) Dashboard() (*model.DashboardData, error) {
	return s.DashboardForUser("", true)
}

// DashboardForUser is the user-scoped dashboard: projects are limited to what
// userID can see (admin = all). Counts are derived from that same set so a
// non-admin never learns about projects they're not assigned to.
func (s *ProjectService) DashboardForUser(userID string, isAdmin bool) (*model.DashboardData, error) {
	projects, err := s.ListForUser(userID, isAdmin)
	if err != nil {
		return nil, err
	}

	visibleIDs := make(map[string]bool, len(projects))
	for _, p := range projects {
		visibleIDs[p.ID] = true
	}

	// Count active requirements across visible projects only.
	var activeReqs int
	if len(visibleIDs) > 0 {
		args := make([]any, 0, len(visibleIDs))
		placeholders := ""
		for id := range visibleIDs {
			if placeholders != "" {
				placeholders += ","
			}
			placeholders += "?"
			args = append(args, id)
		}
		// status values kept as the historical dashboard query (the lifecycle
		// names drift over releases; this is display-only).
		q := `SELECT COUNT(*) FROM requirements WHERE project_id IN (` + placeholders + `) AND status IN ('analysis','ready','in_progress')`
		s.db.QueryRow(q, args...).Scan(&activeReqs)
	}

	// Count pending reviews across visible projects only.
	var pendingReviews int
	if len(visibleIDs) > 0 {
		args := make([]any, 0, len(visibleIDs))
		placeholders := ""
		for id := range visibleIDs {
			if placeholders != "" {
				placeholders += ","
			}
			placeholders += "?"
			args = append(args, id)
		}
		q := `SELECT COUNT(*) FROM knowledge WHERE project_id IN (` + placeholders + `) AND is_reviewed = 0`
		s.db.QueryRow(q, args...).Scan(&pendingReviews)
	}

	// Count weekly commits (placeholder - needs git integration)
	weeklyCommits := 0

	return &model.DashboardData{
		TotalProjects:  len(projects),
		ActiveReqs:     activeReqs,
		PendingReviews: pendingReviews,
		WeeklyCommits:  weeklyCommits,
		Projects:       projects,
		RecentActivity: []model.ActivityItem{},
	}, nil
}

func detectProjectType(path string) string {
	indicators := map[string]string{
		"package.json":     "Node.js",
		"go.mod":           "Go",
		"Cargo.toml":       "Rust",
		"requirements.txt": "Python",
		"pyproject.toml":   "Python",
		"pom.xml":          "Java/Maven",
		"build.gradle":     "Java/Gradle",
	}
	for file, ptype := range indicators {
		if _, err := os.Stat(filepath.Join(path, file)); err == nil {
			return ptype
		}
	}
	return "Unknown"
}

func detectClaudeFiles(path string) string {
	files := []string{}
	for _, f := range []string{"CLAUDE.md", "AGENTS.md", ".cursorrules"} {
		if _, err := os.Stat(filepath.Join(path, f)); err == nil {
			files = append(files, f)
		}
	}
	if len(files) > 0 {
		return `{"root":"` + strings.Join(files, `","`) + `"}`
	}
	return "{}"
}

// UpdatePlatformConfig sets the platform type and token ID for a project.
func (s *ProjectService) UpdatePlatformConfig(id, platformType, tokenID string) error {
	res, err := s.db.Exec(
		`UPDATE projects SET platform_type = ?, platform_token_id = ?, updated_at = ? WHERE id = ?`,
		platformType, tokenID, time.Now(), id)
	if err != nil {
		return err
	}
	n, _ := res.RowsAffected()
	if n == 0 {
		return fmt.Errorf("project not found: %s", id)
	}
	return nil
}

// UpdateBasicInfo updates the user-editable basic fields of a project:
// display name, remote URL, project type, local filesystem path, and the
// project's configured main branch (default_branch). Empty/whitespace-only
// inputs are normalized to "" before write so the caller can rely on the
// same canonical form that's stored at Add time.
//
// name is required (the unique-by-local_path primary identifier is the
// path, so name can repeat — but a blank name is rejected to keep the
// project list readable).
//
// local_path is also required (it's the UNIQUE NOT NULL column); when it
// changes, the new path must point to an existing directory or the update
// is rejected with INVALID_LOCAL_PATH so a typo can't silently orphan the
// project. The new path must also not collide with another active
// project (DUPLICATE_LOCAL_PATH) since projects.local_path has a UNIQUE
// constraint that a hand-edited value must continue to satisfy.
//
// project_type, remote_url, and default_branch are free-form strings and
// accept empty values. An empty default_branch is intentionally allowed:
// the wizard pipeline falls back to "main" when no branch is configured,
// so a user who wants the legacy behaviour just clears the field. Errors
// are prefixed with stable codes the handler maps to HTTP status codes
// (PROJECT_NOT_FOUND / INVALID_NAME / INVALID_LOCAL_PATH /
// DUPLICATE_LOCAL_PATH).
func (s *ProjectService) UpdateBasicInfo(id, name, remoteURL, projectType, localPath, defaultBranch string) error {
	name = strings.TrimSpace(name)
	remoteURL = strings.TrimSpace(remoteURL)
	projectType = strings.TrimSpace(projectType)
	localPath = strings.TrimSpace(localPath)
	defaultBranch = strings.TrimSpace(defaultBranch)

	if name == "" {
		return fmt.Errorf("INVALID_NAME: name is required")
	}
	if localPath == "" {
		return fmt.Errorf("INVALID_LOCAL_PATH: local_path is required")
	}

	// Expand ~ and resolve to an absolute, symlink-cleaned path so the
	// duplicate check (and downstream `cd "$local_path"`) operates on the
	// canonical form the rest of the code expects.
	if strings.HasPrefix(localPath, "~") {
		home, _ := os.UserHomeDir()
		localPath = filepath.Join(home, localPath[1:])
	}
	abs, err := filepath.Abs(localPath)
	if err != nil {
		return fmt.Errorf("INVALID_LOCAL_PATH: cannot resolve path: %w", err)
	}
	if info, statErr := os.Stat(abs); statErr != nil || !info.IsDir() {
		return fmt.Errorf("INVALID_LOCAL_PATH: path does not exist or is not a directory: %s", abs)
	}

	// Load the current row so we can detect a real no-op (avoid
	// touching updated_at on an unchanged edit) and validate uniqueness
	// against the correct scope.
	current, err := s.Get(id)
	if err != nil {
		return err
	}

	if abs != current.LocalPath {
		var dup int
		if err := s.db.QueryRow(
			`SELECT COUNT(*) FROM projects WHERE local_path = ? AND id != ? AND deleted_at IS NULL`,
			abs, id,
		).Scan(&dup); err != nil {
			return fmt.Errorf("DUPLICATE_LOCAL_PATH: %w", err)
		}
		if dup > 0 {
			return fmt.Errorf("DUPLICATE_LOCAL_PATH: another project already uses %s", abs)
		}
	}

	res, err := s.db.Exec(
		`UPDATE projects SET name = ?, remote_url = ?, project_type = ?, local_path = ?, default_branch = ?, updated_at = ?
		 WHERE id = ?`,
		name, remoteURL, projectType, abs, defaultBranch, time.Now(), id)
	if err != nil {
		return err
	}
	n, _ := res.RowsAffected()
	if n == 0 {
		return fmt.Errorf("project not found: %s", id)
	}
	// Cascade: when the project's local_path actually moved (abs != old
	// LocalPath), every requirement's persisted worktree_path now refers to
	// the OLD worktreeRoot, which no longer corresponds to the new
	// local_path. Without this cascade, the next coding/adjust/continue call
	// would either land in a stale directory of the previous host (if still
	// on disk) or fail the WorktreePathMatches drift guard on every entry
	// point. Clearing the columns lets anchorWorktree rebuild a fresh
	// worktree under the new root on the next wizard call.
	//
	// Scope: only requirements of THIS project (project_id = id), and only
	// rows that still carry a non-empty worktree_path/branch_name (avoids
	// a write that hits 0 rows for projects with no prior development).
	// Errors here are logged and swallowed — a partial cascade is better
	// than failing the whole PATCH (the drift guard will catch any leftover
	// rows on the next entry point anyway).
	if abs != current.LocalPath {
		if _, cerr := s.db.Exec(
			`UPDATE requirements SET branch_name = '', worktree_path = '', updated_at = ?
			 WHERE project_id = ? AND (worktree_path != '' OR branch_name != '')`,
			time.Now(), id); cerr != nil {
			log.Printf("[project] %s: cascade-clear requirements worktree failed after local_path move %q → %q: %v",
				id, current.LocalPath, abs, cerr)
		}
	}
	return nil
}

// UpdateDescription saves a manually-edited project description and locks it
// from automatic regeneration (description_manual=1). A manual edit always
// wins over the scanner's auto-regeneration.
func (s *ProjectService) UpdateDescription(id, desc string) error {
	res, err := s.db.Exec(
		`UPDATE projects SET description = ?, description_manual = 1, updated_at = ? WHERE id = ?`,
		desc, time.Now(), id)
	if err != nil {
		return err
	}
	n, _ := res.RowsAffected()
	if n == 0 {
		return fmt.Errorf("project not found: %s", id)
	}
	return nil
}

// SetAutoDescription writes an AI-generated description only when the row is
// not manually locked. Returns true when the row was updated (false = locked
// meanwhile, or the project vanished), so callers can distinguish a race-safe
// skip from a real write.
func (s *ProjectService) SetAutoDescription(id, desc, hash string) (bool, error) {
	res, err := s.db.Exec(
		`UPDATE projects SET description = ?, description_hash = ?, description_manual = 0, updated_at = ?
		 WHERE id = ? AND description_manual = 0`,
		desc, hash, time.Now(), id)
	if err != nil {
		return false, err
	}
	n, _ := res.RowsAffected()
	return n > 0, nil
}

// ForceAutoDescription writes an AI-generated description and clears the manual
// lock unconditionally. Used by the explicit "regenerate" action, where the
// user asks to override their manual edit with a fresh AI summary.
func (s *ProjectService) ForceAutoDescription(id, desc, hash string) error {
	_, err := s.db.Exec(
		`UPDATE projects SET description = ?, description_hash = ?, description_manual = 0, updated_at = ?
		 WHERE id = ?`,
		desc, hash, time.Now(), id)
	return err
}

// DescriptionState returns the stored description, its manual-lock flag, and
// the SHA256 of the CLAUDE.md content the description was generated from.
func (s *ProjectService) DescriptionState(id string) (desc string, manual bool, hash string, err error) {
	err = s.db.QueryRow(
		`SELECT description, description_manual, description_hash FROM projects WHERE id = ?`, id).
		Scan(&desc, &manual, &hash)
	return
}

// UpdateClaudeProjectSlug persists the claude CLI session slug assigned to
// this project. Called by DiscoverAndCacheClaudeProjectSlug on first
// discovery so subsequent reads avoid the on-disk scan.
//
// The slug is whatever directory name Claude CLI created under
// ~/.claude/projects/ when it first ran with this project as CWD (e.g.
// "-Users-f1--novaworkbench-worktrees-novaworkbench-req_xxx"). It is
// project-scoped: a single repo checked out at multiple paths gets one
// canonical slug (the first path Claude was invoked from).
func (s *ProjectService) UpdateClaudeProjectSlug(id, slug string) error {
	if id == "" || slug == "" {
		return nil
	}
	_, err := s.db.Exec(
		`UPDATE projects SET claude_project_slug = ?, updated_at = ? WHERE id = ?`,
		slug, time.Now(), id)
	return err
}

// DiscoverAndCacheClaudeProjectSlug scans <claudeSessionHome>/projects/ for
// a subdirectory whose decoded slug matches localPath. Returns ("", nil)
// when no match is found — that is normal for a brand-new project that has
// never been run through Claude locally yet (the Agent Server path would
// also be in this state until the first start-coding locally).
//
// Fallback semantics: when NO slug on disk matches localPath (e.g. the
// project was never coded locally so the directory never existed), the
// function falls back to EncodeClaudeSlug(localPath). The SFTP upload step
// in runRemoteCoding creates the remote dir under this slug; if the local
// CLI later writes to that slug too, the next upload picks it up
// transparently. We persist the fallback slug via UpdateClaudeProjectSlug
// only when we found a real on-disk match — caching a never-written slug
// would just guarantee a stale row on the next read.
//
// On a match the slug is persisted to projects.claude_project_slug via
// UpdateClaudeProjectSlug. A write error is logged but does not fail the
// read — the caller can still use the returned slug for this request.
func (s *ProjectService) DiscoverAndCacheClaudeProjectSlug(id, localPath string) (string, error) {
	if id == "" || localPath == "" {
		return "", nil
	}
	home, err := os.UserHomeDir()
	if err != nil {
		return "", nil
	}
	claudeHome := os.Getenv("CLAUDE_CONFIG_DIR")
	if claudeHome == "" {
		claudeHome = os.Getenv("NOVA_CLAUDE_HOME")
	}
	if claudeHome == "" {
		claudeHome = filepath.Join(home, ".claude")
	}
	root := filepath.Join(claudeHome, "projects")
	entries, err := os.ReadDir(root)
	if err != nil {
		if os.IsNotExist(err) {
			return util.EncodeClaudeSlug(localPath), nil
		}
		return "", err
	}
	for _, e := range entries {
		if !e.IsDir() {
			continue
		}
		if util.MatchSlugToPath(e.Name(), localPath) {
			if uerr := s.UpdateClaudeProjectSlug(id, e.Name()); uerr != nil {
				log.Printf("[project] cache claude_project_slug %s: %v", id, uerr)
			}
			return e.Name(), nil
		}
	}
	// No on-disk match: return the encoded slug as a best-effort fallback so
	// the SFTP uploader has a directory name to write to. We deliberately do
	// NOT persist this fallback — it might never exist on disk, and caching
	// it would just guarantee a stale row.
	return util.EncodeClaudeSlug(localPath), nil
}

// ListProjectsNeedingDescription returns projects whose description is empty
// and not manually locked — candidates for the backfill endpoint.
func (s *ProjectService) ListProjectsNeedingDescription() ([]ProjectRef, error) {
	rows, err := s.db.Query(
		`SELECT id, local_path FROM projects WHERE description = '' AND description_manual = 0 AND deleted_at IS NULL`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []ProjectRef
	for rows.Next() {
		var r ProjectRef
		if err := rows.Scan(&r.ID, &r.LocalPath); err != nil {
			return nil, err
		}
		out = append(out, r)
	}
	return out, nil
}

// SetCommitLangOverride persists the user's pinned language override for
// commits / push / PR in this project. Pass override="" to clear the pin and
// revert to the auto-detected value (or the default "en" when nothing has
// been detected yet). When the override is non-empty, commit_lang_source is
// flipped to "user"; when cleared, it reverts to "auto" so the UI badge
// matches the resolved effective value. Returns the refreshed project row
// (handlers can echo it directly to the client).
//
// Validated values: "" / "zh" / "en" / "mixed". Anything else returns
// INVALID_OVERRIDE so the handler can map to 400 BAD_REQUEST without
// scraping the message.
func (s *ProjectService) SetCommitLangOverride(id, override string) (*model.Project, error) {
	override = strings.TrimSpace(override)
	if override != "" && override != "zh" && override != "en" && override != "mixed" {
		return nil, fmt.Errorf("INVALID_OVERRIDE: override must be empty, zh, en, or mixed")
	}
	now := time.Now()
	// Effective source tracks where the *currently effective* language value
	// comes from: "user" when override is set, "auto" when the override is
	// cleared and we fall back to whatever the scanner last wrote.
	source := "auto"
	if override != "" {
		source = "user"
	}
	res, err := s.db.Exec(
		`UPDATE projects SET commit_lang_override = ?, commit_lang_source = ?, commit_lang_updated_at = ? WHERE id = ? AND deleted_at IS NULL`,
		override, source, now, id)
	if err != nil {
		return nil, err
	}
	n, _ := res.RowsAffected()
	if n == 0 {
		return nil, fmt.Errorf("project not found: %s", id)
	}
	return s.Get(id)
}

// ClearCommitLangOverride removes any user-pinned language override; the
// effective language falls back to the auto-detected value (or "en" if
// nothing has been detected yet). Thin wrapper around SetCommitLangOverride
// for callers that prefer the explicit semantic.
func (s *ProjectService) ClearCommitLangOverride(id string) (*model.Project, error) {
	return s.SetCommitLangOverride(id, "")
}

// SetCommitPushConfig persists the project's commit-message sourcing
// strategy + the optional shell snippet whose stdout becomes the commit
// message. Validates `mode` against the four recognised values
// (model.IsValidCommitMode) and enforces "mode requires a script" for
// the two script-aware modes (script_only / script_first) — those
// columns are not nullable and the older rows have an empty script,
// so a UI race that flips a project to script_* without a snippet
// surfaces INVALID_MODE rather than silently calling the LLM.
//
// Empty mode is rejected (INVALID_MODE) rather than coerced to the
// persisted default — the handler should treat "" as "user cleared
// the dropdown" and pick the right default itself; coercing here would
// hide UI bugs.
//
// Returns the refreshed project row so the handler can echo it back
// to the client. Idempotent — re-saving the same values is a no-op
// apart from updated_at.
func (s *ProjectService) SetCommitPushConfig(id, mode, script string) (*model.Project, error) {
	mode = strings.TrimSpace(mode)
	script = strings.TrimSpace(script)
	if !model.IsValidCommitMode(mode) {
		return nil, fmt.Errorf("INVALID_MODE: mode must be one of script_only/llm_only/script_first/llm_first")
	}
	if (mode == model.CommitModeScriptOnly || mode == model.CommitModeScriptFirst) && script == "" {
		return nil, fmt.Errorf("INVALID_SCRIPT: script is required when mode=%s", mode)
	}
	if len(script) > 8192 {
		return nil, fmt.Errorf("INVALID_SCRIPT: script too long (max 8192 chars)")
	}
	res, err := s.db.Exec(
		`UPDATE projects SET commit_mode = ?, commit_script = ?, updated_at = ? WHERE id = ? AND deleted_at IS NULL`,
		mode, script, time.Now(), id)
	if err != nil {
		return nil, err
	}
	n, _ := res.RowsAffected()
	if n == 0 {
		return nil, fmt.Errorf("project not found: %s", id)
	}
	return s.Get(id)
}

// SetCommitStyle persists the whole 「提交风格」 card in one shot: the
// language pin, the convention preset, and the free-text supplements.
//
// 三字段一次全量 PUT（而不是三个端点）：这三者在 UI 上是同一张卡片里的
// 一次「保存」，拆成三次往返会出现「语言已存、规范还没存」的中间态，
// 而生成 prompt 的两条路径读的就是这三者的组合。
//
// Validation mirrors SetCommitPushConfig — errors carry an INVALID_*
// prefix so the handler can map them to 400 without scraping prose:
//   - lang      "" / "zh" / "en" / "mixed"
//   - preset    one of model.IsValidCommitStylePreset; the UI's "" (which
//     means "never configured") is normalised to "none" here so
//     the column only ever holds an explicit choice going forward
//   - custom    required when preset = custom (otherwise the column would
//     hold a preset pointing at nothing), capped at
//     model.CommitStyleCustomMaxLen because the text is injected
//     verbatim into every commit/PR prompt
//
// preset = none / conventional keeps whatever supplements the user typed —
// the textarea is rendered unconditionally in the UI, so switching back and
// forth between presets must not destroy them.
//
// Returns the refreshed project row so the handler can echo it back and the
// client can update local state in one shot.
func (s *ProjectService) SetCommitStyle(id, lang, preset, custom string) (*model.Project, error) {
	lang = strings.TrimSpace(lang)
	preset = strings.TrimSpace(preset)
	custom = strings.TrimSpace(custom)
	if preset == "" {
		preset = model.CommitStylePresetNone
	}
	if lang != "" && lang != "zh" && lang != "en" && lang != "mixed" {
		return nil, fmt.Errorf("INVALID_LANG: lang must be empty, zh, en, or mixed")
	}
	if !model.IsValidCommitStylePreset(preset) {
		return nil, fmt.Errorf("INVALID_PRESET: preset must be one of none/conventional/custom")
	}
	if preset == model.CommitStylePresetCustom && custom == "" {
		return nil, fmt.Errorf("INVALID_CUSTOM: custom rules text is required when preset=custom")
	}
	if len([]rune(custom)) > model.CommitStyleCustomMaxLen {
		return nil, fmt.Errorf("INVALID_CUSTOM: custom rules text too long (max %d chars)", model.CommitStyleCustomMaxLen)
	}
	// Effective source tracks where the *currently effective* language value
	// comes from, same convention as SetCommitLangOverride. Clearing the pin
	// falls back to whatever the scanner last wrote.
	source := "auto"
	if lang != "" {
		source = "user"
	}
	res, err := s.db.Exec(
		`UPDATE projects SET commit_lang_override = ?, commit_lang_source = ?, commit_lang_updated_at = ?,
			commit_style_preset = ?, commit_style_custom = ?, updated_at = ?
			WHERE id = ? AND deleted_at IS NULL`,
		lang, source, time.Now(), preset, custom, time.Now(), id)
	if err != nil {
		return nil, err
	}
	n, _ := res.RowsAffected()
	if n == 0 {
		return nil, fmt.Errorf("project not found: %s", id)
	}
	return s.Get(id)
}

// ----- token probe infrastructure ------------------------------------------------

// truncateForLog sanitizes an HTTP response body for log output. Newlines and
// tabs are normalized to spaces; all other control characters (< 32 or == 127)
// are dropped. The result is rune-truncated to n characters (appending "…" on
// overflow) so a single log line never spans screen widths. The function is used
// by validate*Token to record status / body excerpts in the [gitlab-debug]
// channel without spamming them.
func truncateForLog(b []byte, n int) string {
	if len(b) == 0 {
		return ""
	}
	s := string(b)
	s = strings.Map(func(r rune) rune {
		switch r {
		case '\n', '\r', '\t':
			return ' '
		}
		if r < 32 || r == 127 {
			return -1
		}
		return r
	}, s)
	runes := []rune(s)
	if len(runes) > n {
		return string(runes[:n]) + "…"
	}
	return s
}

// platformTokenInvalidError formats a TOKEN_INVALID error that includes the
// platform's /v4/user API response body, the platform-specific token-creation
// URL, and a 3-item list of common root causes (password vs PAT, missing
// user-scope, expired/revoked). cleanedBase MUST already be TrimRight'd +
// redactUserinfo'd to avoid the double-slash bug the previous message had.
//
// The token is inspected for format characteristics (never logged) so we can
// append a "this looks like a password" warning when the token is short
// and missing every prefix we know this platform issues. The previous
// 3-cause list already mentioned the password/PAT distinction, but it
// buries the lede — when we have direct evidence the user pasted a password
// (e.g. a 26-byte string with no ghp_/glpat-/ATATT prefix), we surface it
// up-front so they don't keep re-checking scopes that aren't the problem.
func platformTokenInvalidError(platform string, status int, body []byte, cleanedBase, token string) error {
	excerpt := truncateForLog(body, 200)
	var parsed struct {
		Message string `json:"message"`
		Error   string `json:"error"`
	}
	_ = json.Unmarshal(body, &parsed)
	apiMessage := parsed.Message
	if apiMessage == "" {
		apiMessage = parsed.Error
	}

	var hint, hintURL, scopes string
	switch platform {
	case "gitlab":
		hint = "GitLab 返回消息"
		hintURL = cleanedBase + "/-/user_settings/personal_access_tokens"
		scopes = "请勾选 api 作用域（访问具体仓库还需 read_repository 或 write_repository）"
	case "github":
		hint = "GitHub 返回消息"
		u, _ := url.Parse(cleanedBase)
		if u != nil && strings.Contains(u.Host, "api.github.com") {
			hintURL = "https://github.com/settings/tokens"
		} else if u != nil && u.Host != "" {
			hintURL = u.Scheme + "://" + u.Host + "/settings/tokens"
		} else {
			hintURL = "https://github.com/settings/tokens"
		}
		scopes = "请勾选 read:user 作用域（Fine-grained PAT 需 Metadata: Read 权限）"
	case "gitea":
		hint = "Gitea 返回消息"
		hintURL = cleanedBase + "/user/settings/applications"
		scopes = "请勾选 user 作用域（访问具体仓库还需 repository 作用域）"
	case "bitbucket":
		hint = "Bitbucket 返回消息"
		if strings.Contains(cleanedBase, "bitbucket.org") {
			hintURL = "https://bitbucket.org/account/settings/app-passwords/"
		} else {
			hintURL = cleanedBase + "/plugins/servlet/account#api-keys"
		}
		scopes = "请勾选 account:read 与 repository:read 权限（DC）/ App Password 勾选至少 Read 权限（Cloud）"
	default:
		hintURL, scopes = "", ""
	}

	var bodyStr string
	if apiMessage != "" {
		bodyStr = fmt.Sprintf("%s：%s。", hint, apiMessage)
	} else {
		bodyStr = "token 可能过期、被撤销或权限不足。"
	}
	displayPlatform := strings.ToUpper(platform[:1]) + platform[1:]

	// Format sniff — only the LENGTH and prefix family are inspected; the
	// token value itself is never echoed. When the token looks nothing like
	// any prefix this platform issues AND is shorter than the typical PAT
	// length, prepend a "this is probably your password" warning so the user
	// doesn't go chasing scope toggles that aren't the cause.
	formatWarning := tokenFormatWarning(platform, token)

	formatLine := ""
	if formatWarning != "" {
		formatLine = formatWarning + " "
	}

	return fmt.Errorf(
		"TOKEN_INVALID: %s 拒绝此 token (HTTP %d) — %s"+
			"%s"+
			"最常见原因：(1) 你保存的是平台登录密码而不是 Personal Access Token — git pull 走 HTTP Basic 认证（用户名+密码）能通，但 /user 等 API 需要 Authorization 请求头携带 PAT；"+
			"(2) token 仅勾选了仓库/仓库读权限而缺少用户读取作用域 — 仅 git 操作的 PAT 不能调用 /user 接口；"+
			"(3) token 已被撤销或过期。"+
			"请在 %s 重新生成 PAT，%s。"+
			"响应片段：%s",
		displayPlatform, status, bodyStr, formatLine, hintURL, scopes, excerpt,
	)
}

// tokenFormatWarning returns a short, user-facing warning when the saved
// token doesn't match any known prefix family for the given platform AND
// is shorter than the typical PAT length. Returns "" when the format looks
// plausible — in that case the cause is more likely scope or revocation,
// and the standard 3-cause list already covers it.
//
// Heuristics (intentionally conservative; false negatives are fine):
//   - github:    recognise ghp_/gho_/ghu_/ghs_/ghr_ (classic) and
//     github_pat_ (fine-grained). PATs are ≥40 chars.
//   - gitlab:    recognise glpat- (modern) and the legacy "long hex"
//     prefix family. PATs are ≥20 chars after glpat-.
//   - gitea:     Gitea issues opaque tokens (no fixed prefix). The
//     baseline check is length (≥40 chars is the common case).
//   - bitbucket: ATATT (Cloud PAT) or "user:app_password" (App Password
//     form) — both are recognised.
//
// The length floor is intentionally well below a real PAT's length so we
// only fire on truly suspicious input (e.g. a 26-byte string from a
// password manager) and not on legitimate short-lived tokens.
func tokenFormatWarning(platform, token string) string {
	if token == "" {
		return ""
	}
	switch platform {
	case "github":
		if strings.HasPrefix(token, "ghp_") ||
			strings.HasPrefix(token, "gho_") ||
			strings.HasPrefix(token, "ghu_") ||
			strings.HasPrefix(token, "ghs_") ||
			strings.HasPrefix(token, "ghr_") ||
			strings.HasPrefix(token, "github_pat_") {
			return ""
		}
		if len(token) < 30 {
			return fmt.Sprintf("⚠️ 你粘贴的 token 仅 %d 字符、且不以 ghp_/github_pat_ 等 GitHub PAT 前缀开头 — 极有可能保存的是 GitHub 登录密码（PAT 通常 ≥40 字符）。", len(token))
		}
	case "gitlab":
		if strings.HasPrefix(token, "glpat-") {
			return ""
		}
		if len(token) < 20 {
			return fmt.Sprintf("⚠️ 你粘贴的 token 仅 %d 字符、且不以 glpat- 开头 — 极有可能保存的是 GitLab 登录密码。", len(token))
		}
	case "gitea":
		// Gitea tokens have no public prefix; rely on the length floor only.
		if len(token) < 30 {
			return fmt.Sprintf("⚠️ 你粘贴的 token 仅 %d 字符 — Gitea 应用令牌通常 ≥40 字符，可能保存的是登录密码。", len(token))
		}
	case "bitbucket":
		if strings.HasPrefix(token, "ATATT") {
			return ""
		}
		// App Passwords are stored as "user:password" — both halves are
		// user-defined, so we can't sniff by length alone. Skip the warning.
	}
	return ""
}

// resolveGitHubAPIBase returns the GitHub API root for the given configuration.
//   - baseURL is set → use it verbatim (after TrimRight) — typically points at
//     GitHub Enterprise's /api/v3 root.
//   - baseURL is empty and remoteURL points at github.com → public API.
//   - baseURL is empty and remoteURL points at any other host → assume that
//     host is a GitHub Enterprise instance (URL path /api/v3).
//   - both empty → fall back to the public GitHub API (the common case for
//     "Test Connection" probes and rows created before the base_url field
//     became optional). This is the only platform where the default makes
//     sense; Gitea / GitLab / Bitbucket DC all still require base_url.
func resolveGitHubAPIBase(baseURL, remoteURL string) string {
	if baseURL != "" {
		return strings.TrimRight(baseURL, "/")
	}
	host, _ := urlHost(remoteURL)
	if host == "" {
		return "https://api.github.com"
	}
	if host == "github.com" {
		return "https://api.github.com"
	}
	return "https://" + host + "/api/v3"
}

// resolveBitbucketAPIBase maps a user-supplied base_url to the Bitbucket API
// root. Empty baseURL or any URL containing "bitbucket.org" → Cloud
// (https://api.bitbucket.org/2.0, isCloud=true). Otherwise treat it as
// Bitbucket Data Center and append /rest/api/1.0, isCloud=false.
func resolveBitbucketAPIBase(baseURL string) (apiBase string, isCloud bool) {
	if baseURL == "" || strings.Contains(baseURL, "bitbucket.org") {
		return "https://api.bitbucket.org/2.0", true
	}
	return strings.TrimRight(redactUserinfo(baseURL), "/") + "/rest/api/1.0", false
}

// extractGitHubRepoPath reuses extractGitLabProjectPath's URL-stripping logic
// since both projects and repositories live at <host>/<owner>/<repo>. Returns
// ("", "") when the URL is unparseable or doesn't contain at least 2 segments.
func extractGitHubRepoPath(remoteURL string) (owner, repo string) {
	p := extractGitLabProjectPath(remoteURL)
	parts := strings.Split(p, "/")
	if len(parts) >= 2 {
		return parts[0], strings.TrimSuffix(parts[1], ".git")
	}
	return "", ""
}

// extractGiteaRepoPath is identical to extractGitHubRepoPath — Gitea uses the
// same <owner>/<repo> URL shape as GitHub.
func extractGiteaRepoPath(remoteURL string) (owner, repo string) {
	return extractGitHubRepoPath(remoteURL)
}

// extractBitbucketRepoPath handles Bitbucket's workspace/repo shape. Some
// URLs (DC) nest the repo under additional path segments, so the repo name is
// always the last segment rather than parts[1].
func extractBitbucketRepoPath(remoteURL string) (workspace, repo string) {
	p := extractGitLabProjectPath(remoteURL)
	parts := strings.Split(p, "/")
	if len(parts) >= 2 {
		return parts[0], strings.TrimSuffix(parts[len(parts)-1], ".git")
	}
	return "", ""
}

// probeURLReachable performs a cheap HEAD probe to surface network-level
// unreachable errors before we burn a full /user round-trip. SSH-style remotes
// are skipped (no HEAD probe makes sense).
func probeURLReachable(remoteURL string) error {
	u, err := url.Parse(remoteURL)
	if err != nil {
		return err
	}
	if u.Scheme != "http" && u.Scheme != "https" {
		return nil // SSH form — no probe
	}
	host := u.Host
	if host == "" {
		return nil
	}
	client := &http.Client{Timeout: 5 * time.Second}
	req, _ := http.NewRequest(http.MethodHead, u.Scheme+"://"+host+"/", nil)
	resp, err := client.Do(req)
	if err != nil {
		return err
	}
	_ = resp.Body.Close()
	return nil
}
