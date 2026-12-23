package handler

import (
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"os"
	"strings"
	"time"

	"github.com/novaworkbench/backend/internal/service"
)

type SettingHandler struct {
	svc *service.SettingService
}

func NewSettingHandler(svc *service.SettingService) *SettingHandler {
	return &SettingHandler{svc: svc}
}

// LLMConfigResponse is the API shape for the direct HTTP LLM channel
// configuration (OpenAI-compatible, e.g. DeepSeek). The API key is never
// returned in full — only a masked preview + whether one is set.
type LLMConfigResponse struct {
	BaseURL       string `json:"base_url"`
	APIKeySet     bool   `json:"api_key_set"`
	APIKeyPreview string `json:"api_key_preview"`
	Model         string `json:"model"`
	// Verified reports whether the CURRENT stored config is exactly the one
	// that passed the last "测试连接". It is informational only — an unverified
	// channel is never blocked from serving real calls.
	Verified bool `json:"verified"`
	// LastTest is the most recent probe result (null when never tested).
	LastTest *service.LLMTestResult `json:"last_test"`
}

// llmResponse assembles the masked config + verification state. Shared by
// GetLLM and UpdateLLM so both answer with the same shape.
func (h *SettingHandler) llmResponse() (LLMConfigResponse, error) {
	baseURL, apiKey, model, err := h.svc.LLMConfig()
	if err != nil {
		return LLMConfigResponse{}, err
	}
	verified, last, err := h.svc.LLMVerified()
	if err != nil {
		return LLMConfigResponse{}, err
	}
	return LLMConfigResponse{
		BaseURL:       baseURL,
		APIKeySet:     apiKey != "",
		APIKeyPreview: service.MaskToken(apiKey),
		Model:         model,
		Verified:      verified,
		LastTest:      last,
	}, nil
}

// GetLLM returns the current direct LLM channel configuration (key masked).
func (h *SettingHandler) GetLLM(w http.ResponseWriter, r *http.Request) {
	resp, err := h.llmResponse()
	if err != nil {
		writeError(w, 500, "INTERNAL", err.Error())
		return
	}
	writeJSON(w, 200, resp)
}

// TestLLM probes the direct LLM channel with ONE real chat completion — the
// same code path every business call takes — so "测试通过" genuinely means
// "调用可用".
//
// The body is optional and may carry UNSAVED form values (base_url / model /
// api_key) to test before saving. An empty api_key means "use the stored
// secret", so the page never has to know it — but only for the STORED base
// URL: a different base_url requires an explicitly typed key
// (LLM_API_KEY_REQUIRED), so this route can never be used to hand the stored
// key to an arbitrary address.
func (h *SettingHandler) TestLLM(w http.ResponseWriter, r *http.Request) {
	var req struct {
		BaseURL string `json:"base_url"`
		APIKey  string `json:"api_key"`
		Model   string `json:"model"`
	}
	// An empty body is valid (test the stored config); only malformed JSON is rejected.
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil && !errors.Is(err, io.EOF) {
		writeError(w, 400, "INVALID", "Invalid JSON: "+err.Error())
		return
	}

	res, err := h.svc.TestLLMChannel(req.BaseURL, req.APIKey, req.Model)
	if err == nil {
		writeJSON(w, 200, res)
		return
	}

	var te *service.LLMTestError
	if !errors.As(err, &te) {
		writeError(w, 500, "INTERNAL", err.Error())
		return
	}
	// mapServiceErr owns the HTTP status (prefix convention); the envelope code
	// keeps the specific code because mapServiceErr collapses several LLM_*
	// prefixes into "LLM_PROBE_FAILED" and the UI shows the real one.
	status, _ := mapServiceErr(err)
	if te.Suggestion != "" {
		writeErrorSuggestion(w, status, te.Code, te.Message, te.Suggestion)
		return
	}
	writeError(w, status, te.Code, te.Message)
}

