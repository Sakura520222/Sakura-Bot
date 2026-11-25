// Copyright 2026 Sakura-Bot
// SPDX-License-Identifier: AGPL-3.0-or-later

package webapi

import (
	"errors"
	"net/http"
	"strconv"

	"github.com/Sakura520222/Sakura-Bot/internal/platform/knowledgearchive"
	"github.com/Sakura520222/Sakura-Bot/internal/platform/tenant"
)

func (s *Server) archiveChat(w http.ResponseWriter, r *http.Request) (*tenant.ManagedChat, bool) {
	chat, ok := s.managedKnowledgeChat(w, r)
	if !ok {
		return nil, false
	}
	if chat.ChatType != tenant.ChatTypeChannel {
		writeV1Error(w, http.StatusBadRequest, "ARCHIVE_CHANNEL_REQUIRED", "自动归档适用于频道", nil)
		return nil, false
	}
	if s.deps.KnowledgeArchive == nil {
		writeV1Error(w, http.StatusServiceUnavailable, "KNOWLEDGE_ARCHIVE_UNAVAILABLE", "私有频道归档未就绪", nil)
		return nil, false
	}
	return chat, true
}

func (s *Server) archiveError(w http.ResponseWriter, err error) {
	switch {
	case errors.Is(err, knowledgearchive.ErrArchiveChatUnavailable):
		writeV1Error(w, http.StatusNotFound, "MANAGED_CHAT_NOT_FOUND", "受管频道不存在", nil)
	case errors.Is(err, knowledgearchive.ErrInvalidMutation):
		writeV1Error(w, http.StatusBadRequest, "INVALID_ARCHIVE_QUERY", "归档参数无效", nil)
	default:
		s.logger.Warn("私有频道归档操作失败", "error", err)
		writeV1Error(w, http.StatusServiceUnavailable, "KNOWLEDGE_ARCHIVE_UNAVAILABLE", "私有频道归档暂时不可用", nil)
	}
}

func (s *Server) handleV1KnowledgeArchiveState(w http.ResponseWriter, r *http.Request) {
	chat, ok := s.archiveChat(w, r)
	if !ok {
		return
	}
	state, err := s.deps.KnowledgeArchive.State(r.Context(), *chat)
	if err != nil {
		s.archiveError(w, err)
		return
	}
	writeV1OK(w, http.StatusOK, state, "")
}

func (s *Server) handleV1KnowledgeArchiveSettings(w http.ResponseWriter, r *http.Request) {
	chat, ok := s.archiveChat(w, r)
	if !ok {
		return
	}
	var body struct {
		Enabled *bool `json:"enabled"`
	}
	if err := readJSONStrict(r, &body, 4096); err != nil || body.Enabled == nil {
		writeV1Error(w, http.StatusBadRequest, "INVALID_JSON", "请提供 enabled 开关", nil)
		return
	}
	state, err := s.deps.KnowledgeArchive.SetEnabled(r.Context(), *chat, *body.Enabled)
	if err != nil {
		s.archiveError(w, err)
		return
	}
	s.recordAudit(r, "knowledge.archive", chat.ID, "enabled="+strconv.FormatBool(state.Enabled), true, "已设置私有频道归档", 0)
	writeV1OK(w, http.StatusOK, state, "")
}

func (s *Server) handleV1KnowledgeSources(w http.ResponseWriter, r *http.Request) {
	chat, ok := s.archiveChat(w, r)
	if !ok {
		return
	}
	q := r.URL.Query()
	readInt := func(key string, fallback int64) (int64, error) {
		if raw := q.Get(key); raw != "" {
			return strconv.ParseInt(raw, 10, 64)
		}
		return fallback, nil
	}

	revision, revErr := readInt("after_revision", 0)
	messageID, idErr := readInt("after_message_id", 0)
	limit, limitErr := readInt("limit", knowledgearchive.DefaultPageSize)
	if revErr != nil || idErr != nil || limitErr != nil || limit < 1 || limit > knowledgearchive.MaxPageSize {
		s.archiveError(w, knowledgearchive.ErrInvalidMutation)
		return
	}
	page, err := s.deps.KnowledgeArchive.List(r.Context(), *chat, knowledgearchive.Cursor{
		Revision: revision, MessageID: messageID,
	}, int(limit))
	if err != nil {
		s.archiveError(w, err)
		return
	}
	writeV1OK(w, http.StatusOK, page, "")
}
