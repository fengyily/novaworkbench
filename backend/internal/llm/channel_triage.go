package llm

import (
	"encoding/json"
	"fmt"
	"strings"

	"github.com/novaworkbench/backend/internal/model"
	"github.com/novaworkbench/backend/internal/prompt"
)

// ClassifyChannelMessage runs the single-round IM message triage on the direct
// HTTP LLM channel (NOT the claude CLI): the task is a pure classification
// with no tool use, and it runs on the poll path where latency matters.
//
// The returned *Usage is non-nil only when the provider reported token counts;
// the caller pipes it into token_usage for billing parity with the other
// HTTP-channel calls.
//
// An error means "classification unavailable" — the caller degrades to its
// rule-based fallback (trigger gate passed ⇒ create a requirement) instead of
// dropping the message.
func (g *Gateway) ClassifyChannelMessage(in model.ChannelTriageInput) (model.ChannelTriage, *Usage, error) {
	if g.llmCfg == nil {
		return model.ChannelTriage{}, nil, fmt.Errorf("llm not configured: no llm config provider")
	}
	baseURL, apiKey, modelName, err := g.llmCfg.LLMConfig()
	if err != nil {
		return model.ChannelTriage{}, nil, fmt.Errorf("llm config unavailable: %w", err)
	}
	if baseURL == "" || apiKey == "" {
		return model.ChannelTriage{}, nil, fmt.Errorf("llm not configured: base_url and api_key required")
	}
	userPrompt := prompt.ChannelTriageUserPrompt(in.ProjectName, in.ProjectDescription, in.RecentRequirementTitles, in.Text)
	out, usage, err := chatCompletion(baseURL, apiKey, modelName, prompt.ChannelTriageSystemPrompt, userPrompt, 1024, LightChatTimeout())
	if err != nil {
		return model.ChannelTriage{}, usage, err
	}
	tri, err := parseTriage(out)
	if err != nil {
		return model.ChannelTriage{}, usage, err
	}
	return tri, usage, nil
}

// parseTriage decodes the classifier's raw output. Pure function: fences are
// stripped, an unknown intent is rejected (the caller then falls back to the
// rule-based path rather than acting on a guess), and title / description /
// reply are trimmed.
func parseTriage(raw string) (model.ChannelTriage, error) {
	cleaned := stripJSONFences(raw)
	var tri model.ChannelTriage
	if err := json.Unmarshal([]byte(cleaned), &tri); err != nil {
		return model.ChannelTriage{}, fmt.Errorf("llm http: decode channel triage json: %w", err)
	}
	tri.Intent = strings.ToLower(strings.TrimSpace(tri.Intent))
	if !model.IsValidChannelIntent(tri.Intent) {
		return model.ChannelTriage{}, fmt.Errorf("llm http: unknown channel triage intent %q", tri.Intent)
	}
	tri.Title = strings.Trim(tri.Title, "\"'` \n\r\t")
	tri.Description = strings.TrimSpace(tri.Description)
	tri.Reply = strings.TrimSpace(tri.Reply)
	if tri.Confidence < 0 {
		tri.Confidence = 0
	}
	if tri.Confidence > 1 {
		tri.Confidence = 1
	}
	return tri, nil
}
