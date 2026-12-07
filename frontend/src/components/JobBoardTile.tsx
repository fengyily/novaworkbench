import { useCallback, useEffect, useRef, useState } from 'react';
import { useTranslation } from 'react-i18next';
import { Link } from 'react-router-dom';
import JobStreamLog from './JobStreamLog';
import { tLabel } from '../i18n/label';
import { jobOwnerLabelKeys, jobTypeLabelKeys } from '../utils/jobsLabels';
import { formatDuration, useTick } from '../utils/phaseGroups';
import type { LogLine } from '../utils/logLines';
import type { JobBoardCard } from '../api/client';
import { DefaultModelLabel } from '../api/client';

// JobBoardTile — one job's card on the Jobs board.
//
// Purely presentational: it receives a card + its log lines and emits
// callbacks. It performs NO requests — the single multiplexed SSE connection
// is owned by pages/JobsBoard.tsx, which is what lets maximizing a tile be a
// pure render change (the stream is never remounted or torn down).

export interface JobBoardTileProps {
  card: JobBoardCard;
  lines: LogLine[];
  truncated?: boolean;
  dropped?: boolean;
  /** The board's SSE link is down — the tile keeps its last known log. */
  reconnecting?: boolean;
  maximized: boolean;
  /** Board-level "pause every tile's auto-scroll". */
  pausedAll: boolean;
  focused?: boolean;
  onToggleMaximize: () => void;
  onFocus?: () => void;
}

export default function JobBoardTile({
  card,
  lines,
  truncated,
  dropped,
  reconnecting,
  maximized,
  pausedAll,
  focused,
  onToggleMaximize,
  onFocus,
}: JobBoardTileProps) {
  const { t } = useTranslation();
  const running = card.status === 'running';
  // Re-render once a second while running so the elapsed timer ticks.
  useTick(running, 1000);

  const scrollerRef = useRef<HTMLDivElement | null>(null);
  const [autoScroll, setAutoScroll] = useState(true);
  const [atBottom, setAtBottom] = useState(true);
  const [copied, setCopied] = useState(false);

  const follow = autoScroll && !pausedAll;

  // Follow the tail while following is on. Runs on every line batch.
  useEffect(() => {
    if (!follow) return;
    const el = scrollerRef.current;
    if (!el) return;
    el.scrollTop = el.scrollHeight;
  }, [lines.length, follow, maximized]);

  const onScroll = useCallback(() => {
    const el = scrollerRef.current;
    if (!el) return;
    setAtBottom(el.scrollHeight - el.scrollTop - el.clientHeight < 24);
  }, []);

  const jumpToBottom = useCallback(() => {
    const el = scrollerRef.current;
    if (!el) return;
    el.scrollTop = el.scrollHeight;
    setAtBottom(true);
  }, []);

  const copyLog = useCallback(() => {
    const text = lines.map((l) => l.content).join('\n');
    void navigator.clipboard?.writeText(text).then(
      () => {
        setCopied(true);
        setTimeout(() => setCopied(false), 1500);
      },
      () => { /* clipboard unavailable — nothing useful to do */ },
    );
  }, [lines]);

  // Deliberately NOT memoized: useTick re-renders every second while the job
  // runs, and the elapsed time must follow that re-render.
  const elapsed = card.started_at
    ? Math.max(0, (card.finished_at || Date.now()) - card.started_at)
    : 0;

  const typeLabel = card.type
    ? tLabel(t, jobTypeLabelKeys, card.type)
    : t('jobs.type.other');
  const ownerLabel = tLabel(t, jobOwnerLabelKeys, card.owner_kind);

  return (
    <section
      className={`jobs-tile${maximized ? ' is-fullscreen' : ''}${focused ? ' is-focused' : ''}`}
      onClick={onFocus}
    >
      {/* The header is the maximize affordance — the body must stay
          scrollable, so clicking the log itself does NOT maximize. Once
          fullscreen the header is inert: leaving is an explicit action
          (the button, Esc, or the grid placeholder) so a stray click while
          reading the log cannot drop the tile out of fullscreen. */}
      <header
        className="jobs-tile-head"
        onClick={maximized ? undefined : onToggleMaximize}
        title={maximized ? t('jobs.tile.exitFullscreen') : t('jobs.tile.maximize')}
      >
        {/* Running reuses the shared amber breathing dot (.ai-pulse-dot.is-work);
            terminal states get a plain colored dot from JobsBoard.css. */}
        <span className={`ai-pulse-dot jobs-tile-dot${running ? ' is-work' : ` is-${card.status}`}`} />
        <span className="jobs-tile-type">{typeLabel}</span>
        <span className="jobs-tile-title" title={card.title}>{card.title}</span>
        {ownerLabel && card.owner_href && (
          <Link
            className="jobs-tile-owner"
            to={card.owner_href}
            onClick={(e) => e.stopPropagation()}
            title={t('jobs.tile.openSource')}
          >
            {ownerLabel}
          </Link>
        )}
        <span className="jobs-tile-spacer" />
        <span className="jobs-tile-time">{formatDuration(elapsed)}</span>
        {/* Model + reasoning-effort are ALWAYS rendered: a tile that omits
            them reads as "this job has no model", which is never true — an
            unpinned run still uses the CLI's default. The fallbacks keep the
            chips present instead of leaving a blank gap. */}
        <span className="jobs-tile-model" title={t('jobs.tile.model')}>
          {card.model || DefaultModelLabel}
        </span>
        <span
          className={`jobs-tile-effort${card.effort ? '' : ' is-unset'}`}
          title={t('jobs.tile.effort')}
        >
          {card.effort || t('jobs.tile.effortUnset')}
        </span>
        <button
          type="button"
          className="jobs-tile-btn"
          onClick={(e) => { e.stopPropagation(); onToggleMaximize(); }}
          title={maximized ? t('jobs.tile.exitFullscreen') : t('jobs.tile.maximize')}
        >
          {maximized ? t('jobs.tile.exitFullscreen') : t('jobs.tile.maximize')}
        </button>
        <button
          type="button"
          className="jobs-tile-btn"
          onClick={(e) => { e.stopPropagation(); copyLog(); }}
          title={t('jobs.tile.copyLog')}
        >
          {copied ? t('jobs.tile.copied') : t('jobs.tile.copyLog')}
        </button>
      </header>

      <div className="jobs-tile-bar">
        <label className="jobs-tile-toggle">
          <input
            type="checkbox"
            checked={autoScroll && !pausedAll}
            onChange={(e) => setAutoScroll(e.target.checked)}
          />
          <span>{t('jobs.tile.autoScroll')}</span>
        </label>
        {!atBottom && (
          <button type="button" className="jobs-tile-btn" onClick={jumpToBottom}>
            {t('jobs.tile.jumpToBottom')}
          </button>
        )}
        {truncated && <span className="jobs-tile-note">{t('jobs.tile.truncated')}</span>}
        {dropped && <span className="jobs-tile-note">{t('jobs.tile.dropped')}</span>}
        {reconnecting && <span className="jobs-tile-note is-warn">{t('jobs.tile.reconnecting')}</span>}
      </div>

      <div className="jobs-tile-log" ref={scrollerRef} onScroll={onScroll}>
        {lines.length === 0 ? (
          <div className="jobs-tile-empty">{t('jobs.tile.noOutput')}</div>
        ) : (
          <JobStreamLog lines={lines} working={running} />
        )}
      </div>
    </section>
  );
}
