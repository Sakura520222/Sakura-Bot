// Copyright 2026 Sakura-Bot
// SPDX-License-Identifier: AGPL-3.0-or-later

package webapi

import (
	"context"
	"errors"
	"net/http"
	"regexp"

	"github.com/Sakura520222/Sakura-Bot/internal/platform/billing"
	"github.com/Sakura520222/Sakura-Bot/internal/platform/managedguard"
	"github.com/Sakura520222/Sakura-Bot/internal/platform/rbac"
	"github.com/Sakura520222/Sakura-Bot/internal/platform/tenant"
	tenantstore "github.com/Sakura520222/Sakura-Bot/internal/platform/tenant/store"
	"github.com/Sakura520222/Sakura-Bot/internal/platform/userbotpool"
)

var (
	deletedMemberScanID  = regexp.MustCompile(`^[0-9a-f]{32}$`)
	deletedMemberScanKey = regexp.MustCompile(`^[A-Za-z0-9_-]{16,128}$`)
)

func (s *Server) registerManagedDeletedMemberScans(mux *http.ServeMux, guardPath string) {
	path := guardPath + "/deleted-member-scans"
	mux.HandleFunc("GET "+path, s.managedDeletedMemberScans)
	mux.HandleFunc("POST "+path, s.managedDeletedMemberScans)
	scan := path + "/{scan_id}"
	mux.HandleFunc("GET "+scan, s.managedDeletedMemberScans)
	mux.HandleFunc("POST "+scan+"/cancel", s.managedDeletedMemberScans)
	mux.HandleFunc("GET "+scan+"/removal", s.managedDeletedMemberRemoval)
	mux.HandleFunc("POST "+scan+"/removal/prepare", s.prepareManagedDeletedMemberRemoval)
	mux.HandleFunc("POST "+scan+"/removal/confirm", s.confirmManagedDeletedMemberRemoval)
}

func (s *Server) managedDeletedMemberScope(w http.ResponseWriter, r *http.Request) (*tenant.ManagedChat, context.Context, int64) {
	w.Header().Set("Referrer-Policy", "no-referrer")
	chat, ok := s.guardAsset(w, r, rbac.PermGuardModerate)
	if !ok {
		return nil, nil, 0
	}
	tc, _ := tenant.RequireContext(r.Context())
	u, authenticated := UserFromContext(r.Context())
	if !authenticated || u.CSRFToken == "" || u.UserID != tc.ActorID || !tc.HasRole(tenant.RoleTenantOwner, tenant.RoleTenantAdmin) {
		writeDeletedMemberScanError(w, userbotpool.ErrIdentity)
		return nil, nil, 0
	}
	if !s.isRequestHTTPS(r) {
		writeV1Error(w, http.StatusForbidden, "HTTPS_REQUIRED", "UserBot 群组管理需要 HTTPS", nil)
		return nil, nil, 0
	}
	cfg := s.deps.Config
	if s.deps.HostedUserBots == nil || !cfg.HostedUserBotsEnabled() || !cfg.IsSaaSMode() || s.deps.DB == nil || s.deps.DB.DB == nil {
		writeV1Error(w, http.StatusServiceUnavailable, "DELETED_MEMBER_SCAN_DISABLED", "此部署暂未提供已销号成员扫描", nil)
		return nil, nil, 0
	}
	id := r.PathValue("scan_id")
	if id != "" && !deletedMemberScanID.MatchString(id) {
		writeDeletedMemberScanError(w, userbotpool.ErrInput)
		return nil, nil, 0
	}
	tc.CommunityID = chat.CommunityID
	ctx := tenant.WithContext(r.Context(), tc)
	actor, err := managedguard.LinkedTelegramActor(ctx, s.deps.DB.PlatformDB().Scoped(), tc.ActorID)
	if err != nil {
		writeDeletedMemberScanError(w, err)
		return nil, nil, 0
	}
	if actor <= 0 {
		writeDeletedMemberScanError(w, userbotpool.ErrIdentity)
		return nil, nil, 0
	}
	return chat, ctx, actor
}

