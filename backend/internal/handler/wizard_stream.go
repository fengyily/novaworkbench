package handler

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	"github.com/novaworkbench/backend/internal/llm"
	"github.com/novaworkbench/backend/internal/service"
	"github.com/novaworkbench/backend/internal/store"
)

// Stall watchdog windows.
//
// defaultStallTimeout is applied to every runClaudeStream caller that doesn't
// pass an explicit override. It has to be long enough that a normal tool
// round-trip (Read/Grep/Bash) never trips it, but short enough that a proxy
// which silently drops the connection doesn't wedge the job for an unbounded
// time.
//
// Stages where Claude legitimately goes quiet for longer than this — notably
// start-coding / adjust-coding / continue-coding / sub-task / apply-doc, which
// may run `npm install`, `go build ./...`, or Write/Edit on large files —
// must pass codingStallTimeout via runClaudeStream's variadic argument.
//
// Do NOT raise defaultStallTimeout to cover them: that would mask genuinely
// hung proxies on every other stage.
const (
	defaultStallTimeout = 3 * time.Minute
	codingStallTimeout  = 20 * time.Minute
)

// resolveStallTimeout picks the effective stall watchdog window. Variadic
// override wins when present and positive; otherwise the package default.
// Centralized so tests can pin both branches without spinning up a real
// subprocess.
func resolveStallTimeout(override []time.Duration) time.Duration {
	if len(override) > 0 && override[0] > 0 {
		return override[0]
	}
	return defaultStallTimeout
}

// Kill reasons.
//
// runClaudeStream can terminate the claude subprocess from several places.
// Until now the only thing the caller saw was the resulting exit code, which
// made every early termination look identical: the Claude Code CLI installs
// `process.on("SIGTERM", … this.shutdown(143))`, so a SIGTERM shows up as a
// *normal* exit with code 143 — i.e. Go reports "exit status 143", not
// "signal: terminated". Any run whose stdout stream ended early was therefore
// reported as "Claude 异常退出: exit status 143", which blames the CLI for a
// kill *we* performed.
//
// These constants let the post-mortem name the actual cause.
const (
	// killReasonNone means "nobody killed it" — the CLI exited on its own.
	killReasonNone = ""
	// killReasonWatchdog means the stall watchdog fired (stream went silent).
	killReasonWatchdog = "watchdog"
	// killReasonGuard means the run was aborted by a safety guard.
	killReasonGuard = "guard"
	// killReasonTeardown means the stream ended without a result and we
	// terminated the (still-running) process group during cleanup.
	killReasonTeardown = "teardown"
	// killReasonHardTimeout means the sub-task's absolute wall-clock cap fired.
	killReasonHardTimeout = "hard-timeout"
	// killReasonIdleTimeout means the stage's activity-based idle window
	// fired: the run produced no stdout event for the whole window and the
	// stage ctx was cancelled. Distinct from killReasonWatchdog (the
	// handler's stall watchdog) because the two have different windows.
	killReasonIdleTimeout = "idle-timeout"
	// killReasonPostResult means WE killed the leftover process group AFTER
	// the CLI had already delivered its result event. The CLI may still hold
	// stdout open (the proxy kept the connection), so we terminate the group
	// to unblock cmd.Wait() — and the CLI's SIGTERM handler then exits with
	// 143. That exit code is entirely OURS; presenting it as "Claude 异常退出"
	// is exactly the lie this constant exists to prevent.
	killReasonPostResult = "post-result"
)

const (
	// streamExitGrace is how long we wait for the claude CLI to exit on its
	// own after the stdout stream ended without a result. Only after this
	// grace period do we terminate the process group ourselves — so the exit
	// code we report is the CLI's own truth whenever it managed to exit.
	streamExitGrace = 1500 * time.Millisecond
	// streamExitHardGrace is how long we wait after SIGTERM before forcing
	// the child down. The Claude CLI handles SIGTERM (it exits 143), but a
	// wedged child must never hang the caller.
	streamExitHardGrace = 5 * time.Second
)

// claudeStreamOpt tunes a single runClaudeStream call. Options replaced the
// old trailing `stallTimeoutOverride ...time.Duration` variadic so callers can
// also hand in their own kill-reason recorder (needed by the sub-task hard
// timeout, which terminates the child from outside runClaudeStream).
type claudeStreamOpt func(*claudeStreamCfg)

// claudeStreamCfg collects the effective options of one runClaudeStream call.
type claudeStreamCfg struct {
	// stallTimeoutOverride holds the requested stall (silence) windows; the
	// first one wins, matching resolveStallTimeout's historical contract.
	stallTimeoutOverride []time.Duration
	// killReason, when non-nil, is the recorder runClaudeStream must use so
	// an externally performed kill is attributed to its real cause.
	killReason *claudeKillReason
	// ctx, when non-nil, is the context the subprocess was started with. It
	// lets runClaudeStream tell "OUR deadline fired" apart from "the CLI
	// crashed on its own": a ctx cancelled by a deadline produces a SIGKILL
	// that looks exactly like an external kill, and without this the run
	// was reported as 终止原因=none — i.e. nobody was blamed for it.
	ctx context.Context
	// onStarted, when non-nil, is invoked right after the subprocess was
	// successfully started, with the child's pid.
	//
	// It exists so the caller can persist the child's OS identity BEFORE
	// the run begins: the sub-task runner writes it to sub_tasks.child_pid
	// so a restarted backend can find and kill the orphan (see
	// service.SubTaskService.ReapOrphanChildren). Without it, a backend
	// that dies mid-run leaves a claude child alive that keeps editing
	// the requirement's worktree long after the UI said "error".
	onStarted func(pid int)
}

// withStallTimeout overrides the per-stream stall (silence) window.
func withStallTimeout(d ...time.Duration) claudeStreamOpt {
	return func(c *claudeStreamCfg) {
		c.stallTimeoutOverride = append(c.stallTimeoutOverride, d...)
	}
}

// withKillReason hands the caller its own kill-reason recorder. The recorder
// is first-write-wins, so the caller's reason (e.g. "hard-timeout") is not
// overwritten by runClaudeStream's later teardown kill.
func withKillReason(k *claudeKillReason) claudeStreamOpt {
	return func(c *claudeStreamCfg) { c.killReason = k }
}

// withCtx records the context the subprocess runs under, so a deadline-driven
// kill is attributed to that deadline instead of to the CLI.
func withCtx(ctx context.Context) claudeStreamOpt {
	return func(c *claudeStreamCfg) { c.ctx = ctx }
}

// withOnStarted registers a callback invoked with the child's pid right
// after the subprocess starts. See claudeStreamCfg.onStarted.
func withOnStarted(fn func(pid int)) claudeStreamOpt {
	return func(c *claudeStreamCfg) { c.onStarted = fn }
}

// claudeKillReason records which code path terminated the claude subprocess.
// First write wins: the watchdog / guard / hard-timeout are all "real" causes
// and must not be overwritten by the later cleanup kill.
type claudeKillReason struct {
	mu sync.Mutex
	s  string
}

// set records the kill reason. The first non-empty reason sticks.
func (k *claudeKillReason) set(reason string) {
	if k == nil || reason == "" {
		return
	}
	k.mu.Lock()
	if k.s == "" {
		k.s = reason
	}
	k.mu.Unlock()
}

// get returns the recorded reason ("" when nobody killed the process).
func (k *claudeKillReason) get() string {
	if k == nil {
		return ""
	}
	k.mu.Lock()
	defer k.mu.Unlock()
	return k.s
}

// syncBuffer is a concurrency-safe bytes.Buffer.
//
// os/exec copies the child's stderr into cmd.Stderr from its own goroutine,
// while runClaudeStream's scan loop reads the same buffer from the caller's
// goroutine. A plain bytes.Buffer is not safe for concurrent use, so the
// stderr text we read for diagnostics was a data race.
type syncBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

// Write implements io.Writer for os/exec's stderr copy goroutine.
func (b *syncBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}

// String returns the captured stderr so far.
func (b *syncBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}

// stallErrorMessage formats the post-loop user-facing error. When the
// watchdog fired it returns a "stream went silent" message that names the
// effective window; otherwise it returns the legacy "Claude 异常退出: ..."
// string for non-zero exits.
func stallErrorMessage(wasStalled bool, stallTimeout time.Duration, exitErr error, stderrTrim string) string {
	if wasStalled {
		return fmt.Sprintf("Claude 流静默超过 %v，看门狗终止（请重试或检查网络/磁盘）", stallTimeout)
	}
	msg := "Claude 异常退出: " + exitErr.Error()
	if stderrTrim != "" {
		msg = "Claude 异常退出: " + stderrTrim
	}
	return msg
}

// terminationDiagnostics renders the one-line diagnostic that accompanies
// every abnormal termination. It is deliberately terse: it goes straight into
// the job log / sub-task artifact, where the user has to read it in a card.
//
// Field order is fixed so the line is greppable and diffable across runs.
//
// "事件数" is the TOTAL number of NDJSON events the CLI emitted, and
// "stream事件数" is the stream_event subset of it. They used to be the same
// field (the stream_event count under an "event count" label), which was
// another small lie: a run that produced four events and one stream_event
// reported "事件数=1". Both counters are now reported separately, matching
// the vocabulary the remote path already uses in its EOF summary.
func terminationDiagnostics(o claudeStreamOutcome, exitCode int, stderrTrim string) string {
	stderrPart := "(空)"
	if s := strings.TrimSpace(stderrTrim); s != "" {
		stderrPart = truncateStr(s, 500)
	}
	reasonPart := o.killReason
	if reasonPart == "" {
		reasonPart = "none"
	}
	// The result-event fields are APPENDED, never inserted: the existing
	// field order is greppable across runs and downstream log alerts key off
	// it. The two new fields answer the question the old line could not —
	// "did the CLI hand us a result at all, and did the model ever get
	// asked?" (结果子类型 / 模型轮次).
	return fmt.Sprintf(
		"诊断：耗时=%s 事件数=%d stream事件数=%d 最后事件类型=%s stdout结束=%s stderr=%s 退出码=%d 终止原因=%s 结果子类型=%s 模型轮次=%d",
		o.elapsed.Round(time.Millisecond), o.eventCount, o.streamEventCount, emptyAsDash(o.lastEventType),
		emptyAsDash(o.stdoutEnded), stderrPart, exitCode, reasonPart,
		emptyAsDash(o.resultSubtype), o.numTurns,
	)
}

// emptyResultMessage builds the user-facing error for a run in which the CLI
// DID deliver its terminal result event but the result carried no text.
//
// This is NOT a crash and NOT a model failure: the CLI reported success
// (subtype=success) with an empty body — the classic signature of a turn
// that was consumed by an inherited system notification BEFORE the model was
// ever asked (a forked session inheriting an unfinished background command).
// The exit code that comes with it (143) is the one WE produced by
// terminating the process group during teardown, so the message must say so
// instead of blaming the CLI.
func emptyResultMessage(o claudeStreamOutcome, exitCode int, stderrTrim string) string {
	msg := "Claude 已结束本轮但没有产出回答（模型请求未发出 / 返回为空）；不是 Claude 崩溃，" +
		"退出码是 NovaWorkbench 收尾时终止进程组产生的。"
	if o.numTurns == 0 && o.resultSubtype != "" {
		msg += fmt.Sprintf("（结果子类型=%s，模型往返次数=0）", o.resultSubtype)
	}
	return msg + "\n\n" + terminationDiagnostics(o, exitCode, stderrTrim)
}

// emptyAsDash renders an empty string as "-" so the diagnostic line keeps a
// stable column layout.
func emptyAsDash(s string) string {
	if s == "" {
		return "-"
	}
	return s
}

// terminationMessage builds the user-facing error for a run that ended
// without a result.
//
// The four cases are deliberately distinct, because conflating them is what
// produced the useless "Claude 异常退出: exit status 143" the user hit:
//
//  1. watchdog fired     → "流静默" (stallErrorMessage's watchdog branch)
//  2. we killed it       → "被 NovaWorkbench 中止" — NOT a CLI crash
//  3. the CLI exited     → legacy "Claude 异常退出: …" (kept verbatim so
//     on its own          existing log-grep alerts keep matching)
//  4. idle timeout       → handled by the caller (IdleTimeoutHit)
//
// A diagnostic line is appended to every case.
func terminationMessage(o claudeStreamOutcome, stallTimeout time.Duration, exitErr error, stderrTrim string) string {
	var msg string
	switch {
	case o.stalledByWatchdog != nil && o.stalledByWatchdog.Load():
		msg = stallErrorMessage(true, stallTimeout, exitErr, stderrTrim)
	case o.killReason == killReasonTeardown:
		msg = "Claude 未返回结果即被中止（NovaWorkbench 收尾时终止了进程组）；不是 Claude 自己崩溃。请查看下方诊断信息。"
	case o.killReason == killReasonHardTimeout:
		msg = "Claude 未返回结果即被中止（达到子任务总时长上限）；请查看下方诊断信息。"
	default:
		msg = stallErrorMessage(false, stallTimeout, exitErr, stderrTrim)
	}
	return msg + "\n\n" + terminationDiagnostics(o, exitCodeOf(exitErr), stderrTrim)
}

// exitCodeOf extracts the numeric exit code from an *exec.ExitError.
// Returns -1 when the error isn't an exit error (or the process was killed by
// a signal, in which case Go reports "signal: …" instead of a code).
func exitCodeOf(err error) int {
	if err == nil {
		return 0
	}
	var ee *exec.ExitError
	if errors.As(err, &ee) {
		return ee.ExitCode()
	}
	return -1
}

