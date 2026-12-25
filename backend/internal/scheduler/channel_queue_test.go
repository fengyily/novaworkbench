package scheduler

import (
	"context"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"github.com/novaworkbench/backend/internal/channel"
	"github.com/novaworkbench/backend/internal/db"
	"github.com/novaworkbench/backend/internal/model"
	"github.com/novaworkbench/backend/internal/secret"
	"github.com/novaworkbench/backend/internal/service"
)

// countingProvider records how often the queue actually polled a binding.
type countingProvider struct {
	mu    sync.Mutex
	calls int
}

func (p *countingProvider) Kind() string { return "slack" }
func (p *countingProvider) Verify(context.Context, channel.Config) (string, string, error) {
	return "U_BOT", "nova", nil
}
func (p *countingProvider) ListChats(context.Context, channel.Config) ([]channel.Chat, error) {
	return nil, nil
}
func (p *countingProvider) FetchMessages(context.Context, channel.Config, string, string) (channel.FetchResult, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.calls++
	return channel.FetchResult{Cursor: "200.000000"}, nil
}
func (p *countingProvider) SendMessage(context.Context, channel.Config, string, string, string) error {
	return nil
}
func (p *countingProvider) count() int {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.calls
}

func newQueueFixture(t *testing.T) (*ChannelQueue, *countingProvider, string, string) {
	t.Helper()
	t.Setenv("NOVA_SECRET_KEY_PATH", filepath.Join(t.TempDir(), "secret.key"))
	if err := secret.Init(); err != nil {
		t.Fatalf("secret init: %v", err)
	}
	d, err := db.Init(db.Config{Driver: string(db.SQLite), SQLitePath: filepath.Join(t.TempDir(), "q.db")})
	if err != nil {
		t.Skipf("db init: %v", err)
	}
	t.Cleanup(func() { _ = d.Close() })

	projectID := "proj_q"
	if _, err := d.Exec(`INSERT INTO projects (id, name, local_path) VALUES (?,?,?)`, projectID, "p", t.TempDir()); err != nil {
		t.Fatalf("seed project: %v", err)
	}
	p := &countingProvider{}
	svc := service.NewChannelService(d)
	svc.ProviderFor = func(string) (channel.Provider, error) { return p, nil }

	ctx := context.Background()
	token := "xoxb"
	ch, err := svc.CreateChannel(ctx, service.ChannelUpsertReq{Kind: model.ChannelKindSlack, Name: "c", AuthValue: &token, Active: true})
	if err != nil {
		t.Fatalf("create channel: %v", err)
	}
	active, err := svc.UpsertBinding(ctx, &model.IMBinding{
		ChannelID: ch.ID, ProjectID: projectID, ChatID: "C_ACTIVE", TriggerMode: model.ChannelTriggerAll, Active: true,
	})
	if err != nil {
		t.Fatalf("create binding: %v", err)
	}
	inactive, err := svc.UpsertBinding(ctx, &model.IMBinding{
		ChannelID: ch.ID, ProjectID: projectID, ChatID: "C_OFF", TriggerMode: model.ChannelTriggerAll, Active: false,
	})
	if err != nil {
		t.Fatalf("create inactive binding: %v", err)
	}
	// Skip the first-activation branch so a tick really polls.
	if _, err := d.Exec(`UPDATE im_bindings SET cursor = '100.000000'`); err != nil {
		t.Fatalf("prime cursor: %v", err)
	}
	q := NewChannelQueue(d, svc, make(chan struct{}, 2))
	return q, p, active.ID, inactive.ID
}

// A tick must only poll active bindings.
func TestChannelQueueTickOnlyActive(t *testing.T) {
	q, p, activeID, inactiveID := newQueueFixture(t)
	q.tick(context.Background())
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) && p.count() == 0 {
		time.Sleep(10 * time.Millisecond)
	}
	if p.count() != 1 {
		t.Fatalf("fetch calls = %d, want 1 (only the active binding)", p.count())
	}
	if err := q.svc.RunOne(context.Background(), inactiveID); err != nil {
		t.Fatalf("inactive RunOne: %v", err)
	}
	if p.count() != 1 {
		t.Fatal("an inactive binding must not be polled")
	}
	_ = activeID
}

// Kick fires a tick immediately instead of waiting a full interval.
func TestChannelQueueKick(t *testing.T) {
	q, p, _, _ := newQueueFixture(t)
	q.Start()
	defer q.Stop()
	q.Kick()
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) && p.count() == 0 {
		time.Sleep(10 * time.Millisecond)
	}
	if p.count() == 0 {
		t.Fatal("Kick did not trigger a tick")
	}
}

// Stop must return promptly even with a tick in flight.
func TestChannelQueueStop(t *testing.T) {
	q, _, _, _ := newQueueFixture(t)
	q.Start()
	q.Kick()
	done := make(chan struct{})
	go func() { q.Stop(); close(done) }()
	select {
	case <-done:
	case <-time.After(3 * time.Second):
		t.Fatal("Stop did not return")
	}
}

func TestChannelConcurrencyDefault(t *testing.T) {
	t.Setenv("NOVA_CHANNEL_CONCURRENCY", "")
	if got := ChannelConcurrency(); got != 2 {
		t.Fatalf("default concurrency = %d, want 2", got)
	}
	t.Setenv("NOVA_CHANNEL_CONCURRENCY", "5")
	if got := ChannelConcurrency(); got != 5 {
		t.Fatalf("env concurrency = %d, want 5", got)
	}
}
