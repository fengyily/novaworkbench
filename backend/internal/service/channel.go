package service

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"log"
	"strings"
	"sync"
	"time"

	"github.com/novaworkbench/backend/internal/channel"
	"github.com/novaworkbench/backend/internal/db"
	"github.com/novaworkbench/backend/internal/llm"
	"github.com/novaworkbench/backend/internal/model"
	"github.com/novaworkbench/backend/internal/secret"
	"github.com/novaworkbench/backend/internal/util"
)

// ChannelAnalyzer is the LLM-side contract for IM message triage. Declared as
// an interface so tests can inject a stub and so a deployment without the
// direct HTTP LLM channel degrades to the rule-based path instead of failing.
type ChannelAnalyzer interface {
	ClassifyChannelMessage(in model.ChannelTriageInput) (model.ChannelTriage, *llm.Usage, error)
}

// ChannelService owns the im_channels / im_bindings / im_messages tables and
// the pull → dedup → triage → act → notify pipeline. It mirrors
// IssueMonitorService: CRUD is plain SQL, RunOne is the interesting method,
// and a per-binding sync.Map mutex guarantees one in-flight run per binding.
type ChannelService struct {
	db *db.DB

	// LaunchFn dispatches a freshly created requirement through the SAME
	// wizard path requirement creation uses (main.go wires
	// handler.WizardHandler.RunLaunchForMonitor). nil = no dispatch.
	LaunchFn WizardLaunchFn

	// Analyzer classifies an inbound message. nil = rule-based fallback only.
	Analyzer ChannelAnalyzer

	// UsageRecorder persists the triage call's token usage (best effort).
	UsageRecorder func(model.TokenUsage) error

	// ProviderFor resolves a provider by kind. Overridable in tests.
	ProviderFor func(kind string) (channel.Provider, error)

	// runMu keys a mutex per binding id (TryLock semantics, same as
	// IssueMonitorService.runMu).
	runMu sync.Map
}

// NewChannelService builds the service with the production provider registry.
func NewChannelService(database *db.DB) *ChannelService {
	return &ChannelService{db: database, ProviderFor: channel.New}
}

// SetLaunchFn injects the wizard dispatch entry (fluent, like issue-monitor).
func (s *ChannelService) SetLaunchFn(fn WizardLaunchFn) *ChannelService {
	s.LaunchFn = fn
	return s
}

// SetAnalyzer injects the triage LLM.
func (s *ChannelService) SetAnalyzer(a ChannelAnalyzer) *ChannelService {
	s.Analyzer = a
	return s
}

// SetUsageRecorder injects the token-usage sink.
func (s *ChannelService) SetUsageRecorder(fn func(model.TokenUsage) error) *ChannelService {
	s.UsageRecorder = fn
	return s
}

func (s *ChannelService) provider(kind string) (channel.Provider, error) {
	if s.ProviderFor != nil {
		return s.ProviderFor(kind)
	}
	return channel.New(kind)
}

// ── channels ───────────────────────────────────────────────────────────────

const channelColumns = `id, kind, name, app_id, base_url, auth_value, bot_user_id, bot_name, status, active, created_at, updated_at`

func scanChannel(row interface{ Scan(...any) error }) (*model.IMChannel, error) {
	var c model.IMChannel
	if err := row.Scan(&c.ID, &c.Kind, &c.Name, &c.AppID, &c.BaseURL, &c.AuthValue,
		&c.BotUserID, &c.BotName, &c.Status, &c.Active, &c.CreatedAt, &c.UpdatedAt); err != nil {
		return nil, err
	}
	c.AuthValueSet = c.AuthValue != ""
	c.AuthValue = "" // never hand the ciphertext to a caller that might serialize it
	return &c, nil
}