func (s *Server) managedDeletedMemberScans(w http.ResponseWriter, r *http.Request) {
	chat, ctx, actor := s.managedDeletedMemberScope(w, r)
	if chat == nil {
		return
	}
	p := s.deps.HostedUserBots
	id := r.PathValue("scan_id")
	read := r.Method == http.MethodGet || r.Method == http.MethodHead
	switch {
	case read && id == "":
		scans, err := p.ListDeletedMemberScans(ctx, *chat)
		if err != nil {
			writeDeletedMemberScanError(w, err)
			return
		}
		items := make([]deletedMemberScanView, 0, len(scans))
		for _, scan := range scans {
			items = append(items, viewDeletedMemberScan(scan))
		}
		writeV1OK(w, http.StatusOK, map[string]any{"items": items}, "")
	case read:
		scan, err := p.GetDeletedMemberScan(ctx, *chat, id)
		if err != nil {
			writeDeletedMemberScanError(w, err)
			return
		}
		writeV1OK(w, http.StatusOK, viewDeletedMemberScan(scan), "")
	case r.Method == http.MethodPost && id != "":
		if err := p.CancelDeletedMemberScan(ctx, *chat, id); err != nil {
			writeDeletedMemberScanError(w, err)
			return
		}
		s.recordAudit(r.WithContext(ctx), "guard.deleted_members.scan.cancel", id, chat.ID, true, "已取消已销号成员扫描", 0)
		writeV1OK(w, http.StatusOK, map[string]bool{"cancelled": true}, "")
	case r.Method == http.MethodPost:
		s.startManagedDeletedMemberScan(w, r.WithContext(ctx), *chat, actor)
	}
}

func (s *Server) startManagedDeletedMemberScan(w http.ResponseWriter, r *http.Request, chat tenant.ManagedChat, actor int64) {
	var input struct {
		Account string `json:"account_id"`
		Consent bool   `json:"consent"`
	}
	keys := r.Header.Values("Idempotency-Key")
	if len(keys) != 1 || !deletedMemberScanKey.MatchString(keys[0]) {
		writeV1Error(w, http.StatusBadRequest, "IDEMPOTENCY_KEY_REQUIRED", "请提供有效的请求幂等键", nil)
		return
	}
	if err := readJSONStrict(r, &input, 1024); err != nil || !input.Consent || !deletedMemberScanID.MatchString(input.Account) {
		writeDeletedMemberScanError(w, userbotpool.ErrInput)
		return
	}
	ctx := r.Context()
	if !s.checkManagedDeletedMemberRights(ctx, w, chat, actor, false) {
		return
	}
	scan, err := s.deps.HostedUserBots.StartDeletedMemberScan(ctx, chat, input.Account, keys[0])
	if err != nil {
		writeDeletedMemberScanError(w, err)
		return
	}
	s.recordAudit(r, "guard.deleted_members.scan.start", scan.ID, chat.ID, true, "已授权扫描已销号成员", 0)
	writeV1OK(w, http.StatusAccepted, viewDeletedMemberScan(scan), "")
}