// runStallWatchdog owns the timer/heartbeat/kill loop used by runClaudeStream.
// It is a separate function (instead of an inline goroutine) so tests can
// inject a fake beatFn / killFn / short timeout and assert behavior in
// milliseconds instead of minutes.
//
// The stalled flag is flipped to true the instant the timer fires and killFn
// is invoked. The flag is passed IN by the caller (and also returned) so the
// caller can read the very same atomic the watchdog flips — the previous
// wiring created its own atomic inside the helper and dropped it on the
// floor, which left `error_kind=stalled` and the "流静默" message as dead
// code.
//
// The goroutine itself is intentionally fire-and-forget; the caller is
// expected to coordinate its lifetime via the heartbeats channel (close to
// stop cleanly) and an outer watchdogDone close (matching the inline shape
// the previous implementation had).
func runStallWatchdog(scope string, stallTimeout time.Duration, heartbeats <-chan struct{}, killFn func(), stalled *atomic.Bool) *atomic.Bool {
	if stalled == nil {
		stalled = &atomic.Bool{}
	}
	go func() {
		// Arming matches the inline implementation the helper replaced:
		// the timer doesn't start counting until the first heartbeat arrives
		// (so a job whose CLI never emits any stdout — e.g. an early crash —
		// isn't killed by the watchdog before it has a chance to flush its
		// own error). Runtime behavior is identical to the previous shape.
		timer := time.NewTimer(stallTimeout)
		if !timer.Stop() {
			<-timer.C
		}
		var armed bool
		for {
			select {
			case _, ok := <-heartbeats:
				if !ok {
					return
				}
				if !armed {
					armed = true
				}
				if !timer.Stop() {
					select {
					case <-timer.C:
					default:
					}
				}
				timer.Reset(stallTimeout)
			case <-timer.C:
				log.Printf("[%s] stream stalled %v with no new events; terminating", scope, stallTimeout)
				stalled.Store(true)
				killFn()
				return
			}
		}
	}()
	return stalled
}

// newRollingCtx returns a cancellable context plus a heartbeat channel.
// The watchdog goroutine resets a timer every time a value arrives on the
// channel; if the timer fires (idleTimeout since last beat) it cancels
// the context. Used to make stream readers survive "long thinking" runs
// by counting silence rather than wall-clock since start.
//
// Caller MUST close the heartbeat channel when the stream ends so the
// watchdog goroutine can exit cleanly.
func newRollingCtx(scope string, idleTimeout time.Duration) (context.Context, context.CancelFunc, chan<- struct{}) {
	parent, cancel := context.WithCancel(context.Background())
	heartbeats := make(chan struct{}, 1)
	go func() {
		timer := time.NewTimer(idleTimeout)
		if !timer.Stop() {
			<-timer.C
		}
		for {
			select {
			case _, ok := <-heartbeats:
				if !ok {
					return
				}
				if !timer.Stop() {
					select {
					case <-timer.C:
					default:
					}
				}
				timer.Reset(idleTimeout)
			case <-timer.C:
				log.Printf("[%s] idle %v with no SSE event; cancelling ctx", scope, idleTimeout)
				cancel()
				return
			}
		}
	}()
	return parent, cancel, heartbeats
}

// toolCallLabel returns a human-readable Chinese label for a tool call event.
func toolCallLabel(toolName string, input map[string]interface{}) string {
	switch toolName {
	case "Read":
		if path, ok := input["file_path"].(string); ok {
			return "📖 读取文件: " + path
		}
	case "Bash":
		if cmd, ok := input["command"].(string); ok {
			short := cmd
			if len(short) > 60 {
				short = short[:60] + "..."
			}
			return "⚡ 执行命令: " + short
		}
	case "Glob":
		if pattern, ok := input["pattern"].(string); ok {
			return "🔍 搜索文件: " + pattern
		}
	case "Grep":
		if pattern, ok := input["pattern"].(string); ok {
			return "🔍 搜索内容: " + pattern
		}
	case "Write":
		if path, ok := input["file_path"].(string); ok {
			return "✏️ 写入文件: " + path
		}
	case "Edit":
		if path, ok := input["file_path"].(string); ok {
			return "✏️ 编辑文件: " + path
		}
	}
	return "🔧 " + toolName
}

// isExitPlanTool reports whether toolName is the plan-mode "submit the plan
// for approval" tool. Its tool_use input carries the complete plan Markdown
// under the `plan` key, which makes it a usable fallback source for
// architect-design when Claude never writes ~/.claude/plans/<slug>.md.
//
// Two spellings are accepted: the current claude CLI ships "ExitPlanMode",
// while shorter "ExitPlan" has been observed from relays/older builds. Both
// use the same input shape, so matching either costs nothing.
func isExitPlanTool(toolName string) bool {
	return toolName == "ExitPlanMode" || toolName == "ExitPlan"
}

// toolResultContentDefault returns the truncated content of a tool_result block
// using the historical 200-byte ceiling (used by every caller except the
// sub-task log, which sets its own higher ceiling via runClaudeStream's
// toolResultMax parameter).
func toolResultContentDefault(b map[string]interface{}) string {
	return toolResultContentMax(b, 0)
}

// toolResultContentMax extracts the content of a tool_result block and
// truncates it to `max` bytes. When max <= 0 the helper falls back to a
// 200-byte ceiling (the pre-existing default).
func toolResultContentMax(b map[string]interface{}, max int) string {
	if max <= 0 {
		max = 200
	}
	switch v := b["content"].(type) {
	case string:
		return truncateStr(v, max)
	case []interface{}:
		var parts []string
		for _, item := range v {
			if m, ok := item.(map[string]interface{}); ok {
				if text, ok := m["text"].(string); ok {
					parts = append(parts, text)
				}
			}
		}
		return truncateStr(strings.Join(parts, " "), max)
	}
	return ""
}

// extractJSON strips prose and code fences surrounding a JSON object.
// It finds the first '{' and the matching closing '}', returning that substring.
func extractJSON(s string) string {
	s = strings.TrimSpace(s)
	start := strings.Index(s, "{")
	if start == -1 {
		return s
	}
	depth := 0
	inStr := false
	escape := false
	for i := start; i < len(s); i++ {
		c := s[i]
		if escape {
			escape = false
			continue
		}
		if c == '\\' && inStr {
			escape = true
			continue
		}
		if c == '"' {
			inStr = !inStr
			continue
		}
		if inStr {
			continue
		}
		if c == '{' {
			depth++
		} else if c == '}' {
			depth--
			if depth == 0 {
				return strings.TrimSpace(s[start : i+1])
			}
		}
	}
	return strings.TrimSpace(s[start:])
}

// claudeResultError extracts a human-readable error message from a non-success
// claude "result" event. The CLI surfaces auth/transport failures in the
// "error", "api_error_status", or "result" fields; we also log the full event.
//
// It returns the message AND a failure class ("kind"). The kind lets callers
// act on the failure shape (e.g. resume a truncated turn) instead of matching
// on English text; an unknown class yields "" and the original message is
// passed through untouched.
func claudeResultError(scope string, evt map[string]interface{}) (string, string) {
	msg := "Claude 执行出错"
	if v, ok := evt["error"].(string); ok && v != "" {
		msg = v
	} else if v, ok := evt["result"].(string); ok && v != "" {
		msg = v
	} else if v, ok := evt["api_error_status"].(float64); ok && v != 0 {
		msg = fmt.Sprintf("API error (HTTP %v)", v)
	}
	// An upstream proxy 400 (bad request / not found) usually means the
	// configured base URL / token / model is wrong or the account is out of
	// quota — point the user at the settings rather than blaming the model.
	lower := strings.ToLower(msg)
	if strings.Contains(lower, "400") &&
		(strings.Contains(lower, "bad request") || strings.Contains(lower, "not found")) {
		msg += "\n（这是上游代理返回的 400，通常是 BASE_URL / Token / 模型 配置有误或额度耗尽，请在「设置」里检查 Claude 配置）"
	}
	// Failure class: the model filled its per-response output budget (the
	// reply was truncated) or the session's context window is exhausted.
	// Append a Chinese, actionable hint so the user is not left with a raw
	// English API error.
	kind, limitTokens := classifyClaudeFailure(msg)
	if hint := claudeFailureHint(kind, limitTokens); hint != "" {
		msg += "\n" + hint
	}
	if raw, err := json.Marshal(evt); err == nil {
		log.Printf("[%s] claude result event: %s", scope, truncateStr(string(raw), 800))
	}
	return msg, kind
}

// extractStreamError pulls every diagnostic field we can out of a top-level
// {"type":"error",...} NDJSON event. The Claude CLI and upstream proxies
// each use their own conventions for the message:
//   - claude CLI: {"type":"error","error":"<string>"} or
//     {"type":"error","error":{"message":"<string>", ...}}
//   - third-party relays sometimes nest as {"type":"error","message":"..."}
//   - some payloads carry a sibling "api_error_status" / "error_type" hint
//
// nova-agent-worker additionally serializes a few extra fields from the
// non-zero child-process exit: code / signal / stderr. The CLI's actual
// error line ("401 Unauthorized", "ENOTFOUND api.anthropic.com", "model
// not found") lives in `stderr` and is by far the most useful diagnostic —
// we surface it after the top-level message, capped to ~1.5KB so a chatty
// CLI can't blow up the SSE envelope. When the message / stderr hint at an
// upstream 400 / not found, append the same proxy-config guidance
// claudeResultError does.
//
// The worker also attaches an `errorCategory` (computed via its
// classifyError) — auth_failed / network_unreachable / model_not_found /
// unrecognized_model / etc. — that we map to a tailored Chinese fix hint
// appended after stderr. This is what turns the previously opaque
// "Claude Code process exited with code 1" into actionable guidance.
func extractStreamError(evt map[string]interface{}) string {
	var msg string
	switch v := evt["error"].(type) {
	case string:
		msg = v
	case map[string]interface{}:
		if s, ok := v["message"].(string); ok && s != "" {
			msg = s
		}
	}
	if msg == "" {
		if s, ok := evt["message"].(string); ok && s != "" {
			msg = s
		}
	}
	if msg == "" {
		return ""
	}

	// Append the CLI's stderr (if the worker captured it) — this is where
	// the actionable diagnostic usually is. Truncate to 1.5KB to keep the
	// SSE message readable; the full text is also available in the backend
	// log via the raw json.Marshal below.
	if stderr, ok := evt["stderr"].(string); ok && strings.TrimSpace(stderr) != "" {
		stderr = strings.TrimSpace(stderr)
		if len(stderr) > 1500 {
			stderr = stderr[:1500] + "\n…[truncated]"
		}
		msg += "\n[stderr]\n" + stderr
	}

	// Append the exit code if present, for quick scanning.
	if code, ok := evt["code"]; ok {
		msg += fmt.Sprintf("\n[exit_code] %v", code)
	} else if code, ok := evt["exitCode"]; ok {
		msg += fmt.Sprintf("\n[exit_code] %v", code)
	}

	// Echo what the worker actually tried to spawn. Emitted by
	// nova-agent-worker ≥0.4.0 on every cli_not_found; without it a
	// "spawn claude ENOENT" is ambiguous between "NovaWorkbench sent no
	// path", "the path it sent was wrong" and "the worker is too old to read
	// the field at all" — and the first two look identical in the job log,
	// which already printed the path we believe we sent.
	if bin, ok := evt["resolvedClaudeBin"].(string); ok && strings.TrimSpace(bin) != "" {
		msg += "\n[worker 实际执行] " + bin
	}
	if p, ok := evt["resolvedPath"].(string); ok && strings.TrimSpace(p) != "" {
		msg += "\n[worker PATH] " + truncateStr(p, 500)
	}

	// Append nested cause (one level) — sometimes an upstream relay wraps
	// a transport error inside a higher-level Error and only the inner
	// one names the host. Kept for forward-compat with the previous
	// SDK-shaped payloads an older worker may still emit.
	if cause, ok := evt["cause"].(string); ok && cause != "" {
		msg += "\n[cause] " + cause
	}

	// Worker-classified category → tailored fix hint. When the worker emits
	// a preflight failure we hoist the hint above the generic 400 check so
	// the user sees the actionable reason first. Categories must match the
	// strings nova-agent-worker/server.mjs:classifyError emits; if a new
	// category is added there, add a hint here too.
	if cat, _ := evt["errorCategory"].(string); cat != "" {
		if hint := workerCategoryHint(cat, msg); hint != "" {
			msg += "\n[诊断] " + hint
		}
		// A cli_not_found whose resolved command is the bare name, on a path
		// that always sends an absolute one, means the worker dropped the
		// field — i.e. its server.mjs predates agentWorkerVersion. Saying so
		// beats leaving the operator to compare version strings across two
		// panels, and it's the one diagnosis the generic hint above can't make.
		if bin, _ := evt["resolvedClaudeBin"].(string); cat == "cli_not_found" && strings.TrimSpace(bin) == "claude" {
			msg += "\n[诊断] worker 落在 PATH 解析而非下发的绝对路径上，说明它的 server.mjs 早于 " +
				agentWorkerVersion + "——「检查」会自动热升级它。"
		}
	}

	lower := strings.ToLower(msg)
	if strings.Contains(lower, "400") &&
		(strings.Contains(lower, "bad request") || strings.Contains(lower, "not found")) {
		msg += "\n（这是上游代理返回的 400，通常是 BASE_URL / Token / 模型 配置有误或额度耗尽，请在「设置」里检查 Claude 配置）"
	}
	if raw, err := json.Marshal(evt); err == nil {
		log.Printf("[stream-error] %s", truncateStr(string(raw), 1200))
	}
	return msg
}

