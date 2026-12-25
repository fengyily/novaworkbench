// Package channel abstracts inbound/outbound IM access behind a small
// Provider interface so Nova can talk to Slack, 飞书 and (later) other IMs
// without any layer above knowing which one is in use.
//
// Design constraints (see the requirement's technical plan):
//
//   - Pull-only. Nova is local-first and usually sits behind NAT, so there is
//     no public URL for a webhook and no WebSocket dependency in stdlib.
//     Inbound messages are fetched from each provider's history API.
//   - Zero new dependencies: stdlib net/http + encoding/json only, mirroring
//     internal/platform.
//   - Adding an IM = adding one file implementing Provider + one case in New.
package channel

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"time"
)

// MaxTextBytes caps an inbound message body. Channel messages are untrusted
// input that can end up in a coding agent's prompt, so the body is truncated
// before it is stored or analyzed.
const MaxTextBytes = 32 * 1024

// Config carries everything a provider needs for one call. Secret is the
// PLAINTEXT credential (Slack bot token / Feishu app secret); it only ever
// lives in memory — the database holds AES-256-GCM ciphertext.
type Config struct {
	Kind      string
	AppID     string
	BaseURL   string
	Secret    string
	BotUserID string
	BotName   string
}

// Chat is one conversation the bot can see (a Slack channel, a Feishu group).
type Chat struct {
	ID   string `json:"id"`
	Name string `json:"name"`
	Type string `json:"type"` // "public_channel" | "private_channel" | "group" | ""
}

// Message is one inbound chat message, normalized across providers.
type Message struct {
	ID          string    `json:"id"`
	ThreadID    string    `json:"thread_id"`
	ChatID      string    `json:"chat_id"`
	AuthorID    string    `json:"author_id"`
	AuthorName  string    `json:"author_name"`
	Text        string    `json:"text"`
	MentionsBot bool      `json:"mentions_bot"`
	IsBot       bool      `json:"is_bot"`
	Permalink   string    `json:"permalink"`
	Timestamp   time.Time `json:"timestamp"`
	// Raw is the provider's original JSON for the audit trail
	// (requirements.source_data).
	Raw string `json:"raw"`
}

// FetchResult is one page-window of history plus the new cursor. The cursor
// only narrows the next fetch window; correctness relies on the
// UNIQUE(channel_id, external_msg_id) dedup in the database.
type FetchResult struct {
	Messages []Message
	Cursor   string
}

// Provider is the per-IM surface. Implementations must be safe for
// concurrent use across different chats.
type Provider interface {
	Kind() string
	// Verify validates the credential and returns the bot identity used by
	// the mention trigger gate.
	Verify(ctx context.Context, cfg Config) (botUserID, botName string, err error)
	ListChats(ctx context.Context, cfg Config) ([]Chat, error)
	FetchMessages(ctx context.Context, cfg Config, chatID, cursor string) (FetchResult, error)
	SendMessage(ctx context.Context, cfg Config, chatID, threadID, text string) error
}

// RateLimitError is returned when the provider answered 429 (or an
// application-level rate-limit code). The queue uses RetryAfter to defer the
// binding instead of burning attempts.
type RateLimitError struct {
	RetryAfter time.Duration
}

func (e *RateLimitError) Error() string {
	if e.RetryAfter > 0 {
		return fmt.Sprintf("channel rate limited, retry after %s", e.RetryAfter)
	}
	return "channel rate limited"
}

// AsRateLimit extracts a *RateLimitError from err, if present.
func AsRateLimit(err error) (*RateLimitError, bool) {
	var rl *RateLimitError
	if errors.As(err, &rl) {
		return rl, true
	}
	return nil, false
}

// retryAfterFromHeader parses a Retry-After header (seconds). Unparsable or
// absent values fall back to 60s so a deferred fetch still makes progress.
func retryAfterFromHeader(h http.Header) time.Duration {
	raw := strings.TrimSpace(h.Get("Retry-After"))
	if raw == "" {
		return 60 * time.Second
	}
	var secs int
	if _, err := fmt.Sscanf(raw, "%d", &secs); err != nil || secs <= 0 {
		return 60 * time.Second
	}
	d := time.Duration(secs) * time.Second
	if d > 30*time.Minute {
		return 30 * time.Minute
	}
	return d
}

// httpClient is shared by all providers. The timeout bounds a single API
// call; the per-binding poll cadence (>= 30s) bounds the overall rate.
var httpClient = &http.Client{Timeout: 30 * time.Second}

// New returns the Provider registered under kind.
func New(kind string) (Provider, error) {
	switch kind {
	case "slack":
		return &slackProvider{}, nil
	case "feishu":
		return &feishuProvider{}, nil
	default:
		return nil, fmt.Errorf("unsupported channel kind: %q (must be slack or feishu)", kind)
	}
}

// Kinds returns the registered provider kinds (for the settings UI).
func Kinds() []string { return []string{"slack", "feishu"} }
