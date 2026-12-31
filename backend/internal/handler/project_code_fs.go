// project_code_fs.go — read-only filesystem primitives behind the GitHub-style
// code browser (GET /api/projects/{id}/tree|blob|raw).
//
// Everything in this file is a pure function over the filesystem: no DB, no
// HTTP, no project model. The handler layer (project_code.go) does the
// authorization and the parameter parsing; the security boundary lives HERE.
//
// The threat model is "a user with access to project A must not be able to
// read anything outside project A's directory":
//
//   - lexical escapes ("../", absolute paths, Windows drive letters) are
//     rejected before we touch the disk;
//   - ".git" is rejected outright (it may hold credentials in .git/config and
//     GitHub does not expose it either);
//   - the final path is symlink-resolved and re-checked with isUnderAnyRoot,
//     which is what catches a link inside the project pointing at ~/.ssh;
//   - content reads (readBlob, and /raw via ensureNotIgnoredResolved) refuse
//     paths git ignores, so the files the listing hides are not readable
//     through the content endpoints. The check runs on BOTH the literal and
//     the symlink-resolved spelling, so "docs/logo.png -> ../.env" cannot be
//     used to read an ignored file through a path git does not ignore.
//
// All limits are deliberately GitHub-ish: 1 MiB per blob, 2000 entries per
// directory, an 8 KB binary sniff window.
package handler

import (
	"bytes"
	"context"
	"errors"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strings"
	"time"
	"unicode/utf8"
)

const (
	// maxBlobBytes — blobs larger than this are reported as too_large with no
	// content, so a stray 200 MB log cannot blow up the JSON response.
	maxBlobBytes = 1 << 20 // 1 MiB
	// maxRawBytes — the /raw endpoint only serves bitmaps referenced from
	// Markdown; this is the ceiling for the original file.
	maxRawBytes = 10 << 20 // 10 MiB
	// maxDirEntries — a directory listing is truncated past this.
	maxDirEntries = 2000
	// binarySniffBytes — how much of a file we scan for a NUL byte.
	binarySniffBytes = 8000
)

// Sentinel errors. The handler maps each one to an HTTP status; callers must
// use errors.Is.
var (
	errPathNotAllowed = errors.New("path not allowed")
	errPathNotFound   = errors.New("path not found")
	errNotRegularFile = errors.New("not a regular file")
	errRootMissing    = errors.New("project root missing")
)

// TreeEntry is one row of a directory listing.
type TreeEntry struct {
	Name string `json:"name"`
	// Path is relative to the project root and always uses '/' separators.
	Path    string    `json:"path"`
	Type    string    `json:"type"` // "dir" | "file"
	Size    int64     `json:"size"`
	ModTime time.Time `json:"mod_time"`
}

// TreeResult is the payload of GET /tree.
type TreeResult struct {
	// Path is the listed directory, relative to the project root ("" = root).
	Path      string      `json:"path"`
	Entries   []TreeEntry `json:"entries"`
	Truncated bool        `json:"truncated"`
}

// BlobResult is the payload of GET /blob.
type BlobResult struct {
	Path      string `json:"path"`
	Name      string `json:"name"`
	Size      int64  `json:"size"`
	IsBinary  bool   `json:"is_binary"`
	TooLarge  bool   `json:"too_large"`
	Content   string `json:"content"`
	LineCount int    `json:"line_count"`
}

// normRel normalizes a caller-supplied relative path to the canonical form we
// hand back to the frontend: '/' separators, no "." / ".." noise, "" for the
// project root.
func normRel(rel string) string {
	c := filepath.ToSlash(filepath.Clean(filepath.FromSlash(rel)))
	if c == "." {
		return ""
	}
	return c
}

// resolveInRoot turns (project root, relative path) into an absolute path that
// is guaranteed to sit inside the root, or returns one of the sentinel errors.
// It is resolveInRootRel without the second return value.
func resolveInRoot(root, rel string) (string, error) {
	full, _, err := resolveInRootRel(root, rel)
	return full, err
}

