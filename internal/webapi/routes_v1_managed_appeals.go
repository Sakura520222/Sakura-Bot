// Copyright 2026 Sakura-Bot
// SPDX-License-Identifier: AGPL-3.0-or-later

package webapi

import (
	"context"
	"database/sql"
	"errors"
	"mime"
	"net/http"
	"path"
	"regexp"
	"strconv"

	"github.com/Sakura520222/Sakura-Bot/internal/guard"
	"github.com/Sakura520222/Sakura-Bot/internal/i18n"
	"github.com/Sakura520222/Sakura-Bot/internal/platform/managedguard"
	"github.com/Sakura520222/Sakura-Bot/internal/platform/rbac"
	"github.com/Sakura520222/Sakura-Bot/internal/platform/tenant"
)

var (
	appealAssetID     = regexp.MustCompile(`^[0-9a-f]{32}$`)
	appealBotUsername = regexp.MustCompile(`^[A-Za-z0-9_]{5,32}$`)
)

func (s *Server) legacyAppealChat(chat *tenant.ManagedChat) bool {
	return chat.TenantID == tenant.DefaultTenantID && chat.CommunityID == tenant.DefaultCommunityID &&
		(s.deps.Config != nil && s.deps.Config.InPlaceSaaS() || s.deps.Guard != nil && s.deps.Guard.Repository() != nil)
}

