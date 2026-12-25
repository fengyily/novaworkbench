package service

import (
	"errors"
	"fmt"
	"os"
	"strconv"
	"strings"
	"time"

	"github.com/novaworkbench/backend/internal/channel"
	"github.com/novaworkbench/backend/internal/model"
)

// pollSecondsFloor / pollSecondsDefault bound the per-binding poll cadence.
// The floor exists because newly created non-Marketplace Slack apps are
// limited to roughly one conversations.history call per minute.
const (
	pollSecondsFloor   = 30
	pollSecondsDefault = 60
	maxPollSeconds     = 3600
)

// normalizeBinding clamps a binding to safe values before it hits the DB. It
// runs on write AND on every run, so a hand-edited row still respects limits.
func normalizeBinding(b *model.IMBinding) error {
	if b.TriggerMode == "" {
		b.TriggerMode = model.ChannelTriggerMention
	}
	if !model.IsValidChannelTrigger(b.TriggerMode) {
		return fmt.Errorf("invalid trigger_mode %q (allowed: mention, keyword, all)", b.TriggerMode)
	}
	if b.TriggerMode == model.ChannelTriggerKeyword && strings.TrimSpace(b.Keywords) == "" {
		return errors.New("keywords are required when trigger_mode=keyword")
	}
	if b.LaunchMode == "" {
		b.LaunchMode = model.LaunchModeCreateOnly
	}
	// P0 supports create_only / immediate only: a scheduled window has no
	// meaning for a message that arrived at an unpredictable time.
	if b.LaunchMode != model.LaunchModeCreateOnly && b.LaunchMode != model.LaunchModeImmediate {
		return fmt.Errorf("invalid launch_mode %q (allowed: create_only, immediate)", b.LaunchMode)
	}
	b.Keywords = strings.TrimSpace(b.Keywords)
	b.AllowedAuthors = strings.TrimSpace(b.AllowedAuthors)
	if b.MaxConcurrentLaunches < 1 {
		b.MaxConcurrentLaunches = 1
	}
	if b.PollSeconds < pollSecondsFloor {
		b.PollSeconds = pollSecondsDefault
		if b.PollSeconds < pollSecondsFloor {
			b.PollSeconds = pollSecondsFloor
		}
	}
	if b.PollSeconds > maxPollSeconds {
		b.PollSeconds = maxPollSeconds
	}
	return nil
}

// initialCursor returns the "start from now" cursor for a freshly activated
// binding. History is deliberately NOT imported: a channel may hold months of
// chatter, and every one of those messages would be untrusted input.
func initialCursor(kind string, now time.Time) string {
	switch kind {
	case model.ChannelKindFeishu:
		return strconv.FormatInt(now.Unix(), 10)
	default: // slack (and any future ts-based provider)
		return strconv.FormatInt(now.Unix(), 10) + ".000000"
	}
}

// csvContains reports whether v appears in a CSV list (whitespace tolerant,
// case sensitive — IM ids are case sensitive).
func csvContains(csv, v string) bool {
	if strings.TrimSpace(csv) == "" || v == "" {
		return false
	}
	for _, part := range strings.Split(csv, ",") {
		if strings.TrimSpace(part) == v {
			return true
		}
	}
	return false
}

// authorAllowed applies the optional author allowlist. An empty list means
// "anyone in the chat" — the trigger gate is then the only filter.
func authorAllowed(b *model.IMBinding, authorID string) bool {
	if strings.TrimSpace(b.AllowedAuthors) == "" {
		return true
	}
	return csvContains(b.AllowedAuthors, authorID)
}

// passesTrigger is the inbound gate: which messages of a bound chat are even
// considered. It is a pure function so the policy is unit-testable.
//
// Note the caller additionally lets a message through when the thread has an
// awaiting_confirm row — a bare "确认" reply usually carries no @mention.
func passesTrigger(b *model.IMBinding, text string, mentionsBot bool) bool {
	switch b.TriggerMode {
	case model.ChannelTriggerAll:
		return true
	case model.ChannelTriggerKeyword:
		lower := strings.ToLower(text)
		for _, kw := range strings.Split(b.Keywords, ",") {
			kw = strings.ToLower(strings.TrimSpace(kw))
			if kw != "" && strings.Contains(lower, kw) {
				return true
			}
		}
		return false
	default: // mention
		return mentionsBot
	}
}

// ruleTriage is the fallback classification used when the direct HTTP LLM
// channel is unconfigured or fails: a message that passed the trigger gate is
// treated as a task, with the first line as the title. Conservative in the
// other direction — it never invents a requirement out of a question, because
// reaching here already means the user explicitly addressed the bot.
func ruleTriage(text string) model.ChannelTriage {
	trimmed := strings.TrimSpace(text)
	title := trimmed
	if idx := strings.IndexAny(title, "\n"); idx > 0 {
		title = title[:idx]
	}
	title = strings.TrimSpace(title)
	if len([]rune(title)) > 60 {
		title = string([]rune(title)[:60])
	}
	if title == "" {
		title = "（群消息）"
	}
	return model.ChannelTriage{
		Intent:      model.ChannelIntentTask,
		Title:       title,
		Description: trimmed,
		Confidence:  0,
	}
}

// requirementLink builds the user-facing requirement URL. NOVA_PUBLIC_URL lets
// an operator point at the deployment's real origin; without it the reply
// carries a relative path (still useful inside the Nova UI).
func requirementLink(requirementID string) string {
	if requirementID == "" {
		return ""
	}
	base := strings.TrimRight(strings.TrimSpace(os.Getenv("NOVA_PUBLIC_URL")), "/")
	return base + "/requirements/" + requirementID
}

// buildBindingLaunchSpec maps a binding onto the LaunchSpec the wizard's
// dispatchLaunch consumes. (nil, nil) means create_only — no dispatch.
func buildBindingLaunchSpec(b *model.IMBinding) *model.LaunchSpec {
	if b.LaunchMode == model.LaunchModeCreateOnly {
		return nil
	}
	autoPush := b.AutoPush
	return &model.LaunchSpec{
		Mode:                 b.LaunchMode,
		DesignModel:          b.DesignModel,
		DesignClaudeConfigID: b.DesignClaudeConfigID,
		DesignAgentServerID:  b.DesignAgentServerID,
		CodingModel:          b.CodingModel,
		CodingClaudeConfigID: b.CodingClaudeConfigID,
		CodingAgentServerID:  b.CodingAgentServerID,
		DesignEffort:         b.Effort,
		CodingEffort:         b.CodingEffort,
		ReadKnowledge:        true,
		SplitTasks:           true,
		AutoPushPR:           &autoPush,
	}
}

// truncateForChannelReply caps an outbound reply so a pathological message
// cannot make the IM reject the post (Slack caps a text field at 40 KB).
func truncateForChannelReply(s string) string {
	return channel.TruncateText(s, 8*1024)
}
