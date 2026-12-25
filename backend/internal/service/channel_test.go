package service

import (
	"context"
	"database/sql"
	"errors"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"github.com/novaworkbench/backend/internal/channel"
	"github.com/novaworkbench/backend/internal/db"
	"github.com/novaworkbench/backend/internal/llm"
	"github.com/novaworkbench/backend/internal/model"
	"github.com/novaworkbench/backend/internal/secret"
)

// fakeProvider is a scriptable channel.Provider: FetchMessages replays a
// fixed batch, SendMessage records what the pipeline posted back.
type fakeProvider struct {
	mu       sync.Mutex
	messages []channel.Message
	cursor   string
	sent     []string
	fetchErr error
	sendErr  error
}

func (f *fakeProvider) Kind() string { return "slack" }
func (f *fakeProvider) Verify(context.Context, channel.Config) (string, string, error) {
	return "U_BOT", "nova", nil
}
func (f *fakeProvider) ListChats(context.Context, channel.Config) ([]channel.Chat, error) {
	return []channel.Chat{{ID: "C1", Name: "研发群"}}, nil
}
func (f *fakeProvider) FetchMessages(_ context.Context, _ channel.Config, chatID, cursor string) (channel.FetchResult, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.fetchErr != nil {
		return channel.FetchResult{}, f.fetchErr
	}
	out := make([]channel.Message, len(f.messages))
	copy(out, f.messages)
	return channel.FetchResult{Messages: out, Cursor: f.cursor}, nil
}
func (f *fakeProvider) SendMessage(_ context.Context, _ channel.Config, chatID, threadID, text string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.sendErr != nil {
		return f.sendErr
	}
	f.sent = append(f.sent, text)
	return nil
}
func (f *fakeProvider) sentCount() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return len(f.sent)
}
func (f *fakeProvider) lastSent() string {
	f.mu.Lock()
	defer f.mu.Unlock()
	if len(f.sent) == 0 {
		return ""
	}
	return f.sent[len(f.sent)-1]
}

// stubAnalyzer returns a fixed triage (or an error) without touching an LLM.
type stubAnalyzer struct {
	tri model.ChannelTriage
	err error
}

func (s stubAnalyzer) ClassifyChannelMessage(model.ChannelTriageInput) (model.ChannelTriage, *llm.Usage, error) {
	if s.err != nil {
		return model.ChannelTriage{}, nil, s.err
	}
	return s.tri, nil, nil
}

// channelFixture wires a service against a throwaway DB with a fake provider.
type channelFixture struct {
	svc      *ChannelService
	db       *db.DB
	provider *fakeProvider
	binding  *model.IMBinding
	channel  *model.IMChannel
	project  string
	launches *[]string
}

func newChannelFixture(t *testing.T, analyzer ChannelAnalyzer) *channelFixture {
	t.Helper()
	t.Setenv("NOVA_SECRET_KEY_PATH", filepath.Join(t.TempDir(), "secret.key"))
	if err := secret.Init(); err != nil {
		t.Fatalf("secret init: %v", err)
	}
	d := newServiceTestDB(t)
	projectID := "proj_test"
	if _, err := d.Exec(`INSERT INTO projects (id, name, local_path) VALUES (?,?,?)`,
		projectID, "测试项目", t.TempDir()); err != nil {
		t.Fatalf("seed project: %v", err)
	}
	p := &fakeProvider{cursor: "200.000000"}
	svc := NewChannelService(d)
	svc.ProviderFor = func(string) (channel.Provider, error) { return p, nil }
	if analyzer != nil {
		svc.SetAnalyzer(analyzer)
	}
	launches := &[]string{}
	svc.SetLaunchFn(func(_ context.Context, reqID string, _ model.LaunchSpec) (string, string, string, string) {
		*launches = append(*launches, reqID)
		return "immediate", "", "", ""
	})

	ctx := context.Background()
	token := "xoxb-secret"
	ch, err := svc.CreateChannel(ctx, ChannelUpsertReq{
		Kind: model.ChannelKindSlack, Name: "Slack 研发", AuthValue: &token, Active: true,
	})
	if err != nil {
		t.Fatalf("create channel: %v", err)
	}
	b, err := svc.UpsertBinding(ctx, &model.IMBinding{
		ChannelID: ch.ID, ProjectID: projectID, ChatID: "C1", ChatName: "研发群",
		TriggerMode: model.ChannelTriggerMention, LaunchMode: model.LaunchModeCreateOnly,
		RequireConfirm: false, Active: true,
	})
	if err != nil {
		t.Fatalf("create binding: %v", err)
	}
	// Skip the "first activation starts from now" branch and the poll gate.
	if _, err := d.Exec(`UPDATE im_bindings SET cursor = '100.000000', last_run_at = NULL WHERE id = ?`, b.ID); err != nil {
		t.Fatalf("prime binding: %v", err)
	}
	b.Cursor = "100.000000"
	return &channelFixture{svc: svc, db: d, provider: p, binding: b, channel: ch, project: projectID, launches: launches}
}

