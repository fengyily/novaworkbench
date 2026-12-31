package handler

// Tests for the read-only code-browser filesystem primitives.
//
// No database and no HTTP: every directory lives under t.TempDir(). Nothing
// here may touch the real $HOME or the repository checkout.

import (
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

// mustWrite creates a file (creating parent dirs) with the given content.
func mustWrite(t *testing.T, path string, data []byte) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatalf("mkdir %s: %v", filepath.Dir(path), err)
	}
	if err := os.WriteFile(path, data, 0o644); err != nil {
		t.Fatalf("write %s: %v", path, err)
	}
}

// resolvedRoot returns the symlink-resolved form of a temp dir. On macOS
// t.TempDir() lives under /var/folders/... which is itself a symlink, so
// resolveInRoot's result must be compared against the resolved form.
func resolvedRoot(t *testing.T, dir string) string {
	t.Helper()
	r, err := filepath.EvalSymlinks(dir)
	if err != nil {
		t.Fatalf("EvalSymlinks(%s): %v", dir, err)
	}
	return filepath.Clean(r)
}

func TestProjectCodeResolveInRootRejectsTraversal(t *testing.T) {
	root := t.TempDir()
	mustWrite(t, filepath.Join(root, "src", "main.go"), []byte("package main\n"))

	bad := []string{
		"../etc/passwd",
		"..",
		"/etc/passwd",
		"a/../../b",
		".git/config",
		"src/.git",
		".GIT/config",
		"src/.git/config",
		"foo\x00bar",
		"C:\\Windows\\system32",
	}
	for _, rel := range bad {
		if _, err := resolveInRoot(root, rel); err == nil {
			t.Errorf("resolveInRoot(%q) = nil error, want rejection", rel)
		}
	}

	got, err := resolveInRoot(root, "src/main.go")
	if err != nil {
		t.Fatalf("resolveInRoot(src/main.go): %v", err)
	}
	want := filepath.Join(resolvedRoot(t, root), "src", "main.go")
	if got != want {
		t.Errorf("resolveInRoot(src/main.go) = %q, want %q", got, want)
	}

	// The root itself must resolve, and a missing path must be "not found"
	// rather than "not allowed".
	if _, err := resolveInRoot(root, ""); err != nil {
		t.Errorf("resolveInRoot(root) = %v, want nil", err)
	}
	if _, err := resolveInRoot(root, "nope.txt"); !errors.Is(err, errPathNotFound) {
		t.Errorf("resolveInRoot(nope.txt) = %v, want errPathNotFound", err)
	}
	if _, err := resolveInRoot("", "x"); !errors.Is(err, errRootMissing) {
		t.Errorf("resolveInRoot with empty root = %v, want errRootMissing", err)
	}
}

func TestProjectCodeSymlinkEscapeIsBlocked(t *testing.T) {
	root := t.TempDir()
	outside := t.TempDir()
	mustWrite(t, filepath.Join(outside, "secret.txt"), []byte("top secret\n"))
	mustWrite(t, filepath.Join(root, "inside.txt"), []byte("fine\n"))

	if err := os.Symlink(outside, filepath.Join(root, "link")); err != nil {
		t.Skipf("symlinks unavailable: %v", err)
	}

	if _, err := readBlob(root, "link/secret.txt", true); !errors.Is(err, errPathNotAllowed) {
		t.Errorf("readBlob through escaping symlink = %v, want errPathNotAllowed", err)
	}

	res, err := listTree(root, "", true)
	if err != nil {
		t.Fatalf("listTree: %v", err)
	}
	for _, e := range res.Entries {
		if e.Name == "link" {
			t.Fatalf("escaping symlink %q must not be listed", e.Path)
		}
	}
}

