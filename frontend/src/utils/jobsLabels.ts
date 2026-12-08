// Code → i18n-key maps for the Jobs board.
//
// They hold KEYS (not translated strings) so the language stays live: a value
// computed at module top-level would freeze the language active at import
// time. Resolve them during render with tLabel() from i18n/label.ts.

/** job.type → i18n key. Unknown / empty types fall back to jobs.type.other. */
export const jobTypeLabelKeys: Record<string, string> = {
  start_coding: 'jobs.type.start_coding',
  architect_design: 'jobs.type.architect_design',
  adjust_coding: 'jobs.type.adjust_coding',
  continue_coding: 'jobs.type.continue_coding',
  analyst_chat: 'jobs.type.analyst_chat',
  apply_doc: 'jobs.type.apply_doc',
  sub_task: 'jobs.type.sub_task',
  review: 'jobs.type.review',
  review_followup: 'jobs.type.review_followup',
  review_reparse: 'jobs.type.review_reparse',
  review_regenerate: 'jobs.type.review_regenerate',
  merge: 'jobs.type.merge',
  report: 'jobs.type.report',
  run_session: 'jobs.type.run_session',
  preflight: 'jobs.type.preflight',
  agent_server: 'jobs.type.agent_server',
  project_claude_doc: 'jobs.type.project_claude_doc',
};

/** owner_kind → i18n key for the source chip. */
export const jobOwnerLabelKeys: Record<string, string> = {
  requirement: 'jobs.owner.requirement',
  cross_requirement: 'jobs.owner.cross_requirement',
  project: 'jobs.owner.project',
  agent_server: 'jobs.owner.agent_server',
  sub_task: 'jobs.owner.sub_task',
  preflight: 'jobs.owner.preflight',
  unknown: 'jobs.owner.unknown',
};
