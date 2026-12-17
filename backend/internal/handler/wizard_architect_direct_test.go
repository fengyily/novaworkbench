package handler

import (
	"context"
	"go/ast"
	"go/parser"
	"go/token"
	"os"
	"strings"
	"testing"
)

// Tests for 「设计者上下文」关闭态 = 「直接执行并出报告」(req_19687861e14264f4).
//
// The bug they pin: the toggle only emptied the system prompt, so the task
// prompt still said 「现在切换到「架构师」角色 … 制定技术实现方案（plan）」 and
// the run still passed --permission-mode plan. With the persona gone, the
// CLI's own plan-mode system prompt became the ONLY role instruction, and
// req_69bf9e3fc3b6c0bb got a 19.6 KB plan instead of an executed adb analysis.

// TestPrepareArchitectDesign_DirectExecutePrompt pins the direct task prompt:
// it must carry the requirement material + the direct-execute contract, and
// must NOT carry any of the three role-instruction sources (hard-coded
// architect wording, project context, kind-specific plan contract).
func TestPrepareArchitectDesign_DirectExecutePrompt(t *testing.T) {
	d, reqID, h := newRoleContextTestEnv(t)
	seedDesignWorkspaceGit(t, d)

	p, job, af := h.prepareArchitectDesign(context.Background(), reqID, "", "", "", false, "", "main", false, true)
	if af != nil {
		t.Fatalf("prepareArchitectDesign failed: %d %s %s", af.Status, af.Code, af.Msg)
	}
	if !p.DirectExecute {
		t.Fatal("DirectExecute = false, want true for skip_role_context=true")
	}
	if !h.prepareDesignWorkspace(p, job) {
		lines, status, _ := job.Snapshot()
		t.Fatalf("prepareDesignWorkspace failed (status=%s, lines=%+v)", status, lines)
	}

	for _, want := range []string{"## 需求标题", "## 需求描述", "短信验证码登录", "spec.md", "直接执行"} {
		if !strings.Contains(p.Prompt, want) {
			t.Errorf("direct prompt must contain %q, got:\n%s", want, p.Prompt)
		}
	}
	for _, banned := range []string{
		"架构师",
		"技术实现方案",
		"请先复述",
		"输出图示（Mermaid）",
		"## 项目上下文",
	} {
		if strings.Contains(p.Prompt, banned) {
			t.Errorf("direct prompt must NOT contain %q, got:\n%s", banned, p.Prompt)
		}
	}
}

// TestPrepareArchitectDesign_DirectMintsFreshSession pins D7: a plan-mode
// design_session_id must never be resumed by a direct-execute run — that
// conversation has the CLI's plan-mode instructions in its history, so
// resuming it would re-inject exactly what the mode switches off.
func TestPrepareArchitectDesign_DirectMintsFreshSession(t *testing.T) {
	d, reqID, h := newRoleContextTestEnv(t)
	seedDesignWorkspaceGit(t, d)

	// The fixture seeds design_session_id = "sid-design", i.e. a resumable
	// plan-mode conversation.
	p, _, af := h.prepareArchitectDesign(context.Background(), reqID, "", "", "", false, "", "main", false, true)
	if af != nil {
		t.Fatalf("prepareArchitectDesign failed: %d %s %s", af.Status, af.Code, af.Msg)
	}
	if p.SourceSID != "" {
		t.Errorf("SourceSID = %q, want \"\" (direct mode must not resume)", p.SourceSID)
	}
	if p.Fork {
		t.Error("Fork = true, want false (direct mode must not fork the analyst session)")
	}
	if p.NewDesignSID == "" {
		t.Error("NewDesignSID = \"\", want a freshly minted session id")
	}
	if p.NewDesignSID == "sid-design" {
		t.Error("NewDesignSID must differ from the stored plan-mode session id")
	}
}

