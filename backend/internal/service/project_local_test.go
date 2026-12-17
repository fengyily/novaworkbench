package service

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

// isolateHome points $HOME at a throwaway directory for the duration of a
// test. normalizeProjectPath resolves the home directory (and the workspace
// root below it) from $HOME, so without this the tests would read — and
// potentially reject — the developer's real home directory.
func isolateHome(t *testing.T) string {
	t.Helper()
	home := t.TempDir()
	t.Setenv("HOME", home)
	// macOS resolves the user home through the password database too; keep
	// the two consistent so os.UserHomeDir never disagrees with $HOME.
	return home
}

func TestNormalizeProjectPath_ExpandsTilde(t *testing.T) {
	home := isolateHome(t)
	got, err := normalizeProjectPath("~/code/foo")
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	want := filepath.Join(home, "code", "foo")
	if got != want {
		t.Errorf("got %q, want %q", got, want)
	}
}

func TestNormalizeProjectPath_RelativePathBecomesAbsolute(t *testing.T) {
	isolateHome(t)
	got, err := normalizeProjectPath("some/relative/dir")
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if !filepath.IsAbs(got) {
		t.Errorf("expected an absolute path, got %q", got)
	}
	if !strings.HasSuffix(got, filepath.Join("some", "relative", "dir")) {
		t.Errorf("unexpected path %q", got)
	}
}

func TestNormalizeProjectPath_RejectsEmptyAndNUL(t *testing.T) {
	isolateHome(t)
	if _, err := normalizeProjectPath("   "); err == nil {
		t.Error("expected an error for a blank path")
	}
	if _, err := normalizeProjectPath("foo\x00bar"); err == nil {
		t.Error("expected an error for a NUL byte")
	}
}

func TestNormalizeProjectPath_RejectsForbiddenRoots(t *testing.T) {
	home := isolateHome(t)
	workspace := filepath.Join(home, "workspace")
	if err := os.MkdirAll(workspace, 0o755); err != nil {
		t.Fatal(err)
	}

	cases := []struct {
		name string
		path string
	}{
		{"filesystem root", string(filepath.Separator)},
		{"home dir", home},
		{"workspace root", workspace},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if _, err := normalizeProjectPath(tc.path); err == nil {
				t.Errorf("expected %s to be rejected", tc.path)
			} else if !strings.HasPrefix(err.Error(), "PATH_FORBIDDEN") {
				t.Errorf("expected PATH_FORBIDDEN, got %v", err)
			}
		})
	}
}

func TestNormalizeProjectPath_ResolvesSymlinks(t *testing.T) {
	home := isolateHome(t)
	real := filepath.Join(home, "real")
	if err := os.MkdirAll(real, 0o755); err != nil {
		t.Fatal(err)
	}
	link := filepath.Join(home, "link")
	if err := os.Symlink(real, link); err != nil {
		t.Skipf("symlinks unavailable: %v", err)
	}
	got, err := normalizeProjectPath(link)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	// The temp dir itself may sit behind a symlink (macOS /tmp → /private/tmp),
	// so compare against the resolved form of the expected path.
	want, err := filepath.EvalSymlinks(real)
	if err != nil {
		t.Fatal(err)
	}
	if got != want {
		t.Errorf("expected the resolved path %q, got %q", want, got)
	}
}

func TestNormalizeProjectPath_AllowsWorkspaceChild(t *testing.T) {
	home := isolateHome(t)
	child := filepath.Join(home, "workspace", "repo")
	if err := os.MkdirAll(child, 0o755); err != nil {
		t.Fatal(err)
	}
	got, err := normalizeProjectPath(child)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	want, err := filepath.EvalSymlinks(child)
	if err != nil {
		t.Fatal(err)
	}
	if got != want {
		t.Errorf("got %q, want %q", got, want)
	}
}

// gitInitRepo creates a throwaway git repository with one commit-free init.
func gitInitRepo(t *testing.T, dir string) {
	t.Helper()
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	run := func(args ...string) {
		t.Helper()
		cmd := exec.Command("git", args...)
		cmd.Dir = dir
		cmd.Env = append(os.Environ(),
			"GIT_AUTHOR_NAME=test", "GIT_AUTHOR_EMAIL=test@example.com",
			"GIT_COMMITTER_NAME=test", "GIT_COMMITTER_EMAIL=test@example.com",
		)
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("git %v: %v (%s)", args, err, out)
		}
	}
	run("init")
}

func TestDetectLocalRepoFacts_StripsCredentialsFromOrigin(t *testing.T) {
	home := isolateHome(t)
	repo := filepath.Join(home, "repo")
	gitInitRepo(t, repo)

	cmd := exec.Command("git", "remote", "add", "origin", "https://user:tok@github.com/owner/repo.git")
	cmd.Dir = repo
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("git remote add: %v (%s)", err, out)
	}

	origin, branch := detectLocalRepoFacts(repo)
	if strings.Contains(origin, "tok") || strings.Contains(origin, "user") {
		t.Errorf("origin leaked credentials: %q", origin)
	}
	if origin != "https://<redacted>@github.com/owner/repo.git" {
		t.Errorf("unexpected origin %q", origin)
	}
	_ = branch
}