func (f *channelFixture) rerun(t *testing.T) {
	t.Helper()
	if _, err := f.db.Exec(`UPDATE im_bindings SET last_run_at = NULL WHERE id = ?`, f.binding.ID); err != nil {
		t.Fatalf("reset poll gate: %v", err)
	}
	if err := f.svc.RunOne(context.Background(), f.binding.ID); err != nil {
		t.Fatalf("RunOne: %v", err)
	}
}

func (f *channelFixture) messages(t *testing.T, status string) []model.IMMessage {
	t.Helper()
	items, err := f.svc.ListMessages(context.Background(), f.channel.ID, status, 50)
	if err != nil {
		t.Fatalf("list messages: %v", err)
	}
	return items
}

func msg(id, thread, author, text string, mentions bool) channel.Message {
	return channel.Message{ID: id, ThreadID: thread, ChatID: "C1", AuthorID: author, Text: text, MentionsBot: mentions}
}

// The UNIQUE(channel_id, external_msg_id) constraint is the correctness gate:
// re-fetching the same window must not create a second row.
func TestChannelDedupIngest(t *testing.T) {
	f := newChannelFixture(t, stubAnalyzer{tri: model.ChannelTriage{Intent: model.ChannelIntentReply, Reply: "ok"}})
	f.provider.messages = []channel.Message{msg("101.1", "101.1", "U1", "hi", true)}

	f.rerun(t)
	f.rerun(t)

	if got := len(f.messages(t, "")); got != 1 {
		t.Fatalf("messages = %d, want 1 (dedup)", got)
	}
}

func TestChannelTriggerGateIgnoresPlainChatter(t *testing.T) {
	f := newChannelFixture(t, stubAnalyzer{tri: model.ChannelTriage{Intent: model.ChannelIntentTask, Title: "x"}})
	f.provider.messages = []channel.Message{msg("101.1", "101.1", "U1", "今天吃什么", false)}

	f.rerun(t)

	rows := f.messages(t, model.IMMessageIgnored)
	if len(rows) != 1 {
		t.Fatalf("ignored rows = %d, want 1", len(rows))
	}
	if f.provider.sentCount() != 0 {
		t.Fatal("an ignored message must not be replied to")
	}
}

func TestChannelAuthorAllowlist(t *testing.T) {
	f := newChannelFixture(t, stubAnalyzer{tri: model.ChannelTriage{Intent: model.ChannelIntentTask, Title: "x"}})
	f.binding.AllowedAuthors = "U_ALLOWED"
	if _, err := f.svc.UpsertBinding(context.Background(), f.binding); err != nil {
		t.Fatalf("update binding: %v", err)
	}
	f.provider.messages = []channel.Message{msg("101.1", "101.1", "U_OTHER", "<@U_BOT> 干活", true)}

	f.rerun(t)

	if len(f.messages(t, model.IMMessageIgnored)) != 1 {
		t.Fatal("author outside the allowlist must be ignored")
	}
}

