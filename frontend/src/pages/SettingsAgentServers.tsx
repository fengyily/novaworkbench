import { useState, useEffect, useCallback, useRef } from 'react';
import { useTranslation } from 'react-i18next';
import {
  agentServersApi,
  type AgentServer,
  type CreateAgentServerReq,
  type UpdateAgentServerReq,
} from '../api/client';
import { fmtDateTime } from '../utils/intl';
import AgentWorktreeSetting from './AgentWorktreeSetting';
import './SettingsAgentServers.css';
import TestResult from '../components/TestResult';

// Status badge colors mirror the wizard/preflight pattern (CSS in index.css).
const statusBadge: Record<AgentServer['status'], string> = {
  unknown: 'badge-unknown',
  checking: 'badge-checking',
  installing: 'badge-installing',
  ready: 'badge-ready',
  error: 'badge-error',
};
// Status labels are i18n KEYS (resolved at render). The chip class drives
// the platform-color treatment.
const statusLabelKeys: Record<AgentServer['status'], string> = {
  unknown: 'settings.agentServersPage.statusUnknown',
  checking: 'settings.agentServersPage.statusChecking',
  installing: 'settings.agentServersPage.statusInstalling',
  ready: 'settings.agentServersPage.statusReady',
  error: 'settings.agentServersPage.statusError',
};

interface Form {
  name: string;
  host: string;
  port: number;
  username: string;
  auth_type: 'key' | 'password';
  auth_value: string;
  // Per-server work root; empty = global default.
  worktree_root: string;
}

const emptyForm: Form = {
  name: '',
  host: '',
  port: 22,
  username: 'root',
  auth_type: 'key',
  auth_value: '',
  worktree_root: '',
};

