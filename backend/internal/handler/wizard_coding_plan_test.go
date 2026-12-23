package handler

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/novaworkbench/backend/internal/llm"
	"github.com/novaworkbench/backend/internal/model"
	"github.com/novaworkbench/backend/internal/store"
)

// planTestHandler builds the minimal WizardHandler decomposePlanIntoSteps
// touches: the LLM gateway and nothing else. Passing a nil LLMConfigProvider
// makes ExtractStepsFromPlan fail fast with "llm not configured", which is
// exactly the degradation the fallback exists for — no network, no CLI, no DB.
func planTestHandler() *WizardHandler {
	return &WizardHandler{llm: llm.New(nil, nil)}
}

func planTestJob() *store.Job {
	return store.NewJobStore(4).Create("req_plan_test")
}

// TestDecomposePlanIntoSteps_FallbackWhenLLMUnconfigured is the load-bearing
// guarantee of the split path: ticking 「拆分并自动派发」 must always produce at
// least one child agent. When the direct HTTP LLM channel is unconfigured
// (base_url / api_key blank — a very common state) step extraction cannot run,
// and stalling the batch at zero children would silently strand the
// requirement. Instead we dispatch one child carrying the whole plan.
func TestDecomposePlanIntoSteps_FallbackWhenLLMUnconfigured(t *testing.T) {
	h := planTestHandler()
	job := planTestJob()
	plan := "# 实施计划\n\n1. 加列\n2. 写 handler\n"
	req := &model.Requirement{Title: "实现编码阶段计划模式拆分子任务"}

	payload, stepsJSON := h.decomposePlanIntoSteps("req_x", plan, req, job)

	if payload == nil {
		t.Fatal("fallback must never return a nil payload")
	}
	if len(payload.Subtasks) != 1 {
		t.Fatalf("expected exactly 1 fallback child, got %d", len(payload.Subtasks))
	}
	if !strings.Contains(payload.Subtasks[0].Prompt, plan) {
		t.Fatalf("fallback child must carry the whole plan, got prompt=%q", payload.Subtasks[0].Prompt)
	}
	if payload.Subtasks[0].Title != req.Title {
		t.Fatalf("fallback child should be titled after the requirement, got %q", payload.Subtasks[0].Title)
	}
	// meta is provenance for a *parsed* step list; there is none here, so the
	// batch row must not claim otherwise.
	if stepsJSON != "" {
		t.Fatalf("fallback must record empty step JSON, got %q", stepsJSON)
	}
	// The operator has to be able to tell a degraded run from a real 1-step
	// plan, so the downgrade is announced on the job stream.
	lines, _, _ := job.Snapshot()
	found := false
	for _, l := range lines {
		if strings.Contains(l.Content, "降级") {
			found = true
		}
	}
	if !found {
		t.Fatal("expected a job log line explaining the downgrade")
	}
}

// TestDecomposePlanIntoSteps_FallbackTitleWithoutRequirement covers the legacy
// quick-start path, which has no requirement row: the child still needs a
// non-empty title because sub_tasks.title feeds the SubTaskCard header.
func TestDecomposePlanIntoSteps_FallbackTitleWithoutRequirement(t *testing.T) {
	h := planTestHandler()
	payload, _ := h.decomposePlanIntoSteps("req_x", "# 计划\n\n1. 做点什么\n", nil, planTestJob())

	if len(payload.Subtasks) != 1 {
		t.Fatalf("expected 1 fallback child, got %d", len(payload.Subtasks))
	}
	if strings.TrimSpace(payload.Subtasks[0].Title) == "" {
		t.Fatal("fallback child title must not be empty")
	}
}

// TestBuildPlanPrompt_FreshSessionCarriesDesign verifies the fresh-session
// branch hand-feeds the stored design doc. That session never joined the
// design conversation, so omitting the doc would leave the planner planning
// against the requirement title alone.
func TestBuildPlanPrompt_FreshSessionCarriesDesign(t *testing.T) {
	h := planTestHandler()
	in := &planSplitInput{
		p:       &codingRunParams{RequirementTitle: "标题", RequirementDesc: "追加说明内容"},
		workDir: "/tmp/wt",
		reqRow:  &model.Requirement{DesignDocs: "## 方案正文 XYZ"},
		// sourceSID empty = fresh session
	}
	got := h.buildPlanPrompt(in)

	if !strings.Contains(got, "## 方案正文 XYZ") {
		t.Fatal("fresh-session prompt must embed requirements.design_docs")
	}
	if !strings.Contains(got, "追加说明内容") {
		t.Fatal("prompt must carry the user's pre-coding note")
	}
	if !strings.Contains(got, "/tmp/wt") {
		t.Fatal("prompt must name the working directory")
	}
	if !strings.Contains(got, "自包含") {
		t.Fatal("prompt must state the self-contained-step rule")
	}
}

