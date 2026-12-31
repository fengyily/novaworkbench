package handler

// HTTP-level tests for the project code browser (handler/project_code.go).
//
// These go through authorizeProject + the real routes on a throwaway SQLite
// database, so they cover what the pure-function tests cannot: the status /
// error-code mapping, the JSON envelope, and the binary /raw response.

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/novaworkbench/backend/internal/db"
	"github.com/novaworkbench/backend/internal/middleware"
	"github.com/novaworkbench/backend/internal/service"
)

type codeEnvelope struct {
	Success bool `json:"success"`
	Data    struct {
		Path    string `json:"path"`
		Entries []struct {
			Name string `json:"name"`
			Path string `json:"path"`
			Type string `json:"type"`
		} `json:"entries"`
		Truncated bool   `json:"truncated"`
		Content   string `json:"content"`
		IsBinary  bool   `json:"is_binary"`
		TooLarge  bool   `json:"too_large"`
		LineCount int    `json:"line_count"`
		Size      int64  `json:"size"`
	} `json:"data"`
	Error struct {
		Code    string `json:"code"`
		Message string `json:"message"`
	} `json:"error"`
}

// newCodeTestHandler seeds a project whose local_path is a fixture directory
// and returns the handler plus that directory.
func newCodeTestHandler(t *testing.T) (*ProjectCodeHandler, string) {
	t.Helper()
	d, err := db.Init(db.Config{Driver: string(db.SQLite), SQLitePath: filepath.Join(t.TempDir(), "test.db")})
	if err != nil {
		t.Fatalf("db init: %v", err)
	}
	t.Cleanup(func() { _ = d.Close() })

	root := t.TempDir()
	mustWrite(t, filepath.Join(root, "README.md"), []byte("# Title\n\nbody\n"))
	mustWrite(t, filepath.Join(root, "main.go"), []byte("package main\n"))
	mustWrite(t, filepath.Join(root, "src", "app.ts"), []byte("export const a = 1;\n"))
	mustWrite(t, filepath.Join(root, ".git", "config"), []byte("[core]\n"))
	mustWrite(t, filepath.Join(root, "logo.png"), []byte("\x89PNG\r\n\x1a\nfake"))
	mustWrite(t, filepath.Join(root, "blob.bin"), []byte("a\x00b"))
	mustWrite(t, filepath.Join(root, "icon.svg"), []byte("<svg/>"))

	if _, err := d.Exec(
		`INSERT INTO projects (id, name, local_path, status, default_branch) VALUES ('proj_code', 'p', ?, 'ready', 'main')`,
		root,
	); err != nil {
		t.Fatalf("seed project: %v", err)
	}
	return NewProjectCodeHandler(service.NewProjectService(d, nil, nil)), root
}

// call issues a request against one of the handler methods, with the {id}
// path value the router would have supplied.
func callCode(t *testing.T, h *ProjectCodeHandler, method, query string) *httptest.ResponseRecorder {
	t.Helper()
	req := httptest.NewRequest(http.MethodGet, "/api/projects/proj_code/"+method+query, nil)
	req.SetPathValue("id", "proj_code")
	rec := httptest.NewRecorder()
	switch method {
	case "tree":
		h.Tree(rec, req)
	case "blob":
		h.Blob(rec, req)
	case "raw":
		h.Raw(rec, req)
	default:
		t.Fatalf("unknown method %q", method)
	}
	return rec
}

func decodeCode(t *testing.T, rec *httptest.ResponseRecorder) codeEnvelope {
	t.Helper()
	var env codeEnvelope
	if err := json.Unmarshal(rec.Body.Bytes(), &env); err != nil {
		t.Fatalf("decode envelope: %v (body=%q)", err, rec.Body.String())
	}
	return env
}

func TestProjectCodeTreeEndpoint(t *testing.T) {
	h, _ := newCodeTestHandler(t)

	rec := callCode(t, h, "tree", "")
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200 (body=%s)", rec.Code, rec.Body.String())
	}
	env := decodeCode(t, rec)
	if !env.Success {
		t.Fatalf("success = false: %s", rec.Body.String())
	}
	var names []string
	for _, e := range env.Data.Entries {
		names = append(names, e.Name)
		if e.Name == ".git" {
			t.Error(".git must never be listed")
		}
	}
	if strings.Join(names, ",") != "src,blob.bin,icon.svg,logo.png,main.go,README.md" {
		t.Errorf("entries = %v", names)
	}
	// Directory first, and entry paths are root-relative.
	if env.Data.Entries[0].Type != "dir" || env.Data.Entries[0].Path != "src" {
		t.Errorf("first entry = %+v", env.Data.Entries[0])
	}

	// A subdirectory lists only its own children.
	rec = callCode(t, h, "tree", "?path=src")
	env = decodeCode(t, rec)
	if len(env.Data.Entries) != 1 || env.Data.Entries[0].Path != "src/app.ts" {
		t.Errorf("src entries = %+v", env.Data.Entries)
	}
	if env.Data.Path != "src" {
		t.Errorf("data.path = %q, want src", env.Data.Path)
	}
}

