package handler

import (
	"context"
	"errors"
	"net/http"
	"strconv"

	"github.com/novaworkbench/backend/internal/model"
	"github.com/novaworkbench/backend/internal/service"
)

// ChannelKicker is the narrow queue surface the handler needs: after a
// binding is saved it nudges the poller so the operator does not wait a full
// tick interval.
type ChannelKicker interface{ Kick() }

// ChannelHandler is the HTTP layer for 设置 → IM 频道. All routes are guarded
// by middleware.RequirePermission(aclSvc, "setting.channels") in main.go.
//
//	GET    /api/settings/channels
//	POST   /api/settings/channels
//	GET    /api/settings/channels/{id}
//	PUT    /api/settings/channels/{id}
//	DELETE /api/settings/channels/{id}
//	POST   /api/settings/channels/{id}/verify
//	GET    /api/settings/channels/{id}/chats
//	GET    /api/settings/channels/{id}/bindings
//	POST   /api/settings/channels/{id}/bindings
//	PUT    /api/settings/channels/{id}/bindings/{bid}
//	DELETE /api/settings/channels/{id}/bindings/{bid}
//	POST   /api/settings/channels/{id}/bindings/{bid}/test
//	GET    /api/settings/channels/{id}/messages
type ChannelHandler struct {
	svc  *service.ChannelService
	kick ChannelKicker
}

// NewChannelHandler builds the handler. kick may be nil (no immediate poll).
func NewChannelHandler(svc *service.ChannelService, kick ChannelKicker) *ChannelHandler {
	return &ChannelHandler{svc: svc, kick: kick}
}

func (h *ChannelHandler) List(w http.ResponseWriter, r *http.Request) {
	items, err := h.svc.ListChannels(r.Context())
	if err != nil {
		writeError(w, http.StatusInternalServerError, "LIST_FAILED", err.Error())
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"items": items})
}

func (h *ChannelHandler) Get(w http.ResponseWriter, r *http.Request) {
	ch, err := h.svc.GetChannel(r.Context(), r.PathValue("id"))
	if err != nil {
		writeError(w, http.StatusInternalServerError, "LOOKUP_FAILED", err.Error())
		return
	}
	if ch == nil {
		writeError(w, http.StatusNotFound, "NOT_FOUND", "频道不存在")
		return
	}
	writeJSON(w, http.StatusOK, ch)
}

func (h *ChannelHandler) Create(w http.ResponseWriter, r *http.Request) {
	var body service.ChannelUpsertReq
	if err := decodeJSON(r, &body); err != nil {
		writeError(w, http.StatusBadRequest, "INVALID_BODY", err.Error())
		return
	}
	ch, err := h.svc.CreateChannel(r.Context(), body)
	if err != nil {
		writeError(w, http.StatusBadRequest, "CREATE_FAILED", err.Error())
		return
	}
	writeJSON(w, http.StatusCreated, ch)
}

func (h *ChannelHandler) Update(w http.ResponseWriter, r *http.Request) {
	var body service.ChannelUpsertReq
	if err := decodeJSON(r, &body); err != nil {
		writeError(w, http.StatusBadRequest, "INVALID_BODY", err.Error())
		return
	}
	ch, err := h.svc.UpdateChannel(r.Context(), r.PathValue("id"), body)
	if err != nil {
		writeError(w, http.StatusBadRequest, "UPDATE_FAILED", err.Error())
		return
	}
	writeJSON(w, http.StatusOK, ch)
}