// GitSyncConfigResponse is the API shape for the architect-design stage's hard
// sync timeout. Mirrors service.SettingService.GitSyncTimeout (which clamps the
// persisted integer to [10, 600] seconds; default 60 when missing/invalid).
// The handler re-reads after write so the response reflects the persisted
// (clamped) state — same pattern as SubTaskConfigResponse.
type GitSyncConfigResponse struct {
	TimeoutSeconds int `json:"timeout_seconds"`
}

// GetGitSyncConfig returns the current git-sync timeout in seconds.
func (h *SettingHandler) GetGitSyncConfig(w http.ResponseWriter, r *http.Request) {
	dur, err := h.svc.GitSyncTimeout()
	if err != nil {
		writeError(w, 500, "INTERNAL", err.Error())
		return
	}
	writeJSON(w, 200, GitSyncConfigResponse{TimeoutSeconds: int(dur / time.Second)})
}

// UpdateGitSyncConfig persists the git-sync timeout. Clamping (to [10, 600])
// happens inside SetGitSyncTimeout so a bad payload can never be written in a
// shape the dispatch loops would have to defend against on every read.
// Nothing else happens on write: the wizard re-reads the value at design-
// stage entry, which is what makes the change hot without wiring the wizard
// to this service.
func (h *SettingHandler) UpdateGitSyncConfig(w http.ResponseWriter, r *http.Request) {
	var req struct {
		TimeoutSeconds int `json:"timeout_seconds"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeError(w, 400, "INVALID", "Invalid JSON: "+err.Error())
		return
	}
	if err := h.svc.SetGitSyncTimeout(req.TimeoutSeconds); err != nil {
		writeError(w, 500, "INTERNAL", err.Error())
		return
	}
	// Re-read so the response reflects the persisted (clamped) state.
	dur, err := h.svc.GitSyncTimeout()
	if err != nil {
		writeError(w, 500, "INTERNAL", err.Error())
		return
	}
	writeJSON(w, 200, GitSyncConfigResponse{TimeoutSeconds: int(dur / time.Second)})
}

// SubTaskConfigResponse is the API shape for the sub-task execution policy:
// per-project concurrency + automatic failure retry. Mirrors the three
// settings keys one-for-one (see service.SettingService.SubTaskConfig).
type SubTaskConfigResponse struct {
	// Concurrency is how many sub-tasks ONE project may run at the same
	// time. Different projects still run in parallel — this is the "从项目的
	// 角度排队" knob, not a process-wide cap (that stays on env
	// NOVA_SUBTASK_CONCURRENCY).
	Concurrency int `json:"concurrency"`
	// AutoRetry turns automatic re-dispatch of failed auto-orchestrated
	// children on. Default false: recovery is a manual action.
	AutoRetry bool `json:"auto_retry"`
	// RetryMax caps automatic re-arms per child.
	RetryMax int `json:"retry_max"`
}

// GetSubTaskConfig returns the current sub-task execution policy.
func (h *SettingHandler) GetSubTaskConfig(w http.ResponseWriter, r *http.Request) {
	concurrency, autoRetry, retryMax, err := h.svc.SubTaskConfig()
	if err != nil {
		writeError(w, 500, "INTERNAL", err.Error())
		return
	}
	writeJSON(w, 200, SubTaskConfigResponse{Concurrency: concurrency, AutoRetry: autoRetry, RetryMax: retryMax})
}

// UpdateSubTaskConfig persists the sub-task execution policy. The write only
// touches the settings table — the orchestration tick and SubTaskRunner.Run
// re-read it on their next pass (≤10s for the tick), so the new values take
// effect without a restart and without this handler holding a reference to the
// ProjectLimiter.
func (h *SettingHandler) UpdateSubTaskConfig(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Concurrency int  `json:"concurrency"`
		AutoRetry   bool `json:"auto_retry"`
		RetryMax    int  `json:"retry_max"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeError(w, 400, "INVALID", "Invalid JSON: "+err.Error())
		return
	}
	if req.Concurrency < 1 {
		writeError(w, 400, "INVALID", "concurrency 必须 ≥ 1")
		return
	}
	if req.RetryMax < 0 {
		writeError(w, 400, "INVALID", "retry_max 不能为负数")
		return
	}
	if err := h.svc.SetSubTaskConfig(req.Concurrency, req.AutoRetry, req.RetryMax); err != nil {
		writeError(w, 500, "INTERNAL", err.Error())
		return
	}
	// Re-read so the response reflects the persisted (clamped) state.
	concurrency, autoRetry, retryMax, err := h.svc.SubTaskConfig()
	if err != nil {
		writeError(w, 500, "INTERNAL", err.Error())
		return
	}
	writeJSON(w, 200, SubTaskConfigResponse{Concurrency: concurrency, AutoRetry: autoRetry, RetryMax: retryMax})
}

