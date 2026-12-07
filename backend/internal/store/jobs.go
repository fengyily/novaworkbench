package store

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"os/exec"
	"sort"
	"strings"
	"sync"
	"time"
)

type LogLine struct {
	Type    string `json:"type"` // "tool_call" | "tool_result" | "message" | "error" | "done"
	Content string `json:"content"`
	At      int64  `json:"at,omitempty"` // Unix ms; set automatically by Job.Append / sseSink.emit / sendStatus
	// Phase carries an optional phase discriminator when Type is "phase" or
	// "phase_section": one of "understanding" / "implementation" / "summary".
	// The frontend SubTaskPanel uses Type=="phase" + Phase to flip its
	// activePhase spinner, and Type=="phase_section" + Phase + Content to
	// render the just-flushed Markdown into the matching collapsible section.
	// Absent on every other event type. JSON omitted when empty so legacy
	// clients see no field change.
	Phase string `json:"phase,omitempty"`
}

type JobStatus string

const (
	JobRunning JobStatus = "running"
	JobDone    JobStatus = "done"
	JobError   JobStatus = "error"
)

type Job struct {
	ID            string    `json:"job_id"`
	RequirementID string    `json:"requirement_id"`
	Status        JobStatus `json:"status"`
	StartedAt     time.Time `json:"started_at"`
	FinishedAt    time.Time `json:"finished_at"`
	ExitCode      int       `json:"exit_code"`
	Log           []LogLine `json:"log"`
	// Model is the effective model the claude CLI ran with (display value —
	// may be the "默认模型" literal). Set by the handler that owns the job so
	// GetJob + the job_done SSE frame can surface it without a DB round-trip
	// while the job is still in the in-memory ring buffer.
	Model string `json:"model"`
	// Effort is the reasoning-effort tier the claude CLI ran with
	// (low|medium|high|xhigh|max). Same rationale as Model: it is recorded on
	// the job so the Jobs board can show what a run actually used without a
	// DB round-trip while the job is still in the in-memory ring buffer.
	// Empty means "no tier was pinned" (the master switch is off, the CLI
	// does not understand --effort, or the job never spawned claude).
	Effort string `json:"effort,omitempty"`
	// Type is a free-form label set by the wizard handler right after Create
	// (e.g. "analyst_chat" | "architect_design" | "apply_doc" |
	// "start_coding" | "adjust_coding" | "continue_coding"). Survives in
	// the ring buffer only — old in-flight jobs from a pre-upgrade process
	// may have an empty Type; that's accepted (ActiveJobs consumers only
	// care about requirement_id). Used by the global active-jobs endpoint
	// to surface the wizard pipeline state to list / detail pages.
	Type string `json:"type,omitempty"`
	// ErrorKind distinguishes terminal failure modes for the frontend. Empty
	// when the job is still running or finished successfully. Known values:
	//   "stalled" — runClaudeStream's stall watchdog killed the subprocess
	//               after no new stdout for the configured window; usually a
	//               long-IO pause rather than a hard error.
	// Future kinds (rate_limited, context_overflow, ...) can land here without
	// breaking older clients (omitempty keeps the wire shape additive).
	ErrorKind string `json:"error_kind,omitempty"`
	// secrets is the list of substrings (e.g. raw API tokens) that must be
	// redacted out of every line before it lands in the in-memory log,
	// reaches the SSE channel, or ends up in the persisted job_logs row.
	// The slice is append-only (set once via SetSecrets, mutated only inside
	// the locked Append path) — a runtime append would race the broadcast
	// loop and could leave one subscriber seeing an unredacted line.
	//
	// SetSecrets is called by handler code immediately after a Job has been
	// created and right before the claude child spawns, so the secret never
	// reaches a LogLine in the first place. The empty-string / empty-slice
	// guards in Append make this opt-in (older job callers stay on the
	// pre-redaction path) so the change is a strict addition.
	secrets []string
	mu      sync.RWMutex
	subs    []chan LogLine
	// cmd / cancel wire the running subprocess into the job so a handler-side
	// Stop path can interrupt it (exec.CommandContext串起 SIGTERM → WaitDelay
	// → SIGKILL — see gateway.go around GenerateCode). Both fields stay
	// nil for jobs that never spawned a claude process (e.g. recovered
	// jobs that had their subprocess killed by a backend restart); in
	// that case Cancel() is a no-op and the Stop handler returns 409
	// JOB_GONE so the caller can fall back to Continue/Redo.
	cmd    *exec.Cmd          `json:"-"`
	cancel context.CancelFunc `json:"-"`
	// pid / pgid identify the running claude CHILD process.
	//
	// pgid is the process-group id, which equals pid because the child is
	// spawned with Setpgid (it becomes its own group leader). Signalling the
	// group — not just the pid — is what reaps the tool subprocesses claude
	// spawned (bash, git, node …): killing only the direct child leaves
	// those grandchildren running, still writing into the worktree.
	//
	// They are recorded so a STOP can kill the whole tree even after the
	// in-memory *exec.Cmd is gone, and so the backend can persist them and
	// clean up orphans after a restart (see service.SubTaskService.
	// ReapOrphanChildren).
	pid  int `json:"-"`
	pgid int `json:"-"`
	// killGroup terminates a whole process group. It is installed by the
	// handler (which owns the OS-specific primitives in internal/llm) so
	// this package stays free of process-management details.
	//
	// nil = no group recorded / nothing to kill.
	killGroup func(pgid int)
	// lineCarry holds an unfinished line between successive Write calls so a
	// streamed stdout doesn't get split mid-line. Access only via Write/finish.
	lineCarry string
}

