package handler

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/novaworkbench/backend/internal/llm"
	"github.com/novaworkbench/backend/internal/model"
	"github.com/novaworkbench/backend/internal/service"
	gossh "github.com/novaworkbench/backend/internal/ssh"
	"github.com/novaworkbench/backend/internal/store"
	"github.com/novaworkbench/backend/internal/util"
)

// ---- Remote Agent-server execution -----------------------------------------

// remoteCodingInput is the bag of pre-computed values the StartCoding
// goroutine hands to runRemoteCoding. Pulling these into a struct keeps the
// signature readable and forces callers to acknowledge the same dependencies
// the local branch already resolved (prompt, workDir, session threading).
//
// Dev-stage retains this struct because it carries dev-specific fields
// (startCodingReq + FreshSession + Bare) that the architect stage does not
// need. The shared SSH / worktree / session-sync / worker-call trunk lives in
// prepareRemoteAgentRun and is fed by remoteRunInput (below).
type remoteCodingInput struct {
	job           *store.Job
	serverID      string
	req           startCodingReq
	reqRow        *model.Requirement
	prompt        string
	workDir       string // local worktree path (used only for SFTP upload source)
	sourceSID     string
	fork          bool
	sessionArg    string
	forkSessionID string
	model         string
	// Effort is the reasoning-effort tier (claude CLI --effort) for the
	// remote coding run. Forwarded to the worker as a CLI flag.
	Effort         string
	claudeConfigID string // role-bound claude config; empty = global active
	usage          *usageCtx
	// FreshSession skips the --resume path entirely: when true, no
	// `--resume <sourceSID>` flag is sent to the worker (a brand-new
	// session id is still minted and passed as `--session-id` so the
	// outcome records are coherent), Step 3 SFTP upload is skipped
	// (nothing to resume → no jsonl to push), and the wizard_remote
	// caller's --fork-session flag is also dropped (a pure "new
	// session" run shouldn't fork anything). The runner injects a
	// ## 父任务上下文 block at the top of the prompt so the new session
	// still knows the requirement title / design / parent context.
	FreshSession bool
	// Bare marks the 「新会话（裸 claude）」 session mode: skip --resume AND
	// skip the role system prompt — pass SystemPrompt="" so the worker
	// invokes claude with only the user's free-text body and CLI built-in
	// defaults. Documented separately from FreshSession because the local
	// path's SystemPrompt selection differs (remote always passes ""), but
	// the SubTaskRunner.Run priority is bare > freshSession > fork so the
	// audit trail matches whichever flag the caller actually set.
	Bare bool
	// SyncMode — code-transport mode ("" / "local") forwarded to the
	// remote sync script as NOVA_SYNC_MODE. "" = origin clone/push,
	// "local" = git bundle over SFTP. Populated by runRemoteCoding callers
	// (StartCoding / schedule_executor / SubTaskRunner) from
	// codingRunParams.SyncMode; see remoteRunInput.SyncMode for the
	// architect-stage equivalent.
	SyncMode string
	// AddDirs lists directories the remote claude session is granted read
	// access to via the CLI's --add-dir flag — the directories the user
	// authorized for this requirement. The paths resolve on the AGENT HOST.
	// See remoteRunInput.AddDirs for the full semantics.
	AddDirs []string
	// PermissionMode is forwarded to the worker's claude invocation.
	// Empty = --dangerously-skip-permissions (the dev default);
	// "plan" = --permission-mode plan (the read-only plan phase of a
	// plan-mode sub-task).
	//
	// The worker already understands both values (agent-worker/server.mjs and
	// its in-tree copy both map permissionMode === 'plan' to
	// --permission-mode plan), so no worker change is needed.
	PermissionMode string
	// worktreeRoot is the resolved per-server work root (see
	// agentWorktreeRootFor) — set once the server row is loaded and used for
	// every scratch-clone / worktree / bundle path in this run.
	worktreeRoot string
}

// startCodingReq mirrors the anonymous struct StartCoding decodes so the
// remote helper doesn't have to redefine field tags. Keeping this as a named
// type keeps runRemoteCoding self-documenting.
type startCodingReq struct {
	ProjectPath      string
	RequirementTitle string
	RequirementDesc  string
	RequirementID    string
	BranchName       string
	BaseBranch       string
	Model            string
	// Effort is the reasoning-effort tier (claude CLI --effort) forwarded to
	// the worker. Empty = the worker keeps the CLI's own default.
	Effort        string
	ReadKnowledge bool
	AgentServerID string
}

// remoteRunInput is the SHARED parameter struct consumed by
// prepareRemoteAgentRun. It owns every field the Agent-server side of a
// Claude CLI task needs up to and including the worker invocation + stream
// parse — SSH dial, git worktree / base repo / branch strategy, session
// jsonl up-sync, workerRunBody construction, env pinning, health probe,
// POST /v1/run, NDJSON parse, session jsonl down-sync. Callers (dev coding,
// architect design) diverge only AFTER this helper returns — commit + push
// for coding, design_docs write for architect.
//
// Field shape is a subset of remoteCodingInput minus dev-only fields
// (startCodingReq, FreshSession). PermissionMode is the new one: the
// architect stage runs in plan mode (Claude is read-only + writes its plan
// to ~/.claude/plans/<slug>.md); the dev stage leaves it empty so the
// worker falls back to --dangerously-skip-permissions.
type remoteRunInput struct {
	job           *store.Job
	serverID      string
	reqRow        *model.Requirement
	prompt        string
	workDir       string // local worktree path (used only for SFTP upload source)
	sourceSID     string
	fork          bool
	sessionArg    string
	forkSessionID string
	model         string
	// Effort is the reasoning-effort tier (claude CLI --effort) for the
	// remote run. Forwarded to the worker as a CLI flag.
	Effort         string
	claudeConfigID string
	usage          *usageCtx
	// PermissionMode is forwarded to the worker (see workerRunBody).
	// Empty = worker uses --dangerously-skip-permissions (dev default).
	// "plan" = worker uses --permission-mode plan (architect default).
	PermissionMode string
	// AddDirs lists directories the remote claude session is granted read
	// access to via the CLI's --add-dir flag. These are the directories the
	// user authorized for the requirement (see
	// service.RequirementDirService) — the same list the local path hands
	// to llm.StreamOpts.AddDirs.
	//
	// The paths are interpreted on the AGENT HOST, not on the NovaWorkbench
	// host: a grant made for a local run means nothing remotely unless the
	// same absolute path exists there. The CLI ignores unknown --add-dir
	// paths, so a stale grant degrades to "no access" instead of failing
	// the run.
	AddDirs []string
	// SyncMode is the code-transport mode for the run. "" (default) = origin
	// clone/push (the agent host has to be able to reach the project's git
	// remote); "local" = git bundle over SFTP (for self-hosted repos with no
	// reachable remote). The value is passed into the remote sync script as
	// NOVA_SYNC_MODE so the agent can pick between `git fetch` and the bundle
	// path. The architect stage forwards it from the design toolbar; the
	// coding stage forwards it from codingRunParams.SyncMode.
	SyncMode string
	// branch is the feature-branch name the helper should check out /
	// create on the remote worktree. Only meaningful for dev; architect
	// sets it to "" since the plan-mode run does not need a branch and
	// git operations on the remote worktree are reduced to the
	// worktree creation step.
	branch string
	// baseBranch lets the architect caller pin the base branch for
	// git worktree creation; empty falls back to project.DefaultBranch
	// then "main". Dev callers already resolve this on their side and
	// pre-populate it.
	baseBranch string
	// heartbeats is the rolling-ctx heartbeat channel produced by
	// prepareRemoteAgentRun; passed to parseStreamJSONFromReader so the
	// idle timer resets on every NDJSON line. Populated by the helper
	// (caller leaves it nil).
	heartbeats chan<- struct{}
	// SystemPrompt is forwarded to the worker as `systemPrompt`.
	// For the architect stage it carries the role persona (+ attachment
	// manifest) — the local path passes the same string via
	// llm.StreamOpts.SystemPrompt, so local and remote runs behave
	// identically. Empty when the 「设计者上下文」toggle is off: the
	// worker then emits no --append-system-prompt at all and the remote
	// claude falls back to its own default system prompt.
	// The coding callers carry their persona inside the -p payload
	// (see workerRunRequest's docstring), so they leave this zero.
	// The wiki caller passes its role persona here so the remote run gets
	// the same role persona the local run gets; in plan mode the worker
	// appends it via --append-system-prompt rather than replacing the
	// CLI's plan-mode instructions.
	SystemPrompt string
	// DisallowedTools is forwarded to the worker as `disallowedTools`
	// (→ claude --disallowedTools "A B C"). Empty for architect / coding.
	// The wiki caller passes wikiDisallowedTools; dropping it on the remote
	// path would let Claude spawn Explore sub-agents and return nothing but
	// a "等待回收中…" preamble, which finalizeWikiRun then rejects — i.e.
	// remote wiki would fail 100% of the time.
	DisallowedTools []string
	// stageLabel is the log tag passed to parseStreamJSONFromReader.
	// Empty falls back to "architect-design" so existing callers keep the
	// exact log prefix they had before the field existed.
	stageLabel string
	// worktreeRoot is the resolved per-server work root (see
	// agentWorktreeRootFor). Populated by prepareRemoteAgentRun once the
	// server row is loaded; every remote path below derives from it.
	worktreeRoot string
}

// remoteArchitectInput is the architect-stage wrapper around remoteRunInput.
// Defined as a thin named type so future architect-specific knobs (a
// post-run design_docs write helper, plan-mode-only logs, etc.) have a place
// to land without growing the shared struct.
type remoteArchitectInput struct {
	*remoteRunInput
}

// RunRemoteCoding exposes runRemoteCoding as a func value for SubTaskRunner.
// main injects it via SubTaskRunner.SetRemoteCoding so every child dispatch
// (manual sub-task / orchestrated child / merge push+PR sub-task) can run on
// the Agent server the parent requirement was developed on without the runner
// depending on the wizard handler's full dependency set.
func (h *WizardHandler) RunRemoteCoding(in *remoteCodingInput) claudeStreamOutcome {
	return h.runRemoteCoding(in)
}

// materializeRemoteClaudeDoc SFTPs the managed project-level CLAUDE.md onto
// the Agent host so the remote claude run loads it through the CLI's own
// project-memory channel.
//
// The managed copy lives in the DB, so it has to be written out as a real
// file for the CLI to find. It goes to a directory NEXT TO the remote
// worktree — never inside it: the worktree is a git checkout of the user's
// repository, and the auto commit-push-PR flow runs `git add -A`, so a
// managed copy inside it would be committed into the user's branch.
//
// The returned directory is what the caller passes as ClaudeMdDir, so the
// worker grants it with --add-dir and enables the "CLAUDE.md dirs" env var.
//
// Failure policy: best-effort. When the upload fails the caller falls back
// to the prompt-level injection, so the run still carries the project's
// conventions.
func (h *WizardHandler) materializeRemoteClaudeDoc(client *gossh.Client, job *store.Job, worktreeRoot string, req *model.Requirement) string {
	return materializeRemoteClaudeDoc(client, job, worktreeRoot, h.projectSvc, req)
}

// materializeRemoteClaudeDoc is the shared implementation behind the wizard
// and review remote paths.
//
// The document is written to <worktreeRoot>/<projectID>/memory/CLAUDE.md —
// NEXT TO the worktree, never inside it: the worktree is a git checkout of
// the user's repository, and the auto commit-push-PR flow runs `git add -A`,
// so a managed copy inside it would be committed into the user's branch.
//
// Returns the directory holding the materialized copy, or "" when there is
// no managed document (or the upload failed) — the caller then falls back to
// the prompt-level injection.
func materializeRemoteClaudeDoc(client *gossh.Client, job *store.Job, worktreeRoot string, projectSvc claudeDocReader, req *model.Requirement) string {
	if client == nil || req == nil || req.ProjectID == "" || projectSvc == nil {
		return ""
	}
	doc, err := projectSvc.ClaudeDoc(req.ProjectID)
	if err != nil {
		log.Printf("[run-remote] load claude doc for project %s failed: %v", req.ProjectID, err)
		return ""
	}
	if doc == nil || strings.TrimSpace(doc.Content) == "" {
		return ""
	}
	remoteDir := worktreeRoot + "/" + req.ProjectID + "/memory"
	remotePath := remoteDir + "/CLAUDE.md"
	if err := client.WriteFile(remotePath, []byte(strings.TrimSpace(doc.Content)), 0o644); err != nil {
		log.Printf("[run-remote] claude doc materialize %s failed: %v", remotePath, err)
		if job != nil {
			job.Append(store.LogLine{Type: "warning", Content: "⚠️ 远端项目 CLAUDE.md 落盘失败，将改用提示词注入: " + err.Error()})
		}
		return ""
	}
	return remoteDir
}

// materializeRemoteSkills SFTPs the @slug-mentioned skills for a requirement
// into the remote worktree as real SKILL.md files, mirroring the local
// MaterializeSkillFiles so a remote Claude run auto-discovers the same skills
// (.claude/ is gitignored, so git sync never carries them). Best-effort:
// failures are logged into the job and swallowed — a missing skill file
// degrades to "skill not invoked" rather than aborting the run.
func (h *WizardHandler) materializeRemoteSkills(client *gossh.Client, job *store.Job, remoteWorkDir, reqTitle, reqDesc string) {
	if h.skillSvc == nil || client == nil || remoteWorkDir == "" {
		return
	}
	skills := h.mentionedSkills(reqTitle + " " + reqDesc)
	if len(skills) == 0 {
		return
	}
	for _, sk := range skills {
		slug := strings.TrimSpace(sk.Slug)
		if slug == "" {
			continue
		}
		remotePath := remoteWorkDir + "/.claude/skills/" + slug + "/SKILL.md"
		if err := client.WriteFile(remotePath, llm.RenderSkillMD(sk), 0o644); err != nil {
			log.Printf("[run-remote] skill materialize %s failed: %v", remotePath, err)
			job.Append(store.LogLine{Type: "warning", Content: "⚠️ 远端 skill 落盘失败: @" + slug + " (" + err.Error() + ")"})
		}
	}
}

