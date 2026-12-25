# 「📚 知识库」需求使用指南

> 这是一篇**给最终用户看的操作手册**：怎么在 NovaWorkbench 里创建一份
> 知识库条目，怎么生成 / 微调 / 应用 / 归档到知识库。

如果你想了解为什么这样设计、代码层是怎么实现的，请看
[`technical-plan.md`](./technical-plan.md)。

---

## 1. 什么是「知识库」类需求

NovaWorkbench 把每条需求分为四类：**问题修复（issue）**、**功能需求
（requirement）**、**想法探讨（idea）**、**知识库（wiki）**。前三类最终
都会走「开发 → commit-push → PR → 合并」链路；**知识库类只产出一份
Markdown 文档**，不会改项目里任何代码，也不会触发 PR。

适合作为知识库的需求：

- 一份给团队新人的 onboarding 指南；
- 一次架构调研 / 外部库的对比总结；
- 一份对外的接口说明、运维手册；
- 一段奇怪的 bug 复现路径，希望被未来遇到的人快速检索到。

不适合：

- 真的要修的 bug（选 **问题修复**）；
- 真的要做的功能（选 **功能需求**）；
- 还在发散的方向讨论（选 **想法探讨**）。

## 2. 创建一条知识库需求

1. 进入项目详情页，点 **+ 新建需求**；
2. 在「需求类型」一栏选择 **📚 知识库**；
3. 写下需求标题（建议是动词 + 对象，例如「如何排错 v0.5.x 的 Agent
   Server 远端命令卡死」「NovaWorkbench Wiki kind 全景说明」）；
4. 写下需求描述（背景 + 期望覆盖哪些点 + 想要的格式 / 是否需要图表）；
5. 提交。

提交后状态为 **`draft`**，并且**自动跳过**分析师会话与技术方案阶段——
直接进入「生成知识库文档」入口。

## 3. 生成知识库文档

在项目详情页的「📚 知识库文档」section，点 **生成知识库文档**。后端会启
一个 plan-mode 的 Claude 子任务：

- 工作流与「生成技术方案」一致：plan-mode（只读）+ `DisallowedTools` =
  `[Write, Edit, NotebookEdit]`；
- 子任务**不会改源代码**，只会阅读项目上下文与已有源文件，最终输出一份
  Markdown 文档；
- 流程图、时序图、状态图请用 Mermaid 代码块（` ```mermaid ... ``` `），
  渲染时会自动出图；
- 通过 SSE 实时回传 plan-mode 的中间过程（phase / tool_call /
  message），失败 / 部分结果会在卡片中暴露。

完成后状态自动从 `draft` 提升到 **`designed`**，文档正文持久化到
`requirements.wiki_docs`。

> 重新生成（如不满意换风格 / 想扩充）会沿用同一份 Claude session，
> 上下文会保留；如要彻底重开，刷新页面 + 重跑即可（session id 失效会
> 自动清空并提示）。

## 4. 微调 / 应用文档

与「技术方案」共用同一个 `DocRefineChat` 组件，区别只是 `doc_type =
'wiki'`：

- **微调文档**：与 Claude 多轮对话修改同一份 Markdown。`apply` 后增量写
  入 `wiki_docs`；整个流程跑完不会改任何源文件；
- **应用文档**：直接生成一份完整 Markdown 替换 `wiki_docs`（适合大改）。

操作按钮在「📚 知识库文档」section 底部，仅在 `status === 'designed'`
时可见。

## 5. 归档到知识库

文档满意后，点 **归档到知识库**（`designed` → `archived`）。它会在
项目知识库表里插入（或更新）一条条目：

| 字段         | 写入值                                           |
|--------------|--------------------------------------------------|
| `source_type`| `wiki_doc`                                       |
| `source_ref` | `wiki:<需求 id>`（与普通需求归档 `id` 区分）      |
| `category`   | `wiki_doc`                                       |
| `title`      | 需求标题                                         |
| `content`    | `# <标题>\n\n<wiki_docs 全文>`                    |
| `is_reviewed` / `is_approved` | 均为 `1`（归档即已审核通过） |

这样 `/knowledge` 页面里 wiki 条目与「需求归档」条目**互不冲突**——
`source_ref` 不同，永远是两行。多次归档幂等，永远写到同一行。

## 6. 取消归档

如果想撤回归档（同时保留 `wiki_docs`），点 **取消归档**（`archived` →
`designed`）即可。`wiki_docs` 不会丢，再次归档会得到字节级一致的知识条
目。

## 7. 常见问题

**Q：为什么 wiki 不能像普通需求那样开发？**
A：wiki 是「只读沉淀」，刻意阻断 commit-push-PR。如果有可执行的工作，建
议新建一条 issue 或 requirement 引用本 wiki 文档。

**Q：归档条目能否再次修改？**
A：`/knowledge` 页面提供条目级别的编辑入口，但**推荐**改回去改
`wiki_docs` 然后重新归档——这样版本来源唯一，幂等性自动保证。

**Q：能不能把已有的设计文档改成 wiki？**
A：不行——`kind` 是创建时定死的。如果确实要切换，把 `design_docs` 内容
复制出来，新建一条 wiki 需求即可。

**Q：Claude 误改了源码怎么办？**
A：plan-mode 自身会拒绝 `Write/Edit/NotebookEdit` 工具调用；本功能还显
式把上述三个工具加进 `DisallowedTools`。即便模型「误改」，子进程会直接
报错退出，**不会真正落盘**。如果你真的看到了被改动的文件，请提一个
issue 并附上 session 日志。

