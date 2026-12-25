// zh-CN — the canonical resource tree. Every other locale must mirror this
// key-for-key (assertSameKeys at init in dev) and CustomTypeOptions derives
// `t()`'s key union from THIS file.
import common from './modules/common';
import nav from './modules/nav';
import login from './modules/login';
import status from './modules/status';
import errors from './modules/errors';
import time from './modules/time';
import dashboard from './modules/dashboard';
import projects from './modules/projects';
import requirements from './modules/requirements';
import wizard from './modules/wizard';
import knowledge from './modules/knowledge';
import { codeReviews } from './modules/codeReviews';
import chat from './modules/chat';
import reports from './modules/reports';
import schedules from './modules/schedules';
import settings from './modules/settings';
import components from './modules/components';
import { claudeDoc } from './modules/claudeDoc';
import { crossRequirements } from './modules/crossRequirements';
import jobs from './modules/jobs';
import channels from './modules/channels';


const zhCN = {
  common,
  nav,
  login,
  status,
  errors,
  time,
  dashboard,
  projects,
  requirements,
  wizard,
  knowledge,
  codeReviews,
  chat,
  reports,
  schedules,
  settings,
  claudeDoc,
  crossRequirements,
  jobs,
  channels,

  components,
};

export default zhCN;