// runRemoteCoding is the Agent-server equivalent of the local runClaudeStream
// block in StartCoding. It opens an SSH session, ensures the project lives in
// a per-requirement git worktree under /tmp/nova-agent/<projectID>/<reqID>,
// uploads the local claude session dir so --resume picks up the right jsonl,
// runs the same claude CLI invocation, parses the stream-json output, then
// pushes the resulting commits back to origin and re-syncs the session dir
// back to local. Returns the same claudeStreamOutcome shape as the local
// path so the caller can reuse its terminal-state handling.
func (h *WizardHandler) runRemoteCoding(in *remoteCodingInput) claudeStreamOutcome {
	if h.agentSvrSvc == nil {
		return claudeStreamOutcome{errMsg: "Agent 服务器服务未初始化"}
	}

	// Rolling ctx: idle window (default 30m, NOVA_AGENT_IDLE_TIMEOUT) resets
	// every time the remote stream emits an NDJSON line; absolute cap
	// (default 8h, NOVA_AGENT_MAX_TOTAL_TIMEOUT) prevents zombie workers
	// from holding memory forever.
	ctx, cancel, hb := newRollingCtx("remote-coding", agentIdleTimeout())
	defer cancel()
	absCtx, absCancel := context.WithTimeout(ctx, agentMaxTotalTimeout())
	defer absCancel()
	ctx = absCtx

	// Load the (decrypted) credential before anything else — a missing master
	// key surfaces here as a clear error instead of a generic SSH failure.
	srv, plain, err := h.agentSvrSvc.GetWithCredential(in.serverID)
	if err != nil {
		return claudeStreamOutcome{errMsg: "无法读取 Agent 服务器凭据: " + err.Error()}
	}
	// Resolve this server's work root once; every path below derives from it.
	in.worktreeRoot = agentWorktreeRootFor(srv)
	in.job.Append(store.LogLine{Type: "phase", Content: "🔌 连接到 Agent 服务器 " + srv.Name + " (" + srv.Host + ")"})

	client, err := gossh.Dial(ctx, srv.Host, srv.Port, srv.Username, srv.AuthType, plain)
	if err != nil {
		return claudeStreamOutcome{errMsg: "SSH 连接失败: " + err.Error()}
	}
	defer client.Close()

	// The code-sync step below creates the project's scratch clone and this
	// requirement's worktree under the work root. Make sure the directory
	// exists and is writable as this SSH user before touching git — otherwise
	// a missing / read-only root surfaces as an opaque `git clone` EACCES with
	// the run already partly set up.
	if werr := ensureRemoteWorkRoot(ctx, client, in.worktreeRoot, in.job, false); werr != nil {
		return claudeStreamOutcome{errMsg: werr.Error()}
	}

	// Step 2: code sync. baseRepo / wtPath give the per-requirement worktree
	// that mirrors the local branch-isolation model; HOW code gets into that
	// worktree (and back out) is delegated to a codeTransport so the two
	// strategies — origin clone/push vs local git-bundle over SFTP — don't
	// clutter this trunk. See originTransport / bundleTransport below.
	if in.reqRow == nil {
		return claudeStreamOutcome{errMsg: "远程执行需要已保存的需求记录（缺 Requirement）"}
	}
	// Local-sync mode (self-hosted repo with no reachable remote) is decided by
	// the persisted sync_mode and completely bypasses the OriginURL check — the
	// bundle transport never touches origin.
	localSync := in.reqRow.SyncMode == service.SyncModeLocal
	var tr codeTransport = originTransport{}
	if !localSync {
		originURL, oerr := h.projectSvc.OriginURL(in.reqRow.ProjectID)
		if oerr != nil || originURL == "" {
			return claudeStreamOutcome{errMsg: "项目未配置 git 远程仓库，无法在 Agent 服务器执行。请先在项目设置中配置 origin，或在启动开发时选择「本地仓库同步」。" + errString(oerr)}
		}
		tr = originTransport{originURL: originURL, projectID: in.reqRow.ProjectID, projectSvc: h.projectSvc, reqSvc: h.reqSvc, settingSvc: h.settingSvc}
	}
	baseRepo := in.worktreeRoot + "/" + in.reqRow.ProjectID + "/base"
	wtPath := in.worktreeRoot + "/" + in.reqRow.ProjectID + "/" + in.reqRow.ID
	branch := in.req.BranchName
	if branch == "" {
		branch = requirementBranchName(in.reqRow.Kind, in.reqRow.ID)
	}
	// baseBranch fallback chain: UI-provided BaseBranch > project.DefaultBranch
	// > literal "main". Mirrors the local execStartCoding chain so the remote
	// worktree is rooted at the same base the local wizard uses. The project
	// lookup here also resolves LocalPath for the bundle transport (the local
	// repo whose object store receives the down-bundle commits).
	baseBranch := in.req.BaseBranch
	localRepoPath := ""
	if proj, perr := h.projectSvc.Get(in.reqRow.ProjectID); perr == nil && proj != nil {
		if baseBranch == "" && proj.DefaultBranch != "" {
			baseBranch = proj.DefaultBranch
		}
		localRepoPath = proj.LocalPath
	}
	if baseBranch == "" {
		baseBranch = "main"
	}
	if localSync {
		// localWt: this run's isolated worktree. StartCoding passes in.workDir;
		// adjust/continue/sub-task leave it empty → fall back to the persisted
		// worktree_path. localRepo is always the project's main checkout.
		localWt := in.workDir
		if localWt == "" {
			localWt = in.reqRow.WorktreePath
		}
		// Drift guard: if localWt falls back to a persisted worktree_path that
		// doesn't match WorktreePath(localRepoPath, reqID), drop it so the
		// bundleTransport operates against the shared project checkout rather
		// than another requirement's directory (req_c46e8d66491ae3a2 →
		// req_cd5079181af7335a contamination).
		if localWt != "" && localWt != in.workDir {
			if matches, expected := WorktreePathMatches(in.reqRow.ID, localWt, localRepoPath); !matches {
				log.Printf("[run-remote-coding] %s: drifted worktree_path %q (expected %q) — falling back to localRepo for bundle transport",
					in.reqRow.ID, localWt, expected)
				localWt = localRepoPath
			}
		}
		tr = bundleTransport{localRepo: localRepoPath, localWt: localWt}
	}

	if perr := tr.PrepareRemote(ctx, client, in, baseRepo, wtPath, branch, baseBranch); perr != nil {
		return claudeStreamOutcome{errMsg: perr.Error()}
	}

	// SFTP @slug-mentioned skills into the remote worktree so the remote
	// claude run auto-discovers them (local worktree's .claude/skills/ does
	// not travel via git). Mirrors MaterializeSkillFiles for the local path.
	h.materializeRemoteSkills(client, in.job, wtPath, in.reqRow.Title, in.reqRow.Description)

	// Step 2.5: configure git identity + (optionally) GPG signing in the
	// remote worktree. This must run BEFORE Step 3 (session sync) and
	// before any `git commit` — Claude's Bash-tool commits inside Step 5
	// inherit the worktree-level config and will go through the same
	// `gpg.program` wrapper as Nova's Step 7 commit. Signing is driven by
	// repo config (commit.gpgsign=true + user.signingkey + gpg.program)
	// rather than per-invocation `-S`, because `-S` would only catch
	// commits we explicitly make — it would not catch Claude's own
	// commits, which is exactly the failure mode this requirement
	// addresses.
	//
	// Failure policy: GPG enabled + key material present + provision
	// fails → abort the whole run (return errMsg). Returning an unsigned
	// commit under "Require signed commits" branch protection would be
	// strictly worse than failing. GPG disabled → write identity only;
	// failure there is a warning (we already have the existing
	// GitHub-side fallback for an unsigned push).
	gitName, gitEmail := lookupGitIdentity(h.projectSvc, h.platformSvc, in.reqRow)
	gnupgHome := in.worktreeRoot + "/" + in.reqRow.ProjectID + "/" + in.reqRow.ID + ".gnupg"
	// Local-sync mode skips the remote commit.gpgsign provision: the remote
	// commits are a transport detail landed back into the LOCAL object store,
	// and the user-visible integration commit is signed locally by
	// LocalMerge's resolveLocalGPGSigning. The committer identity below still
	// runs unconditionally so the remote commits carry a real author.
	if !localSync {
		if project, pErr := h.projectSvc.Get(in.reqRow.ProjectID); pErr == nil && project != nil && project.PlatformTokenID != "" {
			enabled, _, armored, passphrase, gpgErr := h.platformSvc.GPGSigningMaterial(project.PlatformTokenID)
			switch {
			case gpgErr != nil:
				in.job.Append(store.LogLine{Type: "message", Content: "⚠️ 读取 GPG 配置失败：" + gpgErr.Error() + "，按未启用处理"})
			case enabled && armored != "":
				in.job.Append(store.LogLine{Type: "phase", Content: "🔐 在 Agent 服务器上配置 GPG 签名..."})
				keyID, cleanup, provErr := provisionRemoteGPG(ctx, client, in.job, gnupgHome, wtPath, baseRepo, armored, passphrase, gitName, gitEmail)
				if provErr != nil {
					// Best-effort cleanup before we bail.
					if cleanup != nil {
						cleanup()
					}
					return claudeStreamOutcome{errMsg: provErr.Error()}
				}
				defer cleanup()
				// ctx.Done() fallback cleanup. The run can outlive the
				// ctx (job goroutine continues after the handler returns)
				// but cleanup itself is bounded: it issues a single SSH
				// exec and returns. If the SSH conn is already torn down
				// by then, cleanup silently fails and logs a warning.
				go func() {
					<-ctx.Done()
					cleanup()
				}()
				in.job.Append(store.LogLine{Type: "message", Content: "✅ GPG 已就绪（keyid=" + keyID + "）"})
				// Back-fill the keyid so the UI shows it on the next list
				// reload. Ignore errors — the key is already usable on the
				// remote host; a stale empty keyid is a UI-only nit.
				_ = h.platformSvc.UpdateGPGKeyID(project.PlatformTokenID, keyID)
			case enabled:
				// Enabled but no key material — the user toggled the
				// checkbox without uploading a private key. Continue
				// without signing and warn loudly so the resulting
				// unsigned push (if any) doesn't come as a surprise.
				in.job.Append(store.LogLine{Type: "message", Content: "⚠️ 已启用 GPG 签名但未保存私钥，本次提交未签名"})
			}
		}
	}
	// GPG-disabled case: still bake the committer identity into the
	// worktree. The remote path used to skip identity injection entirely
	// (only the local path injected GIT_AUTHOR_*); on hosts without a
	// global ~/.gitconfig (e.g. minimal Docker) the resulting commits
	// would have an empty committer and GitHub would reject the push.
	if idErr := provisionRemoteGitIdentity(ctx, client, in.job, wtPath, baseRepo, gitName, gitEmail); idErr != nil {
		in.job.Append(store.LogLine{Type: "message", Content: "⚠️ " + idErr.Error()})
	}

	// Step 3: session sync (up) so the remote claude can --resume the same
	// session. We push the project-level ~/.claude/projects/<slug>/ contents
	// (the small set of jsonl files the CLI uses for session state). A missing
	// local dir is fine — the project has never been coded on before, and the
	// CLI on the remote will mint a brand-new session id.
	//
	// The remote slug is derived deterministically from the remote cwd
	// (wtPath, set up in step 1). Mapping local slug → remote slug lets the
	// remote claude find the jsonl files under the directory matching its
	// own cwd, which is what `--resume <session_id>` consults. Without this
	// mapping the local slug (-Users-f1-...-req_xxx) lands at the remote
	// projects root, while the remote CLI looks for sessions under its own
	// slug (-tmp-nova-agent-<projectID>-<reqID>), producing "No conversation
	// found" / "源会话已失效" on every run.
	//
	// FreshSession skips this whole step — there's nothing to resume, no
	// jsonl to push. Step 4 below also drops --resume / --fork-session.
	remoteProjectsRoot := "~/.claude/projects/"
	remoteSlug := util.EncodeClaudeSlug(wtPath)
	remoteSlugDir := remoteProjectsRoot + remoteSlug
	// Resolve "~" NOW, before any consumer sees this string — same reason as
	// the architect path (prepareRemoteAgentRun): Mkdirp builds a
	// single-quoted `mkdir -p '~/.claude/...'` (the shell does not expand a
	// tilde inside quotes) and pkg/sftp does not understand "~" either, so
	// every op below would address a directory literally named "~" — where the
	// remote CLI never looks. The observable damage is a permanent no-op on
	// Step 6 ("📥 同步会话结果回本地...") plus a bogus "远端未找到 session
	// 文件" pre-flight warning on every run. Resolving once here also makes
	// the path printed in the job log match the path actually used, which is
	// what the pre-flight check below logs.
	if expanded, eerr := client.ExpandHome(remoteSlugDir); eerr == nil {
		remoteSlugDir = expanded
	} else {
		in.job.Append(store.LogLine{Type: "message", Content: "⚠️ 无法解析远端 $HOME（" + eerr.Error() + "），会话同步可能失效"})
	}
	var sessionMissingSide string
	// missingSIDs carries the locally-missing <sid>.jsonl list from the
	// up-sync pass. Lifted to function scope so the post-pre-flight
	// assignment to out.MissingSIDs can read it (out doesn't exist yet
	// at the pre-flight point; it's parsed from the worker's NDJSON
	// stream later).
	var missingSIDs []string
	var sessionSyncErr error
	if in.FreshSession || in.sourceSID == "" {
		// Nothing to --resume → nothing worth pushing. This covers explicit
		// FreshSession runs AND every sourceSID=="" case: "基于方案开发"
		// (dev_mode==design deliberately drops the session chain), skip-design
		// "直接开发" rows, and legacy rows with no recorded session ids. In all
		// of these the remote worker starts a brand-new session keyed by
		// --session-id, so uploading the project's other session jsonl is
		// useless on the remote (the worker only reads the resumed <sid>.jsonl).
		// Mirrors the same guard in prepareRemoteAgentRun (Step 3).
		reason := "本次走「新会话」模式（不续接父会话）"
		if !in.FreshSession {
			reason = "本次无 source session（fresh run）"
		}
		in.job.Append(store.LogLine{Type: "phase", Content: "🆕 跳过会话上行：" + reason})
	} else {
		in.job.Append(store.LogLine{Type: "phase", Content: "📤 同步 Claude 会话历史（SFTP 上行）..."})
		slugDirs, slugErr := h.claudeProjectsSlugDir(in.reqRow)
		switch {
		case slugErr != nil:
			// "local" side: we could not locate the local session dir at
			// all. Surface a precise message — most often this is the
			// known mismatch where the local CLI wrote to ~/.claude/ but
			// the backend looked under ~/.novaworkbench/claude/ (see
			// claudeSessionHome()).
			in.job.Append(store.LogLine{Type: "message", Content: "⚠️ 无法定位本地 claude session 目录（" + slugErr.Error() + "），将无 resume 启动新会话"})
			sessionMissingSide = "local"
		case len(slugDirs) == 0:
			// No candidate slug dir on disk. claudeProjectsSlugDir now
			// returns a slice of candidates (worktree → project root);
			// an empty slice means none of them exist. Keep the legacy
			// "local missing" classification so the user gets a targeted
			// hint instead of an opaque failure downstream.
			in.job.Append(store.LogLine{Type: "message", Content: "⚠️ 本地未找到任何候选 claude session 目录（worktree 与 project root 均无），将无 resume 启动新会话"})
			sessionMissingSide = "local"
		default:
			wantSIDs := requirementSessionIDs(in.reqRow, in.sourceSID)
			// The session we are about to resume may still live on ANOTHER
			// Agent server (the user switched hosts) — pull it back before
			// pushing it to the current one.
			h.ensureSessionAvailableLocally(ctx, in.job, in.reqRow, wantSIDs, in.serverID)
			// Push to the computed dir AND — when the discovery found the
			// session elsewhere — that dir too, so the remote CLI finds the
			// transcript whether it looks in its cwd-slug or scans the tree.
			remoteDirs := h.remoteUploadDirs(ctx, client, wtPath, in.sourceSID, remoteSlugDir)
			// NOTE: assignment (not `:=`) — a `:=` here would shadow the
			// function-scope missingSIDs and leave out.MissingSIDs empty.
			_, missingSIDs, sessionSyncErr = h.syncRequirementSessionsUp(client, in.job, slugDirs, remoteDirs, wantSIDs)
			if sessionSyncErr != nil {
				// "sync-failed" side: SFTP itself errored. The remote
				// CLI will look for a jsonl we never landed.
				in.job.Append(store.LogLine{Type: "message", Content: "⚠️ 会话上行失败（将无 resume 启动新会话）: " + sessionSyncErr.Error()})
				sessionMissingSide = "sync-failed"
			} else {
				// Pre-flight: confirm the jsonl the run is about to
				// --resume actually landed on the remote. Catches the
				// "slug mismatch on the remote" case (everything uploaded
				// fine locally but the agent host's CWD points elsewhere).
				line, side := h.classifyRemoteSessionPreFlight(client, remoteDirs, in.sourceSID, missingSIDs)
				if line != "" {
					in.job.Append(store.LogLine{Type: "message", Content: line})
				}
				sessionMissingSide = side
			}
		}
	}

	// Step 4: build the worker POST body. The mapping (NovaWorkbench
	// StreamOpts → worker RunRequest) lives here so the wire format and the
	// CLI invocation shape stay in one place; the worker mirrors the field
	// names in its buildRunRequest helper and translates them to the
	// matching `claude` CLI flags.
	//
	// Auth precedence on the remote path: the platform's active
	// claude_configs row is the ONLY source of ANTHROPIC_AUTH_TOKEN /
	// ANTHROPIC_BASE_URL / model pinning. We pass it via `env` (built by
	// BuildRemoteEnvPairsWithConfig below) AND we set IgnoreLocalSettings=true
	// so the worker invokes claude with --setting-sources "" (load no settings
	// files at all — user / project / local). The agent host's
	// ~/.claude/settings.json — which the install script seeds with a
	// placeholder token — must not be able to shadow the platform config,
	// and any project / local settings left in the worktree by accident
	// shouldn't either. The worker folds the `env` map into its inline
	// --settings JSON (buildSettingsArg), so the remote launch carries the
	// pins exactly the way the local path does.
	ignoreLocal := true
	// The -p prompt built upstream (StartCoding / AdjustCoding /
	// ContinueCoding / tryAutoOrchestrate) bakes the LOCAL worktree path
	// into the persona header via agentDirectPrompt / developerDecomposePrompt:
	//
	//   "现在切换到「Agent 开发者」角色，正在执行需求（需求：<title>，工作目录：<workDir>）"
	//
	// On the local path that's correct — the agent is sitting in <workDir>.
	// On the remote path <workDir> is a /Users/f1/.novaworkbench/...
	// worktree that doesn't exist on the agent host (the remote cwd is
	// /tmp/nova-agent/<projectID>/<reqID>). Handing the original prompt
	// through verbatim confuses the agent's "先读取项目中的相关文件" step —
	// it tries to read a path that's not on its filesystem and either
	// errors or falls back to its own cwd, which defeats the "based on
	// workdir" intent the header expresses.
	//
	// Rewrite the persona header's workDir to the remote cwd before
	// posting to the worker. The substitution locates the "工作目录："
	// label in the persona header (a fixed string the prompt builders
	// always emit right before the path) and replaces from there through
	// the next "）" full-width closing paren. This way the requirement
	// title and any other tokens between the opening "（" and the label
	// are preserved verbatim — only the workDir segment is swapped.
	// Embedded file content from collectProjectContext is left untouched.
	// No-op when in.workDir is empty or doesn't appear in the prompt.
	remotePrompt := rewritePersonaWorkDir(in.prompt, in.workDir, wtPath)
	// FreshSession: skip --resume / --fork-session entirely. The worker
	// still gets --session-id <newSID> (so the resulting JSONL is keyed
	// correctly for downstream resume), but no parent JSONL is consulted
	// at startup. Combined with Step 3 skipping SFTP, this is the "新会话
	// （含需求上下文）" recovery path for the source-session-missing bug.
	resume := in.sourceSID != ""
	fork := in.fork
	if in.FreshSession {
		resume = false
		fork = false
	}
	opts := llm.StreamOpts{
		Prompt:         remotePrompt,
		WorkDir:        wtPath,
		SystemPrompt:   "",
		Model:          cliModelArg(in.model),
		Effort:         in.Effort,
		ClaudeConfigID: in.claudeConfigID,
		SessionID:      in.sessionArg,
		Resume:         resume,
		Fork:           fork,
		ForkSessionID:  in.forkSessionID,
		// Forwarded from the caller: "plan" for the read-only plan phase of a
		// plan-mode sub-task, "" for an ordinary implementation run. Hardcoding
		// "" here would make 「方案先行」 silently become an implementation run
		// on an Agent Server — the most dangerous silent failure in this
		// feature.
		PermissionMode:         in.PermissionMode,
		AddDirs:                in.AddDirs,
		OverrideSettingSources: &ignoreLocal, // legacy flag, kept true
	}
	// The managed project CLAUDE.md reaches the remote model through the
	// CLI's own project-memory channel, exactly as on the local path: the
	// copy is written next to the remote worktree and granted with
	// --add-dir, and the worktree's own instruction files are excluded so
	// the managed copy is the only project document.
	//
	// The exclusion paths are the REMOTE ones — the worktree lives on the
	// agent host, so the local paths would not match anything.
	if remoteClaudeDocDir := h.materializeRemoteClaudeDoc(client, in.job, in.worktreeRoot, in.reqRow); remoteClaudeDocDir != "" {
		opts.ClaudeMdDir = remoteClaudeDocDir
		opts.ExcludeRepoClaudeMd = true
		opts.ClaudeMdExcludes = llm.ClaudeMdFamilyPaths(wtPath)
	}
	// Use BuildRemoteEnvPairs (NOT a plain env inheritance): the remote worker
	// spawns claude inside the agent host's own environment, so we must only
	// send the platform-pinned keys (auth token / base URL / model pins).
	// Inheriting os.Environ() of the NovaWorkbench host would leak macOS
	// HOME=/Users/... + TMPDIR=/var/folders/... into the Linux agent, making
	// `claude --print ping` hang and fail the preflight (preflight_timeout).
	// The pairs come from the SAME settingsEnvOverrides map the local path
	// serializes into its --settings JSON, so the two surfaces cannot drift.
	//
	// platformRunEnv injects the project-level git platform token
	// (NOVA_PLATFORM_TOKEN / GH_TOKEN / GITLAB_TOKEN / GITEA_TOKEN) into
	// the remote worker so a remote coding session can `gh pr create` etc.
	// against the same platform the local path sees. The remote worker
	// folds the env pairs into its own --settings JSON, matching the
	// SHELL env-vars the Bash tool inherits — so a model running on the
	// remote host actually sees the same auth vars the local path injects.
	var envPairs []string
	if platEnv := platformRunEnv(h.projectSvc, h.platformSvc, in.reqRow, wtPath, in.workDir); len(platEnv) > 0 {
		envPairs = append(envPairs, h.llm.BuildRemoteEnvPairsWithConfig(opts.Model, in.claudeConfigID, platEnv...)...)
	} else {
		envPairs = h.llm.BuildRemoteEnvPairsWithConfig(opts.Model, in.claudeConfigID)
	}
	// Register the raw token for log redaction on the job (mirrors the
	// local-path SetSecrets wiring in sub_task_runner.Run / execStartCoding).
	if secretVals := secretsForAdjustRedaction(h.projectSvc, h.platformSvc, in.reqRow); secretVals != nil && in.job != nil {
		in.job.SetSecrets(secretVals)
	}
	runBody := workerRunRequest(opts, envPairs, srv)
	// No local argv on this path — stamp the resolved opts so the board tile
	// shows the model + effort tier this remote run actually uses.
	stampRunFromOpts(in.job, opts)

	// Step 5: POST to nova-agent-worker via SSH direct-tcpip channel. The
	// HTTPTransport opens one channel per request through the existing SSH
	// connection — no new TCP port on the network, and the worker is bound
	// to 127.0.0.1 on the remote host, so even on the remote side it's not
	// exposed. The response is a streaming NDJSON body (one JSON event per
	// line, same shape as the old `claude --output-format stream-json`
	// output) that the existing parseStreamJSONFromReader consumes directly.
	bareHint := ""
	if in.Bare {
		bareHint = "（裸 claude 模式）"
	}
	in.job.Append(store.LogLine{Type: "phase", Content: "🤖 Agent 服务器开始执行（nova-agent-worker）..." + bareHint})

	workerAddr := "127.0.0.1:7000"
	httpClient := &http.Client{Transport: client.HTTPTransport(workerAddr)}

	if err := ensureRemoteWorkerReady(ctx, client, srv, in.job); err != nil {
		return claudeStreamOutcome{errMsg: err.Error()}
	}

	// POST /v1/run with the JSON body. No overall http.Client timeout —
	// the per-request ctx carries the 35-minute coding deadline.
	bodyBytes, mErr := json.Marshal(runBody)
	if mErr != nil {
		return claudeStreamOutcome{errMsg: "序列化 worker 请求失败: " + mErr.Error()}
	}
	req, reqErr := http.NewRequestWithContext(ctx, http.MethodPost, "http://"+workerAddr+"/v1/run", bytes.NewReader(bodyBytes))
	if reqErr != nil {
		return claudeStreamOutcome{errMsg: "构造 worker 请求失败: " + reqErr.Error()}
	}
	req.Header.Set("Content-Type", "application/json")
	// parseStreamJSONFromReader returns as soon as it sees the `result` event
	// (see wizard_stream.go), so this response body is routinely left unread.
	// HTTPTransport uses DisableKeepAlives:false, which means Body.Close()
	// then DRAINS the remainder — and the worker only calls res.end() once the
	// child process exits. If a plan-mode claude lingers after emitting
	// `result`, that drain blocks indefinitely, wedging the run right after
	// the "📥 同步会话结果回本地..." phase line with no error and no
	// completion. Connection: close makes net/http take the early-close path
	// (tear the channel down) instead of draining. Cost is one extra SSH
	// channel setup per run — negligible against a 5–15 minute plan pass.
	req.Close = true
	resp, doErr := httpClient.Do(req)
	if doErr != nil {
		return claudeStreamOutcome{errMsg: "POST /v1/run 失败: " + doErr.Error()}
	}
	defer resp.Body.Close()

	// Non-200 before the stream starts = worker rejected the request
	// outright (bad JSON, missing fields, SDK query() threw on startup).
	// Read the full body and surface it verbatim — usually a JSON message
	// with the actual reason.
	if resp.StatusCode != http.StatusOK {
		errBody, _ := io.ReadAll(resp.Body)
		return claudeStreamOutcome{errMsg: fmt.Sprintf("worker 返回 HTTP %d: %s", resp.StatusCode, truncateStr(string(errBody), 600))}
	}

	out := parseStreamJSONFromReader(ctx, resp.Body, jobSink{in.job}, "start-coding", in.usage, hb)
	// Stamp the pre-flight session-missing classification onto the
	// outcome so finishSubTask / ExecuteOrchestratedChild can pick the
	// right artifact text. Only meaningful when staleSession is true
	// (i.e. the remote CLI actually returned a "No conversation found"
	// error). On the happy path it stays empty and is ignored.
	out.SessionFileMissingSide = sessionMissingSide
	out.MissingSIDs = missingSIDs

	// Step 6: session sync (down) — copy any new session jsonl the remote
	// run created back to local so adjust/continue on the next round find
	// it. Same forward-only semantics as Step 3, and routed via the same
	// remote-slug → local-slug mapping so the jsonl lands in the directory
	// whose slug matches the local cwd.
	in.job.Append(store.LogLine{Type: "phase", Content: "📥 同步会话结果回本地..."})
	// Routed through the timeout-hardened helper (same one the architect chain
	// has used since cec11ce). The bare client.SyncDirDownMapped below took
	// neither a context nor a deadline, so an unusable SSH connection or an
	// exhausted channel budget blocked forever and the coding job never
	// reached its terminal state — the remote claude had already finished,
	// while Nova stayed pinned to this phase line.
	// runFailed flips the helper into "upstream already failed" mode so it
	// suppresses the misleading "✅ 会话结果已同步回本地" line on a stale or
	// errored coding run (see wizard_remote.go:964).
	// The sessions worth pulling back: the one the CLI just reported (the
	// transcript this run wrote), the pre-minted id we handed to --session-id,
	// and the source session it resumed from.
	downSIDs := dedupeSessionIDs(append([]string{out.sessionID, in.sessionArg, in.sourceSID},
		requirementSessionIDs(in.reqRow, in.sourceSID)...))
	h.syncSessionDown(ctx, out.staleSession || out.errMsg != "", client, in.job, in.reqRow, remoteSlugDir, wtPath, downSIDs)

	// Step 7: collect the result. Skip when the run errored out (no real
	// result) so we don't propagate half-broken state. The user can always
	// retry adjust-coding on the remote worktree via ContinueCoding. The
	// transport decides WHERE the committed result goes — origin (push) for
	// originTransport, the local isolated worktree (bundle down-sync) for
	// bundleTransport.
	if out.errMsg == "" && out.finalResult != "" {
		title := "nova-agent: " + in.req.RequirementTitle
		if title == "nova-agent: " {
			title = "nova-agent: " + in.reqRow.Title
		}
		tr.CollectResult(ctx, client, in, baseRepo, wtPath, branch, baseBranch, title)
	}

	return out
}

