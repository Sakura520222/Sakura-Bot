// Copyright 2026 Sakura-Bot
// SPDX-License-Identifier: AGPL-3.0-or-later
package webapi

import (
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"strconv"

	"github.com/Sakura520222/Sakura-Bot/internal/platform/publishing"
	"github.com/Sakura520222/Sakura-Bot/internal/platform/tenant"
	"github.com/Sakura520222/Sakura-Bot/internal/telegram/botingress"
)

const publicationPath = "/api/v1/communities/{community_id}/publications"

func (s *Server) registerPublications(mux *http.ServeMux) {
	mux.HandleFunc("GET "+publicationPath, s.handlePublication)
	mux.HandleFunc("POST "+publicationPath, s.handlePublication)
	mux.HandleFunc("POST "+publicationPath+"/preview", s.handlePublication)
	mux.HandleFunc("PUT "+publicationPath+"/{publication_id}", s.handlePublication)
	mux.HandleFunc("POST "+publicationPath+"/{publication_id}/cancel", s.handlePublication)
}

func publicationError(w http.ResponseWriter, err error) {
	switch {
	case errors.Is(err, publishing.ErrInput):
		writeV1Error(w, 400, "PUBLICATION_INPUT", "请检查频道、发布时间和富文本内容", nil)
	case errors.Is(err, publishing.ErrDenied):
		writeV1Error(w, 403, "PUBLICATION_DENIED", "缺少该社区的内容运营权限", nil)
	case errors.Is(err, publishing.ErrMissing):
		writeV1Error(w, 404, "PUBLICATION_MISSING", "频道或发布计划不存在", nil)
	case errors.Is(err, publishing.ErrConflict):
		writeV1Error(w, 409, "PUBLICATION_CONFLICT", "发布计划已变更，请刷新后重试", nil)
	case errors.Is(err, botingress.ErrDistributionRights):
		writeV1Error(w, 409, "PUBLICATION_TELEGRAM_RIGHTS", "主 Bot 缺少该频道的发布权限", nil)
	default:
		writeV1Error(w, 503, "PUBLICATION_UNAVAILABLE", "频道发布暂时不可用", nil)
	}
}

func (s *Server) handlePublication(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	if _, err := tenant.RequireContext(r.Context()); err != nil {
		writeV1Error(w, 401, "UNAUTHORIZED", "需要有效会话", nil)
		return
	}
	queue := s.deps.Publications
	if queue == nil {
		writeV1Error(w, 503, "PUBLICATION_UNAVAILABLE", "频道发布暂时不可用", nil)
		return
	}
	ctx := r.Context()
	community, id := r.PathValue("community_id"), r.PathValue("publication_id")
	if r.Method == http.MethodGet {
		offset := 0
		if raw := r.URL.Query().Get("offset"); raw != "" {
			value, err := strconv.Atoi(raw)
			if err != nil || value < 0 {
				publicationError(w, publishing.ErrInput)
				return
			}
			offset = value
		}
		page, err := queue.List(ctx, community, 20, offset)
		if err != nil {
			publicationError(w, err)
		} else {
			writeV1OK(w, 200, page, "")
		}
		return
	}
	var input struct {
		publishing.Draft
		Key      string `json:"client_key"`
		Revision int64  `json:"revision"`
	}
	decoder := json.NewDecoder(http.MaxBytesReader(w, r.Body, 256<<10))
	decoder.DisallowUnknownFields()
	if decoder.Decode(&input) != nil || decoder.Decode(new(any)) != io.EOF {
		publicationError(w, publishing.ErrInput)
		return
	}
	var data any
	status := http.StatusOK
	var err error
	switch r.Pattern {
	case "POST " + publicationPath + "/preview":
		if err = queue.CanOperate(ctx, community); err == nil {
			data, err = publishing.Render(input.Markdown)
		}
	case "POST " + publicationPath + "/{publication_id}/cancel":
		data, err = queue.Cancel(ctx, community, id, input.Revision)
	default:
		if id == "" {
			status = http.StatusCreated
		}
		if s.deps.CheckDistributionTarget != nil {
			var chat int64
			chat, err = queue.Target(ctx, community, input.Asset)
			if err == nil {
				err = s.deps.CheckDistributionTarget(ctx, chat)
			}
		}
		if err == nil {
			data, err = queue.Save(ctx, community, id, input.Key, input.Revision, input.Draft)
		}
	}
	if err != nil {
		publicationError(w, err)
		return
	}
	writeV1OK(w, status, data, "")
}
