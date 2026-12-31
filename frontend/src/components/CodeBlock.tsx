// CodeBlock — syntax-highlighted source, with or without line numbers.
//
// Used in two shapes:
//
//   lineNumbers={false} (default) — a fenced code block inside rendered
//   Markdown. A plain <pre>, so the host's .md-prose typography applies.
//
//   lineNumbers={true} — a file in the code browser: one row per source line,
//   a line-number gutter plus the code. Rows are <div>s in a CSS grid rather
//   than <tr>/<td>: containment (`content-visibility`) does not apply to
//   internal table elements, so a table cannot be made cheap for large files.
//
// Large files are handled in two ways, because a 1 MiB blob can be ~30k lines:
//
//   * highlighting is deferred — plain escaped text renders first, the
//     highlight.js pass runs in a later task so the file appears immediately;
//   * above VIRTUAL_MIN_LINES only the rows near the viewport are mounted, and
//     the rows above/below are replaced by padding of the same total height so
//     the scrollbar and the scroll position stay honest.
//
// The HTML comes from highlight.js, which escapes the source text itself; the
// only markup in it is the library's own <span class="hljs-*>.

import { useEffect, useLayoutEffect, useMemo, useRef, useState } from 'react';
import { escapeHtml, highlight, splitHighlightedLines } from '../utils/codeHighlight';

interface Props {
  code: string;
  lang: string;
  lineNumbers?: boolean;
}

/** Above this line count the file view mounts only the rows near the viewport. */
const VIRTUAL_MIN_LINES = 2000;

/** Rows kept mounted on each side of the visible band. */
const OVERSCAN_LINES = 200;

/** Above this size the highlight.js pass is deferred behind a plain render. */
const DEFER_HIGHLIGHT_BYTES = 64 * 1024;

export default function CodeBlock({ code, lang, lineNumbers = false }: Props) {
  if (!lineNumbers) return <PlainBlock code={code} lang={lang} />;
  return <NumberedBlock code={code} lang={lang} />;
}

function PlainBlock({ code, lang }: { code: string; lang: string }) {
  const html = useMemo(() => highlight(code, lang), [code, lang]);
  return (
    <pre className="code-syntax cb-pre">
      <code dangerouslySetInnerHTML={{ __html: html }} />
    </pre>
  );
}

function NumberedBlock({ code, lang }: { code: string; lang: string }) {
  const defer = code.length > DEFER_HIGHLIGHT_BYTES;

  // Small files highlight synchronously; there is no visible cost to pay for.
  const eager = useMemo(
    () => (defer ? null : splitHighlightedLines(highlight(code, lang))),
    [code, lang, defer],
  );
  // Large files show escaped plain text first, then swap in the highlighted
  // lines once highlight.js has run in a later task.
  const plain = useMemo(
    () => (defer ? code.split('\n').map((l) => escapeHtml(l) || ' ') : []),
    [code, defer],
  );
  const [lazy, setLazy] = useState<string[] | null>(null);

  useEffect(() => {
    if (!defer) {
      setLazy(null);
      return;
    }
    setLazy(null);
    let cancelled = false;
    const id = window.setTimeout(() => {
      if (!cancelled) setLazy(splitHighlightedLines(highlight(code, lang)));
    }, 0);
    return () => {
      cancelled = true;
      window.clearTimeout(id);
    };
  }, [code, lang, defer]);

  const lines = eager ?? lazy ?? plain;
  if (lines.length === 0) return null;

  const digits = String(lines.length).length;
  if (lines.length > VIRTUAL_MIN_LINES) return <WindowedRows lines={lines} digits={digits} />;
  return <Rows lines={lines} digits={digits} />;
}

function Rows({ lines, digits }: { lines: string[]; digits: number }) {
  return (
    <div
      className="cb-code-table code-syntax"
      style={{ '--cb-ln-digits': digits } as React.CSSProperties}
    >
      {lines.map((html, i) => (
        <Row key={i} index={i} html={html} />
      ))}
    </div>
  );
}

function Row({ index, html }: { index: number; html: string }) {
  return (
    <div className="cb-row">
      <span className="cb-ln">{index + 1}</span>
      <span className="cb-line" dangerouslySetInnerHTML={{ __html: html }} />
    </div>
  );
}

/** scrollParents lists the ancestors that scroll vertically, so we can listen
 *  to them (the page may scroll in a container rather than in the window). */
function scrollParents(el: HTMLElement): HTMLElement[] {
  const out: HTMLElement[] = [];
  let p = el.parentElement;
  while (p) {
    const oy = getComputedStyle(p).overflowY;
    if (oy === 'auto' || oy === 'scroll' || oy === 'overlay') out.push(p);
    p = p.parentElement;
  }
  return out;
}

function WindowedRows({ lines, digits }: { lines: string[]; digits: number }) {
  const hostRef = useRef<HTMLDivElement>(null);
  const rowHRef = useRef(0);
  const [rowH, setRowH] = useState(0);
  const [range, setRange] = useState({ start: 0, end: Math.min(lines.length, OVERSCAN_LINES * 3) });

  useLayoutEffect(() => {
    const el = hostRef.current;
    if (!el) return;

    const measure = () => {
      const row = el.querySelector<HTMLElement>('.cb-row');
      const h = row ? row.getBoundingClientRect().height : 0;
      if (h > 0 && h !== rowHRef.current) {
        rowHRef.current = h;
        setRowH(h);
      }
    };

    const update = () => {
      const h = rowHRef.current;
      if (!h) return;
      const rect = el.getBoundingClientRect();
      // The visible band is the viewport clipped by every scrolling ancestor.
      let top = 0;
      let bottom = window.innerHeight;
      for (const p of scrollParents(el)) {
        const r = p.getBoundingClientRect();
        top = Math.max(top, r.top);
        bottom = Math.min(bottom, r.bottom);
      }
      if (bottom <= top) return;
      const start = Math.max(0, Math.floor((top - rect.top) / h) - OVERSCAN_LINES);
      const end = Math.min(lines.length, Math.ceil((bottom - rect.top) / h) + OVERSCAN_LINES);
      setRange((prev) =>
        prev.start === start && prev.end === end ? prev : { start, end: Math.max(end, start + 1) },
      );
    };

    measure();
    update();

    const parents = scrollParents(el);
    window.addEventListener('scroll', update, { passive: true });
    window.addEventListener('resize', update);
    for (const p of parents) p.addEventListener('scroll', update, { passive: true });
    // A late font swap or a layout change above us changes the row height /
    // the visible band without firing a scroll event.
    const ro = new ResizeObserver(() => {
      measure();
      update();
    });
    ro.observe(el);
    return () => {
      window.removeEventListener('scroll', update);
      window.removeEventListener('resize', update);
      for (const p of parents) p.removeEventListener('scroll', update);
      ro.disconnect();
    };
  }, [lines.length]);

  const slice = lines.slice(range.start, range.end);

  return (
    <div
      ref={hostRef}
      className="cb-code-table code-syntax"
      style={
        {
          '--cb-ln-digits': digits,
          paddingTop: range.start * rowH,
          paddingBottom: Math.max(0, lines.length - range.end) * rowH,
        } as React.CSSProperties
      }
    >
      {slice.map((html, i) => (
        <Row key={range.start + i} index={range.start + i} html={html} />
      ))}
    </div>
  );
}
