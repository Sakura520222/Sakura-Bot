// Copyright 2026 Sakura-Bot
// SPDX-License-Identifier: AGPL-3.0-or-later

package webapi

import (
	"errors"
	"net/http"
	"regexp"

	"github.com/Sakura520222/Sakura-Bot/internal/platform/billing"
	"github.com/Sakura520222/Sakura-Bot/internal/platform/userbotpool"
)

var deletedMemberRemovalTicket = regexp.MustCompile(`^[A-Za-z0-9_-]{43}$`)

func (s *Server) managedDeletedMemberRemoval(w http.ResponseWriter, r *http.Request) {
	chat, ctx, _ := s.managedDeletedMemberScope(w, r)
	if chat == nil {
		return
	}
	result, err := s.deps.HostedUserBots.GetDeletedMemberRemoval(ctx, *chat, r.PathValue("scan_id"))
	if err != nil {
		writeDeletedMemberRemovalError(w, err)
		return
	}
	writeV1OK(w, http.StatusOK, viewDeletedMemberRemoval(result), "")
}

func (s *Server) prepareManagedDeletedMemberRemoval(w http.ResponseWriter, r *http.Request) {
	chat, ctx, actor := s.managedDeletedMemberScope(w, r)
	if chat == nil || !s.checkManagedDeletedMemberRights(ctx, w, *chat, actor, true) {
		return
	}
	preview, err := s.deps.HostedUserBots.PrepareDeletedMemberRemoval(ctx, *chat, r.PathValue("scan_id"))
	if err != nil {
		writeDeletedMemberRemovalError(w, err)
		return
	}
	writeV1OK(w, http.StatusOK, struct {
		Ticket    string `json:"ticket"`
		Count     int    `json:"count"`
		ExpiresMS int64  `json:"expires_ms"`
	}{preview.Ticket, preview.Count, preview.ExpiresMS}, "")
}

func (s *Server) confirmManagedDeletedMemberRemoval(w http.ResponseWriter, r *http.Request) {
	chat, ctx, actor := s.managedDeletedMemberScope(w, r)
	if chat == nil {
		return
	}
	var input struct {
		Ticket  string `json:"ticket"`
		Confirm bool   `json:"confirm"`
	}
	if err := readJSONStrict(r, &input, 1024); err != nil || !input.Confirm || !deletedMemberRemovalTicket.MatchString(input.Ticket) {
		writeDeletedMemberRemovalError(w, userbotpool.ErrInput)
		return
	}
	if !s.checkManagedDeletedMemberRights(ctx, w, *chat, actor, true) {
		return
	}
	result, err := s.deps.HostedUserBots.ConfirmDeletedMemberRemoval(ctx, *chat, r.PathValue("scan_id"), input.Ticket)
	if err != nil {
		writeDeletedMemberRemovalError(w, err)
		return
	}
	s.recordAudit(r.WithContext(ctx), "guard.deleted_members.removal.confirm", result.ScanID, chat.ID, true, "已确认清理已销号成员", 0)
	writeV1OK(w, http.StatusAccepted, viewDeletedMemberRemoval(result), "")
}

type deletedMemberRemovalView struct {
	ScanID    string `json:"scan_id"`
	State     string `json:"state"`
	Total     int    `json:"total_count"`
	Removed   int    `json:"removed_count"`
	Skipped   int    `json:"skipped_count"`
	Review    int    `json:"review_count"`
	CreatedMS int64  `json:"created_ms"`
	UpdatedMS int64  `json:"updated_ms"`
}

func viewDeletedMemberRemoval(result userbotpool.DeletedMemberRemoval) deletedMemberRemovalView {
	view := deletedMemberRemovalView{
		ScanID: result.ScanID, Total: result.Total, Removed: result.Removed, Skipped: result.Skipped,
		Review: result.Review, CreatedMS: result.CreatedMS, UpdatedMS: result.UpdatedMS,
	}
	switch result.State {
	case "queued", "completed", "review", "failed":
		view.State = result.State
	default:
		view.State = "unknown"
	}
	return view
}

func writeDeletedMemberRemovalError(w http.ResponseWriter, err error) {
	switch {
	case errors.Is(err, userbotpool.ErrInput):
		writeV1Error(w, http.StatusBadRequest, "INVALID_DELETED_MEMBER_REMOVAL", "请获取本次清理的确认凭据并明确确认", nil)
	case errors.Is(err, userbotpool.ErrIdentity):
		writeDeletedMemberScanError(w, err)
	case errors.Is(err, userbotpool.ErrNotFound):
		writeV1Error(w, http.StatusNotFound, "DELETED_MEMBER_REMOVAL_NOT_FOUND", "清理或扫描记录不存在", nil)
	case errors.Is(err, userbotpool.ErrConflict):
		writeV1Error(w, http.StatusConflict, "DELETED_MEMBER_REMOVAL_CONFLICT", "扫描状态已变更或确认凭据已失效，请刷新后重新确认", nil)
	case errors.Is(err, billing.ErrEntitlementExceeded), errors.Is(err, billing.ErrSubscriptionReadOnly):
		writeV1Error(w, http.StatusConflict, "USERBOT_PLAN_LIMIT", "当前套餐无法发起托管账号清理", nil)
	default:
		writeV1Error(w, http.StatusServiceUnavailable, "DELETED_MEMBER_REMOVAL_UNAVAILABLE", "已销号成员清理暂时不可用", nil)
	}
}
