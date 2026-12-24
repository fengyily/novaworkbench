// components — copy for the reusable widgets (model picker, pickers, badges,
// viewers, fullscreen toggle, sub-task panel...). Grows as components are
// internationalized; every key must exist in modules/components.en.ts too.
export const components = {
  breadcrumb: {
    aria: '面包屑',
  },
  modelSelect: {
    stageAnalyst: '分析',
    stageArchitect: '方案',
    stageDeveloper: '开发',
    stageAnalystShort: '析',
    stageArchitectShort: '方',
    stageDeveloperShort: '开',
    default: '默认模型',
    defaultWithModel: '默认模型（{{model}}）',
    configTitle: '先选择 Claude 配置，再选该配置下的模型',
    configAria: '配置',
    configDefault: '默认（不指定）',
    activeSuffix: '（默认）',
    modelAria: '模型',
    outOfList: '当前：{{model}}（不在当前配置列表中）',
    noModels: '该配置未配置模型列表',
  },
  // effortBar: the 推理档位 (reasoning effort) picker. The tier NAMES
  // (low / medium / high / xhigh / max) are the CLI's own vocabulary and are
  // deliberately NOT translated — they are the literal values sent to
  // `--effort`, and a translated label would hide what the backend receives.
  // Only the explanations below are localized.
  effortBar: {
    ariaLabel: '推理档位',
    tiers: {
      lowHint: '推理最少，适用于简单、范围明确或对延迟敏感的任务，token 消耗最低。',
      mediumHint: '在成本与智能之间折中，减少 token 消耗。',
      highHint: '平衡 token 使用量与推理深度，是许多模型的默认级别。',
      xhighHint: '比 high 更深入的推理，消耗更多 token，介于 high 与 max 之间。',
      maxHint: '最深度的推理级别，适合解决极难问题，但可能产生边际效益递减。',
    },
  },
  devSource: {
    localTitle: '该需求在本机 NovaWorkbench 上开发',
    local: '本地开发',
    agentLabel: 'Agent Server 开发',
    unknownServer: '未知服务器',
    agentTip: '由 Agent Server「{{server}}」开发',
    modelLine: '模型: {{model}}',
  },
  // execEnv — shared "execution environment" selector + badge (design stage,
  // sub-tasks). Kept separate from devSource so the dev-stage badge can keep
  // its own richer wording (model chip) while these stay generic.
  execEnv: {
    local: '本地',
    localTitle: '在本机 NovaWorkbench 上执行',
    localOption: '本地执行',
    agentLabel: 'Agent Server',
    agentTip: '由 Agent Server「{{server}}」执行',
  },
  markdownViewer: {
    preview: '文档预览',
    close: '✕ 关闭',
    closeTitle: '关闭 (Esc)',
  },
  // markdownImage — MarkdownRender 里每个图块（普通 <img> + mermaid SVG）右下
  // 角悬浮工具栏的文案。放在 components（不是 knowledge）是因为 MarkdownRender
  // 被全应用复用：知识库 / 设计文档 / 周报 / 子任务回复都会渲染它。
  markdownImage: {
    zoomTitle: '放大查看',
    downloadPngTitle: '下载 PNG（透明背景）',
    downloadJpgTitle: '下载 JPG（白底）',
    downloadSvgTitle: '下载 SVG（矢量，仅 Mermaid 图）',
    downloadFailPrefix: '下载失败：',
  },
  folderPicker: {
    placeholder: '路径: ~/workspace/my-project',
    loading: '⏳ 加载中...',
    emptyDir: '目录为空',
    choose: '选择',
    selected: '已选择',
    // The browser only lists ~/workspace and registered project directories.
    // A path typed by hand may sit outside that allow-list — it can still be
    // added (the server validates it separately), so this is a neutral note
    // rather than an error.
    notBrowsable: '该目录不在可浏览范围内（仅支持浏览 ~/workspace 与已登记的项目目录）；你仍可直接输入路径来添加。',
  },
  fullscreen: {
    enter: '⤢ 全屏',
    exit: '⤢ 退出全屏',
    enterTitle: '全屏显示输出',
    exitTitle: '退出全屏 (Esc)',
  },
  subTask: {
    // Rendered by api/client.ts subTaskCliCommand when the sub-task has no
    // session to resume yet.
    waitForSession: '# 等待主 Agent 会话就绪 (需求未启动 coding)',
  },
  subTaskPanel: {
    title: '子任务协作',
    preFlightHint: '请先在主 Agent 中执行「开始开发」，主 Agent 完成会自动派发第一批子任务。',
    preFlightCurrent: '（当前需求：{{title}}）',
    shareSession: '共享主 Agent 会话',
    countSuffix: '个子任务',
    autoOrchestrateRunning: '🪄 主 Agent 自动派发了 {{n}} 个子任务，等待执行完成并生成汇总报告…',
    reSplitRunning: '🔄 主 Agent 重新拆分任务中…',
    reSplitDone: '重新拆分结束',
    summaryTitle: '主 Agent 汇总报告',
    summaryCopyBtn: '复制汇总报告',
    summaryCopiedHint: '已复制',
    summaryExpandShow: '展开全部',
    summaryExpandCollapse: '收起',
    composerPlaceholder: '描述这个子任务要做什么…输入 @ 引用 Skill',
    modelLabel: '子任务模型',
    // Execution-environment selector in the sub-task composer. Defaults to the
    // main task's environment but can be overridden per sub-task.
    execEnvLabel: '执行环境',
    execEnvHint: '默认与主任务一致；切换到不同环境时，将从 origin 检出该需求分支执行（未推送的本地改动不会带过来）。',
    modelEmptyWarning: '⚠️ 当前 Claude 配置中没有可用模型，请前往「设置 → Claude 配置」配置后再开启子任务。',
    composerHint: '支持 Markdown：## 标题、- 列表、```代码块``` 等。输入 @ 引用 Skill',
    pastedImage: '粘贴于子任务输入框',
    insertImage: '插入图片',
    imageHint: '支持粘贴 / 拖拽 / 点击 📷 上传截图（自动压缩到 1600px 以内，便于 AI 阅读）',
    imageToken: '[图片]',
    reSplitTitleBusy: '有子任务正在执行，完成后才能重新拆分',
    reSplitTitle: '让主 Agent 重新进行任务拆分并自动派发子任务',
    reSplitBusy: '拆分中…',
    reSplitBtn: '🔄 重新拆分',
    submitBusy: '启动中…',
    submitBtn: '🚀 启动子任务',
    // Composer mode switch — 普通子任务 / 需求级 Review.
    composerMode: {
      label: '发起方式',
      code: '普通子任务',
      review: '🔍 Review',
      codeHint: '派发一个实现子任务：继承主任务上下文，直接落盘代码改动。',
      reviewHint: '以子任务的方式发起一次代码 Review：可选 Review 身份与模型，产出的问题可一键转成修复子任务并回归 Review。',
    },
    reviewComposerPlaceholder: '描述本次改动的目标（留空也可以 —— 目标已经写在需求里了）…',
    reviewIdentityLabel: 'Review 身份',
    // The focus-point palette under the Review box. The goal comes from the
    // requirement; the candidates are what the system could dig out on its
    // own. The user ticks what matters and edits the result.
    reviewFocusLabel: '候选审查要点',
    reviewFocusHint: '点一下就把这条写进上面的框里；再点一次移除。框里的内容随时可以改。',
    reviewFocusCriteria: '验收点',
    reviewFocusDefects: '疑似缺陷',
    reviewFocusNone: '暂时没有可提供的要点 —— 直接在框里写目标也可以。',
    reviewScanBtn: '🔍 扫描疑似缺陷',
    reviewScanBusy: '扫描中…',
    reviewScanEmpty: '静态检查没有报出问题。',
    reviewLocalOnlyHint: '需求级 Review v1 仅在本地执行：回归 Review 必须看到工作区里未提交的修复。',
    // 自动迭代：把「修复 → 回归 Review」的闭环交给后端自动跑完。
    // 轮次指的是首轮之外还要再迭代几轮（首轮总会跑）。
    reviewAutoIterateLabel: '自动迭代',
    reviewAutoIterateCheckbox: '自动迭代',
    reviewAutoRoundsLabel: '迭代轮次',
    reviewAutoIterateHint: '开启后由后端自动建修复子任务并发起下一轮，直到 P0/P1 清零或达到轮次上限；轮次指首轮之外再迭代几轮。',
    reviewNotDoneHint: '需求还没标记「开发完成」也能 Review —— 它以当前分支的现状（已提交 + 未提交）为准，够不够格由你判断。',
    reviewSubmitBtn: '🔍 启动 Review',
    loading: '加载中…',
    empty: '暂无子任务。可点击「🔄 重新拆分」让主 Agent 拆分并自动派发，或在上方手动创建。',
    errLoad: '加载子任务失败',
    errCreate: '启动子任务失败',
    errReSplit: '重新拆分失败',
    stalledHint: 'Claude 流静默超时，子任务已被看门狗终止。可点击「继续」或「重新执行」重试，或检查任务是否触发了超长 IO（npm install / 大文件编辑）。',
    // 运行诊断区：失败子任务的持久化 job 快照（退出码 / 失败原因 / 完整日志）。
    jobDiagnostics: '运行诊断',
    jobDiagnosticsHint: '该子任务失败时的完整运行记录（来自持久化 job 日志，后端重启后依然可查）。',
    exitCode: '退出码',
    errorKind: '失败原因',
    duration: '耗时',
    fullLog: '完整日志',
    fullLogCollapse: '收起完整日志',
    errorKindStalled: '流静默（看门狗终止）',
    errorKindIdleTimeout: '静默超时（空闲看门狗终止）',
    errorKindTerminated: '被主动中止（未产生结果）',
    errorKindOutputLimit: '模型单次输出超上限（回复被截断）',
    errorKindContextWindow: '会话上下文窗口耗尽',
    errorKindUnknown: '未知原因',
    // Banner status texts (batch state machine — see summaryCta derivation).
    bannerSummarizing: '📝 主 Agent 正在生成汇总报告…',
    bannerSummaryFailed: '❌ 汇总报告生成失败，请点击重试',
    bannerDispatchingStatus: '🪄 主 Agent 正在派发子任务…',
    bannerAllDoneManual: '✅ 所有子任务已结束，可手动生成汇总报告。',
    // Summary CTA cluster (early / manual / progress).
    summaryCtaEarlyTitle: '跳过未完成的子任务直接生成汇总',
    summaryCtaEarlyBtn: '📝 提前生成汇总',
    summaryCtaManualTitle: '对已完成的子任务生成汇总报告',
    summaryCtaManualBtn: '📝 生成汇总',
    summaryRetryBtn: '🔄 重试汇总',
    summaryCtaProgressTitle: '汇总进行中',
    summaryCtaProgressBtn: '汇总中…',
    summarySending: '发起中…',
    summaryConfirmEarly: '将跳过未完成的子任务直接生成汇总，是否继续？',
    summaryToastOk: '✅ 汇总已发起',
    summaryToastErrPrefix: '❌',
    summaryToastErrFallback: '汇总发起失败',
    // Session-mode radio. Always visible now (was previously gated by
    // Agent-server / stale-artifact conditions). Three options let the
    // user pick the conversation-threading policy at manual sub-task
    // create time:
    //   - resume      继承主任务会话 — fork the parent coding session.
    //   - withContext 带上下文 — new session, parent context injected.
    //   - bare        新会话 — no context, no role system prompt.
    // The `freshHint` survives as the "why is the mode non-default" advisory
    // shown only when the latest sub-task artifact looks like the legacy
    // missing-jsonl bug (so a follow-up click pre-selects with_context).
    // Segmented control: labels must stay short enough to sit on ONE line in
    // a third of the composer width (long parentheticals used to force the
    // row to wrap). The per-mode explanation lives in the single
    // `.sub-session-mode-desc` line rendered under the control instead.
    sessionMode: {
      label: '会话模式',
      resume: '继承主任务会话',
      resumeHint: 'fork 主开发 session id，子任务延续主任务的对话上下文',
      withContext: '带上下文',
      withContextHint: '新建会话，把需求 / 技术方案 / 父会话近期内容拼进 prompt',
      bare: '新会话',
      bareHint: '什么都不带，也不带角色系统提示词，直接用 claude 默认',
      freshHint: '上次会话在 Agent 服务器上找不到，建议用「带上下文」模式（会自动带上需求 + 设计文档 + 上一会话最近 10 轮作为上下文）',
    },
    // v0.5.x: 报告详略——「自动 / 简洁 / 详细」三档，默认自动，启发式
    // 按提示词判 brief vs full；brief 跳过三段报告直接回一句话，full 强制
    // 理解 / 实施 / 小结。镜像 sessionMode 的写法（label + 三段 + hint）。
    reportMode: {
      label: '报告详略',
      auto: '自动',
      autoHint: '短指令走简洁，长指令或多步任务自动出三段报告',
      brief: '简洁',
      briefHint: '直接动手，完成后只回 1~3 句话结果',
      full: '详细',
      fullHint: '强制输出「理解 / 实施 / 小结」三段式报告',
    },
    // 执行模式（子任务两段式）——「自动开发 / 方案先行」。「方案先行」把子
    // 任务拆成两段：第 1 段只读探索产出实施方案，用户审阅后点「开始开发」
    // 才进入第 2 段实现。视觉与文案镜像上面的 sessionMode / reportMode
    // 控件（同一组 .sub-session-mode-* 类），只改 key。
    execMode: {
      label: '执行模式',
      auto: '自动开发',
      autoHint: '直接实现并落盘代码改动',
      plan: '方案先行',
      planHint: '只读探索并产出实施方案，确认后再实现',
    },
    // Report-archive (主 Agent 汇总报告 + 子任务报告 → knowledge). The
    // button sits in both the dev-summary card header and each done sub-task
    // card header; same icon / label pair keeps the affordance consistent.
    archiveBtn: '归档到知识库',
    // Shorter visible label for the pill button when the entry has been
    // archived. Replaces the long-form archivedTitle tooltip so the
    // compact pill stays readable; the tooltip still carries the full hint.
    archiveArchivedShort: '已归档',
    archiveBusy: '归档中…',
    archivedTitle: '已归档到知识库，点击撤销',
    archiveOk: '✅ 已归档到知识库',
    archiveErrPrefix: '❌ 归档失败：',
    unarchiveOk: '✅ 已从知识库移除',
    // Split panel (左树右详情). The left column lists every sub-task as a
    // tree, the right column shows the selected one in full.
    split: {
      asideTitle: '子任务',
      followOn: '跟随运行中',
      followOff: '跟随运行中：关',
      followHint: '正在运行的任务会自动显示在右侧',
      emptyDetail: '在左侧选择一个子任务，右侧显示它的实时输出与结果',
      logUnavailable: '该任务的输出记录不可用（后台任务已结束且日志未持久化）',
      historyBadge: '历史输出',
    },
  },
  subTaskCard: {
    statusPending: '排队中',
    statusRunning: '运行中',
    statusDone: '已完成',
    statusError: '出错',
    statusStopped: '已停止',
    // Shown instead of statusPending when the row is queued AND owned by a
    // dispatcher: either it already holds a job and is waiting on the
    // project's concurrency gate, or it is an orchestrated child the 10s tick
    // has not claimed yet. It makes "为什么不动" answerable at a glance.
    statusQueued: '排队中 · 等待项目空闲',
    // A pending row that holds NEITHER a job nor a batch: nothing owns it, so
    // no dispatcher will ever claim it. That is a stuck state, not a queue —
    // the backend's orphan sweep re-dispatches it, and this wording says so
    // instead of pretending the row is waiting for the project to go idle.
    statusNotDispatched: '等待启动 · 尚未派发',
    // Automatic failure redo counter (设置 → 子任务 → 失败自动重做).
    retryBadge: '🔁 自动重做 {{count}}/{{max}}',
    // Same badge when the configured cap couldn't be read (the count alone is
    // still true; inventing a denominator would not be).
    retryBadgeNoMax: '🔁 自动重做 {{count}} 次',
    retryBadgeTitle: '该子任务失败后已被系统自动重做 {{count}} 次（上限 {{max}} 次，可在 设置 → 子任务 调整）',
    secondsAgo: '{{n}}秒前',
    minutesAgo: '{{n}}分钟前',
    hoursAgo: '{{n}}小时前',
    secondsOnly: '{{n}}秒',
    minutesSeconds: '{{m}}分{{s}}秒',
    minutesOnly: '{{m}}分',
    hoursMinutes: '{{h}}小时{{m}}分',
    hoursOnly: '{{h}}小时',
    liveTicker: '⏱ {{duration}}',
    logEmpty: '⏳ 等待 Claude 输出…',
    tokenTitle: '输入 / 输出 tokens（含缓存）',
    tokenBadge: '🪙 {{cell}}',
    costTitle: '本次子任务费用',
    usageLabel: '上下文',
    usageNoData: '等待首次响应…',
    usageStepLabel: '子任务',
    usagePercentTitle: '上下文已用 {{pct}}%',
    noTitle: '（无标题）',
    noArtifact: '无产物。',
    // 需求级 Review 轮次卡片（RequirementReviewCard）。
    reviewBadge: 'Review · 第 {{round}} 轮',
    reviewIdentityChipHint: '本次 Review 使用的 AI 身份（roles.key）',
    reviewEffortChipHint: '本次 Review 使用的推理档位（claude CLI --effort）',
    // 重新解析结构化结果: 把已存报告正文里的 JSON 契约块重新读一遍，
    // 回填分级 / 证据表 —— 不重跑模型，报告还是原来那份。
    reviewReparse: '🔁 重新解析结构化结果',
    reviewReparseBusy: '解析中…',
    reviewReparseHint: '从已保存的报告正文重新提取分级与问题清单（不重跑模型，不消耗 token）。报告里若没有契约块则无法恢复。',
    // AI 解析结构化结果：确定性解析（重新解析）也失败后的最后兜底 ——
    // 调一次模型从报告正文里抽分级清单，异步跑，会消耗 token。
    reviewReparseAI: '🤖 AI 解析结构化结果',
    reviewReparseAIBusy: 'AI 解析中…',
    reviewReparseAIHint: '用 AI 从报告正文里抽取分级问题清单（会调用模型、消耗 token，通常需要几十秒到几分钟）。',
    // 结构化结果的来源徽标：契约块 / 正文解析 / AI 解析。
    reviewParseSourceContract: '契约块',
    reviewParseSourceMarkdown: '正文解析',
    reviewParseSourceLlm: 'AI 解析',
    reviewParseSourceHint: '这份分级清单的来源',
    reviewReparseAIFailed: 'AI 解析未产出分级问题清单',
    reviewOpenFull: '打开完整报告',
    reviewFullReport: '完整 Review 报告',
    reviewVerdict_pass: '✅ Review 通过',
    reviewVerdict_fail: '⚠️ 还有问题待修复',
    reviewVerdict_plain: '📄 本次 Review 未产出结构化问题清单',
    reviewVerdict_pending: '⏳ Review 运行中',
    reviewVerdict_error: '❌ Review 执行失败',
    reviewVerdictFailSub: '{{p0}} 个 P0、{{p1}} 个 P1 待修复（P3 为优化建议，不阻塞）',
    reviewVerdictPlainSub: '报告正文仍然完整可读，但无法自动生成修复任务 —— 请在完整报告页查看并手动处理。',
    reviewVerdictPendingSub: '报告产出后这里会显示分级统计与问题清单。',
    reviewSevP0: '必须修复',
    reviewSevP1: '建议修复',
    reviewSevP3: '优化建议',
    reviewFindingSuggestion: '修复建议',
    reviewCreateFixes: '生成修复子任务（{{n}}）',
    reviewCreateFixesBusy: '生成中…',
    reviewCreateFixesHint: '把勾选的问题转成修复子任务（挂在本次 Review 之下），修复完可发起回归 Review。',
    // 自动迭代链的状态徽标：链的轮次进度 + 当前状态 + 中止原因。
    reviewAutoChip: '自动迭代 · 第 {{round}}/{{total}} 轮',
    reviewAutoChipHint: '本轮属于一条自动迭代链：后端会自动建修复子任务并发起下一轮',
    reviewAutoStateCurrent: '进行中',
    reviewAutoStateWaitingFix: '等待修复子任务完成',
    reviewAutoStateAdvanced: '已推进到下一轮',
    reviewAutoStateConverged: '迭代结束 · P0/P1 已清零',
    reviewAutoStateStopped: '迭代已中止',
    reviewAutoNoteConverged: 'P0/P1 已清零',
    reviewAutoNoteMaxRounds: '已达到轮次上限',
    reviewAutoNoteFixFailed: '修复子任务未成功完成',
    reviewAutoNoteNoFindings: '本次 Review 未产出结构化问题清单',
    reviewAutoNoteReviewFailed: '本轮 Review 执行失败',
    reviewAutoBusyHint: '自动迭代进行中，由后端自动推进 —— 请等本轮结束，或先停止相关修复子任务。',
    reviewRecheck: '🔁 回归 Review',
    reviewRecheckBusy: '启动中…',
    reviewRecheckHint: '按当前工作区重新发起一轮 Review（轮次 +1），用于确认修复是否解决了问题。',
    copyCliContinue: '复制到终端继续：',
    copyCliAdjust: '从源会话 fork（仅在子任务未启动时）：',
    copyBtn: '复制',
    copied: '✓ 已复制',
    adjustToggle: '+ 追加调整',
    redoToggle: '🔄 重做',
    adjustPlaceholder: '追加的指令…输入 @ 引用 Skill',
    adjustModelLabel: '调整模型',
    adjustSubmitHint: 'Enter 发送 · Shift+Enter 换行',
    cancel: '取消',
    adjustBusy: '启动中…',
    adjustSubmit: '🚀 追加调整',
    // Redo: 重新执行该任务，就地重置原行（同一个 sub_task id、同一张卡片、
    // 同一个 SSE 流）。走一个全新的 claude session id，从需求主会话干净 fork。
    redoHint: '重新执行该任务，在原卡片上就地重跑',
    redoModelLabel: '重做模型',
    redoSubmit: '🚀 开始重做',
    errAdjust: '追加调整失败',
    errRedo: '仅失败的任务可重做',
    // Continue: 在原会话上 --resume 续接，同样就地重置原行。可在 error /
    // stopped 状态下触发。Resume 比 Redo 便宜，能继承上次运行的中间产物。
    continueToggle: '继续',
    continueHint: '在原会话上 --resume 续接，在原卡片上继续',
    continueSubmit: '▶ 继续执行',
    continueBusy: '续接中…',
    errContinue: '该子任务无法继续',
    // Stop: interrupt a running sub-task. Sends SIGTERM (5s → SIGKILL)
    // through JobStore and flips the row to status='stopped' with a
    // "⏹ 用户中止" artifact prefix; the previous artifact (if any)
    // is preserved under that banner so the user can still see what was
    // done before stopping.
    stopToggle: '⏹ 停止',
    stopConfirm: '确认停止当前正在执行的子任务？',
    stopping: '⏹ 停止中…',
    stopped: '已停止',
    stopRemoteDisabled: '远程 Agent 服务器执行暂不支持停止',
    errStop: '停止失败',
    // Delete: 仅对失败（error）状态的子任务开放。删除该子任务及其所有子级，
    // 并一并删除各行关联的 claude 会话文件（本地 + 远端 Agent 服务器，尽力而为）。
    deleteToggle: '🗑 删除',
    deleting: '删除中…',
    deleteConfirm: '确认删除该失败子任务及其所有子级？关联的 Claude 会话文件也会被删除，操作不可恢复。',
    errDelete: '删除失败',
    errContinueNoSession: '该子任务无法续接：原会话 id 为空',
    sourceAuto: '自动',
    sourceAutoTitle: '由主 Agent 自动派发',
    sourceManual: '手动',
    sourceManualTitle: '由用户手动创建',
    // Per-card session-mode badge (only renders for non-default modes;
    // 'fork' is intentionally hidden). Labels are short so the meta line
    // stays one row, titles hold the full explanation on hover.
    sessionModeWithContext: '带上下文',
    sessionModeWithContextTitle: '新建会话，但带上了需求 / 设计方案 / 父会话近期内容',
    // Wording matches the composer's session-mode segment label so the card
    // badge and the picker read as the same option.
    sessionModeBare: '新会话',
    sessionModeBareTitle: '新建会话，不带上下文也不带角色系统提示词，使用 claude 默认',
    // v0.5.x: 报告详略 chip——简洁模式卡头徽标。full 不显示 chip（与
    // sessionMode='fork' 同理，避免噪音）。
    reportModeBrief: '🪶 简洁',
    reportModeBriefTitle: '本子任务未生成三段式报告，只回一句话结果',
    // 方案模式（两段式子任务）——卡头徽标 + 实施方案折叠区 + 「开始开发」。
    //
    // 命名注意：planEyebrow / planExpandShow / planExpandCollapse 已被
    // 「自拟方案」块占用（渲染的是 st.prompt，不是生成的方案），所以这里
    // 一律用 implPlan* 前缀，不要复用。
    planModeBadge: '📐 方案模式',
    planModeBadgeTitle: '本子任务处于方案模式：先产出实施方案，确认后进入实现阶段',
    implPlanTitle: '实施方案',
    implPlanMetaLabel: '需求',
    implPlanExportSuffix: '实施方案',
    implPlanExport: '导出 Markdown',
    implPlanEmpty: '未记录到实施方案',
    implPlanLoading: '加载中…',
    implPlanLoadFailed: '实施方案加载失败',
    startDev: '▶ 开始开发',
    startDevBusy: '启动中…',
    startDevHint: '按方案实现这个子任务',
    errStartDev: '开始开发失败',
    // v0.5.x: 简洁模式结果块。resultEyebrow 是卡片里「✅ 结果」小标题；
    // resultExpandShow / resultExpandCollapse 镜像自拟方案块的长内容折叠。
    resultEyebrow: '结果',
    resultErrorEyebrow: '错误',
    resultExpandShow: '展开结果',
    resultExpandCollapse: '收起结果',
    // Tree 折叠/徽标文案：父卡片展示子任务数量并允许展开/收起整棵子树。
    treeExpand: '展开后续操作',
    treeCollapse: '收起后续操作',
    childCount: '{{count}} 个后续操作',
    // v0.5.x: 三段折叠区文案。每段 Title 携带 emoji；Label 用于活动阶段指示
    // 之外的次级场景。phaseEmpty 在 markdown 为空时理论上不会触发（PhaseSection
    // 会在空 markdown 时整体不渲染），保留以防未来 inline summary 形式展开。
    phaseUnderstandingTitle: '🧠 任务理解',
    phaseImplementationTitle: '🔨 实施',
    phaseSummaryTitle: '📋 小结',
    thinkingTitle: '💭 思考过程',
    thinkingEmpty: '未记录到思考内容',
    thinkingLoading: '加载中…',
    thinkingLoadFailed: '思考内容加载失败',
    phaseEmpty: '（该阶段无输出）',
    phaseUnderstandingLabel: '任务理解',
    phaseImplementationLabel: '实施',
    phaseSummaryLabel: '小结',
    // v0.5.x: 完成报告 ReportHeader 元数据条 — 与 phase panel title 区分,
    // 这里用于 dl/dt/dd 结构化标签(uppercase + letter-spacing)。
    reportMetaPrompt: '提示词',
    reportMetaCompletedAt: '完成时间',
    reportMetaModel: '模型',
    reportMetaDuration: '耗时',
    reportMetaCost: '成本',
    reportMetaRetry: '重试次数',
    // "无产物" 升级版 — 同样在 per-card 报告块顶部使用 .sub-report-empty。
    reportEmpty: '任务已结束,但 Claude 没有产生输出。',
    // Stepper 节点的 aria-label(可访问性)
    phaseStepComplete: '已完成',
    phaseStepActive: '进行中',
    phaseStepPending: '待开始',
    // v0.5.x: 手动子任务 tool_result 折叠组件(SubTaskPanel.ToolResultRow)。
    // 默认折叠仅展示前 200 字符预览,展开后渲染 Markdown 全文。
    toolResultExpand: '展开工具结果',
    toolResultCollapse: '收起工具结果',
    toolResultTruncated: '（已截断，点击展开）',
    // v0.5.x: 手动子任务作者自拟方案渲染块。提示该卡片 markdown 内容是用户
    // 手写,非 Claude 输出,与 sub-card-source-manual chip 同色系。
    planEyebrow: '自拟方案',
    planExpandShow: '展开方案',
    planExpandCollapse: '收起方案',
    // push_pr 子任务报告卡顶部独立 PR 链接 chip。仅在 source === 'push_pr'
    // 且 status === 'done' 时显示,与后端 emit 的 pr_link SSE 事件以及
    // artifact body 末尾追加的 "**PR**: <url>" 行一一对应。
    viewPrLink: '查看 PR',
  },
  createRequirement: {
    title: '新需求',
    collapse: '收起',
    kindAria: '需求类型',
    charCount: '{{n}} 字',
    skipOrganize: '跳过 AI 整理',
    skipOrganizeOn: '提交后直接保存原始描述，不调用 AI',
    skipOrganizeOff: '提交后让 AI 把描述整理为结构化 Markdown',
    project: '归属项目',
    projectPlaceholder: '请选择项目',
    priority: '优先级',
    flow: '开发流程',
    flowDirect: '直接开发',
    flowSkipAnalysis: '方案开发',
    flowNoteDirect: '小改动，创建后立即进入开发',
    flowNoteSkipAnalysis: '需求已经清楚，直接出方案再开发',
    submitHintIssue: '提交后 AI 整理为 Bug 报告：现象 / 复现步骤 / 期望行为 / 实际行为。',
    submitHintIdea: '提交后 AI 整理为灵感记录：灵感来源 / 初步设想 / 待回答的关键问题。',
    submitHintRequirement: '提交后 AI 整理为结构化文档：背景 / 目标 / 功能要点 / 验收标准。',
    uploadPdfHint: '把 PDF 上传后会解析为 Markdown 并填到下方描述框',
    importFile: '从文件导入',
    importFileTitle: '导入 .md / .pdf / .docx / .txt 文件，内容将填入描述框',
    importFileUnsupported: '不支持该格式，请选择 .md、.pdf、.docx 或 .txt 文件',
    importFileConfirm: '描述框已有内容，是否用文件内容覆盖？',
    importFileError: '文件解析失败：{{error}}',
    importing: '解析中…',
    shortcut: '⌘/Ctrl + Enter 提交',
    saving: '创建中…',
    savingOrganize: '创建中…AI 正在整理',
    errNeedDesc: '请填写描述',
    errNeedProject: '请选择项目',
    errCreate: '创建失败',
    createDraftFailed: '草稿创建失败，请重试',
    launchPlan: {
      title: '⚙ 启动计划（可选）',
      hint: '默认折叠；不展开时与今天的创建行为完全一致',
      manual: '手动执行',
      manualHint: '创建后到详情页手动启动',
      manualNote: '创建后到详情页手动启动',
      immediate: '立即执行',
      immediateNote: '保存后立刻进入执行流程',
      scheduled: '定时执行',
      scheduledNote: '按计划时间自动启动',
      recurrence: '执行频率',
      scheduleOnce: '一次性',
      scheduleDaily: '每天',
      scheduleWeekly: '每周',
      runAt: '执行时间',
      recurTime: '执行时刻',
      recurDays: '执行星期',
      designSection: '方案',
      designSectionHint: '先生成技术方案',
      codingSection: '开发',
      codingSectionHint: '再编写代码并提交',
      wikiSection: '知识库',
      wikiSectionHint: '阅读项目代码并沉淀知识库文档',
      submitImmediate: '创建并开始',
      submitScheduled: '创建并定时',
      launchFailed: '需求已创建，但自动启动失败：{{reason}}，请在详情页手动启动',
    },
  },

  codingChat: {
    compressTitle: '压缩开发者会话上下文',
    compressTitleHint: '📦 已压缩',
    compressConfirm: '让 Claude 总结当前对话并压缩上下文？\n\n该操作会清空当前会话 ID，下次对话将看到压缩摘要而不是完整历史。',
    compressFail: '压缩失败',
    compressSummaryFallback: '（暂无压缩摘要）',
    compressSummaryLoadFail: '（加载摘要失败）',
    composerTitle: '💬 追加调整',
    composerTooltip: '本次已发送到后端的调整请求',
  },
  devChat: {
    sentHint: '📤 已发送至后端的调整请求',
    empty: '（空）',
    userPrefix: '你追问：',
    aiPrefix: '🤖 AI：',
    thinking: '⏳ 思考中…',
    placeholder: '描述需要调整的内容，AI 会先确认理解再开始修改...\nEnter 发送  ·  Shift+Enter 换行',
    send: '发送',
    confirm: '✅ 确认，开始修改',
    stepLabel: '开发调整',
    summaryTitle: '📦 已压缩上下文摘要',
  },
  contextUsage: {
    compressLabel: '📦 压缩上下文',
    compressing: '⏳ 压缩中…',
    compressedView: '📦 已压缩 · 查看摘要',
    ariaUsage: '上下文使用量',
    rawPct: '原始使用率 {{pct}}%',
    viewSummary: '查看已压缩摘要',
    compressTitle: '让 claude 总结当前会话并清空上下文',
    overLimit: '99%+',
    overLimitTitle: '上下文已满或溢出（原始 {{pct}}%；缓存命中不计为新增）',
    breakdown: '输入 {{input}} · 缓存创建 {{cc}} · 缓存命中 {{cr}} · 窗口 {{window}}',
    breakdownNote: '百分比仅计净新增（输入 + 缓存创建）；缓存命中视为复用，不计入已用。',
  },
  sessionStrip: {
    ariaLabel: '会话上下文使用量',
    analyst: '分析师',
    design: '方案',
    coding: '开发',
    compressedBadge: '📦 已压缩',
    compressedTitle: '{{stage}}阶段已压缩',
    usageTitle: '{{stage}}: {{used}} / {{window}} tokens（原始 {{pct}}%）',
  },
  scrollToBottom: {
    ariaLabel: '滚动到最新消息',
    button: '滚到底部',
    newMessages: '↓ {{count}} 条新消息',
  },
  // Auto-scroll toggle in the sticky control bar of the SSE stream panels
  // (design / wiki / coding). The toggle has three observable states:
  // following (on), paused because the user scrolled up, and frozen
  // because the user turned auto-scroll off entirely.
  autoScroll: {
    label: '自动滚动',
    enable: '开启自动滚动',
    disable: '暂停自动滚动',
    on: '开',
    off: '关',
  },

  // RichDescriptionEditor — Markdown editor with image paste support.
  // Keys here drive the toolbar buttons, the edit/preview tab copy, the
  // upload status pill, and the "preparing" hint shown while the parent
  // form is pre-creating the draft requirement.
  richEditor: {
    toolbarBold: '粗体',
    toolbarItalic: '斜体',
    toolbarInlineCode: '行内代码',
    toolbarLink: '链接',
    toolbarList: '列表',
    toolbarCodeBlock: '代码块',
    toolbarImage: '插入图片',
    tabEdit: '编辑',
    tabPreview: '预览',
    preparing: '正在准备编辑器…',
    previewEmpty: '(无内容预览)',
    draftPreparing: '编辑器正在准备中，图片上传暂不可用…',
    uploadPasted: '粘贴于富文本编辑器',
    linkPrompt: '链接 URL',
    upload_compressing: '压缩中…',
    upload_uploading: '上传中…',
    upload_done: '上传完成',
    upload_error: '上传失败',
  },

  // RequirementAcceptancePanel — the 「验收核对」 block on a master
  // requirement whose development was delegated to its split children.
  acceptanceCheck: {
    checksTitle: '逐条验收判定',
    gapsTitle: '未实现清单',
    proposalsTitle: '建议再拆的子需求',
    gapFlag: '缺失',
    evidenceTag: '依据',
    childTag: '归属',
    goalTag: '目标',
    acceptanceTag: '验收标准',
    dependsOnTag: '建议前置',
    reportTitle: '核对报告原文',
    historyTitle: '历史核对（{{count}} 次）',
    ratio: '达成度 {{pct}}%',
    countYes: '通过 {{n}}',
    countPartial: '部分 {{n}}',
    countNo: '未达成 {{n}}',
    countUnknown: '无法验证 {{n}}',
    logWaiting: '⏳ 等待核对作业输出…',
    errNoJob: '核对作业未能启动，请重试',
    errFailed: '验收核对失败，请重试',
    // 核对可以在子需求没做完时发起 —— 这条提示告诉用户「不用等」。
    partialHint: '还有 {{n}} 个子需求未完成 —— 现在也可以发起核对，结论是当前进度的一次快照（子需求完成后可再核对一次）。',
    // 阶段性结论：结论只对当下成立，未完成的子需求列在下面。
    provisionalTitle: '阶段性结论',
    provisionalHint: '本次核对反映的是当前进度的一次快照，还有 {{n}} 个子需求未完成。子需求完成后可重新核对。',
    // 子需求在核对时所处的开发状态。
    stage: {
      done: '已完成',
      in_progress: '开发中',
      not_started: '未开工',
      unavailable: '实现不可见',
      unknown: '状态未知',
    },
    status: {
      yes: '通过',
      partial: '部分通过',
      no: '未通过',
      unknown: '无法验证',
    },
  },
} as const;

export default components;