// resolveInRootRel is resolveInRoot plus the root-relative spelling of the
// RESOLVED path.
//
// The two can differ: for "docs/logo.png" backed by a symlink to "../.env" the
// literal path is docs/logo.png while the resolved one is .env. Any check that
// must reason about the bytes we are about to read (the gitignore filter in
// particular) has to look at the resolved spelling, because git only ever
// answers about the path it is given.
//
// Order matters: lexical rejection first (cheap, and it keeps us from ever
// handing a traversal to the filesystem), then symlink resolution, then the
// containment re-check on the RESOLVED path.
func resolveInRootRel(root, rel string) (string, string, error) {
	if strings.TrimSpace(root) == "" {
		return "", "", errRootMissing
	}
	// NUL bytes can confuse exec and path handling downstream.
	if strings.ContainsRune(rel, 0) {
		return "", "", errPathNotAllowed
	}
	if filepath.IsAbs(rel) {
		return "", "", errPathNotAllowed
	}
	// Windows drive-relative form ("C:foo") is not IsAbs on POSIX, so reject it
	// explicitly — it must never be interpreted as a project-relative path.
	if len(rel) >= 2 && rel[1] == ':' {
		return "", "", errPathNotAllowed
	}

	clean := filepath.Clean(filepath.FromSlash(rel))
	if clean == ".." || strings.HasPrefix(clean, ".."+string(os.PathSeparator)) {
		return "", "", errPathNotAllowed
	}
	// Reject ".git" in ANY segment, not just the first: a submodule's .git is a
	// file inside the tree, and on a case-insensitive filesystem ".GIT" is the
	// same directory. The comparison is case-folded for the same reason.
	for _, seg := range strings.Split(filepath.ToSlash(clean), "/") {
		if strings.EqualFold(seg, ".git") {
			return "", "", errPathNotAllowed
		}
	}

	resolvedRoot, err := filepath.EvalSymlinks(root)
	if err != nil {
		return "", "", errRootMissing
	}
	resolvedRoot = filepath.Clean(resolvedRoot)

	join := filepath.Join(resolvedRoot, clean)
	resolved, err := filepath.EvalSymlinks(join)
	if err != nil {
		return "", "", errPathNotFound
	}
	resolved = filepath.Clean(resolved)

	// The authoritative check: whatever the path resolves to (following
	// symlinks) must still be the root or below it. This is what stops
	// <root>/link -> /etc from being read.
	if !isUnderAnyRoot(resolved, []string{resolvedRoot}) {
		return "", "", errPathNotAllowed
	}
	// Containment already guarantees resolved is at or below resolvedRoot, so
	// Rel cannot fail in a way that matters; treat any error as "not allowed"
	// rather than returning a path we cannot describe relative to the root.
	resolvedRel, err := filepath.Rel(resolvedRoot, resolved)
	if err != nil {
		return "", "", errPathNotAllowed
	}
	return resolved, normRel(resolvedRel), nil
}

