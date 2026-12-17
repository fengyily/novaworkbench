// Package handler — shared read-only stage tool policy.
//
// Two stages run claude OUTSIDE plan mode on purpose: the wiki stage (see
// wizard_wiki.go) and the architect stage's 「直接执行并出报告」 mode (see
// wizard_architect.go). Neither wants the CLI's plan-mode system prompt —
// it makes the model explore read-only and write its conclusions to
// ~/.claude/plans/*.md instead of emitting them as the deliverable — but
// both still need the working tree to stay untouched, which plan mode used
// to provide for free.
//
// This file is the single definition of that trade-off. It is deliberately
// NOT named after either stage: the wiki constants historically lived in
// wizard_wiki.go and the architect stage referencing them read as a
// copy-paste accident.

package handler

// stagePermissionMode is the --permission-mode value for every non-plan
// stage run (local CLI and Agent Server alike). It is deliberately EMPTY —
// i.e. the CLI gets --dangerously-skip-permissions.
//
// Why these stages must NOT run in plan mode (req_e2b2d40ecb638475 for
// wiki, req_69bf9e3fc3b6c0bb for direct-execute design): plan mode makes
// the CLI inject its own system prompt telling the model to explore
// read-only, write an *implementation plan* to ~/.claude/plans/*.md and
// finish with ExitPlanMode. That instruction competes with — and for some
// models outright beats — the task prompt's "emit the deliverable as your
// final message". runClaudeStream captures the plan file as
// out.planContent, and the finalize path then persists a meta-plan as the
// deliverable.
//
// stageDisallowedTools still applies in non-plan mode, so the read-only
// guarantee is unchanged; only the CLI's plan-mode preamble goes away.
const stagePermissionMode = ""

// stageDisallowedTools is the closed list passed via
// StreamOpts.DisallowedTools / remoteRunInput.DisallowedTools to the claude
// CLI. Passing Write/Edit/NotebookEdit explicitly is what keeps these runs
// read-only now that the permission mode is no longer "plan" —
// --dangerously-skip-permissions would otherwise grant full write access.
//
// Denying "Write" has a second, load-bearing effect on top of read-only: it
// is what stops the CLI from materialising a ~/.claude/plans/*.md file that
// runClaudeStream would capture as out.planContent and the finalize path
// would then persist as the deliverable.
//
// "Task" is added so Claude cannot launch Explore / Plan sub-agents — those
// sub-agents can hang waiting for each other (their stream never gets a
// final result) and the parent turn ends with a one-line "等待回收中…"
// preamble instead of the actual document.
var stageDisallowedTools = []string{"Write", "Edit", "NotebookEdit", "Task"}
