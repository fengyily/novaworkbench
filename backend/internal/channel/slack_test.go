package channel

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func slackTestServer(t *testing.T, handler http.HandlerFunc) (Config, func()) {
	t.Helper()
	srv := httptest.NewServer(handler)
	return Config{Kind: "slack", BaseURL: srv.URL, Secret: "xoxb-test", BotUserID: "U_BOT"}, srv.Close
}

func TestSlackVerify(t *testing.T) {
	cfg, closeFn := slackTestServer(t, func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/auth.test" {
			t.Errorf("path = %s", r.URL.Path)
		}
		if got := r.Header.Get("Authorization"); got != "Bearer xoxb-test" {
			t.Errorf("auth header = %q", got)
		}
		json.NewEncoder(w).Encode(map[string]any{"ok": true, "user_id": "U_BOT", "user": "nova"})
	})
	defer closeFn()

	id, name, err := (&slackProvider{}).Verify(context.Background(), cfg)
	if err != nil {
		t.Fatalf("verify: %v", err)
	}
	if id != "U_BOT" || name != "nova" {
		t.Fatalf("got (%q, %q)", id, name)
	}
}

// Slack reports application errors with HTTP 200 + ok:false — a status-only
// check would treat "channel_not_found" as success.
func TestSlackAppLevelError(t *testing.T) {
	cfg, closeFn := slackTestServer(t, func(w http.ResponseWriter, r *http.Request) {
		json.NewEncoder(w).Encode(map[string]any{"ok": false, "error": "channel_not_found"})
	})
	defer closeFn()

	_, err := (&slackProvider{}).FetchMessages(context.Background(), cfg, "C1", "")
	if err == nil || !strings.Contains(err.Error(), "channel_not_found") {
		t.Fatalf("expected app-level error, got %v", err)
	}
}

func TestSlackRateLimit(t *testing.T) {
	cfg, closeFn := slackTestServer(t, func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Retry-After", "42")
		w.WriteHeader(http.StatusTooManyRequests)
	})
	defer closeFn()

	_, err := (&slackProvider{}).FetchMessages(context.Background(), cfg, "C1", "")
	rl, ok := AsRateLimit(err)
	if !ok {
		t.Fatalf("expected RateLimitError, got %v", err)
	}
	if rl.RetryAfter.Seconds() != 42 {
		t.Fatalf("retry after = %s", rl.RetryAfter)
	}
}

// Thread replies are NOT part of conversations.history, so the provider must
// pull them with a second conversations.replies call.
func TestSlackFetchMessagesWithThreads(t *testing.T) {
	var repliesCalls int
	cfg, closeFn := slackTestServer(t, func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/conversations.history":
			if got := r.URL.Query().Get("oldest"); got != "100.000000" {
				t.Errorf("oldest = %q", got)
			}
			json.NewEncoder(w).Encode(map[string]any{
				"ok": true,
				"messages": []map[string]any{
					{"ts": "100.000000", "user": "U1", "text": "<@U_BOT> 加个导出按钮", "reply_count": 1, "latest_reply": "101.000000"},
					{"ts": "99.000000", "user": "U_BOT", "text": "bot reply", "subtype": "bot_message"},
					{"ts": "98.000000", "user": "U2", "text": "闲聊"},
				},
			})
		case "/conversations.replies":
			repliesCalls++
			json.NewEncoder(w).Encode(map[string]any{
				"ok": true,
				"messages": []map[string]any{
					{"ts": "100.000000", "user": "U1", "text": "<@U_BOT> 加个导出按钮", "thread_ts": "100.000000"},
					{"ts": "101.000000", "user": "U1", "text": "确认", "thread_ts": "100.000000"},
				},
			})
		default:
			t.Errorf("unexpected path %s", r.URL.Path)
		}
	})
	defer closeFn()

	res, err := (&slackProvider{}).FetchMessages(context.Background(), cfg, "C1", "100.000000")
	if err != nil {
		t.Fatalf("fetch: %v", err)
	}
	if repliesCalls != 1 {
		t.Fatalf("replies calls = %d, want 1", repliesCalls)
	}
	if len(res.Messages) != 3 {
		t.Fatalf("messages = %d (%+v), want 3 (bot message filtered)", len(res.Messages), res.Messages)
	}
	var mention, confirm *Message
	for i := range res.Messages {
		m := &res.Messages[i]
		switch m.ID {
		case "100.000000":
			mention = m
		case "101.000000":
			confirm = m
		}
	}
	if mention == nil || !mention.MentionsBot || mention.Text != "加个导出按钮" {
		t.Fatalf("mention message wrong: %+v", mention)
	}
	if confirm == nil || confirm.ThreadID != "100.000000" {
		t.Fatalf("thread reply wrong: %+v", confirm)
	}
	if res.Cursor != "101.000000" {
		t.Fatalf("cursor = %q, want 101.000000", res.Cursor)
	}
}

func TestSlackSendMessage(t *testing.T) {
	var body map[string]any
	cfg, closeFn := slackTestServer(t, func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/chat.postMessage" {
			t.Errorf("path = %s", r.URL.Path)
		}
		json.NewDecoder(r.Body).Decode(&body)
		json.NewEncoder(w).Encode(map[string]any{"ok": true})
	})
	defer closeFn()

	if err := (&slackProvider{}).SendMessage(context.Background(), cfg, "C1", "100.000000", "已创建需求"); err != nil {
		t.Fatalf("send: %v", err)
	}
	if body["channel"] != "C1" || body["thread_ts"] != "100.000000" || body["text"] != "已创建需求" {
		t.Fatalf("body = %+v", body)
	}
}

func TestNewRegistry(t *testing.T) {
	if _, err := New("slack"); err != nil {
		t.Fatalf("slack: %v", err)
	}
	if _, err := New("feishu"); err != nil {
		t.Fatalf("feishu: %v", err)
	}
	if _, err := New("wechat"); err == nil {
		t.Fatal("unknown kind must error")
	}
}
