// Theme state — the single place that knows how a theme is stored and applied.
//
// The value lives in localStorage under `nova_theme`; `index.html` reads the
// same key in an inline script BEFORE the stylesheets load, so the first
// paint is already in the right theme (no flash of the wrong background).
//
// Components that render theme-dependent output from a library (Mermaid
// diagrams, for instance) subscribe to `subscribeTheme` and re-render.

export type Theme = 'dark' | 'light';

const STORAGE_KEY = 'nova_theme';
const EVENT = 'nova:themechange';

/** The stored preference, defaulting to the dark "ink console" theme. */
export function getTheme(): Theme {
  if (typeof window === 'undefined') return 'dark';
  try {
    return window.localStorage.getItem(STORAGE_KEY) === 'light' ? 'light' : 'dark';
  } catch {
    // Private-mode / blocked storage: fall back to the default theme rather
    // than throwing during render.
    return 'dark';
  }
}

/** Apply a theme to the document without persisting it. */
export function applyTheme(theme: Theme): void {
  if (typeof document === 'undefined') return;
  const root = document.documentElement;
  root.dataset.theme = theme;
  const meta = document.querySelector('meta[name="theme-color"]');
  if (meta) meta.setAttribute('content', theme === 'light' ? '#F3F5F9' : '#0B1220');
}

/** Persist + apply a theme, then notify subscribers. */
export function setTheme(theme: Theme): void {
  try {
    window.localStorage.setItem(STORAGE_KEY, theme);
  } catch {
    // Storage unavailable — the theme still applies for this session.
  }
  applyTheme(theme);
  window.dispatchEvent(new CustomEvent<Theme>(EVENT, { detail: theme }));
}

export function toggleTheme(): Theme {
  const next: Theme = getTheme() === 'dark' ? 'light' : 'dark';
  setTheme(next);
  return next;
}

/** Subscribe to theme changes; returns an unsubscribe function. */
export function subscribeTheme(listener: (theme: Theme) => void): () => void {
  const handler = (e: Event) => listener((e as CustomEvent<Theme>).detail);
  window.addEventListener(EVENT, handler);
  return () => window.removeEventListener(EVENT, handler);
}
