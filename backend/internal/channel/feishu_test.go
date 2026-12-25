package channel

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
)

func feishuTestConfig(t *testing.T, handler http.HandlerFunc) (Config, func()) {
	t.Helper()
	srv := httptest.NewServer(handler)
	cfg := Config{Kind: "feishu", AppID: "cli_test", Secret: "sec", BaseURL: srv.URL, BotUserID: "ou_bot", BotName: "NovaBot"}
	return cfg, srv.Close
}

func writeFeishuData(w http.ResponseWriter, data any) {
	json.NewEncoder(w).Encode(map[string]any{"code": 0, "msg": "success", "data": data})
}

// The tenant token is cached in-process; a second call must not re-mint it.
func TestFeishuTokenCached(t *testing.T) {
	var tokenCalls int32
	cfg, closeFn := feishuTestConfig(t, func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/auth/v3/tenant_access_token/internal":
			atomic.AddInt32(&tokenCalls, 1)
			json.NewEncoder(w).Encode(map[string]any{"code": 0, "tenant_access_token": "t-1", "expire": 7200})
		case "/im/v1/chats":
			writeFeishuData(w, map[string]any{"items": []map[string]any{{"chat_id": "oc_1", "name": "研发群", "chat_mode": "group"}}})
		default:
			t.Errorf("unexpected path %s", r.URL.Path)
		}
	})
	defer closeFn()

	p := &feishuProvider{}
	for i := 0; i < 2; i++ {
		chats, err := p.ListChats(context.Background(), cfg)
		if err != nil {
			t.Fatalf("list chats: %v", err)
		}
		if len(chats) != 1 || chats[0].ID != "oc_1" {
			t.Fatalf("chats = %+v", chats)
		}
	}
	if n := atomic.LoadInt32(&tokenCalls); n != 1 {
		t.Fatalf("token calls = %d, want 1 (cached)", n)
	}
}

// An expired/revoked token (code 99991663) must trigger exactly one refresh
// and a retry of the original call.
func TestFeishuTokenRefreshRetry(t *testing.T) {
	var tokenCalls, messageCalls int32
	cfg, closeFn := feishuTestConfig(t, func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/auth/v3/tenant_access_token/internal":
			n := atomic.AddInt32(&tokenCalls, 1)
			json.NewEncoder(w).Encode(map[string]any{"code": 0, "tenant_access_token": "t-" + string(rune('0'+n)), "expire": 7200})
		case "/im/v1/messages":
			n := atomic.AddInt32(&messageCalls, 1)
			if n == 1 {
				json.NewEncoder(w).Encode(map[string]any{"code": 99991663, "msg": "token invalid"})
				return
			}
			writeFeishuData(w, map[string]any{"items": []any{}, "has_more": false})
		default:
			t.Errorf("unexpected path %s", r.URL.Path)
		}
	})
	defer closeFn()

	if _, err := (&feishuProvider{}).FetchMessages(context.Background(), cfg, "oc_1", ""); err != nil {
		t.Fatalf("fetch: %v", err)
	}
	if n := atomic.LoadInt32(&messageCalls); n != 2 {
		t.Fatalf("message calls = %d, want 2 (one retry)", n)
	}
	if n := atomic.LoadInt32(&tokenCalls); n != 2 {
		t.Fatalf("token calls = %d, want 2", n)
	}
}

