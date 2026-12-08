package handler

import (
	"context"
	"fmt"
	"log"
	"os"
	"runtime/debug"
	"strings"
	"syscall"
	"time"

	"github.com/novaworkbench/backend/internal/llm"
	"github.com/novaworkbench/backend/internal/model"
	promptpkg "github.com/novaworkbench/backend/internal/prompt"
	"github.com/novaworkbench/backend/internal/service"
	"github.com/novaworkbench/backend/internal/store"
	"github.com/novaworkbench/backend/internal/util"
)

// DefaultSubTaskConcurrency caps how many claude CLI subprocesses the
// SubTaskRunner can have alive at once. Without this cap, a user clicking
// "追加子任务" repeatedly (or the auto-orchestrator fan-out path) can spawn
// many parallel Node.js children; on macOS this approaches the jetsam
// threshold and on Linux it triggers the OOM killer — both manifest as an
// unexpected SIGKILL on the parent nova process with no recoverable signal
// handler (see plan-ancient-snail.md for the root-cause analysis). Tunable
// via NOVA_SUBTASK_CONCURRENCY at construction time.
const DefaultSubTaskConcurrency = 4

// phaseTracker recognizes `<<<UNDERSTANDING>>>` / `<<<IMPLEMENTATION>>>` /
// `<<<SUMMARY>>>` sentinels in the assistant text stream and buckets the
// output into three Markdown buffers that SubTaskRunner.Run persists to
// sub_tasks.phase_understanding / phase_implementation / phase_summary at
// finish time. Only enabled for manual sub-tasks (source='manual' or ''):
// auto-orchestrated children stay on the legacy single-artifact path.
//
// The tracker is best-effort: missing or out-of-order markers never error out
// the run. The summaryGuard rejects an unusually early `<<<SUMMARY>>>` marker
// (before summaryGuardMinBytes of IMPLEMENTATION text), which protects
// against a prompt body that itself embeds a sentinel — the literal
// `<<<SUMMARY>>>` then stays in the implementation buffer where it can be
// debugged, and the run progresses normally. R2 / R9 from the design doc.
type phaseTracker struct {
	active         string // "" | "understanding" | "implementation" | "summary"
	emitEmitted    bool   // whether at least one sentinel was ever matched
	understanding  string
	implementation string
	summary        string
	// implementationBytes counts bytes fed into the IMPLEMENTATION buffer; used
	// for the R9 summaryGuard threshold. Reset only on UNKNOWN→UNDERSTANDING
	// transition so a "revisit implementation" loop still counts the new text.
	implementationBytes int
}

// phaseTrackerSummaryGuardMinBytes is the minimum IMPLEMENTATION buffer
// length (in bytes) that must accumulate before a SUMMARY sentinel is
// accepted. Tunable; 200 bytes is well under "completed one real edit" so
// the guard only catches the prompt-injection edge case where the user body
// happens to contain the literal `<<<SUMMARY>>>`.
const phaseTrackerSummaryGuardMinBytes = 200

// defaultSubTaskToolResultMaxBytes is the truncation ceiling for tool_result
// blocks surfaced as `tool_result` log lines in the SubTaskRunner's Claude
// stream. 4096 is large enough to surface the body of a typical Read of a
// source file or a `go build` summary line, while still small enough to keep
// the JobStore ring buffer from bloating on verbose `npm install` output.
const defaultSubTaskToolResultMaxBytes = 4096

// ── 子任务 Plan Mode（方案先行 → 自动开发）────────────────────────────────
//
// 三条纯函数把「这一轮是方案段还是实现段」的判定从 run() 里抽出来，
// 这样它们可以被单测钉住 —— run() 本身太大，没法直接测。

// subTaskPlanMode reports whether this row's run is the READ-ONLY plan
// phase.
//
// The mode is read FROM THE ROW, never from the caller: every dispatcher
// (manual handler / orchestration queue / orphan reaper) then obeys the
// same semantics. A legacy row with an empty mode behaves as 'auto' —
// only the exact value 'plan' switches the run into the plan phase.
func subTaskPlanMode(st *model.SubTask) bool {
	if st == nil {
		return false
	}
	return strings.TrimSpace(st.Mode) == model.SubTaskModePlan
}

// subTaskPlanPermissionMode is the CLI permission mode for this run:
// "plan" for the read-only plan phase, "" (→ --dangerously-skip-permissions)
// for an ordinary implementation run.
//
// llm.Gateway.streamArgs turns "plan" into `--permission-mode plan` and
// delivers the persona via --append-system-prompt, so the CLI's own plan-mode
// instructions (explore read-only, write the plan to ~/.claude/plans/, call
// ExitPlanMode) survive alongside the role persona.
func subTaskPlanPermissionMode(st *model.SubTask) string {
	if subTaskPlanMode(st) {
		return "plan"
	}
	return ""
}

// subTaskPlanPrompt builds the user prompt for the plan phase.
//
// It deliberately does NOT carry the executor header ("你是执行者：请直接
// 动手实现…") or the three-section phase instruction: both contradict a run
// that must not touch the code at all.
func subTaskPlanPrompt(body string) string {
	return "## 方案（plan 模式）\n\n" + body + "\n" +
		"\n" + promptpkg.SubTaskPlanInstructionsBlock + "\n"
}

// phaseInstructionsBlock is the per-prompt block that asks Claude to emit the
// three sentinels in order. Inserted between the `## 子任务 / ## 继续执行 /
// ## 追加调整` header and the "你是执行者…" line so the order of prompts
// stays: title block → role context (built upstream) → 三段标题 instruction →
// 执行指令契约 → git commit convention. The block is unconditional on the
// prompt string; the runner's phaseEnabled gate decides whether the
// tracker actually consumes the markers. Keeping the same string for every
// manual run ensures Claude's behavior is consistent and easy to debug.
const phaseInstructionsBlock = `

## 执行阶段

请按下列顺序用三个围栏块输出三段内容，每段以 <<<NAME>>> 开始（<<<END>>> 可选）：

- <<<UNDERSTANDING>>>  任务目标、关键约束、拟定实施步骤
- <<<IMPLEMENTATION>>>  实施过程叙述（工具调用结果不在这里展示）
- <<<SUMMARY>>>         改了哪些文件、遗留风险、下一步建议

三个围栏块必须按顺序完整输出，不可省略。围栏块外的工具调用视为实施阶段。
`

// phaseEnabledForSource gates the per-row tracker. Only the manual path is
// enabled; auto-orchestrated children (source='auto') and push/PR sub-tasks
// (source='push_pr') keep the legacy single-artifact behavior. The empty-
// string case covers StartSubTask's historical rows where the schema
// DEFAULT never fired because the INSERT wrote "" explicitly.
func phaseEnabledForSource(source string) bool {
	return source == model.SubTaskSourceManual || source == ""
}

// phaseEnabledForRun is phaseEnabledForSource plus the KIND gate.
//
// A requirement-level Review (task_kind='review') is a MANUAL row — it would
// pass phaseEnabledForSource — but the three-section instruction block would
// be actively harmful there: it asks the reviewer to emit
// <<<UNDERSTANDING>>> / <<<IMPLEMENTATION>>> / <<<SUMMARY>>> fences, which
// both pollutes the review prompt and breaks the trailing-JSON contract the
// report parser relies on (the fenced block would be the last ```json-free
// fence, so extractTrailingJSON's brace-match fallback would still work, but
// the report body would carry three useless sections).
//
// So the tracker is gated OFF for review rows, exactly as it is for auto /
// push_pr rows. The kind check lives in one place so no call site can forget
// it.
func phaseEnabledForRun(kind, source string) bool {
	if kind == model.SubTaskKindReview {
		return false
	}
	return phaseEnabledForSource(source)
}

// subTaskRunSpec bundles the parameters of ONE sub-task run.
//
// It exists because the run has grown two shapes that don't fit the old
// positional signature: the plain implementation sub-task, and the
// requirement-level Review (task_kind='review'), which runs a different
// prompt, a different persona, a different tool set and a different
// terminal bookkeeping. Fifteen positional booleans and strings for that is
// how the two paths get mixed up.
//
// Run stays as a thin wrapper with its historical signature so its two
// callers (wizard_subtask.go / merge.go) keep working untouched; RunReview
// fills the Review-only fields.
type subTaskRunSpec struct {
	// body is the user's free-text sub-task description (the prompt body).
	body string
	// modelOverride wins over the developer role's configured model.
	modelOverride string
	// configIDOverride pins the claude_configs row the run uses.
	configIDOverride string
	// adjust flips the prompt header between "## 子任务" and "## 追加调整".
	adjust bool
	// fork controls the session-derivation strategy (see Run's docstring).
	fork bool
	// continueFork resumes the PREVIOUS attempt's session but writes THIS
	// turn into a FRESH session file (--resume <old> --fork-session
	// --session-id <new>).
	//
	// Why it exists: 「继续执行」 used to resume the row's own session IN PLACE
	// (--resume <old>), so the new turn was appended to the very JSONL the
	// previous attempt wrote. When the previous attempt was an ORPHAN (the
	// backend was killed and the claude child survived), two processes were
	// appending to the same file — the corruption source behind the
	// "agent keeps answering the same thing" report.
	//
	// Forking keeps the inherited history (the model still sees what the
	// previous attempt did) while isolating this turn into its own file.
	//
	// It is deliberately NOT the same as spec.fork: the fork path walks the
	// stale-session candidate chain and silently falls back to another
	// session when the source is gone. 「继续执行」 keeps its hard-fail
	// contract — a missing previous session must surface as an error, not
	// silently redo the work from the developer's session.
	continueFork bool
	// freshSession starts a new session and injects the parent context block.
	freshSession bool
	// bare starts a new session with no context and no role system prompt.
	bare bool
	// parentSourceSID is the parent sub-task's own source_session_id.
	parentSourceSID string
	// reportMode is the report-detail policy (auto / brief / full).
	reportMode string
	// effort is the reasoning-effort tier (claude CLI --effort) the user
	// picked for this run. Empty = fall back to the stage default for the
	// sub-task's kind (see subTaskEffortStage).
	//
	// It lives on the spec rather than on Run's positional signature: Run
	// already takes 13 positional arguments and is called from a dozen
	// places. The plain path leaves it empty and lets the stage default
	// apply; the Review path (which already builds a spec) fills it in.
	effort string

	// ── Review-only fields ────────────────────────────────────────────────
	// taskKind is model.SubTaskKindCode (default) or model.SubTaskKindReview.
	taskKind string
	// promptOverride replaces the whole "## 子任务 + body" prompt assembly.
	// For a Review it is the full review contract prompt
	// (prompt.BuildReviewPrompt + the resolved scope block).
	promptOverride string
	// systemPromptOverride replaces the executor role's persona. For a
	// Review it is the persona of the identity the user picked
	// (roles.key → system_prompt).
	systemPromptOverride string
	// roleKey is the roles.key the run used. Recorded for the audit trail;
	// empty means the executor role (the historical default).
	roleKey string
	// disallowedTools blocks tool names for this run. A Review must not
	// modify the code it is reviewing.
	disallowedTools []string
	// workDirOverride pins the working directory. A Review sets it because
	// its diff scope was resolved BEFORE the run started — the prompt already
	// describes a specific directory's diff, so the run has to read that same
	// directory (see resolveReviewWorkDir).
	workDirOverride string
	// transformReport rewrites the raw model output into the artifact body.
	// For a Review it strips the trailing JSON contract block so the card
	// renders the report body only — the same口径 as the project-level
	// Review's result_md.
	transformReport func(finalResult string) (artifactBody string)
	// onFinished runs after the terminal state has been persisted. For a
	// Review it writes the report back onto the code_reviews row.
	onFinished func(st *model.SubTask, out claudeStreamOutcome, artifactBody string)
}

// extractPRURL scans Claude's free-text finalResult line-by-line and returns
// the first trimmed line beginning with `http://` or `https://`. Returns ""
// when no such line exists.
//
// IMPORTANT: this is intentionally stricter than push_pr_shell.go's
// extractURL — that helper falls back to the full trimmed stdout when no
// URL line is found (because gh/glab/tea always print *something* usable),
// whereas Claude's assistant text frequently contains prose with no URL at
// all, and a full-text fallback would surface arbitrary prose as a "PR link".
// Caller MUST gate this on SubTaskSourcePushPR (push_pr sub-tasks are
// prompt-scoped to git push + gh/glab/tea pr create, so any URL in the
// assistant text is overwhelmingly the PR/MR URL).
func extractPRURL(text string) string {
	for _, line := range strings.Split(text, "\n") {
		line = strings.TrimSpace(line)
		if strings.HasPrefix(line, "http://") || strings.HasPrefix(line, "https://") {
			return line
		}
	}
	return ""
}

// appendPRLineToBody returns body with a trailing "**PR**: <url>" line
// appended (separated by a blank line) — but only when:
//   - url is non-empty
//   - body does NOT already contain url (Claude may already have written
//     the URL inline; skipping avoids duplication)
//
// Exposed as a free function so the contract is unit-testable without
// standing up the full SubTaskRunner / DB stack.
func appendPRLineToBody(body, url string) string {
	if url == "" {
		return body
	}
	if strings.Contains(body, url) {
		return body
	}
	return body + "\n\n**PR**: " + url
}

// feed a single text delta into the tracker. The callback hooks let the
// caller react to phase transitions synchronously — flushing the just-
// closed buffer to DB and pushing the matching SSE event to the job — without
// the tracker needing to know about either. Both callbacks may be nil during
// tests.
//
// OnFlush(prevPhase, markdown) fires once when the tracker transitions AWAY
// from a phase whose buffer has content. The summary phase uses an empty
// onFlush because the buffers are already persisted by FinishWithPhases;
// the same empty onFlush is what keeps understanding/implementation flushes
// happening in lockstep with the live SSE marker the user sees.
//
// OnPhase(newPhase) fires on every transition INTO a new phase, including
// the first marker, so the caller can push a "🧠 任务理解…" / "🔨 实施…" /
// "📋 小结…" header line that the SubTaskPanel uses to flip its
// activePhase spinner.
//
// Markers are matched case-insensitively (the design docs write them in
// uppercase but allow lower) and tolerate surrounding whitespace + a
// leading newline. A marker can be split across two consecutive deltas: the
// tracker keeps a small tail buffer for that case (see matchSentinel). The
// end marker `<<<END>>>` is optional and not actively parsed; the phase
// buffer naturally ends when the next sentinel opens the next phase.
func (p *phaseTracker) feed(delta string, onFlush func(prevPhase, markdown string), onPhase func(newPhase string)) {
	if delta == "" {
		return
	}
	for _, raw := range splitOnSentinels(delta) {
		matched := phaseSentinelKey(raw)
		switch matched {
		case "":
			// Plain text chunk — append to the current phase buffer.
			switch p.active {
			case "":
				// No marker has fired yet. Best-effort R-9-style fallback
				// documented in the design doc: dump any pre-marker text
				// into IMPLEMENTATION so a model that forgets the sentinels
				// entirely still keeps its content visible in the
				// implementation section (rather than the user staring at
				// an empty implementation card).
				p.implementation += raw
				p.implementationBytes += len(raw)
			case "understanding":
				p.understanding += raw
			case "implementation":
				p.implementation += raw
				p.implementationBytes += len(raw)
			case "summary":
				p.summary += raw
			}
		default:
			// Saw a phase marker. summaryGuard short-circuits SUMMARY if
			// the implementation buffer is suspiciously short — see R9.
			if matched == "summary" && p.implementationBytes < phaseTrackerSummaryGuardMinBytes {
				// Treat the matched sentinel as plain text so the literal
				// `<<<SUMMARY>>>` shows up in the buffer where the user can
				// see it; don't transition.
				switch p.active {
				case "":
					p.implementation += raw
					p.implementationBytes += len(raw)
				case "understanding":
					p.understanding += raw
				case "implementation":
					p.implementation += raw
					p.implementationBytes += len(raw)
				case "summary":
					p.summary += raw
				}
				continue
			}
			// Flush the previous phase if it has content.
			prev := p.active
			if prev != "" {
				switch prev {
				case "understanding":
					if onFlush != nil {
						onFlush("understanding", p.understanding)
					}
				case "implementation":
					if onFlush != nil {
						onFlush("implementation", p.implementation)
					}
				case "summary":
					if onFlush != nil {
						onFlush("summary", p.summary)
					}
				}
			}
			p.active = matched
			p.emitEmitted = true
			if onPhase != nil {
				onPhase(matched)
			}
		}
	}
}

// flushBuffers returns a copy of the three buffers (caller may persist).
// emitted reports whether any sentinel was ever matched (so the caller can
// set phase_emitted=1 even when the buffers are all empty — a model that
// emitted markers but no real text is still a "phase path" run).
func (p *phaseTracker) flushBuffers() (understanding, implementation, summary string, emitted bool) {
	return p.understanding, p.implementation, p.summary, p.emitEmitted
}

// phaseSentinelKey returns "understanding" / "implementation" / "summary"
// when raw matches the corresponding `<<<NAME>>>` sentinel (case-insensitive,
// allowing a trailing newline). Returns "" for plain text. Splitting on
// markers is done by splitOnSentinels first, so this function only ever
// sees clean chunks that START with a sentinel — it doesn't have to hunt
// for substrings.
func phaseSentinelKey(raw string) string {
	trim := strings.TrimSpace(raw)
	low := strings.ToLower(trim)
	switch low {
	case "<<<understanding>>>":
		return "understanding"
	case "<<<implementation>>>":
		return "implementation"
	case "<<<summary>>>":
		return "summary"
	}
	return ""
}