// CodingRecoveryResponse is the API shape for the coding stage's recovery
// policy.
//
// The claude CLI aborts a turn whose reply exceeds the model's per-response
// output budget. The platform recovers by resuming the same session with a
// "write in small pieces" constraint; OutputLimitAutoResume caps how many
// times that resume may happen (0 = never resume, only label the failure).
type CodingRecoveryResponse struct {
	// OutputLimitAutoResume is the maximum number of automatic resumes after
	// an output-limit abort. Clamped to [0, 3]; the shipped default is 1.
	OutputLimitAutoResume int `json:"output_limit_auto_resume"`
}

// GetCodingRecoveryConfig returns the coding stage's recovery policy.
// GET /api/settings/coding-recovery
func (h *SettingHandler) GetCodingRecoveryConfig(w http.ResponseWriter, r *http.Request) {
	n, err := h.svc.OutputLimitAutoResume()
	if err != nil {
		writeError(w, 500, "INTERNAL", err.Error())
		return
	}
	writeJSON(w, 200, CodingRecoveryResponse{OutputLimitAutoResume: n})
}

// UpdateCodingRecoveryConfig persists the coding stage's recovery policy.
// The write only touches the settings table — the coding stage re-reads the
// budget before every run, so the new value takes effect on the next run
// without a restart.
func (h *SettingHandler) UpdateCodingRecoveryConfig(w http.ResponseWriter, r *http.Request) {
	var req struct {
		OutputLimitAutoResume *int `json:"output_limit_auto_resume"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeError(w, 400, "INVALID", "Invalid JSON: "+err.Error())
		return
	}
	if req.OutputLimitAutoResume == nil {
		writeError(w, 400, "INVALID", "output_limit_auto_resume 不能为空")
		return
	}
	n := *req.OutputLimitAutoResume
	if n < 0 || n > 3 {
		writeError(w, 400, "INVALID", "output_limit_auto_resume 必须在 0..3 之间（0 = 关闭自动续跑）")
		return
	}
	if err := h.svc.SetOutputLimitAutoResume(n); err != nil {
		writeError(w, 500, "INTERNAL", err.Error())
		return
	}
	// Re-read so the response reflects the persisted (clamped) state.
	stored, err := h.svc.OutputLimitAutoResume()
	if err != nil {
		writeError(w, 500, "INTERNAL", err.Error())
		return
	}
	writeJSON(w, 200, CodingRecoveryResponse{OutputLimitAutoResume: stored})
}

// ClaudeDocInjectionResponse is the API shape for the project-level
// CLAUDE.md injection policy.
//
// It is the rollback surface for the native channel: an operator whose runs
// misbehave flips inject_mode to "prompt" and the previous behaviour comes
// back without a redeploy.
type ClaudeDocInjectionResponse struct {
	// InjectMode is "native" (the Claude CLI's own project-memory channel) or
	// "prompt" (the document is spliced into the user prompt).
	InjectMode string `json:"inject_mode"`
	// ExcludeRepoDoc keeps the repository's own CLAUDE.md / AGENTS.md out of
	// the CLI's load set, so the managed copy is the only project document.
	ExcludeRepoDoc bool `json:"exclude_repo_doc"`
	// SystemPromptMode is "replace" (persona replaces the CLI's default
	// system prompt) or "append" (persona is added to it).
	SystemPromptMode string `json:"system_prompt_mode"`
}

// GetClaudeDocInjection returns the project-level CLAUDE.md injection policy.
func (h *SettingHandler) GetClaudeDocInjection(w http.ResponseWriter, r *http.Request) {
	cfg, err := h.svc.ClaudeDocInjectionConfig()
	if err != nil {
		writeError(w, 500, "INTERNAL", err.Error())
		return
	}
	writeJSON(w, 200, ClaudeDocInjectionResponse{
		InjectMode:       cfg.InjectMode,
		ExcludeRepoDoc:   cfg.ExcludeRepoDoc,
		SystemPromptMode: cfg.SystemPromptMode,
	})
}

// UpdateClaudeDocInjection persists the project-level CLAUDE.md injection
// policy.
//
// The write only touches the settings table — every stage re-reads the
// policy when it resolves the injection, so the new values take effect on
// the next run without a restart.
func (h *SettingHandler) UpdateClaudeDocInjection(w http.ResponseWriter, r *http.Request) {
	var req ClaudeDocInjectionResponse
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeError(w, 400, "INVALID", "Invalid JSON: "+err.Error())
		return
	}
	switch req.InjectMode {
	case service.ClaudeDocInjectModeNative, service.ClaudeDocInjectModePrompt:
	default:
		writeError(w, 400, "INVALID", "inject_mode 必须是 native 或 prompt")
		return
	}
	switch req.SystemPromptMode {
	case service.ClaudeDocSystemPromptAppend, service.ClaudeDocSystemPromptReplace:
	default:
		writeError(w, 400, "INVALID", "system_prompt_mode 必须是 append 或 replace")
		return
	}
	if err := h.svc.SetClaudeDocInjectionConfig(service.ClaudeDocInjectionConfig{
		InjectMode:       req.InjectMode,
		ExcludeRepoDoc:   req.ExcludeRepoDoc,
		SystemPromptMode: req.SystemPromptMode,
	}); err != nil {
		writeError(w, 500, "INTERNAL", err.Error())
		return
	}
	// Re-read so the response reflects the persisted state.
	cfg, err := h.svc.ClaudeDocInjectionConfig()
	if err != nil {
		writeError(w, 500, "INTERNAL", err.Error())
		return
	}
	writeJSON(w, 200, ClaudeDocInjectionResponse{
		InjectMode:       cfg.InjectMode,
		ExcludeRepoDoc:   cfg.ExcludeRepoDoc,
		SystemPromptMode: cfg.SystemPromptMode,
	})
}

// OrchestrationConfigResponse is the API shape for the orchestration
// behaviour settings — currently only the auto-summary toggle. Mirrors
// service.SettingService.AutoSummaryEnabled. The handler re-reads after
// write so the response reflects the persisted state — same pattern as
// the LLM / sub-task / git-sync handlers.
type OrchestrationConfigResponse struct {
	// AutoSummary controls whether an orchestration batch flips to
	// "summarizing" automatically once every child is terminal. Default
	// false: the batch stops at the new "awaiting_summary" state and
	// waits for the user to click "📝 生成汇总" in the sub-task panel.
	AutoSummary bool `json:"auto_summary"`
}

// GetOrchestration returns the current orchestration behaviour settings.
func (h *SettingHandler) GetOrchestration(w http.ResponseWriter, r *http.Request) {
	enabled, err := h.svc.AutoSummaryEnabled()
	if err != nil {
		writeError(w, 500, "INTERNAL", err.Error())
		return
	}
	writeJSON(w, 200, OrchestrationConfigResponse{AutoSummary: enabled})
}

// UpdateOrchestration persists the orchestration.auto_summary flag. The
// write only touches the settings table — the orchestration tick re-reads
// the value at the top of every loop, so the new value takes effect within
// ≤10s without a restart and without this handler holding a reference to
// the queue.
func (h *SettingHandler) UpdateOrchestration(w http.ResponseWriter, r *http.Request) {
	var req struct {
		AutoSummary bool `json:"auto_summary"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeError(w, 400, "INVALID", "Invalid JSON: "+err.Error())
		return
	}
	if err := h.svc.SetAutoSummary(req.AutoSummary); err != nil {
		writeError(w, 500, "INTERNAL", err.Error())
		return
	}
	// Re-read so the response reflects the persisted state.
	enabled, err := h.svc.AutoSummaryEnabled()
	if err != nil {
		writeError(w, 500, "INTERNAL", err.Error())
		return
	}
	writeJSON(w, 200, OrchestrationConfigResponse{AutoSummary: enabled})
}