// SetPID records the OS identity of the running claude child.
//
// Call it right after cmd.Start() succeeds: before that, cmd.Process is nil
// and there is no pid to record. Both values are 0 when the process has not
// started (or has already exited), which every reader treats as "nothing to
// signal".
func (j *Job) SetPID(pid, pgid int) {
	j.mu.Lock()
	j.pid = pid
	j.pgid = pgid
	j.mu.Unlock()
}

// PID returns the recorded child pid / process-group id. Both are 0 when no
// child was started (or it already exited).
func (j *Job) PID() (int, int) {
	j.mu.RLock()
	defer j.mu.RUnlock()
	return j.pid, j.pgid
}

// SetGroupKiller installs the function that terminates a whole process group.
//
// The handler wires it once per run (see SubTaskRunner.runLocalSubTaskAttempt)
// so a Stop request reaps the claude child AND the tool subprocesses it
// spawned. Without it, stopping a sub-task used to leave `bash` / `git`
// grandchildren running, still writing into the requirement's worktree.
func (j *Job) SetGroupKiller(fn func(pgid int)) {
	j.mu.Lock()
	j.killGroup = fn
	j.mu.Unlock()
}

// SetModel records the effective model on the job so subscribers + snapshots
// can surface it. Safe to call once, before the job finishes.
func (j *Job) SetModel(model string) {
	j.mu.Lock()
	j.Model = model
	j.mu.Unlock()
}

// SetEffort records the reasoning-effort tier on the job. Mirrors SetModel;
// an empty tier clears it (the run pinned nothing).
func (j *Job) SetEffort(effort string) {
	j.mu.Lock()
	j.Effort = effort
	j.mu.Unlock()
}

// SetType records the wizard pipeline label on the job
// ("analyst_chat" | "architect_design" | "apply_doc" | "start_coding" |
// "adjust_coding" | "continue_coding") right after Create. Mirrors the
// SetModel pattern so the ActiveJobs reader (which RLock-gates access)
// sees a consistent value without racing the handler's assignment.
func (j *Job) SetType(t string) {
	j.mu.Lock()
	j.Type = t
	j.mu.Unlock()
}

// SetErrorKind records the terminal-failure kind on the job. Mirrors the
// SetModel / SetType pattern so subscribers see a consistent value.
// Must be called BEFORE Finish(); values set after Finish are not surfaced.
func (j *Job) SetErrorKind(kind string) {
	j.mu.Lock()
	j.ErrorKind = kind
	j.mu.Unlock()
}

// SetCmd stores the running subprocess's *exec.Cmd and its cancellation
// function on the job so a later Stop path can interrupt it. Safe to call
// once after Create; overwrites silently if called twice (the second spawn
// wins, which matches the SubTaskRunner's "cmd is the live one" invariant).
//
// Both args may be nil — Cancel() then becomes a no-op. The wizard runner
// always passes non-nil once GenerateCode has returned, so the no-op branch
// only matters for recovered jobs whose process was already reaped.
func (j *Job) SetCmd(cmd *exec.Cmd, cancel context.CancelFunc) {
	j.mu.Lock()
	j.cmd = cmd
	j.cancel = cancel
	j.mu.Unlock()
}