// ListChannels returns every configured channel (newest first).
func (s *ChannelService) ListChannels(ctx context.Context) ([]model.IMChannel, error) {
	rows, err := s.db.Query(`SELECT ` + channelColumns + ` FROM im_channels ORDER BY created_at DESC`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []model.IMChannel{}
	for rows.Next() {
		c, err := scanChannel(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, *c)
	}
	return out, rows.Err()
}

// GetChannel returns one channel, or (nil, nil) when it does not exist.
func (s *ChannelService) GetChannel(ctx context.Context, id string) (*model.IMChannel, error) {
	if id == "" {
		return nil, errors.New("channel id required")
	}
	c, err := scanChannel(s.db.QueryRow(`SELECT `+channelColumns+` FROM im_channels WHERE id = ?`, id))
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	return c, err
}

// ChannelUpsertReq is the write shape for create / update. AuthValue is a
// POINTER: nil on update means "keep the stored credential" (the UI never
// receives the plaintext, so an untouched field must not wipe it).
type ChannelUpsertReq struct {
	Kind      string  `json:"kind"`
	Name      string  `json:"name"`
	AppID     string  `json:"app_id"`
	BaseURL   string  `json:"base_url"`
	AuthValue *string `json:"auth_value"`
	Active    bool    `json:"active"`
}

// CreateChannel inserts a new channel, sealing the credential at rest.
func (s *ChannelService) CreateChannel(ctx context.Context, in ChannelUpsertReq) (*model.IMChannel, error) {
	if !model.IsValidChannelKind(in.Kind) {
		return nil, fmt.Errorf("invalid channel kind %q (allowed: slack, feishu)", in.Kind)
	}
	if strings.TrimSpace(in.Name) == "" {
		return nil, errors.New("name is required")
	}
	ciphertext := ""
	if in.AuthValue != nil && *in.AuthValue != "" {
		enc, err := secret.Encrypt(*in.AuthValue)
		if err != nil {
			return nil, fmt.Errorf("seal credential: %w", err)
		}
		ciphertext = enc
	}
	id := util.NewID("imc")
	now := time.Now()
	if _, err := s.db.Exec(
		`INSERT INTO im_channels (id, kind, name, app_id, base_url, auth_value, bot_user_id, bot_name, status, active, created_at, updated_at)
		 VALUES (?,?,?,?,?,?,'','','unknown',?,?,?)`,
		id, in.Kind, strings.TrimSpace(in.Name), in.AppID, strings.TrimSpace(in.BaseURL), ciphertext, boolInt(in.Active), now, now,
	); err != nil {
		return nil, err
	}
	return s.GetChannel(ctx, id)
}

// UpdateChannel patches a channel. A nil AuthValue preserves the stored
// ciphertext; a non-nil empty string clears it.
func (s *ChannelService) UpdateChannel(ctx context.Context, id string, in ChannelUpsertReq) (*model.IMChannel, error) {
	existing, err := s.GetChannel(ctx, id)
	if err != nil {
		return nil, err
	}
	if existing == nil {
		return nil, fmt.Errorf("channel %s not found", id)
	}
	kind := in.Kind
	if kind == "" {
		kind = existing.Kind
	}
	if !model.IsValidChannelKind(kind) {
		return nil, fmt.Errorf("invalid channel kind %q (allowed: slack, feishu)", kind)
	}
	name := strings.TrimSpace(in.Name)
	if name == "" {
		name = existing.Name
	}
	var ciphertext *string
	if in.AuthValue != nil {
		enc, err := secret.Encrypt(*in.AuthValue)
		if err != nil {
			return nil, fmt.Errorf("seal credential: %w", err)
		}
		ciphertext = &enc
	}
	// bot_user_id / bot_name / status survive a credential-less edit: they
	// were written by Verify and the mention gate depends on them.
	if _, err := s.db.Exec(
		`UPDATE im_channels SET kind = ?, name = ?, app_id = ?, base_url = ?,
			auth_value = COALESCE(?, auth_value), active = ?, updated_at = ?
		 WHERE id = ?`,
		kind, name, in.AppID, strings.TrimSpace(in.BaseURL), ciphertext, boolInt(in.Active), time.Now(), id,
	); err != nil {
		return nil, err
	}
	return s.GetChannel(ctx, id)
}

// DeleteChannel removes a channel with its bindings and messages. The
// explicit cascade is required because SQLite does not enforce FKs by default.
func (s *ChannelService) DeleteChannel(ctx context.Context, id string) error {
	if id == "" {
		return errors.New("channel id required")
	}
	if _, err := s.db.Exec(
		`DELETE FROM im_messages WHERE binding_id IN (SELECT id FROM im_bindings WHERE channel_id = ?)`, id); err != nil {
		return err
	}
	if _, err := s.db.Exec(`DELETE FROM im_bindings WHERE channel_id = ?`, id); err != nil {
		return err
	}
	_, err := s.db.Exec(`DELETE FROM im_channels WHERE id = ?`, id)
	return err
}

// GetChannelWithCredential is the ONLY decrypting accessor. The plaintext
// stays in memory and is used immediately for an API call.
func (s *ChannelService) GetChannelWithCredential(ctx context.Context, id string) (*model.IMChannel, string, error) {
	var c model.IMChannel
	err := s.db.QueryRow(`SELECT `+channelColumns+` FROM im_channels WHERE id = ?`, id).Scan(
		&c.ID, &c.Kind, &c.Name, &c.AppID, &c.BaseURL, &c.AuthValue,
		&c.BotUserID, &c.BotName, &c.Status, &c.Active, &c.CreatedAt, &c.UpdatedAt)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, "", fmt.Errorf("channel %s not found", id)
	}
	if err != nil {
		return nil, "", err
	}
	plain, err := secret.Decrypt(c.AuthValue)
	if err != nil {
		return nil, "", fmt.Errorf("channel %s credential: %w (master key changed?)", id, err)
	}
	c.AuthValueSet = c.AuthValue != ""
	c.AuthValue = ""
	return &c, plain, nil
}

