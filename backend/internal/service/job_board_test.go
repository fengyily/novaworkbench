package service

import (
	"testing"

	"github.com/novaworkbench/backend/internal/store"
)

// A job whose id is recorded on a sub_tasks row must resolve to the sub-task
// title, owner_kind "sub_task" and a link back to its requirement.
func TestJobBoardDescribeResolvesSubTaskTitle(t *testing.T) {
	d := newServiceTestDB(t)
	if _, err := d.Exec(`INSERT INTO projects (id, name, local_path) VALUES ('proj_1', 'Demo', '/tmp/demo')`); err != nil {
		t.Fatalf("seed project: %v", err)
	}
	if _, err := d.Exec(`INSERT INTO requirements (id, project_id, title, description, status)
		VALUES ('req_1', 'proj_1', 'Parent requirement', '', 'coding')`); err != nil {
		t.Fatalf("seed requirement: %v", err)
	}
	if _, err := d.Exec(`INSERT INTO sub_tasks (id, requirement_id, title, prompt, status, job_id)
		VALUES ('st_1', 'req_1', 'Implement the board', '', 'running', 'job_sub')`); err != nil {
		t.Fatalf("seed sub-task: %v", err)
	}

	svc := NewJobBoardService(d)
	cards, err := svc.Describe([]store.JobSummary{
		{JobID: "job_sub", OwnerID: "req_1", Type: "sub_task", Status: store.JobRunning},
	})
	if err != nil {
		t.Fatalf("describe: %v", err)
	}
	if len(cards) != 1 {
		t.Fatalf("expected 1 card, got %d", len(cards))
	}
	c := cards[0]
	if c.OwnerKind != OwnerSubTask {
		t.Fatalf("owner_kind = %q, want sub_task", c.OwnerKind)
	}
	if c.Title != "Implement the board" {
		t.Fatalf("title = %q", c.Title)
	}
	if c.OwnerHref != "/requirements/req_1" {
		t.Fatalf("owner_href = %q", c.OwnerHref)
	}
	if c.ProjectID != "proj_1" {
		t.Fatalf("project_id = %q", c.ProjectID)
	}
}

// The overloaded owner id must resolve through the right table, and an
// unresolvable id must fall back to showing the raw id (never a guess).
func TestJobBoardDescribeResolvesEachOwnerKind(t *testing.T) {
	d := newServiceTestDB(t)
	if _, err := d.Exec(`INSERT INTO projects (id, name, local_path) VALUES ('proj_1', 'Demo', '/tmp/demo')`); err != nil {
		t.Fatalf("seed project: %v", err)
	}
	if _, err := d.Exec(`INSERT INTO requirements (id, project_id, title, description, status)
		VALUES ('req_1', 'proj_1', 'A requirement', '', 'coding')`); err != nil {
		t.Fatalf("seed requirement: %v", err)
	}
	if _, err := d.Exec(`INSERT INTO cross_requirements (id, title, description, status)
		VALUES ('xreq_1', 'A cross requirement', '', 'designing')`); err != nil {
		t.Fatalf("seed cross requirement: %v", err)
	}
	if _, err := d.Exec(`INSERT INTO agent_servers (id, name, host, port, username)
		VALUES ('as_1', 'Build box', '10.0.0.1', 22, 'root')`); err != nil {
		t.Fatalf("seed agent server: %v", err)
	}

	svc := NewJobBoardService(d)
	cards, err := svc.Describe([]store.JobSummary{
		{JobID: "job_req", OwnerID: "req_1", Status: store.JobRunning},
		{JobID: "job_xreq", OwnerID: "xreq_1", Status: store.JobRunning},
		{JobID: "job_proj", OwnerID: "proj_1", Status: store.JobRunning},
		{JobID: "job_as", OwnerID: "as_1", Status: store.JobRunning},
		{JobID: "job_pf", OwnerID: "preflight-go", Status: store.JobRunning},
		{JobID: "job_unknown", OwnerID: "nope_1", Status: store.JobRunning},
	})
	if err != nil {
		t.Fatalf("describe: %v", err)
	}
	want := map[string]struct{ kind, title, href string }{
		"job_req":     {OwnerRequirement, "A requirement", "/requirements/req_1"},
		"job_xreq":    {OwnerCrossRequirement, "A cross requirement", "/cross-requirements/xreq_1"},
		"job_proj":    {OwnerProject, "Demo", "/projects/proj_1"},
		"job_as":      {OwnerAgentServer, "Build box", "/settings/agent-servers"},
		"job_pf":      {OwnerPreflight, "go", "/settings/preflight"},
		"job_unknown": {OwnerUnknown, "nope_1", ""},
	}
	if len(cards) != len(want) {
		t.Fatalf("expected %d cards, got %d", len(want), len(cards))
	}
	for _, c := range cards {
		w, ok := want[c.JobID]
		if !ok {
			t.Fatalf("unexpected card %s", c.JobID)
		}
		if c.OwnerKind != w.kind || c.Title != w.title || c.OwnerHref != w.href {
			t.Fatalf("%s: got (%s, %q, %q) want (%s, %q, %q)",
				c.JobID, c.OwnerKind, c.Title, c.OwnerHref, w.kind, w.title, w.href)
		}
	}
}

func TestJobBoardDescribeEmpty(t *testing.T) {
	d := newServiceTestDB(t)
	svc := NewJobBoardService(d)
	cards, err := svc.Describe(nil)
	if err != nil {
		t.Fatalf("describe: %v", err)
	}
	if len(cards) != 0 {
		t.Fatalf("expected no cards, got %d", len(cards))
	}
}
