package service

import (
	"strings"

	"github.com/novaworkbench/backend/internal/db"
	"github.com/novaworkbench/backend/internal/store"
)

// JobBoardService turns JobStore metadata into display cards for the Jobs
// board.
//
// The Job struct has no title and its RequirementID field is semantically
// overloaded (requirement id / project id / cross-requirement id / agent
// server id / "preflight-<key>" depending on which of the ~40 producers
// created the job). Rather than touching every producer, titles are resolved
// at READ time with one batched IN query per table — 50 jobs still cost 5
// queries, and a rename shows up immediately.
type JobBoardService struct{ db *db.DB }

func NewJobBoardService(database *db.DB) *JobBoardService {
	return &JobBoardService{db: database}
}

// JobBoardCard is the wire shape of one tile on the board.
type JobBoardCard struct {
	JobID      string `json:"job_id"`
	Type       string `json:"type"`
	Status     string `json:"status"`
	Model      string `json:"model"`
	Effort     string `json:"effort"`
	ErrorKind  string `json:"error_kind,omitempty"`
	Title      string `json:"title"`
	OwnerKind  string `json:"owner_kind"`
	OwnerID    string `json:"owner_id"`
	OwnerHref  string `json:"owner_href"`
	ProjectID  string `json:"project_id"`
	StartedAt  int64  `json:"started_at"`
	FinishedAt int64  `json:"finished_at"`
	DurationMs int64  `json:"duration_ms"`
	LogCount   int    `json:"log_count"`
}

// Owner kinds. "unknown" means none of the lookup tables matched — the card
// then shows the raw owner id as its title rather than guessing.
const (
	OwnerSubTask          = "sub_task"
	OwnerRequirement      = "requirement"
	OwnerCrossRequirement = "cross_requirement"
	OwnerProject          = "project"
	OwnerAgentServer      = "agent_server"
	OwnerPreflight        = "preflight"
	OwnerUnknown          = "unknown"
)

// preflightOwnerPrefix is the synthetic owner id used by the preflight
// handler ("preflight-<dependency key>").
const preflightOwnerPrefix = "preflight-"

