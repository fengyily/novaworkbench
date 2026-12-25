// API_BASE defaults to empty (same-origin) so the embedded SPA works on
// any host without a build-time VITE_API_BASE override. When empty, every
// `api.*` call uses a relative path "/api/..." which the browser resolves
// against the page's own origin. In dev (vite serves the SPA on :5173 with
// /api proxied to :9527) this also works transparently. To point the UI
// at a different backend, set VITE_API_BASE=http://other-host:9527 at build
// time (vite inlines it).
import i18next from 'i18next';
import { createEventStream, type EventStream } from './stream';

export const API_BASE = import.meta.env.VITE_API_BASE || '';

// Display + persistence literal for "no specific model was selected for a
// stage" — mirrors backend handler.DefaultModelLabel. The backend treats it as
// "no model pinned in the --settings env block" (CLI default), and the UI
// normalizes it to the empty option. This is a PROTOCOL literal, not UI copy:
// it is round-tripped through the backend and compared with `===`, so it must
// stay in Chinese regardless of the UI language. Do NOT run it through i18n.
// i18n: protocol literal
export const DefaultModelLabel = '默认模型';

// Token storage for the bearer auth layer. login() stores the token here; the
// request wrapper reads it on every call. On 401 the wrapper clears it and
// redirects to /login.
const TOKEN_KEY = 'nova_token';
export function getToken(): string {
  return localStorage.getItem(TOKEN_KEY) || '';
}
export function setToken(token: string): void {
  localStorage.setItem(TOKEN_KEY, token);
}
export function clearToken(): void {
  localStorage.removeItem(TOKEN_KEY);
}

interface APIError {
  code: string;
  message: string;
  suggestion?: string;
}

interface APIResponse<T> {
  success: boolean;
  data?: T;
  error?: APIError;
}

// ApiError carries the structured envelope error so UI code can translate
// the stable `code` (see utils/errMsg.ts) instead of showing the raw server
// message. It still IS an Error whose `message` reads like the old thrown
// string ("CODE: message (suggestion)"), so any call site that never learned
// about ApiError keeps rendering exactly what it rendered before.
export class ApiError extends Error {
  readonly code: string;
  // detail is the server's raw message without the code prefix — used as the
  // fallback when a code has no translation.
  readonly detail: string;
  readonly suggestion?: string;

  constructor(code: string, message: string, suggestion?: string) {
    super(`${code}: ${message}${suggestion ? ` (${suggestion})` : ''}`);
    this.name = 'ApiError';
    this.code = code;
    this.detail = message;
    this.suggestion = suggestion;
  }
}

// authHeaders returns the bearer Authorization header when a session token is
// present. Use it for any raw fetch() that bypasses request<T> (streaming/SSE,
// job snapshots) so those calls authenticate too.
export function authHeaders(): Record<string, string> {
  const token = getToken();
  return token ? { Authorization: `Bearer ${token}` } : {};
}

// handleUnauthorized drops the stale token, bounces to /login, then throws so
// the caller stops. Shared by request<T> and authedFetch(). The thrown
// ApiError's code (UNAUTHENTICATED) is what the UI translates; the detail
// here is only the untranslated fallback.
function handleUnauthorized(): never {
  clearToken();
  if (location.pathname !== '/login') {
    location.replace('/login');
  }
  throw new ApiError('UNAUTHENTICATED', 'Not signed in or the session has expired');
}

// authedFetch wraps fetch() for call sites that need a raw Response (streaming
// SSE bodies, job snapshots) but must still send the bearer token and handle a
// 401 exactly like request<T> does.
export async function authedFetch(url: string, init?: RequestInit): Promise<Response> {
  const headers: Record<string, string> = {
    ...(init?.headers as Record<string, string> | undefined),
    ...authHeaders(),
  };
  const res = await fetch(url, { ...init, headers });
  if (res.status === 401) handleUnauthorized();
  return res;
}

async function request<T>(path: string, options?: RequestInit): Promise<T> {
  const url = `${API_BASE}${path}`;
  // For FormData bodies the browser sets `multipart/form-data; boundary=...`
  // itself — pre-stamping `Content-Type: application/json` would either be
  // overwritten (losing the boundary) or, on some runtimes, override the
  // generated boundary and break the upload entirely. Skip the default
  // Content-Type when the caller hands us a FormData instance.
  const isFormData = typeof FormData !== 'undefined' && options?.body instanceof FormData;
  const headers: Record<string, string> = isFormData
    ? { ...(options?.headers as Record<string, string> | undefined) }
    : {
        'Content-Type': 'application/json',
        ...(options?.headers as Record<string, string> | undefined),
      };

  // authedFetch injects the bearer token and throws (after clearing the token
  // + redirecting) on 401.
  const res = await authedFetch(url, { ...options, headers });

  // 204 carries no body. `res.json()` would throw a SyntaxError on the empty
  // payload, and the caller would report a failure for a request that
  // actually succeeded — the DELETE handlers that answer 204 (QA turn/thread,
  // attachments, reviews, agent servers, issue monitors) all fell into that
  // trap. Treat it as a successful empty result instead.
  if (res.status === 204) return undefined as T;

  const json: APIResponse<T> = await res.json();

  if (!json.success || json.error) {
    const err = json.error || { code: 'UNKNOWN', message: 'Unknown error' };
    throw new ApiError(err.code, err.message, err.suggestion);
  }

  return json.data as T;
}

export const api = {
  get: <T>(path: string) => request<T>(path),
  // init — optional extra RequestInit (e.g. an AbortSignal for a call that
  // may outlive the user's patience).
  post: <T>(path: string, body: unknown, init?: RequestInit) =>
    request<T>(path, { ...init, method: 'POST', body: JSON.stringify(body) }),
  put: <T>(path: string, body: unknown) =>
    request<T>(path, { method: 'PUT', body: JSON.stringify(body) }),
  patch: <T>(path: string, body: unknown) =>
    request<T>(path, { method: 'PATCH', body: JSON.stringify(body) }),
  delete: <T>(path: string) => request<T>(path, { method: 'DELETE' }),
  // Multipart upload helper. Body MUST be a FormData instance — do NOT
  // JSON.stringify it; the browser will set the proper Content-Type with the
  // boundary (see request() above).
  upload: <T>(path: string, formData: FormData) =>
    request<T>(path, { method: 'POST', body: formData }),
};

// API endpoints
export interface Project {
  id: string;
  name: string;
  local_path: string;
  remote_url: string;
  status: string;
  default_branch: string;
  project_type: string;
  claude_files: string;
  platform_type: string;
  platform_token_id: string;
  added_at: string;
  updated_at: string;
  last_scanned_at?: string;
  deleted_at?: string;
  deleted_dir?: number;
  description: string;
  description_manual: boolean;
  // Commit / PR language — detected by the scanner or pinned by the user.
  // Override wins when set; the effective value is resolved by callers via
  // ResolveCommitLang (helper in src/utils/commitLang.ts).
  commit_lang?: string;
  commit_lang_override?: string;
  commit_lang_source?: string;
  commit_lang_updated_at?: string;
  // Commit-message sourcing strategy. Mirrors model.CommitMode* in
  // backend/internal/model/project_commit_mode.go (script_only /
  // llm_only / script_first / llm_first). commit_script is the shell
  // snippet whose stdout becomes the commit message in script_* /
  // llm_first modes; "" in llm_only mode. Read by
  // ProjectDetail's commit-push strategy section + by
  // mergeApi.push / mergeApi.local at submit time.
  commit_mode?: string;
  commit_script?: string;
  // Commit/PR convention preset + free-text supplements, layered on top of
  // commit_lang_override above (that one says WHICH language, these say WHICH
  // format). Mirrors model/project_commit_style.go: none / conventional /
  // custom; the empty string is the never-configured state and renders to
  // "inject no convention at all" (legacy behaviour). commit_style_custom is
  // appended after the preset's sections, or used verbatim when preset=custom.
  // Read+written by ProjectDetail's 「提交风格」card.
  commit_style_preset?: string;
  commit_style_custom?: string;
  // Wizard pre-stage repo sync: stamped by the backend the moment it clones
  // or fetches origin before architect-design runs. sync_status reflects the
  // last attempt (idle = never synced, ok = last sync succeeded, error =
  // last sync failed and the wizard continued with the local snapshot).
  // frontend surfaces it on the ProjectDetail overview and as a non-blocking
  // 24h stale hint on the architect entry.
  last_synced_at?: string;
  last_synced_commit?: string;
  sync_status?: 'idle' | 'ok' | 'error';
  // Requirement / issue / idea counts, derived server-side from the
  // requirements table and bucketed by kind: 'requirement' → requirement_count,
  // 'issue' → issue_count, 'idea' → idea_count. An empty kind (legacy row)
  // counts as 'requirement'; the 'wiki' kind counts in none of the three;
  // status is not filtered, so archived requirements still count. The old
  // implementation read three never-written denormalized columns on projects,
  // so they always rendered 0.
  requirement_count?: number;
  issue_count?: number;
  idea_count?: number;
  // Per-user star, derived server-side from project_stars for the logged-in
  // user — NOT a column on projects. Only populated by the list endpoints
  // (GET /api/projects, GET /api/dashboard); single-project reads omit it.
  starred?: boolean;
}

export interface DashboardData {
  total_projects: number;
  active_requirements: number;
  pending_reviews: number;
  weekly_commits: number;
  projects: Project[];
  recent_activity: { project_name: string; project_id: string; action: string; detail: string; timestamp: string }[];
}

// LocalGitChild is one git repository found directly under a probed
// directory (immediate children only — the server never recurses).
export interface LocalGitChild {
  path: string;
  name: string;
}

// LocalPathProbe is the read-only inspection of a local path performed by
// GET /api/projects/probe-local. It tells the add-project page whether the
// path holds a git repository, which remote it points at, which branch the
// remote HEAD tracks, and whether the path was already registered.
export interface LocalPathProbe {
  path: string;
  exists: boolean;
  is_dir: boolean;
  is_git: boolean;
  name: string;
  origin_url: string;
  default_branch: string;
  already_added: boolean;
  git_children: LocalGitChild[];
}

export const projectsApi = {
  list: () => api.get<Project[]>('/api/projects'),
  get: (id: string) => api.get<Project>(`/api/projects/${id}`),
  add: (req: {
    local_path?: string;
    remote_url?: string;
    init_git?: boolean;
    branch?: string;
    platform_type?: string;
    platform_token_id?: string;
  }) => api.post<Project>('/api/projects', {
    local_path: req.local_path || '',
    remote_url: req.remote_url || '',
    init_git: req.init_git || false,
    branch: req.branch || '',
    platform_type: req.platform_type || '',
    platform_token_id: req.platform_token_id || '',
  }),
  // Read-only inspection of a local path for the add-project page: is it a
  // git repository, which remote does it point at, which branch does the
  // remote HEAD track, and was it already registered? The server never
  // clones, inits or writes anything while probing.
  probeLocal: (path: string) =>
    api.get<LocalPathProbe>(`/api/projects/probe-local?path=${encodeURIComponent(path)}`),
  // Soft-delete the project record. When delete_dir is true the local
  // directory is physically removed too (reclaimable later via restore).
  remove: (id: string, opts?: { delete_dir?: boolean }) =>
    api.delete<{ id: string; dir_deleted: boolean }>(
      `/api/projects/${id}?delete_dir=${opts?.delete_dir ? 'true' : 'false'}`,
    ),
  trash: () => api.get<Project[]>('/api/projects/trash'),
  restore: (id: string) => api.post<Project>(`/api/projects/${id}/restore`, {}),
  // Permanently delete a soft-deleted project. Refuses on active rows
  // (the backend returns NOT_IN_TRASH); pair with projectsApi.remove to
  // first soft-delete then purge.
  purge: (id: string) => api.delete<{ id: string; status: string }>(`/api/projects/${id}/purge`),
  updatePlatform: (id: string, platform_type: string, platform_token_id: string) =>
    api.patch<Project>(`/api/projects/${id}/platform`, { platform_type, platform_token_id }),
  // Edit the project name / remote URL / type / local path / default branch.
  // All five fields are optional — omit any field to leave it unchanged.
  // The backend rejects blank name/path with 400 INVALID_NAME /
  // INVALID_LOCAL_PATH and a duplicate path with 409 DUPLICATE_LOCAL_PATH.
  // default_branch is the project's configured main branch (e.g. "main" /
  // "master" / "develop"); the wizard pipeline falls back to "main" when
  // blank, so passing "" is a valid way to reset to the legacy default.
  updateBasicInfo: (id: string, data: { name?: string; remote_url?: string; project_type?: string; local_path?: string; default_branch?: string }) =>
    api.patch<Project>(`/api/projects/${id}`, data),
  // Save a manually-edited description; locks it from auto-regeneration.
  updateDescription: (id: string, description: string) =>
    api.put<Project>(`/api/projects/${id}/description`, { description }),
  // Clear the manual lock and regenerate the AI summary from CLAUDE.md on demand.
  regenerateDescription: (id: string) =>
    api.post<Project>(`/api/projects/${id}/description/regenerate`, {}),
  // One-shot: generate a description for every project that lacks one.
  backfillDescriptions: () =>
    api.post<{ updated: number; skipped: number; failed: number }>(
      '/api/projects/descriptions/backfill', {},
    ),
  // Pin a project-wide language override that the wizard pipeline uses when
  // generating commit messages, push summaries, and PR titles/bodies. Pass
  // override="" to clear the pin and revert to the auto-detected value.
  // Backend rejects any other string with 400 INVALID_OVERRIDE; the server
  // returns the refreshed Project row so callers can update local state.
  setCommitLangOverride: (projectId: string, override: string) =>
    api.put<Project>(`/api/projects/${projectId}/commit-lang-override`, { override }),
  // Pull origin/<default_branch> into the local repo and refresh the sync
  // badge. Returns the updated Project row (with refreshed sync_status /
  // last_synced_at / last_synced_commit); on fetch failure sync_status='error'
  // is still stamped so the badge reflects reality. Pair with the manual
  // "立即同步" button in ProjectDetail overview.
  syncNow: (id: string) => api.post<Project>(`/api/projects/${id}/sync`, {}),
  // Toggle the per-user star. Starred projects are pinned into the
  // "⭐ 星标项目" block above the paginated project list (and sort first on
  // the dashboard). Returns {id, starred} so the caller can reconcile the
  // optimistic local state.
  setStar: (id: string, starred: boolean) =>
    api.put<{ id: string; starred: boolean }>(`/api/projects/${id}/star`, { starred }),
  // Pick the project's commit-push sourcing strategy used by the
  // "完成开发 → 提交推送" pipeline. mode ∈ script_only | llm_only |
  // script_first | llm_first; script is the shell snippet whose stdout
  // becomes the commit message in script_only / script_first / llm_first
  // modes (pass "" when mode=llm_only). Backend rejects invalid mode with
  // 400 INVALID_MODE and missing script when mode requires it with 400
  // INVALID_SCRIPT. The server returns the refreshed Project row so callers
  // can update local state.
  setCommitPushConfig: (projectId: string, mode: string, script: string) =>
    api.put<Project>(`/api/projects/${projectId}/commit-push-config`, { mode, script }),
  // Save the whole 「提交风格」 card in one PUT: the language pin, the
  // convention preset, and the free-text supplements. They are written
  // together because the prompt builders read them as a combination —
  // three separate calls would leave a window where the language is saved
  // but the convention isn't (or vice versa).
  //
  // preset: none | conventional | custom ("" is normalised to "none").
  // Backend rejects an unknown preset with 400 INVALID_COMMIT_STYLE, a
  // missing supplement text when preset=custom with 400 INVALID_COMMIT_STYLE,
  // and anything over 4000 characters likewise. Returns the refreshed
  // Project row so callers can update local state in one shot.
  setCommitStyle: (projectId: string, lang: string, preset: string, custom: string) =>
    api.put<Project>(`/api/projects/${projectId}/commit-style`, {
      lang, preset, custom,
    }),
  // Render (without saving) the convention block the server would inject for
  // this (preset, custom, lang) triple. Pure function server-side — the
  // overview card calls it on a debounce so the preview can't drift from
  // what actually reaches the prompt.
  previewCommitStyle: (preset: string, custom: string, lang: string) =>
    api.post<CommitStylePreview>('/api/projects/commit-style/preview', {
      preset, custom, lang,
    }),
};

// CommitStylePreview is one rendered convention block. Each field is the
// exact text that would be injected for that channel (or "" when the project
// has no preset). example is display-only — it never reaches a prompt.
export interface CommitStylePreview {
  example: string;
  commit: string;
  pr_title: string;
  pr_body: string;
}

export const dashboardApi = {
  get: () => api.get<DashboardData>('/api/dashboard'),
};

export interface FsItems {
  current: string;
  items: { name: string; path: string; is_dir: boolean; is_git: boolean; size: number }[];
  breadcrumb: { name: string; path: string; is_dir: boolean }[];
}

export interface FsBranchesResponse {
  branches: string[];
  fetch_warning?: string;
}

export const fsApi = {
  listDir: (path: string) => api.get<FsItems>(`/api/fs/ls?path=${encodeURIComponent(path)}`),
  validate: (path: string) => api.get<any>(`/api/fs/validate?path=${encodeURIComponent(path)}`),
  gitBranches: (opts: { path: string; refresh?: boolean }) => {
    const qs = new URLSearchParams({ path: opts.path });
    if (opts.refresh) qs.set('refresh', '1');
    return api.get<FsBranchesResponse>(`/api/fs/git-branches?${qs.toString()}`);
  },
};

// Memories
export interface Memory {
  id: string; project_id: string; type: string; title: string; content: string;
  source: string; file_path: string; tags: string; created_at: string; updated_at: string;
  valid_until?: string;
}
export interface MemoriesList { items: Memory[]; total: number; }

export const memoriesApi = {
  list: (params?: { project_id?: string; type?: string; search?: string; limit?: number; offset?: number }) => {
    const q = new URLSearchParams();
    Object.entries(params || {}).forEach(([k, v]) => { if (v) q.set(k, String(v)); });
    return api.get<MemoriesList>(`/api/memories?${q.toString()}`);
  },
  create: (data: { project_id: string; type: string; title: string; content: string; tags: string }) =>
    api.post<Memory>('/api/memories', data),
  update: (id: string, data: Partial<Memory>) => api.put<Memory>(`/api/memories/${id}`, data),
  delete: (id: string) => api.delete<{ status: string }>(`/api/memories/${id}`),
};

// Knowledge
export interface KnowledgeItem {
  id: string; project_id: string; title: string; content: string; category: string;
  source_type: string; source_ref: string; is_reviewed: boolean; is_approved: boolean;
  created_at: string; updated_at: string;
}
export interface KnowledgeList { items: KnowledgeItem[]; total: number; }

export const knowledgeApi = {
  list: (params?: { project_id?: string; category?: string; source_type?: string; search?: string; limit?: number; offset?: number }) => {
    const q = new URLSearchParams();
    Object.entries(params || {}).forEach(([k, v]) => { if (v) q.set(k, String(v)); });
    return api.get<KnowledgeList>(`/api/knowledge?${q.toString()}`);
  },
  search: (q: string, project_id?: string) =>
    api.get<KnowledgeItem[]>(`/api/knowledge/search?q=${encodeURIComponent(q)}${project_id ? '&project_id=' + project_id : ''}`),
  get: (id: string) => api.get<KnowledgeItem>(`/api/knowledge/${id}`),
  create: (data: { project_id: string; title: string; content: string; category: string; source_type?: string; source_ref?: string }) =>
    api.post<KnowledgeItem>('/api/knowledge', data),
  update: (id: string, data: Partial<KnowledgeItem>) => api.put<KnowledgeItem>(`/api/knowledge/${id}`, data),
  delete: (id: string) => api.delete<{ status: string }>(`/api/knowledge/${id}`),
  listForReview: (project_id?: string) =>
    api.get<KnowledgeItem[]>(`/api/knowledge/review/list${project_id ? '?project_id=' + project_id : ''}`),
  batchReview: (ids: string[], action: string) =>
    api.post<{ status: string }>('/api/knowledge/review/batch', { ids, action }),

  // AI-generated Mermaid diagram. Single endpoint with three modes:
  //   1. generateDiagramPreview — preview-only (LLM call, no DB write).
  //   2. generateDiagram({ ...mermaid_override }) — save with hand-edited
  //      mermaid source (no second LLM call).
  //   3. generateDiagram({ ...without override }) — LLM + persist in one
  //      round-trip; the upsert identity is sha256(project + "|" + input
  //      + "|" + override).
  // All three return the same { id, title, kind, mermaid, description,
  // created_at? } shape; preview sets id="" + skips created_at.
  generateDiagramPreview: (data: { project_id: string; input: string; kind?: string }) =>
    api.post<GenerateDiagramResult>('/api/knowledge/generate-diagram', { ...data, preview_only: true }),
  generateDiagram: (data: { project_id: string; input: string; kind?: string; force_overwrite_mermaid?: string }) =>
    api.post<GenerateDiagramResult>('/api/knowledge/generate-diagram', {
      project_id: data.project_id,
      input: data.input,
      kind: data.kind,
      mermaid_override: data.force_overwrite_mermaid || undefined,
    }),
  extractDiagrams: (data: { project_id: string; requirement_id: string; blocks: Array<{ mermaid: string; title?: string }> }) =>
    api.post<{ ids: string[] }>('/api/knowledge/extract-diagrams', data),
  // Upload a PDF to the knowledge base. Backend route is
  // POST /api/knowledge/upload-pdf (multipart/form-data; fields: `file` =
  // the PDF, `project_id` = the target project). On success the backend
  // returns 201 with the new KnowledgeItem JSON.
  uploadPdf: (projectId: string, file: File) => {
    const fd = new FormData();
    fd.append('project_id', projectId);
    fd.append('file', file);
    return api.upload<KnowledgeItem>('/api/knowledge/upload-pdf', fd);
  },
};

export interface GenerateDiagramResult {
  id: string;
  title: string;
  kind: string;
  mermaid: string;
  description: string;
  created_at?: string;
}

// Scanner
export interface ScanResult {
  project_id: string; project_type: string; claude_files: string[];
  knowledge_new: number; knowledge_updated: number; files_scanned: number; duration: string;
}
export const scannerApi = {
  scan: (projectId: string) => api.post<ScanResult>(`/api/projects/${projectId}/scan`, {}),
};

// Attachments — files the user uploads alongside an *owner* so the AI can
// ground its work on real evidence (logs, screenshots, repro packages,
// design docs). Two owner kinds exist today:
//   'requirements'  — the wizard's three role-gated stages read them
//   'code-reviews'  — a branch Review session reads them as the evidence for
//                     "修改目标是否达成"
// Files are kept in ~/.novaworkbench/attachments/<owner_id>/ on the backend
// (the req_ / crv_ id prefixes keep the two spaces apart); metadata lives in
// requirement_attachments / code_review_attachments respectively. The
// (owner, sha256) unique pair on the server means re-uploading the same bytes
// reuses the same row — treat identical content as idempotent.
export type AttachmentResource = 'requirements' | 'code-reviews' | 'cross-requirements';

export interface Attachment {
  id: string;
  owner_id: string;              // req_* or crv_*
  filename: string;
  stored_path: string;
  mime_type: string;
  size_bytes: number;
  sha256: string;
  description: string;
  manifest_text?: string;        // populated for archives (zip via stdlib, tar as hint)
  uploaded_by: string;
  uploaded_at: string;           // ISO 8601
}

// Every method takes (resource, ownerId): the backend mounts one and the
// same handler under both /api/requirements/{id}/attachments and
// /api/code-reviews/{id}/attachments, so the only difference is the path
// segment.
export const attachmentsApi = {
  // Returns [] when the owner has no attachments (never null).
  list: (resource: AttachmentResource, ownerId: string) =>
    api.get<Attachment[]>(`/api/${resource}/${ownerId}/attachments`),

  // Multipart upload: field "file" = the blob; field "description" = optional
  // user annotation (≤ 500 chars; trimmed). The server caps each file at
  // service.MaxAttachmentSize (currently 2 GB) — large enough for log dumps
  // and zip bundles, small enough to keep the DoS surface bounded.
  upload: (resource: AttachmentResource, ownerId: string, file: File, description?: string) => {
    const fd = new FormData();
    fd.append('file', file);
    if (description) fd.append('description', description);
    return api.upload<Attachment>(`/api/${resource}/${ownerId}/attachments`, fd);
  },

  // Returns a same-origin URL the browser can fetch directly. Avoids
  // round-tripping the bytes through React state for the simple "download"
  // case. The Content-Disposition header carries the original filename.
  downloadUrl: (resource: AttachmentResource, ownerId: string, attId: string) =>
    `${API_BASE}/api/${resource}/${ownerId}/attachments/${attId}/content`,

  // Edit the user-written annotation only. Returns the post-update row.
  updateDescription: (resource: AttachmentResource, ownerId: string, attId: string, description: string) =>
    api.put<Attachment>(`/api/${resource}/${ownerId}/attachments/${attId}`,
      { description }),

  // Row + on-disk file deletion. 204 on success, 404 if the row doesn't
  // belong to this owner.
  delete: (resource: AttachmentResource, ownerId: string, attId: string) =>
    api.delete<{ status: string }>(`/api/${resource}/${ownerId}/attachments/${attId}`),
};

// A directory the user authorized Claude to read for one requirement. The
// server normalizes the path (tilde expansion, absolute + clean), so `path`
// here is always the resolved absolute path — the same string the claude
// CLI receives as `--add-dir` and the prompt shows. The server does NOT
// check that the path exists: the claude session may run on an Agent
// server, where the path resolves differently (see below).
export interface RequirementDir {
  id: string;
  requirement_id: string;
  path: string;
  label: string;
  added_by: string;
  added_at: string;           // ISO 8601
  /** Synthetic row: this directory is auto-authorized on every claude run
   *  (the requirement's attachment directory) and cannot be revoked here. */
  auto?: boolean;
  /** Why the auto row exists — currently only "attachment". */
  reason?: string;
}

