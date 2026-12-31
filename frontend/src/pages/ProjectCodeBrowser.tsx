// ProjectCodeBrowser — read-only, GitHub-style browsing of a project's local
// working directory.
//
// Route: /projects/:id/code/* where the splat is `tree/<path>` or
// `blob/<path>`. Everything the view needs is derived from the URL, so a deep
// link, the browser's back/forward buttons and a page reload all land in the
// same place.
//
// The page never touches the filesystem itself: the backend
// (handler/project_code.go) authorizes the caller against the project and
// confines every path to projects.local_path.

import {
  isValidElement,
  useCallback,
  useEffect,
  useMemo,
  useState,
  type ComponentType,
  type ReactNode,
} from 'react';
import { Link, useNavigate, useParams, useSearchParams } from 'react-router-dom';
import { useTranslation } from 'react-i18next';

import {
  ApiError,
  projectCodeApi,
  projectsApi,
  type CodeBlob,
  type CodeTree,
} from '../api/client';
import { Breadcrumb, type BreadcrumbItem } from '../components/Breadcrumb';
import PageHeader from '../components/PageHeader';
import ProjectTabs from '../components/ProjectTabs';
import CodeBlock from '../components/CodeBlock';
import MarkdownRender, { MermaidCode, ZoomableImage } from '../components/MarkdownRender';
import { IconFileText, IconFolder } from '../components/icons';
import { fmtNumber, fmtRelative } from '../utils/intl';
import { errorMessage } from '../utils/errMsg';
import { isMarkdownPath, langFromPath } from '../utils/codeLang';

import '../styles/markdown-prose.css';
import '../styles/code-syntax.css';
import './ProjectCodeBrowser.css';

// ── URL helpers ──────────────────────────────────────────────────────────

/** encodePath percent-encodes each segment but keeps the '/' separators. */
function encodePath(path: string): string {
  return path.split('/').filter(Boolean).map(encodeURIComponent).join('/');
}

function treeUrl(projectId: string, path: string): string {
  const suffix = encodePath(path);
  return `/projects/${projectId}/code/tree${suffix ? `/${suffix}` : ''}`;
}

function blobUrl(projectId: string, path: string): string {
  const suffix = encodePath(path);
  return `/projects/${projectId}/code/blob${suffix ? `/${suffix}` : ''}`;
}

function decodeSegments(segs: string[]): string {
  return segs
    .map((s) => {
      try {
        return decodeURIComponent(s);
      } catch {
        // A malformed escape is kept verbatim; the backend rejects it anyway.
        return s;
      }
    })
    .join('/');
}

/** parseRest turns the splat into (kind, path). An empty splat is the root. */
function parseRest(rest: string | undefined): { kind: 'tree' | 'blob'; path: string } {
  const segs = (rest ?? '').split('/').filter(Boolean);
  if (segs[0] === 'blob') {
    return { kind: 'blob', path: decodeSegments(segs.slice(1)) };
  }
  if (segs[0] === 'tree') {
    return { kind: 'tree', path: decodeSegments(segs.slice(1)) };
  }
  // Tolerate a hand-typed URL without the kind segment: treat it as a path.
  return { kind: 'tree', path: decodeSegments(segs) };
}

function dirOf(path: string): string {
  const i = path.lastIndexOf('/');
  return i === -1 ? '' : path.slice(0, i);
}

/**
 * joinInProject resolves a document-relative reference against the directory
 * of the current file. Returns null when the result would escape the project
 * root — such a reference must never be turned into an API call.
 */
function joinInProject(baseDir: string, rel: string): string | null {
  const out: string[] = [];
  for (const seg of [...baseDir.split('/'), ...rel.split('/')]) {
    if (seg === '' || seg === '.') continue;
    if (seg === '..') {
      if (out.length === 0) return null;
      out.pop();
      continue;
    }
    out.push(seg);
  }
  return out.join('/');
}

/**
 * decodeRef turns a reference produced by mdast-util-to-hast back into a
 * filesystem path segment list.
 *
 * The `image` / `link` handlers run every URL through `normalizeUri`, which
 * percent-encodes spaces and non-ASCII characters (and keeps sequences that
 * already look encoded). `rawUrl` / `encodePath` percent-encode again, so
 * passing the value through untouched would double-encode it and the backend —
 * which decodes the query only once — would look up the literal `%E6%9E%B6`
 * string on disk. Decoding here restores the real filename; a malformed
 * escape is kept verbatim, which round-trips correctly after re-encoding.
 */
function decodeRef(ref: string): string {
  try {
    return decodeURIComponent(ref);
  } catch {
    return ref;
  }
}

