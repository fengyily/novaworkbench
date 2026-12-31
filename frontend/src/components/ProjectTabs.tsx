// ProjectTabs — the tab row shared by the project detail page and the
// standalone code browser (/projects/:id/code).
//
// Both surfaces used to render their own navigation: the detail page kept the
// row in local state, the code browser had no row at all, so opening "代码"
// made every other tab unreachable without the browser's back button. One
// component keeps the order, labels and active state identical on both.
//
// In-page tabs are buttons (the owning page decides what switching means);
// "代码" is a real route, so it is a <Link>. The styles live in index.css
// (`.detail-tabs` / `.tab-btn`) — a shared class must not be defined in a
// page-private stylesheet.

import { Link } from 'react-router-dom';
import { useTranslation } from 'react-i18next';

import { PROJECT_TABS, type ProjectTab, type ProjectTabKey } from '../utils/projectTabs';

interface Props {
  projectId: string;
  active: ProjectTabKey;
  /** Called with the in-page tab the user picked. Omitted = read-only row. */
  onSelect?: (tab: ProjectTab) => void;
  /** Appends the "running" suffix to the run tab while a run is live. */
  runActive?: boolean;
}

export default function ProjectTabs({ projectId, active, onSelect, runActive }: Props) {
  const { t } = useTranslation();
  return (
    <div className="detail-tabs">
      {PROJECT_TABS.map((key) => (
        <button
          key={key}
          type="button"
          className={`tab-btn${active === key ? ' active' : ''}`}
          onClick={() => onSelect?.(key)}
        >
          {key === 'issueMonitor'
            ? t('settings.issueMonitor.title')
            : t(`projects.detail.tabs.${key}`)}
          {key === 'run' && runActive ? t('projects.detail.activeSuffix') : ''}
        </button>
      ))}
      <Link
        className={`tab-btn${active === 'code' ? ' active' : ''}`}
        to={`/projects/${projectId}/code`}
        aria-current={active === 'code' ? 'page' : undefined}
      >
        {t('projects.detail.tabs.code')}
      </Link>
    </div>
  );
}