// channelConfig assembles the in-memory provider config for a channel row.
func (s *ChannelService) channelConfig(ctx context.Context, id string) (model.IMChannel, channel.Config, error) {
	ch, plain, err := s.GetChannelWithCredential(ctx, id)
	if err != nil {
		return model.IMChannel{}, channel.Config{}, err
	}
	return *ch, channel.Config{
		Kind:      ch.Kind,
		AppID:     ch.AppID,
		BaseURL:   ch.BaseURL,
		Secret:    plain,
		BotUserID: ch.BotUserID,
		BotName:   ch.BotName,
	}, nil
}

// VerifyChannel probes the provider and persists the bot identity + status.
func (s *ChannelService) VerifyChannel(ctx context.Context, id string) (*model.IMChannel, error) {
	ch, cfg, err := s.channelConfig(ctx, id)
	if err != nil {
		return nil, err
	}
	p, err := s.provider(ch.Kind)
	if err != nil {
		return nil, err
	}
	botID, botName, verr := p.Verify(ctx, cfg)
	status := "ready"
	errMsg := ""
	if verr != nil {
		status = "error"
		errMsg = verr.Error()
	}
	if _, err := s.db.Exec(
		`UPDATE im_channels SET bot_user_id = ?, bot_name = ?, status = ?, updated_at = ? WHERE id = ?`,
		botID, botName, status, time.Now(), id); err != nil {
		return nil, err
	}
	if verr != nil {
		return nil, fmt.Errorf("%s", errMsg)
	}
	return s.GetChannel(ctx, id)
}

// ListChats returns the chats the channel's bot can see.
func (s *ChannelService) ListChats(ctx context.Context, id string) ([]channel.Chat, error) {
	ch, cfg, err := s.channelConfig(ctx, id)
	if err != nil {
		return nil, err
	}
	p, err := s.provider(ch.Kind)
	if err != nil {
		return nil, err
	}
	return p.ListChats(ctx, cfg)
}

// ── bindings ───────────────────────────────────────────────────────────────

const bindingColumns = `id, channel_id, project_id, chat_id, chat_name, trigger_mode, keywords, allowed_authors,
	launch_mode, skip_design, design_model, design_claude_config_id, design_agent_server_id,
	coding_model, coding_claude_config_id, coding_agent_server_id, effort, coding_effort,
	auto_push, require_confirm, max_concurrent_launches, cursor, poll_seconds, active,
	last_run_at, last_status, last_error, created_at, updated_at`

