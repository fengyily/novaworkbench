#!/usr/bin/env node
// tokenize-css.mjs — replace hardcoded colour literals with semantic tokens.
//
// Property-aware on purpose: the same literal means different things in
// `background` (a surface), `color` (text) and `border` (a line), so a
// single flat colour→token table would produce unreadable combinations.
//
// Usage:
//   node scripts/ui-redesign/tokenize-css.mjs            # rewrite + report
//   node scripts/ui-redesign/tokenize-css.mjs --dry      # report only
//
// Output: artifacts/ui-redesign/tokenize-report.md
import { readFileSync, writeFileSync, mkdirSync } from 'node:fs';
import { readdirSync, statSync } from 'node:fs';
import { join, relative, dirname } from 'node:path';
import { fileURLToPath } from 'node:url';

const ROOT = join(dirname(fileURLToPath(import.meta.url)), '..', '..');
const SRC = join(ROOT, 'frontend', 'src');
const DRY = process.argv.includes('--dry');

// ── token tables ────────────────────────────────────────────────────────
// bg / fg / bd are keyed by lowercased hex.
const BG = {
  '#fff': '--surface', '#ffffff': '--surface',
  '#f8fafc': '--canvas', '#f7f8fb': '--canvas', '#fafbff': '--canvas', '#fdfcf8': '--canvas',
  '#f1f5f9': '--hover', '#f3f4f6': '--hover', '#e5e7eb': '--hover',
  '#e2e8f0': '--line', '#cbd5e1': '--line-strong',
  '#1e293b': '--well', '#0f172a': '--well', '#1f2937': '--well', '#111827': '--well',
  '#4f46e5': '--brand', '#4338ca': '--brand-hover',
  '#eef2ff': '--brand-soft', '#e0e7ff': '--brand-soft', '#dbeafe': '--brand-soft',
  '#10b981': '--tone-ok', '#059669': '--tone-ok', '#047857': '--tone-ok-deep',
  '#d1fae5': '--tone-ok-soft', '#dcfce7': '--tone-ok-soft', '#ecfdf5': '--tone-ok-soft',
  '#f0fdf4': '--tone-ok-soft', '#a7f3d0': '--tone-ok-soft', '#6ee7b7': '--tone-ok-soft',
  '#f59e0b': '--tone-live', '#fbbf24': '--tone-live', '#fcd34d': '--tone-live',
  '#d97706': '--tone-live', '#fb923c': '--tone-live',
  '#fef3c7': '--tone-live-soft', '#fffbeb': '--tone-live-soft', '#fde68a': '--tone-live-soft',
  '#fff7ed': '--tone-live-soft', '#b45309': '--tone-live-deep', '#92400e': '--tone-live-deep',
  '#ef4444': '--tone-bad', '#dc2626': '--tone-bad', '#f87171': '--tone-bad',
  '#fee2e2': '--tone-bad-soft', '#fef2f2': '--tone-bad-soft', '#fecaca': '--tone-bad-soft',
  '#b91c1c': '--tone-bad-deep', '#991b1b': '--tone-bad-deep',
  '#0e7490': '--aux-teal', '#06b6d4': '--aux-teal', '#2dd4bf': '--aux-teal',
  '#0891b2': '--aux-teal',
  '#cffafe': '--aux-teal-soft', '#ecfeff': '--aux-teal-soft', '#5eead4': '--aux-teal-soft',
  '#7c3aed': '--aux-violet', '#8b5cf6': '--aux-violet', '#6d28d9': '--aux-violet',
  '#a78bfa': '--aux-violet', '#ede9fe': '--aux-violet-soft', '#f5f3ff': '--aux-violet-soft',
  '#ddd6fe': '--aux-violet-soft', '#c4b5fd': '--aux-violet-soft', '#5b21b6': '--aux-violet',
  '#4c1d95': '--aux-violet', '#3730a3': '--aux-violet', '#818cf8': '--aux-violet',
  '#c7d2fe': '--brand-soft',
  // log / chip surfaces that used to be hardcoded dark blocks
  '#334155': '--surface-2', '#111c33': '--well', '#1e1e1e': '--well', '#000': '--well',
  '#2a2f3a': '--surface-2',
  '#64748b': '--line-strong', '#94a3b8': '--line-strong', '#475569': '--line-strong',
};