func TestProjectCodeBlobEndpoint(t *testing.T) {
	h, _ := newCodeTestHandler(t)

	rec := callCode(t, h, "blob", "?path=main.go")
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d", rec.Code)
	}
	env := decodeCode(t, rec)
	if env.Data.Content != "package main\n" || env.Data.LineCount != 2 {
		t.Errorf("content=%q lineCount=%d", env.Data.Content, env.Data.LineCount)
	}
	if env.Data.IsBinary || env.Data.TooLarge {
		t.Errorf("is_binary=%v too_large=%v", env.Data.IsBinary, env.Data.TooLarge)
	}

	rec = callCode(t, h, "blob", "?path=blob.bin")
	env = decodeCode(t, rec)
	if !env.Data.IsBinary || env.Data.Content != "" {
		t.Errorf("binary file: is_binary=%v content=%q", env.Data.IsBinary, env.Data.Content)
	}
}

func TestProjectCodeBlobRejectsUnsafePaths(t *testing.T) {
	h, _ := newCodeTestHandler(t)

	cases := []struct {
		query  string
		status int
		code   string
	}{
		{"?path=../etc/passwd", http.StatusForbidden, "PATH_NOT_ALLOWED"},
		{"?path=/etc/passwd", http.StatusForbidden, "PATH_NOT_ALLOWED"},
		{"?path=.git/config", http.StatusForbidden, "PATH_NOT_ALLOWED"},
		{"?path=nope.txt", http.StatusNotFound, "PATH_NOT_FOUND"},
		{"?path=src", http.StatusBadRequest, "NOT_A_FILE"},
	}
	for _, c := range cases {
		rec := callCode(t, h, "blob", c.query)
		if rec.Code != c.status {
			t.Errorf("%s: status = %d, want %d (body=%s)", c.query, rec.Code, c.status, rec.Body.String())
			continue
		}
		env := decodeCode(t, rec)
		if env.Success || env.Error.Code != c.code {
			t.Errorf("%s: error code = %q, want %q", c.query, env.Error.Code, c.code)
		}
		if env.Data.Content != "" {
			t.Errorf("%s leaked content %q", c.query, env.Data.Content)
		}
	}
}

func TestProjectCodeRawEndpoint(t *testing.T) {
	h, root := newCodeTestHandler(t)

	rec := callCode(t, h, "raw", "?path=logo.png")
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200 (body=%s)", rec.Code, rec.Body.String())
	}
	if ct := rec.Header().Get("Content-Type"); ct != "image/png" {
		t.Errorf("Content-Type = %q, want image/png", ct)
	}
	if nosniff := rec.Header().Get("X-Content-Type-Options"); nosniff != "nosniff" {
		t.Errorf("X-Content-Type-Options = %q, want nosniff", nosniff)
	}
	if cd := rec.Header().Get("Content-Disposition"); !strings.HasPrefix(cd, "inline; filename=") {
		t.Errorf("Content-Disposition = %q", cd)
	}
	want, err := os.ReadFile(filepath.Join(root, "logo.png"))
	if err != nil {
		t.Fatalf("read fixture: %v", err)
	}
	got, _ := io.ReadAll(rec.Body)
	if string(got) != string(want) {
		t.Errorf("body = %q, want %q", got, want)
	}

	// SVG is never served inline (it can carry script), and neither is source.
	for _, q := range []string{"?path=icon.svg", "?path=main.go"} {
		rec = callCode(t, h, "raw", q)
		if rec.Code != http.StatusBadRequest {
			t.Errorf("%s: status = %d, want 400", q, rec.Code)
		}
		env := decodeCode(t, rec)
		if env.Error.Code != "UNSUPPORTED_RAW_TYPE" {
			t.Errorf("%s: error code = %q", q, env.Error.Code)
		}
	}

	rec = callCode(t, h, "raw", "?path=../etc/passwd")
	if rec.Code != http.StatusForbidden {
		t.Errorf("traversal via /raw: status = %d, want 403", rec.Code)
	}
}

