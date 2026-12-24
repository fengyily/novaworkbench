import { useEffect, useState } from 'react';
import { useTranslation } from 'react-i18next';
import { IconMoon, IconSun } from './icons';
import { getTheme, toggleTheme, type Theme } from '../utils/theme';

/**
 * Top-bar control that flips between the dark ("ink console") and light
 * themes. The theme itself is applied by utils/theme.ts; the inline script in
 * index.html has already set `data-theme` before this mounts, so the initial
 * state is read from the document rather than assumed.
 */
export default function ThemeToggle() {
  const { t } = useTranslation();
  const [theme, setTheme] = useState<Theme>(() => getTheme());

  useEffect(() => {
    const onChange = (e: Event) => setTheme((e as CustomEvent<Theme>).detail);
    window.addEventListener('nova:themechange', onChange);
    return () => window.removeEventListener('nova:themechange', onChange);
  }, []);

  const next = theme === 'dark' ? 'light' : 'dark';
  return (
    <button
      type="button"
      className="theme-toggle"
      onClick={() => setTheme(toggleTheme())}
      aria-label={t('nav.theme.switchTo', { theme: t(`nav.theme.${next}`) })}
      title={t('nav.theme.switchTo', { theme: t(`nav.theme.${next}`) })}
    >
      {theme === 'dark' ? <IconMoon size={16} /> : <IconSun size={16} />}
    </button>
  );
}
