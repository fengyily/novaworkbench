package handler

import (
	"bufio"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/novaworkbench/backend/internal/db"
	"github.com/novaworkbench/backend/internal/service"
	"github.com/novaworkbench/backend/internal/store"
)

func newJobsBoardTestHandler(t *testing.T) (*JobsBoardHandler, *store.JobStore) {
	t.Helper()
	path := filepath.Join(t.TempDir(), "test.db")
	d, err := db.Init(db.Config{Driver: string(db.SQLite), SQLitePath: path})
	if err != nil {
		t.Fatalf("db init: %v", err)
	}
	t.Cleanup(func() { d.Close(); os.Remove(path) })

	jobs := store.NewJobStore(10)
	return NewJobsBoardHandler(jobs, service.NewJobBoardService(d), service.NewACLService(d)), jobs
}

// frameReader turns an SSE body into a channel of decoded JSON frames.
func frameReader(t *testing.T, body *bufio.Reader) <-chan map[string]any {
	t.Helper()
	out := make(chan map[string]any, 64)
	go func() {
		defer close(out)
		for {
			line, err := body.ReadString('\n')
			if err != nil {
				return
			}
			line = strings.TrimSpace(line)
			if !strings.HasPrefix(line, "data:") {
				continue // comment / blank frame
			}
			var frame map[string]any
			if err := json.Unmarshal([]byte(strings.TrimSpace(line[5:])), &frame); err != nil {
				continue
			}
			out <- frame
		}
	}()
	return out
}

func nextFrame(t *testing.T, frames <-chan map[string]any) map[string]any {
	t.Helper()
	select {
	case f, ok := <-frames:
		if !ok {
			t.Fatal("stream closed before the expected frame")
		}
		return f
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for a frame")
	}
	return nil
}

func openBoardStream(t *testing.T, h *JobsBoardHandler) <-chan map[string]any {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(h.Stream))
	t.Cleanup(srv.Close)
	resp, err := http.Get(srv.URL)
	if err != nil {
		t.Fatalf("connect: %v", err)
	}
	t.Cleanup(func() { resp.Body.Close() })
	return frameReader(t, bufio.NewReader(resp.Body))
}

// Connect → snapshot; append → line; finish → job_done.
func TestJobsBoardStreamEmitsSnapshotThenLines(t *testing.T) {
	h, jobs := newJobsBoardTestHandler(t)
	job := jobs.Create("req_1")
	job.SetType("start_coding")

	frames := openBoardStream(t, h)

	snap := nextFrame(t, frames)
	if snap["type"] != "snapshot" {
		t.Fatalf("first frame = %v, want snapshot", snap["type"])
	}
	list, _ := snap["jobs"].([]any)
	if len(list) != 1 {
		t.Fatalf("snapshot jobs = %d, want 1", len(list))
	}

	job.Append(store.LogLine{Type: "message", Content: "live line"})
	line := nextFrame(t, frames)
	if line["type"] != "line" || line["job_id"] != job.ID {
		t.Fatalf("unexpected frame: %+v", line)
	}
	if got := line["line"].(map[string]any)["content"]; got != "live line" {
		t.Fatalf("line content = %v", got)
	}

	job.Finish(0, store.JobDone)
	done := nextFrame(t, frames)
	if done["type"] != "job_done" || done["job_id"] != job.ID || done["status"] != "done" {
		t.Fatalf("unexpected terminal frame: %+v", done)
	}
}

// The history a job already accumulated before the client connected belongs
// to the snapshot only — it must never be re-sent as live `line` frames.
func TestJobsBoardStreamSkipsReplayLines(t *testing.T) {
	h, jobs := newJobsBoardTestHandler(t)
	job := jobs.Create("req_1")
	for _, c := range []string{"old-1", "old-2", "old-3"} {
		job.Append(store.LogLine{Type: "message", Content: c})
	}

	frames := openBoardStream(t, h)

	snap := nextFrame(t, frames)
	first, _ := snap["jobs"].([]any)
	if len(first) != 1 {
		t.Fatalf("snapshot jobs = %d, want 1", len(first))
	}
	lines, _ := first[0].(map[string]any)["lines"].([]any)
	if len(lines) != 3 {
		t.Fatalf("snapshot lines = %d, want 3", len(lines))
	}

	job.Append(store.LogLine{Type: "message", Content: "fresh"})
	f := nextFrame(t, frames)
	if f["type"] != "line" {
		t.Fatalf("unexpected frame: %+v", f)
	}
	if got := f["line"].(map[string]any)["content"]; got != "fresh" {
		t.Fatalf("replay leaked into live frames: %v", got)
	}
}

// A job created after the client connected must be announced with a `started`
// frame carrying its card (and its early log).
func TestJobsBoardStreamAnnouncesNewJobs(t *testing.T) {
	h, jobs := newJobsBoardTestHandler(t)

	frames := openBoardStream(t, h)
	if snap := nextFrame(t, frames); snap["type"] != "snapshot" {
		t.Fatalf("first frame = %v, want snapshot", snap["type"])
	}

	job := jobs.Create("req_2")
	job.Append(store.LogLine{Type: "message", Content: "early"})

	started := nextFrame(t, frames)
	if started["type"] != "started" {
		t.Fatalf("frame = %v, want started", started["type"])
	}
	card, _ := started["job"].(map[string]any)
	if card["job_id"] != job.ID {
		t.Fatalf("started job_id = %v", card["job_id"])
	}
	if lines, _ := card["lines"].([]any); len(lines) != 1 {
		t.Fatalf("started lines = %d, want 1", len(lines))
	}
}

// List returns running + recently finished cards.
func TestJobsBoardList(t *testing.T) {
	h, jobs := newJobsBoardTestHandler(t)
	live := jobs.Create("req_1")
	done := jobs.Create("req_2")
	done.Finish(0, store.JobDone)

	rec := httptest.NewRecorder()
	h.List(rec, httptest.NewRequest(http.MethodGet, "/api/jobs", nil))
	if rec.Code != 200 {
		t.Fatalf("status = %d", rec.Code)
	}
	var envelope struct {
		Success bool `json:"success"`
		Data    struct {
			Jobs []service.JobBoardCard `json:"jobs"`
		} `json:"data"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &envelope); err != nil {
		t.Fatalf("decode: %v", err)
	}
	if len(envelope.Data.Jobs) != 2 {
		t.Fatalf("jobs = %d, want 2", len(envelope.Data.Jobs))
	}
	found := map[string]bool{}
	for _, c := range envelope.Data.Jobs {
		found[c.JobID] = true
	}
	if !found[live.ID] || !found[done.ID] {
		t.Fatalf("missing jobs: %+v", envelope.Data.Jobs)
	}
}