// Cancel stops the running claude child AND everything it spawned.
//
// Order matters: the process GROUP is signalled first, then the stored
// cancel func runs.
//
// The group kill is what actually stops the work: claude's tool subprocesses
// (bash / git / node) live in the same group, and killing only the direct
// child used to leave them running — still writing into the requirement's
// worktree minutes after the card said 已停止. The cancel func (backed by an
// exec.CommandContext whose WaitDelay chains SIGTERM → 5s → SIGKILL) is the
// backstop for the direct child.
//
// Idempotent: a nil cancel / no recorded group is silently skipped so callers
// don't have to nil-check before invoking.
//
// Reads cancel under RLock and releases before invoking the func to avoid
// re-entering the mutex — CancelFunc implementations themselves may end up
// touching the job (via the deferred Finish call in the runner), and holding
// j.mu across cancel() would deadlock.
func (j *Job) Cancel() {
	j.mu.RLock()
	cancel := j.cancel
	pgid := j.pgid
	killGroup := j.killGroup
	j.mu.RUnlock()
	if killGroup != nil && pgid > 0 {
		killGroup(pgid)
	}
	if cancel != nil {
		cancel()
	}
}

// isRunning reports whether the job is still in flight. Callers must hold
// the JobStore's lock when calling it (the store's lock is always taken
// before a job's own lock — see Live / ActiveJobs).
func (j *Job) isRunning() bool {
	j.mu.RLock()
	defer j.mu.RUnlock()
	return j.Status == JobRunning
}

func (j *Job) Append(line LogLine) {
	if line.At == 0 {
		line.At = time.Now().UnixMilli()
	}
	// Everything below stays inside a single critical section — including the
	// fan-out to subscribers. Sending outside the lock (the previous shape)
	// raced Finish: a late writer could take its subs snapshot just before
	// Finish closed those channels, then send into a closed one and panic. The
	// coding goroutines have no recover, so that panic took the whole nova
	// process down. The sends are non-blocking (select/default), so holding the
	// lock across them costs microseconds.
	j.mu.Lock()
	defer j.mu.Unlock()
	// Terminal guard. Once the job finished, its subscriber channels are closed;
	// dropping the line is the deliberate trade-off here — silently losing a
	// post-terminal log line (a lingering SSH/SFTP writer goroutine, say) is far
	// better than panicking the process. Nothing a user needs is lost: every
	// terminal done/result line is appended BEFORE Finish (see wizard_coding.go,
	// sub_task_runner.go).
	if j.Status != JobRunning {
		return
	}
	// Secret redaction. Walks the configured secrets list and replaces each
	// occurrence with "***" in the line content. Runs INSIDE the lock (same
	// critical section that appends / broadcasts the line) so a SetSecrets
	// call from another goroutine can't race the broadcast and leak a still-
	// unredacted frame to subscribers.
	//
	// Skip the empty-string guard via a length check so the per-line copy /
	// ReplaceAll cost is paid only when secrets are actually configured
	// (legacy job callers that never call SetSecrets stay on the no-op path).
	if len(j.secrets) > 0 && line.Content != "" {
		for _, s := range j.secrets {
			if s == "" {
				continue
			}
			line.Content = strings.ReplaceAll(line.Content, s, "***")
		}
	}
	j.Log = append(j.Log, line)
	for _, ch := range j.subs {
		select {
		case ch <- line:
		default:
		}
	}
}

// SetSecrets configures the substring list that Job.Append redacts out of
// every log line. Called once per job — typically immediately after Create,
// before the claude subprocess spawns, by the handler that knows which
// platform token values are about to be injected into the child env.
//
// Passing a nil / empty slice DISABLES redaction (matching the legacy
// behavior). Replaces whatever list was previously set; the swap is safe to
// call again from any goroutine because Append holds j.mu while reading.
//
// Any non-empty token in the slice is treated as a literal substring; the
// intent is to redact the raw PAT/Bearer value of the platform_tokens row.
// Secret rotation (SetSecrets on a finished job) is a no-op because no
// lines are written after Finish — but the helper stays idempotent.
func (j *Job) SetSecrets(secrets []string) {
	j.mu.Lock()
	defer j.mu.Unlock()
	if len(secrets) == 0 {
		j.secrets = nil
		return
	}
	// Defensive copy: caller may mutate its slice after the call returns
	// (e.g. rotate the platform_tokens row) without affecting redaction.
	out := make([]string, 0, len(secrets))
	for _, s := range secrets {
		if s == "" {
			continue
		}
		out = append(out, s)
	}
	if len(out) == 0 {
		j.secrets = nil
		return
	}
	j.secrets = out
}