func TestProjectCodeListTreeOrderingAndGitDir(t *testing.T) {
	root := t.TempDir()
	mustWrite(t, filepath.Join(root, "Zeta.txt"), []byte("z"))
	mustWrite(t, filepath.Join(root, "alpha.txt"), []byte("a"))
	mustWrite(t, filepath.Join(root, "Beta", "inner.txt"), []byte("i"))
	mustWrite(t, filepath.Join(root, "apple", "inner.txt"), []byte("i"))
	// .git as a directory and as a plain file (worktree / submodule shape).
	mustWrite(t, filepath.Join(root, ".git", "config"), []byte("[core]\n"))
	mustWrite(t, filepath.Join(root, "sub", ".git"), []byte("gitdir: ../.git/worktrees/sub\n"))

	res, err := listTree(root, "", true)
	if err != nil {
		t.Fatalf("listTree: %v", err)
	}
	var names []string
	for _, e := range res.Entries {
		names = append(names, e.Name)
	}
	want := []string{"apple", "Beta", "sub", "alpha.txt", "Zeta.txt"}
	if strings.Join(names, ",") != strings.Join(want, ",") {
		t.Fatalf("entries = %v, want %v (dirs first, case-insensitive)", names, want)
	}
	for _, e := range res.Entries {
		if e.Type == "dir" && e.Size != 0 {
			t.Errorf("dir %q has size %d, want 0", e.Path, e.Size)
		}
		if e.Path == "" || strings.Contains(e.Path, "\\") {
			t.Errorf("entry path %q must be root-relative and '/'-separated", e.Path)
		}
	}

	// A nested .git must not show up in its parent's listing either.
	sub, err := listTree(root, "sub", true)
	if err != nil {
		t.Fatalf("listTree(sub): %v", err)
	}
	for _, e := range sub.Entries {
		if strings.EqualFold(e.Name, ".git") {
			t.Fatalf(".git file must not be listed inside %q", "sub")
		}
	}
	if sub.Path != "sub" {
		t.Errorf("TreeResult.Path = %q, want %q", sub.Path, "sub")
	}
}

func TestProjectCodeListTreeEmptyDirIsEmptyArray(t *testing.T) {
	root := t.TempDir()
	if err := os.MkdirAll(filepath.Join(root, "empty"), 0o755); err != nil {
		t.Fatalf("mkdir: %v", err)
	}
	res, err := listTree(root, "empty", true)
	if err != nil {
		t.Fatalf("listTree: %v", err)
	}
	if res.Entries == nil {
		t.Fatal("Entries must be a non-nil slice so it serializes as []")
	}
	if len(res.Entries) != 0 {
		t.Fatalf("Entries = %v, want empty", res.Entries)
	}
	if res.Truncated {
		t.Error("Truncated must be false for an empty directory")
	}
}

func TestProjectCodeListTreeTruncates(t *testing.T) {
	root := t.TempDir()
	for i := 0; i <= maxDirEntries; i++ {
		// itoa is the package-level helper from wizard_jobs_livelog_test.go.
		mustWrite(t, filepath.Join(root, "f"+itoa(i)+".txt"), []byte("x"))
	}
	res, err := listTree(root, "", true)
	if err != nil {
		t.Fatalf("listTree: %v", err)
	}
	if !res.Truncated {
		t.Error("Truncated must be true past maxDirEntries")
	}
	if len(res.Entries) != maxDirEntries {
		t.Errorf("len(Entries) = %d, want %d", len(res.Entries), maxDirEntries)
	}
}

func TestProjectCodeReadBlobText(t *testing.T) {
	root := t.TempDir()
	mustWrite(t, filepath.Join(root, "a.txt"), []byte("one\ntwo\nthree"))

	res, err := readBlob(root, "a.txt", true)
	if err != nil {
		t.Fatalf("readBlob: %v", err)
	}
	if res.Content != "one\ntwo\nthree" {
		t.Errorf("Content = %q", res.Content)
	}
	if res.LineCount != 3 {
		t.Errorf("LineCount = %d, want 3", res.LineCount)
	}
	if res.IsBinary || res.TooLarge {
		t.Errorf("IsBinary=%v TooLarge=%v, want both false", res.IsBinary, res.TooLarge)
	}
	if res.Name != "a.txt" || res.Path != "a.txt" {
		t.Errorf("Name=%q Path=%q", res.Name, res.Path)
	}
	if res.Size != int64(len("one\ntwo\nthree")) {
		t.Errorf("Size = %d", res.Size)
	}
}

