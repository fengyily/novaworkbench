// SchedulesPage (/schedules) — every scheduled_tasks row across projects.
//
// Status / type filters; the action column offers cancel / delete / view log
// (for succeeded/failed rows with a job_id — and for running rows too,
// because the backend flips the row to its terminal state as soon as the
// wizard writes job_logs, so the "running + has log" window is short).
//
// 15s auto-refresh, only while the tab is visible.
//
// Visual: each row has a 4px status rail on the left colour-coding its
// state, so a long list is scannable without reading the badges. Filters are
// horizontal pill rows matching the kind-chip vocabulary.

import { useCallback, useEffect, useMemo, useState } from 'react';
import { useBusyFlag } from '../utils/useBusyFlag';
import { Link } from 'react-router-dom';
import {
  schedulesApi,
  wizardApi,
  type ScheduledTask,
  type ScheduledTaskStatus,
  type ScheduledTaskType,
  type RunJob,
} from '../api/client';
import { useTranslation } from 'react-i18next';
import { fmtDateTime, fmtRelative, fmtRunAtRelative } from '../utils/intl';
import { errorMessage } from '../utils/errMsg';
import { IconClock, IconClose, IconAlert, IconHourglass, IconRocket } from '../components/icons';
import StatusChips from '../components/StatusChips';
import StatusBadge from '../components/StatusBadge';
import LiveIndicator from '../components/LiveIndicator';
import PageHeader from '../components/PageHeader';
import { statusTone } from '../utils/statusTone';
import './SchedulesPage.css';

// Filter options + row labels hold translation KEYS, resolved during render.
const STATUS_OPTIONS: { value: ScheduledTaskStatus; labelKey: string }[] = [
  { value: 'pending', labelKey: 'schedules.status.pending' },
  { value: 'running', labelKey: 'schedules.status.running' },
  { value: 'succeeded', labelKey: 'schedules.status.succeeded' },
  { value: 'failed', labelKey: 'schedules.status.failed' },
  { value: 'canceled', labelKey: 'schedules.status.canceled' },
];

const TYPE_OPTIONS: { value: ScheduledTaskType; labelKey: string }[] = [
  { value: 'design', labelKey: 'schedules.type.design' },
  { value: 'coding', labelKey: 'schedules.type.coding' },
  { value: 'design_and_coding', labelKey: 'schedules.type.designCoding' },
  { value: 'wiki', labelKey: 'schedules.type.wiki' },
];

const statusLabelKeys: Record<ScheduledTaskStatus, string> = {
  pending: 'schedules.status.pending',
  running: 'schedules.status.running',
  succeeded: 'schedules.status.succeeded',
  failed: 'schedules.status.failed',
  canceled: 'schedules.status.canceled',
};
const typeLabelKeys: Record<ScheduledTaskType, string> = {
  design: 'schedules.type.design',
  coding: 'schedules.type.coding',
  design_and_coding: 'schedules.type.designCoding',
  wiki: 'schedules.type.wiki',
};

// formatRecurChip renders a recurring row's cadence, e.g. "🔁 每天 09:00" or
// "🔁 每周一三五 09:00". recur_days is a CSV of 0-6 (0=Sunday), mapped to the
// localized short weekday names indexed by the SAME 0=Sunday convention.
function formatRecurChip(
  tr: (k: string, o?: Record<string, unknown>) => string,
  row: ScheduledTask,
): string {
  const time = row.recur_time || '';
  if (row.recurrence === 'daily') {
    return tr('schedules.recur.dailyChip', { time });
  }
  if (row.recurrence === 'weekly') {
    const days = (row.recur_days || '')
      .split(',')
      .map(s => s.trim())
      .filter(Boolean)
      .map(Number)
      .sort((a, b) => a - b)
      .map(d => tr(`schedules.recur.weekdayShort.${d}`))
      .join('');
    return tr('schedules.recur.weeklyChip', { days, time });
  }
  return '';
}

