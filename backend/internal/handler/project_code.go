// project_code.go — GitHub-style read-only code / document browsing for a
// project's local working directory.
//
// Routes:
//
//	GET /api/projects/{id}/tree?path=<rel>[&include_ignored=1]  → directory listing
//	GET /api/projects/{id}/blob?path=<rel>                       → file content (JSON)
//	GET /api/projects/{id}/raw?path=<rel>                        → bitmap bytes (no envelope)
//
// Permission model: these are project-scoped endpoints, guarded by
// middleware.CurrentUser + ProjectService.CanAccess (via authorizeProject),
// exactly like handler/project.go and handler/project_claude_doc.go — NOT by
// RequirePermission("fs.browse"), which is the cross-project directory picker
// permission and is not granted to viewer.
//
// All path safety lives in project_code_fs.go; this file only authorizes,
// parses query parameters and maps sentinel errors to HTTP statuses.
package handler

import (
	"errors"
	"net/http"
	"os"
	"path/filepath"
	"strings"

	"github.com/novaworkbench/backend/internal/service"
)

// ProjectCodeHandler serves the project code browser.
type ProjectCodeHandler struct {
	projectSvc *service.ProjectService
}

// NewProjectCodeHandler builds the handler around the project service.
func NewProjectCodeHandler(svc *service.ProjectService) *ProjectCodeHandler {
	return &ProjectCodeHandler{projectSvc: svc}
}

// Tree lists one directory of the project.
func (h *ProjectCodeHandler) Tree(w http.ResponseWriter, r *http.Request) {
	p := authorizeProject(w, r, h.projectSvc)
	if p == nil {
		return
	}
	rel := r.URL.Query().Get("path") // empty = project root
	includeIgnored := r.URL.Query().Get("include_ignored") == "1"

	res, err := listTree(p.LocalPath, rel, includeIgnored)
	if err != nil {
		writeCodeFSError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, res)
}

// Blob returns one file's content, or a placeholder flag for binary /
// oversized files.
func (h *ProjectCodeHandler) Blob(w http.ResponseWriter, r *http.Request) {
	p := authorizeProject(w, r, h.projectSvc)
	if p == nil {
		return
	}
	rel := r.URL.Query().Get("path")

	res, err := readBlob(p.LocalPath, rel)
	if err != nil {
		writeCodeFSError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, res)
}

// Raw streams a bitmap referenced from a Markdown document. Only whitelisted
// raster formats are served (no SVG — see rawContentType). The success path
// deliberately bypasses the JSON envelope; errors still use writeError.
func (h *ProjectCodeHandler) Raw(w http.ResponseWriter, r *http.Request) {
	p := authorizeProject(w, r, h.projectSvc)
	if p == nil {
		return
	}
	rel := r.URL.Query().Get("path")

	full, err := resolveInRoot(p.LocalPath, rel)
	if err != nil {
		writeCodeFSError(w, err)
		return
	}
	st, err := os.Stat(full)
	if err != nil {
		writeCodeFSError(w, errPathNotFound)
		return
	}
	if !st.Mode().IsRegular() {
		writeCodeFSError(w, errNotRegularFile)
		return
	}
	if st.Size() > maxRawBytes {
		writeError(w, http.StatusBadRequest, "RAW_TOO_LARGE", "图片文件过大，无法预览。")
		return
	}
	name := filepath.Base(full)
	ct, ok := rawContentType(name)
	if !ok {
		writeError(w, http.StatusBadRequest, "UNSUPPORTED_RAW_TYPE", "该文件类型不支持直接预览。")
		return
	}

	f, err := os.Open(full)
	if err != nil {
		writeError(w, http.StatusInternalServerError, "READ_FAILED", err.Error())
		return
	}
	defer f.Close()

	w.Header().Set("Content-Type", ct)
	// Never let the browser sniff a different type out of the bytes.
	w.Header().Set("X-Content-Type-Options", "nosniff")
	w.Header().Set("Content-Disposition", `inline; filename="`+sanitizeFilename(name)+`"`)
	w.Header().Set("Cache-Control", "private, max-age=60")
	// ServeContent keeps the Content-Type we just set and adds Range support.
	http.ServeContent(w, r, name, st.ModTime(), f)
}

// sanitizeFilename strips the characters that would break a quoted
// Content-Disposition filename (or inject a header).
func sanitizeFilename(name string) string {
	var b strings.Builder
	for _, r := range name {
		if r == '"' || r == '\\' || r < 0x20 || r == 0x7f {
			continue
		}
		b.WriteRune(r)
	}
	out := b.String()
	if out == "" {
		return "file"
	}
	return out
}

// writeCodeFSError maps the filesystem sentinels to HTTP statuses. The
// PATH_NOT_FOUND wording points at the project settings page, mirroring
// FsHandler.GitBranches — a missing local_path is a configuration problem, not
// a transient failure.
func writeCodeFSError(w http.ResponseWriter, err error) {
	switch {
	case errors.Is(err, errPathNotAllowed):
		writeError(w, http.StatusForbidden, "PATH_NOT_ALLOWED", "禁止访问该路径。")
	case errors.Is(err, errPathNotFound), errors.Is(err, errRootMissing):
		writeError(w, http.StatusNotFound, "PATH_NOT_FOUND",
			"项目本地路径或文件不存在，请到 项目设置 → 本地路径 修正或重新导入仓库。")
	case errors.Is(err, errNotRegularFile):
		writeError(w, http.StatusBadRequest, "NOT_A_FILE", "该路径不是普通文件。")
	default:
		writeError(w, http.StatusInternalServerError, "READ_FAILED", err.Error())
	}
}
