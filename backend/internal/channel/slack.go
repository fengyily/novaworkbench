package channel

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"sort"
	"strings"
)

// slackDefaultBase is the official API root; cfg.BaseURL overrides it (used
// by the tests' httptest server and by Slack-compatible gateways).
const slackDefaultBase = "https://slack.com/api"

// maxSlackThreadsPerFetch bounds how many conversation threads we pull
// replies for in one round. Slack rate-limits conversations.replies hard for
// non-Marketplace apps, and a busy channel can have dozens of threads.
const maxSlackThreadsPerFetch = 10

type slackProvider struct{}

func (p *slackProvider) Kind() string { return "slack" }

func slackBase(cfg Config) string {
	if strings.TrimSpace(cfg.BaseURL) != "" {
		return strings.TrimRight(strings.TrimSpace(cfg.BaseURL), "/")
	}
	return slackDefaultBase
}

// slackCall performs one Slack Web API call. Slack answers application-level
// failures with HTTP 200 + {"ok": false, "error": "..."}, so the ok flag MUST
// be checked — a bare status check would treat every failure as success.
func slackCall(ctx context.Context, cfg Config, method, path string, query url.Values, body any, out any) error {
	endpoint := slackBase(cfg) + path
	if len(query) > 0 {
		endpoint += "?" + query.Encode()
	}
	var reader io.Reader
	if body != nil {
		payload, err := json.Marshal(body)
		if err != nil {
			return fmt.Errorf("slack: marshal %s: %w", method, err)
		}
		reader = bytes.NewReader(payload)
	}
	req, err := http.NewRequestWithContext(ctx, method, endpoint, reader)
	if err != nil {
		return fmt.Errorf("slack: build %s %s: %w", method, path, err)
	}
	req.Header.Set("Authorization", "Bearer "+cfg.Secret)
	if body != nil {
		req.Header.Set("Content-Type", "application/json; charset=utf-8")
	}
	resp, err := httpClient.Do(req)
	if err != nil {
		return fmt.Errorf("slack: %s %s: %w", method, path, err)
	}
	defer resp.Body.Close()
	if resp.StatusCode == http.StatusTooManyRequests {
		return &RateLimitError{RetryAfter: retryAfterFromHeader(resp.Header)}
	}
	raw, err := io.ReadAll(io.LimitReader(resp.Body, 4<<20))
	if err != nil {
		return fmt.Errorf("slack: read %s: %w", path, err)
	}
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("slack: %s %s: http %d: %s", method, path, resp.StatusCode, truncateErr(string(raw)))
	}
	var envelope struct {
		OK    bool   `json:"ok"`
		Error string `json:"error"`
	}
	if err := json.Unmarshal(raw, &envelope); err != nil {
		return fmt.Errorf("slack: decode %s: %w", path, err)
	}
	if !envelope.OK {
		if envelope.Error == "ratelimited" {
			return &RateLimitError{RetryAfter: retryAfterFromHeader(resp.Header)}
		}
		return fmt.Errorf("slack: %s failed: %s", path, envelope.Error)
	}
	if out != nil {
		if err := json.Unmarshal(raw, out); err != nil {
			return fmt.Errorf("slack: decode %s payload: %w", path, err)
		}
	}
	return nil
}

func truncateErr(s string) string {
	s = strings.TrimSpace(s)
	if len(s) > 512 {
		return s[:512] + "…"
	}
	return s
}

// Verify calls auth.test and returns the bot identity.
func (p *slackProvider) Verify(ctx context.Context, cfg Config) (string, string, error) {
	var res struct {
		UserID string `json:"user_id"`
		BotID  string `json:"bot_id"`
		User   string `json:"user"`
		Team   string `json:"team"`
	}
	if err := slackCall(ctx, cfg, http.MethodPost, "/auth.test", nil, map[string]any{}, &res); err != nil {
		return "", "", err
	}
	if res.UserID == "" {
		return "", "", fmt.Errorf("slack: auth.test returned no user_id")
	}
	return res.UserID, res.User, nil
}

// ListChats returns the public + private channels the bot is a member of.
func (p *slackProvider) ListChats(ctx context.Context, cfg Config) ([]Chat, error) {
	q := url.Values{}
	q.Set("types", "public_channel,private_channel")
	q.Set("exclude_archived", "true")
	q.Set("limit", "200")
	var res struct {
		Channels []struct {
			ID        string `json:"id"`
			Name      string `json:"name"`
			IsPrivate bool   `json:"is_private"`
		} `json:"channels"`
	}
	if err := slackCall(ctx, cfg, http.MethodGet, "/conversations.list", q, nil, &res); err != nil {
		return nil, err
	}
	out := make([]Chat, 0, len(res.Channels))
	for _, c := range res.Channels {
		typ := "public_channel"
		if c.IsPrivate {
			typ = "private_channel"
		}
		out = append(out, Chat{ID: c.ID, Name: c.Name, Type: typ})
	}
	return out, nil
}