// A mention + task intent with require_confirm parks the row; the follow-up
// "确认" in the same thread creates the requirement.
func TestChannelConfirmFlow(t *testing.T) {
	f := newChannelFixture(t, stubAnalyzer{tri: model.ChannelTriage{
		Intent: model.ChannelIntentTask, Title: "给登录页加忘记密码入口", Description: "## 功能要点\n- 入口",
	}})
	f.binding.RequireConfirm = true
	if _, err := f.svc.UpsertBinding(context.Background(), f.binding); err != nil {
		t.Fatalf("update binding: %v", err)
	}
	f.provider.messages = []channel.Message{msg("101.1", "101.1", "U1", "<@U_BOT> 给登录页加忘记密码入口", true)}
	f.rerun(t)

	rows := f.messages(t, model.IMMessageAwaitingConfirm)
	if len(rows) != 1 {
		t.Fatalf("awaiting rows = %d, want 1", len(rows))
	}
	if f.provider.sentCount() != 1 {
		t.Fatal("confirm prompt was not posted")
	}

	// The confirmation reply carries no @mention — it must still pass the gate
	// because the thread holds an awaiting_confirm row.
	f.svc.SetAnalyzer(stubAnalyzer{tri: model.ChannelTriage{Intent: model.ChannelIntentConfirm}})
	f.provider.messages = []channel.Message{msg("102.1", "101.1", "U1", "确认", false)}
	f.rerun(t)

	done := f.messages(t, model.IMMessageDone)
	var withReq int
	for _, m := range done {
		if m.RequirementID != "" {
			withReq++
			var title, platform string
			if err := f.db.QueryRow(`SELECT title, source_platform FROM requirements WHERE id = ?`, m.RequirementID).Scan(&title, &platform); err != nil {
				t.Fatalf("load requirement: %v", err)
			}
			if title != "给登录页加忘记密码入口" || platform != "slack" {
				t.Fatalf("requirement = (%q, %q)", title, platform)
			}
		}
	}
	if withReq == 0 {
		t.Fatal("confirmation did not create a requirement")
	}
}

func TestChannelCancelFlow(t *testing.T) {
	f := newChannelFixture(t, stubAnalyzer{tri: model.ChannelTriage{Intent: model.ChannelIntentTask, Title: "x"}})
	f.binding.RequireConfirm = true
	if _, err := f.svc.UpsertBinding(context.Background(), f.binding); err != nil {
		t.Fatalf("update binding: %v", err)
	}
	f.provider.messages = []channel.Message{msg("101.1", "101.1", "U1", "<@U_BOT> 干活", true)}
	f.rerun(t)

	f.svc.SetAnalyzer(stubAnalyzer{tri: model.ChannelTriage{Intent: model.ChannelIntentCancel}})
	f.provider.messages = []channel.Message{msg("102.1", "101.1", "U1", "取消", false)}
	f.rerun(t)

	if len(f.messages(t, model.IMMessageCancelled)) != 1 {
		t.Fatal("awaiting row was not cancelled")
	}
	var reqs int
	if err := f.db.QueryRow(`SELECT COUNT(*) FROM requirements`).Scan(&reqs); err != nil {
		t.Fatalf("count: %v", err)
	}
	if reqs != 0 {
		t.Fatalf("cancel must not create a requirement (got %d)", reqs)
	}
}

