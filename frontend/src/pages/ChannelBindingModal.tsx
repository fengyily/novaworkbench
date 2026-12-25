import { useEffect, useState } from 'react';
import { useTranslation } from 'react-i18next';
import {
  channelApi, agentServersApi,
  type IMBinding, type IMBindingUpsertReq, type IMChat, type Project,
} from '../api/client';
import { ExecEnvSelect, type ExecEnvServer } from '../components/ExecEnvSelect';
import ModelSelect from '../components/ModelSelect';
import EffortBar, { type EffortTier } from '../components/EffortBar';
import { normalizeEffortTier } from '../utils/effort';
import { useEffortDefaults } from '../hooks/useEffortDefaults';
import { errorMessage } from '../utils/errMsg';

// ChannelBindingModal is the create / edit form for one chat → project
// binding. The 执行方式 / 开发流程 / 阶段配置 block mirrors
// ProjectIssueMonitor (which deliberately does NOT reuse LaunchPlanSection —
// that component owns internal state and cannot hydrate from a persisted
// row), so both surfaces configure the same dispatch pipeline with the same
// vocabulary.
interface Props {
  channelId: string;
  binding: IMBinding | null;
  projects: Project[];
  onClose: () => void;
  onSaved: (b: IMBinding) => void;
}

function emptyForm(): IMBindingUpsertReq {
  return {
    project_id: '',
    chat_id: '',
    chat_name: '',
    trigger_mode: 'mention',
    keywords: '',
    allowed_authors: '',
    launch_mode: 'create_only',
    skip_design: false,
    design_model: '',
    design_claude_config_id: '',
    design_agent_server_id: '',
    coding_model: '',
    coding_claude_config_id: '',
    coding_agent_server_id: '',
    effort: '',
    coding_effort: '',
    auto_push: false,
    require_confirm: true,
    max_concurrent_launches: 1,
    poll_seconds: 60,
    active: true,
  };
}

function toForm(b: IMBinding): IMBindingUpsertReq {
  return {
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
    active: b.active,
  };
}