// TestPrepareArchitectDesign_DirectRejectsAgentServer pins R3: the remote
// path has no destructive-command guard, so direct-execute + Agent server is
// refused rather than silently run without the safety net.
func TestPrepareArchitectDesign_DirectRejectsAgentServer(t *testing.T) {
	_, reqID, h := newRoleContextTestEnv(t)

	_, _, af := h.prepareArchitectDesign(context.Background(), reqID, "", "", "srv_x", false, "", "main", false, true)
	if af == nil {
		t.Fatal("prepareArchitectDesign accepted direct-execute + Agent server, want 400")
	}
	if af.Code != "DIRECT_NOT_ALLOWED_REMOTE" {
		t.Errorf("failure code = %q, want DIRECT_NOT_ALLOWED_REMOTE", af.Code)
	}
}

// TestPrepareArchitectDesign_PersistsDirectExecute pins D6: the mode is
// written to requirements.design_direct_execute so it survives a refresh and
// drives the scheduler path.
func TestPrepareArchitectDesign_PersistsDirectExecute(t *testing.T) {
	t.Run("direct run writes 1", func(t *testing.T) {
		_, reqID, h := newRoleContextTestEnv(t)
		if _, _, af := h.prepareArchitectDesign(context.Background(), reqID, "", "", "", false, "", "main", false, true); af != nil {
			t.Fatalf("prepareArchitectDesign (direct) failed: %d %s %s", af.Status, af.Code, af.Msg)
		}
		req, err := h.reqSvc.Get(reqID)
		if err != nil {
			t.Fatalf("get requirement: %v", err)
		}
		if !req.DesignDirectExecute {
			t.Error("design_direct_execute = false after a direct run, want true")
		}
	})

	// The column tracks the LAST run: a plan-mode run flips it back, and a
	// caller that omits the field (legacy client / curl) writes 0 = the
	// historical behavior.
	t.Run("plan run writes 0", func(t *testing.T) {
		_, reqID, h := newRoleContextTestEnv(t)
		if err := h.reqSvc.UpdateDesignDirectExecute(reqID, true); err != nil {
			t.Fatalf("seed mode: %v", err)
		}
		if _, _, af := h.prepareArchitectDesign(context.Background(), reqID, "", "", "", false, "", "main", false, false); af != nil {
			t.Fatalf("prepareArchitectDesign (plan) failed: %d %s %s", af.Status, af.Code, af.Msg)
		}
		req, err := h.reqSvc.Get(reqID)
		if err != nil {
			t.Fatalf("get requirement: %v", err)
		}
		if req.DesignDirectExecute {
			t.Error("design_direct_execute = true after a plan run, want false")
		}
	})
}

// TestFinalizeArchitectRun_DirectUsesFinalResult pins R4: a direct-execute run
// persists out.finalResult even when a plan file was captured (the model can
// route around the Write denylist with a Bash heredoc), so the report is never
// replaced by a plan.
func TestFinalizeArchitectRun_DirectUsesFinalResult(t *testing.T) {
	_, reqID, h := newRoleContextTestEnv(t)

	p, job, af := h.prepareArchitectDesign(context.Background(), reqID, "", "", "", false, "", "main", false, true)
	if af != nil {
		t.Fatalf("prepareArchitectDesign failed: %d %s %s", af.Status, af.Code, af.Msg)
	}
	out := claudeStreamOutcome{
		planContent: "# 计划：不该落库的方案",
		finalResult: "## 执行报告\nadb logcat 已分析完毕。",
		sessionID:   p.NewDesignSID,
	}
	h.finalizeArchitectRun(out, p, job, nil, "", p.NewDesignSID, reqID, "")

	req, err := h.reqSvc.Get(reqID)
	if err != nil {
		t.Fatalf("get requirement: %v", err)
	}
	if !strings.Contains(req.DesignDocs, "执行报告") {
		t.Errorf("design_docs = %q, want the final message (report)", req.DesignDocs)
	}
	if strings.Contains(req.DesignDocs, "不该落库的方案") {
		t.Errorf("design_docs must not be the captured plan file, got %q", req.DesignDocs)
	}
}

