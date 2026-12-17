package service

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/novaworkbench/backend/internal/model"
)

// newProjectSvcForAdd builds a service over a throwaway DB.
func newProjectSvcForAdd(t *testing.T) *ProjectService {
	t.Helper()
	d := newServiceTestDB(t)
	return NewProjectService(d, nil, nil)
}

// seedLocalRepo creates a git repository with an origin remote and one
// commit on the given branch.
func seedLocalRepo(t *testing.T, dir, remote, branch string) {
	t.Helper()
	gitInitRepo(t, dir)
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
	if remote != "" {
		run("remote", "add", "origin", remote)
	}
	if branch != "" && branch != "master" && branch != "main" {
		run("checkout", "-b", branch)
	}
	run("commit", "--allow-empty", "-m", "init")
}

func TestAdd_LocalMode_StoresOriginAndBranch(t *testing.T) {
	home := isolateHome(t)
	svc := newProjectSvcForAdd(t)

	repo := filepath.Join(home, "code", "myrepo")
	seedLocalRepo(t, repo, "https://github.com/owner/myrepo.git", "develop")

	p, err := svc.Add(model.AddProjectRequest{LocalPath: repo})
	if err != nil {
		t.Fatalf("Add: %v", err)
	}
	if p.RemoteURL != "https://github.com/owner/myrepo.git" {
		t.Errorf("unexpected remote_url %q", p.RemoteURL)
	}
	if p.DefaultBranch != "develop" {
		t.Errorf("unexpected default_branch %q", p.DefaultBranch)
	}
	if p.Name != "myrepo" {
		t.Errorf("unexpected name %q", p.Name)
	}
}

func TestAdd_LocalMode_StripsCredentialsFromOrigin(t *testing.T) {
	home := isolateHome(t)
	svc := newProjectSvcForAdd(t)

	repo := filepath.Join(home, "code", "secret")
	seedLocalRepo(t, repo, "https://oauth2:supersecret@github.com/owner/secret.git", "")

	p, err := svc.Add(model.AddProjectRequest{LocalPath: repo})
	if err != nil {
		t.Fatalf("Add: %v", err)
	}
	if strings.Contains(p.RemoteURL, "supersecret") {
		t.Errorf("the token leaked into remote_url: %q", p.RemoteURL)
	}
}

func TestAdd_LocalMode_RejectsNonGitDirectory(t *testing.T) {
	home := isolateHome(t)
	svc := newProjectSvcForAdd(t)

	plain := filepath.Join(home, "code", "plain")
	if err := os.MkdirAll(plain, 0o755); err != nil {
		t.Fatal(err)
	}
	_, err := svc.Add(model.AddProjectRequest{LocalPath: plain})
	if err == nil || !strings.HasPrefix(err.Error(), "NOT_A_GIT_REPO") {
		t.Fatalf("expected NOT_A_GIT_REPO, got %v", err)
	}
}

func TestAdd_LocalMode_RejectsMissingPath(t *testing.T) {
	home := isolateHome(t)
	svc := newProjectSvcForAdd(t)

	_, err := svc.Add(model.AddProjectRequest{LocalPath: filepath.Join(home, "nope")})
	if err == nil || !strings.HasPrefix(err.Error(), "PATH_NOT_FOUND") {
		t.Fatalf("expected PATH_NOT_FOUND, got %v", err)
	}
}

func TestAdd_LocalMode_RejectsHomeDirectory(t *testing.T) {
	home := isolateHome(t)
	svc := newProjectSvcForAdd(t)

	_, err := svc.Add(model.AddProjectRequest{LocalPath: home})
	if err == nil || !strings.HasPrefix(err.Error(), "PATH_FORBIDDEN") {
		t.Fatalf("expected PATH_FORBIDDEN, got %v", err)
	}
}

func TestAdd_LocalMode_BranchOverrideWins(t *testing.T) {
	home := isolateHome(t)
	svc := newProjectSvcForAdd(t)

	repo := filepath.Join(home, "code", "branchy")
	seedLocalRepo(t, repo, "https://github.com/owner/branchy.git", "develop")

	p, err := svc.Add(model.AddProjectRequest{LocalPath: repo, Branch: "release"})
	if err != nil {
		t.Fatalf("Add: %v", err)
	}
	if p.DefaultBranch != "release" {
		t.Errorf("expected the overridden branch %q, got %q", "release", p.DefaultBranch)
	}
}