export default function ChannelBindingModal({ channelId, binding, projects, onClose, onSaved }: Props) {
  const { t } = useTranslation();
  const [form, setForm] = useState<IMBindingUpsertReq>(binding ? toForm(binding) : emptyForm());
  const [chats, setChats] = useState<IMChat[]>([]);
  const [loadingChats, setLoadingChats] = useState(false);
  const [servers, setServers] = useState<ExecEnvServer[]>([]);
  const [saving, setSaving] = useState(false);
  const [error, setError] = useState('');
  const effortDefaults = useEffortDefaults();
  const designEffortValue = (normalizeEffortTier(form.effort)
    || effortDefaults.forStage('design')) as EffortTier;
  const codingEffortValue = (normalizeEffortTier(form.coding_effort)
    || effortDefaults.forStage('coding')) as EffortTier;

  const loadChats = async () => {
    setLoadingChats(true);
    setError('');
    try {
      const resp = await channelApi.chats(channelId);
      setChats(resp.items ?? []);
    } catch (err: unknown) {
      setError(errorMessage(err));
    } finally {
      setLoadingChats(false);
    }
  };

  useEffect(() => {
    void loadChats();
    agentServersApi.list()
      .then((list) => setServers(((list as unknown as { items?: ExecEnvServer[] }).items ?? []) as ExecEnvServer[]))
      .catch(() => setServers([]));
    // eslint-disable-next-line react-hooks/exhaustive-deps
  }, [channelId]);

  const dispatchEnabled = form.launch_mode !== 'create_only';

  const handleSave = async () => {
    setSaving(true);
    setError('');
    try {
      const saved = binding
        ? await channelApi.updateBinding(channelId, binding.id, form)
        : await channelApi.createBinding(channelId, form);
      onSaved(saved);
    } catch (err: unknown) {
      setError(errorMessage(err));
    } finally {
      setSaving(false);
    }
  };

  const selectedChat = chats.find((c) => c.id === form.chat_id);

  return (
    <div className="ch-modal-backdrop" onClick={onClose}>
      <div className="ch-modal" onClick={(e) => e.stopPropagation()}>
        <h3 className="ch-title">
          {binding ? t('channels.bindingForm.editTitle') : t('channels.bindingForm.createTitle')}
        </h3>
        {error && <div className="form-error">{error}</div>}

        <div className="form-group">
          <label>{t('channels.bindings.chat')}</label>
          <div className="ch-inline">
            <select
              className="form-input"
              value={form.chat_id}
              onChange={(e) => {
                const chat = chats.find((c) => c.id === e.target.value);
                setForm({ ...form, chat_id: e.target.value, chat_name: chat?.name ?? '' });
              }}
            >
              <option value="">—</option>
              {chats.map((c) => (
                <option key={c.id} value={c.id}>{c.name || c.id}</option>
              ))}
              {/* A chat that is no longer listed (bot removed) must stay visible. */}
              {form.chat_id && !selectedChat && (
                <option value={form.chat_id}>{form.chat_name || form.chat_id}</option>
              )}
            </select>
            <button type="button" className="btn ch-btn" onClick={loadChats} disabled={loadingChats}>
              {loadingChats ? t('channels.bindingForm.loadingChats') : t('channels.bindingForm.loadChats')}
            </button>
          </div>
          <span className="form-hint">
            {chats.length === 0 ? t('channels.bindingForm.noChats') : t('channels.bindingForm.chatHint')}
          </span>
        </div>

        <div className="form-group">
          <label>{t('channels.bindings.project')}</label>
          <select
            className="form-input"
            value={form.project_id}
            onChange={(e) => setForm({ ...form, project_id: e.target.value })}
          >
            <option value="">—</option>
            {projects.map((p) => (
              <option key={p.id} value={p.id}>{p.name}</option>
            ))}
          </select>
        </div>

        <div className="form-group">
          <label>{t('channels.bindings.trigger')}</label>
          <select
            className="form-input"
            value={form.trigger_mode}
            onChange={(e) => setForm({ ...form, trigger_mode: e.target.value as IMBindingUpsertReq['trigger_mode'] })}
          >
            <option value="mention">{t('channels.bindingForm.triggerMention')}</option>
            <option value="keyword">{t('channels.bindingForm.triggerKeyword')}</option>
            <option value="all">{t('channels.bindingForm.triggerAll')}</option>
          </select>
        </div>

        {form.trigger_mode === 'keyword' && (
          <div className="form-group">
            <label>{t('channels.bindingForm.keywords')}</label>
            <input
              className="form-input"
              type="text"
              value={form.keywords}
              onChange={(e) => setForm({ ...form, keywords: e.target.value })}
            />
          </div>
        )}

        <div className="form-group">
          <label>{t('channels.bindingForm.allowedAuthors')}</label>
          <input
            className="form-input"
            type="text"
            value={form.allowed_authors}
            onChange={(e) => setForm({ ...form, allowed_authors: e.target.value })}
          />
          <span className="form-hint">{t('channels.bindingForm.allowedAuthorsHint')}</span>
        </div>

        <div className="form-group">
          <label>{t('channels.bindings.launch')}</label>
          <select
            className="form-input"
            value={form.launch_mode}
            onChange={(e) => setForm({ ...form, launch_mode: e.target.value as IMBindingUpsertReq['launch_mode'] })}
          >
            <option value="create_only">{t('channels.bindingForm.launchCreateOnly')}</option>
            <option value="immediate">{t('channels.bindingForm.launchImmediate')}</option>
          </select>
        </div>

        {dispatchEnabled && (
          <>
            <div className="form-group">
              <label className="ch-check">
                <input
                  type="checkbox"
                  checked={form.skip_design}
                  onChange={(e) => setForm({ ...form, skip_design: e.target.checked })}
                />
                <span>{t('channels.bindingForm.skipDesign')}</span>
              </label>
            </div>

            {!form.skip_design && (
              <div className="ch-stage">
                <ModelSelect
                  stage="architect"
                  value={form.design_model}
                  onChange={(v) => setForm({ ...form, design_model: v })}
                  configId={form.design_claude_config_id}
                  onConfigChange={(v) => setForm({ ...form, design_claude_config_id: v })}
                  label={t('schedules.modal.designModelLabel')}
                />
                <ExecEnvSelect
                  servers={servers}
                  value={form.design_agent_server_id}
                  onChange={(v) => setForm({ ...form, design_agent_server_id: v })}
                  localOptionLabel={t('schedules.modal.designAgentServerDefaultMerged')}
                />
                <EffortBar
                  id="channel-design-effort"
                  size="sm"
                  label={t('components.effortBar.ariaLabel')}
                  value={designEffortValue}
                  onChange={(tier) => setForm({ ...form, effort: tier })}
                  disabled={!effortDefaults.enabled}
                />
              </div>
            )}

            <div className="ch-stage">
              <ModelSelect
                stage="developer"
                value={form.coding_model}
                onChange={(v) => setForm({ ...form, coding_model: v })}
                configId={form.coding_claude_config_id}
                onConfigChange={(v) => setForm({ ...form, coding_claude_config_id: v })}
                label={t('schedules.modal.codingModelLabel')}
              />
              <ExecEnvSelect
                servers={servers}
                value={form.coding_agent_server_id}
                onChange={(v) => setForm({ ...form, coding_agent_server_id: v })}
                localOptionLabel={t('schedules.modal.codingAgentServerDefault')}
              />
              <EffortBar
                id="channel-coding-effort"
                size="sm"
                label={t('components.effortBar.ariaLabel')}
                value={codingEffortValue}
                onChange={(tier) => setForm({ ...form, coding_effort: tier })}
                disabled={!effortDefaults.enabled}
              />
            </div>

            <div className="form-group">
              <label className="ch-check">
                <input
                  type="checkbox"
                  checked={form.auto_push}
                  onChange={(e) => setForm({ ...form, auto_push: e.target.checked })}
                />
                <span>{t('channels.bindingForm.autoPush')}</span>
              </label>
            </div>
          </>
        )}

        <div className="form-group">
          <label className="ch-check">
            <input
              type="checkbox"
              checked={form.require_confirm}
              onChange={(e) => setForm({ ...form, require_confirm: e.target.checked })}
            />
            <span>{t('channels.bindingForm.requireConfirm')}</span>
          </label>
          <span className="form-hint">{t('channels.bindingForm.requireConfirmHint')}</span>
        </div>

        <div className="form-group">
          <label>{t('channels.bindingForm.maxConcurrent')}</label>
          <input
            className="form-input"
            type="number"
            min={1}
            max={20}
            value={form.max_concurrent_launches}
            onChange={(e) => setForm({ ...form, max_concurrent_launches: Math.max(1, Number(e.target.value) || 1) })}
          />
        </div>

        <div className="form-group">
          <label>{t('channels.bindingForm.pollSeconds')}</label>
          <input
            className="form-input"
            type="number"
            min={30}
            max={3600}
            value={form.poll_seconds}
            onChange={(e) => setForm({ ...form, poll_seconds: Math.max(30, Number(e.target.value) || 30) })}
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

        <div className="ch-modal-actions">
          <button type="button" className="btn ch-btn" onClick={onClose}>{t('channels.cancel')}</button>
          <button
            type="button"
            className="btn btn-primary"
            onClick={handleSave}
            disabled={saving || !form.chat_id || !form.project_id}
          >
            {saving ? t('channels.saving') : t('channels.save')}
          </button>
        </div>
      </div>
    </div>
  );
}