// prepareRemoteAgentRun owns the Agent-server side of a Claude CLI task
// up to and including the worker invocation + NDJSON stream parse. It is
// the SHARED trunk between dev coding and architect design — both stages
// need the same SSH dial, git worktree / base-repo / branch strategy,
// local-session jsonl SFTP upload, worker POST body, env pinning,
// health probe, POST /v1/run, and post-run session jsonl download.
//
// Callers (runRemoteCoding, runRemoteArchitectDesign) feed it a
// remoteRunInput and receive (claudeStreamOutcome, cleanup, error). The
// cleanup function closes the SSH connection established by this helper;
// callers MUST defer it (a bare `defer client.Close()` inside the helper
// would tear the connection down before the helper returns the outcome).
//
// This helper does NOT perform post-run persistence (commit + push for
// coding, design_docs write for architect) — those are stage-specific and
// live in the caller.
func (h *WizardHandler) prepareRemoteAgentRun(in *remoteRunInput) (claudeStreamOutcome, func(), error) {
	if h.agentSvrSvc == nil {
		return claudeStreamOutcome{errMsg: "Agent 服务器服务未初始化"}, func() {}, nil
	}

	// Rolling ctx: idle window (default 30m, NOVA_AGENT_IDLE_TIMEOUT) resets
	// every time the remote stream emits an NDJSON line; absolute cap
	// (default 8h, NOVA_AGENT_MAX_TOTAL_TIMEOUT) prevents zombie workers
	// from holding memory forever.
	ctx, cancel, hb := newRollingCtx("remote-run", agentIdleTimeout())
	defer cancel()
	absCtx, absCancel := context.WithTimeout(ctx, agentMaxTotalTimeout())
	defer absCancel()
	ctx = absCtx

	// Stash hb on the input so the caller (runRemoteCoding / runRemoteArchitectDesign)
	// can pass it to parseStreamJSONFromReader as the rolling-ctx heartbeat
	// channel. nil when ctx is the legacy fixed-deadline one.
	in.heartbeats = hb

	// Step 1: load the (decrypted) credential before anything else — a missing
	// master key surfaces here as a clear error instead of a generic SSH failure.
	srv, plain, err := h.agentSvrSvc.GetWithCredential(in.serverID)
	if err != nil {
		return claudeStreamOutcome{errMsg: "无法读取 Agent 服务器凭据: " + err.Error()}, func() {}, nil
	}
	// Resolve this server's work root once; every path below derives from it.
	in.worktreeRoot = agentWorktreeRootFor(srv)
	in.job.Append(store.LogLine{Type: "phase", Content: "🔌 连接到 Agent 服务器 " + srv.Name + " (" + srv.Host + ")"})

	client, err := gossh.Dial(ctx, srv.Host, srv.Port, srv.Username, srv.AuthType, plain)
	if err != nil {
		return claudeStreamOutcome{errMsg: "SSH 连接失败: " + err.Error()}, func() {}, nil
	}
	// Cleanup closes the SSH connection; the helper defers nothing here so
	// the connection survives long enough for the caller to read the
	// outcome and run its own post-run logic (commit/push for dev, plan
	// capture for architect).
	cleanup := func() { client.Close() }

	// Same work-root guard as runRemoteCoding: the clone / worktree below
	// needs a writable root. Checked here so a permission problem is reported
	// before any git state is mutated.
	if werr := ensureRemoteWorkRoot(ctx, client, in.worktreeRoot, in.job, false); werr != nil {
		return claudeStreamOutcome{errMsg: werr.Error()}, cleanup, nil
	}

	// Step 2: code sync via git. baseRepo hosts a single origin clone for the
	// project; wtPath is the per-requirement worktree that mirrors the local
	// branch isolation model. Without a remote_url on the project the entire
	// remote path is dead — fail early with a clear message instead of an
	// opaque "git clone exit 128".
	if in.reqRow == nil {
		return claudeStreamOutcome{errMsg: "远程执行需要已保存的需求记录（缺 Requirement）"}, cleanup, nil
	}
	originURL, err := h.projectSvc.OriginURL(in.reqRow.ProjectID)
	if err != nil || originURL == "" {
		return claudeStreamOutcome{errMsg: "项目未配置 git 远程仓库，无法在 Agent 服务器执行。请先在项目设置中配置 origin。" + errString(err)}, cleanup, nil
	}
	baseRepo := in.worktreeRoot + "/" + in.reqRow.ProjectID + "/base"
	wtPath := in.worktreeRoot + "/" + in.reqRow.ProjectID + "/" + in.reqRow.ID
	// branch defaults to the requirement's canonical branch name when the
	// caller did not pin one. Architect passes "" → falls back to the default
	// (the branch label is unused for the plan-mode run; git worktree still
	// needs a name to attach to).
	branch := in.branch
	if branch == "" {
		branch = requirementBranchName(in.reqRow.Kind, in.reqRow.ID)
	}
	// baseBranch fallback chain: caller-provided baseBranch > project.DefaultBranch
	// > literal "main". Mirrors the local execStartCoding chain so the remote
	// worktree is rooted at the same base the local wizard uses.
	baseBranch := in.baseBranch
	if baseBranch == "" {
		if proj, perr := h.projectSvc.Get(in.reqRow.ProjectID); perr == nil && proj != nil && proj.DefaultBranch != "" {
			baseBranch = proj.DefaultBranch
		}
		if baseBranch == "" {
			baseBranch = "main"
		}
	}

	in.job.Append(store.LogLine{Type: "phase", Content: "📥 准备 Agent 服务器代码（git worktree 隔离）..."})
	if !client.Exists(baseRepo) {
		in.job.Append(store.LogLine{Type: "message", Content: "📦 首次 clone " + redactOriginForLog(originURL)})
		if exit, _ := client.Exec(ctx, "git clone "+shellQuoteSingle(originURL)+" "+shellQuoteSingle(baseRepo), "", nil, &jobWriter{job: in.job}, nil); exit != 0 {
			return claudeStreamOutcome{errMsg: "git clone 失败（exit=" + fmtInt(exit) + "），请检查 origin 凭据"}, cleanup, nil
		}
	}
	// The clone above only runs once per project; baseRepo is a long-lived
	// scratch dir, so on every later run its origin still carries whatever
	// credential was current when it was first created. Re-point it at the
	// project's CURRENT platform token before the fetch/push below — otherwise
	// a rotated (or wrong-platform) PAT never reaches the agent host.
	// Non-fatal: a failure here leaves the old origin in place, which is no
	// worse than the previous behaviour.
	if oErr := ensureRemoteOrigin(ctx, client, in.job, baseRepo, originURL, remoteOriginAuthed(h.projectSvc, in.reqRow.ProjectID)); oErr != nil {
		in.job.Append(store.LogLine{Type: "message", Content: "⚠️ " + oErr.Error()})
	}
	// Hard-sync the remote scratch repo to origin/<baseBranch>: auto-correct
	// HEAD (scratch dir → reset, not reject), fetch under timeout, fast-
	// forward, then emit NOVA_BASE_SHA= on its own line for the caller to
	// stamp onto the requirement. Replaces the previous two best-effort
	// fetches so the design + coding share one validated baseline (matches
	// the local path's resolveWorkDirSynced behaviour).
	timeout, _ := h.settingSvc.GitSyncTimeout()
	var syncStdout bytes.Buffer
	var syncStderr bytes.Buffer
	syncOut := io.MultiWriter(&syncStdout, &jobWriter{job: in.job})
	if exit, _ := client.Exec(ctx, buildRemoteSyncScript(baseRepo, baseBranch, timeout, in.SyncMode), "", nil, syncOut, &syncStderr); exit != 0 {
		return claudeStreamOutcome{errMsg: "Agent 服务器仓库同步失败（exit=" + fmtInt(exit) + "）：" + strings.TrimSpace(syncStderr.String())}, cleanup, nil
	}
	if sha := parseBaseSHAFromRemoteSyncOutput(syncStdout.String()); sha != "" {
		if uerr := h.reqSvc.UpdateDesignBaseSHA(in.reqRow.ID, sha); uerr != nil {
			in.job.Append(store.LogLine{Type: "message", Content: "⚠️ 写入 design_base_sha 失败（" + uerr.Error() + "），继续运行"})
		} else {
			in.job.Append(store.LogLine{Type: "message", Content: "📌 已锁定远端基线: " + sha[:7]})
		}
	} else {
		in.job.Append(store.LogLine{Type: "message", Content: "ℹ️ 未能从同步脚本解析 NOVA_BASE_SHA，跳过 design_base_sha 落库"})
	}
	client.Exec(ctx, "cd "+shellQuoteSingle(baseRepo)+" && git worktree prune", "", nil, &jobWriter{job: in.job}, nil)

	if !client.Exists(wtPath) {
		if werr := addRemoteWorktree(ctx, client, in.job, in.worktreeRoot, baseRepo, wtPath, branch, "origin/"+baseBranch, worktreeAddCmds(baseRepo, wtPath, branch, baseBranch)); werr != nil {
			return claudeStreamOutcome{errMsg: werr.Error()}, cleanup, nil
		}
	} else {
		// adjust / continue reuse path: pull the latest remote commits onto
		// the existing branch (--ff-only, best-effort).
		client.Exec(ctx,
			"cd "+shellQuoteSingle(wtPath)+" && (git checkout "+shellQuoteSingle(branch)+" 2>/dev/null || true) && (git pull --ff-only origin "+shellQuoteSingle(branch)+" 2>&1 || echo \"[nova-agent] pull 跳过（无跟踪或已分叉）\") && (git merge --ff-only origin/"+shellQuoteSingle(baseBranch)+" 2>&1 || echo \"[nova-agent] 主分支快进更新跳过\")",
			"", nil, &jobWriter{job: in.job}, nil)
	}
	logRemoteLatestCommit(ctx, client, in.job, wtPath)

	// SFTP @slug-mentioned skills into the remote worktree so the remote
	// plan-mode / architect run auto-discovers them. Mirrors the local
	// MaterializeSkillFiles call in the architect exec body.
	h.materializeRemoteSkills(client, in.job, wtPath, in.reqRow.Title, in.reqRow.Description)

	// Step 2.5: configure git identity + (optionally) GPG signing in the
	// remote worktree. Failure policy mirrors runRemoteCoding: GPG enabled +
	// provision fails → abort the run.
	gitName, gitEmail := lookupGitIdentity(h.projectSvc, h.platformSvc, in.reqRow)
	gnupgHome := in.worktreeRoot + "/" + in.reqRow.ProjectID + "/" + in.reqRow.ID + ".gnupg"
	if project, pErr := h.projectSvc.Get(in.reqRow.ProjectID); pErr == nil && project != nil && project.PlatformTokenID != "" {
		enabled, _, armored, passphrase, gpgErr := h.platformSvc.GPGSigningMaterial(project.PlatformTokenID)
		switch {
		case gpgErr != nil:
			in.job.Append(store.LogLine{Type: "message", Content: "⚠️ 读取 GPG 配置失败：" + gpgErr.Error() + "，按未启用处理"})
		case enabled && armored != "":
			in.job.Append(store.LogLine{Type: "phase", Content: "🔐 在 Agent 服务器上配置 GPG 签名..."})
			keyID, gpgCleanup, provErr := provisionRemoteGPG(ctx, client, in.job, gnupgHome, wtPath, baseRepo, armored, passphrase, gitName, gitEmail)
			if provErr != nil {
				if gpgCleanup != nil {
					gpgCleanup()
				}
				return claudeStreamOutcome{errMsg: provErr.Error()}, cleanup, nil
			}
			defer gpgCleanup()
			go func() {
				<-ctx.Done()
				gpgCleanup()
			}()
			in.job.Append(store.LogLine{Type: "message", Content: "✅ GPG 已就绪（keyid=" + keyID + "）"})
			_ = h.platformSvc.UpdateGPGKeyID(project.PlatformTokenID, keyID)
		case enabled:
			in.job.Append(store.LogLine{Type: "message", Content: "⚠️ 已启用 GPG 签名但未保存私钥，本次提交未签名"})
		}
	}
	if idErr := provisionRemoteGitIdentity(ctx, client, in.job, wtPath, baseRepo, gitName, gitEmail); idErr != nil {
		in.job.Append(store.LogLine{Type: "message", Content: "⚠️ " + idErr.Error()})
	}

	// Step 3: session sync (up) so the remote claude can --resume the same
	// session. The remote slug is derived deterministically from wtPath.
	remoteProjectsRoot := "~/.claude/projects/"
	remoteSlug := util.EncodeClaudeSlug(wtPath)
	// Resolve "~" NOW, before any consumer sees this string.
	//
	// The remote claude CLI runs with cwd == wtPath and therefore stores its
	// session jsonl under $HOME/.claude/projects/<slug>/. A literal
	// "~/.claude/projects/<slug>" is NOT interchangeable: Mkdirp builds a
	// single-quoted `mkdir -p '~/.claude/...'` (the shell does not expand a
	// tilde inside quotes) and pkg/sftp does not understand "~" either, so
	// every op below would address a directory literally named "~" — where the
	// remote CLI never looks. The observable damage is a permanent no-op on
	// Step 6 ("📥 同步会话结果回本地...") plus a bogus "远端未找到 session
	// 文件" pre-flight warning on every run. Resolving once here also makes the
	// path printed in the job log match the path actually used, which is what
	// the pre-flight check below logs.
	remoteSlugDir := remoteProjectsRoot + remoteSlug
	if expanded, eerr := client.ExpandHome(remoteSlugDir); eerr == nil {
		remoteSlugDir = expanded
	} else {
		in.job.Append(store.LogLine{Type: "message", Content: "⚠️ 无法解析远端 $HOME（" + eerr.Error() + "），会话同步可能失效"})
	}
	var sessionMissingSide string
	// missingSIDs carries the locally-missing <sid>.jsonl list from
	// the up-sync pass. Lifted to function scope so the
	// post-pre-flight assignment to out.MissingSIDs can read it (out
	// doesn't exist yet at the pre-flight point; it's parsed from the
	// worker's NDJSON stream later).
	var missingSIDs []string
	var sessionSyncErr error
	if in.sourceSID == "" {
		// No source session to resume → no jsonl to push. The architect
		// fresh-session path (skip-analysis) lands here too. Log a
		// targeted hint so the user can see WHY we skipped the sync.
		in.job.Append(store.LogLine{Type: "message", Content: "🆕 跳过会话上行：本次无 source session（fresh run）"})
	} else {
		in.job.Append(store.LogLine{Type: "phase", Content: "📤 同步 Claude 会话历史（SFTP 上行）..."})
		slugDirs, slugErr := h.claudeProjectsSlugDir(in.reqRow)
		switch {
		case slugErr != nil:
			in.job.Append(store.LogLine{Type: "message", Content: "⚠️ 无法定位本地 claude session 目录（" + slugErr.Error() + "），将无 resume 启动新会话"})
			sessionMissingSide = "local"
		case len(slugDirs) == 0:
			// No candidate slug dir on disk. claudeProjectsSlugDir now
			// returns a slice of candidates (worktree → project root);
			// an empty slice means none of them exist. Keep the legacy
			// "local missing" classification so the user gets a targeted
			// hint instead of an opaque failure downstream.
			in.job.Append(store.LogLine{Type: "message", Content: "⚠️ 本地未找到任何候选 claude session 目录（worktree 与 project root 均无），将无 resume 启动新会话"})
			sessionMissingSide = "local"
		default:
			wantSIDs := requirementSessionIDs(in.reqRow, in.sourceSID)
			// The session we are about to resume may still live on ANOTHER
			// Agent server (the user switched hosts) — pull it back before
			// pushing it to the current one.
			h.ensureSessionAvailableLocally(ctx, in.job, in.reqRow, wantSIDs, in.serverID)
			// Push to the computed dir AND — when the discovery found the
			// session elsewhere — that dir too, so the remote CLI finds the
			// transcript whether it looks in its cwd-slug or scans the tree.
			remoteDirs := h.remoteUploadDirs(ctx, client, wtPath, in.sourceSID, remoteSlugDir)
			// NOTE: assignment (not `:=`) — a `:=` here would shadow the
			// function-scope missingSIDs and leave out.MissingSIDs empty.
			_, missingSIDs, sessionSyncErr = h.syncRequirementSessionsUp(client, in.job, slugDirs, remoteDirs, wantSIDs)
			if sessionSyncErr != nil {
				in.job.Append(store.LogLine{Type: "message", Content: "⚠️ 会话上行失败（将无 resume 启动新会话）: " + sessionSyncErr.Error()})
				sessionMissingSide = "sync-failed"
			} else {
				// Pre-flight: confirm the jsonl actually landed under the
				// remote slug dir.
				line, side := h.classifyRemoteSessionPreFlight(client, remoteDirs, in.sourceSID, missingSIDs)
				if line != "" {
					in.job.Append(store.LogLine{Type: "message", Content: line})
				}
				sessionMissingSide = side
			}
		}
	}

	// Step 4: build the worker POST body.
	ignoreLocal := true
	// Rewrite the persona header's workDir to the remote cwd before posting.
	remotePrompt := rewritePersonaWorkDir(in.prompt, in.workDir, wtPath)
	opts := llm.StreamOpts{
		Prompt:                 remotePrompt,
		WorkDir:                wtPath,
		SystemPrompt:           in.SystemPrompt,
		Model:                  cliModelArg(in.model),
		Effort:                 in.Effort,
		ClaudeConfigID:         in.claudeConfigID,
		SessionID:              in.sessionArg,
		Resume:                 in.sourceSID != "",
		Fork:                   in.fork,
		ForkSessionID:          in.forkSessionID,
		PermissionMode:         in.PermissionMode,
		DisallowedTools:        in.DisallowedTools,
		AddDirs:                in.AddDirs,
		OverrideSettingSources: &ignoreLocal,
	}
	// Same native-channel wiring as the coding path above: the managed
	// project CLAUDE.md is written next to the remote worktree and granted
	// with --add-dir, and the worktree's own instruction files are
	// excluded so the managed copy is the only project document.
	if remoteClaudeDocDir := h.materializeRemoteClaudeDoc(client, in.job, in.worktreeRoot, in.reqRow); remoteClaudeDocDir != "" {
		opts.ClaudeMdDir = remoteClaudeDocDir
		opts.ExcludeRepoClaudeMd = true
		opts.ClaudeMdExcludes = llm.ClaudeMdFamilyPaths(wtPath)
	}
	// Per-project git platform env — same wiring as the runRemoteCoding step-4
	// path above, so both stages of the Agent-server dispatch expose the
	// project's NOVA_PLATFORM_TOKEN + native aliases to the remote Bash
	// tool. SSH / unbound projects gracefully return only NOVA_COMMIT_*.
	localRepoPath := ""
	if proj, perr := h.projectSvc.Get(in.reqRow.ProjectID); perr == nil && proj != nil {
		localRepoPath = proj.LocalPath
	}
	var envPairs []string
	if platEnv := platformRunEnv(h.projectSvc, h.platformSvc, in.reqRow, wtPath, localRepoPath); len(platEnv) > 0 {
		envPairs = append(envPairs, h.llm.BuildRemoteEnvPairsWithConfig(opts.Model, in.claudeConfigID, platEnv...)...)
	} else {
		envPairs = h.llm.BuildRemoteEnvPairsWithConfig(opts.Model, in.claudeConfigID)
	}
	runBody := workerRunRequest(opts, envPairs, srv)
	// No local argv on this path — stamp the resolved opts (see job_run_stamp.go).
	stampRunFromOpts(in.job, opts)

	// Step 5: POST to nova-agent-worker via SSH direct-tcpip channel.
	in.job.Append(store.LogLine{Type: "phase", Content: "🤖 Agent 服务器开始执行（nova-agent-worker）..."})

	workerAddr := "127.0.0.1:7000"
	httpClient := &http.Client{Transport: client.HTTPTransport(workerAddr)}

	if err := ensureRemoteWorkerReady(ctx, client, srv, in.job); err != nil {
		return claudeStreamOutcome{errMsg: err.Error()}, cleanup, nil
	}

	bodyBytes, mErr := json.Marshal(runBody)
	if mErr != nil {
		return claudeStreamOutcome{errMsg: "序列化 worker 请求失败: " + mErr.Error()}, cleanup, nil
	}
	req, reqErr := http.NewRequestWithContext(ctx, http.MethodPost, "http://"+workerAddr+"/v1/run", bytes.NewReader(bodyBytes))
	if reqErr != nil {
		return claudeStreamOutcome{errMsg: "构造 worker 请求失败: " + reqErr.Error()}, cleanup, nil
	}
	req.Header.Set("Content-Type", "application/json")
	// parseStreamJSONFromReader returns as soon as it sees the `result` event
	// (see wizard_stream.go), so this response body is routinely left unread.
	// HTTPTransport uses DisableKeepAlives:false, which means Body.Close()
	// then DRAINS the remainder — and the worker only calls res.end() once the
	// child process exits. If a plan-mode claude lingers after emitting
	// `result`, that drain blocks indefinitely, wedging the run right after
	// the "📥 同步会话结果回本地..." phase line with no error and no
	// completion. Connection: close makes net/http take the early-close path
	// (tear the channel down) instead of draining. Cost is one extra SSH
	// channel setup per run — negligible against a 5–15 minute plan pass.
	req.Close = true
	resp, doErr := httpClient.Do(req)
	if doErr != nil {
		return claudeStreamOutcome{errMsg: "POST /v1/run 失败: " + doErr.Error()}, cleanup, nil
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		errBody, _ := io.ReadAll(resp.Body)
		return claudeStreamOutcome{errMsg: fmt.Sprintf("worker 返回 HTTP %d: %s", resp.StatusCode, truncateStr(string(errBody), 600))}, cleanup, nil
	}

	stageLabel := in.stageLabel
	if stageLabel == "" {
		stageLabel = "architect-design"
	}
	out := parseStreamJSONFromReader(ctx, resp.Body, jobSink{in.job}, stageLabel, in.usage, in.heartbeats)
	out.SessionFileMissingSide = sessionMissingSide
	out.MissingSIDs = missingSIDs

	// Step 6: session sync (down) — copy any new session jsonl back to local.
	in.job.Append(store.LogLine{Type: "phase", Content: "📥 同步会话结果回本地..."})
	// runFailed flips the helper into "upstream already failed" mode so it
	// suppresses the misleading "✅ 会话结果已同步回本地" line on a stale or
	// errored architect run (see wizard_remote.go:964).
	// The sessions worth pulling back: the one the CLI just reported (the
	// transcript this run wrote), the pre-minted id we handed to --session-id,
	// and the source session it resumed from.
	downSIDs := dedupeSessionIDs(append([]string{out.sessionID, in.sessionArg, in.sourceSID},
		requirementSessionIDs(in.reqRow, in.sourceSID)...))
	h.syncSessionDown(ctx, out.staleSession || out.errMsg != "", client, in.job, in.reqRow, remoteSlugDir, wtPath, downSIDs)

	return out, cleanup, nil
}

