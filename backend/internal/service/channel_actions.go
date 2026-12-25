package service

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/novaworkbench/backend/internal/channel"
	"github.com/novaworkbench/backend/internal/model"
)

// pendingTask is the triage payload parked on an awaiting_confirm row. It
// lives in im_messages.reply_text as JSON while the row waits, so a "确认"
// reply reuses the ORIGINAL classification instead of re-running the LLM
// (which could classify differently and lose the title the user saw).
type pendingTask struct {
	Title       string `json:"title"`
	Description string `json:"description"`
}

// classify runs the triage LLM, falling back to the rule-based path when the
// analyzer is missing or fails. The second return value is a non-empty note
// when the fallback was used (surfaced in the binding test preview).
func (s *ChannelService) classify(ctx context.Context, b *model.IMBinding, text string) (model.ChannelTriage, string) {
	if s.Analyzer == nil {
		return ruleTriage(text), "analyzer not configured"
	}
	in := model.ChannelTriageInput{Text: text}
	var projName, projDesc string
	if err := s.db.QueryRow(`SELECT name, description FROM projects WHERE id = ?`, b.ProjectID).Scan(&projName, &projDesc); err == nil {
		in.ProjectName = projName
		in.ProjectDescription = projDesc
	}
	if rows, err := s.db.Query(`SELECT title FROM requirements WHERE project_id = ? ORDER BY created_at DESC LIMIT 5`, b.ProjectID); err == nil {
		var titles []string
		for rows.Next() {
			var t string
			if err := rows.Scan(&t); err == nil && strings.TrimSpace(t) != "" {
				titles = append(titles, "- "+t)
			}
		}
		rows.Close()
		in.RecentRequirementTitles = strings.Join(titles, "\n")
	}
	tri, usage, err := s.Analyzer.ClassifyChannelMessage(in)
	if usage != nil && s.UsageRecorder != nil {
		_ = s.UsageRecorder(model.TokenUsage{
			ProjectID:    b.ProjectID,
			Step:         "channel_triage",
			Model:        usage.Model,
			InputTokens:  usage.PromptTokens,
			OutputTokens: usage.CompletionTokens,
		})
	}
	if err != nil {
		channelLogf("binding=%s triage failed, using rule fallback: %v", b.ID, err)
		return ruleTriage(text), err.Error()
	}
	return tri, ""
}

// handleMessage is the per-message decision point: gate → triage → act.
func (s *ChannelService) handleMessage(ctx context.Context, b *model.IMBinding, ch model.IMChannel, cfg channel.Config, p channel.Provider, m *model.IMMessage, prevStatus string) error {
	if !authorAllowed(b, m.AuthorID) {
		return s.markMessage(m.ID, model.IMMessageIgnored, "", "", "author not in allowlist")
	}
	// A thread that already holds an awaiting_confirm row lets follow-up
	// replies through without a mention — "确认" rarely carries an @.
	awaiting := s.findAwaiting(b.ID, m.ThreadID, m.ID)
	if !passesTrigger(b, m.Text, m.MentionsBot) && awaiting == nil {
		return s.markMessage(m.ID, model.IMMessageIgnored, "", "", "trigger gate not passed")
	}

	tri, note := s.classify(ctx, b, m.Text)
	if note != "" && tri.Intent == model.ChannelIntentTask {
		// The rule fallback treats every gated message as a task; say so in
		// the thread so nobody is surprised by an auto-created requirement.
		channelLogf("binding=%s msg=%s classified by rule fallback (%s)", b.ID, m.ID, note)
	}

	switch tri.Intent {
	case model.ChannelIntentTask:
		return s.actTask(ctx, b, ch, cfg, p, m, tri, prevStatus)
	case model.ChannelIntentConfirm:
		return s.actConfirm(ctx, b, ch, cfg, p, m, awaiting)
	case model.ChannelIntentCancel:
		return s.actCancel(ctx, b, ch, cfg, p, m, awaiting)
	case model.ChannelIntentStatus:
		return s.actStatus(ctx, b, cfg, p, m)
	case model.ChannelIntentReply:
		return s.actReply(ctx, b, cfg, p, m, tri)
	default:
		return s.markMessage(m.ID, model.IMMessageIgnored, model.ChannelIntentIgnore, "", "")
	}
}

// markMessage is the terminal write for a row that produced no requirement.
func (s *ChannelService) markMessage(id, status, intent, requirementID, replyText string) error {
	_, err := s.db.Exec(
		`UPDATE im_messages SET status = ?, intent = ?, requirement_id = ?, reply_text = ?, updated_at = ? WHERE id = ?`,
		status, intent, requirementID, truncateForChannelReply(replyText), time.Now(), id)
	return err
}