func TestProjectCodeMissingProjectIs404(t *testing.T) {
	h, _ := newCodeTestHandler(t)
	req := httptest.NewRequest(http.MethodGet, "/api/projects/proj_nope/tree", nil)
	req.SetPathValue("id", "proj_nope")
	rec := httptest.NewRecorder()
	h.Tree(rec, req)
	if rec.Code != http.StatusNotFound {
		t.Fatalf("status = %d, want 404", rec.Code)
	}
	env := decodeCode(t, rec)
	if env.Error.Code != "PROJECT_NOT_FOUND" {
		t.Errorf("error code = %q, want PROJECT_NOT_FOUND", env.Error.Code)
	}
}

// newIgnoredCodeTestHandler is newCodeTestHandler on a git repository that
// holds an ignored .env and an ignored secret.png, with a non-admin user
// assigned to the project.
func newIgnoredCodeTestHandler(t *testing.T) (*ProjectCodeHandler, string) {
	t.Helper()
	d, err := db.Init(db.Config{Driver: string(db.SQLite), SQLitePath: filepath.Join(t.TempDir(), "test.db")})
	if err != nil {
		t.Fatalf("db init: %v", err)
	}
	t.Cleanup(func() { _ = d.Close() })

	root := t.TempDir()
	if !initGitRepo(t, root) {
		t.Skip("git not available")
	}
	mustWrite(t, filepath.Join(root, ".gitignore"), []byte(".env\nsecret.png\n"))
	mustWrite(t, filepath.Join(root, ".env"), []byte("TOKEN=secret\n"))
	mustWrite(t, filepath.Join(root, "secret.png"), []byte("\x89PNG\r\n\x1a\nfake"))
	mustWrite(t, filepath.Join(root, "main.go"), []byte("package main\n"))

	if _, err := d.Exec(
		`INSERT INTO projects (id, name, local_path, status, default_branch) VALUES ('proj_code', 'p', ?, 'ready', 'main')`,
		root,
	); err != nil {
		t.Fatalf("seed project: %v", err)
	}
	if _, err := d.Exec(
		`INSERT INTO user_projects (user_id, project_id) VALUES ('u_viewer', 'proj_code')`,
	); err != nil {
		t.Fatalf("seed assignment: %v", err)
	}
	return NewProjectCodeHandler(service.NewProjectService(d, nil, nil)), root
}

// callCodeAs issues a request as an authenticated principal.
func callCodeAs(t *testing.T, h *ProjectCodeHandler, method, query string, isAdmin bool, perms []string) *httptest.ResponseRecorder {
	t.Helper()
	req := httptest.NewRequest(http.MethodGet, "/api/projects/proj_code/"+method+query, nil)
	req.SetPathValue("id", "proj_code")
	req = req.WithContext(middleware.WithUserContext(req.Context(), "u_viewer", "viewer", isAdmin, perms))
	rec := httptest.NewRecorder()
	switch method {
	case "tree":
		h.Tree(rec, req)
	case "blob":
		h.Blob(rec, req)
	case "raw":
		h.Raw(rec, req)
	default:
		t.Fatalf("unknown method %q", method)
	}
	return rec
}

// A viewer must not be able to read git-ignored files through /blob or /raw —
// the listing hides them because they routinely hold plaintext credentials, so
// the content endpoints must not be a way around that. include_ignored=1 is a
// privilege, not a query parameter: it must not unlock anything for a caller
// without it.
func TestProjectCodeIgnoredFilesAreNotReadable(t *testing.T) {
	h, _ := newIgnoredCodeTestHandler(t)

	denied := []struct{ method, query string }{
		{"blob", "?path=.env"},
		{"blob", "?path=.env&include_ignored=1"},
		{"raw", "?path=secret.png"},
		{"raw", "?path=secret.png&include_ignored=1"},
	}
	for _, c := range denied {
		rec := callCodeAs(t, h, c.method, c.query, false, []string{"project.view"})
		if rec.Code != http.StatusForbidden {
			t.Errorf("%s %s: status = %d, want 403 (body=%s)", c.method, c.query, rec.Code, rec.Body.String())
			continue
		}
		env := decodeCode(t, rec)
		if env.Success || env.Error.Code != "PATH_NOT_ALLOWED" {
			t.Errorf("%s %s: error = %+v, want PATH_NOT_ALLOWED", c.method, c.query, env.Error)
		}
		if env.Data.Content != "" || strings.Contains(rec.Body.String(), "TOKEN=secret") {
			t.Errorf("%s %s leaked ignored content: %s", c.method, c.query, rec.Body.String())
		}
	}

	// A file git does not ignore is unaffected, with or without the parameter.
	for _, q := range []string{"?path=main.go", "?path=main.go&include_ignored=1"} {
		rec := callCodeAs(t, h, "blob", q, false, []string{"project.view"})
		if rec.Code != http.StatusOK {
			t.Errorf("blob %s: status = %d, want 200 (body=%s)", q, rec.Code, rec.Body.String())
		}
	}

	// The opt-in still exists for admins and for holders of fs.browse, which
	// already grants read access to arbitrary directories on the host.
	for _, perms := range [][]string{{"*"}, {"fs.browse"}} {
		isAdmin := len(perms) == 1 && perms[0] == "*"
		rec := callCodeAs(t, h, "blob", "?path=.env&include_ignored=1", isAdmin, perms)
		if rec.Code != http.StatusOK {
			t.Fatalf("blob with perms %v: status = %d, want 200 (body=%s)", perms, rec.Code, rec.Body.String())
		}
		if env := decodeCode(t, rec); env.Data.Content != "TOKEN=secret\n" {
			t.Errorf("blob with perms %v: content = %q", perms, env.Data.Content)
		}
	}
}