// workerCategoryHint maps nova-agent-worker's errorCategory to a Chinese
// fix hint. Keep the categories in sync with classifyError in server.mjs
// (the worker writes the strings verbatim — a typo here silently breaks
// the hint without surfacing).
//
// Hint scope: actionable and bounded. We deliberately do NOT explain every
// possible root cause (the stderr already does that); we tell the user
// what knob to turn next.
func workerCategoryHint(cat, msg string) string {
	switch cat {
	case "cli_not_found":
		// Deliberately warns against the obvious-but-wrong diagnostic step:
		// SSH-ing in and running `claude --version` succeeds on exactly the
		// hosts that hit this error, because an interactive shell sources
		// nvm.sh / ~/.bashrc while the worker process's PATH was frozen at
		// launch without them. The actionable knob is re-running install
		// (which recomputes the worker's PATH and records claude's absolute
		// path so later runs pin it directly), not verifying the CLI by hand.
		return "Claude CLI 未找到。注意：SSH 登录后 `claude --version` 能跑通并不代表 worker 能跑通 —— " +
			"worker 进程的 PATH 在启动时就固定了，看不到 nvm 等只在登录 shell 里生效的目录。" +
			"请在「设置 → Agent 服务器」点「检查」（会自动热升级 worker 并用新 PATH 重启）或「安装依赖」。"
	case "auth_failed":
		return "鉴权失败（401）。请在「设置 → Claude 配置」检查 ANTHROPIC_AUTH_TOKEN 是否已填写并生效。"
	case "auth_forbidden":
		return "权限不足（403）。Token 可能有效但缺少调用该模型的权限，或 base URL 指向了无权访问的端点。"
	case "model_not_found":
		return "上游 API 不认识这个 model（404）。请检查「设置 → Claude 配置」里的 model 与 base URL，或确认模型名拼写正确。"
	case "unrecognized_model":
		// IMPORTANT: the bare stderr line
		//   [claude-code:unrecognized_model] {"model":"…","query_source":"sdk"}
		// is a print-mode DIAGNOSTIC, not a failure — Claude Code prints it on
		// every request for a model id outside its local catalog (i.e. every
		// custom model on a private base URL) and the request still succeeds.
		// nova-agent-worker ≥0.4.1 strips it before classifying, so reaching
		// this hint means the run actually failed: either the upstream endpoint
		// rejected the model ("issue with the selected model …") or nothing
		// else on stderr explained the non-zero exit.
		//
		// The `[1m]` / `[0m]` markers in the stderr are Claude Code's
		// own ANSI color escapes leaking into the JSON it emits — a CLI
		// bug, not our model name. The actual id is whatever's set in
		// 「设置 → Claude 配置」.
		return "这次执行确实失败了，且失败信息指向 model：通常是「设置 → Claude 配置」里的 model 名与 base URL 不匹配（上游端点不提供该模型），请核对模型名拼写与所选配置。注意：stderr 里单独一行 `[claude-code:unrecognized_model]` 只是 Claude Code 对「本地目录里没有这个 model id」的诊断提示，自定义模型走私有 base URL 时必然出现，本身不代表失败。若怀疑 worker 仍把该诊断当失败（报 preflight 失败且 exit_code 为空），说明它在跑旧版 server.mjs：请在「设置 → Agent 服务器」点「检查」自动热升级，或点「安装依赖」。stderr 里的 `[1m]`/`[0m` 是 CLI 自带的 ANSI 颜色控制符泄漏进 JSON，不是 model 名真的带这些字符。"
	case "rate_limited":
		return "上游限流（429）。请稍候几分钟重试，或降低并发。"
	case "quota_exceeded":
		return "账户额度耗尽。请充值或换用其他 Claude 配置后重试。"
	case "network_unreachable":
		return "Agent 服务器无法访问到上游 API。请检查出口网络/防火墙/代理。"
	case "dns_unresolved":
		return "Agent 服务器 DNS 解析失败。请检查 /etc/resolv.conf 或上游 base URL 域名拼写。"
	case "connection_refused":
		return "上游连接被拒（ECONNREFUSED）。通常是 base URL 端口错，或上游服务未启动。"
	case "connection_reset":
		return "上游连接被重置（ECONNRESET）。通常是代理或防火墙打断了长连接，重试即可。"
	case "permission_denied":
		// When the EACCES path is /var/folders the real cause is almost
		// always that $TMPDIR was inherited from a macOS dev box and
		// forwarded into the SSH session on a Linux/Windows agent host
		// where /var/folders doesn't exist. claude's internal tmpdir
		// setup then EACCESes on the missing parent before --print ping
		// even starts. nova-agent-worker now auto-overrides TMPDIR
		// (existing → $HOME → /tmp → cwd → bare /tmp) before each
		// spawn, and the systemd/launchd unit + nohup launcher all pin
		// TMPDIR=/tmp so the worker process itself starts with a sane
		// tmpdir. This hint therefore usually points at the worker not
		// having picked up the new server.mjs yet (i.e. re-Install is
		// the missing step), or at a stale node process holding the
		// old in-memory code after a partial install.
		if strings.Contains(msg, "/var/folders") {
			return "Claude 进程的 $TMPDIR 指向 /var/folders，但该路径在 Agent 服务器上不存在（开发机是 macOS，$TMPDIR 跟随 SSH 会话转发到了 Linux 远端）。worker 已自动覆盖 TMPDIR（现有 → $HOME → /tmp → 兜底 /tmp），仍报错通常是 worker 还没拉到新版 server.mjs 或 systemd 未重启。请 SSH 到 Agent 服务器执行 `systemctl --user restart nova-agent-worker.service`（或在「设置 → Agent 服务器」点一次「安装依赖」），然后查看 ~/nova-agent-worker/worker.log 中 `[nova-agent-worker] resolved TMPDIR via …` 那行确认 TMPDIR 已切到 /home/<user>/.nova-agent-worker-XXXX 或 /tmp/.nova-agent-worker-XXXX。若日志显示 `/tmp` 兜底分支，说明 $HOME 不可写，请检查 Agent 服务器上 nova-agent-worker 进程对 $HOME 目录是否有写权限。"
		}
		return "本地文件系统权限不足（EACCES）。请检查 worktree 路径对当前 SSH 用户是否可写。"
	case "session_not_found":
		return "找不到要 resume 的会话。本地会话 jsonl 未上传到 Agent 服务器，或 slug 不匹配，建议重新分析或开新会话。"
	case "max_turns":
		return "Claude 达到单轮最大工具调用次数。请把需求拆小，或在提示词里限制工具调用总数。"
	case "preflight_timeout":
		return "preflight 5 秒内未完成（`claude --print ping` 卡住）。通常是 Agent 服务器无法访问 API，请检查网络。"
	case "stdin_prompt_failed":
		// worker 在 resume 路径下用 stdin 投递 prompt 时（workaround
		// claude CLI 忽略 `-p` 的 bug，anthropics/claude-code#4521/#5187）写入失败。
		// 通常意味着父 claude 进程在我们 write 之前已退出，或 Agent 服务器上
		// 残留的 worker 是改 fix 之前的版本（不会走 stdin 路径）。请在「设置
		// → Agent 服务器」点「检查」触发热升级，再重试。
		return "Agent 服务器侧 prompt 经 stdin 投递失败。通常是 worker 还没拉到修这个 bug 的新版 server.mjs，请在「设置 → Agent 服务器」点「检查」（会热升级 worker）后重试；若仍失败，请 SSH 到 Agent 服务器 `systemctl --user restart nova-agent-worker.service` 并查看 ~/nova-agent-worker/worker.log 中 `stdin` 相关错误。"
	case "running_as_root":
		// Claude CLI refuses --dangerously-skip-permissions when the current
		// uid is root (or sudo is in effect) for security reasons. The CLI
		// surfaces this as a non-zero exit before any tool/API call, so the
		// wizard sees an opaque "exit 1" without this classification. The
		// install flow now auto-provisions a non-root user and switches the
		// stored SSH username (see agent_server.go:runInstall), so the first
		// piece of advice is "re-run 安装依赖"; the manual steps stay as the
		// password-auth / already-provisioned fallback.
		return "Claude CLI 出于安全考虑拒绝以 root/sudo 身份执行 --dangerously-skip-permissions。如果这台服务器使用 SSH 私钥认证，回到「设置 → Agent 服务器」重新点「安装依赖」即可自动创建普通用户（nova）并把 SSH 用户名切换过去，无需手动操作；如果使用密码认证，请在服务器上手动创建普通用户并把 NovaWorkbench 所在机器的 SSH 公钥写入其 `~/.ssh/authorized_keys`，然后把该服务器的 SSH 用户名改为该普通用户后再重试。"
	}
	return ""
}

// claudeStreamOutcome is the result of running one claude stream-json command to
// completion. finalResult holds the "result" event text on success. On failure
// errMsg is a human-readable message; staleSession is true when the failure was
// specifically a --resume against a conversation that no longer exists on disk,
// so the caller can transparently fall back to a fresh session instead of
// surfacing a hard error.
type claudeStreamOutcome struct {
	finalResult  string
	sessionID    string // session_id of this run, read from the system/init event. For a --fork-session run this is the NEW forked id.
	staleSession bool
	errMsg       string
	// errKind classifies errMsg so callers can act on the failure class
	// instead of matching on English text. Empty means "unknown class" —
	// the message is then surfaced as-is.
	//
	// Known values: "output-token-limit" (the model filled its per-response
	// output budget and the reply was truncated) and
	// "context-window-exhausted". See classifyClaudeFailure.
	errKind          string
	hadStreamEvents  bool   // true if any stream_event/content_block_delta arrived
	eventCount       int    // total NDJSON events parsed (any type)
	streamEventCount int    // subset that are stream_event
	lastEventType    string // type field of the most recent event, used for EOF postmortem
	// killReason names the code path that terminated the claude subprocess
	// (killReasonWatchdog / killReasonGuard / killReasonTeardown /
	// killReasonHardTimeout). Empty means "the CLI exited on its own" — the
	// only case where its exit code is a genuine death cause. See
	// claudeKillReason.
	killReason string
	// stdoutEnded explains why the stdout scan loop stopped:
	// "result" (a result event arrived), "eof" (the CLI closed stdout),
	// "scan-error" (reading stdout failed), "guard" (a safety guard aborted
	// the run). Distinguishing eof from scan-error is what tells us whether
	// the CLI closed its output or our pipe broke.
	stdoutEnded string
	// scanErr holds scanner.Err() when the stdout read failed. Never
	// checked before this change, so the real cause of an early loop exit
	// was silently swallowed.
	scanErr string
	// elapsed is the wall-clock duration of the run.
	elapsed time.Duration
	// stderrText holds the child's stderr (trimmed) at the end of the run.
	stderrText string
	// sawAssistant is true once an assistant or result event was seen —
	// i.e. the model was actually reached. A run that fails without it
	// never got a model response.
	sawAssistant bool
	// sawAssistantMsg is true only when an ACTUAL assistant message event
	// arrived. sawAssistant cannot answer "did the model speak?" because the
	// result branch sets it too — a run whose result event carried an empty
	// body sets sawAssistant while the model was never actually reached.
	// This field is the honest signal.
	sawAssistantMsg bool
	// resultEventSeen is true when the CLI delivered its terminal "result"
	// event. Together with emptyResult it distinguishes "the CLI never got
	// to a verdict" from "the CLI said success but with nothing in it".
	resultEventSeen bool
	// resultSubtype is the result event's subtype (success / error_…).
	resultSubtype string
	// numTurns is the result event's num_turns — how many model round-trips
	// the CLI performed. 0 with subtype=success means the turn was consumed
	// before the model was ever asked (an inherited system notification ate
	// it) — the exact failure the Q&A path now self-heals.
	numTurns int
	// resultStopReason is the result event's stop_reason / terminal_reason.
	resultStopReason string
	// emptyResult is true when the CLI delivered a successful result event
	// whose body was empty. It is NOT a crash: the CLI said "success" and
	// produced nothing. Handlers use it to pick the honest message and to
	// decide whether a degraded re-run is worth attempting.
	emptyResult bool
	// lastMessageText is the text of the last "message" line this run
	// emitted (the assistant's prose, streamed as text_delta fragments or as
	// an assistant text block).
	//
	// It exists to answer "would the result line repeat what the user just
	// read?": the CLI's "result" event carries the SAME text the assistant
	// already streamed, so emitting both rendered every conclusion TWICE —
	// a large part of the "the agent keeps answering the same thing"
	// impression.
	lastMessageText string
	// resultRepeatsLastMessage is true when the "result" event's text is
	// identical to lastMessageText. Emitters of the "result" log line skip
	// it in that case (the content is already on screen).
	resultRepeatsLastMessage bool
	planContent              string // full markdown captured from a plan-mode Write tool_use to ~/.claude/plans/*.md
	// streamText accumulates every text fragment the assistant emits via
	// stream_event text_delta or assistant-event text blocks. Populated as
	// text lands so a plan-mode run whose model streamed the plan but did
	// NOT write ~/.claude/plans/*.md AND did NOT populate the CLI's
	// "result" event (common with non-Anthropic proxies and with plan-mode
	// exits via ExitPlan) still surfaces the doc to callers that consume it
	// (currently only finalizeWikiRun as a tier-3 fallback).
	//
	// NOT a replacement for finalResult — finalResult is consumed by the
	// refine / sub-task flows where preamble accumulation would corrupt the
	// refine history and break the [REFINE_COMPLETE] sentinel check.
	streamText string
	// thinking is the model's reasoning text, accumulated from stream_event
	// thinking_delta or assistant-event thinking blocks (never both for the
	// same turn) and capped at maxThinkingBytes. Persisted only for manual
	// sub-tasks; never emitted to the job log.
	thinking string
	// SessionFileMissingSide, when non-empty AND staleSession is true,
	// classifies the "源会话已失效" failure into one of three buckets so
	// finishSubTask / ExecuteOrchestratedChild can surface a targeted
	// diagnostic instead of the generic "session 文件不存在" message:
	//
	//   "remote"      — the local jsonl was uploaded but the remote CLI
	//                   can't find it (file was cleaned up, agent-host
	//                   disk issue, slug mismatch on the remote side).
	//   "local"       — the local jsonl itself is missing; nothing to
	//                   upload in the first place.
	//   "sync-failed" — SFTP upload itself failed (no network, permission
	//                   on remote, etc.) — log on the job side.
	//
	// Empty (the default) means "we didn't pre-flight this run" (local CLI
	// path, no remote agent) — finishSubTask then keeps the legacy
	// generic artifact text, which contains the literal substring
	// "session 文件不存在" that downstream log-grep alerts key off.
	SessionFileMissingSide string
	// MissingSIDs lists the session IDs that the up-sync pass failed to
	// locate on the local filesystem. Only populated on the
	// Agent-server path where prepareRemoteAgentRun (or runRemoteCoding)
	// pre-flighted the jsonl. Carried alongside SessionFileMissingSide so
	// the user-visible error in finalizeArchitectRun can name the
	// missing IDs verbatim. Empty / nil on the local-CLI path or when
	// every SID landed on disk.
	MissingSIDs []string
	// subTasksJSON is the authoritative sub-task decomposition payload,
	// captured from a Write tool_use whose target path ends with
	// /.novaworkbench/subtasks.json. Unlike the free-text JSON block +
	// [SUBTASKS_READY] sentinel, the Write tool_use input arrives as one
	// structured event — immune to embedded code fences, truncation, or
	// markdown mangling (req_9d24ef181a5ad5c4). tryAutoOrchestrate prefers
	// this over every text-parsing fallback.
	subTasksJSON string
	actualModel  string   // model id returned by the API, captured from the assistant event's message.model
	toolFiles    []string // file paths / patterns touched by Read/Write/Edit/Grep/Glob tool calls (for knowledge-usage evaluation)
	// lastUsage captures the four token counts from the terminal result event
	// (or zero values when the stream ended before reaching a result). The
	// compress-context handler reads this to populate the `done` payload's
	// tokens_used field without a second DB roundtrip.
	lastUsage lastUsageSnapshot
	// stalledByWatchdog is set non-nil at construction and flipped to true the
	// instant the stall timer fires and killProcessGroup is called. The main
	// goroutine reads it after <-watchdogDone so the post-loop cmd.Wait() branch
	// can prefer a watchdog-specific error message over the generic "signal:
	// terminated" exit error, and so handlers can propagate Job.ErrorKind="stalled"
	// to the frontend. Using *atomic.Bool (rather than a plain bool) lets the
	// watchdog goroutine flip it without holding the outer mutex.
	stalledByWatchdog *atomic.Bool
	// IdleTimeoutHit is set by parseStreamJSONFromReader (and runClaudeStream)
	// when the surrounding rolling ctx fired while streamEventCount > 0. The
	// EOF branch uses it to emit a dedicated "idle 超时" message; sub-task
	// finishing then maps it to Job.ErrorKind="idle-timeout" so the UI can
	// distinguish "Claude truly went silent" from "stall watchdog killed the
	// process group".
	IdleTimeoutHit bool
}

