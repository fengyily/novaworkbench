package handler

import (
	"testing"

	"github.com/novaworkbench/backend/internal/llm"
	"github.com/novaworkbench/backend/internal/store"
)

// The argv a run is stamped from is built by llm.Gateway.BuildStreamArgs:
// the model is pinned inside the inline --settings JSON (env.ANTHROPIC_MODEL)
// and the tier travels as a plain --effort flag.
func TestStampRunFromArgs(t *testing.T) {
	job := &store.Job{}
	args := []string{
		"claude",
		"--settings", `{"env":{"ANTHROPIC_AUTH_TOKEN":"***","ANTHROPIC_MODEL":"MiniMax-M4"}}`,
		"-p", "hello",
		"--output-format", "stream-json",
		"--effort", "high",
		"--add-dir", "/tmp/x",
	}
	stampRunFromArgs(job, args)

	if got := job.Summary().Model; got != "MiniMax-M4" {
		t.Fatalf("model = %q, want MiniMax-M4", got)
	}
	if got := job.Summary().Effort; got != "high" {
		t.Fatalf("effort = %q, want high", got)
	}
}

// A run that pins nothing must leave an already-recorded model alone rather
// than blanking the chip the producer set by hand.
func TestStampRunFromArgsKeepsExistingModel(t *testing.T) {
	job := &store.Job{}
	job.SetModel("默认模型")
	stampRunFromArgs(job, []string{"claude", "-p", "hello"})

	if got := job.Summary().Model; got != "默认模型" {
		t.Fatalf("model = %q, want it untouched", got)
	}
	if got := job.Summary().Effort; got != "" {
		t.Fatalf("effort = %q, want empty", got)
	}
}

func TestModelFromSettingsArg(t *testing.T) {
	cases := []struct {
		name string
		arg  string
		want string
	}{
		{"no settings", "", ""},
		{"malformed json", "{not json", ""},
		{"no env block", `{"other":1}`, ""},
		{"env without model", `{"env":{"ANTHROPIC_BASE_URL":"http://x"}}`, ""},
		{"model pinned", `{"env":{"ANTHROPIC_MODEL":"m"}}`, "m"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			if got := modelFromSettingsArg(c.arg); got != c.want {
				t.Fatalf("modelFromSettingsArg(%q) = %q, want %q", c.arg, got, c.want)
			}
		})
	}
}

// The remote path has no argv, so the resolved StreamOpts are stamped — and
// an out-of-whitelist tier must never reach the tile.
func TestStampRunFromOpts(t *testing.T) {
	job := &store.Job{}
	stampRunFromOpts(job, llm.StreamOpts{Model: "m", Effort: "HIGH"})

	if got := job.Summary().Model; got != "m" {
		t.Fatalf("model = %q, want m", got)
	}
	if got := job.Summary().Effort; got != "" {
		t.Fatalf("effort = %q, want empty for an unknown tier", got)
	}
}

func TestJobOf(t *testing.T) {
	job := &store.Job{}
	if got := jobOf(jobSink{job: job}); got != job {
		t.Fatalf("jobOf(jobSink) = %v, want the job", got)
	}
	if got := jobOf(crossJobSink{jobSink: jobSink{job: job}}); got != job {
		t.Fatalf("jobOf(crossJobSink) = %v, want the job", got)
	}
	if got := jobOf(subTaskSink{jobSink: jobSink{job: job}}); got != job {
		t.Fatalf("jobOf(subTaskSink) = %v, want the job", got)
	}
	if got := jobOf(silentSink{}); got != nil {
		t.Fatalf("jobOf(silentSink) = %v, want nil", got)
	}
}
