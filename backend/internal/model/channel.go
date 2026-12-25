package model

import "time"

// IM channel kinds. A new IM only needs a channel.Provider implementation
// registered under a new kind — nothing in service / scheduler / handler /
// frontend is kind-specific.
const (
	ChannelKindSlack  = "slack"
	ChannelKindFeishu = "feishu"
)

// Trigger modes decide which inbound messages of a bound chat are even
// considered. `mention` is the safe default: an unbound member talking in the
// channel must never be able to start a coding run.
const (
	ChannelTriggerMention = "mention"
	ChannelTriggerKeyword = "keyword"
	ChannelTriggerAll     = "all"
)

// im_messages.status lifecycle:
//
//	pending → processing → done | failed | queued | awaiting_confirm
//	pending → ignored (trigger gate / bot's own message / intent=ignore)
//	awaiting_confirm → processing (confirm) | cancelled (cancel)
//	queued → processing (a concurrency slot freed up)
const (
	IMMessagePending         = "pending"
	IMMessageProcessing      = "processing"
	IMMessageAwaitingConfirm = "awaiting_confirm"
	IMMessageQueued          = "queued"
	IMMessageDone            = "done"
	IMMessageFailed          = "failed"
	IMMessageIgnored         = "ignored"
	IMMessageCancelled       = "cancelled"
)

// IMChannel is one configured IM connection (a Slack bot or a Feishu
// self-built app). The credential lives in auth_value as AES-256-GCM
// ciphertext (internal/secret); it is never serialized — the API only
// exposes auth_value_set, exactly like agent_servers.
type IMChannel struct {
	ID      string `json:"id"`
	Kind    string `json:"kind"`     // ChannelKind*
	Name    string `json:"name"`     // operator-facing label
	AppID   string `json:"app_id"`   // Feishu App ID (plaintext); unused for Slack
	BaseURL string `json:"base_url"` // "" = the provider's official endpoint

	// AuthValue is the sealed credential. json:"-" so no response can ever
	// carry it; AuthValueSet is the only thing the UI sees.
	AuthValue    string `json:"-"`
	AuthValueSet bool   `json:"auth_value_set"`

	// BotUserID / BotName are written by Verify and used by the trigger gate
	// (mention detection) and to filter out the bot's own messages.
	BotUserID string `json:"bot_user_id"`
	BotName   string `json:"bot_name"`
	Status    string `json:"status"` // "unknown" | "ready" | "error"

	Active    bool      `json:"active"`
	CreatedAt time.Time `json:"created_at"`
	UpdatedAt time.Time `json:"updated_at"`
}

// IMBinding binds one chat (Slack channel / Feishu group) of an IMChannel to
// one project, and carries the execution policy. The policy field names are
// deliberately identical to model.IssueMonitor so the binding maps straight
// onto a model.LaunchSpec.
type IMBinding struct {
	ID        string `json:"id"`
	ChannelID string `json:"channel_id"`
	ProjectID string `json:"project_id"`
	ChatID    string `json:"chat_id"`
	ChatName  string `json:"chat_name"`

	// --- 触发门 ---
	TriggerMode    string `json:"trigger_mode"`    // ChannelTrigger*
	Keywords       string `json:"keywords"`        // CSV, only for trigger_mode=keyword
	AllowedAuthors string `json:"allowed_authors"` // CSV of author ids; "" = anyone

	// --- 执行方式 / 开发流程（与 IssueMonitor 同名同义）---
	LaunchMode           string `json:"launch_mode"` // create_only | immediate (scheduled is rejected in P0)
	SkipDesign           bool   `json:"skip_design"`
	DesignModel          string `json:"design_model"`
	DesignClaudeConfigID string `json:"design_claude_config_id"`
	DesignAgentServerID  string `json:"design_agent_server_id"`
	CodingModel          string `json:"coding_model"`
	CodingClaudeConfigID string `json:"coding_claude_config_id"`
	CodingAgentServerID  string `json:"coding_agent_server_id"`
	Effort               string `json:"effort"`
	CodingEffort         string `json:"coding_effort"`
	AutoPush             bool   `json:"auto_push"`

	// RequireConfirm: an intent=task message first gets a "回复「确认」启动"
	// prompt in its thread; only a follow-up confirm message creates the
	// requirement. Default true — channel messages are untrusted input.
	RequireConfirm bool `json:"require_confirm"`
	// MaxConcurrentLaunches caps how many requirements created by THIS
	// binding may sit in the wizard pipeline at once.
	MaxConcurrentLaunches int `json:"max_concurrent_launches"`

	// Cursor is the fetch high-water mark. It only narrows the fetch window —
	// correctness comes from UNIQUE(channel_id, external_msg_id) dedup.
	Cursor      string `json:"cursor"`
	PollSeconds int    `json:"poll_seconds"`

	Active     bool       `json:"active"`
	LastRunAt  *time.Time `json:"last_run_at,omitempty"`
	LastStatus string     `json:"last_status"` // "ok" | "partial" | "failed"
	LastError  string     `json:"last_error"`
	CreatedAt  time.Time  `json:"created_at"`
	UpdatedAt  time.Time  `json:"updated_at"`
}