// lastUsageSnapshot is the token-count view of a single claude turn, derived
// from the result.usage block. Stored on claudeStreamOutcome so handlers that
// need to surface the cost of a turn (compress-context modal, future SSE
// telemetry) can read it without re-extracting from the original event.
type lastUsageSnapshot struct {
	InputTokens         int
	OutputTokens        int
	CacheCreationTokens int
	CacheReadTokens     int
}

// usagePayload builds the {step?, model, 4 tokens, context_window, used, pct}
// map that the wizard's `usage` SSE frame and the requirements.usage_snapshots
// blob both consume. Centralizes the "cache_read included in used" semantics
// so the frontend never has to derive it from raw fields.
//
// Why cache_read IS part of `used`:
//
//	The Anthropic API reports the four fields PER TURN. For a single turn,
//	the prompt sent to the model equals (input_tokens + cache_creation +
//	cache_read) — every token in the current prompt is one of: fresh input,
//	just cached, or read from cache. That prompt size equals the current
//	context window (claude /context reports the same number).
//
//	A previous iteration excluded cr under the assumption that
//	SubTaskService.Finish SUMs cache_read across turns (double-counting).
//	That assumption is wrong: Finish writes `out.lastUsage`, which is
//	overwritten on every result event (wizard_stream.go: result case), so
//	sub_tasks.cache_read_tokens is the LAST turn's cr — not cumulative.
//	With last-turn data, input+cc alone returns "fresh tokens this turn",
//	which undercounts vs the actual context window by tens of thousands of
//	tokens once the conversation is long and most of the prompt is cached.
//	That made the per-card bar show e.g. 5% while /context showed 62%.
//
// used = input_tokens + cache_creation_tokens + cache_read_tokens
// pct  = used / context_window * 100 (0 when window is unknown so the UI
//
//	can still render a 0% placeholder). clampPct on the frontend
//	caps the rendered bar at 100% so the user never sees >100.
//
// `step` is omitted when empty so the same builder can serve both the SSE
// payload (which carries step) and the persisted snapshot blob (which is
// keyed by session, not by step — step lives one level up).
func usagePayload(step, modelName string, inTok, outTok, cc, cr int) map[string]any {
	window := service.ModelContextWindow(modelName)
	used := inTok + cc + cr // see docstring — cache_read IS the cached part of the current prompt
	pct := 0.0
	if window > 0 {
		pct = float64(used) / float64(window) * 100
	}
	p := map[string]any{
		"model":                 modelName,
		"input_tokens":          inTok,
		"output_tokens":         outTok,
		"cache_creation_tokens": cc,
		"cache_read_tokens":     cr,
		"context_window":        window,
		"used":                  used,
		"pct":                   pct,
	}
	if step != "" {
		p["step"] = step
	}
	return p
}

// isStaleSessionError reports whether a non-success result event (optionally
// combined with stderr) indicates the --resume target conversation doesn't exist
// on disk.
//
// Covered error formats (the claude CLI has rewritten this message across
// versions; we match the historical and current shapes so the stale-session
// fallback chain in SubTaskRunner.Run keeps firing):
//
//   - "No conversation found with session ID: <uuid>"
//     (legacy format; emitted via the result event's "errors" array,
//     subtype error_during_execution)
//   - "Error: Session ID <uuid>..."
//     (current format observed on --resume failures — surfaced as the CLI's
//     top-level error / stderr text when the target JSONL is gone)
//   - "Session not found" / "session not found"
//     (defensive catch-all in case a future CLI release uses a slightly
//     different wording; we only need to match the substring)
//
// evt may be nil, in which case only stderr is checked.
func isStaleSessionError(evt map[string]interface{}, stderr string) bool {
	contains := func(s string) bool {
		return strings.Contains(s, "No conversation found") ||
			strings.Contains(s, "Error: Session ID") ||
			strings.Contains(s, "Session not found") ||
			strings.Contains(s, "session not found")
	}
	if stderr != "" && contains(stderr) {
		return true
	}
	if evt == nil {
		return false
	}
	if s, ok := evt["error"].(string); ok && contains(s) {
		return true
	}
	if s, ok := evt["result"].(string); ok && contains(s) {
		return true
	}
	if s, ok := evt["message"].(string); ok && contains(s) {
		return true
	}
	if errs, ok := evt["errors"].([]interface{}); ok {
		for _, e := range errs {
			if s, ok := e.(string); ok && contains(s) {
				return true
			}
		}
	}
	return false
}

// streamSink consumes one parsed claude stream-json event as a UI log line.
// The SSE sink frames it as a "data: {...}\n\n" SSE event and flushes per line;
// the job sink appends it to a JobStore job so background-job subscribers
// receive it (and survive a page refresh via the job's replay buffer).
type streamSink interface {
	emit(line store.LogLine)
}

// sseSink writes log lines directly to an SSE response, flushed per event.
type sseSink struct {
	w  http.ResponseWriter
	rc *http.ResponseController
}

func (s sseSink) emit(line store.LogLine) {
	if line.At == 0 {
		line.At = time.Now().UnixMilli()
	}
	data, _ := json.Marshal(line)
	fmt.Fprintf(s.w, "data: %s\n\n", string(data))
	s.rc.Flush()
}

// jobSink appends log lines to a JobStore job, fanning them out to subscribers.
type jobSink struct {
	job *store.Job
}

func (s jobSink) emit(line store.LogLine) {
	s.job.Append(line)
}

// silentSink is a streamSink that discards log output. AutoOrchestrate runs
// the orchestrator's main-agent turn inline (synchronously) so the
// streaming output is invisible to the user — only the terminal
// finalResult matters. We still go through runClaudeStream so we get the
// same token-usage recording as developer-chat.
type silentSink struct{}

func (silentSink) emit(line store.LogLine) {}

// runClaudeStream starts a claude stream-json cmd, parses its events, and
// translates them to UI log lines via the sink (phase / tool_call / message
// frames). It does NOT emit terminal error/done frames — the caller owns those.
// On a non-success result it returns the error message (and flags a stale
// --resume so the caller can recover). The caller must NOT have started cmd.
//
// uctx, when non-nil, records the result event's token usage as a token_usage
// row (best-effort — errors are logged and never break the stream). Pass the
// same uctx to both calls of a stale-fallback retry so each invocation's
// tokens are recorded.
//
// stallTimeoutOverride optionally replaces defaultStallTimeout for this run.
// It is variadic (rather than a required parameter) so the ~15 existing call
// sites keep the 3-minute behaviour without being touched — only stages that
// have a documented reason to wait longer opt in. Non-positive values and
// extra elements are ignored.
//
// phaseSink, when non-nil, receives every assistant text-delta chunk in the
// same order it is emitted (text_delta stream events + batched assistant
// fallback text). It runs synchronously inside the stream loop, so heavy
// work should be off-loaded. Nil is the safe default — every existing call
// site passes nil and behaves identically to before this parameter existed.
// SubTaskRunner is the only consumer that supplies a non-nil value, to drive
// the 3-phase (理解 / 实施 / 小结) marker parser for source='manual' rows;
// all other wizard stages stay decoupled from the phase tracker.
// toolResultMax bounds the size of tool_result blocks surfaced as
// "tool_result" log lines in the assistant dispatch loop. <=0 falls back to
// the historical 200-byte ceiling inside toolResultContentMax. SubTaskRunner
// passes 4096 so a Read of a large Markdown file or a Bash `npm install`
// summary is at least partially visible to the user.
// streamGuard is an optional interface a streamSink may implement to police a
// claude run. Two hooks, both checked inside runClaudeStream's scan loop:
//
//   - CheckStreamHealth runs once per stdout line. Returning a non-empty
//     reason aborts the run (process group killed, reason becomes the run's
//     terminal error). Sub-task runs use it to notice that their working
//     directory was deleted out from under the child.
//   - GuardToolUse runs on every tool_use block BEFORE the tool executes.
//     Returning a non-empty reason vetoes the call and aborts the run.
//     Sub-task runs use it to block rm -rf <workdir> / git reset --hard /
//     git worktree remove / git clean -fdx.
//
// Implemented as an optional interface (rather than extra parameters) so the
// 26 existing runClaudeStream call sites stay untouched.
type streamGuard interface {
	CheckStreamHealth() string
	GuardToolUse(toolName string, input map[string]interface{}) string
}

