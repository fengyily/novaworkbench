// components (en-US) — must mirror modules/components.ts key-for-key.
export const components = {
  breadcrumb: {
    aria: 'Breadcrumb',
  },
  modelSelect: {
    stageAnalyst: 'Analysis',
    stageArchitect: 'Design',
    stageDeveloper: 'Dev',
    stageAnalystShort: 'An',
    stageArchitectShort: 'De',
    stageDeveloperShort: 'Dv',
    default: 'Default model',
    defaultWithModel: 'Default model ({{model}})',
    configTitle: 'Pick a Claude config first, then a model from that config',
    configAria: 'Config',
    configDefault: 'Default (unspecified)',
    activeSuffix: ' (default)',
    modelAria: 'Model',
    outOfList: 'Current: {{model}} (not in this config)',
    noModels: 'This config has no models configured',
  },
  // effortBar: the reasoning-effort picker. The tier NAMES (low / medium /
  // high / xhigh / max) are the CLI's own vocabulary and are deliberately NOT
  // translated — they are the literal values sent to `--effort`, and a
  // translated label would hide what the backend receives. Only the
  // explanations below are localized.
  effortBar: {
    ariaLabel: 'Reasoning effort',
    tiers: {
      lowHint: 'Minimal reasoning — for simple, well-scoped or latency-sensitive work. Lowest token cost.',
      mediumHint: 'A balance between cost and capability — fewer tokens than high.',
      highHint: 'Balances token usage against reasoning depth. The default level for many models.',
      xhighHint: 'Deeper reasoning than high, consuming more tokens. Sits between high and max.',
      maxHint: 'The deepest reasoning level, for very hard problems — at the cost of diminishing returns.',
    },
  },
  devSource: {
    localTitle: 'Developed on this NovaWorkbench host',
    local: 'Local dev',
    agentLabel: 'Agent Server dev',
    unknownServer: 'Unknown server',
    agentTip: 'Developed on Agent Server "{{server}}"',
    modelLine: 'Model: {{model}}',
  },
  execEnv: {
    local: 'Local',
    localTitle: 'Runs on this NovaWorkbench host',
    localOption: 'Local execution',
    agentLabel: 'Agent Server',
    agentTip: 'Runs on Agent Server "{{server}}"',
  },
  markdownViewer: {
    preview: 'Document preview',
    close: '✕ Close',
    closeTitle: 'Close (Esc)',
  },
  // markdownImage — hover toolbar shown on every image figure inside
  // MarkdownRender (plain <img> + mermaid SVG). Lives under `components`
  // rather than `knowledge` because MarkdownRender is shared app-wide:
  // knowledge base / design docs / weekly reports / sub-task replies all
  // render through it.
  markdownImage: {
    zoomTitle: 'Zoom in',
    downloadPngTitle: 'Download PNG (transparent background)',
    downloadJpgTitle: 'Download JPG (white background)',
    downloadSvgTitle: 'Download SVG (vector — Mermaid only)',
    downloadFailPrefix: 'Download failed: ',
  },
  folderPicker: {
    placeholder: 'Path: ~/workspace/my-project',
    loading: '⏳ Loading…',
    emptyDir: 'Empty directory',
    choose: 'Select',
    selected: 'Selected',
    // The browser only lists ~/workspace and registered project directories.
    // A path typed by hand may sit outside that allow-list — it can still be
    // added (the server validates it separately), so this is a neutral note
    // rather than an error.
    notBrowsable: 'This directory is outside the browsable range (only ~/workspace and registered project directories can be browsed); you can still type the path directly to add it.',
  },
  fullscreen: {
    enter: '⤢ Fullscreen',
    exit: '⤢ Exit fullscreen',
    enterTitle: 'Show output fullscreen',
    exitTitle: 'Exit fullscreen (Esc)',
  },
  subTask: {
    waitForSession: '# Waiting for the main agent session (coding not started)',
  },
  subTaskPanel: {
    title: 'Sub-tasks',
    preFlightHint: 'Start development in the main agent first — completed children are auto-dispatched.',
    preFlightCurrent: '(Current requirement: {{title}})',
    shareSession: 'Shared main-agent session',
    countSuffix: 'sub-tasks',
    autoOrchestrateRunning: '🪄 The main agent auto-dispatched {{n}} sub-task(s), waiting for them to finish and produce the summary…',
    reSplitRunning: '🔄 The main agent is re-splitting the tasks…',
    reSplitDone: 'Re-split finished',
    summaryTitle: 'Main agent summary report',
    summaryCopyBtn: 'Copy summary',
    summaryCopiedHint: 'Copied',
    summaryExpandShow: 'Show full report',
    summaryExpandCollapse: 'Collapse',
    composerPlaceholder: 'Describe what this sub-task should do… type @ to reference a Skill',
    modelLabel: 'Sub-task model',
    execEnvLabel: 'Environment',
    execEnvHint: 'Defaults to the main task\'s environment; switching to a different one checks out this requirement\'s branch fresh from origin (unpushed local changes won\'t come along).',
    modelEmptyWarning: '⚠️ No models available in the current Claude config. Configure one under Settings → Claude Configs before starting a sub-task.',
    composerHint: 'Markdown supported: ## headings, - lists, ```code```. Type @ to reference Skills.',
    pastedImage: 'Pasted into the sub-task composer',
    insertImage: 'Insert image',
    imageHint: 'Paste, drop, or click 📷 to attach a screenshot (auto-compressed to 1600px so the AI can read it)',
    imageToken: '[image]',
    reSplitTitleBusy: 'A sub-task is still running — wait until it finishes before re-splitting',
    reSplitTitle: 'Have the main agent re-split and auto-dispatch the sub-tasks',
    reSplitBusy: 'Splitting…',
    reSplitBtn: '🔄 Re-split',
    submitBusy: 'Starting…',
    submitBtn: '🚀 Start sub-task',
    // Composer mode switch — ordinary sub-task / requirement-level Review.
    composerMode: {
      label: 'Launch mode',
      code: 'Sub-task',
      review: '🔍 Review',
      codeHint: 'Dispatch an implementation sub-task: it inherits the main task context and writes code changes to disk.',
      reviewHint: 'Launch a code Review as a sub-task: pick the reviewer identity and model, then turn the findings into fix sub-tasks and re-review until they are clear.',
    },
    reviewComposerPlaceholder: 'Describe what this change is supposed to achieve (leaving it empty is fine — the requirement already carries the goal)…',
    reviewIdentityLabel: 'Review identity',
    // The focus-point palette under the Review box. The goal comes from the
    // requirement; the candidates are what the system could dig out on its
    // own. The user ticks what matters and edits the result.
    reviewFocusLabel: 'Suggested focus points',
    reviewFocusHint: 'Click one to write it into the box above; click again to remove it. Everything in the box stays editable.',
    reviewFocusCriteria: 'Acceptance points',
    reviewFocusDefects: 'Likely defects',
    reviewFocusNone: 'Nothing to suggest yet — you can also write the goal directly.',
    reviewScanBtn: '🔍 Scan for defects',
    reviewScanBusy: 'Scanning…',
    reviewScanEmpty: 'The static checks reported nothing.',
    reviewLocalOnlyHint: 'Requirement-level Review v1 runs locally only: a re-review has to see the uncommitted fixes in the working tree.',
    // Auto-iteration: the backend drives the whole "fix → re-review" loop
    // by itself. The round count is the number of EXTRA rounds after the
    // first one (the first round always runs).
    reviewAutoIterateLabel: 'Auto-iteration',
    reviewAutoIterateCheckbox: 'Auto-iterate',
    reviewAutoRoundsLabel: 'Extra rounds',
    reviewAutoIterateHint: 'When on, the backend creates the fix sub-tasks and starts the next round by itself, until P0/P1 are clear or the round budget runs out. The count is the extra rounds after the first one.',
    reviewNotDoneHint: 'A Review does not wait for the requirement to be marked "done" — it grades the branch as it stands (committed + uncommitted); whether that is good enough is your call.',
    reviewSubmitBtn: '🔍 Start Review',
    loading: 'Loading…',
    empty: 'No sub-tasks yet. Click "🔄 Re-split" to have the main agent decompose and dispatch, or create one manually above.',
    errLoad: 'Failed to load sub-tasks',
    errCreate: 'Failed to start sub-task',
    errReSplit: 'Failed to re-split',
    stalledHint: "Claude stream went silent and the watchdog terminated the sub-task. Use Continue or Redo to retry, or check whether the task triggered an unusually long IO (npm install, large file edit).",
    // Run diagnostics block — the persisted job snapshot of a failed sub-task
    // (exit code / machine-readable failure reason / complete log).
    jobDiagnostics: 'Run diagnostics',
    jobDiagnosticsHint: 'The complete run record of this failed sub-task, read from the durable job log (it survives a backend restart).',
    exitCode: 'Exit code',
    errorKind: 'Failure reason',
    duration: 'Duration',
    fullLog: 'Full log',
    fullLogCollapse: 'Collapse full log',
    errorKindStalled: 'Stream went silent (watchdog terminated it)',
    errorKindIdleTimeout: 'Idle timeout (idle watchdog terminated it)',
    errorKindTerminated: 'Terminated by NovaWorkbench before any result',
    errorKindOutputLimit: 'Model output hit the per-response limit (reply truncated)',
    errorKindContextWindow: 'Session context window exhausted',
    errorKindUnknown: 'Unknown reason',
    // Banner status texts (batch state machine — see summaryCta derivation).
    bannerSummarizing: '📝 Main agent is generating the summary report…',
    bannerSummaryFailed: '❌ Summary report generation failed — click to retry',
    bannerDispatchingStatus: '🪄 Main agent is dispatching sub-tasks…',
    bannerAllDoneManual: '✅ All sub-tasks finished — you can generate the summary manually.',
    // Summary CTA cluster (early / manual / progress).
    summaryCtaEarlyTitle: 'Skip unfinished sub-tasks and generate the summary directly',
    summaryCtaEarlyBtn: '📝 Generate summary early',
    summaryCtaManualTitle: 'Generate the summary for the completed sub-tasks',
    summaryCtaManualBtn: '📝 Generate summary',
    summaryRetryBtn: '🔄 Retry summary',
    summaryCtaProgressTitle: 'Summary in progress',
    summaryCtaProgressBtn: 'Summarizing…',
    summarySending: 'Submitting…',
    summaryConfirmEarly: 'Skip unfinished sub-tasks and generate the summary directly. Continue?',
    summaryToastOk: '✅ Summary submitted',
    summaryToastErrPrefix: '❌',
    summaryToastErrFallback: 'Failed to submit summary',
    // Session-mode segmented control. Always visible now (was previously
    // gated by Agent-server / stale-artifact conditions). Three options let
    // the user pick the conversation-threading policy at manual sub-task
    // create time:
    //   - resume      Inherit the parent main-agent session (--fork-session).
    //   - withContext New session, parent context injected.
    //   - bare        New session, CLI built-in defaults only.
    // The `freshHint` survives as the "why is the mode non-default" advisory
    // shown only when the latest sub-task artifact looks like the legacy
    // missing-jsonl bug (so a follow-up click pre-selects with_context).
    // Segmented control: labels stay short enough for one line at a third of
    // the composer width; the explanation for the picked mode renders in the
    // single `.sub-session-mode-desc` line below the control.
    sessionMode: {
      label: 'Session mode',
      resume: 'Inherit main session',
      resumeHint: 'Fork the main coding session id; the sub-task continues the main task\'s conversation',
      withContext: 'With context',
      withContextHint: 'New session with the requirement / design / recent parent turns injected into the prompt',
      bare: 'New session',
      bareHint: 'Nothing carried — no context, no role system prompt; claude CLI defaults only',
      freshHint: 'The previous session was not found on the Agent Server. We recommend the "With context" mode — it auto-injects the requirement title, design docs, and the last 10 turns of the previous session as context.',
    },
    // v0.5.x: report-detail segmented control. Mirrors sessionMode's shape;
    // 'auto' lets the backend heuristic decide brief vs full from the prompt
    // length / structure, 'brief' skips the three-section report, 'full'
    // forces it.
    reportMode: {
      label: 'Report detail',
      auto: 'Auto',
      autoHint: 'Short prompts take the brief path, long or multi-step prompts get the full three-section report',
      brief: 'Brief',
      briefHint: 'Just do the work; respond with a 1–3 sentence result',
      full: 'Full',
      fullHint: 'Force the "Understanding / Implementation / Summary" three-section report',
    },
    // Execution mode (the two-phase sub-task) — "Auto develop / Plan first".
    // "Plan first" splits the sub-task in two: phase 1 explores read-only
    // and produces an implementation plan; the user reviews it and clicks
    // "Start development" to enter phase 2. Mirrors the sessionMode /
    // reportMode controls above (same .sub-session-mode-* class family).
    execMode: {
      label: 'Execution mode',
      auto: 'Auto develop',
      autoHint: 'Implement directly and write the code to disk',
      plan: 'Plan first',
      planHint: 'Read-only exploration producing an implementation plan; implement after you confirm it',
    },
    // Report archive (主 Agent 汇总报告 + 子任务报告 → knowledge).
    archiveBtn: 'Archive to knowledge base',
    // Shorter visible label for the pill button when the entry has been
    // archived. The full archivedTitle stays in the tooltip.
    archiveArchivedShort: 'Archived',
    archiveBusy: 'Archiving…',
    archivedTitle: 'Archived — click to remove',
    archiveOk: '✅ Archived to knowledge base',
    archiveErrPrefix: '❌ Archive failed: ',
    unarchiveOk: '✅ Removed from knowledge base',
    // Split panel (tree on the left, detail on the right). The left column
    // lists every sub-task as a tree, the right column shows the selected
    // one in full.
    split: {
      asideTitle: 'Sub-tasks',
      followOn: 'Following running',
      followOff: 'Follow running: off',
      followHint: 'The running sub-task appears on the right automatically',
      emptyDetail: 'Pick a sub-task on the left to see its live output and result',
      logUnavailable: 'Output record unavailable for this sub-task',
      historyBadge: 'History',
    },
  },
  subTaskCard: {
    statusPending: 'Queued',
    statusRunning: 'Running',
    statusDone: 'Done',
    statusError: 'Error',
    statusStopped: 'Stopped',
    statusQueued: 'Queued · waiting for the project',
    // A pending row that holds NEITHER a job nor a batch: nothing owns it, so
    // no dispatcher will ever claim it. That is a stuck state, not a queue —
    // the backend's orphan sweep re-dispatches it, and this wording says so
    // instead of pretending the row is waiting for the project to go idle.
    statusNotDispatched: 'Not dispatched yet',
    retryBadge: '🔁 Auto redo {{count}}/{{max}}',
    retryBadgeNoMax: '🔁 Auto redo ×{{count}}',
    retryBadgeTitle: 'The system automatically redid this failed sub-task {{count}} time(s) (limit {{max}}, configurable in Settings → Sub-tasks)',
    secondsAgo: '{{n}}s ago',
    minutesAgo: '{{n}}m ago',
    hoursAgo: '{{n}}h ago',
    secondsOnly: '{{n}}s',
    minutesSeconds: '{{m}}m {{s}}s',
    minutesOnly: '{{m}}m',
    hoursMinutes: '{{h}}h {{m}}m',
    hoursOnly: '{{h}}h',
    liveTicker: '⏱ {{duration}}',
    logEmpty: '⏳ Waiting for Claude output…',
    tokenTitle: 'Input / output tokens (incl. cache)',
    tokenBadge: '🪙 {{cell}}',
    costTitle: 'Cost of this sub-task',
    usageLabel: 'Context',
    usageNoData: 'Waiting for first response…',
    usageStepLabel: 'Sub-task',
    usagePercentTitle: '{{pct}}% context used',
    noTitle: '(no title)',
    // Requirement-level Review round card (RequirementReviewCard).
    reviewBadge: 'Review · round {{round}}',
    reviewIdentityChipHint: 'The AI persona (roles.key) this Review ran under',
    reviewEffortChipHint: 'The reasoning-effort tier (claude CLI --effort) this Review ran at',
    // Re-parse the structured result: read the JSON contract back out of the
    // stored report and refill the grading — no model run, no tokens.
    reviewReparse: '🔁 Re-parse structured result',
    reviewReparseBusy: 'Parsing…',
    reviewReparseHint: 'Re-extract the grading and the findings list from the saved report (no model run, no tokens). It cannot recover a report whose contract block is missing.',
    // The AI fallback: after the deterministic re-parse fails, a model
    // extracts the graded list from the report body. Async, costs tokens.
    reviewReparseAI: '🤖 AI-parse structured result',
    reviewReparseAIBusy: 'AI parsing…',
    reviewReparseAIHint: 'Have a model extract the graded findings from the report body (runs a model and costs tokens — usually tens of seconds to a few minutes).',
    // Where the structured result came from.
    reviewParseSourceContract: 'contract',
    reviewParseSourceMarkdown: 'body',
    reviewParseSourceLlm: 'AI',
    reviewParseSourceHint: 'Where this graded list came from',
    reviewReparseAIFailed: 'The AI extraction produced no graded findings',
    reviewOpenFull: 'Open the full report',
    reviewFullReport: 'Full Review report',
    reviewVerdict_pass: '✅ Review passed',
    reviewVerdict_fail: '⚠️ Issues still to fix',
    reviewVerdict_plain: '📄 This Review produced no structured findings',
    reviewVerdict_pending: '⏳ Review running',
    reviewVerdict_error: '❌ The Review run failed',
    reviewVerdictFailSub: '{{p0}} P0 and {{p1}} P1 to fix (P3 are suggestions and do not block)',
    reviewVerdictPlainSub: 'The report itself is still readable in full, but no fix sub-tasks can be generated — handle it manually on the full report page.',
    reviewVerdictPendingSub: 'The severity ledger and the findings list appear here once the report lands.',
    reviewSevP0: 'Must fix',
    reviewSevP1: 'Should fix',
    reviewSevP3: 'Suggestion',
    reviewFindingSuggestion: 'Suggested fix',
    reviewCreateFixes: 'Create fix sub-tasks ({{n}})',
    reviewCreateFixesBusy: 'Creating…',
    reviewCreateFixesHint: 'Turn the checked findings into fix sub-tasks (nested under this Review), then re-review once they are done.',
    // The auto-iteration chain's badge: the round progress, the chain's
    // state, and the reason it stopped.
    reviewAutoChip: 'Auto-iterate · round {{round}}/{{total}}',
    reviewAutoChipHint: 'This round belongs to an auto-iteration chain: the backend creates the fix sub-tasks and starts the next round by itself',
    reviewAutoStateCurrent: 'running',
    reviewAutoStateWaitingFix: 'waiting for the fix sub-tasks',
    reviewAutoStateAdvanced: 'advanced to the next round',
    reviewAutoStateConverged: 'finished · P0/P1 cleared',
    reviewAutoStateStopped: 'stopped',
    reviewAutoNoteConverged: 'P0/P1 cleared',
    reviewAutoNoteMaxRounds: 'the round budget ran out',
    reviewAutoNoteFixFailed: 'a fix sub-task did not finish',
    reviewAutoNoteNoFindings: 'the Review produced no structured findings',
    reviewAutoNoteReviewFailed: 'the Review round failed',
    reviewAutoBusyHint: 'The auto-iteration chain is running and the backend advances it by itself — wait for this round to finish, or stop the fix sub-tasks first.',
    reviewRecheck: '🔁 Re-review',
    reviewRecheckBusy: 'Starting…',
    reviewRecheckHint: 'Start another Review round (round +1) over the current working tree, to confirm the fixes worked.',
    noArtifact: 'No artifact.',
    copyCliContinue: 'Copy to terminal to continue:',
    copyCliAdjust: 'Fork from source session (only while sub-task not started):',
    copyBtn: 'Copy',
    copied: '✓ Copied',
    adjustToggle: '+ Follow-up',
    redoToggle: '🔄 Redo',
    adjustPlaceholder: 'Adjustment instructions… type @ to reference a Skill',
    adjustModelLabel: 'Adjustment model',
    adjustSubmitHint: 'Enter to send · Shift+Enter for newline',
    cancel: 'Cancel',
    adjustBusy: 'Starting…',
    adjustSubmit: '🚀 Send follow-up',
    // Redo re-arms the SAME row: one sub-task id, one card, one SSE stream.
    // The attempt forks a brand-new claude session off the requirement's main
    // session, so it starts from a clean slate.
    redoHint: 'Re-run the task in place on the same card',
    redoModelLabel: 'Redo model',
    redoSubmit: '🚀 Start redo',
    errAdjust: 'Failed to send follow-up',
    errRedo: 'Only failed tasks can be redone',
    // Continue (▶ Continue): --resume the existing claude session on the
    // SAME sub_task row, preserving the prior artifact until the new run
    // lands. Available for stopped and errored rows — a user who hit Stop
    // and then realised they wanted to keep going picks Continue instead
    // of Redo.
    continueToggle: 'Continue',
    continueHint: '--resume the original session, continuing on the same card',
    continueSubmit: '▶ Continue',
    continueBusy: 'Continuing…',
    errContinue: 'This sub-task cannot be continued',
    // Stop (⏹ Stop): interrupt a running sub-task via the backend's
    // /stop endpoint. The handler routes SIGTERM → WaitDelay 5s → SIGKILL
    // through JobStore and flips the row to status='stopped' with a
    // "⏹ 用户中止" artifact prefix. Disabled when the requirement runs on
    // a remote Agent Server (the backend returns 501 in this iteration).
    stopToggle: '⏹ Stop',
    stopConfirm: 'Stop the currently running sub-task?',
    stopping: '⏹ Stopping…',
    stopped: 'Stopped',
    stopRemoteDisabled: 'Stopping is not yet supported for remote Agent Server execution',
    errStop: 'Failed to stop',
    // Delete: only offered on failed (error) sub-tasks. Removes this sub-task
    // and all of its children, and also deletes each row's associated claude
    // session file (local + remote Agent Server, best-effort).
    deleteToggle: '🗑 Delete',
    deleting: 'Deleting…',
    deleteConfirm: 'Delete this failed sub-task and all of its children? The associated Claude session file will also be removed. This cannot be undone.',
    errDelete: 'Failed to delete',
    errContinueNoSession: 'This sub-task cannot be continued: the original session id is empty',
    sourceAuto: 'Auto',
    sourceAutoTitle: 'Auto-dispatched by main Agent',
    sourceManual: 'Manual',
    sourceManualTitle: 'Manually created by user',
    // Per-card session-mode badge (only renders for non-default modes;
    // 'fork' is intentionally hidden). Labels are short so the meta line
    // stays one row, titles hold the full explanation on hover.
    sessionModeWithContext: 'With context',
    sessionModeWithContextTitle: 'New session with requirement / design / recent parent turns injected',
    // Wording matches the composer's session-mode segment label so the card
    // badge and the picker read as the same option.
    sessionModeBare: 'New session',
    sessionModeBareTitle: 'New session with no context and no role system prompt; claude CLI defaults',
    // v0.5.x: brief-mode report chip + result block. resultEyebrow is the
    // small "✅ Result" header on a brief-mode card; resultExpandShow /
    // resultExpandCollapse mirror the long-content collapse pattern.
    reportModeBrief: '🪶 Brief',
    reportModeBriefTitle: 'This sub-task did not generate a three-section report; only a one-paragraph result is shown',
    // Plan mode (the two-phase sub-task) — card badge + implementation-plan
    // section + the "start development" action.
    //
    // Naming note: planEyebrow / planExpandShow / planExpandCollapse are
    // already taken by the "self-authored plan" block (which renders
    // st.prompt, not a generated plan), so these use the implPlan* prefix.
    planModeBadge: '📐 Plan mode',
    planModeBadgeTitle: 'This sub-task is in plan mode: it produces an implementation plan first, and implements after you confirm it',
    implPlanTitle: 'Implementation plan',
    implPlanMetaLabel: 'Requirement',
    implPlanExportSuffix: 'plan',
    implPlanExport: 'Export Markdown',
    implPlanEmpty: 'No implementation plan was recorded',
    implPlanLoading: 'Loading…',
    implPlanLoadFailed: 'Failed to load the implementation plan',
    startDev: '▶ Start development',
    startDevBusy: 'Starting…',
    startDevHint: 'Implement this sub-task according to the plan',
    errStartDev: 'Failed to start development',
    resultEyebrow: 'Result',
    resultErrorEyebrow: 'Error',
    resultExpandShow: 'Show result',
    resultExpandCollapse: 'Hide result',
    // Tree expand/collapse + child count badge for the sub-task tree view.
    // No _one/_other plural keys: the zh-CN locale uses a single key for this
    // badge, so we mirror that to keep the two files in lockstep (the i18n
    // check script enforces parity).
    treeExpand: 'Show follow-ups',
    treeCollapse: 'Hide follow-ups',
    childCount: '{{count}} follow-up(s)',
    // v0.5.x: 3-phase section titles for manual sub-tasks (Understanding →
    // Implementation → Summary). phaseEmpty is the inline fallback the
    // collapsible section shows when its markdown is the empty string (the
    // component currently hides the entire section instead, but the key is
    // here so a future inline summary form has a ready-made label).
    phaseUnderstandingTitle: '🧠 Understanding',
    phaseImplementationTitle: '🔨 Implementation',
    phaseSummaryTitle: '📋 Summary',
    thinkingTitle: '💭 Thinking process',
    thinkingEmpty: 'No thinking content was recorded',
    thinkingLoading: 'Loading…',
    thinkingLoadFailed: 'Failed to load thinking content',
    phaseEmpty: '(no output for this phase)',
    phaseUnderstandingLabel: 'Understanding',
    phaseImplementationLabel: 'Implementation',
    phaseSummaryLabel: 'Summary',
    // v0.5.x: Report completion metadata strip — uppercase labels for the
    // dl/dt/dd grid. Keep terse (under ~14 chars) so dt fits in the 160px
    // minmax column without wrapping.
    reportMetaPrompt: 'Prompt',
    reportMetaCompletedAt: 'Completed',
    reportMetaModel: 'Model',
    reportMetaDuration: 'Duration',
    reportMetaCost: 'Cost',
    reportMetaRetry: 'Retries',
    reportEmpty: 'Task ended but Claude produced no output.',
    phaseStepComplete: 'Done',
    phaseStepActive: 'In progress',
    phaseStepPending: 'Pending',
    // v0.5.x: tool_result collapsible row in the manual sub-task log
    // (SubTaskPanel.ToolResultRow). Defaults to collapsed; shows a 200-char
    // preview plus this hint, then renders full Markdown on expand.
    toolResultExpand: 'Expand tool result',
    toolResultCollapse: 'Collapse tool result',
    toolResultTruncated: '(truncated — click to expand)',
    // v0.5.x: author-authored plan block rendered on manual sub-task cards.
    // Same emerald motif as the .sub-card-source-manual chip.
    planEyebrow: 'Your plan',
    planExpandShow: 'Show plan',
    planExpandCollapse: 'Hide plan',
    // push_pr sub-task report card top-of-card PR link chip. Only shown when
    // source === 'push_pr' AND status === 'done', mirroring the backend's
    // pr_link SSE event and the "**PR**: <url>" line appended to artifact body.
    viewPrLink: 'View PR',
  },
  createRequirement: {
    title: 'New requirement',
    collapse: 'Collapse',
    kindAria: 'Requirement type',
    charCount: '{{n}} chars',
    skipOrganize: 'Skip AI organize',
    skipOrganizeOn: 'Save the raw description as-is, no AI call',
    skipOrganizeOff: 'Let AI organize the description into structured Markdown',
    project: 'Project',
    projectPlaceholder: 'Select a project',
    priority: 'Priority',
    flow: 'Workflow',
    flowDirect: 'Code now',
    flowSkipAnalysis: 'Plan + dev',
    flowNoteDirect: 'Small change — start coding right after creation',
    flowNoteSkipAnalysis: 'Requirement is clear — go straight to design and coding',
    submitHintIssue: 'AI turns it into a bug report: symptom / repro / expected / actual.',
    submitHintIdea: 'AI turns it into an idea note: source / rough plan / open questions.',
    submitHintRequirement: 'AI turns it into a structured doc: background / goal / features / acceptance criteria.',
    uploadPdfHint: 'Upload a PDF and it will be parsed into Markdown, then filled into the description below',
    importFile: 'Import from file',
    importFileTitle: 'Import .md / .pdf / .docx / .txt — content will fill the description',
    importFileUnsupported: 'Unsupported format; please choose .md, .pdf, .docx or .txt',
    importFileConfirm: 'The description already has content. Replace it with the file content?',
    importFileError: 'Failed to parse file: {{error}}',
    importing: 'Parsing…',
    shortcut: '⌘/Ctrl + Enter to submit',
    saving: 'Creating…',
    savingOrganize: 'Creating… AI is organizing',
    errNeedDesc: 'Please enter a description',
    errNeedProject: 'Please select a project',
    errCreate: 'Failed to create',
    createDraftFailed: 'Failed to create draft, please retry',
    launchPlan: {
      title: '⚙ Launch plan (optional)',
      hint: 'Collapsed by default; behaviour matches today when not expanded',
      manual: 'Manual',
      manualHint: 'Start manually from the detail page after creation',
      manualNote: 'Start manually from the detail page after creation',
      immediate: 'Run immediately',
      immediateNote: 'Kicks off the workflow right after saving',
      scheduled: 'Schedule for later',
      scheduledNote: 'Runs automatically at the planned time',
      recurrence: 'Recurrence',
      scheduleOnce: 'One-time',
      scheduleDaily: 'Daily',
      scheduleWeekly: 'Weekly',
      runAt: 'Run at',
      recurTime: 'Run time',
      recurDays: 'Run days',
      designSection: 'Design',
      designSectionHint: 'Generate the implementation plan',
      codingSection: 'Code',
      codingSectionHint: 'Then write and commit the code',
      wikiSection: 'Knowledge',
      wikiSectionHint: 'Read the project code and distil a knowledge doc',
      submitImmediate: 'Create and start',
      submitScheduled: 'Create and schedule',
      launchFailed: 'Requirement created, but auto-start failed: {{reason}}. Please start it manually from the detail page.',
    },
  },

  codingChat: {
    compressTitle: 'Compress the developer chat context',
    compressTitleHint: '📦 Compressed',
    compressConfirm: 'Have Claude summarize the conversation and compress context?\n\nThis clears the current session id; the next turn will see the compressed summary instead of the full history.',
    compressFail: 'Compression failed',
    compressSummaryFallback: '(no compressed summary yet)',
    compressSummaryLoadFail: '(failed to load summary)',
    composerTitle: '💬 Follow-up',
    composerTooltip: 'The follow-up instruction sent to the backend',
  },
  devChat: {
    sentHint: '📤 The follow-up has been sent to the backend',
    empty: '(empty)',
    userPrefix: 'You asked:',
    aiPrefix: '🤖 AI:',
    thinking: '⏳ Thinking…',
    placeholder: 'Describe what to change — the AI will confirm its understanding first...\nEnter to send  ·  Shift+Enter for newline',
    send: 'Send',
    confirm: '✅ Confirm and start changing',
    stepLabel: 'Dev follow-up',
    summaryTitle: '📦 Compressed context summary',
  },
  contextUsage: {
    compressLabel: '📦 Compress context',
    compressing: '⏳ Compressing…',
    compressedView: '📦 Compressed · view summary',
    ariaUsage: 'context usage',
    rawPct: 'Raw usage {{pct}}%',
    viewSummary: 'View the compressed summary',
    compressTitle: 'Have claude summarize the session and clear the context',
    overLimit: '99%+',
    overLimitTitle: 'Context at/over limit (raw {{pct}}%; cache hits not counted as new fill)',
    breakdown: 'input {{input}} · cache create {{cc}} · cache hit {{cr}} · window {{window}}',
    breakdownNote: 'Percentage counts net new fill only (input + cache creation); cache hits are reused content, not new fill.',
  },
  sessionStrip: {
    ariaLabel: 'Session context usage',
    analyst: 'Analyst',
    design: 'Design',
    coding: 'Dev',
    compressedBadge: '📦 Compressed',
    compressedTitle: '{{stage}} stage was compressed',
    usageTitle: '{{stage}}: {{used}} / {{window}} tokens (raw {{pct}}%)',
  },
  scrollToBottom: {
    ariaLabel: 'Scroll to latest',
    button: 'Scroll to bottom',
    newMessages: '↓ {{count}} new messages',
  },
  // Auto-scroll toggle in the sticky control bar of the SSE stream panels
  // (design / wiki / coding). Mirrors the zh locale above.
  autoScroll: {
    label: 'Auto-scroll',
    enable: 'Enable auto-scroll',
    disable: 'Pause auto-scroll',
    on: 'On',
    off: 'Off',
  },

  // RichDescriptionEditor — Markdown editor with image paste support.
  // Mirrors the zh locale above; assertSameKeys in i18n/index.ts will
  // flag drift at startup.
  richEditor: {
    toolbarBold: 'Bold',
    toolbarItalic: 'Italic',
    toolbarInlineCode: 'Inline code',
    toolbarLink: 'Link',
    toolbarList: 'List',
    toolbarCodeBlock: 'Code block',
    toolbarImage: 'Insert image',
    tabEdit: 'Edit',
    tabPreview: 'Preview',
    preparing: 'Preparing editor…',
    previewEmpty: '(empty preview)',
    draftPreparing: 'Editor is preparing — image upload is temporarily unavailable…',
    uploadPasted: 'Pasted into the rich-text editor',
    linkPrompt: 'Link URL',
    upload_compressing: 'Compressing…',
    upload_uploading: 'Uploading…',
    upload_done: 'Uploaded',
    upload_error: 'Upload failed',
  },

  // RequirementAcceptancePanel — the 「验收核对」 block on a master
  // requirement whose development was delegated to its split children.
  acceptanceCheck: {
    checksTitle: 'Acceptance points',
    gapsTitle: 'Not implemented',
    proposalsTitle: 'Suggested further sub-requirements',
    gapFlag: 'Missing',
    evidenceTag: 'Evidence',
    childTag: 'Owner',
    goalTag: 'Goal',
    acceptanceTag: 'Acceptance',
    dependsOnTag: 'Depends on',
    reportTitle: 'Full check report',
    historyTitle: 'Past checks ({{count}})',
    ratio: 'Attainment {{pct}}%',
    countYes: 'Passed {{n}}',
    countPartial: 'Partial {{n}}',
    countNo: 'Not met {{n}}',
    countUnknown: 'Unverifiable {{n}}',
    logWaiting: '⏳ Waiting for the check to produce output…',
    errNoJob: 'The check could not be started — please retry',
    errFailed: 'The acceptance check failed — please retry',
    // A check can run while the children are unfinished — this line says the
    // user does not have to wait.
    partialHint: '{{n}} sub-requirement(s) are still unfinished — you can run a check now; the result is a snapshot of the current progress (run it again once they are done).',
    // A provisional verdict: it holds for the current progress only, and the
    // unfinished children are listed below it.
    provisionalTitle: 'Provisional verdict',
    provisionalHint: 'This check is a snapshot of the current progress: {{n}} sub-requirement(s) are still unfinished. Run it again once they are done.',
    // The development state of a sub-requirement at check time.
    stage: {
      done: 'Done',
      in_progress: 'In progress',
      not_started: 'Not started',
      unavailable: 'Implementation not visible',
      unknown: 'Unknown',
    },
    status: {
      yes: 'Passed',
      partial: 'Partially passed',
      no: 'Not passed',
      unknown: 'Unverifiable',
    },
  },
} as const;

export default components;
