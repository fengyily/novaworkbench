import { useEffect, useState } from 'react';
import { useTranslation } from 'react-i18next';

function formatElapsed(ms: number): string {
  const total = Math.max(0, Math.floor(ms / 1000));
  const h = Math.floor(total / 3600);
  const m = Math.floor((total % 3600) / 60);
  const s = total % 60;
  const pad = (n: number) => String(n).padStart(2, '0');
  return h > 0 ? `${pad(h)}:${pad(m)}:${pad(s)}` : `${pad(m)}:${pad(s)}`;
}

export interface LiveIndicatorProps {
  /** When the run started (Date, ISO string or epoch ms). */
  since: Date | string | number;
  className?: string;
}

/**
 * "An agent is running right now": pulsing dot + mono elapsed timer.
 * The only warm accent in the product — pair it with `.is-live` on the
 * container to get the 2px top line.
 */
export default function LiveIndicator({ since, className }: LiveIndicatorProps) {
  const { t } = useTranslation();
  const start = typeof since === 'number' ? since : new Date(since).getTime();
  const [now, setNow] = useState(() => Date.now());

  useEffect(() => {
    const id = window.setInterval(() => setNow(Date.now()), 1000);
    return () => window.clearInterval(id);
  }, []);

  return (
    <span className={className ? `live-indicator ${className}` : 'live-indicator'}>
      <span className="live-dot" aria-hidden="true" />
      <span>{t('common.live.label')}</span>
      <span>{formatElapsed(now - start)}</span>
    </span>
  );
}