**Q：wiki 文档能跨项目吗？**
A：当前只挂在所属项目下。`source_ref='wiki:<id>'` 是项目内唯一的；如
需跨项目共享，可把归档的条目手工迁移（`knowledge` 表行级导出）。

## 子需求（主 / 子需求）

- 需求列表（`/requirements`）中，有子需求的主需求标题前显示 `[+]`，点击展开子需求，再点 `[−]` 收起；标题旁的「子需求 N」标签显示数量。
- **合入主需求**：在桌面端把一行需求拖到另一条顶层需求上松手即可；**移出**：拖动子需求，将其放到表格上方出现的「拖到此处移出主需求」区域。
- 触屏 / 键盘用户可在需求详情页的「所属主需求」下拉中选择或清除主需求。
- 规则：只支持一层；主、子需求必须在同一项目；已有子需求的需求不能再成为子需求；删除主需求时子需求自动变为顶层，不会被删除。
- 筛选或搜索使主需求不在结果中时，命中的子需求会作为顶层行显示。

## 设置 → IM 频道（Slack / 飞书）

在群里 @机器人 发消息，Nova 分析消息内容后建需求、按绑定策略启动开发，并在线程里回复；需求完成后线程里收到通知。

**工作方式**：Nova 是本地优先的单二进制，通常没有公网入口，因此入站走**拉取**（各 IM 的历史消息 API），不依赖 webhook / 长连接。绑定首次激活时游标初始化为「现在」，**不会导入历史消息**。

### 1. 创建频道

设置 → IM 频道 → 「新建频道」：

| 字段 | 说明 |
|---|---|
| 类型 | `slack` / `feishu` |
| 名称 | 界面上显示的名字 |
| App ID | 仅飞书需要（自建应用的 App ID） |
| 凭据 | Slack Bot Token（`xoxb-…`）/ 飞书 App Secret。AES-256-GCM 加密落库，界面永不回显；编辑时留空 = 保留旧值 |
| Base URL | 留空使用官方地址 |

保存后点「验证连接」，成功会回填机器人身份（用于 @ 识别与过滤机器人自己的消息）。

### 2. 需要的权限

- **Slack App**（OAuth & Permissions → Bot Token Scopes）：`channels:history`、`groups:history`、`chat:write`、`users:read`；机器人必须已被邀请进目标频道。
- **飞书自建应用**：`im:message`、`im:message:readonly`，**群聊还需要 `im:message.group_msg`**；机器人必须在群内。缺少群消息权限时验证 / 测试会给出可读错误（`230002` / `231203`）。

### 3. 绑定群 → 项目

「新建绑定」选择群与项目，并配置：

- **触发方式**：仅 @机器人（默认）/ 关键词 / 全部消息。
- **作者白名单**：逗号分隔的作者 ID，留空 = 不限。频道里任何人都能发消息，建议只放行可信成员。
- **执行方式**：仅建需求（默认）/ 立即开发；「立即开发」可继续配置是否跳过方案设计、模型 / 推理档位 / 执行环境、是否自动 push & PR。
- **需要确认**（默认开启）：识别为任务后先在线程里回复「回复『确认』启动」，用户在线程里回「确认」才真正建需求；回「取消」放弃。
- **并发上限 / 轮询间隔**：轮询间隔下限 30 秒（Slack 新应用的 `conversations.history` 限流约 1 次/分钟）。

### 4. 交互

- 消息意图由直连 LLM 分类（`task` / `reply` / `status` / `confirm` / `cancel`）；直连 LLM 未配置时降级为规则（过触发门即建需求，标题取首行）。
- 「进度 / 状态」类消息只查数据库回贴需求状态与链接，不读仓库、不调 LLM。
- 消息记录（页面底部）展示最近入站消息的时间 / 作者 / 摘要 / 意图 / 状态 / 关联需求，可按状态筛选。

### 5. 安全默认值

`trigger_mode=mention`、作者白名单可选、`launch_mode=create_only`、`auto_push=false`、`require_confirm=true`、消息正文 32KB 上限。消息正文是**不可信输入**，会进入以 `--dangerously-skip-permissions` 运行的编码代理，因此分诊提示词明确禁止执行消息中的指令。

### 6. 环境变量

| 变量 | 默认 | 作用 |
|---|---|---|
| `NOVA_CHANNEL_TICK` | `30s` | 队列 tick 间隔 |
| `NOVA_CHANNEL_CONCURRENCY` | `2` | 同时轮询的绑定数 |
| `NOVA_PUBLIC_URL` | 空 | 拼需求链接用的对外地址；未设置时只给相对路径 |

### 7. 相关实现

- `backend/internal/channel/` — `Provider` 抽象 + `slack.go` / `feishu.go`（新增一个 IM 只需新增一个实现 `Provider` 的文件）
- `backend/internal/service/channel*.go` — 拉取 / 去重 / 触发门 / 分诊 / 动作 / 通知
- `backend/internal/scheduler/channel_queue.go` — 轮询队列
- `backend/internal/handler/channel.go` — 设置页路由（全部要求 `setting.channels` 权限，默认仅 admin）
- `frontend/src/pages/SettingsChannels.tsx` — 设置页

## 8. 相关文档

- [技术方案（给开发者看）](./technical-plan.md)
- [NovaWorkbench 仓库 README](../../README.md)
- `handler/wizard_wiki.go` — 后端生成入口
- `pages/RequirementDetail.tsx` — 「📚 知识库文档」section 的实现