// syncSessionDown pulls the session transcripts the remote run produced back
// to the local machine.
//
// Why per-session instead of the whole directory: the remote slug dir also
// holds the transcripts of OTHER requirements that shared the same remote
// worktree, and dragging them all home is cross-requirement pollution. It
// also made the transfer size unbounded (a worktree's whole history), which
// is what pushed the old fixed 60s timeout over the edge.
//
// Why the source dir is DISCOVERED, not computed: see resolveRemoteSessionDir.
//
// Why every path appends a line: success, partial, failure and timeout all
// emit a message, so the "📥 同步会话结果回本地..." phase line can never be
// the last thing the user sees. The silent loss is what made this bug
// invisible in the first place.
//
// runFailed: when true the upstream Claude run already failed (stale session
// / non-empty errMsg). The download still runs — the partial transcript is
// worth keeping for forensics — but the success line is withheld so the user
// doesn't read "sync succeeded" right before the terminal error.
func (h *WizardHandler) syncSessionDown(ctx context.Context, runFailed bool, client remoteSessionClient, job *store.Job, reqRow *model.Requirement, remoteSlugDir, wtPath string, wantSIDs []string) {
	if client == nil || job == nil {
		return
	}
	timeout := sessionSyncTimeout()
	done := make(chan string, 1)
	go func() {
		defer func() {
			if r := recover(); r != nil {
				done <- "⚠️ 会话下行异常: " + fmt.Sprint(r)
			}
		}()
		done <- h.doSyncSessionDown(ctx, runFailed, client, job, reqRow, remoteSlugDir, wtPath, wantSIDs)
	}()
	sctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	select {
	case msg := <-done:
		if msg != "" {
			job.Append(store.LogLine{Type: "message", Content: msg})
		}
	case <-sctx.Done():
		job.Append(store.LogLine{Type: "message", Content: "⚠️ 会话下行超时（" + timeout.String() + "），已跳过。远端会话文件仍在，可稍后重试或手工同步。"})
	}
}

// doSyncSessionDown performs the actual download and returns the user-facing
// summary line ("" = nothing worth saying).
func (h *WizardHandler) doSyncSessionDown(ctx context.Context, runFailed bool, client remoteSessionClient, job *store.Job, reqRow *model.Requirement, remoteSlugDir, wtPath string, wantSIDs []string) string {
	targets, tErr := h.sessionDownTargets(reqRow)
	if tErr != nil {
		return "⚠️ 无法定位本地 claude session 目录: " + tErr.Error()
	}
	if len(targets) == 0 {
		return "⚠️ 本地未找到匹配的 claude session 目录（无候选 slug 目录），跳过同步回本地"
	}
	// Only the sessions we actually care about — the one the CLI just
	// reported plus the source session it resumed from.
	sids := dedupeSessionIDs(wantSIDs)
	if len(sids) == 0 {
		return "ℹ️ 本次运行没有需要同步的会话 ID，跳过会话下行"
	}
	// Find where the remote actually keeps the transcript.
	choice := h.resolveRemoteSessionDir(ctx, client, wtPath, sids[0], remoteSlugDir)
	remoteDir := choice.dir
	if remoteDir != remoteSlugDir {
		job.Append(store.LogLine{Type: "message", Content: "🔎 远端会话目录已重新定位（" + choice.why + "）: " + remoteDir})
	}
	var got, missing []string
	for _, sid := range sids {
		remoteFile := remoteDir + "/" + sid + ".jsonl"
		landed := false
		var firstErr error
		for _, target := range targets {
			localFile := filepath.Join(target, sid+".jsonl")
			if err := client.DownloadFileMapped(remoteFile, localFile); err != nil {
				if firstErr == nil {
					firstErr = err
				}
				continue
			}
			landed = true
			// Sub-agent transcripts live in a sibling directory named after
			// the session id.
			if err := client.DownloadDirMapped(remoteDir+"/"+sid, filepath.Join(target, sid)); err != nil &&
				!errors.Is(err, gossh.ErrRemoteDirMissing) {
				log.Printf("[session-sync] sub-agent transcript download failed (%s): %v", sid, err)
			}
		}
		if landed {
			got = append(got, sid+".jsonl")
			continue
		}
		missing = append(missing, sid)
		if firstErr != nil && !errors.Is(firstErr, gossh.ErrRemoteFileMissing) {
			log.Printf("[session-sync] download %s failed: %v", remoteFile, firstErr)
		}
	}
	if runFailed {
		if len(got) > 0 {
			return "⚠️ 上游会话失败，已同步 " + fmtInt(len(got)) + " 个会话文件回本地（仅供排查）"
		}
		return "⚠️ 上游会话失败，未同步回本地（远端会话文件已保留，可联系管理员排查）"
	}
	if len(got) == 0 {
		return "⚠️ 远端未找到会话文件（" + strings.Join(missing, ", ") + "），会话未同步回本地（仍保留在 Agent Server 上）"
	}
	msg := "📥 会话同步回本地：" + fmtInt(len(got)) + " 个（" + strings.Join(got, ", ") + "）"
	if len(missing) > 0 {
		msg += "；缺失 " + strings.Join(missing, ", ")
	}
	return msg
}

// dedupeSessionIDs drops empty / duplicate session ids while preserving order.
func dedupeSessionIDs(ids []string) []string {
	var out []string
	seen := map[string]bool{}
	for _, id := range ids {
		if id == "" || seen[id] {
			continue
		}
		seen[id] = true
		out = append(out, id)
	}
	return out
}

// runRemoteArchitectDesign is the architect-stage counterpart of
// runRemoteCoding: it runs the plan-mode claude invocation on the chosen
// Agent server and returns the same claudeStreamOutcome shape the local
// exec body consumes. No commit, no push — plan-mode is read-only and the
// plan markdown rides back inside the assistant message's Write tool_use
// input (captured by parseStreamJSONFromReader into out.planContent).
//
// Callers (execArchitectDesign) are responsible for the post-run
// persistence: UpdateDesign(planMarkdown) + UpdateArchitectModel +
// UpdateDesignJob("") on the success path, stale-session cleanup or
// partial-result fallback on the error paths — mirroring the local
// branch's terminal-state handling.
func (h *WizardHandler) runRemoteArchitectDesign(in *remoteArchitectInput) claudeStreamOutcome {
	if in == nil || in.remoteRunInput == nil {
		return claudeStreamOutcome{errMsg: "缺少 remoteArchitectInput"}
	}
	out, cleanup, err := h.prepareRemoteAgentRun(in.remoteRunInput)
	defer cleanup()
	if err != nil {
		return claudeStreamOutcome{errMsg: err.Error()}
	}
	return out
}

// remoteWikiInput is the wiki-stage wrapper around remoteRunInput, the
// sibling of remoteArchitectInput. Named rather than aliased so wiki-only
// knobs (a wiki_docs write helper, a wiki-specific log tag, …) have a place
// to land without growing the shared struct.
type remoteWikiInput struct {
	*remoteRunInput
}

// runRemoteWikiDoc is the wiki-stage counterpart of
// runRemoteArchitectDesign: the knowledge-doc run executes on the chosen
// Agent server and comes back as the same claudeStreamOutcome the local
// branch produces, so execWikiDoc's terminal handling (finalizeWikiRun) is
// shared verbatim between the two surfaces.
//
// Unlike the architect stage this is NOT a plan-mode run — the caller passes
// PermissionMode: wikiPermissionMode (empty → --dangerously-skip-permissions)
// because plan mode made the model emit a meta-plan that then got persisted
// as the wiki doc. See wikiPermissionMode in wizard_wiki.go.
//
// The caller MUST populate in.SystemPrompt (the wiki role persona) and
// in.DisallowedTools (wikiDisallowedTools) — unlike the architect stage,
// wiki depends on both reaching the remote claude. DisallowedTools carries
// the read-only guarantee that plan mode used to provide; SystemPrompt is a
// full --system-prompt replacement once plan mode is off. See the field
// comments on remoteRunInput for why.
func (h *WizardHandler) runRemoteWikiDoc(in *remoteWikiInput) claudeStreamOutcome {
	if in == nil || in.remoteRunInput == nil {
		return claudeStreamOutcome{errMsg: "缺少 remoteWikiInput"}
	}
	out, cleanup, err := h.prepareRemoteAgentRun(in.remoteRunInput)
	defer cleanup()
	if err != nil {
		return claudeStreamOutcome{errMsg: err.Error()}
	}
	return out
}

// remoteAnalystInput is the analyst-chat wrapper around remoteRunInput. The
// prompt/session fields of the embedded input are filled per attempt by
// runRemoteAnalystTurn, which mirrors runAnalystTurn's resume + stale-session
// fallback logic.
type remoteAnalystInput struct {
	*remoteRunInput
	kind            string
	firstTurnPrompt func() string
	resumePrompt    string
	sessionID       string
	resume          bool
}

// runRemoteAnalystTurn is the Agent-server counterpart of runAnalystTurn: one
// analyst-chat turn runs via prepareRemoteAgentRun (read/write tools enabled
// per the first-turn gating, no plan mode). A stale --resume (including a
// session that was created on a different execution environment) falls back to
// a fresh first turn with a newly minted session id, which is returned so the
// caller persists it.
func (h *WizardHandler) runRemoteAnalystTurn(in *remoteAnalystInput) (finalResult, newSessionID string, err error) {
	if in == nil || in.remoteRunInput == nil {
		return "", "", fmt.Errorf("缺少 remoteAnalystInput")
	}
	run := func(prompt, sessionID string, resume bool) claudeStreamOutcome {
		ri := *in.remoteRunInput
		ri.prompt = prompt
		ri.sessionArg = sessionID
		ri.fork = false
		ri.forkSessionID = ""
		if resume {
			ri.sourceSID = sessionID
			ri.DisallowedTools = nil
		} else {
			ri.sourceSID = ""
			ri.DisallowedTools = analystFirstTurnDisallowedToolsForKind(in.kind)
		}
		out, cleanup, rerr := h.prepareRemoteAgentRun(&ri)
		defer cleanup()
		if rerr != nil {
			return claudeStreamOutcome{errMsg: rerr.Error()}
		}
		return out
	}

	sessionID := in.sessionID
	prompt := in.resumePrompt
	if !in.resume {
		prompt = in.firstTurnPrompt()
	}
	out := run(prompt, sessionID, in.resume)
	if out.staleSession && in.resume {
		freshID := util.NewUUID()
		log.Printf("[analyst-chat] remote stale session %s — falling back to fresh first turn %s", sessionID, freshID)
		in.job.Append(store.LogLine{Type: "phase", Content: "🔄 检测到过期会话，正在重新开始分析..."})
		out = run(in.firstTurnPrompt(), freshID, false)
		sessionID = freshID
	}
	if out.finalResult == "" {
		if out.errMsg != "" {
			return "", sessionID, fmt.Errorf("%s", out.errMsg)
		}
		return "", sessionID, fmt.Errorf("Claude 未返回结果，请重试")
	}
	return out.finalResult, sessionID, nil
}

// codeTransport abstracts the two Agent-server code-shipping strategies so
// runRemoteCoding's main body stays linear. Step 2 (get code onto the remote
// worktree) maps to PrepareRemote; Step 7 (get the committed result back) maps
// to CollectResult. originTransport is the legacy origin clone/push path;
// bundleTransport is the local-sync git-bundle-over-SFTP path.
type codeTransport interface {
	// PrepareRemote makes the per-requirement worktree exist on the agent host
	// at wtPath, checked out on branch and seeded with the code to work on.
	// Returns a hard error only when the worktree can't be prepared (the run
	// then aborts before any claude invocation).
	PrepareRemote(ctx context.Context, client *gossh.Client, in *remoteCodingInput, baseRepo, wtPath, branch, baseBranch string) error
	// CollectResult ships the remote worktree's committed result to wherever
	// it belongs — origin for originTransport, the local isolated worktree for
	// bundleTransport. Called only on the success path
	// (out.errMsg == "" && out.finalResult != ""). Failures are logged into
	// the job, never fatal — the user can still see the captured result text.
	CollectResult(ctx context.Context, client *gossh.Client, in *remoteCodingInput, baseRepo, wtPath, branch, baseBranch, title string)
}

// originTransport is the legacy Agent-server code path: the remote host holds a
// single origin clone under baseRepo, adds a per-requirement worktree branched
// off origin/<baseBranch>, and pushes the resulting commits back to origin.
// Requires the project to have a git remote reachable from the agent host.
//
// PrepareRemote / CollectResult are a verbatim extraction of the previous
// inline Step 2 / Step 7 — zero behavior change for the origin path.
type originTransport struct {
	originURL  string // resolved via project.OriginURL before dispatch
	projectID  string // for stamping projects.sync_status after the SSH fetch
	projectSvc projectService
	// reqSvc stamps the freshly-fetched origin/<base> SHA onto the
	// requirement's design_base_sha column (mirrors the local path's
	// resolveWorkDirSynced). settingSvc resolves the hard-sync timeout.
	// Both are passed from the WizardHandler so the transport keeps no
	// back-pointer to it (the type lives outside the handler layer).
	reqSvc     *service.RequirementService
	settingSvc *service.SettingService
}