// findAwaiting returns the newest awaiting_confirm row of a thread, or nil.
func (s *ChannelService) findAwaiting(bindingID, threadID, excludeID string) *model.IMMessage {
	if threadID == "" {
		return nil
	}
	m, err := scanMessage(s.db.QueryRow(
		`SELECT `+messageColumns+` FROM im_messages
		 WHERE binding_id = ? AND thread_id = ? AND status = 'awaiting_confirm' AND id <> ?
		 ORDER BY created_at DESC LIMIT 1`, bindingID, threadID, excludeID))
	if err != nil {
		return nil
	}
	return m
}

// actTask either parks the row for confirmation or creates + dispatches.
func (s *ChannelService) actTask(ctx context.Context, b *model.IMBinding, ch model.IMChannel, cfg channel.Config, p channel.Provider, m *model.IMMessage, tri model.ChannelTriage, prevStatus string) error {
	if b.RequireConfirm {
		payload, _ := json.Marshal(pendingTask{Title: tri.Title, Description: tri.Description})
		reply := fmt.Sprintf("已识别为任务：《%s》\n在本线程回复「确认」启动，「取消」放弃。", tri.Title)
		if err := s.reply(ctx, cfg, p, b.ChatID, m.ThreadID, reply); err != nil {
			return err
		}
		_, err := s.db.Exec(
			`UPDATE im_messages SET status = 'awaiting_confirm', intent = ?, reply_text = ?, updated_at = ? WHERE id = ?`,
			model.ChannelIntentTask, string(payload), time.Now(), m.ID)
		return err
	}
	return s.executeTask(ctx, b, ch, cfg, p, m, tri, prevStatus)
}

// actConfirm starts the task parked on the awaiting row of this thread.
func (s *ChannelService) actConfirm(ctx context.Context, b *model.IMBinding, ch model.IMChannel, cfg channel.Config, p channel.Provider, m *model.IMMessage, awaiting *model.IMMessage) error {
	if awaiting == nil {
		if err := s.reply(ctx, cfg, p, b.ChatID, m.ThreadID, "当前线程没有待确认的任务。"); err != nil {
			return err
		}
		return s.markMessage(m.ID, model.IMMessageDone, model.ChannelIntentConfirm, "", "no pending task")
	}
	var task pendingTask
	if err := json.Unmarshal([]byte(awaiting.ReplyText), &task); err != nil || strings.TrimSpace(task.Title) == "" {
		// The payload is gone (hand-edited row / older build): fall back to
		// the original message text so a confirm is never a silent no-op.
		task = pendingTask{Title: firstLine(awaiting.Text), Description: awaiting.Text}
	}
	tri := model.ChannelTriage{Intent: model.ChannelIntentTask, Title: task.Title, Description: task.Description}
	if err := s.executeTask(ctx, b, ch, cfg, p, awaiting, tri, awaiting.Status); err != nil {
		return err
	}
	return s.markMessage(m.ID, model.IMMessageDone, model.ChannelIntentConfirm, "", "confirmed")
}

// actCancel drops the parked task.
func (s *ChannelService) actCancel(ctx context.Context, b *model.IMBinding, ch model.IMChannel, cfg channel.Config, p channel.Provider, m *model.IMMessage, awaiting *model.IMMessage) error {
	if awaiting != nil {
		if err := s.markMessage(awaiting.ID, model.IMMessageCancelled, model.ChannelIntentCancel, "", "cancelled"); err != nil {
			return err
		}
	}
	if err := s.reply(ctx, cfg, p, b.ChatID, m.ThreadID, "已取消该任务。"); err != nil {
		return err
	}
	return s.markMessage(m.ID, model.IMMessageDone, model.ChannelIntentCancel, "", "cancelled")
}

// actReply answers a question. The context is intentionally limited to the
// project name / description and recent requirement titles — the bot never
// reads the repository from a chat message.
func (s *ChannelService) actReply(ctx context.Context, b *model.IMBinding, cfg channel.Config, p channel.Provider, m *model.IMMessage, tri model.ChannelTriage) error {
	reply := tri.Reply
	if strings.TrimSpace(reply) == "" {
		reply = "我已收到这条消息，但暂时无法给出答复。"
	}
	if err := s.reply(ctx, cfg, p, b.ChatID, m.ThreadID, reply); err != nil {
		return err
	}
	return s.markMessage(m.ID, model.IMMessageDone, model.ChannelIntentReply, "", reply)
}

// actStatus answers a progress question from SQL only — no LLM call.
func (s *ChannelService) actStatus(ctx context.Context, b *model.IMBinding, cfg channel.Config, p channel.Provider, m *model.IMMessage) error {
	var reqID, title, status string
	err := s.db.QueryRow(
		`SELECT r.id, r.title, r.status FROM im_messages im
		 JOIN requirements r ON r.id = im.requirement_id
		 WHERE im.binding_id = ? AND im.thread_id = ? AND im.requirement_id <> ''
		 ORDER BY im.created_at DESC LIMIT 1`, b.ID, m.ThreadID).Scan(&reqID, &title, &status)
	reply := "当前线程还没有关联的需求。"
	if err == nil {
		reply = fmt.Sprintf("需求《%s》当前状态：%s\n%s", title, status, requirementLink(reqID))
	} else if !errors.Is(err, sql.ErrNoRows) {
		return err
	}
	if err := s.reply(ctx, cfg, p, b.ChatID, m.ThreadID, reply); err != nil {
		return err
	}
	return s.markMessage(m.ID, model.IMMessageDone, model.ChannelIntentStatus, reqID, reply)
}

