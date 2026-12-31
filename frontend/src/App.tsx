import { lazy, Suspense } from 'react';
import { BrowserRouter, Routes, Route, Navigate, useLocation } from 'react-router-dom';
import { useTranslation } from 'react-i18next';
import { useParams } from 'react-router-dom';
import { AuthProvider, useAuth } from './utils/auth';
import Layout from './components/Layout';
import Login from './pages/Login';
import Dashboard from './pages/Dashboard';
import AddProject from './pages/AddProject';
import { Chat, Reports } from './pages/PlaceholderPages';
import ProjectsList from './pages/ProjectsList';
import RequirementsList from './pages/RequirementsList';
import Settings from './pages/Settings';
import SettingsTokens from './pages/SettingsTokens';
import SettingsRoles from './pages/SettingsRoles';
import SettingsClaude from './pages/SettingsClaude';
import SettingsAgentServers from './pages/SettingsAgentServers';
import SettingsLLM from './pages/SettingsLLM';
import SettingsSubTask from './pages/SettingsSubTask';
import SettingsEffort from './pages/SettingsEffort';
import SettingsGitSync from './pages/SettingsGitSync';
import SettingsDatabase from './pages/SettingsDatabase';
import SettingsPreflight from './pages/SettingsPreflight';
import SettingsUsers from './pages/SettingsUsers';
import SettingsACLRoles from './pages/SettingsACLRoles';
import SettingsSkills from './pages/SettingsSkills';
import KnowledgePage from './pages/KnowledgePage';
import KnowledgeViewPage from './pages/KnowledgeViewPage';
import CodeReviewViewPage from './pages/CodeReviewViewPage';
import RequirementDetail from './pages/RequirementDetail';
import RequirementsCalendar from './pages/RequirementsCalendar';
import WizardPage from './pages/WizardPage';
import ProjectDetail from './pages/ProjectDetail';
import ProjectIssueMonitor from './pages/ProjectIssueMonitor';
import SchedulesPage from './pages/SchedulesPage';
import CrossRequirementsList from './pages/CrossRequirementsList';
import JobsBoard from './pages/JobsBoard';
import CrossRequirementDetail from './pages/CrossRequirementDetail';

// ProjectCodeBrowser is lazy so highlight.js stays out of the main bundle —
// it is only needed once someone actually opens the code browser.
const ProjectCodeBrowser = lazy(() => import('./pages/ProjectCodeBrowser'));

// RequireAuth gates the authenticated app: while the session is being
// restored it shows a minimal loader; once restored with no user it bounces
// to /login. /login itself is mounted outside this guard.
// ProjectIssueMonitorWithId bridges the route param into ProjectIssueMonitor
// (which takes projectId as a prop, not a hook — consistent with the other
// settings pages that take the id as a prop).
function ProjectIssueMonitorWithId() {
  const { id } = useParams();
  if (!id) return null;
  return <ProjectIssueMonitor projectId={id} />;
}

// RequirementDetailWithId mounts the requirement page under the :id route.
//
// The key is load-bearing: React Router keeps a route's element MOUNTED when
// only a route PARAM changes, so without the key the page would survive a
// switch from one requirement to another and keep the previous requirement's
// state — its BASE branch among them. A stale BASE would be sent back on the
// next design / coding run, and the backend reads a value that differs from
// the auto value as "the user deliberately chose this": it freezes the base
// and kills the parent inheritance (a child requirement must develop on its
// master's branch).
//
// Remounting also puts the page back into its loading state until the new
// row arrives, so no action can fire with the previous requirement's data.
function RequirementDetailWithId() {
  const { id } = useParams();
  if (!id) return null;
  return <RequirementDetail key={id} />;
}

