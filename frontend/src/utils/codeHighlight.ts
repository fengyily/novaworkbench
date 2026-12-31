// codeHighlight — highlight.js wrappers used by the code browser.
//
// Two responsibilities:
//
//  1. highlight(): turn source text into highlight.js HTML. The output is
//     already HTML-escaped by the library, so it is safe to hand to
//     dangerouslySetInnerHTML — the only markup it contains is the
//     <span class="hljs-*"> the library itself emitted.
//
//  2. splitHighlightedLines(): cut that HTML into per-line chunks for the
//     line-numbered table. A naive split('\n') is wrong: highlight.js spans
//     routinely cross line boundaries (block comments, template strings), and
//     cutting inside one produces unclosed tags on every line.
//
// We deliberately do NOT use highlightAuto(): on a large file it is slow and it
// guesses wrong often enough to be distracting. An unknown language renders as
// escaped plain text.

import hljs from 'highlight.js/lib/common';
import dockerfile from 'highlight.js/lib/languages/dockerfile';

// lib/common registers ~37 common languages; Dockerfile is not among them and
// is common enough in these repositories to be worth one small extra module.
hljs.registerLanguage('dockerfile', dockerfile);

/** escapeHtml escapes the five characters that matter inside HTML text. */
export function escapeHtml(s: string): string {
  return s
    .replace(/&/g, '&amp;')
    .replace(/</g, '&lt;')
    .replace(/>/g, '&gt;')
    .replace(/"/g, '&quot;')
    .replace(/'/g, '&#39;');
}

/**
 * highlight returns HTML for the given source. Unknown languages fall back to
 * escaped plain text.
 */
export function highlight(code: string, lang: string): string {
  if (lang && hljs.getLanguage(lang)) {
    return hljs.highlight(code, { language: lang, ignoreIllegals: true }).value;
  }
  return escapeHtml(code);
}

/**
 * splitHighlightedLines splits highlighted HTML into one string per source
 * line, keeping every line's tag nesting balanced.
 *
 * It walks the HTML once, tracking the stack of currently open <span> tags.
 * At a newline it closes the whole stack at the end of the outgoing line and
 * reopens it at the start of the incoming one, so each chunk is valid HTML on
 * its own. An empty line yields ' ' so the row keeps its height.
 */
export function splitHighlightedLines(html: string): string[] {
  const lines: string[] = [];
  const stack: string[] = [];
  let cur = '';
  let i = 0;

  while (i < html.length) {
    const ch = html[i];

    if (ch === '\n') {
      lines.push(cur + '</span>'.repeat(stack.length));
      cur = stack.join('');
      i += 1;
      continue;
    }

    if (ch === '<') {
      const end = html.indexOf('>', i);
      if (end === -1) {
        // Unterminated tag: nothing sane to do but pass the remainder through.
        cur += html.slice(i);
        break;
      }
      const tag = html.slice(i, end + 1);
      if (tag.startsWith('<span')) {
        stack.push(tag);
      } else if (tag.startsWith('</span')) {
        stack.pop();
      }
      cur += tag;
      i = end + 1;
      continue;
    }

    // Plain text run up to the next tag or newline.
    let j = i;
    while (j < html.length && html[j] !== '<' && html[j] !== '\n') j += 1;
    cur += html.slice(i, j);
    i = j;
  }

  lines.push(cur + '</span>'.repeat(stack.length));
  return lines.map((line) => (line === '' ? ' ' : line));
}