func TestProjectCodeReadBlobEmptyFile(t *testing.T) {
	root := t.TempDir()
	mustWrite(t, filepath.Join(root, "empty.txt"), nil)

	res, err := readBlob(root, "empty.txt", true)
	if err != nil {
		t.Fatalf("readBlob: %v", err)
	}
	if res.Content != "" || res.LineCount != 0 {
		t.Errorf("Content=%q LineCount=%d, want empty and 0", res.Content, res.LineCount)
	}
}

func TestProjectCodeReadBlobBinary(t *testing.T) {
	root := t.TempDir()
	mustWrite(t, filepath.Join(root, "bin.dat"), []byte("head\x00tail"))

	res, err := readBlob(root, "bin.dat", true)
	if err != nil {
		t.Fatalf("readBlob: %v", err)
	}
	if !res.IsBinary {
		t.Error("a file containing a NUL byte must be reported as binary")
	}
	if res.Content != "" {
		t.Errorf("Content = %q, want empty for a binary file", res.Content)
	}

	// Invalid UTF-8 is treated as binary too.
	mustWrite(t, filepath.Join(root, "bad.txt"), []byte{0xff, 0xfe, 0xfd})
	res, err = readBlob(root, "bad.txt", true)
	if err != nil {
		t.Fatalf("readBlob(bad.txt): %v", err)
	}
	if !res.IsBinary || res.Content != "" {
		t.Errorf("invalid UTF-8: IsBinary=%v Content=%q", res.IsBinary, res.Content)
	}
}

func TestProjectCodeReadBlobTooLarge(t *testing.T) {
	root := t.TempDir()
	big := make([]byte, maxBlobBytes+1)
	for i := range big {
		big[i] = 'a'
	}
	mustWrite(t, filepath.Join(root, "big.txt"), big)

	res, err := readBlob(root, "big.txt", true)
	if err != nil {
		t.Fatalf("readBlob: %v", err)
	}
	if !res.TooLarge {
		t.Error("TooLarge must be true past maxBlobBytes")
	}
	if res.Content != "" {
		t.Error("Content must be empty for an oversized file")
	}
	if res.Size != int64(maxBlobBytes+1) {
		t.Errorf("Size = %d, want the real size %d", res.Size, maxBlobBytes+1)
	}
}

func TestProjectCodeReadBlobDirectoryIsNotAFile(t *testing.T) {
	root := t.TempDir()
	if err := os.MkdirAll(filepath.Join(root, "dir"), 0o755); err != nil {
		t.Fatalf("mkdir: %v", err)
	}
	if _, err := readBlob(root, "dir", true); !errors.Is(err, errNotRegularFile) {
		t.Errorf("readBlob(dir) = %v, want errNotRegularFile", err)
	}
}

func TestProjectCodeGitIgnoredFiltersAndDegrades(t *testing.T) {
	root := t.TempDir()
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git not available")
	}
	init := exec.Command("git", "-C", root, "init")
	if out, err := init.CombinedOutput(); err != nil {
		t.Skipf("git init failed: %v (%s)", err, out)
	}
	mustWrite(t, filepath.Join(root, ".gitignore"), []byte("node_modules/\nsecret.env\n"))
	mustWrite(t, filepath.Join(root, "node_modules", "pkg", "index.js"), []byte("x"))
	mustWrite(t, filepath.Join(root, "secret.env"), []byte("TOKEN=1"))
	mustWrite(t, filepath.Join(root, "keep.txt"), []byte("keep"))

	ignored := gitIgnored(root, []string{"node_modules", "secret.env", "keep.txt"})
	if !ignored["node_modules"] {
		t.Error("node_modules must be reported as ignored")
	}
	if !ignored["secret.env"] {
		t.Error("secret.env must be reported as ignored")
	}
	if ignored["keep.txt"] {
		t.Error("keep.txt must not be reported as ignored")
	}

	res, err := listTree(root, "", false)
	if err != nil {
		t.Fatalf("listTree: %v", err)
	}
	names := map[string]bool{}
	for _, e := range res.Entries {
		names[e.Name] = true
	}
	if names["node_modules"] || names["secret.env"] {
		t.Errorf("ignored entries leaked into the listing: %v", names)
	}
	if !names["keep.txt"] {
		t.Errorf("keep.txt missing from the listing: %v", names)
	}

	// includeIgnored=true brings them back.
	res, err = listTree(root, "", true)
	if err != nil {
		t.Fatalf("listTree(includeIgnored): %v", err)
	}
	found := false
	for _, e := range res.Entries {
		if e.Name == "node_modules" {
			found = true
		}
	}
	if !found {
		t.Error("includeIgnored=true must list node_modules")
	}

	// Degradation: with git unreachable we must filter NOTHING rather than
	// error out (t.Setenv forbids t.Parallel, which is why this test is serial).
	t.Setenv("PATH", "")
	if got := gitIgnored(root, []string{"node_modules", "secret.env"}); len(got) != 0 {
		t.Errorf("gitIgnored without git = %v, want an empty map (no filtering)", got)
	}
	if got := gitIgnored(root, nil); len(got) != 0 {
		t.Errorf("gitIgnored with no paths = %v, want empty", got)
	}
}