func TestAdd_LocalMode_RemoteMismatchIsRejected(t *testing.T) {
	home := isolateHome(t)
	svc := newProjectSvcForAdd(t)

	repo := filepath.Join(home, "code", "mismatch")
	seedLocalRepo(t, repo, "https://github.com/owner/real.git", "")

	_, err := svc.Add(model.AddProjectRequest{
		LocalPath: repo,
		RemoteURL: "https://github.com/owner/other.git",
	})
	if err == nil || !strings.HasPrefix(err.Error(), "REMOTE_MISMATCH") {
		t.Fatalf("expected REMOTE_MISMATCH, got %v", err)
	}
}

func TestAdd_DuplicateActiveProjectConflicts(t *testing.T) {
	home := isolateHome(t)
	svc := newProjectSvcForAdd(t)

	repo := filepath.Join(home, "code", "dup")
	seedLocalRepo(t, repo, "https://github.com/owner/dup.git", "")

	if _, err := svc.Add(model.AddProjectRequest{LocalPath: repo}); err != nil {
		t.Fatalf("first Add: %v", err)
	}
	_, err := svc.Add(model.AddProjectRequest{LocalPath: repo})
	if err == nil || !strings.HasPrefix(err.Error(), "PROJECT_ALREADY_ADDED") {
		t.Fatalf("expected PROJECT_ALREADY_ADDED, got %v", err)
	}
}

func TestAdd_SoftDeletedProjectIsRevived(t *testing.T) {
	home := isolateHome(t)
	svc := newProjectSvcForAdd(t)

	repo := filepath.Join(home, "code", "revive")
	seedLocalRepo(t, repo, "https://github.com/owner/revive.git", "")

	p1, err := svc.Add(model.AddProjectRequest{LocalPath: repo})
	if err != nil {
		t.Fatalf("first Add: %v", err)
	}
	// Soft-delete it (the trash keeps the row, so the UNIQUE key on
	// local_path stays taken).
	if err := svc.Remove(p1.ID, false); err != nil {
		t.Fatalf("Remove: %v", err)
	}

	p2, err := svc.Add(model.AddProjectRequest{LocalPath: repo})
	if err != nil {
		t.Fatalf("re-Add after soft delete: %v", err)
	}
	if p2.ID != p1.ID {
		t.Errorf("expected the trashed row to be revived (id %s), got %s", p1.ID, p2.ID)
	}
	if p2.DeletedAt != nil {
		t.Error("expected the revived project to be active")
	}
}

func TestAdd_RemoteWithCustomTarget_RejectsNonEmptyDirectory(t *testing.T) {
	home := isolateHome(t)
	svc := newProjectSvcForAdd(t)

	target := filepath.Join(home, "code", "occupied")
	if err := os.MkdirAll(target, 0o755); err != nil {
		t.Fatal(err)
	}
	keep := filepath.Join(target, "keep.txt")
	if err := os.WriteFile(keep, []byte("do not delete"), 0o644); err != nil {
		t.Fatal(err)
	}

	_, err := svc.Add(model.AddProjectRequest{
		RemoteURL: "https://github.com/owner/does-not-exist.git",
		LocalPath: target,
	})
	if err == nil || !strings.HasPrefix(err.Error(), "DIR_NOT_EMPTY") {
		t.Fatalf("expected DIR_NOT_EMPTY, got %v", err)
	}
	// Nothing may be removed from the refused directory.
	if _, statErr := os.Stat(keep); statErr != nil {
		t.Errorf("the target directory was modified: %v", statErr)
	}
}

func TestAdd_RemoteWithCustomTarget_RejectsMissingParent(t *testing.T) {
	home := isolateHome(t)
	svc := newProjectSvcForAdd(t)

	target := filepath.Join(home, "code", "missing", "repo")
	_, err := svc.Add(model.AddProjectRequest{
		RemoteURL: "https://github.com/owner/does-not-exist.git",
		LocalPath: target,
	})
	if err == nil || !strings.HasPrefix(err.Error(), "PARENT_NOT_FOUND") {
		t.Fatalf("expected PARENT_NOT_FOUND, got %v", err)
	}
}

// TestAdd_RemoteWithCustomTarget_ClonesIntoEmptyDirectory verifies that an
// explicitly named target directory receives the clone.
func TestAdd_RemoteWithCustomTarget_ClonesIntoEmptyDirectory(t *testing.T) {
	home := isolateHome(t)
	svc := newProjectSvcForAdd(t)

	upstream := filepath.Join(home, "upstream")
	seedLocalRepo(t, upstream, "", "main")

	target := filepath.Join(home, "code", "checkout")
	if err := os.MkdirAll(target, 0o755); err != nil {
		t.Fatal(err)
	}

	p, err := svc.Add(model.AddProjectRequest{RemoteURL: upstream, LocalPath: target})
	if err != nil {
		t.Fatalf("Add: %v", err)
	}
	if _, statErr := os.Stat(filepath.Join(target, ".git")); statErr != nil {
		t.Errorf("expected a clone at %s: %v", target, statErr)
	}
	// The stored path is the symlink-resolved form (macOS /tmp → /private/tmp).
	want, err := filepath.EvalSymlinks(target)
	if err != nil {
		t.Fatal(err)
	}
	if p.LocalPath != want {
		t.Errorf("unexpected local_path %q, want %q", p.LocalPath, want)
	}
}