func runClaudeStream(sink streamSink, cmd *exec.Cmd, scope string, uctx *usageCtx, phaseSink func(textDelta string), externalHeartbeats chan struct{}, toolResultMax int, opts ...claudeStreamOpt) claudeStreamOutcome {
	cfg := claudeStreamCfg{}
	for _, o := range opts {
		if o != nil {
			o(&cfg)
		}
	}
	runStart := time.Now()
	// Record what this run actually launches with, read back out of the argv
	// we just built — see job_run_stamp.go for why this is centralised here.
	stampRunFromArgs(jobOf(sink), cmd.Args)
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		return claudeStreamOutcome{errMsg: "启动 Claude 失败: " + err.Error()}
	}
	// syncBuffer, not bytes.Buffer: os/exec writes the child's stderr from
	// its own copy goroutine while this function reads it from the caller's
	// goroutine.
	stderrBuf := &syncBuffer{}
	cmd.Stderr = stderrBuf
	// Put the claude subprocess in its own process group so we can kill the
	// whole group (claude + any tool/MCP subprocesses it spawned). Some
	// third-party proxies keep the upstream connection open after the model's
	// final event: the CLI never exits on its own, holding stdout open so a
	// plain scanner.Scan() blocks forever and the job never finishes. Killing
	// the group on completion lets runClaudeStream return promptly.
	//
	// The Setpgid assignment + group-kill logic live in wizard_proc_unix.go
	// (//go:build !windows) because process groups are a POSIX concept. On
	// Windows the helpers in wizard_proc_windows.go fall back to signaling
	// just the direct process — no orphan grand-children issue exists there.
	setProcessGroup(cmd)
	// Single concise startup line in the happy path so the server log doesn't
	// flood with LookPath / EvalSymlinks / stat / magic / ldd dumps every
	// time a sub-task forks. The full diagnostic only fires when Start()
	// fails — that's the case that actually needs the snapshot to pinpoint
	// the cause (ENOENT alone is ambiguous).

	log.Printf("[%s] claude 启动中 (binary=%s args=%d)", scope, filepath.Base(cmd.Path), len(cmd.Args))
	if err := cmd.Start(); err != nil {
		logClaudeExecDiag(scope, cmd)
		log.Printf("[%s] exec diag: cmd.Start() failed: %T %v", scope, err, err)
		return claudeStreamOutcome{errMsg: explainExecError(err)}
	}
	// Hand the caller the child's pid now that it exists. The sub-task
	// runner persists it so a restarted backend can reap the orphan (see
	// service.SubTaskService.ReapOrphanChildren) — the window between
	// "process spawned" and "pid persisted" is exactly the window in which
	// a SIGKILLed backend used to leak a live agent.
	if cfg.onStarted != nil && cmd.Process != nil {
		cfg.onStarted(cmd.Process.Pid)
	}
	logClaudeEnvConfig(scope, cmd)
	logClaudeCmd(scope, cmd)

	var out claudeStreamOutcome
	var tk thinkingCollector
	// The atomic the watchdog actually flips. It MUST be the same object we
	// hand to out.stalledByWatchdog — otherwise the "流静默" message and
	// error_kind=stalled stay dead code.
	stalledFlag := &atomic.Bool{}
	out.stalledByWatchdog = stalledFlag
	// killReason records who terminated the subprocess (see claudeKillReason).
	// When the caller supplied its own recorder (e.g. the sub-task hard
	// timeout, which kills the child from the outside) we use that one, so
	// the attribution survives into the final message.
	var localKillReason claudeKillReason
	killReason := &localKillReason
	if cfg.killReason != nil {
		killReason = cfg.killReason
	}
	// thinkingTokens tracks the last token count we reported so we can
	// throttle thinking_tokens progress messages (every 50 tokens).
	var lastThinkingReport int
	// gotResult is set when the terminal "result" event arrives; once set we
	// stop reading and tear the process down — there is nothing useful after
	// the result event, and waiting for stdout EOF can hang forever on proxies
	// that don't close the stream.
	gotResult := false
	// Stall watchdog: armed after the first stdout line. If no new line
	// arrives for stallTimeout (proxy went silent without emitting a result
	// event), kill the group so the scan loop unblocks. Without this a proxy
	// that drops the connection mid-stream would wedge the job permanently.
	//
	// The actual timer/heartbeat/kill loop lives in runStallWatchdog (see
	// file header comment) so the behavior is unit-testable without spawning
	// a real subprocess.
	stallTimeout := resolveStallTimeout(cfg.stallTimeoutOverride)
	log.Printf("[%s] stall watchdog window=%v", scope, stallTimeout)
	// TWO INDEPENDENT heartbeat channels.
	//
	// They used to be the same channel, and that was a real bug: the channel
	// has capacity 1 and `beat` is a non-blocking single send, so every beat
	// was delivered to EXACTLY ONE of the two consumers — this watchdog and
	// the caller's rolling idle timer (llm.GenerateCode's rolling ctx, or the
	// local stage's idle timer). Their clocks therefore drifted apart: the
	// idle timer could expire while the stream was still producing output,
	// killing a perfectly healthy run and reporting "流静默". Splitting them
	// removes the contention: each consumer now sees every beat.
	watchdogBeats := make(chan struct{}, 1)
	watchdogDone := make(chan struct{})
	go func() {
		defer close(watchdogDone)
		runStallWatchdog(scope, stallTimeout, watchdogBeats, func() {
			killReason.set(killReasonWatchdog)
			killProcessGroup(cmd)
		}, stalledFlag)
	}()
	// beat pushes a heartbeat into BOTH consumers. Both sends are
	// non-blocking: a channel that already holds an unconsumed beat means
	// that consumer is already "recently alive", so dropping the duplicate
	// loses nothing.
	beat := func() {
		select {
		case watchdogBeats <- struct{}{}:
		default:
		}
		if externalHeartbeats != nil {
			select {
			case externalHeartbeats <- struct{}{}:
			default:
			}
		}
	}

	// Optional per-run guard implemented by the sink. SubTaskRunner uses it to
	// (a) abort the run the moment the working directory disappears and
	// (b) refuse a tool call that would delete/reset that directory. Both are
	// direct responses to the 2026-10-24 incident, where a child kept running
	// for 11 minutes after its cwd was deleted and issued `rm -rf <cwd>`.
	guard, _ := sink.(streamGuard)

	scanner := bufio.NewScanner(stdout)
	scanner.Buffer(make([]byte, 256*1024), 4*1024*1024)
	for scanner.Scan() {
		line := scanner.Text()
		beat()
		// Health check runs once per stdout line — frequent enough (the CLI
		// emits an event per tool call / text delta) to catch a vanished
		// directory within seconds, and free of extra goroutines.
		if guard != nil {
			if reason := guard.CheckStreamHealth(); reason != "" {
				log.Printf("[%s] guard aborted run: %s", scope, reason)
				out.errMsg = reason
				out.stdoutEnded = "guard"
				killReason.set(killReasonGuard)
				killProcessGroup(cmd)
				break
			}
		}
		if line == "" {
			continue
		}
		var evt map[string]interface{}
		if err := json.Unmarshal([]byte(line), &evt); err != nil {
			// stream-json is one JSON object per line; a non-JSON line is usually
			// a fatal error printed by the CLI. Surface it in the logs.
			if strings.TrimSpace(line) != "" {
				log.Printf("[%s] non-json stdout: %s", scope, truncateStr(line, 500))
			}
			continue
		}
		evtType, _ := evt["type"].(string)
		// Event accounting. The remote parser has always counted these; the
		// local path never did, which made the post-mortem diagnostic line
		// ("事件数=0 最后事件类型=-") a permanent lie AND disabled the local
		// idle-timeout attribution below (its condition is
		// `streamEventCount > 0`, which could never hold locally).
		out.eventCount++
		out.lastEventType = evtType
		if evtType == "stream_event" {
			out.streamEventCount++
		}
		switch evtType {
		case "system":
			sub, _ := evt["subtype"].(string)
			switch sub {
			case "init":
				// The init event arrives as soon as Claude connects (a few seconds
				// in). Some proxies buffer the whole model response and only deliver
				// it at completion, so without this the client would see nothing for
				// the entire wait. Surface it as a phase so the user knows Claude is
				// connected and thinking.
				if sid, ok := evt["session_id"].(string); ok && sid != "" {
					out.sessionID = sid
				}
				sink.emit(store.LogLine{Type: "phase", Content: "🤖 Claude 已连接，正在思考…"})
			case "thinking_tokens":
				// Third-party proxy models (e.g. zai-org/glm) don't stream text
				// token-by-token; they batch everything into the final assistant event.
				// But they DO stream thinking_tokens incrementally, giving us a
				// heartbeat we can use to show progress. Report every 50 tokens so
				// the user sees live activity instead of a frozen spinner.
				if tokens, ok := evt["estimated_tokens"].(float64); ok {
					t := int(tokens)
					if t-lastThinkingReport >= 50 {
						lastThinkingReport = t
						sink.emit(store.LogLine{Type: "phase", Content: fmt.Sprintf("🤔 模型思考中… (%d tokens)", t)})
					}
				}
			}
		case "stream_event":
			// stream-json emits incremental content_block_delta events as Claude
			// generates text token-by-token. Surfacing these gives the user
			// real-time output instead of waiting for the batched "assistant" event.
			inner, _ := evt["event"].(map[string]interface{})
			if inner == nil {
				continue
			}
			innerType, _ := inner["type"].(string)
			switch innerType {
			case "content_block_delta":
				delta, _ := inner["delta"].(map[string]interface{})
				if delta == nil {
					continue
				}
				deltaType, _ := delta["type"].(string)
				switch deltaType {
				case "text_delta":
					text, _ := delta["text"].(string)
					if text == "" {
						continue
					}
					out.hadStreamEvents = true
					out.lastMessageText += text
					sink.emit(store.LogLine{Type: "message", Content: text})
					if phaseSink != nil {
						phaseSink(text)
					}
				case "thinking_delta":
					// Reasoning is stored for the sub-task report, not streamed to the log.
					th, _ := delta["thinking"].(string)
					tk.addDelta(th)
				case "input_json_delta":
					// tool input being assembled — not surfaced to the client
				}
			case "content_block_start":
				// A new tool_use block starting.
				//
				// It used to emit a BARE tool label here ("calling tool X",
				// no input). That produced the SAME tool call twice in the
				// live log: once bare from this event and once with full
				// input from the "assistant" event that carries the
				// complete message. The user saw each tool twice.
				//
				// The "assistant" event always carries the tool_use block
				// with its full input, so the single emission there is
				// both complete and unique. Nothing is emitted here.
				continue
			}
		case "assistant":
			// The model was reached — record it so the post-mortem can tell
			// "the request never left the machine" from "it was sent and the
			// reply never came".
			out.sawAssistant = true
			// The HONEST signal: only an assistant message proves the model
			// actually produced something. sawAssistant is also set by the
			// result branch, so it cannot answer that question.
			out.sawAssistantMsg = true
			// The "assistant" event is a batched summary of the full turn. When the
			// model supports streaming (stream_event/content_block_delta), text is
			// already delivered incrementally and we skip it here. When the model
			// does NOT emit stream_event (e.g. third-party proxy models), the
			// assistant event carries the only copy of the text, so we emit it now.
			// We track whether any stream_event text arrived to decide which path to take.
			msg, _ := evt["message"].(map[string]interface{})
			// The message carries the model id the API actually served — capture
			// it so the recorded token_usage row matches a model in the config's
			// price list (used for cost attribution; overrides the pre-dispatch
			// role-config model at the result event below).
			if m, ok := msg["model"].(string); ok {
				out.actualModel = m
			}
			content, _ := msg["content"].([]interface{})
			for _, block := range content {
				b, _ := block.(map[string]interface{})
				switch b["type"] {
				case "thinking":
					th, _ := b["thinking"].(string)
					tk.addBlock(th)
				case "tool_use":
					toolName, _ := b["name"].(string)
					input, _ := b["input"].(map[string]interface{})
					// Destructive-command guard: veto the tool call BEFORE its
					// result can come back, then kill the process group so the
					// child cannot retry or work around it. The reason string
					// becomes the run's terminal error (see the break below).
					if guard != nil {
						if reason := guard.GuardToolUse(toolName, input); reason != "" {
							log.Printf("[%s] guard blocked tool %s: %s", scope, toolName, reason)
							out.errMsg = reason
							out.stdoutEnded = "guard"
							killReason.set(killReasonGuard)
							killProcessGroup(cmd)
							break // out of the content-block loop
						}
					}
					// Capture the plan file content from a plan-mode Write to
					// ~/.claude/plans/*.md. The assistant event carries the complete
					// tool_use input (unlike stream_event input_json_delta which is
					// fragmentary), so this is the authoritative source.
					if toolName == "Write" && input != nil {
						if fp, ok := input["file_path"].(string); ok {
							if strings.Contains(filepath.ToSlash(fp), "/.claude/plans/") && strings.HasSuffix(fp, ".md") {
								if c, ok := input["content"].(string); ok && c != "" {
									out.planContent = c
								}
							}
							// Primary orchestration channel: the developer main
							// agent is asked to Write its decomposition to
							// .novaworkbench/subtasks.json. Capture the content
							// from the structured tool_use input instead of
							// parsing the assistant's free text.
							if strings.HasSuffix(filepath.ToSlash(fp), "/"+subTasksFileRelPath) {
								if c, ok := input["content"].(string); ok && c != "" {
									out.subTasksJSON = c
								}
							}
						}
					}
					// Fallback plan capture for plan mode: instead of writing
					// the plan to ~/.claude/plans/*.md, Claude may hand it
					// straight to the plan-approval tool, whose input carries
					// the full Markdown. Without this the design would be lost
					// (out.planContent empty → "Claude 未返回结果"). Guarded on
					// planContent being empty so a real plan-file Write always
					// wins — it is the authoritative full document.
					if isExitPlanTool(toolName) && out.planContent == "" && input != nil {
						if pl, ok := input["plan"].(string); ok && pl != "" {
							out.planContent = pl
							log.Printf("[%s] captured %s tool_use plan=%d bytes", scope, toolName, len(pl))
						}
					}
					// Harvest the touched path/pattern for the "was the injected
					// knowledge actually used?" evaluation (cheap: no LLM call, just
					// string capture from events that are already flowing).
					if p := inputToolPath(toolName, input); p != "" {
						out.toolFiles = append(out.toolFiles, p)
					}
					// Emit the tool call WITH its full input.
					//
					// The bare label that used to come from the
					// content_block_start event is gone, so this is the
					// ONE line per tool call. It is emitted even when
					// stream events were delivered — the assistant event
					// and the stream events describe the same tool call,
					// and only the assistant event has the input.
					sink.emit(store.LogLine{Type: "tool_call", Content: toolCallLabel(toolName, input)})
				case "text":
					// Only emit if we never received stream_event deltas for this turn,
					// i.e. the model batches everything into the assistant event.
					if !out.hadStreamEvents {
						text, _ := b["text"].(string)
						if text != "" {
							out.lastMessageText = text
							sink.emit(store.LogLine{Type: "message", Content: text})
							if phaseSink != nil {
								phaseSink(text)
							}
							// Also accumulate into streamText as a tier-3 fallback
							// for finalizeWikiRun (finalResult is the CLI's "result"
							// event field, which is empty in plan mode).
							out.streamText += text
						}
					}
				case "tool_result":
					// Anthropic stream-json emits tool_use and tool_result
					// blocks in array order: every tool_use is followed by its
					// matching tool_result. Surface the result so the user can
					// see what the tool returned (not just the label emitted
					// by the tool_use branch above). toolResultMax<=0 falls
					// back to the historical 200-byte ceiling; SubTaskRunner
					// passes 4096.
					if c := toolResultContentMax(b, toolResultMax); c != "" {
						sink.emit(store.LogLine{Type: "tool_result", Content: c})
					}
				}
			}
			tk.endTurn()
		case "result":
			out.sawAssistant = true
			out.resultEventSeen = true
			subtype, _ := evt["subtype"].(string)
			out.resultSubtype = subtype
			if v, ok := evt["num_turns"].(float64); ok {
				out.numTurns = int(v)
			}
			// The CLI sometimes emits subtype:"success" even when the upstream
			// proxy rejected the request — it carries api_error_status (a number),
			// is_error:true, terminal_reason:"api_error", and a "result" of
			// "API Error: 400 ...". Treat those as failures so the error surfaces
			// via SSE instead of being returned as if it were the model's output.
			apiErrStatus := 0.0
			if v, ok := evt["api_error_status"].(float64); ok {
				apiErrStatus = v
			}
			isErr, _ := evt["is_error"].(bool)
			terminalReason, _ := evt["terminal_reason"].(string)
			out.resultStopReason = terminalReason
			if out.resultStopReason == "" {
				out.resultStopReason, _ = evt["stop_reason"].(string)
			}
			realSuccess := subtype == "success" && !isErr &&
				terminalReason != "api_error" && apiErrStatus == 0
			if realSuccess {
				out.finalResult, _ = evt["result"].(string)
				// The "result" event repeats the assistant's final text,
				// which was already streamed as "message" lines. Remember
				// whether the two are identical so the emitter can skip
				// the duplicate "result" line.
				out.resultRepeatsLastMessage = out.finalResult != "" &&
					strings.TrimSpace(out.finalResult) == strings.TrimSpace(out.lastMessageText)
				if out.finalResult == "" {
					// The CLI said "success" and produced NOTHING. This is
					// the shape of a turn that was eaten by an inherited
					// system notification before the model was ever asked
					// (a forked session inheriting an unfinished background
					// command). Log the RAW event — it is the only evidence
					// of what the CLI actually reported, and it used to be
					// dropped on the floor (only the failure branch logged).
					out.emptyResult = true
					log.Printf("[%s] claude result event (empty result): %s", scope, truncateStr(line, 800))
				}
			} else {
				out.errMsg, out.errKind = claudeResultError(scope, evt)
				if isStaleSessionError(evt, stderrBuf.String()) {
					out.staleSession = true
					log.Printf("[%s] stale --resume detected (session not on disk)", scope)
				}
			}
			// Override the pre-dispatch model with the API-returned one so the
			// recorded row costs against the right model entry. No-op when the
			// proxy didn't report a model (fall back to the effective model).
			if out.actualModel != "" && uctx != nil {
				uctx.Model = out.actualModel
			}
			// Record token usage from the result event (success or failure —
			// tokens are consumed either way). Best-effort: recordFrom swallows
			// all errors so a DB hiccup can never break the claude stream.
			uctx.recordFrom(evt)

			// Stash the same counts onto the outcome so handlers (compress-
			// context, future telemetry) can read the cost of THIS turn
			// without going back to the original stream event.
			if inTok, outTok, cc, cr, ok := llm.ParseStreamUsage(evt); ok {
				out.lastUsage = lastUsageSnapshot{
					InputTokens:         inTok,
					OutputTokens:        outTok,
					CacheCreationTokens: cc,
					CacheReadTokens:     cr,
				}
			}

			// Mirror the same usage data through SSE so the wizard chat panel
			// can render a live "上下文 X%" bar without polling /api/usage/*.
			// We emit even on failure paths (realSuccess==false) because the
			// model still spent tokens before erroring out — those tokens
			// count against the user's budget just the same. Only skip when
			// the event carried no usage at all (ParseStreamUsage.ok=false).
			if sink != nil && uctx != nil {
				if inTok, outTok, cc, cr, ok := llm.ParseStreamUsage(evt); ok && (inTok+outTok+cc+cr) > 0 {
					modelName := uctx.Model
					if modelName == "" {
						modelName = out.actualModel
					}
					payload := usagePayload(uctx.Step, modelName, inTok, outTok, cc, cr)
					if b, mErr := json.Marshal(payload); mErr == nil {
						sink.emit(store.LogLine{Type: "usage", Content: string(b)})
						// Same payload, second outlet: persist into the
						// requirements.usage_snapshots blob so the frontend can
						// seed its usage bars from the Requirement GET and
						// survive a page refresh / panel collapse instead of
						// dropping to 0%. snapshotStep maps the usage step to
						// the wizard session; "" (compress_* turns) skips. The
						// closure swallows its own errors — never breaks the
						// stream. The SSE payload carries `step` (the usage
						// label) while the snapshot is keyed by session, so we
						// rebuild the snapshot value without `step`.
						if uctx.PersistSnapshot != nil {
							if key := snapshotStep(uctx.Step); key != "" {
								snap := usagePayload("", modelName, inTok, outTok, cc, cr)
								if sb, sErr := json.Marshal(snap); sErr == nil {
									uctx.PersistSnapshot(key, string(sb))
								}
							}
						}
					}
				}
			}
			gotResult = true
		case "error":
			// stream-json sometimes emits a top-level error event before any
			// result/system (e.g. claude CLI exited non-zero on startup, auth
			// rejected at the proxy, model rejected, network DNS failure).
			// Without this case the error body is silently dropped and the
			// EOF branch only knows lastEventType="error" — leaving the user
			// guessing among "API hung", "401", "OOM", "argv truncated". The
			// CLI and any relay both use a string `error` field; some
			// payloads nest it as an object with a `message` sub-field, so
			// accept both shapes.
			msg := extractStreamError(evt)
			if msg != "" {
				if out.errMsg == "" {
					out.errMsg = msg
					// Classify here too: the CLI can report the truncated
					// reply as a top-level error event instead of a failed
					// "result" event. No hint is appended here — the message
					// already carries the worker's stderr / exit-code digest,
					// and claudeResultError is the single place that appends
					// the Chinese guidance.
					if out.errKind == "" {
						out.errKind, _ = classifyClaudeFailure(msg)
					}
				}
				sink.emit(store.LogLine{Type: "error", Content: msg})
			}
		}
		if gotResult {
			break
		}
	}

	// Why did the stdout scan loop stop? Without this the post-mortem only
	// knows "exit status 143", which says nothing about who killed the CLI.
	if serr := scanner.Err(); serr != nil {
		out.scanErr = serr.Error()
		out.stdoutEnded = "scan-error"
	} else if out.stdoutEnded == "" {
		if gotResult {
			out.stdoutEnded = "result"
		} else {
			out.stdoutEnded = "eof"
		}
	}

	// Stop the stall watchdog before tearing the process group down.
	close(watchdogBeats)
	<-watchdogDone
	// The external heartbeat channel is NOT closed here. runClaudeStream
	// does not own it — the caller does — and a caller may legitimately
	// reuse it across several runs (the stage Q&A path retries a stale
	// session in the same job). Closing it here would panic on the second
	// run's first beat. The channel's consumer stops on ctx cancellation
	// instead (see llm.rollingCtx / newStageRun, which both select on
	// ctx.Done()).

	// Two different teardown shapes, on purpose:
	//
	//   success path — the CLI already delivered its result. It may still be
	//     alive (the proxy held the connection open) and tool/MCP
	//     grandchildren may still hold the stdout pipe open, so we kill the
	//     group to unblock cmd.Wait(). The exit code is not consulted here
	//     (finalResult is already set), so this kill is harmless.
	//
	//   failure path — the stream ended without a result. We must NOT kill
	//     first and then report the exit code: the Claude CLI treats SIGTERM
	//     as a *normal* exit (code 143), and the only local SIGTERM source is
	//     our own teardown kill. Killing first therefore rewrote every early
	//     exit into a bogus "Claude 异常退出: exit status 143" that blamed the
	//     CLI for our own SIGTERM. Instead we give the CLI a short grace
	//     window to exit on its own, so its exit code is its own truth; only
	//     if it is still alive do we terminate it — and then we say so.
	var waitErr error
	if gotResult {
		// The CLI already handed us its verdict; it may still be alive
		// (the proxy kept the connection open) and tool/MCP grandchildren
		// may still hold the stdout pipe open, so we terminate the group to
		// unblock cmd.Wait(). That kill is OURS: the CLI's SIGTERM handler
		// exits 143, and reporting that as "Claude 异常退出" blamed the CLI
		// for our own signal. Recording the reason keeps the diagnostic
		// honest (终止原因=post-result).
		killReason.set(killReasonPostResult)
		killProcessGroup(cmd)
		waitErr = cmd.Wait()
	} else {
		waitCh := make(chan error, 1)
		go func() { waitCh <- cmd.Wait() }()
		select {
		case waitErr = <-waitCh:
			// The CLI exited on its own — killReason stays empty and the
			// exit code is genuinely the CLI's.
		case <-time.After(streamExitGrace):
			killReason.set(killReasonTeardown)
			killProcessGroup(cmd)
			select {
			case waitErr = <-waitCh:
			case <-time.After(streamExitHardGrace):
				// The CLI ignored SIGTERM — force it so the caller never
				// hangs on a wedged child.
				if cmd.Process != nil {
					_ = cmd.Process.Kill()
				}
				waitErr = <-waitCh
			}
		}
	}

	out.killReason = killReason.get()
	out.elapsed = time.Since(runStart)
	out.stderrText = strings.TrimSpace(stderrBuf.String())

	if waitErr != nil {
		stderrTrim := out.stderrText
		log.Printf("[%s] claude exited: %v stderr=%s | elapsed=%s events=%d last=%s stdout=%s killReason=%s scanErr=%s assistant=%t empty=%t subtype=%s turns=%d",
			scope, waitErr, stderrTrim, out.elapsed.Round(time.Millisecond), out.streamEventCount,
			emptyAsDash(out.lastEventType), emptyAsDash(out.stdoutEnded),
			emptyAsDash(out.killReason), emptyAsDash(out.scanErr), out.sawAssistant,
			out.emptyResult, emptyAsDash(out.resultSubtype), out.numTurns)
		// A non-zero exit is only fatal if we never got a result; some error
		// events still carry a usable result field. The wording distinguishes
		// "we terminated it" from "it died on its own", so the UI can show a
		// dedicated banner instead of blaming the CLI for our SIGTERM.
		if out.finalResult == "" && out.errMsg == "" {
			wasStalled := out.stalledByWatchdog.Load()
			// Did OUR deadline fire? The stage ctx is cancelled either by the
			// activity-based idle window (errStageIdle) or by the absolute
			// cap (DeadlineExceeded). Both arrive as a SIGKILL that is
			// indistinguishable from an external kill — so without asking
			// the ctx, a run we terminated ourselves was reported as
			// 终止原因=none, i.e. nobody was accountable for it.
			//
			// This is what made the 30-minute wall invisible: the message
			// said "Claude 异常退出" and blamed the CLI for a run that was
			// actively streaming output at the moment it died.
			ctxIdle := false
			ctxDeadline := false
			if cfg.ctx != nil && cfg.ctx.Err() != nil {
				switch {
				case errors.Is(context.Cause(cfg.ctx), errStageIdle):
					ctxIdle = true
				case errors.Is(cfg.ctx.Err(), context.DeadlineExceeded):
					ctxDeadline = true
				}
			}
			switch {
			case gotResult && out.emptyResult:
				// The CLI delivered its terminal result event and the event
				// said "success" — with an EMPTY body. That is not a crash:
				// the turn was consumed before the model was ever asked (an
				// inherited system notification ate it), and the exit code
				// that comes along is the one WE produced by terminating the
				// process group during teardown.
				out.errMsg = emptyResultMessage(out, exitCodeOf(waitErr), stderrTrim)
			case ctxIdle:
				killReason.set(killReasonIdleTimeout)
				out.killReason = killReason.get()
				out.IdleTimeoutHit = true
				out.errMsg = fmt.Sprintf("本地 Claude 连续 %v 没有输出，触发 idle 超时被中止（收到 %d 个事件，最后事件类型=%q）；不是 Claude 崩溃。",
					stageIdleTimeout(), out.eventCount, emptyAsDash(out.lastEventType))
			case ctxDeadline:
				killReason.set(killReasonHardTimeout)
				out.killReason = killReason.get()
				out.errMsg = fmt.Sprintf("本地 Claude 达到总时长上限（%v）被中止；不是 Claude 崩溃。", stageMaxTotalTimeout())
			default:
				// Idle-timeout heuristic: the rolling ctx in llm.GenerateCode
				// propagates cancel via exec.CommandContext → SIGKILL → exit code
				// 137 (128+SIGKILL). If we never tripped the stall watchdog but
				// the kernel signaled SIGKILL and there was genuine stream
				// activity before the silence, surface the "idle 超时" message
				// instead of "异常退出" so the UI's banner / error_kind branch
				// can pick a dedicated diagnostic.
				//
				// The killReason check matters: when *we* killed the child (hard
				// timeout → ctx cancel → SIGKILL), the SIGKILL is our own doing,
				// not evidence of stream idleness.
				idleHit := false
				if !wasStalled && out.killReason == "" && out.eventCount > 0 {
					if exitErr, ok := waitErr.(*exec.ExitError); ok {
						if ws, ok := exitErr.Sys().(syscall.WaitStatus); ok {
							if ws.Signaled() && ws.Signal() == syscall.SIGKILL {
								idleHit = true
							}
						}
					}
				}
				if idleHit {
					out.IdleTimeoutHit = true
					out.errMsg = fmt.Sprintf("本地 Claude 在收到 %d 个事件后连续静默，触发 idle 超时；最后事件类型=%q", out.eventCount, emptyAsDash(out.lastEventType))
				} else {
					out.errMsg = terminationMessage(out, stallTimeout, waitErr, stderrTrim)
				}
			}
		}
	}
	// The CLI can also exit CLEANLY (code 0) after an empty result event. The
	// block above only runs when waitErr != nil, so cover that shape here:
	// an empty result is still "no answer", never "the CLI crashed".
	if out.finalResult == "" && out.errMsg == "" && out.emptyResult {
		out.errMsg = emptyResultMessage(out, exitCodeOf(waitErr), out.stderrText)
	}
	// Re-check staleness against stderr in case the CLI printed the error there
	// instead of emitting a result event.
	if !out.staleSession && isStaleSessionError(nil, stderrBuf.String()) {
		out.staleSession = true
	}
	if out.staleSession && out.errMsg == "" {
		out.errMsg = "分析对话会话已过期"
	}
	tk.finish(&out)
	return out
}

