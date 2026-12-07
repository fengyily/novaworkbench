package handler

import (
	"encoding/json"
	"fmt"
	"net/http"
	"time"

	"github.com/novaworkbench/backend/internal/middleware"
	"github.com/novaworkbench/backend/internal/service"
	"github.com/novaworkbench/backend/internal/store"
)

// maxBoardSnapshotLines caps how much history a tile gets on (re)connect.
// The JobStore keeps a job's whole log in memory; replaying all of it for 50
// jobs would be a multi-MB first frame. 300 lines is enough for a tile to
// look "already in progress" — the live tail continues from there.
const maxBoardSnapshotLines = 300

// boardFinishedWindow is how long a finished job stays in the board's
// "recently finished" strip. The JobStore ring buffer keeps finished jobs
// until newer ones evict them; this window just bounds what we bother
// rendering.
const boardFinishedWindow = 30 * time.Minute

// JobsBoardHandler serves the Jobs board: one JSON list endpoint and ONE
// multiplexed SSE stream that carries the log lines of every job.
//
// The single stream is the whole point — browsers cap HTTP/1.1 at 6
// concurrent connections per origin, so opening one stream per tile would
// stall the 7th tile. Here the connection count is 1 regardless of tile count.
type JobsBoardHandler struct {
	jobs     *store.JobStore
	boardSvc *service.JobBoardService
	aclSvc   *service.ACLService
}

func NewJobsBoardHandler(jobs *store.JobStore, boardSvc *service.JobBoardService, aclSvc *service.ACLService) *JobsBoardHandler {
	return &JobsBoardHandler{jobs: jobs, boardSvc: boardSvc, aclSvc: aclSvc}
}

// ---- wire frames -----------------------------------------------------------

type boardSnapshotJob struct {
	service.JobBoardCard
	Lines     []store.LogLine `json:"lines"`
	Truncated bool            `json:"truncated"`
}

type boardSnapshotFrame struct {
	Type string             `json:"type"`
	Jobs []boardSnapshotJob `json:"jobs"`
}

type boardLineFrame struct {
	Type  string        `json:"type"`
	JobID string        `json:"job_id"`
	Line  store.LogLine `json:"line"`
}

type boardStartedFrame struct {
	Type string           `json:"type"`
	Job  boardSnapshotJob `json:"job"`
}

type boardDoneFrame struct {
	Type       string `json:"type"`
	JobID      string `json:"job_id"`
	Status     string `json:"status"`
	ExitCode   int    `json:"exit_code"`
	ErrorKind  string `json:"error_kind"`
	StartedAt  int64  `json:"started_at"`
	FinishedAt int64  `json:"finished_at"`
	DurationMs int64  `json:"duration_ms"`
}

type boardDroppedFrame struct {
	Type  string `json:"type"`
	JobID string `json:"job_id"`
}

// ---- list ------------------------------------------------------------------

// List returns the board's cards: every running job plus the jobs that
// finished inside boardFinishedWindow. It is the non-streaming counterpart of
// Stream (used for the initial paint / a manual refresh).
func (h *JobsBoardHandler) List(w http.ResponseWriter, r *http.Request) {
	cards, err := h.visibleCards(r)
	if err != nil {
		writeError(w, 500, "INTERNAL", err.Error())
		return
	}
	cutoff := time.Now().Add(-boardFinishedWindow).UnixMilli()
	out := make([]service.JobBoardCard, 0, len(cards))
	for _, c := range cards {
		if c.Status == string(store.JobRunning) || c.FinishedAt >= cutoff {
			out = append(out, c)
		}
	}
	writeJSON(w, 200, map[string]any{"jobs": out})
}

// visibleCards resolves every job in the ring buffer into a card and drops
// the ones the caller may not see. Admins see everything; everyone else only
// sees jobs that resolve to a project they are assigned to (cards that
// resolve to no project — preflight / agent-server / unknown owners — are
// admin-only, since we cannot prove ownership).
func (h *JobsBoardHandler) visibleCards(r *http.Request) ([]service.JobBoardCard, error) {
	cards, err := h.boardSvc.Describe(h.jobs.Summaries())
	if err != nil {
		return nil, err
	}
	u := middleware.CurrentUser(r)
	if u == nil || u.IsAdmin {
		return cards, nil
	}
	allowed, err := h.aclSvc.UserProjectIDs(u.UserID)
	if err != nil {
		return nil, err
	}
	set := make(map[string]bool, len(allowed))
	for _, id := range allowed {
		set[id] = true
	}
	out := make([]service.JobBoardCard, 0, len(cards))
	for _, c := range cards {
		if c.ProjectID != "" && set[c.ProjectID] {
			out = append(out, c)
		}
	}
	return out, nil
}

// ---- stream ----------------------------------------------------------------