// splitOnSentinels walks delta looking for `<<<NAME>>>` markers and splits
// the text around them. The returned chunks are either plain text (no
// marker) or a clean sentinel line. Markers are detected case-insensitively
// and must be preceded by whitespace or the start of the string (so the
// literal `<<<SUMMARY>>>` written by a user body doesn't accidentally
// trigger inside a run of text — it must be on its own line / segment).
//
// The implementation is intentionally regex-free: stream-json text deltas
// can be many per turn and a per-delta regex would be wasted overhead. We
// just look for the byte sequence `<<<` and probe forward for a known
// sentinel name. The performance cost is one byte-walk per delta.
func splitOnSentinels(delta string) []string {
	const open = "<<<"
	var chunks []string
	rest := delta
	for {
		idx := strings.Index(rest, open)
		if idx < 0 {
			if rest != "" {
				chunks = append(chunks, rest)
			}
			return chunks
		}
		// The character before `<<<` must be a newline or the start of the
		// buffer; otherwise it's an embedded literal (e.g. user body) and we
		// keep it as plain text.
		if idx > 0 && rest[idx-1] != '\n' && rest[idx-1] != ' ' && rest[idx-1] != '\t' {
			chunks = append(chunks, rest[:idx+len(open)])
			rest = rest[idx+len(open):]
			continue
		}
		// Emit the prefix as a plain text chunk (only if non-empty).
		if idx > 0 {
			chunks = append(chunks, rest[:idx])
		}
		// Probe the candidate name between `<<<` and the next `>>>`.
		closeIdx := strings.Index(rest[idx+len(open):], ">>>")
		if closeIdx < 0 {
			// No closing `>>>` — treat the rest of the buffer as plain
			// text so we don't drop it. The next delta may complete the
			// marker (the stream-json layer chunks per text_delta, and the
			// split point can fall mid-marker).
			chunks = append(chunks, rest[idx:])
			return chunks
		}
		name := rest[idx+len(open) : idx+len(open)+closeIdx]
		low := strings.ToLower(strings.TrimSpace(name))
		switch low {
		case "understanding", "implementation", "summary":
			// Look for the newline that closes the marker line (so a
			// hypothetical `<<<SUMMARY>>>foo` doesn't match).
			end := idx + len(open) + closeIdx + 3
			if end < len(rest) && rest[end] != '\n' && rest[end] != ' ' && rest[end] != '\t' {
				// Suffix junk — keep as plain text.
				chunks = append(chunks, rest[:idx])
				rest = rest[idx:]
				continue
			}
			chunks = append(chunks, rest[idx:end])
			rest = rest[end:]
		default:
			// Some other `<<<...>>>` shape — treat as plain.
			chunks = append(chunks, rest[:idx+len(open)])
			rest = rest[idx+len(open):]
		}
	}
}

// phaseSectionEvent / phaseEvent are LogLine shapes the SubTaskPanel uses
// to identify which section is filling live. They live as constants so the
// frontend (which mirrors them in components/SubTaskPanel.tsx) and the
// backend agree on the magic strings.
const (
	logTypePhaseSection = "phase_section"
)

// phaseLabelFor returns the SSE label string the SubTaskPanel matches against
// to flip its activePhase spinner. Emoji prefixes are the discriminator;
// SubTaskPanel parses the FIRST byte-prefix to decide which card is active.
// Keep these in lockstep with components/SubTaskPanel.tsx's emoji map.
func phaseLabelFor(phase string) string {
	switch phase {
	case "understanding":
		return "🧠 任务理解"
	case "implementation":
		return "🔨 实施"
	case "summary":
		return "📋 小结"
	}
	return ""
}

// SubTaskRunner is the shared sub-task executor. It holds the dependencies
// required to spawn a child claude CLI subprocess for a sub_tasks row and
// persist the terminal artifact. Both WizardHandler (manual sub-tasks / auto-
// orchestrated children) and MergeHandler (push + PR sub-task) inject this so
// the runtime semantics stay in one place: any caller creating a
// sub-task row can launch it via Run without re-implementing the goroutine.
//
// Lifecycle (the same as the original WizardHandler.runSubTask):
//  1. Caller inserts a pending sub_tasks row + pre-mints a session id + creates
//     a JobStore job (see NewPendingSubTask for a one-shot helper that does all
//     three). The row's source_session_id must already be set so Run can fork
//     the right parent session.
//  2. Call Run in a goroutine. Run does MarkRunning, spawns the claude CLI
//     with full tool use (executor role persona), parses stream-json events
//     into the job, and on completion writes the Markdown artifact + token
//     usage + cost into sub_tasks.artifact / token columns and finishes the
//     job.
//
// The model is resolved as: explicit modelOverride > developer role's
// configured model. Pass "" through modelOverride to fall back to the role's
// configured model (which itself may be empty → CLI default).
type SubTaskRunner struct {
	projectSvc *service.ProjectService
	subTaskSvc *service.SubTaskService
	// reqSvc bumps the parent requirement's updated_at on terminal sub-task
	// transitions (done/error/stopped) so the "last active time" reflects
	// every visible activity, not just status changes.
	reqSvc    *service.RequirementService
	jobs      *store.JobStore
	llm       *llm.Gateway
	roleSvc   *service.RoleService
	jobLogSvc *service.JobLogService
	claudeCfg *service.ClaudeConfigService
	usageSvc  usageRecorder
	// remoteCoding is set by the wizard handler at construction time so the
	// runner can dispatch children to the requirement's Agent server without
	// importing wizard.go (which would create a circular dep). Nil keeps every
	// child local; a non-nil value is required to honor dev_source="agent".
	remoteCoding func(*remoteCodingInput) claudeStreamOutcome
	skillSvc     *service.SkillService
	// platformSvc resolves the platform token bound to the requirement's project
	// so Run can inject HTTPS git credentials + committer identity into the
	// locally-spawned claude subprocess (see gitCredentialEnv). Nil keeps every
	// child on ambient credentials — preserved behaviour for handlers that
	// don't construct one with this field wired.
	platformSvc *service.PlatformTokenService
	// agentSvrSvc resolves the Agent server a requirement was developed on.
	// When the parent requirement carries an agent_server_id, Run dispatches
	// the child to that server instead of spawning a local CLI — the child's
	// working tree lives on the agent host, so a local run would edit a stale
	// (or missing) checkout. Nil keeps every child local.
	agentSvrSvc *service.AgentServerService
	// attachSvc is used to inject the parent requirement's attachment
	// manifest into the sub-task prompt so the child Claude can read the
	// same evidence as the wizard stages. Optional — when nil the entire
	// attachment-injection block is skipped, mirroring how WizardHandler
	// guards against an un-wired service. Wired from main via
	// SetAttachmentSvc so we don't have to grow NewSubTaskRunner's already
	// long parameter list.
	attachSvc *service.AttachmentService
	// dirSvc holds the directories the user authorized Claude to read for the
	// parent requirement (the --add-dir grants). Wired from main via
	// SetRequirementDirSvc; nil keeps every child on the pre-feature
	// behavior (no grant, no prompt block).
	dirSvc *service.RequirementDirService
	// runSem caps the number of claude CLI subprocesses that may be alive
	// at once ACROSS ALL PROJECTS — the process-wide OOM ceiling. Buffered
	// channel used as a counting semaphore: every Run acquires a slot on entry
	// (blocking when full) and releases on return. Sized by NewSubTaskRunner's
	// runConcurrency argument (env NOVA_SUBTASK_CONCURRENCY; default
	// DefaultSubTaskConcurrency). Shared with the orchestration queue when main
	// passes the same channel in, so the two dispatch paths share one ceiling.
	runSem chan struct{}
	// limiter is the PER-PROJECT admission gate, shared with the orchestration
	// queue. It is taken BEFORE runSem (same order on both paths, so the two
	// can't deadlock) and is what makes every sub-task — manual 重做/继续
	// included — queue behind its project's configured concurrency instead of
	// fanning out per click.
	limiter *service.ProjectLimiter
	// wtLimiter is the PER-WORKING-DIRECTORY admission gate, shared with the
	// orchestration queue.
	//
	// The project gate answers "how many children may this project run at
	// once"; this one answers "may two children write into the SAME
	// directory at once" — and the answer is always no. Two sub-tasks of the
	// same requirement share one worktree, so with the project cap at 2 they
	// used to run concurrently and both write the same files; each child's
	// probe result was then invalidated by the sibling's edit, which is what
	// made the model re-verify and re-state its conclusion over and over.
	//
	// It is taken LAST (project → runSem → worktree) on every dispatch path,
	// so the two paths can't deadlock against each other.
	wtLimiter *service.WorktreeLimiter
	// settingSvc supplies the per-project concurrency on each Run so a settings
	// change applies to the next dispatch without a restart. Nil keeps whatever
	// cap the limiter was constructed with.
	settingSvc *service.SettingService
}

// worktreeGateKey derives the key under which a run must serialize against
// its siblings: the directory the run will write into.
//
// It deliberately does NOT create or stat the worktree — the gate is taken
// BEFORE the run resolves its working directory, and creating a git worktree
// while a sibling holds the same directory would race on the git index.
//
// The derivation mirrors the working-directory resolution below:
//
//   - the requirement's persisted worktree path, when it has one (the normal
//     case: every sub-task of that requirement shares it);
//   - the requirement id, when the worktree will be created on demand (the
//     path is derived from the requirement's branch, so it is unique per
//     requirement — the key still separates two requirements);
//   - the requirement id as the fallback for a no-branch requirement with no
//     worktree (it runs in the project checkout, shared with every OTHER
//     no-branch requirement of that project — see the warning the runner
//     prints for that legacy case).
//
// An empty requirement yields "", which means "no gate" (nothing is known
// about where the run will land).
func (r *SubTaskRunner) worktreeGateKey(req *model.Requirement) string {
	if req == nil {
		return ""
	}
	if p := strings.TrimSpace(req.WorktreePath); p != "" {
		return p
	}
	return "req:" + req.ID
}

// NewSubTaskRunner wires the shared sub-task executor. All dependencies are
// required (the runner will panic-via-nil-deref if any is missing — same
// convention as the handler constructors, which all assume a fully wired main).
//
// runConcurrency caps how many concurrent Run invocations can hold a slot
// process-wide. Pass 0 to use DefaultSubTaskConcurrency; pass a positive int to
// override (env NOVA_SUBTASK_CONCURRENCY is the intended source). Negative
// values are treated as 0. Pass a non-nil globalSem instead to SHARE that
// ceiling with the orchestration queue (main does); runConcurrency is then only
// used as the fallback size when globalSem is nil.
//
// limiter is the per-project gate (shared with the orchestration queue) and
// settingSvc refreshes its cap per Run; both may be nil in tests, in which case
// the runner falls back to a private limiter at the default cap.
func NewSubTaskRunner(
	projectSvc *service.ProjectService,
	subTaskSvc *service.SubTaskService,
	reqSvc *service.RequirementService,
	jobs *store.JobStore,
	llm *llm.Gateway,
	roleSvc *service.RoleService,
	jobLogSvc *service.JobLogService,
	claudeCfg *service.ClaudeConfigService,
	usageSvc usageRecorder,
	skillSvc *service.SkillService,
	platformSvc *service.PlatformTokenService,
	agentSvrSvc *service.AgentServerService,
	remoteCoding func(*remoteCodingInput) claudeStreamOutcome,
	runConcurrency int,
	globalSem chan struct{},
	limiter *service.ProjectLimiter,
	settingSvc *service.SettingService,
) *SubTaskRunner {
	if runConcurrency <= 0 {
		runConcurrency = DefaultSubTaskConcurrency
	}
	if globalSem == nil {
		globalSem = make(chan struct{}, runConcurrency)
	}
	if limiter == nil {
		limiter = service.NewProjectLimiter(service.DefaultSubTaskProjectConcurrency)
	}
	return &SubTaskRunner{
		agentSvrSvc:  agentSvrSvc,
		projectSvc:   projectSvc,
		subTaskSvc:   subTaskSvc,
		reqSvc:       reqSvc,
		jobs:         jobs,
		llm:          llm,
		roleSvc:      roleSvc,
		jobLogSvc:    jobLogSvc,
		claudeCfg:    claudeCfg,
		usageSvc:     usageSvc,
		skillSvc:     skillSvc,
		platformSvc:  platformSvc,
		remoteCoding: remoteCoding,
		runSem:       globalSem,
		limiter:      limiter,
		wtLimiter:    service.NewWorktreeLimiter(),
		settingSvc:   settingSvc,
	}
}

// SetWorktreeLimiter injects the SHARED per-working-directory gate.
//
// It must be the SAME instance the orchestration queue uses, otherwise the two
// dispatch paths would each hold their own gate and a manual sub-task could
// still run concurrently with an orchestrated child in the same worktree —
// which is the exact "two agents, one directory" case the gate exists for.
//
// Passing nil restores the runner's private gate (tests / single-path use).
func (r *SubTaskRunner) SetWorktreeLimiter(l *service.WorktreeLimiter) {
	if l == nil {
		l = service.NewWorktreeLimiter()
	}
	r.wtLimiter = l
}

// SetRemoteCoding injects WizardHandler.runRemoteCoding after construction.
// main builds the wizard handler with the runner, and the runner needs the
// wizard's remote path, so the reference is wired once both exist rather than
// forcing a constructor cycle. Passing nil disables remote dispatch (children
// always run locally).
func (r *SubTaskRunner) SetRemoteCoding(fn func(*remoteCodingInput) claudeStreamOutcome) {
	r.remoteCoding = fn
}

// Gateway exposes the claude gateway the runner dispatches with.
//
// The requirement-level Review handler drives its rounds THROUGH this
// runner, but it still has to resolve the reasoning-effort tier (the
// gateway owns the "user pick > configured stage default > built-in
// default" chain). Rather than adding an eleventh constructor parameter to
// both types, the handler asks the runner for the gateway it already uses —
// so both sides provably share one instance, and therefore one effort
// provider and one settings snapshot.
func (r *SubTaskRunner) Gateway() *llm.Gateway {
	if r == nil {
		return nil
	}
	return r.llm
}

// SetAttachmentSvc injects the shared attachment service used to render the
// parent requirement's attachment manifest into the sub-task prompt. Wired
// by main right after SetRemoteCoding so the existing constructor
// (NewSubTaskRunner) keeps its current parameter list. Passing nil
// disables attachment injection — the child sees the same prompt the old
// (pre-attachment) runner would have produced, which keeps tests that
// construct SubTaskRunner by hand working unchanged.
func (r *SubTaskRunner) SetAttachmentSvc(svc *service.AttachmentService) {
	r.attachSvc = svc
}

// SetRequirementDirSvc injects the service holding the directories the user
// authorized Claude to read for a requirement. The child sub-task inherits
// the grant (and the prompt block naming the directories), so a child that
// needs to check a log directory can actually reach it.
//
// Passing nil disables both — the child then sees exactly the prompt and
// the CLI argv it saw before the feature existed.
func (r *SubTaskRunner) SetRequirementDirSvc(svc *service.RequirementDirService) {
	r.dirSvc = svc
}

// NewPendingSubTask is a convenience that performs the three pre-Run writes
// (insert the sub_tasks row, persist the pre-minted session id, persist the
// JobStore job id) and returns the row + the job + the newSID that was
// persisted. It does NOT call MarkRunning — that happens inside Run when the
// goroutine actually spawns the CLI, so a crash between NewPendingSubTask
// and the goroutine launch leaves the row in "pending" (RecoverInterrupted
// will surface it as interrupted on restart).
//
// title falls back to truncateForTitle(prompt, 40) when empty so the
// SubTaskPanel always has a card header to render.
//
// modelDisplay is persisted up-front so the SubTaskPanel can show the model
// badge from the moment the row is visible (before MarkRunning stamps anything
// else). Pass "" when the model is unspecified.
//
// sessionMode persists the user-picked conversation-threading policy on the
// row (see model.SubTaskSessionMode*). Pass "" to let SubTaskService.Create
// default to "fork" (the legacy StartSubTask behavior, and the value auto-
// orchestrated children always take).
//
// reportMode persists the user-picked (or default) report-detail policy on
// the row (see model.SubTaskReportMode*). "auto" is stored verbatim; Run
// resolves it into brief|full at dispatch time and writes the resolved value
// back so the card chip and the finished-render branch agree on what ran.
// Pass "" to let SubTaskService.Create default to "auto".
//
// mode persists the row's execution mode (see model.SubTaskMode*). "plan"
// makes the first run read-only: it produces an implementation plan instead
// of touching code, and the user converts the row to "auto" afterwards to run
// the implementation phase. Pass "" to let SubTaskService.Create default to
// "auto" — every dispatch path other than the manual "方案先行" entry point
// does exactly that, so orchestrated / push_pr / Review children are
// unaffected.
func (r *SubTaskRunner) NewPendingSubTask(reqID, title, prompt, modelDisplay, sourceSID, agentServerID, sessionMode, parentSubtaskID, reportMode, mode string) (*model.SubTask, *store.Job, string, error) {
	st, err := r.subTaskSvc.Create(reqID, title, prompt, modelDisplay, sourceSID, "", 0, agentServerID, sessionMode, parentSubtaskID, "", reportMode, mode)
	if err != nil {
		return nil, nil, "", err
	}
	newSID := util.NewUUID()
	if perr := r.subTaskSvc.UpdateSession(st.ID, newSID, sourceSID); perr != nil {
		log.Printf("[sub-task] failed to persist session for %s: %v", st.ID, perr)
	}
	job := r.jobs.Create(reqID)
	job.SetType("sub_task") // Jobs board: type label
	if perr := r.subTaskSvc.UpdateJobID(st.ID, job.ID); perr != nil {
		log.Printf("[sub-task] failed to persist job_id for %s: %v", st.ID, perr)
	}
	if modelDisplay != "" {
		if perr := r.subTaskSvc.UpdateModel(st.ID, modelDisplay); perr != nil {
			log.Printf("[sub-task] failed to persist model for %s: %v", st.ID, perr)
		}
		st.Model = modelDisplay
	}
	return st, job, newSID, nil
}