export default function SettingsAgentServers() {
  const { t } = useTranslation();
  const [servers, setServers] = useState<AgentServer[]>([]);
  const [loading, setLoading] = useState(true);
  const [error, setError] = useState('');
  const [toast, setToast] = useState('');

  const [showModal, setShowModal] = useState(false);
  const [editingId, setEditingId] = useState<string | null>(null);
  const [form, setForm] = useState<Form>(emptyForm);
  const [saving, setSaving] = useState(false);
  // Banner-level vs modal-level error are separate: a validation failure
  // shouldn't leak to the page-level red strip after the modal closes.
  const [modalError, setModalError] = useState('');

  // Per-server live-log state: serverId → SSE lines + running flag.
  const [logs, setLogs] = useState<Record<string, string[]>>({});
  const [busy, setBusy] = useState<Record<string, string>>({}); // serverId → 'check'|'install'|''
  const abortRef = useRef<Record<string, AbortController>>({});
  // Synchronous "测试连接" probe state. testingId is a single id (only one
  // handshake at a time — the SSH dial can block for a few seconds, and
  // letting the user spam-click creates needless churn). testResults maps
  // serverId → { ok, version } | { ok:false, code, message } so each row
  // can independently render a green badge or a <details> error.
  const [testingId, setTestingId] = useState<string>('');
  const [testResults, setTestResults] = useState<Record<string,
    { ok: true; version?: string } |
    { ok: false; code: string; message: string }
  >>({});

  const handleTest = async (id: string) => {
    setTestingId(id);
    setTestResults(prev => {
      const next = { ...prev };
      delete next[id];
      return next;
    });
    try {
      const res = await agentServersApi.test(id);
      setTestResults(prev => ({ ...prev, [id]: { ok: true, version: res.version } }));
    } catch (err: unknown) {
      const e = err as { error?: { code?: string; message?: string }; message?: string };
      const code = e?.error?.code ?? 'UNKNOWN';
      const message = e?.error?.message ?? e?.message ?? String(err);
      setTestResults(prev => ({ ...prev, [id]: { ok: false, code, message } }));
    } finally {
      setTestingId('');
    }
  };

  const load = useCallback(() => {
    setLoading(true);
    agentServersApi.list()
      .then((rows) => setServers(rows ?? []))
      .catch((err) => setError(err instanceof Error ? err.message : String(err)))
      .finally(() => setLoading(false));
  }, []);

  useEffect(() => { load(); }, [load]);

  // Page-refresh reconnect: the backend persists the running install's
  // job id in agent_servers.install_job_id (set by Install, cleared by
  // runInstall's defer on Finish). On mount, for any server that still
  // has a non-empty install_job_id, subscribe to that job's SSE stream so
  // the user picks up the live log + history replay instead of staring at
  // a frozen "Installing…" badge until the install finishes server-side.
  //
  // Guarded with a ref so the run-once intent is preserved across React
  // StrictMode double-mounts in dev — without the ref the first mount
  // would subscribe, then the immediate remount would open a second
  // duplicate SSE connection to the same job.
  const reconnectRanRef = useRef(false);
  useEffect(() => {
    if (reconnectRanRef.current) return;
    reconnectRanRef.current = true;
    let cancelled = false;
    (async () => {
      let rows: AgentServer[] = [];
      try {
        rows = (await agentServersApi.list()) ?? [];
      } catch {
        return;
      }
      if (cancelled) return;
      for (const s of rows) {
        if (!s.install_job_id) continue;
        // Skip if a fresh job is already being driven by startJob (e.g.
        // the user clicked Install then immediately refreshed; both paths
        // set busy, and startJob's AbortController would conflict).
        if (busy[s.id]) continue;
        setBusy((b) => ({ ...b, [s.id]: 'install' }));
        void subscribeToJob(s.id, s.install_job_id);
      }
    })();
    return () => {
      cancelled = true;
    };
    // subscribeToJob is intentionally omitted from deps: it reads load via
    // closure but is itself stable across renders (useCallback with [load]
    // dep — and load is also stable). Including it would re-fire the
    // reconnect every time load's identity changes.
    // eslint-disable-next-line react-hooks/exhaustive-deps
  }, []);

  const showToast = (msg: string) => {
    setToast(msg);
    window.setTimeout(() => setToast(''), 4000);
  };

  const openCreate = () => {
    setEditingId(null);
    setForm(emptyForm);
    setError('');
    setModalError('');
    setShowModal(true);
  };

  const openEdit = (s: AgentServer) => {
    setEditingId(s.id);
    setForm({
      name: s.name,
      host: s.host,
      port: s.port || 22,
      username: s.username || 'root',
      auth_type: (s.auth_type === 'password' ? 'password' : 'key'),
      auth_value: '', // never pre-fill — must be re-typed to rotate
      worktree_root: s.worktree_root || '',
    });
    setError('');
    setModalError('');
    setShowModal(true);
  };

  // Closing the modal must wipe the modal-local error so it doesn't bleed
  // onto the page-level red strip (setError) after dismissal.
  const closeModal = () => {
    setShowModal(false);
    setModalError('');
  };

  const handleSave = async () => {
    if (!form.name.trim() || !form.host.trim()) {
      setModalError(t('settings.agentServersPage.errRequired'));
      return;
    }
    if (!editingId && !form.auth_value.trim()) {
      setModalError(t('settings.agentServersPage.errCredential'));
      return;
    }
    setSaving(true);
    setModalError('');
    try {
      if (editingId) {
        const req: UpdateAgentServerReq = {
          name: form.name,
          host: form.host,
          port: form.port,
          username: form.username,
          auth_type: form.auth_type,
          worktree_root: form.worktree_root.trim(),
        };
        // Only send auth_value when the user actually re-typed one. nil
        // (= undefined here) preserves the existing ciphertext.
        if (form.auth_value) req.auth_value = form.auth_value;
        await agentServersApi.update(editingId, req);
      } else {
        const req: CreateAgentServerReq = {
          name: form.name,
          host: form.host,
          port: form.port,
          username: form.username,
          auth_type: form.auth_type,
          auth_value: form.auth_value,
          worktree_root: form.worktree_root.trim(),
        };
        await agentServersApi.create(req);
      }
      closeModal();
      showToast(editingId ? t('settings.agentServersPage.savedToast') : t('settings.agentServersPage.addedToast'));
      load();
    } catch (err) {
      setModalError(err instanceof Error ? err.message : String(err));
    } finally {
      setSaving(false);
    }
  };

  const handleDelete = async (id: string) => {
    if (!window.confirm(t('settings.agentServersPage.deleteConfirm'))) return;
    try {
      await agentServersApi.remove(id);
      showToast(t('settings.agentServersPage.deletedToast'));
      load();
    } catch (err) {
      showToast(t('settings.agentServersPage.deleteFailPrefix') + (err instanceof Error ? err.message : String(err)));
    }
  };

  // Subscribe to an existing job's SSE stream and pump lines into the log
  // panel. Split out from startJob so the page-refresh reconnect path can
  // pass a jobId already persisted in agent_servers.install_job_id without
  // re-clearing the log (which would discard lines the user wants to keep
  // visible across reloads). streamJobSSE replays the full history first
  // so the user sees everything that happened while they were away.
  //
  // Handles three terminal cases:
  //   1. `job_done` frame → Finish arrived cleanly; reload to pick up the
  //      cleared install_job_id and the post-install server status.
  //   2. HTTP 404 (e.g. backend restarted and JobStore evicted the job while
  //      DB still held the old id) → assume stale, reload to clear.
  //   3. fetch error / aborted → mark not-busy so the button re-enables.
  //
  // Defined before startJob so startJob can list it as a dep without an
  // ordering dance. `load` is wrapped in useCallback with no deps so its
  // identity is stable; listing it is harmless and keeps oxlint happy.
  const subscribeToJob = useCallback(async (serverId: string, jobId: string) => {
    const ctrl = new AbortController();
    abortRef.current[serverId] = ctrl;
    try {
      const resp = await fetch(agentServersApi.jobStreamUrl(jobId), {
        headers: { Authorization: `Bearer ${localStorage.getItem('nova_token') || ''}` },
        signal: ctrl.signal,
      });
      if (!resp.ok || !resp.body) {
        // 404 = the job is gone from JobStore (most likely because the
        // backend restarted and the in-memory ring buffer was cleared
        // while the DB still held this install_job_id). Reload to pick
        // up the cleared id and the post-install status.
        if (resp.status === 404) {
          load();
          return;
        }
        throw new Error(t('settings.agentServersPage.sseFailPrefix') + resp.status);
      }

      const reader = resp.body.getReader();
      const decoder = new TextDecoder();
      let buf = '';
      let done = false;
      while (!done) {
        const { value, done: rdDone } = await reader.read();
        done = rdDone;
        if (value) buf += decoder.decode(value, { stream: true });
        let nl;
        while ((nl = buf.indexOf('\n\n')) >= 0) {
          const frame = buf.slice(0, nl);
          buf = buf.slice(nl + 2);
          // Skip keepalive comments (": ping")
          if (frame.startsWith(':')) continue;
          const line = frame.replace(/^data:\s*/, '');
          try {
            const parsed = JSON.parse(line);
            if (parsed.type === 'job_done') {
              setBusy((b) => ({ ...b, [serverId]: '' }));
              load(); // refresh status badge + install_job_id (now cleared by defer)
              return;
            }
            if (parsed.content) {
              setLogs((l) => ({ ...l, [serverId]: [...(l[serverId] ?? []), parsed.content] }));
            }
          } catch {
            // ignore non-JSON frames
          }
        }
      }
    } catch (err) {
      // AbortError is the cancelJob path — silent, the button click already
      // cleared busy. Any other error is a real failure: surface it.
      if ((err as Error)?.name !== 'AbortError') {
        setLogs((l) => ({ ...l, [serverId]: [...(l[serverId] ?? []), `❌ ${err instanceof Error ? err.message : String(err)}`] }));
      }
    } finally {
      setBusy((b) => ({ ...b, [serverId]: '' }));
      delete abortRef.current[serverId];
    }
  }, [load, t]);

  // Stream a check/install job to the per-server log panel. Reuses the SSE
  // pump pattern the wizard's CodingChat uses: open POST → fetch response
  // stream → parse `data:` lines → append to log. The actual SSE pump lives
  // in subscribeToJob so the mount-time reconnect path can reuse it without
  // clearing the log buffer (which would drop the history replay).
  const startJob = useCallback(async (serverId: string, action: 'check' | 'install' | 'cleanup') => {
    setBusy((b) => ({ ...b, [serverId]: action }));
    setLogs((l) => ({ ...l, [serverId]: [] }));

    let jobId = '';
    try {
      let res;
      if (action === 'check') res = await agentServersApi.check(serverId);
      else if (action === 'install') res = await agentServersApi.install(serverId);
      else res = await agentServersApi.cleanup(serverId);
      jobId = res.job_id;
    } catch (err) {
      setLogs((l) => ({ ...l, [serverId]: [...(l[serverId] ?? []), t('settings.agentServersPage.submitFailPrefix') + (err instanceof Error ? err.message : String(err))] }));
      setBusy((b) => ({ ...b, [serverId]: '' }));
      return;
    }

    await subscribeToJob(serverId, jobId);
  }, [subscribeToJob, t]);

  const cancelJob = (serverId: string) => {
    abortRef.current[serverId]?.abort();
    setBusy((b) => ({ ...b, [serverId]: '' }));
  };

  return (
    <div className="settings-section">
      <div className="section-header">
        <div>
          <h3 className="settings-section-title">{t('settings.agentServersPage.title')}</h3>
          <p className="settings-section-desc">
            {t('settings.agentServersPage.desc')}
          </p>
        </div>
        <button className="btn btn-primary" onClick={openCreate}>{t('settings.agentServersPage.addBtn')}</button>
      </div>

      <AgentWorktreeSetting />

      {error && <div className="form-error">❌ {error}</div>}
      {toast && <div className="form-toast">✅ {toast}</div>}

      <div className="security-banner">
        {t('settings.agentServersPage.securityBanner')}{' '}
        <code>{t('settings.agentServersPage.securityBannerPath')}</code>
        {t('settings.agentServersPage.securityBannerTail')}
      </div>

      {loading ? (
        <div className="loading">{t('settings.agentServersPage.loading')}</div>
      ) : servers.length === 0 ? (
        <div className="empty-state">
          <span className="empty-state-mark" aria-hidden="true">🛰️</span>
          <div className="empty-state-title">{t('settings.agentServersPage.emptyTitle')}</div>
          <div className="empty-state-desc">
            {t('settings.agentServersPage.emptyDesc')}
          </div>
          <button className="btn btn-primary" onClick={openCreate} style={{ marginTop: 14 }}>
            {t('settings.agentServersPage.addBtn')}
          </button>
        </div>
      ) : (
        <div className="server-list">
          {servers.map((s) => (
            <ServerCard
              key={s.id}
              server={s}
              logs={logs[s.id] ?? []}
              busy={busy[s.id] || ''}
              testing={testingId === s.id}
              testResult={testResults[s.id]}
              onTest={() => handleTest(s.id)}
              onEdit={() => openEdit(s)}
              onDelete={() => handleDelete(s.id)}
              onCheck={() => startJob(s.id, 'check')}
              onInstall={() => startJob(s.id, 'install')}
              onCleanup={() => {
                if (!window.confirm(t('settings.agentServersPage.cleanupConfirm', { host: s.host }))) return;
                void startJob(s.id, 'cleanup');
              }}
              onCancel={() => cancelJob(s.id)}
            />
          ))}
        </div>
      )}

      {showModal && (
        <div className="modal-overlay" onClick={closeModal}>
          <div className="modal-content" onClick={(e) => e.stopPropagation()}>
            <h3>{editingId ? t('settings.agentServersPage.modalEditTitle') : t('settings.agentServersPage.modalAddTitle')}</h3>
            {modalError && <div className="form-error">❌ {modalError}</div>}
            <div className="form-group">
              <label>{t('settings.agentServersPage.labelName')}</label>
              <input
                type="text"
                className="form-input"
                value={form.name}
                onChange={(e) => setForm({ ...form, name: e.target.value })}
                placeholder={t('settings.agentServersPage.namePlaceholder')}
              />
            </div>
            <div className="form-group">
              <label>{t('settings.agentServersPage.labelHost')}</label>
              <input
                type="text"
                className="form-input"
                value={form.host}
                onChange={(e) => setForm({ ...form, host: e.target.value })}
                placeholder={t('settings.agentServersPage.hostPlaceholder')}
              />
            </div>
            <div className="form-row">
              <div className="form-group">
                <label>{t('settings.agentServersPage.labelPort')}</label>
                <input
                  type="number"
                  className="form-input"
                  value={form.port}
                  onChange={(e) => setForm({ ...form, port: parseInt(e.target.value || '22', 10) })}
                  min={1}
                  max={65535}
                />
              </div>
              <div className="form-group">
                <label>{t('settings.agentServersPage.labelUsername')}</label>
                <input
                  type="text"
                  className="form-input"
                  value={form.username}
                  onChange={(e) => setForm({ ...form, username: e.target.value })}
                />
              </div>
            </div>
            <div className="form-group">
              <label>{t('settings.agentServersPage.labelWorktreeRoot')}</label>
              <input
                type="text"
                className="form-input"
                value={form.worktree_root}
                onChange={(e) => setForm({ ...form, worktree_root: e.target.value })}
                placeholder={t('settings.agentServersPage.worktreeRootPlaceholder')}
              />
              <p className="settings-section-desc">{t('settings.agentServersPage.worktreeRootHint')}</p>
            </div>
            <div className="form-group">
              <label>{t('settings.agentServersPage.labelAuth')}</label>
              <select
                className="form-input"
                value={form.auth_type}
                onChange={(e) => setForm({ ...form, auth_type: e.target.value as 'key' | 'password' })}
              >
                <option value="key">{t('settings.agentServersPage.authKey')}</option>
                <option value="password">{t('settings.agentServersPage.authPassword')}</option>
              </select>
            </div>
            <div className="form-group">
              <label>
                {form.auth_type === 'key' ? t('settings.agentServersPage.labelKeyOrPwd') : t('settings.agentServersPage.labelPwd')}
                {editingId && <span className="hint">{t('settings.agentServersPage.keyKeepHint')}</span>}
              </label>
              <textarea
                className="form-input"
                value={form.auth_value}
                onChange={(e) => setForm({ ...form, auth_value: e.target.value })}
                placeholder={
                  form.auth_type === 'key'
                    ? t('settings.agentServersPage.keyPlaceholder')
                    : t('settings.agentServersPage.passwordPlaceholder')
                }
                rows={form.auth_type === 'key' ? 8 : 2}
                style={{ fontFamily: form.auth_type === 'key' ? 'monospace' : 'inherit' }}
              />
            </div>
            <div className="form-actions stack-mobile">
              <button className="btn" onClick={closeModal} disabled={saving}>{t('settings.agentServersPage.cancel')}</button>
              <button className="btn btn-primary" onClick={handleSave} disabled={saving}>
                {saving ? t('settings.agentServersPage.saving') : t('settings.agentServersPage.save')}
              </button>
            </div>
          </div>
        </div>
      )}
    </div>
  );
}

