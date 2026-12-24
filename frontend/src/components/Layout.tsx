import { useCallback, useEffect, useState } from 'react';
import { NavLink, Outlet, useLocation, useNavigate } from 'react-router-dom';
import { useTranslation } from 'react-i18next';
import { useAuth } from '../utils/auth';
import LanguageSwitcher from '../i18n/LanguageSwitcher';
import ThemeToggle from './ThemeToggle';
import {
  IconDashboard,
  IconFolder,
  IconRequirements,
  IconCrossProjects,
  IconReport,
  IconSparkles,
  IconSettings,
  IconMore,
  IconClock,
  IconRobot,
} from './icons';
import './Layout.css';

interface NavIconProps {
  className?: string;
}
// Each sidebar / tab-bar entry resolves its icon from the shared component
// library so the outline style (1.5 stroke, rounded caps) is identical to
// the requirement detail stage icons — no more emoji drift.
const DashboardIcon = (p: NavIconProps) => <IconDashboard size={18} {...p} />;
const FolderIcon = (p: NavIconProps) => <IconFolder size={18} {...p} />;
const RequirementsIcon = (p: NavIconProps) => <IconRequirements size={18} {...p} />;
const CrossProjectsIcon = (p: NavIconProps) => <IconCrossProjects size={18} {...p} />;
const ReportIcon = (p: NavIconProps) => <IconReport size={18} {...p} />;
const ScheduleIcon = (p: NavIconProps) => <IconClock size={18} {...p} />;
const JobsIcon = (p: NavIconProps) => <IconRobot size={18} {...p} />;

// navItems holds translation KEYS (not labels): a module-level string would
// freeze the language at import time, while a key resolves on every render.
// `as const` keeps the literal key types so `t(item.labelKey)` stays
// compile-checked against the resource tree.
type NavGroup = 'work' | 'run' | 'knowledge' | 'system';

const navItems = [
  { to: '/', labelKey: 'nav.dashboard', end: true, permission: 'menu.dashboard', shortLabelKey: 'nav.dashboard', Icon: DashboardIcon, group: 'work' as NavGroup },
  { to: '/projects', labelKey: 'nav.projects', end: false, permission: 'menu.projects', shortLabelKey: 'nav.projects', Icon: FolderIcon, group: 'work' as NavGroup },
  { to: '/requirements', labelKey: 'nav.requirements', end: false, permission: 'menu.projects', shortLabelKey: 'nav.requirements', Icon: RequirementsIcon, group: 'work' as NavGroup },
  { to: '/cross-requirements', labelKey: 'nav.crossRequirements', end: false, permission: 'menu.cross_requirements', shortLabelKey: 'nav.crossRequirements', Icon: CrossProjectsIcon, group: 'work' as NavGroup },
  // Jobs board — deliberately right after /requirements: it is the high-frequency
  // entry point, so it takes the 4th mobile tab-bar slot.
  { to: '/jobs', labelKey: 'nav.jobs', end: false, permission: 'menu.jobs', shortLabelKey: 'nav.jobsShort', Icon: JobsIcon, group: 'run' as NavGroup },
  { to: '/schedules', labelKey: 'nav.schedules', end: false, permission: 'menu.projects', shortLabelKey: 'nav.schedulesShort', Icon: ScheduleIcon, group: 'run' as NavGroup },
  { to: '/reports', labelKey: 'nav.reports', end: false, permission: 'menu.reports', shortLabelKey: 'nav.reports', Icon: ReportIcon, group: 'run' as NavGroup },
] as const;

// Sidebar groups, in reading order. The assistant and settings entries are
// permission-gated separately below, so they are appended to their group
// only when visible.
const NAV_GROUPS: { key: NavGroup; labelKey: `nav.groups.${NavGroup}` }[] = [
  { key: 'work', labelKey: 'nav.groups.work' },
  { key: 'run', labelKey: 'nav.groups.run' },
  { key: 'knowledge', labelKey: 'nav.groups.knowledge' },
  { key: 'system', labelKey: 'nav.groups.system' },
];

