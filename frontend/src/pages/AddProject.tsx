import { useEffect, useMemo, useRef, useState } from 'react';
import { useBusyFlag } from '../utils/useBusyFlag';
import { useNavigate } from 'react-router-dom';
import { useTranslation } from 'react-i18next';
import { platformApi, projectsApi, type LocalPathProbe, type PlatformToken } from '../api/client';
import { errorMessage } from '../utils/errMsg';
import FolderPicker from '../components/FolderPicker';
import './AddProject.css';

// Best-effort host → platform map. Mirrors backend internal/service/project.go
// hostPlatform(). Unknown hosts (self-hosted GitLab/Gitea) need a manually
// picked token.
function detectPlatform(url: string): string {
  const m = url.match(/^(?:https?|git|ssh):\/\/(?:[^@/]+@)?([^/:]+)/)
    ?? url.match(/^git@([^:]+):/);
  if (!m) return '';
  const host = m[1].toLowerCase();
  if (host === 'github.com') return 'github';
  if (host === 'gitlab.com') return 'gitlab';
  // Self-hosted GitLab/Gitea can only be inferred from the chosen token's
  // base_url — leave blank so the user picks manually.
  return '';
}

// How long to wait after the last keystroke before probing the path.
const PROBE_DEBOUNCE_MS = 400;

type Mode = 'local' | 'remote';