// TestBuildPlanPrompt_ForkOmitsDesign is the mirror case: when we fork the
// design session the conversation already holds the design, so re-feeding it
// would just burn context.
func TestBuildPlanPrompt_ForkOmitsDesign(t *testing.T) {
	h := planTestHandler()
	in := &planSplitInput{
		p:         &codingRunParams{RequirementTitle: "标题"},
		workDir:   "/tmp/wt",
		reqRow:    &model.Requirement{DesignDocs: "## 方案正文 XYZ"},
		sourceSID: "sid-design",
		fork:      true,
	}
	got := h.buildPlanPrompt(in)

	if strings.Contains(got, "## 方案正文 XYZ") {
		t.Fatal("forked prompt must not re-feed the design doc")
	}
	if !strings.Contains(got, "基于已完成的需求分析与技术方案") {
		t.Fatal("forked prompt should reference the inherited conversation")
	}
}

// TestBuildPlanPrompt_PrependsCompressionSummary guards the ordering rule: a
// compression summary is ground truth for the run and must lead the prompt, not
// trail it where the model would read it as a fresh instruction.
func TestBuildPlanPrompt_PrependsCompressionSummary(t *testing.T) {
	h := planTestHandler()
	in := &planSplitInput{
		p:       &codingRunParams{RequirementTitle: "标题"},
		workDir: "/tmp/wt",
		reqRow:  &model.Requirement{CodingContextSummary: "之前做了 A 和 B"},
	}
	got := h.buildPlanPrompt(in)

	if !strings.HasPrefix(got, "## 上下文压缩摘要") {
		t.Fatalf("compression summary must lead the prompt, got prefix %q", got[:min(60, len(got))])
	}
}

func min(a, b int) int {
	if a < b {
		return a
	}
	return b
}

// TestSplitBudgetExhausted pins the wall-clock guard that keeps the split
// phase from parking the pipeline for attempts × per-call-timeout once the
// heavy channel timeout was raised from 30s to 5m. The predicate answers one
// question: if the next attempt burns its full per-attempt timeout, would the
// phase blow its total budget?
//
// The first case is the load-bearing one — a fresh phase must still be
// allowed one full attempt, otherwise the guard would degrade a split that
// never even ran.
func TestSplitBudgetExhausted(t *testing.T) {
	cases := []struct {
		name       string
		elapsed    time.Duration
		perAttempt time.Duration
		budget     time.Duration
		want       bool
	}{
		{
			name:       "fresh phase still has room for one full attempt",
			elapsed:    0,
			perAttempt: 5 * time.Minute,
			budget:     10 * time.Minute,
			want:       false,
		},
		{
			name:       "one more full attempt would exceed the budget",
			elapsed:    6 * time.Minute,
			perAttempt: 5 * time.Minute,
			budget:     10 * time.Minute,
			want:       true,
		},
		{
			name:       "budget already spent",
			elapsed:    10 * time.Minute,
			perAttempt: 5 * time.Minute,
			budget:     10 * time.Minute,
			want:       true,
		},
		{
			name:       "short per-attempt timeout leaves plenty of room",
			elapsed:    1 * time.Minute,
			perAttempt: 30 * time.Second,
			budget:     10 * time.Minute,
			want:       false,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := splitBudgetExhausted(tc.elapsed, tc.perAttempt, tc.budget)
			if got != tc.want {
				t.Fatalf("splitBudgetExhausted(%s, %s, %s) = %v, want %v",
					tc.elapsed, tc.perAttempt, tc.budget, got, tc.want)
			}
		})
	}
}

// TestSplitErrHint pins the operator-facing half of the degradation path: a
// timeout-derived reason must carry an actionable hint (which env to raise,
// which escape hatch to use), while a reason the operator cannot act on must
// stay empty so the job stream isn't padded with advice nobody can take.
//
// Budget exhaustion is grouped with the timeout arms on purpose — the attempts
// each burned their full per-call timeout, so it is the most common way a
// degraded split ends and it must carry the same hint.
func TestSplitErrHint(t *testing.T) {
	cases := []struct {
		name         string
		reason       string
		wantNonEmpty bool
		wantContains []string
	}{
		{
			name:         "context deadline exceeded",
			reason:       "llm http: read response: context deadline exceeded",
			wantNonEmpty: true,
			wantContains: []string{"NOVA_LLM_HTTP_HEAVY_TIMEOUT", "🔄 重新拆分"},
		},
		{
			name:         "retry-exhausted wrapper around a timeout",
			reason:       "重试 3 次后仍失败：llm http: read response: context deadline exceeded",
			wantNonEmpty: true,
		},
		{
			name:         "budget exhausted",
			reason:       "步骤解析超过总预算 10m0s（已用 10m0s）",
			wantNonEmpty: true,
		},
		{
			name:         "unconfigured channel is not actionable",
			reason:       "llm not configured: base_url and api_key required",
			wantNonEmpty: false,
		},
		{
			name:         "upstream server error is not actionable",
			reason:       "llm http: status 500: upstream boom",
			wantNonEmpty: false,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := splitErrHint(tc.reason)
			if tc.wantNonEmpty && got == "" {
				t.Fatalf("splitErrHint(%q) = \"\", want an actionable hint", tc.reason)
			}
			if !tc.wantNonEmpty && got != "" {
				t.Fatalf("splitErrHint(%q) = %q, want an empty hint", tc.reason, got)
			}
			for _, want := range tc.wantContains {
				if !strings.Contains(got, want) {
					t.Fatalf("splitErrHint(%q) = %q, want it to contain %q", tc.reason, got, want)
				}
			}
		})
	}
}