// Stream multiplexes every visible job's log into ONE SSE connection.
//
// Frame protocol (all `data: {json}\n\n`, plus a `: ping` comment every
// sseHeartbeatInterval):
//
//	snapshot  — sent once, right after connect; carries each job's card and
//	            the last maxBoardSnapshotLines log lines
//	started   — a job was created after we connected
//	line      — one new log line for job_id
//	job_done  — that job's channel closed (it finished)
//	dropped   — we had to drop lines for job_id (slow client); the tile is
//	            still alive but its log may be incomplete
//
// Reconnect semantics: the client replaces each tile's log wholesale from the
// new snapshot, so no replay de-duplication is needed on either side.
func (h *JobsBoardHandler) Stream(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()

	cards, err := h.visibleCards(r)
	if err != nil {
		writeError(w, 500, "INTERNAL", err.Error())
		return
	}

	rc := http.NewResponseController(w)
	writeSSEHeaders(w)
	w.WriteHeader(http.StatusOK)
	rc.Flush()

	// Subscribe to the hub FIRST so a job created while we build the
	// snapshot is either in the snapshot or announced as `started` — never
	// both, never neither.
	events, cancelEvents := h.jobs.Events().Subscribe()
	defer cancelEvents()

	out := make(chan []byte, 512)
	done := make(chan struct{})
	subs := map[string]<-chan store.LogLine{}
	jobs := map[string]*store.Job{}
	defer func() {
		close(done)
		for id, ch := range subs {
			if j := jobs[id]; j != nil {
				j.Unsubscribe(ch)
			}
		}
	}()

	snapshot := make([]boardSnapshotJob, 0, len(cards))
	for _, card := range cards {
		job, ok := h.jobs.Get(card.JobID)
		if !ok {
			continue
		}
		snapshot = append(snapshot, h.attach(job, card, out, done, subs, jobs))
	}
	h.writeFrame(w, rc, boardSnapshotFrame{Type: "snapshot", Jobs: snapshot})

	ticker := time.NewTicker(sseHeartbeatInterval)
	defer ticker.Stop()

	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			fmt.Fprint(w, ": ping\n\n")
			rc.Flush()
		case frame := <-out:
			h.writeRaw(w, rc, frame)
		case jobID := <-events:
			// A new job appeared. Re-run visibility through the same path as
			// the snapshot so a non-admin never learns about a job they may
			// not see.
			newCards, err := h.visibleCards(r)
			if err != nil {
				continue
			}
			var card *service.JobBoardCard
			for i := range newCards {
				if newCards[i].JobID == jobID {
					card = &newCards[i]
					break
				}
			}
			if card == nil {
				continue
			}
			if _, already := subs[jobID]; already {
				continue
			}
			job, ok := h.jobs.Get(jobID)
			if !ok {
				continue
			}
			sj := h.attach(job, *card, out, done, subs, jobs)
			h.writeFrame(w, rc, boardStartedFrame{Type: "started", Job: sj})
		}
	}
}

// attach subscribes to job, drains the replayed history (keeping only the
// tail for the snapshot) and starts a forwarder goroutine that pumps live
// lines into out. Jobs that are already terminal get no forwarder — the
// snapshot already carries their final status.
func (h *JobsBoardHandler) attach(
	job *store.Job,
	card service.JobBoardCard,
	out chan<- []byte,
	done <-chan struct{},
	subs map[string]<-chan store.LogLine,
	jobs map[string]*store.Job,
) boardSnapshotJob {
	ch, n := job.Subscribe()
	subs[job.ID] = ch
	jobs[job.ID] = job

	// The channel is pre-seeded with the whole history (buffered), so
	// reading exactly n frames never blocks and never eats a live line.
	history := make([]store.LogLine, 0, n)
drain:
	for i := 0; i < n; i++ {
		select {
		case line, ok := <-ch:
			if !ok {
				break drain
			}
			history = append(history, line)
		case <-done:
			break drain
		}
	}

	truncated := false
	if len(history) > maxBoardSnapshotLines {
		history = history[len(history)-maxBoardSnapshotLines:]
		truncated = true
	}
	sj := boardSnapshotJob{JobBoardCard: card, Lines: history, Truncated: truncated}

	if card.Status != string(store.JobRunning) {
		// Already finished: nothing to forward.
		return sj
	}

	go func() {
		for {
			select {
			case <-done:
				return
			case line, ok := <-ch:
				if !ok {
					sum := job.Summary()
					data, _ := json.Marshal(boardDoneFrame{
						Type:       "job_done",
						JobID:      sum.JobID,
						Status:     string(sum.Status),
						ExitCode:   sum.ExitCode,
						ErrorKind:  sum.ErrorKind,
						StartedAt:  sum.StartedAt,
						FinishedAt: sum.FinishedAt,
						DurationMs: sum.FinishedAt - sum.StartedAt,
					})
					select {
					case out <- data:
					case <-done:
					}
					return
				}
				data, err := json.Marshal(boardLineFrame{Type: "line", JobID: job.ID, Line: line})
				if err != nil {
					continue
				}
				select {
				case out <- data:
				default:
					// The client is behind. Dropping beats blocking: the
					// claude child must never stall on a slow browser.
					dropped, _ := json.Marshal(boardDroppedFrame{Type: "dropped", JobID: job.ID})
					select {
					case out <- dropped:
					default:
					}
				}
			}
		}
	}()

	return sj
}

func (h *JobsBoardHandler) writeFrame(w http.ResponseWriter, rc *http.ResponseController, v any) {
	data, err := json.Marshal(v)
	if err != nil {
		return
	}
	h.writeRaw(w, rc, data)
}

func (h *JobsBoardHandler) writeRaw(w http.ResponseWriter, rc *http.ResponseController, data []byte) {
	fmt.Fprintf(w, "data: %s\n\n", data)
	rc.Flush()
}
