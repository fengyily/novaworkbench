package service

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"github.com/novaworkbench/backend/internal/model"
)

// maxGitChildren caps how many child repositories a probe reports, so a
// directory with thousands of entries can't blow up the response.
const maxGitChildren = 200

// normalizeProjectPath turns a user-supplied path into the canonical
// absolute form used to store projects.local_path:
//
//	~ expansion -> filepath.Abs -> filepath.Clean -> EvalSymlinks
//
// Resolving symlinks keeps the stored path consistent with the filesystem
// allow-list (handler/fs.go resolves the same way), so the same directory is
// never registered twice under two spellings.
//
// Unlike validateWorkspacePath, the result is NOT required to live inside
// ~/workspace — registering an existing checkout anywhere on the machine is
// the whole point of the local mode. The few paths that must never become a
// project are rejected outright:
//
//	/                 the filesystem root
//	$HOME             the user's home directory
//	$HOME/workspace   the workspace root (its children are fine)
func normalizeProjectPath(raw string) (string, error) {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return "", fmt.Errorf("PATH_INVALID: path is required")
	}
	if strings.ContainsRune(raw, 0) {
		return "", fmt.Errorf("PATH_INVALID: path contains a NUL byte")
	}

	home, _ := os.UserHomeDir()

	// Expand a leading "~" or "~/..." into the home directory.
	if raw == "~" {
		raw = home
	} else if strings.HasPrefix(raw, "~/") {
		if home == "" {
			return "", fmt.Errorf("PATH_INVALID: cannot resolve home directory")
		}
		raw = filepath.Join(home, raw[2:])
	}

	abs, err := filepath.Abs(raw)
	if err != nil {
		return "", fmt.Errorf("PATH_INVALID: cannot resolve %s: %w", raw, err)
	}
	abs = filepath.Clean(abs)

	// Resolve symlinks when the path exists so the stored value is the real
	// location. A non-existent path (a clone target) keeps its clean form.
	if resolved, err := filepath.EvalSymlinks(abs); err == nil {
		abs = filepath.Clean(resolved)
	}

	if err := rejectForbiddenProjectPath(abs, home); err != nil {
		return "", err
	}
	return abs, nil
}

// rejectForbiddenProjectPath refuses the directories that must never be
// registered as a project: the filesystem root, $HOME itself and the
// workspace root. Registering any of them would make the agent run inside
// the user's whole home directory and would widen the filesystem allow-list
// far beyond a single checkout.
func rejectForbiddenProjectPath(abs, home string) error {
	if abs == string(filepath.Separator) {
		return fmt.Errorf("PATH_FORBIDDEN: %s cannot be used as a project directory", abs)
	}
	if home == "" {
		return nil
	}
	homeAbs, err := filepath.Abs(home)
	if err != nil {
		return nil
	}
	homeAbs = filepath.Clean(homeAbs)
	if resolved, err := filepath.EvalSymlinks(homeAbs); err == nil {
		homeAbs = filepath.Clean(resolved)
	}
	if abs == homeAbs {
		return fmt.Errorf("PATH_FORBIDDEN: %s is the home directory and cannot be used as a project directory", abs)
	}
	workspace := filepath.Join(homeAbs, "workspace")
	if resolved, err := filepath.EvalSymlinks(workspace); err == nil {
		workspace = filepath.Clean(resolved)
	}
	if abs == workspace {
		return fmt.Errorf("PATH_FORBIDDEN: %s is the workspace root and cannot be used as a project directory", abs)
	}
	return nil
}

// isGitRepo reports whether dir holds a git repository. The `.git` entry may
// be a directory (regular clone) or a file (linked worktree / submodule), so
// both are accepted.
func isGitRepo(dir string) bool {
	_, err := os.Stat(filepath.Join(dir, ".git"))
	return err == nil
}

// isEmptyDir reports whether dir is an existing directory with no entries.
// A non-existent path is not empty for our purposes (the caller treats it as
// "not yet created").
func isEmptyDir(dir string) bool {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return false
	}
	return len(entries) == 0
}

// detectLocalRepoFacts inspects a git repository without modifying it and
// returns its origin remote (credentials stripped) plus its base branch.
//
// The base branch is resolved in this order:
//
//  1. refs/remotes/origin/HEAD — the branch the remote's default points at
//  2. the currently checked-out branch (HEAD)
//  3. "" — unknown; the caller falls back to the DB default ("main")
func detectLocalRepoFacts(path string) (originURL string, defaultBranch string) {
	if out, err := gitRunPlain(path, "remote", "get-url", "origin"); err == nil {
		originURL = redactUserinfo(strings.TrimSpace(out))
	}

	if out, err := gitRunPlain(path, "symbolic-ref", "--short", "refs/remotes/origin/HEAD"); err == nil {
		branch := strings.TrimSpace(out)
		branch = strings.TrimPrefix(branch, "origin/")
		if branch != "" && branch != "HEAD" {
			defaultBranch = branch
			return originURL, defaultBranch
		}
	}
	if out, err := gitRunPlain(path, "symbolic-ref", "--short", "HEAD"); err == nil {
		branch := strings.TrimSpace(out)
		if branch != "" && branch != "HEAD" {
			defaultBranch = branch
		}
	}
	return originURL, defaultBranch
}

// ProbeLocalPath inspects a path the user typed on the add-project page.
//
// It is strictly read-only: no clone, no `git init`, no writes. The result
// tells the frontend whether the path is a git repository, which remote it
// points at, which branch the remote HEAD tracks, and whether the path was
// already registered as a project.
//
// For a plain (non-git) directory it also lists the git repositories found
// directly under it, so the user can pick one with a click instead of
// typing the full path.
func (s *ProjectService) ProbeLocalPath(raw string) (*model.LocalPathProbe, error) {
	path, err := normalizeProjectPath(raw)
	if err != nil {
		return nil, err
	}

	probe := &model.LocalPathProbe{
		Path:        path,
		Name:        filepath.Base(path),
		GitChildren: []model.LocalGitChild{},
	}

	info, statErr := os.Stat(path)
	if statErr != nil {
		if os.IsNotExist(statErr) {
			// A missing path is not an error here — the user may still be
			// typing it. The frontend renders "not found".
			return probe, nil
		}
		return nil, fmt.Errorf("PATH_INVALID: cannot stat %s: %w", path, statErr)
	}
	probe.Exists = true
	if !info.IsDir() {
		return probe, nil
	}
	probe.IsDir = true

	if !isGitRepo(path) {
		probe.GitChildren = listGitChildren(path)
		return probe, nil
	}
	probe.IsGit = true

	originURL, branch := detectLocalRepoFacts(path)
	probe.OriginURL = originURL
	probe.DefaultBranch = branch

	var exists int
	s.db.QueryRow("SELECT COUNT(*) FROM projects WHERE local_path = ? AND deleted_at IS NULL", path).Scan(&exists)
	probe.AlreadyAdded = exists > 0

	return probe, nil
}

// listGitChildren returns the git repositories directly under dir. Only
// immediate children are inspected (no recursion) and the result is capped
// at maxGitChildren entries.
func listGitChildren(dir string) []model.LocalGitChild {
	children := []model.LocalGitChild{}
	entries, err := os.ReadDir(dir)
	if err != nil {
		return children
	}
	for _, e := range entries {
		if len(children) >= maxGitChildren {
			break
		}
		if !e.IsDir() {
			continue
		}
		child := filepath.Join(dir, e.Name())
		if !isGitRepo(child) {
			continue
		}
		children = append(children, model.LocalGitChild{Path: child, Name: e.Name()})
	}
	return children
}
