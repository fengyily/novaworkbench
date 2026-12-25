// statusTone — the single contract between a domain status and a colour.
//
// Eleven parallel status palettes used to exist (requirement lifecycle,
// sub-tasks, job runs, review severity, calendar bars, dependencies, source
// badges…). They now all resolve to six tones:
//
//   neutral  queued / archived / not applicable
//   info     selected / in progress under human control
//   live     an agent is streaming RIGHT NOW (amber + pulse + top line)
//   warn     needs attention but nothing is running (static amber)
//   ok       finished / ready
//   bad      failed / destructive
//
// A tone carries COLOUR ONLY — the label and icon still state exactly what
// the status is, so collapsing palettes never loses information. `live` and
// `warn` share the amber hue on purpose: the difference is whether something
// is actually running, which the pulse + top line communicates.
//
// This module is framework-free (no React import) so it can be unit-tested
// and reused from non-component code.

export type Tone = 'neutral' | 'info' | 'live' | 'warn' | 'ok' | 'bad';

export const TONES: readonly Tone[] = ['neutral', 'info', 'live', 'warn', 'ok', 'bad'];

/** CSS class for a tone (defined in index.css). */
export function toneClass(tone: Tone): string {
  return `tone-${tone}`;
}

// ── Requirement lifecycle (requirements.status) ─────────────────────────
const REQUIREMENT: Record<string, Tone> = {
  draft: 'neutral',
  analyzing: 'live',
  designing: 'info',
  designed: 'info',
  developing: 'info',
  done: 'ok',
  archived: 'neutral',
};

// ── Cross-project requirement + phase statuses ───────────────────────────
const CROSS: Record<string, Tone> = {
  integrating: 'live',
  ready: 'info',
  verifying: 'live',
  pending_review: 'warn',
  passed: 'ok',
  failed: 'bad',
  skipped: 'neutral',
};

// ── Sub-tasks (sub_tasks.status) ────────────────────────────────────────
const SUBTASK: Record<string, Tone> = {
  pending: 'neutral',
  // "waiting to start / not dispatched yet" — needs attention, but nothing is running.
  undispatched: 'warn',
  queued: 'neutral',
  running: 'live',
  succeeded: 'ok',
  failed: 'bad',
  stopped: 'neutral',
  canceled: 'neutral',
};

// ── Job / run statuses (jobs board, scheduled tasks, agent servers) ──────
const RUN: Record<string, Tone> = {
  pending: 'neutral',
  queued: 'neutral',
  running: 'live',
  active: 'live',
  installing: 'live',
  succeeded: 'ok',
  success: 'ok',
  completed: 'ok',
  failed: 'bad',
  error: 'bad',
  canceled: 'neutral',
  cancelled: 'neutral',
  stopped: 'neutral',
  missing: 'warn',
};

// ── Code review severity / verdict ───────────────────────────────────────
const SEVERITY: Record<string, Tone> = {
  P0: 'bad',
  P1: 'bad',
  P2: 'warn',
  P3: 'neutral',
  critical: 'bad',
  high: 'bad',
  medium: 'warn',
  low: 'neutral',
  info: 'info',
  approve: 'ok',
  approved: 'ok',
  request_changes: 'bad',
  comment: 'info',
};

const TABLES: Record<string, Record<string, Tone>> = {
  requirement: REQUIREMENT,
  cross: CROSS,
  subtask: SUBTASK,
  run: RUN,
  severity: SEVERITY,
};

export type ToneDomain = keyof typeof TABLES;

/**
 * Resolve a domain status to a tone. Unknown values fall back to `neutral`
 * rather than throwing — a new backend status must never break a render.
 */
export function statusTone(domain: ToneDomain, status: string | null | undefined): Tone {
  if (!status) return 'neutral';
  const table = TABLES[domain];
  return table[status] ?? table[status.toLowerCase()] ?? 'neutral';
}

/** Shorthand for the requirement lifecycle. */
export function requirementTone(status: string | null | undefined): Tone {
  return statusTone('requirement', status);
}
