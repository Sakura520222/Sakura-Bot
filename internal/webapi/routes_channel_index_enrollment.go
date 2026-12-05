// Copyright 2026 Sakura-Bot
// SPDX-License-Identifier: AGPL-3.0-or-later
package webapi

import (
	"context"
	"crypto/subtle"
	"errors"
	"net/http"
	"time"

	"github.com/Sakura520222/Sakura-Bot/internal/platform/channelindex"
	"github.com/Sakura520222/Sakura-Bot/internal/platform/rbac"
	"github.com/Sakura520222/Sakura-Bot/internal/platform/tenant"
	tenantstore "github.com/Sakura520222/Sakura-Bot/internal/platform/tenant/store"
	"github.com/Sakura520222/Sakura-Bot/internal/tg"
	"github.com/go-telegram/bot/models"
)

func indexTelegramFailure(err error) error {
	var upstream *tg.BotAPIError
	if errors.Is(err, tenantstore.ErrBotNotReady) || errors.As(err, &upstream) && (upstream.ErrorCode == 400 || upstream.ErrorCode == 403) {
		return channelindex.ErrTelegram
	}
	return channelindex.ErrUnavailable
}

// Use the original main Bot credential only. A managed asset can have been
// bound with a custom Bot, which provides no evidence about the main Bot.
func (s *Server) verifyIndexMain(ctx context.Context, channel, owner int64) (channelindex.MainProof, error) {
	var empty channelindex.MainProof
	token := s.botToken()
	bot, ok := tg.BotIDFromToken(token)
	if !ok || s.deps.DirectBotAPI == nil {
		return empty, channelindex.ErrUnavailable
	}
	if channel >= 0 || owner <= 0 {
		return empty, channelindex.ErrTelegram
	}
	ctx, done := context.WithTimeout(ctx, 12*time.Second)
	defer done()
	v := directBotBindVerifier{api: s.deps.DirectBotAPI, token: token, botID: bot}
	m, e := v.botMembership(ctx, channel)
	if e != nil {
		return empty, indexTelegramFailure(e)
	}
	if m == nil || !(m.Type == models.ChatMemberTypeAdministrator && m.Administrator != nil && m.Administrator.User.ID == bot && m.Administrator.User.IsBot || m.Type == models.ChatMemberTypeOwner && m.Owner != nil && m.Owner.User != nil && m.Owner.User.ID == bot && m.Owner.User.IsBot) {
		return empty, channelindex.ErrTelegram
	}
	info, e := s.deps.DirectBotAPI.GetChat(ctx, token, channel)
	if e != nil {
		return empty, indexTelegramFailure(e)
	}
	if info == nil || info.ID != channel || info.Type != models.ChatTypeChannel || info.HasProtectedContent {
		return empty, channelindex.ErrTelegram
	}
	creator, e := s.deps.DirectBotAPI.GetChatMember(ctx, token, channel, owner)
	if e != nil {
		return empty, indexTelegramFailure(e)
	}
	if creator == nil || creator.Type != models.ChatMemberTypeOwner || creator.Owner == nil || creator.Owner.User == nil || creator.Owner.User.IsBot || creator.Owner.User.ID != owner {
		return empty, channelindex.ErrTelegram
	}
	name := info.Username
	if name == "" && len(info.ActiveUsernames) > 0 {
		name = info.ActiveUsernames[0]
	}
	return channelindex.MainProof{ChatID: channel, MainBotID: bot, CreatorTelegramID: owner, PublicUsername: name}, nil
}

func (s *Server) registerChannelIndexEnrollment(mux *http.ServeMux) {
	const base = "/api/v1/communities/{community_id}/managed-chats/{asset_id}/channel-index"
	mux.HandleFunc("GET "+base, s.indexEnrollment)
	mux.HandleFunc("PUT "+base, s.indexEnrollment)
	mux.HandleFunc("DELETE "+base, s.indexEnrollment)
	mux.HandleFunc("PUT "+base+"/public-consent", s.indexPublicConsent)
}