func (t originTransport) PrepareRemote(ctx context.Context, client *gossh.Client, in *remoteCodingInput, baseRepo, wtPath, branch, baseBranch string) error {
	in.job.Append(store.LogLine{Type: "phase", Content: "📥 准备 Agent 服务器代码（git worktree 隔离）..."})
	if !client.Exists(baseRepo) {
		in.job.Append(store.LogLine{Type: "message", Content: "📦 首次 clone " + redactOriginForLog(t.originURL)})
		if exit, _ := client.Exec(ctx, "git clone "+shellQuoteSingle(t.originURL)+" "+shellQuoteSingle(baseRepo), "", nil, &jobWriter{job: in.job}, nil); exit != 0 {
			return fmt.Errorf("git clone 失败（exit=%d），请检查 origin 凭据", exit)
		}
	}
	// Refresh origin against the project's CURRENT platform token — see the
	// same call in prepareRemoteAgentRun. This is the path that ends in a
	// `git push origin` (CollectResult), so a stale credential here is what
	// surfaces as "Invalid username or token" at the end of a 30-minute run.
	if oErr := ensureRemoteOrigin(ctx, client, in.job, baseRepo, t.originURL, remoteOriginAuthed(t.projectSvc, t.projectID)); oErr != nil {
		in.job.Append(store.LogLine{Type: "message", Content: "⚠️ " + oErr.Error()})
	}
	// Hard-sync the scratch repo onto origin/<baseBranch> via the shared
	// script (mirror of prepareRemoteAgentRun): auto-correct HEAD, fetch
	// under timeout, fast-forward, then emit NOVA_BASE_SHA=. Replaces the
	// previous best-effort `git fetch origin --prune` + targeted fetch so
	// a stale or diverged scratch repo can no longer leak into the
	// worktree strategies below.
	var syncTimeout time.Duration
	if t.settingSvc != nil {
		syncTimeout, _ = t.settingSvc.GitSyncTimeout()
	}
	var syncStdout bytes.Buffer
	var syncStderr bytes.Buffer
	syncOut := io.MultiWriter(&syncStdout, &jobWriter{job: in.job})
	syncExit, _ := client.Exec(ctx, buildRemoteSyncScript(baseRepo, baseBranch, syncTimeout, in.SyncMode), "", nil, syncOut, &syncStderr)
	client.Exec(ctx, "cd "+shellQuoteSingle(baseRepo)+" && git worktree prune", "", nil, &jobWriter{job: in.job}, nil)
	// Persist the SSH-side sync outcome onto the local projects.sync_status so
	// the UI ProjectDetail badge reflects what just happened on the agent
	// host. logf may be nil on background paths — guard accordingly.
	if t.projectSvc != nil && t.projectID != "" {
		if syncExit == 0 {
			in.job.Append(store.LogLine{Type: "phase", Content: "✅ 已同步 origin/" + baseBranch})
			t.projectSvc.UpdateSyncStatus(t.projectID, service.SyncStatusOK, "")
		} else {
			in.job.Append(store.LogLine{Type: "phase", Content: "❌ 同步失败（exit=" + strconv.Itoa(syncExit) + "）"})
			t.projectSvc.UpdateSyncStatus(t.projectID, service.SyncStatusError, "")
		}
	}
	if syncExit != 0 {
		return fmt.Errorf("Agent 服务器仓库同步失败（exit=%d）：%s", syncExit, strings.TrimSpace(syncStderr.String()))
	}
	if sha := parseBaseSHAFromRemoteSyncOutput(syncStdout.String()); sha != "" {
		if t.reqSvc != nil {
			if uerr := t.reqSvc.UpdateDesignBaseSHA(in.reqRow.ID, sha); uerr != nil {
				in.job.Append(store.LogLine{Type: "message", Content: "⚠️ 写入 design_base_sha 失败（" + uerr.Error() + "），继续运行"})
			} else {
				in.job.Append(store.LogLine{Type: "message", Content: "📌 已锁定远端基线: " + sha[:7]})
			}
		}
	} else {
		in.job.Append(store.LogLine{Type: "message", Content: "ℹ️ 未能从同步脚本解析 NOVA_BASE_SHA，跳过 design_base_sha 落库"})
	}

	if !client.Exists(wtPath) {
		if werr := addRemoteWorktree(ctx, client, in.job, in.worktreeRoot, baseRepo, wtPath, branch, "origin/"+baseBranch, worktreeAddCmds(baseRepo, wtPath, branch, baseBranch)); werr != nil {
			return werr
		}
	} else {
		// adjust/continue reuse: pull latest onto the existing branch, then
		// fast-forward from origin/<baseBranch>. Non-blocking `|| echo` keeps a
		// diverged branch from aborting the run.
		client.Exec(ctx,
			"cd "+shellQuoteSingle(wtPath)+" && (git checkout "+shellQuoteSingle(branch)+" 2>/dev/null || true) && (git pull --ff-only origin "+shellQuoteSingle(branch)+" 2>&1 || echo \"[nova-agent] pull 跳过（无跟踪或已分叉）\") && (git merge --ff-only origin/"+shellQuoteSingle(baseBranch)+" 2>&1 || echo \"[nova-agent] 主分支快进更新跳过\")",
			"", nil, &jobWriter{job: in.job}, nil)
	}
	logRemoteLatestCommit(ctx, client, in.job, wtPath)
	return nil
}

func (t originTransport) CollectResult(ctx context.Context, client *gossh.Client, in *remoteCodingInput, baseRepo, wtPath, branch, baseBranch, title string) {
	in.job.Append(store.LogLine{Type: "phase", Content: "📤 推送代码变更到 origin..."})
	var pushStderr bytes.Buffer
	// No `-S` here on purpose: signing is driven by the worktree config set up
	// in Step 2.5, which also covers commits Claude makes from its own Bash
	// tool during the run.
	// Push source refspec is HEAD (not <branch>): the remote worktree's HEAD may
	// sit on a detached commit or an alias branch — code is committed by Claude's
	// own Bash tool during the run, not by Nova — so `git push origin <branch>`
	// can fail with `src refspec ... does not match any` when no local ref named
	// <branch> resolves. HEAD always resolves; we publish it to the full target
	// ref refs/heads/<branch>. The `{ diff || commit; }` grouping removes the
	// &&/|| precedence ambiguity: clean tree skips commit but still pushes; a
	// dirty tree commits then pushes; a failed commit skips the push.
	commitScript := withShellPath("cd " + shellQuoteSingle(wtPath) +
		" && git add -A" +
		" && { git diff --cached --quiet || git commit -m " + shellQuoteSingle(title) + "; }" +
		" && git push origin " + shellQuoteSingle("HEAD:refs/heads/"+branch))
	if exit, _ := client.Exec(ctx, commitScript, "", nil, &jobWriter{job: in.job}, &pushStderr); exit != 0 {
		// GPG signing / push failures carry specific stderr patterns; classify
		// them into a precise Chinese message, falling back to generic wording.
		msg := classifyGitSignFailure(pushStderr.String())
		if msg == "" {
			msg = "❌ 推送失败（exit=" + fmtInt(exit) + "），请在远程 worktree 手动处理冲突"
		}
		in.job.Append(store.LogLine{Type: "error", Content: msg})
		// Non-fatal: the user can still see the work via the result text.
	} else {
		in.job.Append(store.LogLine{Type: "message", Content: "✅ 已推送到 origin/" + branch})
	}
}

// bundleTransport is the local-sync Agent-server code path for projects with no
// git remote reachable from the agent host. It ships commits as git bundle
// files over SFTP: the local isolated worktree is the source of truth each
// round, so PrepareRemote hard-resets the remote worktree to the just-uploaded
// local tip, and CollectResult lands the remote's new commits back into the
// local worktree (later integrated via 本地合并 / LocalMerge).
//
// The bundle's heads are fetched into a refs/bundle/* namespace on the agent
// host so baseRepo's HEAD stays an unborn branch — we never fetch into
// refs/heads/* (which would fail with exit 128 on a checked-out branch).
type bundleTransport struct {
	localRepo string // project.LocalPath (main checkout — object store for down commits)
	localWt   string // the local isolated worktree (in.workDir, else reqRow.WorktreePath)
}

func (t bundleTransport) PrepareRemote(ctx context.Context, client *gossh.Client, in *remoteCodingInput, baseRepo, wtPath, branch, baseBranch string) error {
	if t.localWt == "" {
		return fmt.Errorf("本地同步模式缺少隔离 worktree 路径（workDir / worktree_path 均为空），请先发起一次开发以创建 worktree")
	}
	in.job.Append(store.LogLine{Type: "phase", Content: "📦 准备 Agent 服务器代码（本地仓库同步 · git bundle 上行）..."})

	// 1. Build the up bundle — only the two refs (never --all) so no other
	//    local branch leaks and each round transfers just base + feature.
	upLocal, err := os.CreateTemp("", "nova-up-*.bundle")
	if err != nil {
		return fmt.Errorf("创建本地 bundle 临时文件失败: %w", err)
	}
	upLocalPath := upLocal.Name()
	_ = upLocal.Close()
	defer os.Remove(upLocalPath)
	if out, berr := gitRun(t.localWt, "bundle", "create", upLocalPath, baseBranch, branch); berr != nil {
		return fmt.Errorf("生成 git bundle 失败（%s）: %v", strings.TrimSpace(out), berr)
	}

	// 2. Upload to a per-requirement namespaced path on the agent host.
	upRemote := in.worktreeRoot + "/" + in.reqRow.ProjectID + "/" + in.reqRow.ID + ".up.bundle"
	if perr := client.PutFile(upLocalPath, upRemote, 0644); perr != nil {
		return fmt.Errorf("上传 git bundle 失败: %w", perr)
	}
	in.job.Append(store.LogLine{Type: "message", Content: "⬆️ 已上传代码 bundle 到 Agent 服务器"})
	defer client.Exec(ctx, "rm -f "+shellQuoteSingle(upRemote), "", nil, nil, nil)

	// 3. Idempotent baseRepo init — never clone (the bundle may carry no HEAD).
	if exit, _ := client.Exec(ctx, "git init "+shellQuoteSingle(baseRepo), "", nil, &jobWriter{job: in.job}, nil); exit != 0 {
		return fmt.Errorf("git init 失败（exit=%d）", exit)
	}
	// 4. Fetch the bundle's heads into refs/bundle/* (HEAD stays unborn).
	if exit, _ := client.Exec(ctx, "cd "+shellQuoteSingle(baseRepo)+" && git fetch "+shellQuoteSingle(upRemote)+" '+refs/heads/*:refs/bundle/*'", "", nil, &jobWriter{job: in.job}, nil); exit != 0 {
		return fmt.Errorf("git fetch bundle 失败（exit=%d）", exit)
	}
	client.Exec(ctx, "cd "+shellQuoteSingle(baseRepo)+" && git worktree prune", "", nil, &jobWriter{job: in.job}, nil)

	// 5. Create or hard-reset the remote worktree to the just-uploaded tip.
	//    Local is the per-round source of truth, so a hard reset is correct and
	//    safe (the /tmp worktree is disposable).
	bundleRef := shellQuoteSingle("refs/bundle/" + branch)
	if !client.Exists(wtPath) {
		if werr := addRemoteWorktree(ctx, client, in.job, in.worktreeRoot, baseRepo, wtPath, branch, "refs/bundle/"+branch,
			[]string{"cd " + shellQuoteSingle(baseRepo) + " && git worktree add -b " + shellQuoteSingle(branch) + " " + shellQuoteSingle(wtPath) + " " + bundleRef}); werr != nil {
			return werr
		}
	} else {
		if exit, _ := client.Exec(ctx,
			"cd "+shellQuoteSingle(wtPath)+" && (git checkout "+shellQuoteSingle(branch)+" 2>/dev/null || git switch -c "+shellQuoteSingle(branch)+" "+bundleRef+") && git reset --hard "+bundleRef,
			"", nil, &jobWriter{job: in.job}, nil); exit != 0 {
			return fmt.Errorf("重置远端 worktree 失败（exit=%d）", exit)
		}
	}
	logRemoteLatestCommit(ctx, client, in.job, wtPath)
	return nil
}

func (t bundleTransport) CollectResult(ctx context.Context, client *gossh.Client, in *remoteCodingInput, baseRepo, wtPath, branch, baseBranch, title string) {
	in.job.Append(store.LogLine{Type: "phase", Content: "📥 同步代码变更回本地隔离 worktree（git bundle 下行）..."})

	// 1. Commit on the remote (no push).
	commitScript := withShellPath("cd " + shellQuoteSingle(wtPath) +
		" && git add -A && (git diff --cached --quiet || git commit -m " + shellQuoteSingle(title) + ")")
	if exit, _ := client.Exec(ctx, commitScript, "", nil, &jobWriter{job: in.job}, nil); exit != 0 {
		in.job.Append(store.LogLine{Type: "error", Content: "❌ 远端提交失败（exit=" + fmtInt(exit) + "）"})
		return
	}

	// 2. Empty-range guard: `git bundle create A..B` aborts on 0 commits with
	//    "Refusing to create empty bundle". Skip the whole down path if the
	//    remote produced nothing new relative to the uploaded base.
	baseRef := "refs/bundle/" + baseBranch
	var countBuf bytes.Buffer
	client.Exec(ctx, "git -C "+shellQuoteSingle(wtPath)+" rev-list --count "+shellQuoteSingle(baseRef+"..HEAD"), "", nil, &countBuf, nil)
	if strings.TrimSpace(countBuf.String()) == "0" {
		in.job.Append(store.LogLine{Type: "message", Content: "ℹ️ 远端无新增提交，跳过代码下行同步"})
		return
	}

	// 3. Build the incremental down bundle (range base = refs/bundle/<baseBranch>).
	downRemote := in.worktreeRoot + "/" + in.reqRow.ProjectID + "/" + in.reqRow.ID + ".down.bundle"
	if exit, _ := client.Exec(ctx, "git -C "+shellQuoteSingle(wtPath)+" bundle create "+shellQuoteSingle(downRemote)+" "+shellQuoteSingle(baseRef+".."+branch), "", nil, &jobWriter{job: in.job}, nil); exit != 0 {
		in.job.Append(store.LogLine{Type: "error", Content: "❌ 生成下行 bundle 失败（exit=" + fmtInt(exit) + "）"})
		return
	}
	defer client.Exec(ctx, "rm -f "+shellQuoteSingle(downRemote), "", nil, nil, nil)

	// 4. Download the bundle to a local temp file.
	downLocal, err := os.CreateTemp("", "nova-down-*.bundle")
	if err != nil {
		in.job.Append(store.LogLine{Type: "error", Content: "❌ 创建本地下行 bundle 临时文件失败: " + err.Error()})
		return
	}
	downLocalPath := downLocal.Name()
	_ = downLocal.Close()
	defer os.Remove(downLocalPath)
	if gerr := client.GetFile(downRemote, downLocalPath); gerr != nil {
		in.job.Append(store.LogLine{Type: "error", Content: "❌ 下载下行 bundle 失败: " + gerr.Error()})
		return
	}

	// 5. Land the commits back into the local isolated worktree. The branch tip
	//    should not have moved during the remote run (Nova-managed), so ff-only
	//    almost always succeeds; the reset --hard fallback recovers the rare
	//    divergence by following the remote result (the expected source of
	//    truth for this branch).
	if out, ferr := gitRun(t.localWt, "fetch", downLocalPath, branch); ferr != nil {
		in.job.Append(store.LogLine{Type: "error", Content: "❌ 本地 fetch bundle 失败（" + strings.TrimSpace(out) + "）: " + ferr.Error()})
		return
	}
	if _, merr := gitRun(t.localWt, "merge", "--ff-only", "FETCH_HEAD"); merr != nil {
		if out, rerr := gitRun(t.localWt, "reset", "--hard", "FETCH_HEAD"); rerr != nil {
			in.job.Append(store.LogLine{Type: "error", Content: "❌ 落地远端提交失败（" + strings.TrimSpace(out) + "）: " + rerr.Error()})
			return
		}
		in.job.Append(store.LogLine{Type: "message", Content: "⚠️ 本地分支无法快进，已硬重置到远端结果（该分支由 Nova 托管）"})
	}
	in.job.Append(store.LogLine{Type: "message", Content: "✅ 远端代码变更已同步回本地 worktree: " + t.localWt})
}

// jobWriter adapts *store.Job to io.Writer so remote Exec output can land
// directly in the job's log (one message line per non-empty stdout/stderr
// chunk). Empty lines are dropped to avoid spamming the SSE panel.
type jobWriter struct{ job *store.Job }

func (w *jobWriter) Write(p []byte) (int, error) {
	for _, line := range strings.Split(string(p), "\n") {
		if strings.TrimSpace(line) == "" {
			continue
		}
		w.job.Append(store.LogLine{Type: "message", Content: line})
	}
	return len(p), nil
}

// logRemoteLatestCommit prints the HEAD commit of the remote worktree at wtPath
// into the job log ("📌 分支最新提交: <hash> <subject> (<author>, <date>)"), so
// the user can cross-check that the remote checkout landed on the expected
// commit after the fetch/worktree/reset dance above. Best-effort: the output
// (including any git stderr on an unborn/empty repo) is streamed through
// jobWriter; the exit code is ignored so this line can never abort a run.
func logRemoteLatestCommit(ctx context.Context, client *gossh.Client, job *store.Job, wtPath string) {
	if client == nil || job == nil || wtPath == "" {
		return
	}
	client.Exec(ctx, "cd "+shellQuoteSingle(wtPath)+
		" && git log -1 --format='📌 分支最新提交: %h %s (%an, %ad)' --date=format:'%Y-%m-%d %H:%M'",
		"", nil, &jobWriter{job: job}, nil)
}

// requirementSessionIDs returns the deduplicated, non-empty set of Claude
// session ids relevant to this requirement — analysis / design / coding /
// wiki — plus
// sourceSID as a fallback so the file that will actually be `--resume`d is
// always in the set. Returns nil (empty) when the requirement has no recorded
// session ids and sourceSID is empty, which signals syncRequirementSessionsUp
// to upload nothing (the remote starts a fresh session; there is no jsonl to
// resume).
func requirementSessionIDs(reqRow *model.Requirement, sourceSID string) []string {
	var ids []string
	seen := map[string]bool{}
	add := func(sid string) {
		if sid == "" || seen[sid] {
			return
		}
		seen[sid] = true
		ids = append(ids, sid)
	}
	if reqRow != nil {
		add(reqRow.AnalysisSessionID)
		add(reqRow.DesignSessionID)
		add(reqRow.CodingSessionID)
		// kind=wiki rows carry their conversation on wiki_session_id (never
		// on design_session_id). Without this the second and later remote
		// wiki runs would find no jsonl to --resume and silently start over
		// with no prior context.
		add(reqRow.WikiSessionID)
	}
	add(sourceSID)
	return ids
}

// ---- Remote session directory discovery ------------------------------------
//
// The remote claude CLI stores a session transcript at
// $HOME/.claude/projects/<slug-of-cwd>/<session-id>.jsonl. The slug is
// derived from the CLI's cwd, so we can COMPUTE it — but "computed" is only a
// hypothesis:
//
//   - the remote work root can change between the run and the download
//     (NOVA_AGENT_WORKTREE_ROOT / agent_servers.worktree_root / the
//     agent.worktree_root setting);
//   - the CLI resolves symlinks in its cwd (/tmp -> /private/tmp on macOS
//     hosts), so the encoded path differs from the one we computed;
//   - the worker may run with a different HOME than the SSH session.
//
// When the hypothesis misses, the download silently no-ops
// (ErrRemoteDirMissing) and the session is lost — which is exactly the
// "远端开发完成后本机找不到会话文件" symptom this discovery pass fixes.

// remoteSessionDirChoice is the outcome of the remote session-dir discovery:
// which directory to use, and why (for the job log).
type remoteSessionDirChoice struct {
	dir string
	why string
}

// remoteSessionClient is the subset of the SSH client the session-sync code
// needs. Narrowing it to an interface keeps the discovery / download logic
// unit-testable without a live SSH server — the decision table is where the
// bugs live, and it must be exercisable in CI.
type remoteSessionClient interface {
	RemoteFileExists(remotePath string) (bool, error)
	ListRemoteDirs(remoteDir string) ([]string, error)
	ListRemoteFilesUnder(ctx context.Context, root, fileName string) ([]string, error)
	DownloadFileMapped(remoteFile, localPath string) error
	DownloadDirMapped(remoteDir, localDir string) error
	ExpandHome(remotePath string) (string, error)
}

// agentServerDialer opens a session to an Agent server. Indirected through a
// package variable so the cross-server session pull-back (the "回源" path that
// makes switching Agent servers keep the conversation) can be exercised
// without a live host.
var agentServerDialer = func(ctx context.Context, srv *model.AgentServer, authValue string) (remoteSessionClient, error) {
	return gossh.Dial(ctx, srv.Host, srv.Port, srv.Username, srv.AuthType, authValue)
}

// remoteProjectsRootOf returns the parent directory of a remote
// ~/.claude/projects/<slug> path, i.e. the remote projects root. Remote
// paths are always POSIX, so the split is done on "/" (not filepath, whose
// separator is OS-dependent).
func remoteProjectsRootOf(dir string) string {
	idx := strings.LastIndex(dir, "/")
	if idx <= 0 {
		return ""
	}
	return dir[:idx]
}

// remoteDirOf returns the directory part of a remote file path.
func remoteDirOf(filePath string) string {
	idx := strings.LastIndex(filePath, "/")
	if idx <= 0 {
		return ""
	}
	return filePath[:idx]
}