export default function SchedulesPage() {
  const { t } = useTranslation();
  const [rows, setRows] = useState<ScheduledTask[]>([]);
  const [loading, setLoading] = useState(false);
  const [statusFilter, setStatusFilter] = useState<'' | ScheduledTaskStatus>('');
  const [typeFilter, setTypeFilter] = useState<'' | ScheduledTaskType>('');
  // Frequency filter is client-side (the list endpoint has no recurrence
  // param): '' = all, 'once' = one-shot, 'recurring' = daily/weekly.
  const [freqFilter, setFreqFilter] = useState<'' | 'once' | 'recurring'>('');
  // Log-popup state. Holds the selected job id; null = closed. The popup
  // fetches the wizard job snapshot once on open.
  const [logJobId, setLogJobId] = useState<string | null>(null);
  const [logJob, setLogJob] = useState<RunJob | null>(null);
  const { busy: logLoading, withBusy: withLogBusy } = useBusyFlag();
  // Tick used to recompute relative time labels every 30s so the "next
  // fire" countdown stays accurate without a full list refresh.
  const [, setTick] = useState(0);

  const load = useCallback(async () => {
    setLoading(true);
    try {
      const params: { status?: string; task_type?: string } = {};
      if (statusFilter) params.status = statusFilter;
      if (typeFilter) params.task_type = typeFilter;
      const list = await schedulesApi.list(params);
      setRows(list ?? []);
    } catch {
      setRows([]);
    } finally {
      setLoading(false);
    }
  }, [statusFilter, typeFilter]);

  useEffect(() => {
    load();
  }, [load]);

  // 15s background refresh — only when the tab is visible so backgrounded
  // pages don't fire GETs that the user can't see.
  useEffect(() => {
    const id = window.setInterval(() => {
      if (document.visibilityState === 'visible') load();
    }, 15_000);
    return () => window.clearInterval(id);
  }, [load]);

  // Re-render every 30s so the relative "in X h" labels stay fresh
  // (we don't refetch, just bump a counter).
  useEffect(() => {
    const id = window.setInterval(() => setTick(t => t + 1), 30_000);
    return () => window.clearInterval(id);
  }, []);

  // Counts per status across the unfiltered list — used to badge the
  // status pills. Computing client-side means the user gets immediate
  // feedback on "how many of each" without round-tripping the filter
  // state through the server.
  const counts = useMemo(() => {
    const c: Record<string, number> = { all: rows.length };
    for (const s of STATUS_OPTIONS) c[s.value] = 0;
    for (const r of rows) c[r.status] = (c[r.status] ?? 0) + 1;
    return c;
  }, [rows]);

  // Apply the client-side frequency filter first (once vs recurring).
  const freqFiltered = useMemo(() => {
    if (!freqFilter) return rows;
    if (freqFilter === 'once') return rows.filter(r => (r.recurrence ?? 'once') === 'once');
    return rows.filter(r => (r.recurrence ?? 'once') !== 'once');
  }, [rows, freqFilter]);

  // Sort: live tasks (pending/running AND not paused) by run_at ASC (soonest
  // first), then everything else — terminal rows AND paused recurring rows —
  // by run_at DESC. Keeps the actionable items at the top and the rest below.
  const sorted = useMemo(() => {
    const isLive = (r: ScheduledTask) =>
      (r.status === 'pending' || r.status === 'running') && r.active !== false;
    const live = freqFiltered
      .filter(isLive)
      .sort((a, b) => new Date(a.run_at).getTime() - new Date(b.run_at).getTime());
    const rest = freqFiltered
      .filter(r => !isLive(r))
      .sort((a, b) => new Date(b.run_at).getTime() - new Date(a.run_at).getTime());
    return [...live, ...rest];
  }, [freqFiltered]);

  // "Next fire" countdown for the header chip — null when there's no
  // pending task in scope. Shows "overdue" (red) when the soonest
  // pending task is already past.
  const now = Date.now();
  const nextPending = rows
    .filter(r => r.status === 'pending')
    .map(r => new Date(r.run_at).getTime())
    .sort((a, b) => a - b)[0];
  const nextLabel = nextPending != null ? fmtRunAtRelative(new Date(nextPending).toISOString(), now) : null;
  const isOverdue = nextPending != null && nextPending < now;

  const handleCancel = async (id: string) => {
    if (!confirm(t('schedules.cancelConfirm'))) return;
    try {
      await schedulesApi.cancel(id);
    } catch (err) {
      // Mirror handleDelete's error surfacing — silent failure on cancel
      // looks identical to a stale row and confuses the user about whether
      // the button worked.
      alert(t('schedules.cancelFailed', { msg: errorMessage(err) }));
    }
    load();
  };
  // Pause / resume a recurring task via PATCH { active }. Resuming makes the
  // backend recompute the next run_at from the rule, so a refresh follows.
  const handleToggleActive = async (row: ScheduledTask) => {
    const next = !(row.active !== false);
    try {
      await schedulesApi.update(row.id, { active: next });
    } catch (err) {
      alert(t(next ? 'schedules.recur.resumeFailed' : 'schedules.recur.pauseFailed', { msg: errorMessage(err) }));
    }
    load();
  };
  const handleDelete = async (id: string) => {
    if (!confirm(t('schedules.deleteConfirm'))) return;
    try {
      await schedulesApi.remove(id);
    } catch (err) {
      // Surface the failure so the user knows the row is still on disk —
      // otherwise they click delete, see no visible change, and assume a bug.
      alert(t('schedules.deleteFailed', { msg: errorMessage(err) }));
    }
    load();
  };
  const handleOpenLog = (jobId: string) => {
    setLogJobId(jobId);
    setLogJob(null);
    return withLogBusy(async () => {
      try {
        const j = await wizardApi.getJob(jobId);
        setLogJob(j);
      } catch {
        setLogJob(null);
      }
    });
  };

  return (
    <div className="schedules-page">
      <PageHeader
        title={t('schedules.title')}
        meta={rows.length === 0
          ? t('schedules.metaNone')
          : t('schedules.metaCount', { n: rows.length })}
        actions={nextLabel != null ? (
          <span className={`schedules-next-fire${isOverdue ? ' overdue' : ''}`}>
            <IconHourglass size={12} />
            <span className="schedules-next-fire-label">{t('schedules.nextFire')}</span>
            <span className="schedules-next-fire-value">
              {isOverdue ? `${nextLabel} · ${t("schedules.overdue")}` : nextLabel}
            </span>
          </span>
        ) : undefined}
      />

      {/* Filter pills — segmented status row + a smaller type chip row.
          Both inline counts so the user sees "what would change" before
          clicking. Matches the .req-kind-chip vocabulary. */}
      <div className="schedules-filter-row">
        <div className="schedules-filter-group">
          <span className="schedules-filter-label">{t('schedules.filterStatus')}</span>
          <button
            type="button"
            className={`schedules-pill${statusFilter === '' ? ' active' : ''}`}
            onClick={() => setStatusFilter('')}
          >
            {t('schedules.all')}
            <span className="schedules-pill-count">{counts.all}</span>
          </button>
          {STATUS_OPTIONS.map(o => (
            <button
              key={o.value}
              type="button"
              className={`schedules-pill schedules-pill-${o.value}${statusFilter === o.value ? ' active' : ''}`}
              onClick={() => setStatusFilter(statusFilter === o.value ? '' : o.value)}
            >
              {t(o.labelKey)}
              <span className="schedules-pill-count">{counts[o.value] ?? 0}</span>
            </button>
          ))}
        </div>
        <div className="schedules-filter-group">
          <span className="schedules-filter-label">{t('schedules.filterType')}</span>
          <button
            type="button"
            className={`schedules-type-chip${typeFilter === '' ? ' active' : ''}`}
            onClick={() => setTypeFilter('')}
          >
            {t('schedules.all')}
          </button>
          {TYPE_OPTIONS.map(o => (
            <button
              key={o.value}
              type="button"
              className={`schedules-type-chip schedules-type-${o.value}${typeFilter === o.value ? ' active' : ''}`}
              onClick={() => setTypeFilter(typeFilter === o.value ? '' : o.value)}
            >
              {t(o.labelKey)}
            </button>
          ))}
        </div>
        <div className="schedules-filter-group">
          <span className="schedules-filter-label">{t('schedules.filterFreq')}</span>
          <button
            type="button"
            className={`schedules-type-chip${freqFilter === '' ? ' active' : ''}`}
            onClick={() => setFreqFilter('')}
          >
            {t('schedules.all')}
          </button>
          <button
            type="button"
            className={`schedules-type-chip${freqFilter === 'once' ? ' active' : ''}`}
            onClick={() => setFreqFilter(freqFilter === 'once' ? '' : 'once')}
          >
            {t('schedules.freq.once')}
          </button>
          <button
            type="button"
            className={`schedules-type-chip${freqFilter === 'recurring' ? ' active' : ''}`}
            onClick={() => setFreqFilter(freqFilter === 'recurring' ? '' : 'recurring')}
          >
            {t('schedules.freq.recurring')}
          </button>
        </div>
      </div>

      {/* List */}
      {loading && rows.length === 0 ? (
        <div className="schedules-loading">
          <IconHourglass size={14} /> {t('schedules.loading')}
        </div>
      ) : sorted.length === 0 ? (
        <div className="schedules-empty">
          <span className="schedules-empty-mark">
            <IconClock size={28} />
          </span>
          <div className="schedules-empty-title">{t('schedules.emptyTitle')}</div>
          <p className="schedules-empty-desc">
            {t('schedules.emptyDesc')}
          </p>
        </div>
      ) : (
        <div className="schedules-list">
          {sorted.map(t => (
            <ScheduleRow
              key={t.id}
              t={t}
              now={now}
              logLoading={logLoading}
              onCancel={() => handleCancel(t.id)}
              onDelete={() => handleDelete(t.id)}
              onOpenLog={() => handleOpenLog(t.job_id)}
              onToggleActive={() => handleToggleActive(t)}
            />
          ))}
        </div>
      )}

      {logJobId && (
        <ScheduleLogModal
          jobId={logJobId}
          job={logJob}
          loading={logLoading}
          onClose={() => {
            setLogJobId(null);
            setLogJob(null);
          }}
        />
      )}
    </div>
  );
}

