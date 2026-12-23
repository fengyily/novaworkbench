import { useState, useEffect } from 'react';
import { useTranslation } from 'react-i18next';
import { ApiError, llmApi } from '../api/client';
import type { LLMConfig, LLMTestResult } from '../api/client';
import { errorMessage } from '../utils/errMsg';
import { fmtDateTime, fmtTime } from '../utils/intl';
import TestResult, { type TestResultTone } from '../components/TestResult';

// Codes the backend raises BEFORE any request leaves it: nothing was
// probed, so the channel's health is unknown rather than bad. The readout
// is amber ("fix the request"), not red ("the channel failed").
const PREFLIGHT_CODES = new Set([
  'LLM_CONFIG_INCOMPLETE',
  'LLM_INVALID_BASE_URL',
  'LLM_API_KEY_REQUIRED',
]);

const probeTone = (code: string): TestResultTone => (PREFLIGHT_CODES.has(code) ? 'warning' : 'error');

export default function SettingsLLM() {
  const { t } = useTranslation();
  const [loading, setLoading] = useState(true);
  const [saving, setSaving] = useState(false);
  const [error, setError] = useState('');
  const [savedAt, setSavedAt] = useState('');

  const [keySet, setKeySet] = useState(false);
  const [keyPreview, setKeyPreview] = useState('');
  const [apiKey, setApiKey] = useState('');
  const [baseURL, setBaseURL] = useState('');
  const [model, setModel] = useState('');

  // Verification state. `verified` is the backend's verdict for the SAVED
  // config (the fingerprint of the stored config equals the one that passed
  // the last test); `dirty` is the local "the form no longer matches what was
  // saved" flag, so editing a field shows the stale badge before saving.
  const [verified, setVerified] = useState(false);
  const [lastTest, setLastTest] = useState<LLMTestResult | null>(null);
  const [dirty, setDirty] = useState(false);
  const [testing, setTesting] = useState(false);
  const [testResult, setTestResult] = useState<LLMTestResult | null>(null);
  const [testError, setTestError] = useState<{ code: string; message: string; suggestion?: string } | null>(null);

  const applyConfig = (cfg: LLMConfig) => {
    setKeySet(cfg.api_key_set);
    setKeyPreview(cfg.api_key_preview);
    setBaseURL(cfg.base_url || '');
    setModel(cfg.model || '');
    setVerified(cfg.verified);
    setLastTest(cfg.last_test ?? null);
  };

  useEffect(() => {
    llmApi.get()
      .then(applyConfig)
      .catch(err => setError(errorMessage(err)))
      .finally(() => setLoading(false));
  }, []);

  const handleSave = async () => {
    setSaving(true);
    setError('');
    try {
      // Only send the api key if the user typed a new one; leaving it blank
      // keeps the existing secret server-side.
      const cfg = await llmApi.update({
        base_url: baseURL.trim(),
        api_key: apiKey || undefined,
        model: model.trim(),
      });
      applyConfig(cfg);
      setApiKey('');
      setDirty(false);
      setSavedAt(fmtTime(new Date()));
    } catch (err: unknown) {
      setError(errorMessage(err));
    } finally {
      setSaving(false);
    }
  };

  const handleClearKey = async () => {
    if (!confirm(t('settings.llm.clearConfirm'))) return;
    setSaving(true);
    setError('');
    try {
      const cfg = await llmApi.update({
        base_url: baseURL.trim(),
        model: model.trim(),
        clear_api_key: true,
      });
      applyConfig(cfg);
      setApiKey('');
      setDirty(false);
      setSavedAt(fmtTime(new Date()));
    } catch (err: unknown) {
      setError(errorMessage(err));
    } finally {
      setSaving(false);
    }
  };

  // Re-reads ONLY the verification state, not the form: the test may have run
  // against values the user has not saved yet, and those must stay in the
  // inputs so "fill → test → save" works. `dirty` therefore stays as it was;
  // saving re-reads the backend's verdict for the saved config.
  //
  // Best-effort on purpose: the backend persists the outcome of BOTH a
  // successful and a failed probe, so the badge must be refreshed in both
  // cases — otherwise a failure banner would sit next to a stale "✓ verified"
  // badge. A failure of this extra GET must never turn a successful probe
  // into a failure banner (or swallow a real one), so it is swallowed and the
  // previous badge state is kept.
  const refreshVerification = async () => {
    try {
      const cfg = await llmApi.get();
      setVerified(cfg.verified);
      setLastTest(cfg.last_test ?? null);
    } catch {
      // Keep the previously known verification state.
    }
  };

  // Probes the channel with the CURRENT FORM VALUES (so "fill → test → save"
  // works). An empty api key is not sent, which tells the backend to use the
  // stored secret.
  const handleTest = async () => {
    setTesting(true);
    setTestResult(null);
    setTestError(null);
    try {
      const res = await llmApi.test({
        base_url: baseURL.trim() || undefined,
        model: model.trim() || undefined,
        api_key: apiKey || undefined,
      });
      setTestResult(res);
    } catch (err: unknown) {
      if (err instanceof ApiError) {
        setTestError({ code: err.code, message: err.detail, suggestion: err.suggestion });
      } else {
        setTestError({ code: 'UNKNOWN', message: errorMessage(err) });
      }
    } finally {
      // Refresh on both outcomes so the badge always matches the last
      // persisted test result.
      await refreshVerification();
      setTesting(false);
    }
  };

  if (loading) return <div className="settings-empty">{t('settings.llm.loading')}</div>;

  const latency = (ms: number) => t('settings.llm.latency', { ms });
  const badge = (() => {
    if (dirty) return { cls: 'status-analyzing', text: t('settings.llm.stale') };
    if (lastTest && !lastTest.ok) return { cls: 'status-failed', text: t('settings.llm.failed') };
    if (verified && lastTest) {
      return {
        cls: 'status-done',
        text: `✓ ${t('settings.llm.verified', {
          time: fmtDateTime(lastTest.at),
          model: lastTest.model || '—',
          latency: latency(lastTest.latency_ms),
        })}`,
      };
    }
    if (lastTest) return { cls: 'status-analyzing', text: t('settings.llm.stale') };
    return { cls: 'status-pending', text: t('settings.llm.unverified') };
  })();

  return (
    <div className="settings-section">
      <div className="section-header">
        <div>
          <h3 className="settings-section-title">
            {t('settings.llm.title')}{' '}
            <span className={`status-badge ${badge.cls}`}>{badge.text}</span>
          </h3>
          <p className="settings-section-desc">{t('settings.llm.desc')}</p>
        </div>
      </div>

      {error && <div className="form-error">{error}</div>}

      <div className="form-group">
        <label>{t('settings.llm.keyLabel')}</label>
        <input
          className="form-input"
          type="password"
          placeholder={keySet ? t('settings.llm.keyPlaceholderSet', { preview: keyPreview }) : t('settings.llm.keyPlaceholderNew')}
          value={apiKey}
          onChange={e => { setApiKey(e.target.value); setDirty(true); }}
          autoComplete="off"
        />
        <small className="form-hint">
          {keySet
            ? t('settings.llm.keyHintSet', { preview: keyPreview })
            : t('settings.llm.keyHintUnset')}
        </small>
      </div>

      <div className="form-group">
        <label>{t('settings.llm.baseUrlLabel')}</label>
        <input
          className="form-input"
          type="text"
          placeholder={t('settings.llm.baseUrlPlaceholder')}
          value={baseURL}
          onChange={e => { setBaseURL(e.target.value); setDirty(true); }}
          autoComplete="off"
        />
        <small className="form-hint">
          {t('settings.llm.baseUrlHint')}
        </small>
      </div>

      <div className="form-group">
        <label>{t('settings.llm.modelLabel')}</label>
        <input
          className="form-input"
          type="text"
          placeholder={t('settings.llm.modelPlaceholder')}
          value={model}
          onChange={e => { setModel(e.target.value); setDirty(true); }}
          autoComplete="off"
        />
        <small className="form-hint">
          {t('settings.llm.modelHint')}
        </small>
      </div>

      <div className="form-actions stack-mobile">
        <button className="btn btn-primary" onClick={handleSave} disabled={saving || testing}>
          {saving ? t('settings.llm.saving') : t('settings.llm.save')}
        </button>
        <button className="btn btn-secondary" onClick={handleTest} disabled={saving || testing}>
          {testing ? t('settings.llm.testing') : t('settings.llm.test')}
        </button>
        {savedAt && !saving && <span className="form-hint">{t('settings.llm.savedAt', { time: savedAt })}</span>}
        {keySet && (
          <button className="btn btn-secondary" onClick={handleClearKey} disabled={saving || testing}>
            {t('settings.llm.clearKey')}
          </button>
        )}
      </div>

      {testing && <TestResult tone="pending">{t('settings.llm.testing')}</TestResult>}
      {testResult && (
        <TestResult tone="ok">
          {t('settings.llm.testOk', {
            model: testResult.model || '—',
            latency: latency(testResult.latency_ms),
            reply: testResult.message,
          })}
        </TestResult>
      )}
      {testError && (
        <TestResult
          tone={probeTone(testError.code)}
          hint={testError.suggestion || undefined}
          detail={testError.message || undefined}
          detailLabel={t('common.actions.details')}
        >
          {t(probeTone(testError.code) === 'warning' ? 'settings.llm.testNotRun' : 'settings.llm.testFailed', { code: testError.code })}
        </TestResult>
      )}
      <small className="form-hint">{t('settings.llm.testScopeHint')}</small>
    </div>
  );
}