const FG = {
  '#fff': '--text-1', '#ffffff': '--text-1',
  '#1e293b': '--text-1', '#0f172a': '--text-1', '#1f2937': '--text-1',
  '#334155': '--text-1', '#111827': '--text-1',
  '#475569': '--text-2', '#64748b': '--text-2',
  '#94a3b8': '--text-3', '#cbd5e1': '--text-2', '#e2e8f0': '--text-2', '#e5e7eb': '--text-3',
  '#4f46e5': '--brand', '#4338ca': '--brand-deep', '#eef2ff': '--brand-on',
  '#1d4ed8': '--brand-deep',
  '#10b981': '--tone-ok', '#059669': '--tone-ok', '#047857': '--tone-ok-deep',
  '#065f46': '--tone-ok-deep', '#d1fae5': '--tone-ok-soft',
  '#f59e0b': '--tone-live', '#fbbf24': '--tone-live', '#fcd34d': '--tone-live',
  '#d97706': '--tone-live-deep', '#b45309': '--tone-live-deep', '#92400e': '--tone-live-deep',
  '#ef4444': '--tone-bad', '#dc2626': '--tone-bad', '#f87171': '--tone-bad',
  '#b91c1c': '--tone-bad-deep', '#991b1b': '--tone-bad-deep', '#fca5a5': '--tone-bad-deep',
  '#0e7490': '--aux-teal', '#06b6d4': '--aux-teal', '#2dd4bf': '--aux-teal',
  '#0891b2': '--aux-teal',
  '#7c3aed': '--aux-violet', '#8b5cf6': '--aux-violet', '#6d28d9': '--aux-violet',
  '#a78bfa': '--aux-violet', '#5b21b6': '--aux-violet', '#4c1d95': '--aux-violet',
  '#3730a3': '--aux-violet', '#818cf8': '--aux-violet', '#c4b5fd': '--aux-violet',
  // log line colours (were hardcoded on a dark block)
  '#7dd3fc': '--log-phase', '#38bdf8': '--log-phase', '#93c5fd': '--log-phase',
  '#2563eb': '--brand',
  '#6ee7b7': '--log-ok', '#86efac': '--log-ok', '#a7f3d0': '--log-ok', '#21b071': '--log-ok',
  '#5eead4': '--log-knowledge', '#67e8f9': '--log-knowledge',
  '#fde68a': '--log-warn', '#fcd34d': '--log-warn', '#fdba74': '--log-warn',
  '#fb923c': '--log-warn',
  '#fca5a5': '--log-error', '#fecaca': '--log-error', '#7f1d1d': '--tone-bad-deep',
  '#9f1239': '--tone-bad-deep',
  '#f1f5f9': '--text-1', '#f8fafc': '--text-1', '#d4d4d4': '--text-2',
  '#4b7c5f': '--tone-ok-deep', '#8b7e5e': '--text-2', '#2a2f3a': '--text-1',
};