func TestDetectLocalRepoFacts_NoOriginReturnsEmpty(t *testing.T) {
	home := isolateHome(t)
	repo := filepath.Join(home, "repo")
	gitInitRepo(t, repo)
	origin, _ := detectLocalRepoFacts(repo)
	if origin != "" {
		t.Errorf("expected an empty origin, got %q", origin)
	}
}

func TestDetectLocalRepoFacts_FallsBackToCurrentBranch(t *testing.T) {
	home := isolateHome(t)
	repo := filepath.Join(home, "repo")
	gitInitRepo(t, repo)
	cmd := exec.Command("git", "checkout", "-b", "develop")
	cmd.Dir = repo
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("git checkout: %v (%s)", err, out)
	}
	_, branch := detectLocalRepoFacts(repo)
	if branch != "develop" {
		t.Errorf("expected the branch %q, got %q", "develop", branch)
	}
}

func TestDetectLocalRepoFacts_OriginHEADWins(t *testing.T) {
	home := isolateHome(t)
	repo := filepath.Join(home, "repo")
	gitInitRepo(t, repo)
	run := func(args ...string) {
		t.Helper()
		cmd := exec.Command("git", args...)
		cmd.Dir = repo
		cmd.Env = append(os.Environ(),
			"GIT_AUTHOR_NAME=test", "GIT_AUTHOR_EMAIL=test@example.com",
			"GIT_COMMITTER_NAME=test", "GIT_COMMITTER_EMAIL=test@example.com",
		)
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("git %v: %v (%s)", args, err, out)
		}
	}
	run("remote", "add", "origin", "https://github.com/owner/repo.git")
	run("commit", "--allow-empty", "-m", "init")
	run("update-ref", "refs/remotes/origin/main", "HEAD")
	run("symbolic-ref", "refs/remotes/origin/HEAD", "refs/remotes/origin/main")
	run("checkout", "-b", "feature")

	_, branch := detectLocalRepoFacts(repo)
	if branch != "main" {
		t.Errorf("expected origin/HEAD to win with %q, got %q", "main", branch)
	}
}

func TestIsGitRepo_AcceptsFileAndDirectory(t *testing.T) {
	home := isolateHome(t)
	dirRepo := filepath.Join(home, "dirrepo")
	gitInitRepo(t, dirRepo)
	if !isGitRepo(dirRepo) {
		t.Error("expected a directory-based repo to be detected")
	}

	fileRepo := filepath.Join(home, "filerepo")
	if err := os.MkdirAll(fileRepo, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(fileRepo, ".git"), []byte("gitdir: /elsewhere\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if !isGitRepo(fileRepo) {
		t.Error("expected a .git file (linked worktree) to be detected")
	}

	plain := filepath.Join(home, "plain")
	if err := os.MkdirAll(plain, 0o755); err != nil {
		t.Fatal(err)
	}
	if isGitRepo(plain) {
		t.Error("expected a plain directory not to be detected")
	}
}

func TestIsEmptyDir(t *testing.T) {
	home := isolateHome(t)
	empty := filepath.Join(home, "empty")
	if err := os.MkdirAll(empty, 0o755); err != nil {
		t.Fatal(err)
	}
	if !isEmptyDir(empty) {
		t.Error("expected an empty directory to report empty")
	}
	if err := os.WriteFile(filepath.Join(empty, "f.txt"), []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}
	if isEmptyDir(empty) {
		t.Error("expected a non-empty directory not to report empty")
	}
	if isEmptyDir(filepath.Join(home, "missing")) {
		t.Error("expected a missing directory not to report empty")
	}
}

func TestListGitChildren(t *testing.T) {
	home := isolateHome(t)
	parent := filepath.Join(home, "parent")
	if err := os.MkdirAll(parent, 0o755); err != nil {
		t.Fatal(err)
	}
	gitInitRepo(t, filepath.Join(parent, "repo-a"))
	gitInitRepo(t, filepath.Join(parent, "repo-b"))
	if err := os.MkdirAll(filepath.Join(parent, "plain"), 0o755); err != nil {
		t.Fatal(err)
	}

	children := listGitChildren(parent)
	if len(children) != 2 {
		t.Fatalf("expected 2 git children, got %d (%v)", len(children), children)
	}
	names := map[string]bool{}
	for _, c := range children {
		names[c.Name] = true
	}
	if !names["repo-a"] || !names["repo-b"] {
		t.Errorf("unexpected children: %v", names)
	}
}