// parseStreamJSONFromReader is the io.Reader-only counterpart of
// runClaudeStream. It scans NDJSON events off the supplied reader and emits
// the same LogLine shape the local path uses (phase / tool_call / message /
// usage / knowledge_result). It does NOT own a subprocess; the caller is
// responsible for piping the remote claude's stdout into r and closing it
// after the remote command exits.
//
// All heavy lifting (event dispatch, model pinning, token recording, usage
// persistence) is mirrored from runClaudeStream so the resulting
// claudeStreamOutcome is interchangeable. The differences are:
//   - no process group / killProcessGroup — the remote shell is the parent's
//     equivalent and we don't have access to its pgid over SSH
//   - no stall watchdog — rolling ctx is enforced in the caller via
//     newRollingCtx; parseStreamJSONFromReader sends one heartbeat per
//     NDJSON line so the caller's idle timer resets on activity. The
//     caller still owns closing the underlying io.Reader on cancel.
//   - no stderr fallback for staleness detection (we never see the remote
//     stderr in this scope)
//
// ctx is consulted only in the EOF branch to differentiate an idle-timeout
// cancel from a real remote crash. heartbeats may be nil (legacy callers);
// the EOF branch treats nil heartbeats as "no rolling ctx in play".
func parseStreamJSONFromReader(ctx context.Context, r io.Reader, sink streamSink, scope string, uctx *usageCtx, heartbeats chan<- struct{}) claudeStreamOutcome {
	var out claudeStreamOutcome
	var tk thinkingCollector
	scanner := bufio.NewScanner(r)
	scanner.Buffer(make([]byte, 256*1024), 4*1024*1024)
	// Track the first few non-JSON lines so the postmortem in runRemoteCoding
	// can show what claude actually printed before the EOF (claude CLI often
	// emits a warning or an error message on stdout/stderr that isn't valid
	// NDJSON — e.g. "NotLoggedIn", "SyntaxError", or proxy banner lines).
	var firstNonJSON []string
	// Close heartbeats on return so the caller's watchdog goroutine exits
	// even when we never reach the EOF branch (e.g. an early result event).
	defer func() {
		if heartbeats != nil {
			close(heartbeats)
		}
	}()
	for scanner.Scan() {
		// Non-blocking heartbeat: only "new events arriving" matters, not beat rate.
		if heartbeats != nil {
			select {
			case heartbeats <- struct{}{}:
			default:
			}
		}
		out.eventCount++
		line := scanner.Text()
		if line == "" {
			continue
		}
		var evt map[string]interface{}
		if err := json.Unmarshal([]byte(line), &evt); err != nil {
			if strings.TrimSpace(line) != "" {
				log.Printf("[%s] non-json line: %s", scope, truncateStr(line, 500))
				if len(firstNonJSON) < 3 {
					firstNonJSON = append(firstNonJSON, truncateStr(line, 240))
				}
			}
			continue
		}
		evtType, _ := evt["type"].(string)
		out.lastEventType = evtType
		switch evtType {
		case "system":
			sub, _ := evt["subtype"].(string)
			switch sub {
			case "init":
				if sid, ok := evt["session_id"].(string); ok && sid != "" {
					out.sessionID = sid
				}
				sink.emit(store.LogLine{Type: "phase", Content: "🤖 Claude 已连接（远程），正在思考…"})
			case "thinking_tokens":
				if tokens, ok := evt["estimated_tokens"].(float64); ok {
					sink.emit(store.LogLine{Type: "phase", Content: fmt.Sprintf("🤔 模型思考中… (%d tokens)", int(tokens))})
				}
			}
		case "stream_event":
			out.streamEventCount++
			out.lastEventType = "stream_event"
			inner, _ := evt["event"].(map[string]interface{})
			if inner == nil {
				continue
			}
			switch inner["type"] {
			case "content_block_delta":
				delta, _ := inner["delta"].(map[string]interface{})
				if delta == nil {
					continue
				}
				switch delta["type"] {
				case "text_delta":
					text, _ := delta["text"].(string)
					if text != "" {
						out.hadStreamEvents = true
						out.lastMessageText += text
						sink.emit(store.LogLine{Type: "message", Content: text})
						// Also accumulate into streamText as a tier-3 fallback
						// for finalizeWikiRun (finalResult is the CLI's "result"
						// event field, which is empty in plan mode).
						out.streamText += text
					}
				case "thinking_delta":
					th, _ := delta["thinking"].(string)
					tk.addDelta(th)
				}
			case "content_block_start":
				// The bare tool label that used to be emitted here is
				// gone — the "assistant" event carries the same tool call
				// WITH its input, and emitting both showed every tool
				// twice in the live log. See the runClaudeStream twin.
				continue
			}
		case "assistant":
			out.sawAssistant = true
			out.sawAssistantMsg = true
			msg, _ := evt["message"].(map[string]interface{})
			if m, ok := msg["model"].(string); ok {
				out.actualModel = m
			}
			content, _ := msg["content"].([]interface{})
			for _, block := range content {
				b, _ := block.(map[string]interface{})
				switch b["type"] {
				case "thinking":
					th, _ := b["thinking"].(string)
					tk.addBlock(th)
				case "tool_use":
					toolName, _ := b["name"].(string)
					input, _ := b["input"].(map[string]interface{})
					if toolName == "Write" && input != nil {
						if fp, ok := input["file_path"].(string); ok {
							if strings.Contains(filepath.ToSlash(fp), "/.claude/plans/") && strings.HasSuffix(fp, ".md") {
								if c, ok := input["content"].(string); ok && c != "" {
									out.planContent = c
								}
							}
						}
					}
					// Same plan-approval-tool fallback as the local path (see
					// runClaudeStream) so a remote architect-design run on an
					// Agent Server captures the plan identically.
					if isExitPlanTool(toolName) && out.planContent == "" && input != nil {
						if pl, ok := input["plan"].(string); ok && pl != "" {
							out.planContent = pl
							log.Printf("[%s] captured %s tool_use plan=%d bytes", scope, toolName, len(pl))
						}
					}
					if p := inputToolPath(toolName, input); p != "" {
						out.toolFiles = append(out.toolFiles, p)
					}
					// The ONE line per tool call — see the runClaudeStream
					// twin for why the bare label was removed.
					sink.emit(store.LogLine{Type: "tool_call", Content: toolCallLabel(toolName, input)})
				case "text":
					if !out.hadStreamEvents {
						if text, _ := b["text"].(string); text != "" {
							out.lastMessageText = text
							sink.emit(store.LogLine{Type: "message", Content: text})
							// Also accumulate into streamText (mirror of the
							// local-path text branch above) so the wiki tier-3
							// fallback works for Agent Server runs too.
							out.streamText += text
						}
					}
				case "tool_result":
					if c := toolResultContentDefault(b); c != "" {
						sink.emit(store.LogLine{Type: "tool_result", Content: c})
					}
				}
			}
			tk.endTurn()
		case "result":
			subtype, _ := evt["subtype"].(string)
			out.resultEventSeen = true
			out.resultSubtype = subtype
			if v, ok := evt["num_turns"].(float64); ok {
				out.numTurns = int(v)
			}
			apiErrStatus := 0.0
			if v, ok := evt["api_error_status"].(float64); ok {
				apiErrStatus = v
			}
			isErr, _ := evt["is_error"].(bool)
			terminalReason, _ := evt["terminal_reason"].(string)
			out.resultStopReason = terminalReason
			realSuccess := subtype == "success" && !isErr &&
				terminalReason != "api_error" && apiErrStatus == 0
			if realSuccess {
				out.finalResult, _ = evt["result"].(string)
				// The "result" event repeats the assistant's final text —
				// see the runClaudeStream twin.
				out.resultRepeatsLastMessage = out.finalResult != "" &&
					strings.TrimSpace(out.finalResult) == strings.TrimSpace(out.lastMessageText)
				if out.finalResult == "" {
					out.emptyResult = true
				}
			} else {
				out.errMsg, out.errKind = claudeResultError(scope, evt)
				if isStaleSessionError(evt, "") {
					out.staleSession = true
				}
			}
			if out.actualModel != "" && uctx != nil {
				uctx.Model = out.actualModel
			}
			uctx.recordFrom(evt)
			if inTok, outTok, cc, cr, ok := llm.ParseStreamUsage(evt); ok {
				out.lastUsage = lastUsageSnapshot{InputTokens: inTok, OutputTokens: outTok, CacheCreationTokens: cc, CacheReadTokens: cr}
				if uctx != nil && (inTok+outTok+cc+cr) > 0 {
					modelName := uctx.Model
					if modelName == "" {
						modelName = out.actualModel
					}
					payload := usagePayload(uctx.Step, modelName, inTok, outTok, cc, cr)
					if b, mErr := json.Marshal(payload); mErr == nil {
						sink.emit(store.LogLine{Type: "usage", Content: string(b)})
						if uctx.PersistSnapshot != nil {
							if key := snapshotStep(uctx.Step); key != "" {
								snap := usagePayload("", modelName, inTok, outTok, cc, cr)
								if sb, sErr := json.Marshal(snap); sErr == nil {
									uctx.PersistSnapshot(key, string(sb))
								}
							}
						}
					}
				}
			}
			tk.finish(&out)
			return out
		case "error":
			// nova-agent-worker emits {type:"error", error:"..."} when the
			// spawned claude CLI exits non-zero during initialization (auth
			// rejected at the proxy, DNS to api.anthropic.com failed, model
			// rejected, etc.). Without this case the body is dropped and
			// the EOF branch only knows lastEventType="error" — surfacing
			// the generic hint about API unreachable / OOM / argv
			// truncation, none of which pinpoints the actual cause. Accept
			// both string and object {message:...} shapes since the CLI
			// and any relay disagree.
			msg := extractStreamError(evt)
			if msg != "" {
				if out.errMsg == "" {
					out.errMsg = msg
					// Classify here too: the CLI can report the truncated
					// reply as a top-level error event instead of a failed
					// "result" event. No hint is appended here — the message
					// already carries the worker's stderr / exit-code digest,
					// and claudeResultError is the single place that appends
					// the Chinese guidance.
					if out.errKind == "" {
						out.errKind, _ = classifyClaudeFailure(msg)
					}
				}
				sink.emit(store.LogLine{Type: "error", Content: msg})
			}
		case "log":
			// nova-agent-worker emits {type:"log", content:"..."} right before
			// spawning claude, carrying the exact command (auth token already
			// redacted) so a remote coding run is debuggable from the job panel
			// without SSHing into the agent host. Show it as a plain message.
			if content, _ := evt["content"].(string); content != "" {
				sink.emit(store.LogLine{Type: "message", Content: content})
			}
		}
	}
	// EOF without a result event — the remote claude exited before
	// completing the turn (network drop, etc.). The diagnostic now includes
	// stream-event count + last event type + any non-JSON preamble so the
	// user can tell "API hung silently after init" from "claude crashed
	// before producing anything".
	//
	// When ctx was cancelled while we still had stream activity (idle
	// rolling-ctx fired), surface a dedicated "idle 超时" message so the
	// user can distinguish "the remote Claude actually went silent" from
	// "the upstream truly died (OOM, network, argv truncation)".
	scanErr := scanner.Err()
	idleTimeoutHit := ctx != nil && ctx.Err() == context.Canceled && out.streamEventCount > 0
	if out.finalResult == "" && out.errMsg == "" {
		if out.emptyResult {
			// The remote CLI delivered a terminal result event with an
			// empty body — not a stream interruption. Say so instead of
			// blaming the network.
			out.errMsg = emptyResultMessage(out, 0, "")
		} else {
			var summary string
			if idleTimeoutHit {
				summary = fmt.Sprintf("远程 Claude 在收到 %d 个 stream_event 后连续静默，触发 idle 超时（context.Canceled）；最后事件类型=%q", out.streamEventCount, out.lastEventType)
				out.IdleTimeoutHit = true
			} else if out.streamEventCount == 0 {
				summary = fmt.Sprintf("已收到 %d 个 NDJSON 事件（system/init 也未出现），最后类型=%q", out.eventCount, out.lastEventType)
			} else {
				summary = fmt.Sprintf("已收到 %d 个 NDJSON 事件，含 %d 个 stream_event（Claude 在输出文本/工具过程中断），最后类型=%q", out.eventCount, out.streamEventCount, out.lastEventType)
			}
			if len(firstNonJSON) > 0 {
				summary += "；非 JSON 前导输出: " + strings.Join(firstNonJSON, " | ")
			}
			if scanErr != nil {
				summary += "；scanner 错误: " + scanErr.Error()
			}
			closer := "）。最常见原因：Agent 服务器无法访问 api.anthropic.com（超时/DNS/防火墙），或 claude 进程崩溃/被 OOM kill，或 sshd exec argv 限制触发命令字符串被截断。"
			if idleTimeoutHit {
				closer = "）。可能原因：Agent 服务器侧 claude 进程输出阻塞；调高 NOVA_AGENT_IDLE_TIMEOUT 或 NOVA_AGENT_MAX_TOTAL_TIMEOUT。"
			}
			out.errMsg = "远程 Claude 未返回结果（流中断 — " + summary + closer
		}
	}
	tk.finish(&out)
	return out
}