// AcquireGates takes the same two admission gates Run uses — the per-project
// limiter then the process-wide runSem — so a non-Claude sub-task (the shell
// push/PR job, see handler/push_pr_shell.go) honors the exact same project-
// concurrency cap as LLM children. Without this, a parallel shell push could
// race another requirement's git operations on the same checkout / git index
// lock. The returned release func frees both gates (idempotent — safe to call
// once). The job gets "⏳ 排队中…" frames while it waits, mirroring Run so the
// SubTaskPanel card reads identically regardless of execution backend.
//
// Gate ORDER matters (limiter before runSem, same as Run) so this path can
// never deadlock against the orchestration queue or Run. The cap is refreshed
// from settings first so a just-saved subtask.concurrency value applies here
// too.
func (r *SubTaskRunner) AcquireGates(projectID string, job *store.Job) (release func()) {
	if r.settingSvc != nil {
		if conc, _, _, cerr := r.settingSvc.SubTaskConfig(); cerr == nil {
			r.limiter.SetMax(conc)
		} else {
			log.Printf("[sub-task] read sub-task settings: %v (keeping cap %d)", cerr, r.limiter.Max())
		}
	}
	if !r.limiter.TryAcquire(projectID) {
		job.Append(store.LogLine{Type: "phase", Content: fmt.Sprintf("⏳ 排队中（当前项目并发上限 %d 已满）...", r.limiter.Max())})
		for !r.limiter.TryAcquire(projectID) {
			time.Sleep(750 * time.Millisecond)
		}
	}
	select {
	case r.runSem <- struct{}{}:
		// slot acquired immediately
	default:
		job.Append(store.LogLine{Type: "phase", Content: fmt.Sprintf("⏳ 等待空闲 worker slot（进程并发上限 %d 已满）...", cap(r.runSem))})
		r.runSem <- struct{}{}
	}
	once := false
	return func() {
		if once {
			return
		}
		once = true
		r.limiter.Release(projectID)
		<-r.runSem
	}
}

// resolveEffectiveAgentServer returns the environment a sub-task actually runs
// in — the SINGLE source of truth for both dispatch paths (SubTaskRunner.Run
// for manual / merge children and WizardHandler.ExecuteOrchestratedChild for
// auto-orchestrated children). Reading it in one place is what keeps the
// SubTaskPanel card (which renders EffectiveAgentServerID, resolved by
// SubTaskService.attachEffectiveEnv) and the actual claude dispatch from
// drifting apart when the requirement's environment changes after the row was
// created.
//
// Resolution order:
//   - st.EffectiveAgentServerID != ""  → the server-resolved value (already
//     carries the legacy-NULL fallback applied by attachEffectiveEnv).
//   - st.AgentServerIDSet              → the row's own raw value. This branch is
//     load-bearing twice over:
//     (a) it is the ONLY branch the orchestrated path ever takes, because
//     OrchestrationQueue reaches us through ClaimNextPending, which re-selects
//     the row via scanSubTask and never runs attachEffectiveEnv — so
//     EffectiveAgentServerID is always "" there even for a remote child. Falling
//     through to the parent lookup on that path would send the child to the
//     local checkout while its card showed a remote server.
//     (b) it preserves an explicit 本地 choice: an empty value on a row written
//     after the column existed means the user deliberately picked 本地 and MUST
//     NOT fall back to a remote parent, or the override would be silently
//     redirected back to that remote host.
//   - otherwise (legacy row read before the column existed, NULL) → fall back
//     to the parent requirement's agent_server_id.
func resolveEffectiveAgentServer(st *model.SubTask, req *model.Requirement) string {
	if st != nil {
		if st.EffectiveAgentServerID != "" {
			return st.EffectiveAgentServerID
		}
		if st.AgentServerIDSet {
			return st.AgentServerID
		}
	}
	if req == nil {
		return ""
	}
	return req.AgentServerID
}

// appendCrossEnvHint surfaces the execution-consistency caveat when a sub-task
// runs on a different environment than the main task. Shared by Run and
// ExecuteOrchestratedChild so the wording lives in exactly one place.
//
// The wording depends on the requirement's code-transport mode
// (requirements.sync_mode, see service.SyncModeRemote / SyncModeLocal):
//   - SyncModeRemote (""): the remote worker clones/reuses a worktree sourced
//     from origin, so unpushed local changes are NOT visible there.
//   - SyncModeLocal ("local"): the code travels as a git bundle whose source
//     (up) and destination (down, after every round) is the LOCAL isolated
//     worktree. Unpushed local changes DO travel with it, and a locally-run
//     sub-task sees whatever the last sync-back landed.
//
// No-op when the two environments match, or when job is nil (defensive — the
// orchestrated path assigns job slightly later than the early-exit guards).
func appendCrossEnvHint(job *store.Job, effectiveServerID, parentServerID, syncMode string) {
	if job == nil || effectiveServerID == parentServerID {
		return
	}
	localSync := syncMode == service.SyncModeLocal
	switch {
	case effectiveServerID == "":
		// Sub-task runs locally while the main task runs on an Agent server.
		content := "ℹ️ 本子任务在「本地」执行（与主任务环境不同），仅能看到本地工作区/已推送到该需求分支的代码，主任务环境中未推送的改动不会带过来。"
		if localSync {
			content = "ℹ️ 本子任务在「本地」执行（与主任务环境不同）：本需求为本地仓库同步模式，主任务的代码每轮以 git bundle 回落到本地隔离 worktree，本地子任务看到的是最近一次同步后的状态。"
		}
		job.Append(store.LogLine{Type: "message", Content: content})
	case localSync:
		job.Append(store.LogLine{Type: "message", Content: "ℹ️ 本子任务在 Agent Server 执行（与主任务环境不同），代码以本地同步方式（git bundle）传输到该服务器，本地工作区未推送的改动会一并带过去。"})
	default:
		job.Append(store.LogLine{Type: "message", Content: "ℹ️ 本子任务在 Agent Server 执行（与主任务环境不同），将从 origin 检出该需求分支，未推送的改动不会带过来。"})
	}
}

// Run spawns the claude CLI subprocess for a sub-task row and writes the
// final artifact to sub_tasks.artifact on completion.
//
// body is the user's free-text sub-task description (becomes the prompt body).
// modelOverride, when non-empty, wins over the developer role's configured
// model. adjust flips the prompt header between "## 子任务" and "## 追加调整"
// so the child agent's contextualization stays consistent with the wizard's
// manual sub-task composer. fork controls the session-derivation strategy:
//   - fork=true  → mint a brand-new session id and `--fork-session` off the
//     parent. This is the original Redo / StartSubTask / AdjustSubTask path;
//     the child inherits the parent's conversation context but executes in
//     a fresh JSONL session so a previous failure trace doesn't pollute it.
//   - fork=false → reuse the parent's existing session_id (no fork, no new
//     JSONL). This is the Continue path: `--resume <parent.SessionID>` runs
//     the child in the same line of conversation the previous attempt left
//     off in, appending to the existing artifact log. Used by ContinueSubTask
//     so the user can pick up an interrupted sub-task without losing the
//     partial work the previous run had already produced on disk.
//
// For the remote-coding branch (Agent server dispatch) the runner still hands
// the newSID/ForkSessionID to the helper unchanged; the remote worker reads
// the same flags. Stop is not exposed for remote runs in v1 — StopSubTask
// short-circuits with 501 STOP_REMOTE_NOT_SUPPORTED before reaching the
// runner, so the runner's remote branch is allowed to leave SetCmd unset.
//
// Side effects on success:
//   - sub_tasks.status transitions to running (via MarkRunning)
//   - the spawned JobStore job is appended with live phase/message lines
//   - on completion, sub_tasks.artifact is filled with a Markdown report
//     wrapping the claude finalResult, and job.Finish is called
//
// Pre: the sub_tasks row is already created with status=pending and has
// its source_session_id populated. NewPendingSubTask should be used to set
// that up; see StartSubTask in wizard.go for the canonical ordering.
//
// body is the user's free-text sub-task description (becomes the prompt body).
// modelOverride, when non-empty, wins over the developer role's configured
// model. adjust flips the prompt header between "## 子任务" and "## 追加调整"
// so the child agent's contextualization stays consistent with the wizard's
// manual sub-task composer.
//
// parentSourceSID is the parent sub-task's own source_session_id (i.e. the
// session the parent was itself forked from). AdjustSubTask / RedoSubTask
// pass the parent's row's SourceSessionID; StartSubTask and orchestrated
// children pass "" (they have no sub-task parent). The local-path fallback
// loop uses it as the second candidate when the primary source's JSONL is
// missing on disk, walking up the chain: sourceSID → parentSourceSID →
// req.CodingSessionID.
func (r *SubTaskRunner) Run(
	req *model.Requirement,
	st *model.SubTask,
	job *store.Job,
	newSID string,
	sourceSID string,
	body string,
	modelOverride string,
	configIDOverride string,
	adjust bool,
	fork bool,
	freshSession bool,
	bare bool,
	parentSourceSID string,
	reportMode string,
) {
	r.RunFix(req, st, job, newSID, sourceSID, body, modelOverride, configIDOverride,
		adjust, fork, freshSession, bare, parentSourceSID, reportMode, nil)
}

// RunFix executes an implementation sub-task and reports its terminal state
// to a caller-supplied hook.
//
// It is Run with exactly ONE addition: the onFinished callback, which fires
// after the terminal state has been persisted (the same moment the Review
// path's report write-back fires). The requirement-level Review's
// auto-iteration chain needs it — the chain advances when ALL of a round's
// fix sub-tasks are done, and the hook is how the chain learns that without
// polling.
//
// Every other parameter is identical to Run's, and Run delegates here, so the
// manual path and the automatic path can never drift into running the same
// fix differently.
func (r *SubTaskRunner) RunFix(
	req *model.Requirement,
	st *model.SubTask,
	job *store.Job,
	newSID string,
	sourceSID string,
	body string,
	modelOverride string,
	configIDOverride string,
	adjust bool,
	fork bool,
	freshSession bool,
	bare bool,
	parentSourceSID string,
	reportMode string,
	onFinished func(st *model.SubTask, out claudeStreamOutcome, artifactBody string),
) {
	r.run(req, st, job, newSID, sourceSID, subTaskRunSpec{
		body:             body,
		modelOverride:    modelOverride,
		configIDOverride: configIDOverride,
		adjust:           adjust,
		fork:             fork,
		freshSession:     freshSession,
		bare:             bare,
		parentSourceSID:  parentSourceSID,
		reportMode:       reportMode,
		taskKind:         model.SubTaskKindCode,
		onFinished:       onFinished,
	})
}

// RunContinue re-runs an interrupted sub-task, resuming the PREVIOUS
// attempt's session but writing this turn into a FRESH session file
// (--resume <old> --fork-session --session-id <new>).
//
// Why the fork instead of the historical in-place resume:
//
//   - The previous attempt's jsonl may still be held open by an ORPHANED
//     claude process (a backend that was SIGKILLed leaves the child
//     running). Appending to that file from a second process is what
//     corrupted the transcript in the first place — and it is why the agent
//     "kept answering the same thing": every turn re-read a transcript that
//     two writers were interleaving into.
//   - Forking still hands the model the previous attempt's conversation, so
//     it knows what was already done; the isolation is only about WHERE the
//     new turn is written.
//
// The stale-session hard-fail contract is preserved: a missing previous
// session surfaces as an error (the user picks 重做), it does not silently
// redo the work from the developer's session.
func (r *SubTaskRunner) RunContinue(
	req *model.Requirement,
	st *model.SubTask,
	job *store.Job,
	newSID string,
	sourceSID string,
	body string,
	modelOverride string,
	configIDOverride string,
	parentSourceSID string,
	reportMode string,
) {
	r.run(req, st, job, newSID, sourceSID, subTaskRunSpec{
		body:             body,
		modelOverride:    modelOverride,
		configIDOverride: configIDOverride,
		continueFork:     true,
		parentSourceSID:  parentSourceSID,
		reportMode:       reportMode,
		taskKind:         model.SubTaskKindCode,
	})
}

// RunReview executes a requirement-level Review sub-task.
// It reuses the ENTIRE execution skeleton of a normal sub-task — the project
// gate, the process-wide semaphore, the worktree resolution, the credential
// injection, the streaming, the token accounting — and only swaps the three
// things that are genuinely different:
//
//   - the prompt (the review contract instead of "## 子任务 + body"),
//   - the persona (the identity the user picked instead of the executor),
//   - the terminal bookkeeping (the report is written back onto the
//     code_reviews row, not just into sub_tasks.artifact).
//
// Re-implementing any of the execution machinery would guarantee that the
// two paths drift — the Review would miss the worktree drift guard, the
// queue, or the credential injection, and the difference would only show up
// in production.
func (r *SubTaskRunner) RunReview(req *model.Requirement, st *model.SubTask, job *store.Job, newSID, sourceSID string, spec subTaskRunSpec) {
	spec.taskKind = model.SubTaskKindReview
	// A Review never resumes in place and never uses the bare CLI mode:
	// it starts a fresh session (forked from the requirement's coding session
	// only when the user explicitly asked for it) so the reviewer sees the
	// code with an independent mind.
	spec.adjust = false
	spec.bare = false
	r.run(req, st, job, newSID, sourceSID, spec)
}

// promptPreview picks the text shown in the job log's "📝 提示词" line.
//
// A Review's real prompt is the whole review contract (thousands of
// characters), and its `body` is empty — logging the body would show
// nothing useful, so the override's first lines stand in for it.
func promptPreview(body, override string) string {
	if strings.TrimSpace(override) != "" {
		return override
	}
	return body
}

// subTaskEffortStage maps a sub-task to the pipeline stage its reasoning
// depth belongs to, which decides the default tier when the user picked
// none.
//
// The mapping mirrors where the sub-task sits in the product's flow:
//
//   - a Review sub-task grades other people's work → "其他任务"
//   - a push_pr / push_base sub-task commits and opens a PR → "提交推送"
//   - everything else writes code → "开发实现"
func subTaskEffortStage(st *model.SubTask, spec subTaskRunSpec) string {
	if spec.taskKind == model.SubTaskKindReview {
		return llm.StageOther
	}
	if st != nil {
		switch st.Source {
		case model.SubTaskSourcePushPR, model.SubTaskSourcePushBase:
			return llm.StageCommit
		}
	}
	return llm.StageCoding
}

// subTaskFinishHooks are the terminal-bookkeeping extensions a run can
// install. They exist so the shared finish path stays generic: a plain
// sub-task passes an empty struct, a Review passes the two callbacks it
// needs. Keeping them out of the positional signature means the finish path
// doesn't grow a "is this a review?" branch every time a new kind appears.
type subTaskFinishHooks struct {
	// transformReport rewrites the raw model output into the artifact body.
	transformReport func(finalResult string) (artifactBody string)
	// onFinished runs after the terminal state has been persisted.
	onFinished func(st *model.SubTask, out claudeStreamOutcome, artifactBody string)
}

