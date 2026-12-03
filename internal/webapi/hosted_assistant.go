// Copyright 2026 Sakura-Bot
// SPDX-License-Identifier: AGPL-3.0-or-later
package webapi

import (
	"context"
	"errors"
	"net/http"
	"strconv"
	"strings"

	"github.com/Sakura520222/Sakura-Bot/internal/i18n"
	"github.com/Sakura520222/Sakura-Bot/internal/infrastructure/database"
	"github.com/Sakura520222/Sakura-Bot/internal/platform/billing"
	"github.com/Sakura520222/Sakura-Bot/internal/platform/knowledgearchive"
	"github.com/Sakura520222/Sakura-Bot/internal/platform/tenant"
	tenantstore "github.com/Sakura520222/Sakura-Bot/internal/platform/tenant/store"
	"github.com/Sakura520222/Sakura-Bot/internal/telegram/botingress"
	"github.com/Sakura520222/Sakura-Bot/internal/tg"
	"github.com/go-telegram/bot/models"
)

// A grant only exposes the main Bot's currently authorized source. The
// dedicated assistant never impersonates the main Bot or fetches private posts.
func (s *Server) CheckTelegramSource(ctx context.Context, chatID int64) error {
	api := s.deps.DirectBotAPI
	token := s.botToken()
	id, ok := tg.BotIDFromToken(token)
	if api == nil || !ok {
		return botingress.ErrAssistantGrant
	}
	chat, err := api.GetChat(ctx, token, chatID)
	if err != nil {
		return err
	}
	if chat == nil || chat.ID != chatID || chat.Type != models.ChatTypeChannel || chat.HasProtectedContent {
		return botingress.ErrAssistantGrant
	}
	m, err := api.GetChatMember(ctx, token, chatID, id)
	if err != nil {
		return err
	}
	if m != nil && ((m.Type == models.ChatMemberTypeOwner && m.Owner != nil && m.Owner.User != nil && m.Owner.User.ID == id) || (m.Type == models.ChatMemberTypeAdministrator && m.Administrator != nil && m.Administrator.User.ID == id)) {
		return nil
	}
	return botingress.ErrAssistantGrant
}

func (s *Server) AnswerTelegram(ctx context.Context, g botingress.AssistantGrant, operation, prompt, key string, verify func(context.Context) error, save botingress.AssistantReplyCheckpoint) error {
	if save == nil {
		return billing.ErrInferenceConfig
	}
	ctx = knowledgearchive.ForTelegram(ctx)
	tc, err := tenant.RequireContext(ctx)
	if err != nil || tc.TenantID != g.Tenant || tc.CommunityID != g.Community {
		return tenant.ErrCrossTenantAccess
	}
	c := tenant.ManagedChat{ID: g.Source, CommunityID: g.Community, TenantID: g.Tenant, ChatType: tenant.ChatTypeChannel, TelegramChatID: g.SourceChat, Enabled: true}
	p, err := s.deps.KnowledgeArchive.ChannelAI(ctx, c)
	if err != nil {
		return err
	}
	question := operation == "ask"
	if err := s.CheckTelegramSource(ctx, g.SourceChat); err != nil {
		return err
	}
	if !p.Archived || p.Version != g.ChannelVersion || question && (!g.Ask || !p.Assistant) || !question && (operation != "summary" || !g.Summary || !p.Summary) {
		return botingress.ErrAssistantGrant
	}
	limit := 20
	if question {
		limit = 6
	}
	_, _, _, err = s.completeAuthorizedChannel(ctx, c, p, question, prompt, g.PriceVersion, limit, key, verify,
		func(ctx context.Context, tx *database.TenantTx, callID string, reply billing.Completion, sources []knowledgearchive.Source) error {
			if len(sources) == 0 {
				return knowledgearchive.ErrNoSources
			}
			text := formatTelegramAssistantReply(reply, g.Locale, c.TelegramChatID, sources)
			return save(ctx, tx, callID, text, sources)
		})
	return err
}