export default function AddProject() {
  const { t } = useTranslation();
  const navigate = useNavigate();
  const [mode, setMode] = useState<Mode>('local');
  const [localPath, setLocalPath] = useState('');
  const [remoteUrl, setRemoteUrl] = useState('');
  const [workdir, setWorkdir] = useState('');
  const [branch, setBranch] = useState('');
  const [tokens, setTokens] = useState<PlatformToken[]>([]);
  const [platformTokenId, setPlatformTokenId] = useState('');
  const { busy: loading, withBusy } = useBusyFlag();
  const [error, setError] = useState<string | null>(null);
  const [probe, setProbe] = useState<LocalPathProbe | null>(null);
  const [probing, setProbing] = useState(false);

  // Pull the platform-token list once. The list endpoint omits the raw
  // secret, so it's safe to surface here.
  useEffect(() => {
    platformApi.list()
      .then(data => setTokens(data ?? []))
      .catch(() => setTokens([]));
  }, []);

  // Probe the typed path (debounced) so the page can tell the user what it
  // found before they hit "add". The probe is read-only on the server.
  const probeSeq = useRef(0);
  useEffect(() => {
    const path = localPath.trim();
    if (mode !== 'local' || !path) {
      setProbe(null);
      setProbing(false);
      return;
    }
    setProbing(true);
    const seq = ++probeSeq.current;
    const timer = setTimeout(() => {
      projectsApi.probeLocal(path)
        .then(result => {
          // Ignore a stale response — the user may have typed again.
          if (seq === probeSeq.current) setProbe(result);
        })
        .catch(() => {
          if (seq === probeSeq.current) setProbe(null);
        })
        .finally(() => {
          if (seq === probeSeq.current) setProbing(false);
        });
    }, PROBE_DEBOUNCE_MS);
    return () => clearTimeout(timer);
  }, [localPath, mode]);

  // The platform of the probed origin decides which tokens are relevant in
  // local mode; the remote URL drives it in remote mode.
  const inferredPlatform = useMemo(
    () => detectPlatform(mode === 'local' ? probe?.origin_url ?? '' : remoteUrl),
    [mode, probe?.origin_url, remoteUrl],
  );
  // Filter the token dropdown to the inferred platform when the URL host
  // is recognizable (github.com / gitlab.com). For self-hosted URLs we
  // show everything and let the user pick.
  const visibleTokens = inferredPlatform
    ? tokens.filter(t => t.platform === inferredPlatform)
    : tokens;

  // The submit button stays disabled until the path looks like a usable
  // git repository that hasn't been registered yet. The backend re-checks
  // all of this, so this is only a convenience.
  const localReady = !!(probe && probe.exists && probe.is_git && !probe.already_added);
  const canSubmit = mode === 'local' ? localReady : !!remoteUrl;

  const handleSubmit = () => {
    if (!canSubmit) return;
    return withBusy(async () => {
      setError(null);
      try {
        const chosen = tokens.find(t => t.id === platformTokenId);
        // A platform on its own means nothing to the server — the platform
        // and the token must travel together. Only send them when the user
        // actually picked a token.
        const platformType = platformTokenId ? chosen?.platform ?? inferredPlatform : '';
        if (mode === 'local') {
          await projectsApi.add({
            local_path: localPath.trim(),
            branch: branch || undefined,
            platform_type: platformType || undefined,
            platform_token_id: platformTokenId || undefined,
          });
        } else {
          await projectsApi.add({
            remote_url: remoteUrl.trim(),
            branch: branch || undefined,
            local_path: workdir.trim() || undefined,
            platform_type: platformType || undefined,
            platform_token_id: platformTokenId || undefined,
          });
        }
        navigate('/');
      } catch (err: unknown) {
        setError(errorMessage(err));
      }
    });
  };

  return (
    <div className="add-project-page">
      <h1 className="page-title">{t('projects.add.title')}</h1>

      <div className="add-project-card">
        <div className="mode-tabs">
          <button
            type="button"
            className={`mode-tab ${mode === 'local' ? 'active' : ''}`}
            onClick={() => setMode('local')}
          >
            {t('projects.add.modeLocal')}
          </button>
          <button
            type="button"
            className={`mode-tab ${mode === 'remote' ? 'active' : ''}`}
            onClick={() => setMode('remote')}
          >
            {t('projects.add.modeRemote')}
          </button>
        </div>

        {mode === 'local' ? (
          <>
            <div className="form-group">
              <label>{t('projects.add.localPathLabel')}</label>
              <input
                type="text"
                value={localPath}
                onChange={e => setLocalPath(e.target.value)}
                placeholder={t('projects.add.localPathPlaceholder')}
                className="form-input"
              />
            </div>

            <FolderPicker value={localPath} onChange={setLocalPath} />

            <div className="probe-result">
              {probing && <div className="probe-line">{t('projects.add.probeChecking')}</div>}
              {!probing && probe && (
                <>
                  {!probe.exists && <div className="probe-line probe-bad">{t('projects.add.probeNotFound')}</div>}
                  {probe.exists && !probe.is_dir && <div className="probe-line probe-bad">{t('projects.add.probeNotGit')}</div>}
                  {probe.exists && probe.is_dir && !probe.is_git && (
                    <div className="probe-line probe-bad">{t('projects.add.probeNotGit')}</div>
                  )}
                  {probe.is_git && <div className="probe-line probe-ok">{t('projects.add.probeIsGit')}</div>}
                  {probe.already_added && <div className="probe-line probe-warn">{t('projects.add.probeAlreadyAdded')}</div>}
                  {probe.is_git && (
                    <>
                      <div className="probe-line">
                        {t('projects.add.probeOrigin')}: <code>{probe.origin_url || t('projects.add.probeNoOrigin')}</code>
                      </div>
                      <div className="probe-line">
                        {t('projects.add.probeBaseBranch')}: <code>{probe.default_branch || '-'}</code>
                      </div>
                    </>
                  )}
                </>
              )}
            </div>

            {probe && !probe.is_git && probe.git_children.length > 0 && (
              <div className="probe-children">
                <div className="probe-children-title">{t('projects.add.probeChildrenTitle')}</div>
                {probe.git_children.map(child => (
                  <button
                    type="button"
                    key={child.path}
                    className="probe-child-btn"
                    onClick={() => setLocalPath(child.path)}
                  >
                    {child.name}
                  </button>
                ))}
              </div>
            )}

            <div className="form-group">
              <label>{t('projects.add.baseBranchLabel')}</label>
              <input
                type="text"
                value={branch}
                onChange={e => setBranch(e.target.value)}
                placeholder={t('projects.add.baseBranchPlaceholder')}
                className="form-input"
              />
            </div>
          </>
        ) : (
          <>
            <div className="form-group">
              <label>{t('projects.add.remoteLabel')}</label>
              <input
                type="text"
                value={remoteUrl}
                onChange={e => setRemoteUrl(e.target.value)}
                placeholder={t('projects.add.remotePlaceholder')}
                className="form-input"
              />
              {inferredPlatform && (
                <span className="input-hint">
                  {t('projects.add.detected', { platform: inferredPlatform === 'github' ? 'GitHub' : inferredPlatform === 'gitlab' ? 'GitLab' : inferredPlatform })}
                </span>
              )}
            </div>
            <div className="form-group">
              <label>{t('projects.add.workdirLabel')}</label>
              <input
                type="text"
                value={workdir}
                onChange={e => setWorkdir(e.target.value)}
                placeholder={t('projects.add.workdirPlaceholder')}
                className="form-input"
              />
              <span className="input-hint">{t('projects.add.workdirHint')}</span>
            </div>
            <div className="form-group">
              <label>{t('projects.add.branchLabel')}</label>
              <input
                type="text"
                value={branch}
                onChange={e => setBranch(e.target.value)}
                placeholder={t('projects.add.branchPlaceholder')}
                className="form-input"
              />
            </div>
          </>
        )}

        <div className="form-group">
          <label>{t('projects.add.tokenLabel')}</label>
          <select
            value={platformTokenId}
            onChange={e => setPlatformTokenId(e.target.value)}
            className="form-input"
          >
            <option value="">{t('projects.add.tokenNone')}</option>
            {visibleTokens.map(t => (
              <option key={t.id} value={t.id}>
                {t.name} ({t.platform})
              </option>
            ))}
          </select>
          {visibleTokens.length === 0 && tokens.length > 0 && (
            <span className="input-hint">
              {t('projects.add.noMatchingToken')}
            </span>
          )}
          {tokens.length === 0 && (
            <span className="input-hint">
              {t('projects.add.noTokens')}
            </span>
          )}
        </div>

        {error && <div className="form-error">❌ {error}</div>}

        <div className="form-actions stack-mobile">
          <button className="btn" onClick={() => navigate('/')}>{t('projects.add.cancel')}</button>
          <button
            className="btn btn-primary"
            onClick={handleSubmit}
            disabled={loading || !canSubmit}
          >
            {loading ? t('projects.add.adding') : t('projects.add.submit')}
          </button>
        </div>
      </div>
    </div>
  );
}