const BD = {
  '#fff': '--line-strong', '#ffffff': '--line-strong',
  '#f8fafc': '--line', '#f1f5f9': '--line', '#e2e8f0': '--line', '#cbd5e1': '--line',
  '#e5e7eb': '--line', '#d4d4d4': '--line',
  '#94a3b8': '--line-strong', '#64748b': '--line-strong', '#475569': '--line-strong',
  '#334155': '--line-strong', '#1e293b': '--line-strong', '#0f172a': '--line-strong',
  '#4f46e5': '--brand', '#4338ca': '--brand-hover',
  '#10b981': '--tone-ok', '#047857': '--tone-ok-deep',
  '#f59e0b': '--tone-live', '#b45309': '--tone-live-deep', '#d97706': '--tone-live-deep',
  '#ef4444': '--tone-bad', '#dc2626': '--tone-bad', '#b91c1c': '--tone-bad-deep',
  '#0e7490': '--aux-teal', '#06b6d4': '--aux-teal', '#0891b2': '--aux-teal',
  '#7c3aed': '--aux-violet', '#8b5cf6': '--aux-violet', '#c4b5fd': '--aux-violet',
  '#ddd6fe': '--aux-violet', '#818cf8': '--aux-violet', '#e0e7ff': '--brand-soft',
  '#c7d2fe': '--brand-soft',
  '#7dd3fc': '--log-phase', '#38bdf8': '--log-phase', '#93c5fd': '--log-phase',
  '#6ee7b7': '--log-ok', '#86efac': '--log-ok', '#a7f3d0': '--log-ok',
  '#5eead4': '--log-knowledge', '#67e8f9': '--log-knowledge',
  '#fde68a': '--log-warn', '#fcd34d': '--log-warn', '#fdba74': '--log-warn',
  '#fb923c': '--log-warn',
  '#fca5a5': '--tone-bad', '#fecaca': '--tone-bad',
  '#d6cfb8': '--line', '#e8e2d2': '--line',
};

// Fills that need the paired "-on" text colour when a block paints white
// text on top of them.
const SOLID_FILLS = new Set([
  '--brand', '--brand-hover', '--tone-ok', '--tone-ok-deep', '--tone-bad',
  '--tone-bad-deep', '--tone-live', '--tone-live-deep', '--aux-teal', '--aux-violet',
  '--effort-max',
]);
// Legacy alias → semantic fill, so a block that already reads its fill from
// a token can still be recognised as "solid fill, needs an -on text colour".
const ALIAS_FILL = {
  '--color-primary': '--brand',
  '--color-primary-hover': '--brand-hover',
  '--color-success': '--tone-ok',
  '--color-warning': '--tone-live',
  '--color-error': '--tone-bad',
  '--color-danger': '--tone-bad',
};

const ON_TOKEN = {
  '--brand': '--brand-on', '--brand-hover': '--brand-on',
  '--tone-ok': '--tone-ok-on', '--tone-ok-deep': '--tone-ok-on',
  '--tone-bad': '--tone-bad-on', '--tone-bad-deep': '--tone-bad-on',
  '--tone-live': '--tone-live-on', '--tone-live-deep': '--tone-live-on',
  '--effort-max': '--effort-max-on',
};

// rgba() tints of a brand / tone base → color-mix over the token, so the
// tint follows the theme instead of staying a fixed indigo.
const RGBA_BASE = {
  '79, 70, 229': '--brand',
  '245, 158, 11': '--tone-live',
  '239, 68, 68': '--tone-bad',
  '16, 185, 129': '--tone-ok',
  '14, 116, 144': '--aux-teal',
  '217, 119, 6': '--tone-live',
  '6, 182, 212': '--aux-teal',
  '124, 58, 237': '--aux-violet',
  '124, 58, 237': '--aux-violet',
};

// var() names that tokens.css now defines — a fallback on these is dead
// weight that can silently drift.
const DEFINED = new Set([
  '--color-danger', '--color-danger-soft', '--shadow-sm', '--shadow-md',
  '--text-strong', '--text-primary', '--text-secondary', '--text-muted',
  '--panel-surface', '--color-surface-muted', '--color-border-muted',
  '--border-color', '--border-soft', '--bg-primary', '--bg-secondary', '--accent',
  // every legacy alias is defined in tokens.css, so its fallback is dead
  '--color-primary', '--color-primary-hover', '--color-success', '--color-warning',
  '--color-error', '--color-text', '--color-text-secondary', '--color-text-muted',
  '--color-bg', '--color-surface', '--color-border', '--color-hover', '--color-active',
  '--color-success-soft', '--color-success-deep', '--color-warning-soft',
  '--color-warning-deep', '--color-error-soft', '--color-error-deep', '--color-error-ink',
  '--color-parchment', '--color-accent-warm', '--color-accent-cool',
]);

// Platform identity marks (GitHub / GitLab / Gitea / Jira) keep their own
// colour on purpose — they are not part of the palette.
const BRAND_LITERALS = new Set(['#181717', '#fc6d26', '#21b071', '#2684ff']);

