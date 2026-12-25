package channel

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"time"
)

const feishuDefaultBase = "https://open.feishu.cn/open-apis"

// maxFeishuPages bounds one fetch round. The poll cadence (>= 30s) plus the
// UNIQUE dedup make a deeper backfill unnecessary.
const maxFeishuPages = 5

// feishuTokenInvalidCode is returned when the cached tenant_access_token is
// no longer accepted (expired early / revoked). We refresh once and retry.
const feishuTokenInvalidCode = 99991663

type feishuProvider struct{}

func (p *feishuProvider) Kind() string { return "feishu" }

func feishuBase(cfg Config) string {
	if strings.TrimSpace(cfg.BaseURL) != "" {
		return strings.TrimRight(strings.TrimSpace(cfg.BaseURL), "/")
	}
	return feishuDefaultBase
}

// tenantToken is one cached tenant_access_token.
type tenantToken struct {
	value     string
	expiresAt time.Time
}

var (
	feishuTokenMu sync.Mutex
	feishuTokens  = map[string]tenantToken{}
)

// tokenKey identifies one credential so two channels never share a token.
func tokenKey(cfg Config) string { return feishuBase(cfg) + "|" + cfg.AppID + "|" + cfg.Secret }

// tenantAccessToken returns a valid tenant_access_token, minting a new one
// when the cached value is missing or within 5 minutes of expiry.
func tenantAccessToken(ctx context.Context, cfg Config, force bool) (string, error) {
	if cfg.AppID == "" || cfg.Secret == "" {
		return "", fmt.Errorf("feishu: app_id and app secret are required")
	}
	key := tokenKey(cfg)
	if !force {
		feishuTokenMu.Lock()
		tok, ok := feishuTokens[key]
		feishuTokenMu.Unlock()
		if ok && time.Now().Before(tok.expiresAt) {
			return tok.value, nil
		}
	}
	payload, _ := json.Marshal(map[string]string{"app_id": cfg.AppID, "app_secret": cfg.Secret})
	req, err := http.NewRequestWithContext(ctx, http.MethodPost,
		feishuBase(cfg)+"/auth/v3/tenant_access_token/internal", bytes.NewReader(payload))
	if err != nil {
		return "", fmt.Errorf("feishu: build token request: %w", err)
	}
	req.Header.Set("Content-Type", "application/json; charset=utf-8")
	resp, err := httpClient.Do(req)
	if err != nil {
		return "", fmt.Errorf("feishu: token request: %w", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode == http.StatusTooManyRequests {
		return "", &RateLimitError{RetryAfter: retryAfterFromHeader(resp.Header)}
	}
	raw, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if err != nil {
		return "", fmt.Errorf("feishu: read token response: %w", err)
	}
	var res struct {
		Code              int    `json:"code"`
		Msg               string `json:"msg"`
		TenantAccessToken string `json:"tenant_access_token"`
		Expire            int64  `json:"expire"`
	}
	if err := json.Unmarshal(raw, &res); err != nil {
		return "", fmt.Errorf("feishu: decode token response: %w", err)
	}
	if res.Code != 0 || res.TenantAccessToken == "" {
		return "", fmt.Errorf("feishu: token request failed (code %d): %s", res.Code, res.Msg)
	}
	ttl := time.Duration(res.Expire) * time.Second
	if ttl <= 0 {
		ttl = 2 * time.Hour
	}
	// Refresh 5 minutes early so a long fetch never crosses the boundary.
	refresh := ttl - 5*time.Minute
	if refresh < time.Minute {
		refresh = time.Minute
	}
	feishuTokenMu.Lock()
	feishuTokens[key] = tenantToken{value: res.TenantAccessToken, expiresAt: time.Now().Add(refresh)}
	feishuTokenMu.Unlock()
	return res.TenantAccessToken, nil
}

// feishuCall performs one authenticated API call and decodes the standard
// {code, msg, data} envelope. A non-zero code is an application error even
// though the HTTP status is 200. When the code says the token is invalid the
// token is re-minted once and the call retried.
func feishuCall(ctx context.Context, cfg Config, method, path string, query url.Values, body any, out any) error {
	err := feishuCallOnce(ctx, cfg, method, path, query, body, out)
	if err == nil {
		return nil
	}
	var apiErr *feishuAPIError
	if ok := asFeishuAPIError(err, &apiErr); ok && apiErr.Code == feishuTokenInvalidCode {
		if _, terr := tenantAccessToken(ctx, cfg, true); terr != nil {
			return terr
		}
		return feishuCallOnce(ctx, cfg, method, path, query, body, out)
	}
	return err
}

type feishuAPIError struct {
	Code int
	Msg  string
	Path string
}

func (e *feishuAPIError) Error() string {
	hint := ""
	switch e.Code {
	case 230002, 231203:
		hint = "（机器人可能不在该群，或缺少 im:message.group_msg 群消息权限）"
	}
	return fmt.Sprintf("feishu: %s failed (code %d): %s%s", e.Path, e.Code, e.Msg, hint)
}

func asFeishuAPIError(err error, target **feishuAPIError) bool {
	if e, ok := err.(*feishuAPIError); ok {
		*target = e
		return true
	}
	return false
}

func feishuCallOnce(ctx context.Context, cfg Config, method, path string, query url.Values, body any, out any) error {
	token, err := tenantAccessToken(ctx, cfg, false)
	if err != nil {
		return err
	}
	endpoint := feishuBase(cfg) + path
	if len(query) > 0 {
		endpoint += "?" + query.Encode()
	}
	var reader io.Reader
	if body != nil {
		payload, mErr := json.Marshal(body)
		if mErr != nil {
			return fmt.Errorf("feishu: marshal %s: %w", path, mErr)
		}
		reader = bytes.NewReader(payload)
	}
	req, err := http.NewRequestWithContext(ctx, method, endpoint, reader)
	if err != nil {
		return fmt.Errorf("feishu: build %s: %w", path, err)
	}
	req.Header.Set("Authorization", "Bearer "+token)
	if body != nil {
		req.Header.Set("Content-Type", "application/json; charset=utf-8")
	}
	resp, err := httpClient.Do(req)
	if err != nil {
		return fmt.Errorf("feishu: %s: %w", path, err)
	}
	defer resp.Body.Close()
	if resp.StatusCode == http.StatusTooManyRequests {
		return &RateLimitError{RetryAfter: retryAfterFromHeader(resp.Header)}
	}
	raw, err := io.ReadAll(io.LimitReader(resp.Body, 4<<20))
	if err != nil {
		return fmt.Errorf("feishu: read %s: %w", path, err)
	}
	var envelope struct {
		Code int             `json:"code"`
		Msg  string          `json:"msg"`
		Data json.RawMessage `json:"data"`
	}
	if err := json.Unmarshal(raw, &envelope); err != nil {
		return fmt.Errorf("feishu: decode %s (http %d): %s", path, resp.StatusCode, truncateErr(string(raw)))
	}
	if envelope.Code != 0 {
		return &feishuAPIError{Code: envelope.Code, Msg: envelope.Msg, Path: path}
	}
	if out != nil && len(envelope.Data) > 0 {
		if err := json.Unmarshal(envelope.Data, out); err != nil {
			return fmt.Errorf("feishu: decode %s data: %w", path, err)
		}
	}
	return nil
}

// Verify calls /bot/v3/info and returns the bot identity. This endpoint is
// the one exception to the {code,msg,data} envelope: it returns the bot
// object at the TOP level, so it gets its own decode path.
func (p *feishuProvider) Verify(ctx context.Context, cfg Config) (string, string, error) {
	token, err := tenantAccessToken(ctx, cfg, false)
	if err != nil {
		return "", "", err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, feishuBase(cfg)+"/bot/v3/info", nil)
	if err != nil {
		return "", "", fmt.Errorf("feishu: build bot info request: %w", err)
	}
	req.Header.Set("Authorization", "Bearer "+token)
	resp, err := httpClient.Do(req)
	if err != nil {
		return "", "", fmt.Errorf("feishu: bot info: %w", err)
	}
	defer resp.Body.Close()
	raw, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if err != nil {
		return "", "", fmt.Errorf("feishu: read bot info: %w", err)
	}
	var res struct {
		Code int    `json:"code"`
		Msg  string `json:"msg"`
		Bot  struct {
			OpenID  string `json:"open_id"`
			AppName string `json:"app_name"`
		} `json:"bot"`
	}
	if err := json.Unmarshal(raw, &res); err != nil {
		return "", "", fmt.Errorf("feishu: decode bot info: %w", err)
	}
	if res.Code != 0 {
		return "", "", &feishuAPIError{Code: res.Code, Msg: res.Msg, Path: "/bot/v3/info"}
	}
	if res.Bot.OpenID == "" {
		return "", "", fmt.Errorf("feishu: bot info returned no open_id")
	}
	return res.Bot.OpenID, res.Bot.AppName, nil
}

// ListChats returns the groups the bot has joined.
func (p *feishuProvider) ListChats(ctx context.Context, cfg Config) ([]Chat, error) {
	q := url.Values{}
	q.Set("page_size", "100")
	var res struct {
		Items []struct {
			ChatID   string `json:"chat_id"`
			Name     string `json:"name"`
			ChatMode string `json:"chat_mode"`
		} `json:"items"`
	}
	if err := feishuCall(ctx, cfg, http.MethodGet, "/im/v1/chats", q, nil, &res); err != nil {
		return nil, err
	}
	out := make([]Chat, 0, len(res.Items))
	for _, c := range res.Items {
		out = append(out, Chat{ID: c.ChatID, Name: c.Name, Type: c.ChatMode})
	}
	return out, nil
}

// feishuUserRef is a user identifier in an im/v1/messages entry. The API is
// not consistent about the shape: sender.sender_id is an object
// ({"open_id":..,"user_id":..,"union_id":..}) while mentions[].id is a BARE
// STRING (the mentioned user's open_id). Decoding either into a fixed struct
// makes a whole page fail to decode, so this type accepts both.
//
// It never returns an error: a user id is decoration (mention detection and
// author attribution), and one odd entry must not lose the entire page. An
// unexpected shape decodes to the zero value instead.
type feishuUserRef struct {
	OpenID string `json:"open_id"`
	UserID string `json:"user_id"`
}

func (u *feishuUserRef) UnmarshalJSON(b []byte) error {
	trimmed := bytes.TrimSpace(b)
	if len(trimmed) == 0 || bytes.Equal(trimmed, []byte("null")) {
		return nil
	}
	if trimmed[0] == '"' {
		// Bare string form — documented for mentions[].id (an open_id).
		var s string
		if err := json.Unmarshal(trimmed, &s); err != nil {
			return nil
		}
		u.OpenID = s
		return nil
	}
	if trimmed[0] == '{' {
		var obj struct {
			OpenID string `json:"open_id"`
			UserID string `json:"user_id"`
		}
		if err := json.Unmarshal(trimmed, &obj); err != nil {
			return nil
		}
		u.OpenID = obj.OpenID
		u.UserID = obj.UserID
	}
	return nil
}

// ID returns the best available identifier, preferring open_id.
func (u feishuUserRef) ID() string {
	if u.OpenID != "" {
		return u.OpenID
	}
	return u.UserID
}

// feishuMessage mirrors one entry of im/v1/messages.
type feishuMessage struct {
	MessageID  string `json:"message_id"`
	RootID     string `json:"root_id"`
	ParentID   string `json:"parent_id"`
	CreateTime string `json:"create_time"` // milliseconds, as a string
	MsgType    string `json:"msg_type"`
	Content    string `json:"content"`
	Sender     struct {
		SenderType string        `json:"sender_type"`
		SenderID   feishuUserRef `json:"sender_id"`
		SenderName string        `json:"sender_name"`
	} `json:"sender"`
	Mentions []struct {
		Key  string        `json:"key"`
		ID   feishuUserRef `json:"id"`
		Name string        `json:"name"`
	} `json:"mentions"`
}

// FetchMessages pulls chat history from the cursor (seconds) forward,
// following page_token for at most maxFeishuPages pages.
func (p *feishuProvider) FetchMessages(ctx context.Context, cfg Config, chatID, cursor string) (FetchResult, error) {
	var out []Message
	var maxMS int64
	pageToken := ""
	for page := 0; page < maxFeishuPages; page++ {
		q := url.Values{}
		q.Set("container_id_type", "chat")
		q.Set("container_id", chatID)
		q.Set("sort_type", "ByCreateTimeAsc")
		q.Set("page_size", "50")
		if cursor != "" {
			q.Set("start_time", cursor)
		}
		if pageToken != "" {
			q.Set("page_token", pageToken)
		}
		var res struct {
			Items     []feishuMessage `json:"items"`
			PageToken string          `json:"page_token"`
			HasMore   bool            `json:"has_more"`
		}
		if err := feishuCall(ctx, cfg, http.MethodGet, "/im/v1/messages", q, nil, &res); err != nil {
			return FetchResult{}, err
		}
		for _, m := range res.Items {
			ms, _ := strconv.ParseInt(m.CreateTime, 10, 64)
			if ms > maxMS {
				maxMS = ms
			}
			if m.Sender.SenderType == "app" {
				continue // the bot's own message (and other bots')
			}
			text := ParseFeishuContent(m.MsgType, m.Content)
			openIDs := make([]string, 0, len(m.Mentions))
			for _, mm := range m.Mentions {
				if id := mm.ID.ID(); id != "" {
					openIDs = append(openIDs, id)
				}
			}
			threadID := m.RootID
			if threadID == "" {
				threadID = m.MessageID
			}
			raw, _ := json.Marshal(m)
			authorID := m.Sender.SenderID.ID()
			out = append(out, Message{
				ID:          m.MessageID,
				ThreadID:    threadID,
				ChatID:      chatID,
				AuthorID:    authorID,
				AuthorName:  m.Sender.SenderName,
				Text:        TruncateText(text, MaxTextBytes),
				MentionsBot: FeishuMentionsBot(openIDs, text, cfg.BotUserID, cfg.BotName),
				IsBot:       false,
				Permalink:   "",
				Timestamp:   time.UnixMilli(ms).UTC(),
				Raw:         string(raw),
			})
		}
		if !res.HasMore || res.PageToken == "" {
			break
		}
		pageToken = res.PageToken
	}
	newCursor := cursor
	if maxMS > 0 {
		newCursor = FeishuCursor(maxMS)
	}
	return FetchResult{Messages: out, Cursor: newCursor}, nil
}

// newUUID returns a random v4 UUID used as the send idempotency key so a
// retried POST cannot post the same reply twice.
func newUUID() string {
	var b [16]byte
	if _, err := rand.Read(b[:]); err != nil {
		return strconv.FormatInt(time.Now().UnixNano(), 16)
	}
	b[6] = (b[6] & 0x0f) | 0x40
	b[8] = (b[8] & 0x3f) | 0x80
	return fmt.Sprintf("%x-%x-%x-%x-%x", b[0:4], b[4:6], b[6:8], b[8:10], b[10:16])
}

// SendMessage posts text. With a threadID it replies to that message in its
// thread (the documented reply endpoint); without one it posts to the chat.
func (p *feishuProvider) SendMessage(ctx context.Context, cfg Config, chatID, threadID, text string) error {
	content, err := json.Marshal(map[string]string{"text": text})
	if err != nil {
		return fmt.Errorf("feishu: marshal content: %w", err)
	}
	if threadID != "" {
		body := map[string]any{
			"msg_type":        "text",
			"content":         string(content),
			"reply_in_thread": true,
			"uuid":            newUUID(),
		}
		return feishuCall(ctx, cfg, http.MethodPost, "/im/v1/messages/"+url.PathEscape(threadID)+"/reply", nil, body, nil)
	}
	q := url.Values{}
	q.Set("receive_id_type", "chat_id")
	body := map[string]any{
		"receive_id": chatID,
		"msg_type":   "text",
		"content":    string(content),
	}
	return feishuCall(ctx, cfg, http.MethodPost, "/im/v1/messages", q, body, nil)
}