// run is the shared body of Run / RunReview. Every branch that differs
// between the two kinds is keyed off spec.taskKind, so the two paths can
// never grow a subtly different execution model.
func (r *SubTaskRunner) run(
	req *model.Requirement,
	st *model.SubTask,
	job *store.Job,
	newSID string,
	sourceSID string,
	spec subTaskRunSpec,
) {
	isReview := spec.taskKind == model.SubTaskKindReview
	// The plan phase is keyed off the ROW (see subTaskPlanMode). A Review row
	// is never a plan row: CreateReviewTask does not write the column, and
	// the two execution models (review contract vs implementation contract)
	// are mutually exclusive.
	planMode := !isReview && subTaskPlanMode(st)
	planPermissionMode := subTaskPlanPermissionMode(st)
	body := spec.body
	modelOverride := spec.modelOverride
	configIDOverride := spec.configIDOverride
	adjust := spec.adjust
	fork := spec.fork
	continueFork := spec.continueFork
	freshSession := spec.freshSession
	bare := spec.bare
	parentSourceSID := spec.parentSourceSID
	reportMode := spec.reportMode
	// attemptSID is the session id THIS attempt owns on the row. The
	// terminal write uses it as a compare-and-set guard (FinishForSession),
	// so a late write from a superseded goroutine cannot clobber the
	// artifact / token / status of the attempt that replaced it.
	//
	// It starts as the pre-minted newSID (the id the dispatcher stamped on
	// the row) and is updated wherever the run re-stamps the row with a
	// different session id (the stale-session fallback chain, the
	// fresh-session fallback, the remote path's CLI-reported id).
	attemptSID := newSID
	// Reasoning effort (claude CLI --effort). Resolved HERE — at dispatch
	// time — so a settings change takes effect on the next run without
	// touching the row. The precedence is: the user's explicit pick (spec)
	// > the tier the row already carries > the configured stage default >
	// the built-in stage default.
	//
	// The row's stored tier is the fallback for a run that carries no
	// explicit pick (the orchestration queue). The UI-driven paths always
	// carry one — the tier picker always holds a concrete value — so they
	// follow the CONFIGURED stage default instead of being pinned to the
	// last run's tier.
	//
	// The resolved tier is written back onto the row so the sub-task card
	// can show what actually ran.
	effortPick := spec.effort
	if effortPick == "" {
		effortPick = st.Effort
	}
	st.Effort = resolveEffort(r.llm, effortPick, subTaskEffortStage(st, spec))
	if r.subTaskSvc != nil {
		if perr := r.subTaskSvc.UpdateEffort(st.ID, st.Effort); perr != nil {
			log.Printf("[sub-task] UpdateEffort warn for %s: %v", st.ID, perr)
		}
	}
	// The terminal-bookkeeping extensions this run installs. A plain
	// sub-task installs nothing; a Review installs the report rewrite + the
	// write-back onto its code_reviews row.
	finishHooks := subTaskFinishHooks{
		transformReport: spec.transformReport,
		onFinished:      spec.onFinished,
	}
	// Best-effort persistence: backend restart mid-run won't lose the log.
	defer func() {
		lines, status, exitCode := job.Snapshot()
		log.Printf("[sub-task] defer-Save job_id=%s req_id=%s sub_task_id=%s status=%s exit=%d kind=%s lines=%d", job.ID, st.RequirementID, st.ID, status, exitCode, job.ErrorKind, len(lines))
		if perr := r.jobLogSvc.Save(job.ID, st.RequirementID, string(status), exitCode, job.StartedAt, job.FinishedAt, lines, job.Model, job.ErrorKind); perr != nil {
			log.Printf("[sub-task] failed to persist job log %s: %v", job.ID, perr)
		} else {
			log.Printf("[sub-task] defer-Save OK job_id=%s", job.ID)
		}
	}()
	// Terminal-state fallback (same rationale as the coding goroutine in
	// wizard_coding.go): a panic in this goroutine used to take the whole nova
	// process down (unrecovered), and any early return left the job running
	// forever, so the sub-task card spun on "streaming" with no way out.
	//
	// Ordering: registered AFTER the Save defer above and BEFORE the runSem
	// release below. LIFO therefore gives runSem release → this fallback → Save,
	// which is what we want on both counts: the semaphore is freed before the
	// (possibly verbose) fallback runs, and Save is last so the persisted
	// snapshot is always terminal.
	//
	// Scope note: covers panics and early returns only — a goroutine blocked in
	// an unbounded SFTP/HTTP call never reaches its defers. Those call sites are
	// guarded by timeouts (see wizard_remote.go).
	defer func() {
		if rec := recover(); rec != nil {
			// Named `rec`, not `r`: `r` is this method's receiver.
			log.Printf("[sub-task] panic recovered in job %s (sub_task %s): %v\n%s", job.ID, st.ID, rec, debug.Stack())
			job.Append(store.LogLine{Type: "error", Content: "❌ 内部异常，任务已中止: " + fmt.Sprint(rec)})
			// A panic skips finishSubTask entirely, so the row would stay
			// 'running' forever and the requirement page's Review card would
			// spin indefinitely. Close the row here and run the terminal
			// hooks, so a requirement-level Review lands in 'error' instead
			// of hanging.
			diag := "❌ 内部异常，任务已中止: " + fmt.Sprint(rec)
			if perr := r.subTaskSvc.Finish(st.ID, model.SubTaskStatusError, diag, "", model.SubTaskTokens{}, 0, time.Time{}); perr != nil {
				log.Printf("[sub-task] failed to persist panic finish for %s: %v", st.ID, perr)
			}
			if spec.onFinished != nil {
				spec.onFinished(st, claudeStreamOutcome{errMsg: diag}, diag)
			}
		}
		// Never leave the job in JobRunning. Idempotent Finish makes the happy
		// path (the run already Finished) a no-op here.
		if _, status, _ := job.Snapshot(); status == store.JobRunning {
			job.Finish(1, store.JobError)
		}
	}()

	// Admission, two gates in a fixed order (same order the orchestration queue
	// uses, so they can never deadlock against each other):
	//
	//  1. the PER-PROJECT gate — "子任务从项目的角度排队": one project may have
	//     at most `subtask.concurrency` children in flight, while other
	//     projects keep running in parallel. Every manual entry point
	//     (StartSubTask / Adjust / 重做 / 继续) funnels through Run, so manual
	//     recovery queues behind exactly the same cap as automatic dispatch.
	//  2. the process-wide ceiling — unlimited concurrency tips the OS OOM /
	//     macOS jetsam killer into SIGKILLing the parent nova process (a signal
	//     Go cannot intercept: the "system exits for no reason" symptom).
	//
	// Unlike the tick loop (which must not block and defers to its next pass),
	// this path waits: the user clicked, so the sub-task should eventually run.
	// Polling rather than a condition variable because the cap itself is
	// mutable and sub-tasks last minutes — a sub-second poll is free by
	// comparison. Both waits log into the job panel so the user sees a queue,
	// not a frozen UI.
	//
	// Refresh the cap from settings first so a just-saved value applies to this
	// dispatch.
	if r.settingSvc != nil {
		if conc, _, _, cerr := r.settingSvc.SubTaskConfig(); cerr == nil {
			r.limiter.SetMax(conc)
		} else {
			log.Printf("[sub-task] read sub-task settings: %v (keeping cap %d)", cerr, r.limiter.Max())
		}
	}
	projectID := req.ProjectID
	if !r.limiter.TryAcquire(projectID) {
		job.Append(store.LogLine{Type: "phase", Content: fmt.Sprintf("⏳ 排队中（当前项目并发上限 %d 已满）...", r.limiter.Max())})
		for !r.limiter.TryAcquire(projectID) {
			time.Sleep(750 * time.Millisecond)
		}
	}
	defer r.limiter.Release(projectID)
	select {
	case r.runSem <- struct{}{}:
		// slot acquired immediately
	default:
		job.Append(store.LogLine{Type: "phase", Content: fmt.Sprintf("⏳ 等待空闲 worker slot（进程并发上限 %d 已满）...", cap(r.runSem))})
		r.runSem <- struct{}{}
	}
	defer func() { <-r.runSem }()

	//  3. the PER-WORKING-DIRECTORY gate — two sub-tasks may never write into
	//     the same directory at the same time. The project gate above is
	//     keyed on projects.id, but the thing that actually conflicts is the
	//     FILESYSTEM: every sub-task of one requirement shares that
	//     requirement's worktree, so with the project cap at 2 they used to
	//     run concurrently and both edit the same files. Each child's probe
	//     result was then invalidated by the sibling's edit, which is what
	//     made the model re-verify and re-state its conclusion over and over
	//     — the "反复在回答" symptom.
	//
	//     The key is derived WITHOUT touching git (see worktreeGateKey): the
	//     worktree creation is a git operation that must not happen while a
	//     sibling holds the same directory.
	wtKey := r.worktreeGateKey(req)
	if wtKey != "" && !r.wtLimiter.TryAcquire(wtKey) {
		job.Append(store.LogLine{Type: "phase", Content: "⏳ 排队中（同一工作目录已有子任务在跑，等待其结束）…"})
		for !r.wtLimiter.TryAcquire(wtKey) {
			time.Sleep(750 * time.Millisecond)
		}
	}
	if wtKey != "" {
		defer r.wtLimiter.Release(wtKey)
	}

	// The wait above can last minutes, and the user may well have stopped the
	// sub-task while it sat in the queue (StopSubTask accepts a queued row and
	// flips it to 'stopped'). Honor that before spawning anything — otherwise
	// the card would go from 已停止 back to 运行中 on its own.
	if cur, gerr := r.subTaskSvc.Get(st.ID); gerr == nil && cur != nil && cur.Status == model.SubTaskStatusStopped {
		job.Append(store.LogLine{Type: "message", Content: "⏹ 排队期间已被停止，未启动执行"})
		job.Finish(0, store.JobDone)
		return
	}

	// Only now does the row become "运行中": flipping it before the gates would
	// make a queued sub-task render as running for as long as it waits, which
	// is the exact confusion the project queue is meant to remove. It also
	// keeps duration_seconds measuring execution time, not queue time.
	//
	// MarkRunning is a compare-and-set: it refuses to revive a row the user
	// stopped. The check above is a READ, so a Stop landing between the two
	// would otherwise flip the row straight back to 运行中 — the exact
	// "点停止，它又变回运行中" symptom. Losing the CAS means the user won:
	// don't spawn anything.
	//
	// The session-scoped variant adds a SINGLE-OWNER guarantee: the row must
	// still carry the session id THIS dispatcher pre-minted. Two dispatchers
	// targeting the same row each stamp their own session id; only the last
	// writer keeps it, so only that dispatcher wins the CAS and the other
	// aborts instead of spawning a second claude process for one row.
	startTime, won, mErr := r.subTaskSvc.MarkRunningForSession(st.ID, newSID)
	if mErr != nil {
		log.Printf("[sub-task] failed to mark running for %s: %v", st.ID, mErr)
	}
	if !won {
		log.Printf("[sub-task] %s: row was stopped or claimed by another dispatcher before dispatch — aborting run", st.ID)
		job.Append(store.LogLine{Type: "message", Content: "⏹ 已被停止或被其它执行者接管，未启动执行"})
		job.Finish(0, store.JobDone)
		return
	}

	role := "🤖 调整子任务启动中..."
	if !adjust {
		role = "🤖 子任务启动中..."
	}
	if !fork || continueFork {
		role = "🤖 继续子任务执行..."
	}
	if isReview {
		role = "🔍 Review 启动中..."
	}
	job.Append(store.LogLine{Type: "phase", Content: role})
	job.Append(store.LogLine{Type: "message", Content: "📝 提示词: " + truncateForLog(promptPreview(body, spec.promptOverride), 240)})

	// Resolve the effective execution environment for this sub-task through the
	// single shared resolver — the orchestrated-child path
	// (ExecuteOrchestratedChild) must produce the exact same answer, otherwise
	// the card and the actual dispatch diverge. See resolveEffectiveAgentServer.
	effectiveServerID := resolveEffectiveAgentServer(st, req)
	if isReview && effectiveServerID != "" {
		// A requirement-level Review is pinned to LOCAL execution in v1.
		//
		// The reason is not conservatism, it is arithmetic: the fix sub-tasks
		// this Review spawns edit the working tree WITHOUT committing, and a
		// remote Agent Server only ever sees `origin`. A 回归 Review running
		// there would re-grade the pre-fix code, so "fix → re-review until it
		// passes" would never converge — it would keep reporting the very
		// findings the user just fixed.
		//
		// The scope block says so explicitly when the working tree could not be
		// reached, so the user is never misled into thinking an uncommitted
		// fix was reviewed.
		job.Append(store.LogLine{Type: "message", Content: "ℹ️ 需求级 Review v1 仅支持本地执行：回归 Review 必须看到工作区里未提交的修复。"})
		effectiveServerID = ""
	}
	appendCrossEnvHint(job, effectiveServerID, req.AgentServerID, req.SyncMode)

	// Resolve the developer role's model + its bound config id. The model
	// drives which base URL the child should hit: when the user picks a
	// model from a non-active claude_configs row (or the developer role is
	// bound to a different config than the executor role), the executor's
	// binding would send the request to the wrong gateway. We resolve the
	// matching config below so model and base URL always agree.
	//
	// A Review does NOT inherit the requirement's developer model: the user
	// picks the Review's model explicitly (or the reviewer's role default
	// applies), and inheriting the developer model would silently override a
	// deliberate pick. The caller resolves it and hands it over via
	// spec.modelOverride.
	modelName := ""
	devCfgID := ""
	if isReview {
		modelName = strings.TrimSpace(modelOverride)
	} else {
		var devModel string
		_, devModel, devCfgID = r.roleConfig("developer")
		modelName = devModel
		// Inherit the parent requirement's persisted developer model so a manual
		// sub-task defaults to the SAME model the requirement was developed with
		// (not the developer role / active-config default). Skip the '默认模型'
		// sentinel — it means "no specific model", so we keep the role default.
		// An explicit modelOverride (composer picker / redo) still wins below.
		if req != nil && req.DeveloperModel != "" && req.DeveloperModel != DefaultModelLabel {
			modelName = req.DeveloperModel
		}
		if modelOverride != "" {
			modelName = modelOverride
		}
	}
	job.SetModel(modelName)

	// Workdir resolution.
	//
	// HISTORY / WHY THIS IS STRICT NOW
	//
	// This used to be "prefer req.WorktreePath, otherwise fall back to the
	// project checkout". That fallback is how a manual sub-task ended up
	// running with --dangerously-skip-permissions inside the user's REAL
	// repository on 2026-10-24 (req_e07a00ed55b2be73): the project's
	// local_path had been rewritten (vital-ble-sdk → vivalink-sdk), which
	// cascade-clears requirements.worktree_path, so the child silently
	// relocated from the isolated worktree to the live checkout. It then
	// spent the next 11 minutes trying to "repair" a directory it no longer
	// owned.
	//
	// New contract:
	//   * NoBranch requirement  → the project checkout is the CORRECT location
	//     by design (no branch, no worktree). Allowed, but stated loudly in
	//     the job log, and the destructive-command guard is forced on.
	//   * Branch requirement    → ONLY an isolated worktree is acceptable. If
	//     the persisted path is missing/drifted/absent on disk we CREATE one
	//     here (same helper the wizard stages use) instead of falling back.
	//     If anchoring fails the sub-task fails — never the checkout.
	var proj *model.Project
	projPath := ""
	if r.projectSvc != nil {
		if p, perr := r.projectSvc.Get(req.ProjectID); perr == nil {
			proj = p
			projPath = p.LocalPath
		}
	}

	workDir := ""
	if isReview && spec.workDirOverride != "" {
		// A Review's directory is decided by the caller (resolveReviewWorkDir),
		// because the diff scope in its prompt was resolved against exactly
		// that directory. Re-deriving it here could pick a different one (the
		// worktree-creation fallback below would even CREATE a fresh one),
		// and the reviewer would then read a different tree than the prompt
		// describes.
		workDir = spec.workDirOverride
		job.Append(store.LogLine{Type: "message", Content: "📁 工作目录: " + workDir})
	}
	switch {
	case workDir != "":
		// Already pinned by the caller (Review path).
	case req.NoBranch:
	case req.NoBranch:
		// No-branch requirements develop on a DETACHED HEAD worktree since
		// the 2026-10-24 no-branch isolation rework (see worktree_base.go's
		// resolveNoBranchWorkDir), so the canonical case is still an isolated
		// directory. Only rows written by an older build have no worktree and
		// genuinely run in the project checkout — those get an explicit
		// warning, because that directory is the user's real repository.
		workDir = resolveNoBranchWorkDir(req, projPath)
		if workDir == projPath && workDir != "" {
			job.Append(store.LogLine{Type: "warning", Content: fmt.Sprintf(
				"⚠️ 本需求为「不创建分支」模式且没有隔离 worktree（旧版本遗留行）：子任务将直接运行在项目主目录 %q。此目录是真实仓库，任何删除/重置操作都会影响未提交的改动。", workDir)})
		}
	case req.WorktreePath != "":
		// Drift guard: the persisted worktree_path must match the path for
		// THIS reqID at the current project's local_path. Otherwise the
		// sub-task would run in another requirement's directory
		// (req_c46e8d66491ae3a2 → req_cd5079181af7335a).
		if matches, expected := WorktreePathMatches(req.ID, req.WorktreePath, projPath); !matches {
			log.Printf("[sub-task] %s (sub_task %s): drifted worktree_path %q (expected %q) — re-anchoring",
				req.ID, st.ID, req.WorktreePath, expected)
			job.Append(store.LogLine{Type: "warning", Content: fmt.Sprintf(
				"⚠️ 子任务：持久化的 worktree 路径 %q 与当前项目不匹配（期望 %q），将重新创建隔离 worktree", req.WorktreePath, expected)})
		} else if _, statErr := os.Stat(req.WorktreePath); statErr != nil {
			// Previously silent: the row claimed a worktree, the directory was
			// gone, and the child quietly ran in the main checkout instead.
			log.Printf("[sub-task] %s (sub_task %s): worktree_path %q missing on disk (%v) — re-anchoring",
				req.ID, st.ID, req.WorktreePath, statErr)
			job.Append(store.LogLine{Type: "warning", Content: fmt.Sprintf(
				"⚠️ 子任务：worktree 目录 %q 已不存在，将重新创建", req.WorktreePath)})
		} else {
			workDir = req.WorktreePath
		}
	}

	// Branch-mode requirements that still have no usable worktree get one
	// created now. EnsureWorktreeLogged reuses the exact strategy order the
	// wizard's anchorWorktree uses (origin/<base> → HEAD → existing branch),
	// including the project's platform-token credential injection.
	if workDir == "" && !req.NoBranch && projPath != "" {
		branch := requirementBranchName(req.Kind, req.ID)
		base := req.BaseBranch
		if base == "" && proj != nil {
			base = proj.DefaultBranch
		}
		if base == "" {
			base = "main"
		}
		logf := func(msg string) { job.Append(store.LogLine{Type: "message", Content: msg}) }
		job.Append(store.LogLine{Type: "phase", Content: "🌿 子任务需要隔离工作目录，正在创建 worktree..."})
		wtPath, wErr := EnsureWorktreeLogged(context.Background(), req.ProjectID, projPath, req.ID, branch, base, logf)
		if wErr != nil {
			diag := fmt.Sprintf("❌ 无法为子任务创建隔离 worktree（sub_task_id=%s, req_id=%s, project=%q）：%v。已拒绝在项目主目录 %q 中运行，以免破坏真实仓库。",
				st.ID, req.ID, projPath, wErr, projPath)
			job.Append(store.LogLine{Type: "error", Content: diag})
			job.Finish(1, store.JobError)
			r.subTaskSvc.Finish(st.ID, model.SubTaskStatusError, buildSubTaskArtifact(st, modelName, diag, time.Now()), modelName, model.SubTaskTokens{}, 0, startTime)
			return
		}
		workDir = wtPath
		if perr := r.reqSvc.UpdateWorktree(req.ID, branch, wtPath); perr != nil {
			log.Printf("[sub-task] persist worktree for %s: %v", req.ID, perr)
		}
	}

	if workDir == "" {
		// 诊断增强：把尝试过的目录都带上，便于运维/用户一眼看到失败原因
		// （req_b646601dbc5e7ac3 现象：定时任务日志只打一行「无法解析工作目录」，
		//  完全看不出哪个 worktree 没 stat 通过、项目的本地路径是什么）。
		diag := fmt.Sprintf("❌ 无法解析工作目录（sub_task_id=%s, req_id=%s, project_id=%s, worktree_path=%q, project_local_path=%q）",
			st.ID, req.ID, req.ProjectID, req.WorktreePath, projPath)
		job.Append(store.LogLine{Type: "error", Content: diag})
		job.Finish(1, store.JobError)
		r.subTaskSvc.Finish(st.ID, model.SubTaskStatusError, buildSubTaskArtifact(st, modelName, diag, time.Now()), modelName, model.SubTaskTokens{}, 0, startTime)
		return
	}
	job.Append(store.LogLine{Type: "message", Content: "📁 工作目录: " + workDir})
	// Persist the working directory on the row so the SubTaskPanel can
	// show it. It is the answer to "are two agents writing the same
	// files?" — the user can compare two cards at a glance.
	if perr := r.subTaskSvc.SetWorkDir(st.ID, workDir); perr != nil {
		log.Printf("[sub-task] failed to persist work_dir for %s: %v", st.ID, perr)
	}

	// 项目级 CLAUDE.md 的注入决策，在工作目录确定之后解析：排除清单必须
	// 覆盖 CLI 真正运行的那个目录。
	claudeDoc := resolveClaudeDocInjection(r.projectSvc, r.settingSvc, req.ProjectID, workDir)

	// v0.5.x: 三阶段（理解 / 实施 / 小结）只在手动触发路径打开。auto / push_pr
	// 子任务的 live log 渲染和自动批派逻辑保持不变——它们依然走单一的 artifact
	// 路径，phase_* 列保持空、phase_emitted=0、前端不渲染三段区。
	//
	// v0.5.x 报告详略：手动路径再叠加一道 reportMode 门。resolvedReportMode
	// 是「auto 在这里已经被启发式判完的最终值」——brief 关掉 phase tracker
	// 与三段指令，full 等同于旧行为。解析完后立刻写回行（UpdateReportMode），
	// 卡片 chip 与终态渲染分支都读这个值。
	resolvedReportMode := resolveReportMode(reportMode, body)
	if perr := r.subTaskSvc.UpdateReportMode(st.ID, resolvedReportMode); perr != nil {
		log.Printf("[sub-task] failed to persist report_mode for %s: %v", st.ID, perr)
	}
	st.ReportMode = resolvedReportMode

	// 方案先行（plan mode）不跑三段式围栏：它的产出是一份 Markdown 实施方案，
	// 落进 sub_task_plans 而不是 artifact，phase_* 列保持空、phase_emitted=0，
	// 卡片因此走普通 artifact 分支（方案区单独渲染在其上方）。
	phaseEnabled := !planMode && phaseEnabledForRun(st.TaskKind, st.Source) && resolvedReportMode != model.SubTaskReportModeBrief
	var phaseTrack *phaseTracker
	if phaseEnabled {
		phaseTrack = &phaseTracker{}
	}
	log.Printf("[sub-task] phaseEnabled=%v kind=%q source=%q reportMode=%q resolved=%q mode=%q planMode=%v id=%s", phaseEnabled, st.TaskKind, st.Source, reportMode, resolvedReportMode, st.Mode, planMode, st.ID)

	// Brief 模式给用户一个可见的提示：解释为什么这条子任务不会出三段报告。
	// 仅手动路径且为 brief 时输出；auto / push_pr 行 phase 本来就不渲染，
	// 不需要这条提示。
	if phaseEnabledForRun(st.TaskKind, st.Source) && resolvedReportMode == model.SubTaskReportModeBrief {
		job.Append(store.LogLine{Type: "message", Content: "🪶 简洁模式：本子任务直接执行，不生成三段式报告。"})
	}

	// 附件清单：本次执行要交给 Claude 的附件根目录。远端执行先把附件同步到
	// Agent Server 再用远端目录；同步失败静默回退本地路径（resolveAttachDirFor 内部处理）。
	goesRemote := effectiveServerID != "" && r.agentSvrSvc != nil && r.remoteCoding != nil
	remoteID := ""
	if goesRemote {
		remoteID = effectiveServerID
	}
	attachDir := resolveAttachDirFor(context.Background(), r.attachSvc, r.agentSvrSvc, req.ID, remoteID)
	// body 里 `nova://attachment/<id>` 占位符换成该附件在本次执行环境下的真实
	// 绝对路径，避免 AI 拿到无法解析的 URI（前端无法在 prompt 里写绝对磁盘路径，
	// 所以用占位符 + 后端改写这一步）。必须在 `var prompt string`（prompt 与 body
	// 拼接）之前；body 是值参数，重赋值仅作用于本 goroutine。
	if r.attachSvc != nil && strings.TrimSpace(req.ID) != "" {
		body = rewriteAttachmentMarkers(r.attachSvc, req.ID, attachDir, body)
	}

	// 方案先行（plan mode）的第 2 段：把上一阶段产出的实施方案当规格注入。
	//
	// 方案存在**行上**（sub_task_plans），不靠调用方传参 —— 这样 orphan
	// reaper 重新派发这一行时同样带得上方案，而不只是手动「开始开发」那条路。
	// plan 段自己不带方案（它是在产方案，不是消费方案）。
	planBlock := ""
	if !planMode && !isReview {
		if saved, perr := r.subTaskSvc.GetPlan(st.ID); perr != nil {
			log.Printf("[sub-task] failed to load plan for %s: %v", st.ID, perr)
		} else {
			planBlock = promptpkg.SubTaskPlanDevBlock(saved)
		}
	}

	var prompt string
	if isReview {
		// A Review brings its OWN prompt: the review contract (checklist,
		// severity ladder, output contract) plus the resolved diff scope. The
		// "## 子任务" header and the executor's "you are the implementer"
		// instruction would both contradict it — the reviewer must NOT be told
		// to implement anything, and the report must NOT carry a
		// "## 子任务" header.
		prompt = spec.promptOverride
	} else if planMode {
		// The plan phase gets its OWN prompt: a read-only exploration brief.
		// The executor header ("你是执行者：请直接动手实现…") and the
		// three-section phase instructions both contradict it — this run
		// must not touch the code at all.
		prompt = subTaskPlanPrompt(body)
	} else {
		// 方案先行子任务的实现段：方案块放在头部与子任务正文之间，让模型
		// 先看到「按这份方案做」，再看到「具体要做什么」。
		promptBody := body
		if planBlock != "" {
			promptBody = planBlock + "\n" + body
		}
		switch {
		case continueFork || !fork:
			// 「继续执行」 — whether it resumes in place or forks into a
			// fresh session, the header says the same thing.
			prompt = "## 继续执行\n\n" + promptBody + "\n"
		case adjust:
			prompt = "## 追加调整\n\n" + promptBody + "\n"
		default:
			prompt = "## 子任务\n\n" + promptBody + "\n"
		}
		switch {
		case phaseEnabled:
			prompt += phaseInstructionsBlock
		case phaseEnabledForRun(st.TaskKind, st.Source):
			// 手动路径 + brief：注入简洁指令，让 claude 知道这次只回 1~3 句。
			prompt += briefInstructionsBlock
		}
		prompt += "\n> 你是执行者：请直接动手实现本子任务并落盘代码改动，不要再做任务拆分。\n"
	}
	// 工作目录安全约束：禁止删除/重置工作目录、工作目录消失即停止、禁止轮询 CI。
	// 2026-10-24 事故的直接教训（子任务在真实仓库里跑 rm -rf + clone 恢复循环）。
	prompt += "\n" + promptpkg.WorkingDirSafety + "\n"
	// 输出体积约束：子任务是要落盘代码的执行者，一次 Write 写太大就会撞上
	// 模型的单次输出上限（"exceeded the N output token maximum"）而整轮失败。
	//
	// Review 子任务不注入：评审只读不写文件，这条约束对它没有意义，反而会
	// 稀释评审指令的注意力。plan 阶段同样不注入——它产出的是一份方案文档，
	// 不是代码，单文件体积天然受限。
	if !isReview && !planMode {
		prompt += "\n" + promptpkg.OutputBudgetClause + "\n"
	}
	// Replace the legacy GitCommitConvention tail with the full project
	// context block (GitCommitConvention lives at the head of the rendered
	// block, so the assistant still sees the no-AI-trailer / no-typed-creds
	// rule). Push-pr children get forPR=true so they also see PRLangRules.
	//
	// A Review skips it: the block's job is to tell an IMPLEMENTER how to
	// commit, and a reviewer has nothing to commit. The project context it
	// also carries is nice-to-have, not worth the "commit your work" framing
	// in a read-only run.
	//
	// The plan phase skips it for the same reason — there is nothing to
	// commit in a read-only run, and telling the model how to commit would
	// only pull it toward writing code.
	if !isReview && !planMode {
		prompt += "\n" + gitProjectBlock(r.projectSvc, r.platformSvc, req, st.Source == model.SubTaskSourcePushPR) + "\n"
	}
	// 项目级 CLAUDE.md —— 项目的权威开发约定。子任务（含需求级 Review）都要
	// 带上：执行者按项目约定写代码，评审者按项目约定判对错。
	// 原生通道下文档由 Claude CLI 自己的项目记忆通道加载（不拼进提示词），
	// 没有文档时同样是空串，prompt 与改动前逐字节一致。
	if block := claudeDoc.Block(); block != "" {
		prompt += "\n" + block + "\n"
	}
	// 需求附件清单。attachSvc 未接线或无附件时 attachManifestFor 返回 ""，
	// 因此需判空后再追加——未满足时 prompt 与改动前逐字节一致。必须拼到 user prompt
	// 而非 systemPrompt：bare 模式会把 systemPrompt 强制置空。
	if m := attachManifestFor(r.attachSvc, req.ID, attachDir); m != "" {
		prompt += "\n" + m
		job.Append(store.LogLine{Type: "message", Content: "📎 已注入需求附件清单，AI 可直接 Read 查看。"})
	}
	// 已授权读取目录清单（--add-dir grants）。子任务继承父需求的授权，
	// 这样需要翻日志 / 规格目录的子任务不必等用户再授权一次。附件目录一并授权：
	// 上面注入的清单指向的就是它，不授权则子任务读不到附件。
	addDirs := attachGrantDirs(resolveAddDirs(r.dirSvc, req.ID), r.attachSvc,
		attachmentGrant{ownerID: req.ID, dir: attachDir})
	if m := dirsManifestFor(r.dirSvc, req.ID); m != "" {
		prompt += "\n" + m
		job.Append(store.LogLine{Type: "message", Content: "📂 已授权读取 " + fmt.Sprintf("%d", len(addDirs)) + " 个目录，AI 可直接读取。"})
	}
	// Bare ("新会话（裸 claude）") path: skip --resume, skip parent context
	// injection, skip the executor role system prompt — invoke claude with
	// only the user's free-text body. Takes priority over freshSession so
	// callers that pass both still get the bare experience. The CLI argv
	// below sees sourceSID="" and SystemPrompt="" which together drop both
	// --resume and --system-prompt from streamArgs (gateway.go:407, the
	// empty-string short-circuit).
	if bare {
		freshSession = false
		sourceSID = ""
		job.Append(store.LogLine{
			Type:    "message",
			Content: "🪶 已选择「裸 claude」会话：不注入上下文、不携带角色系统提示词，使用 CLI 内置默认。",
		})
	}
	// Fresh-session path: prepend the parent context block so the new
	// claude session knows enough to act on the user's instruction even
	// without --resume. The block (built by buildParentContext) is bounded
	// to 32 KB and follows a strict priority order — requirement title
	// / description always survive, lower-priority sections truncate as
	// the budget tightens. See wizard_subtask.go for the full policy.
	//
	// The sourceSID clear is OUTSIDE the `if ctx != ""` block on purpose:
	// when the parent has no injectable context (empty description, no
	// design docs, missing JSONL, no prior sub-task rows, no usage
	// snapshot), buildParentContext returns "" and we still must drop the
	// stale parent SID so runLocalSubTaskAttempt / the remote caller do not
	// `--resume` a JSONL that does not exist on disk. They substitute newSID
	// as `--session-id` instead (starting a fresh conversation keyed by the
	// id we persisted), so the clear no longer risks the CLI seeing a stale
	// sid — but keeping the clear is still what flips Resume=false.
	if freshSession {
		if ctx := buildParentContext(req, r.subTaskSvc, sourceSID); ctx != "" {
			prompt = ctx + "\n" + prompt
			job.Append(store.LogLine{Type: "message", Content: "🧩 已注入父任务上下文（前 200 字预览：" + truncateForLog(ctx, 200) + "）"})
		}
		// Clear the row's source_session_id so audit readers don't
		// mistake this row for a forked child of a session that
		// doesn't exist on the remote. NewPendingSubTask already
		// persisted the parent SID; we overwrite it here in the
		// goroutine (after the API has returned) so the response is
		// never blocked on this write. Always runs — see comment above
		// on why the empty-ctx case must also clear.
		if perr := r.subTaskSvc.UpdateSession(st.ID, attemptSID, ""); perr != nil {
			log.Printf("[sub-task] failed to clear source_session_id for fresh-session %s: %v", st.ID, perr)
		}
		sourceSID = ""
	}
	// Bare path also clears source_session_id so the audit trail and the
	// SubTaskCard display stay consistent with the "new session" framing.
	if bare {
		if perr := r.subTaskSvc.UpdateSession(st.ID, attemptSID, ""); perr != nil {
			log.Printf("[sub-task] failed to clear source_session_id for bare-session %s: %v", st.ID, perr)
		}
	}
	if r.skillSvc != nil {
		prompt = llm.ApplyMentionedSkills(prompt, workDir, r.mentionedSkills(req.Title+" "+body))
	}

	// The persona. A code sub-task always runs as the executor role; a Review
	// runs as the identity the user picked (roles.key), and the caller passes
	// the resolved system prompt in so the reviewer handler owns the whole
	// "which persona" decision in one place.
	roleKey := executorRoleKey
	if strings.TrimSpace(spec.roleKey) != "" {
		roleKey = strings.TrimSpace(spec.roleKey)
	}
	execSystemPrompt, _, roleConfigID := r.roleConfig(roleKey)
	if planMode {
		// The plan phase runs as the ARCHITECT persona: its rule 8 already
		// requires writing the plan to ~/.claude/plans/<slug>.md, and it has
		// no "commit / push" section (the executor persona's commit rule
		// would contradict a read-only plan run).
		//
		// Only the PERSONA changes. roleConfigID deliberately stays bound to
		// the executor role so the claude-config resolution chain below
		// (pickConfigForModel) is unchanged — otherwise the architect role's
		// gateway binding would hijack the gateway the composer picked.
		if sp, _, _ := r.roleConfig(planRoleKey); sp != "" {
			execSystemPrompt = sp
		}
	}
	if strings.TrimSpace(spec.systemPromptOverride) != "" {
		execSystemPrompt = spec.systemPromptOverride
	}
	// Pick the Claude config the resolved model actually belongs to, so the
	// gateway (ANTHROPIC_BASE_URL / AUTH_TOKEN) always matches ANTHROPIC_MODEL:
	//   1. caller-supplied configIDOverride (explicit pick — composer ModelSelect
	//      / merge push path's pr_author binding) wins verbatim
	//   2. otherwise pickConfigForModel(modelName, …) — the inherited/persisted
	//      config when it owns the model, else the config that owns the model
	//      (this is what recovers a requirement whose developer_model was
	//      persisted before developer_config_id existed), else the parent
	//      requirement's persisted config / developer role / executor role
	//      binding in that order
	// Model and config must be resolved together: inheriting the parent's model
	// while keeping the role's bound gateway was the "配置=默认配置 但模型=a模型"
	// mismatch (and a 400 from the wrong base URL).
	//
	// A Review does NOT inherit the requirement's developer config: the
	// Review's own persona binding (roleConfigID) is the meaningful fallback,
	// and the developer config belongs to a different gateway binding.
	parentDevCfgID := ""
	if !isReview && req != nil {
		parentDevCfgID = req.DeveloperConfigID
	}
	if isReview {
		devCfgID = roleConfigID
	}
	finalConfigID := configIDOverride
	if finalConfigID == "" {
		finalConfigID = pickConfigForModel(r.claudeCfg, modelName, parentDevCfgID, devCfgID, roleConfigID)
	}
	// Record the resolved config on the row (best-effort, before dispatch so an
	// aborted/failed child still shows which gateway it was aimed at). The
	// sub-task card and the audit trail then answer "which config+model did this
	// child inherit from the main task".
	if perr := r.subTaskSvc.UpdateClaudeConfigID(st.ID, finalConfigID); perr != nil {
		log.Printf("[sub-task] failed to persist claude_config_id for %s: %v", st.ID, perr)
	}

	// "sub_task" step key — distinct from "coding" / "adjust_coding" so
	// token-usage rollups don't double-count.
	subUsage := r.usageCtxForConfig("sub_task", st.RequirementID, req.ProjectID, job.ID, modelName, "", body, finalConfigID)

	// Execution-consistency: when the parent requirement was developed on an
	// Agent server, its code lives in that host's worktree — a locally-spawned
	// child would edit a stale (or missing) checkout and its commits would
	// never reach the branch. Dispatch the child to the SAME server; the
	// remote helper reuses the per-requirement remote worktree and pushes on
	// success, so the requirement's branch stays the single source of truth.
	// This covers every child dispatch that goes through Run: manual sub-tasks,
	// orchestrated children, and the merge push+PR sub-task.
	if goesRemote {
		// Fresh-session path on the remote: pass freshSession=true so
		// wizard_remote skips SFTP upload entirely and drops --resume
		// / --fork-session from the worker argv. The session id we
		// mint here still flows through to --session-id so the JSONL
		// is named correctly on disk.
		//
		// BUT sourceSID was cleared above for freshSession/bare (stale-
		// parent guard), so if we passed sourceSID as sessionArg the
		// worker would receive SessionID="" → streamArgs emits no
		// --session-id → the remote CLI mints a random id and the JSONL
		// lands under an id the DB never recorded (same DB↔disk mismatch
		// the local path fixes in runLocalSubTaskAttempt). Substitute
		// newSID for the fresh/bare paths so the remote session is keyed
		// by the id we persist. sourceSID stays "" so the SFTP-skip and
		// resume=false logic in wizard_remote is unchanged.
		remoteSessionArg := sourceSID
		if freshSession || bare {
			remoteSessionArg = newSID
		}
		// A continue that forks needs --fork-session on the remote too: the
		// worker resumes the previous session and writes this turn into the
		// fresh id (same semantics as the local path).
		remoteFork := fork || continueFork
		out := r.remoteCoding(&remoteCodingInput{
			job:      job,
			serverID: effectiveServerID,
			req: startCodingReq{
				RequirementTitle: req.Title + " / " + st.Title,
				RequirementID:    req.ID,
				BranchName:       req.BranchName,
				AgentServerID:    effectiveServerID,
			},
			reqRow:         req,
			prompt:         prompt,
			sourceSID:      sourceSID,
			fork:           remoteFork,
			sessionArg:     remoteSessionArg,
			forkSessionID:  newSID,
			model:          modelName,
			Effort:         st.Effort,
			claudeConfigID: finalConfigID,
			usage:          subUsage,
			FreshSession:   freshSession,
			Bare:           bare,
			AddDirs:        addDirs,
			// 方案先行段在远端也必须是 plan 模式：worker 已经支持
			// permissionMode === 'plan' → --permission-mode plan（agent-worker
			// 与其内嵌副本两份都支持，无需改动）。漏传会让「方案先行」在远端
			// 悄悄变成实现段 —— 最危险的静默失败。
			PermissionMode: planPermissionMode,
		})
		// v0.5.x: 远端 Agent 服务器路径暂未接入 phase tracker；保持单一 artifact 落库。
		// Persist the session id the CLI actually reported. The local path
		// does the same inside runLocalSubTaskAttempt; without it the row
		// keeps the pre-minted id, which is not guaranteed to be the file
		// that ended up on disk — and "继续执行" would then resume a
		// transcript that exists nowhere.
		if out.sessionID != "" && out.sessionID != newSID {
			if perr := r.subTaskSvc.UpdateSession(st.ID, out.sessionID, sourceSID); perr != nil {
				log.Printf("[sub-task] UpdateSession warn for %s: %v", st.ID, perr)
			}
			attemptSID = out.sessionID
		}
		r.finishSubTask(st, job, out, modelName, startTime, nil, finishHooks, attemptSID)
		return
	}

	// Local execution: resolve resume / fork into the right CLI argv.
	credEnv, credCleanup := gitCredentialEnv(r.projectSvc, r.platformSvc, req)
	defer credCleanup()
	// Pin the project's git committer identity into Claude's env so its
	// `git commit` runs with the platform_token.git_user_* name/email
	// instead of falling back to the host's ~/.gitconfig. Mirrors the
	// pattern in merge.go Resolve (merge.go:889-897). Empty on any miss —
	// callers must skip the env entries so un-bound legacy projects keep
	// their ambient gitconfig behaviour.
	if name, email := lookupGitIdentity(r.projectSvc, r.platformSvc, req); name != "" || email != "" {
		credEnv = append(credEnv, buildIdentityEnv(name, email)...)
	}
	// Platform-token env so the child can call `gh` / `glab` / `tea` /
	// REST API against the project's configured platform. SSH / unbound
	// projects skip this block (platformRunEnv returns only NOVA_COMMIT_*
	// or nothing). The project local path travels as worktree-or-project —
	// assembleGitCredEnv's caller already knows the workdir but we re-pass
	// proj.LocalPath here so script-mode (commit_script=…) and the worktree
	// see the same NOVA_COMMIT_* triple.
	if platEnv := platformRunEnv(r.projectSvc, r.platformSvc, req, workDir, projPath); len(platEnv) > 0 {
		credEnv = append(credEnv, platEnv...)
	}
	// Register the raw token for log redaction — symmetric with the
	// execStartCoding / AdjustCoding / ContinueCoding wiring. Same
	// helper, same "miss = no-op" semantics.
	if secretVals := secretsForAdjustRedaction(r.projectSvc, r.platformSvc, req); secretVals != nil {
		job.SetSecrets(secretVals)
	}
	// Bare path drops the executor role system prompt — the user explicitly
	// asked for a "裸 claude" session that uses CLI built-in defaults. Any
	// other path inherits the executor persona, including the "你是一位资深
	// 软件工程师…" persona that "## 子任务" / "## 追加调整" headers were
	// designed to coexist with.
	systemPromptForRun := execSystemPrompt
	if bare {
		systemPromptForRun = ""
	}

	// Push/PR children get an absolute wall-clock ceiling on top of the
	// idle timeout. Rationale: the 2026-10-24 push sub-task spent 11 minutes
	// in a polling loop (`gh pr checks` ×40, 15s apart) after its job was
	// effectively done. Idle timeouts don't catch that — every poll resets
	// them, because the child keeps producing output. A hard deadline does.
	var hardTimeout time.Duration
	if st.Source == model.SubTaskSourcePushPR || st.Source == model.SubTaskSourcePushBase {
		hardTimeout = subtaskPushTimeout()
	}

	var out claudeStreamOutcome
	// The attempt's session id + start time. They are needed to probe the
	// session transcript ("did the request ever leave the machine?") and to
	// decide whether a forked run died instantly.
	var lastAttemptSID string
	var lastAttemptStart time.Time
	if continueFork {
		// 「继续执行」 with a FORKED session: --resume <previous attempt's
		// session> --fork-session --session-id <this attempt's new id>.
		//
		// The model still inherits the previous attempt's conversation (so it
		// knows what was already done), but this turn lands in its OWN jsonl.
		// That isolation is the point: the previous attempt's file may still
		// be held open by an ORPHANED claude process (a backend that was
		// SIGKILLed leaves the child running), and two processes appending to
		// the same file is what corrupted the transcript in the first place.
		//
		// Unlike the fork path there is NO stale-source fallback chain: a
		// missing previous session must surface as an error (the user
		// picks 重做), not silently redo the work from the developer session.
		lastAttemptStart = time.Now()
		lastAttemptSID = newSID
		// Only the session id moves: source_session_id keeps pointing at
		// the row's real origin (see SubTaskService.UpdateSessionID).
		if perr := r.subTaskSvc.UpdateSessionID(st.ID, attemptSID); perr != nil {
			log.Printf("[sub-task] UpdateSessionID warn for %s: %v", st.ID, perr)
		}
		out = r.runLocalSubTaskAttempt(
			st, job, prompt, systemPromptForRun, modelName,
			sourceSID, newSID,
			adjust /*adjustFlag*/, true, /*forkFlag*/
			freshSession, bare,
			workDir, subUsage, finalConfigID, credEnv, phaseTrack, hardTimeout,
			addDirs, spec.disallowedTools, claudeDoc,
		)
		out.errMsg = annotateFailureWithTranscript(out, workDir, lastAttemptSID, lastAttemptStart)
	} else if !fork {
		// ContinueSubTask path: single attempt, no fallback. Per user
		// decision (2026-09-17) the stale-session hard-fail semantics for
		// --resume-in-place are preserved — a stale parent JSONL here
		// means the user must "重做" rather than auto-recover.
		lastAttemptStart = time.Now()
		lastAttemptSID = sourceSID
		if freshSession || bare {
			lastAttemptSID = newSID
		}
		out = r.runLocalSubTaskAttempt(
			st, job, prompt, systemPromptForRun, modelName,
			sourceSID, newSID,
			adjust /*forkFlag*/, false,
			freshSession, bare,
			workDir, subUsage, finalConfigID, credEnv, phaseTrack, hardTimeout,
			addDirs, spec.disallowedTools, claudeDoc,
		)
		out.errMsg = annotateFailureWithTranscript(out, workDir, lastAttemptSID, lastAttemptStart)
	} else {
		// fork=true (StartSubTask / AdjustSubTask / RedoSubTask): try the
		// caller-supplied source SID first, then walk up the parent chain
		// on stale. fresh-session / bare StartSubTask paths naturally
		// collapse to one attempt because sourceSID was cleared to "" in
		// the prompt-building block above.
		//
		// Belt-and-suspenders: even though the prompt-building block above
		// clears sourceSID for freshSession/bare, staleSourceCandidates
		// would otherwise still walk up to parentSourceSID and
		// req.CodingSessionID — both of which can be stale (the JSONL
		// files may have been cleaned up between runs). On the
		// fresh-session path we explicitly opt out of any parent-chain
		// retry: the user picked "新会话" precisely because the parent
		// session is suspect, so retrying against the same parent chain
		// would just re-surface the same "❌ 源会话已失效" symptom.
		candidates := staleSourceCandidates(sourceSID, parentSourceSID, req.CodingSessionID)
		if freshSession || bare {
			candidates = []string{""}
		}
		for idx, src := range candidates {
			sidForThisAttempt := newSID
			if idx > 0 {
				// First attempt must keep the AdjustSubTask pre-stamped
				// newSID so the DB row matches what the API response
				// already returned. Subsequent retries mint fresh UUIDs
				// and stamp them through UpdateSession below.
				sidForThisAttempt = util.NewUUID()
			}
			// Persist the chosen source/new pair on the row so the audit
			// trail and any subsequent "继续执行" resume the right JSONL.
			if perr := r.subTaskSvc.UpdateSession(st.ID, sidForThisAttempt, src); perr != nil {
				log.Printf("[sub-task] UpdateSession warn for %s: %v", st.ID, perr)
			}
			attemptSID = sidForThisAttempt
			if idx > 0 {
				job.Append(store.LogLine{Type: "phase",
					Content: fmt.Sprintf("🔄 子任务源会话=%s (回退第 %d 层)", src, idx)})
			}
			lastAttemptStart = time.Now()
			lastAttemptSID = sidForThisAttempt
			out = r.runLocalSubTaskAttempt(
				st, job, prompt, systemPromptForRun, modelName,
				src, sidForThisAttempt,
				/*adjustFlag*/ idx == 0 && adjust,
				/*forkFlag*/ true,
				freshSession, bare,
				workDir, subUsage, finalConfigID, credEnv, phaseTrack, hardTimeout,
				addDirs, spec.disallowedTools, claudeDoc,
			)
			// Success: claude returned a real finalResult without stale error.
			if !out.staleSession && out.errMsg == "" && out.finalResult != "" {
				break
			}
			// Non-stale error (network / rate-limit / model error): bail,
			// do NOT retry — retrying would amplify the failure.
			if !out.staleSession {
				break
			}
			// Last candidate also stale: fall through to the 4-way
			// diagnostic in finishSubTask (preserves the user-visible
			// "❌ 源会话已失效…" wording that downstream log-grep alerts
			// key off).
			if idx == len(candidates)-1 {
				break
			}
			job.Append(store.LogLine{Type: "phase",
				Content: "🔄 源会话已过期，自动尝试上一级会话..."})
		}
		out.errMsg = annotateFailureWithTranscript(out, workDir, lastAttemptSID, lastAttemptStart)
		// Fork auto-fallback (v0.5.x). A forked session that dies within
		// seconds — before the model was ever called — is a failure of the
		// fork machinery itself, not of the model or the proxy. Retrying the
		// same fork would fail the same way, so we fall back ONCE to the
		// existing "new session (with requirement context)" path.
		if !freshSession && !bare {
			probe := probeClaudeTranscript(workDir, lastAttemptSID, lastAttemptStart)
			if looksLikeForkInstantCrash(out, probe) {
				out = r.retryForkAsFreshSession(st, job, req, out, prompt, systemPromptForRun,
					modelName, sourceSID, workDir, subUsage, finalConfigID, credEnv,
					phaseTrack, hardTimeout, addDirs, spec.disallowedTools, claudeDoc, probe,
					&attemptSID)
			}
		}
	}
	r.finishSubTask(st, job, out, modelName, startTime, phaseTrack, finishHooks, attemptSID)
}