// A symlink inside the project must not be a way around the ignore filter: the
// literal path (docs/logo.png, docs/env.txt) matches no pattern, so git answers
// "not ignored" for it while the bytes behind it are an ignored secret. Both
// content endpoints have to ask git about the resolved path as well.
func TestProjectCodeSymlinkToIgnoredFileIsNotReadable(t *testing.T) {
	h, root := newIgnoredCodeTestHandler(t)

	links := map[string]string{
		"docs/logo.png": "../secret.png",
		"docs/env.txt":  "../.env",
	}
	for name, target := range links {
		if err := os.MkdirAll(filepath.Dir(filepath.Join(root, filepath.FromSlash(name))), 0o755); err != nil {
			t.Fatalf("mkdir: %v", err)
		}
		if err := os.Symlink(target, filepath.Join(root, filepath.FromSlash(name))); err != nil {
			t.Skipf("symlink not supported: %v", err)
		}
	}

	denied := []struct{ method, query string }{
		{"blob", "?path=docs/env.txt"},
		{"blob", "?path=docs/env.txt&include_ignored=1"},
		{"raw", "?path=docs/logo.png"},
		{"raw", "?path=docs/logo.png&include_ignored=1"},
	}
	for _, c := range denied {
		rec := callCodeAs(t, h, c.method, c.query, false, []string{"project.view"})
		if rec.Code != http.StatusForbidden {
			t.Errorf("%s %s: status = %d, want 403 (body=%s)", c.method, c.query, rec.Code, rec.Body.String())
			continue
		}
		env := decodeCode(t, rec)
		if env.Success || env.Error.Code != "PATH_NOT_ALLOWED" {
			t.Errorf("%s %s: error = %+v, want PATH_NOT_ALLOWED", c.method, c.query, env.Error)
		}
		if strings.Contains(rec.Body.String(), "TOKEN=secret") {
			t.Errorf("%s %s leaked ignored content: %s", c.method, c.query, rec.Body.String())
		}
	}

	// The listing must not advertise the links either.
	rec := callCodeAs(t, h, "tree", "?path=docs", false, []string{"project.view"})
	if rec.Code != http.StatusOK {
		t.Fatalf("tree: status = %d (body=%s)", rec.Code, rec.Body.String())
	}
	for _, e := range decodeCode(t, rec).Data.Entries {
		if e.Name == "logo.png" || e.Name == "env.txt" {
			t.Errorf("symlink to an ignored file leaked into the listing: %s", e.Path)
		}
	}
}

// The three new patterns must win over the existing `GET /api/projects/{id}`
// on a Go 1.22 ServeMux — the whole reason no route renaming was needed.
func TestProjectCodeRoutesAreMoreSpecific(t *testing.T) {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /api/projects/{id}", func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusTeapot)
	})
	for _, p := range []string{"tree", "blob", "raw"} {
		mux.HandleFunc("GET /api/projects/{id}/"+p, func(w http.ResponseWriter, _ *http.Request) {
			w.WriteHeader(http.StatusOK)
		})
	}
	for _, p := range []string{"tree", "blob", "raw"} {
		rec := httptest.NewRecorder()
		mux.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/api/projects/proj_x/"+p, nil))
		if rec.Code != http.StatusOK {
			t.Errorf("/api/projects/{id}/%s routed to status %d, want 200", p, rec.Code)
		}
	}
	rec := httptest.NewRecorder()
	mux.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/api/projects/proj_x", nil))
	if rec.Code != http.StatusTeapot {
		t.Errorf("GET /api/projects/{id} routed to status %d, want 418", rec.Code)
	}
}
