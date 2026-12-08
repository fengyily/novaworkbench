// Package prompt — direct-execute contract.
//
// direct_execute.go carries the task-prompt block used when the user turns
// the 「设计者上下文」 switch OFF. That state used to mean "produce a plan,
// just without the architect persona", which produced the exact symptom
// req_69bf9e3fc3b6c0bb reported: the model ran its adb probes but, being in
// plan mode with no persona, could only write the conclusions into
// ~/.claude/plans/*.md as a technical plan — nothing was executed and no
// report was delivered.
//
// The OFF state is now 「直接执行并出报告」: no persona, no plan mode, no
// project context — Claude does the work the requirement describes and its
// FINAL message is the deliverable report.

package prompt

// DirectExecuteBlock returns the output contract appended to the task prompt
// of a direct-execute design run. It is a pure function (no I/O, no state) so
// the wording can be asserted in unit tests.
//
// Three things it must get right, all learned from the plan-mode failure:
//
//  1. Explicitly forbid the plan-shaped outputs. Plan mode's own system prompt
//     is gone (the run passes PermissionMode=""), but a model that has seen
//     plans all its life will still offer one unless told not to.
//  2. Make the FINAL message the deliverable. finalizeArchitectRun persists
//     out.finalResult for a direct run (it deliberately does NOT read
//     out.planContent), so a one-line "已完成" ending fails the run with
//     「Claude 未返回结果」.
//  3. Keep the tree read-only. Write / Edit / NotebookEdit / Task are denied
//     at the CLI level; the block states the same contract so the model
//     spends its turn reporting rather than trying to route around the
//     denylist with a Bash heredoc.
func DirectExecuteBlock() string {
	return "## 执行方式：直接执行并出报告\n" +
		"你现在**直接执行**上面这条需求，而不是为它制定方案。\n" +
		"- **不要**产出「技术方案 / 实现计划 / plan」，**不要**创建 `~/.claude/plans/` 下的任何文件，**不要**调用 ExitPlanMode。\n" +
		"- 允许运行命令（Bash）、读取文件、调用脚本、查询设备与外部工具，去真正完成需求描述里的任务；需要临时脚本时写到 `/tmp`。\n" +
		"- **不要修改项目源码**：Write / Edit / NotebookEdit 已被禁用。如果确实需要改代码，把要改什么写进报告里，等用户确认后再做。\n" +
		"- **最后一条消息就是交付物**：必须输出完整的 Markdown 报告，包含结论、关键数据、证据（命令 / 文件路径 / 原始输出片段）以及未决项。\n" +
		"  不要只回一句「已完成」——那样的运行会被判定为没有产出。"
}