// annotateFailureWithTranscript appends the content-free session-transcript
// evidence to a failed run's error message.
//
// It answers the question the process-level diagnostics cannot: did the
// request ever leave the machine? "本次运行未发出任何模型请求" means the CLI
// died before the first API call; "已发出 N 次模型请求" means the request was
// made and the answer was lost somewhere downstream.
//
// Stale-session failures are left alone — their diagnosis comes from the
// JSONL lookup itself, and the transcript would only add noise.
func annotateFailureWithTranscript(out claudeStreamOutcome, workDir, sid string, since time.Time) string {
	if out.errMsg == "" || out.staleSession || sid == "" {
		return out.errMsg
	}
	return appendTranscriptEvidence(out.errMsg, probeClaudeTranscript(workDir, sid, since))
}

// forkInstantCrashWindow bounds how fast a forked session must die for the
// "the fork machinery itself is broken" theory to hold. A run that produced
// real output before failing is a different failure mode (proxy, rate limit,
// model error) and must NOT be silently retried through another path.
const forkInstantCrashWindow = 10 * time.Second

// looksLikeForkInstantCrash reports whether a failed run matches the
// "forked session died before the model was ever called" signature.
//
// The conditions:
//
//  1. the run produced no final result but did fail;
//  2. stdout ended by EOF / read error rather than by a result event;
//  3. not a single assistant/result event was seen — the model was never
//     reached;
//  4. the whole run took less than forkInstantCrashWindow;
//  5. either the CLI was still alive when the stream ended (we killed it
//     during teardown), or it died on its own BUT the session transcript
//     proves the request never left the machine.
//
// The last condition is what keeps a genuine "the model rejected the
// request" error from being masked by a silent retry through another path.
func looksLikeForkInstantCrash(out claudeStreamOutcome, probe claudeTranscriptProbe) bool {
	if out.finalResult != "" || out.errMsg == "" {
		return false
	}
	if out.stdoutEnded != "eof" && out.stdoutEnded != "scan-error" {
		return false
	}
	if out.sawAssistant {
		return false
	}
	if out.elapsed <= 0 || out.elapsed > forkInstantCrashWindow {
		return false
	}
	if out.killReason == killReasonTeardown {
		return true
	}
	if out.killReason != "" {
		return false
	}
	// The CLI exited on its own. Only treat it as a fork crash when the
	// transcript proves no request was ever issued.
	return probe.Found && !probe.RequestLeftMachine()
}