func TestProjectCodeRawContentType(t *testing.T) {
	ok := map[string]string{
		"a.png":  "image/png",
		"a.PNG":  "image/png",
		"a.jpg":  "image/jpeg",
		"a.jpeg": "image/jpeg",
		"a.gif":  "image/gif",
		"a.webp": "image/webp",
		"a.avif": "image/avif",
	}
	for name, want := range ok {
		got, isOK := rawContentType(name)
		if !isOK || got != want {
			t.Errorf("rawContentType(%q) = (%q, %v), want (%q, true)", name, got, isOK, want)
		}
	}
	// SVG is deliberately excluded: served inline it can execute script.
	for _, name := range []string{"a.svg", "a.go", "a.txt", "noext", "a.png.txt"} {
		if got, isOK := rawContentType(name); isOK {
			t.Errorf("rawContentType(%q) = (%q, true), want not allowed", name, got)
		}
	}
}

// initGitRepo turns dir into a git repository and reports whether it worked,
// so callers can skip instead of failing on a machine without git.
func initGitRepo(t *testing.T, dir string) bool {
	t.Helper()
	if _, err := exec.LookPath("git"); err != nil {
		return false
	}
	if out, err := exec.Command("git", "-C", dir, "init").CombinedOutput(); err != nil {
		t.Logf("git init failed: %v (%s)", err, out)
		return false
	}
	return true
}

// The listing hides ignored entries, so the content reader must refuse them
// too — otherwise .env / *.pem are one query parameter away.
func TestProjectCodeReadBlobRefusesIgnoredFiles(t *testing.T) {
	root := t.TempDir()
	if !initGitRepo(t, root) {
		t.Skip("git not available")
	}

	mustWrite(t, filepath.Join(root, ".gitignore"), []byte(".env\nnode_modules/\n*.pem\n"))
	mustWrite(t, filepath.Join(root, ".env"), []byte("TOKEN=secret\n"))
	mustWrite(t, filepath.Join(root, "node_modules", "pkg", "index.js"), []byte("x"))
	mustWrite(t, filepath.Join(root, "sub", "key.pem"), []byte("key"))
	mustWrite(t, filepath.Join(root, "keep.txt"), []byte("keep"))

	// Ignored by default, including a path nested inside an ignored directory
	// and spellings that are not the canonical relative path.
	denied := []string{".env", "./.env", "sub/../.env", "node_modules/pkg/index.js", "sub/key.pem"}
	for _, rel := range denied {
		if _, err := readBlob(root, rel, false); !errors.Is(err, errPathNotAllowed) {
			t.Errorf("readBlob(%q, false) = %v, want errPathNotAllowed", rel, err)
		}
	}

	// A file git does not ignore needs no opt-in.
	res, err := readBlob(root, "keep.txt", false)
	if err != nil {
		t.Fatalf("readBlob(keep.txt): %v", err)
	}
	if res.Content != "keep" {
		t.Errorf("Content = %q, want keep", res.Content)
	}

	// The opt-in itself works; who gets it is the handler's decision.
	res, err = readBlob(root, ".env", true)
	if err != nil {
		t.Fatalf("readBlob(.env, true): %v", err)
	}
	if res.Content != "TOKEN=secret\n" {
		t.Errorf("Content = %q", res.Content)
	}

	// A committed file stays readable even when a pattern matches it: git does
	// not report tracked paths as ignored, and a committed file is public in
	// the repository anyway.
	gitCfg := []string{"-C", root, "-c", "user.email=t@example.com", "-c", "user.name=t"}
	if out, err := exec.Command("git", append(gitCfg, "add", "-f", "sub/key.pem")...).CombinedOutput(); err != nil {
		t.Logf("git add failed: %v (%s)", err, out)
		return
	}
	if out, err := exec.Command("git", append(gitCfg, "commit", "-m", "init")...).CombinedOutput(); err != nil {
		t.Logf("git commit failed: %v (%s)", err, out)
		return
	}
	if _, err := readBlob(root, "sub/key.pem", false); err != nil {
		t.Errorf("readBlob(tracked sub/key.pem) = %v, want it readable", err)
	}
}