// A full concurrency slot parks the row as queued instead of dispatching.
func TestChannelConcurrencyCapQueues(t *testing.T) {
	f := newChannelFixture(t, stubAnalyzer{tri: model.ChannelTriage{Intent: model.ChannelIntentTask, Title: "x"}})
	f.binding.MaxConcurrentLaunches = 1
	if _, err := f.svc.UpsertBinding(context.Background(), f.binding); err != nil {
		t.Fatalf("update binding: %v", err)
	}
	// Seed one in-flight requirement attributed to this binding.
	reqID := "req_inflight"
	if _, err := f.db.Exec(`INSERT INTO requirements (id, project_id, title, status) VALUES (?,?,?,'developing')`,
		reqID, f.project, "在跑的需求"); err != nil {
		t.Fatalf("seed requirement: %v", err)
	}
	if _, err := f.db.Exec(
		`INSERT INTO im_messages (id, binding_id, channel_id, external_msg_id, thread_id, msg_text, status, requirement_id, created_at, updated_at)
		 VALUES ('imm_seed', ?, ?, 'seed', 'seed', '', 'done', ?, ?, ?)`,
		f.binding.ID, f.channel.ID, reqID, time.Now(), time.Now()); err != nil {
		t.Fatalf("seed message: %v", err)
	}

	f.provider.messages = []channel.Message{msg("101.1", "101.1", "U1", "<@U_BOT> 再来一个", true)}
	f.rerun(t)

	if len(f.messages(t, model.IMMessageQueued)) != 1 {
		t.Fatal("row was not queued")
	}
	if len(*f.launches) != 0 {
		t.Fatal("queued row must not dispatch")
	}
}

// A handling failure retries with backoff and gives up after the cap.
func TestChannelFailureBackoffAndCap(t *testing.T) {
	f := newChannelFixture(t, stubAnalyzer{tri: model.ChannelTriage{Intent: model.ChannelIntentTask, Title: "x"}})
	f.binding.RequireConfirm = true
	if _, err := f.svc.UpsertBinding(context.Background(), f.binding); err != nil {
		t.Fatalf("update binding: %v", err)
	}
	f.provider.sendErr = errors.New("post failed")
	f.provider.messages = []channel.Message{msg("101.1", "101.1", "U1", "<@U_BOT> 干活", true)}

	f.rerun(t)

	var status string
	var attempts int
	var next sql.NullTime
	if err := f.db.QueryRow(`SELECT status, attempts, next_attempt_at FROM im_messages LIMIT 1`).
		Scan(&status, &attempts, &next); err != nil {
		t.Fatalf("read row: %v", err)
	}
	if status != model.IMMessagePending || attempts != 1 || !next.Valid {
		t.Fatalf("first failure should retry: status=%s attempts=%d next=%v", status, attempts, next)
	}

	// Simulate the retries having been exhausted.
	if _, err := f.db.Exec(`UPDATE im_messages SET attempts = 4, next_attempt_at = NULL WHERE binding_id = ?`, f.binding.ID); err != nil {
		t.Fatalf("prime attempts: %v", err)
	}
	f.rerun(t)
	if err := f.db.QueryRow(`SELECT status, attempts FROM im_messages LIMIT 1`).Scan(&status, &attempts); err != nil {
		t.Fatalf("read row: %v", err)
	}
	if status != model.IMMessageFailed || attempts != maxMessageAttempts {
		t.Fatalf("exhausted retries should fail: status=%s attempts=%d", status, attempts)
	}
}

// A completion notice is posted exactly once.
func TestChannelNotifyOnce(t *testing.T) {
	f := newChannelFixture(t, stubAnalyzer{tri: model.ChannelTriage{Intent: model.ChannelIntentTask, Title: "x"}})
	f.provider.messages = []channel.Message{msg("101.1", "101.1", "U1", "<@U_BOT> 干活", true)}
	f.rerun(t)

	rows := f.messages(t, model.IMMessageDone)
	if len(rows) != 1 || rows[0].RequirementID == "" {
		t.Fatalf("expected one done row with a requirement, got %+v", rows)
	}
	if _, err := f.db.Exec(`UPDATE requirements SET status = 'done' WHERE id = ?`, rows[0].RequirementID); err != nil {
		t.Fatalf("complete requirement: %v", err)
	}
	before := f.provider.sentCount()
	f.provider.messages = nil
	f.rerun(t)
	f.rerun(t)

	if got := f.provider.sentCount() - before; got != 1 {
		t.Fatalf("completion notices = %d, want exactly 1", got)
	}
	if f.provider.lastSent() == "" {
		t.Fatal("no completion reply recorded")
	}
}