// listTree lists the direct children of root/rel.
//
// Directories sort before files; within a group the order is case-insensitive
// by name. Entries that cannot be shown safely are dropped rather than
// reported: a symlink pointing outside the project, or one whose target git
// ignores, is simply not listed.
func listTree(root, rel string, includeIgnored bool) (*TreeResult, error) {
	dir, err := resolveInRoot(root, rel)
	if err != nil {
		return nil, err
	}
	dirEntries, err := os.ReadDir(dir)
	if err != nil {
		return nil, err
	}

	parentRel := normRel(rel)
	entries := make([]TreeEntry, 0, len(dirEntries))
	for _, de := range dirEntries {
		name := de.Name()
		// .git is never browsable, whether it is a directory or the plain file
		// a worktree / submodule uses.
		if strings.EqualFold(name, ".git") {
			continue
		}
		childRel := name
		if parentRel != "" {
			childRel = parentRel + "/" + name
		}

		full := filepath.Join(dir, name)
		info, lerr := os.Lstat(full)
		if lerr != nil {
			continue
		}
		st := info
		if info.Mode()&os.ModeSymlink != 0 {
			// Follow it only if the target is still inside the project.
			resolved, resolvedRel, rerr := resolveInRootRel(root, childRel)
			if rerr != nil {
				continue
			}
			// A link whose target git ignores is not a browsable entry either:
			// listing it would advertise a path to content the blob/raw
			// endpoints refuse, and it would reveal the target's existence.
			// (The literal path is filtered by the batch check-ignore below.)
			if !includeIgnored && resolvedRel != "" && len(gitIgnored(root, []string{resolvedRel})) > 0 {
				continue
			}
			st, err = os.Stat(resolved)
			if err != nil {
				continue
			}
		}

		var typ string
		switch {
		case st.IsDir():
			typ = "dir"
		case st.Mode().IsRegular():
			typ = "file"
		default:
			// Devices, pipes and sockets are not browsable content.
			continue
		}
		var size int64
		if typ == "file" {
			size = st.Size()
		}
		entries = append(entries, TreeEntry{
			Name:    name,
			Path:    childRel,
			Type:    typ,
			Size:    size,
			ModTime: st.ModTime(),
		})
	}

	if !includeIgnored && len(entries) > 0 {
		rels := make([]string, 0, len(entries))
		for _, e := range entries {
			rels = append(rels, e.Path)
		}
		ignored := gitIgnored(root, rels)
		if len(ignored) > 0 {
			kept := entries[:0]
			for _, e := range entries {
				if ignored[e.Path] {
					continue
				}
				kept = append(kept, e)
			}
			entries = kept
		}
	}

	sort.SliceStable(entries, func(i, j int) bool {
		a, b := entries[i], entries[j]
		if (a.Type == "dir") != (b.Type == "dir") {
			return a.Type == "dir"
		}
		return strings.ToLower(a.Name) < strings.ToLower(b.Name)
	})

	truncated := false
	if len(entries) > maxDirEntries {
		entries = entries[:maxDirEntries]
		truncated = true
	}
	// Never hand back a nil slice: an empty directory must serialize as [].
	if entries == nil {
		entries = []TreeEntry{}
	}

	return &TreeResult{Path: parentRel, Entries: entries, Truncated: truncated}, nil
}

// ensureNotIgnored rejects a project-relative path that git ignores.
//
// listTree hides ignored entries by default, so without this check the content
// endpoints would hand out exactly the files the UI pretends do not exist —
// .env, .npmrc, *.pem and friends, which is where plaintext credentials live.
// The caller opts out with includeIgnored; the handler decides who may.
//
// Degradation deliberately mirrors listTree: gitIgnored returns an empty map
// when git is missing, the directory is not a repository, or the command
// fails, and nothing is filtered then. A project without git has no ignore
// rules to enforce, and failing closed would make every blob unreadable
// whenever git hiccups.
func ensureNotIgnored(root, rel string, includeIgnored bool) error {
	if includeIgnored {
		return nil
	}
	clean := normRel(rel)
	if clean == "" {
		return nil
	}
	// Exactly one path goes in, so any answer from git means "ignored" — this
	// does not depend on git echoing our spelling back byte for byte. git
	// reports paths nested inside an ignored directory too, and it stays quiet
	// about tracked files even when a pattern would match them (a committed
	// file is public in the repository, exactly like on GitHub).
	if len(gitIgnored(root, []string{clean})) > 0 {
		return errPathNotAllowed
	}
	return nil
}

// ensureNotIgnoredResolved enforces the ignore rules on BOTH spellings of a
// request: the literal path the caller asked for, and the path it resolves to
// after symlinks are followed (see resolveInRootRel).
//
// Both are needed. The literal one keeps a hidden entry hidden even when its
// target is not ignored. The resolved one closes the hole a symlink opens:
// "docs/logo.png -> ../.env" is itself not matched by any pattern, so
// check-ignore on the literal path answers "not ignored" and the reader would
// happily hand out the credentials behind it. Checking the resolved spelling
// asks git about the file whose bytes we are actually about to read.
func ensureNotIgnoredResolved(root, rel, resolvedRel string, includeIgnored bool) error {
	if err := ensureNotIgnored(root, rel, includeIgnored); err != nil {
		return err
	}
	if normRel(rel) == resolvedRel {
		return nil
	}
	return ensureNotIgnored(root, resolvedRel, includeIgnored)
}