func scanBinding(row interface{ Scan(...any) error }) (*model.IMBinding, error) {
	var b model.IMBinding
	if err := row.Scan(&b.ID, &b.ChannelID, &b.ProjectID, &b.ChatID, &b.ChatName,
		&b.TriggerMode, &b.Keywords, &b.AllowedAuthors,
		&b.LaunchMode, &b.SkipDesign, &b.DesignModel, &b.DesignClaudeConfigID, &b.DesignAgentServerID,
		&b.CodingModel, &b.CodingClaudeConfigID, &b.CodingAgentServerID, &b.Effort, &b.CodingEffort,
		&b.AutoPush, &b.RequireConfirm, &b.MaxConcurrentLaunches, &b.Cursor, &b.PollSeconds, &b.Active,
		&b.LastRunAt, &b.LastStatus, &b.LastError, &b.CreatedAt, &b.UpdatedAt); err != nil {
		return nil, err
	}
	fixBindingLastRunAt(&b)
	return &b, nil
}

// fixBindingLastRunAt mirrors fixMonitorLastRunAt: a naive timestamp read back
// as UTC must be re-interpreted in local time so the poll gate computes the
// right deadline.
func fixBindingLastRunAt(b *model.IMBinding) {
	if b.LastRunAt == nil {
		return
	}
	p := *b.LastRunAt
	*b.LastRunAt = time.Date(p.Year(), p.Month(), p.Day(), p.Hour(), p.Minute(), p.Second(), p.Nanosecond(), time.Local)
}