func (s *Server) indexManager(w http.ResponseWriter, r *http.Request) bool {
	w.Header().Set("Cache-Control", "private, no-store")
	user, ok := UserFromContext(r.Context())
	tc, e := tenant.RequireContext(r.Context())
	if !ok || e != nil || tc.ActorID != user.UserID || user.CSRFToken == "" || extractSessionCookie(r) == "" {
		indexError(w, channelindex.ErrForbidden)
		return false
	}
	if r.Method != "GET" && subtle.ConstantTimeCompare([]byte(r.Header.Get("X-CSRF-Token")), []byte(user.CSRFToken)) != 1 {
		writeV1Error(w, 403, "CSRF_TOKEN_REQUIRED", "需要当前会话的 CSRF 校验", nil)
		return false
	}
	if rbac.Authorize(s.rbacSubjectForCommunity(r, r.PathValue("community_id")), rbac.PermChatBind, rbac.Resource{TenantID: tc.TenantID, CommunityID: r.PathValue("community_id")}) != nil {
		indexError(w, channelindex.ErrForbidden)
		return false
	}
	if s.deps.ChannelIndex == nil {
		indexError(w, channelindex.ErrUnavailable)
		return false
	}
	return true
}
func indexError(w http.ResponseWriter, e error) {
	switch {
	case errors.Is(e, channelindex.ErrInvalid):
		writeV1Error(w, 400, "INVALID_CHANNEL_INDEX_REQUEST", "请核对版本和明确授权", nil)
	case errors.Is(e, channelindex.ErrMissing):
		writeV1Error(w, 404, "CHANNEL_INDEX_ASSET_NOT_FOUND", "此社区没有该受管频道", nil)
	case errors.Is(e, channelindex.ErrForbidden):
		writeV1Error(w, 403, "CHANNEL_INDEX_FORBIDDEN", "需要此社区的管理权限；启用授权还需关联频道所有者的 Telegram 账号", nil)
	case errors.Is(e, channelindex.ErrTelegram):
		writeV1Error(w, 403, "CHANNEL_INDEX_TELEGRAM_DENIED", "请核对频道所有者、主 Bot 管理员及频道的保护与公开状态", nil)
	case errors.Is(e, channelindex.ErrConflict), errors.Is(e, channelindex.ErrInactive):
		writeV1Error(w, 409, "CHANNEL_INDEX_CHANGED", "频道绑定或索引授权已变更", nil)
	default:
		writeV1Error(w, 503, "CHANNEL_INDEX_UNAVAILABLE", "暂时无法核验或保存频道索引授权", nil)
	}
}
func (s *Server) indexEnrollment(w http.ResponseWriter, r *http.Request) {
	if !s.indexManager(w, r) {
		return
	}
	store, cid, id := s.deps.ChannelIndex, r.PathValue("community_id"), r.PathValue("asset_id")
	var v channelindex.Enrollment
	var e error
	switch r.Method {
	case "GET":
		v, e = store.Get(r.Context(), cid, id)
	case "PUT":
		var b struct {
			Revision *int64 `json:"revision"`
			Consent  bool   `json:"consent"`
		}
		if readJSONStrict(r, &b, 1024) != nil || b.Revision == nil || !b.Consent {
			indexError(w, channelindex.ErrInvalid)
			return
		}
		bot, _ := tg.BotIDFromToken(s.botToken())
		v, e = store.Enable(r.Context(), cid, id, *b.Revision, bot, s.verifyIndexMain)
	case "DELETE":
		var b struct {
			Revision *int64 `json:"revision"`
		}
		if readJSONStrict(r, &b, 1024) != nil || b.Revision == nil {
			indexError(w, channelindex.ErrInvalid)
			return
		}
		v, e = store.Disable(r.Context(), cid, id, *b.Revision)
	}
	if e != nil {
		indexError(w, e)
		return
	}
	writeV1OK(w, 200, v, "")
}
func (s *Server) indexPublicConsent(w http.ResponseWriter, r *http.Request) {
	if !s.indexManager(w, r) {
		return
	}
	var b struct {
		Revision *int64 `json:"revision"`
		Enabled  *bool  `json:"enabled"`
		Consent  bool   `json:"consent"`
	}
	if readJSONStrict(r, &b, 1024) != nil || b.Revision == nil || b.Enabled == nil || *b.Enabled && !b.Consent {
		indexError(w, channelindex.ErrInvalid)
		return
	}
	bot, _ := tg.BotIDFromToken(s.botToken())
	v, e := s.deps.ChannelIndex.SetPublic(r.Context(), r.PathValue("community_id"), r.PathValue("asset_id"), *b.Revision, bot, *b.Enabled, s.verifyIndexMain)
	if e != nil {
		indexError(w, e)
		return
	}
	writeV1OK(w, 200, v, "")
}