// The credential is sealed at rest and never serialized; only auth_value_set
// is exposed.
func TestChannelCredentialSealed(t *testing.T) {
	f := newChannelFixture(t, nil)
	ctx := context.Background()

	ch, err := f.svc.GetChannel(ctx, f.channel.ID)
	if err != nil {
		t.Fatalf("get: %v", err)
	}
	if !ch.AuthValueSet || ch.AuthValue != "" {
		t.Fatalf("auth value handling wrong: set=%v value=%q", ch.AuthValueSet, ch.AuthValue)
	}
	var stored string
	if err := f.db.QueryRow(`SELECT auth_value FROM im_channels WHERE id = ?`, f.channel.ID).Scan(&stored); err != nil {
		t.Fatalf("read stored: %v", err)
	}
	if stored == "xoxb-secret" || stored == "" {
		t.Fatalf("credential not sealed at rest: %q", stored)
	}
	_, plain, err := f.svc.GetChannelWithCredential(ctx, f.channel.ID)
	if err != nil || plain != "xoxb-secret" {
		t.Fatalf("decrypt round trip failed: %q %v", plain, err)
	}

	// A nil AuthValue on update must preserve the stored credential.
	updated, err := f.svc.UpdateChannel(ctx, f.channel.ID, ChannelUpsertReq{Name: "改名了", Active: true})
	if err != nil {
		t.Fatalf("update: %v", err)
	}
	if !updated.AuthValueSet || updated.Name != "改名了" {
		t.Fatalf("update lost the credential: %+v", updated)
	}
}

// The rule fallback classifies a gated message as a task when the LLM channel
// is unavailable.
func TestChannelRuleFallback(t *testing.T) {
	f := newChannelFixture(t, stubAnalyzer{err: errors.New("llm not configured")})
	f.provider.messages = []channel.Message{msg("101.1", "101.1", "U1", "修一下登录页\n第二行", true)}

	f.rerun(t)

	rows := f.messages(t, model.IMMessageDone)
	if len(rows) != 1 || rows[0].RequirementID == "" {
		t.Fatalf("rule fallback did not create a requirement: %+v", rows)
	}
	var title string
	if err := f.db.QueryRow(`SELECT title FROM requirements WHERE id = ?`, rows[0].RequirementID).Scan(&title); err != nil {
		t.Fatalf("load: %v", err)
	}
	if title != "修一下登录页" {
		t.Fatalf("title = %q", title)
	}
}

func TestNormalizeBindingRejectsScheduled(t *testing.T) {
	b := &model.IMBinding{TriggerMode: model.ChannelTriggerAll, LaunchMode: model.LaunchModeScheduled}
	if err := normalizeBinding(b); err == nil {
		t.Fatal("scheduled launch mode must be rejected in P0")
	}
}

func TestPassesTrigger(t *testing.T) {
	mention := &model.IMBinding{TriggerMode: model.ChannelTriggerMention}
	if passesTrigger(mention, "hi", false) {
		t.Fatal("mention mode must reject a plain message")
	}
	if !passesTrigger(mention, "hi", true) {
		t.Fatal("mention mode must accept a mention")
	}
	kw := &model.IMBinding{TriggerMode: model.ChannelTriggerKeyword, Keywords: "nova, 需求"}
	if !passesTrigger(kw, "NOVA 帮个忙", false) || !passesTrigger(kw, "提个需求", false) {
		t.Fatal("keyword mode must match case-insensitively")
	}
	if passesTrigger(kw, "闲聊", false) {
		t.Fatal("keyword mode must reject unrelated text")
	}
	all := &model.IMBinding{TriggerMode: model.ChannelTriggerAll}
	if !passesTrigger(all, "", false) {
		t.Fatal("all mode must accept everything")
	}
}

func TestInitialCursor(t *testing.T) {
	now := time.Unix(1700000000, 0)
	if got := initialCursor(model.ChannelKindSlack, now); got != "1700000000.000000" {
		t.Fatalf("slack cursor = %q", got)
	}
	if got := initialCursor(model.ChannelKindFeishu, now); got != "1700000000" {
		t.Fatalf("feishu cursor = %q", got)
	}
}
