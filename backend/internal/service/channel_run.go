package service

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strings"
	"sync"
	"time"

	"github.com/novaworkbench/backend/internal/channel"
	"github.com/novaworkbench/backend/internal/model"
	"github.com/novaworkbench/backend/internal/util"
)

// maxMessageAttempts caps retries before a message is marked failed and the
// error is posted back into the thread.
const maxMessageAttempts = 5

// RunOne is the per-binding poll body: fetch → dedup-ingest → process the
// pending rows → notify status changes. A per-binding TryLock guarantees the
// scheduler can never run the same binding twice concurrently.
func (s *ChannelService) RunOne(ctx context.Context, bindingID string) error {
	if bindingID == "" {
		return errors.New("binding_id required")
	}
	muAny, _ := s.runMu.LoadOrStore(bindingID, &sync.Mutex{})
	mu := muAny.(*sync.Mutex)
	if !mu.TryLock() {
		channelLogf("binding=%s already running, skipping this tick", bindingID)
		return nil
	}
	defer mu.Unlock()

	b, err := s.GetBinding(ctx, bindingID)
	if err != nil {
		return err
	}
	if b == nil {
		return fmt.Errorf("binding %s not found", bindingID)
	}
	if !b.Active {
		return nil
	}
	if err := normalizeBinding(b); err != nil {
		return s.recordBindingOutcome(ctx, b, "failed", err.Error())
	}
	if b.LastRunAt != nil {
		next := b.LastRunAt.Add(time.Duration(b.PollSeconds) * time.Second)
		if time.Now().Before(next) {
			return nil
		}
	}

	ch, cfg, err := s.channelConfig(ctx, b.ChannelID)
	if err != nil {
		return s.recordBindingOutcome(ctx, b, "failed", err.Error())
	}
	if !ch.Active {
		return s.recordBindingOutcome(ctx, b, "failed", "channel is disabled")
	}
	p, err := s.provider(ch.Kind)
	if err != nil {
		return s.recordBindingOutcome(ctx, b, "failed", err.Error())
	}

	// First activation: start from NOW. Importing a channel's history would
	// feed months of untrusted chatter into the pipeline.
	if b.Cursor == "" {
		b.Cursor = initialCursor(ch.Kind, time.Now())
		if _, err := s.db.Exec(`UPDATE im_bindings SET cursor = ?, updated_at = ? WHERE id = ?`,
			b.Cursor, time.Now(), b.ID); err != nil {
			return err
		}
		return s.recordBindingOutcome(ctx, b, "ok", "")
	}

	res, err := p.FetchMessages(ctx, cfg, b.ChatID, b.Cursor)
	if err != nil {
		if rl, ok := channel.AsRateLimit(err); ok {
			// Defer the whole binding instead of burning attempts: shift
			// last_run_at forward so the poll gate honours Retry-After.
			defer1 := time.Now().Add(rl.RetryAfter - time.Duration(b.PollSeconds)*time.Second)
			if _, uerr := s.db.Exec(`UPDATE im_bindings SET last_run_at = ?, last_status = ?, last_error = ?, updated_at = ? WHERE id = ?`,
				defer1, "failed", err.Error(), time.Now(), b.ID); uerr != nil {
				return uerr
			}
			return nil
		}
		return s.recordBindingOutcome(ctx, b, "failed", err.Error())
	}

	ingested, err := s.ingest(ctx, b, res.Messages)
	if err != nil {
		return s.recordBindingOutcome(ctx, b, "failed", err.Error())
	}
	if res.Cursor != "" && res.Cursor != b.Cursor {
		if _, err := s.db.Exec(`UPDATE im_bindings SET cursor = ?, updated_at = ? WHERE id = ?`,
			res.Cursor, time.Now(), b.ID); err != nil {
			return err
		}
		b.Cursor = res.Cursor
	}

	status := "ok"
	errMsg := ""
	if err := s.processPending(ctx, b, ch, cfg, p); err != nil {
		status = "partial"
		errMsg = err.Error()
	}
	if err := s.notifyPass(ctx, b, ch, cfg, p); err != nil {
		status = "partial"
		errMsg = err.Error()
	}
	channelLogf("binding=%s ingested=%d status=%s", b.ID, ingested, status)
	return s.recordBindingOutcome(ctx, b, status, errMsg)
}

// recordBindingOutcome stamps last_run_at / last_status / last_error.
func (s *ChannelService) recordBindingOutcome(ctx context.Context, b *model.IMBinding, status, errMsg string) error {
	now := time.Now()
	_, err := s.db.Exec(
		`UPDATE im_bindings SET last_run_at = ?, last_status = ?, last_error = ?, updated_at = ? WHERE id = ?`,
		now, status, errMsg, now, b.ID)
	return err
}

