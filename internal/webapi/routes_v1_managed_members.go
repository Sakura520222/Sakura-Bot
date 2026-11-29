// Copyright 2026 Sakura-Bot
// SPDX-License-Identifier: AGPL-3.0-or-later

package webapi

import (
	"errors"
	"net/http"
	"strconv"
	"strings"
	"unicode/utf8"

	"github.com/Sakura520222/Sakura-Bot/internal/mtproto"
	"github.com/Sakura520222/Sakura-Bot/internal/platform/rbac"
	"github.com/Sakura520222/Sakura-Bot/internal/platform/tenant"
	tenantstore "github.com/Sakura520222/Sakura-Bot/internal/platform/tenant/store"
	"github.com/go-telegram/bot/models"
)

type managedMemberView struct {
	ID       string `json:"id"`
	Status   string `json:"status"`
	Name     string `json:"name,omitempty"`
	Username string `json:"username,omitempty"`
}

func (s *Server) searchManagedGroupMembers(w http.ResponseWriter, r *http.Request) {
	chat, ok := s.guardAsset(w, r, rbac.PermGuardModerate)
	if !ok {
		return
	}
	query := strings.TrimSpace(r.URL.Query().Get("query"))
	if strings.TrimSpace(strings.TrimPrefix(query, "@")) == "" || utf8.RuneCountInString(query) > 128 {
		writeV1Error(w, http.StatusBadRequest, "INVALID_MEMBER_SEARCH", "请输入用户名或昵称", nil)
		return
	}
	tc, _ := tenant.RequireContext(r.Context())
	user, _ := UserFromContext(r.Context())
	// The established local connection only serves its own tenant.
	var client *mtproto.Client
	if tc.TenantID == tenant.DefaultTenantID && s.canAccessLegacyAdminAPI(user, tc) {
		if s.deps.UserBot != nil {
			client = s.deps.UserBot.Client()
		}
		if client == nil || !client.IsConnected() {
			client = s.deps.BotClient
		}
	}
	if client == nil || !client.IsConnected() {
		writeV1Error(w, http.StatusConflict, "MEMBER_SEARCH_CONNECTION_REQUIRED", "用户名和昵称搜索需要群组的 MTProto 连接", nil)
		return
	}
	rows, err := mtproto.NewGuardActions(client).SearchGroupMembers(r.Context(), chat.TelegramChatID, query)
	if err != nil {
		writeV1Error(w, http.StatusBadGateway, "MEMBER_LOOKUP_FAILED", "暂时无法读取这个群的成员", nil)
		return
	}
	items := make([]managedMemberView, 0, len(rows))
	for _, row := range rows {
		items = append(items, managedMemberView{ID: strconv.FormatInt(row.ID, 10), Name: row.Name, Username: row.Username, Status: row.Status})
	}
	writeV1OK(w, http.StatusOK, map[string]any{"items": items}, "")
}

func (s *Server) managedGroupMember(w http.ResponseWriter, r *http.Request) {
	chat, ok := s.guardAsset(w, r, rbac.PermGuardModerate)
	if !ok {
		return
	}
	id, err := strconv.ParseInt(r.PathValue("user"), 10, 64)
	if err != nil || id <= 0 {
		writeV1Error(w, http.StatusBadRequest, "INVALID_MEMBER_ID", "请输入有效的 Telegram 用户 ID", nil)
		return
	}
	ctx := r.Context()
	botID, _, token, err := s.managedChatBot(ctx, chat.ID)
	if err != nil || s.deps.DirectBotAPI == nil || botID <= 0 {
		writeV1Error(w, http.StatusServiceUnavailable, "MEMBER_LOOKUP_UNAVAILABLE", "群组 Bot 暂时不可用", nil)
		return
	}
	verifier := directBotBindVerifier{api: s.deps.DirectBotAPI, token: token, botID: botID}
	self, err := verifier.botMembership(ctx, chat.TelegramChatID)
	switch {
	case errors.Is(err, tenantstore.ErrBotNotReady), err == nil && !mapTelegramMemberStatus(self).IsAdmin():
		writeV1Error(w, http.StatusConflict, "MEMBER_BOT_ADMIN_REQUIRED", "请先将群组 Bot 设为管理员", nil)
		return
	case err != nil:
		writeV1Error(w, http.StatusBadGateway, "MEMBER_LOOKUP_FAILED", "暂时无法查询群成员", nil)
		return
	}
	member, err := s.deps.DirectBotAPI.GetChatMember(ctx, token, chat.TelegramChatID, id)
	if err != nil || member == nil {
		writeV1Error(w, http.StatusBadGateway, "MEMBER_LOOKUP_FAILED", "暂时无法查询群成员", nil)
		return
	}
	view := managedMemberView{ID: strconv.FormatInt(id, 10), Status: string(member.Type)}
	if user := activeMemberProfile(member); user != nil && user.ID == id {
		view.Name = strings.TrimSpace(user.FirstName + " " + user.LastName)
		view.Username = user.Username
	}
	writeV1OK(w, http.StatusOK, view, "")
}

// Telegram can return a user object for accounts outside the group. Expose
// profile details only for current members of the requested group.
func activeMemberProfile(member *models.ChatMember) *models.User {
	switch member.Type {
	case models.ChatMemberTypeOwner:
		if member.Owner != nil {
			return member.Owner.User
		}
	case models.ChatMemberTypeAdministrator:
		if member.Administrator != nil {
			return &member.Administrator.User
		}
	case models.ChatMemberTypeMember:
		if member.Member != nil {
			return member.Member.User
		}
	case models.ChatMemberTypeRestricted:
		if member.Restricted != nil && member.Restricted.IsMember {
			return member.Restricted.User
		}
	}
	return nil
}