// AgentInventoryPanel — collapsible "资产详情" panel inside each server card.
// Renders three sections (runtime paths / system info / last-collected time).
// Each field falls back to the i18n "—" placeholder when the DB column is
// empty (e.g. before the first install completes). The system_info column
// is parsed as JSON on render — see backend collectSystemInfo for the shape.
function AgentInventoryPanel({ server }: { server: AgentServer }) {
  const { t } = useTranslation();
  const empty = t('settings.agentServersPage.detailEmpty');

  // Parse system_info on the fly. The backend wraps everything in json
  // tags; a failed parse (e.g. legacy row with raw text) yields an empty
  // struct so the panel renders placeholders rather than blowing up.
  let sys: {
    os?: string; kernel?: string; hostname?: string;
    cpus?: string; mem_total?: string; disk_usage?: string;
    ips?: string[]; uptime?: string; claude_version?: string;
  } = {};
  if (server.system_info) {
    try {
      sys = JSON.parse(server.system_info);
    } catch {
      sys = {};
    }
  }

  const hasAnyData =
    server.claude_bin ||
    server.node_bin ||
    server.extra_paths ||
    sys.os ||
    sys.kernel ||
    sys.hostname;
  if (!hasAnyData) {
    // Nothing to show — render a tiny hint line instead of an empty
    // <details> so the user knows the feature is wired up but waiting on
    // a Check / Install run.
    return (
      <div className="server-card-inventory server-card-inventory--empty">
        {t('settings.agentServersPage.detailNeverCollected')}
      </div>
    );
  }

  const summary = server.system_info_collected_at
    ? t('settings.agentServersPage.detailCollectedAt', {
        // fmtDateTime is the locale-aware formatter defined in
        // utils/intl.ts — passing Date.prototype.toLocaleString()
        // directly was banned by that file's contract (browser locale
        // ≠ app language after a switch) AND made i18next render the
        // raw "{time}" placeholder because the formatted output contained
        // characters the interpolation engine couldn't safely
        // round-trip through t(key, options). Pre-formatting to a plain
        // string here sidesteps both issues.
        time: fmtDateTime(server.system_info_collected_at),
      })
    : t('settings.agentServersPage.detailNeverCollected');

  const copy = (value: string) => {
    if (!value) return;
    if (navigator.clipboard?.writeText) {
      navigator.clipboard.writeText(value).catch(() => undefined);
    }
  };

  const field = (label: string, value: string) => (
    <div className="inv-row">
      <span className="inv-label">{label}</span>
      {value ? (
        <button
          type="button"
          className="inv-value inv-value--copyable"
          title={value}
          onClick={() => copy(value)}
        >
          {value}
        </button>
      ) : (
        <span className="inv-value inv-value--empty">{empty}</span>
      )}
    </div>
  );

  const extraPathList = server.extra_paths
    ? server.extra_paths.split('\n').filter(Boolean)
    : [];

  return (
    <details className="server-card-inventory">
      <summary className="server-card-inventory-summary">
        <span className="inv-glyph">🔍</span>
        <span>{t('settings.agentServersPage.detailSummary')}</span>
        <span className="inv-time">· {summary}</span>
      </summary>
      <div className="server-card-inventory-body">
        <div className="inv-section">
          <div className="inv-section-title">
            {t('settings.agentServersPage.detailSectionRuntime')}
          </div>
          {field(t('settings.agentServersPage.detailClaudeBin'), server.claude_bin)}
          {field(t('settings.agentServersPage.detailNodeBin'), server.node_bin)}
          {extraPathList.length > 0 ? (
            <div className="inv-row">
              <span className="inv-label">{t('settings.agentServersPage.detailExtraPaths')}</span>
              <ul className="inv-paths">
                {extraPathList.map((p) => (
                  <li key={p}>
                    <button
                      type="button"
                      className="inv-value inv-value--copyable"
                      title={p}
                      onClick={() => copy(p)}
                    >
                      {p}
                    </button>
                  </li>
                ))}
              </ul>
            </div>
          ) : (
            <div className="inv-row">
              <span className="inv-label">{t('settings.agentServersPage.detailExtraPaths')}</span>
              <span className="inv-value inv-value--empty">{empty}</span>
            </div>
          )}
        </div>
        <div className="inv-section">
          <div className="inv-section-title">
            {t('settings.agentServersPage.detailSectionSystem')}
          </div>
          {field(t('settings.agentServersPage.sysOS'), sys.os || '')}
          {field(t('settings.agentServersPage.sysKernel'), sys.kernel || '')}
          {field(t('settings.agentServersPage.sysHostname'), sys.hostname || '')}
          {field(t('settings.agentServersPage.sysCPUs'), sys.cpus || '')}
          {field(t('settings.agentServersPage.sysMem'), sys.mem_total || '')}
          {field(t('settings.agentServersPage.sysDisk'), sys.disk_usage || '')}
          {field(
            t('settings.agentServersPage.sysUptime'),
            sys.uptime || '',
          )}
          {field(t('settings.agentServersPage.sysClaudeVersion'), sys.claude_version || '')}
          {sys.ips && sys.ips.length > 0 ? (
            <div className="inv-row">
              <span className="inv-label">{t('settings.agentServersPage.sysIPs')}</span>
              <ul className="inv-paths">
                {sys.ips.map((ip) => (
                  <li key={ip}>
                    <button
                      type="button"
                      className="inv-value inv-value--copyable"
                      title={ip}
                      onClick={() => copy(ip)}
                    >
                      {ip}
                    </button>
                  </li>
                ))}
              </ul>
            </div>
          ) : (
            <div className="inv-row">
              <span className="inv-label">{t('settings.agentServersPage.sysIPs')}</span>
              <span className="inv-value inv-value--empty">{empty}</span>
            </div>
          )}
        </div>
      </div>
    </details>
  );
}

