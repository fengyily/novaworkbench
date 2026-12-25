// Mermaid has to be told which palette to draw with, and the answer depends
// on the app theme: a "neutral" (light) diagram on the dark canvas is
// unreadable. This module owns that decision so both mermaid call sites
// (MarkdownRender's ```mermaid blocks and DiagramPreview) agree.
import mermaid from 'mermaid';
import { getTheme } from './theme';

let applied: string | null = null;

/** Initialize (or re-initialize) mermaid for the current theme. */
export function initMermaid(): void {
  const theme = getTheme() === 'light' ? 'neutral' : 'dark';
  if (applied === theme) return;
  mermaid.initialize({
    startOnLoad: false,
    theme,
    securityLevel: 'loose',
    fontFamily: 'inherit',
    suppressErrorRendering: true,
  });
  applied = theme;
}