// readBlob reads one file. Oversized and binary files come back flagged with
// an empty Content rather than as an error — the UI renders a placeholder for
// them, which is exactly what GitHub does.
//
// Git-ignored files are refused with errPathNotAllowed unless includeIgnored
// is set; see ensureNotIgnored.
func readBlob(root, rel string, includeIgnored bool) (*BlobResult, error) {
	full, resolvedRel, err := resolveInRootRel(root, rel)
	if err != nil {
		return nil, err
	}
	st, err := os.Stat(full)
	if err != nil {
		return nil, errPathNotFound
	}
	if !st.Mode().IsRegular() {
		return nil, errNotRegularFile
	}
	// Checked only once the path is known to exist and be a regular file, so a
	// missing path still reports 404 instead of leaking ignore status, and
	// before any size handling so an ignored file reveals nothing at all. The
	// resolved spelling is checked as well, so a symlink cannot be used to read
	// an ignored file through a path git does not consider ignored.
	if err := ensureNotIgnoredResolved(root, rel, resolvedRel, includeIgnored); err != nil {
		return nil, err
	}

	cleanRel := normRel(rel)
	name := filepath.Base(full)
	if cleanRel != "" {
		name = filepath.Base(cleanRel)
	}
	res := &BlobResult{Path: cleanRel, Name: name, Size: st.Size()}

	if st.Size() > maxBlobBytes {
		res.TooLarge = true
		return res, nil
	}

	data, err := os.ReadFile(full)
	if err != nil {
		return nil, err
	}
	head := data
	if len(head) > binarySniffBytes {
		head = head[:binarySniffBytes]
	}
	if bytes.IndexByte(head, 0) >= 0 || !utf8.Valid(data) {
		res.IsBinary = true
		return res, nil
	}

	res.Content = string(data)
	if len(data) > 0 {
		res.LineCount = strings.Count(res.Content, "\n") + 1
	}
	return res, nil
}

// gitIgnored reports which of the given project-relative paths git ignores.
//
// Best-effort by design: without filtering, a directory listing drowns in
// node_modules / dist / .env. But git may be missing, the project may not be
// a repository, or the command may time out — in every one of those cases we
// return an empty map, i.e. "filter nothing", rather than failing the listing.
//
// Note on exit codes: `git check-ignore` exits 1 when NONE of the paths are
// ignored, which is a perfectly normal outcome. Any non-nil error therefore
// degrades to "no filtering" — which is also the correct result for exit 1.
func gitIgnored(root string, rels []string) map[string]bool {
	ignored := map[string]bool{}
	if len(rels) == 0 || strings.TrimSpace(root) == "" {
		return ignored
	}

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	cmd := exec.CommandContext(ctx, "git", "-C", root, "check-ignore", "--stdin", "-z")
	// Same hardening as every other git call in this package: own process
	// group + WaitDelay, so a wedged git can neither hang the request nor leak
	// helpers holding our pipes.
	configureGitProcess(cmd)
	cmd.Env = append(os.Environ(), "GIT_TERMINAL_PROMPT=0")

	var stdin bytes.Buffer
	for _, r := range rels {
		stdin.WriteString(r)
		stdin.WriteByte(0)
	}
	cmd.Stdin = &stdin

	var stdout bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = io.Discard

	if err := cmd.Run(); err != nil {
		return map[string]bool{}
	}
	for _, p := range strings.Split(stdout.String(), "\x00") {
		p = strings.TrimRight(p, "\n")
		if p == "" {
			continue
		}
		ignored[p] = true
	}
	return ignored
}

// rawContentType maps a filename to the MIME type /raw is allowed to serve.
//
// The allow-list is bitmaps only. SVG is deliberately absent: served inline it
// can carry script, so it must never come back from an endpoint whose whole
// purpose is "render this inside a Markdown document".
func rawContentType(name string) (string, bool) {
	switch strings.ToLower(filepath.Ext(name)) {
	case ".png":
		return "image/png", true
	case ".jpg", ".jpeg":
		return "image/jpeg", true
	case ".gif":
		return "image/gif", true
	case ".webp":
		return "image/webp", true
	case ".avif":
		return "image/avif", true
	}
	return "", false
}