/** isExternalRef reports whether a src/href points outside the project tree. */
function isExternalRef(ref: string): boolean {
  return /^(https?:|data:|blob:|mailto:|tel:|#)/i.test(ref) || ref.startsWith('/');
}

function fmtSize(bytes: number): string {
  if (bytes < 1024) return `${fmtNumber(bytes)} B`;
  if (bytes < 1024 * 1024) return `${fmtNumber(Math.round(bytes / 1024))} KB`;
  return `${fmtNumber(Number((bytes / (1024 * 1024)).toFixed(1)))} MB`;
}

function textOf(node: ReactNode): string {
  if (node === null || node === undefined) return '';
  if (typeof node === 'string' || typeof node === 'number') return String(node);
  if (Array.isArray(node)) return node.map(textOf).join('');
  return '';
}

// ── Markdown component overrides ─────────────────────────────────────────

/**
 * CodePre renders a fenced block through CodeBlock so it gets the same
 * highlighting as the file view.
 *
 * MarkdownRender always overrides `code` with MermaidCode (see
 * MarkdownRender.tsx), so the child of a <pre> is a MermaidCode element and
 * never a plain string 'code' — both are accepted here so the check keeps
 * working if the default override ever goes away.
 *
 * It must NOT swallow every <pre>: ```mermaid blocks have to keep flowing into
 * MermaidCode's diagram renderer, so those are passed through untouched.
 */
function CodePre({ children }: { children?: ReactNode }) {
  if (!isValidElement(children)) return <>{children}</>;
  if (children.type !== 'code' && children.type !== MermaidCode) return <>{children}</>;
  const props = children.props as { className?: string; children?: ReactNode };
  const match = /language-([\w+#-]+)/.exec(props.className || '');
  const lang = match ? match[1] : '';
  if (lang === 'mermaid') return <>{children}</>;
  // react-markdown hands the fenced source with its trailing newline; keeping
  // it would render a dangling empty line inside the <pre>.
  return <CodeBlock code={textOf(props.children).replace(/\n$/, '')} lang={lang} />;
}

interface RefProps {
  projectId: string;
  baseDir: string;
}

/** CodeImg resolves a document-relative image to the project's /raw endpoint. */
function CodeImg({
  src,
  alt,
  title,
  projectId,
  baseDir,
}: RefProps & { src?: string; alt?: string; title?: string }) {
  if (!src) return null;
  let resolved = src;
  if (!isExternalRef(src)) {
    // Strip any ?query / #fragment: /raw takes the path as its own query.
    // Splitting happens before decoding so an encoded `%3F` / `%23` in a
    // filename is not mistaken for a delimiter.
    const clean = decodeRef(src.split('#')[0].split('?')[0]);
    if (clean.startsWith('/')) return null;
    const target = joinInProject(baseDir, clean);
    if (target === null) return null;
    resolved = projectCodeApi.rawUrl(projectId, target);
  }
  return <ZoomableImage src={resolved} alt={alt} title={title} />;
}

/** CodeLink keeps document-relative links inside the code browser. */
function CodeLink({
  href,
  title,
  children,
  projectId,
  baseDir,
}: RefProps & { href?: string; title?: string; children?: ReactNode }) {
  if (!href || isExternalRef(href)) {
    const external = !!href && /^https?:/i.test(href);
    return (
      <a
        href={href}
        title={title}
        target={external ? '_blank' : undefined}
        rel={external ? 'noopener noreferrer' : undefined}
      >
        {children}
      </a>
    );
  }
  const [filePart, hash] = href.split('#');
  // Decode before re-encoding (see decodeRef); an encoded leading slash would
  // otherwise be treated as a project-relative path.
  const clean = decodeRef(filePart.split('?')[0]);
  if (clean.startsWith('/')) {
    return (
      <a href={href} title={title}>
        {children}
      </a>
    );
  }
  const target = joinInProject(baseDir, clean);
  if (target === null) {
    return (
      <a href={href} title={title}>
        {children}
      </a>
    );
  }
  return (
    <Link to={`${blobUrl(projectId, target)}${hash ? `#${hash}` : ''}`} title={title}>
      {children}
    </Link>
  );
}

// ── Page ─────────────────────────────────────────────────────────────────

/** One fetched view: the response (or the failure) plus the request it answers. */
type CodeView =
  | { key: string; data: CodeTree | CodeBlob }
  | { key: string; error: unknown };

export default function ProjectCodeBrowser() {
  const { t } = useTranslation();
  const navigate = useNavigate();
  const params = useParams();
  const projectId = params.id ?? '';
  const { kind, path } = parseRest(params['*']);
  const [searchParams, setSearchParams] = useSearchParams();
  const viewSource = searchParams.get('view') === 'source';

  // The response is stored together with the request key it answers, and is
  // only read back when that key still matches the current URL. React renders
  // BEFORE the effect that clears state runs, so right after a navigation the
  // previous payload is still in state while `kind` / `path` already describe
  // the new one: a tree response read as a blob has no `content`, a blob read
  // as a tree has no `entries`, and either one crashed the whole page (blank
  // until a hard refresh). Keying the state removes the mismatch by
  // construction and also stops the old file flashing on a file → file jump.
  const [reloadTick, setReloadTick] = useState(0);
  const key = [projectId, kind, path, reloadTick].join('\n');
  const [view, setView] = useState<CodeView | null>(null);
  const [projectName, setProjectName] = useState('');

  const retry = useCallback(() => setReloadTick((n) => n + 1), []);

  useEffect(() => {
    if (!projectId) return;
    let cancelled = false;
    const req =
      kind === 'blob'
        ? projectCodeApi.blob(projectId, path)
        : projectCodeApi.tree(projectId, path);
    req
      .then((res) => {
        if (!cancelled) setView({ key, data: res });
      })
      .catch((err: unknown) => {
        if (!cancelled) setView({ key, error: err });
      });
    return () => {
      cancelled = true;
    };
  }, [projectId, kind, path, reloadTick, key]);

  // Derived, never stored: anything that does not answer the current request
  // counts as "still loading", so no path change can show the previous content.
  const current = view?.key === key ? view : null;
  const loading = !!projectId && current === null;
  const error = current && 'error' in current ? current.error : null;
  const data = current && 'data' in current ? current.data : null;

  useEffect(() => {
    if (!projectId) return;
    let cancelled = false;
    projectsApi
      .get(projectId)
      .then((p) => {
        if (!cancelled) setProjectName(p.name);
      })
      .catch(() => {
        /* the breadcrumb falls back to the id */
      });
    return () => {
      cancelled = true;
    };
  }, [projectId]);

  const baseDir = dirOf(path);

  const mdComponents = useMemo(
    () => ({
      pre: CodePre,
      img: (p: { src?: string; alt?: string; title?: string }) => (
        <CodeImg {...p} projectId={projectId} baseDir={baseDir} />
      ),
      a: (p: { href?: string; title?: string; children?: ReactNode }) => (
        <CodeLink {...p} projectId={projectId} baseDir={baseDir} />
      ),
    }),
    [projectId, baseDir],
  );

  // Breadcrumb: projects / <project> / code / <each path segment>.
  const crumbs = useMemo<BreadcrumbItem[]>(() => {
    const items: BreadcrumbItem[] = [
      { label: t('projects.breadcrumb.list'), to: '/projects' },
      { label: projectName || projectId, to: `/projects/${projectId}` },
      { label: t('projects.detail.tabs.code'), to: `/projects/${projectId}/code` },
    ];
    const segs = path.split('/').filter(Boolean);
    segs.forEach((seg, i) => {
      const prefix = segs.slice(0, i + 1).join('/');
      const isFile = kind === 'blob' && i === segs.length - 1;
      items.push({
        label: seg,
        mono: true,
        to: isFile ? blobUrl(projectId, prefix) : treeUrl(projectId, prefix),
      });
    });
    return items;
  }, [t, projectId, projectName, path, kind]);

  const blob = kind === 'blob' ? (data as CodeBlob | null) : null;
  const tree = kind === 'tree' ? (data as CodeTree | null) : null;

  return (
    <div className="cb-page">
      <PageHeader
        breadcrumb={<Breadcrumb items={crumbs} />}
        title={t('projects.code.title')}
        meta={path ? <span className="cb-path">{path}</span> : undefined}
      />

      {/* Same tab row as the project detail page, so leaving the code browser
          for another tab is one click instead of a browser Back. The detail
          page reads `?tab=` on mount to land on the tab picked here. */}
      <ProjectTabs
        projectId={projectId}
        active="code"
        onSelect={(next) => navigate(`/projects/${projectId}?tab=${next}`)}
      />

      {loading && (
        <div className="cb-skeleton" aria-hidden="true">
          <span className="cb-skeleton-row" />
          <span className="cb-skeleton-row" />
          <span className="cb-skeleton-row" />
          <span className="cb-skeleton-row" />
        </div>
      )}

      {!loading && error !== null && <CodeError err={error} onRetry={retry} />}

      {!loading && error === null && tree && (
        <DirectoryView projectId={projectId} tree={tree} />
      )}

      {!loading && error === null && blob && (
        <FileView
          blob={blob}
          path={path}
          viewSource={viewSource}
          onToggleView={(source) =>
            setSearchParams(source ? { view: 'source' } : {}, { replace: true })
          }
          mdComponents={mdComponents}
        />
      )}
    </div>
  );
}

// ── Directory view ───────────────────────────────────────────────────────

function DirectoryView({ projectId, tree }: { projectId: string; tree: CodeTree }) {
  const { t } = useTranslation();
  if (tree.entries.length === 0) {
    return <p className="cb-empty">{t('projects.code.emptyDir')}</p>;
  }
  return (
    <>
      <table className="cb-tree">
        <thead>
          <tr>
            <th className="cb-col-name">{t('projects.code.colName')}</th>
            <th className="cb-col-size">{t('projects.code.colSize')}</th>
            <th className="cb-col-time">{t('projects.code.colModified')}</th>
          </tr>
        </thead>
        <tbody>
          {tree.entries.map((e) => (
            <tr key={e.path} className="cb-tree-row">
              <td className="cb-tree-name">
                <Link
                  className="cb-entry-link"
                  to={e.type === 'dir' ? treeUrl(projectId, e.path) : blobUrl(projectId, e.path)}
                  title={e.path}
                >
                  {e.type === 'dir' ? <IconFolder /> : <IconFileText />}
                  <span className="cb-entry-name">{e.name}</span>
                </Link>
              </td>
              <td className="cb-tree-size">{e.type === 'dir' ? '—' : fmtSize(e.size)}</td>
              <td className="cb-tree-time">{fmtRelative(e.mod_time)}</td>
            </tr>
          ))}
        </tbody>
      </table>
      {tree.truncated && (
        <p className="cb-truncated">
          {t('projects.code.truncated', { count: tree.entries.length })}
        </p>
      )}
    </>
  );
}

// ── File view ────────────────────────────────────────────────────────────

function FileView({
  blob,
  path,
  viewSource,
  onToggleView,
  mdComponents,
}: {
  blob: CodeBlob;
  path: string;
  viewSource: boolean;
  onToggleView: (source: boolean) => void;
  mdComponents: Record<string, ComponentType<any>>;
}) {
  const { t } = useTranslation();
  const markdown = isMarkdownPath(blob.path || path);
  const previewable = !blob.is_binary && !blob.too_large;

  return (
    <div className="cb-file">
      <div className="cb-file-head">
        <span className="cb-file-name">{blob.name}</span>
        <span className="cb-file-meta">
          {fmtSize(blob.size)}
          {previewable && blob.line_count > 0
            ? ` · ${t('projects.code.lines', { count: blob.line_count })}`
            : ''}
        </span>
        {markdown && previewable && (
          <span className="cb-view-switch">
            <button
              type="button"
              className={viewSource ? 'btn btn-sm' : 'btn btn-sm btn-primary'}
              onClick={() => onToggleView(false)}
            >
              {t('projects.code.preview')}
            </button>
            <button
              type="button"
              className={viewSource ? 'btn btn-sm btn-primary' : 'btn btn-sm'}
              onClick={() => onToggleView(true)}
            >
              {t('projects.code.source')}
            </button>
          </span>
        )}
      </div>

      {blob.too_large && (
        <p className="cb-placeholder">{t('projects.code.tooLarge', { size: fmtSize(blob.size) })}</p>
      )}
      {!blob.too_large && blob.is_binary && (
        <p className="cb-placeholder">{t('projects.code.binary')}</p>
      )}

      {previewable && markdown && !viewSource && (
        <div className="md-prose cb-md">
          <MarkdownRender content={blob.content} components={mdComponents} />
        </div>
      )}

      {previewable && (!markdown || viewSource) && (
        <div className="cb-scroll">
          <CodeBlock
            code={blob.content}
            lang={langFromPath(blob.path || path)}
            lineNumbers
          />
        </div>
      )}
    </div>
  );
}

// ── Errors ───────────────────────────────────────────────────────────────

function CodeError({ err, onRetry }: { err: unknown; onRetry: () => void }) {
  const { t } = useTranslation();
  const code = err instanceof ApiError ? err.code : '';
  let message: string;
  if (code === 'PATH_NOT_ALLOWED') {
    message = t('projects.code.notAllowed');
  } else if (code === 'PATH_NOT_FOUND') {
    message = t('projects.code.notFound');
  } else {
    message = t('projects.code.loadFailed', { msg: errorMessage(err) });
  }
  return (
    <div className="cb-error">
      <span className="cb-error-text">{message}</span>
      <button type="button" className="btn btn-sm" onClick={onRetry}>
        {t('projects.code.retry')}
      </button>
    </div>
  );
}
