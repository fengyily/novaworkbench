import type { ReactNode } from 'react';
import { toneClass, type Tone } from '../utils/statusTone';

export interface StatusBadgeProps {
  tone: Tone;
  label: ReactNode;
  /** Render the pulsing dot — only for something that is running right now. */
  live?: boolean;
  /** Outline instead of a filled chip: for "needs attention, not running". */
  outline?: boolean;
  className?: string;
}

/**
 * The one status chip. Tone decides the colour; the label (and any icon the
 * caller passes) still states what the status is.
 */
export default function StatusBadge({ tone, label, live, outline, className }: StatusBadgeProps) {
  const classes = ['badge', toneClass(tone)];
  if (outline) classes.push('badge-outline');
  if (className) classes.push(className);
  return (
    <span className={classes.join(' ')}>
      {live && <span className="live-dot" aria-hidden="true" />}
      {label}
    </span>
  );
}