// Write splits p into lines (keeping a small carry-over buffer for partial
// lines) and emits each non-empty line as a `message` LogLine. It lets *Job
// satisfy io.Writer so SSH and preflight code can stream stdout/stderr
// straight into a job's log without a per-line adapter.
func (j *Job) Write(p []byte) (int, error) {
	if len(p) == 0 {
		return 0, nil
	}
	pending := string(p)
	for {
		i := strings.IndexByte(pending, '\n')
		if i < 0 {
			j.lineCarry = j.lineCarry + pending
			break
		}
		line := pending[:i]
		if j.lineCarry != "" {
			line = j.lineCarry + line
			j.lineCarry = ""
		}
		if line != "" {
			j.Append(LogLine{Type: "message", Content: line})
		}
		pending = pending[i+1:]
	}
	return len(p), nil
}

// Finish moves the job to a terminal state and closes every subscriber channel
// so waiting SSE pumps flush their final job_done frame.
//
// Idempotent: a second call is a no-op. Callers can legitimately race to finish
// the same job — the sub-task stop watchdog (wizard_subtask.go) force-finishes a
// job the runner may finish moments later, and the coding goroutines' terminal-
// state fallback finishes after an early return. Re-closing the same channels
// panicked, so the first terminal state wins and later calls change nothing.
func (j *Job) Finish(exitCode int, status JobStatus) {
	j.mu.Lock()
	defer j.mu.Unlock()
	if j.Status != JobRunning {
		return
	}
	j.ExitCode = exitCode
	j.Status = status
	j.FinishedAt = time.Now()
	subs := j.subs
	// Clear the slice as well: Append's terminal guard is the primary defence
	// against sending into a closed channel, this is the belt-and-braces one.
	j.subs = nil
	for _, ch := range subs {
		close(ch)
	}
}

// Subscribe returns a channel that receives new log lines as they are appended,
// pre-seeded with all lines already written. The channel is closed when the job finishes.
// If the job is already done, the channel is returned closed after draining existing lines.
func (j *Job) Subscribe() (<-chan LogLine, int) {
	j.mu.Lock()
	defer j.mu.Unlock()
	existing := make([]LogLine, len(j.Log))
	copy(existing, j.Log)
	// Buffer the full replay, not a fixed 256: the pre-seed loop below runs
	// while j.mu is held, so a fixed-size channel deadlocked the instant a
	// subscriber attached to a job that had already logged more than 256 lines.
	// Because the blocked send held the write lock, every Append / Finish /
	// Snapshot for that job (and, via JobStore.mu, for every other job) queued
	// behind it — the live SSE stream AND the refresh-time snapshot both hung,
	// with no error anywhere.
	ch := make(chan LogLine, len(existing)+256)
	if j.Status == JobRunning {
		j.subs = append(j.subs, ch)
	}
	// Send existing lines into the buffered channel before returning.
	for _, l := range existing {
		ch <- l
	}
	if j.Status != JobRunning {
		close(ch)
	}
	return ch, len(existing)
}

// Unsubscribe removes a subscriber channel (called on client disconnect).
func (j *Job) Unsubscribe(ch <-chan LogLine) {
	j.mu.Lock()
	defer j.mu.Unlock()
	for i, s := range j.subs {
		if s == ch {
			j.subs = append(j.subs[:i], j.subs[i+1:]...)
			return
		}
	}
}

// Snapshot returns a consistent copy of the job's log, status, and exit code.
func (j *Job) Snapshot() (log []LogLine, status JobStatus, exitCode int) {
	j.mu.RLock()
	defer j.mu.RUnlock()
	log = make([]LogLine, len(j.Log))
	copy(log, j.Log)
	return log, j.Status, j.ExitCode
}

