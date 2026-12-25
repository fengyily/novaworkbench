package scheduler

import (
	"context"
	"log"
	"os"
	"strconv"
	"sync"
	"time"

	"github.com/novaworkbench/backend/internal/db"
	"github.com/novaworkbench/backend/internal/service"
)

// ChannelQueue drives the IM channel polling. It is a sibling of
// IssueMonitorQueue: an independent tick loop that walks active im_bindings
// and dispatches service.ChannelService.RunOne for each under a global
// semaphore. The service additionally holds a per-binding TryLock, so a
// concurrent Kick + tick can never run the same binding twice.
//
// Environment knobs:
//
//	NOVA_CHANNEL_TICK         default "30s"  tick frequency
//	NOVA_CHANNEL_CONCURRENCY  default 2      in-flight RunOne goroutines
type ChannelQueue struct {
	db           *db.DB
	svc          *service.ChannelService
	runningSem   chan struct{}
	tickInterval time.Duration

	kickCh   chan struct{}
	stopCh   chan struct{}
	stopOnce sync.Once
	wg       sync.WaitGroup
	started  bool
	startMu  sync.Mutex
}

// NewChannelQueue wires the deps. runSem caps concurrent RunOne calls;
// tickInterval comes from NOVA_CHANNEL_TICK (30s default, 1s floor).
func NewChannelQueue(database *db.DB, svc *service.ChannelService, runSem chan struct{}) *ChannelQueue {
	if runSem == nil {
		runSem = make(chan struct{}, 2)
	}
	tickInterval, err := time.ParseDuration(strOr("NOVA_CHANNEL_TICK", "30s"))
	if err != nil || tickInterval < time.Second {
		tickInterval = 30 * time.Second
	}
	return &ChannelQueue{
		db:           database,
		svc:          svc,
		runningSem:   runSem,
		tickInterval: tickInterval,
		kickCh:       make(chan struct{}, 1),
		stopCh:       make(chan struct{}),
	}
}

// Recover is a no-op: im_messages is its own queue and every row is either
// terminal or retried by the next tick.
func (q *ChannelQueue) Recover() error { return nil }

// Start launches the tick goroutine. Idempotent.
func (q *ChannelQueue) Start() {
	q.startMu.Lock()
	if q.started {
		q.startMu.Unlock()
		return
	}
	q.started = true
	q.startMu.Unlock()
	q.wg.Add(1)
	go q.loop()
}

// Stop closes stopCh and waits up to 2s for in-flight runs.
func (q *ChannelQueue) Stop() {
	q.stopOnce.Do(func() { close(q.stopCh) })
	done := make(chan struct{})
	go func() { q.wg.Wait(); close(done) }()
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		log.Printf("[im-channel] stop timed out waiting for in-flight RunOne")
	}
}

// Kick asks for an immediate tick — used right after a binding is saved so
// the operator does not wait a full tick interval. Non-blocking.
func (q *ChannelQueue) Kick() {
	select {
	case q.kickCh <- struct{}{}:
	default:
	}
}

func (q *ChannelQueue) loop() {
	defer q.wg.Done()
	t := time.NewTicker(q.tickInterval)
	defer t.Stop()
	for {
		select {
		case <-q.stopCh:
			return
		case <-q.kickCh:
			q.tick(context.Background())
		case <-t.C:
			q.tick(context.Background())
		}
	}
}

// tick walks active bindings and spawns RunOne under the global semaphore.
// Returns immediately on stop / context cancel — never blocks.
func (q *ChannelQueue) tick(ctx context.Context) {
	bindings, err := q.svc.ListActiveBindings(ctx)
	if err != nil {
		log.Printf("[im-channel] tick list failed: %v", err)
		return
	}
	for i := range bindings {
		b := bindings[i]
		select {
		case <-q.stopCh:
			return
		case <-ctx.Done():
			return
		case q.runningSem <- struct{}{}:
		}
		// Early-out for bindings that are not due yet (the service re-checks
		// inside its lock).
		if b.LastRunAt != nil {
			next := b.LastRunAt.Add(time.Duration(b.PollSeconds) * time.Second)
			if time.Now().Before(next) {
				<-q.runningSem
				continue
			}
		}
		q.wg.Add(1)
		go func(bindingID string) {
			defer q.wg.Done()
			defer func() { <-q.runningSem }()
			defer func() {
				if r := recover(); r != nil {
					log.Printf("[im-channel] panic in RunOne binding=%s: %v", bindingID, r)
				}
			}()
			if err := q.svc.RunOne(ctx, bindingID); err != nil {
				log.Printf("[im-channel] RunOne binding=%s failed: %v", bindingID, err)
			}
		}(b.ID)
	}
}

// ChannelConcurrency resolves NOVA_CHANNEL_CONCURRENCY (default 2).
func ChannelConcurrency() int {
	if raw := os.Getenv("NOVA_CHANNEL_CONCURRENCY"); raw != "" {
		if n, err := strconv.Atoi(raw); err == nil && n > 0 {
			return n
		}
	}
	return 2
}