// executeTask creates the requirement and (unless create_only) dispatches it.
// On a full concurrency slot the row is parked as queued and retried.
func (s *ChannelService) executeTask(ctx context.Context, b *model.IMBinding, ch model.IMChannel, cfg channel.Config, p channel.Provider, m *model.IMMessage, tri model.ChannelTriage, prevStatus string) error {
	inFlight, err := s.countInFlight(b.ID)
	if err != nil {
		return err
	}
	if inFlight >= b.MaxConcurrentLaunches {
		// Only announce the queue once: a row coming back from 'queued' has
		// already been told.
		if prevStatus != model.IMMessageQueued {
			if err := s.reply(ctx, cfg, p, b.ChatID, m.ThreadID,
				fmt.Sprintf("当前已有 %d 个任务在执行，已排队，槽位释放后自动启动。", inFlight)); err != nil {
				return err
			}
		}
		_, err := s.db.Exec(
			`UPDATE im_messages SET status = 'queued', intent = ?, next_attempt_at = ?, updated_at = ? WHERE id = ?`,
			model.ChannelIntentTask, time.Now().Add(time.Minute), time.Now(), m.ID)
		return err
	}

	description := strings.TrimSpace(tri.Description)
	if description == "" {
		description = m.Text
	}
	req, err := (&RequirementService{db: s.db}).Create(model.CreateRequirementReq{
		ProjectID:        b.ProjectID,
		Title:            tri.Title,
		Description:      description,
		Priority:         "medium",
		Kind:             KindRequirement,
		SkipAnalysis:     ptrBool(true),
		SkipDesign:       ptrBool(b.SkipDesign),
		SkipOrganize:     ptrBool(true),
		SourcePlatform:   ch.Kind,
		SourceExternalID: m.ExternalMsgID,
	})
	if err != nil {
		return fmt.Errorf("create requirement: %w", err)
	}

	reply := "需求已创建：《" + req.Title + "》\n" + requirementLink(req.ID)
	if spec := buildBindingLaunchSpec(b); spec != nil {
		if s.LaunchFn == nil {
			return errors.New("launch function not configured")
		}
		_, _, errCode, errMsg := s.LaunchFn(ctx, req.ID, *spec)
		if errCode != "" {
			// The requirement stays on the list for a human to drive — the
			// same contract issue-monitor uses for a soft launch failure.
			if rerr := s.reply(ctx, cfg, p, b.ChatID, m.ThreadID,
				"需求已创建，但启动失败："+errMsg+"\n"+requirementLink(req.ID)); rerr != nil {
				return rerr
			}
			_, uerr := s.db.Exec(
				`UPDATE im_messages SET status = 'failed', intent = ?, requirement_id = ?, reply_text = ?, updated_at = ? WHERE id = ?`,
				model.ChannelIntentTask, req.ID, truncateForChannelReply(errMsg), time.Now(), m.ID)
			return uerr
		}
		reply = "需求已创建并启动：《" + req.Title + "》\n" + requirementLink(req.ID)
	}
	if err := s.reply(ctx, cfg, p, b.ChatID, m.ThreadID, reply); err != nil {
		return err
	}
	_, err = s.db.Exec(
		`UPDATE im_messages SET status = 'done', intent = ?, requirement_id = ?, reply_text = ?,
			notified_status = ?, updated_at = ? WHERE id = ?`,
		model.ChannelIntentTask, req.ID, truncateForChannelReply(reply), req.Status, time.Now(), m.ID)
	return err
}

// countInFlight counts requirements created by THIS binding that are still in
// the wizard pipeline. Unrelated work on the same project does not count.
func (s *ChannelService) countInFlight(bindingID string) (int, error) {
	var n int
	err := s.db.QueryRow(
		`SELECT COUNT(DISTINCT r.id) FROM im_messages im
		 JOIN requirements r ON r.id = im.requirement_id
		 WHERE im.binding_id = ? AND r.status IN ('analyzing','designing','designed','developing')`,
		bindingID).Scan(&n)
	return n, err
}

// firstLine returns the first non-empty line of s, capped at 60 runes.
func firstLine(s string) string {
	line := strings.TrimSpace(s)
	if idx := strings.IndexAny(line, "\n"); idx > 0 {
		line = strings.TrimSpace(line[:idx])
	}
	if r := []rune(line); len(r) > 60 {
		line = string(r[:60])
	}
	if line == "" {
		return "（群消息）"
	}
	return line
}