// ingest writes the fetched messages as pending rows. The UNIQUE(channel_id,
// external_msg_id) constraint is the correctness gate; the cursor only narrows
// the window, so a lost or imprecise cursor can never duplicate a requirement.
func (s *ChannelService) ingest(ctx context.Context, b *model.IMBinding, msgs []channel.Message) (int, error) {
	now := time.Now()
	inserted := 0
	for _, m := range msgs {
		if m.ID == "" || m.IsBot {
			continue
		}
		var existing string
		err := s.db.QueryRow(
			`SELECT id FROM im_messages WHERE channel_id = ? AND external_msg_id = ? LIMIT 1`,
			b.ChannelID, m.ID).Scan(&existing)
		if err == nil {
			continue // already ingested
		}
		if !errors.Is(err, sql.ErrNoRows) {
			return inserted, err
		}
		_, err = s.db.Exec(
			`INSERT INTO im_messages (`+messageColumns+`)
			 VALUES (?,?,?,?,?,?,?,?,?,'pending','','','',0,NULL,'',?,?)`,
			util.NewID("imm"), b.ID, b.ChannelID, m.ID, m.ThreadID, m.AuthorID, m.AuthorName,
			channel.TruncateText(m.Text, channel.MaxTextBytes), boolInt(m.MentionsBot), now, now)
		if err != nil {
			if isUniqueViolation(err) {
				continue // raced with another instance — the dedup did its job
			}
			return inserted, err
		}
		inserted++
	}
	return inserted, nil
}

func isUniqueViolation(err error) bool {
	msg := strings.ToLower(err.Error())
	return strings.Contains(msg, "unique constraint") ||
		strings.Contains(msg, "duplicate entry") ||
		strings.Contains(msg, "duplicate key")
}

// processPending claims due rows with a compare-and-set and handles each one.
// Only one instance can win the pending → processing transition, so a
// multi-instance deployment never double-creates a requirement.
func (s *ChannelService) processPending(ctx context.Context, b *model.IMBinding, ch model.IMChannel, cfg channel.Config, p channel.Provider) error {
	rows, err := s.db.Query(
		`SELECT `+messageColumns+` FROM im_messages
		 WHERE binding_id = ? AND status IN ('pending','queued')
		   AND (next_attempt_at IS NULL OR next_attempt_at <= ?)
		 ORDER BY created_at LIMIT 20`, b.ID, time.Now())
	if err != nil {
		return err
	}
	var due []model.IMMessage
	for rows.Next() {
		m, err := scanMessage(rows)
		if err != nil {
			rows.Close()
			return err
		}
		due = append(due, *m)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return err
	}

	var firstErr error
	for i := range due {
		m := due[i]
		claimed, err := s.claim(m.ID)
		if err != nil {
			firstErr = err
			continue
		}
		if !claimed {
			continue
		}
		if err := s.handleMessage(ctx, b, ch, cfg, p, &m, m.Status); err != nil {
			channelLogf("binding=%s msg=%s handle failed: %v", b.ID, m.ID, err)
			if ferr := s.failMessage(ctx, b, ch, cfg, p, &m, err); ferr != nil && firstErr == nil {
				firstErr = ferr
			}
		}
	}
	return firstErr
}

// claim flips a due row to processing. Returns false when another instance
// got there first (or the row was stopped meanwhile).
func (s *ChannelService) claim(id string) (bool, error) {
	res, err := s.db.Exec(
		`UPDATE im_messages SET status = 'processing', updated_at = ?
		 WHERE id = ? AND status IN ('pending','queued')`, time.Now(), id)
	if err != nil {
		return false, err
	}
	n, err := res.RowsAffected()
	if err != nil {
		return false, err
	}
	return n > 0, nil
}

// failMessage applies the retry policy: attempts+1 with an exponential delay
// (capped at 30 minutes); after maxMessageAttempts the row is failed and the
// error is posted back into the thread.
func (s *ChannelService) failMessage(ctx context.Context, b *model.IMBinding, ch model.IMChannel, cfg channel.Config, p channel.Provider, m *model.IMMessage, cause error) error {
	attempts := m.Attempts + 1
	now := time.Now()
	if attempts >= maxMessageAttempts {
		reply := "处理这条消息时出错：" + cause.Error()
		_ = s.reply(ctx, cfg, p, b.ChatID, m.ThreadID, reply)
		_, err := s.db.Exec(
			`UPDATE im_messages SET status = 'failed', attempts = ?, reply_text = ?, updated_at = ? WHERE id = ?`,
			attempts, truncateForChannelReply(reply), now, m.ID)
		return err
	}
	delay := time.Duration(1<<uint(attempts-1)) * time.Minute
	if delay > 30*time.Minute {
		delay = 30 * time.Minute
	}
	_, err := s.db.Exec(
		`UPDATE im_messages SET status = 'pending', attempts = ?, next_attempt_at = ?, updated_at = ? WHERE id = ?`,
		attempts, now.Add(delay), now, m.ID)
	return err
}