func (s *Server) managedAppealGroup(w http.ResponseWriter, r *http.Request) (*tenant.ManagedChat, context.Context, bool) {
	chat, ok := s.guardAsset(w, r, rbac.PermGuardModerate)
	if !ok {
		return nil, nil, false
	}
	ctx := r.Context()
	tc, _ := tenant.RequireContext(ctx)
	ready := chat.ChatType == tenant.ChatTypeSupergroup && s.managedAppealReady()
	if s.legacyAppealChat(chat) {
		ready = s.deps.Guard != nil && s.deps.Guard.Repository() != nil
	}
	if !ready {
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
	resolved := r.URL.Query().Get("resolved") == "true"
	if s.legacyAppealChat(chat) {
		page, err := s.deps.Guard.MemberAppeals(ctx, chat.TelegramChatID, resolved, offset)
		if err != nil {
			writeV1Error(w, 503, "APPEAL_WORKER_UNAVAILABLE", "暂时无法读取申诉", nil)
			return
		}
		writeV1OK(w, 200, page, "")
		return
	}
	page, err := s.deps.ManagedGuard.ListAppeals(ctx, *chat, resolved, offset)
	if err != nil {
		writeV1Error(w, 503, "APPEAL_WORKER_UNAVAILABLE", "暂时无法读取申诉", nil)
		return
	}
	tc, _ := tenant.RequireContext(ctx)
	actor, err := managedguard.LinkedTelegramActor(ctx, s.deps.DB.PlatformDB().Scoped(), tc.ActorID)
	if err != nil {
		writeV1Error(w, 503, "APPEAL_WORKER_UNAVAILABLE", "暂时无法读取关联的 Telegram 账号", nil)
		return
	}
	page.LinkedTelegram = actor > 0
	data := struct {
		guard.MemberAppealPage
		AppealURL string `json:"appeal_url,omitempty"`
	}{MemberAppealPage: page}
	if binding, err := s.managedAppealBot(ctx, chat.ID); err == nil {
		data.AppealURL = managedAppealStartURL(*chat, binding)
	}
	writeV1OK(w, 200, data, "")
}

func managedAppealStartURL(chat tenant.ManagedChat, binding managedBotBinding) string {
	if !binding.appealUpdatesReady() || !appealBotUsername.MatchString(binding.username) || !appealAssetID.MatchString(chat.ID) {
		return ""
	}
	return "https://t.me/" + binding.username + "?start=" + managedguard.ManagedAppealStartPrefix + chat.ID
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
	appealID := r.PathValue("appeal_id")
	if s.legacyAppealChat(chat) {
		fileID, err := s.deps.Guard.MemberAppealFile(ctx, chat.TelegramChatID, appealID, evidence, index)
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
		s.downloadManagedAppealFile(w, ctx, s.deps.Config.QABotToken(), fileID)
		return
	}
	appeal, err := s.deps.ManagedGuard.Appeal(ctx, *chat, appealID)
	if errors.Is(err, sql.ErrNoRows) || err == nil && (appeal.Status == "draft" ||
		evidence >= len(appeal.Evidence) || index >= len(appeal.Evidence[evidence].Files)) {
		writeV1Error(w, 404, "APPEAL_FILE_NOT_FOUND", "附件不存在", nil)
		return
	}
	if err != nil {
		writeV1Error(w, 503, "APPEAL_FILE_UNAVAILABLE", "暂时无法读取附件", nil)
		return
	}
	attachment := appeal.Evidence[evidence].Files[index]
	if !attachment.Valid() {
		writeV1Error(w, 404, "APPEAL_FILE_NOT_FOUND", "附件不存在", nil)
		return
	}
	binding, err := s.managedAppealBot(ctx, chat.ID)
	if err != nil || binding.id != appeal.Bot {
		writeV1Error(w, 503, "APPEAL_FILE_UNAVAILABLE", "接收此附件的群组 Bot 当前不可用", nil)
		return
	}
	s.downloadManagedAppealFile(w, ctx, binding.token, attachment.File)
}

func (s *Server) downloadManagedAppealFile(w http.ResponseWriter, ctx context.Context, token, fileID string) {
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
	appealID := r.PathValue("appeal_id")
	if !s.legacyAppealChat(chat) {
		s.queueManagedAppeal(w, r, ctx, *chat, appealID, input)
		return
	}
	id, err := s.deps.Guard.QueueMemberAppealReview(ctx, chat.TelegramChatID, appealID, input)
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
	s.recordAudit(r, "guard.appeal.review", appealID, input.Action, true, "已提交申诉决定", 0)
	writeV1OK(w, http.StatusAccepted, guard.MemberAppealRequest{ID: id, Status: "pending"}, "")
}

func (s *Server) queueManagedAppeal(w http.ResponseWriter, r *http.Request, ctx context.Context, chat tenant.ManagedChat, appealID string, input guard.MemberAppealDecision) {
	tc, _ := tenant.RequireContext(ctx)
	actor, err := managedguard.LinkedTelegramActor(ctx, s.deps.DB.PlatformDB().Scoped(), tc.ActorID)
	if err != nil {
		writeV1Error(w, 503, "APPEAL_WORKER_UNAVAILABLE", "暂时无法读取关联的 Telegram 账号", nil)
		return
	}
	if actor <= 0 {
		writeV1Error(w, 403, "APPEAL_TELEGRAM_REQUIRED", "请先关联用于群组审核的 Telegram 账号", nil)
		return
	}
	appeal, err := s.deps.ManagedGuard.Appeal(ctx, chat, appealID)
	if errors.Is(err, sql.ErrNoRows) || err == nil && appeal.Status == "draft" {
		writeV1Error(w, 404, "APPEAL_NOT_FOUND", "申诉不存在", nil)
		return
	}
	if err != nil {
		writeV1Error(w, 503, "APPEAL_WORKER_UNAVAILABLE", "暂时无法读取申诉", nil)
		return
	}
	if actor == appeal.User {
		writeV1Error(w, 403, "APPEAL_REVIEW_FORBIDDEN", "不能审核自己的申诉", nil)
		return
	}
	binding, err := s.managedAppealBot(ctx, chat.ID)
	if err != nil {
		writeV1Error(w, 503, "APPEAL_WORKER_UNAVAILABLE", "负责此群组的 Bot 尚未就绪", nil)
		return
	}
	if !binding.appealUpdatesReady() {
		writeV1Error(w, 503, "APPEAL_BOT_NOT_READY", "负责此群组的 Bot 正在启用封禁状态更新，请稍后重试", nil)
		return
	}
	review, err := s.deps.ManagedGuard.QueueAppealReview(ctx, chat, appealID, actor, binding.id, input)
	switch {
	case errors.Is(err, managedguard.ErrAppealInput):
		writeV1Error(w, 400, "APPEAL_INVALID_DECISION", "审核决定无效。请填写处理结果和 1–1000 字的理由", nil)
	case errors.Is(err, managedguard.ErrAppealState):
		writeV1Error(w, 409, "APPEAL_DECISION_REJECTED", i18n.TLang(tc.Locale, "appeal.stale", nil), nil)
	case err != nil:
		writeV1Error(w, 503, "APPEAL_WORKER_UNAVAILABLE", "暂时无法提交审核结果", nil)
	default:
		s.recordAudit(r, "guard.appeal.review", appealID, input.Action, true, "已提交申诉决定", 0)
		writeV1OK(w, http.StatusAccepted, guard.MemberAppealRequest{ID: review.ID, Status: "pending"}, "")
	}
}

func (s *Server) managedGroupAppealRequest(w http.ResponseWriter, r *http.Request) {
	chat, ctx, ok := s.managedAppealGroup(w, r)
	if !ok {
		return
	}
	appealID, requestID := r.PathValue("appeal_id"), r.PathValue("request_id")
	var result *guard.MemberAppealRequest
	var err error
	if s.legacyAppealChat(chat) {
		result, err = s.deps.Guard.MemberAppealReviewStatus(ctx, chat.TelegramChatID, appealID, requestID)
	} else {
		receipt, lookupErr := s.deps.ManagedGuard.AppealReviewStatus(ctx, *chat, appealID, requestID)
		if lookupErr == nil {
			result = &receipt
		} else if !errors.Is(lookupErr, sql.ErrNoRows) {
			err = lookupErr
		}
	}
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
		result.Error = managedAppealResultMessage(tc.Locale, result.Error)
	}
	writeV1OK(w, 200, result, "")
}

func managedAppealResultMessage(locale, code string) string {
	switch code {
	case "ban_changed":
		code = "appeal.source_changed"
	case "bot_changed":
		return "群组绑定的 Bot 已变更，本次申诉已结束"
	case "bot_inactive":
		return "负责此群组的 Bot 已停用或无法认证"
	case "bot_updates_unavailable":
		return "负责此群组的 Bot 暂时无法接收封禁状态更新"
	case "bot_permission_revoked":
		return "负责此群组的 Bot 当前缺少所需的 Telegram 管理权限"
	case "permission_revoked":
		return "审核人的平台权限或 Telegram 群组权限已失效"
	case "telegram_ban_unavailable":
		return "Telegram 未能提供该成员的封禁状态"
	case "telegram_unban_failed":
		return "Telegram 未确认解封，请核对群组成员状态后重试"
	case "telegram_unban_unconfirmed":
		return "解封请求可能已生效，请先在 Telegram 核实该成员的状态"
	}
	if message := i18n.TLang(locale, code, nil); message != code {
		return message
	}
	return i18n.TLang(locale, "guard.operation_failed", nil)
}