func formatTelegramAssistantReply(res billing.Completion, locale string, chatID int64, sources []knowledgearchive.Source) string {
	var answer strings.Builder
	answer.WriteString(res.Content)
	switch res.FinishReason {
	case "length", "content_filter":
		answer.WriteString("\n\n")
		answer.WriteString(i18n.TLang(locale, "ai.completion.finish."+res.FinishReason, nil))
	}
	answer.WriteString("\n\n")
	answer.WriteString(i18n.TLang(locale, "assistant.sources", nil))
	raw, ok := strings.CutPrefix(strconv.FormatInt(chatID, 10), "-100")
	for _, src := range sources {
		answer.WriteString("\n[")
		id := strconv.FormatInt(src.MessageID, 10)
		answer.WriteString(id)
		answer.WriteString("]")
		if ok && raw != "" {
			answer.WriteString(" https://t.me/c/")
			answer.WriteString(raw)
			answer.WriteString("/")
			answer.WriteString(id)
		}
	}
	return answer.String()
}
func (s *Server) registerAssistantGrants(mux *http.ServeMux) {
	const p = "/api/v1/communities/{community_id}/managed-chats/{asset_id}/assistant"
	mux.HandleFunc("GET "+p, s.assistantGrants)
	mux.HandleFunc("PUT "+p+"/{alias}", s.assistantGrants)
	mux.HandleFunc("DELETE "+p+"/{alias}", s.assistantGrants)
}
func (s *Server) assistantGrants(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	tc, err := tenant.RequireContext(r.Context())
	if err != nil || !tc.HasRole(tenant.RoleTenantOwner, tenant.RoleTenantAdmin) {
		writeV1Error(w, 403, "TENANT_ADMIN_REQUIRED", "配置群内知识与费用授权需要租户管理权限", nil)
		return
	}
	if s.deps.HostedAssistant == nil || s.tenantRepo == nil || s.deps.KnowledgeArchive == nil {
		writeV1Error(w, 503, "ASSISTANT_UNAVAILABLE", "尚未启用托管助手", nil)
		return
	}
	group, err := s.tenantRepo.GetManagedChat(r.Context(), r.PathValue("asset_id"))
	if errors.Is(err, tenantstore.ErrNotFound) || err == nil && (!group.Enabled || group.CommunityID != r.PathValue("community_id") || (group.ChatType != tenant.ChatTypeGroup && group.ChatType != tenant.ChatTypeSupergroup)) {
		writeV1Error(w, 404, "MANAGED_GROUP_NOT_FOUND", "受管群组不存在", nil)
		return
	}
	if err != nil {
		writeV1Error(w, 503, "ASSISTANT_UNAVAILABLE", "暂时无法读取群组", nil)
		return
	}
	runtime := s.deps.HostedAssistant
	if r.Method == http.MethodGet {
		items, err := runtime.AssistantGrants(r.Context(), *group)
		if err != nil {
			writeV1Error(w, 503, "ASSISTANT_UNAVAILABLE", "暂时无法读取授权", nil)
			return
		}
		writeV1OK(w, 200, map[string]any{"items": items}, "")
		return
	}
	g := botingress.AssistantGrant{Alias: r.PathValue("alias")}
	if r.Method == http.MethodDelete {
		g.Version = r.URL.Query().Get("version")
	} else {
		var b struct {
			Source         string `json:"source_asset"`
			Version        string `json:"version"`
			ChannelVersion string `json:"channel_version"`
			PriceVersion   string `json:"price_version"`
			Audience       string `json:"audience"`
			Ask            bool   `json:"ask"`
			Summary        bool   `json:"summary"`
			Consent        bool   `json:"share_with_group"`
		}
		if readJSONStrict(r, &b, 4096) != nil || !b.Consent {
			writeV1Error(w, 400, "GROUP_SHARING_CONSENT_REQUIRED", "请明确授权本群阅读回复", nil)
			return
		}
		g.Source, g.Version, g.ChannelVersion, g.PriceVersion, g.Audience, g.Ask, g.Summary = b.Source, b.Version, b.ChannelVersion, b.PriceVersion, b.Audience, b.Ask, b.Summary
		src, err := s.tenantRepo.GetManagedChat(r.Context(), g.Source)
		if err != nil || !src.Enabled || src.CommunityID != group.CommunityID || src.ChatType != tenant.ChatTypeChannel {
			writeV1Error(w, 404, "MANAGED_CHANNEL_NOT_FOUND", "受管频道不存在", nil)
			return
		}
		p, err := s.deps.KnowledgeArchive.ChannelAI(r.Context(), *src)
		if err != nil {
			s.channelAIError(w, err)
			return
		}
		if p.Version != g.ChannelVersion || !p.Archived {
			writeV1Error(w, 409, "ASSISTANT_GRANT_CHANGED", "归档或 AI 授权已变更", nil)
			return
		}
		if err := s.CheckTelegramSource(r.Context(), src.TelegramChatID); err != nil {
			writeV1Error(w, 409, "ASSISTANT_SOURCE_RIGHTS", "来源频道受保护或主 Bot 尚无管理员权限", nil)
			return
		}
		if p.CredentialID == "" {
			if s.billingSvc == nil {
				s.tenantAIError(w, billing.ErrInferenceConfig)
				return
			}
			model := s.channelPlatformModel(p.Model, g.Ask)
			if p.Model == "" || model.Model != p.Model || model.APIKey == "" || model.BaseURL == "" {
				s.tenantAIError(w, billing.ErrPriceChanged)
				return
			}
			price, err := s.billingSvc.ActiveModelPrice(r.Context(), "platform", p.Model)
			if err != nil {
				s.tenantAIError(w, err)
				return
			}
			if price.PriceVersion != g.PriceVersion {
				s.tenantAIError(w, billing.ErrPriceChanged)
				return
			}
		}
		if err := runtime.CheckAssistantGroup(r.Context(), group.TelegramChatID); err != nil {
			writeV1Error(w, 409, "ASSISTANT_ADMIN_REQUIRED", "请先将独立助手 Bot 添加为群管理员", nil)
			return
		}
	}
	err = runtime.SaveAssistantGrant(r.Context(), *group, g, r.Method == http.MethodDelete)
	if err != nil {
		switch {
		case errors.Is(err, botingress.ErrAssistantConflict):
			writeV1Error(w, 409, "ASSISTANT_GRANT_CHANGED", "授权已变更或频道已关联", nil)
		case errors.Is(err, botingress.ErrAssistantGrant):
			writeV1Error(w, 400, "INVALID_ASSISTANT_GRANT", "别名、频道 AI 或受众参数无效", nil)
		default:
			writeV1Error(w, 503, "ASSISTANT_UNAVAILABLE", "暂时无法保存授权", nil)
		}
		return
	}
	s.recordAudit(r, "assistant.grant."+r.Method, group.ID, g.Alias, true, "已更新群助手授权", 0)
	writeV1OK(w, 200, nil, "")
}