// A symlink inside the project may point at a git-ignored file. The literal
// path is not matched by any pattern, so check-ignore answers "not ignored" —
// the filter must also be applied to the path the link resolves to, otherwise
// the ignored credentials behind it are readable and listable.
func TestProjectCodeSymlinkToIgnoredFileIsBlocked(t *testing.T) {
	root := t.TempDir()
	if !initGitRepo(t, root) {
		t.Skip("git not available")
	}

	mustWrite(t, filepath.Join(root, ".gitignore"), []byte(".env\nsecrets/\n"))
	mustWrite(t, filepath.Join(root, ".env"), []byte("TOKEN=secret\n"))
	mustWrite(t, filepath.Join(root, "secrets", "key.pem"), []byte("key"))
	mustWrite(t, filepath.Join(root, "keep.txt"), []byte("keep"))
	mustWrite(t, filepath.Join(root, "docs", "readme.md"), []byte("doc"))

	links := map[string]string{
		"docs/logo.png": "../.env",
		"docs/key.pem":  "../secrets/key.pem",
	}
	for name, target := range links {
		if err := os.Symlink(target, filepath.Join(root, filepath.FromSlash(name))); err != nil {
			t.Skipf("symlink not supported: %v", err)
		}
	}

	// Sanity: git does not report the literal link paths as ignored, which is
	// exactly why the resolved path has to be checked as well.
	if got := gitIgnored(root, []string{"docs/logo.png", "docs/key.pem"}); len(got) != 0 {
		t.Fatalf("literal link paths reported as ignored (%v); test premise broken", got)
	}

	for _, rel := range []string{"docs/logo.png", "docs/key.pem"} {
		if _, err := readBlob(root, rel, false); !errors.Is(err, errPathNotAllowed) {
			t.Errorf("readBlob(%q, false) = %v, want errPathNotAllowed", rel, err)
		}
		// The privileged opt-in still works.
		if _, err := readBlob(root, rel, true); err != nil {
			t.Errorf("readBlob(%q, true) = %v, want it readable", rel, err)
		}
	}

	// The listing must not advertise the link as a visible entry either.
	res, err := listTree(root, "docs", false)
	if err != nil {
		t.Fatalf("listTree: %v", err)
	}
	names := map[string]bool{}
	for _, e := range res.Entries {
		names[e.Name] = true
	}
	if names["logo.png"] || names["key.pem"] {
		t.Errorf("symlinks to ignored files leaked into the listing: %v", names)
	}
	if !names["readme.md"] {
		t.Errorf("readme.md missing from the listing: %v", names)
	}

	// A link to a file git does not ignore stays browsable.
	if err := os.Symlink("../keep.txt", filepath.Join(root, "docs", "alias.txt")); err != nil {
		t.Skipf("symlink not supported: %v", err)
	}
	res, err = listTree(root, "docs", false)
	if err != nil {
		t.Fatalf("listTree: %v", err)
	}
	names = map[string]bool{}
	for _, e := range res.Entries {
		names[e.Name] = true
	}
	if !names["alias.txt"] {
		t.Errorf("symlink to a non-ignored file must stay listed: %v", names)
	}
	blob, err := readBlob(root, "docs/alias.txt", false)
	if err != nil {
		t.Fatalf("readBlob(docs/alias.txt): %v", err)
	}
	if blob.Content != "keep" {
		t.Errorf("Content = %q, want keep", blob.Content)
	}
}