function ServerCard({
  server, logs, busy, testing, testResult,
  onTest, onEdit, onDelete, onCheck, onInstall, onCleanup, onCancel,
}: {
  server: AgentServer;
  logs: string[];
  busy: string;
  testing: boolean;
  testResult?: { ok: true; version?: string } | { ok: false; code: string; message: string };
  onTest: () => void;
  onEdit: () => void;
  onDelete: () => void;
  onCheck: () => void;
  onInstall: () => void;
  onCleanup: () => void;
  onCancel: () => void;
}) {
  const { t } = useTranslation();
  const [expanded, setExpanded] = useState(true); // expanded by default — install logs are the main signal
  const logRef = useRef<HTMLPreElement>(null);
  const showLogs = busy !== '' || logs.length > 0;

  // Auto-scroll the terminal panel to the bottom whenever new lines arrive.
  // Without this a streaming install fills the panel above the fold and the
  // user has to manually drag the scrollbar to keep up.
  useEffect(() => {
    if (logRef.current && (busy !== '' || logs.length > 0)) {
      logRef.current.scrollTop = logRef.current.scrollHeight;
    }
  }, [logs, busy]);

  return (
    <div className="server-card">
      <div className="server-card-header">
        <div className="server-card-info">
          <div className="server-card-title-row">
            {/* Indigo pulse — twin of .ai-pulse-dot.is-work, surfaces "agent
                is doing something" using the platform's AI-busy vocabulary. */}
            {busy !== '' && <span className="agent-pulse" aria-hidden="true" />}
            <h4>{server.name}</h4>
            <span className={`badge ${statusBadge[server.status]}`}>{t(statusLabelKeys[server.status])}</span>
          </div>
          <div className="server-card-meta">
            {/* Terminal-style SSH connection: "$ ssh user@host:port". The "$"
                prefix and host part are split so the prompt can stay muted
                while the host is highlighted — like a real terminal line. */}
            <span className="server-card-ssh">
              <span className="server-card-ssh-prompt">{t('settings.agentServersPage.sshPrefix')}</span>
              <span className="server-card-ssh-host">{server.username}@{server.host}:{server.port}</span>
            </span>
            <span className="server-card-check-time">
              {t('settings.agentServersPage.workRootPrefix')}
              {server.worktree_root || t('settings.agentServersPage.workRootDefault')}
            </span>
            {server.last_check_at && (
              <span className="server-card-check-time">
                {t('settings.agentServersPage.lastCheckPrefix')}{new Date(server.last_check_at).toLocaleString()}
              </span>
            )}
          </div>
          {server.check_result && (
            <div className="server-card-result">{server.check_result}</div>
          )}
          <AgentInventoryPanel server={server} />
        </div>
        <div className="server-card-actions">
          <button className="btn" onClick={onCheck} disabled={busy !== ''}>{t('settings.agentServersPage.btnCheck')}</button>
          <button className="btn" onClick={onInstall} disabled={busy !== ''}>{t('settings.agentServersPage.btnInstall')}</button>
          <button className="btn" onClick={onCleanup} disabled={busy !== ''}>{t('settings.agentServersPage.btnCleanup')}</button>
          <button className="btn" onClick={onTest} disabled={busy !== '' || testing}>
            {testing ? t('settings.agentServersPage.testInProgress') : t('settings.agentServersPage.testLabel')}
          </button>
          <button className="btn" onClick={onEdit} disabled={busy !== ''}>{t('settings.agentServersPage.btnEdit')}</button>
          <button className="btn btn-danger" onClick={onDelete} disabled={busy !== ''}>{t('settings.agentServersPage.btnDelete')}</button>
        </div>
        {testResult && (
          testResult.ok ? (
            <TestResult tone="ok">{t('settings.agentServersPage.testSuccess', { version: testResult.version ?? '' })}</TestResult>
          ) : (
            <TestResult
              tone="error"
              detail={testResult.message}
              detailLabel={t('common.actions.details')}
            >
              {t('settings.agentServersPage.testFailed', { code: testResult.code })}
            </TestResult>
          )
        )}
      </div>
      {showLogs && (
        <div className="server-card-logs">
          <div className="server-card-logs-header">
            <span className="server-card-logs-header-left">
              {t('settings.agentServersPage.logHeader')}
              {busy !== '' && <span className="server-card-caret" aria-hidden="true" />}
            </span>
            {busy !== '' ? (
              <button className="btn-link" onClick={onCancel}>{t('settings.agentServersPage.cancel')}</button>
            ) : (
              <button className="btn-link" onClick={() => setExpanded((v) => !v)}>
                {expanded ? t('settings.agentServersPage.btnCollapse') : t('settings.agentServersPage.btnExpand')}
              </button>
            )}
          </div>
          {expanded && (
            <pre className="server-card-log" ref={logRef}>
              {logs.length === 0 ? t('settings.agentServersPage.logEmpty') : logs.join('\n')}
            </pre>
          )}
        </div>
      )}
    </div>
  );
}