// TestFinalizeArchitectRun_PlanModeStillPrefersPlanContent is the regression
// half: the checked (default) path must keep taking planContent first.
func TestFinalizeArchitectRun_PlanModeStillPrefersPlanContent(t *testing.T) {
	_, reqID, h := newRoleContextTestEnv(t)

	p, job, af := h.prepareArchitectDesign(context.Background(), reqID, "", "", "", false, "", "main", false, false)
	if af != nil {
		t.Fatalf("prepareArchitectDesign failed: %d %s %s", af.Status, af.Code, af.Msg)
	}
	out := claudeStreamOutcome{
		planContent: "# 计划：方案正文",
		finalResult: "一句话总结",
		sessionID:   p.NewDesignSID,
	}
	h.finalizeArchitectRun(out, p, job, nil, "", p.NewDesignSID, reqID, "")

	req, err := h.reqSvc.Get(reqID)
	if err != nil {
		t.Fatalf("get requirement: %v", err)
	}
	if !strings.Contains(req.DesignDocs, "方案正文") {
		t.Errorf("design_docs = %q, want the captured plan markdown", req.DesignDocs)
	}
}

// TestArchitectLocalCallSiteUsesDirectMode is a source-level wiring guard:
// the local exec branch must derive BOTH the permission mode and the denylist
// from the run mode, and must hand runClaudeStream a guarded sink in direct
// mode. The failure this guards is invisible to the compiler (both sides are
// plain values), so we assert against the AST the same way
// TestArchitectRemoteCallSiteForwardsSystemPrompt does for SystemPrompt.
func TestArchitectLocalCallSiteUsesDirectMode(t *testing.T) {
	const srcFile = "wizard_architect.go"
	fset := token.NewFileSet()
	file, err := parser.ParseFile(fset, srcFile, nil, 0)
	if err != nil {
		t.Fatalf("parse %s: %v", srcFile, err)
	}

	found := map[string]bool{}
	ast.Inspect(file, func(n ast.Node) bool {
		kv, ok := n.(*ast.KeyValueExpr)
		if !ok {
			return true
		}
		key, ok := kv.Key.(*ast.Ident)
		if !ok {
			return true
		}
		if id, ok := kv.Value.(*ast.Ident); ok {
			if key.Name == "PermissionMode" && id.Name == "permissionMode" {
				found["permissionMode"] = true
			}
			if key.Name == "DisallowedTools" && id.Name == "disallowedTools" {
				found["disallowedTools"] = true
			}
		}
		return true
	})
	for _, k := range []string{"permissionMode", "disallowedTools"} {
		if !found[k] {
			t.Errorf("execArchitectDesign must pass %s (derived from p.DirectExecute), not a literal", k)
		}
	}
	if !strings.Contains(mustReadFile(t, srcFile), "subTaskSink{jobSink: jobSink{job}, workDir: workDir}") {
		t.Error("direct-execute local run must use the guarded subTaskSink (work-dir + destructive-command guard)")
	}
}

func mustReadFile(t *testing.T, path string) string {
	t.Helper()
	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read %s: %v", path, err)
	}
	return string(b)
}

// TestRunScheduledDesign_ReadsPersistedMode pins that a cron dispatch honours
// the mode the user last chose instead of silently reverting to plan mode.
// RunScheduledDesign itself spawns the exec goroutine (which needs a real
// claude CLI), so the contract is asserted at its source: the persisted column
// must be read and forwarded as skipRoleContext.
func TestRunScheduledDesign_ReadsPersistedMode(t *testing.T) {
	src := mustReadFile(t, "wizard_architect.go")
	i := strings.Index(src, "func (h *WizardHandler) RunScheduledDesign(")
	if i < 0 {
		t.Fatal("RunScheduledDesign not found")
	}
	body := src[i:]
	if end := strings.Index(body, "\n}\n"); end > 0 {
		body = body[:end]
	}
	if !strings.Contains(body, "req.DesignDirectExecute") {
		t.Errorf("RunScheduledDesign must read requirements.design_direct_execute, got:\n%s", body)
	}
	if strings.Contains(body, "baseBranch, false, false)") {
		t.Error("RunScheduledDesign must not hard-code skipRoleContext=false")
	}
}