// logClaudeEnvConfig logs where the claude run's auth/config travels: the
// --settings JSON flag (values redacted — see logClaudeCmd) plus the presence
// of any auth keys left on the process env, which should be ABSENT when a
// pin is configured (localEnv strips them so --settings is the single source).
// Never logs values, only presence, so secrets stay out of the logs.
func logClaudeEnvConfig(scope string, cmd *exec.Cmd) {
	has := func(k string) bool {
		for _, kv := range cmd.Env {
			if key, _, _ := strings.Cut(kv, "="); key == k {
				return true
			}
		}
		return false
	}
	hasSettingsFlag := false
	for _, a := range cmd.Args {
		if a == "--settings" {
			hasSettingsFlag = true
			break
		}
	}
	log.Printf("[%s] claude config: --settings flag=%v env ANTHROPIC_AUTH_TOKEN=%v ANTHROPIC_BASE_URL=%v ANTHROPIC_API_KEY=%v",
		scope, hasSettingsFlag, has("ANTHROPIC_AUTH_TOKEN"), has("ANTHROPIC_BASE_URL"), has("ANTHROPIC_API_KEY"))
}

// logClaudeExecDiag dumps a diagnostic snapshot of the binary Go is about to
// exec. The single-line ENOENT returned by cmd.Start() is one of the most
// misleading errors in Go/Linux — the kernel returns ENOENT for at least
// half a dozen distinct causes (file missing, symlink target missing, ELF
// PT_INTERP missing, shebang script interpreter missing, noexec mount, …).
// When the next deploy hits this, we need enough raw state in the log to
// pinpoint the cause without another round-trip. Always log BEFORE Start so
// the failure case still gets the snapshot.
//
// NUL scan: the most subtle EINVAL comes from a NUL byte in argv/env/Dir
// (syscall.ByteSliceFromString rejects NUL before fork). Go's error text
// blames the binary, not the payload — so we walk the command surface
// here and log the first NUL hit per slot (index, prev token, byte offset).
func logClaudeExecDiag(scope string, cmd *exec.Cmd) {
	if cmd.Path == "" {
		log.Printf("[%s] exec diag: cmd.Path is empty (LookPath must have failed earlier)", scope)
		return
	}
	// Total argv + env byte counts — distinguishes E2BIG (argv too large)
	// from EINVAL (any NUL) when the kernel error alone is ambiguous.
	argsBytes, envBytes := 0, 0
	for _, a := range cmd.Args {
		argsBytes += len(a)
	}
	for _, e := range cmd.Env {
		envBytes += len(e)
	}
	log.Printf("[%s] exec diag: cmd.Path=%q args=%d (bytes=%d) env=%d (bytes=%d)", scope, cmd.Path, len(cmd.Args), argsBytes, len(cmd.Env), envBytes)

	// NUL scan — first-hit-per-slot keeps the log readable on bad input.
	for i, a := range cmd.Args {
		if idx := strings.IndexByte(a, 0); idx >= 0 {
			prev := ""
			if i > 0 {
				prev = cmd.Args[i-1]
			}
			log.Printf("[%s] exec diag: NUL in args[%d] (prev=%q) at byte offset %d, len=%d", scope, i, prev, idx, len(a))
		}
	}
	for i, e := range cmd.Env {
		if idx := strings.IndexByte(e, 0); idx >= 0 {
			key, _, _ := strings.Cut(e, "=")
			log.Printf("[%s] exec diag: NUL in env[%d] (key=%q) at byte offset %d, len=%d", scope, i, key, idx, len(e))
		}
	}
	if cmd.Dir != "" {
		if idx := strings.IndexByte(cmd.Dir, 0); idx >= 0 {
			log.Printf("[%s] exec diag: NUL in cmd.Dir at byte offset %d, len=%d", scope, idx, len(cmd.Dir))
		}
	}

	// 1. LookPath — does Go itself still find the path it just resolved?
	if _, err := exec.LookPath(cmd.Path); err != nil {
		log.Printf("[%s] exec diag: LookPath(%q) failed: %v", scope, cmd.Path, err)
	}

	// 2. Resolve symlinks — the kernel uses the resolved path for exec().
	resolved, err := filepath.EvalSymlinks(cmd.Path)
	if err != nil {
		log.Printf("[%s] exec diag: EvalSymlinks(%q) failed: %v", scope, cmd.Path, err)
		resolved = cmd.Path
	} else {
		log.Printf("[%s] exec diag: resolved=%q", scope, resolved)
	}

	// 3. stat the resolved file so we can see mode (regular vs dir vs
	// symlink loop), size, mtime.
	if info, err := os.Stat(resolved); err != nil {
		log.Printf("[%s] exec diag: stat(%q) failed: %v", scope, resolved, err)
	} else {
		mode := info.Mode()
		kind := "other"
		switch {
		case mode.IsRegular():
			kind = "regular"
		case mode.IsDir():
			kind = "DIRECTORY (exec will fail)"
		}
		log.Printf("[%s] exec diag: stat kind=%s mode=%s size=%d mtime=%s", scope, kind, mode, info.Size(), info.ModTime().Format(time.RFC3339))
	}

	// 4. Magic bytes — distinguish script (#!) from ELF (\\x7fELF) from junk.
	if f, openErr := os.Open(resolved); openErr == nil {
		var head [4]byte
		n, _ := io.ReadFull(f, head[:])
		_ = f.Close()
		switch {
		case n >= 4 && head[0] == 0x7f && head[1] == 'E' && head[2] == 'L' && head[3] == 'F':
			log.Printf("[%s] exec diag: magic=ELF (pkg-bundled binary, no shebang)", scope)
		case n >= 2 && head[0] == '#' && head[1] == '!':
			log.Printf("[%s] exec diag: magic=#! (script), first line likely contains the interpreter path", scope)
		default:
			log.Printf("[%s] exec diag: magic=\\% x (n=%d)", scope, head[:n], n)
		}
	} else {
		log.Printf("[%s] exec diag: open(%q) failed: %v", scope, resolved, openErr)
	}

	// 5. Shared-library snapshot — surfaces missing dynamic libs and the
	// ELF PT_INTERP. ldd is the Linux tool; macOS uses otool -L and the
	// homebrew install doesn't ship ldd.
	if runtime.GOOS == "darwin" {
		if otoolOut, otoolErr := exec.Command("otool", "-L", resolved).CombinedOutput(); otoolErr == nil {
			log.Printf("[%s] exec diag: otool -L:\n%s", scope, strings.TrimSpace(string(otoolOut)))
		} else {
			log.Printf("[%s] exec diag: otool -L failed (%v): %s", scope, otoolErr, strings.TrimSpace(string(otoolOut)))
		}
	} else {
		if lddOut, lddErr := exec.Command("ldd", resolved).CombinedOutput(); lddErr == nil {
			out := strings.TrimSpace(string(lddOut))
			if out == "" {
				log.Printf("[%s] exec diag: ldd: (no output — binary not dynamic?)", scope)
			} else {
				log.Printf("[%s] exec diag: ldd:\n%s", scope, out)
			}
		} else {
			log.Printf("[%s] exec diag: ldd failed (%v): %s", scope, lddErr, strings.TrimSpace(string(lddOut)))
		}
	}

	// 6. Critical env vars — PATH tells us where exec will look for the
	// interpreter if this is a script; HOME matters for nm/nvm-managed nodes.
	for _, kv := range cmd.Env {
		k, v, ok := strings.Cut(kv, "=")
		if !ok {
			continue
		}
		switch k {
		case "PATH", "HOME", "PWD", "NODE_HOME", "NVM_HOME", "NVM_BIN":
			log.Printf("[%s] exec diag: env %s=%s", scope, k, v)
		}
	}

	// 7. CWD — both the server's own cwd and cmd.Dir (the project dir).
	if cwd, err := os.Getwd(); err == nil {
		log.Printf("[%s] exec diag: server cwd=%q", scope, cwd)
	}
	if cmd.Dir != "" {
		if _, err := os.Stat(cmd.Dir); err != nil {
			log.Printf("[%s] exec diag: cmd.Dir=%q DOES NOT EXIST ← likely real ENOENT cause: %v", scope, cmd.Dir, err)
		} else {
			log.Printf("[%s] exec diag: cmd.Dir=%q (exists)", scope, cmd.Dir)
		}
	}

	// 8. uid/gid — the Go process is the same throughout, but past bugs have
	// caught us when a service drops privileges. Cheap to log.
	log.Printf("[%s] exec diag: uid=%d gid=%d euid=%d egid=%d", scope, os.Getuid(), os.Getgid(), os.Geteuid(), os.Getegid())
}