func (s *Server) checkManagedDeletedMemberRights(ctx context.Context, w http.ResponseWriter, chat tenant.ManagedChat, actor int64, requireRestriction bool) bool {
	botID, _, token, err := s.managedChatBot(ctx, chat.ID)
	if err != nil || s.deps.DirectBotAPI == nil || botID <= 0 || token == "" {
		writeV1Error(w, http.StatusServiceUnavailable, "DELETED_MEMBER_SCAN_UNAVAILABLE", "群组 Bot 暂时不可用", nil)
		return false
	}
	verifier := directBotBindVerifier{api: s.deps.DirectBotAPI, token: token, botID: botID}
	self, err := verifier.botMembership(ctx, chat.TelegramChatID)
	if err != nil && !errors.Is(err, tenantstore.ErrBotNotReady) {
		writeV1Error(w, http.StatusBadGateway, "TELEGRAM_PERMISSIONS_UNAVAILABLE", "暂时无法校验 Telegram 群组权限", nil)
		return false
	}
	botStatus := mapTelegramMemberStatus(self)
	if requireRestriction {
		var verifiedBot bool
		if self != nil {
			profile := activeMemberProfile(self)
			verifiedBot = profile != nil && profile.ID == botID && profile.IsBot
		}
		if !verifiedBot || !botStatus.IsAdmin() || !botStatus.CanRestrictMembers {
			writeV1Error(w, http.StatusConflict, "MEMBER_BOT_RESTRICT_REQUIRED", "群组 Bot 需要封禁成员权限", nil)
			return false
		}
	}
	if !botStatus.IsAdmin() {
		writeV1Error(w, http.StatusConflict, "MEMBER_BOT_ADMIN_REQUIRED", "请先将群组 Bot 设为管理员", nil)
		return false
	}
	member, err := s.deps.DirectBotAPI.GetChatMember(ctx, token, chat.TelegramChatID, actor)
	if err != nil || member == nil {
		writeV1Error(w, http.StatusBadGateway, "TELEGRAM_PERMISSIONS_UNAVAILABLE", "暂时无法校验 Telegram 群组权限", nil)
		return false
	}
	profile := activeMemberProfile(member)
	actorStatus := mapTelegramMemberStatus(member)
	verified := profile != nil && profile.ID == actor && !profile.IsBot
	if requireRestriction && (!verified || !actorStatus.IsAdmin() || !actorStatus.CanRestrictMembers) {
		writeV1Error(w, http.StatusForbidden, "TELEGRAM_RESTRICT_REQUIRED", "关联的 Telegram 账号需要此群的封禁成员权限", nil)
		return false
	}
	if !verified || !actorStatus.CanModerate() {
		writeV1Error(w, http.StatusForbidden, "TELEGRAM_ADMIN_REQUIRED", "关联的 Telegram 账号需要此群的管理权限", nil)
		return false
	}
	return true
}

type deletedMemberScanView struct {
	ID        string `json:"id"`
	Account   string `json:"account_id"`
	Asset     string `json:"managed_chat_id"`
	Community string `json:"community_id"`
	State     string `json:"state"`
	Error     string `json:"last_error,omitempty"`
	Seen      int    `json:"seen_count"`
	Found     int    `json:"found_count"`
	CreatedMS int64  `json:"created_ms"`
	UpdatedMS int64  `json:"updated_ms"`
}

func viewDeletedMemberScan(scan userbotpool.DeletedMemberScan) deletedMemberScanView {
	view := deletedMemberScanView{
		ID: scan.ID, Account: scan.Account, Asset: scan.Asset, Community: scan.Community,
		Seen: scan.Seen, Found: scan.Found, CreatedMS: scan.CreatedMS, UpdatedMS: scan.UpdatedMS,
	}
	switch scan.State {
	case "queued", "completed", "cancelled", "failed":
		view.State = scan.State
	default:
		view.State = "unknown"
	}
	switch scan.Error {
	case "", "authorization_changed", "scan_limit", "telegram_unavailable", "channel_access_denied", "flood_wait", "reauth_required", "identity_mismatch", "plan_limit":
		view.Error = scan.Error
	default:
		view.Error = "telegram_unavailable"
	}
	return view
}

func writeDeletedMemberScanError(w http.ResponseWriter, err error) {
	switch {
	case errors.Is(err, userbotpool.ErrInput):
		writeV1Error(w, http.StatusBadRequest, "INVALID_DELETED_MEMBER_SCAN", "请选择托管账号并确认本次扫描", nil)
	case errors.Is(err, userbotpool.ErrIdentity):
		writeV1Error(w, http.StatusForbidden, "TELEGRAM_IDENTITY_REQUIRED", "请使用关联本人 Telegram 账号的租户管理员会话", nil)
	case errors.Is(err, userbotpool.ErrNotFound):
		writeV1Error(w, http.StatusNotFound, "DELETED_MEMBER_SCAN_NOT_FOUND", "扫描记录或托管账号不存在", nil)
	case errors.Is(err, userbotpool.ErrConflict):
		writeV1Error(w, http.StatusConflict, "DELETED_MEMBER_SCAN_CONFLICT", "账号或扫描状态已变更，请刷新后查看", nil)
	case errors.Is(err, billing.ErrEntitlementExceeded), errors.Is(err, billing.ErrSubscriptionReadOnly):
		writeV1Error(w, http.StatusConflict, "USERBOT_PLAN_LIMIT", "当前套餐无法发起托管账号扫描", nil)
	default:
		writeV1Error(w, http.StatusServiceUnavailable, "DELETED_MEMBER_SCAN_UNAVAILABLE", "已销号成员扫描暂时不可用", nil)
	}
}