func TestAdd_RequiresRemoteOrLocalPath(t *testing.T) {
	isolateHome(t)
	svc := newProjectSvcForAdd(t)

	_, err := svc.Add(model.AddProjectRequest{})
	if err == nil || !strings.HasPrefix(err.Error(), "PATH_INVALID") {
		t.Fatalf("expected PATH_INVALID, got %v", err)
	}
}

// TestAdd_RemoteDefaultTarget_CreatesWorkspace verifies the historic
// behaviour of the default remote add: the repository name is derived from
// the URL and the tree lands in ~/workspace/<repo>, with git creating the
// workspace directory itself when it doesn't exist yet.
func TestAdd_RemoteDefaultTarget_CreatesWorkspace(t *testing.T) {
	home := isolateHome(t)
	svc := newProjectSvcForAdd(t)

	// A local "remote" so the clone needs no network.
	upstream := filepath.Join(home, "upstream")
	seedLocalRepo(t, upstream, "", "main")

	_, err := svc.Add(model.AddProjectRequest{RemoteURL: upstream})
	if err != nil {
		t.Fatalf("Add: %v", err)
	}
	want := filepath.Join(home, "workspace", "upstream")
	if _, statErr := os.Stat(filepath.Join(want, ".git")); statErr != nil {
		t.Errorf("expected a clone at %s: %v", want, statErr)
	}
}

func TestProbeLocalPath_ReportsGitFacts(t *testing.T) {
	home := isolateHome(t)
	svc := newProjectSvcForAdd(t)

	repo := filepath.Join(home, "code", "probe")
	seedLocalRepo(t, repo, "https://github.com/owner/probe.git", "main")

	probe, err := svc.ProbeLocalPath(repo)
	if err != nil {
		t.Fatalf("ProbeLocalPath: %v", err)
	}
	if !probe.Exists || !probe.IsDir || !probe.IsGit {
		t.Errorf("unexpected probe flags: %+v", probe)
	}
	if probe.OriginURL != "https://github.com/owner/probe.git" {
		t.Errorf("unexpected origin %q", probe.OriginURL)
	}
	if probe.DefaultBranch != "main" {
		t.Errorf("unexpected branch %q", probe.DefaultBranch)
	}
	if probe.AlreadyAdded {
		t.Error("expected already_added to be false")
	}
	if len(probe.GitChildren) != 0 {
		t.Errorf("expected no git children for a repo, got %v", probe.GitChildren)
	}
}

func TestProbeLocalPath_MissingPathIsNotAnError(t *testing.T) {
	home := isolateHome(t)
	svc := newProjectSvcForAdd(t)

	probe, err := svc.ProbeLocalPath(filepath.Join(home, "nothing-here"))
	if err != nil {
		t.Fatalf("ProbeLocalPath: %v", err)
	}
	if probe.Exists {
		t.Error("expected exists to be false")
	}
}

func TestProbeLocalPath_ListsGitChildren(t *testing.T) {
	home := isolateHome(t)
	svc := newProjectSvcForAdd(t)

	parent := filepath.Join(home, "code")
	if err := os.MkdirAll(parent, 0o755); err != nil {
		t.Fatal(err)
	}
	seedLocalRepo(t, filepath.Join(parent, "child"), "https://github.com/owner/child.git", "")

	probe, err := svc.ProbeLocalPath(parent)
	if err != nil {
		t.Fatalf("ProbeLocalPath: %v", err)
	}
	if probe.IsGit {
		t.Error("expected the parent not to be reported as a git repo")
	}
	if len(probe.GitChildren) != 1 || probe.GitChildren[0].Name != "child" {
		t.Errorf("unexpected git children: %+v", probe.GitChildren)
	}
}

func TestProbeLocalPath_ReportsAlreadyAdded(t *testing.T) {
	home := isolateHome(t)
	svc := newProjectSvcForAdd(t)

	repo := filepath.Join(home, "code", "added")
	seedLocalRepo(t, repo, "https://github.com/owner/added.git", "")

	if _, err := svc.Add(model.AddProjectRequest{LocalPath: repo}); err != nil {
		t.Fatalf("Add: %v", err)
	}
	probe, err := svc.ProbeLocalPath(repo)
	if err != nil {
		t.Fatalf("ProbeLocalPath: %v", err)
	}
	if !probe.AlreadyAdded {
		t.Error("expected already_added to be true")
	}
}
