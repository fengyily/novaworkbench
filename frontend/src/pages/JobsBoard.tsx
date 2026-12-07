import { useCallback, useEffect, useMemo, useState } from 'react';
import { useTranslation } from 'react-i18next';
import { Link } from 'react-router-dom';
import JobBoardTile from '../components/JobBoardTile';
import { jobsApi, type JobBoardCard } from '../api/client';
import { createEventStream, type StreamStatus } from '../api/stream';
import { appendLogLine } from '../utils/logLines';
import type { LogLine } from '../utils/logLines';
import { chunkByRows, layoutEven, layoutRows } from '../utils/jobsLayout';
import { tLabel } from '../i18n/label';
import { jobTypeLabelKeys } from '../utils/jobsLabels';
import './JobsBoard.css';

// JobsBoard — every running job, tiled, fed by ONE SSE connection.
//
// The whole page holds a single stream (GET /api/jobs/stream) that carries the
// log lines of all jobs; tiles are pure renderers of that state. That is why
// maximizing a tile never interrupts the flow: it only changes which tiles are
// rendered, not the connection.

/** One job as the board knows it: card + its (possibly truncated) log. */
interface BoardJob {
  card: JobBoardCard;
  lines: LogLine[];
  truncated: boolean;
  dropped: boolean;
}

/** How many finished jobs the bottom strip keeps. */
const MAX_FINISHED = 10;

type LayoutMode = 'auto' | 'even';