// remoteBaseName returns the last path segment of a remote path.
func remoteBaseName(p string) string {
	idx := strings.LastIndex(p, "/")
	if idx < 0 {
		return p
	}
	return p[idx+1:]
}

// chooseRemoteSessionDir decides which remote directory holds the session
// transcript, given the evidence gathered from the remote host.
//
// Pure function (no I/O) so the decision table can be unit-tested without an
// SSH server.
//
// Evidence:
//   - sidDirs — the remote project dirs that actually contain <sid>.jsonl;
//   - nameDirs — every remote project dir name.
//
// Priority: the computed path when it holds the file → the dir that holds
// the file → the dir whose name matches the encoded worktree path → a dir
// whose name CONTAINS it (realpath divergence, e.g. "-private-tmp-…-"
// contains "-tmp-…-") → the computed path as the fallback (it is where the
// CLI will write the next transcript anyway).
func chooseRemoteSessionDir(computedDir, projectsRoot, slug string, sidDirs, nameDirs []string) remoteSessionDirChoice {
	// ① The computed hypothesis already holds the session file.
	for _, d := range sidDirs {
		if d == computedDir {
			return remoteSessionDirChoice{dir: computedDir, why: "计算路径命中"}
		}
	}
	// ② The session file lives somewhere else — the strongest evidence,
	//    because the CLI itself put it there.
	if len(sidDirs) > 0 {
		best := sidDirs[0]
		for _, d := range sidDirs[1:] {
			if remoteBaseName(d) == slug {
				best = d
				break
			}
			if remoteBaseName(best) != slug && len(remoteBaseName(d)) > len(remoteBaseName(best)) {
				best = d
			}
		}
		return remoteSessionDirChoice{dir: best, why: "会话文件实际落在 " + remoteBaseName(best)}
	}
	// ③ No transcript yet (first run on this host) — match by dir name.
	for _, n := range nameDirs {
		if n == slug {
			return remoteSessionDirChoice{dir: computedDir, why: "远端目录名与计算 slug 一致"}
		}
	}
	// ④ Realpath divergence: the encoded path of the RESOLVED cwd contains
	//    the encoded path we computed.
	bestName := ""
	for _, n := range nameDirs {
		if !strings.Contains(n, slug) {
			continue
		}
		if bestName == "" || len(n) > len(bestName) {
			bestName = n
		}
	}
	if bestName != "" {
		return remoteSessionDirChoice{dir: projectsRoot + "/" + bestName, why: "远端目录名包含计算 slug（realpath 分歧）"}
	}
	// ⑤ Nothing found — keep the computed path: that is where the CLI writes
	//    the transcript it is about to create.
	return remoteSessionDirChoice{dir: computedDir, why: "未在远端找到会话目录，回落计算路径"}
}

// sessionFallbackEnabled reports whether the remote session-dir discovery is
// active. Escape hatch: NOVA_SESSION_SYNC_FALLBACK=0 restores the old
// "trust the computed path only" behaviour without a code rollback.
func sessionFallbackEnabled() bool {
	v := strings.TrimSpace(os.Getenv("NOVA_SESSION_SYNC_FALLBACK"))
	if v == "" {
		return true
	}
	return v != "0" && !strings.EqualFold(v, "false") && !strings.EqualFold(v, "off")
}

// sessionSyncTimeout is the budget for the session down-sync. The old fixed
// 60s was too tight for the multi-MB transcripts this repo produces (0.5–3.6
// MB measured), and a timeout used to leave the transfer half-done with no
// way to recover it. Default 5m; NOVA_SESSION_SYNC_TIMEOUT overrides.
func sessionSyncTimeout() time.Duration {
	const def = 5 * time.Minute
	raw := strings.TrimSpace(os.Getenv("NOVA_SESSION_SYNC_TIMEOUT"))
	if raw == "" {
		return def
	}
	if d, err := time.ParseDuration(raw); err == nil && d > 0 {
		return d
	}
	return def
}

// resolveRemoteSessionDir locates the directory the remote claude CLI
// actually keeps the session transcript in.
//
// See the "Remote session directory discovery" block comment above for why
// computing the path is not enough. The function is best-effort: every remote
// probe failure degrades to "use the computed path", never to an error.
func (h *WizardHandler) resolveRemoteSessionDir(ctx context.Context, client remoteSessionClient, wtPath, sid, computedDir string) remoteSessionDirChoice {
	if client == nil || computedDir == "" {
		return remoteSessionDirChoice{dir: computedDir, why: "未启用发现式定位"}
	}
	projectsRoot := remoteProjectsRootOf(computedDir)
	if projectsRoot == "" {
		return remoteSessionDirChoice{dir: computedDir, why: "无法解析远端 projects 根目录"}
	}
	slug := util.EncodeClaudeSlug(wtPath)

	// ① Fast path — the hypothesis already holds the session file. No extra
	//    remote round-trip beyond the single stat.
	if sid != "" {
		if exists, err := client.RemoteFileExists(computedDir + "/" + sid + ".jsonl"); err == nil && exists {
			return remoteSessionDirChoice{dir: computedDir, why: "计算路径命中"}
		}
	}
	if !sessionFallbackEnabled() {
		return remoteSessionDirChoice{dir: computedDir, why: "发现式定位已关闭"}
	}
	// ② Where does the remote actually keep <sid>.jsonl? One `ls` round-trip.
	var sidDirs []string
	if sid != "" {
		paths, err := client.ListRemoteFilesUnder(ctx, projectsRoot, sid+".jsonl")
		if err != nil {
			log.Printf("[session-sync] remote session discovery failed (root=%s sid=%s): %v", projectsRoot, sid, err)
		}
		for _, p := range paths {
			if d := remoteDirOf(p); d != "" {
				sidDirs = append(sidDirs, d)
			}
		}
	}
	// ③ What does the remote projects root look like?
	nameDirs, err := client.ListRemoteDirs(projectsRoot)
	if err != nil {
		log.Printf("[session-sync] remote project dir listing failed (root=%s): %v", projectsRoot, err)
		nameDirs = nil
	}
	return chooseRemoteSessionDir(computedDir, projectsRoot, slug, sidDirs, nameDirs)
}

// remoteUploadDirs returns the remote directories a requirement's session
// transcripts should be pushed to.
//
// The computed dir (the slug of the remote cwd) always comes first; when the
// discovery found the session somewhere ELSE, that dir is prepended, because
// the CLI may look the session up either in its cwd-slug or by scanning the
// projects tree. Pushing to both makes the resume work either way.
func (h *WizardHandler) remoteUploadDirs(ctx context.Context, client remoteSessionClient, wtPath, sid, computedDir string) []string {
	if computedDir == "" {
		return nil
	}
	choice := h.resolveRemoteSessionDir(ctx, client, wtPath, sid, computedDir)
	dirs := []string{computedDir}
	if choice.dir != "" && choice.dir != computedDir {
		dirs = append([]string{choice.dir}, dirs...)
	}
	return dirs
}

// sessionDownTargets returns the local directories the downloaded session
// transcripts should land in.
//
// Two of them, because the local claude CLI derives ITS slug from its own
// cwd and the two can differ:
//   - the first existing candidate (the same slot the up-sync reads from, so
//     the round-trip mapping stays consistent);
//   - the requirement's worktree slug, so a local run inside that worktree
//     can --resume the session we just pulled back.
//
// When neither exists on disk the worktree slug is CREATED: a project that
// never ran claude locally would otherwise skip the down-sync entirely, and
// the transcript would stay on the Agent server forever.
func (h *WizardHandler) sessionDownTargets(reqRow *model.Requirement) ([]string, error) {
	existing, err := h.claudeProjectsSlugDir(reqRow)
	if err != nil {
		return nil, err
	}
	var out []string
	seen := map[string]bool{}
	add := func(dir string, create bool) {
		if dir == "" || seen[dir] {
			return
		}
		if create {
			if mkErr := os.MkdirAll(dir, 0755); mkErr != nil {
				log.Printf("[session-sync] mkdir local session dir %s failed: %v", dir, mkErr)
				return
			}
		} else if _, statErr := os.Stat(dir); statErr != nil {
			return
		}
		seen[dir] = true
		out = append(out, dir)
	}
	for _, d := range existing {
		add(d, false)
	}
	// The requirement's worktree slug — a local run inside that worktree
	// derives the same slug, so this is where its --resume will look.
	if reqRow != nil && reqRow.WorktreePath != "" {
		add(filepath.Join(claudeSessionHome(), "projects", util.EncodeClaudeSlug(reqRow.WorktreePath)), true)
	}
	// The project-root slug — same reasoning for a local run inside the
	// project checkout. Created on demand: a project that never ran claude
	// locally used to skip the down-sync entirely, which left the
	// transcript stranded on the Agent server forever.
	if reqRow != nil && h.projectSvc != nil {
		if proj, perr := h.projectSvc.Get(reqRow.ProjectID); perr == nil && proj != nil && proj.LocalPath != "" {
			add(filepath.Join(claudeSessionHome(), "projects", util.EncodeClaudeSlug(proj.LocalPath)), true)
		}
	}
	if len(out) == 0 {
		return nil, fmt.Errorf("no local claude session directory candidate")
	}
	return out, nil
}

// classifyRemoteSessionPreFlight probes the remote for the session file the
// run is about to --resume and reports what it found.
//
// Returns the user-facing line ("" = nothing worth saying) and the
// "missing side" classification used by the "源会话已失效" diagnostic:
//
//   - "local"       — the transcript is nowhere: it was never written locally
//     AND the remote doesn't have it either;
//   - "remote"      — the transcript was pushed but the remote can't see it
//     (slug mismatch / cleaned up on the remote);
//   - "sync-failed" — the probe itself failed.
//
// An empty classification means the resume will work.
//
// The "local copy missing but remote still has it" case is deliberately NOT
// an error: the remote CLI resumes its own transcript in place, so the run
// continues with the full context even though this machine never got the
// file back. Reporting it as a failure would be a false alarm.
func (h *WizardHandler) classifyRemoteSessionPreFlight(client remoteSessionClient, remoteDirs []string, sourceSID string, missingSIDs []string) (string, string) {
	localMissingLine := "⚠️ 本地未找到需求会话文件: " + strings.Join(missingSIDs, ", ") +
		"（将以新会话继续；如需续接请确认会话已从 Agent Server 同步回本机）"
	if sourceSID == "" {
		if len(missingSIDs) > 0 {
			return localMissingLine, "local"
		}
		return "", ""
	}
	remoteSidPath := ""
	exists := false
	var statErr error
	for _, dir := range remoteDirs {
		hit, err := client.RemoteFileExists(dir + "/" + sourceSID + ".jsonl")
		if err != nil {
			statErr = err
			continue
		}
		if hit {
			exists = true
			remoteSidPath = dir + "/" + sourceSID + ".jsonl"
			break
		}
	}
	if statErr != nil && !exists {
		return "⚠️ 远端 session 文件探测失败（" + statErr.Error() + "），将按「sync-failed」分类", "sync-failed"
	}
	if !exists {
		if len(missingSIDs) > 0 {
			return localMissingLine, "local"
		}
		return "⚠️ 远端未找到 session 文件 " + remoteSidPath + "（上行未生效或 slug 不匹配），将按「remote」分类", "remote"
	}
	if len(missingSIDs) > 0 {
		return "ℹ️ 本机缺少 " + strings.Join(missingSIDs, ", ") + ".jsonl 副本，但远端仍保留待续接的会话，将直接续接", ""
	}
	return "✅ 远端 session 文件就绪: " + remoteSidPath, ""
}

// localSessionFile returns the local path of <sid>.jsonl: the candidate slug
// dirs first, then a full scan of the claude projects tree (the same
// fallback the up-sync uses).
func localSessionFile(candidateDirs []string, sid string) (string, bool) {
	if sid == "" {
		return "", false
	}
	for _, dir := range candidateDirs {
		candidate := filepath.Join(dir, sid+".jsonl")
		if _, err := os.Stat(candidate); err == nil {
			return candidate, true
		}
	}
	return findSessionJsonlFallback(sid)
}

// ensureSessionAvailableLocally makes sure the sessions we are about to push
// to the Agent server exist LOCALLY.
//
// Why this step exists: the up-sync is a "move an existing id" operation — it
// pushes the <sid>.jsonl the local machine already has. A session that was
// CREATED on an Agent server and never pulled back therefore has nothing to
// push, and the remote run starts from scratch with the whole context lost.
//
// The cross-server fallback closes that loop: requirements.session_server_id
// records the host that still holds the transcript, so we fetch it from there
// before pushing it to the current target. That is what makes "换一台 Agent
// Server 也能继续会话" work.
//
// Best-effort by design: any failure degrades to "not available locally", and
// the caller reports the sid as missing (the run continues with a fresh
// session instead of failing outright).
func (h *WizardHandler) ensureSessionAvailableLocally(ctx context.Context, job *store.Job, reqRow *model.Requirement, wantSIDs []string, currentServerID string) {
	if h.agentSvrSvc == nil || reqRow == nil || reqRow.SessionServerID == "" {
		return
	}
	if reqRow.SessionServerID == currentServerID {
		// The transcript already lives on the server we are about to run on —
		// the remote CLI resumes it in place, no local copy needed.
		return
	}
	candidateDirs, slugErr := h.claudeProjectsSlugDir(reqRow)
	if slugErr != nil {
		log.Printf("[session-sync] %s: local slug lookup failed: %v", reqRow.ID, slugErr)
		candidateDirs = nil
	}
	var missing []string
	for _, sid := range wantSIDs {
		if sid == "" {
			continue
		}
		if _, ok := localSessionFile(candidateDirs, sid); ok {
			continue
		}
		missing = append(missing, sid)
	}
	if len(missing) == 0 {
		return
	}
	srv, plain, credErr := h.agentSvrSvc.GetWithCredential(reqRow.SessionServerID)
	if credErr != nil {
		log.Printf("[session-sync] %s: session server credential load failed (server=%s): %v", reqRow.ID, reqRow.SessionServerID, credErr)
		if job != nil {
			job.Append(store.LogLine{Type: "message", Content: "⚠️ 会话 " + strings.Join(missing, ", ") + " 只存在于 Agent Server 上，但读取该服务器凭据失败，无法回源。"})
		}
		return
	}
	// The pull-back must survive the job's ctx going away — it is the only
	// chance to rescue the conversation.
	pctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 90*time.Second)
	defer cancel()
	oldClient, dialErr := agentServerDialer(pctx, srv, plain)
	if dialErr != nil {
		log.Printf("[session-sync] %s: session server dial failed (server=%s): %v", reqRow.ID, srv.ID, dialErr)
		if job != nil {
			job.Append(store.LogLine{Type: "message", Content: "⚠️ 会话 " + strings.Join(missing, ", ") + " 只存在于 Agent Server「" + srv.Name + "」上，但该服务器当前不可达，无法回源。"})
		}
		return
	}
	// Where does the OLD server keep the transcript? Same layout as the
	// current one: <work root>/<projectID>/<reqID>.
	oldWt := agentWorktreeRootFor(srv) + "/" + reqRow.ProjectID + "/" + reqRow.ID
	oldComputed := "~/.claude/projects/" + util.EncodeClaudeSlug(oldWt)
	if expanded, eerr := oldClient.ExpandHome(oldComputed); eerr == nil {
		oldComputed = expanded
	}
	choice := h.resolveRemoteSessionDir(pctx, oldClient, oldWt, missing[0], oldComputed)
	targets, tErr := h.sessionDownTargets(reqRow)
	if tErr != nil || len(targets) == 0 {
		log.Printf("[session-sync] %s: no local target dir for the pulled-back session: %v", reqRow.ID, tErr)
		return
	}
	target := targets[0]
	for _, sid := range missing {
		localFile := filepath.Join(target, sid+".jsonl")
		if dlErr := oldClient.DownloadFileMapped(choice.dir+"/"+sid+".jsonl", localFile); dlErr != nil {
			log.Printf("[session-sync] %s: pull-back of %s from server %s failed: %v", reqRow.ID, sid, srv.ID, dlErr)
			if job != nil {
				job.Append(store.LogLine{Type: "message", Content: "⚠️ 会话 " + sid + " 只存在于 Agent Server「" + srv.Name + "」上，回源失败：" + dlErr.Error()})
			}
			continue
		}
		if job != nil {
			job.Append(store.LogLine{Type: "message", Content: "↩️ 从 Agent Server「" + srv.Name + "」回源会话 " + sid + ".jsonl"})
		}
	}
}

// humanSize renders a byte count as a compact human-readable string
// (B / KB / MB), used only for the per-session sync detail lines.
func humanSize(n int64) string {
	switch {
	case n >= 1<<20:
		return fmt.Sprintf("%.1f MB", float64(n)/(1<<20))
	case n >= 1<<10:
		return fmt.Sprintf("%.1f KB", float64(n)/(1<<10))
	default:
		return fmt.Sprintf("%d B", n)
	}
}

// findSessionJsonlFallback scans <claude-home>/projects/*/<sid>.jsonl once and
// returns the path of the most-recently-modified hit. Used as a last-resort
// recovery when the candidate list derived from project metadata
// (claudeProjectsSlugDir) misses the cwd-encoded slug the analyst actually
// used — e.g. analyst ran in a subdir / workspace symlink / drifted project
// path that the upstream probe list doesn't enumerate.
//
// Returns ("", false) when sid is empty or the projects directory cannot be
// read or contains no matching jsonl.
//
// Why mtime-based preference: multiple hits are rare but possible when a
// project was renamed or a worktree recycled. The freshest file is
// overwhelmingly likely to be the right one (the most recent analyst turn),
// and the remote CLI is the ultimate arbiter — even if we pick wrong, the
// user can recover in the next turn.
//
// Why not error-out: this is best-effort. An unreadable projects dir should
// not abort the up-sync; the caller treats a miss the same as any other miss.
func findSessionJsonlFallback(sid string) (string, bool) {
	if sid == "" {
		return "", false
	}
	root := filepath.Join(claudeSessionHome(), "projects")
	entries, err := os.ReadDir(root)
	if err != nil {
		return "", false
	}
	var bestPath string
	var bestMtime time.Time
	for _, e := range entries {
		if !e.IsDir() {
			continue
		}
		candidate := filepath.Join(root, e.Name(), sid+".jsonl")
		fi, statErr := os.Stat(candidate)
		if statErr != nil {
			continue
		}
		if bestPath == "" || fi.ModTime().After(bestMtime) {
			bestPath = candidate
			bestMtime = fi.ModTime()
		}
	}
	return bestPath, bestPath != ""
}

