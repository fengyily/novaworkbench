package store

import "sync"

// JobEventHub is a process-local pub/sub that broadcasts exactly one kind of
// signal: "a new job just entered the JobStore".
//
// It exists for the Jobs board, which multiplexes N job logs into a single
// SSE connection. The board learns about jobs that start AFTER it connected
// through this hub; the per-line traffic still goes through Job.Subscribe()
// (the long-standing "replay history, then push live" contract every other
// handler depends on).
//
// Shaped after service.SubTaskEventHub: each subscriber gets a small buffer
// and the producer DROPS on a full channel rather than blocking. A job id is
// only a hint — the board re-reads JobStore.Summaries() when it wakes up, so
// losing a notification costs a late tile, never a stuck claude process.
type JobEventHub struct {
	mu   sync.RWMutex
	subs map[chan string]struct{}
}

// NewJobEventHub returns an empty hub.
func NewJobEventHub() *JobEventHub {
	return &JobEventHub{subs: map[chan string]struct{}{}}
}

// Subscribe registers a buffered channel and returns it together with a
// cancel func that unregisters it. cancel is idempotent.
func (h *JobEventHub) Subscribe() (<-chan string, func()) {
	ch := make(chan string, 4)
	h.mu.Lock()
	if h.subs == nil {
		h.subs = map[chan string]struct{}{}
	}
	h.subs[ch] = struct{}{}
	h.mu.Unlock()

	var once sync.Once
	cancel := func() {
		once.Do(func() {
			h.mu.Lock()
			delete(h.subs, ch)
			h.mu.Unlock()
		})
	}
	return ch, cancel
}

// Notify fans a job id out to every subscriber. Never blocks: a subscriber
// that is behind loses the notification.
func (h *JobEventHub) Notify(jobID string) {
	h.mu.RLock()
	defer h.mu.RUnlock()
	for ch := range h.subs {
		select {
		case ch <- jobID:
		default:
		}
	}
}

// SubscriberCount reports how many live subscribers exist (diagnostics).
func (h *JobEventHub) SubscriberCount() int {
	h.mu.RLock()
	defer h.mu.RUnlock()
	return len(h.subs)
}