// Describe resolves titles / ownership for every summary, in one batched
// query per table. The order of resolution matters and follows the plan:
//
//	sub_tasks.job_id → requirements.id → cross_requirements.id →
//	projects.id → agent_servers.id → "preflight-" prefix → raw id.
func (s *JobBoardService) Describe(summaries []store.JobSummary) ([]JobBoardCard, error) {
	out := make([]JobBoardCard, 0, len(summaries))
	if len(summaries) == 0 {
		return out, nil
	}

	jobIDs := make([]string, 0, len(summaries))
	ownerIDs := make([]string, 0, len(summaries))
	seen := map[string]bool{}
	for _, sum := range summaries {
		if sum.JobID != "" && !seen["j:"+sum.JobID] {
			seen["j:"+sum.JobID] = true
			jobIDs = append(jobIDs, sum.JobID)
		}
		if sum.OwnerID != "" && !seen["o:"+sum.OwnerID] {
			seen["o:"+sum.OwnerID] = true
			ownerIDs = append(ownerIDs, sum.OwnerID)
		}
	}

	type subTaskInfo struct {
		title         string
		requirementID string
	}
	subTasks := map[string]subTaskInfo{}
	if len(jobIDs) > 0 {
		rows, err := s.db.Query(
			`SELECT job_id, title, requirement_id FROM sub_tasks WHERE job_id IN (`+placeholders(len(jobIDs))+`)`,
			toArgs(jobIDs)...,
		)
		if err != nil {
			return nil, err
		}
		for rows.Next() {
			var jobID, title, reqID string
			if err := rows.Scan(&jobID, &title, &reqID); err != nil {
				rows.Close()
				return nil, err
			}
			subTasks[jobID] = subTaskInfo{title: title, requirementID: reqID}
		}
		rows.Close()
	}

	// Requirements are needed both for owner ids and for the requirement a
	// sub-task belongs to (which is where the project id comes from).
	reqIDs := make([]string, 0, len(ownerIDs))
	reqIDs = append(reqIDs, ownerIDs...)
	for _, st := range subTasks {
		if st.requirementID != "" && !seen["o:"+st.requirementID] {
			seen["o:"+st.requirementID] = true
			reqIDs = append(reqIDs, st.requirementID)
		}
	}

	type reqInfo struct {
		title     string
		projectID string
	}
	reqs := map[string]reqInfo{}
	if len(reqIDs) > 0 {
		rows, err := s.db.Query(
			`SELECT id, title, project_id FROM requirements WHERE id IN (`+placeholders(len(reqIDs))+`)`,
			toArgs(reqIDs)...,
		)
		if err != nil {
			return nil, err
		}
		for rows.Next() {
			var id, title, projectID string
			if err := rows.Scan(&id, &title, &projectID); err != nil {
				rows.Close()
				return nil, err
			}
			reqs[id] = reqInfo{title: title, projectID: projectID}
		}
		rows.Close()
	}

	crossTitles := map[string]string{}
	if len(ownerIDs) > 0 {
		rows, err := s.db.Query(
			`SELECT id, title FROM cross_requirements WHERE id IN (`+placeholders(len(ownerIDs))+`)`,
			toArgs(ownerIDs)...,
		)
		if err != nil {
			return nil, err
		}
		for rows.Next() {
			var id, title string
			if err := rows.Scan(&id, &title); err != nil {
				rows.Close()
				return nil, err
			}
			crossTitles[id] = title
		}
		rows.Close()
	}

	projectNames := map[string]string{}
	if len(ownerIDs) > 0 {
		rows, err := s.db.Query(
			`SELECT id, name FROM projects WHERE id IN (`+placeholders(len(ownerIDs))+`)`,
			toArgs(ownerIDs)...,
		)
		if err != nil {
			return nil, err
		}
		for rows.Next() {
			var id, name string
			if err := rows.Scan(&id, &name); err != nil {
				rows.Close()
				return nil, err
			}
			projectNames[id] = name
		}
		rows.Close()
	}

	serverNames := map[string]string{}
	if len(ownerIDs) > 0 {
		rows, err := s.db.Query(
			`SELECT id, name FROM agent_servers WHERE id IN (`+placeholders(len(ownerIDs))+`)`,
			toArgs(ownerIDs)...,
		)
		if err != nil {
			return nil, err
		}
		for rows.Next() {
			var id, name string
			if err := rows.Scan(&id, &name); err != nil {
				rows.Close()
				return nil, err
			}
			serverNames[id] = name
		}
		rows.Close()
	}

	for _, sum := range summaries {
		card := JobBoardCard{
			JobID:      sum.JobID,
			Type:       sum.Type,
			Status:     string(sum.Status),
			Model:      sum.Model,
			Effort:     sum.Effort,
			ErrorKind:  sum.ErrorKind,
			OwnerID:    sum.OwnerID,
			StartedAt:  sum.StartedAt,
			FinishedAt: sum.FinishedAt,
			LogCount:   sum.LogCount,
			Title:      sum.OwnerID,
			OwnerKind:  OwnerUnknown,
		}
		if sum.FinishedAt > 0 && sum.StartedAt > 0 {
			card.DurationMs = sum.FinishedAt - sum.StartedAt
		}

		switch {
		case subTasks[sum.JobID].title != "" || subTasks[sum.JobID].requirementID != "":
			st := subTasks[sum.JobID]
			card.OwnerKind = OwnerSubTask
			if st.title != "" {
				card.Title = st.title
			}
			if r, ok := reqs[st.requirementID]; ok {
				card.ProjectID = r.projectID
				if card.Title == "" || card.Title == sum.OwnerID {
					card.Title = r.title
				}
			}
			if st.requirementID != "" {
				card.OwnerHref = "/requirements/" + st.requirementID
			}
		case reqs[sum.OwnerID].title != "" || reqs[sum.OwnerID].projectID != "":
			r := reqs[sum.OwnerID]
			card.OwnerKind = OwnerRequirement
			if r.title != "" {
				card.Title = r.title
			}
			card.ProjectID = r.projectID
			card.OwnerHref = "/requirements/" + sum.OwnerID
		case crossTitles[sum.OwnerID] != "":
			card.OwnerKind = OwnerCrossRequirement
			card.Title = crossTitles[sum.OwnerID]
			card.OwnerHref = "/cross-requirements/" + sum.OwnerID
		case projectNames[sum.OwnerID] != "":
			card.OwnerKind = OwnerProject
			card.Title = projectNames[sum.OwnerID]
			card.ProjectID = sum.OwnerID
			card.OwnerHref = "/projects/" + sum.OwnerID
		case serverNames[sum.OwnerID] != "":
			card.OwnerKind = OwnerAgentServer
			card.Title = serverNames[sum.OwnerID]
			card.OwnerHref = "/settings/agent-servers"
		case strings.HasPrefix(sum.OwnerID, preflightOwnerPrefix):
			card.OwnerKind = OwnerPreflight
			card.Title = strings.TrimPrefix(sum.OwnerID, preflightOwnerPrefix)
			card.OwnerHref = "/settings/preflight"
		}
		if card.Title == "" {
			card.Title = sum.OwnerID
		}
		out = append(out, card)
	}
	return out, nil
}

// placeholders renders "?,?,?" for an IN clause of n values.
func placeholders(n int) string {
	if n <= 0 {
		return "NULL"
	}
	return strings.TrimSuffix(strings.Repeat("?,", n), ",")
}

// toArgs widens a []string into the []any the driver wants.
func toArgs(ids []string) []any {
	args := make([]any, 0, len(ids))
	for _, id := range ids {
		args = append(args, id)
	}
	return args
}