// Granted directories for a requirement. Unlike attachments these are NOT
// uploaded — the directory stays where it is on disk and the backend hands
// the path to the claude CLI as `--add-dir`, which is what lets a plan-mode
// stage read it without a permission decision nobody is there to make.
//
// The path is interpreted on the machine that runs claude: for a local run
// that's this host; for an Agent-server run it's the agent host.
export const requirementDirsApi = {
  // Returns [] when the requirement has no grants (never null). Each row
  // carries `exists_locally`: whether the directory is present on THIS
  // host. It says nothing about the agent host — a grant missing here may
  // still be exactly what a remote run needs.
  list: (requirementId: string) =>
    api.get<RequirementDir[]>(`/api/requirements/${requirementId}/dirs`),

  // Grant a directory. `path` may be absolute or start with "~/" — the
  // server expands and normalizes it. The path is NOT validated against
  // the local filesystem (the claude session may run elsewhere); only the
  // filesystem root is rejected.
  add: (requirementId: string, path: string, label?: string) =>
    api.post<RequirementDir>(`/api/requirements/${requirementId}/dirs`, {
      path,
      label: label ?? '',
    }),

  // Revoke a grant. 204 on success, 404 if the row doesn't belong to this
  // requirement.
  delete: (requirementId: string, dirId: string) =>
    api.delete<{ status: string }>(`/api/requirements/${requirementId}/dirs/${dirId}`),
};

// Sub-tasks: manually-triggered child agents that fork a requirement's main
// session (coding_session_id). Shown in the developer stage's SubTaskPanel.
// The status field mirrors JobStore job status (pending/running/done/error);
// `artifact` holds the final Markdown report and survives JobStore eviction.
export type SubTaskStatus = 'pending' | 'running' | 'done' | 'error' | 'stopped';

export interface SubTask {
  id: string;
  requirement_id: string;
  title: string;
  prompt: string;
  status: SubTaskStatus;
  session_id: string;
  source_session_id: string;
  job_id: string;
  artifact: string;
  model: string;
  /**
   * OS pid of the claude child this row currently owns (0 = nothing running).
   *
   * Shown on the sub-task card so the user can answer "is there really a
   * second agent running?" without leaving the UI — the reported symptom was
   * an agent that kept answering while the card already said "error".
   */
  child_pid?: number;
  /**
   * The directory this row's claude child writes into.
   *
   * Two sub-tasks showing the SAME work_dir are two agents editing the same
   * files; the card renders it so that is visible at a glance.
   */
  work_dir?: string;
  /**
   * Reasoning-effort tier (claude CLI --effort) this child actually ran at.
   * Empty on legacy rows written before the column existed. Audit trail
   * only — the tier a NEW run uses comes from the composer's picker (or
   * the configured stage default), never from this column.
   */
  effort?: string;
  // claude_configs row this child was actually dispatched against (inherited
  // from the parent requirement's developer stage, picked in the composer, or
  // resolved from the model). Empty on legacy rows written before the column
  // existed. Paired with `model` it records which gateway+model pair the
  // sub-task inherited from the main task.
  claude_config_id?: string;
  // Terminal token usage as recorded on Finish (zero until then). The
  // header badge combines these into a single "12.4k↓ / 3.1k↑" readout
  // without a second token_usage SELECT, so the badge stays cheap to
  // render for every visible card.
  input_tokens: number;
  output_tokens: number;
  cache_creation_tokens: number;
  cache_read_tokens: number;
  // Resolved cost in cents (USD-equivalent of the platform's currency).
  // Zero when the active claude config has no unit price for the model
  // yet — the badge then hides the cost cell entirely.
  cost_cents: number;
  // Wall-clock duration from MarkRunning → Finish. Zero while running;
  // the SubTaskCard renders a live ticker (every second) until then.
  duration_seconds: number;
  created_at: string;
  updated_at: string;
  completed_at?: string;
  // Wall-clock instant the row FIRST transitioned pending → running, written
  // by the backend's MarkRunning / ClaimNextPending via COALESCE so re-runs
  // (manual 继续开发 / auto-retry) keep the original first-start stamp.
  // Drives the live ticker across navigations: liveSeconds is initialized to
  // floor((now - started_at) / 1000) so a page refresh on a long-running
  // sub-task resumes at the true elapsed count rather than restarting from 0.
  // NULL on legacy rows (running before the column shipped) — UI falls back
  // to created_at so those cards render identically pre- and post-upgrade.
  started_at?: string;
  // Orchestration batch membership (restartable orchestration redesign).
  // batch_id is the parent orchestration_batches.id for auto-dispatched children;
  // empty for both manually-created sub-tasks AND legacy rows predating the
  // source column. batch_seq is the 1-based dispatch order within the batch.
  batch_id?: string;
  batch_seq?: number;
  // Provenance marker: 'auto' = tryAutoOrchestrate 派发；'manual' = 手动创建；
  // 'push_pr' = 「推送并发起 PR」子任务(MergeHandler.Push 或自动 shell 路径)。
  // 只读字段，后端写入后前端仅展示，不修改。向后兼容：旧后端不返回此字段时为 undefined。
  source?: 'manual' | 'auto' | 'push_pr';
  // Execution environment for this sub-task: '' (or undefined on legacy
  // backends) = 本地; a non-empty agent_servers.id = runs on that Agent
  // Server. agent_server_name is the resolved display name (join, read-only).
  // This is the RAW column value — it records whether the user overrode the
  // default (see the composer's "已覆盖默认" hint), NOT where the sub-task
  // will actually run.
  agent_server_id?: string;
  agent_server_name?: string;
  // Resolved at read time by the server (attachEffectiveEnv): the environment
  // this sub-task will ACTUALLY run in. It already carries the legacy-NULL
  // fallback (a row created before the column existed inherits the parent
  // requirement's agent_server_id), while an explicit 本地 choice stays empty.
  // 服务端解析后的生效环境，已是最终值，前端不要再自行回退 — render the badge and
  // derive Stop availability from THESE fields, not from agent_server_id.
  effective_agent_server_id?: string;
  effective_agent_server_name?: string;
  // Session-mode picked at manual create time:
  //   'fork'         — inherit parent coding session via --fork-session
  //                    (default; omitted from the badge so happy-path
  //                    cards stay clean).
  //   'with_context' — new session with buildParentContext() injected.
  //   'bare'         — new session, no context, no role system prompt.
  // The frontend uses the value to render the per-card badge chips
  // ('带上下文' / '裸 claude'). Older backends that predate the column
  // return undefined here — treat as 'fork'.
  session_mode?: 'fork' | 'with_context' | 'bare';
  // How many times the backend has AUTOMATICALLY re-done this sub-task after a
  // failure (only auto-orchestrated children, only when 设置 → 子任务 →
  // 失败自动重做 is on). Manual 重做 / 继续 never bump it. Undefined on older
  // backends — the card hides the badge then.
  retry_count?: number;
  // Tree-form lineage marker: the id of the sub_task this row descends from,
  // set on rows produced by Adjust (the user's 追加调整). 重做 / 继续 re-arm
  // the clicked row in place and therefore never add a child. Empty on root
  // rows (manually-created sub-tasks and auto-orchestrated children) — the
  // SubTaskPanel uses this field to group rows into a parent → children tree
  // with the empty string as the root key. Undefined on older backends — the
  // panel treats them as roots.
  parent_subtask_id?: string;
  // v0.5.x: 三阶段（理解 / 实施 / 小结）输出。仅手动触发路径（source 为
  // 'manual' 或 ''）会产生非空内容；auto / push_pr 行永远是空串且
  // phase_emitted=false —— SubTaskCard 据此决定是否渲染三段折叠区。三个内容
  // 字段与后端 sub_tasks.phase_understanding/implementation/summary 列一一对应。
  phase_understanding?: string;
  phase_implementation?: string;
  phase_summary?: string;
  // phase_emitted 是前端唯一判定「是否走三段路径」的开关；老后端不返回时为
  // undefined（falsy），卡片沿用旧的 artifact 渲染，体验与改动前一致。
  phase_emitted?: boolean;
  // v0.5.x: 报告详略。手动子任务在创建时由用户/启发式选定（auto/brief/full），
  // SubTaskRunner 在 dispatch 时把 auto 解析为 brief 或 full 并写回行，所以
  // 这里读到的总是「实际生效的」值。auto 永远不会被前端看到（后端写回时已
  // 替换成 brief 或 full）。undefined = 老后端或非手动行，按 brief 不渲染
  // 三段区即可——配合 !phase_emitted 已覆盖。
  report_mode?: 'auto' | 'brief' | 'full';
  // What KIND of work this row does: 'code' (the default — an ordinary
  // implementation sub-task) or 'review' (a requirement-level Review round).
  // Older backends omit the field; the panel then treats the row as 'code',
  // so nothing changes for them.
  task_kind?: 'code' | 'review';
  // The code_reviews.id this row produced (only set on task_kind='review'
  // rows). That table is the authoritative report; this field is just the
  // pointer the sub-task card uses to fetch its own report.
  review_id?: string;
  // The regression round of a Review sub-task (1 for the first round, +1 per
  // re-check). Fix sub-tasks stay at 0, so the round chain is made of Review
  // nodes only.
  review_round?: number;
  // Execution mode of this sub-task:
  //   'auto' (default, and what every pre-existing row carries): implement
  //   the sub-task and write the code to disk.
  //   'plan': read-only exploration that produced a Markdown implementation
  //   plan (fetched lazily from GET .../plan). The user converts the row to
  //   'auto' to run the implementation phase.
  // undefined on older backends — treat it as 'auto'.
  mode?: 'auto' | 'plan';
  // Whether this row carries a saved implementation plan (the plan-mode
  // phase produced one). The plan section stays visible above the
  // implementation report — the row's `mode` flips to 'auto' once the user
  // approves the plan, so this flag is what says "there is a plan to show".
  // undefined on older backends → falsy → the card renders as before.
  has_plan?: boolean;
}

// 需求级 Review 的一轮。GET /api/requirements/{id}/reviews 的元素类型。
//
// 它是 code_reviews 行的扁平投影：需求页用它渲染轮次链，完整报告另外从
// GET /api/code-reviews/{rid} 取。
export interface ReviewRound {
  review_id: string;
  sub_task_id: string;
  review_round: number;
  status: 'draft' | 'running' | 'done' | 'error';
  // 'pass' (no P0/P1 left) / 'fail' (P0 or P1 outstanding) / 'pending' (still
  // running) / 'error' (the run failed). Computed by the backend from the
  // counts — the frontend never derives a second source of truth.
  verdict: 'pass' | 'fail' | 'pending' | 'error';
  p0_count: number;
  p1_count: number;
  p3_count: number;
  goal_met: string;
  title: string;
  model: string;
  role_key: string;
  /**
   * The auto-iteration chain this round belongs to.
   *
   * `auto_iterate_state` is '' for an ordinary, purely manual Review — the
   * backend never joins a review into a chain the user did not ask for.
   * Otherwise it is 'current' (the chain's tip), 'advanced' (handed over to
   * the next round), 'converged' (P0/P1 cleared) or 'stopped' (the chain
   * ended — `auto_iterate_note` says why).
   */
  auto_iterate_rounds?: number;
  auto_iterate_state?: string;
  auto_iterate_note?: string;
  created_at: string;
  finished_at?: string;
}

export const subTasksApi = {
  // Start a child agent. Returns the JobStore job_id (for SSE stream) and
  // the sub_task_id (for refetch / list updates).
  //
  // Session mode (mutually exclusive in the UI but the backend tolerates
  // both — `bare` wins if both are set):
  //   - freshSession: opts into the 「带上下文（新会话）」 mode. The backend
  //     skips --resume, mints a new claude session id, and prepends a
  //     ## 父任务上下文 block (requirement title / design / recent turns /
  //     sibling digests) so the new session can answer the instruction
  //     without the parent's JSONL.
  //   - bare: opts into the 「新会话（裸 claude）」 mode. The backend skips
  //     --resume AND skips the role system prompt — claude runs with its
  //     built-in defaults only.
  //   - default (both false): the legacy --fork-session path that
  //     inherits the parent coding session.
  // agent_server_id selects the execution environment. Omit the field to
  // inherit the parent requirement's environment (default); pass '' to force
  // 本地, or an agent_servers.id to run on that server.
  create: (
    requirementId: string,
    data: { prompt: string; title?: string; model?: string; claude_config_id?: string; freshSession?: boolean; bare?: boolean; agent_server_id?: string; report_mode?: 'auto' | 'brief' | 'full'; effort?: string; mode?: 'auto' | 'plan' },
  ) => api.post<{ job_id: string; sub_task_id: string }>(`/api/requirements/${requirementId}/sub-tasks`, data),
  // List all sub-tasks for a requirement (oldest first).
  list: (requirementId: string) =>
    api.get<SubTask[]>(`/api/requirements/${requirementId}/sub-tasks`),
  // Manual re-split: resumes the coding session with the
  // decomposition trigger and runs the same parse+dispatch pipeline as
  // StartCoding's auto-orchestrate. Returns a job_id — subscribe to
  // /api/wizard/jobs/{job_id}/stream for the main agent's progress; the
  // dispatched children appear in the sub-tasks list afterwards.
  // 409 when a child is still running.
  reOrchestrate: (requirementId: string, data?: { model?: string; claude_config_id?: string; effort?: string }) =>
    api.post<{ job_id: string }>(`/api/requirements/${requirementId}/re-orchestrate`, data ?? {}),
  // Fetch one sub-task (incl. artifact Markdown). 404 when the id doesn't
  // belong to the requirement.
  get: (requirementId: string, subTaskId: string) =>
    api.get<SubTask>(`/api/requirements/${requirementId}/sub-tasks/${subTaskId}`),
  // Model reasoning captured for a manual sub-task. Fetched lazily (never part
  // of list/get); content is '' when nothing was recorded.
  getThinking: (requirementId: string, subTaskId: string) =>
    api.get<{ content: string }>(`/api/requirements/${requirementId}/sub-tasks/${subTaskId}/thinking`),
  // The implementation plan produced by a plan-mode sub-task. Fetched
  // lazily (never part of list/get); content is '' when nothing was recorded.
  getPlan: (requirementId: string, subTaskId: string) =>
    api.get<{ content: string }>(`/api/requirements/${requirementId}/sub-tasks/${subTaskId}/plan`),
  // Convert a finished plan-mode sub-task into the implementation phase
  // (in place — same sub_task_id) and start it. 409 when the row is not a
  // finished plan-mode sub-task.
  startDev: (requirementId: string, subTaskId: string, data: { model?: string; effort?: string } = {}) =>
    api.post<{ job_id: string; sub_task_id: string }>(
      `/api/requirements/${requirementId}/sub-tasks/${subTaskId}/start-dev`,
      data,
    ),
  // Append a follow-up instruction to an existing sub-task. Resumes the
  // parent's claude session via --fork-session so the child inherits the
  // parent's prior edits + transcript. Returns a new job_id/sub_task_id
  // (the adjustment itself is a new sub-task row).
  adjust: (requirementId: string, subTaskId: string, data: { prompt: string; model?: string; effort?: string }) =>
    api.post<{ job_id: string; sub_task_id: string }>(
      `/api/requirements/${requirementId}/sub-tasks/${subTaskId}/adjust`,
      data,
    ),
  // Redo a failed sub-task IN PLACE: re-runs the SAME prompt on the same
  // sub_tasks row (no new row created), forking the requirement's main
  // coding_session_id with a brand-new claude session id, optionally with
  // a different model. reused_session is always true on the redo path
  // (the row survives; the session does not).
  redo: (requirementId: string, subTaskId: string, data: { model?: string; effort?: string }) =>
    api.post<{ job_id: string; sub_task_id: string; reused_session: boolean }>(
      `/api/requirements/${requirementId}/sub-tasks/${subTaskId}/redo`,
      data,
    ),
  // Continue a sub-task IN PLACE on its existing claude session via
  // --resume (no fork). Reused for both 'error' and 'stopped' rows; the
  // original artifact is preserved until the new result lands. Returns
  // reused_session=false (the existing session is reused end-to-end).
  continue: (requirementId: string, subTaskId: string, data: { model?: string; effort?: string } = {}) =>
    api.post<{ job_id: string; sub_task_id: string; reused_session: boolean }>(
      `/api/requirements/${requirementId}/sub-tasks/${subTaskId}/continue`,
      data,
    ),
  // Stop a running sub-task: triggers a SIGTERM (5s → SIGKILL fallback)
  // on the underlying claude process and flips the row to status='stopped'
  // with a "⏹ 用户中止" artifact prefix. Returns immediately with
  // {status: "stopping", ...}; the actual state flip surfaces via the
  // SSE job_done frame.
  stop: (requirementId: string, subTaskId: string) =>
    api.post<{ status: 'stopping'; sub_task_id: string; job_id: string }>(
      `/api/requirements/${requirementId}/sub-tasks/${subTaskId}/stop`,
      {},
    ),
  // Delete a FAILED sub-task and its descendant subtree. The backend also
  // removes each row's on-disk claude session JSONL (best-effort, local +
  // remote agent-server). Returns the full set of removed ids so the caller
  // can prune the list optimistically. 409 NOT_ERROR when the row isn't
  // failed; 409 HAS_ACTIVE when a descendant is still running/pending.
  delete: (requirementId: string, subTaskId: string) =>
    api.delete<{ status: string; deleted_ids: string[] }>(
      `/api/requirements/${requirementId}/sub-tasks/${subTaskId}`,
    ),
  // Auto-orchestrate: ask the developer main agent to decompose + dispatch.
  // Returns the main-agent's reply (sentinel-stripped) + ids of the
  // children it just spawned. Each child's progress streams via the
  // existing /api/wizard/jobs/{jobId}/stream endpoint (use those job_ids
  // on the response to subscribe). The summary Markdown appears on the
  // next GET of the requirement (see requirements.coding_plan).
  orchestrate: (requirementId: string, data: { user_message: string; model?: string; effort?: string }) =>
    api.post<SubTaskOrchestrateResponse>(
      `/api/requirements/${requirementId}/orchestrate`, data,
    ),
  // Manual summary round: kick the orchestration queue to summarize
  // already-finished sub-tasks (used when the user wants to skip the
  // pending ones, or when the auto-orchestration path wasn't taken —
  // e.g. manually-added sub-tasks). The backend creates a
  // summarizing-only orchestration_batches row and dispatches it through
  // the same OrchestrationQueue tick path as the auto flow. Returns the
  // new batch_id so the panel can poll its status. 400 when sub-tasks
  // are still pending/running; 409 when an orchestration batch is already
  // active on this requirement.
  generateSummary: (requirementId: string, data?: { model?: string }) =>
    api.post<{ job_id: string; batch_id: string }>(
      `/api/requirements/${requirementId}/sub-tasks/summary`, data ?? {},
    ),
  // Poll the current orchestration batch for a requirement. Returns null
  // when the backend has no batch row for it (no orchestration has run,
  // or the backend predates the feature). The catch returns plain `null`
  // so callers can treat any failure as "no batch" without wrapping
  // every call site in try/catch or unwrapping the envelope by hand.
  getOrchestrationBatch: (requirementId: string) =>
    api.get<OrchestrationBatch | null>(
      `/api/requirements/${requirementId}/orchestration/batch`,
    ).catch((): OrchestrationBatch | null => null),
  // Subscribe to per-requirement sub-task SSE stream. Emits frames:
  //   { type: "hello", req_id } once on connect
  //   { type: "changed" }       whenever any sub_tasks row on this req changes
  //   ": keepalive" comments every 15s (filtered by createEventStream)
  // onMessage receives each parsed frame; onClose fires on disconnect. The
  // returned EventStream exposes .close() to cancel the subscription — the
  // caller is responsible for invoking it in the useEffect cleanup.
  subscribeEvents: (
    requirementId: string,
    onMessage: (data: any) => void,
    onClose: () => void,
  ): EventStream =>
    createEventStream(
      `/api/requirements/${requirementId}/sub-tasks/stream`,
      onMessage,
      onClose,
    ),
};

// ReviewCandidate 是 Review 输入框里的一条候选审查要点。
//
// kind='criterion' — 一条验收点（从需求描述里抽出来的「应该做到什么」）。
// kind='defect'    — 静态检查（go vet / tsc）报出来的疑似缺陷，附带
//                    file:line 出处。
export interface ReviewCandidate {
  id: string;
  kind: 'criterion' | 'defect';
  title: string;
  detail?: string;
}

// ReviewCandidates 是 Review 输入框的起始素材：需求自带的审核目标 +
// 可勾选的验收点 + 静态检查发现的缺陷。
export interface ReviewCandidates {
  /** The pre-filled goal — the requirement's title + the background part of
      its description. */
  goal: string;
  criteria: ReviewCandidate[];
  defects: ReviewCandidate[];
}

// requirementReviewsApi — 需求级 Review（以子任务的方式发起）。
//
// 报告的权威源是 code_reviews 表，所以追问 / 重新生成 / 版本 / 导出全部复用
// 既有的 codeReviewsApi；这里只有「以子任务的方式发起 / 转修复任务 / 回归」
// 这三个需求级动作。
export const requirementReviewsApi = {
  // Start the first Review round. Returns a JobStore job_id (reuse
  // /api/wizard/jobs/{job_id}/stream for the live log), a sub-task id and a
  // code_reviews row id.
  //
  // agent_server_id is local-only for now: a remote host only sees origin, so
  // it cannot see the uncommitted fixes and a re-check would re-grade stale
  // code. The backend refuses a remote pick explicitly.
  //
  // auto_iterate turns the manual "fix -> re-review" loop into an automatic
  // one: the backend creates the round's P0/P1 fix sub-tasks and starts the
  // next round by itself, until the code is clean or the budget runs out.
  // auto_iterate_rounds is how many EXTRA rounds to run after the first one
  // (default 1, legal range 1..10) — the backend rejects an out-of-range pick
  // rather than silently correcting it.
  start: (
    requirementId: string,
    data: {
      description: string;
      role_key?: string;
      model?: string;
      claude_config_id?: string;
      agent_server_id?: string;
      base_branch?: string;
      session_mode?: 'fork' | 'with_context';
      effort?: string;
      auto_iterate?: boolean;
      auto_iterate_rounds?: number;
    },
  ) =>
    api.post<{ job_id: string; sub_task_id: string; review_id: string }>(
      `/api/requirements/${requirementId}/reviews`,
      data,
    ),
  // The requirement's Review round chain, newest first.
  list: (requirementId: string) =>
    api.get<ReviewRound[]>(`/api/requirements/${requirementId}/reviews`),
  // Turn the selected findings into fix sub-tasks (nested under that
  // Review's sub-task). Omitting finding_ref / severities converts every
  // P0 + P1.
  createFixes: (
    requirementId: string,
    reviewId: string,
    data: { finding_ref?: string; severities?: string[]; effort?: string },
  ) =>
    api.post<{ sub_task_ids: string[] }>(
      `/api/requirements/${requirementId}/reviews/${reviewId}/fixes`,
      data,
    ),
  // Re-check: starts another round (round +1, parented to the previous one).
  // The scope is resolved AGAIN — the fixes changed the working tree, so
  // reusing the previous round's scope would re-grade the old code.
  recheck: (
    requirementId: string,
    reviewId: string,
    data: { model?: string; claude_config_id?: string; role_key?: string } = {},
  ) =>
    api.post<{ job_id: string; sub_task_id: string; review_id: string }>(
      `/api/requirements/${requirementId}/reviews/${reviewId}/recheck`,
      data,
    ),
  // The composer's starting point: the requirement's own goal + the
  // acceptance points its description implies. Instant — pure string work,
  // no process spawned.
  candidates: (requirementId: string) =>
    api.post<ReviewCandidates>(
      `/api/requirements/${requirementId}/reviews/candidates`, {},
    ),
  // The defects the static checks report in the requirement's working tree.
  // Slow (it spawns go vet / tsc), hence a separate endpoint the user
  // triggers on demand — the composer stays usable while it runs.
  scan: (requirementId: string) =>
    api.post<ReviewCandidates>(
      `/api/requirements/${requirementId}/reviews/candidates/scan`, {},
    ),
};

// SubTaskOrchestrateResponse is what the backend returns from POST
// /orchestrate. sub_task_ids are the children the orchestrator created in
// this call; the caller subscribes to each child's
// /api/wizard/jobs/{id}/stream to see live progress. job_id is the
// orchestrator's own JobStore job (no public stream for it — the main
// agent's text is folded into the children + the next coding_plan
// refresh). plan_id (optional) is the orchestrator's forked session id.
export interface SubTaskOrchestrateResponse {
  job_id: string;
  sub_task_ids: string[];
  plan_id?: string;
  // Orchestration batch that the orchestrator just created (new flow).
  // The children in sub_task_ids all share this batch_id, and the queue
  // ticks them in ascending batch_seq order. Older backends that predate
  // the batch refactor leave these undefined — callers should fall back
  // to sub_task_ids alone.
  batch_id?: string;
  total_children?: number;
}

// OrchestrationBatch is the persistence-side record of one orchestrator
// run (auto-decompose or manual summary). The frontend reads it to
// decide which CTAs to show in SubTaskPanel: while status='dispatching'
// the "📝 提前生成汇总" CTA is offered; while status='summarizing' all
// controls are disabled. summary_status independently tracks the
// post-dispatch summary round (fork-session resume writing the
// requirements.coding_plan), so a batch in 'completed' status always
// has summary_status='done' as well.
export interface OrchestrationBatch {
  id: string;
  requirement_id: string;
  status: 'dispatching' | 'summarizing' | 'completed' | 'errored';
  summary_status: 'pending' | 'running' | 'done' | 'error';
  total_children: number;
  model: string;
  created_at: string;
  updated_at?: string;
  completed_at?: string | null;
}

// CLI command constructor — renders the `claude ...` invocation the user
// can paste into an external terminal to continue a sub-task's session
// outside Nova. The exact command depends on whether the session has been
// forked yet: a fresh sub-task that already ran needs --resume <sid> (not
// --fork-session) so the user continues *that* session verbatim. settings
// (from claudeSettingsPrefix) is prepended so the pasted command hits the
// same model + base URL Nova launches with. The command is a UI hint, not
// executed by Nova — the user copies and runs it in their own shell.
export function subTaskCliCommand(st: SubTask, settings = ''): string {
  const prefix = settings ? `${settings} ` : '';
  const sid = (st.session_id || '').trim();
  if (!sid) {
    // Sub-task never spawned yet — show the placeholder command the user
    // would issue from the parent's session to fork a new one.
    const parent = (st.source_session_id || '').trim();
    if (parent) {
      return `claude ${prefix}--resume ${parent} --fork-session --session-id <new-uuid> -p "${escapeForShell(st.prompt)}"`;
    }
    // Resolved at call time (render) so a language switch updates the hint.
    return i18next.t('components.subTask.waitForSession');
  }
  // Standard continue command — matches the canonical "claude -r"
  // short-flag the CLI accepts.
  return `claude ${prefix}--resume ${sid}`;
}

