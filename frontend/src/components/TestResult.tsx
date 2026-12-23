import type { ReactNode } from 'react';

/**
 * TestResult renders the outcome of a connectivity test ("did the channel
 * answer?") as one status-coloured signal line. The tone drives every
 * colour — dot, left rail, tinted band and the sentence itself — through
 * the shared `.test-result` rules in index.css, so the same sentence reads
 * green / red / amber / indigo depending on the outcome instead of being
 * grey hint text indistinguishable from the help around it.
 *
 *   ok       the probe ran and the channel answered
 *   error    the probe ran and the channel (or the network) failed
 *   warning  the probe never ran — the request was rejected up front
 *   pending  a probe is in flight
 *
 * `inline` is the compact variant for table rows and action rows (a pill
 * for a short success, a wrapping banner for a failure). The default block
 * variant is for a form's result area.
 */
export type TestResultTone = 'ok' | 'error' | 'warning' | 'pending';

export interface TestResultProps {
  tone: TestResultTone;
  /** The one-line outcome sentence. */
  children: ReactNode;
  /** Secondary line under the headline (what to do next, what was covered). */
  hint?: ReactNode;
  /** Raw output — upstream error body, version banner, stack-ish detail. */
  detail?: ReactNode;
  /** When set, `detail` is collapsed behind a <details> with this label. */
  detailLabel?: string;
  /** Compact variant for rows; omit for the block variant. */
  inline?: boolean;
  /** Defaults to `alert` for errors (assertive) and `status` otherwise. */
  role?: 'status' | 'alert';
  className?: string;
}

export default function TestResult({
  tone,
  children,
  hint,
  detail,
  detailLabel,
  inline,
  role,
  className,
}: TestResultProps) {
  const cls = [
    'test-result',
    `test-result--${tone}`,
    inline ? 'test-result--inline' : '',
    className,
  ].filter(Boolean).join(' ');

  return (
    <div className={cls} role={role ?? (tone === 'error' ? 'alert' : 'status')}>
      <span className="test-result-dot" aria-hidden="true" />
      <div className="test-result-body">
        <div className="test-result-text">{children}</div>
        {hint && <div className="test-result-hint">{hint}</div>}
        {detail != null && (
          detailLabel ? (
            <details className="test-result-detail">
              <summary>{detailLabel}</summary>
              <pre>{detail}</pre>
            </details>
          ) : (
            <pre className="test-result-detail">{detail}</pre>
          )
        )}
      </div>
    </div>
  );
}