// retryForkAsFreshSession re-runs a crashed forked sub-task through the
// existing "new session (with requirement context)" path — the very same
// mechanism the user gets when they tick that box manually.
//
// The failed fork's transcript is probed first (metadata only) so the user
// learns whether the request ever left the machine — the single most useful
// fact when a fork dies instantly.
//
// If the fallback also fails, the returned outcome keeps the FIRST (fork)
// error body and appends the fallback's error, so the artifact shows both
// attempts instead of silently replacing the original failure.
func (r *SubTaskRunner) retryForkAsFreshSession(
	st *model.SubTask,
	job *store.Job,
	req *model.Requirement,
	failed claudeStreamOutcome,
	prompt, systemPromptForRun, modelName string,
	sourceSID, workDir string,
	subUsage *usageCtx,
	finalConfigID string,
	credEnv []string,
	tracker *phaseTracker,
	hardTimeout time.Duration,
	addDirs []string,
	disallowedTools []string,
	claudeDoc claudeDocInjection,
	probe claudeTranscriptProbe,
	attemptSID *string,
) claudeStreamOutcome {
	log.Printf("[sub-task] %s: fork crashed instantly (elapsed=%s events=%d) — %s",
		st.ID, failed.elapsed.Round(time.Millisecond), failed.streamEventCount, probe.Describe())
	job.Append(store.LogLine{Type: "phase", Content: "🔄 fork 会话启动失败（" + probe.Describe() +
		"），自动改用「新会话（含需求上下文）」重试"})

	// The fresh session gets the requirement context instead of the parent
	// conversation — same block the manual "新会话" path injects.
	fallbackPrompt := prompt
	if req != nil {
		if ctx := buildParentContext(req, r.subTaskSvc, sourceSID); ctx != "" {
			fallbackPrompt = ctx + "\n" + prompt
			job.Append(store.LogLine{Type: "message",
				Content: "🧩 兜底重试已注入父任务上下文（前 200 字预览：" + truncateForLog(ctx, 200) + "）"})
		}
	}
	fallbackSID := util.NewUUID()
	// Clear the row's source_session_id: the fallback is NOT a child of the
	// parent session, and audit readers must not see it as one.
	if perr := r.subTaskSvc.UpdateSession(st.ID, fallbackSID, ""); perr != nil {
		log.Printf("[sub-task] failed to clear source_session_id for fork fallback %s: %v", st.ID, perr)
	}
	// The fallback owns the row under a NEW session id now — the terminal
	// write's compare-and-set must expect that id, not the pre-fallback one.
	if attemptSID != nil {
		*attemptSID = fallbackSID
	}

	fallbackStart := time.Now()
	out := r.runLocalSubTaskAttempt(
		st, job, fallbackPrompt, systemPromptForRun, modelName,
		/*sourceSID*/ "", fallbackSID,
		/*adjustFlag*/ false,
		/*forkFlag*/ false,
		/*freshSession*/ true,
		/*bare*/ false,
		workDir, subUsage, finalConfigID, credEnv, tracker, hardTimeout,
		addDirs, disallowedTools, claudeDoc,
	)
	if out.errMsg == "" && out.finalResult != "" {
		return out
	}
	out.errMsg = annotateFailureWithTranscript(out, workDir, fallbackSID, fallbackStart)
	// Both attempts failed. Keep the ORIGINAL (fork) error body — it describes
	// the failure the user actually hit — and append the fallback's so both
	// attempts are visible.
	out.errMsg = failed.errMsg + "\n\n---\n\n🔁 兜底重试（新会话，含需求上下文）同样失败：\n\n" + out.errMsg
	return out
}