// explainExecError turns a raw cmd.Start() error into an actionable user-facing
// message. The default ("fork/exec <bin>: invalid argument") blames the binary
// and gives no hint that the real culprit is a NUL byte in argv/env (EINVAL)
// or a missing binary (ENOENT). This helper keeps the actionable text in one
// place so wizard_stream / report / review stay in sync.
func explainExecError(err error) string {
	if err == nil {
		return ""
	}
	switch {
	case errors.Is(err, syscall.EINVAL):
		return "启动 Claude 失败: 传给 CLI 的参数中含有非法字节（NUL），通常来自项目里被预读到的" +
			"二进制文件或需求描述中的控制字符。请重试本步骤；若持续失败，请查看服务端日志中" +
			"「exec diag: NUL」一行定位具体来源。"
	case errors.Is(err, syscall.ENOENT):
		return "启动 Claude 失败: 找不到 Claude CLI。请安装: npm install -g @anthropic-ai/claude-code"
	case errors.Is(err, syscall.EACCES), errors.Is(err, syscall.EPERM):
		return "启动 Claude 失败: 没有执行权限。请检查 Claude CLI 文件权限或执行 mount 是否禁用了 exec。"
	case errors.Is(err, syscall.E2BIG):
		return "启动 Claude 失败: 参数总长度超过内核 ARG_MAX 限制。请缩短项目预读文档或精简提示词后再试。"
	}
	return "启动 Claude 失败: " + err.Error()
}

// logClaudeCmd logs the actual claude CLI invocation as a shell command that
// can be copied and run directly in a terminal. The --settings JSON value is
// the one exception to "verbatim": it carries the configured auth token, so it
// is re-serialized with ANTHROPIC_AUTH_TOKEN / ANTHROPIC_API_KEY blanked (the
// remote worker's renderCommand applies the same rule, keeping the local and
// remote logs diffable on auth / base URL / model).
func logClaudeCmd(scope string, cmd *exec.Cmd) {
	parts := make([]string, 0, len(cmd.Args))
	for i, a := range cmd.Args {
		if i > 0 && cmd.Args[i-1] == "--settings" {
			a = llm.RedactSettings(a)
		}
		if len(a) > 200 {
			a = a[:200] + fmt.Sprintf("…(%d bytes total)", len(a))
		}
		parts = append(parts, shellQuote(a))
	}
	shell := ""
	if cmd.Dir != "" {
		shell = "cd " + shellQuote(cmd.Dir) + " && "
	}
	shell += strings.Join(parts, " ")
	log.Printf("[%s] claude cmd (copy-paste ready):\n%s", scope, shell)
}

// shellQuote wraps s in single quotes, escaping any single quotes inside.
func shellQuote(s string) string {
	return "'" + strings.ReplaceAll(s, "'", "'\\''") + "'"
}

func streamLines(r io.Reader, w io.Writer, rc *http.ResponseController, streamType string) {
	scanner := bufio.NewScanner(r)
	scanner.Buffer(make([]byte, 64*1024), 1024*1024)
	for scanner.Scan() {
		line := scanner.Text()
		jsonLine, _ := json.Marshal(map[string]string{
			"type":    streamType,
			"content": line,
		})
		fmt.Fprintf(w, "data: %s\n\n", string(jsonLine))
		rc.Flush()
	}
	if err := scanner.Err(); err != nil {
		log.Printf("[wizard] stream error (%s): %v", streamType, err)
	}
}