// syncRequirementSessionsUp uploads the requirement-relevant <sid>.jsonl
// files (wantSIDs) to the remote session dirs, printing a per-file detail line
// so the user can see exactly which sessions were synced.
//
// candidateDirs is an ORDERED list of plausible local session directories
// (typically the worktree slug first, then the project-root slug). For EACH
// sid we probe the candidates in order and upload the first hit. This handles
// the cross-stage split where the analyst's session jsonl lives under the
// worktree slug while the designer's / coder's jsonl lives under the
// project-root slug — the previous single-slugDir version silently skipped
// every sid whose jsonl wasn't in the cache-hit directory and surfaced as
// "0 files uploaded → remote missing" downstream.
//
// remoteDirs is the list of remote directories to push into: the computed
// slug dir of the remote cwd, plus — when the session-dir discovery found
// the transcript somewhere else — that other dir as well. Pushing to both
// makes the remote CLI's --resume work whether it looks the session up in
// its own cwd-slug or scans the projects tree.
//
// Returns:
//
//	synced      — number of jsonl files actually uploaded.
//	missingSIDs — sids whose <sid>.jsonl was NOT found in ANY candidate dir;
//	              the caller should classify this as "local" missing and
//	              surface the ids in the user-facing error.
//	err         — non-nil only when Mkdirp / PutFile itself failed (network,
//	              permission, etc.); the caller should classify this as
//	              "sync-failed".
//
// wantSIDs empty and candidateDirs empty are defensive paths — production
// callers guard against them upstream, but if we somehow get here we still
// return a structured result instead of swallowing the situation.
func (h *WizardHandler) syncRequirementSessionsUp(client *gossh.Client, job *store.Job, candidateDirs []string, remoteDirs []string, wantSIDs []string) (synced int, missingSIDs []string, err error) {
	if len(wantSIDs) == 0 {
		job.Append(store.LogLine{Type: "message", Content: "ℹ️ 未记录需求会话 ID，跳过会话上行（远端将以新会话启动，无需同步整个项目会话目录）"})
		return 0, nil, nil
	}
	if len(candidateDirs) == 0 {
		// Defensive: caller should have short-circuited, but if we got
		// here every non-empty sid is locally missing.
		for _, sid := range wantSIDs {
			if sid == "" {
				continue
			}
			missingSIDs = append(missingSIDs, sid)
		}
		if len(missingSIDs) > 0 {
			job.Append(store.LogLine{Type: "message", Content: "⚠️ 本地无任何候选 slug 目录，全部 sid 视为缺失: " + strings.Join(missingSIDs, ", ")})
		}
		return 0, missingSIDs, nil
	}
	if len(remoteDirs) == 0 {
		return 0, nil, errors.New("ssh: no remote session directory to upload to")
	}
	for _, remoteDir := range remoteDirs {
		if merr := client.Mkdirp(remoteDir); merr != nil {
			return 0, nil, merr
		}
	}
	for _, sid := range wantSIDs {
		if sid == "" {
			continue
		}
		var (
			localPath string
			fi        os.FileInfo
		)
		for _, dir := range candidateDirs {
			candidate := filepath.Join(dir, sid+".jsonl")
			statFi, statErr := os.Stat(candidate)
			if statErr != nil {
				continue
			}
			localPath = candidate
			fi = statFi
			break
		}
		if localPath == "" {
			// Fallback: scan ALL claude project dirs for this sid. Catches
			// cases where the candidate list missed the cwd-encoded slug the
			// CLI actually used (e.g. analyst ran in a subdir / workspace
			// symlink / drifted project path). Pick the most-recently-
			// modified file when multiple exist so the user gets the
			// freshest conversation history.
			if fb, ok := findSessionJsonlFallback(sid); ok {
				localPath = fb
				// best-effort: try to grab the FileInfo for the size log
				// below; if Stat fails (race / cleanup) just skip the size
				// annotation but still upload the file.
				if statFi, statErr := os.Stat(fb); statErr == nil {
					fi = statFi
				}
				job.Append(store.LogLine{Type: "message", Content: "  • " + sid + ".jsonl 在标准候选之外命中（fallback 全表扫描）"})
			}
		}
		if localPath == "" {
			job.Append(store.LogLine{Type: "message", Content: "  • 跳过 " + sid + ".jsonl（本地 " + strconv.Itoa(len(candidateDirs)) + " 个候选 slug 目录均无，已做全表扫描仍无）"})
			missingSIDs = append(missingSIDs, sid)
			continue
		}
		uploaded := false
		for _, remoteDir := range remoteDirs {
			if perr := client.PutFile(localPath, remoteDir+"/"+sid+".jsonl", 0644); perr != nil {
				return synced, missingSIDs, perr
			}
			uploaded = true
		}
		if !uploaded {
			continue
		}
		synced++
		job.Append(store.LogLine{Type: "message", Content: "  • " + sid + ".jsonl (" + humanSize(fi.Size()) + ")"})
	}
	if synced == 0 {
		job.Append(store.LogLine{Type: "message", Content: "⚠️ 未找到任何需求相关会话文件，将无 resume 启动新会话"})
	} else {
		job.Append(store.LogLine{Type: "message", Content: "✅ 已同步 " + fmtInt(synced) + " 个需求相关会话历史"})
	}
	return synced, missingSIDs, nil
}

// workerRunBody is the JSON body sent to nova-agent-worker's POST /v1/run.
// It mirrors the worker's buildRunRequest helper (see agent-worker/server.mjs):
// every field here corresponds to one CLI flag the worker assembles. Keeping
// the shape on the Go side means wire-format changes require only one update.
//
// Why a typed struct (instead of `map[string]any`): the worker validates
// required fields at startup, and unknown fields would be silently dropped.
// A struct makes typos like `OverrideSettingSoures` a compile error rather
// than a "worker returns 400 with no detail" at runtime.
type workerRunBody struct {
	WorkDir string `json:"workDir"`
	Prompt  string `json:"prompt"`
	Model   string `json:"model,omitempty"`
	// Effort is the reasoning-effort tier the worker turns into the CLI's
	// `--effort <level>` flag. omitempty keeps the field off the wire for
	// callers that don't set one, so their request bodies stay byte-identical
	// to the pre-field shape.
	Effort         string `json:"effort,omitempty"`
	SystemPrompt   string `json:"systemPrompt,omitempty"`
	SessionID      string `json:"sessionId,omitempty"`
	Resume         bool   `json:"resume,omitempty"`
	Fork           bool   `json:"fork,omitempty"`
	ForkSessionID  string `json:"forkSessionId,omitempty"`
	PermissionMode string `json:"permissionMode,omitempty"`
	// AddDirs are the directories the remote claude session is granted read
	// access to — the worker turns them into the CLI's variadic
	// `--add-dir <dir>...` flag (always last in argv). omitempty keeps the
	// field off the wire for callers that grant nothing, so their request
	// bodies stay byte-identical to the pre-field shape.
	//
	// The paths resolve on the agent host. See remoteRunInput.AddDirs.
	AddDirs         []string          `json:"addDirs,omitempty"`
	Env             map[string]string `json:"env,omitempty"`
	AllowedTools    []string          `json:"allowedTools,omitempty"`
	DisallowedTools []string          `json:"disallowedTools,omitempty"`
	// ClaudeConfigID records which claude_configs row was used to source the
	// auth token + base URL carried in Env. The worker mirrors it into the
	// inline --settings JSON's "env" block as ANTHROPIC_MODEL so the CLI's
	// own env precedence can't be shadowed by a stale project / local
	// settings file. Empty when the global active config was used.
	ClaudeConfigID string `json:"claudeConfigId,omitempty"`
	// OverrideSettingSources is the legacy "drop the user source" flag —
	// when true, the worker invokes claude with --setting-sources project,local.
	// Kept for callers that still want project-level hooks etc.
	OverrideSettingSources bool `json:"overrideSettingSources,omitempty"`
	// IgnoreLocalSettings, when true, is the strict "drop EVERY settings
	// source" flag — the worker invokes claude with --setting-sources ""
	// so the platform's claude_configs row (delivered via `env`) is the
	// only source of ANTHROPIC_AUTH_TOKEN / ANTHROPIC_BASE_URL / model
	// pinning. The remote Agent-server path always sets this true: the
	// install script seeds ~/.claude/settings.json with a placeholder
	// token, and any stale value there would silently shadow the active row.
	IgnoreLocalSettings bool `json:"ignoreLocalSettings,omitempty"`
	// ClaudeBin / ExtraPaths pin where the worker should look for the claude
	// CLI, mirrored from agent_servers.claude_bin / .extra_paths (refreshed by
	// every Check via captureInstallRuntimeFacts).
	//
	// They exist because the worker process's PATH is frozen at process start
	// — baked into the systemd unit / launchd plist / nohup env line by the
	// install flow — so a claude installed somewhere that PATH doesn't cover
	// (classically ~/.nvm/versions/node/<ver>/bin, visible only to a shell
	// that sourced nvm.sh) makes every run die with `spawn claude ENOENT`
	// while the settings UI happily shows the detected runtime paths. Sending
	// the absolute path per request closes that gap without needing a worker
	// restart; the worker falls back to PATH lookup when the value is empty
	// or no longer executable (e.g. after an nvm node upgrade).
	//
	// ExtraPaths is ":"-separated here; agent_servers.extra_paths is
	// newline-separated (it mirrors the on-disk ~/.novaworkbench/extra-paths).
	ClaudeBin  string `json:"claudeBin,omitempty"`
	ExtraPaths string `json:"extraPaths,omitempty"`
	// ClaudeMdDir is the directory holding the materialized managed
	// project-level CLAUDE.md. The worker turns it into a `--add-dir` entry
	// AND sets CLAUDE_CODE_ADDITIONAL_DIRECTORIES_CLAUDE_MD=1, which is what
	// makes the CLI load <dir>/CLAUDE.md as project memory (measured — see
	// internal/llm/claude_md_settings.go).
	//
	// The path resolves on the AGENT HOST: the Go side materializes the
	// managed copy there and points at it.
	ClaudeMdDir string `json:"claudeMdDir,omitempty"`
	// ClaudeMdExcludes are absolute paths of instruction files the remote
	// CLI must NOT load, so the managed copy is the project's only
	// convention document. The paths resolve on the agent host.
	ClaudeMdExcludes []string `json:"claudeMdExcludes,omitempty"`
}

// workerRepairMu serializes repairWorkerPATH per agent server. Concurrent
// sub-tasks can target the same host (subtask.concurrency is per-project, so
// two projects can dispatch at once), and two goroutines restarting the same
// worker would race each other's pkill. Keyed by server id; entries are never
// evicted, which is fine — one mutex per configured agent server.
var workerRepairMu sync.Map // serverID -> *sync.Mutex

// ensureRemoteWorkerReady probes GET /v1/health before a run and repairs the
// two states in which the worker is up but cannot actually execute anything:
// it is running code too old to understand the per-request claudeBin pin, or
// its frozen PATH cannot resolve claude.
//
// The previous direct-CLI path had a `command -v claude` probe that surfaced
// ENOENT up front; this is its worker equivalent. An unreachable worker is
// fatal (nothing can run), but a worker that is up and merely can't resolve
// claude on its own PATH is NOT — provided it is new enough to honour the
// claudeBin field in the run body, which bypasses its PATH entirely.
//
// That proviso is the whole reason the version check happens here and not only
// in Check. A pre-0.4.0 worker silently drops claudeBin, so the job log shows
// NovaWorkbench announcing "改为按已记录的绝对路径执行 /home/.../bin/claude"
// and the very next line is still `spawn claude ENOENT` — the fix looks
// applied and isn't. Check does report the version mismatch, but only as
// "请重新点「安装依赖」", so until someone reads that and clicks, every run on
// the host fails identically. Hot-swapping server.mjs here (one SFTP write +
// a restart, see upgradeWorkerCode) makes the host self-heal on the path that
// actually notices the problem.
//
// Restarting mid-flight is safe precisely because of the entry condition: a
// worker that can neither resolve claude nor honour the pin is already failing
// every request it is serving, so there is no healthy work to interrupt.
func ensureRemoteWorkerReady(ctx context.Context, client *gossh.Client, srv *model.AgentServer, job *store.Job) error {
	const workerAddr = "127.0.0.1:7000"
	health, err := probeWorkerHealth(ctx, client)
	if err != nil {
		return errors.New("无法连接 nova-agent-worker（" + workerAddr +
			"）。请在「设置 → Agent 服务器」对该服务器点「安装依赖」后再试。详细: " + err.Error())
	}
	hints := runtimeHintsFor(srv)
	wantRoot := hints.WorktreeRoot
	pinned := strings.HasPrefix(hints.ClaudeBin, "/")
	// Nothing to do when the worker can find claude by itself AND is current.
	// A stale-but-working worker is deliberately left alone: upgrading it would
	// buy nothing for this run and would interrupt any other run in flight on
	// the same host. Check is where that host gets brought forward.
	if health.ClaudeResolvable() && !workerCodeStale(health) && !workerRootStale(health, wantRoot) {
		return nil
	}
	// Current worker + a recorded absolute path: the pin already covers this
	// run. Returning straight away keeps us from paying the ~18s restart dance
	// before every single run on a host whose PATH we cannot fix (claude
	// installed somewhere no login-shell-free environment will ever see).
	if pinned && !workerCodeStale(health) && !workerRootStale(health, wantRoot) {
		job.Append(store.LogLine{Type: "message", Content: "ℹ️ worker 自身 PATH 找不到 claude，本次按已记录的绝对路径执行: " + hints.ClaudeBin})
		return nil
	}

	serverID := ""
	if srv != nil {
		serverID = srv.ID
	}
	muAny, _ := workerRepairMu.LoadOrStore(serverID, &sync.Mutex{})
	mu := muAny.(*sync.Mutex)
	mu.Lock()
	defer mu.Unlock()

	// Re-probe under the lock: a concurrent run may have just fixed it.
	if h, perr := probeWorkerHealth(ctx, client); perr == nil {
		health = h
		if !workerCodeStale(h) && !workerRootStale(h, wantRoot) && (h.ClaudeResolvable() || pinned) {
			return nil
		}
	}

	var homeBuf strings.Builder
	_, _ = client.Exec(ctx, "echo $HOME", "", nil, &homeBuf, nil)
	homeDir := strings.TrimSpace(homeBuf.String())
	if homeDir == "" {
		homeDir = "/root"
	}

	// Work root drifted (changed in 设置 → Agent 服务器, or the worker predates
	// the field): relaunch with the current NOVA_AGENT_WORKTREE_ROOT so the
	// worker's workDir scope check matches the paths this run will use. Done
	// before the version branch because the upgrade path relaunches too.
	if !workerCodeStale(health) && workerRootStale(health, wantRoot) {
		want := wantRoot
		job.Append(store.LogLine{Type: "message", Content: "⚠ worker 工作根目录 " + workerVersionDisplay(health.WorktreeRoot) +
			" 与该服务器配置 " + want + " 不一致，正在同步并重启 worker..."})
		workerPATH := workerLaunchPATH(ctx, client, homeDir, hints)
		synced, serr := restartWorkerAndWait(ctx, client, homeDir, workerPATH, want,
			func(h workerHealth) bool { return !workerRootStale(h, want) },
			errors.New("worker 工作根目录仍未更新"))
		if serr != nil {
			return errors.New("同步 worker 工作根目录失败，请在「设置 → Agent 服务器」点「安装依赖」后再试。详细: " + serr.Error())
		}
		health = synced
		job.Append(store.LogLine{Type: "message", Content: "✓ worker 工作根目录已同步为 " + want})
		if health.ClaudeResolvable() || pinned {
			return nil
		}
	}

	// Stale code first: an old worker ignores claudeBin, so no amount of PATH
	// repair makes the pin work, and the upgrade restart doubles as the PATH
	// repair (upgradeWorkerCode relaunches with the same freshly-composed PATH).
	if workerCodeStale(health) {
		job.Append(store.LogLine{Type: "message", Content: "⚠ worker 版本 " + workerVersionDisplay(health.WorkerVersion) +
			" 过旧（不认识下发的 claude 绝对路径），正在热升级到 " + agentWorkerVersion + "..."})
		if upgraded, uerr := upgradeWorkerCode(ctx, client, homeDir, hints); uerr == nil {
			health = upgraded
			job.Append(store.LogLine{Type: "message", Content: "✓ worker 已热升级到 " + upgraded.WorkerVersion})
			if upgraded.ClaudeResolvable() {
				job.Append(store.LogLine{Type: "message", Content: "✓ 重启后 worker 自身已能解析 claude " + upgraded.ClaudeVersion})
				return nil
			}
			if pinned {
				job.Append(store.LogLine{Type: "message", Content: "ℹ️ worker 自身 PATH 仍找不到 claude，本次按已记录的绝对路径执行: " + hints.ClaudeBin})
				return nil
			}
		} else {
			job.Append(store.LogLine{Type: "message", Content: "⚠ worker 热升级失败(" + uerr.Error() + ")，继续尝试修复 PATH"})
		}
	}

	job.Append(store.LogLine{Type: "message", Content: "⚠ worker 进程自身找不到 claude（其 PATH 在启动时已冻结），尝试用新 PATH 重启..."})
	if repaired, rerr := repairWorkerPATH(ctx, client, homeDir, hints); rerr == nil {
		job.Append(store.LogLine{Type: "message", Content: "✓ worker 已用新 PATH 重启，claude " + repaired.ClaudeVersion})
		return nil
	} else if pinned && !workerCodeStale(health) {
		job.Append(store.LogLine{Type: "message", Content: "⚠ worker PATH 修复失败(" + rerr.Error() + ")，改为按已记录的绝对路径执行: " + hints.ClaudeBin})
		return nil
	} else if pinned {
		// Pinned but the worker is still too old to honour the pin — say so
		// instead of promising a path the worker will drop on the floor.
		return errors.New("nova-agent-worker 版本为 " + workerVersionDisplay(health.WorkerVersion) +
			"，不支持按绝对路径执行，且自动热升级与 PATH 修复均失败。请在「设置 → Agent 服务器」点「安装依赖」后再试。详细: " + rerr.Error())
	} else {
		return errors.New("nova-agent-worker 找不到 claude，且未记录 claude 绝对路径。请在「设置 → Agent 服务器」点「安装依赖」后再试。详细: " + rerr.Error())
	}
}

// workerCodeStale reports whether the deployed worker predates this binary's
// agentWorkerVersion (an empty version means a worker old enough not to report
// one at all). Stale workers silently ignore run-body fields they don't know,
// so this gates every decision that depends on one being honoured.
// workerRootStale reports whether the worker was launched with a work root
// other than the one resolved for its server (empty = old worker predating
// the field). want comes from runtimeHintsFor(srv).WorktreeRoot.
func workerRootStale(h workerHealth, want string) bool {
	return h.WorktreeRoot != want
}

func workerCodeStale(h workerHealth) bool {
	return h.WorkerVersion != agentWorkerVersion
}

// workerRunRequest builds the POST body for /v1/run from the NovaWorkbench
// shape (llm.StreamOpts). The env map is parsed from envPairs (each entry
// is "KEY=VALUE"); the worker hands this map to the claude subprocess's
// process env, so we don't need to strip the ANTHROPIC_* keys — the worker
// passes the map straight to the child.
//
// systemPrompt is forwarded verbatim from opts. The architect path DOES set
// it (remoteRunInput.SystemPrompt): it carries the architect persona + the
// attachment manifest, exactly the string the local path hands to
// llm.StreamOpts.SystemPrompt, so local and remote plan-mode runs behave
// identically. It is empty when the 「设计者上下文」toggle is off — the worker
// then emits no --append-system-prompt at all and the remote claude falls
// back to its own default system prompt (which carries the plan-mode
// instructions). The coding path leaves it empty (that persona rides inside
// the -p payload). The wiki path also sets it, and in plan mode the worker
// appends it via --append-system-prompt rather than replacing the CLI's
// plan-mode instructions.
//
// disallowedTools is likewise forwarded verbatim; nil (architect / coding)
// is omitempty-dropped, so only the wiki path actually puts a
// --disallowedTools flag on the remote claude command line.
//
// The PermissionMode field is forwarded verbatim: "plan" → worker emits
// --permission-mode plan (architect stage), "" → worker emits
// --dangerously-skip-permissions (dev stage). See agent-worker/server.mjs
// buildRunRequest / buildClaudeArgs.
//
// This helper depends only on opts (not on a stage-specific input struct)
// so both runRemoteCoding and prepareRemoteAgentRun can call it without
// each needing to project their input into a different shape.
//
// srv supplies the per-server runtime paths (claude_bin / extra_paths) and
// may be nil — in that case both fields stay empty and, being omitempty,
// never reach the wire, so the worker behaves exactly as it did before.
func workerRunRequest(opts llm.StreamOpts, envPairs []string, srv *model.AgentServer) workerRunBody {
	envMap := make(map[string]string, len(envPairs))
	for _, kv := range envPairs {
		eq := strings.IndexByte(kv, '=')
		if eq <= 0 {
			continue
		}
		envMap[kv[:eq]] = kv[eq+1:]
	}
	override := false
	if opts.OverrideSettingSources != nil {
		override = *opts.OverrideSettingSources
	}
	var claudeBin, extraPaths string
	if srv != nil {
		claudeBin = strings.TrimSpace(srv.ClaudeBin)
		extraPaths = strings.Join(splitExtraPathLines(srv.ExtraPaths), ":")
	}
	return workerRunBody{
		WorkDir:       opts.WorkDir,
		Prompt:        opts.Prompt,
		Model:         opts.Model,
		Effort:        opts.Effort,
		SystemPrompt:  opts.SystemPrompt,
		SessionID:     opts.SessionID,
		Resume:        opts.Resume,
		Fork:          opts.Fork,
		ForkSessionID: opts.ForkSessionID,
		// Tool denylist. omitempty keeps it off the wire for the architect /
		// coding callers (which pass nil), so their request bodies are
		// byte-identical to the pre-field shape. The wiki caller relies on
		// this reaching the worker — see remoteRunInput.DisallowedTools.
		DisallowedTools: opts.DisallowedTools,
		PermissionMode:  opts.PermissionMode,
		AddDirs:         opts.AddDirs,
		Env:             envMap,
		// Pass the config id so the worker can mirror ANTHROPIC_MODEL into
		// the inline --settings JSON (the worker's buildSettingsArg already
		// does this for opts.model; claudeConfigId is informational today but
		// keeps the wire format ready for future per-config settings tweaks).
		ClaudeConfigID:         opts.ClaudeConfigID,
		OverrideSettingSources: override,
		// Always drop local settings on the remote Agent-server path. The
		// wizard remote-coding call site passes OverrideSettingSources=true
		// (kept for backward compat with the legacy "drop user source"
		// semantics) and now also gets IgnoreLocalSettings=true so the
		// worker invokes claude with --setting-sources "" (load NO
		// settings files). The platform env passed via `env` above is the
		// sole source of auth / base URL / model pinning.
		IgnoreLocalSettings: true,
		// Where to find claude on this particular agent host. See the field
		// comments on workerRunBody for why the worker can't be trusted to
		// work this out from its own PATH.
		ClaudeBin:  claudeBin,
		ExtraPaths: extraPaths,
		// The managed project CLAUDE.md travels through the CLI's own
		// project-memory channel, not through the prompt text. The worker
		// grants the directory and enables the "CLAUDE.md dirs" env var.
		ClaudeMdDir:      opts.ClaudeMdDir,
		ClaudeMdExcludes: opts.ClaudeMdExcludes,
	}
}