// planSplitFakeLLM points the direct HTTP channel at a local test server. It
// implements llm.LLMConfigProvider, so the whole split path (including the
// real request shape) runs without touching the network.
type planSplitFakeLLM struct{ baseURL string }

func (f planSplitFakeLLM) LLMConfig() (string, string, string, error) {
	return f.baseURL, "k", "m", nil
}

// TestDecomposePlanIntoSteps_RetriesTransient404 is the regression test for
// the split that used to die on a single upstream hiccup.
//
// Production shape: a gateway's edge answers 404 for one request it
// mis-routed (nginx's default 404 page), the split treated 404 as terminal,
// and the whole implementation plan collapsed into one coarse sub-task — even
// though the very same client reached the very same URL successfully a minute
// later. 404 is now a transient status: the split retries, and a plan that
// comes back on the next attempt is decomposed normally.
func TestDecomposePlanIntoSteps_RetriesTransient404(t *testing.T) {
	var calls int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if atomic.AddInt32(&calls, 1) == 1 {
			w.Header().Set("Content-Type", "text/html")
			w.WriteHeader(http.StatusNotFound)
			_, _ = w.Write([]byte("<html><head><title>404 Not Found</title></head>" +
				"<body><center><h1>404 Not Found</h1></center><hr><center>nginx</center></body></html>"))
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"choices":[{"message":{"content":` +
			`"{\"subtasks\":[{\"title\":\"步骤一\",\"prompt\":\"做第一步\"},{\"title\":\"步骤二\",\"prompt\":\"做第二步\"}]}"` +
			`}}]}`))
	}))
	defer srv.Close()

	h := &WizardHandler{llm: llm.New(nil, planSplitFakeLLM{baseURL: srv.URL + "/v1"})}
	job := planTestJob()
	payload, stepsJSON := h.decomposePlanIntoSteps("req_x", "# 实施计划\n\n1. 一\n2. 二\n",
		&model.Requirement{Title: "拆分重试"}, job)

	if got := atomic.LoadInt32(&calls); got != 2 {
		t.Fatalf("upstream calls = %d, want 2 (one 404, then one success)", got)
	}
	if payload == nil || len(payload.Subtasks) != 2 {
		t.Fatalf("subtasks = %d, want 2 — a transient 404 must not collapse the split",
			len(payload.Subtasks))
	}
	if stepsJSON == "" {
		t.Error("stepsJSON = \"\", want the raw step JSON kept for provenance")
	}
}

// TestDecomposePlanIntoSteps_FallbackReasonIsReadable pins that a degraded
// split tells the reader WHAT failed instead of pasting the upstream error
// page. The production case dumped nginx's default 404 HTML into the job log,
// which buried the one useful fact — which URL was called.
func TestDecomposePlanIntoSteps_FallbackReasonIsReadable(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/html")
		w.WriteHeader(http.StatusNotFound)
		_, _ = w.Write([]byte("<html><head><title>404 Not Found</title></head>" +
			"<body><center><h1>404 Not Found</h1></center><hr><center>nginx</center></body></html>"))
	}))
	defer srv.Close()

	h := &WizardHandler{llm: llm.New(nil, planSplitFakeLLM{baseURL: srv.URL + "/v1"})}
	job := planTestJob()
	h.decomposePlanIntoSteps("req_x", "# 实施计划\n\n1. 一\n", &model.Requirement{Title: "拆分降级"}, job)

	lines, _, _ := job.Snapshot()
	var joined string
	for _, l := range lines {
		joined += l.Content + "\n"
	}
	if !strings.Contains(joined, "404") {
		t.Errorf("job log = %q, want it to name the status", joined)
	}
	if !strings.Contains(joined, srv.URL+"/v1/chat/completions") {
		t.Errorf("job log = %q, want it to name the URL that was called", joined)
	}
	if strings.Contains(joined, "nginx") || strings.Contains(joined, "<html>") {
		t.Errorf("job log = %q, want the upstream error page dropped", joined)
	}
}
