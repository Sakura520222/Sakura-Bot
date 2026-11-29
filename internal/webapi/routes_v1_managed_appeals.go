// Copyright 2026 Sakura-Bot
// SPDX-License-Identifier: AGPL-3.0-or-later

package webapi

import (
	"context"
	"errors"
	"mime"
	"net/http"
	"path"
	"strconv"

	"github.com/Sakura520222/Sakura-Bot/internal/guard"
	"github.com/Sakura520222/Sakura-Bot/internal/i18n"
	"github.com/Sakura520222/Sakura-Bot/internal/platform/rbac"
	"github.com/Sakura520222/Sakura-Bot/internal/platform/tenant"
)

func (s *Server) managedAppealGroup(w http.ResponseWriter, r *http.Request) (*tenant.ManagedChat, context.Context, bool) {
	chat, ok := s.guardAsset(w, r, rbac.PermGuardModerate)
	if !ok {
		return nil, nil, false
	}
	ctx := r.Context()
	tc, _ := tenant.RequireContext(ctx)
	if s.deps.Guard == nil || s.deps.Guard.Repository() == nil ||
		tc.TenantID != tenant.DefaultTenantID || chat.CommunityID != tenant.DefaultCommunityID {
		writeV1Error(w, 503, "APPEAL_WORKER_UNAVAILABLE", "此群暂未接入申诉处理服务", nil)
		return nil, nil, false
	}
	tc.CommunityID = chat.CommunityID
	return chat, tenant.WithContext(ctx, tc), true
}

func (s *Server) managedGroupAppeals(w http.ResponseWriter, r *http.Request) {
	chat, ctx, ok := s.managedAppealGroup(w, r)
	if !ok {
		return
	}
	offset := 0
	if raw := r.URL.Query().Get("offset"); raw != "" {
		var err error
		offset, err = strconv.Atoi(raw)
		if err != nil || offset < 0 {
			writeV1Error(w, 400, "APPEAL_INVALID_PAGE", "页码无效", nil)
			return
		}
	}
	page, err := s.deps.Guard.MemberAppeals(ctx, chat.TelegramChatID, r.URL.Query().Get("resolved") == "true", offset)
	if err != nil {
		writeV1Error(w, 503, "APPEAL_WORKER_UNAVAILABLE", "暂时无法读取申诉", nil)
		return
	}
	writeV1OK(w, 200, page, "")
}

func (s *Server) managedGroupAppealFile(w http.ResponseWriter, r *http.Request) {
	chat, ctx, ok := s.managedAppealGroup(w, r)
	if !ok {
		return
	}
	evidence, e1 := strconv.Atoi(r.PathValue("evidence"))
	index, e2 := strconv.Atoi(r.PathValue("file"))
	if e1 != nil || e2 != nil || evidence < 0 || index < 0 {
		writeV1Error(w, 404, "APPEAL_FILE_NOT_FOUND", "附件不存在", nil)
		return
	}
	fileID, err := s.deps.Guard.MemberAppealFile(ctx, chat.TelegramChatID, r.PathValue("appeal_id"), evidence, index)
	if err != nil {
		writeV1Error(w, 503, "APPEAL_FILE_UNAVAILABLE", "暂时无法读取附件", nil)
		return
	}
	if fileID == "" {
		writeV1Error(w, 404, "APPEAL_FILE_NOT_FOUND", "附件不存在", nil)
		return
	}
	if s.deps.Config == nil || s.deps.DirectBotAPI == nil || s.deps.Config.QABotToken() == "" {
		writeV1Error(w, 503, "APPEAL_FILE_UNAVAILABLE", "助手 Bot 尚未就绪", nil)
		return
	}
	token := s.deps.Config.QABotToken()
	file, err := s.deps.DirectBotAPI.GetFile(ctx, token, fileID)
	if err != nil || file == nil || file.FilePath == "" {
		writeV1Error(w, 502, "APPEAL_FILE_UNAVAILABLE", "Telegram 暂时无法提供此附件", nil)
		return
	}
	const maxBytes = 20 << 20
	content, err := s.deps.DirectBotAPI.DownloadFile(ctx, token, file.FilePath, maxBytes)
	if err != nil {
		writeV1Error(w, 502, "APPEAL_FILE_UNAVAILABLE", "Telegram 暂时无法提供此附件", nil)
		return
	}
	w.Header().Set("X-Content-Type-Options", "nosniff")
	w.Header().Set("Content-Type", "application/octet-stream")
	w.Header().Set("Content-Disposition", mime.FormatMediaType("attachment", map[string]string{"filename": path.Base(file.FilePath)}))
	_, _ = w.Write(content)
}

func (s *Server) reviewManagedGroupAppeal(w http.ResponseWriter, r *http.Request) {
	chat, ctx, ok := s.managedAppealGroup(w, r)
	if !ok {
		return
	}
	var input guard.MemberAppealDecision
	if err := readJSONStrict(r, &input, 8192); err != nil {
		writeV1Error(w, 400, "INVALID_JSON", "请提供申诉版本、处理结果和理由", nil)
		return
	}
	id, err := s.deps.Guard.QueueMemberAppealReview(ctx, chat.TelegramChatID, r.PathValue("appeal_id"), input)
	if err != nil {
		var problem guard.GuardError
		if errors.As(err, &problem) {
			tc, _ := tenant.RequireContext(ctx)
			switch problem {
			case "appeal.telegram_link_required":
				writeV1Error(w, 403, "APPEAL_TELEGRAM_REQUIRED", "请先关联用于群组审核的 Telegram 账号", nil)
			case "error.permission_denied":
				writeV1Error(w, 403, "APPEAL_REVIEW_FORBIDDEN", "当前账号无法审核这条申诉", nil)
			default:
				writeV1Error(w, 409, "APPEAL_DECISION_REJECTED", i18n.TLang(tc.Locale, string(problem), nil), nil)
			}
		} else {
			writeV1Error(w, 503, "APPEAL_WORKER_UNAVAILABLE", "暂时无法提交审核结果", nil)
		}
		return
	}
	s.recordAudit(r, "guard.appeal.review", r.PathValue("appeal_id"), input.Action, true, "已提交申诉决定", 0)
	writeV1OK(w, http.StatusAccepted, guard.MemberAppealRequest{ID: id, Status: "pending"}, "")
}

func (s *Server) managedGroupAppealRequest(w http.ResponseWriter, r *http.Request) {
	chat, ctx, ok := s.managedAppealGroup(w, r)
	if !ok {
		return
	}
	result, err := s.deps.Guard.MemberAppealReviewStatus(ctx, chat.TelegramChatID, r.PathValue("appeal_id"), r.PathValue("request_id"))
	if err != nil {
		writeV1Error(w, 503, "APPEAL_WORKER_UNAVAILABLE", "暂时无法读取审核结果", nil)
		return
	}
	if result == nil {
		writeV1Error(w, 404, "APPEAL_REQUEST_NOT_FOUND", "审核请求不存在", nil)
		return
	}
	if result.Error != "" {
		tc, _ := tenant.RequireContext(ctx)
		code := result.Error
		result.Error = i18n.TLang(tc.Locale, code, nil)
		if result.Error == code {
			result.Error = i18n.TLang(tc.Locale, "guard.operation_failed", nil)
		}
	}
	writeV1OK(w, 200, result, "")
}