// UpdateLLM upserts the direct LLM channel configuration. An empty api_key
// means "keep the existing secret" (so base-URL/model-only edits don't wipe
// the key); set clear_api_key=true to explicitly remove the stored key.
func (h *SettingHandler) UpdateLLM(w http.ResponseWriter, r *http.Request) {
	var req struct {
		BaseURL     string `json:"base_url"`
		APIKey      string `json:"api_key"`
		Model       string `json:"model"`
		ClearAPIKey bool   `json:"clear_api_key"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeError(w, 400, "INVALID", "Invalid JSON: "+err.Error())
		return
	}
	if req.ClearAPIKey {
		if err := h.svc.ClearLLMAPIKey(); err != nil {
			writeError(w, 500, "INTERNAL", err.Error())
			return
		}
	} else if err := h.svc.SetLLMConfig(req.BaseURL, req.APIKey, req.Model); err != nil {
		writeError(w, 500, "INTERNAL", err.Error())
		return
	}
	// Re-read so the response reflects the persisted state (key still masked)
	// and the fresh verification state — saving a changed config makes the
	// previous passing test stale, which the fingerprint comparison detects.
	resp, err := h.llmResponse()
	if err != nil {
		writeError(w, 500, "INTERNAL", err.Error())
		return
	}
	writeJSON(w, 200, resp)
}

// AgentWorktreeResponse is the API shape for the Agent Server work root.
// Effective is what the backend actually uses (env > saved > default);
// EnvOverride tells the UI the saved value is shadowed by NOVA_AGENT_WORKTREE_ROOT.
type AgentWorktreeResponse struct {
	WorktreeRoot string `json:"worktree_root"`
	Effective    string `json:"effective"`
	Default      string `json:"default"`
	EnvOverride  bool   `json:"env_override"`
}

func (h *SettingHandler) agentWorktreeResponse() (AgentWorktreeResponse, error) {
	saved, err := h.svc.Get(service.SettingAgentWorktreeRoot)
	return AgentWorktreeResponse{
		WorktreeRoot: saved,
		Effective:    agentWorktreeRoot(),
		Default:      defaultAgentWorktreeRoot,
		EnvOverride:  strings.TrimSpace(os.Getenv("NOVA_AGENT_WORKTREE_ROOT")) != "",
	}, err
}

// GetAgentWorktree returns the Agent Server remote work root configuration.
func (h *SettingHandler) GetAgentWorktree(w http.ResponseWriter, r *http.Request) {
	resp, err := h.agentWorktreeResponse()
	if err != nil {
		writeError(w, 500, "INTERNAL", err.Error())
		return
	}
	writeJSON(w, 200, resp)
}

// UpdateAgentWorktree persists the GLOBAL default work root and applies it
// in-process. Servers with their own agent_servers.worktree_root ignore this
// value (see agentWorktreeRootFor); it remains the fallback for servers that
// leave the per-server field empty. Remote workers pick it up automatically:
// ensureRemoteWorkerReady compares the value the worker reports on /v1/health
// with the resolved per-server root before each run and relaunches the worker
// with the new env when they differ.
func (h *SettingHandler) UpdateAgentWorktree(w http.ResponseWriter, r *http.Request) {
	var req struct {
		WorktreeRoot string `json:"worktree_root"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeError(w, 400, "INVALID", "Invalid JSON: "+err.Error())
		return
	}
	root, err := NormalizeAgentWorktreeRoot(req.WorktreeRoot)
	if err != nil {
		writeError(w, 400, "INVALID", err.Error())
		return
	}
	if err := h.svc.Set(service.SettingAgentWorktreeRoot, root); err != nil {
		writeError(w, 500, "INTERNAL", err.Error())
		return
	}
	SetAgentWorktreeRootSetting(root)
	resp, err := h.agentWorktreeResponse()
	if err != nil {
		writeError(w, 500, "INTERNAL", err.Error())
		return
	}
	writeJSON(w, 200, resp)
}

