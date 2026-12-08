package handler

import (
	"encoding/json"

	"github.com/novaworkbench/backend/internal/llm"
	"github.com/novaworkbench/backend/internal/store"
)

// Model + reasoning-effort stamping for JobStore jobs.
//
// WHY THIS EXISTS
//
// The Jobs board shows, per tile, WHICH model and WHICH reasoning-effort tier
// a run actually used. Both values were recorded by hand at each producer
// (`job.SetModel(...)` in ~17 files), so the board was only as complete as the
// producers that remembered: merge / split / docs / project-claude-doc /
// cross-requirement / agent-server jobs shipped a tile with no model at all,
// and NO producer recorded the effort tier.
//
// Stamping centrally at the two places every claude run funnels through
// removes that whole class of bug:
//
//   - local runs  → runClaudeStream(sink, cmd, ...): the model and the tier
//     are read back out of the argv we just built (BuildStreamArgs), so what
//     is recorded is what the CLI was actually launched with — not what some
//     caller believed it passed.
//   - remote runs → runRemoteWorkerStreamWith(..., job, opts, ...): the opts
//     are stamped directly, since there is no local argv.
//
// Both are best-effort: an unparsable settings block or a run that pins
// nothing leaves the existing value untouched, and the board renders a
// fallback label instead of an empty chip.

// jobRefCarrier is implemented by every streamSink that writes into a
// JobStore job. jobSink implements it directly; crossJobSink / subTaskSink
// embed jobSink, so the method is promoted and they satisfy it for free.
type jobRefCarrier interface {
	jobRef() *store.Job
}

// jobRef lets runClaudeStream recover the job behind a sink without a type
// switch on every sink variant.
func (s jobSink) jobRef() *store.Job { return s.job }

// jobOf returns the JobStore job a sink writes to, or nil for the sinks that
// do not (sseSink / silentSink — those streams are not board tiles).
func jobOf(sink streamSink) *store.Job {
	if c, ok := sink.(jobRefCarrier); ok {
		return c.jobRef()
	}
	return nil
}

// stampRun records the model + effort tier a job runs with.
func stampRun(job *store.Job, model, effort string) {
	if job == nil {
		return
	}
	if model != "" {
		job.SetModel(model)
	}
	if effort != "" {
		job.SetEffort(effort)
	}
}

// stampRunFromArgs reads the model and the --effort tier back out of a claude
// argv built by llm.Gateway.BuildStreamArgs and records them on the job.
//
// The model does NOT travel as a --model flag: it is pinned inside the inline
// --settings JSON ("env" → ANTHROPIC_MODEL), which is why this parses JSON
// rather than scanning for a flag.
func stampRunFromArgs(job *store.Job, args []string) {
	if job == nil || len(args) == 0 {
		return
	}
	var model, effort string
	for i := 0; i < len(args)-1; i++ {
		switch args[i] {
		case "--effort":
			effort = args[i+1]
		case "--settings":
			model = modelFromSettingsArg(args[i+1])
		}
	}
	stampRun(job, model, effort)
}

// modelFromSettingsArg extracts env.ANTHROPIC_MODEL from an inline --settings
// JSON string. Returns "" for anything unparsable — a malformed settings
// block is a bug worth seeing in the log, not a reason to panic a run.
func modelFromSettingsArg(arg string) string {
	if arg == "" {
		return ""
	}
	var payload struct {
		Env map[string]string `json:"env"`
	}
	if err := json.Unmarshal([]byte(arg), &payload); err != nil {
		return ""
	}
	return payload.Env["ANTHROPIC_MODEL"]
}

// stampRunFromOpts is the remote twin: an Agent-server run has no local argv,
// so the resolved StreamOpts are the source of truth.
func stampRunFromOpts(job *store.Job, opts llm.StreamOpts) {
	stampRun(job, opts.Model, llm.NormalizeEffort(opts.Effort))
}