// NovaWorkbench mark — a deep-midnight rounded slab (the "workbench") with
// a bone-white "N" whose diagonal stroke is replaced by a three-dot
// constellation trailing up to a bright amber spark. The dark slab +
// warm-spark palette deliberately breaks from the indigo-gradient default
// that most dev-tool logos reach for, so the mark reads as its own object
// instead of dissolving into the indigo chrome (#4F46E5) used elsewhere.
function NovaLogo({ size = 28 }: { size?: number }) {
  return (
    <svg
      className="nw-mark"
      viewBox="0 0 28 28"
      width={size}
      height={size}
      role="img"
      aria-label="NovaWorkbench"
    >
      <defs>
        <linearGradient id="nw-slab" x1="0" y1="0" x2="1" y2="1">
          <stop offset="0%" stopColor="#312E81" />
          <stop offset="55%" stopColor="#1E1B4B" />
          <stop offset="100%" stopColor="#0F172A" />
        </linearGradient>
        <linearGradient id="nw-spark" x1="0" y1="1" x2="1" y2="0">
          <stop offset="0%" stopColor="#FCD34D" />
          <stop offset="100%" stopColor="#F59E0B" />
        </linearGradient>
      </defs>
      {/* Slab — the workbench surface, with rounded corners and a faint
          inner stroke so it feels "set down" instead of "painted on". */}
      <rect x="1" y="1" width="26" height="26" rx="7" fill="url(#nw-slab)" />
      <rect
        x="1.5"
        y="1.5"
        width="25"
        height="25"
        rx="6.5"
        fill="none"
        stroke="#FBBF24"
        strokeOpacity="0.10"
      />
      {/* "N" — two pillars. The diagonal isn't drawn as a line; instead
          three stars fade in size from bottom-left to top-right, suggesting
          the trail of a nova's ignition. */}
      <path
        d="M 6 7 L 8.2 7 L 8.2 21 L 6 21 Z M 19.8 7 L 22 7 L 22 21 L 19.8 21 Z"
        fill="#F5F1E8"
      />
      {/* Constellation trail — small → medium → bright spark. Sizes and
          opacities step up so the eye reads motion from bottom-left to
          top-right, finishing on the brightest star. */}
      <circle cx="10.2" cy="17.8" r="1.1" fill="#FCD34D" fillOpacity="0.55" />
      <circle cx="13.5" cy="14.5" r="1.35" fill="#FCD34D" fillOpacity="0.85" />
      <circle cx="16.8" cy="11.2" r="1.7" fill="url(#nw-spark)" />
      {/* Spark highlight — a tiny inner dot to give the brightest star a
          "burning" quality instead of looking flat. */}
      <circle cx="16.8" cy="11.2" r="0.55" fill="#FFFBEB" />
    </svg>
  );
}