// JobSummary is the metadata-only projection of a job (no log lines). It is
// what the Jobs board reads to build its tiles; the log itself is streamed
// through Job.Subscribe().
type JobSummary struct {
	JobID      string    `json:"job_id"`
	OwnerID    string    `json:"owner_id"`
	Type       string    `json:"type"`
	Status     JobStatus `json:"status"`
	Model      string    `json:"model"`
	Effort     string    `json:"effort,omitempty"`
	ErrorKind  string    `json:"error_kind,omitempty"`
	StartedAt  int64     `json:"started_at"`
	FinishedAt int64     `json:"finished_at"`
	ExitCode   int       `json:"exit_code"`
	LogCount   int       `json:"log_count"`
}

// Summary returns a consistent metadata snapshot of the job.
func (j *Job) Summary() JobSummary {
	j.mu.RLock()
	defer j.mu.RUnlock()
	return j.summaryLocked()
}

// summaryLocked builds the projection; the caller must hold j.mu (read or
// write).
func (j *Job) summaryLocked() JobSummary {
	var finished int64
	if !j.FinishedAt.IsZero() {
		finished = j.FinishedAt.UnixMilli()
	}
	return JobSummary{
		JobID:      j.ID,
		OwnerID:    j.RequirementID,
		Type:       j.Type,
		Status:     j.Status,
		Model:      j.Model,
		Effort:     j.Effort,
		ErrorKind:  j.ErrorKind,
		StartedAt:  j.StartedAt.UnixMilli(),
		FinishedAt: finished,
		ExitCode:   j.ExitCode,
		LogCount:   len(j.Log),
	}
}

// JobStore holds the most recent cap jobs in a ring buffer.
//
// INVARIANT: a job that is still running is never evicted. The buffer is
// sized for a bounded number of CONCURRENT jobs; finished jobs are recycled
// first, and the buffer grows if every slot is busy. This matters because
// "is this job still alive?" is answered by looking it up in this buffer,
// and callers (JobStore.Live, and the StopSubTask handler) must be able to
// tell "the run is gone" from "the run is still going". Evicting a live job
// would make the second look like the first — the run would be declared dead
// while its claude process keeps editing the worktree.
type JobStore struct {
	mu   sync.Mutex
	ring []*Job
	next int
	size int
	// events broadcasts "a new job was created" so the Jobs board can attach
	// to jobs that start after it connected. Nil-safe: a zero-value JobStore
	// (tests that build the struct literal) simply has no hub.
	events *JobEventHub
}

// NewJobStore creates a store whose ring starts with `cap` slots. The ring
// GROWS from there if every slot holds a running job (see Create) — the size
// bounds concurrent jobs, not jobs ever created.
func NewJobStore(cap int) *JobStore {
	return &JobStore{ring: make([]*Job, cap), events: NewJobEventHub()}
}

// Events returns the store's "new job" hub. Always non-nil for a store built
// through NewJobStore; a lazily-created hub is returned for a zero-value one
// so callers never have to nil-check.
func (s *JobStore) Events() *JobEventHub {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.events == nil {
		s.events = NewJobEventHub()
	}
	return s.events
}

func (s *JobStore) Create(reqID string) *Job {
	b := make([]byte, 4)
	_, _ = rand.Read(b)
	job := &Job{
		ID:            "job_" + hex.EncodeToString(b),
		RequirementID: reqID,
		Status:        JobRunning,
		StartedAt:     time.Now(),
	}
	s.mu.Lock()
	// Recycle a slot whose previous occupant is done. Scanning from the
	// round-robin cursor keeps the buffer roughly FIFO for finished jobs
	// (the common case) while skipping over the ones still in flight.
	slot := -1
	for i := 0; i < len(s.ring); i++ {
		idx := (s.next + i) % len(s.ring)
		if j := s.ring[idx]; j == nil || !j.isRunning() {
			slot = idx
			break
		}
	}
	if slot < 0 {
		// Every slot holds a live job. The buffer's size bounds CONCURRENT
		// jobs, not jobs ever created — so grow it rather than dropping a
		// live run. The process-wide sub-task ceiling bounds the growth in
		// practice.
		s.ring = append(s.ring, job)
		s.size = len(s.ring)
		s.next = 0
		events := s.events
		s.mu.Unlock()
		if events != nil {
			events.Notify(job.ID)
		}
		return job
	}
	s.ring[slot] = job
	s.next = (slot + 1) % len(s.ring)
	if s.size < len(s.ring) {
		s.size++
	}
	events := s.events
	s.mu.Unlock()
	if events != nil {
		events.Notify(job.ID)
	}
	return job
}

