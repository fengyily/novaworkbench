// CodeBlock — syntax-highlighted source, with or without line numbers.
//
// Used in two shapes:
//
//   lineNumbers={false} (default) — a fenced code block inside rendered
//   Markdown. A plain <pre>, so the host's .md-prose typography applies.
//
//   lineNumbers={true} — a file in the code browser. A table: line number cell
//   + code cell, which keeps the numbers aligned no matter how the code wraps
//   or scrolls.
//
// The HTML comes from highlight.js, which escapes the source text itself; the
// only markup in it is the library's own <span class="hljs-*">.

import { useMemo } from 'react';
import { highlight, splitHighlightedLines } from '../utils/codeHighlight';

interface Props {
  code: string;
  lang: string;
  lineNumbers?: boolean;
}

export default function CodeBlock({ code, lang, lineNumbers = false }: Props) {
  const html = useMemo(() => highlight(code, lang), [code, lang]);
  const lines = useMemo(
    () => (lineNumbers ? splitHighlightedLines(html) : []),
    [html, lineNumbers],
  );

  if (!lineNumbers) {
    return (
      <pre className="code-syntax cb-pre">
        <code dangerouslySetInnerHTML={{ __html: html }} />
      </pre>
    );
  }

  return (
    <table className="cb-code-table code-syntax">
      <tbody>
        {lines.map((line, i) => (
          <tr key={i} className="cb-row">
            <td className="cb-ln">{i + 1}</td>
            <td className="cb-line" dangerouslySetInnerHTML={{ __html: line }} />
          </tr>
        ))}
      </tbody>
    </table>
  );
}