// runLocalSubTaskAttempt launches a single claude subprocess for the local
// sub-task path and returns its outcome. Mirrors the original Run's local
// branch (argv construction + runClaudeStream) but exposes sourceSID /
// newSID / adjustFlag / forkFlag so the stale-session fallback loop in Run
// can re-call it with different chain entries.
//
// freshSession / bare override the resume / fork flags to false (per the
// original local branch's "no --resume at all" handling). job lifecycle is
// caller-owned: SetCmd replaces any prior cmd on the job (safe because
// runClaudeStream is synchronous and waits for the cmd to exit before
// returning), and the per-call cancel() defers fire when this function
// returns.
func (r *SubTaskRunner) runLocalSubTaskAttempt(
	st *model.SubTask,
	job *store.Job,
	prompt, systemPromptForRun, modelName string,
	sourceSID, newSID string,
	adjustFlag, forkFlag bool,
	freshSession, bare bool,
	workDir string,
	subUsage *usageCtx,
	finalConfigID string,
	credEnv []string,
	tracker *phaseTracker,
	hardTimeout time.Duration,
	addDirs []string,
	disallowedTools []string,
	claudeDoc claudeDocInjection,
) claudeStreamOutcome {
	resumeFlag := true
	forkFor := forkFlag
	// The plan phase runs the CLI in plan mode: read-only tools + the
	// plan-file Write (see subTaskPlanPermissionMode).
	planPermissionMode := subTaskPlanPermissionMode(st)
	// sessionIDForCLI is the value the CLI sees for --session-id / --resume.
	// On the fork / continue paths it's the parent's sourceSID. On the
	// freshSession / bare paths sourceSID has already been cleared (to avoid
	// forwarding a stale parent id), so we MUST substitute newSID here —
	// otherwise streamArgs sees SessionID="" and emits NO --session-id at
	// all, the CLI mints its own random session id, and the JSONL lands
	// under an id the DB never recorded. That DB↔disk mismatch is exactly
	// what makes a later AdjustSubTask's `--resume <parent.session_id>` fail
	// with "session not found" and trigger the stale-session fallback (which
	// then resumes the semantically-unrelated coding_session_id). Mirrors
	// the architect fresh path (wizard_architect.go:484-490) which passes
	// newDesignSID as sessionArg for the same reason.
	sessionIDForCLI := sourceSID
	if freshSession || bare {
		resumeFlag = false
		forkFor = false
		sessionIDForCLI = newSID
	}
	localOpts := llm.StreamOpts{
		Prompt:         prompt,
		WorkDir:        workDir,
		SystemPrompt:   systemPromptForRun,
		Model:          cliModelArg(modelName),
		Effort:         st.Effort,
		ClaudeConfigID: finalConfigID,
		// --resume <sourceSID> --session-id <newSID> [--fork-session]:
		//   - fork=true  → --fork-session on, child executes in a fresh JSONL
		//     session derived from the parent's conversation
		//   - fork=false → child reuses parent.SessionID via --resume (no
		//     --fork-session), continuing the same JSONL in place
		//   - freshSession/bare → no --resume; newSID is sent as --session-id
		//     so the CLI starts a fresh conversation keyed by the id we
		//     already persisted to sub_tasks.session_id — the JSONL lands
		//     under newSID and a later --resume <newSID> finds it.
		//   - bare=true → same argv shape as freshSession, but SystemPrompt=""
		//     so the CLI uses its built-in defaults (no role persona).
		SessionID:     sessionIDForCLI,
		Resume:        resumeFlag,
		Fork:          forkFor,
		ForkSessionID: newSID,
		// DisallowedTools: a requirement-level Review passes Write/Edit here so
		// the reviewer CANNOT modify the code it is reviewing. The report comes
		// back as the assistant's text, so nothing legitimate is lost.
		DisallowedTools: disallowedTools,
		ExtraEnv:        credEnv,              // HTTPS git creds + committer identity
		IdleTimeout:     subtaskIdleTimeout(), // SSE-activity based timeout: any stdout line resets the rolling idle timer, so a long-running tool call (npm install, go build, etc.) survives as long as it keeps emitting output. NOVA_SUBTASK_IDLE_TIMEOUT (default 30m).
		AddDirs:         addDirs,
		// The plan phase runs the CLI in plan mode: read-only tools + the
		// plan-file Write. llm.Gateway.streamArgs turns PermissionMode="plan"
		// into `--permission-mode plan` (instead of
		// --dangerously-skip-permissions) and delivers the persona via
		// --append-system-prompt so the CLI's own plan-mode instructions
		// survive.
		PermissionMode: planPermissionMode,
	}
	// The managed project CLAUDE.md travels through the CLI's own project
	// memory channel (a materialized copy granted via --add-dir), not
	// through the prompt text.
	claudeDoc.ApplyTo(&localOpts)
	cmd, cancel, hb := r.llm.GenerateCode(localOpts)
	// Hand the subprocess + cancel to the JobStore so StopSubTask can SIGTERM
	// it (gateway's exec.CommandContext chains SIGTERM → WaitDelay 5s →
	// SIGKILL). Must happen BEFORE `defer cancel()` so Stop can fire between
	// here and the deferred cleanup.
	job.SetCmd(cmd, cancel)
	// Install the process-group killer so a Stop request reaps the whole
	// tree (claude + its bash/git tool subprocesses), not just the direct
	// child. See store.Job.Cancel.
	job.SetGroupKiller(func(pgid int) {
		if pgid <= 0 {
			return
		}
		if err := llm.KillProcGroup(pgid, syscall.SIGTERM); err != nil {
			log.Printf("[sub-task] %s: failed to kill process group %d: %v", st.ID, pgid, err)
		}
	})
	defer cancel()
	// The row may have been stopped while we were getting here: between
	// MarkRunning and this point the runner resolves the working directory
	// and may create a git worktree, which can take minutes. job.Cancel()
	// was a NO-OP for that whole window (cmd/cancel were still nil), so a
	// Stop landing there killed nothing — the claude process would have
	// started anyway and kept editing the worktree while the card said
	// 已停止. Now that the process is killable, honor the stop.
	//
	// The empty outcome is deliberate: the CLI was never started, so there
	// is no result and no error to report. finishSubTask's stop-
	// reconciliation branch sees the row is 'stopped' and leaves it alone
	// (it does not overwrite the banner with a synthetic failure), and the
	// terminal write's `status != 'stopped'` guard is the backstop.
	if cur, gerr := r.subTaskSvc.Get(st.ID); gerr == nil && cur != nil && cur.Status == model.SubTaskStatusStopped {
		log.Printf("[sub-task] %s: stopped during workspace preparation — aborting before spawn", st.ID)
		job.Append(store.LogLine{Type: "message", Content: "⏹ 准备工作目录期间已被停止，未启动执行"})
		cancel()
		killProcessGroup(cmd)
		job.Finish(0, store.JobDone)
		return claudeStreamOutcome{}
	}
	// Absolute wall-clock ceiling (push/PR children only). Idle timeouts reset
	// on every emitted line, so a child that busy-polls CI never trips them;
	// this one is unconditional. 0 disables it.
	//
	// The killReason recorder is shared with runClaudeStream so the final
	// message can say "we stopped it at the wall-clock cap" instead of
	// blaming the CLI for a SIGKILL that we caused.
	var killReason claudeKillReason
	if hardTimeout > 0 {
		timer := time.AfterFunc(hardTimeout, func() {
			log.Printf("[sub-task] %s: hard timeout %v reached, cancelling claude", st.ID, hardTimeout)
			job.Append(store.LogLine{Type: "error", Content: "⏱️ 子任务达到总时长上限（" + hardTimeout.String() + "），已中止。"})
			killReason.set(killReasonHardTimeout)
			cancel()
			killProcessGroup(cmd)
		})
		defer timer.Stop()
	}
	// v0.5.x: phase tracker sink. nil unless the row is manual-triggered
	// (phaseEnabled gate). The closure also streams SSE markers + DB writes
	// synchronously inside the stream loop — fine because tracker.feed is
	// O(n) in delta length and the writes are cheap single-row UPDATEs.
	var phaseSinkFn func(string)
	if tracker != nil {
		phaseSinkFn = func(delta string) {
			tracker.feed(delta,
				func(prevPhase, markdown string) {
					// Live-flush the just-closed buffer to DB so a refresh
					// mid-run already shows the previous phase's content.
					if perr := r.subTaskSvc.UpdatePhaseOutput(st.ID, prevPhase, markdown); perr != nil {
						log.Printf("[sub-task] phase-flush %s for %s: %v", prevPhase, st.ID, perr)
					}
					job.Append(store.LogLine{Type: logTypePhaseSection, Phase: prevPhase, Content: markdown})
				},
				func(newPhase string) {
					job.Append(store.LogLine{Type: "phase", Content: phaseLabelFor(newPhase)})
				},
			)
		}
	}
	return runClaudeStream(subTaskSink{jobSink: jobSink{job: job}, workDir: workDir}, cmd, "sub-task", subUsage, phaseSinkFn, hb, defaultSubTaskToolResultMaxBytes, withStallTimeout(codingStallTimeout), withKillReason(&killReason), withOnStarted(func(pid int) {
		// The child is alive and its pid is known. Record it in BOTH places
		// that outlive this process:
		//
		//   - the JobStore (in-memory): so a Stop can signal the whole
		//     process GROUP (claude + its tool subprocesses) instead of
		//     only the direct child.
		//   - sub_tasks.child_pid (on disk): so a RESTARTED backend can
		//     find and kill the orphan this process leaves behind if it
		//     dies mid-run. Without this, the row said "error" while an
		//     agent kept editing the worktree — the "two agents at once"
		//     symptom.
		//
		// pgid == pid because the child is spawned with Setpgid (it is
		// the leader of its own process group).
		job.SetPID(pid, pid)
		if perr := r.subTaskSvc.SetChildPID(st.ID, pid, pid); perr != nil {
			log.Printf("[sub-task] failed to persist child_pid for %s: %v", st.ID, perr)
		}
	}))
}

// subTaskSink is jobSink plus the sub-task safety guard (streamGuard).
//
// It exists because a sub-task runs with --dangerously-skip-permissions
// inside a directory that may be the user's live repository: one bad tool
// call is unrecoverable, and the 2026-10-24 run showed that the model will
// happily try to "repair" its own missing working directory with rm -rf and
// a re-clone loop. Two checks, both evaluated by runClaudeStream:
//
//   - CheckStreamHealth: if workDir no longer exists, abort immediately.
//     This is language-agnostic — it does not depend on parsing the CLI's
//     English/Chinese error text — and it fires within one stream event of
//     the deletion.
//   - GuardToolUse: if a Bash command would delete/reset/move workDir or one
//     of its ancestors, veto it. The verdict is based on the path the
//     destructive operation really points at (see destructive_guard.go), so
//     removing a scratch worktree elsewhere stays possible.
//
// Both are deliberately conservative about workDir == "": an empty value
// disables the checks rather than matching everything.
type subTaskSink struct {
	jobSink
	workDir string
}

// CheckStreamHealth implements streamGuard.
func (s subTaskSink) CheckStreamHealth() string {
	if s.workDir == "" {
		return ""
	}
	if _, err := os.Stat(s.workDir); err != nil {
		if os.IsNotExist(err) {
			return "❌ 工作目录已被删除（" + s.workDir + "），已中止子任务。目录可能被外部进程移除；请检查后重新创建 worktree / 项目检出再重试。"
		}
		return "❌ 工作目录不可读（" + s.workDir + "）：" + err.Error() + "，已中止子任务。"
	}
	return ""
}

// GuardToolUse implements streamGuard.
func (s subTaskSink) GuardToolUse(toolName string, input map[string]interface{}) string {
	if s.workDir == "" || input == nil {
		return ""
	}
	cmd, _ := input["command"].(string)
	if cmd == "" {
		return ""
	}
	if reason := destructiveCommandReason(toolName, cmd, s.workDir); reason != "" {
		return "❌ 已阻止破坏性命令（会删除/重置工作目录 " + s.workDir + "）：" + truncateStr(cmd, 300) + "。" + reason
	}
	return ""
}

// The destructive-command guard itself lives in destructive_guard.go: it
// classifies the operator (cwd-implicit vs path-explicit) and decides on the
// operand it really points at, instead of vetoing any command that merely
// mentions the working directory.

// staleSourceCandidates builds the fallback chain of source session IDs to
// try when the primary source's JSONL is missing on disk.
//
//   - index 0: sourceSID — the caller's primary source (most context)
//   - index 1: parentSourceSID — the parent sub-task's own source; only
//     populated for AdjustSubTask / RedoSubTask / ContinueSubTask children.
//     StartSubTask and orchestrated children pass "".
//   - index 2: reqCodingSID — the requirement's main coding session
//     (requirements.coding_session_id).
//
// Returns de-duplicated, non-empty entries. Does NOT walk to
// req.DesignSessionID — same scope as subTaskSourceSID today. The
// fork=false (ContinueSubTask) path bypasses this chain entirely per the
// 2026-09-17 user decision to keep stale-session hard-fail semantics for
// --resume-in-place.
func staleSourceCandidates(sourceSID, parentSourceSID, reqCodingSID string) []string {
	seen := map[string]struct{}{}
	var out []string
	for _, sid := range []string{sourceSID, parentSourceSID, reqCodingSID} {
		if sid == "" {
			continue
		}
		if _, ok := seen[sid]; ok {
			continue
		}
		seen[sid] = struct{}{}
		out = append(out, sid)
	}
	return out
}

// finishSubTask persists the terminal state shared by the local and remote
// sub-task paths: map the three failure shapes onto an error artifact, or
// record the result + token usage + cost, then finish the job.
//
// Stop reconciliation: if StopSubTask already flipped this row to
// SubTaskStatusStopped (e.g. cancel landed while the goroutine was still
// streaming events), MarkStopped has prepended the "⏹ 用户中止于 …" banner
// to the artifact. We must NOT clobber that banner with the claude
// finalResult (or a generic error), and we must NOT reset status away from
// "stopped". Instead we just stamp token / cost / duration / completed_at /
// model via UpdateRunStatsOnStop so the dashboard still sees the resolved
// usage numbers, and finish the JobStore job so SSE subscribers unblock.
// saveThinking persists the captured reasoning for manual sub-tasks. Failure
// is logged only — it must never affect the status already written.
func (r *SubTaskRunner) saveThinking(st *model.SubTask, out claudeStreamOutcome) {
	if out.thinking == "" || !phaseEnabledForRun(st.TaskKind, st.Source) {
		return
	}
	if err := r.subTaskSvc.SaveThinking(st.ID, out.thinking); err != nil {
		log.Printf("[sub-task] failed to persist thinking for %s: %v", st.ID, err)
	}
}

