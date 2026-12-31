// codeLang — file path → highlight.js language id.
//
// Pure functions, no React: used by the code browser to decide how to render a
// file, and by the Markdown preview to decide how to highlight a fenced block.
//
// An unknown extension returns '' on purpose — the highlighter then renders
// escaped plain text instead of guessing (see utils/codeHighlight.ts).

/** Extension (without the dot, lowercased) → highlight.js language id. */
const EXT_LANG: Record<string, string> = {
  ts: 'typescript',
  tsx: 'typescript',
  js: 'javascript',
  jsx: 'javascript',
  mjs: 'javascript',
  cjs: 'javascript',
  go: 'go',
  py: 'python',
  java: 'java',
  rb: 'ruby',
  rs: 'rust',
  c: 'c',
  h: 'c',
  cpp: 'cpp',
  hpp: 'cpp',
  cc: 'cpp',
  cxx: 'cpp',
  hh: 'cpp',
  cs: 'csharp',
  php: 'php',
  sh: 'bash',
  bash: 'bash',
  zsh: 'bash',
  json: 'json',
  yaml: 'yaml',
  yml: 'yaml',
  toml: 'ini',
  ini: 'ini',
  xml: 'xml',
  html: 'xml',
  htm: 'xml',
  css: 'css',
  scss: 'scss',
  less: 'less',
  sql: 'sql',
  md: 'markdown',
  markdown: 'markdown',
  dockerfile: 'dockerfile',
  makefile: 'makefile',
  vue: 'vue',
  svelte: 'svelte',
  kt: 'kotlin',
  swift: 'swift',
  lua: 'lua',
  diff: 'diff',
  patch: 'diff',
  graphql: 'graphql',
  gql: 'graphql',
};

/** Exact (case-insensitive) file names that carry no useful extension. */
const NAME_LANG: Record<string, string> = {
  dockerfile: 'dockerfile',
  makefile: 'makefile',
  gnumakefile: 'makefile',
  license: 'plaintext',
  copying: 'plaintext',
  notice: 'plaintext',
  'go.mod': 'go',
  'go.sum': 'plaintext',
};

function baseName(path: string): string {
  const i = path.lastIndexOf('/');
  return i === -1 ? path : path.slice(i + 1);
}

/**
 * langFromPath returns the highlight.js language id for a path, or '' when the
 * language cannot be determined.
 */
export function langFromPath(path: string): string {
  const name = baseName(path);
  if (!name) return '';

  const lower = name.toLowerCase();
  const byName = NAME_LANG[lower];
  if (byName) return byName;

  // "Dockerfile.dev" / "Makefile.am" style suffixes: match on the leading
  // segment before the first dot.
  const head = lower.split('.')[0];
  if (head && NAME_LANG[head]) return NAME_LANG[head];

  const dot = lower.lastIndexOf('.');
  if (dot <= 0 || dot === lower.length - 1) return '';
  return EXT_LANG[lower.slice(dot + 1)] || '';
}

/** isMarkdownPath reports whether a path is a Markdown document. */
export function isMarkdownPath(path: string): boolean {
  const lower = baseName(path).toLowerCase();
  return lower.endsWith('.md') || lower.endsWith('.markdown');
}