export default function JobsBoard() {
  const { t } = useTranslation();
  const [jobs, setJobs] = useState<Record<string, BoardJob>>({});
  const [order, setOrder] = useState<string[]>([]);
  const [status, setStatus] = useState<StreamStatus>('connecting');
  const [typeFilter, setTypeFilter] = useState<string>('all');
  const [layoutMode, setLayoutMode] = useState<LayoutMode>('auto');
  const [pausedAll, setPausedAll] = useState(false);
  const [maximized, setMaximized] = useState<string | null>(null);
  const [focused, setFocused] = useState<string | null>(null);
  const [finishedOpen, setFinishedOpen] = useState(false);

  // ── the single multiplexed stream ────────────────────────────────────────
  useEffect(() => {
    const onMessage = (data: any) => {
      if (!data || typeof data.type !== 'string') return;
      switch (data.type) {
        case 'snapshot': {
          // A (re)connect replaces every tile wholesale — no de-duplication
          // needed and no duplicated lines after a reconnect.
          const next: Record<string, BoardJob> = {};
          const ids: string[] = [];
          for (const j of (data.jobs ?? []) as any[]) {
            const card = j as JobBoardCard;
            next[card.job_id] = {
              card,
              lines: (j.lines ?? []) as LogLine[],
              truncated: !!j.truncated,
              dropped: false,
            };
            ids.push(card.job_id);
          }
          setJobs(next);
          setOrder(ids);
          break;
        }
        case 'started': {
          const j = data.job as any;
          const card = j as JobBoardCard;
          setJobs((prev) => ({
            ...prev,
            [card.job_id]: {
              card,
              lines: (j.lines ?? []) as LogLine[],
              truncated: !!j.truncated,
              dropped: false,
            },
          }));
          setOrder((prev) => (prev.includes(card.job_id) ? prev : [card.job_id, ...prev]));
          break;
        }
        case 'line': {
          const jobId = data.job_id as string;
          const line = data.line as LogLine;
          setJobs((prev) => {
            const cur = prev[jobId];
            if (!cur) return prev;
            return {
              ...prev,
              [jobId]: { ...cur, lines: appendLogLine(cur.lines, line) },
            };
          });
          break;
        }
        case 'job_done': {
          const jobId = data.job_id as string;
          setJobs((prev) => {
            const cur = prev[jobId];
            if (!cur) return prev;
            return {
              ...prev,
              [jobId]: {
                ...cur,
                card: {
                  ...cur.card,
                  status: data.status ?? cur.card.status,
                  error_kind: data.error_kind ?? cur.card.error_kind,
                  finished_at: data.finished_at ?? cur.card.finished_at,
                  duration_ms: data.duration_ms ?? cur.card.duration_ms,
                },
              },
            };
          });
          break;
        }
        case 'dropped': {
          const jobId = data.job_id as string;
          setJobs((prev) => {
            const cur = prev[jobId];
            if (!cur) return prev;
            return { ...prev, [jobId]: { ...cur, dropped: true } };
          });
          break;
        }
        default:
          break;
      }
    };

    const stream = createEventStream(jobsApi.streamUrl(), onMessage, () => {
      setStatus('lost');
    }, { retry: true, onStatus: setStatus });
    return () => stream.close();
  }, []);

  // ── derived lists ────────────────────────────────────────────────────────
  const all = useMemo(
    () => order.map((id) => jobs[id]).filter((j): j is BoardJob => !!j),
    [order, jobs],
  );
  const running = useMemo(
    () => all.filter((j) => j.card.status === 'running'),
    [all],
  );
  const finished = useMemo(
    () => all.filter((j) => j.card.status !== 'running').slice(0, MAX_FINISHED),
    [all],
  );

  const types = useMemo(() => {
    const set = new Set<string>();
    for (const j of running) set.add(j.card.type || '');
    return [...set];
  }, [running]);

  const visible = useMemo(
    () => (typeFilter === 'all' ? running : running.filter((j) => (j.card.type || '') === typeFilter)),
    [running, typeFilter],
  );

  const rows = useMemo(
    () => (layoutMode === 'even' ? layoutEven(visible.length) : layoutRows(visible.length)),
    [layoutMode, visible.length],
  );
  const rowChunks = useMemo(() => chunkByRows(visible, rows), [visible, rows]);

  const toggleMaximize = useCallback((jobId: string) => {
    setMaximized((cur) => (cur === jobId ? null : jobId));
  }, []);

  // ── keyboard: Esc restores, 1..9 focuses a tile, f maximizes it ───────────
  useEffect(() => {
    const onKey = (e: KeyboardEvent) => {
      const target = e.target as HTMLElement | null;
      if (target && (target.tagName === 'INPUT' || target.tagName === 'TEXTAREA')) return;
      if (e.key === 'Escape') {
        setMaximized(null);
        return;
      }
      if (e.key >= '1' && e.key <= '9') {
        const idx = Number(e.key) - 1;
        const job = visible[idx];
        if (job) setFocused(job.card.job_id);
        return;
      }
      if (e.key === 'f' || e.key === 'F') {
        const id = focused ?? visible[0]?.card.job_id;
        if (id) toggleMaximize(id);
      }
    };
    window.addEventListener('keydown', onKey);
    return () => window.removeEventListener('keydown', onKey);
  }, [visible, focused, toggleMaximize]);

  const reconnecting = status === 'lost';

  return (
    <div className="jobs-board">
      <div className="jobs-board-toolbar">
        <h1 className="jobs-board-title">{t('jobs.title')}</h1>
        <span className="jobs-board-count">{t('jobs.toolbar.running', { count: visible.length })}</span>

        <div className="jobs-board-filters" role="group" aria-label={t('jobs.toolbar.filterType')}>
          <button
            type="button"
            className={`jobs-chip${typeFilter === 'all' ? ' is-active' : ''}`}
            onClick={() => setTypeFilter('all')}
          >
            {t('jobs.toolbar.filterAll')}
          </button>
          {types.map((type) => (
            <button
              key={type || 'other'}
              type="button"
              className={`jobs-chip${typeFilter === type ? ' is-active' : ''}`}
              onClick={() => setTypeFilter(type)}
            >
              {type ? tLabel(t, jobTypeLabelKeys, type) : t('jobs.type.other')}
            </button>
          ))}
        </div>

        <span className="jobs-board-spacer" />

        <div className="jobs-board-layouts">
          <button
            type="button"
            className={`jobs-chip${layoutMode === 'auto' ? ' is-active' : ''}`}
            onClick={() => setLayoutMode('auto')}
          >
            {t('jobs.toolbar.layoutAuto')}
          </button>
          <button
            type="button"
            className={`jobs-chip${layoutMode === 'even' ? ' is-active' : ''}`}
            onClick={() => setLayoutMode('even')}
          >
            {t('jobs.toolbar.layoutEven')}
          </button>
        </div>

        <button
          type="button"
          className={`jobs-chip${pausedAll ? ' is-active' : ''}`}
          onClick={() => setPausedAll((v) => !v)}
        >
          {pausedAll ? t('jobs.toolbar.resumeAll') : t('jobs.toolbar.pauseAll')}
        </button>

        {reconnecting && <span className="jobs-board-note is-warn">{t('jobs.tile.reconnecting')}</span>}
      </div>

      {visible.length === 0 ? (
        <div className="jobs-board-empty">
          <p className="jobs-board-empty-title">{t('jobs.empty.title')}</p>
          <p className="jobs-board-empty-desc">{t('jobs.empty.desc')}</p>
          <Link className="btn btn-primary" to="/requirements">{t('jobs.empty.cta')}</Link>
        </div>
      ) : (
        <div className="jobs-board-rows">
          {rowChunks.map((chunk, i) => (
            <div className="jobs-board-row" key={i}>
              {chunk.map((job) => (
                <div className="jobs-board-tile" key={job.card.job_id}>
                  <JobBoardTile
                    card={job.card}
                    lines={job.lines}
                    truncated={job.truncated}
                    dropped={job.dropped}
                    reconnecting={reconnecting}
                    maximized={maximized === job.card.job_id}
                    pausedAll={pausedAll}
                    focused={focused === job.card.job_id}
                    onToggleMaximize={() => toggleMaximize(job.card.job_id)}
                    onFocus={() => setFocused(job.card.job_id)}
                  />
                </div>
              ))}
            </div>
          ))}
        </div>
      )}

      {finished.length > 0 && (
        <div className="jobs-board-finished">
          <button
            type="button"
            className="jobs-board-finished-toggle"
            onClick={() => setFinishedOpen((v) => !v)}
          >
            {t('jobs.toolbar.finished', { count: finished.length })}
            <span>{finishedOpen ? t('jobs.finished.collapse') : t('jobs.finished.expand')}</span>
          </button>
          {finishedOpen && (
            <div className="jobs-board-finished-list">
              {finished.map((job) => (
                <div className="jobs-board-tile is-finished" key={job.card.job_id}>
                  <JobBoardTile
                    card={job.card}
                    lines={job.lines}
                    truncated={job.truncated}
                    dropped={job.dropped}
                    maximized={false}
                    pausedAll={pausedAll}
                    onToggleMaximize={() => { /* finished tiles do not maximize */ }}
                  />
                </div>
              ))}
            </div>
          )}
        </div>
      )}
    </div>
  );
}