// slackMessage is the subset of a conversations.history / replies entry we
// need. ReplyCount + ThreadTS identify a thread parent whose replies are NOT
// part of conversations.history and therefore need a second call.
type slackMessage struct {
	TS          string `json:"ts"`
	ThreadTS    string `json:"thread_ts"`
	User        string `json:"user"`
	Username    string `json:"username"`
	Text        string `json:"text"`
	Subtype     string `json:"subtype"`
	BotID       string `json:"bot_id"`
	ReplyCount  int    `json:"reply_count"`
	LatestReply string `json:"latest_reply"`
}

// FetchMessages pulls one window of channel history plus the replies of the
// most recently active threads. Bot messages (our own replies included) are
// filtered out here so the service never has to reason about them.
func (p *slackProvider) FetchMessages(ctx context.Context, cfg Config, chatID, cursor string) (FetchResult, error) {
	q := url.Values{}
	q.Set("channel", chatID)
	q.Set("limit", "200")
	q.Set("inclusive", "true")
	if cursor != "" {
		q.Set("oldest", cursor)
	}
	var res struct {
		Messages []slackMessage `json:"messages"`
	}
	if err := slackCall(ctx, cfg, http.MethodGet, "/conversations.history", q, nil, &res); err != nil {
		return FetchResult{}, err
	}

	parents := make([]slackMessage, 0, len(res.Messages))
	for _, m := range res.Messages {
		if m.ReplyCount > 0 && (m.ThreadTS == "" || m.ThreadTS == m.TS) {
			parents = append(parents, m)
		}
	}
	sort.SliceStable(parents, func(i, j int) bool {
		return MaxSlackTS(parents[i].LatestReply, parents[i].TS) > MaxSlackTS(parents[j].LatestReply, parents[j].TS)
	})
	if len(parents) > maxSlackThreadsPerFetch {
		parents = parents[:maxSlackThreadsPerFetch]
	}

	var collected []slackMessage
	collected = append(collected, res.Messages...)
	for _, parent := range parents {
		rq := url.Values{}
		rq.Set("channel", chatID)
		rq.Set("ts", parent.TS)
		rq.Set("limit", "200")
		var rr struct {
			Messages []slackMessage `json:"messages"`
		}
		if err := slackCall(ctx, cfg, http.MethodGet, "/conversations.replies", rq, nil, &rr); err != nil {
			// A rate limit must abort the whole round so the queue defers the
			// binding; any other per-thread failure is logged by the caller and
			// simply skips that thread.
			if _, ok := AsRateLimit(err); ok {
				return FetchResult{}, err
			}
			continue
		}
		collected = append(collected, rr.Messages...)
	}

	cursorOut := cursor
	out := make([]Message, 0, len(collected))
	seen := make(map[string]bool, len(collected))
	for _, m := range collected {
		if m.TS == "" || seen[m.TS] {
			continue
		}
		seen[m.TS] = true
		cursorOut = MaxSlackTS(cursorOut, m.TS)
		if m.Subtype == "bot_message" || m.BotID != "" || (cfg.BotUserID != "" && m.User == cfg.BotUserID) {
			continue
		}
		text, mentioned := StripSlackMention(m.Text, cfg.BotUserID)
		threadID := m.ThreadTS
		if threadID == "" {
			threadID = m.TS
		}
		raw, _ := json.Marshal(m)
		out = append(out, Message{
			ID:          m.TS,
			ThreadID:    threadID,
			ChatID:      chatID,
			AuthorID:    m.User,
			AuthorName:  m.Username,
			Text:        TruncateText(text, MaxTextBytes),
			MentionsBot: mentioned,
			IsBot:       false,
			Permalink:   fmt.Sprintf("slack://channel/%s/p/%s", chatID, strings.ReplaceAll(m.TS, ".", "")),
			Timestamp:   SlackTSTime(m.TS),
			Raw:         string(raw),
		})
	}
	return FetchResult{Messages: out, Cursor: cursorOut}, nil
}

// SendMessage posts text into a channel, optionally in a thread. An empty
// threadID posts to the channel itself.
func (p *slackProvider) SendMessage(ctx context.Context, cfg Config, chatID, threadID, text string) error {
	body := map[string]any{"channel": chatID, "text": text}
	if threadID != "" {
		body["thread_ts"] = threadID
	}
	return slackCall(ctx, cfg, http.MethodPost, "/chat.postMessage", nil, body, nil)
}
