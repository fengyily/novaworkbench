import { useCallback, useEffect, useState } from 'react';
import { useTranslation } from 'react-i18next';
import { Link } from 'react-router-dom';
import {
  channelApi, projectsApi,
  type IMBinding, type IMBindingTestItem, type IMChannel, type IMChannelUpsertReq, type IMMessage, type Project,
} from '../api/client';
import { errorMessage } from '../utils/errMsg';
import { fmtDateTime } from '../utils/intl';
import ChannelBindingModal from './ChannelBindingModal';
import './SettingsChannels.css';

// 设置 → IM 频道。Layout: channel list (left) + channel form / bindings /
// message log (right). The credential field is write-only — an empty value on
// update means "keep the stored one" (the API never returns the plaintext).
const emptyChannel = (): IMChannelUpsertReq => ({
  kind: 'slack',
  name: '',
  app_id: '',
  base_url: '',
  auth_value: '',
  active: true,
});

function statusBadge(status: string): string {
  if (status === 'ready') return 'ch-badge--ready';
  if (status === 'error') return 'ch-badge--error';
  return 'ch-badge--muted';
}

export default function SettingsChannels() {
  const { t } = useTranslation();
  const [loading, setLoading] = useState(true);
  const [error, setError] = useState('');
  const [info, setInfo] = useState('');
  const [channels, setChannels] = useState<IMChannel[]>([]);
  const [selected, setSelected] = useState<IMChannel | null>(null);
  const [form, setForm] = useState<IMChannelUpsertReq>(emptyChannel());
  const [creating, setCreating] = useState(false);
  const [saving, setSaving] = useState(false);
  const [verifying, setVerifying] = useState(false);
  const [bindings, setBindings] = useState<IMBinding[]>([]);
  const [messages, setMessages] = useState<IMMessage[]>([]);
  const [statusFilter, setStatusFilter] = useState('');
  const [projects, setProjects] = useState<Project[]>([]);
  const [modalBinding, setModalBinding] = useState<IMBinding | null>(null);
  const [modalOpen, setModalOpen] = useState(false);
  const [testItems, setTestItems] = useState<IMBindingTestItem[] | null>(null);
  const [testingId, setTestingId] = useState('');

  const loadChannels = useCallback(async () => {
    setLoading(true);
    setError('');
    try {
      const resp = await channelApi.list();
      setChannels(resp.items ?? []);
    } catch (err: unknown) {
      setError(errorMessage(err));
    } finally {
      setLoading(false);
    }
  }, []);

  const loadDetail = useCallback(async (ch: IMChannel, status: string) => {
    try {
      const [b, m] = await Promise.all([
        channelApi.listBindings(ch.id),
        channelApi.messages(ch.id, status),
      ]);
      setBindings(b.items ?? []);
      setMessages(m.items ?? []);
    } catch (err: unknown) {
      setError(errorMessage(err));
    }
  }, []);

  useEffect(() => { void loadChannels(); }, [loadChannels]);
  useEffect(() => {
    projectsApi.list().then(setProjects).catch(() => setProjects([]));
  }, []);

  const selectChannel = (ch: IMChannel) => {
    setSelected(ch);
    setCreating(false);
    setForm({
      kind: ch.kind,
      name: ch.name,
      app_id: ch.app_id,
      base_url: ch.base_url,
      auth_value: '',
      active: ch.active,
    });
    setTestItems(null);
    void loadDetail(ch, statusFilter);
  };

  const startCreate = () => {
    setSelected(null);
    setCreating(true);
    setBindings([]);
    setMessages([]);
    setTestItems(null);
    setForm(emptyChannel());
  };

  const handleSave = async () => {
    setSaving(true);
    setError('');
    setInfo('');
    try {
      const saved = selected
        ? await channelApi.update(selected.id, form)
        : await channelApi.create(form);
      setInfo(t('channels.saved'));
      setCreating(false);
      await loadChannels();
      selectChannel(saved);
    } catch (err: unknown) {
      setError(errorMessage(err));
    } finally {
      setSaving(false);
    }
  };

  const handleVerify = async () => {
    if (!selected) return;
    setVerifying(true);
    setError('');
    setInfo('');
    try {
      const updated = await channelApi.verify(selected.id);
      setInfo(t('channels.verifyOk', { name: updated.bot_name || '—', id: updated.bot_user_id || '—' }));
      await loadChannels();
      selectChannel(updated);
    } catch (err: unknown) {
      setError(t('channels.verifyFailed', { message: errorMessage(err) }));
    } finally {
      setVerifying(false);
    }
  };

  const handleDeleteChannel = async () => {
    if (!selected) return;
    if (!window.confirm(t('channels.confirmDeleteChannel'))) return;
    setError('');
    try {
      await channelApi.remove(selected.id);
      setInfo(t('channels.deleted'));
      setSelected(null);
      setBindings([]);
      setMessages([]);
      await loadChannels();
    } catch (err: unknown) {
      setError(errorMessage(err));
    }
  };

  const handleDeleteBinding = async (b: IMBinding) => {
    if (!selected) return;
    if (!window.confirm(t('channels.confirmDeleteBinding'))) return;
    try {
      await channelApi.removeBinding(selected.id, b.id);
      await loadDetail(selected, statusFilter);
    } catch (err: unknown) {
      setError(errorMessage(err));
    }
  };

  const handleTestBinding = async (b: IMBinding) => {
    if (!selected) return;
    setTestingId(b.id);
    setTestItems(null);
    setError('');
    try {
      const resp = await channelApi.testBinding(selected.id, b.id);
      setTestItems(resp.items ?? []);
    } catch (err: unknown) {
      setError(errorMessage(err));
    } finally {
      setTestingId('');
    }
  };

  const handleToggleBinding = async (b: IMBinding) => {
    if (!selected) return;
    try {
      await channelApi.updateBinding(selected.id, b.id, {
        project_id: b.project_id,
        chat_id: b.chat_id,
        chat_name: b.chat_name,
        trigger_mode: b.trigger_mode,
        keywords: b.keywords,
        allowed_authors: b.allowed_authors,
        launch_mode: b.launch_mode,
        skip_design: b.skip_design,
        design_model: b.design_model,
        design_claude_config_id: b.design_claude_config_id,
        design_agent_server_id: b.design_agent_server_id,
        coding_model: b.coding_model,
        coding_claude_config_id: b.coding_claude_config_id,
        coding_agent_server_id: b.coding_agent_server_id,
        effort: b.effort,
        coding_effort: b.coding_effort,
        auto_push: b.auto_push,
        require_confirm: b.require_confirm,
        max_concurrent_launches: b.max_concurrent_launches,
        poll_seconds: b.poll_seconds,
        active: !b.active,
      });
      await loadDetail(selected, statusFilter);
    } catch (err: unknown) {
      setError(errorMessage(err));
    }
  };

  if (loading) return <div className="ch-empty">{t('channels.loading')}</div>;

  const projectName = (id: string) => projects.find((p) => p.id === id)?.name ?? id;

  return (
    <div className="channels-page">
      <div className="ch-header">
        <div>
          <h3 className="ch-title">{t('channels.title')}</h3>
          <p className="ch-desc">{t('channels.desc')}</p>
        </div>
        <button type="button" className="btn btn-primary" onClick={startCreate}>
          {t('channels.newChannel')}
        </button>
      </div>

      <div className="ch-banner">{t('channels.securityBanner')}</div>
      {error && <div className="form-error">{error}</div>}
      {info && <div className="ch-info">{info}</div>}

      <div className="ch-layout">
        <div className="ch-list">
          {channels.length === 0 && !creating && (
            <div className="ch-empty">{t('channels.empty')}</div>
          )}
          {channels.map((ch) => (
            <button
              key={ch.id}
              type="button"
              className={`ch-card${selected?.id === ch.id ? ' selected' : ''}`}
              onClick={() => selectChannel(ch)}
            >
              <span className="ch-card-name">{ch.name}</span>
              <span className={`ch-badge ${statusBadge(ch.status)}`}>{ch.kind}</span>
            </button>
          ))}
        </div>

        <div className="ch-main">
          {(selected || creating) && (
            <div className="ch-panel">
              <div className="form-group">
                <label>{t('channels.kind')}</label>
                <select
                  className="form-input"
                  value={form.kind}
                  onChange={(e) => setForm({ ...form, kind: e.target.value as IMChannelUpsertReq['kind'] })}
                >
                  <option value="slack">{t('channels.kindSlack')}</option>
                  <option value="feishu">{t('channels.kindFeishu')}</option>
                </select>
              </div>
              <div className="form-group">
                <label>{t('channels.name')}</label>
                <input
                  className="form-input"
                  type="text"
                  value={form.name}
                  onChange={(e) => setForm({ ...form, name: e.target.value })}
                />
              </div>
              {form.kind === 'feishu' && (
                <div className="form-group">
                  <label>{t('channels.appId')}</label>
                  <input
                    className="form-input"
                    type="text"
                    value={form.app_id}
                    onChange={(e) => setForm({ ...form, app_id: e.target.value })}
                  />
                </div>
              )}
              <div className="form-group">
                <label>{t('channels.credential')}</label>
                <input
                  className="form-input"
                  type="password"
                  value={form.auth_value ?? ''}
                  onChange={(e) => setForm({ ...form, auth_value: e.target.value })}
                />
                <span className="form-hint">
                  {selected?.auth_value_set ? t('channels.credentialKeep') : t('channels.credentialMissing')}
                </span>
              </div>
              <div className="form-group">
                <label>{t('channels.baseUrl')}</label>
                <input
                  className="form-input"
                  type="text"
                  value={form.base_url}
                  onChange={(e) => setForm({ ...form, base_url: e.target.value })}
                />
              </div>
              <div className="form-group">
                <label className="ch-check">
                  <input
                    type="checkbox"
                    checked={form.active}
                    onChange={(e) => setForm({ ...form, active: e.target.checked })}
                  />
                  <span>{t('channels.active')}</span>
                </label>
              </div>
              <div className="ch-actions">
                <button
                  type="button"
                  className="btn btn-primary"
                  onClick={handleSave}
                  disabled={saving || form.name.trim() === ''}
                >
                  {saving ? t('channels.saving') : t('channels.save')}
                </button>
                {selected && (
                  <>
                    <button type="button" className="btn ch-btn" onClick={handleVerify} disabled={verifying}>
                      {verifying ? t('channels.verifying') : t('channels.verify')}
                    </button>
                    <button type="button" className="btn btn-danger" onClick={handleDeleteChannel}>
                      {t('channels.delete')}
                    </button>
                  </>
                )}
              </div>
            </div>
          )}

          {selected && (
            <>
              <div className="ch-panel">
                <div className="ch-panel-head">
                  <h4>{t('channels.bindings.title')}</h4>
                  <button
                    type="button"
                    className="btn btn-primary"
                    onClick={() => { setModalBinding(null); setModalOpen(true); }}
                  >
                    {t('channels.bindings.new')}
                  </button>
                </div>
                {bindings.length === 0 ? (
                  <div className="ch-empty">{t('channels.bindings.empty')}</div>
                ) : (
                  <table className="ch-table">
                    <thead>
                      <tr>
                        <th>{t('channels.bindings.chat')}</th>
                        <th>{t('channels.bindings.project')}</th>
                        <th>{t('channels.bindings.trigger')}</th>
                        <th>{t('channels.bindings.launch')}</th>
                        <th>{t('channels.bindings.state')}</th>
                        <th>{t('channels.bindings.actions')}</th>
                      </tr>
                    </thead>
                    <tbody>
                      {bindings.map((b) => (
                        <tr key={b.id}>
                          <td>{b.chat_name || b.chat_id}</td>
                          <td>{projectName(b.project_id)}</td>
                          <td>{b.trigger_mode}</td>
                          <td>{b.launch_mode}</td>
                          <td>
                            <span className={`ch-badge ${b.active ? 'ch-badge--ready' : 'ch-badge--muted'}`}>
                              {b.active ? t('channels.bindings.enabled') : t('channels.bindings.disabled')}
                            </span>
                            {b.last_error && (
                              <div className="ch-error" title={b.last_error}>{b.last_error}</div>
                            )}
                          </td>
                          <td className="ch-row-actions">
                            <button type="button" className="btn ch-btn" onClick={() => handleTestBinding(b)} disabled={testingId === b.id}>
                              {testingId === b.id ? t('channels.bindings.testing') : t('channels.bindings.test')}
                            </button>
                            <button type="button" className="btn ch-btn" onClick={() => { setModalBinding(b); setModalOpen(true); }}>
                              {t('channels.edit')}
                            </button>
                            <button type="button" className="btn ch-btn" onClick={() => handleToggleBinding(b)}>
                              {b.active ? t('channels.bindings.disabled') : t('channels.bindings.enabled')}
                            </button>
                            <button type="button" className="btn btn-danger" onClick={() => handleDeleteBinding(b)}>
                              {t('channels.delete')}
                            </button>
                          </td>
                        </tr>
                      ))}
                    </tbody>
                  </table>
                )}

                {testItems && (
                  <div className="ch-test">
                    <h5>{t('channels.bindings.testTitle')}</h5>
                    {testItems.length === 0 ? (
                      <div className="form-hint">{t('channels.bindings.testEmpty')}</div>
                    ) : (
                      <table className="ch-table">
                        <thead>
                          <tr>
                            <th>{t('channels.messages.text')}</th>
                            <th>{t('channels.bindings.testGate')}</th>
                            <th>{t('channels.bindings.testIntent')}</th>
                            <th>{t('channels.bindings.testSuggest')}</th>
                          </tr>
                        </thead>
                        <tbody>
                          {testItems.map((it) => (
                            <tr key={it.external_msg_id}>
                              <td className="ch-excerpt">{it.text}</td>
                              <td>{it.passed_gate ? '✓' : '✗'}</td>
                              <td>{it.intent}</td>
                              <td>{it.suggested_title}</td>
                            </tr>
                          ))}
                        </tbody>
                      </table>
                    )}
                  </div>
                )}
              </div>

              <div className="ch-panel">
                <div className="ch-panel-head">
                  <h4>{t('channels.messages.title')}</h4>
                  <select
                    className="form-input ch-filter"
                    value={statusFilter}
                    onChange={(e) => {
                      setStatusFilter(e.target.value);
                      void loadDetail(selected, e.target.value);
                    }}
                  >
                    <option value="">{t('channels.messages.filterAll')}</option>
                    {['pending', 'processing', 'awaiting_confirm', 'queued', 'done', 'failed', 'ignored', 'cancelled'].map((s) => (
                      <option key={s} value={s}>{s}</option>
                    ))}
                  </select>
                </div>
                {messages.length === 0 ? (
                  <div className="ch-empty">{t('channels.messages.empty')}</div>
                ) : (
                  <table className="ch-table">
                    <thead>
                      <tr>
                        <th>{t('channels.messages.time')}</th>
                        <th>{t('channels.messages.author')}</th>
                        <th>{t('channels.messages.text')}</th>
                        <th>{t('channels.messages.intent')}</th>
                        <th>{t('channels.messages.status')}</th>
                        <th>{t('channels.messages.requirement')}</th>
                      </tr>
                    </thead>
                    <tbody>
                      {messages.map((m) => (
                        <tr key={m.id}>
                          <td>{fmtDateTime(m.created_at)}</td>
                          <td>{m.author_name || m.author_id}</td>
                          <td className="ch-excerpt">{m.text}</td>
                          <td>{m.intent || '—'}</td>
                          <td>{m.status}</td>
                          <td>
                            {m.requirement_id
                              ? <Link to={`/requirements/${m.requirement_id}`}>{t('channels.messages.open')}</Link>
                              : '—'}
                          </td>
                        </tr>
                      ))}
                    </tbody>
                  </table>
                )}
              </div>
            </>
          )}
        </div>
      </div>

      {modalOpen && selected && (
        <ChannelBindingModal
          channelId={selected.id}
          binding={modalBinding}
          projects={projects}
          onClose={() => setModalOpen(false)}
          onSaved={() => {
            setModalOpen(false);
            void loadDetail(selected, statusFilter);
          }}
        />
      )}
    </div>
  );
}