// EffortConfigResponse is the API shape for the reasoning-effort policy
// (claude CLI --effort): the master switch plus one default tier per
// pipeline stage. Mirrors service.SettingService.EffortConfig one-for-one.
type EffortConfigResponse struct {
	// Enabled turns --effort emission on for every run. false = no run
	// emits the flag (the CLI keeps its own default).
	Enabled bool `json:"enabled"`
	// Design is the default tier for the design stage (方案设计).
	Design string `json:"design"`
	// Coding is the default tier for the coding stage (开发实现).
	Coding string `json:"coding"`
	// Commit is the default tier for the commit stage (提交推送).
	Commit string `json:"commit"`
	// Other is the default tier for every remaining run (分析 / Review /
	// 答疑 / 压缩 / Wiki / 周报).
	Other string `json:"other"`
}

// GetEffortConfig returns the current reasoning-effort policy.
// GET /api/settings/effort
func (h *SettingHandler) GetEffortConfig(w http.ResponseWriter, r *http.Request) {
	cfg, err := h.svc.EffortConfig()
	if err != nil {
		writeError(w, 500, "INTERNAL", err.Error())
		return
	}
	writeJSON(w, 200, effortConfigResponse(cfg))
}

// UpdateEffortConfig persists the reasoning-effort policy. The write only
// touches the settings table — every claude run re-reads it through
// llm.Gateway.ResolveEffort, so the new values take effect on the next run
// without a restart.
//
// Tiers are validated at the service boundary (service.SettingService
// .SetEffortConfig): an unknown tier falls back to the shipped default
// rather than being persisted in a shape the run sites would have to defend
// against.
func (h *SettingHandler) UpdateEffortConfig(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Enabled *bool   `json:"enabled"`
		Design  *string `json:"design"`
		Coding  *string `json:"coding"`
		Commit  *string `json:"commit"`
		Other   *string `json:"other"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeError(w, 400, "INVALID", "Invalid JSON: "+err.Error())
		return
	}
	cfg, err := h.svc.EffortConfig()
	if err != nil {
		writeError(w, 500, "INTERNAL", err.Error())
		return
	}
	if req.Enabled != nil {
		cfg.Enabled = *req.Enabled
	}
	if req.Design != nil {
		cfg.Design = *req.Design
	}
	if req.Coding != nil {
		cfg.Coding = *req.Coding
	}
	if req.Commit != nil {
		cfg.Commit = *req.Commit
	}
	if req.Other != nil {
		cfg.Other = *req.Other
	}
	if err := h.svc.SetEffortConfig(cfg); err != nil {
		writeError(w, 500, "INTERNAL", err.Error())
		return
	}
	// Re-read so the response reflects the persisted (validated) state.
	stored, err := h.svc.EffortConfig()
	if err != nil {
		writeError(w, 500, "INTERNAL", err.Error())
		return
	}
	writeJSON(w, 200, effortConfigResponse(stored))
}

func effortConfigResponse(cfg service.EffortConfig) EffortConfigResponse {
	return EffortConfigResponse{
		Enabled: cfg.Enabled,
		Design:  cfg.Design,
		Coding:  cfg.Coding,
		Commit:  cfg.Commit,
		Other:   cfg.Other,
	}
}
