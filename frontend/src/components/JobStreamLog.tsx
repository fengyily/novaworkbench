import type { ReactNode } from 'react';
import MarkdownRender from './MarkdownRender';
import { buildPhaseGroups, formatDuration, useTick } from '../utils/phaseGroups';
import type { LogLine } from '../utils/logLines';
import '../styles/job-stream.css';

// JobStreamLog — the shared renderer for a JobStore log stream.
//
// It was extracted from RequirementDetail.tsx (where it lived as the private
// CodingLines / PhaseBlock pair) so the Jobs board can render a live tile with
// exactly the same look as the requirement detail page's "方案设计 / 开发实现"
// panels instead of copying a parallel implementation + stylesheet.
//
// Purely presentational: no requests, no state beyond the 500ms tick that
// keeps a still-running phase's elapsed time live.

export interface JobStreamLogProps {
  lines: LogLine[];
  /** The job is still running — the trailing phase shows a live duration. */
  working?: boolean;
}

export default function JobStreamLog({ lines, working }: JobStreamLogProps) {
  // Re-render every 500ms while working so any trailing (still-active) phase
  // shows a live duration. The counter value is unused.
  useTick(!!working);
  const nodes: ReactNode[] = [];
  let key = 0;

  // Walk through the line stream. When we hit a `phase` line, accumulate
  // until the next `phase` (or end) and render the run as a single phase
  // block. message / result / error / done / conflict pass through.
  let i = 0;
  while (i < lines.length) {
    const line = lines[i];
    if (line.type === 'phase') {
      const phaseStart = i;
      const group: LogLine[] = [];
      while (i < lines.length && lines[i].type === 'phase') {
        group.push(lines[i]);
        i++;
      }
      while (i < lines.length && lines[i].type === 'tool_call') {
        group.push(lines[i]);
        i++;
      }
      nodes.push(
        <PhaseBlock key={key++} group={group} working={!!working} phaseStartIdx={phaseStart} lines={lines} />,
      );
      continue;
    }
    if (line.type === 'message') {
      // Consecutive "message" lines (Claude's assistant text, streamed
      // token-by-token as separate LogLines) are joined back into one
      // markdown string and rendered via ReactMarkdown so ```code blocks```
      // become real <pre> with a distinct background instead of plain text
      // that blends into the panel. Joining also avoids spurious mid-line
      // breaks: token deltas often split a single source line across two
      // LogLines, and rendering each in its own block div would wrap them
      // apart.
      const group: string[] = [];
      while (i < lines.length && lines[i].type === 'message') {
        group.push(lines[i].content);
        i++;
      }
      nodes.push(
        <div key={key++} className="coding-line coding-line-message coding-message-md">
          <MarkdownRender content={group.join('')} />
        </div>,
      );
      continue;
    }
    if (line.type === 'result') {
      // The "result" line is the dev-complete summary emitted as a single
      // LogLine (e.g. "All done. Here's the implementation summary." +
      // Markdown). Render it through ReactMarkdown too — otherwise the
      // summary's headings/code blocks/lists show as a garbled wall of
      // plain text.
      nodes.push(
        <div key={key++} className="coding-line coding-line-message coding-message-md">
          <MarkdownRender content={line.content} />
        </div>,
      );
      i++;
      continue;
    }
    nodes.push(
      <div key={key++} className={`coding-line coding-line-${line.type}`}>{line.content}</div>,
    );
    i++;
  }
  return <>{nodes}</>;
}

// One phase block: header (label + elapsed) + thinking line + tool_call rows.
// `group` is the consecutive run of phase + tool_call lines. `working` flips
// the trailing phase into live-tick mode.
function PhaseBlock({
  group,
  working,
  phaseStartIdx,
  lines,
}: {
  group: LogLine[];
  working: boolean;
  phaseStartIdx: number;
  lines: LogLine[];
}) {
  const phases = buildPhaseGroups(group);
  // The first phase in `group` is always the one the user is looking at;
  // mark it active iff `working` AND the next line in the original stream
  // (if any) isn't another phase boundary.
  const lastInOriginal = phaseStartIdx + group.length >= lines.length;
  const phase = phases[0];
  if (!phase) return null;
  const active = working && lastInOriginal && phase.isActive;
  const displayMs = active ? Date.now() - phase.startedAt : phase.durationMs;
  return (
    <div className={`coding-line-phase-group${active ? ' active' : ''}`}>
      <div className="coding-line-phase-header">
        <span className="coding-line-phase-label">{phase.label}</span>
        <span className="coding-line-phase-time">{formatDuration(displayMs)}</span>
      </div>
      {phase.thinking && (
        <div className="coding-line coding-line-phase">{phase.thinking.content}</div>
      )}
      {phase.toolCalls.map((tc, j) => (
        <div key={j} className="coding-line coding-line-tool_call">
          <span>{tc.content}</span>
          {tc.durationMs != null && tc.durationMs > 0 && (
            <span className="coding-line-entry-time">
              {' · '}{formatDuration(tc.durationMs)}
            </span>
          )}
        </div>
      ))}
    </div>
  );
}
