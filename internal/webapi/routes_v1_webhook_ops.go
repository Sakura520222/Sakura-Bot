// Copyright 2026 Sakura-Bot
// SPDX-License-Identifier: AGPL-3.0-or-later

package webapi

import (
	"github.com/Sakura520222/Sakura-Bot/internal/platform/rbac"
	"net/http"
	"strconv"
)

func (s *Server) authorizeWebhookOps(w http.ResponseWriter, r *http.Request) bool {
	w.Header().Set("Cache-Control", "no-store")
	if err := rbac.Authorize(s.rbacSubject(r), rbac.PermPlatformAdmin, rbac.Resource{}); err != nil {
		writeV1Error(w, http.StatusForbidden, "PLATFORM_ADMIN_REQUIRED", "队列运维需要平台所有者权限", nil)
		return false
	}
	if q := s.deps.WebhookQueue; q == nil || q.AccountID() != r.PathValue("account_id") {
		writeV1Error(w, http.StatusNotFound, "WEBHOOK_QUEUE_UNAVAILABLE", "本实例未启用该 Bot 的 Webhook 队列", nil)
		return false
	}
	return true
}
func (s *Server) handleWebhookQueue(w http.ResponseWriter, r *http.Request) {
	if !s.authorizeWebhookOps(w, r) {
		return
	}
	q := s.deps.WebhookQueue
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
	ok, err := s.deps.WebhookQueue.RetryFailed(r.Context(), id)
	if err != nil {
		writeV1Error(w, 503, "WEBHOOK_QUEUE_WRITE_FAILED", "重新入队失败", nil)
		return
	}
	if !ok {
		writeV1Error(w, 409, "WEBHOOK_REPLAY_UNAVAILABLE", "此任务已处理、已过期或不支持安全重试", nil)
		return
	}
	s.recordAudit(r, "telegram.webhook.retry", r.PathValue("account_id"), "update_id="+strconv.FormatInt(id, 10), true, "重新投递失败任务", 0)
	writeV1OK(w, 200, map[string]bool{"queued": true}, "")
}