export default function Layout() {
  const { t } = useTranslation();
  const { user, hasPermission, logout } = useAuth();
  const visibleItems = navItems.filter((item) => hasPermission(item.permission));
  const [sidebarOpen, setSidebarOpen] = useState(false);
  const location = useLocation();
  const navigate = useNavigate();

  const closeSidebar = useCallback(() => setSidebarOpen(false), []);

  // ESC closes the mobile drawer (matches users' mental model from native
  // modals and saves them a tap on the small ✕ in the corner). The listener
  // is only attached while the drawer is open so we don't shadow other ESC
  // handlers (e.g. inline editing).
  useEffect(() => {
    if (!sidebarOpen) return;
    const onKey = (e: KeyboardEvent) => {
      if (e.key === 'Escape') closeSidebar();
    };
    window.addEventListener('keydown', onKey);
    return () => window.removeEventListener('keydown', onKey);
  }, [sidebarOpen, closeSidebar]);

  // Lock body scroll while the drawer overlay is up so the page underneath
  // doesn't scroll on touch. The single effect with cleanup handles both
  // unmount and toggle-to-closed — the else branch is redundant.
  useEffect(() => {
    if (!sidebarOpen) return;
    const body = document.body;
    // Only compensate on desktop where the scrollbar is visible.
    const sbw = window.innerWidth - document.documentElement.clientWidth;
    if (sbw > 0) body.style.setProperty('--scrollbar-comp', `${sbw}px`);
    body.classList.add('no-scroll');
    return () => {
      body.classList.remove('no-scroll');
      body.style.removeProperty('--scrollbar-comp');
    };
  }, [sidebarOpen]);

  // Edge-swipe gesture to open the drawer from the left edge. A real native
  // pattern on iOS Safari; we re-implement it lightly so the hamburger isn't
  // the only way to reach the full nav. Threshold: start within 24px of the
  // left edge, drag right by at least 50px, end in the leftmost 30% of the
  // screen. Listener is only attached on mobile widths.
  useEffect(() => {
    if (typeof window === 'undefined') return;
    const isMobile = () => window.matchMedia('(max-width: 768px)').matches;
    let startX = 0, startY = 0, tracking = false;
    const onStart = (e: TouchEvent) => {
      if (!isMobile() || sidebarOpen) return;
      const t = e.touches[0];
      if (t.clientX > 24) return;
      startX = t.clientX;
      startY = t.clientY;
      tracking = true;
    };
    const onMove = (e: TouchEvent) => {
      if (!tracking) return;
      // Cancel if the user is scrolling vertically instead of swiping.
      const t = e.touches[0];
      if (Math.abs(t.clientY - startY) > Math.abs(t.clientX - startX)) {
        tracking = false;
      }
    };
    const onEnd = (e: TouchEvent) => {
      if (!tracking) return;
      tracking = false;
      const t = e.changedTouches[0];
      const dx = t.clientX - startX;
      if (dx > 50 && t.clientX < window.innerWidth * 0.3) {
        setSidebarOpen(true);
      }
    };
    document.addEventListener('touchstart', onStart, { passive: true });
    document.addEventListener('touchmove', onMove, { passive: true });
    document.addEventListener('touchend', onEnd, { passive: true });
    return () => {
      document.removeEventListener('touchstart', onStart);
      document.removeEventListener('touchmove', onMove);
      document.removeEventListener('touchend', onEnd);
    };
  }, [sidebarOpen]);

  // Resolve the current section label for the mobile header title. The
  // longest match wins so "/projects/proj_xxx" resolves to the projects
  // Detail pages show a back affordance instead of the section title.
  const sectionLabel = (() => {
    const path = location.pathname;
    // `as const` keeps each key a literal so `t()` stays compile-checked.
    // Detail pages carry their own breadcrumb, so no header title / back here.
    if (path.startsWith('/cross-requirements')) return { key: 'nav.section.crossRequirements' as const, back: null };
    if (path.startsWith('/requirements/')) return { key: '' as const, back: null };
    if (path.startsWith('/requirements')) return { key: 'nav.section.requirements' as const, back: null };
    if (path.startsWith('/jobs')) return { key: 'nav.section.jobs' as const, back: null };
    if (path.startsWith('/projects/add')) return { key: 'nav.section.addProject' as const, back: '/projects' };
    if (path.startsWith('/projects/')) return { key: '' as const, back: null };
    if (path.startsWith('/projects')) return { key: 'nav.section.projects' as const, back: null };
    if (path.startsWith('/knowledge')) return { key: 'nav.section.knowledge' as const, back: null };
    if (path.startsWith('/schedules')) return { key: 'nav.section.schedules' as const, back: null };
    if (path.startsWith('/chat')) return { key: 'nav.section.chat' as const, back: null };
    if (path.startsWith('/reports')) return { key: 'nav.section.reports' as const, back: null };
    if (path.startsWith('/settings')) return { key: 'nav.section.settings' as const, back: null };
    if (path === '/') return { key: 'nav.section.dashboard' as const, back: null };
    return { key: '' as const, back: null };
  })();

  const onMore = () => setSidebarOpen(true);

  return (
    <div className="app-layout">
      <header className="app-header">
        <div className="app-header-left">
          <button
            className="app-hamburger"
            aria-label={t('nav.openNav')}
            onClick={() => setSidebarOpen((o) => !o)}
          >
            <span /><span /><span />
          </button>
          <span className="app-logo"><NovaLogo size={28} /><span className="app-logo-wordmark"><span className="app-logo-nova">Nova</span>Workbench</span></span>
          {/* Mobile-only: the section title lives inline next to the logo so
              the user always knows where they are without a separate title
              bar below the header. Hidden on desktop. */}
          {sectionLabel.key && (
            <span className="app-header-section">
              {sectionLabel.back && (
                <button
                  className="app-header-back"
                  aria-label={t('nav.back')}
                  onClick={() => navigate(sectionLabel.back!)}
                >
                  {/* Chevron with a trail-fading stroke — the tail (right
                      opening) dims to 18% so the eye reads motion toward the
                      bright tip on the left. Echoes the constellation
                      gradient in NovaLogo (small → bright spark). */}
                  <svg viewBox="0 0 24 24" width="18" height="18" aria-hidden="true" focusable="false">
                    <defs>
                      <linearGradient id="nw-back-trail" x1="1" y1="0.5" x2="0" y2="0.5">
                        <stop offset="0%" stopColor="currentColor" stopOpacity="0.18" />
                        <stop offset="100%" stopColor="currentColor" stopOpacity="1" />
                      </linearGradient>
                    </defs>
                    <path
                      d="M15 5.5 L8.5 12 L15 18.5"
                      fill="none"
                      stroke="url(#nw-back-trail)"
                      strokeWidth="2.2"
                      strokeLinecap="round"
                      strokeLinejoin="round"
                    />
                  </svg>
                </button>
              )}
              <span className="app-header-section-label">{t(sectionLabel.key)}</span>
            </span>
          )}
        </div>
        <div className="app-header-right">
          <ThemeToggle />
          <LanguageSwitcher />
          {user && (
            <span className="app-header-user">
              {user.display_name || user.username}
              {user.is_admin && <span className="app-header-admin">{t('nav.admin')}</span>}
            </span>
          )}
          {hasPermission('menu.settings') && (
            <a href="/settings" className="app-header-settings">
              <IconSettings size={14} />
              <span>{t('nav.settings')}</span>
            </a>
          )}
          <button className="app-header-logout" onClick={() => logout()}>
            {t('common.actions.logout')}
          </button>
        </div>
      </header>
      <div className="app-body">
        {sidebarOpen && (
          <div className="sidebar-overlay" onClick={closeSidebar} aria-hidden="true" />
        )}
        <nav className={`app-sidebar${sidebarOpen ? ' sidebar-open' : ''}`}>
          <div className="sidebar-close-row">
            <span className="app-logo"><NovaLogo size={28} /><span className="app-logo-wordmark"><span className="app-logo-nova">Nova</span>Workbench</span></span>
            <button className="sidebar-close-btn" aria-label={t('nav.closeNav')} onClick={closeSidebar}>✕</button>
          </div>
          {NAV_GROUPS.map((group) => {
            const items = visibleItems.filter((item) => item.group === group.key);
            const showChat = group.key === 'knowledge' && hasPermission('menu.chat');
            const showSettings = group.key === 'system' && hasPermission('menu.settings');
            if (!items.length && !showChat && !showSettings) return null;
            return (
              <div className="nav-group" key={group.key}>
                <span className="nav-group-label">{t(group.labelKey)}</span>
                {items.map((item) => {
                  const Icon = item.Icon;
                  return (
                    <NavLink
                      key={item.to}
                      to={item.to}
                      end={item.end}
                      className={({ isActive }) => `nav-item ${isActive ? 'active' : ''}`}
                      onClick={closeSidebar}
                    >
                      <span className="nav-item-icon" aria-hidden="true">
                        <Icon />
                      </span>
                      <span>{t(item.labelKey)}</span>
                    </NavLink>
                  );
                })}
                {showChat && (
                  <NavLink to="/chat" className={({ isActive }) => `nav-item ${isActive ? 'active' : ''}`} onClick={closeSidebar}>
                    <span className="nav-item-icon" aria-hidden="true">
                      <IconSparkles size={18} />
                    </span>
                    <span>{t('nav.chat')}</span>
                  </NavLink>
                )}
                {showSettings && (
                  <NavLink to="/settings" className={({ isActive }) => `nav-item ${isActive ? 'active' : ''}`} onClick={closeSidebar}>
                    <span className="nav-item-icon" aria-hidden="true">
                      <IconSettings size={18} />
                    </span>
                    <span>{t('nav.settings')}</span>
                  </NavLink>
                )}
              </div>
            );
          })}
        </nav>
        <main className="app-main">
          <Outlet />
        </main>
      </div>

      {/* Mobile-only bottom tab bar. The persistent thumb-zone navigation.
          Renders inside .app-layout so its position:fixed anchors to the
          viewport regardless of scroll. Hidden on desktop via CSS. */}
      <nav className="tab-bar" aria-label={t('nav.mainNav')}>
        {visibleItems.slice(0, 4).map((item) => {
          const Icon = item.Icon;
          return (
            <NavLink
              key={item.to}
              to={item.to}
              end={item.end}
              className={({ isActive }) => `tab-bar-item ${isActive ? 'active' : ''}`}
            >
              <span className="tab-bar-icon" aria-hidden="true">
                <Icon />
              </span>
              <span className="tab-bar-label">{t(item.shortLabelKey)}</span>
            </NavLink>
          );
        })}
        {/* The "more" tab opens the sidebar drawer so the rest of the nav
            (assistant, settings, …) is still one tap away. */}
        <button
          type="button"
          className="tab-bar-item more-tab"
          onClick={onMore}
          aria-label={t('nav.more')}
        >
          <span className="tab-bar-icon" aria-hidden="true">
            <IconMore size={20} />
          </span>
          <span className="tab-bar-label">{t('nav.more')}</span>
        </button>
      </nav>

      <footer className="app-footer">
        <span className="app-footer-dot" aria-hidden /> {t('nav.footerRunning')} | localhost:9527 | v0.1.0
      </footer>
    </div>
  );
}