// IMMessage is one inbound chat message. The table doubles as the work queue
// (status + attempts + next_attempt_at), so no separate pending-launch table
// is needed for the one-message-at-a-time IM flow.
type IMMessage struct {
	ID            string `json:"id"`
	BindingID     string `json:"binding_id"`
	ChannelID     string `json:"channel_id"`
	ExternalMsgID string `json:"external_msg_id"`
	ThreadID      string `json:"thread_id"`
	AuthorID      string `json:"author_id"`
	AuthorName    string `json:"author_name"`
	Text          string `json:"text"`
	MentionsBot   bool   `json:"mentions_bot"`
	Status        string `json:"status"`
	Intent        string `json:"intent"`
	RequirementID string `json:"requirement_id"`
	ReplyText     string `json:"reply_text"`
	Attempts      int    `json:"attempts"`
	// NextAttemptAt gates retries (failed / queued rows).
	NextAttemptAt *time.Time `json:"next_attempt_at,omitempty"`
	// NotifiedStatus is the requirements.status we already posted back for,
	// so a completion notice is sent exactly once.
	NotifiedStatus string    `json:"notified_status"`
	CreatedAt      time.Time `json:"created_at"`
	UpdatedAt      time.Time `json:"updated_at"`
}

// IsValidChannelKind reports whether kind has a registered provider.
func IsValidChannelKind(kind string) bool {
	switch kind {
	case ChannelKindSlack, ChannelKindFeishu:
		return true
	}
	return false
}

// IsValidChannelTrigger reports whether mode is a known trigger gate.
func IsValidChannelTrigger(mode string) bool {
	switch mode {
	case ChannelTriggerMention, ChannelTriggerKeyword, ChannelTriggerAll:
		return true
	}
	return false
}

// Channel message intents produced by the triage LLM call.
const (
	ChannelIntentTask    = "task"
	ChannelIntentReply   = "reply"
	ChannelIntentStatus  = "status"
	ChannelIntentConfirm = "confirm"
	ChannelIntentCancel  = "cancel"
	ChannelIntentIgnore  = "ignore"
)

// ChannelTriageInput is the classifier's input. Kept in model (a pure struct
// package) so both service and llm can name it without an import cycle.
type ChannelTriageInput struct {
	ProjectName             string
	ProjectDescription      string
	RecentRequirementTitles string
	Text                    string
}

// ChannelTriage is the classifier's structured output. An empty Intent means
// "could not classify" and the service falls back to its rule-based path.
type ChannelTriage struct {
	Intent      string  `json:"intent"`
	Title       string  `json:"title"`
	Description string  `json:"description"`
	Reply       string  `json:"reply"`
	Confidence  float64 `json:"confidence"`
}

// IsValidChannelIntent reports whether intent is one of the known values.
func IsValidChannelIntent(intent string) bool {
	switch intent {
	case ChannelIntentTask, ChannelIntentReply, ChannelIntentStatus,
		ChannelIntentConfirm, ChannelIntentCancel, ChannelIntentIgnore:
		return true
	}
	return false
}
