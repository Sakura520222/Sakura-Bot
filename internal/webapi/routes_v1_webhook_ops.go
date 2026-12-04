// Copyright 2026 Sakura-Bot
// SPDX-License-Identifier: AGPL-3.0-or-later

package webapi

import (
	"context"
	"net/http"
	"strconv"
	"time"

	"github.com/Sakura520222/Sakura-Bot/internal/platform/rbac"
	"github.com/Sakura520222/Sakura-Bot/internal/telegram/botapi"
	"github.com/Sakura520222/Sakura-Bot/internal/telegram/originalwebhook"
	"github.com/Sakura520222/Sakura-Bot/internal/tg"
)

func (s *Server) webhookQueue(account string) botapi.QueueOperations {
	if account == "assistant" && s.deps.HostedAssistant != nil {
		return s.deps.HostedAssistant
	}
	if q := s.deps.WebhookQueue; q != nil && (q.AccountID() == account || (account == "main" && q.AccountID() == "main-native")) {
		return q
	}
	return nil
}
func (s *Server) authorizeTelegramOps(w http.ResponseWriter, r *http.Request) bool {
	w.Header().Set("Cache-Control", "no-store")
	if err := rbac.Authorize(s.rbacSubject(r), rbac.PermPlatformAdmin, rbac.Resource{}); err != nil {
		writeV1Error(w, http.StatusForbidden, "PLATFORM_ADMIN_REQUIRED", "队列运维需要平台所有者权限", nil)
		return false
	}
	return true
}
func (s *Server) authorizeWebhookOps(w http.ResponseWriter, r *http.Request) bool {
	if !s.authorizeTelegramOps(w, r) {
		return false
	}
	if s.webhookQueue(r.PathValue("account_id")) == nil {
		writeV1Error(w, http.StatusNotFound, "WEBHOOK_QUEUE_UNAVAILABLE", "本实例未启用该 Bot 的 Webhook 队列", nil)
		return false
	}
	return true
}
func (s *Server) handleMainTransportStatus(w http.ResponseWriter, r *http.Request) {
	if !s.authorizeTelegramOps(w, r) {
		return
	}
	if !s.deps.Config.InPlaceSaaS() {
		writeV1OK(w, http.StatusOK, originalwebhook.HandoverStatus{Mode: "unknown", Reason: "native_inactive"}, "")
		return
	}
	token := s.botToken()
	bot, ok := tg.BotIDFromToken(token)
	if !ok || s.deps.DB == nil || s.deps.DB.DB == nil || s.deps.DirectBotAPI == nil {
		writeV1Error(w, http.StatusServiceUnavailable, "MAIN_TRANSPORT_UNAVAILABLE", "主 Bot 接收状态暂时不可用", nil)
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), 4*time.Second)
	defer cancel()
	queue := originalwebhook.New(s.deps.DB.PlatformDB(), bot, nil, originalwebhook.Policy{})
	status, err := queue.ReadHandoverStatus(ctx, func(ctx context.Context) (originalwebhook.RemoteReceiver, error) {
		return originalwebhook.QueryReceiver(ctx, s.deps.DirectBotAPI, token)
	})
	if err != nil {
		writeV1Error(w, http.StatusServiceUnavailable, "MAIN_TRANSPORT_UNAVAILABLE", "主 Bot 接收状态暂时不可用", nil)
		return
	}
	writeV1OK(w, http.StatusOK, status, "")
}
func (s *Server) handleWebhookQueue(w http.ResponseWriter, r *http.Request) {
	if !s.authorizeWebhookOps(w, r) {
		return
	}
	q := s.webhookQueue(r.PathValue("account_id"))
	counts, err := q.Counts(r.Context())
	if err != nil {
		writeV1Error(w, 503, "WEBHOOK_QUEUE_READ_FAILED", "队列状态暂时不可用", nil)
		return
	}
	items, err := q.RecentIssues(r.Context())
	if err != nil {
		writeV1Error(w, 503, "WEBHOOK_QUEUE_READ_FAILED", "队列状态暂时不可用", nil)
		return
	}
	writeV1OK(w, 200, map[string]any{"account_id": q.AccountID(), "counts": counts, "issues": items}, "")
}
func (s *Server) handleWebhookRetry(w http.ResponseWriter, r *http.Request) {
	if !s.authorizeWebhookOps(w, r) {
		return
	}
	id, err := strconv.ParseInt(r.PathValue("update_id"), 10, 64)
	if err != nil || id <= 0 {
		writeV1Error(w, 400, "INVALID_UPDATE_ID", "无效的 Telegram 更新编号", nil)
		return
	}
	q := s.webhookQueue(r.PathValue("account_id"))
	isSaaS := s.deployMode() == deployModeSaaS
	var ok bool
	if isSaaS {
		ok, err = q.RetryFailedAudited(r.Context(), id, s.rbacSubject(r).UserID)
	} else {
		ok, err = q.RetryFailed(r.Context(), id)
	}
	if err != nil {
		writeV1Error(w, 503, "WEBHOOK_QUEUE_WRITE_FAILED", "重新入队失败", nil)
		return
	}
	if !ok {
		writeV1Error(w, 409, "WEBHOOK_REPLAY_UNAVAILABLE", "此任务已处理、已过期或不支持安全重试", nil)
		return
	}
	if !isSaaS {
		s.recordAudit(r, "telegram.webhook.retry", r.PathValue("account_id"), "update_id="+strconv.FormatInt(id, 10), true, "重新投递失败任务", 0)
	}
	writeV1OK(w, 200, map[string]bool{"queued": true}, "")
}
