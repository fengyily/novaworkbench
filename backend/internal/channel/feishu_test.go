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

// The live im/v1/messages payload carries mentions[].id as a BARE STRING
// (the mentioned user's open_id), not an object. A strict struct made the
// whole page fail to decode ("cannot unmarshal string into ... id"), so both
// shapes must decode and both must detect the bot mention.
func TestFeishuFetchMessagesMentionIDShapes(t *testing.T) {
	cfg, closeFn := feishuTestConfig(t, func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/auth/v3/tenant_access_token/internal":
			json.NewEncoder(w).Encode(map[string]any{"code": 0, "tenant_access_token": "t-1", "expire": 7200})
		case "/im/v1/messages":
			writeFeishuData(w, map[string]any{
				"items": []map[string]any{
					{
						// Real-world shape: id is a string, sender_id is an object.
						"message_id": "om_str", "create_time": "1700000001000", "msg_type": "text",
						"content": `{"text":"@_user_1 修登录页"}`,
						"sender": map[string]any{
							"sender_type": "user",
							"sender_id":   map[string]any{"open_id": "ou_u1", "user_id": "u1"},
						},
						"mentions": []map[string]any{
							{"key": "@_user_1", "id": "ou_bot", "name": "NovaBot", "tenant_key": "tk"},
						},
					},
					{
						// Mixed: string mention id that is NOT the bot, plus an
						// object-shaped sender_id fallback (user_id only).
						"message_id": "om_other", "create_time": "1700000002000", "msg_type": "text",
						"content": `{"text":"@_user_2 你好"}`,
						"sender": map[string]any{
							"sender_type": "user",
							"sender_id":   map[string]any{"user_id": "u2"},
						},
						"mentions": []map[string]any{
							{"key": "@_user_2", "id": "ou_u2", "name": "Someone"},
							{"key": "@_user_3", "id": map[string]any{"open_id": "ou_u3"}, "name": "Other"},
						},
					},
					{
						// An unexpected mention shape must not sink the page.
						"message_id": "om_weird", "create_time": "1700000003000", "msg_type": "text",
						"content": `{"text":"无提及"}`,
						"sender":  map[string]any{"sender_type": "user", "sender_id": "ou_u3"},
						"mentions": []map[string]any{
							{"key": "@_user_4", "id": 12345, "name": "Number"},
							{"key": "@_user_5", "id": nil, "name": "Null"},
						},
					},
				},
				"has_more": false,
			})
		default:
			t.Errorf("unexpected path %s", r.URL.Path)
		}
	})
	defer closeFn()

	res, err := (&feishuProvider{}).FetchMessages(context.Background(), cfg, "oc_1", "")
	if err != nil {
		t.Fatalf("fetch: %v", err)
	}
	if len(res.Messages) != 3 {
		t.Fatalf("messages = %d (%+v), want 3", len(res.Messages), res.Messages)
	}
	if !res.Messages[0].MentionsBot {
		t.Fatalf("string mention id did not detect the bot: %+v", res.Messages[0])
	}
	if res.Messages[0].AuthorID != "ou_u1" {
		t.Fatalf("author id = %q, want ou_u1", res.Messages[0].AuthorID)
	}
	if res.Messages[1].MentionsBot {
		t.Fatalf("non-bot mention flagged as bot: %+v", res.Messages[1])
	}
	if res.Messages[1].AuthorID != "u2" {
		t.Fatalf("author id fallback = %q, want u2", res.Messages[1].AuthorID)
	}
	if res.Messages[2].MentionsBot || res.Messages[2].AuthorID != "ou_u3" {
		t.Fatalf("unexpected decode for odd shapes: %+v", res.Messages[2])
	}
}

func TestFeishuUserRefUnmarshal(t *testing.T) {
	cases := []struct {
		raw  string
		want feishuUserRef
		id   string
	}{
		{`"ou_1"`, feishuUserRef{OpenID: "ou_1"}, "ou_1"},
		{`{"open_id":"ou_2","user_id":"u2","union_id":"on_2"}`, feishuUserRef{OpenID: "ou_2", UserID: "u2"}, "ou_2"},
		{`{"user_id":"u3"}`, feishuUserRef{UserID: "u3"}, "u3"},
		{`{}`, feishuUserRef{}, ""},
		{`null`, feishuUserRef{}, ""},
		{`""`, feishuUserRef{}, ""},
		{`123`, feishuUserRef{}, ""},
		{`["ou_x"]`, feishuUserRef{}, ""},
		{`  "ou_4"  `, feishuUserRef{OpenID: "ou_4"}, "ou_4"},
	}
	for _, tc := range cases {
		var got feishuUserRef
		if err := json.Unmarshal([]byte(tc.raw), &got); err != nil {
			t.Fatalf("unmarshal %s: %v", tc.raw, err)
		}
		if got != tc.want || got.ID() != tc.id {
			t.Fatalf("unmarshal %s = %+v (id %q), want %+v (id %q)", tc.raw, got, got.ID(), tc.want, tc.id)
		}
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