// notifyPass posts a one-shot completion notice for requirements that reached
// status 'done'. notified_status is the guard, so repeated ticks never
// re-notify the same transition.
func (s *ChannelService) notifyPass(ctx context.Context, b *model.IMBinding, ch model.IMChannel, cfg channel.Config, p channel.Provider) error {
	rows, err := s.db.Query(
		`SELECT m.id, m.thread_id, m.requirement_id
		 FROM im_messages m JOIN requirements r ON r.id = m.requirement_id
		 WHERE m.binding_id = ? AND m.status = 'done' AND m.requirement_id <> ''
		   AND m.notified_status <> r.status AND r.status = 'done'`, b.ID)
	if err != nil {
		return err
	}
	type pending struct{ id, threadID, reqID string }
	var todo []pending
	for rows.Next() {
		var it pending
		if err := rows.Scan(&it.id, &it.threadID, &it.reqID); err != nil {
			rows.Close()
			return err
		}
		todo = append(todo, it)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return err
	}
	for _, it := range todo {
		reply := "需求已完成：" + requirementLink(it.reqID)
		if err := s.reply(ctx, cfg, p, b.ChatID, it.threadID, reply); err != nil {
			return err
		}
		if _, err := s.db.Exec(`UPDATE im_messages SET notified_status = 'done', updated_at = ? WHERE id = ?`,
			time.Now(), it.id); err != nil {
			return err
		}
	}
	return nil
}

// reply posts text into the message's thread, capped so an oversized body
// cannot make the IM reject the post.
func (s *ChannelService) reply(ctx context.Context, cfg channel.Config, p channel.Provider, chatID, threadID, text string) error {
	if strings.TrimSpace(text) == "" {
		return nil
	}
	return p.SendMessage(ctx, cfg, chatID, threadID, truncateForChannelReply(text))
}

// BindingTestItem is one row of the "测试绑定" preview: what the pipeline WOULD
// do with a recent message. Nothing is ingested and no requirement is created.
type BindingTestItem struct {
	ExternalMsgID  string    `json:"external_msg_id"`
	AuthorID       string    `json:"author_id"`
	AuthorName     string    `json:"author_name"`
	Text           string    `json:"text"`
	PassedGate     bool      `json:"passed_gate"`
	Intent         string    `json:"intent"`
	SuggestedTitle string    `json:"suggested_title"`
	Timestamp      time.Time `json:"timestamp"`
}

// TestBinding fetches the most recent messages of the bound chat and reports
// the gate / intent / suggested title for each — without side effects.
func (s *ChannelService) TestBinding(ctx context.Context, bindingID string) ([]BindingTestItem, error) {
	b, err := s.GetBinding(ctx, bindingID)
	if err != nil {
		return nil, err
	}
	if b == nil {
		return nil, fmt.Errorf("binding %s not found", bindingID)
	}
	if err := normalizeBinding(b); err != nil {
		return nil, err
	}
	ch, cfg, err := s.channelConfig(ctx, b.ChannelID)
	if err != nil {
		return nil, err
	}
	p, err := s.provider(ch.Kind)
	if err != nil {
		return nil, err
	}
	res, err := p.FetchMessages(ctx, cfg, b.ChatID, "")
	if err != nil {
		return nil, err
	}
	msgs := res.Messages
	if len(msgs) > 5 {
		msgs = msgs[len(msgs)-5:]
	}
	out := make([]BindingTestItem, 0, len(msgs))
	for _, m := range msgs {
		gate := authorAllowed(b, m.AuthorID) && passesTrigger(b, m.Text, m.MentionsBot)
		item := BindingTestItem{
			ExternalMsgID: m.ID,
			AuthorID:      m.AuthorID,
			AuthorName:    m.AuthorName,
			Text:          m.Text,
			PassedGate:    gate,
			Intent:        model.ChannelIntentIgnore,
			Timestamp:     m.Timestamp,
		}
		if gate {
			tri, note := s.classify(ctx, b, m.Text)
			item.Intent = tri.Intent
			item.SuggestedTitle = tri.Title
			if note != "" {
				item.Intent = tri.Intent + " (规则降级)"
			}
		}
		out = append(out, item)
	}
	return out, nil
}
