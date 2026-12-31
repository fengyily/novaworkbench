// projectTabs — the tab vocabulary shared by the project detail page, the
// standalone code browser (both render components/ProjectTabs) and the
// `?tab=` deep link they use to hand a tab back and forth.
//
// It lives outside the component file so importing the guard does not pull a
// non-component export into a Fast Refresh boundary.

export type ProjectTab =
  | 'overview'
  | 'knowledge'
  | 'run'
  | 'requirements'
  | 'review'
  | 'usage'
  | 'weekly'
  | 'issueMonitor'
  | 'claudeDoc';

/** `code` is not an in-page tab — it lives on its own route. */
export type ProjectTabKey = ProjectTab | 'code';

/** Tab order, left to right. */
export const PROJECT_TABS: ProjectTab[] = [
  'overview',
  'knowledge',
  'run',
  'requirements',
  'review',
  'usage',
  'weekly',
  'issueMonitor',
  'claudeDoc',
];

/**
 * isProjectTab reports whether a `?tab=` value names an in-page tab, so a
 * hand-typed or stale value falls back to the default instead of rendering
 * an empty page.
 */
export function isProjectTab(value: string | null | undefined): value is ProjectTab {
  return !!value && (PROJECT_TABS as string[]).includes(value);
}