// ListBindings returns every binding of a channel.
func (s *ChannelService) ListBindings(ctx context.Context, channelID string) ([]model.IMBinding, error) {
	rows, err := s.db.Query(`SELECT `+bindingColumns+` FROM im_bindings WHERE channel_id = ? ORDER BY created_at`, channelID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []model.IMBinding{}
	for rows.Next() {
		b, err := scanBinding(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, *b)
	}
	return out, rows.Err()
}

// GetBinding returns one binding, or (nil, nil) when absent.
func (s *ChannelService) GetBinding(ctx context.Context, id string) (*model.IMBinding, error) {
	if id == "" {
		return nil, errors.New("binding id required")
	}
	b, err := scanBinding(s.db.QueryRow(`SELECT `+bindingColumns+` FROM im_bindings WHERE id = ?`, id))
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	return b, err
}

// ListActiveBindings is the scheduler tick's hot path.
func (s *ChannelService) ListActiveBindings(ctx context.Context) ([]model.IMBinding, error) {
	rows, err := s.db.Query(`SELECT ` + bindingColumns + ` FROM im_bindings WHERE active = 1 ORDER BY last_run_at`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []model.IMBinding{}
	for rows.Next() {
		b, err := scanBinding(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, *b)
	}
	return out, rows.Err()
}

// UpsertBinding creates (empty id) or updates a binding. The
// UNIQUE(channel_id, chat_id) pair is enforced by the table; a duplicate
// create returns a readable error instead of a raw driver message.
func (s *ChannelService) UpsertBinding(ctx context.Context, b *model.IMBinding) (*model.IMBinding, error) {
	if b.ChannelID == "" || b.ProjectID == "" || b.ChatID == "" {
		return nil, errors.New("channel_id, project_id and chat_id are required")
	}
	if err := normalizeBinding(b); err != nil {
		return nil, err
	}
	now := time.Now()
	if b.ID == "" {
		var existing string
		err := s.db.QueryRow(`SELECT id FROM im_bindings WHERE channel_id = ? AND chat_id = ?`, b.ChannelID, b.ChatID).Scan(&existing)
		if err == nil {
			return nil, fmt.Errorf("chat %s is already bound (binding %s)", b.ChatID, existing)
		}
		if !errors.Is(err, sql.ErrNoRows) {
			return nil, err
		}
		b.ID = util.NewID("imb")
		if _, err := s.db.Exec(
			`INSERT INTO im_bindings (`+bindingColumns+`)
			 VALUES (?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,NULL,'','',?,?)`,
			b.ID, b.ChannelID, b.ProjectID, b.ChatID, b.ChatName, b.TriggerMode, b.Keywords, b.AllowedAuthors,
			b.LaunchMode, boolInt(b.SkipDesign), b.DesignModel, b.DesignClaudeConfigID, b.DesignAgentServerID,
			b.CodingModel, b.CodingClaudeConfigID, b.CodingAgentServerID, b.Effort, b.CodingEffort,
			boolInt(b.AutoPush), boolInt(b.RequireConfirm), b.MaxConcurrentLaunches, b.Cursor, b.PollSeconds,
			boolInt(b.Active), now, now); err != nil {
			return nil, err
		}
		return s.GetBinding(ctx, b.ID)
	}
	// Update: cursor / last_* are runtime state and must survive an edit.
	if _, err := s.db.Exec(
		`UPDATE im_bindings SET project_id = ?, chat_id = ?, chat_name = ?, trigger_mode = ?, keywords = ?,
			allowed_authors = ?, launch_mode = ?, skip_design = ?, design_model = ?, design_claude_config_id = ?,
			design_agent_server_id = ?, coding_model = ?, coding_claude_config_id = ?, coding_agent_server_id = ?,
			effort = ?, coding_effort = ?, auto_push = ?, require_confirm = ?, max_concurrent_launches = ?,
			poll_seconds = ?, active = ?, updated_at = ?
		 WHERE id = ?`,
		b.ProjectID, b.ChatID, b.ChatName, b.TriggerMode, b.Keywords,
		b.AllowedAuthors, b.LaunchMode, boolInt(b.SkipDesign), b.DesignModel, b.DesignClaudeConfigID,
		b.DesignAgentServerID, b.CodingModel, b.CodingClaudeConfigID, b.CodingAgentServerID,
		b.Effort, b.CodingEffort, boolInt(b.AutoPush), boolInt(b.RequireConfirm), b.MaxConcurrentLaunches,
		b.PollSeconds, boolInt(b.Active), now, b.ID); err != nil {
		return nil, err
	}
	return s.GetBinding(ctx, b.ID)
}

// DeleteBinding removes a binding with its messages. Idempotent.
func (s *ChannelService) DeleteBinding(ctx context.Context, id string) error {
	if id == "" {
		return errors.New("binding id required")
	}
	if _, err := s.db.Exec(`DELETE FROM im_messages WHERE binding_id = ?`, id); err != nil {
		return err
	}
	_, err := s.db.Exec(`DELETE FROM im_bindings WHERE id = ?`, id)
	return err
}

// ── messages ───────────────────────────────────────────────────────────────

const messageColumns = `id, binding_id, channel_id, external_msg_id, thread_id, author_id, author_name, msg_text,
	mentions_bot, status, intent, requirement_id, reply_text, attempts, next_attempt_at, notified_status, created_at, updated_at`

func scanMessage(row interface{ Scan(...any) error }) (*model.IMMessage, error) {
	var m model.IMMessage
	if err := row.Scan(&m.ID, &m.BindingID, &m.ChannelID, &m.ExternalMsgID, &m.ThreadID,
		&m.AuthorID, &m.AuthorName, &m.Text, &m.MentionsBot, &m.Status, &m.Intent, &m.RequirementID, &m.ReplyText,
		&m.Attempts, &m.NextAttemptAt, &m.NotifiedStatus, &m.CreatedAt, &m.UpdatedAt); err != nil {
		return nil, err
	}
	return &m, nil
}

// ListMessages returns the most recent inbound messages of a channel,
// optionally filtered by status. limit <= 0 defaults to 50.
func (s *ChannelService) ListMessages(ctx context.Context, channelID, status string, limit int) ([]model.IMMessage, error) {
	if limit <= 0 || limit > 500 {
		limit = 50
	}
	query := `SELECT ` + messageColumns + ` FROM im_messages WHERE channel_id = ?`
	args := []any{channelID}
	if status != "" {
		query += ` AND status = ?`
		args = append(args, status)
	}
	query += ` ORDER BY created_at DESC LIMIT ?`
	args = append(args, limit)
	rows, err := s.db.Query(query, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []model.IMMessage{}
	for rows.Next() {
		m, err := scanMessage(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, *m)
	}
	return out, rows.Err()
}

// logf is a tiny indirection so the run path can log without importing a
// logger everywhere.
func channelLogf(format string, args ...any) { log.Printf("[im-channel] "+format, args...) }