// shellQuoteSingle mirrors the local ssh client's quoting: single-quoted
// strings with embedded single quotes escaped via close-quote / escape /
// open-quote. Empty strings become ”.
func shellQuoteSingle(s string) string {
	return "'" + strings.ReplaceAll(s, "'", `'\''`) + "'"
}

// buildRemoteSyncScript generates the bash body that the Agent-server side
// runs after a successful `git clone` / on an existing scratch repo. It
// covers the four steps the design-and-coding share:
//
//  1. Auto-correct HEAD onto baseBranch — the scratch clone is owned by
//     nova (the user never edits /tmp/nova-agent/<proj>/base), and the
//     upstream default branch may not equal projects.default_branch (e.g.
//     repo's default is main but the project pins develop), so a detached
//     HEAD or stale checked-out branch is reset rather than rejected.
//  2. Hard reset + clean so any half-finished state from the previous run
//     can't poison this one (safe because the directory is scratch).
//  3. (origin path only) Fetch origin/<base> under GIT_TERMINAL_PROMPT=0
//     with a timeout prefix when the host has coreutils `timeout` (Linux)
//     or `gtimeout` (macOS via brew); on hosts lacking both, fall back to
//     the SSH ctx's 35-minute ceiling and surface a one-line hint in the
//     log via stdout.
//  4. (origin path only) Fast-forward onto origin/<base>, then emit the
//     freshly-fetched tip SHA on its own NOVA_BASE_SHA= line for the Go
//     caller to parse.
//
// syncMode selects the transport:
//
//	""          → origin path: clone / fetch / ff-merge as above.
//	"local"     → bundle-over-SFTP path: the caller already pushed a
//	              git-bundle into the agent's repo, so we just emit the
//	              current HEAD as NOVA_BASE_SHA and let the bundle path
//	              hard-reset the worktree later. Skipping the fetch
//	              avoids hitting a non-reachable origin entirely.
//
// The function deliberately returns ONE shell string (envvars are inline
// only — no env the caller can manipulate from outside the file) so the
// remote has no choice but to execute exactly the steps above in order.
// Any failure aborts via `set -e` so the caller's exit-code check is
// unambiguous.
func buildRemoteSyncScript(baseRepo, baseBranch string, timeout time.Duration, syncMode string) string {
	seconds := int(timeout / time.Second)
	if seconds < 10 {
		seconds = 10
	}
	if seconds > 600 {
		seconds = 600
	}
	qRepo := shellQuoteSingle(baseRepo)
	qBranch := shellQuoteSingle(baseBranch)
	qSeconds := shellQuoteSingle(strconv.Itoa(seconds))
	qSync := shellQuoteSingle(syncMode)
	// `local` path: skip origin fetch entirely; the bundle has already
	// been pushed by the Go side and the worktree hard-reset happens in
	// the bundle Transport.PrepareRemote path. We just emit NOVA_BASE_SHA
	// from the current HEAD so the design-stage code_base_sha stamp still
	// gets a real value.
	if syncMode == "local" {
		return strings.Join([]string{
			"set -e",
			"export NOVA_SYNC_MODE=" + qSync,
			"cd " + qRepo,
			"echo \"[nova-agent] sync_mode=local：跳过 origin fetch，由 bundle over SFTP 驱动 scratch\"",
			// Ensure HEAD points at baseBranch (scratch dir assumption B) so
			// the SHA we emit is meaningful.
			"cur=$(git rev-parse --abbrev-ref HEAD 2>/dev/null || echo HEAD)",
			"if [ \"$cur\" != " + qBranch + " ]; then git checkout " + qBranch + " >/dev/null 2>&1 || true; fi",
			"echo \"NOVA_BASE_SHA=$(git rev-parse HEAD)\"",
		}, "\n")
	}
	return strings.Join([]string{
		"set -e",
		"export NOVA_SYNC_MODE=" + qSync,
		"cd " + qRepo,
		// Auto-correct HEAD onto baseBranch (assume B: scratch dir, never user's).
		"cur=$(git rev-parse --abbrev-ref HEAD 2>/dev/null || echo HEAD)",
		"if [ \"$cur\" != " + qBranch + " ]; then git checkout " + qBranch + " >/dev/null 2>&1 || true; fi",
		"git reset --hard >/dev/null 2>&1 || true",
		"git clean -fd >/dev/null 2>&1 || true",
		// Pick the first available timeout binary; fall back to no-prefix
		// (SSH ctx 35min ceiling) on hosts with neither.
		"if command -v timeout >/dev/null 2>&1; then TIMEOUT_BIN=timeout",
		"elif command -v gtimeout >/dev/null 2>&1; then TIMEOUT_BIN=gtimeout",
		"else echo \"[nova-agent] 未检测到 timeout/gtimeout，由 SSH ctx 兜底\"; TIMEOUT_BIN=",
		"fi",
		// Fetch + ff in two commands so the merge failure (if any) is
		// distinguishable in the stderr tail from a fetch failure.
		"if [ -n \"$TIMEOUT_BIN\" ]; then \"$TIMEOUT_BIN\" " + qSeconds + " env GIT_TERMINAL_PROMPT=0 git fetch origin " + qBranch + "; else env GIT_TERMINAL_PROMPT=0 git fetch origin " + qBranch + "; fi",
		"git merge --ff-only origin/" + qBranch,
		// Surface the freshly-fetched tip SHA on its own line so the Go
		// caller can parse it without scraping git porcelain.
		"echo \"NOVA_BASE_SHA=$(git rev-parse origin/" + qBranch + ")\"",
	}, "\n")
}

// parseBaseSHAFromRemoteSyncOutput scans the stdout/stderr-merged output of
// the remote sync script for the NOVA_BASE_SHA= marker line and returns the
// 40-hex SHA. Returns "" when the marker is missing or malformed — callers
// log a hint but do NOT fail the run (a missing marker just means the script
// reached its echo step but git could not resolve origin/<base> for some
// reason; the fast-forward already aborted upstream of this point via
// `set -e` if that was the case).
func parseBaseSHAFromRemoteSyncOutput(out string) string {
	for _, line := range strings.Split(out, "\n") {
		line = strings.TrimSpace(line)
		if !strings.HasPrefix(line, "NOVA_BASE_SHA=") {
			continue
		}
		sha := strings.TrimPrefix(line, "NOVA_BASE_SHA=")
		sha = strings.TrimSpace(sha)
		if len(sha) == 40 && isHexLower(sha) {
			return sha
		}
		return ""
	}
	return ""
}

// isHexLower reports whether s is exactly n lowercase hex characters.
func isHexLower(s string) bool {
	for _, r := range s {
		switch {
		case r >= '0' && r <= '9':
		case r >= 'a' && r <= 'f':
		default:
			return false
		}
	}
	return true
}

// redactOriginForLog strips userinfo (the embedded token) from the origin
// URL before showing it in the job log — same helper exists in
// service/project.go but we keep a local copy so the handler doesn't have to
// grow its dependency surface.
func redactOriginForLog(raw string) string {
	if i := strings.Index(raw, "@"); i > 0 {
		if j := strings.Index(raw[:i], "://"); j > 0 {
			return raw[:j+3] + "<redacted>@" + raw[i+1:]
		}
	}
	return raw
}

// fmtInt returns the decimal string for an int (kept as a tiny shim so
// the failure-path error messages read naturally without pulling in fmt
// solely for Sprintf("%d", x)).
func fmtInt(n int) string { return fmt.Sprintf("%d", n) }

// errString returns err.Error() or "" when err is nil.
func errString(err error) string {
	if err == nil {
		return ""
	}
	return " (" + err.Error() + ")"
}

// claudeSessionHome resolves the directory Claude CLI uses as its config
// home (where the projects/ subdir with session jsonls lives). Priority:
//
//  1. CLAUDE_CONFIG_DIR — what the local `claude` subprocess writes to when
//     we (or the docker-entrypoint script) have asked it to use a non-default
//     location. Highest priority because the CLI's actual write path is what
//     matters; the upload below must read from the same dir the CLI writes to.
//  2. NOVA_CLAUDE_HOME — historical NovaWorkbench override. Kept for
//     backward compatibility with deployments where CLAUDE_CONFIG_DIR is not
//     set (legacy env contract).
//  3. ~/.claude — the Claude CLI's built-in default. This is what the local
//     CLI uses today, since the backend has never set either env var.
//
// Returning an absolute path keeps the JSONL upload (Step 3 of
// runRemoteCoding) pointing at the dir the CLI actually wrote to — without
// this alignment, SFTP SyncDirUpMapped silently uploads 0 files and the
// remote `claude --resume <sid>` immediately fails with "No conversation
// found" / "源会话已失效" (the bug this helper was extracted to fix).
func claudeSessionHome() string {
	if v := os.Getenv("CLAUDE_CONFIG_DIR"); v != "" {
		return v
	}
	if v := os.Getenv("NOVA_CLAUDE_HOME"); v != "" {
		return v
	}
	home, _ := os.UserHomeDir()
	return filepath.Join(home, ".claude")
}

// deleteRemoteSubTaskSession best-effort removes a sub-task's Claude session
// JSONL from an Agent server. The remote worktree is deterministic
// (/tmp/nova-agent/<projectID>/<reqID>, see runRemoteCoding) and the CLI keys
// sessions under ~/.claude/projects/<slug>/<sid>.jsonl where slug is
// EncodeClaudeSlug(remoteWorktree). Any failure (missing credential, dial
// timeout, non-zero rm) is logged and swallowed — the DB row is deleted
// regardless (requirement: robustness over strictness).
//
// The `~` in the remote path is left UNQUOTED so the remote shell expands it;
// the slug and sid contain only [A-Za-z0-9-] (EncodeClaudeSlug + a UUID), so
// there is no shell-metacharacter injection risk and no quoting is needed.
func (h *WizardHandler) deleteRemoteSubTaskSession(req *model.Requirement, serverID, sid string) {
	if h.agentSvrSvc == nil || req == nil || serverID == "" || sid == "" {
		return
	}
	srv, plain, err := h.agentSvrSvc.GetWithCredential(serverID)
	if err != nil {
		log.Printf("[sub-task delete] remote cred load failed (server=%s): %v", serverID, err)
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	client, err := gossh.Dial(ctx, srv.Host, srv.Port, srv.Username, srv.AuthType, plain)
	if err != nil {
		log.Printf("[sub-task delete] remote dial failed (server=%s): %v", serverID, err)
		return
	}
	defer client.Close()
	remoteWt := agentWorktreeRootFor(srv) + "/" + req.ProjectID + "/" + req.ID
	remoteSlug := util.EncodeClaudeSlug(remoteWt)
	remotePath := "~/.claude/projects/" + remoteSlug + "/" + sid + ".jsonl"
	cmd := "rm -f " + remotePath
	if code, execErr := client.Exec(ctx, cmd, "rm-session", nil, io.Discard, nil); execErr != nil || code != 0 {
		log.Printf("[sub-task delete] remote rm failed (server=%s path=%s code=%d): %v",
			serverID, remotePath, code, execErr)
	}
}

// claudeProjectsSlugDir returns every plausible local Claude projects
// sub-directory for this requirement, ordered by likelihood. Each entry
// has been verified to exist on disk via os.Stat.
//
// Candidate order:
//  1. The persisted cache hit (proj.ClaudeProjectSlug) — usually the
//     project-root slug. Even when it does NOT contain the analyst
//     session file (analyst runs in the worktree, not the project root),
//     it is still kept as a candidate so the coding / coding-resume path
//     — which writes under the project root — keeps working.
//  2. The worktree slug (reqRow.WorktreePath), if non-empty and
//     WorktreePathMatches() agrees. This is where analyst-chat's
//     --session-id <UUID> actually wrote its jsonl.
//  3. The project-root slug re-derived via DiscoverAndCacheClaudeProjectSlug
//     (handles a stale cache where the cached slug no longer exists on
//     disk).
//
// Duplicates are dropped via the seen map. Sub-dirs that do not exist on
// disk are silently filtered out. Returning (nil, nil) means "no
// plausible local slug" — the caller treats this as SessionFileMissingSide
// = "local".
//
// The proj==nil branch is unchanged in spirit: it returns the single
// directory found by listing root, as a single-element slice, for
// backward compatibility with the legacy "first subdir" behaviour.
//
// The previous single-return implementation returned early on cache hit
// and never probed the worktree slug, so the analyst jsonl was missed and
// the up-sync uploaded 0 files — surfacing to the user as a misleading
// "远端 Agent Server 上未找到会话文件" error (req_6f40b34dd7329c98).
func (h *WizardHandler) claudeProjectsSlugDir(reqRow *model.Requirement) ([]string, error) {
	if reqRow == nil {
		return nil, fmt.Errorf("no requirement")
	}
	if h.projectSvc == nil {
		return nil, fmt.Errorf("projectSvc not wired")
	}
	root := filepath.Join(claudeSessionHome(), "projects")
	proj, err := h.projectSvc.Get(reqRow.ProjectID)
	if err != nil || proj == nil {
		// Project row missing (e.g. soft-deleted) — degrade to the
		// legacy "first subdir" behaviour so a misconfigured caller
		// still gets a best-effort path rather than nothing. The Agent
		// Server sync is best-effort anyway.
		entries, rerr := os.ReadDir(root)
		if rerr != nil {
			if os.IsNotExist(rerr) {
				return nil, nil
			}
			return nil, rerr
		}
		for _, e := range entries {
			if !e.IsDir() {
				continue
			}
			return []string{filepath.Join(root, e.Name())}, nil
		}
		return nil, nil
	}
	out := make([]string, 0, 3)
	seen := make(map[string]bool)
	push := func(slug string) {
		if slug == "" {
			return
		}
		full := filepath.Join(root, slug)
		if seen[full] {
			return
		}
		if _, statErr := os.Stat(full); statErr != nil {
			return
		}
		seen[full] = true
		out = append(out, full)
	}
	// 1) Cache hit — use the persisted slug verbatim (even if it does
	//    not carry the analyst session, coding/coding-resume writes
	//    here).
	push(proj.ClaudeProjectSlug)
	// Prefer the requirement's worktree path when present: coding actually
	// runs with cwd == worktree_path (a per-requirement git worktree under
	// ~/.novaworkbench/worktrees/<basename>/<reqID>), and the Claude CLI
	// derives its slug from THAT cwd, not from the project root. Without
	// this preference the wizard's project-local slug (root) and the CLI's
	// actual slug (worktree) diverge and SyncDirUpMapped uploads 0 files.
	//
	// Drift guard: skip the worktree probe when the persisted path doesn't
	// match WorktreePath(proj.LocalPath, reqID) — probing a foreign worktree
	// could upload a stale slug for an unrelated requirement's directory.
	probePaths := []string{}
	if reqRow.WorktreePath != "" {
		if matches, expected := WorktreePathMatches(reqRow.ID, reqRow.WorktreePath, proj.LocalPath); !matches {
			log.Printf("[sync-claude-slug] %s: drifted worktree_path %q (expected %q) — skipping worktree from probe list",
				reqRow.ID, reqRow.WorktreePath, expected)
		} else {
			probePaths = append(probePaths, reqRow.WorktreePath)
		}
	}
	probePaths = append(probePaths, proj.LocalPath)
	// 2) Cache miss / stale — scan and persist. We probe each candidate
	// path in priority order (worktree > project root) so the discovered
	// slug matches the cwd the CLI actually used. Failures are logged and
	// skipped — the candidate list will simply be shorter, which the
	// caller interprets as "fewer places to look" rather than a hard
	// error.
	for _, p := range probePaths {
		slug, derr := h.projectSvc.DiscoverAndCacheClaudeProjectSlug(proj.ID, p)
		if derr != nil {
			log.Printf("[sync-claude-slug] %s: DiscoverAndCacheClaudeProjectSlug(%q) failed: %v", reqRow.ID, p, derr)
			continue
		}
		if slug != "" {
			push(slug)
		}
	}
	if len(out) > 0 {
		log.Printf("[sync-claude-slug] %s: candidate slug dirs: %v", reqRow.ID, out)
	}
	return out, nil
}

// agentTimeout returns the maximum wall-clock duration the remote Agent
// Server SSE ctx may run. Defaults to 35m (the previous hard-coded value).
// Process-startup only: NOVA_AGENT_TIMEOUT is read from the process env on
// each call; changes require restarting nova. Deliberately decoupled from
// CLAUDE_TIMEOUT (which controls short LLM calls) and from
// setting.git_sync_timeout (KV-backed, dynamic, scopes only the git fetch step).
func agentTimeout() time.Duration {
	const defaultAgentTimeout = 35 * time.Minute
	raw := os.Getenv("NOVA_AGENT_TIMEOUT")
	if raw == "" {
		return defaultAgentTimeout
	}
	if d, err := time.ParseDuration(raw); err == nil && d > 0 {
		return d
	}
	return defaultAgentTimeout
}

// agentIdleTimeout is the rolling-window size: an Agent-server stream whose
// stdout goes idle for this duration has its rolling ctx cancelled. Long-
// running tool calls (npm install, go build, etc.) survive as long as they
// keep emitting stdout. Defaults to 30m; tunable via NOVA_AGENT_IDLE_TIMEOUT.
func agentIdleTimeout() time.Duration {
	const def = 30 * time.Minute
	raw := os.Getenv("NOVA_AGENT_IDLE_TIMEOUT")
	if d, err := time.ParseDuration(raw); err == nil && d > 0 {
		return d
	}
	return def
}

// agentMaxTotalTimeout is the absolute cap on an Agent-server run, layered
// on top of the rolling idle timer so a zombie worker never holds memory
// forever. Defaults to 8h; tunable via NOVA_AGENT_MAX_TOTAL_TIMEOUT.
func agentMaxTotalTimeout() time.Duration {
	const def = 8 * time.Hour
	raw := os.Getenv("NOVA_AGENT_MAX_TOTAL_TIMEOUT")
	if d, err := time.ParseDuration(raw); err == nil && d > 0 {
		return d
	}
	return def
}

// worktreeAddCmds returns the three worktree-creation strategies in order:
// branch off origin/<baseBranch>, branch off HEAD, attach an existing branch.
func worktreeAddCmds(baseRepo, wtPath, branch, baseBranch string) []string {
	pre := "cd " + shellQuoteSingle(baseRepo) + " && git worktree add "
	return []string{
		pre + "-b " + shellQuoteSingle(branch) + " " + shellQuoteSingle(wtPath) + " origin/" + shellQuoteSingle(baseBranch),
		pre + "-b " + shellQuoteSingle(branch) + " " + shellQuoteSingle(wtPath),
		pre + shellQuoteSingle(wtPath) + " " + shellQuoteSingle(branch),
	}
}
