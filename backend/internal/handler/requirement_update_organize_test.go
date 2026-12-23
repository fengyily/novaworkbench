package handler

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/novaworkbench/backend/internal/db"
	"github.com/novaworkbench/backend/internal/llm"
	"github.com/novaworkbench/backend/internal/model"
	"github.com/novaworkbench/backend/internal/service"
)

// organizeFakeLLM points the direct HTTP channel at a local test server, so
// the organizer's real request shape runs without touching the network.
type organizeFakeLLM struct{ baseURL string }

func (f organizeFakeLLM) LLMConfig() (string, string, string, error) {
	return f.baseURL, "k", "m", nil
}

// newOrganizeTestHandler builds a RequirementHandler over a throwaway SQLite
// database and the given fake upstream.
func newOrganizeTestHandler(t *testing.T, upstream string) *RequirementHandler {
	t.Helper()
	path := filepath.Join(t.TempDir(), "test.db")
	d, err := db.Init(db.Config{Driver: string(db.SQLite), SQLitePath: path})
	if err != nil {
		t.Fatalf("db init: %v", err)
	}
	t.Cleanup(func() { d.Close(); os.Remove(path) })
	svc := service.NewRequirementService(d, nil)
	return NewRequirementHandler(svc, llm.New(nil, organizeFakeLLM{baseURL: upstream}), nil, nil, nil, nil)
}

// organizeServer answers like the organizer's upstream: one chat completion
// whose content is the {title, markdown} envelope.
func organizeServer(t *testing.T, calls *int) *httptest.Server {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if calls != nil {
			*calls++
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"choices":[{"message":{"content":` +
			`"{\"title\":\"整理后的标题\",\"markdown\":\"## 需求背景\\n整理后的正文\"}"` +
			`}}],"usage":{"prompt_tokens":11,"completion_tokens":7}}`))
	}))
	t.Cleanup(srv.Close)
	return srv
}

// putRequirement issues PUT /api/requirements/{id} and returns the response
// body.
func putRequirement(t *testing.T, h *RequirementHandler, id, body string) map[string]any {
	t.Helper()
	req := httptest.NewRequest(http.MethodPut, "/api/requirements/"+id, strings.NewReader(body))
	req.SetPathValue("id", id)
	rec := httptest.NewRecorder()
	h.Update(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("PUT /api/requirements/%s = %d, body=%s", id, rec.Code, rec.Body.String())
	}
	var env struct {
		Data struct {
			Title       string `json:"title"`
			Description string `json:"description"`
		} `json:"data"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &env); err != nil {
		t.Fatalf("decode response: %v (body=%s)", err, rec.Body.String())
	}
	return map[string]any{"title": env.Data.Title, "description": env.Data.Description}
}

// TestRequirementUpdate_HonorsSkipOrganize is the regression test for the
// dead 「跳过 AI 整理」 toggle.
//
// The create form mints a draft row on mount (so pasted images have an
// owner) and submits it through Update — but Update never ran the organizer,
// so the LLM was not called even with the toggle turned off. Update now
// honors an explicit skip_organize=false.
func TestRequirementUpdate_HonorsSkipOrganize(t *testing.T) {
	calls := 0
	srv := organizeServer(t, &calls)
	h := newOrganizeTestHandler(t, srv.URL+"/v1")

	created, err := h.svc.Create(model.CreateRequirementReq{
		ProjectID: "proj_x", Title: "原始标题", Description: "原始描述", Kind: "requirement",
	})
	if err != nil {
		t.Fatalf("create: %v", err)
	}

	got := putRequirement(t, h, created.ID,
		`{"title":"回退标题","description":"原始描述","priority":"medium","kind":"requirement","skip_organize":false}`)

	if calls != 1 {
		t.Errorf("upstream calls = %d, want 1 — the organizer must run when the caller opts in", calls)
	}
	if got["description"] != "## 需求背景\n整理后的正文" {
		t.Errorf("description = %q, want the organized markdown", got["description"])
	}
	if got["title"] != "整理后的标题" {
		t.Errorf("title = %q, want the distilled title", got["title"])
	}
}

// TestRequirementUpdate_KeepsRawTextWhenOrganizeSkipped pins the two
// "do not touch my text" arms: skip_organize=true (the UI default) and the
// field being absent altogether (the edit form — a manual edit must never be
// rewritten behind the user's back).
func TestRequirementUpdate_KeepsRawTextWhenOrganizeSkipped(t *testing.T) {
	cases := []struct {
		name string
		body string
	}{
		{"skip_organize=true", `{"title":"回退标题","description":"原始描述","priority":"medium","kind":"requirement","skip_organize":true}`},
		{"field absent", `{"title":"回退标题","description":"原始描述","priority":"medium","kind":"requirement"}`},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			calls := 0
			srv := organizeServer(t, &calls)
			h := newOrganizeTestHandler(t, srv.URL+"/v1")

			created, err := h.svc.Create(model.CreateRequirementReq{
				ProjectID: "proj_x", Title: "原始标题", Description: "原始描述", Kind: "requirement",
			})
			if err != nil {
				t.Fatalf("create: %v", err)
			}

			got := putRequirement(t, h, created.ID, tc.body)
			if calls != 0 {
				t.Errorf("upstream calls = %d, want 0 — the text must be stored verbatim", calls)
			}
			if got["description"] != "原始描述" {
				t.Errorf("description = %q, want the raw text", got["description"])
			}
			if got["title"] != "回退标题" {
				t.Errorf("title = %q, want the caller's title", got["title"])
			}
		})
	}
}

// TestRequirementUpdate_OrganizerFailureKeepsRawText pins that an
// unavailable organizer never fails the save — the same posture Create has.
func TestRequirementUpdate_OrganizerFailureKeepsRawText(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusInternalServerError)
		_, _ = w.Write([]byte(`{"error":"boom"}`))
	}))
	defer srv.Close()

	h := newOrganizeTestHandler(t, srv.URL+"/v1")
	created, err := h.svc.Create(model.CreateRequirementReq{
		ProjectID: "proj_x", Title: "原始标题", Description: "原始描述", Kind: "requirement",
	})
	if err != nil {
		t.Fatalf("create: %v", err)
	}

	got := putRequirement(t, h, created.ID,
		`{"title":"回退标题","description":"原始描述","priority":"medium","kind":"requirement","skip_organize":false}`)
	if got["description"] != "原始描述" {
		t.Errorf("description = %q, want the raw text preserved", got["description"])
	}
	if got["title"] != "回退标题" {
		t.Errorf("title = %q, want the caller's title preserved", got["title"])
	}
}