// Pagination follows page_token; app-sender messages are dropped; the cursor
// advances to the newest create_time.
func TestFeishuFetchMessagesPaginates(t *testing.T) {
	cfg, closeFn := feishuTestConfig(t, func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/auth/v3/tenant_access_token/internal":
			json.NewEncoder(w).Encode(map[string]any{"code": 0, "tenant_access_token": "t-1", "expire": 7200})
		case "/im/v1/messages":
			q := r.URL.Query()
			if q.Get("start_time") != "1700000000" {
				t.Errorf("start_time = %q", q.Get("start_time"))
			}
			if q.Get("page_token") == "" {
				writeFeishuData(w, map[string]any{
					"items": []map[string]any{
						{
							"message_id": "om_1", "create_time": "1700000001000", "msg_type": "text",
							"content":  `{"text":"@NovaBot 修登录页"}`,
							"sender":   map[string]any{"sender_type": "user", "sender_id": map[string]any{"open_id": "ou_u1"}},
							"mentions": []map[string]any{{"id": map[string]any{"open_id": "ou_bot"}}},
						},
						{
							"message_id": "om_bot", "create_time": "1700000002000", "msg_type": "text",
							"content": `{"text":"已创建"}`,
							"sender":  map[string]any{"sender_type": "app", "sender_id": map[string]any{"open_id": "ou_bot"}},
						},
					},
					"page_token": "next", "has_more": true,
				})
				return
			}
			writeFeishuData(w, map[string]any{
				"items": []map[string]any{
					{
						"message_id": "om_2", "root_id": "om_1", "create_time": "1700000003000", "msg_type": "text",
						"content": `{"text":"确认"}`,
						"sender":  map[string]any{"sender_type": "user", "sender_id": map[string]any{"open_id": "ou_u1"}},
					},
				},
				"has_more": false,
			})
		default:
			t.Errorf("unexpected path %s", r.URL.Path)
		}
	})
	defer closeFn()

	res, err := (&feishuProvider{}).FetchMessages(context.Background(), cfg, "oc_1", "1700000000")
	if err != nil {
		t.Fatalf("fetch: %v", err)
	}
	if len(res.Messages) != 2 {
		t.Fatalf("messages = %d (%+v), want 2 (app sender filtered)", len(res.Messages), res.Messages)
	}
	if !res.Messages[0].MentionsBot {
		t.Fatal("mention not detected")
	}
	if res.Messages[1].ThreadID != "om_1" {
		t.Fatalf("thread id = %q", res.Messages[1].ThreadID)
	}
	if res.Cursor != "1700000003" {
		t.Fatalf("cursor = %q", res.Cursor)
	}
}

// Missing group-message permission is the most common setup mistake; the
// error must say so instead of surfacing a bare code.
func TestFeishuGroupPermissionError(t *testing.T) {
	cfg, closeFn := feishuTestConfig(t, func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/auth/v3/tenant_access_token/internal" {
			json.NewEncoder(w).Encode(map[string]any{"code": 0, "tenant_access_token": "t-1", "expire": 7200})
			return
		}
		json.NewEncoder(w).Encode(map[string]any{"code": 230002, "msg": "no permission"})
	})
	defer closeFn()

	_, err := (&feishuProvider{}).FetchMessages(context.Background(), cfg, "oc_1", "")
	if err == nil || !strings.Contains(err.Error(), "im:message.group_msg") {
		t.Fatalf("expected permission hint, got %v", err)
	}
}

func TestFeishuSendMessageThreadReply(t *testing.T) {
	var replyPath string
	var body map[string]any
	cfg, closeFn := feishuTestConfig(t, func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/auth/v3/tenant_access_token/internal":
			json.NewEncoder(w).Encode(map[string]any{"code": 0, "tenant_access_token": "t-1", "expire": 7200})
		default:
			replyPath = r.URL.Path
			json.NewDecoder(r.Body).Decode(&body)
			writeFeishuData(w, map[string]any{"message_id": "om_new"})
		}
	})
	defer closeFn()

	if err := (&feishuProvider{}).SendMessage(context.Background(), cfg, "oc_1", "om_1", "需求已创建"); err != nil {
		t.Fatalf("send: %v", err)
	}
	if replyPath != "/im/v1/messages/om_1/reply" {
		t.Fatalf("path = %q", replyPath)
	}
	if body["reply_in_thread"] != true || body["msg_type"] != "text" {
		t.Fatalf("body = %+v", body)
	}
	if !strings.Contains(body["content"].(string), "需求已创建") {
		t.Fatalf("content = %v", body["content"])
	}
}

func TestFeishuVerify(t *testing.T) {
	cfg, closeFn := feishuTestConfig(t, func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/auth/v3/tenant_access_token/internal" {
			json.NewEncoder(w).Encode(map[string]any{"code": 0, "tenant_access_token": "t-1", "expire": 7200})
			return
		}
		// bot/v3/info answers WITHOUT the {code,msg,data} envelope.
		json.NewEncoder(w).Encode(map[string]any{"code": 0, "bot": map[string]any{"open_id": "ou_bot", "app_name": "NovaBot"}})
	})
	defer closeFn()

	id, name, err := (&feishuProvider{}).Verify(context.Background(), cfg)
	if err != nil {
		t.Fatalf("verify: %v", err)
	}
	if id != "ou_bot" || name != "NovaBot" {
		t.Fatalf("got (%q,%q)", id, name)
	}
}