func (s *JobStore) Get(id string) (*Job, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, j := range s.ring {
		if j != nil && j.ID == id {
			return j, true
		}
	}
	return nil, false
}

// Live reports whether the job with the given id is both present in the ring
// buffer AND still running. A requirement can carry a job-id pointer
// (design_job_id / analysis_job_id / apply_job_id) that outlives the in-memory
// job: the server restarted, the ring buffer evicted it, or the goroutine
// finished (and should have cleared the pointer but the process died first).
// Callers use this to self-heal those stale pointers — a non-Live id means no
// work is happening, so the UI must not show a spinner nor hide the retry
// button behind it.
func (s *JobStore) Live(id string) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, j := range s.ring {
		if j != nil && j.ID == id {
			j.mu.RLock()
			running := j.Status == JobRunning
			j.mu.RUnlock()
			return running
		}
	}
	return false
}

// ActiveJob is the minimal per-job projection surfaced by ActiveJobs so
// callers (frontend list / detail pages polling every 5s) get just enough
// to badge "Claude 工作中" without paying for the full log history.
type ActiveJob struct {
	JobID         string    `json:"job_id"`
	RequirementID string    `json:"requirement_id"`
	Status        JobStatus `json:"status"`
	Type          string    `json:"type"`
	ErrorKind     string    `json:"error_kind,omitempty"`
}

// CancelAll stops every still-running job in the ring.
//
// It is the graceful-shutdown counterpart of the orphan reaper: on SIGTERM
// the backend stops accepting work, and the claude children it spawned are
// signalled so they exit with their session jsonl intact. Without it the
// children would be re-parented to launchd and keep editing the requirement
// worktree after the backend was gone — the "agent keeps answering after the
// server stopped" symptom.
//
// Returns the number of jobs it signalled.
func (s *JobStore) CancelAll() int {
	s.mu.Lock()
	jobs := make([]*Job, 0, len(s.ring))
	for _, j := range s.ring {
		if j != nil {
			jobs = append(jobs, j)
		}
	}
	s.mu.Unlock()
	n := 0
	for _, j := range jobs {
		if !j.isRunning() {
			continue
		}
		j.Cancel()
		n++
	}
	return n
}

// ActiveJobs returns a snapshot of all currently-running jobs across all
// requirements. Used by list / detail pages to badge "Claude 工作中"
// without N+1 polling per-requirement *_job_id columns. Cost is O(cap) —
// the ring buffer is bounded (default 50) and a single RLock per entry is
// enough to read Status / Type without blocking writers. Once a job has
// Finish()ed it's no longer running and is filtered out, so the returned
// slice only ever contains in-flight work.
func (s *JobStore) ActiveJobs() []ActiveJob {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := make([]ActiveJob, 0, s.size)
	for _, j := range s.ring {
		if j == nil {
			continue
		}
		j.mu.RLock()
		running := j.Status == JobRunning
		t := j.Type
		k := j.ErrorKind
		j.mu.RUnlock()
		if !running {
			continue
		}
		out = append(out, ActiveJob{
			JobID:         j.ID,
			RequirementID: j.RequirementID,
			Status:        JobRunning,
			Type:          t,
			ErrorKind:     k,
		})
	}
	return out
}

// Summaries returns a metadata snapshot of EVERY job currently in the ring
// buffer — running AND finished — newest first. Cost is O(cap).
//
// It is the Jobs board's entry point: ActiveJobs() deliberately returns only
// the running minimal projection (the list pages poll it every 5s), while the
// board also needs the recently-finished jobs so a tile can collapse into the
// "recently finished" strip instead of vanishing.
func (s *JobStore) Summaries() []JobSummary {
	s.mu.Lock()
	jobs := make([]*Job, 0, len(s.ring))
	for _, j := range s.ring {
		if j != nil {
			jobs = append(jobs, j)
		}
	}
	s.mu.Unlock()

	out := make([]JobSummary, 0, len(jobs))
	for _, j := range jobs {
		out = append(out, j.Summary())
	}
	sort.SliceStable(out, func(a, b int) bool { return out[a].StartedAt > out[b].StartedAt })
	return out
}