// attemptSID is the session id this attempt owns on the row. When non-empty
// the terminal write is a compare-and-set on it (FinishForSession), so a
// late write from a superseded goroutine cannot clobber the artifact /
// token / status of the attempt that replaced it.
//
// Empty = no session guard (the legacy unconditional write). That is the
// right choice for rows whose session id the run never established (the
// push/PR shell children, which do not run a claude session at all).
func (r *SubTaskRunner) finishSubTask(st *model.SubTask, job *store.Job, out claudeStreamOutcome, modelName string, startTime time.Time, phaseTrack *phaseTracker, hooks subTaskFinishHooks, attemptSID string) {
	tokens := model.SubTaskTokens{
		Input:         out.lastUsage.InputTokens,
		Output:        out.lastUsage.OutputTokens,
		CacheCreation: out.lastUsage.CacheCreationTokens,
		CacheRead:     out.lastUsage.CacheReadTokens,
	}
	costCents := computeSubTaskCostCents(modelName, tokens, r.claudeCfg)

	// Stop-reconciliation short-circuit. Re-read the row to catch the
	// (unlikely) race where StopSubTask's MarkStopped landed AFTER Run's
	// deferred snapshot but BEFORE we reach this Finish call. Get is the
	// safest helper here — it doesn't take a connection-pool slot the way a
	// raw QueryRow would, and SubTaskService already owns the column list.
	if cur, gerr := r.subTaskSvc.Get(st.ID); gerr == nil && cur.Status == model.SubTaskStatusStopped {
		job.Append(store.LogLine{Type: "done", Content: "⏹ 子任务已被用户中止，跳过 artifact 写入"})
		// Manual sub-task path: orchestration self-heal doesn't apply
		// (batch_id='') so the session-id guard is unnecessary; pass "" to
		// keep the legacy unconditional-write behavior.
		if perr := r.subTaskSvc.UpdateRunStatsOnStop(st.ID, attemptSID, modelName, tokens, costCents, startTime); perr != nil {
			log.Printf("[sub-task] failed to persist run-stats-on-stop for %s: %v", st.ID, perr)
		}
		r.saveThinking(st, out)
		// The run was cancelled by the user. A requirement-level Review still
		// has to leave the 'running' state on its code_reviews row — the
		// requirement page reads that row's status to decide whether the
		// round is "still going" or "stopped", and a row stuck at 'running'
		// would never resolve.
		if hooks.onFinished != nil {
			hooks.onFinished(st, out, "")
		}
		job.Finish(0, store.JobDone)
		log.Printf("[sub-task] job %s already stopped for %s, kept stopped artifact", job.ID, st.ID)
		return
	}

	finalStatus := model.SubTaskStatusDone
	var artifactBody string
	// The plan phase writes its output to sub_task_plans, not to the artifact.
	// The plan-file Write tool_use fires BEFORE the model's final API call, so
	// a failed trailing call can still leave a usable plan — same precedence
	// as the architect stage: planContent (plan-file Write / ExitPlanMode)
	// first, finalResult as the fallback for gateways that don't emit
	// tool_use blocks.
	//
	// This branch sits BEFORE the generic switch because in plan mode
	// finalResult may legitimately be empty while planContent is not (the
	// plan is the whole product of this run).
	planMode := subTaskPlanMode(st)
	if planMode {
		planMarkdown := strings.TrimSpace(out.planContent)
		if planMarkdown == "" {
			planMarkdown = strings.TrimSpace(out.finalResult)
		}
		switch {
		case out.staleSession:
			// The plan phase forks the parent's session, so a missing
			// session file fails it the same way it fails any other
			// sub-task. Report the precise cause instead of the generic
			// "no plan produced" message.
			finalStatus = model.SubTaskStatusError
			artifactBody = "❌ 源会话已失效（session 文件不存在），无法产出方案。请重新发起 coding 后再试。"
			job.Append(store.LogLine{Type: "error", Content: artifactBody})
		case out.errMsg != "":
			finalStatus = model.SubTaskStatusError
			artifactBody = "❌ " + strings.TrimPrefix(out.errMsg, "❌ ")
			job.Append(store.LogLine{Type: "error", Content: artifactBody})
			if out.errKind != "" {
				job.SetErrorKind(out.errKind)
			}
		case planMarkdown == "":
			finalStatus = model.SubTaskStatusError
			artifactBody = "❌ Claude 未产出实施方案，请重试"
			job.Append(store.LogLine{Type: "error", Content: artifactBody})
		default:
			if err := r.subTaskSvc.SavePlan(st.ID, planMarkdown); err != nil {
				log.Printf("[sub-task] failed to persist plan for %s: %v", st.ID, err)
			}
			artifactBody = "📐 方案已生成。审阅后可转 auto 模式进入实现阶段。"
			job.Append(store.LogLine{Type: "done", Content: "✅ 子任务方案已生成！"})
		}
	} else {
		switch {
		case out.staleSession:
			finalStatus = model.SubTaskStatusError
			// Three-way diagnostic split for "源会话已失效". The legacy
			// generic wording stays the default fallback (and keeps the
			// literal substring "session 文件不存在" that existing log-grep
			// alerts key off). The three side-specific messages are
			// strictly additions — a downstream monitor that only greps
			// for the substring still matches.
			switch out.SessionFileMissingSide {
			case "remote":
				artifactBody = "❌ 远端 Agent 服务器上找不到源会话文件（上行失败 / 文件被清理）。建议：1) 重新发起 coding；2) 勾选「新会话（含需求上下文）」；3) 到「设置 → Agent 服务器 → 安装依赖」复检。"
			case "local":
				artifactBody = "❌ 本地 Claude 会话目录中找不到源会话文件。建议：1) 重新发起 coding；2) 勾选「新会话（含需求上下文）」。"
			case "sync-failed":
				artifactBody = "❌ 会话文件 SFTP 同步失败。建议：1) 重试；2) 检查 Agent 服务器磁盘与 ~/.claude/projects/ 写权限；3) 勾选「新会话（含需求上下文）」。"
			default:
				artifactBody = "❌ 源会话已失效（session 文件不存在），请重新发起 coding 后再试。"
			}
			job.Append(store.LogLine{Type: "error", Content: artifactBody})
		case out.errMsg != "":
			finalStatus = model.SubTaskStatusError
			// The guard messages already carry their own "❌" marker; prefixing
			// another one produced "❌ ❌ 已阻止破坏性命令…".
			artifactBody = "❌ " + strings.TrimPrefix(out.errMsg, "❌ ")
			job.Append(store.LogLine{Type: "error", Content: artifactBody})
			if out.IdleTimeoutHit {
				// v0.5.x: rolling idle ctx fired (streamEventCount > 0, then SIGKILL).
				// Distinct from "stalled" so the UI / batch retries can choose
				// between resuming (idle) and investigating the proxy (stalled).
				job.SetErrorKind("idle-timeout")
			} else if out.stalledByWatchdog != nil && out.stalledByWatchdog.Load() {
				job.SetErrorKind("stalled")
			} else if out.killReason == killReasonTeardown || out.killReason == killReasonHardTimeout {
				// We stopped the CLI ourselves before it produced a result.
				// Distinct from the two above: nothing is wrong with the proxy
				// or the stream — the run simply never got anywhere.
				job.SetErrorKind("terminated")
			} else if out.errKind != "" {
				// The CLI rejected the turn for a reason we can name (e.g. the
				// model's per-response output budget was exhausted and the
				// reply was truncated). The batch's automatic re-arm already
				// retries a failed child, and the retry prompt carries the
				// "write in small pieces" constraint — so labelling the
				// failure is enough; the child does not need its own resume
				// loop.
				job.SetErrorKind(out.errKind)
			}
		case out.finalResult == "":
			finalStatus = model.SubTaskStatusError
			artifactBody = "❌ Claude 未返回结果，请重试"
			job.Append(store.LogLine{Type: "error", Content: artifactBody})
		default:
			// The CLI's "result" event repeats the assistant's final text, which
			// was already streamed as "message" lines. Emitting it again showed
			// the user the same conclusion twice — a big part of the "the agent
			// keeps answering the same thing" impression. Skip the duplicate.
			if !out.resultRepeatsLastMessage {
				job.Append(store.LogLine{Type: "result", Content: strings.TrimSpace(out.finalResult)})
			}
			artifactBody = out.finalResult
			// A Review rewrites the raw model output into the artifact body
			// BEFORE the artifact is built: the trailing JSON contract block is
			// machine payload, not report prose, and the card would render it as
			// a stray code fence. The rewrite is exactly the project-level
			// Review's `result_md`口径 (contract stripped), so both surfaces
			// show the same thing.
			if hooks.transformReport != nil {
				if transformed := hooks.transformReport(out.finalResult); transformed != "" {
					artifactBody = transformed
				}
			}
			// push_pr 子任务的 prompt 只覆盖 git push + gh/glab/tea pr create,
			// Claude 的 finalResult 里基本只有 PR/MR 链接是 http(s) URL。emit 一个
			// 独立的 pr_link 事件让前端的 applyMergeSignals 能识别,同时把 URL
			// 追加到 artifact body 末尾(appendPRLineToBody 在 URL 已被 Claude 粘贴
			// 时跳过,避免重复),让 SubTaskPanel 的 MarkdownRender 正文里始终可见。
			if st.Source == model.SubTaskSourcePushPR {
				if u := extractPRURL(out.finalResult); u != "" {
					job.Append(store.LogLine{Type: "pr_link", Content: u})
					artifactBody = appendPRLineToBody(artifactBody, u)
				}
			}
			// "✅ 子任务完成！" only on the success path. It used to be appended
			// unconditionally, so a failed run persisted a log that said "error"
			// AND "完成" at the same time.
			job.Append(store.LogLine{Type: "done", Content: "✅ 子任务完成！"})
		}
	}

	artifact := buildSubTaskArtifact(st, modelName, artifactBody, time.Now())
	// v0.5.x: 三阶段落库分支。仅手动触发且 tracker 走过 phase 路径时，
	// 调 FinishWithPhases 一次性写齐 4 列；其它路径继续走 Finish 保持行为不变。
	// phase_emitted 也只在这里被写为 1——StartSubTask / Adjust / Redo / Continue
	// 都走这条分支；auto / push_pr 路径上的 Finish 不动这列。
	usePhaseFinish := phaseEnabledForRun(st.TaskKind, st.Source) && phaseTrack != nil
	understanding, implementation, summary, phaseEmitted := func() (string, string, string, bool) {
		if phaseTrack == nil {
			return "", "", "", false
		}
		u, i, s, e := phaseTrack.flushBuffers()
		return u, i, s, e
	}()
	// The terminal write is a compare-and-set on the attempt's session id
	// (FinishForSession). A late write from a superseded goroutine — one
	// whose row was re-claimed by a newer attempt — then matches nothing
	// and is dropped, instead of overwriting the newer attempt's artifact,
	// token counters and status.
	//
	// An empty attemptSID keeps the legacy unconditional write (the
	// push/PR shell children, which never establish a claude session).
	finish := func(expectedSessionID string) error {
		if expectedSessionID != "" {
			return r.subTaskSvc.FinishForSession(st.ID, expectedSessionID, finalStatus, artifact, modelName, tokens, costCents, startTime)
		}
		return r.subTaskSvc.Finish(st.ID, finalStatus, artifact, modelName, tokens, costCents, startTime)
	}
	if usePhaseFinish && phaseEmitted {
		if perr := r.subTaskSvc.FinishWithPhases(
			st.ID, finalStatus, artifact,
			struct{ Understanding, Implementation, Summary string }{understanding, implementation, summary},
			modelName, tokens, costCents, startTime, attemptSID,
		); perr != nil {
			log.Printf("[sub-task] failed to persist finish-with-phases for %s: %v", st.ID, perr)
			// Fallback to legacy Finish so the row isn't left stuck in 'running'.
			if perr2 := finish(attemptSID); perr2 != nil {
				log.Printf("[sub-task] failed to persist fallback Finish for %s: %v", st.ID, perr2)
			}
		}
	} else {
		if perr := finish(attemptSID); perr != nil {
			log.Printf("[sub-task] failed to persist finish for %s: %v", st.ID, perr)
		}
	}
	r.saveThinking(st, out)
	// The Review hook writes the report back onto its code_reviews row. It
	// runs AFTER the sub-task row is terminal so the requirement page's card
	// and the report never disagree about which run finished first.
	//
	// A hook failure is logged, never fatal: the sub-task row is already
	// persisted, and losing the report write means the round shows up as
	// "running" on the review row — recoverable by re-running, and strictly
	// better than losing the finished artifact.
	if hooks.onFinished != nil {
		hooks.onFinished(st, out, artifactBody)
	}
	// Best-effort bump parent requirement updated_at on terminal sub-task
	// transitions (done/error/stopped). A touch failure never blocks the
	// sub-task lifecycle — the row + job are already persisted above.
	if r.reqSvc != nil {
		if perr := r.reqSvc.Touch(st.RequirementID); perr != nil {
			log.Printf("[sub-task] touch parent %s: %v", st.RequirementID, perr)
		}
	}
	// The job status must agree with the sub-task status. It used to be
	// hardcoded to (0, JobDone) — a failed run was persisted as a *successful*
	// job with exit_code=0, which is what made the durable record contradict
	// the failure the user saw in the UI.
	if finalStatus == model.SubTaskStatusDone {
		job.Finish(0, store.JobDone)
	} else {
		job.Finish(1, store.JobError)
	}
	log.Printf("[sub-task] job %s finished for %s status=%s", job.ID, st.ID, finalStatus)
}

// roleConfig loads a role's system prompt + model + the Claude config the
// role is bound to (so the sub-task executor can run against the role's
// chosen gateway, not just the global active one). On miss it returns
// empty strings so a broken role config never blocks the sub-task.
func (r *SubTaskRunner) roleConfig(key string) (systemPrompt, model, configID string) {
	if r.roleSvc == nil {
		return "", "", ""
	}
	rr, err := r.roleSvc.GetByKey(key)
	if err != nil {
		log.Printf("[sub-task] role %q not found, using CLI defaults: %v", key, err)
		return "", "", ""
	}
	cfg, _ := r.claudeCfg.ResolveRoleConfig(rr)
	cid := ""
	if cfg != nil {
		cid = cfg.ID
	}
	return rr.SystemPrompt, rr.Model, cid
}

// usageCtxFor builds a usageCtx for one sub-task claude invocation. Mirrors
// WizardHandler.usageCtxFor but takes the runner's deps directly.
func (r *SubTaskRunner) usageCtxFor(step, requirementID, projectID, jobID, model, meta, summary string) *usageCtx {
	configID, currency := activeConfigMetaFor(r.claudeCfg)
	return &usageCtx{
		Rec:            r.usageSvc,
		RequirementID:  requirementID,
		ProjectID:      projectID,
		JobID:          jobID,
		Step:           step,
		Model:          model,
		ClaudeConfigID: configID,
		Currency:       currency,
		Meta:           meta,
		Summary:        summary,
	}
}

// usageCtxForConfig is usageCtxFor with the sub-task's RESOLVED config id (the
// inherited / picked one, which is often not the global active config). Same
// rationale as WizardHandler.usageCtxForConfig: the token_usage row must name
// the config that actually served the run, otherwise the requirement's usage
// table shows the active config next to a model it doesn't offer and the
// per-config cost rollups land on the wrong row.
func (r *SubTaskRunner) usageCtxForConfig(step, requirementID, projectID, jobID, model, meta, summary, resolvedConfigID string) *usageCtx {
	ctx := r.usageCtxFor(step, requirementID, projectID, jobID, model, meta, summary)
	if resolvedConfigID != "" && r.claudeCfg != nil {
		ctx.ClaudeConfigID = resolvedConfigID
		if c, err := r.claudeCfg.Get(resolvedConfigID); err == nil && c != nil {
			ctx.Currency = c.Currency
		}
	}
	return ctx
}

// mentionedSkills parses @slug mentions from text and returns the matching
// skill rows. Same as WizardHandler.mentionedSkills but operates on the
// runner's skillSvc so the runner stays decoupled from WizardHandler.
func (r *SubTaskRunner) mentionedSkills(text string) []llm.MentionedSkill {
	if r.skillSvc == nil {
		return nil
	}
	slugs := parseAtMentions(text)
	if len(slugs) == 0 {
		return nil
	}
	rows, _ := r.skillSvc.SkillsBySlug(slugs)
	if len(rows) == 0 {
		return nil
	}
	out := make([]llm.MentionedSkill, 0, len(rows))
	for _, x := range rows {
		out = append(out, llm.MentionedSkill{Slug: x.Slug, Description: x.Description, Content: x.Content})
	}
	return out
}

// activeConfigMetaFor is a free-function equivalent of the per-handler
// activeConfigMeta methods. Returns the active claude config's id + currency;
// empty on no config / any lookup error so a pricing gap never blocks a
// sub-task run.
func activeConfigMetaFor(claudeCfg *service.ClaudeConfigService) (id, currency string) {
	if claudeCfg == nil {
		return "", ""
	}
	c, err := claudeCfg.ActiveConfig()
	if err != nil || c == nil {
		return "", ""
	}
	return c.ID, c.Currency
}

// subtaskIdleTimeout is the rolling-window size: a sub-task whose stdout goes
// idle for this duration has its rolling ctx cancelled (and is therefore
// surfaced as error_kind="idle-timeout" rather than "stalled"). Defaults to
// 30m; tunable via NOVA_SUBTASK_IDLE_TIMEOUT. Long-running tool calls
// (npm install, go build, etc.) can survive as long as they keep emitting
// stdout.
func subtaskIdleTimeout() time.Duration {
	const def = 30 * time.Minute
	raw := os.Getenv("NOVA_SUBTASK_IDLE_TIMEOUT")
	if d, err := time.ParseDuration(raw); err == nil && d > 0 {
		return d
	}
	return def
}

// subtaskPushTimeout is the absolute wall-clock ceiling applied to push_pr /
// push_base sub-tasks (NOVA_SUBTASK_TIMEOUT, default 15m). These children do
// a bounded amount of work — commit, merge base, push, open a PR — so a run
// that exceeds 15 minutes is stuck, not busy. The 2026-10-24 push sub-task
// burned 11 minutes polling `gh pr checks` after the PR already existed.
//
// Deliberately NOT applied to ordinary coding sub-tasks: "how long may a real
// implementation take" has no safe answer, and the rolling idle timeout
// already covers the silent case.
func subtaskPushTimeout() time.Duration {
	const def = 15 * time.Minute
	raw := os.Getenv("NOVA_SUBTASK_TIMEOUT")
	if d, err := time.ParseDuration(raw); err == nil && d > 0 {
		return d
	}
	return def
}