const HEX = /#[0-9a-fA-F]{3,8}\b/g;
const DECL = /^(\s*)([a-z-]+)(\s*:\s*)(.*?)(;?\s*)$/;

const stats = new Map(); // file -> { replaced, unmapped: [{line, prop, value}] }

function propClass(prop) {
  if (/^background(-color)?$/.test(prop)) return 'bg';
  if (prop === 'color' || prop === 'caret-color' || prop === 'fill' || prop === 'stroke') return 'fg';
  if (/^border/.test(prop) || /^outline/.test(prop) || prop === 'column-rule-color') return 'bd';
  return null;
}

function tokenFor(cls, hex, whiteOn) {
  const table = cls === 'bg' ? BG : cls === 'fg' ? FG : BD;
  let token = table[hex];
  if (cls === 'fg' && token === '--text-1' && (hex === '#fff' || hex === '#ffffff') && whiteOn) {
    token = ON_TOKEN[whiteOn] || '--text-1';
  }
  return token;
}

function rewriteValue(value, cls, whiteOn, report, lineNo) {
  if (/gradient\(/.test(value)) return value; // multi-stop; handled by hand
  let out = value.replace(/\bwhite\b/g, '#ffffff').replace(HEX, (hex) => {
    const key = hex.toLowerCase();
    const token = tokenFor(cls, key, whiteOn);
    if (!token && BRAND_LITERALS.has(key)) return hex;
    if (!token) {
      report.push({ line: lineNo, prop: cls, value: hex });
      return hex;
    }
    report.replaced = (report.replaced || 0) + 1;
    return `var(${token})`;
  });
  out = out.replace(/rgba?\(\s*([\d,\s]+?)\s*,\s*(0?\.\d+)\s*\)/g, (m, base, alpha) => {
    const token = RGBA_BASE[base.replace(/\s+/g, ' ').trim()];
    if (!token) return m;
    const pct = Math.round(parseFloat(alpha) * 1000) / 10;
    report.replaced = (report.replaced || 0) + 1;
    return `color-mix(in srgb, var(${token}) ${pct}%, transparent)`;
  });
  return out;
}

function dropDeadFallbacks(text) {
  return text
    .replace(/var\((--[a-z0-9-]+)\s*,\s*[^()]*\)/g, (m, name) =>
      DEFINED.has(name) ? `var(${name})` : m,
    )
    // A legacy alias that already resolves to the semantic token does not
    // need a second, token-valued fallback.
    .replace(/var\((--color-[a-z-]+),\s*var\((--[a-z0-9-]+)\)\)/g, (m, alias, token) =>
      ALIAS_FILL[alias] === token ? `var(${alias})` : m,
    );
}

function processCss(file, text) {
  const report = [];
  report.replaced = 0;
  const lineOf = (idx) => text.slice(0, idx).split('\n').length;

  // Rewrite one declaration list (the text between a rule's braces). The
  // block is scanned first for a solid fill, so white text painted on that
  // fill resolves to the fill's "-on" colour instead of the page text colour.
  const rewriteDecls = (body, offset) => {
    let whiteOn = null;
    const scan = /(^|[;{])\s*([a-z-]+)\s*:\s*([^;{}]*)/g;
    let m;
    while ((m = scan.exec(body))) {
      if (propClass(m[2]) !== 'bg') continue;
      const hex = (m[3].match(HEX) || [])[0];
      if (hex) {
        const token = BG[hex.toLowerCase()];
        if (token && SOLID_FILLS.has(token)) whiteOn = token;
        continue;
      }
      const viaVar = (m[3].match(/var\((--[a-z0-9-]+)/) || [])[1];
      const token = viaVar && (ALIAS_FILL[viaVar] || viaVar);
      if (token && SOLID_FILLS.has(token)) whiteOn = token;
    }
    const tinted = body.replace(/([a-z-]+)(\s*:\s*)([^;{}]*)/g, (full, prop, sep, value) => {
      const cls = propClass(prop);
      if (!cls) return full;
      return prop + sep + rewriteValue(value, cls, whiteOn, report, lineOf(offset));
    });
    // Brand / tone tints are theme-bound even outside the colour properties
    // (custom properties, keyframes, shadows of a tinted element).
    return tinted.replace(/rgba?\(\s*([\d,\s]+?)\s*,\s*(0?\.\d+)\s*\)/g, (m, base, alpha) => {
      const token = RGBA_BASE[base.replace(/\s+/g, ' ').trim()];
      if (!token) return m;
      report.replaced = (report.replaced || 0) + 1;
      return `color-mix(in srgb, var(${token}) ${Math.round(parseFloat(alpha) * 1000) / 10}%, transparent)`;
    });
  };

  // Walk brace-balanced chunks; a body that itself contains rules (@media,
  // @supports) is recursed into, a plain body is a declaration list.
  const walk = (src, base) => {
    let out = '';
    let i = 0;
    while (i < src.length) {
      const open = src.indexOf('{', i);
      if (open === -1) {
        out += src.slice(i);
        break;
      }
      let depth = 1;
      let j = open + 1;
      while (j < src.length && depth > 0) {
        if (src[j] === '{') depth++;
        else if (src[j] === '}') depth--;
        j++;
      }
      const body = src.slice(open + 1, j - 1);
      out += src.slice(i, open + 1);
      out += body.includes('{') ? walk(body, base + open + 1) : rewriteDecls(body, base + open + 1);
      out += '}';
      i = j;
    }
    return out;
  };

  return { text: dropDeadFallbacks(walk(text, 0)), report };
}


// .tsx: only strict inline-style hex values (`key: '#hex'`), nothing else.
function processTsx(text) {
  const report = [];
  report.replaced = 0;
  const out = text.replace(/([a-zA-Z]+)\s*:\s*'(#[0-9a-fA-F]{3,8})'/g, (m, prop, hex) => {
    const cls = /background/i.test(prop) ? 'bg' : /color/i.test(prop) ? 'fg' : /border/i.test(prop) ? 'bd' : null;
    if (!cls) return m;
    const token = tokenFor(cls, hex.toLowerCase(), null);
    if (!token) {
      report.push({ line: 0, prop: cls, value: hex });
      return m;
    }
    report.replaced++;
    return `${prop}: 'var(${token})'`;
  });
  return { text: out, report };
}

function walk(dir, out = []) {
  for (const name of readdirSync(dir)) {
    const p = join(dir, name);
    if (statSync(p).isDirectory()) walk(p, out);
    else if (/\.css$/.test(name) || /\.tsx$/.test(name)) out.push(p);
  }
  return out;
}

const files = walk(SRC).filter((f) => !f.endsWith('styles/tokens.css'));
let totalReplaced = 0;
const rows = [];
for (const file of files) {
  const rel = relative(ROOT, file);
  const src = readFileSync(file, 'utf8');
  const { text, report } = file.endsWith('.css') ? processCss(file, src) : processTsx(src);
  const replaced = report.replaced || 0;
  totalReplaced += replaced;
  if (text !== src && !DRY) writeFileSync(file, text);
  if (replaced || report.length) rows.push({ rel, replaced, unmapped: report });
}

const md = [
  '# tokenize-css report',
  '',
  `mode: ${DRY ? 'dry-run' : 'write'} · files touched: ${rows.length} · replacements: ${totalReplaced}`,
  '',
  '| file | replaced | unmapped |',
  '|---|---|---|',
  ...rows.map((r) => `| ${r.rel} | ${r.replaced} | ${r.unmapped.length} |`),
  '',
  '## Unmapped literals (handle by hand)',
  '',
  ...rows.flatMap((r) => r.unmapped.map((u) => `- ${r.rel}:${u.line} · ${u.prop} · \`${u.value}\``)),
  '',
].join('\n');

mkdirSync(join(ROOT, 'artifacts', 'ui-redesign'), { recursive: true });
writeFileSync(join(ROOT, 'artifacts', 'ui-redesign', 'tokenize-report.md'), md);
console.log(`replacements: ${totalReplaced}, unmapped: ${rows.reduce((a, r) => a + r.unmapped.length, 0)}`);