func (h *ChannelHandler) Delete(w http.ResponseWriter, r *http.Request) {
	if err := h.svc.DeleteChannel(r.Context(), r.PathValue("id")); err != nil {
		writeError(w, http.StatusInternalServerError, "DELETE_FAILED", err.Error())
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

func (h *ChannelHandler) Verify(w http.ResponseWriter, r *http.Request) {
	ch, err := h.svc.VerifyChannel(r.Context(), r.PathValue("id"))
	if err != nil {
		writeError(w, http.StatusBadRequest, "VERIFY_FAILED", err.Error())
		return
	}
	writeJSON(w, http.StatusOK, ch)
}

func (h *ChannelHandler) Chats(w http.ResponseWriter, r *http.Request) {
	chats, err := h.svc.ListChats(r.Context(), r.PathValue("id"))
	if err != nil {
		writeError(w, http.StatusBadRequest, "CHATS_FAILED", err.Error())
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"items": chats})
}

// bindingBody is the create / update payload for a binding. It mirrors
// model.IMBinding minus the runtime columns (cursor / last_*).
type bindingBody struct {
	ProjectID             string `json:"project_id"`
	ChatID                string `json:"chat_id"`
	ChatName              string `json:"chat_name"`
	TriggerMode           string `json:"trigger_mode"`
	Keywords              string `json:"keywords"`
	AllowedAuthors        string `json:"allowed_authors"`
	LaunchMode            string `json:"launch_mode"`
	SkipDesign            bool   `json:"skip_design"`
	DesignModel           string `json:"design_model"`
	DesignClaudeConfigID  string `json:"design_claude_config_id"`
	DesignAgentServerID   string `json:"design_agent_server_id"`
	CodingModel           string `json:"coding_model"`
	CodingClaudeConfigID  string `json:"coding_claude_config_id"`
	CodingAgentServerID   string `json:"coding_agent_server_id"`
	Effort                string `json:"effort"`
	CodingEffort          string `json:"coding_effort"`
	AutoPush              bool   `json:"auto_push"`
	RequireConfirm        *bool  `json:"require_confirm"`
	MaxConcurrentLaunches int    `json:"max_concurrent_launches"`
	PollSeconds           int    `json:"poll_seconds"`
	Active                bool   `json:"active"`
}

func (b bindingBody) toModel(channelID string) *model.IMBinding {
	requireConfirm := true
	if b.RequireConfirm != nil {
		requireConfirm = *b.RequireConfirm
	}
	return &model.IMBinding{
		ChannelID:             channelID,
		ProjectID:             b.ProjectID,
		ChatID:                b.ChatID,
		ChatName:              b.ChatName,
		TriggerMode:           b.TriggerMode,
		Keywords:              b.Keywords,
		AllowedAuthors:        b.AllowedAuthors,
		LaunchMode:            b.LaunchMode,
		SkipDesign:            b.SkipDesign,
		DesignModel:           b.DesignModel,
		DesignClaudeConfigID:  b.DesignClaudeConfigID,
		DesignAgentServerID:   b.DesignAgentServerID,
		CodingModel:           b.CodingModel,
		CodingClaudeConfigID:  b.CodingClaudeConfigID,
		CodingAgentServerID:   b.CodingAgentServerID,
		Effort:                b.Effort,
		CodingEffort:          b.CodingEffort,
		AutoPush:              b.AutoPush,
		RequireConfirm:        requireConfirm,
		MaxConcurrentLaunches: b.MaxConcurrentLaunches,
		PollSeconds:           b.PollSeconds,
		Active:                b.Active,
	}
}

func (h *ChannelHandler) ListBindings(w http.ResponseWriter, r *http.Request) {
	items, err := h.svc.ListBindings(r.Context(), r.PathValue("id"))
	if err != nil {
		writeError(w, http.StatusInternalServerError, "LIST_FAILED", err.Error())
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"items": items})
}

func (h *ChannelHandler) CreateBinding(w http.ResponseWriter, r *http.Request) {
	var body bindingBody
	if err := decodeJSON(r, &body); err != nil {
		writeError(w, http.StatusBadRequest, "INVALID_BODY", err.Error())
		return
	}
	b, err := h.svc.UpsertBinding(r.Context(), body.toModel(r.PathValue("id")))
	if err != nil {
		writeError(w, http.StatusBadRequest, "CREATE_FAILED", err.Error())
		return
	}
	h.kickQueue()
	writeJSON(w, http.StatusCreated, b)
}

func (h *ChannelHandler) UpdateBinding(w http.ResponseWriter, r *http.Request) {
	var body bindingBody
	if err := decodeJSON(r, &body); err != nil {
		writeError(w, http.StatusBadRequest, "INVALID_BODY", err.Error())
		return
	}
	in := body.toModel(r.PathValue("id"))
	in.ID = r.PathValue("bid")
	b, err := h.svc.UpsertBinding(r.Context(), in)
	if err != nil {
		writeError(w, http.StatusBadRequest, "UPDATE_FAILED", err.Error())
		return
	}
	h.kickQueue()
	writeJSON(w, http.StatusOK, b)
}

func (h *ChannelHandler) DeleteBinding(w http.ResponseWriter, r *http.Request) {
	if err := h.svc.DeleteBinding(r.Context(), r.PathValue("bid")); err != nil {
		writeError(w, http.StatusInternalServerError, "DELETE_FAILED", err.Error())
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

func (h *ChannelHandler) TestBinding(w http.ResponseWriter, r *http.Request) {
	items, err := h.svc.TestBinding(r.Context(), r.PathValue("bid"))
	if err != nil {
		if errors.Is(err, context.Canceled) {
			writeError(w, 499, "CLIENT_CANCELLED", err.Error())
			return
		}
		writeError(w, http.StatusBadRequest, "TEST_FAILED", err.Error())
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"items": items})
}

func (h *ChannelHandler) Messages(w http.ResponseWriter, r *http.Request) {
	limit := 50
	if raw := r.URL.Query().Get("limit"); raw != "" {
		if n, err := strconv.Atoi(raw); err == nil && n > 0 {
			limit = n
		}
	}
	items, err := h.svc.ListMessages(r.Context(), r.PathValue("id"), r.URL.Query().Get("status"), limit)
	if err != nil {
		writeError(w, http.StatusInternalServerError, "LIST_FAILED", err.Error())
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"items": items})
}

func (h *ChannelHandler) kickQueue() {
	if h.kick != nil {
		h.kick.Kick()
	}
}