function ScheduleRow({
  t,
  now,
  logLoading,
  onCancel,
  onDelete,
  onOpenLog,
  onToggleActive,
}: {
  t: ScheduledTask;
  now: number;
  logLoading: boolean;
  onCancel: () => void;
  onDelete: () => void;
  onOpenLog: (jobId: string) => void;
  onToggleActive: () => void;
}) {
  // The row prop is also called `t` (the ScheduledTask), so the translate
  // function is aliased `tr` here — `tk` is the loose variant for keys that
  // come out of the label-key maps.
  const { t: trStrict } = useTranslation();
  const tr = trStrict as unknown as (k: string, o?: Record<string, unknown>) => string;
  const runAtMs = new Date(t.run_at).getTime();
  const isPast = runAtMs < now;
  const recurring = (t.recurrence ?? 'once') !== 'once';
  const paused = recurring && t.active === false;
  const showOverdue = t.status === 'pending' && isPast && !paused;
  // One-shot rows deep-link via job_id (terminal); recurring rows sit at
  // pending between runs, so their log lives in last_job_id.
  const logJobId = recurring ? t.last_job_id : t.job_id;
  const canLog = recurring
    ? !!t.last_job_id
    : (t.status === 'succeeded' || t.status === 'failed' || t.status === 'running') && !!t.job_id;
  const rowClass = `schedules-row schedules-row-${t.status}${showOverdue ? ' schedules-row-overdue' : ''}${paused ? ' schedules-row-paused' : ''}`;
  const isDesign = t.task_type === 'design';
  const isMerged = t.task_type === 'design_and_coding';
  const badgeTitle = isDesign
    ? tr('schedules.typeDesignTitle')
    : isMerged
      ? tr('schedules.typeMergedTitle')
      : t.task_type === 'wiki'
        ? tr('schedules.typeWikiTitle')
        : tr('schedules.typeCodingTitle');
  return (
    <div className={rowClass}>
      <div className="schedules-row-main">
        <div className="schedules-row-top">
          <span
            className={`schedules-type-badge type-${t.task_type}`}
            title={badgeTitle}
          >
            {isDesign ? '📐' : isMerged ? <>📐<IconRocket size={11} /></> : <IconRocket size={11} />}
            {tr(typeLabelKeys[t.task_type])}
          </span>
          {recurring && (
            <span className="schedules-freq-chip" title={tr(`schedules.recur.${t.recurrence}`)}>
              {formatRecurChip(tr, t)}
            </span>
          )}
          {paused && (
            <span className="schedules-paused-chip">{tr('schedules.recur.paused')}</span>
          )}
          <span className="schedules-row-title">
            {t.requirement_title ? (
              <Link to={`/requirements/${t.requirement_id}`}>{t.requirement_title}</Link>
            ) : (
              <span className="schedules-row-title-missing">
                {t.requirement_id}
              </span>
            )}
            {/* requirement_status chip — populated by the backend's LEFT JOIN
                (see model/scheduled_task.go RequirementStatus + service/scheduled_task.go
                List/Get/Due). Hidden when the linked requirement was CASCADE-deleted
                (empty string) or when the requirement has no associated state.
                Closes the req_30080193f1c95255 feedback loop where users couldn't
                tell from /schedules alone that development had completed. */}
            {t.requirement_status && (
              <StatusChips req={{ status: t.requirement_status }} className="schedules-row-req-chip" />
            )}
          </span>
        </div>
        <div className="schedules-row-meta">
          <span
            className={`schedules-meta-item${showOverdue ? ' schedules-meta-overdue' : ''}`}
            title={fmtDateTime(t.run_at)}
          >
            <span className="schedules-meta-icon">
              <IconClock size={12} />
            </span>
            {fmtDateTime(t.run_at)}
            <span style={{ color: 'var(--color-text-muted)' }}>·</span>
            <span>{fmtRunAtRelative(t.run_at, now)}</span>
            {showOverdue && <span>· {tr('schedules.overdue')}</span>}
          </span>
          <span className="schedules-meta-item" title={tr('schedules.modelTitle')}>
            <span className="schedules-meta-model">{t.model || tr('schedules.defaultModel')}</span>
          </span>
          {recurring && (
            <span className="schedules-meta-item" title={tr('schedules.recur.lastResult')}>
              {tr('schedules.recur.lastResult')}:{' '}
              {t.last_status ? (
                <>
                  <StatusBadge
                    tone={statusTone('run', t.last_status)}
                    label={tr(statusLabelKeys[t.last_status as ScheduledTaskStatus] || t.last_status)}
                  />
                  {t.last_run_at && <> · {fmtRelative(t.last_run_at)}</>}
                </>
              ) : (
                <span>{tr('schedules.recur.neverRun')}</span>
              )}
              {' · '}{tr('schedules.recur.runCount', { n: t.run_count ?? 0 })}
            </span>
          )}
          <span className="schedules-meta-item" title={tr('schedules.createdTitle')}>
            {tr('schedules.createdPrefix')} {fmtRelative(t.created_at)}
          </span>
        </div>
        {t.error_message && (
          <div className="schedules-error-message">
            <IconAlert size={12} /> {t.error_message}
          </div>
        )}
      </div>
      <div className="schedules-row-side">
        <StatusBadge
          tone={statusTone('run', t.status)}
          live={t.status === 'running'}
          label={tr(statusLabelKeys[t.status])}
        />
        <div className="schedules-row-actions">
          {recurring ? (
            <button className="btn btn-sm" onClick={onToggleActive}>
              {paused ? tr('schedules.recur.resume') : tr('schedules.recur.pause')}
            </button>
          ) : (
            t.status === 'pending' && (
              <button className="btn btn-sm" onClick={onCancel}>{tr('schedules.cancel')}</button>
            )
          )}
          {canLog && (
            <button className="btn btn-sm" onClick={() => onOpenLog(logJobId)} disabled={logLoading}>{tr('schedules.viewLog')}</button>
          )}
          <button
            className="btn btn-sm schedules-btn-danger"
            onClick={onDelete}
            title={tr('schedules.deleteTitle')}
          >
            {tr('schedules.delete')}
          </button>
        </div>
      </div>
    </div>
  );
}