// subTaskAdjustCommand: paste-able --fork-session resume that continues
// this sub-task's session with a new instruction. Useful after the user
// applies an AdjustSubTask round inside Nova and wants to keep iterating
// from their own terminal.
export function subTaskAdjustCommand(st: SubTask, nextPrompt: string, settings = ''): string {
  const prefix = settings ? `${settings} ` : '';
  const sid = (st.session_id || '').trim();
  if (!sid) return subTaskCliCommand(st, settings);
  return `claude ${prefix}--resume ${sid} --fork-session --session-id <new-uuid> -p "${escapeForShell(nextPrompt)}"`;
}

// escapeForShell quotes the prompt for inclusion in a bash/zsh single
// command. Keeps things conservative (single quotes, escape any inner '
// as '\''), so a multi-line prompt pasted into a terminal stays parseable.
function escapeForShell(s: string): string {
  return s.replace(/'/g, `'\\''`).replace(/\n/g, ' ');
}

// Requirements
export type Kind = 'issue' | 'requirement' | 'idea' | 'wiki';

export interface Requirement {
  id: string; project_id: string; title: string; description: string;
  status: string; priority: string; kind?: Kind;
  acceptance_criteria: string;
  design_docs: string; conversation_ids: string; assigned_to: string;
  created_by: string; analysis_session_id: string;
  // SourceRequirementID links this row to the requirement it was promoted
  // from (typically an idea whose discussion was summarized into a brand-new
  // requirement). Empty for directly-created rows or rows that predate this
  // column. Rendered as a "← source: <title>" link in the detail header so the
  // user can jump back to the originating idea.
  source_requirement_id?: string;
  // ParentID nests this row under a master requirement (one level, same
  // project). Empty / undefined = top level. Unrelated to source_requirement_id.
  parent_id?: string;
  // CrossRequirementID links this row to the cross-project requirement
  // (cross-project requirement) it belongs to. Empty = an ordinary requirement. NOT a
  // hierarchy edge: the cross-project children are PEERS, each living in
  // its own project, so ParentID stays empty for them.
  cross_requirement_id?: string;
  // Derived by List only: number of non-archived children.
  child_count?: number;
  // Derived by List only: how many stage-Q&A turns (方案/开发答疑) this
  // requirement has been asked, across both stages. A correlated sub-select
  // on the server, never a physical column.
  qa_turn_count?: number;
  // SourceReviewID points at the code_reviews row that seeded this
  // requirement via the Review "create issue" action. Distinct from
  // source_requirement_id (which is for idea→requirement promotion) and
  // from the Issue-monitor source_* fields (those are platform-issued
  // tickets). Rendered as a "← Review <short-id>" chip in the detail
  // header so a tracked issue stays navigable back to the verdict context.
  source_review_id?: string;
  design_session_id: string; design_job_id: string; analysis_job_id: string; apply_job_id: string; coding_session_id: string;
  // Wiki-kind requirement: Markdown body produced by the plan-mode
  // "生成知识库文档" wizard stage, plus the persisted claude session id so
  // refine-doc / apply-doc can --resume the same conversation. Mirrors
  // design_docs / design_session_id but is owned exclusively by the wiki
  // kind. Empty string = no doc yet / stage not yet run.
  wiki_docs?: string;
  wiki_session_id?: string;
  // Active wiki-generation JobStore job id; mirrors design_job_id. Empty
  // when no wiki job is running. The detail page reads it after a refresh
  // to reconnect to the live SSE stream (the wiki section otherwise loses
  // its streaming panel + busy state on every page load). Cleared on
  // terminal by finalizeWikiRun; self-healed on Get via healStaleJobs.
  wiki_job_id?: string;
  // coding_job_id: persisted JobStore job id for the running start-coding /
  // adjust-coding / continue-coding job, written by wizard_coding.go (HTTP
  // path) and schedule_executor.go (scheduler path). The detail page reads
  // it back after a refresh to attach to the live SSE stream when the
  // scheduled-task poll hasn't surfaced a job_id yet (cold start race).
  // Cleared on terminal so the liveness badge doesn't get stuck.
  coding_job_id?: string;
  // last_coding_job_id: DURABLE pointer to the most recent coding job — never
  // cleared on terminal. The detail page reads it back to replay the finished
  // coding log after a backend restart via GET /api/wizard/jobs/{id} (which
  // falls back to the job_logs table when the in-memory JobStore is gone).
  // Replaces the old browser-localStorage `coding_job_<id>` hook, which was
  // unreliable across browser/cache/scheduler-triggered runs.
  last_coding_job_id?: string;
  skip_analysis: boolean;
  skip_design: boolean;
  // design_direct_execute: the persisted designer-context toggle. true = the
  // last design run used direct-execute-and-report mode (design_docs holds a
  // report, not a plan); false / absent = the architect plan-mode run.
  design_direct_execute?: boolean;
  branch_name?: string;
  worktree_path?: string;
  // Effective model actually dispatched to the claude CLI for each stage
  // (the model pinned in the --settings env block, or the DefaultModelLabel
  // literal when none was specified). Empty = the stage hasn't run yet (or
  // predates this feature).
  analyst_model?: string;
  architect_model?: string;
  developer_model?: string;
  /**
   * Reasoning-effort tier (claude CLI --effort) each stage actually ran at.
   * Audit trail + UI echo only — a NEW run follows the configured stage
   * default, never the value stored here, so a settings change takes
   * effect on the next run without touching the row.
   */
  analyst_effort?: string;
  architect_effort?: string;
  developer_effort?: string;
  reviewer_model?: string;
  // Effective Claude-config (claude_configs.id) selected for the architect /
  // developer stage, persisted on the success path so the config dropdown
  // re-hydrates alongside the model on refresh. Empty = stage not yet run.
  architect_config_id?: string;
  developer_config_id?: string;
  // Per-stage context-compression state. Populated by POST
  // /api/wizard/compress-context (which writes the summary, stamps the time,
  // and clears the matching session_id). Used by the requirement detail
  // header to render a "compressed" badge and by the chat components to know
  // whether to inject the summary into the next prompt's compression-summary
  // section. Empty summary + null timestamp = never compressed.
  analyst_context_summary?: string;
  analyst_compressed_at?: string | null;
  design_context_summary?: string;
  design_compressed_at?: string | null;
  coding_context_summary?: string;
  coding_compressed_at?: string | null;
  // Session-level context-usage snapshots, one JSON blob keyed by wizard
  // session (analyst_chat / architect_design / coding). Written by the
  // backend at the end of every claude turn (same point it emits the `usage`
  // SSE event) so the usage bars can seed themselves from the Requirement GET
  // and survive a page refresh / panel collapse instead of dropping to 0%.
  // Empty/missing = no snapshot recorded yet. Parsed by parseUsageSnapshots
  // in utils/logLines.ts.
  usage_snapshots?: string;
  // coding_plan: the developer main agent's task breakdown Markdown. Set
  // either (a) when StartCoding's mainAgent output contains a
  // task-breakdown heading (or `<!-- CODING_PLAN_START -->...<!-- CODING_PLAN_END -->`)
  // section, or (b) when /api/requirements/{id}/orchestrate runs and the
  // main agent emits its structured plan. Rendered by SubTaskPanel as the
  // suggested-sub-tasks preview.
  coding_plan?: string;
  // coding_step_plan: the plan-mode implementation-step list produced at the
  // head of the SPLIT coding path (「拆分并自动派发」 + local execution). It is
  // the INPUT the backend decomposes into sub_tasks — the mirror image of
  // coding_plan, which is the summary written once every child has finished.
  // Empty when the requirement never took the split path.
  coding_step_plan?: string;
  // coding_phase: sub-state of the coding stage, set only by the split path.
  // '' = idle, 'planning' = drafting the step list, 'decomposing' = parsing it
  // into sub-tasks. Drives the detail page's progress hint on a fresh load
  // (before the job SSE stream reconnects) and backs the backend's
  // start-coding re-entry lock (a second POST gets 409 CODING_IN_PROGRESS).
  coding_phase?: 'planning' | 'decomposing' | '';
  // sub_task_count: number of rows in sub_tasks linked to this requirement.
  // Populated by the backend on GET /api/requirements/{id} via a
  // SELECT COUNT(*); used by RequirementDetail to hide the requirement-
  // level follow-up composer once the requirement has been decomposed
  // into sub-tasks (further adjustments must then flow through the
  // SubTaskPanel composer instead). Defaults to 0 on legacy responses that
  // predate this field.
  sub_task_count?: number;
  // Development-environment provenance, stamped when the coding stage starts.
  // 'agent' = the requirement was developed on a remote Agent server (and all
  // follow-up actions — push + PR / clean dev env / sub-tasks — are routed back
  // to that same server); 'local' = developed on the NovaWorkbench host.
  // Empty/undefined = the coding stage never ran, or the row predates this
  // field — the UI shows no badge in that case rather than guessing "local".
  dev_source?: '' | 'local' | 'agent';
  // agent_servers row id + its display name (joined server-side). Both empty
  // for local rows; agent_server_name can also be empty when the server was
  // deleted after the requirement was developed on it.
  agent_server_id?: string;
  agent_server_name?: string;
  // Design-stage agent server binding (mirrors the dev-stage fields above).
  // The architect stage is allowed to run on a remote Agent server just like
  // coding; this column records which one the requirement last designed on
  // so a page refresh can preselect the dropdown without forcing the user
  // to re-pick. Empty / undefined = architect stage ran locally (or never
  // ran); the design section's selector falls back to local.
  design_agent_server_id?: string;
  design_agent_server_name?: string;
  // architect-design 阶段锁定的事实基线（同步完成后 origin/<base> 的 HEAD SHA）。
  // 空字符串 = 未跑过 / 未配置 / 非 git 项目。merge 阶段把非空值塞进 PR body。
  design_base_sha?: string;
  // 设计阶段选定的基线分支。design 阶段跑过后由后端写入；coding 阶段
  // 当用户没在 dev 表单重新指定时，回退到这个值（与 wizard_coding.go
  // 里 `reqRow.BaseBranch` 优先链一致）。空 = 未跑过 design。
  base_branch?: string;
  // base_branch_source records WHERE base_branch came from: 'explicit'
  // (the user picked it), 'parent' (inherited from the master requirement),
  // 'requirement' / 'project' / 'default'. Empty = a row written before the
  // column existed. The UI uses it to tell "the user chose this line" from
  // "this line just follows somebody else".
  base_branch_source?: string;
  // base_branch_effective is the base branch this requirement WOULD use
  // right now, resolved from the row, the master requirement and the project
  // default. NOT persisted — recomputed on every read.
  //
  // The BASE picker seeds itself with it so an untouched picker echoes the
  // auto value back; the backend then reads that as "not an explicit choice"
  // instead of freezing the base and killing the parent inheritance.
  base_branch_effective?: string;
  // Development-mode provenance for the coding stage, stamped when StartCoding
  // runs. 'session' = fork the design/analysis session (legacy default —
  // Claude inherits the full conversation). 'design' = fresh session, hand
  // the stored design doc to the agent via the -p prompt (the new default).
  // Older rows that predate this field may still surface as undefined; the
  // UI treats that as "never coded" and shows no badge rather than guessing
  // "session".
  dev_mode?: 'session' | 'design';
  // Agent-server code-transport (sync) mode, stamped when the coding stage
  // starts on an Agent server. '' = 远程 Git 仓库同步 (origin clone/push,
  // legacy default). 'local' = 本地仓库同步 (git-bundle over SFTP for a
  // self-hosted repo with no reachable remote; code is synced back to the
  // local isolated worktree and integrated via 本地合并). Empty/undefined for
  // local (non-agent) rows or rows that predate this field.
  sync_mode?: '' | 'local';
  created_at: string; updated_at: string;
  completed_at?: string;
  // 方案分析计时（requirements 列）。analysis_started_at 在进入「分析中」时打点
  // （每次重新进入分析都会重置起点、清空终点，实现「重新计算」）；
  // analysis_ended_at 在方案完成（进入「已设计」）时打点。均为 RFC3339 字符串，
  // 历史需求 / 未到达阶段为 undefined。
  analysis_started_at?: string;
  analysis_ended_at?: string;
  // 开发阶段整体耗时（派生字段，非数据库列）。后端 Get 从 sub_tasks 聚合：
  // dev_started_at = MIN(created_at)、dev_ended_at = MAX(completed_at)
  //（「以最后一个任务结束时间为准」）。无子任务（旧的单次编码流程）时为 undefined。
  dev_started_at?: string;
  dev_ended_at?: string;
  // 日历视图排期字段。NULL = 未排期，前端回退到 created_at；拖拽或编辑
  // 时通过 PATCH /api/requirements/{id}/schedule 写入。后端序列化为
  // RFC3339 字符串。
  planned_start_at?: string;
  planned_end_at?: string;
  // 派生字段：最早一条 pending scheduled_tasks.run_at。Calendar 端点附
  // 带，前端用 🕐 icon 标识。List/Get 不携带。
  scheduled_run_at?: string;
  // 用户标记（自由短标签，例如 "阻塞"、"外部依赖"、"v2"、"客户A"）。
  // 后端存为 JSON 数组字符串；空数组写为 "[]"，前端展示时 JSON.parse 后
  // 渲染为 chips。Read-modify-write：每次 PUT 整体覆盖，写入前由后端
  // 去重 + trim + 长度 + 数量 限制。空数组 / undefined = 没有标记。
  tags?: string;
  // 预设化语义标记（"important" | "follow_up" | "blocked" | "at_risk"）。
  // 后端存为 JSON 数组字符串；白名单（service.MarkWhitelist）+ 数量上限
  // （maxMarksCount = 5）+ 排序前置（list 接口 ORDER BY 让有 marks 的需求
  // 排在无 marks 之前）。写入走 PUT /api/requirements/{id}/marks；绕过 UI
  // 直接 PUT 也会被服务端 normalizeMarks 静默丢弃不在白名单的值。前端
  // 用 parseMarks(raw) 转成 code[] 后渲染 preset chip。
  marks?: string;
  // 关闭痕迹。closed_at 在用户通过 POST /api/requirements/{id}/close
  // 强制关闭时打点（自然完成 → done 不写此列）；closed_reason 是用户
  // 填写的关闭原因。两者配合 closed_at 让 UI 区分「开发完成」（自然
  // 完成）与「中途关闭」（强制关闭）。archived 行不允许 Close。
  closed_at?: string;
  closed_reason?: string;
  // 不创建分支开关(v0.6.x)。true 时该需求跳过 worktree 创建与 PR,直接
  // 在 base 分支上 commit/push。后端 StartCoding prologue 写入,前端在
  // 详情页 preflight modal 提供 toggle,并在 Merge 卡片根据它隐藏 PR CTA。
  no_branch?: boolean;
  // 同一次「方案拆分」生成的子需求共享同一个批次 id（spb_<hex>）。空 = 该行
  // 不是拆分产物（人工创建 / 历史数据）。前端用它区分来源并按批次分组展示。
  split_batch_id?: string;
  // 这一行在拆分批次里的序号（1 起算）—— 用户在确认界面上排好的顺序。
  // 0 = 不属于任何有序批次（人工创建的子需求 / 历史数据 / 顶层需求）。
  //
  // 这一列是批次顺序**唯一**的持久化落点：同一批子需求共用一个 created_at，
  // 只按创建时间排的话批内顺序是未定义的（实际退化成按随机 id 排，顺序会乱）。
  split_order?: number;
  // 这一行是第几轮「方案拆分」的主体（0 = 从未拆分）。主需求每成功落库一批
  // 子需求 +1，子需求恒为 0。它同时是后端确认事务的 CAS 令牌 ——
  // 并发确认时条件 UPDATE 匹配不到行，整批回滚。
  split_generation?: number;
  // 开发权已下放给子需求（true）时，本需求不再自己写代码 —— coding 闸门会
  // 拒绝它进入开发，主需求改为「全部子需求完成后才能标记完成」。
  dev_delegated?: boolean;
  // Launch-spec dispatch result (display-only, NOT a requirements column).
  // Populated ONLY by POST /api/requirements when the request carried a
  // launch spec. launch_mode tells the caller which downstream path the
  // backend took: "immediate" = a coding/design job was kicked off and its
  // SSE/JobStore id is already persisted on the row, "scheduled" = a
  // scheduled_tasks row was created (id in launch_schedule_id). launch_error
  // is set when the create succeeded but the dispatch failed — the row is
  // still valid, the UI prompts the user to start manually from the detail
  // page (avoids a destructive delete-the-just-created-requirement
  // compensating action). All three undefined = no launch spec was supplied, so
  // the caller should keep today's existing onCreated branch behavior.
  launch_mode?: 'immediate' | 'scheduled';
  launch_schedule_id?: string;
  launch_error?: string;
}

/**
 * RequirementReference is one entry of a requirement's reference set — the
 * requirements this one points at so their content + existing plan inform the
 * design.
 *
 * The display fields (title / status / kind / project) exist for the UI only
 * (picker candidates, detail-page chips). The backend injects **only** the
 * referenced requirement's description + plan into the design prompt — the
 * title is deliberately withheld, so it must not be relied on for anything
 * model-facing.
 */
export interface RequirementReference {
  // The referenced requirement's id (req_*), not the referencing row's id.
  requirement_id: string;
  // The user's "why am I referencing this" note. Injected into the design
  // prompt as the relevance signal.
  note: string;
  // 'direct' = picked by the user on this requirement; 'parent' = inherited
  // from the master requirement (a child inherits its master's set).
  origin: 'direct' | 'parent';
  title: string;
  status: string;
  kind?: Kind;
  project_id: string;
  project_name: string;
  // The referenced requirement already has a plan — the UI hints that its
  // content can be reused as-is.
  has_design: boolean;
}

/** The write shape of a reference: only the id + the note are user-authored. */
export interface RequirementReferenceInput {
  requirement_id: string;
  note: string;
}

// LaunchSpec is the optional execution plan attached to a POST /api/requirements
// request. When omitted, Create behaves exactly as today (insert row + return).
// When supplied, the backend resolves the flow → task-type mapping (see
// requirement_launch.go resolveLaunchTaskType) and dispatches either an
// immediate coding/design+coding job or persists a scheduled_tasks row before
// the response is sent. Field naming is deliberately aligned with backend
// internal/model/requirement.go LaunchSpec + codingRunParams from wizard_coding.go
// + createScheduleReq from schedule.go so the dispatch helpers can reuse the
// same shape end-to-end.
export interface ScheduleSpec {
  recurrence?: 'once' | 'daily' | 'weekly';
  // RFC3339 local (no zone) for once; required when recurrence === 'once'.
  run_at?: string;
  // HH:MM for daily/weekly; required when recurrence !== 'once'.
  recur_time?: string;
  // CSV of weekday numbers in the schedule_executor.go convention (0 = Sun,
  // 1 = Mon, ..., 6 = Sat — NOT the ISO 1=Mon convention the UI pills use,
  // see utils/time.ts WEEKDAY_INDEX_TO_DAYNUM for the conversion).
  recur_days?: string;
  // IANA tz name; defaults to user's local zone on the backend.
  recur_tz?: string;
}

export interface LaunchSpec {
  // Dispatch mode. Both fields stay undefined when the spec is empty.
  mode?: 'immediate' | 'scheduled';
  // Architect stage (only honored when the resolved task type is
  // design_and_coding). Mirrors designCodingImmediateReq.
  design_model?: string;
  design_claude_config_id?: string;
  design_agent_server_id?: string;
  // Developer stage (honored by both task_type=coding and the coding half of
  // design_and_coding). Mirrors codingRunParams.
  coding_model?: string;
  coding_claude_config_id?: string;
  coding_agent_server_id?: string;
  /** Reasoning-effort tier for the design stage (claude CLI --effort). */
  design_effort?: string;
  /** Reasoning-effort tier for the coding stage (claude CLI --effort). */
  coding_effort?: string;
  branch_name?: string;
  base_branch?: string;
  split_tasks?: boolean;
  // 三个独立 stage 开关 — commit / push / PR 各自分离(preflight 弹窗
  // 把它们的 UI 拆成了三张卡片)。auto_push_pr 是遗留聚合字段,新发送
  // 逻辑优先使用三 stage 字段;老客户端/issue-monitor 路径仍可单发。
  auto_commit?: boolean;
  auto_push?: boolean;
  auto_create_pr?: boolean;
  // LEGACY: kept for backward compatibility with older clients / the
  // issue-monitor auto-push field. Mirrors auto_commit && auto_push &&
  // auto_create_pr (all on or all off).
  auto_push_pr?: boolean;
  // v0.6.x 不创建分支开关。true 时后端跳过 worktree 创建 + PR 创建,
  // commit / push 直接到 base。空 = 后端默认(沿用新分支模式)。
  no_branch?: boolean;
  read_knowledge?: boolean;
  // '' = remote-Git sync (legacy default), 'local' = local-repo sync (used
  // for self-hosted repos with no reachable remote). Mirrors sync_mode on the
  // developer stage. Empty/undefined = backend default.
  sync_mode?: '' | 'local';
  // 'session' = fork the design/analysis session (legacy default); 'design'
  // (or 'plan') = fresh session handing the stored design doc via -p prompt.
  // Mirrors dev_mode. Empty/undefined = backend default.
  dev_mode?: 'session' | 'design';
  // Only required when mode === 'scheduled'. The backend reuses
  // parseRunAt / validRecurTime / validRecurDays from schedule.go for
  // validation — do NOT re-validate in the UI.
  schedule?: ScheduleSpec;
}

// Default to "requirement" on the client too, so legacy rows missing the
// kind field (or pre-upgrade API responses) still render with a badge.
export const kindOf = (r: { kind?: Kind } | null | undefined): Kind =>
  (r && r.kind) || 'requirement';

// Branch-name convention by requirement kind: issues get a "fix/" prefix,
// everything else (requirement / idea / legacy) gets "feat/". The dev branch
// is created by the backend's `git checkout -b` before Claude runs, so this is
// a path-convention concern, NOT a prompt concern — the agent never creates
// the branch. Kept alongside kindOf so the kind → prefix derivation lives in
// one place (the backend mirrors this in branchPrefixForKind).
export const branchPrefixForKind = (kind?: Kind): string =>
  kind === 'issue' ? 'fix' : kind === 'wiki' ? 'doc' : 'feat';

// Default dev branch name for a requirement: "<prefix>/<full id>" (keeps the
// req_ prefix — matches the backend's anchorWorktree convention and the
// user-stated "fix/req_xxx" / "feat/req_xxx" format). The design and coding
// stages key on the same req id, so both resolve to the same branch and the
// coding stage reuses the design worktree (EnsureWorktree is idempotent per
// req+branch) rather than colliding.
export const defaultBranchName = (reqId: string, kind?: Kind): string =>
  `${branchPrefixForKind(kind)}/${reqId}`;

// ---- i18n label keys ------------------------------------------------------
// The dictionaries below map backend enum codes onto *translation keys*
// (resolved at render time via i18n/label.ts tLabel) instead of onto display
// strings. A module-level string would freeze the language at import time;
// a key keeps every switcher change live. Unmapped codes fall back to the
// raw value, exactly like the old `map[code] || code` lookups.
export const kindLabelKeys: Record<Kind, string> = {
  issue: 'status.kind.issue',
  requirement: 'status.kind.requirement',
  idea: 'status.kind.idea',
  wiki: 'status.kind.wiki',
};

// Short plain-text label (no emoji) for chip-style filter buttons on the
// cross-project RequirementsList page.
export const kindShortLabelKeys: Record<Kind, string> = {
  issue: 'status.kindShort.issue',
  requirement: 'status.kindShort.requirement',
  idea: 'status.kindShort.idea',
  wiki: 'status.kindShort.wiki',
};

// Hint text shown beneath each kind card in the create form.
export const kindHintKeys: Record<Kind, string> = {
  issue: 'status.kindHint.issue',
  requirement: 'status.kindHint.requirement',
  idea: 'status.kindHint.idea',
  wiki: 'status.kindHint.wiki',
};

// Placeholder text for the create-form description textarea.
export const kindPlaceholderKeys: Record<Kind, string> = {
  issue: 'status.kindPlaceholder.issue',
  requirement: 'status.kindPlaceholder.requirement',
  idea: 'status.kindPlaceholder.idea',
  wiki: 'status.kindPlaceholder.wiki',
};

// CTA button label for the create form, per kind.
export const kindCreateLabelKeys: Record<Kind, string> = {
  issue: 'status.kindCreate.issue',
  requirement: 'status.kindCreate.requirement',
  idea: 'status.kindCreate.idea',
  wiki: 'status.kindCreate.wiki',
};

// Placeholder text for the analyst-chat composer textarea, per kind.
export const kindChatPlaceholderKeys: Record<Kind, string> = {
  issue: 'status.kindChatPlaceholder.issue',
  requirement: 'status.kindChatPlaceholder.requirement',
  idea: 'status.kindChatPlaceholder.idea',
  wiki: 'status.kindChatPlaceholder.wiki',
};

// Stages visible in the detail-page stepper, per kind. An Idea only walks the
// analyst stage — the architect and developer stages are hidden in the UI
// (the frontend doesn't render their CTAs), but the requirement row keeps
// going through the legacy status lifecycle for storage simplicity.
export const STAGE_KEYS = ['analyst', 'architect', 'developer'] as const;
export type StageKey = typeof STAGE_KEYS[number];

export const STAGE_VISIBILITY: Record<Kind, ReadonlyArray<StageKey>> = {
  issue: ['analyst', 'architect', 'developer'],
  requirement: ['analyst', 'architect', 'developer'],
  idea: ['analyst'],
  // Wiki kind has no analyst stage — it goes straight from draft to
  // "generate knowledge doc" which the UI surfaces under the architect
  // tab ("生成文档"). The detail page's 知识库文档 tab renders the result.
  wiki: ['architect'],
};

export const requirementStatuses = ['draft', 'analyzing', 'designing', 'designed', 'developing', 'done'] as const;
export const statusLabelKeys: Record<string, string> = {
  draft: 'status.req.draft',
  analyzing: 'status.req.analyzing',
  designing: 'status.req.designing',
  designed: 'status.req.designed',
  developing: 'status.req.developing',
  done: 'status.req.done',
  archived: 'status.req.archived',
};

// Combined-chip label keys for StatusChips.tsx. The `designed` chip is
//   deliberately keyed under status.reqChip.* (no emoji), not status.req.*
//   — see module status.ts reqChip comment for the rationale (visual
//   consistency with devDone / pendingConfirm in the multi-chip group +
//   keeping the 3-chip "方案完成 / 开发完成 / 待确认" row from wrapping to
//   two lines on tight columns). status.req.designed (with the 📐 glyph)
//   still drives the single-badge surfaces via statusLabelKeys above.
// Keys here are the chip codes consumed by components/StatusChips.tsx; they
// resolve at render time via i18n/label.ts tLabel().
//   - skipDesign / designed / devDone / pendingConfirm reuse the new
//     status.reqChip.* keys (no-emoji register, parallel chip widths)
//   - draft / analyzing / designing / developing / done / archived
//     are reused from status.req.* so the chip text stays in lockstep with the
//     single-badge list filter.
export const statusChipLabelKeys: Record<string, string> = {
  skipDesign: 'status.reqChip.skipDesign',
  designed: 'status.reqChip.designed',
  devDone: 'status.reqChip.devDone',
  pendingConfirm: 'status.reqChip.pendingConfirm',
  draft: 'status.req.draft',
  analyzing: 'status.req.analyzing',
  designing: 'status.req.designing',
  developing: 'status.req.developing',
  done: 'status.req.done',
  archived: 'status.req.archived',
};

// Priority display labels. The DB stores free-form "high"/"medium"/"low"
// (the create-form only writes those three), but legacy rows can have
// anything — the lookup falls back to the raw value so we never render
// undefined. Key map — translated at render time via tLabel.
export const priorityLabelKeys: Record<string, string> = {
  high: 'requirements.list.priority.high',
  medium: 'requirements.list.priority.medium',
  low: 'requirements.list.priority.low',
};

// ── 方案拆分 (requirement split) ──────────────────────────────────────────
//
// 拆分走两段式：POST /split 让 AI 产出**候选**（SSE 送达），用户在弹窗里
// 编辑 / 删除 / 排序 / 指定前置后，再 POST /split/confirm 落库。
//
// depends_on 存的是**批次内序号**（1 起算），不是数据库 id —— 真实 id 只有
// 落库时才知道。

// 一条候选子需求。
export interface SplitTaskCandidate {
  title: string;
  description: string;
  scope: string[];
  acceptance: string[];
  boundary: string;
  order: number;
  // 同批次内的前置序号（1 起算）。只能引用 order 更小的候选。
  depends_on: number[];
}

// 一对「互相参考」的子需求 —— 由模型以架构师视角判断，用户只需要确认或微调。
//
// from / to 是**批次内序号**（1 起算，与候选列表的顺序一致），不是数据库 id。
// 互相引用是无向的：后端已把 from / to 归一成 from < to。
export interface SplitReference {
  from: number;
  to: number;
  /** 模型给出的判断依据（一句话）。可能为空。 */
  reason?: string;
}

// 一次拆分运行的登记状态 —— 与后端 GET /api/requirements/{id}/split/state
// 的响应一一对应。
//
// 这是拆分唯一的「状态可发现」入口：弹窗挂载时先查它，据此决定进入
// 配置 / 运行中 / 候选复核 哪个阶段 —— 关掉弹窗再打开时，用户能看到上一轮
// 拆分的状态与候选，而不是被迫重跑一次 AI。
export interface SplitRunState {
  /** none = 从没跑过；running / done / error = 最近一次拆分的状态。 */
  status: 'none' | 'running' | 'done' | 'error';
  /** 最近一次拆分的 job id —— 用来重挂 SSE（关掉弹窗再打开时接回同一轮）。 */
  job_id?: string;
  running: boolean;
  /** 失败时后端给的用户可见中文原因（后端 error_message 字段）。 */
  error_message?: string;
  /** 候选列表；后端保证是数组（不会吐 null）。 */
  candidates: SplitTaskCandidate[];
  /** 模型以架构师视角判断的「互相参考」建议；后端保证是数组（不会吐 null）。 */
  references?: SplitReference[];
  /** 实际生效的模型（persona 默认值或用户覆盖值）。 */
  model?: string;
  /** local | agent-server */
  exec_env?: 'local' | 'agent-server';
  agent_server_id?: string;
  /** Unix 毫秒。0 = 还没发生。 */
  created_at?: number;
  finished_at?: number;
}

// 落库结果 —— 每个子需求的 id / 基线 / 前置 id。
export interface SplitConfirmResult {
  children: Array<{
    id: string;
    title: string;
    status: string;
    base_branch?: string;
    base_branch_source?: string;
    split_batch_id?: string;
    // 前置子需求的 id 列表。
    depends_on: string[];
  }>;
  // 软失败提示（例如「互相引用」写入失败）。子需求已落库，只是引用没写成。
  warnings?: string[];
  // 子需求实际继承的基线（通常是主需求的开发分支 feat/req_<master>）。
  base_branch?: string;
  // 堆叠栈底分支。空 = 没有堆叠栈（子需求沿用主需求基线）。
  stack_base?: string;
  // 栈底分支是否已推送到远端。堆叠 PR 的 base 必须在 origin 上存在。
  pushed?: boolean;
  // 本次被作废的旧子需求数（重新拆分时 > 0）。未发生替换时为空 / 0。
  replaced_count?: number;
  // 本轮之后的拆分代数（第几轮）。0 = 该需求从未拆分过。
  split_generation?: number;
}

// 一条依赖边。requirement_id 依赖 depends_on_id。
export interface RequirementDependencyEdge {
  requirement_id: string;
  depends_on_id: string;
  batch_id?: string;
  // 对端标题 / 状态（读路径填充，方便前端直接渲染「依赖 ①」）。
  title?: string;
  status?: string;
}

// 主需求的子需求列表 + 它们之间的依赖边。
export interface RequirementChildList {
  children: Requirement[];
  dependencies: RequirementDependencyEdge[];
}

export const requirementsApi = {
  list: (params?: { project_id?: string; status?: string; priority?: string; kind?: string }) => {
    const q = new URLSearchParams();
    Object.entries(params || {}).forEach(([k, v]) => { if (v) q.set(k, String(v)); });
    return api.get<Requirement[]>(`/api/requirements?${q.toString()}`);
  },
  create: (data: {
    project_id: string;
    description: string;
    // title: an explicit title skips the backend's LLM title distillation
    // (Create only distills when the title is empty). The quick-create
    // popover sends the first line of the user's text so a sub-requirement
    // can be created without an LLM round-trip.
    title?: string;
    // parent_id: nest the new requirement under a master (one level, same
    // project). The server writes it in the SAME insert, so the child row
    // and its hierarchy link are atomic — creating first and attaching
    // afterwards would leave an orphan top-level row when the attach failed.
    parent_id?: string;
    priority?: string;
    kind?: Kind;
    skip_analysis?: boolean;
    skip_design?: boolean;
    // skip_organize: when true, the backend skips the LLM-organized markdown
    // pass that normally distills a title + structured body from the raw
    // description. The raw text is stored verbatim and a fallback title
    // (first line, capped) is used. UI default = true (skip).
    skip_organize?: boolean;
    // launch: optional execution plan attached at create time. When supplied,
    // the backend resolves flow → task-type, then either kicks off an
    // immediate coding / design+coding job or persists a scheduled_tasks row
    // before sending the 201 response. Omit (or pass undefined) to keep today's
    // create-only behavior. The response Requirement carries
    // launch_mode / launch_schedule_id / launch_error as display-only fields.
    launch?: LaunchSpec;
  }) => api.post<Requirement>('/api/requirements', data),
  get: (id: string) => api.get<Requirement>(`/api/requirements/${id}`),
  update: (id: string, data: {
    title: string;
    description: string;
    priority: string;
    skip_analysis?: boolean;
    kind?: Kind;
    skip_design?: boolean;
    // skip_organize: when explicitly false, the backend runs the
    // LLM-organized markdown pass (structured body + distilled title) on the
    // description being saved. Omit it (nil) to store the text verbatim —
    // the edit form relies on that, so a manual edit is never rewritten
    // behind the user's back.
    skip_organize?: boolean;
    project_id?: string;
    launch?: LaunchSpec;
  }) =>
    api.put<Requirement>(`/api/requirements/${id}`, data),
  updateStatus: (id: string, status: string) =>
    api.patch<Requirement>(`/api/requirements/${id}/status`, { status }),
  // Force-close a requirement from any non-archived state — bypasses the
  // validTransitions gate that PATCH /status enforces, so the user can cut
  // the pipeline short from analyzing / designing / designed / developing /
  // draft and stamp a user-supplied "closed_reason" alongside the close.
  // Returns the refreshed requirement; archived rows are rejected with 400.
  close: (id: string, reason?: string) =>
    api.post<Requirement>(`/api/requirements/${id}/close`, { reason: reason ?? '' }),
  // Replace the requirement's full tag list. Server normalizes (trim /
  // dedupe / length- and count-cap) before persisting, so a UI error is
  // caught by the response rather than corrupting the JSON column.
  updateTags: (id: string, tags: string[]) =>
    api.put<Requirement>(`/api/requirements/${id}/tags`, { tags }),
  // Replace the requirement's preset mark list (important / follow_up /
  // blocked / at_risk). Server normalizes against MarkWhitelist (unknown
  // values silently dropped) + count-cap (max 5). Marks affect list
  // sort order — rows with any mark float above unmarked rows.
  updateMarks: (id: string, marks: string[]) =>
    api.put<Requirement>(`/api/requirements/${id}/marks`, { marks }),
  // Nest a requirement under a master requirement; '' detaches it. The
  // server enforces same-project / one-level rules and returns 400 otherwise.
  setParent: (id: string, parentId: string) =>
    api.put<Requirement>(`/api/requirements/${id}/parent`, { parent_id: parentId }),
  // Read the resolved reference set: the references the user picked directly
  // plus the ones inherited from the master requirement. The display fields
  // (title / status / kind / project) come back for the UI; the referenced
  // requirements' bodies do NOT — those are injected into the design prompt
  // server-side.
  getReferences: (id: string) =>
    api.get<RequirementReference[]>(`/api/requirements/${id}/references`),
  // Replace the **direct** reference set in one call. The response is the
  // resolved set (direct + inherited), so the UI refreshes its chips from a
  // single round-trip. Only the id + note are sent — the origin is derived
  // server-side, and an inherited entry must never be written back as a
  // direct one.
  setReferences: (id: string, references: RequirementReferenceInput[]) =>
    api.put<RequirementReference[]>(`/api/requirements/${id}/references`, { references }),
  // ── 方案拆分 ────────────────────────────────────────────────────────────
  // split: start the AI split. Returns { job_id }; the candidate list arrives
  // on the job's SSE stream (splitStreamUrl). The terminal job_done frame
  // carries `result.tasks` (an object with a tasks array) plus
  // `error_message` (the backend's user-visible failure reason).
  //
  // agent_server_id — 用户在弹窗里选的执行环境（空 = 本机执行）。后端按它
  // 分流本地 claude CLI / 远端 nova-agent-worker（见 requirement_split.go）。
  split: (id: string, body: { model?: string; claude_config_id?: string; agent_server_id?: string; effort?: string } = {}) =>
    api.post<{ job_id: string }>(`/api/requirements/${id}/split`, body),
  // confirmSplit: persist the user-confirmed candidates as sub-requirements.
  // The whole batch lands in one transaction (children + dependency edges +
  // the master's dev_delegated flag).
  //
  // signal — optional AbortSignal. The confirm prepares the stack-bottom
  // branch and PUSHES it to origin, so the request can take a while on a slow
  // or unreachable remote; the caller aborts it instead of spinning forever.
  //
  // replace_existing — explicit authorization to discard the previous split
  // batch. The backend refuses (SPLIT_ALREADY_SPLIT) when the requirement
  // already has children and this flag is absent, so a re-split always needs
  // the user's confirmation.
  confirmSplit: (id: string, body: { tasks: SplitTaskCandidate[]; references?: [number, number][]; source_branch?: string; replace_existing?: boolean }, signal?: AbortSignal) =>
    api.post<SplitConfirmResult>(`/api/requirements/${id}/split/confirm`, body, signal ? { signal } : undefined),
  // listChildren: the requirement's sub-requirements + their dependency edges.
  listChildren: (id: string) =>
    api.get<RequirementChildList>(`/api/requirements/${id}/children`),
  // splitStreamUrl: the SSE endpoint for a split job. Dedicated (not the
  // shared /api/wizard/jobs/{id}/stream) because only this flow hands a
  // structured payload on the terminal frame.
  splitStreamUrl: (id: string, jobId: string) =>
    `${API_BASE}/api/requirements/${id}/split/${jobId}/stream`,
  // splitState: 最近一次拆分的状态（状态 / 候选 / 失败原因）。
  //
  // 弹窗挂载时先查它，据此决定进入「配置 / 运行中 / 候选复核」哪个阶段 ——
  // 关掉弹窗再打开时能看到上一轮拆分，而不是被迫重跑一次。
  //
  // 「没跑过」是正常状态：后端回 200 + {status:"none"}，不是 404。
  splitState: (id: string) =>
    api.get<SplitRunState>(`/api/requirements/${id}/split/state`),
  // Promote a finished Issue or Idea into a Requirement. Only one-way (issue/idea → requirement);
  // the backend validates the rule and rejects everything else with a 400.
  updateKind: (id: string, kind: Kind) =>
    api.patch<Requirement>(`/api/requirements/${id}/kind`, { kind }),
  delete: (id: string) => api.delete<{ status: string }>(`/api/requirements/${id}`),
  // Alias of delete() — same backend route. Preferred name in the new
  // RichDescriptionEditor draft-cleanup path to keep the call site free of
  // the `delete` keyword (which clashes visually with "delete an attachment
  // from a list").
  remove: (id: string) => api.delete<{ status: string }>(`/api/requirements/${id}`),
  // Batch delete — removes several requirements in one request. Unlike the
  // single-id delete, a partial failure is NOT an HTTP error: the backend
  // reports per-row outcomes, so the caller always gets {deleted, failed[]}
  // and decides how to surface a mixed result. `failed` is `[]` or null
  // depending on whether any row failed, hence the null in the union.
  batchDelete: (ids: string[]) =>
    api.post<{ deleted: number; failed: { id: string; message: string }[] | null }>(
      '/api/requirements/batch-delete',
      { ids },
    ),
  // Drop the stored claude analyst session so the next chat turn starts fresh
  // instead of resuming a broken / over-long conversation.
  clearAnalysisSession: (id: string) =>
    api.delete<{ status: string }>(`/api/requirements/${id}/analysis-session`),
  // Archive a finished ("done") requirement into the project knowledge base
  // (final requirement + design docs). Returns the created/updated knowledge row.
  archive: (id: string) =>
    api.post<KnowledgeItem>(`/api/requirements/${id}/archive`, {}),
  // Reverse archive: status returns to "done" and the knowledge entry is removed.
  unarchive: (id: string) =>
    api.post<Requirement>(`/api/requirements/${id}/unarchive`, {}),
  // Wiki-kind archive: persists the wiki_docs Markdown body into the
  // project's knowledge table (source_type='wiki_doc', category='wiki_doc')
  // and moves the requirement status to "archived". Distinct from
  // archive() above (which is bound to status='done' + design_docs). The
  // detail page wires this to the "归档到知识库" button on wiki rows.
  wikiArchive: (id: string) =>
    api.post<KnowledgeItem>(`/api/requirements/${id}/wiki-archive`, {}),
  // Wiki unarchive: status returns to "designed", knowledge row deleted.
  // The wiki_docs body is preserved on the requirement so a re-archive
  // produces the same knowledge entry byte-for-byte.
  wikiUnarchive: (id: string) =>
    api.post<Requirement>(`/api/requirements/${id}/wiki-unarchive`, {}),
  // Wiki generate: kicks off the plan-mode "生成知识库文档" claude run via
  // a JobStore job. Returns { job_id } the caller streams via
  // /api/wizard/jobs/{id}/stream. Same shape as the wizard's
  // architect-design / start-coding entries.
  // sync_mode is only honored when agent_server_id is set: '' = origin
  // clone/push, 'local' = git bundle over SFTP.
  generateWikiDoc: (id: string, opts: { model?: string; claude_config_id?: string; agent_server_id?: string; read_knowledge?: boolean; sync_mode?: '' | 'local'; effort?: string } = {}) =>
    api.post<{ job_id: string }>(`/api/wizard/wiki/generate`, { requirement_id: id, ...opts }),
  // PromoteFromIdea: summarize an idea's accumulated discussion (description +
  // chat history + acceptance_criteria) into a brand-new requirement row. The
  // original idea keeps its own kind + status; only the new row carries
  // source_requirement_id back to the idea. The backend returns 422 with
  // code "NOT_CONVERGED" when the LLM decides the discussion didn't converge
  // into a concrete feature yet — the modal turns that into a friendlier
  // "not converged yet" message and lets the user keep chatting before
  // retrying.
  //
  // When opts.design is supplied, the backend flips skip_analysis on the new
  // row and kicks off the architect-design stage immediately, terminaling at
  // status='designed'. The dispatched JobStore job id lands on
  // Requirement.design_job_id; dispatch failure surfaces on
  // Requirement.launch_error (mirroring Create's launch-error pattern). See
  // PromoteDesignConfig for the body shape.
  promoteFromIdea: (id: string, opts?: { design?: PromoteDesignConfig }) => {
    const body = opts?.design ? { design: opts.design } : {};
    return api.post<Requirement>(`/api/requirements/${id}/promote`, body);
  },
  // Calendar view: 瘦 SELECT + 日期范围过滤 + scheduled_run_at 派生字段。
  // from/to 接受 "YYYY-MM-DD" 或 RFC3339；不传则后端默认当月窗口。返回
  // 数组只包含「与 [from, to) 窗口」有交集的需求（包含跨天条）。
  calendar: (params: { from: string; to: string; project_id?: string; kind?: string }) => {
    const q = new URLSearchParams();
    q.set('from', params.from);
    q.set('to', params.to);
    if (params.project_id) q.set('project_id', params.project_id);
    if (params.kind) q.set('kind', params.kind);
    return api.get<Requirement[]>(`/api/requirements/calendar?${q.toString()}`);
  },
  // 排期写入：拖拽/编辑后调用。传入 null 清除对应字段（全 null = 回到
  // created_at 锚点）。
  updateSchedule: (id: string, body: { planned_start_at?: string | null; planned_end_at?: string | null }) =>
    api.patch<Requirement>(`/api/requirements/${id}/schedule`, body),
  // Parse a local file (Markdown / PDF / DOCX / TXT) and return its content
  // as a plain-text / Markdown string suitable for pre-filling the description
  // box. Stateless: no DB row is created.
  parseFile: (file: File): Promise<{ content: string }> => {
    const fd = new FormData();
    fd.append('file', file);
    return api.upload<{ content: string }>('/api/requirements/parse-file', fd);
  },
};

/**
 * Per-stage context-compression record returned by
 * GET /api/wizard/requirement/{id}/context-summary?step=… and embedded in the
 * `done` event of POST /api/wizard/compress-context. The frontend uses
 * `summary` (Chinese summary produced by claude) to render a preview modal;
 * `compressed_at` is the ISO timestamp the row was written, used as a stable
 * key in the requirement header badge.
 */
export interface ContextSummary {
  requirement_id: string;
  step: 'analyst_chat' | 'architect_design' | 'coding' | 'adjust_coding';
  summary: string;
  compressed_at: string | null;
}

/**
 * wizardApi — long-running / SSE wizard operations that aren't covered by
 * the static CRUD endpoints on `requirementsApi`. The two endpoints here
 * back the compress-context button in each chat component: `compressContext`
 * runs a one-shot claude turn that summarizes the session and persists it
 * to the requirements row, while `getContextSummary` reads the persisted
 * summary back for the preview modal and the requirement-detail badge.
 */

/**
 * Request shape for POST /api/wizard/start-coding. The frontend's call
 * sites currently inline this body (RequirementDetail, WizardPage), but
 * keeping a typed shape here documents the contract and lets the type
 * checker flag drift. `claude_config_id` is the user-picked claude_configs
 * row id from the ModelSelect config dropdown; sending it explicitly fixes
 * the "BASE URL doesn't match selected model" bug.
 */
export interface StartCodingReq {
  project_path: string;
  requirement_title: string;
  requirement_desc: string;
  requirement_id?: string;
  branch_name?: string;
  base_branch?: string;
  /** Per-request model override; empty = role's configured model. */
  model?: string;
  /**
   * Per-request claude_configs row id; empty = backend resolves via
   * resolveConfigIDForRun (model owner > role binding > global active).
   */
  claude_config_id?: string;
  read_knowledge?: boolean;
  /** Empty = local execution; non-empty = route through that Agent server. */
  agent_server_id?: string;
  /** false = developer persona direct implementation; true = sub-task split. */
  split_tasks?: boolean;
  /**
   * Reasoning-effort tier (claude CLI --effort) for this run. Empty = the
   * configured 「开发实现」 stage default.
   */
  effort?: string;
  // 三个独立 stage 开关 — commit / push / PR 各自分离。前端分支弹窗
  // (RequirementDetail) 与 LaunchPlanSection 已切到这三个字段;后端在
  // 三个字段全部未传时回退到遗留的 auto_push_pr 兼容老客户端。
  auto_commit?: boolean;
  auto_push?: boolean;
  auto_create_pr?: boolean;
  /**
   * LEGACY: composite "do everything" toggle kept for older clients and the
   * issue-monitor path. New code sends the three stage flags above instead;
   * backend treats a non-nil auto_push_pr as "all three stages ON".
   * Undefined = backend keeps the requirement row's persisted value.
   */
  auto_push_pr?: boolean;
  /**
   * v0.6.x 不创建分支开关。true 时后端跳过 worktree 创建与 PR 创建,
   * commit / push 直接到 base 分支。配合 base_branch 一同传;
   * branch_name 此时留空(后端也不再派生 feat/req_xxx)。
   * Undefined = 沿用需求行的持久化值(DB default = false)。
   * 与 agent_server_id 互斥 — 后端前置拒绝 no_branch + agent_server。
   */
  no_branch?: boolean;
  /**
   * Coding session threading strategy. 'session' = fork the design/analysis
   * session (legacy default, Claude inherits the conversation). 'design' =
   * fresh session, hand the stored design doc to the agent via the -p
   * prompt (the new default, the frontend always sends this). '' is kept
   * for backward compatibility with external clients that predate the UI
   * change — the backend still falls back to the persisted value or
   * 'session' when an empty string is received.
   */
  dev_mode?: '' | 'session' | 'design';
  /**
   * Agent-server code-transport strategy (only meaningful when
   * agent_server_id is set). 'remote'/'' = origin clone/push (legacy). 'local'
   * = git-bundle over SFTP for a self-hosted repo with no reachable remote.
   * Empty/undefined = backend infers it from the project's remote_url (empty
   * remote_url → local). Persisted so follow-up actions reuse it.
   */
  sync_mode?: '' | 'local' | 'remote';
}

/**
 * Request shape for POST /api/wizard/requirements/{id}/design-and-coding.
 * The backend (wizard_immediate.go) chains architect-design → start-coding
 * synchronously server-side and only writes to the `requirements` row
 * (never `scheduled_tasks`). All fields are optional; empty strings /
 * omitted booleans fall back to backend defaults (role model, project
 * default_branch, etc.). Mirrors the column set on `scheduled_tasks` for
 * the design_and_coding case minus the `run_at` column.
 */
export interface DesignCodingImmediateReq {
  read_knowledge?: boolean;
  design_model?: string;
  /** design stage's claude_configs row id; '' = backend resolves. */
  design_claude_config_id?: string;
  /** design stage Agent server; '' = local execution. */
  design_agent_server_id?: string;
  coding_model?: string;
  /** coding stage's claude_configs row id; '' = backend resolves. */
  coding_claude_config_id?: string;
  /** coding stage Agent server; '' = local execution. */
  coding_agent_server_id?: string;
  /** Reasoning-effort tier for the design stage (claude CLI --effort). */
  design_effort?: string;
  /** Reasoning-effort tier for the coding stage (claude CLI --effort). */
  coding_effort?: string;
  branch_name?: string;
  base_branch?: string;
  split_tasks?: boolean;
  // 三 stage 独立开关,语义与 StartCoding request 一致。
  auto_commit?: boolean;
  auto_push?: boolean;
  auto_create_pr?: boolean;
  /** LEGACY composite toggle — same semantics as StartCoding request. */
  auto_push_pr?: boolean;
  /** v0.6.x 不创建分支开关。配合 base_branch 一同传;空值=保留行值。 */
  no_branch?: boolean;
  dev_mode?: '' | 'session' | 'design';
  sync_mode?: '' | 'local' | 'remote';
  /**
   * Designer-context toggle for the design stage. true = the architect
   * persona is NOT injected (no --append-system-prompt at all).
   * false / omitted = keep the role prompt (historical behaviour).
   * Only affects the design stage.
   */
  skip_role_context?: boolean;
}

export interface DesignCodingImmediateResp {
  /** JobStore id for the design stage. The chained coding job's id will
   * land on `requirements.coding_job_id` once coding kicks off, and the
   * existing active-jobs poll picks it up without further round-trips. */
  design_job_id: string;
}

/**
 * Body sent to POST /api/requirements/{id}/promote when the user opts into
 * 「同时生成技术方案」. Mirrors DesignCodingImmediateReq's design_* fields;
 * the backend's promoteFromIdeaReq actually accepts the full
 * designCodingImmediateReq struct but ignores the Coding-star / Branch-star /
 * SplitTasks / AutoPushPR / DevMode / SyncMode fields on this path — we expose
 * only the four relevant inputs here so callers (the SummarizeToRequirementModal)
 * can't accidentally request a chained coding stage they didn't ask for.
 */
export interface PromoteDesignConfig {
  read_knowledge?: boolean;
  design_model?: string;
  /** design stage's claude_configs row id; '' = backend resolves. */
  design_claude_config_id?: string;
  /** design stage Agent server; '' = local execution. */
  design_agent_server_id?: string;
  /** Reasoning-effort tier for the design stage (claude CLI --effort). */
  design_effort?: string;
}

/**
 * Response shape for promote. The backend writes 201 with {data: Requirement};
 * extra fields (DesignJobID, LaunchError) live on the Requirement row itself,
 * mirroring Create's LaunchMode/LaunchScheduleID/LaunchError pattern.
 * PromoteFromIdeaResp is provided as a top-level mirror for callers that
 * prefer not to unwrap `data`; the modal currently reads `data.*` directly.
 */
export interface PromoteFromIdeaResp {
  data: Requirement;
}

export const wizardApi = {
  /**
   * Trigger claude to compress the current stage's conversation into a short
   * Chinese summary, persist it on `requirements.{step}_context_summary`,
   * stamp `*_compressed_at`, and clear the matching session_id so the next
   * turn sees a fresh context window.
   *
   * `step` is one of "analyst_chat" | "architect_design" | "coding" — the
   * chat components send the value they used as their `usageCtx.Step`.
   * Returns the compressed ContextSummary so the UI can refresh its badge
   * without a second round-trip.
   */
  compressContext: (requirementId: string, step: string) =>
    api.post<ContextSummary>('/api/wizard/compress-context', {
      requirement_id: requirementId,
      step,
    }),
  /**
   * Immediately fire the chained "design + coding" run for one requirement
   * (parallel to scheduled_tasks.task_type='design_and_coding', but without
   * persisting a scheduled row). The backend returns the design stage's
   * JobStore id synchronously; the parent should hand that id to
   * streamDesignJob so the design SSE picks up immediately. The coding
   * stage starts server-side once design finishes; its job id lands on
   * `requirements.coding_job_id` and the page's active-jobs poll picks it
   * up without any extra wiring here.
   */
  startDesignAndCoding: (requirementId: string, body: DesignCodingImmediateReq) =>
    api.post<DesignCodingImmediateResp>(
      `/api/wizard/requirements/${requirementId}/design-and-coding`,
      body,
    ),
  /**
   * Fetch the persisted compression summary for one stage. Returns an
   * empty summary + null timestamp when the stage has never been
   * compressed — the chat components check this before showing the
   * "compressed" badge.
   */
  getContextSummary: (requirementId: string, step: string) =>
    api.get<ContextSummary>(
      `/api/wizard/requirement/${requirementId}/context-summary?step=${encodeURIComponent(step)}`,
    ),
  /**
   * Snapshot of a finished background wizard job. Backs the schedule log
   * popup — when a scheduled design/coding run finishes, the SchedulesPage
   * view-log button fetches this and renders the log lines inline (the
   * durable job_logs row persists across backend restarts). The wizard's
   * StreamJob SSE uses the same handler internally for live progress.
   */
  getJob: (jobId: string) => api.get<RunJob>(`/api/wizard/jobs/${jobId}`),
  /**
   * Snapshot of all currently-running wizard jobs (across every project in
   * this backend process). Used by the requirement list / detail pages to
   * a working badge on rows whose requirement_id appears in the
   * returned set. Backed by GET /api/wizard/active-jobs which walks the
   * in-memory JobStore ring buffer (cap 50). 5s polling cadence on the
   * frontend — see RequirementDetail / ProjectDetail useEffect.
   */
  listActiveJobs: () => api.get<{ jobs: ActiveJob[] }>('/api/wizard/active-jobs'),
  /**
   * Import an externally-authored Markdown plan (ChatGPT / DeepSeek /
   * Gemini) as the requirement's design_docs. Bypasses Claude / JobStore
   * / SSE — a single synchronous PUT that lands the user in status=
   * "designed" with the plan ready to render. Used by the
   * ImportDesignDialog after the user confirms a paste or file upload.
   *
   * `source` is "paste" or "file" — only used server-side for log
   * observability, not for branching.
   */
  importDesign: (requirementId: string, content: string, source: 'paste' | 'file') =>
    api.put<Requirement>('/api/wizard/import-design', {
      requirement_id: requirementId,
      content,
      source,
    }),
  /**
   * Multipart companion to importDesign: accepts a .md / .markdown / .txt
   * upload and returns the raw text as `{content: string}` WITHOUT
   * persisting. The frontend hands the returned content back to
   * importDesign on user confirmation, so the validation pipeline (wiki
   * reject, busy job, size cap) runs once at the persist boundary instead
   * of twice. Caps: 2 MB hard, only the three text formats above.
   */
  importDesignFile: (file: File) => {
    const fd = new FormData();
    fd.append('file', file);
    return api.upload<{ content: string }>('/api/wizard/import-design-file', fd);
  },
  /**
   * 继续设计 — resume an INTERRUPTED architect-design run (--resume
   * requirements.design_session_id) and ask Claude to finish the plan instead
   * of regenerating from scratch. The backend takes the execution environment
   * from the requirement row (model / Claude config / Agent server / base
   * branch), so only the designer-context toggle travels in the body. Returns
   * a job id; the caller streams it through the shared
   * GET /api/wizard/jobs/{id}/stream channel (same as architect-design).
   *
   * 409 INVALID_STATUS when the requirement is not in `designing` (designed /
   * developing must use 重新生成方案), 409 NO_SESSION when there is no design
   * session to resume, 400 KIND_NOT_SUPPORTED for wiki rows.
   */
  continueDesign: (requirementId: string, skipRoleContext: boolean) =>
    api.post<{ job_id: string }>('/api/wizard/continue-design', {
      requirement_id: requirementId,
      skip_role_context: skipRoleContext,
    }),
  // ── 重新生成 + 版本历史 ──────────────────────────────────────────────────
  // Parallel to codeReviewsApi.regenerate / listRevisions / getRevision /
  // restoreRevision. The list endpoint also returns the requirement's
  // current_revision + current_session_id so the UI can render "v3 of 5"
  // without a second round-trip; restore returns the freshly-loaded
  // Requirement so the page can swap it into local state immediately
  // (mirrors the importDesign response shape).
  listDesignRevisions: (requirementId: string) =>
    api.get<{
      revisions: DesignRevision[];
      current_revision: number;
      current_session_id: string;
    }>(`/api/requirements/${requirementId}/design-revisions`),
  getDesignRevision: (requirementId: string, revNo: number) =>
    api.get<DesignRevision>(`/api/requirements/${requirementId}/design-revisions/${revNo}`),
  restoreDesignRevision: (requirementId: string, revNo: number) =>
    api.post<Requirement>(
      `/api/requirements/${requirementId}/design-revisions/${revNo}/restore`,
      {},
    ),
};

/**
 * Per-job projection returned by GET /api/wizard/active-jobs. Intentionally
 * minimal — the frontend only needs to know "is requirement X being worked
 * on right now?" so we surface only id + requirement_id + status + the
 * free-form type label. `status` is always "running" while the job is in
 * the ring buffer (finished jobs are filtered out server-side).
 */
export interface ActiveJob {
  job_id: string;
  requirement_id: string;
  status: 'running';
  type: string;
  error_kind?: string;
}

export interface RunStatus {
  status: 'running' | 'done' | 'error' | 'stopped';
  job_id: string | null;
  exit_code?: number;
  log: { type: string; content: string }[];
  started_at?: string;
  finished_at?: string;
  compose_file?: string;
  // error_kind distinguishes terminal failure modes from the backend's
  // store.Job.ErrorKind. Currently known values: "stalled" (runClaudeStream's
  // stall watchdog killed the subprocess after no new stdout for the
  // configured window — usually a long-IO pause rather than a hard error).
  // The UI uses this to render a distinct amber "stalled" banner with a
  // retry CTA instead of the generic red error block.
  error_kind?: string;
}

export interface RunJob {
  job_id: string;
  status: 'running' | 'done' | 'error';
  exit_code: number;
  log: { type: string; content: string }[];
  // Effective model the claude CLI ran with (display value, may be the
  // DefaultModelLabel literal). Present for review jobs; empty for wizard jobs that
  // predate the column or were never given one.
  model?: string;
  // Machine-readable failure reason: "stalled" (the stream went silent and
  // the watchdog killed it), "idle-timeout" (the rolling idle ctx cancelled
  // the run) or "terminated" (we stopped it ourselves before it produced a
  // result). Empty for a successful job.
  error_kind?: string;
  started_at: string;
  finished_at: string;
}

export const runnerApi = {
  start: (projectId: string) =>
    api.post<{ job_id: string }>(`/api/projects/${projectId}/run/start`, {}),
  stop: (projectId: string) =>
    api.post<{ status: string }>(`/api/projects/${projectId}/run/stop`, {}),
  status: (projectId: string) =>
    api.get<RunStatus>(`/api/projects/${projectId}/run/status`),
  getJob: (jobId: string) =>
    api.get<RunJob>(`/api/wizard/jobs/${jobId}`),
};

// Merge / PR step (post-coding merge). Local merge into a target branch with
// AI-assisted conflict resolution, or push + create-PR link. Long work runs as
// a JobStore job streamed via the shared /api/wizard/jobs/{id} endpoints.
export interface MergeState {
  is_git: boolean;
  requirement_id?: string;
  dev_branch: string;
  target_branch: string;
  uncommitted_count: number;
  uncommitted_files: string[];
  ahead: number;
  behind: number;
  has_remote: boolean;
  remote_url: string;
  platform: string;
  pr_url: string;
  mid_merge: boolean;
  conflict_files: string[];
  worktree_path?: string;
  // v0.6.x 不创建分支标记。true 时前端隐藏 PR CTA,改显示
  // 「已直接在 base 分支完成」(后端 dev_branch==target_branch)。
  no_branch?: boolean;
}
export const mergeApi = {
  state: (reqId: string) => api.get<MergeState>(`/api/requirements/${reqId}/merge/state`),
  local: (reqId: string, body: { target_branch?: string; commit_message?: string; delete_branch?: boolean }) =>
    api.post<{ job_id: string }>(`/api/requirements/${reqId}/merge/local`, body),
  abort: (reqId: string) => api.post<{ ok: boolean }>(`/api/requirements/${reqId}/merge/abort`, {}),
  cont: (reqId: string) => api.post<{ job_id: string }>(`/api/requirements/${reqId}/merge/continue`, {}),
  resolve: (reqId: string) => api.post<{ job_id: string }>(`/api/requirements/${reqId}/merge/resolve`, {}),
  // Push + create PR is now delegated to a sub-task. The backend returns the
  // usual job_id (for the live SSE stream of the child agent) PLUS the
  // sub_task_id so the SubTaskPanel can pick the row up via its periodic
  // poll and render the artifact Markdown / model badge after completion.
  // Existing callers can still use job_id directly; sub_task_id is read by
  // RequirementDetail so the panel refreshes the moment the row appears.
  push: (reqId: string, body: { commit_message?: string; model?: string }) =>
    api.post<{ job_id: string; sub_task_id: string }>(`/api/requirements/${reqId}/merge/push`, body),
  cleanup: (reqId: string, body: { force?: boolean }) =>
    api.post<{ ok: boolean }>(`/api/requirements/${reqId}/worktree/cleanup`, body),
  jobStreamUrl: (jobId: string) => `${API_BASE}/api/wizard/jobs/${jobId}/stream`,
  jobUrl: (jobId: string) => `${API_BASE}/api/wizard/jobs/${jobId}`,
};

// Pull Requests (from platform API)
export interface PR {
  number: number;
  title: string;
  body: string;
  author: string;
  head_branch: string;
  base_branch: string;
  state: string;
  html_url: string;
  updated_at: string;
}

export interface PRListResponse {
  configured: boolean;
  prs: PR[];
}

export const reviewApi = {
  listPRs: (projectId: string) =>
    api.get<PRListResponse>(`/api/projects/${projectId}/prs`),
  // `binding` carries the Review toolbar's model / claude-config / agent-server
  // picks. Omitting it keeps the legacy behaviour (reviewer role model, 本地).
  startReview: (projectId: string, branch: string, baseBranch: string, prNumber: number, prTitle: string, extraRequirements?: string, binding?: CodeReviewRunBinding) =>
    api.post<{ job_id: string }>(`/api/projects/${projectId}/prs/review`, {
      branch,
      base_branch: baseBranch,
      pr_number: prNumber,
      pr_title: prTitle,
      extra_requirements: extraRequirements ?? '',
      ...(binding ?? {}),
    }),
  streamJobUrl: (projectId: string, jobId: string) =>
    `${API_BASE}/api/projects/${projectId}/prs/jobs/${jobId}/stream`,
  submitComment: (projectId: string, prNumber: number, body: string) =>
    api.post<{ status: string }>(`/api/projects/${projectId}/prs/${prNumber}/comment`, { body }),
};

// ── Branch Review sessions ──────────────────────────────────────────────────
//
// A CodeReview is a persisted Review session: the owner of its attachments,
// the carrier of the user-written description ("本次改动的目标是…"), and the
// landing spot for the graded report. Branch reviews are composed in the UI
// (create draft → describe → attach → start); PR reviews are created
// server-side by the legacy reviewApi.startReview and show up in the same
// history list.
//
// The run itself streams over reviewApi.streamJobUrl — there is no separate
// SSE channel for branch reviews.
export type CodeReviewStatus = 'draft' | 'running' | 'done' | 'error';
export type CodeReviewType = 'branch' | 'pr' | 'requirement' | 'acceptance';
/** Grading ladder. P2 is intentionally unused — see prompt/review.go. */
export type ReviewSeverity = 'P0' | 'P1' | 'P3';
/** '' means the model didn't answer the 目标达成 question. */
export type GoalMet = 'yes' | 'partial' | 'no' | '';

export interface ReviewFinding {
  severity: ReviewSeverity;
  file: string;
  line: string;        // "42" or "12-20" or ""
  title: string;
  detail: string;
  suggestion: string;
}

/** Per-criterion verdict. 'unknown' = the reviewer could not check it. */
export type GoalCheckStatus = 'yes' | 'partial' | 'no' | 'unknown';

/**
 * One row of the 目标达成 evidence table: an acceptance point taken from the
 * user's 改动目标, the verdict for it, and what that verdict rests on (a
 * `file:line`, a log line from an uploaded run log, a section of an attached
 * doc). Optional by contract — see CodeReview.goal_checks_json.
 */
export interface GoalCheck {
  criterion: string;
  status: GoalCheckStatus;
  evidence: string;
}

export interface CodeReview {
  id: string;
  project_id: string;
  /**
   * Reasoning-effort tier (claude CLI --effort) this review ran at. Empty
   * on legacy rows. A follow-up / regeneration INHERITS this tier so the
   * answer comes back at the same depth the report was written at.
   */
  effort?: string;
  review_type: CodeReviewType;
  branch: string;
  base_branch: string;
  pr_number: number;
  title: string;
  description: string;
  status: CodeReviewStatus;
  job_id: string;
  /** Markdown report with the trailing JSON contract block stripped. */
  result_md: string;
  /** JSON-encoded ReviewFinding[]; '' when the model broke the contract. */
  findings_json: string;
  /**
   * Where the structured findings came from: 'contract' (the report's
   * trailing json block), 'markdown' (the report's own P0/P1/P3 sections)
   * or 'llm' (the AI extractor). '' = no structured findings at all.
   */
  findings_source?: string;
  p0_count: number;
  p1_count: number;
  p3_count: number;
  goal_met: GoalMet;
  /**
   * JSON-encoded GoalCheck[] — the per-criterion evidence behind goal_met.
   * '' when the model answered only the one-word verdict, which is allowed
   * by the contract; the verdict chip still renders.
   */
  goal_checks_json: string;
  /**
   * JSON-encoded AcceptanceSummary — the structured result of an acceptance
   * check session (review_type='acceptance'). '' on every ordinary Review
   * row, and also '' when the model broke the contract (the report is then
   * rendered as plain Markdown).
   */
  acceptance_json?: string;
  /**
   * Which version of the report this row currently holds (1-based). 0 on a
   * draft that has never produced one. Older versions stay readable through
   * codeReviewsApi.listRevisions / getRevision.
   */
  revision_no: number;
  /**
   * Model binding: the user's pick from the Review toolbar, overwritten with
   * the effective model once a run starts (may therefore come back as the
   * DefaultModelLabel literal, which ModelSelect maps to '').
   */
  model: string;
  /** claude_configs row the gateway sources auth + base URL from ('' = role / active). */
  claude_config_id: string;
  /** Execution environment: '' = 本地, otherwise an agent_servers.id. */
  agent_server_id: string;
  /**
   * The requirement this review belongs to. '' = a project-level review
   * (every pre-existing row). Set on review_type='requirement' rows, which
   * the requirement detail page launches as a SUB-TASK.
   */
  requirement_id?: string;
  /**
   * The AI persona (roles.key) the review ran under — the identity the user
   * picked in the requirement page. '' = the default 'reviewer' persona.
   */
  role_key?: string;
  /**
   * claude session id of the review's last run. Follow-up questions resume
   * it; '' means a 追问 will run fresh with the report pasted into its prompt
   * (older rows, or a run that never reported a session).
   */
  claude_session_id: string;
  /**
   * The auto-iteration chain's configuration and state for this round.
   *
   * `auto_iterate_rounds` is how many EXTRA rounds the chain runs after the
   * first one (the total is 1 + rounds). `auto_iterate_state` is '' for a
   * review that is not part of a chain, otherwise 'current' | 'advanced' |
   * 'converged' | 'stopped'. `auto_iterate_note` is the machine-readable
   * reason a chain stopped ('converged' | 'max_rounds' | 'fix_failed' |
   * 'no_findings' | 'review_failed') — the UI maps it to a localized
   * sentence.
   */
  auto_iterate_rounds?: number;
  auto_iterate_state?: string;
  auto_iterate_note?: string;
  created_by: string;
  created_at: string;
  updated_at: string;
  finished_at?: string;
}

export type FollowupStatus = 'running' | 'done' | 'error';

/**
 * One 追问 turn on a finished review: the user's question and the model's
 * answer. Persisted server-side, so reopening a review from history brings
 * the whole thread back (the live stream itself is memory-only).
 *
 * `answer` doubles as the failure message when status is 'error' — the thread
 * shows what went wrong instead of an empty bubble.
 */
export interface CodeReviewFollowup {
  id: string;
  review_id: string;
  question: string;
  answer: string;
  status: FollowupStatus;
  job_id: string;
  model: string;
  /** true when the turn continued the review's claude session. */
  resumed: boolean;
  created_by: string;
  created_at: string;
  updated_at: string;
  finished_at?: string;
}

/**
 * Decodes CodeReview.findings_json. Returns [] for the degraded case (empty
 * or malformed), which is exactly when the UI should fall back to rendering
 * result_md as plain Markdown.
 */
export function parseReviewFindings(review: Pick<CodeReview, 'findings_json'> | null | undefined): ReviewFinding[] {
  if (!review?.findings_json) return [];
  try {
    const parsed = JSON.parse(review.findings_json);
    return Array.isArray(parsed) ? (parsed as ReviewFinding[]) : [];
  } catch {
    return [];
  }
}

// ── 阶段答疑 (Stage Q&A Chat) ──────────────────────────────────────────────

/**
 * Which production conversation a Q&A thread asks about: the 方案设计会话
 * (design) or the 开发会话 (coding).
 */
export type QAStage = 'design' | 'coding';

export type QATurnStatus = 'running' | 'done' | 'error';

/**
 * One question-and-answer turn of a stage Q&A thread.
 *
 * The thread is persisted server-side (one row per turn), so it survives a
 * page refresh and a backend restart — the live SSE stream is memory-only
 * and is used just for progress feedback.
 *
 * `answer` doubles as the failure message when status is 'error', so the
 * thread shows what went wrong instead of an empty bubble.
 */
export interface RequirementQATurn {
  id: string;
  requirement_id: string;
  stage: QAStage;
  question: string;
  answer: string;
  status: QATurnStatus;
  /** JobStore id of this turn's run — lets the UI re-attach to the SSE
   *  stream after a refresh while the turn is still running. */
  job_id: string;
  model: string;
  /** The Q&A session this turn ran in. */
  session_id: string;
  /** The stage session this thread was forked from. A mismatch against the
   *  requirement's current stage session means the stage was re-run and the
   *  next question forks again — the UI renders a divider there. */
  source_session_id: string;
  /** true when the turn continued a session that held the forked context.
   *  false means the answer came from a degraded run seeded with the plan
   *  document — still useful, but shallower. */
  resumed: boolean;

  /** Failure classification of a failed turn (empty-result /
   *  empty-result-after-fallback / stale-session / fork-guard / cli-crash /
   *  timeout). Empty on success. */
  error_kind?: string;
  created_by: string;
  created_at: string;
  updated_at: string;
  finished_at?: string;
}

/**
 * Decodes CodeReview.goal_checks_json. Empty is the normal case for reports
 * written before the evidence table was part of the contract, and for models
 * that answered only `goal_met` — callers render the verdict chip alone.
 */
export function parseGoalChecks(review: Pick<CodeReview, 'goal_checks_json'> | null | undefined): GoalCheck[] {
  if (!review?.goal_checks_json) return [];
  try {
    const parsed = JSON.parse(review.goal_checks_json);
    return Array.isArray(parsed) ? (parsed as GoalCheck[]) : [];
  } catch {
    return [];
  }
}

// ── Acceptance check ──────────────────────────────────────────────────────
//
// The structured result of one acceptance check on a master requirement
// whose development was delegated to its split children.
//
// It answers four questions: did the children reach the master's goal, how
// far did each acceptance point get, what is still missing, and should the
// master be split further.

/** The overall conclusion of an acceptance check. */
export type AcceptanceVerdict = 'yes' | 'partial' | 'no' | '';
/**
 * The per-criterion verdict. 'unknown' is a real outcome — the check could
 * not see the implementation (the sub-requirement never entered development,
 * or its code is not on this machine).
 */
export type AcceptanceCheckStatus = 'yes' | 'partial' | 'no' | 'unknown';

/**
 * The development state of a sub-requirement at check time.
 *
 * It is what keeps "not written yet" and "not implemented" apart: a check
 * runs mid-flight all the time, and a point owned by a child that is still
 * being developed is pending, not failed.
 */
export type AcceptanceChildStage =
  | 'done'          // finished — its delivery is final
  | 'in_progress'   // still being developed — the directory is a partial snapshot
  | 'not_started'   // never entered development — nothing to read
  | 'unavailable'   // being developed elsewhere — nothing to read here
  | '';             // unknown (not attributable to a child)

/** One sub-requirement as the acceptance check saw it. */
export interface AcceptanceChild {
  child_id: string;
  child_title: string;
  /** The sub-requirement's raw status ("developing", "draft", …). */
  status: string;
  stage: AcceptanceChildStage;
}

export interface AcceptanceCheck {
  /** The acceptance point being judged. */
  criterion: string;
  status: AcceptanceCheckStatus;
  /** The traceable basis for the verdict (a file:line, a function name). */
  evidence: string;
  /** Which sub-requirement owns the point ('' when unattributable). */
  child_id: string;
  child_title: string;
  /** The owner's development stage at check time ('' when unattributable). */
  child_state: AcceptanceChildStage;
}

export interface AcceptanceGap {
  /** One-line headline of what is missing. */
  title: string;
  detail: string;
  child_id: string;
  child_title: string;
  /**
   * The owner's development stage at check time. A gap owned by a child that
   * is still being developed is "not delivered YET", not "not implemented".
   */
  child_state: AcceptanceChildStage;
}

export interface AcceptanceProposal {
  title: string;
  goal: string;
  acceptance: string[];
  depends_on: string[];
}

export interface AcceptanceSummary {
  verdict: AcceptanceVerdict;
  summary: string;
  checks: AcceptanceCheck[];
  gaps: AcceptanceGap[];
  proposals: AcceptanceProposal[];
  /** The children that had NOT delivered when the check ran. */
  pending: AcceptanceChild[];
  /**
   * True when the verdict is a snapshot of the current progress rather than
   * a sign-off — i.e. at least one child was still unfinished.
   */
  provisional: boolean;
}

/**
 * Decodes CodeReview.acceptance_json.
 *
 * Returns null when there is nothing structured to show — an ordinary Review
 * row, a row whose model broke the contract, or a legacy row. The caller then
 * renders the Markdown report alone.
 */
export function parseAcceptanceSummary(review: Pick<CodeReview, 'acceptance_json'> | null | undefined): AcceptanceSummary | null {
  if (!review?.acceptance_json) return null;
  let parsed: any;
  try {
    parsed = JSON.parse(review.acceptance_json);
  } catch {
    return null;
  }
  if (!parsed || typeof parsed !== 'object') return null;
  const asArray = (v: unknown): any[] => (Array.isArray(v) ? v : []);
  return {
    verdict: (parsed.verdict ?? '') as AcceptanceVerdict,
    summary: typeof parsed.summary === 'string' ? parsed.summary : '',
    checks: asArray(parsed.checks) as AcceptanceCheck[],
    gaps: asArray(parsed.gaps) as AcceptanceGap[],
    proposals: asArray(parsed.proposals) as AcceptanceProposal[],
    // A legacy row (or a row whose model broke the contract) carries neither
    // field: it was a finished check, so nothing is pending.
    pending: asArray(parsed.pending) as AcceptanceChild[],
    provisional: parsed.provisional === true,
  };
}

/**
 * Acceptance check — the read/write surface of the acceptance panel on a
 * master requirement's detail page.
 *
 * The run streams over its OWN SSE channel (acceptanceCheckApi.streamUrl)
 * because the terminal frame carries the review id and the verdict, so the
 * panel can refresh the persisted result without a second round trip.
 */
export const acceptanceCheckApi = {
  /** Starts a check. Returns the JobStore id + the code_reviews row id. */
  start: (requirementId: string, body?: { model?: string; claude_config_id?: string; effort?: string }) =>
    api.post<{ job_id: string; review_id: string }>(
      `/api/requirements/${requirementId}/acceptance-check`, body ?? {},
    ),
  /** The requirement's checks, newest first. */
  list: (requirementId: string) =>
    api.get<CodeReview[]>(`/api/requirements/${requirementId}/acceptance-check`),
  /** One check, including its structured result. */
  get: (requirementId: string, checkId: string) =>
    api.get<CodeReview>(`/api/requirements/${requirementId}/acceptance-check/${checkId}`),
  /** The SSE channel of one run. */
  streamUrl: (requirementId: string, jobId: string) =>
    `${API_BASE}/api/requirements/${requirementId}/acceptance-check/jobs/${jobId}/stream`,
};

/** What produced a report version. */
export type RevisionTrigger = 'initial' | 'regenerate';

/**
 * One frozen version of a review's report.
 *
 * The review row always serves the current version; this is the history
 * behind it, which is what makes 「基于对话重新生成」 safe to click — the
 * version it replaces stays readable and can be restored.
 */
export interface CodeReviewRevision {
  id: string;
  review_id: string;
  rev_no: number;
  trigger: RevisionTrigger;
  result_md: string;
  findings_json: string;
  p0_count: number;
  p1_count: number;
  p3_count: number;
  goal_met: GoalMet;
  goal_checks_json: string;
  /** How many 追问 turns were already folded in when this version was made. */
  followup_count: number;
  model: string;
  created_at: string;
}

/**
 * DesignRevision mirrors service/design_revision.go. requirements.design_docs
 * is always the CURRENT plan; this type is the history behind it — every
 * version that USED TO BE current, frozen by the wizard's 「重新生成技术方案」
 * path so the user can switch back. trigger = "initial" (the first design
 * pass) or "regenerate" (an explicit re-run by the user).
 */
export interface DesignRevision {
  id: string;
  requirement_id: string;
  rev_no: number;
  /** "initial" = first design run; "regenerate" = an explicit 重新生成 by the user. */
  trigger: 'initial' | 'regenerate';
  design_docs: string;
  design_base_sha: string;
  model: string;
  claude_config_id: string;
  created_at: string;
}

/**
 * Execution bindings sent alongside the composer fields. All three are
 * optional and all three mean "fall back to the reviewer role / 本地" when
 * empty, so an older UI that omits them keeps the previous behaviour.
 */
export interface CodeReviewRunBinding {
  model?: string;
  claude_config_id?: string;
  agent_server_id?: string;
  /**
   * Reasoning-effort tier (claude CLI --effort) for the review run. Empty =
   * the configured 「其他任务」 stage default.
   */
  effort?: string;
}

export const codeReviewsApi = {
  create: (projectId: string, body: { branch: string; base_branch?: string; title?: string; description?: string } & CodeReviewRunBinding) =>
    api.post<CodeReview>(`/api/projects/${projectId}/reviews`, body),
  list: (projectId: string, limit?: number) =>
    api.get<CodeReview[]>(`/api/projects/${projectId}/reviews${limit ? `?limit=${limit}` : ''}`),
  get: (reviewId: string) =>
    api.get<CodeReview>(`/api/reviews/${reviewId}`),
  update: (reviewId: string, body: { branch?: string; base_branch?: string; title?: string; description?: string } & CodeReviewRunBinding) =>
    api.put<CodeReview>(`/api/reviews/${reviewId}`, body),
  remove: (reviewId: string) =>
    api.delete<{ status: string }>(`/api/reviews/${reviewId}`),
  // Returns the JobStore id to subscribe to via reviewApi.streamJobUrl.
  start: (reviewId: string) =>
    api.post<{ job_id: string; review_id: string }>(`/api/reviews/${reviewId}/start`, {}),

  // ── 追问 ────────────────────────────────────────────────────────────────
  // Asking returns a JobStore id streamed through the SAME channel as the
  // review (reviewApi.streamJobUrl) — follow-ups never open a second stream.
  listFollowups: (reviewId: string) =>
    api.get<CodeReviewFollowup[]>(`/api/reviews/${reviewId}/followups`),
  ask: (reviewId: string, question: string) =>
    api.post<{ job_id: string; followup_id: string }>(`/api/reviews/${reviewId}/followups`, { question }),
  removeFollowup: (reviewId: string, followupId: string) =>
    api.delete<{ status: string }>(`/api/reviews/${reviewId}/followups/${followupId}`),

  // ── 重新生成 + 版本历史 ──────────────────────────────────────────────────
  // Regeneration rewrites the report in light of the 追问 thread. It returns
  // a JobStore id streamed through the SAME channel as the review
  // (reviewApi.streamJobUrl). The version it replaces is frozen first, so a
  // v2 that reads worse than v1 is never a one-way door — and a failed run
  // leaves the review exactly as it was.
  regenerate: (reviewId: string) =>
    api.post<{ job_id: string; review_id: string }>(`/api/reviews/${reviewId}/regenerate`, {}),
  listRevisions: (reviewId: string) =>
    api.get<CodeReviewRevision[]>(`/api/reviews/${reviewId}/revisions`),
  getRevision: (reviewId: string, revNo: number) =>
    api.get<CodeReviewRevision>(`/api/reviews/${reviewId}/revisions/${revNo}`),
  // Makes an older version current again. Nothing is deleted: the list
  // records what was produced, not which one is selected.
  restoreRevision: (reviewId: string, revNo: number) =>
    api.post<CodeReview>(`/api/reviews/${reviewId}/revisions/${revNo}/restore`, {}),

  // ── Re-parse the structured result ──────────────────────────────────────
  // Re-reads the trailing JSON contract out of an ALREADY-FINISHED report
  // and back-fills the structured columns (findings / counts / goal_met /
  // goal_checks). No model runs: the report the user already read is the
  // report they keep. It is the recovery path for a report whose contract
  // block was mis-parsed (e.g. a numeric `line`), which otherwise leaves
  // the prose intact but the grading — and therefore the fix sub-tasks —
  // unusable.
  reparse: (reviewId: string) =>
    api.post<{ p0: number; p1: number; p3: number; goal_met: string; findings: number; findings_source: string }>(
      `/api/reviews/${reviewId}/reparse`,
      {},
    ),
  // ── AI re-parse (the LLM fallback) ─────────────────────────────────────
  // The LAST source of a report's grading: an LLM extracts the graded
  // findings from the report body. It costs tokens and can take minutes, so
  // it is asynchronous — the returned job_id streams over the shared wizard
  // job channel (qaChatApi.streamJobUrl), and the review row is refreshed
  // when the job finishes.
  reparseWithAI: (reviewId: string) =>
    api.post<{ job_id: string; review_id: string }>(
      `/api/reviews/${reviewId}/reparse/ai`,
      {},
    ),
  // The extraction job streams over the shared wizard job channel — the
  // JobStore is process-global, so the review's job is readable there.
  reparseAIStreamUrl: (jobId: string) => `${API_BASE}/api/wizard/jobs/${jobId}/stream`,

  // ── 创建 issue 需求 ────────────────────────────────────────────────────
  // Turn a graded finding into a tracked issue-kind requirement. Single
  // finding_ref ("P0-1") for the per-card button; batch with severities
  // for the report-level "convert all blocking items" affordance. Returns
  // the freshly-created requirements so the UI can navigate straight to
  // /requirements/:new_id without a second round-trip.
  createIssues: (reviewId: string, body: {
    finding_ref?: string;
    batch?: boolean;
    severities?: ('P0' | 'P1' | 'P3')[];
    priority?: string;
  }) => api.post<Requirement[]>(`/api/code-reviews/${reviewId}/issues`, body),
};

// ── 阶段答疑 (Stage Q&A Chat) ──────────────────────────────────────────────
//
// A read-only Q&A thread forked off the requirement's design / coding
// session. Asking returns a JobStore id streamed through the SAME channel
// every other wizard job uses (GET /api/wizard/jobs/{id}/stream) — the Q&A
// never opens a second SSE protocol.
//
// The answer is NOT reconstructed from the stream: the backend persists every
// turn, so the UI re-reads the thread on job_done and the live stream is
// only progress feedback.
export const qaChatApi = {
  /** The thread of one stage, oldest first. */
  list: (requirementId: string, stage: QAStage) =>
    api.get<RequirementQATurn[]>(`/api/requirements/${requirementId}/qa-chat/${stage}`),
  /** Asks one question. Returns the job id to stream and the turn id. */
  ask: (requirementId: string, stage: QAStage, question: string, body?: { model?: string; claude_config_id?: string; effort?: string }) =>
    api.post<{ job_id: string; turn_id: string }>('/api/wizard/qa-chat', {
      requirement_id: requirementId,
      stage,
      question,
      ...(body?.model ? { model: body.model } : {}),
      ...(body?.claude_config_id ? { claude_config_id: body.claude_config_id } : {}),
      // The reasoning-effort tier (claude CLI --effort). Empty = the
      // configured 「其他任务」 stage default.
      ...(body?.effort ? { effort: body.effort } : {}),
    }),
  /** Clears the whole thread of one stage. */
  reset: (requirementId: string, stage: QAStage) =>
    api.delete<{ status: string }>(`/api/requirements/${requirementId}/qa-chat/${stage}`),
  /** Removes one turn. */
  removeTurn: (requirementId: string, stage: QAStage, turnId: string) =>
    api.delete<{ status: string }>(`/api/requirements/${requirementId}/qa-chat/${stage}/turns/${turnId}`),
  /** SSE channel for a Q&A job — shared with every other wizard job. */
  streamJobUrl: (jobId: string) => `${API_BASE}/api/wizard/jobs/${jobId}/stream`,
};

// Platform tokens
export interface PlatformToken {
  id: string;
  name: string;
  platform: string;
  base_url: string;
  // Git commit identity bound to this token — injected as `-c user.name=...`
  // / `-c user.email=...` so commits work in Docker hosts without a mounted
  // ~/.gitconfig. Empty values fall back to git's normal config lookup.
  git_user_name: string;
  git_user_email: string;
  // GPG signing config. `gpg_key_id` is the 16-hex key id that was last
  // imported on the Agent host (filled in after a successful provision, so
  // the UI can echo "Verified with 0xDEAD…BEEF" without ever echoing the
  // private key itself). The encrypted gpg_private_key / gpg_passphrase
  // columns live server-side and are NEVER returned here.
  gpg_enabled: boolean;
  gpg_key_id: string;
  created_at: string;
  updated_at: string;
}

export const platformApi = {
  list: () => api.get<PlatformToken[]>('/api/settings/tokens'),
  // Create a new token. GPG private key + passphrase are encrypted on the
  // server with AES-256-GCM before they land in the DB, and never leave the
  // server again; passing them here only matters on the create / rotate
  // request, and only the backend ever sees the plaintext.
  create: (data: {
    name: string;
    platform: string;
    base_url: string;
    token: string;
    git_user_name?: string;
    git_user_email?: string;
    gpg_enabled?: boolean;
    gpg_private_key?: string;
    gpg_passphrase?: string;
  }) => api.post<PlatformToken>('/api/settings/tokens', data),
  // Edit the editable fields of an existing token. Token secret is left alone
  // by default (use new_token to rotate it). Updates immediately become the
  // commit identity used by the wizard's merge push.
  //
  // GPG mirrors the secret semantics: gpg_private_key / gpg_passphrase left
  // empty = keep the existing ciphertext. Set `clear_gpg: true` to wipe the
  // stored key + key id and turn gpg_enabled off (used by the UI when the
  // user un-checks the toggle on an already-enabled row).
  update: (id: string, data: {
    name: string;
    base_url: string;
    git_user_name?: string;
    git_user_email?: string;
    new_token?: string;
    gpg_enabled?: boolean;
    gpg_private_key?: string;
    gpg_passphrase?: string;
    clear_gpg?: boolean;
  }) => api.put<PlatformToken>(`/api/settings/tokens/${id}`, data),
  delete: (id: string) => api.delete<{ status: string }>(`/api/settings/tokens/${id}`),
  // Probe the saved PAT end-to-end against its base_url — covers github,
  // gitlab, gitea, and bitbucket. On success returns the platform username
  // (parsed from /user) or null when the username probe failed (network glitch
  // after token-probe succeeded). Failures carry the same {code, message}
  // envelope as every other endpoint so the UI can render an inline <details>
  // block.
  test: (id: string) =>
    api.post<{ ok: boolean; username?: string | null }>(`/api/settings/tokens/${id}/test`, {}),
  // Have the server generate a GPG key pair for this token (gpg runs on the
  // Nova host). The private key is stored AES-256-GCM encrypted and the
  // response is the ONLY time either half is readable — the public key is
  // not persisted at all, so the caller must show it to the user straight
  // away and must never write it to session/localStorage.
  generateGpgKey: (id: string, data: { name: string; email: string }) =>
    api.post<GeneratedGPGKey>(`/api/settings/tokens/${id}/gpg/generate`, data),
};

// One-time payload of POST /api/settings/tokens/{id}/gpg/generate. Lives
// only in React state for as long as the disclosure modal is mounted.
export interface GeneratedGPGKey {
  private_key: string;
  public_key: string;
  key_id: string;
  fingerprint: string;
  uid: string;
}

// One model of a Claude config (platform) with per-million-token unit prices.
// Binding prices to the config means each platform can carry different rates.
// `cache_read_price` covers prompt-cache hits (cache_read tokens); 0 means
// "fall back to input_price", so the legacy 2-field configs keep their old
// cost behavior until an operator fills the new field in.
export interface ModelEntry {
  model: string;
  input_price: number;
  output_price: number;
  cache_read_price: number;
}

// Claude CLI configurations (multiple named configs; the active one is
// injected as env vars into every claude subprocess, and switching it also
// re-points all roles to its default model). The auth token is never returned
// in full — only a set flag + masked preview. currency is the platform's
// accounting unit (USD/CNY); models are priced entries.
export interface ClaudeConfigItem {
  id: string;
  name: string;
  base_url: string;
  auth_token_set: boolean;
  auth_token_preview: string;
  models: ModelEntry[];
  default_model: string;
  currency: string;
  is_active: boolean;
  created_at: string;
  updated_at: string;
}
export interface ClaudeActiveModels {
  models: string[];
  default_model: string;
  // Active config's base URL ("" = Anthropic default). Used to render the
  // `--settings '{"env":{...}}'` prefix on copy-paste launch commands so they
  // hit the same gateway + model Nova itself uses. The auth token is never
  // sent to the frontend — the pasted command relies on the user's own
  // `claude` login/auth, while --settings pins model + base URL.
  base_url?: string;
}

// claudeSettingsPrefix renders the `--settings '{"env":{...}}'` argument that
// every Nova-launched claude process carries (mirrors the backend gateway's
// settingsArg and the agent-worker's buildSettingsArg — one launch shape
// everywhere). baseURL / defaultModel come from the active claude config;
// empty values are omitted so the CLI's own defaults apply. The auth token
// is deliberately not part of it: tokens never leave the backend, and the
// user's own claude auth takes over in their terminal.
export function claudeSettingsPrefix(baseURL?: string, defaultModel?: string): string {
  const env: Record<string, string> = {};
  if (baseURL) env.ANTHROPIC_BASE_URL = baseURL;
  if (defaultModel) {
    env.ANTHROPIC_MODEL = defaultModel;
    env.ANTHROPIC_DEFAULT_HAIKU_MODEL = defaultModel;
    env.ANTHROPIC_DEFAULT_SONNET_MODEL = defaultModel;
    env.ANTHROPIC_DEFAULT_OPUS_MODEL = defaultModel;
  }
  if (Object.keys(env).length === 0) return '';
  return `--settings '${JSON.stringify({ env })}'`;
}
export interface ClaudeActivateResult {
  configs: ClaudeConfigItem[];
  roles_updated: boolean;
  applied_model: string;
}
export const claudeApi = {
  list: () => api.get<ClaudeConfigItem[]>('/api/settings/claude/configs'),
  create: (data: { name: string; base_url: string; auth_token?: string; models?: ModelEntry[]; default_model?: string; currency?: string }) =>
    api.post<ClaudeConfigItem>('/api/settings/claude/configs', data),
  update: (id: string, data: { name: string; base_url: string; auth_token?: string; clear_token?: boolean; models?: ModelEntry[]; default_model?: string; currency?: string }) =>
    api.put<ClaudeConfigItem>(`/api/settings/claude/configs/${id}`, data),
  remove: (id: string) => api.delete<{ status: string }>(`/api/settings/claude/configs/${id}`),
  activate: (id: string) => api.post<ClaudeActivateResult>(`/api/settings/claude/configs/${id}/activate`, {}),
  active: () => api.get<ClaudeActiveModels | null>('/api/settings/claude/configs/active'),
  // Synchronous /v1/models probe against the saved base_url. Used by the
  // settings UI "测试连接" button so users can confirm a freshly entered
  // bearer token works without waiting for a Claude invocation.
  test: (id: string) =>
    api.post<{ ok: boolean; model?: string }>(`/api/settings/claude/configs/${id}/test`, {}),
};

// Direct HTTP LLM channel config (OpenAI-compatible, e.g. DeepSeek). Used for
// lightweight tasks like requirement title distillation — bypasses claude CLI.
export interface LLMTestResult {
  ok: boolean;
  at: string;
  fingerprint: string;
  model: string;
  base_url: string;
  latency_ms: number;
  /** Success: a sample of the model's reply. Failure: the error message. */
  message: string;
  suggestion: string;
  usage?: { prompt_tokens: number; completion_tokens: number; model: string };
}
export interface LLMConfig {
  base_url: string;
  api_key_set: boolean;
  api_key_preview: string;
  model: string;
  /** True only while the stored config is exactly the one that passed the last test. */
  verified: boolean;
  /** Most recent connectivity-test result; null when never tested. */
  last_test?: LLMTestResult | null;
}
export const llmApi = {
  get: () => api.get<LLMConfig>('/api/settings/llm'),
  update: (data: { base_url: string; api_key?: string; model: string; clear_api_key?: boolean }) =>
    api.put<LLMConfig>('/api/settings/llm', data),
  // Probes the channel with one real chat completion. Unsent form values may be
  // passed to test before saving; omit api_key to use the stored secret.
  // On failure this throws an ApiError carrying code / detail / suggestion.
  test: (data?: { base_url?: string; api_key?: string; model?: string }) =>
    api.post<LLMTestResult>('/api/settings/llm/test', data ?? {}),
};

// Sub-task execution policy. concurrency is applied PER PROJECT (each project
// may run that many sub-tasks at once; different projects still run in
// parallel), auto_retry decides whether a failed auto-orchestrated child is
// re-dispatched by the backend (default false — recovery is a manual 重做/继续),
// and retry_max caps those automatic re-dispatches. The backend re-reads these
// on every orchestration tick / sub-task launch, so saving takes effect without
// a restart.
export interface SubTaskConfig {
  concurrency: number;
  auto_retry: boolean;
  retry_max: number;
}
export const subTaskConfigApi = {
  get: () => api.get<SubTaskConfig>('/api/settings/subtask'),
  update: (data: SubTaskConfig) => api.put<SubTaskConfig>('/api/settings/subtask', data),
};

// Coding-stage recovery policy.
//
// The claude CLI aborts a turn whose reply exceeds the model's per-response
// output budget ("exceeded the N output token maximum") — usually because the
// model tried to emit one huge file in a single Write. The backend recovers
// by resuming the same session with a "write in small pieces" constraint.
//
// `output_limit_auto_resume` caps how many times that resume may happen:
// 0 = never resume (the failure is only labelled), 1 = the shipped default,
// 3 = the ceiling. Read live before every coding run, so saving takes effect
// without a restart.
export interface CodingRecoveryConfig {
  output_limit_auto_resume: number;
}
export const codingRecoveryApi = {
  get: () => api.get<CodingRecoveryConfig>('/api/settings/coding-recovery'),
  update: (data: CodingRecoveryConfig) =>
    api.put<CodingRecoveryConfig>('/api/settings/coding-recovery', data),
};

// The project-level CLAUDE.md injection policy.
//
// `inject_mode` decides HOW the managed document reaches the model:
// 'native' = the Claude CLI's own project-memory channel (the default — the
// managed copy is materialized as a real CLAUDE.md and granted with
// --add-dir, while the repository's own copy is excluded), 'prompt' = the
// document is spliced into the user prompt (the pre-change behaviour, kept as
// the rollback switch).
//
// `exclude_repo_doc` keeps the repository's own CLAUDE.md / AGENTS.md out of
// the CLI's load set, so the managed copy is the ONLY project document in the
// context.
//
// `system_prompt_mode` is independent of the above: it decides whether the
// role persona replaces the CLI's default system prompt ('replace') or is
// appended to it ('append').
export interface ClaudeDocInjectionConfig {
  inject_mode: 'native' | 'prompt';
  exclude_repo_doc: boolean;
  system_prompt_mode: 'append' | 'replace';
}
export const claudeDocInjectionApi = {
  get: () => api.get<ClaudeDocInjectionConfig>('/api/settings/claude-doc-injection'),
  update: (data: ClaudeDocInjectionConfig) =>
    api.put<ClaudeDocInjectionConfig>('/api/settings/claude-doc-injection', data),
};

// Reasoning-effort policy (claude CLI --effort). The backend reads it on
// every claude run, so saving takes effect without a restart.
//
// `enabled` is the master switch: false means NO run emits --effort at all
// (the CLI keeps its own default). It is the single escape hatch for a CLI
// build that doesn't know the flag, or a third-party gateway that rejects
// the extra parameter — which is why the tier pickers elsewhere in the UI
// never offer a "don't send it" option.
//
// The four tier fields are the per-stage defaults: design (方案设计),
// coding (开发实现), commit (提交推送) and other (everything else). The
// shipped values are high / medium / low / high; "other" is high because
// that is the CLI's own default level, so an unconfigured install behaves
// exactly like it did before --effort existed.
export interface EffortConfig {
  enabled: boolean;
  design: string;
  coding: string;
  commit: string;
  other: string;
}
export const settingsApi = {
  getEffort: () => api.get<EffortConfig>('/api/settings/effort'),
  updateEffort: (data: Partial<EffortConfig>) =>
    api.put<EffortConfig>('/api/settings/effort', data),
};

// Agent Server remote work root. `effective` is what the backend uses
// (env NOVA_AGENT_WORKTREE_ROOT > saved > default); workers resync before runs.
export interface AgentWorktreeConfig {
  worktree_root: string;
  effective: string;
  default: string;
  env_override: boolean;
}
export const agentWorktreeApi = {
  get: () => api.get<AgentWorktreeConfig>('/api/settings/agent-worktree'),
  update: (data: { worktree_root: string }) =>
    api.put<AgentWorktreeConfig>('/api/settings/agent-worktree', data),
};

// Git sync (design-stage hard sync to origin/<base>) timeout. The backend
// reads this on every design run, so saving takes effect without a restart.
// Range is clamped server-side to [10, 600] seconds; default 60.
export interface GitSyncConfig {
  timeout_seconds: number;
}
export const gitSyncConfigApi = {
  get: () => api.get<GitSyncConfig>('/api/settings/git-sync'),
  update: (data: GitSyncConfig) => api.put<GitSyncConfig>('/api/settings/git-sync', data),
};

// Database driver config (sqlite default; mysql/postgres via settings UI or
// NOVA_DB_DRIVER/NOVA_DB_DSN env). Saving takes effect on server restart.
export interface DatabaseInfo {
  driver: string; // "sqlite" | "mysql" | "postgres"
  dsn_masked: string;
  source: string; // "env" | "file" | "default"
  sqlite_path: string;
}
export interface DatabaseConnReq {
  driver: string;
  host: string;
  port: string;
  user: string;
  password: string;
  dbname: string;
}
export interface MigrateTableStat {
  table: string;
  inserted: number;
  skipped: number;
}
export interface MigrateResult {
  tables: MigrateTableStat[];
  target_driver: string;
  restart_required: boolean;
}
export const databaseApi = {
  get: () => api.get<DatabaseInfo>('/api/settings/database'),
  test: (data: DatabaseConnReq) =>
    api.post<{ ok: boolean; version: string }>('/api/settings/database/test', data),
  save: (data: DatabaseConnReq) =>
    api.put<{ restart_required: boolean }>('/api/settings/database', data),
  migrate: () => api.post<MigrateResult>('/api/settings/database/migrate', {}),
};

// Roles (per-role system prompt + model + Claude config binding)
//
// claude_config_id pins the role to a specific Claude configuration: the
// role's chosen model then runs against that config's base URL + auth
// token, not just the global active config. Empty = "use the global
// active config" so old rows keep their pre-binding behavior.
export interface Role {
  id: string;
  key: string;
  name: string;
  description: string;
  system_prompt: string;
  model: string;
  claude_config_id: string;
  sort_order: number;
  enabled: boolean;
  created_at: string;
  updated_at: string;
}

export interface RoleUpdateResult {
  role: Role;
  warning?: string;
}
export const rolesApi = {
  list: () => api.get<Role[]>('/api/settings/roles'),
  get: (id: string) => api.get<Role>(`/api/settings/roles/${id}`),
  update: (
    id: string,
    data: { system_prompt: string; model: string; claude_config_id?: string },
  ) =>
    api.put<RoleUpdateResult>(`/api/settings/roles/${id}`, data),
  reset: (id: string) => api.post<Role>(`/api/settings/roles/${id}/reset`, {}),
};

export interface Skill {
  id: string;
  name: string;
  slug: string;
  content: string;
  description: string;
  enabled: boolean;
  source_url: string;
  created_at: string;
  updated_at: string;
}

export interface MarketSkill {
  name: string;
  slug: string;
  description: string;
  content: string;
  source_url: string;
}

export interface SkillMarket {
  id: string;
  name: string;
  description: string;
  repo_url: string;
}

export const skillsApi = {
  list: () => api.get<Skill[]>('/api/settings/skills'),
  create: (data: { name: string; slug: string; content: string; description?: string; source_url?: string; enabled?: boolean }) =>
    api.post<Skill>('/api/settings/skills', data),
  update: (id: string, data: { name: string; slug: string; content: string; description: string; enabled: boolean }) =>
    api.put<Skill>(`/api/settings/skills/${id}`, data),
  delete: (id: string) => api.delete<{ status: string }>(`/api/settings/skills/${id}`),
  markets: () => api.get<SkillMarket[]>('/api/settings/skills/markets'),
  market: (params: { market?: string; registry?: string }) => {
    const qs = params.market
      ? `?market=${params.market}`
      : params.registry
        ? `?registry=${encodeURIComponent(params.registry)}`
        : '';
    return api.get<MarketSkill[]>('/api/settings/skills/market' + qs);
  },
  installed: () => api.get<MarketSkill[]>('/api/settings/skills/installed'),
  installCommand: (data: { repo: string; skill?: string }) =>
    api.post<MarketSkill[]>('/api/settings/skills/install-command', data),
};

// Weekly reports (AI-generated from git log + requirement data)
export interface WeeklyReport {
  id: string;
  project_id: string;
  period_start: string;
  period_end: string;
  git_branch: string;
  git_author: string;
  rule: string;
  content: string;
  status: string;
  created_at: string;
}

export interface ReportGitInfo {
  is_git: boolean;
  current_branch: string;
  branches: string[];
  authors: string[];
}

export interface GenerateReportBody {
  period_start?: string;
  period_end?: string;
  rule?: string;
  // branch: '' = all branches; 'current' = the checked-out branch; otherwise a
  // branch name. author: '' = everyone, otherwise an --author pattern.
  branch?: string;
  author?: string;
  // Also feed each commit's full message + file stat + code diff to the model,
  // so squash-merged PRs whose subject hides several features get summarized
  // from what actually changed.
  diff_analysis?: boolean;
}

export const reportsApi = {
  list: (projectId: string) => api.get<WeeklyReport[]>(`/api/projects/${projectId}/reports`),
  getRule: (projectId: string) => api.get<{ rule: string }>(`/api/projects/${projectId}/reports/rule`),
  saveRule: (projectId: string, rule: string) =>
    api.put<{ rule: string }>(`/api/projects/${projectId}/reports/rule`, { rule }),
  // Named built-in rule templates: { standard, compact }
  rulePresets: (projectId: string) =>
    api.get<Record<string, string>>(`/api/projects/${projectId}/reports/rule-presets`),
  gitInfo: (projectId: string) => api.get<ReportGitInfo>(`/api/projects/${projectId}/reports/git-info`),
  // period_start / period_end are YYYY-MM-DD; omit both for "this week (Mon–today)".
  // rule is a per-run override (not persisted); omit to use the saved template.
  generate: (projectId: string, body: GenerateReportBody) =>
    api.post<{ job_id: string; period_start: string; period_end: string }>(
      `/api/projects/${projectId}/reports/generate`, body),
  streamJobUrl: (projectId: string, jobId: string) =>
    `${API_BASE}/api/projects/${projectId}/reports/jobs/${jobId}/stream`,
  remove: (projectId: string, reportId: string) =>
    api.delete<{ status: string }>(`/api/projects/${projectId}/reports/${reportId}`),
};

// Token usage — per-step / per-requirement / per-project aggregation. Review
// rows are recorded but never counted in requirement or project totals; they
// are surfaced separately in the project breakdown.
export interface CostItem {
  currency: string;
  amount: number;
}
export interface UsageTotals {
  input_tokens: number;
  output_tokens: number;
  cache_creation_tokens: number;
  cache_read_tokens: number;
  costs: CostItem[];
}
export interface StepUsage {
  step: string;
  label: string;
  model: string;
  input_tokens: number;
  output_tokens: number;
  cache_creation_tokens: number;
  cache_read_tokens: number;
  count: number;
  costs: CostItem[];
  // Per-invocation summaries lifted from token_usage.meta (e.g. each follow-up
  // request's first 200 chars). May be absent for steps that don't record a
  // summary — render conditionally.
  summaries?: string[];
}
export interface RequirementUsage {
  by_step: StepUsage[];
  total: UsageTotals;
}

// UsageRow is one token_usage row in its native form. Returned by the
// per-requirement per-row endpoint so the UI can show every individual
// invocation (model, tokens, cost, time, summary) instead of an aggregated
// per-step rollup.
export interface UsageRow {
  id: string;
  requirement_id: string;
  job_id: string;
  step: string;
  model: string;
  input_tokens: number;
  output_tokens: number;
  cache_creation_tokens: number;
  cache_read_tokens: number;
  costs: CostItem[];
  summary: string;
  created_at: string;
}
export interface ReqUsage {
  requirement_id: string;
  input_tokens: number;
  output_tokens: number;
  cache_creation_tokens: number;
  cache_read_tokens: number;
  costs: CostItem[];
}
export interface ModelUsage {
  model: string;
  input_tokens: number;
  output_tokens: number;
  cache_creation_tokens: number;
  cache_read_tokens: number;
  costs: CostItem[];
}
export interface DailyUsage {
  date: string;
  input_tokens: number;
  output_tokens: number;
  cache_creation_tokens: number;
  cache_read_tokens: number;
  costs: CostItem[];
}
export interface ReviewUsage {
  id: string;
  job_id: string;
  pr_number: number;
  pr_title: string;
  branch: string;
  input_tokens: number;
  output_tokens: number;
  created_at: string;
}
export interface ProjectUsage {
  total: UsageTotals;
  by_requirement: ReqUsage[];
  by_model: ModelUsage[];
  by_day: DailyUsage[];
  review: ReviewUsage[];
}

// stepLabelKeys mirrors backend service.StepLabels: raw step code →
// translation key, resolved at render time (i18n/label.ts tLabel) so the
// usage tables follow the UI language.
export const stepLabelKeys: Record<string, string> = {
  requirement_create: 'status.step.requirement_create',
  analyst_chat: 'status.step.analyst_chat',
  architect_design: 'status.step.architect_design',
  refine_doc: 'status.step.refine_doc',
  apply_doc: 'status.step.apply_doc',
  coding: 'status.step.coding',
  adjust_coding: 'status.step.adjust_coding',
  continue_coding: 'status.step.continue_coding',
  developer_chat: 'status.step.developer_chat',
  merge: 'status.step.merge',
  review: 'status.step.review',
};

// totalInput counts cache reads/creations as billed input tokens.
export const usageTotalInput = (t: { input_tokens: number; cache_creation_tokens: number; cache_read_tokens: number }): number =>
  t.input_tokens + t.cache_creation_tokens + t.cache_read_tokens;

// currencySymbol maps a currency code to its display symbol; unknown codes show
// the code itself so a new currency never renders as a bare number.
const currencySymbol: Record<string, string> = {
  CNY: '¥',
  USD: '$',
};

// fmtCost renders a per-currency cost list as a display string. Single
// currency → "¥123.45"; multiple currencies → "¥123.45 +1" (amounts from
// different platforms are never summed); no pricing → "—".
export const fmtCost = (costs?: CostItem[]): string => {
  if (!costs || costs.length === 0) return '—';
  const symbol = currencySymbol[costs[0].currency] ?? `${costs[0].currency} `;
  const primary = `${symbol}${costs[0].amount.toFixed(2)}`;
  return costs.length > 1 ? `${primary} +${costs.length - 1}` : primary;
};

// fmtNum renders a token count with k/M suffix for >=1k numbers so the
// sub-task TokenStrip stays compact on narrow screens. < 10k keeps one
// decimal ("1.2k"); >= 10k rounds to whole ("12k"). Zero → "0".
export const fmtNum = (n: number): string => {
  if (n === 0) return '0';
  if (n >= 1000000) return `${(n / 1000000).toFixed(n >= 10000000 ? 0 : 1)}M`;
  if (n >= 1000) return `${(n / 1000).toFixed(n >= 10000 ? 0 : 1)}k`;
  return n.toLocaleString();
};

// JobUsageSummary mirrors the backend's service.JobUsageSummary. The
// sub-task panel calls usageApi.byJob() to render the 🪙 token strip on
// each sub-task card. total_tokens is the pre-summed convenience field
// (input + output + cache_creation + cache_read) so the UI doesn't have
// to add them up. cost_usd is recomputed from the active config's unit
// prices so a price-list edit applies retroactively.
export interface JobUsageSummary {
  job_id: string;
  input_tokens: number;
  output_tokens: number;
  cache_creation_tokens: number;
  cache_read_tokens: number;
  total_tokens: number;
  step: string;
  model: string;
  invocation_count: number;
  cost_usd: number;
}

export const usageApi = {
  requirement: (id: string) => api.get<RequirementUsage>(`/api/usage/requirement/${id}`),
  rows: (id: string, step?: string) => api.get<UsageRow[]>(`/api/usage/requirement/${id}/rows${step ? `?step=${encodeURIComponent(step)}` : ''}`),
  byRequirement: (projectId: string) => api.get<ReqUsage[]>(`/api/usage/by-requirement?project_id=${projectId}`),
  project: (id: string) => api.get<ProjectUsage>(`/api/usage/project/${id}`),
  // Per-JobStore-job token rollup — sub-task cards fetch this so each child
  // agent's 🪙 token strip can show its own usage. Empty body when the job
  // has no token_usage row yet (still-running / pre-result).
  byJob: (jobId: string) => api.get<JobUsageSummary>(`/api/usage/job/${jobId}`),
};

// ---- Auth & RBAC ---------------------------------------------------------
// User account (RBAC). Distinct from AI-persona Role below.
export interface User {
  id: string;
  username: string;
  display_name: string;
  status: string; // active | disabled
  is_admin: boolean;
  // Preferred UI language (BCP-47: "zh-CN" / "en-US"). Empty = no explicit
  // preference — the client keeps following the browser-level choice.
  locale?: string;
  last_login_at?: string;
  created_at: string;
  updated_at: string;
  role_ids?: string[];
  project_ids?: string[];
}

export interface Permission {
  id: string;
  key: string;
  name: string;
  module: string;
  description: string;
  sort_order: number;
  created_at: string;
}

// ACLRole = RBAC role (NOT the AI-persona Role interface above). Holds the
// permission set granted to the role.
export interface ACLRole {
  id: string;
  key: string;
  name: string;
  description: string;
  is_builtin: boolean;
  sort_order: number;
  enabled: boolean;
  created_at: string;
  updated_at: string;
  permission_ids?: string[];
  permission_keys?: string[];
  user_count?: number;
}

export interface SessionProfile {
  token: string;
  user: User;
  permissions: string[]; // union across roles; ["*"] for admin
}

export const authApi = {
  login: (username: string, password: string) =>
    api.post<SessionProfile>('/api/auth/login', { username, password }),
  logout: () => api.post<{ status: string }>('/api/auth/logout', {}),
  me: () => api.get<SessionProfile>('/api/auth/me'),
  // Persist the signed-in user's UI language (BCP-47, "" = clear the
  // preference and follow the browser setting). Returns the refreshed user.
  setLocale: (locale: string) => api.put<User>('/api/auth/locale', { locale }),
};

export const aclApi = {
  // users
  listUsers: () => api.get<User[]>('/api/acl/users'),
  createUser: (data: { username: string; password: string; display_name?: string; status?: string; is_admin?: boolean; role_ids?: string[]; project_ids?: string[] }) =>
    api.post<User>('/api/acl/users', data),
  getUser: (id: string) => api.get<User>(`/api/acl/users/${id}`),
  updateUser: (id: string, data: Partial<{ display_name: string; password: string; status: string; is_admin: boolean; role_ids: string[]; project_ids: string[] }>) =>
    api.put<User>(`/api/acl/users/${id}`, data),
  deleteUser: (id: string) => api.delete<{ status: string }>(`/api/acl/users/${id}`),
  assignProjects: (id: string, project_ids: string[]) =>
    api.put<User>(`/api/acl/users/${id}/projects`, { project_ids }),
  // roles
  listRoles: () => api.get<ACLRole[]>('/api/acl/roles'),
  createRole: (data: { key: string; name: string; description?: string; sort_order?: number; enabled?: boolean; permission_ids?: string[] }) =>
    api.post<ACLRole>('/api/acl/roles', data),
  updateRole: (id: string, data: Partial<{ name: string; description: string; sort_order: number; enabled: boolean; permission_ids: string[] }>) =>
    api.put<ACLRole>(`/api/acl/roles/${id}`, data),
  deleteRole: (id: string) => api.delete<{ status: string }>(`/api/acl/roles/${id}`),
  // permissions
  listPermissions: () => api.get<Permission[]>('/api/acl/permissions'),
};

// hasPermission checks a permission set (from SessionProfile) for a key. The
// "*" wildcard (admin) grants everything.
export function hasPermission(perms: string[] | undefined, key: string): boolean {
  if (!perms) return false;
  return perms.includes('*') || perms.includes(key);
}

// Preflight — runtime dependency check + auto-install. The JSON wrapper
// handles snapshot + install-start; install progress streams over SSE so the
// UI uses raw fetch + EventSource (see SettingsPreflight).
export interface PreflightDep {
  key: string;
  label: string;
  installed: boolean;
  version: string;
  path: string;
  required: boolean;
  depends_on: string[];
  err: string;
  manual: string;
}
export interface PreflightSnapshot {
  deps: PreflightDep[];
  claude_bin: string;
  autoinstall: boolean;
}
export const preflightApi = {
  snapshot: () => api.get<PreflightSnapshot>('/api/preflight'),
  install: (key: string) => api.post<{ job_id: string }>('/api/preflight/install', { key }),
  installStreamUrl: (jobId: string) => `${API_BASE}/api/preflight/jobs/${jobId}/stream`,
};

// Agent servers — remote Linux/macOS execution targets with AES-256-GCM
// encrypted credentials (the plaintext auth_value never leaves the backend).
// auth_value_set on the read shape tells the UI whether a credential is
// configured without exposing it; create/update accepts the plaintext once
// and the service encrypts before INSERT/UPDATE.
export type AgentServerStatus = 'unknown' | 'checking' | 'installing' | 'ready' | 'error';
export interface AgentServer {
  id: string;
  name: string;
  host: string;
  port: number;
  username: string;
  auth_type: 'key' | 'password';
  auth_value_set: boolean;
  auth_value_algo: string;
  status: AgentServerStatus;
  last_check_at: string | null;
  check_result: string;
  // This server's remote scratch-clone / worktree root (absolute path).
  // Empty = fall back to the global default (env NOVA_AGENT_WORKTREE_ROOT >
  // 设置 → Agent 服务器 的全局值 > /tmp/nova-agent). Per-server because hosts
  // differ — small /tmp tmpfs, quota'd home dirs, separate data disks.
  worktree_root: string;
  // Active install JobStore job id; empty when no install is running.
  // Persisted server-side so a page refresh can reconnect to the SSE
  // stream and replay history — see SettingsAgentServers mount effect.
  install_job_id: string;
  // nova-agent-worker version the last successful install deployed; empty
  // until the first install that stamps it (see backend agentWorkerVersion).
  worker_version: string;
  // Runtime facts persisted at install time so the settings UI can show
  // "actually installed here" without SSH-ing back. Empty until the first
  // install that captures them. claude_bin / node_bin are absolute paths;
  // extra_paths is a newline-separated list of PATH dirs the worker was
  // launched with.
  claude_bin: string;
  node_bin: string;
  extra_paths: string;
  // Asset-inventory snapshot (OS / kernel / hostname / CPUs / memory /
  // disk / IPs / uptime / claude_version) as a JSON string. Empty until
  // the first successful collection. The UI parses it on the fly into
  // the "资产详情" details panel — see SettingsAgentServers.tsx.
  system_info: string;
  system_info_collected_at: string | null;
  created_at: string;
  updated_at: string;
}
export interface CreateAgentServerReq {
  name: string;
  host: string;
  port?: number;
  username?: string;
  auth_type: 'key' | 'password';
  auth_value: string;
  // Empty/omitted = use the global default work root.
  worktree_root?: string;
}
export interface UpdateAgentServerReq {
  name?: string;
  host?: string;
  port?: number;
  username?: string;
  auth_type?: 'key' | 'password';
  auth_value?: string;
  // "" explicitly clears the override (falls back to the global default).
  worktree_root?: string;
}

export const agentServersApi = {
  list: () => api.get<AgentServer[]>('/api/settings/agent-servers'),
  get: (id: string) => api.get<AgentServer>(`/api/settings/agent-servers/${id}`),
  create: (data: CreateAgentServerReq) =>
    api.post<AgentServer>('/api/settings/agent-servers', data),
  update: (id: string, data: UpdateAgentServerReq) =>
    api.put<AgentServer>(`/api/settings/agent-servers/${id}`, data),
  remove: (id: string) =>
    api.delete<void>(`/api/settings/agent-servers/${id}`),
  check: (id: string) =>
    api.post<{ job_id: string }>(`/api/settings/agent-servers/${id}/check`, {}),
  install: (id: string) =>
    api.post<{ job_id: string }>(`/api/settings/agent-servers/${id}/install`, {}),
  cleanup: (id: string) =>
    api.post<{ job_id: string }>(`/api/settings/agent-servers/${id}/cleanup`, {}),
  // Synchronous SSH handshake — confirms the stored credential can still log
  // into the host. Distinct from check (which runs dep probes in the
  // background) so the UI can render a quick green/red badge without SSE.
  test: (id: string) =>
    api.post<{ ok: boolean; version?: string }>(`/api/settings/agent-servers/${id}/test`, {}),
  jobUrl: (jobId: string) => `${API_BASE}/api/settings/agent-servers/jobs/${jobId}`,
  jobStreamUrl: (jobId: string) => `${API_BASE}/api/settings/agent-servers/jobs/${jobId}/stream`,
};

// ────────────────────────────────────────────────────────────────────────
// Scheduled tasks — one-shot future-dated wizard actions.
// See backend internal/service/scheduled_task.go for the persistence layer
// and internal/scheduler for the polling loop.
// ────────────────────────────────────────────────────────────────────────

// 'wiki' is the knowledge-base document run, valid only for kind=wiki
// requirements (the backend rejects every other kind ↔ task_type pairing
// with WIKI_ONLY / NOT_WIKI). It reuses the design-stage fields below
// (model / agent_server_id / sync_mode) because a wiki row has exactly one
// stage.
export type ScheduledTaskType = 'design' | 'coding' | 'design_and_coding' | 'wiki';
export type ScheduledTaskStatus =
  | 'pending'
  | 'running'
  | 'succeeded'
  | 'failed'
  | 'canceled';
// Recurrence mode: 'once' = one-shot (legacy default); 'daily'/'weekly' =
// alarm-style repeating plans re-armed by the backend after each run.
export type ScheduledRecurrence = 'once' | 'daily' | 'weekly';

export interface ScheduledTask {
  id: string;
  task_type: ScheduledTaskType;
  requirement_id: string;
  project_id: string;
  requirement_title: string;
  run_at: string; // RFC3339 from server, preserves the offset the client sent so the moment round-trips correctly even when server TZ ≠ client TZ
  model: string; // design / design_and_coding 设计阶段；'' = role default
  read_knowledge: boolean;
  branch_name: string; // coding / design_and_coding
  base_branch: string; // coding / design_and_coding
  agent_server_id: string; // design / coding / design_and_coding 设计阶段执行环境
  split_tasks: boolean; // coding / design_and_coding
  // design_and_coding 专属：开发者阶段配置，与上面"设计阶段"字段一一对应
  coding_model?: string;
  coding_agent_server_id?: string;
  status: ScheduledTaskStatus;
  job_id: string;
  error_message: string;
  created_by: string;
  created_at: string;
  updated_at: string;
  executed_at: string | null;
  // Recurrence fields. recurrence='once' means a one-shot task (last_* are
  // empty). For 'daily'/'weekly' the row repeats: run_at is the NEXT fire,
  // and the last_* fields carry the previous run's outcome for list display.
  recurrence: ScheduledRecurrence;
  recur_time: string; // "HH:MM" local wall-clock
  recur_days: string; // CSV of weekday numbers 0-6, 0=Sunday
  recur_tz: string; // IANA tz name
  active: boolean; // false = paused (not dispatched)
  last_run_at: string | null;
  last_status: string; // '' | 'succeeded' | 'failed'
  last_error: string;
  last_job_id: string;
  run_count: number;
  // requirement_status: the LIVE status of the linked requirement at query
  // time, populated by the backend's LEFT JOIN. Surfaced as a chip next to
  // the requirement title in /schedules so users can disambiguate
  // "定时任务 succeeded" vs "需求还停在 draft" (req_30080193f1c95255
  // post-mortem). Empty string when the linked requirement was CASCADE-
  // deleted — the page hides the chip in that case.
  requirement_status?: string;
}

export interface CreateScheduleReq {
  requirement_id: string;
  task_type: ScheduledTaskType;
  // For recurrence='once' this is required (RFC3339 with timezone offset, e.g.
  // "2026-09-07T23:30:00+08:00"). For 'daily'/'weekly' it is omitted — the
  // server derives the first run from the rule.
  run_at?: string;
  model?: string;
  read_knowledge?: boolean;
  branch_name?: string;
  base_branch?: string;
  agent_server_id?: string;
  split_tasks?: boolean;
  // design_and_coding 专属：开发者阶段配置
  coding_model?: string;
  coding_agent_server_id?: string;
  /** Reasoning-effort tier for the design stage (claude CLI --effort). */
  effort?: string;
  /** Reasoning-effort tier for the coding stage (claude CLI --effort). */
  coding_effort?: string;
  // Code-transport mode for the Agent-server run. '' (default) = origin
  // clone/push; 'local' = git bundle over SFTP. Only honored when
  // agent_server_id or coding_agent_server_id is non-empty. Persisted on
  // scheduled_tasks.sync_mode and forwarded to the wizard at dispatch.
  sync_mode?: '' | 'local';
  // Recurrence — omit or 'once' for a one-shot task. daily/weekly send
  // recur_time (HH:MM); weekly also sends recur_days (CSV 0-6, 0=Sunday);
  // both send recur_tz (IANA tz name) so the server projects the wall-clock
  // time onto a UTC instant.
  recurrence?: ScheduledRecurrence;
  recur_time?: string;
  recur_days?: string;
  recur_tz?: string;
}

// UpdateScheduleReq — partial patch for editing a rule or pausing/resuming.
// Only the provided keys change; a pause toggle sends just { active }.
export interface UpdateScheduleReq {
  recurrence?: ScheduledRecurrence;
  recur_time?: string;
  recur_days?: string;
  recur_tz?: string;
  model?: string;
  run_at?: string;
  active?: boolean;
}

export const schedulesApi = {
  list: (params?: { status?: string; task_type?: string; requirement_id?: string }) => {
    const q = new URLSearchParams();
    if (params?.status) q.set('status', params.status);
    if (params?.task_type) q.set('task_type', params.task_type);
    if (params?.requirement_id) q.set('requirement_id', params.requirement_id);
    const qs = q.toString();
    return api.get<ScheduledTask[]>(`/api/schedules${qs ? `?${qs}` : ''}`);
  },
  get: (id: string) => api.get<ScheduledTask>(`/api/schedules/${id}`),
  create: (data: CreateScheduleReq) =>
    api.post<ScheduledTask>('/api/schedules', data),
  update: (id: string, patch: UpdateScheduleReq) =>
    api.patch<ScheduledTask>(`/api/schedules/${id}`, patch),
  cancel: (id: string) =>
    api.post<ScheduledTask>(`/api/schedules/${id}/cancel`, {}),
  remove: (id: string) => api.delete<{ id: string; status: string }>(`/api/schedules/${id}`),
};

// ── Report archive (主 Agent 汇总报告 + 子任务报告 → knowledge) ───────────────
// Two POST routes archive a finished report into the project knowledge base;
// the GET route returns the {source_ref: knowledge_id} map for the
// requirement so the SubTaskPanel can render the "已归档" badge without
// waiting for the next list query. Unarchive reuses knowledgeApi.delete(kbId)
// — no method here.
export const reportArchiveApi = {
  devReport: (reqId: string) =>
    api.post<KnowledgeItem>(`/api/requirements/${reqId}/dev-report/archive`, {}),
  subTask: (reqId: string, sid: string) =>
    api.post<KnowledgeItem>(`/api/requirements/${reqId}/sub-tasks/${sid}/archive`, {}),
  list: (reqId: string) =>
    api.get<{ items: Record<string, string> }>(`/api/requirements/${reqId}/report-archives`),
};

// ── Requirement marks ─────────────────────────────────────────────────────────
// 标记预设。前端用 preset 颜色渲染 chip；后端 service.MarkWhitelist
// 是权威白名单，UI 只展示这几项，绕过 UI 直接 PUT 也会被服务端 normalizeMarks
// 静默丢弃。PUT /api/requirements/{id}/marks；list 接口的 ORDER BY 让有 marks
// 的需求排在无 marks 之前。
export const MARK_PRESETS = [
  { code: 'important', color: '#dc2626', bg: '#fee2e2', icon: '🔴' },
  { code: 'follow_up', color: '#2563eb', bg: '#dbeafe', icon: '🔵' },
  { code: 'blocked',   color: '#d97706', bg: '#fef3c7', icon: '🟠' },
  { code: 'at_risk',   color: '#7c3aed', bg: '#f5f3ff', icon: '🟣' },
] as const;

export type MarkPresetCode = typeof MARK_PRESETS[number]['code'];

// 给定后端存的 JSON 字符串（"[]" 或 "[\"important\"]" 等），解析成 code[]；
// 用于详情页 / 列表页读出 marks 数组。未传 / 解析失败 → []。
export function parseMarks(raw: string | undefined | null): string[] {
  if (!raw) return [];
  const s = raw.trim();
  if (!s || s === '[]') return [];
  try {
    const v = JSON.parse(s);
    if (Array.isArray(v)) return v.filter((x): x is string => typeof x === 'string');
  } catch { /* fall through */ }
  return [];
}

// Issue monitor (v0.5.x): per-project GitHub-Issue auto-import setting.
// One row per project at most — the backend enforces via app-level
// upsert. Mirrors the model.IssueMonitor Go struct field-for-field so the
// form below can edit it without a translation layer.
// 执行方式. The immediate/scheduled literals match the backend's
// model.LaunchMode* constants, which in turn match LaunchSpec.Mode — the
// poller copies the value straight into a LaunchSpec.
export type IssueMonitorLaunchMode = 'create_only' | 'immediate' | 'scheduled';
// 时间窗周期. 'once' is deliberately absent: a poller imports Issues at
// unpredictable times, so the backend resolves the window into a concrete
// one-shot run_at instead of forwarding a recurrence.
export type IssueMonitorRecurrence = 'daily' | 'weekly';

export interface IssueMonitor {
  id: string;
  project_id: string;
  label: string;
  launch_mode: IssueMonitorLaunchMode;
  skip_design: boolean;
  design_model: string;
  design_claude_config_id: string;
  design_agent_server_id: string;
  coding_model: string;
  coding_claude_config_id: string;
  coding_agent_server_id: string;
  /**
   * Reasoning-effort tier (claude CLI --effort) for each dispatched stage:
   * `effort` is the design stage, `coding_effort` the developer stage.
   * Empty = follow the configured stage default at dispatch time.
   */
  effort: string;
  coding_effort: string;
  recurrence: IssueMonitorRecurrence;
  recur_time: string;
  recur_days: string;
  recur_tz: string;
  auto_push: boolean;
  comment_on_pr: boolean;
  comment_posted: boolean;
  interval_minutes: number;
  // Per-monitor parallel-launch cap: at most N imported-by-this-monitor
  // requirements may be in the wizard pipeline at once. Excess imports
  // queue in issue_monitor_pending_launches until a slot frees up.
  // Default 1 (conservative); raise to 2-3 to actually parallelize.
  max_concurrent_launches: number;
  active: boolean;
  last_run_at: string | null;
  last_status: string;
  last_error: string;
  run_count: number;
  created_at: string;
  updated_at: string;
}

// Body for PUT /api/projects/{id}/issue-monitor. Subset of IssueMonitor
// the user can edit; the rest (last_*, created_at, comment_posted, …)
// is computed by the backend.
export interface UpdateIssueMonitorReq {
  label: string;
  launch_mode: IssueMonitorLaunchMode;
  skip_design: boolean;
  design_model: string;
  design_claude_config_id: string;
  design_agent_server_id: string;
  coding_model: string;
  coding_claude_config_id: string;
  coding_agent_server_id: string;
  /** Reasoning-effort tier (claude CLI --effort) per stage — see IssueMonitor. */
  effort: string;
  coding_effort: string;
  recurrence: IssueMonitorRecurrence;
  recur_time: string;
  recur_days: string;
  recur_tz: string;
  auto_push: boolean;
  comment_on_pr: boolean;
  interval_minutes: number;
  max_concurrent_launches: number;
  active: boolean;
}

// Slim Issue the preview /test endpoint returns. Mirrors platform.Issue.
// Body is intentionally omitted from the preview — the operator wants
// match confirmation, not the full markdown description.
export interface IssuePreview {
  number: number;
  title: string;
  state: string;
  html_url: string;
  author: string;
  labels: string[];
}
export interface IssuePreviewResponse {
  issues: IssuePreview[];
  count: number;
}

export const issueMonitorApi = {
  get: (projectId: string) =>
    api.get<IssueMonitor>(`/api/projects/${projectId}/issue-monitor`),
  upsert: (projectId: string, data: UpdateIssueMonitorReq) =>
    api.put<IssueMonitor>(`/api/projects/${projectId}/issue-monitor`, data),
  delete: (projectId: string) =>
    api.delete<void>(`/api/projects/${projectId}/issue-monitor`),
  test: (projectId: string) =>
    api.post<IssuePreviewResponse>(`/api/projects/${projectId}/issue-monitor/test`, {}),
  listActive: () =>
    api.get<{ items: IssueMonitor[] }>(`/api/issue-monitors/active`),
};

// ── Project-level CLAUDE.md ───────────────────────────────────────────────
//
// The managed, project-scoped AI guide. It lives in the DB (never in the
// user's working tree) and is injected into the analysis / design / coding
// / sub-task stages, so the model stops re-discovering the project layout
// on every requirement.
export type ProjectClaudeDocSource = 'generated' | 'manual' | 'imported';

export interface ProjectClaudeDocDisk {
  exists: boolean;
  path: string;
  bytes: number;
  /** mtime of the on-disk file — it says which of the two copies is newer. */
  modified_at?: string;
  /** True when the on-disk file no longer matches the managed (DB) copy. */
  differs: boolean;
}

export interface ProjectClaudeDoc {
  /** False when the project has no document yet — the endpoint answers 200. */
  exists: boolean;
  content: string;
  source: ProjectClaudeDocSource;
  /** Last AI generation time. A manual edit does NOT change it. */
  generated_at?: string;
  /**
   * When a human last edited the document. While it is set, a destructive
   * replace (regenerate / import) needs an explicit confirmation — the
   * backend answers 409 MANUAL_EDIT_PROTECTED without it.
   */
  manual_edited_at?: string;
  updated_at?: string;
  bytes: number;
  /** The CLAUDE.md that may already exist in the project directory. */
  disk: ProjectClaudeDocDisk;
  /**
   * How the managed document reaches the model: "native" (the Claude CLI's
   * own project-memory channel — the default) or "prompt" (spliced into the
   * user prompt).
   *
   * It matters to the user because in native mode the repository's own
   * CLAUDE.md is kept out of the context: an edit there has no effect until
   * it is imported into the managed copy.
   */
  injection_channel?: 'native' | 'prompt';
}

/** One frozen version of the project CLAUDE.md. */
export interface ProjectClaudeDocRevision {
  id: string;
  project_id: string;
  content: string;
  source: ProjectClaudeDocSource;
  /** Why the snapshot was taken: regenerate | import | restore. */
  reason: 'regenerate' | 'import' | 'restore';
  bytes: number;
  created_at: string;
}

export const projectClaudeDocApi = {
  get: (projectId: string) =>
    api.get<ProjectClaudeDoc>(`/api/projects/${projectId}/claude-doc`),
  save: (projectId: string, content: string) =>
    api.put<ProjectClaudeDoc>(`/api/projects/${projectId}/claude-doc`, { content }),
  remove: (projectId: string) =>
    api.delete<void>(`/api/projects/${projectId}/claude-doc`),
  /**
   * overwriteManual is the user's explicit consent to replace a hand-edited
   * document. Without it the backend refuses with 409 MANUAL_EDIT_PROTECTED.
   */
  generate: (projectId: string, focus?: string, overwriteManual?: boolean) =>
    api.post<{ job_id: string }>(`/api/projects/${projectId}/claude-doc/generate`, {
      focus: focus ?? '',
      overwrite_manual: overwriteManual ?? false,
    }),
  importFromDisk: (projectId: string, overwriteManual?: boolean) =>
    api.post<ProjectClaudeDoc>(`/api/projects/${projectId}/claude-doc/import`, {
      overwrite_manual: overwriteManual ?? false,
    }),
  listRevisions: (projectId: string) =>
    api.get<ProjectClaudeDocRevision[]>(`/api/projects/${projectId}/claude-doc/revisions`),
  restoreRevision: (projectId: string, revId: string) =>
    api.post<ProjectClaudeDoc>(`/api/projects/${projectId}/claude-doc/revisions/${revId}/restore`, {}),
  streamJobUrl: (projectId: string, jobId: string) =>
    `/api/projects/${projectId}/claude-doc/jobs/${jobId}/stream`,
};

// ── Cross-project requirements ─────────────────────────────────────────────
//
// 一个横跨多个项目 / 仓库的顶层需求实体。它的子需求是**普通的** requirements
// 行（各归各的项目），所以子需求在各自的项目里走完全一样的开发流程 —— 前端
// 只需要知道它们带一个 cross_requirement_id 徽章。

export interface CrossRequirement {
  id: string;
  title: string;
  description: string;
  status: string;
  priority: string;
  kind: string;
  acceptance_criteria: string;
  design_docs: string;
  design_session_id: string;
  design_job_id: string;
  // split_batch_id — the id of the split batch that produced this
  // requirement's children. Empty = never split. A cross-project
  // requirement is split at most once, so a non-empty value means the
  // split button must stay disabled.
  split_batch_id: string;
  created_by: string;
  created_at: string;
  updated_at: string;
  completed_at: string;
  // deleted_at — the trash stamp. Empty = not in the trash; non-empty = the
  // time it was moved there.
  //
  // It is orthogonal to `status`: status is the lifecycle (draft → … → done /
  // archived), deleted_at is "does this row still show up in the list". The
  // split exists because "archive" (keep, just hide) and "delete" (move away,
  // restorable) are two different things.
  deleted_at: string;
}

export interface CrossRequirementProjectProgress {
  project_id: string;
  project_name: string;
  role: string;
  // base_branch — the base branch of this participating project (its
  // sub-requirements are developed from this branch). Empty = the project's
  // own default branch.
  base_branch: string;
  total: number;
  done: number;
  blocked: number;
}

// CrossRequirementProjectInput — one participating project (id + role + base
// branch).
export interface CrossRequirementProjectInput {
  project_id: string;
  role?: string;
  base_branch?: string;
}

export interface CrossRequirementProgress {
  total: number;
  done: number;
  blocked: number;
  percent: number;
  projects: CrossRequirementProjectProgress[];
  status_counts: Record<string, number>;
}

export interface CrossRequirementChild {
  id: string;
  project_id: string;
  project_name: string;
  title: string;
  status: string;
  priority: string;
  split_order: number;
  // base_branch — the base branch this sub-requirement actually uses
  // (inherited from its participating project's base branch).
  base_branch: string;
  depends_on: string[];
  blocked_by: string[];
}

export interface CrossRequirementDependency {
  requirement_id: string;
  depends_on_id: string;
  requirement_title: string;
  depends_on_title: string;
  cross_project: boolean;
  met: boolean;
}

export interface CrossRequirementPhaseItem {
  id: string;
  phase_id: string;
  requirement_id: string;
  status: string;
}

export interface CrossRequirementPhase {
  id: string;
  cross_requirement_id: string;
  name: string;
  description: string;
  sort_order: number;
  status: string;
  verify_job_id: string;
  verify_report: string;
  verified_at: string;
  created_at: string;
  updated_at: string;
  items: CrossRequirementPhaseItem[];
}

export interface CrossRequirementDetail extends CrossRequirement {
  projects: CrossRequirementProjectProgress[];
  children: CrossRequirementChild[];
  dependencies: CrossRequirementDependency[];
  phases: CrossRequirementPhase[];
  progress: CrossRequirementProgress;
  // bases — 各参与仓库的基线台账：整体方案是对着哪个提交写的。
  bases: CrossRequirementBase[];
  // pending_decisions — 整体方案里还没定、需要人拍板的点。
  //
  // 服务端每次从 design_docs 现算（方案改了它就跟着变），不落库。
  pending_decisions: CrossPendingDecision[];
}

/**
 * CrossPendingDecision — one open question the overall design leaves for the
 * human to settle.
 *
 * title is the short label ("接口超时时间"); detail is the full line the model
 * wrote (why it needs a human, what the options are).
 */
export interface CrossPendingDecision {
  title: string;
  detail: string;
}

/**
 * CrossRequirementQATurn — one question-and-answer turn of the design
 * adjustment thread.
 *
 * The thread hangs off a cross requirement's overall design: the user settles
 * the pending decisions with the AI, then re-completes the plan with the
 * conclusions folded in.
 */
export interface CrossRequirementQATurn {
  id: string;
  cross_requirement_id: string;
  question: string;
  answer: string;
  status: 'running' | 'done' | 'error';
  job_id: string;
  model: string;
  session_id: string;
  source_session_id: string;
  resumed: boolean;
  error_kind: string;
  created_by: string;
  created_at: string;
  updated_at: string;
  finished_at?: string;
}

/**
 * CrossAdjustState — the adjustment thread plus whatever is running.
 *
 * One call carries everything the panel needs to re-attach after a refresh:
 * the turns themselves plus the job id of the one still in flight.
 */
export interface CrossAdjustState {
  status: 'none' | 'running' | 'done' | 'error';
  job_id: string;
  running: boolean;
  error_message: string;
  turns: CrossRequirementQATurn[];
}

/**
 * CrossRequirementBase — one participating repository's baseline.
 *
 * base_sha is the commit the overall design was written against; empty means
 * the baseline could not be locked (non-git repo / no origin) and the design
 * read the shared checkout instead.
 */
export interface CrossRequirementBase {
  project_id: string;
  base_branch: string;
  base_sha: string;
  worktree_path: string;
  degraded: boolean;
}

export interface CrossRequirementListPayload {
  items: CrossRequirement[];
  progress: Record<string, CrossRequirementProgress>;
}

/** A candidate sub-requirement produced by the cross-project split. */
export interface CrossSplitCandidate {
  title: string;
  description: string;
  scope: string[];
  acceptance: string[];
  boundary: string;
  /** The project name the model proposed (display only). */
  project: string;
  /** The resolved project id — the server rejects the batch when it is empty
   *  or points outside the participating project set. */
  project_id: string;
  order: number;
  /** Prerequisites, expressed as batch-local ordinals (1-based). */
  depends_on: number[];
}

export interface CrossSplitState {
  status: string;
  job_id: string;
  running: boolean;
  error_message: string;
  candidates: CrossSplitCandidate[];
  model: string;
  created_at: number;
  finished_at: number;
}

/** The state of the most recent overall-design run of a cross requirement. */
export interface CrossDesignState {
  /** none | running | done | error */
  status: string;
  job_id: string;
  running: boolean;
  error_message: string;
  design: string;
  model: string;
  created_at: number;
  finished_at: number;
}

export const crossRequirementsApi = {
  list: (params?: { status?: string; keyword?: string }) => {
    const q = new URLSearchParams();
    Object.entries(params || {}).forEach(([k, v]) => { if (v) q.set(k, String(v)); });
    return api.get<CrossRequirementListPayload>(`/api/cross-requirements?${q.toString()}`);
  },
  create: (data: {
    title?: string;
    description?: string;
    priority?: string;
    kind?: string;
    acceptance_criteria?: string[];
    project_ids?: string[];
    // projects — the participating projects in full (each may carry its own
    // base branch). Takes precedence over project_ids when present.
    projects?: CrossRequirementProjectInput[];
    // draft — pre-create a placeholder row so inline images / file
    // attachments have an owner to hang off before the form is filled in.
    // The server then accepts an empty title and zero projects; the panel
    // completes both on submit.
    draft?: boolean;
  }) => api.post<CrossRequirement>('/api/cross-requirements', data),
  get: (id: string) => api.get<CrossRequirementDetail>(`/api/cross-requirements/${id}`),
  // Partial update: an omitted field keeps the stored value, so a
  // status-only call never clobbers the title / priority / kind.
  //
  // `description` is the one exception: pass "" to CLEAR it. The server
  // distinguishes "field absent" (keep) from "field present but empty"
  // (clear) — without that distinction the panel could never empty the
  // description.
  update: (id: string, data: {
    title?: string;
    description?: string;
    priority?: string;
    kind?: string;
    acceptance_criteria?: string[];
    status?: string;
  }) => api.put<CrossRequirementDetail>(`/api/cross-requirements/${id}`, data),
  // ── trash ───────────────────────────────────────────────────────────────
  // Deletion is TWO steps: move to the trash (restorable), then purge
  // (permanent, only reachable from the trash).
  //
  // The reason for the extra step: once a cross-project requirement has been
  // split, the overall design / integration phases / cross-project
  // dependencies are no longer reproducible — the code inside the children
  // survives, but the context that aligned several repositories is gone for
  // good. So the irreversible action must never be one click away.
  trash: (id: string) => api.delete<{ trashed: boolean }>(`/api/cross-requirements/${id}`),
  restore: (id: string) => api.post<CrossRequirementDetail>(`/api/cross-requirements/${id}/restore`, {}),
  purge: (id: string) => api.delete<{ deleted: boolean }>(`/api/cross-requirements/${id}/purge`),
  // trashList — the rows sitting in the trash, most recently deleted first.
  trashList: () => api.get<CrossRequirementListPayload>('/api/cross-requirements/trash'),
  setProjects: (id: string, projects: CrossRequirementProjectInput[]) =>
    api.put<{ projects: unknown[] }>(`/api/cross-requirements/${id}/projects`, { projects }),
  // ── overall design ──────────────────────────────────────────────────────
  // apply_discussion — 把「方案调整对话」的讨论记录整段喂进提示词，让这一版
  // 方案按讨论结论修订。
  //
  // 它是**显式开关**而不是「有讨论就自动注入」：讨论记录里混着用户还没拍板的
  // 问答，自动注入等于 AI 把用户没同意的回答当成结论写进方案，而用户点的其实
  // 是「重新生成」。两个意图必须由用户自己区分。
  startDesign: (id: string, body?: { model?: string; claude_config_id?: string; effort?: string; apply_discussion?: boolean }) =>
    api.post<{ job_id: string }>(`/api/cross-requirements/${id}/design`, body ?? {}),
  // designState — the most recent overall-design run. The job survives the
  // page being closed (it lives in the server's JobStore), but its id only
  // exists in the server's in-process registry — this endpoint is the only
  // way for a reopened page to find it again.
  designState: (id: string) => api.get<CrossDesignState>(`/api/cross-requirements/${id}/design/state`),
  streamDesignUrl: (id: string, jobId: string) =>
    `/api/cross-requirements/${id}/design/${jobId}/stream`,
  saveDesign: (id: string, designDocs: string) =>
    api.put<CrossRequirementDetail>(`/api/cross-requirements/${id}/design`, { design_docs: designDocs }),
  // ── design adjustment (方案调整对话) ───────────────────────────────────
  // 整体方案跑完之后，方案里常留着「待决策事项」。用户在这里跟 AI 谈拢这些点，
  // 谈完再点「按讨论结论重新补全方案」——方案作业会带上这段讨论重跑一次。
  //
  // adjustState — 整条线程 + 正在跑的那一轮（一次拿全，刷新后据此接回）。
  adjustState: (id: string) =>
    api.get<CrossAdjustState>(`/api/cross-requirements/${id}/design/adjust`),
  // askAdjust — 提一个问题（或者拍一条板）。返回 job_id（订阅流用）与 turn_id。
  askAdjust: (id: string, question: string, body?: { model?: string; claude_config_id?: string; effort?: string }) =>
    api.post<{ job_id: string; turn_id: string }>(`/api/cross-requirements/${id}/design/adjust`, {
      question,
      ...(body?.model ? { model: body.model } : {}),
      ...(body?.claude_config_id ? { claude_config_id: body.claude_config_id } : {}),
      ...(body?.effort ? { effort: body.effort } : {}),
    }),
  // resetAdjust — 清空整条线程。清空之后，方案作业不再带这些结论。
  resetAdjust: (id: string) => api.delete<void>(`/api/cross-requirements/${id}/design/adjust`),
  // removeAdjustTurn — 删掉一轮。
  removeAdjustTurn: (id: string, turnId: string) =>
    api.delete<void>(`/api/cross-requirements/${id}/design/adjust/turns/${turnId}`),
  // streamAdjustUrl — 一轮调整的 SSE 通道（与设计 / 拆分 / 验证各自的专属通道
  // 同款，不共用全局作业流）。
  streamAdjustUrl: (id: string, jobId: string) =>
    `/api/cross-requirements/${id}/design/adjust/${jobId}/stream`,
  // ── split ───────────────────────────────────────────────────────────────
  startSplit: (id: string, body?: { model?: string; claude_config_id?: string; effort?: string }) =>
    api.post<{ job_id: string }>(`/api/cross-requirements/${id}/split`, body ?? {}),
  splitState: (id: string) => api.get<CrossSplitState>(`/api/cross-requirements/${id}/split/state`),
  streamSplitUrl: (id: string, jobId: string) =>
    `/api/cross-requirements/${id}/split/${jobId}/stream`,
  confirmSplit: (id: string, candidates: CrossSplitCandidate[]) =>
    api.post<{ children: CrossRequirementChild[]; detail: CrossRequirementDetail }>(
      `/api/cross-requirements/${id}/split/confirm`, { candidates }),
  // ── phases ──────────────────────────────────────────────────────────────
  createPhase: (id: string, data: { name: string; description?: string; requirement_ids?: string[] }) =>
    api.post<CrossRequirementPhase>(`/api/cross-requirements/${id}/phases`, data),
  updatePhase: (id: string, phaseId: string, data: {
    name?: string;
    description?: string;
    requirement_ids?: string[];
    status?: string;
    verify_report?: string;
  }) => api.put<CrossRequirementPhase>(`/api/cross-requirements/${id}/phases/${phaseId}`, data),
  deletePhase: (id: string, phaseId: string) =>
    api.delete<void>(`/api/cross-requirements/${id}/phases/${phaseId}`),
  startVerify: (id: string, phaseId: string, body?: { model?: string; claude_config_id?: string; effort?: string }) =>
    api.post<{ job_id: string }>(`/api/cross-requirements/${id}/phases/${phaseId}/verify`, body ?? {}),
  streamVerifyUrl: (id: string, phaseId: string, jobId: string) =>
    `/api/cross-requirements/${id}/phases/${phaseId}/verify/${jobId}/stream`,
};

// ── Jobs board ──────────────────────────────────────────────────────────────
// The board multiplexes EVERY running job into ONE SSE connection
// (GET /api/jobs/stream) — browsers cap HTTP/1.1 at 6 concurrent connections
// per origin, so opening a stream per tile would stall at the 7th tile.

/** One tile on the Jobs board. Titles are resolved server-side at read time. */
export interface JobBoardCard {
  job_id: string;
  type: string;
  status: string;
  model: string;
  /** Reasoning-effort tier the run used (low|medium|high|xhigh|max); "" = none pinned. */
  effort: string;
  error_kind?: string;
  title: string;
  /** sub_task | requirement | cross_requirement | project | agent_server | preflight | unknown */
  owner_kind: string;
  owner_id: string;
  owner_href: string;
  project_id: string;
  started_at: number;
  finished_at: number;
  duration_ms: number;
  log_count: number;
}

/** A job's card plus the tail of its log, as carried by the snapshot frame. */
export interface JobBoardSnapshotJob extends JobBoardCard {
  lines: import('../utils/logLines').LogLine[];
  truncated: boolean;
}

export const jobsApi = {
  // list — running + recently finished cards (used for the initial paint).
  list: () => api.get<{ jobs: JobBoardCard[] }>('/api/jobs'),
  // streamUrl — the single multiplexed SSE endpoint.
  streamUrl: () => '/api/jobs/stream',
};

// ── IM 频道（Slack / 飞书）──────────────────────────────────────────────────
// 设置 → IM 频道。Inbound is pull-based (no public URL needed): the backend
// polls each bound chat, triages messages, creates requirements and replies in
// the message thread. The credential is never returned — only auth_value_set.

export type IMChannelKind = 'slack' | 'feishu';
export type IMTriggerMode = 'mention' | 'keyword' | 'all';
/** P0 supports create_only / immediate only — scheduled is rejected server-side. */
export type IMLaunchMode = 'create_only' | 'immediate';

export interface IMChannel {
  id: string;
  kind: IMChannelKind;
  name: string;
  app_id: string;
  base_url: string;
  /** True when a credential is configured; the plaintext is never returned. */
  auth_value_set: boolean;
  bot_user_id: string;
  bot_name: string;
  /** unknown | ready | error */
  status: string;
  active: boolean;
  created_at: string;
  updated_at: string;
}

export interface IMBinding {
  id: string;
  channel_id: string;
  project_id: string;
  chat_id: string;
  chat_name: string;
  trigger_mode: IMTriggerMode;
  keywords: string;
  allowed_authors: string;
  launch_mode: IMLaunchMode;
  skip_design: boolean;
  design_model: string;
  design_claude_config_id: string;
  design_agent_server_id: string;
  coding_model: string;
  coding_claude_config_id: string;
  coding_agent_server_id: string;
  effort: string;
  coding_effort: string;
  auto_push: boolean;
  require_confirm: boolean;
  max_concurrent_launches: number;
  cursor: string;
  poll_seconds: number;
  active: boolean;
  last_run_at?: string | null;
  last_status: string;
  last_error: string;
  created_at: string;
  updated_at: string;
}

export interface IMMessage {
  id: string;
  binding_id: string;
  channel_id: string;
  external_msg_id: string;
  thread_id: string;
  author_id: string;
  author_name: string;
  text: string;
  mentions_bot: boolean;
  /** pending | processing | awaiting_confirm | queued | done | failed | ignored | cancelled */
  status: string;
  intent: string;
  requirement_id: string;
  reply_text: string;
  attempts: number;
  next_attempt_at?: string | null;
  notified_status: string;
  created_at: string;
  updated_at: string;
}

export interface IMBindingTestItem {
  external_msg_id: string;
  author_id: string;
  author_name: string;
  text: string;
  passed_gate: boolean;
  intent: string;
  suggested_title: string;
  timestamp: string;
}

export interface IMChat {
  id: string;
  name: string;
  type: string;
}

/** Create / update body. `auth_value` omitted on update keeps the stored one. */
export interface IMChannelUpsertReq {
  kind: IMChannelKind;
  name: string;
  app_id: string;
  base_url: string;
  auth_value?: string;
  active: boolean;
}

export interface IMBindingUpsertReq {
  project_id: string;
  chat_id: string;
  chat_name: string;
  trigger_mode: IMTriggerMode;
  keywords: string;
  allowed_authors: string;
  launch_mode: IMLaunchMode;
  skip_design: boolean;
  design_model: string;
  design_claude_config_id: string;
  design_agent_server_id: string;
  coding_model: string;
  coding_claude_config_id: string;
  coding_agent_server_id: string;
  effort: string;
  coding_effort: string;
  auto_push: boolean;
  require_confirm: boolean;
  max_concurrent_launches: number;
  poll_seconds: number;
  active: boolean;
}

export const channelApi = {
  list: () => api.get<{ items: IMChannel[] }>('/api/settings/channels'),
  get: (id: string) => api.get<IMChannel>(`/api/settings/channels/${id}`),
  create: (data: IMChannelUpsertReq) => api.post<IMChannel>('/api/settings/channels', data),
  update: (id: string, data: IMChannelUpsertReq) =>
    api.put<IMChannel>(`/api/settings/channels/${id}`, data),
  remove: (id: string) => api.delete<void>(`/api/settings/channels/${id}`),
  verify: (id: string) => api.post<IMChannel>(`/api/settings/channels/${id}/verify`, {}),
  chats: (id: string) => api.get<{ items: IMChat[] }>(`/api/settings/channels/${id}/chats`),
  listBindings: (id: string) => api.get<{ items: IMBinding[] }>(`/api/settings/channels/${id}/bindings`),
  createBinding: (id: string, data: IMBindingUpsertReq) =>
    api.post<IMBinding>(`/api/settings/channels/${id}/bindings`, data),
  updateBinding: (id: string, bid: string, data: IMBindingUpsertReq) =>
    api.put<IMBinding>(`/api/settings/channels/${id}/bindings/${bid}`, data),
  removeBinding: (id: string, bid: string) =>
    api.delete<void>(`/api/settings/channels/${id}/bindings/${bid}`),
  testBinding: (id: string, bid: string) =>
    api.post<{ items: IMBindingTestItem[] }>(`/api/settings/channels/${id}/bindings/${bid}/test`, {}),
  messages: (id: string, status = '') =>
    api.get<{ items: IMMessage[] }>(
      `/api/settings/channels/${id}/messages${status ? `?status=${encodeURIComponent(status)}` : ''}`,
    ),
};