function RequireAuth({ children }: { children: React.ReactNode }) {
  const { user, loading } = useAuth();
  const { t } = useTranslation();
  const location = useLocation();
  if (loading) {
    return (
      <div style={{ minHeight: '100vh', display: 'flex', alignItems: 'center', justifyContent: 'center', color: 'var(--text-2)' }}>
        {t('common.actions.loading')}
      </div>
    );
  }
  if (!user) {
    return <Navigate to="/login" replace state={{ from: location }} />;
  }
  return <>{children}</>;
}

export default function App() {
  return (
    <AuthProvider>
      <BrowserRouter>
        <Routes>
          <Route path="/login" element={<Login />} />
          {/* `/knowledge/view/:id` 独立阅读视图 — RequireAuth 之内（必须
              登录）但 Layout 之外（独占清爽视口，新窗口打开体验更接近
              一篇"网页/文章"）。同源 SPA 走 BrowserRouter 自动解析。 */}
          <Route
            path="/knowledge/view/:id"
            element={<RequireAuth><KnowledgeViewPage /></RequireAuth>}
          />
          <Route element={<RequireAuth><Layout /></RequireAuth>}>
            <Route index element={<Dashboard />} />
            <Route path="wizard" element={<WizardPage />} />
            <Route path="projects/add" element={<AddProject />} />
            <Route path="projects" element={<ProjectsList />} />
            <Route path="projects/:id" element={<ProjectDetail />} />
            {/* Read-only code / document browser. The splat carries
                `tree/<path>` or `blob/<path>`, so a deep link opens the file
                directly. */}
            <Route path="projects/:id/code/*" element={<Suspense fallback={null}><ProjectCodeBrowser /></Suspense>} />
            {/* No second <Layout> here: the route already lives inside the
                authenticated layout, so nesting one more rendered a second
                top bar / sidebar / tab bar on this page. */}
            <Route path="projects/:id/issue-monitor" element={<ProjectIssueMonitorWithId />} />
            {/* Code Review detail lives inside Layout, like requirements/:id. */}
            <Route path="reviews/:id" element={<CodeReviewViewPage />} />
            <Route path="requirements" element={<RequirementsList />} />
            {/* 字面量段 "calendar" 必须早于 ":id" 通配注册，否则会被
               路由成 id="calendar" 的详情页。与后端 ServeMux 同款语义。 */}
            <Route path="requirements/calendar" element={<RequirementsCalendar />} />
            <Route path="requirements/:id" element={<RequirementDetailWithId />} />
            {/* Cross-project requirements — a top-level entity spanning
                several projects. The literal segment "cross-requirements"
                is a different prefix from "requirements", so there is no
                ordering conflict with the routes above. */}
            <Route path="cross-requirements" element={<CrossRequirementsList />} />
            <Route path="cross-requirements/:id" element={<CrossRequirementDetail />} />
            {/* Jobs board — the live grid of every running job. */}
            <Route path="jobs" element={<JobsBoard />} />
            <Route path="schedules" element={<SchedulesPage />} />
            <Route path="knowledge" element={<KnowledgePage />} />
            <Route path="chat" element={<Chat />} />
            <Route path="reports" element={<Reports />} />
            <Route path="settings" element={<Settings />}>
              <Route index element={<SettingsTokens />} />
              <Route path="users" element={<SettingsUsers />} />
              <Route path="acl" element={<SettingsACLRoles />} />
              <Route path="roles" element={<SettingsRoles />} />
              <Route path="agent-servers" element={<SettingsAgentServers />} />
              <Route path="skills" element={<SettingsSkills />} />
              <Route path="claude" element={<SettingsClaude />} />
              <Route path="llm" element={<SettingsLLM />} />
              <Route path="subtask" element={<SettingsSubTask />} />
              <Route path="effort" element={<SettingsEffort />} />
              <Route path="git-sync" element={<SettingsGitSync />} />
              <Route path="database" element={<SettingsDatabase />} />
              <Route path="preflight" element={<SettingsPreflight />} />
            </Route>
          </Route>
        </Routes>
      </BrowserRouter>
    </AuthProvider>
  );
}