// ScheduleLogModal renders the wizard job's full LogLine array in a
// read-only popup so the user can see exactly what happened during a
// scheduled run. Mirrors the existing /wizard/jobs/{id} GET response
// shape; the wizard already persists job_logs on finish (added in this
// same feature), so even after the JobStore ring buffer evicts the job
// the snapshot stays.
function ScheduleLogModal({
  jobId,
  job,
  loading,
  onClose,
}: {
  jobId: string;
  job: RunJob | null;
  loading: boolean;
  onClose: () => void;
}) {
  const { t } = useTranslation();
  const tk = t as unknown as (k: string, o?: Record<string, unknown>) => string;
  const lines = job?.log ?? [];
  return (
    <div className="modal-overlay" onClick={onClose}>
      <div
        className="modal-box schedules-log-modal"
        onClick={e => e.stopPropagation()}
      >
        <div className="modal-header">
          <h3>{t('schedules.log.title')}</h3>
          <button
            className="btn btn-sm"
            onClick={onClose}
            aria-label={t('schedules.log.close')}
            title={t('schedules.log.close')}
          >
            <IconClose size={14} />
          </button>
        </div>
        <div className="modal-body">
          {loading ? (
            <div className="schedules-loading">
              <IconHourglass size={14} /> {t('schedules.loading')}
            </div>
          ) : !job ? (
            <div className="schedules-empty">
              <span className="schedules-empty-mark">
                <IconAlert size={26} />
              </span>
              <div className="schedules-empty-title">{t('schedules.log.loadFailedTitle')}</div>
              <p className="schedules-empty-desc">
                {t('schedules.log.loadFailedDesc')}
              </p>
            </div>
          ) : (
            <>
              <div className="schedules-log-meta">
                <span className="schedules-log-meta-item">
                  <span className="schedules-log-meta-label">Job</span>
                  <code className="schedules-log-meta-id">{jobId}</code>
                </span>
                <span className="schedules-log-meta-spacer" />
                <span className="schedules-log-meta-item">
                  {t('schedules.log.statusLabel')}: <strong>{tk(statusLabelKeys[(job.status || 'pending') as ScheduledTaskStatus] || job.status)}</strong>
                </span>
                {job.model && (
                  <span className="schedules-log-meta-item">
                    {t('schedules.log.modelLabel')}: <strong>{job.model}</strong>
                  </span>
                )}
                <StatusBadge
                  tone={statusTone('run', job.status === 'done' ? 'succeeded' : (job.status || 'pending'))}
                  live={job.status === 'running'}
                  label={tk(statusLabelKeys[(job.status || 'pending') as ScheduledTaskStatus] || job.status)}
                />
              </div>
              <div className="schedules-log-body">
                {lines.length === 0 ? (
                  <div className="schedules-log-empty">{t('schedules.log.empty')}</div>
                ) : (
                  lines.map((line, i) => (
                    <div key={i} className={`schedules-log-line schedules-log-${line.type}`}>
                      <span className="schedules-log-type">{line.type}</span>
                      <span className="schedules-log-content">{line.content}</span>
                    </div>
                  ))
                )}
              </div>
              {job.status === 'running' && (
                <div className="schedules-log-running-hint">
                  {job.started_at
                    ? <LiveIndicator since={job.started_at} />
                    : <span className="schedules-log-running-dot" />}
                  {t('schedules.log.runningHint')}
                </div>
              )}
            </>
          )}
        </div>
        <div className="modal-actions">
          <button className="btn" onClick={onClose}>{t('schedules.log.close')}</button>
        </div>
      </div>
    </div>
  );
}
