package store

import (
	"testing"
	"time"
)

// Summaries() must return BOTH running and finished jobs — the Jobs board
// renders running tiles in the grid and collapses finished ones into the
// "recently finished" strip from the same call.
func TestJobStoreSummariesIncludesFinishedJobs(t *testing.T) {
	s := NewJobStore(10)

	running := s.Create("req_running")
	running.SetType("start_coding")
	running.Append(LogLine{Type: "message", Content: "hello"})

	done := s.Create("req_done")
	done.Finish(0, JobDone)

	got := s.Summaries()
	if len(got) != 2 {
		t.Fatalf("expected 2 summaries, got %d", len(got))
	}

	byID := map[string]JobSummary{}
	for _, sum := range got {
		byID[sum.JobID] = sum
	}
	r, ok := byID[running.ID]
	if !ok {
		t.Fatalf("running job missing from summaries")
	}
	if r.Status != JobRunning || r.Type != "start_coding" || r.LogCount != 1 {
		t.Fatalf("unexpected running summary: %+v", r)
	}
	if r.OwnerID != "req_running" {
		t.Fatalf("owner id not projected: %+v", r)
	}
	d, ok := byID[done.ID]
	if !ok {
		t.Fatalf("finished job missing from summaries")
	}
	if d.Status != JobDone || d.FinishedAt == 0 {
		t.Fatalf("unexpected finished summary: %+v", d)
	}
	// Newest first.
	if got[0].StartedAt < got[1].StartedAt {
		t.Fatalf("summaries not sorted newest-first: %+v", got)
	}
}

// ActiveJobs() must keep its old contract (running only) after Summaries()
// was added.
func TestActiveJobsUnaffectedBySummaries(t *testing.T) {
	s := NewJobStore(10)
	live := s.Create("req_1")
	done := s.Create("req_2")
	done.Finish(1, JobError)

	active := s.ActiveJobs()
	if len(active) != 1 || active[0].JobID != live.ID {
		t.Fatalf("ActiveJobs changed behaviour: %+v", active)
	}
}

// A job created after a subscriber attached must be announced exactly once.
func TestJobEventHubNotifiesOnCreate(t *testing.T) {
	s := NewJobStore(4)
	ch, cancel := s.Events().Subscribe()
	defer cancel()

	job := s.Create("req_1")

	select {
	case id := <-ch:
		if id != job.ID {
			t.Fatalf("expected %s, got %s", job.ID, id)
		}
	case <-time.After(time.Second):
		t.Fatal("no notification for a newly created job")
	}

	select {
	case id := <-ch:
		t.Fatalf("unexpected second notification: %s", id)
	default:
	}
}

// A subscriber that never reads must not block the producer.
func TestJobEventHubDropsWhenSubscriberIsBehind(t *testing.T) {
	h := NewJobEventHub()
	_, cancel := h.Subscribe()
	defer cancel()

	done := make(chan struct{})
	go func() {
		for i := 0; i < 50; i++ {
			h.Notify("job_x")
		}
		close(done)
	}()
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("Notify blocked on a full subscriber channel")
	}
}
